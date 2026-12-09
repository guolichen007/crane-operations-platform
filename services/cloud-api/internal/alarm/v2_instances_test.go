package alarm_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	contractv2 "github.com/guolichen007/crane-operations-platform/contracts/go/v2"
	"github.com/guolichen007/crane-operations-platform/internal/commissioning"
	"github.com/guolichen007/crane-operations-platform/internal/platform"
	"github.com/guolichen007/crane-operations-platform/internal/testsupport"
	"github.com/guolichen007/crane-operations-platform/services/cloud-api/internal/alarm"
)

func strp(s string) *string { return &s }

func TestAlarmInstancesLifecycleReconciliationAckAndPaginationOver100T10(t *testing.T) {
	db := testsupport.Database(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	for _, stmt := range []string{
		`INSERT INTO tenants(id,name) VALUES('tenant-syn','Syn') ON CONFLICT DO NOTHING`,
		`INSERT INTO projects(id,tenant_id,name) VALUES('P-ALM','tenant-syn','Alarm Proj')`,
		`INSERT INTO asset_devices(id,project_id,display_name,lifecycle,asset_code) VALUES('ASSET-ALM-1','P-ALM','Alarm Crane','PLANNED','ALM-1')`,
	} {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	req := commissioning.Request{
		TenantId: "tenant-syn",
		Entries: []commissioning.Entry{{
			RuntimeDeviceId: "EDGE-ALM-001", ProjectId: "P-ALM", AssetDeviceId: "ASSET-ALM-1",
			RuntimeInstanceId: "inst-1", SourceNamespace: "http.v1_2.syn", ProtocolVersion: 2, SyntheticFixture: true,
		}},
	}
	plan, _ := commissioning.PlanRegistration(ctx, db, req)
	_, _ = commissioning.Apply(ctx, db, req, plan.Digest, "owner", "r1")
	v, _ := commissioning.TransitionState(ctx, db, "EDGE-ALM-001", 1, commissioning.TransitionInput{ToState: commissioning.StatePrepared}, "owner", "r2", now)
	v, _ = commissioning.TransitionState(ctx, db, "EDGE-ALM-001", v.RowVersion, commissioning.TransitionInput{ToState: commissioning.StateApproved, EvidenceRef: "chk-a"}, "owner", "r3", now)
	_, _ = commissioning.TransitionState(ctx, db, "EDGE-ALM-001", v.RowVersion, commissioning.TransitionInput{ToState: commissioning.StateDiagnostic}, "owner", "r4", now)
	if _, err := commissioning.SetCapability(ctx, db, "EDGE-ALM-001", 0, commissioning.CapabilityInput{
		CapabilityKey: commissioning.CapC4Alarm("default"), State: commissioning.CapStateActive, EvidenceRef: "ev-c4",
	}, "owner", "r5", now); err != nil {
		t.Fatal(err)
	}

	makeEnv := func(kind string, seq int64, payload any) (contractv2.Envelope, []byte) {
		e, err := contractv2.WithPayload(contractv2.Envelope{
			SchemaVersion: 2, MessageId: platform.ID(), TenantId: "tenant-syn", ProjectId: "P-ALM", DeviceId: "EDGE-ALM-001",
			RuntimeInstanceId: "inst-1", BindingRevision: 1, ConfigRevision: 1, BootId: "b1", BootSeq: 1, Sequence: seq, SentAt: now, Kind: kind,
		}, payload)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := json.Marshal(e)
		return e, b
	}

	// 1. OCCURRED opens instance; duplicate OCCURRED never duplicates instance
	occ := contractv2.AlarmEventPayload{
		SourceNamespace: "http.v1_2.syn", SourceEpoch: "ep-1", FactId: "f-occ-1", SourceSeq: strp("10"),
		OccurredAt: &now, TimeBasis: "SOURCE_TIME", ConditionKey: "hoist.overload", InstanceId: "i-1",
		EventType: "OCCURRED", Severity: "CRITICAL", Code: "OVERLOAD", Text: "Hoist overload",
	}
	e1, b1 := makeEnv("ALARM", 1, occ)
	if r, err := alarm.IngestV2AlarmEvent(ctx, db, e1, b1, now); err != nil || r.Ack.Result != "STORED" {
		t.Fatalf("OCCURRED failed: %+v err=%v", r, err)
	}
	occDup := occ
	occDup.FactId = "f-occ-1b"
	occDup.SourceSeq = strp("11")
	e2, b2 := makeEnv("ALARM", 2, occDup)
	if _, err := alarm.IngestV2AlarmEvent(ctx, db, e2, b2, now); err != nil {
		t.Fatal(err)
	}

	// 2. Late CLEARED with older sourceSeq=5 MUST NOT clear the ACTIVE instance (seq=11)!
	lateClr := occ
	lateClr.FactId = "f-clr-late"
	lateClr.SourceSeq = strp("5")
	lateClr.EventType = "CLEARED"
	e3, b3 := makeEnv("ALARM", 3, lateClr)
	if _, err := alarm.IngestV2AlarmEvent(ctx, db, e3, b3, now); err != nil {
		t.Fatal(err)
	}
	page, err := alarm.ListInstances(ctx, db, alarm.InstanceFilter{ProjectIDs: []string{"P-ALM"}, AssetID: "ASSET-ALM-1"})
	if err != nil || len(page.Items) != 1 || page.Items[0].State != "ACTIVE" {
		t.Fatalf("late CLEARED must not clear active instance, got %+v err=%v", page, err)
	}
	inst := page.Items[0]

	// 3. Partial ALARM_STATE (complete=false, empty list) MUST NOT clear active alarm!
	ePart, bPart := makeEnv("ALARM_STATE", 4, contractv2.AlarmStatePayload{
		SourceNamespace: "http.v1_2.syn", SourceEpoch: "ep-1", Complete: false, Scope: "default", SnapshotId: "s1", AsOf: now, ActiveConditions: []contractv2.ActiveCondition{},
	})
	if _, err := alarm.ReconcileV2AlarmState(ctx, db, ePart, bPart, now); err != nil {
		t.Fatal(err)
	}
	instAfterPart, _ := alarm.GetInstance(ctx, db, inst.ID)
	if instAfterPart.State != "ACTIVE" {
		t.Fatalf("partial snapshot cleared active alarm: %+v", instAfterPart)
	}

	// 4. Human ACK is independent of fault state, enforces optimistic row_version!
	if _, err := alarm.AcknowledgeInstance(ctx, db, inst.ID, 999, "stale", "maint", "req-bad", now); !errors.Is(err, alarm.ErrInstanceConflict) {
		t.Fatalf("stale row_version ack: got %v, want ErrInstanceConflict", err)
	}
	acked, err := alarm.AcknowledgeInstance(ctx, db, inst.ID, inst.RowVersion, "investigating", "maint", "req-ok", now)
	if err != nil || acked.AckState != "ACKED" || acked.State != "ACTIVE" {
		t.Fatalf("ack should keep fault ACTIVE while setting ACKED: %+v err=%v", acked, err)
	}

	// 5. Complete ALARM_STATE with throughCursor >= 11 and empty activeConditions clears it with clearedTimeKnown=false
	eComp, bComp := makeEnv("ALARM_STATE", 5, contractv2.AlarmStatePayload{
		SourceNamespace: "http.v1_2.syn", SourceEpoch: "ep-1", Complete: true, Scope: "default", SnapshotId: "s2", AsOf: now, ThroughCursor: strp("12"), ActiveConditions: []contractv2.ActiveCondition{},
	})
	if _, err := alarm.ReconcileV2AlarmState(ctx, db, eComp, bComp, now); err != nil {
		t.Fatal(err)
	}
	instCleared, _ := alarm.GetInstance(ctx, db, inst.ID)
	if instCleared.State != "CLEARED" || instCleared.ClearedTimeKnown || instCleared.ClearedAt != nil {
		t.Fatalf("reconciled clear must leave clearedTimeKnown=false and clearedAt=nil: %+v", instCleared)
	}

	// 6. Server-side pagination beyond 100 alarm instances (insert 115 instances and paginate cleanly!)
	for i := 1; i <= 115; i++ {
		ts := now.Add(time.Duration(i) * time.Millisecond)
		if _, err := db.ExecContext(ctx, `INSERT INTO alarm_instances(id,project_id,asset_id,runtime_id,source_mode,source_namespace,source_epoch,scope,condition_key,instance_id,severity,code,text,state,updated_at)
VALUES($1,'P-ALM','ASSET-ALM-1','EDGE-ALM-001','REAL','http.v1_2.syn','ep-1','default',$2,$3,'WARNING','WARN_CODE','Bulk','ACTIVE',$4)`,
			fmt.Sprintf("inst-bulk-%03d", i), fmt.Sprintf("cond.%03d", i), fmt.Sprintf("bulk-%03d", i), ts); err != nil {
			t.Fatal(err)
		}
	}
	seen := map[string]bool{}
	cursor := ""
	for {
		p, err := alarm.ListInstances(ctx, db, alarm.InstanceFilter{ProjectIDs: []string{"P-ALM"}, State: "ACTIVE", Severity: "WARNING", Cursor: cursor, Limit: 40})
		if err != nil {
			t.Fatal(err)
		}
		for _, it := range p.Items {
			if seen[it.ID] {
				t.Fatalf("duplicate item %s across cursor pages", it.ID)
			}
			seen[it.ID] = true
		}
		if p.NextCursor == nil {
			break
		}
		cursor = *p.NextCursor
	}
	if len(seen) != 115 {
		t.Fatalf("paginated >100 count = %d, want 115", len(seen))
	}
}
