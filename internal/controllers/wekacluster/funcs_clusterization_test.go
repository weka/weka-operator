package wekacluster

import (
	"context"
	"strings"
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
	containers := func(drive, compute int) []*weka.WekaContainer {
		return append(newContainers(weka.WekaContainerModeDrive, drive), newContainers(weka.WekaContainerModeCompute, compute)...)
	}
	deleting := &weka.WekaContainer{
		ObjectMeta: metav1.ObjectMeta{DeletionTimestamp: &metav1.Time{}},
		Spec:       weka.WekaContainerSpec{Mode: weka.WekaContainerModeDrive},
	}
	expandWith := func(tmpl *weka.WekaClusterTemplate) *weka.WekaCluster {
		return &weka.WekaCluster{Spec: weka.WekaClusterSpec{ExpandEndpoints: expand, Dynamic: tmpl}}
	}

	tests := []struct {
		name       string
		cluster    *weka.WekaCluster
		containers []*weka.WekaContainer
		want       int
	}{
		{
			name:       "new auto-full-drives cluster waits for the form-cluster minimums",
			cluster:    &weka.WekaCluster{},
			containers: containers(3, 3),
			want:       config.Consts.FormClusterMinDriveContainers + config.Consts.FormClusterMinComputeContainers,
		},
		{
			name:    "expand cluster with both counts pinned waits for them",
			cluster: expandWith(&weka.WekaClusterTemplate{DriveContainers: 3, ComputeContainers: 3}),
			want:    6,
		},
		{
			name:       "auto-full-drives expand cluster on 3 nodes waits for its 3+3 containers",
			cluster:    expandWith(&weka.WekaClusterTemplate{}),
			containers: append(containers(3, 3), deleting),
			want:       6,
		},
		{
			name:       "expand cluster whose compute selector matches no node waits only for its drives",
			cluster:    expandWith(nil),
			containers: containers(3, 0),
			want:       3,
		},
		{
			name:       "expand cluster waits for the created containers of an unset role",
			cluster:    expandWith(&weka.WekaClusterTemplate{ComputeContainers: 4}),
			containers: containers(2, 4),
			want:       6,
		},
		{
			name:    "expand cluster with no containers yet waits for at least one",
			cluster: expandWith(nil),
			want:    1,
		},
		{
			name:       "expand cluster is capped at the form-cluster maximums",
			cluster:    expandWith(nil),
			containers: containers(12, 12),
			want:       config.Consts.FormClusterMaxDriveContainers + config.Consts.FormClusterMaxComputeContainers,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := formClusterExpected(tt.cluster, tt.containers); got != tt.want {
				t.Errorf("formClusterExpected() = %d, want %d", got, tt.want)
			}
		})
	}
}

func TestFormClusterMinReady(t *testing.T) {
	if got := formClusterMinReady(&weka.WekaCluster{}); got != 0 {
		t.Errorf("new cluster: formClusterMinReady() = %d, want 0 (formClusterMinimums covers it)", got)
	}
	expand := &weka.WekaCluster{Spec: weka.WekaClusterSpec{ExpandEndpoints: []string{"10.0.0.1:14000"}}}
	if got := formClusterMinReady(expand); got != 1 {
		t.Errorf("expand cluster: formClusterMinReady() = %d, want 1", got)
	}
}

// An expand cluster has no per-role minimum and unhealthy containers count as ignored, so without
// formClusterMinReady a cluster whose containers are all Unhealthy passed with nothing ready.
func TestInitialContainersReadyExpandNeedsAReadyContainer(t *testing.T) {
	container := func(mode string, status weka.ContainerStatus) *weka.WekaContainer {
		return &weka.WekaContainer{
			Spec:   weka.WekaContainerSpec{Mode: mode},
			Status: weka.WekaContainerStatus{Status: status},
		}
	}
	tests := []struct {
		name       string
		containers []*weka.WekaContainer
		wantErr    string
	}{
		{
			name: "all unhealthy waits",
			containers: []*weka.WekaContainer{
				container(weka.WekaContainerModeDrive, weka.Unhealthy),
				container(weka.WekaContainerModeCompute, weka.Unhealthy),
			},
			wantErr: "not enough containers ready",
		},
		{
			name: "one running and one unhealthy passes",
			containers: []*weka.WekaContainer{
				container(weka.WekaContainerModeDrive, weka.Running),
				container(weka.WekaContainerModeCompute, weka.Unhealthy),
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			loop := &wekaClusterReconcilerLoop{
				cluster:    &weka.WekaCluster{Spec: weka.WekaClusterSpec{ExpandEndpoints: []string{"10.0.0.1:14000"}}},
				containers: tt.containers,
			}
			err := loop.InitialContainersReady(context.Background())
			switch {
			case tt.wantErr == "" && err != nil:
				t.Fatalf("InitialContainersReady() = %v, want nil", err)
			case tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)):
				t.Fatalf("InitialContainersReady() = %v, want an error containing %q", err, tt.wantErr)
			}
		})
	}
}
