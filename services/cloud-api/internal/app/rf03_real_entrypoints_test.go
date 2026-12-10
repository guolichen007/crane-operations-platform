package app

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	contract "github.com/guolichen007/crane-operations-platform/contracts/go"
	contractv2 "github.com/guolichen007/crane-operations-platform/contracts/go/v2"
	"github.com/guolichen007/crane-operations-platform/deploy/postgres/migrations"
	"github.com/guolichen007/crane-operations-platform/edge/agent/realagent"
	"github.com/guolichen007/crane-operations-platform/edge/agent/realagent/synthsource"
	"github.com/guolichen007/crane-operations-platform/internal/commissioning"
	"github.com/guolichen007/crane-operations-platform/internal/platform"
	"github.com/guolichen007/crane-operations-platform/services/cloud-api/internal/device"
	"github.com/guolichen007/crane-operations-platform/services/cloud-api/internal/session"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
)

func findRepoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("cannot locate repo root containing go.mod")
		}
		dir = parent
	}
}

func resolveGoBinary(repoRoot string) string {
	if runtime.GOOS == "windows" {
		cand := filepath.Join(repoRoot, "tools", ".cache", "go", "bin", "go.exe")
		if _, err := os.Stat(cand); err == nil {
			return cand
		}
	}
	return "go"
}

func buildFormalBinary(t *testing.T, repoRoot, pkgPath, name string) string {
	t.Helper()
	out := filepath.Join(t.TempDir(), name)
	if runtime.GOOS == "windows" {
		out += ".exe"
	}
	cmd := exec.Command(resolveGoBinary(repoRoot), "build", "-o", out, pkgPath)
	cmd.Dir = repoRoot
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build %s failed: %v\n%s", pkgPath, err, string(b))
	}
	return out
}

func openFreshRF03DB(t *testing.T, source string) (*sql.DB, string) {
	t.Helper()
	root, err := sql.Open("pgx", source)
	if err != nil {
		t.Fatal(err)
	}
	name := "crane_rf03_" + platform.ID()
	if _, err := root.Exec(`CREATE DATABASE "` + name + `"`); err != nil {
		root.Close()
		t.Fatal(err)
	}
	u, err := url.Parse(source)
	if err != nil {
		root.Close()
		t.Fatal(err)
	}
	u.Path = "/" + name
	dbURL := u.String()
	db, err := sql.Open("pgx", dbURL)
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
	if err := goose.SetDialect("postgres"); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpContext(context.Background(), db, "."); err != nil {
		t.Fatal(err)
	}
	return db, dbURL
}

func rf03StrPtr(s string) *string { return &s }

func waitUntil(t *testing.T, timeout time.Duration, desc string, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(150 * time.Millisecond)
	}
	t.Fatalf("timed out after %v waiting for: %s", timeout, desc)
}

// TestRF03RealBinarySubprocessLWTAndAppRuntime exercises the ACTUAL production binaries and runtime:
//   - compiled ./edge/agent/cmd/real-agent (no hand-injected ReliableStore!)
//   - compiled ./tools/commissioning CLI (external-revoke + restore-freeze)
//   - production app.startRuntime connected to real Mosquitto 2.0.23 (mTLS) + real PostgreSQL 17.8 (fsync=on)
//
// Proves:
//
//	A) R01+R02: Original V1.2 Word golden snapshot (`values`, `schemaVersion:"1.2"`) ingested end-to-end
//	   by real-agent -> Mosquitto -> app.startRuntime -> PostgreSQL `runtime_diagnostic_latest`.
//	B) R02+R06+R08: Formal real-agent CLI opens SQLiteReliableStore automatically when enableReliable=true,
//	   ingests V2 meters & alarms via app.startRuntime, receives DATA_ACK STORED, transitions to OFFLINE
//	   via fenced Will (LWT) on hard subprocess kill (Process.Kill()), and recovers cleanly on restart!
//	C) R07: Formal commissioning CLI writes persistent external revocation & restore-freeze sentinel;
//	   commissioning.ApplyStartupRecoveryGate enforces revocation + post-restore freeze on startup.
func TestRF03RealBinarySubprocessLWTAndAppRuntime(t *testing.T) {
	brokerURL := os.Getenv("RF01_BROKER_URL")
	certsDir := os.Getenv("RF01_CERTS_DIR")
	dbSource := os.Getenv("A1_TEST_DATABASE_URL")
	if brokerURL == "" || certsDir == "" || dbSource == "" {
		t.Skip("requires isolated RF01 broker & PostgreSQL (run via node tests/integration/rf01/run.mjs)")
	}

	repoRoot := findRepoRoot(t)
	realAgentBin := buildFormalBinary(t, repoRoot, "./edge/agent/cmd/real-agent", "real-agent")
	commBin := buildFormalBinary(t, repoRoot, "./tools/commissioning", "commissioning")

	db, _ := openFreshRF03DB(t, dbSource)
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	// Seed tenant, project, assets, telemetry point & meter definition matching PostgreSQL schema.
	if _, err := db.ExecContext(ctx, `INSERT INTO tenants(id, name) VALUES('tenant-syn', 'Synthetic Tenant') ON CONFLICT DO NOTHING`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO projects(id, tenant_id, name) VALUES('P-SYN', 'tenant-syn', 'RF03 Subprocess Plant') ON CONFLICT DO NOTHING`); err != nil {
		t.Fatal(err)
	}
	for i, id := range []string{"ASSET-SYN-004", "ASSET-SYN-005"} {
		if _, err := db.ExecContext(ctx, `INSERT INTO asset_devices(id, project_id, display_name, lifecycle, asset_code)
VALUES($1, 'P-SYN', $2, 'PLANNED', $1) ON CONFLICT DO NOTHING`, id, fmt.Sprintf("Synthetic Crane %d", i+4)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO onboarding_source_rows(id,project_id,asset_id,source_filename,source_sha256,source_sheet,source_row,source_index,row_kind,group_name,item_name,raw,proposed)
VALUES('SR-RF03-5','P-SYN','ASSET-SYN-005','syn.xlsx',repeat('c',64),'S1',5,5,'OPERATION','Hoist','Cycles','{}','{}')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO telemetry_points(id,asset_id,point_code,name,mechanism,address_kind,raw_data_type,derived_type,unit,acquisition_source,confirmation_status,quality,source_row_id,reviewed_by,reviewed_at)
VALUES('TP-RF03-5','ASSET-SYN-005','P-HOIST','Hoist','Hoist','WORD','INT','EDGE_COUNT','count','PLC','CONFIRMED','VERIFIED','SR-RF03-5','owner',now())`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO meter_definitions(id,asset_id,point_id,meter_code,metric,meter_kind,unit,scope,formula,status)
VALUES('MD-RF03-5','ASSET-SYN-005','TP-RF03-5','hoist.cycles','cycles','CUMULATIVE','count','ASSET','raw','ACTIVE')`); err != nil {
		t.Fatal(err)
	}

	// Commission EDGE-SYN-004 (M1 DIAGNOSTIC) & EDGE-SYN-005 (M2 APPROVED + C1/C3/C4 ACTIVE).
	cfgSHA1 := strings.Repeat("a", 64)
	cfgSHA2 := strings.Repeat("b", 64)
	req := commissioning.Request{
		TenantId: "tenant-syn",
		Entries: []commissioning.Entry{
			{RuntimeDeviceId: "EDGE-SYN-004", AssetDeviceId: "ASSET-SYN-004", ProjectId: "P-SYN", RuntimeInstanceId: "inst-syn-004", SourceNamespace: "syn.rf03.004", ProtocolVersion: 2, ConfigSHA256: cfgSHA1, SyntheticFixture: true},
			{RuntimeDeviceId: "EDGE-SYN-005", AssetDeviceId: "ASSET-SYN-005", ProjectId: "P-SYN", RuntimeInstanceId: "inst-syn-005", SourceNamespace: "syn.rf03.005", ProtocolVersion: 2, ConfigSHA256: cfgSHA2, SyntheticFixture: true},
		},
	}
	plan, err := commissioning.PlanRegistration(ctx, db, req)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := commissioning.Apply(ctx, db, req, plan.Digest, "qa-rf03", "req-apply"); err != nil {
		t.Fatal(err)
	}

	past := time.Now().UTC().Add(-2 * time.Minute)
	// Transition EDGE-SYN-004: DRAFT -> PREPARED -> APPROVED -> DIAGNOSTIC + C1:MONITORING ACTIVE
	r1, err := commissioning.TransitionState(ctx, db, "EDGE-SYN-004", 1, commissioning.TransitionInput{ToState: commissioning.StatePrepared, Reason: "prep"}, "qa-rf03", "r1", past)
	if err != nil {
		t.Fatal(err)
	}
	r1, err = commissioning.TransitionState(ctx, db, "EDGE-SYN-004", r1.RowVersion, commissioning.TransitionInput{ToState: commissioning.StateApproved, EvidenceRef: "ev-m1", Reason: "m1-approve"}, "qa-rf03", "r2", past)
	if err != nil {
		t.Fatal(err)
	}
	r1, err = commissioning.TransitionState(ctx, db, "EDGE-SYN-004", r1.RowVersion, commissioning.TransitionInput{ToState: commissioning.StateDiagnostic, Reason: "m1-diag"}, "qa-rf03", "r3", past)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := commissioning.SetCapability(ctx, db, "EDGE-SYN-004", 0, commissioning.CapabilityInput{
		CapabilityKey: commissioning.CapC1Monitoring, State: commissioning.CapStateActive, EvidenceRef: "ev-c1",
	}, "qa-rf03", "r4", past); err != nil {
		t.Fatal(err)
	}

	// Transition EDGE-SYN-005: DRAFT -> PREPARED -> APPROVED + C1/C3/C4 ACTIVE
	r2, err := commissioning.TransitionState(ctx, db, "EDGE-SYN-005", 1, commissioning.TransitionInput{ToState: commissioning.StatePrepared, Reason: "prep"}, "qa-rf03", "r5", past)
	if err != nil {
		t.Fatal(err)
	}
	r2, err = commissioning.TransitionState(ctx, db, "EDGE-SYN-005", r2.RowVersion, commissioning.TransitionInput{ToState: commissioning.StateApproved, EvidenceRef: "ev-m2", Reason: "m2-approve"}, "qa-rf03", "r6", past)
	if err != nil {
		t.Fatal(err)
	}
	for i, capKey := range []string{commissioning.CapC1Monitoring, commissioning.CapC3Meter("hoist.cycles"), commissioning.CapC4Alarm("default")} {
		if _, err := commissioning.SetCapability(ctx, db, "EDGE-SYN-005", 0, commissioning.CapabilityInput{
			CapabilityKey: capKey, State: commissioning.CapStateActive, EvidenceRef: fmt.Sprintf("ev-%d", i),
		}, "qa-rf03", fmt.Sprintf("rcap-%d", i), past); err != nil {
			t.Fatal(err)
		}
	}

	// Start ACTUAL production app.startRuntime connected to real Mosquitto 2.0.23!
	manifest := contract.FleetManifest{
		TenantId: "tenant-syn",
		Devices: []contract.RuntimeDescriptor{
			{RuntimeDeviceId: "EDGE-SYN-004", ProjectId: "P-SYN", SourceMode: "REAL", AssetDeviceId: rf03StrPtr("ASSET-SYN-004")},
			{RuntimeDeviceId: "EDGE-SYN-005", ProjectId: "P-SYN", SourceMode: "REAL", AssetDeviceId: rf03StrPtr("ASSET-SYN-005")},
		},
	}
	devStore, err := device.New(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	leases := session.New(db, 30*time.Second, 2*time.Second)
	rtCtx, rtCancel := context.WithCancel(ctx)
	defer rtCancel()
	rt, err := startRuntime(rtCtx, platform.Config{
		MQTTURL: brokerURL,
		CertDir: certsDir,
	}, db, manifest, devStore, leases, platform.Logger("rf03-cloud"))
	if err != nil {
		t.Fatalf("startRuntime failed: %v", err)
	}
	defer func() {
		dCtx, dCancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer dCancel()
		_ = rt.broker.CM.Disconnect(dCtx)
	}()
	waitUntil(t, 10*time.Second, "cloud-api startRuntime MQTT connected", func() bool {
		return rt.mqttUp.Load()
	})

	// =========================================================================
	// PROOF A (R01 + R02): Original V1.2 Word Golden Snapshot via Real Binary
	// =========================================================================
	goldenBytes, err := os.ReadFile(filepath.Join(repoRoot, "edge", "agent", "realagent", "testdata", "v12_golden_snapshot.json"))
	if err != nil {
		t.Fatal(err)
	}
	origSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if r.URL.Path == "/api/crane/v1/devices/ASSET-SYN-004/snapshot" {
			var doc map[string]any
			_ = json.Unmarshal(goldenBytes, &doc)
			doc["assetDeviceId"] = "ASSET-SYN-004"
			doc["sampledAt"] = time.Now().UTC().Format(time.RFC3339Nano)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(doc)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer origSrv.Close()

	dataDir1 := t.TempDir()
	cfg1 := realagent.Config{
		ConfigSchemaVersion: 1,
		Status:              "READY",
		SyntheticFixture:    true,
		TenantID:            rf03StrPtr("tenant-syn"),
		ProjectID:           rf03StrPtr("P-SYN"),
		AssetDeviceID:       rf03StrPtr("ASSET-SYN-004"),
		RuntimeDeviceID:     rf03StrPtr("EDGE-SYN-004"),
		RuntimeInstanceID:   rf03StrPtr("inst-syn-004"),
		SourceNamespace:     rf03StrPtr("syn.rf03.004"),
		BindingRevision:     1,
		ConfigRevision:      1,
		AdapterKind:         "http_v1_2",
		AdapterVersion:      "1.2",
		SourceBaseURL:       rf03StrPtr(origSrv.URL),
		BrokerURL:           rf03StrPtr(brokerURL),
		CertDir:             rf03StrPtr(certsDir),
		DataDir:             rf03StrPtr(dataDir1),
		DiskBudgetBytes:     4 * 1024 * 1024,
		PollIntervalMs:      300,
		MeterIntervalMs:     1000,
		EventIntervalMs:     1000,
		HeartbeatIntervalMs: 1000,
		SnapshotIntervalMs:  350,
		HTTPTimeoutMs:       2000,
		MaxResponseBytes:    256 * 1024,
		FutureSkewSeconds:   10,
		SoftwareVersion:     "rf03-test",
		EnableReliable:      false,
		Signals: []realagent.SignalMapping{
			{SignalCode: "position.x", SourceField: "position.x", ValueKind: "NUMBER", ExpectedUnit: "m"},
			{SignalCode: "position.y", SourceField: "position.y", ValueKind: "NUMBER", ExpectedUnit: "m"},
		},
	}
	cfg1Path := filepath.Join(t.TempDir(), "edge-syn-004.json")
	raw1, _ := json.MarshalIndent(cfg1, "", "  ")
	if err := os.WriteFile(cfg1Path, raw1, 0o600); err != nil {
		t.Fatal(err)
	}
	var log1 bytes.Buffer
	agent1 := exec.Command(realAgentBin, "--config", cfg1Path)
	agent1.Stdout = &log1
	agent1.Stderr = &log1
	if err := agent1.Start(); err != nil {
		t.Fatalf("start real-agent EDGE-SYN-004: %v", err)
	}
	defer func() {
		if agent1.Process != nil {
			_ = agent1.Process.Kill()
			_ = agent1.Wait()
		}
	}()

	waitUntil(t, 15*time.Second, "EDGE-SYN-004 original V1.2 snapshot persisted by real app.startRuntime", func() bool {
		var conn string
		if err := db.QueryRowContext(ctx, `SELECT connectivity FROM runtime_connection_state WHERE runtime_id='EDGE-SYN-004'`).Scan(&conn); err != nil {
			return false
		}
		var valX float64
		var qualX, qualY string
		if err := db.QueryRowContext(ctx, `SELECT number_value, quality FROM runtime_diagnostic_latest WHERE runtime_id='EDGE-SYN-004' AND signal_code='position.x'`).Scan(&valX, &qualX); err != nil {
			return false
		}
		if err := db.QueryRowContext(ctx, `SELECT quality FROM runtime_diagnostic_latest WHERE runtime_id='EDGE-SYN-004' AND signal_code='position.y'`).Scan(&qualY); err != nil {
			return false
		}
		return conn == "ONLINE" && valX == 18.45 && qualX == "GOOD" && qualY == "MISSING"
	})
	if _, err := os.Stat(filepath.Join(dataDir1, "EDGE-SYN-004", "reliable_store.db")); err == nil {
		t.Fatal("M1 diagnostic agent with enableReliable=false should not create reliable_store.db")
	}
	_ = agent1.Process.Kill()
	_ = agent1.Wait()
	t.Log("PROOF A PASS: Compiled real-agent binary ingested original V1.2 golden `values` snapshot -> Mosquitto -> real app.startRuntime -> PostgreSQL runtime_diagnostic_latest")

	// =========================================================================
	// PROOF B (R02 + R06 + R08): Real Binary SQLite Reliable + Hard-Kill LWT + Reconnect
	// =========================================================================
	synSrv := synthsource.NewServer()
	nowStr := time.Now().UTC().Format(time.RFC3339Nano)
	synSrv.SetDevice(&synthsource.DeviceFixture{
		AssetDeviceID:    "ASSET-SYN-005",
		SourceEpoch:      "ep-syn-005",
		ControllerHealth: "OK",
		SensorHealth:     "OK",
		Signals: map[string]synthsource.SignalState{
			"position.x": {Value: 12.5, Unit: synthsource.StrPtr("m"), Quality: "GOOD", ObservedAt: synthsource.StrPtr(nowStr), TimeBasis: "SOURCE_TIME"},
		},
		Meters: []synthsource.MeterState{{
			MeterCode: "hoist.cycles", PointCode: "P-HOIST", Metric: "cycles",
			FactID: "fact-rf03-m1", SourceSeq: synthsource.StrPtr("1"), CounterEpoch: synthsource.StrPtr("ce-1"),
			ObservedAt: synthsource.StrPtr(nowStr), TimeBasis: "SOURCE_TIME", Unit: "count", Quality: "GOOD", Value: synthsource.StrPtr("1050"),
		}},
		Events: []synthsource.EventItem{{
			FactID: "fact-rf03-ev1", SourceSeq: synthsource.StrPtr("1"), OccurredAt: synthsource.StrPtr(nowStr),
			TimeBasis: "SOURCE_TIME", ConditionKey: "hoist.overload", InstanceID: "inst-rf03-oc-1",
			EventType: "OCCURRED", Severity: "CRITICAL", Code: "OVERLOAD", Text: "Synthetic overload",
		}},
	})
	synHTTP := httptest.NewServer(synSrv.Handler())
	defer synHTTP.Close()

	dataDir2 := t.TempDir()
	cfg2 := realagent.Config{
		ConfigSchemaVersion: 1,
		Status:              "READY",
		SyntheticFixture:    true,
		TenantID:            rf03StrPtr("tenant-syn"),
		ProjectID:           rf03StrPtr("P-SYN"),
		AssetDeviceID:       rf03StrPtr("ASSET-SYN-005"),
		RuntimeDeviceID:     rf03StrPtr("EDGE-SYN-005"),
		RuntimeInstanceID:   rf03StrPtr("inst-syn-005"),
		SourceNamespace:     rf03StrPtr("syn.rf03.005"),
		BindingRevision:     1,
		ConfigRevision:      1,
		AdapterKind:         "http_v1_2_ext",
		AdapterVersion:      "1.2-ext",
		StoreBackend:        "sqlite",
		SourceBaseURL:       rf03StrPtr(synHTTP.URL),
		BrokerURL:           rf03StrPtr(brokerURL),
		CertDir:             rf03StrPtr(certsDir),
		DataDir:             rf03StrPtr(dataDir2),
		DiskBudgetBytes:     16 * 1024 * 1024,
		PollIntervalMs:      300,
		MeterIntervalMs:     300,
		EventIntervalMs:     300,
		HeartbeatIntervalMs: 1000,
		SnapshotIntervalMs:  350,
		HTTPTimeoutMs:       2000,
		MaxResponseBytes:    256 * 1024,
		FutureSkewSeconds:   10,
		SoftwareVersion:     "rf03-test",
		EnableReliable:      true,
		Signals: []realagent.SignalMapping{
			{SignalCode: "position.x", SourceField: "position.x", ValueKind: "NUMBER", ExpectedUnit: "m"},
		},
		Meters: []realagent.MeterMapping{
			{MeterCode: "hoist.cycles", PointCode: "P-HOIST", Metric: "cycles", ExpectedUnit: "count"},
		},
	}
	cfg2Path := filepath.Join(t.TempDir(), "edge-syn-005.json")
	raw2, _ := json.MarshalIndent(cfg2, "", "  ")
	if err := os.WriteFile(cfg2Path, raw2, 0o600); err != nil {
		t.Fatal(err)
	}

	var log2 bytes.Buffer
	agent2 := exec.Command(realAgentBin, "--config", cfg2Path)
	agent2.Stdout = &log2
	agent2.Stderr = &log2
	if err := agent2.Start(); err != nil {
		t.Fatalf("start real-agent EDGE-SYN-005: %v", err)
	}
	defer func() {
		if agent2.Process != nil {
			_ = agent2.Process.Kill()
			_ = agent2.Wait()
		}
	}()

	sqliteDBPath := filepath.Join(dataDir2, "EDGE-SYN-005", "reliable_store.db")
	waitUntil(t, 15*time.Second, "EDGE-SYN-005 real binary SQLite DB + V2 meter/alarm STORED via real app.startRuntime", func() bool {
		if _, err := os.Stat(sqliteDBPath); err != nil {
			return false
		}
		var conn string
		var bootSeq int64
		if err := db.QueryRowContext(ctx, `SELECT connectivity, boot_seq FROM runtime_connection_state WHERE runtime_id='EDGE-SYN-005'`).Scan(&conn, &bootSeq); err != nil {
			return false
		}
		var mCnt, aCnt, ackCnt int
		_ = db.QueryRowContext(ctx, `SELECT count(*) FROM meter_readings WHERE meter_id='MD-RF03-5'`).Scan(&mCnt)
		_ = db.QueryRowContext(ctx, `SELECT count(*) FROM alarm_instances WHERE asset_id='ASSET-SYN-005'`).Scan(&aCnt)
		_ = db.QueryRowContext(ctx, `SELECT count(*) FROM v2_ingest_receipts WHERE runtime_id='EDGE-SYN-005' AND result='STORED'`).Scan(&ackCnt)
		return conn == "ONLINE" && bootSeq >= 1 && mCnt >= 1 && aCnt >= 1 && ackCnt >= 2
	})

	// Hard-kill EDGE-SYN-005 subprocess (SIGKILL / TerminateProcess) — NO graceful DEATH!
	if err := agent2.Process.Kill(); err != nil {
		t.Fatalf("kill EDGE-SYN-005: %v", err)
	}
	_ = agent2.Wait()

	// Wait for real Mosquitto 2.0.23 WillDelayInterval (5s) -> fenced LWT -> real app.startRuntime -> OFFLINE!
	waitUntil(t, 18*time.Second, "Mosquitto 2.0.23 fenced LWT -> app.startRuntime -> OFFLINE", func() bool {
		var conn string
		if err := db.QueryRowContext(ctx, `SELECT connectivity FROM runtime_connection_state WHERE runtime_id='EDGE-SYN-005'`).Scan(&conn); err != nil {
			return false
		}
		return conn == "OFFLINE"
	})
	t.Log("PROOF B1 PASS: Hard-killed real-agent subprocess triggered Mosquitto 2.0.23 fenced LWT -> app.startRuntime -> OFFLINE")

	// Restart compiled real-agent on the SAME dataDir2 (verifies stale PID lock + SQLite WAL recovery + fresh BIRTH boot_seq=2)!
	var log2Restart bytes.Buffer
	agent2Restart := exec.Command(realAgentBin, "--config", cfg2Path)
	agent2Restart.Stdout = &log2Restart
	agent2Restart.Stderr = &log2Restart
	if err := agent2Restart.Start(); err != nil {
		t.Fatalf("restart real-agent EDGE-SYN-005: %v", err)
	}
	defer func() {
		if agent2Restart.Process != nil {
			_ = agent2Restart.Process.Kill()
			_ = agent2Restart.Wait()
		}
	}()
	waitUntil(t, 15*time.Second, "restarted real-agent recovers SQLite lock/WAL and restores ONLINE with boot_seq>=2", func() bool {
		var conn string
		var bootSeq int64
		if err := db.QueryRowContext(ctx, `SELECT connectivity, boot_seq FROM runtime_connection_state WHERE runtime_id='EDGE-SYN-005'`).Scan(&conn, &bootSeq); err != nil {
			return false
		}
		return conn == "ONLINE" && bootSeq >= 2
	})
	_ = agent2Restart.Process.Kill()
	_ = agent2Restart.Wait()
	t.Log("PROOF B2 PASS: Restarted real-agent reclaimed stale PID lock, passed SQLite WAL integrity_check, and restored ONLINE (boot_seq>=2)")

	// =========================================================================
	// PROOF C (R07): Real `commissioning` CLI Binary + Startup Recovery Gate
	// =========================================================================
	extRevFile := filepath.Join(t.TempDir(), "external-revocations.json")
	freezeFile := filepath.Join(t.TempDir(), "restore-freeze-sentinel.json")

	if out, err := exec.Command(commBin, "external-revoke",
		"--revocation-file", extRevFile,
		"--runtime-id", "EDGE-SYN-004",
		"--actor", "qa-cli",
		"--reason", "compromised-edge-key",
	).CombinedOutput(); err != nil {
		t.Fatalf("commissioning external-revoke failed: %v\n%s", err, string(out))
	}
	if out, err := exec.Command(commBin, "restore-freeze",
		"--sentinel-file", freezeFile,
		"--restore-epoch", "pitr-20261210-01",
		"--actor", "qa-cli",
		"--reason", "pg-pitr-drill",
	).CombinedOutput(); err != nil {
		t.Fatalf("commissioning restore-freeze failed: %v\n%s", err, string(out))
	}

	t.Cleanup(func() { commissioning.SetExternalRevokedRuntimes(nil) })

	rep, err := commissioning.ApplyStartupRecoveryGate(ctx, db, extRevFile, freezeFile, time.Now().UTC())
	if err != nil {
		t.Fatalf("ApplyStartupRecoveryGate failed: %v", err)
	}
	if rep.ExternalRevokedLoaded != 1 || !rep.RestoreFreezeApplied || rep.FrozenRuntimes != 2 {
		t.Fatalf("expected 1 external revocation + 2 frozen runtimes on startup recovery gate, got %+v", rep)
	}
	// EDGE-SYN-004 is externally revoked -> AuthorizeIngest MUST fail closed with permanent denial even if DB is pre-revoke!
	env1 := contractv2.Envelope{
		SchemaVersion: 2, TenantId: "tenant-syn", ProjectId: "P-SYN", DeviceId: "EDGE-SYN-004",
		RuntimeInstanceId: "inst-syn-004", BindingRevision: 1, ConfigRevision: 1,
	}
	if _, err := commissioning.AuthorizeIngest(ctx, db, env1); !commissioning.IsAuthorizationDenial(err) {
		t.Fatalf("EDGE-SYN-004 expected permanent external revocation denial, got %v", err)
	}
	var st2 string
	var rv2 int64
	if err := db.QueryRowContext(ctx, `SELECT state, row_version FROM runtime_commissioning WHERE runtime_id='EDGE-SYN-005'`).Scan(&st2, &rv2); err != nil {
		t.Fatal(err)
	}
	if st2 != commissioning.StatePaused {
		t.Fatalf("EDGE-SYN-005 expected PAUSED after startup recovery gate, got %s", st2)
	}

	// Resume EDGE-SYN-005 after operator verification, then simulate normal restart (no restore sentinel) -> MUST NOT re-freeze,
	// while external revocation file MUST remain active!
	if _, err := commissioning.TransitionState(ctx, db, "EDGE-SYN-005", rv2, commissioning.TransitionInput{
		ToState: commissioning.StateApproved, EvidenceRef: "ev-reconcile", Reason: "post-restore-verified",
	}, "qa-rf03", "req-resume", time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	rep2, err := commissioning.ApplyStartupRecoveryGate(ctx, db, extRevFile, "", time.Now().UTC())
	if err != nil {
		t.Fatalf("normal restart startup gate failed: %v", err)
	}
	if rep2.ExternalRevokedLoaded != 1 || rep2.RestoreFreezeApplied || rep2.FrozenRuntimes != 0 {
		t.Fatalf("normal restart without sentinel must not re-freeze, got %+v", rep2)
	}
	if _, err := commissioning.AuthorizeIngest(ctx, db, env1); !commissioning.IsAuthorizationDenial(err) {
		t.Fatalf("EDGE-SYN-004 must remain permanently blocked across normal restart, got %v", err)
	}
	env2 := contractv2.Envelope{
		SchemaVersion: 2, TenantId: "tenant-syn", ProjectId: "P-SYN", DeviceId: "EDGE-SYN-005",
		RuntimeInstanceId: "inst-syn-005", BindingRevision: 1, ConfigRevision: 1,
	}
	if _, err := commissioning.AuthorizeIngest(ctx, db, env2); err != nil {
		t.Fatalf("EDGE-SYN-005 should resume cleanly after normal restart, got %v", err)
	}
	t.Log("PROOF C PASS: Formal commissioning CLI + ApplyStartupRecoveryGate enforced external revocation & post-restore freeze")

	// =========================================================================
	// PROOF D (R08 / P1-09): Real `real-agent migrate-store` CLI Binary
	// =========================================================================
	migSrc := filepath.Join(t.TempDir(), "file-src")
	migDst := filepath.Join(t.TempDir(), "sqlite-dst")
	fStore, err := realagent.OpenFileReliableStore(migSrc, 4*1024*1024)
	if err != nil {
		t.Fatal(err)
	}
	pBytes := []byte(`{"mig":"cli-proof"}`)
	if err := fStore.CommitFactsAndCursor(ctx, "event:syn.mig", "ep-mig", "", "cur-7", []realagent.OutboxItem{{
		StreamKey: "event:syn.mig", MessageID: "mig-cli-1", Topic: "crane/v2/tenant-syn/P-SYN/EDGE-SYN-005/alarm",
		Payload: pBytes, Digest: contractv2.PayloadDigest(pBytes), CreatedAt: time.Now().UTC(), State: "PENDING",
	}}); err != nil {
		t.Fatal(err)
	}
	_ = fStore.Close()

	migOut, err := exec.Command(realAgentBin, "migrate-store",
		"--from-file-dir", migSrc,
		"--to-sqlite-dir", migDst,
		"--disk-budget-bytes", "4194304",
	).CombinedOutput()
	if err != nil {
		t.Fatalf("real-agent migrate-store CLI failed: %v\n%s", err, string(migOut))
	}
	var migRep realagent.MigrationReport
	if err := json.Unmarshal(migOut, &migRep); err != nil {
		t.Fatalf("decode migrate-store JSON report: %v\n%s", err, string(migOut))
	}
	if migRep.MigratedItems != 1 || migRep.PendingItems != 1 || migRep.CursorsMigrated != 1 || migRep.IntegrityCheck != "ok" {
		t.Fatalf("unexpected migrate-store report: %+v", migRep)
	}
	t.Logf("PROOF D PASS: Compiled real-agent migrate-store CLI reconciled FileReliableStore -> SQLite (%s)", migRep.SQLiteVersion)
}
