package capacityplanner

import (
	"cmp"
	"fmt"
	"iter"
	"slices"
)

// drives.go is the drive allocator's split of a container's capacity into virtual drives. The allocator
// (internal/controllers/allocator) allocates with it, and the planner runs it on a node's free disk space, so a
// plan the planner approves is one the allocator can carry out.

// DriveSizeStrategies yields the allocator's candidate virtual-drive sizes for need GiB, most preferred first:
// an even split into minDrives..maxDrives drives, then one drive per disk, largest first, split until there are
// minDrives. free is each disk's free GiB; a disk with less than MinChunkSizeGiB free takes no drive.
func DriveSizeStrategies(need, minDrives, maxDrives int, free []int) iter.Seq[[]int] {
	return func(yield func([]int) bool) {
		total := 0
		for _, f := range free {
			total += f
		}
		if total < need {
			return
		}
		for n := minDrives; n <= maxDrives; n++ {
			sizes := evenDriveSizes(need, n)
			if sizes == nil {
				break // fewer, larger drives were already tried; more drives only get smaller
			}
			if !yield(sizes) {
				return
			}
		}
		if sizes := diskDriveSizes(need, minDrives, maxDrives, free); sizes != nil {
			yield(sizes)
		}
	}
}

// evenDriveSizes splits need into n drives as evenly as possible; nil when a drive would be below MinChunkSizeGiB.
func evenDriveSizes(need, n int) []int {
	base, rem := need/n, need%n
	if base < MinChunkSizeGiB {
		return nil
	}
	sizes := make([]int, n)
	for i := range sizes {
		sizes[i] = base
		if i < rem {
			sizes[i]++
		}
	}
	return sizes
}

// diskDriveSizes takes one drive per usable disk, largest first, up to need, then splits the largest drive in
// two until there are minDrives; nil when the disks can't hold need or the count can't reach minDrives..maxDrives.
func diskDriveSizes(need, minDrives, maxDrives int, free []int) []int {
	var sizes []int
	placed := 0
	for _, d := range usableOrder(free) {
		size := min(free[d], need-placed)
		if size >= MinChunkSizeGiB {
			sizes = append(sizes, size)
			placed += size
		}
		if placed >= need {
			break
		}
	}
	if placed < need {
		return nil
	}
	for len(sizes) < minDrives && len(sizes) < maxDrives {
		largest := -1
		for i, s := range sizes {
			if s >= 2*MinChunkSizeGiB && (largest < 0 || s > sizes[largest]) {
				largest = i
			}
		}
		if largest < 0 {
			break
		}
		half := sizes[largest] / 2
		sizes = append(sizes, sizes[largest]-half)
		sizes[largest] = half
	}
	if len(sizes) < minDrives || len(sizes) > maxDrives {
		return nil
	}
	return sizes
}

// usableOrder returns the indices of the disks with at least MinChunkSizeGiB free, most free first.
func usableOrder(free []int) []int {
	var order []int
	for i, f := range free {
		if f >= MinChunkSizeGiB {
			order = append(order, i)
		}
	}
	slices.SortStableFunc(order, func(a, b int) int { return cmp.Compare(free[b], free[a]) })
	return order
}

// PlaceDriveSizes places each drive on the usable disk with the most free space that holds it, as the allocator
// does; disk[i] is the index in free of drive i's disk. ok is false when a drive fits no disk.
func PlaceDriveSizes(sizes, free []int) (disk []int, ok bool) {
	order := usableOrder(free)
	if len(order) == 0 {
		return nil, false
	}
	avail := make([]int, len(order))
	for i, d := range order {
		avail[i] = free[d]
	}
	disk = make([]int, 0, len(sizes))
	for _, size := range sizes {
		j := slices.IndexFunc(avail, func(a int) bool { return a >= size })
		if j < 0 {
			return nil, false
		}
		disk = append(disk, order[j])
		avail[j] -= size
		for k := j; k < len(avail)-1 && avail[k] < avail[k+1]; k++ {
			avail[k], avail[k+1] = avail[k+1], avail[k]
			order[k], order[k+1] = order[k+1], order[k]
		}
	}
	return disk, true
}

// FitDriveType is the allocator's allocation of need GiB of one drive type as minDrives..maxDrives virtual
// drives on disks with free GiB each: the first strategy that places. ok is false when none does.
func FitDriveType(need, minDrives, maxDrives int, free []int) (sizes, disk []int, ok bool) {
	for sizes := range DriveSizeStrategies(need, minDrives, maxDrives, free) {
		if disk, ok := PlaceDriveSizes(sizes, free); ok {
			return sizes, disk, true
		}
	}
	return nil, nil, false
}

// DriveTypeAllocator allocates need GiB of one drive type as minDrives..maxDrives virtual drives and returns
// how many it made.
type DriveTypeAllocator func(qlc bool, need, minDrives, maxDrives int) (drives int, err error)

// SplitContainerDrives is the allocator's choice of how many virtual drives of each type a container gets: TLC
// first, its minimum raised one drive at a time until QLC fits in the slots left. maxDrives is the container's
// free drive slots. A new container needs numCores drives in all (numCores of each type when enforcePerType);
// a grow (realloc) needs one drive of each type it adds. It returns the drives each type got in the last try,
// and an error unless every type it needs got some.
func SplitContainerDrives(tlcNeed, qlcNeed, numCores, maxDrives int, realloc, enforcePerType bool, alloc DriveTypeAllocator) (tlcDrives, qlcDrives int, err error) {
	var tlcMinStart, tlcMinEnd int
	switch {
	case tlcNeed == 0:
	case realloc:
		tlcMinStart, tlcMinEnd = 1, max(1, maxDrives)
	case qlcNeed == 0 || enforcePerType:
		tlcMinStart, tlcMinEnd = numCores, numCores
	default:
		tlcMinStart, tlcMinEnd = 1, numCores
	}

	var lastTlcErr, lastQlcErr error
	for tlcMin := tlcMinStart; tlcMin <= tlcMinEnd; tlcMin++ {
		tlcDrives, qlcDrives = 0, 0
		if tlcNeed > 0 {
			if tlcDrives, err = alloc(false, tlcNeed, tlcMin, maxDrives); err != nil {
				lastTlcErr, tlcDrives = err, 0
				continue
			}
		}
		if qlcNeed > 0 {
			var qlcMin int
			switch {
			case realloc:
				qlcMin = 1
			case enforcePerType:
				qlcMin = numCores
			default:
				qlcMin = max(1, numCores-tlcDrives)
			}
			if qlcDrives, err = alloc(true, qlcNeed, qlcMin, maxDrives-tlcDrives); err != nil {
				lastQlcErr, qlcDrives = err, 0
				continue
			}
		}
		break
	}

	// Every type the container needs gets a drive: drives of one type alone must not pass for both.
	missing := (tlcNeed > 0 && tlcDrives == 0) || (qlcNeed > 0 && qlcDrives == 0)
	if missing || (!realloc && tlcDrives+qlcDrives < numCores) {
		if lastQlcErr != nil {
			return tlcDrives, qlcDrives, lastQlcErr
		}
		if lastTlcErr != nil {
			return tlcDrives, qlcDrives, lastTlcErr
		}
		return tlcDrives, qlcDrives, fmt.Errorf("failed to allocate virtual drives: could not satisfy combined constraint of %d minimum drives", numCores)
	}
	return tlcDrives, qlcDrives, nil
}

// splitCores is the fewest cores, from cores up to the per-container limit (cores only when fixed), at which
// the allocator can split tlcAdd and qlcAdd GiB into virtual drives on the node's disks, given the
// existingDrives the container already holds; more cores give it more drive slots. It returns why when no
// count can. A node whose disks are unknown is not checked.
func splitCores(nc *NodeCapacity, tlcAdd, qlcAdd, existingDrives, cores int, fixed bool, cons *CapacityConstraints) (splitAt int, why string) {
	if !nc.DisksKnown || tlcAdd+qlcAdd == 0 {
		return cores, ""
	}
	realloc := existingDrives > 0
	last := cores
	switch {
	case fixed:
	case cons.MaxCoresPerContainer > 0:
		last = max(cores, cons.MaxCoresPerContainer)
	default: // no per-container limit: each core adds a slot, and no split needs more drives than MinChunks
		last = cores + (tlcAdd+qlcAdd)/MinChunkSizeGiB
	}
	fit := func(qlc bool, need, minDrives, maxDrives int) (int, error) {
		disks := nc.TlcDisksGiB
		if qlc {
			disks = nc.QlcDisksGiB
		}
		if sizes, _, ok := FitDriveType(need, minDrives, maxDrives, disks); ok {
			return len(sizes), nil
		}
		return 0, fmt.Errorf("no split into %d-%d virtual drives fits", minDrives, maxDrives)
	}
	slotsAt := func(c int) int { return max(0, c*cons.MaxVirtualDrivesPerCore-existingDrives) }
	for c := cores; c <= last; c++ {
		if !realloc {
			if binding, _ := MinCapacityShortfall(tlcAdd, qlcAdd, c, cons); binding != "" {
				break // more cores only need more of each type
			}
		}
		if _, _, err := SplitContainerDrives(tlcAdd, qlcAdd, c, slotsAt(c), realloc, cons.EnforceMinDrivesPerTypePerCore, fit); err == nil {
			return c, ""
		}
	}
	slots := fmt.Sprintf("%d virtual drives per core", cons.MaxVirtualDrivesPerCore)
	if realloc {
		slots += fmt.Sprintf(", %d already used", existingDrives)
	}
	return 0, fmt.Sprintf(
		"its disks can't hold %d GiB TLC + %d GiB QLC more as virtual drives of at least %d GiB, each on one disk, within %s at up to %d cores (free per disk: TLC %v GiB, QLC %v GiB)",
		tlcAdd, qlcAdd, MinChunkSizeGiB, slots, last, nc.TlcDisksGiB, nc.QlcDisksGiB)
}

// fixesDiskSplit: a container's capacity doesn't split into virtual drives on its node's disks.
func fixesDiskSplit(pinnedCores bool) []string {
	fixes := []string{"raise driveContainers so each container holds less", "free space on that node's disks"}
	if pinnedCores {
		fixes = append(fixes, "unset driveCores so the container can get more drive slots")
	}
	return fixes
}
