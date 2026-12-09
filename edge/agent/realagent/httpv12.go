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

// SourceAdapter defines the read-only southbound acquisition boundary.
type SourceAdapter interface {
	ReadSnapshot(ctx context.Context) (ObservationBatch, error)
	ReadMeters(ctx context.Context) (MeterReadResult, error)
	ReadEvents(ctx context.Context, cursor string) (EventReadResult, error)
}

// HTTPV12Adapter reads strictly via HTTP GET from the three V1.2 endpoints:
//   - GET /api/crane/v1/devices/{assetDeviceId}/snapshot
//   - GET /api/crane/v1/devices/{assetDeviceId}/meters
//   - GET /api/crane/v1/devices/{assetDeviceId}/events?after={cursor}&limit=100
//
// Security & correctness guarantees:
//   - GET only; never writes to PLC/source;
//   - redirects disabled (never follows redirects to unapproved targets);
//   - bounded response body, bounded timeout, single in-flight guard per group;
//   - HTTP 200 does not imply PLC success: each field is checked for quality, unit, and timeBasis;
//   - never fabricates 0 for missing signals or fabricates observedAt when timeBasis is UNKNOWN.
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
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	if err := dec.Decode(out); err != nil {
		return resp.StatusCode, fmt.Errorf("%w: invalid JSON: %v", ErrSourceRead, err)
	}
	return resp.StatusCode, nil
}

type v12SnapshotField struct {
	Value      any     `json:"value"`
	Unit       *string `json:"unit"`
	Quality    string  `json:"quality"`
	ObservedAt *string `json:"observedAt"`
	SourceTime *string `json:"sourceTime"`
	TimeBasis  string  `json:"timeBasis"`
}

type v12SnapshotResponse struct {
	DeviceID         string                      `json:"deviceId"`
	SourceEpoch      string                      `json:"sourceEpoch"`
	SampledAt        *string                     `json:"sampledAt"`
	SampledAtIsFresh bool                        `json:"sampledAtVerified"`
	ControllerHealth string                      `json:"controllerHealth"`
	SensorHealth     string                      `json:"sensorHealth"`
	Signals          map[string]v12SnapshotField `json:"signals"`
}

func (a *HTTPV12Adapter) ReadSnapshot(ctx context.Context) (ObservationBatch, error) {
	if !a.snapMu.TryLock() {
		return ObservationBatch{}, errors.New("snapshot read already in flight")
	}
	defer a.snapMu.Unlock()

	endpoint := fmt.Sprintf("%s/api/crane/v1/devices/%s/snapshot", a.baseTrim, url.PathEscape(*a.cfg.AssetDeviceID))
	var resp v12SnapshotResponse
	if _, err := a.getJSON(ctx, endpoint, &resp); err != nil {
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
			// Configured signal absent from source response -> explicit MISSING (never 0!).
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
		o := normalizeObservation(mapping, raw, fallbackObserved, now, a.cfg.FutureSkewTolerance())
		obs = append(obs, o)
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

func normalizeObservation(m SignalMapping, raw v12SnapshotField, fallbackObserved *time.Time, now time.Time, skew time.Duration) contractv2.Observation {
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

	// Never fabricate observedAt if timeBasis is UNKNOWN.
	if o.TimeBasis == "UNKNOWN" {
		o.ObservedAt = nil
	}
	if o.ObservedAt == nil {
		o.TimeBasis = "UNKNOWN"
	} else if o.ObservedAt.After(now.Add(skew)) {
		// Future timestamp beyond tolerance -> mark UNCERTAIN.
		if o.Quality == "GOOD" {
			o.Quality = "UNCERTAIN"
		}
	}

	// Unit mismatch check: if expectedUnit is configured and source reports a different unit -> BAD.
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
		// V2 contract: GOOD observation with known value but no freshness evidence cannot claim verified GOOD.
		o.Quality = "UNCERTAIN"
	}
	return o
}

type v12MeterItem struct {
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

type v12MetersResponse struct {
	DeviceID    string         `json:"deviceId"`
	SourceEpoch string         `json:"sourceEpoch"`
	Meters      []v12MeterItem `json:"meters"`
}

func (a *HTTPV12Adapter) ReadMeters(ctx context.Context) (MeterReadResult, error) {
	if !a.meterMu.TryLock() {
		return MeterReadResult{}, errors.New("meter read already in flight")
	}
	defer a.meterMu.Unlock()

	endpoint := fmt.Sprintf("%s/api/crane/v1/devices/%s/meters", a.baseTrim, url.PathEscape(*a.cfg.AssetDeviceID))
	var resp v12MetersResponse
	if _, err := a.getJSON(ctx, endpoint, &resp); err != nil {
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
				// Unit mismatch -> downgrade to BAD rather than silently converting.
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

type v12EventItem struct {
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

type v12EventsResponse struct {
	DeviceID    string         `json:"deviceId"`
	SourceEpoch string         `json:"sourceEpoch"`
	NextCursor  string         `json:"nextCursor"`
	HasMore     bool           `json:"hasMore"`
	Events      []v12EventItem `json:"events"`
}

func (a *HTTPV12Adapter) ReadEvents(ctx context.Context, cursor string) (EventReadResult, error) {
	if !a.eventMu.TryLock() {
		return EventReadResult{}, errors.New("event read already in flight")
	}
	defer a.eventMu.Unlock()

	endpoint := fmt.Sprintf("%s/api/crane/v1/devices/%s/events?after=%s&limit=100",
		a.baseTrim, url.PathEscape(*a.cfg.AssetDeviceID), url.QueryEscape(cursor))
	var resp v12EventsResponse
	if _, err := a.getJSON(ctx, endpoint, &resp); err != nil {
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
