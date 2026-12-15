package operations

import (
	weka "github.com/weka/weka-operator/pkg/weka-k8s-api/api/v1alpha1"
)

// Campaign state for migrate-to-drive-sharing, JSON-marshaled into status.result at runtime. It
// lives here rather than in pkg/weka-k8s-api since no CRD schema field references it.

// Sub-phases of an InFlight container, in the order they are traversed. Persisted so the state is
// re-derivable after an operator restart.
const (
	MigrateDriveSharingSubPhaseGate      = "Gate"
	MigrateDriveSharingSubPhaseDraining  = "Draining"
	MigrateDriveSharingSubPhaseSigning   = "Signing"
	MigrateDriveSharingSubPhaseProxy     = "Proxy"
	MigrateDriveSharingSubPhaseRejoining = "Rejoining"
)

// Where a container's recorded drive capacity came from, since the two sources can disagree.
const (
	MigrateDriveSharingCapacityFromWeka       = "weka"
	MigrateDriveSharingCapacityFromAnnotation = "annotation"
)

// MigrateToDriveSharingResult is the campaign state, written to status.result as JSON each cycle.
type MigrateToDriveSharingResult struct {
	Cluster    string                                `json:"cluster"`
	Total      int                                   `json:"total"`
	Done       int                                   `json:"done"`
	Current    string                                `json:"current,omitempty"`
	Containers []MigrateToDriveSharingContainerState `json:"containers"`

	OldTotalBytes    int64 `json:"oldTotalBytes,omitempty"`
	NewTotalBytes    int64 `json:"newTotalBytes,omitempty"`
	ProvisionedBytes int64 `json:"provisionedBytes,omitempty"`
	// CapacityChecked latches the one-off capacity sanity check so it is not re-run (and its
	// shrink warning not re-emitted) once it has passed.
	CapacityChecked bool `json:"capacityChecked,omitempty"`
	// CapacityRefusalWarned keeps the capacity refusal to one event per operation, independent of
	// other parks setting BlockedSince.
	CapacityRefusalWarned bool `json:"capacityRefusalWarned,omitempty"`

	Blocked []ClusterVerdict `json:"blocked,omitempty"`
	CampaignStatus
}

// MigrateToDriveSharingContainerState tracks one exclusive drive container's migration. Serials,
// DriveUuids and CapacityBytes are recorded before the first mutation, because the container object
// they come from is deleted moments later and is the only place they exist.
type MigrateToDriveSharingContainerState struct {
	Node      weka.NodeName `json:"node"`
	Container string        `json:"container"`
	SubPhase  string        `json:"subPhase,omitempty"`

	Serials        []string `json:"serials,omitempty"`
	DriveUuids     []string `json:"driveUuids,omitempty"`
	CapacityBytes  int64    `json:"capacityBytes,omitempty"`
	CapacitySource string   `json:"capacitySource,omitempty"`

	Replacement string `json:"replacement,omitempty"`
	// ProxyRestarted records that this campaign already deleted the node's ssdproxy pod, so the
	// Proxy sub-phase verifies recovery instead of restarting it again.
	ProxyRestarted bool `json:"proxyRestarted,omitempty"`

	CampaignItem
	ChildSignState
}
