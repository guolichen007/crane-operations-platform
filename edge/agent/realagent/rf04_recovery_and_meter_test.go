package realagent

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	contractv2 "github.com/guolichen007/crane-operations-platform/contracts/go/v2"
	"github.com/guolichen007/crane-operations-platform/edge/agent/realagent/synthsource"
)

type rf04MemTransport struct {
	onAck    func(contractv2.DataAckPayload)
	onConnUp func(int64, bool)
	pubCh    chan struct {
		topic   string
		payload []byte
	}
}

func (m *rf04MemTransport) Start(ctx context.Context, _ func() (string, []byte, error), onAck func(contractv2.DataAckPayload), onConnUp func(int64, bool), _ func(int64)) error {
	m.onAck = onAck
	m.onConnUp = onConnUp
	if onConnUp != nil {
		onConnUp(1, true)
	}
	return nil
}

func (m *rf04MemTransport) PublishRaw(_ context.Context, topic string, _ byte, _ bool, payload []byte) error {
	select {
	case m.pubCh <- struct {
		topic   string
		payload []byte
	}{topic: topic, payload: append([]byte(nil), payload...)}:
	default:
	}
	return nil
}

func rf04StrPtr(s string) *string { return &s }

func rf04TestConfig(baseURL, dataDir string) Config {
	return Config{
		ConfigSchemaVersion: 1,
		Status:              "READY",
		SyntheticFixture:    true,
		TenantID:            rf04StrPtr("tenant-syn"),
		ProjectID:           rf04StrPtr("P-SYN"),
		AssetDeviceID:       rf04StrPtr("ASSET-SYN-001"),
		RuntimeDeviceID:     rf04StrPtr("EDGE-SYN-001"),
		RuntimeInstanceID:   rf04StrPtr("inst-syn-1"),
		SourceNamespace:     rf04StrPtr("http.v1_2.syn"),
		BindingRevision:     1,
		ConfigRevision:      1,
		AdapterKind:         "http_v1_2_ext",
		AdapterVersion:      "1.2.0",
		SourceBaseURL:       rf04StrPtr(baseURL),
		BrokerURL:           rf04StrPtr("tls://127.0.0.1:8883"),
		CertDir:             rf04StrPtr(dataDir),
		DataDir:             rf04StrPtr(dataDir),
		DiskBudgetBytes:     4 * 1024 * 1024,
		PollIntervalMs:      200,
		HeartbeatIntervalMs: 300,
		SnapshotIntervalMs:  250,
		HTTPTimeoutMs:       500,
		MaxResponseBytes:    64 * 1024,
		FutureSkewSeconds:   30,
		SoftwareVersion:     "real-agent-test",
		Signals: []SignalMapping{
			{SignalCode: "position.x", SourceField: "position.x", ValueKind: "NUMBER", ExpectedUnit: "m"},
		},
	}
}

func (m *rf04MemTransport) Close(context.Context) error { return nil }

// TestRF04HTTP410RecoveryAndFailClosedP003 verifies:
//  1. When /events returns HTTP 410 AND /alarms/active returns complete=false or 404,
//     Agent records cursorGapCnt and HOLDS the cursor fail-closed (never silently skips events).
//  2. When /alarms/active returns complete=true with throughCursor, Agent atomically commits
//     ALARM_STATE + new resume cursor, publishes ALARM_STATE ahead of newer events, and resumes
//     incremental event collection seamlessly without looping on 410.
func TestRF04HTTP410RecoveryAndFailClosedP003(t *testing.T) {
	srv := synthsource.NewServer()
	nowStr := time.Now().UTC().Format(time.RFC3339Nano)
	falseVal := false
	srv.SetDevice(&synthsource.DeviceFixture{
		AssetDeviceID:      "ASSET-410",
		SourceEpoch:        "ep-410",
		ControllerHealth:   "OK",
		SensorHealth:       "OK",
		AlarmStateComplete: &falseVal, // initially incomplete -> MUST hold cursor fail-closed!
		Events: []synthsource.EventItem{
			{FactID: "ev-1", SourceSeq: synthsource.StrPtr("1"), OccurredAt: synthsource.StrPtr(nowStr), TimeBasis: "SOURCE_TIME", ConditionKey: "hoist.overload", InstanceID: "i-1", EventType: "OCCURRED", Severity: "CRITICAL", Code: "E1", Text: "first"},
		},
	})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	dataDir := t.TempDir()
	store, err := OpenSQLiteReliableStore(filepath.Join(dataDir, "EDGE-410"), 4*1024*1024)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	cfg := rf04TestConfig(ts.URL, dataDir)
	cfg.AssetDeviceID = rf04StrPtr("ASSET-410")
	cfg.RuntimeDeviceID = rf04StrPtr("EDGE-410")
	cfg.SourceNamespace = rf04StrPtr("http.v1_2.410")
	cfg.EnableReliable = true
	cfg.EventIntervalMs = 80
	cfg.MeterIntervalMs = 60000
	cfg.PollIntervalMs = 60000
	cfg.SnapshotIntervalMs = 60000
	cfg.HeartbeatIntervalMs = 60000

	tr := &rf04MemTransport{pubCh: make(chan struct {
		topic   string
		payload []byte
	}, 64)}
	agent, err := NewAgent(cfg, nil, tr, store, nil)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- agent.Run(ctx) }()

	// Auto-ACK published ALARM / ALARM_STATE messages while capturing them.
	var gotAlarmState bool
	var gotResumedEvent bool
	evStream := "event:http.v1_2.410"

	// Wait until cursor advances to "1" and ACK ev-1.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case msg := <-tr.pubCh:
			if env, err := contractv2.Decode(msg.topic, msg.payload); err == nil && (env.Kind == "ALARM" || env.Kind == "ALARM_STATE") {
				_, _ = store.ApplyAck(ctx, contractv2.DataAckPayload{
					SourceMessageId: env.MessageId, SourcePayloadDigest: contractv2.PayloadDigest(msg.payload), Result: "STORED", Code: "OK",
				})
			}
		default:
			time.Sleep(25 * time.Millisecond)
		}
		_, cur, _ := store.GetCursor(ctx, evStream)
		if cur == "1" {
			break
		}
	}
	if _, cur, _ := store.GetCursor(ctx, evStream); cur != "1" {
		cancel()
		t.Fatalf("expected initial cursor '1', got %q", cur)
	}

	// Expire cursor "1" (MinValidCursor = 3) while AlarmStateComplete is FALSE -> MUST hold cursor "1"!
	srv.UpdateDevice("ASSET-410", func(d *synthsource.DeviceFixture) {
		d.MinValidCursor = 3
		d.Events = append(d.Events,
			synthsource.EventItem{FactID: "ev-2", SourceSeq: synthsource.StrPtr("2"), OccurredAt: synthsource.StrPtr(nowStr), TimeBasis: "SOURCE_TIME", ConditionKey: "hoist.overload", InstanceID: "i-1", EventType: "CLEARED", Severity: "CRITICAL", Code: "E1", Text: "cleared"},
			synthsource.EventItem{FactID: "ev-3", SourceSeq: synthsource.StrPtr("3"), OccurredAt: synthsource.StrPtr(nowStr), TimeBasis: "SOURCE_TIME", ConditionKey: "brake.wear", InstanceID: "i-3", EventType: "OCCURRED", Severity: "WARNING", Code: "E3", Text: "active during gap"},
		)
		d.ActiveAlarms = []synthsource.ActiveAlarmItem{
			{ConditionKey: "brake.wear", InstanceID: "i-3", Severity: "WARNING", Code: "E3", Text: "active during gap", OccurredAt: synthsource.StrPtr(nowStr)},
		}
	})
	time.Sleep(260 * time.Millisecond)
	if agent.CursorGaps() == 0 {
		cancel()
		t.Fatal("expected CursorGaps > 0 on HTTP 410")
	}
	if agent.AlarmStateReconciles() != 0 {
		cancel()
		t.Fatalf("incomplete ALARM_STATE must NOT reconcile or advance cursor, got %d", agent.AlarmStateReconciles())
	}
	if _, cur, _ := store.GetCursor(ctx, evStream); cur != "1" {
		cancel()
		t.Fatalf("incomplete ALARM_STATE must keep cursor '1', got %q", cur)
	}

	// Now source publishes complete=true active alarm snapshot + appends new event #4 -> Agent MUST recover!
	trueVal := true
	srv.UpdateDevice("ASSET-410", func(d *synthsource.DeviceFixture) {
		d.AlarmStateComplete = &trueVal
	})

	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case msg := <-tr.pubCh:
			if env, err := contractv2.Decode(msg.topic, msg.payload); err == nil {
				if env.Kind == "ALARM_STATE" {
					var p contractv2.AlarmStatePayload
					if json.Unmarshal(env.Payload, &p) == nil && p.Complete && p.ThroughCursor != nil && *p.ThroughCursor == "3" && len(p.ActiveConditions) == 1 {
						gotAlarmState = true
					}
					_, _ = store.ApplyAck(ctx, contractv2.DataAckPayload{
						SourceMessageId: env.MessageId, SourcePayloadDigest: contractv2.PayloadDigest(msg.payload), Result: "STORED", Code: "OK",
					})
					// Append event #4 AFTER ALARM_STATE is observed to prove incremental resume from cursor "3"!
					srv.UpdateDevice("ASSET-410", func(d *synthsource.DeviceFixture) {
						if len(d.Events) == 3 {
							d.Events = append(d.Events, synthsource.EventItem{
								FactID: "ev-4", SourceSeq: synthsource.StrPtr("4"), OccurredAt: synthsource.StrPtr(nowStr), TimeBasis: "SOURCE_TIME",
								ConditionKey: "trolley.limit", InstanceID: "i-4", EventType: "OCCURRED", Severity: "WARNING", Code: "E4", Text: "post-recovery",
							})
						}
					})
				} else if env.Kind == "ALARM" {
					var p contractv2.AlarmEventPayload
					if json.Unmarshal(env.Payload, &p) == nil && p.FactId == "ev-4" {
						gotResumedEvent = true
					}
					_, _ = store.ApplyAck(ctx, contractv2.DataAckPayload{
						SourceMessageId: env.MessageId, SourcePayloadDigest: contractv2.PayloadDigest(msg.payload), Result: "STORED", Code: "OK",
					})
				}
			}
		default:
			time.Sleep(25 * time.Millisecond)
		}
		if gotAlarmState && gotResumedEvent {
			break
		}
	}

	cancel()
	<-done

	if !gotAlarmState || agent.AlarmStateReconciles() < 1 {
		t.Fatalf("expected complete ALARM_STATE recovery, gotAlarmState=%v reconciles=%d", gotAlarmState, agent.AlarmStateReconciles())
	}
	if !gotResumedEvent {
		t.Fatal("expected incremental event ev-4 after 410 cursor recovery")
	}
	if _, cur, err := store.GetCursor(context.Background(), evStream); err != nil || cur != "4" {
		t.Fatalf("expected final cursor '4' after recovery & resume, got %q err=%v", cur, err)
	}
}

// TestRF04MeterUniformStreamKeyEpochGapAndFutureSkewP108 verifies:
//   - Multi-meter polls always emit uniform per-meter streamKey (`meter:<ns>:<meterCode>`).
//   - Meter sourceEpoch change increments CursorGaps().
//   - Future-timestamped extended meter readings are degraded to UNCERTAIN at the Edge.
func TestRF04MeterUniformStreamKeyEpochGapAndFutureSkewP108(t *testing.T) {
	srv := synthsource.NewServer()
	now := time.Now().UTC()
	nowStr := now.Format(time.RFC3339Nano)
	futureStr := now.Add(10 * time.Minute).Format(time.RFC3339Nano)
	srv.SetDevice(&synthsource.DeviceFixture{
		AssetDeviceID: "ASSET-M108",
		SourceEpoch:   "ep-m1",
		Meters: []synthsource.MeterState{
			{MeterCode: "hoist.cycles", PointCode: "P1", Metric: "cycles", FactID: "mf-1", SourceSeq: synthsource.StrPtr("1"), ObservedAt: synthsource.StrPtr(nowStr), TimeBasis: "SOURCE_TIME", Unit: "count", Quality: "GOOD", Value: synthsource.StrPtr("10")},
			{MeterCode: "trolley.hours", PointCode: "P2", Metric: "hours", FactID: "mf-2", SourceSeq: synthsource.StrPtr("1"), ObservedAt: synthsource.StrPtr(futureStr), TimeBasis: "SOURCE_TIME", Unit: "h", Quality: "GOOD", Value: synthsource.StrPtr("20")},
		},
	})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	cfg := rf04TestConfig(ts.URL, t.TempDir())
	cfg.AssetDeviceID = rf04StrPtr("ASSET-M108")
	cfg.RuntimeDeviceID = rf04StrPtr("EDGE-M108")
	cfg.SourceNamespace = rf04StrPtr("http.v1_2.m108")
	cfg.FutureSkewSeconds = 30
	cfg.Meters = []MeterMapping{
		{MeterCode: "hoist.cycles", PointCode: "P1", Metric: "cycles", ExpectedUnit: "count"},
		{MeterCode: "trolley.hours", PointCode: "P2", Metric: "hours", ExpectedUnit: "h"},
	}

	ad := NewHTTPV12Adapter(cfg, nil, func() time.Time { return now })
	mRes, err := ad.ReadMeters(context.Background())
	if err != nil || len(mRes.Samples) != 2 {
		t.Fatalf("ReadMeters failed: len=%d err=%v", len(mRes.Samples), err)
	}
	if mRes.Samples[0].Quality != "GOOD" {
		t.Fatalf("expected normal meter GOOD, got %s", mRes.Samples[0].Quality)
	}
	if mRes.Samples[1].Quality != "UNCERTAIN" {
		t.Fatalf("expected future-timestamped meter degraded to UNCERTAIN, got %s", mRes.Samples[1].Quality)
	}

	// Verify runtime emits uniform per-meter streamKeys and detects meter sourceEpoch changes!
	storeDir := filepath.Join(t.TempDir(), "EDGE-M108")
	store, err := OpenSQLiteReliableStore(storeDir, 4*1024*1024)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	cfg.DataDir = rf04StrPtr(filepath.Dir(storeDir))
	cfg.EnableReliable = true
	cfg.MeterIntervalMs = 80
	cfg.EventIntervalMs = 60000
	cfg.PollIntervalMs = 60000
	cfg.SnapshotIntervalMs = 60000
	cfg.HeartbeatIntervalMs = 60000

	tr := &rf04MemTransport{pubCh: make(chan struct {
		topic   string
		payload []byte
	}, 32)}
	agent, err := NewAgent(cfg, nil, tr, store, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- agent.Run(ctx) }()

	time.Sleep(220 * time.Millisecond)
	ep1, _, _ := store.GetCursor(ctx, "meter:http.v1_2.m108:hoist.cycles")
	ep2, _, _ := store.GetCursor(ctx, "meter:http.v1_2.m108:trolley.hours")
	if ep1 != "ep-m1" || ep2 != "ep-m1" {
		cancel()
		<-done
		t.Fatalf("expected uniform per-meter streamKeys with ep-m1, got (%q, %q)", ep1, ep2)
	}
	// Trigger meter sourceEpoch change -> MUST increment CursorGaps()!
	srv.UpdateDevice("ASSET-M108", func(d *synthsource.DeviceFixture) {
		d.SourceEpoch = "ep-m2"
	})
	time.Sleep(220 * time.Millisecond)
	cancel()
	<-done

	if agent.CursorGaps() == 0 {
		t.Fatal("expected CursorGaps > 0 when meter sourceEpoch changed")
	}
}
