# WEKA COSI Driver (weka-cosi)

## Overview
`weka-cosi` is a [COSI](https://github.com/kubernetes-sigs/container-object-storage-interface) driver
for WEKA S3. Applications ask for a bucket with a `BucketClaim` and for scoped S3 keys with a
`BucketAccess`; the driver creates the bucket, an S3 user and an IAM policy on WEKA, and COSI writes
the keys into a Secret in the application namespace. The operator deploys and removes the driver for
every WekaCluster with S3.

- COSI API: `objectstorage.k8s.io/v1alpha2` (COSI `v0.3.0-rc1`). v1alpha1 is not supported. COSI `v0.3.0` final
  is not released yet; when it is, the driver and the sidecar image are updated together in an operator
  release.
- WEKA: APIv3 3.4 or newer (WEKA 5.1.30+), with an S3 cluster (see `weka-s3.md`).
- Protocol: S3 with access keys (`authenticationType: Key`) only. `ServiceAccount` authentication is not
  supported (see [Who can use a key](#who-can-use-a-key)).

> **Tech Preview.** COSI support is off by default (Helm `cosi.installationEnabled: false`). The COSI API
> itself is alpha (`v1alpha2`, release candidate), and the sidecar is an upstream staging image.

```mermaid
flowchart LR
  subgraph app["Application namespace"]
    claim[BucketClaim] ~~~ access[BucketAccess]
    creds[Secret with S3 keys] --> pod[Pod]
  end
  subgraph core["COSI core (admin installs)"]
    ctrl[objectstorage-controller]
  end
  subgraph opns["Operator namespace"]
    op[weka-operator]
    subgraph drv["Deployment weka-cosi-(group)"]
      sidecar[objectstorage-sidecar] -- gRPC --> driver[weka-cosi]
    end
  end
  subgraph wc["WekaCluster namespace"]
    csecret["Secret weka-cosi-(cluster)"]
    svc["Service weka-s3-(cluster)"]
  end
  weka[(WEKA cluster:<br/>APIv3, S3)]
  claim --> ctrl --> sidecar
  access --> sidecar
  sidecar -- writes --> creds
  op -. creates .-> drv & csecret & svc
  driver -- reads --> csecret
  driver -- "buckets, users, policies, keys" --> weka
  pod -- S3 --> svc --> weka
```

How it is built and why: [COSI driver design](../../dev/cosi-driver.md).

## How it is deployed
weka-cosi ships with the operator but runs as its own image, in its own Deployment:

- **Image:** `quay.io/weka.io/weka-cosi`, built from this repository and released with every operator
  release under the same version. `cosi.image.tag` defaults to the chart version, so the operator and the
  driver always match.
- **Deployed by the operator, not by Helm.** Helm passes the images and settings to the operator (the
  `cosi.*` [values](#helm-values)) and installs the driver's RBAC. With COSI on, the operator creates the
  driver Deployment and the objects it needs for each WekaCluster once its S3 cluster exists (see
  [Objects the operator creates](#objects-the-operator-creates)).
- **The driver pod:** one replica in the operator namespace, ServiceAccount `weka-cosi`, the WekaCluster's
  tolerations. Two containers share a Unix socket: `weka-cosi` (the driver, talks to WEKA) and the upstream
  `objectstorage-sidecar` (watches COSI objects, calls the driver, writes access Secrets).
- **Upgrades:** an operator upgrade updates the driver image in every driver Deployment. The Deployment uses
  `Recreate`: the old pod stops before the new one starts, so COSI requests wait a few seconds.
- **Not installed by the operator:** the COSI core (CRDs and `objectstorage-controller`). An admin installs
  it once per Kubernetes cluster ([Quick start](#quick-start), step 1). Without its CRDs the operator
  deploys nothing and reports `CrdsMissing`.

## Quick start
Prerequisites: a WekaCluster with an S3 cluster (`s3Containers`, see `weka-s3.md`).

1. Install the COSI core (CRDs and controller). The operator never installs it. At `v0.3.0-rc1` the
   controller Deployment names a dated staging image; set it to
   `gcr.io/k8s-staging-sig-storage/objectstorage-controller:v0.3.0-rc1` (for example with
   `kustomize edit set image` on a local copy) so controller and sidecar match:
   ```bash
   kubectl apply -k 'https://github.com/kubernetes-sigs/container-object-storage-interface//?ref=v0.3.0-rc1'
   ```
2. Enable COSI in the operator's Helm values, with the sidecar image of the same COSI release:
   `--set cosi.installationEnabled=true --set cosi.sidecarImage=gcr.io/k8s-staging-sig-storage/objectstorage-sidecar:v0.3.0-rc1`
   (see [Helm values](#helm-values), also for `helm upgrade --reuse-values`).
3. Within a minute the WekaCluster reports the driver, and its default classes exist:
   ```bash
   kubectl get wekacluster <cluster> -n <ns> \
     -o jsonpath='{.status.conditions[?(@.type=="CosiDriverDeployed")].message}'
   # driver <cluster>.<ns>.cosi.weka.io, Deployment weka-operator-system/weka-cosi-<cluster>-<ns>-1a2b3c4d
   kubectl get bucketclass -l weka.io/cosi-cluster-uid=$(kubectl get wekacluster <cluster> -n <ns> -o jsonpath='{.metadata.uid}')
   # weka-<cluster>-<ns>-5e6f7a8b
   ```
4. Ask for a bucket and keys, and use them in a pod. `<class>` is the class name from step 3; the
   BucketClass and BucketAccessClass have the same name.
   ```yaml
   apiVersion: objectstorage.k8s.io/v1alpha2
   kind: BucketClaim
   metadata:
     name: data
     namespace: demo
   spec:
     bucketClassName: <class>
     protocols: [S3]
   ---
   apiVersion: objectstorage.k8s.io/v1alpha2
   kind: BucketAccess
   metadata:
     name: data-rw
     namespace: demo
   spec:
     bucketAccessClassName: <class>
     protocol: S3
     bucketClaims:
       - bucketClaimName: data
         accessSecretName: data-rw-creds   # the Secret COSI writes for the pod
         accessModes:
           objectData: ReadWrite
   ---
   apiVersion: v1
   kind: Pod
   metadata:
     name: s3-app
     namespace: demo
   spec:
     containers:
       - name: aws
         image: amazon/aws-cli
         command: [sh, -c, 'date | aws s3 cp - s3://$BUCKET_NAME/now.txt --no-verify-ssl && sleep infinity']
         envFrom:
           - secretRef:
               name: data-rw-creds   # BUCKET_NAME, AWS_ENDPOINT_URL, AWS_ACCESS_KEY_ID, ...
   ```
5. Check it:
   ```bash
   kubectl get bucketclaim data -n demo -o jsonpath='{.status.boundBucketName}'   # bc-<claim uid>
   kubectl get secret data-rw-creds -n demo                                     # written by COSI
   kubectl logs s3-app -n demo
   ```

The pod gets every key of the [access Secret](#access-secret) as an environment variable; AWS SDKs and the
AWS CLI read the `AWS_*` ones without configuration. `--no-verify-ssl` is needed while WEKA uses its
default certificate (see [TLS](#tls)).

## Use cases

### A bucket with a quota on a chosen filesystem, deleted with its claim
The default classes keep buckets (`Retain`) and use the S3 cluster's default filesystem. Make your own
class for other settings; take `driverName` and the Secret from the default class:

```yaml
apiVersion: objectstorage.k8s.io/v1alpha2
kind: BucketClass
metadata:
  name: weka-scratch
spec:
  driverName: <cluster>.<ns>.cosi.weka.io          # spec.driverName of the default class
  deletionPolicy: Delete                           # destroy the WEKA bucket when the claim is deleted
  parameters:
    secretName: weka-cosi-<cluster>
    secretNamespace: <ns>
    filesystem: scratch
    hardQuota: 100Gi
```
A bucket that still has objects is not destroyed: the delete is retried until it is emptied.

### Read-only keys, or one key for several buckets
Each BucketAccess gets its own S3 user and key. List several claims to cover them with one key (at most
16 read-write buckets), and set the access per claim:

```yaml
spec:
  bucketAccessClassName: <class>
  protocol: S3
  bucketClaims:
    - bucketClaimName: data
      accessSecretName: reader-data
      accessModes:
        objectData: ReadOnly          # GetObject + ListBucket
    - bucketClaimName: results
      accessSecretName: reader-results
      accessModes:
        objectData: ReadWrite
```
Each claim gets its own Secret with the same key. See [Access modes](#access-modes).

### Use an existing WEKA bucket
An admin creates the `Bucket` object for a bucket that already exists on WEKA, naming the claim allowed to
bind to it; the claim uses `existingBucketName` instead of a class. Such a bucket is never destroyed, even
with `deletionPolicy: Delete`, and never changed: `filesystem` or `hardQuota` in its parameters must match
the bucket, or the claim fails with `AlreadyExists`.

```yaml
apiVersion: objectstorage.k8s.io/v1alpha2
kind: Bucket
metadata:
  name: legacy-data
spec:
  driverName: <cluster>.<ns>.cosi.weka.io
  existingBucketID: legacy-data          # the WEKA bucket name
  deletionPolicy: Retain
  protocols: [S3]
  parameters:
    secretName: weka-cosi-<cluster>
    secretNamespace: <ns>
  bucketClaimRef:
    name: legacy
    namespace: demo
---
apiVersion: objectstorage.k8s.io/v1alpha2
kind: BucketClaim
metadata:
  name: legacy
  namespace: demo
spec:
  existingBucketName: legacy-data
  protocols: [S3]
```

### Several WekaClusters
By default every WekaCluster gets its own driver and classes. To run one driver for several clusters, give
them the same `cosiGroup` ([WekaCluster settings](#wekacluster-settings)). The default classes then belong
to one of them; each other cluster needs its own classes naming its Secret:

```yaml
apiVersion: objectstorage.k8s.io/v1alpha2
kind: BucketClass
metadata:
  name: weka-cluster-b
spec:
  driverName: shared.cosi.weka.io                  # <cosiGroup>.cosi.weka.io
  deletionPolicy: Retain
  parameters:
    secretName: weka-cosi-cluster-b
    secretNamespace: ns-b
```
and a `BucketAccessClass` with the same `driverName` and `parameters`, plus `authenticationType: Key` and
`multiBucketAccess: MultipleBuckets`. If the cluster running the driver is removed or moves to another
group, another cluster of the group runs it within a minute; the default classes it re-creates then name
its own Secret. Existing Buckets keep the Secret they were created with.

## Configuration

### Helm values

| Value | Default | Meaning |
|---|---|---|
| `cosi.installationEnabled` | `false` | Deploy weka-cosi for every WekaCluster with S3, and install its RBAC. |
| `cosi.classCreationDisabled` | `false` | Do not create the default classes; turning it on later deletes the ones already created. |
| `cosi.image.repository`, `cosi.image.tag` | `quay.io/weka.io/weka-cosi`, chart version | Driver image. |
| `cosi.sidecarImage` | none, required | Upstream sidecar image, from the same COSI release as the COSI core. The chart refuses a tag older than `v0.3.0` (release candidates count) or one that is not a version. |

The sidecar writes access Secrets in any namespace that has a `BucketAccess`, so the COSI ClusterRole grants
cluster-wide Secret access and is not limited by `rbac.namespaces`.

With `cosi.installationEnabled: true` the chart fails to render if either image is empty. The sidecar
image has no default, so always set it. A `helm upgrade --reuse-values` from a release without COSI
keeps the old values, which have no `cosi` images, so set the driver image too:

```bash
helm upgrade ... --reuse-values \
  --set cosi.installationEnabled=true \
  --set cosi.image.repository=quay.io/weka.io/weka-cosi \
  --set cosi.sidecarImage=gcr.io/k8s-staging-sig-storage/objectstorage-sidecar:v0.3.0-rc1
```

The OLM bundle keeps COSI off and leaves both images out of `relatedImages`: they are not Red Hat-certified
yet.

### Configuration WekaPolicy
Like CSI, COSI can be turned off at runtime, without a Helm upgrade, in the configuration WekaPolicy (at
most one, in the operator namespace; add `cosi` to it if it exists):

```yaml
apiVersion: weka.weka.io/v1alpha1
kind: WekaPolicy
metadata:
  name: weka-operator-config
  namespace: weka-operator-system
spec:
  payload:
    configurationPayload:
      cosi:
        installationEnabled: false   # unset: follow the Helm value
```

It only turns COSI off, or on again: with Helm `cosi.installationEnabled: false` the driver has no RBAC and
no images, so the policy cannot turn it on. Turning it off removes the operator's COSI objects as Helm off
does ([Deleting](#deleting)), while the RBAC stays.

### WekaCluster settings

```yaml
spec:
  cosiConfig:
    cosiGroup: shared          # default: <cluster name>.<namespace>
    enforceTrustedHttps: false # true: verify the WEKA management API certificate
```

| Field | Meaning |
|---|---|
| `cosiGroup` | Clusters with the same group share one driver, `<group>.cosi.weka.io`. At most 40 characters: lowercase letters, digits, `-` and `.`, and each `.`-separated part starts with a letter. Changing it gives the cluster a new driver and classes; Buckets and BucketAccesses made through the old group are no longer served. |
| `enforceTrustedHttps` | Verify the WEKA management API certificate. Leave it off while the cluster uses WEKA's default certificate (see [TLS](#tls)). |

The driver is deployed once the cluster's S3 cluster exists. Clusters with `expandEndpoints` (joining an
existing WEKA system) get no driver.

### Class parameters
Unknown parameters are rejected (`InvalidArgument`); the claim or access stays failed and nothing is
created on WEKA. A static `Bucket` takes the same parameters in `spec.parameters`.

| Parameter | Class | Meaning |
|---|---|---|
| `secretName` | both | Cluster Secret of the WEKA cluster to use. Default: the Secret of the cluster that runs the driver. |
| `secretNamespace` | both | Namespace of `secretName`. Default: the driver's (operator) namespace, so set it whenever you set `secretName`. |
| `filesystem` | BucketClass | WEKA filesystem for new buckets. Default: the S3 cluster default filesystem. |
| `hardQuota` | BucketClass | Bucket hard quota as a Kubernetes quantity (`500M`, `10Gi`). Default: none. |

The default classes use `deletionPolicy: Retain`, `authenticationType: Key` and
`multiBucketAccess: MultipleBuckets`, and name their cluster's Secret.

## What you get

### Objects the operator creates
For each WekaCluster with S3, while COSI is on:

| Object | Name | Where | What for |
|---|---|---|---|
| Driver Deployment | `weka-cosi-<group>` | operator namespace | Runs the driver and the sidecar. One per [group](#wekacluster-settings): the first cluster of a group creates it, the others use it. |
| `BucketClass` | `weka-<group>` | cluster-scoped | Default class for BucketClaims: `deletionPolicy: Retain`, buckets on the S3 cluster's default filesystem. |
| `BucketAccessClass` | `weka-<group>` | cluster-scoped | Default class for BucketAccesses: S3 access keys (`authenticationType: Key`), several buckets per access. |
| Cluster Secret | `weka-cosi-<cluster>` | cluster namespace | The driver's WEKA login and addresses, including `s3Endpoint` ([all keys](../../dev/cosi-driver.md#cluster-secret-weka-cosi-cluster)). |
| S3 Service | `weka-s3-<cluster>` | cluster namespace | ClusterIP Service in front of the S3 pods, on the S3 client port. Applications reach S3 through it (`AWS_ENDPOINT_URL`). |
| WEKA user | `wekacosi<id>`, role TenantAdmin, org `Root` | WEKA cluster | The login stored in the cluster Secret. |

- **Created** once the cluster's S3 cluster exists and the COSI CRDs are installed. With
  `cosi.classCreationDisabled: true` the two classes are not created; write your own (see
  [Class parameters](#class-parameters)).
- **Kept up to date:** the Deployment follows operator upgrades and setting changes. Classes are created once,
  because Kubernetes does not allow changing them.
- **Removed** when COSI is turned off, the S3 cluster is destroyed or the WekaCluster is deleted (see
  [Deleting](#deleting)).
- **Never created or deleted by the operator:** BucketClaims, Buckets, BucketAccesses, access Secrets, and
  the buckets, users and keys the driver creates on WEKA for them.

The Helm chart (not the operator) adds the driver's RBAC: ServiceAccount `weka-cosi` and a leader-election
Role in the operator namespace, and ClusterRole and ClusterRoleBinding `<prefix>-cosi`.

If a Deployment, Secret or Service with one of these names already exists and the operator did not create
it, it is left alone and the driver is not deployed. The error `... exists and is not managed by the
operator` is only in the operator log and traces: the condition stays `CosiDriverDeploying` (or True with its
old message, if the driver was deployed before). A class with the default name that the operator did not
create is left alone and used as it is.

Group names are made Kubernetes-safe: other characters become `-` and a short hash is added, so the default
group gives names like `weka-cosi-<cluster>-<ns>-1a2b3c4d`. Per bucket and access the driver creates, on
WEKA, bucket `bc-<BucketClaim uid>` and S3 user and policy `cosi-ba-<BucketAccess uid>`.

### Secrets
Three kinds of Secret take part; the first two start with `weka-cosi-`, so they are easy to mix up.

| Secret | Written by | Where | How many | Holds | Removed when |
|---|---|---|---|---|---|
| Cluster Secret `weka-cosi-<cluster>` | operator | cluster namespace | one per WekaCluster | the driver's own WEKA login (TenantAdmin), API endpoints, `s3Endpoint`, optional CA | COSI is turned off, the S3 cluster is destroyed or the WekaCluster is deleted |
| Stored key `weka-cosi-ba-<BucketAccess uid>` | driver | operator namespace | one per BucketAccess | the S3 key pair issued for that access. WEKA shows a key only once, so this is the driver's copy, used to answer COSI's repeated grants | the BucketAccess is deleted |
| Access Secret (`accessSecretName`) | COSI sidecar | application namespace | one per BucketAccess | what the application reads: the key from the stored key plus the bucket info (see [Access Secret](#access-secret)) | the BucketAccess is deleted |

Whoever can read Secrets in the operator namespace can read every issued key.

### Access Secret
The Secret named in `accessSecretName` holds `BUCKET_NAME`, `AWS_ENDPOINT_URL`
(`https://weka-s3-<cluster>.<ns>.svc:<port>`), `AWS_DEFAULT_REGION` (`us-east-1`; WEKA accepts any region),
`AWS_S3_ADDRESSING_STYLE` (`path`), `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY`, `COSI_PROTOCOL` (`S3`)
and, if the cluster Secret has a CA, `COSI_CERTIFICATE_AUTHORITY`. It is owned by the BucketAccess.

`AWS_ENDPOINT_URL` is the S3 Service of the WekaCluster: the operator writes its URL into the cluster
Secret (`s3Endpoint`), the driver returns it for each bucket and access, and the COSI sidecar puts it into
the Bucket's `status.bucketInfo` and into this Secret under the standard COSI key names. Keys
are not rotated: delete and re-create the BucketAccess for a new key, and restart pods that read it as
environment variables.

### Access modes
Each `BucketAccess` gets one S3 user and one IAM policy over all its buckets. A category left unset gets no
actions.

| Category | ReadOnly | WriteOnly | ReadWrite |
|---|---|---|---|
| objectData (`bucket/*`) | GetObject, plus ListBucket on `bucket` | PutObject, AbortMultipartUpload, ListMultipartUploadParts | ReadOnly + WriteOnly + DeleteObject |
| objectMetadata (`bucket/*`) | GetObjectTagging | PutObjectTagging | Get/Put/DeleteObjectTagging |
| bucketMetadata (`bucket`) | GetBucketTagging, GetBucketLocation | PutBucketTagging | Get/PutBucketTagging, GetBucketLocation |

The policy names only the buckets of that BucketAccess. It allows no listing of other buckets and no bucket
creation or deletion. WriteOnly cannot delete objects, but it can replace bucket and object tags, also with
an empty set: S3 has no separate permission for that.

### Who can use a key
Only `authenticationType: Key` is supported: the driver issues a static S3 key pair and COSI writes it into
the access Secret.

- **Kubernetes RBAC on Secrets is the only guard.** Any pod or user that can read the access Secret in its
  namespace can use the key, whatever ServiceAccount it runs as. Grant `get` on Secrets in application
  namespaces only to those who should reach the buckets.
- **`serviceAccountName` in a BucketAccess is ignored.** This is COSI's rule, not WEKA's: the field matters
  only for `authenticationType: ServiceAccount`, where the object store trusts the pod's ServiceAccount
  token instead of handing out a key. With `Key` there is no identity to tie to a pod. COSI recommends
  setting it anyway for portability; it does no harm.
- **`ServiceAccount` is rejected.** A BucketAccessClass with `authenticationType: ServiceAccount` makes
  the driver answer `InvalidArgument`, and the BucketAccess never becomes ready. WEKA S3 cannot map a
  Kubernetes ServiceAccount token to an S3 policy today, so this mode cannot be offered.

### Deleting
| Action | Result |
|---|---|
| Delete a BucketAccess | Its WEKA user, policy and key are deleted, and the access Secret goes with it. |
| Delete a BucketClaim, `Retain` (default classes) | The WEKA bucket and its data stay, and so does the `Bucket` object; it can be bound again as an [existing bucket](#use-an-existing-weka-bucket). To remove both, see [Removing a retained bucket](#removing-a-retained-bucket). |
| Delete a BucketClaim, `Delete` | The WEKA bucket is destroyed once empty; the driver never deletes objects. |
| Turn COSI off, or destroy the S3 cluster | The operator removes the driver, default classes, cluster Secret, S3 Service and WEKA login user. Delete the Buckets first: the ones left behind can no longer be deleted or have accesses revoked until COSI is turned on again, which restores the driver and Secret. |
| Delete the WekaCluster | Waits while Buckets use the cluster (see [Deleting a WekaCluster](#deleting-a-wekacluster)), then the same objects go with the cluster; another cluster of the group takes the driver over. |

## TLS
WEKA's default certificate is self-signed for `localhost` with no IPs or host names, so nothing can verify
it. The management API traffic stays encrypted (`enforceTrustedHttps: false`). Applications see the same
certificate on the S3 endpoint: they can verify it only after an admin installs a WEKA certificate
(`weka security tls set`) whose names cover the S3 endpoint; until then they must skip verification.

## Status and troubleshooting

### Condition
`CosiDriverDeployed` on the WekaCluster:

| Status / reason | Meaning |
|---|---|
| False / `CosiDriverDeploying` | Deployment started. |
| True / `CosiDriverDeployed` | Driver, Secret, Service and default classes are in place; the message names the driver and Deployment, and says when another cluster of the group runs it. |
| False / `CosiCrdsMissing` | COSI core v1alpha2 is not installed. A Warning event names the install command; the check repeats every minute. Other reconciliation is not blocked. If COSI v1alpha1 is installed instead, the message says so; weka-cosi supports only v1alpha2, and v1alpha1 cannot be upgraded in place, so remove its controller, CRDs and drivers first. |
| False / `CosiCrdsRemoved` | COSI core was removed after the driver was deployed. |
| False / `CosiBucketsGone` | The WekaCluster is being deleted and no COSI Buckets are left on it; deletion goes on. |
| False / `CosiBucketsInUse` | The WekaCluster is being deleted and the operator waits for the COSI Buckets provisioned on it; the message names them (see [Deleting a WekaCluster](#deleting-a-wekacluster)). |

### Where to look

| Where | What it tells |
|---|---|
| The condition above and the WekaCluster's events | whether the driver is deployed |
| `kubectl describe bucketclaim` / `bucketaccess` | the driver's answer, e.g. `InvalidArgument: unknown BucketClass parameter "colour"` |
| `kubectl logs -n <operator ns> deploy/weka-cosi-<group> -c weka-cosi` | the full WEKA error behind a failed request |
| Traces of service `weka-cosi` (same collector and `deploymentIdentifier` as the operator) | each COSI request and the WEKA calls it made, with timings and error codes |
| `kubectl logs -n <operator ns> deploy/weka-cosi-<group> -c objectstorage-sidecar` | whether the sidecar sees the objects and reaches the driver |
| `weka s3 bucket list`, `weka user` on the WEKA cluster | buckets `bc-<uid>`, users `cosi-ba-<uid>`, the login user `wekacosi<id>` |

### Errors
The driver answers with a gRPC code; the WEKA message is only in the driver log. COSI retries every code
except `InvalidArgument` and `AlreadyExists`.

| Code | Typical cause | What to do |
|---|---|---|
| `InvalidArgument` | unknown or bad class parameter, a `filesystem` that does not exist on WEKA, more than 16 read-write buckets in one access, a static bucket id with a `/` | fix the class or request and re-create it; a claim is not retried even if the filesystem is created later, so create the filesystem before applying claims that use it |
| `FailedPrecondition` | cluster Secret missing, WEKA too old, bucket not empty, bucket of another WEKA cluster than the class Secret's | fix the cause; COSI retries |
| `Unauthenticated` | the cluster Secret's password is wrong | delete the cluster Secret; the operator re-creates it and re-sets the password |
| `Unavailable` | no WEKA endpoint answers | check the WEKA cluster |
| `AlreadyExists` | the bucket exists with other settings (for a static bucket: its filesystem or quota differs from the parameters), or an existing BucketAccess was changed | use another name or matching parameters, or re-create the BucketAccess |
| `NotFound` | a static bucket does not exist on WEKA | create it, or fix `existingBucketID` |
| `Internal` | any other WEKA error | see the driver log |

### Removing a retained bucket
`Retain` keeps the `Bucket` object and the WEKA bucket after the claim is gone, and COSI refuses to delete
such a `Bucket`. To remove both, switch its policy and delete it; the driver destroys the WEKA bucket once it
is empty:

```bash
kubectl patch bucket <name> --type merge -p '{"spec":{"deletionPolicy":"Delete"}}'
kubectl delete bucket <name>
```

### Deleting a WekaCluster
Revoking an access and deleting a bucket need the cluster's Secret, which goes with the WekaCluster. The
operator therefore does not delete a WekaCluster while Buckets are provisioned on it, as long as the
driver can still delete them: COSI on and the S3 cluster up. With `gracefulDestroyDuration` set, it waits
before stopping any WEKA container. If the group's driver ran on another cluster that was deleted
meanwhile, the waiting cluster runs it. The cluster stays in deletion, and the reason shows on it: condition `CosiDriverDeployed` is False with reason
`CosiBucketsInUse`, and a Warning event of the same reason names the Buckets:

```bash
kubectl get wekacluster <cluster> -n <ns> \
  -o jsonpath='{.status.conditions[?(@.type=="CosiDriverDeployed")].message}'
# cannot delete cluster while COSI Buckets are provisioned on it (bc-1f2e..., bc-9a8b...): delete their BucketAccesses and BucketClaims; ...
```

Delete their BucketAccesses and BucketClaims, and remove retained Buckets as above; deletion then
continues. Their WEKA buckets would go with the WEKA cluster anyway.

If COSI was turned off (or the S3 cluster destroyed) while Buckets were left, deletion does not wait: no
driver could delete them. Those Buckets and BucketAccesses stay in Kubernetes, stuck in deletion if
someone deletes them. Delete Buckets before turning COSI off.

A paused WekaCluster (`spec.overrides.paused: true`) has no running WEKA, so the driver cannot delete its
Buckets and the wait does not end on its own. Bring WEKA back first: set `spec.overrides.cancelDeletion:
true` and `spec.overrides.paused: false`, wait for the cluster to run, delete the Buckets, then remove
`cancelDeletion`; deletion continues.

### Keys that stopped working
If a driver's S3 user was deleted on WEKA by hand, the next re-grant re-creates it with a new key and COSI
updates the access Secret. If the key still fails, delete the stored key Secret
`weka-cosi-ba-<BucketAccess uid>` in the operator namespace; the next re-grant issues a new key.

## Limits
- At most 16 read-write buckets per BucketAccess (WEKA's 2048-byte policy limit).
- One driver replica per group.
- The S3 Service sends traffic to every node with an S3 pod, including while that node's envoy restarts:
  WEKA pods have no readiness check on the S3 port, so some connections fail until it is back. S3 SDKs and
  the AWS CLI retry them.
- Buckets and accesses of a group are served only while that group's driver runs.
- WekaCluster deletion does not wait for a Bucket that is still being provisioned (no bucket id yet) or
  that gets its id after the wait found none (reason `CosiBucketsGone`), for static Buckets, nor for
  Buckets of a previous `cosiGroup` whose driver no longer runs (set the old group back to clean them up
  first). Delete their BucketAccesses first, or their keys stay on WEKA until the WEKA cluster is gone.
- COSI classes are cluster-scoped, like StorageClasses: anyone allowed to create BucketClaims and
  BucketAccesses in a namespace can use any class, and so any WekaCluster that has classes. Limit who may
  create them with RBAC, or allow a class only from chosen namespaces with an admission policy.
- Not supported: `ServiceAccount` authentication (only `Key`), bucket parameter changes after creation,
  lifecycle and versioning parameters, Azure and GCS protocols.

## Related
- [COSI driver design](../../dev/cosi-driver.md): design decisions, data formats, how the driver and the operator work.
- `weka-s3.md`: S3 containers on a WekaCluster.
- `secrets-management.md`: operator-managed WEKA users.
- `../deployment/embedded-csi.md`: the embedded CSI deployment this one mirrors.
