# COSI driver: design and internals

How `weka-cosi` and its operator integration work, and why they are built this way. Installing,
configuring and troubleshooting are in the user guide,
[`operator/operations/cosi-driver.md`](../operator/operations/cosi-driver.md); this page links to it
instead of repeating it.

## How it works

COSI (Container Object Storage Interface) is the Kubernetes API for object storage buckets, as CSI is for
volumes. A vendor driver does the backend work; the upstream COSI controller and sidecar do the Kubernetes
side. The picture is in the user guide's [Overview](../operator/operations/cosi-driver.md#overview).

1. **The operator deploys the driver.** For a WekaCluster with S3 it creates a WEKA login user, the cluster
   Secret (login, API endpoints, S3 URL), an S3 Service, a driver Deployment (driver + COSI sidecar) and
   default classes that name the cluster Secret.
2. **An application asks for a bucket.** It creates a `BucketClaim` with a `BucketClass`. The COSI
   controller creates a cluster-scoped `Bucket`; the sidecar calls the driver's `CreateBucket`. The driver
   logs in to WEKA with the cluster Secret named in the class and creates bucket `bc-<claim uid>`. It
   returns the bucket id `<cluster GUID>/bc-<uid>` and the bucket info (name, and the S3 URL from the
   cluster Secret's `s3Endpoint`).
3. **The application asks for keys.** It creates a `BucketAccess` with a `BucketAccessClass`. The sidecar
   calls `GrantBucketAccess`. The driver creates WEKA S3 user `cosi-ba-<access uid>` with one IAM policy
   over the requested buckets, issues an S3 key pair, and stores it in a Secret in its own namespace.
4. **The keys reach the pod.** The sidecar writes the key and bucket info into a Secret in the application
   namespace, under COSI's standard names (`AWS_ENDPOINT_URL`, `AWS_ACCESS_KEY_ID`, `BUCKET_NAME`, ...).
   The pod reads it, typically with `envFrom`, and talks S3 to the S3 Service.
5. **Deleting reverses it.** Deleting the BucketAccess revokes the key (user, policy and stored key are
   deleted). Deleting the BucketClaim deletes the WEKA bucket if the class says `Delete`; with `Retain`
   (the default classes) the bucket and the `Bucket` object stay.

The sidecar calls Grant again on every reconcile and restart, so every RPC must be idempotent.

## Glossary

| Term | Meaning |
|---|---|
| BucketClaim / Bucket | namespaced request for a bucket / the cluster-scoped object for the backend bucket |
| BucketAccess | namespaced request for credentials to one or more claimed buckets |
| BucketClass / BucketAccessClass | cluster-scoped: driver name, parameters (here: which cluster Secret), deletion policy |
| Sidecar | upstream `objectstorage-sidecar` in the driver pod; turns COSI objects into gRPC calls to the driver |
| Static bucket | an existing WEKA bucket imported into COSI by name; the driver never deletes it |
| Grant / revoke | the RPCs that issue and remove an access's S3 user and key |
| Cluster Secret | `weka-cosi-<cluster>`: the driver's WEKA login for one WekaCluster |
| Class Secret | the cluster Secret a class names; it decides which WEKA cluster a request goes to |
| Stored key | Secret `weka-cosi-<account id>` in the driver namespace that keeps an issued key |
| `cosiGroup` | WekaClusters that share one driver Deployment and driver name; default: one group per cluster |
| Expand cluster | a WekaCluster that adds containers to an existing WEKA system (`expandEndpoints`); it gets no driver |
| TenantAdmin, org `Root` | WEKA role that manages S3 in its organization; WEKA's default organization |
| `lbPort` | the WekaCluster's S3 client port, served on every S3 node |

## Components

| Component | Code | Does |
|---|---|---|
| COSI core (upstream, installed by the admin) | — | CRDs `objectstorage.k8s.io/v1alpha2`; the controller turns a BucketClaim into a Bucket and resolves classes |
| Sidecar (upstream) | — | runs in the driver pod, watches COSI objects with its driver name, calls the driver over gRPC on a Unix socket, writes access Secrets; leader-elected |
| `weka-cosi` driver (own image `weka-cosi`, `image.Dockerfile` target `weka-cosi`, released with the operator) | `cmd/weka-cosi`, `internal/cosi/` | COSI Identity and Provisioner gRPC servers; buckets, S3 users, policies and keys through WEKA APIv3 JSON-RPC |
| Operator | `internal/controllers/wekacluster/funcs_cosi.go`, chart `templates/cosi/` | per WekaCluster: creates the objects of step 1 above, removes them when COSI is turned off or the cluster is deleted |

| Driver package | Role |
|---|---|
| `internal/cosi/weka` | APIv3 JSON-RPC client: login, endpoint failover, typed errors; `wekatest` is an in-memory fake WEKA |
| `internal/cosi/clusters` | cluster Secret → logged-in WEKA client, cached per Secret; reads the cluster GUID and org id |
| `internal/cosi/clustersecret` | cluster Secret keys and class parameter names, shared with the operator |
| `internal/cosi/credstore` | stored keys |
| `internal/cosi/driver` | RPC handlers, id and parameter checks, policy builder, error mapping |

## Data model

### Secrets

| Secret | Written by | Namespace | How many | Holds | Read by |
|---|---|---|---|---|---|
| Cluster Secret `weka-cosi-<cluster>` | operator | cluster | one per WekaCluster | the driver's WEKA login, API endpoints, `s3Endpoint`, optional CA | driver, on every RPC, through the class Secret |
| Stored key `weka-cosi-<account id>` | driver | driver (operator) | one per BucketAccess | one issued S3 key pair, its fingerprint, cluster GUID and org | driver, on re-grant and revoke |
| Access Secret (`accessSecretName`) | COSI sidecar | application | one per BucketAccess | the key and bucket info under COSI's standard names | the application pod |

The cluster Secret is how the driver logs in; a stored key is what it handed out. The driver never reads
access Secrets.

### Identifiers and names

| Object | Value | Set by |
|---|---|---|
| Driver name | `<group>.cosi.weka.io` | operator (`--driver-name`) |
| Group | `spec.cosiConfig.cosiGroup`, default `<cluster>.<namespace>` | operator |
| Bucket name on WEKA | `bc-<BucketClaim uid>` | COSI |
| Bucket id | `<cluster GUID>/bc-<uid>`; static bucket: its plain WEKA name | driver |
| Account id | `ba-<BucketAccess uid>` | COSI |
| WEKA S3 user and IAM policy | `cosi-<account id>` | driver |
| Stored key | `weka-cosi-<account id>`, driver namespace | driver |
| WEKA login user | `wekacosi<last segment of the WekaCluster UID>` | operator |
| Cluster Secret | `weka-cosi-<cluster>`, cluster namespace | operator |
| S3 Service | `weka-s3-<cluster>`, cluster namespace | operator |
| Deployment | `weka-cosi-<group>`, operator namespace | operator |
| Default classes | `weka-<group>` (BucketClass and BucketAccessClass) | operator |

- The `cosi-` prefix keeps the driver's WEKA users apart from other users of the org: grant and revoke touch
  only `cosi-*` users. Account ids are at most 123 characters, so `cosi-<id>` fits WEKA's 128.
- The cluster GUID in a bucket id ties the bucket to its WEKA cluster: a key is never granted on another
  cluster's bucket, and the operator finds a cluster's Buckets by it.
- Kubernetes names made from the group are lowercased; other characters than `a-z0-9-` become `-`. A name
  that changed gets an 8-character hash of the original, so `x-y.z` and `x.y-z` do not collide. Names over
  63 characters are cut and hashed.
- The default group is cut to 50 characters and gets `w` before a part that starts with a digit, plus a
  hash (`1db.ns` → `w1db.ns-1a2b3c4d`): the sidecar requires every `.`-separated part of the driver name to
  be a DNS-1035 label.

### Cluster Secret (`weka-cosi-<cluster>`)
The keys of a csi-wekafs API secret plus three. Owned by the WekaCluster.

| Key | Value |
|---|---|
| `username`, `password`, `organization` | login user, generated password, `Root` |
| `endpoints` | comma-separated `host:port` of the operational drive and compute containers, filtered by `spec.csiConfig.endpointsSubnets`, sorted so the Secret changes only when the set does; refreshed every minute |
| `scheme` | `https` |
| `caCertificate` | optional PEM CA; used for the API and passed to applications as `COSI_CERTIFICATE_AUTHORITY` |
| `s3Endpoint` | `https://weka-s3-<cluster>.<namespace>.svc:<lbPort>`; becomes `AWS_ENDPOINT_URL` |
| `allowInsecureHttps` | `"true"` unless `enforceTrustedHttps` |

A new Secret has a new password, which the operator sets on the WEKA user. Until that succeeds the Secret
carries `weka.io/cosi-password-pending: "true"`.

### Stored key (`weka-cosi-<account id>`)
Label `app.kubernetes.io/managed-by=weka-cosi`, type Opaque.

| Key | Value |
|---|---|
| `accessKey`, `secretKey` | the issued S3 key pair |
| `fingerprint` | SHA-256 of a JSON document with the class parameters and the buckets (sorted by id) with their three access modes; its shape must not change, or stored keys stop matching their re-grants |
| `clusterGUID` | GUID of the WEKA cluster that issued the key |
| `organization` | id of the WEKA org the driver was logged in to |

Whoever can read Secrets in the driver namespace can read every issued key.

### Labels and annotations

| Name | On | Meaning |
|---|---|---|
| `weka.io/cosi-cluster-uid` | Deployment, default classes | UID of the WekaCluster that created it; decides ownership within a group |
| `app.kubernetes.io/created-by=weka-operator` | Deployment, default classes | created by the operator |
| `weka.io/cosi-driver-hash` | Deployment pod template | hash of the desired pod template; a change rewrites the Deployment |
| `weka.io/cosi-password-pending` | cluster Secret | password not yet set on the WEKA user |
| `app.kubernetes.io/managed-by=weka-cosi` | stored keys | written by the driver |

## Driver

### The driver process
One Go binary (`cmd/weka-cosi`) in the driver pod, next to the sidecar.

- **Server on a socket only.** It serves the COSI Identity and Provisioner gRPC services on a Unix socket in
  a volume shared with the sidecar (`COSI_ENDPOINT`). It opens no network port and has no Service.
- **No watches, no controller loop.** It acts only when the sidecar calls it. For each call it reads the
  class parameters, loads the cluster Secret they name (cached per Secret version), logs in to WEKA and
  makes the WEKA calls in the table below.
- **State lives in Secrets.** Cluster Secrets are read-only input; stored keys are the only thing it
  writes in Kubernetes. A restart loses nothing.
- **Two paths to WEKA.** The driver talks to the WEKA management API; applications talk S3 to the S3
  Service with the key they were given and never reach the driver.
- **Logs and traces like the operator's.** It uses go-weka-observability: the operator's logger, and
  traces exported as service `weka-cosi` to the operator's `otelExporterOtlpEndpoint`, tagged with its
  `deploymentIdentifier` (or the driver pod's UID when that is empty, as the node agent does). Each RPC
  is a server span named after the method (`DriverCreateBucket`); each WEKA call is a child span
  `weka.<method>` with the endpoint that answered and the WEKA error class. Request params (login has
  the password) and WEKA's error messages (they may echo request data) never go into spans; the
  messages are only in the driver log.

### WEKA API client
The driver talks to WEKA's management API, APIv3: JSON-RPC over HTTPS, one POST per call.

- **Which address.** The cluster Secret lists the API `endpoints` (backend containers). Only the WEKA
  leader answers management calls, so the client tries them in turn: no answer or `NotLeaderException`
  moves on to the next one, and the last one that answered is tried first next time.
- **Safe retries.** Each request carries a random JSON-RPC id, and WEKA runs a given id at most once. A
  request resent to the next endpoint after a lost answer is therefore never applied twice.
- **Login.** It logs in with the Secret's user and password, keeps the access token, logs in again shortly
  before it expires, and once more after an `unauthorized` answer.
- **Version and identity.** The first use of a Secret checks APIv3 ≥ 3.4 (`ensureS3UserKeys`) and reads the
  cluster GUID and org id. Both are re-read at least every 5 minutes, so a Secret whose endpoints start
  reaching another cluster is noticed.

### RPCs

| RPC | WEKA calls | Idempotency and checks |
|---|---|---|
| CreateBucket | `createS3Bucket(name, fs, quota)`; if it exists: `listS3Buckets`, and `setS3BucketQuota` when the quota is missing | exists in this tenant with the same filesystem and quota → success (a missing quota is set); other settings or another tenant's bucket → `AlreadyExists` |
| GetBucket (static) | `listS3Buckets` | absent → `NotFound`; an id with a GUID → `InvalidArgument`; `filesystem` or `hardQuota` set and different → `AlreadyExists`; the bucket is never changed |
| DeleteBucket | `destroyS3Bucket` | missing → success; not empty → `FailedPrecondition` (retried); static buckets are never destroyed |
| GrantBucketAccess | `createUser` (S3 role) → `ensureS3UserKeys` when needed → store → `addS3Policy` → `attachS3Policy` | every bucket must carry the class Secret's GUID; see re-grants below |
| RevokeBucketAccess | `deleteUser` → `removeS3Policy` → delete stored key | "already gone" is success; `FailedPrecondition` if the stored key or a bucket belongs to another cluster or org than the class Secret |

The S3 user's WEKA password is random and never used: S3 goes through the key.

**Re-grants.** WEKA shows a key only once and replaces it on every `ensureS3UserKeys`, so the driver issues
a key only when none is stored, or when the user had to be re-created (deleted on WEKA, cluster rebuilt),
which makes the stored key dead. The dead key is deleted first, so a failed issue is retried. Otherwise:
- same fingerprint: repair the user and policy if they drifted, return the stored key;
- different fingerprint (other buckets, modes or parameters): `AlreadyExists`;
- the class Secret now points to another cluster or org than the stored key's: `FailedPrecondition`,
  nothing changes on WEKA.

**Policy.** One statement per resource kind; buckets with the same actions share a statement. Exact action
names only (WEKA rejects wildcards). A policy over 2048 bytes is `InvalidArgument`.

**Errors.** Most WEKA errors are `Internal` (retried); an unreachable WEKA is `Unavailable` and a failed
login `Unauthenticated`. Each RPC picks the specific codes from WEKA's S3 error codes (`BucketNotEmpty` →
`FailedPrecondition`, `NoSuchBucket` → success on delete, ...). WEKA message bodies go to the driver log,
never to COSI, since they may echo request data. CreateBucket answers `InvalidArgument`, which COSI does not
retry, when WEKA reports the class's filesystem missing (`FilesystemDoesNotExistException`): a retry gets
the same answer. WEKA accepts any hard quota, so that is the only parameter it rejects. Elsewhere a missing
filesystem stays `Internal` and retried: a delete must still finish once WEKA is fixed.

**Concurrency.** One replica per group, and an in-process lock around the check-then-create of grant and
revoke.

### Known limits
- If a stored key is deleted and the class Secret then points elsewhere, revoke cannot tell for static
  buckets (no GUID) or for another org on the same cluster; the WEKA user stays where it was issued.
- Bucket ids carry the cluster GUID but not the org. If a class Secret is moved to another org on the same
  cluster, deleting a bucket made before runs in the new org and the bucket stays in the old one.
  Operator-made Secrets always use org `Root`.
- If re-creating a hand-deleted WEKA user fails in a way the driver cannot see (lost answer, crash before
  the stored key is dropped), re-grants return the dead key; WEKA cannot report a stale key. Remedy in the
  user guide.
- An issued key reaches the S3 gateways asynchronously. In tests on WEKA 6.1.1 it worked on the first
  request, so the driver does not probe it.

## Operator integration

### Reconcile
COSI runs when Helm `cosi.installationEnabled` is set and the configuration WekaPolicy does not turn it off
(`cosi.installationEnabled: false`; while the policy is unresolved the Helm value applies), the S3 cluster exists (`CondS3ClusterCreated`) and the
WekaCluster is not an expand cluster. Every minute (throttled), in order:

1. **CRD check.** An uncached List (limit 1) of BucketClasses and of BucketAccessClasses. Either missing
   counts as "CRDs missing"; the cached RESTMapper keeps mappings of deleted CRDs, so NoMatch and NotFound
   both mean missing.
2. **Condition `Deploying`** before the first object is created, and when a True condition names another
   group. A first deployment that fails midway is then removed when COSI is turned off (removal runs while
   the condition is present); a group change that fails midway is cleaned up in step 7.
3. **Cluster Secret, then the WEKA user** (by exec in a WEKA container). The user is ensured only until the
   first successful deployment, or while the Secret is password-pending; like the CSI and client users,
   it is not checked after that.
4. **S3 Service**, selecting `weka.io/mode=s3` and `weka.io/cluster-id`. S3 pods use the host network, so
   traffic goes to node IPs, where the node's envoy serves `lbPort`.
5. **Deployment**, rewritten when the hash annotation changes. The `Recreate` strategy starts the new pod
   only after the old one has terminated, so one driver serves a group. Owned by the operator Deployment,
   since a WekaCluster in another namespace cannot own it.
6. **Default classes** (unless `classCreationDisabled`): created once, never updated (class specs are
   immutable).
7. **Leftovers of a previous group.** Until the condition is True with the current message (it names the
   group and the class setting), this cluster's Deployments and classes of other groups are deleted. Each
   delete has a UID precondition: the lists are cached, and another cluster of the group may have
   re-created the object.

### Condition states

```mermaid
stateDiagram-v2
  [*] --> CrdsMissing: CRDs absent
  [*] --> Deploying: CRDs present
  CrdsMissing --> Deploying: CRDs installed
  Deploying --> Deployed: all objects ensured
  Deploying --> CrdsRemoved: CRDs removed
  Deployed --> CrdsRemoved: CRDs removed
  CrdsRemoved --> Deployed: CRDs installed, objects ensured
  Deploying --> [*]: removal done
  Deployed --> [*]: removal done
  CrdsRemoved --> [*]: removal done
  CrdsMissing --> [*]: COSI off (nothing to remove)
  Deployed --> BucketsInUse: WekaCluster deleted while Buckets are on it
  Deployed --> BucketsGone: WekaCluster deleted, no Buckets on it
  BucketsInUse --> BucketsGone: Buckets gone
  BucketsGone --> [*]: cluster deleted
```

The condition's presence means driver objects or the WEKA user may exist. Removal runs while it is present
and COSI should not run on the cluster. What each state tells a user: user guide,
[Condition](../operator/operations/cosi-driver.md#condition).

### Groups and takeover
- The first cluster of a group creates the Deployment and default classes and labels them with its UID; the
  others leave them alone.
- If the labelled cluster no longer exists, the next cluster of the group recreates them as its own within
  a minute; the default classes then name its Secret.
- A Deployment or class with the name but without the label was not created by the operator: a class is
  left alone, a Deployment is an error.
- The cluster Secret and S3 Service have the WekaCluster as controller. One with that name and another
  controller, or none, is an error and is never adopted.

### Removal
**COSI turned off, or S3 cluster destroyed.** Order: Deployment and default classes → cluster Secret and S3
Service → WEKA user → condition.
- The Secret and Service are deleted only if this WekaCluster controls them, with a UID precondition.
- The Secret goes before the user: if COSI is turned on again before the user is deleted, the new Secret's
  password is set on the remaining user.
- No wait for Buckets: Helm removes the driver's RBAC together with COSI, and a destroyed S3 cluster cannot
  serve them. Buckets left behind work again once COSI is turned on.

**WekaCluster deleted.**
1. Wait while Buckets are provisioned on the cluster, if the driver can still delete them (COSI should run
   on the cluster and has run). Reason `CosiBucketsInUse` in the condition and in an event, naming up to 5
   Buckets; checked every minute, and before graceful deletion pauses any container.
   - A Bucket is on the cluster if its `status.bucketID` starts with the cluster's `status.clusterID` + `/`.
     Static Buckets and Buckets not yet provisioned have no such id and are not counted.
   - Only Buckets a driver can still delete count: those with the cluster's current driver name, or with
     another group's driver name whose Deployment still exists (after a `cosiGroup` change, another
     cluster of the old group may serve them). A group without a driver would never clear them.
   - Once the wait finds no Buckets it sets reason `CosiBucketsGone` and never waits again: deletion goes on
     to pause and remove WEKA, so a Bucket provisioned after that could never be deleted. The cluster
     status or paused containers are no proof that the wait passed (containers can be paused one by one).
     A cancelled deletion clears the mark when the normal reconcile resets the condition.
   - The Bucket CRD has no selectable fields, so Buckets are listed through the API reader in pages of 500,
     stopping at the first page with a match.
   - Deletion skips the normal reconcile, so while waiting the cluster keeps up what cleanup needs: the
     cluster Secret (re-created, endpoints and username synced, as in step 3), the S3 Service, and the
     group's Deployment, which the cluster that ran it may have taken along when it was deleted meanwhile.
     A paused cluster skips the Secret: there is no WEKA to reach.
   - Accesses need no check: a claim waits for its accesses, and a Bucket outlives its claim.
2. Then the Deployment and default classes. The Secret and Service go with the cluster (owner references).

With the COSI CRDs gone, class deletion is skipped and everything else proceeds.

### RBAC
Chart `templates/cosi/rbac.yaml`, only with `cosi.installationEnabled`:
- ServiceAccount `weka-cosi`;
- ClusterRole `<prefix>-cosi`: Buckets and BucketAccesses (with status and finalizers), events, and Secrets
  in all namespaces (access Secrets, stored keys, cluster Secrets);
- Role `weka-cosi-leader-election`: leases in the operator namespace.

The operator itself gets rules for the COSI classes and `list` on Buckets.

## Design decisions

| Decision | Why | Rejected |
|---|---|---|
| COSI `v1alpha2` only | the current API; v1alpha1 cannot run beside a v1alpha2 controller and has no migration | supporting both |
| Driver in the weka-operator repo and release, image `weka-cosi` with the operator's version | one release flow; the operator pins the driver it deploys | a separate repo and chart |
| The operator never installs the COSI core | it is cluster-wide and may already serve other vendors' drivers | bundling the controller and CRDs |
| Own small APIv3 JSON-RPC client | the driver needs about ten methods; APIv3 is WEKA's versioned API for outside clients | REST API v2: it wraps the obsolete JSON-RPC v1 methods, needs user UUID lookups and has no at-most-once request ids for safe failover |
| Login user role TenantAdmin | the least role that manages S3 buckets, users and policies of the org | ClusterAdmin |
| One S3 user and IAM policy per BucketAccess | per-application keys that can be revoked alone | one shared user per class |
| Key issued once and stored | WEKA shows a key once and replaces it on every issue, while the sidecar re-grants all the time | re-issuing per grant (breaks running apps) |
| Driver in the operator namespace, one Deployment per group | like the embedded CSI controller | a driver per cluster namespace |
| Default classes `Retain`, naming their cluster Secret | safe default for data; buckets keep reaching their cluster when another cluster runs the group's driver | `Delete` default |
| Cluster GUID inside bucket ids | a key is never granted on another cluster's bucket; deletion finds a cluster's Buckets | trusting the class Secret |
| Static buckets never destroyed, even with `Delete` (logged as a warning) | the driver did not create them; [KEP-1979](https://github.com/kubernetes/enhancements/tree/master/keps/sig-storage/1979-object-storage-support): "setting the deletion policy to Delete for a brownfield bucket should be disallowed" | honouring `Delete` as the sidecar asks (other S3 drivers send a plain delete, which succeeds only on an empty bucket) |
| Unknown class parameters rejected | typos fail loudly | ignoring them |
| Revoke refuses without the cluster Secret | a missing Secret may be mid-rotation; succeeding would leave the user and key live on WEKA | — |
| WekaCluster deletion waits for its Buckets while the driver can delete them | deleting the cluster Secret first would leave them impossible to delete | finalizer removal by hand |
| Helm `cosi.installationEnabled`, plus a WekaPolicy switch that can only turn COSI off | only the chart can install the driver's RBAC (the operator has no RBAC rights) and images, and under OLM they come from the bundle; the policy switch matches CSI for runtime control | a policy-only switch (would need the operator to create RBAC) |
| Tech Preview, off by default, not in OLM | the COSI API is alpha; the sidecar image is not Red Hat-certified | — |
| Expand clusters get no driver | they skip all operator users and setup on the existing system | — |
| One replica and an in-process lock | grants are rare; the lock makes check-then-create on one account safe | per-account locks, several replicas |

## Development and tests
- Build: `make build-weka-cosi` (`bin/weka-cosi`). Image: the `weka-cosi` target of `image.Dockerfile` (UBI 9
  micro with the operator image's labels and `/licenses`, non-root, multi-arch), pushed by
  `build-release.sh` as `weka-cosi` (`weka-cosi-dev` off `release/*`).
- Driver tests: `go test ./cmd/weka-cosi/... ./internal/cosi/...` run the RPCs against the in-memory WEKA
  `internal/cosi/weka/wekatest` (which also emulates the once-per-id requests) and a fake Kubernetes client.
- Operator tests: `go test ./internal/controllers/wekacluster/ -run 'Cosi|Graceful'`.
- End-to-end checks are manual on a lab cluster; weka-k8s-testing has no COSI flow yet.
