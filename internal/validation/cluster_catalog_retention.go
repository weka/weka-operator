package validation

import (
	"context"
	"fmt"

	wekav1alpha1 "github.com/weka/weka-operator/pkg/weka-k8s-api/api/v1alpha1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation/field"
	utilptr "k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// catalogMaxRetainedPoints is WEKA's cap on the access points the retention tiers keep together.
const catalogMaxRetainedPoints = 32

// clusterCatalogRetention rejects retention tiers WEKA refuses in `weka catalog config update`: all of them 0,
// or more than catalogMaxRetainedPoints together.
type clusterCatalogRetention struct{}

func (clusterCatalogRetention) ID() string {
	return "cluster_catalog_retention"
}

func (clusterCatalogRetention) Validate(_ context.Context, _ client.Client, obj runtime.Object) field.ErrorList {
	cluster, ok := obj.(*wekav1alpha1.WekaCluster)
	if !ok || !cluster.Spec.Catalog.IsEnabled() {
		return nil
	}

	r := cluster.Spec.Catalog.Retention
	hourly, daily := utilptr.Deref(r.KeepHourly, 0), utilptr.Deref(r.KeepDaily, 0)
	weekly, monthly := utilptr.Deref(r.KeepWeekly, 0), utilptr.Deref(r.KeepMonthly, 0)
	total := hourly + daily + weekly + monthly
	path := field.NewPath("spec", "catalog", "retention")

	if total == 0 {
		return field.ErrorList{field.Invalid(path, total,
			"every retention tier is 0; WEKA needs at least one above 0.")}
	}
	if total > catalogMaxRetainedPoints {
		return field.ErrorList{field.Invalid(path, total, fmt.Sprintf(
			"the retention tiers keep %d access points together (keepHourly %d, keepDaily %d, keepWeekly %d, keepMonthly %d), "+
				"above WEKA's maximum of %d. Lower a tier.",
			total, hourly, daily, weekly, monthly, catalogMaxRetainedPoints))}
	}
	return nil
}
