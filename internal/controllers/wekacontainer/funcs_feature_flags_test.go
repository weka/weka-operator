package wekacontainer

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/weka/go-steps-engine/lifecycle"
	"github.com/weka/go-steps-engine/throttling"
	weka "github.com/weka/weka-operator/pkg/weka-k8s-api/api/v1alpha1"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	"github.com/weka/weka-operator/internal/config"
	"github.com/weka/weka-operator/internal/controllers/operations"
	"github.com/weka/weka-operator/internal/pkg/domain"
	"github.com/weka/weka-operator/internal/services"
)

// Virtual drives are allocated only when the container's image and the node's ssdproxy agree on
// the version; v1 and v2 do not mix.
func TestSsdProxyUsesVidLabel_WaitsOnVersionMismatch(t *testing.T) {
	ctx := context.Background()
	prevNs := config.Config.OperatorPodNamespace
	config.Config.OperatorPodNamespace = "operator"
	t.Cleanup(func() { config.Config.OperatorPodNamespace = prevNs })
	cacheSsdProxyFlags(t)

	for _, tt := range []struct {
		name, containerImage, runningImage, proxyImage string
		wantV2, wantWait                               bool
	}{
		{name: "both v1", containerImage: "img-v1", proxyImage: "img-v1"},
		{name: "both v2", containerImage: "img-v2", proxyImage: "img-v2", wantV2: true},
		{name: "v2 container on a v1 proxy", containerImage: "img-v2", proxyImage: "img-v1", wantWait: true},
		{name: "v1 container on a v2 proxy", containerImage: "img-v1", proxyImage: "img-v2", wantWait: true},
		// After migrate-to-ssdproxy-v2's Upgrading, before the container is READY on its new image.
		{name: "spec.image v2 still running v1, on a v2 proxy", containerImage: "img-v2", runningImage: "img-v1", proxyImage: "img-v2", wantV2: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			_ = weka.AddToScheme(scheme)
			proxy := &weka.WekaContainer{
				ObjectMeta: metav1.ObjectMeta{Name: "proxy", Namespace: "operator", Labels: map[string]string{"weka.io/mode": weka.WekaContainerModeSSDProxy}},
				Spec:       weka.WekaContainerSpec{Mode: weka.WekaContainerModeSSDProxy, NodeAffinity: "n1"},
				Status:     weka.WekaContainerStatus{NodeAffinity: "n1", LastAppliedImage: tt.proxyImage},
			}
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(proxy).
				WithIndex(&weka.WekaContainer{}, "status.nodeAffinity", func(o client.Object) []string {
					return []string{string(o.(*weka.WekaContainer).Status.NodeAffinity)}
				}).Build()
			container := &weka.WekaContainer{
				ObjectMeta: metav1.ObjectMeta{Name: "drive", Namespace: "tenant"},
				Spec:       weka.WekaContainerSpec{Mode: weka.WekaContainerModeDrive, NodeAffinity: "n1", Image: tt.containerImage},
				Status:     weka.WekaContainerStatus{LastAppliedImage: tt.runningImage},
			}
			recorder := events.NewFakeRecorder(10)
			r := &containerReconcilerLoop{Client: c, container: container, Recorder: recorder, ThrottlingMap: throttling.NewSyncMapThrottler()}

			v2, err := r.ssdProxyUsesVidLabel(ctx)
			var wait *lifecycle.WaitError
			if tt.wantWait {
				if !errors.As(err, &wait) {
					t.Fatalf("err = %v, want a WaitError", err)
				}
				select {
				case event := <-recorder.Events:
					for _, want := range []string{"Warning", "SsdProxyVersionMismatch", "node n1", tt.proxyImage, tt.containerImage, "migrate-to-ssdproxy-v2"} {
						if !strings.Contains(event, want) {
							t.Errorf("event = %q, want it to contain %q", event, want)
						}
					}
				default:
					t.Error("expected a Warning event, got none")
				}
				return
			}
			if err != nil || v2 != tt.wantV2 {
				t.Fatalf("got (%v, %v), want (%v, nil)", v2, err, tt.wantV2)
			}
		})
	}
}

type fakeFlagsManager struct {
	manager.Manager
	c client.Client
}

func (f fakeFlagsManager) GetClient() client.Client   { return f.c }
func (f fakeFlagsManager) GetScheme() *runtime.Scheme { return f.c.Scheme() }

func cacheSsdProxyFlags(t *testing.T) {
	t.Helper()
	for image, v2 := range map[string]bool{"img-v1": false, "img-v2": true} {
		if err := services.SetFeatureFlags(context.Background(), image, &domain.FeatureFlags{SsdProxyVidLabelAdd: v2}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestEnsureSsdProxyVersionLabel(t *testing.T) {
	ctx := context.Background()
	const ns = "operator"
	prevNs := config.Config.OperatorPodNamespace
	config.Config.OperatorPodNamespace = ns
	t.Cleanup(func() { config.Config.OperatorPodNamespace = prevNs })
	cacheSsdProxyFlags(t)

	for _, tt := range []struct {
		name, specImage, runningImage, nodeLabel string
		want                                     string
		wantPatch, wantWait                      bool
	}{
		{name: "running v1", specImage: "img-v2", runningImage: "img-v1", want: "v1", wantPatch: true},
		{name: "running v2", specImage: "img-v1", runningImage: "img-v2", want: "v2", wantPatch: true},
		{name: "not started reads spec.image", specImage: "img-v2", want: "v2", wantPatch: true},
		{name: "unchanged is not patched", runningImage: "img-v2", nodeLabel: "v2", want: "v2"},
		{name: "unreadable flags leave the node alone", runningImage: "img-unfetched", nodeLabel: "v1", want: "v1", wantWait: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			_ = weka.AddToScheme(scheme)
			_ = v1.AddToScheme(scheme)
			node := &v1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n1"}}
			if tt.nodeLabel != "" {
				node.Labels = map[string]string{domain.WekaLabelSsdProxyVersion: tt.nodeLabel}
			}
			// An existing ad-hoc container means the flags are still being fetched.
			adhoc := &weka.WekaContainer{ObjectMeta: metav1.ObjectMeta{Name: operations.GetFeatureFlagsAdhocContainerName("img-unfetched"), Namespace: ns}}
			patches := 0
			c := interceptor.NewClient(fake.NewClientBuilder().WithScheme(scheme).WithObjects(node.DeepCopy(), adhoc).Build(), interceptor.Funcs{
				Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					patches++
					return c.Patch(ctx, obj, patch, opts...)
				},
			})
			proxy := &weka.WekaContainer{
				ObjectMeta: metav1.ObjectMeta{Name: "proxy", Namespace: ns},
				Spec:       weka.WekaContainerSpec{Mode: weka.WekaContainerModeSSDProxy, NodeAffinity: "n1", Image: tt.specImage},
				Status:     weka.WekaContainerStatus{LastAppliedImage: tt.runningImage},
			}
			r := &containerReconcilerLoop{Client: c, Manager: fakeFlagsManager{c: c}, container: proxy, node: node}

			err := r.ensureSsdProxyVersionLabel(ctx)
			var wait *lifecycle.WaitError
			if tt.wantWait != errors.As(err, &wait) || (!tt.wantWait && err != nil) {
				t.Fatalf("err = %v, wantWait %v", err, tt.wantWait)
			}
			if (patches > 0) != tt.wantPatch {
				t.Errorf("patches = %d, wantPatch %v", patches, tt.wantPatch)
			}
			got := &v1.Node{}
			if err := c.Get(ctx, client.ObjectKey{Name: "n1"}, got); err != nil {
				t.Fatal(err)
			}
			if v := got.Labels[domain.WekaLabelSsdProxyVersion]; v != tt.want {
				t.Errorf("label = %q, want %q", v, tt.want)
			}
		})
	}
}

func TestRequireSsdProxyVersion(t *testing.T) {
	ctx := context.Background()
	cacheSsdProxyFlags(t)

	for _, tt := range []struct {
		name      string
		container weka.WekaContainerSpec
		bound     bool
		wantNotIn string
	}{
		{name: "unbound drive-sharing drive on v1", container: weka.WekaContainerSpec{Mode: weka.WekaContainerModeDrive, DriveCapacity: 100, Image: "img-v1"}, wantNotIn: "v2"},
		{name: "unbound drive-sharing drive on v2", container: weka.WekaContainerSpec{Mode: weka.WekaContainerModeDrive, ContainerCapacity: 100, Image: "img-v2"}, wantNotIn: "v1"},
		{name: "bound drive-sharing drive", container: weka.WekaContainerSpec{Mode: weka.WekaContainerModeDrive, DriveCapacity: 100, Image: "img-v2"}, bound: true},
		{name: "full-drives drive", container: weka.WekaContainerSpec{Mode: weka.WekaContainerModeDrive, Image: "img-v2"}},
		{name: "compute", container: weka.WekaContainerSpec{Mode: weka.WekaContainerModeCompute, Image: "img-v2"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			container := &weka.WekaContainer{ObjectMeta: metav1.ObjectMeta{Name: "c", Namespace: "tenant"}, Spec: tt.container}
			if tt.bound {
				container.Status.NodeAffinity = "n1"
			}
			pod := &v1.Pod{Spec: v1.PodSpec{Affinity: &v1.Affinity{}}}
			r := &containerReconcilerLoop{container: container}

			if err := r.requireSsdProxyVersion(ctx, pod); err != nil {
				t.Fatal(err)
			}
			var got []v1.NodeSelectorRequirement
			if na := pod.Spec.Affinity.NodeAffinity; na != nil {
				for _, term := range na.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms {
					for _, req := range term.MatchExpressions {
						if req.Key == domain.WekaLabelSsdProxyVersion {
							got = append(got, req)
						}
					}
				}
			}
			if tt.wantNotIn == "" {
				if len(got) != 0 {
					t.Fatalf("got %v, want no ssdproxy version requirement", got)
				}
				return
			}
			if len(got) != 1 || got[0].Operator != v1.NodeSelectorOpNotIn || len(got[0].Values) != 1 || got[0].Values[0] != tt.wantNotIn {
				t.Fatalf("got %v, want NotIn [%s]", got, tt.wantNotIn)
			}
		})
	}
}
