# WekaCluster catalog v2

Semantics: [catalog.md](../../doc/operator/operations/catalog.md).

| Area | Source |
|---|---|
| Post-cluster steps `DestroyCatalogCluster`, `EnsureCatalogCluster`, `EnsureCatalogClusterReady`, `EnsureCatalogConfig` | `internal/controllers/wekacluster/steps_post_cluster.go` (`GetPostClusterSteps`), logic in `funcs_catalog.go` |
| `catalogSized` | `internal/controllers/wekacluster/funcs_upgrade.go` |
| Catalog pod memory | `internal/controllers/resources/pod.go` |
| Catalog bit on new containers `ClusterTemplate.DataServicesCatalog` | `internal/controllers/allocator/templates.go`, `internal/controllers/factory/container_factory.go` |
| Feature flag `CatalogWithoutFe` | `internal/pkg/domain/feature_flags.go` |
| Conditions | `pkg/weka-k8s-api/api/v1alpha1/condition/conditions.go` |
