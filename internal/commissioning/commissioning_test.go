package commissioning_test

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"os"
	"testing"
	"time"

	contractv2 "github.com/guolichen007/crane-operations-platform/contracts/go/v2"
	"github.com/guolichen007/crane-operations-platform/deploy/postgres/migrations"
	"github.com/guolichen007/crane-operations-platform/internal/commissioning"
	"github.com/guolichen007/crane-operations-platform/internal/platform"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
)

func TestValidateRequestRules(t *testing.T) {
	valid := commissioning.Request{
		TenantId: "tenant-syn",
		Entries: []commissioning.Entry{
			{
				RuntimeDeviceId:   "EDGE-SYN-001",
				ProjectId:         "PROJ-SYN",
				AssetDeviceId:     "ASSET-SYN-001",
				RuntimeInstanceId: "inst-001",
				SourceNamespace:   "http.v1_2.syn",
				ProtocolVersion:   2,
				SyntheticFixture:  true,
			},
		},
	}
	if err := commissioning.ValidateRequest(valid); err != nil {
		t.Fatalf("valid request failed: %v", err)
	}
	// Reject SIM- prefix (cannot spoof REAL)
	badPrefix := valid
	badPrefix.Entries = append([]commissioning.Entry(nil), valid.Entries...)
	badPrefix.Entries[0].RuntimeDeviceId = "SIM-001"
	if err := commissioning.ValidateRequest(badPrefix); !errors.Is(err, commissioning.ErrRequest) {
		t.Fatalf("SIM prefix: got %v, want ErrRequest", err)
	}
	// Reject protocolVersion != 2
	badProto := valid
	badProto.Entries = append([]commissioning.Entry(nil), valid.Entries...)
	badProto.Entries[0].ProtocolVersion = 1
	if err := commissioning.ValidateRequest(badProto); !errors.Is(err, commissioning.ErrRequest) {
		t.Fatalf("proto v1: got %v, want ErrRequest", err)
	}
}

func openIsolatedDB(t *testing.T) *sql.DB {
	t.Helper()
	source := os.Getenv("A1_TEST_DATABASE_URL")
	if source == "" {
		t.Skip("requires isolated PostgreSQL (A1_TEST_DATABASE_URL)")
	}
	root, err := sql.Open("pgx", source)
	if err != nil {
		t.Fatal(err)
	}
	name := "crane_comm_" + platform.ID()
	if _, err := root.Exec(`CREATE DATABASE "` + name + `"`); err != nil {
		root.Close()
		t.Fatal(err)
	}
	u, err := url.Parse(source)
	if err != nil {
		root.Close()
		t.Fatal(err)
	}
	u.Path = "/" + name
	db, err := sql.Open("pgx", u.String())
	if err != nil {
		root.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		db.Close()
		_, _ = root.Exec(`DROP DATABASE "` + name + `" WITH (FORCE)`)
		root.Close()
	})
	goose.SetLogger(goose.NopLogger())
	goose.SetBaseFS(migrations.Files)
	if err := goose.SetDialect("postgres"); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpContext(context.Background(), db, "."); err != nil {
		t.Fatal(err)
	}
	return db
}

func TestCommissioningLifecycleAndAuthorizationT02(t *testing.T) {
	db := openIsolatedDB(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)

	// Seed tenant, two projects, one asset in P1
	for _, stmt := range []string{
		`INSERT INTO tenants(id, name) VALUES('tenant-syn', 'Synthetic Tenant') ON CONFLICT DO NOTHING`,
		`INSERT INTO projects(id, tenant_id, name) VALUES('P1', 'tenant-syn', 'Project 1'), ('P2', 'tenant-syn', 'Project 2')`,
		`INSERT INTO asset_devices(id, project_id, display_name, lifecycle, asset_code) VALUES('ASSET-SYN-001', 'P1', 'Synthetic Crane 1', 'PLANNED', 'SYN-001')`,
	} {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("seed %s: %v", stmt, err)
		}
	}

	req := commissioning.Request{
		TenantId: "tenant-syn",
		Entries: []commissioning.Entry{
			{
				RuntimeDeviceId:   "EDGE-SYN-001",
				ProjectId:         "P1",
				AssetDeviceId:     "ASSET-SYN-001",
				RuntimeInstanceId: "inst-1",
				SourceNamespace:   "http.v1_2.syn",
				ProtocolVersion:   2,
				SyntheticFixture:  true,
			},
		},
	}

	// Cross-project request must be marked INVALID in Plan
	badReq := req
	badReq.Entries = []commissioning.Entry{{
		RuntimeDeviceId: "EDGE-SYN-001", ProjectId: "P2", AssetDeviceId: "ASSET-SYN-001",
		RuntimeInstanceId: "inst-1", SourceNamespace: "http.v1_2.syn", ProtocolVersion: 2, SyntheticFixture: true,
	}}
	badPlan, err := commissioning.PlanRegistration(ctx, db, badReq)
	if err != nil {
		t.Fatal(err)
	}
	if badPlan.Items[0].Status != "INVALID" {
		t.Fatalf("cross-project status = %s, want INVALID", badPlan.Items[0].Status)
	}

	// Valid plan + apply -> DRAFT
	plan, err := commissioning.PlanRegistration(ctx, db, req)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Items[0].Status != "NEW" {
		t.Fatalf("plan status = %s, want NEW", plan.Items[0].Status)
	}
	// Wrong digest rejected
	if _, err := commissioning.Apply(ctx, db, req, "bad-digest", "owner", "req-1"); !errors.Is(err, commissioning.ErrDigestMismatch) {
		t.Fatalf("wrong digest: got %v, want ErrDigestMismatch", err)
	}
	rec, err := commissioning.Apply(ctx, db, req, plan.Digest, "owner", "req-1")
	if err != nil {
		t.Fatal(err)
	}
	if rec.Result != "success" || len(rec.Created) != 1 {
		t.Fatalf("apply rec = %+v", rec)
	}

	env := contractv2.Envelope{
		SchemaVersion: 2, MessageId: "m1", TenantId: "tenant-syn", ProjectId: "P1", DeviceId: "EDGE-SYN-001",
		RuntimeInstanceId: "inst-1", BindingRevision: 1, ConfigRevision: 1, BootId: "b1", BootSeq: 1, Sequence: 1, SentAt: now, Kind: "BIRTH",
	}
	// DRAFT runtime is NOT authorized for ingest
	if _, err := commissioning.AuthorizeIngest(ctx, db, env); !errors.Is(err, commissioning.ErrUnauthorized) {
		t.Fatalf("DRAFT authorize: got %v, want ErrUnauthorized", err)
	}

	// Transition DRAFT -> PREPARED -> APPROVED -> DIAGNOSTIC
	v, err := commissioning.TransitionState(ctx, db, "EDGE-SYN-001", 1, commissioning.TransitionInput{ToState: commissioning.StatePrepared}, "owner", "req-2", now)
	if err != nil || v.State != commissioning.StatePrepared {
		t.Fatalf("to PREPARED: %+v err=%v", v, err)
	}
	// Stale row_version -> ErrConflict
	if _, err := commissioning.TransitionState(ctx, db, "EDGE-SYN-001", 1, commissioning.TransitionInput{ToState: commissioning.StateApproved, EvidenceRef: "chk-1"}, "owner", "req-3", now); !errors.Is(err, commissioning.ErrConflict) {
		t.Fatalf("stale row version: got %v, want ErrConflict", err)
	}
	v, err = commissioning.TransitionState(ctx, db, "EDGE-SYN-001", v.RowVersion, commissioning.TransitionInput{ToState: commissioning.StateApproved, EvidenceRef: "preflight-001"}, "owner", "req-4", now)
	if err != nil || v.State != commissioning.StateApproved {
		t.Fatalf("to APPROVED: %+v err=%v", v, err)
	}
	v, err = commissioning.TransitionState(ctx, db, "EDGE-SYN-001", v.RowVersion, commissioning.TransitionInput{ToState: commissioning.StateDiagnostic}, "owner", "req-5", now)
	if err != nil || v.State != commissioning.StateDiagnostic {
		t.Fatalf("to DIAGNOSTIC: %+v err=%v", v, err)
	}

	// Activate C1:MONITORING and C3:METER:hoist.cycles
	if _, err := commissioning.SetCapability(ctx, db, "EDGE-SYN-001", 0, commissioning.CapabilityInput{
		CapabilityKey: commissioning.CapC1Monitoring, State: commissioning.CapStateActive, EvidenceRef: "ev-c1",
	}, "owner", "req-6", now); err != nil {
		t.Fatal(err)
	}

	auth, err := commissioning.AuthorizeIngest(ctx, db, env)
	if err != nil {
		t.Fatalf("DIAGNOSTIC authorize failed: %v", err)
	}
	if !auth.HasActiveCapability(commissioning.CapC1Monitoring) {
		t.Fatal("expected C1:MONITORING active")
	}
	// Wrong instanceId / stale bindingRevision / wrong project rejected
	badInst := env
	badInst.RuntimeInstanceId = "inst-old"
	if _, err := commissioning.AuthorizeIngest(ctx, db, badInst); !errors.Is(err, commissioning.ErrUnauthorized) {
		t.Fatalf("wrong instance: got %v, want ErrUnauthorized", err)
	}
	badProj := env
	badProj.ProjectId = "P2"
	if _, err := commissioning.AuthorizeIngest(ctx, db, badProj); !errors.Is(err, commissioning.ErrUnauthorized) {
		t.Fatalf("wrong project: got %v, want ErrUnauthorized", err)
	}

	// Config revision bump MUST downgrade ACTIVE capability to NOT_VERIFIED and reject old configRevision
	v, err = commissioning.BumpRevision(ctx, db, "EDGE-SYN-001", v.RowVersion, commissioning.RevisionBumpInput{
		NewConfigSHA256: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		Reason:          "point mapping updated",
	}, "owner", "req-7", now.Add(time.Minute))
	if err != nil || v.ConfigRevision != 2 {
		t.Fatalf("bump revision: %+v err=%v", v, err)
	}
	if _, err := commissioning.AuthorizeIngest(ctx, db, env); !errors.Is(err, commissioning.ErrUnauthorized) {
		t.Fatalf("old configRevision should be rejected, got %v", err)
	}
	envRev2 := env
	envRev2.ConfigRevision = 2
	auth2, err := commissioning.AuthorizeIngest(ctx, db, envRev2)
	if err != nil {
		t.Fatalf("new configRevision authorize failed: %v", err)
	}
	if auth2.HasActiveCapability(commissioning.CapC1Monitoring) {
		t.Fatal("C1:MONITORING must have been downgraded to NOT_VERIFIED after config revision bump")
	}

	// Pause immediately blocks ingest
	v, err = commissioning.TransitionState(ctx, db, "EDGE-SYN-001", v.RowVersion, commissioning.TransitionInput{
		ToState: commissioning.StatePaused, Reason: "site inspection pause",
	}, "owner", "req-8", now.Add(2*time.Minute))
	if err != nil || v.State != commissioning.StatePaused {
		t.Fatalf("pause failed: %+v err=%v", v, err)
	}
	if _, err := commissioning.AuthorizeIngest(ctx, db, envRev2); !errors.Is(err, commissioning.ErrUnauthorized) {
		t.Fatalf("PAUSED runtime must be rejected, got %v", err)
	}
}
