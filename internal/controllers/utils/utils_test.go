package utils

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/weka/weka-operator/internal/pkg/domain"
	weka "github.com/weka/weka-operator/pkg/weka-k8s-api/api/v1alpha1"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestHasExplicitNetDevices(t *testing.T) {
	cases := []struct {
		name string
		n    *weka.Network
		want bool
	}{
		// The per-role network fields in the API are *Network, so nil is reachable.
		{"nil network", nil, false},
		{"empty network", &weka.Network{}, false},
		{"selectors set", &weka.Network{Selectors: []weka.NetworkSelector{{}}}, true},
		{"device subnets set", &weka.Network{DeviceSubnets: []string{"10.0.0.0/24"}}, true},
		{"eth device set", &weka.Network{EthDevice: "eth0"}, true},
		{"eth devices set", &weka.Network{EthDevices: []string{"eth0", "eth1"}}, true},
		{"udp mode only, no explicit devices", &weka.Network{UdpMode: true}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := HasExplicitNetDevices(c.n)
			if got != c.want {
				t.Errorf("HasExplicitNetDevices(%+v) = %v, want %v", c.n, got, c.want)
			}
		})
	}
}

func TestCompareVersions(t *testing.T) {
	cases := []struct {
		name   string
		v1, v2 string
		want   int
	}{
		{"equal 3-part", "4.4.2", "4.4.2", 0},
		{"greater patch", "4.4.3", "4.4.2", 1},
		{"lesser patch", "4.4.2", "4.4.3", -1},
		{"greater minor", "4.5.0", "4.4.9", 1},
		{"equal 4-part", "4.4.2.163", "4.4.2.163", 0},
		{"greater build", "4.4.2.163", "4.4.2.162", 1},
		{"lesser build", "4.4.2.162", "4.4.2.163", -1},
		{"3-part vs 4-part equal base", "4.4.2", "4.4.2.163", -1},
		{"dev build > k8s-qa build", "5.1.1.17119", "4.4.2.163", 1},
		{"k8s-qa build < dev build", "4.4.2.163", "5.1.1.17119", -1},
		{"same dev build", "5.1.1.17119", "5.1.1.17119", 0},
		{"dev build lower build num", "5.1.1.17118", "5.1.1.17119", -1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := CompareVersions(c.v1, c.v2)
			if got != c.want {
				t.Errorf("CompareVersions(%q, %q) = %d, want %d", c.v1, c.v2, got, c.want)
			}
		})
	}
}

func TestGetNumericVersion(t *testing.T) {
	tests := []struct {
		image string
		want  string
	}{
		{
			image: "10.200.6.131:5000/weka-in-container:4.4.2.163-k8s-qa",
			want:  "4.4.2.163",
		},
		{
			image: "quay.io/weka.io/weka-in-container:4.4.2.163-k8s-qa",
			want:  "4.4.2.163",
		},
		{
			image: "quay.io/weka.io/weka-in-container:4.4.2",
			want:  "4.4.2",
		},
		{
			image: "image:4.4.2",
			want:  "4.4.2",
		},
		{
			image: "image:4.4.2.163",
			want:  "4.4.2.163",
		},
		{
			image: "image:4.4.2-rc1",
			want:  "4.4.2",
		},
		{
			image: "invalid-format",
			want:  "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.image, func(t *testing.T) {
			got := GetSoftwareVersion(tt.image)
			if got != tt.want {
				t.Errorf("GetSoftwareVersion(%q) = %q, want %q", tt.image, got, tt.want)
			}
		})
	}
}

func TestGetNetDevicesCloudNICs(t *testing.T) {
	dualStack := domain.NIC{
		MacAddress:          "02:aa:bb:cc:dd:01",
		PrimaryIP:           "10.0.1.25",
		SubnetCIDRBlock:     "10.0.1.0/24",
		PrimaryIPv6:         "2a05:d018:980:e00::25",
		SubnetIPv6CIDRBlock: "2a05:d018:980:e00::/64",
		IPv6Gateway:         "fe80::200:17ff:fe39:2249",
	}
	noGateway := dualStack
	noGateway.IPv6Gateway = ""
	badSubnet := dualStack
	badSubnet.SubnetIPv6CIDRBlock = "2a05:d018:980:e00::"
	v4Only := domain.NIC{MacAddress: "02:aa:bb:cc:dd:02", PrimaryIP: "10.0.1.26", SubnetCIDRBlock: "10.0.1.0/24"}

	cases := []struct {
		name    string
		nic     domain.NIC
		ipv6    bool
		want    string
		wantErr string
	}{
		{"ipv4", dualStack, false, "vf_02:aa:bb:cc:dd:01/10.0.1.25/24/10.0.1.1", ""},
		{"ipv6", dualStack, true, "vf_02:aa:bb:cc:dd:01/2a05:d018:980:e00::25/64/fe80::200:17ff:fe39:2249", ""},
		{"ipv6 requested, nic without ipv6", v4Only, true, "", "NIC 02:aa:bb:cc:dd:02"},
		{"ipv6 requested, nic without ipv6 gateway", noGateway, true, "", "NIC 02:aa:bb:cc:dd:01"},
		{"ipv6 subnet without prefix", badSubnet, true, "", "invalid subnet"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			container := &weka.WekaContainer{
				ObjectMeta: metav1.ObjectMeta{Name: "c", Namespace: "ns"},
				Spec: weka.WekaContainerSpec{
					Mode:    weka.WekaContainerModeCompute,
					Ipv6:    c.ipv6,
					Network: weka.Network{AllocateVfPerIoNode: new(true)},
				},
			}
			nics, _ := json.Marshal([]domain.NIC{c.nic})
			allocs, _ := json.Marshal(domain.Allocations{
				domain.GetAllocationIdentifier("ns", "c"): {NICs: []string{c.nic.MacAddress}},
			})
			node := &v1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n", Annotations: map[string]string{
				domain.WEKANICs:        string(nics),
				domain.WEKAAllocations: string(allocs),
			}}}

			got, err := GetNetDevices(context.Background(), node, container)
			if c.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), c.wantErr) {
					t.Fatalf("err = %v, want containing %q", err, c.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got, []string{c.want}) {
				t.Errorf("got %v, want [%s]", got, c.want)
			}
		})
	}
}
