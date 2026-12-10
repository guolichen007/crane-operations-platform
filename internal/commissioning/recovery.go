package commissioning

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/guolichen007/crane-operations-platform/internal/platform/atomicfile"
	"github.com/guolichen007/crane-operations-platform/internal/platform/filelock"
)

// ExternalRevocationRecord is one out-of-band revoked runtime entry stored outside PostgreSQL
// so a pre-revoke database backup restore cannot resurrect a revoked REAL identity (R07).
type ExternalRevocationRecord struct {
	Reason    string    `json:"reason"`
	Actor     string    `json:"actor"`
	RevokedAt time.Time `json:"revokedAt"`
}

// ExternalRevocationManifest is the persistent out-of-band revocation file loaded at Cloud startup.
type ExternalRevocationManifest struct {
	SchemaVersion int                                 `json:"schemaVersion"`
	Revoked       map[string]ExternalRevocationRecord `json:"revoked"`
}

// RestoreSentinel is written by the disaster-recovery workflow before starting cloud-api against
// a restored database snapshot. Normal restarts without this sentinel do NOT freeze valid devices.
type RestoreSentinel struct {
	SchemaVersion int       `json:"schemaVersion"`
	RestoreEpoch  string    `json:"restoreEpoch"`
	Actor         string    `json:"actor"`
	Reason        string    `json:"reason"`
	CreatedAt     time.Time `json:"createdAt"`
}

// StartupRecoveryReport summarizes actions taken by ApplyStartupRecoveryGate on process boot.
type StartupRecoveryReport struct {
	ExternalRevokedLoaded int    `json:"externalRevokedLoaded"`
	RestoreFreezeApplied  bool   `json:"restoreFreezeApplied"`
	FrozenRuntimes        int64  `json:"frozenRuntimes"`
	RestoreEpoch          string `json:"restoreEpoch,omitempty"`
}

// LoadExternalRevocationFile strictly loads an external revocation JSON manifest into memory.
// If path is non-empty, missing or corrupt files FAIL CLOSED (returning an error that aborts startup).
func LoadExternalRevocationFile(path string) (int, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return 0, nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, fmt.Errorf("external revocation manifest unreadable (fail-closed): %w", err)
	}
	var m ExternalRevocationManifest
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&m); err != nil {
		return 0, fmt.Errorf("external revocation manifest corrupt (fail-closed): %w", err)
	}
	if m.SchemaVersion != 1 {
		return 0, fmt.Errorf("unsupported external revocation manifest schemaVersion %d", m.SchemaVersion)
	}
	flat := make(map[string]string, len(m.Revoked))
	for rtID, rec := range m.Revoked {
		if !idPattern.MatchString(rtID) || !strings.HasPrefix(rtID, "EDGE-") {
			return 0, fmt.Errorf("invalid runtimeId %q in external revocation manifest", rtID)
		}
		flat[rtID] = strings.TrimSpace(rec.Reason)
	}
	SetExternalRevokedRuntimes(flat)
	return len(flat), nil
}

// AppendExternalRevocationFile atomically records a revoked runtime into the persistent external manifest
// under an OS-native cross-process exclusive lock (`<path>.lock`) so concurrent CLI calls never lose updates (R-F04 R07).
func AppendExternalRevocationFile(path, runtimeID, actor, reason string, now time.Time) (ExternalRevocationManifest, error) {
	if !idPattern.MatchString(runtimeID) || !strings.HasPrefix(runtimeID, "EDGE-") {
		return ExternalRevocationManifest{}, fmt.Errorf("%w: runtimeID must be EDGE-*", ErrRequest)
	}
	if strings.TrimSpace(actor) == "" {
		return ExternalRevocationManifest{}, ErrActorRequired
	}
	if strings.TrimSpace(reason) == "" {
		return ExternalRevocationManifest{}, fmt.Errorf("%w: revocation reason required", ErrRequest)
	}
	lockCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	fl, err := filelock.LockBlocking(lockCtx, path+".lock")
	if err != nil {
		return ExternalRevocationManifest{}, fmt.Errorf("acquire external revocation lock: %w", err)
	}
	defer fl.Unlock()

	m := ExternalRevocationManifest{
		SchemaVersion: 1,
		Revoked:       map[string]ExternalRevocationRecord{},
	}
	if b, err := os.ReadFile(path); err == nil {
		if err := json.Unmarshal(b, &m); err != nil {
			return ExternalRevocationManifest{}, fmt.Errorf("existing external revocation manifest corrupt: %w", err)
		}
		if m.Revoked == nil {
			m.Revoked = map[string]ExternalRevocationRecord{}
		}
	} else if !os.IsNotExist(err) {
		return ExternalRevocationManifest{}, err
	}
	m.SchemaVersion = 1
	m.Revoked[runtimeID] = ExternalRevocationRecord{
		Reason:    strings.TrimSpace(reason),
		Actor:     strings.TrimSpace(actor),
		RevokedAt: now.UTC(),
	}
	raw, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return ExternalRevocationManifest{}, err
	}
	if err := atomicfile.Write(path, append(raw, '\n')); err != nil {
		return ExternalRevocationManifest{}, err
	}
	return m, nil
}

// WriteRestoreSentinel atomically writes a post-restore sentinel file so cloud-api startup freezes REAL.
func WriteRestoreSentinel(path, restoreEpoch, actor, reason string, now time.Time) (RestoreSentinel, error) {
	if strings.TrimSpace(restoreEpoch) == "" || !idPattern.MatchString(restoreEpoch) {
		return RestoreSentinel{}, fmt.Errorf("%w: valid restoreEpoch required", ErrRequest)
	}
	if strings.TrimSpace(actor) == "" {
		return RestoreSentinel{}, ErrActorRequired
	}
	if strings.TrimSpace(reason) == "" {
		return RestoreSentinel{}, fmt.Errorf("%w: restore freeze reason required", ErrRequest)
	}
	s := RestoreSentinel{
		SchemaVersion: 1,
		RestoreEpoch:  strings.TrimSpace(restoreEpoch),
		Actor:         strings.TrimSpace(actor),
		Reason:        strings.TrimSpace(reason),
		CreatedAt:     now.UTC(),
	}
	raw, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return RestoreSentinel{}, err
	}
	if err := atomicfile.Write(path, append(raw, '\n')); err != nil {
		return RestoreSentinel{}, err
	}
	return s, nil
}

// ApplyStartupRecoveryGate runs during Cloud API startup BEFORE MQTT ingest starts (R07):
//  1. Loads external revocation manifest (fail-closed if path configured and unreadable/corrupt).
//  2. If a post-restore sentinel file is configured, validates it (fail-closed if unreadable/corrupt)
//     and freezes all APPROVED/DIAGNOSTIC REAL runtimes and ACTIVE capabilities in PostgreSQL so no
//     pre-revoke credential, old instance, or stale permission can automatically resume ingestion.
//  3. Normal restarts (restoreSentinelPath == "") leave valid runtimes untouched.
func ApplyStartupRecoveryGate(ctx context.Context, db *sql.DB, externalRevocationPath, restoreSentinelPath string, now time.Time) (StartupRecoveryReport, error) {
	var rep StartupRecoveryReport
	loaded, err := LoadExternalRevocationFile(externalRevocationPath)
	if err != nil {
		return rep, err
	}
	rep.ExternalRevokedLoaded = loaded

	restoreSentinelPath = strings.TrimSpace(restoreSentinelPath)
	if restoreSentinelPath == "" {
		return rep, nil
	}
	b, err := os.ReadFile(restoreSentinelPath)
	if err != nil {
		return rep, fmt.Errorf("restore sentinel unreadable (fail-closed): %w", err)
	}
	var sentinel RestoreSentinel
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&sentinel); err != nil {
		return rep, fmt.Errorf("restore sentinel corrupt (fail-closed): %w", err)
	}
	if sentinel.SchemaVersion != 1 || strings.TrimSpace(sentinel.RestoreEpoch) == "" || strings.TrimSpace(sentinel.Actor) == "" {
		return rep, fmt.Errorf("restore sentinel invalid metadata (fail-closed)")
	}
	frozen, err := FreezeAllRealAfterRestore(ctx, db, sentinel.Actor, sentinel.RestoreEpoch+": "+sentinel.Reason, "startup-restore-"+sentinel.RestoreEpoch, now)
	if err != nil {
		return rep, err
	}
	rep.RestoreFreezeApplied = true
	rep.FrozenRuntimes = frozen
	rep.RestoreEpoch = sentinel.RestoreEpoch
	return rep, nil
}
