package operations

import (
	weka "github.com/weka/weka-operator/pkg/weka-k8s-api/api/v1alpha1"
)

// These types are the rotate-ssdproxy campaign's cross-reconcile state, JSON-marshaled into
// status.result at runtime. They live here, not in pkg/weka-k8s-api, since nothing in the CRD
// schema references them as a struct field.

// RotateSsdProxyResult is the rotate-ssdproxy campaign state, written to status.result as JSON
// each cycle. It is the framework's cross-reconcile state mechanism for this operation.
type RotateSsdProxyResult struct {
	TargetImage string                    `json:"targetImage"`
	Total       int                       `json:"total"`
	Done        int                       `json:"done"`
	CurrentNode string                    `json:"currentNode,omitempty"`
	Nodes       []RotateSsdProxyNodeState `json:"nodes"`
	Blocked     []ClusterVerdict          `json:"blocked,omitempty"`
	CampaignStatus
}

// RotateSsdProxyNodeState tracks one node's progress through the rotation campaign.
type RotateSsdProxyNodeState struct {
	Node          weka.NodeName `json:"node"`
	ProxyName     string        `json:"proxyName"`
	PreviousImage string        `json:"previousImage,omitempty"`
	Image         string        `json:"image,omitempty"`
	CampaignItem
}
