# Platform Components Navigation

Enabled by `WEKA_MANAGE_PLATFORM_RESOURCES` (chart `managePlatformResources`).

Paths are relative to `internal/controllers/platform/`.

| Area | Source |
|---|---|
| Settings source (configuration WekaPolicy) | `internal/services/configuration_settings.go` |
| Component status type | `pkg/weka-k8s-api/api/v1alpha1/wekapolicy_types.go` (`ComponentStatus`) |
| Component registry | `component.go` |
| Template rendering, kind allow-list, per-object API availability | `render.go` |
| Reconciler: apply, prune, status, watches | `reconciler.go` |
| `WaitFor` gate, `ManagedObjectCache` | `gate.go` |
| CSI deploy gate step | `internal/controllers/wekaclient/client_reconciler_loop.go` (`waitForCsiBase`) |
| RBAC markers (including every csi-base role rule) | `internal/platformrbac/rbac.go` |
| `csi-base` manifests (SAs, RBAC, SCCs) | `manifests/csi-base/` |
| Operator-role coverage test | `rbac_coverage_test.go` |
| Registration | `cmd/manager/main.go` |
| Chart switch | `managePlatformResources` in `charts/weka-operator/values.yaml` |
