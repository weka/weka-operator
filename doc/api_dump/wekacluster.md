# WekaCluster

## API Types

- [WekaCluster](#wekacluster)
- [WekaClusterSpec](#wekaclusterspec)
- [WekaClusterStatus](#wekaclusterstatus)
- [WekaClusterList](#wekaclusterlist)
- [RoleNodeSelector](#rolenodeselector)
- [RoleAnnotations](#roleannotations)
- [RoleNetworkSelector](#rolenetworkselector)
- [RoleNumaSelector](#rolenumaselector)
- [FailureDomain](#failuredomain)
- [PodConfiguration](#podconfiguration)
- [TracesConfiguration](#tracesconfiguration)
- [WekaHomeConfig](#wekahomeconfig)
- [AdditionalMemory](#additionalmemory)
- [ClusterPorts](#clusterports)
- [WekaClusterTemplate](#wekaclustertemplate)
- [Network](#network)
- [StartIoConditions](#startioconditions)
- [WekaClusterSpecOverrides](#wekaclusterspecoverrides)
- [CsiConfig](#csiconfig)
- [CosiConfig](#cosiconfig)
- [PVCConfig](#pvcconfig)
- [RoleCoreIds](#rolecoreids)
- [EncryptionConfig](#encryptionconfig)
- [NfsConfig](#nfsconfig)
- [S3Config](#s3config)
- [SmbwConfig](#smbwconfig)
- [TelemetryConfig](#telemetryconfig)
- [CatalogConfig](#catalogconfig)
- [WekaNuma](#wekanuma)
- [ClusterMetrics](#clustermetrics)
- [ClusterPrinterColumns](#clusterprintercolumns)
- [RoleTopologySpreadConstraints](#roletopologyspreadconstraints)
- [RoleAffinity](#roleaffinity)
- [DriveTypesRatio](#drivetypesratio)
- [NetworkSelector](#networkselector)
- [DpdkBaseMemoryMbOverride](#dpdkbasememorymboverride)
- [AdvancedCsiConfig](#advancedcsiconfig)
- [VaultConfig](#vaultconfig)
- [InternalEncryptionConfig](#internalencryptionconfig)
- [TelemetryExport](#telemetryexport)
- [CatalogRetention](#catalogretention)
- [ContainersMetrics](#containersmetrics)
- [IoStats](#iostats)
- [DriveMetrics](#drivemetrics)
- [CapacityMetrics](#capacitymetrics)
- [FilesystemMetrics](#filesystemmetrics)
- [PCIDevices](#pcidevices)
- [SplunkExportConfig](#splunkexportconfig)
- [S3ExportConfig](#s3exportconfig)
- [ContainerMetrics](#containermetrics)
- [StatusThroughput](#statusthroughput)
- [StatusIops](#statusiops)
- [EntityStatefulNum](#entitystatefulnum)
- [DriveFailures](#drivefailures)

---

## WekaCluster

| JSON Field | Type | Description |
|------------|------|-------------|
| spec | WekaClusterSpec |  |
| status | WekaClusterStatus |  |

---

## WekaClusterSpec

| JSON Field | Type | Description |
|------------|------|-------------|
| template | string | A template/strategy of how to build a cluster, right now only "dynamic" supported, explicitly specifying config of a cluster |
| image | string | full container image name in format of quay.io/weka.io/weka-in-container:VERSION |
| imagePullSecret | string | image pull secret to use for pulling the image |
| driversDistService | string | endpoint for distribution service, global https://drivers.weka.io or in-k8s-cluster "https://weka-drivers-dist.namespace.svc.cluster.local:60001" |
| nodeSelector | map[string]string | node selector for the weka containers |
| roleNodeSelector | RoleNodeSelector | node selector for the weka containers per role, overrides global nodeSelector |
| roleAnnotations | RoleAnnotations | annotations for the weka containers per role |
| roleNetworkSelector | RoleNetworkSelector | network selector for the weka containers per role, overrides global network |
| roleNuma | RoleNumaSelector | NUMA configuration for the weka containers per role, overrides global numa |
| failureDomain | *FailureDomain | failure domain configuration for weka containers |
| podConfig | *PodConfiguration | advanced pod affinities configuration |
| cpuPolicy | CpuPolicy | cpu policy to use for scheduling cores for weka, unless instructed by weka team, keep default of auto<br>manual and shared are same, with shared being deprecated<br>when manual is used - no exclusive cores will be allocaated on k8s/cgroup level, assuming good alignment of cores usage across different applications, like weka and slurm<br>there is no need to specify siblings in this list, but on the side of other applications like slurm, both weka core and its siblings should be excluded from used cpu set |
| tracesConfiguration | *TracesConfiguration | traces capacities configuration for weka containers |
| tolerations | []string | simplified tolerations, checked only by key existence, expanding to NoExecute\|NoSchedule tolerations |
| rawTolerations | []v1.Toleration | tolerations in standard k8s format |
| wekaHome | *WekaHomeConfig | weka home configuration |
| ipv6 | bool | prefer ipv6 on a data-path device that carries both address families.<br>It is not needed when network.deviceSubnets or a selector subnet is set, which already pin the<br>address family, nor when the device only has an ipv6 address. |
| additionalMemory | AdditionalMemory | additional memory to allocate for weka containers |
| ports | ClusterPorts | port allocation for weka containers, if not set, free range will be auto selected. Currently allocated ports can be seen in wekacluster.status.ports |
| operatorSecretRef | string | reference to the secret containing the weka system credentials used by operator, used in flow of migration |
| adminCredentialsSecretRef | *v1.LocalObjectReference | reference to a user-provided secret (keys: username, password) used as the weka admin user credentials instead of generating them; immutable |
| expandEndpoints | []string | endpoint of existing weka cluster, containers created for this k8s-driver cluster will join existing weka cluster, used in flow of migration |
| dynamicTemplate | *WekaClusterTemplate | weka cluster topology configuration |
| network | Network | weka cluster network configuration |
| hotSpare | int | A hot spare is reserved capacity designed to handle data rebuilds while maintaining the system's net capacity, even in the event of failure domains being lost<br>See: https://docs.weka.io/weka-system-overview/ssd-capacity-management#hot-spare |
| redundancyLevel | int | storage capacity dedicated to system protection (2/4). https://docs.weka.io/weka-system-overview/ssd-capacity-management#protection-level |
| stripeWidth | int | stripe width is the number of blocks within a common protection set, ranging from 3 to 16 https://docs.weka.io/weka-system-overview/ssd-capacity-management#stripe-width |
| leadershipRaftSize | *int | size of raft for leadership, defaults to 5, 5/9 are supported |
| bucketRaftSize | *int | size of raft for buckets, defaults to 5, 5/9 are supported |
| startIoConditions | *StartIoConditions | conditions that must be met before starting IO |
| gracefulDestroyDuration | metav1.Duration | During this period the cluster will not be destroyed (protection from accidental deletion)<br>Note: due to discrepancies in validation vs parsing, we use a Pattern instead of `Format=duration`. See<br>https://bugzilla.redhat.com/show_bug.cgi?id=2050332<br>https://github.com/kubernetes/apimachinery/issues/131<br>https://github.com/kubernetes/apiextensions-apiserver/issues/56 |
| overrides | *WekaClusterSpecOverrides | Advanced override settings for cluster operations. Only use when explicitly instructed by Weka support. |
| csiConfig | CsiConfig | Configuration for the Weka CSI Driver integration. Controls how the CSI driver discovers and connects to this cluster. |
| cosiConfig | CosiConfig | Configuration of the weka-cosi driver (Tech Preview) for the cluster's S3 buckets. |
| globalPVC | *PVCConfig | Reference to a PVC shared by all Weka containers. Use to persist container state on nodes lacking local NVMe storage. |
| serviceAccountName | string | Name of the Kubernetes ServiceAccount for Weka container pods. Operator default is used if empty. |
| roleCoreIds | RoleCoreIds | RoleCoreIds defines a list of CPU core IDs (as seen by the host) that should<br>be assigned to containers of the specific role when CpuPolicy is set to<br>"manual". If the slice for the given role is empty, core ids will not be<br>set for that role, and the manual policy will fail validation on pod start.<br>NOTE: The semantics are the same as for NodeSelector/Annotations structures –<br>a single list per role which will be copied to every container of that role.<br>Users are responsible to provide a set that makes sense for their topology.<br>Example:<br>roleCoreIds:<br>compute: [0,1,2,3]<br>drive:   [4,5,6,7]<br>will result in every compute container getting coreIds [0,1,2,3] and every<br>drive container getting [4,5,6,7]. |
| roleNonDatapathCoreIds | RoleCoreIds | RoleNonDatapathCoreIds defines CPU core IDs (as seen by the host) to pin<br>management/aux (non-IONode) processes to, per container role. Applicable<br>when CpuPolicy is "manual" or "shared".<br>When set, weka pins management processes to these cores instead of deriving them automatically. |
| encryption | *EncryptionConfig | Encryption configuration for data at rest. Configure a HashiCorp Vault KMS for production use. |
| nfs | *NfsConfig |  |
| s3 | *S3Config |  |
| smbw | *SmbwConfig |  |
| telemetry | *TelemetryConfig | Telemetry configuration for exporting audit logs and other telemetry data |
| catalog | *CatalogConfig | Catalog configuration for data catalog service |
| numa | *WekaNuma | NUMA confinement configuration for all weka containers, overridden per role by roleNuma |
| licenseSecret | string | Name of a Secret in the WekaCluster's namespace holding the WEKA license under key "license".<br>Applied after the cluster forms and re-applied when the Secret changes. |

---

## WekaClusterStatus

| JSON Field | Type | Description |
|------------|------|-------------|
| status | WekaClusterStatusEnum |  |
| conditions | []metav1.Condition |  |
| clusterID | string |  |
| traceId | string |  |
| spanId | string |  |
| lastAppliedImage | string | Explicit field for upgrade tracking, more generic lastAppliedSpec might be introduced later |
| lastAppliedSpec | string |  |
| ports | ClusterPorts |  |
| stats | *ClusterMetrics |  |
| printer | ClusterPrinterColumns |  |
| timestamps | map[string]metav1.Time |  |

---

## WekaClusterList

| JSON Field | Type | Description |
|------------|------|-------------|
| items | []WekaCluster |  |

---

## RoleNodeSelector

| JSON Field | Type | Description |
|------------|------|-------------|
| compute | *map[string]string | nodeSelector for compute weka containers |
| drive | *map[string]string | nodeSelector for drive weka containers |
| s3 | *map[string]string | nodeSelector for s3 weka containers |
| nfs | *map[string]string | nodeSelector for nfs weka containers |
| smbw | *map[string]string | nodeSelector for smbw weka containers |
| dataServices | *map[string]string | nodeSelector for data services weka containers |

---

## RoleAnnotations

| JSON Field | Type | Description |
|------------|------|-------------|
| compute | *map[string]string | annotations for compute weka containers |
| drive | *map[string]string | annotations for drive weka containers |
| s3 | *map[string]string | annotations for s3 weka containers |
| nfs | *map[string]string | annotations for nfs weka containers |
| smbw | *map[string]string | annotations for smbw weka containers |
| dataServices | *map[string]string | annotations for data services weka containers |

---

## RoleNetworkSelector

| JSON Field | Type | Description |
|------------|------|-------------|
| compute | *Network | network selector for compute weka containers |
| drive | *Network | network selector for drive weka containers |
| s3 | *Network | network selector for s3 weka containers |
| nfs | *Network | network selector for nfs weka containers |
| smbw | *Network | network selector for smbw weka containers |
| dataServices | *Network | network selector for data services weka containers |

---

## RoleNumaSelector

| JSON Field | Type | Description |
|------------|------|-------------|
| compute | *WekaNuma | NUMA configuration for compute weka containers |
| drive | *WekaNuma | NUMA configuration for drive weka containers |
| s3 | *WekaNuma | NUMA configuration for s3 weka containers |
| nfs | *WekaNuma | NUMA configuration for nfs weka containers |
| smbw | *WekaNuma | NUMA configuration for smbw weka containers |
| dataServices | *WekaNuma | NUMA configuration for data services weka containers |

---

## FailureDomain

| JSON Field | Type | Description |
|------------|------|-------------|
| label | *string | label used for spreading the weka containers across different failure domains (if set)<br>nodes that have the same value for the label will be considered as a single failure domain |
| skew | *int | skew for the failure domain, if set, the weka containers will be spread with the skew in mind<br>(only applicable if `label` is set) |
| compositeLabels | []string | If multiple labels are specified, the failure domain will be the combination of the labels.<br>If `compositeLabels` is set, `label` and `skew` will be ignored.<br>When using compositeLabels, weka containers will be spread considering all labels<br>with best effort, but even distribution is not guaranteed |

---

## PodConfiguration

| JSON Field | Type | Description |
|------------|------|-------------|
| topologySpreadConstraints | *runtime.RawExtension | controls the distribution of weka containers across the failure domains |
| roleTopologySpreadConstraints | *RoleTopologySpreadConstraints | takes precedence over the `topologySpreadConstraints` |
| affinity | *runtime.RawExtension | advanced scheduling constraints |
| roleAffinity | *RoleAffinity | affinity per container role<br>takes precedence over the `affinity` field |
| extraVolumes | *runtime.RawExtension | extra volumes added to every weka pod of this cluster, in the same shape as a PodSpec's<br>`volumes`. Names must not collide with operator-managed volumes; see<br>doc/operator/deployment/extra-volumes.md for the reserved names and paths. |
| extraVolumeMounts | []v1.VolumeMount | mounts for `extraVolumes`, applied to the weka container only (not init containers) |

---

## TracesConfiguration

| JSON Field | Type | Description |
|------------|------|-------------|
| maxCapacityPerIoNode | int |  |
| ensureFreeSpace | int |  |
| dumperConfigMode | DumperConfigMode |  |

---

## WekaHomeConfig

| JSON Field | Type | Description |
|------------|------|-------------|
| endpoint | string | URL of the WekaHome telemetry endpoint. Defaults to the Weka-managed cloud endpoint if empty. |
| allowInsecure | bool | When true, disables TLS certificate verification for the WekaHome endpoint. |
| cacertSecret | string | Name of a Kubernetes secret containing a PEM CA certificate for the WekaHome TLS connection. |
| enableStats | *bool | When true, performance statistics are sent to WekaHome in addition to connectivity and event data. Defaults to true. |

---

## AdditionalMemory

| JSON Field | Type | Description |
|------------|------|-------------|
| compute | int | Additional memory in MiB for compute containers (positive or negative offset from auto-calculated baseline). |
| drive | int | Additional memory in MiB for drive containers. |
| s3 | int | Additional memory in MiB for S3 gateway containers. |
| nfs | int | Additional memory in MiB for NFS protocol containers. |
| envoy | int | Additional memory in MiB for Envoy proxy containers (used by S3 gateway). |
| forwarder | int | Additional memory in MiB for S3 forwarder containers, which supersede Envoy on images<br>advertising the s3_off_path_forwarder feature flag. |
| smbw | int |  |
| dataServices | int |  |

---

## ClusterPorts

| JSON Field | Type | Description |
|------------|------|-------------|
| basePort | int | Starting port number used for allocating Weka cluster ports. Can be overridden by the user; defaults to 35000 for the first cluster. |
| portRange | int | Number of ports to allocate for the cluster. Defaults to 260 with operator version 1.10 / WEKA 5.1.0 onwards (500 for earlier versions). |
| lbPort | int | Data port for the S3 software load balancer. If unset, auto-allocated within the cluster port range relative to basePort (basePort+300 in the legacy 500-port layout, basePort+240 with the default 260-port range). |
| lbAdminPort | int | Administration port for the S3 software load balancer. If unset, auto-allocated within the cluster port range, immediately after lbPort. |
| s3Port | int | Data port for S3 API traffic. If unset, auto-allocated within the cluster port range, after the load balancer ports. |
| managementProxyPort | int | Enables Kubernetes-level access to Weka management for port-forwarding, REST API usage, and UI access. If unset, auto-allocated within the cluster port range relative to basePort when the management proxy is first enabled. |
| dataServicesPort | int |  |

---

## WekaClusterTemplate

| JSON Field | Type | Description |
|------------|------|-------------|
| computeContainers | int | Number of compute containers per cluster node. |
| driveContainers | int | Number of drive containers per cluster node. |
| s3Containers | int | Total number of S3 gateway containers in the cluster. -1 (act-as-daemonset mode only) puts one S3 and<br>one envoy container on every eligible node matching roleNodeSelector.s3, else the cluster nodeSelector. |
| computeCores | int | Number of cores allocated to each compute container. |
| driveCores | int | Number of cores allocated to each drive container. |
| s3Cores | int | Number of cores allocated to each S3 gateway container. |
| numDrives | int | Number of virtual or physical drives per drive container. Mutually exclusive with containerCapacity.<br>When the cluster acts as a daemonset (computeContainers and driveContainers both unset), NumDrives<br>is the per-node drive count: each drive container takes that many of the node's largest signed<br>drives instead of all of them. |
| computeExtraCores | int |  |
| driveExtraCores | int |  |
| s3ExtraCores | int | Additional non-DPDK cores for S3 gateway containers, used for background tasks. |
| driveHugepages | int | Hugepage allocation in MiB for drive containers. 0 means auto-calculated. |
| driveHugepagesOffset | int | Offset in MiB applied to the auto-calculated hugepage allocation for drive containers. |
| computeHugepages | int | Hugepage allocation in MiB for compute containers. 0 means auto-calculated. |
| computeHugepagesOffset | int | Offset in MiB applied to the auto-calculated hugepage allocation for compute containers. |
| s3FrontendHugepages | int | Hugepage allocation in MiB for S3 gateway frontend threads. |
| s3FrontendHugepagesOffset | int | Offset in MiB applied to the auto-calculated hugepage allocation for S3 frontend threads. |
| envoyCores | int | Number of cores allocated to the Envoy proxy process used by the S3 gateway. |
| forwarderCores | int | Number of cores allocated to the S3 forwarder process, which supersedes Envoy on images<br>advertising the s3_off_path_forwarder feature flag. |
| nfsContainers | int | Number of NFS protocol containers per cluster node. |
| nfsCores | int | Number of cores allocated to each NFS container. |
| nfsExtraCores | int | Additional non-DPDK cores for NFS containers. |
| nfsFrontendHugepages | int | Hugepage allocation in MiB for NFS frontend threads. |
| nfsFrontendHugepagesOffset | int | Offset in MiB for NFS frontend hugepage allocation. |
| smbwContainers | int | number of SMB-W containers (3-8) |
| smbwCores | int | number of SMB-W cores per container |
| smbwExtraCores | int | number of SMB-W extra cores per container |
| smbwFrontendHugepages | int | hugepage allocation for SMB-W frontend |
| smbwFrontendHugepagesOffset | int | hugepage offset for SMB-W frontend |
| driveCapacity | int | DriveCapacity is the capacity in GiB to allocate per single virtual drive.<br>NumDrives multiplied by DriveCapacity gives the total capacity requested by each drive container.<br>This value determines how much capacity each container receives from shared drives. |
| containerCapacity | int | ContainerCapacity specifies the total capacity (in GiB) requested by each container when using shared drives via SSD proxy.<br>This value takes precedence over DriveCapacity when both are set. It allows more flexible capacity allocation. |
| clusterCapacity | string | ClusterCapacity is a human-friendly target USABLE capacity for the whole cluster.<br>Alternative to ContainerCapacity: instead of sizing each container, the operator<br>translates this target into failure domains built from whole containers and grows<br>toward it (capacity only ever increases). Mutually exclusive with ContainerCapacity,<br>NumDrives and DriveCapacity.<br>Unit handling: the suffix determines whether decimal (base-1000) or binary (base-1024)<br>interpretation is used.<br>- Binary (IEC): "GiB"/"Gi", "TiB"/"Ti", "MiB"/"Mi", etc.  e.g. "8000GiB" = 8000 GiB<br>- Decimal (SI): "GB", "TB", "MB", etc.                      e.g. "8000GB"  ≈ 7450 GiB<br>- Bare unit (no "B"): "8000g", "300t" — treated as binary for backward compatibility |
| driveTypesRatio | *DriveTypesRatio | DriveTypesRatio specifies the desired ratio of drive types (TLC vs QLC) when allocating drives for the cluster. |
| dataServicesContainers | int |  |
| dataServicesCores | int |  |
| dataServicesExtraCores | *int |  |
| dataServicesHugepages | int |  |
| dataServicesHugepagesOffset | int |  |
| dataServicesFeCores | *int | Deprecated: ignored by the operator. Kept so existing manifests that set it still apply. |

---

## Network

| JSON Field | Type | Description |
|------------|------|-------------|
| ethDevice | string | The name of a single network interface (for example, eth1) to be used by every backend container.<br>This is for clusters that use only one dedicated NIC for the data path.<br>You cannot use this field with ethDevices.<br>If you leave this empty, the system automatically uses the node’s interface associated with the first subnet defined in deviceSubnets. |
| ethDevices | []string | A list of network interface names to be used by backend containers when you have multiple dedicated NICs.<br>The order of interfaces in this list is important, as it maps directly to the ethSlots index (the first interface maps to slot-0, the second to slot-1, and so on).<br>You cannot use this field with ethDevice. Ensure that every interface listed here exists on all nodes that are part of the cluster. |
| gateway | string | The default gateway IPv4 address for the backend containers’ data-path network.<br>This is only necessary if backend subnets need to communicate with destinations outside of their local network (L2 segment).<br>If you have a flat, non-routed backend network, you can leave this field empty. |
| netmask | int | The data-path netmask for the backend containers’ network, expressed as prefix bits (for example, 24).<br>This is only necessary when the netmask cannot be inferred from deviceSubnets. |
| udpMode | bool | A setting that enables or disables UDP encapsulation for backend traffic.<br>- false (default): Uses standard raw Ethernet frames. true: Wraps data-path traffic in UDP packets.<br>This is required if your network infrastructure or CNI (Container Network Interface) blocks traffic that isn’t IP-based. |
| deviceSubnets | []string | A list of backend subnets in CIDR notation, either IPv4 (for example, 192.168.10.0/24)<br>or IPv6 (for example, 2001:db8::/64).<br>The operator assigns IP addresses from these subnets to the backend containers for their data path network.<br>The address family of the subnet selects the address family used on the data path; the ipv6 field is not consulted. |
| selectors | []NetworkSelector | Selectors define how backend data-path network interfaces are chosen on each node. |
| managementIpsSelectors | []NetworkSelector | Selectors for management IPs used for cluster API and agent communication. |
| bindManagementAll | bool | BindManagementAll controls whether Weka containers bind to all network interfaces or only to specific management interfaces.<br>When set to false (default), containers will only listen on the management ips interfaces (restrict_listen mode).<br>When set to true, containers will listen on all ips (0.0.0.0) instead of specific IP addresses. |
| nvidiaVfSingleIp | *bool | NvidiaVfSingleIp indicates whether NVIDIA virtual functions (VFs) should be configured to use a single-ip weka mode, where multiple weka processes can share same VF<br>When not set defaults to false, in future releases, when auto-discovery of capabilities will be implemented not set might translate to true on supported setups |
| allocateVfPerIoNode | *bool |  |

---

## StartIoConditions

| JSON Field | Type | Description |
|------------|------|-------------|
| minNumDrives | int | minimum number of drives that should be added to the cluster before starting IO |

---

## WekaClusterSpecOverrides

| JSON Field | Type | Description |
|------------|------|-------------|
| allowS3ClusterDestroy | bool | When true, permits cluster deletion even when an active S3 cluster exists. Destructive — will erase all S3 data. |
| allowSmbwClusterDestroy | bool | When true, permits the operator to destroy the SMB-W cluster it manages once SMB-W is torn down (no SMB-W containers desired). Destructive — will erase all SMB share configuration. |
| allowNfsInterfaceGroupDestroy | bool | When true, permits the operator to remove the NFS interface group it manages once NFS is torn down. Destructive — also drops the interface group's floating IP ranges. |
| disregardRedundancy | bool | disregard redundancy constraints, useful for testing, should not be used in production as misaligns failure domains |
| driversBuildId | *string | can be used to specify a build_id for a driver in the distributor service, keep empty for auto detection default |
| driversLoaderImage | string | image to be used for loading drivers, do not use unless explicitly instructed by Weka team |
| forceAio | bool | force weka to use drives in aio mode and not direct nvme (impacts performance, but might serve as a fallback in case of incompatible device) |
| postFormClusterScript | string | script to run post cluster create (i.e before starting io) |
| upgradeForceReplace | bool | unsafe operation, skips graceful stop of weka container for a quick replacement to a new image, should not be used unless instructed explicitly by weka personnel |
| upgradeForceReplaceDrives | bool | unsafe operation, skips graceful stop of drive weka container for a quick replacement to a new image, should not be used unless instructed explicitly by weka personnel |
| upgradeAllAtOnce | bool | unsafe operation, should not be used unless instructed explicitly by weka personnel |
| upgradePaused | bool | Pause upgrade |
| upgradePausePreCompute | bool | Prevent from moving into compute phase |
| podRotation | *bool | Replace pods one at a time when their pod-affecting spec changes. Nil uses the operator-wide default (configuration WekaPolicy podRotation.enabled). |
| podTerminationDeactivationTimeout | *metav1.Duration | Timeout duration for deactivating pods that are terminating longer than this duration.<br>When nil (default), the default timeout of 5 minutes is used.<br>When set to 0, deactivation of terminating pods is disabled.<br>Otherwise, the specified duration is used. |
| paused | *bool | Pause the cluster - all containers will be stopped forcefully.<br>nil (not set): no propagation, allows direct container-level state manipulation.<br>true: pause all containers.<br>false: actively unpause containers that are in paused state. |
| skipDefaultFilesystemCreation | *bool | SkipDefaultFilesystemCreation disables creation of the `default` filesystem.<br>The `default` filesystem group and `.config_fs` are still created. |
| cancelDeletion | bool | Cancel deletion of the cluster if it is in graceful destroy period, a disaster recovery mechanism |
| dpdkBaseMemoryMb | DpdkBaseMemoryMbOverride |  |
| machineIdentifierNodeRef | string | used to override machine identifier node reference for backend containers (drive, compute, etc.) |
| waitSinceIoProcessesUpTimeout | *metav1.Duration | how long to wait, once IO processes are reported up, before considering the container's applied<br>image settled. nil/0 (default): don't wait. |
| noReserveSpace | bool | configures the weka agent of this cluster's containers with [mounts] allocate_reserved_space=false.<br>applied only when a container is created; toggling it later does not reconfigure existing containers |

---

## CsiConfig

| JSON Field | Type | Description |
|------------|------|-------------|
| endpointsSubnets | []string | CIDR subnets to filter which management IPs are advertised to the CSI driver. Leave empty to advertise all. |
| csiGroup | string | CSI driver group name. Scopes CSI resources when multiple Weka clusters coexist in the same namespace. |
| advanced | *AdvancedCsiConfig | Advanced CSI driver settings. Should not be changed unless explicitly instructed by Weka support. |

---

## CosiConfig

| JSON Field | Type | Description |
|------------|------|-------------|
| cosiGroup | string | COSI driver group. Clusters with the same group share one driver, named <group>.cosi.weka.io,<br>run by the first of them. Each dot-separated part starts with a letter (the COSI sidecar checks<br>driver names as DNS-1035 labels). Default: <cluster name>.<namespace>, with "w" before a part<br>that starts with a digit. |
| enforceTrustedHttps | bool | Verify the certificate of the WEKA management API. Leave false while the cluster uses WEKA's<br>default self-signed certificate, which no client can verify. |

---

## PVCConfig

| JSON Field | Type | Description |
|------------|------|-------------|
| name | string | Name of the PersistentVolumeClaim to mount into all Weka containers. |
| path | string | Mount path inside the Weka container. Defaults to /opt/k8s-weka when empty. |

---

## RoleCoreIds

| JSON Field | Type | Description |
|------------|------|-------------|
| compute | []int |  |
| drive | []int |  |
| s3 | []int |  |
| nfs | []int |  |
| smbw | []int |  |
| dataServices | []int |  |

---

## EncryptionConfig

| JSON Field | Type | Description |
|------------|------|-------------|
| vault | *VaultConfig | Configures a HashiCorp Vault KMS for encryption key management. Recommended for production. |
| internal | *InternalEncryptionConfig | InternalConfig defines internal encryption settings, encryption key stored in weka configuration, for production systems use real KMS, however this mode can be useful to evaluate performance of encrypted filesystems |

---

## NfsConfig

| JSON Field | Type | Description |
|------------|------|-------------|
| interfaces | []string | Interfaces is the kernel interface used as the NFS interface-group port on each NFS host.<br>Ignored on cloud nodes (OCI/AWS, udpMode unset) |
| ipRanges | []string |  |

---

## S3Config

| JSON Field | Type | Description |
|------------|------|-------------|
| clusterCreateArgs | []string | No overlap validation, only appended to the cluster create command as-is<br>Useful for settings such as: `--envoy-max-requests 1150 --envoy-max-connections 1300 --envoy-max-pending-requests 1450`<br>Not propagated to already created cluster, and direct weka control should be used for that |

---

## SmbwConfig

| JSON Field | Type | Description |
|------------|------|-------------|
| clusterName | string | ClusterName is the SMB-W cluster name, defaults to "default" |
| domainName | string | DomainName is the domain name for SMB-W, required for SMB-W cluster creation |
| domainJoinSecret | string | DomainJoinSecret is the name of a Kubernetes Secret holding the domain-join password.<br>The Secret must live in the same namespace as this WekaCluster resource. The password<br>is read from one of the keys "password", "Password", or "PASSWORD".<br>The domain join is only performed when both UserName and DomainJoinSecret are set;<br>if either is empty the join is silently skipped. |
| userName | string | UserName is the domain user used to join the domain (e.g. "domain-admin").<br>Required (together with DomainJoinSecret) to trigger the domain join. |
| ipRanges | []string | IpRanges specifies floating IP ranges for SMB-W high availability |
| symlink | *bool | Creation-time configuration flags<br>Symlink enables symlink support for SMB-W shares |
| domainNetbiosName | string | DomainNetbiosName is the NetBIOS name for the domain |
| idmapBackend | string | IdmapBackend specifies the identity mapping backend (e.g., "ad", "rfc2307") |
| defaultDomainMappingFromId | *int | DefaultDomainMappingFromId is the start of the UID/GID range for default domain mapping |
| defaultDomainMappingToId | *int | DefaultDomainMappingToId is the end of the UID/GID range for default domain mapping |
| joinedDomainMappingFromId | *int | JoinedDomainMappingFromId is the start of the UID/GID range for joined domain mapping |
| joinedDomainMappingToId | *int | JoinedDomainMappingToId is the end of the UID/GID range for joined domain mapping |
| encryption | string | Encryption specifies the encryption level for SMB connections |
| scaleOutMode | string | ScaleOutMode specifies the scale-out mode for SMB-W clustering |
| smbConfExtra | string | SmbConfExtra contains additional smb.conf configuration |
| ipPools | []string | IpPools specifies IP pools for SMB-W service assignment |

---

## TelemetryConfig

| JSON Field | Type | Description |
|------------|------|-------------|
| exports | []TelemetryExport | List of telemetry exports to configure |

---

## CatalogConfig

| JSON Field | Type | Description |
|------------|------|-------------|
| enabled | bool | Enabled turns the catalog cluster on. Setting it to false destroys the catalog and deletes all its data. |
| pauseIngestion | bool | PauseIngestion stops ingesting every filesystem; the catalog and its data are kept. |
| indexInterval | string | IndexInterval is the spacing of each filesystem's ingests (e.g. "1d", "6h", "1d5h"); WEKA accepts 1 hour to 7 days. |
| retention | CatalogRetention | Retention sets how many access points WEKA keeps per tier. |

---

## WekaNuma

| JSON Field | Type | Description |
|------------|------|-------------|
| single | bool | Single, when true, confines the container to a single NUMA region |
| region | *int | Region is the NUMA region index to pin this container to |
| method | WekaNumaMethod | Method selects the enforcement mechanism |

---

## ClusterMetrics

| JSON Field | Type | Description |
|------------|------|-------------|
| containers | ContainersMetrics |  |
| ioStats | IoStats |  |
| drives | DriveMetrics |  |
| alertsCount | IntMetric |  |
| clusterStatus | StringMetric |  |
| capacity | CapacityMetrics |  |
| numFailures | map[string]FloatMetric |  |
| lastUpdate | metav1.Time |  |
| filesystem | FilesystemMetrics |  |

---

## ClusterPrinterColumns

| JSON Field | Type | Description |
|------------|------|-------------|
| computeContainers | StringMetric |  |
| driveContainers | StringMetric |  |
| drives | StringMetric |  |
| throughput | StringMetric |  |
| iops | StringMetric |  |
| filesystemCapacity | StringMetric | Information about filesystem capacity: Available/Used |
| capacity | StringMetric | Aggregated raw provisioned drive-sharing capacity per type, e.g. "TLC 100TiB / QLC 200TiB" |

---

## RoleTopologySpreadConstraints

| JSON Field | Type | Description |
|------------|------|-------------|
| compute | *runtime.RawExtension |  |
| drive | *runtime.RawExtension |  |
| s3 | *runtime.RawExtension |  |
| nfs | *runtime.RawExtension |  |
| smbw | *runtime.RawExtension |  |

---

## RoleAffinity

| JSON Field | Type | Description |
|------------|------|-------------|
| compute | *runtime.RawExtension |  |
| drive | *runtime.RawExtension |  |
| s3 | *runtime.RawExtension |  |
| nfs | *runtime.RawExtension |  |
| smbw | *runtime.RawExtension |  |

---

## DriveTypesRatio

| JSON Field | Type | Description |
|------------|------|-------------|
| tlc | int |  |
| qlc | int |  |

---

## NetworkSelector

| JSON Field | Type | Description |
|------------|------|-------------|
| subnet | string | CIDR subnet (e.g. 192.168.10.0/24) to filter interfaces. Only interfaces with an IP in this subnet are eligible.<br>When set together with deviceNames or pciDevices, both conditions apply: only the named or matched interfaces<br>that also hold an address in this subnet are selected. For management IPs, the address picked is the one within this subnet. |
| min | int | Minimum number of interfaces required from nodes matching this selector. |
| max | int | Maximum number of interfaces to select per node matching this selector. |
| deviceNames | []string | Interface names (e.g. eth1) to select. Combine with subnet to narrow these to the interface<br>holding an address in that subnet, which lets one selector cover nodes on different subnets.<br>The subnet narrowing is skipped for rdmaOnly selectors, whose interfaces may carry no address at all. |
| pciDevices | []PCIDevices | PCI vendor and device IDs of the NICs to select, as `lspci -nn` shows them ([vendorId:deviceId]).<br>An interface is selected when its PCI device matches any entry; with deviceNames, it must also be named there.<br>subnet, min, max and rdmaOnly then apply as for deviceNames. max keeps the first matches in entry order, then<br>PCI address order, or in deviceNames order when deviceNames is set. NICs of one model share an ID (both ports of a<br>card, every ENI or VNIC of a cloud VM): narrow with subnet or deviceNames; rdmaOnly selectors skip subnet.<br>VLAN, bond and other virtual interfaces have no PCI device of their own and never match.<br>When no interface matches, the pod fails if subnet or min is set; otherwise the selector selects nothing. |
| rdmaOnly | bool |  |
| disableRdma | bool |  |

---

## DpdkBaseMemoryMbOverride

| JSON Field | Type | Description |
|------------|------|-------------|
| drive | int |  |
| compute | int |  |
| s3 | int |  |
| nfs | int |  |
| smbw | int |  |
| dataServices | int |  |

---

## AdvancedCsiConfig

| JSON Field | Type | Description |
|------------|------|-------------|
| enforceTrustedHttps | bool |  |
| nodeLabels | map[string]string |  |
| nodeTolerations | []v1.Toleration |  |
| controllerLabels | map[string]string |  |
| controllerTolerations | []v1.Toleration |  |
| skipGarbageCollection | bool |  |

---

## VaultConfig

| JSON Field | Type | Description |
|------------|------|-------------|
| address | string | Vault address, e.g. "https://vault.example.com:8200". |
| role | string | Role to authenticate as in Vault. |
| authPath | string | Path under auth/ that the weka uses for login. defaults to "kubernetes" |
| transitPath | string | Transit engine mount path, defaults "transit". |
| method | string | Vault Auth method (only “kubernetes” is supported  on operator side.) |
| keyName | string | Name of the transit key. defaults to "weka-key" |

---

## InternalEncryptionConfig

| JSON Field | Type | Description |
|------------|------|-------------|
| enabled | bool |  |

---

## TelemetryExport

| JSON Field | Type | Description |
|------------|------|-------------|
| name | string | Name is the unique identifier for this export |
| sources | []string | Sources specifies which telemetry sources to export. "audit" is currently the only<br>source the Weka CLI accepts. |
| splunk | *SplunkExportConfig | Splunk configuration for Splunk HEC export |
| s3 | *S3ExportConfig | S3 configuration for export to an S3 or S3-compatible object store.<br>Mutually exclusive with Splunk; exactly one backend must be configured. |

---

## CatalogRetention

| JSON Field | Type | Description |
|------------|------|-------------|
| keepHourly | *int |  |
| keepDaily | *int |  |
| keepWeekly | *int |  |
| keepMonthly | *int |  |

---

## ContainersMetrics

| JSON Field | Type | Description |
|------------|------|-------------|
| drive | ContainerMetrics |  |
| compute | ContainerMetrics |  |
| s3 | *ContainerMetrics |  |
| nfs | *ContainerMetrics |  |

---

## IoStats

| JSON Field | Type | Description |
|------------|------|-------------|
| throughput | StatusThroughput |  |
| iops | StatusIops |  |

---

## DriveMetrics

| JSON Field | Type | Description |
|------------|------|-------------|
| counters | EntityStatefulNum |  |
| failures | []DriveFailures |  |

---

## CapacityMetrics

| JSON Field | Type | Description |
|------------|------|-------------|
| totalBytes | IntMetric |  |
| unprovisionedBytes | IntMetric |  |
| unavailableBytes | IntMetric |  |
| hotSpareBytes | IntMetric |  |

---

## FilesystemMetrics

| JSON Field | Type | Description |
|------------|------|-------------|
| totalProvisionedCapacity | IntMetric | TotalProvisionedCapacity is the sum of total_budget for all filesystems |
| totalUsedCapacity | IntMetric | TotalUsedCapacity is the sum of used_total for all filesystems |
| totalAvailableCapacity | IntMetric | TotalAvailableCapacity is the difference between TotalProvisionedCapacity and TotalUsedCapacity |
| totalProvisionedSSDCapacity | IntMetric | SSD-specific metrics |
| totalUsedSSDCapacity | IntMetric |  |
| totalAvailableSSDCapacity | IntMetric |  |
| hasTieredFilesystems | bool | Object Store metrics |
| totalObsCapacity | IntMetric |  |
| obsBucketCount | IntMetric |  |
| activeObsBucketCount | IntMetric |  |

---

## PCIDevices

| JSON Field | Type | Description |
|------------|------|-------------|
| vendorId | string | VendorId is the 4-digit hexadecimal PCI vendor ID |
| deviceId | string | DeviceId is the 4-digit hexadecimal PCI device ID |

---

## SplunkExportConfig

| JSON Field | Type | Description |
|------------|------|-------------|
| authTokenSecretRef | string | AuthTokenSecretRef references a secret containing the Splunk HEC authentication token.<br>Format: "secretName.keyName" where secretName is the name of the secret in the same namespace<br>and keyName is the key within the secret's data that contains the token. |
| endpoint | string | Endpoint is the Splunk HEC endpoint URL (maps to --target in weka CLI) |
| caCertSecretRef | *string | CACertSecretRef optionally references a secret containing a user-provided CA certificate PEM file.<br>Format: "secretName.keyName" where secretName is the name of the secret in the same namespace<br>and keyName is the key within the secret's data that contains the certificate.<br>Maps to --ca-cert in weka CLI. Empty string is treated same as nil (de-configures if was configured).<br>Mutually exclusive with VerifyWithClusterCACert. |
| allowUnverifiedCertificate | bool | AllowUnverifiedCertificate allows accessing without verifying the target certificate.<br>Maps to --allow-unverified-certificate in weka CLI. |
| verifyWithClusterCACert | bool | VerifyWithClusterCACert uses the Weka cluster's internal CA certificate to verify.<br>Maps to --verify-with-cluster-cacert in weka CLI.<br>Mutually exclusive with CACertSecretRef. |

---

## S3ExportConfig

| JSON Field | Type | Description |
|------------|------|-------------|
| bucketName | string | BucketName is the destination bucket telemetry events are written to.<br>Maps to --bucket-name in weka CLI. |
| region | string | Region is the bucket region (maps to --region in weka CLI). |
| endpoint | string | Endpoint optionally overrides the destination host and port or URL, for S3-compatible<br>object stores. Maps to --target in weka CLI. Leave empty to use the AWS endpoint for Region. |
| credentialsSecretRef | string | CredentialsSecretRef is the name of a secret in the same namespace holding the S3<br>credentials under the keys "accessKeyId" and "secretKey", which map to --access-key-id<br>and --secret-key in weka CLI. Both keys are required. |
| caCertSecretRef | *string | CACertSecretRef optionally names a secret in the same namespace holding a user-provided<br>CA certificate PEM under the key "ca.crt". Maps to --ca-cert in weka CLI.<br>Empty string is treated same as nil (de-configures if was configured).<br>Mutually exclusive with VerifyWithClusterCACert.<br>Note this names the whole secret, unlike the splunk export's caCertSecretRef, which takes<br>"secretName.keyName". |
| allowUnverifiedCertificate | bool | AllowUnverifiedCertificate allows accessing without verifying the target certificate.<br>Maps to --allow-unverified-certificate in weka CLI. |
| verifyWithClusterCACert | bool | VerifyWithClusterCACert uses the Weka cluster's internal CA certificate to verify.<br>Maps to --verify-with-cluster-cacert in weka CLI.<br>Mutually exclusive with CACertSecretRef. |

---

## ContainerMetrics

| JSON Field | Type | Description |
|------------|------|-------------|
| numContainers | EntityStatefulNum |  |
| processes | EntityStatefulNum |  |
| cpuUtilization | FloatMetric |  |

---

## StatusThroughput

| JSON Field | Type | Description |
|------------|------|-------------|
| read | IntMetric |  |
| write | IntMetric |  |

---

## StatusIops

| JSON Field | Type | Description |
|------------|------|-------------|
| read | IntMetric |  |
| write | IntMetric |  |
| metadata | IntMetric |  |
| total | IntMetric |  |

---

## EntityStatefulNum

| JSON Field | Type | Description |
|------------|------|-------------|
| active | IntMetric |  |
| created | IntMetric |  |
| desired | IntMetric |  |

---

## DriveFailures

| JSON Field | Type | Description |
|------------|------|-------------|
| serialId | string |  |
| wekaDriveId | string |  |

---

