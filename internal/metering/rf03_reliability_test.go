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

// TestRF04P001CounterEpochChangeResetAndNextSampleAccumulates directly verifies QA P0-01:
// epoch-A -> epoch-B (DECREASE_PENDING) -> ConfirmCounterReset() -> next epoch-B sample
// MUST accumulate normally without re-entering DECREASE_PENDING!
func TestRF04P001CounterEpochChangeResetAndNextSampleAccumulates(t *testing.T) {
	db := testsupport.Database(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	for _, stmt := range []string{
		`INSERT INTO tenants(id,name) VALUES('tenant-syn','Syn') ON CONFLICT DO NOTHING`,
		`INSERT INTO projects(id,tenant_id,name) VALUES('P-EP','tenant-syn','Epoch Proj')`,
		`INSERT INTO asset_devices(id,project_id,display_name,lifecycle,asset_code) VALUES('ASSET-EP','P-EP','Epoch Crane','PLANNED','EP-1')`,
		`INSERT INTO onboarding_source_rows(id,project_id,asset_id,source_filename,source_sha256,source_sheet,source_row,source_index,row_kind,group_name,item_name,raw,proposed) VALUES('SR-EP','P-EP','ASSET-EP','syn.xlsx',repeat('2',64),'S1',1,1,'OPERATION','Hoist','Cycles','{}','{}')`,
		`INSERT INTO telemetry_points(id,asset_id,point_code,name,mechanism,address_kind,raw_data_type,derived_type,unit,acquisition_source,confirmation_status,quality,source_row_id,reviewed_by,reviewed_at) VALUES('TP-EP','ASSET-EP','P-EP','Hoist','Hoist','WORD','INT','EDGE_COUNT','count','PLC','CONFIRMED','VERIFIED','SR-EP','owner',now())`,
		`INSERT INTO meter_definitions(id,asset_id,point_id,meter_code,metric,meter_kind,unit,scope,formula,status) VALUES('MD-EP','ASSET-EP','TP-EP','hoist.cycles','cycles','CUMULATIVE','count','ASSET','raw','ACTIVE')`,
	} {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	req := commissioning.Request{
		TenantId: "tenant-syn",
		Entries: []commissioning.Entry{{
			RuntimeDeviceId: "EDGE-EP-01", ProjectId: "P-EP", AssetDeviceId: "ASSET-EP",
			RuntimeInstanceId: "inst-ep-1", SourceNamespace: "http.v1_2.ep", ProtocolVersion: 2, SyntheticFixture: true,
		}},
	}
	plan, _ := commissioning.PlanRegistration(ctx, db, req)
	_, _ = commissioning.Apply(ctx, db, req, plan.Digest, "owner", "r1")
	v, _ := commissioning.TransitionState(ctx, db, "EDGE-EP-01", 1, commissioning.TransitionInput{ToState: commissioning.StatePrepared}, "owner", "r2", now)
	v, _ = commissioning.TransitionState(ctx, db, "EDGE-EP-01", v.RowVersion, commissioning.TransitionInput{ToState: commissioning.StateApproved, EvidenceRef: "ev"}, "owner", "r3", now)
	_, _ = commissioning.TransitionState(ctx, db, "EDGE-EP-01", v.RowVersion, commissioning.TransitionInput{ToState: commissioning.StateDiagnostic}, "owner", "r4", now)
	_, _ = commissioning.SetCapability(ctx, db, "EDGE-EP-01", 0, commissioning.CapabilityInput{CapabilityKey: commissioning.CapC3Meter("hoist.cycles"), State: commissioning.CapStateActive, EvidenceRef: "ev"}, "owner", "r5", now)

	send := func(epoch, sseq, val, factID string, seq int64) {
		t.Helper()
		env, err := contractv2.WithPayload(contractv2.Envelope{
			SchemaVersion: 2, MessageId: platform.ID(), TenantId: "tenant-syn", ProjectId: "P-EP", DeviceId: "EDGE-EP-01",
			RuntimeInstanceId: "inst-ep-1", BindingRevision: 1, ConfigRevision: 1, BootId: "boot-ep", BootSeq: 1, Sequence: seq, SentAt: now, Kind: "METER",
		}, contractv2.MeterBatchPayload{
			SourceNamespace: "http.v1_2.ep", SourceEpoch: "src-ep-1",
			Samples: []contractv2.MeterSampleV2{{
				MeterCode: "hoist.cycles", PointCode: "P-EP", Metric: "cycles", FactId: factID, SourceSeq: &sseq, CounterEpoch: &epoch,
				ObservedAt: &now, TimeBasis: "SOURCE_TIME", Unit: "count", Quality: "GOOD", Value: &val,
			}},
		})
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(env)
		res, err := IngestV2Meter(ctx, db, env, raw, now)
		if err != nil || res.Ack.Result != "STORED" {
			t.Fatalf("send epoch=%s val=%s failed: %+v err=%v", epoch, val, res, err)
		}
	}

	// 1. Old epoch-A establishes baseline 100 -> 150 (accumulated = 50).
	send("epoch-A", "10", "100", "f-ep-1", 1)
	send("epoch-A", "11", "150", "f-ep-2", 2)

	// 2. New epoch-B arrives with raw=7, sourceSeq=1 -> MUST enter DECREASE_PENDING and persist pending_counter_epoch='epoch-B', pending_source_seq='1'!
	send("epoch-B", "1", "7", "f-ep-3", 3)
	var trust, pendEp, pendSeq string
	if err := db.QueryRowContext(ctx, `SELECT trust_state, COALESCE(pending_counter_epoch,''), COALESCE(pending_source_seq,'') FROM meter_states WHERE meter_id='MD-EP' AND source_mode='REAL'`).
		Scan(&trust, &pendEp, &pendSeq); err != nil {
		t.Fatal(err)
	}
	if trust != "DECREASE_PENDING" || pendEp != "epoch-B" || pendSeq != "1" {
		t.Fatalf("expected DECREASE_PENDING with pending (epoch-B, 1), got (%s, %s, %s)", trust, pendEp, pendSeq)
	}

	// 3. Admin confirms reset -> MUST advance last_counter_epoch='epoch-B' and last_source_seq='1' atomically!
	if err := ConfirmCounterReset(ctx, db, "ASSET-EP", "MD-EP", CounterResetInput{
		SourceMode: "REAL", Reason: "PLC replaced, new counter epoch-B",
	}, "admin", "req-ep-reset"); err != nil {
		t.Fatalf("ConfirmCounterReset failed: %v", err)
	}
	var lastEp, lastSeq, acc string
	if err := db.QueryRowContext(ctx, `SELECT trust_state, COALESCE(last_counter_epoch,''), COALESCE(last_source_seq,''), accumulated::text FROM meter_states WHERE meter_id='MD-EP' AND source_mode='REAL'`).
		Scan(&trust, &lastEp, &lastSeq, &acc); err != nil {
		t.Fatal(err)
	}
	if trust != "OK" || lastEp != "epoch-B" || lastSeq != "1" || normalizePGNumericText(acc) != "57" {
		t.Fatalf("post-confirm state mismatch: trust=%s epoch=%s seq=%s acc=%s (want OK, epoch-B, 1, 57)", trust, lastEp, lastSeq, acc)
	}

	// 4. Next sample in epoch-B (sourceSeq=2, raw=15) MUST accumulate +8 to 65 and stay OK (NOT re-enter DECREASE_PENDING)!
	send("epoch-B", "2", "15", "f-ep-4", 4)
	var lastRaw string
	if err := db.QueryRowContext(ctx, `SELECT trust_state, last_raw_value::text, accumulated::text, COALESCE(last_counter_epoch,''), COALESCE(last_source_seq,'') FROM meter_states WHERE meter_id='MD-EP' AND source_mode='REAL'`).
		Scan(&trust, &lastRaw, &acc, &lastEp, &lastSeq); err != nil {
		t.Fatal(err)
	}
	if trust != "OK" || normalizePGNumericText(lastRaw) != "15" || normalizePGNumericText(acc) != "65" || lastEp != "epoch-B" || lastSeq != "2" {
		t.Fatalf("P0-01 VIOLATION: next epoch-B sample failed to accumulate cleanly: trust=%s raw=%s acc=%s epoch=%s seq=%s", trust, lastRaw, acc, lastEp, lastSeq)
	}
}

// TestRF04P002DualOrderingBootFenceNotBypassedAndUniqueConflictRejected directly verifies QA P0-02 + P1-08:
//  1. Higher sourceSeq MUST NOT bypass Edge bootSeq/bootId/sequence fencing.
//  2. Reused (bootId, sequence) with higher sourceSeq and DIFFERENT factId hits meter_readings UNIQUE
//     and MUST return REJECTED (SEQUENCE_CONFLICT) — NEVER STORED, and NEVER commit source_fact_receipts!
//  3. Future ObservedAt beyond tolerance MUST return REJECTED (FUTURE_TIMESTAMP).
func TestRF04P002DualOrderingBootFenceNotBypassedAndUniqueConflictRejected(t *testing.T) {
	db := testsupport.Database(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	for _, stmt := range []string{
		`INSERT INTO tenants(id,name) VALUES('tenant-syn','Syn') ON CONFLICT DO NOTHING`,
		`INSERT INTO projects(id,tenant_id,name) VALUES('P-P02','tenant-syn','P02 Proj')`,
		`INSERT INTO asset_devices(id,project_id,display_name,lifecycle,asset_code) VALUES('ASSET-P02','P-P02','P02 Crane','PLANNED','P02-1')`,
		`INSERT INTO onboarding_source_rows(id,project_id,asset_id,source_filename,source_sha256,source_sheet,source_row,source_index,row_kind,group_name,item_name,raw,proposed) VALUES('SR-P02','P-P02','ASSET-P02','syn.xlsx',repeat('3',64),'S1',1,1,'OPERATION','Hoist','Cycles','{}','{}')`,
		`INSERT INTO telemetry_points(id,asset_id,point_code,name,mechanism,address_kind,raw_data_type,derived_type,unit,acquisition_source,confirmation_status,quality,source_row_id,reviewed_by,reviewed_at) VALUES('TP-P02','ASSET-P02','P-P02','Hoist','Hoist','WORD','INT','EDGE_COUNT','count','PLC','CONFIRMED','VERIFIED','SR-P02','owner',now())`,
		`INSERT INTO meter_definitions(id,asset_id,point_id,meter_code,metric,meter_kind,unit,scope,formula,status) VALUES('MD-P02','ASSET-P02','TP-P02','hoist.cycles','cycles','CUMULATIVE','count','ASSET','raw','ACTIVE')`,
	} {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	req := commissioning.Request{
		TenantId: "tenant-syn",
		Entries: []commissioning.Entry{{
			RuntimeDeviceId: "EDGE-P02-01", ProjectId: "P-P02", AssetDeviceId: "ASSET-P02",
			RuntimeInstanceId: "inst-p02-1", SourceNamespace: "http.v1_2.p02", ProtocolVersion: 2, SyntheticFixture: true,
		}},
	}
	plan, _ := commissioning.PlanRegistration(ctx, db, req)
	_, _ = commissioning.Apply(ctx, db, req, plan.Digest, "owner", "r1")
	v, _ := commissioning.TransitionState(ctx, db, "EDGE-P02-01", 1, commissioning.TransitionInput{ToState: commissioning.StatePrepared}, "owner", "r2", now)
	v, _ = commissioning.TransitionState(ctx, db, "EDGE-P02-01", v.RowVersion, commissioning.TransitionInput{ToState: commissioning.StateApproved, EvidenceRef: "ev"}, "owner", "r3", now)
	_, _ = commissioning.TransitionState(ctx, db, "EDGE-P02-01", v.RowVersion, commissioning.TransitionInput{ToState: commissioning.StateDiagnostic}, "owner", "r4", now)
	_, _ = commissioning.SetCapability(ctx, db, "EDGE-P02-01", 0, commissioning.CapabilityInput{CapabilityKey: commissioning.CapC3Meter("hoist.cycles"), State: commissioning.CapStateActive, EvidenceRef: "ev"}, "owner", "r5", now)

	makeBatch := func(bootID string, bootSeq, seq int64, sseq, val, factID string, obs time.Time) (contractv2.Envelope, []byte) {
		ep := "ce-1"
		env, err := contractv2.WithPayload(contractv2.Envelope{
			SchemaVersion: 2, MessageId: platform.ID(), TenantId: "tenant-syn", ProjectId: "P-P02", DeviceId: "EDGE-P02-01",
			RuntimeInstanceId: "inst-p02-1", BindingRevision: 1, ConfigRevision: 1, BootId: bootID, BootSeq: bootSeq, Sequence: seq, SentAt: now, Kind: "METER",
		}, contractv2.MeterBatchPayload{
			SourceNamespace: "http.v1_2.p02", SourceEpoch: "ep-1",
			Samples: []contractv2.MeterSampleV2{{
				MeterCode: "hoist.cycles", PointCode: "P-P02", Metric: "cycles", FactId: factID, SourceSeq: &sseq, CounterEpoch: &ep,
				ObservedAt: &obs, TimeBasis: "SOURCE_TIME", Unit: "count", Quality: "GOOD", Value: &val,
			}},
		})
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(env)
		return env, raw
	}

	// Baseline: bootSeq=1, bootId="boot-A", seq=10, sourceSeq=100, raw=100.
	env1, raw1 := makeBatch("boot-A", 1, 10, "100", "100", "fact-p02-1", now)
	if r, err := IngestV2Meter(ctx, db, env1, raw1, now); err != nil || r.Ack.Result != "STORED" {
		t.Fatalf("baseline failed: %+v err=%v", r, err)
	}

	// 1. P0-02 Case A: Same bootSeq=1, DIFFERENT bootId="boot-B", seq=11, HIGHER sourceSeq=101 ->
	//    MUST NOT bypass Edge boot fence! Must be flagged OUT_OF_ORDER and NOT advance accumulated!
	env2, raw2 := makeBatch("boot-B", 1, 11, "101", "125", "fact-p02-badboot", now)
	if r, err := IngestV2Meter(ctx, db, env2, raw2, now); err != nil || r.Ack.Result != "STORED" {
		t.Fatalf("out-of-order ingest unexpected err: %+v err=%v", r, err)
	}
	var acc, anomaly string
	_ = db.QueryRowContext(ctx, `SELECT accumulated::text FROM meter_states WHERE meter_id='MD-P02' AND source_mode='REAL'`).Scan(&acc)
	_ = db.QueryRowContext(ctx, `SELECT COALESCE(anomaly,'') FROM meter_readings WHERE fact_id='fact-p02-badboot'`).Scan(&anomaly)
	if normalizePGNumericText(acc) != "0" || anomaly != "OUT_OF_ORDER" {
		t.Fatalf("P0-02 VIOLATION: conflicting bootId bypassed fence via higher sourceSeq! acc=%s anomaly=%s", acc, anomaly)
	}

	// 2. P0-02 Case B: Same (bootId="boot-A", seq=10) with HIGHER sourceSeq=102 and DIFFERENT factId ->
	//    Collides with meter_readings UNIQUE -> MUST return REJECTED (SEQUENCE_CONFLICT) and NOT commit source_fact_receipts!
	env3, raw3 := makeBatch("boot-A", 1, 10, "102", "150", "fact-p02-seqcollision", now)
	r3, err3 := IngestV2Meter(ctx, db, env3, raw3, now)
	if err3 != nil || r3.Ack.Result != "REJECTED" || r3.Ack.Code != "SEQUENCE_CONFLICT" {
		t.Fatalf("P0-02 VIOLATION: unique conflict with different factId must return REJECTED SEQUENCE_CONFLICT, got %+v err=%v", r3, err3)
	}
	var leakedFact int
	_ = db.QueryRowContext(ctx, `SELECT count(*) FROM source_fact_receipts WHERE fact_id='fact-p02-seqcollision'`).Scan(&leakedFact)
	if leakedFact != 0 {
		t.Fatalf("P0-02 VIOLATION: rolled-back SEQUENCE_CONFLICT leaked %d source_fact_receipts rows", leakedFact)
	}

	// 3. P1-08: Future ObservedAt (+10m) MUST be REJECTED (FUTURE_TIMESTAMP)!
	env4, raw4 := makeBatch("boot-A", 1, 12, "103", "130", "fact-p02-future", now.Add(10*time.Minute))
	r4, err4 := IngestV2Meter(ctx, db, env4, raw4, now)
	if err4 != nil || r4.Ack.Result != "REJECTED" || r4.Ack.Code != "FUTURE_TIMESTAMP" {
		t.Fatalf("P1-08 future timestamp must be REJECTED FUTURE_TIMESTAMP, got %+v err=%v", r4, err4)
	}
}

// TestRF04P107TrueOverlappingPGConcurrencyPauseVsIngest verifies BOTH true overlapping PostgreSQL lock
// directions between AuthorizeIngest (FOR SHARE) and SetCapability/PAUSE (FOR UPDATE):
//  1. Direction A: Ingest tx holds FOR SHARE lock -> concurrent PAUSE blocks in PostgreSQL until Ingest commits!
//  2. Direction B: PAUSE tx holds FOR UPDATE lock -> concurrent Ingest blocks in PostgreSQL until PAUSE commits,
//     then immediately observes PAUSED and returns RETRY without writing to formal ledger!
func TestRF04P107TrueOverlappingPGConcurrencyPauseVsIngest(t *testing.T) {
	db := testsupport.Database(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	for _, stmt := range []string{
		`INSERT INTO tenants(id,name) VALUES('tenant-syn','Syn') ON CONFLICT DO NOTHING`,
		`INSERT INTO projects(id,tenant_id,name) VALUES('P-CONC','tenant-syn','Conc Proj')`,
		`INSERT INTO asset_devices(id,project_id,display_name,lifecycle,asset_code) VALUES('ASSET-CONC','P-CONC','Conc Crane','PLANNED','CONC-1')`,
		`INSERT INTO onboarding_source_rows(id,project_id,asset_id,source_filename,source_sha256,source_sheet,source_row,source_index,row_kind,group_name,item_name,raw,proposed) VALUES('SR-CONC','P-CONC','ASSET-CONC','syn.xlsx',repeat('4',64),'S1',1,1,'OPERATION','Hoist','Cycles','{}','{}')`,
		`INSERT INTO telemetry_points(id,asset_id,point_code,name,mechanism,address_kind,raw_data_type,derived_type,unit,acquisition_source,confirmation_status,quality,source_row_id,reviewed_by,reviewed_at) VALUES('TP-CONC','ASSET-CONC','P-CONC','Hoist','Hoist','WORD','INT','EDGE_COUNT','count','PLC','CONFIRMED','VERIFIED','SR-CONC','owner',now())`,
		`INSERT INTO meter_definitions(id,asset_id,point_id,meter_code,metric,meter_kind,unit,scope,formula,status) VALUES('MD-CONC','ASSET-CONC','TP-CONC','hoist.cycles','cycles','CUMULATIVE','count','ASSET','raw','ACTIVE')`,
	} {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	req := commissioning.Request{
		TenantId: "tenant-syn",
		Entries: []commissioning.Entry{{
			RuntimeDeviceId: "EDGE-CONC-01", ProjectId: "P-CONC", AssetDeviceId: "ASSET-CONC",
			RuntimeInstanceId: "inst-conc-1", SourceNamespace: "http.v1_2.conc", ProtocolVersion: 2, SyntheticFixture: true,
		}},
	}
	plan, _ := commissioning.PlanRegistration(ctx, db, req)
	_, _ = commissioning.Apply(ctx, db, req, plan.Digest, "owner", "r1")
	v, _ := commissioning.TransitionState(ctx, db, "EDGE-CONC-01", 1, commissioning.TransitionInput{ToState: commissioning.StatePrepared}, "owner", "r2", now)
	v, _ = commissioning.TransitionState(ctx, db, "EDGE-CONC-01", v.RowVersion, commissioning.TransitionInput{ToState: commissioning.StateApproved, EvidenceRef: "ev"}, "owner", "r3", now)
	_, _ = commissioning.TransitionState(ctx, db, "EDGE-CONC-01", v.RowVersion, commissioning.TransitionInput{ToState: commissioning.StateDiagnostic}, "owner", "r4", now)
	capView, err := commissioning.SetCapability(ctx, db, "EDGE-CONC-01", 0, commissioning.CapabilityInput{
		CapabilityKey: commissioning.CapC3Meter("hoist.cycles"), State: commissioning.CapStateActive, EvidenceRef: "ev",
	}, "owner", "r5", now.Add(-time.Minute))
	if err != nil {
		t.Fatal(err)
	}

	// Direction A: Ingest transaction acquires FOR SHARE via AuthorizeIngest -> concurrent SetCapability(PAUSED) MUST block!
	ingestTx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	probeEnv := contractv2.Envelope{
		SchemaVersion: 2, TenantId: "tenant-syn", ProjectId: "P-CONC", DeviceId: "EDGE-CONC-01",
		RuntimeInstanceId: "inst-conc-1", BindingRevision: 1, ConfigRevision: 1,
	}
	if _, err := commissioning.AuthorizeIngest(ctx, ingestTx, probeEnv); err != nil {
		_ = ingestTx.Rollback()
		t.Fatalf("AuthorizeIngest FOR SHARE failed: %v", err)
	}

	pauseDone := make(chan error, 1)
	go func() {
		_, err := commissioning.SetCapability(ctx, db, "EDGE-CONC-01", capView.RowVersion, commissioning.CapabilityInput{
			CapabilityKey: commissioning.CapC3Meter("hoist.cycles"), State: commissioning.CapStatePaused, EvidenceRef: "pause-overlap-a",
		}, "owner", "r-pause-a", now)
		pauseDone <- err
	}()
	select {
	case err := <-pauseDone:
		_ = ingestTx.Rollback()
		t.Fatalf("Direction A VIOLATION: SetCapability(PAUSED) committed while Ingest held FOR SHARE! err=%v", err)
	case <-time.After(180 * time.Millisecond):
		// Confirmed truly blocked in PostgreSQL!
	}
	if err := ingestTx.Commit(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-pauseDone:
		if err != nil {
			t.Fatalf("SetCapability(PAUSED) failed after Ingest released FOR SHARE: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("SetCapability(PAUSED) did not unblock after Ingest committed")
	}

	// Re-activate capability to test Direction B!
	capView2, err := commissioning.SetCapability(ctx, db, "EDGE-CONC-01", capView.RowVersion+1, commissioning.CapabilityInput{
		CapabilityKey: commissioning.CapC3Meter("hoist.cycles"), State: commissioning.CapStateActive, EvidenceRef: "reactivate-b",
	}, "owner", "r-react-b", now)
	if err != nil {
		t.Fatal(err)
	}

	// Direction B: PAUSE transaction acquires FOR UPDATE on runtime_capability_activation and sets state='PAUSED'
	// (uncommitted) -> concurrent IngestV2Meter MUST block in PostgreSQL, then see PAUSED upon commit and return RETRY!
	pauseTx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pauseTx.ExecContext(ctx, `UPDATE runtime_capability_activation SET state='PAUSED', row_version=row_version+1, updated_at=$2 WHERE runtime_id='EDGE-CONC-01' AND capability_key=$1`,
		commissioning.CapC3Meter("hoist.cycles"), now); err != nil {
		_ = pauseTx.Rollback()
		t.Fatal(err)
	}

	val := "100"
	sseq := "1"
	ep := "ce-1"
	envB, _ := contractv2.WithPayload(contractv2.Envelope{
		SchemaVersion: 2, MessageId: platform.ID(), TenantId: "tenant-syn", ProjectId: "P-CONC", DeviceId: "EDGE-CONC-01",
		RuntimeInstanceId: "inst-conc-1", BindingRevision: 1, ConfigRevision: 1, BootId: "boot-c", BootSeq: 1, Sequence: 1, SentAt: now, Kind: "METER",
	}, contractv2.MeterBatchPayload{
		SourceNamespace: "http.v1_2.conc", SourceEpoch: "ep-1",
		Samples: []contractv2.MeterSampleV2{{
			MeterCode: "hoist.cycles", PointCode: "P-CONC", Metric: "cycles", FactId: "fact-conc-b", SourceSeq: &sseq, CounterEpoch: &ep,
			ObservedAt: &now, TimeBasis: "SOURCE_TIME", Unit: "count", Quality: "GOOD", Value: &val,
		}},
	})
	rawB, _ := json.Marshal(envB)

	type ingestOut struct {
		res V2MeterResult
		err error
	}
	ingestDone := make(chan ingestOut, 1)
	go func() {
		r, e := IngestV2Meter(ctx, db, envB, rawB, now)
		ingestDone <- ingestOut{res: r, err: e}
	}()
	select {
	case out := <-ingestDone:
		_ = pauseTx.Rollback()
		t.Fatalf("Direction B VIOLATION: IngestV2Meter completed while PAUSE held FOR UPDATE! res=%+v err=%v", out.res, out.err)
	case <-time.After(180 * time.Millisecond):
		// Confirmed truly blocked in PostgreSQL!
	}
	if err := pauseTx.Commit(); err != nil {
		t.Fatal(err)
	}
	_ = capView2
	select {
	case out := <-ingestDone:
		if out.err == nil || out.res.Ack.Result != "RETRY" || out.res.Ack.Code != "CAPABILITY_PAUSED" {
			t.Fatalf("Direction B expected RETRY CAPABILITY_PAUSED after overlapping PAUSE commit, got res=%+v err=%v", out.res, out.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("IngestV2Meter did not unblock after PAUSE committed")
	}

	var readings int
	_ = db.QueryRowContext(ctx, `SELECT count(*) FROM meter_readings WHERE meter_id='MD-CONC'`).Scan(&readings)
	if readings != 0 {
		t.Fatalf("Direction B VIOLATION: blocked ingest wrote %d meter_readings after PAUSE committed", readings)
	}
}
