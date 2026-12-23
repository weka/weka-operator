# Data Catalog (catalog v2)

## Overview
The WEKA Data Catalog indexes filesystem metadata. Catalog v2 runs inside the data-services containers (there is no frontend container), so the memory the operator gives those pods is what keeps it from running out of memory. The operator turns the catalog on and off from one WekaCluster field, sizes the pods, creates the catalog and reports readiness. Do not run `weka catalog cluster create` or `weka catalog cluster destroy` by hand.

Requires a WEKA image that advertises catalog support (5.1.60 or later). With an image that does not, the pods are not resized and the catalog is not created (see Troubleshooting).

## Prerequisites
- At least 2 data-services containers (`spec.dynamicTemplate.dataServicesContainers: 2` or more). Admission rejects fewer when the catalog is enabled.
- 1 core per data-services container (`dataServicesCores`, unset means 1). Admission rejects any other value. On a cluster that already runs more cores, unset the field rather than setting 1: admission rejects lowering cores, and the existing containers keep their cores until deleted (see Troubleshooting).
- Recommended: as many data-services containers as compute containers, ideally one per compute server. Admission warns (`cluster_catalog_layout`) when there are fewer.
- Pod rotation turned on, through `spec.overrides.podRotation: true` or the `podRotation.enabled` setting of the configuration WekaPolicy. See [pod-rotation.md](pod-rotation.md). Without it the pods are never resized and enabling waits.
- Node capacity: every data-services pod grows by 16 GiB. A node without room leaves the rotated pod Pending.

## Enable
```yaml
apiVersion: weka.weka.io/v1alpha1
kind: WekaCluster
spec:
  catalog:
    enabled: true
  dynamicTemplate:
    dataServicesContainers: 3
  overrides:
    podRotation: true
```

What happens:
1. Each data-services pod gets +16 GiB memory; hugepages are unchanged. `additionalMemory` is left as set.
2. Existing pods are rotated one at a time to the new size. A new cluster creates them at that size.
3. Once every data-services pod is at the new size and at least 2 are running with their DataService process up, the operator creates the `.indexfs` filesystem (thin, 500 GiB, group `default`) and the catalog on it.
4. The catalog hosts restart in place and the operator waits until every host reports ready.
5. The operator turns on catalog-wide indexing and applies the index interval and retention (below). No filesystem is indexed until you enable it (below).

## Index interval and retention
```yaml
spec:
  catalog:
    enabled: true
    indexInterval: 1d   # default 1d; 1 hour to 7 days, units m/h/d/w (e.g. 6h, 1d5h)
    retention:          # access points kept per tier; 0 turns a tier off
      keepHourly: 6     # defaults 6/6/2/6, WEKA's own
      keepDaily: 6
      keepWeekly: 2
      keepMonthly: 6
```
Unset fields get the defaults, so removing a line restores WEKA's default. Once the catalog is ready, the operator runs `weka catalog config update` with these five values and `pauseIngestion` (below), and again each time one of them changes in the spec. WEKA needs at least one tier above 0 and at most 32 access points in total; admission rejects anything else (`cluster_catalog_retention`). Any other value WEKA refuses leaves `CatalogConfigured` False with WEKA's message. A value set with the WEKA CLI is not detected: it stays until the next change in the spec, which overwrites it.

## Status and troubleshooting
Three conditions on `WekaCluster.status.conditions`:

| Condition | True when |
|---|---|
| `CatalogClusterCreated` | the operator issued the create, or the catalog exists in WEKA |
| `CatalogClusterReady` | every catalog host has its memory up and fully mapped |
| `CatalogConfigured` | the index interval, retention and `pauseIngestion` in the spec were applied |

While one is False, its message says what is missing:

| Message | Meaning and action |
|---|---|
| image `<x>` does not support catalog v2 | The image lacks the catalog capability. Upgrade the image. Pods are not resized meanwhile. |
| N data-services pods need the catalog size; turn on pod rotation | Pods are outdated and rotation is off. Turn on `spec.overrides.podRotation`. |
| waiting for rotation of N data-services pods | Rotation is in progress. If it does not clear and the pod already has the +16 GiB, delete that pod. |
| `<pod>` Pending: `<reason>` | No node fits the larger pod. Free memory or add a node. |
| `<name>` has N cores; catalog needs 1 | Delete that WekaContainer so it is recreated with 1 core. Leave `dataServicesCores` unset: admission rejects lowering it to 1. |
| catalog needs at least 2 ready data-services containers, have N | Fewer than 2 data-services containers are Running with their DataService process up. It clears as they come up; the listed containers are the ones still missing. |
| waiting to retry the catalog create (once a minute) | WEKA refused the create (e.g. an upgrade is running) or the command failed (`CatalogCreateFailed` event). The operator retries once a minute. |
| catalog hosts not ready: `<host>` memory `<state>`/`<reason>`, `<mapped>`/`<target>` MiB mapped (k of n) | The catalog is created but a host is not up yet. It clears as hosts come up. |
| `CatalogConfigured` False with WEKA's text, e.g. "index-interval (8 days) must be between 1 hour and 7 days" | WEKA refused `indexInterval` or `retention`. Fix the value in the spec. WEKA also refuses turning indexing on while it upgrades; the operator retries. |

Once `CatalogClusterReady` is True it is not re-evaluated: a host that goes down later does not flip it back.

`CatalogClusterCreated` is reset only while `CatalogClusterReady` is False and WEKA reports no catalog. If the catalog is destroyed outside the operator after that, the operator does not recreate it: set `spec.catalog.enabled: false`, wait for `CatalogClusterCreated` to turn False, then enable it again.

## Per-filesystem indexing
Enabling the catalog does not index any filesystem. Indexing stays per filesystem and is the user's choice:
```
weka fs update <fs> --index-enabled
```

## Pause ingestion
```yaml
spec:
  catalog:
    enabled: true
    pauseIngestion: true   # default false
```
The operator turns catalog-wide indexing off: no filesystem is ingested, and the catalog and its data are kept. Set it back to false to resume; per-filesystem flags are unchanged.

## Image upgrade
During a rolling image upgrade WEKA aborts a running ingest and starts no new one until the upgrade ends; indexing then resumes by itself, on its normal schedule rather than immediately, and the next ingest covers the changes. To let a long ingest finish, wait for it before changing `image`.

A `spec.catalog` change made during the upgrade is completed after it, except `pauseIngestion: true`, which is applied at once. A change made together with `image` can take effect before the upgrade starts, including `enabled: false`, which deletes the catalog data.

Before restarting the data-services containers, the operator waits until WEKA has ended the aborted tasks (`WaitingForDataServices` event, naming the task). With `upgradeAllAtOnce` it skips this preparation, so a running ingest is not aborted first.

## Disable
Disabling destroys the catalog and deletes all its data:
```yaml
spec:
  catalog:
    enabled: false
```
The operator turns indexing off, deletes the catalog metadata, destroys the catalog and waits while WEKA finishes each step, with a `CatalogDestroying` event per step and `CatalogDestroyed` at the end. When `CatalogClusterCreated` is cleared the pods shrink and are rotated back down. The `.indexfs` filesystem is kept. To stop ingesting and keep the data, use `pauseIngestion` instead.

Pods stay large until the catalog is destroyed.

## Re-enable
Set `enabled: true` again. The existing `.indexfs` is reused and WEKA re-ingests the filesystems still flagged for indexing.

A re-enable during a disable stops it before the metadata is deleted. Once the delete has started, the data is gone.

## `dataServicesFeCores` is ignored
`spec.dynamicTemplate.dataServicesFeCores` is deprecated and ignored: it no longer changes data-services containers or admission, and manifests that set it still apply. A cluster whose spec got past admission with it unset or non-zero and `dataServicesContainers > 0` previously had data-services creation skipped; it now gets the containers its spec asks for.
