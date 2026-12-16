package operations

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/weka/go-steps-engine/lifecycle"
	"github.com/weka/go-weka-observability/instrumentation"
	"github.com/weka/weka-operator/pkg/weka-k8s-api/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/weka/weka-operator/internal/config"
	"github.com/weka/weka-operator/internal/consts"
	"github.com/weka/weka-operator/internal/pkg/domain"
	"github.com/weka/weka-operator/internal/services/discovery"
	"github.com/weka/weka-operator/internal/services/kubernetes"
	util2 "github.com/weka/weka-operator/pkg/util"
)

type DiscoverDrivesOperation struct {
	client          client.Client
	kubeService     kubernetes.KubeService
	scheme          *runtime.Scheme
	payload         *v1alpha1.DiscoverDrivesPayload
	namespace       string
	image           string
	pullSecret      string
	serviceAccount  string
	containers      []*v1alpha1.WekaContainer
	ownerRef        client.Object
	results         DiscoverDrivesResult
	ownerStatus     string
	mgr             ctrl.Manager
	successCallback lifecycle.StepFunc
	force           bool
	tolerations     []corev1.Toleration
}

type DriveRawInfo struct {
	SerialId    string `json:"serial_id"`
	Path        string `json:"path"`
	IsMounted   bool   `json:"is_mounted"`
	CapacityGiB int    `json:"capacity_gib"`
}

type DriveNodeResults struct {
	Err                error                    `json:"err"`
	Drives             []domain.DriveInfo       `json:"drives"`
	RawDrives          []DriveRawInfo           `json:"raw_drives"`
	ProxyDrives        []domain.SharedDriveInfo `json:"proxy_drives,omitempty"` // Signed drives for proxy mode
	KernelViewComplete bool                     `json:"kernel_view_complete"`   // every NVMe PCI slot is bound to the kernel "nvme" driver
	Signed             int                      `json:"signed"`                 // drives this sign-drives run signed; Drives/ProxyDrives list every signed drive on the node
}

type DiscoverDrivesResult struct {
	Err     string                      `json:"err,omitempty"`
	Results map[string]DriveNodeResults `json:"results"`
}

func NewDiscoverDrivesOperation(mgr ctrl.Manager, payload *v1alpha1.DiscoverDrivesPayload, ownerRef client.Object, ownerDetails v1alpha1.WekaOwnerDetails, ownerStatus string, successCallback lifecycle.StepFunc, force bool) *DiscoverDrivesOperation { //nolint:gocritic // intentional code pattern, linter suggestion does not apply here
	kclient := mgr.GetClient()
	return &DiscoverDrivesOperation{
		mgr:         mgr,
		client:      kclient,
		kubeService: kubernetes.NewKubeService(kclient),
		scheme:      mgr.GetScheme(),
		payload:     payload,
		// Pinned to config.Config.SignDrivesImage: weka-sign-drive (TLC/QLC classification) exists only
		// there, not in ownerDetails.Image (e.g. cluster.ToOwnerObject()'s weka-in-container image).
		image:           config.Config.SignDrivesImage,
		pullSecret:      ownerDetails.ImagePullSecret,
		serviceAccount:  ownerDetails.ServiceAccountName,
		ownerRef:        ownerRef,
		ownerStatus:     ownerStatus,
		tolerations:     ownerDetails.Tolerations,
		successCallback: successCallback,
		namespace:       ownerRef.GetNamespace(),
		force:           force,
	}
}

func (o *DiscoverDrivesOperation) AsStep() lifecycle.Step {
	return &lifecycle.SimpleStep{
		Name: "DiscoverDrives",
		Run:  AsRunFunc(o),
	}
}

func (o *DiscoverDrivesOperation) GetSteps() []lifecycle.Step {
	return []lifecycle.Step{
		&lifecycle.SimpleStep{Name: "GetContainers", Run: o.GetContainers},
		&lifecycle.SimpleStep{Name: "DeleteOnDone", Run: o.DeleteContainers, Predicates: lifecycle.Predicates{o.IsDone}, FinishOnSuccess: true},
		&lifecycle.SimpleStep{Name: "EnsureContainers", Run: o.EnsureContainers},
		&lifecycle.SimpleStep{Name: "PollResults", Run: o.PollResults},
		&lifecycle.SimpleStep{Name: "ProcessResult", Run: o.ProcessResult},
		&lifecycle.SimpleStep{Name: "SuccessUpdate", Run: o.SuccessUpdate},
		&lifecycle.SimpleStep{Name: "DeleteOnFinish", Run: o.DeleteContainers},
	}
}

func (o *DiscoverDrivesOperation) GetContainers(ctx context.Context) error {
	existing, err := discovery.GetOwnedContainers(ctx, o.client, o.ownerRef.GetUID(), o.namespace, v1alpha1.WekaContainerModeAdhocOp)
	if err != nil {
		return err
	}
	o.containers = existing
	return nil
}

func (o *DiscoverDrivesOperation) EnsureContainers(ctx context.Context) error {
	if o.image == "" {
		return fmt.Errorf("SIGN_DRIVES_IMAGE is not configured, cannot run discover-drives")
	}

	instructions := &v1alpha1.Instructions{
		Type: v1alpha1.InstructionTypeDiscoverDrives,
	}

	matchingNodes, err := o.kubeService.GetNodes(ctx, o.payload.NodeSelector)
	if err != nil {
		return err
	}

	if len(matchingNodes) == 0 {
		return fmt.Errorf("no matching nodes found for the given node selector")
	}

	existingContainerNodes := make(map[string]bool)
	for _, container := range o.containers {
		existingContainerNodes[string(container.GetNodeAffinity())] = true
	}

	for i := range matchingNodes {
		if existingContainerNodes[matchingNodes[i].Name] {
			continue
		}
		node := &matchingNodes[i]

		// Up-to-date nodes already carry the full-drives annotation; legacy-only nodes still need discovery.
		if !o.force {
			if node.Annotations[consts.AnnotationWekaFullDrives] != "" {
				continue
			}
		}

		labels := map[string]string{
			"weka.io/mode": v1alpha1.WekaContainerModeAdhocOp,
		}
		labels = util2.MergeMaps(o.ownerRef.GetLabels(), labels)

		containerName := fmt.Sprintf("weka-discover-drives-%s-%s", o.ownerRef.GetUID(), node.GetUID())
		newContainer := &v1alpha1.WekaContainer{
			ObjectMeta: metav1.ObjectMeta{
				Name:      containerName,
				Namespace: o.namespace,
				Labels:    labels,
			},
			Spec: v1alpha1.WekaContainerSpec{
				Mode:            v1alpha1.WekaContainerModeAdhocOp,
				Port:            v1alpha1.StaticPortAdhocyWCOperations,
				AgentPort:       v1alpha1.StaticPortAdhocyWCOperationsAgent,
				NodeAffinity:    v1alpha1.NodeName(node.Name),
				Image:           o.image,
				ImagePullSecret: o.pullSecret,
				Instructions:    instructions,
				Tolerations:     o.tolerations,
				// find_disks() enters the host mount/PID namespace (nsenter --target 1) to run lsblk
				HostPID:            true,
				ServiceAccountName: o.serviceAccount,
			},
		}

		err = controllerutil.SetControllerReference(o.ownerRef, newContainer, o.scheme)
		if err != nil {
			return err
		}

		err = o.client.Create(ctx, newContainer)
		if err != nil {
			return err
		}

		o.containers = append(o.containers, newContainer)
	}

	return nil
}

func (o *DiscoverDrivesOperation) PollResults(ctx context.Context) error {
	allReady := true
	for _, container := range o.containers {
		if !isResultsProcessed(container) {
			allReady = false
			break
		}
	}

	if !allReady {
		return lifecycle.NewWaitError(fmt.Errorf("not all container results are processed yet"))
	}

	return nil
}

func (o *DiscoverDrivesOperation) ProcessResult(ctx context.Context) error {
	res, err := processResult(ctx, o.containers, false)
	if res != nil {
		o.results = *res
	}
	return err
}

func processResult(ctx context.Context, containers []*v1alpha1.WekaContainer, skipIncompleted bool) (*DiscoverDrivesResult, error) {
	_, logger := instrumentation.CreateLogSpan(ctx, "ProcessResult")
	defer logger.End()

	results := make(map[string]DriveNodeResults)
	errorCount := 0

	for _, container := range containers {
		if skipIncompleted && container.Status.ExecutionResult == nil {
			continue
		}
		if container.Status.ExecutionResult == nil {
			err := fmt.Errorf("container %s did not complete operation yet", container.Name)
			return nil, lifecycle.NewWaitErrorWithDuration(err, time.Second*10)
		}

		var opResult DriveNodeResults
		err := json.Unmarshal([]byte(*container.Status.ExecutionResult), &opResult)
		logger.Info("Processing container result", "container", container.Name, "result", opResult)
		if err != nil {
			errs := err.Error()
			results[string(container.GetNodeAffinity())] = DriveNodeResults{
				Err: fmt.Errorf("failed to unmarshal execution result: %s", errs),
			}
			continue
		}
		results[string(container.GetNodeAffinity())] = opResult
		if opResult.Err != nil {
			errorCount++
		}
	}

	finalResult := DiscoverDrivesResult{
		Results: results,
	}

	if errorCount > 0 {
		errs := fmt.Errorf("operation failed on %d nodes", errorCount)
		finalResult.Err = errs.Error()
	}

	return &finalResult, nil
}

func (o *DiscoverDrivesOperation) GetResult() DiscoverDrivesResult {
	return o.results
}

func (o *DiscoverDrivesOperation) GetJsonResult() string {
	resultJSON, _ := json.Marshal(o.results) //nolint:errcheck // marshal of known-serializable struct; error not possible
	return string(resultJSON)
}

func (o *DiscoverDrivesOperation) DeleteContainers(ctx context.Context) error {
	for _, container := range o.containers {
		if container == nil {
			continue
		}
		if !isResultsProcessed(container) && !o.force {
			continue
		}
		err := o.client.Delete(ctx, container)
		if err != nil && !errors.IsNotFound(err) {
			return err
		}
	}
	o.containers = nil
	return nil
}

func (o *DiscoverDrivesOperation) IsDone() bool {
	return o.ownerStatus == "Done"
}

func (o *DiscoverDrivesOperation) SuccessUpdate(ctx context.Context) error {
	return o.successCallback(ctx)
}
