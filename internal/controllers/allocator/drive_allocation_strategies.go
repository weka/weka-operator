package allocator

import (
	"github.com/weka/weka-operator/internal/capacityplanner"
)

// Minimum chunk size: 128GiB x 3 = 384GiB. The canonical value now lives in the pure planner
// package; re-exported here so existing allocator + validation call sites resolve unchanged.
const MinChunkSizeGiB = capacityplanner.MinChunkSizeGiB

// AllocationStrategy represents a strategy for allocating virtual drives
// Each strategy specifies how many drives to create and what size each should be
type AllocationStrategy struct {
	// DriveSizes is a list of sizes for each virtual drive to allocate
	// The length of this slice is the number of drives
	DriveSizes []int
}

// TotalCapacity returns the total capacity this strategy would allocate
func (s *AllocationStrategy) TotalCapacity() int {
	total := 0
	for _, size := range s.DriveSizes {
		total += size
	}
	return total
}

// NumDrives returns the number of drives in this strategy
func (s *AllocationStrategy) NumDrives() int {
	return len(s.DriveSizes)
}

// AllocationStrategyGenerator yields capacityplanner.DriveSizeStrategies over a node's drives of one type.
type AllocationStrategyGenerator struct {
	totalCapacityNeeded int
	numCores            int
	maxDrives           int
	free                []int
}

// NewAllocationStrategyGenerator creates a strategy generator over driveCapacities' available capacity.
func NewAllocationStrategyGenerator(
	totalCapacityNeeded int,
	numCores int,
	driveCapacities map[string]*physicalDriveCapacity,
	maxDrives int,
) *AllocationStrategyGenerator {
	free := make([]int, 0, len(driveCapacities))
	for _, dc := range driveCapacities {
		free = append(free, dc.availableCapacity)
	}
	return &AllocationStrategyGenerator{
		totalCapacityNeeded: totalCapacityNeeded,
		numCores:            numCores,
		maxDrives:           maxDrives,
		free:                free,
	}
}

// GenerateStrategies returns a channel that yields allocation strategies lazily, most preferred first; it is
// closed when all are generated or when done is closed. Pass a done channel to stop early without a leak.
func (g *AllocationStrategyGenerator) GenerateStrategies(done <-chan struct{}) <-chan AllocationStrategy {
	ch := make(chan AllocationStrategy)
	go func() {
		defer close(ch)
		for sizes := range capacityplanner.DriveSizeStrategies(g.totalCapacityNeeded, g.numCores, g.maxDrives, g.free) {
			select {
			case ch <- AllocationStrategy{DriveSizes: sizes}:
			case <-done:
				return
			}
		}
	}()
	return ch
}
