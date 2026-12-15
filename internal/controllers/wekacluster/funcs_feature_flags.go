package wekacluster

import (
	"context"

	"github.com/weka/weka-operator/internal/controllers/operations"
	"github.com/weka/weka-operator/internal/pkg/domain"
)

// GetFeatureFlags returns feature flags for the cluster's image.
// Uses the high-level accessor which handles cache and fetching automatically.
// Returns WaitError if ad-hoc container is still running (caller should retry).
func (r *wekaClusterReconcilerLoop) GetFeatureFlags(ctx context.Context) (*domain.FeatureFlags, error) {
	return operations.GetFeatureFlagsForImage(ctx, r.Manager, operations.ClusterAdhocParams(r.cluster))
}

func (r *wekaClusterReconcilerLoop) featureFlags(ctx context.Context) (*domain.FeatureFlags, error) {
	if r.featureFlagsFn != nil {
		return r.featureFlagsFn(ctx)
	}
	return r.GetFeatureFlags(ctx)
}
