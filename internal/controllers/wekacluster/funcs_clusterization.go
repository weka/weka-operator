package wekacluster

import (
	"context"
	"fmt"
	"time"

	"github.com/pkg/errors"
	"github.com/weka/go-steps-engine/lifecycle"
	"github.com/weka/go-weka-observability/instrumentation"
	weka "github.com/weka/weka-operator/pkg/weka-k8s-api/api/v1alpha1"
	"github.com/weka/weka-operator/pkg/weka-k8s-api/api/v1alpha1/condition"
	"go.opentelemetry.io/otel/codes"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"

	"github.com/weka/weka-operator/internal/config"
	"github.com/weka/weka-operator/internal/consts"
	"github.com/weka/weka-operator/internal/controllers/allocator"
	"github.com/weka/weka-operator/internal/controllers/resources"
	"github.com/weka/weka-operator/internal/services"
	"github.com/weka/weka-operator/internal/services/discovery"
)

func (r *wekaClusterReconcilerLoop) getReadyForClusterCreateContainers(ctx context.Context) *ReadyForClusterizationContainers {
	if r.readyContainers != nil {
		return r.readyContainers
	}

	cluster := r.cluster
	containers := r.containers

	findSameNetworkConfig := len(cluster.Spec.Network.DeviceSubnets) > 0
	readyContainers := &ReadyForClusterizationContainers{}

	for _, container := range containers {
		if container.GetDeletionTimestamp() != nil {
			continue
		}
		if container.Status.Status == weka.Unhealthy {
			readyContainers.Ignored = append(readyContainers.Ignored, container)
			continue
		}
		if container.Status.Status != weka.Running {
			continue
		}
		// if deviceSubnets are provided, we should only consider containers that have devices in the provided subnets
		if findSameNetworkConfig {
			if !resources.ContainerHasDevicesInSubnets(container, cluster.Spec.Network.DeviceSubnets) {
				readyContainers.Ignored = append(readyContainers.Ignored, container)
			}
		}
		if container.Spec.Mode == weka.WekaContainerModeDrive {
			readyContainers.Drive = append(readyContainers.Drive, container)
		}
		if container.Spec.Mode == weka.WekaContainerModeCompute {
			readyContainers.Compute = append(readyContainers.Compute, container)
		}
	}

	r.readyContainers = readyContainers
	return readyContainers
}

// formClusterMinimums returns the ready drive/compute container counts InitialContainersReady waits for.
// An expand cluster never forms a weka cluster, so the form-cluster minimums do not apply to it. Without
// this, an expand cluster admitted below the minimum would wait on MinContainersNotReady forever.
func formClusterMinimums(cluster *weka.WekaCluster) (drive, compute int) {
	if cluster.IsExpand() {
		return 0, 0
	}
	return config.Consts.FormClusterMinDriveContainers, config.Consts.FormClusterMinComputeContainers
}

// formClusterMinReady returns how many ready containers, drive and compute together, InitialContainersReady
// requires on top of formClusterMinimums. An expand cluster has no per-role minimum, but unhealthy containers
// count as ignored and satisfy formClusterExpected, so without this a cluster whose containers are all
// Unhealthy would pass with none ready, and WaitForContainersJoin, which only waits on ready containers,
// would then pass with nothing joined.
func formClusterMinReady(cluster *weka.WekaCluster) int {
	if cluster.IsExpand() {
		return 1
	}
	return 0
}

// formClusterExpected returns how many drive and compute containers InitialContainersReady waits to see
// ready or ignored, each role capped at its FormClusterMax*. GetWekaContainerNumbers fills an unset count
// with the form-cluster minimum, but for an expand cluster an unset role is sized by the planner
// (auto-full-drives, clusterCapacity) and can have fewer containers, or none when the role's node selector
// matches no node; waiting for the minimum would hang on ContainersNotReady forever. So an expand cluster
// waits for its pinned count, else for the containers actually created, and for at least one container in
// total so the step cannot pass before any exist.
func formClusterExpected(cluster *weka.WekaCluster, containers []*weka.WekaContainer) int {
	if !cluster.IsExpand() {
		nums := allocator.GetWekaContainerNumbers(cluster.Spec.Dynamic)
		return min(nums.Drive, config.Consts.FormClusterMaxDriveContainers) +
			min(nums.Compute, config.Consts.FormClusterMaxComputeContainers)
	}

	var drive, compute int
	for _, c := range containers {
		if c.GetDeletionTimestamp() != nil {
			continue
		}
		switch c.Spec.Mode {
		case weka.WekaContainerModeDrive:
			drive++
		case weka.WekaContainerModeCompute:
			compute++
		}
	}
	if t := cluster.Spec.Dynamic; t != nil {
		if t.DriveContainers > 0 {
			drive = t.DriveContainers
		}
		if t.ComputeContainers > 0 {
			compute = t.ComputeContainers
		}
	}
	return max(min(drive, config.Consts.FormClusterMaxDriveContainers)+
		min(compute, config.Consts.FormClusterMaxComputeContainers), 1)
}

// InitialContainersReady waits until the cluster's containers can form (or, for an expand cluster, join)
// a weka cluster. Containers that are up count as ready; unhealthy ones, and with deviceSubnets those
// without devices in them, count as ignored. It waits while:
//   - fewer drive or compute containers are ready than formClusterMinimums requires,
//   - fewer containers are ready in total than formClusterMinReady requires, or
//   - ready plus ignored containers are fewer than formClusterExpected.
func (r *wekaClusterReconcilerLoop) InitialContainersReady(ctx context.Context) error {
	logger := instrumentation.CurrentSpanLogger(ctx)

	cluster := r.cluster

	minDriveContainers, minComputeContainers := formClusterMinimums(cluster)

	findSameNetworkConfig := len(cluster.Spec.Network.DeviceSubnets) > 0
	if findSameNetworkConfig {
		msg := fmt.Sprintf("Looking for %d compute and %d drive containers with device subnets %v", minComputeContainers, minDriveContainers, cluster.Spec.Network.DeviceSubnets)
		logger.Debug(msg)
	} else {
		msg := fmt.Sprintf("Looking for %d compute and %d drive containers", minComputeContainers, minDriveContainers)
		logger.Debug(msg)
	}

	// containers that UP and ready for cluster creation
	readyContainers := r.getReadyForClusterCreateContainers(ctx)
	driveContainersCount := len(readyContainers.Drive)
	computeContainersCount := len(readyContainers.Compute)
	ignoredContainersCount := len(readyContainers.Ignored)

	if driveContainersCount < minDriveContainers {
		err := fmt.Errorf("not enough drive containers ready, expected %d, got %d", minDriveContainers, driveContainersCount)
		r.RecordEvent("", "MinContainersNotReady", consts.ActionFormCluster, err.Error()) //nolint:errcheck // error is intentionally ignored
		return lifecycle.NewWaitErrorWithDuration(err, time.Second*15)
	}
	if computeContainersCount < minComputeContainers {
		err := fmt.Errorf("not enough compute containers ready, expected %d, got %d", minComputeContainers, computeContainersCount)
		r.RecordEvent("", "MinContainersNotReady", consts.ActionFormCluster, err.Error()) //nolint:errcheck // error is intentionally ignored
		return lifecycle.NewWaitErrorWithDuration(err, time.Second*15)
	}

	if minReady := formClusterMinReady(cluster); driveContainersCount+computeContainersCount < minReady {
		err := fmt.Errorf("not enough containers ready, expected at least %d drive or compute container(s), got %d (%d ignored)", minReady, driveContainersCount+computeContainersCount, ignoredContainersCount)
		r.RecordEvent("", "MinContainersNotReady", consts.ActionFormCluster, err.Error()) //nolint:errcheck // error is intentionally ignored
		return lifecycle.NewWaitErrorWithDuration(err, time.Second*15)
	}

	// check expected containers number
	expectedContainersNum := formClusterExpected(cluster, r.containers)

	if driveContainersCount+computeContainersCount+ignoredContainersCount < expectedContainersNum {
		err := fmt.Errorf("waiting for all containers to be either ready or ignored before forming the cluster, expected %d, got %d", expectedContainersNum, driveContainersCount+computeContainersCount+ignoredContainersCount)
		r.RecordEvent("", "ContainersNotReady", consts.ActionFormCluster, err.Error()) //nolint:errcheck // error is intentionally ignored
		return lifecycle.NewWaitErrorWithDuration(err, time.Second*15)
	}

	msg := fmt.Sprintf("Initial containers are ready for cluster creation, drive containers: %d, compute containers: %d", driveContainersCount, computeContainersCount)
	r.RecordEvent("", "InitialContainersReady", consts.ActionFormCluster, msg) //nolint:errcheck // error is intentionally ignored
	logger.InfoWithStatus(codes.Ok, msg)

	return nil
}

func (r *wekaClusterReconcilerLoop) FormCluster(ctx context.Context) error {
	logger := instrumentation.CurrentSpanLogger(ctx)

	wekaCluster := r.cluster
	wekaClusterService := r.clusterService

	if wekaCluster.Spec.ExpandEndpoints == nil {
		readyContainers := r.getReadyForClusterCreateContainers(ctx)

		err := wekaClusterService.FormCluster(ctx, readyContainers.GetAll())
		if err != nil {
			logger.Error(err, "Failed to form cluster")
			return lifecycle.NewWaitError(err)
		}
		return nil
		// TODO: We might want to capture specific errors, and return "unknown"/bigger errors
	}
	return nil
}

// Waits for initial containers to join the cluster right after the cluster is formed
func (r *wekaClusterReconcilerLoop) WaitForContainersJoin(ctx context.Context) error {
	logger := instrumentation.CurrentSpanLogger(ctx)

	readyContainers := r.getReadyForClusterCreateContainers(ctx)

	logger.Debug("Ensuring all ready containers are up in the cluster")
	joinedContainers := 0
	for _, container := range readyContainers.GetAll() {
		if !container.ShouldJoinCluster() {
			continue
		}
		if !meta.IsStatusConditionTrue(container.Status.Conditions, condition.CondJoinedCluster) {
			logger.Info("Container has not joined the cluster yet", "container", container.Name)
			return lifecycle.NewWaitError(errors.New("container did not join cluster yet"))
		} else {
			if r.cluster.Status.ClusterID == "" {
				r.cluster.Status.ClusterID = container.Status.ClusterID
				err := r.getClient().Status().Update(ctx, r.cluster)
				if err != nil {
					return err
				}
				logger.Info("Container joined cluster successfully", "container_name", container.Name)
			}
			joinedContainers++
		}
		if container.Status.ClusterContainerID == nil {
			err := fmt.Errorf("container %s does not have a cluster container id", container.Name)
			r.RecordEvent(v1.EventTypeWarning, "ContainerJoinError", consts.ActionFormCluster, err.Error()) //nolint:errcheck // error is intentionally ignored
			return err
		}
	}

	return nil
}

func (r *wekaClusterReconcilerLoop) RunPostFormClusterScript(ctx context.Context) error {
	ctx, logger := instrumentation.CreateLogSpan(ctx, "RunPostFormClusterScript")
	defer logger.End()

	activeContainer, err := discovery.SelectActiveContainerWithRole(ctx, r.containers, weka.WekaContainerModeDrive)
	if err != nil {
		return err
	}
	executor, err := r.ExecService.GetExecutor(ctx, activeContainer)
	if err != nil {
		return err
	}

	script := r.cluster.Spec.GetOverrides().PostFormClusterScript
	cmd := []string{
		"/bin/sh",
		"-ec",
		script, // TODO: Might need additional escaping
	}
	stdout, stderr, err := executor.ExecNamed(ctx, "PostFormClusterScript", cmd)
	if err != nil {
		return errors.Wrapf(err, "Failed to run post-form cluster script: %s\n%s", stderr.String(), stdout.String())
	}

	logger.Info("Post-form cluster script executed")

	return nil
}

func (r *wekaClusterReconcilerLoop) WaitForDrivesAdd(ctx context.Context) error {
	logger := instrumentation.CurrentSpanLogger(ctx)

	err := r.updateClusterStatusIfNotEquals(ctx, weka.WekaClusterStatusWaitDrives)
	if err != nil {
		return err
	}
	// minimum required number of drives to be added to the cluster
	var minDrivesNum int

	if r.cluster.Spec.GetStartIoConditions().MinNumDrives > 0 {
		minDrivesNum = r.cluster.Spec.StartIoConditions.MinNumDrives
	}

	// if not provided, derive it from the template
	if minDrivesNum == 0 {
		containersAllocatedDrivesNum := 0
		for _, container := range r.containers {
			if !container.IsDriveContainer() {
				continue
			}
			if container.Status.Allocations == nil {
				continue
			}
			if container.UsesDriveSharing() {
				containersAllocatedDrivesNum += len(container.Status.Allocations.VirtualDrives)
			} else {
				containersAllocatedDrivesNum += len(container.Status.Allocations.Drives)
			}
		}
		// set minDrivesNum to the total number of drives allocated to containers
		minDrivesNum = containersAllocatedDrivesNum
	}

	// get the number of drives added to the cluster from weka status
	container := discovery.SelectActiveContainer(r.containers)

	timeout := time.Second * 30
	wekaService := services.NewWekaServiceWithTimeout(r.ExecService, container, &timeout)
	status, err := wekaService.GetWekaStatus(ctx)
	if err != nil {
		return err
	}

	totalDrivesNum := status.Drives.Total
	if totalDrivesNum >= minDrivesNum {
		logger.Info("Min drives num added to the cluster", "addedDrivesNum", totalDrivesNum, "minDrivesNum", minDrivesNum)
		return nil
	}

	msg := fmt.Sprintf("Min drives num not added to the cluster yet, added drives: %d, min drives: %d", totalDrivesNum, minDrivesNum)
	r.RecordEvent("", "WaitingForDrives", consts.ActionFormCluster, msg) //nolint:errcheck // error is intentionally ignored

	return lifecycle.NewWaitErrorWithDuration(errors.New("containers did not add drives yet"), 10*time.Second)
}

func (r *wekaClusterReconcilerLoop) StartIo(ctx context.Context) error {
	logger := instrumentation.CurrentSpanLogger(ctx)

	err := r.updateClusterStatusIfNotEquals(ctx, weka.WekaClusterStatusStartingIO)
	if err != nil {
		return err
	}

	containers := r.containers

	if len(containers) == 0 {
		clusterErr := errors.New("containers list is empty")
		logger.Error(clusterErr, "containers list is empty")
		return clusterErr
	}

	kubeExecTimeout := config.Config.Timeouts.KubeExecTimeout
	if kubeExecTimeout < 10*time.Minute {
		kubeExecTimeout = 10 * time.Minute
	}

	execInContainer := discovery.SelectActiveContainer(containers)
	executor, err := r.ExecService.GetExecutorWithTimeout(ctx, execInContainer, &kubeExecTimeout)
	if err != nil {
		return errors.Wrap(err, "Error creating executor")
	}

	cmd := "wekaauthcli cluster start-io"
	_, stderr, err := executor.ExecNamed(ctx, "StartIO", []string{"bash", "-ce", cmd})
	if err != nil {
		logger.SetValues("stderr", stderr.String())
		logger.Error(err, "Failed to start-io")
		return errors.Wrapf(err, "Failed to start-io: %s", stderr.String())
	}
	logger.InfoWithStatus(codes.Ok, "IO started", "time_taken", time.Since(r.cluster.CreationTimestamp.Time).String())

	return nil
}
