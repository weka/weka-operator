package wekacluster

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/weka/go-steps-engine/lifecycle"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/weka/weka-operator/internal/consts"
	"github.com/weka/weka-operator/internal/services"
	weka "github.com/weka/weka-operator/pkg/weka-k8s-api/api/v1alpha1"
	"github.com/weka/weka-operator/pkg/weka-k8s-api/api/v1alpha1/condition"
)

func okContainer(name string) catalogGateContainer {
	return catalogGateContainer{Name: name, NumCores: 1, Running: true, ProcessUp: true}
}

func TestCatalogLocalGate(t *testing.T) {
	outdated := okContainer("ds-1")
	outdated.Outdated = true
	pending := outdated
	pending.PendingReason = "0/3 nodes are available"
	twoCores := okContainer("ds-2")
	twoCores.NumCores = 2

	cases := []struct {
		name     string
		in       catalogGateInput
		wantSub  string
		wantWarn bool
	}{
		{"open", catalogGateInput{Containers: []catalogGateContainer{okContainer("a"), okContainer("b")}}, "", false},
		{"rotation off", catalogGateInput{Containers: []catalogGateContainer{outdated, okContainer("b")}}, "turn on pod rotation", true},
		{"rotation running", catalogGateInput{RotationEnabled: true, Containers: []catalogGateContainer{outdated, okContainer("b")}}, "waiting for rotation of 1 data-services pods", false},
		{"pending pod named", catalogGateInput{RotationEnabled: true, Containers: []catalogGateContainer{pending, okContainer("b")}}, "ds-1 Pending: 0/3 nodes are available", false},
		{"not one core", catalogGateInput{RotationEnabled: true, Containers: []catalogGateContainer{twoCores, okContainer("b")}}, "ds-2 has 2 cores; catalog needs 1 - delete it to recreate at 1", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reason, warn := catalogLocalGate(tc.in)
			if tc.wantSub == "" && reason != "" {
				t.Fatalf("reason = %q, want open", reason)
			}
			if !strings.Contains(reason, tc.wantSub) {
				t.Fatalf("reason %q does not contain %q", reason, tc.wantSub)
			}
			if warn != tc.wantWarn {
				t.Fatalf("warn = %v, want %v", warn, tc.wantWarn)
			}
		})
	}
}

func TestCatalogProcessGate(t *testing.T) {
	notRunning := okContainer("ds-3")
	notRunning.Running = false
	noProcess := okContainer("ds-4")
	noProcess.ProcessUp = false

	cases := []struct {
		name       string
		containers []catalogGateContainer
		wantSub    string
	}{
		{"two ready", []catalogGateContainer{okContainer("a"), okContainer("b")}, ""},
		{"three ready", []catalogGateContainer{okContainer("a"), okContainer("b"), okContainer("c")}, ""},
		{"not running", []catalogGateContainer{notRunning, okContainer("b")}, "ds-3 not Running"},
		{"process not up", []catalogGateContainer{noProcess, okContainer("b")}, "ds-4 DataService process not UP"},
		{"fewer than two", []catalogGateContainer{okContainer("a")}, "at least 2"},
		{"none", nil, "at least 2"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reason := catalogProcessGate(tc.containers)
			if tc.wantSub == "" && reason != "" {
				t.Fatalf("reason = %q, want open", reason)
			}
			if !strings.Contains(reason, tc.wantSub) {
				t.Fatalf("reason %q does not contain %q", reason, tc.wantSub)
			}
		})
	}
}

func TestCatalogDestroyAction(t *testing.T) {
	cases := map[services.CatalogRefusal]catalogDestroyNext{
		services.CatalogRefusalUnknown:          catalogDestroyWait,
		services.CatalogRefusalNotSetup:         catalogDestroyDone,
		services.CatalogRefusalAlreadySetup:     catalogDestroyWait,
		services.CatalogRefusalIndexingEnabled:  catalogDestroyDisableIndexing,
		services.CatalogRefusalMetadataNotEmpty: catalogDestroyDeleteAll,
		services.CatalogRefusalTaskRunning:      catalogDestroyWait,
	}
	for refusal, want := range cases {
		if got := catalogDestroyAction(refusal); got != want {
			t.Errorf("catalogDestroyAction(%d) = %d, want %d", refusal, got, want)
		}
	}
}

func catalogTestLoop(enabled, created bool) *wekaClusterReconcilerLoop {
	cluster := &weka.WekaCluster{}
	cluster.Spec.Catalog = &weka.CatalogConfig{Enabled: enabled}
	if created {
		cluster.Status.Conditions = []metav1.Condition{{Type: condition.CondCatalogClusterCreated, Status: metav1.ConditionTrue}}
	}
	return &wekaClusterReconcilerLoop{cluster: cluster}
}

func TestCatalogPredicates(t *testing.T) {
	cases := []struct {
		enabled, created                   bool
		wantDestroy, wantEnsure, wantReady bool
	}{
		{false, false, false, false, false},
		{false, true, true, false, false},
		{true, false, false, true, false},
		{true, true, false, true, true},
	}
	for _, tc := range cases {
		loop := catalogTestLoop(tc.enabled, tc.created)
		if got := loop.ShouldDestroyCatalogCluster(); got != tc.wantDestroy {
			t.Errorf("enabled=%v created=%v destroy=%v want %v", tc.enabled, tc.created, got, tc.wantDestroy)
		}
		if got := loop.ShouldEnsureCatalogCluster(); got != tc.wantEnsure {
			t.Errorf("enabled=%v created=%v ensure=%v want %v", tc.enabled, tc.created, got, tc.wantEnsure)
		}
		if got := loop.ShouldEnsureCatalogClusterReady(); got != tc.wantReady {
			t.Errorf("enabled=%v created=%v ready=%v want %v", tc.enabled, tc.created, got, tc.wantReady)
		}
	}
}

func flattenSteps(steps []lifecycle.Step) []lifecycle.Step {
	var out []lifecycle.Step
	for _, s := range steps {
		out = append(out, s)
		if s.HasNestedSteps() {
			out = append(out, flattenSteps(s.GetNestedSteps())...)
		}
	}
	return out
}

func TestCatalogStepsWiring(t *testing.T) {
	flat := flattenSteps(catalogTestLoop(true, true).GetAllSteps())
	indexOf := func(name string) int {
		for i, s := range flat {
			if n := s.GetName(); n == name || n == name+"-fm" {
				return i
			}
		}
		t.Fatalf("%s is not wired into GetAllSteps", name)
		return -1
	}

	order := []string{"EnsureDataServicesGlobalConfig", "DestroyCatalogCluster", "EnsureCatalogCluster", "EnsureCatalogClusterReady", "EnsureCatalogConfig", "MarkAsReady"}
	for i := 1; i < len(order); i++ {
		if indexOf(order[i-1]) >= indexOf(order[i]) {
			t.Errorf("%s must run before %s", order[i-1], order[i])
		}
	}

	states := map[string]string{
		"DestroyCatalogCluster":     "",
		"EnsureCatalogCluster":      condition.CondCatalogClusterCreated,
		"EnsureCatalogClusterReady": condition.CondCatalogClusterReady,
		"EnsureCatalogConfig":       "",
	}
	for name, state := range states {
		s := flat[indexOf(name)]
		if !s.ShouldContinueOnError() {
			t.Errorf("%s must be ContinueOnError", name)
		}
		if got := s.GetStepStateName(); got != state {
			t.Errorf("%s state = %q, want %q", name, got, state)
		}
	}
}

func TestCatalogPodOutdated(t *testing.T) {
	sized := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{consts.CatalogSizedAnnotation: "true"}}}
	tests := []struct {
		name        string
		podOutdated bool
		pod         *corev1.Pod
		want        bool
	}{
		{name: "status flag set", podOutdated: true, pod: sized, want: true},
		{name: "no pod", want: false},
		{name: "pod without the annotation", pod: &corev1.Pod{}, want: true},
		{name: "pod with the annotation", pod: sized, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := &weka.WekaContainer{Status: weka.WekaContainerStatus{PodOutdated: tt.podOutdated}}
			if got := catalogPodOutdated(c, tt.pod); got != tt.want {
				t.Errorf("catalogPodOutdated = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestPendingPodReason(t *testing.T) {
	tests := []struct {
		name string
		pod  *corev1.Pod
		want string
	}{
		{name: "no pod", pod: nil, want: ""},
		{name: "running", pod: &corev1.Pod{Status: corev1.PodStatus{Phase: corev1.PodRunning}}, want: ""},
		{name: "pending without condition", pod: &corev1.Pod{Status: corev1.PodStatus{Phase: corev1.PodPending}}, want: ""},
		{name: "pending unschedulable", pod: &corev1.Pod{Status: corev1.PodStatus{
			Phase: corev1.PodPending,
			Conditions: []corev1.PodCondition{{
				Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Reason: "Unschedulable", Message: "0/3 nodes: Insufficient memory",
			}},
		}}, want: "0/3 nodes: Insufficient memory"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := pendingPodReason(tt.pod); got != tt.want {
				t.Errorf("pendingPodReason = %q, want %q", got, tt.want)
			}
		})
	}
}

// fakeCatalogService embeds the interface so only the catalog calls need bodies; any other call panics.
type fakeCatalogService struct {
	services.WekaService
	calls []string

	destroyErr   error
	indexingErr  error
	deleteAllErr error
	createErr    error
	onCreate     func(ctx context.Context)
	hosts        []services.CatalogHostStatus
	setUp        bool
	processes    []services.Process
	updateErr    error
	updateCfg    *weka.CatalogConfig
}

func (f *fakeCatalogService) DestroyCatalogCluster(context.Context) error {
	f.calls = append(f.calls, "DestroyCatalogCluster")
	return f.destroyErr
}

func (f *fakeCatalogService) SetCatalogIndexing(_ context.Context, enabled bool) error {
	f.calls = append(f.calls, "SetCatalogIndexing("+strconv.FormatBool(enabled)+")")
	return f.indexingErr
}

func (f *fakeCatalogService) DeleteAllCatalogMetadata(context.Context) error {
	f.calls = append(f.calls, "DeleteAllCatalogMetadata")
	return f.deleteAllErr
}

func (f *fakeCatalogService) GetCatalogClusterStatus(context.Context) ([]services.CatalogHostStatus, bool, error) {
	return f.hosts, f.setUp, nil
}

func (f *fakeCatalogService) CreateFilesystem(context.Context, string, string, services.FSParams) error {
	f.calls = append(f.calls, "CreateFilesystem")
	return nil
}

func (f *fakeCatalogService) CreateCatalogCluster(ctx context.Context, _ string) error {
	f.calls = append(f.calls, "CreateCatalogCluster")
	if f.onCreate != nil {
		f.onCreate(ctx)
	}
	return f.createErr
}

func (f *fakeCatalogService) UpdateCatalogConfig(_ context.Context, cfg *weka.CatalogConfig) error {
	f.calls = append(f.calls, "UpdateCatalogConfig")
	f.updateCfg = cfg
	return f.updateErr
}

func (f *fakeCatalogService) ListProcesses(context.Context, services.ProcessListOptions) ([]services.Process, error) {
	return f.processes, nil
}

type outcome int

const (
	outcomeOK outcome = iota
	outcomeWait
	outcomeFail
)

func requireOutcome(t *testing.T, err error, want outcome, contains string) {
	t.Helper()

	switch want {
	case outcomeWait:
		requireWait(t, err, contains)
	case outcomeFail:
		var waitErr *lifecycle.WaitError
		if err == nil || errors.As(err, &waitErr) {
			t.Fatalf("err = %v, want non-wait error", err)
		}
		if !strings.Contains(err.Error(), contains) {
			t.Errorf("err %q does not contain %q", err, contains)
		}
	default:
		if err != nil {
			t.Fatalf("err = %v, want nil", err)
		}
	}
}

func requireCatalogEvent(t *testing.T, loop *wekaClusterReconcilerLoop, want string) {
	t.Helper()

	recorder, ok := loop.Recorder.(*events.FakeRecorder)
	if !ok {
		t.Fatal("loop recorder is not a FakeRecorder")
	}
	got := strings.Join(drainEvents(recorder), "\n")
	if want == "" && got != "" {
		t.Errorf("unexpected events: %s", got)
	}
	if !strings.Contains(got, want) {
		t.Errorf("events %q do not contain %q", got, want)
	}
}

func catalogDSContainer(name string, id int, node weka.NodeName) *weka.WekaContainer {
	c := &weka.WekaContainer{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ns"}}
	c.Spec.Mode = weka.WekaContainerModeDataServices
	c.Spec.NumCores = 1
	c.Spec.NodeAffinity = node
	c.Status.ClusterContainerID = &id
	c.Status.Status = weka.Running
	return c
}

func catalogProcess(containerID int, status string, roles ...string) services.Process {
	return services.Process{Status: status, Roles: roles, Container: &containerID}
}

func newCatalogLoop(t *testing.T, conditions []metav1.Condition, containers ...*weka.WekaContainer) *wekaClusterReconcilerLoop {
	t.Helper()

	rotation := true
	cluster := &weka.WekaCluster{ObjectMeta: metav1.ObjectMeta{Name: "cluster1", Namespace: "ns", UID: "cluster-uid"}}
	cluster.Spec.Overrides = &weka.WekaClusterSpecOverrides{PodRotation: &rotation}
	cluster.Status.Conditions = conditions

	loop := newUpgradeLoop(t, cluster, containers)
	for _, c := range containers {
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
			Name: c.Name, Namespace: c.Namespace, Annotations: map[string]string{consts.CatalogSizedAnnotation: "true"},
		}}
		if err := loop.getClient().Create(context.Background(), pod); err != nil {
			t.Fatal(err)
		}
	}
	return loop
}

func catalogCondition(t *testing.T, loop *wekaClusterReconcilerLoop, condType string) *metav1.Condition {
	t.Helper()

	got := &weka.WekaCluster{}
	if err := loop.getClient().Get(context.Background(), client.ObjectKey{Namespace: "ns", Name: "cluster1"}, got); err != nil {
		t.Fatal(err)
	}
	cond := meta.FindStatusCondition(got.Status.Conditions, condType)
	if cond == nil {
		t.Fatalf("condition %s not set", condType)
	}
	return cond
}

func catalogCreatedAndReady() []metav1.Condition {
	return []metav1.Condition{
		{Type: condition.CondCatalogClusterCreated, Status: metav1.ConditionTrue, Reason: "CreateIssued"},
		{Type: condition.CondCatalogClusterReady, Status: metav1.ConditionTrue, Reason: "Ready"},
		{Type: condition.CondCatalogConfigured, Status: metav1.ConditionTrue, Reason: "Configured", Message: "hash"},
	}
}

func TestDestroyCatalog(t *testing.T) {
	refusal := func(r services.CatalogRefusal) error {
		return &services.CatalogError{Refusal: r, Msg: "refused"}
	}
	const (
		destroy    = "DestroyCatalogCluster"
		noIndexing = "SetCatalogIndexing(false)"
		deleteAll  = "DeleteAllCatalogMetadata"
	)
	created, ready, configured := condition.CondCatalogClusterCreated, condition.CondCatalogClusterReady, condition.CondCatalogConfigured
	all := []string{created, ready, configured}

	cases := []struct {
		name      string
		svc       fakeCatalogService
		want      outcome
		wantMsg   string
		wantCalls []string
		wantFalse []string
		wantEvent string
	}{
		{name: "destroy succeeds", wantCalls: []string{destroy}, wantFalse: all, wantEvent: "CatalogDestroyed"},
		{name: "not set up counts as destroyed", svc: fakeCatalogService{destroyErr: refusal(services.CatalogRefusalNotSetup)}, wantCalls: []string{destroy}, wantFalse: all, wantEvent: "CatalogDestroyed"},
		{name: "indexing enabled disables indexing", svc: fakeCatalogService{destroyErr: refusal(services.CatalogRefusalIndexingEnabled)}, want: outcomeWait, wantMsg: "refused", wantCalls: []string{destroy, noIndexing}, wantFalse: []string{ready, configured}, wantEvent: "CatalogDestroying"},
		{name: "metadata not empty deletes all", svc: fakeCatalogService{destroyErr: refusal(services.CatalogRefusalMetadataNotEmpty)}, want: outcomeWait, wantMsg: "refused", wantCalls: []string{destroy, deleteAll}, wantFalse: []string{ready, configured}, wantEvent: "CatalogDestroying"},
		{name: "delete all already running waits", svc: fakeCatalogService{destroyErr: refusal(services.CatalogRefusalMetadataNotEmpty), deleteAllErr: refusal(services.CatalogRefusalTaskRunning)}, want: outcomeWait, wantMsg: "refused", wantCalls: []string{destroy, deleteAll}, wantFalse: []string{ready, configured}, wantEvent: "CatalogDestroying"},
		{name: "delete all plain error fails", svc: fakeCatalogService{destroyErr: refusal(services.CatalogRefusalMetadataNotEmpty), deleteAllErr: errors.New("boom")}, want: outcomeFail, wantMsg: "boom", wantCalls: []string{destroy, deleteAll}, wantFalse: []string{ready, configured}, wantEvent: "CatalogDestroying"},
		{name: "task running waits", svc: fakeCatalogService{destroyErr: refusal(services.CatalogRefusalTaskRunning)}, want: outcomeWait, wantMsg: "refused", wantCalls: []string{destroy}, wantFalse: []string{ready, configured}, wantEvent: "CatalogDestroying"},
		{name: "plain destroy error fails", svc: fakeCatalogService{destroyErr: errors.New("boom")}, want: outcomeFail, wantMsg: "boom", wantCalls: []string{destroy}, wantFalse: []string{ready, configured}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			loop := newCatalogLoop(t, catalogCreatedAndReady())

			err := loop.destroyCatalog(context.Background(), &tc.svc)

			requireOutcome(t, err, tc.want, tc.wantMsg)
			if !slices.Equal(tc.svc.calls, tc.wantCalls) {
				t.Errorf("calls = %v, want %v", tc.svc.calls, tc.wantCalls)
			}
			for _, typ := range all {
				got := catalogCondition(t, loop, typ)
				wantStatus := metav1.ConditionTrue
				if slices.Contains(tc.wantFalse, typ) {
					wantStatus = metav1.ConditionFalse
					if got.Reason != catalogDestroyReason {
						t.Errorf("%s reason = %q, want %q", typ, got.Reason, catalogDestroyReason)
					}
				}
				if got.Status != wantStatus {
					t.Errorf("%s = %s, want %s", typ, got.Status, wantStatus)
				}
			}
			requireCatalogEvent(t, loop, tc.wantEvent)
		})
	}
}

// failStatusWritesAfter makes every status write after the first n fail, as a conflict with a spec save would.
func failStatusWritesAfter(t *testing.T, loop *wekaClusterReconcilerLoop, n int, reader client.Reader) {
	t.Helper()

	base, ok := loop.getClient().(client.WithWatch)
	if !ok {
		t.Fatal("fake client is not a WithWatch")
	}
	writes := 0
	loop.Manager = fakeManagerWithClient{c: interceptor.NewClient(base, interceptor.Funcs{
		SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			writes++
			if writes > n {
				return errors.New("conflict")
			}
			return c.SubResource(sub).Update(ctx, obj, opts...)
		},
	}), reader: reader}
}

func requireCatalogConditions(t *testing.T, loop *wekaClusterReconcilerLoop, want map[string]metav1.ConditionStatus) {
	t.Helper()

	for typ, status := range want {
		if got := catalogCondition(t, loop, typ).Status; got != status {
			t.Errorf("%s = %s, want %s", typ, got, status)
		}
	}
}

func TestDestroyCatalogFailedSaveSkipsDestroy(t *testing.T) {
	loop := newCatalogLoop(t, catalogCreatedAndReady())
	failStatusWritesAfter(t, loop, 0, nil)
	svc := &fakeCatalogService{}

	err := loop.destroyCatalog(context.Background(), svc)

	requireOutcome(t, err, outcomeFail, "conflict")
	if len(svc.calls) != 0 {
		t.Errorf("calls = %v after a failed save, want none", svc.calls)
	}
}

func TestDestroyCatalogLostFinalWriteKeepsReadyFalse(t *testing.T) {
	loop := newCatalogLoop(t, catalogCreatedAndReady())
	failStatusWritesAfter(t, loop, 1, nil)
	svc := &fakeCatalogService{}

	err := loop.destroyCatalog(context.Background(), svc)

	requireOutcome(t, err, outcomeFail, "conflict")
	requireCatalogConditions(t, loop, map[string]metav1.ConditionStatus{
		condition.CondCatalogClusterCreated: metav1.ConditionTrue,
		condition.CondCatalogClusterReady:   metav1.ConditionFalse,
		condition.CondCatalogConfigured:     metav1.ConditionFalse,
	})
	requireCatalogEvent(t, loop, "")
}

func TestDestroyCatalogDeleteAllRereadsSpec(t *testing.T) {
	enabled := func(t *testing.T, loop *wekaClusterReconcilerLoop) client.Reader {
		latest := loop.cluster.DeepCopy()
		latest.ResourceVersion = ""
		latest.Spec.Catalog = &weka.CatalogConfig{Enabled: true}
		return newFakeClient(t, latest)
	}
	failingGet := func(t *testing.T, loop *wekaClusterReconcilerLoop) client.Reader {
		base, ok := loop.getClient().(client.WithWatch)
		if !ok {
			t.Fatal("fake client is not a WithWatch")
		}
		return interceptor.NewClient(base, interceptor.Funcs{
			Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
				return errors.New("boom")
			},
		})
	}
	cases := []struct {
		name      string
		reader    func(t *testing.T, loop *wekaClusterReconcilerLoop) client.Reader
		want      outcome
		wantMsg   string
		wantCalls []string
		wantEvent string
	}{
		{name: "still disabled deletes all", want: outcomeWait, wantMsg: "refused", wantCalls: []string{"DestroyCatalogCluster", "DeleteAllCatalogMetadata"}, wantEvent: "CatalogDestroying"},
		{name: "re-enabled keeps metadata", reader: enabled, want: outcomeWait, wantMsg: "not issuing delete-all", wantCalls: []string{"DestroyCatalogCluster"}},
		{name: "read error fails", reader: failingGet, want: outcomeFail, wantMsg: "boom", wantCalls: []string{"DestroyCatalogCluster"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// A later destroy pass: Ready and Configured are already False, so no status write precedes delete-all.
			loop := newCatalogLoop(t, []metav1.Condition{
				{Type: condition.CondCatalogClusterCreated, Status: metav1.ConditionTrue, Reason: "CreateIssued"},
				{Type: condition.CondCatalogClusterReady, Status: metav1.ConditionFalse, Reason: catalogDestroyReason},
				{Type: condition.CondCatalogConfigured, Status: metav1.ConditionFalse, Reason: catalogDestroyReason},
			})
			var reader client.Reader
			if tc.reader != nil {
				reader = tc.reader(t, loop)
			}
			failStatusWritesAfter(t, loop, 0, reader)
			svc := &fakeCatalogService{destroyErr: &services.CatalogError{Refusal: services.CatalogRefusalMetadataNotEmpty, Msg: "refused"}}

			err := loop.destroyCatalog(context.Background(), svc)

			requireOutcome(t, err, tc.want, tc.wantMsg)
			if !slices.Equal(svc.calls, tc.wantCalls) {
				t.Errorf("calls = %v, want %v", svc.calls, tc.wantCalls)
			}
			requireCatalogEvent(t, loop, tc.wantEvent)
		})
	}
}

func catalogGateContainers() []*weka.WekaContainer {
	return []*weka.WekaContainer{
		catalogDSContainer("ds-c", 3, "node-c"),
		catalogDSContainer("ds-b", 2, "node-b"),
		catalogDSContainer("ds-a", 1, "node-a"),
		catalogDSContainer("ds-noaff", 4, ""),
	}
}

func TestCatalogGate(t *testing.T) {
	cases := []struct {
		name       string
		processes  []services.Process
		wantSubs   []string
		wantAbsent string
	}{
		{
			name: "two containers with an UP DataServ process",
			processes: []services.Process{
				catalogProcess(1, "UP", "DATASERV"),
				catalogProcess(2, "UP", "DataServ"),
				catalogProcess(3, "DOWN", "DATASERV"),
			},
		},
		{
			name: "one ready names the others sorted and skips containers without a node",
			processes: []services.Process{
				catalogProcess(1, "UP", "DATASERV"),
				catalogProcess(2, "DOWN", "DATASERV"),
				catalogProcess(3, "UP", "COMPUTE"),
				catalogProcess(4, "UP", "DATASERV"),
			},
			wantSubs:   []string{"have 1", "ds-b DataService process not UP, ds-c DataService process not UP"},
			wantAbsent: "ds-noaff",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			loop := newCatalogLoop(t, nil, catalogGateContainers()...)

			err := loop.catalogGate(context.Background(), &fakeCatalogService{processes: tc.processes})

			if tc.wantSubs == nil {
				requireOutcome(t, err, outcomeOK, "")
				return
			}
			requireWait(t, err, tc.wantSubs[0])
			for _, sub := range tc.wantSubs[1:] {
				if !strings.Contains(err.Error(), sub) {
					t.Errorf("err %q does not contain %q", err, sub)
				}
			}
			if strings.Contains(err.Error(), tc.wantAbsent) {
				t.Errorf("err %q must not contain %q", err, tc.wantAbsent)
			}
		})
	}
}

func passingGateService() *fakeCatalogService {
	return &fakeCatalogService{processes: []services.Process{
		catalogProcess(1, "UP", "DATASERV"),
		catalogProcess(2, "UP", "DATASERV"),
	}}
}

func TestEnsureCatalogSavesCreatedBeforeCreate(t *testing.T) {
	loop := newCatalogLoop(t, nil, catalogGateContainers()...)
	svc := passingGateService()
	var seen *metav1.Condition
	svc.onCreate = func(ctx context.Context) {
		got := &weka.WekaCluster{}
		if err := loop.getClient().Get(ctx, client.ObjectKey{Namespace: "ns", Name: "cluster1"}, got); err != nil {
			t.Error(err)
			return
		}
		seen = meta.FindStatusCondition(got.Status.Conditions, condition.CondCatalogClusterCreated)
	}

	if err := loop.ensureCatalog(context.Background(), svc); err != nil {
		t.Fatal(err)
	}

	if seen == nil || seen.Status != metav1.ConditionTrue || seen.Reason != "CreateIssued" {
		t.Fatalf("Created at create time = %+v, want True/CreateIssued", seen)
	}
}

func TestEnsureCatalogFailedSaveSkipsCreate(t *testing.T) {
	loop := newCatalogLoop(t, nil, catalogGateContainers()...)
	base, ok := loop.getClient().(client.WithWatch)
	if !ok {
		t.Fatal("fake client is not a WithWatch")
	}
	loop.Manager = fakeManagerWithClient{c: interceptor.NewClient(base, interceptor.Funcs{
		SubResourceUpdate: func(context.Context, client.Client, string, client.Object, ...client.SubResourceUpdateOption) error {
			return errors.New("conflict")
		},
	})}
	svc := passingGateService()

	err := loop.ensureCatalog(context.Background(), svc)

	requireOutcome(t, err, outcomeFail, "conflict")
	if slices.Contains(svc.calls, "CreateCatalogCluster") {
		t.Fatal("CreateCatalogCluster was called after a failed save")
	}
}

func TestEnsureCatalogThrottlesCreate(t *testing.T) {
	loop := newCatalogLoop(t, nil, catalogGateContainers()...)
	svc := passingGateService()
	svc.createErr = &services.CatalogError{Refusal: services.CatalogRefusalTaskRunning, Msg: "task is running"}

	requireWait(t, loop.ensureCatalog(context.Background(), svc), "task is running")
	requireWait(t, loop.ensureCatalog(context.Background(), svc), "waiting to retry the catalog create")

	for _, call := range []string{"CreateFilesystem", "CreateCatalogCluster"} {
		n := 0
		for _, c := range svc.calls {
			if c == call {
				n++
			}
		}
		if n != 1 {
			t.Errorf("%s called %d times, want 1", call, n)
		}
	}
}

func TestEnsureCatalogAmbiguousCreateFailureKeepsCreated(t *testing.T) {
	loop := newCatalogLoop(t, nil, catalogGateContainers()...)
	svc := passingGateService()
	svc.createErr = errors.New("exec timeout")

	err := loop.ensureCatalog(context.Background(), svc)

	var expected *lifecycle.ExpectedError
	if !errors.As(err, &expected) {
		t.Fatalf("err = %v, want ExpectedError", err)
	}
	if !strings.Contains(err.Error(), "failed to create catalog cluster") {
		t.Errorf("err %q does not name the failed create", err)
	}
	created := catalogCondition(t, loop, condition.CondCatalogClusterCreated)
	if created.Status != metav1.ConditionTrue || created.Reason != "CreateIssued" {
		t.Errorf("Created = %s/%s, want True/CreateIssued", created.Status, created.Reason)
	}
	requireCatalogEvent(t, loop, "CatalogCreateFailed")
}

func TestEnsureCatalogReady(t *testing.T) {
	readyHost := services.CatalogHostStatus{Hostname: "h-0", Memory: "UP", MemoryReason: "NONE", MemoryTarget: 8, MemoryMapped: 8}

	cases := []struct {
		name        string
		svc         fakeCatalogService
		want        outcome
		wantMsg     string
		wantCleared bool
	}{
		{name: "not set up resets Created and Configured", svc: fakeCatalogService{}, want: outcomeWait, wantMsg: "not set up", wantCleared: true},
		{name: "set up without hosts waits", svc: fakeCatalogService{setUp: true}, want: outcomeWait, wantMsg: "not set up"},
		{
			name: "partly mapped host waits with its mapping",
			svc:  fakeCatalogService{setUp: true, hosts: []services.CatalogHostStatus{{Hostname: "h-0", Memory: "UP", MemoryReason: "NONE", MemoryTarget: 16 << 30, MemoryMapped: 8 << 30}}},
			want: outcomeWait, wantMsg: "h-0 memory UP/NONE, 8192/16384 MiB mapped (1 of 1)",
		},
		{name: "mapped hosts are ready", svc: fakeCatalogService{setUp: true, hosts: []services.CatalogHostStatus{readyHost}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			loop := newCatalogLoop(t, catalogCreatedAndReady())

			err := loop.ensureCatalogReady(context.Background(), &tc.svc)

			requireOutcome(t, err, tc.want, tc.wantMsg)
			if len(tc.svc.calls) > 0 {
				t.Errorf("calls = %v, want none", tc.svc.calls)
			}
			for _, typ := range []string{condition.CondCatalogClusterCreated, condition.CondCatalogConfigured} {
				got := catalogCondition(t, loop, typ)
				if tc.wantCleared && (got.Status != metav1.ConditionFalse || got.Reason != "NotSetUp") {
					t.Errorf("%s = %s/%s, want False/NotSetUp", typ, got.Status, got.Reason)
				}
				if !tc.wantCleared && got.Status != metav1.ConditionTrue {
					t.Errorf("%s = %s, want True", typ, got.Status)
				}
			}
		})
	}
}

func defaultCatalogConfig() *weka.CatalogConfig {
	n := func(v int) *int { return &v }
	return &weka.CatalogConfig{
		Enabled:       true,
		IndexInterval: "1d",
		Retention:     weka.CatalogRetention{KeepHourly: n(6), KeepDaily: n(6), KeepWeekly: n(2), KeepMonthly: n(6)},
	}
}

func TestCatalogConfigHash(t *testing.T) {
	n := func(v int) *int { return &v }
	mutations := []struct {
		name   string
		mutate func(*weka.CatalogConfig)
	}{
		{"interval", func(c *weka.CatalogConfig) { c.IndexInterval = "6h" }},
		{"hourly", func(c *weka.CatalogConfig) { c.Retention.KeepHourly = n(5) }},
		{"daily", func(c *weka.CatalogConfig) { c.Retention.KeepDaily = n(5) }},
		{"weekly", func(c *weka.CatalogConfig) { c.Retention.KeepWeekly = n(1) }},
		{"monthly", func(c *weka.CatalogConfig) { c.Retention.KeepMonthly = n(5) }},
		{"zero tier", func(c *weka.CatalogConfig) { c.Retention.KeepHourly = n(0) }},
		{"pause", func(c *weka.CatalogConfig) { c.PauseIngestion = true }},
	}

	if catalogConfigHash(defaultCatalogConfig()) != catalogConfigHash(defaultCatalogConfig()) {
		t.Error("equal configs must hash equal")
	}

	seen := map[string]string{catalogConfigHash(defaultCatalogConfig()): "base"}
	for _, m := range mutations {
		t.Run(m.name, func(t *testing.T) {
			cfg := defaultCatalogConfig()
			m.mutate(cfg)

			h := catalogConfigHash(cfg)
			if other, dup := seen[h]; dup {
				t.Errorf("hash equals the one of %s", other)
			}
			seen[h] = m.name
		})
	}
}

func TestShouldEnsureCatalogConfig(t *testing.T) {
	created := metav1.Condition{Type: condition.CondCatalogClusterCreated, Status: metav1.ConditionTrue}
	ready := metav1.Condition{Type: condition.CondCatalogClusterReady, Status: metav1.ConditionTrue}
	configured := func(status metav1.ConditionStatus, msg string) metav1.Condition {
		return metav1.Condition{Type: condition.CondCatalogConfigured, Status: status, Message: msg}
	}

	cases := []struct {
		name       string
		enabled    bool
		conditions []metav1.Condition
		want       bool
	}{
		{"disabled", false, []metav1.Condition{created, ready}, false},
		{"not created", true, nil, false},
		{"created, not ready", true, []metav1.Condition{created}, false},
		{"ready without condition", true, []metav1.Condition{created, ready}, true},
		{"configured with matching hash", true, []metav1.Condition{created, ready, configured(metav1.ConditionTrue, catalogConfigHash(defaultCatalogConfig()))}, false},
		{"configured with stale hash", true, []metav1.Condition{created, ready, configured(metav1.ConditionTrue, "stale")}, true},
		{"rejected", true, []metav1.Condition{created, ready, configured(metav1.ConditionFalse, "bad interval")}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := defaultCatalogConfig()
			cfg.Enabled = tc.enabled
			loop := &wekaClusterReconcilerLoop{cluster: &weka.WekaCluster{}}
			loop.cluster.Spec.Catalog = cfg
			loop.cluster.Status.Conditions = tc.conditions

			if got := loop.ShouldEnsureCatalogConfig(); got != tc.want {
				t.Errorf("ShouldEnsureCatalogConfig = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestEnsureCatalogConfig(t *testing.T) {
	cfg := defaultCatalogConfig()

	cases := []struct {
		name       string
		updateErr  error
		want       outcome
		wantMsg    string
		wantStatus metav1.ConditionStatus
		wantReason string
		wantEvent  string
	}{
		{name: "success stores the hash", wantStatus: metav1.ConditionTrue, wantReason: "Configured", wantMsg: catalogConfigHash(cfg)},
		{
			name:      "WEKA refusal is surfaced and waits",
			updateErr: &services.CatalogError{Refusal: services.CatalogRefusalUnknown, Msg: "keep points exceed 32"},
			want:      outcomeWait, wantStatus: metav1.ConditionFalse, wantReason: "Rejected", wantMsg: "keep points exceed 32", wantEvent: "CatalogConfigRejected",
		},
		{name: "plain error fails", updateErr: errors.New("boom"), want: outcomeFail, wantMsg: "boom"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			loop := newCatalogLoop(t, nil)
			loop.cluster.Spec.Catalog = cfg
			svc := &fakeCatalogService{updateErr: tc.updateErr}

			err := loop.ensureCatalogConfig(context.Background(), svc)

			requireOutcome(t, err, tc.want, tc.wantMsg)
			if svc.updateCfg != cfg {
				t.Errorf("UpdateCatalogConfig got %p, want the spec config %p", svc.updateCfg, cfg)
			}
			requireCatalogEvent(t, loop, tc.wantEvent)
			if tc.want == outcomeFail {
				if meta.FindStatusCondition(loop.cluster.Status.Conditions, condition.CondCatalogConfigured) != nil {
					t.Error("Configured must stay unset on a plain error")
				}
				return
			}
			cond := catalogCondition(t, loop, condition.CondCatalogConfigured)
			if cond.Status != tc.wantStatus || cond.Reason != tc.wantReason || cond.Message != tc.wantMsg {
				t.Errorf("Configured = %s/%s/%q, want %s/%s/%q", cond.Status, cond.Reason, cond.Message, tc.wantStatus, tc.wantReason, tc.wantMsg)
			}
		})
	}
}
