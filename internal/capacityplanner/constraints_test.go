package capacityplanner

import "testing"

func TestUsableBytes(t *testing.T) {
	const tib = int64(1) << 40
	cases := []struct {
		name                       string
		fds                        []int64
		data, protection, hotSpare int
		want                       int64
	}{
		// 6 x 1 TiB at 4+2 holds 4 TiB of data before the reserve, as RawCapacityGiB assumes.
		{"equal failure domains", []int64{tib, tib, tib, tib, tib, tib}, 4, 2, 0, 4 * tib / 10 * 9},
		// The small failure domains cap the stripe depth at 8/3 TiB; WEKA reports 7.19 TiB.
		{"mixed sizes", []int64{2 * tib, 2 * tib, 2 * tib, 2 * tib, 28 * tib, 28 * tib}, 3, 2, 0, 8 * tib / 3 * 3 / 10 * 9},
		{"fewer failure domains than the stripe", []int64{tib, tib, tib, tib}, 3, 2, 0, 0},
		// Dropping a 28 TiB failure domain leaves [2,2,2,2,28]: depth 2 TiB.
		{"hot spare drops the largest", []int64{2 * tib, 2 * tib, 2 * tib, 2 * tib, 28 * tib, 28 * tib}, 3, 2, 1, 2 * tib * 3 / 10 * 9},
	}
	for _, tc := range cases {
		if got := UsableBytes(tc.fds, tc.data, tc.protection, tc.hotSpare); got != tc.want {
			t.Errorf("%s: UsableBytes = %d, want %d", tc.name, got, tc.want)
		}
	}
}
