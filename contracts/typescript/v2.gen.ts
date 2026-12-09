// Generated from contracts/model.v2.json. DO NOT EDIT.
export interface Observation {
  signalCode: string;
  valueKind: "NUMBER" | "ENUM" | "BOOL";
  numberValue: number | null;
  enumValue: string | null;
  boolValue: boolean | null;
  unit: string | null;
  quality: "GOOD" | "UNCERTAIN" | "BAD" | "MISSING";
  observedAt: string | null;
  sourceTime: string | null;
  timeBasis: "SOURCE_TIME" | "VERIFIED_READ" | "EDGE_RECEIVE" | "UNKNOWN";
}
export interface BirthPayload {
  edgeHealth: "OK" | "DEGRADED" | "ERROR" | "UNKNOWN";
  controllerHealth: "OK" | "DEGRADED" | "ERROR" | "UNKNOWN";
  sensorHealth: "OK" | "DEGRADED" | "ERROR" | "UNKNOWN";
  softwareVersion: string;
  sourceNamespace: string;
}
export interface DeathPayload {
  reason: "GRACEFUL" | "UNEXPECTED_DISCONNECT" | "PAUSED" | "REVOKED";
}
export interface HeartbeatPayload {
  edgeHealth: "OK" | "DEGRADED" | "ERROR" | "UNKNOWN";
  controllerHealth: "OK" | "DEGRADED" | "ERROR" | "UNKNOWN";
  sensorHealth: "OK" | "DEGRADED" | "ERROR" | "UNKNOWN";
  subscriptionReady: boolean;
  lastSourceReadAt: string | null;
  sourceReadErrors: number;
  outboxDepth: number;
}
export interface SnapshotPayload {
  sourceNamespace: string;
  sourceEpoch: string;
  observations: (Observation)[];
}
export interface LiveTelemetryPayload {
  leaseId: string;
  generation: number;
  sourceNamespace: string;
  sourceEpoch: string;
  observations: (Observation)[];
}
export interface MeterSampleV2 {
  meterCode: string;
  pointCode: string;
  metric: "cycles" | "hours" | "mechanism_running_hours" | "daily_auto_hours" | "production_tonnes" | "daily_job_count" | "state";
  factId: string;
  sourceSeq: string | null;
  counterEpoch: string | null;
  observedAt: string | null;
  timeBasis: "SOURCE_TIME" | "VERIFIED_READ" | "EDGE_RECEIVE" | "UNKNOWN";
  unit: string;
  quality: "GOOD" | "UNCERTAIN" | "BAD" | "MISSING";
  value: string | null;
  businessDate: string | null;
  revision: number | null;
  finality: "PROVISIONAL" | "FINAL" | null;
}
export interface MeterBatchPayload {
  sourceNamespace: string;
  sourceEpoch: string;
  samples: (MeterSampleV2)[];
}
export interface AlarmEventPayload {
  sourceNamespace: string;
  sourceEpoch: string;
  factId: string;
  sourceSeq: string | null;
  occurredAt: string | null;
  timeBasis: "SOURCE_TIME" | "VERIFIED_READ" | "EDGE_RECEIVE" | "UNKNOWN";
  conditionKey: string;
  instanceId: string;
  eventType: "OCCURRED" | "CLEARED" | "INFORMATION";
  severity: "INFO" | "WARNING" | "CRITICAL";
  code: string;
  text: string;
}
export interface ActiveCondition {
  conditionKey: string;
  instanceId: string;
  severity: "INFO" | "WARNING" | "CRITICAL";
  code: string;
  text: string;
  occurredAt: string | null;
  timeBasis: "SOURCE_TIME" | "VERIFIED_READ" | "EDGE_RECEIVE" | "UNKNOWN";
}
export interface AlarmStatePayload {
  sourceNamespace: string;
  sourceEpoch: string;
  complete: boolean;
  scope: string;
  snapshotId: string;
  asOf: string;
  throughCursor: string | null;
  activeConditions: (ActiveCondition)[];
}
export interface DataAckPayload {
  sourceMessageId: string;
  sourcePayloadDigest: string;
  result: "STORED" | "REJECTED" | "RETRY";
  code: string;
  duplicate: boolean;
}
export interface WatchCommandPayload {
  leaseId: string;
  generation: number;
  ttlSeconds: number;
  telemetryHz: number;
  expiresAt: string;
}
export interface WatchAckPayload {
  commandId: string;
  leaseId: string;
  generation: number;
  result: "APPLIED" | "IGNORED_STALE" | "REJECTED";
  appliedAt: string;
}
export type Envelope = {
  schemaVersion: 2;
  messageId: string;
  tenantId: string;
  projectId: string;
  deviceId: string;
  runtimeInstanceId: string;
  bindingRevision: number;
  configRevision: number;
  bootId: string;
  bootSeq: number;
  sequence: number;
  sentAt: string;
  correlationId: string;
} & (
  | { kind: "BIRTH"; payload: BirthPayload }
  | { kind: "LWT"; payload: DeathPayload }
  | { kind: "DEATH"; payload: DeathPayload }
  | { kind: "HEARTBEAT"; payload: HeartbeatPayload }
  | { kind: "SNAPSHOT"; payload: SnapshotPayload }
  | { kind: "LIVE"; payload: LiveTelemetryPayload }
  | { kind: "METER"; payload: MeterBatchPayload }
  | { kind: "ALARM"; payload: AlarmEventPayload }
  | { kind: "EVENT"; payload: AlarmEventPayload }
  | { kind: "ALARM_STATE"; payload: AlarmStatePayload }
  | { kind: "DATA_ACK"; payload: DataAckPayload }
  | { kind: "WATCH_START"; payload: WatchCommandPayload }
  | { kind: "WATCH_RENEW"; payload: WatchCommandPayload }
  | { kind: "WATCH_STOP"; payload: WatchCommandPayload }
  | { kind: "WATCH_ACK"; payload: WatchAckPayload }
);
