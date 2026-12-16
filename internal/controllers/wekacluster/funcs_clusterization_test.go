package wekacluster

import (
	"testing"

	weka "github.com/weka/weka-operator/pkg/weka-k8s-api/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/weka/weka-operator/internal/config"
)

func TestFormClusterMinimums(t *testing.T) {
	wantDrive := config.Consts.FormClusterMinDriveContainers
	wantCompute := config.Consts.FormClusterMinComputeContainers

	tests := []struct {
		name        string
		cluster     *weka.WekaCluster
		wantDrive   int
		wantCompute int
	}{
		{
			name:        "new cluster waits for the form-cluster minimums",
			cluster:     &weka.WekaCluster{},
			wantDrive:   wantDrive,
			wantCompute: wantCompute,
		},
		{
			name: "expand cluster joins an existing cluster and skips them",
			cluster: &weka.WekaCluster{Spec: weka.WekaClusterSpec{
				ExpandEndpoints: []string{"10.0.0.1:14000"},
			}},
			wantDrive:   0,
			wantCompute: 0,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			drive, compute := formClusterMinimums(tt.cluster)
			if drive != tt.wantDrive || compute != tt.wantCompute {
				t.Errorf("formClusterMinimums() = (%d, %d), want (%d, %d)", drive, compute, tt.wantDrive, tt.wantCompute)
			}
		})
	}
}

func TestFormClusterExpected(t *testing.T) {
	expand := []string{"10.0.0.1:14000"}
	newContainers := func(mode string, n int) []*weka.WekaContainer {
		var out []*weka.WekaContainer
		for range n {
			out = append(out, &weka.WekaContainer{Spec: weka.WekaContainerSpec{Mode: mode}})
		}
		return out
	}
	deleting := &weka.WekaContainer{
		ObjectMeta: metav1.ObjectMeta{DeletionTimestamp: &metav1.Time{}},
		Spec:       weka.WekaContainerSpec{Mode: weka.WekaContainerModeDrive},
	}
	threePerRole := append(newContainers(weka.WekaContainerModeDrive, 3), newContainers(weka.WekaContainerModeCompute, 3)...)

	tests := []struct {
		name        string
		cluster     *weka.WekaCluster
		containers  []*weka.WekaContainer
		wantDrive   int
		wantCompute int
	}{
		{
			name:        "new auto-full-drives cluster waits for the form-cluster minimums",
			cluster:     &weka.WekaCluster{},
			containers:  threePerRole,
			wantDrive:   config.Consts.FormClusterMinDriveContainers,
			wantCompute: config.Consts.FormClusterMinComputeContainers,
		},
		{
			name: "expand cluster with pinned counts waits for them",
			cluster: &weka.WekaCluster{Spec: weka.WekaClusterSpec{
				ExpandEndpoints: expand,
				Dynamic:         &weka.WekaClusterTemplate{DriveContainers: 3, ComputeContainers: 3},
			}},
			wantDrive:   3,
			wantCompute: 3,
		},
		{
			name: "auto-full-drives expand cluster on 3 nodes waits for its 3+3 containers",
			cluster: &weka.WekaCluster{Spec: weka.WekaClusterSpec{
				ExpandEndpoints: expand,
				Dynamic:         &weka.WekaClusterTemplate{},
			}},
			containers:  append(threePerRole, deleting),
			wantDrive:   3,
			wantCompute: 3,
		},
		{
			name: "auto-full-drives expand cluster with no containers yet waits for one per role",
			cluster: &weka.WekaCluster{Spec: weka.WekaClusterSpec{
				ExpandEndpoints: expand,
			}},
			wantDrive:   1,
			wantCompute: 1,
		},
		{
			name: "auto-full-drives expand cluster is capped at the form-cluster maximums",
			cluster: &weka.WekaCluster{Spec: weka.WekaClusterSpec{
				ExpandEndpoints: expand,
			}},
			containers:  append(newContainers(weka.WekaContainerModeDrive, 12), newContainers(weka.WekaContainerModeCompute, 12)...),
			wantDrive:   config.Consts.FormClusterMaxDriveContainers,
			wantCompute: config.Consts.FormClusterMaxComputeContainers,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			drive, compute := formClusterExpected(tt.cluster, tt.containers)
			if drive != tt.wantDrive || compute != tt.wantCompute {
				t.Errorf("formClusterExpected() = (%d, %d), want (%d, %d)", drive, compute, tt.wantDrive, tt.wantCompute)
			}
		})
	}
}
