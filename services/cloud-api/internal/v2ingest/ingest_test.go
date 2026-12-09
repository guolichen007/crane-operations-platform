package v2ingest_test

import (
	"context"
	"database/sql"
	"net/url"
	"os"
	"testing"
	"time"

	contractv2 "github.com/guolichen007/crane-operations-platform/contracts/go/v2"
	"github.com/guolichen007/crane-operations-platform/deploy/postgres/migrations"
	"github.com/guolichen007/crane-operations-platform/internal/commissioning"
	"github.com/guolichen007/crane-operations-platform/internal/platform"
	"github.com/guolichen007/crane-operations-platform/services/cloud-api/internal/v2ingest"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
)

func openDB(t *testing.T) *sql.DB {
	t.Helper()
	source := os.Getenv("A1_TEST_DATABASE_URL")
	if source == "" {
		t.Skip("requires isolated PostgreSQL (A1_TEST_DATABASE_URL)")
	}
	root, err := sql.Open("pgx", source)
	if err != nil {
		t.Fatal(err)
	}
	name := "crane_v2ing_" + platform.ID()
	if _, err := root.Exec(`CREATE DATABASE "` + name + `"`); err != nil {
		root.Close()
		t.Fatal(err)
	}
	u, _ := url.Parse(source)
	u.Path = "/" + name
	db, err := sql.Open("pgx", u.String())
	if err != nil {
		root.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		db.Close()
		_, _ = root.Exec(`DROP DATABASE "` + name + `" WITH (FORCE)`)
		root.Close()
	})
	goose.SetLogger(goose.NopLogger())
	goose.SetBaseFS(migrations.Files)
	_ = goose.SetDialect("postgres")
	if err := goose.UpContext(context.Background(), db, "."); err != nil {
		t.Fatal(err)
	}
	return db
}

func envV2(bootID string, bootSeq, seq int64, kind string, payload any, now time.Time) contractv2.Envelope {
	m, err := contractv2.WithPayload(contractv2.Envelope{
		SchemaVersion:     2,
		MessageId:         platform.ID(),
		TenantId:          "tenant-syn",
		ProjectId:         "P-SYN",
		DeviceId:          "EDGE-SYN-001",
		RuntimeInstanceId: "inst-1",
		BindingRevision:   1,
		ConfigRevision:    1,
		BootId:            bootID,
		BootSeq:           bootSeq,
		Sequence:          seq,
		SentAt:            now,
		Kind:              kind,
	}, payload)
	if err != nil {
		panic(err)
	}
	return m
}

func ptr[T any](v T) *T { return &v }

func TestSeparatedDomainsHeartbeatLWTFutureAndIsolationT05(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	t0 := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)

	for _, stmt := range []string{
		`INSERT INTO tenants(id,name) VALUES('tenant-syn','Syn') ON CONFLICT DO NOTHING`,
		`INSERT INTO projects(id,tenant_id,name) VALUES('P-SYN','tenant-syn','Syn Proj')`,
		`INSERT INTO asset_devices(id,project_id,display_name,lifecycle,asset_code) VALUES('ASSET-SYN-001','P-SYN','Crane 1','PLANNED','SYN-001')`,
	} {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	req := commissioning.Request{
		TenantId: "tenant-syn",
		Entries: []commissioning.Entry{{
			RuntimeDeviceId: "EDGE-SYN-001", ProjectId: "P-SYN", AssetDeviceId: "ASSET-SYN-001",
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
	v, err := commissioning.TransitionState(ctx, db, "EDGE-SYN-001", 1, commissioning.TransitionInput{ToState: commissioning.StatePrepared}, "owner", "r2", t0)
	if err != nil {
		t.Fatal(err)
	}
	v, err = commissioning.TransitionState(ctx, db, "EDGE-SYN-001", v.RowVersion, commissioning.TransitionInput{ToState: commissioning.StateApproved, EvidenceRef: "chk-1"}, "owner", "r3", t0)
	if err != nil {
		t.Fatal(err)
	}
	v, err = commissioning.TransitionState(ctx, db, "EDGE-SYN-001", v.RowVersion, commissioning.TransitionInput{ToState: commissioning.StateDiagnostic}, "owner", "r4", t0)
	if err != nil {
		t.Fatal(err)
	}

	// 1. New bootSeq=2 BIRTH arrives
	birth := envV2("boot-2", 2, 1, "BIRTH", contractv2.BirthPayload{
		EdgeHealth: "OK", ControllerHealth: "OK", SensorHealth: "OK", SoftwareVersion: "v2", SourceNamespace: "http.v1_2.syn",
	}, t0)
	if res, err := v2ingest.HandlePresence(ctx, db, birth, t0); err != nil || !res.Accepted {
		t.Fatalf("BIRTH failed: %+v err=%v", res, err)
	}

	// 2. Old LWT from bootSeq=1 MUST NOT close bootSeq=2 connection!
	oldLWT := envV2("boot-1", 1, 99, "LWT", contractv2.DeathPayload{Reason: "UNEXPECTED_DISCONNECT"}, t0.Add(time.Second))
	if res, err := v2ingest.HandlePresence(ctx, db, oldLWT, t0.Add(time.Second)); err != nil || res.Accepted {
		t.Fatalf("old LWT must be rejected as stale, got %+v err=%v", res, err)
	}

	// 3. Heartbeat with sequence=10 arrives BEFORE snapshot with sequence=5 -> snapshot MUST still be accepted!
	hb := envV2("boot-2", 2, 10, "HEARTBEAT", contractv2.HeartbeatPayload{
		EdgeHealth: "OK", ControllerHealth: "OK", SensorHealth: "OK", SubscriptionReady: true, LastSourceReadAt: &t0, SourceReadErrors: 0, OutboxDepth: 0,
	}, t0.Add(2*time.Second))
	if res, err := v2ingest.HandleHeartbeat(ctx, db, hb, t0.Add(2*time.Second)); err != nil || !res.Accepted {
		t.Fatalf("HEARTBEAT failed: %+v err=%v", res, err)
	}

	obsTime := t0.Add(1 * time.Second)
	snap := envV2("boot-2", 2, 5, "SNAPSHOT", contractv2.SnapshotPayload{
		SourceNamespace: "http.v1_2.syn",
		SourceEpoch:     "ep-1",
		Observations: []contractv2.Observation{
			{SignalCode: "position.x", ValueKind: "NUMBER", NumberValue: ptr(14.5), Unit: ptr("m"), Quality: "GOOD", ObservedAt: &obsTime, TimeBasis: "SOURCE_TIME"},
			{SignalCode: "position.y", ValueKind: "NUMBER", Quality: "MISSING", ObservedAt: nil, TimeBasis: "UNKNOWN"},
		},
	}, t0.Add(3*time.Second))
	if res, err := v2ingest.HandleSnapshot(ctx, db, snap, v2ingest.Config{}, t0.Add(3*time.Second)); err != nil || !res.Accepted || res.Stored != 2 {
		t.Fatalf("SNAPSHOT after higher-seq HEARTBEAT must succeed: %+v err=%v", res, err)
	}

	// 4. Subsequent HEARTBEAT MUST NOT refresh position.x observedAt or receivedAt!
	tLater := t0.Add(20 * time.Second)
	hb2 := envV2("boot-2", 2, 20, "HEARTBEAT", contractv2.HeartbeatPayload{
		EdgeHealth: "OK", ControllerHealth: "OK", SensorHealth: "OK", SubscriptionReady: true, LastSourceReadAt: &t0, SourceReadErrors: 0, OutboxDepth: 0,
	}, tLater)
	if _, err := v2ingest.HandleHeartbeat(ctx, db, hb2, tLater); err != nil {
		t.Fatal(err)
	}

	// 5. Future-clock snapshot MUST NOT overwrite valid latest position.x=14.5!
	futureObs := tLater.Add(10 * time.Minute)
	futureSnap := envV2("boot-2", 2, 25, "SNAPSHOT", contractv2.SnapshotPayload{
		SourceNamespace: "http.v1_2.syn",
		SourceEpoch:     "ep-1",
		Observations: []contractv2.Observation{
			{SignalCode: "position.x", ValueKind: "NUMBER", NumberValue: ptr(999.0), Unit: ptr("m"), Quality: "GOOD", ObservedAt: &futureObs, TimeBasis: "SOURCE_TIME"},
		},
	}, tLater.Add(time.Second))
	if _, err := v2ingest.HandleSnapshot(ctx, db, futureSnap, v2ingest.Config{}, tLater.Add(time.Second)); err != nil {
		t.Fatal(err)
	}

	diag, err := v2ingest.GetAssetDiagnostics(ctx, db, "ASSET-SYN-001", v2ingest.Config{}, tLater.Add(2*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if diag.Connection == nil || diag.Connection.Connectivity != "ONLINE" || !diag.Connection.SubscriptionReady {
		t.Fatalf("connection state unexpected: %+v", diag.Connection)
	}
	if len(diag.Observations) != 2 {
		t.Fatalf("observations len = %d, want 2", len(diag.Observations))
	}
	for _, o := range diag.Observations {
		if o.SignalCode == "position.x" {
			if o.NumberValue == nil || *o.NumberValue != 14.5 {
				t.Fatalf("position.x overwritten by future skew: %+v", o)
			}
			if !o.ObservedAt.Equal(obsTime) {
				t.Fatalf("position.x observedAt changed by heartbeat: got %v, want %v", o.ObservedAt, obsTime)
			}
		}
		if o.SignalCode == "position.y" && (o.Quality != "MISSING" || o.ObservedAt != nil) {
			t.Fatalf("position.y must stay MISSING/null: %+v", o)
		}
	}

	// 6. Diagnostic data MUST NOT touch V1 device_shadow or meter_states!
	var shadowCnt, meterCnt int
	_ = db.QueryRowContext(ctx, `SELECT count(*) FROM device_shadow WHERE device_id='EDGE-SYN-001'`).Scan(&shadowCnt)
	_ = db.QueryRowContext(ctx, `SELECT count(*) FROM meter_states WHERE runtime_device_id='EDGE-SYN-001'`).Scan(&meterCnt)
	if shadowCnt != 0 || meterCnt != 0 {
		t.Fatalf("diagnostic data leaked into V1 shadow (%d) or meter_states (%d)", shadowCnt, meterCnt)
	}

	// 7. Bounded cursor-paginated history works without WATCH!
	page1, err := v2ingest.ListDiagnosticHistory(ctx, db, "ASSET-SYN-001", v2ingest.HistoryFilter{SignalCode: "position.x", Limit: 1})
	if err != nil || len(page1.Items) != 1 || page1.NextCursor == nil {
		t.Fatalf("history page1 unexpected: %+v err=%v", page1, err)
	}
	page2, err := v2ingest.ListDiagnosticHistory(ctx, db, "ASSET-SYN-001", v2ingest.HistoryFilter{SignalCode: "position.x", Cursor: *page1.NextCursor, Limit: 1})
	if err != nil || len(page2.Items) != 1 || page2.Items[0].ID == page1.Items[0].ID {
		t.Fatalf("history page2 unexpected: %+v err=%v", page2, err)
	}

	// 8. Stale connection freshness window -> connectivity becomes UNKNOWN (not falsely ONLINE)
	diagStale, err := v2ingest.GetAssetDiagnostics(ctx, db, "ASSET-SYN-001", v2ingest.Config{}, tLater.Add(10*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if diagStale.Connection.Connectivity != "UNKNOWN" {
		t.Fatalf("stale connection connectivity = %s, want UNKNOWN", diagStale.Connection.Connectivity)
	}
}
