// This file contains common "get" functions used by WekaContainer reconciler in all/several states' flows
package wekacontainer

import (
	"context"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"time"

	"github.com/pkg/errors"
	"github.com/weka/go-steps-engine/lifecycle"
	"github.com/weka/go-weka-observability/instrumentation"
	weka "github.com/weka/weka-operator/pkg/weka-k8s-api/api/v1alpha1"
	"github.com/weka/weka-operator/pkg/weka-k8s-api/api/v1alpha1/condition"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sTypes "k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/weka/weka-operator/internal/config"
	"github.com/weka/weka-operator/internal/consts"
	"github.com/weka/weka-operator/internal/controllers/allocator"
	"github.com/weka/weka-operator/internal/controllers/operations"
	"github.com/weka/weka-operator/internal/controllers/resources"
	"github.com/weka/weka-operator/internal/pkg/domain"
	"github.com/weka/weka-operator/internal/services"
	"github.com/weka/weka-operator/internal/services/discovery"
	"github.com/weka/weka-operator/internal/services/kubernetes"
	"github.com/weka/weka-operator/pkg/util"
)

func NodeIsReady(node *v1.Node) bool {
	return resources.NodeIsReady(node)
}

func NodeIsUnschedulable(node *v1.Node) bool {
	if node == nil {
		return false
	}
	return node.Spec.Unschedulable
}

func CanExecInPod(pod *v1.Pod) bool {
	// Review uses/split into few functions
	// pod deletion check is too aggressive, and matters mostly for s3/nfs, while openshift that has problem with deletiontimestamp is not in scope right now
	// s3 already does not rely on this function, and seems like the only place that actually cares for locality
	return pod != nil && pod.Status.Phase == v1.PodRunning && pod.DeletionTimestamp == nil
}

func (r *containerReconcilerLoop) PodIsSet() bool {
	return r.pod != nil
}

func (r *containerReconcilerLoop) PodNotSet() bool {
	return r.pod == nil
}

func (r *containerReconcilerLoop) NodeNotSet() bool {
	return r.node == nil
}

func (r *containerReconcilerLoop) NodeIsSet() bool {
	return r.node != nil
}

// NodeIsReadyOrUnset is true when the node has Ready=True or is not known yet (nil); a known node
// whose Ready condition is False, Unknown or absent fails it.
func (r *containerReconcilerLoop) NodeIsReadyOrUnset() bool {
	return r.node == nil || NodeIsReady(r.node)
}

func (r *containerReconcilerLoop) PodNotRunning() bool {
	return r.pod.Status.Phase != v1.PodRunning
}

func (r *containerReconcilerLoop) ShouldDeactivate() bool {
	if !r.container.IsBackend() {
		return false
	}

	if r.container.Spec.GetOverrides().SkipDeactivate {
		return false
	}

	if !r.container.IsDeletingState() {
		return false
	}

	if r.container.Status.ClusterContainerID == nil {
		return false
	}
	// should deactivate does not represent if deactivation was done or not
	// only if it needs to be deactivated
	// this ensures us that handle deletion wont be reached until deactivation is done, if it should be done
	return true

}

func (r *containerReconcilerLoop) CanSkipDrivesForceResign() bool {
	return r.container.Spec.GetOverrides().SkipDrivesForceResign
}

func (r *containerReconcilerLoop) CanSkipVirtualDrivesRemoval() bool {
	return r.container.Spec.GetOverrides().SkipVirtualDrivesRemoval
}

func (r *containerReconcilerLoop) HasStatusNodeAffinity() bool {
	return r.container.Status.NodeAffinity != ""
}

func (r *containerReconcilerLoop) HasNodeAffinity() bool {
	return r.container.GetNodeAffinity() != ""
}

func (r *containerReconcilerLoop) HasVirtualDrives() bool {
	return r.container.Status.Allocations != nil && len(r.container.Status.Allocations.VirtualDrives) > 0
}

// NodeHasFullDrivesAnnotation returns true if the weka-full-drives annotation key is present
// on the node, regardless of its value (including empty array "[]").
// A present key means discovery has completed for this node.
func (r *containerReconcilerLoop) NodeHasFullDrivesAnnotation() bool {
	if r.node == nil {
		return false
	}
	_, exists := r.node.Annotations[consts.AnnotationWekaFullDrives]
	return exists
}

func (r *containerReconcilerLoop) ResultsAreProcessed() bool {
	for _, c := range r.container.Status.Conditions {
		if c.Type == condition.CondResultsProcessed && c.Status == metav1.ConditionTrue {
			return true
		}
	}
	return false
}

func (r *containerReconcilerLoop) NeedWekaDrivesListUpdate() bool {
	if !r.AllExpectedDrivesAreActive() {
		return true
	}
	if r.AddedDrivesNotAlignedWithAllocations() {
		return true
	}

	// if size_bytes field is empty, try again to update weka drives list, to get the missing information
	// NOTE: needed for migration, and can be removed after all clusters are migrated to latest operator version that has capacity-based hugepages calculation
	// #migration #temporary
	for _, drive := range r.container.Status.AddedDrives {
		if drive.SizeBytes == 0 {
			return true
		}
	}
	return false
}

func (r *containerReconcilerLoop) AllExpectedDrivesAreActive() bool {
	if r.container.Status.Stats != nil {
		activeDrives := int(r.container.Status.Stats.Drives.DriveCounters.Active)
		expectedNumDrives := 0
		if r.container.UsesDriveSharing() {
			expectedNumDrives = len(r.container.Status.Allocations.VirtualDrives)
		} else {
			expectedNumDrives = len(r.container.Status.Allocations.Drives)
		}

		if activeDrives == len(r.container.Status.AddedDrives) &&
			activeDrives == expectedNumDrives {
			// Check that individual drives in AddedDrives also show ACTIVE status
			// (not just relying on aggregate count from stats)
			for _, drive := range r.container.Status.AddedDrives {
				if drive.Status != services.DriveStatusActive {
					return false
				}
			}
			// all drives are added and active
			return true
		}
	}
	return false
}

func (r *containerReconcilerLoop) AddedDrivesNotAlignedWithAllocations() bool {
	if r.container.Status.Allocations == nil {
		return false
	}

	if r.container.UsesDriveSharing() {
		addedDrivesVirtualUuids := r.container.Status.GetAddedDrivesUuids()
		if len(addedDrivesVirtualUuids) == 0 {
			return false
		}

		allocatedVirtualUuids := r.container.Status.Allocations.GetVirtualDrivesUuids()
		slices.Sort(addedDrivesVirtualUuids)
		slices.Sort(allocatedVirtualUuids)

		return !slices.Equal(addedDrivesVirtualUuids, allocatedVirtualUuids)
	} else {
		// non-proxy mode
		addedDrivesSerials := r.container.Status.GetAddedDrivesSerials()
		if len(addedDrivesSerials) == 0 {
			return false
		}
		slices.Sort(addedDrivesSerials)
		slices.Sort(r.container.Status.Allocations.Drives)

		return !slices.Equal(addedDrivesSerials, r.container.Status.Allocations.Drives)
	}
}

func (r *containerReconcilerLoop) HasDrivesToAdd() bool {
	if r.container.UsesDriveSharing() {
		return len(r.container.Status.AddedDrives) < len(r.container.Status.Allocations.VirtualDrives)
	}

	return len(r.container.Status.AddedDrives) < len(r.container.Status.Allocations.Drives)
}

func (r *containerReconcilerLoop) NeedsDrivesToAllocate() bool {
	if r.container.Status.Allocations == nil {
		// if no allocations at all, covered by cluster's AllocateResources
		return false
	}

	// The flag only gates growing a container that already has virtual drives; one whose virtual
	// drives were cleared (e.g. by migrate-to-ssdproxy-v2) must allocate its full amount again.
	if r.container.UsesDriveSharing() && len(r.container.Status.Allocations.VirtualDrives) > 0 && !config.Config.DriveSharing.EnableDynamicDriveScaling {
		return false
	}

	if r.container.HasContainerCapacity() {
		expectedCapacity := r.container.Spec.ContainerCapacity
		currentCapacity := r.container.Status.Allocations.GetAllocatedVirtualDrivesCapacity()
		return currentCapacity < expectedCapacity
	}

	if r.container.UsesDriveSharing() {
		return len(r.container.Status.Allocations.VirtualDrives) < r.container.Spec.NumDrives
	}

	return len(r.container.Status.Allocations.Drives) < r.container.Spec.NumDrives
}

func (r *containerReconcilerLoop) IsNotAlignedImage() bool {
	return r.container.Status.LastAppliedImage != r.container.Spec.Image
}

func (r *containerReconcilerLoop) podNotTerminating() bool {
	return r.pod.GetDeletionTimestamp() == nil
}

func (r *containerReconcilerLoop) GetNode(ctx context.Context) error {
	logger := instrumentation.CurrentSpanLogger(ctx)

	r.scheduling = services.GetSettings(ctx).Scheduling

	nodeName := r.container.GetNodeAffinity()
	if nodeName == "" {
		return nil
	}

	node, err := r.KubeService.GetNode(ctx, k8sTypes.NodeName(nodeName))
	if err != nil {
		if apierrors.IsNotFound(err) {
			logger.Info("Node not found", "node", nodeName)
			return nil
		}
		err = errors.Wrap(err, "failed to get node")
		return err
	}
	r.node = node
	return nil
}

func (r *containerReconcilerLoop) GetWekaClient(ctx context.Context) error {
	ownerRefs := r.container.GetOwnerReferences()
	if len(ownerRefs) == 0 {
		return nil
	} else if len(ownerRefs) > 1 {
		return errors.New("more than one owner reference found")
	}

	ownerRef := ownerRefs[0]
	if ownerRef.Kind != "WekaClient" {
		return nil
	}

	ownerUid := ownerRef.UID

	// Get wekaClient by UID
	wekaClientList := &weka.WekaClientList{}
	err := r.List(ctx, wekaClientList)
	if err != nil {
		return errors.Wrap(err, "failed to list weka clients")
	}

	for i := range wekaClientList.Items {
		if wekaClientList.Items[i].UID == ownerUid {
			r.wekaClient = &wekaClientList.Items[i]
			return nil
		}
	}

	return errors.New("weka client not found")
}

func (r *containerReconcilerLoop) FetchTargetCluster(ctx context.Context) error {
	wekaCluster := &weka.WekaCluster{}
	err := r.Get(ctx, client.ObjectKey{
		Name:      r.wekaClient.Spec.TargetCluster.Name,
		Namespace: r.wekaClient.Spec.TargetCluster.Namespace,
	}, wekaCluster)
	if err != nil {
		return errors.Wrap(err, "failed to get target cluster")
	}
	r.targetCluster = wekaCluster

	return nil
}

func (r *containerReconcilerLoop) getCluster(ctx context.Context) (*weka.WekaCluster, error) {
	if r._cluster != nil {
		return r._cluster, nil
	}

	ctx, logger := instrumentation.CreateLogSpan(ctx, "getCluster")
	defer logger.End()

	ownerRefs := r.container.GetOwnerReferences()
	if len(ownerRefs) == 0 {
		return nil, errors.New("no owner references found")
	} else if len(ownerRefs) > 1 {
		return nil, errors.New("more than one owner reference found")
	}

	ownerUid := ownerRefs[0].UID
	logger.Debug("Owner UID", "uid", ownerUid)

	cluster, err := discovery.GetClusterByUID(ctx, r.Client, ownerUid)
	if err != nil {
		return nil, err
	}
	r._cluster = cluster

	return r._cluster, nil
}

// errNoOverrideOwner means there is no owner object to read an override from, as opposed to an owner
// read that did not complete. Callers fall back to the operator-wide default for it, requeue on the rest.
var errNoOverrideOwner = errors.New("no owner object to read overrides from")

// resolveWaitSinceIoProcessesUpOverride reads the waitSinceIoProcessesUpTimeout override from the
// object that actually owns this container: the WekaClient for client containers, the WekaCluster
// for everything else. Client containers are owned by a WekaClient, so they must not go through
// getCluster() - that matches owner UIDs against WekaClusters and would always report
// "Cluster not found" for them. Returns nil when the owner sets no override.
//
// r.wekaClient is populated earlier in the flow by GetWekaClient, but only when
// WekaContainerManagesCsi() holds (client container AND CSI enabled), so it can still be nil here.
// Fetch it lazily so the override also resolves with CSI disabled.
func (r *containerReconcilerLoop) resolveWaitSinceIoProcessesUpOverride(ctx context.Context) (*metav1.Duration, error) {
	// Up front so both owner-ref cases surface as errNoOverrideOwner instead of the plain errors
	// getCluster/GetWekaClient would return for them below.
	if ownerRefs := r.container.GetOwnerReferences(); len(ownerRefs) != 1 {
		return nil, errors.Wrapf(errNoOverrideOwner, "expected exactly one owner reference, got %d", len(ownerRefs))
	}

	if r.container.IsClientContainer() {
		if r.wekaClient == nil {
			if err := r.GetWekaClient(ctx); err != nil {
				return nil, err
			}
		}

		// GetWekaClient returns a nil error but leaves wekaClient nil when there are no owner
		// references or the owner is not a WekaClient - neither should happen for a client
		// container, so say so rather than dereferencing nil.
		if r.wekaClient == nil {
			return nil, errors.Wrap(errNoOverrideOwner, "owner of client container is not a WekaClient")
		}

		return r.wekaClient.Spec.GetOverrides().WaitSinceIoProcessesUpTimeout, nil
	}

	cluster, err := r.getCluster(ctx)
	if err != nil {
		return nil, err
	}

	return cluster.Spec.GetOverrides().WaitSinceIoProcessesUpTimeout, nil
}

func (r *containerReconcilerLoop) getClusterContainers(ctx context.Context) ([]*weka.WekaContainer, error) {
	ctx, logger := instrumentation.CreateLogSpan(ctx, "getClusterContainers")
	defer logger.End()

	if r.clusterContainers != nil {
		return r.clusterContainers, nil
	}

	cluster, err := r.getCluster(ctx)
	if err != nil {
		return nil, fmt.Errorf("error getting cluster: %w", err)
	}

	clusterContainers, err := discovery.GetClusterContainers(ctx, r.Manager.GetClient(), cluster, "")
	if err != nil {
		return nil, fmt.Errorf("error getting cluster containers: %w", err)
	}
	if len(clusterContainers) == 0 {
		err := fmt.Errorf("no containers found in cluster %s", cluster.Name)
		return nil, err
	}

	msg := fmt.Sprintf("Found %d containers in cluster", len(clusterContainers))
	logger.Debug(msg, "cluster", cluster.Name)
	r.clusterContainers = clusterContainers

	return clusterContainers, nil
}

func (r *containerReconcilerLoop) GetNodeInfo(ctx context.Context, nodeName weka.NodeName) (*discovery.DiscoveryNodeInfo, error) {
	container := r.container

	if container.IsDiscoveryContainer() {
		return nil, errors.New("cannot run node discovery on a discovery container")
	}

	discoverNodeOp := operations.NewDiscoverNodeOperation(
		r.Manager,
		r.RestClient,
		nodeName,
		container,
		container.ToOwnerDetails(),
	)
	err := operations.ExecuteOperation(ctx, discoverNodeOp)
	if err != nil {
		return nil, err
	}

	return discoverNodeOp.GetResult(), nil
}

// pickMatchingNode picks among the eligible nodes, preferring those with a usable discovery result so a retry
// does not start discovery on another node. Drivers builder, dist and ad-hoc helpers take a random one, so
// builders spread and a retry of a pinned pod after Pending can try another node; any other container takes
// the first.
//
// The pick is kept for the rest of the reconcile pass, so the DRA claim sizing and the pod use the same node.
func (r *containerReconcilerLoop) pickMatchingNode(ctx context.Context) (*v1.Node, error) {
	if r.pickedNode != nil {
		return r.pickedNode, nil
	}
	// HACK: Since we don't really know the node affinity, we will try to discover it by labels
	// Assuming, that supplied labels represent unique type of machines
	// this puts a requirement on user to separate machines by labels, which is common approach
	nodes, err := r.KubeService.GetNodes(ctx, r.container.Spec.NodeSelector)
	if err != nil {
		return nil, err
	}
	if len(nodes) == 0 {
		return nil, errors.New("no matching nodes found")
	}
	r.drainingNodes = nil
	for i := range nodes {
		if resources.NodeDrainsBackends(&nodes[i], r.scheduling) {
			r.drainingNodes = append(r.drainingNodes, nodes[i].Name)
		}
	}
	eligible, ineligible := resources.SplitMatchingNodes(nodes, r.container, r.scheduling)
	if len(eligible) == 0 {
		err = errors.Errorf("none of the %d nodes matching the nodeSelector and affinity is ready, schedulable and tolerated", len(ineligible))
		return nil, lifecycle.NewWaitErrorWithDuration(err, 30*time.Second)
	}
	if discovered := slices.DeleteFunc(slices.Clone(eligible), func(n v1.Node) bool {
		info, ok := discovery.NodeInfoFromAnnotation(&n)
		return !ok || !info.IsCurrentFor(&n)
	}); len(discovered) > 0 {
		eligible = discovered
	}
	if r.isDriversOrHelper() {
		r.pickedNode = &eligible[rand.IntN(len(eligible))]
	} else {
		r.pickedNode = &eligible[0]
	}
	return r.pickedNode, nil
}

func (r *containerReconcilerLoop) getFrontendPodsOnNode(ctx context.Context, nodeName string) ([]v1.Pod, error) {
	return r.KubeService.GetPods(ctx, kubernetes.GetPodsOptions{
		Node: nodeName,
		LabelsIn: map[string][]string{
			// NOTE: Clients will not have affinity set, it's a small gap of race of s3 schedule on top of client
			// There is also a possible gap of deploying clients on top of S3
			// But since we do want to allow multiple clients to multiple clusters it becomes much complex
			// So  for now mostly solving case of scheduling of protocol on top of clients, and protocol on top of another protocol
			domain.WekaLabelMode: domain.ContainerModesWithFrontend,
		},
	})
}

func (r *containerReconcilerLoop) getFrontendWekaContainerOnNode(ctx context.Context, nodeName string) ([]weka.WekaContainer, error) {
	return r.KubeService.GetWekaContainers(ctx, kubernetes.GetPodsOptions{
		Node: nodeName,
		LabelsIn: map[string][]string{
			// NOTE: Clients will not have affinity set, it's a small gap of race of s3 schedule on top of client
			// There is also a possible gap of deploying clients on top of S3
			// But since we do want to allow multiple clients to multiple clusters it becomes much complex
			// So  for now mostly solving case of scheduling of protocol on top of clients, and protocol on top of another protocol
			domain.WekaLabelMode: domain.ContainerModesWithFrontend,
		},
	})
}

func (r *containerReconcilerLoop) getFailureDomain(ctx context.Context) *string {
	// clusterCapacity AUTO mode sets no FailureDomain — Weka assigns FD = host. Only the label-based
	// FailureDomain (explicit mode, or a non-clusterCapacity cluster) resolves an FD value here; the
	// operator no longer stamps a per-container failure-domain value.
	fdConfig := r.container.Spec.FailureDomain
	if fdConfig == nil {
		return nil
	}

	// Resolve the raw label value(s) via the shared resolver (the same logic the capacity planner
	// uses), then apply the container-side normalization. An empty result means the node carries none
	// of the configured FD labels — which also matches how the planner skips such nodes.
	raw := allocator.ResolveNodeFDValue(r.node, fdConfig)
	if raw == "" {
		return nil
	}

	fd := handleFailureDomainValue(raw)
	return &fd
}

func handleFailureDomainValue(fd string) string {
	// failure domain must not exceed 16 characters, and match regular expression "^(?:[^\\/]+)$"'
	// if it exceeds 16 characters, truncate it to 16 characters
	if len(fd) > 16 {
		// get 16 characters' hash value (to guarantee uniqueness)
		return util.GetHash(fd, 16)
	}
	// replace all "/" with "-"
	return strings.ReplaceAll(fd, "/", "-")
}
