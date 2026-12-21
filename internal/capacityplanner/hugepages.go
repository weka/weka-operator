package capacityplanner

// hugepages.go holds the hugepages/memory sizing arithmetic shared by the cluster-level node-fit gate and
// the container-level pre-add feasibility check.

// Drive-pod resource coefficients (MiB), mirroring resources/pod.go, shared by the cluster-level
// node-fit gate and the container-level pre-add feasibility check.
const (
	HugepagesPerCoreMiB    = 1600
	MemoryBaseMiB          = 8000
	MemoryPerCoreMiB       = 3000
	DriveMemoryPerDriveMiB = 700
)

// Compute-pod memory coefficients (MiB).
const (
	ComputeMemoryBaseMiB    = 6700
	ComputeMemoryPerCoreMiB = 5200
)

// DriveMemoryMiB is the memory a drive pod requests: cores includes its extra cores. resources/pod.go sizes the
// pod with it, so the planner's charge and the request cannot disagree.
func DriveMemoryMiB(cores, drives, additionalMiB int) int {
	return MemoryBaseMiB + cores*MemoryPerCoreMiB + drives*DriveMemoryPerDriveMiB + additionalMiB
}

// ComputeMemoryMiB is the memory a compute pod requests: cores includes its extra cores.
func ComputeMemoryMiB(cores, additionalMiB int) int {
	return ComputeMemoryBaseMiB + cores*ComputeMemoryPerCoreMiB + additionalMiB
}

// The per-core/per-drive split of a drive container's hugepages. weka reserves DriveHugepagesPerCoreMiB per
// drive core plus DriveHugepagesPerDriveMiB per drive; the per-drive part is the out-of-band offset weka
// subtracts from its own --memory (resources/pod.go GetHugePagesOffset defaults an exclusive drive
// container's offset to 200*NumDrives). They sum to HugepagesPerCoreMiB at defaults.
const (
	DriveHugepagesPerCoreMiB  = 1400
	DriveHugepagesPerDriveMiB = 200
)

// DriveContainerHugepagesMiB is the drive-container hugepages figure for every sizing mode, and must stay
// numerically identical to GetContainerHugepages(role="drive"), so the node-fit gate, the inventory's
// per-node charge, the pre-drive-add feasibility check, and the pod's own request cannot disagree. drives==0
// selects the per-core-only branch (containerCapacity/clusterCapacity); both total 1600 MiB/core at defaults.
func DriveContainerHugepagesMiB(cores, drives int, cons *CapacityConstraints) int {
	if drives > 0 {
		return cores*(DriveHugepagesPerCoreMiB+cons.DriveDpdkPerCoreMiB) + drives*DriveHugepagesPerDriveMiB
	}
	return cores * cons.driveHugepagesPerCoreMiB()
}

// DriveContainerHugepagesOffsetMiB is the matching offset, mirroring
// allocator.CalculateDriveHugepagesOffset plus DriveDpdkPerCoreMiB per core. The offset is not a scheduling
// quantity — it is subtracted to compute weka's --memory — so it is reported for the pod spec only, never
// charged against node headroom.
func DriveContainerHugepagesOffsetMiB(cores, drives int, cons *CapacityConstraints) int {
	if drives > 0 {
		return cores*cons.DriveDpdkPerCoreMiB + drives*DriveHugepagesPerDriveMiB
	}
	return cores * (DriveHugepagesPerDriveMiB + cons.DriveDpdkPerCoreMiB)
}

// RequiredDriveResources returns the hugepages/memory (MiB) a drive container needs for the given per-pool
// capacity; the container controller calls this before adding virtual drives so pod-level feasibility agrees
// with the cluster-level node-fit gate. numDrives is the container's drive count (0 when none) — see
// DriveContainerHugepagesMiB; pass it whenever known, or the 200 MiB/drive term is silently omitted.
func RequiredDriveResources(tlcGiB, qlcGiB, numDrives int, cons *CapacityConstraints) (hugepagesMiB, memoryMiB int) {
	cores := RequiredDriveCores(tlcGiB, qlcGiB, cons)
	hugepagesMiB = DriveContainerHugepagesMiB(cores, numDrives, cons)
	memoryMiB = cons.MemoryBaseMiB + cores*cons.MemoryPerCoreMiB
	return hugepagesMiB, memoryMiB
}

// driveMemoryBaseMiB is what a new drive container's memory costs beyond its data cores: the pod base, its
// extra cores and the template's added memory.
func (cons *CapacityConstraints) driveMemoryBaseMiB() int {
	return cons.MemoryBaseMiB + cons.DriveExtraCores*cons.MemoryPerCoreMiB + cons.DriveAdditionalMemoryMiB
}

// driveHugepagesModel is a drive container's hugepages per data core and per container: the formula's per-core
// figure, or the template's explicit driveHugepages, which the pod requests whatever its cores.
func (cons *CapacityConstraints) driveHugepagesModel() (perCore, base int) {
	if cons.DriveHugepagesMiB > 0 {
		return 0, cons.DriveHugepagesMiB
	}
	return cons.driveHugepagesPerCoreMiB(), 0
}

// computeMemoryMiB is a new compute container's memory request; 0 when the planner gates no memory.
func computeMemoryMiB(cores int, cons *CapacityConstraints) int {
	if cons.MemoryPerCoreMiB <= 0 {
		return 0
	}
	return ComputeMemoryMiB(cores+cons.ComputeExtraCores, cons.ComputeAdditionalMemoryMiB)
}

// driveHugepagesPerCoreMiB is the per-core hugepages a drive POD actually requests (base + DPDK),
// keeping the node-fit gate consistent with the scheduler.
func (cons *CapacityConstraints) driveHugepagesPerCoreMiB() int {
	return cons.HugepagesPerCoreMiB + cons.DriveDpdkPerCoreMiB
}

// ComputeContainerHugepagesMiB estimates one compute container's hugepages (MiB) for the planner's
// node-fit gate, mirroring allocator.ComputeCapacityBasedHugepages. Used only to gate placement; the
// container controller computes the authoritative value when it builds the pod.
func ComputeContainerHugepagesMiB(tlcRawGiB, qlcRawGiB, count, cores int, cons *CapacityConstraints) int {
	if cons.ComputeHugepagesMiB > 0 {
		return cons.ComputeHugepagesMiB // the template's explicit computeHugepages, which the pod requests
	}
	capacityBased := 0
	if count > 0 {
		clusterMiB := 0
		if cons.ComputeHugepagesTlcRatio > 0 {
			clusterMiB += tlcRawGiB * 1024 / cons.ComputeHugepagesTlcRatio
		}
		if cons.ComputeHugepagesQlcRatio > 0 {
			clusterMiB += qlcRawGiB * 1024 / cons.ComputeHugepagesQlcRatio
		}
		capacityBased = clusterMiB / count
	}
	hp := max(capacityBased+1700*cores, 3000*cores)
	if hp%2 != 0 {
		hp++
	}
	if cons.ComputeMaxHugepagesMiB > 0 && hp > cons.ComputeMaxHugepagesMiB {
		hp = cons.ComputeMaxHugepagesMiB
	}
	// Mirrors GetContainerHugepages: DPDK base memory is added on top of the capped base.
	hp += cons.ComputeDpdkPerCoreMiB * cores
	return hp
}
