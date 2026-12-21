# Cluster Capacity (clusterCapacity)

`clusterCapacity` expresses a single, human-friendly **target usable capacity** for the whole
cluster (e.g. `"300TiB"`, `"8000GB"`). Instead of sizing each container by hand, the operator
translates that one target into drive containers spread across failure domains, sizes compute to
match, and **reconciles toward the target as it changes**.

Concretely, it lets you **drop the detailed sizing knobs** you would otherwise set in
`dynamicTemplate` — the container counts (`driveContainers`, `computeContainers`), per-container
cores (`driveCores`, `computeCores`), and the per-role hugepages (`driveHugepages` /
`driveHugepagesOffset`, `computeHugepages` / `computeHugepagesOffset`). The operator derives all of
them from the one target. You can still pin any of these by hand when you need to; see
[Explicit drive/compute sizing](#explicit-drivecompute-sizing).

It is a **drive-sharing capacity mode** — an alternative to the per-container `containerCapacity`
and the legacy `driveCapacity`/`numDrives` knobs described in the
[Drive Sharing guide](../operations/drive-sharing.md). Physical drives must be signed for proxy
(shared) mode first; see that guide for signing and the `ssdproxy` architecture. Once this planner
decides a per-container capacity, the underlying virtual drives are carved using the
[Virtual Drive Allocation Strategies](../operations/drive-sharing.md#virtual-drive-allocation-strategies)
(even distribution, with fit-to-physical fallback for heterogeneous physical drives).

This document is organized so each fact lives in exactly one place:

- **[Core concepts](#core-concepts)** — the quantities and caps every branch is built on.
- **[Rules that apply everywhere](#rules-that-apply-everywhere)** — the cross-cutting behaviors
  (CR-based accounting, deferral, applying a grow, never-shrink, even balance). The algorithm and
  examples reference these instead of restating them.
- **[The algorithm](#the-algorithm)** — the pure planning flow.
- **[Worked examples](#worked-examples)** — every case as **Input → Expected output**.

## Key properties

- **One target, not per-container.** You set `clusterCapacity`; the planner derives the drive
  container count (`driveContainers`), per-container capacity, cores (`driveCores`), and compute
  sizing (`computeContainers` / `computeCores`) — none of which need to appear in `dynamicTemplate`.
- **Two independent pools.** TLC and QLC are planned **independently**, so one pool can grow while
  the other is a no-op.
- **Stateless planning.** Every reconcile rebuilds the node inventory and re-derives the plan from
  current cluster state. Nothing is persisted between reconciles.
- **Growth creates new failure domains by default.** With
  `enableDynamicDriveScalingForSharedDrives: false` (the default) existing drive containers are
  **frozen** — a grow is satisfied by **creating new containers on fresh FDs**, never by extending
  what is already there. Extending existing containers in place (and the live/deferred grow behavior
  below) is **opt-in** via `enableDynamicDriveScalingForSharedDrives: true`. See
  [Growth in the default config](#growth-in-the-default-config-dynamic-scaling-disabled).
- **The operator does not own failure-domain identity.** Failure-domain (FD) identity is owned by
  Weka: in the default **AUTO mode** (no `spec.failureDomain`) **each host is its own FD**; in
  **label-based mode** (`spec.failureDomain` set) an FD is a group of hosts sharing a label value
  (it may span several hosts). The operator only places/grows drive capacity so it is spread as
  evenly as possible across **at least `minFdNum` failure domains** and is guaranteed to *land* on
  its target nodes (cores, hugepages, and memory all fit).
  When new containers at `minFdNum` failure domains would fail the per-type minimum below, the planner
  spreads the pool that is **not** short over more failure domains (smaller containers need fewer cores),
  then both pools (the short type can drop one of its own cores too), then the short pool alone (when the
  other pool's extra failure domains can't hold its share), each up to the failure domains it can use,
  before reporting infeasible. A container refused for its cores (the per-container limit, or a
  `driveCores` pin too small for it) is retried too: the other pool first when its own type would also be
  short, else, for a container with both types, the pool that needs more of its cores first (spreading the
  other would take that type below its per-type minimum sooner), then both pools, then the other pool
  alone. A container refused for its node, or short on its total capacity or number of drives, has both
  pools spread, then each pool alone. More failure domains can also move a pool onto other hosts, so this
  is tried even when a container already has one core per drive type or `driveCores` is pinned. Counts up
  to three times `minFdNum` are tried: each is a whole plan, and an infeasible plan is replanned on every
  reconcile. An explicit `driveContainers` is never changed, and a pinned `driveCores` above
  `maxCoresPerContainer` is refused without retrying.

**Mutual exclusivity & protection floor (enforced at admission):** `clusterCapacity` cannot be
combined with `containerCapacity`, `numDrives`, or `driveCapacity` (CEL). It also requires
`stripeWidth >= 3`, `redundancyLevel >= 2`, `hotSpare >= 0` (hot spare optional; the
`clusterCapacityProtection` webhook), because the FD spread is derived from these. QLC-only is not allowed
(`driveTypesRatio.tlc > 0` is required).

## Basic example

```yaml
apiVersion: weka.weka.io/v1alpha1
kind: WekaCluster
metadata:
  name: cluster-large
  namespace: default
spec:
  image: quay.io/weka.io/weka-in-container:WEKA_VERSION
  imagePullSecret: quay-io-secret
  driversDistService: https://weka-drivers-dist.weka-operator-system.svc.cluster.local:60002
  template: dynamic
  stripeWidth: 16
  redundancyLevel: 4
  hotSpare: 1
  dynamicTemplate:
    clusterCapacity: "300TiB"   # target usable capacity
    driveTypesRatio:
      tlc: 1
      qlc: 10
  nodeSelector:
    weka.io/supports-backends: "true"
  network:
    deviceSubnets:
    - 10.100.0.0/16
```

### Unit handling

The suffix determines the base; suffixes are case-insensitive. `"8000GB"` and `"8000GiB"` are
**not** equivalent.

| Suffix | Base | Example | Result |
|--------|------|---------|--------|
| `GiB`/`Gi`, `TiB`/`Ti`, … | Binary (1024) | `"8000GiB"` | 8000 GiB |
| `GB`, `TB`, `MB`, … | Decimal (1000) | `"8000GB"` | ≈ 7450 GiB |
| Bare unit (`g`, `t`, …) | Binary (backward compatible) | `"8000g"` | 8000 GiB |

## Core concepts

These quantities are recomputed **statelessly, per pool (TLC and QLC independently)** on every
reconcile. They are referenced throughout the algorithm and examples.

| Quantity | Formula | Notes |
|---|---|---|
| `minFdNum` | `stripeWidth + redundancyLevel + hotSpare` | Minimum failure domains capacity must spread across. |
| `rawCapacity` | `clusterCapacity × minFdNum / stripeWidth ÷ 0.9` | Usable target inflated to raw: protection overhead (`minFdNum / stripeWidth`) **and** a ~10% usable reserve (`÷ 0.9`), so ~90% of raw is usable. |
| `tlcRaw`, `qlcRaw` | `rawCapacity` split by `driveTypesRatio` (Helm `driveSharing.driveTypesRatio` when unset) | Per-pool raw targets, planned independently. |
| `current` | Σ this pool's capacity over this cluster's healthy drive containers | What the cluster already has, this pool. |
| `delta` | `desiredRaw − current` | Drives the planning branch. **Sign and the deadband** select grow / no-op / shrink — a positive `delta` within `capacityDeadbandFraction` (default 5%) of `desiredRaw` is also a no-op. |

Fixed caps and floors:

- **10% usable reserve.** On top of the protection inflation, `rawCapacity` divides by `0.9`, keeping
  ~10% of raw as reserve so the usable target is ~90% of raw.
- **Per-core capacity caps** (defaults): TLC ≈ 5 TiB/core, QLC ≈ 50 TiB/core. A container's cores =
  `ceil(tlc / tlcPerCore) + ceil(qlc / qlcPerCore)`, at least 1.
- **Per-container core cap: 19** (`capacityPlannerConstraints.maxCoresPerContainer`). A weka container holds at
  most 19 cores. A per-container capacity that would need more makes the pool **infeasible** — raise
  `driveContainers` (smaller per-container shares) or lower `clusterCapacity`. The same cap bounds
  compute containers, and a pinned `driveCores`/`computeCores` above it is rejected at admission by the
  `cluster_cores_per_container_limit` policy (Error strict / Warn relaxed).
- **MinChunk = 384 GiB.** No new drive container (and no per-FD share) is created below this floor.
- **Mixed containers are emergent.** A node selected by both the TLC and QLC passes carries a
  single container with both drive types ("mixed"); a node selected by one pass stays pure. The
  mixed count is the *overlap* of the two pools' node selections — never targeted directly.

## Rules that apply everywhere

Every branch of the algorithm and every example below obeys these. They are stated here **once**;
elsewhere you will see a pointer back to this section rather than a repeat.

- **Accounting is CR-based, not pod-based.** `current` is the sum of this cluster's healthy drive
  **WekaContainer CRs'** recorded capacity, and the existing failure-domain set comes from each CR's
  `Status.NodeAffinity` — neither depends on whether a pod is running. **Deleting a pod is not a
  capacity change:** the CR (its capacity and node affinity) persists, so the plan is unchanged and
  the container controller simply recreates the pod. Only deleting the **CR** changes the plan (a
  CR's `Status.NodeAffinity` is cleared only if its node itself is removed). See
  [Deletion and replanning](#deletion-and-replanning).

- **Deferral guard — `ClusterCapacityDeferred`.** While any drive container is **alive but never
  scheduled** (`Status.NodeAffinity == ""` and carrying drive capacity — typically one the planner just
  *created* during a grow whose pod hasn't landed; a container that is being deleted is ignored), it counts
  toward `current` but is **not yet** in the growable FD set. Planning against that incomplete snapshot would grow-only
  **concentrate** the fixed total onto the already-placed FDs, so the operator emits
  `ClusterCapacityDeferred` and returns a no-op, retrying until it lands. Routine pod deletion never
  triggers this. The same event also reports a plan that only waits for a deleted drive container
  (its **CR** deleted) to finish leaving the node the plan needs: the event is emitted instead of
  `ClusterCapacityInfeasible` when the plan would succeed with those nodes freed, and the retry is every 15s — see [§R1](#deletion-and-replanning).

- **Applying a grow — depends on `enableDynamicDriveScalingForSharedDrives`.** **By default
  (`false`) existing containers are never grown in place** — every grow lands on **new** containers
  on fresh FDs (see [Growth in the default config](#growth-in-the-default-config-dynamic-scaling-disabled)),
  so none of the live/deferred mechanics below apply. **When the flag is opted into (`true`)**,
  growing an existing container adds virtual drives **live** when the increase fits the container's
  current cores/hugepages (a drive *capacity*-only increase). A grow never lowers a container's cores: it
  keeps the larger of its current count and the count it needs (from its capacity, or a pinned
  `driveCores`). Every grow adds at least one whole
  384 GiB virtual drive of each type it grows, the smallest the allocator adds: a smaller grow is rounded up,
  which can exceed `maxOverProvisionFraction` and leave failure domains unequal by less than one drive per
  container, and the plan is refused
  when the host has no room for a whole drive. A grow that needs more drive slots
  than its cores give (see [Fitting the disks](#fitting-the-disks)) gets more cores. A grow
  that needs **more cores or hugepages** is **deferred** — the operator writes the new spec, the container
  sets `status.podOutdated` and emits `PodOutdated`, and the pod is replaced when
  [pod rotation](../operations/pod-rotation.md) is enabled, otherwise only after you **manually terminate the
  pod**. Terminate pods **one at a time**, letting
  each return to `Running`, to keep enough live FDs; when a grow bumps both compute and drive cores,
  terminate the **compute** pod(s) first, then the drive pod(s).

- **Usable capacity per pool is gated by the smallest failure domain.** A failure domain smaller
  than the rest adds raw capacity but **zero usable capacity** — usable is bounded by the minimum
  per-FD size across the pool. Therefore the planner creates `k` equal new failure domains of
  `ceil(delta / k)` each (Step A), at least MinChunk and at most `ceil(desiredRaw / minFdNum)`; the
  smallest existing per-FD capacity `T0` (floored at MinChunk) only bounds how many are created and the
  uniform level an in-place grow raises the existing FDs to (Step B). A candidate node that cannot hold
  the new FD's size is never opened, and no sub-MinChunk FD is ever created. The uniform-FD rule is
  unconditional.

- **Never auto-shrink.** Lowering the target (or shifting `driveTypesRatio` away from a type) is a
  **no-op**; when the resulting over-provision exceeds `maxOverProvisionFraction` it emits
  `ClusterCapacityShrink` telling you to delete WekaContainers manually (a smaller, in-cap overage —
  e.g. the create-new rounding over-provision — stays silent). The operator never deletes or shrinks a
  container on its own.

- **Balance is per FD, always uniform.** The divisor is always the **distinct FD count**, never the
  container count, and every FD is sized to the **same per-FD chunk `T`**. A create/grow lands on the
  **fewest FDs that tile evenly** — `minFdNum` when nodes are uniform, more only when a smaller per-FD
  share is needed to fit every chosen FD's ceiling, or when `driveContainers` pins the count. There is
  no ceiling-capped uneven fill: if no uniform `(N, T)` reaches the target the pool is **infeasible**
  (or, for a growth that a dwarfed legacy FD would cap, the [heterogeneous fallback](#the-algorithm)
  lays a fresh uniform set and flags the old FDs deletable). In **label-based mode** an FD groups
  several hosts: the planner sums their capacity toward one FD target and grows them together
  (best-effort, gated by real headroom).

## The algorithm

### Orchestration

```
planClusterCapacity():                         # stateless — recomputed from scratch every reconcile
    if any drive container is alive-but-unscheduled:  emit ClusterCapacityDeferred; no-op   # §Rules
    inventory   = perNodeHeadroom()            # allocatable − EVERY weka container on the node:
                                               # OTHER clusters' AND this cluster's own, all modes
                                               # (drives + compute + ssdproxy) charged in one pass →
                                               # new drive FDs already avoid compute-saturated nodes
    minFdNum    = stripeWidth + redundancyLevel + hotSpare
    rawCapacity = clusterCapacity * minFdNum / stripeWidth
    tlcRaw, qlcRaw = splitByRatio(rawCapacity, driveTypesRatio)

    planPool(TLC, tlcRaw, inventory)           # the two pools are planned INDEPENDENTLY:
    planPool(QLC, qlcRaw, inventory)           # one may grow while the other is a no-op
    mergeColocatedPoolsIntoMixedContainers()   # a node picked by both passes → one mixed container

    totalTlcDriveCores = sum(TLC cores of planned drive containers)
    totalQlcDriveCores = sum(QLC cores of planned drive containers)
    requiredComputeCores = max(totalTlcDriveCores + totalQlcDriveCores,          # hard 1:1 floor
                               ceil(tlcRatio*totalTlcDriveCores + qlcRatio*totalQlcDriveCores))
    planCompute(requiredComputeCores, inventory)  # sized on POST-drive headroom

    if plan.infeasible:
        if feasible with draining nodes counted:  emit ClusterCapacityDeferred; requeue 15s   # §R1
        else:                                     emit ClusterCapacityInfeasible; requeue
        # either way: create / grow NOTHING
    else:
        apply(growInPlace + createNew); emit per-decision events   # ClusterCapacityPlanned on success
```

### Per-pool planning

The whole pool plan reduces to one rule — **build uniform failure domains, or declare infeasible** —
expressed with two primitives:

- **`selectUniform`** picks the per-FD chunk `T` and FD count `N`. It is uniform-or-infeasible: if no
  `(N, T)` tiles the candidate FDs evenly up to the target, the pool is infeasible.
- **`placeUniform`** makes each chosen FD hold **exactly `T`**, split evenly across the FD's member
  hosts. Per host it **grows** the existing container (same-pool top-up, or cross-pool conversion of
  a TLC-only or QLC-only container to mixed) or **creates** a new one. An FD that cannot reach `T` is rolled back and skipped — never
  left sub-`T`. A candidate FD counts only if every member host can hold its even share of `T`; a
  multi-host FD's total free space is not enough. When that refuses the plan, it is planned once more
  counting each FD by its hosts' total free space: an FD that cannot split `T` is rolled back, and the
  plan is used if the other FDs still cover the target within `capacityDeadbandFraction`.
- A host is screened as a candidate as if it needed a new container's base (management core and base
  memory), also when it already holds, or gets in the same plan, a drive container of this cluster that the
  pool would join. On a host whose CPU or memory fits only one base, the second pool then goes to other
  hosts, or the plan is refused, although placement itself would charge no second base.

```
planPool(pool, desiredRaw, inventory):                 # pool is TLC or QLC, planned independently
    current = Σ pool capacity over this cluster's healthy drive containers
    delta   = desiredRaw - current
    if delta < 0:  return  # never auto-shrink; emit ClusterCapacityShrink only if current-desiredRaw > maxOverProvisionFraction*desiredRaw (else silent)
    if delta == 0: return  # nothing to do

    # Heterogeneous fallback (driveContainers NOT pinned): when a fresh per-FD chunk ceil(delta/minFdNum)
    # would DWARF the existing FDs — chunk >= imbalanceFactor(8.0) × existing per-FD average — the tiny
    # FDs would cap the uniform level. Abandon them: lay a fresh uniform set on nodes free of this pool
    # (placeUniform over selectUniform), leave the old containers running, emit ClusterCapacityHeterogeneousGrowth
    # ("delete them once data migrates"). Falls through to the cases below if no fresh set reaches target.

    # Otherwise place ONE uniform set — only the choice of T differs:
    #   driveContainers pinned   → T = ceil(desiredRaw / this pool's pinned FDs)  # over existing + new FDs
    #   pool already has FDs      → planPoolUniformIncrease (pin T0 = smallest existing chunk; see below)
    #   greenfield (no FD yet)    → selectUniform free-picks the smallest N >= minFdNum that tiles evenly
    # placeUniform realizes T (grow existing below T, create the rest). On a shared node it CONVERTS an
    # existing OTHER-pool container to mixed (e.g. adding QLC to a TLC-only node).
    # No (N, T) tiles uniformly up to the target → ClusterCapacityInfeasible (create/grow nothing).
```

**Uniform-increase policy** (pool already has ≥1 FD, count not pinned). To avoid resizing existing
containers, the planner prefers **creating `k` equal new FDs** over growing, using as few as possible but
never fewer than needed to restore `minFdNum`. A new FD may be as large as `ceil(desiredRaw / minFdNum)`, the
size the planner creates FDs at, so a lost FD is recreated at its original size.

```
planPoolUniformIncrease(pool, desiredRaw, existingDrives, cons):
    T0 = max(MinChunk, smallest existing per-FD capacity)

    # --- Step A: create k new FDs of ceil(delta / k) each (preferred, no spec edits) ---
    ceiling = ceil(desiredRaw / minFdNum)
    missing = minFdNum - numExisting
    for k in max(1, missing, ceil(delta / ceiling)) .. min(max(ceil(delta / T0), missing), spare nodes):
        size = max(MinChunk, ceil(delta / k))
        if size <= ceiling AND k spare nodes each hold size AND k*size - delta <= maxOverProvisionFraction*desiredRaw
           AND (size <= largest existing FD OR no imbalance):
            create k new FDs at size; emit ClusterCapacityOverProvisioned if k*size > delta; return

    # --- Step B: raise the uniform level (ONLY when enableDynamicDriveScalingForSharedDrives is ON) ---
    # smallest N >= max(minFdNum, numExisting) and level L >= T0 where: kFresh = N-numExisting spare nodes
    # hold L, every existing FD can reach L, and existingReach(L) + kFresh*L covers desiredRaw within the
    # over-provision cap. Grow every below-L existing FD to L and create kFresh new FDs at L.
    # Gate: (L - T0)/T0 >= minGrowthFraction, else the grow is too small → infeasible.

    # --- Step C: infeasible ---
    # No spare node at T0 AND (scaling is OFF, or no (N, L) clears coverage + the minGrowthFraction gate)
    # → ClusterCapacityInfeasible.
```

Existing FDs are never shrunk; over-sized anchors stay at their current level (only below-`L` FDs are
raised in Step B). The grow step edits container specs — see [§Rules](#rules-that-apply-everywhere) for
live-vs-deferred mechanics. With `enableDynamicDriveScalingForSharedDrives: false` (the default) Step B is
unavailable, so a raise is met entirely by Step A (new FDs) or is infeasible.

### Node feasibility (the fit gate)

A node can host a new container — or absorb an in-place extension — only if it has enough of **all
of**: drive capacity of that type, CPU cores, **hugepages including the per-core DPDK base**, and
**memory/RSS**. Every figure is **net of** what other clusters and this cluster's own containers
already consume on the node: an existing container is charged what its pod requests (its actual cores,
extra cores, hugepages and memory), or what its capacity needs if that is more. If a node can't fit, the
planner records the binding reason (e.g. "node X: hugepages short by N MiB").

The planner charges a new container what its pod will request, with the same functions the pod is built
from:

| Coefficient | Value | Used for |
|---|---|---|
| hugepages per drive core | 1600 MiB **+ DPDK base/core**, or the template's `driveHugepages` per container when set | drive node fit |
| DPDK base memory per core | 64 MiB default, per-role (overridable via `DpdkBaseMemoryMb`) | added to drive **and** compute hugepage reservation |
| drive pod memory | 8000 + 3000 × (cores + `driveExtraCores`) MiB + `additionalMemory.drive` | drive node fit |
| compute pod memory | 6700 + 5200 × (cores + `computeExtraCores`) MiB + `additionalMemory.compute` | compute node fit |
| CPU | the pod's request for its cores plus `driveExtraCores` / `computeExtraCores` and the management core | drive and compute node fit |
| compute hugepages | capacity-based, or the template's `computeHugepages` when set | compute node fit |

A node's **headroom for a pool** is the **minimum** of: remaining drive capacity; cores × per-core
capacity; hugepages ÷ (1600 + DPDK base/core) × per-core capacity; and (memory − base) ÷ 3000 ×
per-core capacity — each net of other and own consumption, where a new container's base is its pod
memory without data cores (and its CPU base includes its extra cores). A `driveHugepages` smaller than a
container's cores need (1600 + DPDK base per core, whether its capacity, a pinned `driveCores` or its drive
slots set them) refuses that container: its pod would run with too few hugepages.

#### Fitting the disks

The allocator splits a container's capacity into virtual drives under three rules: each drive sits on one
disk, each is at least 384 GiB, and a container holds at most `maxVirtualDrivesPerCore` (8) drives per core,
counting the drives it already has. A node's capacity counts only disks with at least 384 GiB free, and for
every container it creates or grows the planner runs the allocator's own split on the node's free space per
disk (the same code the allocator allocates with):

- a split that fits only with more drive slots gets more cores, up to `maxCoresPerContainer` (a pinned
  `driveCores` is never raised and is refused instead);
- a split that doesn't fit at all refuses the plan with the node, the capacity and each disk's free space.

While an allocation on a node is still in progress (a container's spec is ahead of its virtual drives), the
node's disks are not known yet, and its containers are checked on its total free capacity only. Reserving the same `1600 + DPDK base`
per core that `GetContainerHugepages` requests keeps the fit-gate aligned with the scheduler's real
`hugepages-2Mi` request (otherwise pools would co-locate and the scheduler would reject them with
*Insufficient hugepages-2Mi*).

### Compute sizing

Compute is sized **after drive placement**, from `requiredComputeCores`, bounded by the **real
post-drive per-node core, hugepage and memory headroom**.

`requiredComputeCores` is a **configurable ratio over the drive cores with a hard 1:1 floor**:

```
requiredComputeCores = max(
    totalTlcDriveCores + totalQlcDriveCores,                                  # hard floor: never < 1:1
    ceil(computeToTlcDriveCoreRatio × totalTlcDriveCores
       + computeToQlcDriveCoreRatio × totalQlcDriveCores)                     # the configured ratio
)
```

| Setting | Default | Meaning |
|---|---|---|
| `capacityPlannerConstraints.driveSharing.computeToTlcDriveCoreRatio` | `1.0` | Compute cores wanted per TLC drive core |
| `capacityPlannerConstraints.driveSharing.computeToQlcDriveCoreRatio` | `0.0` | Compute cores wanted per QLC drive core |

At the defaults the ratio term equals `totalTlcDriveCores` for a TLC-only cluster. The **floor counts
QLC drive cores too**, so a mixed TLC/QLC cluster requires at least
one compute core per drive core of *either* type — raising a ratio above 1.0 asks for more, but no
setting can ever take the plan below 1:1. Full-drives mode uses the same function with its own ratio
(default **2.0**); see [Act As Daemonset](act-as-daemonset.md#sizing).

Compute
carries its **own** role node selector (`roleNodeSelector.compute`, falling back to the cluster
`nodeSelector`; empty matches all nodes), so the compute pool may differ from the drive nodes and
may include **diskless** nodes. On a node shared by both roles, compute draws from the
cores/hugepages left **after** drives; a diskless compute node contributes its full headroom. Each
new compute container is **node-pinned** (best-fit on post-drive headroom) so it never lands where
it cannot host both drives and compute — which also means a pinned node that later can't schedule it
is handled by the stuck-node GC (see [`UnschedulableComputeContainer`](#events)). A compute core/hugepage
change applies per
[§Rules](#rules-that-apply-everywhere) (deferred until you manually terminate the pod or pod rotation recreates it).

Each compute container's **hugepages** reservation is capacity-based, not a fixed per-core amount —
`hugepagesFor(count, cores)` below:

1. `capacityBased = (tlcRawGiB×1024/hugepagesTlcRatio + qlcRawGiB×1024/hugepagesQlcRatio) / count` MiB
   — the cluster's raw TLC/QLC capacity, converted to a hugepages budget and shared evenly across the
   `count` compute containers (defaults `hugepagesTlcRatio = 1000`, `hugepagesQlcRatio = 6000`).
2. `hp = max(capacityBased + 1700×cores, 3000×cores)` — a 3000 MiB/core floor, or `capacityBased` plus
   1700 MiB/core once capacity dominates.
3. Round `hp` up to even.
4. Cap at `computeMaxHugepagesMiB` (default `360000` MiB) if set.
5. `hp += computeDpdkPerCoreMiB × cores` (default 64 MiB/core, per-role override via
   `spec.overrides.dpdkBaseMemoryMb.compute`).

Because `capacityBased` divides by `count`, `hugepagesFor` **strictly decreases per container as
`count` grows** — the reason the auto scan below only ever needs to search upward.

```
planCompute(requiredComputeCores, inventory):         # t = requiredComputeCores (ratio + 1:1 floor)
    nodes        = compute-selector nodes with post-drive, post-existing-compute headroom
    coreHeadroom = [coresFree(n) for n in nodes]                    # cores dimension
    hugepagesMiB = [hugepagesFree(n) for n in nodes]                # MiB dimension; a node already
                                                                     # hosting existing compute is exempt
                                                                     # here (unbounded) — its current
                                                                     # charge is handled by grow/freeze
                                                                     # in step (2), not by this scan
    floor        = minFdNum

    hugepagesFor(count, cores)   # capacity share (÷ count) + a per-core term — STRICTLY DECREASES as
                                 # count grows, so a larger n never needs more hugepages/container

    # ---- (1) Derive the (count, cores) target — IDENTICAL for greenfield and grow ----
    if computeContainers set and computeCores set:     # honored as-is
        count, cores = computeContainers, computeCores
        perContainerCap = topNMin(coreHeadroom, count, maxCoresPerContainer)  # best `count` nodes, jointly
        infeasible if cores > perContainerCap or count*cores < t or count > len(nodes)
        infeasible if fewer than `count` nodes have >= cores AND >= hugepagesFor(count, cores) MiB
    elif computeCores set:
        cores = computeCores
        count = max(floor, ceil(t / cores));  infeasible if count > len(nodes)
        perContainerCap = topNMin(coreHeadroom, count, maxCoresPerContainer)
        infeasible if cores > perContainerCap
        infeasible if fewer than `count` nodes have >= cores AND >= hugepagesFor(count, cores) MiB
    elif computeContainers set:
        count = computeContainers;  infeasible if count > len(nodes)
        cores = max(1, ceil(t / count))
    else:                                # both auto → fewest containers that actually FIT (cores AND hugepages)
        for n in floor..len(nodes):                             # scan n UPWARD only — never down
            c  = max(1, ceil(t / n))
            if topNMin(coreHeadroom, n, maxCoresPerContainer) < c: continue   # cores don't fit at this n
            if nodesFitting(coreHeadroom, hugepagesMiB, c, hugepagesFor(n, c), maxCoresPerContainer) < n:
                continue                                                       # hugepages don't fit at this n
            count, cores = n, c;  break
        infeasible if no n up to len(nodes) satisfies both dimensions

    # ---- (2) Apply target — grow in place first, freeze where the node is full, then fill ----
    for ec in existingCompute pinned to a node:
        coresDelta, hpDelta = cores - ec.cores, hugepagesFor(count, cores) - ec.hugepagesMiB
        if node has headroom for coresDelta cores AND hpDelta MiB:  growInPlace(ec -> cores)  # deferred, §Rules
        else:                                                       freeze(ec at ec.cores)    # no disruption

    shortfall   = count*cores - sum(cores existing computes now supply)
    fitNodes    = free nodes with headroom >= cores AND >= hugepagesFor(count, cores) MiB,
                  ordered for FD SPREAD (fresh FDs first)
    nNew        = ceil(shortfall / cores)
    if nNew > len(fitNodes):                  plan.infeasible = "not enough free compute nodes"
    while distinctFDs(covered ∪ fitNodes[:nNew]) < minFdNum and nNew < len(fitNodes): nNew += 1
    if distinctFDs(covered ∪ fitNodes[:nNew]) < minFdNum: plan.infeasible = "compute spans < minFdNum FDs"
    else: place shortfall as nNew uniformly-balanced containers, one per node (each <= cores, >=1 core)
```

| `computeContainers` | `computeCores` | Resulting count | Cores/container |
|---|---|---|---|
| unset | unset | smallest `n` (scanned upward from `floor`) where the best `n` nodes jointly fit `ceil(t/n)` cores **and** `n` nodes hold `hugepagesFor(n, ceil(t/n))` — **fewest containers that actually fit** | `max(1, ceil(t / count))` |
| unset | set | `max(floor, ceil(t / cores))` | `cores`; **infeasible** if `cores > perContainerCap`, or fewer than `count` nodes hold `hugepagesFor(count, cores)` MiB |
| set | unset | honored (**infeasible** if `> compute-node count`) | `max(1, ceil(t / count))` |
| set | set | honored | `computeCores`; **infeasible** if `count×cores < t`, exceeds per-node core headroom, or fewer than `count` nodes hold `hugepagesFor(count, cores)` MiB |

- **`floor = minFdNum`** (one above Weka's `stripeWidth + redundancyLevel` minimum) leaves headroom
  to delete/recreate a single compute pod without dropping below Weka's minimum.
- **Why minimize the count.** Sizing each container as wide as headroom allows yields a few wide
  containers instead of many single-core ones — the fewest containers that actually fit **both**
  the core and hugepages dimensions, not just cores.

  Worked example. Target **200 TiB usable**, 3/2/1, TLC-only, across **14 candidate nodes of 60 TiB
  each**. The node size matters and must be stated: `t` is the sum of each drive container's
  *individually rounded* core count, so the same capacity target yields a different `t` depending on how
  many containers it is split across.
  - Raw target for 200 TiB usable at 3/2/1 = `204800 × (3+2+1)/3 / 0.9` ≈ **455111 GiB** (444.4 TiB) — note
    the `hotSpare` term is in the numerator and there is a further `/0.9` usable reserve.
  - The planner places **8 drive containers of 56889 GiB**, each `ceil(56889 / 5120)` = **12 cores** ⇒
    `t` = **96** (TLC-only, so `requiredComputeCores` = `max(96, 1.0 × 96)` = 96). (The aggregate floor
    is `ceil(455111 / 5120)` = 89; per-container rounding lifts it.)
  - Compute then scans upward for the fewest containers that fit. With `floor = minFdNum = 6` the scan
    starts at `n = 6`, giving `ceil(96/6)` = **16 cores** — within `maxCoresPerContainer = 19` ⇒
    **6 × 16**, not 96 single-core containers — provided each of those 6 nodes also has `hugepagesFor(6, 16)` free. If it did not, the
    scan would continue to a larger `n` (more, smaller containers, and a smaller per-container
    `hugepagesFor` share) rather than fail outright.

  Change the node size and `t` moves with the container split — e.g. 14 containers of 32508 GiB each
  would give `ceil(32508/5120)` = 7 cores ⇒ `t` = 98. Quote `t` only alongside the node layout it came
  from; `weka-capacity plan --new-cluster` prints the actual figures for a given fleet.
- **FD diversity (label mode).** The layout must span **≥ `minFdNum` distinct FDs**, not just
  nodes; the planner orders free nodes fresh-FD-first and extends the count until the span is met,
  failing fast if it cannot.

### Growth in the default config (dynamic scaling disabled)

`enableDynamicDriveScalingForSharedDrives: false` is **the default**. With this setting, in-place
growth of existing containers is not allowed, so the uniform-increase path (Step B) is unavailable.
The planner covers a capacity increase exclusively via **Step A: creating new FDs at the uniform
per-FD chunk `T`**. If no spare node has headroom `≥ T`, the plan is **infeasible** — `ClusterCapacityInfeasible`
fires and nothing is created or grown. Add a node (or wait for a draining node to free), then the
planner places a clean new FD.

The [heterogeneous fallback](#the-algorithm) still applies in the default config (it only **creates**
fresh FDs — it never grows existing containers): when a fresh per-FD chunk would dwarf the existing FDs
it lays a fresh uniform set on spare nodes and flags the old FDs deletable. Opt into
`enableDynamicDriveScalingForSharedDrives: true` to additionally allow Step B (the in-place uniform grow
on the uniform-increase path).

## Worked examples

Small round numbers for clarity. Unless noted, all use **SW=3, RL=2, HS=1 ⇒ minFdNum = 6**, so
`rawCapacity = 2 × usable`; per-core caps TLC ≈ 5 TiB/core, QLC ≈ 50 TiB/core. *For round numbers the
examples use the simplified `rawCapacity = usable × minFdNum / stripeWidth` and omit the 10% usable
reserve (`÷ 0.9`) from [Core concepts](#core-concepts); real raw is ~11% higher. The reserve does not
change the placement logic these examples illustrate (FD count, uniform tiling, fallback).* Each example states
its **Input** (hardware + spec + current state) and the planner's **Expected output** (the
grow/create plan + events). Behaviors marked "deferred", "live", "no-op shrink", or "deferred
planning" are defined once in [§Rules](#rules-that-apply-everywhere).

### Greenfield (initial create)

**A — Homogeneous, TLC-only.**

*Input:* 6 nodes × 100 TiB TLC. `clusterCapacity: 90TiB`, TLC-only ⇒ rawTLC 180. No existing
containers.

*Expected output:*

| Node | Avail TLC | Plan |
|---|---|---|
| n1…n6 | 100 TiB | **CREATE** TLC **30 TiB** each (180 / 6) |

Uniform nodes ⇒ the even 30 TiB share clears every ceiling at `minFdNum` ⇒ exactly 6 FDs.

**A′ — Heterogeneous, add an FD to stay uniform.**

*Input:* 2 nodes × 100 TiB + 5 nodes × 64 TiB. `clusterCapacity: 210TiB` ⇒ rawTLC 420. Greenfield.

*Expected output:* **CREATE** **7 × 60 TiB** (one per FD).

| Try | Even share `⌈420/N⌉` | Fits every chosen ceiling? | Decision |
|---|---|---|---|
| N = 6 | 70 TiB | ✗ (64 TiB nodes can't hold 70) | add an FD |
| N = 7 | **60 TiB** | ✓ (≤ 64 and ≤ 100) | **CREATE** 7 × **60 TiB** |

`selectUniform` requires **every** chosen FD to hold the even share, so N = 6 (70 TiB share) is
rejected — the 64 TiB nodes can't hold 70. Growing to N = 7 lowers the share to 60 TiB, which clears
every ceiling, so all 7 FDs are equal. (Had no `N` produced a uniform fit, the pool would be
**infeasible** — never a ceiling-capped uneven fill.)

**B — TLC+QLC, fail-fast on too few QLC FDs.**

*Input:* `clusterCapacity: 90TiB`, ratio 1:2 ⇒ tlcRaw 60, qlcRaw 120. 6 TLC-capable nodes (100 TiB
TLC) and only **5** QLC-capable nodes (100 TiB QLC). Greenfield.

*Expected output:*

| Pool | Desired | FDs available | Plan |
|---|---|---|---|
| TLC | 60 (6 × 10 TiB) | 6 | would **CREATE** 6 × 10 TiB |
| QLC | 120 (6 × 20 TiB) | **5** of 6 | **infeasible** ⇒ `ClusterCapacityInfeasible` ("QLC: only 5 of 6 required failure domains have capacity") |

Each pool needs 6 FDs = minFdNum; QLC is short one ⇒ fail-fast, **nothing created**.

**B′ — Mixed as emergent overlap.**

*Input:* `clusterCapacity: 120TiB`, ratio 1:3 ⇒ tlcRaw 60, qlcRaw 180; each pool wants 6 FDs.
Hardware (9 nodes): **3 TLC-only** (100 TiB TLC), **3 QLC-only** (100 TiB QLC), and **3 "combo"
nodes** whose physical drives include *both* types (100 TiB TLC + 100 TiB QLC), so each can host
either drive type. Greenfield.

*Expected output:*

| Pool | Candidate FDs (= minFdNum, so all are forced) | Per-FD |
|---|---|---|
| TLC | 3 TLC-only + 3 combo (QLC-only nodes have no TLC) | 60/6 = **10 TiB** |
| QLC | 3 QLC-only + 3 combo (TLC-only nodes have no QLC) | 180/6 = **30 TiB** |

Each pool has exactly `minFdNum = 6` candidate FDs, so both passes are forced onto **all** of them —
including the 3 combo nodes, which both select. Overlap = those **3 combo nodes** ⇒ **3 mixed**
(TLC 10 + QLC 30). The 3 TLC-only ⇒ **3 pure-TLC** (10); the 3 QLC-only ⇒ **3 pure-QLC** (30). The
mixed count is the *overlap* of the two independent selections — incidental to topology, never
targeted.

### Grow WITHOUT adding failure domains (in place)

> The examples C, D, and H below **assume `enableDynamicDriveScalingForSharedDrives: true`** (the
> opt-in). In the default config (`false`) existing containers are frozen and a raise is covered by
> new FDs instead — see [Grow with dynamic scaling disabled (default)](#grow-with-dynamic-scaling-disabled-default).

**C — Grow in place, no spare nodes (from A).**

*Input:* state from A (6 FDs × 30 TiB, 6 cores each), **no spare nodes** (all 6 nodes already host
a container). Raise `clusterCapacity` 90 → 120 TiB ⇒ rawTLC 180 → 240, delta 60.

Step A (create-new) cannot proceed — no spare node has 30 TiB free. Step B (uniform grow): target
level `L = ceil(240 / 6) = 40 TiB`; grow fraction `(40 − 30) / 30 = 33%` ≥ 20% threshold ✓; each
node has 70 TiB headroom.

*Expected output:*

| Node | Existing | Free | Plan |
|---|---|---|---|
| n1…n6 | 30 TiB (6 cores) | 70 TiB | **GROW in place** → **40 TiB** uniformly; cores `⌈30/5⌉=6 → ⌈40/5⌉=8` ⇒ deferred |

A grow staying within the existing 6 cores (TLC ≤ 30 TiB) would apply **live** — see
[§Rules](#rules-that-apply-everywhere).

**D — Grow with TLC→mixed conversion.**

*Input:* 6 nodes carry both types, each running a **TLC-only** 10 TiB container, 100 TiB QLC free.
QLC target rises: need +60 TiB QLC over 6 FDs = +10/FD. (`enableDynamicDriveScalingForSharedDrives: true`)

*Expected output:*

| Node | Existing | QLC free | Plan |
|---|---|---|---|
| n1…n6 | TLC 10 (TLC-only) | 100 TiB | **GROW + CONVERT to mixed**: TLC 10 + **QLC 10** in place (no new QLC pod); cores `⌈10/5⌉=2 → ⌈10/5⌉+⌈10/50⌉=3` ⇒ deferred |

**H — `driveTypesRatio` change (same target, shift TLC↔QLC).**

*Input:* 6 nodes, each running a **mixed** TLC 10 + QLC 20 (ratio 1:2, target 90 TiB). Keep target
90 TiB but flip ratio **1:2 → 2:1** ⇒ tlcRaw 120, qlcRaw 60.

*Expected output:*

| Pool | Current | New desired | Action |
|---|---|---|---|
| TLC | 60 TiB | 120 TiB | **GROW** each TLC 10 → 20 in place. Cores `3 → 5` ⇒ deferred. |
| QLC | 120 TiB | 60 TiB | **No-op** (shrink); QLC stays 20/node + `ClusterCapacityShrink` |

Result: 6 mixed TLC 20 + QLC 20 — one pool grows while the other is a no-op.

### Grow WITH adding failure domains

> Examples J, J′, and E below involve adding new failure domains to an existing pool.

**J — Spare node available; new FD created, existing specs untouched.**

*Input:* 6 FDs × 10 TiB (rawTLC 60). 1 spare node (100 TiB free). Raise rawTLC 60 → 70, delta 10.

Step A: `kNeeded = ceil(10 / 10) = 1`, spare node has 100 TiB ≥ T = 10 TiB, overshoot = 0.

*Expected output:*

| Node | Existing | Plan |
|---|---|---|
| n1…n6 | 10 TiB | **unchanged** — no spec edits |
| spare | — | **CREATE** TLC **10 TiB** (1 new FD at T) |

Result: **7 FDs all at 10 TiB** = 70 ✓. No existing container is resized.

**J′ — Increase not a clean multiple (over-provision by one chunk).**

*Input:* 6 FDs × 10 TiB (rawTLC 60). 1 spare node (100 TiB free). Raise rawTLC 60 → 66, delta 6.

Step A: `kNeeded = ceil(6 / 10) = 1`, spare node available, overshoot = 1 × 10 − 6 = 4 TiB.
Over-provision cap = 0.20 × 66 ≈ 13.2 TiB; 4 TiB is within cap.

*Expected output:*

| Node | Existing | Plan |
|---|---|---|
| n1…n6 | 10 TiB | **unchanged** |
| spare | — | **CREATE** TLC **10 TiB** |

Total: 70 TiB raw (over-provisioned by 4 TiB). `ClusterCapacityOverProvisioned` fires:

> *"TLC: +6144 GiB covered by adding 1 new failure domain(s), each sized to a uniform 10240 GiB; this
> over-provisions the target by 4096 GiB (within maxOverProvisionFraction=0.20) — intentional rounding to
> keep failure domains uniformly sized, not reclaimable excess (no manual shrink needed)"*

**J″ — Both create AND grow (large increase, partial spare coverage).**

> **Requires `enableDynamicDriveScalingForSharedDrives: true`** for the grow leg.

*Input:* 6 FDs × 10 TiB (rawTLC 60). **2 spare nodes** (100 TiB free each). Raise rawTLC 60 → 120,
delta 60.

Step A: `kNeeded = ceil(60 / 10) = 6` new FDs needed at T = 10 TiB, but only **2 spare nodes** are
available — not enough. Step A cannot fully cover delta.

Step B: search the smallest `N ≥ 6` and level `L ≥ T` where 2 spare nodes + 6 existing FDs grown to
`L` cover 120 GiB (all sized uniformly at `L`). At `N = 8`, `L = ceil(120/8) = 15 TiB`;
grow fraction `(15 − 10) / 10 = 50%` ≥ 20% threshold ✓; each existing node has ≥ 5 TiB headroom.

*Expected output:*

| Node | Existing | Plan |
|---|---|---|
| n1…n6 | 10 TiB | **GROW in place** → **15 TiB** uniformly (cores recalculated ⇒ deferred) |
| spare1…spare2 | — | **CREATE** TLC **15 TiB** each (at the raised uniform level) |

Result: **8 FDs all at 15 TiB** = 120 ✓.

Why both happen: the planner first tries to cover the full delta by adding new FDs at T = 10 TiB
(Step A — no spec edits). With only 2 spare nodes it can place 20 TiB, leaving a 40 TiB shortfall
that no spare node can host. Step B then raises the uniform level to 15 TiB and grows every existing
FD to that level while also creating the 2 new FDs at the same level — keeping all FDs uniform. The
existing FDs are grown only because create-new alone could not cover the delta, and only to the
minimum level required.

**E — Heterogeneous / balanced-fresh fallback (`imbalanceFactor` = 8.0 default).**

*Input:* `clusterCapacity` 30 TiB (rawTLC 60) on 6 small nodes (15 TiB each), each running a TLC
10 TiB container (~5 TiB headroom each). 6 big nodes (120 TiB) just added, empty. Raise to **300 TiB**
(rawTLC 600) ⇒ delta 540. The even per-FD grow chunk 540/6 = ~90 TiB is **≥ 8 × the existing 10 TiB**
⇒ fallback fires.

*Expected output:*

| Node | Existing | Plan |
|---|---|---|
| small1…small6 (15 TiB) | TLC 10 TiB | left running; **`ClusterCapacityHeterogeneousGrowth` (Warning): delete these** |
| big1…big6 (120 TiB) | — | **CREATE** TLC 600/6 = **100 TiB** each (balanced fresh; existing ignored) |

The fresh chunk would be ~90 TiB but the small nodes can grow to at most 15 TiB, so a uniform grow that
*kept* them is infeasible — the heterogeneous fallback abandons them and tiles the 6 big nodes uniformly
at 100 TiB instead. Note the fallback only **creates** (it never grows the small FDs), so it applies
even in the default config (`enableDynamicDriveScalingForSharedDrives: false`).

### Grow with dynamic scaling disabled (default)

These are the **default** config (`enableDynamicDriveScalingForSharedDrives: false`): in-place growth
is not allowed, so a capacity increase is covered by **new FDs at the uniform chunk T** (Step A only).
If no spare node has headroom ≥ T, the plan is infeasible.

**C-off — Spare node available, growth on a new FD.**

*Input:* state from A (6 FDs × 30 TiB). T = 30 TiB. Raise `clusterCapacity` 90 → 120 TiB ⇒
rawTLC 180 → 240, delta 60. **2 spare nodes** (100 TiB) available.

Step A: `kNeeded = ceil(60/30) = 2`, both spare nodes have ≥ 30 TiB, overshoot = 0.

*Expected output:*

| Node | Existing | Plan |
|---|---|---|
| n1…n6 | 30 TiB | **unchanged** |
| spare1…spare2 | — | **CREATE** TLC **30 TiB** each |

Result: **8 FDs all at 30 TiB** = 240 ✓ — uniform.

**Y-off — Infeasible: no spare node at T.**

*Input:* state from A (6 FDs × 30 TiB). T = 30 TiB. Raise 90 → 300 TiB ⇒ rawTLC 600, delta 420.
**No spare nodes** (dynamic scaling `false`, so growing existing is not an option).

*Expected output:* **`ClusterCapacityInfeasible`**, nothing created:

> *"TLC: cannot satisfy clusterCapacity (+430080 GiB) — dynamic drive scaling for shared drives is
> disabled, so existing containers cannot grow, and no spare node has 30720 GiB free to add a failure
> domain. Add nodes or enable enableDynamicDriveScalingForSharedDrives"*

With the flag **on**, the same raise would grow the 6 existing FDs in place to cover the shortfall.

### Deletion and replanning

Accounting is **CR-based**, so a deletion only changes the plan when the **CR** (not just its pod)
goes away — see [§Rules](#rules-that-apply-everywhere).

**R1 — Permanent delete (WekaContainer CR removed).**

*Input:* from A (6 FDs × 30 TiB, target 90 TiB, rawTLC 180). Delete the **CR** on n1.

*Expected output:* next reconcile sees `current = 5 × 30 = 150`, `delta = 180 − 150 = 30 > 0`. The
planner's Step A looks for a spare node with ≥ T = 30 TiB free:

| Node | Existing | Plan |
|---|---|---|
| n2…n6 | 30 TiB | **unchanged** — no spec edits |
| n1 (freed) or other spare | — | **CREATE** TLC **30 TiB** to restore the 6th FD |

If n1 is still **draining** (its CR is deleted but the old container is not gone yet), it is not
counted as a spare: a new drive container placed there would evict itself while the old one still holds
the node. When n1 is the only node that fits, the operator emits **`ClusterCapacityDeferred`** (Normal,
"waiting for drive container(s) … to finish deleting before placing replacements") and retries every
15s. If the plan would fail even with n1 counted, it is **`ClusterCapacityInfeasible`** as usual.
Once the drain completes, n1 becomes a spare and Step A places the
replacement FD cleanly. **Delete one container at a time and let each settle** before the next delete
— that ensures a spare node is always available for the replacement.

**R2 — A newly-created container still landing (deferred planning).**

*Input:* a drive container is **alive but never scheduled** (`Status.NodeAffinity == ""`) — typically
one the planner just created during a grow whose pod hasn't landed, or one whose node was removed.

*Expected output:* the operator emits **`ClusterCapacityDeferred`** and returns a no-op, retrying
until it lands (self-healing guard during create/grow churn). This is **not** a response to routine
pod deletion, which leaves the CR's node affinity and the plan untouched
([§Rules](#rules-that-apply-everywhere)).

**R3 — Tiny increase, no spare nodes (below grow threshold).**

> **Requires `enableDynamicDriveScalingForSharedDrives: true`** — with `false`, the same scenario
> emits the "dynamic scaling disabled, no spare" message instead.

*Input:* 6 FDs × 30 TiB (rawTLC 180). **No spare nodes**. Raise rawTLC 180 → 186, delta 6 TiB.

Step A: no spare nodes at T = 30 TiB. Step B: the uniform level needed is
`L = ceil(186/6) = 31 TiB`; grow fraction `(31 − 30) / 30 ≈ 3%` — **below the 20% MinGrowthFraction
threshold**. The grow is skipped, and no spare node can host a new FD.

*Expected output:* **`ClusterCapacityInfeasible`**:

> *"TLC: cannot satisfy clusterCapacity — need +6144 GiB. Adding a failure domain requires a spare
> node with >=30720 GiB free (the uniform per-FD size); none is available. Growing existing
> containers in place would raise each by only 3% (below minGrowthFraction=0.20), so it is skipped.
> Resolve by: adding a node, or raising clusterCapacity by at least one 30720 GiB failure-domain
> chunk, or lowering minGrowthFraction"*

To resolve: add a node (so Step A can place a full T = 30 TiB FD), raise `clusterCapacity` by at
least one 30 TiB chunk (so the grow fraction clears 20%), or lower `minGrowthFraction`.

### Label-based failure domains

**I — FD spanning multiple hosts.**

*Input:* `spec.failureDomain` = rack label; **12 hosts in 6 FDs (2 hosts/rack)**, each host 50 TiB
TLC. `clusterCapacity: 90TiB` ⇒ rawTLC 180 ⇒ **30 TiB per FD**. Greenfield.

*Expected output:*

| FD (rack) | Hosts | Per-host plan |
|---|---|---|
| rack1…rack6 | 2 × 50 TiB | **CREATE** TLC ~**15 TiB** on each host (30 TiB/FD), carrying `spec.failureDomain=rackN` |

6 FDs = minFdNum ✓. Capacity is balanced **per FD** (sum of its hosts), not per host.

**K — Label-based GROW with uneven hosts.**

*Input:* `spec.failureDomain` = rack. **6 FDs**, but **rack1 has 2 hosts** and rack2…rack6 have 1
each; every host runs TLC **10 TiB** (rack1 = 20, others = 10). Raise so rawTLC = 180 ⇒ **30 TiB per
FD**.

*Expected output:*

| FD (rack) | Hosts | Current | Plan |
|---|---|---|---|
| rack1 | 2 | 20 TiB | **GROW** to **30 TiB/FD**, split evenly across its hosts (n1a 10→15, n1b 10→15) |
| rack2…rack6 | 1 each | 10 TiB | **GROW** each 10 → **30 TiB** |

The divisor is the **distinct FD count (6)**, not the container count (7); rack1 reaches the same
30 TiB total as a single-host FD, with its `T = 30` split **evenly** across its 2 hosts (15 each —
`placeUniform` never front-loads one host). Each grown host crosses its core ceiling ⇒ deferred. (This GROW
assumes `enableDynamicDriveScalingForSharedDrives: true`; in the default config the existing hosts
are frozen and the increase would instead create capacity on fresh FDs.)

### Contention with other clusters

**G — Capacity partly taken by other clusters (can't tile uniformly ⇒ infeasible).**

*Input:* 6 nodes × 100 TiB; cluster-B already uses 75 TiB on n4…n6 ⇒ 25 TiB free there.
`clusterCapacity: 90TiB` ⇒ rawTLC 180. Greenfield (for us).

*Expected output:* `minFdNum = 6` and there are exactly 6 candidate FDs, so N = 6 is forced and the
even share is `⌈180/6⌉ = 30 TiB` — but n4…n6 have only 25 TiB free, below that share. No `N` tiles
uniformly (there is no 7th node to lower the share), so the plan is **`ClusterCapacityInfeasible`**:

> *"TLC: cannot place 184320 GiB uniformly across 6 failure domains — the smallest usable FD holds
> 25600 GiB, below the 30720 GiB per-FD share; add capacity or lower clusterCapacity"*

The fix is to free contended capacity (or lower the target to ≤ 75 TiB ⇒ rawTLC 150 ⇒ 25 TiB/FD, which
all 6 nodes hold). The planner never does an uneven 35/25 fill — usable would be gated by the 25 TiB
FDs anyway, so the extra raw on n1…n3 would be wasted.

### Explicit sizing and separate compute pool

**L — Explicit `driveContainers` / `driveCores` (greenfield, TLC-only).**

*Input:* `clusterCapacity: 90TiB` ⇒ rawTLC 180. Pin `driveContainers: 9`, `driveCores: 4`. 9 ≥
minFdNum ✓.

*Expected output:*

| Setting | Result |
|---|---|
| `driveContainers: 9` | spread 180 across **exactly 9 FDs** = **20 TiB each** |
| `driveCores: 4` | each container needs `ceil(20/5) = 4` cores ✓ — honored |
| `driveCores: 3` | **infeasible** — 20 TiB needs 4 cores > 3 (fail fast) |

**L2 — Explicit `driveContainers` with both drive types.** A drive container carries every drive type
its node has, so one failure domain can serve both pools. `driveContainers: N` therefore picks **N failure
domains**, and each pool fills the chosen ones assigned to it (`pinnedDriveFds`); a failure domain with both
types can be assigned to one pool only.

A pool gets at most as many FDs as keep its share at or above MinChunk, and an FD whose free room is below
the pool's smallest possible share is never counted for it. The choice then takes:

1. every FD that already holds a drive container (the operator never removes one), for the pools it
   holds, and for the pools it can take while each is below its FD limit;
2. FDs that can take both pools, most free TLC+QLC first;
3. per pool, its roomiest other FDs until it has `minFdNum`;
4. the rest one at a time: first to a pool whose share looks too big for its chosen FDs, then to the pool
   with the larger per-FD share.

If that cannot reach N, one FD less is shared (an FD counts once however many pools it holds) and the
choice is repeated: first a new FD both pools share, then a pool is added to one existing container less.
Then every chosen FD is checked by running placement (`fillPinned`, the same code placement runs) for its
pools on a copy of its nodes, in placement order, at each pool's share `ceil(desiredRaw / its chosen FDs)`,
followed by the per-container checks: the core limit, a pinned `driveCores` (too small, or extra cores the
node cannot host) and the per-type minimum. FDs share no nodes, so this is what placement will do
there; cores and memory a node shares between both pools are counted once, as in placement. An FD that
fails with both pools is used for one pool only, one that fails for a single pool is dropped for it, and the
choice is repeated. When no choice reaches N, the refusal names one failed FD and why; when that is the
cores, the refusal's binding is `driveCores`. A pool that needs no new capacity keeps its FDs and takes no
part in the choice; an FD that already holds a pool is filled once, on its existing hosts, and an FD whose
container is on a node that left the inventory is left as it is.

A grown container gets at least one whole 384 GiB virtual drive more, since the allocator adds no smaller
one: a smaller grow is rounded up where the host has room and skipped otherwise. Every FD that already
holds a pool must then reach its share (within `capacityDeadbandFraction`), or the plan is refused: the
pool's total alone would hide an uneven FD.

An FD below its share is grown to the whole share, never to just inside the deadband. When its hosts cannot
reach the share, it keeps what it holds, and the plan passes only if that is within the deadband of the
share and the pool's total is within the deadband of its target. An FD just below its share is grown too,
and each host's grow is rounded up to a whole virtual drive, so an FD can end up above its share by up to
one virtual drive per host. A label FD's share is split evenly over its hosts: a host already above its part
keeps what it has and the others grow to theirs, so an FD whose hosts hold uneven amounts ends above its
share, or is refused when one host lacks the room for its part. The refusal names the FD; free room on its
hosts or lower `clusterCapacity`.

The choice is greedy: a decision made at one share is not revisited when the pool's FD count later changes,
so in rare inventories a layout that exists is refused (never placed wrongly).

*Examples* (one node per FD, `minFdNum` 6; matches `Test_PinnedDriveContainers_Layouts`):

| Nodes | `driveContainers` | Result |
|---|---|---|
| 8 mixed | 6 | 6 mixed containers on the nodes with the most free TLC+QLC |
| 6 TLC-only + 9 QLC-only | 12 | 6 TLC + 6 QLC containers (each pool at `minFdNum`) |
| 6 TLC-only + 9 QLC-only | 15 | 6 TLC + 9 QLC (the extra FDs go to the pool with the larger share) |
| 4 mixed + 4 TLC-only + 4 QLC-only | 8 | 4 mixed + 2 TLC + 2 QLC (mixed first, then each pool up to 6) |
| 6 mixed + 2 QLC-only + 2 cordoned TLC-only | 8 | 6 mixed + 2 QLC; cordoned nodes are not counted |
| 6 TLC-only containers in place, QLC added, `enableDynamicDriveScalingForSharedDrives: true` | 6 | the 6 existing containers grow to mixed; no new nodes (with it off, existing hosts take no new pool, so the pin is refused) |
| 6 nodes with too little QLC for its share + 6 that fit both | 6 | the 6 that fit both, as mixed |
| 6 small mixed (2T each type) + 6 TLC-only + 6 QLC-only | 12 | 6 TLC + 6 QLC: mixed containers would get 600G per type, below the per-type minimum |
| 8 TLC-only (20T) + 8 QLC-only (9T), 60T TLC + 70T QLC | 14 | 6 TLC + 8 QLC: QLC's share at 6 FDs does not fit a 9T node, so it gets the extra FDs |
| 6 TLC-only containers in place on nodes with free QLC + 6 QLC-only, 2355G QLC added | 12 | 6 new QLC containers: 2355G fits at most 6 FDs, and adding QLC to the 6 existing containers would not reach 12 |
| 3 TLC-only + 9 QLC-only | 9 | **infeasible** — TLC gets 3 FDs, below 6 |
| 6 TLC-only, 3.6T TLC, `driveCores: 2` | 6 | **infeasible**, binding `driveCores` — each 615G container is below the 768G that 2 cores need |

**M — Diskless / separate compute node pool.**

*Input:* drives on 6 nodes reach rawTLC 180 TiB ⇒ 6 × 30 TiB × 6 cores = `totalTlcDriveCores` 36, so
`requiredComputeCores` = 36 (TLC-only at the 1.0 default).
`roleNodeSelector.compute` selects **8 diskless nodes** of **16 core headroom** each, each with
enough hugepages free for `hugepagesFor(6, 6) ≈ 42042 MiB` (~41 GiB — TLC-only, `tlcRawGiB = 184320`,
default `hugepagesTlcRatio = 1000`, `computeDpdkPerCoreMiB = 64`).

*Expected output:*

| Pool | Plan |
|---|---|
| Drives | n1…n6: **CREATE** TLC 30 TiB each (6 cores) |
| Compute | scan settles at `n = 6`: the best 6 nodes hold ≥ `⌈36/6⌉ = 6` cores each, and ≥ `hugepagesFor(6, 6) ≈ 42042 MiB` ⇒ **6 × 6 cores, ~42042 MiB hugepages each**, one-per-node on 6 of 8 |

**Compute create-then-grow sequence.**

*Input:* 8 diskless compute nodes × 16 core headroom, `maxCoresPerContainer = 19`, 3/2/1 ⇒
floor = 6. The **effective** per-container ceiling is `min(nodeHeadroom, maxCoresPerContainer)` =
`min(16, 19)` = **16**, which is what the `⌈t/16⌉` below comes from. Assume every node also carries
enough hugepages headroom for the `hugepagesFor(count, cores)` target at each step below (TLC-only,
`tlcRawGiB = t × 5120`, default `hugepagesTlcRatio = 1000`, `computeDpdkPerCoreMiB = 64`). The same
sizing runs every step (create and grow identical), `t = requiredComputeCores`:

*Expected output:*

| Step | Trigger | `t` | `count = max(6, ⌈t/16⌉)` | `cores = ⌈t/count⌉` | `hugepagesFor(count, cores)` MiB | Action |
|---|---|---|---|---|---|---|
| 1 | create | 36 | 6 | 6 | ≈ 42042 | **CREATE** 6 × 6 cores (on 6 of 8 nodes) |
| 2 | cap ↑ | 72 | 6 | 12 | ≈ 84082 | **GROW** all 6 in place 6→12 (deferred) |
| 3 | cap ↑ | 120 | 8 | 15 | ≈ 105104 | **GROW** the 6 existing 12→15, **then CREATE** 2 × 15 on the 2 free nodes |

Step 3: each existing node has `16−12 = 4` free cores, delta to 15 is `3 ≤ 4`; each also needs
`105104 − 84082 ≈ 21022` more MiB hugepages (assumed available) ⇒ all 6 grow to 15 (`existingCores =
90`). `shortfall = 8×15 − 90 = 30` ⇒ 2 new × 15, each needing the full `≈ 105104` MiB. Total `8×15 =
120` ✓. If a node cannot cover its share of either dimension it is excluded from `fitNodes` outright
— it's the compute-layout **scan** that adapts to a hugepage-short compute pool, by picking a
larger `count` (more, smaller containers, each with a strictly smaller `hugepagesFor` share) before
ever failing the plan; an *existing* compute container that cannot reach the new target on its own
node is simply **frozen** there (see step (2) [above](#compute-sizing)), and the shortfall it leaves
is covered by a fresh container elsewhere.

### Shrink

**F — Shrink.**

*Input:* lower `clusterCapacity` 120 → 60 TiB.

*Expected output:* **no-op**; `ClusterCapacityShrink` event ("delete WekaContainers manually to
shrink") — [§Rules](#rules-that-apply-everywhere).

### Validation (rejected at admission)

**N — QLC-only rejected.**

| Input (rejected) | Rejected by | Message |
|---|---|---|
| `driveTypesRatio: {qlc: 1}` (no TLC) | CEL | *"driveTypesRatio.tlc must be greater than 0 …; QLC-only is not allowed."* |

TLC-only `{tlc:1}` and mixed `{tlc:m, qlc:n}` are supported; only QLC-only is refused.

**O — Mutual exclusion + protection floor.**

| Input (rejected) | Rejected by | Message |
|---|---|---|
| `clusterCapacity` + any of `containerCapacity` / `numDrives` / `driveCapacity` | CEL | *"clusterCapacity is mutually exclusive with containerCapacity, numDrives and driveCapacity."* |
| `clusterCapacity` with `stripeWidth < 3` (or `redundancyLevel < 2`) | `clusterCapacityProtection` | *"clusterCapacity requires stripeWidth >= 3"* (etc.). Hot spare is optional (`hotSpare >= 0`), so it never triggers this rejection. |

The protection floor is required because `minFdNum = stripeWidth + redundancyLevel + hotSpare`.

**P — Per-type chunk infeasibility.**

| Input (rejected) | Rejected by | Message |
|---|---|---|
| `clusterCapacity 20TiB`, ratio `{tlc:50, qlc:1}` ⇒ QLC ≈ 803 GiB raw, below 384 GiB/FD × 6 | `clusterCapacityChunkFeasibility` | *"clusterCapacity QLC share … is below the minimum drive chunk of 384 GiB. … (rule: clusterCapacity × part/(tlc+qlc) >= 384 × stripeWidth)."* |

A **per-type** failure — the TLC pool alone would be fine. Skipped once the cluster already has
drive containers (the planner then only grows).

## Explicit drive/compute sizing

By default the planner derives drive sizing from capacity and compute sizing from the TLC drive
cores. You may instead pin any of the four **planner sizing fields** in `dynamicTemplate`:
`driveContainers`, `driveCores`, `computeContainers`, `computeCores`. **These four are honored
exactly**, and any value that violates a constraint makes the plan **fail fast**
(`ClusterCapacityInfeasible`, nothing created/grown) rather than being clamped. This applies whenever the
planner runs: while the existing containers already cover the target and compute needs no change, the
operator skips planning, so a change such as lowering `driveContainers` below the containers that exist is
reported only once the plan changes (`weka-capacity plan` always runs the planner and reports it at once):

- **`driveContainers`** — exact failure-domain count. In AUTO mode a failure domain is one host, so this is
  also the container count; with label failure domains of several hosts, a failure domain gets a container
  on each host it splits its share over, so the cluster can have more containers than `driveContainers`.
  With both drive types it picks that many FDs and each pool fills the ones assigned to it. Fails fast below
  `minFdNum`, below the FDs already holding drive containers, when fewer FDs can take a container, when
  a pool gets fewer than `minFdNum` of them, or with a per-container share below MinChunk. After planning,
  the realized drive-container count (existing grown plus new) must equal `driveContainers`; otherwise the plan
  is refused with "driveContainers=N cannot be honored: the plan resolves to M drive containers across the
  available failure domains". (Examples
  [L, L2](#explicit-sizing-and-separate-compute-pool).)
- **`driveCores`** — fixed per-container core count, at most `maxCoresPerContainer` (**19**; see the
  admission policy below). When a container's capacity needs more cores, or a node cannot host the pinned
  cores, the planner first tries more failure domains (smaller containers) if `driveContainers` is not
  pinned, then fails. Pinning *more* than needed is allowed if the node has room.
- **`computeContainers` / `computeCores`** — per the [compute truth table](#compute-sizing);
  `computeCores` is bounded by the same per-container limit. An
  explicit value exceeding per-node headroom (cores **or** hugepages), the compute-node count, or
  falling below `requiredComputeCores` fails fast.

**Hugepages and extra cores are charged, not pinned.** The per-role hugepages fields — `driveHugepages`,
`computeHugepages` — apply **as-is** to every container of that role regardless of cores, so the planner
charges each new container that figure instead of its formula, and refuses a drive container whose cores
need more than `driveHugepages` gives. The offsets (`driveHugepagesOffset`, `computeHugepagesOffset`) are not
scheduling quantities and are not charged. `driveExtraCores` / `computeExtraCores` and
`additionalMemory.drive` / `.compute` are charged to every new container of that role. Prefer leaving
hugepages auto.

## Constraints

**Hard errors (fail fast)** — the planner returns infeasible, the operator emits
`ClusterCapacityInfeasible` and **waits** without creating or growing anything:

| Condition |
|-----------|
| fewer than `minFdNum` reachable failure domains for a needed pool (TLC or QLC) |
| per-FD share would fall below 384 GiB (MinChunk) |
| total node headroom across candidate FDs `< delta` (capacity/cores/hugepages/memory) |
| no spare node has ≥ `T` (uniform per-FD chunk) free AND in-place growth is disabled (or the required grow is below `minGrowthFraction`, or the overshoot would exceed `maxOverProvisionFraction`) |
| `requiredComputeCores` cannot fit one-per-node on the compute nodes' headroom — cores **and** `hugepagesFor(count, cores)` MiB both required — (or `computeContainers` exceeds the compute-node count) |
| explicit `computeCores` exceeds per-node compute core **or** hugepages headroom, or `computeContainers × computeCores < requiredComputeCores` |
| a container's derived cores exceed `capacityPlannerConstraints.maxCoresPerContainer` (**19**), also with more failure domains when `driveContainers` is not pinned — raise `driveContainers` or lower `clusterCapacity` |
| explicit `driveContainers < minFdNum`, below the FDs already holding drive containers, `> available FDs`, a pool gets fewer than `minFdNum` of the chosen FDs, or per-container share `< 384 GiB`; also when the realized drive-container count differs from it ("driveContainers=N cannot be honored: the plan resolves to M drive containers across the available failure domains") |
| explicit `driveCores` smaller than a container's capacity needs, or a node cannot host the pinned `driveCores` (when `driveContainers` is not pinned, after trying more failure domains) |
| a new drive container's TLC (or QLC) is below its drive cores × 384 GiB while `enforceMinDrivesPerTypePerCore=true` (the default; with `false` only the total number of drives counts, each type split into drives of at least 384 GiB) — raise the TLC (or QLC) share of this cluster's `driveTypesRatio`, set the Helm value `driveSharing.enforceMinDrivesPerTypePerCore=false` (applies to all clusters), or raise `clusterCapacity`; see [Drive Sharing](../operations/drive-sharing.md#enforcemindrivespertypepercore) |
| a container's capacity does not split into virtual drives on its node's disks (each drive on one disk, at least 384 GiB, at most `maxVirtualDrivesPerCore` per core), even with more cores up to `maxCoresPerContainer` — or with a pinned `driveCores` |
| a grow below 384 GiB of a type on a host with no room for a whole 384 GiB drive (in-place growth only) |
| `driveHugepages` below what a container's cores need (1600 + DPDK base MiB per core) |
| compute nodes lack the memory a compute pod requests (6700 + 5200 × cores MiB + `additionalMemory.compute`) |
| `stripeWidth < 3` or `redundancyLevel < 2`; `clusterCapacity <= 0` (hot spare is optional, `hotSpare >= 0`) |

The event names the binding constraint (e.g. "QLC: only 4 of 6 required FDs have capacity",
"node X: hugepages short by N MiB").

**Admission errors** — rejected before any reconcile:
- CEL: `clusterCapacity` XOR `containerCapacity`/`numDrives`/`driveCapacity`; `driveTypesRatio.tlc > 0`.
- `clusterCapacityProtection`: `stripeWidth >= 3`, `redundancyLevel >= 2`, `hotSpare >= 0` (hot spare optional).
- `clusterCapacityChunkFeasibility` (greenfield only): each active pool's per-FD share must clear
  384 GiB — `clusterCapacity × part/(tlc+qlc) >= 384 × stripeWidth` for **both** pools. Skipped once
  the cluster already has drive containers.
- `clusterCoresPerContainerLimit`: a pinned `driveCores`/`computeCores` above
  `capacityPlannerConstraints.maxCoresPerContainer` (**19**). Error in strict mode, Warning in relaxed; silent when
  the setting is `0`.
- `clusterComputeDriveCoresFloor`: total compute cores below total drive cores (the hard 1:1 floor).
  Error in strict mode, Warning in relaxed.

## Events

Every planning decision is surfaced as a Kubernetes event on the WekaCluster (throttled to one per
minute per reason), except `UnschedulableDriveContainer` and `UnschedulableComputeContainer`, which
land on the affected **WekaContainer** and are not throttled. The conditions are
defined in [§Rules](#rules-that-apply-everywhere) and the [constraints](#constraints) above; this
table is just the reason→type→trigger index.

An **infeasible** plan is the sole signal: when the plan is infeasible only
`ClusterCapacityInfeasible` is emitted, and the shrink / heterogeneous-growth / over-provision
advisories are suppressed for that reconcile (they describe placement that does not happen).

| Reason | Type | When it fires |
|--------|------|---------------|
| `ClusterCapacityPlanned` | Normal | A feasible plan that actually places capacity (≥1 create or grow) — a positive signal, e.g. after recovering from infeasible by adding a node. Steady-state reconciles stay silent. Example: *"clusterCapacity plan applied: creating 3 drive container(s) [2 mixed, 1 TLC] across 3 node(s) / 3 failure domain(s) @ ~10.7TiB/FD, placing T/Q 24.0/8.0 TiB; growing 1 existing container(s) (+T 2.0TiB, cores 6→8); compute 3 container(s), 24 cores on 3 node(s); minFdNum 11; target raw T/Q 24.0/12.0 TiB (placed 34.0TiB), protection 8+2+1"*. |
| `ClusterCapacityDeferred` | Normal | Planning deferred and retried, for one of two reasons: a drive container is alive but never scheduled (see [§Rules](#rules-that-apply-everywhere)), or the only node that fits still hosts a deleted drive container that hasn't finished leaving; the message names it, and the retry is every 15s (see [§R1](#deletion-and-replanning)). Routine pod deletion does **not** cause this. |
| `UnschedulableDriveContainer` | Warning | **Lands on the WekaContainer, not the Cluster.** The scheduler rejected the drive container's pod (`PodScheduled=False`/`Reason=Unschedulable`) for longer than the GC timeout, so it is deleted and its capacity re-placed on the next plan — possibly on a different node. Distinct from `ClusterCapacityDeferred` above: that fires while the pod might still schedule, this only once the scheduler has actually rejected it, so a pod merely `Pending` during a slow drive-signing step is left alone. |
| `UnschedulableComputeContainer` | Warning | **Lands on the WekaContainer, not the Cluster.** The same rule applied to a compute container, so its cores are re-planned onto a node that can take them instead of being counted but never served. |
| `ClusterCapacityShrink` | Normal | A pool's current capacity exceeds desired by **more than `maxOverProvisionFraction` × desired**. **Never auto-applied** — delete WekaContainers manually to shrink. (An in-cap over-provision from create-new rounding stays silent — see `ClusterCapacityOverProvisioned`.) |
| `ClusterCapacityHeterogeneousGrowth` | Warning | The heterogeneous-fallback notice, emitted with a feasible plan: a fresh balanced (uniform) set was created on spare nodes because a fresh per-FD chunk would dwarf the existing FDs; the old smaller drive containers can be deleted manually once data has migrated. |
| `ClusterCapacityOverProvisioned` | Normal | A pool was realized with uniformly-sized failure domains, and ceiling that uniform size lands up to one chunk above the desired raw (at most `maxOverProvisionFraction` × desired) — an intentional rounding, not reclaimable excess. The message names the pool, states the placement (growing existing FDs, adding new ones, or both), and reports the overshoot: `"<pool>: +N GiB covered by growing K existing failure domain(s), each sized to a uniform T GiB; this over-provisions the target by M GiB (within maxOverProvisionFraction=0.20) — intentional rounding to keep failure domains uniformly sized, not reclaimable excess (no manual shrink needed)"`. |
| `ClusterCapacityInfeasible` | Warning | The plan is infeasible — any [hard error](#constraints), e.g. no spare node can hold a new FD and either in-place growth is disabled, or the required grow is below `minGrowthFraction`, or the overshoot would exceed `maxOverProvisionFraction`. Not emitted when the plan would succeed once nodes hosting deleted drive containers are free (`ClusterCapacityDeferred` instead). The operator waits (1-minute requeue) and creates/grows nothing. The message states the binding reason (e.g. "no spare node has N GiB free … Growing … would raise each by only X% (below minGrowthFraction=0.20)"). When a pool has **fewer than `minFdNum` candidate failure domains**, the message also appends a **breakdown** naming why each rejected node doesn't qualify — `no <pool> drive capacity`, `already hosts a <pool> container`, or `<drive capacity / cores / hugepages / memory> limits usable <pool> to N GiB (below the 384 GiB minimum chunk)` — with **nodes sharing a reason grouped into one clause** (e.g. `n4, n5, n6: no QLC drive capacity`; capped with `(+N more)` tails). |
| `PodOutdated` | Warning | Emitted by the **container** when its pod no longer matches the spec, for example after growth of an **existing** container; it names what changed. The pod is replaced when [pod rotation](../operations/pod-rotation.md) is enabled, otherwise by manual termination. Growth of existing containers happens only while `enableDynamicDriveScalingForSharedDrives` is `true` — **never in the default config** (`false`). |

(Explicit compute/drive sizing that can't be satisfied is **not** a warning — it is a Hard error
that fails fast via `ClusterCapacityInfeasible`.)

## Helm constraints

| Setting | Default | Env Var | Meaning |
|---------|---------|---------|---------|
| `capacityPlannerConstraints.maxCoresPerContainer` | `19` | `CAPACITY_MAX_CORES_PER_CONTAINER` | Per-container core cap for **drive and compute** containers in **both** planners (0 disables the *policy* cap; real per-node headroom still binds). 19 is weka's own per-container limit; `driveCores`/`computeCores` above 19 are rejected at admission regardless of this value |
| `capacityPlannerConstraints.driveSharing.computeToTlcDriveCoreRatio` | `1.0` | `CAPACITY_COMPUTE_TO_TLC_DRIVE_CORE_RATIO` | Compute cores wanted per **TLC** drive core (see [Compute sizing](#compute-sizing)); the 1:1 total-drive-core floor still applies |
| `capacityPlannerConstraints.driveSharing.computeToQlcDriveCoreRatio` | `0.0` | `CAPACITY_COMPUTE_TO_QLC_DRIVE_CORE_RATIO` | Compute cores wanted per **QLC** drive core; `0` sizes compute from TLC cores alone (QLC drive cores excluded from the ratio term) |
| `capacityPlannerConstraints.fullDrives.computeToDriveCoreRatio` | unset (default `2.0`) | `CAPACITY_FULL_DRIVES_COMPUTE_TO_DRIVE_CORE_RATIO` | Compute cores wanted per drive core in **full-drives** mode (including the [daemonset mode](act-as-daemonset.md)), see [Act As Daemonset](act-as-daemonset.md#sizing) |
| `hugepagesTlcRatio` | `1000` | `HUGEPAGES_TLC_RATIO` | Divisor for the TLC term of the compute hugepages [capacity-based formula](#compute-sizing) |
| `hugepagesQlcRatio` | `6000` | `HUGEPAGES_QLC_RATIO` | Divisor for the QLC term of the compute hugepages [capacity-based formula](#compute-sizing) |
| `computeMaxHugepagesMiB` | `360000` | `COMPUTE_MAX_HUGEPAGES_MIB` | Hard cap on a single compute container's hugepages, applied after the [per-core floor](#compute-sizing) |
| `tlcCapacityPerCoreGiB` | `5120` (5 TiB) | `CLUSTER_CAPACITY_TLC_CAPACITY_PER_CORE_GIB` | TLC raw capacity per drive core |
| `qlcCapacityPerCoreGiB` | `51200` (50 TiB) | `CLUSTER_CAPACITY_QLC_CAPACITY_PER_CORE_GIB` | QLC raw capacity per drive core |
| `imbalanceFactor` | `8.0` | `CLUSTER_CAPACITY_IMBALANCE_FACTOR` | A fresh per-FD chunk `≥ factor × existing per-FD average` triggers the heterogeneous (balanced-fresh) fallback. `0` (or below) disables the fallback. |
| `driveSharing.minGrowthFraction` | `0.2` | `MIN_GROWTH_FRACTION` | Minimum relative per-container grow required to trigger an in-place grow: `(newCap − cur) / cur >= minGrowthFraction`. A grow below this fraction is skipped; if that is the only option and no spare node is available → `ClusterCapacityInfeasible`. |
| `driveSharing.maxOverProvisionFraction` | `0.2` | `MAX_OVER_PROVISION_FRACTION` | Maximum fraction by which a pool may be over-provisioned (above its raw desired) when creating new FDs rounds up to a full chunk. If the overshoot from a ceil-rounded new-FD count exceeds `maxOverProvisionFraction × desiredRaw`, the create-new step is skipped and the planner falls back to grow or infeasible. |
| `clusterCapacity.capacityDeadbandFraction` | `0.05` | `CLUSTER_CAPACITY_DEADBAND_FRACTION` | Relative shortfall `(desiredRaw − current) / desiredRaw` below which pool growth is ignored (treated as a no-op), avoiding churn from tiny target changes. `0` disables the band (strict `current < desiredRaw`). |

`enableDynamicDriveScalingForSharedDrives` (default `false`) governs whether existing containers may
be extended in place. **In the default config (`false`) existing drive containers are frozen and all
growth is met by creating new containers on fresh FDs** (or reported infeasible if none can hold the
delta); opt into `true` to grow existing containers in place. See
[Growth in the default config](#growth-in-the-default-config-dynamic-scaling-disabled)
and the [Drive Sharing guide](../operations/drive-sharing.md#global-defaults). Per drive container,
`NumCores = ceil(perTypeCapacity / perCoreCapacity)`; the 384 GiB per-virtual-drive minimum still
applies at the allocator level.

## Observability

Per-drive-container TLC/QLC capacity is a `WekaContainer` printer column:

```bash
kubectl get wekacontainer -l weka.io/cluster=<name>
# the Capacity column shows each drive container's TLC/QLC GiB
```

Planning decisions (node inventory net of other/own clusters, desired-vs-current per pool, and each
grow/create with its target node and per-node fit reason) are emitted to the operator log at debug
level — grep the `planClusterCapacity` span to see why capacity did or didn't land on a node.

## Migrating from containerCapacity

An existing `containerCapacity` cluster can migrate to `clusterCapacity` **in place — no containers
are recreated**.

(A cluster still in **exclusive full-drives** mode migrates to `containerCapacity`/`driveCapacity`
first, via a different, drive-draining operation — see
[Migrate to Drive Sharing](../operations/migrate-to-drive-sharing.md) — then can follow this same
procedure afterward.)

**Prerequisite — the cluster must already have protection.** `stripeWidth`, `redundancyLevel`, and
`hotSpare` must already be set on the WekaCluster (`spec`-level, matching the protection the cluster
was formed with) **before** you migrate. `clusterCapacity` derives `minFdNum` and the failure-domain
spread from them, and the `clusterCapacityProtection` webhook **rejects** the switch unless
`stripeWidth >= 3`, `redundancyLevel >= 2` (`hotSpare >= 0`, optional). These are cluster-formation parameters —
migration **adopts** the protection the cluster already runs with; it does not introduce or change it.

**Steps** (edit the same WekaCluster, keeping its name/namespace):
1. Remove `containerCapacity` (the two fields are mutually exclusive).
2. Add `clusterCapacity` and keep or adjust `driveTypesRatio`. Leave `stripeWidth`,
   `redundancyLevel`, `hotSpare` as already configured — do not change them during migration.

On migration you can **remove** the explicit sizing fields — `driveContainers`, `driveCores`,
`computeContainers`, and `computeCores` — unless you want to keep overriding the auto-calculated
values. With them removed, the operator derives container count, cores, hugepages, and memory
automatically from `clusterCapacity` (drive sizing from the target, compute sizing from the TLC
drive cores). Leave any of them set only to pin that dimension; see
[Explicit drive/compute sizing](#explicit-drivecompute-sizing).

On the first reconcile the operator computes `current` as the sum of the existing drive containers'
capacity and compares it to the new target. If `current` already covers the target, the plan is
**empty** — nothing is resized, recreated, or stamped; the existing containers are adopted as-is. If
the target is higher, the normal grow algorithm applies (grow in place, then create new).

```yaml
# Before — 6 mixed (TLC+QLC) drive containers; protection already set at spec level
# spec.stripeWidth: 3, spec.redundancyLevel: 2, spec.hotSpare: 1 (already set on the cluster)
dynamicTemplate:
  driveContainers: 6
  driveCores: 4
  computeContainers: 6
  computeCores: 3
  containerCapacity: 8000      # per container: TLC 1600 GiB, QLC 6400 GiB at 1:4
  driveTypesRatio: {tlc: 1, qlc: 4}

# After — in-place edit (same name); TLC grows in place, QLC grows where nodes have headroom
# spec.stripeWidth: 3, spec.redundancyLevel: 2, spec.hotSpare: 1 (unchanged — already set) → minFdNum = 6
dynamicTemplate:
  clusterCapacity: "90TiB"     # raised target
  driveTypesRatio: {tlc: 1, qlc: 20}
```

Verify with the `WekaContainer` Capacity column:

```bash
kubectl get wekacontainer -l weka.io/cluster=cluster-capacity-migration -n default
```

## Previewing a plan: the `weka-capacity` CLI

`clusterCapacity` changes are reconciled live, so before editing a real `WekaCluster` you can **preview**
what a target (or a change to `driveTypesRatio` / protection) would do. The operator image ships a
read-only dry-run CLI, `weka-capacity`, that reproduces the operator's exact inputs (the same node
inventory collector and pure planner) and prints the drive/compute containers it would **create** or
**grow**, on which nodes, and whether the plan is **feasible** — with actionable fix tips when it is not.

```bash
# Preview a migration (or a change) without touching the live cluster. Preferred: exec into the
# opt-in capacity-planner toolbox pod (enable via Helm --set deployCapacityPlanner=true):
kubectl -n weka-operator-system exec deploy/weka-operator-capacity-planner -- \
  /weka-capacity plan --cluster my-cluster -n default --cluster-capacity 11022TiB --drive-types-ratio 1:90

# Preview a brand-new cluster that doesn't exist yet (spec synthesized from flags):
weka-capacity plan --new-cluster --node-selector weka.io/supports-backends=true --cluster-capacity 11022TiB --drive-types-ratio 1:90 --stripe-width 16 --redundancy 2 --hot-spare 1

# See the raw per-node capacity/resource landscape:
weka-capacity explore-nodes
```

See **[`weka-capacity` CLI reference](../cli-tools/weka-capacity.md)** for the full command,
flag, output, constraint-sourcing, and toolbox-pod deployment documentation.

## Related documentation

- [Drive Sharing](../operations/drive-sharing.md) — proxy-mode signing, `ssdproxy` architecture,
  the other capacity modes, and virtual drive allocation strategies
- [Drive Sharing Allocation Logic Summary](../operations/drive-sharing-summary.md) — condensed
  flowcharts and decision trees
- [Cluster Provisioning](cluster-provisioning.md) — general cluster configuration
- [WekaCluster API Reference](../../api_dump/wekacluster.md) — complete field reference
