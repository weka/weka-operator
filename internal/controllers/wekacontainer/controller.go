package wekacontainer

import (
	"context"

	"github.com/go-logr/logr"
	"github.com/pkg/errors"
	"github.com/weka/go-steps-engine/throttling"
	"github.com/weka/go-weka-observability/instrumentation"
	wekav1alpha1 "github.com/weka/weka-operator/pkg/weka-k8s-api/api/v1alpha1"
	"go.opentelemetry.io/otel/codes"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/weka/weka-operator/internal/config"
	"github.com/weka/weka-operator/internal/controllers/reconcilerun"
	"github.com/weka/weka-operator/internal/services/exec"
	"github.com/weka/weka-operator/internal/services/kubernetes"
)

const bootScriptConfigName = "weka-boot-scripts"

func NewContainerController(mgr ctrl.Manager, restClient rest.Interface) *ContainerController {
	restConfig := mgr.GetConfig()
	kClient := mgr.GetClient()
	execService := exec.NewExecService(restClient, restConfig)
	return &ContainerController{
		Client:        kClient,
		Scheme:        mgr.GetScheme(),
		Logger:        mgr.GetLogger().WithName("controllers").WithName("Container"),
		KubeService:   kubernetes.NewKubeService(mgr.GetClient()),
		ExecService:   execService,
		Manager:       mgr,
		RestClient:    restClient,
		ThrottlingMap: throttling.NewSyncMapThrottler(),
	}
}

type ContainerController struct {
	client.Client
	Scheme        *runtime.Scheme
	Logger        logr.Logger
	KubeService   kubernetes.KubeService
	ExecService   exec.ExecService
	Manager       ctrl.Manager
	RestClient    rest.Interface
	ThrottlingMap throttling.Throttler
}

// namespace=weka-operator-namespaced is not a real namespace: charts/weka-operator/templates/role.yaml turns those
// rules into <prefix>-namespaced-role, bound per namespace when rbac.namespaces is set.
// +kubebuilder:rbac:groups=weka.weka.io,resources=wekaclusters,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=weka.weka.io,resources=wekaclusters/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=weka.weka.io,resources=wekaclusters/finalizers,verbs=update
// +kubebuilder:rbac:groups=weka.weka.io,resources=wekaclients,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=weka.weka.io,resources=wekaclients/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=weka.weka.io,resources=wekaclients/finalizers,verbs=update
// +kubebuilder:rbac:groups=weka.weka.io,resources=wekacontainers,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=weka.weka.io,resources=wekacontainers/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=weka.weka.io,resources=wekacontainers/finalizers,verbs=update
// +kubebuilder:rbac:groups=weka.weka.io,resources=driveclaims,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=weka.weka.io,resources=driveclaims/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=weka.weka.io,resources=driveclaims/finalizers,verbs=update
// +kubebuilder:rbac:namespace=weka-operator-namespaced,groups=apps,resources=deployments,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:namespace=weka-operator-namespaced,groups=apps,resources=deployments/finalizers,verbs=update
// +kubebuilder:rbac:namespace=weka-operator-namespaced,groups=apps,resources=daemonsets,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:namespace=weka-operator-namespaced,groups=core,resources=pods,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:namespace=weka-operator-namespaced,groups=core,resources=pods/exec,verbs=create
// +kubebuilder:rbac:namespace=weka-operator-namespaced,groups="",resources=secrets,verbs=get;list;update;create;watch
// +kubebuilder:rbac:namespace=weka-operator-namespaced,groups="",resources=configmaps,verbs=get;list;update;create;watch
// +kubebuilder:rbac:groups="",resources=nodes,verbs=get;list;update;watch;patch
// +kubebuilder:rbac:groups="",resources=nodes/status,verbs=get;update;patch
// +kubebuilder:rbac:groups="",resources=nodes/proxy,verbs=get
// +kubebuilder:rbac:namespace=weka-operator-namespaced,groups="batch",resources=jobs,verbs=get;list;update;create;delete;watch
// +kubebuilder:rbac:groups=weka.weka.io,resources=wekamanualoperations,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=weka.weka.io,resources=wekamanualoperations/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=weka.weka.io,resources=wekamanualoperations/finalizers,verbs=update
// +kubebuilder:rbac:groups=metrics.k8s.io,resources=pods,verbs=get
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch
// +kubebuilder:rbac:groups="",resources=events,verbs=list
// +kubebuilder:rbac:namespace=weka-operator-namespaced,groups="",resources=services,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:namespace=weka-operator-namespaced,groups="",resources=endpoints,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:namespace=weka-operator-namespaced,groups=networking.k8s.io,resources=ingresses,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=namespaces,verbs=get;list;watch
//+kubebuilder:rbac:groups=storage.k8s.io,resources=storageclasses,verbs=create;get;list;watch;delete
//+kubebuilder:rbac:groups=storage.k8s.io,resources=csidrivers,verbs=create;get;list;watch;delete
//+kubebuilder:rbac:groups=objectstorage.k8s.io,resources=bucketclasses;bucketaccessclasses,verbs=create;get;list;watch;update;delete
//+kubebuilder:rbac:groups=objectstorage.k8s.io,resources=buckets,verbs=list
//+kubebuilder:rbac:namespace=weka-operator-namespaced,groups=coordination.k8s.io,resources=leases,verbs=create;delete;get;list;patch;update;watch
//+kubebuilder:rbac:groups=resource.k8s.io,resources=deviceclasses,verbs=get;list;watch
//+kubebuilder:rbac:namespace=weka-operator-namespaced,groups=resource.k8s.io,resources=resourceclaims,verbs=get;list;watch;create;delete
// +kubebuilder:rbac:groups="",resources=pods;configmaps;services;endpoints,verbs=get;list;watch
// +kubebuilder:rbac:groups=apps,resources=deployments;daemonsets,verbs=get;list;watch
// +kubebuilder:rbac:groups=batch,resources=jobs,verbs=get;list;watch
// +kubebuilder:rbac:groups=networking.k8s.io,resources=ingresses,verbs=get;list;watch
// +kubebuilder:rbac:groups=coordination.k8s.io,resources=leases,verbs=get;list;watch
// +kubebuilder:rbac:groups=resource.k8s.io,resources=resourceclaims,verbs=get;list;watch

// Reconcile reconciles a WekaContainer resource
func (r *ContainerController) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	ctx, logger := instrumentation.CreateLogSpan(ctx, "WekaContainerReconcile", "namespace", req.Namespace, "container_name", req.Name)
	defer logger.End()

	ctx, cancel := context.WithTimeout(ctx, config.Config.Timeouts.ReconcileTimeout)
	defer cancel()

	container, err := r.refreshContainer(ctx, req)
	if err != nil {
		if apierrors.IsNotFound(err) {
			logger.Info("Container not found, ignoring reconcile")
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	// NOTE: throttling map should be initialized before we define ReconciliationSteps,
	// otherwise the throttling will not work as expected
	if container.Status.Timestamps == nil {
		container.Status.Timestamps = make(map[string]metav1.Time)
	}

	uid := string(container.GetUID())
	logger.SetValues("mode", container.Spec.Mode, "uuid", uid, "object_uid", uid)
	if container.DeletionTimestamp != nil {
		// after the steps: ReconcileWekaLocalStatusOnDeletion stores a read during deletion
		defer lastLocalPsRead.Delete(container.GetUID())
	}
	steps := ContainerReconcileSteps(ctx, r, container)
	return reconcilerun.Run(ctx, &steps)
}

func (r *ContainerController) refreshContainer(ctx context.Context, req ctrl.Request) (*wekav1alpha1.WekaContainer, error) {
	ctx, logger := instrumentation.CreateLogSpan(ctx, "refreshContainer")
	defer logger.End()

	container := &wekav1alpha1.WekaContainer{}
	if err := r.Get(ctx, req.NamespacedName, container); err != nil {
		return nil, errors.Wrap(err, "refreshContainer")
	}
	logger.SetStatus(codes.Ok, "Container refreshed")
	return container, nil
}

func (r *ContainerController) SetupWithManager(mgr ctrl.Manager, wrappedReconcile reconcile.Reconciler) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&wekav1alpha1.WekaContainer{}).
		Owns(&v1.Pod{}).
		WithOptions(controller.Options{MaxConcurrentReconciles: config.Config.MaxWorkers.WekaContainer}).
		Complete(wrappedReconcile)
}
