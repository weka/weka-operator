package capacityplanner

import (
	"math"
	"slices"
)

// constraints.go holds pure capacity helpers for the clusterCapacity planner (planner.go).

// Minimum chunk size: 128 GiB × 3 = 384 GiB. Defined in this pure package so both the planner and
// the allocator-side const shim (drive_allocation_strategies.go) share one definition.
const MinChunkSizeGiB = 128 * 3

// DefaultMaxCoresPerContainer is weka's own per-container core limit (19 cores); both planners default
// CapacityConstraints.MaxCoresPerContainer to this.
const DefaultMaxCoresPerContainer = 19

// RawCapacityGiB converts usable capacity to raw, including parity/hot-spare overhead and WEKA's ~10%
// usable-capacity reserve: raw = usable * (sw+rl+hs) / sw / 0.9. Non-positive stripeWidth returns 0
// rather than panicking; admission rejects such a scheme earlier.
func RawCapacityGiB(clusterCapGiB, sw, rl, hs int) int {
	if sw <= 0 {
		return 0
	}
	// Float arithmetic so fractional factors aren't truncated by integer division first.
	return int(float64(clusterCapGiB) * float64(sw+rl+hs) / float64(sw) / 0.9)
}

// UsableBytes estimates the usable capacity of a cluster whose failure domains hold fdRaw raw bytes
// each, for a data+protection stripe and hotSpare failure domains. A stripe places at most one chunk
// per failure domain, so small failure domains cap how much of the large ones is usable. The
// hotSpare largest failure domains are dropped, and WEKA's ~10% reserve is applied as in
// RawCapacityGiB.
func UsableBytes(fdRaw []int64, data, protection, hotSpare int) int64 {
	width := data + protection
	if data <= 0 {
		return 0
	}
	caps := slices.Sorted(slices.Values(fdRaw))
	caps = caps[:max(len(caps)-hotSpare, 0)]
	if len(caps) < width {
		return 0
	}
	// The per-failure-domain stripe depth S is the largest S with sum(min(cap_i, S)) >= width*S.
	// Capping the k largest failure domains at S gives S <= sum(the rest)/(width-k); S is the
	// tightest of those bounds.
	var rest int64
	for _, c := range caps {
		rest += c
	}
	depth := int64(math.MaxInt64)
	for k := 0; k < width; k++ {
		depth = min(depth, rest/int64(width-k))
		rest -= caps[len(caps)-1-k]
	}
	return depth * int64(data) / 10 * 9
}

// CapacityShort reports whether current is below desired by more than the relative deadband (desired ×
// CapacityDeadbandFraction); a fraction <= 0 is a strict current < desired check.
func CapacityShort(current, desired int, cons *CapacityConstraints) bool {
	if cons.CapacityDeadbandFraction <= 0 {
		return current < desired
	}
	band := int(math.Ceil(float64(desired) * cons.CapacityDeadbandFraction))
	return desired-current > band
}

// CapacityCoverTarget is the minimum capacity that satisfies `desired` without being CapacityShort;
// placement/feasibility target this instead of exact `desired`.
func CapacityCoverTarget(desired int, cons *CapacityConstraints) int {
	if cons.CapacityDeadbandFraction <= 0 {
		return desired
	}
	band := int(math.Ceil(float64(desired) * cons.CapacityDeadbandFraction))
	return desired - band
}
