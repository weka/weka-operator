package wekacontainer

import (
	"context"
	"fmt"
	"time"

	"github.com/pkg/errors"
	"github.com/weka/go-steps-engine/lifecycle"
	weka "github.com/weka/weka-operator/pkg/weka-k8s-api/api/v1alpha1"
	v1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/weka/weka-operator/internal/consts"
	"github.com/weka/weka-operator/internal/controllers/resources"
	"github.com/weka/weka-operator/internal/pkg/domain"
)

func (r *containerReconcilerLoop) isDraining() bool {
	return r.container.Spec.Draining
}

// syncDrainingStep must run before initState, which holds unsaved status that the patch would overwrite.
func (r *containerReconcilerLoop) syncDrainingStep() lifecycle.Step {
	return &lifecycle.SimpleStep{
		Name: "SyncDraining",
		Run:  r.syncDraining,
		Predicates: lifecycle.Predicates{
			func() bool { return resources.IsClusterBackend(r.container) },
			r.NodeIsSet,
			// a proxy being deleted is left as it is
			func() bool { return !r.container.IsSSDProxyContainer() || !r.container.IsDeletingState() },
		},
	}
}

// syncDraining mirrors the node's drain annotation into spec.draining. A drain it turned on is marked, so
// that removing the annotation undoes it while one set by hand stays. Nothing is undone during deletion.
func (r *containerReconcilerLoop) syncDraining(ctx context.Context) error {
	deleting := r.container.IsDeletingState() || r.container.IsMarkedForDeletion()
	if err := r.applyDrainAnnotation(ctx, deleting); err != nil {
		return err
	}
	// not left to the pod's own status updates: EnsureDrivers or waitForProxyReady may hold the pod up
	status := r.container.Status.Status
	if deleting || r.container.Spec.Draining || (status != weka.Draining && status != weka.Drained) {
		return nil
	}
	return r.updateContainerStatusIfNotEquals(ctx, weka.PodNotRunning)
}

func (r *containerReconcilerLoop) applyDrainAnnotation(ctx context.Context, deleting bool) error {
	annotation := r.scheduling.BackendsDrainAnnotation
	value, present := r.node.Annotations[annotation]
	draining, valid := resources.ParseDrainAnnotation(value)
	marked := r.container.Annotations[consts.AnnotationDrainingByNode] != ""

	if !present && !marked {
		return nil
	}
	if present && !valid {
		msg := fmt.Sprintf("node %s annotation %s has value %q, expected true/1/yes or false/0/no", r.node.Name, annotation, value)
		return r.RecordEventThrottled(v1.EventTypeWarning, "InvalidDrainAnnotation", consts.ActionDrainContainer, msg, 10*time.Minute)
	}

	mark := draining && (marked || !r.container.Spec.Draining)
	if deleting && !draining {
		return nil
	}
	if draining == r.container.Spec.Draining && mark == marked {
		return nil
	}
	changed := draining != r.container.Spec.Draining
	patch := client.MergeFrom(r.container.DeepCopy())
	r.container.Spec.Draining = draining
	if mark {
		if r.container.Annotations == nil {
			r.container.Annotations = map[string]string{}
		}
		r.container.Annotations[consts.AnnotationDrainingByNode] = "true"
	} else {
		delete(r.container.Annotations, consts.AnnotationDrainingByNode)
	}
	if err := r.Patch(ctx, r.container, patch); err != nil {
		return errors.Wrap(err, "failed to patch spec.draining")
	}
	// false is omitted from the response, which may leave the decoded object unchanged
	r.container.Spec.Draining = draining

	if !changed {
		return nil
	}
	msg := fmt.Sprintf("spec.draining set to %t following annotation %s of node %s", draining, annotation, r.node.Name)
	return r.RecordEvent(v1.EventTypeNormal, "DrainingChanged", consts.ActionDrainContainer, msg)
}

// deletePodOnDrain deletes the pod as kubectl would. Unlike deletePod it keeps the finalizer. An ssdproxy
// keeps its pod while the node has a drive pod, of any cluster.
func (r *containerReconcilerLoop) deletePodOnDrain(ctx context.Context) error {
	if r.container.IsSSDProxyContainer() {
		drives, err := r.KubeService.GetPodsSimple(ctx, "", string(r.container.GetNodeAffinity()), map[string]string{
			domain.WekaLabelMode: weka.WekaContainerModeDrive,
		})
		if err != nil {
			return errors.Wrap(err, "failed to list drive pods on the node of a draining ssdproxy")
		}
		if len(drives) > 0 {
			return nil
		}
	}
	if err := client.IgnoreNotFound(r.Delete(ctx, r.pod)); err != nil {
		return errors.Wrap(err, "failed to delete pod of draining container")
	}
	return lifecycle.NewWaitError(errors.New("pod of draining container deleted"))
}

func (r *containerReconcilerLoop) holdDrained(ctx context.Context) error {
	return r.updateContainerStatusIfNotEquals(ctx, weka.Drained)
}
