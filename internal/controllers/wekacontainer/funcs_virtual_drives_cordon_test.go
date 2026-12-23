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

	"github.com/weka/weka-operator/internal/config"
)

// On a cordoned node whose ssdproxy has no pod, or one never placed, VD removal waits and tells the user how
// to choose: uncordon, or skipVirtualDrivesRemoval.
func TestRemoveVirtualDrivesOnCordonedNodeWithoutProxyPod(t *testing.T) {
	prevNs := config.Config.OperatorPodNamespace
	config.Config.OperatorPodNamespace = "operator"
	t.Cleanup(func() { config.Config.OperatorPodNamespace = prevNs })

	for _, tc := range []struct {
		name                 string
		unboundPod, notFound bool
	}{
		{name: "no pod"},
		{name: "unbound pod", unboundPod: true},
		{name: "proxy re-created, never placed", notFound: true},
	} {
		t.Run(tc.name, func(t *testing.T) { testProxyPodMissing(t, tc.unboundPod, tc.notFound) })
	}
}

func testProxyPodMissing(t *testing.T, unboundPod, notFound bool) {
	scheme := runtime.NewScheme()
	if err := weka.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := v1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	proxy := &weka.WekaContainer{
		ObjectMeta: metav1.ObjectMeta{Name: "weka-drives-proxy-n1", Namespace: "operator", Labels: map[string]string{"weka.io/mode": weka.WekaContainerModeSSDProxy}},
		Spec:       weka.WekaContainerSpec{Mode: weka.WekaContainerModeSSDProxy, NodeAffinity: "n1"},
		Status:     weka.WekaContainerStatus{NodeAffinity: "n1", Status: weka.PodTerminating},
	}
	if notFound {
		proxy.Status = weka.WekaContainerStatus{}
	}
	objs := []client.Object{proxy}
	if unboundPod {
		objs = append(objs, &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: proxy.Name, Namespace: proxy.Namespace}})
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).
		WithIndex(&weka.WekaContainer{}, "status.nodeAffinity", func(o client.Object) []string {
			return []string{string(o.(*weka.WekaContainer).Status.NodeAffinity)}
		}).Build()
	drive := &weka.WekaContainer{
		ObjectMeta: metav1.ObjectMeta{Name: "drive", Namespace: "tenant"},
		Spec: weka.WekaContainerSpec{
			Mode: weka.WekaContainerModeDrive, NodeAffinity: "n1", ContainerCapacity: 1000,
		},
		Status: weka.WekaContainerStatus{Allocations: &weka.ContainerAllocations{
			VirtualDrives: []weka.VirtualDrive{{VirtualUUID: "v1"}},
		}},
	}
	recorder := events.NewFakeRecorder(10)
	r := &containerReconcilerLoop{
		Client: c, container: drive, Recorder: recorder, ThrottlingMap: throttling.NewSyncMapThrottler(),
		node: &v1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n1"}, Spec: v1.NodeSpec{Unschedulable: true}},
	}

	err := r.RemoveVirtualDrives(context.Background())
	var wait *lifecycle.WaitError
	if !errors.As(err, &wait) {
		t.Fatalf("err = %v, want a WaitError", err)
	}
	select {
	case event := <-recorder.Events:
		for _, want := range []string{"VirtualDrivesRemovalBlocked", "cordoned", "skipVirtualDrivesRemoval"} {
			if !strings.Contains(event, want) {
				t.Errorf("event = %q, want it to contain %q", event, want)
			}
		}
	default:
		t.Error("no event recorded")
	}
}
