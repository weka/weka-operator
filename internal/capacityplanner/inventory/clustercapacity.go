package inventory

import (
	"fmt"
	"slices"
	"strings"

	weka "github.com/weka/weka-operator/pkg/weka-k8s-api/api/v1alpha1"

	"github.com/weka/weka-operator/internal/capacityplanner"
	"github.com/weka/weka-operator/internal/config"
	"github.com/weka/weka-operator/internal/controllers/allocator"
)

// ClusterCapacityTarget is the protection scheme and desired capacity the planner gets for a
// clusterCapacity cluster. The operator and weka-capacity plan both build their input here, so a dry run
// plans what the operator would.
func ClusterCapacityTarget(spec *weka.WekaClusterSpec) (capacityplanner.ProtectionScheme, capacityplanner.DesiredCapacity, error) {
	// A spec value of 0 falls back to the Helm-level default, as admission and FormCluster resolve it.
	sw, rl, hs := config.Config.DriveSharing.EffectiveProtection(spec.StripeWidth, spec.RedundancyLevel, spec.HotSpare)
	s := capacityplanner.ProtectionScheme{StripeWidth: sw, RedundancyLevel: rl, HotSpare: hs}
	capGiB, err := spec.Dynamic.GetClusterCapacityGiB()
	if err != nil {
		return s, capacityplanner.DesiredCapacity{}, err
	}
	raw := capacityplanner.RawCapacityGiB(capGiB, sw, rl, hs)
	tlcRaw, qlcRaw := weka.GetTlcQlcCapacity(raw, allocator.DriveTypesRatioOrDefault(spec.Dynamic))
	return s, capacityplanner.DesiredCapacity{
		TlcRawGiB:         tlcRaw,
		QlcRawGiB:         qlcRaw,
		ComputeContainers: spec.Dynamic.ComputeContainers, // 0 == unset (auto-derive), as the next three
		ComputeCores:      spec.Dynamic.ComputeCores,
		DriveContainers:   spec.Dynamic.DriveContainers,
		DriveCores:        spec.Dynamic.DriveCores,
	}, nil
}

// UnscheduledDeferral is why the operator does not plan at all while one of the cluster's drive containers
// has no node ("" when none): the live failure-domain set is temporarily reduced, and planning against it
// would concentrate capacity onto the survivors. Capacity is gauged via DriveContainerCapacities so a
// Spec.DriveCapacity/NumDrives-only container also defers.
func UnscheduledDeferral(own []*weka.WekaContainer) string {
	for _, c := range own {
		if c.Spec.Mode != weka.WekaContainerModeDrive {
			continue
		}
		if tlc, qlc := DriveContainerCapacities(c); tlc == 0 && qlc == 0 {
			continue // carries no planner capacity — its (un)scheduling cannot distort capacity math
		}
		if c.IsMarkedForDeletion() || c.IsDeletingState() || c.IsDestroyingState() {
			continue // leaving — do not let it stall planning
		}
		if c.Status.NodeAffinity == "" {
			return fmt.Sprintf("deferring clusterCapacity planning: drive container %s is unscheduled (pod (re)scheduling); will retry once it settles", c.Name)
		}
	}
	return ""
}

// DeletionDeferral is why the operator waits instead of reporting an infeasible plan ("" when it does not
// wait): the plan is blocked only by nodes still hosting this cluster's drive containers being deleted.
// after is the plan with those nodes counted as available and the dying pods' CPU, hugepages and memory
// given back, which is what the operator plans once they are gone.
func DeletionDeferral(desired capacityplanner.DesiredCapacity, s capacityplanner.ProtectionScheme,
	existingDrives []capacityplanner.ExistingContainer, existingCompute []capacityplanner.ExistingComputeContainer,
	nodeInv []capacityplanner.NodeCapacity, computeNodes map[string]bool, cons *capacityplanner.CapacityConstraints,
	own []*weka.WekaContainer,
) (msg string, after capacityplanner.CapacityPlan) {
	freed := slices.Clone(nodeInv)
	anyDeleting := false
	for i := range freed {
		n := &freed[i]
		if !n.HasDeletingDriveContainer {
			continue
		}
		anyDeleting = true
		n.HasDeletingDriveContainer = false
		n.AllocatableCPU += n.ReclaimableCPU
		n.AvailableHugepagesMiB += n.ReclaimableHugepagesMiB
		n.AvailableMemoryMiB += n.ReclaimableMemoryMiB
	}
	if !anyDeleting {
		return "", after
	}
	if after = capacityplanner.PlanCapacity(desired, s, existingDrives, existingCompute, freed, computeNodes, cons); after.Infeasible != "" {
		return "", after
	}
	var deleting []string
	for _, c := range own {
		if IsDeletingDriveContainer(c) && c.GetNodeAffinity() != "" {
			deleting = append(deleting, fmt.Sprintf("%s on %s", c.Name, c.GetNodeAffinity()))
		}
	}
	return fmt.Sprintf("deferring clusterCapacity planning: waiting for drive container(s) %s to finish deleting before placing replacements",
		strings.Join(deleting, ", ")), after
}

// V1ProxySkipSummary names the nodes kept out of an infeasible plan only because their ssdproxy is still
// v1 under a v2 cluster image, which the infeasible reason alone does not show.
func V1ProxySkipSummary(skips map[string]string) string {
	v1 := ProxyVersionMismatch(false, true)
	var nodes []string
	for node, reason := range skips {
		if reason == v1 {
			nodes = append(nodes, node)
		}
	}
	if len(nodes) == 0 {
		return ""
	}
	slices.Sort(nodes)
	const maxNamed = 5
	named := strings.Join(nodes[:min(maxNamed, len(nodes))], ", ")
	if len(nodes) > maxNamed {
		named += ", ..."
	}
	return fmt.Sprintf("; %d nodes skipped: ssdproxy v1, run migrate-to-ssdproxy-v2 first (%s)", len(nodes), named)
}
