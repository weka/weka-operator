// This file contains functions related to resources allocation and writing during WekaContainer reconciliation,
// such as resources.json writing and verification, NICs allocation, drives ensuring operations
package wekacontainer

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"go/types"
	"slices"
	"strings"
	"time"

	"github.com/pkg/errors"
	"github.com/weka/go-steps-engine/lifecycle"
	"github.com/weka/go-weka-observability/instrumentation"
	weka "github.com/weka/weka-operator/pkg/weka-k8s-api/api/v1alpha1"
	v1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/weka/weka-operator/internal/consts"
	"github.com/weka/weka-operator/internal/controllers/allocator"
	"github.com/weka/weka-operator/internal/controllers/utils"
	"github.com/weka/weka-operator/internal/pkg/domain"
	"github.com/weka/weka-operator/pkg/util"
	"github.com/weka/weka-operator/pkg/util/podexec"
)

func (r *containerReconcilerLoop) ShouldAllocateNICs() bool {
	if !r.container.IsBackend() && !r.container.IsClientContainer() {
		return false
	}

	if utils.HasExplicitNetDevices(&r.container.Spec.Network) {
		return false
	}

	if r.node == nil {
		return false
	}

	if r.container.IsMarkedForDeletion() {
		return false
	}

	if r.container.Spec.Network.UdpMode {
		return false
	}

	if !utils.ShouldAllocateVfPerIoNode(r.node, r.container) {
		return false
	}

	// If the node doesn't have weka-nics annotation, NIC allocation is not possible
	if _, ok := r.node.Annotations[domain.WEKANICs]; !ok {
		return false
	}

	annotationAllocations := make(domain.Allocations)
	allocationsStr, ok := r.node.Annotations[domain.WEKAAllocations]
	if ok {
		err := json.Unmarshal([]byte(allocationsStr), &annotationAllocations)
		if err != nil {
			return true
		}
		allocationIdentifier := domain.GetAllocationIdentifier(r.container.Namespace, r.container.Name)
		nicsAllocationsNumber := 0
		if _, ok = annotationAllocations[allocationIdentifier]; ok {
			nicsAllocationsNumber = len(annotationAllocations[allocationIdentifier].NICs)
		}
		if nicsAllocationsNumber >= r.container.Spec.NumCores {
			return false
		}
	}

	return true
}

func (r *containerReconcilerLoop) AllocateNICs(ctx context.Context) error {
	ctx, logger := instrumentation.CreateLogSpan(ctx, "allocateNICs")
	defer logger.End()

	logger.Debug("Allocating container NICS", "name", r.container.Name)

	nicsStr, ok := r.node.Annotations[domain.WEKANICs]
	if !ok {
		err := fmt.Errorf("node %s does not have weka-nics annotation, but dpdk is enabled", r.node.Name)
		logger.Error(err, "")
		return err
	}

	annotationAllocations := make(domain.Allocations)
	allocationsStr, ok := r.node.Annotations[domain.WEKAAllocations]
	if ok {
		err := json.Unmarshal([]byte(allocationsStr), &annotationAllocations)
		if err != nil {
			return fmt.Errorf("failed to unmarshal weka-allocations: %v", err)
		}
	}

	var allNICs []domain.NIC
	err := json.Unmarshal([]byte(nicsStr), &allNICs)
	if err != nil {
		return fmt.Errorf("failed to unmarshal weka-nics: %v", err)
	}

	allocatedNICs := make(map[string]types.Nil)
	for _, alloc := range annotationAllocations {
		for _, nicIdentifier := range alloc.NICs {
			allocatedNICs[nicIdentifier] = types.Nil{}
		}
	}

	allocationIdentifier := domain.GetAllocationIdentifier(r.container.Namespace, r.container.Name)
	nicsAllocationsNumber := 0
	if _, exists := annotationAllocations[allocationIdentifier]; exists {
		nicsAllocationsNumber = len(annotationAllocations[allocationIdentifier].NICs)
	} else {
		annotationAllocations[allocationIdentifier] = domain.Allocation{NICs: []string{}}
	}

	requiredNicsNumber := r.container.Spec.NumCores
	logger.Debug("Allocated NICs", "allocatedNICs", allocatedNICs, "container", r.container.Name)
	if nicsAllocationsNumber >= requiredNicsNumber {
		logger.Debug("Container already allocated NICs", "name", r.container.Name)
		return nil
	}
	logger.Info("Allocating NICs", "requiredNicsNumber", requiredNicsNumber, "nicsAllocationsNumber", nicsAllocationsNumber, "container", r.container.Name)
	for range make([]struct{}, requiredNicsNumber-nicsAllocationsNumber) {
		for _, nic := range allNICs {
			if _, ok = allocatedNICs[nic.MacAddress]; ok {
				continue
			}
			allocatedNICs[nic.MacAddress] = types.Nil{}
			logger.Debug("Allocating NIC", "nic", nic.MacAddress, "container", r.container.Name)
			existing := annotationAllocations[allocationIdentifier].NICs
			nics := make([]string, len(existing)+1)
			copy(nics, existing)
			nics[len(existing)] = nic.MacAddress
			annotationAllocations[allocationIdentifier] = domain.Allocation{NICs: nics}
			break
		}
	}
	allocationsBytes, err := json.Marshal(annotationAllocations)
	if err != nil {
		return fmt.Errorf("failed to marshal weka-allocations: %v", err)
	}

	r.node.Annotations[domain.WEKAAllocations] = string(allocationsBytes)
	return r.Update(ctx, r.node)
}

func (r *containerReconcilerLoop) DeallocateNICs(ctx context.Context) error {
	ctx, logger := instrumentation.CreateLogSpan(ctx, "deallocateNICs")
	defer logger.End()

	if r.node == nil {
		logger.Info("Node is nil, skipping NIC deallocation")
		return nil
	}

	allocationIdentifier := domain.GetAllocationIdentifier(r.container.Namespace, r.container.Name)

	allocationsStr, ok := r.node.Annotations[domain.WEKAAllocations]
	if !ok {
		return nil
	}

	annotationAllocations := make(domain.Allocations)
	if err := json.Unmarshal([]byte(allocationsStr), &annotationAllocations); err != nil {
		return fmt.Errorf("failed to unmarshal weka-allocations: %v", err)
	}

	if _, ok := annotationAllocations[allocationIdentifier]; !ok {
		return nil
	}

	logger.Info("Deallocating NICs", "container", r.container.Name, "nics", annotationAllocations[allocationIdentifier].NICs)
	delete(annotationAllocations, allocationIdentifier)

	allocationsBytes, err := json.Marshal(annotationAllocations)
	if err != nil {
		return fmt.Errorf("failed to marshal weka-allocations: %v", err)
	}

	r.node.Annotations[domain.WEKAAllocations] = string(allocationsBytes)
	return r.Update(ctx, r.node)
}

func (r *containerReconcilerLoop) WriteResources(ctx context.Context) error {
	ctx, logger := instrumentation.CreateLogSpan(ctx, "WriteResources")
	defer logger.End()

	container := r.container

	timeout := time.Second * 30
	executor, err := r.ExecService.GetExecutorWithTimeout(ctx, container, &timeout)
	if err != nil {
		return err
	}

	// Early check: fail fast if persistency not configured yet
	// This avoids wasting CPU on marshaling/encoding if container isn't ready
	_, _, err = executor.ExecNamed(ctx, "CheckPersistencyConfigured", []string{"bash", "-ce", "test -f /opt/weka/k8s-runtime/persistency-configured"})
	if err != nil {
		err = errors.New("Persistency is not yet configured")
		return lifecycle.NewWaitError(err)
	}

	allocations, err := r.getExpectedAllocations(ctx)
	if err != nil {
		return fmt.Errorf("failed to get expected allocations: %w", err)
	}

	var resourcesJson []byte
	resourcesJson, err = json.Marshal(allocations)
	if err != nil {
		return err
	}

	// Use base64 encoding to safely pass JSON through shell
	// JSON can contain single quotes in string values,
	// which would break echo 'JSON' shell command and allow potential code injection
	resourcesStr := string(resourcesJson)
	logger.Info("writing resources", "json", resourcesStr)
	resourcesB64 := base64.StdEncoding.EncodeToString(resourcesJson)

	// Atomic operation: check persistency marker AND write resources in single command
	// This prevents TOCTOU race where pod restarts between check and write
	stdout, stderr, err := executor.ExecNamed(ctx, "WriteResources", []string{"bash", "-ce", fmt.Sprintf(`
test -f /opt/weka/k8s-runtime/persistency-configured || exit 1
mkdir -p /opt/weka/k8s-runtime/tmp
echo '%s' | base64 -d > /opt/weka/k8s-runtime/tmp/resources.json
mv /opt/weka/k8s-runtime/tmp/resources.json /opt/weka/k8s-runtime/resources.json
`, resourcesB64)})
	if err != nil {
		// Check if error is due to persistency not being configured
		if strings.Contains(stderr.String(), "test") || strings.Contains(err.Error(), "exit status 1") {
			err = errors.New("Persistency is not yet configured")
			return lifecycle.NewWaitError(err)
		}
		logger.Error(err, "Error writing resources", "stderr", stderr.String(), "stdout", stdout.String())
		return err
	}

	return r.verifyResourcesJson(ctx, executor, allocations)
}

func (r *containerReconcilerLoop) getExpectedAllocations(ctx context.Context) (*weka.ContainerAllocations, error) {
	ctx, spanLogger := instrumentation.CreateLogSpan(ctx, "getExpectedAllocations")
	defer spanLogger.End()

	var allocations *weka.ContainerAllocations
	if r.container.Status.Allocations != nil {
		allocations = r.container.Status.Allocations
	} else {
		// client flow
		allocations = &weka.ContainerAllocations{}
	}

	// resolve machineIdentifierNodeRef for both backend and client containers
	machineIdentifierPath := r.container.Spec.GetOverrides().MachineIdentifierNodeRef
	if machineIdentifierPath == "" {
		if r.node != nil {
			// check if node has "weka.io/machine-identifier-ref" annotation
			// if yes - use it as machine identifier path
			if val, ok := r.node.Annotations["weka.io/machine-identifier-ref"]; ok && val != "" {
				machineIdentifierPath = val
			}
		}
	}

	if machineIdentifierPath != "" {
		uid, err := util.GetKubeObjectFieldValue[string](r.node, machineIdentifierPath)
		if err != nil {
			return nil, fmt.Errorf("failed to get machine identifier from node: %w and path %s", err, machineIdentifierPath)
		}
		allocations.MachineIdentifier = uid
	}

	var err error
	allocations.NetDevices, err = utils.GetNetDevices(ctx, r.node, r.container)
	if err != nil {
		return nil, fmt.Errorf("failed to get net devices: %w", err)
	}

	return allocations, nil
}

func (r *containerReconcilerLoop) verifyResourcesJson(ctx context.Context, executor podexec.Exec, expectedAllocations *weka.ContainerAllocations) error {
	ctx, logger := instrumentation.CreateLogSpan(ctx, "verifyResourcesJson")
	defer logger.End()

	// Verify the file was written correctly by reading it back and validating JSON
	stdout, stderr, err := executor.ExecNamed(ctx, "VerifyResources", []string{"bash", "-ce", "cat /opt/weka/k8s-runtime/resources.json"})
	if err != nil {
		err = fmt.Errorf("error reading resources.json: %v, %s", err, stderr.String())
		logger.Error(err, "")
		return err
	}

	// Validate that the read content is valid JSON and matches what we wrote
	var verifyAllocations weka.ContainerAllocations
	readContent := stdout.String()
	if err = json.Unmarshal([]byte(readContent), &verifyAllocations); err != nil {
		parseErr := fmt.Errorf("invalid JSON in resources.json: %w", err)
		logger.Error(parseErr, "", "content", readContent)
		return parseErr
	}

	// Verify the content matches what we intended to write
	if !expectedAllocations.Equals(&verifyAllocations) {
		err := fmt.Errorf("resources.json content does not match expected allocations")
		logger.Error(err, "", expectedAllocations, "actual", verifyAllocations)
		return err
	}

	logger.Info("Successfully verified resources.json was written correctly")

	return nil
}

func (r *containerReconcilerLoop) checkUnhealyPodResources(ctx context.Context) error {
	logger := instrumentation.CurrentSpanLogger(ctx)

	container := r.container

	timeout := time.Second * 10
	executor, err := r.ExecService.GetExecutorWithTimeout(ctx, container, &timeout)
	if err != nil {
		return err
	}

	expectedAllocations, err := r.getExpectedAllocations(ctx)
	if err != nil {
		return fmt.Errorf("error getting expected allocations: %v, original err: %v", err, err)
	}

	err = r.verifyResourcesJson(ctx, executor, expectedAllocations)
	if err != nil {
		if strings.Contains(err.Error(), "context deadline exceeded") {
			return lifecycle.NewWaitErrorWithDuration(err, time.Second*10)
		}

		err = fmt.Errorf("error checking resources.json: %w", err)

		logger.Error(err, "resources.json is incorrect, re-writing it")

		err2 := r.WriteResources(ctx)
		if err2 != nil {
			err2 = fmt.Errorf("error writing resources.json: %v, prev. error %v", err2, err)
			return err2
		}
	}

	logger.Debug("resources.json is correct, no need to re-write it")

	return nil
}

func (r *containerReconcilerLoop) FormReallocationRequest(ctx context.Context) (*allocator.DriveReallocationRequest, error) {
	ctx, logger := instrumentation.CreateLogSpan(ctx, "FormReallocationRequest")
	defer logger.End()

	container := r.container

	// Get the node (re-fetch it)
	nodeName := container.GetNodeAffinity()
	if nodeName == "" {
		return nil, errors.New("container has no node affinity")
	}

	node := &v1.Node{}
	if err := r.Get(ctx, client.ObjectKey{Name: string(nodeName)}, node); err != nil {
		return nil, fmt.Errorf("failed to get node %s: %w", nodeName, err)
	}

	// depending on the container spec we will use numDrives or containerCapacity as the target
	if container.HasContainerCapacity() {
		allocatedCapacity := container.Status.Allocations.GetAllocatedVirtualDrivesCapacity()
		targetCapacity := container.Spec.ContainerCapacity

		if allocatedCapacity >= targetCapacity {
			logger.Debug("No need to reallocate drives, allocated capacity meets or exceeds target",
				"allocatedCapacity", allocatedCapacity,
				"targetCapacity", targetCapacity,
			)
			return nil, nil
		}

		missing := targetCapacity - allocatedCapacity
		logger.Info("Need to reallocate drives to meet container capacity",
			"allocatedCapacity", allocatedCapacity,
			"targetCapacity", targetCapacity,
		)
		return &allocator.DriveReallocationRequest{
			Container:   container,
			Node:        node,
			CapacityGiB: missing,
		}, nil
	}

	// numDrives mode
	currentDriveCount := 0
	if container.UsesDriveSharing() {
		currentDriveCount = len(container.Status.Allocations.VirtualDrives)
	} else {
		currentDriveCount = len(container.Status.Allocations.Drives)
	}

	numDrivesToAllocate := container.Spec.NumDrives - currentDriveCount
	if numDrivesToAllocate <= 0 {
		logger.Debug("No need to reallocate drives, current drive count meets or exceeds target",
			"currentDriveCount", currentDriveCount,
			"targetNumDrives", container.Spec.NumDrives,
		)
		return nil, nil
	}

	logger.Info("Need to reallocate drives to meet numDrives",
		"currentDriveCount", currentDriveCount,
		"targetNumDrives", container.Spec.NumDrives,
		"toAllocate", numDrivesToAllocate,
		"useDriveSharing", container.UsesDriveSharing(),
	)

	return &allocator.DriveReallocationRequest{
		Container:    container,
		Node:         node,
		FailedDrives: []string{}, // No failed drives, just adding more
		NumNewDrives: numDrivesToAllocate,
	}, nil
}

func (r *containerReconcilerLoop) AllocateDrivesIfNeeded(ctx context.Context) error {
	logger := instrumentation.CurrentSpanLogger(ctx)

	container := r.container

	reallocRequest, err := r.FormReallocationRequest(ctx)
	if err != nil {
		return fmt.Errorf("failed to form drive reallocation request: %w", err)
	}

	if reallocRequest == nil {
		logger.Debug("No drive reallocation needed for container")
		return nil
	}

	if container.UsesDriveSharing() {
		reallocRequest.SsdProxyVidLabelAdd, err = r.ssdProxyUsesVidLabel(ctx)
		if err != nil {
			return err
		}
	}

	// Same per-node lease as AllocateResources: tenants re-allocating on one node at once (e.g. after
	// their virtual drives were all cleared) would otherwise each see the same free capacity.
	lock := allocator.NewNodeAllocationLock(r.Manager.GetConfig(), container.Namespace, reallocRequest.Node.Name, container.Name)
	err = lock.RunWithLease(ctx, func(ctx context.Context) error {
		result, allocErr := allocator.NewContainerResourceAllocator(r.Client).ReallocateDrives(ctx, reallocRequest)
		if allocErr != nil {
			logger.Error(allocErr, "Failed to allocate additional drives for container", "container", container.Name)
			_ = r.RecordEventThrottled(v1.EventTypeWarning, "AllocateContainerDrivesError", consts.ActionAllocateResources, allocErr.Error(), time.Minute) //nolint:errcheck // error return value intentionally not checked
			// This step has ContinueOnError: true (flow_active_state.go): an unmet numDrives is a wait state, not
			// a reconcile failure — the container keeps serving the drives it already has until more free up.
			return allocErr
		}

		// Update container status with new drive allocations
		if container.UsesDriveSharing() {
			// Virtual drives mode
			container.Status.Allocations.VirtualDrives = result.AllVirtualDrives
			logger.Info("Virtual drive allocation completed",
				"new_drives", len(result.NewVirtualDrives),
				"total_drives", len(result.AllVirtualDrives))
		} else {
			// Regular drives mode
			container.Status.Allocations.Drives = result.AllDrives
			logger.Info("Drive allocation completed",
				"new_drives", len(result.NewDrives),
				"total_drives", len(result.AllDrives))
		}

		if updateErr := r.Status().Update(ctx, container); updateErr != nil {
			return fmt.Errorf("cannot update container status with new drive allocations: %w", updateErr)
		}
		return nil
	})
	if err != nil {
		return err
	}

	// Trigger resources.json re-write
	logger.Info("Re-writing resources.json after drive allocation")
	err = r.WriteResources(ctx)
	if err != nil {
		err = fmt.Errorf("error writing resources.json after drive allocation: %w", err)
		return err
	}

	return nil
}

// filterVirtualDrives returns vds without the entries match reports, and whether anything changed.
// Pure: the caller owns the status update. kept is always non-nil (even when empty), matching the
// explicit-empty-slice initialization the call sites replace, so a caller that assigns kept back
// only when changed is true never turns a nil VirtualDrives into an observable [] in the API.
func filterVirtualDrives(vds []weka.VirtualDrive, match func(weka.VirtualDrive) bool) (kept []weka.VirtualDrive, changed bool) {
	kept = make([]weka.VirtualDrive, 0, len(vds))
	for _, vd := range vds {
		if match(vd) {
			changed = true
			continue
		}
		kept = append(kept, vd)
	}
	return kept, changed
}

func (r *containerReconcilerLoop) deallocateDrivesByPhysicalUuids(ctx context.Context, blockedDrivePhysicalUuids []string) error {
	ctx, logger := instrumentation.CreateLogSpan(ctx, "deallocateDrivesByPhysicalUuids")
	defer logger.End()

	container := r.container

	updatedVirtualDrives, changed := filterVirtualDrives(container.Status.Allocations.VirtualDrives, func(vd weka.VirtualDrive) bool {
		return slices.Contains(blockedDrivePhysicalUuids, vd.PhysicalUUID)
	})

	if !changed {
		logger.Info("No drives to deallocate for container", "container", r.container.Name)
		return nil
	}

	logger.Info("Deallocating virtual drives mapped to blocked physical drives",
		"container", container.Name,
		"blockedDrivePhysicalUuids", blockedDrivePhysicalUuids,
	)

	container.Status.Allocations.VirtualDrives = updatedVirtualDrives

	logger.Debug("Updated virtual drive allocations", "virtualDrives", updatedVirtualDrives, "count", len(updatedVirtualDrives))

	ctx, logger = instrumentation.CreateLogSpan(ctx, "doDriveAllocationsUpdate")
	defer logger.End()

	err := r.Status().Update(ctx, container)
	if err != nil {
		err = fmt.Errorf("cannot update container status with deallocated drives: %w", err)
		return err
	}

	logger.Info("Drive deallocation completed")

	return nil
}

// deallocateDrivesByVirtualUuids drops the named VIDs from the container's allocation record. The
// record is the desired state that AddVirtualDrives and EnsureDrives enforce, so this is the step
// that makes a virtual-drive removal stick. Callers must only pass VIDs whose removal from the
// cluster AND erase from the physical drive have both been confirmed.
func (r *containerReconcilerLoop) deallocateDrivesByVirtualUuids(ctx context.Context, virtualUuids []string) error {
	ctx, logger := instrumentation.CreateLogSpan(ctx, "deallocateDrivesByVirtualUuids")
	defer logger.End()

	container := r.container

	updatedVirtualDrives, changed := filterVirtualDrives(container.Status.Allocations.VirtualDrives, func(vd weka.VirtualDrive) bool {
		return slices.Contains(virtualUuids, vd.VirtualUUID)
	})

	if !changed {
		logger.Info("No drives to deallocate for container", "container", r.container.Name)
		return nil
	}

	logger.Info("Deallocating virtual drives by virtual UUID",
		"container", container.Name,
		"virtualUuids", virtualUuids,
	)

	container.Status.Allocations.VirtualDrives = updatedVirtualDrives

	logger.Debug("Updated virtual drive allocations", "virtualDrives", updatedVirtualDrives, "count", len(updatedVirtualDrives))

	ctx, logger = instrumentation.CreateLogSpan(ctx, "doDriveAllocationsUpdate")
	defer logger.End()

	err := r.Status().Update(ctx, container)
	if err != nil {
		err = fmt.Errorf("cannot update container status with deallocated drives: %w", err)
		return err
	}

	logger.Info("Drive deallocation completed")

	return nil
}

// deallocateDrivesBySerials removes drive allocations for blocked drives by their serial IDs (for both regular and virtual drives)
func (r *containerReconcilerLoop) deallocateDrivesBySerials(ctx context.Context, blockedDriveSerials []string) error {
	ctx, logger := instrumentation.CreateLogSpan(ctx, "deallocateDrivesBySerials")
	defer logger.End()

	container := r.container

	// 1. Check if any allocated drives are in the blocked list
	driveAllocationsHaveBlockedSerials := false
	for _, drive := range container.Status.Allocations.Drives {
		if slices.Contains(blockedDriveSerials, drive) {
			driveAllocationsHaveBlockedSerials = true
			break
		}
	}

	// 2. Check if any virtual drive allocations map to blocked physical drives
	updatedVirtualDrives, virtualDriveAllocationsHaveBlockedSerials := filterVirtualDrives(container.Status.Allocations.VirtualDrives, func(vd weka.VirtualDrive) bool {
		return slices.Contains(blockedDriveSerials, vd.Serial)
	})

	if !driveAllocationsHaveBlockedSerials && !virtualDriveAllocationsHaveBlockedSerials {
		logger.Info("No drives to deallocate for container", "container", r.container.Name)
		return nil
	}

	if driveAllocationsHaveBlockedSerials {
		logger.Info("Deallocating drives marked for removal",
			"container", container.Name,
			"blockedDriveSerials", blockedDriveSerials,
		)

		// Regular drive mode - status-only allocation
		// Update drive allocations in container status
		updatedDriveAllocations := make([]string, 0)
		for _, drive := range container.Status.Allocations.Drives {
			if !slices.Contains(blockedDriveSerials, drive) {
				updatedDriveAllocations = append(updatedDriveAllocations, drive)
			}
		}

		container.Status.Allocations.Drives = updatedDriveAllocations

		logger.Debug("Updated drive allocations", "drives", updatedDriveAllocations, "count", len(updatedDriveAllocations))
	}

	if virtualDriveAllocationsHaveBlockedSerials {
		logger.Info("Deallocating virtual drives mapped to blocked physical drives",
			"container", container.Name,
			"blockedDriveSerials", blockedDriveSerials,
		)

		container.Status.Allocations.VirtualDrives = updatedVirtualDrives

		logger.Debug("Updated virtual drive allocations", "virtualDrives", updatedVirtualDrives, "count", len(updatedVirtualDrives))
	}

	ctx, logger = instrumentation.CreateLogSpan(ctx, "doDriveAllocationsUpdate")
	defer logger.End()

	err := r.Status().Update(ctx, container)
	if err != nil {
		err = fmt.Errorf("cannot update container status with deallocated drives: %w", err)
		return err
	}

	logger.Info("Drive deallocation completed")

	return nil
}
