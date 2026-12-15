# Proxy Campaigns Navigation

Node-by-node manual operations over ssdproxies and their shared helpers.

**Location**: `internal/controllers/operations/`

| File | Purpose |
|------|---------|
| `rotate_ssdproxy.go` | Rolling ssdproxy image rotation, node by node |
| `proxy_disruption_gate.go` | Proxy-node disruption gate; exports `EvaluateClusterHealth` |
| `migrate_drive_sharing.go` | `migrate-to-drive-sharing`: per-cluster full-drives → drive-sharing campaign, one drive container at a time. See [doc](../../doc/operator/operations/migrate-to-drive-sharing.md) |
| `migrate_drive_sharing_types.go` | `migrate-to-drive-sharing` campaign state (phases, sub-phases, `status.result` shape) |
| `full_drives.go` | `RemoveFullDrivesFromNode`: drops serials from `weka.io/weka-full-drives` on a node |
| `shared_drives.go` | `clearSharedDrivesFromNode`, `nodeSharedDrives`, `serialsMissingFromSharedDrives` (shared-drives annotation helpers) |
| `campaign.go` | Shared core of the proxy campaigns: `Campaign`, `CampaignStatus`/`CampaignItem` result types, parking, warnings, `refuseIfCampaignRunning`, `proxyCampaignActions` |
| `child_sign_op.go` | `ChildSignState`, `advanceChildSignOp`: child shared sign-drives op lifecycle |
| `migrate_ssdproxy_v2.go` | `migrate-to-ssdproxy-v2`: in-place ssdproxy v1 → v2 flip, one node at a time, during the upgrade. See [doc](../../doc/operator/operations/migrate-to-ssdproxy-v2.md) |
| `migrate_ssdproxy_v2_types.go` | `migrate-to-ssdproxy-v2` campaign state (sub-phases, `status.result` shape) |
| `feature_flags.go` | `ImageHasSsdProxyV2`, `ProxyRunsSsdProxyV2`, `ClusterAdhocParams`, `ContainerAdhocParams` |

Related outside this directory:

| File | Purpose |
|------|---------|
| `internal/controllers/wekacluster/funcs_upgrade.go` | `rollDriveContainers`: holds the drive phase while a drive container is on an ssdproxy v1 node |
| `internal/capacityplanner/inventory/collect.go` | `ProxyPlacementSkips`, `Collector.ProxySkips` |
| `internal/controllers/wekacontainer/funcs_feature_flags.go` | `ensureSsdProxyVersionLabel` (node label `weka.io/ssdproxy-version`), `requireSsdProxyVersion` (drive pod affinity) |
