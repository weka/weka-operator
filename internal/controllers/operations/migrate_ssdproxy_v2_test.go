package operations

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/weka/go-steps-engine/lifecycle"
	weka "github.com/weka/weka-operator/pkg/weka-k8s-api/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/weka/weka-operator/internal/config"
	"github.com/weka/weka-operator/internal/consts"
	"github.com/weka/weka-operator/internal/pkg/domain"
	"github.com/weka/weka-operator/internal/services"
	"github.com/weka/weka-operator/internal/services/exec"
)

const (
	v2TestNamespace = "weka-operator-system"
	v2TestNode      = "node-a"
	v2TestProxy     = "ssdproxy-node-a"
	v1Image         = "weka:5.1.44"
	v2Image         = "weka:5.1.50"
)

func seedSsdProxyFlags(t *testing.T) {
	t.Helper()
	for image, v2 := range map[string]bool{v1Image: false, v2Image: true} {
		if err := services.SetFeatureFlags(context.Background(), image, &domain.FeatureFlags{SsdProxyVidLabelAdd: v2}); err != nil {
			t.Fatal(err)
		}
	}
}

// fakeTenantWeka answers the weka calls the migration makes for one tenant cluster.
type fakeTenantWeka struct {
	services.WekaService
	phase       string
	status      map[int]string
	drives      map[int][]weka.Drive
	deactivated []int
	activated   []int
	removed     []string
}

func (f *fakeTenantWeka) GetUpgradePhase(context.Context) (string, error) { return f.phase, nil }

func (f *fakeTenantWeka) GetWekaContainer(_ context.Context, id int) (*services.WekaClusterContainer, error) {
	return &services.WekaClusterContainer{Status: f.status[id]}, nil
}

func (f *fakeTenantWeka) DeactivateContainer(_ context.Context, id int) error {
	f.deactivated = append(f.deactivated, id)
	f.status[id] = wekaContainerStatusDeactivating
	return nil
}

func (f *fakeTenantWeka) ActivateContainer(_ context.Context, id int) error {
	f.activated = append(f.activated, id)
	f.status[id] = wekaContainerStatusUp
	return nil
}

func (f *fakeTenantWeka) ListContainerDrives(_ context.Context, id int) ([]weka.Drive, error) {
	return f.drives[id], nil
}

func (f *fakeTenantWeka) RemoveDrive(_ context.Context, uuid string) error {
	f.removed = append(f.removed, uuid)
	for id, ds := range f.drives {
		for i := range ds {
			if ds[i].Uuid == uuid {
				f.drives[id] = append(ds[:i:i], ds[i+1:]...)
				break
			}
		}
	}
	return nil
}

func v2Cluster(name, image string, sharing bool) *weka.WekaCluster {
	c := &weka.WekaCluster{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: name, UID: types.UID(name + "-uid")},
		Spec:       weka.WekaClusterSpec{Image: image, Dynamic: &weka.WekaClusterTemplate{}},
	}
	if sharing {
		c.Spec.Dynamic.ContainerCapacity = 1000
	}
	return c
}

func v2DriveContainer(cluster *weka.WekaCluster, id int) *weka.WekaContainer {
	return &weka.WekaContainer{
		ObjectMeta: metav1.ObjectMeta{
			Name: "drive-" + cluster.Name, Namespace: cluster.Namespace,
			Labels:          map[string]string{domain.WekaLabelMode: weka.WekaContainerModeDrive},
			OwnerReferences: []metav1.OwnerReference{{Kind: "WekaCluster", Name: cluster.Name, UID: cluster.UID, APIVersion: "weka.weka.io/v1alpha1"}},
		},
		Spec: weka.WekaContainerSpec{Mode: weka.WekaContainerModeDrive, NodeAffinity: v2TestNode, ContainerCapacity: 1000, Image: v1Image},
		Status: weka.WekaContainerStatus{
			ClusterContainerID: &id,
			LastAppliedImage:   v1Image,
			Allocations: &weka.ContainerAllocations{VirtualDrives: []weka.VirtualDrive{
				{VirtualUUID: "vid-" + cluster.Name, PhysicalUUID: "u1", Serial: "S1", CapacityGiB: 100},
			}},
		},
	}
}

func v2Proxy(image string) *weka.WekaContainer {
	return &weka.WekaContainer{
		ObjectMeta: metav1.ObjectMeta{Name: v2TestProxy, Namespace: v2TestNamespace, UID: "proxy-uid",
			Labels: map[string]string{domain.WekaLabelMode: weka.WekaContainerModeSSDProxy}},
		Spec:   weka.WekaContainerSpec{Mode: weka.WekaContainerModeSSDProxy, NodeAffinity: v2TestNode, Image: image},
		Status: weka.WekaContainerStatus{LastAppliedImage: image, Status: weka.Running, InternalStatus: ssdProxyReadyInternalStatus},
	}
}

func v2Node() *corev1.Node {
	return &corev1.Node{ObjectMeta: metav1.ObjectMeta{
		Name:   v2TestNode,
		Labels: map[string]string{corev1.LabelHostname: v2TestNode},
		Annotations: map[string]string{
			consts.AnnotationSharedDrives: `[{"physical_uuid":"u1","serial":"S1","capacity_gib":100,"type":"TLC"},{"physical_uuid":"u2","serial":"S2","capacity_gib":100,"type":"TLC"}]`,
		},
	}}
}

type v2Harness struct {
	op    *MigrateToSsdProxyV2Operation
	c     client.Client
	weka  map[string]*fakeTenantWeka
	owner *weka.WekaManualOperation
}

// newV2Harness builds an operation over one node, with every live-cluster seam answering healthy.
func newV2Harness(t *testing.T, objs ...client.Object) *v2Harness {
	t.Helper()
	withOperatorNamespace(t, v2TestNamespace)
	seedSsdProxyFlags(t)
	scheme := runtime.NewScheme()
	if err := weka.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	owner := &weka.WekaManualOperation{ObjectMeta: metav1.ObjectMeta{Name: "v2", Namespace: v2TestNamespace, UID: "op-uid"}}
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&corev1.Node{}, &weka.WekaContainer{}).
		WithObjects(append(objs, owner)...).Build()

	var proxies []weka.WekaContainer
	for _, o := range objs {
		if wc, ok := o.(*weka.WekaContainer); ok && wc.Spec.Mode == weka.WekaContainerModeSSDProxy {
			proxies = append(proxies, *wc)
		}
	}

	h := &v2Harness{c: c, weka: map[string]*fakeTenantWeka{}, owner: owner}
	allowed := func(context.Context, ctrl.Manager, exec.ExecService, weka.NodeName, *weka.WekaContainer) ([]ClusterVerdict, error) {
		return []ClusterVerdict{{Name: "any", Allowed: true}}, nil
	}
	h.op = &MigrateToSsdProxyV2Operation{
		Campaign: Campaign{
			mgr:              &rotateSsdProxyTestManager{reader: c},
			ownerRef:         owner,
			recorder:         events.NewFakeRecorder(50),
			progressCallback: func(context.Context) error { return nil },
			failureCallback:  func(context.Context) error { return nil },
		},
		client:      c,
		kubeService: &fakeSsdProxyKubeService{containers: proxies},
		payload:     &weka.MigrateToSsdProxyV2Payload{},
		wekaFor: func(_ context.Context, cluster *weka.WekaCluster) (services.WekaService, services.WekaStatusResponse, error) {
			return h.tenant(cluster.Name), services.WekaStatusResponse{StripeWidth: 1, Capacity: services.WekaStatusCapacity{UnprovisionedBytes: 100 * gibBytes}}, nil
		},
		proxyGate:      allowed,
		proxyRecovered: allowed,
		dependents: func(context.Context, ctrl.Manager, weka.NodeName, *weka.WekaContainer) (map[types.UID]*weka.WekaCluster, error) {
			return nil, nil
		},
	}
	return h
}

func (h *v2Harness) tenant(cluster string) *fakeTenantWeka {
	if h.weka[cluster] == nil {
		h.weka[cluster] = &fakeTenantWeka{phase: "DRIVE_PHASE", status: map[int]string{}, drives: map[int][]weka.Drive{}}
	}
	return h.weka[cluster]
}

// cycle runs Plan then AdvanceOne once, like one reconcile, and requires the engine to requeue.
func (h *v2Harness) cycle(t *testing.T) error {
	t.Helper()
	if err := h.op.Plan(context.Background()); err != nil {
		return err
	}
	return h.op.AdvanceOne(context.Background())
}

func requireWait(t *testing.T, err error) {
	t.Helper()
	var we *lifecycle.WaitError
	if !errors.As(err, &we) {
		t.Fatalf("expected a WaitError, got %T: %v", err, err)
	}
}

func inFlight(subPhase string, withTenant bool) MigrateToSsdProxyV2Result {
	node := MigrateToSsdProxyV2NodeState{
		Node: v2TestNode, ProxyName: v2TestProxy, SubPhase: subPhase, Serials: []string{"S1", "S2"},
		CampaignItem: CampaignItem{Phase: CampaignPhaseInFlight},
	}
	if withTenant {
		node.Tenants = []SsdProxyV2Tenant{{ClusterNamespace: "tenant", ClusterName: "tenant", Container: "drive-tenant", ContainerID: 1}}
	}
	return MigrateToSsdProxyV2Result{Nodes: []MigrateToSsdProxyV2NodeState{node}}
}

func persistedOwner(r MigrateToSsdProxyV2Result) *weka.WekaManualOperation {
	return &weka.WekaManualOperation{Status: weka.WekaManualOperationStatus{Result: (&MigrateToSsdProxyV2Operation{results: r}).GetJsonResult()}}
}

func (h *v2Harness) node() *MigrateToSsdProxyV2NodeState {
	return &h.op.results.Nodes[0]
}

func TestMigrateToSsdProxyV2_GateSkipsNodesAlreadyOnV2(t *testing.T) {
	h := newV2Harness(t, v2Proxy(v2Image))

	requireWait(t, h.cycle(t))
	if got := h.node().Phase; got != CampaignPhaseSkipped {
		t.Fatalf("phase = %q, want Skipped", got)
	}
	if h.op.results.Done != 1 {
		t.Errorf("done = %d, want 1", h.op.results.Done)
	}
}

// A node mid-migration already lost its proxy, so a v1 override must not fail the campaign under it.
func TestMigrateToSsdProxyV2_PlanParksOnAV1OverrideWhileANodeIsInFlight(t *testing.T) {
	h := newV2Harness(t, v2Proxy(v1Image))
	failed := 0
	h.op.failureCallback = func(context.Context) error { failed++; return nil }
	h.op.ownerRef = &weka.WekaManualOperation{Status: weka.WekaManualOperationStatus{Result: (&MigrateToSsdProxyV2Operation{results: MigrateToSsdProxyV2Result{
		Nodes: []MigrateToSsdProxyV2NodeState{{Node: "node-b", SubPhase: SsdProxyV2SubPhaseSigning, CampaignItem: CampaignItem{Phase: CampaignPhaseInFlight}}},
	}}).GetJsonResult()}}
	prev := config.Config.DriveSharing.SsdProxyImageOverride
	config.Config.DriveSharing.SsdProxyImageOverride = v1Image
	t.Cleanup(func() { config.Config.DriveSharing.SsdProxyImageOverride = prev })

	requireWait(t, h.op.Plan(context.Background()))
	if failed != 0 || !strings.Contains(h.op.results.Err, "node-b is mid-migration") {
		t.Fatalf("failed = %d, err = %q; want a park naming the in-flight node", failed, h.op.results.Err)
	}
}

func TestMigrateToSsdProxyV2_PlanFailsWhenTheProxyImageOverrideIsNotV2(t *testing.T) {
	h := newV2Harness(t, v2Proxy(v1Image))
	failed := 0
	h.op.failureCallback = func(context.Context) error { failed++; return nil }
	prev := config.Config.DriveSharing.SsdProxyImageOverride
	config.Config.DriveSharing.SsdProxyImageOverride = v1Image
	t.Cleanup(func() { config.Config.DriveSharing.SsdProxyImageOverride = prev })

	requireWait(t, h.op.Plan(context.Background()))
	if failed != 1 || !strings.Contains(h.op.results.Err, "no ssdproxy v2") {
		t.Fatalf("failed = %d, err = %q; want a terminal failure naming the missing v2", failed, h.op.results.Err)
	}
}

// A node with no tenant left is only reset and re-signed: nothing would recreate its proxy, and
// nothing needs deactivating or bringing back.
func TestMigrateToSsdProxyV2_NodeWithNoTenantIsResetAndResigned(t *testing.T) {
	h := newV2Harness(t, v2Proxy(v1Image), v2Node())
	ctx := context.Background()

	requireWait(t, h.cycle(t))
	if got := h.node(); got.Phase != CampaignPhaseInFlight || got.SubPhase != SsdProxyV2SubPhaseResetting || len(got.Serials) != 2 {
		t.Fatalf("phase = %q/%q serials %v (%s), want InFlight/Resetting with both serials", got.Phase, got.SubPhase, got.Serials, got.Reason)
	}
	requireWait(t, h.op.AdvanceOne(ctx)) // strips the annotation, deletes the proxy
	err := h.c.Get(ctx, client.ObjectKey{Namespace: v2TestNamespace, Name: v2TestProxy}, &weka.WekaContainer{})
	if !apierrors.IsNotFound(err) {
		t.Fatalf("get ssdproxy: %v, want it deleted", err)
	}
	requireWait(t, h.op.AdvanceOne(ctx))
	if got := h.node().SubPhase; got != SsdProxyV2SubPhaseSigning {
		t.Fatalf("sub-phase = %q, want Signing", got)
	}

	h.node().ChildSignState = ChildSignState{SignOp: "v2-sign-node-a", SignDone: true}
	resigned := &corev1.Node{}
	_ = h.c.Get(ctx, client.ObjectKey{Name: v2TestNode}, resigned)
	resigned.Annotations[consts.AnnotationSharedDrives] = v2Node().Annotations[consts.AnnotationSharedDrives]
	if err := h.c.Update(ctx, resigned); err != nil {
		t.Fatal(err)
	}
	requireWait(t, h.op.AdvanceOne(ctx))
	if got := h.node(); got.Phase != CampaignPhaseDone || got.SubPhase != "" {
		t.Fatalf("phase = %q/%q (%s), want Done straight after the re-sign", got.Phase, got.SubPhase, got.Reason)
	}
	if h.op.results.Done != 1 {
		t.Errorf("done = %d, want 1", h.op.results.Done)
	}
}

// A tenant whose drive container is momentarily gone can still hold virtual drives on the proxy.
func TestMigrateToSsdProxyV2_NodeWithNoDriveContainerParksWhileAClusterStillDependsOnTheProxy(t *testing.T) {
	h := newV2Harness(t, v2Proxy(v1Image), v2Node())
	tenant := v2Cluster("tenant", v2Image, true)
	h.op.dependents = func(context.Context, ctrl.Manager, weka.NodeName, *weka.WekaContainer) (map[types.UID]*weka.WekaCluster, error) {
		return map[types.UID]*weka.WekaCluster{tenant.UID: tenant}, nil
	}

	requireWait(t, h.cycle(t))
	if got := h.node(); got.Phase == CampaignPhaseInFlight || !strings.Contains(got.Reason, "tenant/tenant") {
		t.Fatalf("phase = %q/%q (%s), want parked naming the dependent cluster", got.Phase, got.SubPhase, got.Reason)
	}

	h.op.dependents = func(context.Context, ctrl.Manager, weka.NodeName, *weka.WekaContainer) (map[types.UID]*weka.WekaCluster, error) {
		return nil, errors.New("node agent unreachable")
	}
	requireWait(t, h.cycle(t))
	if got := h.node(); got.Phase == CampaignPhaseInFlight || !strings.Contains(got.Reason, "node agent unreachable") {
		t.Fatalf("phase = %q/%q (%s), want parked on the discovery error", got.Phase, got.SubPhase, got.Reason)
	}
}

func TestMigrateToSsdProxyV2_NodeWithTenantsParksWhileAnotherClusterDependsOnTheProxy(t *testing.T) {
	tenant := v2Cluster("tenant", v2Image, true)
	other := v2Cluster("other", v2Image, true)
	h := newV2Harness(t, v2Proxy(v1Image), v2Node(), tenant, other, v2DriveContainer(tenant, 1))
	h.op.dependents = func(context.Context, ctrl.Manager, weka.NodeName, *weka.WekaContainer) (map[types.UID]*weka.WekaCluster, error) {
		return map[types.UID]*weka.WekaCluster{tenant.UID: tenant, other.UID: other}, nil
	}

	requireWait(t, h.cycle(t))
	if got := h.node(); got.Phase == CampaignPhaseInFlight || !strings.Contains(got.Reason, "other/other") || strings.Contains(got.Reason, "tenant/tenant") {
		t.Fatalf("phase = %q/%q (%s), want parked naming only the cluster without a drive container", got.Phase, got.SubPhase, got.Reason)
	}
}

func TestChildSignOpSelectsTheNodeByItsHostnameLabel(t *testing.T) {
	node := v2Node()
	node.Labels[corev1.LabelHostname] = "host-a"
	h := newV2Harness(t, node)
	ctx := context.Background()

	res := advanceChildSignOp(ctx, &childSignRequest{Client: h.c, Owner: h.owner, Key: "k", Node: v2TestNode, Serials: []string{"S9"}}, &ChildSignState{})
	if res.Err != nil {
		t.Fatal(res.Err)
	}
	child := &weka.WekaManualOperation{}
	if err := h.c.Get(ctx, client.ObjectKey{Namespace: v2TestNamespace, Name: "v2-sign-k"}, child); err != nil {
		t.Fatal(err)
	}
	if got := child.Spec.Payload.SignDrives.NodeSelector[corev1.LabelHostname]; got != "host-a" {
		t.Errorf("nodeSelector hostname = %q, want the node's hostname label", got)
	}
}

func TestChildSignOpInheritsTheParentsSchedulingAndPull(t *testing.T) {
	h := newV2Harness(t, v2Node())
	secret := "pull-secret"
	h.owner.Spec.Tolerations = []corev1.Toleration{{Key: "dedicated", Operator: corev1.TolerationOpExists}}
	h.owner.Spec.ImagePullSecret = &secret
	h.owner.Spec.ServiceAccountName = "sa"

	child := buildChildSignOp(&childSignRequest{Owner: h.owner, Serials: []string{"S9"}}, "host-a", v2TestNamespace, "c")
	if len(child.Spec.Tolerations) != 1 || child.Spec.ImagePullSecret == nil || *child.Spec.ImagePullSecret != secret || child.Spec.ServiceAccountName != "sa" {
		t.Errorf("child spec = %+v, want the parent's tolerations, imagePullSecret and serviceAccountName", child.Spec)
	}
}

// A drive listed without a physical UUID was never signed, so there is nothing of it to re-sign.
func TestMigrateToSsdProxyV2_GateRecordsOnlySignedDrives(t *testing.T) {
	node := v2Node()
	node.Annotations[consts.AnnotationSharedDrives] = `[{"physical_uuid":"u1","serial":"S1","capacity_gib":100,"type":"TLC"},{"serial":"S2","capacity_gib":100,"type":"TLC"}]`
	h := newV2Harness(t, v2Proxy(v1Image), node)
	requireWait(t, h.cycle(t))
	if got := h.node().Serials; len(got) != 1 || got[0] != "S1" {
		t.Fatalf("serials = %v, want only the signed S1", got)
	}
}

// A blocked drive stays out of allocation, so it stays out of the re-sign too.
func TestMigrateToSsdProxyV2_GateLeavesBlockedDrivesOutOfTheResign(t *testing.T) {
	for annotation, value := range map[string]string{
		consts.AnnotationBlockedDrives:              `["S2"]`,
		consts.AnnotationBlockedDrivesPhysicalUuids: `["u2"]`,
	} {
		node := v2Node()
		node.Annotations[annotation] = value
		h := newV2Harness(t, v2Proxy(v1Image), node)
		requireWait(t, h.cycle(t))
		if got := h.node().Serials; len(got) != 1 || got[0] != "S1" {
			t.Fatalf("%s: serials = %v, want only the unblocked S1", annotation, got)
		}
	}
}

// A node with nothing signed has nothing to migrate; parking it would hold every node after it.
func TestMigrateToSsdProxyV2_GateSkipsANodeWithNoSignedDrives(t *testing.T) {
	node := v2Node()
	node.Annotations[consts.AnnotationSharedDrives] = `[{"serial":"S2","capacity_gib":100,"type":"TLC"}]`
	h := newV2Harness(t, v2Proxy(v1Image), node)

	requireWait(t, h.cycle(t))
	if got := h.node(); got.Phase != CampaignPhaseSkipped || got.Reason != "no signed drives to migrate" {
		t.Fatalf("phase = %q, reason = %q; want Skipped with no signed drives", got.Phase, got.Reason)
	}
	if err := h.cycle(t); err != nil {
		t.Fatalf("second cycle: %v, want the campaign done with the node still Skipped", err)
	}
	if got := h.node().Phase; got != CampaignPhaseSkipped {
		t.Fatalf("phase = %q after a re-plan, want still Skipped", got)
	}
}

// Skipping would leave the tenant's proxy on v1, and the cluster upgrade holds on it forever.
func TestMigrateToSsdProxyV2_GateParksANodeWithTenantsButNoSignedDrives(t *testing.T) {
	tenant := v2Cluster("tenant", v2Image, true)
	node := v2Node()
	node.Annotations[consts.AnnotationSharedDrives] = `[{"serial":"S2","capacity_gib":100,"type":"TLC"}]`
	h := newV2Harness(t, v2Proxy(v1Image), node, tenant, v2DriveContainer(tenant, 1))

	requireWait(t, h.cycle(t))
	if got := h.node(); got.Phase != CampaignPhasePending || !strings.Contains(got.Reason, "re-sign the node") {
		t.Fatalf("phase = %q, reason = %q; want Pending asking for a re-sign", got.Phase, got.Reason)
	}
}

// The selector matches the node, but its proxy is gone mid-migration; the campaign must go on, even
// with another proxy campaign running (the exclusion only stops a new node from starting).
func TestMigrateToSsdProxyV2_PlanKeepsAnInFlightNodeWhoseProxyIsGone(t *testing.T) {
	running := &weka.WekaManualOperation{
		ObjectMeta: metav1.ObjectMeta{Name: "other", Namespace: v2TestNamespace, UID: "other-uid"},
		Spec:       weka.WekaManualOperationSpec{Action: weka.WekaManualOperationActionRotateSsdProxy},
	}
	h := newV2Harness(t, v2Node(), running)
	h.op.payload.NodeSelector = map[string]string{corev1.LabelHostname: v2TestNode}
	h.op.ownerRef = persistedOwner(inFlight(SsdProxyV2SubPhaseResetting, false))

	requireWait(t, h.cycle(t))
	if got := h.node().SubPhase; got != SsdProxyV2SubPhaseSigning {
		t.Fatalf("sub-phase = %q (err %q), want Signing", got, h.op.results.Err)
	}
}

func TestMigrateToSsdProxyV2_GateWaitsOnV1DriveSharingClustersOnly(t *testing.T) {
	tenant := v2Cluster("tenant", v2Image, true)
	fullDrives := v2Cluster("full", v1Image, false)
	h := newV2Harness(t, v2Proxy(v1Image), v2Node(), tenant, fullDrives, v2DriveContainer(tenant, 1))

	requireWait(t, h.cycle(t))
	if got := h.node(); got.Phase != CampaignPhaseInFlight {
		t.Fatalf("phase = %q (%s), want InFlight: a full-drives cluster on v1 must not block", got.Phase, got.Reason)
	}

	lagging := v2Cluster("lagging", v1Image, true)
	h = newV2Harness(t, v2Proxy(v1Image), v2Node(), tenant, lagging, v2DriveContainer(tenant, 1))
	requireWait(t, h.cycle(t))
	if got := h.node(); got.Phase != CampaignPhasePending || !strings.Contains(got.Reason, "lagging") {
		t.Fatalf("phase = %q, reason = %q; want Pending naming the v1 drive-sharing cluster", got.Phase, got.Reason)
	}

	// The next tenant to land on a node with none recreates its proxy on that tenant's image.
	h = newV2Harness(t, v2Proxy(v1Image), v2Node(), lagging)
	requireWait(t, h.cycle(t))
	if got := h.node(); got.Phase != CampaignPhasePending || !strings.Contains(got.Reason, "lagging") {
		t.Fatalf("phase = %q, reason = %q; want a node with no tenant to wait on the v1 drive-sharing cluster too", got.Phase, got.Reason)
	}
}

// Every drive container a cluster has on the node goes out at once, so the cluster's headroom must
// cover their sum, not each one alone.
func TestMigrateToSsdProxyV2_GateSumsHeadroomPerCluster(t *testing.T) {
	tenant := v2Cluster("tenant", v2Image, true)
	second := v2DriveContainer(tenant, 2)
	second.Name = "drive-tenant-2"
	h := newV2Harness(t, v2Proxy(v1Image), v2Node(), tenant, v2DriveContainer(tenant, 1), second)
	status := services.WekaStatusResponse{StripeWidth: 1, Capacity: services.WekaStatusCapacity{UnprovisionedBytes: 100 * gibBytes}}
	each := rawBytesFromUsable(100*gibBytes, &status) * 2 / 3
	h.tenant("tenant").drives[1] = []weka.Drive{{Uuid: "d1", SizeBytes: each}}
	h.tenant("tenant").drives[2] = []weka.Drive{{Uuid: "d2", SizeBytes: each}}

	requireWait(t, h.cycle(t))
	if got := h.node(); got.Phase != CampaignPhasePending || !strings.Contains(got.Reason, "not enough headroom") {
		t.Fatalf("phase = %q, reason = %q; want Pending on the summed headroom", got.Phase, got.Reason)
	}
}

// flagsFailingManager fails every feature-flag lookup of an uncached image with a non-wait error.
type flagsFailingManager struct {
	rotateSsdProxyTestManager
}

func (m *flagsFailingManager) GetClient() client.Client {
	return interceptor.NewClient(fake.NewClientBuilder().Build(), interceptor.Funcs{
		Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
			return errors.New("api unavailable")
		},
	})
}

func (m *flagsFailingManager) GetScheme() *runtime.Scheme { return runtime.NewScheme() }

// flagsWaitingManager answers every feature-flag lookup of an uncached image with a wait.
type flagsWaitingManager struct {
	flagsFailingManager
}

func (m *flagsWaitingManager) GetClient() client.Client {
	return interceptor.NewClient(fake.NewClientBuilder().Build(), interceptor.Funcs{
		Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
			return lifecycle.NewWaitError(errors.New("ad-hoc container still running"))
		},
	})
}

// withNodeBPending adds a second, Pending node-b behind node-a in flight at Resetting.
func withNodeBPending(t *testing.T, proxyB *weka.WekaContainer, objs ...client.Object) *v2Harness {
	t.Helper()
	proxyB.Name, proxyB.UID, proxyB.Spec.NodeAffinity = "ssdproxy-node-b", "proxy-b-uid", "node-b"
	nodeB := v2Node()
	nodeB.Name, nodeB.Labels = "node-b", map[string]string{corev1.LabelHostname: "node-b", "pool": "b"}
	h := newV2Harness(t, append(objs, v2Node(), nodeB, proxyB)...)
	h.op.ownerRef = persistedOwner(inFlight(SsdProxyV2SubPhaseResetting, false))
	return h
}

func requireInFlightNodeAdvancedPastNodeB(t *testing.T, h *v2Harness) {
	t.Helper()
	requireWait(t, h.cycle(t))
	if got := h.node(); got.Node != v2TestNode || got.SubPhase != SsdProxyV2SubPhaseSigning {
		t.Fatalf("node %s sub-phase = %q (reason %q, err %q), want the in-flight node on to Signing", got.Node, got.SubPhase, got.Reason, h.op.results.Err)
	}
	if got := h.op.results.Nodes[1]; got.Node != "node-b" || got.Phase != CampaignPhasePending {
		t.Fatalf("node %s phase = %q, want node-b kept Pending", got.Node, got.Phase)
	}
}

func TestMigrateToSsdProxyV2_AnUnreadableProxyDoesNotStopAnInFlightNode(t *testing.T) {
	for name, mgr := range map[string]func(client.Reader) ctrl.Manager{
		"failing": func(r client.Reader) ctrl.Manager { return &flagsFailingManager{rotateSsdProxyTestManager{reader: r}} },
		"waiting": func(r client.Reader) ctrl.Manager {
			return &flagsWaitingManager{flagsFailingManager{rotateSsdProxyTestManager{reader: r}}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := withNodeBPending(t, v2Proxy("weka:unreadable"))
			h.op.mgr = mgr(h.c)
			requireInFlightNodeAdvancedPastNodeB(t, h)
		})
	}
}

// The policy guard runs only for the node in flight or at the gate; one selecting a node still
// Pending behind it must not stop it.
func TestMigrateToSsdProxyV2_ASignPolicyOnAPendingNodeDoesNotStopAnInFlightNode(t *testing.T) {
	policy := &weka.WekaPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "sign-policy", Namespace: v2TestNamespace},
		Spec: weka.WekaPolicySpec{
			Type: weka.WekaPolicyTypeSignDrives,
			Payload: weka.PolicyPayload{SignDrives: &weka.SignDrivesPayload{
				Type: "all-not-root", Shared: true, NodeSelector: map[string]string{"pool": "b"},
			}},
		},
	}
	requireInFlightNodeAdvancedPastNodeB(t, withNodeBPending(t, v2Proxy(v1Image), policy))
}

func TestMigrateToSsdProxyV2_GateWaitsForTheDrivePhase(t *testing.T) {
	tenant := v2Cluster("tenant", v2Image, true)
	h := newV2Harness(t, v2Proxy(v1Image), v2Node(), tenant, v2DriveContainer(tenant, 1))
	h.tenant("tenant").phase = "NONE"

	requireWait(t, h.cycle(t))
	if got := h.node(); got.Phase != CampaignPhasePending || !strings.Contains(got.Reason, "drive upgrade phase") {
		t.Fatalf("phase = %q, reason = %q; want Pending on the closed drive phase", got.Phase, got.Reason)
	}

	h.tenant("tenant").phase = "DRIVE_PHASE"
	requireWait(t, h.cycle(t))
	if got := h.node(); got.Phase != CampaignPhaseInFlight || got.SubPhase != SsdProxyV2SubPhaseDeactivating {
		t.Fatalf("phase = %q/%q, want InFlight/Deactivating", got.Phase, got.SubPhase)
	}
	if len(h.node().Serials) != 2 || len(h.node().Tenants) != 1 {
		t.Errorf("recorded serials %v, tenants %v", h.node().Serials, h.node().Tenants)
	}
}

func TestMigrateToSsdProxyV2_DeactivatesEveryTenantBeforeResetting(t *testing.T) {
	a, b := v2Cluster("a", v2Image, true), v2Cluster("b", v2Image, true)
	h := newV2Harness(t, v2Proxy(v1Image), v2Node(), a, b, v2DriveContainer(a, 1), v2DriveContainer(b, 2))

	requireWait(t, h.cycle(t)) // gate
	requireWait(t, h.cycle(t)) // deactivate both
	if len(h.tenant("a").deactivated) != 1 || len(h.tenant("b").deactivated) != 1 {
		t.Fatalf("deactivated a=%v b=%v, want both", h.tenant("a").deactivated, h.tenant("b").deactivated)
	}

	h.tenant("a").status[1] = wekaContainerStatusInactive
	requireWait(t, h.cycle(t))
	if got := h.node().SubPhase; got != SsdProxyV2SubPhaseDeactivating {
		t.Fatalf("sub-phase = %q with tenant b still deactivating, want Deactivating", got)
	}

	h.tenant("b").status[2] = wekaContainerStatusInactive
	requireWait(t, h.cycle(t))
	if got := h.node().SubPhase; got != SsdProxyV2SubPhaseResetting {
		t.Fatalf("sub-phase = %q, want Resetting", got)
	}
}

// Resetting must strip the annotation before it clears the allocations, clear them before it removes
// the drives, and remove the drives before it deletes the proxy.
func TestMigrateToSsdProxyV2_ResettingKeepsItsOrder(t *testing.T) {
	tenant := v2Cluster("tenant", v2Image, true)
	node := v2Node()
	node.Annotations[consts.AnnotationSharedDrives] = `[{"physical_uuid":"u1","serial":"S1","capacity_gib":100,"type":"TLC"},{"serial":"S3","capacity_gib":100,"type":"TLC"}]`
	h := newV2Harness(t, v2Proxy(v1Image), node, tenant, v2DriveContainer(tenant, 1))
	h.tenant("tenant").drives[1] = []weka.Drive{{Uuid: "d1"}}
	h.op.results = inFlight(SsdProxyV2SubPhaseResetting, true)
	ctx := context.Background()

	var cleared, proxyDeleted bool
	h.op.client = interceptor.NewClient(h.c.(client.WithWatch), interceptor.Funcs{
		SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
			if _, ok := obj.(*weka.WekaContainer); ok {
				node := &corev1.Node{}
				_ = c.Get(ctx, client.ObjectKey{Name: v2TestNode}, node)
				if got := node.Annotations[consts.AnnotationSharedDrives]; got != "[]" {
					t.Errorf("virtual drives cleared while the shared drives are still %s, want every entry stripped, signed or not", got)
				}
				cleared = true
			}
			return c.SubResource(sub).Patch(ctx, obj, patch, opts...)
		},
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if !cleared || len(h.tenant("tenant").drives[1]) != 0 {
				t.Errorf("ssdproxy deleted before the allocations were cleared (%v) and the drives removed (%v)", cleared, h.tenant("tenant").drives[1])
			}
			proxyDeleted = true
			return c.Delete(ctx, obj, opts...)
		},
	})

	requireWait(t, h.op.AdvanceOne(ctx))
	if !cleared || !proxyDeleted || len(h.tenant("tenant").removed) != 1 {
		t.Fatalf("cleared = %v, proxy deleted = %v, removed = %v; want all done in one pass", cleared, proxyDeleted, h.tenant("tenant").removed)
	}
	requireWait(t, h.op.AdvanceOne(ctx)) // the fake client deletes the proxy at once
	if got := h.node().SubPhase; got != SsdProxyV2SubPhaseSigning {
		t.Fatalf("sub-phase = %q, want Signing", got)
	}
}

// A cache that still shows the shared drives after they were stripped must hold the allocations.
func TestMigrateToSsdProxyV2_ResettingWaitsForTheCacheToDropTheSharedDrives(t *testing.T) {
	tenant := v2Cluster("tenant", v2Image, true)
	node := v2Node()
	stale := `[{"physical_uuid":"u1","serial":"S1","capacity_gib":100,"type":"TLC"}]`
	node.Annotations[consts.AnnotationSharedDrives] = stale
	dc := v2DriveContainer(tenant, 1)
	dc.Status.Allocations = &weka.ContainerAllocations{VirtualDrives: []weka.VirtualDrive{{VirtualUUID: "v1"}}}
	h := newV2Harness(t, v2Proxy(v1Image), node, tenant, dc)
	h.op.results = inFlight(SsdProxyV2SubPhaseResetting, true)
	ctx := context.Background()

	h.op.client = interceptor.NewClient(h.c.(client.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if err := c.Get(ctx, key, obj, opts...); err != nil {
				return err
			}
			if n, ok := obj.(*corev1.Node); ok {
				n.Annotations[consts.AnnotationSharedDrives] = stale
			}
			return nil
		},
	})

	requireWait(t, h.op.AdvanceOne(ctx))
	got := &weka.WekaContainer{}
	if err := h.c.Get(ctx, client.ObjectKeyFromObject(dc), got); err != nil {
		t.Fatal(err)
	}
	if got.Status.Allocations == nil || len(got.Status.Allocations.VirtualDrives) != 1 {
		t.Errorf("virtual drives = %+v, want them kept while the cache still shows the shared drives", got.Status.Allocations)
	}
}

func TestMigrateToSsdProxyV2_SigningDoesNotRecreateTheSignOnceTheDrivesAreBack(t *testing.T) {
	tenant := v2Cluster("tenant", v2Image, true)
	h := newV2Harness(t, v2Node(), tenant, v2DriveContainer(tenant, 1))
	h.op.results = inFlight(SsdProxyV2SubPhaseSigning, true)
	h.op.results.Nodes[0].ChildSignState = ChildSignState{SignOp: "v2-sign-node-a", SignDone: true}

	requireWait(t, h.op.AdvanceOne(context.Background()))
	if got := h.node().SubPhase; got != SsdProxyV2SubPhaseUpgrading {
		t.Fatalf("sub-phase = %q, want Upgrading", got)
	}
	var ops weka.WekaManualOperationList
	_ = h.c.List(context.Background(), &ops)
	if len(ops.Items) != 1 {
		t.Fatalf("%d manual operations exist, want only the campaign itself", len(ops.Items))
	}
}

func TestMigrateToSsdProxyV2_DoesNotActivateWhileThePodRunsTheOldImage(t *testing.T) {
	const clusterImage = "weka:5.1.51"
	tenant := v2Cluster("tenant", clusterImage, true)
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "drive-tenant", Namespace: "tenant"},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: consts.WekaContainerName, Image: v1Image}}},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning},
	}
	h := newV2Harness(t, v2Node(), tenant, v2DriveContainer(tenant, 1), pod)
	if err := services.SetFeatureFlags(context.Background(), clusterImage, &domain.FeatureFlags{SsdProxyVidLabelAdd: true}); err != nil {
		t.Fatal(err)
	}
	h.tenant("tenant").status[1] = wekaContainerStatusInactive
	h.op.results = inFlight(SsdProxyV2SubPhaseUpgrading, true)
	ctx := context.Background()

	requireWait(t, h.op.AdvanceOne(ctx))
	container := &weka.WekaContainer{}
	_ = h.c.Get(ctx, client.ObjectKey{Namespace: "tenant", Name: "drive-tenant"}, container)
	if container.Spec.Image != clusterImage {
		t.Fatalf("spec.image = %q, want patched to its cluster's image", container.Spec.Image)
	}
	requireWait(t, h.op.AdvanceOne(ctx))
	if got := h.node().SubPhase; got != SsdProxyV2SubPhaseUpgrading || len(h.tenant("tenant").activated) != 0 {
		t.Fatalf("sub-phase = %q, activated = %v; want still Upgrading with no activate", got, h.tenant("tenant").activated)
	}

	pod.Spec.Containers[0].Image = clusterImage
	if err := h.c.Update(ctx, pod); err != nil {
		t.Fatal(err)
	}
	requireWait(t, h.op.AdvanceOne(ctx))
	requireWait(t, h.op.AdvanceOne(ctx))
	if len(h.tenant("tenant").activated) != 1 {
		t.Fatalf("activated = %v, want one activate once the pod runs the cluster's image", h.tenant("tenant").activated)
	}
}

// spec.image may change after the gate; patching a v1 image onto the node's v2 proxy would break the container.
func TestMigrateToSsdProxyV2_UpgradingParksWhenTheClusterImageIsNoLongerV2(t *testing.T) {
	tenant := v2Cluster("tenant", v1Image, true)
	h := newV2Harness(t, v2Node(), tenant, v2DriveContainer(tenant, 1))
	h.op.results = inFlight(SsdProxyV2SubPhaseUpgrading, true)
	ctx := context.Background()

	requireWait(t, h.op.AdvanceOne(ctx))
	if got := h.node(); got.SubPhase != SsdProxyV2SubPhaseUpgrading || !strings.Contains(got.Reason, "spec.image "+v1Image+" is not ssdproxy v2") {
		t.Fatalf("sub-phase = %q, reason = %q; want a park naming the v1 image", got.SubPhase, got.Reason)
	}
	container := &weka.WekaContainer{}
	_ = h.c.Get(ctx, client.ObjectKey{Namespace: "tenant", Name: "drive-tenant"}, container)
	if container.Spec.Image != v1Image {
		t.Fatalf("spec.image = %q, want left unpatched", container.Spec.Image)
	}
}

// A restarted container can report DOWN while still INACTIVE in weka; only a known-active one skips
// the activate.
func TestMigrateToSsdProxyV2_ActivatesAContainerThatIsDown(t *testing.T) {
	tenant := v2Cluster("tenant", v2Image, true)
	h := newV2Harness(t, v2Node(), tenant, v2DriveContainer(tenant, 1))
	h.tenant("tenant").status[1] = "DOWN"
	h.op.results = inFlight(SsdProxyV2SubPhaseActivating, true)
	ctx := context.Background()

	requireWait(t, h.op.AdvanceOne(ctx))
	if got := h.node().SubPhase; got != SsdProxyV2SubPhaseActivating || len(h.tenant("tenant").activated) != 1 {
		t.Fatalf("sub-phase = %q, activated = %v; want one activate and still Activating", got, h.tenant("tenant").activated)
	}
	requireWait(t, h.op.AdvanceOne(ctx))
	if got := h.node().SubPhase; got != SsdProxyV2SubPhaseVerify || len(h.tenant("tenant").activated) != 1 {
		t.Fatalf("sub-phase = %q, activated = %v; want Verify once UP, with no second activate", got, h.tenant("tenant").activated)
	}
}

func TestProxyCampaignsExcludeEachOther(t *testing.T) {
	for _, other := range proxyCampaignActions {
		t.Run(string(other), func(t *testing.T) {
			running := &weka.WekaManualOperation{
				ObjectMeta: metav1.ObjectMeta{Name: "other", Namespace: v2TestNamespace, UID: "other-uid"},
				Spec:       weka.WekaManualOperationSpec{Action: other},
			}
			h := newV2Harness(t, v2Proxy(v1Image), running)
			requireWait(t, h.op.Plan(context.Background()))
			if !strings.Contains(h.op.results.Err, "only one may run") {
				t.Fatalf("err = %q, want the exclusion", h.op.results.Err)
			}
		})
	}
}

// The target is the container's current allocation, not the count recorded at the gate.
// Verify is the gate that lets the next node be disrupted: every check must hold, resumed from persisted state.
func TestMigrateToSsdProxyV2_VerifyCompletesOnlyWhenEverythingRecovered(t *testing.T) {
	notReady := v2Proxy(v2Image)
	notReady.Status.InternalStatus = "STARTING"
	refused := func(context.Context, ctrl.Manager, exec.ExecService, weka.NodeName, *weka.WekaContainer) ([]ClusterVerdict, error) {
		return []ClusterVerdict{{Name: "tenant", Reason: "rebuild in progress"}}, nil
	}
	for _, tc := range []struct {
		name       string
		proxy      *weka.WekaContainer
		driveState string
		recovered  func(context.Context, ctrl.Manager, exec.ExecService, weka.NodeName, *weka.WekaContainer) ([]ClusterVerdict, error)
		wantReason string
	}{
		{"proxy not recreated", nil, services.DriveStatusActive, nil, "recreated"},
		{"proxy not ready", notReady, services.DriveStatusActive, nil, "STARTING"},
		{"proxy on v1", v2Proxy(v1Image), services.DriveStatusActive, nil, "without ssdproxy v2"},
		{"tenant drive not active", v2Proxy(v2Image), services.DriveStatusPhasingIn, nil, "ACTIVE"},
		{"recovery refused", v2Proxy(v2Image), services.DriveStatusActive, refused, "rebuild in progress"},
		{"recovered", v2Proxy(v2Image), services.DriveStatusActive, nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tenant := v2Cluster("tenant", v2Image, true)
			container := v2DriveContainer(tenant, 1)
			container.Status.Allocations.VirtualDrives[0].CapacityGiB = 1000
			objs := []client.Object{v2Node(), tenant, container}
			if tc.proxy != nil {
				objs = append(objs, tc.proxy)
			}
			h := newV2Harness(t, objs...)
			h.op.ownerRef = persistedOwner(inFlight(SsdProxyV2SubPhaseVerify, true))
			h.tenant("tenant").drives[1] = []weka.Drive{{Uuid: "d1", Status: tc.driveState}}
			if tc.recovered != nil {
				h.op.proxyRecovered = tc.recovered
			}

			_ = h.cycle(t)
			got := h.node()
			if tc.wantReason == "" {
				if got.Phase != CampaignPhaseDone {
					t.Fatalf("phase = %q/%q (%s), want Done", got.Phase, got.SubPhase, got.Reason)
				}
				return
			}
			if got.Phase != CampaignPhaseInFlight || got.SubPhase != SsdProxyV2SubPhaseVerify || !strings.Contains(got.Reason, tc.wantReason) {
				t.Fatalf("phase = %q/%q (%s), want parked in Verify naming %q", got.Phase, got.SubPhase, got.Reason, tc.wantReason)
			}
		})
	}
}

func TestMigrateToSsdProxyV2_TenantRecoveredWantsEveryAllocatedDriveActive(t *testing.T) {
	tenant := v2Cluster("tenant", v2Image, true)
	container := v2DriveContainer(tenant, 1)
	for _, vid := range []string{"vid-2", "vid-3"} {
		container.Status.Allocations.VirtualDrives = append(container.Status.Allocations.VirtualDrives, weka.VirtualDrive{VirtualUUID: vid, CapacityGiB: 450})
	}
	h := newV2Harness(t, tenant, container)
	rec := &SsdProxyV2Tenant{ClusterNamespace: "tenant", ClusterName: "tenant", Container: "drive-tenant", ContainerID: 1}
	active := func(uuid string) weka.Drive { return weka.Drive{Uuid: uuid, Status: services.DriveStatusActive} }

	h.tenant("tenant").drives[1] = []weka.Drive{active("d1"), active("d2")}
	if reason, err := h.op.tenantRecovered(context.Background(), rec); err != nil || reason == "" {
		t.Fatalf("reason = %q, err = %v; want not recovered with 2 ACTIVE of 3 allocated", reason, err)
	}

	h.tenant("tenant").drives[1] = []weka.Drive{active("d1"), active("d2"), active("d3"), active("d4")}
	if reason, err := h.op.tenantRecovered(context.Background(), rec); err != nil || reason != "" {
		t.Fatalf("reason = %q, err = %v; want recovered with 4 ACTIVE over 3 allocated", reason, err)
	}

	h.tenant("tenant").drives[1][3].Status = services.DriveStatusPhasingIn
	if reason, err := h.op.tenantRecovered(context.Background(), rec); err != nil || reason == "" {
		t.Fatalf("reason = %q, err = %v; want not recovered with one of 4 listed drives not ACTIVE", reason, err)
	}
}

// A re-allocation short of the container's target capacity is not recovered, even with every drive ACTIVE.
func TestMigrateToSsdProxyV2_TenantRecoveredWantsTheTargetCapacity(t *testing.T) {
	tenant := v2Cluster("tenant", v2Image, true)
	h := newV2Harness(t, tenant, v2DriveContainer(tenant, 1))
	rec := &SsdProxyV2Tenant{ClusterNamespace: "tenant", ClusterName: "tenant", Container: "drive-tenant", ContainerID: 1}
	h.tenant("tenant").drives[1] = []weka.Drive{{Uuid: "d1", Status: services.DriveStatusActive}}
	if reason, err := h.op.tenantRecovered(context.Background(), rec); err != nil || reason == "" {
		t.Fatalf("reason = %q, err = %v; want not recovered with 100 of 1000 GiB allocated", reason, err)
	}
}

func TestMigrateToSsdProxyV2_ResettingWaitsForAPhasingOutDrive(t *testing.T) {
	tenant := v2Cluster("tenant", v2Image, true)
	h := newV2Harness(t, v2Proxy(v1Image), v2Node(), tenant, v2DriveContainer(tenant, 1))
	h.tenant("tenant").drives[1] = []weka.Drive{{Uuid: "d1", Status: services.DriveStatusPhasingOut}, {Uuid: "d2", Status: services.DriveStatusInactive}}
	h.op.results = inFlight(SsdProxyV2SubPhaseResetting, true)
	ctx := context.Background()

	requireWait(t, h.op.AdvanceOne(ctx))
	if removed := h.tenant("tenant").removed; len(removed) != 1 || removed[0] != "d2" {
		t.Fatalf("removed = %v, want only the settled drive d2", removed)
	}
	if err := h.c.Get(ctx, client.ObjectKey{Namespace: v2TestNamespace, Name: v2TestProxy}, &weka.WekaContainer{}); err != nil {
		t.Fatalf("ssdproxy gone while a drive is still phasing out: %v", err)
	}

	h.tenant("tenant").drives[1][0].Status = services.DriveStatusInactive
	requireWait(t, h.op.AdvanceOne(ctx))
	if removed := h.tenant("tenant").removed; len(removed) != 2 {
		t.Fatalf("removed = %v, want d1 removed once it settled", removed)
	}
}

func TestRotateSsdProxyRefusesVersionChange(t *testing.T) {
	withOperatorNamespace(t, v2TestNamespace)
	seedSsdProxyFlags(t)
	failed := 0
	op := &RotateSsdProxyOperation{
		Campaign: Campaign{
			mgr:              newPlanTestManager(t),
			ownerRef:         &weka.WekaManualOperation{},
			progressCallback: func(context.Context) error { return nil },
			failureCallback:  func(context.Context) error { failed++; return nil },
		},
		kubeService: &fakeSsdProxyKubeService{containers: []weka.WekaContainer{*v2Proxy(v1Image)}},
		payload:     &weka.RotateSsdProxyPayload{TargetImage: v2Image},
	}

	requireWait(t, op.Plan(context.Background()))
	if failed != 1 || !strings.Contains(op.results.Err, "migrate-to-ssdproxy-v2") {
		t.Fatalf("failed = %d, err = %q; want a terminal refusal pointing to migrate-to-ssdproxy-v2", failed, op.results.Err)
	}

	op.kubeService = &fakeSsdProxyKubeService{containers: []weka.WekaContainer{*v2Proxy(v2Image)}}
	op.payload.TargetImage = "weka:5.1.51"
	if err := services.SetFeatureFlags(context.Background(), "weka:5.1.51", &domain.FeatureFlags{SsdProxyVidLabelAdd: true}); err != nil {
		t.Fatal(err)
	}
	op.results = RotateSsdProxyResult{}
	op.ownerRef = &weka.WekaManualOperation{}
	if err := op.Plan(context.Background()); err != nil {
		t.Fatalf("v2 -> v2 Plan: %v", err)
	}

	op.kubeService = &fakeSsdProxyKubeService{containers: []weka.WekaContainer{*v2Proxy(v2Image)}}
	op.payload.TargetImage = v1Image
	op.results = RotateSsdProxyResult{}
	op.ownerRef = &weka.WekaManualOperation{}
	failed = 0
	requireWait(t, op.Plan(context.Background()))
	if failed != 1 || !strings.Contains(op.results.Err, "downgrading ssdproxy is unsupported") {
		t.Fatalf("failed = %d, err = %q; want a terminal refusal of v2 -> v1", failed, op.results.Err)
	}
}

// The refusal only stops a new node from starting; failing with a node in flight would strand it.
func TestRotateSsdProxyDoesNotRefuseAVersionChangeWhileANodeIsInFlight(t *testing.T) {
	withOperatorNamespace(t, v2TestNamespace)
	seedSsdProxyFlags(t)
	failed := 0
	op := &RotateSsdProxyOperation{
		Campaign: Campaign{
			mgr: newPlanTestManager(t),
			ownerRef: &weka.WekaManualOperation{Status: weka.WekaManualOperationStatus{Result: (&RotateSsdProxyOperation{results: RotateSsdProxyResult{
				TargetImage: v2Image,
				Nodes:       []RotateSsdProxyNodeState{{Node: v2TestNode, ProxyName: v2TestProxy, CampaignItem: CampaignItem{Phase: CampaignPhaseInFlight}}},
			}}).GetJsonResult()}},
			progressCallback: func(context.Context) error { return nil },
			failureCallback:  func(context.Context) error { failed++; return nil },
		},
		kubeService: &fakeSsdProxyKubeService{containers: []weka.WekaContainer{*v2Proxy(v1Image)}},
		payload:     &weka.RotateSsdProxyPayload{TargetImage: v2Image},
	}

	if err := op.Plan(context.Background()); err != nil || failed != 0 {
		t.Fatalf("Plan: %v, failed = %d; want no refusal while a node is in flight", err, failed)
	}
}

// An in-flight node whose proxy is gone is dropped by the merge, so the guards run before AdvanceOne can
// start a new node in the same reconcile: a newly targeted v1 node is refused, not rotated to v2.
func TestRotateSsdProxyRefusesVersionChangeWhenTheInFlightNodeIsDropped(t *testing.T) {
	withOperatorNamespace(t, v2TestNamespace)
	seedSsdProxyFlags(t)
	failed := 0
	op := &RotateSsdProxyOperation{
		Campaign: Campaign{
			mgr: newPlanTestManager(t),
			ownerRef: &weka.WekaManualOperation{Status: weka.WekaManualOperationStatus{Result: (&RotateSsdProxyOperation{results: RotateSsdProxyResult{
				TargetImage: v2Image,
				Nodes:       []RotateSsdProxyNodeState{{Node: "gone-node", ProxyName: "gone-proxy", CampaignItem: CampaignItem{Phase: CampaignPhaseInFlight}}},
			}}).GetJsonResult()}},
			progressCallback: func(context.Context) error { return nil },
			failureCallback:  func(context.Context) error { failed++; return nil },
		},
		kubeService: &fakeSsdProxyKubeService{containers: []weka.WekaContainer{*v2Proxy(v1Image)}},
		payload:     &weka.RotateSsdProxyPayload{TargetImage: v2Image},
	}

	requireWait(t, op.Plan(context.Background()))
	if failed != 1 || !strings.Contains(op.results.Err, "migrate-to-ssdproxy-v2") {
		t.Fatalf("failed = %d, err = %q; want a terminal refusal of the v1 node once the in-flight one is dropped", failed, op.results.Err)
	}
}

// An unreadable running image is an unknown version: only two known, different versions refuse.
// A running image whose flags cannot be read must not block rotating to a v1 image (the way off a
// broken proxy), but with a v2 target it could be a v1 node, so the plan waits on the error.
func TestRotateSsdProxyUnreadableRunningImage(t *testing.T) {
	withOperatorNamespace(t, v2TestNamespace)
	seedSsdProxyFlags(t)
	for _, tc := range []struct {
		target   string
		wantWait bool
	}{{v1Image, false}, {v2Image, true}} {
		failed := 0
		op := &RotateSsdProxyOperation{
			Campaign: Campaign{
				mgr:              &flagsFailingManager{rotateSsdProxyTestManager{reader: newFakeClient(t)}},
				ownerRef:         &weka.WekaManualOperation{},
				progressCallback: func(context.Context) error { return nil },
				failureCallback:  func(context.Context) error { failed++; return nil },
			},
			kubeService: &fakeSsdProxyKubeService{containers: []weka.WekaContainer{*v2Proxy("weka:unreadable")}},
			payload:     &weka.RotateSsdProxyPayload{TargetImage: tc.target},
		}
		err := op.Plan(context.Background())
		if failed != 0 || (err != nil) != tc.wantWait {
			t.Fatalf("target %s: Plan = %v, failed = %d; want wait = %v and no terminal failure", tc.target, err, failed, tc.wantWait)
		}
	}
}

// A proxy with no applied image comes up on its spec.image, so that image decides its version and
// the rotation is not blocked waiting for it.
func TestRotateSsdProxyJudgesAProxyThatHasNotStartedByItsSpecImage(t *testing.T) {
	withOperatorNamespace(t, v2TestNamespace)
	seedSsdProxyFlags(t)
	for _, tc := range []struct {
		spec, target string
		wantRefused  bool
	}{{v1Image, v1Image, false}, {v1Image, v2Image, true}, {v2Image, v2Image, false}} {
		failed := 0
		proxy := v2Proxy(tc.spec)
		proxy.Status.LastAppliedImage = ""
		op := &RotateSsdProxyOperation{
			Campaign: Campaign{
				mgr:              newPlanTestManager(t),
				ownerRef:         &weka.WekaManualOperation{},
				progressCallback: func(context.Context) error { return nil },
				failureCallback:  func(context.Context) error { failed++; return nil },
			},
			kubeService: &fakeSsdProxyKubeService{containers: []weka.WekaContainer{*proxy}},
			payload:     &weka.RotateSsdProxyPayload{TargetImage: tc.target},
		}
		_ = op.Plan(context.Background())
		if refused := strings.Contains(op.results.Err, "cannot move node"); refused != tc.wantRefused {
			t.Fatalf("spec %s, target %s: err = %q, failed = %d; want refused = %v", tc.spec, tc.target, op.results.Err, failed, tc.wantRefused)
		}
	}
}

func TestMigrateToSsdProxyV2_GateWaitsWhileADriveContainerIsBeingDeleted(t *testing.T) {
	tenant := v2Cluster("tenant", v2Image, true)
	deleting := v2DriveContainer(tenant, 1)
	now := metav1.Now()
	deleting.DeletionTimestamp = &now
	deleting.Finalizers = []string{"test"}
	h := newV2Harness(t, v2Proxy(v1Image), v2Node(), tenant, deleting)

	requireWait(t, h.cycle(t))
	if got := h.node(); got.Phase != CampaignPhasePending || !strings.Contains(got.Reason, "being deleted") {
		t.Fatalf("phase = %q, reason = %q; want Pending on the deleting drive container", got.Phase, got.Reason)
	}
}

// Unlike migrate-to-drive-sharing, a shared sign-drives policy parks the node too: it would re-sign
// the node's drives mid-migration.
func TestMigrateToSsdProxyV2_ParksANodeWhileAnySignPolicyMatchesIt(t *testing.T) {
	for _, shared := range []bool{false, true} {
		policy := &weka.WekaPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "sign-policy", Namespace: v2TestNamespace},
			Spec: weka.WekaPolicySpec{
				Type:    weka.WekaPolicyTypeSignDrives,
				Payload: weka.PolicyPayload{SignDrives: &weka.SignDrivesPayload{Type: "all-not-root", Shared: shared}},
			},
		}
		h := newV2Harness(t, v2Proxy(v1Image), v2Node(), policy)
		requireWait(t, h.cycle(t))
		if got := h.node(); got.Phase != CampaignPhasePending || !strings.Contains(got.Reason, "sign-policy") || !strings.Contains(got.Reason, "narrow") {
			t.Fatalf("shared=%v: phase = %q, reason = %q; want Pending naming the policy and how to clear it", shared, got.Phase, got.Reason)
		}

		h = newV2Harness(t, v2Proxy(v2Image), v2Node(), policy)
		requireWait(t, h.cycle(t))
		if got := h.node(); got.Phase != CampaignPhaseSkipped {
			t.Fatalf("shared=%v: phase = %q (%s), want a node already on v2 skipped regardless of the policy", shared, got.Phase, got.Reason)
		}

		h = newV2Harness(t, v2Node(), policy)
		h.op.results = inFlight(SsdProxyV2SubPhaseResetting, false)
		requireWait(t, h.op.AdvanceOne(context.Background()))
		if got := h.node(); got.SubPhase != SsdProxyV2SubPhaseResetting || !strings.Contains(got.Reason, "sign-policy") {
			t.Fatalf("shared=%v: sub-phase = %q, reason = %q; want the in-flight node parked on the policy", shared, got.SubPhase, got.Reason)
		}
	}
}
