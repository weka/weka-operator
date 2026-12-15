package operations

import (
	"context"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	weka "github.com/weka/weka-operator/pkg/weka-k8s-api/api/v1alpha1"
)

func TestEnsureDaemonSet_SetsOwnerReference(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := appsv1.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme: %v", err)
	}
	if err := weka.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme: %v", err)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).Build()

	owner := &weka.WekaClient{ObjectMeta: metav1.ObjectMeta{Name: "clients", Namespace: "ns", UID: "client-uid"}}
	op := &PrePullImageOperation{
		client: c,
		scheme: scheme,
		payload: &PrePullImagePayload{
			TargetImage: "registry/weka:4.4.1",
			OwnerKind:   "WekaClient",
			OwnerMeta:   owner,
			Role:        "client",
		},
		namespace: owner.Namespace,
		ownerUID:  string(owner.UID),
	}

	if err := op.EnsureDaemonSet(context.Background()); err != nil {
		t.Fatalf("EnsureDaemonSet: %v", err)
	}

	dsName := GetPrePullDaemonSetName("clients-client", op.payload.TargetImage)
	got := &appsv1.DaemonSet{}
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: "ns", Name: dsName}, got); err != nil {
		t.Fatalf("get DaemonSet: %v", err)
	}

	ref := metav1.GetControllerOf(got)
	if ref == nil || ref.Kind != "WekaClient" || ref.Name != "clients" || ref.UID != "client-uid" {
		t.Errorf("controller ref = %+v, want WekaClient clients/client-uid", ref)
	}
}
