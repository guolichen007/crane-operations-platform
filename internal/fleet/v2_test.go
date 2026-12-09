package fleet_test

import (
	"strings"
	"testing"

	contract "github.com/guolichen007/crane-operations-platform/contracts/go"
	"github.com/guolichen007/crane-operations-platform/internal/fleet"
)

func TestACLv2AndSubscriptionsV2(t *testing.T) {
	asset := "ASSET-SYN-001"
	m := contract.FleetManifest{
		TenantId: "tenant-syn",
		Devices: []contract.RuntimeDescriptor{
			{RuntimeDeviceId: "SIM-001", ProjectId: "P1", SourceMode: "SIMULATION"},
			{RuntimeDeviceId: "EDGE-SYN-001", ProjectId: "P1", SourceMode: "REAL", AssetDeviceId: &asset},
		},
	}
	subs := fleet.SubscriptionsV2(m)
	if len(subs) == 0 {
		t.Fatal("expected V2 subscriptions for REAL device")
	}
	for _, s := range subs {
		if !strings.HasPrefix(s, "crane/v2/tenant-syn/P1/EDGE-SYN-001/") {
			t.Fatalf("unexpected v2 subscription: %s", s)
		}
		if strings.Contains(s, "SIM-001") {
			t.Fatalf("SIM device leaked into V2 subscriptions: %s", s)
		}
	}
	acl, err := fleet.ACLv2(m)
	if err != nil {
		t.Fatalf("ACLv2 error: %v", err)
	}
	if strings.Contains(acl, "#") && strings.Contains(acl, "topic write crane/v2/#") {
		t.Fatal("ACL must never contain wildcard writes")
	}
	if !strings.Contains(acl, "topic write crane/v2/tenant-syn/P1/EDGE-SYN-001/presence") {
		t.Fatal("missing REAL V2 presence write rule")
	}
	if !strings.Contains(acl, "topic read crane/v2/tenant-syn/P1/EDGE-SYN-001/event/ack") {
		t.Fatal("missing REAL V2 event/ack read rule")
	}
	if !strings.Contains(acl, "topic write crane/v1/tenant-syn/P1/SIM-001/shadow/reported") {
		t.Fatal("missing SIM V1 rule in combined ACLv2")
	}
}
