# WekaClient

## API Types

- [WekaClient](#wekaclient)
- [WekaClientSpec](#wekaclientspec)
- [WekaClientStatus](#wekaclientstatus)
- [WekaClientList](#wekaclientlist)
- [PortRange](#portrange)
- [Network](#network)
- [ObjectReference](#objectreference)
- [TracesConfiguration](#tracesconfiguration)
- [PodResourcesSpec](#podresourcesspec)
- [WekahomeClientConfig](#wekahomeclientconfig)
- [UpgradePolicy](#upgradepolicy)
- [WekaClientSpecOverrides](#wekaclientspecoverrides)
- [PVCConfig](#pvcconfig)
- [ClientCsiConfig](#clientcsiconfig)
- [WekaNuma](#wekanuma)
- [ClientMetrics](#clientmetrics)
- [ClientPrinterColumns](#clientprintercolumns)
- [NetworkSelector](#networkselector)
- [PodResources](#podresources)
- [AdvancedCsiConfig](#advancedcsiconfig)
- [EntityStatefulNum](#entitystatefulnum)
- [PCIDevices](#pcidevices)

---

## WekaClient

| JSON Field | Type | Description |
|------------|------|-------------|
| spec | WekaClientSpec |  |
| status | WekaClientStatus |  |

---

## WekaClientSpec

| JSON Field | Type | Description |
|------------|------|-------------|
| image | string | full container image in format of quay.io/weka.io/weka-in-container:VERSION |
| imagePullSecret | string |  |
| port | int | if not set (0), weka will find a free port from the portRange |
| agentPort | int | if not set (0), weka will find a free port from the portRange |
| portRange | *PortRange | used for dynamic port allocation |
| nodeSelector | map[string]string |  |
| extraVolumes | *runtime.RawExtension | extra volumes added to every client pod, in the same shape as a PodSpec's `volumes`.<br>Names must not collide with operator-managed volumes; see<br>doc/operator/deployment/extra-volumes.md for the reserved names and paths. |
| extraVolumeMounts | []v1.VolumeMount | mounts for `extraVolumes`, applied to the weka container only (not init containers) |
| wekaSecretRef | string |  |
| network | Network |  |
| ipv6 | bool | prefer ipv6 on a data-path device that carries both address families.<br>It is not needed when network.deviceSubnets or a selector subnet is set, which already pin the<br>address family, nor when the device only has an ipv6 address. |
| driversDistService | string |  |
| joinIpPorts | []string |  |
| targetCluster | ObjectReference |  |
| cpuPolicy | CpuPolicy |  |
| cpuRequest | string |  |
| coresNum | int |  |
| extraCores | int | extraCores reserves additional CPUs for the pod on top of the weka FE cores. |
| coreIds | []int |  |
| nonDatapathCoreIds | []int |  |
| tracesConfiguration | *TracesConfiguration |  |
| tolerations | []string |  |
| rawTolerations | []v1.Toleration |  |
| serviceAccountName | string |  |
| additionalMemory | int | memory to add/decrease from "auto-calculated" memory |
| resources | *PodResourcesSpec | experimental: pod resources to be proxied as-is to the pod spec |
| hugepages | int | hugepages, value in megabytes |
| hugepagesOffset | *int | value in megabytes to offset |
| wekaHome | *WekahomeClientConfig |  |
| upgradePolicy | UpgradePolicy |  |
| allowHotUpgrade | bool |  |
| overrides | *WekaClientSpecOverrides |  |
| preRunScript | string | bash script run in each client container before it starts weka, e.g. to wait for a<br>node state the client depends on; a non-zero exit fails the container and kubelet retries it.<br>on change, crash-looping client pods are recreated with the new script; running pods, including<br>ones still blocked in the script, keep theirs until they are next recreated |
| autoRemoveTimeout | metav1.Duration | sets weka cluster-side timeout, if client is not coming back in specified duration it will be auto removed from cluster config |
| globalPVC | *PVCConfig |  |
| csiConfig | *ClientCsiConfig | EXPERIMENTAL, ALPHA STATE, should not be used in production: if set, allows to reuse the same csi resources for multiple clients |
| numa | *WekaNuma | Numa configures NUMA confinement for this client container |
| useNfs | bool | UseNfs deploys CSI over NFS and creates no weka client containers.<br>Immutable. |

---

## WekaClientStatus

| JSON Field | Type | Description |
|------------|------|-------------|
| conditions | []metav1.Condition |  |
| lastAppliedSpec | string |  |
| status | WekaClientStatusEnum |  |
| stats | *ClientMetrics |  |
| printer | ClientPrinterColumns |  |

---

## WekaClientList

| JSON Field | Type | Description |
|------------|------|-------------|
| items | []WekaClient |  |

---

## PortRange

| JSON Field | Type | Description |
|------------|------|-------------|
| basePort | int |  |
| portRange | int | number of ports to check for availability<br>if 0 - will check all ports from basePort to 65535 |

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

## ObjectReference

| JSON Field | Type | Description |
|------------|------|-------------|
| name | string |  |
| namespace | string |  |

---

## TracesConfiguration

| JSON Field | Type | Description |
|------------|------|-------------|
| maxCapacityPerIoNode | int |  |
| ensureFreeSpace | int |  |
| dumperConfigMode | DumperConfigMode |  |

---

## PodResourcesSpec

| JSON Field | Type | Description |
|------------|------|-------------|
| requests | PodResources |  |
| limits | PodResources |  |

---

## WekahomeClientConfig

| JSON Field | Type | Description |
|------------|------|-------------|
| cacertSecret | string |  |

---

## UpgradePolicy

| JSON Field | Type | Description |
|------------|------|-------------|
| type | UpgradePolicyType |  |

---

## WekaClientSpecOverrides

| JSON Field | Type | Description |
|------------|------|-------------|
| driversBuildId | *string | can be used to specify a build_id for a driver in the distributor service, keep empty for auto detection default |
| driversLoaderImage | string |  |
| machineIdentifierNodeRef | string | used to override machine identifier node reference for client containers |
| forceDrain | bool | unsafe operation, forces drain on the node where the container is running, should not be used unless instructed explicitly by weka personnel, the effect of drain is throwing away all IOs and acknowledging all umounts in unsafe manner |
| skipActiveMountsCheck | bool | option to skip active mounts check before deleting client containers |
| umountOnHost | bool | unsafe operation, runs nsenter in root namespace to umount all wekafs mounts visible on host |
| dropAffinityConstraints | bool | unsafe parameter, disables anti-affinities on client pods, allowing to schedule more than one client pod per node.<br>Running multiple clients for multiple clusters on the same node is not fully supported yet, and this flag should not be used in production. |
| wekaContainerName | string | override name used in weka local setup for the container<br>this can be used for integration with external client on the host |
| dpdkBaseMemoryMb | int |  |
| waitSinceIoProcessesUpTimeout | *metav1.Duration | how long to wait, once IO processes are reported up, before considering the container's applied<br>image settled. nil/0 (default): don't wait. |
| noReserveSpace | bool | configures the weka agent of this client's containers with [mounts] allocate_reserved_space=false.<br>applied only when a container is created; toggling it later does not reconfigure existing containers |

---

## PVCConfig

| JSON Field | Type | Description |
|------------|------|-------------|
| name | string | Name of the PersistentVolumeClaim to mount into all Weka containers. |
| path | string | Mount path inside the Weka container. Defaults to /opt/k8s-weka when empty. |

---

## ClientCsiConfig

| JSON Field | Type | Description |
|------------|------|-------------|
| csiGroup | string |  |
| disableControllerCreation | bool |  |
| advanced | *AdvancedCsiConfig |  |

---

## WekaNuma

| JSON Field | Type | Description |
|------------|------|-------------|
| single | bool | Single, when true, confines the container to a single NUMA region |
| region | *int | Region is the NUMA region index to pin this container to |
| method | WekaNumaMethod | Method selects the enforcement mechanism |

---

## ClientMetrics

| JSON Field | Type | Description |
|------------|------|-------------|
| containers | EntityStatefulNum |  |

---

## ClientPrinterColumns

| JSON Field | Type | Description |
|------------|------|-------------|
| containers | StringMetric |  |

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

## PodResources

| JSON Field | Type | Description |
|------------|------|-------------|
| cpu | resource.Quantity |  |
| memory | resource.Quantity |  |
| hugepages-2Mi | resource.Quantity | Hugepages2Mi is requested verbatim as the pod's hugepages-2Mi resource. 1Gi pages are<br>not settable through this field. |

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

## EntityStatefulNum

| JSON Field | Type | Description |
|------------|------|-------------|
| active | IntMetric |  |
| created | IntMetric |  |
| desired | IntMetric |  |

---

## PCIDevices

| JSON Field | Type | Description |
|------------|------|-------------|
| vendorId | string | VendorId is the 4-digit hexadecimal PCI vendor ID |
| deviceId | string | DeviceId is the 4-digit hexadecimal PCI device ID |

---

