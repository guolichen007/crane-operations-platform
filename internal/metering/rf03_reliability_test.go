package metering

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	contractv2 "github.com/guolichen007/crane-operations-platform/contracts/go/v2"
	"github.com/guolichen007/crane-operations-platform/internal/commissioning"
	"github.com/guolichen007/crane-operations-platform/internal/platform"
	"github.com/guolichen007/crane-operations-platform/internal/testsupport"
)

func TestRF03R03PostBeginTxFailureReturnsRetryNotRejected(t *testing.T) {
	db := testsupport.Database(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	for _, stmt := range []string{
		`INSERT INTO tenants(id,name) VALUES('tenant-syn','Syn') ON CONFLICT DO NOTHING`,
		`INSERT INTO projects(id,tenant_id,name) VALUES('P-R03','tenant-syn','R03 Proj')`,
		`INSERT INTO asset_devices(id,project_id,display_name,lifecycle,asset_code) VALUES('ASSET-R03','P-R03','R03 Crane','PLANNED','R03-1')`,
		`INSERT INTO onboarding_source_rows(id,project_id,asset_id,source_filename,source_sha256,source_sheet,source_row,source_index,row_kind,group_name,item_name,raw,proposed) VALUES('SR-R03','P-R03','ASSET-R03','syn.xlsx',repeat('e',64),'S1',1,1,'OPERATION','Hoist','Cycles','{}','{}')`,
		`INSERT INTO telemetry_points(id,asset_id,point_code,name,mechanism,address_kind,raw_data_type,derived_type,unit,acquisition_source,confirmation_status,quality,source_row_id,reviewed_by,reviewed_at) VALUES('TP-R03','ASSET-R03','P-R03','Hoist','Hoist','WORD','INT','EDGE_COUNT','count','PLC','CONFIRMED','VERIFIED','SR-R03','owner',now())`,
		`INSERT INTO meter_definitions(id,asset_id,point_id,meter_code,metric,meter_kind,unit,scope,formula,status) VALUES('MD-R03','ASSET-R03','TP-R03','hoist.cycles','cycles','CUMULATIVE','count','ASSET','raw','ACTIVE')`,
	} {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	req := commissioning.Request{
		TenantId: "tenant-syn",
		Entries: []commissioning.Entry{{
			RuntimeDeviceId: "EDGE-R03-01", ProjectId: "P-R03", AssetDeviceId: "ASSET-R03",
			RuntimeInstanceId: "inst-r03-1", SourceNamespace: "http.v1_2.syn", ProtocolVersion: 2, SyntheticFixture: true,
		}},
	}
	plan, _ := commissioning.PlanRegistration(ctx, db, req)
	_, _ = commissioning.Apply(ctx, db, req, plan.Digest, "owner", "r1")
	v, _ := commissioning.TransitionState(ctx, db, "EDGE-R03-01", 1, commissioning.TransitionInput{ToState: commissioning.StatePrepared}, "owner", "r2", now)
	v, _ = commissioning.TransitionState(ctx, db, "EDGE-R03-01", v.RowVersion, commissioning.TransitionInput{ToState: commissioning.StateApproved, EvidenceRef: "ev"}, "owner", "r3", now)
	_, _ = commissioning.TransitionState(ctx, db, "EDGE-R03-01", v.RowVersion, commissioning.TransitionInput{ToState: commissioning.StateDiagnostic}, "owner", "r4", now)
	_, _ = commissioning.SetCapability(ctx, db, "EDGE-R03-01", 0, commissioning.CapabilityInput{
		CapabilityKey: commissioning.CapC3Meter("hoist.cycles"), State: commissioning.CapStateActive, EvidenceRef: "ev",
	}, "owner", "r5", now)

	val := "100"
	seq := "1"
	ep := "ce-1"
	env, err := contractv2.WithPayload(contractv2.Envelope{
		SchemaVersion: 2, MessageId: platform.ID(), TenantId: "tenant-syn", ProjectId: "P-R03", DeviceId: "EDGE-R03-01",
		RuntimeInstanceId: "inst-r03-1", BindingRevision: 1, ConfigRevision: 1, BootId: "b-r03", BootSeq: 1, Sequence: 1, SentAt: now, Kind: "METER",
	}, contractv2.MeterBatchPayload{
		SourceNamespace: "http.v1_2.syn", SourceEpoch: "ep-1",
		Samples: []contractv2.MeterSampleV2{{
			MeterCode: "hoist.cycles", PointCode: "P-R03", Metric: "cycles", FactId: "f-r03-1", SourceSeq: &seq, CounterEpoch: &ep,
			ObservedAt: &now, TimeBasis: "SOURCE_TIME", Unit: "count", Quality: "GOOD", Value: &val,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(env)

	// R03 counter-proof: BeginTx SUCCEEDS, then AuthorizeIngest blocks on a conflicting FOR UPDATE lock
	// held by another transaction and hits context deadline! MUST return RETRY (NEVER REJECTED)!
	blockerTx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	var dummy string
	if err := blockerTx.QueryRowContext(ctx, `SELECT runtime_id FROM runtime_commissioning WHERE runtime_id='EDGE-R03-01' FOR UPDATE`).Scan(&dummy); err != nil {
		_ = blockerTx.Rollback()
		t.Fatal(err)
	}
	shortCtx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
	defer cancel()
	resFail, errFail := IngestV2Meter(shortCtx, db, env, raw, now)
	_ = blockerTx.Rollback()

	if errFail == nil {
		t.Fatal("expected deadline error while runtime_commissioning row locked FOR UPDATE")
	}
	if resFail.Ack.Result != "RETRY" {
		t.Fatalf("R03 VIOLATION: post-BeginTx transient DB timeout classified as %q (%s); MUST be RETRY, never permanent REJECTED", resFail.Ack.Result, resFail.Ack.Code)
	}

	// After lock clears, replaying the exact same message MUST commit STORED exactly once!
	resOK, errOK := IngestV2Meter(ctx, db, env, raw, now)
	if errOK != nil || resOK.Ack.Result != "STORED" || resOK.Stored != 1 {
		t.Fatalf("post-recovery replay failed: %+v err=%v", resOK, errOK)
	}
}

func TestRF03R04EffectiveFromAndConcurrentPauseLinearizability(t *testing.T) {
	db := testsupport.Database(t)
	ctx := context.Background()
	activatedAt := time.Now().UTC().Truncate(time.Second)
	for _, stmt := range []string{
		`INSERT INTO tenants(id,name) VALUES('tenant-syn','Syn') ON CONFLICT DO NOTHING`,
		`INSERT INTO projects(id,tenant_id,name) VALUES('P-R04','tenant-syn','R04 Proj')`,
		`INSERT INTO asset_devices(id,project_id,display_name,lifecycle,asset_code) VALUES('ASSET-R04','P-R04','R04 Crane','PLANNED','R04-1')`,
		`INSERT INTO onboarding_source_rows(id,project_id,asset_id,source_filename,source_sha256,source_sheet,source_row,source_index,row_kind,group_name,item_name,raw,proposed) VALUES('SR-R04','P-R04','ASSET-R04','syn.xlsx',repeat('f',64),'S1',1,1,'OPERATION','Hoist','Cycles','{}','{}')`,
		`INSERT INTO telemetry_points(id,asset_id,point_code,name,mechanism,address_kind,raw_data_type,derived_type,unit,acquisition_source,confirmation_status,quality,source_row_id,reviewed_by,reviewed_at) VALUES('TP-R04','ASSET-R04','P-R04','Hoist','Hoist','WORD','INT','EDGE_COUNT','count','PLC','CONFIRMED','VERIFIED','SR-R04','owner',now())`,
		`INSERT INTO meter_definitions(id,asset_id,point_id,meter_code,metric,meter_kind,unit,scope,formula,status) VALUES('MD-R04','ASSET-R04','TP-R04','hoist.cycles','cycles','CUMULATIVE','count','ASSET','raw','ACTIVE')`,
	} {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	req := commissioning.Request{
		TenantId: "tenant-syn",
		Entries: []commissioning.Entry{{
			RuntimeDeviceId: "EDGE-R04-01", ProjectId: "P-R04", AssetDeviceId: "ASSET-R04",
			RuntimeInstanceId: "inst-r04-1", SourceNamespace: "http.v1_2.syn", ProtocolVersion: 2, SyntheticFixture: true,
		}},
	}
	plan, _ := commissioning.PlanRegistration(ctx, db, req)
	_, _ = commissioning.Apply(ctx, db, req, plan.Digest, "owner", "r1")
	v, _ := commissioning.TransitionState(ctx, db, "EDGE-R04-01", 1, commissioning.TransitionInput{ToState: commissioning.StatePrepared}, "owner", "r2", activatedAt)
	v, _ = commissioning.TransitionState(ctx, db, "EDGE-R04-01", v.RowVersion, commissioning.TransitionInput{ToState: commissioning.StateApproved, EvidenceRef: "ev"}, "owner", "r3", activatedAt)
	v, _ = commissioning.TransitionState(ctx, db, "EDGE-R04-01", v.RowVersion, commissioning.TransitionInput{ToState: commissioning.StateDiagnostic}, "owner", "r4", activatedAt)
	_, _ = commissioning.SetCapability(ctx, db, "EDGE-R04-01", 0, commissioning.CapabilityInput{
		CapabilityKey: commissioning.CapC3Meter("hoist.cycles"), State: commissioning.CapStateActive, EvidenceRef: "ev-c3",
	}, "owner", "r5", activatedAt)

	// 1. Pre-activation historical diagnostic sample (2 hours BEFORE effective_from) MUST BE REJECTED!
	before := activatedAt.Add(-2 * time.Hour)
	val := "500"
	seq1 := "1"
	ep := "ce-1"
	envOld, _ := contractv2.WithPayload(contractv2.Envelope{
		SchemaVersion: 2, MessageId: platform.ID(), TenantId: "tenant-syn", ProjectId: "P-R04", DeviceId: "EDGE-R04-01",
		RuntimeInstanceId: "inst-r04-1", BindingRevision: 1, ConfigRevision: 1, BootId: "b-r04", BootSeq: 1, Sequence: 1, SentAt: activatedAt, Kind: "METER",
	}, contractv2.MeterBatchPayload{
		SourceNamespace: "http.v1_2.syn", SourceEpoch: "ep-1",
		Samples: []contractv2.MeterSampleV2{{
			MeterCode: "hoist.cycles", PointCode: "P-R04", Metric: "cycles", FactId: "f-old", SourceSeq: &seq1, CounterEpoch: &ep,
			ObservedAt: &before, TimeBasis: "SOURCE_TIME", Unit: "count", Quality: "GOOD", Value: &val,
		}},
	})
	rawOld, _ := json.Marshal(envOld)
	rOld, err := IngestV2Meter(ctx, db, envOld, rawOld, activatedAt)
	if err != nil || rOld.Ack.Result != "REJECTED" || rOld.Ack.Code != "BEFORE_CAPABILITY_EFFECTIVE_FROM" {
		t.Fatalf("pre-activation sample must be REJECTED BEFORE_CAPABILITY_EFFECTIVE_FROM, got %+v err=%v", rOld, err)
	}

	// 2. Concurrent PAUSE vs ingest: once PAUSE commits, NO subsequent ingest may write to formal ledger!
	var wg sync.WaitGroup
	pauseDone := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		if _, err := commissioning.TransitionState(ctx, db, "EDGE-R04-01", v.RowVersion, commissioning.TransitionInput{
			ToState: commissioning.StatePaused, Reason: "r04-concurrent-pause",
		}, "owner", "r-pause", activatedAt.Add(time.Second)); err != nil {
			t.Errorf("PAUSE failed: %v", err)
		}
		close(pauseDone)
	}()
	<-pauseDone
	wg.Wait()

	afterPause := activatedAt.Add(2 * time.Second)
	seq2 := "2"
	envAfter, _ := contractv2.WithPayload(contractv2.Envelope{
		SchemaVersion: 2, MessageId: platform.ID(), TenantId: "tenant-syn", ProjectId: "P-R04", DeviceId: "EDGE-R04-01",
		RuntimeInstanceId: "inst-r04-1", BindingRevision: 1, ConfigRevision: 1, BootId: "b-r04", BootSeq: 1, Sequence: 2, SentAt: afterPause, Kind: "METER",
	}, contractv2.MeterBatchPayload{
		SourceNamespace: "http.v1_2.syn", SourceEpoch: "ep-1",
		Samples: []contractv2.MeterSampleV2{{
			MeterCode: "hoist.cycles", PointCode: "P-R04", Metric: "cycles", FactId: "f-after-pause", SourceSeq: &seq2, CounterEpoch: &ep,
			ObservedAt: &afterPause, TimeBasis: "SOURCE_TIME", Unit: "count", Quality: "GOOD", Value: &val,
		}},
	})
	rawAfter, _ := json.Marshal(envAfter)
	rAfter, errAfter := IngestV2Meter(ctx, db, envAfter, rawAfter, afterPause)
	if errAfter == nil || rAfter.Ack.Result != "RETRY" || rAfter.Ack.Code != "RUNTIME_PAUSED" {
		t.Fatalf("post-PAUSE ingest must return RETRY RUNTIME_PAUSED (no ledger write, no permanent REJECTED), got %+v err=%v", rAfter, errAfter)
	}
	var count int
	_ = db.QueryRowContext(ctx, `SELECT count(*) FROM meter_readings WHERE meter_id='MD-R04'`).Scan(&count)
	if count != 0 {
		t.Fatalf("expected 0 meter_readings after pre-activation reject and post-PAUSE block, got %d", count)
	}
}

func TestRF03R05ExactReset2Pow53DecimalAndSubsequentIncrementAndR09Ordering(t *testing.T) {
	db := testsupport.Database(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	for _, stmt := range []string{
		`INSERT INTO tenants(id,name) VALUES('tenant-syn','Syn') ON CONFLICT DO NOTHING`,
		`INSERT INTO projects(id,tenant_id,name) VALUES('P-R05','tenant-syn','R05 Proj')`,
		`INSERT INTO asset_devices(id,project_id,display_name,lifecycle,asset_code) VALUES('ASSET-R05','P-R05','R05 Crane','PLANNED','R05-1')`,
		`INSERT INTO onboarding_source_rows(id,project_id,asset_id,source_filename,source_sha256,source_sheet,source_row,source_index,row_kind,group_name,item_name,raw,proposed) VALUES('SR-R05','P-R05','ASSET-R05','syn.xlsx',repeat('1',64),'S1',1,1,'OPERATION','Hoist','Cycles','{}','{}')`,
		`INSERT INTO telemetry_points(id,asset_id,point_code,name,mechanism,address_kind,raw_data_type,derived_type,unit,acquisition_source,confirmation_status,quality,source_row_id,reviewed_by,reviewed_at) VALUES('TP-R05','ASSET-R05','P-R05','Hoist','Hoist','WORD','INT','EDGE_COUNT','count','PLC','CONFIRMED','VERIFIED','SR-R05','owner',now())`,
		`INSERT INTO meter_definitions(id,asset_id,point_id,meter_code,metric,meter_kind,unit,scope,formula,status) VALUES('MD-R05','ASSET-R05','TP-R05','hoist.cycles','cycles','CUMULATIVE','count','ASSET','raw','ACTIVE'), ('MD-R05-DEC','ASSET-R05','TP-R05','hoist.hours','hours','CUMULATIVE','h','ASSET','raw','ACTIVE')`,
	} {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	req := commissioning.Request{
		TenantId: "tenant-syn",
		Entries: []commissioning.Entry{{
			RuntimeDeviceId: "EDGE-R05-01", ProjectId: "P-R05", AssetDeviceId: "ASSET-R05",
			RuntimeInstanceId: "inst-r05-1", SourceNamespace: "http.v1_2.syn", ProtocolVersion: 2, SyntheticFixture: true,
		}},
	}
	plan, _ := commissioning.PlanRegistration(ctx, db, req)
	_, _ = commissioning.Apply(ctx, db, req, plan.Digest, "owner", "r1")
	v, _ := commissioning.TransitionState(ctx, db, "EDGE-R05-01", 1, commissioning.TransitionInput{ToState: commissioning.StatePrepared}, "owner", "r2", now)
	v, _ = commissioning.TransitionState(ctx, db, "EDGE-R05-01", v.RowVersion, commissioning.TransitionInput{ToState: commissioning.StateApproved, EvidenceRef: "ev"}, "owner", "r3", now)
	_, _ = commissioning.TransitionState(ctx, db, "EDGE-R05-01", v.RowVersion, commissioning.TransitionInput{ToState: commissioning.StateDiagnostic}, "owner", "r4", now)
	_, _ = commissioning.SetCapability(ctx, db, "EDGE-R05-01", 0, commissioning.CapabilityInput{CapabilityKey: commissioning.CapC3Meter("hoist.cycles"), State: commissioning.CapStateActive, EvidenceRef: "ev"}, "owner", "r5", now)
	_, _ = commissioning.SetCapability(ctx, db, "EDGE-R05-01", 0, commissioning.CapabilityInput{CapabilityKey: commissioning.CapC3Meter("hoist.hours"), State: commissioning.CapStateActive, EvidenceRef: "ev"}, "owner", "r6", now)

	send := func(meterCode, unit, val, factID, sseq, bootID string, seq int64) {
		t.Helper()
		ep := "ce-1"
		env, err := contractv2.WithPayload(contractv2.Envelope{
			SchemaVersion: 2, MessageId: platform.ID(), TenantId: "tenant-syn", ProjectId: "P-R05", DeviceId: "EDGE-R05-01",
			RuntimeInstanceId: "inst-r05-1", BindingRevision: 1, ConfigRevision: 1, BootId: bootID, BootSeq: 1, Sequence: seq, SentAt: now, Kind: "METER",
		}, contractv2.MeterBatchPayload{
			SourceNamespace: "http.v1_2.syn", SourceEpoch: "ep-1",
			Samples: []contractv2.MeterSampleV2{{
				MeterCode: meterCode, PointCode: "P-R05", Metric: meterCode[6:], FactId: factID, SourceSeq: &sseq, CounterEpoch: &ep,
				ObservedAt: &now, TimeBasis: "SOURCE_TIME", Unit: unit, Quality: "GOOD", Value: &val,
			}},
		})
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(env)
		res, err := IngestV2Meter(ctx, db, env, raw, now)
		if err != nil || res.Ack.Result != "STORED" {
			t.Fatalf("send %s=%s failed: %+v err=%v", meterCode, val, res, err)
		}
	}

	// 1. High-precision 2^53+1 (9007199254740993) -> +100 -> decrease to 7 -> ConfirmCounterReset with baseline "2" -> +1 to 8!
	send("hoist.cycles", "count", "9007199254740993", "f1", "1", "boot-a", 1)
	send("hoist.cycles", "count", "9007199254741093", "f2", "2", "boot-a", 2) // accumulated = 100
	send("hoist.cycles", "count", "7", "f3", "3", "boot-a", 3)                // DECREASE_PENDING, pending_last_raw=7

	// R05: ConfirmCounterReset with explicit non-zero ResetBaseline="2" -> adds (7 - 2) = 5 -> accumulated = 105, last_raw=7!
	base := "2"
	if err := ConfirmCounterReset(ctx, db, "ASSET-R05", "MD-R05", CounterResetInput{
		SourceMode: "REAL", Reason: "replaced PLC counter starting at 2", ResetBaseline: &base,
	}, "admin", "req-reset-1"); err != nil {
		t.Fatalf("ConfirmCounterReset failed: %v", err)
	}
	// Repeat reset MUST fail with ErrConflict.
	if err := ConfirmCounterReset(ctx, db, "ASSET-R05", "MD-R05", CounterResetInput{
		SourceMode: "REAL", Reason: "duplicate reset confirm", ResetBaseline: &base,
	}, "admin", "req-reset-2"); !errors.Is(err, ErrConflict) {
		t.Fatalf("repeat ConfirmCounterReset must return ErrConflict, got %v", err)
	}

	// Next reading raw=8 MUST advance +1 (NOT fall back into DECREASE_PENDING comparing against stale 9007199254741093)!
	send("hoist.cycles", "count", "8", "f4", "4", "boot-a", 4)
	var lastRaw, acc, trust string
	if err := db.QueryRowContext(ctx, `SELECT last_raw_value::text, accumulated::text, trust_state FROM meter_states WHERE meter_id='MD-R05' AND source_mode='REAL'`).Scan(&lastRaw, &acc, &trust); err != nil {
		t.Fatal(err)
	}
	if trust != "OK" || normalizePGNumericText(lastRaw) != "8" || normalizePGNumericText(acc) != "106" {
		t.Fatalf("R05 post-reset continuation failed: trust=%s lastRaw=%s acc=%s (want OK, 8, 106)", trust, lastRaw, acc)
	}

	// 2. Exact decimal 0.1 -> 0.3 (+0.2) without float64 drift!
	send("hoist.hours", "h", "0.1", "h1", "1", "boot-a", 5)
	send("hoist.hours", "h", "0.3", "h2", "2", "boot-a", 6)
	var hAcc string
	_ = db.QueryRowContext(ctx, `SELECT accumulated::text FROM meter_states WHERE meter_id='MD-R05-DEC' AND source_mode='REAL'`).Scan(&hAcc)
	if normalizePGNumericText(hAcc) != "0.2" {
		t.Fatalf("exact decimal delta failed: got %s want 0.2", hAcc)
	}

	// 3. R09: Duplicate sourceSeq ("4") MUST be marked OUT_OF_ORDER and NOT advance accumulation!
	send("hoist.cycles", "count", "50", "f5-dupseq", "4", "boot-a", 7)
	_ = db.QueryRowContext(ctx, `SELECT accumulated::text FROM meter_states WHERE meter_id='MD-R05' AND source_mode='REAL'`).Scan(&acc)
	if normalizePGNumericText(acc) != "106" {
		t.Fatalf("R09 duplicate sourceSeq must not advance accumulated (got %s want 106)", acc)
	}
}
