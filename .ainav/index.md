# Weka Operator Navigation Index

Entry point for AI navigation. Max 3 hops to any information.

## Quick Reference

| Area | Entry File | When to Use |
|------|-----------|-------------|
| Capacity planning | [controllers/wekacluster-drive-planning.md](controllers/wekacluster-drive-planning.md) | Planner source map, co-location, sizing and accounting |
| Controllers | [controllers/index.md](controllers/index.md) | Reconciliation logic, lifecycle management |
| Operations | [operations/index.md](operations/index.md) | Manual ops, policies, CSI, drivers |
| Config | [config/index.md](config/index.md) | Helm values, env vars, API types |
| OLM | [olm.md](olm.md) | Bundle pipeline, base CSV, catalog |
| Validation | [config/validation.md](config/validation.md) | Admission validators, severity defaults |
| Services | [services/index.md](services/index.md) | Weka API, K8s utils, node agent |
| Examples | [examples/index.md](examples/index.md) | YAML examples for clusters, clients, policies |
| **Tasks** | [tasks.md](tasks.md) | How to add/modify features |

## Repository Structure (Key Paths)

```
cmd/manager/main.go          # Operator entry point
cmd/weka-capacity/           # Inventory exploration and dry-run planning CLI
  serve.go, serve.html       # `serve`: read-only web UI and /api endpoints
cmd/weka-cosi/               # COSI driver binary (own image `weka-cosi`, deployed per WekaCluster by funcs_cosi.go)
internal/cosi/               # COSI driver: weka (APIv3 client, wekatest fake), clusters, clustersecret (keys), credstore, driver
internal/capacityplanner/    # Pure capacity planners and Kubernetes inventory collection
internal/controllers/        # All reconciliation logic
  wekacluster/              # Cluster lifecycle
  wekacontainer/            # Container lifecycle (MOST ACTIVE)
  wekaclient/               # Client lifecycle
  operations/               # Manual/policy operations
  upgrade/                  # Container upgrade orchestration
  metrics/                  # Prometheus metrics building
  reconcilerun/             # Run steps engine; requeue floor for channel errors
internal/services/           # Weka API, K8s abstractions
internal/config/             # Environment configuration
internal/consts/             # Shared constants, annotations, resources
internal/rest_api/           # Optional REST API server (cluster CRUD)
internal/node_agent/         # Per-node agent server
pkg/weka-k8s-api/           # CRD type definitions
pkg/util/channelerr/        # Channel (API server / exec transport) error type and Is()
charts/weka-operator/        # Helm chart and Python runtime
.github/scripts/offline-package/  # Offline (air-gapped) package build
.github/scripts/get-weka-io/      # get.weka.io operator releases: create, upload, notes
.github/workflows/offline-package.yaml  # Build and upload the offline package; see doc/dev/offline-package.md
.github/workflows/release-notes.yaml    # Generate release notes and write them to get.weka.io
.github/workflows/offline-package-check.yaml  # PR check: script tests + chart images servable offline
website/                     # Reference site (mkdocs, preview-docs.sh); see doc/dev/reference-site.md
```

## Key Areas by Functionality

### Container Lifecycle (Core)
- `wekacontainer/flow_*.go` - State machine flows
- `wekacontainer/funcs_*.go` - Specific operations

### CSI Integration
- `operations/csi/*.go` - CSI controller/nodeserver
- `wekacontainer/csi_steps.go` - CSI lifecycle in container

### Drivers & Resources
- `operations/load_drivers.go` - Driver loading
- `wekacontainer/funcs_drivers.go` - Driver state

### NFS/S3 Protocols
- `wekacluster/funcs_nfs.go` - NFS config
- `wekacontainer/funcs_active_state_nfs.go` - NFS runtime
- `internal/cosi/` - COSI driver for S3 buckets; user guide `doc/operator/operations/cosi-driver.md`, design and data formats `doc/dev/cosi-driver.md`

### Configuration
- `charts/weka-operator/values.yaml` - Helm defaults
- `internal/config/env.go` - Environment config

## CRD Types Quick Lookup

- **WekaCluster**: `pkg/weka-k8s-api/api/v1alpha1/wekacluster_types.go`
- **WekaContainer**: `pkg/weka-k8s-api/api/v1alpha1/container_types.go`
- **WekaClient**: `pkg/weka-k8s-api/api/v1alpha1/client_types.go`
- **WekaPolicy**: `pkg/weka-k8s-api/api/v1alpha1/wekapolicy_types.go`
- **WekaManualOperation**: `pkg/weka-k8s-api/api/v1alpha1/wekamanualoperation_types.go`
