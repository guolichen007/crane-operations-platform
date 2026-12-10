package realagent

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func goldenOrigConfig(baseURL string) Config {
	tID, pID, aID, rID := "tenant-syn", "P-SYN", "ASSET-GOLD-001", "EDGE-GOLD-001"
	instID, ns := "inst-gold-1", "http.v1_2.orig"
	broker, cert, data := "tls://127.0.0.1:8883", "/tmp/c", "/tmp/d"
	return Config{
		ConfigSchemaVersion: 1,
		Status:              "READY",
		SyntheticFixture:    true,
		TenantID:            &tID,
		ProjectID:           &pID,
		AssetDeviceID:       &aID,
		RuntimeDeviceID:     &rID,
		RuntimeInstanceID:   &instID,
		SourceNamespace:     &ns,
		BindingRevision:     1,
		ConfigRevision:      1,
		AdapterKind:         "http_v1_2",
		AdapterVersion:      "1.2.0",
		SourceBaseURL:       &baseURL,
		BrokerURL:           &broker,
		CertDir:             &cert,
		DataDir:             &data,
		DiskBudgetBytes:     4 * 1024 * 1024,
		PollIntervalMs:      1000,
		HTTPTimeoutMs:       1000,
		MaxResponseBytes:    32 * 1024,
		FutureSkewSeconds:   30,
		SoftwareVersion:     "rf03-golden",
		EnableReliable:      false,
		Signals: []SignalMapping{
			{SignalCode: "position.x", SourceField: "position.x", ValueKind: "NUMBER", ExpectedUnit: "m"},
			{SignalCode: "position.y", SourceField: "position.y", ValueKind: "NUMBER", ExpectedUnit: "m"},
			{SignalCode: "position.z", SourceField: "position.z", ValueKind: "NUMBER", ExpectedUnit: "m"},
			{SignalCode: "load", SourceField: "load", ValueKind: "NUMBER", ExpectedUnit: "t"},
			{SignalCode: "mode", SourceField: "mode", ValueKind: "ENUM"},
			{SignalCode: "machine.state", SourceField: "machine.state", ValueKind: "ENUM"},
			{SignalCode: "online", SourceField: "online", ValueKind: "BOOL"},
			{SignalCode: "wind.speed", SourceField: "wind.speed", ValueKind: "NUMBER", ExpectedUnit: "m/s"},
		},
		Meters: []MeterMapping{
			{MeterCode: "P001.cycles", PointCode: "P001", Metric: "cycles", ExpectedUnit: "count"},
			{MeterCode: "P002.hours", PointCode: "P002", Metric: "hours", ExpectedUnit: "h"},
		},
	}
}

// R01: Original V1.2 Word golden fixtures (L01 snapshot, L02 meters, L03 events) + strict validation.
func TestOriginalV12GoldenFixturesAndStrictRejectionR01(t *testing.T) {
	readGolden := func(name string) []byte {
		b, err := os.ReadFile(filepath.Join("testdata", name))
		if err != nil {
			t.Fatalf("read golden %s: %v", name, err)
		}
		return b
	}
	snapJSON := readGolden("v12_golden_snapshot.json")
	meterJSON := readGolden("v12_golden_meters.json")
	eventJSON := readGolden("v12_golden_events.json")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "GET only", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/crane/v1/devices/ASSET-GOLD-001/snapshot":
			_, _ = w.Write(snapJSON)
		case "/api/crane/v1/devices/ASSET-GOLD-001/meters":
			_, _ = w.Write(meterJSON)
		case "/api/crane/v1/devices/ASSET-GOLD-001/events":
			_, _ = w.Write(eventJSON)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfg := goldenOrigConfig(srv.URL)
	if err := cfg.Validate(); err != nil {
		t.Fatalf("valid original http_v1_2 M1 config rejected: %v", err)
	}
	// Original http_v1_2 MUST refuse enableReliable=true (lacks sourceEpoch/factId/alarm recovery correlation).
	relCfg := cfg
	relCfg.EnableReliable = true
	if err := relCfg.Validate(); err == nil {
		t.Fatal("original http_v1_2 must refuse enableReliable=true")
	}

	fixedNow := time.Date(2026, 12, 9, 8, 30, 5, 0, time.UTC)
	adapter := NewHTTPV12Adapter(cfg, srv.Client().Transport, func() time.Time { return fixedNow })

	// 1. L01 Snapshot golden verification
	snap, err := adapter.ReadSnapshot(context.Background())
	if err != nil {
		t.Fatalf("ReadSnapshot original V1.2 failed: %v", err)
	}
	byCode := map[string]struct {
		q   string
		num *float64
		en  *string
		b   *bool
		u   *string
	}{}
	for _, o := range snap.Observations {
		byCode[o.SignalCode] = struct {
			q   string
			num *float64
			en  *string
			b   *bool
			u   *string
		}{o.Quality, o.NumberValue, o.EnumValue, o.BoolValue, o.Unit}
	}
	if byCode["position.x"].q != "GOOD" || byCode["position.x"].num == nil || *byCode["position.x"].num != 18.45 || byCode["position.x"].u == nil || *byCode["position.x"].u != "m" {
		t.Fatalf("position.x mismatch: %+v", byCode["position.x"])
	}
	// null nested {value:null, quality:MISSING} -> MISSING (never 0!)
	if byCode["position.y"].q != "MISSING" || byCode["position.y"].num != nil {
		t.Fatalf("null position.y must be MISSING with nil value, got %+v", byCode["position.y"])
	}
	if byCode["position.z"].q != "GOOD" || byCode["position.z"].num == nil || *byCode["position.z"].num != 6.20 {
		t.Fatalf("position.z mismatch: %+v", byCode["position.z"])
	}
	if byCode["machine.state"].q != "GOOD" || byCode["machine.state"].en == nil || *byCode["machine.state"].en != "RUNNING" {
		t.Fatalf("machine.state mismatch: %+v", byCode["machine.state"])
	}
	if byCode["online"].q != "GOOD" || byCode["online"].b == nil || !*byCode["online"].b {
		t.Fatalf("online mismatch: %+v", byCode["online"])
	}
	// absent key (wind.speed not in 7-key Word snapshot) -> MISSING (never 0!)
	if byCode["wind.speed"].q != "MISSING" || byCode["wind.speed"].num != nil {
		t.Fatalf("absent wind.speed must be MISSING with nil value, got %+v", byCode["wind.speed"])
	}
	if byCode["mode"].q != "GOOD" || byCode["mode"].en == nil || *byCode["mode"].en != "AUTO" {
		t.Fatalf("mode mismatch: %+v", byCode["mode"])
	}

	// 2. L02 Meters golden verification (number|null -> string|nil, FactId stays empty so formal ledger cannot accept unversioned V1.2)
	meters, err := adapter.ReadMeters(context.Background())
	if err != nil {
		t.Fatalf("ReadMeters original V1.2 failed: %v", err)
	}
	if len(meters.Samples) != 2 {
		t.Fatalf("expected 2 samples, got %d", len(meters.Samples))
	}
	if meters.Samples[0].MeterCode != "P001.cycles" || meters.Samples[0].Value == nil || *meters.Samples[0].Value != "123456" || meters.Samples[0].Unit != "count" || meters.Samples[0].FactId != "" {
		t.Fatalf("unexpected sample[0]: %+v", meters.Samples[0])
	}
	if meters.Samples[1].Quality != "MISSING" || meters.Samples[1].Value != nil {
		t.Fatalf("null meter value must be MISSING, got %+v", meters.Samples[1])
	}

	// 3. L03 Events golden verification: exact original Word schema (only ALARM & EVENT);
	//    kind=EVENT MUST be preserved as INFORMATION (never silently dropped, NEVER coerced into CLEARED!).
	evs, err := adapter.ReadEvents(context.Background(), "")
	if err != nil {
		t.Fatalf("ReadEvents original V1.2 failed: %v", err)
	}
	if evs.NextCursor != "cur-002" || len(evs.Events) != 2 {
		t.Fatalf("expected 2 events (ALARM->OCCURRED and EVENT->INFORMATION), got %+v", evs)
	}
	if evs.Events[0].EventType != "OCCURRED" || evs.Events[0].FactId != "ev-001" {
		t.Fatalf("unexpected event[0]: %+v", evs.Events[0])
	}
	if evs.Events[1].EventType != "INFORMATION" || evs.Events[1].FactId != "ev-002" {
		t.Fatalf("kind=EVENT must map to INFORMATION (never CLEARED, never dropped), got %+v", evs.Events[1])
	}
}

func TestHTTPV12StrictJSONNegativeCasesR01(t *testing.T) {
	cases := []struct {
		name string
		body string
		want error
	}{
		{
			name: "wrong_asset_device_id",
			body: `{"schemaVersion":"1.2","assetDeviceId":"OTHER-CRANE","sampledAt":"2026-12-09T08:30:00Z","values":{"position.x":1}}`,
			want: ErrSchemaMismatch,
		},
		{
			name: "wrong_schema_version",
			body: `{"schemaVersion":"9.9","assetDeviceId":"ASSET-GOLD-001","sampledAt":"2026-12-09T08:30:00Z","values":{"position.x":1}}`,
			want: ErrSchemaMismatch,
		},
		{
			name: "unknown_field_rejected",
			body: `{"schemaVersion":"1.2","assetDeviceId":"ASSET-GOLD-001","signals":{"position.x":1},"values":{}}`,
			want: ErrSourceRead,
		},
		{
			name: "duplicate_json_key_rejected",
			body: `{"schemaVersion":"1.2","assetDeviceId":"ASSET-GOLD-001","values":{"position.x":1,"position.x":2}}`,
			want: ErrSourceRead,
		},
		{
			name: "trailing_json_rejected",
			body: `{"schemaVersion":"1.2","assetDeviceId":"ASSET-GOLD-001","values":{"position.x":1}} {"extra":true}`,
			want: ErrSourceRead,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			cfg := goldenOrigConfig(srv.URL)
			adapter := NewHTTPV12Adapter(cfg, srv.Client().Transport, nil)
			if _, err := adapter.ReadSnapshot(context.Background()); !errors.Is(err, tc.want) {
				t.Fatalf("case %s: expected error wrapping %v, got %v", tc.name, tc.want, err)
			}
		})
	}
}
