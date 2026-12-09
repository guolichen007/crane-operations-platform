-- +goose Up
-- R-F01 F4 — Reliable V2 message receipts, cross-repackaging business fact deduplication,
-- exact decimal meter persistence, and daily metric finality/revision history.
-- Additive over 00001..00017; forward-only; existing V1 constraints and data remain untouched.

CREATE TABLE v2_ingest_receipts (
  runtime_id text NOT NULL REFERENCES devices(id),
  message_id text NOT NULL,
  runtime_instance_id text NOT NULL,
  binding_revision bigint NOT NULL,
  config_revision bigint NOT NULL,
  kind text NOT NULL,
  payload_digest text NOT NULL CHECK (payload_digest ~ '^[a-f0-9]{64}$'),
  result text NOT NULL CHECK (result IN ('STORED','REJECTED')),
  result_code text NOT NULL,
  error_detail text NOT NULL DEFAULT '',
  committed_at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (runtime_id, message_id)
);
CREATE INDEX v2_ingest_receipts_committed ON v2_ingest_receipts(runtime_id, committed_at DESC);

CREATE TABLE source_fact_receipts (
  id bigserial PRIMARY KEY,
  source_namespace text NOT NULL,
  source_epoch text NOT NULL,
  stream_key text NOT NULL,
  fact_id text NOT NULL,
  semantic_digest text NOT NULL CHECK (semantic_digest ~ '^[a-f0-9]{64}$'),
  entity_type text NOT NULL,
  entity_ref text NOT NULL,
  runtime_id text NOT NULL REFERENCES devices(id),
  first_message_id text NOT NULL,
  committed_at timestamptz NOT NULL DEFAULT now(),
  UNIQUE (source_namespace, source_epoch, stream_key, fact_id)
);
CREATE INDEX source_fact_receipts_runtime ON source_fact_receipts(runtime_id, committed_at DESC);

ALTER TABLE meter_states
  ADD COLUMN last_counter_epoch text,
  ADD COLUMN last_source_seq text,
  ADD COLUMN last_raw_text text,
  ADD COLUMN accumulated_text text;

ALTER TABLE meter_readings
  ADD COLUMN fact_id text,
  ADD COLUMN counter_epoch text,
  ADD COLUMN source_seq text;

ALTER TABLE daily_metric_values
  ADD COLUMN revision bigint NOT NULL DEFAULT 1 CHECK (revision >= 1),
  ADD COLUMN finality text NOT NULL DEFAULT 'PROVISIONAL' CHECK (finality IN ('PROVISIONAL','FINAL')),
  ADD COLUMN source_fact_id text,
  ADD COLUMN evidence_ref text NOT NULL DEFAULT '';

CREATE TABLE daily_metric_revisions (
  id bigserial PRIMARY KEY,
  meter_id text NOT NULL REFERENCES meter_definitions(id),
  source_mode text NOT NULL CHECK (source_mode IN ('REAL','SIMULATION','TEST')),
  day date NOT NULL,
  revision bigint NOT NULL CHECK (revision >= 1),
  finality text NOT NULL CHECK (finality IN ('PROVISIONAL','FINAL')),
  value numeric NOT NULL CHECK (value >= 0),
  fact_id text NOT NULL,
  recorded_at timestamptz NOT NULL DEFAULT now(),
  UNIQUE (meter_id, source_mode, day, revision)
);
CREATE INDEX daily_metric_revisions_day ON daily_metric_revisions(meter_id, source_mode, day DESC, revision DESC);

-- +goose Down
-- Forward-only: ingest receipts, fact deduplication and daily revisions are audited ledger evidence.
-- +goose StatementBegin
DO $$ BEGIN
  RAISE EXCEPTION 'reliable ingest and exact metering migration is forward-only; use a verified backup restore';
END $$;
-- +goose StatementEnd
