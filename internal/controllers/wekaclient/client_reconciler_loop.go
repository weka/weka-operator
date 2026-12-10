package wekaclient

import (
	"context"
	stderrors "errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/pkg/errors"
	"github.com/weka/go-lib/pkg/workers"
	"github.com/weka/go-steps-engine/lifecycle"
	"github.com/weka/go-steps-engine/throttling"
	"github.com/weka/go-weka-observability/instrumentation"
	weka "github.com/weka/weka-operator/pkg/weka-k8s-api/api/v1alpha1"
	"github.com/weka/weka-operator/pkg/weka-k8s-api/api/v1alpha1/condition"
	"github.com/weka/weka-operator/pkg/weka-k8s-api/util"
	appsv1 "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/weka/weka-operator/internal/config"
	"github.com/weka/weka-operator/internal/consts"
	"github.com/weka/weka-operator/internal/controllers/factory"
	"github.com/weka/weka-operator/internal/controllers/operations"
	"github.com/weka/weka-operator/internal/controllers/operations/csi"
	"github.com/weka/weka-operator/internal/controllers/platform"
	"github.com/weka/weka-operator/internal/controllers/resources"
	"github.com/weka/weka-operator/internal/controllers/upgrade"
	"github.com/weka/weka-operator/internal/controllers/utils"
	"github.com/weka/weka-operator/internal/pkg/domain"
	"github.com/weka/weka-operator/internal/services"
	"github.com/weka/weka-operator/internal/services/discovery"
	"github.com/weka/weka-operator/internal/services/exec"
	"github.com/weka/weka-operator/internal/services/kubernetes"
	util2 "github.com/weka/weka-operator/pkg/util"
)

const defaultPortRangeBase = 45000

const AnnotationPrePullClient = "weka.io/prepull-client"

func NewClientReconcileLoop(r *ClientController) *clientReconcilerLoop {
	mgr := r.Manager
	kClient := mgr.GetClient()
	return &clientReconcilerLoop{
		Client:        kClient,
		Scheme:        mgr.GetScheme(),
		Recorder:      util2.WrapEventRecorder(mgr.GetEventRecorder("weka-operator"), mgr.GetScheme()),
		KubeService:   kubernetes.NewKubeService(kClient),
		Manager:       mgr,
		ThrottlingMap: r.ThrottlingMap,
		ExecService:   r.ExecService,
	}
}

type clientReconcilerLoop struct {
	client.Client
	Scheme         *runtime.Scheme
	KubeService    kubernetes.KubeService
	Manager        ctrl.Manager
	Recorder       events.EventRecorder
	containers     []*weka.WekaContainer
	wekaClient     *weka.WekaClient
	ThrottlingMap  throttling.Throttler
	nodes          []v1.Node
	toleratedNodes map[string]struct{}
	// keep in state for future steps referencing
	upgradeInProgress bool
	ExecService       exec.ExecService
	targetCluster     *weka.WekaCluster
	// true if there is a different existing client managing the CSI deployment
	csiDeploymentOwnedByDifferentClient bool
}

func ClientReconcileSteps(ctx context.Context, r *ClientController, wekaClient *weka.WekaClient) lifecycle.StepsEngine {
	loop := NewClientReconcileLoop(r)
	loop.wekaClient = wekaClient
	// Partitioned once here so the engine's Throttler and loop.RecordEventThrottled's ShouldRun/SetNow calls
	// share one partition; NewClientReconcileLoop cannot do this itself since it runs before wekaClient (and
	// so its UID) is known.
	loop.ThrottlingMap = r.ThrottlingMap.WithPartition("client/" + string(loop.wekaClient.GetUID()))

	// Read once so every predicate of this step list agrees even if the settings change mid-pass.
	csiEnabled := services.GetSettings(ctx).Csi.InstallationEnabled
	csiBaseReady := waitForPlatform(context.Background(), csiBaseComponent)
	managesCsi := func() bool { return csiEnabled && !loop.csiDeploymentOwnedByDifferentClient }

	k8sObject := &lifecycle.K8sObject{
		Client:     loop.Client,
		Object:     loop.wekaClient,
		Conditions: &loop.wekaClient.Status.Conditions,
	}

	return lifecycle.StepsEngine{
		StateKeeper: k8sObject,
		Throttler:   loop.ThrottlingMap,
		Steps: []lifecycle.Step{
			&lifecycle.SimpleStep{Run: loop.getCurrentContainers},
			&lifecycle.SimpleStep{Run: loop.setApplicableNodes},
			&lifecycle.SimpleStep{Run: loop.setToleratedNodes},
			&lifecycle.SimpleStep{
				Run: loop.updateMetrics,
				Throttling: &throttling.ThrottlingSettings{
					Interval: time.Minute,
				},
			},
			&lifecycle.SimpleStep{
				Run: loop.FetchTargetCluster,
				Predicates: lifecycle.Predicates{
					func() bool {
						emptyRef := weka.ObjectReference{}
						return wekaClient.Spec.TargetCluster != emptyRef && wekaClient.Spec.TargetCluster.Name != ""
					},
					lifecycle.BoolValue(csiEnabled),
				},
			},
			&lifecycle.SimpleStep{
				Run: loop.CheckExistingCsiControllerOwner,
				Predicates: lifecycle.Predicates{
					lifecycle.BoolValue(csiEnabled),
				},
			},
			// NOTE: both tolerations mismatch and node selector mismatch deletion
			// are now handled at container level in deleteIfTolerationsMismatch
			// and deleteIfNodeSelectorMismatch respectively.
			&lifecycle.SimpleStep{
				Run: loop.FetchTargetCluster,
				Predicates: lifecycle.Predicates{
					func() bool {
						emptyRef := weka.ObjectReference{}
						return wekaClient.Spec.TargetCluster != emptyRef && wekaClient.Spec.TargetCluster.Name != "" && loop.targetCluster == nil
					},
				},
			},
			// Pause client containers when target cluster is paused
			&lifecycle.SimpleStep{
				Predicates: lifecycle.Predicates{
					loop.targetClusterIsPaused,
				},
				Run:             loop.handleTargetClusterPause,
				FinishOnSuccess: true,
			},
			// Recover paused client containers when target cluster is explicitly unpaused
			&lifecycle.SimpleStep{
				Predicates: lifecycle.Predicates{
					loop.targetClusterIsExplicitlyUnpaused,
					loop.hasPausedContainers,
				},
				Run:             loop.recoverPausedClientContainers,
				ContinueOnError: true,
			},
			&lifecycle.SimpleStep{
				Run: loop.HandleDeletion,
				Predicates: lifecycle.Predicates{
					wekaClient.IsMarkedForDeletion,
				},
				FinishOnSuccess: true,
			},
			&lifecycle.SimpleStep{
				Run: loop.ensureFinalizer,
				Predicates: lifecycle.Predicates{
					func() bool { return wekaClient.GetFinalizers() == nil },
				},
			},
			&lifecycle.SimpleStep{
				Run: loop.ValidateClientVersionCompatibility,
				Predicates: lifecycle.Predicates{
					func() bool { return loop.targetCluster != nil },
					// Nothing runs the weka image when useNfs is set, so its version cannot be
					// incompatible with anything.
					func() bool { return !wekaClient.Spec.UseNfs },
				},
			},
			&lifecycle.SimpleStep{
				Name: "EnsureClientsWekaContainers",
				Run:  loop.EnsureClientsWekaContainers,
				Predicates: lifecycle.Predicates{
					// useNfs deploys CSI and nothing else; the CSI steps below do not depend on a
					// container existing.
					func() bool { return !wekaClient.Spec.UseNfs },
				},
			},
			// Deliberately not gated on Csi.Enabled: the claims may have been made while CSI was
			// enabled and CSI disabled afterwards, and the per-container release in finalizeContainer
			// is gated the same way -- so gating here too would leak them permanently.
			&lifecycle.SimpleStep{
				Name:            "CleanupOrphanedCsiNodeRetainLabels",
				Run:             loop.CleanupOrphanedCsiNodeRetainLabels,
				ContinueOnError: true,
				Throttling: &throttling.ThrottlingSettings{
					Interval: time.Minute,
				},
			},
			// Reports the wait on CsiDeployed and requeues, but must not stop the pass: spec updates and upgrades
			// below are unrelated to CSI. The CSI create steps are skipped through csiBaseReady instead.
			&lifecycle.SimpleStep{
				State:              &lifecycle.State{Name: condition.CondCsiDeployed},
				SkipStepStateCheck: true,
				Run:                waitForCsiBase,
				Predicates: lifecycle.Predicates{
					lifecycle.BoolValue(csiEnabled && !csiBaseReady),
				},
				ContinueOnError: true,
			},
			&lifecycle.SimpleStep{
				State:              &lifecycle.State{Name: condition.CondCsiDeployed},
				SkipStepStateCheck: true,
				Run:                loop.DeployCsiPlugin,
				Predicates: lifecycle.Predicates{
					managesCsi,
					lifecycle.BoolValue(csiBaseReady),
				},
				ContinueOnError: true,
			},
			&lifecycle.SimpleStep{
				Run: loop.CheckCsiConfigChanged,
				Predicates: lifecycle.Predicates{
					lifecycle.IsTrueCondition(condition.CondCsiDeployed, &wekaClient.Status.Conditions),
				},
			},
			&lifecycle.SimpleStep{
				Run: loop.UpdateCsiController,
				Predicates: lifecycle.Predicates{
					lifecycle.IsTrueCondition(condition.CondCsiDeployed, &wekaClient.Status.Conditions),
					managesCsi,
					func() bool {
						return wekaClient.Spec.CsiConfig == nil || !wekaClient.Spec.CsiConfig.DisableControllerCreation
					},
				},
				ContinueOnError: true,
			},
			&lifecycle.SimpleStep{
				State:              &lifecycle.State{Name: condition.CondCsiNodeDaemonSetDeployed},
				SkipStepStateCheck: true,
				Run:                loop.DeployCsiNodeDaemonSetForClient,
				Predicates: lifecycle.Predicates{
					lifecycle.BoolValue(csiEnabled),
					lifecycle.BoolValue(csiBaseReady),
				},
				ContinueOnError: true,
			},
			&lifecycle.SimpleStep{
				// CSI globally disabled: tear down the per-client node daemonset.
				// Mirrors the deploy step above and is keyed on the same
				// CondCsiNodeDaemonSetDeployed condition, so we only undeploy for
				// clients that actually deployed one. The deploy step is skipped
				// (predicate false) when CSI is off, and a predicate-skip does not
				// clear the step's state condition - so the condition stays True
				// and this step fires. This runs for every client, unlike the
				// disable teardown in CheckCsiConfigChanged which is gated on
				// CondCsiDeployed (only managing clients) and so would otherwise
				// leak a non-managing client's node daemonset. NotFound is treated
				// as success.
				Run: loop.UndeployCsiNodeDaemonSetForClient,
				Predicates: lifecycle.Predicates{
					lifecycle.BoolValue(!csiEnabled),
					lifecycle.IsTrueCondition(condition.CondCsiNodeDaemonSetDeployed, &wekaClient.Status.Conditions),
				},
				ContinueOnError: true,
			},
			&lifecycle.SimpleStep{
				Run: loop.UpdateCsiNodeDaemonSet,
				Predicates: lifecycle.Predicates{
					lifecycle.IsTrueCondition(condition.CondCsiNodeDaemonSetDeployed, &wekaClient.Status.Conditions),
					lifecycle.BoolValue(csiEnabled),
				},
				ContinueOnError: true,
			},
			&lifecycle.SimpleStep{Run: loop.HandleSpecUpdates},
			&lifecycle.SimpleStep{Run: loop.HandleUpgrade},
			&lifecycle.SimpleStep{
				Run: loop.setStatusRunning,
				Predicates: lifecycle.Predicates{
					// upgrade step might not fail (with ExpectedError) so check if upgrade is in progress
					func() bool {
						return !loop.upgradeInProgress && wekaClient.Status.Status != weka.WekaClientStatusRunning
					},
				},
			},
		},
	}
}

const csiBaseComponent = "csi-base"

var waitForPlatform = platform.WaitFor

// waitForCsiBase gates the CSI steps on the platform controller having applied the CSI service accounts, RBAC and SCCs.
func waitForCsiBase(ctx context.Context) error {
	if waitForPlatform(ctx, csiBaseComponent) {
		return nil
	}
	return lifecycle.NewWaitErrorWithDuration(
		errors.Errorf("waiting for platform component %s", csiBaseComponent),
		10*time.Second)
}

func (c *clientReconcilerLoop) clientManagesCsiDeployment(ctx context.Context) bool {
	return services.GetSettings(ctx).Csi.InstallationEnabled && !c.csiDeploymentOwnedByDifferentClient
}

func (c *clientReconcilerLoop) HandleDeletion(ctx context.Context) error {
	logger := instrumentation.CurrentSpanLogger(ctx)

	if !controllerutil.ContainsFinalizer(c.wekaClient, consts.WekaFinalizer) &&
		!controllerutil.ContainsFinalizer(c.wekaClient, consts.WekaFinalizerDeprecated) {
		return nil
	}

	if err := c.updateStatusIfNotEquals(ctx, weka.WekaClientStatusDestroying); err != nil {
		return err
	}

	if err := c.finalizeClient(ctx); err != nil {
		return err
	}

	controllerutil.RemoveFinalizer(c.wekaClient, consts.WekaFinalizer)
	controllerutil.RemoveFinalizer(c.wekaClient, consts.WekaFinalizerDeprecated)
	if err := c.Update(ctx, c.wekaClient); err != nil {
		logger.Error(err, "Error removing finalizer")
		return errors.Wrap(err, "failed to update wekaClient")
	}

	logger.Info("Deleting wekaClient")
	return nil
}

func (c *clientReconcilerLoop) RecordEvent(eventtype *string, reason, action, message string) error {
	if c.wekaClient == nil {
		return fmt.Errorf("current client is nil")
	}
	if eventtype == nil {
		normal := v1.EventTypeNormal
		eventtype = &normal
	}

	util2.RecordEvent(c.Recorder, c.wekaClient, *eventtype, reason, action, message)
	return nil
}

func (c *clientReconcilerLoop) ensureFinalizer(ctx context.Context) error {
	logger := instrumentation.CurrentSpanLogger(ctx)

	logger.Info("Adding Finalizer for weka client")
	if ok := controllerutil.AddFinalizer(c.wekaClient, consts.WekaFinalizer); !ok {
		return nil
	}

	err := c.Update(ctx, c.wekaClient)
	if err != nil {
		return errors.Wrap(err, "failed to update wekaClient with finalizer")
	}
	return nil
}

func (c *clientReconcilerLoop) finalizeClient(ctx context.Context) error {
	// make sure to delete all weka containers

	toDelete := []*weka.WekaContainer{}
	for _, container := range c.containers {
		if container.IsMarkedForDeletion() {
			continue
		}
		toDelete = append(toDelete, container)
	}

	err := workers.ProcessConcurrently(ctx, toDelete, len(toDelete), func(ctx context.Context, container *weka.WekaContainer) error {
		return services.SetContainerStateDestroying(ctx, container, c.Client)
	}).AsError()

	if err != nil {
		return errors.Wrap(err, "failed to mark containers destroying")
	}

	if len(c.containers) > 0 {
		return lifecycle.NewWaitErrorWithDuration(errors.New("waiting for client weka containers to be deleted"), time.Second*15)
	}

	// Undeploy this client's dedicated CSI node DaemonSet (one is created
	// per client; the DaemonSet's controller owner is the operator Deployment,
	// so it is not garbage-collected with the WekaClient and must be removed here).
	// Always attempt cleanup regardless of the current Csi.Enabled value:
	// the daemonset may have been created while CSI was enabled and CSI
	// disabled afterwards. UndeployCsiNodeDaemonSetForClient treats NotFound
	// as success, so this is a no-op when nothing is present.
	if undeployErr := c.UndeployCsiNodeDaemonSetForClient(ctx); undeployErr != nil {
		return errors.Wrap(undeployErr, "failed to undeploy per-client CSI node daemonset")
	}

	// Release any csi-node retain claims still standing. Normally each container releases its own in
	// finalizeContainer, and the reconcile-loop sweep catches stragglers -- but that step is
	// unreachable here, because HandleDeletion is FinishOnSuccess and ends the flow before it. Without
	// this, a container that never finalized (force-deleted, finalizer stripped by hand) would leave
	// its claim on the node forever, with no owner left to clean it up.
	if retainErr := c.CleanupOrphanedCsiNodeRetainLabels(ctx); retainErr != nil {
		return errors.Wrap(retainErr, "failed to release csi-node retain labels")
	}

	// Undeploy shared CSI components only if this client manages them
	if c.clientManagesCsiDeployment(ctx) {
		err = c.UndeployCsiPlugin(ctx)
		if err != nil {
			return errors.Wrap(err, "failed to undeploy CSI plugin")
		}
	}

	return nil
}

func (c *clientReconcilerLoop) getCurrentContainers(ctx context.Context) error {
	currentContainers, err := discovery.GetClientContainers(ctx, c.Client, c.wekaClient)
	if err != nil {
		return err
	}
	c.containers = currentContainers
	return nil
}

func (c *clientReconcilerLoop) EnsureClientsWekaContainers(ctx context.Context) error {
	if len(c.nodes) == 0 {
		// No nodes to deploy on
		return nil
	}

	nodeToContainer := make(map[string]*weka.WekaContainer)
	for _, container := range c.containers {
		nodeName := string(container.Spec.NodeAffinity)
		nodeToContainer[nodeName] = container
	}

	toUpdate := []*weka.WekaContainer{}
	for i := range c.nodes {
		node := &c.nodes[i]
		// skip nodes that do not tolerate client tolerations
		if _, ok := c.toleratedNodes[node.Name]; !ok {
			continue
		}
		// skip nodes that already have a container
		if _, ok := nodeToContainer[node.Name]; ok {
			continue
		} else {
			wekaContainer, err := c.buildClientWekaContainer(ctx, node.Name)
			if err != nil {
				return errors.Wrap(err, "failed to build client weka container")
			}
			toUpdate = append(toUpdate, wekaContainer)
		}
	}

	return workers.ProcessConcurrently(ctx, toUpdate, 32, func(ctx context.Context, wekaContainer *weka.WekaContainer) error {
		err := ctrl.SetControllerReference(c.wekaClient, wekaContainer, c.Scheme)
		if err != nil {
			return errors.Wrap(err, "failed to set controller reference")
		}

		found := &weka.WekaContainer{}
		err = c.Get(ctx, client.ObjectKey{Namespace: wekaContainer.Namespace, Name: wekaContainer.Name}, found)
		if err != nil && apierrors.IsNotFound(err) {
			err = c.resolveJoinIps(ctx)
			if err != nil {
				return errors.Wrap(err, "failed to resolve join ips")
			}
			// Always re-applying, either we had JoinIps set by user, or we have resolving re-populating them
			wekaContainer.Spec.JoinIps = c.wekaClient.Spec.JoinIps

			err = c.Create(ctx, wekaContainer)
			if err != nil {
				return errors.Wrap(err, "failed to create weka container")
			}
		} else if err == nil {
			// container already exists, but we did not have it in our nodeToContainer map
			// try to update labels
			err = c.updateClientLabels(ctx, wekaContainer, found)
			if err != nil {
				return err
			}
		}
		return nil
	}).AsError()
}

func (c *clientReconcilerLoop) updateClientLabels(ctx context.Context, expected, found *weka.WekaContainer) error {
	logger := instrumentation.CurrentSpanLogger(ctx)

	missingLabels := util2.MapMissingItems(found.Labels, expected.Labels)
	// if there are missing labels, we need to update the client
	if len(missingLabels) > 0 {
		logger.Info("Updating client missing labels", "client", found.Name)
		maps.Copy(found.Labels, missingLabels)
		err := c.Update(ctx, found)
		if err != nil {
			err = fmt.Errorf("failed to update client %s labels: %w", found.Name, err)
			return err
		}
	}
	return nil
}

func (c *clientReconcilerLoop) buildClientWekaContainer(ctx context.Context, nodeName string) (*weka.WekaContainer, error) {
	ctx, logger := instrumentation.CreateLogSpan(ctx, "buildClientWekaContainer", "node", nodeName)
	defer logger.End()

	wekaClient := c.wekaClient

	whCaCert, _ := domain.GetWekaHomeClientCacertSecret(wekaClient, c.targetCluster)

	additionalSecrets := domain.WekaHomeAdditionalSecrets(nil, whCaCert)

	tolerations := util.ExpandTolerations([]v1.Toleration{}, wekaClient.Spec.Tolerations, wekaClient.Spec.RawTolerations)
	clientName, err := c.getClientContainerName(ctx, nodeName)
	if err != nil {
		logger.Error(err, "Failed to create client container name, too long", "clientName", clientName)
		return nil, err
	}

	driversDistService, _ := utils.ResolveDriversDistService(ctx, c.Client, wekaClient.Namespace, wekaClient.Spec.DriversDistService)

	// Apply default portRange if dynamic port allocation is needed
	portRange := getDefaultedPortRange(wekaClient.Spec.Port, wekaClient.Spec.AgentPort, wekaClient.Spec.PortRange)

	labels := factory.BuildClientContainerLabels(wekaClient)

	// Apply default secret ref if not specified
	secretName := getDefaultedWekaSecretRef(wekaClient.Spec.WekaSecretRef, wekaClient.Spec.TargetCluster.Name)

	wekaContainerName := resources.GetWekaClientContainerName(wekaClient)

	dpdkBaseMemoryMb := 64
	if wekaClient.Spec.GetOverrides().DpdkBaseMemoryMb != 0 {
		dpdkBaseMemoryMb = wekaClient.Spec.GetOverrides().DpdkBaseMemoryMb
	}

	container := &weka.WekaContainer{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "weka.weka.io/v1alpha1",
			Kind:       "WekaContainer",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:        clientName,
			Namespace:   wekaClient.Namespace,
			Labels:      labels,
			Annotations: resources.FilterKubectlAnnotations(wekaClient.GetAnnotations()),
		},
		Spec: weka.WekaContainerSpec{
			NodeAffinity:        weka.NodeName(nodeName),
			Port:                wekaClient.Spec.Port,
			AgentPort:           wekaClient.Spec.AgentPort,
			PortRange:           portRange,
			Image:               wekaClient.Spec.Image,
			ImagePullSecret:     wekaClient.Spec.ImagePullSecret,
			WekaContainerName:   wekaContainerName,
			Mode:                weka.WekaContainerModeClient,
			NumCores:            c.getClientCores(),
			ExtraCores:          wekaClient.Spec.ExtraCores,
			Numa:                wekaClient.Spec.Numa,
			CpuPolicy:           wekaClient.Spec.CpuPolicy,
			CoreIds:             wekaClient.Spec.CoreIds,
			NonDatapathCoreIds:  wekaClient.Spec.NonDatapathCoreIds,
			Network:             wekaClient.Spec.Network,
			Ipv6:                wekaClient.Spec.Ipv6,
			Hugepages:           c.getClientHugePages(),
			HugepagesOffset:     c.getHugepagesOffset(),
			HugepagesSize:       "2Mi",
			WekaSecretRef:       v1.EnvVarSource{SecretKeyRef: &v1.SecretKeySelector{Key: secretName}},
			DriversDistService:  driversDistService,
			DriversBuildId:      wekaClient.Spec.GetOverrides().DriversBuildId,
			JoinIps:             wekaClient.Spec.JoinIps,
			TracesConfiguration: wekaClient.Spec.TracesConfiguration,
			Tolerations:         tolerations,
			AdditionalMemory:    wekaClient.Spec.AdditionalMemory,
			AdditionalSecrets:   additionalSecrets,
			UpgradePolicyType:   wekaClient.Spec.UpgradePolicy.Type,
			AllowHotUpgrade:     wekaClient.Spec.AllowHotUpgrade,
			DriversLoaderImage:  wekaClient.Spec.GetOverrides().DriversLoaderImage,
			DpdkBaseMemoryMb:    dpdkBaseMemoryMb,
			Overrides: &weka.WekaContainerSpecOverrides{
				MachineIdentifierNodeRef: wekaClient.Spec.GetOverrides().MachineIdentifierNodeRef,
				ForceDrain:               wekaClient.Spec.GetOverrides().ForceDrain,
				SkipActiveMountsCheck:    wekaClient.Spec.GetOverrides().SkipActiveMountsCheck,
				UmountOnHost:             wekaClient.Spec.GetOverrides().UmountOnHost,
				NoReserveSpace:           wekaClient.Spec.GetOverrides().NoReserveSpace,
			},
			AutoRemoveTimeout:     wekaClient.Spec.AutoRemoveTimeout,
			Resources:             wekaClient.Spec.Resources,
			PVC:                   resources.GetPvcConfig(wekaClient.Spec.GlobalPVC),
			NoAffinityConstraints: wekaClient.Spec.GetOverrides().DropAffinityConstraints,
			// NodeSelector is propagated from WekaClient for container-level node selector mismatch validation.
			// Note: Clients use NodeAffinity for scheduling, but NodeSelector is used for validation.
			NodeSelector:      wekaClient.Spec.NodeSelector,
			ExtraVolumes:      resources.NormalizeExtraVolumes(wekaClient.Spec.ExtraVolumes),
			ExtraVolumeMounts: wekaClient.Spec.ExtraVolumeMounts,
		},
	}

	if wekaClient.Spec.ServiceAccountName != "" {
		container.Spec.ServiceAccountName = wekaClient.Spec.ServiceAccountName
	}
	return container, nil
}

func (c *clientReconcilerLoop) getClientContainerName(ctx context.Context, nodeName string) (string, error) {
	clientName := fmt.Sprintf("%s-%s", c.wekaClient.Name, nodeName)
	if len(clientName) <= 63 {
		return clientName, nil
	}

	nodeObj := &v1.Node{}
	err := c.Get(ctx, client.ObjectKey{Name: nodeName}, nodeObj)
	if err != nil {
		return "", errors.Wrap(err, "failed to get node")
	}
	if nodeObj.Name == "" {
		return "", errors.New("node not found")
	}
	clientName = fmt.Sprintf("%s-%s", c.wekaClient.Name, nodeObj.UID)
	if len(clientName) > 63 {
		name := c.wekaClient.Name[:62-len(nodeObj.UID)]
		clientName = fmt.Sprintf("%s-%s", name, nodeObj.UID)
	}
	return clientName, nil
}

func (c *clientReconcilerLoop) resolveJoinIps(ctx context.Context) error {
	logger := instrumentation.CurrentSpanLogger(ctx)

	targetCluster := c.targetCluster
	if targetCluster == nil {
		return nil
	}

	joinIps, err := services.ClustersCachedInfo.GetJoinIps(ctx, string(targetCluster.GetUID()), targetCluster.Name, targetCluster.Namespace)
	if err != nil {
		logger.Error(err, "Need to refresh join ips", "cluster", targetCluster.Name)
		return err
	}

	c.wekaClient.Spec.JoinIps = joinIps
	// not committing on purpose. If it will be - let it be. Just ad-hocy create for initial client create use. It wont be needed later
	// and new reconciliation loops will refresh it each time
	return nil
}

func (c *clientReconcilerLoop) HandleSpecUpdates(ctx context.Context) error {
	logger := instrumentation.CurrentSpanLogger(ctx)

	updatableSpec := NewUpdatableClientSpec(c.wekaClient, c.targetCluster)
	// resolve the same way container creation does: with the spec value left empty for
	// auto-resolution, the raw value would overwrite the containers' resolved policy URL
	// with "" and the drivers-loader would run with no distribution server
	updatableSpec.DriversDistService, _ = utils.ResolveDriversDistService(ctx, c.Client, c.wekaClient.Namespace, c.wekaClient.Spec.DriversDistService)
	specHash, err := util2.HashStruct(updatableSpec)
	if err != nil {
		return err
	}

	if specHash != c.wekaClient.Status.LastAppliedSpec {
		logger.Info("Client spec has changed, updating containers")
		for _, container := range c.containers {
			err = c.updateContainerIfChanged(ctx, container, updatableSpec)
			if err != nil {
				return err
			}
		}

		logger.Info("Updating last applied spec", "newSpecHash", specHash, "lastAppliedSpecHash", c.wekaClient.Status.LastAppliedSpec)
		c.wekaClient.Status.LastAppliedSpec = specHash
		err = c.Status().Update(ctx, c.wekaClient)
		if err != nil {
			return err
		}
	}

	return nil
}

func (c *clientReconcilerLoop) updateContainerIfChanged(ctx context.Context, container *weka.WekaContainer, newClientSpec *UpdatableClientSpec) error {
	logger := instrumentation.CurrentSpanLogger(ctx)

	patch := client.MergeFrom(container.DeepCopy())
	changed := false

	if container.Spec.DriversDistService != newClientSpec.DriversDistService {
		container.Spec.DriversDistService = newClientSpec.DriversDistService
		changed = true
	}

	if container.Spec.DriversBuildId != newClientSpec.DriversBuildId {
		container.Spec.DriversBuildId = newClientSpec.DriversBuildId
		changed = true
	}

	if container.Spec.ImagePullSecret != newClientSpec.ImagePullSecret {
		container.Spec.ImagePullSecret = newClientSpec.ImagePullSecret
		changed = true
	}

	if container.Spec.WekaSecretRef.SecretKeyRef.Key != newClientSpec.WekaSecretRef {
		container.Spec.WekaSecretRef = v1.EnvVarSource{SecretKeyRef: &v1.SecretKeySelector{Key: newClientSpec.WekaSecretRef}}
		changed = true
	}

	if container.Spec.AdditionalMemory != newClientSpec.AdditionalMemory {
		container.Spec.AdditionalMemory = newClientSpec.AdditionalMemory
		changed = true
	}

	if podResourcesDigest(container.Spec.Resources) != newClientSpec.ResourcesDigest {
		container.Spec.Resources = newClientSpec.Resources.DeepCopy()
		changed = true
	}

	if !resources.ExtraVolumesEqual(container.Spec.ExtraVolumes, newClientSpec.ExtraVolumes) {
		container.Spec.ExtraVolumes = newClientSpec.ExtraVolumes.DeepCopy()
		changed = true
	}

	if !resources.ExtraVolumeMountsEqual(container.Spec.ExtraVolumeMounts, newClientSpec.ExtraVolumeMounts) {
		container.Spec.ExtraVolumeMounts = slices.Clone(newClientSpec.ExtraVolumeMounts)
		changed = true
	}

	if container.Spec.UpgradePolicyType != newClientSpec.UpgradePolicy.Type {
		container.Spec.UpgradePolicyType = newClientSpec.UpgradePolicy.Type
		if container.Spec.Overrides == nil {
			container.Spec.Overrides = &weka.WekaContainerSpecOverrides{}
		}
		if newClientSpec.UpgradePolicy.Type == weka.UpgradePolicyTypeAllAtOnceForce {
			container.Spec.Overrides.UpgradeForceReplace = true
		} else {
			container.Spec.Overrides.UpgradeForceReplace = false
		}
		changed = true
	}

	if container.Spec.DriversLoaderImage != newClientSpec.DriversLoaderImage {
		container.Spec.DriversLoaderImage = newClientSpec.DriversLoaderImage
		changed = true
	}

	if container.Spec.Port != newClientSpec.Port {
		container.Spec.Port = newClientSpec.Port
		changed = true
	}

	if container.Spec.AgentPort != newClientSpec.AgentPort {
		container.Spec.AgentPort = newClientSpec.AgentPort
		changed = true
	}

	if container.Spec.PortRange == nil && newClientSpec.PortRange != nil {
		container.Spec.PortRange = newClientSpec.PortRange
		changed = true
	}

	if container.Spec.PortRange != nil && newClientSpec.PortRange == nil {
		container.Spec.PortRange = nil
		changed = true
	}

	if container.Spec.PortRange != nil && newClientSpec.PortRange != nil && !isPortRangeEqual(*container.Spec.PortRange, *newClientSpec.PortRange) {
		container.Spec.PortRange.BasePort = newClientSpec.PortRange.BasePort
		container.Spec.PortRange.PortRange = newClientSpec.PortRange.PortRange
		changed = true
	}

	if container.Spec.TracesConfiguration != newClientSpec.TracesConfiguration {
		container.Spec.TracesConfiguration = newClientSpec.TracesConfiguration
		changed = true
	}

	if container.Spec.AutoRemoveTimeout != newClientSpec.AutoRemoveTimeout {
		container.Spec.AutoRemoveTimeout = newClientSpec.AutoRemoveTimeout
		changed = true
	}

	if container.Spec.GetOverrides().ForceDrain != newClientSpec.ForceDrain {
		if container.Spec.Overrides == nil {
			container.Spec.Overrides = &weka.WekaContainerSpecOverrides{}
		}
		container.Spec.GetOverrides().ForceDrain = newClientSpec.ForceDrain
		changed = true
	}

	if container.Spec.GetOverrides().SkipActiveMountsCheck != newClientSpec.SkipActiveMountsCheck {
		if container.Spec.Overrides == nil {
			container.Spec.Overrides = &weka.WekaContainerSpecOverrides{}
		}
		container.Spec.GetOverrides().SkipActiveMountsCheck = newClientSpec.SkipActiveMountsCheck
		changed = true
	}

	if container.Spec.GetOverrides().UmountOnHost != newClientSpec.UmountOnHost {
		if container.Spec.Overrides == nil {
			container.Spec.Overrides = &weka.WekaContainerSpecOverrides{}
		}
		container.Spec.GetOverrides().UmountOnHost = newClientSpec.UmountOnHost
		changed = true
	}

	if container.Spec.NumCores != newClientSpec.CoresNumber {
		// TODO: validate that we are not updating on non-single IP interfaces, specifically not on EKS AWS DPDK
		if newClientSpec.CoresNumber < container.Spec.NumCores {
			logger.Error(errors.New("coresNum cannot be decreased"), "coresNum cannot be decreased, ignoring the change")
		} else {
			container.Spec.NumCores = c.getClientCores()
			container.Spec.Hugepages = c.getClientHugePages()
			container.Spec.HugepagesOffset = c.getHugepagesOffset()
			changed = true
		}
	}

	if container.Spec.ExtraCores != newClientSpec.ExtraCores {
		container.Spec.ExtraCores = newClientSpec.ExtraCores
		changed = true
	}

	if !reflect.DeepEqual(container.Spec.Numa, newClientSpec.Numa) {
		container.Spec.Numa = newClientSpec.Numa
		changed = true
	}

	if container.Spec.CpuPolicy != newClientSpec.CpuPolicy {
		container.Spec.CpuPolicy = newClientSpec.CpuPolicy
		changed = true
	}

	if !container.Spec.Network.Equal(&newClientSpec.Network) {
		container.Spec.Network = newClientSpec.Network
		changed = true
	}

	if container.Spec.Ipv6 != newClientSpec.Ipv6 {
		container.Spec.Ipv6 = newClientSpec.Ipv6
		changed = true
	}

	newTolerations := util.ExpandTolerations([]v1.Toleration{}, newClientSpec.Tolerations, newClientSpec.RawTolerations)
	oldTolerations := util.NormalizeTolerations(container.Spec.Tolerations)
	if !reflect.DeepEqual(oldTolerations, newTolerations) {
		container.Spec.Tolerations = newTolerations
		changed = true
	}

	// Propagate PVC config only if the container doesn't have one set yet
	if container.Spec.PVC == nil && newClientSpec.PvcConfig != nil {
		container.Spec.PVC = newClientSpec.PvcConfig
		changed = true
	}

	// desired labels = client's labels + required labels
	// priority-wise, required labels have the highest priority
	newLabels := factory.BuildClientContainerLabels(c.wekaClient)
	logger.Info("aligning labels", "newLabels", newLabels, "oldLabels", container.Labels)
	if !util2.NewHashableMap(newLabels).Equals(util2.NewHashableMap(container.Labels)) {
		container.Labels = newLabels
		changed = true
	}

	newAnnotations := resources.FilterKubectlAnnotations(c.wekaClient.GetAnnotations())
	oldAnnotations := container.GetAnnotations()
	if !util2.NewHashableMap(newAnnotations).Equals(util2.NewHashableMap(oldAnnotations)) {
		container.SetAnnotations(newAnnotations)
		changed = true
	}

	// Propagate NodeSelector for container-level node selector mismatch validation.
	if !util2.NewHashableMap(container.Spec.NodeSelector).Equals(newClientSpec.NodeSelector) {
		container.Spec.NodeSelector = c.wekaClient.Spec.NodeSelector
		changed = true
	}

	// Propagate the resolved wekaHome cacertSecret so a change reaches already-running containers,
	// not only ones created after the change (buildClientWekaContainer only runs on container-create).
	if container.Spec.AdditionalSecrets["wekahome-cacert"] != newClientSpec.WekaHomeCacertSecret {
		container.Spec.AdditionalSecrets = domain.WekaHomeAdditionalSecrets(container.Spec.AdditionalSecrets, newClientSpec.WekaHomeCacertSecret)
		changed = true
	}

	if container.Spec.NoAffinityConstraints != newClientSpec.DropAffinityConstraints {
		container.Spec.NoAffinityConstraints = newClientSpec.DropAffinityConstraints
		changed = true
	}

	dpdkBaseMemoryMb := 64
	if newClientSpec.DpdkBaseMemoryMb != 0 {
		dpdkBaseMemoryMb = newClientSpec.DpdkBaseMemoryMb
	}
	if container.Spec.DpdkBaseMemoryMb != dpdkBaseMemoryMb {
		// When dpdkBaseMemoryMb changes, recalculate hugepages and hugepagesOffset
		// because they include a DPDK memory component
		container.Spec.DpdkBaseMemoryMb = dpdkBaseMemoryMb
		container.Spec.Hugepages = c.getClientHugePages()
		container.Spec.HugepagesOffset = c.getHugepagesOffset()
		changed = true
	}

	if changed {
		err := c.Patch(ctx, container, patch)
		if err != nil {
			return errors.Wrap(err, "failed to patch weka container")
		}
		logger.Debug("Client container updated", "container", container.Name)
	}
	return nil
}

func (c *clientReconcilerLoop) getApplicableNodes(ctx context.Context) ([]v1.Node, error) {
	ctx, logger := instrumentation.CreateLogSpan(ctx, "getApplicableNodes")
	defer logger.End()

	nodes, err := c.KubeService.GetNodes(ctx, c.wekaClient.Spec.NodeSelector)
	if err != nil {
		return nil, errors.Wrap(err, "failed to get applicable nodes by labels")
	}

	logger.Info("Nodes matching selector", "selector", c.wekaClient.Spec.NodeSelector, "nodes", len(nodes))
	return nodes, nil
}

func (c *clientReconcilerLoop) setToleratedNodes(ctx context.Context) error {
	_, logger := instrumentation.CreateLogSpan(ctx, "setToleratedNodes")
	defer logger.End()

	nodes := c.nodes

	if c.toleratedNodes == nil {
		c.toleratedNodes = make(map[string]struct{})
	}

	scheduling := services.GetSettings(ctx).Scheduling
	if config.Config.SkipClientsTolerationValidation || scheduling.ClientsTolerateAll {
		logger.Debug("Skipping node taints and client tolerations check")

		// all nodes are tolerated
		for i := range nodes {
			c.toleratedNodes[nodes[i].Name] = struct{}{}
		}
	} else {
		clientTolerations := util.ExpandTolerations([]v1.Toleration{}, c.wekaClient.Spec.Tolerations, c.wekaClient.Spec.RawTolerations)
		// account for "expanded" NoSchedule tolerations
		clientTolerations = resources.ConditionalExpandNoScheduleTolerations(clientTolerations, !config.Config.SkipClientNoScheduleToleration)
		// When enabled the client pod carries this one, so a cordon alone must not rule the node out
		// here. This set is built from scratch rather than from the pod's tolerations, so it has to be
		// added back.
		tolerateCordon := scheduling.TolerateCordon
		clientTolerations = append(clientTolerations, resources.ClientTolerations(scheduling)...)

		for i := range nodes {
			node := &nodes[i]
			// Checked ahead of the taints: the client's NoSchedule expansion tolerates every
			// NoSchedule taint, so the cordon would otherwise pass unnoticed.
			if !tolerateCordon && node.Spec.Unschedulable {
				continue
			}
			// NOTE: we do not account for ignored taints here as we don't want to create new client containers
			// on any "unhealthy" nodes, even if the client tolerates the taint
			if !util2.CheckTolerations(node.Spec.Taints, clientTolerations, nil) {
				continue
			}
			c.toleratedNodes[node.Name] = struct{}{}
		}

		logger.Info("Nodes after taints/tolerations check", "nodes", len(c.toleratedNodes), "allNodes", len(nodes))
	}

	return nil
}

func (c *clientReconcilerLoop) GetUpgradedCount() int {
	count := 0
	for _, container := range c.containers {
		if container.Status.LastAppliedImage == c.wekaClient.Spec.Image && container.Spec.Image == c.wekaClient.Spec.Image {
			count++
		}
	}
	return count
}

func (c *clientReconcilerLoop) emitClientUpgradeCustomEvent(ctx context.Context) {
	ctx, logger := instrumentation.CreateLogSpan(ctx, "emitClientUpgradeCustomEvent")
	defer logger.End()

	logger.Info("Emitting client custom event")

	clusterContainers, err := discovery.GetClusterContainers(ctx, c.Manager.GetClient(), c.targetCluster, "")
	if err != nil {
		logger.Error(err, "Failed to get cluster containers for emitting client upgrade event")
		return
	}

	activeContainer := discovery.SelectActiveContainer(clusterContainers)
	if activeContainer == nil {
		logger.Debug("Active cluster container not found, skipping Weka client event emit")
		return
	}

	count := c.GetUpgradedCount()
	key := fmt.Sprintf("upgrade-%s-%d", c.wekaClient.Spec.Image, count)
	if !c.ThrottlingMap.ShouldRun(key, &throttling.ThrottlingSettings{
		Interval:                    10 * time.Minute,
		EnsureStepSuccess:           true,
		DisableRandomPreSetInterval: true,
	}) {
		return
	}
	c.ThrottlingMap.SetNow(key)
	logger.SetValues("image", c.wekaClient.Spec.Image, "client", count)

	msg := fmt.Sprintf("Upgrading clients progress: %d:%d", count, len(c.containers))
	wekaService := services.NewWekaService(c.ExecService, activeContainer)
	err = wekaService.EmitCustomEvent(ctx, msg, utils.GetKubernetesVersion(c.Manager))
	if err != nil {
		logger.Warn("Failed to emit custom event", "event", msg)
	}
}

func (c *clientReconcilerLoop) RecordEventThrottled(eventtype, reason, action, message string, interval time.Duration) error {
	if !c.ThrottlingMap.ShouldRun(eventtype+reason, &throttling.ThrottlingSettings{
		Interval:                    interval,
		DisableRandomPreSetInterval: true,
	}) {
		return nil
	}
	return c.RecordEvent(&eventtype, reason, action, message)
}

func (c *clientReconcilerLoop) ValidateClientVersionCompatibility(ctx context.Context) error {
	logger := instrumentation.CurrentSpanLogger(ctx)

	if c.targetCluster == nil {
		return nil
	}

	clientVersion := utils.GetSoftwareVersion(c.wekaClient.Spec.Image)
	clusterVersion := utils.GetSoftwareVersion(c.targetCluster.Status.LastAppliedImage)
	if clientVersion == "" || clusterVersion == "" {
		return nil
	}

	if utils.CompareVersions(clientVersion, clusterVersion) > 0 {
		msg := fmt.Sprintf("client image version %s is higher than target cluster version %s — refusing to create or upgrade client containers", clientVersion, clusterVersion)
		logger.Error(nil, "Client image version is higher than target cluster version, refusing to proceed",
			"targetCluster", c.targetCluster.Name,
			"clientVersion", clientVersion,
			"clusterVersion", clusterVersion,
		)

		_ = c.RecordEventThrottled(v1.EventTypeWarning, "ClientVersionMismatch", consts.ActionValidateClientVersion, msg, 30*time.Second) //nolint:errcheck // error is intentionally ignored

		return lifecycle.NewWaitErrorWithDuration(errors.New(msg), 30*time.Second)
	}

	return nil
}

func (c *clientReconcilerLoop) handleImagePrePull(ctx context.Context) error {
	ctx, logger := instrumentation.CreateLogSpan(ctx, "handleImagePrePull")
	defer logger.End()

	wekaClient := c.wekaClient

	// Check if pre-pull needed
	if !c.needsPrePullForClient() {
		logger.Info("Pre-pull already completed for client, skipping",
			"targetImage", wekaClient.Spec.Image,
		)
		return nil
	}

	logger.Info("Starting image pre-pull before upgrade",
		"targetImage", wekaClient.Spec.Image,
	)

	// This list is both the node filter (GetTargetNodes) and the pre-pull pod's own tolerations, so a
	// cordon toleration left in it from the client spec would pull cordoned nodes in with the policy off.
	// The policy's tolerations go first: Kubernetes applies the first toleration matching a NoExecute taint,
	// so a finite tolerationSeconds from the client spec must not win over the policy's operator: Exists.
	tolerations := append(resources.ClientTolerations(services.GetSettings(ctx).Scheduling),
		resources.WithoutCordonTolerations(
			util.ExpandTolerations([]v1.Toleration{}, wekaClient.Spec.Tolerations, wekaClient.Spec.RawTolerations),
		)...)

	payload := &operations.PrePullImagePayload{
		TargetImage:     wekaClient.Spec.Image,
		NodeSelector:    wekaClient.Spec.NodeSelector,
		Tolerations:     tolerations,
		ImagePullSecret: wekaClient.Spec.ImagePullSecret,
		OwnerKind:       wekaClient.Kind,
		OwnerMeta:       wekaClient,
		Role:            "client",
	}
	// Create and execute the pre-pull operation
	prePullOp := operations.NewPrePullImageOperation(c.Manager, payload)
	err := operations.ExecuteOperation(ctx, prePullOp)
	if err != nil {
		return errors.Wrap(err, "failed to pre-pull image before upgrade")
	}

	logger.Info("Image pre-pull operation completed", "result", prePullOp.GetJsonResult())

	// Set annotation
	err = c.setPrePullAnnotationForClient(ctx)
	if err != nil {
		logger.Error(err, "Failed to set pre-pull annotation, will retry pre-pull on next reconciliation")
		// Don't return error - pre-pull succeeded
	}

	return nil
}

func (c *clientReconcilerLoop) HandleUpgrade(ctx context.Context) error {
	ctx, logger := instrumentation.CreateLogSpan(ctx, "HandleUpgrade")
	defer logger.End()

	uController := upgrade.NewUpgradeController(c.Client, c.containers, c.wekaClient.Spec.Image)
	if uController.AreUpgraded() {
		// Clear pre-pull annotation after successful upgrade
		err := c.clearPrePullAnnotationForClient(ctx)
		if err != nil {
			logger.Warn("Failed to clear pre-pull annotation", "error", err)
		}
		return nil
	}

	if config.Config.Upgrade.ImagePrePullEnabled {
		err := c.handleImagePrePull(ctx)
		if err != nil {
			return err
		}
	}

	if c.targetCluster != nil {
		c.emitClientUpgradeCustomEvent(ctx)
	}

	// If client has a target cluster reference, wait for backend upgrade to complete first
	if c.targetCluster != nil && c.targetCluster.Spec.Image != c.targetCluster.Status.LastAppliedImage {
		logger.Info("Target cluster upgrade is in progress, deferring client upgrade",
			"targetCluster", c.targetCluster.Name,
			"clusterSpecImage", c.targetCluster.Spec.Image,
			"clusterAppliedImage", c.targetCluster.Status.LastAppliedImage,
		)
		return lifecycle.NewWaitErrorWithDuration(errors.New("waiting for target cluster upgrade to complete before upgrading client containers"), time.Second*30)
	}

	c.upgradeInProgress = true

	err := c.setStatusUpgrading(ctx)
	if err != nil {
		return err
	}

	switch c.wekaClient.Spec.UpgradePolicy.Type {
	case weka.UpgradePolicyTypeAllAtOnce:
		return uController.AllAtOnceUpgrade(ctx)
	case weka.UpgradePolicyTypeRolling:
		return uController.RollingUpgrade(ctx)
	default:
		// we are relying on container to treat self-upgrade as manual(i.e not replacing pod) by propagating mode into it
		return uController.AllAtOnceUpgrade(ctx)
	}
}

func (c *clientReconcilerLoop) updateMetrics(ctx context.Context) error {
	if c.wekaClient.Status.Stats == nil {
		c.wekaClient.Status.Stats = &weka.ClientMetrics{}
	}

	changed := false

	stats := c.wekaClient.Status.Stats
	desired := len(c.toleratedNodes)
	if c.wekaClient.Spec.UseNfs {
		// No containers are ever created for an NFS client.
		desired = 0
	}
	if int64(stats.Containers.Desired) != int64(desired) {
		stats.Containers.Desired = weka.IntMetric(desired)
		changed = true
	}

	if int64(stats.Containers.Created) != int64(len(c.containers)) {
		stats.Containers.Created = weka.IntMetric(len(c.containers))
		changed = true
	}

	totalActive := 0
	for _, container := range c.containers {
		if container.Status.Status == weka.Running && container.Status.ClusterContainerID != nil {
			totalActive++
		}
	}
	if int64(stats.Containers.Active) != int64(totalActive) {
		stats.Containers.Active = weka.IntMetric(totalActive)
		changed = true
	}

	if changed {
		c.wekaClient.Status.PrinterColumns.Containers = weka.StringMetric(stats.Containers.String())
		err := c.Status().Update(ctx, c.wekaClient)
		if err != nil {
			return errors.Wrap(err, "failed to update wekaClient status")
		}
	}
	return nil
}

func (c *clientReconcilerLoop) setApplicableNodes(ctx context.Context) error {
	nodes, err := c.getApplicableNodes(ctx)
	if err != nil {
		return err
	}
	c.nodes = nodes
	return nil
}

func (c *clientReconcilerLoop) getClientCores() int {
	numCores := c.wekaClient.Spec.CoresNumber
	if numCores == 0 {
		numCores = 1
	}
	return numCores
}

func (c *clientReconcilerLoop) getClientHugePages() int {
	if c.wekaClient.Spec.HugePages != 0 {
		return c.wekaClient.Spec.HugePages
	}
	dpdkBaseMemoryMb := 64
	if c.wekaClient.Spec.GetOverrides().DpdkBaseMemoryMb != 0 {
		dpdkBaseMemoryMb = c.wekaClient.Spec.GetOverrides().DpdkBaseMemoryMb
	}
	return c.getClientCores() * (1500 + dpdkBaseMemoryMb)
}

func (c *clientReconcilerLoop) getHugepagesOffset() int {
	baseOffset := 200 // back compat mode/unspecified default
	if c.wekaClient.Spec.HugePagesOffset != nil {
		baseOffset = *c.wekaClient.Spec.HugePagesOffset
	}

	// Add DPDK base memory offset
	dpdkBaseMemoryMb := 64
	if c.wekaClient.Spec.GetOverrides().DpdkBaseMemoryMb != 0 {
		dpdkBaseMemoryMb = c.wekaClient.Spec.GetOverrides().DpdkBaseMemoryMb
	}
	dpdkTotalMemory := dpdkBaseMemoryMb * c.getClientCores()

	return baseOffset + dpdkTotalMemory
}

func (c *clientReconcilerLoop) setStatusRunning(ctx context.Context) error {
	return c.updateStatusIfNotEquals(ctx, weka.WekaClientStatusRunning)
}

func (c *clientReconcilerLoop) setStatusUpgrading(ctx context.Context) error {
	return c.updateStatusIfNotEquals(ctx, weka.WekaClientStatusUpgrading)
}

func (c *clientReconcilerLoop) updateStatusIfNotEquals(ctx context.Context, newStatus weka.WekaClientStatusEnum) error {
	if c.wekaClient.Status.Status != newStatus {
		c.wekaClient.Status.Status = newStatus
		err := c.Status().Update(ctx, c.wekaClient)
		if err != nil {
			return errors.Wrap(err, "failed to update wekaClient status")
		}
	}
	return nil
}

func isPortRangeEqual(a, b weka.PortRange) bool {
	return a.BasePort == b.BasePort && a.PortRange == b.PortRange
}

// getDefaultedPortRange applies default portRange logic if any of port or agentPort is 0 (dynamic port allocation).
// Returns a default portRange with BasePort set to defaultPortRangeBase.
func getDefaultedPortRange(port, agentPort int, portRange *weka.PortRange) *weka.PortRange {
	if port == 0 || agentPort == 0 {
		if portRange == nil {
			return &weka.PortRange{
				BasePort: defaultPortRangeBase,
			}
		}
	}
	return portRange
}

// getDefaultedWekaSecretRef applies default WekaSecretRef logic if empty.
// Returns the target cluster's secret name if WekaSecretRef is empty and TargetCluster.Name is set.
func getDefaultedWekaSecretRef(wekaSecretRef, targetClusterName string) string {
	// if the user didn't set a secret ref, we need to set it to the target cluster's secret ref
	// this is needed for the client to be able to connect to the target cluster
	if wekaSecretRef == "" && targetClusterName != "" {
		return weka.GetClientSecretName(targetClusterName)
	}
	return wekaSecretRef
}

type UpdatableClientSpec struct {
	DriversDistService string
	DriversBuildId     *string
	ImagePullSecret    string
	WekaSecretRef      string
	AdditionalMemory   int
	UpgradePolicy      weka.UpgradePolicy
	AllowHotUpgrade    bool
	DriversLoaderImage string
	Port               int
	AgentPort          int
	PortRange          *weka.PortRange
	CoresNumber        int
	ExtraCores         int
	Numa               *weka.WekaNuma
	Tolerations        []string
	RawTolerations     []v1.Toleration
	Labels             *util2.HashableMap
	Annotations        *util2.HashableMap
	// NodeSelector is propagated to client containers for container-level node selector
	// mismatch validation. Not used for scheduling (clients use NodeAffinity).
	NodeSelector *util2.HashableMap
	// WekaHomeCacertSecret is the resolved wekaHome cacertSecret (see GetWekaHomeClientCacertSecret),
	// carried here so a change is visible in specHash and reaches already-running containers, not
	// only ones created afterwards.
	WekaHomeCacertSecret    string
	AutoRemoveTimeout       metav1.Duration
	ForceDrain              bool
	SkipActiveMountsCheck   bool
	UmountOnHost            bool
	PvcConfig               *weka.PVCConfig
	TracesConfiguration     *weka.TracesConfiguration
	CpuPolicy               weka.CpuPolicy
	Network                 weka.Network
	Ipv6                    bool
	DropAffinityConstraints bool
	DpdkBaseMemoryMb        int
	Resources               *weka.PodResourcesSpec
	// ResourcesDigest carries Resources as text. HashStruct gob-encodes this struct and
	// resource.Quantity keeps its value in unexported fields, so without a textual form a
	// changed quantity leaves the spec hash identical and the update never fires.
	ResourcesDigest string
	// ExtraVolumes is normalized (see resources.NormalizeExtraVolumes) so an unset/null/empty
	// spec always compares equal across reconciles.
	ExtraVolumes      *runtime.RawExtension
	ExtraVolumeMounts []v1.VolumeMount
}

// podResourcesDigest renders a resources spec as text for hashing and comparison. Unset and
// all-zero collapse to the same digest, so a container created with no resources does not
// diff forever against a client carrying an empty struct.
func podResourcesDigest(r *weka.PodResourcesSpec) string {
	if r == nil {
		return ""
	}
	if r.Requests.Cpu.IsZero() && r.Requests.Memory.IsZero() && r.Requests.Hugepages2Mi.IsZero() &&
		r.Limits.Cpu.IsZero() && r.Limits.Memory.IsZero() && r.Limits.Hugepages2Mi.IsZero() {
		return ""
	}
	return strings.Join([]string{
		r.Requests.Cpu.String(), r.Requests.Memory.String(), r.Requests.Hugepages2Mi.String(),
		r.Limits.Cpu.String(), r.Limits.Memory.String(), r.Limits.Hugepages2Mi.String(),
	}, "/")
}

// normalizePodResources drops an all-zero spec to nil so "resources: {}" is indistinguishable
// from unset — both mean "use the computed sizing". Without this the two forms gob-encode
// differently and the spec hash would churn on every reconcile.
func normalizePodResources(r *weka.PodResourcesSpec) *weka.PodResourcesSpec {
	if podResourcesDigest(r) == "" {
		return nil
	}
	return r
}

func NewUpdatableClientSpec(wekaClient *weka.WekaClient, targetCluster *weka.WekaCluster) *UpdatableClientSpec {
	labels := util2.NewHashableMap(factory.BuildClientContainerLabels(wekaClient))
	spec := wekaClient.Spec
	meta := wekaClient.ObjectMeta

	whCaCert, _ := domain.GetWekaHomeClientCacertSecret(wekaClient, targetCluster)

	return &UpdatableClientSpec{
		DriversDistService:      spec.DriversDistService,
		DriversBuildId:          spec.GetOverrides().DriversBuildId,
		ImagePullSecret:         spec.ImagePullSecret,
		WekaSecretRef:           getDefaultedWekaSecretRef(spec.WekaSecretRef, spec.TargetCluster.Name),
		AdditionalMemory:        spec.AdditionalMemory,
		UpgradePolicy:           spec.UpgradePolicy,
		AllowHotUpgrade:         spec.AllowHotUpgrade,
		DriversLoaderImage:      spec.GetOverrides().DriversLoaderImage,
		Port:                    spec.Port,
		AgentPort:               spec.AgentPort,
		PortRange:               getDefaultedPortRange(spec.Port, spec.AgentPort, spec.PortRange),
		CoresNumber:             spec.CoresNumber,
		ExtraCores:              spec.ExtraCores,
		Numa:                    spec.Numa,
		Tolerations:             spec.Tolerations,
		RawTolerations:          spec.RawTolerations,
		Labels:                  labels,
		Annotations:             util2.NewHashableMap(util2.RemoveKeysStartingWithPrefix(meta.Annotations, "weka.io/prepull-")),
		NodeSelector:            util2.NewHashableMap(spec.NodeSelector),
		WekaHomeCacertSecret:    whCaCert,
		AutoRemoveTimeout:       spec.AutoRemoveTimeout,
		ForceDrain:              spec.GetOverrides().ForceDrain,
		SkipActiveMountsCheck:   spec.GetOverrides().SkipActiveMountsCheck,
		UmountOnHost:            spec.GetOverrides().UmountOnHost,
		PvcConfig:               resources.GetPvcConfig(spec.GlobalPVC),
		TracesConfiguration:     spec.TracesConfiguration,
		CpuPolicy:               spec.CpuPolicy,
		Network:                 spec.Network,
		Ipv6:                    spec.Ipv6,
		DropAffinityConstraints: spec.GetOverrides().DropAffinityConstraints,
		DpdkBaseMemoryMb:        spec.GetOverrides().DpdkBaseMemoryMb,
		Resources:               normalizePodResources(spec.Resources),
		ResourcesDigest:         podResourcesDigest(spec.Resources),
		ExtraVolumes:            resources.NormalizeExtraVolumes(spec.ExtraVolumes),
		ExtraVolumeMounts:       spec.ExtraVolumeMounts,
	}
}

func (c *clientReconcilerLoop) FetchTargetCluster(ctx context.Context) error {
	wekaCluster := &weka.WekaCluster{}
	err := c.Get(ctx, client.ObjectKey{
		Name:      c.wekaClient.Spec.TargetCluster.Name,
		Namespace: c.wekaClient.Spec.TargetCluster.Namespace,
	}, wekaCluster)
	if err != nil {
		return errors.Wrap(err, "failed to get target cluster")
	}
	c.targetCluster = wekaCluster
	return nil
}

func (c *clientReconcilerLoop) CheckCsiConfigChanged(ctx context.Context) error {
	if !services.GetSettings(ctx).Csi.InstallationEnabled {
		// if we are here, installation was switched off; tear down the shared
		// CSI node daemonset and plugin. This step only runs for managing
		// clients (gated on CondCsiDeployed), so it owns the shared resources;
		// the per-client node daemonset is torn down for every client by the
		// dedicated UndeployCsiNodeDaemonSetForClient step.
		if err := c.UndeploySharedCsiNodeDaemonSet(ctx); err != nil {
			return errors.Wrap(err, "failed to undeploy shared CSI node daemonset")
		}
		return c.UndeployCsiPlugin(ctx)
	}

	// TODO: check for csi config changes
	// ctx, logger, end := instrumentation.GetLogSpan(ctx, "")
	// defer end()
	// csiDriverName := c.getCsiDriverName()
	// if len(c.containers) > 0 && c.containers[0].Spec.TypedConfigs != nil && csiDriverName != c.containers[0].Spec.TypedConfigs.TypedClientConfigs.CSIDriverName {
	// 	logger.Info("CSI driver name changed, undeploying CSI plugin")
	// 	// cleanup with old name
	// 	return c.UndeployCsiPlugin(ctx)
	// }
	return nil
}

func (c *clientReconcilerLoop) DeployCsiPlugin(ctx context.Context) error {
	logger := instrumentation.CurrentSpanLogger(ctx)

	op, err := operations.NewDeployCsiOperation(
		c.Manager.GetClient(),
		c.wekaClient,
		c.GetCSIGroup(),
		false,
	)
	if err != nil {
		return err
	}

	err = operations.ExecuteOperation(ctx, op)
	if err != nil {
		logger.Error(err, "failed to deploy CSI plugin")
		return err
	}

	return nil
}

func (c *clientReconcilerLoop) UndeployCsiPlugin(ctx context.Context) error {
	ctx, logger := instrumentation.CreateLogSpan(ctx, "UndeployCsiPlugin")
	defer logger.End()

	logger.Info("Undeploying CSI plugin")
	op, err := operations.NewDeployCsiOperation(
		c.Manager.GetClient(),
		c.wekaClient,
		c.GetCSIGroup(),
		true,
	)
	if err != nil {
		return err
	}
	err = operations.ExecuteOperation(ctx, op)
	if err != nil {
		logger.Error(err, "failed to undeploy CSI plugin")
		return err
	}

	return nil
}

// GetCSIGroup resolves the CSI group for this client. See csi.ResolveGroup.
func (c *clientReconcilerLoop) GetCSIGroup() string {
	return csi.ResolveGroup(c.targetCluster, c.wekaClient)
}

func (c *clientReconcilerLoop) UpdateCsiController(ctx context.Context) error {
	logger := instrumentation.CurrentSpanLogger(ctx)

	deployment, err := c.getExistingCsiControllerDeployment(ctx)
	if err != nil {
		return err
	}
	if deployment == nil {
		logger.Info("CSI controller deployment not found, skipping update")
		return nil
	}

	targetDeployment, err := csi.NewCsiControllerDeployment(ctx, c.GetCSIGroup(), c.wekaClient, services.GetSettings(ctx).Csi, services.GetSettings(ctx).Scheduling)
	if err != nil {
		return err
	}

	currentHash := deployment.Spec.Template.Annotations["weka.io/csi-controller-hash"]
	targetHash := targetDeployment.Spec.Template.Annotations["weka.io/csi-controller-hash"]
	if targetHash != currentHash {
		logger.Info("CSI controller deployment spec changed, updating deployment",
			"targetHash", targetHash, "currentHash", currentHash)

		// Preserve the existing resource version and UID for proper updates
		targetDeployment.ResourceVersion = deployment.ResourceVersion
		targetDeployment.UID = deployment.UID

		operatorDeployment, err := util2.GetOperatorDeployment(ctx, c.Client)
		if err != nil {
			return errors.Wrap(err, "failed to get operator deployment")
		}

		// set owner reference to the operator deployment
		err = controllerutil.SetControllerReference(operatorDeployment, targetDeployment, c.Scheme)
		if err != nil {
			return err
		}

		spanCtx, spanLogger := instrumentation.CreateLogSpan(ctx, "doUpdateCsiController")
		defer spanLogger.End()

		return c.Update(spanCtx, targetDeployment)
	}

	logger.Debug("CSI controller deployment is up to date", "targetHash", targetHash, "csiImage", config.Config.Csi.WekafsImage)
	return nil
}

func (c *clientReconcilerLoop) CheckExistingCsiControllerOwner(ctx context.Context) error {
	logger := instrumentation.CurrentSpanLogger(ctx)

	deployment, err := c.getExistingCsiControllerDeployment(ctx)
	if err != nil {
		return err
	}
	if deployment == nil {
		logger.Info("CSI controller deployment not found, skipping owner check")
		return nil
	}

	isOwnedByDifferentClient, err := c.isOwnedByDifferentWekaClient(ctx, deployment)
	if err != nil {
		return err
	}

	c.csiDeploymentOwnedByDifferentClient = isOwnedByDifferentClient

	return nil
}

func (c *clientReconcilerLoop) getExistingCsiControllerDeployment(ctx context.Context) (*appsv1.Deployment, error) {
	ctx, logger := instrumentation.CreateLogSpan(ctx, "getExistingCsiControllerDeployment")
	defer logger.End()

	controllerDeploymentName := csi.GetCSIControllerName(c.GetCSIGroup())
	namespace, err := util2.GetPodNamespace()
	if err != nil {
		return nil, errors.Wrap(err, "failed to get pod namespace")
	}

	deployment := &appsv1.Deployment{}
	err = c.Get(ctx, client.ObjectKey{
		Name:      controllerDeploymentName,
		Namespace: namespace,
	}, deployment)
	if err != nil {
		if apierrors.IsNotFound(err) {
			logger.Info("CSI controller deployment not found")
			return nil, nil
		}
		return nil, errors.Wrap(err, "failed to get CSI controller deployment")
	}

	return deployment, nil
}

func (c *clientReconcilerLoop) isOwnedByDifferentWekaClient(ctx context.Context, deployment *appsv1.Deployment) (bool, error) {
	ctx, logger := instrumentation.CreateLogSpan(ctx, "isOwnedByDifferentWekaClient")
	defer logger.End()

	// if csi controller was deployed by different client, and this client still exists, do not interfere
	ownerWekaClientAnnotation, ok := deployment.Spec.Template.Annotations["weka.io/csi-controller-owner"]
	if ok && ownerWekaClientAnnotation != string(c.wekaClient.GetUID()) {
		logger.Debug("CSI controller deployment is owned by different WekaClient",
			"ownerWekaClient", ownerWekaClientAnnotation, "currentWekaClient", string(c.wekaClient.GetUID()))

		// check if the owner WekaClient still exists
		ownerClientName := deployment.Spec.Template.Annotations["weka.io/csi-controller-owner-name"]
		ownerClientNamespace := deployment.Spec.Template.Annotations["weka.io/csi-controller-owner-namespace"]

		// both annotations must be present, otherwise we want to proceed with update and take ownership
		if ownerClientName == "" || ownerClientNamespace == "" {
			logger.Info("Owner WekaClient annotations are missing, can take ownership of CSI controller deployment",
				"ownerWekaClient", ownerWekaClientAnnotation, "ownerClientName", ownerClientName, "ownerClientNamespace", ownerClientNamespace)

			return false, nil
		}

		ownerClient := &weka.WekaClient{}
		err := c.Get(ctx, client.ObjectKey{
			Name:      ownerClientName,
			Namespace: ownerClientNamespace,
		}, ownerClient)
		if err != nil {
			if apierrors.IsNotFound(err) {
				logger.Info("Owner WekaClient not found, can take ownership of CSI controller deployment",
					"ownerWekaClient", ownerWekaClientAnnotation, "ownerClientName", ownerClientName, "ownerClientNamespace", ownerClientNamespace)
				return false, nil
			}
			return false, errors.Wrap(err, "failed to get owner WekaClient")
		}

		// owner WekaClient still exists, do not interfere
		logger.Info("Owner WekaClient still exists, cannot take ownership of CSI controller deployment",
			"ownerWekaClient", ownerWekaClientAnnotation, "ownerClientName", ownerClientName, "ownerClientNamespace", ownerClientNamespace)
		return true, nil
	}

	logger.Debug("CSI controller deployment is not owned by different WekaClient")

	return false, nil
}

// CleanupOrphanedCsiNodeRetainLabels releases retain labels left behind on nodes this client no
// longer has a container on.
//
// Normally a container releases its own label in finalizeContainer, after its mounts have drained. A
// container that never finalizes — force-deleted, finalizer stripped by hand, restored from a backup —
// would otherwise leave the node pinned into this client's csi-node DaemonSet indefinitely.
//
// The label key is per-client, so this listing cannot see (or strip) another client's claims. It runs
// after EnsureClientsWekaContainers so that a node which has just re-gained the client selector, and is
// about to receive a container, is not mistaken for an orphan; nodes currently wanted are skipped for
// the same reason.
func (c *clientReconcilerLoop) CleanupOrphanedCsiNodeRetainLabels(ctx context.Context) error {
	ctx, logger := instrumentation.CreateLogSpan(ctx, "CleanupOrphanedCsiNodeRetainLabels")
	defer logger.End()

	retainLabel := csi.GetCsiNodeRetainLabel(c.wekaClient.Namespace, c.wekaClient.Name)

	nodes := &v1.NodeList{}
	if err := c.List(ctx, nodes, client.HasLabels{retainLabel}); err != nil {
		return errors.Wrap(err, "failed to list nodes with csi-node retain label")
	}

	// While the WekaClient itself is being deleted nothing is "still wanted", so the guard below must
	// not apply -- otherwise every node that still matches the selector would keep its claim forever,
	// which is the leak this sweep is called from finalizeClient to prevent.
	clientRetiring := c.wekaClient.IsMarkedForDeletion()

	claimed := make(map[string]struct{}, len(c.containers))
	for _, container := range c.containers {
		if nodeName := string(container.Spec.NodeAffinity); nodeName != "" {
			claimed[nodeName] = struct{}{}
		}
	}

	// Nodes are independent, so one that will not patch (conflict, transient API error) must not
	// abandon the rest of the sweep -- especially as this step is throttled to once a minute.
	var errs []error
	for i := range nodes.Items {
		node := &nodes.Items[i]
		if _, stillServing := claimed[node.Name]; stillServing {
			continue
		}
		if !clientRetiring {
			if _, stillWanted := c.toleratedNodes[node.Name]; stillWanted {
				continue
			}
		}

		logger.Info("Releasing orphaned csi-node retain label", "node", node.Name, "label", retainLabel)

		base := node.DeepCopy()
		delete(node.Labels, retainLabel)
		if err := c.Patch(ctx, node, client.MergeFrom(base)); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			errs = append(errs, errors.Wrapf(err, "node %s", node.Name))
		}
	}

	if len(errs) > 0 {
		return errors.Wrap(stderrors.Join(errs...), "failed to release orphaned csi-node retain labels")
	}

	return nil
}

func (c *clientReconcilerLoop) DeployCsiNodeDaemonSetForClient(ctx context.Context) error {
	ctx, logger := instrumentation.CreateLogSpan(ctx, "DeployCsiNodeDaemonSetForClient")
	defer logger.End()

	existing, err := c.getExistingCsiNodeDaemonSet(ctx)
	if err != nil {
		return err
	}
	if existing != nil {
		return nil
	}

	daemonSetSpec, err := csi.NewCsiNodeDaemonSet(ctx, c.GetCSIGroup(), c.wekaClient, c.wekaClient.Name, c.wekaClient.Namespace, c.nodes, services.GetSettings(ctx).Csi)
	if err != nil {
		return err
	}

	operatorDeployment, err := util2.GetOperatorDeployment(ctx, c.Client)
	if err != nil {
		return errors.Wrap(err, "failed to get operator deployment")
	}

	err = controllerutil.SetControllerReference(operatorDeployment, daemonSetSpec, c.Scheme)
	if err != nil {
		return err
	}

	err = c.Create(ctx, daemonSetSpec)
	if err != nil {
		if apierrors.IsAlreadyExists(err) {
			logger.Debug("Per-client CSI node daemonset already exists, skipping creation", "client", c.wekaClient.Name)
			return nil
		}
		return fmt.Errorf("failed to create CSI node daemonset for client %s: %w", c.wekaClient.Name, err)
	}
	logger.Info("Created per-client CSI node daemonset successfully", "client", c.wekaClient.Name)
	return nil
}

func (c *clientReconcilerLoop) UndeployCsiNodeDaemonSetForClient(ctx context.Context) error {
	ctx, logger := instrumentation.CreateLogSpan(ctx, "UndeployCsiNodeDaemonSetForClient")
	defer logger.End()

	nodeDaemonSetName := csi.GetCSINodeDaemonSetNameForClient(c.GetCSIGroup(), c.wekaClient.Name, c.wekaClient.Namespace)
	namespace, err := util2.GetPodNamespace()
	if err != nil {
		return errors.Wrap(err, "failed to get pod namespace")
	}

	if err := c.Delete(ctx, &appsv1.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      nodeDaemonSetName,
			Namespace: namespace,
		},
	}); err != nil {
		if !apierrors.IsNotFound(err) {
			return fmt.Errorf("failed to delete CSI node daemonset %s: %w", nodeDaemonSetName, err)
		}
		return nil
	}
	logger.Info("Deleted per-client CSI node daemonset", "name", nodeDaemonSetName)
	return nil
}

func (c *clientReconcilerLoop) UndeploySharedCsiNodeDaemonSet(ctx context.Context) error {
	ctx, logger := instrumentation.CreateLogSpan(ctx, "UndeploySharedCsiNodeDaemonSet")
	defer logger.End()

	sharedDaemonSetName := csi.GetCSINodeDaemonSetName(c.GetCSIGroup())
	namespace, err := util2.GetPodNamespace()
	if err != nil {
		return errors.Wrap(err, "failed to get pod namespace")
	}

	if err := c.Delete(ctx, &appsv1.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      sharedDaemonSetName,
			Namespace: namespace,
		},
	}); err != nil {
		if !apierrors.IsNotFound(err) {
			return fmt.Errorf("failed to delete shared CSI node daemonset %s: %w", sharedDaemonSetName, err)
		}
		return nil
	}
	logger.Info("Deleted shared CSI node daemonset", "name", sharedDaemonSetName)
	return nil
}

func (c *clientReconcilerLoop) UpdateCsiNodeDaemonSet(ctx context.Context) error {
	logger := instrumentation.CurrentSpanLogger(ctx)

	daemonSet, err := c.getExistingCsiNodeDaemonSet(ctx)
	if err != nil {
		return err
	}
	if daemonSet == nil {
		logger.Info("CSI node daemonset not found, skipping update")
		return nil
	}

	targetDaemonSet, err := csi.NewCsiNodeDaemonSet(ctx, c.GetCSIGroup(), c.wekaClient, c.wekaClient.Name, c.wekaClient.Namespace, c.nodes, services.GetSettings(ctx).Csi)
	if err != nil {
		return err
	}

	currentHash := daemonSet.Spec.Template.Annotations["weka.io/csi-node-hash"]
	targetHash := targetDaemonSet.Spec.Template.Annotations["weka.io/csi-node-hash"]
	if targetHash != currentHash {
		logger.Info("CSI node daemonset spec changed, updating daemonset",
			"targetHash", targetHash, "currentHash", currentHash)

		// Preserve the existing resource version and UID for proper updates
		targetDaemonSet.ResourceVersion = daemonSet.ResourceVersion
		targetDaemonSet.UID = daemonSet.UID

		operatorDeployment, err := util2.GetOperatorDeployment(ctx, c.Client)
		if err != nil {
			return errors.Wrap(err, "failed to get operator deployment")
		}

		// set owner reference to the operator deployment
		err = controllerutil.SetControllerReference(operatorDeployment, targetDaemonSet, c.Scheme)
		if err != nil {
			return err
		}

		spanCtx, spanLogger := instrumentation.CreateLogSpan(ctx, "doUpdateCsiNodeDaemonSet")
		defer spanLogger.End()

		return c.Update(spanCtx, targetDaemonSet)
	}

	logger.Debug("CSI node daemonset is up to date", "targetHash", targetHash, "csiImage", config.Config.Csi.WekafsImage)
	return nil
}

func (c *clientReconcilerLoop) getExistingCsiNodeDaemonSet(ctx context.Context) (*appsv1.DaemonSet, error) {
	ctx, logger := instrumentation.CreateLogSpan(ctx, "getExistingCsiNodeDaemonSet")
	defer logger.End()

	nodeDaemonSetName := csi.GetCSINodeDaemonSetNameForClient(c.GetCSIGroup(), c.wekaClient.Name, c.wekaClient.Namespace)
	namespace, err := util2.GetPodNamespace()
	if err != nil {
		return nil, errors.Wrap(err, "failed to get pod namespace")
	}

	daemonSet := &appsv1.DaemonSet{}
	err = c.Get(ctx, client.ObjectKey{
		Name:      nodeDaemonSetName,
		Namespace: namespace,
	}, daemonSet)
	if err != nil {
		if apierrors.IsNotFound(err) {
			logger.Info("CSI node daemonset not found")
			return nil, nil
		}
		return nil, errors.Wrap(err, "failed to get CSI node daemonset")
	}

	return daemonSet, nil
}

// needsPrePullForClient checks if pre-pull is needed
func (c *clientReconcilerLoop) needsPrePullForClient() bool {
	wekaClient := c.wekaClient

	annotations := wekaClient.GetAnnotations()
	if annotations == nil {
		return true
	}

	prePulledImage, exists := annotations[AnnotationPrePullClient]
	if !exists {
		return true
	}

	return prePulledImage != wekaClient.Spec.Image
}

// setPrePullAnnotationForClient sets annotation after successful pre-pull
func (c *clientReconcilerLoop) setPrePullAnnotationForClient(ctx context.Context) error {
	// Get fresh copy
	wekaClient := &weka.WekaClient{}
	err := c.Get(ctx, client.ObjectKey{
		Namespace: c.wekaClient.Namespace,
		Name:      c.wekaClient.Name,
	}, wekaClient)
	if err != nil {
		return errors.Wrap(err, "failed to get client")
	}

	patch := client.MergeFrom(wekaClient.DeepCopy())

	if wekaClient.Annotations == nil {
		wekaClient.Annotations = make(map[string]string)
	}
	wekaClient.Annotations[AnnotationPrePullClient] = wekaClient.Spec.Image

	return c.Patch(ctx, wekaClient, patch)
}

// clearPrePullAnnotationForClient removes annotation after successful upgrade
func (c *clientReconcilerLoop) clearPrePullAnnotationForClient(ctx context.Context) error {
	// Check local object first to avoid unnecessary API calls
	if c.wekaClient.Annotations == nil {
		return nil
	}
	if _, exists := c.wekaClient.Annotations[AnnotationPrePullClient]; !exists {
		return nil
	}

	// Annotation exists locally, fetch fresh copy to clear it
	wekaClient := &weka.WekaClient{}
	err := c.Get(ctx, client.ObjectKey{
		Namespace: c.wekaClient.Namespace,
		Name:      c.wekaClient.Name,
	}, wekaClient)
	if err != nil {
		return errors.Wrap(err, "failed to get client")
	}

	// Double-check annotation still exists (might have been cleared by another reconciliation)
	if wekaClient.Annotations == nil || wekaClient.Annotations[AnnotationPrePullClient] == "" {
		return nil
	}

	patch := client.MergeFrom(wekaClient.DeepCopy())
	delete(wekaClient.Annotations, AnnotationPrePullClient)

	return c.Patch(ctx, wekaClient, patch)
}
