package v2ingest_test

import (
	"context"
	"testing"
	"time"

	contractv2 "github.com/guolichen007/crane-operations-platform/contracts/go/v2"
	"github.com/guolichen007/crane-operations-platform/internal/commissioning"
	"github.com/guolichen007/crane-operations-platform/internal/platform"
	"github.com/guolichen007/crane-operations-platform/internal/testsupport"
	"github.com/guolichen007/crane-operations-platform/services/cloud-api/internal/v2ingest"
)

// R06 + R09: Retained BIRTH never reports ONLINE; connection fence Will closes current generation
// and stale old Will cannot close a newer generation; future-skewed observation never shows FRESH.
func TestRF03R06RetainedBirthConnectionFenceAndR09FutureFreshness(t *testing.T) {
	db := testsupport.Database(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	for _, stmt := range []string{
		`INSERT INTO tenants(id,name) VALUES('tenant-syn','Syn') ON CONFLICT DO NOTHING`,
		`INSERT INTO projects(id,tenant_id,name) VALUES('P-R06','tenant-syn','R06 Proj')`,
		`INSERT INTO asset_devices(id,project_id,display_name,lifecycle,asset_code) VALUES('ASSET-R06','P-R06','R06 Crane','PLANNED','R06-1')`,
	} {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	req := commissioning.Request{
		TenantId: "tenant-syn",
		Entries: []commissioning.Entry{{
			RuntimeDeviceId: "EDGE-R06-01", ProjectId: "P-R06", AssetDeviceId: "ASSET-R06",
			RuntimeInstanceId: "inst-r06-1", SourceNamespace: "http.v1_2.syn", ProtocolVersion: 2, SyntheticFixture: true,
		}},
	}
	plan, _ := commissioning.PlanRegistration(ctx, db, req)
	_, _ = commissioning.Apply(ctx, db, req, plan.Digest, "owner", "r1")
	v, _ := commissioning.TransitionState(ctx, db, "EDGE-R06-01", 1, commissioning.TransitionInput{ToState: commissioning.StatePrepared}, "owner", "r2", now)
	v, _ = commissioning.TransitionState(ctx, db, "EDGE-R06-01", v.RowVersion, commissioning.TransitionInput{ToState: commissioning.StateApproved, EvidenceRef: "ev"}, "owner", "r3", now)
	_, _ = commissioning.TransitionState(ctx, db, "EDGE-R06-01", v.RowVersion, commissioning.TransitionInput{ToState: commissioning.StateDiagnostic}, "owner", "r4", now)

	makeEnv := func(kind string, seq int64, payload any) contractv2.Envelope {
		env, err := contractv2.WithPayload(contractv2.Envelope{
			SchemaVersion: 2, MessageId: platform.ID(), TenantId: "tenant-syn", ProjectId: "P-R06", DeviceId: "EDGE-R06-01",
			RuntimeInstanceId: "inst-r06-1", BindingRevision: 1, ConfigRevision: 1, BootId: "boot-r06", BootSeq: 1, Sequence: seq, SentAt: now, Kind: kind,
		}, payload)
		if err != nil {
			t.Fatal(err)
		}
		return env
	}

	// 1. Retained BIRTH after empty DB recovery MUST set connectivity='UNKNOWN', NOT 'ONLINE'!
	birthRet := makeEnv("BIRTH", 1, contractv2.BirthPayload{
		EdgeHealth: "OK", ControllerHealth: "OK", SensorHealth: "OK", SoftwareVersion: "v2", SourceNamespace: "http.v1_2.syn",
	})
	if res, err := v2ingest.HandlePresenceWithOptions(ctx, db, birthRet, now, true); err != nil || !res.Accepted {
		t.Fatalf("retained BIRTH failed: %+v err=%v", res, err)
	}
	diag, err := v2ingest.GetAssetDiagnostics(ctx, db, "ASSET-R06", v2ingest.Config{}, now)
	if err != nil || diag.Connection == nil || diag.Connection.Connectivity != "UNKNOWN" {
		t.Fatalf("R06 VIOLATION: retained BIRTH must keep connectivity=UNKNOWN, got %+v err=%v", diag.Connection, err)
	}

	// 2. Fresh non-retained HEARTBEAT (seq=2) establishes ONLINE.
	hb := makeEnv("HEARTBEAT", 2, contractv2.HeartbeatPayload{
		EdgeHealth: "OK", ControllerHealth: "OK", SensorHealth: "OK", SubscriptionReady: true,
	})
	if res, err := v2ingest.HandleHeartbeat(ctx, db, hb, now.Add(time.Second)); err != nil || !res.Accepted {
		t.Fatalf("fresh HEARTBEAT failed: %+v err=%v", res, err)
	}
	diag, _ = v2ingest.GetAssetDiagnostics(ctx, db, "ASSET-R06", v2ingest.Config{}, now.Add(time.Second))
	if diag.Connection.Connectivity != "ONLINE" {
		t.Fatalf("fresh HEARTBEAT should transition to ONLINE, got %+v", diag.Connection)
	}

	// 3. Generation-1 reserved Will (seq = 1<<28) closes generation 1 cleanly even after heartbeats!
	const fenceBlock = int64(1 << 28)
	will1 := makeEnv("LWT", fenceBlock, contractv2.DeathPayload{Reason: "UNEXPECTED_DISCONNECT"})
	if res, err := v2ingest.HandlePresenceWithOptions(ctx, db, will1, now.Add(2*time.Second), false); err != nil || !res.Accepted {
		t.Fatalf("current generation Will must be accepted, got %+v err=%v", res, err)
	}
	diag, _ = v2ingest.GetAssetDiagnostics(ctx, db, "ASSET-R06", v2ingest.Config{}, now.Add(2*time.Second))
	if diag.Connection.Connectivity != "OFFLINE" {
		t.Fatalf("current Will should mark OFFLINE, got %+v", diag.Connection)
	}

	// 4. Generation-2 fast reconnect BIRTH (seq = 1<<28 + 1) marks ONLINE; replayed old Will-1 (1<<28) is REJECTED!
	birth2 := makeEnv("BIRTH", fenceBlock+1, contractv2.BirthPayload{
		EdgeHealth: "OK", ControllerHealth: "OK", SensorHealth: "OK", SoftwareVersion: "v2", SourceNamespace: "http.v1_2.syn",
	})
	if res, err := v2ingest.HandlePresenceWithOptions(ctx, db, birth2, now.Add(3*time.Second), false); err != nil || !res.Accepted {
		t.Fatalf("gen-2 BIRTH failed: %+v err=%v", res, err)
	}
	if res, err := v2ingest.HandlePresenceWithOptions(ctx, db, will1, now.Add(4*time.Second), false); err != nil || res.Accepted || res.Code != "STALE_CONNECTION_ORDER" {
		t.Fatalf("stale gen-1 Will must be rejected after gen-2 BIRTH, got %+v err=%v", res, err)
	}
	diag, _ = v2ingest.GetAssetDiagnostics(ctx, db, "ASSET-R06", v2ingest.Config{}, now.Add(4*time.Second))
	if diag.Connection.Connectivity != "ONLINE" {
		t.Fatalf("stale Will must NOT knock gen-2 offline, got %+v", diag.Connection)
	}

	// 5. R09: Future-skewed observation (first reading) must be UNCERTAIN quality AND UNKNOWN freshness (NEVER FRESH!).
	futureTS := now.Add(10 * time.Minute)
	val := 42.0
	snap := makeEnv("SNAPSHOT", 10, contractv2.SnapshotPayload{
		SourceNamespace: "http.v1_2.syn", SourceEpoch: "ep-1",
		Observations: []contractv2.Observation{{
			SignalCode: "position.x", ValueKind: "NUMBER", NumberValue: &val,
			Quality: "GOOD", ObservedAt: &futureTS, TimeBasis: "SOURCE_TIME",
		}},
	})
	if res, err := v2ingest.HandleSnapshot(ctx, db, snap, v2ingest.Config{}, now); err != nil || !res.Accepted {
		t.Fatalf("future snapshot failed: %+v err=%v", res, err)
	}
	diag, _ = v2ingest.GetAssetDiagnostics(ctx, db, "ASSET-R06", v2ingest.Config{}, now)
	if len(diag.Observations) != 1 || diag.Observations[0].Quality != "UNCERTAIN" || diag.Observations[0].Freshness == "FRESH" {
		t.Fatalf("R09 VIOLATION: future-skew observation must be UNCERTAIN and NOT FRESH, got %+v", diag.Observations)
	}
}
