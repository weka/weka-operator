package services

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/weka/go-weka-observability/instrumentation"
	weka "github.com/weka/weka-operator/pkg/weka-k8s-api/api/v1alpha1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/weka/weka-operator/internal/config"
	"github.com/weka/weka-operator/internal/consts"
	"github.com/weka/weka-operator/pkg/util"
)

const (
	// settingsWaitTimeout bounds the wait for the very first resolution, before anything is known
	// about the configuration. It only covers the startup race between reconcilers beginning and
	// RunSettings completing its first pass; once an attempt has been made, callers never wait.
	settingsWaitTimeout = 60 * time.Second
	// settingsRefreshInterval re-resolves in the background. The policy reconciler pushes on every
	// change, so this is a safety net: without it, a configuration that failed to resolve would
	// stay unusable until someone happened to edit a policy.
	settingsRefreshInterval = 30 * time.Second
)

var settings = newSettingsService()

// DriversSettings holds the operator-wide settings for building and distributing drivers.
type DriversSettings struct {
	// ForceBuilderCli takes the weka CLI from the builder image regardless of what the cluster
	// image's feature flags report.
	ForceBuilderCli bool
}

// PodRotationSettings holds the operator-wide settings for pod rotation.
type PodRotationSettings struct {
	// Enabled turns on pod rotation when pod-affecting config changes.
	Enabled bool
}

// CosiSettings holds the operator-wide settings for the weka-cosi deployment.
type CosiSettings struct {
	// InstallationEnabled falls back to the operator's COSI_INSTALLATION_ENABLED when the policy leaves it unset.
	InstallationEnabled bool
}

// CsiSettings holds the operator-wide settings for the embedded CSI deployment.
//
// Garbage collection is deliberately absent: it is already configurable per client through
// spec.csiConfig.advanced.skipGarbageCollection, and duplicating it here would mean two sources
// for one behaviour.
type CsiSettings struct {
	// InstallationEnabled falls back to the operator's CSI_INSTALLATION_ENABLED when the policy leaves it unset.
	InstallationEnabled bool
	// MetricsEnabled turns the Prometheus endpoints of the controller, the node plugin and the
	// controller sidecars on or off, along with the ports they bind.
	MetricsEnabled bool
	// FsGroupPolicy is written to the CSIDriver object. Immutable in Kubernetes, so it only takes
	// effect on an install whose CSIDriver has been removed.
	FsGroupPolicy storagev1.FSGroupPolicy
	// ManageNfsPermissions lets the CSI plugin create NFS client groups, rules and exports for
	// useNfs clients instead of leaving them to the WEKA cluster admin.
	ManageNfsPermissions bool
	// StatsFreshness is the age up to which container stats decide the accessible label.
	StatsFreshness time.Duration
	// UnknownTimeout is how long an unreachable node keeps its accessible label as it is.
	UnknownTimeout time.Duration
	// SystemicFailureThreshold is the percentage of unreachable nodes at which failures are treated as systemic.
	SystemicFailureThreshold int
}

// ContainerHealthSettings holds the operator-wide settings for WekaContainer status reporting.
type ContainerHealthSettings struct {
	// UnreachableTimeout is how long a container's status is kept while the operator cannot reach it,
	// before it is set to Unknown.
	UnreachableTimeout time.Duration
}

// SchedulingSettings holds the operator-wide settings for where operator-managed pods may run.
type SchedulingSettings struct {
	// TolerateCordon lets clients and the node-local pods they depend on keep running and keep
	// being created on a cordoned node. It does not apply to backends.
	TolerateCordon     bool
	ClientsTolerateAll bool
	// BackendsTolerateCordon is the same for WekaCluster containers and everything they need.
	BackendsTolerateCordon bool
	// BackendsDrainAnnotation is the node annotation that drains backends; empty disables draining.
	BackendsDrainAnnotation string
}

// CordonTolerant reports whether client-lifecycle pods may run on cordoned nodes.
func (s SchedulingSettings) CordonTolerant() bool {
	return s.TolerateCordon || s.ClientsTolerateAll
}

// NodeAgentSettings holds the operator-wide settings of the node-agent DaemonSet.
type NodeAgentSettings struct {
	UpdateStrategy appsv1.DaemonSetUpdateStrategy
	Resources      corev1.ResourceRequirements
	Tolerations    []corev1.Toleration
	NodeSelector   map[string]string
	Affinity       corev1.Affinity
	// PersistencePath is the host directory behind the agent's persistent state; the agent mounts its
	// shared subdirectory. Empty unless configured: the node-agent DaemonSet then derives it from the nodes' discovered OS.
	PersistencePath string
	// KubeletPath locates the kubelet device-plugins directory, mounted only when the device plugin is enabled.
	KubeletPath         string
	DevicePluginEnabled bool
}

// LeaderElectionSettings holds the lease timings of the operator manager, read once at startup.
type LeaderElectionSettings struct {
	LeaseDuration time.Duration
	RenewDeadline time.Duration
	RetryPeriod   time.Duration
}

// ConfigurationSettings is the effective operator-wide configuration: built-in defaults with any
// configuration WekaPolicy applied over them. Every field is a resolved value, never a pointer, so
// callers never repeat the nil-means-default decision.
type ConfigurationSettings struct {
	Drivers     DriversSettings
	Csi         CsiSettings
	Cosi        CosiSettings
	Scheduling  SchedulingSettings
	PodRotation PodRotationSettings
	// NodeAgent is the node-agent DaemonSet configuration.
	NodeAgent       NodeAgentSettings
	LeaderElection  LeaderElectionSettings
	ContainerHealth ContainerHealthSettings
}

// DefaultConfigurationSettings returns the built-in defaults, which apply when no configuration
// WekaPolicy exists.
func DefaultConfigurationSettings() ConfigurationSettings {
	return ConfigurationSettings{
		Drivers: DriversSettings{
			ForceBuilderCli: false,
		},
		Cosi: CosiSettings{InstallationEnabled: config.Config.Cosi.Enabled},
		Csi: CsiSettings{
			InstallationEnabled:      config.Config.Csi.Enabled,
			MetricsEnabled:           true,
			FsGroupPolicy:            storagev1.FileFSGroupPolicy,
			ManageNfsPermissions:     false,
			StatsFreshness:           2 * time.Minute,
			UnknownTimeout:           5 * time.Minute,
			SystemicFailureThreshold: 80,
		},
		Scheduling: SchedulingSettings{
			TolerateCordon:          false,
			BackendsDrainAnnotation: consts.AnnotationDrainBackends,
		},
		PodRotation: PodRotationSettings{
			Enabled: false,
		},
		NodeAgent: defaultNodeAgentSettings(),
		LeaderElection: LeaderElectionSettings{
			LeaseDuration: 15 * time.Second,
			RenewDeadline: 10 * time.Second,
			RetryPeriod:   2 * time.Second,
		},
		ContainerHealth: ContainerHealthSettings{
			UnreachableTimeout: 5 * time.Minute,
		},
	}
}

func defaultNodeAgentSettings() NodeAgentSettings {
	maxSurge := intstr.FromInt32(0)
	maxUnavailable := intstr.FromString("100%")
	return NodeAgentSettings{
		UpdateStrategy: appsv1.DaemonSetUpdateStrategy{
			Type: appsv1.RollingUpdateDaemonSetStrategyType,
			RollingUpdate: &appsv1.RollingUpdateDaemonSet{
				MaxSurge:       &maxSurge,
				MaxUnavailable: &maxUnavailable,
			},
		},
		Resources: corev1.ResourceRequirements{
			Limits: corev1.ResourceList{
				corev1.ResourceCPU:              resource.MustParse("1000m"),
				corev1.ResourceMemory:           resource.MustParse("1024Mi"),
				corev1.ResourceEphemeralStorage: resource.MustParse("400Mi"),
			},
			Requests: corev1.ResourceList{
				corev1.ResourceCPU:              resource.MustParse("50m"),
				corev1.ResourceMemory:           resource.MustParse("64Mi"),
				corev1.ResourceEphemeralStorage: resource.MustParse("100Mi"),
			},
		},
		Tolerations: []corev1.Toleration{{Operator: corev1.TolerationOpExists}},
		Affinity: corev1.Affinity{
			NodeAffinity: &corev1.NodeAffinity{
				RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
					NodeSelectorTerms: []corev1.NodeSelectorTerm{{
						MatchExpressions: []corev1.NodeSelectorRequirement{
							{Key: "kubernetes.io/arch", Operator: corev1.NodeSelectorOpIn, Values: []string{"amd64", "arm64"}},
							{Key: "kubernetes.io/os", Operator: corev1.NodeSelectorOpIn, Values: []string{"linux"}},
						},
					}},
				},
			},
		},
		KubeletPath: "/var/lib/kubelet",
	}
}

// SettingsFromPayload applies a configuration payload over the built-in defaults. A nil payload, a
// nil section or a nil field each keep the default, so an unset field stays distinguishable from
// an explicit false.
func SettingsFromPayload(payload *weka.ConfigurationPayload) ConfigurationSettings {
	resolved := DefaultConfigurationSettings()
	if payload == nil {
		return resolved
	}

	if payload.Drivers != nil && payload.Drivers.ForceBuilderCli != nil {
		resolved.Drivers.ForceBuilderCli = *payload.Drivers.ForceBuilderCli
	}

	if payload.Cosi != nil && payload.Cosi.InstallationEnabled != nil {
		resolved.Cosi.InstallationEnabled = *payload.Cosi.InstallationEnabled
	}

	if payload.Csi != nil {
		if payload.Csi.InstallationEnabled != nil {
			resolved.Csi.InstallationEnabled = *payload.Csi.InstallationEnabled
		}
		if payload.Csi.MetricsEnabled != nil {
			resolved.Csi.MetricsEnabled = *payload.Csi.MetricsEnabled
		}
		if payload.Csi.FsGroupPolicy != nil {
			resolved.Csi.FsGroupPolicy = storagev1.FSGroupPolicy(*payload.Csi.FsGroupPolicy)
		}
		if payload.Csi.ManageNfsPermissions != nil {
			resolved.Csi.ManageNfsPermissions = *payload.Csi.ManageNfsPermissions
		}
		if payload.Csi.StatsFreshness != nil {
			resolved.Csi.StatsFreshness = payload.Csi.StatsFreshness.Duration
		}
		if payload.Csi.UnknownTimeout != nil {
			resolved.Csi.UnknownTimeout = payload.Csi.UnknownTimeout.Duration
		}
		if payload.Csi.SystemicFailureThreshold != nil {
			resolved.Csi.SystemicFailureThreshold = int(*payload.Csi.SystemicFailureThreshold)
		}
	}

	if payload.Scheduling != nil && payload.Scheduling.TolerateCordon != nil {
		resolved.Scheduling.TolerateCordon = *payload.Scheduling.TolerateCordon
	}
	if payload.Scheduling != nil && payload.Scheduling.ClientsTolerateAll != nil {
		resolved.Scheduling.ClientsTolerateAll = *payload.Scheduling.ClientsTolerateAll
	}
	if s := payload.Scheduling; s != nil {
		if s.BackendsTolerateCordon != nil {
			resolved.Scheduling.BackendsTolerateCordon = *s.BackendsTolerateCordon
		}
		if s.BackendsDrainAnnotation != nil {
			resolved.Scheduling.BackendsDrainAnnotation = *s.BackendsDrainAnnotation
		}
	}

	if payload.ContainerHealth != nil && payload.ContainerHealth.UnreachableTimeout != nil {
		resolved.ContainerHealth.UnreachableTimeout = payload.ContainerHealth.UnreachableTimeout.Duration
	}

	if payload.PodRotation != nil && payload.PodRotation.Enabled != nil {
		resolved.PodRotation.Enabled = *payload.PodRotation.Enabled
	}

	if payload.NodeAgent != nil {
		applyNodeAgent(&resolved.NodeAgent, payload.NodeAgent)
	}

	if le := payload.LeaderElection; le != nil {
		if le.LeaseDuration != nil {
			resolved.LeaderElection.LeaseDuration = le.LeaseDuration.Duration
		}
		if le.RenewDeadline != nil {
			resolved.LeaderElection.RenewDeadline = le.RenewDeadline.Duration
		}
		if le.RetryPeriod != nil {
			resolved.LeaderElection.RetryPeriod = le.RetryPeriod.Duration
		}
	}

	return resolved
}

func applyNodeAgent(resolved *NodeAgentSettings, spec *weka.NodeAgentSpec) {
	if spec.UpdateStrategy != nil {
		resolved.UpdateStrategy = *spec.UpdateStrategy
	}
	if spec.Resources != nil {
		resolved.Resources = *spec.Resources
	}
	if spec.Tolerations != nil {
		resolved.Tolerations = spec.Tolerations
	}
	if spec.NodeSelector != nil {
		resolved.NodeSelector = spec.NodeSelector
	}
	if spec.Affinity != nil {
		resolved.Affinity = *spec.Affinity
	}
	if spec.PersistencePath != nil {
		resolved.PersistencePath = *spec.PersistencePath
	}
	if spec.KubeletPath != nil {
		resolved.KubeletPath = *spec.KubeletPath
	}
	if spec.DevicePlugin != nil && spec.DevicePlugin.Enabled != nil {
		resolved.DevicePluginEnabled = *spec.DevicePlugin.Enabled
	}
}

// GetSettings returns the effective operator-wide configuration.
//
// It blocks until the configuration has been resolved, and panics if that has not happened within
// settingsWaitTimeout or before ctx is done. There is deliberately no error return and no fallback:
// a caller cannot sensibly proceed on a guess, and serving built-in defaults in place of a
// configuration that exists but cannot be read is how an operator silently changes behaviour
// across a restart. Callers run inside reconcilers, where controller-runtime recovers the panic
// into an error and a requeue.
func GetSettings(ctx context.Context) ConfigurationSettings {
	return settings.get(ctx)
}

// TryGetSettings returns the configuration without waiting or panicking: ok is false while it is unresolved,
// and err says why once a resolution has failed. Only for callers whose built-in default is a safe no-op.
func TryGetSettings() (resolved ConfigurationSettings, ok bool, err error) {
	return settings.snapshot()
}

// RefreshSettings re-resolves the configuration immediately and reports whether the result is
// usable. The WekaPolicy controller calls it on every change, and reports the error on the object.
func RefreshSettings(ctx context.Context, c client.Reader) error {
	return settings.refresh(ctx, c)
}

// RunSettings resolves the configuration and keeps it current until ctx is done. It must be
// started before reconcilers can make progress, since GetSettings blocks until the first
// successful resolution.
func RunSettings(ctx context.Context, c client.Reader) {
	settings.run(ctx, c)
}

type settingsService struct {
	lock     sync.RWMutex
	resolved ConfigurationSettings
	// ready is closed once resolved holds a usable value, and replaced with a fresh open channel
	// whenever the configuration stops being resolvable.
	ready chan struct{}
	// attempted is closed after the first resolution finishes, whatever its outcome. It separates
	// "nothing has tried yet" from "we tried and it is not usable", which is the difference
	// between waiting and failing immediately.
	attempted chan struct{}
	// lastErr is why the most recent resolution failed, reported to callers that cannot proceed.
	lastErr error
}

func newSettingsService() *settingsService {
	return &settingsService{
		ready:     make(chan struct{}),
		attempted: make(chan struct{}),
	}
}

// snapshot reports the current settings and whether they are usable.
func (s *settingsService) snapshot() (ConfigurationSettings, bool, error) {
	s.lock.RLock()
	defer s.lock.RUnlock()

	select {
	case <-s.ready:
		return s.resolved, true, nil
	default:
		return ConfigurationSettings{}, false, s.lastErr
	}
}

func (s *settingsService) get(ctx context.Context) ConfigurationSettings {
	if resolved, ok, _ := s.snapshot(); ok {
		return resolved
	}

	s.lock.RLock()
	ready, attempted := s.ready, s.attempted
	s.lock.RUnlock()

	// A resolution has already run and the configuration is not usable. Waiting cannot change
	// that, and callers run on a shared pool of reconcile workers - parking one for the full
	// timeout would starve every other object the controller serves.
	select {
	case <-attempted:
		return s.resolvedOrPanic()
	default:
	}

	// Nothing has been resolved yet: this is the startup race between reconcilers starting and
	// the first resolution finishing, and it is the only case worth waiting out.
	timeout := time.NewTimer(settingsWaitTimeout)
	defer timeout.Stop()

	select {
	case <-ready:
		return s.resolvedOrPanic()
	case <-attempted:
		return s.resolvedOrPanic()
	case <-ctx.Done():
		panic(fmt.Sprintf("operator configuration is not resolved and the context ended while waiting: %v", ctx.Err()))
	case <-timeout.C:
		panic(fmt.Sprintf("operator configuration was still unresolved after %s; check the configuration WekaPolicy in the operator namespace", settingsWaitTimeout))
	}
}

// resolvedOrPanic returns the settings if they are usable, and otherwise panics naming why. The
// panic carries the resolution error rather than a generic timeout, so the log points straight at
// the offending policy.
func (s *settingsService) resolvedOrPanic() ConfigurationSettings {
	resolved, ok, err := s.snapshot()
	if ok {
		return resolved
	}
	panic(fmt.Sprintf("operator configuration is unavailable: %v; check the configuration WekaPolicy in the operator namespace", err))
}

func (s *settingsService) run(ctx context.Context, c client.Reader) {
	_ = s.refresh(ctx, c) //nolint:errcheck // logged by the resolver; the ticker below retries

	ticker := time.NewTicker(settingsRefreshInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			_ = s.refresh(ctx, c) //nolint:errcheck // logged by the resolver; the next tick retries
		}
	}
}

func (s *settingsService) refresh(ctx context.Context, c client.Reader) error {
	resolved, err := ResolveConfigurationSettings(ctx, c)
	if err != nil {
		s.markUnresolved(err)
	} else {
		s.store(&resolved)
	}

	s.lock.Lock()
	select {
	case <-s.attempted:
	default:
		close(s.attempted)
	}
	s.lock.Unlock()

	return err
}

func (s *settingsService) store(resolved *ConfigurationSettings) {
	s.lock.Lock()
	defer s.lock.Unlock()

	s.resolved = *resolved
	s.lastErr = nil
	select {
	case <-s.ready:
	default:
		close(s.ready)
	}
}

// markUnresolved makes subsequent callers block again. The previous value is deliberately dropped
// rather than kept as a fallback: holding a last-known-good value is what makes a running operator
// behave differently from a restarted one.
func (s *settingsService) markUnresolved(cause error) {
	s.lock.Lock()
	defer s.lock.Unlock()

	s.lastErr = cause
	select {
	case <-s.ready:
		s.ready = make(chan struct{})
	default:
	}
}

// ResolveConfigurationSettings reads the configuration WekaPolicy from the operator's own
// namespace. These are install-wide settings, so a policy in a tenant namespace must not shadow
// them.
//
// An error means no single valid configuration could be derived and nothing should be served.
// Finding no configuration policy at all is not an error: nobody asked for anything, so the
// built-in defaults are the answer.
func ResolveConfigurationSettings(ctx context.Context, c client.Reader) (ConfigurationSettings, error) {
	ctx, logger := instrumentation.CreateLogSpan(ctx, "ResolveConfigurationSettings")
	defer logger.End()

	namespace, err := util.GetPodNamespace()
	if err != nil {
		logger.Error(err, "Cannot resolve the operator namespace, configuration is unavailable")
		return ConfigurationSettings{}, err
	}
	return LoadConfigurationSettings(ctx, c, namespace)
}

// LoadConfigurationSettings is ResolveConfigurationSettings for a caller that runs outside the operator
// pod and names the operator namespace itself.
func LoadConfigurationSettings(ctx context.Context, c client.Reader, namespace string) (ConfigurationSettings, error) {
	ctx, logger := instrumentation.CreateLogSpan(ctx, "LoadConfigurationSettings")
	defer logger.End()

	policyList := &weka.WekaPolicyList{}
	if err := c.List(ctx, policyList, &client.ListOptions{Namespace: namespace}); err != nil {
		logger.Error(err, "Failed to list WekaPolicies, configuration is unavailable", "namespace", namespace)
		return ConfigurationSettings{}, err
	}

	var matches []*weka.ConfigurationPayload
	var names []string
	for i := range policyList.Items {
		policy := &policyList.Items[i]
		if policy.Spec.Payload.Configuration == nil {
			// not a configuration policy; a malformed policy of some other kind is that
			// controller's problem, not ours
			continue
		}

		// the policy controller refuses a payload combination GetType cannot resolve, so honouring
		// it here would apply settings from an object that is not running
		if _, _, typeErr := policy.GetType(); typeErr != nil {
			logger.Error(typeErr, "Configuration WekaPolicy is not usable, configuration is unavailable",
				"namespace", namespace, "policy", policy.Name)
			return ConfigurationSettings{}, typeErr
		}

		matches = append(matches, policy.Spec.Payload.Configuration)
		names = append(names, policy.Name)
	}

	switch len(matches) {
	case 0:
		return DefaultConfigurationSettings(), nil
	case 1:
		// SettingsFromPayload copies the values out, so nothing aliases the informer cache
		return SettingsFromPayload(matches[0]), nil
	default:
		err := fmt.Errorf("found %d configuration WekaPolicies (%v) in namespace %s, expected at most one", len(matches), names, namespace)
		logger.Error(err, "Cannot choose between configuration WekaPolicies, configuration is unavailable")
		return ConfigurationSettings{}, err
	}
}
