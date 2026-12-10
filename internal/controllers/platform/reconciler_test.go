package platform

import (
	"context"
	"errors"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/weka/weka-operator/internal/config"
	"github.com/weka/weka-operator/internal/controllers/operations/csi"
	"github.com/weka/weka-operator/pkg/weka-k8s-api/api/v1alpha1"
)

func newTestReconciler(t *testing.T, withSCC bool, objs ...client.Object) (*Reconciler, client.Client) {
	t.Helper()
	config.Config.OperatorPodNamespace = "weka-test"
	config.Config.Csi.Enabled = true

	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	setManaged(t, true)
	mapper := meta.NewDefaultRESTMapper(nil)
	for gvk, namespaced := range allowedKinds {
		if gvk == sccGVK && !withSCC {
			continue
		}
		scope := meta.RESTScopeRoot
		if namespaced {
			scope = meta.RESTScopeNamespace
		}
		mapper.Add(gvk, scope)
	}

	c := fake.NewClientBuilder().WithScheme(scheme).WithRESTMapper(mapper).
		WithStatusSubresource(&v1alpha1.WekaPolicy{}).WithObjects(objs...).Build()
	r, err := NewReconciler(c, mapper, Components(), &gateState{})
	if err != nil {
		t.Fatal(err)
	}
	return r, c
}

func policy(installationEnabled *bool) *v1alpha1.WekaPolicy {
	p := &v1alpha1.WekaPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "configuration", Namespace: "weka-test"},
		Spec:       v1alpha1.WekaPolicySpec{Payload: v1alpha1.PolicyPayload{Configuration: &v1alpha1.ConfigurationPayload{}}},
		Status:     v1alpha1.WekaPolicyStatus{Status: "Active", LastRunTime: metav1.Now()},
	}
	if installationEnabled != nil {
		p.Spec.Payload.Configuration.Csi = &v1alpha1.CsiSpec{InstallationEnabled: installationEnabled}
	}
	return p
}

func reconcileSingleton(t *testing.T, r *Reconciler) {
	t.Helper()
	_, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Name: singletonName}})
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
}

func getPolicy(t *testing.T, c client.Client) *v1alpha1.WekaPolicy {
	t.Helper()
	got := &v1alpha1.WekaPolicy{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "weka-test", Name: "configuration"}, got); err != nil {
		t.Fatal(err)
	}
	return got
}

func componentStatus(t *testing.T, p *v1alpha1.WekaPolicy, name string) v1alpha1.ComponentStatus {
	t.Helper()
	if p.Status.TypedStatus != nil {
		for _, cs := range p.Status.TypedStatus.Components {
			if cs.Name == name {
				return cs
			}
		}
	}
	t.Fatalf("no status for component %q in %+v", name, p.Status.TypedStatus)
	return v1alpha1.ComponentStatus{}
}

func countManaged(t *testing.T, c client.Client) int {
	t.Helper()
	total := 0
	for gvk := range allowedKinds {
		list := &unstructured.UnstructuredList{}
		list.SetGroupVersionKind(schema.GroupVersionKind{Group: gvk.Group, Version: gvk.Version, Kind: gvk.Kind + "List"})
		if err := c.List(context.Background(), list, client.HasLabels{LabelComponent}); err != nil {
			if meta.IsNoMatchError(err) || runtime.IsNotRegisteredError(err) {
				continue
			}
			t.Fatal(err)
		}
		total += len(list.Items)
	}
	return total
}

func TestReconcileWithoutPolicyAppliesDefaults(t *testing.T) {
	r, c := newTestReconciler(t, true)
	reconcileSingleton(t, r)
	if n := countManaged(t, c); n != 12 {
		t.Fatalf("managed objects = %d, want 12", n)
	}
	if !r.gate.wait(context.Background(), "csi-base") {
		t.Fatal("csi-base must be ready with the default settings")
	}
}

func TestReconcileAppliesRestoresAndPrunes(t *testing.T) {
	ctx := context.Background()
	r, c := newTestReconciler(t, true, policy(nil))

	reconcileSingleton(t, r)
	if n := countManaged(t, c); n != 12 {
		t.Fatalf("managed objects = %d, want 12", n)
	}
	if !r.gate.wait(ctx, "csi-base") {
		t.Fatal("csi-base should be ready after apply")
	}

	sa := &corev1.ServiceAccount{}
	if err := c.Get(ctx, types.NamespacedName{Namespace: "weka-test", Name: "csi-wekafs-node-sa"}, sa); err != nil {
		t.Fatal(err)
	}
	if sa.Labels[LabelManagedBy] != ManagedByValue || sa.Labels[LabelComponent] != "csi-base" {
		t.Errorf("labels = %v", sa.Labels)
	}
	if len(sa.OwnerReferences) != 0 {
		t.Errorf("ownerReferences = %v, want none", sa.OwnerReferences)
	}

	if cs := componentStatus(t, getPolicy(t, c), "csi-base"); cs.Phase != v1alpha1.ComponentPhaseApplied || cs.Objects != 12 {
		t.Errorf("csi-base status = %+v", cs)
	}

	// drift repair: a deleted object comes back
	if err := c.Delete(ctx, sa); err != nil {
		t.Fatal(err)
	}
	reconcileSingleton(t, r)
	if err := c.Get(ctx, client.ObjectKeyFromObject(sa), &corev1.ServiceAccount{}); err != nil {
		t.Fatalf("service account not restored: %v", err)
	}

	// an object carrying the component label that is no longer rendered is pruned; unlabelled objects stay
	stale := &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: "stale", Labels: map[string]string{LabelManagedBy: ManagedByValue, LabelComponent: "csi-base"}}}
	foreign := &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: "foreign"}}
	for _, o := range []client.Object{stale, foreign} {
		if err := c.Create(ctx, o); err != nil {
			t.Fatal(err)
		}
	}
	reconcileSingleton(t, r)
	if err := c.Get(ctx, client.ObjectKeyFromObject(stale), &rbacv1.ClusterRole{}); !apierrors.IsNotFound(err) {
		t.Errorf("stale object not pruned: %v", err)
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(foreign), &rbacv1.ClusterRole{}); err != nil {
		t.Errorf("unlabelled object touched: %v", err)
	}

	// disabling the component removes everything it applied
	off := false
	got := getPolicy(t, c)
	got.Spec.Payload.Configuration.Csi = &v1alpha1.CsiSpec{InstallationEnabled: &off}
	if err := c.Update(ctx, got); err != nil {
		t.Fatal(err)
	}
	reconcileSingleton(t, r)
	if n := countManaged(t, c); n != 0 {
		t.Fatalf("managed objects after disable = %d, want 0", n)
	}
	if cs := componentStatus(t, getPolicy(t, c), "csi-base"); cs.Phase != v1alpha1.ComponentPhaseDisabled {
		t.Errorf("phase = %s, want Disabled", cs.Phase)
	}
}

func TestReconcileSkipsObjectsOfUnservedAPIs(t *testing.T) {
	r, c := newTestReconciler(t, false, policy(nil))
	reconcileSingleton(t, r)
	if n := countManaged(t, c); n != 10 {
		t.Fatalf("managed objects = %d, want 10", n)
	}
	if msg := componentStatus(t, getPolicy(t, c), "csi-base").Message; !strings.HasPrefix(msg, "skipped, API not served: SecurityContextConstraints ") {
		t.Errorf("message = %q", msg)
	}
}

func TestReconcileContinuesPastFailedObjectAndKeepsItsObjects(t *testing.T) {
	ctx := context.Background()
	r, c := newTestReconciler(t, true, policy(nil))
	reconcileSingleton(t, r)

	failing := true
	r.client = interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{Apply: func(ctx context.Context, cl client.WithWatch, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
		if named, ok := obj.(interface{ GetName() string }); ok && failing && named.GetName() == "csi-wekafs-node-sa" {
			return errors.New("boom")
		}
		return cl.Apply(ctx, obj, opts...)
	}})
	if _, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: singletonName}}); err == nil {
		t.Fatal("want error from the failed object")
	}
	if n := countManaged(t, c); n != 12 {
		t.Fatalf("managed objects = %d, want 12 (nothing pruned, other objects applied)", n)
	}
	if cs := componentStatus(t, getPolicy(t, c), "csi-base"); cs.Phase != v1alpha1.ComponentPhaseError || !strings.Contains(cs.Message, "csi-wekafs-node-sa") {
		t.Errorf("csi-base status = %+v", cs)
	}
	if r.gate.wait(ctx, "csi-base") {
		t.Error("csi-base must not be ready after an apply error")
	}
}

func TestReconcileKeepsStatusStableWhenNothingChanged(t *testing.T) {
	r, c := newTestReconciler(t, true, policy(nil))
	reconcileSingleton(t, r)
	first := getPolicy(t, c)
	reconcileSingleton(t, r)
	second := getPolicy(t, c)
	if first.ResourceVersion != second.ResourceVersion {
		t.Errorf("status was rewritten without a change: resourceVersion %s -> %s", first.ResourceVersion, second.ResourceVersion)
	}
}

func TestReconcileHonoursPolicyDisablingCsi(t *testing.T) {
	off := false
	r, c := newTestReconciler(t, true, policy(&off))
	reconcileSingleton(t, r)
	if n := countManaged(t, c); n != 0 {
		t.Fatalf("managed objects = %d, want 0", n)
	}
	if r.gate.wait(context.Background(), "csi-base") {
		t.Error("a disabled component is not ready")
	}
}

func TestReconcileLeavesPolicyWithoutStatusAlone(t *testing.T) {
	p := policy(nil)
	p.Status = v1alpha1.WekaPolicyStatus{}
	r, c := newTestReconciler(t, true, p)
	reconcileSingleton(t, r)
	if got := getPolicy(t, c); got.Status.TypedStatus != nil {
		t.Errorf("typed status written before the policy controller set the required fields: %+v", got.Status)
	}
}

func TestReconcileKeepsDisabledCsiBaseWhileCsiWorkloadsExist(t *testing.T) {
	ctx := context.Background()
	r, c := newTestReconciler(t, true, policy(nil))
	reconcileSingleton(t, r)
	applied := countManaged(t, c)

	csiController := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
		Name: "csi-controller", Namespace: "weka-test", Labels: map[string]string{csi.DriverNameLabel: "csi.weka.io"},
	}}
	if err := c.Create(ctx, csiController); err != nil {
		t.Fatal(err)
	}
	off := false
	got := getPolicy(t, c)
	got.Spec.Payload.Configuration.Csi = &v1alpha1.CsiSpec{InstallationEnabled: &off}
	if err := c.Update(ctx, got); err != nil {
		t.Fatal(err)
	}

	res, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: singletonName}})
	if err != nil {
		t.Fatal(err)
	}
	if n := countManaged(t, c); n != applied {
		t.Fatalf("managed objects while csi workloads exist = %d, want %d", n, applied)
	}
	if res.RequeueAfter != inUseRequeue {
		t.Errorf("requeue = %s, want %s", res.RequeueAfter, inUseRequeue)
	}

	if err := c.Delete(ctx, csiController); err != nil {
		t.Fatal(err)
	}
	reconcileSingleton(t, r)
	if n := countManaged(t, c); n != 0 {
		t.Fatalf("managed objects after csi workloads are gone = %d, want 0", n)
	}
}
