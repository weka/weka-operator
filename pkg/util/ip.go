package util

import (
	"bytes"
	"fmt"
	"net"
	"slices"
	"strings"

	"github.com/pkg/errors"
)

func IsIpv6(ip string) bool {
	parsedIP := net.ParseIP(ip)
	return parsedIP != nil && parsedIP.To4() == nil
}

// ParseIpRange parses one IP range entry and returns its bounds in 16-byte form.
// Supports multiple formats:
//   - Single IP: "10.200.1.200"
//   - Full range: "10.200.1.200-10.200.1.203"
//   - Short form (IPv4 only): "10.200.1.200-203"
//   - IPv6 ranges: "2001:db8::1-2001:db8::4"
//
// A reversed range is an error.
func ParseIpRange(s string) (start, end net.IP, err error) {
	s = strings.TrimSpace(s)

	startStr, endStr, isRange := strings.Cut(s, "-")
	startStr = strings.TrimSpace(startStr)
	endStr = strings.TrimSpace(endStr)
	if !isRange {
		if net.ParseIP(startStr) == nil {
			return nil, nil, errors.Errorf("invalid IP address: %s", startStr)
		}
		endStr = startStr
	}

	startIP := net.ParseIP(startStr)
	if startIP == nil {
		return nil, nil, errors.Errorf("invalid IP range %q", s)
	}

	// The end might be a full IP or just the last octet.
	endIP := net.ParseIP(endStr)
	if endIP == nil && startIP.To4() != nil && !strings.Contains(endStr, ":") {
		startParts := strings.Split(startStr, ".")
		if len(startParts) == 4 {
			endIP = net.ParseIP(fmt.Sprintf("%s.%s.%s.%s", startParts[0], startParts[1], startParts[2], endStr))
		}
	}
	if endIP == nil {
		return nil, nil, errors.Errorf("invalid IP range %q", s)
	}

	if (startIP.To4() == nil) != (endIP.To4() == nil) {
		return nil, nil, errors.Errorf("IP range %s mixes IPv4 and IPv6", s)
	}
	start, end = startIP.To16(), endIP.To16()
	if bytes.Compare(start, end) > 0 {
		return nil, nil, errors.Errorf("start IP %s is greater than end IP %s", startIP, endIP)
	}
	return start, end, nil
}

// ParseSmbIpRanges parses one SMB-W ipRanges entry: a comma-separated list of ParseIpRange forms and
// CIDRs, as weka's --smb-ips-range accepts. Like weka (6.1.1), an IPv4 CIDR of /30 or wider excludes its
// network and broadcast addresses, and an IPv6 CIDR of /126 or wider (IPv4-mapped included) excludes its
// first address. Overlapping pieces are an error: weka does not dedupe them.
func ParseSmbIpRanges(s string) ([][2]net.IP, error) {
	pieces := strings.Split(s, ",")
	var out [][2]net.IP
	for _, p := range pieces {
		parse := ParseIpRange
		if strings.Contains(p, "/") {
			parse = parseCidr
		}
		start, end, err := parse(p)
		if err != nil {
			return nil, err
		}
		for j, b := range out {
			if IpRangesOverlap(start, end, b[0], b[1]) {
				return nil, errors.Errorf("%q overlaps %q", p, pieces[j])
			}
		}
		out = append(out, [2]net.IP{start, end})
	}
	return out, nil
}

func parseCidr(s string) (start, end net.IP, err error) {
	_, n, err := net.ParseCIDR(s)
	if err != nil {
		return nil, nil, err
	}
	start = n.IP
	end = slices.Clone(n.IP)
	for i := range end {
		end[i] |= ^n.Mask[i]
	}
	switch ones, bits := n.Mask.Size(); {
	case bits == 32 && bits-ones >= 2:
		start[3]++
		end[3]--
	case bits == 128 && bits-ones >= 2:
		start[15]++
	}
	return start.To16(), end.To16(), nil
}

// IpRangesOverlap reports whether two inclusive ranges from ParseIpRange share an address.
// Ranges of different IP families never overlap.
func IpRangesOverlap(aStart, aEnd, bStart, bEnd net.IP) bool {
	if (aStart.To4() == nil) != (bStart.To4() == nil) {
		return false
	}
	return bytes.Compare(aStart, bEnd) <= 0 && bytes.Compare(bStart, aEnd) <= 0
}

// IpRangesDiff returns the ranges to add to and remove from an NFS interface group whose ips are current
// (individual addresses, as weka lists them) to reach target (ParseIpRange entries). Each result is a
// merged, sorted range in the form weka's ip-range add/remove accepts: IPv4 short form within one /24.
func IpRangesDiff(current, target []string) (toAdd, toRemove []string, err error) {
	cur, err := parseIpIntervals(current)
	if err != nil {
		return nil, nil, err
	}
	tgt, err := parseIpIntervals(target)
	if err != nil {
		return nil, nil, err
	}
	return formatIpIntervals(subtractIpIntervals(tgt, cur)), formatIpIntervals(subtractIpIntervals(cur, tgt)), nil
}

type ipInterval struct{ start, end net.IP }

// parseIpIntervals parses ranges into intervals sorted and merged by 16-byte address, ignoring family, so
// a range spanning the IPv4-mapped block covers its IPv4 addresses.
func parseIpIntervals(ranges []string) ([]ipInterval, error) {
	var ivs []ipInterval
	for _, r := range ranges {
		start, end, err := ParseIpRange(r)
		if err != nil {
			return nil, err
		}
		ivs = append(ivs, ipInterval{start, end})
	}
	slices.SortFunc(ivs, func(a, b ipInterval) int { return bytes.Compare(a.start, b.start) })
	var out []ipInterval
	for _, iv := range ivs {
		if n := len(out); n > 0 && (bytes.Compare(iv.start, out[n-1].end) <= 0 || stepIp(out[n-1].end, 1).Equal(iv.start)) {
			if bytes.Compare(iv.end, out[n-1].end) > 0 {
				out[n-1].end = iv.end
			}
			continue
		}
		out = append(out, iv)
	}
	return out, nil
}

// subtractIpIntervals returns a minus b; both sorted and merged as parseIpIntervals returns them.
func subtractIpIntervals(a, b []ipInterval) []ipInterval {
	var out []ipInterval
	j := 0 // a and b are sorted and merged, so b never needs rescanning from the start
	for _, x := range a {
		for j < len(b) && bytes.Compare(b[j].end, x.start) < 0 {
			j++
		}
		for k := j; k < len(b) && bytes.Compare(b[k].start, x.end) <= 0; k++ {
			y := b[k]
			if bytes.Compare(y.start, x.start) > 0 {
				out = append(out, ipInterval{x.start, stepIp(y.start, -1)})
			}
			if bytes.Compare(y.end, x.end) >= 0 {
				x.start = nil
				break
			}
			x.start = stepIp(y.end, 1)
		}
		if x.start != nil {
			out = append(out, x)
		}
	}
	return out
}

var (
	lastBeforeIpv4Mapped = stepIp(net.ParseIP("0.0.0.0").To16(), -1)
	lastIpv4Mapped       = net.ParseIP("255.255.255.255").To16()
)

// appendSingleFamily appends iv split at the IPv4-mapped block bounds, so no interval mixes families.
func appendSingleFamily(out []ipInterval, iv ipInterval) []ipInterval {
	for _, last := range []net.IP{lastBeforeIpv4Mapped, lastIpv4Mapped} {
		if bytes.Compare(iv.start, last) <= 0 && bytes.Compare(last, iv.end) < 0 {
			out = append(out, ipInterval{iv.start, last})
			iv.start = stepIp(last, 1)
		}
	}
	return append(out, iv)
}

// stepIp returns ip+delta for delta 1 or -1, wrapping at the 16-byte bounds.
func stepIp(ip net.IP, delta int) net.IP {
	out := slices.Clone(ip)
	for i := len(out) - 1; i >= 0; i-- {
		out[i] += byte(delta)
		if (delta > 0 && out[i] != 0) || (delta < 0 && out[i] != 0xff) {
			break
		}
	}
	return out
}

func formatIpIntervals(ivs []ipInterval) []string {
	var out []string
	for _, whole := range ivs {
		for _, iv := range appendSingleFamily(nil, whole) {
			switch s, e := iv.start.To4(), iv.end.To4(); {
			case iv.start.Equal(iv.end):
				out = append(out, iv.start.String())
			case s != nil && slices.Equal(s[:3], e[:3]):
				out = append(out, fmt.Sprintf("%s-%d", s, e[3]))
			default:
				out = append(out, fmt.Sprintf("%s-%s", iv.start, iv.end))
			}
		}
	}
	return out
}
