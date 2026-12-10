package platform

import (
	"context"
	"sync"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/labels"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/weka/weka-operator/internal/config"
)

// gateState holds which components the reconciler has made usable. It is in memory only: after a restart the
// reconciler repopulates it on its first pass, and until then WaitFor reports not ready.
type gateState struct {
	mu    sync.RWMutex
	ready map[string]bool
}

func (g *gateState) set(ready map[string]bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.ready = ready
}

func (g *gateState) wait(ctx context.Context, name string) bool {
	g.mu.RLock()
	defer g.mu.RUnlock()
	if !config.Config.ManagePlatformResources {
		return true
	}
	ready := g.ready[name]
	if !ready {
		ctrl.LoggerFrom(ctx).V(1).Info("platform component not ready", "component", name)
	}
	return ready
}

var gate = &gateState{}

// WaitFor reports whether a platform component is applied and usable. It never blocks, and returns true when the
// operator does not manage platform resources (the Helm chart renders them then). A disabled component is not ready:
// callers gate on their own enablement setting too, which the platform may not have applied yet.
func WaitFor(ctx context.Context, component string) bool {
	return gate.wait(ctx, component)
}

// ManagedObjectCache restricts the informers of the platform's Kubernetes-served kinds to managed objects. SCCs are
// omitted: a ByObject entry for a kind the cluster does not serve fails manager start-up, and they are few.
func ManagedObjectCache() map[client.Object]cache.ByObject {
	managed := cache.ByObject{Label: labels.SelectorFromSet(labels.Set{LabelManagedBy: ManagedByValue})}
	return map[client.Object]cache.ByObject{
		&corev1.ServiceAccount{}:     managed,
		&rbacv1.Role{}:               managed,
		&rbacv1.RoleBinding{}:        managed,
		&rbacv1.ClusterRole{}:        managed,
		&rbacv1.ClusterRoleBinding{}: managed,
	}
}
