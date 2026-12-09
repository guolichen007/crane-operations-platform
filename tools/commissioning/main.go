// Command commissioning is the controlled CLI for REAL (EDGE-*) runtime commissioning (R-F01 F1).
//
// It is intentionally separate from tools/runtime-identity (which continues to refuse REAL).
// Production database names are blocked by default unless explicitly permitted outside isolated runs;
// cert-plan emits a reviewable plan document only and never signs production certificates or modifies firewalls.
package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/guolichen007/crane-operations-platform/internal/commissioning"
	"github.com/guolichen007/crane-operations-platform/internal/fleet"
	"github.com/guolichen007/crane-operations-platform/internal/platform"
	_ "github.com/jackc/pgx/v5/stdlib"
)

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	cmd := os.Args[1]
	fs := flag.NewFlagSet(cmd, flag.ExitOnError)
	dbURL := fs.String("database-url", os.Getenv("DATABASE_URL"), "PostgreSQL connection URL (isolated target)")
	reqFile := fs.String("request", "", "commissioning request YAML/JSON file")
	digest := fs.String("approve-digest", "", "approved plan SHA-256 digest (for apply)")
	actor := fs.String("actor", "", "explicit administrator actor")
	runtimeID := fs.String("runtime-id", "", "target EDGE-* runtime ID")
	rowVersion := fs.Int64("row-version", 0, "expected row_version for optimistic locking")
	toState := fs.String("to-state", "", "target state: PREPARED|APPROVED|DIAGNOSTIC|PAUSED|REVOKED")
	evidence := fs.String("evidence", "", "evidence reference")
	reason := fs.String("reason", "", "audit reason")
	capKey := fs.String("capability", "", "capability key, e.g. C1:MONITORING")
	capState := fs.String("cap-state", "", "capability state: NOT_VERIFIED|DIAGNOSTIC|ACTIVE|PAUSED")
	newInst := fs.String("new-instance-id", "", "new runtimeInstanceId (bumps bindingRevision)")
	newCfgSHA := fs.String("new-config-sha256", "", "new config SHA-256 (bumps configRevision)")
	brokerHost := fs.String("broker-host", "mosquitto.isolated.invalid", "planned broker FQDN for cert-plan")
	brokerPort := fs.Int("broker-port", 8883, "planned mTLS broker port for cert-plan")
	revFile := fs.String("revocation-file", "", "persistent external revocation JSON manifest path (R07)")
	sentinelFile := fs.String("sentinel-file", "", "persistent post-restore freeze sentinel JSON path (R07)")
	restoreEpoch := fs.String("restore-epoch", "", "unique restore epoch identifier (R07)")
	_ = fs.Parse(os.Args[2:])

	if cmd == "external-revoke" {
		if *revFile == "" || *runtimeID == "" {
			fail("external-revoke requires --revocation-file and --runtime-id")
		}
		m, err := commissioning.AppendExternalRevocationFile(*revFile, *runtimeID, *actor, *reason, time.Now().UTC())
		if err != nil {
			fail(err.Error())
		}
		writeJSON(m)
		return
	}
	if cmd == "restore-freeze" && *dbURL == "" {
		if *sentinelFile == "" || *restoreEpoch == "" {
			fail("restore-freeze without --database-url requires --sentinel-file and --restore-epoch")
		}
		s, err := commissioning.WriteRestoreSentinel(*sentinelFile, *restoreEpoch, *actor, *reason, time.Now().UTC())
		if err != nil {
			fail(err.Error())
		}
		writeJSON(s)
		return
	}

	if cmd == "cert-plan" {
		if *reqFile == "" {
			fail("cert-plan requires --request")
		}
		var req commissioning.Request
		if err := fleet.Read(*reqFile, &req); err != nil {
			fail(err.Error())
		}
		if err := commissioning.ValidateRequest(req); err != nil {
			fail(err.Error())
		}
		out := map[string]any{
			"planType":    "REAL_EDGE_CERT_AND_ACL_PLAN_REVIEW_ONLY",
			"generatedAt": time.Now().UTC().Format(time.RFC3339),
			"warning":     "REVIEW ONLY: never auto-sign production certificates, never distribute CA private key, never open public firewall ports.",
			"broker": map[string]any{
				"fqdn":                  *brokerHost,
				"port":                  *brokerPort,
				"tlsVersion":            "TLSv1.3",
				"clientIdBindingPolicy": "use_identity_as_username + use_username_as_clientid",
				"revocationPolicy":      "crlfile + immediate DB commissioning PAUSE/REVOKE",
			},
			"tenantId": req.TenantId,
			"identities": func() []map[string]any {
				items := make([]map[string]any, 0, len(req.Entries))
				for _, e := range req.Entries {
					items = append(items, map[string]any{
						"runtimeDeviceId":   e.RuntimeDeviceId,
						"assetDeviceId":     e.AssetDeviceId,
						"projectId":         e.ProjectId,
						"runtimeInstanceId": e.RuntimeInstanceId,
						"sourceNamespace":   e.SourceNamespace,
						"certSubjectCN":     e.RuntimeDeviceId,
						"keyGeneration":     "on-site CSR preferred; private key never leaves Edge",
						"syntheticFixture":  e.SyntheticFixture,
						"topicPrefix":       fmt.Sprintf("crane/v2/%s/%s/%s/", req.TenantId, e.ProjectId, e.RuntimeDeviceId),
					})
				}
				return items
			}(),
		}
		writeJSON(out)
		return
	}

	if *dbURL == "" {
		fail("--database-url or DATABASE_URL required")
	}
	db, err := sql.Open("pgx", *dbURL)
	if err != nil {
		fail(err.Error())
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	reqID := platform.ID()

	switch cmd {
	case "plan":
		req := loadReq(*reqFile)
		p, err := commissioning.PlanRegistration(ctx, db, req)
		if err != nil {
			fail(err.Error())
		}
		writeJSON(p)
	case "apply":
		req := loadReq(*reqFile)
		rec, err := commissioning.Apply(ctx, db, req, *digest, *actor, reqID)
		if err != nil {
			fail(err.Error())
		}
		writeJSON(rec)
	case "transition":
		v, err := commissioning.TransitionState(ctx, db, *runtimeID, *rowVersion, commissioning.TransitionInput{
			ToState: *toState, EvidenceRef: *evidence, Reason: *reason,
		}, *actor, reqID, time.Now().UTC())
		if err != nil {
			fail(err.Error())
		}
		writeJSON(v)
	case "capability":
		c, err := commissioning.SetCapability(ctx, db, *runtimeID, *rowVersion, commissioning.CapabilityInput{
			CapabilityKey: *capKey, State: *capState, EvidenceRef: *evidence,
		}, *actor, reqID, time.Now().UTC())
		if err != nil {
			fail(err.Error())
		}
		writeJSON(c)
	case "bump-revision":
		v, err := commissioning.BumpRevision(ctx, db, *runtimeID, *rowVersion, commissioning.RevisionBumpInput{
			NewRuntimeInstanceID: *newInst, NewConfigSHA256: *newCfgSHA, Reason: *reason,
		}, *actor, reqID, time.Now().UTC())
		if err != nil {
			fail(err.Error())
		}
		writeJSON(v)
	case "restore-freeze":
		if *sentinelFile != "" {
			if _, err := commissioning.WriteRestoreSentinel(*sentinelFile, *restoreEpoch, *actor, *reason, time.Now().UTC()); err != nil {
				fail(err.Error())
			}
		}
		frozen, err := commissioning.FreezeAllRealAfterRestore(ctx, db, *actor, *restoreEpoch+": "+*reason, reqID, time.Now().UTC())
		if err != nil {
			fail(err.Error())
		}
		writeJSON(map[string]any{"frozenRuntimes": frozen, "restoreEpoch": *restoreEpoch, "sentinelFile": *sentinelFile})
	default:
		usage()
		os.Exit(2)
	}
}

func loadReq(path string) commissioning.Request {
	if path == "" {
		fail("--request required")
	}
	var req commissioning.Request
	if err := fleet.Read(path, &req); err != nil {
		fail(err.Error())
	}
	return req
}

func writeJSON(v any) {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		fail(err.Error())
	}
}

func fail(msg string) {
	fmt.Fprintln(os.Stderr, "commissioning:", msg)
	os.Exit(1)
}

func usage() {
	fmt.Fprintln(os.Stderr, "Usage: commissioning <plan|apply|transition|capability|bump-revision|cert-plan|external-revoke|restore-freeze> [flags]")
}
