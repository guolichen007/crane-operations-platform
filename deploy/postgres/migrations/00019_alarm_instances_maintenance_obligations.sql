-- +goose Up
-- R-F01 F5 — Alarm instances projection (decoupled from append-only events & connection state)
-- and Maintenance Obligations vs. Execution Attempts (fixing NOT_DONE rework and satisfaction uniqueness).
-- Additive over 00001..00018; forward-only; never deletes historical work orders or alarms.

-- ---------------------------------------------------------------------------------------------
-- 1. V2 canonical alarm/event facts & authoritative alarm instance projection
-- ---------------------------------------------------------------------------------------------
CREATE TABLE alarm_events_v2 (
  id bigserial PRIMARY KEY,
  project_id text NOT NULL REFERENCES projects(id),
  asset_id text NOT NULL REFERENCES asset_devices(id),
  runtime_id text NOT NULL REFERENCES devices(id),
  source_mode text NOT NULL CHECK (source_mode IN ('REAL','SIMULATION','TEST')),
  source_namespace text NOT NULL,
  source_epoch text NOT NULL,
  fact_id text NOT NULL,
  source_seq text,
  condition_key text NOT NULL,
  instance_id text NOT NULL,
  event_type text NOT NULL CHECK (event_type IN ('OCCURRED','CLEARED','INFORMATION')),
  severity text NOT NULL CHECK (severity IN ('INFO','WARNING','CRITICAL')),
  code text NOT NULL,
  text text NOT NULL DEFAULT '',
  occurred_at timestamptz,
  time_basis text NOT NULL CHECK (time_basis IN ('SOURCE_TIME','VERIFIED_READ','EDGE_RECEIVE','UNKNOWN')),
  received_at timestamptz NOT NULL DEFAULT now(),
  message_id text NOT NULL,
  UNIQUE (source_namespace, source_epoch, fact_id)
);
CREATE INDEX alarm_events_v2_asset ON alarm_events_v2(asset_id, received_at DESC, id DESC);

CREATE TABLE alarm_instances (
  id text PRIMARY KEY,
  project_id text NOT NULL REFERENCES projects(id),
  asset_id text NOT NULL REFERENCES asset_devices(id),
  runtime_id text NOT NULL REFERENCES devices(id),
  source_mode text NOT NULL CHECK (source_mode IN ('REAL','SIMULATION','TEST')),
  source_namespace text NOT NULL,
  source_epoch text NOT NULL,
  scope text NOT NULL DEFAULT 'default',
  condition_key text NOT NULL,
  instance_id text NOT NULL,
  severity text NOT NULL CHECK (severity IN ('INFO','WARNING','CRITICAL')),
  code text NOT NULL,
  text text NOT NULL DEFAULT '',
  state text NOT NULL CHECK (state IN ('ACTIVE','CLEARED')),
  occurred_at timestamptz,
  cleared_at timestamptz,
  cleared_time_known boolean NOT NULL DEFAULT false,
  last_source_seq text,
  ack_state text NOT NULL DEFAULT 'UNACKED' CHECK (ack_state IN ('UNACKED','ACKED')),
  acked_by text,
  acked_at timestamptz,
  ack_note text NOT NULL DEFAULT '',
  row_version bigint NOT NULL DEFAULT 1 CHECK (row_version >= 1),
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now(),
  UNIQUE (asset_id, source_mode, source_namespace, condition_key, instance_id),
  CHECK (ack_state = 'UNACKED' OR (acked_by IS NOT NULL AND acked_at IS NOT NULL))
);
CREATE INDEX alarm_instances_query ON alarm_instances(project_id, state, severity, updated_at DESC, id DESC);
CREATE INDEX alarm_instances_asset ON alarm_instances(asset_id, state, updated_at DESC, id DESC);

-- ---------------------------------------------------------------------------------------------
-- 2. Maintenance obligations vs. execution attempts
-- ---------------------------------------------------------------------------------------------
ALTER TABLE maintenance_work_orders
  ADD COLUMN satisfies_obligation boolean NOT NULL DEFAULT false;

-- Preserve semantics for historical COMPLETED orders that actually performed work.
-- Historical NOT_DONE rows remain satisfies_obligation=false (never deleted or rewritten).
UPDATE maintenance_work_orders
SET satisfies_obligation = true
WHERE status = 'COMPLETED' AND result IN ('DONE','DONE_WITH_FINDINGS');

-- Replace overly broad unique index that blocked rework after NOT_DONE with two precise constraints:
-- (a) at most ONE active execution attempt per (rule, mode, cycle);
-- (b) at most ONE satisfying completion per (rule, mode, cycle).
DROP INDEX IF EXISTS maintenance_work_orders_one_per_cycle;

CREATE UNIQUE INDEX maintenance_work_orders_one_active_per_cycle
  ON maintenance_work_orders(rule_id, source_mode, cycle_no)
  WHERE rule_id IS NOT NULL AND cycle_no IS NOT NULL AND status IN ('OPEN','ASSIGNED','IN_PROGRESS');

CREATE UNIQUE INDEX maintenance_work_orders_one_satisfaction_per_cycle
  ON maintenance_work_orders(rule_id, source_mode, cycle_no)
  WHERE rule_id IS NOT NULL AND cycle_no IS NOT NULL AND satisfies_obligation;

CREATE TABLE maintenance_obligations (
  rule_id text NOT NULL REFERENCES maintenance_rules(id),
  source_mode text NOT NULL CHECK (source_mode IN ('REAL','SIMULATION','TEST')),
  cycle_no integer NOT NULL CHECK (cycle_no > 0),
  status text NOT NULL DEFAULT 'OPEN' CHECK (status IN ('OPEN','SATISFIED')),
  satisfied_by_work_order_id text UNIQUE REFERENCES maintenance_work_orders(id),
  satisfied_at timestamptz,
  satisfied_by text,
  satisfaction_basis text NOT NULL DEFAULT '',
  row_version bigint NOT NULL DEFAULT 1 CHECK (row_version >= 1),
  updated_at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (rule_id, source_mode, cycle_no),
  CHECK (status = 'OPEN' OR (satisfied_by_work_order_id IS NOT NULL AND satisfied_at IS NOT NULL))
);

-- Seed satisfied obligations from historical satisfying completions.
INSERT INTO maintenance_obligations(rule_id, source_mode, cycle_no, status, satisfied_by_work_order_id, satisfied_at, satisfied_by, satisfaction_basis)
SELECT rule_id, source_mode, cycle_no, 'SATISFIED', id, completed_at, completed_by, COALESCE(basis, '')
FROM maintenance_work_orders
WHERE rule_id IS NOT NULL AND cycle_no IS NOT NULL AND satisfies_obligation
ON CONFLICT DO NOTHING;

-- +goose Down
-- Forward-only: alarm instances and maintenance obligations are audited operational history.
-- +goose StatementBegin
DO $$ BEGIN
  RAISE EXCEPTION 'alarm instances and maintenance obligations migration is forward-only; use a verified backup restore';
END $$;
-- +goose StatementEnd
