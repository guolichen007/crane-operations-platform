package metering

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/guolichen007/crane-operations-platform/internal/auditlog"
	"github.com/guolichen007/crane-operations-platform/internal/platform"
)

// CounterResetInput confirms that the counter really restarted at the PLC (replaced module,
// cleared DB block …). Only an administrator decides this; a process restart never does.
// ResetBaseline (optional exact non-negative decimal string) records the counter's actual start
// reading after reset when non-zero; omitted defaults to "0" (new zeroed counter).
type CounterResetInput struct {
	SourceMode    string  `json:"sourceMode"`
	Reason        string  `json:"reason"`
	ResetBaseline *string `json:"resetBaseline,omitempty"`
}

// ConfirmCounterReset resolves a DECREASE_PENDING meter as a real counter reset using exact
// big.Int decimal arithmetic against PostgreSQL numeric (single authoritative numeric source, R05).
// Synchronizes both numeric columns (last_raw_value, accumulated) and text mirrors (last_raw_text,
// accumulated_text) atomically so subsequent V2 readings never compare against stale pre-reset values.
func ConfirmCounterReset(ctx context.Context, db *sql.DB, assetID, meterID string, in CounterResetInput, actor, requestID string) error {
	reason := strings.TrimSpace(in.Reason)
	if len([]rune(reason)) < 2 || len([]rune(reason)) > 200 {
		return fmt.Errorf("%w: reason (2–200 characters) required", ErrInvalid)
	}
	switch in.SourceMode {
	case "REAL", "SIMULATION", "TEST":
	default:
		return fmt.Errorf("%w: sourceMode REAL | SIMULATION | TEST", ErrInvalid)
	}
	resetBase := ZeroExact()
	if in.ResetBaseline != nil && strings.TrimSpace(*in.ResetBaseline) != "" {
		parsed, err := ParseExactNonNegative(strings.TrimSpace(*in.ResetBaseline))
		if err != nil {
			return fmt.Errorf("%w: invalid resetBaseline: %v", ErrInvalid, err)
		}
		resetBase = parsed
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var project string
	if err = tx.QueryRowContext(ctx, `SELECT a.project_id FROM meter_definitions d JOIN asset_devices a ON a.id=d.asset_id WHERE d.id=$1 AND d.asset_id=$2 AND d.meter_kind='CUMULATIVE'`, meterID, assetID).Scan(&project); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		return err
	}
	var trust string
	var since sql.NullTime
	var firstText, lastPendingText, accText, pendingEpoch, pendingSourceSeq sql.NullString
	err = tx.QueryRowContext(ctx, `SELECT trust_state, pending_since, pending_first_raw::text, pending_last_raw::text, accumulated::text, pending_counter_epoch, pending_source_seq
FROM meter_states WHERE meter_id=$1 AND source_mode=$2 FOR UPDATE`, meterID, in.SourceMode).
		Scan(&trust, &since, &firstText, &lastPendingText, &accText, &pendingEpoch, &pendingSourceSeq)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if trust != "DECREASE_PENDING" || !since.Valid || !firstText.Valid || !lastPendingText.Valid || !accText.Valid {
		return fmt.Errorf("%w: the meter has no pending decrease to confirm", ErrConflict)
	}

	firstVal, err := ParseExactNonNegative(normalizePGNumericText(firstText.String))
	if err != nil {
		return err
	}
	lastPendingVal, err := ParseExactNonNegative(normalizePGNumericText(lastPendingText.String))
	if err != nil {
		return err
	}
	accVal, err := ParseExactNonNegative(normalizePGNumericText(accText.String))
	if err != nil {
		return err
	}
	if lastPendingVal.Cmp(resetBase) < 0 {
		return fmt.Errorf("%w: resetBaseline (%s) exceeds pending_last_raw (%s)", ErrInvalid, resetBase.String(), lastPendingVal.String())
	}
	deltaSinceReset, err := lastPendingVal.Sub(resetBase)
	if err != nil {
		return err
	}
	afterVal := accVal.Add(deltaSinceReset)

	firstStr := firstVal.String()
	lastPendingStr := lastPendingVal.String()
	accStr := accVal.String()
	afterStr := afterVal.String()

	if _, err = tx.ExecContext(ctx, `INSERT INTO meter_counter_events(id,meter_id,source_mode,event_kind,pending_since,pending_first_raw,pending_last_raw,accumulated_before,accumulated_after,reason,actor,request_id)
VALUES($1,$2,$3,'RESET_CONFIRMED',$4,$5::numeric,$6::numeric,$7::numeric,$8::numeric,$9,$10,$11)`,
		platform.ID(), meterID, in.SourceMode, since.Time, firstStr, lastPendingStr, accStr, afterStr, reason, actor, requestID); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE meter_states SET
last_raw_value=$3::numeric, last_raw_text=$3,
accumulated=$4::numeric, accumulated_text=$4,
last_counter_epoch=COALESCE($5, last_counter_epoch),
last_source_seq=COALESCE($6, last_source_seq),
trust_state='OK', pending_since=NULL, pending_first_raw=NULL, pending_last_raw=NULL,
pending_counter_epoch=NULL, pending_source_seq=NULL, updated_at=now()
WHERE meter_id=$1 AND source_mode=$2`, meterID, in.SourceMode, lastPendingStr, afterStr, pendingEpoch, pendingSourceSeq); err != nil {
		return err
	}
	if err = auditlog.Write(ctx, tx, auditlog.Event{Actor: actor, Project: project, Action: "meter_counter_reset_confirmed", Result: "success:" + in.SourceMode, RequestID: requestID,
		Change: map[string]any{
			"meter": meterID, "accumulatedBefore": accStr, "accumulatedAfter": afterStr,
			"resetBaseline": resetBase.String(), "counterEpoch": pendingEpoch.String, "sourceSeq": pendingSourceSeq.String, "reason": reason,
		}}); err != nil {
		return err
	}
	return tx.Commit()
}
