# WekaPolicy

## API Types

- [WekaPolicy](#wekapolicy)
- [WekaPolicySpec](#wekapolicyspec)
- [WekaPolicyStatus](#wekapolicystatus)
- [WekaPolicyList](#wekapolicylist)
- [PolicyPayload](#policypayload)
- [TypedPolicyStatus](#typedpolicystatus)
- [SignDrivesPayload](#signdrivespayload)
- [SchedulingConfigPayload](#schedulingconfigpayload)
- [DiscoverDrivesPayload](#discoverdrivespayload)
- [EnsureNICsPayload](#ensurenicspayload)
- [DriverDistPayload](#driverdistpayload)
- [RemoteTracesSessionConfig](#remotetracessessionconfig)
- [CleanStaleVirtualDrivesPayload](#cleanstalevirtualdrivespayload)
- [ConfigurationPayload](#configurationpayload)
- [DistServiceStatus](#distservicestatus)
- [PCIDevices](#pcidevices)
- [SignOptions](#signoptions)
- [DriveTypeOverrides](#drivetypeoverrides)
- [DriveExclusions](#driveexclusions)
- [PodResourcesSpec](#podresourcesspec)
- [ObjectReference](#objectreference)
- [CsiSpec](#csispec)
- [CosiSpec](#cosispec)
- [DriversSpec](#driversspec)
- [SchedulingSpec](#schedulingspec)
- [PodRotationSpec](#podrotationspec)
- [NodeAgentSpec](#nodeagentspec)
- [LeaderElectionSpec](#leaderelectionspec)
- [ContainerHealthSpec](#containerhealthspec)
- [DriveTypeOverrideRule](#drivetypeoverriderule)
- [DriveExclusionRule](#driveexclusionrule)
- [PodResources](#podresources)
- [NodeAgentDevicePluginSpec](#nodeagentdevicepluginspec)

---

## WekaPolicy

| JSON Field | Type | Description |
|------------|------|-------------|
| spec | WekaPolicySpec |  |
| status | WekaPolicyStatus |  |

---

## WekaPolicySpec

| JSON Field | Type | Description |
|------------|------|-------------|
| type | WekaPolicyType |  |
| payload | PolicyPayload |  |
| image | *string |  |
| imagePullSecret | *string |  |
| tolerations | []v1.Toleration |  |
| serviceAccountName | string |  |

---

## WekaPolicyStatus

| JSON Field | Type | Description |
|------------|------|-------------|
| status | string |  |
| result | string |  |
| lastRunTime | metav1.Time |  |
| progress | string |  |
| typedStatus | *TypedPolicyStatus |  |

---

## WekaPolicyList

| JSON Field | Type | Description |
|------------|------|-------------|
| items | []WekaPolicy |  |

---

## PolicyPayload

| JSON Field | Type | Description |
|------------|------|-------------|
| signDrivesPayload | *SignDrivesPayload |  |
| schedulingConfigPayload | *SchedulingConfigPayload |  |
| discoverDrivesPayload | *DiscoverDrivesPayload |  |
| ensureNICsPayload | *EnsureNICsPayload |  |
| driverDistPayload | *DriverDistPayload |  |
| remoteTracesSessionPayload | *RemoteTracesSessionConfig |  |
| cleanStaleVirtualDrivesPayload | *CleanStaleVirtualDrivesPayload |  |
| configurationPayload | *ConfigurationPayload |  |
| interval | metav1.Duration |  |
| waitForPolicies | []string |  |

---

## TypedPolicyStatus

| JSON Field | Type | Description |
|------------|------|-------------|
| distService | *DistServiceStatus |  |

---

## SignDrivesPayload

| JSON Field | Type | Description |
|------------|------|-------------|
| type | string |  |
| nodeSelector | map[string]string |  |
| devicePaths | []string |  |
| deviceSerials | []string | DeviceSerials sign drives by serial ID. Used with type device-serials. |
| pciDevices | *PCIDevices | PCI vendor and device IDs of the drives to sign. Default for AWS: vendorId `1d0f` (Amazon.com, Inc.),<br>deviceId `cd01` (NVMe SSD).<br>To get the values for VendorId and DeviceId:<br>1. Run the following command to list all PCI devices on your system:<br>```bash<br>lspci -nn<br>```<br>2. Find the relevant PCI device in the output, which will display both the<br>vendor and device IDs in square brackets in the format [vendorId:deviceId].<br>For example:<br>```<br>00:1f.0 Non-Volatile memory controller [0108]: Amazon.com, Inc. NVMe SSD Controller [1d0f:cd01]<br>``` |
| options | *SignOptions |  |
| shared | bool | Shared enables shared drive signing for proxy mode (defaults to false).<br>When enabled:<br>- Drives are signed for proxy using 'weka-sign-drive sign proxy' command<br>- Drives are signed with a proxy system GUID<br>- Results are stored in weka.io/shared-drives annotation (instead of weka.io/weka-drives)<br>- Physical UUIDs, serial IDs, and capacities are captured<br>- Enables multi-tenant drive sharing via SSD proxy |
| driveTypeOverrides | *DriveTypeOverrides | DriveTypeOverrides forces the reported TLC/QLC type for matching drives instead of<br>deriving it from the drive's IU size. Only meaningful when Shared is true.<br>Persisted on the node in the weka.io/drive-type-overrides annotation and re-applied<br>on every later sign-drives run. Omit the field to keep whatever is already persisted<br>on the node; set an empty rules list to clear all overrides. |
| driveExclusions | *DriveExclusions | DriveExclusions skips matching drives when signing, in both full-drives and shared mode.<br>Type is matched against the IU-size-derived type, before DriveTypeOverrides apply. |

---

## SchedulingConfigPayload

---

## DiscoverDrivesPayload

| JSON Field | Type | Description |
|------------|------|-------------|
| nodeSelector | map[string]string |  |

---

## EnsureNICsPayload

| JSON Field | Type | Description |
|------------|------|-------------|
| type | NICType |  |
| nodeSelector | map[string]string |  |
| dataNICsNumber | int |  |

---

## DriverDistPayload

| JSON Field | Type | Description |
|------------|------|-------------|
| ensureImages | []string | EnsureImages is a list of Weka images for which drivers should be proactively built. |
| nodeSelectors | []map[string]string | NodeSelectors is a list of node selectors. Nodes matching any of these selectors will be considered for driver building.<br>If empty, all nodes in the cluster are considered. |
| kernelLabelKey | *string | KernelLabelKey is the custom label key to use for storing the node's kernel version.<br>If not specified, "weka.io/kernel" will be used. |
| architectureLabelKey | *string | ArchitectureLabelKey is the custom label key to use for storing the node's architecture.<br>If not specified, "weka.io/architecture" will be used. |
| osLabelKey | *string | OsLabelKey is the custom label key to use for storing the node's os.<br>If not specified, "weka.io/os" will be used. |
| builderImageOverride | string | BuilderImageOverride is an optional image that you can specify for the builder |
| builderPreRunScript | *string | BuilderPreRunScript is an optional script to run on builder containers after kernel validation. |
| distNodeSelector | map[string]string | DistNodeSelector is the node selector for the drivers distribution (dist) container.<br>If not specified, the dist container will be scheduled on any available node. |
| distResources | *PodResourcesSpec | DistResources overrides the pod resources of the drivers distribution (dist) container.<br>Fields left empty keep the built-in sizing. |

---

## RemoteTracesSessionConfig

| JSON Field | Type | Description |
|------------|------|-------------|
| cluster | ObjectReference |  |
| nodeSelector | map[string]string |  |
| hostNetwork | bool |  |
| duration | metav1.Duration | Duration specifies how long the trace session should run.<br>WekaManualOperation: defaults to 1 week if omitted/0. CR auto-deletes after expiration.<br>WekaPolicy: defaults to continuous if omitted/0. Resources cleaned up after expiration.<br>Examples: "30m", "2h", "7d", "168h" |
| wekahomeEndpointOverride | string |  |
| allowHttpWekahomeEndpoint | bool |  |
| allowInsecureWekahomeEndpoint | bool |  |
| wekahomeCaSecret | string |  |

---

## CleanStaleVirtualDrivesPayload

| JSON Field | Type | Description |
|------------|------|-------------|
| nodeSelector | map[string]string | NodeSelector limits the scan to ssdproxies on nodes matching these labels.<br>Empty = all nodes that have an ssdproxy. |
| onlyNonExistingClusters | bool | OnlyNonExistingClusters restricts the stale set to VIDs whose owner cluster GUID has NO<br>WekaCluster CR at all (category dead_cluster) — the safe-by-construction subset (no live<br>cluster could be mid-allocating them). Excludes live_cluster_unclaimed. Recommended ON<br>when pairing with deletion. |
| deleteStaleVids | bool | DeleteStaleVids enables ACTUAL removal of detected stale VIDs. DANGEROUS — disabled by<br>default. Even when true, a VID is only removed if it was reported stale and UNCHANGED on<br>the previous cycle (fingerprint match) and is still unclaimed at removal time. Acts as the<br>user's confirmation. |

---

## ConfigurationPayload

| JSON Field | Type | Description |
|------------|------|-------------|
| csi | *CsiSpec | Csi configures the embedded CSI deployment. |
| cosi | *CosiSpec | Cosi configures the weka-cosi COSI driver deployment (Tech Preview). |
| drivers | *DriversSpec | Drivers configures the drivers build and distribution. |
| scheduling | *SchedulingSpec | Scheduling configures scheduling behavior of operator-managed pods. |
| podRotation | *PodRotationSpec | PodRotation sets the operator-wide default for replacing pods whose pod-affecting spec changed. |
| nodeAgent | *NodeAgentSpec | NodeAgent configures the node-agent DaemonSet the operator deploys on every node. |
| leaderElection | *LeaderElectionSpec | LeaderElection configures the leader-election lease timings of the operator manager. |
| containerHealth | *ContainerHealthSpec | ContainerHealth configures how the operator reports WekaContainers it cannot reach. |

---

## DistServiceStatus

| JSON Field | Type | Description |
|------------|------|-------------|
| serviceUrl | string |  |

---

## PCIDevices

| JSON Field | Type | Description |
|------------|------|-------------|
| vendorId | string | VendorId is the 4-digit hexadecimal PCI vendor ID |
| deviceId | string | DeviceId is the 4-digit hexadecimal PCI device ID |

---

## SignOptions

| JSON Field | Type | Description |
|------------|------|-------------|
| allowEraseWekaPartitions | bool |  |
| allowEraseNonWekaPartitions | bool |  |
| allowNonEmptyDevice | bool |  |
| skipTrimFormat | bool |  |

---

## DriveTypeOverrides

| JSON Field | Type | Description |
|------------|------|-------------|
| rules | []DriveTypeOverrideRule | Rules are evaluated in order; the first rule matching a drive wins.<br>An empty list clears all previously persisted overrides on the node. |

---

## DriveExclusions

| JSON Field | Type | Description |
|------------|------|-------------|
| rules | []DriveExclusionRule | A drive is excluded if any rule matches it. |

---

## PodResourcesSpec

| JSON Field | Type | Description |
|------------|------|-------------|
| requests | PodResources |  |
| limits | PodResources |  |

---

## ObjectReference

| JSON Field | Type | Description |
|------------|------|-------------|
| name | string |  |
| namespace | string |  |

---

## CsiSpec

| JSON Field | Type | Description |
|------------|------|-------------|
| installationEnabled | *bool | InstallationEnabled controls whether the operator installs CSI for WekaClients. When unset, the operator's<br>CSI_INSTALLATION_ENABLED setting applies. |
| metricsEnabled | *bool | MetricsEnabled controls the Prometheus metrics endpoints of the CSI controller, the CSI node<br>plugin and the controller sidecars. Enabled by default. |
| fsGroupPolicy | *string | FsGroupPolicy sets fsGroupPolicy on the CSIDriver object, which decides whether Kubernetes<br>reapplies a pod's fsGroup to the volume. Default value is File. |
| manageNfsPermissions | *bool | ManageNfsPermissions applies to WekaClients with useNfs only. When true, the CSI plugin creates<br>and removes NFS client groups, rules and permissions (exports) on the WEKA cluster itself.<br>When false (default), the WEKA cluster admin must configure them. |
| statsFreshness | *metav1.Duration | StatsFreshness is how old a client container's stats may be and still decide the node's<br>topology.<driver>/accessible label without asking the node-agent. Default is 2m. |
| unknownTimeout | *metav1.Duration | UnknownTimeout is how long the accessible label is kept as it is while the node-agent cannot be<br>asked about a client container, before the label is removed. Default is 5m. |
| systemicFailureThreshold | *int32 | SystemicFailureThreshold is the percentage of a WekaClient's nodes that must be unreachable past<br>unknownTimeout for the failure to count as systemic (API, network or operator side), in which case<br>the accessible labels are kept. Default is 80. |

---

## CosiSpec

| JSON Field | Type | Description |
|------------|------|-------------|
| installationEnabled | *bool | InstallationEnabled controls whether the operator deploys weka-cosi for WekaClusters with S3. When<br>unset, the operator's COSI_INSTALLATION_ENABLED setting (Helm cosi.installationEnabled) applies. It can<br>only turn COSI off: turning it on needs cosi.installationEnabled at install, which adds the driver's<br>RBAC and images. |

---

## DriversSpec

| JSON Field | Type | Description |
|------------|------|-------------|
| forceBuilderCli | *bool | ForceBuilderCli makes the drivers-builder init containers take the weka CLI from the builder<br>image instead of the cluster image. False by default. |

---

## SchedulingSpec

| JSON Field | Type | Description |
|------------|------|-------------|
| tolerateCordon | *bool | Deprecated: use clientsTolerateAll. TolerateCordon makes client containers, the node-local pods<br>they depend on (drivers-loader, drivers-dist, discovery, adhoc-op) and drivers-builder tolerate the<br>node.kubernetes.io/unschedulable:NoSchedule taint, so they keep running and keep being created<br>on a cordoned node. It does not apply to backends, see backendsTolerateCordon. False by default. |
| clientsTolerateAll | *bool | ClientsTolerateAll makes clients and every pod of their lifecycle (drivers-loader, drivers-dist,<br>drivers-builder, discovery, and adhoc ops other than drive signing/discovery and kernelize) tolerate<br>every taint (operator: Exists) and keep running and being created on cordoned nodes, like a<br>DaemonSet that tolerates everything. Includes what tolerateCordon does. It does not apply to backends.<br>False by default. |
| backendsTolerateCordon | *bool | BackendsTolerateCordon makes every WekaContainer pod except client tolerate the<br>node.kubernetes.io/unschedulable:NoSchedule taint, on every node its node selector matches. No other<br>taint is affected. kubectl drain then no longer keeps backends off a node, since their pods are<br>recreated on it: use the annotation named by backendsDrainAnnotation instead. False by default. |
| backendsDrainAnnotation | *string | BackendsDrainAnnotation is the name of the node annotation that drains backends from a node: "true"<br>deletes their pods and keeps them from being created again, "false" or removing it ends the drain.<br>Default is weka.io/drain-backends. An empty string disables the feature. |

---

## PodRotationSpec

| JSON Field | Type | Description |
|------------|------|-------------|
| enabled | *bool | Enabled makes WekaClusters without spec.overrides.podRotation replace outdated pods one at a time. False by default. |

---

## NodeAgentSpec

| JSON Field | Type | Description |
|------------|------|-------------|
| updateStrategy | *appsv1.DaemonSetUpdateStrategy | UpdateStrategy of the DaemonSet. Default is RollingUpdate with maxUnavailable 100% and maxSurge 0,<br>which restarts all node-agent pods at once. |
| resources | *corev1.ResourceRequirements | Resources of the node-agent container. Replaces the defaults as a whole. |
| tolerations | []corev1.Toleration | Tolerations of the node-agent pods. Default tolerates every taint. |
| nodeSelector | map[string]string | NodeSelector of the node-agent pods. |
| affinity | *corev1.Affinity | Affinity of the node-agent pods. Default requires a linux node with amd64 or arm64 architecture. |
| persistencePath | *string | PersistencePath is the host path used for node-agent persistence. By default it follows the nodes' OS as the<br>operator's node discovery reports it, like the WEKA containers' own path: /root/k8s-weka when every node runs<br>RHCOS (OpenShift), /mnt/stateful_partition/k8s-weka when every node runs Google Container-Optimized OS,<br>/opt/k8s-weka otherwise. Set it explicitly on a cluster that mixes those OSes. |
| kubeletPath | *string | KubeletPath is the kubelet directory of the nodes, used to locate the kubelet device-plugins<br>directory. Default is /var/lib/kubelet. |
| devicePlugin | *NodeAgentDevicePluginSpec | DevicePlugin configures the NUMA region device plugin. |

---

## LeaderElectionSpec

| JSON Field | Type | Description |
|------------|------|-------------|
| leaseDuration | *metav1.Duration | LeaseDuration is how long non-leaders wait before trying to take over the lease. Default is 15s. |
| renewDeadline | *metav1.Duration | RenewDeadline is how long the leader keeps retrying to renew the lease before giving up leadership<br>and exiting. Default is 10s. |
| retryPeriod | *metav1.Duration | RetryPeriod is how long clients wait between lease acquire and renew attempts. Default is 2s. |

---

## ContainerHealthSpec

| JSON Field | Type | Description |
|------------|------|-------------|
| unreachableTimeout | *metav1.Duration | UnreachableTimeout is how old the last successful weka local ps of a container may be when the operator<br>hits an API server / exec channel failure (an exec that runs past its own timeout is not one), before the<br>status is set to Unknown.<br>Applies only to containers running WEKA processes. A healthy container is read about every 30s, so the<br>minimum leaves room for several reads. Default is 5m. |

---

## DriveTypeOverrideRule

| JSON Field | Type | Description |
|------------|------|-------------|
| model | string | Model matches the device model exactly, case-insensitively, ignoring surrounding<br>whitespace. Find it with: lsblk -dno MODEL /dev/nvme0n1<br>Empty means "do not match on model". |
| capacityGiB | int | CapacityGiB matches the drive capacity in GiB exactly, as reported in the<br>weka.io/weka-shared-drives annotation. 0 means "do not match on capacity". |
| serial | string | Serial matches the drive serial exactly, as reported in the weka.io/weka-shared-drives<br>annotation. Empty means "do not match on serial". |
| type | string | Type is the drive type to report for matching drives. |

---

## DriveExclusionRule

| JSON Field | Type | Description |
|------------|------|-------------|
| model | string | Model matches the device model exactly, case-insensitively, ignoring surrounding<br>whitespace. Find it with: lsblk -dno MODEL /dev/nvme0n1 |
| capacityGiB | int | CapacityGiB matches the drive capacity in GiB exactly. |
| type | string | Type is the drive type the sign tool derives from the IU size. |

---

## PodResources

| JSON Field | Type | Description |
|------------|------|-------------|
| cpu | resource.Quantity |  |
| memory | resource.Quantity |  |
| hugepages-2Mi | resource.Quantity | Hugepages2Mi is requested verbatim as the pod's hugepages-2Mi resource. 1Gi pages are<br>not settable through this field. |

---

## NodeAgentDevicePluginSpec

| JSON Field | Type | Description |
|------------|------|-------------|
| enabled | *bool | Enabled advertises each node's NUMA regions as weka.io/numa-region-<N> extended resources through a<br>kubelet device plugin. Disabled by default. |

---

