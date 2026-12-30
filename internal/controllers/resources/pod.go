package resources

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/weka/go-weka-observability/instrumentation"
	weka "github.com/weka/weka-operator/pkg/weka-k8s-api/api/v1alpha1"
	k8sapiutil "github.com/weka/weka-operator/pkg/weka-k8s-api/util"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/weka/weka-operator/internal/capacityplanner"
	"github.com/weka/weka-operator/internal/config"
	"github.com/weka/weka-operator/internal/consts"
	"github.com/weka/weka-operator/internal/controllers/utils"
	"github.com/weka/weka-operator/internal/pkg/domain"
	"github.com/weka/weka-operator/internal/services"
	"github.com/weka/weka-operator/internal/services/discovery"
	"github.com/weka/weka-operator/pkg/util"
)

const (
	inPodHostBinds = "/host-binds"
	// appliedAnnotationsKey is used to store the annotations that were applied to the pod by the operator.
	appliedAnnotationsKey   = "weka.io/applied-annotations"
	kubectlAnnotationPrefix = "kubectl.kubernetes.io/"
)

// terminationGracePeriodSecondsMap gives per-mode grace periods; modes absent from it default to 1 year.
var terminationGracePeriodSecondsMap = map[string]int64{
	weka.WekaContainerModeDiscovery:      30,
	weka.WekaContainerModeDist:           60 * 5,
	weka.WekaContainerModeDriversDist:    60 * 5,
	weka.WekaContainerModeDriversLoader:  60,
	weka.WekaContainerModeDriversBuilder: 60 * 2,
	weka.WekaContainerModeAdhocOpWC:      60,
	weka.WekaContainerModeAdhocOp:        60,
	weka.WekaContainerModeEnvoy:          60 * 5,
	weka.WekaContainerModeForwarder:      60 * 5,
	weka.WekaContainerModeTelemetry:      60 * 5,
}

type WekaLocalStatusSlot struct {
	ClusterID string `json:"cluster_guid"`
}

type WekaLocalStatusContainer struct {
	Slots []WekaLocalStatusSlot `json:"slots"`
}

type WekaLocalStatusResponse map[string]WekaLocalStatusContainer

type PodFactory struct {
	container    *weka.WekaContainer
	nodeInfo     *discovery.DiscoveryNodeInfo
	featureFlags *domain.FeatureFlags // nil → old behavior (e.g. ad-hoc container)
	scheduling   services.SchedulingSettings
}

type WekaDriveResponse struct {
	HostId string `json:"host_id"`
}

type ShutdownInstructions struct {
	AllowStop      bool `json:"allow_stop"`
	AllowForceStop bool `json:"allow_force_stop"`
}

const globalPersistenceMountPath = "/opt/weka-global-persistence"

func additionalSecretVolumeName(key string) string { return key + "-secret" }

func NewPodFactory(container *weka.WekaContainer, nodeInfo *discovery.DiscoveryNodeInfo, ff *domain.FeatureFlags, scheduling services.SchedulingSettings) *PodFactory {
	return &PodFactory{
		nodeInfo:     nodeInfo,
		container:    container,
		featureFlags: ff,
		scheduling:   scheduling,
	}
}

func (f *PodFactory) Create(ctx context.Context, podImage *string) (*corev1.Pod, error) {
	labels := LabelsForWekaPod(f.container)
	annotations := AnnotationsForWekaPod(f.container.GetAnnotations(), nil)
	if f.container.Spec.DataServicesConfig != nil && f.container.Spec.DataServicesConfig.Catalog {
		annotations[consts.CatalogSizedAnnotation] = "true"
	}

	image := f.container.Spec.Image
	// podImage overrides the spec image; used when upgrading the weka image isn't allowed.
	if podImage != nil {
		image = *podImage
	}

	if image == "" {
		return nil, errors.New("image is required")
	}

	imagePullSecrets := []corev1.LocalObjectReference{}
	if f.container.Spec.ImagePullSecret != "" {
		imagePullSecrets = []corev1.LocalObjectReference{
			{Name: f.container.Spec.ImagePullSecret},
		}
	}

	netDevice := "udp"
	udpMode := "false"
	subnets := strings.Join(f.container.Spec.Network.DeviceSubnets, ",")
	managementIPsSelectors := ""
	if len(f.container.Spec.Network.ManagementIPsSelectors) > 0 {
		managementIPsSelectorsBytes, err := json.Marshal(f.container.Spec.Network.ManagementIPsSelectors)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal management ips selectors: %w", err)
		}
		managementIPsSelectors = string(managementIPsSelectorsBytes)
	}
	networkSelectors := ""
	if len(f.container.Spec.Network.Selectors) > 0 {
		networkSelectorsBytes, err := json.Marshal(f.container.Spec.Network.Selectors)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal network selectors: %w", err)
		}
		networkSelectors = string(networkSelectorsBytes)
	}
	// if subnet for devices auto-discovery or network selectors are set, we don't need to set the netDevice
	if subnets != "" || len(f.container.Spec.Network.Selectors) > 0 {
		netDevice = ""
	}
	gateway := f.container.Spec.Network.Gateway
	netmask := f.container.Spec.Network.Netmask
	if f.container.Spec.Network.EthDevice != "" {
		netDevice = f.container.Spec.Network.EthDevice
	}
	if len(f.container.Spec.Network.EthDevices) > 0 {
		netDevice = strings.Join(f.container.Spec.Network.EthDevices, ",")
	}
	if f.container.Spec.Network.UdpMode {
		udpMode = "true"
	}

	var terminationGracePeriodSeconds int64 = 60 * 60 * 24 * 365 // 1 year
	if val, ok := terminationGracePeriodSecondsMap[f.container.Spec.Mode]; ok {
		terminationGracePeriodSeconds = val
	}

	hostNetwork := false
	dnsPolicy := corev1.DNSPolicy(config.Config.DNSPolicy.K8sNetwork)
	if f.container.IsHostNetwork() {
		hostNetwork = true
		dnsPolicy = corev1.DNSPolicy(config.Config.DNSPolicy.HostNetwork)
	}
	// Defaults the API server would fill in (dnsPolicy, serviceAccountName, hostPath type, secret mode) are written
	// explicitly so the stored pod and the factory output compare equal.
	if dnsPolicy == "" {
		dnsPolicy = corev1.DNSClusterFirst
	}

	if f.container.Spec.TracesConfiguration == nil {
		f.container.Spec.TracesConfiguration = weka.GetDefaultTracesConfiguration()
	}

	tolerations := GetWekaPodTolerations(f.container, f.scheduling)
	debugSleep := config.Config.DebugSleep
	if f.container.Spec.GetOverrides().DebugSleepOnTerminate > 0 {
		debugSleep = f.container.Spec.GetOverrides().DebugSleepOnTerminate
	}

	hostsideContainerPersistence := f.nodeInfo.GetContainerPersistencePath(f.container.GetUID())
	hostsideSharedData := f.nodeInfo.GetContainerSharedDataPath(f.container.GetUID())
	hostsideClusterPersistence := fmt.Sprintf("%s/%s", f.nodeInfo.GetHostsideClusterPersistence(), "cluster-less")
	for _, ownerRef := range f.container.GetOwnerReferences() {
		if ownerRef.Kind == "WekaCluster" {
			clusterId := ownerRef.UID
			hostsideClusterPersistence = fmt.Sprintf("%s/%s", f.nodeInfo.GetHostsideClusterPersistence(), clusterId)
			break
		}
	}
	wekaPort := strconv.Itoa(f.container.GetPort())

	serviceAccountName := f.container.Spec.ServiceAccountName
	if serviceAccountName == "" {
		serviceAccountName = "default"
	}
	var priorityClassName string
	if f.container.GetNodeAffinity() != "" {
		priorityClassName = config.Config.PriorityClasses.Targeted
	} else {
		priorityClassName = config.Config.PriorityClasses.Initial
	}
	hgDetails := GetHugePagesDetails(f.container, f.featureFlags)

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:        f.container.Name,
			Namespace:   f.container.Namespace,
			Labels:      labels,
			Annotations: annotations,
		},
		Spec: corev1.PodSpec{
			Tolerations:                   tolerations,
			TopologySpreadConstraints:     f.container.Spec.TopologySpreadConstraints,
			Affinity:                      f.initAffinities(ctx, f.container.Spec.Affinity),
			ImagePullSecrets:              imagePullSecrets,
			TerminationGracePeriodSeconds: &terminationGracePeriodSeconds,
			HostNetwork:                   hostNetwork,
			HostPID:                       f.container.Spec.HostPID,
			DNSPolicy:                     dnsPolicy,
			PriorityClassName:             priorityClassName,
			Containers: []corev1.Container{
				{
					Image:           image,
					Name:            consts.WekaContainerName,
					ImagePullPolicy: corev1.PullIfNotPresent,
					Command:         []string{"python3", "/opt/weka_runtime.py"},
					SecurityContext: &corev1.SecurityContext{
						Privileged: &[]bool{true}[0],
						// weka_runtime.py needs root (devices, host paths, modules). Explicit, because images run here may
						// default to a non-root user: the sign tool image for drive operations does, for certification.
						RunAsUser: ptr.To(int64(0)),
					},
					Ports: func() []corev1.ContainerPort {
						if len(f.container.Spec.ExposePorts) == 0 {
							return nil
						}
						ports := make([]corev1.ContainerPort, len(f.container.Spec.ExposePorts))
						for i, port := range f.container.Spec.ExposePorts {
							ports[i] = corev1.ContainerPort{
								ContainerPort: int32(port),
								Protocol:      corev1.ProtocolTCP,
							}
						}
						return ports
					}(),
					VolumeMounts: func() []corev1.VolumeMount {
						mounts := []corev1.VolumeMount{
							{
								Name:      "dev",
								MountPath: "/dev",
							},
							{
								Name:      "run",
								MountPath: "/host/run",
							},
							{
								Name:      "sys",
								MountPath: "/sys",
							},
							{
								Name:      "weka-boot-scripts",
								MountPath: "/opt/weka_runtime.py",
								SubPath:   "weka_runtime.py",
							},
							{
								Name:      "weka-boot-scripts",
								MountPath: "/etc/syslog-ng/syslog-ng.conf",
								SubPath:   "syslog-ng.conf",
							},
							{
								Name:      "weka-boot-scripts",
								MountPath: "/usr/local/bin/weka",
								SubPath:   "run-weka-cli.sh",
							},
							{
								Name:      "weka-boot-scripts",
								MountPath: "/usr/local/bin/wekaauthcli",
								SubPath:   "run-weka-cli.sh",
							},
							{
								Name:      "osrelease",
								MountPath: "/hostside/etc/os-release",
							},
						}
						if !f.container.IsAdhocOpContainer() {
							mounts = append(mounts, corev1.VolumeMount{
								Name:      "hugepages",
								MountPath: "/dev/hugepages",
							})
						}
						if f.container.IsSmbwContainer() {
							mounts = append(mounts, corev1.VolumeMount{
								Name:      "smbw-shm",
								MountPath: "/dev/shm",
							})
						}
						return mounts
					}(),
					Env: []corev1.EnvVar{
						{
							Name:  "AGENT_PORT",
							Value: strconv.Itoa(f.container.GetAgentPort()),
						},
						{
							Name:  "WEKA_CONTAINER_ID",
							Value: string(f.container.GetUID()),
						},
						{
							Name:  "NAME",
							Value: f.container.Spec.WekaContainerName,
						},
						{
							Name:  "MODE",
							Value: f.container.Spec.Mode,
						},
						{
							Name:  "PORT",
							Value: wekaPort,
						},
						{
							Name:  "MEMORY",
							Value: hgDetails.WekaMemoryString,
						},
						{
							Name:  "DPDK_BASE_MEMORY_MB",
							Value: strconv.Itoa(f.container.Spec.DpdkBaseMemoryMb),
						},
						{
							Name:  "IS_IPV6",
							Value: strconv.FormatBool(f.container.Spec.Ipv6),
						},
						{
							Name:  "NETWORK_DEVICE",
							Value: netDevice,
						},
						{
							Name:  "SUBNETS",
							Value: subnets,
						},
						{
							Name:  "NETWORK_SELECTORS",
							Value: networkSelectors,
						},
						{
							Name:  "MANAGEMENT_IPS_SELECTORS",
							Value: managementIPsSelectors,
						},
						{
							Name:  "BIND_MANAGEMENT_ALL",
							Value: strconv.FormatBool(f.container.Spec.Network.BindManagementAll),
						},
						{
							Name:  "NET_GATEWAY",
							Value: gateway,
						},
						{
							Name:  "NET_NETMASK",
							Value: strconv.Itoa(netmask),
						},
						{
							Name:  "UDP_MODE",
							Value: udpMode,
						},
						{
							Name:  "NO_RESERVE_SPACE",
							Value: strconv.FormatBool(f.container.Spec.GetOverrides().NoReserveSpace),
						},
						{
							Name:  "WEKA_PORT",
							Value: wekaPort,
						},
						{
							Name:  "WEKA_CLI_DEBUG",
							Value: "0",
						},
						{
							Name:  "DIST_SERVICE",
							Value: f.container.Spec.DriversDistService,
						},
						{
							Name:  "DRIVERS_BUILD_ID",
							Value: util.StringPtrOrDefault(f.container.Spec.DriversBuildId, "auto"),
						},
						{
							Name:  "MAX_TRACE_CAPACITY_GB",
							Value: strconv.Itoa(f.container.Spec.TracesConfiguration.MaxCapacityPerIoNode * (f.container.Spec.NumCores + 1)),
						},
						{
							Name:  "ENSURE_FREE_SPACE_GB",
							Value: strconv.Itoa(f.container.Spec.TracesConfiguration.EnsureFreeSpace),
						},
						{
							Name:  "DUMPER_CONFIG_MODE",
							Value: string(f.container.Spec.TracesConfiguration.DumperConfigMode),
						},
						{
							Name:  "IMAGE_NAME",
							Value: image,
						},
						{
							Name:  "WEKA_OPERATOR_DEBUG_SLEEP",
							Value: strconv.Itoa(debugSleep),
						},
						// use Downward API to get the name of the node where the Pod is executing
						{
							Name: "NODE_NAME",
							ValueFrom: &corev1.EnvVarSource{
								FieldRef: &corev1.ObjectFieldSelector{
									FieldPath: "spec.nodeName",
								},
							},
						},
						{
							Name: "MANAGEMENT_IP",
							ValueFrom: &corev1.EnvVarSource{
								FieldRef: &corev1.ObjectFieldSelector{
									FieldPath: "status.podIP",
								},
							},
						},
						{
							Name: "POD_ID",
							ValueFrom: &corev1.EnvVarSource{
								FieldRef: &corev1.ObjectFieldSelector{
									FieldPath: "metadata.uid",
								},
							},
						},
						{
							Name: "POD_NAME",
							ValueFrom: &corev1.EnvVarSource{
								FieldRef: &corev1.ObjectFieldSelector{
									FieldPath: "metadata.name",
								},
							},
						},
						{
							Name: "POD_NAMESPACE",
							ValueFrom: &corev1.EnvVarSource{
								FieldRef: &corev1.ObjectFieldSelector{
									FieldPath: "metadata.namespace",
								},
							},
						},
						{
							Name:  "AUTO_REMOVE_TIMEOUT",
							Value: strconv.Itoa(int(f.container.Spec.AutoRemoveTimeout.Seconds())),
						},
						{
							Name:  "CPU_POLICY",
							Value: string(f.container.Spec.CpuPolicy),
						},
						{
							Name:  "SYSLOG_PACKAGE",
							Value: config.Config.SyslogPackage,
						},
						{
							Name:  "OTEL_EXPORTER_OTLP_ENDPOINT",
							Value: config.Config.Otel.ExporterOtlpEndpoint,
						},
						{
							Name:  "OTEL_SERVICE_NAME",
							Value: "weka-operator-runtime",
						},
						{
							Name:  "OTEL_SERVICE_VERSION",
							Value: config.Config.Version,
						},
						{
							Name:  "OTEL_LOGS_ENABLED",
							Value: "true",
						},
					},
				},
			},
			Volumes: func() []corev1.Volume {
				vols := []corev1.Volume{
					{
						Name: "osrelease",
						VolumeSource: corev1.VolumeSource{
							HostPath: &corev1.HostPathVolumeSource{
								Path: "/etc/os-release",
								Type: &[]corev1.HostPathType{corev1.HostPathFile}[0],
							},
						},
					},
					{
						Name: "dev",
						VolumeSource: corev1.VolumeSource{
							HostPath: &corev1.HostPathVolumeSource{
								Path: "/dev",
								Type: ptr.To(corev1.HostPathUnset),
							},
						},
					},
					{
						Name: "run",
						VolumeSource: corev1.VolumeSource{
							HostPath: &corev1.HostPathVolumeSource{
								Path: "/run",
								Type: ptr.To(corev1.HostPathUnset),
							},
						},
					},
					{
						Name: "sys",
						VolumeSource: corev1.VolumeSource{
							HostPath: &corev1.HostPathVolumeSource{
								Path: "/sys",
								Type: ptr.To(corev1.HostPathUnset),
							},
						},
					},
					{
						Name: "weka-boot-scripts",
						VolumeSource: corev1.VolumeSource{
							ConfigMap: &corev1.ConfigMapVolumeSource{
								LocalObjectReference: corev1.LocalObjectReference{
									Name: "weka-boot-scripts",
								},
								DefaultMode: &[]int32{0o777}[0],
							},
						},
					},
				}
				if !f.container.IsAdhocOpContainer() {
					vols = append(vols, corev1.Volume{
						Name: "hugepages",
						VolumeSource: corev1.VolumeSource{
							EmptyDir: &corev1.EmptyDirVolumeSource{
								Medium: corev1.StorageMedium(fmt.Sprintf("HugePages-%s", hgDetails.HugePagesK8sSuffix)),
							},
						},
					})
				}
				if f.container.IsSmbwContainer() {
					shmSizeLimit := resource.MustParse(config.Config.Smbw.ShmSize)
					vols = append(vols, corev1.Volume{
						Name: "smbw-shm",
						VolumeSource: corev1.VolumeSource{
							EmptyDir: &corev1.EmptyDirVolumeSource{
								Medium:    corev1.StorageMediumMemory,
								SizeLimit: &shmSizeLimit,
							},
						},
					})
				}
				return vols
			}(),
		},
	}

	if f.container.Spec.GetOverrides().PreRunScript != "" {
		pod.Spec.Containers[0].Env = append(pod.Spec.Containers[0].Env, corev1.EnvVar{
			Name:  "PRE_RUN_SCRIPT",
			Value: preRunScriptEnvValue(f.container.Spec.GetOverrides().PreRunScript),
		})
	}

	if f.container.Spec.PortRange != nil {
		envVars := []corev1.EnvVar{
			{
				Name:  "BASE_PORT",
				Value: strconv.Itoa(f.container.Spec.PortRange.BasePort),
			},
			{
				Name:  "PORT_RANGE",
				Value: strconv.Itoa(f.container.Spec.PortRange.PortRange),
			},
		}
		pod.Spec.Containers[0].Env = append(pod.Spec.Containers[0].Env, envVars...)
	}

	if config.Config.NetnsEnabled {
		hostsideSharedNetns := f.nodeInfo.GetHostsideSharedNetnsPath()
		pod.Spec.Containers[0].VolumeMounts = append(pod.Spec.Containers[0].VolumeMounts, corev1.VolumeMount{
			Name:             "host-shared-netns",
			MountPath:        inPodHostBinds + "/shared-netns",
			MountPropagation: &[]corev1.MountPropagationMode{corev1.MountPropagationBidirectional}[0],
		})

		pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{
			Name: "host-shared-netns",
			VolumeSource: corev1.VolumeSource{
				HostPath: &corev1.HostPathVolumeSource{
					Path: hostsideSharedNetns,
					Type: &[]corev1.HostPathType{corev1.HostPathDirectoryOrCreate}[0],
				},
			},
		})
	}

	if f.container.HasPersistentStorage() {
		// TODO: For now we are keeping ephemeral /opt/k8s-weka data along with global
		pod.Spec.Containers[0].VolumeMounts = append(pod.Spec.Containers[0].VolumeMounts,
			corev1.VolumeMount{
				Name:      "weka-container-persistence-dir",
				MountPath: inPodHostBinds + "/opt-weka",
			},
			corev1.VolumeMount{
				Name:      "weka-container-persistence-dir",
				MountPath: "/var/log",
				SubPath:   "var/log",
			},
			corev1.VolumeMount{
				Name: "weka-container-persistence-dir",
				// TODO: Should not use gethostsidepersistent
				MountPath: inPodHostBinds + "/boot-level",
				SubPath:   "tmpfss/boot-level",
			},
			corev1.VolumeMount{
				Name: "weka-container-shared-dir", // shared between node-agent and pods
				// TODO: Should not use gethostsidepersistent
				MountPath: inPodHostBinds + "/shared",
			},
			corev1.VolumeMount{
				Name:      "weka-cluster-persistence-dir",
				MountPath: inPodHostBinds + "/shared-configs",
				SubPath:   "shared-configs",
			},
		)

		// Telemetry container needs shared-configs mounted to /opt/weka/external_mounts/shared_boot_level
		// so that the telemetry gateway can auto-discover its configuration
		if f.container.IsTelemetry() {
			pod.Spec.Containers[0].VolumeMounts = append(pod.Spec.Containers[0].VolumeMounts, corev1.VolumeMount{
				Name:      "weka-cluster-persistence-dir",
				MountPath: "/opt/weka/external_mounts/shared_boot_level",
				SubPath:   "shared-configs",
			})
		}

		pod.Spec.Volumes = append(pod.Spec.Volumes,
			corev1.Volume{
				Name: "weka-container-persistence-dir",
				VolumeSource: corev1.VolumeSource{
					HostPath: &corev1.HostPathVolumeSource{
						Path: hostsideContainerPersistence,
						Type: &[]corev1.HostPathType{corev1.HostPathDirectoryOrCreate}[0],
					},
				},
			},
			corev1.Volume{
				Name: "weka-container-shared-dir",
				VolumeSource: corev1.VolumeSource{
					HostPath: &corev1.HostPathVolumeSource{
						Path: hostsideSharedData,
						Type: &[]corev1.HostPathType{corev1.HostPathDirectoryOrCreate}[0],
					},
				},
			},
			corev1.Volume{
				Name: "weka-cluster-persistence-dir",
				VolumeSource: corev1.VolumeSource{
					HostPath: &corev1.HostPathVolumeSource{
						Path: hostsideClusterPersistence,
						Type: &[]corev1.HostPathType{corev1.HostPathDirectoryOrCreate}[0],
					},
				},
			},
		)

		if f.container.Spec.PVC != nil {
			// TODO: Support Path from PVC, this might/will be needed EBS support at cloud, which is optional but preferable over increase of boot volume
			pod.Spec.Containers[0].VolumeMounts = append(pod.Spec.Containers[0].VolumeMounts, corev1.VolumeMount{
				Name:      "weka-container-global-persistence-dir",
				MountPath: globalPersistenceMountPath,
			})
			// Global PVC for all weka nodes
			pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{
				Name: "weka-container-global-persistence-dir",
				VolumeSource: corev1.VolumeSource{
					PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
						ClaimName: f.container.Spec.PVC.Name,
					},
				},
			})
			// lets inform runtime via env var on expected behaviour
			pod.Spec.Containers[0].Env = append(pod.Spec.Containers[0].Env, corev1.EnvVar{
				Name:  "WEKA_PERSISTENCE_MODE",
				Value: "global",
			})
		}
	}

	// Proxy and drive-with-sharing containers need access to proxy socket directory
	needsProxyMount := f.container.Spec.Mode == weka.WekaContainerModeSSDProxy ||
		(f.container.Spec.Mode == weka.WekaContainerModeDrive && f.container.UsesDriveSharing())

	if needsProxyMount {
		// Node-level path for proxy state (shared across all drive containers on the node)
		hostsideProxyPersistence := f.nodeInfo.GetHostsidePersistenceBaseLocation() + "/ssdproxy/"
		volumeName := "weka-proxy-socket-dir"
		pathType := corev1.HostPathDirectoryOrCreate

		pod.Spec.Containers[0].VolumeMounts = append(pod.Spec.Containers[0].VolumeMounts, corev1.VolumeMount{
			Name:      volumeName,
			MountPath: inPodHostBinds + "/ssdproxy",
		})

		pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{
			Name: volumeName,
			VolumeSource: corev1.VolumeSource{
				HostPath: &corev1.HostPathVolumeSource{
					Path: hostsideProxyPersistence,
					Type: &pathType,
				},
			},
		})
	}

	ssdProxyUuid := f.getSsdUidForAdhocOp()
	// Sign-drives adhoc operations with shared=true need access to ssdproxy socket
	if ssdProxyUuid != nil {
		volumeName := "weka-ssdproxy-local-socket"
		pathType := corev1.HostPathDirectoryOrCreate
		socketPath := path.Join(f.nodeInfo.GetContainerSharedDataPath(types.UID(*ssdProxyUuid)), "local-sockets/ssdproxy")

		pod.Spec.Containers[0].VolumeMounts = append(pod.Spec.Containers[0].VolumeMounts, corev1.VolumeMount{
			Name:      volumeName,
			MountPath: inPodHostBinds + "/ssdproxy-local-socket",
		})

		pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{
			Name: volumeName,
			VolumeSource: corev1.VolumeSource{
				HostPath: &corev1.HostPathVolumeSource{
					Path: socketPath,
					Type: &pathType,
				},
			},
		})
	}

	if f.container.IsDiscoveryContainer() {
		allowCosHugepageConfig := config.Config.GkeCompatibility.HugepageConfiguration.Enabled
		if allowCosHugepageConfig {
			globalCosHugepageSize := config.Config.GkeCompatibility.HugepageConfiguration.Size
			globalCosHugepageCount := config.Config.GkeCompatibility.HugepageConfiguration.Count
			// for discovery containers, set COS params for hugepages
			pod.Spec.Containers[0].Env = append(pod.Spec.Containers[0].Env,
				corev1.EnvVar{
					Name:  "WEKA_COS_ALLOW_HUGEPAGE_CONFIG",
					Value: "true",
				},
				corev1.EnvVar{
					Name:  "WEKA_COS_GLOBAL_HUGEPAGE_SIZE",
					Value: globalCosHugepageSize,
				},
				corev1.EnvVar{
					Name:  "WEKA_COS_GLOBAL_HUGEPAGE_COUNT",
					Value: strconv.Itoa(globalCosHugepageCount),
				},
			)
		}
	}

	if f.container.IsAdhocOpContainer() {
		instructionsBytes, err := json.Marshal(f.container.Spec.Instructions)
		if err != nil {
			return nil, err
		}

		pod.Spec.Containers[0].Env = append(pod.Spec.Containers[0].Env, corev1.EnvVar{
			Name:  "INSTRUCTIONS",
			Value: string(instructionsBytes),
		})
	}

	err := f.setResources(ctx, pod, hgDetails)
	if err != nil {
		return nil, err
	}

	if len(f.container.Spec.JoinIps) != 0 {
		pod.Spec.Containers[0].Env = append(pod.Spec.Containers[0].Env, corev1.EnvVar{
			Name:  "JOIN_IPS",
			Value: strings.Join(f.container.Spec.JoinIps, ","),
		})
	}

	if f.container.Spec.Network.NvidiaVfSingleIp != nil {
		pod.Spec.Containers[0].Env = append(pod.Spec.Containers[0].Env, corev1.EnvVar{
			Name:  "NVIDIA_VF_SINGLE_IP",
			Value: strconv.FormatBool(*f.container.Spec.Network.NvidiaVfSingleIp),
		})
	}

	if f.container.Spec.Mode == weka.WekaContainerModeDriversLoader && config.Config.Proxy != "" {
		pod.Spec.Containers[0].Env = append(pod.Spec.Containers[0].Env, corev1.EnvVar{
			Name:  "HTTPS_PROXY",
			Value: config.Config.Proxy,
		})
	}

	pod.Spec.ServiceAccountName = serviceAccountName

	if f.container.Spec.NodeInfoConfigMap != "" {
		pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{
			Name: "node-info",
			VolumeSource: corev1.VolumeSource{
				ConfigMap: &corev1.ConfigMapVolumeSource{
					LocalObjectReference: corev1.LocalObjectReference{
						Name: f.container.Spec.NodeInfoConfigMap,
					},
				},
			},
		})

		pod.Spec.Containers[0].VolumeMounts = append(pod.Spec.Containers[0].VolumeMounts, corev1.VolumeMount{
			Name:      "node-info",
			MountPath: "/etc/wekaio/node-info",
		})
	}

	if f.container.Spec.WekaSecretRef.SecretKeyRef != nil && f.container.Spec.WekaSecretRef.SecretKeyRef.Key != "" {
		pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{
			Name: "weka-credentials",
			VolumeSource: corev1.VolumeSource{
				Secret: &corev1.SecretVolumeSource{
					SecretName:  f.container.Spec.WekaSecretRef.SecretKeyRef.Key,
					DefaultMode: ptr.To(corev1.SecretVolumeSourceDefaultMode),
				},
			},
		})
		pod.Spec.Containers[0].VolumeMounts = append(pod.Spec.Containers[0].VolumeMounts, corev1.VolumeMount{
			Name:      "weka-credentials",
			MountPath: "/var/run/secrets/weka-operator/operator-user",
		})
	}

	for name, secret := range f.container.Spec.AdditionalSecrets {
		volumeName := additionalSecretVolumeName(name)
		pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{
			Name: volumeName,
			VolumeSource: corev1.VolumeSource{
				Secret: &corev1.SecretVolumeSource{
					SecretName:  secret,
					DefaultMode: ptr.To(corev1.SecretVolumeSourceDefaultMode),
				},
			},
		})
		pod.Spec.Containers[0].VolumeMounts = append(pod.Spec.Containers[0].VolumeMounts, corev1.VolumeMount{
			Name:      volumeName,
			MountPath: fmt.Sprintf("/var/run/secrets/weka-operator/%s", name),
		})
	}

	// DiscoveryContainer on GKE only will force boot to set up hugepages. This is managed via Helm configuration
	if f.container.IsDiscoveryContainer() {
		pod.Spec.Containers[0].VolumeMounts = append(pod.Spec.Containers[0].VolumeMounts,
			corev1.VolumeMount{
				Name:      "proc-sysrq-trigger",
				MountPath: "/hostside/proc/sysrq-trigger",
			},
			corev1.VolumeMount{
				Name:      "proc-cmdline",
				MountPath: "/hostside/proc/cmdline",
			},
		)
		pod.Spec.Volumes = append(pod.Spec.Volumes,
			corev1.Volume{
				Name: "proc-sysrq-trigger",
				VolumeSource: corev1.VolumeSource{
					HostPath: &corev1.HostPathVolumeSource{
						Path: "/proc/sysrq-trigger",
						Type: &[]corev1.HostPathType{corev1.HostPathFile}[0],
					},
				},
			},
			corev1.Volume{
				Name: "proc-cmdline",
				VolumeSource: corev1.VolumeSource{
					HostPath: &corev1.HostPathVolumeSource{
						Path: "/proc/cmdline",
						Type: &[]corev1.HostPathType{corev1.HostPathFile}[0],
					},
				},
			},
		)
	}

	if f.container.IsDriversContainer() { // Dependencies for driver-loader probably can be reduced
		f.setDriverDependencies(pod)
	}

	// Add OTEL packages installation init container only if explicitly configured
	if config.Config.Otel.PythonPackagesInstallerImage != "" {
		otelInitContainer := corev1.Container{
			Name:            otelInstallerContainerName,
			Image:           config.Config.Otel.PythonPackagesInstallerImage,
			ImagePullPolicy: corev1.PullIfNotPresent,
			Command: []string{
				"sh", "-c",
				`echo "=== OTEL Packages Installation ==="
echo "Using installer image: $(python3 --version)"
echo "Pip version: $(pip3 --version)"

# Create Python packages directory that will be shared with main container
mkdir -p /shared-python-packages

echo "Installing OpenTelemetry packages..."
if pip3 install --target /shared-python-packages --no-cache-dir \
    opentelemetry-api>=1.36.0 \
    opentelemetry-sdk>=1.36.0 \
    opentelemetry-exporter-otlp-proto-grpc>=1.36.0 \
    opentelemetry-semantic-conventions>=0.57b0; then
    
    echo "SUCCESS: OTEL packages installed successfully"
    echo "Installed packages:"
    ls -la /shared-python-packages/ | head -20
    
    # Create a marker file to indicate successful installation
    touch /shared-python-packages/.otel-packages-installed
    echo "Created success marker file"
else
    echo "ERROR: Failed to install OTEL packages"
    echo "Main container will fall back to standard logging"
    # Create a marker file to indicate installation failure
    touch /shared-python-packages/.otel-packages-failed
    echo "Created failure marker file"
fi

echo "=== OTEL Init Container Completed ==="`,
			},
			Resources: HelperContainerResources(),
			VolumeMounts: []corev1.VolumeMount{
				{
					Name:      "otel-packages",
					MountPath: "/shared-python-packages",
				},
			},
		}
		pod.Spec.InitContainers = append(pod.Spec.InitContainers, otelInitContainer)

		// Add volume for sharing Python packages between init container and main container
		pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{
			Name: "otel-packages",
			VolumeSource: corev1.VolumeSource{
				EmptyDir: &corev1.EmptyDirVolumeSource{},
			},
		})

		// Add volume mount to main container so it can access the installed packages
		pod.Spec.Containers[0].VolumeMounts = append(pod.Spec.Containers[0].VolumeMounts, corev1.VolumeMount{
			Name:      "otel-packages",
			MountPath: "/shared-python-packages",
		})

		// Add PYTHONPATH environment variable to main container
		pod.Spec.Containers[0].Env = append(pod.Spec.Containers[0].Env, corev1.EnvVar{
			Name:  "PYTHONPATH",
			Value: "/shared-python-packages:$PYTHONPATH",
		})
	}

	// Runs last, right before affinities: only here has the pod accumulated its mode-dependent
	// (smbw-shm) and config-dependent (otel-packages) volumes, so the collision scan below sees
	// the full, final set the operator actually uses rather than a static approximation of it.
	err = f.applyExtraVolumes(pod)
	if err != nil {
		return nil, err
	}

	err = f.setAffinities(ctx, pod)
	if err != nil {
		return nil, err
	}

	pod.Spec.SecurityContext = GetSecurityProfile()

	addCpuLimitEnv(pod)

	return pod, nil
}

// addCpuLimitEnv sets CPU_LIMIT, which the runtime compares with its cpuset size to detect kubelet's
// shared CPU pool (doc/operator/concepts/cpu-policy.md). Only for pods sized for exclusive CPUs: the
// runtime picks cores from its cpuset (CORE_IDS=auto), and every container has whole-core cpu and
// memory requests equal to limits. Not under DRA (a resource claim), whose cpuset comes from the claim.
func addCpuLimitEnv(pod *corev1.Pod) {
	main, err := GetWekaPodContainer(pod)
	if err != nil || len(pod.Spec.ResourceClaims) > 0 ||
		!slices.Contains(main.Env, corev1.EnvVar{Name: "CORE_IDS", Value: "auto"}) {
		return
	}
	cpu := main.Resources.Limits[corev1.ResourceCPU]
	if cpu.MilliValue()%1000 != 0 {
		return
	}
	all := slices.Concat(pod.Spec.InitContainers, pod.Spec.Containers)
	for i := range all {
		if !requestsEqualLimits(all[i].Resources) {
			return
		}
	}
	main.Env = append(main.Env, corev1.EnvVar{Name: "CPU_LIMIT", Value: strconv.FormatInt(cpu.Value(), 10)})
}

func requestsEqualLimits(r corev1.ResourceRequirements) bool {
	for _, name := range []corev1.ResourceName{corev1.ResourceCPU, corev1.ResourceMemory} {
		req, lim := r.Requests[name], r.Limits[name]
		if req.IsZero() || req.Cmp(lim) != 0 {
			return false
		}
	}
	return true
}

// applyExtraVolumes appends WekaContainerSpec.ExtraVolumes/ExtraVolumeMounts to the pod. It
// mounts into the weka container only: init containers run different images with hand-picked
// mounts and may lack the target directories.
//
// A collision is a hard error, not a silent skip: dropping the mount would leave a user's CA
// absent and weka trusting nothing, so it has to surface rather than degrade quietly.
func (f *PodFactory) applyExtraVolumes(pod *corev1.Pod) error {
	volumes, err := f.container.Spec.GetExtraVolumes()
	if err != nil {
		return fmt.Errorf("failed to parse extraVolumes: %w", err)
	}
	mounts := f.container.Spec.ExtraVolumeMounts
	if len(volumes) == 0 && len(mounts) == 0 {
		return nil
	}

	existingNames := make(map[string]struct{}, len(pod.Spec.Volumes))
	for i := range pod.Spec.Volumes {
		existingNames[pod.Spec.Volumes[i].Name] = struct{}{}
	}
	existingPaths := make(map[string]struct{}, len(pod.Spec.Containers[0].VolumeMounts))
	for _, m := range pod.Spec.Containers[0].VolumeMounts {
		existingPaths[path.Clean(m.MountPath)] = struct{}{}
	}

	declared := make(map[string]struct{}, len(volumes))
	for i := range volumes {
		v := &volumes[i]
		// A lenient decode drops a misspelled source field (secretname: for secretName:) and
		// leaves the Volume sourceless; the API server would then reject every pod create with an
		// opaque "must specify a volume type", so name the real cause here.
		if v.VolumeSource == (corev1.VolumeSource{}) {
			return fmt.Errorf("extraVolumes: %q has no volume source - check for a misspelled source field", v.Name)
		}
		// Re-enforced here, not just at admission: a name inactive in the current mode/config
		// would otherwise be accepted now and collide later when an operator upgrade adds it.
		if IsReservedVolumeName(v.Name) {
			return fmt.Errorf("extraVolumes: %q is a reserved volume name", v.Name)
		}
		if _, exists := existingNames[v.Name]; exists {
			return fmt.Errorf("extraVolumes: %q collides with an existing pod volume", v.Name)
		}
		if _, dup := declared[v.Name]; dup {
			return fmt.Errorf("extraVolumes: %q is declared more than once", v.Name)
		}
		declared[v.Name] = struct{}{}
	}

	for _, m := range mounts {
		if _, ok := declared[m.Name]; !ok {
			return fmt.Errorf("extraVolumeMounts: %q does not name a declared extraVolumes entry", m.Name)
		}
		cleanPath := path.Clean(m.MountPath)
		if IsReservedMountPath(cleanPath) {
			return fmt.Errorf("extraVolumeMounts: %q is a reserved mount path", m.MountPath)
		}
		if _, exists := existingPaths[cleanPath]; exists {
			return fmt.Errorf("extraVolumeMounts: %q collides with an existing mount path", m.MountPath)
		}
		existingPaths[cleanPath] = struct{}{}
	}

	pod.Spec.Volumes = append(pod.Spec.Volumes, volumes...)
	pod.Spec.Containers[0].VolumeMounts = append(pod.Spec.Containers[0].VolumeMounts, mounts...)
	return nil
}

func getUnhealthyTolerations() []corev1.Toleration {
	return []corev1.Toleration{
		{
			Key:      "node.kubernetes.io/not-ready",
			Operator: corev1.TolerationOpExists,
			Effect:   corev1.TaintEffectNoExecute,
		},
		{
			Key:      "node.kubernetes.io/unreachable",
			Operator: corev1.TolerationOpExists,
			Effect:   corev1.TaintEffectNoExecute,
		},
		{
			Key:      "node.kubernetes.io/network-unavailable",
			Operator: corev1.TolerationOpExists,
			Effect:   corev1.TaintEffectNoExecute,
		},
	}
}

// cordonTolerantModes are the modes that keep running on a cordoned node. A cordon means "no new user
// workloads", not "no node infrastructure": a node cordoned pending validation cannot pass a storage
// health check without its client, and the client cannot come up without its drivers and discovery.
// drivers-builder is here for a different reason: it is not node-local, it runs wherever its
// kernel/architecture nodeSelector matches, so once every node carrying a kernel is cordoned there is
// no host left to build that kernel's drivers on and every client on those nodes waits forever.
// Backends are deliberately absent — they have their own opt-in, scheduling.backendsTolerateCordon.
// Opt-in through the configuration policy's scheduling.tolerateCordon; off, none of these tolerate it
// (force-resign, discovery and backendsTolerateCordon excepted, see ToleratesCordon).
var cordonTolerantModes = []string{
	weka.WekaContainerModeClient,
	weka.WekaContainerModeDriversLoader,
	weka.WekaContainerModeDriversDist,
	weka.WekaContainerModeDriversBuilder,
	weka.WekaContainerModeDiscovery,
	weka.WekaContainerModeAdhocOp,
	weka.WekaContainerModeAdhocOpWC,
}

// IsClusterBackend reports whether container is one a WekaCluster runs on, as opposed to a client or a helper.
func IsClusterBackend(container *weka.WekaContainer) bool {
	return container.IsAllocatable() || container.IsSSDProxyContainer()
}

// CordonTaintKey is the taint kubernetes puts on a node when it is cordoned. The effect is always
// NoSchedule; there is no NoExecute variant, so a NoExecute toleration for this key matches nothing.
const CordonTaintKey = "node.kubernetes.io/unschedulable"

func CordonTaint() corev1.Taint {
	return corev1.Taint{Key: CordonTaintKey, Effect: corev1.TaintEffectNoSchedule}
}

func GetUnschedulableToleration() corev1.Toleration {
	return corev1.Toleration{
		Key:      CordonTaintKey,
		Operator: corev1.TolerationOpExists,
		Effect:   corev1.TaintEffectNoSchedule,
	}
}

// tolerationsCoverCordon reports whether tolerations grant placement on a cordoned node. Only a
// toleration naming CordonTaintKey counts: a keyless Operator=Exists — the NoSchedule expansion client
// and aux modes carry, or a catch-all a user put in rawTolerations for some unrelated taint — tolerates
// every NoSchedule taint, the cordon among them. Matching the cordon generically would therefore hand
// cordon tolerance to callers that never opted in, backends included.
func tolerationsCoverCordon(tolerations []corev1.Toleration) bool {
	var keyed []corev1.Toleration
	for _, t := range tolerations {
		if t.Key == CordonTaintKey {
			keyed = append(keyed, t)
		}
	}
	return util.CheckTolerations([]corev1.Taint{CordonTaint()}, keyed, nil)
}

// WithoutCordonTolerations drops every toleration naming CordonTaintKey. Cordon tolerance is granted by
// the policy alone (see ToleratesCordon), so user-supplied tolerations are filtered through this before
// reaching a pod: a cordon toleration someone writes into a spec would otherwise read back as an opt-in
// to NodeIneligibleReason while ToleratesCordon still refuses the pod, leaving a container planned onto
// a node it can never run on. Callers assembling a toleration list by hand must filter it the same way.
func WithoutCordonTolerations(tolerations []corev1.Toleration) []corev1.Toleration {
	return slices.DeleteFunc(slices.Clone(tolerations), func(t corev1.Toleration) bool {
		return t.Key == CordonTaintKey
	})
}

// ToleratesCordon reports whether container may be placed on a cordoned node. Every cordon decision in
// the operator goes through this rather than reading node.Spec.Unschedulable.
//
// It answers from the policy and the mode rather than from the pod's tolerations, mirroring the condition
// under which GetWekaPodTolerations adds the cordon toleration in the first place. Reading the pod's
// tolerations back would let two things that are not an opt-in decide: the keyless NoSchedule expansion
// client and aux modes carry, and the user's own tolerations copied onto the container — the latter
// placing backends on cordoned nodes without backendsTolerateCordon.
//
// backendsTolerateCordon covers the cluster backend modes and every helper in cordonTolerantModes, since a
// backend cannot complete its lifecycle on a cordoned node without them.
//
// Two modes tolerate it regardless of the policy. Force-resign is teardown (a drive container's deletion,
// or an explicit manual operation), and a cordoned node must not block deleting a cluster that lives on it.
// Discovery is a short inspection; without it, anything needing node info on a node that rebooted while
// cordoned (force-resign and other teardown steps included) would wait for it forever. On Google COS it may
// also set up hugepages and reboot a node that has none, which a node that ran WEKA pods already has.
func ToleratesCordon(container *weka.WekaContainer, scheduling services.SchedulingSettings) bool {
	if container.Spec.Mode == weka.WekaContainerModeDiscovery {
		return true
	}
	if container.Spec.Mode == weka.WekaContainerModeAdhocOp && container.Spec.Instructions != nil &&
		container.Spec.Instructions.Type == weka.InstructionTypeForceResignDrives {
		return true
	}
	if scheduling.BackendsTolerateCordon && !container.IsClientContainer() &&
		(IsClusterBackend(container) || slices.Contains(cordonTolerantModes, container.Spec.Mode)) {
		return true
	}
	return (scheduling.TolerateCordon || (scheduling.ClientsTolerateAll && !isBackendAdhocOp(container))) &&
		slices.Contains(cordonTolerantModes, container.Spec.Mode)
}

// backendAdhocInstructions run in adhoc-op containers on backend nodes; they stay out of
// clientsTolerateAll even though their mode is in cordonTolerantModes.
var backendAdhocInstructions = []weka.InstructionType{
	weka.InstructionTypeSignDrives,
	weka.InstructionTypeForceResignDrives,
	weka.InstructionTypeDiscoverDrives,
	weka.InstructionTypeKernelize,
}

func isBackendAdhocOp(container *weka.WekaContainer) bool {
	return container.Spec.Instructions != nil && slices.Contains(backendAdhocInstructions, container.Spec.Instructions.Type)
}

// ToleratesAll reports whether container gets an operator: Exists toleration from the policy's
// scheduling.clientsTolerateAll.
func ToleratesAll(container *weka.WekaContainer, scheduling services.SchedulingSettings) bool {
	return scheduling.ClientsTolerateAll && slices.Contains(cordonTolerantModes, container.Spec.Mode) && !isBackendAdhocOp(container)
}

// ClientTolerations are the tolerations the policy's scheduling settings add to a WekaClient's own
// toleration list, for paths that build it without a WekaContainer.
func ClientTolerations(scheduling services.SchedulingSettings) []corev1.Toleration {
	var tolerations []corev1.Toleration
	if scheduling.CordonTolerant() {
		tolerations = append(tolerations, GetUnschedulableToleration())
	}
	if scheduling.ClientsTolerateAll {
		tolerations = append(tolerations, corev1.Toleration{Operator: corev1.TolerationOpExists})
	}
	return tolerations
}

func getPressureTolerations() []corev1.Toleration {
	return []corev1.Toleration{
		{
			Key:      "node.kubernetes.io/disk-pressure",
			Operator: corev1.TolerationOpExists,
			Effect:   corev1.TaintEffectNoSchedule,
		},
		{
			Key:      "node.kubernetes.io/disk-pressure",
			Operator: corev1.TolerationOpExists,
			Effect:   corev1.TaintEffectNoExecute,
		},
		{
			Key:      "node.kubernetes.io/cpu-pressure",
			Operator: corev1.TolerationOpExists,
			Effect:   corev1.TaintEffectNoSchedule,
		},
		{
			Key:      "node.kubernetes.io/cpu-pressure",
			Operator: corev1.TolerationOpExists,
			Effect:   corev1.TaintEffectNoExecute,
		},
		{
			Key:      "node.kubernetes.io/memory-pressure",
			Operator: corev1.TolerationOpExists,
			Effect:   corev1.TaintEffectNoSchedule,
		},
		{
			Key:      "node.kubernetes.io/memory-pressure",
			Operator: corev1.TolerationOpExists,
			Effect:   corev1.TaintEffectNoExecute,
		},
	}
}

// wekaBaseTolerations returns the tolerations every Weka pod gets regardless of container mode: always
// shutdown-node, conditionally node-health (SkipUnhealthyToleration), always pressure. Shared by
// GetWekaPodTolerations and GetWekaPodTolerationsForCluster so the two can never drift apart.
func wekaBaseTolerations() []corev1.Toleration {
	tolerations := []corev1.Toleration{
		{
			Key:      "weka.io/shutdown-node",
			Operator: corev1.TolerationOpExists,
			Effect:   corev1.TaintEffectNoExecute,
		},
	}

	if !config.Config.SkipUnhealthyToleration {
		tolerations = append(tolerations, getUnhealthyTolerations()...)
	}

	return append(tolerations, getPressureTolerations()...)
}

func GetWekaPodTolerations(container *weka.WekaContainer, scheduling services.SchedulingSettings) []corev1.Toleration {
	tolerations := wekaBaseTolerations()

	if !config.Config.SkipClientNoScheduleToleration && container.Spec.Mode == weka.WekaContainerModeClient {
		tolerations = ExpandNoScheduleTolerations(tolerations)
	}

	auxModes := []string{
		weka.WekaContainerModeAdhocOp,
		weka.WekaContainerModeAdhocOpWC,
		weka.WekaContainerModeDriversLoader,
		weka.WekaContainerModeDiscovery,
	}
	if !config.Config.SkipAuxNoScheduleToleration && slices.Contains(auxModes, container.Spec.Mode) {
		tolerations = ExpandNoScheduleTolerations(tolerations)
	}

	if ToleratesCordon(container, scheduling) {
		tolerations = append(tolerations, GetUnschedulableToleration())
	}
	if ToleratesAll(container, scheduling) {
		tolerations = append(tolerations, corev1.Toleration{Operator: corev1.TolerationOpExists})
	}

	// expand with custom tolerations
	tolerations = append(tolerations, WithoutCordonTolerations(container.Spec.Tolerations)...)
	if ToleratesAll(container, scheduling) {
		// only these pods: deduping others would change the hash of pods already running
		return k8sapiutil.DedupeTolerations(tolerations)
	}
	return tolerations
}

// WekaPodBaseTolerations exports wekaBaseTolerations for callers with neither a live container nor a
// cluster to read custom tolerations from (the capacity planner's cluster-agnostic explore-nodes view).
func WekaPodBaseTolerations() []corev1.Toleration { return wekaBaseTolerations() }

// GetWekaPodTolerationsForCluster returns the tolerations a drive or compute container's pod would get for
// cluster, without a live container object. The capacity planner needs this at inventory-collection time,
// before any container exists, to decide which nodes it can actually schedule onto. It is faithful for
// drive and compute containers specifically: GetWekaPodTolerations' only container-dependent behavior
// besides a container's own custom tolerations is the client/aux-mode NoSchedule expansion, and drive/
// compute containers never have that mode, so their tolerations reduce to exactly this — the base set plus
// the cluster's tolerations/rawTolerations, the same inputs NewWekaContainerForWekaCluster
// (internal/controllers/factory/container_factory.go) copies onto a new container's Spec.Tolerations.
//
// The result covers a cordon only with backendsTolerateCordon, never through the cluster's own tolerations,
// which matches what GetWekaPodTolerations does to the same user input.
func GetWekaPodTolerationsForCluster(cluster *weka.WekaCluster, scheduling services.SchedulingSettings) []corev1.Toleration {
	return BackendTolerations(wekaBaseTolerations(), cluster, scheduling)
}

// BackendTolerations adds to base the tolerations a cluster's backends get from its spec and the policy.
func BackendTolerations(base []corev1.Toleration, cluster *weka.WekaCluster, scheduling services.SchedulingSettings) []corev1.Toleration {
	tolerations := WithoutCordonTolerations(
		k8sapiutil.ExpandTolerations(base, cluster.Spec.Tolerations, cluster.Spec.RawTolerations),
	)
	if scheduling.BackendsTolerateCordon {
		tolerations = append(tolerations, GetUnschedulableToleration())
	}
	return tolerations
}

// getSsdUidForAdhocOp returns the ssdproxy container UUID for a sign-drives adhoc op with
// shared=true, so the pod can be given access to that ssdproxy's socket; nil otherwise.
func (f *PodFactory) getSsdUidForAdhocOp() *string {
	if !f.container.IsAdhocOpContainer() {
		return nil
	}
	if f.container.Spec.Instructions == nil {
		return nil
	}
	if f.container.Spec.Instructions.Type != weka.InstructionTypeSignDrives {
		return nil
	}

	var payload struct {
		SsdProxyContainerUuid string `json:"ssd_proxy_container_uuid,omitempty"`
	}
	if err := json.Unmarshal([]byte(f.container.Spec.Instructions.Payload), &payload); err != nil {
		return nil
	}
	return &payload.SsdProxyContainerUuid
}

type HugePagesDetails struct {
	HugePagesStr          string
	HugePagesK8sSuffix    string
	HugePagesMb           int
	WekaMemoryString      string
	HugePagesResourceName corev1.ResourceName
}

// GetHugePagesOffset returns the hugepages offset for a container based on its mode and spec.
func GetHugePagesOffset(container *weka.WekaContainer) int {
	offset := container.Spec.HugepagesOffset
	// get default if not set
	if offset == 0 {
		switch container.Spec.Mode {
		case weka.WekaContainerModeDrive:
			if container.UsesDriveSharing() {
				offset = 200 * container.Spec.NumCores
			} else {
				offset = 200 * container.Spec.NumDrives
			}
		case weka.WekaContainerModeSSDProxy:
			if config.Config.DriveSharing.SsdProxyHugepagesOffsetMiB != 0 {
				offset = config.Config.DriveSharing.SsdProxyHugepagesOffsetMiB
			} else {
				offset = 200
			}
		default:
			offset = 200
		}
	}
	return offset
}

// AlignMemoryToHugepageBoundary rounds memoryMiB down to the nearest per-core 2MiB hugepage boundary.
// If numCores is 0, memoryMiB is returned unchanged.
func AlignMemoryToHugepageBoundary(memoryMiB, numCores int) int {
	if numCores <= 0 {
		return memoryMiB
	}
	alignmentMiB := numCores * 2 // 2 MiB per core
	return (memoryMiB / alignmentMiB) * alignmentMiB
}

// hugepagesMiB resolves the container's effective hugepages size in MiB. spec.resources
// hugepages-2Mi stands in for spec.hugepages, so a container with no hugepages sizing of its own
// (drivers-dist) can still request them; it only applies on a 2Mi-paged container.
func hugepagesMiB(container *weka.WekaContainer) int {
	mib := container.Spec.Hugepages
	if container.Spec.HugepagesSize != "1Gi" {
		if named, ok := container.Spec.NamedHugepages2MiMiB(); ok {
			mib = named
		}
	}
	return mib
}

// HugepagesRequest returns the hugepages resource name and quantity a pod factory puts into the
// pod's requests/limits for container, matching Spec.Hugepages / Spec.HugepagesSize.
func HugepagesRequest(container *weka.WekaContainer) (corev1.ResourceName, resource.Quantity) {
	mib := hugepagesMiB(container)

	// Named 2Mi resource is a DIFFERENT resource than the 1Gi one, so applyResourcesOverride adds
	// it alongside rather than replacing this one.
	var suffix, str string
	if container.Spec.HugepagesSize == "1Gi" {
		suffix = container.Spec.HugepagesSize
		str = fmt.Sprintf("%dGi", mib/1000)
	} else {
		suffix = "2Mi"
		str = fmt.Sprintf("%dMi", mib)
	}
	return corev1.ResourceName(corev1.ResourceHugePagesPrefix + suffix), resource.MustParse(str)
}

// GetHugePagesDetails returns hugepages details for a container based on its spec.
// ff is optional; for SSD proxy containers it controls DPDK memory accounting:
//   - without SsdProxyIncludesDpdkMemory: DPDK memory (config.Consts.SsdProxyDpdkMemoryMiB) is excluded
//     from --memory (managed externally by ssdproxy)
//   - with SsdProxyIncludesDpdkMemory: DPDK is accounted through weka, only the hugepages
//     offset buffer (HugepagesOffset) is subtracted from --memory
func GetHugePagesDetails(container *weka.WekaContainer, ff *domain.FeatureFlags) HugePagesDetails {
	hugePagesName, quantity := HugepagesRequest(container)
	hugePagesStr := quantity.String()
	hugePagesK8sSuffix := "2Mi"
	if container.Spec.HugepagesSize == "1Gi" {
		hugePagesK8sSuffix = "1Gi"
	}

	mib := hugepagesMiB(container)

	var wekaMemoryString string
	if container.Spec.HugepagesSize == "1Gi" {
		wekaMemoryString = fmt.Sprintf("%dGiB", mib/1000)
	} else {
		offset := GetHugePagesOffset(container)
		if container.Spec.Mode == weka.WekaContainerModeSSDProxy {
			if ff == nil || !ff.SsdProxyIncludesDpdkMemory {
				// DPDK memory is managed externally; exclude it from weka's --memory
				offset += config.Consts.SsdProxyDpdkMemoryMiB
			}
			// with SsdProxyIncludesDpdkMemory: ssdproxy accounts for DPDK through weka,
			// subtract only the hugepages offset buffer
		}
		memoryMiB := AlignMemoryToHugepageBoundary(mib-offset, container.Spec.NumCores)
		wekaMemoryString = fmt.Sprintf("%dMiB", memoryMiB)
	}

	return HugePagesDetails{
		HugePagesStr:          hugePagesStr,
		HugePagesK8sSuffix:    hugePagesK8sSuffix,
		WekaMemoryString:      wekaMemoryString,
		HugePagesResourceName: hugePagesName,
		HugePagesMb:           mib,
	}
}

// fullPcpusOnlyEffective resolves whether SMT/full-pcpus-only CPU alignment is
// active for this pod: either forced operator-wide via the Helm value, or
// auto-detected on this node's kubelet. The Helm value is read fresh on every
// call so flipping it takes effect without re-running node discovery.
func (f *PodFactory) fullPcpusOnlyEffective() bool {
	return config.Config.FullPcpusOnly || ptr.Deref(f.nodeInfo.NodeFullPcpusOnly, false)
}

// FullPcpusOnlyKnown reports whether fullPcpusOnlyEffective is decided: forced by the Helm value or detected on the node.
func FullPcpusOnlyKnown(nodeInfo *discovery.DiscoveryNodeInfo) bool {
	return config.Config.FullPcpusOnly || nodeInfo.NodeFullPcpusOnly != nil
}

func (f *PodFactory) setResources(ctx context.Context, pod *corev1.Pod, hgDetails HugePagesDetails) error {
	totalNumCores := f.container.Spec.NumCores
	if capacityplanner.SupportsExtraCores(f.container.Spec.Mode) {
		totalNumCores += f.container.Spec.ExtraCores
	}

	_, logger := instrumentation.CreateLogSpan(ctx, "setResources",
		"cores", totalNumCores,
		"mode", f.container.Spec.Mode,
		"cpuPolicy", f.container.Spec.CpuPolicy,
	)
	defer logger.End()

	cpuPolicy := f.container.Spec.CpuPolicy
	if !cpuPolicy.IsValid() {
		return fmt.Errorf("invalid CPU policy: %s", cpuPolicy)
	}

	if cpuPolicy == weka.CpuPolicyAuto {
		if f.nodeInfo.IsHt {
			cpuPolicy = weka.CpuPolicyDedicatedHT
		} else {
			cpuPolicy = weka.CpuPolicyDedicated
		}
	}

	// If cpuPolicy was resolved from auto, update the CPU_POLICY env var to reflect
	// the resolved policy so the runtime knows whether to use HT or non-HT core selection.
	// CPU_POLICY is unconditionally added to the env list earlier in buildEnvVars(), so the
	// loop will always find it; the search is kept explicit to avoid index fragility.
	if f.container.Spec.CpuPolicy == weka.CpuPolicyAuto && len(pod.Spec.Containers) > 0 {
		for i, env := range pod.Spec.Containers[0].Env {
			if env.Name == "CPU_POLICY" {
				pod.Spec.Containers[0].Env[i].Value = string(cpuPolicy)
				break
			}
		}
	}

	pod.Spec.Containers[0].Env = append(pod.Spec.Containers[0].Env, corev1.EnvVar{
		Name:  "CORES",
		Value: strconv.Itoa(f.container.Spec.NumCores),
	})

	var cpuRequestStr string
	var cpuLimitStr string

	resources := f.container.Spec.Resources
	if f.container.Spec.Resources == nil {
		resources = &weka.PodResourcesSpec{}
	}

	// topo drives the shared CPURequestCores helper (internal/capacityplanner/cpu.go), the SINGLE SOURCE
	// OF TRUTH for the dedicated/dedicated_ht integer core count, so the capacity planner's node-CPU gate
	// and this real pod request never drift. It resolves auto internally (already resolved above for the
	// CPU_POLICY env var; passing the resolved policy keeps the two paths in lockstep).
	cpuTopo := capacityplanner.NodeCPUTopology{IsHt: f.nodeInfo.IsHt, FullPcpusOnly: f.fullPcpusOnlyEffective()}
	switch cpuPolicy {
	case weka.CpuPolicyDedicatedHT, weka.CpuPolicyDedicated:
		// cpuPolicy is already the concrete resolved policy (auto handled above); feed it through so
		// CPURequestCores computes the same integer the planner charges, and does NOT re-resolve auto
		// (which would diverge from pod.go for auto+coreIds). See cpu.go.
		specForCPU := f.container.Spec
		specForCPU.CpuPolicy = cpuPolicy
		cpuRequestStr = fmt.Sprintf("%d", capacityplanner.CPURequestCores(&specForCPU, cpuTopo))
		cpuLimitStr = cpuRequestStr
	case weka.CpuPolicyManual:
		if resources.Limits.Cpu.IsZero() {
			cpuLimitStr = fmt.Sprintf("%dm", 1000*(totalNumCores+1))
			cpuRequestStr = fmt.Sprintf("%dm", 1000*totalNumCores+100)
		} else {
			cpuLimitStr = resources.Limits.Cpu.String()
			cpuRequestStr = resources.Requests.Cpu.String()
		}
	case weka.CpuPolicyShared:
		cpuLimitStr = resources.Limits.Cpu.String()
		cpuRequestStr = resources.Requests.Cpu.String()
	}

	if cpuPolicy == weka.CpuPolicyDedicatedHT {
		pod.Spec.Containers[0].Env = append(pod.Spec.Containers[0].Env, corev1.EnvVar{
			Name:  "CORE_IDS",
			Value: "auto",
		})
	}

	if cpuPolicy == weka.CpuPolicyDedicated {
		pod.Spec.Containers[0].Env = append(pod.Spec.Containers[0].Env, corev1.EnvVar{
			Name:  "CORE_IDS",
			Value: "auto",
		})
	}

	if cpuPolicy == weka.CpuPolicyManual {
		if len(f.container.Spec.CoreIds) == 0 {
			return errors.New("CPU policy manual is not supported without coreIds")
		}
		pod.Spec.Containers[0].Env = append(pod.Spec.Containers[0].Env, corev1.EnvVar{
			Name:  "CORE_IDS",
			Value: commaSeparated(f.container.Spec.CoreIds),
		})
	}

	if (cpuPolicy == weka.CpuPolicyManual || cpuPolicy == weka.CpuPolicyShared) &&
		len(f.container.Spec.NonDatapathCoreIds) > 0 {
		pod.Spec.Containers[0].Env = append(pod.Spec.Containers[0].Env, corev1.EnvVar{
			Name:  "NON_DATAPATH_CORE_IDS",
			Value: commaSeparated(f.container.Spec.NonDatapathCoreIds),
		})
	}

	memRequest := "7000Mi"
	memLimit := ""
	if f.container.IsDriversContainer() {
		memRequest = "3000M"
		cpuRequestStr = "500m"
		cpuLimitStr = "2000m"
		if f.container.Spec.AdditionalMemory != 0 {
			// 3000M is decimal megabytes; AdditionalMemory is MiB everywhere else in this file
			total := resource.MustParse("3000M")
			total.Add(*resource.NewQuantity(int64(f.container.Spec.AdditionalMemory)*1024*1024, resource.BinarySI))
			memRequest = total.String()
		}
	}
	if f.container.IsDriversBuilder() {
		cpuLimitStr = "16000m"
	}
	if slices.Contains([]string{weka.WekaContainerModeDiscovery}, f.container.Spec.Mode) {
		memRequest = "500M"
		cpuRequestStr = "500m"
		cpuLimitStr = "500m"
	}

	if f.container.Spec.Mode == weka.WekaContainerModeSSDProxy {
		cpuRequestStr = "500m"
		memRequest = "2500M"
		memLimit = "7500M"
		cpuLimitStr = "2000m"
	}

	if f.container.Spec.Mode == weka.WekaContainerModeClient {
		managementMemory := 1965
		perFrontendMemory := 3050
		buffer := 2000
		if resources.Requests.Memory.IsZero() {
			// Keyed on NumCores, not totalNumCores: ExtraCores only widens the pod's cpuset (the
			// runtime still gets CORES=NumCores, see above), so it needs no per-core weka memory.
			memRequest = fmt.Sprintf("%dMi", buffer+managementMemory+perFrontendMemory*f.container.Spec.NumCores+f.container.Spec.AdditionalMemory)
		} else {
			memRequest = resources.Requests.Memory.String()
			// A zero Quantity renders as "0", not "", so taking it unconditionally would defeat
			// the `memLimit == ""` fallback below and pin the limit at 0 against a real request.
			if !resources.Limits.Memory.IsZero() {
				memLimit = resources.Limits.Memory.String()
			}
		}
	}

	if f.container.Spec.Mode == weka.WekaContainerModeDrive {
		memRequest = fmt.Sprintf("%dMi", capacityplanner.DriveMemoryMiB(totalNumCores, f.container.Spec.NumDrives, f.container.Spec.AdditionalMemory))
	}

	if f.container.Spec.Mode == weka.WekaContainerModeCompute {
		memRequest = fmt.Sprintf("%dMi", capacityplanner.ComputeMemoryMiB(totalNumCores, f.container.Spec.AdditionalMemory))
	}

	if f.container.Spec.Mode == weka.WekaContainerModeS3 {
		s3Memory := 16000
		managementMemory := 2450
		perFrontendMemory := 2850 // 5.1.0.8-8.13
		perFrontendBuffer := 200
		buffer := 450
		total := buffer + managementMemory + s3Memory + (perFrontendMemory+perFrontendBuffer)*f.container.Spec.NumCores + f.container.Spec.AdditionalMemory
		memRequest = fmt.Sprintf("%dMi", total)
	}

	if f.container.Spec.Mode == weka.WekaContainerModeNfs {
		nfsMemory := 16000
		managementMemory := 2450
		perFrontendMemory := 2850 // 5.1.0.8-8.13
		perFrontendBuffer := 200
		buffer := 450
		total := buffer + managementMemory + nfsMemory + (perFrontendMemory+perFrontendBuffer)*f.container.Spec.NumCores + f.container.Spec.AdditionalMemory
		memRequest = fmt.Sprintf("%dMi", total)
	}

	if f.container.Spec.Mode == weka.WekaContainerModeSmbw {
		smbwMemory := 28000 //  for smbw service we should have minimum of 32GiB total
		managementMemory := 2450
		perFrontendMemory := 2850 // 5.1.0.8-8.13
		perFrontendBuffer := 200
		buffer := 450
		total := buffer + managementMemory + smbwMemory + (perFrontendMemory+perFrontendBuffer)*f.container.Spec.NumCores + f.container.Spec.AdditionalMemory
		memRequest = fmt.Sprintf("%dMi", total)
	}

	if f.container.Spec.Mode == weka.WekaContainerModeDataServices {
		managementMemory := 2450
		buffer := 450

		perDataServMemory := 4096 // 4GiB per dataserv process
		total := buffer + managementMemory + perDataServMemory*f.container.Spec.NumCores + f.container.Spec.AdditionalMemory

		if f.container.Spec.DataServicesConfig != nil && f.container.Spec.DataServicesConfig.Catalog {
			catalogMemory := 16384 // 16GiB for catalog
			total += catalogMemory
		}
		memRequest = fmt.Sprintf("%dMi", total)
	}

	if weka.IsOffPathSidecarMode(f.container.Spec.Mode) {
		total := 1024 + f.container.Spec.AdditionalMemory
		memRequest = fmt.Sprintf("%dMi", total)
		memLimit = fmt.Sprintf("%dMi", total+8192)
	}

	// Telemetry container has hardcoded resources: 1 CPU request, 4 CPUs limit, 4GiB RAM request, 32GiB RAM limit
	if f.container.Spec.Mode == weka.WekaContainerModeTelemetry {
		cpuRequestStr = "1"
		cpuLimitStr = "4"
		memRequest = "4Gi"
		memLimit = "32Gi"
	}

	// Adhoc-op containers (sign-drives, discover-drives, force-resign-drives, umount, etc.)
	// use minimal requests with generous headroom limits
	if f.container.IsAdhocOpContainer() {
		cpuRequestStr = "100m"
		memRequest = "128Mi"
		cpuLimitStr = "4"
		memLimit = "16Gi"
	}

	if memLimit == "" {
		memLimit = memRequest
	}

	requestedEphemeralStorage := "100Mi"
	if f.container.HasAgent() && !f.container.HasPersistentStorage() {
		// only /opt/weka/data/logs.loop takes 2G
		requestedEphemeralStorage = "2Gi"

		if f.container.IsWekaContainer() {
			requestedEphemeralStorage = "3.5Gi"
		}
	}

	// since this is HT, we are doubling num of cores on allocation
	logger.SetValues("cpuRequestStr", cpuRequestStr, "cpuLimitStr", cpuLimitStr, "memRequest", memRequest, "hugePages", hgDetails.HugePagesStr)
	pod.Spec.Containers[0].Resources = corev1.ResourceRequirements{
		Limits: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse(cpuLimitStr),
			corev1.ResourceMemory: resource.MustParse(memLimit),
		},
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:              resource.MustParse(cpuRequestStr),
			corev1.ResourceMemory:           resource.MustParse(memRequest),
			corev1.ResourceEphemeralStorage: resource.MustParse(requestedEphemeralStorage),
		},
	}

	// adhoc-op containers get no hugepages, matching the hugepages emptyDir guard above
	if !f.container.IsAdhocOpContainer() {
		res := &pod.Spec.Containers[0].Resources
		res.Limits[hgDetails.HugePagesResourceName] = resource.MustParse(hgDetails.HugePagesStr)
		res.Requests[hgDetails.HugePagesResourceName] = resource.MustParse(hgDetails.HugePagesStr)
	}

	if f.container.Spec.Mode == weka.WekaContainerModeDrive && !f.container.UsesDriveSharing() {
		pod.Spec.Containers[0].Resources.Requests[consts.ResourceDrives] = resource.MustParse(strconv.Itoa(f.container.Spec.NumDrives))
		pod.Spec.Containers[0].Resources.Limits[consts.ResourceDrives] = resource.MustParse(strconv.Itoa(f.container.Spec.NumDrives))
	} else if f.container.Spec.Mode == weka.WekaContainerModeDrive && f.container.UsesDriveSharing() {
		var capacityStr string
		// Drive sharing mode: request capacity from shared drives pool
		if f.container.HasContainerCapacity() {
			tlcCapacity, qlcCapacity := weka.GetTlcQlcCapacity(
				f.container.Spec.ContainerCapacity,
				f.container.Spec.DriveTypesRatio,
			)

			if tlcCapacity > 0 {
				tlcCapacityStr := strconv.Itoa(tlcCapacity)

				pod.Spec.Containers[0].Resources.Requests[consts.ResourceSharedDrivesCapacity] = resource.MustParse(tlcCapacityStr)
				pod.Spec.Containers[0].Resources.Limits[consts.ResourceSharedDrivesCapacity] = resource.MustParse(tlcCapacityStr)
			}

			if qlcCapacity > 0 {
				qlcCapacityStr := strconv.Itoa(qlcCapacity)

				pod.Spec.Containers[0].Resources.Requests[consts.ResourcesSharedDrivesCapacityQLC] = resource.MustParse(qlcCapacityStr)
				pod.Spec.Containers[0].Resources.Limits[consts.ResourcesSharedDrivesCapacityQLC] = resource.MustParse(qlcCapacityStr)
			}
		} else {
			// Total capacity = NumDrives * DriveCapacity (in GiB)
			totalCapacityGiB := f.container.Spec.NumDrives * f.container.Spec.DriveCapacity
			capacityStr = strconv.Itoa(totalCapacityGiB)

			pod.Spec.Containers[0].Resources.Requests[consts.ResourceSharedDrivesCapacity] = resource.MustParse(capacityStr)
			pod.Spec.Containers[0].Resources.Limits[consts.ResourceSharedDrivesCapacity] = resource.MustParse(capacityStr)
		}
	}

	shouldRequestNICs := false
	if f.container.Spec.Network.AllocateVfPerIoNode != nil {
		shouldRequestNICs = *f.container.Spec.Network.AllocateVfPerIoNode
	} else {
		shouldRequestNICs = f.nodeInfo.HasSupportedCloudProvider()
	}

	// Must agree with GetNetDevices and ShouldAllocateNICs: a container that requests
	// weka.io/weka-nics but never gets one allocated is unschedulable.
	shouldRequestNICs = shouldRequestNICs &&
		!utils.HasExplicitNetDevices(&f.container.Spec.Network) &&
		!f.container.Spec.Network.UdpMode &&
		f.container.ShouldJoinCluster()

	if shouldRequestNICs {
		pod.Spec.Containers[0].Resources.Requests[domain.WEKANICs] = resource.MustParse(strconv.Itoa(f.container.Spec.NumCores))
		pod.Spec.Containers[0].Resources.Limits[domain.WEKANICs] = resource.MustParse(strconv.Itoa(f.container.Spec.NumCores))
	}

	numa := f.container.Spec.Numa
	if numa != nil && numa.Single && numa.Region != nil {
		switch numa.Method {
		case "", weka.WekaNumaMethodDevicePlugin:
			numaResourceName := corev1.ResourceName(consts.WekaNumaRegionResourcePrefix + strconv.Itoa(*numa.Region))
			pod.Spec.Containers[0].Resources.Requests[numaResourceName] = resource.MustParse("1")
			pod.Spec.Containers[0].Resources.Limits[numaResourceName] = resource.MustParse("1")
		case weka.WekaNumaMethodDra:
			// The claim object itself (created in the wekacontainer reconciler, see
			// ensureNumaResourceClaimForCPUCount) requests dra.cpu/cpu capacity equal to
			// capacityplanner.CPURequestCores(&f.container.Spec, cpuTopo) — the exact same call
			// this function makes above to compute cpuRequestStr/cpuLimitStr for the
			// DedicatedHT/Dedicated cpuPolicy branch. That equality only holds for
			// dedicated/dedicated_ht (or auto resolving to one of them) — the claim ensure-step
			// rejects manual/shared cpu policies outright (see numaClaimCPUCount), so it's an
			// enforced invariant here, not a guarantee "by construction" for every cpu policy.
			// No extended resource is requested on this path.
			claimName := NumaClaimNameForContainer(f.container.Name)
			// Assign rather than append: setResources can run more than once against the same
			// pod object (e.g. a caller re-deriving the spec), and append would duplicate these
			// entries on a second invocation.
			pod.Spec.ResourceClaims = []corev1.PodResourceClaim{
				{
					Name:              consts.WekaNumaClaimName,
					ResourceClaimName: &claimName,
				},
			}
			pod.Spec.Containers[0].Resources.Claims = []corev1.ResourceClaim{
				{Name: consts.WekaNumaClaimName},
			}
		default:
			return fmt.Errorf("unsupported numa method %q", numa.Method)
		}
	}

	applyResourcesOverride(&pod.Spec.Containers[0].Resources, f.container.Spec.Resources)

	return nil
}

// applyResourcesOverride lets a spec.resources entry win over the mode-based sizing; entries
// left at zero stay with the calculation.
//
// Request and limit are written as a PAIR. Naming only one side would leave it against the
// computed other side, which can invert them — e.g. requests.memory=8Gi against the drivers
// baseline limit of 3000M — and kubelet rejects such a pod outright.
//
// hugepages-2Mi is written under its own literal name. On a 2Mi container that is the same key
// hgDetails already produced, so this just restates it; on a 1Gi container the two are different
// resources and the pod ends up requesting both, which is what naming a specific resource means.
func applyResourcesOverride(target *corev1.ResourceRequirements, override *weka.PodResourcesSpec) {
	if override == nil {
		return
	}
	apply := func(name corev1.ResourceName, request, limit resource.Quantity) {
		if request.IsZero() && limit.IsZero() {
			return
		}
		if request.IsZero() {
			request = limit
		}
		if limit.IsZero() {
			limit = request
		}
		target.Requests[name] = request
		target.Limits[name] = limit
	}
	apply(corev1.ResourceCPU, override.Requests.Cpu, override.Limits.Cpu)
	apply(corev1.ResourceMemory, override.Requests.Memory, override.Limits.Memory)
	apply(corev1.ResourceName(corev1.ResourceHugePagesPrefix+"2Mi"), override.Requests.Hugepages2Mi, override.Limits.Hugepages2Mi)
}

// NumaClaimNameForContainer returns the name of the namespace-scoped DRA ResourceClaim object
// created for a container's NUMA region confinement when Numa.Method is "dra". The object itself
// is created by the wekacontainer reconciler (ensureNumaResourceClaim); this helper keeps the
// naming convention shared between that ensure step and the pod wiring here.
func NumaClaimNameForContainer(containerName string) string {
	return containerName + "-numa"
}

func (f *PodFactory) initAffinities(ctx context.Context, affinity *corev1.Affinity) *corev1.Affinity {
	var result *corev1.Affinity
	if affinity != nil {
		result = affinity.DeepCopy()
	} else {
		result = &corev1.Affinity{}
	}

	osRequired := corev1.NodeSelectorRequirement{
		Key:      "kubernetes.io/os",
		Operator: corev1.NodeSelectorOpIn,
		Values:   []string{"linux"},
	}

	requireOnEveryTerm(result, osRequired)

	return result
}

// requireOnEveryTerm ANDs reqs into every required node-selector term: the terms are ORed, so a requirement
// added to one term only would let the other terms admit nodes that do not meet it. An empty term matches no
// node and is left empty, so it does not become a match-all branch; a term is created only when the
// required affinity is absent.
func requireOnEveryTerm(affinity *corev1.Affinity, reqs ...corev1.NodeSelectorRequirement) {
	addToEveryTerm(affinity, reqs, nil)
}

func addToEveryTerm(affinity *corev1.Affinity, exprs, fields []corev1.NodeSelectorRequirement) {
	if affinity.NodeAffinity == nil {
		affinity.NodeAffinity = &corev1.NodeAffinity{}
	}
	na := affinity.NodeAffinity
	if na.RequiredDuringSchedulingIgnoredDuringExecution == nil {
		na.RequiredDuringSchedulingIgnoredDuringExecution = &corev1.NodeSelector{NodeSelectorTerms: []corev1.NodeSelectorTerm{{
			MatchExpressions: exprs, MatchFields: fields,
		}}}
		return
	}
	terms := na.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
	for i := range terms {
		if isEmptyNodeSelectorTerm(terms[i]) {
			continue
		}
		terms[i].MatchExpressions = append(terms[i].MatchExpressions, exprs...)
		terms[i].MatchFields = append(terms[i].MatchFields, fields...)
	}
}

// ExcludeNotReadyNodes keeps the pod off nodes labelled domain.WekaLabelNotReady by the Node controller.
// Unlabelled nodes match, so a node not yet evaluated is never excluded.
func ExcludeNotReadyNodes(affinity *corev1.Affinity) {
	requireOnEveryTerm(affinity, corev1.NodeSelectorRequirement{
		Key:      domain.WekaLabelNotReady,
		Operator: corev1.NodeSelectorOpDoesNotExist,
	})
}

// RequireSsdProxyVersion keeps the pod off nodes whose ssdproxy runs the other version. Unlabelled nodes
// match, so a node with no proxy stays eligible.
func RequireSsdProxyVersion(affinity *corev1.Affinity, v2 bool) {
	requireOnEveryTerm(affinity, corev1.NodeSelectorRequirement{
		Key:      domain.WekaLabelSsdProxyVersion,
		Operator: corev1.NodeSelectorOpNotIn,
		Values:   []string{domain.SsdProxyVersionLabelValue(!v2)},
	})
}

// PinToNode restricts the pod to one node, matched by metadata.name because the hostname label can differ.
func PinToNode(affinity *corev1.Affinity, nodeName string) {
	addToEveryTerm(affinity, nil, []corev1.NodeSelectorRequirement{{
		Key:      "metadata.name",
		Operator: corev1.NodeSelectorOpIn,
		Values:   []string{nodeName},
	}})
}

// ExcludeNodes keeps the pod off the named nodes. The API takes one value per matchFields requirement.
func ExcludeNodes(affinity *corev1.Affinity, nodeNames []string) {
	if len(nodeNames) == 0 {
		return
	}
	fields := make([]corev1.NodeSelectorRequirement, 0, len(nodeNames))
	for _, name := range nodeNames {
		fields = append(fields, corev1.NodeSelectorRequirement{
			Key:      "metadata.name",
			Operator: corev1.NodeSelectorOpNotIn,
			Values:   []string{name},
		})
	}
	addToEveryTerm(affinity, nil, fields)
}

// isEmptyNodeSelectorTerm reports a term with no requirements, which Kubernetes treats as matching no node.
func isEmptyNodeSelectorTerm(term corev1.NodeSelectorTerm) bool {
	return len(term.MatchExpressions) == 0 && len(term.MatchFields) == 0
}

func (f *PodFactory) setAffinities(ctx context.Context, pod *corev1.Pod) error {
	//TODO: Set high priority class for node-bound containers
	var required []corev1.NodeSelectorRequirement
	if f.container.GetNodeAffinity() != "" {
		required = append(required, corev1.NodeSelectorRequirement{
			Key:      "kubernetes.io/hostname",
			Operator: corev1.NodeSelectorOpIn,
			Values:   []string{string(f.container.GetNodeAffinity())},
		})
	}
	// A container pinned in spec is matched by hostname only: its nodeSelector was applied when the node was
	// chosen, and requiring it again leaves the pod Pending forever once a label is removed, since
	// deletePodIfUnschedulable skips pinned pods. deleteIfNodeSelectorMismatch retires it on a mismatch.
	// Status-bound containers keep the selector: it holds a drivers builder to a node with its kernel.
	if f.container.Spec.NodeAffinity == "" {
		for k, v := range f.container.Spec.NodeSelector {
			required = append(required, corev1.NodeSelectorRequirement{
				Key:      k,
				Operator: corev1.NodeSelectorOpIn,
				Values:   []string{v},
			})
		}
	}
	requireOnEveryTerm(pod.Spec.Affinity, required...)

	clusterId := f.container.GetParentClusterId()
	if (f.container.IsAllocatable() || f.container.IsClientContainer()) && !f.container.Spec.NoAffinityConstraints {
		term := corev1.PodAffinityTerm{
			LabelSelector: &metav1.LabelSelector{},
			TopologyKey:   "kubernetes.io/hostname",
		}
		if f.container.HasFrontend() && !config.Config.AllowMultipleProtocolsPerNode {
			// we don't want to allow more than one s3 or client container per node
			// Other types of containers we validate to be once for cluster
			term.LabelSelector.MatchExpressions = []metav1.LabelSelectorRequirement{
				{
					Key:      domain.WekaLabelMode,
					Operator: metav1.LabelSelectorOpIn,
					Values:   domain.ContainerModesWithFrontend,
				},
			}
		} else {
			term.LabelSelector.MatchLabels = client.MatchingLabels{
				domain.WekaLabelClusterId: clusterId,
				domain.WekaLabelMode:      f.container.Spec.Mode,
			}

		}

		if pod.Spec.Affinity.PodAntiAffinity == nil {
			pod.Spec.Affinity.PodAntiAffinity = &corev1.PodAntiAffinity{
				RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{term},
			}
		} else {
			terms := pod.Spec.Affinity.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution
			terms = append(terms, term)
			pod.Spec.Affinity.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution = terms
		}

		if f.container.IsOffPathSidecar() {
			// schedule together with s3, required during scheduling
			term := corev1.PodAffinityTerm{
				LabelSelector: &metav1.LabelSelector{
					MatchLabels: map[string]string{
						"weka.io/mode":       weka.WekaContainerModeS3,
						"weka.io/cluster-id": clusterId,
					},
				},
				TopologyKey: "kubernetes.io/hostname",
			}
			if pod.Spec.Affinity.PodAffinity == nil {
				pod.Spec.Affinity.PodAffinity = &corev1.PodAffinity{
					RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{term},
				}
			} else {
				terms := pod.Spec.Affinity.PodAffinity.RequiredDuringSchedulingIgnoredDuringExecution
				terms = append(terms, term)
				pod.Spec.Affinity.PodAffinity.RequiredDuringSchedulingIgnoredDuringExecution = terms
			}
		}

		if f.container.IsTelemetry() {
			// schedule together with compute, required during scheduling
			term := corev1.PodAffinityTerm{
				LabelSelector: &metav1.LabelSelector{
					MatchLabels: map[string]string{
						"weka.io/mode":       weka.WekaContainerModeCompute,
						"weka.io/cluster-id": clusterId,
					},
				},
				TopologyKey: "kubernetes.io/hostname",
			}
			if pod.Spec.Affinity.PodAffinity == nil {
				pod.Spec.Affinity.PodAffinity = &corev1.PodAffinity{
					RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{term},
				}
			} else {
				terms := pod.Spec.Affinity.PodAffinity.RequiredDuringSchedulingIgnoredDuringExecution
				terms = append(terms, term)
				pod.Spec.Affinity.PodAffinity.RequiredDuringSchedulingIgnoredDuringExecution = terms
			}
		}
	}

	if f.container.Spec.NoAffinityConstraints {
		pod.Spec.Containers[0].Env = append(pod.Spec.Containers[0].Env, corev1.EnvVar{
			Name:  "MACHINE_IDENTIFIER",
			Value: string(f.container.GetUID()),
		})
	}

	return nil
}

func LabelsForWekaPod(container *weka.WekaContainer) map[string]string {
	labels := map[string]string{
		"app.kubernetes.io/name":    "WekaContainer",
		"app.kubernetes.io/part-of": "weka-operator",
		domain.LabelCreatedBy:       domain.LabelCreatedByWeka,
		"weka.io/mode":              container.Spec.Mode,
	}
	for k, v := range container.Labels {
		labels[k] = v
	}

	if container.GetParentClusterId() != "" {
		labels["weka.io/cluster-id"] = container.GetParentClusterId()
	}
	return labels
}

func AnnotationsForWekaPod(containerAnnotations, podAnnotations map[string]string) map[string]string {
	// keys the operator previously applied to the pod; dropped from the pod unless still on the container
	previouslyApplied := make(map[string]struct{})
	for key := range strings.SplitSeq(podAnnotations[appliedAnnotationsKey], ",") {
		previouslyApplied[key] = struct{}{}
	}

	finalAnnotations := make(map[string]string)
	for k, v := range FilterKubectlAnnotations(podAnnotations) {
		if _, applied := previouslyApplied[k]; !applied && k != appliedAnnotationsKey {
			finalAnnotations[k] = v
		}
	}

	containerAnnotations = FilterKubectlAnnotations(containerAnnotations)
	maps.Copy(finalAnnotations, containerAnnotations)
	if len(containerAnnotations) > 0 {
		finalAnnotations[appliedAnnotationsKey] = strings.Join(slices.Sorted(maps.Keys(containerAnnotations)), ",")
	}

	return finalAnnotations
}

// FilterKubectlAnnotations removes kubectl.kubernetes.io/* bookkeeping annotations that
// must not propagate from a parent CR to managed child resources.
func FilterKubectlAnnotations(annotations map[string]string) map[string]string {
	if annotations == nil {
		return nil
	}
	result := make(map[string]string, len(annotations))
	for k, v := range annotations {
		if !strings.HasPrefix(k, kubectlAnnotationPrefix) {
			result[k] = v
		}
	}
	return result
}

func commaSeparated(ints []int) string {
	var result []string
	for _, i := range ints {
		result = append(result, strconv.Itoa(i))
	}
	return strings.Join(result, ",")
}

func GetPodShutdownInstructionPathOnAgent(bootId string, pod *corev1.Pod) string {
	containerUid := pod.ObjectMeta.OwnerReferences[0].UID
	podUid := pod.UID
	return path.Join("/host-binds/shared/containers/", string(containerUid), "instructions", string(podUid), bootId)
}

func preRunScriptEnvValue(script string) string {
	return base64.StdEncoding.EncodeToString([]byte(script))
}

// PreRunScriptOutdated reports whether the pod was built with a different pre-run script than script.
func PreRunScriptOutdated(pod *corev1.Pod, script string) bool {
	c, err := GetWekaPodContainer(pod)
	if err != nil {
		return false
	}
	live := ""
	for _, e := range c.Env {
		if e.Name == "PRE_RUN_SCRIPT" {
			live = e.Value
		}
	}
	return live != preRunScriptEnvValue(script)
}

// GetWekaPodContainer returns a pointer to the weka container within the pod's
// spec, looked up by name (consts.WekaContainerName) rather than by index so
// callers never depend on container ordering. The returned pointer aliases the
// pod's slice, so mutations through it are reflected in the pod.
func GetWekaPodContainer(pod *corev1.Pod) (*corev1.Container, error) {
	if pod == nil {
		return nil, errors.New("nil pod")
	}
	for i := range pod.Spec.Containers {
		if pod.Spec.Containers[i].Name == consts.WekaContainerName {
			return &pod.Spec.Containers[i], nil
		}
	}
	return nil, errors.New("weka container not found in pod")
}

// GetWekaPodContainerStatus returns a pointer to the weka container's status,
// looked up by name rather than index.
func GetWekaPodContainerStatus(pod *corev1.Pod) (*corev1.ContainerStatus, error) {
	if pod == nil {
		return nil, errors.New("nil pod")
	}
	for i := range pod.Status.ContainerStatuses {
		if pod.Status.ContainerStatuses[i].Name == consts.WekaContainerName {
			return &pod.Status.ContainerStatuses[i], nil
		}
	}
	return nil, errors.New("weka container status not found in pod")
}
