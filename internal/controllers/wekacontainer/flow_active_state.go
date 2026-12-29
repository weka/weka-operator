package wekacontainer

import (
	"context"
	"fmt"
	"time"

	"github.com/pkg/errors"
	"github.com/weka/go-steps-engine/lifecycle"
	"github.com/weka/go-steps-engine/throttling"
	"github.com/weka/go-weka-observability/instrumentation"
	weka "github.com/weka/weka-operator/pkg/weka-k8s-api/api/v1alpha1"
	"github.com/weka/weka-operator/pkg/weka-k8s-api/api/v1alpha1/condition"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	k8sTypes "k8s.io/apimachinery/pkg/types"

	"github.com/weka/weka-operator/internal/config"
	"github.com/weka/weka-operator/internal/consts"
	"github.com/weka/weka-operator/internal/controllers/resources"
	"github.com/weka/weka-operator/internal/services"
	"github.com/weka/weka-operator/pkg/util/podexec"
)

// ActiveStateFlow returns the steps for a container in the active state
func ActiveStateFlow(r *containerReconcilerLoop) []lifecycle.Step {
	// First part of the flow
	steps := []lifecycle.Step{
		&lifecycle.SimpleStep{
			// TODO: check if this is still needed
			Run: r.migrateEnsurePorts,
			Predicates: lifecycle.Predicates{
				func() bool {
					return len(r.container.Spec.ExposePorts) != 0
				},
			},
		},
		// put self in state "deleting" if container is marked for deletion
		&lifecycle.SimpleStep{
			Run: r.ensureStateDeleting,
			Predicates: lifecycle.Predicates{
				r.container.IsMarkedForDeletion,
				lifecycle.IsNotFunc(r.container.IsDeletingState),
				lifecycle.IsNotFunc(r.container.IsDestroyingState),
			},
		},
		&lifecycle.SimpleStep{
			Run: r.GetNode,
		},
		&lifecycle.SimpleStep{
			Name: "ReconcileAwsTerminationLifecycle",
			Run:  r.reconcileAwsTerminationLifecycle,
			Predicates: lifecycle.Predicates{
				r.NodeIsAwsProvider,
			},
			ContinueOnError: true,
		},
		&lifecycle.SimpleStep{
			Run: r.GetWekaClient,
			Predicates: lifecycle.Predicates{
				r.WekaContainerManagesCsi,
			},
		},
		&lifecycle.SimpleStep{
			Run: r.FetchTargetCluster,
			Predicates: lifecycle.Predicates{
				func() bool {
					return r.wekaClient != nil && r.wekaClient.Spec.TargetCluster.Name != ""
				},
				r.CsiEnabled,
			},
		},
		&lifecycle.SimpleStep{
			Run: r.refreshPod,
		},
		r.syncDrainingStep(),
	}

	metricsSteps := MetricsSteps(r)

	csiSteps := CsiSteps(r)

	// Second part of the flow
	steps2 := []lifecycle.Step{
		&lifecycle.SimpleStep{
			Run: r.initState,
		},
		&lifecycle.SimpleStep{
			Run: r.deleteIfNoNode,
		},
		// Before any mismatch check below can hold or retire this container: claim the node for the
		// csi-node plugin. Asserting it here, ahead of the checks, means the claim is already in place
		// whenever a user removes the client-selector label — the DaemonSet controller reacts to that
		// within milliseconds, far quicker than we could respond to it.
		&lifecycle.SimpleStep{
			Name: "ManageCsiNodeRetainLabel",
			Run:  r.ManageCsiNodeRetainLabel,
			Predicates: lifecycle.Predicates{
				r.WekaContainerManagesCsi,
				r.NodeIsSet,
			},
			ContinueOnError: true,
		},
		&lifecycle.SimpleStep{
			Run: r.deleteIfTolerationsMismatch,
			Predicates: lifecycle.Predicates{
				lifecycle.IsNotFunc(r.NodeNotSet),
				lifecycle.BoolValue(config.Config.CleanupContainersOnTolerationsMismatch),
			},
		},
		&lifecycle.SimpleStep{
			Run: r.deleteIfNodeSelectorMismatch,
			Predicates: lifecycle.Predicates{
				lifecycle.IsNotFunc(r.NodeNotSet),
				func() bool {
					// Backends and clients are subject to container-level node selector mismatch cleanup.
					// Both have NodeSelector propagated from their parent (WekaCluster/WekaClient).
					//
					// Note: Clients use NodeAffinity for scheduling (specific node name), but NodeSelector
					// is still propagated for validation purposes. Empty NodeSelector matches all nodes,
					// so containers created before NodeSelector propagation was added won't be affected.
					//
					// Aux containers (envoy, telemetry, drivers, operations) are NOT cleaned up
					// on node selector mismatch - they follow their parent containers.
					if r.container.IsBackend() {
						return config.Config.CleanupBackendsOnNodeSelectorMismatch
					}
					if r.container.IsClientContainer() {
						return config.Config.CleanupClientsOnNodeSelectorMismatch
					}
					return false
				},
			},
		},
		&lifecycle.SimpleStep{
			Run: r.ensureFinalizer,
		},
		&lifecycle.SimpleStep{
			Run: r.ensureBootConfigMapInTargetNamespace,
		},
		&lifecycle.SimpleStep{
			Run: r.updatePodMetadataOnChange,
			Predicates: lifecycle.Predicates{
				lifecycle.IsNotFunc(r.PodNotSet),
				r.podMetadataChanged,
			},
		},
		&lifecycle.SimpleStep{
			Run: r.updatePodTolerationsOnChange,
			Predicates: lifecycle.Predicates{
				lifecycle.IsNotFunc(r.PodNotSet),
			},
		},
		&lifecycle.SimpleStep{
			// in case pod gracefully went down, we dont want to deactivate, and we will drop timestamp once pod comes back
			Run: r.dropStopAttemptRecord,
			Predicates: lifecycle.Predicates{
				lifecycle.IsNotFunc(r.PodNotSet),
				func() bool {
					return r.container.IsDriveContainer() || r.container.IsComputeContainer()
				},
				func() bool {
					return r.pod.DeletionTimestamp == nil
				},
			},
		},
		&lifecycle.SimpleStep{
			// A pod that has exited (terminal phase) no longer needs the do-not-force-delete
			// finalizer; strip it and reap the dead object so a fresh pod is recreated
			Name: "ReapExitedPod",
			Run:  r.reapExitedPod,
			// No node check on purpose: a pod deleted before scheduling is Failed with no node, and
			// skipping it wedges it in Terminating forever.
			Predicates: lifecycle.Predicates{
				lifecycle.IsNotFunc(r.PodNotSet),
				r.shouldReapExitedPod,
			},
		},
		&lifecycle.SimpleStep{
			Name: "DeletePodOnDrain",
			Run:  r.deletePodOnDrain,
			Predicates: lifecycle.Predicates{
				r.isDraining,
				lifecycle.IsNotFunc(r.PodNotSet),
				r.podNotTerminating,
			},
		},
		&lifecycle.SimpleStep{
			Run: r.handlePodTermination,
			Predicates: lifecycle.Predicates{
				lifecycle.IsNotFunc(r.PodNotSet),
				func() bool {
					return r.pod.DeletionTimestamp != nil
				},
			},
		},
		&lifecycle.SimpleStep{
			Run: r.deleteEnvoyIfNoS3Neighbor,
			Predicates: lifecycle.Predicates{
				r.container.IsOffPathSidecar,
				r.HasNodeAffinity, // sidecars get affinity only once their pod is scheduled; until then the neighbor lookup would read as "no neighbor"
			},
		},
		&lifecycle.SimpleStep{
			Run: r.handleTelemetryComputeNeighbor,
			Predicates: lifecycle.Predicates{
				r.container.IsTelemetry,
			},
		},
		&lifecycle.SimpleStep{
			// ends the pass, so nothing below recreates the pod; the cleanup of sidecars without a neighbor stays above
			Name: "HoldDrained",
			Run:  r.holdDrained,
			Predicates: lifecycle.Predicates{
				r.isDraining,
				r.PodNotSet,
			},
			FinishOnSuccess: true,
		},
		&lifecycle.SimpleStep{
			// let drivers being re-built if node with drivers container is not found
			Run: r.clearStatusOnNodeNotFound,
			Predicates: lifecycle.Predicates{
				r.container.IsDriversContainer,
				// only clear status if we have node affinity set in status, but not in spec
				func() bool {
					return r.container.Spec.NodeAffinity == "" && r.container.Status.NodeAffinity != ""
				},
				r.NodeNotSet,
			},
		},
		&lifecycle.SimpleStep{
			Run: r.uploadedDriversPeriodicCheck,
			Predicates: lifecycle.Predicates{
				r.container.IsOneOff,
				r.ResultsAreProcessed,
				r.container.IsDriversBuilder,
			},
			Throttling: &throttling.ThrottlingSettings{
				Interval:          config.Consts.CheckDriversInterval,
				EnsureStepSuccess: true,
			},
		},
		&lifecycle.SimpleStep{
			Run: r.cleanupFinishedOneOff,
			Predicates: lifecycle.Predicates{
				r.container.IsOneOff,
				r.ResultsAreProcessed,
			},
			FinishOnSuccess: true,
		},
		&lifecycle.SimpleStep{
			State: &lifecycle.State{
				Name:   condition.CondContainerImageUpdated,
				Reason: "ImageUpdate",
			},
			Run: r.handleImageMismatch,
			Predicates: lifecycle.Predicates{
				lifecycle.IsNotFunc(r.PodNotSet),
				lifecycle.IsNotFunc(r.isDraining), // a draining ssdproxy may still serve drives, its pod would not be recreated
			},
			SkipStepStateCheck: true,
		},
		&lifecycle.SimpleStep{
			Run: r.checkPodOutdated,
			Predicates: lifecycle.Predicates{
				lifecycle.IsNotFunc(r.PodNotSet),
				r.podNotTerminating,
				r.HasNodeAffinity,
				r.detectsPodOutdated,
			},
			Throttling: &throttling.ThrottlingSettings{
				Interval:          config.Consts.PodOutdatedCheckInterval,
				EnsureStepSuccess: true,
			},
			ContinueOnError: true,
		},
		&lifecycle.SimpleStep{
			Run: r.rotateOutdatedPod,
			Predicates: lifecycle.Predicates{
				lifecycle.IsNotFunc(r.PodNotSet),
				r.podNotTerminating,
				lifecycle.IsNotFunc(r.IsNotAlignedImage),
				r.podRotationApproved,
			},
		},
		&lifecycle.SimpleStep{
			Name:   "EnsureDrivers",
			Run:    r.EnsureDrivers,
			OnFail: r.recordDriversLoaderWait,
			Predicates: lifecycle.Predicates{
				r.container.RequiresDrivers,
				lifecycle.IsNotFunc(r.container.IsMarkedForDeletion),
				r.HasNodeAffinity, // if we dont have node set yet we can't load drivers, but we do want to load before creating pod if we have affinity
			},
		},
		&lifecycle.SimpleStep{
			Run: r.AllocateNICs,
			Predicates: lifecycle.Predicates{
				r.ShouldAllocateNICs,
			},
		},
		&lifecycle.SimpleStep{
			Run: r.validateNetworkConfig,
			Predicates: lifecycle.Predicates{
				r.PodNotSet,
			},
		},
		&lifecycle.SimpleStep{
			State: &lifecycle.State{
				Name: condition.CondContainerMigratedOutFromPVC,
			},
			Run: r.MigratePVC,
			Predicates: lifecycle.Predicates{
				r.PodNotSet,
				func() bool {
					return r.container.Spec.PVC != nil && r.container.Spec.GetOverrides().MigrateOutFromPvc
				},
			},
		},
		&lifecycle.SimpleStep{
			Name: "ReportNodeUnschedulable",
			Run: func(ctx context.Context) error {
				msg := fmt.Sprintf("node %s is unschedulable", r.node.Name)

				return r.RecordEventThrottled(v1.EventTypeWarning, "NodeUnschedulable", consts.ActionScheduleContainers, msg, time.Minute)
			},
			Predicates: lifecycle.Predicates{
				func() bool {
					return NodeIsUnschedulable(r.node) && !resources.ToleratesCordon(r.container, r.scheduling)
				},
			},
			ContinueOnError: true,
		},
		// Ensure SSD proxy container exists before setting proxy UID (for drive sharing)
		&lifecycle.SimpleStep{
			Run: r.ensureProxyContainer,
			Predicates: lifecycle.Predicates{
				r.container.IsDriveContainer,
				r.container.UsesDriveSharing,
				r.HasNodeAffinity,
			},
		},
		// Wait for the SSD proxy container to be up (Running + READY) before scheduling the drive pod
		&lifecycle.SimpleStep{
			Run: r.waitForProxyReady,
			Predicates: lifecycle.Predicates{
				r.container.IsDriveContainer,
				r.container.UsesDriveSharing,
				r.HasNodeAffinity,
			},
		},
		// Ensure the DRA DeviceClass and this container's ResourceClaim exist before the pod
		// references them, when NUMA confinement uses the "dra" method. Gated on PodNotSet like
		// ensurePod itself below: this is pod-creation-time wiring, not a steady-state
		// reconciliation concern once the pod exists — a live pod already has its claim reserved,
		// and the recreate-on-drift path in ensureNumaResourceClaimForCPUCount is deliberately
		// conservative about touching a claim that's still in use (see its ReservedFor check).
		&lifecycle.SimpleStep{
			Run: r.ensureNumaDraClaim,
			Predicates: lifecycle.Predicates{
				r.needsNumaDraClaim,
				r.PodNotSet,
			},
		},
		// Recover NVMe devices orphaned by a hard-killed proxy before (re)creating its pod. Runs
		// before every pod (re)creation; retries of a pending creation reuse the result. In-place
		// restarts inside an existing pod don't trigger it, since the weka agent replays the
		// cleanup scripts there.
		&lifecycle.SimpleStep{
			Run: r.runKernelizeBeforeProxyPod,
			Predicates: lifecycle.Predicates{
				r.container.IsSSDProxyContainer,
				r.PodNotSet,
				r.HasNodeAffinity,
				lifecycle.IsNotFunc(r.container.IsMarkedForDeletion),
			},
		},
		// Before ensurePod: a container whose pod cannot be created never gets past it.
		&lifecycle.SimpleStep{
			Run: r.deleteStuckAdhocContainer,
			Predicates: lifecycle.Predicates{
				r.container.IsAdhocOpContainer,
				r.adhocStuckTimeoutElapsed,
			},
			FinishOnSuccess: true,
		},
		&lifecycle.SimpleStep{
			Run: r.ensureSsdProxyVersionLabel,
			Predicates: lifecycle.Predicates{
				r.container.IsSSDProxyContainer,
				r.NodeIsSet,
				lifecycle.IsNotFunc(r.container.IsMarkedForDeletion),
			},
			ContinueOnError: true,
		},
		&lifecycle.SimpleStep{
			Name: "EnsurePod",
			Run:  r.ensurePod,
			Predicates: lifecycle.Predicates{
				r.PodNotSet,
			},
			OnFail: r.setPodCreationFailureStatus,
		},
		&lifecycle.SimpleStep{
			Run: r.finalizeKernelizeAfterProxyPod,
			Predicates: lifecycle.Predicates{
				r.container.IsSSDProxyContainer,
				lifecycle.IsNotFunc(r.PodNotSet),
				r.HasNodeAffinity,
			},
			ContinueOnError: true,
		},
		&lifecycle.SimpleStep{
			Run: r.handleOversizedDrivePod,
			Predicates: lifecycle.Predicates{
				r.container.IsDriveContainer,
				lifecycle.IsNotFunc(r.container.UsesDriveSharing),
				r.PodIsSet,
			},
		},
		&lifecycle.SimpleStep{
			Run: r.deletePodIfUnschedulable,
			Predicates: lifecycle.Predicates{
				func() bool {
					// do not delete pod if node affinity is set on wekacontainer's spec
					return r.pod.Status.Phase == v1.PodPending && r.container.Spec.NodeAffinity == ""
				},
			},
		},
		&lifecycle.SimpleStep{
			Run: r.reportAdhocPodNotProgressing,
			Predicates: lifecycle.Predicates{
				r.container.IsAdhocOpContainer,
				r.PodIsSet,
				r.adhocPodNotProgressing,
			},
		},
		&lifecycle.SimpleStep{
			Run: r.deletePodWithOutdatedPreRunScript,
			Predicates: lifecycle.Predicates{
				r.PodIsSet,
				r.podNotTerminating,
				r.NodeIsReadyOrUnset,
				r.preRunScriptOutdatedWhileCrashLooping,
				lifecycle.IsNotFunc(r.container.IsMarkedForDeletion),
			},
		},
		&lifecycle.SimpleStep{
			Run: r.checkPodUnhealthy,
			Predicates: lifecycle.Predicates{
				func() bool {
					return r.container.Status.Status != weka.Unhealthy
				},
			},
		},
		&lifecycle.SimpleStep{
			Run: r.ensurePodNotRunningState,
			Predicates: lifecycle.Predicates{
				r.PodNotRunning,
				func() bool { return r.pod.DeletionTimestamp == nil },
			},
		},
		&lifecycle.SimpleStep{
			Run:   r.enforceNodeAffinity,
			State: &lifecycle.State{Name: condition.CondContainerAffinitySet},
			Predicates: lifecycle.Predicates{
				r.container.MustHaveNodeAffinity,
			},
		},
		&lifecycle.SimpleStep{
			Run: r.setNodeAffinityStatus,
			Predicates: lifecycle.Predicates{
				lifecycle.IsNotFunc(r.HasStatusNodeAffinity),
			},
		},
		&lifecycle.SimpleStep{
			Run: r.deletePodIfNodeInfoMismatch,
			Predicates: lifecycle.Predicates{
				r.PodIsSet,
				r.HasStatusNodeAffinity,
				r.NodeIsReadyOrUnset,
				// Skip for Running containers to avoid disrupting live workloads;
				// the check fires naturally on the next restart/reconcile cycle.
				func() bool { return r.container.Status.Status != weka.Running },
				func() bool { return r.pod.DeletionTimestamp == nil },
			},
		},
		&lifecycle.SimpleStep{
			Run: r.reconcileProxyHugepagesSpec,
			Predicates: lifecycle.Predicates{
				r.container.IsSSDProxyContainer,
			},
		},
		&lifecycle.SimpleStep{
			Run: r.EnsureDrivers, // drivers might be off at this point if we had to wait for node affinity
			Predicates: lifecycle.Predicates{
				r.container.RequiresDrivers,
				r.HasNodeAffinity, // if we dont have node set yet we can't load drivers, but we do want to load before creating pod if we have affinity
			},
		},
		&lifecycle.SimpleStep{
			Run: r.HandleNodeNotReady,
		},
		&lifecycle.SimpleStep{
			Run: r.WaitForPodRunning,
		},
		// For drive containers in full-drives mode: ensure the weka-full-drives annotation
		// is present on the node before proceeding. Triggers NewDiscoverDrivesOperation if absent.
		// Gated on annotation absence (not Allocations == nil) so it also fires for already-allocated
		// containers that lack the annotation (e.g. after upgrade from an older operator).
		// Discovery writes [] if no kernel-visible drives are found — that empty-but-present annotation
		// is the signal for UpdateFullDrivesAnnotationFromAddedDrives below to merge in-Weka drives.
		&lifecycle.SimpleStep{
			Run: r.EnsureNodeFullDrivesAnnotation,
			Predicates: lifecycle.Predicates{
				func() bool {
					return r.container.IsDriveContainer() && !r.container.UsesDriveSharing()
				},
				r.HasNodeAffinity,
				lifecycle.IsNotFunc(r.NodeNotSet),
				lifecycle.IsNotFunc(r.NodeHasFullDrivesAnnotation),
			},
		},
		// Backend containers allocate their own resources
		&lifecycle.SimpleStep{
			Run: r.AllocateResources,
			State: &lifecycle.State{
				Name: condition.CondContainerResourcesAllocated,
			},
			Predicates: lifecycle.Predicates{
				r.container.IsAllocatable,
				func() bool {
					return r.container.Status.Allocations == nil
				},
			},
		},
		&lifecycle.SimpleStep{
			Run: r.AllocateDrivesIfNeeded,
			Predicates: lifecycle.Predicates{
				r.container.IsDriveContainer,
				r.NeedsDrivesToAllocate,
			},
			ContinueOnError: true,
		},
		&lifecycle.SimpleStep{
			State: &lifecycle.State{Name: condition.CondContainerResourcesWritten},
			Run:   r.WriteResources,
			Predicates: lifecycle.Predicates{
				lifecycle.Or(
					r.container.IsAllocatable,
					r.container.IsClientContainer, // nics/machine-identifiers
				),
			},
		},
		&lifecycle.SimpleStep{
			Run: r.checkUnhealyPodResources,
			Predicates: lifecycle.Predicates{
				lifecycle.Or(
					r.container.IsAllocatable,
					r.container.IsClientContainer, // nics/machine-identifiers
				),
				func() bool {
					return r.container.Status.Status == weka.Unhealthy
				},
			},
			ContinueOnError: true,
		},
		&lifecycle.SimpleStep{
			Run: r.updateDriversBuilderStatus,
			Predicates: lifecycle.Predicates{
				r.container.IsDriversBuilder,
				lifecycle.IsNotFunc(r.container.IsDistMode), // TODO: legacy "dist" mode is currently used both for building drivers and for distribution
				lifecycle.IsNotFunc(r.ResultsAreProcessed),
			},
		},
		&lifecycle.SimpleStep{
			Run: r.setPodRunningStatus,
			Predicates: lifecycle.Predicates{
				lifecycle.Or(r.container.IsAdhocOpContainer, r.container.IsDiscoveryContainer),
				func() bool {
					return r.container.Status.Status != weka.PodRunning
				},
			},
		},
		&lifecycle.SimpleStep{
			State: &lifecycle.State{Name: condition.CondResultsReceived},
			Run:   r.fetchResults,
			Predicates: lifecycle.Predicates{
				r.container.IsOneOff,
			},
			SkipStepStateCheck: false,
		},
		&lifecycle.SimpleStep{
			State: &lifecycle.State{Name: condition.CondResultsProcessed},
			Run:   r.processResults,
			Predicates: lifecycle.Predicates{
				r.container.IsOneOff,
			},
		},
		&lifecycle.SimpleStep{
			Name: "ReconcileManagementIPs",
			Run:  r.reconcileManagementIPs,
			Predicates: lifecycle.Predicates{
				func() bool {
					// we don't want to reconcile management IPs for containers that are already Running
					return len(r.container.Status.GetManagementIps()) == 0 && r.container.Status.Status != weka.Running
				},
				func() bool {
					return r.container.IsBackend() || r.container.IsClientContainer()
				},
			},
			OnFail: r.setErrorStatus,
		},
		&lifecycle.SimpleStep{
			Name: "PeriodicReconcileManagementIPs",
			Run:  r.reconcileManagementIPs,
			Predicates: lifecycle.Predicates{
				func() bool {
					// we want to periodically reconcile management IPs for containers that are already Running
					return r.container.Status.Status == weka.Running
				},
				func() bool {
					return r.container.IsBackend() || r.container.IsClientContainer()
				},
			},
			Throttling: &throttling.ThrottlingSettings{
				Interval: time.Minute * 3,
			},
			ContinueOnError: true,
		},
		&lifecycle.SimpleStep{
			Name: "ReconcileWekaLocalStatus",
			Run:  r.reconcileWekaLocalStatus,
			Predicates: lifecycle.Predicates{
				r.container.IsWekaContainer,
				r.PodIsSet,
			},
			OnFail: r.setErrorStatus,
		},
		&lifecycle.SimpleStep{
			Name: "DeleteEnvoyIfProcessNotExists",
			Run:  r.deleteEnvoyIfProcessNotExists,
			Predicates: lifecycle.Predicates{
				r.container.IsOffPathSidecar,
				r.PodIsSet,
				func() bool {
					return r.container.Status.Status == weka.Error
				},
			},
			ContinueOnError: true,
		},
		&lifecycle.SimpleStep{
			Run: r.setJoinIpsIfStuckInStemMode,
			Predicates: lifecycle.Predicates{
				r.container.ShouldJoinCluster,
				func() bool {
					return r.container.Status.ClusterContainerID == nil && len(r.container.Spec.JoinIps) == 0
				},
				func() bool {
					return r.container.Status.InternalStatus == "STEM"
				},
			},
		},
		&lifecycle.SimpleStep{
			Run: r.applyCurrentImage,
			Predicates: lifecycle.Predicates{
				r.IsNotAlignedImage,
			},
		},
		&lifecycle.SimpleStep{
			Run: r.clearPodOutdated,
			Predicates: lifecycle.Predicates{
				r.PodIsSet,
				r.podNotTerminating,
				lifecycle.IsNotFunc(r.IsNotAlignedImage),
				func() bool { return r.container.Status.PodOutdated },
			},
			Throttling: &throttling.ThrottlingSettings{
				Interval:             config.Consts.PodOutdatedCheckInterval,
				EnsureStepSuccess:    true,
				PartitionKeyOverride: &clearPodOutdatedThrottleKey,
			},
			ContinueOnError: true,
		},
		&lifecycle.SimpleStep{
			State: &lifecycle.State{
				Name:    condition.CondJoinedCluster,
				Message: "Container joined cluster",
			},
			Run: r.reconcileClusterStatus,
			Predicates: lifecycle.Predicates{
				r.container.ShouldJoinCluster,
			},
		},
		&lifecycle.SimpleStep{
			State: &lifecycle.State{
				Name: condition.CondVirtualDrivesAdded,
			},
			Run: r.AddVirtualDrives,
			Predicates: lifecycle.Predicates{
				r.container.IsDriveContainer,
				func() bool {
					return r.container.UsesDriveSharing()
				},
			},
		},
		&lifecycle.SimpleStep{
			Name: "AddVirtualDrivesPeriodic",
			Run:  r.AddVirtualDrives,
			Predicates: lifecycle.Predicates{
				r.container.IsDriveContainer,
				func() bool {
					return r.container.UsesDriveSharing()
				},
			},
			Throttling: &throttling.ThrottlingSettings{
				Interval:          config.Consts.PeriodicDrivesCheckInterval,
				EnsureStepSuccess: true,
			},
		},
		&lifecycle.SimpleStep{
			Run: r.UpdateWekaAddedDrives,
			Predicates: lifecycle.Predicates{
				r.container.IsDriveContainer,
				func() bool {
					return r.container.Status.InternalStatus == "READY"
				},
				r.NeedWekaDrivesListUpdate,
			},
		},
		// After updating AddedDrives from Weka, merge in-Weka drives into the weka-full-drives
		// annotation. Gated on annotation being present (not empty) — EnsureNodeFullDrivesAnnotation
		// above always runs first and writes at least [] when no kernel-visible drives are found,
		// so a present annotation means discovery has completed for this node.
		&lifecycle.SimpleStep{
			Run: r.UpdateFullDrivesAnnotationFromAddedDrives,
			Predicates: lifecycle.Predicates{
				r.container.IsDriveContainer,
				lifecycle.IsNotFunc(r.container.UsesDriveSharing),
				lifecycle.IsNotFunc(r.NodeNotSet),
				r.NodeHasFullDrivesAnnotation,
				func() bool {
					return len(r.container.Status.AddedDrives) > 0
				},
			},
		},
		&lifecycle.SimpleStep{
			Run: r.MarkDrivesForRemoval,
			Predicates: lifecycle.Predicates{
				r.container.IsDriveContainer,
				r.AddedDrivesNotAlignedWithAllocations,
				func() bool { return config.Config.RemoveFailedDrivesFromWeka },
			},
		},
		&lifecycle.SimpleStep{
			Run: r.RemoveDrives,
			Predicates: lifecycle.Predicates{
				r.container.IsDriveContainer,
			},
			ContinueOnError: true,
			Throttling: &throttling.ThrottlingSettings{
				Interval:                    config.Consts.PeriodicDrivesCheckInterval,
				DisableRandomPreSetInterval: true,
				EnsureStepSuccess:           true,
			},
		},
		&lifecycle.SimpleStep{
			Run: r.RemoveDrivesByPhysicalUuids,
			Predicates: lifecycle.Predicates{
				r.container.IsDriveContainer,
				func() bool {
					return r.container.UsesDriveSharing()
				},
			},
			ContinueOnError: true,
			Throttling: &throttling.ThrottlingSettings{
				Interval:                    config.Consts.PeriodicDrivesCheckInterval,
				DisableRandomPreSetInterval: true,
				EnsureStepSuccess:           true,
			},
		},
		&lifecycle.SimpleStep{
			Run: r.RemoveDrivesByVirtualUuids,
			Predicates: lifecycle.Predicates{
				r.container.IsDriveContainer,
				func() bool {
					return r.container.UsesDriveSharing()
				},
			},
			ContinueOnError: true,
			Throttling: &throttling.ThrottlingSettings{
				Interval:                    config.Consts.PeriodicDrivesCheckInterval,
				DisableRandomPreSetInterval: true,
				EnsureStepSuccess:           true,
			},
		},
		&lifecycle.SimpleStep{
			Run: r.EnsureDrives,
			Predicates: lifecycle.Predicates{
				r.container.IsDriveContainer,
				r.HasDrivesToAdd,
			},
			OnFail: r.setDrivesErrorStatus,
			Throttling: &throttling.ThrottlingSettings{
				Interval:                    config.Consts.PeriodicDrivesCheckInterval,
				DisableRandomPreSetInterval: true,
				EnsureStepSuccess:           true,
			},
		},
		&lifecycle.SimpleStep{
			State: &lifecycle.State{
				Name:    condition.CondJoinedS3Cluster,
				Message: "Joined s3 cluster",
			},
			Run: r.JoinS3Cluster,
			Predicates: lifecycle.Predicates{
				r.container.IsS3Container,
				r.container.HasJoinIps,
			},
		},
		&lifecycle.SimpleStep{
			Run: r.EnsureNfsInterfaceGroupPorts,
			Predicates: lifecycle.Predicates{
				r.container.IsNfsContainer,
				r.container.HasJoinIps,
			},
		},
		&lifecycle.SimpleStep{
			State: &lifecycle.State{
				Name:    condition.CondJoinedSmbwCluster,
				Message: "Joined SMB-W cluster",
			},
			Run: r.JoinSmbwCluster,
			Predicates: lifecycle.Predicates{
				r.container.IsSmbwContainer,
				r.container.HasJoinIps,
			},
		},
	}

	steps = append(steps, metricsSteps...)
	steps = append(steps, csiSteps...)
	steps = append(steps, steps2...)

	return steps
}

func (r *containerReconcilerLoop) checkAllowForceStopInstruction(ctx context.Context, pod *v1.Pod) (bool, error) {
	executor, err := podexec.NewExecInPod(r.RestClient, r.Manager.GetConfig(), pod)
	if err != nil {
		return false, err
	}

	_, _, err = executor.ExecNamed(ctx, "CheckAllowForceStop", []string{"bash", "-ce", "test -f /tmp/.allow-force-stop"})
	if err != nil {
		return false, nil
	}
	// if file exists, we can force stop
	return true, nil
}

func (r *containerReconcilerLoop) ensureStateDeleting(ctx context.Context) error {
	return services.SetContainerStateDeleting(ctx, r.container, r.Client)
}

func (r *containerReconcilerLoop) checkPodUnhealthy(ctx context.Context) error {
	pod := r.pod

	// check ContainersReady
	podContainersReady := false
	for _, condition := range pod.Status.Conditions {
		if condition.Type == v1.ContainersReady && condition.Status == v1.ConditionTrue {
			podContainersReady = true
			break
		}
	}

	if !podContainersReady {
		// check pod's RESTARTS
		cs, err := resources.GetWekaPodContainerStatus(pod)
		if err == nil && cs.RestartCount > 0 {
			if statusErr := r.updateContainerStatusIfNotEquals(ctx, weka.Unhealthy); statusErr != nil {
				return statusErr
			}
			// stop here, no reason to go to the next steps
			return lifecycle.NewWaitErrorWithDuration(errors.New("pod is unhealthy"), time.Second*15)
		}
	}
	return nil
}

// shouldReapExitedPod is true for a backend or client pod in a terminal phase. Kubelet never restarts
// such a pod, e.g. a client pod re-admitted after an undrained reboot before the node-agent device plugin
// registered fails with UnexpectedAdmissionError and stays Failed.
func (r *containerReconcilerLoop) shouldReapExitedPod() bool {
	if !r.container.IsBackend() && !r.container.IsClientContainer() {
		return false
	}
	return r.pod.Status.Phase == v1.PodSucceeded || r.pod.Status.Phase == v1.PodFailed
}

// reapExitedPod removes the weka do-not-force-delete-unsafe finalizer from, and reaps, a terminal pod
func (r *containerReconcilerLoop) reapExitedPod(ctx context.Context) error {
	logger := instrumentation.CurrentSpanLogger(ctx)

	pod := r.pod
	logger.Info("Reaping exited pod, removing weka finalizer so a fresh pod can be recreated",
		"pod", pod.Name, "phase", pod.Status.Phase, "reason", pod.Status.Reason)

	_ = r.RecordEvent( //nolint:errcheck // error return value intentionally not checked
		v1.EventTypeWarning,
		"ExitedPodReaped",
		consts.ActionMonitorContainerHealth,
		fmt.Sprintf("Pod %s reached terminal phase %s (reason: %q, message: %q), deleting it for recreation",
			pod.Name, pod.Status.Phase, pod.Status.Reason, pod.Status.Message),
	)

	if err := r.deletePod(ctx, pod); err != nil {
		return err
	}

	return lifecycle.NewWaitErrorWithDuration(
		errors.New("exited pod reaped, waiting for recreation"),
		time.Second*5,
	)
}

func (r *containerReconcilerLoop) WaitForPodRunning(ctx context.Context) error {
	pod := r.pod

	if pod.Status.Phase == v1.PodRunning {
		return nil
	}

	return lifecycle.NewWaitErrorWithDuration(errors.New("Pod is not running"), time.Second*10)
}

func (r *containerReconcilerLoop) enforceNodeAffinity(ctx context.Context) error {
	node := r.pod.Spec.NodeName
	if node == "" {
		return lifecycle.NewWaitError(errors.New("pod is not assigned to node"))
	}

	if !r.container.Spec.NoAffinityConstraints {
		lockname := fmt.Sprintf("%s-%s", node, r.container.Spec.Mode)
		lock := r.nodeAffinityLock.GetLock(lockname)
		lock.Lock()
		defer lock.Unlock()

		var wekaContainers []weka.WekaContainer
		var err error
		if !r.container.IsProtocolContainer() || config.Config.AllowMultipleProtocolsPerNode {
			wekaContainers, err = r.KubeService.GetWekaContainersSimple(ctx, r.container.GetNamespace(), node, r.container.GetLabels())
			if err != nil {
				return err
			}
		} else {
			wekaContainers, err = r.getFrontendWekaContainerOnNode(ctx, node)
			if err != nil {
				return err
			}
		}

		for i := range wekaContainers {
			wc := &wekaContainers[i]
			if wc.UID == r.container.UID {
				continue // that's us, skipping
			}

			if wc.Status.NodeAffinity != "" {
				// evicting for reschedule
				spanCtx, logger := instrumentation.CreateLogSpan(ctx, "enforceNodeAffinity-evict")
				logger.Info("Another container is already using this node, evicting it", "other_container", wc.Name, "container_name", r.container.Name, "node", node)
				//goland:noinspection ALL
				logger.End()
				if err := r.ensureStateDeleting(spanCtx); err != nil {
					return err
				}
				return lifecycle.NewWaitError(errors.New("scheduling race, deleting current container"))
			}
		}
		// no one else is using this node, we can safely set it
	}
	return r.setNodeAffinityStatus(ctx)
}

func (r *containerReconcilerLoop) setNodeAffinityStatus(ctx context.Context) error {
	logger := instrumentation.CurrentSpanLogger(ctx)

	nodeName := r.pod.Spec.NodeName
	if nodeName == "" {
		return lifecycle.NewWaitError(errors.New("pod is not assigned to node"))
	}

	// get node before setting status - if node is not found, we will return error and retry
	// NOTE: let kubernetes terminate pod if node is not found and get it rescheduled
	_, err := r.KubeService.GetNode(ctx, k8sTypes.NodeName(nodeName))
	if apierrors.IsNotFound(err) {
		return fmt.Errorf("node not found: %s", nodeName)
	}

	r.container.Status.NodeAffinity = weka.NodeName(nodeName)
	r.container.Status.PrinterColumns.NodeAffinity = nodeName
	logger.Info("binding to node", "node", nodeName, "container_name", r.container.Name)
	return r.Status().Update(ctx, r.container)
}

func (r *containerReconcilerLoop) clearStatusOnNodeNotFound(ctx context.Context) error {
	logger := instrumentation.CurrentSpanLogger(ctx)

	nodeName := r.container.GetNodeAffinity()

	_, err := r.KubeService.GetNode(ctx, k8sTypes.NodeName(nodeName))
	if err != nil {
		if apierrors.IsNotFound(err) {
			logger.Info("Node not found, clearing status")
			err = r.clearStatus(ctx)
			if err != nil {
				return err
			}
			return lifecycle.NewWaitError(errors.New("node not found"))
		}
	}
	return nil
}

// Possible use cases:
// - wekacontainer was created with wrong node selector, node selector was changed, but pod is still in Pending state
// - drivers container is in Pending state, but node affinity is set, so we want to change node affinity and reschedule pod
func (r *containerReconcilerLoop) deletePodIfUnschedulable(ctx context.Context) error {
	logger := instrumentation.CurrentSpanLogger(ctx)

	pod := r.pod
	container := r.container

	unschedulable := false
	unschedulableSince := time.Time{}
	for _, condition := range pod.Status.Conditions {
		if condition.Type == v1.PodScheduled && condition.Status == v1.ConditionFalse && condition.Reason == "Unschedulable" {
			unschedulable = true
			unschedulableSince = condition.LastTransitionTime.Time
		}
	}

	if !unschedulable {
		return nil // cleaning up only unschedulable
	}

	// relying on lastTransitionTime of Unschedulable condition
	rescheduleAfter := config.Config.DeleteUnschedulablePodsAfter
	if time.Since(unschedulableSince) > rescheduleAfter {
		// handle drivers container
		// if node affinity is set in container status, try to reschedule pod
		if container.IsDriversContainer() && r.container.Status.NodeAffinity != "" {
			logger.Debug("Pod is unschedulable, cleaning container status", "unschedulable_since", unschedulableSince)

			// clear status before deleting pod (let reconciler start from the beginning)
			if err := r.clearStatus(ctx); err != nil {
				err = fmt.Errorf("error clearing status: %w", err)
				return err
			}
		}

		_ = r.RecordEvent( //nolint:errcheck // error return value intentionally not checked
			v1.EventTypeWarning,
			"UnschedulablePod",
			consts.ActionScheduleContainers,
			fmt.Sprintf("Pod is unschedulable since %s, deleting it", unschedulableSince),
		)

		err := r.deletePod(ctx, pod)
		if err != nil {
			err = fmt.Errorf("error deleting unschedulable pod: %w", err)
			return err
		}
		return errors.New("Pod is unschedulable and is being deleted")
	}
	return nil
}

func (r *containerReconcilerLoop) ensurePodNotRunningState(ctx context.Context) error {
	return r.updateContainerStatusIfNotEquals(ctx, weka.PodNotRunning)
}

func (r *containerReconcilerLoop) setPodRunningStatus(ctx context.Context) error {
	if r.pod.Status.Phase == v1.PodRunning {
		return r.updateContainerStatusIfNotEquals(ctx, weka.PodRunning)
	}
	return nil
}

func (r *containerReconcilerLoop) applyCurrentImage(ctx context.Context) error {
	logger := instrumentation.CurrentSpanLogger(ctx)

	pod := r.pod
	container := r.container

	podContainer, err := resources.GetWekaPodContainer(pod)
	if err != nil {
		return err
	}

	if podContainer.Image != container.Spec.Image {
		logger.Info("Current image does not match spec", "pod_image", podContainer.Image, "spec_image", container.Spec.Image)
		return nil
	}

	if err := r.waitPodReady(ctx); err != nil {
		return err
	}

	// Clear the settle anchor so the next image roll re-arms the wait from scratch instead of
	// reusing this roll's timestamp (which would make the wait a no-op). Persisted by the
	// Status().Update below. Deleting an absent key is a no-op.
	delete(container.Status.Timestamps, string(weka.TimestampIoProcessesUp))

	logger.Info("Updating LastAppliedImage", "image", container.Spec.Image)

	container.Status.LastAppliedImage = container.Spec.Image

	return r.Status().Update(ctx, container)
}
