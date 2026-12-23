package wekacluster

import (
	"bytes"
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/weka/go-steps-engine/lifecycle"
	"github.com/weka/go-steps-engine/throttling"
	weka "github.com/weka/weka-operator/pkg/weka-k8s-api/api/v1alpha1"
	"github.com/weka/weka-operator/pkg/weka-k8s-api/api/v1alpha1/condition"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	globalconfig "github.com/weka/weka-operator/internal/config"
	"github.com/weka/weka-operator/internal/controllers/allocator"
	"github.com/weka/weka-operator/internal/controllers/resources"
	"github.com/weka/weka-operator/internal/pkg/domain"
	"github.com/weka/weka-operator/internal/services"
	"github.com/weka/weka-operator/internal/services/discovery"
	"github.com/weka/weka-operator/internal/services/exec"
	"github.com/weka/weka-operator/pkg/util"
	"github.com/weka/weka-operator/pkg/util/podexec"
)

// fakeManagerWithClient, unlike fakeManagerNilClient (funcs_fd_planning_test.go), returns a real fake
// client — needed since HandleSpecUpdates performs actual Get/Patch/Status().Patch calls.
type fakeManagerWithClient struct {
	manager.Manager
	c client.Client
	// reader, when set, backs GetAPIReader separately from the cached GetClient view.
	reader client.Reader
}

func (f fakeManagerWithClient) GetClient() client.Client { return f.c }

func (f fakeManagerWithClient) GetScheme() *runtime.Scheme { return f.c.Scheme() }

// GetConfig returns an unparsable host, so version discovery fails without a network call.
func (f fakeManagerWithClient) GetConfig() *rest.Config { return &rest.Config{Host: "%"} }

func (f fakeManagerWithClient) GetAPIReader() client.Reader {
	if f.reader != nil {
		return f.reader
	}
	return f.c
}

// newFakeClient builds a scheme-registered fake client seeded with objs, with WekaContainer wired for
// status subresource patches (HandleSpecUpdates ends with a Status().Patch) and WekaCluster wired for
// status subresource updates (handleUpgrade ends with a Status().Update).
func newFakeClient(t *testing.T, objs ...client.Object) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("corev1.AddToScheme: %v", err)
	}
	if err := weka.AddToScheme(scheme); err != nil {
		t.Fatalf("weka.AddToScheme: %v", err)
	}
	return fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(objs...).
		WithStatusSubresource(&weka.WekaContainer{}, &weka.WekaCluster{}).
		Build()
}

// newUpgradeLoop builds a wekaClusterReconcilerLoop wired with a real fake client seeded with cluster and
// containers, ready to exercise HandleSpecUpdates end-to-end. Throttler is a real (not nil) SyncMapThrottler
// since FetchCluster — which normally wires it — is never called by tests that build the loop directly, and
// RecordEventThrottled panics on a nil Throttler.
func newUpgradeLoop(t *testing.T, cluster *weka.WekaCluster, containers []*weka.WekaContainer) *wekaClusterReconcilerLoop {
	t.Helper()
	objs := make([]client.Object, 0, len(containers)+1)
	objs = append(objs, cluster)
	for _, c := range containers {
		objs = append(objs, c)
	}
	fakeClient := newFakeClient(t, objs...)
	return &wekaClusterReconcilerLoop{
		Manager:    fakeManagerWithClient{c: fakeClient},
		cluster:    cluster,
		containers: containers,
		Recorder:   events.NewFakeRecorder(32),
		Throttler:  throttling.NewSyncMapThrottler(),
	}
}

// autoFullDrivesDriveContainer builds a namespaced, named auto-full-drives drive container pre-set with
// realistic per-node-planner-assigned multi-core cores/hugepages values, owned by the cluster.
// A deferred compute-hugepages reference must not fail HandleSpecUpdates: failing would abort the drive-side
// propagation that allocates the drives the reference is waiting on, deadlocking the raise.
func TestHandleSpecUpdates_DeferredComputeHugepagesDoNotBlockDrivePropagation(t *testing.T) {
	cluster := &weka.WekaCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "cl1", Namespace: "default", UID: "cluster-uid"},
	}
	// Count-based full drives: numDrives raised to 5 while the only drive container still holds 3, so the
	// compute capacity reference does not exist yet.
	cluster.Spec.Dynamic = &weka.WekaClusterTemplate{ComputeContainers: 1, DriveContainers: 1, NumDrives: 5}
	cluster.Spec.DriversDistService = "https://drivers.example/new"

	drive := autoFullDrivesDriveContainer("drive-1", 1, 2064, 664, 0)
	drive.Spec.NumDrives = 3
	drive.Status.Allocations = &weka.ContainerAllocations{
		Drives: []string{"serial-a", "serial-b", "serial-c"}, // 3 allocated, template wants 5
	}
	compute := &weka.WekaContainer{ObjectMeta: metav1.ObjectMeta{Name: "compute-1", Namespace: "default"}}
	compute.Spec.Mode = weka.WekaContainerModeCompute
	compute.Spec.NumCores = 1
	compute.Spec.Hugepages = 9090

	r := newUpgradeLoop(t, cluster, []*weka.WekaContainer{drive, compute})

	// The step must not fail: a deferral is a wait, not an error.
	if err := r.HandleSpecUpdates(context.Background()); err != nil {
		t.Fatalf("HandleSpecUpdates returned an error on a deferrable capacity reference: %v", err)
	}

	gotDrive := &weka.WekaContainer{}
	if err := r.getClient().Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "drive-1"}, gotDrive); err != nil {
		t.Fatalf("Get drive: %v", err)
	}
	if gotDrive.Spec.NumDrives != 5 {
		t.Errorf("drive NumDrives = %d, want 5 — the drive role must advance so the drives get allocated; "+
			"blocking it is what deadlocks the raise", gotDrive.Spec.NumDrives)
	}

	gotCompute := &weka.WekaContainer{}
	if err := r.getClient().Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "compute-1"}, gotCompute); err != nil {
		t.Fatalf("Get compute: %v", err)
	}
	if gotCompute.Spec.Hugepages != 9090 {
		t.Errorf("compute Hugepages = %d, want 9090 unchanged — a deferred role must keep its previous "+
			"sizing, never a zero or half-updated one", gotCompute.Spec.Hugepages)
	}
	if gotCompute.Status.LastAppliedSpec != "" {
		t.Errorf("compute LastAppliedSpec = %q, want empty — recording the hash on a deferred container "+
			"means the skipped sizing is never retried", gotCompute.Status.LastAppliedSpec)
	}
}

// A raised spec.dynamicTemplate.numDrives must reach the drive containers. The drive role's hugepages are
// already computed from the template's numDrives, so a container left at the old count reserves for drives it
// never takes — the reservation and the drive count must move together, in one patch.
func TestHandleSpecUpdates_PropagatesRaisedNumDrives(t *testing.T) {
	cluster := &weka.WekaCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "cl1", Namespace: "default", UID: "cluster-uid"},
	}
	cluster.Spec.Dynamic = &weka.WekaClusterTemplate{NumDrives: 8, DriveCapacity: 3500}

	container := autoFullDrivesDriveContainer("drive-1", 5, 8520, 1520, 0)
	container.Spec.NumDrives = 6

	r := newUpgradeLoop(t, cluster, []*weka.WekaContainer{container})
	if err := r.HandleSpecUpdates(context.Background()); err != nil {
		t.Fatalf("HandleSpecUpdates: %v", err)
	}

	got := &weka.WekaContainer{}
	if err := r.getClient().Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "drive-1"}, got); err != nil {
		t.Fatalf("Get container: %v", err)
	}
	if got.Spec.NumDrives != 8 {
		t.Errorf("NumDrives = %d, want 8 — a raised template numDrives must propagate to the container",
			got.Spec.NumDrives)
	}
}

// The drives-only case: numDrives rises while the capacity-derived core count does not. A drives-only raise
// must still rewrite the hugepages reservation.
func TestHandleSpecUpdates_PropagatesDrivesOnlyRaise(t *testing.T) {
	prevDrive := globalconfig.Config.HugepagesUpdate.Drive
	globalconfig.Config.HugepagesUpdate.Drive = false // isolate: no independent hugepages propagation path
	t.Cleanup(func() { globalconfig.Config.HugepagesUpdate.Drive = prevDrive })

	cluster := &weka.WekaCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "cl1", Namespace: "default", UID: "cluster-uid"},
	}
	// driveCores pinned, so the derived core count cannot move; only numDrives does.
	cluster.Spec.Dynamic = &weka.WekaClusterTemplate{NumDrives: 7, DriveCapacity: 3500, DriveCores: 5}

	container := autoFullDrivesDriveContainer("drive-1", 5, 8520, 1520, 0)
	container.Spec.NumDrives = 6

	r := newUpgradeLoop(t, cluster, []*weka.WekaContainer{container})
	if err := r.HandleSpecUpdates(context.Background()); err != nil {
		t.Fatalf("HandleSpecUpdates: %v", err)
	}

	got := &weka.WekaContainer{}
	if err := r.getClient().Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "drive-1"}, got); err != nil {
		t.Fatalf("Get container: %v", err)
	}
	if got.Spec.NumCores != 5 {
		t.Errorf("NumCores = %d, want 5 unchanged — this case raises drives only", got.Spec.NumCores)
	}
	if got.Spec.NumDrives != 7 {
		t.Errorf("NumDrives = %d, want 7", got.Spec.NumDrives)
	}
	if got.Spec.Hugepages == 8520 {
		t.Errorf("Hugepages still %d — a drives-only raise must still rewrite the reservation, which grows "+
			"by 200 MiB per added drive", got.Spec.Hugepages)
	}
}

// numDrives is increase-only: weka cannot hand a drive back without a rebuild, so a template below the
// container's current count must leave it alone rather than shrink a running container.
func TestHandleSpecUpdates_NeverLowersNumDrives(t *testing.T) {
	cluster := &weka.WekaCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "cl1", Namespace: "default", UID: "cluster-uid"},
	}
	cluster.Spec.Dynamic = &weka.WekaClusterTemplate{NumDrives: 4, DriveCapacity: 3500}

	container := autoFullDrivesDriveContainer("drive-1", 6, 10384, 1984, 0)
	container.Spec.NumDrives = 8

	r := newUpgradeLoop(t, cluster, []*weka.WekaContainer{container})
	if err := r.HandleSpecUpdates(context.Background()); err != nil {
		t.Fatalf("HandleSpecUpdates: %v", err)
	}

	got := &weka.WekaContainer{}
	if err := r.getClient().Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "drive-1"}, got); err != nil {
		t.Fatalf("Get container: %v", err)
	}
	if got.Spec.NumDrives != 8 {
		t.Errorf("NumDrives = %d, want 8 unchanged — numDrives must never be lowered on a running container",
			got.Spec.NumDrives)
	}
}

// The planner owns drive sizing for auto-full-drives and clusterCapacity, so this path must not touch their
// numDrives any more than it touches their cores or hugepages.
func TestHandleSpecUpdates_PlannerManagedNumDrivesNotPropagated(t *testing.T) {
	cluster := &weka.WekaCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "cl1", Namespace: "default", UID: "cluster-uid"},
	}
	cluster.Spec.Dynamic = &weka.WekaClusterTemplate{NumDrives: 8} // no counts, no capacity => daemonset

	container := autoFullDrivesDriveContainer("drive-1", 6, 9984, 1584, 0)
	container.Spec.NumDrives = 6

	r := newUpgradeLoop(t, cluster, []*weka.WekaContainer{container})
	if err := r.HandleSpecUpdates(context.Background()); err != nil {
		t.Fatalf("HandleSpecUpdates: %v", err)
	}

	got := &weka.WekaContainer{}
	if err := r.getClient().Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "drive-1"}, got); err != nil {
		t.Fatalf("Get container: %v", err)
	}
	if got.Spec.NumDrives != 6 {
		t.Errorf("NumDrives = %d, want 6 unchanged — the planner owns sizing for auto-full-drives",
			got.Spec.NumDrives)
	}
}

// Only the drive role carries a drive count; a compute container must never receive one.
func TestHandleSpecUpdates_NumDrivesNotPropagatedToComputeRole(t *testing.T) {
	cluster := &weka.WekaCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "cl1", Namespace: "default", UID: "cluster-uid"},
	}
	cluster.Spec.Dynamic = &weka.WekaClusterTemplate{NumDrives: 8, DriveCapacity: 3500}

	compute := &weka.WekaContainer{ObjectMeta: metav1.ObjectMeta{Name: "compute-1", Namespace: "default"}}
	compute.Spec.Mode = weka.WekaContainerModeCompute
	compute.Spec.NumCores = 4

	r := newUpgradeLoop(t, cluster, []*weka.WekaContainer{compute})
	if err := r.HandleSpecUpdates(context.Background()); err != nil {
		t.Fatalf("HandleSpecUpdates: %v", err)
	}

	got := &weka.WekaContainer{}
	if err := r.getClient().Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "compute-1"}, got); err != nil {
		t.Fatalf("Get container: %v", err)
	}
	if got.Spec.NumDrives != 0 {
		t.Errorf("compute NumDrives = %d, want 0 — only the drive role has a drive count", got.Spec.NumDrives)
	}
}

func autoFullDrivesDriveContainer(name string, cores, hugepages, hugepagesOffset, dpdkBaseMemoryMb int) *weka.WekaContainer {
	c := &weka.WekaContainer{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
	}
	c.Spec.Mode = weka.WekaContainerModeDrive
	c.Spec.NumCores = cores
	c.Spec.Hugepages = hugepages
	c.Spec.HugepagesOffset = hugepagesOffset
	c.Spec.DpdkBaseMemoryMb = dpdkBaseMemoryMb
	return c
}

// TestNewUpdatableClusterSpec_AutoFullDrivesDoesNotErrorOnHugepages guards that an auto-full-drives cluster
// (NumDrives==0) does not fall into GetContainerHugepages's full-drives path and error on "numDrives must be > 0".
func TestNewUpdatableClusterSpec_AutoFullDrivesDoesNotErrorOnHugepages(t *testing.T) {
	spec := &weka.WekaClusterSpec{
		Dynamic: &weka.WekaClusterTemplate{},
	}
	containers := []*weka.WekaContainer{autoFullDrivesDriveContainer("drive-1", 4, 8192, 1024, 0)}

	updatable, err := NewUpdatableClusterSpec(context.Background(), nil, spec, &metav1.ObjectMeta{}, containers, false)
	if err != nil {
		t.Fatalf("NewUpdatableClusterSpec on auto-full-drives spec: want no error, got %v", err)
	}

	// Confirms the computation was actually skipped (zero-value), not that the error just went elsewhere.
	if updatable.ComputeHugepages != (allocator.ContainerHugepages{}) {
		t.Errorf("want zero-value ComputeHugepages for auto full drives (planner-sized, discarded anyway), got %+v", updatable.ComputeHugepages)
	}
	if updatable.DriveHugepages != (allocator.ContainerHugepages{}) {
		t.Errorf("want zero-value DriveHugepages for auto full drives (planner-sized, discarded anyway), got %+v", updatable.DriveHugepages)
	}
}

// TestHandleSpecUpdates_AutoFullDrivesDriveContainerHugepagesNotOverwritten proves an auto-full-drives
// drive container's planner-assigned multi-core hugepages/cores survive HandleSpecUpdates unchanged.
//
// HugepagesUpdate.Drive is forced true so ShouldPropagateHugepages()/Offset() is true for the drive role,
// the condition under which this branch would otherwise clobber the values.
func TestHandleSpecUpdates_AutoFullDrivesDriveContainerHugepagesNotOverwritten(t *testing.T) {
	prevDrive := globalconfig.Config.HugepagesUpdate.Drive
	globalconfig.Config.HugepagesUpdate.Drive = true
	t.Cleanup(func() { globalconfig.Config.HugepagesUpdate.Drive = prevDrive })

	cluster := &weka.WekaCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "cl1", Namespace: "default", UID: "cluster-uid"},
	}
	cluster.Spec.Dynamic = &weka.WekaClusterTemplate{}

	const (
		wantCores           = 4
		wantHugepages       = 8192
		wantHugepagesOffset = 1024
		wantDpdk            = 128
	)
	container := autoFullDrivesDriveContainer("drive-1", wantCores, wantHugepages, wantHugepagesOffset, wantDpdk)

	r := newUpgradeLoop(t, cluster, []*weka.WekaContainer{container})

	if err := r.HandleSpecUpdates(context.Background()); err != nil {
		t.Fatalf("HandleSpecUpdates: %v", err)
	}

	got := &weka.WekaContainer{}
	if err := r.getClient().Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "drive-1"}, got); err != nil {
		t.Fatalf("Get container after HandleSpecUpdates: %v", err)
	}

	if got.Spec.NumCores != wantCores {
		t.Errorf("NumCores: want unchanged %d, got %d", wantCores, got.Spec.NumCores)
	}
	if got.Spec.Hugepages != wantHugepages {
		t.Errorf("Hugepages: want unchanged %d, got %d (planner-assigned value was overwritten)", wantHugepages, got.Spec.Hugepages)
	}
	if got.Spec.HugepagesOffset != wantHugepagesOffset {
		t.Errorf("HugepagesOffset: want unchanged %d, got %d (planner-assigned value was overwritten)", wantHugepagesOffset, got.Spec.HugepagesOffset)
	}
	if got.Spec.DpdkBaseMemoryMb != wantDpdk {
		t.Errorf("DpdkBaseMemoryMb: want unchanged %d, got %d", wantDpdk, got.Spec.DpdkBaseMemoryMb)
	}
}

// TestHandleSpecUpdates_StaticClusterStillPropagatesHugepages proves a static (non-auto-full-drives,
// non-clusterCapacity) cluster still raises cores and propagates template-derived hugepages.
func TestHandleSpecUpdates_StaticClusterStillPropagatesHugepages(t *testing.T) {
	cluster := &weka.WekaCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "cl1", Namespace: "default", UID: "cluster-uid"},
	}
	cluster.Spec.Dynamic = &weka.WekaClusterTemplate{
		NumDrives:     3,
		DriveCapacity: 1024,
		DriveCores:    2, // template default: static clusters are sized from DriveCores
	}

	// Container starts at 1 core (below the template default of 2) with stale hugepages, matching the
	// pre-upgrade state HandleSpecUpdates is meant to reconcile forward.
	container := autoFullDrivesDriveContainer("drive-1", 1, 100, 10, 0)

	r := newUpgradeLoop(t, cluster, []*weka.WekaContainer{container})

	if err := r.HandleSpecUpdates(context.Background()); err != nil {
		t.Fatalf("HandleSpecUpdates: %v", err)
	}

	got := &weka.WekaContainer{}
	if err := r.getClient().Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "drive-1"}, got); err != nil {
		t.Fatalf("Get container after HandleSpecUpdates: %v", err)
	}

	if got.Spec.NumCores != 2 {
		t.Errorf("NumCores: want raised to template default 2, got %d (static-cluster propagation regressed)", got.Spec.NumCores)
	}
	// Expected: CalculateDriveHugepages/Offset(NumDrives=3, Cores.Drive=2) = 3400/600, plus default DPDK
	// base memory (+128) = 3528/728 — far from the stale seeded values (100/10), so an exact match proves
	// propagation ran rather than coincidence.
	if got.Spec.Hugepages != 3528 {
		t.Errorf("Hugepages: want propagated template-derived value 3528, got %d (static-cluster propagation regressed)", got.Spec.Hugepages)
	}
	if got.Spec.HugepagesOffset != 728 {
		t.Errorf("HugepagesOffset: want propagated template-derived value 728, got %d (static-cluster propagation regressed)", got.Spec.HugepagesOffset)
	}
}

// csiExtraVolumeRaw is a CSI volume with a volumeAttributes map — the shape that would break
// util.HashStruct (which hard-errors on any map field) if UpdatableClusterSpec carried extra
// volumes as a typed []corev1.Volume instead of the normalized *runtime.RawExtension.
const csiExtraVolumeRaw = `[{"name":"csi-vol","csi":{"driver":"csi.example.com","volumeAttributes":{"key":"value"}}}]`

// TestNewUpdatableClusterSpec_HashStructSucceedsWithCSIExtraVolumeMap is the critical regression
// test: without normalization, a CSI extraVolumes entry's volumeAttributes map would make
// util.HashStruct error out on every reconcile, silently breaking HandleSpecUpdates in production
// for any user with a CSI extra volume.
func TestNewUpdatableClusterSpec_HashStructSucceedsWithCSIExtraVolumeMap(t *testing.T) {
	cluster := &weka.WekaCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: "default", UID: types.UID("test-uid")},
		Spec: weka.WekaClusterSpec{
			Dynamic: &weka.WekaClusterTemplate{ClusterCapacity: "10TiB"},
			PodConfig: &weka.PodConfiguration{
				ExtraVolumes: &runtime.RawExtension{Raw: []byte(csiExtraVolumeRaw)},
			},
		},
	}

	fakeClient := newFakeClient(t)

	updatableSpec, err := NewUpdatableClusterSpec(context.Background(), fakeClient, &cluster.Spec, &cluster.ObjectMeta, nil, false)
	if err != nil {
		t.Fatalf("NewUpdatableClusterSpec returned unexpected error: %v", err)
	}

	if _, err := util.HashStruct(updatableSpec); err != nil {
		t.Fatalf("util.HashStruct(NewUpdatableClusterSpec(cluster)) must not error for a CSI extraVolumes map, got: %v", err)
	}
}

// TestHandleSpecUpdates_PropagatesExtraVolumesToContainer verifies that a container whose extra
// volumes/mounts predate the feature (nil) is patched to match the cluster's normalized value.
func TestHandleSpecUpdates_PropagatesExtraVolumesToContainer(t *testing.T) {
	rawVolumes := &runtime.RawExtension{Raw: []byte(`[{"name":"cacert","secret":{"secretName":"cacert"}}]`)}
	mounts := []corev1.VolumeMount{{Name: "cacert", MountPath: "/etc/ssl/cacert"}}

	cluster := &weka.WekaCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: "default", UID: types.UID("test-uid")},
		Spec: weka.WekaClusterSpec{
			Dynamic: &weka.WekaClusterTemplate{ClusterCapacity: "10TiB"},
			PodConfig: &weka.PodConfiguration{
				ExtraVolumes:      rawVolumes,
				ExtraVolumeMounts: mounts,
			},
		},
	}

	staleContainer := &weka.WekaContainer{
		ObjectMeta: metav1.ObjectMeta{Name: "test-cluster-s3-0", Namespace: "default"},
		Spec:       weka.WekaContainerSpec{Mode: weka.WekaContainerModeS3},
	}

	loop := newUpgradeLoop(t, cluster, []*weka.WekaContainer{staleContainer})
	fakeClient := loop.getClient()

	if err := loop.HandleSpecUpdates(context.Background()); err != nil {
		t.Fatalf("HandleSpecUpdates returned unexpected error: %v", err)
	}

	got := &weka.WekaContainer{}
	if err := fakeClient.Get(context.Background(), client.ObjectKeyFromObject(staleContainer), got); err != nil {
		t.Fatalf("failed to fetch container: %v", err)
	}

	wantVolumes := resources.NormalizeExtraVolumes(rawVolumes)
	if !resources.ExtraVolumesEqual(got.Spec.ExtraVolumes, wantVolumes) {
		t.Errorf("container.Spec.ExtraVolumes = %v, want %v", got.Spec.ExtraVolumes, wantVolumes)
	}
	if !reflect.DeepEqual(got.Spec.ExtraVolumeMounts, mounts) {
		t.Errorf("container.Spec.ExtraVolumeMounts = %v, want %v", got.Spec.ExtraVolumeMounts, mounts)
	}
}

// TestHandleSpecUpdates_ExtraVolumesUnchanged_NoChurn verifies that a container whose extra
// volumes/mounts already match the cluster's normalized value is left untouched: the digest
// comparison must not treat an already-normalized, already-equal value as a diff and rewrite it.
func TestHandleSpecUpdates_ExtraVolumesUnchanged_NoChurn(t *testing.T) {
	rawVolumes := &runtime.RawExtension{Raw: []byte(`[{"name":"cacert","secret":{"secretName":"cacert"}}]`)}
	mounts := []corev1.VolumeMount{{Name: "cacert", MountPath: "/etc/ssl/cacert"}}
	normalized := resources.NormalizeExtraVolumes(rawVolumes)

	cluster := &weka.WekaCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: "default", UID: types.UID("test-uid")},
		Spec: weka.WekaClusterSpec{
			Dynamic: &weka.WekaClusterTemplate{ClusterCapacity: "10TiB"},
			PodConfig: &weka.PodConfiguration{
				ExtraVolumes:      rawVolumes,
				ExtraVolumeMounts: mounts,
			},
		},
	}

	upToDateContainer := &weka.WekaContainer{
		ObjectMeta: metav1.ObjectMeta{Name: "test-cluster-s3-0", Namespace: "default"},
		Spec: weka.WekaContainerSpec{
			Mode:              weka.WekaContainerModeS3,
			ExtraVolumes:      normalized.DeepCopy(),
			ExtraVolumeMounts: append([]corev1.VolumeMount{}, mounts...),
		},
	}

	loop := newUpgradeLoop(t, cluster, []*weka.WekaContainer{upToDateContainer})
	fakeClient := loop.getClient()

	// First pass: LastAppliedSpec starts empty, so the full body runs (and sets it) even though
	// extra volumes/mounts are already correct — the digest comparison must not touch them.
	if err := loop.HandleSpecUpdates(context.Background()); err != nil {
		t.Fatalf("HandleSpecUpdates returned unexpected error: %v", err)
	}

	got := &weka.WekaContainer{}
	if err := fakeClient.Get(context.Background(), client.ObjectKeyFromObject(upToDateContainer), got); err != nil {
		t.Fatalf("failed to fetch container: %v", err)
	}
	if got.Spec.ExtraVolumes == nil || string(got.Spec.ExtraVolumes.Raw) != string(normalized.Raw) {
		t.Errorf("container.Spec.ExtraVolumes = %v, want unchanged normalized value %v", got.Spec.ExtraVolumes, normalized)
	}
	if !reflect.DeepEqual(got.Spec.ExtraVolumeMounts, mounts) {
		t.Errorf("container.Spec.ExtraVolumeMounts = %v, want unchanged %v", got.Spec.ExtraVolumeMounts, mounts)
	}

	// Second pass: loop.containers still holds the pre-first-pass object, so reset it to the
	// now-synced state (LastAppliedSpec included) fetched above, then reconcile again. Because
	// everything — extra volumes included — is already correct, LastAppliedSpec now equals the
	// spec hash and the per-container closure short-circuits before issuing any patch at all.
	loop.containers = []*weka.WekaContainer{got}
	beforeResourceVersion := got.ResourceVersion

	if err := loop.HandleSpecUpdates(context.Background()); err != nil {
		t.Fatalf("HandleSpecUpdates (second pass) returned unexpected error: %v", err)
	}

	gotAfterSecondPass := &weka.WekaContainer{}
	if err := fakeClient.Get(context.Background(), client.ObjectKeyFromObject(upToDateContainer), gotAfterSecondPass); err != nil {
		t.Fatalf("failed to fetch container after second pass: %v", err)
	}
	if gotAfterSecondPass.ResourceVersion != beforeResourceVersion {
		t.Errorf("container.ResourceVersion changed from %q to %q on a reconcile where nothing (including extra volumes/mounts) had changed — unwanted churn",
			beforeResourceVersion, gotAfterSecondPass.ResourceVersion)
	}
}

// TestHandleSpecUpdates_PropagatesWekaHomeCacertSecret verifies that rotating
// spec.wekaHome.cacertSecret reaches an existing container, and that clearing it drops the mount.
func TestHandleSpecUpdates_PropagatesWekaHomeCacertSecret(t *testing.T) {
	for _, tc := range []struct {
		name    string
		cluster string
		want    map[string]string
	}{
		{name: "rotate", cluster: "wh-ca-new", want: map[string]string{"wekahome-cacert": "wh-ca-new"}},
		{name: "clear", cluster: "", want: map[string]string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster := &weka.WekaCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: "default", UID: types.UID("test-uid")},
				Spec: weka.WekaClusterSpec{
					Dynamic:  &weka.WekaClusterTemplate{ClusterCapacity: "10TiB"},
					WekaHome: &weka.WekaHomeConfig{CacertSecret: tc.cluster},
				},
			}
			staleContainer := &weka.WekaContainer{
				ObjectMeta: metav1.ObjectMeta{Name: "test-cluster-s3-0", Namespace: "default"},
				Spec: weka.WekaContainerSpec{
					Mode:              weka.WekaContainerModeS3,
					AdditionalSecrets: map[string]string{"wekahome-cacert": "wh-ca-old"},
				},
			}

			loop := newUpgradeLoop(t, cluster, []*weka.WekaContainer{staleContainer})
			if err := loop.HandleSpecUpdates(context.Background()); err != nil {
				t.Fatalf("HandleSpecUpdates returned unexpected error: %v", err)
			}

			got := &weka.WekaContainer{}
			if err := loop.getClient().Get(context.Background(), client.ObjectKeyFromObject(staleContainer), got); err != nil {
				t.Fatalf("failed to fetch container: %v", err)
			}
			if !util.NewHashableMap(got.Spec.AdditionalSecrets).Equals(util.NewHashableMap(tc.want)) {
				t.Errorf("container.Spec.AdditionalSecrets = %v, want %v", got.Spec.AdditionalSecrets, tc.want)
			}
		})
	}
}

// A container holding more cores than the count-mode template (e.g. left by act-as-daemonset after a switch
// to explicit counts) keeps its hugepages: the template's figure is sized for fewer cores.
func TestHandleSpecUpdates_CountsKeepHugepagesOfLargerContainer(t *testing.T) {
	prevDrive := globalconfig.Config.HugepagesUpdate.Drive
	globalconfig.Config.HugepagesUpdate.Drive = true
	t.Cleanup(func() { globalconfig.Config.HugepagesUpdate.Drive = prevDrive })

	cluster := &weka.WekaCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "cl1", Namespace: "default", UID: "cluster-uid"},
	}
	cluster.Spec.Dynamic = &weka.WekaClusterTemplate{DriveContainers: 5, ComputeContainers: 5, NumDrives: 5}

	container := autoFullDrivesDriveContainer("drive-1", 6, 9984, 1584, 64)
	r := newUpgradeLoop(t, cluster, []*weka.WekaContainer{container})
	if err := r.HandleSpecUpdates(context.Background()); err != nil {
		t.Fatalf("HandleSpecUpdates: %v", err)
	}

	got := &weka.WekaContainer{}
	if err := r.getClient().Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "drive-1"}, got); err != nil {
		t.Fatalf("Get container after HandleSpecUpdates: %v", err)
	}
	if got.Spec.NumCores != 6 || got.Spec.Hugepages != 9984 || got.Spec.HugepagesOffset != 1584 {
		t.Errorf("want cores/hugepages/offset unchanged 6/9984/1584, got %d/%d/%d",
			got.Spec.NumCores, got.Spec.Hugepages, got.Spec.HugepagesOffset)
	}
}

func getUpgradedContainer(t *testing.T, r *wekaClusterReconcilerLoop, name string) *weka.WekaContainer {
	t.Helper()
	got := &weka.WekaContainer{}
	if err := r.getClient().Get(context.Background(), client.ObjectKey{Namespace: "default", Name: name}, got); err != nil {
		t.Fatalf("Get container %s: %v", name, err)
	}
	return got
}

func TestHandleSpecUpdates_NonDriveComputeRoleIgnoresCoreCountOfLargerContainer(t *testing.T) {
	cluster := &weka.WekaCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "cl1", Namespace: "default", UID: "cluster-uid"},
	}
	cluster.Spec.Dynamic = &weka.WekaClusterTemplate{S3Containers: 1, S3Cores: 1, S3FrontendHugepages: 4000}

	container := autoFullDrivesDriveContainer("s3-1", 3, 8000, 0, 0)
	container.Spec.Mode = weka.WekaContainerModeS3
	r := newUpgradeLoop(t, cluster, []*weka.WekaContainer{container})
	if err := r.HandleSpecUpdates(context.Background()); err != nil {
		t.Fatalf("HandleSpecUpdates: %v", err)
	}

	if got := getUpgradedContainer(t, r, "s3-1"); got.Spec.Hugepages != 4000 {
		t.Errorf("want template hugepages 4000 propagated to s3 container, got %d", got.Spec.Hugepages)
	}
}

func TestHandleSpecUpdates_LargerDriveContainerIsRaisedToTemplateHugepages(t *testing.T) {
	cluster := &weka.WekaCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "cl1", Namespace: "default", UID: "cluster-uid"},
	}
	cluster.Spec.Dynamic = &weka.WekaClusterTemplate{DriveContainers: 5, ComputeContainers: 5, NumDrives: 5, DriveHugepages: 20000}

	container := autoFullDrivesDriveContainer("drive-1", 6, 9984, 1584, 64)
	r := newUpgradeLoop(t, cluster, []*weka.WekaContainer{container})
	if err := r.HandleSpecUpdates(context.Background()); err != nil {
		t.Fatalf("HandleSpecUpdates: %v", err)
	}

	got := getUpgradedContainer(t, r, "drive-1")
	if got.Spec.NumCores != 6 || got.Spec.Hugepages != 20000 {
		t.Errorf("want cores 6 and hugepages raised to 20000, got %d/%d", got.Spec.NumCores, got.Spec.Hugepages)
	}
}

// A drive container holding more drives than the template at the same core count keeps its larger hugepages.
func TestHandleSpecUpdates_CountsKeepHugepagesOfContainerWithMoreDrives(t *testing.T) {
	prevDrive := globalconfig.Config.HugepagesUpdate.Drive
	globalconfig.Config.HugepagesUpdate.Drive = true
	t.Cleanup(func() { globalconfig.Config.HugepagesUpdate.Drive = prevDrive })

	cluster := &weka.WekaCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "cl1", Namespace: "default", UID: "cluster-uid"},
	}
	cluster.Spec.Dynamic = &weka.WekaClusterTemplate{DriveContainers: 5, ComputeContainers: 5, NumDrives: 6, DriveCores: 6}

	container := autoFullDrivesDriveContainer("drive-1", 6, 12000, 2400, 64)
	container.Spec.NumDrives = 12
	r := newUpgradeLoop(t, cluster, []*weka.WekaContainer{container})
	if err := r.HandleSpecUpdates(context.Background()); err != nil {
		t.Fatalf("HandleSpecUpdates: %v", err)
	}

	got := getUpgradedContainer(t, r, "drive-1")
	if got.Spec.NumDrives != 12 || got.Spec.Hugepages != 12000 || got.Spec.HugepagesOffset != 2400 {
		t.Errorf("want drives/hugepages/offset unchanged 12/12000/2400, got %d/%d/%d",
			got.Spec.NumDrives, got.Spec.Hugepages, got.Spec.HugepagesOffset)
	}
}

func newImageUpgradeLoop(t *testing.T, specImage, appliedImage, containerImage, containerApplied string, allAtOnce bool) *wekaClusterReconcilerLoop {
	t.Helper()
	cluster := &weka.WekaCluster{ObjectMeta: metav1.ObjectMeta{Name: "cl1", Namespace: "default"}}
	cluster.Spec.Image = specImage
	cluster.Status.LastAppliedImage = appliedImage
	if allAtOnce {
		cluster.Spec.Overrides = &weka.WekaClusterSpecOverrides{UpgradeAllAtOnce: true}
	}
	container := &weka.WekaContainer{ObjectMeta: metav1.ObjectMeta{Name: "c1", Namespace: "default"}}
	container.Spec.Image = containerImage
	container.Status.LastAppliedImage = containerApplied
	id := 1
	container.Status.ClusterContainerID = &id
	return newUpgradeLoop(t, cluster, []*weka.WekaContainer{container})
}

func getUpgradeContainer(t *testing.T, r *wekaClusterReconcilerLoop) *weka.WekaContainer {
	t.Helper()
	got := &weka.WekaContainer{}
	if err := r.getClient().Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "c1"}, got); err != nil {
		t.Fatalf("Get container: %v", err)
	}
	return got
}

func TestHandleUpgrade_NoImageChangeIsNoop(t *testing.T) {
	r := newImageUpgradeLoop(t, "same", "same", "other", "other", false)
	if err := r.handleUpgrade(context.Background()); err != nil {
		t.Fatalf("handleUpgrade: %v", err)
	}
	if got := getUpgradeContainer(t, r); got.Spec.Image != "other" {
		t.Errorf("container patched to %q, want untouched", got.Spec.Image)
	}
}

func TestHandleUpgrade_AllAtOnceWritesLastAppliedImage(t *testing.T) {
	r := newImageUpgradeLoop(t, "new", "old", "new", "new", true)
	if err := r.handleUpgrade(context.Background()); err != nil {
		t.Fatalf("handleUpgrade: %v", err)
	}
	got := &weka.WekaCluster{}
	if err := r.getClient().Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "cl1"}, got); err != nil {
		t.Fatalf("Get cluster: %v", err)
	}
	if got.Status.LastAppliedImage != "new" {
		t.Errorf("cluster lastAppliedImage = %q, want new", got.Status.LastAppliedImage)
	}
}

func TestHandleUpgrade_AllAtOnceWaitsForPods(t *testing.T) {
	r := newImageUpgradeLoop(t, "new", "old", "old", "old", true)
	err := r.handleUpgrade(context.Background())
	var waitErr *lifecycle.WaitError
	if !errors.As(err, &waitErr) {
		t.Fatalf("handleUpgrade error = %v, want WaitError", err)
	}
	if got := getUpgradeContainer(t, r); got.Spec.Image != "new" {
		t.Errorf("container image = %q, want new", got.Spec.Image)
	}
	got := &weka.WekaCluster{}
	if err := r.getClient().Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "cl1"}, got); err != nil {
		t.Fatalf("Get cluster: %v", err)
	}
	if got.Status.LastAppliedImage != "old" {
		t.Errorf("cluster lastAppliedImage = %q, want old", got.Status.LastAppliedImage)
	}
}

type upgradeExec struct {
	*recordingExec
	prepared    string
	preparedErr error
}

func (e upgradeExec) ExecNamed(_ context.Context, _ string, cmd []string) (stdout, stderr bytes.Buffer, err error) {
	switch command := strings.Join(cmd, " "); {
	case strings.Contains(command, "has_dataserv_finished_preparing_for_upgrade"):
		stdout.WriteString(e.prepared)
		err = e.preparedErr
	case strings.Contains(command, "status --json"):
		stdout.WriteString(`{"status":"OK","stripe_data_drives":3,"upgrade_info":{"upgrade_phase":"DATA_SERVICE_UPGRADE"}}`)
	}
	return stdout, stderr, err
}

type upgradeExecService struct {
	exec.ExecService
	executor upgradeExec
}

func (s upgradeExecService) GetExecutor(context.Context, *weka.WekaContainer) (podexec.Exec, error) {
	return s.executor, nil
}

func (s upgradeExecService) GetExecutorWithTimeout(context.Context, *weka.WekaContainer, *time.Duration) (podexec.Exec, error) {
	return s.executor, nil
}

type ownedContainersService struct {
	services.WekaClusterService
	containers []*weka.WekaContainer
}

func (s ownedContainersService) GetOwnedContainers(_ context.Context, mode string) ([]*weka.WekaContainer, error) {
	return discovery.SelectContainersByRole(s.containers, mode), nil
}

func TestHandleUpgrade_DataServicesRollWaitsForPreparation(t *testing.T) {
	tests := []struct {
		name      string
		executor  upgradeExec
		want      outcome
		wantErr   string
		wantImage string
		wantEvent bool
	}{
		{"rolls once prepared", upgradeExec{prepared: `{"prepared":true,"reason":null}`}, outcomeWait, "starting upgrade of container", "new", false},
		{"waits for an aborting task", upgradeExec{prepared: `{"prepared":false,"reason":"Task still not aborted"}`}, outcomeWait, "Task still not aborted", "old", true},
		{"fails when the check fails", upgradeExec{preparedErr: errors.New("exec failed")}, outcomeFail, "exec failed", "old", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cluster := catalogTestCluster("new", true, true)
			cluster.Status.LastAppliedImage = "old"

			var containers []*weka.WekaContainer
			for mode, image := range map[string]string{
				weka.WekaContainerModeDrive:        "new",
				weka.WekaContainerModeCompute:      "new",
				weka.WekaContainerModeDataServices: "old",
			} {
				c := operationalContainer(mode, 0)
				c.Namespace = "default"
				c.Spec.Mode = mode
				c.Spec.Image = image
				c.Status.LastAppliedImage = image
				containers = append(containers, c)
			}

			r := newUpgradeLoop(t, cluster, containers)
			recorder := events.NewFakeRecorder(32)
			r.Recorder = recorder
			r.ExecService = upgradeExecService{executor: tc.executor}
			r.clusterService = ownedContainersService{containers: containers}

			requireOutcome(t, r.handleUpgrade(context.Background()), tc.want, tc.wantErr)

			if got := getRotationContainer(t, r, weka.WekaContainerModeDataServices); got.Spec.Image != tc.wantImage {
				t.Errorf("data-services image = %q, want %q", got.Spec.Image, tc.wantImage)
			}
			recorded := strings.Join(drainEvents(recorder), "\n")
			if got := strings.Contains(recorded, "WaitingForDataServices"); got != tc.wantEvent {
				t.Errorf("wait event recorded = %v, want %v; events:\n%s", got, tc.wantEvent, recorded)
			}
		})
	}
}

func rollOrderContainer(name string, node weka.NodeName) *weka.WekaContainer {
	return &weka.WekaContainer{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec:       weka.WekaContainerSpec{NodeAffinity: node},
	}
}

func rollOrderNames(containers []*weka.WekaContainer) []string {
	names := make([]string, 0, len(containers))
	for _, c := range containers {
		names = append(names, c.Name)
	}
	return names
}

func TestFrontendRollOrder_ForwarderFollowsItsS3(t *testing.T) {
	s3 := []*weka.WekaContainer{rollOrderContainer("s3-a", "n1"), rollOrderContainer("s3-b", "n2")}
	forwarders := []*weka.WekaContainer{rollOrderContainer("fwd-b", "n2"), rollOrderContainer("fwd-a", "n1")}
	nfs := []*weka.WekaContainer{rollOrderContainer("nfs-a", "n1")}
	smbw := []*weka.WekaContainer{rollOrderContainer("smbw-a", "n1")}

	got := rollOrderNames(frontendRollOrder(s3, forwarders, nfs, smbw))
	want := []string{"s3-a", "fwd-a", "s3-b", "fwd-b", "nfs-a", "smbw-a"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("roll order = %v, want %v", got, want)
	}
}

func TestFrontendRollOrder_UnpairedForwardersRollLast(t *testing.T) {
	s3 := []*weka.WekaContainer{rollOrderContainer("s3-a", "n1"), rollOrderContainer("s3-pending", "")}
	forwarders := []*weka.WekaContainer{
		rollOrderContainer("fwd-orphan", "n9"),
		rollOrderContainer("fwd-a", "n1"),
		rollOrderContainer("fwd-pending", ""),
	}

	got := rollOrderNames(frontendRollOrder(s3, forwarders, nil, nil))
	want := []string{"s3-a", "fwd-a", "s3-pending", "fwd-orphan", "fwd-pending"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("roll order = %v, want %v", got, want)
	}
}

func TestFrontendRollOrder_PairStaysTogetherAcrossListOrders(t *testing.T) {
	s3 := []*weka.WekaContainer{
		rollOrderContainer("s3-c", "n3"),
		rollOrderContainer("s3-b", "n2"),
		rollOrderContainer("s3-a", "n1"),
	}
	forwarders := []*weka.WekaContainer{
		rollOrderContainer("fwd-c", "n3"),
		rollOrderContainer("fwd-b", "n2"),
		rollOrderContainer("fwd-a", "n1"),
	}

	got := rollOrderNames(frontendRollOrder(s3, forwarders, nil, nil))
	want := []string{"s3-a", "fwd-a", "s3-b", "fwd-b", "s3-c", "fwd-c"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("roll order = %v, want %v", got, want)
	}
}

func catalogTestCluster(image string, enabled, created bool) *weka.WekaCluster {
	cluster := &weka.WekaCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "cl1", Namespace: "default", UID: "cluster-uid"},
	}
	cluster.Spec.Image = image
	cluster.Spec.Dynamic = &weka.WekaClusterTemplate{DataServicesContainers: 2}
	if enabled {
		cluster.Spec.Catalog = &weka.CatalogConfig{Enabled: true}
	}
	if created {
		meta.SetStatusCondition(&cluster.Status.Conditions, metav1.Condition{
			Type: condition.CondCatalogClusterCreated, Status: metav1.ConditionTrue, Reason: "Test",
		})
	}
	return cluster
}

func dataServicesContainer(name string, catalog bool) *weka.WekaContainer {
	c := &weka.WekaContainer{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"}}
	c.Spec.Mode = weka.WekaContainerModeDataServices
	c.Spec.NumCores = 1
	if catalog {
		c.Spec.DataServicesConfig = &weka.DataServicesConfig{Catalog: true}
	}
	return c
}

func TestCatalogSized(t *testing.T) {
	tests := []struct {
		name          string
		enabled       bool
		flag          bool
		created       bool
		wantSized     bool
		cachedFlagSet bool
	}{
		{"disabled, not created", false, true, false, false, true},
		{"disabled, created keeps pods large", false, false, true, true, true},
		{"enabled, flag set", true, true, false, true, true},
		{"enabled, flag unset, not created", true, false, false, false, true},
		{"enabled, flag unset, created", true, false, true, true, true},
	}
	for i, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			image := "quay.io/weka/catalog-sized-test:" + string(rune('a'+i))
			if err := services.SetFeatureFlags(context.Background(), image, &domain.FeatureFlags{CatalogWithoutFe: tc.flag}); err != nil {
				t.Fatalf("SetFeatureFlags: %v", err)
			}
			r := newUpgradeLoop(t, catalogTestCluster(image, tc.enabled, tc.created), nil)

			sized, known, err := r.catalogSized(context.Background())
			if err != nil {
				t.Fatalf("catalogSized: %v", err)
			}
			if !known || sized != tc.wantSized {
				t.Errorf("catalogSized = (%v, %v), want (%v, true)", sized, known, tc.wantSized)
			}
		})
	}
}

func flagsStillFetching(context.Context) (*domain.FeatureFlags, error) {
	return nil, lifecycle.NewWaitError(errors.New("fetching feature flags"))
}

func TestCatalogSized_FlagsNotKnownYet(t *testing.T) {
	r := newUpgradeLoop(t, catalogTestCluster("quay.io/weka/catalog-uncached:1", true, false), nil)
	r.featureFlagsFn = flagsStillFetching

	sized, known, err := r.catalogSized(context.Background())
	if err != nil {
		t.Fatalf("catalogSized: %v", err)
	}
	if known || sized {
		t.Errorf("catalogSized = (%v, %v), want (false, false) while flags are being fetched", sized, known)
	}
}

func TestCatalogSized_CreatedNeedsNoFlags(t *testing.T) {
	r := newUpgradeLoop(t, catalogTestCluster("quay.io/weka/catalog-uncached:2", true, true), nil)

	sized, known, err := r.catalogSized(context.Background())
	if err != nil {
		t.Fatalf("catalogSized: %v", err)
	}
	if !known || !sized {
		t.Errorf("catalogSized = (%v, %v), want (true, true) — an operator restart must not shrink pods", sized, known)
	}
}

func TestNewUpdatableClusterSpec_DataServicesHugepagesIgnoreCatalog(t *testing.T) {
	tests := []struct {
		name    string
		hp      int
		catalog bool
		want    int
	}{
		{"catalog, 1 core", 0, true, 1600},
		{"catalog, user hugepages win", 3000, true, 3000},
		{"no catalog", 0, false, 1600},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			spec := &weka.WekaClusterSpec{Dynamic: &weka.WekaClusterTemplate{DataServicesContainers: 2, DataServicesHugepages: tc.hp}}

			got, err := NewUpdatableClusterSpec(context.Background(), nil, spec, &metav1.ObjectMeta{}, nil, tc.catalog)
			if err != nil {
				t.Fatalf("NewUpdatableClusterSpec: %v", err)
			}
			if got.DataServicesHugepages.Hugepages != tc.want {
				t.Errorf("DataServicesHugepages = %d, want %d", got.DataServicesHugepages.Hugepages, tc.want)
			}
		})
	}
}

func getContainer(t *testing.T, r *wekaClusterReconcilerLoop, name string) *weka.WekaContainer {
	t.Helper()
	got := &weka.WekaContainer{}
	if err := r.getClient().Get(context.Background(), client.ObjectKey{Namespace: "default", Name: name}, got); err != nil {
		t.Fatalf("Get %s: %v", name, err)
	}
	return got
}

func TestHandleSpecUpdates_SetsCatalogBitAndHugepages(t *testing.T) {
	cluster := catalogTestCluster("quay.io/weka/catalog-uncached:3", true, true)
	r := newUpgradeLoop(t, cluster, []*weka.WekaContainer{dataServicesContainer("ds-1", false)})

	if err := r.HandleSpecUpdates(context.Background()); err != nil {
		t.Fatalf("HandleSpecUpdates: %v", err)
	}

	got := getContainer(t, r, "ds-1")
	if got.Spec.DataServicesConfig == nil || !got.Spec.DataServicesConfig.Catalog {
		t.Errorf("DataServicesConfig.Catalog not set: %+v", got.Spec.DataServicesConfig)
	}
	if got.Spec.Hugepages != 1600 {
		t.Errorf("Hugepages = %d, want 1600", got.Spec.Hugepages)
	}
}

func TestHandleSpecUpdates_ClearsCatalogBit(t *testing.T) {
	cluster := catalogTestCluster("quay.io/weka/catalog-uncached:4", false, false)
	r := newUpgradeLoop(t, cluster, []*weka.WekaContainer{dataServicesContainer("ds-1", true)})

	if err := r.HandleSpecUpdates(context.Background()); err != nil {
		t.Fatalf("HandleSpecUpdates: %v", err)
	}

	got := getContainer(t, r, "ds-1")
	if got.Spec.DataServicesConfig != nil && got.Spec.DataServicesConfig.Catalog {
		t.Error("DataServicesConfig.Catalog still set after catalog sizing ended")
	}
	if got.Spec.Hugepages != 1600 {
		t.Errorf("Hugepages = %d, want 1600", got.Spec.Hugepages)
	}
}

func TestHandleSpecUpdates_FlagsUnknownSkipsDataServicesOnly(t *testing.T) {
	cluster := catalogTestCluster("quay.io/weka/catalog-uncached:5", true, false)
	cluster.Spec.DriversDistService = "https://drivers.example/new"
	compute := &weka.WekaContainer{ObjectMeta: metav1.ObjectMeta{Name: "compute-1", Namespace: "default"}}
	compute.Spec.Mode = weka.WekaContainerModeCompute
	r := newUpgradeLoop(t, cluster, []*weka.WekaContainer{dataServicesContainer("ds-1", true), compute})
	r.featureFlagsFn = flagsStillFetching

	if err := r.HandleSpecUpdates(context.Background()); err != nil {
		t.Fatalf("HandleSpecUpdates: %v", err)
	}

	ds := getContainer(t, r, "ds-1")
	if ds.Spec.DataServicesConfig == nil || !ds.Spec.DataServicesConfig.Catalog {
		t.Error("data-services container was touched while flags are unknown — pods would shrink")
	}
	if ds.Status.LastAppliedSpec != "" {
		t.Errorf("data-services LastAppliedSpec = %q, want empty so it retries", ds.Status.LastAppliedSpec)
	}
	if got := getContainer(t, r, "compute-1"); got.Spec.DriversDistService != "https://drivers.example/new" {
		t.Errorf("compute container not updated: DriversDistService = %q", got.Spec.DriversDistService)
	}
}

func TestBuildRoleContainers_DataServicesCatalogSizing(t *testing.T) {
	for _, sized := range []bool{true, false} {
		cluster := catalogTestCluster("quay.io/weka/catalog-uncached:6", true, sized)
		r := newUpgradeLoop(t, cluster, nil)
		template := allocator.GetWekaClusterTemplate(cluster.Spec.Dynamic)
		template.DataServicesCatalog = sized

		built, skipped, err := r.buildRoleContainers(context.Background(), weka.WekaContainerModeDataServices, 0, 1, template, nil)
		if err != nil || len(skipped) > 0 || len(built) != 1 {
			t.Fatalf("buildRoleContainers: built=%d skipped=%v err=%v", len(built), skipped, err)
		}

		spec := built[0].Spec
		if spec.Hugepages != 1600 {
			t.Errorf("sized=%v Hugepages = %d, want 1600", sized, spec.Hugepages)
		}
		if got := spec.DataServicesConfig != nil && spec.DataServicesConfig.Catalog; got != sized {
			t.Errorf("sized=%v DataServicesConfig.Catalog = %v", sized, got)
		}
	}
}

func TestRollDriveContainers_HoldsTheDrivePhaseOnNodesNotOnSsdProxyV2(t *testing.T) {
	const ns = "weka-operator-system"
	prevNs := globalconfig.Config.OperatorPodNamespace
	globalconfig.Config.OperatorPodNamespace = ns
	t.Cleanup(func() { globalconfig.Config.OperatorPodNamespace = prevNs })
	for image, v2 := range map[string]bool{"roll-v1": false, "roll-v2": true} {
		if err := services.SetFeatureFlags(context.Background(), image, &domain.FeatureFlags{SsdProxyVidLabelAdd: v2}); err != nil {
			t.Fatal(err)
		}
	}
	proxy := func(node, image string) *weka.WekaContainer {
		return &weka.WekaContainer{
			ObjectMeta: metav1.ObjectMeta{Name: "proxy-" + node, Namespace: ns, Labels: map[string]string{domain.WekaLabelMode: weka.WekaContainerModeSSDProxy}},
			Spec:       weka.WekaContainerSpec{Mode: weka.WekaContainerModeSSDProxy, NodeAffinity: weka.NodeName(node)},
			Status:     weka.WekaContainerStatus{NodeAffinity: weka.NodeName(node), LastAppliedImage: image},
		}
	}
	drive := func(name, node, image string) *weka.WekaContainer {
		return &weka.WekaContainer{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
			Spec:       weka.WekaContainerSpec{Mode: weka.WekaContainerModeDrive, NodeAffinity: weka.NodeName(node), ContainerCapacity: 1000, Image: image},
			Status:     weka.WekaContainerStatus{LastAppliedImage: image},
		}
	}
	loop := func(t *testing.T, proxies []*weka.WekaContainer, containers []*weka.WekaContainer, overrides *weka.WekaClusterSpecOverrides) (client.Client, *wekaClusterReconcilerLoop) {
		t.Helper()
		scheme := runtime.NewScheme()
		_ = weka.AddToScheme(scheme)
		var objs []client.Object
		for _, o := range append(proxies, containers...) {
			objs = append(objs, o)
		}
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).
			WithIndex(&weka.WekaContainer{}, "status.nodeAffinity", func(o client.Object) []string {
				return []string{string(o.(*weka.WekaContainer).Status.NodeAffinity)}
			}).Build()
		cluster := &weka.WekaCluster{ObjectMeta: metav1.ObjectMeta{Name: "cl1", Namespace: "default"}, Spec: weka.WekaClusterSpec{Image: "roll-v2", Overrides: overrides}}
		return c, &wekaClusterReconcilerLoop{cluster: cluster, Recorder: events.NewFakeRecorder(16), Throttler: throttling.NewSyncMapThrottler(), Manager: fakeManagerWithScheme{fakeManagerWithClient{c: c}}}
	}
	roll := func(t *testing.T, containers ...*weka.WekaContainer) (client.Client, error) {
		t.Helper()
		c, r := loop(t, []*weka.WekaContainer{proxy("n1", "roll-v1"), proxy("n2", "roll-v2")}, containers, nil)
		return c, r.rollDriveContainers(context.Background(), containers, "roll-v2")
	}
	image := func(t *testing.T, c client.Client, name string) string {
		t.Helper()
		got := &weka.WekaContainer{}
		if err := c.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: name}, got); err != nil {
			t.Fatal(err)
		}
		return got.Spec.Image
	}

	t.Run("a held container keeps every drive container unpatched", func(t *testing.T) {
		c, err := roll(t, drive("a", "n1", "roll-v1"), drive("b", "n2", "roll-v1"), drive("d", "n3", "roll-v1"))
		var wait *lifecycle.WaitError
		if !errors.As(err, &wait) ||
			!strings.Contains(err.Error(), "waiting for ssdproxy v2 on node n1 (run migrate-to-ssdproxy-v2)") ||
			!strings.Contains(err.Error(), "waiting for the ssdproxy on node n3") {
			t.Fatalf("err = %v, want a WaitError naming both held nodes", err)
		}
		for _, name := range []string{"a", "b", "d"} {
			if got := image(t, c, name); got != "roll-v1" {
				t.Errorf("%s patched to %q while a drive container is held", name, got)
			}
		}
	})

	t.Run("upgradeAllAtOnce patches nothing while a drive-sharing node is on v1", func(t *testing.T) {
		a := drive("a", "n1", "roll-v1")
		c, r := loop(t, []*weka.WekaContainer{proxy("n1", "roll-v1")}, []*weka.WekaContainer{a}, &weka.WekaClusterSpecOverrides{UpgradeAllAtOnce: true})
		r.containers = []*weka.WekaContainer{a}
		err := r.handleImageUpgrade(context.Background())
		var wait *lifecycle.WaitError
		if !errors.As(err, &wait) || !strings.Contains(err.Error(), "unset upgradeAllAtOnce") || !strings.Contains(err.Error(), "n1") {
			t.Fatalf("err = %v, want a WaitError asking to unset upgradeAllAtOnce for n1", err)
		}
		if got := image(t, c, "a"); got != "roll-v1" {
			t.Errorf("a patched to %q while its node is on v1", got)
		}
		if ev := <-r.Recorder.(*events.FakeRecorder).Events; !strings.Contains(ev, "WaitingForSsdProxyV2") {
			t.Errorf("event = %q, want WaitingForSsdProxyV2", ev)
		}
	})

	t.Run("with none held, including one the migration flipped, the next container rolls", func(t *testing.T) {
		c, err := roll(t, drive("a", "n1", "roll-v2"), drive("b", "n2", "roll-v1"))
		var wait *lifecycle.WaitError
		if !errors.As(err, &wait) || !strings.Contains(err.Error(), "starting upgrade of container b") {
			t.Fatalf("err = %v, want the rolling upgrade to start b", err)
		}
		if got := image(t, c, "b"); got != "roll-v2" {
			t.Errorf("b not patched: %q", got)
		}
	})
}
