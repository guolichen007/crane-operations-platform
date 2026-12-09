package metering

import (
	"context"
	"database/sql"
	"encoding/json"
	"sync"
	"testing"
	"time"

	contractv2 "github.com/guolichen007/crane-operations-platform/contracts/go/v2"
	"github.com/guolichen007/crane-operations-platform/internal/commissioning"
	"github.com/guolichen007/crane-operations-platform/internal/testsupport"
)

func strp(s string) *string { return &s }
func i64p(v int64) *int64   { return &v }

func TestExactDecimalAndWraparound(t *testing.T) {
	a, err := ParseExactNonNegative("0.1")
	if err != nil {
		t.Fatal(err)
	}
	b, err := ParseExactNonNegative("0.2")
	if err != nil {
		t.Fatal(err)
	}
	if sum := a.Add(b).String(); sum != "0.3" {
		t.Fatalf("0.1 + 0.2 = %s, want 0.3", sum)
	}
	// Reject negative, scientific notation, >6 fractional digits
	for _, bad := range []string{"-1", "1e5", "1.1234567", "NaN", "Infinity", ""} {
		if _, err := ParseExactNonNegative(bad); err == nil {
			t.Fatalf("expected rejection for %q", bad)
		}
	}
	// 16-bit counter wraparound: 65530 -> 10 => delta = (65536 - 65530) + 10 = 16
	prev, _ := ParseExactNonNegative("65530")
	curr, _ := ParseExactNonNegative("10")
	maxDelta, _ := ParseExactNonNegative("100")
	delta, ok := SingleWrapDelta(prev, curr, 16, maxDelta)
	if !ok || delta.String() != "16" {
		t.Fatalf("wraparound delta = %s ok=%v, want 16 true", delta.String(), ok)
	}
}

func seedV2MeterEnv(t *testing.T, db *sql.DB, now time.Time) (tenantID, projID, assetID, runtimeID string) {
	t.Helper()
	ctx := context.Background()
	tenantID, projID, assetID, runtimeID = "tenant-syn", "P-V2M", "ASSET-V2M-1", "EDGE-V2M-001"
	for _, stmt := range []string{
		`INSERT INTO tenants(id,name) VALUES('tenant-syn','Syn') ON CONFLICT DO NOTHING`,
		`INSERT INTO projects(id,tenant_id,name) VALUES('P-V2M','tenant-syn','V2 Meter Proj')`,
		`INSERT INTO asset_devices(id,project_id,display_name,lifecycle,asset_code) VALUES('ASSET-V2M-1','P-V2M','V2 Meter Crane','PLANNED','V2M-1')`,
		`INSERT INTO onboarding_source_rows(id,project_id,asset_id,source_filename,source_sha256,source_sheet,source_row,source_index,row_kind,group_name,item_name,raw,proposed)
VALUES('SR-1','P-V2M','ASSET-V2M-1','syn.xlsx',repeat('a',64),'S1',1,1,'OPERATION','G','Hoist Cycles','{}','{}'),
      ('SR-2','P-V2M','ASSET-V2M-1','syn.xlsx',repeat('a',64),'S1',2,2,'OPERATION','G','Daily Tonnes','{}','{}')`,
		`INSERT INTO telemetry_points(id,asset_id,point_code,name,mechanism,address_kind,raw_data_type,derived_type,unit,acquisition_source,confirmation_status,quality,source_row_id,reviewed_by,reviewed_at)
VALUES('TP-1','ASSET-V2M-1','P-HOIST','Hoist','Hoist','WORD','INT','EDGE_COUNT','count','PLC','CONFIRMED','VERIFIED','SR-1','owner',now()),
      ('TP-2','ASSET-V2M-1','P-TON','Tonnes','Op','WORD','FLOAT','DAILY_VALUE','t','PLC','CONFIRMED','VERIFIED','SR-2','owner',now())`,
		`INSERT INTO meter_definitions(id,asset_id,point_id,meter_code,metric,meter_kind,unit,scope,formula,status)
VALUES('MD-1','ASSET-V2M-1','TP-1','hoist.cycles','cycles','CUMULATIVE','count','ASSET','raw','ACTIVE'),
      ('MD-2','ASSET-V2M-1','TP-2','crane.daily_tonnes','production_tonnes','DAILY','t','ASSET','daily','ACTIVE')`,
	} {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("seed %s: %v", stmt, err)
		}
	}
	req := commissioning.Request{
		TenantId: tenantID,
		Entries: []commissioning.Entry{{
			RuntimeDeviceId: runtimeID, ProjectId: projID, AssetDeviceId: assetID,
			RuntimeInstanceId: "inst-1", SourceNamespace: "http.v1_2.syn", ProtocolVersion: 2, SyntheticFixture: true,
		}},
	}
	plan, err := commissioning.PlanRegistration(ctx, db, req)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := commissioning.Apply(ctx, db, req, plan.Digest, "owner", "r1"); err != nil {
		t.Fatal(err)
	}
	v, _ := commissioning.TransitionState(ctx, db, runtimeID, 1, commissioning.TransitionInput{ToState: commissioning.StatePrepared}, "owner", "r2", now)
	v, _ = commissioning.TransitionState(ctx, db, runtimeID, v.RowVersion, commissioning.TransitionInput{ToState: commissioning.StateApproved, EvidenceRef: "chk-m"}, "owner", "r3", now)
	_, err = commissioning.TransitionState(ctx, db, runtimeID, v.RowVersion, commissioning.TransitionInput{ToState: commissioning.StateDiagnostic}, "owner", "r4", now)
	if err != nil {
		t.Fatal(err)
	}
	return
}

func makeV2MeterEnv(t *testing.T, msgID string, seq int64, samples []contractv2.MeterSampleV2, now time.Time) (contractv2.Envelope, []byte) {
	t.Helper()
	env, err := contractv2.WithPayload(contractv2.Envelope{
		SchemaVersion: 2, MessageId: msgID, TenantId: "tenant-syn", ProjectId: "P-V2M", DeviceId: "EDGE-V2M-001",
		RuntimeInstanceId: "inst-1", BindingRevision: 1, ConfigRevision: 1, BootId: "boot-1", BootSeq: 1, Sequence: seq,
		SentAt: now, Kind: "METER",
	}, contractv2.MeterBatchPayload{
		SourceNamespace: "http.v1_2.syn", SourceEpoch: "ep-1", Samples: samples,
	})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(env)
	if err != nil {
		t.Fatal(err)
	}
	return env, raw
}

func TestV2ReliableMeteringDeduplicationTrustAndDailyT08T09(t *testing.T) {
	db := openIsolatedMeterDB(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	_, _, assetID, runtimeID := seedV2MeterEnv(t, db, now)

	// 1. Before C3 capability is activated, batch MUST be REJECTED (zero ledger writes, never STORED!)
	env0, raw0 := makeV2MeterEnv(t, "msg-unapproved", 1, []contractv2.MeterSampleV2{{
		MeterCode: "hoist.cycles", PointCode: "P-HOIST", Metric: "cycles", FactId: "f-0", SourceSeq: strp("1"),
		CounterEpoch: strp("ce-1"), ObservedAt: &now, TimeBasis: "SOURCE_TIME", Unit: "count", Quality: "GOOD", Value: strp("1000"),
	}}, now)
	r0, err := IngestV2Meter(ctx, db, env0, raw0, now)
	if err != nil || r0.Ack.Result != "REJECTED" || r0.Ack.Code != "CAPABILITY_NOT_ACTIVE" {
		t.Fatalf("unapproved meter batch: got %+v err=%v", r0, err)
	}

	// Activate C3 capabilities for both meters
	for _, mc := range []string{"hoist.cycles", "crane.daily_tonnes"} {
		if _, err := commissioning.SetCapability(ctx, db, runtimeID, 0, commissioning.CapabilityInput{
			CapabilityKey: commissioning.CapC3Meter(mc), State: commissioning.CapStateActive, EvidenceRef: "ev-c3",
		}, "owner", "req-cap", now); err != nil {
			t.Fatal(err)
		}
	}

	// 2. First cumulative reading establishes baseline (1000 -> acc=0)
	env1, raw1 := makeV2MeterEnv(t, "msg-1", 2, []contractv2.MeterSampleV2{{
		MeterCode: "hoist.cycles", PointCode: "P-HOIST", Metric: "cycles", FactId: "f-1", SourceSeq: strp("10"),
		CounterEpoch: strp("ce-1"), ObservedAt: &now, TimeBasis: "SOURCE_TIME", Unit: "count", Quality: "GOOD", Value: strp("1000"),
	}}, now)
	r1, err := IngestV2Meter(ctx, db, env1, raw1, now)
	if err != nil || r1.Ack.Result != "STORED" || r1.Ack.Duplicate {
		t.Fatalf("first reading: %+v err=%v", r1, err)
	}

	// 3. Same messageId + DIFFERENT payload => DIGEST_CONFLICT (original terminal receipt preserved!)
	env1Conflict, raw1Conflict := makeV2MeterEnv(t, "msg-1", 2, []contractv2.MeterSampleV2{{
		MeterCode: "hoist.cycles", PointCode: "P-HOIST", Metric: "cycles", FactId: "f-1b", SourceSeq: strp("11"),
		CounterEpoch: strp("ce-1"), ObservedAt: &now, TimeBasis: "SOURCE_TIME", Unit: "count", Quality: "GOOD", Value: strp("1500"),
	}}, now)
	rc, err := IngestV2Meter(ctx, db, env1Conflict, raw1Conflict, now)
	if err != nil || rc.Ack.Result != "REJECTED" || rc.Ack.Code != "DIGEST_CONFLICT" {
		t.Fatalf("digest conflict: %+v err=%v", rc, err)
	}

	// 4. Advance counter 1000 -> 1100 (acc=100), then repackage SAME factId f-2 into a NEW messageId!
	env2, raw2 := makeV2MeterEnv(t, "msg-2", 3, []contractv2.MeterSampleV2{{
		MeterCode: "hoist.cycles", PointCode: "P-HOIST", Metric: "cycles", FactId: "f-2", SourceSeq: strp("11"),
		CounterEpoch: strp("ce-1"), ObservedAt: &now, TimeBasis: "SOURCE_TIME", Unit: "count", Quality: "GOOD", Value: strp("1100"),
	}}, now)
	r2, err := IngestV2Meter(ctx, db, env2, raw2, now)
	if err != nil || r2.Ack.Result != "STORED" || r2.Stored != 1 {
		t.Fatalf("advance 1100: %+v err=%v", r2, err)
	}
	// Repackaged with new messageId msg-2-repack & new seq, SAME factId f-2 -> MUST NOT double count!
	env2Repack, raw2Repack := makeV2MeterEnv(t, "msg-2-repack", 4, []contractv2.MeterSampleV2{{
		MeterCode: "hoist.cycles", PointCode: "P-HOIST", Metric: "cycles", FactId: "f-2", SourceSeq: strp("11"),
		CounterEpoch: strp("ce-1"), ObservedAt: &now, TimeBasis: "SOURCE_TIME", Unit: "count", Quality: "GOOD", Value: strp("1100"),
	}}, now.Add(time.Second))
	r2r, err := IngestV2Meter(ctx, db, env2Repack, raw2Repack, now.Add(time.Second))
	if err != nil || r2r.Ack.Result != "STORED" || r2r.Duplicates != 1 || r2r.Stored != 0 {
		t.Fatalf("repackaged fact dedup failed: %+v err=%v", r2r, err)
	}

	// 5. Counter decrease 1100 -> 900 => DECREASE_PENDING; rising to 1200 MUST STAY DECREASE_PENDING (no auto-clear!)
	env3, raw3 := makeV2MeterEnv(t, "msg-3", 5, []contractv2.MeterSampleV2{{
		MeterCode: "hoist.cycles", PointCode: "P-HOIST", Metric: "cycles", FactId: "f-3", SourceSeq: strp("12"),
		CounterEpoch: strp("ce-1"), ObservedAt: &now, TimeBasis: "SOURCE_TIME", Unit: "count", Quality: "GOOD", Value: strp("900"),
	}}, now)
	if r3, err := IngestV2Meter(ctx, db, env3, raw3, now); err != nil || r3.Ack.Result != "STORED" {
		t.Fatalf("decrease 900: %+v err=%v", r3, err)
	}
	env4, raw4 := makeV2MeterEnv(t, "msg-4", 6, []contractv2.MeterSampleV2{{
		MeterCode: "hoist.cycles", PointCode: "P-HOIST", Metric: "cycles", FactId: "f-4", SourceSeq: strp("13"),
		CounterEpoch: strp("ce-1"), ObservedAt: &now, TimeBasis: "SOURCE_TIME", Unit: "count", Quality: "GOOD", Value: strp("1200"),
	}}, now)
	if r4, err := IngestV2Meter(ctx, db, env4, raw4, now); err != nil || r4.Ack.Result != "STORED" {
		t.Fatalf("post-decrease 1200: %+v err=%v", r4, err)
	}
	var trustSt, accTxt string
	if err := db.QueryRowContext(ctx, `SELECT trust_state, accumulated_text FROM meter_states WHERE meter_id='MD-1' AND source_mode='REAL'`).Scan(&trustSt, &accTxt); err != nil {
		t.Fatal(err)
	}
	if trustSt != "DECREASE_PENDING" || accTxt != "100" {
		t.Fatalf("REAL meter must stay DECREASE_PENDING with acc=100, got state=%s acc=%s", trustSt, accTxt)
	}

	// 6. Daily metric: yesterday FINAL, PROVISIONAL cannot overwrite FINAL, today view stays NULL (not yesterday!)
	yesterday := now.In(shanghai).AddDate(0, 0, -1).Format("2006-01-02")
	envD1, rawD1 := makeV2MeterEnv(t, "msg-d1", 7, []contractv2.MeterSampleV2{{
		MeterCode: "crane.daily_tonnes", PointCode: "P-TON", Metric: "production_tonnes", FactId: "fd-1",
		ObservedAt: &now, TimeBasis: "SOURCE_TIME", Unit: "t", Quality: "GOOD", Value: strp("88.25"),
		BusinessDate: strp(yesterday), Revision: i64p(1), Finality: strp("FINAL"),
	}}, now)
	if rd1, err := IngestV2Meter(ctx, db, envD1, rawD1, now); err != nil || rd1.Ack.Result != "STORED" {
		t.Fatalf("yesterday FINAL failed: %+v err=%v", rd1, err)
	}
	// Attempt to overwrite yesterday FINAL with PROVISIONAL rev 2 -> REJECTED!
	envD2, rawD2 := makeV2MeterEnv(t, "msg-d2", 8, []contractv2.MeterSampleV2{{
		MeterCode: "crane.daily_tonnes", PointCode: "P-TON", Metric: "production_tonnes", FactId: "fd-2",
		ObservedAt: &now, TimeBasis: "SOURCE_TIME", Unit: "t", Quality: "GOOD", Value: strp("10.0"),
		BusinessDate: strp(yesterday), Revision: i64p(2), Finality: strp("PROVISIONAL"),
	}}, now)
	if rd2, err := IngestV2Meter(ctx, db, envD2, rawD2, now); err != nil || rd2.Ack.Result != "REJECTED" || rd2.Ack.Code != "DAILY_FINAL_IMMUTABLE" {
		t.Fatalf("PROVISIONAL over FINAL must be REJECTED, got %+v err=%v", rd2, err)
	}
	// Views Meters() MUST return Today == nil (never yesterday's 88.25!)
	views, err := Meters(ctx, db, assetID)
	if err != nil {
		t.Fatal(err)
	}
	for _, mv := range views {
		if mv.Code == "crane.daily_tonnes" && mv.Today != nil {
			t.Fatalf("yesterday's daily value leaked as Today: %v", *mv.Today)
		}
	}

	// 7. Concurrent identical messageId delivery -> both succeed cleanly, zero deadlock!
	todayStr := now.In(shanghai).Format("2006-01-02")
	envConc, rawConc := makeV2MeterEnv(t, "msg-conc", 9, []contractv2.MeterSampleV2{{
		MeterCode: "crane.daily_tonnes", PointCode: "P-TON", Metric: "production_tonnes", FactId: "fd-conc",
		ObservedAt: &now, TimeBasis: "SOURCE_TIME", Unit: "t", Quality: "GOOD", Value: strp("12.5"),
		BusinessDate: strp(todayStr), Revision: i64p(1), Finality: strp("PROVISIONAL"),
	}}, now)
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, err := IngestV2Meter(ctx, db, envConc, rawConc, now)
			if err != nil || r.Ack.Result != "STORED" {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent ingest error: %v", err)
		}
	}
	// Now today view MUST show 12.5!
	views2, err := Meters(ctx, db, assetID)
	if err != nil {
		t.Fatal(err)
	}
	foundToday := false
	for _, mv := range views2 {
		if mv.Code == "crane.daily_tonnes" && mv.Today != nil && *mv.Today == 12.5 {
			foundToday = true
		}
	}
	if !foundToday {
		t.Fatalf("expected Today=12.5 after today ingest, got %+v", views2)
	}
}

// G04: End-to-end exact integer precision above IEEE-754 2^53 (9007199254740993 -> 9007199254740998)
// through JSON -> Go ExactDecimal -> PostgreSQL numeric -> API MeterView (LastRawText / AccumulatedText).
func TestV2ExactIntegerAbove2Pow53G04(t *testing.T) {
	db := openIsolatedMeterDB(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	_, _, assetID, runtimeID := seedV2MeterEnv(t, db, now)
	if _, err := commissioning.SetCapability(ctx, db, runtimeID, 0, commissioning.CapabilityInput{
		CapabilityKey: commissioning.CapC3Meter("hoist.cycles"), State: commissioning.CapStateActive, EvidenceRef: "ev-g04",
	}, "owner", "req-g04", now); err != nil {
		t.Fatal(err)
	}

	envA, rawA := makeV2MeterEnv(t, "msg-big-1", 1, []contractv2.MeterSampleV2{{
		MeterCode: "hoist.cycles", PointCode: "P-HOIST", Metric: "cycles", FactId: "f-big-1", SourceSeq: strp("1"),
		CounterEpoch: strp("ce-big"), ObservedAt: &now, TimeBasis: "SOURCE_TIME", Unit: "count", Quality: "GOOD", Value: strp("9007199254740993"),
	}}, now)
	if r, err := IngestV2Meter(ctx, db, envA, rawA, now); err != nil || r.Ack.Result != "STORED" {
		t.Fatalf("big-1 failed: %+v err=%v", r, err)
	}
	envB, rawB := makeV2MeterEnv(t, "msg-big-2", 2, []contractv2.MeterSampleV2{{
		MeterCode: "hoist.cycles", PointCode: "P-HOIST", Metric: "cycles", FactId: "f-big-2", SourceSeq: strp("2"),
		CounterEpoch: strp("ce-big"), ObservedAt: &now, TimeBasis: "SOURCE_TIME", Unit: "count", Quality: "GOOD", Value: strp("9007199254740998"),
	}}, now.Add(time.Second))
	if r, err := IngestV2Meter(ctx, db, envB, rawB, now.Add(time.Second)); err != nil || r.Ack.Result != "STORED" {
		t.Fatalf("big-2 failed: %+v err=%v", r, err)
	}

	views, err := Meters(ctx, db, assetID)
	if err != nil {
		t.Fatal(err)
	}
	var checked bool
	for _, mv := range views {
		if mv.Code == "hoist.cycles" {
			checked = true
			if mv.LastRawText == nil || *mv.LastRawText != "9007199254740998" {
				t.Fatalf("LastRawText = %v, want exact 9007199254740998", mv.LastRawText)
			}
			if mv.AccumulatedText == nil || *mv.AccumulatedText != "5" {
				t.Fatalf("AccumulatedText = %v, want exact 5", mv.AccumulatedText)
			}
		}
	}
	if !checked {
		t.Fatal("hoist.cycles not found in MeterView")
	}
}

func openIsolatedMeterDB(t *testing.T) *sql.DB {
	t.Helper()
	return testsupport.Database(t)
}
