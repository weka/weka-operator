# Migrate to SSD Proxy v2

## Overview

Moves [drive-sharing](drive-sharing.md) nodes from ssdproxy v1 to v2 as part of the upgrade of
their tenant clusters to an image with ssdproxy v2 (5.1.50+ on 5.x, 6.2+ on 6.x). An image is v2
when its `ssd_proxy_vid_label_add` feature flag is set.

v1 and v2 do not mix on one node in either direction: a v2 drive container on a v1 proxy has its
drives `INACTIVE`, and a v1 drive container on a v2 proxy fails. So every tenant's drive container
on a node flips together with the node's proxy, and the drives a v1 proxy used must be re-signed
with erasure.

The migration is in place: each drive container keeps its WEKA container ID and ends on its
cluster's `spec.image`, on a v2 proxy, over re-signed drives. No drive container is recreated.

It is a **`WekaManualOperation`** (`migrate-to-ssdproxy-v2`), one node at a time, like
[rotate-ssdproxy](rotate-ssdproxy.md).

## How it fits into the upgrade

1. Set `spec.image` of every drive-sharing `WekaCluster` to a v2 image. Each cluster opens
   its drive upgrade phase.
2. A drive-sharing drive container not yet on the target image is held when its node's proxy still
   runs v1 (read from the proxy's `status.lastAppliedImage`) or its node has no proxy at the moment.
   While any drive container is held, the upgrade patches no drive container at all: the drive
   phase stays open and waits with `waiting for ssdproxy v2 on node X (run migrate-to-ssdproxy-v2)`
   or `waiting for the ssdproxy on node X`, one per held node, and records a `WaitingForSsdProxyV2`
   event on the `WekaCluster` (at most every 10 minutes). With `spec.overrides.upgradeAllAtOnce` the upgrade patches nothing
   either and waits with `unset upgradeAllAtOnce for the ssdproxy v1->v2 upgrade: ...`, followed by the
   same per-node reasons and under the same event reason: unset it for this upgrade.
3. Apply the operation. It flips the held nodes one at a time. A flipped container is on its cluster's
   image already, so it is no longer held. Once no node is held, the rest of the drive containers
   roll as usual and the upgrade moves on to computes.

Do not raise `clusterCapacity` in the same edit as the v2 image: new capacity cannot land on nodes
whose proxy is still v1, so the plan can turn infeasible until the migration is done.

Full-drives clusters need nothing: upgrade them to the v2 image first, then use
[migrate-to-drive-sharing](migrate-to-drive-sharing.md) to move them onto drive sharing.

## API

```yaml
apiVersion: weka.weka.io/v1alpha1
kind: WekaManualOperation
metadata:
  name: ssdproxy-v2
  namespace: weka-operator-system
spec:
  action: migrate-to-ssdproxy-v2
  payload:
    migrateToSsdProxyV2Payload: {}
```

| Field | Description |
|---|---|
| `nodeSelector` | Restrict to nodes with these labels. Empty = every node that has an ssdproxy. |
| `paused` | Stop starting new nodes; the in-flight node finishes. |
| `signOptions` | Options for the re-sign. `allowEraseWekaPartitions` is always forced on. |

There is no `driveTypeOverrides`: overrides set by an earlier sign-drives stay on the node, and the
re-sign applies them again.

There is no target image: each drive container is upgraded to its own `WekaCluster`'s
`spec.image`, which the gate requires to be v2.

When `SSD_PROXY_IMAGE_OVERRIDE` (`driveSharing.ssdProxy.imageOverride`) names an image without v2,
the operation fails terminally. If a node is already `InFlight`, its proxy is already deleted, so
the operation parks instead, naming that node, until the override is set to a v2 image or unset.

It refuses to run while another `rotate-ssdproxy`, `migrate-to-drive-sharing` or
`migrate-to-ssdproxy-v2` operation is not finished; all of them park until one is deleted. See
[cross-campaign exclusion](rotate-ssdproxy.md#design-note-cross-campaign-exclusion) for how a node
already `InFlight` is treated.

A node also parks, at the gate or in Deactivating, Resetting or Signing, while any `sign-drives`
`WekaPolicy`, shared or exclusive, has a `nodeSelector` that matches it: such a policy would re-sign
the node's drives in the middle of the migration. After the re-sign the check no longer applies, so
a policy cannot keep a node's tenants INACTIVE. Only the node at the gate or in flight is checked, so a policy matching
a node further down the list does not hold the current one. The parked reason names the policy.
Suspend matching sign-drives policies for the duration of the migration: delete them, or narrow their `nodeSelector` to nodes already done.

## Per node

Every node with an ssdproxy starts `Pending` and keeps its phase across reconciles; the rest go
`Pending` → `InFlight` → `Done`, in node-name order. Each sub-phase is persisted in `status.result`
before it acts, so a restarted operator resumes where it stopped.

1. **Gate** — the node starts only when all of these hold, otherwise it parks with the reason:
   - every drive-sharing `WekaCluster` targets a v2 image (the recreated proxy comes up on a
     tenant's cluster image); full-drives clusters are ignored;
   - no drive-sharing drive container on the node is being deleted;
   - every tenant with a drive container on the node has its drive upgrade phase open;
   - the [cross-cluster disruption gate](rotate-ssdproxy.md#the-cross-cluster-gate) passes;
   - every tenant has enough unprovisioned capacity to take out the drives of all its drive
     containers on the node together.

   The gate records each tenant's drive container, WEKA container ID and drive count, and the
   serials of the node's signed drives (those with a physical UUID) from
   `weka.io/weka-shared-drives`, leaving out drives blocked by `weka.io/blocked-drives` (serial) or
   `weka.io/blocked-drives-physical-uuids`, as allocation does: a blocked drive is not re-signed.
   A node that lists no signed drive is `Skipped` with `no signed drives to migrate`, and stays
   `Skipped`, unless it has drive-sharing drive containers: then it parks with `node X has drive
   containers but no signed shared drives; re-sign the node`.

   A node whose proxy already runs v2, or has no proxy any more, is `Skipped`; a proxy whose image
   flags cannot be read parks only that node. A node whose proxy has no drive-sharing drive container
   left goes from the gate straight to Resetting and Signing, and is `Done` after the re-sign:
   nothing recreates its proxy. It still waits for every drive-sharing `WekaCluster` to target a v2
   image, since the next tenant to land on it recreates the proxy on that tenant's cluster image.
   Any node, with or without tenants, parks with `clusters Y depend on the ssdproxy of node X but
   have no drive container on it` while a `WekaCluster` holds virtual drives the proxy reports
   without a drive container on the node, or when the proxy cannot be asked.
2. **Deactivating** — `weka cluster container deactivate` for every tenant's container on the
   node. WEKA moves the data off before the container goes `INACTIVE`, so no tenant drops below full
   protection.
3. **Resetting** — in this order, each step safe to repeat:
   - empties `weka.io/weka-shared-drives`, signed and unsigned entries alike, so nothing can
     allocate there and the proxy is not recreated;
   - clears `status.allocations.virtualDrives` on each container, so the operator has nothing to
     re-add and allocates from scratch after the re-sign, whatever
     `enableDynamicDriveScalingForSharedDrives` is set to. With the old annotation present, it would
     re-allocate from the stale physical UUIDs, hence the order. The node waits until the
     operator's node cache no longer shows the shared drives before clearing;
   - removes each container's drives from WEKA, skipping those already gone; a drive still
     `PHASING_OUT` is left alone and the node waits until it settles;
   - deletes the proxy `WekaContainer` and waits until it is gone. The old virtual drives go with
     the proxy and the erasing re-sign.
4. **Signing** — a child shared `sign-drives` operation re-signs every recorded serial with erasure,
   on the configured `SIGN_DRIVES_IMAGE`, with this operation's `tolerations`, `imagePullSecret` and
   `serviceAccountName`. The restored annotation lets the operator recreate the
   proxy on the cluster image.
5. **Upgrading** — patches each container's `spec.image` to its own cluster's `spec.image`, the same
   patch the rolling upgrade makes, and waits until each pod runs that image. If a cluster's
   `spec.image` no longer has v2, nothing is patched and the node parks with
   `cluster X spec.image Y is not ssdproxy v2`.
6. **Activating** — `weka cluster container activate` for each container that WEKA does not report
   `UP` or `DEGRADED` (a restarted container can report `DOWN` while still inactive). The operator
   never activates a container on its own, and a restarted `INACTIVE` container does not rejoin. A
   container on a v2 image allocates label-mode virtual drives on the v2 proxy, and the
   operator adds its drives once it is active.
7. **Verify** — the node is `Done` when every drive WEKA lists for each tenant's container is
   `ACTIVE` and there are at least as many as the container's `status.allocations.virtualDrives`
   after re-allocation (capacity-based sizing can change the count recorded at the gate), the proxy is `Running`/`READY` on a v2 image, every virtual drive has the VID
   the proxy returned, and the [recovery check](rotate-ssdproxy.md#the-cross-cluster-gate) passes.

A container gone from its WEKA cluster mid-flight parks the node: it could not be activated again.

## Placement while versions are mixed

While some nodes run v1 and others v2, the operator keeps new drive containers off nodes of the
wrong version:

- **Allocation** — a drive container allocates virtual drives only when the v2 flag of its
  `spec.image` matches the node's proxy (`status.lastAppliedImage`); otherwise it waits and records
  a throttled `SsdProxyVersionMismatch` Warning event on the container naming the node, both
  versions, and that the container must move or the node be migrated. The
  container side reads `spec.image`, so a container that the operation upgraded and activated gets
  its virtual drives before it is ready on the new image.
- **clusterCapacity planner** — a node offers no drive headroom for new placement when its proxy
  runs the other version, is being deleted, has not applied an image yet, or its version cannot be
  read (`cannot read ssdproxy version: <error>`). Nodes without a proxy stay eligible. While a
  proxy's version is still being fetched, planning waits. An infeasible plan names the nodes kept out
  only because their proxy is still v1: `N nodes skipped: ssdproxy v1, run migrate-to-ssdproxy-v2
  first (...)`, at most five by name.
- **Scheduling** — each proxy labels its node `weka.io/ssdproxy-version=v1|v2` from its running
  image (`spec.image` before its first run) and removes the label when it is deleted. A drive-sharing
  drive pod not yet bound to a node gets a required node affinity
  `weka.io/ssdproxy-version NotIn [<other version>]`, so nodes without a proxy stay eligible. The
  label is a hint for the scheduler only: no operator logic reads it, and a wrong label falls back to
  the allocation wait above. See the versions with
  `kubectl get nodes -L weka.io/ssdproxy-version`.

## Status

`status.result`:

| Field | Meaning |
|---|---|
| `total`, `done`, `currentNode` | Campaign progress. |
| `nodes[].phase` | `Pending`, `InFlight`, `Done` or `Skipped`. |
| `nodes[].subPhase` | The step above while `InFlight`. |
| `nodes[].reason` | Why the node is parked, refreshed every cycle. |
| `nodes[].serials`, `nodes[].tenants` | What the gate recorded. |
| `nodes[].signOp` | The child sign-drives operation. |
| `blocked` | Per-cluster verdicts of the last blocking disruption check. |
| `err` | Campaign-level reason, e.g. another proxy campaign is running. |

## Events

On the `WekaManualOperation`, action `MigrateToSsdProxyV2`:

| Reason | When |
|---|---|
| `SsdProxyV2MigrationStarted` | A node passed the gate. |
| `SsdProxyV2MigrationNodeComplete` | A node is `Done`. |
| `SsdProxyV2MigrationCampaignComplete` | Every node is `Done` or `Skipped`. |
| `SsdProxyV2MigrationBlocked` | A `Pending` node, or the campaign, has been parked for 15 minutes; repeats every 30. |
| `SsdProxyV2MigrationStalled` | An `InFlight` node has been parked for 5 minutes; repeats every 10. |

## Related

- [Rotate SSD Proxy](rotate-ssdproxy.md) — refuses any ssdproxy version change; for v1 → v2 it points here.
- [Migrate to Drive Sharing](migrate-to-drive-sharing.md)
- [Drive Sharing](drive-sharing.md)
