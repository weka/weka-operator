package kubernetes

import (
	"slices"

	"github.com/weka/weka-operator/pkg/weka-k8s-api/util"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"
)

// evictionSeconds is how long a controller pod stays on a node that turned NotReady or unreachable.
const evictionSeconds int64 = 10

// EvictingTolerations lets a controller-style pod leave a node that goes NotReady after evictionSeconds.
// The taint manager takes the first toleration in list order that matches a NoExecute taint, so the
// not-ready and unreachable entries lead the list, ahead of any keyless operator: Exists (tolerateAll's,
// or the user's) that has no limit. A toleration the user supplies for one of those keys that matches its
// NoExecute taint is the entry used for it, so their tolerationSeconds wins; one that cannot match it (an
// Equal toleration with a value, or NoSchedule only) is left in the list and ours still applies.
func EvictingTolerations(user []corev1.Toleration, tolerateAll bool) []corev1.Toleration {
	seconds := evictionSeconds
	var tolerations []corev1.Toleration
	for _, key := range []string{corev1.TaintNodeNotReady, corev1.TaintNodeUnreachable} {
		taint := &corev1.Taint{Key: key, Effect: corev1.TaintEffectNoExecute}
		i := slices.IndexFunc(user, func(t corev1.Toleration) bool {
			return t.Key == key && t.ToleratesTaint(klog.Background(), taint, false)
		})
		if i >= 0 {
			tolerations = append(tolerations, user[i])
			user = slices.Delete(slices.Clone(user), i, i+1)
			continue
		}
		tolerations = append(tolerations, corev1.Toleration{
			Key:               key,
			Operator:          corev1.TolerationOpExists,
			Effect:            corev1.TaintEffectNoExecute,
			TolerationSeconds: &seconds,
		})
	}
	// the flag's Exists goes before the user's other tolerations, so a finite NoExecute one of theirs cannot evict
	if tolerateAll {
		tolerations = append(tolerations, corev1.Toleration{Operator: corev1.TolerationOpExists})
	}
	tolerations = append(tolerations, user...)
	return util.DedupeTolerations(tolerations)
}
