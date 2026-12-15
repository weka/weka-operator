package operations

import (
	"encoding/json"
	"reflect"
	"testing"
)

// Status JSON written by the operator before the shared campaign types existed, with every field
// populated. An operator restarting mid-campaign after an upgrade must decode it and write back the
// same keys.
const (
	legacyRotateResultJSON = `{
		"targetImage": "registry/ssdproxy:v2",
		"total": 2,
		"done": 1,
		"currentNode": "node-b",
		"nodes": [
			{"node": "node-a", "proxyName": "proxy-a", "phase": "Done", "previousImage": "registry/ssdproxy:v1",
			 "image": "registry/ssdproxy:v2", "startedAt": "2026-01-02T03:04:05Z", "blockedSince": "2026-01-02T03:00:00Z",
			 "reason": "node completed"},
			{"node": "node-b", "proxyName": "proxy-b", "phase": "InFlight", "previousImage": "registry/ssdproxy:v1",
			 "image": "registry/ssdproxy:v2", "startedAt": "2026-01-02T04:04:05Z", "blockedSince": "2026-01-02T04:00:00Z",
			 "reason": "pod deleted, waiting for recreation"}
		],
		"blocked": [{"namespace": "ns", "name": "cluster-a", "clusterGUID": "guid", "allowed": false, "reason": "rebuild"}],
		"err": "another rotate-ssdproxy operation exists",
		"blockedSince": "2026-01-02T05:00:00Z"
	}`

	legacyMigrateResultJSON = `{
		"cluster": "ns/cluster-a",
		"total": 2,
		"done": 1,
		"current": "node-b",
		"containers": [
			{"node": "node-a", "container": "drive-a", "phase": "Done", "subPhase": "Rejoining",
			 "serials": ["s1", "s2"], "driveUuids": ["u1", "u2"], "capacityBytes": 2048, "capacitySource": "weka",
			 "replacement": "drive-a2", "signOp": "op-sign-drive-a", "signAttempts": 2, "signDone": true,
			 "signFailedAt": "2026-01-02T03:00:00Z", "proxyRestarted": true,
			 "startedAt": "2026-01-02T03:04:05Z", "blockedSince": "2026-01-02T03:01:00Z", "reason": "migrated"},
			{"node": "node-b", "container": "drive-b", "phase": "InFlight", "subPhase": "Signing",
			 "serials": ["s3"], "driveUuids": ["u3"], "capacityBytes": 1024, "capacitySource": "annotation",
			 "replacement": "drive-b2", "signOp": "op-sign-drive-b", "signAttempts": 1,
			 "signFailedAt": "2026-01-02T04:00:00Z",
			 "startedAt": "2026-01-02T04:04:05Z", "blockedSince": "2026-01-02T04:01:00Z", "reason": "waiting"}
		],
		"oldTotalBytes": 4096,
		"newTotalBytes": 8192,
		"provisionedBytes": 2048,
		"capacityChecked": true,
		"blocked": [{"namespace": "ns", "name": "cluster-a", "clusterGUID": "guid", "allowed": false, "reason": "rebuild"}],
		"err": "not enough headroom",
		"blockedSince": "2026-01-02T05:00:00Z"
	}`
)

func TestCampaignStateKeepsLegacyStatusJSON(t *testing.T) {
	for name, tc := range map[string]struct {
		legacy string
		into   any
	}{
		"rotate-ssdproxy":          {legacyRotateResultJSON, &RotateSsdProxyResult{}},
		"migrate-to-drive-sharing": {legacyMigrateResultJSON, &MigrateToDriveSharingResult{}},
	} {
		t.Run(name, func(t *testing.T) {
			if err := json.Unmarshal([]byte(tc.legacy), tc.into); err != nil {
				t.Fatalf("legacy status JSON no longer decodes: %v", err)
			}
			got, err := json.Marshal(tc.into)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}

			var want, have any
			if err := json.Unmarshal([]byte(tc.legacy), &want); err != nil {
				t.Fatalf("bad test fixture: %v", err)
			}
			if err := json.Unmarshal(got, &have); err != nil {
				t.Fatalf("re-marshaled JSON is invalid: %v", err)
			}
			if !reflect.DeepEqual(want, have) {
				t.Errorf("status JSON changed across the round trip\nwant: %v\n got: %v", want, have)
			}
		})
	}
}

func TestCampaignItemHelpers(t *testing.T) {
	nodes := []RotateSsdProxyNodeState{
		{CampaignItem: CampaignItem{Phase: CampaignPhaseDone}},
		{CampaignItem: CampaignItem{Phase: CampaignPhaseSkipped}},
		{CampaignItem: CampaignItem{Phase: CampaignPhaseInFlight}},
		{CampaignItem: CampaignItem{Phase: CampaignPhasePending}},
	}
	if got := indexOfPhase(nodes, CampaignPhaseInFlight); got != 2 {
		t.Errorf("indexOfPhase(InFlight) = %d, want 2", got)
	}
	if got := indexOfPhase(nodes[:2], CampaignPhaseInFlight); got != -1 {
		t.Errorf("indexOfPhase on a slice without it = %d, want -1", got)
	}
	if got := countDoneOrSkipped(nodes); got != 2 {
		t.Errorf("countDoneOrSkipped = %d, want 2", got)
	}

	containers := []MigrateToDriveSharingContainerState{{CampaignItem: CampaignItem{Phase: CampaignPhasePending}}}
	if got := indexOfPhase(containers, CampaignPhasePending); got != 0 {
		t.Errorf("indexOfPhase on container states = %d, want 0", got)
	}
}
