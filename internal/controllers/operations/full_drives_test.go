package operations

import (
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/weka/weka-operator/internal/consts"
	"github.com/weka/weka-operator/internal/pkg/domain"
)

// TestDropFullDriveSerials: a drive re-signed for the proxy must leave weka.io/weka-full-drives and
// weka.io/drives, or a full-drives container can still be scheduled onto it.
func TestDropFullDriveSerials(t *testing.T) {
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node1", Annotations: map[string]string{
		consts.AnnotationWekaFullDrives: `[{"serial":"SN1","capacity_gib":100},{"serial":"SN2","capacity_gib":100}]`,
	}}}
	domain.SetNodeDriveAllocatable(node, []string{"SN1", "SN2"}, nil)

	changed, err := DropFullDriveSerials(node, []string{"SN1", "SN-SHARED-ONLY"})
	if err != nil || !changed {
		t.Fatalf("DropFullDriveSerials = %v, %v; want true, nil", changed, err)
	}
	full, err := domain.ReadDriveAnnotations(node.Annotations[consts.AnnotationWekaFullDrives])
	if err != nil {
		t.Fatal(err)
	}
	if serials := domain.DriveEntrySerials(full); !slices.Equal(serials, []string{"SN2"}) {
		t.Errorf("weka-full-drives serials = %v, want [SN2]", serials)
	}
	if drives := node.Status.Allocatable[consts.ResourceDrives]; drives.Value() != 1 {
		t.Errorf("weka.io/drives allocatable = %d, want 1", drives.Value())
	}

	if changed, err := DropFullDriveSerials(node, []string{"SN1"}); err != nil || changed {
		t.Errorf("second drop = %v, %v; want false, nil", changed, err)
	}
}
