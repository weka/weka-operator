package wekacontainer

import (
	"testing"

	"github.com/weka/weka-operator/internal/config"
	weka "github.com/weka/weka-operator/pkg/weka-k8s-api/api/v1alpha1"
)

func TestNeedsDrivesToAllocate_SharedDrivesDynamicScalingGate(t *testing.T) {
	saved := config.Config.DriveSharing.EnableDynamicDriveScaling
	t.Cleanup(func() { config.Config.DriveSharing.EnableDynamicDriveScaling = saved })

	container := func(vds int) *weka.WekaContainer {
		return &weka.WekaContainer{
			Spec:   weka.WekaContainerSpec{Mode: weka.WekaContainerModeDrive, ContainerCapacity: 1000},
			Status: weka.WekaContainerStatus{Allocations: &weka.ContainerAllocations{VirtualDrives: make([]weka.VirtualDrive, vds)}},
		}
	}
	for _, tc := range []struct {
		dynamic bool
		vds     int
		want    bool
	}{
		{dynamic: false, vds: 0, want: true},
		{dynamic: true, vds: 0, want: true},
		{dynamic: false, vds: 1, want: false},
		{dynamic: true, vds: 1, want: true},
	} {
		config.Config.DriveSharing.EnableDynamicDriveScaling = tc.dynamic
		r := &containerReconcilerLoop{container: container(tc.vds)}
		if got := r.NeedsDrivesToAllocate(); got != tc.want {
			t.Errorf("dynamic=%v, virtual drives=%d: got %v, want %v", tc.dynamic, tc.vds, got, tc.want)
		}
	}
}
