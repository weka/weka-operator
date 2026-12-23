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
- Protocol: S3 with access keys. ServiceAccount (STS) authentication is not supported.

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

## Quick start
Prerequisites: a WekaCluster with an S3 cluster (`s3Containers`, see `weka-s3.md`).

1. Install the COSI core (CRDs and controller). The operator never installs it. At `v0.3.0-rc1` the
   controller Deployment names a dated staging image; set it to
   `gcr.io/k8s-staging-sig-storage/objectstorage-controller:v0.3.0-rc1` (for example with
   `kustomize edit set image` on a local copy) so controller and sidecar match:
   ```bash
   kubectl apply -k 'https://github.com/kubernetes-sigs/container-object-storage-interface//?ref=v0.3.0-rc1'
   ```
2. Enable COSI in the operator's Helm values: `--set cosi.installationEnabled=true` (see
   [Helm values](#helm-values), also for `helm upgrade --reuse-values`).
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
`multiBucketAccess: MultipleBuckets`. If the cluster running the driver is removed, another cluster of the
group runs it within a minute.

## Configuration

### Helm values

| Value | Default | Meaning |
|---|---|---|
| `cosi.installationEnabled` | `false` | Deploy weka-cosi for every WekaCluster with S3, and install its RBAC. |
| `cosi.classCreationDisabled` | `false` | Do not create the default classes; turning it on later deletes the ones already created. |
| `cosi.image.repository`, `cosi.image.tag` | `quay.io/weka.io/weka-cosi`, chart version | Driver image. |
| `cosi.sidecarImage` | `gcr.io/k8s-staging-sig-storage/objectstorage-sidecar:v0.3.0-rc1` | Upstream sidecar image. |

The sidecar writes access Secrets in any namespace that has a `BucketAccess`, so the COSI ClusterRole grants
cluster-wide Secret access and is not limited by `rbac.namespaces`.

With `cosi.installationEnabled: true` the chart fails to render if either image is empty. A
`helm upgrade --reuse-values` from a release without COSI keeps the old values, which have no `cosi`
images, so set them too:

```bash
helm upgrade ... --reuse-values \
  --set cosi.installationEnabled=true \
  --set cosi.image.repository=quay.io/weka.io/weka-cosi \
  --set cosi.sidecarImage=gcr.io/k8s-staging-sig-storage/objectstorage-sidecar:v0.3.0-rc1
```

The OLM bundle keeps COSI off and leaves both images out of `relatedImages`: they are not Red Hat-certified
yet.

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
| `secretNamespace` | both | Namespace of `secretName`. |
| `filesystem` | BucketClass | WEKA filesystem for new buckets. Default: the S3 cluster default filesystem. |
| `hardQuota` | BucketClass | Bucket hard quota as a Kubernetes quantity (`500M`, `10Gi`). Default: none. |

The default classes use `deletionPolicy: Retain`, `authenticationType: Key` and
`multiBucketAccess: MultipleBuckets`, and name their cluster's Secret.

## What you get

### Objects the operator creates

| Object | Name | Where |
|---|---|---|
| Driver Deployment (driver + `objectstorage-sidecar`, 1 replica) | `weka-cosi-<group>` | operator namespace |
| Default `BucketClass` and `BucketAccessClass` | `weka-<group>` | cluster-scoped |
| Cluster Secret (WEKA login for the driver) | `weka-cosi-<cluster>` | cluster namespace |
| S3 Service (ClusterIP, port = S3 client port) | `weka-s3-<cluster>` | cluster namespace |
| WEKA user, role TenantAdmin, org `Root` | `wekacosi<id>` | WEKA cluster |

If an object with one of these names already exists and the operator did not create it, it is left alone
and the condition reports `... exists and is not managed by the operator`.

Group names are made Kubernetes-safe: other characters become `-` and a short hash is added, so the default
group gives names like `weka-cosi-<cluster>-<ns>-1a2b3c4d`. Per bucket and access the driver creates, on
WEKA, bucket `bc-<BucketClaim uid>` and S3 user and policy `cosi-ba-<BucketAccess uid>`.

### Access Secret
The Secret named in `accessSecretName` holds `BUCKET_NAME`, `AWS_ENDPOINT_URL`
(`https://weka-s3-<cluster>.<ns>.svc:<port>`), `AWS_DEFAULT_REGION` (`us-east-1`; WEKA accepts any region),
`AWS_S3_ADDRESSING_STYLE` (`path`), `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY`, `COSI_PROTOCOL` (`S3`)
and, if the cluster Secret has a CA, `COSI_CERTIFICATE_AUTHORITY`. It is owned by the BucketAccess. Keys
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

### Deleting
| Action | Result |
|---|---|
| Delete a BucketAccess | Its WEKA user, policy and key are deleted, and the access Secret goes with it. |
| Delete a BucketClaim, `Retain` (default classes) | The WEKA bucket and its data stay, and so does the `Bucket` object; it can be bound again as an [existing bucket](#use-an-existing-weka-bucket). To remove both, see [Removing a retained bucket](#removing-a-retained-bucket). |
| Delete a BucketClaim, `Delete` | The WEKA bucket is destroyed once empty; the driver never deletes objects. |
| Turn COSI off, or destroy the S3 cluster | The operator first waits until no Buckets are provisioned on the cluster (see [Deleting a WekaCluster](#deleting-a-wekacluster)), then removes the driver, default classes, cluster Secret, S3 Service and WEKA login user. |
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
| False / `CosiCrdsMissing` | COSI core is not installed. A Warning event names the install command; the check repeats every minute. Other reconciliation is not blocked. |
| False / `CosiCrdsRemoved` | COSI core was removed after the driver was deployed. |
| False / `CosiBucketsInUse` | The WekaCluster is being deleted, or COSI turned off, and the operator waits for the COSI Buckets provisioned on it; the message names them (see [Deleting a WekaCluster](#deleting-a-wekacluster)). |

### Where to look

| Where | What it tells |
|---|---|
| The condition above and the WekaCluster's events | whether the driver is deployed |
| `kubectl describe bucketclaim` / `bucketaccess` | the driver's answer, e.g. `InvalidArgument: unknown BucketClass parameter "colour"` |
| `kubectl logs -n <operator ns> deploy/weka-cosi-<group> -c weka-cosi` | the full WEKA error behind a failed request (JSON lines) |
| `kubectl logs -n <operator ns> deploy/weka-cosi-<group> -c objectstorage-sidecar` | whether the sidecar sees the objects and reaches the driver |
| `weka s3 bucket list`, `weka user` on the WEKA cluster | buckets `bc-<uid>`, users `cosi-ba-<uid>`, the login user `wekacosi<id>` |

### Errors
The driver answers with a gRPC code; the WEKA message is only in the driver log. COSI retries every code
except `InvalidArgument` and `AlreadyExists`.

| Code | Typical cause | What to do |
|---|---|---|
| `InvalidArgument` | unknown or bad class parameter, more than 16 read-write buckets in one access, a static bucket id with a `/` | fix the class or request and re-create it |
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
operator therefore does not delete a WekaCluster while Buckets are provisioned on it. With
`gracefulDestroyDuration` set, it waits before stopping any WEKA container. Turning COSI off waits the same
way, keeping the driver and the Secret. The cluster
stays in deletion, and the reason shows on it: condition `CosiDriverDeployed` is False with reason
`CosiBucketsInUse`, and a Warning event of the same reason names the Buckets:

```bash
kubectl get wekacluster <cluster> -n <ns> \
  -o jsonpath='{.status.conditions[?(@.type=="CosiDriverDeployed")].message}'
# cannot delete cluster while COSI Buckets are provisioned on it (bc-1f2e..., bc-9a8b...): delete their BucketClaims; ...
```
 Delete their BucketClaims (which first revokes their
BucketAccesses), and remove retained Buckets as above; deletion then continues. Their WEKA buckets would go
with the WEKA cluster anyway.

### Keys that stopped working
If a driver's S3 user was deleted on WEKA by hand, the next re-grant re-creates it with a new key and COSI
updates the access Secret. If the key still fails, delete the stored key Secret
`weka-cosi-ba-<BucketAccess uid>` in the operator namespace; the next re-grant issues a new key.

## Limits
- At most 16 read-write buckets per BucketAccess (WEKA's 2048-byte policy limit).
- One driver replica per group.
- Buckets and accesses of a group are served only while that group's driver runs.
- WekaCluster deletion does not wait for static Buckets. Delete their BucketAccesses first, or their keys stay
  on WEKA until the WEKA cluster is gone.
- Not supported: ServiceAccount (STS) authentication, bucket parameter changes after creation,
  lifecycle and versioning parameters, Azure and GCS protocols.

## Related
- [COSI driver design](../../dev/cosi-driver.md): design decisions, data formats, how the driver and the operator work.
- `weka-s3.md`: S3 containers on a WekaCluster.
- `secrets-management.md`: operator-managed WEKA users.
- `../deployment/embedded-csi.md`: the embedded CSI deployment this one mirrors.
