# Services Navigation

API clients, Kubernetes helpers, node-local services and shared domain types.

| Area | Source | Responsibility |
|---|---|---|
| Weka API | `internal/services/weka.go` | Cluster/container/drive operations and protocol configuration |
| Catalog CLI | `internal/services/weka_catalog.go` | `weka catalog` wrappers; [catalog.md](../../doc/operator/operations/catalog.md) |
| Weka helpers | `internal/services/weka_cluster.go`, `weka_container.go`, `cluster_join_ips.go`, `secrets.go` | Cluster and container operations, join addresses, credentials |
| Node-agent DaemonSet | `internal/node_agent/daemonset.go` | Create/update loop of the operator-managed node-agent DaemonSet; `URL()` builds node-agent request URLs |
| Operator configuration | `internal/services/configuration_policy_cache.go` | `ConfigurationCache`: operator-wide settings from the configuration WekaPolicy, 30s TTL |
| Leader-election timings | `LeaderElectionSettings` in `internal/services/configuration_settings.go`, read in `internal/services/leader_election_startup.go` | [leader-election.md](../../doc/operator/deployment/leader-election.md) |
| Kubernetes | `internal/services/kubernetes/` | `kubernetes.go`, `affinities.go`, `metricsservice.go` |
| Pod execution | `internal/services/exec/` | Exec into pods |
| Discovery | `internal/services/discovery/` | Service discovery and container operational checks |
| SSD proxy | `internal/services/ssdproxy/` | Node-agent JSONRPC client for physical/virtual drives and node-agent pod/token lookup |
| Node agent | `internal/node_agent/node_agent.go` | Drive discovery (`/findDrives`), local operations and JRPC forwarding |
| Node-agent JSONRPC client | `internal/node_agent/jsonrpc_client.go` | `ProxyJSONRPC` for calling `/jsonrpc`; `JSONRPCError.IsException` (`node_agent.go`) for weka exception matching; used by ssdproxy and the container identity lookup (`funcs_cluster_joining.go`) |
| Node metrics | `internal/node_agent/scrapper.go` | Metrics scraping |
| NUMA device plugin | `internal/node_agent/deviceplugin/` | Discovery, kubelet plugin server and restart-aware registration; `NODE_AGENT_DEVICE_PLUGIN_ENABLED` |
| Weka Home reporter | `internal/reporter/` | [Snapshot collection, identity and transport](reporter.md) |
| Domain types | `internal/pkg/domain/` | `resources.go`, `allocations.go`, `auth.go`, `wekahome.go`, `api_extension.go`, `consts.go`, `hashes.go`, `weka_ids.go` (`HostId<N>`/`NodeId<N>` → int) |
| Utilities | `pkg/util/` | Files, hashes, collections, IPs, tolerations, HTTP helpers; `kubernetes.go` event recording |
| Shared constants | `internal/consts/` | `consts.go`: finalizers, drive annotations, extended resource names; `event_actions.go`: per-controller event action names |
| Optional cluster API | `internal/rest_api/` | `router.go`, `cluster.go`, `password.go`; enabled with `ENABLE_CLUSTER_API` |

For callers, start with [controllers](../controllers/index.md) or
[operations](../operations/index.md). Configuration lives in [config](../config/index.md).
