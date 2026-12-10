-- +goose Up
-- R-F04 P0-01 — Persist pending counter_epoch and source_seq on meter_states so
-- ConfirmCounterReset() atomically advances last_counter_epoch & last_source_seq
-- alongside last_raw_value/accumulated (preventing repeated DECREASE_PENDING loops).
-- Additive over 00001..00019; forward-only.

ALTER TABLE meter_states
  ADD COLUMN pending_counter_epoch text,
  ADD COLUMN pending_source_seq text;

-- +goose Down
-- Forward-only: meter pending reset evidence columns are additive ledger state.
-- +goose StatementBegin
DO $$ BEGIN
  RAISE EXCEPTION 'meter pending epoch/source_seq migration is forward-only; use a verified backup restore';
END $$;
-- +goose StatementEnd
