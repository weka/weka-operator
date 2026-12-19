package validation

import (
	"context"
	"testing"

	weka "github.com/weka/weka-operator/pkg/weka-k8s-api/api/v1alpha1"
)

func catalogCluster(enabled bool, dynamic *weka.WekaClusterTemplate) *weka.WekaCluster {
	return &weka.WekaCluster{Spec: weka.WekaClusterSpec{
		Catalog: &weka.CatalogConfig{Enabled: enabled},
		Dynamic: dynamic,
	}}
}

func TestClusterCatalogRequirements(t *testing.T) {
	tests := []struct {
		name    string
		cluster *weka.WekaCluster
		wantN   int
	}{
		{name: "catalog nil", cluster: &weka.WekaCluster{Spec: weka.WekaClusterSpec{Dynamic: &weka.WekaClusterTemplate{}}}, wantN: 0},
		{name: "disabled skips", cluster: catalogCluster(false, &weka.WekaClusterTemplate{DataServicesContainers: 0, DataServicesCores: 3}), wantN: 0},
		{name: "cores unset counts as 1", cluster: catalogCluster(true, &weka.WekaClusterTemplate{DataServicesContainers: 2}), wantN: 0},
		{name: "cores 1", cluster: catalogCluster(true, &weka.WekaClusterTemplate{DataServicesContainers: 2, DataServicesCores: 1}), wantN: 0},
		{name: "cores 2", cluster: catalogCluster(true, &weka.WekaClusterTemplate{DataServicesContainers: 2, DataServicesCores: 2}), wantN: 1},
		{name: "containers 0", cluster: catalogCluster(true, &weka.WekaClusterTemplate{}), wantN: 1},
		{name: "dynamicTemplate unset counts as 0 containers", cluster: catalogCluster(true, nil), wantN: 1},
		{name: "containers 1", cluster: catalogCluster(true, &weka.WekaClusterTemplate{DataServicesContainers: 1}), wantN: 1},
		{name: "containers 2", cluster: catalogCluster(true, &weka.WekaClusterTemplate{DataServicesContainers: 2}), wantN: 0},
		{name: "both wrong reported separately", cluster: catalogCluster(true, &weka.WekaClusterTemplate{DataServicesContainers: 1, DataServicesCores: 2}), wantN: 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			errs := (&clusterCatalogRequirements{}).Validate(context.Background(), nil, tt.cluster)
			if len(errs) != tt.wantN {
				t.Fatalf("got %d violation(s), want %d: %v", len(errs), tt.wantN, errs)
			}
		})
	}
}

func TestClusterCatalogLayout(t *testing.T) {
	tests := []struct {
		name    string
		cluster *weka.WekaCluster
		wantN   int
	}{
		{name: "disabled skips", cluster: catalogCluster(false, &weka.WekaClusterTemplate{ComputeContainers: 3, DataServicesContainers: 2}), wantN: 0},
		{name: "compute 3 vs data-services 2 warns", cluster: catalogCluster(true, &weka.WekaClusterTemplate{ComputeContainers: 3, DataServicesContainers: 2}), wantN: 1},
		{name: "equal counts", cluster: catalogCluster(true, &weka.WekaClusterTemplate{ComputeContainers: 3, DataServicesContainers: 3}), wantN: 0},
		{name: "compute unset skips", cluster: catalogCluster(true, &weka.WekaClusterTemplate{DataServicesContainers: 2}), wantN: 0},
		{name: "planner-managed skips", cluster: catalogCluster(true, &weka.WekaClusterTemplate{ClusterCapacity: "500TiB", ComputeContainers: 3, DataServicesContainers: 2}), wantN: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			errs := (&clusterCatalogLayout{}).Validate(context.Background(), nil, tt.cluster)
			if len(errs) != tt.wantN {
				t.Fatalf("got %d violation(s), want %d: %v", len(errs), tt.wantN, errs)
			}
		})
	}
}

func retentionCluster(enabled bool, r weka.CatalogRetention) *weka.WekaCluster {
	return &weka.WekaCluster{Spec: weka.WekaClusterSpec{
		Catalog: &weka.CatalogConfig{Enabled: enabled, Retention: r},
	}}
}

func TestClusterCatalogRetention(t *testing.T) {
	tiers := func(h, d, w, m int) weka.CatalogRetention {
		return weka.CatalogRetention{KeepHourly: ptr(h), KeepDaily: ptr(d), KeepWeekly: ptr(w), KeepMonthly: ptr(m)}
	}
	tests := []struct {
		name    string
		cluster *weka.WekaCluster
		wantN   int
	}{
		{name: "disabled skips", cluster: retentionCluster(false, tiers(0, 0, 0, 0)), wantN: 0},
		{name: "defaults 6/6/2/6", cluster: retentionCluster(true, tiers(6, 6, 2, 6)), wantN: 0},
		{name: "32 together is the maximum", cluster: retentionCluster(true, tiers(0, 32, 0, 0)), wantN: 0},
		{name: "35 together is above the maximum", cluster: retentionCluster(true, tiers(6, 21, 2, 6)), wantN: 1},
		{name: "every tier 0", cluster: retentionCluster(true, tiers(0, 0, 0, 0)), wantN: 1},
		{name: "unset tiers count as 0", cluster: retentionCluster(true, weka.CatalogRetention{KeepDaily: ptr(7)}), wantN: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			errs := (&clusterCatalogRetention{}).Validate(context.Background(), nil, tt.cluster)
			if len(errs) != tt.wantN {
				t.Fatalf("got %d violation(s), want %d: %v", len(errs), tt.wantN, errs)
			}
		})
	}
}
