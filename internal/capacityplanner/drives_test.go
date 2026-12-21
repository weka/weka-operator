package capacityplanner

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

func TestFitDriveType(t *testing.T) {
	for _, tc := range []struct {
		name                       string
		need, minDrives, maxDrives int
		free                       []int
		want                       []int // nil when nothing fits
	}{
		{"no disk holds a whole drive", 1000, 1, 8, []int{300, 300, 300, 300}, nil},
		{"even split over two disks", 800, 1, 8, []int{700, 700}, []int{400, 400}},
		{"one drive per disk", 21000, 3, 24, []int{20000, 500, 500}, []int{20000, 500, 500}},
		{"remainder too small for a drive", 1100, 1, 8, []int{1000, 384}, nil},
		{"out of drive slots", 5000, 1, 0, []int{10000}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sizes, _, ok := FitDriveType(tc.need, tc.minDrives, tc.maxDrives, tc.free)
			if tc.want == nil {
				if ok {
					t.Fatalf("want no fit, got %v", sizes)
				}
				return
			}
			if !ok {
				t.Fatalf("want a fit")
			}
			if !slices.Equal(sizes, tc.want) {
				t.Fatalf("got %v, want %v", sizes, tc.want)
			}
		})
	}
}

// withDisks gives every node a known per-disk layout (free GiB per disk), its capacity their sum.
func withDisks(inv []NodeCapacity, tlc, qlc []int) []NodeCapacity {
	for i := range inv {
		inv[i].TlcDisksGiB, inv[i].QlcDisksGiB, inv[i].DisksKnown = tlc, qlc, true
		inv[i].TlcGiB, inv[i].QlcGiB = sumOf(tlc), sumOf(qlc)
	}
	return inv
}

func sumOf(v []int) int {
	total := 0
	for _, x := range v {
		total += x
	}
	return total
}

func repeatInt(v, n int) []int {
	out := make([]int, n)
	for i := range out {
		out[i] = v
	}
	return out
}

// The planner approves only what the allocator can split into virtual drives on each node's disks: each on
// one disk, at least MinChunk, at most MaxVirtualDrivesPerCore per core.
func Test_DiskSplit(t *testing.T) {
	s := testScheme()
	cons := testCons()
	cons.MaxVirtualDrivesPerCore = 8
	computeInv := nodes(6, 0, 0, 64, "c")
	plan := func(d DesiredCapacity, existing []ExistingContainer, inv []NodeCapacity, cons *CapacityConstraints) CapacityPlan {
		return PlanCapacity(d, s, existing, nil, append(inv, computeInv...), allEligible(computeInv), cons)
	}

	t.Run("free space that doesn't pack into drives is refused", func(t *testing.T) {
		// 1,100 GiB per FD on disks [1000, 384]: 2 × 550 leaves 450 + 384, and 1000 + 100 has a 100 GiB rest.
		p := plan(DesiredCapacity{TlcRawGiB: 6 * 1100}, nil, withDisks(nodes(6, 0, 0, 64, "n"), []int{1000, 384}, nil), cons)
		if !strings.Contains(p.Infeasible, "its disks can't hold 1100 GiB TLC") {
			t.Fatalf("want the disk split named, got %q\n%s", p.Infeasible, layout(p))
		}
	})

	t.Run("more cores for more drive slots", func(t *testing.T) {
		// 40,000 GiB QLC needs one core but 12 drives on 3,576 GiB disks; one core has 8 slots.
		p := plan(DesiredCapacity{QlcRawGiB: 6 * 40000}, nil, withDisks(nodes(6, 0, 0, 64, "n"), nil, repeatInt(3576, 12)), cons)
		if p.Infeasible != "" || len(p.Create) != 6 || p.Create[0].NumCores != 2 {
			t.Fatalf("want 6 containers of 2 cores, got infeasible=%q\n%s", p.Infeasible, layout(p))
		}
		pinned := DesiredCapacity{QlcRawGiB: 6 * 40000, DriveCores: 1}
		p = plan(pinned, nil, withDisks(nodes(6, 0, 0, 64, "n"), nil, repeatInt(3576, 12)), cons)
		if !strings.Contains(p.Infeasible, "8 virtual drives per core") {
			t.Fatalf("want a pinned driveCores refused for its drive slots, got %q", p.Infeasible)
		}
	})

	t.Run("a grow with no drive slot left gets another core", func(t *testing.T) {
		inv := withDisks(nodes(6, 0, 0, 64, "n"), []int{10000}, nil)
		var existing []ExistingContainer
		for i := range inv {
			existing = append(existing, ExistingContainer{Name: "c" + itoa(i+1), Node: inv[i].NodeName, FDValue: inv[i].NodeName, TlcGiB: 3072, NumCores: 1, VirtualDrives: 8, AllocatedTlcGiB: 3072})
		}
		p := plan(DesiredCapacity{TlcRawGiB: 6 * 5000}, existing, inv, cons)
		if p.Infeasible != "" || len(p.Grow) != 6 || p.Grow[0].NewCores != 2 {
			t.Fatalf("want 6 grows to 2 cores, got infeasible=%q grow=%+v", p.Infeasible, p.Grow)
		}
	})

	t.Run("unknown disks are not checked", func(t *testing.T) {
		inv := withDisks(nodes(6, 0, 0, 64, "n"), []int{1000, 384}, nil)
		for i := range inv {
			inv[i].DisksKnown = false
		}
		if p := plan(DesiredCapacity{TlcRawGiB: 6 * 1100}, nil, inv, cons); p.Infeasible != "" {
			t.Fatalf("want feasible, got %q", p.Infeasible)
		}
	})
}

// An automatic grow below MinChunk is rounded up to one whole drive, the smallest the allocator adds; with
// no room for that, the plan is refused rather than left to an allocation that never succeeds.
func Test_AutoGrowBelowMinChunk(t *testing.T) {
	s := testScheme()
	existingOn := func(inv []NodeCapacity) []ExistingContainer {
		var out []ExistingContainer
		for i := range inv {
			out = append(out, ExistingContainer{Name: "c" + itoa(i+1), Node: inv[i].NodeName, FDValue: inv[i].NodeName, TlcGiB: 1000, NumCores: 1})
		}
		return out
	}
	inv := nodes(6, 5000, 0, 64, "n")
	p := planCap(DesiredCapacity{TlcRawGiB: 6 * 1200}, s, existingOn(inv), inv, testCons())
	if p.Infeasible != "" || len(p.Grow) != 6 || p.Grow[0].NewTlcGiB != 1000+MinChunkSizeGiB {
		t.Fatalf("want 6 grows to %d GiB, got infeasible=%q grow=%+v", 1000+MinChunkSizeGiB, p.Infeasible, p.Grow)
	}

	inv = nodes(6, 300, 0, 64, "n")
	p = planCap(DesiredCapacity{TlcRawGiB: 6 * 1200}, s, existingOn(inv), inv, testCons())
	if !strings.Contains(p.Infeasible, "below the 384 GiB minimum virtual drive") {
		t.Fatalf("want the grow refused for the minimum virtual drive, got %q grow=%+v", p.Infeasible, p.Grow)
	}
}

func TestSplitContainerDrives(t *testing.T) {
	errNoFit := errors.New("no fit")
	// fits makes minDrives drives of each type it is asked for, unless that type is failing.
	fits := func(failTlc, failQlc bool) DriveTypeAllocator {
		return func(qlc bool, _, minDrives, maxDrives int) (int, error) {
			if (qlc && failQlc) || (!qlc && failTlc) || minDrives > maxDrives {
				return 0, errNoFit
			}
			return minDrives, nil
		}
	}
	for _, tc := range []struct {
		name             string
		tlc, qlc, cores  int
		maxDrives        int
		realloc, enforce bool
		alloc            DriveTypeAllocator
		wantTlc, wantQlc int
		wantErr          bool
	}{
		{"mixed: TLC and QLC share the core count", 1000, 1000, 2, 16, false, false, fits(false, false), 1, 1, false},
		{"mixed, per-type minimum: each type gets a drive per core", 1000, 1000, 2, 16, false, true, fits(false, false), 2, 2, false},
		{"grow: one drive per type added", 1000, 1000, 2, 4, true, true, fits(false, false), 1, 1, false},
		{"QLC never fits: its error", 1000, 1000, 1, 16, false, false, fits(false, true), 1, 0, true},
		{"no slots left", 1000, 0, 1, 0, true, false, fits(false, false), 0, 0, true},
		// TLC alone would meet the drive count when QLC fails on the last try; QLC is still missing.
		{"grow: TLC alone is not enough", 4000, 1000, 2, 2, true, false, fits(false, true), 2, 0, true},
		{"new: TLC alone is not enough", 4000, 1000, 2, 16, false, true, fits(false, true), 2, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tlcN, qlcN, err := SplitContainerDrives(tc.tlc, tc.qlc, tc.cores, tc.maxDrives, tc.realloc, tc.enforce, tc.alloc)
			if (err != nil) != tc.wantErr || tlcN != tc.wantTlc || qlcN != tc.wantQlc {
				t.Fatalf("got TLC %d QLC %d err %v, want TLC %d QLC %d err %v", tlcN, qlcN, err, tc.wantTlc, tc.wantQlc, tc.wantErr)
			}
		})
	}
}

func Test_DiskSplit_Limits(t *testing.T) {
	s := testScheme()
	computeInv := nodes(6, 0, 0, 64, "c")
	plan := func(d DesiredCapacity, existing []ExistingContainer, inv []NodeCapacity, cons *CapacityConstraints) CapacityPlan {
		return PlanCapacity(d, s, existing, nil, append(inv, computeInv...), allEligible(computeInv), cons)
	}

	// No drive slots at all, as the allocator reads MAX_VIRTUAL_DRIVES_PER_CORE=0.
	p := plan(DesiredCapacity{TlcRawGiB: 6 * 1000}, nil, withDisks(nodes(6, 0, 0, 64, "n"), []int{5000}, nil), testCons())
	if !strings.Contains(p.Infeasible, "0 virtual drives per core") {
		t.Fatalf("want refused for no drive slots, got %q", p.Infeasible)
	}

	// A grow that needs a second core for its drive slots on a node with no CPU to spare.
	cons := testCons()
	cons.MaxVirtualDrivesPerCore = 8
	inv := withDisks(nodes(6, 0, 0, 1, "n"), []int{10000}, nil) // 1 CPU: the grow's own core, not a second
	var existing []ExistingContainer
	for i := range inv {
		existing = append(existing, ExistingContainer{Name: "c" + itoa(i+1), Node: inv[i].NodeName, FDValue: inv[i].NodeName, TlcGiB: 3072, NumCores: 1, VirtualDrives: 8, AllocatedTlcGiB: 3072})
	}
	p = plan(DesiredCapacity{TlcRawGiB: 6 * 5000}, existing, inv, cons)
	if !strings.Contains(p.Infeasible, "needs 2 cores for enough drive slots") {
		t.Fatalf("want the grow refused for the core it needs, got %q grow=%+v", p.Infeasible, p.Grow)
	}
}

// A grow is checked as the allocator allocates it: each type's new capacity less what its drives hold, and with
// no per-container core limit the search for drive slots still goes on.
func Test_DiskSplit_AllocatorView(t *testing.T) {
	s := testScheme()
	computeInv := nodes(6, 0, 0, 64, "c")
	plan := func(d DesiredCapacity, existing []ExistingContainer, inv []NodeCapacity, cons *CapacityConstraints) CapacityPlan {
		return PlanCapacity(d, s, existing, nil, append(inv, computeInv...), allEligible(computeInv), cons)
	}
	cons := testCons()
	cons.MaxVirtualDrivesPerCore = 8

	// The spec says 3,072 GiB, its drives hold 2,688: growing to 5,000 adds 2,312, which a 2,000 GiB disk can't hold.
	inv := withDisks(nodes(6, 0, 0, 64, "n"), []int{2000}, nil)
	var existing []ExistingContainer
	for i := range inv {
		existing = append(existing, ExistingContainer{Name: "c" + itoa(i+1), Node: inv[i].NodeName, FDValue: inv[i].NodeName, TlcGiB: 3072, NumCores: 1, VirtualDrives: 7, AllocatedTlcGiB: 2688})
	}
	if p := plan(DesiredCapacity{TlcRawGiB: 6 * 5000}, existing, inv, cons); !strings.Contains(p.Infeasible, "its disks can't hold 2312 GiB TLC") {
		t.Fatalf("want the allocator's increment checked, got %q", p.Infeasible)
	}

	cons.MaxCoresPerContainer = 0
	p := plan(DesiredCapacity{QlcRawGiB: 6 * 40000}, nil, withDisks(nodes(6, 0, 0, 64, "n"), nil, repeatInt(3576, 12)), cons)
	if p.Infeasible != "" || len(p.Create) != 6 || p.Create[0].NumCores != 2 {
		t.Fatalf("want 6 containers of 2 cores with no core limit, got infeasible=%q\n%s", p.Infeasible, layout(p))
	}
}

// An explicit driveHugepages covers the cores the container really gets, including cores its drive slots need.
func Test_DriveHugepages_CoversRaisedCores(t *testing.T) {
	s := testScheme()
	cons := testCons()
	cons.MaxVirtualDrivesPerCore = 8
	cons.DriveHugepagesMiB = HugepagesPerCoreMiB // one core's worth; the drive slots need two cores
	computeInv := nodes(6, 0, 0, 64, "c")
	inv := withDisks(nodes(6, 0, 0, 64, "n"), nil, repeatInt(3576, 12))
	p := PlanCapacity(DesiredCapacity{QlcRawGiB: 6 * 40000}, s, nil, nil, append(inv, computeInv...), allEligible(computeInv), cons)
	if !strings.Contains(p.Infeasible, "driveHugepages=1600 MiB is below the 3200 MiB a drive container's cores need (cores: 2)") {
		t.Fatalf("want refused for the raised cores, got %q", p.Infeasible)
	}
}

// Compute nodes short on memory get more, smaller compute containers rather than a refusal.
func Test_ComputeLayout_FitsMemory(t *testing.T) {
	s := testScheme()
	drives := nodes(6, 20000, 0, 64, "n")  // 6 × 10,240 GiB TLC: 2 cores each, 12 compute cores
	computeInv := nodes(12, 0, 0, 64, "c") // a 1-core compute pod needs 11,900 MiB, a 2-core one 17,100
	for i := range computeInv {
		computeInv[i].AvailableMemoryMiB = 12000
	}
	p := PlanCapacity(DesiredCapacity{TlcRawGiB: 6 * 10240}, s, nil, nil, append(drives, computeInv...), allEligible(computeInv), testCons())
	if p.Infeasible != "" || len(p.ComputeLayout) != 12 {
		t.Fatalf("want 12 one-core compute containers, got infeasible=%q layout=%+v", p.Infeasible, p.ComputeLayout)
	}
}

// Cores raised for drive slots, not a pinned driveCores, are what the node cannot host: the fix is the node.
func Test_RaisedCoresRefusal_DoesNotBlameDriveCores(t *testing.T) {
	cons := testCons()
	cons.MaxVirtualDrivesPerCore = 8
	computeInv := nodes(6, 0, 0, 64, "c")
	inv := withDisks(nodes(6, 0, 0, 2, "n"), nil, repeatInt(3576, 12)) // one drive core fits, two do not
	p := PlanCapacity(DesiredCapacity{QlcRawGiB: 6 * 40000}, testScheme(), nil, nil, append(inv, computeInv...), allEligible(computeInv), cons)
	if !strings.Contains(p.Infeasible, "node n1 cannot host 2 drive cores") || p.Infeasibility == nil ||
		strings.Join(p.Infeasibility.Fixes, ";") != "free cores/hugepages/memory on node n1" {
		t.Fatalf("want the node named as the fix, got %q %+v", p.Infeasible, p.Infeasibility)
	}
}

// An existing compute container's memory caps its node like a new one's: c1 has room for 1 core only, so
// 12 one-core containers fit instead of 2-core ones that c1 cannot grow to and c7-c12 cannot hold.
func Test_ComputeLayout_ExistingComputeFitsMemory(t *testing.T) {
	drives := nodes(6, 20000, 0, 64, "n")
	computeInv := nodes(12, 0, 0, 64, "c") // c2-c6 hold a 2-core pod (17,100 MiB), the rest a 1-core one
	for i := range computeInv {
		computeInv[i].AvailableMemoryMiB = 12000
		if i >= 1 && i <= 5 {
			computeInv[i].AvailableMemoryMiB = 17200
		}
	}
	ec := []ExistingComputeContainer{{Name: "c1", Node: "c1", NumCores: 1}}
	inv := netCompute(append(drives, computeInv...), ec, testCons())
	p := PlanCapacity(DesiredCapacity{TlcRawGiB: 6 * 10240}, testScheme(), nil, ec, inv, allEligible(computeInv), testCons())
	if p.Infeasible != "" || len(p.ComputeLayout) != 12 {
		t.Fatalf("want 12 one-core compute containers, got infeasible=%q layout=%+v", p.Infeasible, p.ComputeLayout)
	}
}

// A container refused for its node is retried with each pool alone after both: TLC splits on [1000, 384] disks
// only at 7 FDs (943 GiB), while QLC has no seventh node that holds its share, so only TLC alone passes.
func Test_NodeRefusal_EachPoolAloneAfterBoth(t *testing.T) {
	s := testScheme()
	cons := testCons()
	cons.MaxVirtualDrivesPerCore = 8
	cons.EnforceMinDrivesPerTypePerCore = false
	computeInv := nodes(6, 0, 0, 64, "c")
	inv := withDisks(nodes(6, 0, 0, 64, "n"), []int{1000, 384}, []int{100000})
	n7 := withDisks([]NodeCapacity{node("n7", 0, 0, 64)}, []int{1000, 384}, []int{500})
	inv = append(inv, n7...)
	p := PlanCapacity(DesiredCapacity{TlcRawGiB: 6 * 1100, QlcRawGiB: 6 * 40000}, s, nil, nil, append(inv, computeInv...), allEligible(computeInv), cons)
	if p.Infeasible != "" {
		t.Fatalf("want TLC spread over 7 FDs, got %q\n%s", p.Infeasible, layout(p))
	}
}
