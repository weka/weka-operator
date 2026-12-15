package validation

import (
	"context"
	"fmt"
	"net"
	"slices"
	"strings"
	"unicode"

	weka "github.com/weka/weka-operator/pkg/weka-k8s-api/api/v1alpha1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/weka/weka-operator/pkg/util"
)

// clusterIpRanges rejects NFS and SMB-W ipRanges entries that do not parse, contain whitespace (weka
// rejects it; SMB-W passes the raw string to the weka CLI), or overlap another entry of the same
// cluster. SMB-W entries may also be CIDRs or comma-separated lists, as --smb-ips-range accepts; NFS
// entries may not. Only entries that are new compared to the old object are checked, so a cluster
// admitted before this rule stays editable. On create every entry is new.
type clusterIpRanges struct{}

func (clusterIpRanges) ID() string { return "cluster_ip_ranges" }

// clusterIpRangesCrossCluster rejects new ipRanges entries that overlap an entry of another
// WekaCluster. It is separate so it can be relaxed: it reads the cache, so concurrent applies can both
// pass it, and a failed List surfaces as an internal error.
type clusterIpRangesCrossCluster struct{}

func (clusterIpRangesCrossCluster) ID() string { return "cluster_ip_ranges_cross_cluster" }

type ipRangeEntry struct {
	path   *field.Path
	raw    string
	bounds [][2]net.IP
	err    error
	isNew  bool
}

func (e ipRangeEntry) overlaps(o ipRangeEntry) bool {
	for _, a := range e.bounds {
		for _, b := range o.bounds {
			if util.IpRangesOverlap(a[0], a[1], b[0], b[1]) {
				return true
			}
		}
	}
	return false
}

func parseNfsIpRange(s string) ([][2]net.IP, error) {
	start, end, err := util.ParseIpRange(s)
	if err != nil {
		return nil, err
	}
	return [][2]net.IP{{start, end}}, nil
}

// ipRangeEntries lists the cluster's NFS and SMB-W ranges. An entry is old only while an unmatched copy
// of its string remains in the same field of old; otherwise it is new (nil old: all new).
func ipRangeEntries(cluster, old *weka.WekaCluster) []ipRangeEntry {
	var entries []ipRangeEntry
	add := func(path *field.Path, ranges, oldRanges []string, parse func(string) ([][2]net.IP, error)) {
		remaining := slices.Clone(oldRanges)
		for i, r := range ranges {
			e := ipRangeEntry{path: path.Index(i), raw: r, isNew: true}
			if j := slices.Index(remaining, r); j >= 0 {
				remaining = slices.Delete(remaining, j, j+1)
				e.isNew = false
			}
			e.bounds, e.err = parse(r)
			entries = append(entries, e)
		}
	}
	var oldNfs, oldSmbw []string
	if old != nil {
		if old.Spec.NFSConfig != nil {
			oldNfs = old.Spec.NFSConfig.IpRanges
		}
		if old.Spec.SmbwConfig != nil {
			oldSmbw = old.Spec.SmbwConfig.IpRanges
		}
	}
	if cluster.Spec.NFSConfig != nil {
		add(field.NewPath("spec", "nfs", "ipRanges"), cluster.Spec.NFSConfig.IpRanges, oldNfs, parseNfsIpRange)
	}
	if cluster.Spec.SmbwConfig != nil {
		add(field.NewPath("spec", "smbw", "ipRanges"), cluster.Spec.SmbwConfig.IpRanges, oldSmbw, util.ParseSmbIpRanges)
	}
	return entries
}

func newClusterAndEntries(oldObj, newObj runtime.Object) (*weka.WekaCluster, []ipRangeEntry) {
	newCluster, ok := newObj.(*weka.WekaCluster)
	if !ok {
		return nil, nil
	}
	var oldCluster *weka.WekaCluster
	if o, ok := oldObj.(*weka.WekaCluster); ok {
		oldCluster = o
	}
	return newCluster, ipRangeEntries(newCluster, oldCluster)
}

func (clusterIpRanges) ValidateUpdate(_ context.Context, _ client.Client, oldObj, newObj runtime.Object) field.ErrorList {
	_, entries := newClusterAndEntries(oldObj, newObj)
	var errs field.ErrorList
	for i, n := range entries {
		if !n.isNew {
			continue
		}
		switch {
		case strings.ContainsFunc(n.raw, unicode.IsSpace):
			errs = append(errs, field.Invalid(n.path, n.raw, "must not contain whitespace"))
			continue
		case n.err != nil:
			errs = append(errs, field.Invalid(n.path, n.raw, n.err.Error()))
			continue
		}
		for j, o := range entries {
			// A pair is reported once: by the earlier entry when both are new.
			if j == i || o.err != nil || (j < i && o.isNew) {
				continue
			}
			if n.overlaps(o) {
				errs = append(errs, field.Invalid(n.path, n.raw,
					fmt.Sprintf("overlaps %s (%q) in the same cluster", o.path, o.raw)))
			}
		}
	}
	return errs
}

func (clusterIpRangesCrossCluster) ValidateUpdate(ctx context.Context, c client.Client, oldObj, newObj runtime.Object) field.ErrorList {
	newCluster, entries := newClusterAndEntries(oldObj, newObj)
	var added []ipRangeEntry
	for _, e := range entries {
		if e.isNew && e.err == nil {
			added = append(added, e)
		}
	}
	if len(added) == 0 {
		return nil
	}

	var clusters weka.WekaClusterList
	if err := c.List(ctx, &clusters); err != nil {
		return field.ErrorList{field.InternalError(field.NewPath("spec"),
			fmt.Errorf("listing WekaClusters to check ipRanges overlap: %w", err))}
	}
	var errs field.ErrorList
	redacted := make([]bool, len(added))
	for i := range clusters.Items {
		other := &clusters.Items[i]
		if (other.Namespace == newCluster.Namespace && other.Name == newCluster.Name) || other.DeletionTimestamp != nil {
			continue
		}
		for _, o := range ipRangeEntries(other, nil) {
			if o.err != nil {
				continue
			}
			for k, n := range added {
				if !n.overlaps(o) {
					continue
				}
				msg := fmt.Sprintf("overlaps %s (%q) of WekaCluster %s/%s", o.path, o.raw, other.Namespace, other.Name)
				// Another namespace's cluster may belong to another tenant: do not disclose it.
				if other.Namespace != newCluster.Namespace {
					if redacted[k] {
						continue
					}
					redacted[k] = true
					msg = "overlaps an ipRanges entry of a WekaCluster in another namespace"
				}
				errs = append(errs, field.Invalid(n.path, n.raw, msg))
			}
		}
	}
	return errs
}
