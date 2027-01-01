# Drive Sharing (Multi-Tenant Storage)

Drive sharing enables multiple independent Weka clusters to share the same physical NVMe drives on Kubernetes nodes. Instead of dedicating entire drives to a single cluster, physical drives are partitioned into virtual drives that can be allocated across multiple clusters.

## When to Use Drive Sharing

**Use drive sharing when:**
- Running multiple Weka clusters on the same Kubernetes nodes
- You want flexible capacity allocation per cluster without pre-partitioning drives
- Hardware costs justify multi-tenant resource sharing
- Clusters have varying capacity requirements

**Use exclusive drives (traditional mode) when:**
- Running a single Weka cluster per node
- Maximum performance is critical (eliminates proxy layer overhead)
- Simpler operations are preferred

## Architecture Overview

Drive sharing introduces two key components:

1. **Proxy Container**: A special `ssdproxy` mode container that manages physical drives. One proxy per node, shared by all clusters.

2. **Virtual Drives**: Logical drives carved from physical drives. Each cluster's drive containers use virtual drives instead of exclusive physical drives.

```
Physical Drive (3840 GiB)
├── Virtual Drive 1 → Cluster A (1000 GiB)
├── Virtual Drive 2 → Cluster B (1500 GiB)
└── Available: 1340 GiB
```

### Kernelize Before Proxy Pod (Re)Creation

Before every (re)creation of a proxy pod (not on in-place restarts inside an existing pod), the
operator runs `weka-sign-drive kernelize` in a short-lived, node-pinned, hostPID ad-hoc
WekaContainer named `weka-kernelize-<node>`, owned by the proxy WekaContainer. It recovers
NVMe devices left bound to `igb_uio` by a hard-killed proxy — those are otherwise only released by
the proxy's own cleanup scripts, which are lost once its persistent dir is removed. It needs
`hostPID` to see other tenants' `/proc/*/fd` and skip drives that are actually in use; the proxy
pod itself never runs with `hostPID`. Look for the `Kernelized` (Normal, with candidate/filtered/
recovered/failed counts) or `KernelizeFailed` (Warning) event on the proxy WekaContainer — a
failure or timeout only logs a warning and never blocks proxy pod creation; an unset
`SIGN_DRIVES_IMAGE` does block it. The container is kept for 5 minutes after the proxy pod is
created, so its result and pod logs can be inspected; retries of a pending pod creation reuse its
result, and any later pod (re)creation runs kernelize afresh.

## Configuration Guide

### Step 1: Sign Drives for Proxy Mode

Before using drive sharing, physical drives must be signed for proxy mode (instead of exclusive cluster ownership).

**Using WekaPolicy (recommended for ongoing operations):**

```yaml
apiVersion: weka.weka.io/v1alpha1
kind: WekaPolicy
metadata:
  name: sign-drives-for-proxy
  namespace: weka-operator-system
spec:
  type: sign-drives
  payload:
    signDrivesPayload:
      shared: true  # Enable proxy mode signing
      type: all-not-root
      nodeSelector:
        weka.io/supports-backends: "true"
```

**Using WekaManualOperation (one-time operation):**

```yaml
apiVersion: weka.weka.io/v1alpha1
kind: WekaManualOperation
metadata:
  name: sign-drives-for-proxy
  namespace: weka-operator-system
spec:
  action: sign-drives
  payload:
    signDrivesPayload:
      shared: true
      type: all-not-root
      nodeSelector:
        weka.io/supports-backends: "true"
```

**What happens:**
- Drives are signed with proxy system GUID (not a cluster-specific GUID)
- Drive information stored in node annotation: `weka.io/weka-shared-drives`
- Extended resource created: `weka.io/shared-drives-capacity` (total GiB available)
- Shared drives are keyed by serial. When `weka-sign-drive` reports none (seen on SCSI block volumes), the serial comes from the disk scan; a signed drive with no serial from either is not recorded, and the sign container gets a `ProxyDrivesWithoutSerial` Warning event. If no drive on the node could be recorded, the node's annotation and sign hash are left unwritten so a later run retries it.

**Important:** Do NOT specify `spec.image` - the operator automatically uses the appropriate signing image.

### Step 2: Configure Cluster with Drive Sharing

Enable drive sharing by setting capacity fields in `spec.dynamicTemplate`. Choose one of three allocation modes — the two per-container modes below, or **Mode 3: a whole-cluster capacity target** (`clusterCapacity`), documented separately in the [Cluster Capacity Guide](../deployment/cluster-capacity.md).

#### Mode 1: Fixed Capacity Per Virtual Drive (TLC Only)

Specify capacity per individual virtual drive using `driveCapacity` with `numDrives`.

**Important:** This mode allocates **only TLC drives**. It cannot be used with `driveTypesRatio`. For mixed TLC/QLC drives, use `containerCapacity` with `driveTypesRatio` instead (see Mode 2).

```yaml
apiVersion: weka.weka.io/v1alpha1
kind: WekaCluster
metadata:
  name: cluster-a
  namespace: default
spec:
  image: quay.io/weka.io/weka-in-container:WEKA_VERSION
  imagePullSecret: quay-io-secret
  driversDistService: https://weka-drivers-dist.weka-operator-system.svc.cluster.local:60002
  template: dynamic
  dynamicTemplate:
    driveContainers: 6
    driveCores: 3
    numDrives: 6
    driveCapacity: 1000  # Each virtual drive gets 1000 GiB (TLC only)
    computeContainers: 6
    computeCores: 3
  nodeSelector:
    weka.io/supports-backends: "true"
  network:
    deviceSubnets:
    - 10.100.0.0/16
```

**Result:** Each drive container requests 6 TLC virtual drives × 1000 GiB = 6000 GiB total per container.

**Use case:** Simple TLC-only configuration with uniform drive sizes.

---

#### Mode 2: Container Capacity with Drive Types Ratio

Specify total capacity per container using `containerCapacity`. The `driveTypesRatio` controls how capacity is split between TLC and QLC drives.

**Important:** When `containerCapacity` (or `clusterCapacity`) is set, the operator **always** uses the `driveTypesRatio` to determine drive allocation. If no explicit ratio is provided, the global default from Helm values `driveSharing.driveTypesRatio` is used (default: `tlc: 1, qlc: 10`) — for the drive split of new drive containers, drive cores and compute hugepages alike. Existing drive containers keep the ratio stored on them.

##### TLC-Only with containerCapacity

To allocate only TLC drives while using `containerCapacity`, set `qlc: 0`:

```yaml
apiVersion: weka.weka.io/v1alpha1
kind: WekaCluster
metadata:
  name: cluster-tlc-only
  namespace: default
spec:
  image: quay.io/weka.io/weka-in-container:WEKA_VERSION
  imagePullSecret: quay-io-secret
  driversDistService: https://weka-drivers-dist.weka-operator-system.svc.cluster.local:60002
  template: dynamic
  dynamicTemplate:
    driveContainers: 6
    driveCores: 4
    containerCapacity: 8000  # Total capacity (GiB) per container
    driveTypesRatio:
      tlc: 1  # 100% TLC
      qlc: 0  # No QLC drives
    computeContainers: 6
    computeCores: 3
  nodeSelector:
    weka.io/supports-backends: "true"
  network:
    deviceSubnets:
    - 10.100.0.0/16
```

**Result:** Each drive container receives 8000 GiB total from TLC drives only, distributed across multiple virtual drives (typically `driveCores` or more drives).

**NOTE:** QLC-only mode is NOT supported by weka.

##### Mixed TLC/QLC Drives

For mixed drive types, specify both `tlc` and `qlc` values:

```yaml
apiVersion: weka.weka.io/v1alpha1
kind: WekaCluster
metadata:
  name: cluster-mixed
  namespace: default
spec:
  image: quay.io/weka.io/weka-in-container:WEKA_VERSION
  imagePullSecret: quay-io-secret
  driversDistService: https://weka-drivers-dist.weka-operator-system.svc.cluster.local:60002
  template: dynamic
  dynamicTemplate:
    driveContainers: 6
    driveCores: 6
    containerCapacity: 12000
    driveTypesRatio:
      tlc: 4  # 80% TLC (high-performance)
      qlc: 1  # 20% QLC (cost-optimized)
    computeContainers: 6
    computeCores: 3
  nodeSelector:
    weka.io/supports-backends: "true"
  network:
    deviceSubnets:
    - 10.100.0.0/16
```

**Result:**
- TLC capacity: 12000 × 4/(4+1) = 9600 GiB from TLC physical drives
- QLC capacity: 12000 × 1/(4+1) = 2400 GiB from QLC physical drives
- Total: 12000 GiB per container
- **Drive count**: Minimum 6 TLC drives AND 6 QLC drives (equal to `driveCores`)

**Requirements:**
- Physical drives must have type information (TLC or QLC)
- Type information comes from `weka-sign-drive show --json` during proxy signing, by default
  inferred from IU size — if that inference is wrong, it can be forced per-drive with
  `signDrivesPayload.driveTypeOverrides`; see [Drive type overrides](drive-signing.md#drive-type-overrides-tlcqlc-shared-mode-only) in drive-signing.md
- Separate physical drive pools for TLC and QLC must have sufficient capacity

**Allocation strategy:** See [Virtual Drive Allocation Strategies](#virtual-drive-allocation-strategies) for details.

**Minimum Capacity Constraint:**

The minimum drive count constraint behavior is controlled by the `enforceMinDrivesPerTypePerCore` Helm value (default: `true`).

**When `enforceMinDrivesPerTypePerCore: true` (default) - Per-type constraint:**
- Each active type (TLC and/or QLC) must get at least `driveCores` virtual drives
- **TLC capacity** ≥ `driveCores × 384 GiB` (if tlc > 0)
- **QLC capacity** ≥ `driveCores × 384 GiB` (if qlc > 0)

**When `enforceMinDrivesPerTypePerCore: false` - Combined constraint:**
- Total drives across both types must be at least `driveCores`
- **Total capacity** ≥ `driveCores × 384 GiB`
- Each active type still needs at least one 384 GiB drive (e.g. 256 GiB of QLC is refused)
- More flexible, allows asymmetric distribution between types

**Note:** When only one drive type is active (e.g., `qlc: 0`), both modes behave identically.

**Example validation with `enforceMinDrivesPerTypePerCore: true`:**
```yaml
driveCores: 6
containerCapacity: 12000
driveTypesRatio: {tlc: 4, qlc: 1}
```
- TLC capacity: 9600 GiB ≥ 2304 GiB (6 × 384) ✓
- QLC capacity: 2400 GiB ≥ 2304 GiB (6 × 384) ✓
- **Valid configuration**

**Invalid example with `enforceMinDrivesPerTypePerCore: true`:**
```yaml
driveCores: 5
containerCapacity: 5000
driveTypesRatio: {tlc: 4, qlc: 1}
```
- TLC capacity: 4000 GiB ≥ 1920 GiB (5 × 384) ✓
- QLC capacity: 1000 GiB < 1920 GiB (5 × 384) ✗
- **Error:** "insufficient QLC capacity: need at least 1920 GiB to allocate 5 QLC drives, but only 1000 GiB available"

**Same example with `enforceMinDrivesPerTypePerCore: false`:**
- Total capacity: 5000 GiB ≥ 1920 GiB (5 × 384) ✓
- **Valid configuration** - allocation succeeds with asymmetric distribution (e.g., 4 TLC + 1 QLC drives)

**To fix insufficient capacity errors:**
1. Increase `containerCapacity`
2. Decrease `driveCores`
3. Adjust `driveTypesRatio` to allocate more capacity to the constrained type
4. Set `enforceMinDrivesPerTypePerCore: false` in Helm values to use combined constraint

**Use case:** Flexible capacity allocation with control over TLC/QLC distribution.

---

### Virtual Drive Allocation Strategies

> **Quick Reference:** For a condensed technical summary with flowcharts and decision trees, see [Drive Sharing Allocation Logic Summary](drive-sharing-summary.md).

The operator uses two strategies to allocate virtual drives from physical capacity. Both strategies ensure each drive meets the **minimum 384 GiB** requirement.

#### Strategy 1: Even Distribution (primary)

Distributes capacity as evenly as possible across virtual drives. When capacity divides evenly, all drives have identical sizes. When it doesn't divide evenly, drives differ by at most 1 GiB (remainder distributed across drives).

**Example:** 7001 GiB with 3 drives → `[2334, 2334, 2333]` GiB

#### Strategy 2: Fit-to-Physical (fallback)

Creates virtual drives matching actual physical drive capacities. Used as a fallback when even distribution fails due to heterogeneous physical drive sizes.

**Example scenario:**
- Physical drives: `[20000, 500, 500]` GiB
- Requested: 21000 GiB with 3 cores
- Even distribution tries `[7000, 7000, 7000]` → **fails** (only one drive can hold 7000 GiB)
- Fit-to-physical creates `[20000, 500, 500]` → **succeeds** (matches physical layout)

**Drive splitting:** If fit-to-physical doesn't create enough drives to meet `numCores`, it splits the largest drives:
- Physical: `[20000, 500, 500]` with 21000 GiB needed and **4 cores**
- Initial: `[20000, 500, 500]` = 3 drives (< numCores)
- After splitting: `[10000, 10000, 500, 500]` = 4 drives ✓

This fallback enables allocation on nodes with mixed drive sizes where even distribution would fail.

#### Drive Count Constraints

The constraint behavior depends on the `enforceMinDrivesPerTypePerCore` Helm setting:

**When `enforceMinDrivesPerTypePerCore: true` (default) - Per-type constraint:**
```
driveCores <= tlcDrives (if tlc > 0)
driveCores <= qlcDrives (if qlc > 0)
tlcDrives + qlcDrives <= driveCores × maxVirtualDrivesPerCore
```

Each active drive type must independently satisfy the minimum drive count.

**When `enforceMinDrivesPerTypePerCore: false` - Combined constraint:**
```
driveCores <= tlcDrives + qlcDrives <= driveCores × maxVirtualDrivesPerCore
```

This allows flexible distribution between drive types. If one type has limited capacity, the other can compensate.

#### Strategy Selection

The operator allocates TLC first, then QLC. The allocation behavior depends on the constraint mode:

**Per-type constraint (`enforceMinDrivesPerTypePerCore: true`):**
1. **TLC allocation:** Start with min=driveCores, find first successful strategy
2. **QLC allocation:** Start with min=driveCores, find first successful strategy
3. No iteration needed - each type has fixed minimum

**Combined constraint (`enforceMinDrivesPerTypePerCore: false`):**
1. **TLC allocation:** Start with min=1 drive, find first successful strategy
2. **QLC allocation:** Set min = max(1, driveCores - tlcDrives) to ensure combined total ≥ driveCores
3. **Iteration:** If QLC can't meet its minimum, increase TLC's minimum and retry

For each allocation, strategies are generated in this order:
1. **Even distribution strategies** (min, min+1, min+2, ... up to max drives)
2. **Fit-to-physical fallback** (if constraints are satisfied)

The first strategy that fits available physical drives is used.

**Early termination:** The search stops as soon as drive sizes fall below 384 GiB, since increasing the drive count would only make sizes smaller.

#### Configuration: maxVirtualDrivesPerCore

The `maxVirtualDrivesPerCore` setting controls the maximum drive count flexibility during allocation. It defines the multiplier applied to `driveCores` when searching for allocation strategies.

**Helm Configuration:**

```yaml
maxVirtualDrivesPerCore: 8  # Default value
```

**Behavior:**
- Maximum virtual drives = `driveCores × maxVirtualDrivesPerCore`

#### Example

**Configuration:**
```yaml
driveCores: 3
containerCapacity: 7000
driveTypesRatio:
  tlc: 1
  qlc: 4
```

**Capacity split:** TLC = 1400 GiB, QLC = 5600 GiB

**TLC allocation (1400 GiB, min=1):**

| Drives | Uniform? | Size | ≥384 GiB? | Result |
|--------|----------|------|-----------|--------|
| 1 | 1400÷1=1400 | Yes | Yes | **use** |

**QLC allocation (5600 GiB, min=max(1, 3-1)=2):**

| Drives | Uniform? | Size | ≥384 GiB? | Result |
|--------|----------|------|-----------|--------|
| 2 | 5600÷2=2800 | Yes | Yes | **use** |

**Final allocation:**
- TLC: 1 drive (1400 GiB)
- QLC: 2 drives (2800 GiB each)
- Total: 3 virtual drives, 7000 GiB

#### Example: Asymmetric Capacity (Combined Constraint)

**Note:** This example applies when `enforceMinDrivesPerTypePerCore: false` is set.

**Configuration:**
```yaml
driveCores: 3
containerCapacity: 1500
driveTypesRatio:
  tlc: 1
  qlc: 2
```

**Capacity split:** TLC = 500 GiB, QLC = 1000 GiB

**Allocation:**

**Iteration 1:** TLC min=1
- TLC: 500 ÷ 1 = 500 GiB ≥ 384 → **1 drive**
- QLC min = max(1, 3-1) = 2
- QLC: 1000 ÷ 2 = 500 GiB ≥ 384 → **2 drives**
- Total: 1 + 2 = 3 ≥ driveCores ✓

**Final allocation:**
- TLC: 1 drive (500 GiB)
- QLC: 2 drives (500 GiB each)
- Total: 3 virtual drives, 1500 GiB

#### Example: Iteration Required (Combined Constraint)

**Note:** This example applies when `enforceMinDrivesPerTypePerCore: false` is set.

**Configuration:**
```yaml
driveCores: 3
containerCapacity: 1500
driveTypesRatio:
  tlc: 2
  qlc: 1
```

**Capacity split:** TLC = 1000 GiB, QLC = 500 GiB

**Iteration 1:** TLC min=1
- TLC: 1000 ÷ 1 = 1000 GiB → **1 drive**
- QLC min = max(1, 3-1) = 2
- QLC: 500 ÷ 2 = 250 GiB < 384 → **fails** (early termination)

**Iteration 2:** TLC min=2
- TLC: 1000 ÷ 2 = 500 GiB → **2 drives**
- QLC min = max(1, 3-2) = 1
- QLC: 500 ÷ 1 = 500 GiB ≥ 384 → **1 drive**
- Total: 2 + 1 = 3 ≥ driveCores ✓

**Final allocation:**
- TLC: 2 drives (500 GiB each)
- QLC: 1 drive (500 GiB)
- Total: 3 virtual drives, 1500 GiB

#### Example: Minimum Viable Configuration (Combined Constraint)

**Note:** This example applies when `enforceMinDrivesPerTypePerCore: false` is set.

**Configuration:**
```yaml
driveCores: 3
containerCapacity: 1152
driveTypesRatio:
  tlc: 1
  qlc: 2
```

**Capacity split:** TLC = 384 GiB, QLC = 768 GiB

**Allocation:**
- TLC: 384 ÷ 1 = 384 GiB → **1 drive** (exactly at minimum)
- QLC min = max(1, 3-1) = 2
- QLC: 768 ÷ 2 = 384 GiB → **2 drives** (exactly at minimum)
- Total: 1 + 2 = 3 ≥ driveCores ✓

**Final allocation:**
- TLC: 1 drive (384 GiB)
- QLC: 2 drives (384 GiB each)
- Total: 3 virtual drives, 1152 GiB

This is the minimum possible capacity for driveCores=3: each drive is exactly 384 GiB.

#### Example: Uneven Distribution (Combined Constraint)

**Note:** This example applies when `enforceMinDrivesPerTypePerCore: false` is set.

**Configuration:**
```yaml
driveCores: 4
containerCapacity: 2100
driveTypesRatio:
  tlc: 1
  qlc: 2
```

**Capacity split:** TLC = 700 GiB, QLC = 1400 GiB

**TLC allocation (700 GiB, min=1):**
- 700 ÷ 1 = 700 GiB ≥ 384 → **1 drive**

**QLC allocation (1400 GiB, min=max(1, 4-1)=3):**

Even distribution strategies:

| Drives | Base Size | Remainder | Distribution | All ≥384? | Result |
|--------|-----------|-----------|--------------|-----------|--------|
| 3 | 466 | 2 | 467, 467, 466 | Yes | **use** |

Even distribution calculation for 3 drives:
- Base size: 1400 ÷ 3 = 466 GiB (integer division)
- Remainder: 1400 - (466 × 3) = 1400 - 1398 = 2 GiB
- Distribution: 2 drives get base + 1 = 467 GiB, 1 drive gets base = 466 GiB
- Verification: 467 + 467 + 466 = 1400 GiB ✓

**Final allocation:**
- TLC: 1 drive (700 GiB)
- QLC: 3 drives (467, 467, 466 GiB)
- Total: 4 virtual drives, 2100 GiB

#### Example: Fit-to-Physical Fallback (Heterogeneous Drives)

**Scenario:** Node has mixed physical drive sizes that don't allow even distribution.

**Physical drives on node:** `[20000, 500, 500]` GiB (one large, two small)

**Configuration:**
```yaml
driveCores: 3
containerCapacity: 21000
driveTypesRatio:
  tlc: 1
  qlc: 0
```

**Allocation attempt:**

Even distribution exhausts all options (tries 3, 4, 5, ... up to 24 drives):

| Drives | Size per drive | Result |
|--------|----------------|--------|
| 3 | 7000 GiB | ❌ 500 GiB drives can't hold 7000 |
| 4 | 5250 GiB | ❌ 500 GiB drives can't hold 5250 |
| 6 | 3500 GiB | ❌ 500 GiB drives can't hold 3500 |
| 12 | 1750 GiB | ❌ 500 GiB drives can't hold 1750 |
| 24 | 875 GiB | ❌ 500 GiB drives can't hold 875 |

Since even the smallest even distribution (875 GiB) exceeds the 500 GiB drives, **all even distribution strategies fail**.

**Fit-to-physical fallback** creates strategy matching physical drives:
- Strategy: `[20000, 500, 500]`
- **Succeeds**: Each virtual drive size ≤ corresponding physical drive capacity

**Final allocation:**
- TLC: 3 drives (20000, 500, 500 GiB)
- Total: 3 virtual drives, 21000 GiB

**Note:** Fit-to-physical is only generated when:
- All even distribution strategies have been exhausted
- The physical drive layout meets the `numDrives >= driveCores` constraint
- Each drive meets the 384 GiB minimum

#### Example: Single Drive Type (TLC Only)

**Configuration:**
```yaml
driveCores: 3
containerCapacity: 3000
driveTypesRatio:
  tlc: 1
  qlc: 0
```

**Capacity split:** TLC = 3000 GiB, QLC = 0 GiB

**Allocation:**
- TLC min = driveCores = 3 (no QLC to compensate)
- TLC: 3000 ÷ 3 = 1000 GiB → **3 drives**
- QLC: skipped (0 capacity)

**Final allocation:**
- TLC: 3 drives (1000 GiB each)
- Total: 3 virtual drives, 3000 GiB

---

### Global Defaults

The operator supports global defaults for drive sharing configuration via Helm values.

#### driveTypesRatio

**Helm values.yaml:**

```yaml
driveSharing:
  driveTypesRatio:
    tlc: 1   # ~9% TLC (high-performance)
    qlc: 10  # ~91% QLC (cost-optimized)
```

**Behavior:**
- When `containerCapacity` is set **without** per-cluster `driveTypesRatio`, the operator applies the global default automatically
- Per-cluster `spec.dynamicTemplate.driveTypesRatio` always overrides global setting
- Ratio represents relative proportions (total parts = tlc + qlc)

#### maxVirtualDrivesPerCore

**Helm values.yaml:**

```yaml
driveSharing:
  maxVirtualDrivesPerCore: 8  # Default value
```

**Behavior:**
Limits the number of virtual drives that can be allocated per CPU core assigned to the container (`driveCores`).
Formula: `Total Virtual Drives <= driveCores * maxVirtualDrivesPerCore`

#### enforceMinDrivesPerTypePerCore

**Helm values.yaml:**

```yaml
driveSharing:
  enforceMinDrivesPerTypePerCore: true  # Default value
```

**Behavior:**
Controls the minimum drive count constraint when using mixed TLC/QLC configurations.

- **When `true` (default):** Per-type constraint - each active drive type (TLC and/or QLC) must have at least `driveCores` virtual drives. More strict, ensures balanced distribution per type.

- **When `false`:** Combined constraint - total drives across both types must be at least `driveCores`. More flexible, allows asymmetric distribution (e.g., 4 TLC + 2 QLC for 6 cores).

**Note:** This setting only affects mixed TLC/QLC configurations. Single-type allocations (TLC-only) behave identically in both modes.

With `clusterCapacity`, the planner applies the same rule to new drive containers and reports the plan as infeasible instead of creating containers the allocator would reject (see [Cluster Capacity](../deployment/cluster-capacity.md)).

#### enableDynamicDriveScalingForSharedDrives

**Helm values.yaml:**

```yaml
driveSharing:
  enableDynamicDriveScalingForSharedDrives: false  # Default value
```

**Behavior:**
Controls whether containers automatically allocate additional virtual drives when `containerCapacity` is increased or `driveTypesRatio` is changed.

- **When `false` (default):** Existing containers are **never extended in place** — neither their
  capacity nor their cores/hugepages are bumped, so there is no `PodOutdated` Warning and no
  manual pod deletion. Per-container this means a container keeps only its initial drive allocation; to
  grow a single container you must delete and recreate it.

- **When `true` (opt-in):** Containers automatically allocate additional virtual drives when:
  - `containerCapacity` is increased
  - `driveTypesRatio` changes require additional capacity of a specific type

This flag also governs whether `clusterCapacity` may grow existing drive containers in place; for
that mode's full grow/no-grow behavior see the
[Cluster Capacity Guide](../deployment/cluster-capacity.md#growth-with-dynamic-scaling-disabled).

**Use cases:**

- **Keep enabled (default)** when you want capacity changes to take effect without manually recreating containers
- **Disable** when you want stable, predictable allocations whose existing containers never change after
  initial deployment

**Important notes:**
- This setting only affects drive sharing mode (`containerCapacity` or `driveCapacity` configured)
- Traditional mode (`numDrives` only) is not affected
- Decreasing capacity is not supported - only increases trigger reallocation

---

## Multiple Clusters Sharing Drives

Multiple clusters can share the same physical drives simultaneously. Each cluster allocates its own virtual drives from available capacity.

**Example: Two clusters on the same nodes**

```yaml
---
apiVersion: weka.weka.io/v1alpha1
kind: WekaCluster
metadata:
  name: prod-cluster
  namespace: production
spec:
  image: quay.io/weka.io/weka-in-container:WEKA_VERSION
  imagePullSecret: quay-io-secret
  driversDistService: https://weka-drivers-dist.weka-operator-system.svc.cluster.local:60002
  template: dynamic
  dynamicTemplate:
    driveContainers: 6
    driveCores: 3
    containerCapacity: 6000  # GiB per container
    computeContainers: 6
    computeCores: 3
  nodeSelector:
    weka.io/supports-backends: "true"
  network:
    deviceSubnets:
    - 10.100.0.0/16
  ports:
    basePort: 15000

---
apiVersion: weka.weka.io/v1alpha1
kind: WekaCluster
metadata:
  name: dev-cluster
  namespace: development
spec:
  image: quay.io/weka.io/weka-in-container:WEKA_VERSION
  imagePullSecret: quay-io-secret
  driversDistService: https://weka-drivers-dist.weka-operator-system.svc.cluster.local:60002
  template: dynamic
  dynamicTemplate:
    driveContainers: 6
    driveCores: 2
    containerCapacity: 3000  # 3TB per container
    computeContainers: 6
    computeCores: 2
  nodeSelector:
    weka.io/supports-backends: "true"
  network:
    deviceSubnets:
    - 10.100.0.0/16
  ports:
    basePort: 15500  # Different port range
```

**Key points:**
- Each cluster uses different `basePort` to avoid conflicts
- Both clusters share the same physical drives via proxy containers
- Total capacity request: (6000 + 3000) × 6 containers = 54TB must be available
- Virtual drive claims are tracked in the owning WekaContainer's `.status.allocations.virtualDrives` (not a node annotation)

---

## Verification and Monitoring

### Check Proxy Container Status

Proxy containers are automatically created when first drive-sharing cluster appears:

```bash
kubectl get pods -n weka-operator-system -l weka.io/mode=ssdproxy
```

**Expected output:**
```
NAME                      READY   STATUS    RESTARTS   AGE
weka-drives-proxy-node1   1/1     Running   0          5m
weka-drives-proxy-node2   1/1     Running   0          5m
```

### Check Shared Drive Capacity

View available shared drive capacity on nodes:

```bash
kubectl get nodes -o custom-columns=\
NAME:.metadata.name,\
SHARED_CAPACITY:.status.capacity.weka\.io/shared-drives-capacity
```

### Check Virtual Drive Allocations

Virtual drive claims are tracked per container in `.status.allocations.virtualDrives`, not in a
node annotation. View them across all drive containers in a namespace:

```bash
kubectl get wekacontainers -n <namespace> -o jsonpath='{range .items[*]}{.metadata.name}{"\t"}{.status.allocations.virtualDrives}{"\n"}{end}'
```

**Example output:**
```
prod-cluster-drive-0   [{"virtualUUID":"31de939a-...","physicalUUID":"fb05d910-...","capacityGiB":2000,"serial":"S5XYNS0T...","type":"TLC"}]
dev-cluster-drive-0    [{"virtualUUID":"7b3f82cd-...","physicalUUID":"fb05d910-...","capacityGiB":1500,"serial":"S5XYNS0T...","type":"TLC"}]
```

Each entry is a `VirtualDrive` (`virtualUUID`, `label`, `physicalUUID`, `capacityGiB`, `serial`, `type`).

`virtualUUID` is the weka VID used for `weka cluster drive add/remove` and for blocking. `label` is
the id the operator generates at allocation. How the two relate depends on the node ssdproxy image's
`ssd_proxy_vid_label_add` feature flag:

- **Flag off:** `virtualUUID` equals `label`. The operator sends it to `ssd_proxy_add_virtual_drive`
  as `virtualUuid`.
- **Flag on:** the proxy derives the VID from `label`. The operator sends `label`, stores the
  returned VID in `virtualUUID`, and only then adds the drive to the cluster. `virtualUUID` is empty
  until then. The add step picks the path from status, not the flag: `label` set and `virtualUUID`
  empty adds by label; anything else uses the `virtualUuid` add. A stored `virtualUUID` is never
  overwritten: if a label-resolved VID is missing on the proxy, the add fails with a
  `VirtualDriveVidMismatch` warning event instead of falling back to the `virtualUuid` add. To
  clear it, block the VID ([Block Drives](block-drives.md), `virtualUUIDs`): its allocation is
  dropped and, with dynamic drive scaling on, a replacement is allocated.
- Allocations made before `label` existed have only `virtualUUID` and use the flag-off path.

The ssdproxy's flags must be known before allocation; until they are, allocation retries. Flags come
from the feature bitmap in the weka image's release `.spec`, read out of a running pod, so a pod of
any age reports the same flags for a given image; an ad-hoc container fetches them when no pod runs
that image. When a container is deleted, or its physical drive is blocked, while a drive's
`virtualUUID` is still empty, the VID is removed from the proxy by label (`ssd_proxy_remove_label`,
which returns the VID) before the allocation is dropped (blocking removes such allocations even when
the container has no added drive on that physical drive).

The proxy add and cluster add steps skip allocations on a blocked physical drive, so a failed
cleanup that keeps the allocation does not put the VID back into the cluster. A physical drive the
proxy no longer lists holds no VID, so it is not queried and removal by label skips it. When blocking drops
allocations whose VID has a value but is missing from `addedDrives` (refreshed only while the
container is READY), their VIDs are removed from the cluster and then from the proxy first. With
`SkipVirtualDrivesRemoval` the proxy is left alone and the allocations are still dropped.

### Deleting a container on a cordoned node

Removing a deleted drive container's virtual drives needs the node's ssdproxy running. The ssdproxy is
not placed on a cordoned node without `scheduling.backendsTolerateCordon`, nor on a node that
[drains backends](drain-backends.md), so if its pod is gone (the node rebooted or failed) or was never placed,
the deletion waits with a `VirtualDrivesRemovalBlocked` warning event on the drive container. Either uncordon the
node or end the drain, or set `spec.overrides.skipVirtualDrivesRemoval: true` on the drive container to delete it without
removing its VIDs. VIDs left this way stay on the proxy until
[clean-stale-virtual-drives](clean-stale-virtual-drives.md) removes them; until then they hold that
capacity on the node's drives.

### Check Cluster Status

Monitor drive container status:

```bash
kubectl get wekacontainer -n <namespace> -l weka.io/container-type=drive
```

View virtual drive allocations in container status:

```bash
kubectl get wekacontainer <container-name> -n <namespace> -o jsonpath='{.status.allocations.virtualDrives}' | jq
```

---

## Rotating / Upgrading SSD Proxy Containers

`ssdproxy` containers are created once, on-demand, and are otherwise never touched by the operator — there is
no automatic upgrade path for them. Because one proxy serves **all tenants on that node**, restarting it is a
multi-tenant disruption, not a routine rolling update. The `rotate-ssdproxy` `WekaManualOperation` action
automates the previously-manual rotation procedure: one node at a time, gated by a cross-cluster health check
on every dependent tenant cluster before (and after) touching each node. If any dependent cluster isn't safe,
the campaign **parks on that exact node and does not advance to any other node** until the gate clears —
there is no skip-ahead and no timeout.

See [Rotate SSD Proxy](rotate-ssdproxy.md) for the full API, payload fields, the cross-cluster gate, the
parking/warning model, events, and recommended usage on a live fleet.

Moving a node from ssdproxy v1 to v2 is not a rotation: v1 and v2 do not mix, so the node's drives
are re-signed and every tenant on it flips with the proxy. That happens during the upgrade to an
image with ssdproxy v2, through [Migrate to SSD Proxy v2](migrate-to-ssdproxy-v2.md).

### Placement by ssdproxy version

See [Scheduling](migrate-to-ssdproxy-v2.md#placement-while-versions-are-mixed).

---

## Migrating an existing full-drives cluster

Full-drives discovery skips drives signed for ssdproxy. Entries already present in `weka.io/weka-full-drives` are never
removed by re-discovery: block the drive ([Block Drives](block-drives.md)), clear the annotation and re-sign, or
sign the drive shared, which drops it from `weka.io/weka-full-drives`.

A `WekaCluster` currently running in exclusive full-drives mode can be moved onto drive sharing
**in place** — no rebuild from external object storage — by draining and re-signing one drive
container at a time while the rest of the cluster keeps serving. This is a separate
`WekaManualOperation` (`migrate-to-drive-sharing`), gated by the same annotation the sizing-mode
validator requires for this specific switch.

See [Migrate to Drive Sharing](migrate-to-drive-sharing.md) for the full procedure, payload fields,
per-container sub-phases, and events.

---

## Capacity Management

### Hugepages reservation for `numDrives` + `driveCapacity`

A drive container's hugepages reservation is `1400` MiB per drive **core** plus `200` MiB per **drive**,
plus the per-core DPDK term — the same figure its pod requests. In the `numDrives` + `driveCapacity`
mode a container can hold more drives than cores (`{numDrives: 6, driveCapacity: 3500}` derives 5
cores), so the per-drive part is not absorbed by the per-core one.

The operator previously reserved a per-core-only figure at the cluster level, under-counting such a
container by `200 × (numDrives − driveCores)` MiB — 200 MiB for the example above. It now reserves what
the pod actually asks for. **On upgrade, a fleet sized right at the edge can newly report infeasible**;
the reservation grew to match reality rather than the pod's request having changed.

`containerCapacity` and `clusterCapacity` are unaffected: CEL forbids `numDrives` alongside either, so
those containers carry no per-drive term on either side.

### Understanding Capacity Limits

**Physical capacity:** Total GiB from all physical drives on node
**Claimed capacity:** Sum of all virtual drive allocations
**Available capacity:** Physical - Claimed

**Example scenario:**
- Node has 4 physical drives × 3840 GiB = 15360 GiB total
- Cluster A allocates 6000 GiB
- Cluster B allocates 5000 GiB
- Available: 15360 - 11000 = 4360 GiB

### Allocation Errors

**Minimum Drive Count Constraint Error (Mixed Types with `enforceMinDrivesPerTypePerCore: true`):**
```
insufficient QLC capacity: with 5 drive cores and enforceMinDrivesPerTypePerCore=true, need at least 1920 GiB QLC
(minimum 5 drives × 384 GiB each), but only 1000 GiB configured.
Increase containerCapacity or adjust driveTypesRatio, or set enforceMinDrivesPerTypePerCore=false
```

**Resolution:**
- **Increase** `containerCapacity` to provide more capacity for the constrained type
- **Decrease** `driveCores` if fewer drives are acceptable
- **Adjust** `driveTypesRatio` to allocate more capacity to the constrained type
  - Example: Change from `{tlc: 4, qlc: 1}` to `{tlc: 3, qlc: 2}` to give more capacity to QLC
- **Set** `enforceMinDrivesPerTypePerCore: false` in Helm values to use combined constraint (allows asymmetric distribution)

**Minimum Drive Count Constraint Error (Combined constraint or Single Type):**
```
insufficient total capacity: with 5 drive cores, need at least 1920 GiB total
(minimum 5 drives × 384 GiB each), but only 1500 GiB available.
Increase containerCapacity
```

**Resolution:**
- **Increase** `containerCapacity` to meet minimum requirement
- **Decrease** `driveCores` if fewer drives are acceptable

**InsufficientDriveCapacityError:**
```
Insufficient drive capacity: need 8000 GiB, available 4360 GiB
```

**Resolution:**
- Reduce `containerCapacity` or `driveCapacity` in cluster spec
- Add more physical drives to nodes
- Delete unused clusters to free capacity

**InsufficientDrivesError:**
```
Insufficient TLC drives: need 6000 GiB, available 3000 GiB
```

**Resolution (when using drive type ratio):**
- Check physical drive type distribution matches ratio requirements
- Adjust `driveTypesRatio` to match available drive types
- Add more drives of the required type

---

## Comparison: Drive Sharing vs Exclusive Drives

| Aspect | Drive Sharing | Exclusive Drives |
|--------|---------------|------------------|
| **Multi-tenancy** | Multiple clusters per node | One cluster per node |
| **Capacity allocation** | Flexible, on-demand | Pre-partitioned, fixed |
| **Configuration** | `clusterCapacity`, `containerCapacity`, or `driveCapacity` | `numDrives` only |
| **Drive signing** | `shared: true` (proxy mode) | Standard signing |
| **Performance** | Small proxy overhead | Direct drive access |
| **Complexity** | Higher (proxy + virtual drives) | Lower (direct mapping) |
| **Use case** | Multi-tenant, cost optimization | Single tenant, maximum performance |

---

## Cluster Capacity (clusterCapacity)

`clusterCapacity` is a third capacity-allocation mode for drive sharing. Instead of sizing each
container (`containerCapacity`) or each virtual drive (`driveCapacity`/`numDrives`), you set a
single human-friendly **target usable capacity** for the whole cluster (e.g. `"300TiB"`) and the
operator sizes drive and compute containers, spreads them across failure domains, and grows toward
the target as it changes. It is **mutually exclusive** with `containerCapacity`, `numDrives`, and
`driveCapacity`, and is **grow-only** (lowering it is a no-op).

The capacity planner, its algorithm, worked examples (greenfield, growth with/without adding
failure domains, container deletion and replanning, shrink, label-based failure domains, explicit
sizing, validation), events, and constraints are documented in full in the dedicated guide:

➡️ **[Cluster Capacity Guide](../deployment/cluster-capacity.md)**

## Related Documentation

- [Cluster Capacity Guide](../deployment/cluster-capacity.md) - Whole-cluster `clusterCapacity` target: planner algorithm, worked examples, events, and constraints
- [Drive Sharing Allocation Logic Summary](drive-sharing-summary.md) - Condensed technical summary with flowcharts and examples
- [Clean Stale Virtual Drives](clean-stale-virtual-drives.md) - Fleet-level detection and gated removal of leaked virtual drives (VIDs) on shared proxies
- [Block Drives](block-drives.md) - Blocking/unblocking drives by serial, physical UUID, or virtual UUID
- [Virtual Drive Replacement](virtual-drive-replacement.md) - Replacing a single faulted VID without disturbing other tenants on the same physical
- [Drive Signing](drive-signing.md) - Standard (exclusive) drive signing for single-cluster deployments
- [Migrate to Drive Sharing](migrate-to-drive-sharing.md) - In-place migration of an existing full-drives cluster onto drive sharing, one container at a time
- [Cluster Provisioning](../deployment/cluster-provisioning.md) - General cluster configuration
- [WekaCluster API Reference](../../api_dump/wekacluster.md) - Complete field reference
- [WekaManualOperation API Reference](../../api_dump/wekamanualoperation.md) - Manual operation details
