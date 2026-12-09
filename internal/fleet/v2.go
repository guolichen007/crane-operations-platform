package fleet

import (
	"fmt"
	"sort"
	"strings"

	contract "github.com/guolichen007/crane-operations-platform/contracts/go"
	contractv2 "github.com/guolichen007/crane-operations-platform/contracts/go/v2"
)

func v2Suffixes() []string {
	keys := make([]string, 0, len(contractv2.TopicKinds))
	for k := range contractv2.TopicKinds {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func isV2CloudToEdge(suffix string) bool {
	kinds := contractv2.TopicKinds[suffix]
	if len(kinds) == 0 {
		return false
	}
	k := kinds[0]
	return k == "DATA_ACK" || k == "WATCH_START" || k == "WATCH_RENEW" || k == "WATCH_STOP"
}

// SubscriptionsV2 returns exact crane/v2 edge-to-cloud topics for REAL devices in the manifest.
func SubscriptionsV2(m contract.FleetManifest) []string {
	result := []string{}
	for _, d := range m.Devices {
		if d.SourceMode != "REAL" {
			continue
		}
		for _, suffix := range v2Suffixes() {
			if isV2CloudToEdge(suffix) {
				continue
			}
			t, err := contractv2.Topic(m.TenantId, d.ProjectId, d.RuntimeDeviceId, suffix)
			if err == nil {
				result = append(result, t)
			}
		}
	}
	return result
}

// ACLv2 generates exact per-identity Mosquitto ACL entries covering V1 (SIM/TEST) and V2 (REAL)
// with zero wildcard cross-device write permissions.
func ACLv2(m contract.FleetManifest) (string, error) {
	if err := Validate(m, false); err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString("# Generated V1+V2 ACL: exact tenant/project/device scopes; no cross-identity wildcards.\n")
	for _, d := range m.Devices {
		fmt.Fprintf(&b, "user %s\n", d.RuntimeDeviceId)
		if d.SourceMode == "REAL" {
			for _, suffix := range v2Suffixes() {
				mode := "write"
				if isV2CloudToEdge(suffix) {
					mode = "read"
				}
				topic, err := contractv2.Topic(m.TenantId, d.ProjectId, d.RuntimeDeviceId, suffix)
				if err != nil {
					return "", err
				}
				fmt.Fprintf(&b, "topic %s %s\n", mode, topic)
			}
		} else {
			for _, suffix := range suffixes() {
				kinds := contract.TopicKinds[suffix]
				mode := "write"
				if strings.HasPrefix(kinds[0], "WATCH_") && kinds[0] != "WATCH_ACK" || kinds[0] == "EVENT_STORED_ACK" {
					mode = "read"
				}
				topic, _ := contract.Topic(m.TenantId, d.ProjectId, d.RuntimeDeviceId, suffix)
				fmt.Fprintf(&b, "topic %s %s\n", mode, topic)
			}
		}
	}
	b.WriteString("user cloud-api\n")
	for _, d := range m.Devices {
		if d.SourceMode == "REAL" {
			for _, suffix := range v2Suffixes() {
				mode := "read"
				if isV2CloudToEdge(suffix) {
					mode = "write"
				}
				topic, err := contractv2.Topic(m.TenantId, d.ProjectId, d.RuntimeDeviceId, suffix)
				if err != nil {
					return "", err
				}
				fmt.Fprintf(&b, "topic %s %s\n", mode, topic)
			}
		} else {
			for _, suffix := range suffixes() {
				kinds := contract.TopicKinds[suffix]
				mode := "read"
				if strings.HasPrefix(kinds[0], "WATCH_") && kinds[0] != "WATCH_ACK" || kinds[0] == "EVENT_STORED_ACK" {
					mode = "write"
				}
				topic, _ := contract.Topic(m.TenantId, d.ProjectId, d.RuntimeDeviceId, suffix)
				fmt.Fprintf(&b, "topic %s %s\n", mode, topic)
			}
		}
	}
	return b.String(), nil
}
