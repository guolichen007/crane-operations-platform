package commissioning_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	contractv2 "github.com/guolichen007/crane-operations-platform/contracts/go/v2"
	"github.com/guolichen007/crane-operations-platform/internal/commissioning"
	"github.com/guolichen007/crane-operations-platform/internal/platform"
	"github.com/guolichen007/crane-operations-platform/internal/testsupport"
)

// R07: Real persistent external revocation file + post-restore freeze sentinel gate.
func TestRF03R07StartupRecoveryGatePersistentFilesAndNormalRestart(t *testing.T) {
	db := testsupport.Database(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	t.Cleanup(func() { commissioning.SetExternalRevokedRuntimes(nil) })

	for _, stmt := range []string{
		`INSERT INTO tenants(id,name) VALUES('tenant-syn','Syn') ON CONFLICT DO NOTHING`,
		`INSERT INTO projects(id,tenant_id,name) VALUES('P-R07','tenant-syn','R07 Proj')`,
		`INSERT INTO asset_devices(id,project_id,display_name,lifecycle,asset_code) VALUES('ASSET-R07-1','P-R07','Crane 1','PLANNED','R07-1'),('ASSET-R07-2','P-R07','Crane 2','PLANNED','R07-2')`,
	} {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	req := commissioning.Request{
		TenantId: "tenant-syn",
		Entries: []commissioning.Entry{
			{RuntimeDeviceId: "EDGE-R07-01", ProjectId: "P-R07", AssetDeviceId: "ASSET-R07-1", RuntimeInstanceId: "inst-1", SourceNamespace: "http.v1_2.syn", ProtocolVersion: 2, SyntheticFixture: true},
			{RuntimeDeviceId: "EDGE-R07-02", ProjectId: "P-R07", AssetDeviceId: "ASSET-R07-2", RuntimeInstanceId: "inst-2", SourceNamespace: "http.v1_2.syn", ProtocolVersion: 2, SyntheticFixture: true},
		},
	}
	plan, _ := commissioning.PlanRegistration(ctx, db, req)
	_, _ = commissioning.Apply(ctx, db, req, plan.Digest, "owner", "r1")
	for _, id := range []string{"EDGE-R07-01", "EDGE-R07-02"} {
		v, _ := commissioning.TransitionState(ctx, db, id, 1, commissioning.TransitionInput{ToState: commissioning.StatePrepared}, "owner", "r2", now)
		v, _ = commissioning.TransitionState(ctx, db, id, v.RowVersion, commissioning.TransitionInput{ToState: commissioning.StateApproved, EvidenceRef: "ev"}, "owner", "r3", now)
		_, _ = commissioning.TransitionState(ctx, db, id, v.RowVersion, commissioning.TransitionInput{ToState: commissioning.StateDiagnostic}, "owner", "r4", now)
	}

	tmp := t.TempDir()
	revPath := filepath.Join(tmp, "external-revocations.json")
	sentinelPath := filepath.Join(tmp, "restore-freeze.json")

	// 1. Missing configured revocation file MUST fail closed!
	if _, err := commissioning.ApplyStartupRecoveryGate(ctx, db, revPath, "", now); err == nil {
		t.Fatal("missing configured external revocation file must fail closed")
	}

	// 2. Write persistent external revocation for EDGE-R07-01; normal restart (no sentinel) MUST NOT freeze EDGE-R07-02!
	if _, err := commissioning.AppendExternalRevocationFile(revPath, "EDGE-R07-01", "owner", "key-compromised", now); err != nil {
		t.Fatal(err)
	}
	rep, err := commissioning.ApplyStartupRecoveryGate(ctx, db, revPath, "", now)
	if err != nil {
		t.Fatalf("normal startup with revocation file failed: %v", err)
	}
	if rep.ExternalRevokedLoaded != 1 || rep.RestoreFreezeApplied {
		t.Fatalf("unexpected normal startup report: %+v", rep)
	}

	env1 := contractv2.Envelope{SchemaVersion: 2, MessageId: platform.ID(), TenantId: "tenant-syn", ProjectId: "P-R07", DeviceId: "EDGE-R07-01", RuntimeInstanceId: "inst-1", BindingRevision: 1, ConfigRevision: 1, BootId: "b", BootSeq: 1, Sequence: 1, SentAt: now, Kind: "HEARTBEAT"}
	env2 := contractv2.Envelope{SchemaVersion: 2, MessageId: platform.ID(), TenantId: "tenant-syn", ProjectId: "P-R07", DeviceId: "EDGE-R07-02", RuntimeInstanceId: "inst-2", BindingRevision: 1, ConfigRevision: 1, BootId: "b", BootSeq: 1, Sequence: 1, SentAt: now, Kind: "HEARTBEAT"}

	// EDGE-R07-01 blocked by persistent external revocation even though DB still says DIAGNOSTIC!
	if _, err := commissioning.AuthorizeIngest(ctx, db, env1); err == nil {
		t.Fatal("externally revoked EDGE-R07-01 must be blocked")
	}
	// EDGE-R07-02 stays authorized on normal restart!
	if _, err := commissioning.AuthorizeIngest(ctx, db, env2); err != nil {
		t.Fatalf("normal restart must NOT freeze valid EDGE-R07-02: %v", err)
	}

	// 3. Corrupt restore sentinel MUST fail closed!
	if err := os.WriteFile(sentinelPath, []byte("{corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := commissioning.ApplyStartupRecoveryGate(ctx, db, revPath, sentinelPath, now); err == nil {
		t.Fatal("corrupt restore sentinel must fail closed")
	}

	// 4. Valid post-restore sentinel freezes ALL APPROVED/DIAGNOSTIC REAL runtimes on startup!
	if _, err := commissioning.WriteRestoreSentinel(sentinelPath, "restore-20261209-01", "ops-admin", "pit-restore", now); err != nil {
		t.Fatal(err)
	}
	repFreeze, err := commissioning.ApplyStartupRecoveryGate(ctx, db, revPath, sentinelPath, now)
	if err != nil {
		t.Fatalf("valid restore sentinel failed: %v", err)
	}
	if !repFreeze.RestoreFreezeApplied || repFreeze.FrozenRuntimes != 2 {
		t.Fatalf("expected 2 frozen runtimes on post-restore startup, got %+v", repFreeze)
	}
	// Now EDGE-R07-02 is PAUSED (transient pause -> retryable, NOT authorized until manual operator verification)!
	if _, err := commissioning.AuthorizeIngest(ctx, db, env2); !commissioning.IsTransientPause(err) {
		t.Fatalf("post-restore frozen EDGE-R07-02 must return ErrTemporarilyPaused, got %v", err)
	}
}
