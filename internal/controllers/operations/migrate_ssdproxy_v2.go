package operations

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/pkg/errors"
	"github.com/weka/go-steps-engine/lifecycle"
	"github.com/weka/go-weka-observability/instrumentation"
	weka "github.com/weka/weka-operator/pkg/weka-k8s-api/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/weka/weka-operator/internal/config"
	"github.com/weka/weka-operator/internal/consts"
	"github.com/weka/weka-operator/internal/controllers/allocator"
	"github.com/weka/weka-operator/internal/controllers/resources"
	"github.com/weka/weka-operator/internal/controllers/upgrade"
	"github.com/weka/weka-operator/internal/pkg/domain"
	"github.com/weka/weka-operator/internal/services"
	"github.com/weka/weka-operator/internal/services/exec"
	"github.com/weka/weka-operator/internal/services/kubernetes"
	"github.com/weka/weka-operator/pkg/util"
)

const (
	ssdProxyV2EventReasonStarted          = "SsdProxyV2MigrationStarted"
	ssdProxyV2EventReasonBlocked          = "SsdProxyV2MigrationBlocked"
	ssdProxyV2EventReasonStalled          = "SsdProxyV2MigrationStalled"
	ssdProxyV2EventReasonNodeComplete     = "SsdProxyV2MigrationNodeComplete"
	ssdProxyV2EventReasonCampaignComplete = "SsdProxyV2MigrationCampaignComplete"

	wekaContainerStatusInactive     = "INACTIVE"
	wekaContainerStatusDeactivating = "DEACTIVATING"
	wekaContainerStatusUp           = "UP"
	wekaContainerStatusDegraded     = "DEGRADED"
)

var (
	ssdProxyV2BlockedWarnSignal = parkedWarnSignal{
		eventReason: ssdProxyV2EventReasonBlocked,
		description: "blocked at the gate",
		threshold:   campaignBlockedWarnThreshold,
		repeat:      campaignBlockedWarnRepeat,
	}
	ssdProxyV2StalledWarnSignal = parkedWarnSignal{
		eventReason: ssdProxyV2EventReasonStalled,
		description: "stalled in-flight",
		threshold:   campaignStuckWarnThreshold,
		repeat:      campaignStuckWarnRepeat,
	}
)

// MigrateToSsdProxyV2Operation moves drive-sharing nodes whose ssdproxy runs v1 over to v2, one
// node at a time and in place: every tenant's drive container on the node is deactivated, its drives
// and the proxy are reset, the node's drives are re-signed with erasure, the containers are upgraded
// to their cluster's image and activated again. v1 and v2 do not mix, so all tenants on a node flip
// together. See doc/operator/operations/migrate-to-ssdproxy-v2.md.
type MigrateToSsdProxyV2Operation struct {
	Campaign
	client      client.Client
	kubeService kubernetes.KubeService
	execSvc     exec.ExecService
	payload     *weka.MigrateToSsdProxyV2Payload

	// Injectable seams: each execs into a live container, which controller-runtime fakes cannot reach.
	wekaFor        func(ctx context.Context, cluster *weka.WekaCluster) (services.WekaService, services.WekaStatusResponse, error)
	proxyGate      func(ctx context.Context, mgr ctrl.Manager, execSvc exec.ExecService, node weka.NodeName, proxy *weka.WekaContainer) ([]ClusterVerdict, error)
	proxyRecovered func(ctx context.Context, mgr ctrl.Manager, execSvc exec.ExecService, node weka.NodeName, proxy *weka.WekaContainer) ([]ClusterVerdict, error)
	dependents     func(ctx context.Context, mgr ctrl.Manager, node weka.NodeName, proxy *weka.WekaContainer) (map[types.UID]*weka.WekaCluster, error)

	results MigrateToSsdProxyV2Result
}

// NewMigrateToSsdProxyV2Operation builds the migrate-to-ssdproxy-v2 operation.
func NewMigrateToSsdProxyV2Operation(
	mgr ctrl.Manager,
	execSvc exec.ExecService,
	payload *weka.MigrateToSsdProxyV2Payload,
	ownerRef client.Object,
	recorder events.EventRecorder,
	progressCallback lifecycle.StepFunc,
	successCallback lifecycle.StepFunc,
	failureCallback lifecycle.StepFunc,
) *MigrateToSsdProxyV2Operation {
	kclient := mgr.GetClient()
	if payload == nil {
		payload = &weka.MigrateToSsdProxyV2Payload{}
	}
	o := &MigrateToSsdProxyV2Operation{
		Campaign: Campaign{
			mgr:              mgr,
			ownerRef:         ownerRef,
			recorder:         recorder,
			progressCallback: progressCallback,
			successCallback:  successCallback,
			failureCallback:  failureCallback,
		},
		client:         kclient,
		kubeService:    kubernetes.NewKubeService(kclient),
		execSvc:        execSvc,
		payload:        payload,
		proxyGate:      EvaluateNodeDisruption,
		proxyRecovered: VerifyNodeRecovered,
		dependents:     discoverDependentClusters,
	}
	// The operation is rebuilt every reconcile, which is the "one pass" lifetime clusterEvaluator requires.
	evaluator := newClusterEvaluator(mgr, execSvc)
	o.wekaFor = func(ctx context.Context, cluster *weka.WekaCluster) (services.WekaService, services.WekaStatusResponse, error) {
		entry := evaluator.statusFor(ctx, cluster)
		return entry.wekaService, entry.status, entry.err
	}
	return o
}

func (o *MigrateToSsdProxyV2Operation) AsStep() lifecycle.Step {
	return &lifecycle.SimpleStep{Name: "MigrateToSsdProxyV2", Run: AsRunFunc(o)}
}

func (o *MigrateToSsdProxyV2Operation) GetSteps() []lifecycle.Step {
	return o.Steps(o.Plan, o.AdvanceOne, o.finalize)
}

func (o *MigrateToSsdProxyV2Operation) GetJsonResult() string {
	resultJSON, err := json.Marshal(o.results)
	if err != nil {
		return ""
	}
	return string(resultJSON)
}

func (o *MigrateToSsdProxyV2Operation) finalize(ctx context.Context) error {
	util.RecordEvent(o.recorder, o.ownerRef, corev1.EventTypeNormal, ssdProxyV2EventReasonCampaignComplete, consts.ActionMigrateToSsdProxyV2,
		fmt.Sprintf("ssdproxy v2 migration complete: %d of %d nodes", o.results.Done, o.results.Total))
	return o.successCallback(ctx)
}

// Plan rehydrates prior state first (every return path persists o.results), validates the ssdproxy
// image override, refuses a concurrent proxy campaign and merges the observed proxies into the node
// list. Nothing here reads a single node's state: that would let one node block another in flight.
func (o *MigrateToSsdProxyV2Operation) Plan(ctx context.Context) error {
	ctx, logger := instrumentation.CreateLogSpan(ctx, "Plan")
	defer logger.End()

	if previous := decodePreviousOwnerResult[MigrateToSsdProxyV2Result](o.ownerRef); previous != nil {
		o.results = *previous
	}

	if indexOfPhase(o.results.Nodes, CampaignPhaseInFlight) < 0 {
		if err := refuseIfCampaignRunning(ctx, o.mgr, o.ownerRef); err != nil {
			return o.waitWithPersistedErr(ctx, err)
		}
	}

	targets, err := resolveTargetProxies(ctx, o.kubeService, o.payload.NodeSelector)
	if err != nil {
		return o.waitWithPersistedErr(ctx, err)
	}
	if override := config.Config.DriveSharing.SsdProxyImageOverride; override != "" && len(targets) > 0 {
		v2, flagErr := ImageHasSsdProxyV2(ctx, o.mgr, ContainerAdhocParams(override, &targets[0].container))
		if flagErr != nil {
			return o.waitWithPersistedErr(ctx, errors.Wrapf(flagErr, "failed to read the feature flags of %s", override))
		}
		if !v2 {
			// Every recreated proxy would come back on v1, and only the helm value fixes that.
			v1Err := fmt.Errorf("the ssdproxy image override (SSD_PROXY_IMAGE_OVERRIDE) %q has no ssdproxy v2", override)
			// A node mid-migration has its proxy deleted already; failing would strand it, so wait for the fix.
			if idx := indexOfPhase(o.results.Nodes, CampaignPhaseInFlight); idx >= 0 {
				return o.waitWithPersistedErr(ctx, fmt.Errorf("%w; node %s is mid-migration: set the override to a v2 image or unset it",
					v1Err, o.results.Nodes[idx].Node))
			}
			return o.failCampaign(ctx, &o.results.CampaignStatus, fmt.Errorf("%w; nothing to migrate to", v1Err), nil)
		}
	}

	nodes := o.mergeNodes(targets)
	if len(o.payload.NodeSelector) > 0 && len(nodes) == 0 {
		return o.waitWithPersistedErr(ctx, fmt.Errorf(
			"nodeSelector %v matched no nodes with an ssdproxy; check the node labels", o.payload.NodeSelector))
	}
	o.results.Nodes = nodes
	o.results.Total = len(nodes)
	o.results.Done = countDoneOrSkipped(nodes)
	o.results.Err = ""
	o.results.BlockedSince = nil

	logger.Info("Planned ssdproxy v2 migration", "total", o.results.Total, "done_or_skipped", o.results.Done)
	return nil
}

// mergeNodes keeps every known node as it is and adds new targets as Pending; the gate reads each
// proxy's version when it reaches the node.
func (o *MigrateToSsdProxyV2Operation) mergeNodes(targets []targetProxy) []MigrateToSsdProxyV2NodeState {
	prior := make(map[weka.NodeName]MigrateToSsdProxyV2NodeState, len(o.results.Nodes))
	for i := range o.results.Nodes {
		prior[o.results.Nodes[i].Node] = o.results.Nodes[i]
	}
	seen := make(map[weka.NodeName]bool, len(targets))
	nodes := make([]MigrateToSsdProxyV2NodeState, 0, len(targets))
	for i := range targets {
		t := &targets[i]
		seen[t.node] = true
		state, ok := prior[t.node]
		if !ok {
			state = MigrateToSsdProxyV2NodeState{Node: t.node, CampaignItem: CampaignItem{Phase: CampaignPhasePending}}
		}
		if state.Phase == CampaignPhasePending {
			state.ProxyName = t.container.Name
		}
		nodes = append(nodes, state)
	}
	for i := range o.results.Nodes {
		n := &o.results.Nodes[i]
		if !seen[n.Node] && (n.Phase == CampaignPhaseInFlight || n.Phase == CampaignPhaseDone) {
			nodes = append(nodes, *n)
		}
	}
	sort.Slice(nodes, func(i, j int) bool { return nodes[i].Node < nodes[j].Node })
	return nodes
}

// AdvanceOne moves at most one node per reconcile: an InFlight node through its sub-phases,
// otherwise the first Pending node through the gate.
func (o *MigrateToSsdProxyV2Operation) AdvanceOne(ctx context.Context) error {
	ctx, logger := instrumentation.CreateLogSpan(ctx, "AdvanceOne")
	defer logger.End()

	if idx := indexOfPhase(o.results.Nodes, CampaignPhaseInFlight); idx >= 0 {
		return o.advanceInFlight(ctx, &o.results.Nodes[idx])
	}
	if o.payload.Paused {
		o.results.CurrentNode = ""
		if err := o.persist(ctx); err != nil {
			return err
		}
		return lifecycle.NewWaitErrorWithDuration(errors.New("migration paused"), campaignWaitDuration)
	}
	idx := indexOfPhase(o.results.Nodes, CampaignPhasePending)
	if idx < 0 {
		o.results.CurrentNode = ""
		logger.Info("ssdproxy v2 migration complete", "total", o.results.Total)
		return nil
	}
	return o.advanceGate(ctx, &o.results.Nodes[idx])
}

func (o *MigrateToSsdProxyV2Operation) advanceInFlight(ctx context.Context, state *MigrateToSsdProxyV2NodeState) error {
	o.results.CurrentNode = string(state.Node)
	switch state.SubPhase {
	case SsdProxyV2SubPhaseDeactivating, SsdProxyV2SubPhaseResetting, SsdProxyV2SubPhaseSigning:
		if err := o.parkOnSignPolicy(ctx, state); err != nil {
			return err
		}
	}
	switch state.SubPhase {
	case SsdProxyV2SubPhaseDeactivating:
		return o.advanceDeactivating(ctx, state)
	case SsdProxyV2SubPhaseResetting:
		return o.advanceResetting(ctx, state)
	case SsdProxyV2SubPhaseSigning:
		return o.advanceSigning(ctx, state)
	case SsdProxyV2SubPhaseUpgrading:
		return o.advanceUpgrading(ctx, state)
	case SsdProxyV2SubPhaseActivating:
		return o.advanceActivating(ctx, state)
	case SsdProxyV2SubPhaseVerify:
		return o.advanceVerify(ctx, state)
	default:
		state.Reason = fmt.Sprintf("unknown sub-phase %q", state.SubPhase)
		return o.parkNode(ctx, state)
	}
}

// advanceGate admits the node at Pending only when nothing it does can cost a tenant protection,
// and records what the later sub-phases need before the first mutation.
func (o *MigrateToSsdProxyV2Operation) advanceGate(ctx context.Context, state *MigrateToSsdProxyV2NodeState) error {
	o.results.CurrentNode = string(state.Node)

	proxy, err := getProxy(ctx, o.client, state.ProxyName)
	if apierrors.IsNotFound(err) {
		return o.skipNode(ctx, state, "no ssdproxy on the node")
	}
	if err != nil {
		return o.parkOnErr(ctx, state, "get the ssdproxy", err)
	}
	v2, err := ProxyRunsSsdProxyV2(ctx, o.mgr, proxy)
	if err != nil {
		return o.parkOnErr(ctx, state, "read the ssdproxy version", err)
	}
	if v2 {
		return o.skipNode(ctx, state, "ssdproxy already runs v2")
	}
	if policyErr := o.parkOnSignPolicy(ctx, state); policyErr != nil {
		return policyErr
	}

	var clusterList weka.WekaClusterList
	if listErr := o.mgr.GetAPIReader().List(ctx, &clusterList); listErr != nil {
		return o.parkOnErr(ctx, state, "list WekaClusters", listErr)
	}
	clusters := clusterList.Items
	// The recreated proxy comes up on whichever tenant's cluster image builds it first, so a single
	// v1 drive-sharing cluster anywhere could bring the node back on v1.
	for i := range clusters {
		c := &clusters[i]
		if !c.IsDriveSharing() {
			continue
		}
		clusterV2, flagErr := ImageHasSsdProxyV2(ctx, o.mgr, ClusterAdhocParams(c))
		if flagErr != nil {
			return o.parkOnErr(ctx, state, fmt.Sprintf("read the feature flags of cluster %s/%s", c.Namespace, c.Name), flagErr)
		}
		if !clusterV2 {
			state.Reason = fmt.Sprintf("drive-sharing WekaCluster %s/%s targets image %s without ssdproxy v2; set its spec.image to a v2 image first",
				c.Namespace, c.Name, c.Spec.Image)
			return o.parkNode(ctx, state)
		}
	}

	containers, err := o.nodeDriveContainers(ctx, state.Node)
	if err != nil {
		return o.parkOnErr(ctx, state, "list the node's drive containers", err)
	}
	// A tenant's drive container can be momentarily absent while its virtual drives are still on the
	// proxy; it would not be deactivated, and the reset would wipe its drives.
	dependents, err := o.dependents(ctx, o.mgr, state.Node, proxy)
	if err != nil {
		return o.parkOnErr(ctx, state, "discover the clusters depending on the ssdproxy", err)
	}
	hosted := make(map[types.UID]bool, len(containers))
	for i := range containers {
		hosted[types.UID(containers[i].GetParentClusterId())] = true
	}
	var missing []string
	for _, c := range sortedClusters(dependents) {
		if !hosted[c.UID] {
			missing = append(missing, c.Namespace+"/"+c.Name)
		}
	}
	if len(missing) > 0 {
		state.Reason = fmt.Sprintf("clusters %s depend on the ssdproxy of node %s but have no drive container on it",
			strings.Join(missing, ", "), state.Node)
		return o.parkNode(ctx, state)
	}
	// With no tenant there is nothing to deactivate or bring back, and nothing recreates the proxy:
	// the node is only reset and re-signed. The checks above still apply: the next tenant to land on
	// the node recreates the proxy on its cluster's image.
	if len(containers) == 0 {
		return o.startNode(ctx, state, nil, SsdProxyV2SubPhaseResetting)
	}

	tenants := make([]SsdProxyV2Tenant, 0, len(containers))
	need := make(map[*weka.WekaCluster]int64)
	var gated []*weka.WekaCluster
	for i := range containers {
		tenant, cluster, capacity, reason, gateErr := o.gateTenant(ctx, clusters, &containers[i])
		if gateErr != nil {
			return o.parkOnErr(ctx, state, fmt.Sprintf("gate drive container %s", containers[i].Name), gateErr)
		}
		if reason != "" {
			state.Reason = reason
			return o.parkNode(ctx, state)
		}
		if _, ok := need[cluster]; !ok {
			gated = append(gated, cluster)
		}
		need[cluster] += capacity
		tenants = append(tenants, tenant)
	}
	// One cluster can have several drive containers on the node, and all of them go out together.
	for _, cluster := range gated {
		_, status, statusErr := o.wekaFor(ctx, cluster)
		if statusErr != nil {
			return o.parkOnErr(ctx, state, "reach cluster "+cluster.Name, statusErr)
		}
		if headroom := rawBytesFromUsable(status.Capacity.UnprovisionedBytes, &status); headroom < need[cluster] {
			state.Reason = fmt.Sprintf("cluster %s has not enough headroom to take node %s out: %d raw bytes unprovisioned, %d needed",
				cluster.Name, state.Node, headroom, need[cluster])
			return o.parkNode(ctx, state)
		}
	}

	verdicts, err := o.proxyGate(ctx, o.mgr, o.execSvc, state.Node, proxy)
	if err != nil {
		return o.parkOnErr(ctx, state, "evaluate the disruption gate", err)
	}
	if allowed, reason := AllAllowed(verdicts); !allowed {
		state.Reason = reason
		o.results.Blocked = verdicts
		return o.parkNode(ctx, state)
	}
	o.results.Blocked = nil

	return o.startNode(ctx, state, tenants, SsdProxyV2SubPhaseDeactivating)
}

// parkOnSignPolicy parks state while a sign-drives WekaPolicy, shared or exclusive, selects its node:
// either would re-sign the node's drives mid-migration.
func (o *MigrateToSsdProxyV2Operation) parkOnSignPolicy(ctx context.Context, state *MigrateToSsdProxyV2NodeState) error {
	if err := refuseIfSignPolicyMatches(ctx, o.client, []weka.NodeName{state.Node}, true); err != nil {
		state.Reason = err.Error()
		return o.parkNode(ctx, state)
	}
	return nil
}

// startNode records the node's signed, unblocked drives, which the re-sign covers, and puts it in
// flight at subPhase. A blocked drive stays out of the re-sign, as it stays out of allocation.
func (o *MigrateToSsdProxyV2Operation) startNode(ctx context.Context, state *MigrateToSsdProxyV2NodeState, tenants []SsdProxyV2Tenant, subPhase string) error {
	node := &corev1.Node{}
	if err := o.client.Get(ctx, client.ObjectKey{Name: string(state.Node)}, node); err != nil {
		return o.parkOnErr(ctx, state, "get the node", err)
	}
	info, err := allocator.ParseAllocatorNodeInfo(node)
	if err != nil {
		return o.parkOnErr(ctx, state, "read the node's shared drives", err)
	}
	serials := signedSerials(info.SharedDrives)
	if len(serials) == 0 && len(tenants) > 0 {
		state.Reason = fmt.Sprintf("node %s has drive containers but no signed shared drives; re-sign the node", state.Node)
		return o.parkNode(ctx, state)
	}
	if len(serials) == 0 {
		return o.skipNode(ctx, state, "no signed drives to migrate")
	}
	sort.Strings(serials)

	state.Serials = serials
	state.Tenants = tenants
	now := metav1.Now()
	state.StartedAt = &now
	state.BlockedSince = nil
	state.Phase = CampaignPhaseInFlight
	state.SubPhase = subPhase
	state.Reason = ""
	if err := o.persist(ctx); err != nil {
		return err
	}

	util.RecordEvent(o.recorder, o.ownerRef, corev1.EventTypeNormal, ssdProxyV2EventReasonStarted, consts.ActionMigrateToSsdProxyV2,
		fmt.Sprintf("Started ssdproxy v2 migration on node %s (%d/%d complete): %d tenant drive container(s), %d drives",
			state.Node, o.results.Done, o.results.Total, len(tenants), len(serials)))
	return lifecycle.NewWaitErrorWithDuration(errors.New("migration started, "+subPhase), campaignWaitDuration)
}

// gateTenant checks one tenant's drive container on the node: its cluster's drive upgrade phase is
// open. It returns the container's owning cluster and the raw capacity of its drives, which the caller
// sums per cluster against the cluster's headroom. A non-empty reason parks the node.
func (o *MigrateToSsdProxyV2Operation) gateTenant(ctx context.Context, clusters []weka.WekaCluster, container *weka.WekaContainer) (
	tenant SsdProxyV2Tenant, cluster *weka.WekaCluster, capacity int64, reason string, err error,
) {
	if container.IsMarkedForDeletion() {
		return tenant, nil, 0, fmt.Sprintf("drive container %s/%s is being deleted", container.Namespace, container.Name), nil
	}
	cluster = clusterOf(clusters, container)
	if cluster == nil {
		return tenant, nil, 0, fmt.Sprintf("drive container %s/%s has no owning WekaCluster", container.Namespace, container.Name), nil
	}
	if container.Status.ClusterContainerID == nil {
		return tenant, nil, 0, fmt.Sprintf("drive container %s/%s has not joined cluster %s", container.Namespace, container.Name, cluster.Name), nil
	}
	id := *container.Status.ClusterContainerID

	svc, _, err := o.wekaFor(ctx, cluster)
	if err != nil {
		return tenant, nil, 0, "", err
	}
	phase, err := svc.GetUpgradePhase(ctx)
	if err != nil {
		return tenant, nil, 0, "", errors.Wrapf(err, "failed to read the upgrade phase of cluster %s", cluster.Name)
	}
	// The flip happens as part of the upgrade: the container ends on the target image, which is only
	// legitimate while the cluster's drive phase is open.
	if !services.UpgradePhaseOpen(phase, "drive") {
		return tenant, nil, 0, fmt.Sprintf("cluster %s/%s has no open drive upgrade phase (phase %q); set its spec.image to the target image first",
			cluster.Namespace, cluster.Name, phase), nil
	}

	drives, err := svc.ListContainerDrives(ctx, id)
	if err != nil {
		return tenant, nil, 0, "", errors.Wrapf(err, "failed to list drives of weka container %d", id)
	}
	for _, d := range drives {
		capacity += d.SizeBytes
	}
	return SsdProxyV2Tenant{
		ClusterNamespace: cluster.Namespace,
		ClusterName:      cluster.Name,
		Container:        container.Name,
		ContainerID:      id,
	}, cluster, capacity, "", nil
}

// advanceDeactivating deactivates every tenant's weka container on the node. Deactivation waits for
// the data to move off before INACTIVE, so the cluster never drops below full protection.
func (o *MigrateToSsdProxyV2Operation) advanceDeactivating(ctx context.Context, state *MigrateToSsdProxyV2NodeState) error {
	return o.driveTenantsTo(ctx, state, []string{wekaContainerStatusInactive}, "deactivate", services.WekaService.DeactivateContainer,
		"waiting for %v to deactivate (data moving off)", SsdProxyV2SubPhaseResetting, "drive containers inactive, resetting their drives and the ssdproxy")
}

// driveTenantsTo calls verb on every tenant's weka container that is neither in a done status nor
// DEACTIVATING, and enters next once all of them are done.
func (o *MigrateToSsdProxyV2Operation) driveTenantsTo(ctx context.Context, state *MigrateToSsdProxyV2NodeState, done []string,
	verbName string, verb func(services.WekaService, context.Context, int) error, waitingFmt, next, why string,
) error {
	var waiting []string
	for i := range state.Tenants {
		t := &state.Tenants[i]
		svc, err := o.tenantWeka(ctx, t)
		if err != nil {
			return o.parkOnErr(ctx, state, "reach cluster "+t.ClusterName, err)
		}
		// A container gone from the cluster is an error here, unlike in the deletion flow: it could
		// never be activated again.
		wc, err := svc.GetWekaContainer(ctx, t.ContainerID)
		if err != nil {
			return o.parkOnErr(ctx, state, fmt.Sprintf("get the status of weka container %d of %s", t.ContainerID, t.ClusterName), err)
		}
		if slices.Contains(done, wc.Status) {
			continue
		}
		if wc.Status != wekaContainerStatusDeactivating {
			if err := verb(svc, ctx, t.ContainerID); err != nil {
				return o.parkOnErr(ctx, state, fmt.Sprintf("%s weka container %d of %s", verbName, t.ContainerID, t.ClusterName), err)
			}
		}
		waiting = append(waiting, t.Container)
	}
	if len(waiting) > 0 {
		state.Reason = fmt.Sprintf(waitingFmt, waiting)
		return o.parkNode(ctx, state)
	}
	return o.enterSubPhase(ctx, state, next, why)
}

// advanceResetting drops everything the v1 proxy served. Each step is safe to repeat, and the order
// is what makes clearing the allocations safe: with the annotation gone nothing can re-allocate from
// the stale physical UUIDs, and with the allocations gone the operator has nothing to re-add. The old
// VIDs are not removed one by one: they go with the proxy and the erasing re-sign.
func (o *MigrateToSsdProxyV2Operation) advanceResetting(ctx context.Context, state *MigrateToSsdProxyV2NodeState) error {
	if err := clearSharedDrivesFromNode(ctx, o.client, string(state.Node)); err != nil {
		return o.parkOnErr(ctx, state, "remove the node's shared drives", err)
	}
	// The container controller allocates from the same cached node: clearing the allocations while
	// the cache still shows the old annotation would let it re-allocate the stale drives.
	node := &corev1.Node{}
	if err := o.client.Get(ctx, types.NamespacedName{Name: string(state.Node)}, node); err != nil {
		return o.parkOnErr(ctx, state, "get node "+string(state.Node), err)
	}
	if drives, _, err := domain.ReadNodeSharedDrives(node); err != nil || len(drives) > 0 {
		state.Reason = "waiting for the node's shared drives removal to reach the cache"
		return o.parkNode(ctx, state)
	}

	for i := range state.Tenants {
		container, err := o.tenantContainer(ctx, &state.Tenants[i])
		if err != nil {
			return o.parkOnErr(ctx, state, "get drive container "+state.Tenants[i].Container, err)
		}
		if container.Status.Allocations == nil || len(container.Status.Allocations.VirtualDrives) == 0 {
			continue
		}
		patch := client.MergeFrom(container.DeepCopy())
		container.Status.Allocations.VirtualDrives = nil
		if err := o.client.Status().Patch(ctx, container, patch); err != nil {
			return o.parkOnErr(ctx, state, "clear the virtual drives of "+container.Name, err)
		}
	}

	var phasingOut []string
	for i := range state.Tenants {
		t := &state.Tenants[i]
		svc, err := o.tenantWeka(ctx, t)
		if err != nil {
			return o.parkOnErr(ctx, state, "reach cluster "+t.ClusterName, err)
		}
		drives, err := svc.ListContainerDrives(ctx, t.ContainerID)
		if err != nil {
			return o.parkOnErr(ctx, state, fmt.Sprintf("list drives of weka container %d", t.ContainerID), err)
		}
		for _, d := range drives {
			// weka rejects removing a drive still phasing out; it is removed once it settles.
			if d.Status == services.DriveStatusPhasingOut {
				phasingOut = append(phasingOut, d.Uuid)
				continue
			}
			// RemoveDrive treats a drive that is already gone as removed.
			if removeErr := svc.RemoveDrive(ctx, d.Uuid); removeErr != nil {
				return o.parkOnErr(ctx, state, fmt.Sprintf("remove drive %s of %s", d.Uuid, t.ClusterName), removeErr)
			}
		}
	}
	if len(phasingOut) > 0 {
		state.Reason = fmt.Sprintf("waiting for drives %v to finish phasing out before removing them", phasingOut)
		return o.parkNode(ctx, state)
	}

	proxy, err := getProxy(ctx, o.client, state.ProxyName)
	if err == nil {
		if proxy.DeletionTimestamp == nil {
			if deleteErr := client.IgnoreNotFound(o.client.Delete(ctx, proxy)); deleteErr != nil {
				return o.parkOnErr(ctx, state, "delete the ssdproxy", deleteErr)
			}
		}
		state.Reason = fmt.Sprintf("waiting for ssdproxy %s to be deleted", state.ProxyName)
		return o.parkNode(ctx, state)
	}
	if !apierrors.IsNotFound(err) {
		return o.parkOnErr(ctx, state, "get the ssdproxy", err)
	}
	return o.enterSubPhase(ctx, state, SsdProxyV2SubPhaseSigning, "ssdproxy deleted, re-signing the node's drives")
}

// advanceSigning re-signs every drive the node had, with erasure: drives a v1 proxy used carry the
// old layout. The restored annotation lets the operator recreate the proxy on the cluster image.
func (o *MigrateToSsdProxyV2Operation) advanceSigning(ctx context.Context, state *MigrateToSsdProxyV2NodeState) error {
	res := advanceChildSignOp(ctx, &childSignRequest{
		Client:      o.client,
		Owner:       o.ownerRef,
		Key:         string(state.Node),
		Node:        state.Node,
		Serials:     state.Serials,
		SignOptions: o.payload.SignOptions,
	}, &state.ChildSignState)
	switch {
	case res.Err != nil:
		return o.parkOnErr(ctx, state, res.FailedAction, res.Err)
	case res.Done && len(state.Tenants) == 0:
		return o.completeNode(ctx, state)
	case res.Done:
		return o.enterSubPhase(ctx, state, SsdProxyV2SubPhaseUpgrading, "drives re-signed, upgrading the drive containers")
	default:
		state.Reason = res.Reason
		return o.parkNode(ctx, state)
	}
}

// advanceUpgrading makes the patch RollingUpgrade would make — each container to its own cluster's
// spec.image, which the gate required to be v2 — then waits for every pod to run it.
func (o *MigrateToSsdProxyV2Operation) advanceUpgrading(ctx context.Context, state *MigrateToSsdProxyV2NodeState) error {
	// spec.image may have changed since the gate; a v1 image now would bring the container up broken
	// on the node's v2 proxy.
	targets := make([]string, len(state.Tenants))
	for i := range state.Tenants {
		t := &state.Tenants[i]
		cluster, err := o.tenantCluster(ctx, t)
		if err != nil {
			return o.parkOnErr(ctx, state, "get WekaCluster "+t.ClusterName, err)
		}
		v2, err := ImageHasSsdProxyV2(ctx, o.mgr, ClusterAdhocParams(cluster))
		if err != nil {
			return o.parkOnErr(ctx, state, "read the feature flags of cluster "+t.ClusterName, err)
		}
		if !v2 {
			state.Reason = fmt.Sprintf("cluster %s/%s spec.image %s is not ssdproxy v2", cluster.Namespace, cluster.Name, cluster.Spec.Image)
			return o.parkNode(ctx, state)
		}
		targets[i] = cluster.Spec.Image
	}

	var waiting []string
	for i := range state.Tenants {
		t := &state.Tenants[i]
		target := targets[i]
		container, err := o.tenantContainer(ctx, t)
		if err != nil {
			return o.parkOnErr(ctx, state, "get drive container "+t.Container, err)
		}
		if patchErr := upgrade.NewUpgradeController(o.client, nil, target).UpdateContainer(ctx, container); patchErr != nil {
			return o.parkOnErr(ctx, state, "patch the image of "+container.Name, patchErr)
		}
		running, err := o.podRunsImage(ctx, container, target)
		if err != nil {
			return o.parkOnErr(ctx, state, "check the pod of "+container.Name, err)
		}
		if !running {
			waiting = append(waiting, fmt.Sprintf("%s (image %s)", container.Name, target))
		}
	}
	if len(waiting) > 0 {
		state.Reason = fmt.Sprintf("waiting for %v to run their cluster's image", waiting)
		return o.parkNode(ctx, state)
	}
	return o.enterSubPhase(ctx, state, SsdProxyV2SubPhaseActivating, "drive containers upgraded, activating them")
}

func (o *MigrateToSsdProxyV2Operation) podRunsImage(ctx context.Context, container *weka.WekaContainer, image string) (bool, error) {
	pod := &corev1.Pod{}
	if err := o.client.Get(ctx, client.ObjectKey{Namespace: container.Namespace, Name: container.Name}, pod); err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	if pod.Status.Phase != corev1.PodRunning {
		return false, nil
	}
	wekaContainer, err := resources.GetWekaPodContainer(pod)
	if err != nil {
		return false, err
	}
	return wekaContainer.Image == image, nil
}

// advanceActivating activates the tenants' weka containers. The operator never does this on its own,
// and a restarted INACTIVE container would not rejoin; the operator adds the drives once it is active.
// Any status but a known-active one may still be INACTIVE underneath (a restarted container reports
// DOWN), and activate is idempotent.
func (o *MigrateToSsdProxyV2Operation) advanceActivating(ctx context.Context, state *MigrateToSsdProxyV2NodeState) error {
	return o.driveTenantsTo(ctx, state, []string{wekaContainerStatusUp, wekaContainerStatusDegraded}, "activate", services.WekaService.ActivateContainer,
		"activating %v", SsdProxyV2SubPhaseVerify, "drive containers activated, verifying the node")
}

// advanceVerify completes the node once every tenant is back to its target allocation with all
// drives ACTIVE, the proxy runs v2 and handed out the VIDs, and every tenant is fully protected.
func (o *MigrateToSsdProxyV2Operation) advanceVerify(ctx context.Context, state *MigrateToSsdProxyV2NodeState) error {
	proxy, err := getProxy(ctx, o.client, state.ProxyName)
	if apierrors.IsNotFound(err) {
		state.Reason = "waiting for the ssdproxy to be recreated"
		return o.parkNode(ctx, state)
	}
	if err != nil {
		return o.parkOnErr(ctx, state, "get the ssdproxy", err)
	}
	if proxy.Status.Status != weka.Running || proxy.Status.InternalStatus != ssdProxyReadyInternalStatus {
		state.Reason = fmt.Sprintf("ssdproxy is %s/%s, want %s/%s", proxy.Status.Status, proxy.Status.InternalStatus, weka.Running, ssdProxyReadyInternalStatus)
		return o.parkNode(ctx, state)
	}
	v2, err := ProxyRunsSsdProxyV2(ctx, o.mgr, proxy)
	if err != nil {
		return o.parkOnErr(ctx, state, "read the ssdproxy version", err)
	}
	if !v2 {
		state.Reason = fmt.Sprintf("ssdproxy came back on image %s without ssdproxy v2", proxy.Status.LastAppliedImage)
		return o.parkNode(ctx, state)
	}

	for i := range state.Tenants {
		t := &state.Tenants[i]
		reason, verifyErr := o.tenantRecovered(ctx, t)
		if verifyErr != nil {
			return o.parkOnErr(ctx, state, "verify "+t.Container, verifyErr)
		}
		if reason != "" {
			state.Reason = reason
			return o.parkNode(ctx, state)
		}
	}

	verdicts, err := o.proxyRecovered(ctx, o.mgr, o.execSvc, state.Node, proxy)
	if err != nil {
		return o.parkOnErr(ctx, state, "verify node recovery", err)
	}
	if allowed, reason := AllAllowed(verdicts); !allowed {
		state.Reason = reason
		o.results.Blocked = verdicts
		return o.parkNode(ctx, state)
	}
	o.results.Blocked = nil

	state.ProxyName = proxy.Name
	return o.completeNode(ctx, state)
}

func (o *MigrateToSsdProxyV2Operation) completeNode(ctx context.Context, state *MigrateToSsdProxyV2NodeState) error {
	state.Phase = CampaignPhaseDone
	state.SubPhase = ""
	state.Reason = ""
	o.results.CurrentNode = ""
	o.results.Done = countDoneOrSkipped(o.results.Nodes)
	util.RecordEvent(o.recorder, o.ownerRef, corev1.EventTypeNormal, ssdProxyV2EventReasonNodeComplete, consts.ActionMigrateToSsdProxyV2,
		fmt.Sprintf("Migrated node %s to ssdproxy v2 (%d/%d complete)", state.Node, o.results.Done, o.results.Total))
	if err := o.persist(ctx); err != nil {
		return err
	}
	return lifecycle.NewWaitErrorWithDuration(errors.New("node migrated, advancing to the next one"), campaignWaitDuration)
}

// tenantRecovered returns why t is not back yet, or "".
func (o *MigrateToSsdProxyV2Operation) tenantRecovered(ctx context.Context, t *SsdProxyV2Tenant) (string, error) {
	container, err := o.tenantContainer(ctx, t)
	if err != nil {
		return "", err
	}
	if container.Status.Allocations == nil || len(container.Status.Allocations.VirtualDrives) == 0 {
		return fmt.Sprintf("%s has no virtual drives allocated yet", t.Container), nil
	}
	alloc := container.Status.Allocations
	if container.HasContainerCapacity() {
		if got := alloc.GetAllocatedVirtualDrivesCapacity(); got < container.Spec.ContainerCapacity {
			return fmt.Sprintf("%s has %d GiB of virtual drives allocated, want %d", t.Container, got, container.Spec.ContainerCapacity), nil
		}
	} else if len(alloc.VirtualDrives) < container.Spec.NumDrives {
		return fmt.Sprintf("%s has %d virtual drives allocated, want %d", t.Container, len(alloc.VirtualDrives), container.Spec.NumDrives), nil
	}
	for _, vd := range container.Status.Allocations.VirtualDrives {
		if vd.VirtualUUID == "" {
			return fmt.Sprintf("%s is waiting for the ssdproxy to return the VID of label %s", t.Container, vd.Label), nil
		}
	}
	svc, err := o.tenantWeka(ctx, t)
	if err != nil {
		return "", err
	}
	drives, err := svc.ListContainerDrives(ctx, t.ContainerID)
	if err != nil {
		return "", err
	}
	active := countActiveDrives(drives)
	want := len(container.Status.Allocations.VirtualDrives)
	if active != len(drives) || active < want {
		return fmt.Sprintf("%s has %d drives ACTIVE of %d listed, want all ACTIVE and at least %d", t.Container, active, len(drives), want), nil
	}
	return "", nil
}

// nodeDriveContainers lists every tenant's drive-sharing drive container on node, across namespaces.
// Uncached, like the disruption gate's own discovery: a tenant missed here would not be deactivated.
func (o *MigrateToSsdProxyV2Operation) nodeDriveContainers(ctx context.Context, node weka.NodeName) ([]weka.WekaContainer, error) {
	var list weka.WekaContainerList
	if err := o.mgr.GetAPIReader().List(ctx, &list, client.MatchingLabels{domain.WekaLabelMode: weka.WekaContainerModeDrive}); err != nil {
		return nil, err
	}
	var out []weka.WekaContainer
	for i := range list.Items {
		c := &list.Items[i]
		if c.UsesDriveSharing() && c.GetNodeAffinity() == node {
			out = append(out, *c)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Namespace+"/"+out[i].Name < out[j].Namespace+"/"+out[j].Name })
	return out, nil
}

func clusterOf(clusters []weka.WekaCluster, container *weka.WekaContainer) *weka.WekaCluster {
	uid := types.UID(container.GetParentClusterId())
	if uid == "" {
		return nil
	}
	for i := range clusters {
		if clusters[i].UID == uid {
			return &clusters[i]
		}
	}
	return nil
}

func (o *MigrateToSsdProxyV2Operation) tenantContainer(ctx context.Context, t *SsdProxyV2Tenant) (*weka.WekaContainer, error) {
	container := &weka.WekaContainer{}
	if err := o.client.Get(ctx, client.ObjectKey{Namespace: t.ClusterNamespace, Name: t.Container}, container); err != nil {
		return nil, err
	}
	return container, nil
}

func (o *MigrateToSsdProxyV2Operation) tenantCluster(ctx context.Context, t *SsdProxyV2Tenant) (*weka.WekaCluster, error) {
	cluster := &weka.WekaCluster{}
	if err := o.client.Get(ctx, client.ObjectKey{Namespace: t.ClusterNamespace, Name: t.ClusterName}, cluster); err != nil {
		return nil, err
	}
	return cluster, nil
}

func (o *MigrateToSsdProxyV2Operation) tenantWeka(ctx context.Context, t *SsdProxyV2Tenant) (services.WekaService, error) {
	cluster, err := o.tenantCluster(ctx, t)
	if err != nil {
		return nil, err
	}
	svc, _, err := o.wekaFor(ctx, cluster)
	return svc, err
}

// skipNode settles a node that needs no migration, without walking it through the sub-phases.
func (o *MigrateToSsdProxyV2Operation) skipNode(ctx context.Context, state *MigrateToSsdProxyV2NodeState, reason string) error {
	state.Phase = CampaignPhaseSkipped
	state.SubPhase = ""
	state.Reason = reason
	state.BlockedSince = nil
	o.results.Done = countDoneOrSkipped(o.results.Nodes)
	if err := o.persist(ctx); err != nil {
		return err
	}
	return lifecycle.NewWaitErrorWithDuration(errors.New("node skipped: "+reason), campaignWaitDuration)
}

func (o *MigrateToSsdProxyV2Operation) enterSubPhase(ctx context.Context, state *MigrateToSsdProxyV2NodeState, subPhase, why string) error {
	state.SubPhase = subPhase
	state.Reason = ""
	if err := o.persist(ctx); err != nil {
		return err
	}
	return lifecycle.NewWaitErrorWithDuration(errors.New(why), campaignWaitDuration)
}

func (o *MigrateToSsdProxyV2Operation) parkNode(ctx context.Context, state *MigrateToSsdProxyV2NodeState) error {
	return o.parkItem(ctx, o.campaignSpec(), &state.CampaignItem, nodeLabel(state))
}

func (o *MigrateToSsdProxyV2Operation) parkOnErr(ctx context.Context, state *MigrateToSsdProxyV2NodeState, action string, err error) error {
	return o.parkItemOnErr(ctx, o.campaignSpec(), &state.CampaignItem, nodeLabel(state), action, err)
}

func nodeLabel(state *MigrateToSsdProxyV2NodeState) string {
	if state.Phase == CampaignPhasePending {
		return fmt.Sprintf("%s (gate)", state.Node)
	}
	return fmt.Sprintf("%s (%s)", state.Node, state.SubPhase)
}

func (o *MigrateToSsdProxyV2Operation) campaignSpec() *campaignSpec {
	return &campaignSpec{
		action:          consts.ActionMigrateToSsdProxyV2,
		progressName:    "ssdproxy v2 migration",
		blocked:         ssdProxyV2BlockedWarnSignal,
		stalled:         ssdProxyV2StalledWarnSignal,
		campaignWarning: o.campaignParkWarning,
	}
}

func (o *MigrateToSsdProxyV2Operation) campaignParkWarning(elapsed time.Duration, reason string) (signal parkedWarnSignal, message string) {
	if idx := indexOfPhase(o.results.Nodes, CampaignPhaseInFlight); idx >= 0 {
		state := o.results.Nodes[idx]
		return ssdProxyV2StalledWarnSignal, fmt.Sprintf("Node %s (%s) has been in flight for %s while the campaign is blocked: %s",
			state.Node, state.SubPhase, elapsed.Round(time.Minute), reason)
	}
	return ssdProxyV2BlockedWarnSignal, fmt.Sprintf("ssdproxy v2 migration has been blocked before any node could be targeted for %s: %s",
		elapsed.Round(time.Minute), reason)
}

func (o *MigrateToSsdProxyV2Operation) waitWithPersistedErr(ctx context.Context, err error) error {
	return o.parkCampaign(ctx, o.campaignSpec(), &o.results.CampaignStatus, err)
}

func (o *MigrateToSsdProxyV2Operation) persist(ctx context.Context) error {
	return o.persistProgress(ctx, o.campaignSpec().progressName)
}
