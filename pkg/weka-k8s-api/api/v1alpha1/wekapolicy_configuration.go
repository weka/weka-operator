package v1alpha1

import (
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ConfigurationPayload defines the parameters for the configuration policy: operator-wide settings
type ConfigurationPayload struct {
	// Csi configures the embedded CSI deployment.
	Csi *CsiSpec `json:"csi,omitempty"`
	// Cosi configures the weka-cosi COSI driver deployment (Tech Preview).
	Cosi *CosiSpec `json:"cosi,omitempty"`
	// Drivers configures the drivers build and distribution.
	Drivers *DriversSpec `json:"drivers,omitempty"`
	// Scheduling configures scheduling behavior of operator-managed pods.
	Scheduling *SchedulingSpec `json:"scheduling,omitempty"`
	// PodRotation sets the operator-wide default for replacing pods whose pod-affecting spec changed.
	PodRotation *PodRotationSpec `json:"podRotation,omitempty"`
	// NodeAgent configures the node-agent DaemonSet the operator deploys on every node.
	NodeAgent *NodeAgentSpec `json:"nodeAgent,omitempty"`
	// LeaderElection configures the leader-election lease timings of the operator manager.
	LeaderElection *LeaderElectionSpec `json:"leaderElection,omitempty"`
	// ContainerHealth configures how the operator reports WekaContainers it cannot reach.
	ContainerHealth *ContainerHealthSpec `json:"containerHealth,omitempty"`
}

// ContainerHealthSpec groups settings of WekaContainer status reporting
type ContainerHealthSpec struct {
	// UnreachableTimeout is how old the last successful weka local ps of a container may be when the operator
	// hits an API server / exec channel failure (an exec that runs past its own timeout is not one), before the
	// status is set to Unknown.
	// Applies only to containers running WEKA processes. A healthy container is read about every 30s, so the
	// minimum leaves room for several reads. Default is 5m.
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:Pattern="^(0|([0-9]+(\\.[0-9]+)?(ns|us|µs|ms|s|m|h))+)$"
	// +kubebuilder:validation:XValidation:rule="duration(self) >= duration('2m')",message="must be at least 2m"
	UnreachableTimeout *metav1.Duration `json:"unreachableTimeout,omitempty"`
}

// LeaderElectionSpec groups the leader-election lease timings of the operator manager. They are read only
// when the operator pod starts, so a change applies after the operator pod restarts. They must satisfy
// leaseDuration (rounded down to whole seconds) > renewDeadline > 1.2 × retryPeriod > 0, otherwise the operator logs an error and starts with the defaults.
type LeaderElectionSpec struct {
	// LeaseDuration is how long non-leaders wait before trying to take over the lease. Default is 15s.
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:Pattern="^(0|([0-9]+(\\.[0-9]+)?(ns|us|µs|ms|s|m|h))+)$"
	LeaseDuration *metav1.Duration `json:"leaseDuration,omitempty"`
	// RenewDeadline is how long the leader keeps retrying to renew the lease before giving up leadership
	// and exiting. Default is 10s.
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:Pattern="^(0|([0-9]+(\\.[0-9]+)?(ns|us|µs|ms|s|m|h))+)$"
	RenewDeadline *metav1.Duration `json:"renewDeadline,omitempty"`
	// RetryPeriod is how long clients wait between lease acquire and renew attempts. Default is 2s.
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:Pattern="^(0|([0-9]+(\\.[0-9]+)?(ns|us|µs|ms|s|m|h))+)$"
	RetryPeriod *metav1.Duration `json:"retryPeriod,omitempty"`
}

// PodRotationSpec groups settings of config-change pod rotation
type PodRotationSpec struct {
	// Enabled makes WekaClusters without spec.overrides.podRotation replace outdated pods one at a time. False by default.
	Enabled *bool `json:"enabled,omitempty"`
}

// CsiSpec groups settings of the embedded CSI deployment
type CsiSpec struct {
	// InstallationEnabled controls whether the operator installs CSI for WekaClients. When unset, the operator's
	// CSI_INSTALLATION_ENABLED setting applies.
	InstallationEnabled *bool `json:"installationEnabled,omitempty"`
	// MetricsEnabled controls the Prometheus metrics endpoints of the CSI controller, the CSI node
	// plugin and the controller sidecars. Enabled by default.
	MetricsEnabled *bool `json:"metricsEnabled,omitempty"`
	// FsGroupPolicy sets fsGroupPolicy on the CSIDriver object, which decides whether Kubernetes
	// reapplies a pod's fsGroup to the volume. Default value is File.
	// +kubebuilder:validation:Enum=File;None;ReadWriteOnceWithFSType
	FsGroupPolicy *string `json:"fsGroupPolicy,omitempty"`
	// ManageNfsPermissions applies to WekaClients with useNfs only. When true, the CSI plugin creates
	// and removes NFS client groups, rules and permissions (exports) on the WEKA cluster itself.
	// When false (default), the WEKA cluster admin must configure them.
	ManageNfsPermissions *bool `json:"manageNfsPermissions,omitempty"`
	// StatsFreshness is how old a client container's stats may be and still decide the node's
	// topology.<driver>/accessible label without asking the node-agent. Default is 2m.
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:Pattern="^(0|([0-9]+(\\.[0-9]+)?(ns|us|µs|ms|s|m|h))+)$"
	// +kubebuilder:validation:XValidation:rule="duration(self) >= duration('30s')",message="must be at least 30s"
	StatsFreshness *metav1.Duration `json:"statsFreshness,omitempty"`
	// UnknownTimeout is how long the accessible label is kept as it is while the node-agent cannot be
	// asked about a client container, before the label is removed. Default is 5m.
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:Pattern="^(0|([0-9]+(\\.[0-9]+)?(ns|us|µs|ms|s|m|h))+)$"
	// +kubebuilder:validation:XValidation:rule="duration(self) >= duration('30s')",message="must be at least 30s"
	UnknownTimeout *metav1.Duration `json:"unknownTimeout,omitempty"`
	// SystemicFailureThreshold is the percentage of a WekaClient's nodes that must be unreachable past
	// unknownTimeout for the failure to count as systemic (API, network or operator side), in which case
	// the accessible labels are kept. Default is 80.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=100
	SystemicFailureThreshold *int32 `json:"systemicFailureThreshold,omitempty"`
}

// CosiSpec groups settings of the weka-cosi COSI driver deployment
type CosiSpec struct {
	// InstallationEnabled controls whether the operator deploys weka-cosi for WekaClusters with S3. When
	// unset, the operator's COSI_INSTALLATION_ENABLED setting (Helm cosi.installationEnabled) applies. It can
	// only turn COSI off: turning it on needs cosi.installationEnabled at install, which adds the driver's
	// RBAC and images.
	InstallationEnabled *bool `json:"installationEnabled,omitempty"`
}

// DriversSpec groups settings of the drivers build and distribution
type DriversSpec struct {
	// ForceBuilderCli makes the drivers-builder init containers take the weka CLI from the builder
	// image instead of the cluster image. False by default.
	ForceBuilderCli *bool `json:"forceBuilderCli,omitempty"`
}

// SchedulingSpec groups settings that control scheduling behavior of operator-managed pods
type SchedulingSpec struct {
	// Deprecated: use clientsTolerateAll. TolerateCordon makes client containers, the node-local pods
	// they depend on (drivers-loader, drivers-dist, discovery, adhoc-op) and drivers-builder tolerate the
	// node.kubernetes.io/unschedulable:NoSchedule taint, so they keep running and keep being created
	// on a cordoned node. It does not apply to backends, see backendsTolerateCordon. False by default.
	TolerateCordon *bool `json:"tolerateCordon,omitempty"`
	// ClientsTolerateAll makes clients and every pod of their lifecycle (drivers-loader, drivers-dist,
	// drivers-builder, discovery, and adhoc ops other than drive signing/discovery and kernelize) tolerate
	// every taint (operator: Exists) and keep running and being created on cordoned nodes, like a
	// DaemonSet that tolerates everything. Includes what tolerateCordon does. It does not apply to backends.
	// False by default.
	ClientsTolerateAll *bool `json:"clientsTolerateAll,omitempty"`
	// BackendsTolerateCordon makes every WekaContainer pod except client tolerate the
	// node.kubernetes.io/unschedulable:NoSchedule taint, on every node its node selector matches. No other
	// taint is affected. kubectl drain then no longer keeps backends off a node, since their pods are
	// recreated on it: use the annotation named by backendsDrainAnnotation instead. False by default.
	BackendsTolerateCordon *bool `json:"backendsTolerateCordon,omitempty"`
	// BackendsDrainAnnotation is the name of the node annotation that drains backends from a node: "true"
	// deletes their pods and keeps them from being created again, "false" or removing it ends the drain.
	// Default is weka.io/drain-backends. An empty string disables the feature.
	BackendsDrainAnnotation *string `json:"backendsDrainAnnotation,omitempty"`
}

// NodeAgentSpec groups settings of the node-agent DaemonSet
// +kubebuilder:validation:XValidation:rule="!has(self.devicePlugin) || !has(self.devicePlugin.enabled) || !self.devicePlugin.enabled || !has(self.updateStrategy) || !has(self.updateStrategy.rollingUpdate) || !has(self.updateStrategy.rollingUpdate.maxSurge) || string(self.updateStrategy.rollingUpdate.maxSurge) in ['0', '0%']",message="updateStrategy.rollingUpdate.maxSurge must be 0 when devicePlugin.enabled is true: two node-agents on one node would fight over the device plugin sockets"
type NodeAgentSpec struct {
	// UpdateStrategy of the DaemonSet. Default is RollingUpdate with maxUnavailable 100% and maxSurge 0,
	// which restarts all node-agent pods at once.
	UpdateStrategy *appsv1.DaemonSetUpdateStrategy `json:"updateStrategy,omitempty"`
	// Resources of the node-agent container. Replaces the defaults as a whole.
	Resources *corev1.ResourceRequirements `json:"resources,omitempty"`
	// Tolerations of the node-agent pods. Default tolerates every taint.
	Tolerations []corev1.Toleration `json:"tolerations,omitempty"`
	// NodeSelector of the node-agent pods.
	NodeSelector map[string]string `json:"nodeSelector,omitempty"`
	// Affinity of the node-agent pods. Default requires a linux node with amd64 or arm64 architecture.
	Affinity *corev1.Affinity `json:"affinity,omitempty"`
	// PersistencePath is the host path used for node-agent persistence. By default it follows the nodes' OS as the
	// operator's node discovery reports it, like the WEKA containers' own path: /root/k8s-weka when every node runs
	// RHCOS (OpenShift), /mnt/stateful_partition/k8s-weka when every node runs Google Container-Optimized OS,
	// /opt/k8s-weka otherwise. Set it explicitly on a cluster that mixes those OSes.
	PersistencePath *string `json:"persistencePath,omitempty"`
	// KubeletPath is the kubelet directory of the nodes, used to locate the kubelet device-plugins
	// directory. Default is /var/lib/kubelet.
	KubeletPath *string `json:"kubeletPath,omitempty"`
	// DevicePlugin configures the NUMA region device plugin.
	DevicePlugin *NodeAgentDevicePluginSpec `json:"devicePlugin,omitempty"`
}

// NodeAgentDevicePluginSpec groups settings of the NUMA region device plugin
type NodeAgentDevicePluginSpec struct {
	// Enabled advertises each node's NUMA regions as weka.io/numa-region-<N> extended resources through a
	// kubelet device plugin. Disabled by default.
	Enabled *bool `json:"enabled,omitempty"`
}
