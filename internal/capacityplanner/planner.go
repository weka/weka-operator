package capacityplanner

import (
	"cmp"
	"fmt"
	"maps"
	"math"
	"slices"
	"sort"
	"strings"

	weka "github.com/weka/weka-operator/pkg/weka-k8s-api/api/v1alpha1"

	"github.com/weka/weka-operator/pkg/util"
)

// Pure clusterCapacity planner (no k8s client): given a desired per-pool target, protection scheme,
// existing drive containers and per-node headroom, returns the containers to GROW/CREATE so capacity
// spreads evenly across at least minFdNum failure domains. TLC and QLC are planned as INDEPENDENT pools;
// same-node results are merged into mixed containers.

// ProtectionScheme is the cluster's data+parity+hot-spare layout.
type ProtectionScheme struct {
	StripeWidth     int
	RedundancyLevel int
	HotSpare        int
}

// MinFdNum is the minimum number of failure domains drive capacity must spread across.
func (p ProtectionScheme) MinFdNum() int { return p.StripeWidth + p.RedundancyLevel + p.HotSpare }

// MinProtectionFloor is the minimum accepted stripeWidth/redundancyLevel/hotSpare: 3+2+0 in production,
// or 2+1+0 under AllowSingleParity — a single parity chunk leaves a stripe unprotected during rebuild,
// so that floor must stay QA/test only.
func MinProtectionFloor(allowSingleParity bool) (stripeWidth, redundancyLevel, hotSpare int) {
	if allowSingleParity {
		return 2, 1, 0
	}
	return 3, 2, 0
}

// DesiredCapacity is the per-pool RAW target (usable already inflated by RawCapacityGiB and split by
// driveTypesRatio via weka.GetTlcQlcCapacity).
type DesiredCapacity struct {
	TlcRawGiB int
	QlcRawGiB int
	// ComputeContainers / ComputeCores: explicit spec sizing (0 == auto-derive from TLC drive cores).
	ComputeContainers int
	ComputeCores      int
	// DriveContainers / DriveCores: explicit spec sizing (0 == auto-derive); when set, honored exactly
	// and infeasible rather than silently ignored. DriveContainers is the exact container (failure domain)
	// count; each pool fills the chosen FDs that have its drive type (pinnedDriveFds).
	// DriveCores is the fixed per-container core count.
	DriveContainers int
	DriveCores      int
}

// CapacityConstraints bundles the immutable sizing knobs. Per-core capacity caps come from config.
type CapacityConstraints struct {
	TlcCapacityPerCoreGiB int
	QlcCapacityPerCoreGiB int
	MinChunkSizeGiB       int
	// EnforceMinDrivesPerTypePerCore mirrors the allocator's per-type minimum (see MinCapacityShortfall).
	EnforceMinDrivesPerTypePerCore bool
	// MaxVirtualDrivesPerCore is the allocator's limit on a container's virtual drives per core.
	MaxVirtualDrivesPerCore int
	// ImbalanceFactor gates the heterogeneous "balanced fresh" growth fallback (detectImbalance): when a
	// fresh per-FD chunk would be >= ImbalanceFactor × the existing per-FD average, abandon the dwarfed
	// existing FDs for a fresh uniform layout instead. <= 0 disables the fallback.
	ImbalanceFactor float64
	// Drive-pod resource coefficients (MiB), mirroring resources/pod.go, for the per-node headroom gate.
	HugepagesPerCoreMiB int
	MemoryBaseMiB       int
	MemoryPerCoreMiB    int
	// DPDK base hugepages added per core; the node-fit gate must include it or it under-reserves and the
	// scheduler rejects co-located pools (Insufficient hugepages-2Mi). 0 keeps pure config defaults.
	DriveDpdkPerCoreMiB   int
	ComputeDpdkPerCoreMiB int
	// MaxCoresPerContainer caps per-container cores for both drive and compute containers in both
	// planners (0 disables; real per-node headroom still binds). Hugepages ratios/cap mirror
	// ComputeCapacityBasedHugepages so the planner agrees with the container controller's sizing.
	MaxCoresPerContainer     int
	ComputeHugepagesTlcRatio int
	ComputeHugepagesQlcRatio int
	ComputeMaxHugepagesMiB   int
	// Compute:drive core ratios: requiredComputeCores = max(totalDriveCores, ceil(tlcRatio*tlcCores +
	// qlcRatio*qlcCores)) — total drive cores is a HARD 1:1 floor no ratio can undercut. The
	// drive-sharing pair applies to clusterCapacity/containerCapacity; FullDrives... to the act-as-daemonset sizing in wekacluster/daemonset.go.
	ComputeToTlcDriveCoreRatio        float64
	ComputeToQlcDriveCoreRatio        float64
	FullDrivesComputeToDriveCoreRatio float64
	// AllowInPlaceGrowth permits extending/converting EXISTING containers in place. When false, fresh
	// placement excludes every node already hosting any drive container (new capacity only lands on
	// empty nodes); mirrors the container-level NeedsDrivesToAllocate() gate.
	AllowInPlaceGrowth bool
	// MinGrowthFraction: minimum relative per-container grow (target-cur)/cur to grow in place, else
	// skipped. 0 is treated as the 0.2 default at use sites.
	MinGrowthFraction float64
	// MaxOverProvisionFraction is the max fraction a pool's create-new may overshoot desiredRaw.
	MaxOverProvisionFraction float64
	// CapacityDeadbandFraction is the relative shortfall (desired-current)/desired below which pool
	// growth is ignored (see CapacityShort). 0 disables the deadband (strict current < desired).
	CapacityDeadbandFraction float64
	// AllowSingleParity relaxes the protection floor to 2+1+0 (see MinProtectionFloor). QA/test only.
	AllowSingleParity bool
	// CpuPolicy is the target cpuPolicy for FRESH containers, combined with each node's IsHt/
	// FullPcpusOnly to project physical CPU (see cpuModel in cpu.go). Empty resolves to dedicated_ht on
	// HT nodes, where a data core costs 2 physical CPUs.
	CpuPolicy weka.CpuPolicy
	// The cluster template's per-pod settings beyond cores (see allocator.ApplyClusterSpecOverrides): extra
	// cores, added memory, and an explicit per-container hugepages figure (0 = the formula).
	DriveExtraCores, ComputeExtraCores                   int
	DriveAdditionalMemoryMiB, ComputeAdditionalMemoryMiB int
	DriveHugepagesMiB, ComputeHugepagesMiB               int

	// fitBySummedRoom fits an FD by its hosts' summed room instead of each host's even share; placement
	// then rolls back an FD whose hosts cannot split it. Set only by PlanCapacity's fallback.
	fitBySummedRoom bool
}

// ExistingContainer is the planner's view of one of THIS cluster's healthy drive containers.
// TlcGiB/QlcGiB come from the SPEC, not realized allocation, so an in-flight drive-add isn't re-grown.
type ExistingContainer struct {
	Name        string
	Node        string // GetNodeAffinity(); "" when unknown
	FDValue     string
	TlcGiB      int
	QlcGiB      int
	NumCores    int
	Unscheduled bool // pod not yet scheduled — counted as committed capacity but not grown
	// VirtualDrives is how many virtual drives it holds; a grow gets only the drive slots left, and adds per
	// type its new capacity less what that type's drives already hold.
	VirtualDrives                    int
	AllocatedTlcGiB, AllocatedQlcGiB int
}

// ExistingComputeContainer is the planner's view of one of THIS cluster's healthy compute containers;
// only node pin and resource footprint matter (no drive capacity or failure domain).
type ExistingComputeContainer struct {
	Name         string
	Node         string // GetNodeAffinity(); "" when unknown
	NumCores     int
	ExtraCores   int
	HugepagesMiB int
	Unscheduled  bool
}

// ContainerGrowth is an existing container to edit in place (capacity only ever increases).
type ContainerGrowth struct {
	Name      string `json:"name"`
	NewTlcGiB int    `json:"newTlcGiB"`
	NewQlcGiB int    `json:"newQlcGiB"`
	NewCores  int    `json:"newCores"`
}

// NewContainer is a drive container to create, pinned to Node, in failure domain FDValue.
type NewContainer struct {
	Node     string                `json:"node"`
	FDValue  string                `json:"fdValue"`
	TlcGiB   int                   `json:"tlcGiB"`
	QlcGiB   int                   `json:"qlcGiB"`
	NumCores int                   `json:"numCores"`
	Ratio    *weka.DriveTypesRatio `json:"ratio"`
	Type     string                `json:"type"` // tlc / qlc / mixed
}

// CapacityPlan is the planner output.
type CapacityPlan struct {
	Grow               []ContainerGrowth
	Create             []NewContainer
	TotalTlcDriveCores int
	// TotalQlcDriveCores: always 0 for act-as-daemonset clusters (TLC-only by construction).
	TotalQlcDriveCores int
	// RequiredComputeCores: compute-core total this plan must supply. See RequiredComputeCores.
	RequiredComputeCores int
	// ComputeContainers / ComputeCores: node-core-aware compute sizing derived from TLC drive cores
	// (1:1) bounded by per-node headroom. Zero when not in clusterCapacity mode.
	ComputeContainers int
	ComputeCores      int
	// ComputeNodes are the specific nodes reserved for compute, len == ComputeContainers, so callers
	// don't pin compute onto a drive-pinned node lacking post-drive hugepages for both.
	ComputeNodes []string
	// ComputeLayout is the PER-CONTAINER compute layout. HETEROGENEOUS when an existing pinned compute
	// can't grow to the uniform target: it's FROZEN at its current size and the deficit covered by extra
	// containers elsewhere. Downstream MUST prefer this over the uniform fields when non-empty.
	ComputeLayout []ComputeContainerSpec
	// Warnings are fleet-wide compute-layout advisories: a condition that can hit several nodes in one
	// pass is reported once, naming every affected node.
	Warnings     []string
	ShrinkEvents []string
	// OverProvisions: per-pool advisories that a uniform failure-domain size lands slightly above
	// desiredRaw (within MaxOverProvisionFraction). Emitted separately from Warnings.
	OverProvisions []string
	Infeasible     string
	// Infeasibility is the structured form of Infeasible; nil when feasible.
	Infeasibility *InfeasibilityReport
}

// ComputeContainerSpec is one compute container in the planner's per-container layout: the node it is
// pinned to, its core count and its hugepages (MiB). Frozen existing computes carry their CURRENT
// cores/hugepages; grown/new/compensating containers carry the planner-derived values.
type ComputeContainerSpec struct {
	Node         string
	NumCores     int
	HugepagesMiB int
}

// poolKind identifies which independent pool is being planned.
type poolKind int

const (
	poolTLC poolKind = iota
	poolQLC
)

func (p poolKind) String() string {
	if p == poolQLC {
		return "QLC"
	}
	return "TLC"
}

// perCoreCap returns the per-core capacity ceiling for a pool.
func perCoreCap(p poolKind, cons *CapacityConstraints) int {
	if p == poolTLC {
		return cons.TlcCapacityPerCoreGiB
	}
	return cons.QlcCapacityPerCoreGiB
}

// nodeState tracks a node's remaining headroom as the planner consumes it across both pools.
type nodeState struct {
	nc      NodeCapacity
	tlcFree int
	qlcFree int
	// coresFree is remaining PHYSICAL CPU (seeded from AllocatableCPU); data cores convert to physical
	// CPU via cpuCost/dataCoresFit (e.g. 2 physical CPUs/core on HT under dedicated_ht). See cpu.go.
	coresFree    int
	hugepagesMiB int
	memoryMiB    int
	// hasDeletingDriveContainer mirrors NodeCapacity.HasDeletingDriveContainer; see freshIneligibleReason.
	hasDeletingDriveContainer bool
}

// topo returns the node's CPU topology for the cpu.go conversion helpers.
func (ns *nodeState) topo() NodeCPUTopology {
	return NodeCPUTopology{IsHt: ns.nc.IsHt, FullPcpusOnly: ns.nc.FullPcpusOnly}
}

// cpuCost returns the PHYSICAL CPU a container of dataCores reserves under cpuPolicy. includeBase adds
// the per-container management core and extraCores (once per NEW container).
func (ns *nodeState) cpuCost(policy weka.CpuPolicy, extraCores, dataCores int, includeBase bool) int {
	perCore, base := cpuModel(policy, ns.topo(), extraCores)
	c := perCore * dataCores
	if includeBase {
		c += base
	}
	return c
}

// dataCoresFit returns how many DATA cores still fit in remaining physical CPU under policy.
func (ns *nodeState) dataCoresFit(policy weka.CpuPolicy, extraCores int, includeBase bool) int {
	return ns.dataCoresCapacity(policy, extraCores, 0, includeBase)
}

// dataCoresCapacity is dataCoresFit plus extraCPU physical CPU reclaimed from a container the caller
// will keep hosting (a frozen/grown existing compute); extraCPU=0 reduces to plain headroom.
func (ns *nodeState) dataCoresCapacity(policy weka.CpuPolicy, extraCores, extraCPU int, includeBase bool) int {
	perCore, base := cpuModel(policy, ns.topo(), extraCores)
	avail := ns.coresFree + extraCPU
	if includeBase {
		avail -= base
	}
	if avail < 0 || perCore <= 0 {
		return 0
	}
	return avail / perCore
}

func (ns *nodeState) poolFree(p poolKind) int {
	if p == poolTLC {
		return ns.tlcFree
	}
	return ns.qlcFree
}

// nodeHeadroom returns the max capacity of pool p the node can still host: the min of its drive, core,
// hugepages and memory budgets converted to pool capacity. includeBase reserves per-container base
// memory (true for a NEW container).
func (ns *nodeState) nodeHeadroom(p poolKind, cons *CapacityConstraints, includeBase bool) int {
	h, _ := ns.nodeHeadroomBinding(p, cons, includeBase)
	return h
}

// nodeHeadroomBinding is nodeHeadroom plus the binding (tightest) dimension name, used to explain why a
// node was rejected as an FD candidate.
func (ns *nodeState) nodeHeadroomBinding(p poolKind, cons *CapacityConstraints, includeBase bool) (headroom int, binding string) {
	perCap := perCoreCap(p, cons)
	if perCap <= 0 {
		return 0, "pool disabled"
	}
	headroom, binding = ns.poolFree(p), "drive capacity"
	// coresFree is physical CPU; convert to drive DATA cores before comparing as pool capacity.
	if coreCap := ns.dataCoresFit(cons.CpuPolicy, cons.DriveExtraCores, includeBase) * perCap; coreCap < headroom {
		headroom, binding = coreCap, "cores"
	}
	if hpPerCore, hpBase := cons.driveHugepagesModel(); hpPerCore > 0 || hpBase > 0 {
		hp, hpCap := ns.hugepagesMiB, headroom
		if includeBase {
			hp -= hpBase
		}
		if hp < 0 {
			hpCap = 0
		} else if hpPerCore > 0 {
			hpCap = (hp / hpPerCore) * perCap
		}
		if hpCap < headroom {
			headroom, binding = hpCap, "hugepages"
		}
	}
	if cons.MemoryPerCoreMiB > 0 {
		mem := ns.memoryMiB
		if includeBase {
			mem -= cons.driveMemoryBaseMiB()
		}
		if memCap := (mem / cons.MemoryPerCoreMiB) * perCap; memCap < headroom {
			headroom, binding = memCap, "memory"
		}
	}
	if headroom < 0 {
		headroom = 0
	}
	return headroom, binding
}

// consume decrements the node's budgets for placing gGiB of pool p. includeBase charges the
// per-container base memory once (for a newly created container).
func (ns *nodeState) consume(p poolKind, gGiB int, cons *CapacityConstraints, includeBase bool) {
	cores := util.CeilDiv(gGiB, perCoreCap(p, cons))
	if p == poolTLC {
		ns.tlcFree -= gGiB
	} else {
		ns.qlcFree -= gGiB
	}
	ns.coresFree -= ns.cpuCost(cons.CpuPolicy, cons.DriveExtraCores, cores, includeBase)
	hpPerCore, hpBase := cons.driveHugepagesModel()
	ns.hugepagesMiB -= cores * hpPerCore
	ns.memoryMiB -= cores * cons.MemoryPerCoreMiB
	if includeBase {
		ns.hugepagesMiB -= hpBase
		ns.memoryMiB -= cons.driveMemoryBaseMiB()
	}
}

// unconsume reverses a consume of gGiB of pool p (rolls back a fresh-FD placement that couldn't reach
// the uniform level); must mirror consume exactly.
func (ns *nodeState) unconsume(p poolKind, gGiB int, cons *CapacityConstraints, includeBase bool) {
	cores := util.CeilDiv(gGiB, perCoreCap(p, cons))
	if p == poolTLC {
		ns.tlcFree += gGiB
	} else {
		ns.qlcFree += gGiB
	}
	ns.coresFree += ns.cpuCost(cons.CpuPolicy, cons.DriveExtraCores, cores, includeBase)
	hpPerCore, hpBase := cons.driveHugepagesModel()
	ns.hugepagesMiB += cores * hpPerCore
	ns.memoryMiB += cores * cons.MemoryPerCoreMiB
	if includeBase {
		ns.hugepagesMiB += hpBase
		ns.memoryMiB += cons.driveMemoryBaseMiB()
	}
}

// reserveCores charges `cores` extra cores (and their hugepages/memory) against the node, returning
// false without mutating anything when they do not fit. Used to account a pinned driveCores that
// exceeds the capacity-derived count, on top of what placement already consumed.
func (ns *nodeState) reserveCores(cores int, cons *CapacityConstraints) bool {
	if cores <= 0 {
		return true
	}
	hpPerCore, _ := cons.driveHugepagesModel()
	// No per-container base — already charged when the container was consumed.
	cpuNeed := ns.cpuCost(cons.CpuPolicy, 0, cores, false)
	if ns.coresFree < cpuNeed ||
		(hpPerCore > 0 && ns.hugepagesMiB < cores*hpPerCore) ||
		(cons.MemoryPerCoreMiB > 0 && ns.memoryMiB < cores*cons.MemoryPerCoreMiB) {
		return false
	}
	ns.coresFree -= cpuNeed
	ns.hugepagesMiB -= cores * hpPerCore
	ns.memoryMiB -= cores * cons.MemoryPerCoreMiB
	return true
}

// PlanCapacity computes the grow/create plan for both pools. It never shrinks or deletes; a pool whose
// desired is below current yields a ShrinkEvents message only. When a planned container is refused (the
// per-type minimum, its cores, or its node), a larger failure-domain count may pass (smaller containers need
// fewer cores, and a pool may land on other hosts), so the plan is retried with a raised floor; with no
// passing count the first plan and its message are returned.
func PlanCapacity(
	desired DesiredCapacity,
	scheme ProtectionScheme,
	existingDrives []ExistingContainer,
	existingCompute []ExistingComputeContainer,
	inventory []NodeCapacity,
	computeNodes map[string]bool,
	cons *CapacityConstraints,
) CapacityPlan {
	plan := planWithRetry(desired, scheme, existingDrives, existingCompute, inventory, computeNodes, cons)
	if plan.Infeasible == "" {
		return plan
	}
	// An FD whose hosts cannot split its share evenly is never chosen above. Choosing it by summed room
	// and rolling it back can still work: the other FDs may cover the target within the deadband.
	summed := *cons
	summed.fitBySummedRoom = true
	if alt := planWithRetry(desired, scheme, existingDrives, existingCompute, inventory, computeNodes, &summed); alt.Infeasible == "" {
		return alt
	}
	return plan
}

// planWithRetry is planCapacity with the raised-floor retry PlanCapacity describes.
func planWithRetry(
	desired DesiredCapacity,
	scheme ProtectionScheme,
	existingDrives []ExistingContainer,
	existingCompute []ExistingComputeContainer,
	inventory []NodeCapacity,
	computeNodes map[string]bool,
	cons *CapacityConstraints,
) CapacityPlan {
	first, short := planCapacity(desired, scheme, existingDrives, existingCompute, inventory, computeNodes, cons, 0, 0)
	// More failure domains never bring a pinned driveCores under the per-container limit.
	if short == "" || desired.DriveContainers > 0 ||
		(cons.MaxCoresPerContainer > 0 && desired.DriveCores > cons.MaxCoresPerContainer) {
		return first
	}
	// Spreading the other pool shrinks the containers' cores; spreading the short type as well can also
	// drop one of its own cores; and where the other pool can't spread, the short one alone may still. So for
	// a container short of one type the other pool's floor is raised first, then both, then the short pool's
	// alone; for "total", "drives" and "cores", both, then each pool alone. A raised floor can also move a
	// pool onto other hosts. The retry stops at three times minFdNum: every floor is a whole plan,
	// and on a large cluster planning every one takes seconds on each reconcile of an infeasible plan.
	states := newNodeStates(inventory)
	placeable := map[poolKind]int{
		poolTLC: poolPlaceableFds(poolTLC, existingDrives, states, cons),
		poolQLC: poolPlaceableFds(poolQLC, existingDrives, states, cons),
	}
	sets := [][]poolKind{{poolTLC, poolQLC}, {poolTLC}, {poolQLC}}
	for _, p := range []poolKind{poolTLC, poolQLC} {
		if short == p.String() {
			sets = [][]poolKind{{otherPool(p)}, {poolTLC, poolQLC}, {p}}
		}
	}
	// Floors are capped per pool as planCapacity caps them; a pair already planned, the first plan's
	// included, would repeat that plan.
	minFd := scheme.MinFdNum()
	tried := map[[2]int]bool{{minFd, minFd}: true}
	for _, set := range sets {
		// A pool with no target places nothing, so raising it only repeats the plan.
		raise := map[poolKind]bool{
			poolTLC: desired.TlcRawGiB > 0 && slices.Contains(set, poolTLC),
			poolQLC: desired.QlcRawGiB > 0 && slices.Contains(set, poolQLC),
		}
		for floor := minFd + 1; floor <= 3*minFd; floor++ {
			tlcFloor, qlcFloor := 0, 0
			if raise[poolTLC] {
				tlcFloor = floor
			}
			if raise[poolQLC] {
				qlcFloor = floor
			}
			key := [2]int{max(minFd, min(tlcFloor, placeable[poolTLC])), max(minFd, min(qlcFloor, placeable[poolQLC]))}
			if tried[key] {
				continue
			}
			tried[key] = true
			if plan, _ := planCapacity(desired, scheme, existingDrives, existingCompute, inventory, computeNodes, cons, tlcFloor, qlcFloor); plan.Infeasible == "" {
				return plan
			}
		}
	}
	return first
}

// newNodeStates is the working per-node headroom planning consumes, one entry per inventory node.
func newNodeStates(inventory []NodeCapacity) map[string]*nodeState {
	states := make(map[string]*nodeState, len(inventory))
	for i := range inventory {
		nc := &inventory[i]
		states[nc.NodeName] = &nodeState{
			nc:                        *nc,
			tlcFree:                   nc.TlcGiB,
			qlcFree:                   nc.QlcGiB,
			coresFree:                 nc.AllocatableCPU, // physical CPU remaining
			hugepagesMiB:              nc.AvailableHugepagesMiB,
			memoryMiB:                 nc.AvailableMemoryMiB,
			hasDeletingDriveContainer: nc.HasDeletingDriveContainer,
		}
	}
	return states
}

// planCapacity plans with at least tlcFloor / qlcFloor failure domains for each pool; shortType is the
// MinCapacityShortfall binding ("TLC", "QLC", "total" or "drives") when a new container fails it, and
// "cores" when a container is refused for its cores or its node (or "TLC"/"QLC" when that type would also
// be short at the cores it could get).
func planCapacity(
	desired DesiredCapacity,
	scheme ProtectionScheme,
	existingDrives []ExistingContainer,
	existingCompute []ExistingComputeContainer,
	inventory []NodeCapacity,
	computeNodes map[string]bool,
	cons *CapacityConstraints,
	tlcFloor, qlcFloor int,
) (plan CapacityPlan, shortType string) {
	minSW, minRL, minHS := MinProtectionFloor(cons.AllowSingleParity)
	if scheme.StripeWidth < minSW || scheme.RedundancyLevel < minRL || scheme.HotSpare < minHS {
		setInfeasible(&plan, &InfeasibilityReport{
			Reason: fmt.Sprintf("clusterCapacity requires stripeWidth>=%d, redundancyLevel>=%d, hotSpare>=%d (got sw=%d rl=%d hs=%d)",
				minSW, minRL, minHS, scheme.StripeWidth, scheme.RedundancyLevel, scheme.HotSpare),
			Binding: "protection",
			Fixes:   fixesProtection(minSW, minRL, minHS),
		})
		return plan, ""
	}
	minFd := scheme.MinFdNum()

	states := newNodeStates(inventory)

	// Inventory headroom is already net of every weka container (all clusters, all modes, compute
	// included) charged once at inventory build time, so drive FDs already steer away from
	// compute-saturated nodes. This cluster's own compute is re-validated/grown in planCompute, charging
	// only its growth delta.

	// Accumulators merged across pools.
	growth := map[string]*ContainerGrowth{} // by container name
	newByNode := map[string]*NewContainer{} // by node name

	// Plan the more spatially-constrained pool first (fewer capable nodes) so the flexible pool can
	// co-locate onto the same nodes as a mixed container — co-location only works in that direction. A
	// tie keeps TLC first for determinism.
	type poolPlan struct {
		p       poolKind
		desired int
		pinned  map[string]struct{}
	}
	pools := []poolPlan{
		{poolTLC, desired.TlcRawGiB, nil},
		{poolQLC, desired.QlcRawGiB, nil},
	}
	if desired.TlcRawGiB > 0 && desired.QlcRawGiB > 0 &&
		countPoolCapableNodes(states, poolNodeUsed(existingDrives, poolQLC), poolQLC) <
			countPoolCapableNodes(states, poolNodeUsed(existingDrives, poolTLC), poolTLC) {
		pools[0], pools[1] = pools[1], pools[0]
	}

	// Explicit driveContainers (0 == auto): choose the failure domains up front; each pool then fills the
	// chosen ones that carry it. A choice that cannot work fails fast before placing anything.
	if desired.DriveContainers > 0 {
		pinned, refused := pinnedDriveFds(desired, minFd, []poolKind{pools[0].p, pools[1].p}, existingDrives, states, cons)
		if refused != nil {
			setInfeasible(&plan, refused)
			return plan, ""
		}
		for i := range pools {
			pools[i].pinned = pinned[pools[i].p]
		}
	}
	// A raised floor is capped per pool by the FDs it can use, so a pool with fewer of them still plans.
	floors := map[poolKind]int{poolTLC: tlcFloor, poolQLC: qlcFloor}
	for p, floor := range floors {
		if floor > 0 {
			floors[p] = min(floor, poolPlaceableFds(p, existingDrives, states, cons))
		}
	}
	for _, pp := range pools {
		poolMinFd := max(minFd, floors[pp.p])
		planPool(pp.p, pp.desired, poolMinFd, pp.pinned, existingDrives, states, cons, growth, newByNode, &plan)
	}

	// Emit growth (only where capacity actually increased).
	growNames := make([]string, 0, len(growth))
	for name := range growth {
		growNames = append(growNames, name)
	}
	sort.Strings(growNames)
	current := make(map[string]ExistingContainer, len(existingDrives))
	for i := range existingDrives {
		current[existingDrives[i].Name] = existingDrives[i]
	}
	for _, name := range growNames {
		g := growth[name]
		if e := current[name]; g.NewTlcGiB == e.TlcGiB && g.NewQlcGiB == e.QlcGiB {
			delete(growth, name) // rolled back in placement; the cores totals read the container as it is
			continue
		}
		cores, _, reason, fixes := driveCoresFor(g.NewTlcGiB, g.NewQlcGiB, desired.DriveCores, cons)
		if reason != "" {
			setInfeasible(&plan, &InfeasibilityReport{Reason: reason, Binding: "driveCores", Fixes: fixes})
			return plan, coresShort(g.NewTlcGiB, g.NewQlcGiB, cons)
		}
		e := current[name]
		g.NewCores = max(cores, e.NumCores) // the operator never lowers a container's cores
		if ns := states[e.Node]; ns != nil {
			tlcAdd, qlcAdd := max(0, g.NewTlcGiB-e.AllocatedTlcGiB), max(0, g.NewQlcGiB-e.AllocatedQlcGiB)
			split, why := splitCores(&ns.nc, tlcAdd, qlcAdd, e.VirtualDrives, g.NewCores, desired.DriveCores > 0, cons)
			if why == "" && split > g.NewCores && !ns.reserveCores(split-g.NewCores, cons) {
				why = fmt.Sprintf("it needs %d cores for enough drive slots, and the node lacks the cores/hugepages/memory for them", split)
			}
			if why != "" {
				setInfeasible(&plan, &InfeasibilityReport{
					Reason: fmt.Sprintf("drive container %s on node %s: %s", name, e.Node, why), Binding: "drive capacity", Fixes: fixesDiskSplit(desired.DriveCores > 0),
				})
				return plan, "cores"
			}
			g.NewCores = split
		}
		if refused := driveHugepagesShort(g.NewCores, cons); refused != nil {
			setInfeasible(&plan, refused)
			return plan, "cores"
		}
		plan.Grow = append(plan.Grow, *g)
	}

	// Emit new containers (merged TLC+QLC per node → mixed).
	newNodes := make([]string, 0, len(newByNode))
	for node := range newByNode {
		newNodes = append(newNodes, node)
	}
	sort.Strings(newNodes)
	for _, node := range newNodes {
		n := newByNode[node]
		cores, refused, shortType := checkNewContainer(n, states[node], desired.DriveCores, cons)
		if refused != nil {
			setInfeasible(&plan, refused)
			if shortType == "" {
				shortType = "cores" // the node: smaller containers on more FDs may still pass
			}
			return plan, shortType
		}
		n.NumCores = cores
		n.Ratio = RatioFromCaps(n.TlcGiB, n.QlcGiB)
		n.Type = ratioTypeFromCaps(n.TlcGiB, n.QlcGiB)
		plan.Create = append(plan.Create, *n)
	}

	// Explicit driveContainers: the realized distinct drive-container/FD count (existing grown + new)
	// must match exactly. The per-pool targets already enforce this on a greenfield create; this guards
	// grow/merge topologies (e.g. TLC+QLC co-locating) against silently diverging from the request.
	if plan.Infeasible == "" && desired.DriveContainers > 0 {
		if got := distinctDriveFds(existingDrives, newByNode); got != desired.DriveContainers {
			setInfeasible(&plan, &InfeasibilityReport{
				Reason: fmt.Sprintf(
					"driveContainers=%d cannot be honored: the plan resolves to %d drive containers across the available failure domains",
					desired.DriveContainers, got),
				Binding: "driveContainers",
				Fixes:   fixesDriveContainers(got),
			})
			return plan, ""
		}
	}

	plan.TotalTlcDriveCores = totalTlcDriveCores(existingDrives, growth, newByNode, cons)
	plan.TotalQlcDriveCores = totalQlcDriveCores(existingDrives, growth, newByNode, cons)
	// fullDrives=false: PlanCapacity is the drive-sharing planner, so the per-pool TLC/QLC ratios apply.
	plan.RequiredComputeCores = RequiredComputeCores(plan.TotalTlcDriveCores, plan.TotalQlcDriveCores, false, cons)

	// Size compute from the post-drive per-node headroom. Skipped when drives are already infeasible.
	if plan.Infeasible == "" {
		planCompute(desired, scheme, existingCompute, computeNodes, states, cons, &plan)
	}
	return plan, ""
}

// checkNewContainer gives a new container its cores (driveCoresFor) and refuses it when the allocator
// would: below its per-type minimum, or, for a driveCores pinned above the derived count, when ns cannot
// host the extra cores (placement only reserved the derived ones; ns is charged for them). Grown
// containers are not checked here: the allocator skips its minimum on reallocation. shortType is what
// PlanCapacity's retry spreads by: the MinCapacityShortfall binding, or "cores" for its cores.
func checkNewContainer(n *NewContainer, ns *nodeState, pinnedCores int, cons *CapacityConstraints) (cores int, refused *InfeasibilityReport, shortType string) {
	cores, derived, reason, fixes := driveCoresFor(n.TlcGiB, n.QlcGiB, pinnedCores, cons)
	if reason != "" {
		// The per-type minimum at the cores it could get still says which pool to spread first.
		could := derived
		if cons.MaxCoresPerContainer > 0 {
			could = min(could, cons.MaxCoresPerContainer)
		}
		short, _ := MinCapacityShortfall(n.TlcGiB, n.QlcGiB, could, cons)
		if short != poolTLC.String() && short != poolQLC.String() {
			short = coresShort(n.TlcGiB, n.QlcGiB, cons)
		}
		return 0, &InfeasibilityReport{Reason: reason, Binding: "driveCores", Fixes: fixes}, short
	}
	if binding, needed := MinCapacityShortfall(n.TlcGiB, n.QlcGiB, cores, cons); binding != "" {
		binds, fixes := "drive capacity", []string(nil)
		if pinnedCores > derived {
			binds, fixes = "driveCores", []string{"lower driveCores or unset it to auto-size from capacity"}
		}
		if (binding == "TLC" || binding == "QLC") && n.TlcGiB > 0 && n.QlcGiB > 0 {
			fixes = append(fixes,
				fmt.Sprintf("raise the %s share of this cluster's driveTypesRatio", binding),
				"set the helm value driveSharing.enforceMinDrivesPerTypePerCore=false (applies to all clusters)")
		}
		fixes = append(fixes, "raise clusterCapacity so each drive container holds more")
		drives := fmt.Sprintf("%d virtual drives of %d GiB each", cores, cons.MinChunkSizeGiB)
		var need string
		switch binding {
		case "total":
			need = fmt.Sprintf("it needs at least %d GiB in total (%s)", needed, drives)
		case "drives":
			need = fmt.Sprintf("it needs %s, at least one of each type it holds, but its TLC and QLC split into %d TLC and %d QLC",
				drives, n.TlcGiB/cons.MinChunkSizeGiB, n.QlcGiB/cons.MinChunkSizeGiB)
		default:
			need = fmt.Sprintf("with enforceMinDrivesPerTypePerCore=true it needs at least %d GiB of %s (%s)", needed, binding, drives)
		}
		return 0, &InfeasibilityReport{
			Reason: fmt.Sprintf(
				"each new drive container would get %d GiB TLC + %d GiB QLC and %d drive cores; %s. Fix: %s",
				n.TlcGiB, n.QlcGiB, cores, need, strings.Join(fixes, "; or ")),
			Binding: binds,
			Fixes:   fixes,
		}, binding
	}
	if ns != nil {
		split, why := splitCores(&ns.nc, n.TlcGiB, n.QlcGiB, 0, cores, pinnedCores > 0, cons)
		if why != "" {
			return 0, &InfeasibilityReport{Reason: fmt.Sprintf("node %s: %s", n.Node, why), Binding: "drive capacity", Fixes: fixesDiskSplit(pinnedCores > 0)}, ""
		}
		cores = split
	}
	if refused := driveHugepagesShort(cores, cons); refused != nil {
		return 0, refused, ""
	}
	if ns != nil && !ns.reserveCores(cores-derived, cons) {
		fixes := []string{fmt.Sprintf("free cores/hugepages/memory on node %s", n.Node)}
		if pinnedCores > 0 {
			fixes = []string{fmt.Sprintf("lower driveCores (<=%d) or unset it to auto-size from capacity", derived), "or " + fixes[0]}
		}
		return 0, &InfeasibilityReport{
			Reason: fmt.Sprintf(
				"node %s cannot host %d drive cores for its %d GiB drive container (insufficient cores/hugepages/memory)",
				n.Node, cores, n.TlcGiB+n.QlcGiB),
			Binding: "driveCores",
			Fixes:   fixes,
		}, ""
	}
	return cores, nil, ""
}

// coresShort says which pool to keep in place when a container needs fewer cores: spreading the pool that
// needs more of them shrinks the container most without taking the other type below its per-type minimum.
func coresShort(tlcGiB, qlcGiB int, cons *CapacityConstraints) string {
	if tlcGiB == 0 || qlcGiB == 0 {
		return "cores"
	}
	if RequiredDriveCores(tlcGiB, 0, cons) <= RequiredDriveCores(0, qlcGiB, cons) {
		return poolTLC.String()
	}
	return poolQLC.String()
}

// driveHugepagesShort refuses a container whose cores need more hugepages than the template's explicit
// driveHugepages gives its pod, whatever set its cores (its capacity, a pinned driveCores, its drive slots).
func driveHugepagesShort(cores int, cons *CapacityConstraints) *InfeasibilityReport {
	need := DriveContainerHugepagesMiB(cores, 0, cons)
	if cons.DriveHugepagesMiB <= 0 || cons.DriveHugepagesMiB >= need {
		return nil
	}
	return &InfeasibilityReport{
		Reason:  fmt.Sprintf("driveHugepages=%d MiB is below the %d MiB a drive container's cores need (cores: %d)", cons.DriveHugepagesMiB, need, cores),
		Binding: "hugepages",
		Fixes:   []string{fmt.Sprintf("raise driveHugepages to at least %d MiB, or unset it", need), "or raise driveContainers so each container needs fewer cores"},
	}
}

// driveCoresFor returns a drive container's core count and the capacity-derived count it's based on.
// pinned is driveCores (0 == auto), a fixed count; a container needing more fails. cons.MaxCoresPerContainer
// is a hard per-container limit on both the derived and pinned count, so a target needing more cores than
// one container may hold must spread across more containers; fixes accompanies any reason.
func driveCoresFor(tlcGiB, qlcGiB, pinned int, cons *CapacityConstraints) (cores, derived int, reason string, fixes []string) {
	derived = RequiredDriveCores(tlcGiB, qlcGiB, cons)
	if cons.MaxCoresPerContainer > 0 && pinned > cons.MaxCoresPerContainer {
		reason = fmt.Sprintf("driveCores=%d is above the %d-core per-container limit", pinned, cons.MaxCoresPerContainer)
		return 0, derived, reason, []string{fmt.Sprintf("lower driveCores to <=%d, or unset it to auto-size from capacity", cons.MaxCoresPerContainer)}
	}
	if cons.MaxCoresPerContainer > 0 && derived > cons.MaxCoresPerContainer {
		reason = fmt.Sprintf(
			"a drive container of %d GiB (TLC %d + QLC %d) needs %d cores, above the %d-core per-container limit: "+
				"raise driveContainers so each container holds less capacity, or lower clusterCapacity",
			tlcGiB+qlcGiB, tlcGiB, qlcGiB, derived, cons.MaxCoresPerContainer)
		return 0, derived, reason, fixesMaxCoresPerContainer(cons.MaxCoresPerContainer)
	}
	if pinned <= 0 {
		return derived, derived, "", nil
	}
	if pinned < derived {
		reason = fmt.Sprintf(
			"driveCores=%d is too small for a drive container of %d GiB (TLC %d + QLC %d): it needs %d cores",
			pinned, tlcGiB+qlcGiB, tlcGiB, qlcGiB, derived)
		return 0, derived, reason, fixesDriveCores(derived)
	}
	return pinned, derived, "", nil
}

// planCompute sizes clusterCapacity's compute containers from the POST-drive per-node headroom (this plan's
// own drive placement/growth already netted out). Pods spread one-per-node across computeNodes, which may
// include diskless nodes and may overlap drive nodes (shared nodes draw from the post-drive remainder).
// Infeasibility here fails the whole plan before any drive container is created or grown.
func planCompute(
	desired DesiredCapacity,
	scheme ProtectionScheme,
	existingCompute []ExistingComputeContainer,
	computeNodes map[string]bool,
	states map[string]*nodeState,
	cons *CapacityConstraints,
	plan *CapacityPlan,
) {
	// nil computeNodes is a caller bug, not an empty set — fail loudly instead of sizing over nothing.
	if computeNodes == nil {
		setInfeasible(plan, &InfeasibilityReport{Reason: "internal: compute node set not provided", Pool: "compute"})
		return
	}

	nodes := make([]string, 0, len(computeNodes))
	for node, eligible := range computeNodes {
		if eligible && states[node] != nil {
			nodes = append(nodes, node)
		}
	}
	sort.Strings(nodes)

	// A node already hosting compute keeps hosting one; reclaim its existing CPU and memory footprint (netted
	// out of coresFree at inventory time) so capacity reflects the full container size, not the residual
	// sliver — else hmin in deriveComputeLayout gets dragged down and computes get recreated on fresh nodes
	// across passes (OP-348). hasExistingCompute also exempts these nodes from the hugepages gate below.
	existingComputeCPU := make(map[string]int, len(existingCompute))
	existingComputeMem := make(map[string]int, len(existingCompute))
	hasExistingCompute := make(map[string]bool, len(existingCompute))
	for i := range existingCompute {
		ec := &existingCompute[i]
		if ec.Node == "" {
			continue
		}
		if ns := states[ec.Node]; ns != nil {
			existingComputeCPU[ec.Node] += ns.cpuCost(cons.CpuPolicy, ec.ExtraCores, ec.NumCores, true)
			existingComputeMem[ec.Node] += ComputeMemoryMiB(ec.NumCores+ec.ExtraCores, cons.ComputeAdditionalMemoryMiB)
			hasExistingCompute[ec.Node] = true
		}
	}

	// Post-drive per-node headroom converted to compute data cores (deriveComputeLayout's unit), with any
	// existing compute's footprint added back.
	coreHeadroom := make([]int, len(nodes))
	for i, node := range nodes {
		if ns := states[node]; ns != nil {
			coreHeadroom[i] = ns.dataCoresCapacity(cons.CpuPolicy, cons.ComputeExtraCores, existingComputeCPU[node], true)
			if cons.MemoryPerCoreMiB > 0 {
				// The node's memory caps a compute container's cores too.
				memCores := (ns.memoryMiB + existingComputeMem[node] - ComputeMemoryMiB(cons.ComputeExtraCores, cons.ComputeAdditionalMemoryMiB)) / ComputeMemoryPerCoreMiB
				coreHeadroom[i] = min(coreHeadroom[i], max(0, memCores))
			}
		}
	}

	// Per-node free hugepages for deriveComputeLayout's aggregate gate. Nodes with existing compute are
	// exempted (MaxInt): freezing them in place is always safe since hugepagesMiB is already net of their
	// current charge; a genuine deficit still surfaces later via the "cannot place" message.
	nodeHugepagesMiB := make([]int, len(nodes))
	for i, node := range nodes {
		if hasExistingCompute[node] {
			nodeHugepagesMiB[i] = math.MaxInt
			continue
		}
		if ns := states[node]; ns != nil {
			nodeHugepagesMiB[i] = ns.hugepagesMiB
		}
	}

	// floor/minComputeFds: SW+RL+HS, one above Weka's strict SW+RL minimum, leaving headroom to
	// delete/recreate one compute pod in place without dropping below Weka's minimum.
	floor := scheme.MinFdNum()
	minComputeFds := scheme.MinFdNum()
	// hugepagesFor mirrors the allocator's cost function so the count/cores decision isn't hugepages-blind:
	// a layout that core-fits but wouldn't fit hugepages prefers more, smaller containers (or fails fast)
	// instead of surfacing the mismatch later as an allocation failure.
	hugepagesFor := func(count, cores int) int {
		return ComputeContainerHugepagesMiB(desired.TlcRawGiB, desired.QlcRawGiB, count, cores, cons)
	}
	count, cores, infeasible, binding, warnings := deriveComputeLayout(
		desired.ComputeContainers, desired.ComputeCores, plan.RequiredComputeCores,
		floor, cons.MaxCoresPerContainer, coreHeadroom, nodeHugepagesMiB, hugepagesFor,
	)
	plan.Warnings = append(plan.Warnings, warnings...)
	if infeasible != "" {
		// ShortfallGiB stays 0: the deficit here is in cores or MiB-hugepages, never GiB, and converting
		// either into GiB would invent a number this report never measured.
		setInfeasible(plan, &InfeasibilityReport{Reason: "compute: " + infeasible, Pool: "compute", Binding: binding, Fixes: fixesCompute()})
		return
	}

	// Hugepages needed by a `cores`-core compute container, at the `count`-container split.
	perContainerHP := ComputeContainerHugepagesMiB(desired.TlcRawGiB, desired.QlcRawGiB, count, cores, cons)

	// Existing pinned computes that can reach the uniform target are GROWN in place; ones without headroom
	// are FROZEN. Whatever's left toward count*cores (the shortfall) is placed as new balanced containers.
	fdOf := func(node string) string { return states[node].nc.FDValue }

	existing, pinned, existingCores := layOutExistingCompute(existingCompute, states, cores, perContainerHP, cons)

	shortfall := max(count*cores-existingCores, 0)

	// FDs already covered by a pinned existing container; fit-node ordering below steers toward fresh FDs.
	coveredFDs := map[string]struct{}{}
	for _, lo := range existing {
		coveredFDs[fdOf(lo.spec.Node)] = struct{}{}
	}

	// Free fitting nodes ordered to maximize distinct-FD coverage first (in AUTO mode this is plain
	// cores-desc best-fit; see orderFitNodesByFreshFD).
	fitNodes := orderFitNodesByFreshFD(nodes, states, pinned, coveredFDs, cores, perContainerHP, fdOf, cons)

	// Cover the shortfall with the fewest uniform-capped (<= cores) new containers, split as evenly as
	// possible; nNew <= shortfall and base+1 <= cores by construction.
	nNew := 0
	if shortfall > 0 {
		nNew = util.CeilDiv(shortfall, cores)
	}
	if nNew > len(fitNodes) {
		setInfeasible(plan, &InfeasibilityReport{
			Reason: fmt.Sprintf(
				"compute: cannot place %d new compute container(s) to cover the %d-core shortfall — only %d free fitting compute node(s) (each holds up to %d cores + %d MiB hugepages + %d MiB memory)",
				nNew, shortfall, len(fitNodes), cores, perContainerHP, computeMemoryMiB(cores, cons)),
			Pool:    "compute",
			Binding: "cores",
			Fixes:   fixesCompute(),
		})
		return
	}

	// The layout must span >= minComputeFds FDs; extend nNew one fresh-FD node at a time until met (never
	// past len(fitNodes)). computeFDFeasibility fails fast if even all fit nodes fall short.
	spanFDs := map[string]struct{}{}
	for fd := range coveredFDs {
		spanFDs[fd] = struct{}{}
	}
	for _, n := range fitNodes[:nNew] {
		spanFDs[fdOf(n)] = struct{}{}
	}
	for nNew < len(fitNodes) && len(spanFDs) < minComputeFds {
		spanFDs[fdOf(fitNodes[nNew])] = struct{}{}
		nNew++
	}
	if reason := computeFDFeasibility(minComputeFds, coveredFDs, fitNodes[:nNew], fdOf); reason != "" {
		setInfeasible(plan, &InfeasibilityReport{Reason: "compute: " + reason, Pool: "compute", Binding: "failure domains", Fixes: fixesCompute()})
		return
	}
	// Floor the split at one core per new container: slight over-provisioning beats a 0-core container.
	splitCores := max(shortfall, nNew)

	// Fixes the capacity-based hugepages share (clusterMiB/totalCount) for every non-frozen container.
	totalCount := len(existing) + nNew
	newContainers := make([]ComputeContainerSpec, 0, nNew)
	if nNew > 0 {
		base := splitCores / nNew
		rem := splitCores % nNew
		for i := 0; i < nNew; i++ {
			cCores := base
			if i < rem {
				cCores++
			}
			node := fitNodes[i]
			ns := states[node]
			cHP := ComputeContainerHugepagesMiB(desired.TlcRawGiB, desired.QlcRawGiB, totalCount, cCores, cons)
			cCPU := ns.cpuCost(cons.CpuPolicy, cons.ComputeExtraCores, cCores, true)
			cMem := computeMemoryMiB(cCores, cons)
			if ns.coresFree < cCPU || ns.hugepagesMiB < cHP || ns.memoryMiB < cMem {
				// A new container is ≤ the uniform footprint this node already passed, so this is not
				// expected; treat as infeasible rather than over-claim.
				setInfeasible(plan, &InfeasibilityReport{
					Reason: fmt.Sprintf(
						"compute: free compute node %s cannot host a %d-core compute container (%d physical CPU + %d MiB hugepages + %d MiB memory free)",
						node, cCores, ns.coresFree, ns.hugepagesMiB, ns.memoryMiB),
					Pool:    "compute",
					Binding: "hugepages",
					Fixes:   fixesCompute(),
				})
				return
			}
			ns.coresFree -= cCPU
			ns.hugepagesMiB -= cHP
			ns.memoryMiB -= cMem
			newContainers = append(newContainers, ComputeContainerSpec{Node: node, NumCores: cCores, HugepagesMiB: cHP})
		}
	}

	// Re-derive non-frozen containers' hugepages at the final totalCount; frozen ones keep theirs.
	layout := make([]ComputeContainerSpec, 0, totalCount)
	for _, lo := range existing {
		spec := lo.spec
		if !lo.frozen {
			spec.HugepagesMiB = ComputeContainerHugepagesMiB(desired.TlcRawGiB, desired.QlcRawGiB, totalCount, spec.NumCores, cons)
		}
		layout = append(layout, spec)
	}
	layout = append(layout, newContainers...)
	sort.Slice(layout, func(i, j int) bool { return layout[i].Node < layout[j].Node })

	chosen := make([]string, 0, totalCount)
	for _, l := range layout {
		chosen = append(chosen, l.Node)
	}

	plan.ComputeContainers = totalCount
	plan.ComputeCores = cores // the uniform/dominant target (legacy summary)
	plan.ComputeNodes = chosen
	plan.ComputeLayout = layout
}

// laidOut is one existing compute container resolved against the uniform target: grown or frozen in place.
type laidOut struct {
	spec   ComputeContainerSpec
	frozen bool // kept at current size — hugepages must not be re-derived
}

// layOutExistingCompute resolves each existing compute against the uniform target (cores + perContainerHP):
// GROWN in place if its node has headroom for the delta (reserved in states to avoid double-claiming);
// FROZEN at current size if not, or still Pending (avoids recreating a just-created Pending as a duplicate).
// A compute with no resolved node is skipped. Returns laid-out containers, pinned nodes, and count*cores.
func layOutExistingCompute(
	existingCompute []ExistingComputeContainer,
	states map[string]*nodeState,
	cores, perContainerHP int,
	cons *CapacityConstraints,
) (existing []laidOut, pinned map[string]struct{}, existingCores int) {
	// With in-place growth disabled every existing compute is frozen; new containers cover the deficit.
	freezeExisting := !cons.AllowInPlaceGrowth
	pinned = make(map[string]struct{}, len(existingCompute))
	existing = make([]laidOut, 0, len(existingCompute))
	for i := range existingCompute {
		ec := &existingCompute[i]
		if ec.Node == "" {
			continue
		}
		ns := states[ec.Node]
		if ns == nil {
			continue
		}
		pinned[ec.Node] = struct{}{}
		coresDelta := cores - ec.NumCores
		hpDelta := perContainerHP - ec.HugepagesMiB
		// The existing compute's current footprint is already netted from coresFree at inventory build, so
		// the growth delta charges physical CPU WITHOUT the per-container base.
		coresDeltaCPU := ns.cpuCost(cons.CpuPolicy, 0, coresDelta, false)
		memDelta := coresDelta * ComputeMemoryPerCoreMiB
		if ec.Unscheduled || freezeExisting ||
			(coresDelta > 0 && (ns.coresFree < coresDeltaCPU || (cons.MemoryPerCoreMiB > 0 && ns.memoryMiB < memDelta))) ||
			(hpDelta > 0 && ns.hugepagesMiB < hpDelta) {
			// Frozen: still Pending, growth disabled, or node lacks the delta headroom. Shortfall is
			// covered by the balanced fill; footprint already charged, so nothing to reserve here.
			existing = append(existing, laidOut{
				spec:   ComputeContainerSpec{Node: ec.Node, NumCores: ec.NumCores, HugepagesMiB: ec.HugepagesMiB},
				frozen: true,
			})
			existingCores += ec.NumCores
			continue
		}
		// Delta fits: reserve it (so the balanced fill doesn't double-claim this node) and grow in place.
		if coresDelta > 0 {
			ns.coresFree -= coresDeltaCPU
			ns.memoryMiB -= memDelta
		}
		if hpDelta > 0 {
			ns.hugepagesMiB -= hpDelta
		}
		existing = append(existing, laidOut{spec: ComputeContainerSpec{Node: ec.Node, NumCores: cores, HugepagesMiB: perContainerHP}})
		existingCores += cores
	}
	return existing, pinned, existingCores
}

// orderFitNodesByFreshFD returns free fitting compute nodes ordered so a prefix maximizes distinct-FD
// coverage — plain best-fit-by-cores can pile picks onto a few high-headroom FDs, leaving compute on too
// few failure domains for Weka to initialize. Fresh-FD nodes come first, then covered-FD nodes, each
// FD-spread by orderNodesByFDSpread. In AUTO mode (FD == node) this is the plain cores-desc best-fit sort.
func orderFitNodesByFreshFD(
	nodes []string,
	states map[string]*nodeState,
	pinned, coveredFDs map[string]struct{},
	cores, perContainerHP int,
	fdOf func(node string) string,
	cons *CapacityConstraints,
) []string {
	headroomOf := func(node string) int { return states[node].coresFree }
	var freshFit, coveredFit []string
	for _, node := range nodes {
		if _, ok := pinned[node]; ok {
			continue // already carries an existing pinned compute (grown or frozen)
		}
		ns := states[node]
		if ns == nil || ns.coresFree < ns.cpuCost(cons.CpuPolicy, cons.ComputeExtraCores, cores, true) || ns.hugepagesMiB < perContainerHP ||
			ns.memoryMiB < computeMemoryMiB(cores, cons) {
			continue
		}
		if _, covered := coveredFDs[fdOf(node)]; covered {
			coveredFit = append(coveredFit, node)
		} else {
			freshFit = append(freshFit, node)
		}
	}
	return append(orderNodesByFDSpread(freshFit, headroomOf, fdOf), orderNodesByFDSpread(coveredFit, headroomOf, fdOf)...)
}

// finalPoolCap returns an existing container's post-growth capacity for pool p (its planned
// NewTlcGiB/NewQlcGiB when a growth record exists, else its current capacity).
func finalPoolCap(c *ExistingContainer, growth map[string]*ContainerGrowth, p poolKind) int {
	if g, ok := growth[c.Name]; ok {
		if p == poolTLC {
			return g.NewTlcGiB
		}
		return g.NewQlcGiB
	}
	return poolCap(c, p)
}

// finalPerFD sums final-state pool-p capacity per failure domain across existing containers (as
// grown) and newly created containers. Only positive contributions on a known FD are counted.
func finalPerFD(
	p poolKind,
	existingDrives []ExistingContainer,
	growth map[string]*ContainerGrowth,
	newByNode map[string]*NewContainer,
) map[string]int {
	perFD := map[string]int{}
	for i := range existingDrives {
		if v := finalPoolCap(&existingDrives[i], growth, p); v > 0 && existingDrives[i].FDValue != "" {
			perFD[existingDrives[i].FDValue] += v
		}
	}
	for _, n := range newByNode {
		if v := poolCapNew(n, p); v > 0 && n.FDValue != "" {
			perFD[n.FDValue] += v
		}
	}
	return perFD
}

// ratioTypeFromCaps classifies a (tlc,qlc) capacity pair.
func ratioTypeFromCaps(tlcGiB, qlcGiB int) string {
	switch {
	case tlcGiB > 0 && qlcGiB > 0:
		return DriveTypeMixed
	case qlcGiB > 0:
		return DriveTypeQLC
	default:
		return DriveTypeTLC
	}
}

// poolCap returns a container's capacity for the given pool.
func poolCap(c *ExistingContainer, p poolKind) int {
	if p == poolTLC {
		return c.TlcGiB
	}
	return c.QlcGiB
}

// addPoolGrowth bumps a growth record's capacity for the given pool.
func addPoolGrowth(g *ContainerGrowth, p poolKind, add int) {
	if p == poolTLC {
		g.NewTlcGiB += add
	} else {
		g.NewQlcGiB += add
	}
}

// addPoolNew bumps a new container's capacity for the given pool.
func addPoolNew(n *NewContainer, p poolKind, add int) {
	if p == poolTLC {
		n.TlcGiB += add
	} else {
		n.QlcGiB += add
	}
}

// poolAvg returns the average per-container pool-p capacity (0 when none) — the detectImbalance baseline.
func poolAvg(existingDrives []ExistingContainer, p poolKind) int {
	sum, n := 0, 0
	for i := range existingDrives {
		if v := poolCap(&existingDrives[i], p); v > 0 {
			sum += v
			n++
		}
	}
	if n == 0 {
		return 0
	}
	return sum / n
}

// growChunk is the even per-FD chunk a delta would add across minFd failure domains, floored at MinChunk.
// It is the "fresh chunk" compared against the existing per-FD average in the heterogeneous trigger.
func growChunk(delta, minFd int, cons *CapacityConstraints) int {
	return max(cons.MinChunkSizeGiB, util.CeilDiv(delta, minFd))
}

// detectImbalance gates the heterogeneous fallback (planPoolFreshUniform): true when a fresh per-FD chunk
// (newPerFD) would dwarf the existing per-FD average (newPerFD >= ImbalanceFactor × existingAvg), meaning
// growing the existing tiny FDs uniformly is either infeasible or gates the pool's usable capacity — so lay
// a fresh uniform set instead and flag the small FDs deletable. False with no baseline or factor <= 0.
func detectImbalance(newPerFD, existingAvg int, cons *CapacityConstraints) bool {
	if existingAvg <= 0 || cons.ImbalanceFactor <= 0 {
		return false
	}
	return float64(newPerFD) >= float64(existingAvg)*cons.ImbalanceFactor
}

func planPool(
	p poolKind,
	desiredRaw int,
	minFd int,
	pinnedFds map[string]struct{}, // nil == auto (minFd-first, extend to fit); else the exact FDs this pool fills
	existingDrives []ExistingContainer,
	states map[string]*nodeState,
	cons *CapacityConstraints,
	growth map[string]*ContainerGrowth,
	newByNode map[string]*NewContainer,
	plan *CapacityPlan,
) {
	if desiredRaw <= 0 {
		return
	}

	// growFor/newFor create-or-fetch the mutable records for the existing-grow and new-container paths.
	growFor := func(c ExistingContainer) *ContainerGrowth {
		g, ok := growth[c.Name]
		if !ok {
			g = &ContainerGrowth{Name: c.Name, NewTlcGiB: c.TlcGiB, NewQlcGiB: c.QlcGiB}
			growth[c.Name] = g
		}
		return g
	}
	newFor := func(node, fd string) *NewContainer {
		n, ok := newByNode[node]
		if !ok {
			n = &NewContainer{Node: node, FDValue: fd}
			newByNode[node] = n
		}
		return n
	}

	current := poolCurrent(existingDrives, p)
	delta := desiredRaw - current
	if delta < 0 {
		// Over-provisioned: advise a manual shrink only when the overage exceeds the intentional
		// over-provision cap (an in-cap overage is our own create-new rounding — stay silent).
		if current-desiredRaw > OverProvisionCapGiB(desiredRaw, cons) {
			plan.ShrinkEvents = append(plan.ShrinkEvents, shrinkMsg(p, desiredRaw, current))
		}
		return
	}
	if !CapacityShort(current, desiredRaw, cons) {
		return // within the relative deadband (or exactly met) — treat as no change
	}

	// Explicit driveContainers: fill exactly the pinned FDs at T=ceil(desiredRaw/len(pinnedFds)) via
	// placeUniform (grow existing below-T FDs, create the rest), then check feasibility.
	if pinnedFds != nil {
		planPoolExplicit(p, desiredRaw, minFd, pinnedFds, existingDrives, states, cons, growth, growFor, newByNode, newFor, plan)
		return
	}
	defer roundUpAutoGrows(p, existingDrives, states, cons, growth, plan)

	// Heterogeneous-growth fallback (see detectImbalance): abandons rather than grows the tiny existing
	// FDs, so NOT gated on AllowInPlaceGrowth. Falls through to uniform-increase when no fresh set fits.
	if detectImbalance(growChunk(delta, minFd, cons), poolAvg(existingDrives, p), cons) {
		if planPoolFreshUniform(p, desiredRaw, minFd, existingDrives, states, cons, growFor, growth, newByNode, newFor, plan, true /*isFallback*/) {
			return
		}
	}

	// Uniform-FD increase: pool already has FDs with a well-defined per-FD chunk T — replicate it.
	if delta > 0 && poolExistingFds(p, existingDrives) > 0 {
		planPoolUniformIncrease(p, desiredRaw, minFd, current, existingDrives, states, cons, growFor, growth, newByNode, newFor, plan)
		return
	}

	// Greenfield: no FD for this pool yet. Free-select the best uniform (N, T); cross-pool conversion
	// happens via placeUniform's grow path when a chosen FD already hosts an other-pool container.
	planPoolFreshUniform(p, desiredRaw, minFd, existingDrives, states, cons, growFor, growth, newByNode, newFor, plan, false /*isFallback*/)
}

// finalizePoolFeasibility verifies placement realized desiredRaw for pool p with >= minFd FDs, setting
// plan.Infeasible on a shortfall (placeUniform may roll back an FD whose hosts can't hold their even
// share). excludePoolPExisting (greenfield/fresh-only paths) counts only fresh placements toward coverage,
// since existing pool-p FDs are being abandoned or don't exist.
func finalizePoolFeasibility(
	p poolKind,
	desiredRaw, minFd int,
	existingDrives []ExistingContainer,
	growth map[string]*ContainerGrowth,
	newByNode map[string]*NewContainer,
	cons *CapacityConstraints,
	plan *CapacityPlan,
	excludePoolPExisting bool,
) {
	placed := 0
	for _, n := range newByNode {
		placed += poolCapNew(n, p)
	}
	for i := range existingDrives {
		c := &existingDrives[i]
		if excludePoolPExisting && poolExistingFds(p, []ExistingContainer{*c}) > 0 {
			continue // pool-p FD being abandoned (heterogeneous fallback) — does not count toward coverage
		}
		placed += finalPoolCap(c, growth, p)
	}
	// remaining shortfall is measured to the deadband floor (CapacityCoverTarget), so a within-deadband gap isn't reported infeasible.
	shortfall := max(0, CapacityCoverTarget(desiredRaw, cons)-placed)
	if reason := poolFeasibility(p, minFd, shortfall, existingDrives, growth, newByNode, cons); reason != "" {
		// poolFeasibility reports a capacity shortfall when remaining>0, else an FD-count shortfall.
		binding, fixes := "drive capacity", fixesCapacity(p, cons.AllowInPlaceGrowth)
		if shortfall == 0 {
			binding, fixes = "failure domains", fixesFailureDomains(p, minFd)
		}
		setInfeasible(plan, &InfeasibilityReport{Reason: reason, Pool: p.tag(), Binding: binding, ShortfallGiB: shortfall, Fixes: fixes})
	}
}

// planPoolFreshUniform lays a fresh, internally-uniform FD set for pool p across nodes not already hosting
// pool p (a node with an other-pool container is still a candidate — placeUniform converts it to mixed).
// isFallback distinguishes greenfield (no tiling found means Infeasible) from the heterogeneous fallback
// (abandons the dwarfed existing FDs, flagged deletable). Returns true when a fresh set was placed.
func planPoolFreshUniform(
	p poolKind,
	desiredRaw, minFd int,
	existingDrives []ExistingContainer,
	states map[string]*nodeState,
	cons *CapacityConstraints,
	growFor func(ExistingContainer) *ContainerGrowth,
	growth map[string]*ContainerGrowth,
	newByNode map[string]*NewContainer,
	newFor func(node, fd string) *NewContainer,
	plan *CapacityPlan,
	isFallback bool,
) bool {
	// Co-location bias: prefer nodes already carrying a freshly-planned OTHER-pool container (mixed drive
	// container), splitting only when no co-located node can hold this pool's even share.
	preferNodes := otherPoolPreferNodes(p, newByNode)
	fit := newFdFit(p, cons, existingDrives, newByNode)
	candidates := orderFreshFdGroups(p, states, freshExclusion(existingDrives, p, cons), cons)
	chosen, T, ok := selectUniform(desiredRaw, minFd, candidates, preferNodes, cons, fit)
	if !ok {
		if !isFallback {
			poolUsed := freshExclusion(existingDrives, p, cons)
			msg, binding, shortfall := uniformInfeasibleMsg(p, desiredRaw, minFd, candidates, states, poolUsed, cons, fit)
			fixes := fixesCapacity(p, cons.AllowInPlaceGrowth)
			switch {
			case binding == "failure domains":
				fixes = fixesFailureDomains(p, minFd)
			case shortfall == 0:
				// A host's even share is below MinChunk: more drive room does not help, a larger share does.
				fixes = []string{
					fmt.Sprintf("raise clusterCapacity so each host's even share is at least %d GiB", cons.MinChunkSizeGiB),
					"or use failure domains with fewer hosts",
				}
			}
			setInfeasible(plan, &InfeasibilityReport{
				Reason:        msg,
				Pool:          p.tag(),
				Binding:       binding,
				ShortfallGiB:  shortfall,
				RejectedNodes: rejectedNodes(p, states, poolUsed, cons),
				Fixes:         fixes,
			})
		}
		return false // greenfield: infeasible (set above); fallback: fall through on untouched state
	}
	placeUniform(p, T, chosen, existingDrives, cons, growFor, newByNode, newFor)
	finalizePoolFeasibility(p, desiredRaw, minFd, existingDrives, growth, newByNode, cons, plan, true)
	if isFallback && plan.Infeasible == "" {
		// Every chosen FD reached T (finalize passed), so len(chosen) is the fresh FD count for the advisory.
		plan.Warnings = append(plan.Warnings, fmt.Sprintf(
			"%s capacity grew heterogeneously: created a fresh balanced set of ~%d GiB across %d failure domain(s). "+
				"The older, smaller drive containers can be deleted manually once data has migrated.",
			p, T, len(chosen)))
	}
	return true
}

// planPoolExplicit places exactly targetFds FDs for pool p (pinned driveContainers) at the uniform
// per-FD chunk T = ceil(desiredRaw/targetFds): placeUniform grows existing below-T FDs to T and creates
// the rest fresh at T. resolveExactNewFds runs first for its fail-fast guards.
func planPoolExplicit(
	p poolKind,
	desiredRaw, minFd int,
	pinnedFds map[string]struct{},
	existingDrives []ExistingContainer,
	states map[string]*nodeState,
	cons *CapacityConstraints,
	growth map[string]*ContainerGrowth,
	growFor func(ExistingContainer) *ContainerGrowth,
	newByNode map[string]*NewContainer,
	newFor func(node, fd string) *NewContainer,
	plan *CapacityPlan,
) {
	targetFds := len(pinnedFds)

	// Fail-fast checks: pinned count vs existing count, per-container minimum chunk, etc.
	_, reason := resolveExactNewFds(p, targetFds, existingDrives, desiredRaw, cons)
	if reason != "" {
		setInfeasible(plan, &InfeasibilityReport{Reason: reason, Pool: p.tag(), Binding: "driveContainers", Fixes: fixesDriveContainers(0)})
		return
	}

	T := util.CeilDiv(desiredRaw, targetFds)

	// INVARIANT: never grow an existing FD in place with AllowInPlaceGrowth off — report infeasible
	// instead, consistent with planPoolUniformIncrease and the fresh paths.
	if !cons.AllowInPlaceGrowth {
		perFd := map[string]int{}
		for i := range existingDrives {
			c := &existingDrives[i]
			if c.FDValue == "" {
				continue
			}
			if v := poolCap(c, p); v > 0 {
				perFd[c.FDValue] += v
			}
		}
		for _, fd := range slices.Sorted(maps.Keys(perFd)) {
			if capGiB := perFd[fd]; CapacityShort(capGiB, T, cons) {
				setInfeasible(plan, &InfeasibilityReport{
					Reason: fmt.Sprintf(
						"%s: driveContainers gives this pool %d failure domains of %d GiB each, but failure domain %q holds only %d GiB and growing it in place is disabled (enableDynamicDriveScalingForSharedDrives=false) — enable it or unset driveContainers",
						p, targetFds, T, fd, capGiB),
					Pool:         p.tag(),
					Binding:      "driveContainers",
					ShortfallGiB: T - capGiB,
					Fixes:        []string{"enable enableDynamicDriveScalingForSharedDrives to grow the failure domain in place", "or unset driveContainers"},
				})
				return
			}
		}
	}

	fillPinned(p, T, pinnedFds, existingDrives, states, cons, growFor, newByNode, newFor)
	if refused := settlePinnedGrowth(p, T, pinnedFds, existingDrives, states, cons, growth); refused != nil {
		setInfeasible(plan, refused)
		return
	}

	// Existing pool-p FDs are grown in place, so they count toward coverage (excludePoolPExisting=false).
	finalizePoolFeasibility(p, desiredRaw, minFd, existingDrives, growth, newByNode, cons, plan, false)
}

// fillPinned fills every FD in fds with share GiB of pool p: an FD already holding p grows its containers, any other
// gets new capacity when every host fits its even share. planPoolExplicit runs it on all chosen FDs and
// pinChoice.placeOn on one FD's nodes, so the choice is checked by the placement itself. An FD holding p
// only on a node outside the inventory is left as it is, never refilled on its other hosts.
func fillPinned(
	p poolKind,
	share int,
	fds map[string]struct{},
	existingDrives []ExistingContainer,
	states map[string]*nodeState,
	cons *CapacityConstraints,
	growFor func(ExistingContainer) *ContainerGrowth,
	newByNode map[string]*NewContainer,
	newFor func(node, fd string) *NewContainer,
) {
	holds, held := map[string]bool{}, map[string]int{}
	for i := range existingDrives {
		if e := &existingDrives[i]; e.FDValue != "" && poolCap(e, p) > 0 {
			holds[e.FDValue] = true
			held[e.FDValue] += poolCap(e, p)
		}
	}
	var chosen, fresh []*fdGroup
	for _, g := range existingFdsAsChosen(p, existingDrives, states, cons) {
		// An existing FD that already holds the whole share, or any with in-place growth disabled, is not placed:
		// its even split could still grow one of its hosts. planPoolExplicit has already checked the latter.
		fd := g.nodes[0].nc.FDValue
		if _, ok := fds[fd]; ok && cons.AllowInPlaceGrowth && held[fd] < share {
			chosen = append(chosen, g)
		}
	}
	for _, g := range orderFreshFdGroups(p, states, freshExclusion(existingDrives, p, cons), cons) {
		if fd := g.nodes[0].nc.FDValue; !holds[fd] {
			if _, ok := fds[fd]; ok {
				fresh = append(fresh, g)
			}
		}
	}
	fit := newFdFit(p, cons, existingDrives, newByNode)
	chosen = append(chosen, takeFreshAtLevel(fresh, len(fresh), share, fit)...)
	placeUniform(p, share, chosen, existingDrives, cons, growFor, newByNode, newFor)
}

// roundUpSmallGrow raises a grow of pool p smaller than MinChunk to one whole drive, the smallest the allocator
// adds, or drops it when the node has no room for that. false when dropped.
func roundUpSmallGrow(p poolKind, e *ExistingContainer, ns *nodeState, cons *CapacityConstraints, growth map[string]*ContainerGrowth) bool {
	add := finalPoolCap(e, growth, p) - poolCap(e, p)
	if add <= 0 || add >= cons.MinChunkSizeGiB || ns == nil {
		return true
	}
	// Charged as one drive: a remainder charged on its own could take a core of its own.
	ns.unconsume(p, add, cons, false)
	if ns.nodeHeadroom(p, cons, false) >= cons.MinChunkSizeGiB {
		addPoolGrowth(growth[e.Name], p, cons.MinChunkSizeGiB-add)
		ns.consume(p, cons.MinChunkSizeGiB, cons, false)
		return true
	}
	addPoolGrowth(growth[e.Name], p, -add)
	return false
}

// roundUpAutoGrows rounds up every grow of pool p below MinChunk, and refuses the plan when one can't be.
func roundUpAutoGrows(p poolKind, existingDrives []ExistingContainer, states map[string]*nodeState, cons *CapacityConstraints, growth map[string]*ContainerGrowth, plan *CapacityPlan) {
	if plan.Infeasible != "" {
		return
	}
	for i := range existingDrives {
		e := &existingDrives[i]
		add := finalPoolCap(e, growth, p) - poolCap(e, p)
		if !roundUpSmallGrow(p, e, states[e.Node], cons, growth) {
			setInfeasible(plan, &InfeasibilityReport{
				Reason: fmt.Sprintf(
					"%s: drive container %s on node %s would grow by %d GiB, below the %d GiB minimum virtual drive, and the node has no room for a whole one",
					p, e.Name, e.Node, add, cons.MinChunkSizeGiB),
				Pool:    p.tag(),
				Binding: "drive capacity",
				Fixes:   []string{"free capacity on that node", "or raise clusterCapacity so each grow is at least one whole drive"},
			})
			return
		}
	}
}

// settlePinnedGrowth makes each grow of pool p at least MinChunk, as the allocator adds no smaller virtual
// drive: it is raised to MinChunk where the host has room and dropped otherwise. It then refuses the plan
// when a pinned FD holding a container on an inventory node falls short of share beyond the deadband: the
// pool's total alone can be met unevenly.
func settlePinnedGrowth(p poolKind, share int, pinnedFds map[string]struct{}, existingDrives []ExistingContainer, states map[string]*nodeState, cons *CapacityConstraints, growth map[string]*ContainerGrowth) *InfeasibilityReport {
	perFd, live := map[string]int{}, map[string]bool{}
	for i := range existingDrives {
		e := &existingDrives[i]
		roundUpSmallGrow(p, e, states[e.Node], cons, growth)
		perFd[e.FDValue] += finalPoolCap(e, growth, p)
		// Only FDs already holding p: one where p is new is placed whole or not at all (placeUniform).
		if poolCap(e, p) > 0 && states[e.Node] != nil && !e.Unscheduled {
			live[e.FDValue] = true
		}
	}
	for _, fd := range slices.Sorted(maps.Keys(pinnedFds)) {
		if live[fd] && perFd[fd] < CapacityCoverTarget(share, cons) {
			return &InfeasibilityReport{
				Reason: fmt.Sprintf(
					"%s: failure domain %s can hold only %d GiB of its %d GiB share: its hosts lack the room, or a grow would be below the %d GiB minimum virtual drive",
					p, fd, perFd[fd], share, cons.MinChunkSizeGiB),
				Pool:         p.tag(),
				Binding:      "drive capacity",
				ShortfallGiB: share - perFd[fd],
				Fixes:        []string{"free capacity on that failure domain's hosts", "raise clusterCapacity so each grow is at least one whole drive", "or unset driveContainers"},
			}
		}
	}
	return nil
}

// planPoolUniformIncrease prefers creating whole new FDs at the existing uniform per-FD chunk T over
// editing existing specs, capped at MaxOverProvisionFraction. If create-new can't cover the delta, it
// raises T to Lmin, growing every below-Lmin existing FD to Lmin and placing fresh FDs at Lmin — only if
// the relative grow clears MinGrowthFraction and in-place growth is allowed; otherwise infeasible.
func planPoolUniformIncrease(
	p poolKind,
	desiredRaw, minFd, current int,
	existingDrives []ExistingContainer,
	states map[string]*nodeState,
	cons *CapacityConstraints,
	growFor func(ExistingContainer) *ContainerGrowth,
	growth map[string]*ContainerGrowth,
	newByNode map[string]*NewContainer,
	newFor func(node, fd string) *NewContainer,
	plan *CapacityPlan,
) {
	delta := desiredRaw - current

	// perFd/numExisting/T0 don't filter unscheduled containers while reach/existingReach/existingFdsAsChosen
	// do; that's safe because a capacity-bearing unscheduled drive container can never reach this function
	// (planClusterCapacity defers upstream; see firstUnscheduledDriveContainer).
	// T0: the uniform per-FD chunk to replicate = max(MinChunk, smallest existing per-FD capacity sum).
	perFd := map[string]int{}
	for i := range existingDrives {
		c := &existingDrives[i]
		if c.FDValue == "" {
			continue
		}
		if v := poolCap(c, p); v > 0 {
			perFd[c.FDValue] += v
		}
	}
	numExisting := len(perFd)
	minFdCap := 0
	maxFdCap := 0
	for _, v := range perFd {
		if minFdCap == 0 || v < minFdCap {
			minFdCap = v
		}
		if v > maxFdCap {
			maxFdCap = v
		}
	}
	T0 := max(cons.MinChunkSizeGiB, minFdCap)
	// Tmax: the largest existing per-FD level. A replacement <= Tmax matches a size the cluster already
	// has, so it must never be treated as "imbalanced" — lets a deleted high-tier FD be recreated at that
	// size instead of fragmenting when smaller (deletable) FDs are still dragging poolAvg down.
	Tmax := max(cons.MinChunkSizeGiB, maxFdCap)

	// Fresh candidate FDs (not hosting pool p, headroom >= MinChunk), best-headroom first. With in-place
	// growth off, freshExclusion bars every occupied node, so no different-pool node can convert to mixed.
	fit := newFdFit(p, cons, existingDrives, newByNode)
	freshGroups := orderFreshFdGroups(p, states, freshExclusion(existingDrives, p, cons), cons)
	// Co-location bias: float FDs already carrying a freshly-planned other-pool container to the front
	// (order-only; an under-capacity co-located node still falls back to a split via the level filter).
	freshGroups = colocatedFirst(freshGroups, otherPoolPreferNodes(p, newByNode))
	freshCountAtLeast := func(L int) int {
		n := 0
		for _, g := range freshGroups {
			if fit.canTake(g, L) {
				n++
			}
		}
		return n
	}

	// existingReach sums per-FD pool capacity reachable at level L over THIS POOL's existing FDs (cap>0): an
	// anchor already >= L contributes its full cap, a growable FD (ceiling >= L) contributes L, an FD that
	// can't reach L makes level L infeasible. Cap-0 FDs (other-pool containers) are SKIPPED here — counted
	// as FRESH candidates instead and CONVERTED to mixed by placeUniform, avoiding double-count.
	type fdReach struct{ cap, ceiling int }
	reach := map[string]*fdReach{}
	for i := range existingDrives {
		c := &existingDrives[i]
		if c.FDValue == "" || c.Unscheduled || c.Node == "" || states[c.Node] == nil {
			continue
		}
		r := reach[c.FDValue]
		if r == nil {
			r = &fdReach{}
			reach[c.FDValue] = r
		}
		v := poolCap(c, p)
		r.cap += v
		r.ceiling += v + states[c.Node].nodeHeadroom(p, cons, false)
	}
	// A host of an FD already holding this pool is not a new FD: the FD would get a second share.
	freshGroups = slices.DeleteFunc(freshGroups, func(g *fdGroup) bool {
		r := reach[g.nodes[0].nc.FDValue]
		return r != nil && r.cap > 0
	})
	existingReach := func(L int) (sum int, ok bool) {
		for _, r := range reach {
			if r.cap <= 0 {
				continue // other-pool FD — counted via freshGroups/kFresh, not here (avoid double-count)
			}
			switch {
			case r.cap >= L:
				sum += r.cap
			case r.ceiling >= L:
				sum += L
			default:
				return 0, false
			}
		}
		return sum, true
	}

	overshootCap := int(cons.MaxOverProvisionFraction * float64(desiredRaw))
	// overProvisionMsg describes an intentional overshoot from rounding the uniform per-FD size up.
	overProvisionMsg := func(grown, kFresh, level, total int) string {
		var placement string
		switch {
		case grown > 0 && kFresh > 0:
			placement = fmt.Sprintf("growing %d existing and adding %d new failure domain(s)", grown, kFresh)
		case grown > 0:
			placement = fmt.Sprintf("growing %d existing failure domain(s)", grown)
		default:
			placement = fmt.Sprintf("adding %d new failure domain(s)", kFresh)
		}
		return fmt.Sprintf(
			"%s: +%d GiB covered by %s, each sized to a uniform %d GiB; this over-provisions the target by %d GiB (within maxOverProvisionFraction=%.2f) — intentional rounding to keep failure domains uniformly sized, not reclaimable excess (no manual shrink needed)",
			p, delta, placement, level, total-desiredRaw, cons.MaxOverProvisionFraction)
	}

	// freshChosen returns the first k fresh candidate FDs able to host `level`.
	freshChosen := func(k, level int) []*fdGroup {
		return takeFreshAtLevel(freshGroups, k, level, fit)
	}

	// finalizeFeasibility verifies what placeUniform ACTUALLY placed (it may roll back an FD whose hosts
	// can't hold their even share). Existing pool-p FDs are grown in place, so they count toward coverage.
	finalizeFeasibility := func() {
		finalizePoolFeasibility(p, desiredRaw, minFd, existingDrives, growth, newByNode, cons, plan, false)
	}

	// Preferred: cover delta with k new FDs sized to CeilDiv(delta, k). Iterate k ascending from kMin
	// (fewest FDs within maxPerFdCap) so as few, as-large FDs as possible are used. kMax caps the count at
	// what T0-cloning would use. detectImbalance/freshCountAtLeast push k up rather than failing outright.
	// Ceil, as existing FDs were sized: floor would cap a replacement 1 GiB below the FD it replaces.
	maxPerFdCap := 0
	if minFd > 0 {
		maxPerFdCap = util.CeilDiv(desiredRaw, minFd)
	}
	if maxPerFdCap > 0 {
		existingAvg := poolAvg(existingDrives, p)
		kMin := max(1, minFd-numExisting, util.CeilDiv(delta, maxPerFdCap)) // fewest FDs, but enough to restore minFd
		// count cap: no more FDs than T0-cloning would use, unless more are needed to restore minFd
		kMax := min(max(util.CeilDiv(delta, T0), minFd-numExisting), len(freshGroups))
		for k := kMin; k <= kMax; k++ {
			perFd := util.CeilDiv(delta, k)
			if perFd < cons.MinChunkSizeGiB {
				perFd = cons.MinChunkSizeGiB
			}
			if perFd > maxPerFdCap {
				continue // still above the per-FD ceiling — need more (smaller) FDs
			}
			if perFd > Tmax && detectImbalance(perFd, existingAvg, cons) {
				continue // dwarfs even the LARGEST existing FD — try more (smaller) FDs
			}
			if freshCountAtLeast(perFd) < k {
				continue // not enough spare nodes for k FDs this size; try more (smaller) FDs
			}
			total := current + k*perFd
			if total-desiredRaw > overshootCap {
				continue
			}
			placeUniform(p, perFd, freshChosen(k, perFd), existingDrives, cons, growFor, newByNode, newFor)
			finalizeFeasibility()
			if plan.Infeasible == "" && total > desiredRaw {
				// k NEW fresh FDs cover the delta; existing FDs are untouched.
				plan.OverProvisions = append(plan.OverProvisions, overProvisionMsg(0, k, perFd, total))
			}
			return
		}
	}

	// --- Grow phase: search the final FD count N for the smallest feasible uniform level L. ---
	type feasN struct {
		N, L, total int
	}
	var best *feasN
	for N := max(minFd, numExisting); N <= numExisting+len(freshGroups); N++ {
		L := max(T0, util.CeilDiv(desiredRaw, N))
		kFresh := N - numExisting
		if freshCountAtLeast(L) < kFresh {
			continue // not enough spare nodes at level L
		}
		sumE, ok := existingReach(L)
		if !ok {
			continue
		}
		total := sumE + kFresh*L
		if total < desiredRaw {
			continue
		}
		if total-desiredRaw > overshootCap {
			continue // would over-provision this pool beyond MaxOverProvisionFraction
		}
		// Smallest L; ties broken by smallest total (least over-provision).
		if best == nil || L < best.L || (L == best.L && total < best.total) {
			best = &feasN{N: N, L: L, total: total}
		}
	}

	if best == nil {
		setInfeasible(plan, &InfeasibilityReport{
			Reason: fmt.Sprintf(
				"%s: cannot satisfy clusterCapacity (+%d GiB) at the uniform per-failure-domain size of %d GiB. Even after growing the %d existing failure domain(s) to their nodes' limits and adding failure domains on all %d candidate node(s) (nodes not already running a %s drive container, with enough free capacity/cores/hugepages/memory), the target is still out of reach. Add more nodes (or nodes with more free resources), or lower clusterCapacity.",
				p, delta, T0, numExisting, len(freshGroups), p),
			Pool:         p.tag(),
			Binding:      "drive capacity",
			ShortfallGiB: delta,
			Fixes:        fixesAddCapacity(p),
		})
		return
	}

	if best.L == T0 {
		// Defensive: an L==T0 grow candidate means the delta can be covered by T0-sized fresh FDs, which
		// the no-grow even-split above (perFd <= maxPerFdCap, and T0 <= maxPerFdCap) would already have
		// placed and returned on — so this is effectively unreachable. Handle it as a plain create-at-T0 anyway.
		kFresh := best.N - numExisting
		placeUniform(p, T0, freshChosen(kFresh, T0), existingDrives, cons, growFor, newByNode, newFor)
		finalizeFeasibility()
		if plan.Infeasible == "" && best.total > desiredRaw {
			// L==T0 defensive create-at-T0: kFresh NEW FDs at T0; existing FDs are untouched.
			plan.OverProvisions = append(plan.OverProvisions, overProvisionMsg(0, kFresh, T0, best.total))
		}
		return
	}

	// best.L > T0: a uniform grow is required.
	if !cons.AllowInPlaceGrowth {
		// Growth is disabled, so the preferred no-grow cover (even-split-to-delta on fresh FDs up to
		// maxPerFdCap) was already attempted above and found no feasible k — no additional placement is
		// possible here. maxPerFdCap and the T0-clone framing (kNeeded vs kAvail) are recomputed locally
		// just to describe WHY the frozen layout cannot reach the target.
		maxPerFdCap := 0
		if minFd > 0 {
			maxPerFdCap = util.CeilDiv(desiredRaw, minFd)
		}
		kNeeded := util.CeilDiv(delta, T0)
		kAvail := freshCountAtLeast(T0)
		if shortfall := kNeeded - kAvail; shortfall > 0 {
			// The binding constraint is the NUMBER of failure domains, not bytes-per-node: existing FDs are
			// frozen (growth disabled) and uniform distribution forces every new FD to equal the smallest
			// existing one (T0), so the only way to add capacity is one new T0-sized FD per spare node.
			setInfeasible(plan, &InfeasibilityReport{
				Reason: fmt.Sprintf(
					"%s: cannot satisfy clusterCapacity (+%d GiB). The %d existing failure domain(s) are frozen at %d GiB each and cannot grow because dynamic drive scaling for shared drives is disabled, so new capacity can only be added as more %d GiB failure domains — one per node not already running a %s drive container and with %d GiB of free capacity/cores/hugepages/memory. This needs %d such node(s) but only %d is/are available, so %d more node(s) are required. Either add %d more node(s), or enable enableDynamicDriveScalingForSharedDrives to grow the existing containers in place instead (aggregate free capacity elsewhere does not help — capacity on a node already hosting this pool's FD cannot be reused while growth is disabled). The maximum capacity a single failure domain may hold is %d GiB (clusterCapacity raw ÷ (stripeWidth+redundancy+hotSpare) = %d ÷ %d).",
					p, delta, numExisting, T0, T0, p, T0, kNeeded, kAvail, shortfall, shortfall, maxPerFdCap, desiredRaw, minFd),
				Pool:         p.tag(),
				Binding:      "failure domains",
				ShortfallGiB: delta,
				Fixes:        fixesGrowthDisabledFDs(shortfall),
			})
			return
		}
		// Enough candidate nodes exist, but covering the delta with only T0-sized FDs would over-provision
		// beyond maxOverProvisionFraction; the balanced plan therefore needs to grow existing FDs, which is
		// disabled. Either allow growth or align the request to a whole number of T0 chunks.
		setInfeasible(plan, &InfeasibilityReport{
			Reason: fmt.Sprintf(
				"%s: cannot satisfy clusterCapacity (+%d GiB) without growing the %d existing failure domain(s) beyond their current %d GiB each, but dynamic drive scaling for shared drives is disabled. Enable enableDynamicDriveScalingForSharedDrives, or set clusterCapacity to a value that the %d GiB failure-domain size divides evenly. The maximum capacity a single failure domain may hold is %d GiB (clusterCapacity raw ÷ (stripeWidth+redundancy+hotSpare) = %d ÷ %d).",
				p, delta, numExisting, T0, T0, maxPerFdCap, desiredRaw, minFd),
			Pool:         p.tag(),
			Binding:      "drive capacity",
			ShortfallGiB: delta,
			Fixes:        fixesGrowthDisabledOverProvision(T0),
		})
		return
	}
	if float64(best.L-T0) < cons.MinGrowthFraction*float64(T0) {
		// Grow is allowed but too small (below minGrowthFraction); the T0-clone framing (kNeeded T0-sized
		// FDs across kAvail spare nodes) explains the create-new alternative that also fell short.
		kNeeded := util.CeilDiv(delta, T0)
		kAvail := freshCountAtLeast(T0)
		pct := int((100*float64(best.L-T0))/float64(T0) + 0.5)
		setInfeasible(plan, &InfeasibilityReport{
			Reason: fmt.Sprintf(
				"%s: cannot satisfy clusterCapacity — need +%d GiB. Adding failure domains requires %d node(s) not already running a %s drive container with >=%d GiB free each (the uniform per-FD size), but only %d is/are available. The alternative — growing existing containers in place — would raise each by only %d%% (below minGrowthFraction=%.2f), so it is skipped. Resolve by: adding %d more node(s), or raising clusterCapacity by at least one %d GiB failure-domain chunk, or lowering minGrowthFraction.",
				p, delta, kNeeded, p, T0, kAvail, pct, cons.MinGrowthFraction, kNeeded-kAvail, T0),
			Pool:         p.tag(),
			Binding:      "failure domains",
			ShortfallGiB: delta,
			Fixes:        fixesGrowTooSmall(kNeeded-kAvail, T0, cons.MinGrowthFraction),
		})
		return
	}

	// Grow allowed: realize at (N, Lmin) via ONE placeUniform over existing FDs (grown to Lmin) + the kFresh
	// fresh FDs (created at Lmin). New FDs are sized at Lmin (uniformity), not T0.
	chosen := existingFdsAsChosen(p, existingDrives, states, cons)
	kFresh := best.N - numExisting
	chosen = append(chosen, freshChosen(kFresh, best.L)...)
	placeUniform(p, best.L, chosen, existingDrives, cons, growFor, newByNode, newFor)
	finalizeFeasibility()
	if plan.Infeasible == "" && best.total > desiredRaw {
		// Grow path: the numExisting existing FDs are grown in place to best.L, plus kFresh NEW FDs at best.L.
		plan.OverProvisions = append(plan.OverProvisions, overProvisionMsg(numExisting, kFresh, best.L, best.total))
	}
}

// selectUniform picks the smallest N >= minFd (greenfield pool) such that N candidate FDs (headroom-desc,
// per orderFreshFdGroups) can each take T = ceil(desiredRaw/N) as placeUniform would split it; ok=false
// when N runs out.
// preferNodes (may be nil) biases selection toward FDs already carrying a freshly-planned OTHER-pool
// container, so both pools can share a node — see pickPreferringColocated.
func selectUniform(desiredRaw, minFd int, candidates []*fdGroup, preferNodes map[string]struct{}, cons *CapacityConstraints, fit *fdFit) (chosen []*fdGroup, target int, ok bool) {
	most := make([]int, 0, len(candidates))
	for _, g := range candidates {
		most = append(most, fit.maxLevel(g))
	}
	slices.Sort(most)
	for N := max(minFd, 1); N <= len(candidates); N++ {
		target = max(cons.MinChunkSizeGiB, util.CeilDiv(desiredRaw, N))
		if len(most)-sort.SearchInts(most, target) < N {
			continue // fewer than N candidates could hold target even with every host at its room
		}
		if cons.fitBySummedRoom && slices.ContainsFunc(candidates[:N], func(g *fdGroup) bool { return g.headroom < target }) {
			continue // by summed room, the first N candidates must all hold target
		}
		// Same N/target as a plain top-N pick; only WHICH N FDs get filled flips toward co-located ones.
		if picked := pickPreferringColocated(candidates, N, target, preferNodes, fit); len(picked) == N {
			return picked, target, true
		}
	}
	return nil, 0, false
}

// pickPreferringColocated picks N FDs able to take target (fdFit) from the headroom-desc candidates, taking
// co-located ones (member node in preferNodes) first, preserving headroom-desc order within each tier.
func pickPreferringColocated(candidates []*fdGroup, n, target int, preferNodes map[string]struct{}, fit *fdFit) []*fdGroup {
	colocated := func(g *fdGroup) bool {
		for _, ns := range g.nodes {
			if _, ok := preferNodes[ns.nc.NodeName]; ok {
				return true
			}
		}
		return false
	}
	out := make([]*fdGroup, 0, n)
	for _, wantColocated := range []bool{true, false} {
		for _, g := range candidates {
			if len(out) >= n {
				return out
			}
			if colocated(g) == wantColocated && fit.canTake(g, target) {
				out = append(out, g)
			}
		}
	}
	return out
}

// uniformInfeasibleMsg explains why no uniform tiling fits, reporting the per-FD share at the largest
// (most forgiving) N and the smallest candidate FD headroom that falls short of it.
func uniformInfeasibleMsg(p poolKind, desiredRaw, minFd int, candidates []*fdGroup, states map[string]*nodeState, poolUsed map[string]struct{}, cons *CapacityConstraints, fit *fdFit) (msg, binding string, shortfallGiB int) {
	if len(candidates) < minFd {
		msg = fmt.Sprintf(
			"%s: only %d of %d required failure domains have capacity (need at least stripeWidth+redundancyLevel+hotSpare)",
			p, len(candidates), minFd)
		if breakdown := rejectedNodesBreakdown(p, states, poolUsed, cons); breakdown != "" {
			msg += " — " + breakdown
		}
		return msg, "failure domains", 0
	}
	// At the largest N (all candidates) the per-FD share is smallest; even that doesn't fit.
	N := len(candidates)
	T := max(cons.MinChunkSizeGiB, util.CeilDiv(desiredRaw, N))
	// Only FDs that cannot take T are reported.
	smallest := math.MaxInt
	for _, g := range candidates {
		if !fit.canTake(g, T) {
			smallest = min(smallest, fit.maxLevel(g))
		}
	}
	if smallest >= T {
		// Every FD holds T in total, so a multi-host FD fails on its even split across hosts.
		for _, g := range candidates {
			node, need, room := fit.shortHost(g, T)
			if node == "" {
				continue
			}
			msg = fmt.Sprintf(
				"%s: cannot place %d GiB uniformly across %d failure domains — failure domain %s splits its %d GiB share evenly across its hosts, and host %s",
				p, desiredRaw, N, g.nodes[0].nc.FDValue, T, node)
			if need > room {
				msg += fmt.Sprintf(" needs %d GiB but can add %d GiB; add capacity or lower clusterCapacity", need, room)
				return msg, "drive capacity", need - room
			}
			msg += fmt.Sprintf(" would get %d GiB, below the %d GiB minimum for a new drive container; raise clusterCapacity or use failure domains with fewer hosts",
				need, cons.MinChunkSizeGiB)
			return msg, "drive capacity", 0
		}
	}
	msg = fmt.Sprintf(
		"%s: cannot place %d GiB uniformly across %d failure domains — the smallest usable FD holds %d GiB, below the %d GiB per-FD share; add capacity or lower clusterCapacity",
		p, desiredRaw, N, smallest, T)
	return msg, "drive capacity", max(0, T-smallest)
}

// rejectedNodesBreakdown buckets every non-candidate node by its rejection reason and formats each bucket,
// e.g. "n4, n5, n6: no QLC drive capacity" — sorted, with "+N more" tails. Returns "" if nothing rejected.
func rejectedNodesBreakdown(p poolKind, states map[string]*nodeState, poolUsed map[string]struct{}, cons *CapacityConstraints) string {
	const maxNamesPerReason = 6
	const maxReasons = 8

	type reasonGroup struct {
		nodes []string // member names (sorted, capped at maxNamesPerReason)
		total int      // total nodes with this reason (may exceed len(nodes))
	}
	byReason := map[string]*reasonGroup{}
	order := make([]string, 0) // reason text in first-seen (name-sorted) order
	rejected := 0

	add := func(node, reason string) {
		rejected++
		g := byReason[reason]
		if g == nil {
			g = &reasonGroup{}
			byReason[reason] = g
			order = append(order, reason)
		}
		g.total++
		if len(g.nodes) < maxNamesPerReason {
			g.nodes = append(g.nodes, node)
		}
	}

	for _, rj := range rejectedNodes(p, states, poolUsed, cons) {
		switch {
		case strings.HasPrefix(rj.Binding, "already hosts"), strings.HasPrefix(rj.Binding, "ineligible"):
			add(rj.Node, rj.Binding)
		case rj.Binding == "drive capacity" && rj.FreeGiB == 0:
			add(rj.Node, fmt.Sprintf("no %s drive capacity", p))
		default:
			add(rj.Node, fmt.Sprintf("%s limits usable %s to %d GiB (below the %d GiB minimum chunk)", rj.Binding, p, rj.FreeGiB, rj.NeededGiB))
		}
	}
	if rejected == 0 {
		return ""
	}

	parts := make([]string, 0, len(order))
	for i, reason := range order {
		if i >= maxReasons {
			parts = append(parts, fmt.Sprintf("(+%d more reason(s))", len(order)-maxReasons))
			break
		}
		g := byReason[reason]
		list := strings.Join(g.nodes, ", ")
		if g.total > len(g.nodes) {
			list += fmt.Sprintf(" (+%d more)", g.total-len(g.nodes))
		}
		parts = append(parts, fmt.Sprintf("%s: %s", list, reason))
	}
	return fmt.Sprintf("%d node(s) cannot host a %s failure domain: %s", rejected, p, strings.Join(parts, "; "))
}

// existingFdsAsChosen builds one *fdGroup per existing pool-bearing FD (member nodes, headroom desc) so
// they can join placeUniform alongside fresh FDs (g.headroom is left zero; placeUniform reads only g.nodes).
// Cap-0 (other-pool) containers are included so a TLC-only FD can be converted to mixed for the QLC pool.
func existingFdsAsChosen(p poolKind, existingDrives []ExistingContainer, states map[string]*nodeState, cons *CapacityConstraints) []*fdGroup {
	byFd := map[string]*fdGroup{}
	order := make([]*fdGroup, 0)
	seen := map[string]struct{}{}
	for i := range existingDrives {
		c := &existingDrives[i]
		if c.FDValue == "" || c.Unscheduled || c.Node == "" || states[c.Node] == nil {
			continue
		}
		// An other-pool-only FD isn't pre-existing for this pool — it belongs to the fresh/greenfield path.
		if poolExistingFds(p, []ExistingContainer{*c}) == 0 {
			continue
		}
		g := byFd[c.FDValue]
		if g == nil {
			g = &fdGroup{}
			byFd[c.FDValue] = g
			order = append(order, g)
		}
		if _, dup := seen[c.Node]; dup {
			continue
		}
		seen[c.Node] = struct{}{}
		g.nodes = append(g.nodes, states[c.Node])
	}
	for _, g := range order {
		sortNodesByHeadroomDesc(g.nodes, p, cons)
	}
	return order
}

// sortNodesByHeadroomDesc orders an FD group's member node states by pool-p headroom desc (node name asc to
// tie-break), so an even split that rounds an extra GiB onto the first hosts lands them on the fattest nodes.
func sortNodesByHeadroomDesc(nodes []*nodeState, p poolKind, cons *CapacityConstraints) {
	sort.SliceStable(nodes, func(i, j int) bool {
		hi, hj := nodes[i].nodeHeadroom(p, cons, false), nodes[j].nodeHeadroom(p, cons, false)
		if hi != hj {
			return hi > hj
		}
		return nodes[i].nc.NodeName < nodes[j].nc.NodeName
	})
}

// existingDriveByNode maps each node to its existing scheduled drive container; such a node grows in place
// instead of creating a new container.
func existingDriveByNode(existingDrives []ExistingContainer) map[string]ExistingContainer {
	out := map[string]ExistingContainer{}
	for i := range existingDrives {
		c := existingDrives[i]
		if c.Node != "" && !c.Unscheduled {
			out[c.Node] = c
		}
	}
	return out
}

// createRoom is the room and minimum chunk for CREATING pool p capacity on ns, and whether it charges the
// base memory of a new container (not when this plan already creates one there).
func createRoom(ns *nodeState, p poolKind, cons *CapacityConstraints, newByNode map[string]*NewContainer) (room, minAdd int, includeBase bool) {
	nn, planned := newByNode[ns.nc.NodeName]
	includeBase = !planned
	minAdd = cons.MinChunkSizeGiB
	if planned && poolCapNew(nn, p) > 0 {
		minAdd = 1 // top-up to an already-created this-pool container may be small
	}
	return ns.nodeHeadroom(p, cons, includeBase), minAdd, includeBase
}

// fdFit answers whether an FD can take a level the way placeUniform would split and place it.
type fdFit struct {
	p              poolKind
	cons           *CapacityConstraints
	existingOnNode map[string]ExistingContainer
	newByNode      map[string]*NewContainer
}

func newFdFit(p poolKind, cons *CapacityConstraints, existingDrives []ExistingContainer, newByNode map[string]*NewContainer) *fdFit {
	return &fdFit{p: p, cons: cons, existingOnNode: existingDriveByNode(existingDrives), newByNode: newByNode}
}

// canTake reports whether every host of g can hold its even share of level; placeUniform rolls the FD back
// when any host falls short, so summed headroom is not enough.
func (f *fdFit) canTake(g *fdGroup, level int) bool {
	if f.cons.fitBySummedRoom {
		return g.headroom >= level
	}
	node, _, _ := f.shortHost(g, level)
	return len(g.nodes) > 0 && node == ""
}

// maxLevel bounds the levels g can take: no host holds more than its room, plus what an existing
// container already has.
func (f *fdFit) maxLevel(g *fdGroup) int {
	if f.cons.fitBySummedRoom {
		return g.headroom
	}
	sum := 0
	for _, ns := range g.nodes {
		if ec, ok := f.existingOnNode[ns.nc.NodeName]; ok {
			sum += max(0, poolCap(&ec, f.p)+ns.nodeHeadroom(f.p, f.cons, false))
			continue
		}
		room, _, _ := createRoom(ns, f.p, f.cons, f.newByNode)
		sum += max(0, room)
	}
	return sum
}

// shortHost returns the first host of g that cannot hold its even share of level, with the capacity it
// needs and the room it has; "" when every host fits.
func (f *fdFit) shortHost(g *fdGroup, level int) (node string, need, room int) {
	n := len(g.nodes)
	for i, ns := range g.nodes {
		share := level / n
		if i < level%n {
			share++
		}
		if share == 0 {
			continue
		}
		if ec, ok := f.existingOnNode[ns.nc.NodeName]; ok {
			need, room = share-poolCap(&ec, f.p), ns.nodeHeadroom(f.p, f.cons, false)
			if need > room {
				return ns.nc.NodeName, need, room
			}
			continue
		}
		var minAdd int
		room, minAdd, _ = createRoom(ns, f.p, f.cons, f.newByNode)
		if room < share || share < minAdd {
			return ns.nc.NodeName, share, room
		}
	}
	return "", 0, 0
}

// placeUniform is the ONE placement primitive: makes each chosen FD hold exactly `T` of pool p, split
// EVENLY across the FD's member hosts. Per host: an existing container is GROWN (cross-pool conversion or
// same-pool top-up); otherwise a new one is CREATED (MinChunk floor, base memory charged once). An FD that
// cannot reach `T` is rolled back and skipped — poolFeasibility then flags the shortfall.
func placeUniform(
	p poolKind,
	target int,
	chosen []*fdGroup,
	existingDrives []ExistingContainer,
	cons *CapacityConstraints,
	growFor func(ExistingContainer) *ContainerGrowth,
	newByNode map[string]*NewContainer,
	newFor func(node, fd string) *NewContainer,
) {
	// A node carrying any existing drive container grows in place; one without creates a new container.
	existingOnNode := existingDriveByNode(existingDrives)

	for _, g := range chosen {
		if len(g.nodes) == 0 {
			continue
		}
		fdValue := g.nodes[0].nc.FDValue

		// T split as evenly as possible across member hosts (first `rem` get one extra GiB); each host's
		// share is the ADDITIONAL pool-p capacity needed, net of what it already holds.
		nHosts := len(g.nodes)
		base := target / nHosts
		rem := target % nHosts

		// Roll back the whole FD if it cannot reach T (mirror consume/grow exactly).
		type undo struct {
			ns      *nodeState
			add     int
			inc     bool
			grow    bool
			grewFor ExistingContainer
		}
		var moves []undo
		placedFD := 0
		for hi, ns := range g.nodes {
			share := base
			if hi < rem {
				share++
			}
			node := ns.nc.NodeName
			// Existing same-pool capacity on this node already contributes; only the deficit toward `share`.
			ec, hasExisting := existingOnNode[node]
			cur := 0
			if hasExisting {
				cur = poolCap(&ec, p)
			}
			need := share - cur
			if need <= 0 {
				placedFD += min(cur, share)
				continue
			}
			if hasExisting {
				// GROW path (same-pool top-up OR cross-pool conversion of an other-pool container to mixed).
				room := ns.nodeHeadroom(p, cons, false)
				add := min(need, room)
				if add <= 0 {
					continue
				}
				addPoolGrowth(growFor(ec), p, add)
				ns.consume(p, add, cons, false)
				moves = append(moves, undo{ns: ns, add: add, grow: true, grewFor: ec})
				placedFD += cur + add
				continue
			}
			// CREATE path.
			room, minAdd, includeBase := createRoom(ns, p, cons, newByNode)
			if room <= 0 {
				continue
			}
			add := min(need, room)
			if add < minAdd {
				continue
			}
			addPoolNew(newFor(node, fdValue), p, add)
			ns.consume(p, add, cons, includeBase)
			moves = append(moves, undo{ns: ns, add: add, inc: includeBase})
			placedFD += add
		}
		if placedFD < target {
			// Could not reach the uniform level on this FD; roll back and skip it.
			for i := range moves {
				m := &moves[i]
				if m.grow {
					addPoolGrowth(growFor(m.grewFor), p, -m.add)
					ns := m.ns
					ns.unconsume(p, m.add, cons, false)
				} else {
					node := m.ns.nc.NodeName
					addPoolNew(newFor(node, fdValue), p, -m.add)
					m.ns.unconsume(p, m.add, cons, m.inc)
					if n := newByNode[node]; n.TlcGiB == 0 && n.QlcGiB == 0 {
						delete(newByNode, node) // nothing left to create there
					}
				}
			}
		}
	}
}

// poolExistingFds counts the distinct failure domains among this cluster's existing containers that
// already carry pool p.
func poolExistingFds(p poolKind, existingDrives []ExistingContainer) int {
	fds := map[string]struct{}{}
	for i := range existingDrives {
		if poolCap(&existingDrives[i], p) > 0 && existingDrives[i].FDValue != "" {
			fds[existingDrives[i].FDValue] = struct{}{}
		}
	}
	return len(fds)
}

// poolCurrent sums this cluster's current capacity for pool p across its existing drive containers.
func poolCurrent(existingDrives []ExistingContainer, p poolKind) int {
	sum := 0
	for i := range existingDrives {
		sum += poolCap(&existingDrives[i], p)
	}
	return sum
}

// poolNodeUsed is the set of nodes already hosting a pool-p container; they are grown in place, never
// given a sibling (one container of a type per host in AUTO mode), so fresh placement skips them.
func poolNodeUsed(existingDrives []ExistingContainer, p poolKind) map[string]struct{} {
	used := map[string]struct{}{}
	for i := range existingDrives {
		if poolCap(&existingDrives[i], p) > 0 && existingDrives[i].Node != "" {
			used[existingDrives[i].Node] = struct{}{}
		}
	}
	return used
}

// allDriveNodes is the set of nodes hosting ANY existing drive container (any pool). Used to bar fresh
// placement from every occupied node when in-place growth is disabled (see freshExclusion).
func allDriveNodes(existingDrives []ExistingContainer) map[string]struct{} {
	used := map[string]struct{}{}
	for i := range existingDrives {
		c := &existingDrives[i]
		if c.Node == "" {
			continue
		}
		if c.TlcGiB > 0 || c.QlcGiB > 0 {
			used[c.Node] = struct{}{}
		}
	}
	return used
}

// freshExclusion returns the nodes fresh placement must avoid: normally just nodes already hosting THIS
// pool (a different-pool node can still be converted to mixed via placeUniform's grow path); but with
// in-place growth disabled, every node hosting any drive container is excluded since none may be converted.
func freshExclusion(existingDrives []ExistingContainer, p poolKind, cons *CapacityConstraints) map[string]struct{} {
	if cons.AllowInPlaceGrowth {
		return poolNodeUsed(existingDrives, p)
	}
	return allDriveNodes(existingDrives)
}

// OverProvisionCapGiB is the GiB a pool may exceed its desired raw capacity without triggering the
// ClusterCapacityShrink advisory — the create-new-before-grow path over-provisions by up to one uniform
// chunk on purpose, so intentional overage stays silent. Also suppresses the advisory for a
// clusterCapacity downsize smaller than this fraction.
func OverProvisionCapGiB(desiredRaw int, cons *CapacityConstraints) int {
	if desiredRaw <= 0 {
		return 0
	}
	return int(cons.MaxOverProvisionFraction * float64(desiredRaw))
}

// shrinkMsg is the ClusterCapacityShrink advisory for an over-provisioned pool (never auto-applied).
func shrinkMsg(p poolKind, desiredRaw, current int) string {
	return fmt.Sprintf(
		"%s capacity is over-provisioned by %d GiB (desired %d, current %d); delete WekaContainers manually to shrink — the operator never auto-shrinks",
		p, current-desiredRaw, desiredRaw, current)
}

// resolveExactNewFds maps an explicit driveContainers count (targetFds) onto the exact number of fresh FDs
// to add, or -1 when unset (auto). Fails fast if the pin is below FDs already present or makes a new FD's
// share, ceil(desiredRaw/targetFds), smaller than MinChunk.
func resolveExactNewFds(p poolKind, targetFds int, existingDrives []ExistingContainer, desiredRaw int, cons *CapacityConstraints) (newFds int, errMsg string) {
	if targetFds <= 0 {
		return -1, ""
	}
	existingFds := poolExistingFds(p, existingDrives)
	exactNewFds := targetFds - existingFds
	if exactNewFds < 0 {
		return 0, fmt.Sprintf(
			"%s: driveContainers requires %d failure domains for this pool but %d already exist; the operator never removes containers — delete them manually to reduce the count",
			p, targetFds, existingFds)
	}
	if share := util.CeilDiv(desiredRaw, targetFds); exactNewFds > 0 && share < cons.MinChunkSizeGiB {
		return 0, fmt.Sprintf(
			"%s: driveContainers gives this pool %d failure domains, so a per-container share of %d GiB, below the %d GiB minimum chunk; reduce driveContainers or raise clusterCapacity",
			p, targetFds, share, cons.MinChunkSizeGiB)
	}
	return exactNewFds, ""
}

// fdGroup is a failure domain's candidate nodes for new-container placement: its member node states
// (headroom desc) and aggregate headroom (sum over members) for the fit check. Built by orderFreshFdGroups.
type fdGroup struct {
	nodes    []*nodeState // nodes in this FD, headroom desc (inherited from cands' order)
	headroom int          // aggregate FD headroom (sum over its candidate nodes), for the fit check
	// colocated: set by colocatedFirst when a member node already carries the OTHER pool's pending
	// container. takeFreshAtLevel prefers it, since that node is where both pools should co-locate as one
	// mixed container.
	colocated bool
}

// takeFreshAtLevel returns up to k fresh candidate FDs that can host `level`, co-located FDs first (each
// tier headroom-desc).
func takeFreshAtLevel(fresh []*fdGroup, k, level int, fit *fdFit) []*fdGroup {
	out := make([]*fdGroup, 0, k)
	for _, wantColocated := range []bool{true, false} {
		for _, g := range fresh {
			if len(out) >= k {
				return out
			}
			if g.colocated == wantColocated && fit.canTake(g, level) {
				out = append(out, g)
			}
		}
	}
	return out
}

// freshIneligibleReason is why a node cannot start a new container in this plan, "" when it can. A node
// still hosting this cluster's drive container being deleted is barred until that container is gone: a
// drive container placed there evicts itself (enforceNodeAffinity "scheduling race") while the old one
// still claims the node, and planning around the old pod's still-charged resources splits mixed
// replacements into single-type ones.
func (ns *nodeState) freshIneligibleReason() string {
	if ns.nc.IneligibleReason != "" {
		return ns.nc.IneligibleReason
	}
	if ns.hasDeletingDriveContainer {
		return "drive container still being deleted"
	}
	return ""
}

// orderFreshFdGroups returns FDs with placeable headroom for pool p (candidate nodes not in poolNodeUsed,
// each >= MinChunk), grouped by FDValue, ordered by best-node headroom desc. Shared by selectUniform,
// placeUniform, and the uniform-increase scan so they agree on the candidate set and order.
func orderFreshFdGroups(p poolKind, states map[string]*nodeState, poolNodeUsed map[string]struct{}, cons *CapacityConstraints) []*fdGroup {
	type cand struct {
		ns       *nodeState
		headroom int
	}
	var cands []cand
	for _, ns := range states {
		if _, used := poolNodeUsed[ns.nc.NodeName]; used {
			continue
		}
		// Ineligible nodes never start a fresh FD here; existingFdsAsChosen still counts one that already
		// hosts a container in this pool, so a cordoned backend's existing drives stay in the plan.
		if ns.freshIneligibleReason() != "" {
			continue
		}
		if h := ns.nodeHeadroom(p, cons, true); h >= cons.MinChunkSizeGiB {
			cands = append(cands, cand{ns, h})
		}
	}
	slices.SortFunc(cands, func(a, b cand) int {
		return cmp.Or(cmp.Compare(b.headroom, a.headroom), strings.Compare(a.ns.nc.NodeName, b.ns.nc.NodeName))
	})
	byFD := map[string]*fdGroup{}
	order := make([]*fdGroup, 0, len(cands)) // FDs in first-seen order == best-node-headroom desc
	for _, c := range cands {
		g := byFD[c.ns.nc.FDValue]
		if g == nil {
			g = &fdGroup{}
			byFD[c.ns.nc.FDValue] = g
			order = append(order, g)
		}
		g.nodes = append(g.nodes, c.ns)
		g.headroom += c.headroom
	}
	return order
}

// poolCapNew returns a new container's capacity for the given pool.
func poolCapNew(n *NewContainer, p poolKind) int {
	if p == poolTLC {
		return n.TlcGiB
	}
	return n.QlcGiB
}

// otherPool returns the pool that is NOT p (there are exactly two).
func otherPool(p poolKind) poolKind {
	if p == poolTLC {
		return poolQLC
	}
	return poolTLC
}

// otherPoolPreferNodes is the set of nodes whose pending new container (placed earlier in this plan)
// carries the other pool but not p — placing p there yields one fresh mixed container, so fresh placement
// biases toward them. Excludes existing single-pool containers: co-location only happens by creating a
// fresh mixed container on an empty node, not by converting an already-running one.
func otherPoolPreferNodes(p poolKind, newByNode map[string]*NewContainer) map[string]struct{} {
	other := otherPool(p)
	out := map[string]struct{}{}
	for node, n := range newByNode {
		if poolCapNew(n, other) > 0 && poolCapNew(n, p) == 0 {
			out[node] = struct{}{}
		}
	}
	return out
}

// colocatedFirst stable-partitions fresh FD groups so those with any member node in preferNodes come
// first (co-location candidates), preserving input order within each partition. Used on the uniform-
// increase fresh candidate list so takeFreshAtLevel draws co-located FDs first — an under-capacity
// co-located node is still skipped and placement falls back to a split. No-op when preferNodes is empty.
func colocatedFirst(groups []*fdGroup, preferNodes map[string]struct{}) []*fdGroup {
	if len(preferNodes) == 0 {
		return groups
	}
	isColocated := func(g *fdGroup) bool {
		for _, ns := range g.nodes {
			if _, ok := preferNodes[ns.nc.NodeName]; ok {
				return true
			}
		}
		return false
	}
	front := make([]*fdGroup, 0, len(groups))
	back := make([]*fdGroup, 0, len(groups))
	for _, g := range groups {
		if isColocated(g) {
			g.colocated = true // primary tier in takeFreshAtLevel
			front = append(front, g)
		} else {
			back = append(back, g)
		}
	}
	return append(front, back...)
}

// poolPlaceableFds counts the FDs pool p can use: those already holding it plus fresh candidates.
func poolPlaceableFds(p poolKind, existingDrives []ExistingContainer, states map[string]*nodeState, cons *CapacityConstraints) int {
	fds := map[string]struct{}{}
	for i := range existingDrives {
		if c := &existingDrives[i]; c.FDValue != "" && poolCap(c, p) > 0 {
			fds[c.FDValue] = struct{}{}
		}
	}
	for _, g := range orderFreshFdGroups(p, states, freshExclusion(existingDrives, p, cons), cons) {
		fds[g.nodes[0].nc.FDValue] = struct{}{}
	}
	return len(fds)
}

// countPoolCapableNodes counts nodes that can physically host pool p (have its drive type) — spatial
// constraint, not free space — so PlanCapacity can plan the more constrained pool first. An ineligible
// node (cordoned/not ready/untolerated taint) counts only when poolUsed already credits it with a pool-p
// container, since fresh placement can never land on it and would otherwise inflate the candidate count.
func countPoolCapableNodes(states map[string]*nodeState, poolUsed map[string]struct{}, p poolKind) int {
	n := 0
	for name, ns := range states {
		capacity := ns.nc.TlcGiB
		if p == poolQLC {
			capacity = ns.nc.QlcGiB
		}
		if capacity <= 0 {
			continue
		}
		if ns.freshIneligibleReason() != "" {
			if _, used := poolUsed[name]; !used {
				continue
			}
		}
		n++
	}
	return n
}

// poolFeasibility returns a non-empty reason when the pool cannot be satisfied: capacity left
// unplaced, or fewer than minFd distinct failure domains carry the pool after planning.
func poolFeasibility(
	p poolKind,
	minFd, remaining int,
	existingDrives []ExistingContainer,
	growth map[string]*ContainerGrowth,
	newByNode map[string]*NewContainer,
	cons *CapacityConstraints,
) string {
	if remaining > 0 {
		if !cons.AllowInPlaceGrowth {
			// Name the real cause: growth was disabled, not a lack of capacity.
			return fmt.Sprintf(
				"%s: dynamic drive scaling for shared drives is disabled; cannot place %d GiB of growth on new failure domains and existing containers are not extended — add nodes/capacity or enable enableDynamicDriveScalingForSharedDrives",
				p, remaining)
		}
		return fmt.Sprintf("%s: cannot place %d GiB — not enough node capacity/cores/hugepages/memory across candidate failure domains", p, remaining)
	}
	// Count the FINAL state: a TLC-only container grown into this pool now carries it.
	if fds := finalPerFD(p, existingDrives, growth, newByNode); len(fds) < minFd {
		return fmt.Sprintf("%s: only %d of %d required failure domains have capacity (need at least stripeWidth+redundancyLevel+hotSpare)", p, len(fds), minFd)
	}
	return ""
}

// pinnedDriveFds chooses the failure domains a pinned driveContainers=N uses and returns, per pool that
// needs capacity placed, the chosen FDs that pool fills (a pool with nothing to place is absent). A drive
// container carries every drive type on its node, so one FD serves both pools when it has both. order is
// the placement order (planCapacity's).
//
// A pool gets at most maxFds FDs (beyond that its share drops below MinChunk), and an FD whose free room is
// below the pool's share at maxFds is never a candidate for it. pinChoice.choose then takes, in order:
//  1. every FD that already holds a drive container (the operator never removes one);
//  2. FDs that can take every pool being placed, most free capacity first;
//  3. per pool, its roomiest other FDs until it has minFd;
//  4. the rest one at a time: first to a pool whose share looks too big for its chosen FDs, then to the
//     pool with the larger share.
//
// If that cannot reach N, one FD less is shared (an FD both pools share counts once) and the choice is
// repeated. Otherwise pinChoice.narrowFailing places each chosen FD's pools on a copy of its nodes with
// placement's own code; FDs share no nodes, so this is what placement will do there. An FD that fails with
// both pools is used for one pool only from then on, one that fails for a single pool is dropped for it,
// and the choice is repeated. Every step narrows the choice, so the loop ends.
func pinnedDriveFds(d DesiredCapacity, minFd int, order []poolKind, existingDrives []ExistingContainer, states map[string]*nodeState, cons *CapacityConstraints) (fdsByPool map[poolKind]map[string]struct{}, refused *InfeasibilityReport) {
	total := d.DriveContainers
	refuse := func(format string, args ...any) *InfeasibilityReport {
		return &InfeasibilityReport{Reason: fmt.Sprintf(format, args...), Binding: "driveContainers", Fixes: fixesDriveContainers(0)}
	}
	// withCause names what a refused FD failed on: when that is the cores, the fix is driveCores.
	withCause := func(r, f *InfeasibilityReport) *InfeasibilityReport {
		if f != nil {
			r.Reason += "; " + f.Reason
			if f.Binding != "driveContainers" {
				r.Binding, r.Fixes = f.Binding, append(f.Fixes, r.Fixes...)
			}
		}
		return r
	}
	if total < minFd {
		return nil, refuse("driveContainers=%d is below the required %d failure domains (stripeWidth+redundancyLevel+hotSpare)", total, minFd)
	}
	c := newPinChoice(d, total, order, existingDrives, states, cons)
	if len(c.pools) == 0 {
		return nil, nil
	}
	if len(c.existing) > total {
		return nil, refuse(
			"driveContainers=%d is below the %d failure domains that already hold drive containers; the operator never removes containers — delete them manually or raise driveContainers",
			total, len(c.existing))
	}
	for {
		if !c.choose(total, minFd) {
			// Too few FDs: an FD counts once however many pools it holds, so sharing one less may reach N.
			if c.shareLess() {
				continue
			}
			r := refuse("driveContainers=%d cannot be honored: only %d failure domains can hold a drive container of this capacity", total, len(c.used))
			for _, pp := range c.pools {
				r.Reason += pp.chunkNote(c.cons)
			}
			return nil, withCause(r, c.lastFail)
		}
		if !c.narrowFailing() {
			break
		}
	}
	fdsByPool = map[poolKind]map[string]struct{}{}
	for _, pp := range c.pools {
		if len(pp.set) < minFd {
			cause := pp.lastFail
			if pp.candidates < minFd {
				cause = nil // too few FDs before any was refused: no setting of the refused one would help
			}
			return nil, withCause(refuse(
				"driveContainers=%d gives %s only %d failure domains that can hold its share, below the required %d (stripeWidth+redundancyLevel+hotSpare); raise driveContainers or add nodes with free %s capacity%s",
				total, pp.p, len(pp.set), minFd, pp.p, pp.chunkNote(c.cons)), cause)
		}
		fdsByPool[pp.p] = pp.set
	}
	return fdsByPool, nil
}

// pinPool is one pool being placed under a pinned driveContainers.
type pinPool struct {
	p       poolKind
	desired int
	holds   map[string]bool     // FDs with an existing container of this pool (resolveExactNewFds counts these)
	grows   map[string]bool     // those of them with a container on an inventory node, which placement grows
	fresh   map[string]*fdGroup // FDs where this pool can get new capacity
	byRoom  []string            // fresh FDs, most free room first
	set     map[string]struct{} // chosen FDs this pool fills
	minRoom int                 // smallest free room among the chosen fresh FDs
	maxFds  int                 // most FDs worth giving it: beyond this its share drops below MinChunk
	joins   int                 // most FDs holding only other pools' containers it may be added to
	// lastFail is why the last FD refused for this pool failed.
	lastFail *InfeasibilityReport
	// candidates is how many FDs the pool could take before any was refused.
	candidates int
	// chunkCapped is whether MinChunk, not the FD count, sets maxFds.
	chunkCapped bool
}

// chunkNote names MinChunk when it, not the failure domains available, limits how many FDs the pool fills.
func (pp *pinPool) chunkNote(cons *CapacityConstraints) string {
	if !pp.chunkCapped {
		return ""
	}
	return fmt.Sprintf("; %s fills at most %d of them, as its %d GiB spread wider would be below the %d GiB minimum virtual drive",
		pp.p, pp.maxFds, pp.desired, cons.MinChunkSizeGiB)
}

// share is the per-FD capacity at the current choice, as planPoolExplicit's T.
func (pp *pinPool) share() int { return util.CeilDiv(pp.desired, max(1, len(pp.set))) }

func (pp *pinPool) takes(fd string) bool { return pp.holds[fd] || pp.fresh[fd] != nil }

type pinChoice struct {
	d              DesiredCapacity
	existingDrives []ExistingContainer
	cons           *CapacityConstraints
	nodesByFd      map[string][]*nodeState
	pools          []*pinPool      // in placement order
	existing       []string        // FDs already holding a drive container
	shared         []string        // fresh FDs every pool can take, most summed free room first
	noShare        map[string]bool // FDs that take one pool only: a new FD one, an existing FD only those it holds
	used           map[string]bool // chosen FDs
	lastFail       *InfeasibilityReport
}

func newPinChoice(d DesiredCapacity, total int, order []poolKind, existingDrives []ExistingContainer, states map[string]*nodeState, cons *CapacityConstraints) *pinChoice {
	c := &pinChoice{d: d, existingDrives: existingDrives, cons: cons, noShare: map[string]bool{}, nodesByFd: map[string][]*nodeState{}}
	for _, ns := range states {
		c.nodesByFd[ns.nc.FDValue] = append(c.nodesByFd[ns.nc.FDValue], ns)
	}
	desired := map[poolKind]int{poolTLC: d.TlcRawGiB, poolQLC: d.QlcRawGiB}
	for _, p := range order {
		if !CapacityShort(poolCurrent(existingDrives, p), desired[p], cons) {
			continue // nothing to place: planPool leaves this pool as it is
		}
		pp := &pinPool{p: p, desired: desired[p], holds: map[string]bool{}, grows: map[string]bool{}, fresh: map[string]*fdGroup{}}
		for i := range existingDrives {
			if e := &existingDrives[i]; e.FDValue != "" && poolCap(e, p) > 0 {
				pp.holds[e.FDValue] = true
			}
		}
		for _, g := range existingFdsAsChosen(p, existingDrives, states, cons) {
			pp.grows[g.nodes[0].nc.FDValue] = true
		}
		groups := orderFreshFdGroups(p, states, freshExclusion(existingDrives, p, cons), cons)
		// The largest count whose share, ceil(desired/count), is still MinChunk.
		fdCap, chunkFds := min(total, len(pp.holds)+len(groups)), (pp.desired-1)/(cons.MinChunkSizeGiB-1)
		pp.maxFds, pp.chunkCapped = max(1, min(fdCap, chunkFds)), chunkFds < fdCap
		pp.joins = pp.maxFds
		// The smallest share this pool can get is at maxFds; an FD with less free room than that never
		// fits, so it is not a candidate.
		smallest := util.CeilDiv(pp.desired, pp.maxFds)
		for _, g := range groups {
			if fd := g.nodes[0].nc.FDValue; fd != "" && !pp.holds[fd] && g.headroom >= smallest {
				pp.fresh[fd] = g
				pp.byRoom = append(pp.byRoom, fd)
			}
		}
		sortByRoom(pp.byRoom, func(fd string) int { return pp.fresh[fd].headroom })
		pp.candidates = len(pp.holds) + len(pp.fresh)
		c.pools = append(c.pools, pp)
	}
	isExisting := map[string]bool{}
	for i := range existingDrives {
		if fd := existingDrives[i].FDValue; fd != "" && !isExisting[fd] {
			isExisting[fd] = true
			c.existing = append(c.existing, fd)
		}
	}
	sort.Strings(c.existing)
	if len(c.pools) == 0 {
		return c
	}
	for _, fd := range c.pools[0].byRoom {
		if !isExisting[fd] && c.takenByAll(fd) {
			c.shared = append(c.shared, fd)
		}
	}
	sortByRoom(c.shared, func(fd string) int {
		room := 0
		for _, pp := range c.pools {
			room += pp.fresh[fd].headroom
		}
		return room
	})
	return c
}

func (c *pinChoice) takenByAll(fd string) bool {
	for _, pp := range c.pools {
		if !pp.takes(fd) {
			return false
		}
	}
	return true
}

func (c *pinChoice) anyPoolFull() bool {
	for _, pp := range c.pools {
		if len(pp.set) >= pp.maxFds {
			return true
		}
	}
	return false
}

func (c *pinChoice) add(fd string, pools ...*pinPool) {
	c.used[fd] = true
	for _, pp := range pools {
		pp.set[fd] = struct{}{}
		if g := pp.fresh[fd]; g != nil {
			pp.minRoom = min(pp.minRoom, g.headroom)
		}
	}
}

// choose picks total FDs in the order documented on pinnedDriveFds; false when it runs out of candidates.
func (c *pinChoice) choose(total, minFd int) bool {
	c.used = map[string]bool{}
	for _, pp := range c.pools {
		pp.set, pp.minRoom = map[string]struct{}{}, math.MaxInt
	}

	// 1. FDs already holding a drive container, for every pool they hold, then for the pools they can
	// take: up to each pool's joins and maxFds.
	for _, fd := range c.existing {
		var to []*pinPool
		for _, pp := range c.pools {
			if pp.holds[fd] {
				to = append(to, pp)
			}
		}
		c.add(fd, to...)
	}
	for _, pp := range c.pools {
		joined := 0
		for _, fd := range c.existing {
			if joined == pp.joins || len(pp.set) >= pp.maxFds {
				break
			}
			if _, in := pp.set[fd]; !in && pp.fresh[fd] != nil && !c.noShare[fd] {
				c.add(fd, pp)
				joined++
			}
		}
	}

	// 2. FDs every pool can take, while no pool is at its maxFds.
	for _, fd := range c.shared {
		if len(c.used) == total || c.anyPoolFull() {
			break
		}
		if !c.used[fd] && !c.noShare[fd] && c.takenByAll(fd) {
			c.add(fd, c.pools...)
		}
	}

	// nextFor is pool i's roomiest unchosen FD ("" once the pool is at maxFds); a cursor keeps one choose
	// call linear in the FD count.
	cursor := make([]int, len(c.pools))
	nextFor := func(i int) string {
		pp := c.pools[i]
		if len(pp.set) >= pp.maxFds {
			return ""
		}
		for ; cursor[i] < len(pp.byRoom); cursor[i]++ {
			if fd := pp.byRoom[cursor[i]]; !c.used[fd] && pp.fresh[fd] != nil {
				return fd
			}
		}
		return ""
	}

	// 3. Each pool up to minFd.
	for i, pp := range c.pools {
		for len(pp.set) < minFd && len(c.used) < total {
			fd := nextFor(i)
			if fd == "" {
				break
			}
			c.add(fd, pp)
		}
	}

	// 4. The rest: first a pool whose share looks too big for its smallest chosen FD (summed free room, a
	// hint only; placeOn decides), then the pool with the larger share.
	needier := func(a, b *pinPool) bool {
		if aShort, bShort := a.share() > a.minRoom, b.share() > b.minRoom; aShort != bShort {
			return aShort
		}
		return a.share() > b.share()
	}
	for len(c.used) < total {
		best := -1
		for i, pp := range c.pools {
			if nextFor(i) != "" && (best < 0 || needier(pp, c.pools[best])) {
				best = i
			}
		}
		if best < 0 {
			return false
		}
		c.add(nextFor(best), c.pools[best])
	}
	return true
}

// shareLess lets the chosen FDs hold fewer pools, so a pool takes another FD instead: first a new FD
// several pools share stops being shared (least room first), else a pool that has an unchosen FD to take
// instead joins one existing FD less. False when neither is left.
func (c *pinChoice) shareLess() bool {
	for i := len(c.shared) - 1; i >= 0; i-- {
		on := 0
		for _, pp := range c.pools {
			if _, ok := pp.set[c.shared[i]]; ok {
				on++
			}
		}
		if on > 1 {
			c.noShare[c.shared[i]] = true
			return true
		}
	}
	for _, pp := range c.pools {
		joined := 0
		for _, fd := range c.existing {
			if _, ok := pp.set[fd]; ok && !pp.holds[fd] {
				joined++
			}
		}
		if joined > 0 && slices.ContainsFunc(pp.byRoom, func(fd string) bool { return !c.used[fd] && pp.fresh[fd] != nil }) {
			pp.joins = joined - 1
			return true
		}
	}
	return false
}

// narrowFailing places every chosen FD's pools on a copy of its nodes (placeOn). An FD that fails with
// several pools is kept for one pool only from then on; one that fails for a single pool is dropped for
// it. Only FDs with a fresh choice are checked, since only those can change: an FD that already holds its
// pools is left for placement to report. Reports whether anything changed.
func (c *pinChoice) narrowFailing() bool {
	fds := make([]string, 0, len(c.used))
	for fd := range c.used {
		fds = append(fds, fd)
	}
	sort.Strings(fds) // lastFail is then the same on every run
	changed := false
	for _, fd := range fds {
		var on []*pinPool
		var fresh *pinPool
		for _, pp := range c.pools {
			if _, ok := pp.set[fd]; ok {
				on = append(on, pp)
				if pp.fresh[fd] != nil {
					fresh = pp
				}
			}
		}
		if fresh == nil {
			continue
		}
		fail := c.placeOn(fd, on)
		if fail == nil {
			continue
		}
		fail.Reason = fmt.Sprintf("for example failure domain %s: %s", fd, fail.Reason)
		c.lastFail = fail
		for _, pp := range on {
			pp.lastFail = fail
		}
		if len(on) > 1 {
			c.noShare[fd] = true
		} else {
			delete(fresh.fresh, fd)
		}
		changed = true
	}
	return changed
}

// placeOn runs the placement (fillPinned, then the per-container checks planCapacity makes next) for the
// pools at their shares on a copy of fd's nodes; FDs share no nodes, so this is what placement does there.
// Returns why it fails, nil when every pool reaches its share and every container passes.
func (c *pinChoice) placeOn(fd string, on []*pinPool) *InfeasibilityReport {
	copies := map[string]*nodeState{}
	for _, ns := range c.nodesByFd[fd] {
		cp := *ns
		copies[ns.nc.NodeName] = &cp
	}
	growth, newByNode := map[string]*ContainerGrowth{}, map[string]*NewContainer{}
	grown := map[string]ExistingContainer{}
	growFor := func(e ExistingContainer) *ContainerGrowth {
		if growth[e.Name] == nil {
			growth[e.Name] = &ContainerGrowth{Name: e.Name, NewTlcGiB: e.TlcGiB, NewQlcGiB: e.QlcGiB}
			grown[e.Name] = e
		}
		return growth[e.Name]
	}
	newFor := func(node, fdValue string) *NewContainer {
		if newByNode[node] == nil {
			newByNode[node] = &NewContainer{Node: node, FDValue: fdValue}
		}
		return newByNode[node]
	}
	for _, pp := range on {
		T := pp.share()
		only := map[string]struct{}{fd: {}}
		fillPinned(pp.p, T, only, c.existingDrives, copies, c.cons, growFor, newByNode, newFor)
		if refused := settlePinnedGrowth(pp.p, T, only, c.existingDrives, copies, c.cons, growth); refused != nil {
			return refused
		}
		if pp.holds[fd] && !pp.grows[fd] {
			continue // an existing container on a node outside the inventory: placement leaves it as is
		}
		placed := 0
		for _, n := range newByNode {
			placed += poolCapNew(n, pp.p)
		}
		for i := range c.existingDrives {
			if c.existingDrives[i].FDValue == fd {
				placed += finalPoolCap(&c.existingDrives[i], growth, pp.p)
			}
		}
		if placed < CapacityCoverTarget(T, c.cons) {
			return &InfeasibilityReport{
				Reason:  fmt.Sprintf("its hosts can hold only %d GiB of its %d GiB %s share", placed, T, pp.p),
				Binding: "driveContainers",
			}
		}
	}
	// planCapacity's checks, in its order (grows, then new containers by node), so the reported failure is the
	// same on every run.
	for _, name := range slices.Sorted(maps.Keys(growth)) {
		g := growth[name]
		if e := grown[name]; g.NewTlcGiB == e.TlcGiB && g.NewQlcGiB == e.QlcGiB {
			continue
		}
		if _, _, reason, fixes := driveCoresFor(g.NewTlcGiB, g.NewQlcGiB, c.d.DriveCores, c.cons); reason != "" {
			return &InfeasibilityReport{Reason: reason, Binding: "driveCores", Fixes: fixes}
		}
	}
	for _, node := range slices.Sorted(maps.Keys(newByNode)) {
		if _, refused, _ := checkNewContainer(newByNode[node], copies[node], c.d.DriveCores, c.cons); refused != nil {
			return refused
		}
	}
	return nil
}

// sortByRoom orders fds by room, largest first, then by name.
func sortByRoom(fds []string, room func(fd string) int) {
	sort.SliceStable(fds, func(i, j int) bool {
		if ri, rj := room(fds[i]), room(fds[j]); ri != rj {
			return ri > rj
		}
		return fds[i] < fds[j]
	})
}

// distinctDriveFds counts distinct FDs carrying drive capacity in the FINAL state (existing + newly
// created) — in AUTO FD mode this equals the drive-container count, compared against explicit DriveContainers.
func distinctDriveFds(existingDrives []ExistingContainer, newByNode map[string]*NewContainer) int {
	fds := map[string]struct{}{}
	for i := range existingDrives {
		if existingDrives[i].FDValue != "" {
			fds[existingDrives[i].FDValue] = struct{}{}
		}
	}
	for _, n := range newByNode {
		if n.FDValue != "" {
			fds[n.FDValue] = struct{}{}
		}
	}
	return len(fds)
}
