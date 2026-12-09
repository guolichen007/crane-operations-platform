package contractv2_test

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	contractv2 "github.com/guolichen007/crane-operations-platform/contracts/go/v2"
)

func baseEnv(kind string, payload any) contractv2.Envelope {
	m, err := contractv2.WithPayload(contractv2.Envelope{
		SchemaVersion:     2,
		MessageId:         "msg-001",
		TenantId:          "tenant-test",
		ProjectId:         "proj-test",
		DeviceId:          "EDGE-SYN-001",
		RuntimeInstanceId: "inst-001",
		BindingRevision:   1,
		ConfigRevision:    1,
		BootId:            "boot-001",
		BootSeq:           1,
		Sequence:          1,
		SentAt:            time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC),
		Kind:              kind,
		CorrelationId:     "",
	}, payload)
	if err != nil {
		panic(err)
	}
	return m
}

func ptr[T any](v T) *T { return &v }

func TestDecodeValidAllCoreKinds(t *testing.T) {
	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	cases := []struct {
		suffix  string
		kind    string
		payload any
	}{
		{"presence", "BIRTH", contractv2.BirthPayload{EdgeHealth: "OK", ControllerHealth: "OK", SensorHealth: "OK", SoftwareVersion: "v2-test", SourceNamespace: "http.v1_2.syn"}},
		{"presence", "LWT", contractv2.DeathPayload{Reason: "UNEXPECTED_DISCONNECT"}},
		{"heartbeat", "HEARTBEAT", contractv2.HeartbeatPayload{EdgeHealth: "OK", ControllerHealth: "OK", SensorHealth: "OK", SubscriptionReady: true, LastSourceReadAt: &now, SourceReadErrors: 0, OutboxDepth: 2}},
		{"shadow/reported", "SNAPSHOT", contractv2.SnapshotPayload{
			SourceNamespace: "http.v1_2.syn",
			SourceEpoch:     "ep-1",
			Observations: []contractv2.Observation{
				{SignalCode: "position.x", ValueKind: "NUMBER", NumberValue: ptr(12.5), Unit: ptr("m"), Quality: "GOOD", ObservedAt: &now, TimeBasis: "VERIFIED_READ"},
				{SignalCode: "position.y", ValueKind: "NUMBER", Quality: "MISSING", ObservedAt: nil, TimeBasis: "UNKNOWN"},
				{SignalCode: "mode", ValueKind: "ENUM", EnumValue: ptr("AUTO"), Quality: "GOOD", ObservedAt: &now, TimeBasis: "SOURCE_TIME"},
				{SignalCode: "brake.engaged", ValueKind: "BOOL", BoolValue: ptr(true), Quality: "GOOD", ObservedAt: &now, TimeBasis: "VERIFIED_READ"},
			},
		}},
		{"meter", "METER", contractv2.MeterBatchPayload{
			SourceNamespace: "http.v1_2.syn",
			SourceEpoch:     "ep-1",
			Samples: []contractv2.MeterSampleV2{
				{MeterCode: "hoist.cycles", PointCode: "HOIST-01", Metric: "cycles", FactId: "fact-1", SourceSeq: ptr("100"), CounterEpoch: ptr("ce-1"), ObservedAt: &now, TimeBasis: "SOURCE_TIME", Unit: "count", Quality: "GOOD", Value: ptr("42")},
				{MeterCode: "crane.daily_tonnes", PointCode: "OP-TON", Metric: "production_tonnes", FactId: "fact-2", SourceSeq: ptr("101"), ObservedAt: &now, TimeBasis: "SOURCE_TIME", Unit: "t", Quality: "GOOD", Value: ptr("125.50"), BusinessDate: ptr("2026-12-09"), Revision: ptr(int64(1)), Finality: ptr("PROVISIONAL")},
			},
		}},
		{"alarm", "ALARM", contractv2.AlarmEventPayload{
			SourceNamespace: "http.v1_2.syn", SourceEpoch: "ep-1", FactId: "alm-fact-1", SourceSeq: ptr("55"),
			OccurredAt: &now, TimeBasis: "SOURCE_TIME", ConditionKey: "hoist.overload", InstanceId: "inst-alm-1",
			EventType: "OCCURRED", Severity: "CRITICAL", Code: "OVERLOAD", Text: "Hoist overload detected",
		}},
		{"alarm/state", "ALARM_STATE", contractv2.AlarmStatePayload{
			SourceNamespace: "http.v1_2.syn", SourceEpoch: "ep-1", Complete: true, Scope: "crane.plc", SnapshotId: "snap-1",
			AsOf: now, ThroughCursor: ptr("55"), ActiveConditions: []contractv2.ActiveCondition{},
		}},
		{"event/ack", "DATA_ACK", contractv2.DataAckPayload{
			SourceMessageId: "msg-001", SourcePayloadDigest: strings.Repeat("a", 64), Result: "STORED", Code: "OK", Duplicate: false,
		}},
	}
	for _, tc := range cases {
		topic, err := contractv2.Topic("tenant-test", "proj-test", "EDGE-SYN-001", tc.suffix)
		if err != nil {
			t.Fatalf("%s topic: %v", tc.kind, err)
		}
		env := baseEnv(tc.kind, tc.payload)
		raw, err := json.Marshal(env)
		if err != nil {
			t.Fatalf("%s marshal: %v", tc.kind, err)
		}
		decoded, err := contractv2.Decode(topic, raw)
		if err != nil {
			t.Fatalf("%s decode failed: %v", tc.kind, err)
		}
		if decoded.Kind != tc.kind {
			t.Fatalf("kind = %s, want %s", decoded.Kind, tc.kind)
		}
	}
}

func TestDecodeStrictRejectionsT01(t *testing.T) {
	topic, _ := contractv2.Topic("tenant-test", "proj-test", "EDGE-SYN-001", "presence")
	validEnv := baseEnv("BIRTH", contractv2.BirthPayload{
		EdgeHealth: "OK", ControllerHealth: "OK", SensorHealth: "OK", SoftwareVersion: "v2", SourceNamespace: "ns1",
	})
	validRaw, _ := json.Marshal(validEnv)

	// 1. Duplicate key (exact)
	dupExact := strings.Replace(string(validRaw), `"bootSeq":1`, `"bootSeq":1,"bootSeq":2`, 1)
	if _, err := contractv2.Decode(topic, []byte(dupExact)); !errors.Is(err, contractv2.ErrDuplicateKey) {
		t.Fatalf("duplicate exact key: got %v, want ErrDuplicateKey", err)
	}

	// 2. Duplicate key (case-insensitive alias)
	dupCase := strings.Replace(string(validRaw), `"bootSeq":1`, `"bootSeq":1,"BOOTSEQ":2`, 1)
	if _, err := contractv2.Decode(topic, []byte(dupCase)); !errors.Is(err, contractv2.ErrDuplicateKey) {
		t.Fatalf("duplicate case-alias key: got %v, want ErrDuplicateKey", err)
	}

	// 3. Trailing JSON
	trailing := append(append([]byte(nil), validRaw...), []byte(`{"extra":1}`)...)
	if _, err := contractv2.Decode(topic, trailing); !errors.Is(err, contractv2.ErrTrailingData) {
		t.Fatalf("trailing JSON: got %v, want ErrTrailingData", err)
	}

	// 4. Invalid UTF-8
	badUTF8 := append(append([]byte(nil), validRaw[:10]...), 0xff, 0xfe)
	if _, err := contractv2.Decode(topic, badUTF8); !errors.Is(err, contractv2.ErrInvalidUTF8) {
		t.Fatalf("invalid UTF-8: got %v, want ErrInvalidUTF8", err)
	}

	// 5. Payload > 24KiB
	big := make([]byte, contractv2.MaxPayloadBytes+1)
	for i := range big {
		big[i] = ' '
	}
	if _, err := contractv2.Decode(topic, big); !errors.Is(err, contractv2.ErrPayloadTooLarge) {
		t.Fatalf("oversized payload: got %v, want ErrPayloadTooLarge", err)
	}

	// 6. Wrong topic identity
	otherTopic, _ := contractv2.Topic("tenant-test", "proj-other", "EDGE-SYN-001", "presence")
	if _, err := contractv2.Decode(otherTopic, validRaw); err == nil {
		t.Fatal("expected topic mismatch error")
	}

	// 7. Wrong kind for topic
	hbTopic, _ := contractv2.Topic("tenant-test", "proj-test", "EDGE-SYN-001", "heartbeat")
	if _, err := contractv2.Decode(hbTopic, validRaw); err == nil {
		t.Fatal("expected kind/topic mismatch error")
	}

	// 8. Wrong schemaVersion
	v1Raw := strings.Replace(string(validRaw), `"schemaVersion":2`, `"schemaVersion":1`, 1)
	if _, err := contractv2.Decode(topic, []byte(v1Raw)); err == nil {
		t.Fatal("expected schemaVersion=1 rejection")
	}

	// 9. Unknown field
	extraRaw := strings.Replace(string(validRaw), `"softwareVersion":"v2"`, `"softwareVersion":"v2","evil":true`, 1)
	if _, err := contractv2.Decode(topic, []byte(extraRaw)); err == nil {
		t.Fatal("expected unknown field rejection")
	}

	// 10. Semantic observation errors: MISSING with value, UNKNOWN timeBasis with observedAt, multiple values
	snapTopic, _ := contractv2.Topic("tenant-test", "proj-test", "EDGE-SYN-001", "shadow/reported")
	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	badObs := []contractv2.Observation{
		{SignalCode: "position.x", ValueKind: "NUMBER", NumberValue: ptr(1.0), Quality: "MISSING", TimeBasis: "UNKNOWN"},
		{SignalCode: "position.x", ValueKind: "NUMBER", NumberValue: ptr(1.0), Quality: "GOOD", ObservedAt: &now, TimeBasis: "UNKNOWN"},
		{SignalCode: "position.x", ValueKind: "NUMBER", NumberValue: ptr(1.0), EnumValue: ptr("A"), Quality: "GOOD", ObservedAt: &now, TimeBasis: "SOURCE_TIME"},
		{SignalCode: "position.x", ValueKind: "NUMBER", Quality: "GOOD", ObservedAt: &now, TimeBasis: "SOURCE_TIME"},
	}
	for i, obs := range badObs {
		raw, _ := json.Marshal(baseEnv("SNAPSHOT", contractv2.SnapshotPayload{SourceNamespace: "ns", SourceEpoch: "ep", Observations: []contractv2.Observation{obs}}))
		if _, err := contractv2.Decode(snapTopic, raw); err == nil {
			t.Fatalf("bad observation case %d accepted, want rejection", i)
		}
	}

	// 11. Semantic meter errors: duplicate meterCode, negative value, daily missing businessDate, cumulative with businessDate
	meterTopic, _ := contractv2.Topic("tenant-test", "proj-test", "EDGE-SYN-001", "meter")
	dupMeterRaw, _ := json.Marshal(baseEnv("METER", contractv2.MeterBatchPayload{
		SourceNamespace: "ns", SourceEpoch: "ep",
		Samples: []contractv2.MeterSampleV2{
			{MeterCode: "m1", PointCode: "P1", Metric: "cycles", FactId: "f1", ObservedAt: &now, TimeBasis: "SOURCE_TIME", Unit: "count", Quality: "GOOD", Value: ptr("1")},
			{MeterCode: "m1", PointCode: "P1", Metric: "cycles", FactId: "f2", ObservedAt: &now, TimeBasis: "SOURCE_TIME", Unit: "count", Quality: "GOOD", Value: ptr("2")},
		},
	}))
	if _, err := contractv2.Decode(meterTopic, dupMeterRaw); err == nil {
		t.Fatal("duplicate meterCode in batch accepted, want rejection")
	}

	negMeterRaw, _ := json.Marshal(baseEnv("METER", contractv2.MeterBatchPayload{
		SourceNamespace: "ns", SourceEpoch: "ep",
		Samples: []contractv2.MeterSampleV2{
			{MeterCode: "m1", PointCode: "P1", Metric: "cycles", FactId: "f1", ObservedAt: &now, TimeBasis: "SOURCE_TIME", Unit: "count", Quality: "GOOD", Value: ptr("-5")},
		},
	}))
	if _, err := contractv2.Decode(meterTopic, negMeterRaw); err == nil {
		t.Fatal("negative meter value accepted, want rejection")
	}

	dailyMissingDateRaw, _ := json.Marshal(baseEnv("METER", contractv2.MeterBatchPayload{
		SourceNamespace: "ns", SourceEpoch: "ep",
		Samples: []contractv2.MeterSampleV2{
			{MeterCode: "m2", PointCode: "P2", Metric: "production_tonnes", FactId: "f3", ObservedAt: &now, TimeBasis: "SOURCE_TIME", Unit: "t", Quality: "GOOD", Value: ptr("10.5")},
		},
	}))
	if _, err := contractv2.Decode(meterTopic, dailyMissingDateRaw); err == nil {
		t.Fatal("daily meter without businessDate accepted, want rejection")
	}
}

func TestCompareDecimalUintAndDigest(t *testing.T) {
	if contractv2.CompareDecimalUint("99999999999999999999", "100000000000000000000") != -1 {
		t.Fatal("large decimal compare failed")
	}
	if contractv2.CompareDecimalUint("00042", "42") != 0 {
		t.Fatal("leading zero decimal compare failed")
	}
	if d := contractv2.PayloadDigest([]byte(`{"a":1}`)); len(d) != 64 {
		t.Fatalf("digest len = %d, want 64", len(d))
	}
}
