package validation

import (
	"context"
	"errors"
	"strings"
	"testing"

	weka "github.com/weka/weka-operator/pkg/weka-k8s-api/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func ipRangesCluster(name string, nfs, smbw []string) *weka.WekaCluster {
	c := &weka.WekaCluster{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ns"}}
	if nfs != nil {
		c.Spec.NFSConfig = &weka.NfsConfig{IpRanges: nfs}
	}
	if smbw != nil {
		c.Spec.SmbwConfig = &weka.SmbwConfig{IpRanges: smbw}
	}
	return c
}

func TestClusterIpRanges(t *testing.T) {
	r := func(s ...string) []string { return s }
	cases := []struct {
		name      string
		cross     bool // run cluster_ip_ranges_cross_cluster instead of cluster_ip_ranges
		old       *weka.WekaCluster
		new       *weka.WekaCluster
		others    []*weka.WekaCluster
		wantField []string
		wantMsg   string
	}{
		{name: "valid nfs", new: ipRangesCluster("c", r("10.0.0.1-10.0.0.9"), nil)},
		{name: "valid short form and single", new: ipRangesCluster("c", r("10.0.0.1-9", "10.0.1.1"), nil)},
		{name: "not an ip", new: ipRangesCluster("c", r("foo"), nil), wantField: r("spec.nfs.ipRanges[0]"), wantMsg: "invalid IP address"},
		{name: "reversed", new: ipRangesCluster("c", r("10.0.0.9-10.0.0.1"), nil), wantField: r("spec.nfs.ipRanges[0]")},
		{name: "octet above 255", new: ipRangesCluster("c", r("10.0.0.1-10.0.0.300"), nil), wantField: r("spec.nfs.ipRanges[0]")},
		{name: "smbw invalid", new: ipRangesCluster("c", nil, r("bad")), wantField: r("spec.smbw.ipRanges[0]")},
		{
			name: "padded with whitespace", new: ipRangesCluster("c", nil, r(" 10.0.0.1")),
			wantField: r("spec.smbw.ipRanges[0]"), wantMsg: "whitespace",
		},
		{
			name: "inner whitespace", new: ipRangesCluster("c", r("10.0.0.1 - 10.0.0.2"), nil),
			wantField: r("spec.nfs.ipRanges[0]"), wantMsg: "must not contain whitespace",
		},
		// weka 6.1.1: --smb-ips-range takes CIDRs and comma lists; nfs interface-group ip-range add does not.
		{name: "smbw cidr", new: ipRangesCluster("c", nil, r("10.0.0.32/29"))},
		{name: "nfs cidr", new: ipRangesCluster("c", r("10.0.0.32/29"), nil), wantField: r("spec.nfs.ipRanges[0]")},
		{name: "smbw list", new: ipRangesCluster("c", nil, r("10.0.0.10,10.0.0.12-13"))},
		{
			name: "overlap nfs vs smbw cidr", new: ipRangesCluster("c", r("10.0.0.38"), r("10.0.0.1,10.0.0.32/29")),
			wantField: r("spec.nfs.ipRanges[0]"), wantMsg: "overlaps spec.smbw.ipRanges[0]",
		},
		{
			name: "overlap within nfs", new: ipRangesCluster("c", r("10.0.0.1-10.0.0.9", "10.0.0.5-10.0.0.12"), nil),
			wantField: r("spec.nfs.ipRanges[0]"), wantMsg: "overlaps spec.nfs.ipRanges[1]",
		},
		{
			name: "overlap nfs vs smbw", new: ipRangesCluster("c", r("10.0.0.1-10.0.0.9"), r("10.0.0.9")),
			wantField: r("spec.nfs.ipRanges[0]"), wantMsg: "overlaps spec.smbw.ipRanges[0]",
		},
		{
			name: "ipv4 and ipv6 do not overlap", new: ipRangesCluster("c", r("10.0.0.1-10.0.0.9", "::1-::9"), nil),
		},
		{
			name: "old invalid entry kept, valid one added",
			old:  ipRangesCluster("c", r("legacy-bad"), nil),
			new:  ipRangesCluster("c", r("legacy-bad", "10.0.0.1-10.0.0.9"), nil),
		},
		{
			name:      "new entry overlapping an old entry",
			old:       ipRangesCluster("c", r("10.0.0.1-10.0.0.9"), nil),
			new:       ipRangesCluster("c", r("10.0.0.1-10.0.0.9", "10.0.0.9-10.0.0.12"), nil),
			wantField: r("spec.nfs.ipRanges[1]"),
		},
		{
			name:      "duplicate of an old entry is new",
			old:       ipRangesCluster("c", r("10.0.0.1-10.0.0.9"), nil),
			new:       ipRangesCluster("c", r("10.0.0.1-10.0.0.9", "10.0.0.1-10.0.0.9"), nil),
			wantField: r("spec.nfs.ipRanges[1]"),
		},
		{
			name: "same string moved to other field counts as new",
			old:  ipRangesCluster("c", r("10.0.0.1-10.0.0.9"), nil),
			new:  ipRangesCluster("c", nil, r("foo")), wantField: r("spec.smbw.ipRanges[0]"),
		},
		{
			name: "cross: overlap with another cluster", cross: true,
			new:       ipRangesCluster("c", r("10.0.0.1-10.0.0.9"), nil),
			others:    []*weka.WekaCluster{ipRangesCluster("other", nil, r("10.0.0.8-10.0.0.20"))},
			wantField: r("spec.nfs.ipRanges[0]"), wantMsg: "WekaCluster ns/other",
		},
		{
			name: "cross: overlap with a cluster in another namespace", cross: true,
			new: ipRangesCluster("c", r("10.0.0.1-10.0.0.9"), nil),
			others: []*weka.WekaCluster{func() *weka.WekaCluster {
				o := ipRangesCluster("other", nil, r("10.0.0.8-10.0.0.20"))
				o.Namespace = "ns2"
				return o
			}()},
			wantField: r("spec.nfs.ipRanges[0]"), wantMsg: "overlaps an ipRanges entry of a WekaCluster in another namespace",
		},
		{
			name: "cross: other-namespace overlaps reported once per entry", cross: true,
			new: ipRangesCluster("c", r("10.0.0.1-10.0.0.9"), nil),
			others: func() []*weka.WekaCluster {
				a := ipRangesCluster("a", r("10.0.0.2", "10.0.0.3"), nil)
				b := ipRangesCluster("b", nil, r("10.0.0.4"))
				a.Namespace, b.Namespace = "ns2", "ns3"
				return []*weka.WekaCluster{a, b}
			}(),
			wantField: r("spec.nfs.ipRanges[0]"), wantMsg: "another namespace",
		},
		{
			name: "cross: invalid range on another cluster ignored", cross: true,
			new:    ipRangesCluster("c", r("10.0.0.1-10.0.0.9"), nil),
			others: []*weka.WekaCluster{ipRangesCluster("other", r("garbage"), nil)},
		},
		{
			name: "cross: self skipped on update", cross: true,
			old:    ipRangesCluster("c", r("10.0.0.1-10.0.0.9"), nil),
			new:    ipRangesCluster("c", r("10.0.0.1-10.0.0.9", "10.0.1.1"), nil),
			others: []*weka.WekaCluster{ipRangesCluster("c", r("10.0.0.1-10.0.0.9"), nil)},
		},
		{
			name: "cross: old entry kept is not re-checked", cross: true,
			old:    ipRangesCluster("c", r("10.0.0.1-10.0.0.9"), nil),
			new:    ipRangesCluster("c", r("10.0.0.1-10.0.0.9"), nil),
			others: []*weka.WekaCluster{ipRangesCluster("other", r("10.0.0.5"), nil)},
		},
		{
			name: "cross: cluster being deleted skipped", cross: true,
			new: ipRangesCluster("c", r("10.0.0.1-10.0.0.9"), nil),
			others: []*weka.WekaCluster{func() *weka.WekaCluster {
				o := ipRangesCluster("other", r("10.0.0.5"), nil)
				now := metav1.Now()
				o.DeletionTimestamp = &now
				o.Finalizers = []string{"f"}
				return o
			}()},
		},
		{
			name:   "in-CR rule does not check other clusters",
			new:    ipRangesCluster("c", r("10.0.0.1-10.0.0.9"), nil),
			others: []*weka.WekaCluster{ipRangesCluster("other", r("10.0.0.5"), nil)},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var others []client.Object
			for _, o := range tc.others {
				others = append(others, o)
			}
			var old runtime.Object
			if tc.old != nil {
				old = tc.old
			}
			var v UpdateValidator = clusterIpRanges{}
			if tc.cross {
				v = clusterIpRangesCrossCluster{}
			}
			errs := v.ValidateUpdate(context.Background(), cacertFakeClient(t, others...), old, tc.new)
			if len(errs) != len(tc.wantField) {
				t.Fatalf("expected %d errors, got %d: %v", len(tc.wantField), len(errs), errs)
			}
			for i, e := range errs {
				if e.Field != tc.wantField[i] {
					t.Errorf("error %d field = %q, want %q", i, e.Field, tc.wantField[i])
				}
				if tc.wantMsg != "" && !strings.Contains(e.Detail, tc.wantMsg) {
					t.Errorf("error %d detail %q does not contain %q", i, e.Detail, tc.wantMsg)
				}
			}
		})
	}
}

func TestClusterIpRangesCrossCluster_ListError(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := weka.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
		List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
			return errors.New("boom")
		},
	}).Build()
	errs := clusterIpRangesCrossCluster{}.ValidateUpdate(context.Background(), c, nil, ipRangesCluster("c", []string{"10.0.0.1"}, nil))
	if len(errs) != 1 || errs[0].Type != field.ErrorTypeInternal || !strings.Contains(errs[0].Detail, "boom") {
		t.Fatalf("expected one internal error, got %v", errs)
	}
}

func TestClusterIpRanges_WrongType(t *testing.T) {
	for _, v := range []UpdateValidator{clusterIpRanges{}, clusterIpRangesCrossCluster{}} {
		if errs := v.ValidateUpdate(context.Background(), nil, nil, &weka.WekaClient{}); errs != nil {
			t.Fatalf("%s: expected nil, got %v", v.ID(), errs)
		}
	}
}

func TestClusterUpdateValidators_NilOldObject(t *testing.T) {
	c := ipRangesCluster("c", []string{"10.0.0.1"}, nil)
	c.Spec.Dynamic = &weka.WekaClusterTemplate{ComputeCores: 2}
	for _, v := range WekaClusterUpdate {
		if errs := v.ValidateUpdate(context.Background(), cacertFakeClient(t), nil, c); errs != nil {
			t.Errorf("%s: expected nil for nil old object, got %v", v.ID(), errs)
		}
	}
}
