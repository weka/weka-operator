package operations

import (
	weka "github.com/weka/weka-operator/pkg/weka-k8s-api/api/v1alpha1"
)

// Campaign state for migrate-to-ssdproxy-v2, JSON-marshaled into status.result at runtime. It lives
// here rather than in pkg/weka-k8s-api since no CRD schema field references it.

// Sub-phases of an InFlight node, in the order they are traversed. Each is persisted before it acts.
const (
	SsdProxyV2SubPhaseDeactivating = "Deactivating"
	SsdProxyV2SubPhaseResetting    = "Resetting"
	SsdProxyV2SubPhaseSigning      = "Signing"
	SsdProxyV2SubPhaseUpgrading    = "Upgrading"
	SsdProxyV2SubPhaseActivating   = "Activating"
	SsdProxyV2SubPhaseVerify       = "Verify"
)

// MigrateToSsdProxyV2Result is the campaign state, written to status.result as JSON each cycle.
type MigrateToSsdProxyV2Result struct {
	Total       int                            `json:"total"`
	Done        int                            `json:"done"`
	CurrentNode string                         `json:"currentNode,omitempty"`
	Nodes       []MigrateToSsdProxyV2NodeState `json:"nodes"`
	Blocked     []ClusterVerdict               `json:"blocked,omitempty"`
	CampaignStatus
}

// MigrateToSsdProxyV2NodeState tracks one node. Serials and Tenants are recorded at the gate, before
// the first mutation: the shared-drives annotation they come from is stripped moments later.
type MigrateToSsdProxyV2NodeState struct {
	Node      weka.NodeName      `json:"node"`
	ProxyName string             `json:"proxyName"`
	SubPhase  string             `json:"subPhase,omitempty"`
	Serials   []string           `json:"serials,omitempty"`
	Tenants   []SsdProxyV2Tenant `json:"tenants,omitempty"`
	CampaignItem
	ChildSignState
}

// SsdProxyV2Tenant is one cluster's drive container on the node being migrated.
type SsdProxyV2Tenant struct {
	ClusterNamespace string `json:"clusterNamespace"`
	ClusterName      string `json:"clusterName"`
	Container        string `json:"container"`
	ContainerID      int    `json:"containerID"`
}
