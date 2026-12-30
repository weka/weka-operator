# Review rules

Rules for automated PR review in this repo. `CLAUDE.md` holds the project context.

## What to report

- **Important**: a behaviour break.
  - Name the concrete trigger: an input, state or sequence.
  - Cite the `file:line` that makes it reachable. An inference from names or comments is not
    enough.
- **Nit**: only a comment, doc or PR description that states something the code does not do. At
  most 3 per review.

## Do not report

- Anything CI already enforces: lint, formatting, typos, `go vet`, generated-code drift
  (`make generate`), commit messages.
- Style, "consider" suggestions, refactors or test suggestions.
- Issues in code the PR does not change.
- Generated files: `doc/api_dump/`, `zz_generated*`, `charts/*/crds/`, `go.sum`.
- Timing claims built from CI timeouts, which are upper bounds, not durations.
- Helm or env values changed in the middle of a migration campaign, which is unsupported.

## Do not flag: intended behaviour

- **One drive container per node:** a WekaCluster has at most one drive container per node.
  Required pod anti-affinity enforces it, and TLC and QLC on one node share a container. The
  exception is `overrides.disregardRedundancy`, which is test only.
- **`status.containerID`:** set only after the container joins WEKA, and cleared only when its
  Node is gone.
- **Hot spares:** `UsableBytes` drops the hotSpare largest failure domains, as WEKA does.
- **Failure domains:** the planner reads a drive container's failure domain from its node's label
  (the node name in auto mode).
- **Capacity floor:** `MinChunkSizeGiB` is 384 GiB.
  - A node with less headroom for a pool is never a candidate.
  - No failure domain is sized below it.
  - A disk with less free space gets no virtual drive.
- **Planner refusals** are conservative by design. A refusal is a bug only if you show a concrete
  layout the allocator could place.
- **Paused clusters:** with `overrides.paused`, no setup or cleanup step runs until the cluster is
  unpaused, unless it is being deleted.
- **ssdproxy v2 migration:**
  - Drives are removed only after the tenant container is INACTIVE, which deactivates its drives.
  - Blocked drives skip the erasing re-sign and drop out of `weka.io/weka-shared-drives`.
- **COSI CRDs:** COSI counts as installed when the BucketClass and BucketAccessClass CRDs exist.
  Partial installs are unsupported.
- **COSI ownership:**
  - Fixed-name Secrets and Services are used only if this cluster controls them.
  - A COSI Deployment or class left by a cluster that no longer exists is taken over on purpose.
- **Kubernetes:**
  - A null in a CRD field that is not `nullable` is pruned before validation.
  - An update keeps the stored uid and creationTimestamp.
- **Go:** `go.mod` targets Go 1.27.

## Always check

- **Planner and allocator agree:**
  - The planner plans nothing the allocator cannot place, and refuses nothing it could place.
  - Check pinned and grow paths, retry signals lost on a fallback path, and shares below the
    floor.
  - Capacity is per pool: containers whose drives are all one type use pool `legacy`; otherwise
    TLC goes to `iu4k` and QLC to `iubig`.
- **Teardown:** every created object has a cleanup path that works after disable and re-enable,
  after a change mid-way, and while dependents are still live. Nothing is left stuck in deletion.
- **Ownership:** an object found by name is adopted or deleted only after checking who created it.
  Deletes carry a UID precondition.
- **CRD presence** is checked with an uncached `GetAPIReader` list. The RESTMapper keeps removed
  CRDs.
- **Expand clusters** (`IsExpand()`) join an existing WEKA system. Steps that create or clean up
  objects on the WEKA side skip them.
- **Retries and stale state:**
  - State is saved only after its side effect succeeds.
  - A retry after a conflict reads fresh state, not the cache.
  - Updates carry `resourceVersion`.
  - A rotated credential is stored before returning: WEKA S3 key rotation invalidates the old key.
- **Parsing:**
  - Parsed ranges have a size cap.
  - Admission and reconcile accept the same whitespace.
  - Split results are length-checked before indexing.
  - Truncated names stay valid Kubernetes names.
- **CI scripts:**
  - Waits fit the job timeout.
  - Non-idempotent POSTs are not retried blindly.
  - A failed curl never leaves an old response to be read.
  - Every loop has a deadline.
- **Helm:**
  - Templates render under `helm upgrade --reuse-values` from older releases, so new values are
    read nil-safely.
  - New tagless image repositories are listed in `offline-package.sh`.
