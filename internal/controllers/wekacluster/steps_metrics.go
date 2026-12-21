// package wekacluster contains the reconciliation logic for WekaCluster resources
package wekacluster

import (
	"context"
	"fmt"
	"maps"
	"strconv"
	"sync"
	"time"

	"github.com/pkg/errors"
	"github.com/weka/go-steps-engine/lifecycle"
	"github.com/weka/go-steps-engine/throttling"
	"github.com/weka/go-weka-observability/instrumentation"
	weka "github.com/weka/weka-operator/pkg/weka-k8s-api/api/v1alpha1"
	"github.com/weka/weka-operator/pkg/weka-k8s-api/api/v1alpha1/condition"
	"github.com/weka/weka-operator/pkg/weka-k8s-api/util"
	apps "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/weka/weka-operator/internal/config"
	"github.com/weka/weka-operator/internal/controllers/allocator"
	"github.com/weka/weka-operator/internal/controllers/metrics"
	"github.com/weka/weka-operator/internal/controllers/resources"
	"github.com/weka/weka-operator/internal/services"
	"github.com/weka/weka-operator/internal/services/discovery"
	"github.com/weka/weka-operator/internal/services/kubernetes"
	util2 "github.com/weka/weka-operator/pkg/util"
	"github.com/weka/weka-operator/pkg/util/podexec"
)

// MonitoringServiceHashableSpec represents the fields that should trigger a monitoring service update
type MonitoringServiceHashableSpec struct {
	Image           string
	Labels          *util2.HashableMap
	Annotations     *util2.HashableMap
	Tolerations     []v1.Toleration
	NodeSelector    *util2.HashableMap
	ImagePullSecret string
	// Deployments are only updated when this hash changes, so the container's resources have to
	// take part in it -- otherwise a deployment created before they existed keeps running without.
	Resources string
}

// GetMonitoringServiceIdentifierLabels returns the core identifier labels used for pod lookup
func GetMonitoringServiceIdentifierLabels(cluster *weka.WekaCluster) map[string]string {
	return map[string]string{
		"app":                "weka-cluster-monitoring",
		"weka.io/cluster-id": string(cluster.GetUID()),
	}
}

// GetMonitoringServiceLabels returns the complete labels for the monitoring service deployment
func GetMonitoringServiceLabels(cluster *weka.WekaCluster) map[string]string {
	labels := GetMonitoringServiceIdentifierLabels(cluster)
	labels["app.kubernetes.io/created-by"] = "weka-operator"
	maps.Copy(labels, cluster.Labels)
	return labels
}

// GetMonitoringServiceAnnotations returns the annotations for the monitoring service
func GetMonitoringServiceAnnotations() map[string]string {
	return map[string]string{
		"prometheus.io/scrape": "true",
		"prometheus.io/port":   "8080",
		"prometheus.io/path":   "/metrics",
	}
}

// GetMonitoringServiceNodeSelector returns the node selector for the monitoring service
// Uses monitoring-specific node selector if configured, otherwise falls back to cluster's node selector
func GetMonitoringServiceNodeSelector(cluster *weka.WekaCluster) map[string]string {
	if config.Config.Metrics.Clusters.NodeSelector != nil {
		return config.Config.Metrics.Clusters.NodeSelector
	}
	return cluster.Spec.NodeSelector
}

// GetMonitoringServiceHash generates a hash for the monitoring service deployment
func GetMonitoringServiceHash(cluster *weka.WekaCluster) (string, error) {
	labels := GetMonitoringServiceLabels(cluster)
	annotations := GetMonitoringServiceAnnotations()
	tolerations := util.ExpandTolerations([]v1.Toleration{}, cluster.Spec.Tolerations, cluster.Spec.RawTolerations)
	nodeSelector := GetMonitoringServiceNodeSelector(cluster)

	var nodeSelectorHashable *util2.HashableMap
	if nodeSelector != nil {
		nodeSelectorHashable = util2.NewHashableMap(nodeSelector)
	}

	spec := MonitoringServiceHashableSpec{
		Image:           config.Config.Metrics.Clusters.Image,
		Labels:          util2.NewHashableMap(labels),
		Annotations:     util2.NewHashableMap(annotations),
		Tolerations:     tolerations,
		NodeSelector:    nodeSelectorHashable,
		ImagePullSecret: cluster.Spec.ImagePullSecret,
		Resources:       resources.HelperContainerResourcesID(),
	}

	return util2.HashStruct(spec)
}

// GetThrottledMetricsSteps returns the metrics steps with appropriate throttling settings
func GetThrottledMetricsSteps(loop *wekaClusterReconcilerLoop) []lifecycle.Step {
	return []lifecycle.Step{
		&lifecycle.SimpleStep{
			Run:  loop.UpdateContainersCounters,
			Name: "UpdateContainersCounters",
			Predicates: lifecycle.Predicates{
				lifecycle.BoolValue(config.Config.Metrics.Containers.Enabled),
			},
			Throttling: &throttling.ThrottlingSettings{
				Interval: config.Config.Metrics.Containers.PollingRate,
			},
			ContinueOnError: true,
		},
		&lifecycle.GroupedSteps{
			Name: "ThrottledMetricsSteps",
			Predicates: lifecycle.Predicates{
				lifecycle.BoolValue(config.Config.Metrics.Clusters.Enabled),
			},
			Steps: []lifecycle.Step{
				&lifecycle.SimpleStep{
					Run:  loop.UpdateWekaStatusMetrics,
					Name: "UpdateWekaStatusMetrics",
					Predicates: lifecycle.Predicates{
						func() bool {
							for _, c := range loop.cluster.Status.Conditions {
								if c.Type == condition.CondClusterCreated {
									if time.Since(c.LastTransitionTime.Time) > time.Second*5 {
										return true
									}
								}
							}
							return false
						},
						lifecycle.IsNotFunc(loop.cluster.IsTerminating),
					},
					Throttling: &throttling.ThrottlingSettings{
						Interval: config.Config.Metrics.Clusters.PollingRate,
					},
					ContinueOnError: true,
				},
				&lifecycle.SimpleStep{
					Run:  loop.EnsureClusterMonitoringService,
					Name: "EnsureClusterMonitoringService",
					Throttling: &throttling.ThrottlingSettings{
						Interval: config.Config.Metrics.Clusters.PollingRate,
					},
					ContinueOnError: true,
				},
			},
		},
	}
}

func (r *wekaClusterReconcilerLoop) UpdateContainersCounters(ctx context.Context) error {
	cluster := r.cluster
	containers := r.containers
	roleCreatedCounts := &sync.Map{}
	roleActiveCounts := &sync.Map{}
	driveCreatedCounts := &sync.Map{}
	maxCpu := map[string]float64{}

	template := allocator.GetWekaClusterTemplate(cluster.Spec.Dynamic)

	if cluster.Status.Stats == nil {
		cluster.Status.Stats = &weka.ClusterMetrics{}
	}

	// Idea to bubble up from containers, TODO: Actually use metrics and not accumulated status
	for _, container := range containers {
		// count Active containers
		if container.Status.Status == weka.Running && container.Status.ClusterContainerID != nil {
			tickCounter(roleActiveCounts, container.Spec.Mode, 1)
		}
		// count Created containers
		if container.Status.Status != weka.PodNotRunning {
			tickCounter(roleCreatedCounts, container.Spec.Mode, 1)
			if container.Spec.Mode == weka.WekaContainerModeDrive {
				tickCounter(driveCreatedCounts, container.Spec.Mode, int64(max(container.Spec.NumDrives, 1)))
			}
		}

		if container.Status.Stats == nil {
			continue
		}

		if container.Status.Stats.CpuUsage.GetValue() > 0.0 {
			if container.Status.Stats.CpuUsage.GetValue() > maxCpu[container.Spec.Mode] {
				maxCpu[container.Spec.Mode] = container.Status.Stats.CpuUsage.GetValue()
			}
		}
	}

	// calculate desired counts. Under a planner-managed template (clusterCapacity, or acting as a
	// daemonset) the planner drives the container count dynamically, so a fixed "desired" is not known
	// in advance: clusterCapacity leaves it 0 so the printer column omits it. The daemonset's container and
	// drive counts are written by buildDaemonsetContainers when it plans, and left untouched here.
	// This keys on IsPlannerManaged: in daemonset mode the template's counts are just placeholder
	// floors/fallbacks, not a description of the cluster.
	plannerManaged := allocator.IsPlannerManaged(cluster.Spec.Dynamic)
	daemonset := cluster.Spec.Dynamic.UsesAutoFullDrives()
	if plannerManaged {
		if !daemonset {
			cluster.Status.Stats.Containers.Compute.Containers.Desired = 0
			cluster.Status.Stats.Containers.Drive.Containers.Desired = 0
		}
	} else {
		cluster.Status.Stats.Containers.Compute.Containers.Desired = weka.IntMetric(template.Containers.Compute)
		cluster.Status.Stats.Containers.Drive.Containers.Desired = weka.IntMetric(template.Containers.Drive)
	}
	s3Daemonset := cluster.Spec.S3ActsAsDaemonset()
	s3Tracked := template.Containers.S3 > 0 || s3Daemonset
	if s3Tracked && cluster.Status.Stats.Containers.S3 == nil {
		cluster.Status.Stats.Containers.S3 = &weka.ContainerMetrics{}
	}
	// Per-node S3's desired count is written by buildDaemonsetContainers.
	if s3 := cluster.Status.Stats.Containers.S3; s3 != nil && !s3Daemonset {
		desired := 0
		if template.Containers.S3 > 0 {
			desired = template.Containers.S3
		}
		s3.Containers.Desired = weka.IntMetric(desired)
	}
	if template.Containers.Nfs != 0 {
		if cluster.Status.Stats.Containers.Nfs == nil {
			cluster.Status.Stats.Containers.Nfs = &weka.ContainerMetrics{}
		}
		cluster.Status.Stats.Containers.Nfs.Containers.Desired = weka.IntMetric(template.Containers.Nfs)
	}

	switch {
	case plannerManaged:
		// The plan is the desired state, and it is already written onto the containers the planner
		// created, so read it back from their specs. The cluster-wide template cannot stand in for it:
		// its drive count is a single number, while this mode sizes every node from its own drives.
		var desiredDrives, driveCores, computeCores int
		for i := range containers {
			switch containers[i].Spec.Mode {
			case weka.WekaContainerModeDrive:
				desiredDrives += containers[i].Spec.NumDrives
				driveCores += containers[i].Spec.NumCores
			case weka.WekaContainerModeCompute:
				computeCores += containers[i].Spec.NumCores
			}
		}
		if !daemonset {
			cluster.Status.Stats.Drives.DriveCounters.Desired = weka.IntMetric(desiredDrives)
		}
		cluster.Status.Stats.Containers.Drive.Processes.Desired = weka.IntMetric(driveCores)
		cluster.Status.Stats.Containers.Compute.Processes.Desired = weka.IntMetric(computeCores)
	case template.ContainerCapacity > 0:
		desiredDrives := 0
		for i := range containers {
			container := containers[i]
			if container.Spec.Mode == weka.WekaContainerModeDrive && container.Status.Allocations != nil {
				desiredDrives += len(container.Status.Allocations.VirtualDrives)
			}
		}
		cluster.Status.Stats.Drives.DriveCounters.Desired = weka.IntMetric(desiredDrives)
	default:
		cluster.Status.Stats.Drives.DriveCounters.Desired = weka.IntMetric(template.Containers.Drive * template.NumDrives)
	}
	if !plannerManaged {
		cluster.Status.Stats.Containers.Compute.Processes.Desired = weka.IntMetric(max(int64(template.Cores.Compute), 1) * int64(template.Containers.Compute))
		cluster.Status.Stats.Containers.Drive.Processes.Desired = weka.IntMetric(max(int64(template.Cores.Drive), 1) * int64(template.Containers.Drive))
	}

	// propagate "created" counters
	cluster.Status.Stats.Containers.Compute.Containers.Created = weka.IntMetric(getCounter(roleCreatedCounts, weka.WekaContainerModeCompute))
	cluster.Status.Stats.Containers.Drive.Containers.Created = weka.IntMetric(getCounter(roleCreatedCounts, weka.WekaContainerModeDrive))

	// propagate "active" counters for these that not exposed explicitly in weka status --json
	if s3Tracked {
		cluster.Status.Stats.Containers.S3.Containers.Active = weka.IntMetric(getCounter(roleActiveCounts, weka.WekaContainerModeS3))
	}
	if template.Containers.Nfs != 0 {
		cluster.Status.Stats.Containers.Nfs.Containers.Active = weka.IntMetric(getCounter(roleActiveCounts, weka.WekaContainerModeNfs))
	}

	// fill in utilization
	if maxCpu[weka.WekaContainerModeCompute] > 0 {
		cluster.Status.Stats.Containers.Compute.CpuUtilization = weka.NewFloatMetric(maxCpu[weka.WekaContainerModeCompute])
	}

	if maxCpu[weka.WekaContainerModeDrive] > 0 {
		cluster.Status.Stats.Containers.Drive.CpuUtilization = weka.NewFloatMetric(maxCpu[weka.WekaContainerModeDrive])
	}

	if s3Tracked && maxCpu[weka.WekaContainerModeS3] > 0 {
		cluster.Status.Stats.Containers.S3.CpuUtilization = weka.NewFloatMetric(maxCpu[weka.WekaContainerModeS3])
	}

	// prepare printerColumns
	cluster.Status.PrinterColumns.ComputeContainers = weka.StringMetric(cluster.Status.Stats.Containers.Compute.Containers.String())
	cluster.Status.PrinterColumns.DriveContainers = weka.StringMetric(cluster.Status.Stats.Containers.Drive.Containers.String())
	cluster.Status.PrinterColumns.Drives = weka.StringMetric(cluster.Status.Stats.Drives.DriveCounters.String())
	cluster.Status.PrinterColumns.Capacity = weka.StringMetric(clusterDriveCapacityColumn(containers))

	return r.getClient().Status().Update(ctx, cluster)
}

// clusterDriveCapacityColumn aggregates the raw provisioned capacity (GiB) across the cluster's
// drive-sharing drive containers, split per pool, and formats it for the Capacity printer column,
// e.g. "T/Q 100.0/200.0 TiB". Mirrors the per-container logic in summarizeDriveContainers.
// Returns "" for non-drive-sharing clusters.
func clusterDriveCapacityColumn(containers []*weka.WekaContainer) string {
	var tlcGiB, qlcGiB int
	for _, c := range containers {
		if c.Spec.Mode != weka.WekaContainerModeDrive || !c.UsesDriveSharing() {
			continue
		}
		if c.Spec.DriveCapacity > 0 {
			tlcGiB += c.Spec.DriveCapacity * c.Spec.NumDrives // legacy TLC-only
		} else {
			t, q := weka.GetTlcQlcCapacity(c.Spec.ContainerCapacity, c.Spec.DriveTypesRatio)
			tlcGiB += t
			qlcGiB += q
		}
	}
	return util2.FormatTlcQlcColumn(tlcGiB, qlcGiB)
}

func (r *wekaClusterReconcilerLoop) UpdateWekaStatusMetrics(ctx context.Context) error {
	logger := instrumentation.CurrentSpanLogger(ctx)

	cluster := r.cluster

	if cluster.IsTerminating() || r.cluster.Status.Status != weka.WekaClusterStatusReady {
		return nil
	}

	activeContainer := discovery.SelectActiveContainer(r.containers)
	if activeContainer == nil {
		return errors.New("No active container found")
	}

	timeout := time.Second * 30
	wekaService := services.NewWekaServiceWithTimeout(r.ExecService, activeContainer, &timeout)
	wekaStatus, err := wekaService.GetWekaStatus(ctx)
	if err != nil {
		return errors.Wrap(err, "Failed to get Weka status")
	}

	// Get filesystem capacity information
	capacity, err := wekaService.GetCapacity(ctx)
	if err != nil {
		// Log error but continue - we still want to update other metrics
		logger.Error(err, "Failed to get filesystem capacity information")
	}

	if cluster.Status.Stats == nil {
		cluster.Status.Stats = &weka.ClusterMetrics{}
	}

	template := allocator.GetWekaClusterTemplate(cluster.Spec.Dynamic)

	cluster.Status.Stats.Containers.Compute.Processes.Active = weka.IntMetric(int64(wekaStatus.Containers.Computes.Active * template.Cores.Compute))
	cluster.Status.Stats.Containers.Compute.Containers.Active = weka.IntMetric(int64(wekaStatus.Containers.Computes.Active))
	cluster.Status.Stats.Containers.Drive.Processes.Active = weka.IntMetric(int64(wekaStatus.Containers.Drives.Active * template.Cores.Drive))
	cluster.Status.Stats.Containers.Drive.Containers.Active = weka.IntMetric(int64(wekaStatus.Containers.Drives.Active))
	cluster.Status.Stats.Drives.DriveCounters.Active = weka.IntMetric(int64(wekaStatus.Drives.Active))

	cluster.Status.Stats.Containers.Compute.Processes.Created = weka.IntMetric(int64(wekaStatus.Containers.Computes.Total * template.Cores.Compute))
	cluster.Status.Stats.Containers.Drive.Processes.Created = weka.IntMetric(int64(wekaStatus.Containers.Drives.Total * template.Cores.Drive))
	// TODO: might be incorrect with bad drives, and better to buble up from containers
	cluster.Status.Stats.Drives.DriveCounters.Created = weka.IntMetric(int64(wekaStatus.Drives.Total))
	// TODO: this should go via template builder and not direct dynamic access
	// if cluster.Spec.Dynamic.S3Containers != 0 {
	// TODO: S3 cant be implemented this way, should buble up from containers instead(for all)
	// }

	cluster.Status.Stats.IoStats.Throughput.Read = weka.IntMetric(int64(wekaStatus.Activity.SumBytesRead))
	cluster.Status.Stats.IoStats.Throughput.Write = weka.IntMetric(int64(wekaStatus.Activity.SumBytesWritten))
	cluster.Status.Stats.IoStats.Iops.Read = weka.IntMetric(int64(wekaStatus.Activity.NumReads))
	cluster.Status.Stats.IoStats.Iops.Write = weka.IntMetric(int64(wekaStatus.Activity.NumWrites))
	cluster.Status.Stats.IoStats.Iops.Metadata = weka.IntMetric(int64(wekaStatus.Activity.NumOps - wekaStatus.Activity.NumReads - wekaStatus.Activity.NumWrites))
	cluster.Status.Stats.IoStats.Iops.Total = weka.IntMetric(int64(wekaStatus.Activity.NumOps))
	cluster.Status.Stats.AlertsCount = weka.IntMetric(wekaStatus.ActiveAlertsCount)
	cluster.Status.Stats.ClusterStatus = weka.StringMetric(wekaStatus.Status)
	cluster.Status.Stats.ClusterStatus = weka.StringMetric(wekaStatus.Status)
	cluster.Status.Stats.NumFailures = map[string]weka.FloatMetric{} // resetting every time as some keys might go away
	for _, rebuildDetails := range wekaStatus.Rebuild.ProtectionState {
		cluster.Status.Stats.NumFailures[strconv.Itoa(rebuildDetails.NumFailures)] = weka.NewFloatMetric(rebuildDetails.Percent)
	}

	cluster.Status.Stats.Capacity.TotalBytes = weka.IntMetric(wekaStatus.Capacity.TotalBytes)
	cluster.Status.Stats.Capacity.UnavailableBytes = weka.IntMetric(wekaStatus.Capacity.UnavailableBytes)
	cluster.Status.Stats.Capacity.UnprovisionedBytes = weka.IntMetric(wekaStatus.Capacity.UnprovisionedBytes)
	cluster.Status.Stats.Capacity.HotSpareBytes = weka.IntMetric(wekaStatus.Capacity.HotSpareBytes)

	// Update filesystem capacity metrics if available
	if len(capacity.Filesystems) > 0 {
		// Initialize the Filesystem field if it's nil
		if cluster.Status.Stats.Filesystem.TotalProvisionedCapacity == 0 {
			cluster.Status.Stats.Filesystem = weka.FilesystemMetrics{}
		}

		// Update the metrics with data from GetCapacity
		cluster.Status.Stats.Filesystem.TotalProvisionedCapacity = weka.IntMetric(capacity.TotalProvisionedCapacity)
		cluster.Status.Stats.Filesystem.TotalUsedCapacity = weka.IntMetric(capacity.TotalUsedCapacity)
		cluster.Status.Stats.Filesystem.TotalAvailableCapacity = weka.IntMetric(capacity.TotalAvailableCapacity)

		// SSD-specific metrics
		cluster.Status.Stats.Filesystem.TotalProvisionedSSDCapacity = weka.IntMetric(capacity.TotalProvisionedSSDCapacity)
		cluster.Status.Stats.Filesystem.TotalUsedSSDCapacity = weka.IntMetric(capacity.TotalUsedSSDCapacity)
		cluster.Status.Stats.Filesystem.TotalAvailableSSDCapacity = weka.IntMetric(capacity.TotalAvailableSSDCapacity)

		// Object Store information
		cluster.Status.Stats.Filesystem.HasTieredFilesystems = capacity.HasTieredFilesystems
		cluster.Status.Stats.Filesystem.ObsBucketCount = weka.IntMetric(capacity.ObsBucketCount)
		cluster.Status.Stats.Filesystem.ActiveObsBucketCount = weka.IntMetric(capacity.ActiveObsBucketCount)

		if capacity.HasTieredFilesystems && capacity.TotalObsCapacity > 0 {
			cluster.Status.Stats.Filesystem.TotalObsCapacity = weka.IntMetric(capacity.TotalObsCapacity)
		}

		// Add filesystem capacity information to printer columns
		availableGiB := util2.HumanReadableSize(int64(cluster.Status.Stats.Filesystem.TotalAvailableCapacity))
		usedGiB := util2.HumanReadableSize(int64(cluster.Status.Stats.Filesystem.TotalUsedCapacity))
		cluster.Status.PrinterColumns.FilesystemCapacity = weka.StringMetric(fmt.Sprintf("%s/%s", usedGiB, availableGiB))
	}

	tpsRead := util2.HumanReadableThroughput(wekaStatus.Activity.SumBytesRead)
	tpsWrite := util2.HumanReadableThroughput(wekaStatus.Activity.SumBytesWritten)
	cluster.Status.PrinterColumns.Throughput = weka.StringMetric(fmt.Sprintf("%s/%s", tpsRead, tpsWrite))

	iopsRead := util2.HumanReadableIops(wekaStatus.Activity.NumReads)
	iopsWrite := util2.HumanReadableIops(wekaStatus.Activity.NumWrites)
	iopsOther := util2.HumanReadableIops(wekaStatus.Activity.NumOps - wekaStatus.Activity.NumReads - wekaStatus.Activity.NumWrites)
	cluster.Status.PrinterColumns.Iops = weka.StringMetric(fmt.Sprintf("%s/%s/%s", iopsRead, iopsWrite, iopsOther))
	cluster.Status.Stats.LastUpdate = metav1.NewTime(time.Now())

	if err := r.getClient().Status().Update(ctx, cluster); err != nil {
		return err
	}

	return nil
}

func (r *wekaClusterReconcilerLoop) EnsureClusterMonitoringService(ctx context.Context) error {
	logger := instrumentation.CurrentSpanLogger(ctx)

	// Get labels using helper functions
	labels := GetMonitoringServiceLabels(r.cluster)
	identifierLabels := GetMonitoringServiceIdentifierLabels(r.cluster)

	// Calculate hash for the monitoring service spec
	targetHash, err := GetMonitoringServiceHash(r.cluster)
	if err != nil {
		return errors.Wrap(err, "Failed to calculate monitoring service hash")
	}

	// Get base annotations and add hash
	annototations := GetMonitoringServiceAnnotations()
	annototations["weka.io/monitoring-service-hash"] = targetHash

	deployment := apps.Deployment{
		ObjectMeta: ctrl.ObjectMeta{
			Name:      "monitoring-" + r.cluster.Name,
			Namespace: r.cluster.Namespace,
			Labels:    labels,
		},
		Spec: apps.DeploymentSpec{
			Replicas: util2.Int32Ref(1),
			Selector: &metav1.LabelSelector{
				MatchLabels: map[string]string{
					"app":                "weka-cluster-monitoring",
					"weka.io/cluster-id": string(r.cluster.GetUID()),
				},
			},
			Template: v1.PodTemplateSpec{
				ObjectMeta: ctrl.ObjectMeta{
					Labels:      labels,
					Annotations: annototations,
				},
				Spec: v1.PodSpec{
					ImagePullSecrets: []v1.LocalObjectReference{
						{Name: r.cluster.Spec.ImagePullSecret},
					},
					Tolerations:  util.ExpandTolerations([]v1.Toleration{}, r.cluster.Spec.Tolerations, r.cluster.Spec.RawTolerations),
					NodeSelector: GetMonitoringServiceNodeSelector(r.cluster),
					Containers: []v1.Container{
						{
							Name:      "weka-cluster-metrics",
							Image:     config.Config.Metrics.Clusters.Image,
							Resources: resources.HelperContainerResources(),
							Ports: []v1.ContainerPort{
								{
									ContainerPort: 8080,
								},
							},
							// A complete config under /tmp: the UBI nginx image runs as non-root, so it cannot write
							// /etc/nginx or bind port 80, and its own default server already listens on 8080.
							Command: []string{
								"/bin/sh",
								"-c",
								`cat > /tmp/nginx.conf <<'CONF'
pid /tmp/nginx.pid;
error_log /dev/stderr;
events {}
http {
	access_log off;
	client_body_temp_path /tmp/client_body;
	proxy_temp_path /tmp/proxy;
	fastcgi_temp_path /tmp/fastcgi;
	uwsgi_temp_path /tmp/uwsgi;
	scgi_temp_path /tmp/scgi;
	server {
		listen 8080;
		location / {
			root /data;
			autoindex on;
			default_type text/plain;
		}
	}
}
CONF
exec nginx -c /tmp/nginx.conf -g 'daemon off;'`,
							},
							VolumeMounts: []v1.VolumeMount{
								{
									Name:      "data",
									MountPath: "/data",
								},
							},
						},
					},
					Volumes: []v1.Volume{
						{
							Name: "data",
							VolumeSource: v1.VolumeSource{
								EmptyDir: &v1.EmptyDirVolumeSource{},
							},
						},
					},
				},
			},
		},
	}
	err = ctrl.SetControllerReference(r.cluster, &deployment, r.Manager.GetScheme())
	if err != nil {
		return err
	}

	upsert := func() error {
		existingDeployment := &apps.Deployment{}
		getErr := r.getClient().Get(ctx, client.ObjectKey{Name: deployment.Name, Namespace: deployment.Namespace}, existingDeployment)
		if getErr == nil {
			// Deployment exists, check if hash changed
			currentHash := existingDeployment.Spec.Template.Annotations["weka.io/monitoring-service-hash"]
			if currentHash != targetHash {
				logger.Info("Monitoring service spec changed, updating deployment",
					"targetHash", targetHash, "currentHash", currentHash)

				// Preserve the existing resource version and UID for proper updates
				deployment.ResourceVersion = existingDeployment.ResourceVersion
				deployment.UID = existingDeployment.UID

				if updateErr := r.getClient().Update(ctx, &deployment); updateErr != nil {
					return errors.Wrap(updateErr, "Failed to update monitoring deployment")
				}
				logger.Info("Monitoring service deployment updated successfully")
				return nil
			}
			// Hash matches, deployment is up to date
			logger.Debug("Monitoring service deployment is up to date", "hash", targetHash)
			return nil
		}

		// Deployment doesn't exist, create it
		if createErr := r.getClient().Create(ctx, &deployment); createErr != nil {
			return errors.Wrap(createErr, "Failed to create monitoring deployment")
		}
		logger.Info("Monitoring service deployment created", "hash", targetHash)
		return nil
	}

	err = upsert()
	if err != nil {
		return err
	}

	// we should have deployment at hand now
	kubeService := kubernetes.NewKubeService(r.getClient())
	// searching for own pods using identifier labels
	pods, err := kubeService.GetPodsSimple(ctx, r.cluster.Namespace, "", identifierLabels)
	if err != nil {
		return err
	}
	// find running pod
	var pod *v1.Pod
	for i := range pods {
		if pods[i].Status.Phase == v1.PodRunning {
			pod = &pods[i]
			break
		}
	}
	if pod == nil {
		return lifecycle.NewWaitError(errors.New("No running monitoring pod found"))
	}

	podExecTimeout := time.Minute
	exec, err := podexec.NewExecInPodByName(r.RestClient, r.Manager.GetConfig(), pod, "weka-cluster-metrics", &podExecTimeout)
	if err != nil {
		return err
	}

	container := discovery.SelectActiveContainer(r.containers)
	if container == nil {
		return lifecycle.NewWaitError(errors.New("No active container for cluster monitoring yet"))
	}

	timeout := time.Second * 30
	wekaService := services.NewWekaServiceWithTimeout(r.ExecService, container, &timeout)
	status, err := wekaService.GetWekaStatus(ctx)
	if err != nil {
		return err
	}

	data, err := metrics.BuildClusterPrometheusMetrics(ctx, r.cluster, &status)
	if err != nil {
		return err
	}
	// finally write a data
	// better data operation/labeling to come
	cmd := []string{
		"/bin/sh",
		"-ec",
		`cat <<EOF > /data/metrics.tmp
` + data + `
EOF
mv /data/metrics.tmp /data/metrics
`,
	}
	stdout, stderr, err := exec.ExecNamed(ctx, "WriteMetrics", cmd)
	if err != nil {
		return errors.Wrapf(err, "Failed to write metrics: %s\n%s", stderr.String(), stdout.String())
	}

	return nil
}

func tickCounter(counters *sync.Map, key string, value int64) {
	val, ok := counters.Load(key)
	if ok {
		ptr := val.(int64) //nolint:errcheck // error is intentionally ignored
		ptr += value
		counters.Store(key, ptr)
	} else {
		counters.Store(key, value)
	}
}

func getCounter(counters *sync.Map, key string) int64 {
	val, ok := counters.Load(key)
	if ok {
		ptr := val.(int64) //nolint:errcheck // error is intentionally ignored
		return ptr
	}
	return 0
}
