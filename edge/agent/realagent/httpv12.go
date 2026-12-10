package realagent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	contractv2 "github.com/guolichen007/crane-operations-platform/contracts/go/v2"
)

var (
	ErrCursorExpired    = errors.New("source event cursor expired (HTTP 410)")
	ErrResponseTooLarge = errors.New("source HTTP response exceeds maxResponseBytes")
	ErrSourceRead       = errors.New("source HTTP read failed")
	ErrSchemaMismatch   = errors.New("source response schemaVersion or assetDeviceId mismatch")
)

type ObservationBatch struct {
	SourceNamespace  string
	SourceEpoch      string
	ReadAt           time.Time
	ControllerHealth string
	SensorHealth     string
	Observations     []contractv2.Observation
}

type MeterReadResult struct {
	SourceNamespace string
	SourceEpoch     string
	ReadAt          time.Time
	Samples         []contractv2.MeterSampleV2
}

type EventReadResult struct {
	SourceNamespace string
	SourceEpoch     string
	ReadAt          time.Time
	Events          []contractv2.AlarmEventPayload
	NextCursor      string
	HasMore         bool
}

// AlarmStateReadResult carries a full active-alarm reconciliation snapshot used to safely recover
// from an expired event cursor (HTTP 410 Gone) without silently skipping events (R-F04 P0-03).
type AlarmStateReadResult struct {
	SourceNamespace  string
	SourceEpoch      string
	Scope            string
	SnapshotID       string
	Complete         bool
	AsOf             time.Time
	ThroughCursor    string
	ActiveConditions []contractv2.ActiveCondition
}

// SourceAdapter defines the read-only southbound acquisition boundary.
type SourceAdapter interface {
	ReadSnapshot(ctx context.Context) (ObservationBatch, error)
	ReadMeters(ctx context.Context) (MeterReadResult, error)
	ReadEvents(ctx context.Context, cursor string) (EventReadResult, error)
}

// AlarmStateSnapshotReader is an optional read-only extension implemented by adapters that support
// full active-alarm state reconciliation (`GET /api/crane/v1/devices/{assetDeviceId}/alarms/active`).
type AlarmStateSnapshotReader interface {
	ReadAlarmState(ctx context.Context) (AlarmStateReadResult, error)
}

// HTTPV12Adapter reads strictly via HTTP GET from the three V1.2 endpoints:
//   - GET /api/crane/v1/devices/{assetDeviceId}/snapshot
//   - GET /api/crane/v1/devices/{assetDeviceId}/meters
//   - GET /api/crane/v1/devices/{assetDeviceId}/events?after={cursor}&limit=100
//
// R01 Explicit Schema Separation:
//   - adapterKind="http_v1_2": Strict original V1.2 Word specification
//     (L01: schemaVersion/assetDeviceId/sampledAt/values;
//     L02: schemaVersion/assetDeviceId/samples[{pointCode,metric,value(number|null),quality}];
//     L03: schemaVersion/assetDeviceId/events[{eventId,cursor,pointCode,kind,code,text,occurredAt}]).
//   - adapterKind="http_v1_2_ext": Explicitly versioned extended V1.2+ contract with
//     sourceEpoch/signals/meters/factId/sourceSeq/counterEpoch/businessDate/revision/finality.
//
// Security & correctness guarantees:
//   - GET only; never writes to PLC/source;
//   - redirects disabled;
//   - bounded response body, bounded timeout, single in-flight guard per group;
//   - strict single-JSON decoding: rejects duplicate keys, unknown fields, trailing tokens,
//     wrong schemaVersion, and wrong assetDeviceId;
//   - never fabricates 0 for missing signals or fabricates observedAt when timeBasis is UNKNOWN;
//   - original V1.2 kind="EVENT" is NEVER coerced into alarm CLEARED.
type HTTPV12Adapter struct {
	cfg      Config
	client   *http.Client
	nowFn    func() time.Time
	snapMu   sync.Mutex
	meterMu  sync.Mutex
	eventMu  sync.Mutex
	baseTrim string
}

func NewHTTPV12Adapter(cfg Config, transport http.RoundTripper, nowFn func() time.Time) *HTTPV12Adapter {
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	client := &http.Client{
		Transport: transport,
		Timeout:   cfg.HTTPTimeout(),
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return errors.New("redirects are forbidden for read-only source adapter")
		},
	}
	return &HTTPV12Adapter{
		cfg:      cfg,
		client:   client,
		nowFn:    nowFn,
		baseTrim: strings.TrimRight(*cfg.SourceBaseURL, "/"),
	}
}

// checkNoDuplicateKeys walks a single JSON document and rejects duplicate object keys at any depth,
// as well as any trailing tokens after the root value.
func checkNoDuplicateKeys(body []byte) error {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	if err := walkJSONValue(dec); err != nil {
		return err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return fmt.Errorf("%w: trailing tokens after JSON document", ErrSourceRead)
	}
	return nil
}

func walkJSONValue(dec *json.Decoder) error {
	tok, err := dec.Token()
	if err != nil {
		return fmt.Errorf("%w: invalid JSON: %v", ErrSourceRead, err)
	}
	delim, ok := tok.(json.Delim)
	if !ok {
		return nil
	}
	switch delim {
	case '{':
		seen := map[string]struct{}{}
		for dec.More() {
			kTok, err := dec.Token()
			if err != nil {
				return fmt.Errorf("%w: invalid JSON key: %v", ErrSourceRead, err)
			}
			key, ok := kTok.(string)
			if !ok {
				return fmt.Errorf("%w: non-string JSON key", ErrSourceRead)
			}
			if _, dup := seen[key]; dup {
				return fmt.Errorf("%w: duplicate JSON key %q", ErrSourceRead, key)
			}
			seen[key] = struct{}{}
			if err := walkJSONValue(dec); err != nil {
				return err
			}
		}
		if _, err := dec.Token(); err != nil {
			return fmt.Errorf("%w: unterminated JSON object: %v", ErrSourceRead, err)
		}
	case '[':
		for dec.More() {
			if err := walkJSONValue(dec); err != nil {
				return err
			}
		}
		if _, err := dec.Token(); err != nil {
			return fmt.Errorf("%w: unterminated JSON array: %v", ErrSourceRead, err)
		}
	}
	return nil
}

func decodeStrictSingleJSON(body []byte, out any) error {
	if err := checkNoDuplicateKeys(body); err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	dec.DisallowUnknownFields()
	if err := dec.Decode(out); err != nil {
		return fmt.Errorf("%w: invalid JSON: %v", ErrSourceRead, err)
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return fmt.Errorf("%w: trailing tokens after JSON document", ErrSourceRead)
	}
	return nil
}

func (a *HTTPV12Adapter) getJSON(ctx context.Context, fullURL string, out any) (int, error) {
	reqCtx, cancel := context.WithTimeout(ctx, a.cfg.HTTPTimeout())
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, fullURL, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Accept", "application/json")
	if a.cfg.AuthTokenEnv != "" {
		if tok := strings.TrimSpace(os.Getenv(a.cfg.AuthTokenEnv)); tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("%w: %v", ErrSourceRead, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusGone {
		return resp.StatusCode, ErrCursorExpired
	}
	if resp.StatusCode != http.StatusOK {
		return resp.StatusCode, fmt.Errorf("%w: HTTP %d", ErrSourceRead, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, a.cfg.MaxResponseBytes+1))
	if err != nil {
		return resp.StatusCode, fmt.Errorf("%w: %v", ErrSourceRead, err)
	}
	if int64(len(body)) > a.cfg.MaxResponseBytes {
		return resp.StatusCode, ErrResponseTooLarge
	}
	if err := decodeStrictSingleJSON(body, out); err != nil {
		return resp.StatusCode, err
	}
	return resp.StatusCode, nil
}

func validateSchemaVersion(raw any, allowed ...string) error {
	var s string
	switch v := raw.(type) {
	case string:
		s = strings.TrimSpace(v)
	case json.Number:
		s = strings.TrimSpace(v.String())
	case float64:
		s = strings.TrimSpace(fmt.Sprintf("%g", v))
	default:
		return fmt.Errorf("%w: missing or non-scalar schemaVersion", ErrSchemaMismatch)
	}
	for _, want := range allowed {
		if s == want {
			return nil
		}
	}
	return fmt.Errorf("%w: unsupported schemaVersion %q", ErrSchemaMismatch, s)
}

func validateAssetID(got, expected string) error {
	if strings.TrimSpace(got) == "" || got != expected {
		return fmt.Errorf("%w: response assetDeviceId %q does not match configured %q", ErrSchemaMismatch, got, expected)
	}
	return nil
}

// =========================================================================
// Original V1.2 Word Schema (L01 snapshot, L02 meters, L03 events)
// =========================================================================

type v12OrigSnapshotResponse struct {
	SchemaVersion    any            `json:"schemaVersion"`
	AssetDeviceID    string         `json:"assetDeviceId"`
	SampledAt        *string        `json:"sampledAt"`
	ControllerHealth string         `json:"controllerHealth,omitempty"`
	SensorHealth     string         `json:"sensorHealth,omitempty"`
	Quality          string         `json:"quality,omitempty"`
	Values           map[string]any `json:"values"`
}

type v12OrigMeterSample struct {
	PointCode string  `json:"pointCode"`
	Metric    string  `json:"metric"`
	Value     any     `json:"value"` // number | null
	Quality   string  `json:"quality"`
	Unit      string  `json:"unit,omitempty"`
	SampledAt *string `json:"sampledAt,omitempty"`
}

type v12OrigMetersResponse struct {
	SchemaVersion any                  `json:"schemaVersion"`
	AssetDeviceID string               `json:"assetDeviceId"`
	SampledAt     *string              `json:"sampledAt,omitempty"`
	Samples       []v12OrigMeterSample `json:"samples"`
}

type v12OrigEventItem struct {
	EventID    string  `json:"eventId"`
	Cursor     string  `json:"cursor"`
	PointCode  string  `json:"pointCode"`
	Kind       string  `json:"kind"` // ALARM | FAULT | EVENT | CLEARED
	Severity   string  `json:"severity,omitempty"`
	Code       string  `json:"code"`
	Text       string  `json:"text"`
	OccurredAt *string `json:"occurredAt"`
}

type v12OrigEventsResponse struct {
	SchemaVersion any                `json:"schemaVersion"`
	AssetDeviceID string             `json:"assetDeviceId"`
	NextCursor    string             `json:"nextCursor"`
	HasMore       bool               `json:"hasMore"`
	Events        []v12OrigEventItem `json:"events"`
}

// =========================================================================
// Extended V1.2+ Schema (http_v1_2_ext)
// =========================================================================

type v12ExtSnapshotField struct {
	Value      any     `json:"value"`
	Unit       *string `json:"unit"`
	Quality    string  `json:"quality"`
	ObservedAt *string `json:"observedAt"`
	SourceTime *string `json:"sourceTime"`
	TimeBasis  string  `json:"timeBasis"`
}

type v12ExtSnapshotResponse struct {
	SchemaVersion    any                            `json:"schemaVersion,omitempty"`
	AssetDeviceID    string                         `json:"assetDeviceId,omitempty"`
	DeviceID         string                         `json:"deviceId,omitempty"`
	SourceEpoch      string                         `json:"sourceEpoch"`
	SampledAt        *string                        `json:"sampledAt"`
	SampledAtIsFresh bool                           `json:"sampledAtVerified"`
	ControllerHealth string                         `json:"controllerHealth"`
	SensorHealth     string                         `json:"sensorHealth"`
	Signals          map[string]v12ExtSnapshotField `json:"signals"`
}

type v12ExtMeterItem struct {
	MeterCode    string  `json:"meterCode"`
	PointCode    string  `json:"pointCode"`
	Metric       string  `json:"metric"`
	FactID       string  `json:"factId"`
	SourceSeq    *string `json:"sourceSeq"`
	CounterEpoch *string `json:"counterEpoch"`
	ObservedAt   *string `json:"observedAt"`
	TimeBasis    string  `json:"timeBasis"`
	Unit         string  `json:"unit"`
	Quality      string  `json:"quality"`
	Value        *string `json:"value"`
	BusinessDate *string `json:"businessDate"`
	Revision     *int64  `json:"revision"`
	Finality     *string `json:"finality"`
}

type v12ExtMetersResponse struct {
	SchemaVersion any               `json:"schemaVersion,omitempty"`
	AssetDeviceID string            `json:"assetDeviceId,omitempty"`
	DeviceID      string            `json:"deviceId,omitempty"`
	SourceEpoch   string            `json:"sourceEpoch"`
	Meters        []v12ExtMeterItem `json:"meters"`
}

type v12ExtEventItem struct {
	FactID       string  `json:"factId"`
	SourceSeq    *string `json:"sourceSeq"`
	OccurredAt   *string `json:"occurredAt"`
	TimeBasis    string  `json:"timeBasis"`
	ConditionKey string  `json:"conditionKey"`
	InstanceID   string  `json:"instanceId"`
	EventType    string  `json:"eventType"`
	Severity     string  `json:"severity"`
	Code         string  `json:"code"`
	Text         string  `json:"text"`
}

type v12ExtEventsResponse struct {
	SchemaVersion any               `json:"schemaVersion,omitempty"`
	AssetDeviceID string            `json:"assetDeviceId,omitempty"`
	DeviceID      string            `json:"deviceId,omitempty"`
	SourceEpoch   string            `json:"sourceEpoch"`
	NextCursor    string            `json:"nextCursor"`
	HasMore       bool              `json:"hasMore"`
	Events        []v12ExtEventItem `json:"events"`
}

func (a *HTTPV12Adapter) ReadSnapshot(ctx context.Context) (ObservationBatch, error) {
	if !a.snapMu.TryLock() {
		return ObservationBatch{}, errors.New("snapshot read already in flight")
	}
	defer a.snapMu.Unlock()

	endpoint := fmt.Sprintf("%s/api/crane/v1/devices/%s/snapshot", a.baseTrim, url.PathEscape(*a.cfg.AssetDeviceID))
	if a.cfg.AdapterKind == "http_v1_2" {
		return a.readOrigSnapshot(ctx, endpoint)
	}
	return a.readExtSnapshot(ctx, endpoint)
}

func (a *HTTPV12Adapter) readOrigSnapshot(ctx context.Context, endpoint string) (ObservationBatch, error) {
	var resp v12OrigSnapshotResponse
	if _, err := a.getJSON(ctx, endpoint, &resp); err != nil {
		return ObservationBatch{}, err
	}
	if err := validateSchemaVersion(resp.SchemaVersion, "1.2", "1", "v1.2"); err != nil {
		return ObservationBatch{}, err
	}
	if err := validateAssetID(resp.AssetDeviceID, *a.cfg.AssetDeviceID); err != nil {
		return ObservationBatch{}, err
	}
	if resp.Values == nil {
		return ObservationBatch{}, fmt.Errorf("%w: original V1.2 snapshot missing values object", ErrSchemaMismatch)
	}
	now := a.nowFn().UTC()
	var sampledAt *time.Time
	timeBasis := "UNKNOWN"
	if resp.SampledAt != nil && strings.TrimSpace(*resp.SampledAt) != "" {
		parsed, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(*resp.SampledAt))
		if err != nil {
			return ObservationBatch{}, fmt.Errorf("%w: invalid sampledAt %q", ErrSourceRead, *resp.SampledAt)
		}
		t := parsed.UTC()
		sampledAt = &t
		timeBasis = "SOURCE_TIME"
	}
	// Original V1.2 L01 does not prove per-field verified freshness unless quality is explicitly GOOD.
	defaultQuality := "UNCERTAIN"
	if strings.TrimSpace(resp.Quality) != "" {
		defaultQuality = normalizeQuality(resp.Quality)
	}

	obs := make([]contractv2.Observation, 0, len(a.cfg.Signals))
	for _, mapping := range a.cfg.Signals {
		rawVal, present := resp.Values[mapping.SourceField]
		if !present || rawVal == nil {
			obs = append(obs, contractv2.Observation{
				SignalCode: mapping.SignalCode,
				ValueKind:  mapping.ValueKind,
				Quality:    "MISSING",
				ObservedAt: nil,
				SourceTime: nil,
				TimeBasis:  "UNKNOWN",
			})
			continue
		}
		field := v12ExtSnapshotField{
			Value:     rawVal,
			Quality:   defaultQuality,
			TimeBasis: timeBasis,
		}
		if mapping.ExpectedUnit != "" {
			u := mapping.ExpectedUnit
			field.Unit = &u
		}
		// Allow structured value object {value, unit, quality, sampledAt} if a site includes per-field metadata in V1.2 values.
		if obj, isObj := rawVal.(map[string]any); isObj {
			field.Value = obj["value"]
			if u, ok := obj["unit"].(string); ok && strings.TrimSpace(u) != "" {
				ut := strings.TrimSpace(u)
				field.Unit = &ut
			}
			if q, ok := obj["quality"].(string); ok && strings.TrimSpace(q) != "" {
				field.Quality = q
			}
			if ts, ok := obj["sampledAt"].(string); ok && strings.TrimSpace(ts) != "" {
				field.ObservedAt = &ts
				field.TimeBasis = "SOURCE_TIME"
			}
		}
		if field.ObservedAt == nil && sampledAt != nil {
			s := sampledAt.Format(time.RFC3339Nano)
			field.ObservedAt = &s
		}
		obs = append(obs, normalizeObservation(mapping, field, sampledAt, now, a.cfg.FutureSkewTolerance()))
	}
	return ObservationBatch{
		SourceNamespace:  *a.cfg.SourceNamespace,
		SourceEpoch:      "v1_2_unversioned",
		ReadAt:           now,
		ControllerHealth: normalizeHealth(resp.ControllerHealth),
		SensorHealth:     normalizeHealth(resp.SensorHealth),
		Observations:     obs,
	}, nil
}

func (a *HTTPV12Adapter) readExtSnapshot(ctx context.Context, endpoint string) (ObservationBatch, error) {
	var resp v12ExtSnapshotResponse
	if _, err := a.getJSON(ctx, endpoint, &resp); err != nil {
		return ObservationBatch{}, err
	}
	if resp.SchemaVersion != nil {
		if err := validateSchemaVersion(resp.SchemaVersion, "1.2-ext", "2", "1.2"); err != nil {
			return ObservationBatch{}, err
		}
	}
	gotID := resp.AssetDeviceID
	if gotID == "" {
		gotID = resp.DeviceID
	}
	if err := validateAssetID(gotID, *a.cfg.AssetDeviceID); err != nil {
		return ObservationBatch{}, err
	}
	now := a.nowFn().UTC()
	epoch := strings.TrimSpace(resp.SourceEpoch)
	if epoch == "" {
		epoch = "default"
	}
	var fallbackObserved *time.Time
	if resp.SampledAt != nil && resp.SampledAtIsFresh {
		if parsed, err := time.Parse(time.RFC3339Nano, *resp.SampledAt); err == nil {
			t := parsed.UTC()
			fallbackObserved = &t
		}
	}

	obs := make([]contractv2.Observation, 0, len(a.cfg.Signals))
	for _, mapping := range a.cfg.Signals {
		raw, present := resp.Signals[mapping.SourceField]
		if !present {
			obs = append(obs, contractv2.Observation{
				SignalCode: mapping.SignalCode,
				ValueKind:  mapping.ValueKind,
				Quality:    "MISSING",
				ObservedAt: nil,
				SourceTime: nil,
				TimeBasis:  "UNKNOWN",
			})
			continue
		}
		obs = append(obs, normalizeObservation(mapping, raw, fallbackObserved, now, a.cfg.FutureSkewTolerance()))
	}
	return ObservationBatch{
		SourceNamespace:  *a.cfg.SourceNamespace,
		SourceEpoch:      epoch,
		ReadAt:           now,
		ControllerHealth: normalizeHealth(resp.ControllerHealth),
		SensorHealth:     normalizeHealth(resp.SensorHealth),
		Observations:     obs,
	}, nil
}

func normalizeObservation(m SignalMapping, raw v12ExtSnapshotField, fallbackObserved *time.Time, now time.Time, skew time.Duration) contractv2.Observation {
	o := contractv2.Observation{
		SignalCode: m.SignalCode,
		ValueKind:  m.ValueKind,
		Quality:    normalizeQuality(raw.Quality),
		TimeBasis:  normalizeTimeBasis(raw.TimeBasis),
	}
	if raw.Unit != nil && strings.TrimSpace(*raw.Unit) != "" {
		u := strings.TrimSpace(*raw.Unit)
		o.Unit = &u
	}
	if raw.SourceTime != nil {
		if parsed, err := time.Parse(time.RFC3339Nano, *raw.SourceTime); err == nil {
			t := parsed.UTC()
			o.SourceTime = &t
		}
	}
	if raw.ObservedAt != nil {
		if parsed, err := time.Parse(time.RFC3339Nano, *raw.ObservedAt); err == nil {
			t := parsed.UTC()
			o.ObservedAt = &t
		}
	} else if o.SourceTime != nil && o.TimeBasis != "UNKNOWN" {
		t := *o.SourceTime
		o.ObservedAt = &t
	} else if fallbackObserved != nil && o.TimeBasis != "UNKNOWN" {
		t := *fallbackObserved
		o.ObservedAt = &t
	}

	if o.TimeBasis == "UNKNOWN" {
		o.ObservedAt = nil
	}
	if o.ObservedAt == nil {
		o.TimeBasis = "UNKNOWN"
	} else if o.ObservedAt.After(now.Add(skew)) {
		if o.Quality == "GOOD" {
			o.Quality = "UNCERTAIN"
		}
	}

	if m.ExpectedUnit != "" && o.Unit != nil && *o.Unit != m.ExpectedUnit {
		o.Quality = "BAD"
	}

	if o.Quality == "MISSING" || raw.Value == nil {
		o.Quality = "MISSING"
		o.NumberValue = nil
		o.EnumValue = nil
		o.BoolValue = nil
		return o
	}

	switch m.ValueKind {
	case "NUMBER":
		num, ok := parseFiniteNumber(raw.Value)
		if !ok {
			o.Quality = "BAD"
		} else {
			o.NumberValue = &num
		}
	case "ENUM":
		s, ok := raw.Value.(string)
		if !ok || strings.TrimSpace(s) == "" || len(s) > 64 {
			o.Quality = "BAD"
		} else {
			s = strings.TrimSpace(s)
			o.EnumValue = &s
		}
	case "BOOL":
		b, ok := raw.Value.(bool)
		if !ok {
			o.Quality = "BAD"
		} else {
			o.BoolValue = &b
		}
	}
	if o.Quality == "GOOD" && o.TimeBasis == "UNKNOWN" {
		o.Quality = "UNCERTAIN"
	}
	return o
}

func (a *HTTPV12Adapter) ReadMeters(ctx context.Context) (MeterReadResult, error) {
	if !a.meterMu.TryLock() {
		return MeterReadResult{}, errors.New("meter read already in flight")
	}
	defer a.meterMu.Unlock()

	endpoint := fmt.Sprintf("%s/api/crane/v1/devices/%s/meters", a.baseTrim, url.PathEscape(*a.cfg.AssetDeviceID))
	if a.cfg.AdapterKind == "http_v1_2" {
		return a.readOrigMeters(ctx, endpoint)
	}
	return a.readExtMeters(ctx, endpoint)
}

func (a *HTTPV12Adapter) readOrigMeters(ctx context.Context, endpoint string) (MeterReadResult, error) {
	var resp v12OrigMetersResponse
	if _, err := a.getJSON(ctx, endpoint, &resp); err != nil {
		return MeterReadResult{}, err
	}
	if err := validateSchemaVersion(resp.SchemaVersion, "1.2", "1", "v1.2"); err != nil {
		return MeterReadResult{}, err
	}
	if err := validateAssetID(resp.AssetDeviceID, *a.cfg.AssetDeviceID); err != nil {
		return MeterReadResult{}, err
	}
	now := a.nowFn().UTC()
	var topTS *time.Time
	if resp.SampledAt != nil && strings.TrimSpace(*resp.SampledAt) != "" {
		parsed, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(*resp.SampledAt))
		if err != nil {
			return MeterReadResult{}, fmt.Errorf("%w: invalid sampledAt", ErrSourceRead)
		}
		t := parsed.UTC()
		topTS = &t
	}
	allowed := map[string]MeterMapping{}
	for _, m := range a.cfg.Meters {
		allowed[m.MeterCode] = m
	}
	samples := make([]contractv2.MeterSampleV2, 0, len(resp.Samples))
	for _, item := range resp.Samples {
		meterCode := item.PointCode + "." + item.Metric
		unit := strings.TrimSpace(item.Unit)
		q := normalizeQuality(item.Quality)
		if len(allowed) > 0 {
			cfgMap, ok := allowed[meterCode]
			if !ok {
				continue
			}
			if unit == "" {
				unit = cfgMap.ExpectedUnit
			} else if cfgMap.ExpectedUnit != "" && unit != cfgMap.ExpectedUnit {
				q = "BAD"
			}
		}
		var obsAt *time.Time
		tb := "UNKNOWN"
		if item.SampledAt != nil && strings.TrimSpace(*item.SampledAt) != "" {
			if parsed, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(*item.SampledAt)); err == nil {
				t := parsed.UTC()
				obsAt = &t
				tb = "SOURCE_TIME"
			}
		} else if topTS != nil {
			t := *topTS
			obsAt = &t
			tb = "SOURCE_TIME"
		}
		var valStr *string
		if item.Value == nil || q == "MISSING" {
			q = "MISSING"
		} else {
			switch v := item.Value.(type) {
			case json.Number:
				s := strings.TrimSpace(v.String())
				if _, ok := parseFiniteNumber(v); !ok {
					q = "BAD"
				} else {
					valStr = &s
				}
			case string:
				s := strings.TrimSpace(v)
				if s == "" {
					q = "MISSING"
				} else {
					valStr = &s
				}
			default:
				q = "BAD"
			}
		}
		// Original V1.2 has no stable factId or counterEpoch — leave FactId empty so formal
		// reliable ingestion refuses it rather than fabricating a fake ledger fact.
		samples = append(samples, contractv2.MeterSampleV2{
			MeterCode:  meterCode,
			PointCode:  item.PointCode,
			Metric:     item.Metric,
			FactId:     "",
			ObservedAt: obsAt,
			TimeBasis:  tb,
			Unit:       unit,
			Quality:    q,
			Value:      valStr,
		})
	}
	return MeterReadResult{
		SourceNamespace: *a.cfg.SourceNamespace,
		SourceEpoch:     "v1_2_unversioned",
		ReadAt:          now,
		Samples:         samples,
	}, nil
}

func (a *HTTPV12Adapter) readExtMeters(ctx context.Context, endpoint string) (MeterReadResult, error) {
	var resp v12ExtMetersResponse
	if _, err := a.getJSON(ctx, endpoint, &resp); err != nil {
		return MeterReadResult{}, err
	}
	if resp.SchemaVersion != nil {
		if err := validateSchemaVersion(resp.SchemaVersion, "1.2-ext", "2", "1.2"); err != nil {
			return MeterReadResult{}, err
		}
	}
	gotID := resp.AssetDeviceID
	if gotID == "" {
		gotID = resp.DeviceID
	}
	if err := validateAssetID(gotID, *a.cfg.AssetDeviceID); err != nil {
		return MeterReadResult{}, err
	}
	now := a.nowFn().UTC()
	epoch := strings.TrimSpace(resp.SourceEpoch)
	if epoch == "" {
		epoch = "default"
	}
	allowed := map[string]MeterMapping{}
	for _, m := range a.cfg.Meters {
		allowed[m.MeterCode] = m
	}
	samples := make([]contractv2.MeterSampleV2, 0, len(resp.Meters))
	for _, item := range resp.Meters {
		if len(allowed) > 0 {
			cfgMap, ok := allowed[item.MeterCode]
			if !ok {
				continue
			}
			if cfgMap.ExpectedUnit != "" && item.Unit != cfgMap.ExpectedUnit {
				item.Quality = "BAD"
			}
		}
		var obsAt *time.Time
		if item.ObservedAt != nil {
			if parsed, err := time.Parse(time.RFC3339Nano, *item.ObservedAt); err == nil {
				t := parsed.UTC()
				obsAt = &t
			}
		}
		tb := normalizeTimeBasis(item.TimeBasis)
		if tb == "UNKNOWN" {
			obsAt = nil
		}
		q := normalizeQuality(item.Quality)
		// R-F04 P1-08: Mirror SNAPSHOT future-skew protection on extended meters.
		if obsAt != nil && obsAt.After(now.Add(a.cfg.FutureSkewTolerance())) && q == "GOOD" {
			q = "UNCERTAIN"
		}
		val := item.Value
		if q == "MISSING" || val == nil {
			q = "MISSING"
			val = nil
		}
		samples = append(samples, contractv2.MeterSampleV2{
			MeterCode:    item.MeterCode,
			PointCode:    item.PointCode,
			Metric:       item.Metric,
			FactId:       item.FactID,
			SourceSeq:    item.SourceSeq,
			CounterEpoch: item.CounterEpoch,
			ObservedAt:   obsAt,
			TimeBasis:    tb,
			Unit:         item.Unit,
			Quality:      q,
			Value:        val,
			BusinessDate: item.BusinessDate,
			Revision:     item.Revision,
			Finality:     item.Finality,
		})
	}
	return MeterReadResult{
		SourceNamespace: *a.cfg.SourceNamespace,
		SourceEpoch:     epoch,
		ReadAt:          now,
		Samples:         samples,
	}, nil
}

func (a *HTTPV12Adapter) ReadEvents(ctx context.Context, cursor string) (EventReadResult, error) {
	if !a.eventMu.TryLock() {
		return EventReadResult{}, errors.New("event read already in flight")
	}
	defer a.eventMu.Unlock()

	endpoint := fmt.Sprintf("%s/api/crane/v1/devices/%s/events?after=%s&limit=100",
		a.baseTrim, url.PathEscape(*a.cfg.AssetDeviceID), url.QueryEscape(cursor))
	if a.cfg.AdapterKind == "http_v1_2" {
		return a.readOrigEvents(ctx, endpoint)
	}
	return a.readExtEvents(ctx, endpoint)
}

type v12ExtAlarmStateResponse struct {
	SchemaVersion    any                          `json:"schemaVersion"`
	AssetDeviceID    string                       `json:"assetDeviceId"`
	DeviceID         string                       `json:"deviceId"`
	SourceEpoch      string                       `json:"sourceEpoch"`
	Scope            string                       `json:"scope"`
	SnapshotID       string                       `json:"snapshotId"`
	Complete         bool                         `json:"complete"`
	AsOf             *string                      `json:"asOf"`
	ThroughCursor    *string                      `json:"throughCursor"`
	ActiveConditions []contractv2.ActiveCondition `json:"activeConditions"`
}

// ReadAlarmState fetches the complete active-alarm state snapshot for safe HTTP 410 cursor recovery (R-F04 P0-03).
func (a *HTTPV12Adapter) ReadAlarmState(ctx context.Context) (AlarmStateReadResult, error) {
	if a.cfg.AdapterKind == "http_v1_2" {
		return AlarmStateReadResult{}, errors.New("original http_v1_2 does not support active alarm state reconciliation")
	}
	endpoint := fmt.Sprintf("%s/api/crane/v1/devices/%s/alarms/active",
		a.baseTrim, url.PathEscape(*a.cfg.AssetDeviceID))
	var resp v12ExtAlarmStateResponse
	if _, err := a.getJSON(ctx, endpoint, &resp); err != nil {
		return AlarmStateReadResult{}, err
	}
	if resp.SchemaVersion != nil {
		if err := validateSchemaVersion(resp.SchemaVersion, "1.2-ext", "2", "1.2"); err != nil {
			return AlarmStateReadResult{}, err
		}
	}
	gotID := resp.AssetDeviceID
	if gotID == "" {
		gotID = resp.DeviceID
	}
	if err := validateAssetID(gotID, *a.cfg.AssetDeviceID); err != nil {
		return AlarmStateReadResult{}, err
	}
	epoch := strings.TrimSpace(resp.SourceEpoch)
	if epoch == "" {
		epoch = "default"
	}
	scope := strings.TrimSpace(resp.Scope)
	if scope == "" {
		scope = "default"
	}
	asOf := a.nowFn().UTC()
	if resp.AsOf != nil && strings.TrimSpace(*resp.AsOf) != "" {
		parsed, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(*resp.AsOf))
		if err != nil {
			return AlarmStateReadResult{}, fmt.Errorf("%w: invalid alarm state asOf", ErrSourceRead)
		}
		asOf = parsed.UTC()
	}
	throughCur := ""
	if resp.ThroughCursor != nil {
		throughCur = strings.TrimSpace(*resp.ThroughCursor)
	}
	active := resp.ActiveConditions
	if active == nil {
		active = []contractv2.ActiveCondition{}
	}
	for i := range active {
		if active[i].TimeBasis == "" {
			active[i].TimeBasis = "UNKNOWN"
		}
	}
	snapID := strings.TrimSpace(resp.SnapshotID)
	if snapID == "" {
		snapID = fmt.Sprintf("snap-%s-%d", epoch, asOf.UnixNano())
	}
	return AlarmStateReadResult{
		SourceNamespace:  *a.cfg.SourceNamespace,
		SourceEpoch:      epoch,
		Scope:            scope,
		SnapshotID:       snapID,
		Complete:         resp.Complete,
		AsOf:             asOf,
		ThroughCursor:    throughCur,
		ActiveConditions: active,
	}, nil
}

func (a *HTTPV12Adapter) readOrigEvents(ctx context.Context, endpoint string) (EventReadResult, error) {
	var resp v12OrigEventsResponse
	if _, err := a.getJSON(ctx, endpoint, &resp); err != nil {
		return EventReadResult{}, err
	}
	if err := validateSchemaVersion(resp.SchemaVersion, "1.2", "1", "v1.2"); err != nil {
		return EventReadResult{}, err
	}
	if err := validateAssetID(resp.AssetDeviceID, *a.cfg.AssetDeviceID); err != nil {
		return EventReadResult{}, err
	}
	now := a.nowFn().UTC()
	events := make([]contractv2.AlarmEventPayload, 0, len(resp.Events))
	for _, ev := range resp.Events {
		kind := strings.ToUpper(strings.TrimSpace(ev.Kind))
		// Original V1.2 kind="EVENT" is an informational event and MUST NEVER be coerced into alarm CLEARED!
		var evType string
		switch kind {
		case "ALARM", "FAULT", "OCCURRED":
			evType = "OCCURRED"
		case "EVENT":
			// R-F04 P1-10: Original V1.2 Word spec uses kind="EVENT" for recoveries and other general events.
			// Preserve as INFORMATION (never silently drop, and NEVER coerce into alarm CLEARED!).
			evType = "INFORMATION"
		default:
			continue
		}
		var occ *time.Time
		tb := "UNKNOWN"
		if ev.OccurredAt != nil && strings.TrimSpace(*ev.OccurredAt) != "" {
			if parsed, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(*ev.OccurredAt)); err == nil {
				t := parsed.UTC()
				occ = &t
				tb = "SOURCE_TIME"
			}
		}
		sev := strings.ToUpper(strings.TrimSpace(ev.Severity))
		if sev != "INFO" && sev != "WARNING" && sev != "CRITICAL" {
			sev = "WARNING"
		}
		condKey := ev.PointCode + "." + ev.Code
		if ev.PointCode == "" {
			condKey = ev.Code
		}
		var seqPtr *string
		if strings.TrimSpace(ev.Cursor) != "" {
			c := strings.TrimSpace(ev.Cursor)
			seqPtr = &c
		}
		events = append(events, contractv2.AlarmEventPayload{
			SourceNamespace: *a.cfg.SourceNamespace,
			SourceEpoch:     "v1_2_unversioned",
			FactId:          ev.EventID,
			SourceSeq:       seqPtr,
			OccurredAt:      occ,
			TimeBasis:       tb,
			ConditionKey:    condKey,
			InstanceId:      ev.EventID,
			EventType:       evType,
			Severity:        sev,
			Code:            ev.Code,
			Text:            ev.Text,
		})
	}
	return EventReadResult{
		SourceNamespace: *a.cfg.SourceNamespace,
		SourceEpoch:     "v1_2_unversioned",
		ReadAt:          now,
		Events:          events,
		NextCursor:      resp.NextCursor,
		HasMore:         resp.HasMore,
	}, nil
}

func (a *HTTPV12Adapter) readExtEvents(ctx context.Context, endpoint string) (EventReadResult, error) {
	var resp v12ExtEventsResponse
	if _, err := a.getJSON(ctx, endpoint, &resp); err != nil {
		return EventReadResult{}, err
	}
	if resp.SchemaVersion != nil {
		if err := validateSchemaVersion(resp.SchemaVersion, "1.2-ext", "2", "1.2"); err != nil {
			return EventReadResult{}, err
		}
	}
	gotID := resp.AssetDeviceID
	if gotID == "" {
		gotID = resp.DeviceID
	}
	if err := validateAssetID(gotID, *a.cfg.AssetDeviceID); err != nil {
		return EventReadResult{}, err
	}
	now := a.nowFn().UTC()
	epoch := strings.TrimSpace(resp.SourceEpoch)
	if epoch == "" {
		epoch = "default"
	}
	events := make([]contractv2.AlarmEventPayload, 0, len(resp.Events))
	for _, ev := range resp.Events {
		var occ *time.Time
		if ev.OccurredAt != nil {
			if parsed, err := time.Parse(time.RFC3339Nano, *ev.OccurredAt); err == nil {
				t := parsed.UTC()
				occ = &t
			}
		}
		tb := normalizeTimeBasis(ev.TimeBasis)
		if tb == "UNKNOWN" {
			occ = nil
		}
		events = append(events, contractv2.AlarmEventPayload{
			SourceNamespace: *a.cfg.SourceNamespace,
			SourceEpoch:     epoch,
			FactId:          ev.FactID,
			SourceSeq:       ev.SourceSeq,
			OccurredAt:      occ,
			TimeBasis:       tb,
			ConditionKey:    ev.ConditionKey,
			InstanceId:      ev.InstanceID,
			EventType:       ev.EventType,
			Severity:        ev.Severity,
			Code:            ev.Code,
			Text:            ev.Text,
		})
	}
	return EventReadResult{
		SourceNamespace: *a.cfg.SourceNamespace,
		SourceEpoch:     epoch,
		ReadAt:          now,
		Events:          events,
		NextCursor:      resp.NextCursor,
		HasMore:         resp.HasMore,
	}, nil
}

func parseFiniteNumber(v any) (float64, bool) {
	switch n := v.(type) {
	case json.Number:
		f, err := n.Float64()
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return 0, false
		}
		return f, true
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) {
			return 0, false
		}
		return n, true
	default:
		return 0, false
	}
}

func normalizeQuality(q string) string {
	switch strings.ToUpper(strings.TrimSpace(q)) {
	case "GOOD", "UNCERTAIN", "BAD", "MISSING":
		return strings.ToUpper(strings.TrimSpace(q))
	default:
		return "BAD"
	}
}

func normalizeHealth(h string) string {
	switch strings.ToUpper(strings.TrimSpace(h)) {
	case "OK", "DEGRADED", "ERROR", "UNKNOWN":
		return strings.ToUpper(strings.TrimSpace(h))
	default:
		return "UNKNOWN"
	}
}

func normalizeTimeBasis(tb string) string {
	switch strings.ToUpper(strings.TrimSpace(tb)) {
	case "SOURCE_TIME", "VERIFIED_READ", "EDGE_RECEIVE", "UNKNOWN":
		return strings.ToUpper(strings.TrimSpace(tb))
	default:
		return "UNKNOWN"
	}
}
