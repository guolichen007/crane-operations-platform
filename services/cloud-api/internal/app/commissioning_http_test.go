package app

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	contractv2 "github.com/guolichen007/crane-operations-platform/contracts/go/v2"
	"github.com/guolichen007/crane-operations-platform/internal/commissioning"
	"github.com/guolichen007/crane-operations-platform/internal/platform"
	"github.com/guolichen007/crane-operations-platform/services/cloud-api/internal/alarm"
	"github.com/guolichen007/crane-operations-platform/services/cloud-api/internal/v2ingest"
)

func TestCommissioningAndDiagnosticsHTTPAccessAndIsolation(t *testing.T) {
	f := lhkFixture(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	var projID, tenantID string
	if err := f.db.QueryRowContext(ctx, `SELECT a.project_id, p.tenant_id FROM asset_devices a JOIN projects p ON p.id=a.project_id WHERE a.id='LHK-CRANE-001'`).Scan(&projID, &tenantID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(ctx, `INSERT INTO asset_devices(id,project_id,display_name,lifecycle,asset_code) VALUES('ASSET-SYN-HTTP-1',$1,'Synthetic Crane HTTP','PLANNED','SYN-HTTP-1')`, projID); err != nil {
		t.Fatal(err)
	}

	req := commissioning.Request{
		TenantId: tenantID,
		Entries: []commissioning.Entry{{
			RuntimeDeviceId: "EDGE-SYN-HTTP-1", ProjectId: projID, AssetDeviceId: "ASSET-SYN-HTTP-1",
			RuntimeInstanceId: "inst-http-1", SourceNamespace: "http.v1_2.syn", ProtocolVersion: 2, SyntheticFixture: true,
		}},
	}
	plan, err := commissioning.PlanRegistration(ctx, f.db, req)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := commissioning.Apply(ctx, f.db, req, plan.Digest, "owner", "r1"); err != nil {
		t.Fatal(err)
	}
	v, _ := commissioning.TransitionState(ctx, f.db, "EDGE-SYN-HTTP-1", 1, commissioning.TransitionInput{ToState: commissioning.StatePrepared}, "owner", "r2", now)
	v, _ = commissioning.TransitionState(ctx, f.db, "EDGE-SYN-HTTP-1", v.RowVersion, commissioning.TransitionInput{ToState: commissioning.StateApproved, EvidenceRef: "chk-http"}, "owner", "r3", now)
	_, err = commissioning.TransitionState(ctx, f.db, "EDGE-SYN-HTTP-1", v.RowVersion, commissioning.TransitionInput{ToState: commissioning.StateDiagnostic}, "owner", "r4", now)
	if err != nil {
		t.Fatal(err)
	}

	val := 8.5
	unit := "m"
	snapEnv, _ := contractv2.WithPayload(contractv2.Envelope{
		SchemaVersion: 2, MessageId: platform.ID(), TenantId: tenantID, ProjectId: projID, DeviceId: "EDGE-SYN-HTTP-1",
		RuntimeInstanceId: "inst-http-1", BindingRevision: 1, ConfigRevision: 1, BootId: "b1", BootSeq: 1, Sequence: 1, SentAt: now, Kind: "SNAPSHOT",
	}, contractv2.SnapshotPayload{
		SourceNamespace: "http.v1_2.syn", SourceEpoch: "ep-1",
		Observations: []contractv2.Observation{
			{SignalCode: "position.x", ValueKind: "NUMBER", NumberValue: &val, Unit: &unit, Quality: "GOOD", ObservedAt: &now, TimeBasis: "SOURCE_TIME"},
		},
	})
	if _, err := v2ingest.HandleSnapshot(ctx, f.db, snapEnv, v2ingest.Config{}, now); err != nil {
		t.Fatal(err)
	}

	viewer, vs := f.login(t, "a")
	outsider, os := f.login(t, "b")

	// 1. Authorized viewer reads diagnostics, commissioning, and bounded history
	w := f.request(viewer, vs.CsrfToken, "/api/v1/assets/ASSET-SYN-HTTP-1/diagnostics", "GET")
	if w.Code != 200 {
		t.Fatalf("diagnostics status = %d, body=%s", w.Code, w.Body.String())
	}
	var diag v2ingest.AssetDiagnosticsView
	if err := json.Unmarshal(w.Body.Bytes(), &diag); err != nil {
		t.Fatal(err)
	}
	if diag.Domain != "REAL_DIAGNOSTIC_ISOLATED" || len(diag.Observations) != 1 || diag.Observations[0].SignalCode != "position.x" {
		t.Fatalf("unexpected diagnostics payload: %+v", diag)
	}

	w2 := f.request(viewer, vs.CsrfToken, "/api/v1/assets/ASSET-SYN-HTTP-1/commissioning", "GET")
	if w2.Code != 200 {
		t.Fatalf("commissioning status = %d", w2.Code)
	}

	wHist := f.request(viewer, vs.CsrfToken, "/api/v1/assets/ASSET-SYN-HTTP-1/diagnostics/history?signalCode=position.x&limit=10", "GET")
	if wHist.Code != 200 {
		t.Fatalf("history status = %d, body=%s", wHist.Code, wHist.Body.String())
	}

	// 2. Oversized limit rejected with 400
	wBad := f.request(viewer, vs.CsrfToken, "/api/v1/assets/ASSET-SYN-HTTP-1/diagnostics/history?limit=9999", "GET")
	if wBad.Code != 400 {
		t.Fatalf("oversized limit status = %d, want 400", wBad.Code)
	}

	// 3. Cross-project outsider MUST get 404 (scope before capability) on all 3 endpoints
	for _, p := range []string{"commissioning", "diagnostics", "diagnostics/history"} {
		wo := f.request(outsider, os.CsrfToken, "/api/v1/assets/ASSET-SYN-HTTP-1/"+p, "GET")
		if wo.Code != 404 {
			t.Fatalf("outsider GET %s status = %d, want 404", p, wo.Code)
		}
	}

	// 4. Unauthenticated request MUST get 401
	recUnauth := f.request(nil, "", "/api/v1/assets/ASSET-SYN-HTTP-1/diagnostics", http.MethodGet)
	if recUnauth.Code != 401 {
		t.Fatalf("unauth status = %d, want 401", recUnauth.Code)
	}

	// 5. Alarm instances API: scope-first, capability check, If-Match 428/409, and maintainer ACK 200
	if _, err := commissioning.SetCapability(ctx, f.db, "EDGE-SYN-HTTP-1", 0, commissioning.CapabilityInput{
		CapabilityKey: commissioning.CapC4Alarm("default"), State: commissioning.CapStateActive, EvidenceRef: "ev-c4-http",
	}, "owner", "r5", now); err != nil {
		t.Fatal(err)
	}
	almEnv, _ := contractv2.WithPayload(contractv2.Envelope{
		SchemaVersion: 2, MessageId: platform.ID(), TenantId: tenantID, ProjectId: projID, DeviceId: "EDGE-SYN-HTTP-1",
		RuntimeInstanceId: "inst-http-1", BindingRevision: 1, ConfigRevision: 1, BootId: "b1", BootSeq: 1, Sequence: 2, SentAt: now, Kind: "ALARM",
	}, contractv2.AlarmEventPayload{
		SourceNamespace: "http.v1_2.syn", SourceEpoch: "ep-1", FactId: "f-http-1", OccurredAt: &now, TimeBasis: "SOURCE_TIME",
		ConditionKey: "hoist.overload", InstanceId: "inst-1", EventType: "OCCURRED", Severity: "CRITICAL", Code: "OVERLOAD", Text: "Overload",
	})
	almRaw, _ := json.Marshal(almEnv)
	if r, err := alarm.IngestV2AlarmEvent(ctx, f.db, almEnv, almRaw, now); err != nil || r.Ack.Result != "STORED" {
		t.Fatalf("seed alarm instance: %+v err=%v", r, err)
	}

	wList := f.request(viewer, vs.CsrfToken, "/api/v1/alarm-instances?state=ACTIVE&severity=CRITICAL", http.MethodGet)
	if wList.Code != 200 {
		t.Fatalf("list alarm instances = %d body=%s", wList.Code, wList.Body.String())
	}
	var page alarm.InstancePage
	_ = json.Unmarshal(wList.Body.Bytes(), &page)
	if len(page.Items) != 1 {
		t.Fatalf("expected 1 alarm instance, got %d", len(page.Items))
	}
	instID := page.Items[0].ID

	// Outsider sees 0 items and gets 404 on ACK
	wOutList := f.request(outsider, os.CsrfToken, "/api/v1/alarm-instances", http.MethodGet)
	var outPage alarm.InstancePage
	_ = json.Unmarshal(wOutList.Body.Bytes(), &outPage)
	if len(outPage.Items) != 0 {
		t.Fatalf("outsider saw %d alarm instances, want 0", len(outPage.Items))
	}
	if code := f.doBody(outsider, os.CsrfToken, http.MethodPost, "/api/v1/alarm-instances/"+instID+"/ack", map[string]string{"If-Match": `"1"`}, map[string]string{"note": "nope"}).Code; code != 404 {
		t.Fatalf("outsider ack status = %d, want 404", code)
	}
	// Viewer lacks CapMaintenanceWrite -> 403
	if code := f.doBody(viewer, vs.CsrfToken, http.MethodPost, "/api/v1/alarm-instances/"+instID+"/ack", map[string]string{"If-Match": `"1"`}, map[string]string{"note": "nope"}).Code; code != 403 {
		t.Fatalf("viewer ack status = %d, want 403", code)
	}
	// Maintainer missing If-Match -> 428; stale If-Match -> 409; valid -> 200 with ACKED & ACTIVE preserved!
	maint, ms := f.login(t, "maintainer")
	if code := f.doBody(maint, ms.CsrfToken, http.MethodPost, "/api/v1/alarm-instances/"+instID+"/ack", nil, map[string]string{"note": "ok"}).Code; code != 428 {
		t.Fatalf("missing If-Match ack = %d, want 428", code)
	}
	if code := f.doBody(maint, ms.CsrfToken, http.MethodPost, "/api/v1/alarm-instances/"+instID+"/ack", map[string]string{"If-Match": `"99"`}, map[string]string{"note": "ok"}).Code; code != 409 {
		t.Fatalf("stale If-Match ack = %d, want 409", code)
	}
	wAck := f.doBody(maint, ms.CsrfToken, http.MethodPost, "/api/v1/alarm-instances/"+instID+"/ack", map[string]string{"If-Match": `"1"`}, map[string]string{"note": "checked"})
	if wAck.Code != 200 {
		t.Fatalf("valid ack = %d body=%s", wAck.Code, wAck.Body.String())
	}
	var acked alarm.InstanceView
	_ = json.Unmarshal(wAck.Body.Bytes(), &acked)
	if acked.AckState != "ACKED" || acked.State != "ACTIVE" {
		t.Fatalf("acked readback unexpected: %+v", acked)
	}
}
