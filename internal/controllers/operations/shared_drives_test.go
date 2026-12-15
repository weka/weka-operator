package operations

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/weka/weka-operator/internal/consts"
	"github.com/weka/weka-operator/internal/pkg/domain"
)

func TestClearSharedDrivesFromNode(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "node-a", Annotations: map[string]string{
			consts.AnnotationSharedDrives: `[` +
				`{"physical_uuid":"u1","serial":"s1","capacity_gib":100,"type":"TLC"},` +
				`{"physical_uuid":"u2","serial":"s2","capacity_gib":200,"type":"QLC"},` +
				`{"physical_uuid":"u3","serial":"s3","capacity_gib":300,"type":"TLC"},` +
				`{"serial":"s4","capacity_gib":400,"type":"TLC"}]`,
		}},
		Status: corev1.NodeStatus{
			Capacity:    corev1.ResourceList{consts.ResourceSharedDrivesCapacity: resource.MustParse("400"), consts.ResourcesSharedDrivesCapacityQLC: resource.MustParse("200")},
			Allocatable: corev1.ResourceList{consts.ResourceSharedDrivesCapacity: resource.MustParse("400"), consts.ResourcesSharedDrivesCapacityQLC: resource.MustParse("200")},
		},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(node).WithStatusSubresource(node).Build()
	ctx := context.Background()

	// Run twice: the second call must be a no-op that leaves the same result.
	for i := 0; i < 2; i++ {
		if err := clearSharedDrivesFromNode(ctx, c, "node-a"); err != nil {
			t.Fatalf("call %d: %v", i, err)
		}
	}

	got := &corev1.Node{}
	if err := c.Get(ctx, types.NamespacedName{Name: "node-a"}, got); err != nil {
		t.Fatal(err)
	}
	drives, _, err := domain.ReadNodeSharedDrives(got)
	if err != nil {
		t.Fatal(err)
	}
	if len(drives) != 0 {
		t.Fatalf("remaining drives = %+v, want none: unsigned entries are stripped too", drives)
	}
	tlc, qlc := got.Status.Capacity[consts.ResourceSharedDrivesCapacity], got.Status.Capacity[consts.ResourcesSharedDrivesCapacityQLC]
	if tlc.Value() != 0 || qlc.Value() != 0 {
		t.Errorf("capacity tlc=%d qlc=%d, want 0 and 0", tlc.Value(), qlc.Value())
	}
	allocTLC := got.Status.Allocatable[consts.ResourceSharedDrivesCapacity]
	if allocTLC.Value() != 0 {
		t.Errorf("allocatable tlc=%d, want 0", allocTLC.Value())
	}
}
