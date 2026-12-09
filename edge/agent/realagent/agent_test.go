package realagent_test

import (
	"context"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	contractv2 "github.com/guolichen007/crane-operations-platform/contracts/go/v2"
	"github.com/guolichen007/crane-operations-platform/edge/agent/realagent"
	"github.com/guolichen007/crane-operations-platform/edge/agent/realagent/synthsource"
)

func strp(s string) *string { return &s }

func testConfig(baseURL, dataDir string) realagent.Config {
	return realagent.Config{
		ConfigSchemaVersion: 1,
		Status:              "READY",
		SyntheticFixture:    true,
		TenantID:            strp("tenant-syn"),
		ProjectID:           strp("P-SYN"),
		AssetDeviceID:       strp("ASSET-SYN-001"),
		RuntimeDeviceID:     strp("EDGE-SYN-001"),
		RuntimeInstanceID:   strp("inst-syn-1"),
		SourceNamespace:     strp("http.v1_2.syn"),
		BindingRevision:     1,
		ConfigRevision:      1,
		AdapterKind:         "http_v1_2_ext",
		AdapterVersion:      "1.2.0",
		SourceBaseURL:       strp(baseURL),
		BrokerURL:           strp("tls://127.0.0.1:8883"),
		CertDir:             strp(dataDir),
		DataDir:             strp(dataDir),
		DiskBudgetBytes:     4 * 1024 * 1024,
		PollIntervalMs:      200,
		HeartbeatIntervalMs: 300,
		SnapshotIntervalMs:  250,
		HTTPTimeoutMs:       500,
		MaxResponseBytes:    64 * 1024,
		FutureSkewSeconds:   30,
		SoftwareVersion:     "real-agent-test",
		Signals: []realagent.SignalMapping{
			{SignalCode: "position.x", SourceField: "position.x", ValueKind: "NUMBER", ExpectedUnit: "m"},
			{SignalCode: "position.y", SourceField: "position.y", ValueKind: "NUMBER", ExpectedUnit: "m"},
			{SignalCode: "mode", SourceField: "mode", ValueKind: "ENUM"},
		},
	}
}

func TestConfigRejectionsAndDraftTemplate(t *testing.T) {
	// 1. Tracked DRAFT template must fail closed!
	if _, _, err := realagent.LoadConfig(filepath.Join("..", "..", "..", "deploy", "edge", "real-agent.draft.example.yaml")); !errors.Is(err, realagent.ErrDraftConfig) {
		t.Fatalf("draft template: got %v, want ErrDraftConfig", err)
	}
	// 2. Non-EDGE runtime ID refused
	cfg := testConfig("http://127.0.0.1:9999", t.TempDir())
	cfg.RuntimeDeviceID = strp("SIM-001")
	if err := cfg.Validate(); !errors.Is(err, realagent.ErrInvalidConfig) {
		t.Fatalf("SIM prefix: got %v, want ErrInvalidConfig", err)
	}
	// 3. Non-loopback plain HTTP refused
	cfg = testConfig("http://10.0.0.5:8080", t.TempDir())
	if err := cfg.Validate(); !errors.Is(err, realagent.ErrInvalidConfig) {
		t.Fatalf("remote plain HTTP: got %v, want ErrInvalidConfig", err)
	}
	// 4. Remote HTTPS accepted
	cfg = testConfig("https://10.0.0.5:8443", t.TempDir())
	if err := cfg.Validate(); err != nil {
		t.Fatalf("remote HTTPS: got %v, want nil", err)
	}
}

type stubTransport struct {
	startErr   error
	publishErr error
	pubDelay   time.Duration
	onUp       func(int64, bool)
	pubCount   atomic.Int64
	mu         sync.Mutex
	topics     []string
}

func (s *stubTransport) Start(_ context.Context, _ func() (string, []byte, error), _ func(contractv2.DataAckPayload), onConnUp func(int64, bool), _ func(int64)) error {
	s.onUp = onConnUp
	if s.startErr != nil {
		return s.startErr
	}
	if onConnUp != nil {
		onConnUp(1, true)
	}
	return nil
}

func (s *stubTransport) PublishRaw(ctx context.Context, topic string, _ byte, _ bool, _ []byte) error {
	if s.pubDelay > 0 {
		select {
		case <-time.After(s.pubDelay):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	s.pubCount.Add(1)
	s.mu.Lock()
	s.topics = append(s.topics, topic)
	s.mu.Unlock()
	return s.publishErr
}

func (s *stubTransport) Close(_ context.Context) error { return nil }

func TestOfflineStartupBirthFailureAndBoundedReadsT04(t *testing.T) {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	src := synthsource.NewServer()
	src.SetDevice(&synthsource.DeviceFixture{
		AssetDeviceID:    "ASSET-SYN-001",
		SourceEpoch:      "ep-1",
		ControllerHealth: "OK",
		SensorHealth:     "OK",
		Signals: map[string]synthsource.SignalState{
			"position.x": {Value: 15.25, Unit: synthsource.StrPtr("m"), Quality: "GOOD", ObservedAt: synthsource.StrPtr(now), TimeBasis: "SOURCE_TIME"},
			// position.y intentionally absent -> must become MISSING (never 0!)
			"mode": {Value: "AUTO", Quality: "GOOD", ObservedAt: synthsource.StrPtr(now), TimeBasis: "VERIFIED_READ"},
		},
	})
	ts := httptest.NewServer(src.Handler())
	defer ts.Close()

	// Case A: Offline startup (transport Start fails) -> local acquisition MUST still run!
	dataDir := t.TempDir()
	cfg := testConfig(ts.URL, dataDir)
	trOffline := &stubTransport{startErr: errors.New("broker unreachable")}
	agent, err := realagent.NewAgent(cfg, nil, trOffline, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 700*time.Millisecond)
	defer cancel()
	if err := agent.Run(ctx); err != nil {
		t.Fatalf("offline run failed: %v", err)
	}
	if agent.SnapshotCount() < 2 {
		t.Fatalf("offline snapshot count = %d, want >= 2", agent.SnapshotCount())
	}
	batch, ok := agent.Latest().Load()
	if !ok {
		t.Fatal("expected latest observation batch")
	}
	var foundY bool
	for _, o := range batch.Observations {
		if o.SignalCode == "position.y" {
			foundY = true
			if o.Quality != "MISSING" || o.NumberValue != nil || o.ObservedAt != nil || o.TimeBasis != "UNKNOWN" {
				t.Fatalf("missing signal must stay MISSING/null/UNKNOWN, got %+v", o)
			}
		}
	}
	if !foundY {
		t.Fatal("configured signal position.y missing from batch")
	}
	// Boot file preserved after graceful shutdown; lockfile cleaned up.
	if _, err := os.Stat(filepath.Join(dataDir, "EDGE-SYN-001", "boot.json")); err != nil {
		t.Fatalf("boot.json must be preserved on exit: %v", err)
	}
	if src.WriteAttempts.Load() != 0 {
		t.Fatalf("write attempts = %d, want 0", src.WriteAttempts.Load())
	}

	// Case B: BIRTH failure + slow publisher -> local acquisition continues & slow HTTP source stays bounded to 1 in-flight
	src.UpdateDevice("ASSET-SYN-001", func(d *synthsource.DeviceFixture) {
		d.Delay = 120 * time.Millisecond
	})
	trBirthFail := &stubTransport{publishErr: errors.New("publish timeout"), pubDelay: 150 * time.Millisecond}
	agent2, err := realagent.NewAgent(cfg, nil, trBirthFail, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx2, cancel2 := context.WithTimeout(context.Background(), 750*time.Millisecond)
	defer cancel2()
	if err := agent2.Run(ctx2); err != nil {
		t.Fatalf("birth-fail run failed: %v", err)
	}
	if agent2.BirthFailures() == 0 {
		t.Fatal("expected recorded birth failure")
	}
	if agent2.SnapshotCount() < 2 {
		t.Fatalf("snapshot count under birth failure = %d, want >= 2", agent2.SnapshotCount())
	}
	if src.MaxInFlight.Load() > 1 {
		t.Fatalf("source max in-flight = %d, want <= 1", src.MaxInFlight.Load())
	}
}

func TestHTTPV12AdapterEdgeCases(t *testing.T) {
	future := time.Now().UTC().Add(10 * time.Minute).Format(time.RFC3339Nano)
	now := time.Now().UTC().Format(time.RFC3339Nano)
	src := synthsource.NewServer()
	src.SetDevice(&synthsource.DeviceFixture{
		AssetDeviceID:    "ASSET-SYN-001",
		SourceEpoch:      "ep-1",
		ControllerHealth: "OK",
		SensorHealth:     "DEGRADED",
		Signals: map[string]synthsource.SignalState{
			"position.x": {Value: 10.0, Unit: synthsource.StrPtr("cm"), Quality: "GOOD", ObservedAt: synthsource.StrPtr(now), TimeBasis: "SOURCE_TIME"},   // wrong unit -> BAD
			"position.y": {Value: 20.0, Unit: synthsource.StrPtr("m"), Quality: "GOOD", ObservedAt: synthsource.StrPtr(future), TimeBasis: "SOURCE_TIME"}, // future time -> UNCERTAIN
			"mode":       {Value: "AUTO", Quality: "GOOD", ObservedAt: nil, TimeBasis: "UNKNOWN"},                                                         // unknown timeBasis -> UNCERTAIN + null observedAt
		},
		MinValidCursor: 10,
	})
	ts := httptest.NewServer(src.Handler())
	defer ts.Close()

	cfg := testConfig(ts.URL, t.TempDir())
	adapter := realagent.NewHTTPV12Adapter(cfg, nil, nil)
	batch, err := adapter.ReadSnapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	byCode := map[string]contractv2.Observation{}
	for _, o := range batch.Observations {
		byCode[o.SignalCode] = o
	}
	if byCode["position.x"].Quality != "BAD" {
		t.Fatalf("wrong unit quality = %s, want BAD", byCode["position.x"].Quality)
	}
	if byCode["position.y"].Quality != "UNCERTAIN" {
		t.Fatalf("future clock quality = %s, want UNCERTAIN", byCode["position.y"].Quality)
	}
	if byCode["mode"].ObservedAt != nil || byCode["mode"].Quality != "UNCERTAIN" {
		t.Fatalf("UNKNOWN timeBasis must keep observedAt=nil and downgrade GOOD->UNCERTAIN, got %+v", byCode["mode"])
	}

	// HTTP 410 Gone on expired cursor must return ErrCursorExpired
	if _, err := adapter.ReadEvents(context.Background(), "5"); !errors.Is(err, realagent.ErrCursorExpired) {
		t.Fatalf("expired cursor: got %v, want ErrCursorExpired", err)
	}

	// Redirects MUST be rejected
	src.RedirectMode.Store(true)
	if _, err := adapter.ReadSnapshot(context.Background()); err == nil {
		t.Fatal("expected redirect rejection")
	}
}

func TestConnectionTrackerFencesStaleSubscribeT05(t *testing.T) {
	var ct realagent.ConnectionTracker
	if !ct.OnUp(2, false) {
		t.Fatal("gen 2 OnUp should succeed")
	}
	// Stale async subscribe from gen 1 MUST NOT overwrite gen 2 readiness!
	if ct.OnUp(1, true) {
		t.Fatal("stale gen 1 OnUp must be ignored")
	}
	gen, connected, subReady, _ := ct.Status()
	if gen != 2 || !connected || subReady {
		t.Fatalf("unexpected status after stale gen 1: gen=%d connected=%v subReady=%v", gen, connected, subReady)
	}
}
