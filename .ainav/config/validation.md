# Validation & Admission

**Path**: `internal/validation/` + `internal/admission/`

Admission-webhook validators implement the `Validator` interface (`validator.go`), are
listed per-CRD in `registry.go`, and get a default severity in `admission/defaults.go`.
`doc.go` holds the sizing-mode glossary and the rule-ownership map — read it before adding a rule that
touches drive counts, container counts, or core sizing. New rule: implement, register, add a default.
Shared helpers: `role_specs.go` (`rolesForTemplate` — the six per-role sizing fields, one table for every
per-role validator), `template_cores.go` (`templateCoreSides` — drive/compute core totals plus the
planner-managed exclusion), `drive_role_nodes.go` (`listDriveRoleNodes` / `driveRoleNodeInfos`).
clusterCapacity validators:
`cluster_capacity_chunk_feasibility.go` (greenfield per-FD TLC share ≥ 384 GiB; skipped once the
cluster has TLC-bearing drive containers) and `cluster_capacity_protection.go` (min SW≥3, RL≥2, HS≥0 /
hotSpare optional — the `3+2+0` floor from `allocator.MinProtectionFloor`).
Protection values are resolved via `DriveSharingConfig.EffectiveProtection` (env.go): a per-cluster
spec field wins when non-zero (0 is treated as unset), else the Helm-level default (`PROTECTION_STRIPE_WIDTH` /
`PROTECTION_REDUNDANCY_LEVEL` / `PROTECTION_HOT_SPARE`, values `protection.*`) fills it; `FormCluster`
uses it too.

Catalog validators: `cluster_catalog_requirements.go` and `cluster_catalog_retention.go` (reject), `cluster_catalog_layout.go` (warn); [catalog.md](../../doc/operator/operations/catalog.md).

Pod syntax rules: `*_podspec_syntax.go`, shared `podspec_syntax.go`.
Daemonset (auto-full-drives) pins, minimum nodes, sizing-mode transitions and core limits
are mapped in `registry.go`; sizing terms and ownership: `doc.go`.

Extra-volumes validators (shared `extra_volumes.go` + `cluster_extra_volumes.go` /
`client_extra_volumes.go`) reject reserved names/paths and malformed `extraVolumes` JSON;
`cluster_wekahome_cacert_usable.go` rejects a resolved `cacertSecret` holding no usable PEM
certificate (missing Secret: skipped, self-heals), `client_wekahome_cacert_usable.go` warns for
both missing and unusable on a client (shared check in `wekahome_cacert.go`);
`client_wekahome_cacert_not_inherited.go` warns that a cross-namespace cluster's `cacertSecret`
is not inherited.

`cluster_ip_ranges.go` (`cluster_ip_ranges` in-CR, `cluster_ip_ranges_cross_cluster` across WekaClusters)
checks new `spec.nfs`/`spec.smbw` `ipRanges` entries via `util.ParseIpRange` (nfs), `util.ParseSmbIpRanges` (smbw)
and `util.IpRangesOverlap` (`pkg/util/ip.go`).

`cluster_role_count_decrease.go` warns on a lowered container count; controller side:
`ContainersAboveDesired` in `wekacluster/steps_cluster_creation.go`.

`client_cpu_policy_core_ids.go` ties a client's `cpuPolicy` to `coreIds` / `nonDatapathCoreIds`;
it is in `WekaClientUpdate`, whose validators also run on create with a nil old object.
