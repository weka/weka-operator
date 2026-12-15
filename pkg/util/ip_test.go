package util

import (
	"net"
	"slices"
	"strings"
	"testing"
)

func TestIpRangesDiff(t *testing.T) {
	cases := []struct {
		name            string
		current, target []string
		toAdd, toRemove []string
		wantErr         bool
	}{
		{name: "same start and end", target: []string{"10.0.0.1-10.0.0.1"}, toAdd: []string{"10.0.0.1"}},
		{name: "whitespace", target: []string{" 10.0.0.1 - 10.0.0.2 "}, toAdd: []string{"10.0.0.1-2"}},
		{name: "ipv6 whole space minus one", current: []string{"::1"}, target: []string{"::-ffff:ffff:ffff:ffff:ffff:ffff:ffff:ffff"},
			toAdd: []string{"::", "::2-::fffe:ffff:ffff", "0.0.0.0-255.255.255.255", "::1:0:0:0-ffff:ffff:ffff:ffff:ffff:ffff:ffff:ffff"}},
		{name: "ipv4 end does not merge into ipv6", target: []string{"255.255.255.255", "::1:0:0:0"},
			toAdd: []string{"255.255.255.255", "::1:0:0:0"}},
		{name: "ipv4-mapped boundary does not mix families", current: []string{"::fffe:ffff:ffff"}, target: []string{"::-ffff:ffff:ffff:ffff:ffff:ffff:ffff:ffff"},
			toAdd: []string{"::-::fffe:ffff:fffe", "0.0.0.0-255.255.255.255", "::1:0:0:0-ffff:ffff:ffff:ffff:ffff:ffff:ffff:ffff"}},
		{name: "ipv6 range covers ipv4 address", current: []string{"10.0.0.1"}, target: []string{"::-ffff:ffff:ffff:ffff:ffff:ffff:ffff:ffff"},
			toAdd: []string{"::-::fffe:ffff:ffff", "0.0.0.0-10.0.0.0", "10.0.0.2-255.255.255.255", "::1:0:0:0-ffff:ffff:ffff:ffff:ffff:ffff:ffff:ffff"}},
		{name: "ipv6 address after the ipv4-mapped block is not re-added", current: []string{"::fffe:ffff:ffff", "::1:0:0:5"}, target: []string{"::-ffff:ffff:ffff:ffff:ffff:ffff:ffff:ffff"},
			toAdd: []string{"::-::fffe:ffff:fffe", "0.0.0.0-255.255.255.255", "::1:0:0:0-::1:0:0:4", "::1:0:0:6-ffff:ffff:ffff:ffff:ffff:ffff:ffff:ffff"}},
		{name: "current not an ip", current: []string{"foo"}, wantErr: true},
		{name: "not an ip", target: []string{"foo"}, wantErr: true},
		{name: "short form octet above 255", target: []string{"10.0.0.1-256"}, wantErr: true},
		{name: "reversed", target: []string{"10.0.0.5-10.0.0.1"}, wantErr: true},
		{name: "empty entry", target: []string{""}, wantErr: true},
		{name: "ipv6 short form not supported", target: []string{"2001:db8::1-4"}, wantErr: true},
		{name: "second entry invalid", target: []string{"10.0.0.1", "bad"}, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			toAdd, toRemove, err := IpRangesDiff(tc.current, tc.target)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
			if !tc.wantErr && (!slices.Equal(toAdd, tc.toAdd) || !slices.Equal(toRemove, tc.toRemove)) {
				t.Fatalf("got add %q remove %q, want add %q remove %q", toAdd, toRemove, tc.toAdd, tc.toRemove)
			}
		})
	}
}

func TestParseIpRange(t *testing.T) {
	cases := []struct {
		in         string
		start, end string
		wantErr    string
	}{
		{in: "10.0.0.1", start: "10.0.0.1", end: "10.0.0.1"},
		{in: "10.0.0.1-10.0.0.9", start: "10.0.0.1", end: "10.0.0.9"},
		{in: "10.0.0.1-9", start: "10.0.0.1", end: "10.0.0.9"},
		{in: "2001:db8::1-2001:db8::9", start: "2001:db8::1", end: "2001:db8::9"},
		{in: "10.0.0.9-10.0.0.1", wantErr: "start IP 10.0.0.9 is greater than end IP 10.0.0.1"},
		{in: "10.0.0.1-2001:db8::1", wantErr: "IP range 10.0.0.1-2001:db8::1 mixes IPv4 and IPv6"},
		{in: "2001:db8::1-10.0.0.1", wantErr: "IP range 2001:db8::1-10.0.0.1 mixes IPv4 and IPv6"},
		{in: "10.0.0.256", wantErr: "invalid IP address: 10.0.0.256"},
		{in: "nope", wantErr: "invalid IP address: nope"},
		{in: "not-an-ip", wantErr: `invalid IP range "not-an-ip"`},
		{in: "10.0.0.1-foo", wantErr: `invalid IP range "10.0.0.1-foo"`},
		{in: "10.0.0.2 - 10.0.0.3", start: "10.0.0.2", end: "10.0.0.3"},
	}
	for _, tc := range cases {
		t.Run(tc.in, func(t *testing.T) {
			s, e, err := ParseIpRange(tc.in)
			if tc.wantErr != "" || err != nil {
				if err == nil || err.Error() != tc.wantErr {
					t.Fatalf("err = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if s.String() != tc.start || e.String() != tc.end || len(s) != 16 || len(e) != 16 {
				t.Fatalf("got %v-%v (len %d/%d), want %s-%s as 16-byte", s, e, len(s), len(e), tc.start, tc.end)
			}
		})
	}
}

// Formats and CIDR bounds match weka 6.1.1 --smb-ips-range.
func TestParseSmbIpRanges(t *testing.T) {
	cases := []struct {
		in      string
		want    string
		wantErr bool
	}{
		{in: "10.0.0.1", want: "10.0.0.1-10.0.0.1"},
		{in: "10.0.0.1-10.0.0.3", want: "10.0.0.1-10.0.0.3"},
		{in: "10.0.0.1-3", want: "10.0.0.1-10.0.0.3"},
		{in: "2001:db8::1-2001:db8::4", want: "2001:db8::1-2001:db8::4"},
		{in: "10.0.0.32/29", want: "10.0.0.33-10.0.0.38"},
		{in: "10.0.0.32/30", want: "10.0.0.33-10.0.0.34"},
		{in: "10.0.0.32/31", want: "10.0.0.32-10.0.0.33"},
		{in: "10.0.0.32/32", want: "10.0.0.32-10.0.0.32"},
		{in: "2001:db8::/126", want: "2001:db8::1-2001:db8::3"},
		{in: "2001:db8::/127", want: "2001:db8::-2001:db8::1"},
		{in: "::ffff:10.0.0.0/125", want: "10.0.0.1-10.0.0.7"},
		{in: "10.0.0.10,10.0.0.12-13", want: "10.0.0.10-10.0.0.10,10.0.0.12-10.0.0.13"},
		{in: "10.0.0.1,", wantErr: true},
		{in: "10.0.0.1,bad", wantErr: true},
		{in: "10.0.0.9-10.0.0.1", wantErr: true},
		{in: "10.0.0.256", wantErr: true},
		{in: "10.0.0.0/33", wantErr: true},
		{in: "10.0.0.1-10.0.0.5,10.0.0.3", wantErr: true},
		{in: "10.0.0.0/29,10.0.0.2", wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.in, func(t *testing.T) {
			got, err := ParseSmbIpRanges(tc.in)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
			var parts []string
			for _, b := range got {
				if len(b[0]) != 16 || len(b[1]) != 16 {
					t.Fatalf("bounds %v not 16-byte", b)
				}
				parts = append(parts, b[0].String()+"-"+b[1].String())
			}
			if !tc.wantErr && strings.Join(parts, ",") != tc.want {
				t.Fatalf("got %v, want %s", parts, tc.want)
			}
		})
	}
}

func TestIpRangesOverlap(t *testing.T) {
	r := func(s string) (net.IP, net.IP) {
		a, b, err := ParseIpRange(s)
		if err != nil {
			t.Fatal(err)
		}
		return a, b
	}
	cases := []struct {
		a, b string
		want bool
	}{
		{"10.0.0.1-10.0.0.5", "10.0.0.5-10.0.0.9", true},
		{"10.0.0.1-10.0.0.5", "10.0.0.6-10.0.0.9", false},
		{"10.0.0.1-10.0.0.9", "10.0.0.3", true},
		{"10.0.0.1", "10.0.0.1", true},
		{"10.0.0.1-10.0.0.9", "2001:db8::1", false},
		{"0.0.0.0-255.255.255.255", "::1-::9", false},
	}
	for _, tc := range cases {
		as, ae := r(tc.a)
		bs, be := r(tc.b)
		if got := IpRangesOverlap(as, ae, bs, be); got != tc.want {
			t.Errorf("%s vs %s: got %v want %v", tc.a, tc.b, got, tc.want)
		}
		if got := IpRangesOverlap(bs, be, as, ae); got != tc.want {
			t.Errorf("%s vs %s (swapped): got %v want %v", tc.a, tc.b, got, tc.want)
		}
	}
}

// Sparse inputs: no two addresses merge, so every interval is a single IP. Exercises the cursor across
// many intervals on both sides.
func TestIpRangesDiffSparse(t *testing.T) {
	ip := func(i int) string { return net.IPv4(10, 1, byte(i>>8), byte(i)).String() }
	var current, target, wantAdd, wantRemove []string
	for i := 0; i < 20000; i += 2 {
		current = append(current, ip(i))
		switch {
		case i%1000 == 0:
			wantRemove = append(wantRemove, ip(i))
		case i%1000 == 500:
			target = append(target, ip(i), ip(i+1))
			wantAdd = append(wantAdd, ip(i+1))
		default:
			target = append(target, ip(i))
		}
	}
	toAdd, toRemove, err := IpRangesDiff(current, target)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(toAdd, wantAdd) || !slices.Equal(toRemove, wantRemove) {
		t.Errorf("toAdd = %v (want %v), toRemove = %v (want %v)", toAdd, wantAdd, toRemove, wantRemove)
	}
}
