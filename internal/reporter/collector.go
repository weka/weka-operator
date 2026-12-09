package reporter

import (
	"context"
	"errors"
	"fmt"
	"slices"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/weka/weka-operator/pkg/util"
	weka "github.com/weka/weka-operator/pkg/weka-k8s-api/api/v1alpha1"
)

// crKind describes a single CR type to collect: how to make its list type, how
// to box list items into []client.Object, and (optionally) how to extract
// node-selectors from it.
type crKind struct {
	// name is used as the kind tag in the combined NDJSON stream.
	name    string
	newList func() client.ObjectList
	items   func(client.ObjectList) []client.Object
	// selectors extracts all node-selectors from the list (nil = no
	// node-selectors). Each map[string]string is one node-selector; a
	// nil/empty map means "all nodes".
	selectors func(client.ObjectList) []map[string]string
}

// crKinds is the set of CR types reported to Weka Home; the per-kind logic lives
// in the named funcs below.
var crKinds = []crKind{
	{"WekaCluster", newWekaClusterList, clusterItems, clusterSelectors},
	{"WekaContainer", newWekaContainerList, containerItems, nil},
	{"WekaClient", newWekaClientList, clientItems, clientSelectors},
	{"WekaPolicy", newWekaPolicyList, policyItems, policySelectors},
	{"WekaManualOperation", newWekaManualOperationList, manualOpItems, manualOpSelectors},
}

func newWekaClusterList() client.ObjectList         { return &weka.WekaClusterList{} }
func newWekaContainerList() client.ObjectList       { return &weka.WekaContainerList{} }
func newWekaClientList() client.ObjectList          { return &weka.WekaClientList{} }
func newWekaPolicyList() client.ObjectList          { return &weka.WekaPolicyList{} }
func newWekaManualOperationList() client.ObjectList { return &weka.WekaManualOperationList{} }

func clusterItems(l client.ObjectList) []client.Object {
	list, ok := l.(*weka.WekaClusterList)
	if !ok {
		return nil
	}
	return objectsFrom(list.Items)
}
func containerItems(l client.ObjectList) []client.Object {
	list, ok := l.(*weka.WekaContainerList)
	if !ok {
		return nil
	}
	return objectsFrom(list.Items)
}
func clientItems(l client.ObjectList) []client.Object {
	list, ok := l.(*weka.WekaClientList)
	if !ok {
		return nil
	}
	return objectsFrom(list.Items)
}
func policyItems(l client.ObjectList) []client.Object {
	list, ok := l.(*weka.WekaPolicyList)
	if !ok {
		return nil
	}
	return objectsFrom(list.Items)
}

func manualOpItems(l client.ObjectList) []client.Object {
	list, ok := l.(*weka.WekaManualOperationList)
	if !ok {
		return nil
	}
	return objectsFrom(list.Items)
}

// objectsFrom boxes a list's []T item values into []client.Object (PT is *T and
// implements client.Object).
func objectsFrom[T any, PT interface {
	*T
	client.Object
}](items []T) []client.Object {
	out := make([]client.Object, len(items))
	for i := range items {
		out[i] = PT(&items[i])
	}
	return out
}

// clusterSelectors harvests the global node-selector plus every per-role
// selector from each WekaCluster.
func clusterSelectors(l client.ObjectList) []map[string]string {
	list, ok := l.(*weka.WekaClusterList)
	if !ok {
		return nil
	}
	var out []map[string]string
	for i := range list.Items {
		spec := &list.Items[i].Spec
		out = append(out, spec.NodeSelector)
		rns := spec.RoleNodeSelector
		for _, ptr := range []*map[string]string{
			rns.Compute, rns.Drive, rns.S3, rns.Nfs, rns.Smbw, rns.DataServices,
		} {
			if ptr != nil {
				out = append(out, *ptr)
			}
		}
	}
	return out
}

// clientSelectors harvests the node-selector from each WekaClient.
func clientSelectors(l client.ObjectList) []map[string]string {
	list, ok := l.(*weka.WekaClientList)
	if !ok {
		return nil
	}
	var out []map[string]string
	for i := range list.Items {
		out = append(out, list.Items[i].Spec.NodeSelector)
	}
	return out
}

// policySelectors harvests node-selectors from every pod-creating WekaPolicy
// payload: the four common sub-payloads (via appendOpSelectors) plus the
// driver-distribution payload (WekaPolicy-only).
func policySelectors(l client.ObjectList) []map[string]string {
	list, ok := l.(*weka.WekaPolicyList)
	if !ok {
		return nil
	}
	var out []map[string]string
	for i := range list.Items {
		p := &list.Items[i].Spec.Payload
		out = appendOpSelectors(out, p.SignDrives, p.DiscoverDrives, p.EnsureNICs, p.RemoteTracesSession)
		if dd := p.DriverDistPayload; dd != nil {
			// NodeSelectors fans out builder pods per node ⇒ empty = all nodes;
			// append an explicit match-all so the default policy's nodes aren't dropped.
			if len(dd.NodeSelectors) == 0 {
				out = append(out, nil)
			} else {
				out = append(out, dd.NodeSelectors...)
			}
			// DistNodeSelector places a single dist container ⇒ skip when empty
			// (one scheduler-chosen node, not all).
			if len(dd.DistNodeSelector) > 0 {
				out = append(out, dd.DistNodeSelector)
			}
		}
	}
	return out
}

// manualOpSelectors harvests node-selectors from every pod-creating
// WekaManualOperation payload (the four common sub-payloads).
func manualOpSelectors(l client.ObjectList) []map[string]string {
	list, ok := l.(*weka.WekaManualOperationList)
	if !ok {
		return nil
	}
	var out []map[string]string
	for i := range list.Items {
		p := &list.Items[i].Spec.Payload
		out = appendOpSelectors(out, p.SignDrives, p.DiscoverDrives, p.EnsureNICs, p.RemoteTracesSessionConfig)
	}
	return out
}

// appendOpSelectors harvests the NodeSelector from the four pod-creating
// sub-payloads shared by WekaPolicy and WekaManualOperation.
//
// Explicit enumeration (no reflection): a newly-added pod-creating sub-payload
// must be added here by hand or its target nodes go unreported. The remote-traces
// field name differs by CR (WekaPolicy.RemoteTracesSession vs
// WekaManualOperation.RemoteTracesSessionConfig, same type), so each caller passes
// its own field.
func appendOpSelectors(
	out []map[string]string,
	sign *weka.SignDrivesPayload,
	disc *weka.DiscoverDrivesPayload,
	nics *weka.EnsureNICsPayload,
	traces *weka.RemoteTracesSessionConfig,
) []map[string]string {
	// Fan-out ops (one pod per matching node): empty selector ⇒ all nodes, append as-is.
	if sign != nil {
		out = append(out, sign.NodeSelector)
	}
	if disc != nil {
		out = append(out, disc.NodeSelector)
	}
	if nics != nil {
		out = append(out, nics.NodeSelector)
	}
	// Single-pod op: empty selector ⇒ one scheduler-chosen node (unresolvable), so
	// skip rather than over-report every node.
	if traces != nil && len(traces.NodeSelector) > 0 {
		out = append(out, traces.NodeSelector)
	}
	return out
}

// collectListRaw lists a kind cluster-wide (no namespace filter) and returns the
// raw ObjectList; the caller boxes items / extracts selectors from it.
func collectListRaw(ctx context.Context, c client.Client, kind crKind) (client.ObjectList, error) {
	list := kind.newList()
	if err := c.List(ctx, list); err != nil {
		return nil, fmt.Errorf("list %s: %w", kind.name, err)
	}
	return list, nil
}

// collectDeployments returns the Deployments the operator created in its
// namespace (embedded CSI controllers) plus its own Deployment (nil = none),
// the only source Weka Home has for the operator version. The own Deployment
// may lack the created-by label on installs from custom manifests.
func collectDeployments(ctx context.Context, c client.Client, namespace string, operator *appsv1.Deployment) ([]client.Object, error) {
	list := &appsv1.DeploymentList{}
	if err := c.List(ctx, list,
		client.InNamespace(namespace),
		client.MatchingLabels{"app.kubernetes.io/created-by": "weka-operator"},
	); err != nil {
		return nil, fmt.Errorf("list operator Deployments: %w", err)
	}

	if operator != nil && !slices.ContainsFunc(list.Items, func(d appsv1.Deployment) bool { return d.UID == operator.UID }) {
		list.Items = append(list.Items, *operator)
	}
	return objectsFrom(list.Items), nil
}

// missingOperatorDeployment reports whether err means the install has no
// operator Deployment to report (name unset or not found), as opposed to a
// failed read.
func missingOperatorDeployment(err error) bool {
	var cfgErr *util.ConfigurationError
	return errors.As(err, &cfgErr) || apierrors.IsNotFound(err)
}

// collectPods returns all Pods created by the weka-operator (cluster-wide),
// plus the manager Pods of the operator Deployment (nil = none), which take
// their labels from the install's manifests and may lack the created-by label.
func collectPods(ctx context.Context, c client.Client, operator *appsv1.Deployment) ([]client.Object, error) {
	list := &corev1.PodList{}
	if err := c.List(ctx, list,
		client.MatchingLabels{"app.kubernetes.io/created-by": "weka-operator"},
	); err != nil {
		return nil, fmt.Errorf("list operator Pods: %w", err)
	}
	if operator == nil {
		return objectsFrom(list.Items), nil
	}

	selector, err := metav1.LabelSelectorAsSelector(operator.Spec.Selector)
	if err != nil {
		return nil, fmt.Errorf("operator Deployment selector: %w", err)
	}
	managers := &corev1.PodList{}
	if err := c.List(ctx, managers,
		client.InNamespace(operator.Namespace),
		client.MatchingLabelsSelector{Selector: selector},
	); err != nil {
		return nil, fmt.Errorf("list operator manager Pods: %w", err)
	}

	for i := range managers.Items {
		pod := &managers.Items[i]
		if ownedByDeployment(pod, operator) &&
			!slices.ContainsFunc(list.Items, func(p corev1.Pod) bool { return p.UID == pod.UID }) {
			list.Items = append(list.Items, *pod)
		}
	}
	return objectsFrom(list.Items), nil
}

// ownedByDeployment reports whether pod's controller is a ReplicaSet of
// deployment, which the Deployment controller names
// <deployment>-<pod-template-hash>. The selector alone is not enough: the
// chart's control-plane=controller-manager is the kubebuilder default, so
// another operator's Pods in the same namespace can match it.
func ownedByDeployment(pod *corev1.Pod, deployment *appsv1.Deployment) bool {
	owner := metav1.GetControllerOf(pod)
	return owner != nil && owner.Kind == "ReplicaSet" &&
		owner.Name == deployment.Name+"-"+pod.Labels[appsv1.DefaultDeploymentUniqueLabelKey]
}

// collectDaemonSets returns all DaemonSets created by the weka-operator
// (cluster-wide): the node-agent and the embedded-CSI node DaemonSet.
func collectDaemonSets(ctx context.Context, c client.Client) ([]client.Object, error) {
	list := &appsv1.DaemonSetList{}
	if err := c.List(ctx, list,
		client.MatchingLabels{"app.kubernetes.io/created-by": "weka-operator"},
	); err != nil {
		return nil, fmt.Errorf("list operator DaemonSets: %w", err)
	}
	return objectsFrom(list.Items), nil
}
