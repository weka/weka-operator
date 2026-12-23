# COSI driver: design and internals

How `weka-cosi` and its operator integration are built, and why. For installing and using it, see the
user guide [`operator/operations/cosi-driver.md`](../operator/operations/cosi-driver.md); this page does
not repeat it.

## Components and responsibilities

| Component | Code | Does |
|---|---|---|
| COSI core (upstream, installed by the admin) | — | CRDs `objectstorage.k8s.io/v1alpha2`; the controller turns a `BucketClaim` into a `Bucket` and resolves classes |
| `objectstorage-sidecar` (upstream) | — | runs in the driver pod, watches COSI objects for its driver name, calls the driver over gRPC on a Unix socket, writes access Secrets |
| `weka-cosi` driver | `cmd/weka-cosi`, `internal/cosi/` | COSI Identity + Provisioner gRPC servers; creates buckets, S3 users, policies and keys through WEKA APIv3 JSON-RPC |
| Operator | `internal/controllers/wekacluster/funcs_cosi.go`, chart `templates/cosi/` | per WekaCluster: WEKA login user, cluster Secret, S3 Service, driver Deployment, default classes; removal |

Driver packages:

| Package | Role |
|---|---|
| `internal/cosi/weka` | APIv3 JSON-RPC client: login and re-login, endpoint failover, typed errors; `wekatest` is an in-memory fake server |
| `internal/cosi/clusters` | cluster Secret → WEKA client cache, per Secret; GUID and org lookup |
| `internal/cosi/clustersecret` | cluster Secret keys and class parameter names (shared with the operator) |
| `internal/cosi/credstore` | stored-key Secrets |
| `internal/cosi/driver` | RPC handlers, id and parameter parsing, policy builder, error mapping |

## Design decisions

| Decision | Why | Rejected |
|---|---|---|
| COSI `v1alpha2` only | the current API; v1alpha1 cannot run beside a v1alpha2 controller and has no migration | supporting both |
| Driver in the weka-operator repo and release, own image `weka-cosi` with the operator's version | one release flow; the operator pins the driver it deploys | a separate repo and chart |
| The operator never installs the COSI core | it is cluster-wide and may already serve other vendors' drivers | bundling the controller and CRDs |
| Own small APIv3 JSON-RPC client | the driver needs about ten methods and calls WEKA from its own pod | — |
| Login user role **TenantAdmin** in org `Root` | the least role that manages S3 buckets, users and policies of the org | ClusterAdmin |
| One S3 user + one IAM policy per BucketAccess | per-application keys that can be revoked alone; least privilege | one shared user per class |
| Key issued once and stored in a Secret in the driver namespace | WEKA shows a key once and rotates it on every issue, while the sidecar re-grants on every reconcile | re-issuing per grant (breaks running apps); reading the key back from WEKA |
| Driver in the operator namespace, one Deployment per `cosiGroup` | like the embedded CSI controller; no driver per application namespace | a driver per cluster namespace |
| Default classes per group, `Retain`, naming their cluster Secret | safe default for data; buckets keep reaching their cluster when another cluster runs the group's driver | `Delete` default |
| Cluster GUID inside bucket ids | a key for one cluster is never granted on another cluster's bucket | trusting the class Secret |
| Static buckets never destroyed | the driver did not create them | honouring `Delete` |
| Unknown class parameters rejected | typos fail loudly instead of creating a bucket with defaults | ignoring them |
| Revoke refuses without the cluster Secret | a missing Secret may be mid-rotation; succeeding would leave the user and key live on WEKA | succeeding when the Secret is missing |
| WekaCluster deletion waits for the Buckets provisioned on it | without the Secret, their deletion and their accesses' revoke could never finish; matched by the cluster GUID in the bucket id, which stays right after group or Secret changes | documenting finalizer removal; matching by driver name and Secret parameters |
| Tech Preview, off by default, out of OLM | COSI API is alpha; the sidecar image is not Red Hat-certified (OP-552) | — |
| Expand clusters get no driver | they skip all operator users and setup on the existing system | deploying and removing the user there |
| One replica + in-process lock | grants are rare; the lock makes check-then-create on one account safe | per-account locks, multiple replicas |

## Data model

### Identifiers and names

| Object | Value | Set by |
|---|---|---|
| Driver name | `<group>.cosi.weka.io` | operator (`--driver-name`) |
| Group | `spec.cosiConfig.cosiGroup`, default `<cluster>.<namespace>` | operator |
| Bucket name on WEKA | `bc-<BucketClaim uid>` | COSI |
| Bucket id | `<cluster GUID>/bc-<uid>`; static: the plain WEKA bucket name | driver |
| Account id | `ba-<BucketAccess uid>` | COSI |
| WEKA S3 user and IAM policy | `cosi-<account id>` | driver |
| Stored-key Secret | `weka-cosi-<account id>`, driver namespace | driver |
| WEKA login user | `wekacosi<last segment of the WekaCluster UID>` | operator |
| Cluster Secret | `weka-cosi-<cluster>`, cluster namespace | operator |
| S3 Service | `weka-s3-<cluster>`, cluster namespace | operator |
| Deployment | `weka-cosi-<group>`, operator namespace | operator |
| Default classes | `weka-<group>` (BucketClass and BucketAccessClass) | operator |

The `cosi-` prefix keeps the driver's WEKA users apart from other users of the org; grant and revoke only
touch `cosi-*` users. Account ids are at most 123 characters, so `cosi-<id>` fits WEKA's 128.

Kubernetes names from the group: lowercased, characters other than `a-z0-9-` become `-`, and a name that
changed gets an 8-character hash of the original (prefix + group), so `x-y.z` and `x.y-z` do not collide.
Names over 63 characters are cut and hashed. The default group puts `w` before a part that starts with a
digit and adds a hash of the original (`1db.ns` → `w1db.ns-1a2b3c4d`): the sidecar checks every
`.`-separated part of the driver name as a DNS-1035 label.

### Cluster Secret (`weka-cosi-<cluster>`)
The driver's WEKA login; keys of a csi-wekafs API secret plus three. Owned by the WekaCluster.

| Key | Value |
|---|---|
| `username`, `password`, `organization` | login user, generated password, `Root` |
| `endpoints` | comma-separated `host:port` of all operational drive and compute containers, sorted (a reorder would rewrite the Secret and force a re-login), filtered by `spec.csiConfig.endpointsSubnets`, refreshed every minute |
| `scheme` | `https` |
| `caCertificate` | optional PEM CA; used for the API and passed to applications as `COSI_CERTIFICATE_AUTHORITY` |
| `s3Endpoint` | `https://weka-s3-<cluster>.<namespace>.svc:<lbPort>` |
| `allowInsecureHttps` | `"true"` unless `enforceTrustedHttps` |

Annotation `weka.io/cosi-password-pending: "true"` marks a new Secret whose password is not yet set on
the WEKA user.

### Stored-key Secret (`weka-cosi-<account id>`)
Label `app.kubernetes.io/managed-by=weka-cosi`, type Opaque:

| Key | Value |
|---|---|
| `accessKey`, `secretKey` | the issued S3 key pair |
| `fingerprint` | SHA-256 of a JSON document with the class parameters and the buckets (sorted by id) with their three access modes. Its shape must not change, or stored keys stop matching their re-grants. |
| `clusterGUID` | GUID of the WEKA cluster that issued the key |
| `organization` | id of the WEKA org the driver was logged in to |

The driver namespace therefore holds every issued key: whoever can read Secrets there can read them all.

### Labels and annotations

| Name | On | Meaning |
|---|---|---|
| `weka.io/cosi-cluster-uid` | Deployment, default classes | UID of the WekaCluster that created it; the ownership check for groups |
| `app.kubernetes.io/created-by=weka-operator` | Deployment, default classes | created by the operator |
| `weka.io/cosi-driver-hash` | Deployment pod template | hash of the desired pod template; a change rewrites the Deployment |
| `weka.io/cosi-password-pending` | cluster Secret | password not yet set on the WEKA user |
| `app.kubernetes.io/managed-by=weka-cosi` | stored-key Secrets | written by the driver |

## Driver

### WEKA API client
- Requests go to the Secret's `endpoints` in turn; no answer or `NotLeaderException` moves to the next one.
- Every request has a random JSON-RPC id: WEKA runs a request at most once per id, so a resent request is
  safe. (A constant id made WEKA replay the first answer for every later create.)
- Login before the access token expires and once more after an `unauthorized` answer.
- First use of a Secret checks APIv3 ≥ 3.4 and reads the cluster GUID and org id; both are re-read at
  least every 5 minutes, so a Secret whose endpoints start reaching another cluster is noticed.

### RPCs

| RPC | WEKA calls | Idempotency and checks |
|---|---|---|
| CreateBucket | `createS3Bucket(name, fs, quota)` | exists in this tenant with the same filesystem and quota → success (a missing quota is set); other settings or another tenant's bucket → `AlreadyExists` |
| GetBucket (static) | `listS3Buckets` | `NotFound` if absent; an id with a GUID is `InvalidArgument`; `filesystem` or `hardQuota` that differ from the bucket are `AlreadyExists` (never changed; unset matches anything) |
| DeleteBucket | `destroyS3Bucket` | missing → success; not empty → `FailedPrecondition`; static ids are never destroyed |
| GrantBucketAccess | `createUser` (S3 role, random unused password) → `addS3Policy` (upsert) → `attachS3Policy` → `ensureS3UserKeys` once → store | all buckets must carry the class Secret's GUID; see re-grant below |
| RevokeBucketAccess | `deleteUser` → `removeS3Policy` → delete stored key | each "already gone" is success; refuses (`FailedPrecondition`) if the stored key came from another cluster or org, or a bucket belongs to another cluster |

Re-grant (every sidecar reconcile and restart), with a stored key:
- same fingerprint: re-create the user and policy if they drifted, return the stored key;
- user had to be re-created, or the stored GUID differs: issue a new key and replace the stored one (the
  dead stored key is dropped first, so a failed issue retries with a new one);
- different fingerprint: `AlreadyExists`;
- class Secret now points at another cluster than the stored key's: `FailedPrecondition`, nothing changes.

Policy: one statement per resource kind, buckets with the same actions share it; exact action names only
(WEKA rejects wildcards). A policy over 2048 bytes is `InvalidArgument`.

Errors map by WEKA exception type; WEKA message bodies are never returned to COSI (they may echo request
data) and go to the driver log.

### Known limits
- Revoking an access whose stored key Secret is gone, through a class Secret now pointing at another
  cluster, is not detected for static buckets (their ids carry no GUID); the user stays on the old cluster.
- If a hand-deleted WEKA user's re-create fails in a way the driver cannot see (lost answer, process death
  before the stored key is dropped), re-grants return the old key; WEKA cannot report a stale key. Remedy in
  the user guide.
- The issued key reaches the S3 gateways asynchronously; on WEKA 6.1.1 it worked on the first request,
  about 2 s after the Secret appeared, so the driver does not probe it.

## Operator integration

### Reconcile flow
Steps after `CondS3ClusterCreated`, every minute (throttled), when `cosi.installationEnabled` and the
cluster is not an expand cluster:

1. CRD check: an uncached List (limit 1) of BucketClasses and of BucketAccessClasses through the API
   reader; either kind missing counts as missing. The cached RESTMapper keeps
   mappings of deleted CRDs, so NoMatch and NotFound both mean "missing".
2. Condition `Deploying` before the first object, and when a True condition names another group, so a
   first deployment or a group change that fails midway is cleaned up (even if the group is changed back).
3. Cluster Secret, then the WEKA user. The user is ensured (exec in a WEKA container) only until the first
   successful deployment or while the Secret is password-pending; after that it is not checked, like the
   CSI and client users.
4. S3 Service: selector `weka.io/mode=s3` and `weka.io/cluster-id`; S3 pods are host-network, so traffic goes
   to node IPs where envoy serves `lbPort`.
5. Deployment: created or rewritten when the hash annotation changes; the `Recreate` strategy
   (the new pod starts only after the old one terminated) and the sidecar's leader election keep one
   active driver. Owned by the operator Deployment, since a
   cluster in another namespace cannot own it.
6. Default classes (unless `classCreationDisabled`): created once, never updated.
7. Until the condition is True with the current message (it names the group and the class setting), the
   cluster's Deployments and classes of other groups are deleted, each with a UID precondition (the lists are
   cached, and another cluster of the group may have re-created the object); in the steady state nothing is
   listed.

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
  Deployed --> BucketsInUse: WekaCluster deleted or COSI off while Buckets are on it
  BucketsInUse --> [*]: Buckets gone, removal or deletion done
```

The condition's presence marks that driver objects or the WEKA user may exist; removal runs while it is
present and COSI is off for the cluster.

### Groups and takeover
The first cluster of a group creates the Deployment and default classes, labelled with its UID; the others
leave them alone. If the labelled cluster no longer exists, the next cluster takes the Deployment and the
classes over within a minute, with its own Secret as default. A Deployment or class with the name but
without the label was not created by the operator: classes are left alone, a Deployment is an error. The
cluster Secret and S3 Service carry the WekaCluster as controller; one with that name but another
controller (or none) is an error, never adopted.

### Removal
- COSI turned off or S3 cluster destroyed: first the same Bucket wait as for deletion (below), so the driver
  and Secret stay while Buckets need them; then Deployment and default classes, then the cluster Secret and
  Service (only if this WekaCluster controls them, deleted with a UID precondition), then the WEKA user,
  then the condition. The Secret goes before the user: if COSI is enabled
  again before the user delete succeeds, the new Secret re-sets the remaining user's password through the
  password-pending path.
- WekaCluster deleted: first waits (condition reason and event `CosiBucketsInUse`, naming up to 5 Buckets,
  retried every minute; checked even when COSI is off, and before graceful deletion pauses any container)
  while a Bucket's `status.bucketID` starts with the cluster's `status.clusterID` + `/`. The Bucket CRD has
  no selectable field, so Buckets are listed through the API reader in pages of 500, stopping at the first
  page with a match. Static Buckets (no GUID in the id) are not counted. Accesses need no check, since a
  claim waits for its accesses and a Bucket outlives its claim. Then the Deployment and classes; the Secret
  and Service are owned by the cluster.
- With the COSI CRDs gone, class deletion is skipped; everything else proceeds.

### RBAC
Chart `templates/cosi/rbac.yaml`, only with `cosi.installationEnabled`: ServiceAccount `weka-cosi`; ClusterRole
`<prefix>-cosi` with Buckets and BucketAccesses (and their status and finalizers), events, and Secrets in all
namespaces (access Secrets, stored keys, cluster Secrets); Role `weka-cosi-leader-election` for leases in the
operator namespace. The operator itself gets rules for COSI classes and `list` on Buckets.

## Development and tests
- Build: `make build-weka-cosi` (`bin/weka-cosi`). Image: the `weka-cosi` target of `image.Dockerfile` (UBI 9
  micro with the operator image's labels and `/licenses`, non-root, multi-arch), pushed by
  `build-release.sh` as `weka-cosi` (`weka-cosi-dev` off `release/*`).
- Driver tests: `go test ./cmd/weka-cosi/... ./internal/cosi/...` run the RPCs against the in-memory WEKA
  server `internal/cosi/weka/wekatest` (which also emulates exactly-once ids) and a fake Kubernetes client.
- Operator tests: `go test ./internal/controllers/wekacluster/ -run Cosi`.
- End-to-end checks are manual on a lab cluster (no COSI flow in weka-k8s-testing yet).
