package contractv2

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	// MaxPayloadBytes is the strict JSON wire payload size ceiling (24 KiB).
	MaxPayloadBytes = 24 * 1024
	// MaxPacketBytes is the broker MQTT packet size ceiling (32 KiB).
	MaxPacketBytes = 32 * 1024
	// MaxJSONDepth guards against deeply nested payloads before schema checks.
	MaxJSONDepth = 16
	// MaxSafeInt is IEEE-754 2^53 - 1, aligned with JSON/JS safe integer bounds.
	MaxSafeInt = int64(9007199254740991)
)

var (
	ErrPayloadTooLarge = errors.New("v2 payload exceeds 24KiB limit")
	ErrPacketTooLarge  = errors.New("v2 MQTT packet exceeds 32KiB limit")
	ErrInvalidUTF8     = errors.New("v2 payload is not valid UTF-8")
	ErrDuplicateKey    = errors.New("v2 JSON contains duplicate or case-conflicting key")
	ErrTrailingData    = errors.New("v2 JSON contains trailing data")
	ErrDepthExceeded   = errors.New("v2 JSON nesting depth exceeded")
)

var (
	identifierPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,80}$`)
	patternCache      = map[string]*regexp.Regexp{}
)

func ValidID(s string) bool { return identifierPattern.MatchString(s) }

func Topic(tenant, project, device, suffix string) (string, error) {
	if !ValidID(tenant) || !ValidID(project) || !ValidID(device) {
		return "", errors.New("invalid v2 topic identity")
	}
	if _, ok := Topics[suffix]; !ok {
		return "", errors.New("unknown v2 topic suffix")
	}
	return "crane/v2/" + tenant + "/" + project + "/" + device + "/" + suffix, nil
}

func ParseTopic(topic string) (tenant, project, device, suffix string, err error) {
	p := strings.Split(topic, "/")
	if len(p) < 6 || p[0] != "crane" || p[1] != "v2" {
		err = errors.New("invalid v2 topic")
		return
	}
	tenant, project, device, suffix = p[2], p[3], p[4], strings.Join(p[5:], "/")
	_, err = Topic(tenant, project, device, suffix)
	return
}

// PayloadDigest computes the canonical SHA-256 lowercase hex digest over exact raw MQTT payload bytes.
func PayloadDigest(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// EstimateMQTTPacketBytes returns a conservative MQTT 5 PUBLISH packet byte count
// (fixed header 5B + topic len 2B + topic + packet ID 2B + properties margin 64B + payload).
func EstimateMQTTPacketBytes(topic string, payload []byte) int {
	return 5 + 2 + len(topic) + 2 + 64 + len(payload)
}

// CheckPacketSize validates both the raw 24KiB payload ceiling and 32KiB MQTT packet ceiling.
func CheckPacketSize(topic string, payload []byte) error {
	if len(payload) > MaxPayloadBytes {
		return ErrPayloadTooLarge
	}
	if EstimateMQTTPacketBytes(topic, payload) > MaxPacketBytes {
		return ErrPacketTooLarge
	}
	return nil
}

// CompareDecimalUint compares two canonical non-negative base-10 integer strings without float64.
// Returns -1 if a < b, 0 if a == b, +1 if a > b.
func CompareDecimalUint(a, b string) int {
	na := strings.TrimLeft(a, "0")
	nb := strings.TrimLeft(b, "0")
	if len(na) != len(nb) {
		if len(na) < len(nb) {
			return -1
		}
		return 1
	}
	return strings.Compare(na, nb)
}

// Payload decodes a validated envelope's payload into T. Decode or Validate must have run first.
func Payload[T any](m Envelope) (T, error) {
	var v T
	if err := json.Unmarshal(m.Payload, &v); err != nil {
		return v, err
	}
	return v, nil
}

// WithPayload encodes payload into Envelope.Payload; returns an error if marshalling fails.
func WithPayload(m Envelope, payload any) (Envelope, error) {
	b, err := json.Marshal(payload)
	if err != nil {
		return Envelope{}, err
	}
	m.Payload = b
	return m, nil
}

// CheckStrictJSON verifies UTF-8 validity, raw byte budget, finite nesting depth,
// no duplicate keys (including case-insensitive aliases), and no trailing tokens.
func CheckStrictJSON(raw []byte, maxDepth int) error {
	if len(raw) == 0 {
		return errors.New("empty v2 JSON payload")
	}
	if len(raw) > MaxPayloadBytes {
		return ErrPayloadTooLarge
	}
	if !utf8.Valid(raw) {
		return ErrInvalidUTF8
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := walkStrictJSON(dec, 0, maxDepth); err != nil {
		return err
	}
	if tok, err := dec.Token(); err != io.EOF {
		if err != nil {
			return err
		}
		return fmt.Errorf("%w: unexpected token %v", ErrTrailingData, tok)
	}
	return nil
}

func walkStrictJSON(dec *json.Decoder, depth, maxDepth int) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	delim, ok := tok.(json.Delim)
	if !ok {
		return nil
	}
	if depth+1 > maxDepth {
		return ErrDepthExceeded
	}
	switch delim {
	case '{':
		seenExact := map[string]struct{}{}
		seenLower := map[string]string{}
		for dec.More() {
			kTok, err := dec.Token()
			if err != nil {
				return err
			}
			key, ok := kTok.(string)
			if !ok {
				return errors.New("expected JSON object key")
			}
			if _, dup := seenExact[key]; dup {
				return fmt.Errorf("%w: %s", ErrDuplicateKey, key)
			}
			low := strings.ToLower(key)
			if prev, dup := seenLower[low]; dup {
				return fmt.Errorf("%w: %s conflicts with %s", ErrDuplicateKey, key, prev)
			}
			seenExact[key] = struct{}{}
			seenLower[low] = key
			if err := walkStrictJSON(dec, depth+1, maxDepth); err != nil {
				return err
			}
		}
		endTok, err := dec.Token()
		if err != nil {
			return err
		}
		if endTok != json.Delim('}') {
			return errors.New("expected closing brace")
		}
	case '[':
		for dec.More() {
			if err := walkStrictJSON(dec, depth+1, maxDepth); err != nil {
				return err
			}
		}
		endTok, err := dec.Token()
		if err != nil {
			return err
		}
		if endTok != json.Delim(']') {
			return errors.New("expected closing bracket")
		}
	default:
		return errors.New("unexpected JSON delimiter")
	}
	return nil
}

type fieldSchema struct {
	AnyOf     []fieldSchema `json:"anyOf"`
	Items     *fieldSchema  `json:"items"`
	Type      string        `json:"type"`
	Ref       string        `json:"$ref"`
	Format    string        `json:"format"`
	Pattern   string        `json:"pattern"`
	Enum      []string      `json:"enum"`
	Const     *float64      `json:"const"`
	Minimum   *float64      `json:"minimum"`
	Maximum   *float64      `json:"maximum"`
	MinLength int           `json:"minLength"`
	MaxLength *int          `json:"maxLength"`
	MaxItems  *int          `json:"maxItems"`
}

type objectSchema struct {
	Properties map[string]fieldSchema `json:"properties"`
}

var wireSchemas = func() map[string]objectSchema {
	var v map[string]objectSchema
	if err := json.Unmarshal([]byte(schemaJSON), &v); err != nil {
		panic(err)
	}
	for _, obj := range v {
		for _, prop := range obj.Properties {
			cachePatterns(prop)
		}
	}
	return v
}()

func cachePatterns(f fieldSchema) {
	if f.Pattern != "" {
		if _, ok := patternCache[f.Pattern]; !ok {
			patternCache[f.Pattern] = regexp.MustCompile(f.Pattern)
		}
	}
	for _, a := range f.AnyOf {
		cachePatterns(a)
	}
	if f.Items != nil {
		cachePatterns(*f.Items)
	}
}

func validateObject(name string, raw []byte) error {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || fields == nil {
		return errors.New("expected object: " + name)
	}
	schema, ok := wireSchemas[name]
	if !ok {
		return errors.New("unknown schema: " + name)
	}
	if len(fields) != len(schema.Properties) {
		return errors.New("missing or unknown fields: " + name)
	}
	for key, rule := range schema.Properties {
		b, ok := fields[key]
		if !ok {
			return fmt.Errorf("required %s.%s", name, key)
		}
		trimmed := bytes.TrimSpace(b)
		if len(rule.AnyOf) > 0 {
			if bytes.Equal(trimmed, []byte("null")) {
				continue
			}
			rule = rule.AnyOf[0]
		}
		if bytes.Equal(trimmed, []byte("null")) {
			return fmt.Errorf("required %s.%s", name, key)
		}
		if rule.Type == "array" {
			var values []json.RawMessage
			if json.Unmarshal(trimmed, &values) != nil || values == nil || rule.Items == nil || rule.Items.Ref == "" {
				return fmt.Errorf("array required: %s", key)
			}
			if rule.MaxItems != nil && len(values) > *rule.MaxItems {
				return fmt.Errorf("too many items: %s", key)
			}
			refName := strings.TrimPrefix(rule.Items.Ref, "#/$defs/")
			for _, value := range values {
				if err := validateObject(refName, value); err != nil {
					return err
				}
			}
			continue
		}
		if rule.Ref != "" {
			if err := validateObject(strings.TrimPrefix(rule.Ref, "#/$defs/"), trimmed); err != nil {
				return err
			}
			continue
		}
		switch rule.Type {
		case "boolean":
			var v bool
			if json.Unmarshal(trimmed, &v) != nil {
				return fmt.Errorf("boolean required: %s", key)
			}
		case "string":
			var v string
			if json.Unmarshal(trimmed, &v) != nil {
				return fmt.Errorf("string required: %s", key)
			}
			length := utf8.RuneCountInString(v)
			if length < rule.MinLength || (rule.MaxLength != nil && length > *rule.MaxLength) || (len(rule.Enum) > 0 && !slices.Contains(rule.Enum, v)) {
				return fmt.Errorf("invalid string: %s", key)
			}
			if rule.Pattern != "" {
				re := patternCache[rule.Pattern]
				if re == nil {
					re = regexp.MustCompile(rule.Pattern)
				}
				if !re.MatchString(v) {
					return fmt.Errorf("invalid pattern: %s", key)
				}
			}
			if rule.Format == "date-time" {
				if _, err := time.Parse(time.RFC3339Nano, v); err != nil {
					return fmt.Errorf("invalid time: %s", key)
				}
			}
		case "integer":
			var num json.Number
			dec := json.NewDecoder(bytes.NewReader(trimmed))
			dec.UseNumber()
			if err := dec.Decode(&num); err != nil {
				return fmt.Errorf("integer required: %s", key)
			}
			iv, err := num.Int64()
			if err != nil {
				return fmt.Errorf("integer required: %s", key)
			}
			fv := float64(iv)
			if (rule.Const != nil && fv != *rule.Const) || (rule.Minimum != nil && fv < *rule.Minimum) || (rule.Maximum != nil && fv > *rule.Maximum) {
				return fmt.Errorf("invalid integer: %s", key)
			}
		default:
			var v float64
			if json.Unmarshal(trimmed, &v) != nil || math.IsNaN(v) || math.IsInf(v, 0) {
				return fmt.Errorf("number required: %s", key)
			}
			if (rule.Const != nil && v != *rule.Const) || (rule.Minimum != nil && v < *rule.Minimum) || (rule.Maximum != nil && v > *rule.Maximum) {
				return fmt.Errorf("invalid number: %s", key)
			}
		}
	}
	return nil
}

// Validate checks a Go-constructed V2 Envelope and its semantic invariants.
func Validate(m Envelope) error {
	raw, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return validateRawEnvelope(raw, m)
}

// Decode strictly validates raw MQTT payload bytes against topic identity, size/UTF-8/JSON prechecks,
// schema rules, and V2 semantic invariants. Never returns a zero-valued payload on failure.
func Decode(topic string, raw []byte) (Envelope, error) {
	var m Envelope
	tenant, project, device, suffix, err := ParseTopic(topic)
	if err != nil {
		return Envelope{}, err
	}
	if err := CheckPacketSize(topic, raw); err != nil {
		return Envelope{}, err
	}
	if err := CheckStrictJSON(raw, MaxJSONDepth); err != nil {
		return Envelope{}, err
	}
	var original map[string]json.RawMessage
	if err := json.Unmarshal(raw, &original); err != nil {
		return Envelope{}, err
	}
	payloadRaw, hasPayload := original["payload"]
	if !hasPayload || bytes.Equal(bytes.TrimSpace(payloadRaw), []byte("null")) {
		return Envelope{}, errors.New("required Envelope.payload")
	}
	delete(original, "payload")
	meta, err := json.Marshal(original)
	if err != nil {
		return Envelope{}, err
	}
	if err := validateObject("Envelope", meta); err != nil {
		return Envelope{}, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&m); err != nil {
		return Envelope{}, err
	}
	if m.TenantId != tenant || m.ProjectId != project || m.DeviceId != device {
		return Envelope{}, errors.New("v2 topic and envelope identity mismatch")
	}
	if !slices.Contains(TopicKinds[suffix], m.Kind) {
		return Envelope{}, errors.New("v2 kind does not match topic")
	}
	if err := validatePayloadAndSemantics(m); err != nil {
		return Envelope{}, err
	}
	return m, nil
}

func validateRawEnvelope(raw []byte, m Envelope) error {
	if err := CheckStrictJSON(raw, MaxJSONDepth); err != nil {
		return err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return err
	}
	payloadRaw, ok := fields["payload"]
	if !ok || bytes.Equal(bytes.TrimSpace(payloadRaw), []byte("null")) {
		return errors.New("required Envelope.payload")
	}
	delete(fields, "payload")
	meta, err := json.Marshal(fields)
	if err != nil {
		return err
	}
	if err := validateObject("Envelope", meta); err != nil {
		return err
	}
	return validatePayloadAndSemantics(m)
}

func validatePayloadAndSemantics(m Envelope) error {
	name, ok := KindPayloads[m.Kind]
	if !ok {
		return errors.New("unknown v2 message kind")
	}
	if err := validateObject(name, m.Payload); err != nil {
		return err
	}
	switch m.Kind {
	case "SNAPSHOT":
		p, err := Payload[SnapshotPayload](m)
		if err != nil {
			return err
		}
		return validateObservations(p.Observations)
	case "LIVE":
		p, err := Payload[LiveTelemetryPayload](m)
		if err != nil {
			return err
		}
		return validateObservations(p.Observations)
	case "METER":
		p, err := Payload[MeterBatchPayload](m)
		if err != nil {
			return err
		}
		return validateMeterBatch(p)
	case "ALARM", "EVENT":
		p, err := Payload[AlarmEventPayload](m)
		if err != nil {
			return err
		}
		if p.TimeBasis == "UNKNOWN" && p.OccurredAt != nil {
			return errors.New("alarm/event with UNKNOWN timeBasis must have null occurredAt")
		}
	case "ALARM_STATE":
		p, err := Payload[AlarmStatePayload](m)
		if err != nil {
			return err
		}
		for _, c := range p.ActiveConditions {
			if c.TimeBasis == "UNKNOWN" && c.OccurredAt != nil {
				return errors.New("activeCondition with UNKNOWN timeBasis must have null occurredAt")
			}
		}
	}
	return nil
}

func validateObservations(obs []Observation) error {
	seen := make(map[string]struct{}, len(obs))
	for _, o := range obs {
		if _, dup := seen[o.SignalCode]; dup {
			return fmt.Errorf("duplicate signalCode in batch: %s", o.SignalCode)
		}
		seen[o.SignalCode] = struct{}{}
		hasNum := o.NumberValue != nil
		hasEnum := o.EnumValue != nil
		hasBool := o.BoolValue != nil
		nonNull := 0
		if hasNum {
			nonNull++
			if math.IsNaN(*o.NumberValue) || math.IsInf(*o.NumberValue, 0) {
				return fmt.Errorf("non-finite numberValue: %s", o.SignalCode)
			}
		}
		if hasEnum {
			nonNull++
		}
		if hasBool {
			nonNull++
		}
		if nonNull > 1 {
			return fmt.Errorf("multiple value fields set on observation: %s", o.SignalCode)
		}
		if o.Quality == "MISSING" {
			if nonNull != 0 {
				return fmt.Errorf("MISSING observation must have all value fields null: %s", o.SignalCode)
			}
		} else {
			if o.Quality == "GOOD" && nonNull == 0 {
				return fmt.Errorf("GOOD observation requires typed value: %s", o.SignalCode)
			}
			if nonNull == 1 {
				switch o.ValueKind {
				case "NUMBER":
					if !hasNum {
						return fmt.Errorf("valueKind NUMBER requires numberValue: %s", o.SignalCode)
					}
				case "ENUM":
					if !hasEnum {
						return fmt.Errorf("valueKind ENUM requires enumValue: %s", o.SignalCode)
					}
				case "BOOL":
					if !hasBool {
						return fmt.Errorf("valueKind BOOL requires boolValue: %s", o.SignalCode)
					}
				}
			}
		}
		if o.TimeBasis == "UNKNOWN" && o.ObservedAt != nil {
			return fmt.Errorf("UNKNOWN timeBasis must have null observedAt: %s", o.SignalCode)
		}
		if o.TimeBasis != "UNKNOWN" && o.Quality == "GOOD" && o.ObservedAt == nil {
			return fmt.Errorf("GOOD observation with known timeBasis requires observedAt: %s", o.SignalCode)
		}
	}
	return nil
}

func isDailyMetric(metric string) bool {
	return metric == "daily_auto_hours" || metric == "production_tonnes" || metric == "daily_job_count"
}

func validateMeterBatch(b MeterBatchPayload) error {
	if len(b.Samples) == 0 {
		return errors.New("meter batch must contain at least one sample")
	}
	seenMeter := make(map[string]struct{}, len(b.Samples))
	for _, s := range b.Samples {
		if _, dup := seenMeter[s.MeterCode]; dup {
			return fmt.Errorf("meter batch contains more than one sample for meterCode %s", s.MeterCode)
		}
		seenMeter[s.MeterCode] = struct{}{}
		if s.Quality == "GOOD" && s.Value == nil {
			return fmt.Errorf("GOOD meter sample requires value: %s", s.MeterCode)
		}
		if s.Quality == "MISSING" && s.Value != nil {
			return fmt.Errorf("MISSING meter sample must have null value: %s", s.MeterCode)
		}
		if s.TimeBasis == "UNKNOWN" && s.ObservedAt != nil {
			return fmt.Errorf("UNKNOWN timeBasis must have null observedAt: %s", s.MeterCode)
		}
		if isDailyMetric(s.Metric) {
			if s.BusinessDate == nil || s.Revision == nil || s.Finality == nil {
				return fmt.Errorf("daily meter requires businessDate, revision and finality: %s", s.MeterCode)
			}
			if _, err := time.Parse("2006-01-02", *s.BusinessDate); err != nil {
				return fmt.Errorf("invalid businessDate: %s", s.MeterCode)
			}
			if s.CounterEpoch != nil {
				return fmt.Errorf("daily meter must have null counterEpoch: %s", s.MeterCode)
			}
		} else {
			if s.BusinessDate != nil || s.Revision != nil || s.Finality != nil {
				return fmt.Errorf("cumulative/state meter must have null businessDate/revision/finality: %s", s.MeterCode)
			}
		}
	}
	return nil
}
