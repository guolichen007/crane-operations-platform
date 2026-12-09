package alarm

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	contractv2 "github.com/guolichen007/crane-operations-platform/contracts/go/v2"
	"github.com/guolichen007/crane-operations-platform/internal/auditlog"
	"github.com/guolichen007/crane-operations-platform/internal/commissioning"
	"github.com/guolichen007/crane-operations-platform/internal/platform"
)

var (
	ErrInstanceNotFound = errors.New("alarm instance not found")
	ErrInstanceConflict = errors.New("alarm instance version conflict")
	ErrInvalidInput     = errors.New("invalid alarm input")
)

type V2AlarmResult struct {
	AssetID   string
	Stored    int
	Duplicate bool
	Ack       contractv2.DataAckPayload
}

// IngestV2AlarmEvent persists one V2 ALARM or EVENT message transactionally:
//   - verifies DB commissioning + C4 capability;
//   - records terminal v2_ingest_receipts + source_fact_receipts (cross-repackaging dedup);
//   - appends canonical fact to alarm_events_v2;
//   - updates alarm_instances projection strictly by (asset, mode, namespace, conditionKey, instanceId):
//   - duplicate OCCURRED never opens a second instance;
//   - late CLEARED with older sourceSeq/occurredAt never overwrites a newer ACTIVE instance;
//   - unknown timeBasis keeps occurredAt/clearedAt NULL;
//   - connection offline never clears active alarms.
func IngestV2AlarmEvent(ctx context.Context, db *sql.DB, env contractv2.Envelope, rawPayload []byte, now time.Time) (V2AlarmResult, error) {
	now = now.UTC()
	digest := contractv2.PayloadDigest(rawPayload)
	res := V2AlarmResult{
		Ack: contractv2.DataAckPayload{
			SourceMessageId:     env.MessageId,
			SourcePayloadDigest: digest,
			Result:              "RETRY",
			Code:                "INTERNAL_ERROR",
		},
	}

	ev, err := contractv2.Payload[contractv2.AlarmEventPayload](env)
	if err != nil {
		res.Ack.Result = "REJECTED"
		res.Ack.Code = "BAD_PAYLOAD"
		return res, err
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		res.Ack.Result = "RETRY"
		res.Ack.Code = "DB_TX_BEGIN"
		return res, err
	}
	defer tx.Rollback()

	auth, err := commissioning.AuthorizeIngest(ctx, tx, env)
	if err != nil {
		if !commissioning.IsAuthorizationDenial(err) {
			res.Ack.Result = "RETRY"
			res.Ack.Code = "DB_AUTH_ERROR"
			return res, err
		}
		if commissioning.IsTransientPause(err) {
			res.Ack.Result = "RETRY"
			res.Ack.Code = "RUNTIME_PAUSED"
			return res, err
		}
		res.Ack.Result = "REJECTED"
		res.Ack.Code = "UNAUTHORIZED"
		return res, err
	}
	res.AssetID = auth.AssetID
	if ev.SourceNamespace != auth.SourceNamespace {
		res.Ack.Result = "REJECTED"
		res.Ack.Code = "NAMESPACE_MISMATCH"
		return res, fmt.Errorf("%w: sourceNamespace mismatch", commissioning.ErrUnauthorized)
	}

	// Check existing terminal receipt first.
	if ack, found, err := lookupReceipt(ctx, tx, env.DeviceId, env.MessageId, digest); err != nil {
		res.Ack.Result = "RETRY"
		res.Ack.Code = "RECEIPT_LOOKUP_ERROR"
		return res, err
	} else if found {
		res.Ack = ack
		res.Duplicate = ack.Duplicate
		return res, nil
	}

	reject := func(code, detail string) (V2AlarmResult, error) {
		_ = tx.Rollback()
		rtx, rerr := db.BeginTx(ctx, nil)
		if rerr != nil {
			res.Ack.Result = "RETRY"
			res.Ack.Code = "DB_RETRY"
			return res, rerr
		}
		defer rtx.Rollback()
		ack, err := writeReceipt(ctx, rtx, env, digest, "REJECTED", code, detail, now)
		if err != nil {
			res.Ack.Result = "RETRY"
			res.Ack.Code = "RECEIPT_WRITE_ERROR"
			return res, err
		}
		if err := rtx.Commit(); err != nil {
			res.Ack.Result = "RETRY"
			res.Ack.Code = "RECEIPT_COMMIT_ERROR"
			return res, err
		}
		res.Ack = ack
		return res, nil
	}

	// R04: Require C4 alarm capability ACTIVE and event time >= effective_from (unless timeBasis UNKNOWN with no effective_from violation).
	okDef, reasonDef := auth.HasActiveCapabilityAt(commissioning.CapC4Alarm("default"), ev.OccurredAt)
	okCond, reasonCond := auth.HasActiveCapabilityAt(commissioning.CapC4Alarm(ev.ConditionKey), ev.OccurredAt)
	if !okDef && !okCond {
		if reasonDef == "CAPABILITY_PAUSED" || reasonCond == "CAPABILITY_PAUSED" {
			res.Ack.Result = "RETRY"
			res.Ack.Code = "CAPABILITY_PAUSED"
			return res, fmt.Errorf("%w: C4 alarm capability PAUSED", commissioning.ErrTemporarilyPaused)
		}
		code := reasonDef
		if code == "CAPABILITY_NOT_CONFIGURED" && reasonCond != "CAPABILITY_NOT_CONFIGURED" {
			code = reasonCond
		}
		if code == "" || code == "CAPABILITY_NOT_CONFIGURED" {
			code = "CAPABILITY_NOT_ACTIVE"
		}
		return reject(code, "C4 alarm capability check failed: "+code)
	}

	semDig := alarmSemanticDigest(ev)
	streamKey := "alarm:" + ev.SourceNamespace
	tag, err := tx.ExecContext(ctx, `INSERT INTO source_fact_receipts(source_namespace, source_epoch, stream_key, fact_id, semantic_digest, entity_type, entity_ref, runtime_id, first_message_id, committed_at)
VALUES($1,$2,$3,$4,$5,'ALARM_EVENT',$6,$7,$8,$9) ON CONFLICT (source_namespace, source_epoch, stream_key, fact_id) DO NOTHING`,
		ev.SourceNamespace, ev.SourceEpoch, streamKey, ev.FactId, semDig, ev.ConditionKey+":"+ev.InstanceId, env.DeviceId, env.MessageId, now)
	if err != nil {
		res.Ack.Result = "RETRY"
		res.Ack.Code = "FACT_RECEIPT_ERROR"
		return res, err
	}
	if n, _ := tag.RowsAffected(); n == 0 {
		var existingSem string
		if err := tx.QueryRowContext(ctx, `SELECT semantic_digest FROM source_fact_receipts WHERE source_namespace=$1 AND source_epoch=$2 AND stream_key=$3 AND fact_id=$4`,
			ev.SourceNamespace, ev.SourceEpoch, streamKey, ev.FactId).Scan(&existingSem); err != nil {
			res.Ack.Result = "RETRY"
			res.Ack.Code = "FACT_REREAD_ERROR"
			return res, err
		}
		if existingSem != semDig {
			return reject("FACT_CONFLICT", "alarm factId conflict: "+ev.FactId)
		}
		// Identical repackaged fact -> idempotent STORED without duplicating instance/event.
		ack, err := writeReceipt(ctx, tx, env, digest, "STORED", "OK", "", now)
		if err != nil {
			res.Ack.Result = "RETRY"
			return res, err
		}
		if err := tx.Commit(); err != nil {
			res.Ack.Result = "RETRY"
			return res, err
		}
		res.Ack = ack
		res.Duplicate = true
		return res, nil
	}

	// 1. Append canonical raw event fact.
	if _, err := tx.ExecContext(ctx, `INSERT INTO alarm_events_v2(
project_id, asset_id, runtime_id, source_mode, source_namespace, source_epoch, fact_id, source_seq,
condition_key, instance_id, event_type, severity, code, text, occurred_at, time_basis, received_at, message_id)
VALUES($1,$2,$3,'REAL',$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17) ON CONFLICT DO NOTHING`,
		auth.ProjectID, auth.AssetID, env.DeviceId, ev.SourceNamespace, ev.SourceEpoch, ev.FactId, ev.SourceSeq,
		ev.ConditionKey, ev.InstanceId, ev.EventType, ev.Severity, ev.Code, ev.Text, ev.OccurredAt, ev.TimeBasis, now, env.MessageId); err != nil {
		res.Ack.Result = "RETRY"
		res.Ack.Code = "EVENT_INSERT_ERROR"
		return res, err
	}

	// 2. Project OCCURRED / CLEARED onto alarm_instances (INFORMATION stays event-only).
	if ev.EventType == "OCCURRED" || ev.EventType == "CLEARED" {
		if err := projectAlarmInstance(ctx, tx, auth.ProjectID, auth.AssetID, env.DeviceId, ev, now); err != nil {
			res.Ack.Result = "RETRY"
			res.Ack.Code = "INSTANCE_PROJECT_ERROR"
			return res, err
		}
	}

	ack, err := writeReceipt(ctx, tx, env, digest, "STORED", "OK", "", now)
	if err != nil {
		res.Ack.Result = "RETRY"
		return res, err
	}
	if err := tx.Commit(); err != nil {
		res.Ack.Result = "RETRY"
		return res, err
	}
	res.Stored = 1
	res.Ack = ack
	return res, nil
}

func projectAlarmInstance(ctx context.Context, tx *sql.Tx, projectID, assetID, runtimeID string, ev contractv2.AlarmEventPayload, now time.Time) error {
	var id, curState string
	var curSeq sql.NullString
	var curOccurred sql.NullTime
	err := tx.QueryRowContext(ctx, `SELECT id, state, last_source_seq, occurred_at FROM alarm_instances
WHERE asset_id=$1 AND source_mode='REAL' AND source_namespace=$2 AND condition_key=$3 AND instance_id=$4 FOR UPDATE`,
		assetID, ev.SourceNamespace, ev.ConditionKey, ev.InstanceId).Scan(&id, &curState, &curSeq, &curOccurred)
	exists := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}

	if !exists {
		newID := platform.ID()
		state := "ACTIVE"
		var occAt, clrAt *time.Time
		clrKnown := false
		if ev.EventType == "OCCURRED" {
			occAt = ev.OccurredAt
		} else {
			state = "CLEARED"
			if ev.OccurredAt != nil && ev.TimeBasis != "UNKNOWN" {
				clrAt = ev.OccurredAt
				clrKnown = true
			}
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO alarm_instances(
id, project_id, asset_id, runtime_id, source_mode, source_namespace, source_epoch, scope, condition_key, instance_id,
severity, code, text, state, occurred_at, cleared_at, cleared_time_known, last_source_seq, row_version, created_at, updated_at)
VALUES($1,$2,$3,$4,'REAL',$5,$6,'default',$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,1,$17,$17)`,
			newID, projectID, assetID, runtimeID, ev.SourceNamespace, ev.SourceEpoch, ev.ConditionKey, ev.InstanceId,
			ev.Severity, ev.Code, ev.Text, state, occAt, clrAt, clrKnown, ev.SourceSeq, now)
		return err
	}

	// Late/stale event protection: an older sourceSeq (or older occurredAt when seq absent)
	// MUST NEVER overwrite a newer ACTIVE or CLEARED state!
	isStale := false
	if ev.SourceSeq != nil && curSeq.Valid && curSeq.String != "" {
		if contractv2.CompareDecimalUint(*ev.SourceSeq, curSeq.String) < 0 {
			isStale = true
		}
	} else if ev.OccurredAt != nil && curOccurred.Valid && ev.OccurredAt.Before(curOccurred.Time) {
		isStale = true
	}
	if isStale {
		return nil
	}

	if ev.EventType == "OCCURRED" {
		if curState == "ACTIVE" {
			// Duplicate OCCURRED for already-active instance -> update seq/text without duplicating instance!
			_, err := tx.ExecContext(ctx, `UPDATE alarm_instances SET last_source_seq=COALESCE($2, last_source_seq), severity=$3, text=$4, updated_at=$5 WHERE id=$1`,
				id, ev.SourceSeq, ev.Severity, ev.Text, now)
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE alarm_instances SET state='ACTIVE', occurred_at=COALESCE($2, occurred_at), cleared_at=NULL, cleared_time_known=false,
last_source_seq=COALESCE($3, last_source_seq), severity=$4, code=$5, text=$6, row_version=row_version+1, updated_at=$7 WHERE id=$1`,
			id, ev.OccurredAt, ev.SourceSeq, ev.Severity, ev.Code, ev.Text, now)
		return err
	}

	// CLEARED event for matching instance
	var clrAt *time.Time
	clrKnown := false
	if ev.OccurredAt != nil && ev.TimeBasis != "UNKNOWN" {
		clrAt = ev.OccurredAt
		clrKnown = true
	}
	_, err = tx.ExecContext(ctx, `UPDATE alarm_instances SET state='CLEARED', cleared_at=$2, cleared_time_known=$3,
last_source_seq=COALESCE($4, last_source_seq), row_version=row_version+1, updated_at=$5 WHERE id=$1`,
		id, clrAt, clrKnown, ev.SourceSeq, now)
	return err
}

// ReconcileV2AlarmState reconciles active alarm instances against a COMPLETE same-epoch ALARM_STATE snapshot.
// Partial snapshots (complete=false) NEVER clear existing active alarms.
// Reconciled clearances explicitly set cleared_time_known=false and cleared_at=NULL (never fabricated).
func ReconcileV2AlarmState(ctx context.Context, db *sql.DB, env contractv2.Envelope, rawPayload []byte, now time.Time) (V2AlarmResult, error) {
	now = now.UTC()
	digest := contractv2.PayloadDigest(rawPayload)
	res := V2AlarmResult{
		Ack: contractv2.DataAckPayload{
			SourceMessageId:     env.MessageId,
			SourcePayloadDigest: digest,
			Result:              "RETRY",
			Code:                "INTERNAL_ERROR",
		},
	}
	snap, err := contractv2.Payload[contractv2.AlarmStatePayload](env)
	if err != nil {
		res.Ack.Result = "REJECTED"
		res.Ack.Code = "BAD_PAYLOAD"
		return res, err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		res.Ack.Result = "RETRY"
		res.Ack.Code = "DB_TX_BEGIN"
		return res, err
	}
	defer tx.Rollback()

	auth, err := commissioning.AuthorizeIngest(ctx, tx, env)
	if err != nil {
		if !commissioning.IsAuthorizationDenial(err) {
			res.Ack.Result = "RETRY"
			res.Ack.Code = "DB_AUTH_ERROR"
			return res, err
		}
		if commissioning.IsTransientPause(err) {
			res.Ack.Result = "RETRY"
			res.Ack.Code = "RUNTIME_PAUSED"
			return res, err
		}
		res.Ack.Result = "REJECTED"
		res.Ack.Code = "UNAUTHORIZED"
		return res, err
	}
	res.AssetID = auth.AssetID
	if snap.SourceNamespace != auth.SourceNamespace {
		res.Ack.Result = "REJECTED"
		res.Ack.Code = "NAMESPACE_MISMATCH"
		return res, fmt.Errorf("%w: sourceNamespace mismatch", commissioning.ErrUnauthorized)
	}
	if ack, found, err := lookupReceipt(ctx, tx, env.DeviceId, env.MessageId, digest); err != nil {
		res.Ack.Result = "RETRY"
		res.Ack.Code = "RECEIPT_LOOKUP_ERROR"
		return res, err
	} else if found {
		res.Ack = ack
		res.Duplicate = ack.Duplicate
		return res, nil
	}

	asOf := snap.AsOf
	okDef, reasonDef := auth.HasActiveCapabilityAt(commissioning.CapC4Alarm("default"), &asOf)
	okScope, reasonScope := auth.HasActiveCapabilityAt(commissioning.CapC4Alarm(snap.Scope), &asOf)
	if !okDef && !okScope {
		if reasonDef == "CAPABILITY_PAUSED" || reasonScope == "CAPABILITY_PAUSED" {
			res.Ack.Result = "RETRY"
			res.Ack.Code = "CAPABILITY_PAUSED"
			return res, fmt.Errorf("%w: C4 alarm capability PAUSED", commissioning.ErrTemporarilyPaused)
		}
		_ = tx.Rollback()
		rtx, rerr := db.BeginTx(ctx, nil)
		if rerr != nil {
			res.Ack.Result = "RETRY"
			res.Ack.Code = "DB_RETRY"
			return res, rerr
		}
		defer rtx.Rollback()
		ack, werr := writeReceipt(ctx, rtx, env, digest, "REJECTED", "CAPABILITY_NOT_ACTIVE", "C4 alarm capability not ACTIVE", now)
		if werr != nil {
			res.Ack.Result = "RETRY"
			res.Ack.Code = "RECEIPT_WRITE_ERROR"
			return res, werr
		}
		if cerr := rtx.Commit(); cerr != nil {
			res.Ack.Result = "RETRY"
			res.Ack.Code = "RECEIPT_COMMIT_ERROR"
			return res, cerr
		}
		res.Ack = ack
		return res, nil
	}

	activeSet := map[string]bool{}
	for _, c := range snap.ActiveConditions {
		activeSet[c.ConditionKey+"|"+c.InstanceId] = true
		// Ensure every condition reported in snapshot is present as ACTIVE.
		if _, err := tx.ExecContext(ctx, `INSERT INTO alarm_instances(
id, project_id, asset_id, runtime_id, source_mode, source_namespace, source_epoch, scope, condition_key, instance_id,
severity, code, text, state, occurred_at, row_version, created_at, updated_at)
VALUES($1,$2,$3,$4,'REAL',$5,$6,$7,$8,$9,$10,$11,$12,'ACTIVE',$13,1,$14,$14)
ON CONFLICT (asset_id, source_mode, source_namespace, condition_key, instance_id) DO UPDATE SET
severity=excluded.severity, code=excluded.code, text=excluded.text, scope=excluded.scope, updated_at=excluded.updated_at`,
			platform.ID(), auth.ProjectID, auth.AssetID, env.DeviceId, snap.SourceNamespace, snap.SourceEpoch, snap.Scope,
			c.ConditionKey, c.InstanceId, c.Severity, c.Code, c.Text, c.OccurredAt, now); err != nil {
			res.Ack.Result = "RETRY"
			return res, err
		}
	}

	// Only a COMPLETE snapshot reconciles/clears missing active conditions in the SAME scope & epoch!
	if snap.Complete {
		rows, err := tx.QueryContext(ctx, `SELECT id, condition_key, instance_id, last_source_seq FROM alarm_instances
WHERE asset_id=$1 AND source_mode='REAL' AND source_namespace=$2 AND source_epoch=$3 AND scope=$4 AND state='ACTIVE' FOR UPDATE`,
			auth.AssetID, snap.SourceNamespace, snap.SourceEpoch, snap.Scope)
		if err != nil {
			res.Ack.Result = "RETRY"
			return res, err
		}
		type cand struct {
			id, key, inst string
			seq           sql.NullString
		}
		toClear := []cand{}
		for rows.Next() {
			var c cand
			if err := rows.Scan(&c.id, &c.key, &c.inst, &c.seq); err != nil {
				rows.Close()
				res.Ack.Result = "RETRY"
				return res, err
			}
			if activeSet[c.key+"|"+c.inst] {
				continue
			}
			// If snapshot carries throughCursor and instance has newer sourceSeq > throughCursor, DO NOT clear!
			if snap.ThroughCursor != nil && *snap.ThroughCursor != "" && c.seq.Valid && c.seq.String != "" {
				if contractv2.CompareDecimalUint(c.seq.String, *snap.ThroughCursor) > 0 {
					continue
				}
			}
			toClear = append(toClear, c)
		}
		rows.Close()
		for _, c := range toClear {
			// Unknown exact clear time stays NULL (cleared_time_known=false).
			if _, err := tx.ExecContext(ctx, `UPDATE alarm_instances SET state='CLEARED', cleared_at=NULL, cleared_time_known=false, row_version=row_version+1, updated_at=$2 WHERE id=$1`,
				c.id, now); err != nil {
				res.Ack.Result = "RETRY"
				return res, err
			}
		}
	}

	ack, err := writeReceipt(ctx, tx, env, digest, "STORED", "OK", "", now)
	if err != nil {
		res.Ack.Result = "RETRY"
		return res, err
	}
	if err := tx.Commit(); err != nil {
		res.Ack.Result = "RETRY"
		return res, err
	}
	res.Stored = 1
	res.Ack = ack
	return res, nil
}

type InstanceView struct {
	ID               string     `json:"id"`
	ProjectID        string     `json:"projectId"`
	AssetID          string     `json:"assetId"`
	RuntimeID        string     `json:"runtimeId"`
	SourceMode       string     `json:"sourceMode"`
	SourceNamespace  string     `json:"sourceNamespace"`
	ConditionKey     string     `json:"conditionKey"`
	InstanceID       string     `json:"instanceId"`
	Severity         string     `json:"severity"`
	Code             string     `json:"code"`
	Text             string     `json:"text"`
	State            string     `json:"state"`
	OccurredAt       *time.Time `json:"occurredAt"`
	ClearedAt        *time.Time `json:"clearedAt"`
	ClearedTimeKnown bool       `json:"clearedTimeKnown"`
	AckState         string     `json:"ackState"`
	AckedBy          *string    `json:"ackedBy"`
	AckedAt          *time.Time `json:"ackedAt"`
	AckNote          string     `json:"ackNote"`
	RowVersion       int64      `json:"rowVersion"`
	UpdatedAt        time.Time  `json:"updatedAt"`
}

type InstanceFilter struct {
	ProjectIDs []string // nil = dev mode (unscoped)
	AssetID    string
	State      string // ACTIVE | CLEARED | ""
	Severity   string // INFO | WARNING | CRITICAL | ""
	SourceMode string // REAL | SIMULATION | TEST | ""
	From       *time.Time
	To         *time.Time
	Cursor     string
	Limit      int
}

type InstancePage struct {
	Items      []InstanceView `json:"items"`
	NextCursor *string        `json:"nextCursor"`
}

// ListInstances performs server-side scoped filtering and stable cursor pagination (supports >100 alarms cleanly).
func ListInstances(ctx context.Context, db *sql.DB, f InstanceFilter) (InstancePage, error) {
	limit := f.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	args := []any{}
	where := []string{"1=1"}
	if f.ProjectIDs != nil {
		if len(f.ProjectIDs) == 0 {
			return InstancePage{Items: []InstanceView{}}, nil
		}
		args = append(args, f.ProjectIDs)
		where = append(where, fmt.Sprintf("project_id = ANY($%d)", len(args)))
	}
	if f.AssetID != "" {
		args = append(args, f.AssetID)
		where = append(where, fmt.Sprintf("asset_id = $%d", len(args)))
	}
	if f.State != "" {
		args = append(args, f.State)
		where = append(where, fmt.Sprintf("state = $%d", len(args)))
	}
	if f.Severity != "" {
		args = append(args, f.Severity)
		where = append(where, fmt.Sprintf("severity = $%d", len(args)))
	}
	if f.SourceMode != "" {
		args = append(args, f.SourceMode)
		where = append(where, fmt.Sprintf("source_mode = $%d", len(args)))
	}
	if f.From != nil {
		args = append(args, f.From.UTC())
		where = append(where, fmt.Sprintf("updated_at >= $%d", len(args)))
	}
	if f.To != nil {
		args = append(args, f.To.UTC())
		where = append(where, fmt.Sprintf("updated_at < $%d", len(args)))
	}
	if f.Cursor != "" {
		ct, cid, err := decodeInstanceCursor(f.Cursor)
		if err != nil {
			return InstancePage{}, err
		}
		args = append(args, ct, cid)
		where = append(where, fmt.Sprintf("(updated_at, id) < ($%d, $%d)", len(args)-1, len(args)))
	}
	args = append(args, limit+1)
	q := `SELECT id, project_id, asset_id, runtime_id, source_mode, source_namespace, condition_key, instance_id,
severity, code, text, state, occurred_at, cleared_at, cleared_time_known, ack_state, acked_by, acked_at, ack_note, row_version, updated_at
FROM alarm_instances WHERE ` + strings.Join(where, " AND ") + fmt.Sprintf(` ORDER BY updated_at DESC, id DESC LIMIT $%d`, len(args))

	rows, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		return InstancePage{}, err
	}
	defer rows.Close()
	out := InstancePage{Items: []InstanceView{}}
	for rows.Next() {
		var v InstanceView
		if err := rows.Scan(&v.ID, &v.ProjectID, &v.AssetID, &v.RuntimeID, &v.SourceMode, &v.SourceNamespace, &v.ConditionKey, &v.InstanceID,
			&v.Severity, &v.Code, &v.Text, &v.State, &v.OccurredAt, &v.ClearedAt, &v.ClearedTimeKnown, &v.AckState, &v.AckedBy, &v.AckedAt, &v.AckNote, &v.RowVersion, &v.UpdatedAt); err != nil {
			return InstancePage{}, err
		}
		out.Items = append(out.Items, v)
	}
	if err := rows.Err(); err != nil {
		return InstancePage{}, err
	}
	if len(out.Items) > limit {
		out.Items = out.Items[:limit]
		last := out.Items[len(out.Items)-1]
		c := encodeInstanceCursor(last.UpdatedAt, last.ID)
		out.NextCursor = &c
	}
	return out, nil
}

// GetInstance returns one alarm instance (used for scope-first HTTP authorization).
func GetInstance(ctx context.Context, db *sql.DB, id string) (InstanceView, error) {
	var v InstanceView
	err := db.QueryRowContext(ctx, `SELECT id, project_id, asset_id, runtime_id, source_mode, source_namespace, condition_key, instance_id,
severity, code, text, state, occurred_at, cleared_at, cleared_time_known, ack_state, acked_by, acked_at, ack_note, row_version, updated_at
FROM alarm_instances WHERE id=$1`, id).Scan(
		&v.ID, &v.ProjectID, &v.AssetID, &v.RuntimeID, &v.SourceMode, &v.SourceNamespace, &v.ConditionKey, &v.InstanceID,
		&v.Severity, &v.Code, &v.Text, &v.State, &v.OccurredAt, &v.ClearedAt, &v.ClearedTimeKnown, &v.AckState, &v.AckedBy, &v.AckedAt, &v.AckNote, &v.RowVersion, &v.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return v, ErrInstanceNotFound
	}
	return v, err
}

// AcknowledgeInstance records human acknowledgment independently of fault state (never clears the fault, never writes PLC).
func AcknowledgeInstance(ctx context.Context, db *sql.DB, id string, expectedVersion int64, note, actor, requestID string, now time.Time) (InstanceView, error) {
	now = now.UTC()
	note = strings.TrimSpace(note)
	if len([]rune(note)) > 300 {
		return InstanceView{}, fmt.Errorf("%w: note exceeds 300 chars", ErrInvalidInput)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return InstanceView{}, err
	}
	defer tx.Rollback()
	var projectID, runtimeID, code string
	var rowVer int64
	if err := tx.QueryRowContext(ctx, `SELECT project_id, runtime_id, code, row_version FROM alarm_instances WHERE id=$1 FOR UPDATE`, id).
		Scan(&projectID, &runtimeID, &code, &rowVer); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return InstanceView{}, ErrInstanceNotFound
		}
		return InstanceView{}, err
	}
	if expectedVersion > 0 && rowVer != expectedVersion {
		return InstanceView{}, ErrInstanceConflict
	}
	if _, err := tx.ExecContext(ctx, `UPDATE alarm_instances SET ack_state='ACKED', acked_by=$2, acked_at=$3, ack_note=$4, row_version=row_version+1, updated_at=$3 WHERE id=$1`,
		id, actor, now, note); err != nil {
		return InstanceView{}, err
	}
	if err := auditlog.Write(ctx, tx, auditlog.Event{
		Actor: actor, Project: projectID, Device: runtimeID, Action: "alarm_instance_acknowledged", Result: "success", RequestID: requestID,
		Change: map[string]any{"instanceId": id, "code": code, "note": note},
	}); err != nil {
		return InstanceView{}, err
	}
	if err := tx.Commit(); err != nil {
		return InstanceView{}, err
	}
	return GetInstance(ctx, db, id)
}

func lookupReceipt(ctx context.Context, tx *sql.Tx, runtimeID, messageID, digest string) (contractv2.DataAckPayload, bool, error) {
	var existingDigest, existingResult, existingCode string
	err := tx.QueryRowContext(ctx, `SELECT payload_digest, result, result_code FROM v2_ingest_receipts WHERE runtime_id=$1 AND message_id=$2 FOR SHARE`, runtimeID, messageID).
		Scan(&existingDigest, &existingResult, &existingCode)
	if errors.Is(err, sql.ErrNoRows) {
		return contractv2.DataAckPayload{}, false, nil
	}
	if err != nil {
		return contractv2.DataAckPayload{}, false, err
	}
	if existingDigest != digest {
		return contractv2.DataAckPayload{
			SourceMessageId:     messageID,
			SourcePayloadDigest: digest,
			Result:              "REJECTED",
			Code:                "DIGEST_CONFLICT",
			Duplicate:           false,
		}, true, nil
	}
	return contractv2.DataAckPayload{
		SourceMessageId:     messageID,
		SourcePayloadDigest: existingDigest,
		Result:              existingResult,
		Code:                existingCode,
		Duplicate:           true,
	}, true, nil
}

func writeReceipt(ctx context.Context, tx *sql.Tx, env contractv2.Envelope, digest, result, code, detail string, now time.Time) (contractv2.DataAckPayload, error) {
	tag, err := tx.ExecContext(ctx, `INSERT INTO v2_ingest_receipts(runtime_id, message_id, runtime_instance_id, binding_revision, config_revision, kind, payload_digest, result, result_code, error_detail, committed_at)
VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11) ON CONFLICT (runtime_id, message_id) DO NOTHING`,
		env.DeviceId, env.MessageId, env.RuntimeInstanceId, env.BindingRevision, env.ConfigRevision, env.Kind, digest, result, code, detail, now)
	if err != nil {
		return contractv2.DataAckPayload{}, err
	}
	if n, _ := tag.RowsAffected(); n == 1 {
		return contractv2.DataAckPayload{
			SourceMessageId:     env.MessageId,
			SourcePayloadDigest: digest,
			Result:              result,
			Code:                code,
			Duplicate:           false,
		}, nil
	}
	ack, _, err := lookupReceipt(ctx, tx, env.DeviceId, env.MessageId, digest)
	return ack, err
}

func alarmSemanticDigest(ev contractv2.AlarmEventPayload) string {
	b := strings.Builder{}
	b.WriteString(ev.SourceNamespace)
	b.WriteByte('|')
	b.WriteString(ev.SourceEpoch)
	b.WriteByte('|')
	b.WriteString(ev.FactId)
	b.WriteByte('|')
	b.WriteString(ev.ConditionKey)
	b.WriteByte('|')
	b.WriteString(ev.InstanceId)
	b.WriteByte('|')
	b.WriteString(ev.EventType)
	b.WriteByte('|')
	b.WriteString(ev.Severity)
	b.WriteByte('|')
	b.WriteString(ev.Code)
	b.WriteByte('|')
	b.WriteString(ev.Text)
	if ev.OccurredAt != nil {
		b.WriteByte('|')
		b.WriteString(ev.OccurredAt.UTC().Format(time.RFC3339Nano))
	}
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:])
}

func encodeInstanceCursor(t time.Time, id string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(strconv.FormatInt(t.UTC().UnixNano(), 10) + "|" + id))
}

func decodeInstanceCursor(c string) (time.Time, string, error) {
	b, err := base64.RawURLEncoding.DecodeString(c)
	if err != nil {
		return time.Time{}, "", ErrInvalidInput
	}
	parts := strings.SplitN(string(b), "|", 2)
	if len(parts) != 2 || parts[1] == "" {
		return time.Time{}, "", ErrInvalidInput
	}
	ns, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		return time.Time{}, "", ErrInvalidInput
	}
	return time.Unix(0, ns).UTC(), parts[1], nil
}
