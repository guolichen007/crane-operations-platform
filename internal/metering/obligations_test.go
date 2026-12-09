package metering

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/guolichen007/crane-operations-platform/internal/equipmenttypes"
	"github.com/guolichen007/crane-operations-platform/internal/testsupport"
)

func boolp(b bool) *bool      { return &b }
func f64p(v float64) *float64 { return &v }

func TestMaintenanceObligationsNotDoneReworkConcurrencyAndPerMeterBaselinesT11(t *testing.T) {
	db := testsupport.Database(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	installedAt := now.AddDate(0, 0, -40)
	if _, err := db.ExecContext(ctx, `INSERT INTO tenants(id,name) VALUES('tenant-syn','Syn') ON CONFLICT DO NOTHING`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO projects(id,tenant_id,name) VALUES('P-OBL','tenant-syn','Obligation Proj')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO asset_devices(id,project_id,display_name,lifecycle,asset_code) VALUES('ASSET-OBL-1','P-OBL','Obligation Crane','PLANNED','OBL-1')`); err != nil {
		t.Fatal(err)
	}
	scope, _ := equipmenttypes.Scope(true, nil)
	tp, err := equipmenttypes.PlanTypes(ctx, db, scope)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := equipmenttypes.Apply(ctx, db, scope, tp.Digest, "owner", "seed-types"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO asset_equipment_installations(id,asset_id,equipment_code,type_code,semantic_slot,criticality,administrative_state,valid_from,installed_at)
VALUES('EQ-OBL-1','ASSET-OBL-1','HOIST-01','CONTACTOR','HOIST-01','HIGH','IN_SERVICE',$1,$1)`, installedAt); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO onboarding_source_rows(id,project_id,asset_id,source_filename,source_sha256,source_sheet,source_row,source_index,row_kind,group_name,item_name,raw,proposed,equipment_installation_id)
VALUES('SR-O1','P-OBL','ASSET-OBL-1','syn.xlsx',repeat('b',64),'S1',1,1,'EQUIPMENT','Hoist','Contactor','{}','{}','EQ-OBL-1')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO telemetry_points(id,asset_id,point_code,name,mechanism,equipment_slot,address_kind,raw_data_type,derived_type,unit,acquisition_source,confirmation_status,quality,source_row_id,reviewed_by,reviewed_at)
VALUES('TP-O1','ASSET-OBL-1','P-O1','Contactor','Hoist','HOIST-01','WORD','INT','EDGE_COUNT','count','PLC','CONFIRMED','VERIFIED','SR-O1','owner',now())`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO meter_definitions(id,asset_id,point_id,meter_code,metric,meter_kind,unit,scope,equipment_slot,formula,status)
VALUES('MD-O1','ASSET-OBL-1','TP-O1','hoist.cycles','cycles','CUMULATIVE','count','EQUIPMENT','HOIST-01','raw','ACTIVE'),
      ('MD-O2','ASSET-OBL-1','TP-O1','hoist.hours','hours','CUMULATIVE','h','EQUIPMENT','HOIST-01','raw','ACTIVE')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO devices(id,project_id,asset_device_id,source_mode) VALUES('EDGE-OBL-001','P-OBL','ASSET-OBL-1','REAL')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO meter_states(meter_id,source_mode,runtime_device_id,last_raw_value,accumulated,last_sampled_at,last_quality,trust_state)
VALUES('MD-O1','REAL','EDGE-OBL-001',500,500,$1,'GOOD','OK'),
      ('MD-O2','REAL','EDGE-OBL-001',120,120,$1,'GOOD','OK')`, now); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO maintenance_rules(id,asset_id,rule_code,name,rule_kind,rule_type,equipment_slot,interval_days,basis,approval_status,approved_by,approved_at,effective_from,created_by)
VALUES('RULE-OBL-1','ASSET-OBL-1','R-OBL-1','Contactor PM','MAINTENANCE','TIME_BASED','HOIST-01',30,'test basis','APPROVED','owner',$1,$1,'owner')`, installedAt); err != nil {
		t.Fatal(err)
	}

	// Evaluate -> cycle 1 OVERDUE -> raises alerts
	evs, err := EvaluateAll(ctx, db, "ASSET-OBL-1", now)
	if err != nil || len(evs) != 1 || evs[0].CycleNo != 1 || evs[0].Status != StatusOverdue {
		t.Fatalf("initial eval: %+v err=%v", evs, err)
	}
	var alertID string
	if err := db.QueryRowContext(ctx, `SELECT id FROM maintenance_alerts WHERE rule_id='RULE-OBL-1' AND stage='OVERDUE'`).Scan(&alertID); err != nil {
		t.Fatal(err)
	}

	// 1. Two concurrent CreateFromAlert calls MUST yield the SAME single active work order!
	var wg sync.WaitGroup
	ids := make([]string, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			w, err := CreateFromAlert(ctx, db, alertID, "planner", "req-conc")
			if err != nil {
				t.Errorf("concurrent create %d: %v", idx, err)
				return
			}
			ids[idx] = w.ID
		}(i)
	}
	wg.Wait()
	if ids[0] == "" || ids[0] != ids[1] {
		t.Fatalf("concurrent create yielded distinct work orders: %v", ids)
	}

	wo1, _ := GetWorkOrder(ctx, db, ids[0])
	wo1, _ = TransitionWorkOrder(ctx, db, wo1.ID, wo1.Version, Transition{To: "ASSIGNED", AssignedTo: "tech-1"}, "planner", "r2", now)
	wo1, _ = TransitionWorkOrder(ctx, db, wo1.ID, wo1.Version, Transition{To: "IN_PROGRESS"}, "tech-1", "r3", now)

	// 2. NOT_DONE MUST REFUSE equipment replacement!
	if _, err := TransitionWorkOrder(ctx, db, wo1.ID, wo1.Version, Transition{
		To: "COMPLETED", Result: "NOT_DONE", Basis: "spares missing",
		Replacement: &ReplacementInput{SerialNumber: "SN-BAD", Reason: "attempted swap on NOT_DONE"},
	}, "tech-1", "r4", now); !errors.Is(err, ErrInvalid) {
		t.Fatalf("NOT_DONE with replacement must be refused, got %v", err)
	}

	// 3. NOT_DONE without replacement succeeds, keeps obligation OPEN, reopens alert, does NOT advance cycle!
	wo1, err = TransitionWorkOrder(ctx, db, wo1.ID, wo1.Version, Transition{
		To: "COMPLETED", Result: "NOT_DONE", Basis: "spares delayed, rescheduled",
	}, "tech-1", "r5", now)
	if err != nil || wo1.Status != "COMPLETED" {
		t.Fatalf("NOT_DONE completion failed: %+v err=%v", wo1, err)
	}
	evs2, err := EvaluateAll(ctx, db, "ASSET-OBL-1", now.Add(time.Minute))
	if err != nil || evs2[0].CycleNo != 1 {
		t.Fatalf("NOT_DONE must NOT advance cycle, got cycle %d", evs2[0].CycleNo)
	}

	// 4. Rework attempt CAN be created for the SAME cycle 1!
	wo2, err := CreateFromAlert(ctx, db, alertID, "planner", "r6")
	if err != nil || wo2.ID == wo1.ID || *wo2.CycleNo != 1 {
		t.Fatalf("rework order failed: wo2=%+v err=%v", wo2, err)
	}
	wo2, _ = TransitionWorkOrder(ctx, db, wo2.ID, wo2.Version, Transition{To: "ASSIGNED", AssignedTo: "tech-2"}, "planner", "r7", now)
	wo2, _ = TransitionWorkOrder(ctx, db, wo2.ID, wo2.Version, Transition{To: "IN_PROGRESS"}, "tech-2", "r8", now)

	// 5. Partial DONE_WITH_FINDINGS with SatisfiesObligation=false does NOT advance cycle either!
	wo2, err = TransitionWorkOrder(ctx, db, wo2.ID, wo2.Version, Transition{
		To: "COMPLETED", Result: "DONE_WITH_FINDINGS", SatisfiesObligation: boolp(false), Basis: "partial check only",
	}, "tech-2", "r9", now)
	if err != nil {
		t.Fatalf("partial completion failed: %v", err)
	}
	evs3, _ := EvaluateAll(ctx, db, "ASSET-OBL-1", now.Add(2*time.Minute))
	if evs3[0].CycleNo != 1 {
		t.Fatalf("non-satisfying DONE_WITH_FINDINGS advanced cycle to %d", evs3[0].CycleNo)
	}

	// 6. Third attempt satisfies obligation AND performs REAL replacement with per-meter baselines:
	// hoist.cycles explicitly given initialUsage=0, hoist.hours OMITTED -> MUST stay NULL (NOT 0!)
	wo3, err := CreateFromAlert(ctx, db, alertID, "planner", "r10")
	if err != nil {
		t.Fatal(err)
	}
	wo3, _ = TransitionWorkOrder(ctx, db, wo3.ID, wo3.Version, Transition{To: "ASSIGNED", AssignedTo: "tech-3"}, "planner", "r11", now)
	wo3, _ = TransitionWorkOrder(ctx, db, wo3.ID, wo3.Version, Transition{To: "IN_PROGRESS"}, "tech-3", "r12", now)
	wo3, err = TransitionWorkOrder(ctx, db, wo3.ID, wo3.Version, Transition{
		To: "COMPLETED", Result: "DONE", Basis: "contactor replaced and verified",
		Replacement: &ReplacementInput{
			SerialNumber: "SN-NEW-001", Reason: "scheduled replacement",
			MeterBaselines: []ReplacementMeterBaseline{
				{MeterCode: "hoist.cycles", InitialUsage: f64p(0), Unit: "count"},
			},
		},
	}, "tech-3", "r13", now.Add(3*time.Minute))
	if err != nil {
		t.Fatalf("satisfying completion with per-meter replacement failed: %v", err)
	}

	// Verify cycle advanced to 2
	evs4, _ := EvaluateAll(ctx, db, "ASSET-OBL-1", now.Add(4*time.Minute))
	if evs4[0].CycleNo != 2 {
		t.Fatalf("expected cycle 2 after satisfaction, got %d", evs4[0].CycleNo)
	}

	// Verify per-meter baselines on the NEW installation: hoist.cycles=0, hoist.hours=NULL!
	var newEqID string
	if err := db.QueryRowContext(ctx, `SELECT id FROM asset_equipment_installations WHERE asset_id='ASSET-OBL-1' AND semantic_slot='HOIST-01' AND valid_to IS NULL`).Scan(&newEqID); err != nil {
		t.Fatal(err)
	}
	if newEqID == "EQ-OBL-1" {
		t.Fatal("expected new REAL installation after replacement")
	}
	var cyclesInit, hoursInit sql.NullFloat64
	_ = db.QueryRowContext(ctx, `SELECT initial_usage FROM equipment_meter_baselines WHERE equipment_installation_id=$1 AND meter_id='MD-O1' AND source_mode='REAL'`, newEqID).Scan(&cyclesInit)
	_ = db.QueryRowContext(ctx, `SELECT initial_usage FROM equipment_meter_baselines WHERE equipment_installation_id=$1 AND meter_id='MD-O2' AND source_mode='REAL'`, newEqID).Scan(&hoursInit)
	if !cyclesInit.Valid || cyclesInit.Float64 != 0 {
		t.Fatalf("hoist.cycles initial_usage = %+v, want 0", cyclesInit)
	}
	if hoursInit.Valid {
		t.Fatalf("hoist.hours unknown initial_usage must stay NULL (not coerced to 0!), got %v", hoursInit.Float64)
	}

	// 7. Future meter timestamp -> meterEvidence flags FUTURE_CLOCK (never trusted as NORMAL!)
	if _, err := db.ExecContext(ctx, `UPDATE meter_states SET last_sampled_at=$1 WHERE meter_id='MD-O1' AND source_mode='REAL'`, now.Add(10*time.Minute)); err != nil {
		t.Fatal(err)
	}
	_, evFuture, err := meterEvidence(ctx, db, "MD-O1", "REAL", now)
	if err != nil || evFuture.Issue != "FUTURE_CLOCK" {
		t.Fatalf("future meter evidence = %+v err=%v, want FUTURE_CLOCK", evFuture, err)
	}
}
