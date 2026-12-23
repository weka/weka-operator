package wekacluster

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/weka/go-steps-engine/throttling"
	weka "github.com/weka/weka-operator/pkg/weka-k8s-api/api/v1alpha1"
	"github.com/weka/weka-operator/pkg/weka-k8s-api/api/v1alpha1/condition"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/weka/weka-operator/internal/config"
	"github.com/weka/weka-operator/internal/cosi/clustersecret"
	"github.com/weka/weka-operator/internal/services"
	"github.com/weka/weka-operator/internal/services/exec"
	"github.com/weka/weka-operator/pkg/util/podexec"
)

// setCosiConfig replaces the global COSI settings for one test.
func setCosiConfig(t *testing.T, cosi config.CosiSettings) {
	saved := config.Config.Cosi
	config.Config.Cosi = cosi
	t.Cleanup(func() { config.Config.Cosi = saved })
}

func cosiTestCluster() *weka.WekaCluster {
	c := &weka.WekaCluster{ObjectMeta: metav1.ObjectMeta{Name: "c1", Namespace: "ns1", UID: "uid-1"}}
	c.Status.Ports.LbPort = 37300
	return c
}

// ownedBy returns the controller reference the operator puts on the cluster's COSI Secret and Service.
func ownedBy(c *weka.WekaCluster) []metav1.OwnerReference {
	return []metav1.OwnerReference{*metav1.NewControllerRef(c, weka.GroupVersion.WithKind("WekaCluster"))}
}

func TestCosiNames(t *testing.T) {
	c := cosiTestCluster()
	if g := cosiGroup(c); g != "c1.ns1" {
		t.Fatalf("default group = %q", g)
	}
	if got := cosiDriverName(cosiGroup(c)); got != "c1.ns1.cosi.weka.io" {
		t.Errorf("driver name = %q", got)
	}
	// the default group has a '.', so its names carry a hash of the raw name
	if got := cosiDeploymentName(cosiGroup(c)); !regexp.MustCompile(`^weka-cosi-c1-ns1-[0-9a-f]{8}$`).MatchString(got) {
		t.Errorf("deployment name = %q", got)
	}
	if got := cosiClassName(cosiGroup(c)); !regexp.MustCompile(`^weka-c1-ns1-[0-9a-f]{8}$`).MatchString(got) {
		t.Errorf("class name = %q", got)
	}
	if got := cosiClassName("shared"); got != "weka-shared" {
		t.Errorf("valid group: class name = %q, want no hash", got)
	}
	if got := cosiS3Endpoint(c); got != "https://weka-s3-c1.ns1.svc:37300" {
		t.Errorf("s3 endpoint = %q", got)
	}
	c.Spec.CosiConfig.CosiGroup = "shared"
	if got := cosiDriverName(cosiGroup(c)); got != "shared.cosi.weka.io" {
		t.Errorf("driver name with cosiGroup = %q", got)
	}

	long1, long2 := strings.Repeat("a", 70)+".x", strings.Repeat("a", 70)+".y"
	n1, n2 := cosiDeploymentName(long1), cosiDeploymentName(long2)
	if len(n1) > 63 || len(n2) > 63 || n1 == n2 {
		t.Errorf("long groups: %q (%d), %q (%d): want distinct names of at most 63", n1, len(n1), n2, len(n2))
	}
	if got := cosiObjectName("weka-", "My_Group."); !regexp.MustCompile(`^weka-my-group-[0-9a-f]{8}$`).MatchString(got) {
		t.Errorf("sanitized = %q", got)
	}
	// groups that sanitize to the same string get distinct, valid names
	dns := regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)
	for _, pair := range [][2]string{{"x-y.z", "x.y-z"}, {"Ab", "ab"}, {strings.Repeat("a", 70) + "-b", strings.Repeat("a", 70) + ".b"}} {
		n1, n2 := cosiDeploymentName(pair[0]), cosiDeploymentName(pair[1])
		if n1 == n2 {
			t.Errorf("groups %q and %q collide: %q", pair[0], pair[1], n1)
		}
		for _, n := range []string{n1, n2} {
			if len(n) > 63 || !dns.MatchString(n) {
				t.Errorf("name %q (%d chars) is not a DNS label", n, len(n))
			}
		}
	}

	// default groups over 50 characters are cut with a hash: they stay distinct and fit the driver name
	a, b := cosiTestCluster(), cosiTestCluster()
	a.Name, b.Name = strings.Repeat("a", 45), strings.Repeat("a", 45)
	a.Namespace, b.Namespace = "namespace-one", "namespace-two"
	ga, gb := cosiGroup(a), cosiGroup(b)
	if ga == gb {
		t.Errorf("long groups collide: %q", ga)
	}
	for _, g := range []string{ga, gb} {
		if n := len(cosiDriverName(g)); n > 63 {
			t.Errorf("driver name %q is %d chars, COSI allows 63", cosiDriverName(g), n)
		}
	}
}

func TestCosiSecretData(t *testing.T) {
	c := cosiTestCluster()
	data := cosiSecretRefreshedData(c, []string{"10.0.0.1:14000", "10.0.0.2:14000"})
	want := map[string]string{
		"organization": "Root", "endpoints": "10.0.0.1:14000,10.0.0.2:14000", "scheme": "https",
		"s3Endpoint": "https://weka-s3-c1.ns1.svc:37300", "allowInsecureHttps": "true",
	}
	for k, v := range want {
		if string(data[k]) != v {
			t.Errorf("%s = %q, want %q", k, data[k], v)
		}
	}
	c.Spec.CosiConfig.EnforceTrustedHttps = true
	if got := string(cosiSecretRefreshedData(c, nil)["allowInsecureHttps"]); got != "false" {
		t.Errorf("allowInsecureHttps with enforceTrustedHttps = %q, want false", got)
	}
}

func TestNewCosiDeployment(t *testing.T) {
	setCosiConfig(t, config.CosiSettings{Image: "quay.io/weka.io/weka-cosi:v1", SidecarImage: "sidecar:v1"})
	defer func(o config.Otel) { config.Config.Otel = o }(config.Config.Otel)
	config.Config.Otel.ExporterOtlpEndpoint, config.Config.Otel.DeploymentIdentifier = "https://collector:4317", "dep-1"
	c := cosiTestCluster()

	d, err := newCosiDeployment(c, "weka-operator-system")
	if err != nil {
		t.Fatal(err)
	}
	if d.Name != cosiDeploymentName("c1.ns1") || d.Namespace != "weka-operator-system" || d.Labels[cosiOwnerLabel] != "uid-1" {
		t.Errorf("meta = %s/%s labels %v", d.Namespace, d.Name, d.Labels)
	}
	pod := d.Spec.Template.Spec
	if pod.ServiceAccountName != "weka-cosi" || len(pod.Containers) != 2 {
		t.Fatalf("pod spec: sa %q, %d containers", pod.ServiceAccountName, len(pod.Containers))
	}
	if s := d.Spec.Strategy; s.Type != appsv1.RecreateDeploymentStrategyType {
		t.Errorf("strategy = %+v, want Recreate", s)
	}
	driver, sidecar := pod.Containers[0], pod.Containers[1]
	if driver.Image != "quay.io/weka.io/weka-cosi:v1" || sidecar.Image != "sidecar:v1" {
		t.Errorf("images = %q, %q", driver.Image, sidecar.Image)
	}
	env := map[string]string{}
	for _, e := range driver.Env {
		env[e.Name] = e.Value
	}
	if env["OTEL_EXPORTER_OTLP_ENDPOINT"] != "https://collector:4317" || env["OTEL_DEPLOYMENT_IDENTIFIER"] != "dep-1" {
		t.Errorf("driver env = %v, want the operator's OTel settings", env)
	}
	wantArgs := []string{"--driver-name=c1.ns1.cosi.weka.io", "--default-secret=ns1/weka-cosi-c1"} // ggignore: a Secret name, not a secret
	if strings.Join(driver.Args, " ") != strings.Join(wantArgs, " ") {
		t.Errorf("driver args = %v, want %v", driver.Args, wantArgs)
	}
	if driver.Env[0].Name != "POD_NAMESPACE" || driver.Env[0].ValueFrom == nil {
		t.Errorf("driver env = %v", driver.Env)
	}

	hash := d.Spec.Template.Annotations[cosiHashAnnotation]
	again, _ := newCosiDeployment(c, "weka-operator-system") //nolint:errcheck // same input as above
	if hash == "" || again.Spec.Template.Annotations[cosiHashAnnotation] != hash {
		t.Errorf("hash not stable: %q vs %q", hash, again.Spec.Template.Annotations[cosiHashAnnotation])
	}
	config.Config.Cosi.Image = "quay.io/weka.io/weka-cosi:v2"
	changed, _ := newCosiDeployment(c, "weka-operator-system") //nolint:errcheck // same input but the image
	if changed.Spec.Template.Annotations[cosiHashAnnotation] == hash {
		t.Error("hash did not change with the driver image")
	}
}

// cosiFakeClient registers every scheme type as namespaced and, with crds, the COSI classes as
// cluster-scoped, so the RESTMapper sees the COSI CRDs only when the test says so.
func cosiFakeClient(t *testing.T, crds bool, objs ...client.Object) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{corev1.AddToScheme, appsv1.AddToScheme, weka.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	mapper := meta.NewDefaultRESTMapper(nil)
	for gvk := range scheme.AllKnownTypes() {
		mapper.Add(gvk, meta.RESTScopeNamespace)
	}
	if crds {
		mapper.Add(cosiBucketClassGVK, meta.RESTScopeRoot)
		mapper.Add(cosiBucketAccessClassGVK, meta.RESTScopeRoot)
		mapper.Add(cosiBucketGVK, meta.RESTScopeRoot)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithRESTMapper(mapper).
		WithObjects(objs...).WithStatusSubresource(&weka.WekaCluster{}).Build()
	if crds {
		return c
	}
	// the fake client lists unstructured kinds without asking the mapper; a real one gets NoMatch
	return withCosiListErr(c, &meta.NoKindMatchError{GroupKind: cosiBucketClassGVK.GroupKind()})
}

// withCosiListErr makes every list of a COSI kind fail with err.
func withCosiListErr(c client.Client, err error) client.Client {
	return interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
		List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if list.GetObjectKind().GroupVersionKind().Group == cosiBucketClassGVK.Group {
				return err
			}
			return cl.List(ctx, list, opts...)
		},
	})
}

func TestEnsureCosiDriver_CrdsMissing(t *testing.T) {
	ctx := context.Background()
	cluster := cosiTestCluster()
	c := cosiFakeClient(t, false, cluster)
	recorder := events.NewFakeRecorder(5)
	throttler := throttling.NewSyncMapThrottler()
	loop := &wekaClusterReconcilerLoop{
		Manager:   fakeManagerWithClient{c: c},
		cluster:   cluster,
		Recorder:  recorder,
		Throttler: throttler.WithPartition("cluster/uid-1"),
	}

	if err := loop.EnsureCosiDriver(ctx); err != nil {
		t.Fatal(err)
	}
	cond := meta.FindStatusCondition(cluster.Status.Conditions, condition.CondCosiDriverDeployed)
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != condition.ReasonCosiCrdsMissing {
		t.Fatalf("condition = %+v, want False/%s", cond, condition.ReasonCosiCrdsMissing)
	}
	select {
	case e := <-recorder.Events:
		if !strings.Contains(e, "Warning") || !strings.Contains(e, "kubectl apply -k") {
			t.Errorf("event = %q", e)
		}
	default:
		t.Error("no event recorded")
	}
	err := c.Get(ctx, client.ObjectKey{Namespace: "ns1", Name: cluster.GetCosiSecretName()}, &corev1.Secret{})
	if !apierrors.IsNotFound(err) {
		t.Errorf("cluster secret: err = %v, want NotFound (nothing is created without the CRDs)", err)
	}
}

func TestCosiDeployAndRemoveDecisions(t *testing.T) {
	s3 := metav1.Condition{Type: condition.CondS3ClusterCreated, Status: metav1.ConditionTrue, Reason: "x"}
	cosi := metav1.Condition{Type: condition.CondCosiDriverDeployed, Status: metav1.ConditionFalse, Reason: condition.ReasonCosiCrdsMissing}
	for _, tc := range []struct {
		name               string
		enabled            bool
		conditions         []metav1.Condition
		expand             bool
		deploy, wantRemove bool
	}{
		{name: "enabled, expand cluster", enabled: true, expand: true, conditions: []metav1.Condition{s3}},
		{name: "enabled with S3", enabled: true, conditions: []metav1.Condition{s3}, deploy: true},
		{name: "enabled without S3", enabled: true},
		{name: "enabled, S3 destroyed after deploy", enabled: true, conditions: []metav1.Condition{cosi}, wantRemove: true},
		{name: "disabled after deploy", conditions: []metav1.Condition{s3, cosi}, wantRemove: true},
		{name: "disabled, never deployed", conditions: []metav1.Condition{s3}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setCosiConfig(t, config.CosiSettings{Enabled: tc.enabled})
			cluster := cosiTestCluster()
			cluster.Status.Conditions = tc.conditions
			if tc.expand {
				cluster.Spec.ExpandEndpoints = []string{"10.0.0.1"}
			}
			loop := &wekaClusterReconcilerLoop{cluster: cluster}
			if got := loop.ShouldDeployCosi(); got != tc.deploy {
				t.Errorf("ShouldDeployCosi = %v, want %v", got, tc.deploy)
			}
			if got := loop.ShouldRemoveCosi(); got != tc.wantRemove {
				t.Errorf("ShouldRemoveCosi = %v, want %v", got, tc.wantRemove)
			}
		})
	}
}

func TestDeleteCosiObjects(t *testing.T) {
	ctx := context.Background()
	cluster := cosiTestCluster()
	deployment := func(name, owner string) *appsv1.Deployment {
		return &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "op", Labels: map[string]string{cosiOwnerLabel: owner}}}
	}
	class := func(name, owner string) *unstructured.Unstructured {
		u := &unstructured.Unstructured{}
		u.SetGroupVersionKind(cosiBucketClassGVK)
		u.SetName(name)
		u.SetLabels(map[string]string{cosiOwnerLabel: owner})
		return u
	}
	c := cosiFakeClient(t, true, cluster,
		deployment("weka-cosi-new", "uid-1"), deployment("weka-cosi-old", "uid-1"), deployment("weka-cosi-other", "uid-2"),
		class("weka-new", "uid-1"), class("weka-old", "uid-1"), class("weka-other", "uid-2"))
	loop := &wekaClusterReconcilerLoop{Manager: fakeManagerWithClient{c: c}, cluster: cluster}

	exists := func(obj client.Object, name string) bool {
		err := c.Get(ctx, client.ObjectKey{Namespace: obj.GetNamespace(), Name: name}, obj)
		return err == nil
	}
	check := func(want map[string]bool) {
		t.Helper()
		for name, keep := range want {
			var obj client.Object = &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: "op"}}
			if !strings.HasPrefix(name, "weka-cosi-") {
				obj = class("", "")
			}
			if got := exists(obj, name); got != keep {
				t.Errorf("%s exists = %v, want %v", name, got, keep)
			}
		}
	}

	// cosiGroup change: the new group's objects and other clusters' objects stay
	if err := loop.deleteCosiObjects(ctx, "op", "weka-cosi-new", "weka-new"); err != nil {
		t.Fatal(err)
	}
	check(map[string]bool{"weka-cosi-new": true, "weka-cosi-old": false, "weka-cosi-other": true, "weka-new": true, "weka-old": false, "weka-other": true})

	// full cleanup removes everything this cluster created, and only that
	if err := loop.deleteCosiObjects(ctx, "op", "", ""); err != nil {
		t.Fatal(err)
	}
	check(map[string]bool{"weka-cosi-new": false, "weka-cosi-other": true, "weka-new": false, "weka-other": true})
}

func TestEnsureCosiDeployment_OtherOwnerUntouched(t *testing.T) {
	ctx := context.Background()
	setCosiConfig(t, config.CosiSettings{Image: "img:v2"})
	cluster := cosiTestCluster()
	existing := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
		Name: "weka-cosi-shared", Namespace: "op", Labels: map[string]string{cosiOwnerLabel: "uid-2"},
	}}
	cluster.Spec.CosiConfig.CosiGroup = "shared"
	ownerCluster := cosiTestCluster()
	ownerCluster.Name, ownerCluster.UID = "c2", "uid-2" // the cluster that runs the group's driver
	c := cosiFakeClient(t, true, cluster, ownerCluster, existing)
	loop := &wekaClusterReconcilerLoop{Manager: fakeManagerWithClient{c: c}, cluster: cluster}

	owner, err := loop.ensureCosiDeployment(ctx, "op")
	if err != nil || owner != "uid-2" {
		t.Fatalf("owner = %q, err = %v; want uid-2", owner, err)
	}
	got := &appsv1.Deployment{}
	if err := c.Get(ctx, client.ObjectKeyFromObject(existing), got); err != nil {
		t.Fatal(err)
	}
	if len(got.Spec.Template.Spec.Containers) != 0 {
		t.Error("a Deployment of another cluster of the group was rewritten")
	}
}

// A Deployment with the driver's name that the operator did not create is never taken over.
func TestEnsureCosiDeployment_UnlabeledRejected(t *testing.T) {
	ctx := context.Background()
	setCosiConfig(t, config.CosiSettings{Image: "img:v2"})
	cluster := cosiTestCluster()
	cluster.Spec.CosiConfig.CosiGroup = "shared"
	existing := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "weka-cosi-shared", Namespace: "op"}}
	c := cosiFakeClient(t, true, cluster, existing)
	loop := &wekaClusterReconcilerLoop{Manager: fakeManagerWithClient{c: c}, cluster: cluster}

	if _, err := loop.ensureCosiDeployment(ctx, "op"); err == nil || !strings.Contains(err.Error(), "not managed by the operator") {
		t.Fatalf("err = %v, want not managed", err)
	}
	got := &appsv1.Deployment{}
	if err := c.Get(ctx, client.ObjectKeyFromObject(existing), got); err != nil {
		t.Fatal(err)
	}
	if len(got.Spec.Template.Spec.Containers) != 0 {
		t.Error("an unmanaged Deployment was rewritten")
	}
}

// EnsureCosiDriver lists the cluster's old driver objects only when the condition does not name the
// current group yet, so a cosiGroup change cleans up and the steady state lists no Deployments.
func TestEnsureCosiDriver_StaleGroupCleanup(t *testing.T) {
	ctx := context.Background()
	setCosiConfig(t, config.CosiSettings{Enabled: true, ClassCreationDisabled: true, Image: "img:v1"})
	defer func(ns, name string) {
		config.Config.OperatorPodNamespace, config.Config.OperatorDeploymentName = ns, name
	}(config.Config.OperatorPodNamespace, config.Config.OperatorDeploymentName)
	config.Config.OperatorPodNamespace, config.Config.OperatorDeploymentName = "op", "weka-operator"
	operator := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "weka-operator", Namespace: "op", UID: "op-uid"}}

	cluster := cosiTestCluster()
	cluster.Spec.CosiConfig.CosiGroup = "g1"
	g1, err := newCosiDeployment(cluster, "op")
	if err != nil {
		t.Fatal(err)
	}
	cluster.Spec.CosiConfig.CosiGroup = "g2"
	g2, err := newCosiDeployment(cluster, "op")
	if err != nil {
		t.Fatal(err)
	}
	cluster.Spec.CosiConfig.CosiGroup = "g1"
	cluster.Status.Conditions = []metav1.Condition{{
		Type: condition.CondCosiDriverDeployed, Status: metav1.ConditionTrue, Reason: condition.ReasonCosiDriverDeployed,
		Message: "driver g1.cosi.weka.io, Deployment op/weka-cosi-g1, default classes disabled",
	}}
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
		Name: cluster.GetCosiSecretName(), Namespace: "ns1", CreationTimestamp: metav1.Now(), OwnerReferences: ownedBy(cluster),
	}, Data: map[string][]byte{"username": []byte(cluster.GetClusterCosiUsername()), "password": []byte("pw")}}
	lists, failDeployment := 0, false
	c := interceptor.NewClient(cosiFakeClient(t, true, cluster, secret, operator, g1, g2).(client.WithWatch), interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, ok := list.(*appsv1.DeploymentList); ok {
				lists++
			}
			return c.List(ctx, list, opts...)
		},
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*appsv1.Deployment); ok && failDeployment {
				return errors.New("injected failure")
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})
	// a group change re-ensures the WEKA user, which needs a container
	loop := newCosiLoop(c, cluster, &cosiExec{users: []string{cluster.GetClusterCosiUsername()}})
	// stored, since a status update reloads the cluster from the client
	setGroup := func(g string) {
		t.Helper()
		cluster.Spec.CosiConfig.CosiGroup = g
		if err := c.Update(ctx, cluster); err != nil {
			t.Fatal(err)
		}
	}

	if err := loop.EnsureCosiDriver(ctx); err != nil {
		t.Fatal(err)
	}
	if lists != 0 {
		t.Errorf("unchanged group: %d Deployment LIST calls, want 0", lists)
	}

	// a switch to g2 that fails midway is not hidden by the old g1 message: switching back cleans up
	setGroup("g2")
	failDeployment = true
	if err := loop.EnsureCosiDriver(ctx); err == nil {
		t.Fatal("injected Deployment failure not returned")
	}
	if meta.IsStatusConditionTrue(cluster.Status.Conditions, condition.CondCosiDriverDeployed) {
		t.Error("condition still True after a failed group change")
	}
	failDeployment = false
	setGroup("g1")
	lists = 0
	if err := loop.EnsureCosiDriver(ctx); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(g2), &appsv1.Deployment{}); !apierrors.IsNotFound(err) {
		t.Errorf("reverted group: g2 Deployment left by the failed switch: err = %v, want NotFound", err)
	}

	setGroup("g2")
	if err := loop.EnsureCosiDriver(ctx); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(g1), &appsv1.Deployment{}); !apierrors.IsNotFound(err) {
		t.Errorf("old group's Deployment: err = %v, want NotFound", err)
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(g2), &appsv1.Deployment{}); err != nil {
		t.Errorf("new group's Deployment: %v", err)
	}
	if cond := meta.FindStatusCondition(cluster.Status.Conditions, condition.CondCosiDriverDeployed); !strings.Contains(cond.Message, "g2.cosi.weka.io") {
		t.Errorf("condition message = %q, want the g2 driver", cond.Message)
	}
}

// cosiExec fakes the wekaauthcli user commands on one WEKA cluster.
type cosiExec struct {
	users                  []string
	failPasswd, failDelete int // calls left to fail
	cmds                   []string
}

func (e *cosiExec) Exec(context.Context, []string) (bytes.Buffer, bytes.Buffer, error) {
	panic("unexpected Exec")
}

func (e *cosiExec) ExecNamed(context.Context, string, []string) (bytes.Buffer, bytes.Buffer, error) {
	panic("unexpected ExecNamed")
}

func (e *cosiExec) ExecSensitive(_ context.Context, _ string, cmd []string) (stdout, stderr bytes.Buffer, err error) {
	script := cmd[len(cmd)-1]
	e.cmds = append(e.cmds, script)
	switch {
	case script == "wekaauthcli user -J":
		users := []services.WekaUserResponse{}
		for _, u := range e.users {
			users = append(users, services.WekaUserResponse{Username: u})
		}
		err = json.NewEncoder(&stdout).Encode(users)
	case strings.HasPrefix(script, "wekaauthcli user delete "):
		if e.failDelete > 0 {
			e.failDelete--
			return stdout, stderr, errors.New("injected failure")
		}
		e.users = slices.DeleteFunc(e.users, func(u string) bool { return u == strings.TrimPrefix(script, "wekaauthcli user delete ") })
	}
	return stdout, stderr, err
}

func (e *cosiExec) ExecSensitiveWithStdin(_ context.Context, _ string, cmd []string, _ string) (stdout, stderr bytes.Buffer, err error) {
	args := cmd[4:] // after: bash -c <script> wekaauthcli
	e.cmds = append(e.cmds, strings.Join(args, " "))
	switch args[1] {
	case "add":
		e.users = append(e.users, args[2])
	case "passwd":
		if e.failPasswd > 0 {
			e.failPasswd--
			err = errors.New("injected failure")
		}
	}
	return stdout, stderr, err
}

type cosiExecService struct {
	exec.ExecService
	e *cosiExec
}

func (s cosiExecService) GetExecutorWithTimeout(context.Context, *weka.WekaContainer, *time.Duration) (podexec.Exec, error) {
	return s.e, nil
}

func newCosiLoop(c client.Client, cluster *weka.WekaCluster, e *cosiExec) *wekaClusterReconcilerLoop {
	return &wekaClusterReconcilerLoop{
		Manager:     fakeManagerWithClient{c: c},
		cluster:     cluster,
		containers:  []*weka.WekaContainer{operationalContainer("drive-0", 14000)},
		ExecService: cosiExecService{e: e},
		Recorder:    events.NewFakeRecorder(5),
		Throttler:   throttling.NewSyncMapThrottler().WithPartition("cluster/" + string(cluster.UID)),
	}
}

// A new Secret's password is set on the WEKA user until that succeeds, also after the driver was deployed.
func TestEnsureCosiCredentials_PasswordRetried(t *testing.T) {
	ctx := context.Background()
	cluster := cosiTestCluster()
	c := cosiFakeClient(t, true, cluster)
	e := &cosiExec{users: []string{cluster.GetClusterCosiUsername()}, failPasswd: 1} // user left from an earlier deployment
	loop := newCosiLoop(c, cluster, e)
	secret := &corev1.Secret{}
	key := client.ObjectKey{Namespace: "ns1", Name: cluster.GetCosiSecretName()}

	if err := loop.ensureCosiCredentials(ctx); err == nil {
		t.Fatal("password sync failure not returned")
	}
	if err := c.Get(ctx, key, secret); err != nil || secret.Annotations[cosiPasswordPendingAnnotation] != "true" {
		t.Fatalf("after a failed sync: err %v, annotations %v; want the pending annotation", err, secret.Annotations)
	}
	password := string(secret.Data["password"])

	// the condition is True, as if the driver had been deployed meanwhile: the pending sync still runs
	cluster.Status.Conditions = []metav1.Condition{{Type: condition.CondCosiDriverDeployed, Status: metav1.ConditionTrue, Reason: condition.ReasonCosiDriverDeployed}}
	if err := loop.ensureCosiCredentials(ctx); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(ctx, key, secret); err != nil || secret.Annotations[cosiPasswordPendingAnnotation] != "" {
		t.Fatalf("after the sync: err %v, annotations %v; want no pending annotation", err, secret.Annotations)
	}
	if string(secret.Data["password"]) != password {
		t.Error("password changed on a retry")
	}
	if n := slices.Index(e.cmds, "user passwd --username "+cluster.GetClusterCosiUsername()); n < 0 || len(e.cmds) != 4 {
		t.Errorf("commands = %q, want two user lists and two passwd", e.cmds)
	}

	// synced and deployed: no WEKA calls
	e.cmds = nil
	if err := loop.ensureCosiCredentials(ctx); err != nil || len(e.cmds) != 0 {
		t.Errorf("steady state: err %v, commands %q; want none", err, e.cmds)
	}
}

// A username edited in the Secret is never used: the password sync would reset that WEKA user's password.
func TestEnsureCosiCredentials_IgnoresSecretUsername(t *testing.T) {
	ctx := context.Background()
	cluster := cosiTestCluster()
	c := cosiFakeClient(t, true, cluster)
	e := &cosiExec{}
	loop := newCosiLoop(c, cluster, e)
	if err := loop.ensureCosiCredentials(ctx); err != nil {
		t.Fatal(err)
	}
	secret := &corev1.Secret{}
	key := client.ObjectKey{Namespace: "ns1", Name: cluster.GetCosiSecretName()}
	if err := c.Get(ctx, key, secret); err != nil {
		t.Fatal(err)
	}
	secret.Data["username"] = []byte("admin")
	metav1.SetMetaDataAnnotation(&secret.ObjectMeta, cosiPasswordPendingAnnotation, "true")
	if err := c.Update(ctx, secret); err != nil {
		t.Fatal(err)
	}

	e.cmds = nil
	if err := loop.ensureCosiCredentials(ctx); err != nil {
		t.Fatal(err)
	}
	for _, cmd := range e.cmds {
		if strings.Contains(cmd, "admin") {
			t.Errorf("command for the Secret's username: %q", cmd)
		}
	}
	if !slices.Contains(e.cmds, "user passwd --username "+cluster.GetClusterCosiUsername()) {
		t.Errorf("commands = %q, want the operator's user password set", e.cmds)
	}
	if err := c.Get(ctx, key, secret); err != nil || string(secret.Data["username"]) != cluster.GetClusterCosiUsername() {
		t.Errorf("username = %q, err %v; want it restored", secret.Data["username"], err)
	}
}

// The condition is set before the first object is created, so a deployment that fails midway is cleaned up.
func TestEnsureCosiDriver_FailureAfterDeploymentKeepsCondition(t *testing.T) {
	ctx := context.Background()
	setCosiConfig(t, config.CosiSettings{Enabled: true, Image: "img:v1"})
	defer func(ns, name string) {
		config.Config.OperatorPodNamespace, config.Config.OperatorDeploymentName = ns, name
	}(config.Config.OperatorPodNamespace, config.Config.OperatorDeploymentName)
	config.Config.OperatorPodNamespace, config.Config.OperatorDeploymentName = "op", "weka-operator"

	cluster := cosiTestCluster()
	operator := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "weka-operator", Namespace: "op", UID: "op-uid"}}
	c := interceptor.NewClient(cosiFakeClient(t, true, cluster, operator).(client.WithWatch), interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if _, ok := obj.(*unstructured.Unstructured); ok {
				return errors.New("injected failure")
			}
			return c.Create(ctx, obj, opts...)
		},
	})
	loop := newCosiLoop(c, cluster, &cosiExec{})

	if err := loop.EnsureCosiDriver(ctx); err == nil {
		t.Fatal("class creation failure not returned")
	}
	if err := c.Get(ctx, client.ObjectKey{Namespace: "op", Name: cosiDeploymentName(cosiGroup(cluster))}, &appsv1.Deployment{}); err != nil {
		t.Fatalf("driver Deployment: %v", err)
	}
	stored := &weka.WekaCluster{}
	if err := c.Get(ctx, client.ObjectKeyFromObject(cluster), stored); err != nil {
		t.Fatal(err)
	}
	cond := meta.FindStatusCondition(stored.Status.Conditions, condition.CondCosiDriverDeployed)
	if !loop.hadCosi() || cond == nil || cond.Reason != condition.ReasonCosiDriverDeploying {
		t.Errorf("stored condition = %+v, want False/%s", cond, condition.ReasonCosiDriverDeploying)
	}
}

// A default class left by a deleted cluster of the group is re-created for this cluster; one of a
// live cluster, or one the operator did not create, stays.
// classCreationDisabled removes this cluster's default classes also while another cluster of the
// group runs the driver: nobody else may delete them.
func TestEnsureCosiDriver_ClassesDisabledWhileOtherClusterRunsDriver(t *testing.T) {
	ctx := context.Background()
	setCosiConfig(t, config.CosiSettings{Enabled: true, Image: "img:v1", ClassCreationDisabled: true})
	defer func(ns, name string) {
		config.Config.OperatorPodNamespace, config.Config.OperatorDeploymentName = ns, name
	}(config.Config.OperatorPodNamespace, config.Config.OperatorDeploymentName)
	config.Config.OperatorPodNamespace, config.Config.OperatorDeploymentName = "op", "weka-operator"

	cluster := cosiTestCluster()
	cluster.Spec.CosiConfig.CosiGroup = "shared"
	cluster.Status.Conditions = []metav1.Condition{{
		Type: condition.CondCosiDriverDeployed, Status: metav1.ConditionTrue, Reason: condition.ReasonCosiDriverDeployed,
		Message: "driver shared.cosi.weka.io, Deployment op/weka-cosi-shared (run by another cluster of the group)",
	}}
	runner := cosiTestCluster()
	runner.Name, runner.UID = "c2", "uid-2"
	driver := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
		Name: cosiDeploymentName("shared"), Namespace: "op", Labels: map[string]string{cosiOwnerLabel: "uid-2"},
	}}
	operator := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "weka-operator", Namespace: "op", UID: "op-uid"}}
	own := func(gvk schema.GroupVersionKind) *unstructured.Unstructured {
		u := &unstructured.Unstructured{}
		u.SetGroupVersionKind(gvk)
		u.SetName(cosiClassName("shared"))
		u.SetLabels(map[string]string{cosiOwnerLabel: "uid-1"})
		return u
	}
	c := cosiFakeClient(t, true, cluster, runner, driver, operator, own(cosiBucketClassGVK), own(cosiBucketAccessClassGVK))
	loop := newCosiLoop(c, cluster, &cosiExec{})

	if err := loop.EnsureCosiDriver(ctx); err != nil {
		t.Fatal(err)
	}
	for _, gvk := range []schema.GroupVersionKind{cosiBucketClassGVK, cosiBucketAccessClassGVK} {
		if err := c.Get(ctx, client.ObjectKey{Name: cosiClassName("shared")}, own(gvk)); !apierrors.IsNotFound(err) {
			t.Errorf("%s: err = %v, want this cluster's default class removed", gvk.Kind, err)
		}
	}
}

func TestEnsureCosiClasses_Takeover(t *testing.T) {
	ctx := context.Background()
	cluster := cosiTestCluster()
	cluster.Spec.CosiConfig.CosiGroup = "shared"
	live := cosiTestCluster()
	live.Name, live.UID = "c2", "uid-2"
	stale := func(gvk schema.GroupVersionKind, owner string) *unstructured.Unstructured {
		u := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"driverName": "old"}}}
		u.SetGroupVersionKind(gvk)
		u.SetName(cosiClassName("shared"))
		if owner != "" {
			u.SetLabels(map[string]string{cosiOwnerLabel: owner})
		}
		return u
	}
	for _, tc := range []struct {
		name, owner string
		takeover    bool
	}{
		{name: "owner deleted", owner: "uid-gone", takeover: true},
		{name: "owner alive", owner: "uid-2"},
		{name: "not created by the operator"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := cosiFakeClient(t, true, cluster, live, stale(cosiBucketClassGVK, tc.owner), stale(cosiBucketAccessClassGVK, tc.owner))
			loop := &wekaClusterReconcilerLoop{Manager: fakeManagerWithClient{c: c}, cluster: cluster}
			if err := loop.ensureCosiClasses(ctx); err != nil {
				t.Fatal(err)
			}
			for _, gvk := range []schema.GroupVersionKind{cosiBucketClassGVK, cosiBucketAccessClassGVK} {
				got := stale(gvk, "")
				if err := c.Get(ctx, client.ObjectKey{Name: cosiClassName("shared")}, got); err != nil {
					t.Fatal(err)
				}
				driver, _, _ := unstructured.NestedString(got.Object, "spec", "driverName") //nolint:errcheck // a missing field fails the check below
				if took := got.GetLabels()[cosiOwnerLabel] == "uid-1" && driver == "shared.cosi.weka.io"; took != tc.takeover {
					t.Errorf("%s: taken over = %v, want %v (labels %v, driver %q)", gvk.Kind, took, tc.takeover, got.GetLabels(), driver)
				}
			}
		})
	}
}

// Both class CRDs are probed: without BucketAccessClass the cluster reports missing CRDs instead of
// creating objects it cannot finish.
// A cluster with COSI v1alpha1 instead of v1alpha2 gets a message that says so, not just "not installed".
func TestEnsureCosiDriver_V1alpha1Only(t *testing.T) {
	ctx := context.Background()
	cluster := cosiTestCluster()
	c := interceptor.NewClient(cosiFakeClient(t, false, cluster).(client.WithWatch), interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if list.GetObjectKind().GroupVersionKind().Version == "v1alpha1" {
				return nil
			}
			return c.List(ctx, list, opts...)
		},
	})
	loop := &wekaClusterReconcilerLoop{
		Manager:   fakeManagerWithClient{c: c},
		cluster:   cluster,
		Recorder:  events.NewFakeRecorder(5),
		Throttler: throttling.NewSyncMapThrottler().WithPartition("cluster/uid-1"),
	}
	if err := loop.EnsureCosiDriver(ctx); err != nil {
		t.Fatal(err)
	}
	cond := meta.FindStatusCondition(cluster.Status.Conditions, condition.CondCosiDriverDeployed)
	if cond == nil || cond.Reason != condition.ReasonCosiCrdsMissing || !strings.Contains(cond.Message, "COSI v1alpha1 is installed") {
		t.Fatalf("condition = %+v, want CosiCrdsMissing about v1alpha1", cond)
	}
}

func TestCosiCrdsInstalledNeedsBothClasses(t *testing.T) {
	ctx := context.Background()
	cluster := cosiTestCluster()
	c := interceptor.NewClient(cosiFakeClient(t, true, cluster).(client.WithWatch), interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if list.GetObjectKind().GroupVersionKind().Kind == cosiBucketAccessClassGVK.Kind+"List" {
				return &meta.NoKindMatchError{GroupKind: cosiBucketAccessClassGVK.GroupKind()}
			}
			return c.List(ctx, list, opts...)
		},
	})
	loop := &wekaClusterReconcilerLoop{Manager: fakeManagerWithClient{c: c}, cluster: cluster}
	if ok, err := loop.cosiCrdsInstalled(ctx); ok || err != nil {
		t.Errorf("installed = %v, err = %v; want false, nil", ok, err)
	}
}

// Cluster deletion waits for the Buckets served through the cluster's Secret: without it their
// deletion could never finish.
func TestCosiBucketsInUse(t *testing.T) {
	ctx := context.Background()
	driver := cosiDriverName(cosiGroup(cosiTestCluster()))
	bucket := func(name, id string) client.Object {
		u := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"driverName": driver}, "status": map[string]any{"bucketID": id}}}
		u.SetGroupVersionKind(cosiBucketGVK)
		u.SetName(name)
		return u
	}
	oldGroup := func(name, id string) client.Object {
		b := bucket(name, id)
		b.(*unstructured.Unstructured).Object["spec"] = map[string]any{"driverName": cosiDriverName("old")}
		return b
	}
	for _, tc := range []struct {
		name      string
		clusterID string
		crds      bool
		objs      []client.Object
		want      []string
	}{
		{"provisioned on this cluster", "g1", true, []client.Object{bucket("b1", "g1/b1"), bucket("b2", "g2/b2")}, []string{"b1"}},
		{"other cluster only", "g1", true, []client.Object{bucket("b2", "g2/b2"), bucket("b3", "g10/b3")}, nil},
		{"static bucket", "g1", true, []client.Object{bucket("b1", "b1")}, nil},
		{"previous cosiGroup, its driver gone", "g1", true, []client.Object{oldGroup("b1", "g1/b1")}, nil},
		{"previous cosiGroup, another cluster runs its driver", "g1", true, []client.Object{oldGroup("b1", "g1/b1"),
			&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: cosiDeploymentName("old"), Namespace: "op"}}}, []string{"b1"}},
		{"not provisioned yet", "g1", true, []client.Object{bucket("b1", "")}, nil},
		{"cluster never formed", "", true, []client.Object{bucket("b1", "/b1")}, nil},
		{"CRDs missing", "g1", false, nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster := cosiTestCluster()
			cluster.Status.ClusterID = tc.clusterID
			c := cosiFakeClient(t, tc.crds, append(tc.objs, cluster)...)
			loop := &wekaClusterReconcilerLoop{Manager: fakeManagerWithClient{c: c}, cluster: cluster}
			got, err := loop.cosiBucketsInUse(ctx, "op")
			if err != nil || !slices.Equal(got, tc.want) {
				t.Errorf("got %v, %v; want %v", got, err, tc.want)
			}
		})
	}
}

// Graceful deletion waits for the Buckets before it pauses any container: removing them needs WEKA up.
func TestGracefulDeletionWaitsForCosiBuckets(t *testing.T) {
	ctx := context.Background()
	cluster := cosiTestCluster()
	cluster.Status.ClusterID = "g1"
	b := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"driverName": cosiDriverName(cosiGroup(cluster))}, "status": map[string]any{"bucketID": "g1/b1"}}}
	b.SetGroupVersionKind(cosiBucketGVK)
	b.SetName("b1")
	cluster.Status.Conditions = []metav1.Condition{
		{Type: condition.CondCosiDriverDeployed, Status: metav1.ConditionTrue, Reason: condition.ReasonCosiDriverDeployed},
		{Type: condition.CondS3ClusterCreated, Status: metav1.ConditionTrue, Reason: "Created"},
	}
	setCosiConfig(t, config.CosiSettings{Enabled: true, Image: "img:v1"})
	defer func(ns, name string) {
		config.Config.OperatorPodNamespace, config.Config.OperatorDeploymentName = ns, name
	}(config.Config.OperatorPodNamespace, config.Config.OperatorDeploymentName)
	config.Config.OperatorPodNamespace, config.Config.OperatorDeploymentName = "op", "weka-operator"
	operator := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "weka-operator", Namespace: "op", UID: "op-uid"}}
	c := cosiFakeClient(t, true, cluster, b, operator)
	loop := newCosiLoop(c, cluster, &cosiExec{})

	err := loop.HandleGracefulDeletion(ctx)
	if err == nil || !strings.Contains(err.Error(), "(b1)") {
		t.Fatalf("err = %v, want wait naming b1", err)
	}
	if loop.containers[0].IsPaused() {
		t.Error("container paused while Buckets exist")
	}
	if err = c.Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: cosiS3ServiceName(cluster)}, &corev1.Service{}); err != nil {
		t.Errorf("S3 Service not restored: %v", err)
	}
	// the cluster Secret was missing (deleted as the wrong-password remedy): the wait restores it and
	// sets its password on WEKA
	secret := &corev1.Secret{}
	if err = c.Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: cluster.GetCosiSecretName()}, secret); err != nil {
		t.Errorf("cluster Secret not restored: %v", err)
	} else if secret.Annotations[cosiPasswordPendingAnnotation] != "" {
		t.Error("restored Secret's password not set on WEKA")
	}
	// an existing Secret is kept in sync too, as in the normal reconcile: a tampered username and stale
	// endpoints would stop the driver from reaching WEKA, and the wait would never end
	endpoints := string(secret.Data[clustersecret.Endpoints])
	secret.Data[clustersecret.Username], secret.Data[clustersecret.Endpoints] = []byte("admin"), []byte("10.0.0.99:14000")
	if err = c.Update(ctx, secret); err != nil {
		t.Fatal(err)
	}
	_ = loop.waitForCosiBuckets(ctx) //nolint:errcheck // waits: Buckets exist
	if err = c.Get(ctx, client.ObjectKeyFromObject(secret), secret); err != nil {
		t.Fatal(err)
	}
	if got := string(secret.Data[clustersecret.Username]); got != cluster.GetClusterCosiUsername() {
		t.Errorf("username = %q, want %q", got, cluster.GetClusterCosiUsername())
	}
	if got := string(secret.Data[clustersecret.Endpoints]); got != endpoints {
		t.Errorf("endpoints = %q, want %q", got, endpoints)
	}

	// paused: no WEKA to set a password on, so the Secret is left alone and the wait names the recovery
	if err = c.Delete(ctx, secret); err != nil {
		t.Fatal(err)
	}
	paused := true
	loop.cluster.Spec.Overrides = &weka.WekaClusterSpecOverrides{Paused: &paused}
	err = loop.waitForCosiBuckets(ctx)
	if err == nil || !strings.Contains(err.Error(), "cancelDeletion") {
		t.Errorf("paused: err = %v, want the cancelDeletion hint", err)
	}
	if getErr := c.Get(ctx, client.ObjectKeyFromObject(secret), &corev1.Secret{}); !apierrors.IsNotFound(getErr) {
		t.Errorf("paused: Secret touched (err %v), want it left absent", getErr)
	}
	if cond := meta.FindStatusCondition(loop.cluster.Status.Conditions, condition.CondCosiDriverDeployed); cond == nil || cond.Reason != condition.ReasonCosiBucketsInUse {
		t.Errorf("condition = %+v, want %s", cond, condition.ReasonCosiBucketsInUse)
	}

	// a paused container, Destroying and a grace period are no proof that the wait passed: still wait
	loop.cluster.Spec.Overrides = nil
	loop.containers[0].Spec.State = weka.ContainerStatePaused
	loop.cluster.Status.Status = weka.WekaClusterStatusDestroying
	loop.cluster.Spec.GracefulDestroyDuration = metav1.Duration{Duration: time.Hour}
	if err = loop.waitForCosiBuckets(ctx); err == nil {
		t.Error("container paused by hand, Destroying: want the wait")
	}
	// the Buckets are gone: the wait passes and records it
	if err = c.Delete(ctx, b); err != nil {
		t.Fatal(err)
	}
	if err = loop.waitForCosiBuckets(ctx); err != nil {
		t.Fatalf("no Buckets: err = %v, want no wait", err)
	}
	if cond := meta.FindStatusCondition(loop.cluster.Status.Conditions, condition.CondCosiDriverDeployed); cond == nil || cond.Reason != condition.ReasonCosiBucketsGone {
		t.Errorf("condition = %+v, want %s", cond, condition.ReasonCosiBucketsGone)
	}
	// a Bucket provisioned after that cannot be deleted once WEKA is paused: deletion goes on without it
	b.SetResourceVersion("")
	if err = c.Create(ctx, b); err != nil {
		t.Fatal(err)
	}
	if err = loop.waitForCosiBuckets(ctx); err != nil {
		t.Errorf("Bucket after the wait passed: err = %v, want no wait", err)
	}
}

// Deletion waits only while the driver could still delete the Buckets: COSI on, S3 up and the cluster
// has run COSI. Expand clusters never get the condition. While waiting, a missing group driver (run by
// a cluster deleted meanwhile) is re-created.
func TestWaitForCosiBucketsOnlyWhileCleanupWorks(t *testing.T) {
	ctx := context.Background()
	defer func(ns, name string) {
		config.Config.OperatorPodNamespace, config.Config.OperatorDeploymentName = ns, name
	}(config.Config.OperatorPodNamespace, config.Config.OperatorDeploymentName)
	config.Config.OperatorPodNamespace, config.Config.OperatorDeploymentName = "op", "weka-operator"
	cosi := metav1.Condition{Type: condition.CondCosiDriverDeployed, Status: metav1.ConditionTrue, Reason: condition.ReasonCosiDriverDeployed}
	s3 := metav1.Condition{Type: condition.CondS3ClusterCreated, Status: metav1.ConditionTrue, Reason: "Created"}
	for _, tc := range []struct {
		name    string
		enabled bool
		conds   []metav1.Condition
		wait    bool
	}{
		{"COSI on, deployed", true, []metav1.Condition{cosi, s3}, true},
		{"COSI turned off", false, []metav1.Condition{cosi, s3}, false},
		{"S3 destroyed, removal not finished", true, []metav1.Condition{cosi}, false},
		{"removed or never deployed", true, []metav1.Condition{s3}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setCosiConfig(t, config.CosiSettings{Enabled: tc.enabled, Image: "img:v1"})
			cluster := cosiTestCluster()
			cluster.Status.ClusterID = "g1"
			cluster.Status.Conditions = tc.conds
			b := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"driverName": cosiDriverName(cosiGroup(cluster))}, "status": map[string]any{"bucketID": "g1/b1"}}}
			b.SetGroupVersionKind(cosiBucketGVK)
			b.SetName("b1")
			operator := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "weka-operator", Namespace: "op", UID: "op-uid"}}
			c := cosiFakeClient(t, true, cluster, b, operator)
			loop := newCosiLoop(c, cluster, &cosiExec{})
			if err := loop.waitForCosiBuckets(ctx); (err != nil) != tc.wait {
				t.Fatalf("err = %v, want wait %v", err, tc.wait)
			}
			d := &appsv1.Deployment{}
			err := c.Get(ctx, client.ObjectKey{Namespace: "op", Name: cosiDeploymentName(cosiGroup(cluster))}, d)
			if tc.wait && (err != nil || d.Labels[cosiOwnerLabel] != string(cluster.UID)) {
				t.Errorf("group driver not re-created while waiting: %v, labels %v", err, d.Labels)
			}
		})
	}
}

// A Service or Secret with a COSI name that the cluster does not control is neither taken over nor
// deleted by removal.
func TestCosiUnmanagedSecretAndServiceUntouched(t *testing.T) {
	ctx := context.Background()
	defer func(ns string) { config.Config.OperatorPodNamespace = ns }(config.Config.OperatorPodNamespace)
	config.Config.OperatorPodNamespace = "op"
	cluster := cosiTestCluster()
	cluster.Status.Conditions = []metav1.Condition{{Type: condition.CondCosiDriverDeployed, Status: metav1.ConditionTrue, Reason: condition.ReasonCosiDriverDeployed}}
	svc := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: cosiS3ServiceName(cluster), Namespace: "ns1"}}
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: cluster.GetCosiSecretName(), Namespace: "ns1"}}
	c := cosiFakeClient(t, true, cluster, svc, secret)
	loop := newCosiLoop(c, cluster, &cosiExec{})

	if err := loop.ensureCosiS3Service(ctx); err == nil || !strings.Contains(err.Error(), "not managed by the operator") {
		t.Errorf("Service: err = %v, want not managed", err)
	}
	if err := loop.ensureCosiCredentials(ctx); err == nil || !strings.Contains(err.Error(), "not managed by the operator") {
		t.Errorf("Secret: err = %v, want not managed", err)
	}
	if err := loop.RemoveCosiDriver(ctx); err != nil {
		t.Fatal(err)
	}
	for _, obj := range []client.Object{svc, secret} {
		if err := c.Get(ctx, client.ObjectKeyFromObject(obj), obj); err != nil || len(obj.GetOwnerReferences()) != 0 {
			t.Errorf("%s: err = %v, owners %v; want kept and unowned", obj.GetName(), err, obj.GetOwnerReferences())
		}
	}
}

// The cluster Secret goes before the WEKA user. If the user delete fails and COSI is enabled again,
// the new Secret makes the operator re-set the remaining user's password; a retried removal finishes.
func TestRemoveCosiDriver_SecretBeforeUser(t *testing.T) {
	ctx := context.Background()
	defer func(ns string) { config.Config.OperatorPodNamespace = ns }(config.Config.OperatorPodNamespace)
	config.Config.OperatorPodNamespace = "op"
	cluster := cosiTestCluster()
	cluster.Status.Conditions = []metav1.Condition{{Type: condition.CondCosiDriverDeployed, Status: metav1.ConditionTrue, Reason: condition.ReasonCosiDriverDeployed}}
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: cluster.GetCosiSecretName(), Namespace: "ns1", OwnerReferences: ownedBy(cluster)}}
	c := cosiFakeClient(t, true, cluster, secret)
	user := cluster.GetClusterCosiUsername()
	e := &cosiExec{users: []string{user}, failDelete: 1}
	loop := newCosiLoop(c, cluster, e)

	if err := loop.RemoveCosiDriver(ctx); err == nil {
		t.Fatal("user delete failure not returned")
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(secret), &corev1.Secret{}); !apierrors.IsNotFound(err) {
		t.Fatalf("cluster Secret after a failed user delete: err = %v, want NotFound", err)
	}
	if !loop.hadCosi() {
		t.Fatal("condition removed before the user was deleted")
	}

	// COSI enabled again: the condition is still True, but the new Secret sets the user's password
	e.cmds = nil
	if err := loop.ensureCosiCredentials(ctx); err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(e.cmds, func(c string) bool { return c == "user passwd --username "+user }) {
		t.Errorf("password of the remaining user not re-set; commands %q", e.cmds)
	}

	if err := loop.RemoveCosiDriver(ctx); err != nil {
		t.Fatal(err)
	}
	if len(e.users) != 0 || loop.hadCosi() {
		t.Errorf("users %v, hadCosi %v; want none and false", e.users, loop.hadCosi())
	}
}

func TestRemoveCosiDriver_CrdsMissingNeedsNoWeka(t *testing.T) {
	ctx := context.Background()
	cluster := cosiTestCluster()
	cluster.Status.Conditions = []metav1.Condition{{Type: condition.CondCosiDriverDeployed, Status: metav1.ConditionFalse, Reason: condition.ReasonCosiCrdsMissing}}
	c := cosiFakeClient(t, false, cluster)
	// no WEKA containers at all: a WEKA call would fail with "no active container found"
	loop := &wekaClusterReconcilerLoop{Manager: fakeManagerWithClient{c: c}, cluster: cluster}
	if err := loop.RemoveCosiDriver(ctx); err != nil {
		t.Fatal(err)
	}
	if loop.hadCosi() {
		t.Fatal("condition not removed")
	}
}

func TestRemoveCosiDriver_CrdsRemovedAfterDeployCleansUp(t *testing.T) {
	ctx := context.Background()
	defer func(ns string) { config.Config.OperatorPodNamespace = ns }(config.Config.OperatorPodNamespace)
	config.Config.OperatorPodNamespace = "op"
	cluster := cosiTestCluster()
	// deployed earlier, then the CRDs were uninstalled; the S3 Service is left, the cluster Secret was
	// deleted by hand, so only the condition shows that objects may exist
	cluster.Status.Conditions = []metav1.Condition{{Type: condition.CondCosiDriverDeployed, Status: metav1.ConditionTrue, Reason: condition.ReasonCosiDriverDeployed}}
	svc := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: cosiS3ServiceName(cluster), Namespace: "ns1", OwnerReferences: ownedBy(cluster)}}
	c := cosiFakeClient(t, false, cluster, svc)
	e := &cosiExec{users: []string{cluster.GetClusterCosiUsername()}}
	loop := newCosiLoop(c, cluster, e)
	if err := loop.EnsureCosiDriver(ctx); err != nil {
		t.Fatal(err)
	}
	if cond := meta.FindStatusCondition(cluster.Status.Conditions, condition.CondCosiDriverDeployed); cond.Reason != condition.ReasonCosiCrdsRemoved {
		t.Fatalf("reason = %s, want %s", cond.Reason, condition.ReasonCosiCrdsRemoved)
	}
	if err := loop.RemoveCosiDriver(ctx); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(svc), &corev1.Service{}); !apierrors.IsNotFound(err) {
		t.Errorf("S3 Service must be removed: %v", err)
	}
	if len(e.users) != 0 || loop.hadCosi() {
		t.Errorf("users %v, hadCosi %v; want none and false", e.users, loop.hadCosi())
	}
}

// The sidecar rejects a driver name with a label that does not start with a letter.
func TestCosiDefaultGroupIsDNS1035(t *testing.T) {
	for _, tc := range []struct{ name, ns string }{
		{"c1", "ns1"}, {"1c", "ns1"}, {"c1", "1ns"}, {"a.9b", "ns"},
		{strings.Repeat("1", 40), strings.Repeat("2", 20)}, {strings.Repeat("a", 45), "9ns"},
	} {
		c := &weka.WekaCluster{ObjectMeta: metav1.ObjectMeta{Name: tc.name, Namespace: tc.ns}}
		driver := cosiDriverName(cosiGroup(c))
		if len(driver) > 63 {
			t.Errorf("%s/%s: driver name %q over 63 characters", tc.ns, tc.name, driver)
		}
		for _, l := range strings.Split(driver, ".") {
			if errs := validation.IsDNS1035Label(l); len(errs) > 0 {
				t.Errorf("%s/%s: driver name %q: label %q: %v", tc.ns, tc.name, driver, l, errs)
			}
		}
	}
	a := &weka.WekaCluster{ObjectMeta: metav1.ObjectMeta{Name: "1db", Namespace: "ns"}}
	b := &weka.WekaCluster{ObjectMeta: metav1.ObjectMeta{Name: "w1db", Namespace: "ns"}}
	if cosiGroup(a) == cosiGroup(b) {
		t.Errorf("clusters 1db and w1db share group %q", cosiGroup(a))
	}
}

// The RESTMapper keeps the mapping of removed CRDs, so the API server answers NotFound: that is
// "CRDs missing" too, and must not block cleanup.
func TestCosiCrdsRemovedWithStaleMapping(t *testing.T) {
	ctx := context.Background()
	cluster := cosiTestCluster()
	c := withCosiListErr(cosiFakeClient(t, true, cluster),
		apierrors.NewNotFound(schema.GroupResource{Group: cosiBucketClassGVK.Group, Resource: "bucketclasses"}, ""))
	loop := newCosiLoop(c, cluster, &cosiExec{})
	if err := loop.EnsureCosiDriver(ctx); err != nil {
		t.Fatal(err)
	}
	if cond := meta.FindStatusCondition(cluster.Status.Conditions, condition.CondCosiDriverDeployed); cond == nil || cond.Reason != condition.ReasonCosiCrdsMissing {
		t.Fatalf("condition = %+v, want %s", cond, condition.ReasonCosiCrdsMissing)
	}
	if err := loop.deleteCosiObjects(ctx, "op", "", ""); err != nil {
		t.Fatalf("cleanup blocked by removed CRDs: %v", err)
	}
}

// Only some containers serve management calls, so the Secret lists every operational one.
func TestEnsureCosiCredentials_AllEndpoints(t *testing.T) {
	ctx := context.Background()
	cluster := cosiTestCluster()
	c := cosiFakeClient(t, true, cluster)
	loop := newCosiLoop(c, cluster, &cosiExec{})
	loop.containers = nil
	for i := range 35 {
		loop.containers = append(loop.containers, operationalContainer("drive-"+strconv.Itoa(i), 14000+100*i))
	}
	if err := loop.ensureCosiCredentials(ctx); err != nil {
		t.Fatal(err)
	}
	secret := &corev1.Secret{}
	if err := c.Get(ctx, client.ObjectKey{Namespace: "ns1", Name: cluster.GetCosiSecretName()}, secret); err != nil {
		t.Fatal(err)
	}
	endpoints := strings.Split(string(secret.Data["endpoints"]), ",")
	if len(endpoints) != 35 || !slices.IsSorted(endpoints) {
		t.Errorf("endpoints = %d, sorted %v; want all 35, sorted", len(endpoints), slices.IsSorted(endpoints))
	}
}

// CRDs installed after CosiCrdsMissing: the reason changes before anything is created, so a deployment
// that then fails midway is still fully removed.
func TestEnsureCosiDriver_CrdsInstalledLaterMarksDeploying(t *testing.T) {
	ctx := context.Background()
	cluster := cosiTestCluster()
	cluster.Status.Conditions = []metav1.Condition{{Type: condition.CondCosiDriverDeployed, Status: metav1.ConditionFalse, Reason: condition.ReasonCosiCrdsMissing}}
	// no WEKA container: the credentials step fails right after the condition is updated
	loop := &wekaClusterReconcilerLoop{Manager: fakeManagerWithClient{c: cosiFakeClient(t, true, cluster)}, cluster: cluster}
	if err := loop.EnsureCosiDriver(ctx); err == nil {
		t.Fatal("want the credentials error")
	}
	if cond := meta.FindStatusCondition(cluster.Status.Conditions, condition.CondCosiDriverDeployed); cond.Reason != condition.ReasonCosiDriverDeploying {
		t.Fatalf("reason = %s, want %s", cond.Reason, condition.ReasonCosiDriverDeploying)
	}
}

// The configuration WekaPolicy can turn COSI off, or on again, but never on without Helm: only the chart
// installs the driver's RBAC and images. An unresolved policy keeps the Helm value.
func TestCosiEnabled(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		helm, policy, resolved bool
		want                   bool
	}{
		{"Helm on, policy follows it", true, true, true, true},
		{"Helm on, policy off", true, false, true, false},
		{"Helm on, policy unresolved", true, false, false, true},
		{"Helm off, policy on", false, true, true, false},
		{"Helm off, policy unresolved", false, false, false, false},
	} {
		if got := cosiEnabled(tc.helm, tc.policy, tc.resolved); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}
