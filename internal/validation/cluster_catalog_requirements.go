package validation

import (
	"context"
	"fmt"

	wekav1alpha1 "github.com/weka/weka-operator/pkg/weka-k8s-api/api/v1alpha1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"sigs.k8s.io/controller-runtime/pkg/client"

	globalconfig "github.com/weka/weka-operator/internal/config"
	"github.com/weka/weka-operator/internal/controllers/allocator"
)

// clusterCatalogRequirements rejects an enabled catalog whose data-services containers cannot host it:
// the catalog cluster needs data-services containers of exactly 1 core, and at least
// FormCatalogClusterMinContainerCount of them.
type clusterCatalogRequirements struct{}

func (clusterCatalogRequirements) ID() string {
	return "cluster_catalog_requirements"
}

func (clusterCatalogRequirements) Validate(_ context.Context, _ client.Client, obj runtime.Object) field.ErrorList {
	cluster, ok := obj.(*wekav1alpha1.WekaCluster)
	if !ok || !cluster.Spec.Catalog.IsEnabled() {
		return nil
	}

	config := cluster.Spec.Dynamic
	if config == nil {
		config = &wekav1alpha1.WekaClusterTemplate{}
	}
	minContainers := globalconfig.Consts.FormCatalogClusterMinContainerCount

	var out field.ErrorList
	if cores := allocator.GetWekaContainerCores(config).DataServices; cores != 1 {
		out = append(out, field.Invalid(
			field.NewPath("spec", "dynamicTemplate", "dataServicesCores"),
			cores,
			fmt.Sprintf("spec.catalog is enabled, which requires data-services containers of 1 core, got dataServicesCores=%d. "+
				"Remove dataServicesCores (unset means 1). If data-services containers already run with more cores, "+
				"delete each one after this change so the operator recreates it with 1 core; the CatalogClusterCreated condition names them.", cores),
		))
	}
	if config.DataServicesContainers < minContainers {
		out = append(out, field.Invalid(
			field.NewPath("spec", "dynamicTemplate", "dataServicesContainers"),
			config.DataServicesContainers,
			fmt.Sprintf("spec.catalog is enabled, which requires at least %d data-services containers, got dataServicesContainers=%d. Raise dataServicesContainers to at least %d.",
				minContainers, config.DataServicesContainers, minContainers),
		))
	}
	return out
}
