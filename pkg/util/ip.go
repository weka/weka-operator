package util

import (
	"bytes"
	"fmt"
	"math/big"
	"net"
	"slices"
	"sort"
	"strings"

	"github.com/pkg/errors"
)

func IsIpv6(ip string) bool {
	parsedIP := net.ParseIP(ip)
	return parsedIP != nil && parsedIP.To4() == nil
}

// ipToInt converts net.IP to big.Int for arithmetic operations
func ipToInt(ip net.IP) *big.Int {
	return new(big.Int).SetBytes(ip)
}

// intToIP converts big.Int back to net.IP, preserving IPv4/IPv6 format
func intToIP(i *big.Int, isIPv4 bool) net.IP {
	ipBytes := i.Bytes()

	if isIPv4 {
		// IPv4: 4 bytes
		if len(ipBytes) < 4 {
			padded := make([]byte, 4)
			copy(padded[4-len(ipBytes):], ipBytes)
			return net.IP(padded)
		}
		if len(ipBytes) > 4 {
			return net.IP(ipBytes[len(ipBytes)-4:])
		}
		return net.IP(ipBytes)
	}

	// IPv6: 16 bytes
	if len(ipBytes) < 16 {
		padded := make([]byte, 16)
		copy(padded[16-len(ipBytes):], ipBytes)
		return net.IP(padded)
	}
	return net.IP(ipBytes)
}

// expandSingleIPRange expands a single IP range from start to end
func expandSingleIPRange(start, end net.IP) []string {
	isIPv4 := start.To4() != nil
	if isIPv4 {
		start = start.To4()
		end = end.To4()
	} else {
		start = start.To16()
		end = end.To16()
	}

	startInt := ipToInt(start)
	endInt := ipToInt(end)

	var ips []string
	for i := new(big.Int).Set(startInt); i.Cmp(endInt) <= 0; i.Add(i, big.NewInt(1)) {
		ip := intToIP(new(big.Int).Set(i), isIPv4)
		ips = append(ips, ip.String())
	}

	return ips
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

// ExpandIpRanges expands IP range strings (see ParseIpRange for the formats) into individual IP addresses.
func ExpandIpRanges(ipRanges []string) ([]string, error) {
	var result []string
	for _, ipRange := range ipRanges {
		start, end, err := ParseIpRange(ipRange)
		if err != nil {
			return nil, err
		}
		result = append(result, expandSingleIPRange(start, end)...)
	}
	return result, nil
}

// AggregateIpsToRanges converts a list of individual IPs into ranges to reduce API calls.
// Examples:
//   - IPv4: ["10.200.1.200", "10.200.1.201", "10.200.1.202"] -> ["10.200.1.200-202"]
//   - IPv6: ["2001:db8::1", "2001:db8::2", "2001:db8::3"] -> ["2001:db8::1-2001:db8::3"]
//
// Uses net.ParseIP for validation and supports both IPv4 and IPv6.
func AggregateIpsToRanges(ips []string) ([]string, error) {
	if len(ips) == 0 {
		return []string{}, nil
	}

	// Parse and validate all IPs, convert to big.Int for sorting
	type ipInfo struct {
		original string
		parsed   net.IP
		intVal   *big.Int
		isIPv4   bool
	}

	var ipInfos []ipInfo
	for _, ipStr := range ips {
		parsed := net.ParseIP(ipStr)
		if parsed == nil {
			return nil, errors.Errorf("invalid IP address: %s", ipStr)
		}

		isIPv4 := parsed.To4() != nil
		if isIPv4 {
			parsed = parsed.To4()
		} else {
			parsed = parsed.To16()
		}

		ipInfos = append(ipInfos, ipInfo{
			original: parsed.String(), // Normalize the IP string
			parsed:   parsed,
			intVal:   ipToInt(parsed),
			isIPv4:   isIPv4,
		})
	}

	// Sort by integer value
	sort.Slice(ipInfos, func(i, j int) bool {
		return ipInfos[i].intVal.Cmp(ipInfos[j].intVal) < 0
	})

	// Build ranges
	var ranges []string
	i := 0
	for i < len(ipInfos) {
		rangeStart := ipInfos[i]
		rangeEnd := rangeStart

		// Find consecutive IPs (same IP version)
		one := big.NewInt(1)
		for j := i + 1; j < len(ipInfos); j++ {
			if ipInfos[j].isIPv4 != rangeStart.isIPv4 {
				break // Different IP version
			}

			// Check if next IP is consecutive
			expected := new(big.Int).Add(rangeEnd.intVal, one)
			if ipInfos[j].intVal.Cmp(expected) != 0 {
				break // Not consecutive
			}

			rangeEnd = ipInfos[j]
		}

		// Create range string
		if rangeStart.intVal.Cmp(rangeEnd.intVal) == 0 {
			// Single IP
			ranges = append(ranges, rangeStart.original)
		} else {
			// Range - use short form for IPv4
			if rangeStart.isIPv4 {
				// IPv4: use short form (e.g., "10.200.1.200-202")
				startParts := strings.Split(rangeStart.original, ".")
				endParts := strings.Split(rangeEnd.original, ".")
				if len(startParts) == 4 && len(endParts) == 4 {
					ranges = append(ranges, fmt.Sprintf("%s-%s", rangeStart.original, endParts[3]))
				} else {
					ranges = append(ranges, fmt.Sprintf("%s-%s", rangeStart.original, rangeEnd.original))
				}
			} else {
				// IPv6: use full form
				ranges = append(ranges, fmt.Sprintf("%s-%s", rangeStart.original, rangeEnd.original))
			}
		}

		// Calculate number of IPs in this range
		count := new(big.Int).Sub(rangeEnd.intVal, rangeStart.intVal)
		count.Add(count, big.NewInt(1))
		i += int(count.Int64())
	}

	return ranges, nil
}
