package wekacluster

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/pkg/errors"
	"github.com/weka/go-steps-engine/lifecycle"
	"github.com/weka/go-steps-engine/throttling"
	"github.com/weka/go-weka-observability/instrumentation"
	"go.opentelemetry.io/otel/codes"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/weka/weka-operator/internal/config"
	"github.com/weka/weka-operator/internal/consts"
	"github.com/weka/weka-operator/internal/controllers/utils"
	"github.com/weka/weka-operator/internal/services"
	"github.com/weka/weka-operator/internal/services/discovery"
	"github.com/weka/weka-operator/pkg/util"
	weka "github.com/weka/weka-operator/pkg/weka-k8s-api/api/v1alpha1"
	"github.com/weka/weka-operator/pkg/weka-k8s-api/api/v1alpha1/condition"
)

const (
	catalogIndexFsName   = ".indexfs"
	catalogIndexFsSize   = 500 * 1024 * 1024 * 1024
	catalogIndexFsThick  = 10 * 1024 * 1024 * 1024
	catalogEventPeriod   = 10 * time.Minute
	catalogCreatePeriod  = time.Minute
	catalogDestroyReason = "DestroyCatalogCluster"
)

type catalogGateContainer struct {
	Name          string
	ClusterID     *int
	Outdated      bool
	NumCores      int
	Running       bool
	ProcessUp     bool
	PendingReason string
}

type catalogGateInput struct {
	RotationEnabled bool
	// Containers holds only data-services containers that have a node.
	Containers []catalogGateContainer
}

// catalogLocalGate holds the checks that need no WEKA call; warn asks for the throttled event.
func catalogLocalGate(in catalogGateInput) (reason string, warn bool) {
	for _, c := range in.Containers {
		if c.NumCores != 1 {
			return fmt.Sprintf("%s has %d cores; catalog needs 1 - delete it to recreate at 1", c.Name, c.NumCores), true
		}
	}

	outdated := 0
	pending := ""
	for _, c := range in.Containers {
		if !c.Outdated {
			continue
		}
		outdated++
		if pending == "" && c.PendingReason != "" {
			pending = fmt.Sprintf("%s Pending: %s", c.Name, c.PendingReason)
		}
	}
	if outdated == 0 {
		return "", false
	}
	if !in.RotationEnabled {
		return fmt.Sprintf("%d data-services pods need the catalog size; turn on pod rotation", outdated), true
	}
	if pending != "" {
		return pending, false
	}
	return fmt.Sprintf("waiting for rotation of %d data-services pods", outdated), false
}

func catalogProcessGate(containers []catalogGateContainer) (reason string) {
	passing := 0
	var notReady []string
	for _, c := range containers {
		switch {
		case !c.Running:
			notReady = append(notReady, c.Name+" not Running")
		case !c.ProcessUp:
			notReady = append(notReady, c.Name+" DataService process not UP")
		default:
			passing++
		}
	}
	minContainers := config.Consts.FormCatalogClusterMinContainerCount
	if passing >= minContainers {
		return ""
	}

	msg := fmt.Sprintf("catalog needs at least %d ready data-services containers, have %d", minContainers, passing)
	if len(notReady) > 0 {
		msg += ": " + util.JoinCapped(notReady, ", ", 10)
	}
	return msg
}

type catalogDestroyNext int

const (
	catalogDestroyWait catalogDestroyNext = iota
	catalogDestroyDone
	catalogDestroyDisableIndexing
	catalogDestroyDeleteAll
)

func catalogDestroyAction(refusal services.CatalogRefusal) catalogDestroyNext {
	switch refusal {
	case services.CatalogRefusalNotSetup:
		return catalogDestroyDone
	case services.CatalogRefusalIndexingEnabled:
		return catalogDestroyDisableIndexing
	case services.CatalogRefusalMetadataNotEmpty:
		return catalogDestroyDeleteAll
	default:
		return catalogDestroyWait
	}
}

func (r *wekaClusterReconcilerLoop) catalogCreated() bool {
	return meta.IsStatusConditionTrue(r.cluster.Status.Conditions, condition.CondCatalogClusterCreated)
}

func (r *wekaClusterReconcilerLoop) ShouldDestroyCatalogCluster() bool {
	return !r.cluster.Spec.Catalog.IsEnabled() && r.catalogCreated()
}

func (r *wekaClusterReconcilerLoop) ShouldEnsureCatalogCluster() bool {
	return r.cluster.Spec.Catalog.IsEnabled()
}

func (r *wekaClusterReconcilerLoop) ShouldEnsureCatalogClusterReady() bool {
	return r.cluster.Spec.Catalog.IsEnabled() && r.catalogCreated()
}

func (r *wekaClusterReconcilerLoop) catalogWekaService() (services.WekaService, error) {
	container := discovery.SelectActiveContainer(r.containers)
	if container == nil {
		return nil, errors.New("no active container found")
	}
	return services.NewWekaService(r.ExecService, container), nil
}

func (r *wekaClusterReconcilerLoop) EnsureCatalogCluster(ctx context.Context) error {
	flags, err := r.featureFlags(ctx)
	if err != nil {
		return err
	}
	if !flags.CatalogWithoutFe {
		msg := fmt.Sprintf("image %s does not support catalog v2 (feature catalog_without_fe)", r.cluster.Spec.Image)
		_ = r.RecordEventThrottled(corev1.EventTypeWarning, "CatalogUnsupportedImage", consts.ActionEnsureCatalogCluster, msg, catalogEventPeriod) //nolint:errcheck // best-effort event
		return lifecycle.NewWaitError(errors.New(msg))
	}

	wekaService, err := r.catalogWekaService()
	if err != nil {
		return err
	}
	return r.ensureCatalog(ctx, wekaService)
}

func (r *wekaClusterReconcilerLoop) ensureCatalog(ctx context.Context, wekaService services.WekaService) error {
	logger := instrumentation.CurrentSpanLogger(ctx)

	hosts, setUp, err := wekaService.GetCatalogClusterStatus(ctx)
	if err != nil {
		return errors.Wrap(err, "failed to get catalog cluster status")
	}
	if setUp && len(hosts) > 0 {
		logger.Info("Catalog cluster already exists")
		return nil
	}

	err = r.catalogGate(ctx, wekaService)
	if err != nil {
		return err
	}

	// Each attempt flips Created True then False, and every status write queues a reconcile: unthrottled, a
	// create WEKA keeps refusing would loop back-to-back.
	if !r.Throttler.ShouldRun("catalogCreate", &throttling.ThrottlingSettings{Interval: catalogCreatePeriod, DisableRandomPreSetInterval: true}) {
		return lifecycle.NewWaitError(errors.New("waiting to retry the catalog create (once a minute)"))
	}

	logger.Info("Creating catalog cluster", "indexFs", catalogIndexFsName)
	err = wekaService.CreateFilesystem(ctx, catalogIndexFsName, "default", services.FSParams{
		TotalCapacity:             strconv.FormatInt(catalogIndexFsSize, 10),
		ThickProvisioningCapacity: strconv.FormatInt(catalogIndexFsThick, 10),
		ThinProvisioningEnabled:   true,
		IsEncrypted:               r.ShouldEncryptFs(),
		NoKmsEncryption:           r.IsInternalEncryptionEnabled(),
	})
	if err != nil {
		var fsExists *services.FilesystemExists
		if !errors.As(err, &fsExists) {
			return errors.Wrap(err, "failed to create catalog index filesystem")
		}
	}

	// The engine stores Created only after the step returns, and a conflicting write loses it; the sizing
	// path would then shrink the pods under a live catalog.
	err = r.setCatalogConditions(ctx, metav1.ConditionTrue, "CreateIssued", "", condition.CondCatalogClusterCreated)
	if err != nil {
		return err
	}

	err = wekaService.CreateCatalogCluster(ctx, catalogIndexFsName)
	var catalogErr *services.CatalogError
	if errors.As(err, &catalogErr) {
		if catalogErr.Refusal == services.CatalogRefusalAlreadySetup {
			return nil
		}
		return lifecycle.NewWaitError(errors.New(catalogErr.Msg))
	}
	if err != nil {
		// WEKA may have created it: keep Created (an expected error skips the engine's write); the ready step
		// resets it if there is no catalog.
		err = errors.Wrap(err, "failed to create catalog cluster")
		_ = r.RecordEventThrottled(corev1.EventTypeWarning, "CatalogCreateFailed", consts.ActionEnsureCatalogCluster, err.Error(), catalogEventPeriod) //nolint:errcheck // best-effort event
		return lifecycle.NewExpectedError(err)
	}

	logger.SetStatus(codes.Ok, "Catalog cluster ensured")
	return nil
}

func (r *wekaClusterReconcilerLoop) catalogGate(ctx context.Context, wekaService services.WekaService) error {
	in := catalogGateInput{RotationEnabled: podRotationEnabled(ctx, r.cluster)}
	for _, c := range discovery.SelectContainersByRole(r.containers, weka.WekaContainerModeDataServices) {
		if c.GetNodeAffinity() == "" || rotationExempt(c) {
			continue
		}
		pod, err := r.podOf(ctx, c)
		if err != nil {
			return err
		}
		gc := catalogGateContainer{
			Name:      c.Name,
			ClusterID: c.Status.ClusterContainerID,
			Outdated:  catalogPodOutdated(c, pod),
			NumCores:  c.Spec.NumCores,
			Running:   c.Status.Status == weka.Running,
		}
		if !gc.Running && gc.Outdated {
			gc.PendingReason = pendingPodReason(pod)
		}
		in.Containers = append(in.Containers, gc)
	}
	// r.containers is shuffled by SelectActiveContainer; the wait reasons below become the condition message.
	slices.SortFunc(in.Containers, func(a, b catalogGateContainer) int { return strings.Compare(a.Name, b.Name) })

	if reason, warn := catalogLocalGate(in); reason != "" {
		if warn {
			_ = r.RecordEventThrottled(corev1.EventTypeWarning, "CatalogWaiting", consts.ActionEnsureCatalogCluster, reason, catalogEventPeriod) //nolint:errcheck // best-effort event
		}
		return lifecycle.NewWaitError(errors.New(reason))
	}

	processes, err := wekaService.ListProcesses(ctx, services.ProcessListOptions{})
	if err != nil {
		return errors.Wrap(err, "failed to list processes")
	}
	upContainers := map[int]bool{}
	for i := range processes {
		p := &processes[i]
		if p.Status != "UP" || !slices.ContainsFunc(p.Roles, func(role string) bool { return strings.Contains(strings.ToUpper(role), "DATASERV") }) {
			continue
		}
		if id, idErr := p.ContainerId(); idErr == nil {
			upContainers[id] = true
		}
	}
	for i := range in.Containers {
		if id := in.Containers[i].ClusterID; id != nil {
			in.Containers[i].ProcessUp = upContainers[*id]
		}
	}

	if reason := catalogProcessGate(in.Containers); reason != "" {
		return lifecycle.NewWaitError(errors.New(reason))
	}
	return nil
}

// catalogPodOutdated also checks the pod annotation: Status.PodOutdated is set asynchronously
// by the container controller, after the catalog spec change.
func catalogPodOutdated(c *weka.WekaContainer, pod *corev1.Pod) bool {
	return c.Status.PodOutdated || (pod != nil && pod.Annotations[consts.CatalogSizedAnnotation] != "true")
}

func pendingPodReason(pod *corev1.Pod) string {
	if pod == nil || pod.Status.Phase != corev1.PodPending {
		return ""
	}

	if cond := utils.PodUnschedulableCondition(pod); cond != nil {
		return cond.Message
	}
	return ""
}

func (r *wekaClusterReconcilerLoop) EnsureCatalogClusterReady(ctx context.Context) error {
	wekaService, err := r.catalogWekaService()
	if err != nil {
		return err
	}
	return r.ensureCatalogReady(ctx, wekaService)
}

func (r *wekaClusterReconcilerLoop) ensureCatalogReady(ctx context.Context, wekaService services.WekaService) error {
	logger := instrumentation.CurrentSpanLogger(ctx)

	hosts, setUp, err := wekaService.GetCatalogClusterStatus(ctx)
	if err != nil {
		return errors.Wrap(err, "failed to get catalog cluster status")
	}
	notSetUp := lifecycle.NewWaitError(errors.New("catalog cluster is not set up"))
	if !setUp {
		// Created may have been saved before a create that never happened; reset it so Ensure runs again.
		err = r.setCatalogConditions(ctx, metav1.ConditionFalse, "NotSetUp", "", condition.CondCatalogClusterCreated, condition.CondCatalogConfigured)
		if err != nil {
			return err
		}
		return notSetUp
	}
	if len(hosts) == 0 {
		return notSetUp
	}

	var notReady []string
	for _, h := range hosts {
		if h.Memory == "UP" && h.MemoryReason == "NONE" && h.MemoryMapped == h.MemoryTarget {
			continue
		}
		notReady = append(notReady, fmt.Sprintf("%s memory %s/%s, %d/%d MiB mapped",
			h.Hostname, h.Memory, h.MemoryReason, h.MemoryMapped>>20, h.MemoryTarget>>20))
	}
	if len(notReady) > 0 {
		return lifecycle.NewWaitError(fmt.Errorf("catalog hosts not ready: %s (%d of %d)", notReady[0], len(notReady), len(hosts)))
	}

	logger.SetStatus(codes.Ok, "Catalog cluster ready")
	return nil
}

// ShouldEnsureCatalogConfig compares the spec with the hash stored on CatalogConfigured, as the NFS ip ranges do:
// a change made with the WEKA CLI is not detected. It waits for Ready because the config turns indexing on.
func (r *wekaClusterReconcilerLoop) ShouldEnsureCatalogConfig() bool {
	return r.ShouldEnsureCatalogClusterReady() &&
		meta.IsStatusConditionTrue(r.cluster.Status.Conditions, condition.CondCatalogClusterReady) &&
		getConditionConfigHash(r.cluster.Status.Conditions, condition.CondCatalogConfigured) != catalogConfigHash(r.cluster.Spec.Catalog)
}

func catalogConfigHash(cfg *weka.CatalogConfig) string {
	ret := cfg.Retention
	key := fmt.Sprintf("%s,%d,%d,%d,%d,%t", cfg.IndexInterval, *ret.KeepHourly, *ret.KeepDaily, *ret.KeepWeekly, *ret.KeepMonthly, cfg.PauseIngestion)
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

func (r *wekaClusterReconcilerLoop) EnsureCatalogConfig(ctx context.Context) error {
	wekaService, err := r.catalogWekaService()
	if err != nil {
		return err
	}
	return r.ensureCatalogConfig(ctx, wekaService)
}

func (r *wekaClusterReconcilerLoop) ensureCatalogConfig(ctx context.Context, wekaService services.WekaService) error {
	cfg := r.cluster.Spec.Catalog
	err := wekaService.UpdateCatalogConfig(ctx, cfg)
	var catalogErr *services.CatalogError
	if errors.As(err, &catalogErr) {
		_ = r.RecordEventThrottledKeyed(corev1.EventTypeWarning, "CatalogConfigRejected", catalogConfigHash(cfg), consts.ActionEnsureCatalogConfig, catalogErr.Msg, catalogEventPeriod) //nolint:errcheck // best-effort event
		if setErr := r.setCatalogConditions(ctx, metav1.ConditionFalse, "Rejected", catalogErr.Msg, condition.CondCatalogConfigured); setErr != nil {
			return setErr
		}
		return lifecycle.NewWaitError(errors.New(catalogErr.Msg))
	}
	if err != nil {
		return errors.Wrap(err, "failed to update catalog config")
	}

	return r.setCatalogConditions(ctx, metav1.ConditionTrue, "Configured", catalogConfigHash(cfg), condition.CondCatalogConfigured)
}

func (r *wekaClusterReconcilerLoop) DestroyCatalogCluster(ctx context.Context) error {
	wekaService, err := r.catalogWekaService()
	if err != nil {
		return err
	}
	return r.destroyCatalog(ctx, wekaService)
}

func (r *wekaClusterReconcilerLoop) destroyCatalog(ctx context.Context, wekaService services.WekaService) error {
	logger := instrumentation.CurrentSpanLogger(ctx)

	// Saved before any destroy command: if a re-enable lands mid-destroy, Ready False makes the ready step re-check
	// (and recreate) the catalog, and Configured False re-applies its config.
	if err := r.setCatalogConditions(ctx, metav1.ConditionFalse, catalogDestroyReason, "", condition.CondCatalogClusterReady, condition.CondCatalogConfigured); err != nil {
		return err
	}

	logger.Info("Destroying catalog cluster")
	err := wekaService.DestroyCatalogCluster(ctx)
	if err == nil {
		return r.catalogDestroyed(ctx)
	}

	var catalogErr *services.CatalogError
	if !errors.As(err, &catalogErr) {
		return errors.Wrap(err, "failed to destroy catalog cluster")
	}

	wait := lifecycle.NewWaitError(errors.New(catalogErr.Msg))
	switch catalogDestroyAction(catalogErr.Refusal) {
	case catalogDestroyDone:
		return r.catalogDestroyed(ctx)
	case catalogDestroyDisableIndexing:
		logger.Info("Disabling catalog indexing before destroy")
		r.catalogDestroyEvent(catalogErr, "disabling catalog indexing")
		if err := wekaService.SetCatalogIndexing(ctx, false); err != nil {
			return errors.Wrap(err, "failed to disable catalog indexing")
		}
		return wait
	case catalogDestroyDeleteAll:
		// From the second pass on no status write precedes delete-all, so nothing else catches a re-enable that
		// landed after this reconcile's cached read.
		latest := &weka.WekaCluster{}
		if err := r.Manager.GetAPIReader().Get(ctx, client.ObjectKeyFromObject(r.cluster), latest); err != nil {
			return errors.Wrap(err, "failed to get cluster (uncached)")
		}
		if latest.Spec.Catalog.IsEnabled() {
			return lifecycle.NewWaitError(errors.New("catalog re-enabled; not issuing delete-all"))
		}
		logger.Info("Deleting all catalog metadata before destroy")
		r.catalogDestroyEvent(catalogErr, "deleting all catalog metadata")
		err := wekaService.DeleteAllCatalogMetadata(ctx)
		var deleteErr *services.CatalogError
		taskRunning := errors.As(err, &deleteErr) && deleteErr.Refusal == services.CatalogRefusalTaskRunning
		if err != nil && !taskRunning {
			return errors.Wrap(err, "failed to delete all catalog metadata")
		}
		return wait
	default:
		r.catalogDestroyEvent(catalogErr, "waiting for WEKA")
		return wait
	}
}

func (r *wekaClusterReconcilerLoop) catalogDestroyEvent(catalogErr *services.CatalogError, step string) {
	cause := strconv.Itoa(int(catalogErr.Refusal))
	_ = r.RecordEventThrottledKeyed(corev1.EventTypeNormal, "CatalogDestroying", cause, consts.ActionDestroyCatalogCluster, step+": "+catalogErr.Msg, catalogEventPeriod) //nolint:errcheck // best-effort event
}

func (r *wekaClusterReconcilerLoop) catalogDestroyed(ctx context.Context) error {
	err := r.setCatalogConditions(ctx, metav1.ConditionFalse, catalogDestroyReason, "",
		condition.CondCatalogClusterCreated, condition.CondCatalogClusterReady, condition.CondCatalogConfigured)
	if err != nil {
		return err
	}
	_ = r.RecordEvent(corev1.EventTypeNormal, "CatalogDestroyed", consts.ActionDestroyCatalogCluster, "catalog cluster destroyed; data-services pods will shrink") //nolint:errcheck // best-effort event
	return nil
}

func (r *wekaClusterReconcilerLoop) setCatalogConditions(ctx context.Context, status metav1.ConditionStatus, reason, message string, types ...string) error {
	changed := false
	for _, t := range types {
		changed = meta.SetStatusCondition(&r.cluster.Status.Conditions, metav1.Condition{
			Type:    t,
			Status:  status,
			Reason:  reason,
			Message: message,
		}) || changed
	}
	if !changed {
		return nil
	}
	return r.getClient().Status().Update(ctx, r.cluster)
}
