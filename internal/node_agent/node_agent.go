package node_agent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-logr/logr"
	"github.com/google/uuid"
	"github.com/pkg/errors"
	"github.com/rs/zerolog/hlog"
	"github.com/weka/go-weka-observability/instrumentation"
	obslogger "github.com/weka/go-weka-observability/logger"
	weka "github.com/weka/weka-operator/pkg/weka-k8s-api/api/v1alpha1"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"golang.org/x/sync/singleflight"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"

	"github.com/weka/weka-operator/internal/config"
	"github.com/weka/weka-operator/internal/pkg/domain"
	"github.com/weka/weka-operator/internal/services"
	"github.com/weka/weka-operator/internal/services/kubernetes"
	metrics2 "github.com/weka/weka-operator/pkg/metrics"
	"github.com/weka/weka-operator/pkg/util"
)

type NodeAgent struct {
	logger         logr.Logger
	containersData containersData
	token          string
	lastTokenPull  time.Time
	jsonrpcService *WekaJSONRPCService
	// bootID is the node's boot id, read once: it cannot change while this process lives.
	bootID string

	// metricsCache caches the /metrics response to avoid redundant JRPC calls
	metricsCacheMu    sync.Mutex
	metricsCachedBody []byte
	metricsCachedAt   time.Time
	metricsCacheTTL   time.Duration
	metricsFlight     singleflight.Group
}

type ContainerInfo struct {
	labels                       map[string]string
	wekaContainerName            string
	cpuInfo                      map[string]LocalCpuUtilization // {"NodeId<41>":{"value":43.8610153151695101,"err":null}}
	cpuInfoLastPoll              time.Time
	containerSnap                atomic.Pointer[stateSnapshot]
	containerName                string
	containerId                  string
	mode                         string
	scrapeTargets                []ScrapeTarget
	scrappedData                 map[ScrapeTarget][]byte
	statsResponse                []WekaStat
	statsResponseLastPoll        time.Time
	pendingIOsFromProcfs         int
	pendingIOsFromProcfsLastPoll time.Time
	podStatus                    string
	podStatusStartTime           time.Time
	featureFlags                 *domain.FeatureFlags // feature flags
}

// stateSnapshot is a container state and when it was pulled. It is replaced as a whole, so a reader that loads it
// once sees counts and timestamp that belong together even while a refresh runs concurrently.
type stateSnapshot struct {
	state    LocalConfigStateResponse
	pulledAt time.Time
}

func (i *ContainerInfo) storeState(state *LocalConfigStateResponse, pulledAt time.Time) {
	i.containerSnap.Store(&stateSnapshot{state: *state, pulledAt: pulledAt})
}

func (i *ContainerInfo) snapshot() *stateSnapshot {
	if s := i.containerSnap.Load(); s != nil {
		return s
	}
	return &stateSnapshot{}
}

func (i *ContainerInfo) getMaxCpu() float64 {
	var maxCpu float64
	for _, cpuLoad := range i.cpuInfo {
		if cpuLoad.Value != nil && *cpuLoad.Value > maxCpu {
			maxCpu = *cpuLoad.Value
		}
	}
	return maxCpu
}

type containersData struct {
	lock sync.RWMutex
	data map[string]*ContainerInfo
}

type ScrapeTarget struct {
	Port int    `json:"port"`
	Path string `json:"path"`
	// defaults to localhost if not specified
	Endpoint string `json:"endpoint,omitempty"`
	AppName  string `json:"app_name"`
}

type RegisterContainerPayload struct {
	ContainerName      string               `json:"container_name"`
	ContainerId        string               `json:"container_id"`
	WekaContainerName  string               `json:"weka_container_name"`
	Labels             map[string]string    `json:"labels"`
	Mode               string               `json:"mode"`
	ScrapeTargets      []ScrapeTarget       `json:"scrape_targets"`
	PodStatus          string               `json:"pod_status"`
	PodStatusStartTime time.Time            `json:"pod_status_start_time"`
	FeatureFlags       *domain.FeatureFlags `json:"feature_flags,omitempty"` // feature flags
}

type ProcessSummary struct {
	Up    int `json:"up"`
	Total int `json:"total"`
}

type WekaDrive struct {
	DiskId       string `json:"disk_id"` // "DiskId<1>",
	Uid          string `json:"uid"`
	SerialNumber string `json:"serial_number"`
	DevUuid      string `json:"dev_uuid"`
	Status       string `json:"status"`
	IsFailed     bool   `json:"isFailed"`
	Name         string `json:"name"`
}

type LocalConfigStateResponse struct {
	HasLease           *bool `json:"has_lease"`
	FilesystemsSummary []struct {
		FilesystemId string `json:"filesystem_id"` // FSId<0>
		Name         string `json:"name"`          // .config_fs
	} `json:"filesystems_summary"`
	DisksSummary     []WekaDrive `json:"disks_summary"`
	HostName         string      `json:"host_name"`
	HostId           string      `json:"host_id"`
	ProcessesSummary struct {
		Drive      ProcessSummary `json:"drive"`
		Dataserv   ProcessSummary `json:"dataserv"`
		Management ProcessSummary `json:"management"`
		Compute    ProcessSummary `json:"compute"`
		Total      ProcessSummary `json:"total"`
		Frontend   ProcessSummary `json:"frontend"`
	} `json:"processes_summary"`
}

func NewNodeAgent(logger logr.Logger) *NodeAgent {
	return &NodeAgent{
		logger: logger,
		bootID: readBootID(logger),
		containersData: containersData{
			lock: sync.RWMutex{},
			data: make(map[string]*ContainerInfo),
		},
		jsonrpcService:  NewWekaJSONRPCService(),
		metricsCacheTTL: 15 * time.Second,
	}
}

// getPendingIOsFromProcfs reads the /proc/wekafs/<wekaContainerName>/queue file
// and counts IO operations with an age greater than 1 minute.
// The wekaContainerName is expected to be the directory name in /proc/wekafs/
func getPendingIOsFromProcfs(ctx context.Context, wekaContainerName string) (int, error) {
	_, logger := instrumentation.CreateLogSpan(ctx, "getPendingIOsFromProcfs", "wekaContainerName", wekaContainerName)
	defer logger.End()

	filePath := fmt.Sprintf("/proc/wekafs/%s/queue", wekaContainerName)
	file, err := os.Open(filePath)
	if err != nil {
		if os.IsNotExist(err) {
			logger.V(1).Info("Procfs queue file not found, assuming 0 pending IOs.", "path", filePath)
			return 0, nil // File not existing could mean client is not active or no IOs, treat as 0.
		}
		return 0, errors.Wrapf(err, "failed to open procfs queue file %s", filePath)
	}
	defer file.Close() //nolint:errcheck // error return value intentionally not checked

	scanner := bufio.NewScanner(file)
	pendingIOsCount := 0
	inDataSection := false

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())

		if !inDataSection {
			// Header line starts with '#' and contains specific keywords
			if strings.HasPrefix(line, "#") && strings.Contains(line, "FE") && strings.Contains(line, "opcode") && strings.Contains(line, "age") {
				inDataSection = true
			}
			continue // Skip lines until the data section header is found
		}

		// Lines indicating end of data section or summary lines
		if line == "" || strings.HasPrefix(line, "total:") || strings.HasPrefix(line, "Gateway is aware") || strings.HasPrefix(line, "Container ") {
			break // Stop parsing if we are past the IO data lines
		}

		fields := strings.Fields(line)
		// Age and unit are expected to be the last two fields.
		if len(fields) < 2 {
			logger.V(2).Info("Skipping short/malformed line in procfs queue file", "line", line)
			continue
		}

		ageStr := fields[len(fields)-2]
		unitStr := fields[len(fields)-1]

		if unitStr != "ms" {
			// This might be a line that is not an IO entry, or a malformed entry.
			logger.V(2).Info("Unexpected age unit or not an IO data line in procfs queue file", "unit", unitStr, "line", line)
			continue
		}

		ageMs, errConv := strconv.ParseInt(ageStr, 10, 64)
		if errConv != nil {
			logger.V(1).Info("Failed to parse age in procfs queue file", "age", ageStr, "line", line, "error", errConv)
			continue
		}

		if ageMs > 60000 { // 1 minute = 60,000 milliseconds
			pendingIOsCount++
		}
	}

	if errScan := scanner.Err(); errScan != nil {
		return 0, errors.Wrapf(errScan, "error scanning procfs queue file %s", filePath)
	}

	logger.V(1).Info("Successfully parsed procfs queue file", "path", filePath, "pendingIOsCount", pendingIOsCount)
	return pendingIOsCount, nil
}

func (a *NodeAgent) PanicRecovery(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		defer func() {
			if err := recover(); err != nil {
				http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
				e := fmt.Errorf("panic: %v", err)
				a.logger.Error(e, string(debug.Stack()))
			}
		}()
		next.ServeHTTP(w, req)
	})
}

func (a *NodeAgent) LoggingMiddleware(next http.Handler) http.Handler {
	return hlog.AccessHandler(func(r *http.Request, status, size int, duration time.Duration) {
		name := fmt.Sprintf("%s %s", r.Method, r.URL.Path)
		logger := obslogger.LogrFromContextOrDefault(r.Context()).WithName(name)

		logger.V(0).Info("", "status", status, "size", size, "duration", duration)
	})(next)
}

func (a *NodeAgent) LoggerInjectionMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Create logger context and inject it into the request
		ctx := obslogger.ContextWithLogr(r.Context(), a.logger)

		ctx, spanLogger := instrumentation.CreateLogSpan(ctx, "http", "method", r.Method, "path", r.URL.Path, "node", config.Config.MetricsServerEnv.NodeName)
		defer spanLogger.End()

		// Put the enhanced logger context into the request for use in handlers
		r = r.WithContext(ctx)

		// Continue with the next handler
		next.ServeHTTP(w, r)
	})
}

func (a *NodeAgent) ConfigureHttpServer(ctx context.Context) (*http.Server, error) {
	mux := http.NewServeMux()
	mux.HandleFunc("/metrics", a.metricsHandler)
	mux.HandleFunc("/getContainerInfo", a.getContainerInfo)
	mux.HandleFunc("/getActiveMounts", a.getActiveMounts)
	mux.HandleFunc("/register", a.registerHandler)
	mux.HandleFunc("/deregister", a.deregisterHandler)
	mux.HandleFunc("/findDrives", a.findDrivesHandler)
	mux.HandleFunc("/jsonrpc", a.jsonrpcHandler)

	// IMPORTANT: Add OpenTelemetry HTTP middleware FIRST to extract trace context from incoming requests
	// This must be the outermost wrapper to ensure trace context is available to all inner middleware
	otelMux := otelhttp.NewHandler(mux, "node-agent-server")

	// Then add custom middleware inside the OpenTelemetry wrapper
	// LoggerInjectionMiddleware must run before LoggingMiddleware to ensure logger is in context
	wrappedMux := a.PanicRecovery(a.LoggerInjectionMiddleware(a.LoggingMiddleware(otelMux)))

	bindTo := config.Config.BindAddress.NodeAgent
	a.logger.Info("Server is binding to " + bindTo)

	httpServer := &http.Server{
		Addr:    bindTo,
		Handler: wrappedMux,
	}
	return httpServer, nil
}

func (a *NodeAgent) Run(ctx context.Context, server *http.Server) error {
	if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		return err
	}
	return nil
}

// Shutdown gracefully shuts down the node agent and cleans up resources
func (a *NodeAgent) Shutdown() {
	a.jsonrpcService.Close()
}

// RemoveContainer removes a container from tracking and cleans up its HTTP client
func (a *NodeAgent) RemoveContainer(containerId string) {
	a.containersData.lock.Lock()
	defer a.containersData.lock.Unlock()

	delete(a.containersData.data, containerId)
	a.jsonrpcService.RemoveContainer(containerId)
}

func (a *NodeAgent) metricsHandler(writer http.ResponseWriter, request *http.Request) {
	_, logger := instrumentation.CreateLogSpan(request.Context(), "metrics.handler")
	defer logger.End()

	body, err := a.getOrRefreshMetrics(request.Context())
	if err != nil {
		logger.Error(err, "Failed to generate metrics")
		http.Error(writer, "metrics generation failed", http.StatusInternalServerError)
		return
	}

	writer.Header().Set("Content-Type", "text/plain")
	writer.WriteHeader(http.StatusOK)
	_, _ = writer.Write(body) //nolint:errcheck // error return value intentionally not checked
}

// getOrRefreshMetrics returns a cached metrics response if fresh, otherwise regenerates it.
// Concurrent requests are coalesced via singleflight so only one generation runs at a time.
func (a *NodeAgent) getOrRefreshMetrics(ctx context.Context) ([]byte, error) {
	a.metricsCacheMu.Lock()
	if a.metricsCachedBody != nil && time.Since(a.metricsCachedAt) < a.metricsCacheTTL {
		body := a.metricsCachedBody
		a.metricsCacheMu.Unlock()
		return body, nil
	}
	a.metricsCacheMu.Unlock()

	v, err, _ := a.metricsFlight.Do("metrics", func() (interface{}, error) {
		body, err := a.generateMetricsResponse(ctx)
		if err == nil {
			a.metricsCacheMu.Lock()
			a.metricsCachedBody = body
			a.metricsCachedAt = time.Now()
			a.metricsCacheMu.Unlock()
		}
		return body, err
	})
	if err != nil {
		return nil, err
	}
	return v.([]byte), nil //nolint:errcheck // error return value intentionally not checked
}

func (a *NodeAgent) generateMetricsResponse(ctx context.Context) ([]byte, error) {
	ctx, spanLogger := instrumentation.CreateLogSpan(ctx, "metrics.generate")
	defer spanLogger.End()

	// Create a span for the metrics collection phase
	collectCtx, collectLogger := instrumentation.CreateLogSpan(ctx, "metrics.collect_container_data")

	a.containersData.lock.RLock()
	wg := sync.WaitGroup{}
	wg.Add(len(a.containersData.data))

	collectLogger.Info("Starting metrics collection for containers", "container_count", len(a.containersData.data))

	for _, container := range a.containersData.data {
		go func(container *ContainerInfo) {
			defer wg.Done()
			deadlineCtx, cancel := context.WithDeadline(collectCtx, time.Now().Add(5*time.Second))
			defer cancel()
			err := a.fetchAndPopulateMetrics(deadlineCtx, container)
			if err != nil {
				collectLogger.Error(err, "Failed to fetch and populate metrics", "container_name", container.containerName)
			}
		}(container)
	}
	a.containersData.lock.RUnlock()
	wg.Wait()
	collectLogger.End()

	// Create a span for the metrics processing/response generation phase
	_, processLogger := instrumentation.CreateLogSpan(ctx, "metrics.process_response")
	defer processLogger.End()

	promResponse := metrics2.NewPromResponse()

	a.containersData.lock.RLock()
	defer a.containersData.lock.RUnlock()

	processLogger.Info("Processing metrics response", "container_count", len(a.containersData.data))

	for _, container := range a.containersData.data {
		defaultLabels := make(map[string]string)
		for key, value := range container.labels {
			label := metrics2.NormalizeLabelName(key)
			defaultLabels[label] = value
		}

		// Add node_name to all metrics
		if config.Config.MetricsServerEnv.NodeName != "" {
			defaultLabels["node_name"] = config.Config.MetricsServerEnv.NodeName
		}

		containerLabels := util.MergeMaps(defaultLabels,
			metrics2.TagMap{
				"container_name": container.containerName,
				"mode":           container.mode,
			})
		if container.mode == weka.WekaContainerModeClient {
			containerLabels["weka_io_cluster_name"] = defaultLabels["weka_io_target_cluster_name"]
		}

		if cluster_name, ok := defaultLabels["weka_io_cluster_name"]; ok {
			containerLabels["cluster_name"] = cluster_name
		}

		for _, target := range container.scrapeTargets {
			if container.scrappedData == nil {
				continue
			}
			data, ok := container.scrappedData[target]
			if !ok {
				continue
			}

			data, err := TransformMetrics(data, containerLabels, target.AppName+"_")
			if err != nil {
				processLogger.Error(err, "Failed to transform metrics", "container_name", container.containerName)
				continue
			}
			promResponse.AddBytes(data)
		}

		switch container.mode {
		case weka.WekaContainerModeEnvoy, weka.WekaContainerModeForwarder: // nothing todo, scrapeTargets is common
		default:
			snap := container.snapshot()
			if snap.pulledAt.Add(5 * time.Minute).Before(time.Now()) {
				continue
			}
			promResponse.AddMetric(metrics2.PromMetric{
				Metric: "weka_processes_count",
				Help:   "Weka processes counter by state up/down",
			},
				[]metrics2.TaggedValue{
					{
						Tags:      util.MergeMaps(containerLabels, metrics2.TagMap{"status": "up"}),
						Value:     float64(snap.state.ProcessesSummary.Total.Up),
						Timestamp: snap.pulledAt,
					},
					{
						Tags:      util.MergeMaps(containerLabels, metrics2.TagMap{"status": "down"}),
						Value:     float64(snap.state.ProcessesSummary.Total.Total - snap.state.ProcessesSummary.Total.Up),
						Timestamp: snap.pulledAt,
					},
				},
			)

			for nodeIdStr, cpuLoad := range container.cpuInfo {
				processId, err := domain.NodeIdToProcessId(nodeIdStr)
				if err != nil {
					processLogger.Error(err, "Failed to convert node id to process id", "node_id", nodeIdStr)
					continue
				}
				processIdStr := fmt.Sprintf("%d", processId)

				value := 0.0
				if cpuLoad.Err != nil && *cpuLoad.Err != "" {
					processLogger.Error(errors.New(*cpuLoad.Err), "Failed to fetch cpu utilization", "node_id", nodeIdStr)
					continue
				} else if cpuLoad.Value != nil {
					value = *cpuLoad.Value
				}

				promResponse.AddMetric(metrics2.PromMetric{
					Metric: "weka_cpu_utilization_percent",
					Help:   "Weka container CPU utilization",
				}, []metrics2.TaggedValue{
					{
						Tags:      util.MergeMaps(containerLabels, metrics2.TagMap{"process_id": processIdStr}),
						Value:     value,
						Timestamp: container.cpuInfoLastPoll,
					},
				})
			}

			for _, disk := range snap.state.DisksSummary {
				if !slices.Contains([]string{services.DriveStatusActive, services.DriveStatusPhasingIn}, disk.Status) || disk.IsFailed {
					promResponse.AddMetric(metrics2.PromMetric{
						Metric: "weka_inactive_drives",
						Help:   "Weka processes",
					},
						[]metrics2.TaggedValue{
							{
								Tags: util.MergeMaps(containerLabels, metrics2.TagMap{
									"status":    disk.Status,
									"serial":    disk.SerialNumber,
									"weka_uid":  disk.Uid,
									"is_failed": strconv.FormatBool(disk.IsFailed),
								}),
								Value:     1,
								Timestamp: snap.pulledAt,
							},
						},
					)
				}
			}
		}
		// Process local stats-based metrics
		a.addLocalNodeStats(ctx, promResponse, container, containerLabels)
	}

	return []byte(promResponse.String()), nil
}

func (a *NodeAgent) getCurrentToken() string {
	// if token is older than 1 minutes, read again
	if a.lastTokenPull.Add(1 * time.Minute).Before(time.Now()) {
		token, err := os.ReadFile("/var/run/secrets/kubernetes.io/token/token")
		if err != nil {
			a.logger.Error(err, "Failed to read token")
			os.Exit(1)
		}
		a.token = string(token)
		a.lastTokenPull = time.Now()
	}
	return a.token
}

func (a *NodeAgent) registerHandler(w http.ResponseWriter, r *http.Request) {
	//TODO: Add secret-based token auth, i.e secret created by operator and shared with node agent
	_, logger := instrumentation.CreateLogSpan(r.Context(), "register.container")
	defer logger.End()

	if a.validateAuth(w, r, logger) {
		return
	}

	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var payload RegisterContainerPayload
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		http.Error(w, "Invalid JSON payload", http.StatusBadRequest)
		return
	}

	// Add payload information to the span for better observability
	logger.SetValues(
		"container_name", payload.ContainerName,
		"container_id", payload.ContainerId,
		"weka_container_name", payload.WekaContainerName,
		"mode", payload.Mode,
		"pod_status", payload.PodStatus,
	)

	a.containersData.lock.Lock()
	defer a.containersData.lock.Unlock()

	existingContainer, exists := a.containersData.data[payload.ContainerId]
	podStatusStartTime := payload.PodStatusStartTime
	if exists && existingContainer.podStatus != payload.PodStatus {
		logger.Info("Pod status changed",
			"container_id", payload.ContainerId,
			"old_status", existingContainer.podStatus,
			"new_status", payload.PodStatus,
			"status_start_time", podStatusStartTime)
	}

	a.containersData.data[payload.ContainerId] = &ContainerInfo{
		labels:             payload.Labels,
		wekaContainerName:  payload.WekaContainerName,
		containerName:      payload.ContainerName,
		containerId:        payload.ContainerId,
		mode:               payload.Mode,
		podStatus:          payload.PodStatus,
		podStatusStartTime: podStatusStartTime,
		featureFlags:       payload.FeatureFlags,
		//scrapeTargets:     payload.ScrapeTargets,
	}

	logger.Info("Container registered", "container_name", payload.ContainerName, "container_id", payload.ContainerId)

	response := map[string]string{"message": "Container registered successfully"}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(response) //nolint:errcheck // error return value intentionally not checked
}

type DeregisterContainerPayload struct {
	ContainerId string `json:"container_id"`
}

func (a *NodeAgent) deregisterHandler(w http.ResponseWriter, r *http.Request) {
	_, logger := instrumentation.CreateLogSpan(r.Context(), "deregister.container")
	defer logger.End()

	if a.validateAuth(w, r, logger) {
		return
	}

	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var payload DeregisterContainerPayload
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		http.Error(w, "Invalid JSON payload", http.StatusBadRequest)
		return
	}

	// Add payload information to the span for better observability
	logger.SetValues("container_id", payload.ContainerId)

	a.RemoveContainer(payload.ContainerId)

	logger.Info("Container deregistered", "container_id", payload.ContainerId)

	response := map[string]string{"message": "Container deregistered successfully"}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(response) //nolint:errcheck // error return value intentionally not checked
}

// JSONRPCProxyPayload represents a generic JSONRPC call to be proxied to a container
type JSONRPCProxyPayload struct {
	ContainerId string         `json:"container_id"`
	Method      string         `json:"method"`
	Params      map[string]any `json:"params"`
	// WekaContainerName lets the call reach a container that has not registered with the node-agent.
	WekaContainerName string `json:"weka_container_name,omitempty"`
	// TimeoutSeconds replaces the default container call timeout for methods that run longer.
	TimeoutSeconds int `json:"timeout_seconds,omitempty"`
}

// jsonrpcHandler is a generic JSONRPC proxy that forwards calls to container Unix sockets
func (a *NodeAgent) jsonrpcHandler(w http.ResponseWriter, r *http.Request) {
	ctx, logger := instrumentation.CreateLogSpan(r.Context(), "jsonrpc_proxy")
	defer logger.End()

	if a.validateAuth(w, r, logger) {
		return
	}

	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var payload JSONRPCProxyPayload
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		http.Error(w, "Invalid JSON payload", http.StatusBadRequest)
		return
	}

	// Add payload information to the span for better observability
	logger.SetValues(
		"container_id", payload.ContainerId,
		"method", payload.Method,
	)

	// Get the container info
	a.containersData.lock.RLock()
	container, exists := a.containersData.data[payload.ContainerId]
	a.containersData.lock.RUnlock()

	if !exists {
		if payload.WekaContainerName == "" {
			logger.Error(errors.New("container not found"), "Container not registered")
			http.Error(w, "Container not registered", http.StatusNotFound)
			return
		}
		// Both values are formatted into socket and symlink paths.
		if uuid.Validate(payload.ContainerId) != nil || payload.WekaContainerName != filepath.Base(payload.WekaContainerName) || payload.WekaContainerName == ".." || payload.WekaContainerName == "." {
			http.Error(w, "Invalid container_id or weka_container_name", http.StatusBadRequest)
			return
		}
		container = &ContainerInfo{containerId: payload.ContainerId, wekaContainerName: payload.WekaContainerName}
		// Unregistered containers are never deregistered, so their client must not stay cached.
		defer a.jsonrpcService.RemoveContainer(payload.ContainerId)
	}

	if payload.TimeoutSeconds > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(payload.TimeoutSeconds)*time.Second)
		defer cancel()
	}

	// Make the JSONRPC call via the WekaJSONRPCService
	var result interface{}
	if err := a.jrpcCall(ctx, container, payload.Method, payload.Params, &result); err != nil {
		logger.SetError(err, "JSONRPC call failed")
		// Callers tell weka exceptions apart by error.data.exceptionClass, so the error object goes back whole.
		var jrpcErr *JSONRPCError
		if errors.As(err, &jrpcErr) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": jrpcErr}) //nolint:errcheck // error return value intentionally not checked
			return
		}
		http.Error(w, fmt.Sprintf("JSONRPC call failed: %v", err), http.StatusInternalServerError)
		return
	}

	logger.Info("JSONRPC call succeeded", "method", payload.Method)

	response := map[string]interface{}{
		"message": "JSONRPC call succeeded",
		"result":  result,
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(response) //nolint:errcheck // error return value intentionally not checked
}

func (a *NodeAgent) validateAuth(w http.ResponseWriter, r *http.Request, logger *instrumentation.SpanLogger) bool {
	authHeader := r.Header.Get("Authorization")
	if authHeader != fmt.Sprintf("Token %s", a.getCurrentToken()) {
		logger.Errorf("Unauthorized request")
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return true
	}
	return false
}

// WekaJSONRPCService handles JSONRPC communication with Weka containers via Unix sockets
type WekaJSONRPCService struct {
	clients map[string]*http.Client // Map of containerId -> HTTP client for connection reuse
	mu      sync.RWMutex
}

// JSONRPCResponse represents a JSONRPC 2.0 response
type JSONRPCResponse struct {
	ID      interface{}     `json:"id"`
	JSONRPC string          `json:"jsonrpc"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *JSONRPCError   `json:"error,omitempty"`
}

// JSONRPCError represents a JSONRPC 2.0 error object
type JSONRPCError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *JSONRPCError) Error() string {
	if len(e.Data) == 0 {
		return fmt.Sprintf("JSONRPC error %d: %s", e.Code, e.Message)
	}
	return fmt.Sprintf("JSONRPC error %d: %s, data: %s", e.Code, e.Message, e.Data)
}

// IsException reports whether the container threw the named weka exception; data.exceptionClass lists
// the thrown class and its ancestors.
func (e *JSONRPCError) IsException(class string) bool {
	var data struct {
		ExceptionClass []string `json:"exceptionClass"`
	}
	if json.Unmarshal(e.Data, &data) != nil {
		return false
	}
	return slices.Contains(data.ExceptionClass, class)
}

// NewWekaJSONRPCService creates a new JSONRPC service
func NewWekaJSONRPCService() *WekaJSONRPCService {
	return &WekaJSONRPCService{
		clients: make(map[string]*http.Client),
	}
}

// getOrCreateClient gets or creates an HTTP client for the specified container
func (s *WekaJSONRPCService) getOrCreateClient(container *ContainerInfo) (*http.Client, error) {
	s.mu.RLock()
	if client, exists := s.clients[container.containerId]; exists {
		s.mu.RUnlock()
		return client, nil
	}
	s.mu.RUnlock()

	// Create new client
	s.mu.Lock()
	defer s.mu.Unlock()

	// Double-check after acquiring write lock
	if client, exists := s.clients[container.containerId]; exists {
		return client, nil
	}

	// All containers (including ssdproxy) now use per-container socket paths
	socketPath := fmt.Sprintf("/host-binds/shared/containers/%s/local-sockets/%s/container.sock", container.containerId, container.wekaContainerName)

	if !util.FileExists(socketPath) {
		return nil, fmt.Errorf("socket not found at path: %s", socketPath)
	}

	// create symlink for a socket within tmp
	targetSocketPath := fmt.Sprintf("/tmp/%s.sock", container.containerId)
	if !util.FileExists(targetSocketPath) {
		err := os.Symlink(socketPath, targetSocketPath)
		if err != nil {
			return nil, err
		}
	}

	// Create HTTP client with OpenTelemetry instrumentation for trace propagation
	transport := otelhttp.NewTransport(&http.Transport{
		DialContext: func(_ context.Context, _, _ string) (net.Conn, error) {
			return net.Dial("unix", targetSocketPath)
		},
	}, otelhttp.WithSpanNameFormatter(func(operation string, r *http.Request) string {
		// Extract method from request body if possible, fallback to operation
		return "weka.jsonrpc.http"
	}))

	client := &http.Client{Transport: transport}

	s.clients[container.containerId] = client
	return client, nil
}

const defaultContainerCallTimeout = 5 * time.Second

// Call makes a JSONRPC call to the specified container, bounded by ctx's deadline or defaultContainerCallTimeout.
func (s *WekaJSONRPCService) Call(ctx context.Context, container *ContainerInfo, method string, params map[string]any, data interface{}) error {
	// Create a descriptive span for the JSONRPC call
	ctx, logger := instrumentation.CreateLogSpan(ctx, "weka.jsonrpc_call",
		"jsonrpc.method", method,
		"container.name", container.containerName,
		"container.id", container.containerId,
		"container.mode", container.mode,
		"weka.container_name", container.wekaContainerName,
	)
	defer logger.End()

	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, defaultContainerCallTimeout)
		defer cancel()
	}

	client, err := s.getOrCreateClient(container)
	if err != nil {
		logger.SetError(err, "Failed to get HTTP client for container")
		return err
	}

	// Use empty params map if nil
	if params == nil {
		params = map[string]any{}
	}

	requestId := rand.Uint64()
	payload := map[string]any{
		"id":      requestId,
		"jsonrpc": "2.0",
		"method":  method,
		"params":  params,
	}

	// Marshal payload to JSON
	payloadBytes, err := json.Marshal(payload)
	if err != nil {
		logger.SetError(err, "Failed to marshal JSONRPC payload")
		return err
	}

	req, err := http.NewRequestWithContext(ctx, "POST", "http://localhost/api/v1", bytes.NewReader(payloadBytes))
	if err != nil {
		logger.SetError(err, "Failed to create HTTP request")
		return err
	}
	req.Header.Set("Content-Type", "application/json")

	// Add additional attributes to the span
	logger.SetValues(
		"http.method", "POST",
		"http.url", "http://localhost/api/v1",
		"jsonrpc.request_id", requestId,
	)

	resp, err := client.Do(req)
	if err != nil {
		logger.SetError(err, "JSONRPC HTTP request failed")
		return err
	}
	defer resp.Body.Close() //nolint:errcheck // error return value intentionally not checked

	// Log response details
	logger.SetValues("http.status_code", resp.StatusCode)

	if resp.StatusCode != http.StatusOK {
		err := errors.New("status code: " + resp.Status)
		logger.SetError(err, "JSONRPC request returned non-200 status")
		return err
	}

	// Decode the JSONRPC response envelope first
	var jrpcResp JSONRPCResponse
	if err := json.NewDecoder(resp.Body).Decode(&jrpcResp); err != nil {
		logger.SetError(err, "Failed to decode JSONRPC response")
		return err
	}

	// Check if the JSONRPC response contains an error
	if jrpcResp.Error != nil {
		logger.SetError(jrpcResp.Error, "JSONRPC call returned error")
		logger.SetValues("jsonrpc.error.code", jrpcResp.Error.Code, "jsonrpc.error.message", jrpcResp.Error.Message)
		return jrpcResp.Error
	}

	// Decode the result into the provided data structure
	if len(jrpcResp.Result) > 0 {
		if err := json.Unmarshal(jrpcResp.Result, data); err != nil {
			logger.SetError(err, "Failed to unmarshal JSONRPC result")
			return err
		}
	}

	logger.Debug("jsonrpc call succeeded")
	return nil
}

// Close closes all HTTP clients and cleans up resources
func (s *WekaJSONRPCService) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()

	// Simply clear the map - the HTTP clients will be garbage collected
	// and connections will be closed when the clients are finalized
	s.clients = make(map[string]*http.Client)
}

// RemoveContainer removes the HTTP client for a specific container (when container is deleted)
func (s *WekaJSONRPCService) RemoveContainer(containerId string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if client, exists := s.clients[containerId]; exists {
		client.CloseIdleConnections()
		delete(s.clients, containerId)
	}
}

func (a *NodeAgent) jrpcCall(ctx context.Context, container *ContainerInfo, method string, params map[string]any, data interface{}) error {
	return a.jsonrpcService.Call(ctx, container, method, params, data)
}

// createInstrumentedHTTPClient creates an HTTP client with OpenTelemetry instrumentation
// for automatic trace propagation to downstream services
func createInstrumentedHTTPClient() *http.Client {
	return &http.Client{
		Timeout:   30 * time.Second,
		Transport: otelhttp.NewTransport(http.DefaultTransport),
	}
}

type LocalCpuUtilization struct {
	Value *float64 `json:"value"`
	Err   *string  `json:"err"`
}

type WekaStat struct {
	Params struct {
		FsId  string `json:"fS,omitempty"`   // integer in string format
		Disk  string `json:"disk,omitempty"` // integer in string format
		FeIdx string `json:"feIdx,omitempty"`
	} `json:"params"`
	Stat     string `json:"stat"`
	NodeId   string `json:"nodeId"` // NodeId<25011>
	Category string `json:"category"`
	Value    string `json:"value"`
	Unit     string `json:"unit"`
}

func (a *NodeAgent) fetchAndPopulateMetrics(ctx context.Context, container *ContainerInfo) error {
	// WARNING: no lock here, while calling in parallel from multiple places

	ctx, logger := instrumentation.CreateLogSpan(ctx, "metrics.fetch_container_data", "container_name", container.containerName, "container_mode", container.mode)
	defer logger.End()

	if !weka.IsOffPathSidecarMode(container.mode) {
		var response LocalConfigStateResponse
		pulledAt := time.Now()
		err := a.jrpcCall(ctx, container, "get_local_config_summary", nil, &response)
		if err != nil {
			logger.Error(err, "Failed to fetch local config summary, proceeding with other metrics")
			// Do not return; attempt to gather other metrics.
		} else if response.HasLease == nil || *response.HasLease {
			// if no lease info = old version, if has lease field and do not have lease = stale data which we have no interest in
			container.storeState(&response, pulledAt)
		}

		var cpuResponse map[string]LocalCpuUtilization
		err = a.jrpcCall(ctx, container, "fetch_local_realtime_cpu_usage", nil, &cpuResponse)
		if err != nil {
			logger.Error(err, "Failed to fetch local realtime cpu usage, proceeding with other metrics")
			// Do not return; attempt to gather other metrics.
		} else {
			container.cpuInfo = cpuResponse
			container.cpuInfoLastPoll = time.Now()
		}

		var statsResponse []WekaStat
		err = a.jrpcCall(ctx, container, "fetch_local_stats", nil, &statsResponse)
		if err != nil {
			logger.Error(err, "Failed to fetch stats")
		} else {
			container.statsResponse = statsResponse
			container.statsResponseLastPoll = time.Now()
		}

		if container.mode == weka.WekaContainerModeClient {
			pendingIOs, errGetIOs := getPendingIOsFromProcfs(ctx, container.wekaContainerName)
			if errGetIOs != nil {
				// Log error but don't fail the whole metric population for this.
				// The metric will either be absent or stale if this fails.
				logger.Error(errGetIOs, "Failed to get pending IOs from procfs", "wekaContainerName", container.wekaContainerName)
			} else {
				container.pendingIOsFromProcfs = pendingIOs
				container.pendingIOsFromProcfsLastPoll = time.Now()
			}
		}
	}

	// Create instrumented HTTP client for scrape targets to enable trace propagation
	httpClient := createInstrumentedHTTPClient()

	for _, target := range container.scrapeTargets {
		// regular http call to localhost:port/path with trace propagation
		// parse response and add to container.scrappedData
		endpoint := target.Endpoint
		if endpoint == "" {
			endpoint = "localhost"
		}

		url := "http://" + net.JoinHostPort(endpoint, strconv.Itoa(target.Port)) + target.Path
		req, err := http.NewRequestWithContext(ctx, "GET", url, http.NoBody)
		if err != nil {
			logger.Error(err, "Failed to create request for metrics scraping", "target", target)
			continue
		}

		resp, err := httpClient.Do(req)
		if err != nil {
			logger.Error(err, "Failed to fetch metrics", "target", target)
			continue
		}
		if container.scrappedData == nil {
			container.scrappedData = make(map[ScrapeTarget][]byte)
		}
		data, err := io.ReadAll(resp.Body)
		resp.Body.Close() //nolint:errcheck // error not actionable, response already consumed
		if err != nil {
			logger.Error(err, "Failed to read response body", "target", target)
			continue
		}
		container.scrappedData[target] = data
	}

	return nil
}

type ContainerInfoResponse struct {
	ContainerMetrics weka.WekaContainerMetrics `json:"container_metrics,omitempty"`
}

type GetContainerInfoRequest struct {
	ContainerId string `json:"container_id"`
}

// FindDrivesResponse represents the response containing drive information
type FindDrivesResponse struct {
	Drives []domain.DriveInfo `json:"drives"`
	Error  string             `json:"error,omitempty"`
}

func (a *NodeAgent) getContainerInfo(w http.ResponseWriter, r *http.Request) {
	ctx, logger := instrumentation.CreateLogSpan(r.Context(), "container.get_info")
	defer logger.End()

	if a.validateAuth(w, r, logger) {
		return
	}

	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed, current method: "+r.Method, http.StatusMethodNotAllowed)
		return
	}

	// polls and returns information about specific container
	// get container id from request body
	var containerInfoRequest GetContainerInfoRequest
	if err := json.NewDecoder(r.Body).Decode(&containerInfoRequest); err != nil {
		http.Error(w, "Invalid JSON payload", http.StatusBadRequest)
		return
	}

	// Add container ID to span for better observability
	logger.SetValues("container_id", containerInfoRequest.ContainerId)

	a.containersData.lock.RLock() // TODO: Replace with syncmap
	container, ok := a.containersData.data[containerInfoRequest.ContainerId]
	a.containersData.lock.RUnlock()
	if !ok {
		http.Error(w, "container not found", http.StatusNotFound)
		return
	}

	// fetch container info
	err := a.fetchAndPopulateMetrics(ctx, container)
	if err != nil && strings.Contains(err.Error(), "socket not found") {
		http.Error(w, "container socket not found", http.StatusNotFound)
		return
	}
	if err != nil {
		logger.SetError(err, "Failed to fetch container info")
		http.Error(w, "failed to fetch container info", http.StatusInternalServerError)
		return
	}

	// prepare response
	response := ContainerInfoResponse{
		ContainerMetrics: weka.WekaContainerMetrics{},
	}
	// populate metrics
	snap := container.snapshot()
	response.ContainerMetrics.Processes = weka.EntityStatefulNum{
		Active:  weka.IntMetric(int64(snap.state.ProcessesSummary.Total.Up)),
		Created: weka.IntMetric(int64(snap.state.ProcessesSummary.Total.Total)),
	}
	response.ContainerMetrics.ProcessesPulledAt = metav1.NewTime(snap.pulledAt)
	response.ContainerMetrics.BootID = a.bootID
	if container.mode == weka.WekaContainerModeClient {
		if _, connected, total, err := readDriverInterface(driverInterfacePath, container.wekaContainerName); err == nil {
			response.ContainerMetrics.DriverFrontends = weka.EntityStatefulNum{
				Active:  weka.IntMetric(int64(connected)),
				Created: weka.IntMetric(int64(total)),
			}
		}
	}

	cpuUsage := weka.FloatMetric("")
	response.ContainerMetrics.CpuUsage = cpuUsage
	response.ContainerMetrics.CpuUsage.SetValue(container.getMaxCpu())

	totalDrives := 0
	activeDrives := 0
	failedDrives := []weka.DriveFailures{}

	//TODO: Expand prom metrics with failed disks metrics
	for _, disk := range snap.state.DisksSummary {
		totalDrives++
		if disk.Status == services.DriveStatusActive {
			activeDrives++
		} else {
			failedDrives = append(failedDrives, weka.DriveFailures{
				SerialId:    disk.SerialNumber,
				WekaDriveId: disk.Uid,
			})
		}
	}

	if container.mode == weka.WekaContainerModeDrive {
		response.ContainerMetrics.Drives = weka.DriveMetrics{
			DriveCounters: weka.EntityStatefulNum{
				Active:  weka.IntMetric(int64(activeDrives)),
				Created: weka.IntMetric(int64(totalDrives)),
			},
			DriveFailures: failedDrives,
		}
	}

	// write response
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(response) //nolint:errcheck // error return value intentionally not checked
}

// readBootID returns the node's boot id, which is the value kubelet reports as status.nodeInfo.bootID; it is
// empty when it cannot be read.
func readBootID(logger logr.Logger) string {
	raw, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		logger.Error(err, "Failed to read the node boot id, stats will not carry it")
		return ""
	}
	return strings.TrimSpace(string(raw))
}

func (a *NodeAgent) getActiveMounts(w http.ResponseWriter, r *http.Request) {
	_, logger := instrumentation.CreateLogSpan(r.Context(), "mounts.get_active")
	defer logger.End()

	if a.validateAuth(w, r, logger) {
		return
	}

	// Get query parameters
	containerName := r.URL.Query().Get("container_name")
	containerUuid := r.URL.Query().Get("container_uuid")

	// Validate: if container_name is set, container_uuid must also be set
	if containerName != "" && containerUuid == "" {
		http.Error(w, "container_uuid is required when container_name is specified", http.StatusBadRequest)
		return
	}

	// Determine the file path based on feature flags
	var filePath string
	shouldCheckContainerSpecific := false

	if containerName != "" && containerUuid != "" {
		// Look up container by UUID for efficient O(1) access
		a.containersData.lock.RLock()
		container, exists := a.containersData.data[containerUuid]
		a.containersData.lock.RUnlock()

		if exists && container.featureFlags != nil {
			// Check if allow_per_container_driver_interface feature flag is enabled
			shouldCheckContainerSpecific = container.featureFlags.AllowPerContainerDriverInterfaces
		}

		if shouldCheckContainerSpecific {
			// Validate containerName to prevent path traversal attacks
			// Container names should only contain alphanumeric characters, hyphens, and underscores
			if strings.Contains(containerName, "..") || strings.Contains(containerName, "/") || strings.Contains(containerName, "\\") {
				http.Error(w, "invalid container name", http.StatusBadRequest)
				return
			}
			filePath = fmt.Sprintf("/proc/wekafs/%s/interface", containerName)
		} else {
			filePath = driverInterfacePath
		}
	} else {
		// No container specified, use default path for backward compatibility
		filePath = driverInterfacePath
	}

	perContainerPath := ""
	if filePath != driverInterfacePath {
		perContainerPath = filePath
	}
	response, err := readActiveMounts(perContainerPath, driverInterfacePath, containerName)
	if os.IsNotExist(err) {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	// write response
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(response) //nolint:errcheck // error return value intentionally not checked
}

// readActiveMounts reads mounts from perContainerPath (empty when unused) and the frontend state from
// globalPath; the per-container interface file has no frontend line, only the global one does.
func readActiveMounts(perContainerPath, globalPath, containerName string) (ActiveMountsResponse, error) {
	if perContainerPath == "" {
		activeMounts, connected, total, err := readDriverInterface(globalPath, containerName)
		if err != nil {
			return ActiveMountsResponse{}, err
		}
		response := ActiveMountsResponse{ActiveMounts: activeMounts}
		if containerName != "" {
			response.FrontendConnected = boolPtr(allFrontendsConnected(connected, total))
		}
		return response, nil
	}

	activeMounts, _, _, err := readDriverInterface(perContainerPath, containerName)
	if err != nil && !os.IsNotExist(err) {
		return ActiveMountsResponse{}, err
	}
	perContainerMissing := err != nil

	_, connected, total, err := readDriverInterface(globalPath, containerName)
	if err != nil {
		if perContainerMissing {
			return ActiveMountsResponse{}, err
		}
		// activeMounts still gates deletion/drain; only the frontend state is unknown
		return ActiveMountsResponse{ActiveMounts: activeMounts}, nil
	}
	return ActiveMountsResponse{ActiveMounts: activeMounts, FrontendConnected: boolPtr(allFrontendsConnected(connected, total))}, nil
}

const driverInterfacePath = "/proc/wekafs/interface"

type ActiveMountsResponse struct {
	ActiveMounts      int   `json:"active_mounts"`
	FrontendConnected *bool `json:"frontend_connected,omitempty"`
}

func boolPtr(b bool) *bool { return &b }

// allFrontendsConnected needs at least one frontend and every one connected.
func allFrontendsConnected(connected, total int) bool {
	return total > 0 && connected == total
}

func readDriverInterface(filePath, containerName string) (activeMounts, connected, total int, err error) {
	file, err := os.Open(filePath)
	if err != nil {
		return 0, 0, 0, err
	}
	defer file.Close() //nolint:errcheck // error return value intentionally not checked
	return parseDriverInterface(file, containerName)
}

// parseDriverInterface reads "Active mounts: N" and counts the "Container=<containerName> FE <n>: ..." lines,
// and how many of them report "Connected frontend pid <pid>".
func parseDriverInterface(r io.Reader, containerName string) (activeMounts, connected, total int, err error) {
	containerPrefix := "Container=" + containerName + " "
	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "Active mounts:") {
			if _, err := fmt.Sscanf(line, "Active mounts: %d", &activeMounts); err != nil {
				return 0, 0, 0, fmt.Errorf("failed to parse active mounts: %w", err)
			}
		}
		if strings.HasPrefix(line, containerPrefix) {
			total++
			if strings.Contains(line, "Connected frontend") {
				connected++
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return 0, 0, 0, fmt.Errorf("failed to scan file: %w", err)
	}
	return activeMounts, connected, total, nil
}

func (a *NodeAgent) findDrivesHandler(w http.ResponseWriter, r *http.Request) {
	ctx, logger := instrumentation.CreateLogSpan(r.Context(), "FindDrives")
	defer logger.End()

	if a.validateAuth(w, r, logger) {
		return
	}

	if r.Method != http.MethodPost && r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	drives, err := a.discoverWekaDrives(ctx)
	if err != nil {
		logger.Error(err, "Failed to discover drives")
		response := FindDrivesResponse{
			Drives: []domain.DriveInfo{},
			Error:  err.Error(),
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_ = json.NewEncoder(w).Encode(response) //nolint:errcheck // error return value intentionally not checked
		return
	}

	logger.Info("Successfully discovered drives", "count", len(drives), "drives", drives)

	response := FindDrivesResponse{
		Drives: drives,
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(response) //nolint:errcheck // error return value intentionally not checked
}

func (a *NodeAgent) discoverWekaDrives(ctx context.Context) ([]domain.DriveInfo, error) {
	ctx, logger := instrumentation.CreateLogSpan(ctx, "discoverWekaDrives")
	defer logger.End()

	var drives []domain.DriveInfo
	wekaPartitionTypeGUID := "993ec906-b4e2-11e7-a205-a0a8cd3ea1de"

	// Get all partition names from /dev/disk/by-path and /dev/disk/by-id
	partNames := make(map[string]bool)

	// Get partitions from /dev/disk/by-path
	if _, err := os.Stat("/dev/disk/by-path"); err == nil {
		cmd := exec.CommandContext(ctx, "bash", "-c", "for d in /dev/disk/by-path/*; do readlink -f $d | xargs basename; done")
		output, err := cmd.Output()
		if err == nil {
			for partName := range strings.SplitSeq(strings.TrimSpace(string(output)), "\n") {
				if partName != "" {
					partNames[partName] = true
				}
			}
		}
	}

	// Get partitions from /dev/disk/by-id
	cmd := exec.CommandContext(ctx, "bash", "-c", "for d in /dev/disk/by-id/*; do readlink -f $d | xargs basename; done")
	output, err := cmd.Output()
	if err == nil {
		for partName := range strings.SplitSeq(strings.TrimSpace(string(output)), "\n") {
			if partName != "" {
				partNames[partName] = true
			}
		}
	}

	logger.Debug("Found block devices", "count", len(partNames))

	// Check each partition for WEKA partition type
	for partName := range partNames {
		devicePath := "/dev/" + partName

		// Get partition type
		cmd := exec.CommandContext(ctx, "blkid", "-s", "PART_ENTRY_TYPE", "-o", "value", "-p", devicePath)
		output, err := cmd.Output()
		if err != nil {
			continue
		}

		typeID := strings.TrimSpace(string(output))
		if typeID != wekaPartitionTypeGUID {
			continue
		}

		// This is a WEKA partition - read signature
		signature, err := a.readDriveSignature(ctx, devicePath)
		if err != nil {
			logger.Error(err, "Failed to read signature", "device", devicePath)
			continue
		}

		// Check if signed (unsigned drives have signature: 90f0090f90f0090f90f0090f90f0090f)
		isSigned := signature != "" && signature != "90f0090f90f0090f90f0090f90f0090f"

		// Format weka_guid if signed
		wekaGuid := ""
		if isSigned && len(signature) == 32 {
			wekaGuid = fmt.Sprintf("%s-%s-%s-%s-%s",
				signature[0:8], signature[8:12], signature[12:16], signature[16:20], signature[20:32])
		}

		// Get device info (serial ID, device path)
		serialID, blockDevice, err := a.getDeviceInfo(ctx, partName)
		if err != nil {
			logger.Error(err, "Failed to get device info", "partition", partName)
			continue
		}

		drives = append(drives, domain.DriveInfo{
			SerialId:   serialID,
			DevicePath: blockDevice,
			Partition:  devicePath,
			IsSigned:   isSigned,
			WekaGuid:   wekaGuid,
		})
	}

	return drives, nil
}

func (a *NodeAgent) readDriveSignature(ctx context.Context, devicePath string) (string, error) {
	// Read 16 bytes at offset 8
	cmd := exec.CommandContext(ctx, "hexdump", "-v", "-e", "1/1 \"%.2x\"", "-s", "8", "-n", "16", devicePath)
	output, err := cmd.Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(output)), nil
}

func (a *NodeAgent) getDeviceInfo(ctx context.Context, partName string) (serialID, blockDevice string, err error) {
	// Get PCI device path
	cmd := exec.CommandContext(ctx, "readlink", "-f", "/sys/class/block/"+partName)
	output, err := cmd.Output()
	if err != nil {
		return "", "", fmt.Errorf("failed to get PCI device path: %w", err)
	}
	pciDevicePath := strings.TrimSpace(string(output))

	if strings.Contains(partName, "nvme") {
		// NVMe device
		pathParts := strings.Split(pciDevicePath, "/")
		if len(pathParts) < 2 {
			return "", "", fmt.Errorf("invalid PCI device path")
		}

		// Serial is 2 directories up
		serialPath := strings.Join(pathParts[:len(pathParts)-2], "/") + "/serial"
		serialData, err := os.ReadFile(serialPath)
		if err != nil {
			return "", "", fmt.Errorf("failed to read serial: %w", err)
		}
		serialID = strings.TrimSpace(string(serialData))

		// Device path is the parent of the partition
		blockDevice = "/dev/" + pathParts[len(pathParts)-2]
	} else {
		// Regular SCSI device
		pathParts := strings.Split(pciDevicePath, "/")
		deviceName := pathParts[len(pathParts)-2]
		blockDevice = "/dev/" + deviceName

		// Read device index
		devIndexPath := "/sys/block/" + deviceName + "/dev"
		devIndexData, err := os.ReadFile(devIndexPath)
		if err != nil {
			return "", "", fmt.Errorf("failed to read device index: %w", err)
		}
		devIndex := strings.TrimSpace(string(devIndexData))

		// Read serial from udev data
		cmd := exec.CommandContext(ctx, "bash", "-c",
			fmt.Sprintf("grep -m1 'ID_SERIAL=' /host/run/udev/data/b%s 2>/dev/null | cut -d= -f2-", devIndex))
		output, err := cmd.Output()
		if err != nil {
			return "", "", fmt.Errorf("failed to read serial from udev: %w", err)
		}
		serialID = strings.TrimSpace(string(output))
	}

	return serialID, blockDevice, nil
}

type CategoryStat struct {
	Stat     string `json:"stat"`
	Category string `json:"category"`
}
type GroupedMetrics map[CategoryStat][]WekaStat

type processedStat struct {
	OriginalStat WekaStat
	Value        float64
	NodeId       int
	FsName       string
	DriveDetails WekaDrive
}

func processStat(ctx context.Context, stat *WekaStat, container *ContainerInfo) processedStat {
	logger := instrumentation.CurrentSpanLogger(ctx)

	floatVal, err := strconv.ParseFloat(stat.Value, 64)
	if err != nil {
		logger.Info("Failed to parse float", "value", stat.Value)
	}

	nodeIdInt, err := domain.NodeIdToProcessId(stat.NodeId)
	if err != nil {
		logger.Info("Failed to parse node id", "nodeId", stat.NodeId)
	}

	fsName := ""
	if stat.Params.FsId != "" {
		fsName = deduceFsName(ctx, container, stat.Params.FsId)
		if fsName == "" {
			logger.Info("Failed to determine fs name")
		}
	}

	var wekaDrive WekaDrive
	if stat.Params.Disk != "" {
		for _, disk := range container.snapshot().state.DisksSummary {
			configDriveIdInt, err := domain.DriveIdToInteger(disk.DiskId)
			if err != nil {
				logger.Error(err, "Failed to parse disk id", "serialNumber", disk.SerialNumber)
				continue
			}
			paramDriveInt, err := strconv.Atoi(stat.Params.Disk)
			if err != nil {
				logger.Error(err, "Failed to parse disk id", "diskId", stat.Params.Disk)
				continue
			}

			if configDriveIdInt == paramDriveInt {
				wekaDrive = disk
				break
			}
		}
	}

	return processedStat{
		OriginalStat: *stat,
		Value:        floatVal,
		NodeId:       nodeIdInt,
		FsName:       fsName,
		DriveDetails: wekaDrive,
	}
}

type MetricDefinition struct {
	PromMetricName string
	Help           string
	Type           string
	Modes          []string
	CategoryStats  []CategoryStat
	ValueTransform func(float64) float64
	TagsFunc       func(p processedStat) metrics2.TagMap
	// CustomGetValueAndTagsFunc provides an alternative way to fetch metric values and tags,
	// bypassing the CategoryStats logic. If set, it's used; otherwise, CategoryStats processing is attempted.
	CustomGetValueAndTagsFunc func(ctx context.Context, container *ContainerInfo, baseLabels metrics2.TagMap) []metrics2.TaggedValue
	Aggregate                 bool
	Reduce                    bool
	ReduceBy                  string
	ReduceKeep                []string
}

func aggregateTaggedValues(values []metrics2.TaggedValue) []metrics2.TaggedValue {
	aggregated := make(map[string]metrics2.TaggedValue)

	for _, tv := range values {
		var sb strings.Builder
		for k, v := range util.MapOrdered(tv.Tags) {
			sb.WriteString(k)
			sb.WriteString("=")
			sb.WriteString(v)
			sb.WriteString(",")
		}
		key := sb.String()

		if existing, ok := aggregated[key]; ok {
			existing.Value += tv.Value
			aggregated[key] = existing
		} else {
			aggregated[key] = tv
		}
	}

	finalValues := make([]metrics2.TaggedValue, 0, len(aggregated))
	for _, v := range aggregated {
		finalValues = append(finalValues, v)
	}
	return finalValues
}

func (a *NodeAgent) addLocalNodeStats(ctx context.Context, response *metrics2.PromResponse, container *ContainerInfo, labels map[string]string) {
	_, spanLogger := instrumentation.CreateLogSpan(ctx, "addLocalNodeStats")
	defer spanLogger.End()

	if time.Since(container.snapshot().pulledAt) > 5*time.Minute {
		return // ignoring all data
	}
	if time.Since(container.statsResponseLastPoll) > 5*time.Minute {
		return // ignoring all data
	}

	// group metrics
	groupedMetrics := make(GroupedMetrics)
	for i := range container.statsResponse {
		stat := container.statsResponse[i]
		groupedMetrics[CategoryStat{Stat: stat.Stat, Category: stat.Category}] = append(groupedMetrics[CategoryStat{Stat: stat.Stat, Category: stat.Category}], stat)
	}

	latencyToSeconds := func(v float64) float64 { return v / (1000 * 1000) }
	blocksToBytes := func(v float64) float64 { return v * 4096 }

	fsTags := func(p processedStat) metrics2.TagMap {
		return metrics2.TagMap{
			"fs_id":      p.OriginalStat.Params.FsId,
			"fs_name":    p.FsName,
			"process_id": strconv.Itoa(p.NodeId),
		}
	}
	driveTags := func(p processedStat) metrics2.TagMap {
		return metrics2.TagMap{
			"status":     p.DriveDetails.Status,
			"serial":     p.DriveDetails.SerialNumber,
			"weka_uid":   p.DriveDetails.Uid,
			"is_failed":  strconv.FormatBool(p.DriveDetails.IsFailed),
			"process_id": strconv.Itoa(p.NodeId),
		}
	}
	networkTags := func(p processedStat) metrics2.TagMap {
		return metrics2.TagMap{
			"process_id": strconv.Itoa(p.NodeId),
		}
	}

	metricDefinitions := []MetricDefinition{
		{
			PromMetricName: "weka_api_requests_total",
			Help:           "Total API requests by HTTP code group",
			Type:           "counter",
			Modes:          []string{weka.WekaContainerModeCompute, weka.WekaContainerModeDrive},
			CategoryStats: []CategoryStat{
				{Stat: "TOTAL_2xx_RQ", Category: "api"}, {Stat: "TOTAL_3xx_RQ", Category: "api"},
				{Stat: "TOTAL_4xx_RQ", Category: "api"}, {Stat: "TOTAL_429_RQ", Category: "api"},
				{Stat: "TOTAL_5xx_RQ", Category: "api"},
			},
			TagsFunc: func(p processedStat) metrics2.TagMap {
				httpCodeGroup := ""
				switch p.OriginalStat.Stat {
				case "TOTAL_2xx_RQ":
					httpCodeGroup = "2xx"
				case "TOTAL_3xx_RQ":
					httpCodeGroup = "3xx"
				case "TOTAL_4xx_RQ":
					httpCodeGroup = "4xx"
				case "TOTAL_429_RQ":
					httpCodeGroup = "429"
				case "TOTAL_5xx_RQ":
					httpCodeGroup = "5xx"
				}
				return metrics2.TagMap{"http_code_group": httpCodeGroup, "process_id": strconv.Itoa(p.NodeId)}
			},
			Aggregate: true,
		},
		{
			PromMetricName: "weka_fs_read_requests_total",
			Help:           "Number of reads per weka filesystem",
			Type:           "counter",
			CategoryStats:  []CategoryStat{{Stat: "READS", Category: "fs_stats"}},
			TagsFunc:       fsTags,
			Reduce:         true,
			ReduceBy:       "process_id",
			ReduceKeep:     []string{"fs_id", "fs_name"},
		},
		{
			PromMetricName: "weka_fs_write_requests_total",
			Help:           "Number of writes per weka filesystem",
			Type:           "counter",
			CategoryStats:  []CategoryStat{{Stat: "WRITES", Category: "fs_stats"}},
			TagsFunc:       fsTags,
			Reduce:         true,
			ReduceBy:       "process_id",
			ReduceKeep:     []string{"fs_id", "fs_name"},
		},
		{
			PromMetricName: "weka_fs_read_seconds_total",
			Help:           "Total read latency per weka filesystem, divide by reads to get average",
			CategoryStats:  []CategoryStat{{Stat: "READ_LATENCY", Category: "fs_stats"}},
			TagsFunc:       fsTags,
			ValueTransform: latencyToSeconds,
			Reduce:         true,
			ReduceBy:       "process_id",
			ReduceKeep:     []string{"fs_id", "fs_name"},
		},
		{
			PromMetricName: "weka_fs_write_seconds_total",
			Help:           "Total write latency per weka filesystem, divide by writes to get average",
			CategoryStats:  []CategoryStat{{Stat: "WRITE_LATENCY", Category: "fs_stats"}},
			TagsFunc:       fsTags,
			ValueTransform: latencyToSeconds,
			Reduce:         true,
			ReduceBy:       "process_id",
			ReduceKeep:     []string{"fs_id", "fs_name"},
		},
		{
			PromMetricName: "weka_fs_read_bytes_total",
			Help:           "Total read bytes per weka filesystem",
			Type:           "counter",
			CategoryStats:  []CategoryStat{{Stat: "READ_BYTES", Category: "fs_stats"}},
			TagsFunc:       fsTags,
			Reduce:         true,
			ReduceBy:       "process_id",
			ReduceKeep:     []string{"fs_id", "fs_name"},
		},
		{
			PromMetricName: "weka_fs_write_bytes_total",
			Help:           "Total write bytes per weka filesystem",
			Type:           "counter",
			CategoryStats:  []CategoryStat{{Stat: "WRITE_BYTES", Category: "fs_stats"}},
			TagsFunc:       fsTags,
			Reduce:         true,
			ReduceBy:       "process_id",
			ReduceKeep:     []string{"fs_id", "fs_name"},
		},
		{
			PromMetricName: "weka_client_pending_ios_count",
			Help:           "Total pending IO operations (age > 1min) for a weka client container, from /proc/wekafs.",
			Type:           "gauge",
			Modes:          []string{weka.WekaContainerModeClient},
			// CategoryStats is nil/empty for this custom metric
			TagsFunc: func(p processedStat) metrics2.TagMap { return metrics2.TagMap{} }, // Returns empty, base labels are sufficient
			CustomGetValueAndTagsFunc: func(ctx context.Context, container *ContainerInfo, baseLabels metrics2.TagMap) []metrics2.TaggedValue {
				var taggedValues []metrics2.TaggedValue
				if time.Since(container.pendingIOsFromProcfsLastPoll) <= 5*time.Minute {
					taggedValues = append(taggedValues, metrics2.TaggedValue{
						Tags:      baseLabels, // Custom logic might add more tags here if needed by merging with baseLabels
						Value:     float64(container.pendingIOsFromProcfs),
						Timestamp: container.pendingIOsFromProcfsLastPoll,
					})
				}
				return taggedValues
			},
			// Aggregate: true, // Not strictly needed for a single value metric with simple tags
		},
		{
			PromMetricName: "weka_pod_in_status_duration_seconds",
			Help:           "Time in seconds since the pod entered its current status (Running, Pending, Terminating, etc.)",
			Type:           "gauge",
			// CategoryStats is nil/empty for this custom metric
			TagsFunc: func(p processedStat) metrics2.TagMap { return metrics2.TagMap{} }, // Returns empty, base labels are sufficient
			CustomGetValueAndTagsFunc: func(ctx context.Context, container *ContainerInfo, baseLabels metrics2.TagMap) []metrics2.TaggedValue {
				var taggedValues []metrics2.TaggedValue
				if container.podStatus != "" && !container.podStatusStartTime.IsZero() {
					duration := time.Since(container.podStatusStartTime).Seconds()
					tagsWithStatus := util.MergeMaps(baseLabels, metrics2.TagMap{
						"pod_status": container.podStatus,
					})
					taggedValues = append(taggedValues, metrics2.TaggedValue{
						Tags:      tagsWithStatus,
						Value:     duration,
						Timestamp: time.Now(),
					})
				}
				return taggedValues
			},
		},
		{
			PromMetricName: "weka_port_tx_bytes_total",
			Help:           "Total bytes transmitted per weka node",
			Type:           "counter",
			CategoryStats:  []CategoryStat{{Stat: "PORT_TX_BYTES", Category: "network"}},
			TagsFunc:       networkTags,
		},
		{
			PromMetricName: "weka_port_rx_bytes_total",
			Help:           "Total bytes received per weka node",
			Type:           "counter",
			CategoryStats:  []CategoryStat{{Stat: "PORT_RX_BYTES", Category: "network"}},
			TagsFunc:       networkTags,
		},
		{
			PromMetricName: "weka_drive_read_requests_total",
			Help:           "Total read operations per weka drive",
			Type:           "counter",
			CategoryStats:  []CategoryStat{{Stat: "DRIVE_READ_OPS", Category: "ssd"}},
			TagsFunc:       driveTags,
		},
		{
			PromMetricName: "weka_drive_write_requests_total",
			Help:           "Total write operations per weka drive",
			Type:           "counter",
			CategoryStats:  []CategoryStat{{Stat: "DRIVE_WRITE_OPS", Category: "ssd"}},
			TagsFunc:       driveTags,
		},
		{
			PromMetricName: "weka_drive_write_seconds_total",
			Help:           "Total duration of drive writes per drive drive, divide by writes to get average latency",
			Type:           "counter",
			CategoryStats:  []CategoryStat{{Stat: "DRIVE_WRITE_LATENCY", Category: "ssd"}},
			TagsFunc:       driveTags,
			ValueTransform: latencyToSeconds,
		},
		{
			PromMetricName: "weka_drive_read_seconds_total",
			Help:           "Total duration of drive reads per drive drive, divide by reads to get average latency",
			Type:           "counter",
			CategoryStats:  []CategoryStat{{Stat: "DRIVE_READ_LATENCY", Category: "ssd"}},
			TagsFunc:       driveTags,
			ValueTransform: latencyToSeconds,
		},
		{
			PromMetricName: "weka_drive_read_bytes_total",
			Help:           "Total bytes read per drive",
			Type:           "counter",
			CategoryStats:  []CategoryStat{{Stat: "DRIVE_MEDIA_BLOCKS_READ", Category: "ssd"}},
			TagsFunc:       driveTags,
			ValueTransform: blocksToBytes,
		},
		{
			PromMetricName: "weka_drive_write_bytes_total",
			Help:           "Total bytes written per drive",
			Type:           "counter",
			CategoryStats:  []CategoryStat{{Stat: "DRIVE_MEDIA_BLOCKS_WRITE", Category: "ssd"}},
			TagsFunc:       driveTags,
			ValueTransform: blocksToBytes,
		},
		{
			PromMetricName: "weka_drive_smart_media_errors_sample",
			Help:           "Total media errors per drive",
			Type:           "gauge",
			CategoryStats:  []CategoryStat{{Stat: "NVME_SMART_MEDIA_ERRORS", Category: "ssd"}},
			TagsFunc:       driveTags,
		},
		{
			PromMetricName: "weka_drive_smart_critical_warnings_sample",
			Help:           "Total critical warnings per drive",
			Type:           "gauge",
			CategoryStats:  []CategoryStat{{Stat: "NVME_SMART_CRITICAL_WARNING", Category: "ssd"}},
			TagsFunc:       driveTags,
		},
		{
			PromMetricName: "weka_drive_smart_composite_temp",
			Help:           "Composite temperature of drives",
			Type:           "gauge",
			CategoryStats:  []CategoryStat{{Stat: "NVME_SMART_COMPOSITE_TEMP", Category: "ssd"}},
			TagsFunc:       driveTags,
		},
	}

	for defIdx := range metricDefinitions {
		def := metricDefinitions[defIdx]
		if len(def.Modes) > 0 && !slices.Contains(def.Modes, container.mode) {
			continue
		}
		var taggedValues []metrics2.TaggedValue

		if def.CustomGetValueAndTagsFunc != nil {
			taggedValues = def.CustomGetValueAndTagsFunc(ctx, container, labels)
		} else if len(def.CategoryStats) > 0 {
			for _, cs := range def.CategoryStats {
				if stats, ok := groupedMetrics[cs]; ok {
					for statIdx := range stats {
						stat := stats[statIdx]
						processed := processStat(ctx, &stat, container)
						value := processed.Value
						if def.ValueTransform != nil {
							value = def.ValueTransform(value)
						}
						currentTags := metrics2.TagMap{}
						if def.TagsFunc != nil {
							currentTags = def.TagsFunc(processed)
						}
						taggedValues = append(taggedValues, metrics2.TaggedValue{
							Tags:      util.MergeMaps(labels, currentTags),
							Value:     value,
							Timestamp: container.statsResponseLastPoll,
						})
					}
				}
			}
		}

		if len(taggedValues) > 0 {
			if def.Aggregate {
				taggedValues = aggregateTaggedValues(taggedValues)
			}
			if def.Reduce {
				taggedValues = sumTagsBy(def.ReduceBy, def.ReduceKeep, taggedValues)
			}

			response.AddMetric(metrics2.PromMetric{
				Metric: def.PromMetricName,
				Help:   def.Help,
				Type:   def.Type,
			}, taggedValues)
		}
	}
}

func sumTagsBy(sumBy string, keepTags []string, values []metrics2.TaggedValue) []metrics2.TaggedValue {
	// sum values by sumBy tag, keeping only keepTags

	getKey := func(tags []string, value metrics2.TaggedValue) string {
		var key string
		for _, tag := range tags {
			key += ":" + value.Tags[tag]
		}
		return key
	}

	// sum values by sumBy tag
	sums := make(map[string]float64)
	for _, value := range values {
		key := getKey([]string{sumBy}, value)
		sums[key] += value.Value
	}

	// last pass, keep track of processed key, if processed just continue, as we have sums
	ret := []metrics2.TaggedValue{}
	processed := make(map[string]bool)
	for _, value := range values {
		key := getKey(keepTags, value)
		if processed[key] {
			continue
		}
		processed[key] = true
		newValue := metrics2.TaggedValue{
			Tags:      value.Tags, // we preserve all keys, so whatever was not listed as key to sum by, will be kept, but potentially discrepancy will be created if something should have been respected as key and was not
			Value:     sums[getKey([]string{sumBy}, value)],
			Timestamp: value.Timestamp,
		}
		delete(newValue.Tags, sumBy)
		ret = append(ret, newValue)
	}

	return ret
}

func deduceFsName(ctx context.Context, container *ContainerInfo, id string) string {
	logger := instrumentation.CurrentSpanLogger(ctx)

	targetIdInt, err := strconv.Atoi(id)
	if err != nil {
		logger.Error(err, "Failed to convert fs id to int", "fs_id", id)
		return ""
	}
	for _, fs := range container.snapshot().state.FilesystemsSummary {
		intId, err := domain.FsIdToInteger(fs.FilesystemId)
		if err != nil {
			logger.Error(err, "Failed to convert fs id to int", "fs_id", fs.FilesystemId, "fs", fs)
			continue
		}
		if intId == targetIdInt {
			return fs.Name
		}
	}
	return ""
}

func EnsureNodeAgentSecret(ctx context.Context, mgr ctrl.Manager) error {
	ctx, logger := instrumentation.CreateLogSpan(ctx, "EnsureNodeAgentSecret")
	defer logger.End()

	secretName := config.Config.Metrics.NodeAgentSecretName
	secretNamespace, err := util.GetPodNamespace()
	if err != nil {
		return err
	}

	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      secretName,
			Namespace: secretNamespace,
		},
		StringData: map[string]string{
			"token": util.GeneratePassword(64),
		},
	}

	kubeService := kubernetes.NewKubeService(mgr.GetClient())
	err = kubeService.EnsureSecret(ctx, secret, nil)
	if err != nil {
		logger.SetError(err, "Failed to ensure secret")
		return err
	}
	return err
}
