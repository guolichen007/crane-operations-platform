package metering

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	contractv2 "github.com/guolichen007/crane-operations-platform/contracts/go/v2"
	"github.com/guolichen007/crane-operations-platform/internal/commissioning"
)

const V2FutureSkewTolerance = 30 * time.Second

// V2MeterResult is the Cloud outcome of one V2 METER batch transaction, including the exact DATA_ACK.
type V2MeterResult struct {
	AssetID    string
	Stored     int
	Duplicates int
	Ack        contractv2.DataAckPayload
}

type v2MeterDef struct {
	id        string
	meterCode string
	pointCode string
	metric    string
	kind      string
	unit      string
	status    string
	pointConf string
}

// IngestV2Meter processes one V2 REAL METER envelope in a single PostgreSQL transaction.
//
// Guarantees:
//   - Re-verifies commissioning state, instanceId, bindingRevision, configRevision inside the tx.
//   - Terminal v2_ingest_receipts are never overwritten; same messageId + different digest => DIGEST_CONFLICT.
//   - Every sample requires CONFIRMED telemetry_point + ACTIVE meter_definition + ACTIVE C3:METER:<meterCode>
//     capability; any failure rejects the ENTIRE batch atomically (zero ledger writes, persists REJECTED).
//   - Cross-repackaging deduplication via source_fact_receipts using a transport-independent semantic digest.
//   - Exact big.Int decimal arithmetic (zero float64 roundtrip).
//   - REAL DECREASE_PENDING never auto-clears when raw value rises above the old mark; explicit admin review required.
//   - Daily values use explicit businessDate, finality (PROVISIONAL/FINAL), and revision history.
func IngestV2Meter(ctx context.Context, db *sql.DB, env contractv2.Envelope, rawPayload []byte, now time.Time) (V2MeterResult, error) {
	now = now.UTC()
	digest := contractv2.PayloadDigest(rawPayload)
	res := V2MeterResult{
		Ack: contractv2.DataAckPayload{
			SourceMessageId:     env.MessageId,
			SourcePayloadDigest: digest,
			Result:              "RETRY",
			Code:                "INTERNAL_ERROR",
			Duplicate:           false,
		},
	}

	batch, err := contractv2.Payload[contractv2.MeterBatchPayload](env)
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
		// R03: Strictly distinguish infrastructure DB errors & transient PAUSED states from permanent REJECTED!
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
	if batch.SourceNamespace != auth.SourceNamespace {
		res.Ack.Result = "REJECTED"
		res.Ack.Code = "NAMESPACE_MISMATCH"
		return res, fmt.Errorf("%w: sourceNamespace mismatch", commissioning.ErrUnauthorized)
	}

	// Step 1: Check existing terminal message receipt (serialized per (runtime_id, message_id)).
	if existingAck, found, err := checkOrWaitReceipt(ctx, tx, env.DeviceId, env.MessageId, digest); err != nil {
		res.Ack.Result = "RETRY"
		res.Ack.Code = "RECEIPT_LOOKUP_ERROR"
		return res, err
	} else if found {
		res.Ack = existingAck
		return res, nil
	}

	// Helper to atomically reject the entire batch (write zero business rows, persist REJECTED receipt).
	rejectBatch := func(code, detail string) (V2MeterResult, error) {
		// Roll back any partial business work by using a fresh tx for the REJECTED receipt.
		_ = tx.Rollback()
		rtx, rerr := db.BeginTx(ctx, nil)
		if rerr != nil {
			res.Ack.Result = "RETRY"
			res.Ack.Code = "DB_RETRY"
			return res, rerr
		}
		defer rtx.Rollback()
		ack, err := persistReceipt(ctx, rtx, env, digest, "REJECTED", code, detail, now)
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

	// Step 2: Load all meter definitions for this asset with FOR SHARE (deterministic order) and validate EVERY sample.
	defs := map[string]v2MeterDef{}
	rows, err := tx.QueryContext(ctx, `SELECT d.id, d.meter_code, p.point_code, d.metric, d.meter_kind, d.unit, d.status, p.confirmation_status
FROM meter_definitions d JOIN telemetry_points p ON p.id=d.point_id WHERE d.asset_id=$1 ORDER BY d.id FOR SHARE`, auth.AssetID)
	if err != nil {
		res.Ack.Result = "RETRY"
		res.Ack.Code = "DB_READ_DEFS"
		return res, err
	}
	for rows.Next() {
		var d v2MeterDef
		if err := rows.Scan(&d.id, &d.meterCode, &d.pointCode, &d.metric, &d.kind, &d.unit, &d.status, &d.pointConf); err != nil {
			rows.Close()
			res.Ack.Result = "RETRY"
			res.Ack.Code = "DB_SCAN_DEFS"
			return res, err
		}
		defs[d.meterCode] = d
	}
	rows.Close()

	type resolvedSample struct {
		def    v2MeterDef
		sample contractv2.MeterSampleV2
		val    *ExactDecimal
		semDig string
	}
	resolved := make([]resolvedSample, 0, len(batch.Samples))
	for _, s := range batch.Samples {
		d, ok := defs[s.MeterCode]
		if !ok || d.pointCode != s.PointCode || d.metric != s.Metric {
			return rejectBatch("UNKNOWN_METER", "unregistered meterCode/pointCode/metric: "+s.MeterCode)
		}
		if d.pointConf != "CONFIRMED" {
			return rejectBatch("POINT_UNCONFIRMED", "telemetry point not CONFIRMED: "+s.PointCode)
		}
		if d.status != "ACTIVE" {
			return rejectBatch("METER_NOT_ACTIVE", "meter definition not ACTIVE: "+s.MeterCode)
		}
		if okCap, capReason := auth.HasActiveCapabilityAt(commissioning.CapC3Meter(s.MeterCode), s.ObservedAt); !okCap {
			if capReason == "CAPABILITY_PAUSED" {
				res.Ack.Result = "RETRY"
				res.Ack.Code = capReason
				return res, fmt.Errorf("%w: %s", commissioning.ErrTemporarilyPaused, capReason)
			}
			if capReason == "CAPABILITY_NOT_CONFIGURED" {
				capReason = "CAPABILITY_NOT_ACTIVE"
			}
			return rejectBatch(capReason, "C3 capability check failed for "+s.MeterCode+": "+capReason)
		}
		if d.unit != s.Unit {
			return rejectBatch("UNIT_MISMATCH", fmt.Sprintf("meter %s expected unit %s got %s", s.MeterCode, d.unit, s.Unit))
		}
		if s.TimeBasis == "UNKNOWN" {
			return rejectBatch("UNKNOWN_TIME_BASIS", "UNKNOWN timeBasis cannot enter formal ledger: "+s.MeterCode)
		}
		if s.ObservedAt != nil && s.ObservedAt.After(now.Add(V2FutureSkewTolerance)) {
			return rejectBatch("FUTURE_TIMESTAMP", "observedAt exceeds future skew tolerance: "+s.MeterCode)
		}
		var parsedVal *ExactDecimal
		if s.Value != nil {
			ev, err := ParseExactNonNegative(*s.Value)
			if err != nil {
				return rejectBatch("INVALID_EXACT_VALUE", err.Error())
			}
			parsedVal = &ev
		}
		resolved = append(resolved, resolvedSample{
			def:    d,
			sample: s,
			val:    parsedVal,
			semDig: factSemanticDigest(batch.SourceNamespace, batch.SourceEpoch, s),
		})
	}

	// Deterministic lock ordering by meter_id prevents deadlocks under concurrent ingestion.
	sort.Slice(resolved, func(i, j int) bool { return resolved[i].def.id < resolved[j].def.id })

	// Step 3: Apply each validated sample with source_fact_receipts deduplication.
	for _, item := range resolved {
		streamKey := "meter:" + item.def.meterCode
		// Reserve or inspect source fact receipt.
		tag, err := tx.ExecContext(ctx, `INSERT INTO source_fact_receipts(source_namespace, source_epoch, stream_key, fact_id, semantic_digest, entity_type, entity_ref, runtime_id, first_message_id, committed_at)
VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10) ON CONFLICT (source_namespace, source_epoch, stream_key, fact_id) DO NOTHING`,
			batch.SourceNamespace, batch.SourceEpoch, streamKey, item.sample.FactId, item.semDig, "METER_"+item.def.kind, item.def.id, env.DeviceId, env.MessageId, now)
		if err != nil {
			res.Ack.Result = "RETRY"
			res.Ack.Code = "FACT_RECEIPT_ERROR"
			return res, err
		}
		affected, _ := tag.RowsAffected()
		if affected == 0 {
			// Mandatory re-read after ON CONFLICT DO NOTHING!
			var existingSem string
			if err := tx.QueryRowContext(ctx, `SELECT semantic_digest FROM source_fact_receipts WHERE source_namespace=$1 AND source_epoch=$2 AND stream_key=$3 AND fact_id=$4`,
				batch.SourceNamespace, batch.SourceEpoch, streamKey, item.sample.FactId).Scan(&existingSem); err != nil {
				res.Ack.Result = "RETRY"
				res.Ack.Code = "FACT_REREAD_ERROR"
				return res, err
			}
			if existingSem != item.semDig {
				return rejectBatch("FACT_CONFLICT", "factId "+item.sample.FactId+" already committed with different semantic content")
			}
			// Identical business fact (even across repackaged messageId) -> idempotent dedup!
			res.Duplicates++
			continue
		}

		if err := applyV2MeterSample(ctx, tx, env, item.def, item.sample, item.val, now); err != nil {
			var rejErr *batchRejectError
			if errors.As(err, &rejErr) {
				return rejectBatch(rejErr.code, rejErr.detail)
			}
			res.Ack.Result = "RETRY"
			res.Ack.Code = "APPLY_SAMPLE_ERROR"
			return res, err
		}
		res.Stored++
	}

	// Step 4: Persist terminal STORED receipt in the SAME transaction.
	ack, err := persistReceipt(ctx, tx, env, digest, "STORED", "OK", "", now)
	if err != nil {
		res.Ack.Result = "RETRY"
		res.Ack.Code = "RECEIPT_WRITE_ERROR"
		return res, err
	}
	if err := tx.Commit(); err != nil {
		res.Ack.Result = "RETRY"
		res.Ack.Code = "COMMIT_UNKNOWN"
		return res, err
	}
	res.Ack = ack
	return res, nil
}

type batchRejectError struct {
	code   string
	detail string
}

func (e *batchRejectError) Error() string { return e.code + ": " + e.detail }

func applyV2MeterSample(ctx context.Context, tx *sql.Tx, env contractv2.Envelope, d v2MeterDef, s contractv2.MeterSampleV2, val *ExactDecimal, now time.Time) error {
	if _, err := tx.ExecContext(ctx, `INSERT INTO meter_states(meter_id, source_mode, runtime_device_id) VALUES($1,'REAL',$2) ON CONFLICT DO NOTHING`, d.id, env.DeviceId); err != nil {
		return err
	}
	var lastRawText, accText, lastBootID, lastEpoch, lastSourceSeq sql.NullString
	var lastBootSeq, lastSeq sql.NullInt64
	var trustState string
	// R05: PostgreSQL numeric columns (last_raw_value::text, accumulated::text) are the SINGLE authoritative numeric source.
	if err := tx.QueryRowContext(ctx, `SELECT last_raw_value::text, accumulated::text, last_boot_id, last_boot_seq, last_sequence, trust_state, last_counter_epoch, last_source_seq
FROM meter_states WHERE meter_id=$1 AND source_mode='REAL' FOR UPDATE`, d.id).
		Scan(&lastRawText, &accText, &lastBootID, &lastBootSeq, &lastSeq, &trustState, &lastEpoch, &lastSourceSeq); err != nil {
		return err
	}

	sampledAt := now
	if s.ObservedAt != nil {
		sampledAt = s.ObservedAt.UTC()
	}

	if d.kind == "DAILY" {
		if s.BusinessDate == nil || s.Revision == nil || s.Finality == nil {
			return &batchRejectError{code: "DAILY_FIELDS_MISSING", detail: d.meterCode}
		}
		if s.Quality != "GOOD" || val == nil {
			// Record non-GOOD reading in meter_readings without corrupting daily_metric_values.
			_, err := tx.ExecContext(ctx, `INSERT INTO meter_readings(meter_id,source_mode,runtime_device_id,message_id,boot_id,boot_seq,sequence,sampled_at,raw_value,quality,delta,accumulated,anomaly,fact_id,source_seq)
VALUES($1,'REAL',$2,$3,$4,$5,$6,$7,$8,$9,0,0,'QUALITY',$10,$11) ON CONFLICT DO NOTHING`,
				d.id, env.DeviceId, env.MessageId, env.BootId, env.BootSeq, env.Sequence, sampledAt, exactOrNil(val), s.Quality, s.FactId, s.SourceSeq)
			return err
		}
		var curRev int64
		var curFinality string
		err := tx.QueryRowContext(ctx, `SELECT revision, finality FROM daily_metric_values WHERE meter_id=$1 AND source_mode='REAL' AND day=$2::date FOR UPDATE`, d.id, *s.BusinessDate).
			Scan(&curRev, &curFinality)
		dayExists := err == nil
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if dayExists {
			// FINAL cannot be overwritten by PROVISIONAL; older/equal revision cannot overwrite newer revision!
			if curFinality == "FINAL" && *s.Finality == "PROVISIONAL" {
				return &batchRejectError{code: "DAILY_FINAL_IMMUTABLE", detail: "PROVISIONAL cannot overwrite FINAL for " + *s.BusinessDate}
			}
			if *s.Revision <= curRev {
				return &batchRejectError{code: "DAILY_STALE_REVISION", detail: fmt.Sprintf("revision %d <= current %d for %s", *s.Revision, curRev, *s.BusinessDate)}
			}
		}
		valStr := val.String()
		if _, err := tx.ExecContext(ctx, `INSERT INTO daily_metric_values(meter_id, source_mode, day, value, last_boot_id, last_sequence, revision, finality, source_fact_id, updated_at)
VALUES($1,'REAL',$2::date,$3::numeric,$4,$5,$6,$7,$8,$9)
ON CONFLICT (meter_id, source_mode, day) DO UPDATE SET
value=excluded.value, last_boot_id=excluded.last_boot_id, last_sequence=excluded.last_sequence,
revision=excluded.revision, finality=excluded.finality, source_fact_id=excluded.source_fact_id, updated_at=excluded.updated_at`,
			d.id, *s.BusinessDate, valStr, env.BootId, env.Sequence, *s.Revision, *s.Finality, s.FactId, now); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO daily_metric_revisions(meter_id, source_mode, day, revision, finality, value, fact_id, recorded_at)
VALUES($1,'REAL',$2::date,$3,$4,$5::numeric,$6,$7) ON CONFLICT (meter_id, source_mode, day, revision) DO NOTHING`,
			d.id, *s.BusinessDate, *s.Revision, *s.Finality, valStr, s.FactId, now); err != nil {
			return err
		}
		tagDaily, err := tx.ExecContext(ctx, `INSERT INTO meter_readings(meter_id,source_mode,runtime_device_id,message_id,boot_id,boot_seq,sequence,sampled_at,raw_value,quality,delta,accumulated,fact_id,source_seq)
VALUES($1,'REAL',$2,$3,$4,$5,$6,$7,$8::numeric,$9,0,0,$10,$11) ON CONFLICT DO NOTHING`,
			d.id, env.DeviceId, env.MessageId, env.BootId, env.BootSeq, env.Sequence, sampledAt, valStr, s.Quality, s.FactId, s.SourceSeq)
		if err != nil {
			return err
		}
		if inserted, _ := tagDaily.RowsAffected(); inserted == 0 {
			if err := verifyMeterReadingConflict(ctx, tx, d.id, env, s.FactId); err != nil {
				return err
			}
			return nil
		}
		_, err = tx.ExecContext(ctx, `UPDATE meter_states SET last_sampled_at=GREATEST(COALESCE(last_sampled_at,$2),$2), last_quality=$3, readings=readings+1, updated_at=$4 WHERE meter_id=$1 AND source_mode='REAL'`,
			d.id, sampledAt, s.Quality, now)
		return err
	}

	// Cumulative / State meter processing with exact big.Int decimals.
	acc := ZeroExact()
	if accText.Valid && accText.String != "" {
		parsedAcc, err := ParseExactNonNegative(normalizePGNumericText(accText.String))
		if err != nil {
			return err
		}
		acc = parsedAcc
	}
	var prevRaw ExactDecimal
	hasPrev := false
	if lastRawText.Valid && lastRawText.String != "" {
		parsedPrev, err := ParseExactNonNegative(normalizePGNumericText(lastRawText.String))
		if err != nil {
			return err
		}
		prevRaw = parsedPrev
		hasPrev = true
	}

	delta := ZeroExact()
	anomaly := ""
	advance := true
	holdPending := false

	// R-F04 P0-02: Edge Boot/Sequence fence and SourceSeq ordering are TWO INDEPENDENT checks (never `else if`!).
	// 1. Edge boot/sequence fence: always rejects older bootSeq, same bootSeq with conflicting bootId,
	//    or non-increasing sequence on the same bootId.
	isOutOfOrder := false
	if lastSeq.Valid {
		if env.BootSeq < lastBootSeq.Int64 ||
			(env.BootSeq == lastBootSeq.Int64 && lastBootID.Valid && env.BootId != lastBootID.String) ||
			(env.BootSeq == lastBootSeq.Int64 && env.BootId == lastBootID.String && env.Sequence <= lastSeq.Int64) {
			isOutOfOrder = true
		}
	}
	// 2. SourceSeq fence: independently rejects duplicate or regressed sourceSeq within the same counterEpoch.
	if s.SourceSeq != nil && lastSourceSeq.Valid && lastSourceSeq.String != "" &&
		(s.CounterEpoch == nil || !lastEpoch.Valid || *s.CounterEpoch == lastEpoch.String) {
		if contractv2.CompareDecimalUint(*s.SourceSeq, lastSourceSeq.String) <= 0 {
			isOutOfOrder = true
		}
	}

	switch {
	case val == nil || s.Quality == "MISSING":
		anomaly, advance = "GAP", false
	case s.Quality == "BAD" || s.Quality == "UNCERTAIN":
		anomaly, advance = "QUALITY", false
	case isOutOfOrder:
		anomaly, advance = "OUT_OF_ORDER", false
	case d.kind == "STATE":
		// State meter records without accumulation.
	case trustState == "DECREASE_PENDING":
		// CRITICAL R-F01 FIX: REAL meter in DECREASE_PENDING NEVER auto-clears even when raw value
		// rises back above the old high-water mark; keep pending state + evidence for admin review!
		anomaly, holdPending, advance = "DECREASE", true, false
	case !hasPrev:
		anomaly = "FIRST"
	case s.CounterEpoch != nil && lastEpoch.Valid && *s.CounterEpoch != lastEpoch.String:
		// Counter epoch changed unexpectedly -> freeze accumulation and hold DECREASE_PENDING for review.
		anomaly, holdPending, advance = "COUNTER_RESET", true, false
	case val.Cmp(prevRaw) < 0:
		anomaly, holdPending, advance = "DECREASE", true, false
		if lastBootID.Valid && env.BootId != lastBootID.String {
			anomaly = "COUNTER_RESET"
		}
	default:
		dVal, err := val.Sub(prevRaw)
		if err != nil {
			return err
		}
		delta = dVal
		acc = acc.Add(delta)
	}

	tag, err := tx.ExecContext(ctx, `INSERT INTO meter_readings(meter_id,source_mode,runtime_device_id,message_id,boot_id,boot_seq,sequence,sampled_at,raw_value,quality,delta,accumulated,anomaly,fact_id,counter_epoch,source_seq)
VALUES($1,'REAL',$2,$3,$4,$5,$6,$7,$8,$9,$10::numeric,$11::numeric,NULLIF($12,''),$13,$14,$15) ON CONFLICT DO NOTHING`,
		d.id, env.DeviceId, env.MessageId, env.BootId, env.BootSeq, env.Sequence, sampledAt, exactOrNil(val), s.Quality, delta.String(), acc.String(), anomaly, s.FactId, s.CounterEpoch, s.SourceSeq)
	if err != nil {
		return err
	}
	// R-F04 P0-02: If meter_readings hit UNIQUE(meter_id, source_mode, runtime_device_id, boot_id, sequence),
	// MUST verify the existing row's fact_id! Same fact_id = idempotent duplicate; different fact_id = REJECTED
	// (SEQUENCE_CONFLICT) so we NEVER commit source_fact_receipts / ACK STORED without a persisted reading!
	if inserted, _ := tag.RowsAffected(); inserted == 0 {
		if err := verifyMeterReadingConflict(ctx, tx, d.id, env, s.FactId); err != nil {
			return err
		}
		return nil
	}

	if holdPending {
		// R-F04 P0-01: Persist pending_counter_epoch & pending_source_seq so ConfirmCounterReset() advances both!
		_, err := tx.ExecContext(ctx, `UPDATE meter_states SET
last_boot_id=$2, last_boot_seq=$3, last_sequence=$4, last_sampled_at=$5, last_quality=$6, readings=readings+1, updated_at=$7,
trust_state='DECREASE_PENDING', pending_since=COALESCE(pending_since,$5), pending_first_raw=COALESCE(pending_first_raw,$8::numeric), pending_last_raw=$8::numeric,
pending_counter_epoch=COALESCE($9, pending_counter_epoch), pending_source_seq=COALESCE($10, pending_source_seq)
WHERE meter_id=$1 AND source_mode='REAL'`,
			d.id, env.BootId, env.BootSeq, env.Sequence, sampledAt, s.Quality, now, val.String(), s.CounterEpoch, s.SourceSeq)
		return err
	}
	if advance && val != nil {
		_, err := tx.ExecContext(ctx, `UPDATE meter_states SET
last_raw_value=$2::numeric, last_raw_text=$2, last_boot_id=$3, last_boot_seq=$4, last_sequence=$5, last_sampled_at=$6,
accumulated=$7::numeric, accumulated_text=$7, last_quality=$8, readings=readings+1, updated_at=$9,
last_counter_epoch=COALESCE($10, last_counter_epoch), last_source_seq=COALESCE($11, last_source_seq)
WHERE meter_id=$1 AND source_mode='REAL'`,
			d.id, val.String(), env.BootId, env.BootSeq, env.Sequence, sampledAt, acc.String(), s.Quality, now, s.CounterEpoch, s.SourceSeq)
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE meter_states SET last_quality=$2, readings=readings+1, updated_at=$3 WHERE meter_id=$1 AND source_mode='REAL'`,
		d.id, s.Quality, now)
	return err
}

func verifyMeterReadingConflict(ctx context.Context, tx *sql.Tx, meterID string, env contractv2.Envelope, factID string) error {
	var existingFact sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT fact_id FROM meter_readings WHERE meter_id=$1 AND source_mode='REAL' AND runtime_device_id=$2 AND boot_id=$3 AND sequence=$4`,
		meterID, env.DeviceId, env.BootId, env.Sequence).Scan(&existingFact)
	if err != nil {
		return err
	}
	if existingFact.Valid && existingFact.String == factID {
		return nil
	}
	return &batchRejectError{
		code:   "SEQUENCE_CONFLICT",
		detail: fmt.Sprintf("bootId=%s sequence=%d already persisted for factId=%q (incoming factId=%q)", env.BootId, env.Sequence, existingFact.String, factID),
	}
}

func checkOrWaitReceipt(ctx context.Context, tx *sql.Tx, runtimeID, messageID, digest string) (contractv2.DataAckPayload, bool, error) {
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

func persistReceipt(ctx context.Context, tx *sql.Tx, env contractv2.Envelope, digest, result, code, detail string, now time.Time) (contractv2.DataAckPayload, error) {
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
	// Mandatory re-read after ON CONFLICT DO NOTHING (concurrent commit race).
	ack, found, err := checkOrWaitReceipt(ctx, tx, env.DeviceId, env.MessageId, digest)
	if err != nil {
		return contractv2.DataAckPayload{}, err
	}
	if !found {
		return contractv2.DataAckPayload{}, errors.New("receipt missing after conflict")
	}
	return ack, nil
}

// factSemanticDigest hashes ONLY canonical business semantics (excludes messageId, sentAt, sequence).
func factSemanticDigest(ns, epoch string, s contractv2.MeterSampleV2) string {
	b := strings.Builder{}
	b.WriteString(ns)
	b.WriteByte('|')
	b.WriteString(epoch)
	b.WriteByte('|')
	b.WriteString(s.MeterCode)
	b.WriteByte('|')
	b.WriteString(s.PointCode)
	b.WriteByte('|')
	b.WriteString(s.Metric)
	b.WriteByte('|')
	b.WriteString(s.FactId)
	b.WriteByte('|')
	if s.CounterEpoch != nil {
		b.WriteString(*s.CounterEpoch)
	}
	b.WriteByte('|')
	if s.ObservedAt != nil {
		b.WriteString(s.ObservedAt.UTC().Format(time.RFC3339Nano))
	}
	b.WriteByte('|')
	b.WriteString(s.Unit)
	b.WriteByte('|')
	b.WriteString(s.Quality)
	b.WriteByte('|')
	if s.Value != nil {
		if ex, err := ParseExactNonNegative(*s.Value); err == nil {
			b.WriteString(ex.String())
		} else {
			b.WriteString(*s.Value)
		}
	}
	b.WriteByte('|')
	if s.BusinessDate != nil {
		b.WriteString(*s.BusinessDate)
	}
	b.WriteByte('|')
	if s.Revision != nil {
		b.WriteString(strconv.FormatInt(*s.Revision, 10))
	}
	b.WriteByte('|')
	if s.Finality != nil {
		b.WriteString(*s.Finality)
	}
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:])
}

func exactOrNil(v *ExactDecimal) any {
	if v == nil {
		return nil
	}
	return v.String()
}

func normalizePGNumericText(s string) string {
	s = strings.TrimSpace(s)
	if !strings.Contains(s, ".") {
		return s
	}
	s = strings.TrimRight(s, "0")
	s = strings.TrimRight(s, ".")
	if s == "" {
		return "0"
	}
	return s
}
