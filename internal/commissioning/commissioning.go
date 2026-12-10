// Package commissioning implements controlled REAL runtime commissioning (R-F01 F1).
//
// Separation of responsibilities:
//   - internal/runtimeidentity continues to refuse REAL runtimes (SIMULATION / TEST only).
//   - internal/commissioning manages REAL (EDGE-*) runtime identities, binding/config revisions,
//     state transitions (DRAFT -> PREPARED -> APPROVED -> DIAGNOSTIC / PAUSED / REVOKED),
//     per-capability activation (C1..C6), and DB-backed ingest authorization.
//   - Cloud decides capabilities; an Edge agent can never self-promote to ACTIVE.
//   - Changing binding or config revision automatically downgrades ACTIVE capabilities to
//     NOT_VERIFIED in the same transaction so old approvals are never silently inherited.
package commissioning

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	contractv2 "github.com/guolichen007/crane-operations-platform/contracts/go/v2"
	"github.com/guolichen007/crane-operations-platform/internal/auditlog"
)

const (
	StateDraft      = "DRAFT"
	StatePrepared   = "PREPARED"
	StateApproved   = "APPROVED"
	StateDiagnostic = "DIAGNOSTIC"
	StatePaused     = "PAUSED"
	StateRevoked    = "REVOKED"

	CapStateNotVerified = "NOT_VERIFIED"
	CapStateDiagnostic  = "DIAGNOSTIC"
	CapStateActive      = "ACTIVE"
	CapStatePaused      = "PAUSED"

	CapC1Monitoring  = "C1:MONITORING"
	CapC2History     = "C2:HISTORY"
	CapC5Maintenance = "C5:MAINTENANCE"
	CapC6Stats       = "C6:STATS"
)

func CapC3Meter(meterCode string) string { return "C3:METER:" + meterCode }
func CapC4Alarm(scope string) string     { return "C4:ALARM:" + scope }

var (
	ErrRequest           = errors.New("invalid commissioning request")
	ErrDigestMismatch    = errors.New("commissioning state changed since approved plan; re-plan required")
	ErrNotApplicable     = errors.New("commissioning plan contains conflict or invalid entry")
	ErrActorRequired     = errors.New("explicit administrator actor required")
	ErrNotFound          = errors.New("commissioning record not found")
	ErrConflict          = errors.New("commissioning row version or authority conflict")
	ErrTransition        = errors.New("invalid commissioning state transition")
	ErrUnauthorized      = errors.New("runtime not authorized for V2 REAL ingest")
	ErrTemporarilyPaused = errors.New("runtime commissioning temporarily paused or not yet active")
	ErrForbiddenTarget   = errors.New("target database is blocked for isolated commissioning")
	idPattern            = regexp.MustCompile(`^[A-Za-z0-9_-]{1,80}$`)
	namespacePattern     = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,80}$`)
	capabilityPattern    = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,160}$`)
	sha256Pattern        = regexp.MustCompile(`^([a-f0-9]{64})?$`)
	forbiddenProdDBName  = map[string]bool{"u-dao-crane-ops": true, "crane_prod": true, "crane_production": true}

	// External revocation list (independent of PostgreSQL snapshot state, e.g. from PKI CRL / deployment manifest).
	// Prevents a pre-revoke DB backup restore from resurrecting a revoked REAL runtime identity.
	extRevokedMu  sync.RWMutex
	extRevokedIDs = map[string]string{}
)

// SetExternalRevokedRuntimes sets the out-of-band revoked runtime IDs (runtimeID -> reason)
// independent of the PostgreSQL snapshot. Passing nil/empty clears the in-process list.
func SetExternalRevokedRuntimes(revoked map[string]string) {
	extRevokedMu.Lock()
	defer extRevokedMu.Unlock()
	extRevokedIDs = make(map[string]string, len(revoked))
	for k, v := range revoked {
		extRevokedIDs[k] = v
	}
}

// IsExternallyRevoked checks whether a runtime is revoked outside the database snapshot.
func IsExternallyRevoked(runtimeID string) (string, bool) {
	extRevokedMu.RLock()
	defer extRevokedMu.RUnlock()
	reason, ok := extRevokedIDs[runtimeID]
	return reason, ok
}

// FreezeAllRealAfterRestore enforces default-closed recovery after a database restore:
// pauses all APPROVED/DIAGNOSTIC REAL runtimes and all ACTIVE capabilities so no old credential,
// instance, or permission can automatically resume formal ingestion until manually re-verified.
func FreezeAllRealAfterRestore(ctx context.Context, db *sql.DB, actor, reason, requestID string, now time.Time) (int64, error) {
	if strings.TrimSpace(actor) == "" {
		return 0, ErrActorRequired
	}
	if strings.TrimSpace(reason) == "" {
		return 0, fmt.Errorf("%w: freeze reason required", ErrRequest)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `UPDATE runtime_commissioning SET state='PAUSED', pause_reason=$1, row_version=row_version+1, updated_at=$2 WHERE state IN ('APPROVED','DIAGNOSTIC')`,
		"POST_RESTORE_FREEZE: "+strings.TrimSpace(reason), now.UTC())
	if err != nil {
		return 0, err
	}
	frozen, _ := res.RowsAffected()
	capRes, err := tx.ExecContext(ctx, `UPDATE runtime_capability_activation SET state='PAUSED', row_version=row_version+1, updated_at=$1 WHERE state='ACTIVE'`, now.UTC())
	if err != nil {
		return 0, err
	}
	frozenCaps, _ := capRes.RowsAffected()
	if err := auditlog.Write(ctx, tx, auditlog.Event{
		Actor:     strings.TrimSpace(actor),
		Action:    "real_post_restore_freeze",
		Result:    fmt.Sprintf("frozen_runtimes:%d", frozen),
		RequestID: strings.TrimSpace(requestID),
		Change: map[string]any{
			"reason":             strings.TrimSpace(reason),
			"frozenRuntimes":     frozen,
			"frozenCapabilities": frozenCaps,
		},
	}); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return frozen, nil
}

type Entry struct {
	RuntimeDeviceId   string `json:"runtimeDeviceId" yaml:"runtimeDeviceId"`
	ProjectId         string `json:"projectId" yaml:"projectId"`
	AssetDeviceId     string `json:"assetDeviceId" yaml:"assetDeviceId"`
	RuntimeInstanceId string `json:"runtimeInstanceId" yaml:"runtimeInstanceId"`
	SourceNamespace   string `json:"sourceNamespace" yaml:"sourceNamespace"`
	ProtocolVersion   int    `json:"protocolVersion" yaml:"protocolVersion"`
	ConfigSHA256      string `json:"configSha256,omitempty" yaml:"configSha256,omitempty"`
	SyntheticFixture  bool   `json:"syntheticFixture" yaml:"syntheticFixture"`
}

type Request struct {
	TenantId string  `json:"tenantId" yaml:"tenantId"`
	Entries  []Entry `json:"entries" yaml:"entries"`
}

type Target struct {
	Database      string `json:"database"`
	Role          string `json:"role"`
	DatabaseOID   int64  `json:"databaseOid"`
	SchemaVersion int64  `json:"schemaVersion"`
}

type PlanItem struct {
	Entry
	Status string `json:"status"` // NEW | EXISTING | CONFLICT | INVALID
	Reason string `json:"reason,omitempty"`
}

type Plan struct {
	Target   Target     `json:"target"`
	TenantId string     `json:"tenantId"`
	Items    []PlanItem `json:"items"`
	Digest   string     `json:"digest"`
}

type ApplyRecord struct {
	Target    Target   `json:"target"`
	RequestID string   `json:"requestId"`
	Actor     string   `json:"actor"`
	Digest    string   `json:"approvedDigest"`
	Created   []string `json:"created"`
	Existing  []string `json:"existing"`
	Result    string   `json:"result"`
}

type CapabilityView struct {
	RuntimeID       string     `json:"runtimeId"`
	CapabilityKey   string     `json:"capabilityKey"`
	State           string     `json:"state"`
	BindingRevision int64      `json:"bindingRevision"`
	ConfigRevision  int64      `json:"configRevision"`
	EffectiveFrom   *time.Time `json:"effectiveFrom"`
	EvidenceRef     string     `json:"evidenceRef"`
	DecidedBy       *string    `json:"decidedBy"`
	DecidedAt       *time.Time `json:"decidedAt"`
	RowVersion      int64      `json:"rowVersion"`
	UpdatedAt       time.Time  `json:"updatedAt"`
}

type CommissioningView struct {
	RuntimeID         string           `json:"runtimeId"`
	AssetID           string           `json:"assetId"`
	ProjectID         string           `json:"projectId"`
	State             string           `json:"state"`
	ProtocolVersion   int              `json:"protocolVersion"`
	RuntimeInstanceID string           `json:"runtimeInstanceId"`
	SourceNamespace   string           `json:"sourceNamespace"`
	BindingRevision   int64            `json:"bindingRevision"`
	ConfigRevision    int64            `json:"configRevision"`
	ConfigSHA256      string           `json:"configSha256"`
	SyntheticFixture  bool             `json:"syntheticFixture"`
	ApprovedBy        *string          `json:"approvedBy"`
	ApprovedAt        *time.Time       `json:"approvedAt"`
	EvidenceRef       string           `json:"evidenceRef"`
	PauseReason       string           `json:"pauseReason"`
	RowVersion        int64            `json:"rowVersion"`
	UpdatedAt         time.Time        `json:"updatedAt"`
	Capabilities      []CapabilityView `json:"capabilities"`
}

type AuthContext struct {
	RuntimeID         string
	AssetID           string
	ProjectID         string
	TenantID          string
	State             string
	RuntimeInstanceID string
	SourceNamespace   string
	BindingRevision   int64
	ConfigRevision    int64
	SyntheticFixture  bool
	Capabilities      map[string]CapabilityView
}

// IsAuthorizationDenial returns true when err represents an explicit business/commissioning refusal
// rather than an infrastructure/database error (R03).
func IsAuthorizationDenial(err error) bool {
	return errors.Is(err, ErrUnauthorized) || errors.Is(err, ErrTemporarilyPaused)
}

// IsTransientPause returns true when the runtime is in a recoverable paused/pre-active state
// where reliable facts should be retried later rather than permanently dropped as REJECTED (R03).
func IsTransientPause(err error) bool {
	return errors.Is(err, ErrTemporarilyPaused)
}

func (a AuthContext) HasActiveCapability(key string) bool {
	c, ok := a.Capabilities[key]
	if !ok {
		return false
	}
	return c.State == CapStateActive && c.BindingRevision == a.BindingRevision && c.ConfigRevision == a.ConfigRevision
}

// HasActiveCapabilityAt enforces BOTH active state/revisions AND the capability effective_from
// activation boundary so pre-activation diagnostic facts cannot silently enter formal ledgers (R04).
func (a AuthContext) HasActiveCapabilityAt(key string, factTime *time.Time) (bool, string) {
	c, ok := a.Capabilities[key]
	if !ok {
		return false, "CAPABILITY_NOT_CONFIGURED"
	}
	if c.State != CapStateActive {
		if c.State == CapStatePaused {
			return false, "CAPABILITY_PAUSED"
		}
		return false, "CAPABILITY_NOT_ACTIVE"
	}
	if c.BindingRevision != a.BindingRevision || c.ConfigRevision != a.ConfigRevision {
		return false, "CAPABILITY_REVISION_MISMATCH"
	}
	if c.EffectiveFrom != nil {
		if factTime == nil {
			return false, "FACT_TIME_UNKNOWN_FOR_EFFECTIVE_FROM"
		}
		if factTime.UTC().Before(c.EffectiveFrom.UTC()) {
			return false, "BEFORE_CAPABILITY_EFFECTIVE_FROM"
		}
	}
	return true, ""
}

func (a AuthContext) HasDiagnosticOrActive(key string) bool {
	c, ok := a.Capabilities[key]
	if !ok {
		return false
	}
	return (c.State == CapStateDiagnostic || c.State == CapStateActive) && c.BindingRevision == a.BindingRevision && c.ConfigRevision == a.ConfigRevision
}

// ValidateRequest enforces strict REAL runtime commissioning request rules.
func ValidateRequest(r Request) error {
	if !idPattern.MatchString(r.TenantId) {
		return fmt.Errorf("%w: tenantId", ErrRequest)
	}
	if len(r.Entries) < 1 || len(r.Entries) > 20 {
		return fmt.Errorf("%w: 1..20 entries", ErrRequest)
	}
	seenRuntime := map[string]bool{}
	seenAssetNS := map[string]bool{}
	for i, e := range r.Entries {
		if !idPattern.MatchString(e.RuntimeDeviceId) || !strings.HasPrefix(e.RuntimeDeviceId, "EDGE-") {
			return fmt.Errorf("%w: entry %d runtimeDeviceId must start with EDGE-", ErrRequest, i+1)
		}
		if e.RuntimeDeviceId == "cloud-api" || e.RuntimeDeviceId == "mosquitto" || seenRuntime[e.RuntimeDeviceId] {
			return fmt.Errorf("%w: entry %d reserved or duplicate runtimeDeviceId", ErrRequest, i+1)
		}
		seenRuntime[e.RuntimeDeviceId] = true
		if !idPattern.MatchString(e.ProjectId) || !idPattern.MatchString(e.AssetDeviceId) || !idPattern.MatchString(e.RuntimeInstanceId) {
			return fmt.Errorf("%w: entry %d invalid project/asset/instance identifier", ErrRequest, i+1)
		}
		if !namespacePattern.MatchString(e.SourceNamespace) {
			return fmt.Errorf("%w: entry %d invalid sourceNamespace", ErrRequest, i+1)
		}
		if e.ProtocolVersion != 2 {
			return fmt.Errorf("%w: entry %d protocolVersion must be 2", ErrRequest, i+1)
		}
		if !sha256Pattern.MatchString(e.ConfigSHA256) {
			return fmt.Errorf("%w: entry %d invalid configSha256", ErrRequest, i+1)
		}
		key := e.AssetDeviceId + "|" + e.SourceNamespace
		if seenAssetNS[key] {
			return fmt.Errorf("%w: duplicate (asset, sourceNamespace) in request", ErrRequest)
		}
		seenAssetNS[key] = true
	}
	return nil
}

type queryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func readTarget(ctx context.Context, q queryer) (Target, error) {
	var t Target
	err := q.QueryRowContext(ctx, `SELECT current_database(), current_user, (SELECT oid::bigint FROM pg_database WHERE datname=current_database()), COALESCE((SELECT max(version_id) FROM goose_db_version WHERE is_applied),0)`).
		Scan(&t.Database, &t.Role, &t.DatabaseOID, &t.SchemaVersion)
	return t, err
}

func assertTargetSafe(t Target) error {
	if forbiddenProdDBName[strings.ToLower(t.Database)] {
		return fmt.Errorf("%w: %s", ErrForbiddenTarget, t.Database)
	}
	return nil
}

func classify(ctx context.Context, q queryer, r Request) (Plan, error) {
	t, err := readTarget(ctx, q)
	if err != nil {
		return Plan{}, err
	}
	if err := assertTargetSafe(t); err != nil {
		return Plan{}, err
	}
	p := Plan{Target: t, TenantId: r.TenantId, Items: []PlanItem{}}
	entries := append([]Entry(nil), r.Entries...)
	sort.Slice(entries, func(i, j int) bool { return entries[i].RuntimeDeviceId < entries[j].RuntimeDeviceId })
	for _, e := range entries {
		status, reason, err := classifyEntry(ctx, q, r.TenantId, e)
		if err != nil {
			return Plan{}, err
		}
		p.Items = append(p.Items, PlanItem{Entry: e, Status: status, Reason: reason})
	}
	b, err := json.Marshal(struct {
		Target   Target     `json:"target"`
		TenantId string     `json:"tenantId"`
		Items    []PlanItem `json:"items"`
	}{p.Target, p.TenantId, p.Items})
	if err != nil {
		return Plan{}, err
	}
	sum := sha256.Sum256(b)
	p.Digest = hex.EncodeToString(sum[:])
	return p, nil
}

func classifyEntry(ctx context.Context, q queryer, tenant string, e Entry) (string, string, error) {
	var projectTenant string
	err := q.QueryRowContext(ctx, `SELECT tenant_id FROM projects WHERE id=$1`, e.ProjectId).Scan(&projectTenant)
	if errors.Is(err, sql.ErrNoRows) {
		return "INVALID", "project does not exist", nil
	}
	if err != nil {
		return "", "", err
	}
	if projectTenant != tenant {
		return "INVALID", "project belongs to another tenant", nil
	}
	var assetProject, assetStatus string
	err = q.QueryRowContext(ctx, `SELECT project_id, asset_status FROM asset_devices WHERE id=$1`, e.AssetDeviceId).Scan(&assetProject, &assetStatus)
	if errors.Is(err, sql.ErrNoRows) {
		return "INVALID", "asset does not exist", nil
	}
	if err != nil {
		return "", "", err
	}
	if assetProject != e.ProjectId {
		return "INVALID", "asset belongs to another project", nil
	}
	var curProject, curSource string
	var curAsset sql.NullString
	err = q.QueryRowContext(ctx, `SELECT project_id, source_mode, asset_device_id FROM devices WHERE id=$1`, e.RuntimeDeviceId).Scan(&curProject, &curSource, &curAsset)
	devExists := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", "", err
	}
	if devExists {
		if curProject != e.ProjectId || curSource != "REAL" || !curAsset.Valid || curAsset.String != e.AssetDeviceId {
			return "CONFLICT", "runtime id already registered with different project, asset or sourceMode (SIM/TEST can never become REAL)", nil
		}
	} else {
		if assetStatus == "RETIRED" {
			return "INVALID", "asset is RETIRED", nil
		}
		var other string
		err = q.QueryRowContext(ctx, `SELECT id FROM devices WHERE asset_device_id=$1 AND source_mode='REAL'`, e.AssetDeviceId).Scan(&other)
		if err == nil {
			return "CONFLICT", "asset already has a REAL runtime (" + other + "); hardware swap must bump runtimeInstanceId/bindingRevision instead of adding a second REAL identity", nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return "", "", err
		}
	}
	var cAsset, cProject, cNS, cInst string
	err = q.QueryRowContext(ctx, `SELECT asset_id, project_id, source_namespace, runtime_instance_id FROM runtime_commissioning WHERE runtime_id=$1`, e.RuntimeDeviceId).
		Scan(&cAsset, &cProject, &cNS, &cInst)
	if err == nil {
		if cAsset == e.AssetDeviceId && cProject == e.ProjectId && cNS == e.SourceNamespace && cInst == e.RuntimeInstanceId {
			return "EXISTING", "", nil
		}
		return "CONFLICT", "commissioning record exists with different asset/project/namespace/instance", nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", "", err
	}
	return "NEW", "", nil
}

// PlanRegistration produces a read-only digest-bound commissioning plan.
func PlanRegistration(ctx context.Context, db *sql.DB, r Request) (Plan, error) {
	if err := ValidateRequest(r); err != nil {
		return Plan{}, err
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return Plan{}, err
	}
	defer tx.Rollback()
	return classify(ctx, tx, r)
}

// Apply creates DRAFT REAL runtime identities & commissioning records under advisory + asset locks.
func Apply(ctx context.Context, db *sql.DB, r Request, approvedDigest, actor, requestID string) (ApplyRecord, error) {
	if strings.TrimSpace(actor) == "" {
		return ApplyRecord{}, ErrActorRequired
	}
	if err := ValidateRequest(r); err != nil {
		return ApplyRecord{}, err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return ApplyRecord{}, err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(7160003)`); err != nil {
		return ApplyRecord{}, err
	}
	assets := make([]string, 0, len(r.Entries))
	for _, e := range r.Entries {
		assets = append(assets, e.AssetDeviceId)
	}
	sort.Strings(assets)
	for i, id := range assets {
		if i > 0 && assets[i-1] == id {
			continue
		}
		var locked string
		err := tx.QueryRowContext(ctx, `SELECT id FROM asset_devices WHERE id=$1 FOR UPDATE`, id).Scan(&locked)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return ApplyRecord{}, err
		}
	}
	plan, err := classify(ctx, tx, r)
	if err != nil {
		return ApplyRecord{}, err
	}
	if approvedDigest != plan.Digest {
		return ApplyRecord{}, ErrDigestMismatch
	}
	for _, it := range plan.Items {
		if it.Status == "CONFLICT" || it.Status == "INVALID" {
			return ApplyRecord{}, fmt.Errorf("%w: %s (%s)", ErrNotApplicable, it.RuntimeDeviceId, it.Reason)
		}
	}
	rec := ApplyRecord{Target: plan.Target, RequestID: requestID, Actor: actor, Digest: approvedDigest, Created: []string{}, Existing: []string{}, Result: "noop"}
	for _, it := range plan.Items {
		if it.Status == "EXISTING" {
			rec.Existing = append(rec.Existing, it.RuntimeDeviceId)
			continue
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO devices(id, project_id, source_mode, asset_device_id) VALUES($1,$2,'REAL',$3) ON CONFLICT (id) DO NOTHING`,
			it.RuntimeDeviceId, it.ProjectId, it.AssetDeviceId); err != nil {
			return ApplyRecord{}, err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO runtime_commissioning(runtime_id, asset_id, project_id, state, protocol_version, runtime_instance_id, source_namespace, binding_revision, config_revision, config_sha256, synthetic_fixture)
VALUES($1,$2,$3,'DRAFT',$4,$5,$6,1,1,$7,$8)`,
			it.RuntimeDeviceId, it.AssetDeviceId, it.ProjectId, it.ProtocolVersion, it.RuntimeInstanceId, it.SourceNamespace, it.ConfigSHA256, it.SyntheticFixture); err != nil {
			return ApplyRecord{}, err
		}
		if err := recordRevision(ctx, tx, it.ProjectId, it.AssetDeviceId, it.RuntimeDeviceId, 1, actor, requestID, "commissioning_draft_created", map[string]any{
			"state": StateDraft, "runtimeInstanceId": it.RuntimeInstanceId, "sourceNamespace": it.SourceNamespace, "bindingRevision": 1, "configRevision": 1, "syntheticFixture": it.SyntheticFixture,
		}); err != nil {
			return ApplyRecord{}, err
		}
		if err := auditlog.Write(ctx, tx, auditlog.Event{
			Actor: actor, Project: it.ProjectId, Device: it.RuntimeDeviceId, Action: "real_commissioning_created", Result: "success:DRAFT", RequestID: requestID,
			Change: map[string]any{"assetId": it.AssetDeviceId, "runtimeInstanceId": it.RuntimeInstanceId, "syntheticFixture": it.SyntheticFixture},
		}); err != nil {
			return ApplyRecord{}, err
		}
		rec.Created = append(rec.Created, it.RuntimeDeviceId)
		rec.Result = "success"
	}
	if err := tx.Commit(); err != nil {
		return ApplyRecord{}, err
	}
	return rec, nil
}

var allowedStateTransitions = map[string][]string{
	StateDraft:      {StatePrepared, StateRevoked},
	StatePrepared:   {StateApproved, StatePaused, StateRevoked},
	StateApproved:   {StateDiagnostic, StatePaused, StateRevoked},
	StateDiagnostic: {StatePaused, StateRevoked},
	StatePaused:     {StatePrepared, StateApproved, StateDiagnostic, StateRevoked},
}

func validStateTransition(from, to string) bool {
	for _, v := range allowedStateTransitions[from] {
		if v == to {
			return true
		}
	}
	return false
}

type TransitionInput struct {
	ToState     string `json:"toState"`
	EvidenceRef string `json:"evidenceRef"`
	Reason      string `json:"reason"`
}

// TransitionState moves a REAL runtime commissioning record through its reviewed lifecycle.
func TransitionState(ctx context.Context, db *sql.DB, runtimeID string, expectedRowVersion int64, in TransitionInput, actor, requestID string, now time.Time) (CommissioningView, error) {
	if strings.TrimSpace(actor) == "" {
		return CommissioningView{}, ErrActorRequired
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return CommissioningView{}, err
	}
	defer tx.Rollback()
	var assetID, projectID, curState, instID, ns, curEvidence, curPause string
	var bindRev, cfgRev, rowVer int64
	var approvedBy sql.NullString
	var approvedAt sql.NullTime
	err = tx.QueryRowContext(ctx, `SELECT asset_id, project_id, state, runtime_instance_id, source_namespace, binding_revision, config_revision, row_version, approved_by, approved_at, evidence_ref, pause_reason
FROM runtime_commissioning WHERE runtime_id=$1 FOR UPDATE`, runtimeID).
		Scan(&assetID, &projectID, &curState, &instID, &ns, &bindRev, &cfgRev, &rowVer, &approvedBy, &approvedAt, &curEvidence, &curPause)
	if errors.Is(err, sql.ErrNoRows) {
		return CommissioningView{}, ErrNotFound
	}
	if err != nil {
		return CommissioningView{}, err
	}
	if expectedRowVersion > 0 && rowVer != expectedRowVersion {
		return CommissioningView{}, fmt.Errorf("%w: expected row_version %d, got %d", ErrConflict, expectedRowVersion, rowVer)
	}
	if !validStateTransition(curState, in.ToState) {
		return CommissioningView{}, fmt.Errorf("%w: %s -> %s", ErrTransition, curState, in.ToState)
	}
	if in.ToState == StateApproved && strings.TrimSpace(in.EvidenceRef) == "" {
		return CommissioningView{}, fmt.Errorf("%w: evidenceRef required to APPROVE", ErrRequest)
	}
	if (in.ToState == StatePaused || in.ToState == StateRevoked) && strings.TrimSpace(in.Reason) == "" {
		return CommissioningView{}, fmt.Errorf("%w: reason required for %s", ErrRequest, in.ToState)
	}
	if in.ToState == StateDiagnostic && (!approvedBy.Valid || !approvedAt.Valid) {
		return CommissioningView{}, fmt.Errorf("%w: runtime must be APPROVED before entering DIAGNOSTIC", ErrTransition)
	}
	newApprovedBy := approvedBy
	newApprovedAt := approvedAt
	if in.ToState == StateApproved {
		newApprovedBy = sql.NullString{String: actor, Valid: true}
		newApprovedAt = sql.NullTime{Time: now.UTC(), Valid: true}
	}
	newEvidence := curEvidence
	if strings.TrimSpace(in.EvidenceRef) != "" {
		newEvidence = strings.TrimSpace(in.EvidenceRef)
	}
	newPause := curPause
	if in.ToState == StatePaused || in.ToState == StateRevoked {
		newPause = strings.TrimSpace(in.Reason)
	} else if in.ToState == StateDiagnostic || in.ToState == StateApproved {
		newPause = ""
	}
	newRowVer := rowVer + 1
	if _, err := tx.ExecContext(ctx, `UPDATE runtime_commissioning SET state=$2, approved_by=$3, approved_at=$4, evidence_ref=$5, pause_reason=$6, row_version=$7, updated_at=$8 WHERE runtime_id=$1`,
		runtimeID, in.ToState, newApprovedBy, newApprovedAt, newEvidence, newPause, newRowVer, now.UTC()); err != nil {
		return CommissioningView{}, fmt.Errorf("%w: %v", ErrConflict, err)
	}
	if err := recordRevision(ctx, tx, projectID, assetID, runtimeID, newRowVer, actor, requestID, "state:"+curState+"->"+in.ToState, map[string]any{
		"from": curState, "to": in.ToState, "evidenceRef": newEvidence, "reason": in.Reason, "bindingRevision": bindRev, "configRevision": cfgRev,
	}); err != nil {
		return CommissioningView{}, err
	}
	if err := auditlog.Write(ctx, tx, auditlog.Event{
		Actor: actor, Project: projectID, Device: runtimeID, Action: "real_commissioning_transition", Result: curState + ":" + in.ToState, RequestID: requestID,
		Change: map[string]any{"assetId": assetID, "evidenceRef": newEvidence, "reason": in.Reason},
	}); err != nil {
		return CommissioningView{}, err
	}
	if err := tx.Commit(); err != nil {
		return CommissioningView{}, err
	}
	return GetByRuntime(ctx, db, runtimeID)
}

type RevisionBumpInput struct {
	NewRuntimeInstanceID string `json:"newRuntimeInstanceId"` // optional; if set, increments bindingRevision
	NewConfigSHA256      string `json:"newConfigSha256"`      // optional; if set, increments configRevision
	Reason               string `json:"reason"`
}

// BumpRevision advances bindingRevision and/or configRevision and downgrades all ACTIVE capabilities
// to NOT_VERIFIED in the same transaction so configuration changes never inherit stale approvals.
func BumpRevision(ctx context.Context, db *sql.DB, runtimeID string, expectedRowVersion int64, in RevisionBumpInput, actor, requestID string, now time.Time) (CommissioningView, error) {
	if strings.TrimSpace(actor) == "" {
		return CommissioningView{}, ErrActorRequired
	}
	if strings.TrimSpace(in.Reason) == "" {
		return CommissioningView{}, fmt.Errorf("%w: reason required", ErrRequest)
	}
	if in.NewRuntimeInstanceID == "" && in.NewConfigSHA256 == "" {
		return CommissioningView{}, fmt.Errorf("%w: at least one of newRuntimeInstanceId or newConfigSha256 required", ErrRequest)
	}
	if in.NewRuntimeInstanceID != "" && !idPattern.MatchString(in.NewRuntimeInstanceID) {
		return CommissioningView{}, fmt.Errorf("%w: invalid newRuntimeInstanceId", ErrRequest)
	}
	if !sha256Pattern.MatchString(in.NewConfigSHA256) {
		return CommissioningView{}, fmt.Errorf("%w: invalid newConfigSha256", ErrRequest)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return CommissioningView{}, err
	}
	defer tx.Rollback()
	var assetID, projectID, curState, curInst, curSHA string
	var bindRev, cfgRev, rowVer int64
	err = tx.QueryRowContext(ctx, `SELECT asset_id, project_id, state, runtime_instance_id, config_sha256, binding_revision, config_revision, row_version FROM runtime_commissioning WHERE runtime_id=$1 FOR UPDATE`, runtimeID).
		Scan(&assetID, &projectID, &curState, &curInst, &curSHA, &bindRev, &cfgRev, &rowVer)
	if errors.Is(err, sql.ErrNoRows) {
		return CommissioningView{}, ErrNotFound
	}
	if err != nil {
		return CommissioningView{}, err
	}
	if curState == StateRevoked {
		return CommissioningView{}, fmt.Errorf("%w: revoked runtime cannot be re-revised", ErrTransition)
	}
	if expectedRowVersion > 0 && rowVer != expectedRowVersion {
		return CommissioningView{}, fmt.Errorf("%w: expected row_version %d, got %d", ErrConflict, expectedRowVersion, rowVer)
	}
	nextInst, nextBind := curInst, bindRev
	if in.NewRuntimeInstanceID != "" && in.NewRuntimeInstanceID != curInst {
		nextInst = in.NewRuntimeInstanceID
		nextBind++
	}
	nextSHA, nextCfg := curSHA, cfgRev
	if in.NewConfigSHA256 != "" {
		nextSHA = in.NewConfigSHA256
		nextCfg++
	}
	nextRowVer := rowVer + 1
	if _, err := tx.ExecContext(ctx, `UPDATE runtime_commissioning SET runtime_instance_id=$2, binding_revision=$3, config_revision=$4, config_sha256=$5, row_version=$6, updated_at=$7 WHERE runtime_id=$1`,
		runtimeID, nextInst, nextBind, nextCfg, nextSHA, nextRowVer, now.UTC()); err != nil {
		return CommissioningView{}, err
	}
	// Downgrade any ACTIVE capabilities so they must be explicitly re-verified under the new revision.
	res, err := tx.ExecContext(ctx, `UPDATE runtime_capability_activation SET state='NOT_VERIFIED', row_version=row_version+1, updated_at=$2 WHERE runtime_id=$1 AND state='ACTIVE'`, runtimeID, now.UTC())
	if err != nil {
		return CommissioningView{}, err
	}
	downgraded, _ := res.RowsAffected()
	if err := recordRevision(ctx, tx, projectID, assetID, runtimeID, nextRowVer, actor, requestID, "revision_bump:"+in.Reason, map[string]any{
		"prevInstance": curInst, "nextInstance": nextInst, "prevBindingRevision": bindRev, "nextBindingRevision": nextBind,
		"prevConfigRevision": cfgRev, "nextConfigRevision": nextCfg, "downgradedCapabilities": downgraded,
	}); err != nil {
		return CommissioningView{}, err
	}
	if err := auditlog.Write(ctx, tx, auditlog.Event{
		Actor: actor, Project: projectID, Device: runtimeID, Action: "real_commissioning_revision_bumped", Result: "success", RequestID: requestID,
		Change: map[string]any{"bindingRevision": nextBind, "configRevision": nextCfg, "downgradedCapabilities": downgraded, "reason": in.Reason},
	}); err != nil {
		return CommissioningView{}, err
	}
	if err := tx.Commit(); err != nil {
		return CommissioningView{}, err
	}
	return GetByRuntime(ctx, db, runtimeID)
}

type CapabilityInput struct {
	CapabilityKey string `json:"capabilityKey"`
	State         string `json:"state"` // NOT_VERIFIED | DIAGNOSTIC | ACTIVE | PAUSED
	EvidenceRef   string `json:"evidenceRef"`
}

// SetCapability sets a single capability's activation state bound to the runtime's current revisions.
func SetCapability(ctx context.Context, db *sql.DB, runtimeID string, expectedCapRowVersion int64, in CapabilityInput, actor, requestID string, now time.Time) (CapabilityView, error) {
	if strings.TrimSpace(actor) == "" {
		return CapabilityView{}, ErrActorRequired
	}
	if !capabilityPattern.MatchString(in.CapabilityKey) {
		return CapabilityView{}, fmt.Errorf("%w: invalid capabilityKey", ErrRequest)
	}
	switch in.State {
	case CapStateNotVerified, CapStateDiagnostic, CapStateActive, CapStatePaused:
	default:
		return CapabilityView{}, fmt.Errorf("%w: invalid capability state", ErrRequest)
	}
	if in.State == CapStateActive && strings.TrimSpace(in.EvidenceRef) == "" {
		return CapabilityView{}, fmt.Errorf("%w: evidenceRef required to activate capability", ErrRequest)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return CapabilityView{}, err
	}
	defer tx.Rollback()
	var projectID, assetID, commState string
	var bindRev, cfgRev int64
	err = tx.QueryRowContext(ctx, `SELECT project_id, asset_id, state, binding_revision, config_revision FROM runtime_commissioning WHERE runtime_id=$1 FOR SHARE`, runtimeID).
		Scan(&projectID, &assetID, &commState, &bindRev, &cfgRev)
	if errors.Is(err, sql.ErrNoRows) {
		return CapabilityView{}, ErrNotFound
	}
	if err != nil {
		return CapabilityView{}, err
	}
	if in.State == CapStateActive && commState != StateApproved && commState != StateDiagnostic {
		return CapabilityView{}, fmt.Errorf("%w: runtime must be APPROVED or DIAGNOSTIC to activate capability", ErrTransition)
	}
	var curRowVer int64
	err = tx.QueryRowContext(ctx, `SELECT row_version FROM runtime_capability_activation WHERE runtime_id=$1 AND capability_key=$2 FOR UPDATE`, runtimeID, in.CapabilityKey).Scan(&curRowVer)
	exists := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return CapabilityView{}, err
	}
	if exists && expectedCapRowVersion > 0 && curRowVer != expectedCapRowVersion {
		return CapabilityView{}, fmt.Errorf("%w: capability row_version mismatch", ErrConflict)
	}
	if !exists && expectedCapRowVersion > 0 {
		return CapabilityView{}, fmt.Errorf("%w: capability does not exist yet", ErrConflict)
	}
	var effectiveFrom sql.NullTime
	if in.State == CapStateActive {
		effectiveFrom = sql.NullTime{Time: now.UTC(), Valid: true}
	}
	if exists {
		if _, err := tx.ExecContext(ctx, `UPDATE runtime_capability_activation SET state=$3, binding_revision=$4, config_revision=$5, effective_from=CASE WHEN binding_revision=$4 AND config_revision=$5 AND effective_from IS NOT NULL THEN effective_from ELSE COALESCE($6, effective_from) END, evidence_ref=$7, decided_by=$8, decided_at=$9, row_version=row_version+1, updated_at=$9 WHERE runtime_id=$1 AND capability_key=$2`,
			runtimeID, in.CapabilityKey, in.State, bindRev, cfgRev, effectiveFrom, strings.TrimSpace(in.EvidenceRef), actor, now.UTC()); err != nil {
			return CapabilityView{}, err
		}
	} else {
		if _, err := tx.ExecContext(ctx, `INSERT INTO runtime_capability_activation(runtime_id, capability_key, state, binding_revision, config_revision, effective_from, evidence_ref, decided_by, decided_at, row_version, updated_at)
VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,1,$9)`,
			runtimeID, in.CapabilityKey, in.State, bindRev, cfgRev, effectiveFrom, strings.TrimSpace(in.EvidenceRef), actor, now.UTC()); err != nil {
			return CapabilityView{}, err
		}
	}
	if err := auditlog.Write(ctx, tx, auditlog.Event{
		Actor: actor, Project: projectID, Device: runtimeID, Action: "real_capability_updated", Result: in.CapabilityKey + ":" + in.State, RequestID: requestID,
		Change: map[string]any{"assetId": assetID, "capabilityKey": in.CapabilityKey, "state": in.State, "bindingRevision": bindRev, "configRevision": cfgRev, "evidenceRef": strings.TrimSpace(in.EvidenceRef)},
	}); err != nil {
		return CapabilityView{}, err
	}
	if err := tx.Commit(); err != nil {
		return CapabilityView{}, err
	}
	caps, err := listCapabilities(ctx, db, runtimeID)
	if err != nil {
		return CapabilityView{}, err
	}
	for _, c := range caps {
		if c.CapabilityKey == in.CapabilityKey {
			return c, nil
		}
	}
	return CapabilityView{}, ErrNotFound
}

// AuthorizeIngest validates a V2 REAL message directly against PostgreSQL commissioning state
// with FOR SHARE locking in deterministic order (runtime_commissioning -> runtime_capability_activation)
// so concurrent PAUSE/REVOKE commits linearize cleanly against ingest transactions (R03, R04).
func AuthorizeIngest(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, env contractv2.Envelope) (AuthContext, error) {
	if reason, revoked := IsExternallyRevoked(env.DeviceId); revoked {
		return AuthContext{}, fmt.Errorf("%w: externally revoked (%s)", ErrUnauthorized, reason)
	}
	var auth AuthContext
	var devProject, devSource, projectTenant string
	var devAsset sql.NullString
	var proto int
	err := q.QueryRowContext(ctx, `SELECT d.project_id, d.source_mode, d.asset_device_id, p.tenant_id,
rc.state, rc.protocol_version, rc.runtime_instance_id, rc.source_namespace, rc.binding_revision, rc.config_revision, rc.synthetic_fixture
FROM devices d
JOIN projects p ON p.id = d.project_id
JOIN runtime_commissioning rc ON rc.runtime_id = d.id
WHERE d.id = $1
FOR SHARE OF rc`, env.DeviceId).Scan(
		&devProject, &devSource, &devAsset, &projectTenant,
		&auth.State, &proto, &auth.RuntimeInstanceID, &auth.SourceNamespace, &auth.BindingRevision, &auth.ConfigRevision, &auth.SyntheticFixture,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return AuthContext{}, fmt.Errorf("%w: runtime not commissioned", ErrUnauthorized)
	}
	if err != nil {
		return AuthContext{}, err
	}
	if devSource != "REAL" || !devAsset.Valid {
		return AuthContext{}, fmt.Errorf("%w: runtime is not a bound REAL device", ErrUnauthorized)
	}
	if projectTenant != env.TenantId || devProject != env.ProjectId {
		return AuthContext{}, fmt.Errorf("%w: tenant/project scope mismatch", ErrUnauthorized)
	}
	if proto != 2 || env.SchemaVersion != 2 {
		return AuthContext{}, fmt.Errorf("%w: protocol version mismatch", ErrUnauthorized)
	}
	if auth.State == StatePaused {
		return AuthContext{}, fmt.Errorf("%w (%w): commissioning state is %s", ErrUnauthorized, ErrTemporarilyPaused, auth.State)
	}
	if auth.State != StateApproved && auth.State != StateDiagnostic {
		return AuthContext{}, fmt.Errorf("%w: commissioning state is %s", ErrUnauthorized, auth.State)
	}
	if env.RuntimeInstanceId != auth.RuntimeInstanceID {
		return AuthContext{}, fmt.Errorf("%w: runtimeInstanceId mismatch", ErrUnauthorized)
	}
	if env.BindingRevision != auth.BindingRevision {
		return AuthContext{}, fmt.Errorf("%w: bindingRevision mismatch", ErrUnauthorized)
	}
	if env.ConfigRevision != auth.ConfigRevision {
		return AuthContext{}, fmt.Errorf("%w: configRevision mismatch", ErrUnauthorized)
	}
	auth.RuntimeID = env.DeviceId
	auth.AssetID = devAsset.String
	auth.ProjectID = devProject
	auth.TenantID = projectTenant
	caps, err := listCapabilitiesForShare(ctx, q, env.DeviceId)
	if err != nil {
		return AuthContext{}, err
	}
	auth.Capabilities = make(map[string]CapabilityView, len(caps))
	for _, c := range caps {
		auth.Capabilities[c.CapabilityKey] = c
	}
	return auth, nil
}

func listCapabilitiesForShare(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, runtimeID string) ([]CapabilityView, error) {
	rows, err := q.QueryContext(ctx, `SELECT runtime_id, capability_key, state, binding_revision, config_revision, effective_from, evidence_ref, decided_by, decided_at, row_version, updated_at
FROM runtime_capability_activation WHERE runtime_id=$1 ORDER BY capability_key FOR SHARE`, runtimeID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []CapabilityView{}
	for rows.Next() {
		var c CapabilityView
		if err := rows.Scan(&c.RuntimeID, &c.CapabilityKey, &c.State, &c.BindingRevision, &c.ConfigRevision, &c.EffectiveFrom, &c.EvidenceRef, &c.DecidedBy, &c.DecidedAt, &c.RowVersion, &c.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func GetByRuntime(ctx context.Context, db *sql.DB, runtimeID string) (CommissioningView, error) {
	var v CommissioningView
	err := db.QueryRowContext(ctx, `SELECT runtime_id, asset_id, project_id, state, protocol_version, runtime_instance_id, source_namespace, binding_revision, config_revision, config_sha256, synthetic_fixture, approved_by, approved_at, evidence_ref, pause_reason, row_version, updated_at
FROM runtime_commissioning WHERE runtime_id=$1`, runtimeID).Scan(
		&v.RuntimeID, &v.AssetID, &v.ProjectID, &v.State, &v.ProtocolVersion, &v.RuntimeInstanceID, &v.SourceNamespace, &v.BindingRevision, &v.ConfigRevision, &v.ConfigSHA256, &v.SyntheticFixture, &v.ApprovedBy, &v.ApprovedAt, &v.EvidenceRef, &v.PauseReason, &v.RowVersion, &v.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return CommissioningView{}, ErrNotFound
	}
	if err != nil {
		return CommissioningView{}, err
	}
	caps, err := listCapabilities(ctx, db, runtimeID)
	if err != nil {
		return CommissioningView{}, err
	}
	v.Capabilities = caps
	return v, nil
}

// GetByAsset lists commissioning records (typically 0 or 1) for a business asset.
func GetByAsset(ctx context.Context, db *sql.DB, assetID string) ([]CommissioningView, error) {
	rows, err := db.QueryContext(ctx, `SELECT runtime_id FROM runtime_commissioning WHERE asset_id=$1 ORDER BY updated_at DESC`, assetID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]CommissioningView, 0, len(ids))
	for _, id := range ids {
		v, err := GetByRuntime(ctx, db, id)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}

func listCapabilities(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, runtimeID string) ([]CapabilityView, error) {
	rows, err := q.QueryContext(ctx, `SELECT runtime_id, capability_key, state, binding_revision, config_revision, effective_from, evidence_ref, decided_by, decided_at, row_version, updated_at
FROM runtime_capability_activation WHERE runtime_id=$1 ORDER BY capability_key`, runtimeID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []CapabilityView{}
	for rows.Next() {
		var c CapabilityView
		if err := rows.Scan(&c.RuntimeID, &c.CapabilityKey, &c.State, &c.BindingRevision, &c.ConfigRevision, &c.EffectiveFrom, &c.EvidenceRef, &c.DecidedBy, &c.DecidedAt, &c.RowVersion, &c.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func recordRevision(ctx context.Context, tx *sql.Tx, projectID, assetID, runtimeID string, rev int64, actor, requestID, reason string, snapshot map[string]any) error {
	b, err := json.Marshal(snapshot)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(b)
	now := time.Now().UTC()
	_, err = tx.ExecContext(ctx, `INSERT INTO entity_revisions(project_id, asset_id, entity_type, entity_id, revision, recorded_at, effective_at, changed_by, reason, request_id, snapshot_json, snapshot_sha256)
VALUES($1,$2,'runtime_commissioning',$3,$4,$5,$5,$6,$7,$8,$9,$10)`,
		projectID, assetID, runtimeID, rev, now, actor, reason, requestID, b, hex.EncodeToString(sum[:]))
	return err
}
