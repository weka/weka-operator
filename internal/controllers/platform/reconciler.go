package platform

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	"github.com/weka/weka-operator/internal/config"
	"github.com/weka/weka-operator/internal/services"
	"github.com/weka/weka-operator/pkg/weka-k8s-api/api/v1alpha1"
)

const (
	resyncPeriod   = 5 * time.Minute
	inUseRequeue   = 10 * time.Second
	fieldManagerPf = "weka-operator-platform-"
	singletonName  = "platform"
)

type objectKey struct {
	gvk       schema.GroupVersionKind
	namespace string
	name      string
}

type Reconciler struct {
	client client.Client
	// served holds the allow-listed kinds the cluster serves; watches, rendering and pruning all use it.
	served     map[schema.GroupVersionKind]bool
	components []Component
	gate       *gateState
}

func NewReconciler(c client.Client, mapper meta.RESTMapper, components []Component, g *gateState) (*Reconciler, error) {
	ordered, err := sortComponents(components)
	if err != nil {
		return nil, err
	}
	served, err := servedKinds(mapper)
	if err != nil {
		return nil, err
	}
	return &Reconciler{client: c, served: served, components: ordered, gate: g}, nil
}

// servedKinds returns the allow-listed kinds the cluster serves; a watch on an unserved kind would fail the controller.
func servedKinds(mapper meta.RESTMapper) (map[schema.GroupVersionKind]bool, error) {
	served := map[schema.GroupVersionKind]bool{}
	for gvk := range allowedKinds {
		_, err := mapper.RESTMapping(gvk.GroupKind(), gvk.Version)
		if meta.IsNoMatchError(err) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("resolve %s: %w", gvk, err)
		}
		served[gvk] = true
	}
	return served, nil
}

func (r *Reconciler) isServed(gvk schema.GroupVersionKind) bool {
	return r.served[gvk]
}

// SetupWithManager registers the platform controller and starts reporting component readiness through WaitFor.
func SetupWithManager(mgr ctrl.Manager) error {
	r, err := NewReconciler(mgr.GetClient(), mgr.GetRESTMapper(), Components(), gate)
	if err != nil {
		return err
	}

	singleton := handler.EnqueueRequestsFromMapFunc(func(context.Context, client.Object) []reconcile.Request {
		return []reconcile.Request{{NamespacedName: types.NamespacedName{Name: singletonName}}}
	})
	owned, err := predicate.LabelSelectorPredicate(metav1.LabelSelector{
		MatchLabels:      map[string]string{LabelManagedBy: ManagedByValue},
		MatchExpressions: []metav1.LabelSelectorRequirement{{Key: LabelComponent, Operator: metav1.LabelSelectorOpExists}},
	})
	if err != nil {
		return err
	}
	configurationPolicy := predicate.And(
		predicate.NewPredicateFuncs(services.IsOperatorConfigurationPolicy),
		// the platform's own status patches must not re-trigger it
		predicate.GenerationChangedPredicate{},
	)

	// No event reaches the controller on a cluster with no configuration policy and no managed objects yet.
	start := make(chan event.GenericEvent, 1)
	start <- event.GenericEvent{Object: &metav1.PartialObjectMetadata{}}

	b := ctrl.NewControllerManagedBy(mgr).
		Named("platform").
		Watches(&v1alpha1.WekaPolicy{}, singleton, builder.WithPredicates(configurationPolicy)).
		WatchesRawSource(source.Channel(start, singleton))
	for gvk := range r.served {
		obj := &metav1.PartialObjectMetadata{}
		obj.SetGroupVersionKind(gvk)
		b = b.Watches(obj, singleton, builder.WithPredicates(owned))
	}
	return b.Complete(r)
}

func (r *Reconciler) Reconcile(ctx context.Context, _ reconcile.Request) (reconcile.Result, error) {
	namespace := config.Config.OperatorPodNamespace
	if namespace == "" {
		return reconcile.Result{}, errors.New("operator namespace is unknown (POD_NAMESPACE is empty)")
	}

	policy, err := services.FindConfigurationPolicy(ctx, r.client)
	if err != nil {
		return reconcile.Result{}, fmt.Errorf("find configuration policy: %w", err)
	}
	settings := services.DefaultConfigurationSettings()
	if policy != nil {
		settings = services.SettingsFromPayload(policy.Spec.Payload.Configuration)
	}
	data := &TemplateData{Namespace: namespace, RbacNamespaces: config.Config.RbacNamespaces, Settings: settings}

	statuses, desired := r.applyComponents(ctx, policy, data)
	ready := map[string]bool{}
	unsafeToPrune := map[string]bool{}
	requeueAfter := resyncPeriod
	var errs []error
	for _, s := range statuses {
		ready[s.Name] = s.Phase == v1alpha1.ComponentPhaseApplied
		unsafeToPrune[s.Name] = s.Phase == v1alpha1.ComponentPhaseError || s.Phase == v1alpha1.ComponentPhaseSkipped
		if s.Phase == v1alpha1.ComponentPhaseError {
			errs = append(errs, fmt.Errorf("component %s: %s", s.Name, s.Message))
		}
		if s.Phase == v1alpha1.ComponentPhaseDisabled {
			inUse, err := r.componentInUse(ctx, s.Name, namespace)
			if err != nil {
				errs = append(errs, err)
			}
			// the workloads are torn down by other controllers, which do not trigger this one
			if inUse || err != nil {
				unsafeToPrune[s.Name] = true
				requeueAfter = inUseRequeue
			}
		}
	}
	if err := r.prune(ctx, desired, unsafeToPrune); err != nil {
		errs = append(errs, fmt.Errorf("prune: %w", err))
	}
	r.gate.set(ready)

	if err := r.writeStatus(ctx, policy, statuses); err != nil {
		errs = append(errs, fmt.Errorf("write status: %w", err))
	}
	if len(errs) > 0 {
		return reconcile.Result{}, errors.Join(errs...)
	}
	return reconcile.Result{RequeueAfter: requeueAfter}, nil
}

func (r *Reconciler) componentInUse(ctx context.Context, name, namespace string) (bool, error) {
	for _, c := range r.components {
		if c.Name == name && c.InUse != nil {
			inUse, err := c.InUse(ctx, r.client, namespace)
			if err != nil {
				return false, fmt.Errorf("component %s: %w", name, err)
			}
			return inUse, nil
		}
	}
	return false, nil
}

func (r *Reconciler) applyComponents(ctx context.Context, policy *v1alpha1.WekaPolicy, data *TemplateData) (statuses []v1alpha1.ComponentStatus, desired map[objectKey]struct{}) {
	statuses = make([]v1alpha1.ComponentStatus, 0, len(r.components))
	desired = map[objectKey]struct{}{}
	byName := map[string]v1alpha1.ComponentStatus{}
	previous := map[string]v1alpha1.ComponentStatus{}
	if policy != nil && policy.Status.TypedStatus != nil {
		for _, s := range policy.Status.TypedStatus.Components {
			previous[s.Name] = s
		}
	}

	for _, c := range r.components {
		status := v1alpha1.ComponentStatus{Name: c.Name}
		if !c.Enabled(data.Settings) {
			status.Phase = v1alpha1.ComponentPhaseDisabled
		} else if blocker := unsatisfiedDependency(c, byName); blocker != "" {
			status.Phase = v1alpha1.ComponentPhaseSkipped
			status.Message = fmt.Sprintf("waiting for component %s", blocker)
		} else {
			r.applyComponent(ctx, c, data, previous[c.Name], &status, desired)
		}
		byName[c.Name] = status
		statuses = append(statuses, status)
	}
	return statuses, desired
}

func unsatisfiedDependency(c Component, statuses map[string]v1alpha1.ComponentStatus) string {
	for _, dep := range c.DependsOn {
		if p := statuses[dep].Phase; p != v1alpha1.ComponentPhaseApplied {
			return dep
		}
	}
	return ""
}

// applyComponent applies every object it can; failed objects are joined into an Error status so the next resync
// converges regardless of order.
func (r *Reconciler) applyComponent(ctx context.Context, c Component, data *TemplateData,
	previous v1alpha1.ComponentStatus, status *v1alpha1.ComponentStatus, desired map[objectKey]struct{}) {
	rendered, err := Render(c, data, r.isServed)
	if err != nil {
		status.Phase = v1alpha1.ComponentPhaseError
		status.Message = err.Error()
		return
	}
	var errs []error
	for _, obj := range rendered.Objects {
		decorate(obj, c.Name)
		desired[keyOf(obj)] = struct{}{}
		if err := r.client.Apply(ctx, client.ApplyConfigurationFromUnstructured(obj), client.FieldOwner(fieldManagerPf+c.Name), client.ForceOwnership); err != nil {
			errs = append(errs, fmt.Errorf("apply %s %s: %w", obj.GetKind(), obj.GetName(), err))
		}
	}
	if len(errs) > 0 {
		status.Phase = v1alpha1.ComponentPhaseError
		status.Message = errors.Join(errs...).Error()
		return
	}

	status.Objects = len(rendered.Objects)
	status.Phase = v1alpha1.ComponentPhaseApplied
	status.LastAppliedTime = previous.LastAppliedTime
	if previous.Phase != status.Phase || previous.Objects != status.Objects || status.LastAppliedTime == nil {
		now := metav1.Now()
		status.LastAppliedTime = &now
	}
	if len(rendered.Skipped) > 0 {
		status.Message = "skipped, API not served: " + strings.Join(rendered.Skipped, ", ")
	}
}

func decorate(obj *unstructured.Unstructured, component string) {
	labels := obj.GetLabels()
	if labels == nil {
		labels = map[string]string{}
	}
	labels[LabelManagedBy] = ManagedByValue
	labels[LabelComponent] = component
	obj.SetLabels(labels)
}

func keyOf(obj *unstructured.Unstructured) objectKey {
	return objectKey{gvk: obj.GroupVersionKind(), namespace: obj.GetNamespace(), name: obj.GetName()}
}

// prune deletes labelled objects that are not desired, except those of components whose desired set is unknown.
func (r *Reconciler) prune(ctx context.Context, desired map[objectKey]struct{}, unsafeToPrune map[string]bool) error {
	var errs []error
	for gvk := range r.served {
		list := &unstructured.UnstructuredList{}
		list.SetGroupVersionKind(gvk.GroupVersion().WithKind(gvk.Kind + "List"))
		err := r.client.List(ctx, list, client.MatchingLabels{LabelManagedBy: ManagedByValue}, client.HasLabels{LabelComponent})
		if err != nil {
			errs = append(errs, fmt.Errorf("list %s: %w", gvk.Kind, err))
			continue
		}
		for i := range list.Items {
			obj := &list.Items[i]
			obj.SetGroupVersionKind(gvk)
			if _, ok := desired[keyOf(obj)]; ok || unsafeToPrune[obj.GetLabels()[LabelComponent]] {
				continue
			}
			if err := r.client.Delete(ctx, obj); err != nil && !apierrors.IsNotFound(err) {
				errs = append(errs, fmt.Errorf("delete %s %s: %w", gvk.Kind, obj.GetName(), err))
			}
		}
	}
	return errors.Join(errs...)
}

// writeStatus records the component statuses in the configuration policy; with no policy only the in-memory gate holds them.
func (r *Reconciler) writeStatus(ctx context.Context, policy *v1alpha1.WekaPolicy, statuses []v1alpha1.ComponentStatus) error {
	logger := ctrl.LoggerFrom(ctx)
	if policy == nil {
		logger.V(1).Info("no configuration WekaPolicy; platform components follow the defaults and their status is not recorded")
		return nil
	}
	// The policy controller writes the required status fields first; a patch of typedStatus alone would be rejected.
	if policy.Status.Status == "" {
		return nil
	}

	base := policy.DeepCopy()
	if policy.Status.TypedStatus == nil {
		policy.Status.TypedStatus = &v1alpha1.TypedPolicyStatus{}
	}
	policy.Status.TypedStatus.Components = statuses
	if equality.Semantic.DeepEqual(base.Status, policy.Status) {
		return nil
	}
	return r.client.Status().Patch(ctx, policy, client.MergeFrom(base))
}
