package wekacluster

import (
	"testing"

	weka "github.com/weka/weka-operator/pkg/weka-k8s-api/api/v1alpha1"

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
