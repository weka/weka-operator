package services

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/pkg/errors"
	"github.com/weka/go-weka-observability/instrumentation"
	weka "github.com/weka/weka-operator/pkg/weka-k8s-api/api/v1alpha1"

	"github.com/weka/weka-operator/internal/config"
	"github.com/weka/weka-operator/internal/pkg/domain"
	"github.com/weka/weka-operator/internal/services/exec"
	"github.com/weka/weka-operator/pkg/util"
	"github.com/weka/weka-operator/pkg/util/podexec"
)

// Drive.Status values reported by the Weka API.
const (
	DriveStatusActive     = "ACTIVE"
	DriveStatusInactive   = "INACTIVE"
	DriveStatusPhasingIn  = "PHASING_IN"
	DriveStatusPhasingOut = "PHASING_OUT"
	DriveStatusFailed     = "FAILED"
)

type WekaContainerNotFound struct {
	ContainerId int
}

func (e *WekaContainerNotFound) Error() string {
	return fmt.Sprintf("Weka container with id %d not found in cluster", e.ContainerId)
}

type DriveNotFound struct {
	DriveUuid string
}

func (e *DriveNotFound) Error() string {
	return fmt.Sprintf("Drive with uuid %s not found in cluster", e.DriveUuid)
}

type WekaStatusCapacity struct {
	UnprovisionedBytes int64 `json:"unprovisioned_bytes"`
	TotalBytes         int64 `json:"total_bytes"`
	UnavailableBytes   int64 `json:"unavailable_bytes"`
	HotSpareBytes      int64 `json:"hot_spare_bytes"`
}

type WekaStatusActivity struct {
	NumOps                    float64 `json:"num_ops"`
	NumReads                  float64 `json:"num_reads"`
	NumWrites                 float64 `json:"num_writes"`
	ObsDownloadBytesPerSecond float64 `json:"obs_download_bytes_per_second"`
	ObsUploadBytesPerSecond   float64 `json:"obs_upload_bytes_per_second"`
	SumBytesRead              float64 `json:"sum_bytes_read"`
	SumBytesWritten           float64 `json:"sum_bytes_written"`
}

type WekaStatusCloud struct {
	Enabled bool   `json:"enabled"`
	Healthy bool   `json:"healthy"`
	Proxy   string `json:"proxy"`
	Url     string `json:"url"`
}

type WekaStatusObjectCounter struct {
	Active int `json:"active"`
	Total  int `json:"total"`
}

type WekaStatusContainers struct {
	WekaStatusObjectCounter
	Backends WekaStatusObjectCounter `json:"backends"`
	Clients  WekaStatusObjectCounter `json:"clients"`
	Computes WekaStatusObjectCounter `json:"computes"`
	Drives   WekaStatusObjectCounter `json:"drives"`
}

type ProtectionState struct {
	MiB         int64   `json:"MiB"`
	NumFailures int     `json:"numFailures"`
	Percent     float64 `json:"percent"`
}

type WekaStatusRebuild struct {
	MovingData      bool    `json:"movingData"`
	ProgressPercent float64 `json:"progressPercent"`
	ProtectionState []ProtectionState
}

func (status *WekaStatusRebuild) IsFullyProtected() bool {
	for _, protectionState := range status.ProtectionState {
		if protectionState.Percent > 0 && protectionState.NumFailures > 0 {
			return false
		}
	}
	return true
}

type WekaStatusResponse struct {
	ActiveAlertsCount int                     `json:"active_alerts_count"`
	Activity          WekaStatusActivity      `json:"activity"`
	Status            string                  `json:"status"`
	Capacity          WekaStatusCapacity      `json:"capacity"`
	Cloud             WekaStatusCloud         `json:"cloud"`
	Containers        WekaStatusContainers    `json:"containers"`
	Drives            WekaStatusObjectCounter `json:"drives"`
	Rebuild           WekaStatusRebuild       `json:"rebuild"`
	HotSpare          int                     `json:"hot_spare"`
	StripeWidth       int                     `json:"stripe_data_drives"`
	RedundancyLevel   int                     `json:"stripe_protection_drives"`
}

// wekactlStatus decodes `weka status --json` as emitted by wekactl, whose shape differs from the
// legacy python CLI: the per-role container counters sit at the top level rather than inside
// "containers", the stripe geometry is an object, the activity byte counters carry no "sum_"
// prefix, rebuild keys are snake_case, and protection sizes are in bytes rather than MiB.
//
// Only this shape needs a translation. WekaStatusResponse mirrors the legacy payload field for
// field, so that generation decodes straight into it.
type wekactlStatus struct {
	ActiveAlertsCount int                     `json:"active_alerts_count"`
	Status            string                  `json:"status"`
	Capacity          WekaStatusCapacity      `json:"capacity"`
	Cloud             WekaStatusCloud         `json:"cloud"`
	Drives            WekaStatusObjectCounter `json:"drives"`
	Activity          wekactlActivity         `json:"activity"`

	Containers        WekaStatusObjectCounter `json:"containers"`
	BackendContainers WekaStatusObjectCounter `json:"backend_containers"`
	ClientContainers  WekaStatusObjectCounter `json:"client_containers"`
	ComputeContainers WekaStatusObjectCounter `json:"compute_containers"`
	DriveContainers   WekaStatusObjectCounter `json:"drive_containers"`

	Stripe  wekactlStripe  `json:"stripe"`
	Rebuild wekactlRebuild `json:"rebuild"`
}

type wekactlStripe struct {
	Data       int `json:"data"`
	Protection int `json:"protection"`
	HotSpare   int `json:"hotspare"`
}

type wekactlActivity struct {
	NumOps    float64 `json:"num_ops"`
	NumReads  float64 `json:"num_reads"`
	NumWrites float64 `json:"num_writes"`

	BytesRead        float64 `json:"bytes_read"`
	BytesWritten     float64 `json:"bytes_written"`
	ObsDownloadBytes float64 `json:"obs_download_bytes"`
	ObsUploadBytes   float64 `json:"obs_upload_bytes"`
}

type wekactlRebuild struct {
	ProgressPercent float64                  `json:"progress_percent"`
	ProtectionState []wekactlProtectionState `json:"protection_state"`
	TotalCopiesSize uint64                   `json:"total_copies_size"`
	TotalCopiesDone uint64                   `json:"total_copies_done"`
}

type wekactlProtectionState struct {
	Failures int     `json:"failures"`
	Size     int64   `json:"size"`
	Percent  float64 `json:"percent"`
}

func (s *wekactlStatus) toResponse() WekaStatusResponse {
	return WekaStatusResponse{
		ActiveAlertsCount: s.ActiveAlertsCount,
		Status:            s.Status,
		Capacity:          s.Capacity,
		Cloud:             s.Cloud,
		Drives:            s.Drives,
		Activity: WekaStatusActivity{
			NumOps:                    s.Activity.NumOps,
			NumReads:                  s.Activity.NumReads,
			NumWrites:                 s.Activity.NumWrites,
			SumBytesRead:              s.Activity.BytesRead,
			SumBytesWritten:           s.Activity.BytesWritten,
			ObsDownloadBytesPerSecond: s.Activity.ObsDownloadBytes,
			ObsUploadBytesPerSecond:   s.Activity.ObsUploadBytes,
		},
		Containers: WekaStatusContainers{
			WekaStatusObjectCounter: s.Containers,
			Backends:                s.BackendContainers,
			Clients:                 s.ClientContainers,
			Computes:                s.ComputeContainers,
			Drives:                  s.DriveContainers,
		},
		StripeWidth:     s.Stripe.Data,
		RedundancyLevel: s.Stripe.Protection,
		HotSpare:        s.Stripe.HotSpare,
		Rebuild:         s.Rebuild.toResponse(),
	}
}

func (r *wekactlRebuild) toResponse() WekaStatusRebuild {
	states := make([]ProtectionState, 0, len(r.ProtectionState))
	for _, state := range r.ProtectionState {
		states = append(states, ProtectionState{
			MiB:         state.Size >> 20, // wekactl reports bytes, the legacy CLI MiB
			NumFailures: state.Failures,
			Percent:     state.Percent,
		})
	}

	return WekaStatusRebuild{
		// this payload carries no movingData field, so it is derived. Leaving it false would un-gate
		// every disruption check that refuses to act while a rebuild is moving data.
		MovingData:      r.ProgressPercent != 0 || r.TotalCopiesSize != 0 || r.TotalCopiesDone != 0,
		ProgressPercent: r.ProgressPercent,
		ProtectionState: states,
	}
}

// parseWekaStatus decodes either CLI generation, choosing the schema by which stripe form the
// payload carries.
//
// An unrecognized payload errors rather than falling through to one of the schemas: every field
// that differs decodes as a zero under the wrong one, and a zeroed rebuild reads as a fully
// protected cluster. StripeWidth is a pointer because a cluster still forming reports zero data
// drives, which must stay distinguishable from the field being absent.
func parseWekaStatus(payload []byte) (WekaStatusResponse, error) {
	var probe struct {
		Stripe      *json.RawMessage `json:"stripe"`
		StripeWidth *int             `json:"stripe_data_drives"`
	}
	if err := json.Unmarshal(payload, &probe); err != nil {
		return WekaStatusResponse{}, errors.Wrap(err, "probe weka status schema")
	}

	switch {
	case probe.Stripe != nil:
		var status wekactlStatus
		if err := json.Unmarshal(payload, &status); err != nil {
			return WekaStatusResponse{}, errors.Wrap(err, "parse wekactl weka status")
		}
		return status.toResponse(), nil
	case probe.StripeWidth != nil:
		var status WekaStatusResponse
		if err := json.Unmarshal(payload, &status); err != nil {
			return WekaStatusResponse{}, errors.Wrap(err, "parse legacy weka status")
		}
		return status, nil
	default:
		return WekaStatusResponse{}, errors.New("weka status has neither a 'stripe' object nor 'stripe_data_drives'")
	}
}

// WekaObsBucket represents an Object Store bucket in a Weka filesystem
type WekaObsBucket struct {
	DetachProgress interface{} `json:"detachProgress"`
	DetachTaskId   string      `json:"detachTaskId"`
	Mode           string      `json:"mode"`
	Name           string      `json:"name"`
	ObsBucketId    string      `json:"obsBucketId"`
	State          string      `json:"state"`
	Status         string      `json:"status"`
	Uid            string      `json:"uid"`
}

// WekaFilesystem represents an individual filesystem from the weka fs command
type WekaFilesystem struct {
	AvailableSsd int64           `json:"available_ssd"`
	GroupId      string          `json:"group_id"`
	GroupName    string          `json:"group_name"`
	IsReady      bool            `json:"is_ready"`
	Name         string          `json:"name"`
	ObsBuckets   []WekaObsBucket `json:"obs_buckets"`
	SsdBudget    int64           `json:"ssd_budget"`
	Status       string          `json:"status"`
	TotalBudget  int64           `json:"total_budget"`
	Uid          string          `json:"uid"`
	UsedSsd      int64           `json:"used_ssd"`
	UsedTotal    int64           `json:"used_total"`
}

// WekaCapacityInfo provides information about total provisioned capacity
type WekaCapacityInfo struct {
	// TotalProvisionedCapacity is the sum of total_budget for all filesystems
	TotalProvisionedCapacity int64 `json:"total_provisioned_capacity"`

	// TotalUsedCapacity is the sum of used_total for all filesystems
	TotalUsedCapacity int64 `json:"total_used_capacity"`

	// TotalAvailableCapacity is the difference between TotalProvisionedCapacity and TotalUsedCapacity
	TotalAvailableCapacity int64 `json:"total_available_capacity"`

	// TotalAvailableSSDCapacity is the sum of available_ssd for all filesystems
	TotalAvailableSSDCapacity int64 `json:"total_available_ssd_capacity"`

	// TotalProvisionedSSDCapacity is the sum of ssd_budget for all filesystems
	TotalProvisionedSSDCapacity int64 `json:"total_provisioned_ssd_capacity"`

	// TotalUsedSSDCapacity is the sum of used_ssd for all filesystems
	TotalUsedSSDCapacity int64 `json:"total_used_ssd_capacity"`

	// HasTieredFilesystems indicates if any filesystem is using Object Store capacity
	HasTieredFilesystems bool `json:"has_tiered_filesystems"`

	// TotalObsCapacity is the total Object Store capacity if present
	TotalObsCapacity int64 `json:"total_obs_capacity,omitempty"`

	// Filesystems contains capacity details for each filesystem
	Filesystems []WekaFilesystem `json:"filesystems"`

	// ObsBucketCount is the total number of OBS buckets
	ObsBucketCount int64 `json:"obs_bucket_count"`

	// ActiveObsBucketCount is the number of active OBS buckets
	ActiveObsBucketCount int64 `json:"active_obs_bucket_count"`
}

type FSParams struct {
	TotalCapacity             string
	ThinProvisioningEnabled   bool
	ThickProvisioningCapacity string
	IsEncrypted               bool
	NoKmsEncryption           bool
}

type S3Params struct {
	EnvoyPort         int
	EnvoyAdminPort    int
	S3Port            int
	ContainerIds      []int
	ClusterCreateArgs []string
}

type S3Cluster struct {
	// indicates if the S3 cluster exists
	Active       bool     `json:"active"`
	S3Hosts      []string `json:"s3_hosts"`
	Port         string   `json:"port"`
	InternalPort string   `json:"internal_port"`
	Filesystem   string   `json:"filesystem_name"`
}

// wekactl encodes the S3 ports as JSON numbers where the legacy python CLI encodes them as
// strings, so GetS3Cluster reads this shape and normalizes it when
// domain.FeatureFlags.WekactlAsDefault is set.
type s3ClusterWekactl struct {
	Active       bool     `json:"active"`
	S3Hosts      []string `json:"s3_hosts"`
	Port         int      `json:"port"`
	InternalPort int      `json:"internal_port"`
	Filesystem   string   `json:"filesystem_name"`
}

func (s *s3ClusterWekactl) normalize() *S3Cluster {
	return &S3Cluster{
		Active:       s.Active,
		S3Hosts:      s.S3Hosts,
		Port:         strconv.Itoa(s.Port),
		InternalPort: strconv.Itoa(s.InternalPort),
		Filesystem:   s.Filesystem,
	}
}

type NFSParams struct {
	ConfigFilesystem  string
	SupportedVersions []string
	IpRanges          []string
	MountdPort        int
	LockmanagerPort   int
	NotifyPort        int
}

type SmbwParams struct {
	ClusterName  string
	DomainName   string
	ContainerIds []int

	// Creation-time configuration flags
	Symlink                    *bool
	DomainNetbiosName          string
	IdmapBackend               string
	DefaultDomainMappingFromId *int
	DefaultDomainMappingToId   *int
	JoinedDomainMappingFromId  *int
	JoinedDomainMappingToId    *int
	Encryption                 string
	ScaleOutMode               string
	SmbConfExtra               string
	IpPools                    []string
	IpRanges                   []string
}

type SmbwUpdateParams struct {
	Encryption string
	IpPools    []string
	IpRanges   []string
}

type SmbwCluster struct {
	Active bool `json:"active"`
}

// NfsInterfaceGroupPort mirrors one entry of the "ports" array of `weka nfs interface-group --json`.
// The two CLI generations identify the owning container differently, and both are accepted:
//
//	wekactl (domain.FeatureFlags.WekactlAsDefault): "container": 13, "container_uid": "..."
//	legacy python CLI:                              "host_id": "HostId<13>", "host_uid": "..."
//
// Container is a pointer so that a genuine container 13 is distinguishable from an absent field,
// which matters because container 0 is a valid id.
type NfsInterfaceGroupPort struct {
	Container    *int   `json:"container"`
	ContainerUid string `json:"container_uid"`
	HostId       string `json:"host_id"`
	HostUid      string `json:"host_uid"`
	Port         string `json:"port"`
	Status       string `json:"status"`
}

// OwnerContainerId resolves the weka container owning this port under either CLI schema.
// It errors rather than defaulting, so an unrecognized schema cannot be silently read as
// "this port belongs to nobody" — that reading previously let port removal no-op and wedge
// container deletion behind a failing deactivate.
func (p *NfsInterfaceGroupPort) OwnerContainerId() (int, error) {
	if p.Container != nil {
		return *p.Container, nil
	}
	if p.HostId != "" {
		return domain.HostIdToContainerId(p.HostId)
	}
	return 0, errors.Errorf("interface group port %q has neither a 'container' nor a 'host_id' field", p.Port)
}

type NfsInterfaceGroup struct {
	AllowManageGids bool                    `json:"allow_manage_gids"`
	Gateway         string                  `json:"gateway"`
	Ips             []string                `json:"ips"`
	Name            string                  `json:"name"`
	Ports           []NfsInterfaceGroupPort `json:"ports"`
	Status          string                  `json:"status"`
	Type            string                  `json:"type"`
	Uid             string                  `json:"uid"`
}

// ContainerPorts returns the port device names the given weka container currently holds in the group.
// Any port whose owner cannot be resolved fails the call: an unattributable port may well be the
// caller's own, and treating it as somebody else's is what turns a missed removal into a wedge.
func (g *NfsInterfaceGroup) ContainerPorts(containerId int) ([]string, error) {
	var ports []string
	for i := range g.Ports {
		port := &g.Ports[i]
		owner, err := port.OwnerContainerId()
		if err != nil {
			return nil, errors.Wrapf(err, "cannot determine port ownership in interface group %s", g.Name)
		}
		if owner == containerId {
			ports = append(ports, port.Port)
		}
	}
	return ports, nil
}

type WekaUserResponse struct {
	// OrgId    int    `json:"org_id"`
	// PosixGid string `json:"posix_gid"`
	// PosixUid string `json:"posix_uid"`
	// Role     string `json:"role"`
	// S3Policy string `json:"s3_policy"`
	// Source   string `json:"source"`
	// Uid      string `json:"uid"`
	Username string `json:"username"`
}

type WekaOverride struct {
	OverrideID string `json:"override_id"`
	Key        string `json:"key"`
	Value      string `json:"value"`
	Enabled    bool   `json:"enabled"`
}

// Examples of internalStatus:
// - when container is part of the cluster:
//
//	"internalStatus": {
//		"action": "NONE",
//		"display_status": "READY",
//		"message": "Ready",
//		"state": "READY"
//	}
//
// - when container cannot join cluster:
//
//	 "internalStatus": {
//		"action": "NONE",
//		"display_status": "CLUSTERIZING",
//		"message": "Joining cluster",
//		"state": "READY"
//	}
//
// - when container is in STEM mode (note io_processes_not_up is reported as an
// empty string, not 0):
//
//	"internalStatus": {
//		"action": "NONE",
//		"display_status": "STEM",
//		"message": "STEM mode",
//		"io_processes_not_up": "",
//		"state": "READY"
//	}
//
// - when IO processes are still coming up (weka quotes the process ids and
// separates them with commas):
//
//	"internalStatus": {
//		"action": "NONE",
//		"display_status": "READY",
//		"message": "Ready",
//		"io_processes_not_up": "15011, 15014",
//		"state": "READY"
//	}
type WekaLocalInternalStatus struct {
	Action        string `json:"action"`
	DisplayStatus string `json:"display_status"`
	HasLease      *bool  `json:"has_lease"`
	Message       string `json:"message"`
	State         string `json:"state"`
	// IoProcessesNotUpRaw is weka's report of the IO processes that are not yet
	// up, kept as raw JSON because the shape varies: weka quotes it, lists the
	// process ids comma-separated ("15011, 15014"), and reports "" on STEM-mode /
	// disabled containers. Decoding it into a fixed Go type would let one
	// unexpected shape fail the whole `weka local ps` unmarshal - and that error
	// path can force a drivers reload. Use IoProcessesNotUp().
	IoProcessesNotUpRaw json.RawMessage `json:"io_processes_not_up"`
}

// IoProcessesNotUp returns weka's io_processes_not_up value, unquoted and
// trimmed, plus whether weka reports any IO process as not up. The value is
// deliberately not parsed: its shape is set by the weka CLI, and a shape we
// failed to parse would have to fail open, silently skipping the upgrade gate in
// applyCurrentImage. Empty (field absent, null, or "" as on STEM-mode / disabled
// containers) and "0" mean nothing is down; anything else does.
func (s *WekaLocalInternalStatus) IoProcessesNotUp() (string, bool) {
	raw := strings.TrimSpace(string(s.IoProcessesNotUpRaw))
	if raw == "" || raw == "null" {
		return "", false
	}

	// Decoded with encoding/json rather than strconv.Unquote because the input is
	// JSON, and Unquote reads Go string-literal syntax - a different escape
	// grammar. A shape that is not a JSON string keeps its raw text.
	value := raw
	var quoted string
	if err := json.Unmarshal(s.IoProcessesNotUpRaw, &quoted); err == nil {
		value = strings.TrimSpace(quoted)
	}

	if value == "" || value == "0" {
		return value, false
	}

	return value, true
}

type WekaLocalContainer struct {
	Name            string                  `json:"name"`
	Type            string                  `json:"type"`
	RunStatus       string                  `json:"runStatus"`
	IsRunning       bool                    `json:"isRunning"`
	LastFailure     string                  `json:"lastFailure"`
	LastFailureTime string                  `json:"lastFailureTime"`
	InternalStatus  WekaLocalInternalStatus `json:"internalStatus"`
}

type WekaClusterContainer struct {
	// Id, Ips and Port are only reported by 6.x, which dropped host_id; Id is a pointer because 0 is a valid id.
	Id            *int     `json:"id"`
	Ips           []string `json:"ips"`
	Port          int      `json:"port"`
	HostId        string   `json:"host_id"`
	HostIp        string   `json:"host_ip"`
	Hostname      string   `json:"hostname"`
	ContainerName string   `json:"container_name"` // empty on 6.x, which reports it as `name`
	Uid           string   `json:"uid"`
	State         string   `json:"state"`
	Status        string   `json:"status"`
	// SwReleaseString carries a build suffix ("1.2.3.4-custom-build") on feature/custom builds;
	// otherwise it equals SwVersion ("1.2.3.4").
	SwVersion       string `json:"sw_version"`
	SwReleaseString string `json:"sw_release_string"`
}

// ReportedVersion returns the version weka is running: the release string when it carries a build
// suffix, else the base version. Empty when weka reports neither.
func (c *WekaClusterContainer) ReportedVersion() string {
	if c.SwReleaseString != "" && c.SwReleaseString != c.SwVersion {
		return c.SwReleaseString
	}
	return c.SwVersion
}

// Process mirrors one entry of `weka cluster process --json`. Both CLI generations are accepted:
//
//	6.x:   "process": 3, "container": 0; management IP and port only in `weka cluster container --json`
//	older: "node_id": "NodeId<3>", "host_id": "HostId<0>", "mgmt_ips", "mgmt_port"
//
// Both carry "container_name" and "slot" at the top level. Older releases also nest the container
// fields under "nodeInfo" (camelCase), without "slot"; that copy is only a fallback.
// Process and Container are pointers because 0 is a valid id.
type Process struct {
	Status         string   `json:"status"`
	Roles          []string `json:"roles"`
	Process        *int     `json:"process"`
	Container      *int     `json:"container"`
	NodeId         string   `json:"node_id"`
	HostId         string   `json:"host_id"`
	ContainerName  string   `json:"container_name"`
	Slot           int      `json:"slot"`
	ManagementIps  []string `json:"mgmt_ips"`
	ManagementPort int      `json:"mgmt_port"`
	NodeInfo       *struct {
		HostId         string   `json:"host_id"`
		ContainerName  string   `json:"container_name"`
		ManagementIps  []string `json:"mgmt_ips"`
		ManagementPort int      `json:"mgmt_port"`
	} `json:"nodeInfo"`
}

func (p Process) GetProcessId() int { //nolint:gocritic // intentional code pattern, linter suggestion does not apply here
	id, err := p.ProcessId()
	if err != nil {
		return -1
	}
	return id
}

// ProcessId errors rather than defaulting, so an unrecognized schema is not read as process 0.
func (p *Process) ProcessId() (int, error) {
	if p.Process != nil {
		return *p.Process, nil
	}
	if p.NodeId != "" {
		return domain.NodeIdToProcessId(p.NodeId)
	}
	return 0, errors.New("process has neither a 'process' nor a 'node_id' field")
}

func (p *Process) ContainerId() (int, error) {
	switch {
	case p.Container != nil:
		return *p.Container, nil
	case p.HostId != "":
		return domain.HostIdToContainerId(p.HostId)
	case p.NodeInfo != nil && p.NodeInfo.HostId != "":
		return domain.HostIdToContainerId(p.NodeInfo.HostId)
	}
	return 0, errors.New("process has neither a 'container' nor a 'host_id' field")
}

func (p *Process) GetContainerName() string {
	if p.ContainerName == "" && p.NodeInfo != nil {
		return p.NodeInfo.ContainerName
	}
	return p.ContainerName
}

// ManagementEndpoint is empty on 6.x, which reports it per container only.
func (p *Process) ManagementEndpoint() (ip string, port int) {
	if len(p.ManagementIps) > 0 {
		return p.ManagementIps[0], p.ManagementPort
	}
	if p.NodeInfo != nil && len(p.NodeInfo.ManagementIps) > 0 {
		return p.NodeInfo.ManagementIps[0], p.NodeInfo.ManagementPort
	}
	return "", 0
}

type DriveListOptions struct {
	ContainerId *int    `json:"container_id"`
	Status      *string `json:"status"`
}

type ProcessListOptions struct {
	ContainerId *int `json:"container_id"`
}

type WekaService interface {
	GetWekaStatus(ctx context.Context) (WekaStatusResponse, error)
	CreateFilesystem(ctx context.Context, name, group string, params FSParams) error
	CreateFilesystemGroup(ctx context.Context, name string) error
	ConfigureNfs(ctx context.Context, nfsParams *NFSParams) error
	DeleteNfsInterfaceGroup(ctx context.Context, interfaceGroupName string) error
	EnsureNfsIpRanges(ctx context.Context, interfaceGroupName string, targetIpRanges []string) error
	GetS3Cluster(ctx context.Context, featureFlags *domain.FeatureFlags) (*S3Cluster, error)
	GetUpgradePhase(ctx context.Context) (string, error)
	DataservPreparedForUpgrade(ctx context.Context) (prepared bool, reason string, err error)
	CreateS3Cluster(ctx context.Context, s3Params S3Params, featureFlags *domain.FeatureFlags) error
	ListS3ClusterContainers(ctx context.Context) ([]int, error)
	DeleteS3Cluster(ctx context.Context) error
	JoinS3Cluster(ctx context.Context, containerId int) error
	SetS3FwdEra(ctx context.Context, hostId int) error
	RemoveFromS3Cluster(ctx context.Context, containerId int) error
	GetSmbwCluster(ctx context.Context) (*SmbwCluster, error)
	CreateSmbwCluster(ctx context.Context, params *SmbwParams) error
	UpdateSmbwCluster(ctx context.Context, params SmbwUpdateParams) error
	ListSmbwClusterContainers(ctx context.Context) ([]int, error)
	DeleteSmbwCluster(ctx context.Context) error
	JoinSmbwCluster(ctx context.Context, containerId int) error
	RemoveFromSmbwCluster(ctx context.Context, containerId int) error
	EnsureNfsInterfaceGroupPorts(ctx context.Context, interfaceGroupName string, containerId int, targetInterfaces []string) error
	GenerateJoinSecret(ctx context.Context) (string, error)
	GetUsers(ctx context.Context) ([]WekaUserResponse, error)
	EnsureUser(ctx context.Context, username, password, role string) error
	SetUserPassword(ctx context.Context, username, password string) error
	EnsureNoUser(ctx context.Context, username string) error
	SetWekaHome(ctx context.Context, WekaHomeConfig weka.WekaHomeConfig) error
	RemoveOverride(ctx context.Context, overrideID string) error
	EmitCustomEvent(ctx context.Context, msg, k8sVersion string) error
	ListDrives(ctx context.Context, listOptions DriveListOptions) ([]weka.Drive, error)
	ListContainerDrives(ctx context.Context, containerId int) ([]weka.Drive, error)
	ListClusterDrives(ctx context.Context) ([]ClusterDrive, error)
	DeactivateContainer(ctx context.Context, containerId int) error
	ActivateContainer(ctx context.Context, containerId int) error
	SupportsFlag(ctx context.Context, command, flagName string) bool
	AddDrive(ctx context.Context, containerId int, devicePath string, pool *string) error
	RemoveDrive(ctx context.Context, driveUuid string) error
	RemoveContainer(ctx context.Context, containerId int, noUnimprint bool) error
	GetClusterDrive(ctx context.Context, driveUuid string) (*weka.Drive, error)
	DeactivateDrive(ctx context.Context, driveUuid string) error
	ListProcesses(ctx context.Context, listOptions ProcessListOptions) ([]Process, error)
	ListLocalContainers(ctx context.Context) ([]WekaLocalContainer, error)
	GetWekaContainer(ctx context.Context, containerId int) (*WekaClusterContainer, error)
	ListClusterContainers(ctx context.Context) ([]WekaClusterContainer, error)
	GetCapacity(ctx context.Context) (WekaCapacityInfo, error)
	ConfigureDataServicesGlobalConfig(ctx context.Context) error
	ListOverridesByKey(ctx context.Context, key string) ([]WekaOverride, error)
	AddOverride(ctx context.Context, key, value, comment string, force bool) error
	GetCatalogClusterStatus(ctx context.Context) (hosts []CatalogHostStatus, setUp bool, err error)
	CreateCatalogCluster(ctx context.Context, indexFs string) error
	SetCatalogIndexing(ctx context.Context, enabled bool) error
	UpdateCatalogConfig(ctx context.Context, cfg *weka.CatalogConfig) error
	DeleteAllCatalogMetadata(ctx context.Context) error
	DestroyCatalogCluster(ctx context.Context) error
	// GetFilesystemByName(ctx context.Context, name string) (WekaFilesystem, error)
}

func NewWekaService(execService exec.ExecService, container *weka.WekaContainer) WekaService {
	return &CliWekaService{
		execService: execService,
		Container:   container,
	}
}

func NewWekaServiceWithTimeout(execService exec.ExecService, container *weka.WekaContainer, timeout *time.Duration) WekaService {
	return &CliWekaService{
		execService: execService,
		Container:   container,
		timeout:     timeout,
	}
}

type FilesystemGroupExists struct {
	error
}

type FilesystemExists struct {
	error
}

type S3ClusterExists struct {
	error
}

type SmbwClusterExists struct {
	error
}

type NfsInterfaceGroupExists struct {
	error
}

type CliWekaService struct {
	execService exec.ExecService
	Container   *weka.WekaContainer
	timeout     *time.Duration
}

func (c *CliWekaService) ListProcesses(ctx context.Context, listOptions ProcessListOptions) ([]Process, error) {
	var processes []Process
	filters := []string{}
	wekacli := "wekaauthcli"
	cmdParts := []string{wekacli, "cluster", "process", "--json"}
	if listOptions.ContainerId != nil {
		filters = append(filters, fmt.Sprintf("containerId=%d", *listOptions.ContainerId))
	}
	if len(filters) != 0 {
		cmdParts = append(cmdParts, "--filter", strings.Join(filters, ","))
	}

	err := c.RunJsonCmd(ctx, cmdParts, "ListProcesses", &processes)
	if err != nil {
		return nil, err
	}
	return processes, nil
}

func (c *CliWekaService) ListDrives(ctx context.Context, listOptions DriveListOptions) ([]weka.Drive, error) {
	var drives []weka.Drive
	filters := []string{}
	wekacli := "wekaauthcli"
	cmdParts := []string{wekacli, "cluster", "drive", "--json"}
	if listOptions.ContainerId != nil {
		filters = append(filters, fmt.Sprintf("host=%d", *listOptions.ContainerId))
	}
	if listOptions.Status != nil {
		filters = append(filters, fmt.Sprintf("status=%s", *listOptions.Status))
	}
	if len(filters) != 0 {
		cmdParts = append(cmdParts, "--filter", strings.Join(filters, ","))
	}

	err := c.RunJsonCmd(ctx, cmdParts, "ListDrives", &drives)
	if err != nil {
		return nil, err
	}
	return drives, nil
}

func (c *CliWekaService) SetWekaHome(ctx context.Context, wekaHomeConfig weka.WekaHomeConfig) error {
	ctx, logger := instrumentation.CreateLogSpan(ctx, "SetWekaHome")
	defer logger.End()

	executor, err := c.getExecutor(ctx)
	if err != nil {
		logger.SetError(err, "Failed to get executor")
		return err
	}
	statsStr := "--cloud-stats off"
	if *wekaHomeConfig.EnableStats {
		statsStr = "--cloud-stats on"
	}

	const enableInsecure = `
if ! wekaauthcli debug override list | grep insecure_weka_cloud_https_call; then
	wekaauthcli debug override add --key insecure_weka_cloud_https_call || wekaauthcli debug override add --key insecure_weka_cloud_https_call --force || true
fi
`

	cmds := []string{}
	if wekaHomeConfig.AllowInsecure {
		cmds = append(cmds, enableInsecure)
	}

	customCaCertConfig := `
if ! wekaauthcli debug override list | grep weka_cloud_ca_cert_path; then
	weka debug override add --key weka_cloud_ca_cert_path --value \"%s\" || weka debug override add --key weka_cloud_ca_cert_path --value \"%s\" --force || true
fi
`
	if wekaHomeConfig.CacertSecret != "" {
		customCaCertConfig = fmt.Sprintf(customCaCertConfig, domain.WekaHomeCacertPath, domain.WekaHomeCacertPath)
		cmds = append(cmds, customCaCertConfig)
	}

	// Add proxy configuration if proxy is set
	if config.Config.Proxy != "" {
		proxyCmd := fmt.Sprintf("wekaauthcli cloud proxy --set %s", config.Config.Proxy)
		cmds = append(cmds, proxyCmd)
	}

	cmd := fmt.Sprintf("wekaauthcli cloud enable --cloud-url %s %s", wekaHomeConfig.Endpoint, statsStr)
	cmds = append(cmds, cmd)

	fullCmd := strings.Join(cmds, "\n")
	_, stderr, err := executor.ExecNamed(ctx, "SetWekaHome", []string{"bash", "-ce", fullCmd})
	if err != nil {
		logger.SetError(err, "Failed to set WEKA_HOME", "stderr", stderr.String())
		return err
	}

	return nil

}

func (c *CliWekaService) EmitCustomEvent(ctx context.Context, msg, k8sVersion string) error {
	ctx, logger := instrumentation.CreateLogSpan(ctx, "EmitCustomEvent")
	defer logger.End()

	logger.Info("Emitting custom event", "msg", msg)

	executor, err := c.getExecutor(ctx)
	if err != nil {
		logger.SetError(err, "Failed to get executor")
		return err
	}

	operatorVersion := config.Config.Version
	cmd := fmt.Sprintf("wekaauthcli events trigger-event \"K8s_Operator: %s (operator: %s, k8s: %s)\"", msg, operatorVersion, k8sVersion)
	_, stderr, err := executor.ExecNamed(ctx, "EmitCustomEvent", []string{"bash", "-ce", cmd})
	if err != nil {
		logger.SetError(err, "Failed to emit event", "stderr", stderr.String())
		return err
	}
	return nil
}

func (c *CliWekaService) EnsureNoUser(ctx context.Context, username string) error {
	ctx, logger := instrumentation.CreateLogSpan(ctx, "EnsureNoUser")
	defer logger.End()

	existingUsers, err := c.GetUsers(ctx)
	if err != nil {
		logger.SetError(err, "Failed to get users")
		return err
	}

	for _, user := range existingUsers {
		if user.Username != username {
			continue
		}
		executor, err := c.getExecutor(ctx)
		if err != nil {
			logger.SetError(err, "Failed to get executor")
			return err
		}
		cmd := fmt.Sprintf("wekaauthcli user delete %s", username)
		_, stderr, err := executor.ExecSensitive(ctx, "RemoveUser", []string{"bash", "-ce", cmd})
		if err != nil {
			logger.SetError(err, "Failed to remove user", "stderr", stderr.String())
			return err
		}
		return nil
	}
	return nil
}

func (c *CliWekaService) GetUsers(ctx context.Context) ([]WekaUserResponse, error) {
	existingUsers := []WekaUserResponse{}
	cmd := "wekaauthcli user -J"
	executor, err := c.getExecutor(ctx)
	if err != nil {
		return nil, err
	}

	stdout, _, err := executor.ExecSensitive(ctx, "WekaListUsers", []string{"bash", "-ce", cmd})
	if err != nil {
		return nil, err
	}
	err = json.Unmarshal(stdout.Bytes(), &existingUsers)
	if err != nil {
		return nil, err
	}
	return existingUsers, nil
}

func (c *CliWekaService) getExecutor(ctx context.Context) (podexec.Exec, error) {
	return c.execService.GetExecutorWithTimeout(ctx, c.Container, c.timeout)
}

func (c *CliWekaService) EnsureUser(ctx context.Context, username, password, role string) error {
	existingUsers, err := c.GetUsers(ctx)
	if err != nil {
		return err
	}

	for _, user := range existingUsers {
		if user.Username == username {
			return nil
		}
	}

	executor, err := c.getExecutor(ctx)
	if err != nil {
		return err
	}

	_, stderr, err := execWithPassword(ctx, executor, "AddClusterUser", password, "user", "add", username, role)
	if err != nil {
		return errors.Wrapf(err, "Failed to add user: %s", stderr.String())
	}
	return nil
}

func (c *CliWekaService) SetUserPassword(ctx context.Context, username, password string) error {
	executor, err := c.getExecutor(ctx)
	if err != nil {
		return err
	}

	_, stderr, err := execWithPassword(ctx, executor, "SetUserPassword", password, "user", "passwd", "--username", username)
	if err != nil {
		return errors.Wrapf(err, "Failed to set user password: %s", stderr.String())
	}
	return nil
}

// execWithPassword runs `wekaauthcli <args...> -- <password>`, reading the password from stdin so it stays out of the exec request
func execWithPassword(ctx context.Context, executor podexec.Exec, name, password string, args ...string) (stdout, stderr bytes.Buffer, err error) {
	// read to EOF, not to the first newline, so WEKA gets the Secret's exact bytes
	script := `IFS= read -r -d '' pw; exec wekaauthcli "$@" -- "$pw"`
	return executor.ExecSensitiveWithStdin(ctx, name, append([]string{"bash", "-c", script, "wekaauthcli"}, args...), password)
}

func (c *CliWekaService) GetInterfaceNameByIpAddress(ctx context.Context, ip string) (string, error) {
	if ip == "" {
		return "", errors.New("ip address is empty")
	}
	executor, err := c.getExecutor(ctx)
	if err != nil {
		return "", err
	}

	cmd := fmt.Sprintf("ip route show | grep -w %s | head -1 | awk '{print $5}'", ip)
	stdout, stderr, err := executor.ExecNamed(ctx, "GetInterfaceNameByIpAddress", []string{"bash", "-ce", cmd})
	if err != nil {
		return "", errors.Wrapf(err, "Failed to get interface name: %s", stderr.String())
	}
	return stdout.String(), nil
}

func (c *CliWekaService) GenerateJoinSecret(ctx context.Context) (string, error) {
	var data string
	err := c.RunJsonCmd(ctx, []string{
		"wekaauthcli", "cluster", "join-token", "generate", "--access-token-timeout", "5200w", "--json",
	}, "GenerateJoinSecret", &data)
	if err != nil {
		return "", err
	}
	return data, nil
}

func (c *CliWekaService) SetS3FwdEra(ctx context.Context, hostId int) error {
	var resp struct {
		State  string `json:"state"`
		Detail string `json:"detail"`
	}
	cmd := []string{"wekaauthcli", "debug", "jrpc", "s3_fwd_set_era", fmt.Sprintf("hostId=%d", hostId), "on=true"}
	if err := c.RunJsonCmd(ctx, cmd, "SetS3FwdEra", &resp); err != nil {
		return err
	}
	if resp.State != "done" {
		return fmt.Errorf("s3_fwd_set_era returned state %q (%s)", resp.State, resp.Detail)
	}
	return nil
}

func (c *CliWekaService) JoinS3Cluster(ctx context.Context, containerId int) error {
	ctx, logger := instrumentation.CreateLogSpan(ctx, "JoinS3Cluster")
	defer logger.End()

	executor, err := c.getExecutor(ctx)
	if err != nil {
		logger.SetError(err, "Failed to get executor")
		return err
	}

	cmd := []string{
		"wekaauthcli", "s3", "cluster", "containers", "add", strconv.Itoa(containerId),
	}

	stdout, stderr, err := executor.ExecNamed(ctx, "JoinS3Cluster", cmd)
	// error: Trying to set an invalid S3 configuration: Specified host HostId<4> is already part of the S3 cluster
	if err != nil && strings.Contains(stderr.String(), "already part of the S3 cluster") {
		return nil
	}
	if err != nil {
		logger.SetError(err, "Failed to join S3 cluster", "stderr", stderr.String(), "stdout", stdout.String())
		return err
	}

	return nil
}

func (c *CliWekaService) RemoveFromS3Cluster(ctx context.Context, containerId int) error {
	ctx, logger := instrumentation.CreateLogSpan(ctx, "RemoveFromS3Cluster")
	defer logger.End()

	executor, err := c.getExecutor(ctx)
	if err != nil {
		return err
	}

	cmd := []string{
		"wekaauthcli", "s3", "cluster", "containers", "remove", strconv.Itoa(containerId),
	}

	stdout, stderr, err := executor.ExecNamed(ctx, "RemoveFromS3Cluster", cmd)
	if err != nil {
		if strings.Contains(stderr.String(), "is not part of the S3 cluster") {
			logger.Warn("Container is not part of the S3 cluster", "containerId", containerId, "err", stderr.String(), "stdout", stdout.String())
			return nil
		}
		if strings.Contains(stderr.String(), fmt.Sprintf("error: Unrecognized host ID HostId<%d>", containerId)) {
			logger.Warn("Container is not recognized by the S3 cluster", "containerId", containerId, "err", stderr.String(), "stdout", stdout.String())
			return nil
		}
		if strings.Contains(stderr.String(), fmt.Sprintf("error: Unrecognized host ID %d", containerId)) {
			logger.Warn("Container is not recognized by the S3 cluster", "containerId", containerId, "err", stderr.String(), "stdout", stdout.String())
			return nil
		}
		if strings.Contains(stderr.String(), "S3 cluster is not configured") {
			logger.Error(err, "S3 cluster is not configured", "stderr", stderr.String(), "stdout", stdout.String())
			return fmt.Errorf("s3 cluster is not configured")
		}
		logger.Error(err, "Failed to remove from S3 cluster", "stderr", stderr.String(), "stdout", stdout.String())
		return err
	}

	return nil
}

func (c *CliWekaService) GetSmbwCluster(ctx context.Context) (*SmbwCluster, error) {
	// weka smb cluster --json
	cmd := []string{
		"wekaauthcli", "smb", "cluster", "--json",
	}

	var smbwCluster SmbwCluster
	err := c.RunJsonCmd(ctx, cmd, "GetSmbwCluster", &smbwCluster)
	if err != nil {
		return nil, err
	}
	return &smbwCluster, nil
}

func (c *CliWekaService) CreateSmbwCluster(ctx context.Context, params *SmbwParams) error {
	ctx, logger := instrumentation.CreateLogSpan(ctx, "CreateSmbwCluster")
	defer logger.End()

	executor, err := c.getExecutor(ctx)
	if err != nil {
		return err
	}

	clusterName := params.ClusterName
	if clusterName == "" {
		clusterName = "default"
	}

	cmd := []string{
		"wekaauthcli", "smb", "cluster", "create",
		clusterName,
		params.DomainName,
		".config_fs",
		"--container-ids", commaSeparatedInts(params.ContainerIds),
	}

	// Add optional creation-time flags
	if params.Symlink != nil {
		cmd = append(cmd, "--symlink", boolToOnOff(*params.Symlink))
	}
	if params.DomainNetbiosName != "" {
		cmd = append(cmd, "--domain-netbios-name", params.DomainNetbiosName)
	}
	if params.IdmapBackend != "" {
		cmd = append(cmd, "--idmap-backend", params.IdmapBackend)
	}
	if params.DefaultDomainMappingFromId != nil {
		cmd = append(cmd, "--default-domain-mapping-from-id", strconv.Itoa(*params.DefaultDomainMappingFromId))
	}
	if params.DefaultDomainMappingToId != nil {
		cmd = append(cmd, "--default-domain-mapping-to-id", strconv.Itoa(*params.DefaultDomainMappingToId))
	}
	if params.JoinedDomainMappingFromId != nil {
		cmd = append(cmd, "--joined-domain-mapping-from-id", strconv.Itoa(*params.JoinedDomainMappingFromId))
	}
	if params.JoinedDomainMappingToId != nil {
		cmd = append(cmd, "--joined-domain-mapping-to-id", strconv.Itoa(*params.JoinedDomainMappingToId))
	}
	if params.Encryption != "" {
		cmd = append(cmd, "--encryption", params.Encryption)
	}
	if params.ScaleOutMode != "" {
		cmd = append(cmd, "--scale-out-mode", params.ScaleOutMode)
	}
	if params.SmbConfExtra != "" {
		cmd = append(cmd, "--smb-conf-extra", params.SmbConfExtra)
	}

	// IP pools and ranges
	for _, pool := range params.IpPools {
		cmd = append(cmd, "--smb-ips-pool", pool)
	}
	for _, ipRange := range params.IpRanges {
		cmd = append(cmd, "--smb-ips-range", ipRange)
	}

	_, stderr, err := executor.ExecNamed(ctx, "CreateSmbwCluster", cmd)
	if err != nil {
		stderrStr := stderr.String()
		if strings.Contains(stderrStr, "already configured") {
			return &SmbwClusterExists{err}
		}
		logger.SetError(err, "Failed to create SMB-W cluster", "stderr", stderrStr)
		return err
	}

	return nil
}

func (c *CliWekaService) UpdateSmbwCluster(ctx context.Context, params SmbwUpdateParams) error {
	ctx, logger := instrumentation.CreateLogSpan(ctx, "UpdateSmbwCluster")
	defer logger.End()

	executor, err := c.getExecutor(ctx)
	if err != nil {
		return err
	}

	cmd := []string{
		"weka", "smb", "cluster", "update",
	}

	// Add optional updateable flags
	if params.Encryption != "" {
		cmd = append(cmd, "--encryption", params.Encryption)
	}

	// IP pools and ranges
	for _, pool := range params.IpPools {
		cmd = append(cmd, "--smb-ips-pool", pool)
	}
	for _, ipRange := range params.IpRanges {
		cmd = append(cmd, "--smb-ips-range", ipRange)
	}

	_, stderr, err := executor.ExecNamed(ctx, "UpdateSmbwCluster", cmd)
	if err != nil {
		stderrStr := stderr.String()
		logger.SetError(err, "Failed to update SMB-W cluster", "stderr", stderrStr)
		return err
	}

	return nil
}

func (c *CliWekaService) ListSmbwClusterContainers(ctx context.Context) ([]int, error) {
	// weka smb cluster --json
	// Parse sambaHosts field from cluster info (containers list command removed in 5.1.x)
	type smbClusterInfo struct {
		SambaHosts []string `json:"sambaHosts"`
	}
	var clusterInfo smbClusterInfo

	cmd := []string{
		"wekaauthcli", "smb", "cluster", "--json",
	}
	err := c.RunJsonCmd(ctx, cmd, "ListSmbwClusterContainers", &clusterInfo)
	if err != nil {
		err = fmt.Errorf("failed to list SMB-W cluster containers: %w", err)
		return nil, err
	}

	containerIds := make([]int, 0, len(clusterInfo.SambaHosts))
	for _, hostIdStr := range clusterInfo.SambaHosts {
		id, err := domain.HostIdToContainerId(hostIdStr)
		if err != nil {
			return nil, err
		}
		containerIds = append(containerIds, id)
	}
	return containerIds, nil
}

func (c *CliWekaService) DeleteSmbwCluster(ctx context.Context) error {
	ctx, logger := instrumentation.CreateLogSpan(ctx, "DeleteSmbwCluster")
	defer logger.End()

	executor, err := c.getExecutor(ctx)
	if err != nil {
		return err
	}

	cmd := []string{
		"wekaauthcli", "smb", "cluster", "destroy", "-f",
	}

	_, stderr, err := executor.ExecNamed(ctx, "DeleteSmbwCluster", cmd)
	if err != nil {
		logger.Error(err, "Failed to delete SMB-W cluster", "stderr", stderr.String())
		return err
	}
	return nil
}

func (c *CliWekaService) JoinSmbwCluster(ctx context.Context, containerId int) error {
	ctx, logger := instrumentation.CreateLogSpan(ctx, "JoinSmbwCluster")
	defer logger.End()

	executor, err := c.getExecutor(ctx)
	if err != nil {
		logger.SetError(err, "Failed to get executor")
		return err
	}

	cmd := []string{
		"wekaauthcli", "smb", "cluster", "container", "add", "-f", "--container-ids", strconv.Itoa(containerId),
	}

	logger.SetValues("containerId", containerId)

	stdout, stderr, err := executor.ExecNamed(ctx, "JoinSmbwCluster", cmd)
	if err != nil {
		if strings.Contains(stderr.String(), "already part of the cluster") {
			logger.Info("host already part of SMB-W cluster, skipping join")
			return nil
		}
	}
	if err != nil {
		logger.SetError(err, "Failed to join SMB-W cluster", "stderr", stderr.String(), "stdout", stdout.String())
		return fmt.Errorf("failed to join SMB-W cluster: %w, stderr: %s, stdout: %s", err, stderr.String(), stdout.String())
	}

	logger.Info("Successfully joined SMB-W cluster")

	return nil
}

func (c *CliWekaService) RemoveFromSmbwCluster(ctx context.Context, containerId int) error {
	ctx, logger := instrumentation.CreateLogSpan(ctx, "RemoveFromSmbwCluster")
	defer logger.End()

	executor, err := c.getExecutor(ctx)
	if err != nil {
		return err
	}

	logger.SetValues("container_id", containerId)
	cmd := []string{
		"wekaauthcli", "smb", "cluster", "container", "remove", "-f", "--container-ids", strconv.Itoa(containerId),
	}

	stdout, stderr, err := executor.ExecNamed(ctx, "RemoveFromSmbwCluster", cmd)
	if err != nil {
		if strings.Contains(stderr.String(), "is not part of the cluster") {
			logger.Warn("Container is not part of the SMB-W cluster", "err", stderr.String(), "stdout", stdout.String())
			return nil
		}
		if strings.Contains(stderr.String(), fmt.Sprintf("error: Unrecognized host ID HostId<%d>", containerId)) {
			logger.Warn("Container is not recognized by the SMB-W cluster", "err", stderr.String(), "stdout", stdout.String())
			return nil
		}
		if strings.Contains(stderr.String(), "Cluster not joined") {
			logger.Warn("Cluster not joined, considering container as not part of SMB-W cluster", "err", stderr.String(), "stdout", stdout.String())
			return nil
		}
		if strings.Contains(stderr.String(), "SMB cluster is not configured") {
			logger.Error(err, "SMB-W cluster is not configured", "stderr", stderr.String(), "stdout", stdout.String())
			return fmt.Errorf("SMB-W cluster is not configured")
		}
		logger.Error(err, "Failed to remove from SMB-W cluster", "stderr", stderr.String(), "stdout", stdout.String())
		return fmt.Errorf("failed to remove from SMB-W cluster: %w, stderr: %s, stdout: %s", err, stderr.String(), stdout.String())
	}

	return nil
}

func (c *CliWekaService) getNfsInterfaceGroup(ctx context.Context, executor podexec.Exec, interfaceGroupName string) (*NfsInterfaceGroup, error) {
	logger := instrumentation.CurrentSpanLogger(ctx)

	cmd := []string{
		"weka", "nfs", "interface-group", "--name", interfaceGroupName, "--json",
	}
	stdout, stderr, err := executor.ExecNamed(ctx, "GetNfsInterfaceGroup", cmd)
	if err != nil {
		logger.SetError(err, "Failed to get NFS interface group", "interfaceGroup", interfaceGroupName, "stderr", stderr.String())
		return nil, err
	}

	var interfaceGroups []NfsInterfaceGroup
	if parseErr := json.Unmarshal(stdout.Bytes(), &interfaceGroups); parseErr != nil {
		logger.SetError(parseErr, "Failed to parse NFS interface group JSON", "stdout", stdout.String())
		return nil, parseErr
	}

	if len(interfaceGroups) == 0 {
		return nil, errors.Errorf("NFS interface group %s not found", interfaceGroupName)
	}

	return &interfaceGroups[0], nil
}

// EnsureNfsInterfaceGroupPorts ensures the NFS interface group has the specified ports for a container.
// It fetches current state and reconciles to desired state by adding missing ports and removing extra ones.
func (c *CliWekaService) EnsureNfsInterfaceGroupPorts(ctx context.Context, interfaceGroupName string, containerId int, targetInterfaces []string) error {
	ctx, logger := instrumentation.CreateLogSpan(ctx, "EnsureNfsInterfaceGroupPorts")
	defer logger.End()

	executor, err := c.getExecutor(ctx)
	if err != nil {
		return err
	}

	containerIdStr := strconv.Itoa(containerId)

	group, err := c.getNfsInterfaceGroup(ctx, executor, interfaceGroupName)
	if err != nil {
		return err
	}

	// Get current ports for this container
	currentInterfaces, err := group.ContainerPorts(containerId)
	if err != nil {
		logger.SetError(err, "Failed to read current NFS interface group ports", "containerId", containerId)
		return err
	}

	// Calculate what needs to be added and removed
	toAdd := diffStringSlices(targetInterfaces, currentInterfaces)
	toRemove := diffStringSlices(currentInterfaces, targetInterfaces)

	logger.Info("NFS interface group port reconciliation",
		"containerId", containerId,
		"current", currentInterfaces,
		"target", targetInterfaces,
		"toAdd", toAdd,
		"toRemove", toRemove)

	// Add new interfaces first (before removing old ones to avoid service interruption)
	for _, interfaceName := range toAdd {
		cmd := []string{
			"wekaauthcli", "nfs", "interface-group", "port", "add", interfaceGroupName, containerIdStr, interfaceName,
		}
		_, stderr, err := executor.ExecNamed(ctx, "AddNfsInterfaceGroupPort", cmd)
		if err != nil {
			stderrStr := stderr.String()
			// Handle two distinct error cases from Weka:
			//
			// 1. CONSTRAINT VIOLATION (FATAL):
			//    error: A host can't be added more than once to the same interface group. The host 13 is already part of group MgmtInterfaceGroup, but with port enp99s0f0np0.
			//
			// 2. IDEMPOTENT CASE (OK):
			//    error: The host 13 with port enp99s0f0np0 is already part of group MgmtInterfaceGroup.
			if strings.Contains(stderrStr, "host can't be added more than once to the same interface group") {
				logger.SetError(err, "Cannot add multiple interfaces per host to NFS interface group",
					"interface", interfaceName,
					"containerId", containerId,
					"interfaceGroup", interfaceGroupName,
					"stderr", stderrStr)
				return errors.Wrapf(err,
					"NFS interface group constraint violation: host %d already has a different interface in group %s. "+
						"Weka only allows one interface per host in an NFS interface group. Error: %s",
					containerId, interfaceGroupName, stderrStr)
			}

			if strings.Contains(stderrStr, fmt.Sprintf("port %s is already part of group", interfaceName)) {
				// Idempotent case: same host + same interface already configured
				logger.Info("Interface already part of NFS group (idempotent)",
					"interface", interfaceName,
					"containerId", containerId)
				continue
			}

			logger.SetError(err, "Failed to add NFS interface group port", "interface", interfaceName, "stderr", stderrStr)
			return err
		}
		logger.Info("Added interface to NFS group", "interface", interfaceName)
	}

	// Remove interfaces that shouldn't be there
	for _, interfaceName := range toRemove {
		cmd := []string{
			"wekaauthcli", "nfs", "interface-group", "port", "delete", "-f", interfaceGroupName, containerIdStr, interfaceName,
		}
		_, stderr, err := executor.ExecNamed(ctx, "RemoveNfsInterfaceGroupPort", cmd)
		if err != nil {
			msg := stderr.String()
			if strings.Contains(msg, "is not part of group") {
				logger.Info("Interface already not part of NFS group", "interface", interfaceName)
				continue
			}
			logger.SetError(err, "Failed to remove NFS interface group port", "interface", interfaceName, "stderr", msg)
			return err
		}
		logger.Info("Removed interface from NFS group", "interface", interfaceName)
	}

	return nil
}

func (c *CliWekaService) CreateS3Cluster(ctx context.Context, s3Params S3Params, featureFlags *domain.FeatureFlags) error {
	ctx, logger := instrumentation.CreateLogSpan(ctx, "CreateS3Cluster")
	defer logger.End()
	executor, err := c.getExecutor(ctx)
	if err != nil {
		return err
	}

	cmd := []string{"wekaauthcli", "s3", "cluster", "create", "default"}
	if !featureFlags.S3ClusterCreateWithoutConfigFs {
		cmd = append(cmd, ".config_fs")
	}
	cmd = append(cmd,
		"--port", strconv.Itoa(s3Params.EnvoyPort),
		// The off-path forwarder serves its admin surface on Envoy's admin port, so this one flag
		// covers both modes. --slb-forwarder-admin-port only asserts equality against the configured
		// envoy admin port, it never sets it.
		"--envoy-admin-port", strconv.Itoa(s3Params.EnvoyAdminPort),
		"--internal-port", strconv.Itoa(s3Params.S3Port),
		"--container", commaSeparatedInts(s3Params.ContainerIds),
		// "--container-name", s3Params.MinioContainerName,
		// "--envoy-container-name", s3Params.EnvoyContainerName,
	)

	// Append additional cluster create args from S3Config
	cmd = append(cmd, s3Params.ClusterCreateArgs...)

	_, stderr, err := executor.ExecNamed(ctx, "CreateS3Cluster", cmd)
	if err != nil {
		if strings.Contains(stderr.String(), "already exists") {
			return &S3ClusterExists{err}
		}
		logger.SetError(err, "Failed to create S3 cluster", "stderr", stderr.String())
		return err
	}

	return nil
}

func (c *CliWekaService) ListS3ClusterContainers(ctx context.Context) ([]int, error) {
	// weka s3 cluster containers list --json
	// [
	// 	"HostId<0>",
	// 	"HostId<8>"
	// ]
	var hostIdStrings []string

	cmd := []string{
		"wekaauthcli", "s3", "cluster", "containers", "list", "--json",
	}
	err := c.RunJsonCmd(ctx, cmd, "ListS3ClusterContainers", &hostIdStrings)
	if err != nil {
		err = fmt.Errorf("failed to list S3 cluster containers: %w", err)
		return nil, err
	}

	containerIds := make([]int, 0, len(hostIdStrings))
	for _, hostIdStr := range hostIdStrings {
		id, err := domain.HostIdToContainerId(hostIdStr)
		if err != nil {
			return nil, err
		}
		containerIds = append(containerIds, id)
	}
	return containerIds, nil
}

func (c *CliWekaService) DeleteS3Cluster(ctx context.Context) error {
	ctx, logger := instrumentation.CreateLogSpan(ctx, "DeleteS3Cluster")
	defer logger.End()

	executor, err := c.getExecutor(ctx)
	if err != nil {
		return err
	}

	cmd := []string{
		"wekaauthcli", "s3", "cluster", "destroy", "-f",
	}

	_, stderr, err := executor.ExecNamed(ctx, "DeleteS3Cluster", cmd)
	if err != nil {
		logger.Error(err, "Failed to delete S3 cluster", "stderr", stderr.String())
		return err
	}
	return nil
}

// DeleteNfsInterfaceGroup removes the NFS interface group (including its ports and floating IPs).
// It is idempotent: a "does not exist" result is treated as success so the operation can be retried
// safely and won't fail once the group has already been removed.
func (c *CliWekaService) DeleteNfsInterfaceGroup(ctx context.Context, interfaceGroupName string) error {
	ctx, logger := instrumentation.CreateLogSpan(ctx, "DeleteNfsInterfaceGroup")
	defer logger.End()

	executor, err := c.getExecutor(ctx)
	if err != nil {
		return err
	}

	cmd := []string{
		"wekaauthcli", "nfs", "interface-group", "remove", interfaceGroupName, "-f",
	}

	_, stderr, err := executor.ExecNamed(ctx, "DeleteNfsInterfaceGroup", cmd)
	if err != nil {
		stderrStr := stderr.String()
		// Idempotency: treat a missing interface group as success. Match specifically on the
		// interface-group-not-found signature (case-insensitive) so unrelated failures, such as a
		// missing CLI binary ("wekaauthcli: not found"), are not masked as success.
		lowerStderr := strings.ToLower(stderrStr)
		if strings.Contains(lowerStderr, "interface group") &&
			(strings.Contains(lowerStderr, "does not exist") || strings.Contains(lowerStderr, "not found")) {
			logger.Info("NFS interface group already removed", "interfaceGroup", interfaceGroupName)
			return nil
		}
		logger.Error(err, "Failed to delete NFS interface group", "interfaceGroup", interfaceGroupName, "stderr", stderrStr)
		return err
	}
	return nil
}

// NfsInterfaceGroupName is the name of the interface group the operator manages for NFS.
// It is defined here so NFS creation (ConfigureNfs) and teardown (DestroyNfs in the
// wekacluster controller) always target the same group and can't drift apart.
const NfsInterfaceGroupName = "MgmtInterfaceGroup"

func (c *CliWekaService) ConfigureNfs(ctx context.Context, nfsParams *NFSParams) error {
	ctx, logger := instrumentation.CreateLogSpan(ctx, "ConfigureNfs")
	defer logger.End()

	executor, err := c.getExecutor(ctx)
	if err != nil {
		return err
	}

	cmd := []string{
		"wekaauthcli", "nfs", "global-config", "set", "--config-fs", nfsParams.ConfigFilesystem,
	}

	stdout, stderr, err := executor.ExecNamed(ctx, "ConfigureNfsConfigFilesystem", cmd)
	if err != nil {
		logger.SetError(err, "Failed to configure NFS config filesystem", "stderr", stderr.String(), "stdout", stdout.String())
		return err
	}

	if len(nfsParams.SupportedVersions) > 0 {
		cmd = []string{
			"wekaauthcli", "nfs", "global-config", "set", "--supported-versions", strings.Join(nfsParams.SupportedVersions, ","),
		}
		stdout, stderr, err = executor.ExecNamed(ctx, "ConfigureNfsSupportedVersions", cmd)
		if err != nil {
			logger.SetError(err, "Failed to configure NFS supported versions", "stderr", stderr.String(), "stdout", stdout.String())
			return err
		}
	}

	// Configure NFS ports if specified
	if nfsParams.MountdPort > 0 || nfsParams.LockmanagerPort > 0 || nfsParams.NotifyPort > 0 {
		cmd = []string{"wekaauthcli", "nfs", "global-config", "set", "-f"}
		if nfsParams.MountdPort > 0 {
			cmd = append(cmd, "--mountd-port", strconv.Itoa(nfsParams.MountdPort))
		}
		if nfsParams.LockmanagerPort > 0 {
			cmd = append(cmd, "--lockmgr-port", strconv.Itoa(nfsParams.LockmanagerPort))
		}
		if nfsParams.NotifyPort > 0 {
			cmd = append(cmd, "--notify-port", strconv.Itoa(nfsParams.NotifyPort))
		}
		stdout, stderr, err = executor.ExecNamed(ctx, "ConfigureNfsPorts", cmd)
		if err != nil {
			logger.SetError(err, "Failed to configure NFS ports", "stderr", stderr.String(), "stdout", stdout.String())
			return err
		}
	}

	// create interface group if it doesn't exist
	interfaceGroupName := NfsInterfaceGroupName
	cmd = []string{
		"wekaauthcli", "nfs", "interface-group", "add", interfaceGroupName, "NFS", "--subnet", "0.0.0.0",
	}
	_, stderr, err = executor.ExecNamed(ctx, "ConfigureNfsInterfaceGroup", cmd)
	if err != nil {
		if strings.Contains(stderr.String(), "already exists") {
			logger.Info("NFS interface group already exists, tolerating", "interfaceGroup", interfaceGroupName)
			// Pointer, not value: EnsureNfs matches this with errors.As against
			// *NfsInterfaceGroupExists, which never matches a value-typed error.
			return &NfsInterfaceGroupExists{err}
		} else {
			logger.SetError(err, "Failed to configure NFS interface group", "interfaceGroup", interfaceGroupName, "stderr", stderr.String())
			return err
		}
	}

	return nil
}

func (c *CliWekaService) ConfigureDataServicesGlobalConfig(ctx context.Context) error {
	ctx, logger := instrumentation.CreateLogSpan(ctx, "ConfigureDataServicesGlobalConfig")
	defer logger.End()

	executor, err := c.getExecutor(ctx)
	if err != nil {
		return err
	}

	cmd := []string{
		"weka", "dataservice", "global-config", "set", "--config-fs", ".config_fs",
	}

	_, stderr, err := executor.ExecNamed(ctx, "ConfigureDataServicesGlobalConfig", cmd)
	if err != nil {
		logger.SetError(err, "Failed to configure data services global config", "stderr", stderr.String())
		return err
	}

	return nil
}

// EnsureNfsIpRanges ensures the NFS interface group has the exact set of IP ranges specified.
// It fetches the current IPs, compares with target, and adds/removes as needed to reach desired state.
func (c *CliWekaService) EnsureNfsIpRanges(ctx context.Context, interfaceGroupName string, targetIpRanges []string) error {
	ctx, logger := instrumentation.CreateLogSpan(ctx, "EnsureNfsIpRanges")
	defer logger.End()

	executor, err := c.getExecutor(ctx)
	if err != nil {
		return err
	}

	// Fetch current interface group configuration
	cmd := []string{
		"weka", "nfs", "interface-group", "--name", interfaceGroupName, "--json",
	}
	stdout, stderr, err := executor.ExecNamed(ctx, "GetNfsInterfaceGroup", cmd)
	if err != nil {
		logger.SetError(err, "Failed to get NFS interface group", "interfaceGroup", interfaceGroupName, "stderr", stderr.String())
		return err
	}

	// Parse the response
	var interfaceGroups []NfsInterfaceGroup
	if unmarshalErr := json.Unmarshal(stdout.Bytes(), &interfaceGroups); unmarshalErr != nil {
		logger.SetError(unmarshalErr, "Failed to parse NFS interface group JSON", "stdout", stdout.String())
		return unmarshalErr
	}

	if len(interfaceGroups) == 0 {
		return errors.Errorf("NFS interface group %s not found", interfaceGroupName)
	}

	currentIps := interfaceGroups[0].Ips

	rangesToAdd, rangesToRemove, err := util.IpRangesDiff(currentIps, targetIpRanges)
	if err != nil {
		logger.SetError(err, "Failed to diff NFS interface group IP ranges", "current", currentIps, "ipRanges", targetIpRanges)
		return err
	}

	logger.Info("IP range reconciliation", "current", currentIps, "target", targetIpRanges, "rangesToAdd", rangesToAdd, "rangesToRemove", rangesToRemove)

	// IMPORTANT: Add new IP ranges BEFORE removing old ones to avoid deadlock/service interruption
	for _, ipRange := range rangesToAdd {
		cmd = []string{
			"wekaauthcli", "nfs", "interface-group", "ip-range", "add", interfaceGroupName, ipRange,
		}
		_, stderr, err = executor.ExecNamed(ctx, "AddNfsInterfaceGroupIpRange", cmd)
		if err != nil {
			logger.SetError(err, "Failed to add NFS interface group IP range", "interfaceGroup", interfaceGroupName, "ipRange", ipRange, "stderr", stderr.String())
			return err
		}
		logger.Info("Added IP range to NFS interface group", "ipRange", ipRange, "interfaceGroup", interfaceGroupName)
	}

	// Now remove IP ranges that shouldn't be there (after adding new ones)
	for _, ipRange := range rangesToRemove {
		cmd = []string{
			"weka", "nfs", "interface-group", "ip-range", "remove", interfaceGroupName, ipRange, "-f",
		}
		_, stderr, err = executor.ExecNamed(ctx, "RemoveNfsInterfaceGroupIpRange", cmd)
		if err != nil {
			logger.SetError(err, "Failed to remove NFS interface group IP range", "interfaceGroup", interfaceGroupName, "ipRange", ipRange, "stderr", stderr.String())
			return err
		}
		logger.Info("Removed IP range from NFS interface group", "ipRange", ipRange, "interfaceGroup", interfaceGroupName)
	}

	return nil
}

func commaSeparatedInts(ids []int) string {
	var strIds []string
	for _, id := range ids {
		strIds = append(strIds, strconv.Itoa(id))
	}
	return strings.Join(strIds, ",")
}

// boolToOnOff converts a boolean to "on" or "off" string for CLI commands
func boolToOnOff(b bool) string {
	if b {
		return "on"
	}
	return "off"
}

// diffStringSlices returns elements in 'a' that are not in 'b'
func diffStringSlices(a, b []string) []string {
	bMap := make(map[string]bool)
	for _, item := range b {
		bMap[item] = true
	}

	var result []string
	for _, item := range a {
		if !bMap[item] {
			result = append(result, item)
		}
	}
	return result
}

func (c *CliWekaService) CreateFilesystemGroup(ctx context.Context, name string) error {
	logger := instrumentation.CurrentSpanLogger(ctx)
	executor, err := c.getExecutor(ctx)
	if err != nil {
		return err
	}
	cmd := []string{
		"weka", "fs", "group", "create", name,
	}
	stdout, stderr, err := executor.ExecNamed(ctx, "CreateFilesystemGroup", cmd)
	if err != nil {
		if strings.Contains(stderr.String(), "already exists") {
			logger.Info("fs group already exists", "name", name)
			return &FilesystemGroupExists{err}
		}
		logger.Error(err, "failed to create fs group", "stderr", stderr.String(), "stdout", stdout.String())
		return err
	}
	return nil
}

func (c *CliWekaService) CreateFilesystem(ctx context.Context, name, group string, params FSParams) error {
	executor, err := c.getExecutor(ctx)
	if err != nil {
		return err
	}
	cmd := []string{
		"wekaauthcli", "fs", "create", name, group, params.TotalCapacity,
	}

	if params.ThinProvisioningEnabled {
		cmd = append(cmd, "--thin-provision-max-ssd", params.TotalCapacity, "--thin-provision-min-ssd", params.ThickProvisioningCapacity)
	}

	if params.IsEncrypted {
		cmd = append(cmd, "--encrypted")
		if params.NoKmsEncryption {
			cmd = append(cmd, "--allow-no-kms")
		}
	}

	_, stderr, err := executor.ExecNamed(ctx, "CreateFilesystem", cmd)
	if err != nil {
		if strings.Contains(stderr.String(), "already exists") {
			return &FilesystemExists{err}
		}
		return fmt.Errorf("failed to create filesystem %s: %v - %s", name, err, stderr.String())
	}
	return nil
}

func (c *CliWekaService) GetWekaStatus(ctx context.Context) (WekaStatusResponse, error) {
	cmd := []string{
		"wekaauthcli", "status", "--json",
	}

	var payload json.RawMessage
	if err := c.RunJsonCmd(ctx, cmd, "GetWekaStatus", &payload); err != nil {
		return WekaStatusResponse{}, err
	}
	return parseWekaStatus(payload)
}

func (c *CliWekaService) RunJsonCmd(ctx context.Context, cmd []string, name string, data any) error {
	ctx, spanLogger := instrumentation.CreateLogSpan(ctx, name)
	defer spanLogger.End()

	executor, err := c.getExecutor(ctx)
	if err != nil {
		return err
	}

	output, stderr, err := executor.ExecNamed(ctx, name, cmd)
	if err != nil {
		err = fmt.Errorf("failed to run command %s: %w - %s", strings.Join(cmd, " "), err, stderr.String())
		return err
	}

	err = json.Unmarshal(output.Bytes(), data)
	if err != nil {
		err = fmt.Errorf("failed to unmarshal json: %v", err)
		return err
	}

	return nil
}

func (c *CliWekaService) DeactivateContainer(ctx context.Context, containerId int) error {
	executor, err := c.getExecutor(ctx)
	if err != nil {
		return err
	}
	cmd := []string{
		"wekaauthcli", "cluster", "container", "deactivate", strconv.Itoa(containerId),
	}
	_, stderr, err := executor.ExecNamed(ctx, "DeactivateContainer", cmd)
	if err != nil {
		if strings.Contains(stderr.String(), fmt.Sprintf("Host HostId<%d> not found", containerId)) {
			return nil
		}
		err = errors.Wrapf(err, "Failed to deactivate container %d: %s", containerId, stderr.String())
		return err
	}
	return nil
}

func (c *CliWekaService) ActivateContainer(ctx context.Context, containerId int) error {
	executor, err := c.getExecutor(ctx)
	if err != nil {
		return err
	}
	cmd := []string{
		"wekaauthcli", "cluster", "container", "activate", strconv.Itoa(containerId),
	}
	_, stderr, err := executor.ExecNamed(ctx, "ActivateContainer", cmd)
	if err != nil {
		return errors.Wrapf(err, "Failed to activate container %d: %s", containerId, stderr.String())
	}
	return nil
}

func (c *CliWekaService) SupportsFlag(ctx context.Context, command, flagName string) bool {
	ctx, logger := instrumentation.CreateLogSpan(ctx, "SupportsFlag", "command", command, "flag", flagName)
	defer logger.End()

	// Validate inputs
	if command == "" || flagName == "" {
		logger.Debug("Empty command or flag name", "command", command, "flag", flagName)
		return false
	}

	executor, err := c.getExecutor(ctx)
	if err != nil {
		logger.Debug("Failed to get executor for flag check", "error", err)
		return false
	}

	// Split command into binary and arguments, then append --help
	cmdParts := strings.Fields(command)
	if len(cmdParts) == 0 {
		logger.Debug("Command has no executable part", "command", command)
		return false
	}
	cmdParts = append(cmdParts, "--help")

	stdout, stderr, err := executor.ExecNamed(ctx, "CheckFlagSupport", cmdParts)
	if err != nil {
		logger.Debug("Flag is not supported or help command failed", "error", err)
		return false
	}

	// Check if the help output contains the flag as a literal substring
	output := stdout.String() + stderr.String()
	if strings.Contains(output, "--"+flagName) {
		logger.Debug("Flag is supported")
		return true
	}

	logger.Debug("Flag is not supported")
	return false
}

func (c *CliWekaService) AddDrive(ctx context.Context, containerId int, devicePath string, pool *string) error {
	executor, err := c.getExecutor(ctx)
	if err != nil {
		return err
	}

	cmd := []string{
		"weka", "cluster", "drive", "add", strconv.Itoa(containerId), devicePath,
	}

	if pool != nil && *pool != "" {
		cmd = append(cmd, "--pool", *pool)
	}

	_, stderr, err := executor.ExecNamed(ctx, "AddDrive", cmd)
	if err != nil && strings.Contains(stderr.String(), "Device is already in use") {
		return nil
	}
	if err != nil {
		err = errors.Wrapf(err, "Failed to add drive %s to container %d: %s", devicePath, containerId, stderr.String())
		return err
	}
	return nil
}

func (c *CliWekaService) RemoveDrive(ctx context.Context, driveUuid string) error {
	executor, err := c.getExecutor(ctx)
	if err != nil {
		return err
	}
	cmd := []string{
		"wekaauthcli", "cluster", "drive", "remove", driveUuid, "-f",
	}
	_, stderr, err := executor.ExecNamed(ctx, "RemoveDrive", cmd)
	// handle error: The given drive "3b265a18-3e1a-45ab-abe3-a7729497cb1a" does not exist.
	notExistErr := fmt.Sprintf("The given drive %q does not exist", driveUuid)
	if err != nil && strings.Contains(stderr.String(), notExistErr) {
		return nil
	}
	if err != nil {
		err = errors.Wrapf(err, "Failed to remove drive %s: %s", driveUuid, stderr.String())
		return err
	}
	return nil
}

func (c *CliWekaService) RemoveContainer(ctx context.Context, containerId int, noUnimprint bool) error {
	executor, err := c.getExecutor(ctx)
	if err != nil {
		return err
	}
	cmd := []string{
		"wekaauthcli", "cluster", "container", "remove", strconv.Itoa(containerId),
	}

	if noUnimprint {
		cmd = append(cmd, "--no-unimprint")
	}

	_, stderr, err := executor.ExecNamed(ctx, "RemoveContainer", cmd)
	if err != nil {
		// error: Host HostId<15> not found\n\x00
		if strings.Contains(stderr.String(), fmt.Sprintf("Host HostId<%d> not found", containerId)) {
			return nil
		}
		err = errors.Wrapf(err, "Failed to remove container %d: %s", containerId, stderr.String())
		return err
	}
	return nil
}

func (c *CliWekaService) ListContainerDrives(ctx context.Context, containerId int) ([]weka.Drive, error) {
	cmd := []string{
		"wekaauthcli", "cluster", "drive", "--container", strconv.Itoa(containerId), "--json",
	}

	drives := []weka.Drive{}
	err := c.RunJsonCmd(ctx, cmd, "ListContainerDrives", &drives)
	if err != nil {
		return nil, err
	}

	// TODO: remove
	// temp: trim spaces from drive serial numbers
	for i := range drives {
		drives[i].SerialNumber = strings.TrimSpace(drives[i].SerialNumber)
	}

	return drives, nil
}

// ClusterDrive is the part of a `weka cluster drive --json` entry that ties a drive's size to its
// owner. The legacy CLI names the owner "host_id": "HostId<13>", wekactl a plain "container": 13, and a
// drive attached to no container has neither. Container is a pointer because 0 is a valid id.
type ClusterDrive struct {
	SizeBytes int64  `json:"size_bytes"`
	Container *int   `json:"container"`
	HostId    string `json:"host_id"`
}

// OwnerContainerId returns the weka container the drive is attached to, and false when it has none.
func (d ClusterDrive) OwnerContainerId() (id int, attached bool, err error) {
	if d.Container != nil {
		return *d.Container, true, nil
	}
	if d.HostId == "" {
		return 0, false, nil
	}
	id, err = domain.HostIdToContainerId(d.HostId)
	return id, err == nil, err
}

// ListClusterDrives lists every drive of the cluster in one call.
func (c *CliWekaService) ListClusterDrives(ctx context.Context) ([]ClusterDrive, error) {
	var drives []ClusterDrive
	err := c.RunJsonCmd(ctx, []string{"wekaauthcli", "cluster", "drive", "--json"}, "ListClusterDrives", &drives)
	return drives, err
}

func (c *CliWekaService) GetClusterDrive(ctx context.Context, driveUuid string) (*weka.Drive, error) {
	cmd := []string{
		"wekaauthcli", "cluster", "drive", driveUuid, "--json",
	}

	var drives []weka.Drive
	err := c.RunJsonCmd(ctx, cmd, "GetClusterDrive", &drives)
	if err != nil {
		return nil, err
	}

	if len(drives) == 0 {
		return nil, &DriveNotFound{DriveUuid: driveUuid}
	}

	return &drives[0], nil
}

func (c *CliWekaService) DeactivateDrive(ctx context.Context, driveUuid string) error {
	// weka cluster drive deactivate 44ac08c1-8b5e-4b64-a900-08da0d4dcd35 -f
	executor, err := c.getExecutor(ctx)
	if err != nil {
		return err
	}

	cmd := []string{
		"wekaauthcli", "cluster", "drive", "deactivate", driveUuid, "-f",
	}
	_, stderr, err := executor.ExecNamed(ctx, "DeactivateDrive", cmd)
	if err != nil {
		err = errors.Wrapf(err, "Failed to deactivate drive %s: %s", driveUuid, stderr.String())
		return err
	}
	return nil
}

func (c *CliWekaService) ListLocalContainers(ctx context.Context) ([]WekaLocalContainer, error) {
	cmd := []string{
		"weka", "local", "ps", "--json",
	}

	var containers []WekaLocalContainer
	err := c.RunJsonCmd(ctx, cmd, "WekaLocalPs", &containers)
	if err != nil {
		return nil, err
	}
	return containers, nil
}

func (c *CliWekaService) GetS3Cluster(ctx context.Context, featureFlags *domain.FeatureFlags) (*S3Cluster, error) {
	// weka s3 cluster --json
	cmd := []string{
		"wekaauthcli", "s3", "cluster", "--json",
	}

	// Guessing the generation would silently pick the wrong port encoding, so require the flags.
	if featureFlags == nil {
		return nil, errors.New("feature flags are required to parse the S3 cluster payload")
	}

	if featureFlags.WekactlAsDefault {
		var s3Cluster s3ClusterWekactl
		err := c.RunJsonCmd(ctx, cmd, "GetS3Cluster", &s3Cluster)
		if err != nil {
			return nil, err
		}
		return s3Cluster.normalize(), nil
	}

	var s3Cluster S3Cluster
	err := c.RunJsonCmd(ctx, cmd, "GetS3Cluster", &s3Cluster)
	if err != nil {
		return nil, err
	}
	return &s3Cluster, nil
}

func (c *CliWekaService) GetUpgradePhase(ctx context.Context) (string, error) {
	var payload json.RawMessage
	if err := c.RunJsonCmd(ctx, []string{"wekaauthcli", "status", "--json"}, "GetUpgradePhase", &payload); err != nil {
		return "", err
	}
	return parseUpgradePhase(payload)
}

// UpgradePhaseOpen reports whether phase, as GetUpgradePhase returns it, is the upgrade phase named
// by keyword ("drive", "compute", "frontend", "dataserv").
func UpgradePhaseOpen(phase, keyword string) bool {
	return strings.Contains(strings.ReplaceAll(strings.ToLower(phase), "_", ""), keyword)
}

// The payload shape tells which CLI answered: feature flags follow LastAppliedImage, which lags the image exec runs in.
func parseUpgradePhase(payload []byte) (string, error) {
	var status struct {
		Upgrade *struct {
			Phase string `json:"phase"`
		} `json:"upgrade"`
		UpgradeInfo *struct {
			Phase string `json:"upgrade_phase"`
		} `json:"upgrade_info"`
	}
	if err := json.Unmarshal(payload, &status); err != nil {
		return "", errors.Wrap(err, "parse upgrade phase")
	}
	switch {
	case status.Upgrade != nil:
		return status.Upgrade.Phase, nil
	case status.UpgradeInfo != nil:
		return status.UpgradeInfo.Phase, nil
	}
	return "", errors.New("weka status has neither 'upgrade' nor 'upgrade_info' object")
}

// DataservPreparedForUpgrade reports whether the data-services tasks WEKA aborts for an upgrade have all ended.
// It stays false when no upgrade phase was opened. WEKA has the call since 4.3.2, like DataservPhase.
func (c *CliWekaService) DataservPreparedForUpgrade(ctx context.Context) (prepared bool, reason string, err error) {
	var resp struct {
		Prepared bool   `json:"prepared"`
		Reason   string `json:"reason"`
	}

	cmd := []string{"wekaauthcli", "debug", "jrpc", "has_dataserv_finished_preparing_for_upgrade"}
	if err := c.RunJsonCmd(ctx, cmd, "DataservPreparedForUpgrade", &resp); err != nil {
		return false, "", err
	}
	return resp.Prepared, resp.Reason, nil
}

func (c *CliWekaService) ListClusterContainers(ctx context.Context) ([]WekaClusterContainer, error) {
	var containers []WekaClusterContainer
	err := c.RunJsonCmd(ctx, []string{"wekaauthcli", "cluster", "container", "--json"}, "ListClusterContainers", &containers)
	return containers, err
}

func (c *CliWekaService) GetWekaContainer(ctx context.Context, containerId int) (*WekaClusterContainer, error) {
	cmd := []string{
		"wekaauthcli", "cluster", "container", strconv.Itoa(containerId), "--json",
	}

	var containers []WekaClusterContainer
	err := c.RunJsonCmd(ctx, cmd, "GetWekaContainer", &containers)
	if err != nil {
		return nil, err
	}

	if len(containers) == 0 {
		return nil, &WekaContainerNotFound{ContainerId: containerId}
	}

	return &containers[0], nil
}

// GetCapacity returns information about the total provisioned capacity for all filesystems
func (c *CliWekaService) GetCapacity(ctx context.Context) (WekaCapacityInfo, error) {
	ctx, logger := instrumentation.CreateLogSpan(ctx, "GetCapacity")
	defer logger.End()

	// Not `weka fs --json`: the 6.x CLI drops is_ready/total_budget/ssd_budget and turns group_id
	// into a number, while the backend RPC keeps the same fields and types on 4.x, 5.x and 6.x.
	var byId map[string]WekaFilesystem
	err := c.RunJsonCmd(ctx, []string{
		"weka", "debug", "jrpc", "filesystems_list",
	}, "GetFilesystems", &byId)
	if err != nil {
		logger.SetError(err, "Failed to get filesystems")
		return WekaCapacityInfo{}, err
	}

	return capacityFromFilesystems(slices.Collect(maps.Values(byId))), nil
}

func capacityFromFilesystems(filesystems []WekaFilesystem) WekaCapacityInfo {
	capacity := WekaCapacityInfo{
		Filesystems: filesystems,
	}

	// Count OBS buckets
	var obsCount, activeObsCount int64

	// Calculate total capacity information
	for fsIdx := range filesystems {
		fs := &filesystems[fsIdx]
		// Skip filesystems that are not ready
		if !fs.IsReady {
			continue
		}

		// Total capacity calculations
		capacity.TotalProvisionedCapacity += fs.TotalBudget
		capacity.TotalUsedCapacity += fs.UsedTotal

		// SSD capacity calculations
		capacity.TotalAvailableSSDCapacity += fs.AvailableSsd
		capacity.TotalProvisionedSSDCapacity += fs.SsdBudget
		capacity.TotalUsedSSDCapacity += fs.UsedSsd

		// Check if this filesystem has Object Store buckets
		if len(fs.ObsBuckets) > 0 {
			capacity.HasTieredFilesystems = true

			// Count the total number of buckets and active buckets
			obsCount += int64(len(fs.ObsBuckets))

			// Count active buckets (with status "UP")
			for bucketIdx := range fs.ObsBuckets {
				if fs.ObsBuckets[bucketIdx].Status == "UP" {
					activeObsCount++
				}
			}
		}
	}

	// Set OBS metrics
	capacity.ObsBucketCount = obsCount
	capacity.ActiveObsBucketCount = activeObsCount
	capacity.TotalObsCapacity = capacity.TotalProvisionedCapacity - capacity.TotalProvisionedSSDCapacity

	// Calculate available capacity
	capacity.TotalAvailableCapacity = capacity.TotalProvisionedCapacity - capacity.TotalUsedCapacity

	return capacity
}

func (c *CliWekaService) ListOverridesByKey(ctx context.Context, key string) ([]WekaOverride, error) {
	var all []WekaOverride
	err := c.RunJsonCmd(ctx, []string{
		"weka", "debug", "override", "list", "-F", "key=" + key, "-J",
	}, "ListOverridesByKey", &all)
	if err != nil {
		return nil, err
	}
	// Guard against CLI filter returning unexpected results.
	var out []WekaOverride
	for _, o := range all {
		if o.Key != key {
			continue
		}
		o.Value = unquoteOverrideValue(o.Value)
		out = append(out, o)
	}
	return out, nil
}

// unquoteOverrideValue strips the JSON quoting the CLI puts around string override values
// ("\"/a/b\"") so callers can compare against the value they would add. configureWekaHome writes
// this key through a shell with literal quotes while AddOverride writes it bare, so both shapes
// reach here; a value that is not quoted is returned unchanged.
func unquoteOverrideValue(value string) string {
	if unquoted, err := strconv.Unquote(value); err == nil {
		return unquoted
	}
	return value
}

// parseOverrideID extracts the numeric id the CLI's --id flag expects from the
// "ManualOverrideId<N>" form the list command reports, rejecting any other shape.
func parseOverrideID(overrideID string) (string, error) {
	id, hadPrefix := strings.CutPrefix(overrideID, "ManualOverrideId<")
	id, hadSuffix := strings.CutSuffix(id, ">")
	if hadPrefix != hadSuffix {
		return "", fmt.Errorf("override id %q is not in a recognised form", overrideID)
	}
	if _, err := strconv.Atoi(id); err != nil {
		return "", fmt.Errorf("override id %q is not in a recognised form", overrideID)
	}
	return id, nil
}

func (c *CliWekaService) RemoveOverride(ctx context.Context, overrideID string) error {
	ctx, logger := instrumentation.CreateLogSpan(ctx, "RemoveOverride")
	defer logger.End()

	id, err := parseOverrideID(overrideID)
	if err != nil {
		return err
	}
	executor, err := c.getExecutor(ctx)
	if err != nil {
		return err
	}
	_, stderr, err := executor.ExecNamed(ctx, "RemoveOverride", []string{"weka", "debug", "override", "remove", "--id", id})
	if err != nil {
		return errors.Wrapf(err, "failed to remove override %s: %s", overrideID, stderr.String())
	}
	return nil
}

func (c *CliWekaService) AddOverride(ctx context.Context, key, value, comment string, force bool) error {
	ctx, logger := instrumentation.CreateLogSpan(ctx, "AddOverride")
	defer logger.End()

	executor, err := c.getExecutor(ctx)
	if err != nil {
		return err
	}
	cmd := []string{"weka", "debug", "override", "add", "--key", key}
	if value != "" {
		cmd = append(cmd, "--value", value)
	}
	if comment != "" {
		cmd = append(cmd, "--comment", comment)
	}
	if force {
		cmd = append(cmd, "--force")
	}
	_, stderr, err := executor.ExecNamed(ctx, "AddOverride", cmd)
	if err != nil {
		return errors.Wrapf(err, "failed to add override %s=%s: %s", key, value, stderr.String())
	}
	return nil
}
