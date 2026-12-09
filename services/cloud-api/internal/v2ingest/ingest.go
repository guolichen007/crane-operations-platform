// Package v2ingest handles V2 REAL MQTT messages with DB-backed commissioning authorization,
// strict separation of connection vs. observation ordering domains, and isolated diagnostic storage.
package v2ingest

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	contractv2 "github.com/guolichen007/crane-operations-platform/contracts/go/v2"
	"github.com/guolichen007/crane-operations-platform/internal/commissioning"
)

const (
	DefaultFutureSkewTolerance     = 30 * time.Second
	DefaultConnFreshnessWindow     = 90 * time.Second
	DefaultObsFreshnessWindow      = 60 * time.Second
	maxDiagnosticHistoryPerRuntime = 2000
)

type Config struct {
	FutureSkewTolerance time.Duration
	ConnFreshnessWindow time.Duration
	ObsFreshnessWindow  time.Duration
}

func (c Config) withDefaults() Config {
	if c.FutureSkewTolerance <= 0 {
		c.FutureSkewTolerance = DefaultFutureSkewTolerance
	}
	if c.ConnFreshnessWindow <= 0 {
		c.ConnFreshnessWindow = DefaultConnFreshnessWindow
	}
	if c.ObsFreshnessWindow <= 0 {
		c.ObsFreshnessWindow = DefaultObsFreshnessWindow
	}
	return c
}

type IngestResult struct {
	Accepted  bool
	Code      string
	AssetID   string
	RuntimeID string
	Stored    int
}

// HandlePresence processes non-retained BIRTH, LWT, and DEATH in the connection ordering domain.
func HandlePresence(ctx context.Context, db *sql.DB, env contractv2.Envelope, now time.Time) (IngestResult, error) {
	return HandlePresenceWithOptions(ctx, db, env, now, false)
}

// HandlePresenceWithOptions processes BIRTH, LWT, and DEATH strictly in the connection ordering domain (R06).
// A retained BIRTH is recorded as historical declaration only (connectivity='UNKNOWN', last_seen_at untouched)
// and NEVER flips connectivity to ONLINE without fresh non-retained liveness evidence.
func HandlePresenceWithOptions(ctx context.Context, db *sql.DB, env contractv2.Envelope, now time.Time, retained bool) (IngestResult, error) {
	now = now.UTC()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return IngestResult{Accepted: false, Code: "RETRY"}, err
	}
	defer tx.Rollback()

	auth, err := commissioning.AuthorizeIngest(ctx, tx, env)
	if err != nil {
		if commissioning.IsAuthorizationDenial(err) {
			return IngestResult{Accepted: false, Code: "UNAUTHORIZED"}, err
		}
		return IngestResult{Accepted: false, Code: "RETRY"}, err
	}
	advance, err := shouldAdvanceConn(ctx, tx, env)
	if err != nil {
		return IngestResult{Accepted: false, Code: "RETRY"}, err
	}
	if !advance {
		return IngestResult{Accepted: false, Code: "STALE_CONNECTION_ORDER", AssetID: auth.AssetID, RuntimeID: auth.RuntimeID}, nil
	}

	switch env.Kind {
	case "BIRTH":
		p, err := contractv2.Payload[contractv2.BirthPayload](env)
		if err != nil {
			return IngestResult{Accepted: false, Code: "BAD_PAYLOAD"}, err
		}
		if p.SourceNamespace != auth.SourceNamespace {
			return IngestResult{Accepted: false, Code: "NAMESPACE_MISMATCH"}, fmt.Errorf("%w: sourceNamespace mismatch", commissioning.ErrUnauthorized)
		}
		connectivity := "ONLINE"
		var lastSeen any = now
		birthAt := now
		if retained {
			// R06: Retained BIRTH cannot prove live connectivity after broker/DB recovery.
			connectivity = "UNKNOWN"
			lastSeen = nil
			birthAt = env.SentAt.UTC()
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO runtime_connection_state(
runtime_id, runtime_instance_id, binding_revision, config_revision, boot_id, boot_seq, last_conn_sequence,
connectivity, edge_health, controller_health, sensor_health, subscription_ready, software_version, source_namespace,
last_birth_at, last_seen_at, disconnected_at, disconnect_reason, updated_at)
VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,false,$12,$13,$14,$15,NULL,'NONE',$16)
ON CONFLICT (runtime_id) DO UPDATE SET
runtime_instance_id=excluded.runtime_instance_id, binding_revision=excluded.binding_revision, config_revision=excluded.config_revision,
boot_id=excluded.boot_id, boot_seq=excluded.boot_seq, last_conn_sequence=excluded.last_conn_sequence,
connectivity=excluded.connectivity, edge_health=excluded.edge_health, controller_health=excluded.controller_health, sensor_health=excluded.sensor_health,
subscription_ready=false, software_version=excluded.software_version, source_namespace=excluded.source_namespace,
last_birth_at=excluded.last_birth_at, last_seen_at=excluded.last_seen_at, disconnected_at=NULL, disconnect_reason='NONE', updated_at=excluded.updated_at`,
			env.DeviceId, env.RuntimeInstanceId, env.BindingRevision, env.ConfigRevision, env.BootId, env.BootSeq, env.Sequence,
			connectivity, p.EdgeHealth, p.ControllerHealth, p.SensorHealth, p.SoftwareVersion, p.SourceNamespace, birthAt, lastSeen, now)
		if err != nil {
			return IngestResult{Accepted: false, Code: "RETRY"}, err
		}
	case "LWT", "DEATH":
		p, err := contractv2.Payload[contractv2.DeathPayload](env)
		if err != nil {
			return IngestResult{Accepted: false, Code: "BAD_PAYLOAD"}, err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO runtime_connection_state(
runtime_id, runtime_instance_id, binding_revision, config_revision, boot_id, boot_seq, last_conn_sequence,
connectivity, edge_health, controller_health, sensor_health, subscription_ready, disconnected_at, disconnect_reason, updated_at)
VALUES($1,$2,$3,$4,$5,$6,$7,'OFFLINE','UNKNOWN','UNKNOWN','UNKNOWN',false,$8,$9,$8)
ON CONFLICT (runtime_id) DO UPDATE SET
runtime_instance_id=excluded.runtime_instance_id, binding_revision=excluded.binding_revision, config_revision=excluded.config_revision,
boot_id=excluded.boot_id, boot_seq=excluded.boot_seq, last_conn_sequence=excluded.last_conn_sequence,
connectivity='OFFLINE', edge_health='UNKNOWN', controller_health='UNKNOWN', sensor_health='UNKNOWN',
subscription_ready=false, disconnected_at=excluded.disconnected_at, disconnect_reason=excluded.disconnect_reason, updated_at=excluded.updated_at`,
			env.DeviceId, env.RuntimeInstanceId, env.BindingRevision, env.ConfigRevision, env.BootId, env.BootSeq, env.Sequence, now, p.Reason)
		if err != nil {
			return IngestResult{Accepted: false, Code: "RETRY"}, err
		}
	default:
		return IngestResult{Accepted: false, Code: "UNSUPPORTED_KIND"}, errors.New("not a presence kind")
	}
	if err := tx.Commit(); err != nil {
		return IngestResult{Accepted: false, Code: "RETRY"}, err
	}
	return IngestResult{Accepted: true, Code: "OK", AssetID: auth.AssetID, RuntimeID: auth.RuntimeID, Stored: 1}, nil
}

// HandleHeartbeat updates ONLY connection liveness/health metrics.
// It NEVER modifies runtime_diagnostic_latest or refreshes business observation timestamps.
func HandleHeartbeat(ctx context.Context, db *sql.DB, env contractv2.Envelope, now time.Time) (IngestResult, error) {
	now = now.UTC()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return IngestResult{Accepted: false, Code: "RETRY"}, err
	}
	defer tx.Rollback()

	auth, err := commissioning.AuthorizeIngest(ctx, tx, env)
	if err != nil {
		if commissioning.IsAuthorizationDenial(err) {
			return IngestResult{Accepted: false, Code: "UNAUTHORIZED"}, err
		}
		return IngestResult{Accepted: false, Code: "RETRY"}, err
	}
	advance, err := shouldAdvanceConn(ctx, tx, env)
	if err != nil {
		return IngestResult{Accepted: false, Code: "RETRY"}, err
	}
	if !advance {
		return IngestResult{Accepted: false, Code: "STALE_CONNECTION_ORDER", AssetID: auth.AssetID, RuntimeID: auth.RuntimeID}, nil
	}
	p, err := contractv2.Payload[contractv2.HeartbeatPayload](env)
	if err != nil {
		return IngestResult{Accepted: false, Code: "BAD_PAYLOAD"}, err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO runtime_connection_state(
runtime_id, runtime_instance_id, binding_revision, config_revision, boot_id, boot_seq, last_conn_sequence,
connectivity, edge_health, controller_health, sensor_health, subscription_ready, last_source_read_at, source_read_errors, outbox_depth,
last_heartbeat_at, last_seen_at, disconnected_at, disconnect_reason, updated_at)
VALUES($1,$2,$3,$4,$5,$6,$7,'ONLINE',$8,$9,$10,$11,$12,$13,$14,$15,$15,NULL,'NONE',$15)
ON CONFLICT (runtime_id) DO UPDATE SET
runtime_instance_id=excluded.runtime_instance_id, binding_revision=excluded.binding_revision, config_revision=excluded.config_revision,
boot_id=excluded.boot_id, boot_seq=excluded.boot_seq, last_conn_sequence=excluded.last_conn_sequence,
connectivity='ONLINE', edge_health=excluded.edge_health, controller_health=excluded.controller_health, sensor_health=excluded.sensor_health,
subscription_ready=excluded.subscription_ready, last_source_read_at=excluded.last_source_read_at, source_read_errors=excluded.source_read_errors,
outbox_depth=excluded.outbox_depth, last_heartbeat_at=excluded.last_heartbeat_at, last_seen_at=excluded.last_seen_at,
disconnected_at=NULL, disconnect_reason='NONE', updated_at=excluded.updated_at`,
		env.DeviceId, env.RuntimeInstanceId, env.BindingRevision, env.ConfigRevision, env.BootId, env.BootSeq, env.Sequence,
		p.EdgeHealth, p.ControllerHealth, p.SensorHealth, p.SubscriptionReady, p.LastSourceReadAt, p.SourceReadErrors, p.OutboxDepth, now)
	if err != nil {
		return IngestResult{}, err
	}
	if err := tx.Commit(); err != nil {
		return IngestResult{}, err
	}
	return IngestResult{Accepted: true, Code: "OK", AssetID: auth.AssetID, RuntimeID: auth.RuntimeID, Stored: 1}, nil
}

// HandleSnapshot persists REAL diagnostic observations into isolated runtime_diagnostic_* tables.
// Observation ordering is decoupled from connection heartbeats: a newer heartbeat sequence NEVER
// causes a valid observation snapshot from the same active connection to be dropped.
func HandleSnapshot(ctx context.Context, db *sql.DB, env contractv2.Envelope, cfg Config, now time.Time) (IngestResult, error) {
	cfg = cfg.withDefaults()
	now = now.UTC()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return IngestResult{}, err
	}
	defer tx.Rollback()

	auth, err := commissioning.AuthorizeIngest(ctx, tx, env)
	if err != nil {
		if commissioning.IsAuthorizationDenial(err) {
			return IngestResult{Accepted: false, Code: "UNAUTHORIZED"}, err
		}
		return IngestResult{Accepted: false, Code: "RETRY"}, err
	}
	var srcNS, srcEpoch string
	var obs []contractv2.Observation
	switch env.Kind {
	case "SNAPSHOT":
		p, err := contractv2.Payload[contractv2.SnapshotPayload](env)
		if err != nil {
			return IngestResult{Accepted: false, Code: "BAD_PAYLOAD"}, err
		}
		srcNS, srcEpoch, obs = p.SourceNamespace, p.SourceEpoch, p.Observations
	case "LIVE":
		p, err := contractv2.Payload[contractv2.LiveTelemetryPayload](env)
		if err != nil {
			return IngestResult{Accepted: false, Code: "BAD_PAYLOAD"}, err
		}
		srcNS, srcEpoch, obs = p.SourceNamespace, p.SourceEpoch, p.Observations
	default:
		return IngestResult{Accepted: false, Code: "UNSUPPORTED_KIND"}, errors.New("not an observation kind")
	}
	if srcNS != auth.SourceNamespace {
		return IngestResult{Accepted: false, Code: "NAMESPACE_MISMATCH"}, fmt.Errorf("%w: sourceNamespace mismatch", commissioning.ErrUnauthorized)
	}

	stored := 0
	for _, o := range obs {
		quality := o.Quality
		future := o.ObservedAt != nil && o.ObservedAt.After(now.Add(cfg.FutureSkewTolerance))
		if future && quality == "GOOD" {
			// Future clock beyond tolerance cannot advance trusted state as GOOD.
			quality = "UNCERTAIN"
		}
		// Always append to bounded diagnostic observation history (even without WATCH).
		if _, err := tx.ExecContext(ctx, `INSERT INTO runtime_diagnostic_observations(
runtime_id, asset_id, runtime_instance_id, binding_revision, config_revision, source_namespace, source_epoch,
signal_code, value_kind, number_value, enum_value, bool_value, unit, quality, observed_at, source_time, time_basis,
received_at, boot_id, boot_seq, sequence)
VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21)`,
			env.DeviceId, auth.AssetID, env.RuntimeInstanceId, env.BindingRevision, env.ConfigRevision, srcNS, srcEpoch,
			o.SignalCode, o.ValueKind, o.NumberValue, o.EnumValue, o.BoolValue, o.Unit, quality, o.ObservedAt, o.SourceTime, o.TimeBasis,
			now, env.BootId, env.BootSeq, env.Sequence); err != nil {
			return IngestResult{}, err
		}
		stored++

		// Per-signal observation ordering lock (decoupled from heartbeat sequence!).
		var curInst, curBootID string
		var curBind, curCfg, curBootSeq, curSeq int64
		var curObsAt sql.NullTime
		err := tx.QueryRowContext(ctx, `SELECT runtime_instance_id, binding_revision, config_revision, boot_id, boot_seq, sequence, observed_at
FROM runtime_diagnostic_latest WHERE runtime_id=$1 AND signal_code=$2 FOR UPDATE`, env.DeviceId, o.SignalCode).
			Scan(&curInst, &curBind, &curCfg, &curBootID, &curBootSeq, &curSeq, &curObsAt)
		exists := err == nil
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return IngestResult{}, err
		}

		advanceLatest := !exists
		if exists {
			switch {
			case env.BindingRevision > curBind || (env.BindingRevision == curBind && env.ConfigRevision > curCfg):
				advanceLatest = true
			case env.BindingRevision < curBind || (env.BindingRevision == curBind && env.ConfigRevision < curCfg):
				advanceLatest = false
			case env.BootSeq > curBootSeq:
				advanceLatest = true
			case env.BootSeq < curBootSeq:
				advanceLatest = false
			case env.BootId == curBootID && env.Sequence > curSeq:
				// If both have verified observedAt and incoming is strictly older than current, do not rewind latest.
				if curObsAt.Valid && o.ObservedAt != nil && o.ObservedAt.Before(curObsAt.Time) {
					advanceLatest = false
				} else {
					advanceLatest = true
				}
			}
		}
		if future && exists {
			// Future clock skew does not overwrite a valid latest reading.
			advanceLatest = false
		}
		if advanceLatest {
			if _, err := tx.ExecContext(ctx, `INSERT INTO runtime_diagnostic_latest(
runtime_id, signal_code, asset_id, runtime_instance_id, binding_revision, config_revision, source_namespace, source_epoch,
value_kind, number_value, enum_value, bool_value, unit, quality, observed_at, source_time, time_basis,
received_at, boot_id, boot_seq, sequence)
VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21)
ON CONFLICT (runtime_id, signal_code) DO UPDATE SET
asset_id=excluded.asset_id, runtime_instance_id=excluded.runtime_instance_id, binding_revision=excluded.binding_revision,
config_revision=excluded.config_revision, source_namespace=excluded.source_namespace, source_epoch=excluded.source_epoch,
value_kind=excluded.value_kind, number_value=excluded.number_value, enum_value=excluded.enum_value, bool_value=excluded.bool_value,
unit=excluded.unit, quality=excluded.quality, observed_at=excluded.observed_at, source_time=excluded.source_time,
time_basis=excluded.time_basis, received_at=excluded.received_at, boot_id=excluded.boot_id, boot_seq=excluded.boot_seq, sequence=excluded.sequence`,
				env.DeviceId, o.SignalCode, auth.AssetID, env.RuntimeInstanceId, env.BindingRevision, env.ConfigRevision, srcNS, srcEpoch,
				o.ValueKind, o.NumberValue, o.EnumValue, o.BoolValue, o.Unit, quality, o.ObservedAt, o.SourceTime, o.TimeBasis,
				now, env.BootId, env.BootSeq, env.Sequence); err != nil {
				return IngestResult{}, err
			}
		}
	}

	// R09: Enforce bounded retention on diagnostic observation history per runtime.
	if stored > 0 {
		if _, err := tx.ExecContext(ctx, `DELETE FROM runtime_diagnostic_observations
WHERE runtime_id=$1 AND id IN (
  SELECT id FROM runtime_diagnostic_observations WHERE runtime_id=$1 ORDER BY received_at DESC, id DESC OFFSET $2
)`, env.DeviceId, maxDiagnosticHistoryPerRuntime); err != nil {
			return IngestResult{Accepted: false, Code: "RETRY"}, err
		}
	}

	if err := tx.Commit(); err != nil {
		return IngestResult{Accepted: false, Code: "RETRY"}, err
	}
	return IngestResult{Accepted: true, Code: "OK", AssetID: auth.AssetID, RuntimeID: auth.RuntimeID, Stored: stored}, nil
}

func shouldAdvanceConn(ctx context.Context, tx *sql.Tx, env contractv2.Envelope) (bool, error) {
	var curInst, curBootID string
	var curBind, curCfg, curBootSeq, curSeq int64
	err := tx.QueryRowContext(ctx, `SELECT runtime_instance_id, binding_revision, config_revision, boot_id, boot_seq, last_conn_sequence
FROM runtime_connection_state WHERE runtime_id=$1 FOR UPDATE`, env.DeviceId).
		Scan(&curInst, &curBind, &curCfg, &curBootID, &curBootSeq, &curSeq)
	if errors.Is(err, sql.ErrNoRows) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if env.BindingRevision != curBind {
		return env.BindingRevision > curBind, nil
	}
	if env.ConfigRevision != curCfg {
		return env.ConfigRevision > curCfg, nil
	}
	if env.RuntimeInstanceId != curInst {
		return false, nil
	}
	if env.BootSeq != curBootSeq {
		return env.BootSeq > curBootSeq, nil
	}
	return env.BootId == curBootID && env.Sequence > curSeq, nil
}

// DiagnosticSignalView is the sanitized read-only view of one diagnostic signal.
type DiagnosticSignalView struct {
	SignalCode  string     `json:"signalCode"`
	ValueKind   string     `json:"valueKind"`
	NumberValue *float64   `json:"numberValue"`
	EnumValue   *string    `json:"enumValue"`
	BoolValue   *bool      `json:"boolValue"`
	Unit        *string    `json:"unit"`
	Quality     string     `json:"quality"`
	Freshness   string     `json:"freshness"` // FRESH | STALE | MISSING | UNKNOWN
	ObservedAt  *time.Time `json:"observedAt"`
	SourceTime  *time.Time `json:"sourceTime"`
	TimeBasis   string     `json:"timeBasis"`
	ReceivedAt  time.Time  `json:"receivedAt"`
}

type ConnectionView struct {
	Connectivity      string     `json:"connectivity"` // ONLINE | OFFLINE | UNKNOWN
	EdgeHealth        string     `json:"edgeHealth"`
	ControllerHealth  string     `json:"controllerHealth"`
	SensorHealth      string     `json:"sensorHealth"`
	SubscriptionReady bool       `json:"subscriptionReady"`
	LastSourceReadAt  *time.Time `json:"lastSourceReadAt"`
	SourceReadErrors  int64      `json:"sourceReadErrors"`
	OutboxDepth       int64      `json:"outboxDepth"`
	SoftwareVersion   string     `json:"softwareVersion"`
	LastBirthAt       *time.Time `json:"lastBirthAt"`
	LastHeartbeatAt   *time.Time `json:"lastHeartbeatAt"`
	LastSeenAt        *time.Time `json:"lastSeenAt"`
	DisconnectedAt    *time.Time `json:"disconnectedAt"`
	DisconnectReason  string     `json:"disconnectReason"`
}

type AssetDiagnosticsView struct {
	AssetID       string                           `json:"assetId"`
	Domain        string                           `json:"domain"` // REAL_DIAGNOSTIC_ISOLATED
	Commissioning *commissioning.CommissioningView `json:"commissioning"`
	Connection    *ConnectionView                  `json:"connection"`
	Observations  []DiagnosticSignalView           `json:"observations"`
	EvaluatedAt   time.Time                        `json:"evaluatedAt"`
}

// GetAssetDiagnostics returns the isolated REAL diagnostic status and latest signals for an asset.
// Never exposes internal URLs, secrets, or credentials.
func GetAssetDiagnostics(ctx context.Context, db *sql.DB, assetID string, cfg Config, now time.Time) (AssetDiagnosticsView, error) {
	cfg = cfg.withDefaults()
	now = now.UTC()
	out := AssetDiagnosticsView{
		AssetID:      assetID,
		Domain:       "REAL_DIAGNOSTIC_ISOLATED",
		Observations: []DiagnosticSignalView{},
		EvaluatedAt:  now,
	}
	list, err := commissioning.GetByAsset(ctx, db, assetID)
	if err != nil {
		return out, err
	}
	if len(list) == 0 {
		return out, nil
	}
	comm := list[0]
	out.Commissioning = &comm

	var conn ConnectionView
	err = db.QueryRowContext(ctx, `SELECT connectivity, edge_health, controller_health, sensor_health, subscription_ready,
last_source_read_at, source_read_errors, outbox_depth, software_version, last_birth_at, last_heartbeat_at, last_seen_at, disconnected_at, disconnect_reason
FROM runtime_connection_state WHERE runtime_id=$1`, comm.RuntimeID).Scan(
		&conn.Connectivity, &conn.EdgeHealth, &conn.ControllerHealth, &conn.SensorHealth, &conn.SubscriptionReady,
		&conn.LastSourceReadAt, &conn.SourceReadErrors, &conn.OutboxDepth, &conn.SoftwareVersion,
		&conn.LastBirthAt, &conn.LastHeartbeatAt, &conn.LastSeenAt, &conn.DisconnectedAt, &conn.DisconnectReason,
	)
	if err == nil {
		// Without fresh connection liveness evidence (e.g. stale DB restore or aged retained message),
		// connectivity is reported as UNKNOWN rather than falsely ONLINE.
		if conn.Connectivity == "ONLINE" && (conn.LastSeenAt == nil || now.Sub(*conn.LastSeenAt) > cfg.ConnFreshnessWindow) {
			conn.Connectivity = "UNKNOWN"
		}
		out.Connection = &conn
	} else if !errors.Is(err, sql.ErrNoRows) {
		return out, err
	}

	rows, err := db.QueryContext(ctx, `SELECT signal_code, value_kind, number_value, enum_value, bool_value, unit, quality, observed_at, source_time, time_basis, received_at
FROM runtime_diagnostic_latest WHERE runtime_id=$1 ORDER BY signal_code`, comm.RuntimeID)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var s DiagnosticSignalView
		if err := rows.Scan(&s.SignalCode, &s.ValueKind, &s.NumberValue, &s.EnumValue, &s.BoolValue, &s.Unit, &s.Quality, &s.ObservedAt, &s.SourceTime, &s.TimeBasis, &s.ReceivedAt); err != nil {
			return out, err
		}
		s.Freshness = computeFreshness(s.Quality, s.ObservedAt, now, cfg.ObsFreshnessWindow, cfg.FutureSkewTolerance)
		out.Observations = append(out.Observations, s)
	}
	return out, rows.Err()
}

func computeFreshness(quality string, observedAt *time.Time, now time.Time, window, futureSkew time.Duration) string {
	if quality == "MISSING" {
		return "MISSING"
	}
	if observedAt == nil {
		return "UNKNOWN"
	}
	// R09: Future-skewed observations (beyond tolerance) MUST NOT be labeled FRESH.
	if observedAt.After(now.Add(futureSkew)) {
		return "UNKNOWN"
	}
	if now.Sub(*observedAt) > window {
		return "STALE"
	}
	return "FRESH"
}

type HistoryFilter struct {
	SignalCode string
	From       *time.Time // inclusive
	To         *time.Time // exclusive (half-open [from, to))
	Cursor     string
	Limit      int
}

type DiagnosticHistoryRow struct {
	ID          int64      `json:"id"`
	RuntimeID   string     `json:"runtimeId"`
	SignalCode  string     `json:"signalCode"`
	ValueKind   string     `json:"valueKind"`
	NumberValue *float64   `json:"numberValue"`
	EnumValue   *string    `json:"enumValue"`
	BoolValue   *bool      `json:"boolValue"`
	Unit        *string    `json:"unit"`
	Quality     string     `json:"quality"`
	ObservedAt  *time.Time `json:"observedAt"`
	SourceTime  *time.Time `json:"sourceTime"`
	TimeBasis   string     `json:"timeBasis"`
	ReceivedAt  time.Time  `json:"receivedAt"`
}

type DiagnosticHistoryPage struct {
	Items      []DiagnosticHistoryRow `json:"items"`
	NextCursor *string                `json:"nextCursor"`
}

func encodeCursor(t time.Time, id int64) string {
	raw := strconv.FormatInt(t.UTC().UnixNano(), 10) + ":" + strconv.FormatInt(id, 10)
	return base64.RawURLEncoding.EncodeToString([]byte(raw))
}

func decodeCursor(c string) (time.Time, int64, error) {
	b, err := base64.RawURLEncoding.DecodeString(c)
	if err != nil {
		return time.Time{}, 0, errors.New("invalid cursor")
	}
	parts := strings.Split(string(b), ":")
	if len(parts) != 2 {
		return time.Time{}, 0, errors.New("invalid cursor format")
	}
	ns, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		return time.Time{}, 0, errors.New("invalid cursor timestamp")
	}
	id, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil {
		return time.Time{}, 0, errors.New("invalid cursor id")
	}
	return time.Unix(0, ns).UTC(), id, nil
}

// ListDiagnosticHistory returns bounded cursor-paginated REAL diagnostic history using [from, to) half-open bounds.
func ListDiagnosticHistory(ctx context.Context, db *sql.DB, assetID string, f HistoryFilter) (DiagnosticHistoryPage, error) {
	limit := f.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	args := []any{assetID}
	where := []string{"asset_id=$1"}
	if f.SignalCode != "" {
		args = append(args, f.SignalCode)
		where = append(where, fmt.Sprintf("signal_code=$%d", len(args)))
	}
	if f.From != nil {
		args = append(args, f.From.UTC())
		where = append(where, fmt.Sprintf("received_at >= $%d", len(args)))
	}
	if f.To != nil {
		args = append(args, f.To.UTC())
		where = append(where, fmt.Sprintf("received_at < $%d", len(args)))
	}
	if f.Cursor != "" {
		ct, cid, err := decodeCursor(f.Cursor)
		if err != nil {
			return DiagnosticHistoryPage{}, err
		}
		args = append(args, ct, cid)
		where = append(where, fmt.Sprintf("(received_at, id) < ($%d, $%d)", len(args)-1, len(args)))
	}
	args = append(args, limit+1)
	query := `SELECT id, runtime_id, signal_code, value_kind, number_value, enum_value, bool_value, unit, quality, observed_at, source_time, time_basis, received_at
FROM runtime_diagnostic_observations WHERE ` + strings.Join(where, " AND ") + fmt.Sprintf(` ORDER BY received_at DESC, id DESC LIMIT $%d`, len(args))

	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return DiagnosticHistoryPage{}, err
	}
	defer rows.Close()
	out := DiagnosticHistoryPage{Items: []DiagnosticHistoryRow{}}
	for rows.Next() {
		var r DiagnosticHistoryRow
		if err := rows.Scan(&r.ID, &r.RuntimeID, &r.SignalCode, &r.ValueKind, &r.NumberValue, &r.EnumValue, &r.BoolValue, &r.Unit, &r.Quality, &r.ObservedAt, &r.SourceTime, &r.TimeBasis, &r.ReceivedAt); err != nil {
			return DiagnosticHistoryPage{}, err
		}
		out.Items = append(out.Items, r)
	}
	if err := rows.Err(); err != nil {
		return DiagnosticHistoryPage{}, err
	}
	if len(out.Items) > limit {
		out.Items = out.Items[:limit]
		last := out.Items[len(out.Items)-1]
		c := encodeCursor(last.ReceivedAt, last.ID)
		out.NextCursor = &c
	}
	return out, nil
}
