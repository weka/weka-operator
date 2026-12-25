// package wekacluster contains the reconciliation logic for WekaCluster resources
package wekacluster

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/pkg/errors"
	"github.com/weka/go-lib/pkg/workers"
	"github.com/weka/go-steps-engine/lifecycle"
	"github.com/weka/go-weka-observability/instrumentation"
	weka "github.com/weka/weka-operator/pkg/weka-k8s-api/api/v1alpha1"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/weka/weka-operator/internal/consts"
	"github.com/weka/weka-operator/internal/controllers/utils"
	"github.com/weka/weka-operator/internal/services"
	"github.com/weka/weka-operator/internal/services/discovery"
	"github.com/weka/weka-operator/pkg/util"
)

// GetDeletionSteps returns the deletion and cleanup steps for the WekaCluster reconciliation
func GetDeletionSteps(loop *wekaClusterReconcilerLoop) []lifecycle.Step {
	return []lifecycle.Step{
		&lifecycle.SimpleStep{
			Predicates: lifecycle.Predicates{
				loop.ClusterIsInGracefulDeletion,
			},
			Run: loop.HandleGracefulDeletion,
		},
		&lifecycle.SimpleStep{
			Predicates: lifecycle.Predicates{
				lifecycle.IsNotFunc(loop.ClusterIsInGracefulDeletion),
			},
			Run: loop.HandleDeletion,
		},
	}
}

func (r *wekaClusterReconcilerLoop) HandleGracefulDeletion(ctx context.Context) error {
	logger := instrumentation.CurrentSpanLogger(ctx)

	// before draining: removing the Buckets needs WEKA and its S3 endpoint up
	if err := r.waitForCosiBuckets(ctx, consts.ActionDeleteCluster, "delete cluster"); err != nil {
		return err
	}

	activeContainer := discovery.SelectActiveContainer(r.containers)
	if activeContainer != nil {
		wekaService := services.NewWekaService(r.ExecService, activeContainer)
		msg := "Destroying Weka cluster"
		err := wekaService.EmitCustomEvent(ctx, msg, utils.GetKubernetesVersion(r.Manager))
		if err != nil {
			logger.Warn("Failed to emit custom event", "event", msg)
		}
	}

	cluster := r.cluster

	err := r.updateClusterStatusIfNotEquals(ctx, weka.WekaClusterStatusGracePeriod)
	if err != nil {
		return err
	}

	err = r.drainContainersInOrder(ctx)
	if err != nil {
		return err
	}

	gracefulDestroyDuration := r.cluster.GetGracefulDestroyDuration()
	deletionTime := cluster.GetDeletionTimestamp().Add(gracefulDestroyDuration)

	logger.Info("Cluster is in graceful deletion", "deletionTime", deletionTime)

	return nil
}

// protocolDrainOrder is the order containers must be stopped in; "" means "everything
// remaining". Shared by the manual-pause and graceful-deletion flows so a new protocol
// mode cannot be added to one and forgotten in the other.
var protocolDrainOrder = []string{
	weka.WekaContainerModeS3,
	weka.WekaContainerModeNfs,
	weka.WekaContainerModeSmbw,
	weka.WekaContainerModeDataServices,
	"",
}

// drainContainersInOrder pauses containers one protocol at a time, stopping at the first
// mode that has not finished draining yet. The caller is expected to be requeued until it
// returns nil, so a full drain spans several reconciles.
func (r *wekaClusterReconcilerLoop) drainContainersInOrder(ctx context.Context) error {
	for _, mode := range protocolDrainOrder {
		if err := r.ensureContainersPaused(ctx, mode); err != nil {
			return fmt.Errorf("draining containers (mode %q): %w", mode, err)
		}
	}

	return nil
}

func (r *wekaClusterReconcilerLoop) ensureContainersPaused(ctx context.Context, mode string) error {
	ctx, spanLogger := instrumentation.CreateLogSpan(ctx, "ensureContainersPaused", "mode", mode)
	defer spanLogger.End()

	return workers.ProcessConcurrently(ctx, r.containers, 32, func(ctx context.Context, container *weka.WekaContainer) error {
		ctx, spanLogger := instrumentation.CreateLogSpan(ctx, "ensureContainerPaused", "container", container.Name, "mode", mode, "container_mode", container.Spec.Mode)
		defer spanLogger.End()
		if mode != "" && container.Spec.Mode != mode {
			return nil
		}

		ctx, spanLogger2 := instrumentation.CreateLogSpan(ctx, "ensureMatchingContainerPaused", "container", container.Name, "mode", mode, "container_mode", container.Spec.Mode)
		defer spanLogger2.End()

		if !container.IsPaused() {
			patch := map[string]interface{}{
				"spec": map[string]interface{}{
					"state": weka.ContainerStatePaused,
				},
			}

			patchBytes, err := json.Marshal(patch)
			if err != nil {
				return fmt.Errorf("failed to marshal patch for container %s: %w", container.Name, err)
			}

			err = errors.Wrap(
				r.getClient().Patch(ctx, container, client.RawPatch(types.MergePatchType, patchBytes)),
				fmt.Sprintf("failed to update container state %s: %v", container.Name, err),
			)
			if err != nil {
				return err
			}
		}

		if container.Status.Status != weka.Paused {
			return fmt.Errorf("container %s is not paused yet", container.Name)
		}

		return nil
	}).AsError()
}

func (r *wekaClusterReconcilerLoop) ensureContainersNotPaused(ctx context.Context, mode string) error {
	ctx, spanLogger := instrumentation.CreateLogSpan(ctx, "ensureContainersNotPaused", "mode", mode)
	defer spanLogger.End()

	return workers.ProcessConcurrently(ctx, r.containers, 32, func(ctx context.Context, container *weka.WekaContainer) error {
		ctx, spanLogger := instrumentation.CreateLogSpan(ctx, "ensureContainersNotPaused", "container", container.Name, "mode", mode, "container_mode", container.Spec.Mode)
		defer spanLogger.End()
		if mode != "" && container.Spec.Mode != mode {
			return nil
		}

		ctx, spanLogger2 := instrumentation.CreateLogSpan(ctx, "ensureMatchingContainerNotPaused", "container", container.Name, "mode", mode, "container_mode", container.Spec.Mode)
		defer spanLogger2.End()

		if container.IsPaused() {
			patch := map[string]interface{}{
				"spec": map[string]interface{}{
					"state": weka.ContainerStateActive,
				},
			}

			patchBytes, err := json.Marshal(patch)
			if err != nil {
				return fmt.Errorf("failed to marshal patch for container %s: %w", container.Name, err)
			}

			err = errors.Wrap(
				r.getClient().Patch(ctx, container, client.RawPatch(types.MergePatchType, patchBytes)),
				fmt.Sprintf("failed to update container state %s: %v", container.Name, err),
			)
			if err != nil {
				return err
			}
		}

		if container.Status.Status == weka.Paused {
			return fmt.Errorf("container %s is still paused", container.Name)
		}

		return nil
	}).AsError()
}

func (r *wekaClusterReconcilerLoop) HandleDeletion(ctx context.Context) error {
	logger := instrumentation.CurrentSpanLogger(ctx)

	gracefulDestroyDuration := r.cluster.GetGracefulDestroyDuration()
	deletionTime := r.cluster.GetDeletionTimestamp().Add(gracefulDestroyDuration)
	logger.Debug("Not graceful deletion", "deletionTime", deletionTime, "now", time.Now(), "gracefulDestroyDuration", gracefulDestroyDuration)

	err := r.updateClusterStatusIfNotEquals(ctx, weka.WekaClusterStatusDestroying)
	if err != nil {
		return err
	}

	if controllerutil.ContainsFinalizer(r.cluster, consts.WekaFinalizer) ||
		controllerutil.ContainsFinalizer(r.cluster, consts.WekaFinalizerDeprecated) {
		logger.Info("Performing Finalizer Operations for wekaCluster before delete CR")

		// Perform all operations required before remove the finalizer and allow
		// the Kubernetes API to remove the custom resource.
		err := r.finalizeWekaCluster(ctx)
		if err != nil {
			return err
		}

		err = services.ClustersCachedInfo.DeleteJoinIps(ctx, string(r.cluster.GetUID()))
		if err != nil {
			logger.Error(err, "Failed to delete join ips for wekaCluster")
		}

		err = services.ClustersCachedInfo.DeleteClusterCreationTime(ctx, string(r.cluster.GetUID()))
		if err != nil {
			logger.Error(err, "Failed to delete cluster creation time for wekaCluster")
		}

		logger.Info("Removing Finalizer for wekaCluster after successfully perform the operations")
		removed := controllerutil.RemoveFinalizer(r.cluster, consts.WekaFinalizer)
		removed = controllerutil.RemoveFinalizer(r.cluster, consts.WekaFinalizerDeprecated) || removed
		if !removed {
			err := errors.New("Failed to remove finalizer for wekaCluster")
			return err
		}

		if err := r.getClient().Update(ctx, r.cluster); err != nil {
			logger.Error(err, "Failed to remove finalizer for wekaCluster")
			return err
		}
	}

	return nil
}

func (r *wekaClusterReconcilerLoop) finalizeWekaCluster(ctx context.Context) error {
	logger := instrumentation.CurrentSpanLogger(ctx)

	cluster := r.cluster
	clusterService := r.clusterService

	wekaClients, err := discovery.GetWekaClientsForCluster(ctx, r.getClient(), cluster)
	if err != nil {
		return err
	}

	if len(wekaClients) > 0 {
		clientsErr := fmt.Errorf("cannot delete cluster with dependent WekaClients, please delete them first")

		_ = r.RecordEventThrottled(v1.EventTypeWarning, "DependentWekaClients", consts.ActionDeleteCluster, clientsErr.Error(), time.Second*30) //nolint:errcheck // error is intentionally ignored

		return lifecycle.NewWaitErrorWithDuration(clientsErr, time.Second*15)
	}

	err = r.waitForCosiBuckets(ctx, consts.ActionDeleteCluster, "delete cluster")
	if err != nil {
		return err
	}

	namespace, err := util.GetPodNamespace()
	if err != nil {
		return err
	}

	// the driver Deployment (operator namespace) and default classes (cluster-scoped) cannot be owned by
	// the cluster; the Secret and Service are, and the WEKA user goes with the cluster
	if r.hadCosi() {
		err = r.deleteCosiObjects(ctx, namespace, "", "")
		if err != nil {
			return err
		}
	}

	err = clusterService.EnsureNoContainers(ctx, weka.WekaContainerModeS3)
	if err != nil {
		reason := fmt.Sprintf("EnsureNo%sContainersError", weka.WekaContainerModeS3)
		_ = r.RecordEventThrottled(v1.EventTypeWarning, reason, consts.ActionDeleteCluster, err.Error(), time.Second*30) //nolint:errcheck // event recording errors are intentionally ignored //nolint:errcheck // error is intentionally ignored

		return err
	}

	err = clusterService.EnsureNoContainers(ctx, weka.WekaContainerModeNfs)
	if err != nil {
		reason := fmt.Sprintf("EnsureNo%sContainersError", weka.WekaContainerModeNfs)
		_ = r.RecordEventThrottled(v1.EventTypeWarning, reason, consts.ActionDeleteCluster, err.Error(), time.Second*30) //nolint:errcheck // event recording errors are intentionally ignored //nolint:errcheck // error is intentionally ignored

		return err
	}

	err = clusterService.EnsureNoContainers(ctx, weka.WekaContainerModeSmbw)
	if err != nil {
		reason := fmt.Sprintf("EnsureNo%sContainersError", weka.WekaContainerModeSmbw)
		_ = r.RecordEventThrottled(v1.EventTypeWarning, reason, consts.ActionDeleteCluster, err.Error(), time.Second*30) //nolint:errcheck // event recording errors are intentionally ignored

		return err
	}

	err = clusterService.EnsureNoContainers(ctx, weka.WekaContainerModeDataServices)
	if err != nil {
		reason := fmt.Sprintf("EnsureNo%sContainersError", weka.WekaContainerModeDataServices)
		_ = r.RecordEventThrottled(v1.EventTypeWarning, reason, consts.ActionDeleteCluster, err.Error(), time.Second*30) //nolint:errcheck // event recording errors are intentionally ignored

		return err
	}

	err = clusterService.EnsureNoContainers(ctx, "")
	if err != nil {
		reason := "EnsureNoContainersError"
		_ = r.RecordEventThrottled(v1.EventTypeWarning, reason, consts.ActionDeleteCluster, err.Error(), time.Second*30) //nolint:errcheck // event recording errors are intentionally ignored //nolint:errcheck // error is intentionally ignored

		return err
	}

	logger.Debug("All containers are removed")

	return nil
}
