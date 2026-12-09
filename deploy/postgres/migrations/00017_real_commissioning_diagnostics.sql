-- +goose Up
-- R-F01 F1 — Controlled REAL runtime commissioning, per-capability activation,
-- separated connection ordering state, and strictly isolated REAL diagnostic observations.
-- Additive over 00001..00016; forward-only; never touches V1 shadow, operations summary or meters.

CREATE TABLE runtime_commissioning (
  runtime_id text PRIMARY KEY REFERENCES devices(id),
  asset_id text NOT NULL REFERENCES asset_devices(id),
  project_id text NOT NULL REFERENCES projects(id),
  state text NOT NULL DEFAULT 'DRAFT' CHECK (state IN ('DRAFT','PREPARED','APPROVED','DIAGNOSTIC','PAUSED','REVOKED')),
  protocol_version integer NOT NULL DEFAULT 2 CHECK (protocol_version IN (1, 2)),
  runtime_instance_id text NOT NULL CHECK (runtime_instance_id ~ '^[A-Za-z0-9_-]{1,80}$'),
  source_namespace text NOT NULL CHECK (source_namespace ~ '^[A-Za-z0-9_.:-]{1,80}$'),
  binding_revision bigint NOT NULL DEFAULT 1 CHECK (binding_revision >= 1),
  config_revision bigint NOT NULL DEFAULT 1 CHECK (config_revision >= 1),
  config_sha256 text NOT NULL DEFAULT '',
  synthetic_fixture boolean NOT NULL DEFAULT false,
  approved_by text,
  approved_at timestamptz,
  evidence_ref text NOT NULL DEFAULT '',
  pause_reason text NOT NULL DEFAULT '',
  row_version bigint NOT NULL DEFAULT 1 CHECK (row_version >= 1),
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now(),
  CHECK (state NOT IN ('APPROVED','DIAGNOSTIC') OR (approved_by IS NOT NULL AND approved_at IS NOT NULL))
);

-- At most one active/approved REAL authority per (asset_id, source_namespace).
CREATE UNIQUE INDEX runtime_commissioning_one_active_authority
  ON runtime_commissioning(asset_id, source_namespace)
  WHERE state IN ('APPROVED','DIAGNOSTIC');
CREATE INDEX runtime_commissioning_asset ON runtime_commissioning(asset_id, updated_at DESC);

CREATE TABLE runtime_capability_activation (
  runtime_id text NOT NULL REFERENCES runtime_commissioning(runtime_id),
  capability_key text NOT NULL CHECK (capability_key ~ '^[A-Za-z0-9_.:-]{1,160}$'),
  state text NOT NULL DEFAULT 'NOT_VERIFIED' CHECK (state IN ('NOT_VERIFIED','DIAGNOSTIC','ACTIVE','PAUSED')),
  binding_revision bigint NOT NULL CHECK (binding_revision >= 1),
  config_revision bigint NOT NULL CHECK (config_revision >= 1),
  effective_from timestamptz,
  evidence_ref text NOT NULL DEFAULT '',
  decided_by text,
  decided_at timestamptz,
  row_version bigint NOT NULL DEFAULT 1 CHECK (row_version >= 1),
  updated_at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (runtime_id, capability_key),
  CHECK (state <> 'ACTIVE' OR (effective_from IS NOT NULL AND decided_by IS NOT NULL AND decided_at IS NOT NULL))
);

-- Connection ordering domain for V2 runtimes, strictly decoupled from business observation state
-- so heartbeats / reconnects / old LWTs never clobber or refresh stale observations.
CREATE TABLE runtime_connection_state (
  runtime_id text PRIMARY KEY REFERENCES devices(id),
  runtime_instance_id text NOT NULL,
  binding_revision bigint NOT NULL,
  config_revision bigint NOT NULL,
  boot_id text NOT NULL,
  boot_seq bigint NOT NULL,
  last_conn_sequence bigint NOT NULL,
  connectivity text NOT NULL CHECK (connectivity IN ('ONLINE','OFFLINE','UNKNOWN')),
  edge_health text NOT NULL DEFAULT 'UNKNOWN' CHECK (edge_health IN ('OK','DEGRADED','ERROR','UNKNOWN')),
  controller_health text NOT NULL DEFAULT 'UNKNOWN' CHECK (controller_health IN ('OK','DEGRADED','ERROR','UNKNOWN')),
  sensor_health text NOT NULL DEFAULT 'UNKNOWN' CHECK (sensor_health IN ('OK','DEGRADED','ERROR','UNKNOWN')),
  subscription_ready boolean NOT NULL DEFAULT false,
  last_source_read_at timestamptz,
  source_read_errors bigint NOT NULL DEFAULT 0,
  outbox_depth bigint NOT NULL DEFAULT 0,
  software_version text NOT NULL DEFAULT '',
  source_namespace text NOT NULL DEFAULT '',
  last_birth_at timestamptz,
  last_heartbeat_at timestamptz,
  last_seen_at timestamptz,
  disconnected_at timestamptz,
  disconnect_reason text NOT NULL DEFAULT 'NONE',
  updated_at timestamptz NOT NULL DEFAULT now()
);

-- Strictly isolated REAL M1 diagnostic observations (latest per signal + bounded history).
-- Never read by V1 operations summary, meter_states or maintenance_schedules.
CREATE TABLE runtime_diagnostic_latest (
  runtime_id text NOT NULL REFERENCES runtime_commissioning(runtime_id),
  signal_code text NOT NULL CHECK (signal_code ~ '^[A-Za-z0-9_.-]{1,80}$'),
  asset_id text NOT NULL REFERENCES asset_devices(id),
  runtime_instance_id text NOT NULL,
  binding_revision bigint NOT NULL,
  config_revision bigint NOT NULL,
  source_namespace text NOT NULL,
  source_epoch text NOT NULL,
  value_kind text NOT NULL CHECK (value_kind IN ('NUMBER','ENUM','BOOL')),
  number_value double precision,
  enum_value text,
  bool_value boolean,
  unit text,
  quality text NOT NULL CHECK (quality IN ('GOOD','UNCERTAIN','BAD','MISSING')),
  observed_at timestamptz,
  source_time timestamptz,
  time_basis text NOT NULL CHECK (time_basis IN ('SOURCE_TIME','VERIFIED_READ','EDGE_RECEIVE','UNKNOWN')),
  received_at timestamptz NOT NULL DEFAULT now(),
  boot_id text NOT NULL,
  boot_seq bigint NOT NULL,
  sequence bigint NOT NULL,
  PRIMARY KEY (runtime_id, signal_code)
);
CREATE INDEX runtime_diagnostic_latest_asset ON runtime_diagnostic_latest(asset_id, signal_code);

CREATE TABLE runtime_diagnostic_observations (
  id bigserial PRIMARY KEY,
  runtime_id text NOT NULL REFERENCES runtime_commissioning(runtime_id),
  asset_id text NOT NULL REFERENCES asset_devices(id),
  runtime_instance_id text NOT NULL,
  binding_revision bigint NOT NULL,
  config_revision bigint NOT NULL,
  source_namespace text NOT NULL,
  source_epoch text NOT NULL,
  signal_code text NOT NULL CHECK (signal_code ~ '^[A-Za-z0-9_.-]{1,80}$'),
  value_kind text NOT NULL CHECK (value_kind IN ('NUMBER','ENUM','BOOL')),
  number_value double precision,
  enum_value text,
  bool_value boolean,
  unit text,
  quality text NOT NULL CHECK (quality IN ('GOOD','UNCERTAIN','BAD','MISSING')),
  observed_at timestamptz,
  source_time timestamptz,
  time_basis text NOT NULL CHECK (time_basis IN ('SOURCE_TIME','VERIFIED_READ','EDGE_RECEIVE','UNKNOWN')),
  received_at timestamptz NOT NULL DEFAULT now(),
  boot_id text NOT NULL,
  boot_seq bigint NOT NULL,
  sequence bigint NOT NULL
);
CREATE INDEX runtime_diag_obs_asset_signal_time
  ON runtime_diagnostic_observations(asset_id, signal_code, received_at DESC, id DESC);
CREATE INDEX runtime_diag_obs_runtime_received
  ON runtime_diagnostic_observations(runtime_id, received_at DESC, id DESC);

-- +goose Down
-- Forward-only: commissioning decisions and diagnostic history are audited evidence.
-- +goose StatementBegin
DO $$ BEGIN
  RAISE EXCEPTION 'real commissioning & diagnostics migration is forward-only; use a verified backup restore';
END $$;
-- +goose StatementEnd
