package validation

import (
	"context"
	"fmt"

	wekav1alpha1 "github.com/weka/weka-operator/pkg/weka-k8s-api/api/v1alpha1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/weka/weka-operator/internal/controllers/allocator"
)

// clusterCatalogLayout warns when an enabled catalog has fewer data-services containers than compute
// containers: catalog indexing then runs on fewer hosts than the cluster has compute capacity for.
// Skipped when the compute count is unset or planner-managed, as it is then derived elsewhere.
type clusterCatalogLayout struct{}

func (clusterCatalogLayout) ID() string {
	return "cluster_catalog_layout"
}

func (clusterCatalogLayout) Validate(_ context.Context, _ client.Client, obj runtime.Object) field.ErrorList {
	cluster, ok := obj.(*wekav1alpha1.WekaCluster)
	if !ok || !cluster.Spec.Catalog.IsEnabled() || cluster.Spec.Dynamic == nil {
		return nil
	}

	config := cluster.Spec.Dynamic
	if allocator.IsPlannerManaged(config) || config.ComputeContainers <= 0 || config.DataServicesContainers >= config.ComputeContainers {
		return nil
	}

	return field.ErrorList{field.Invalid(
		field.NewPath("spec", "dynamicTemplate", "dataServicesContainers"),
		config.DataServicesContainers,
		fmt.Sprintf("spec.catalog is enabled with dataServicesContainers (%d) below computeContainers (%d); "+
			"catalog indexing runs on data-services containers, so fewer of them than compute containers limits indexing throughput. "+
			"Consider raising dataServicesContainers to %d.",
			config.DataServicesContainers, config.ComputeContainers, config.ComputeContainers),
	)}
}
