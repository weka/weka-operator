# WEKA COSI Driver (weka-cosi)

## Overview
`weka-cosi` is a [COSI](https://github.com/kubernetes-sigs/container-object-storage-interface) driver
for WEKA S3. Applications ask for a bucket with a `BucketClaim` and for scoped S3 keys with a
`BucketAccess`; the driver creates the bucket, an S3 user and an IAM policy on WEKA, and COSI writes
the keys into a Secret in the application namespace.

- COSI API: `objectstorage.k8s.io/v1alpha2` (COSI `v0.3.0-rc1`). v1alpha1 is not supported. COSI `v0.3.0` final
  is not released yet; when it is, the driver (built against the rc1 proto) and the sidecar image are
  updated together in an operator release.
- WEKA: APIv3 3.4 or newer (WEKA 5.1.30+), with an S3 cluster (see `weka-s3.md`).
- Protocol: S3 with access keys. ServiceAccount (STS) authentication is not supported.

**Status.** The driver is built from this repository (`cmd/weka-cosi`) and released as its own image,
`quay.io/weka.io/weka-cosi` (`weka-cosi-dev` for development builds), with the same version tag as the
operator. The operator does not deploy it yet: a later release deploys it per WekaCluster with S3,
using the image from the Helm values `cosi.image.repository` and `cosi.image.tag` (default: the chart
version), passed to the operator as `COSI_IMAGE`. COSI core (controller and CRDs) is never installed
by the operator.

## How it works
The driver runs beside the upstream `objectstorage-sidecar`, sharing a Unix socket; the sidecar
watches COSI resources and calls the driver over gRPC.

The driver logs in to WEKA's APIv3 JSON-RPC API (`/api/v3/jrpc`) with a **TenantAdmin** user read from
a cluster Secret and, for every `BucketAccess`, creates an S3 user named after the access
(`cosi-ba-<uid>`), a policy of the same name over the requested buckets, and one key pair. WEKA shows a key
only once, while the sidecar re-grants on every reconcile, so the driver stores the key in a Secret
`weka-cosi-ba-<uid>` in its own namespace (label `app.kubernetes.io/managed-by=weka-cosi`) and returns
it on re-grants.

API calls go to the endpoints of the cluster Secret in turn: a request that gets no answer, or is
answered with `NotLeaderException`, is sent to the next endpoint. Every request carries a random
JSON-RPC id, so WEKA runs a resent request at most once. The driver logs in again before the access
token expires and once more if WEKA rejects it.

### Driver arguments

| Argument / env | Meaning |
|---|---|
| `--driver-name` | COSI driver name (required). Classes use it as `driverName`. |
| `--default-secret` | cluster Secret for classes that name none: `<name>` in the driver namespace, or `<namespace>/<name>`. |
| `POD_NAMESPACE` | driver namespace (required): stored keys and the default Secret live there. |
| `COSI_ENDPOINT` | gRPC socket, default `unix:///var/lib/cosi/cosi.sock`; a stale socket file is removed at start. |

The driver logs JSON to stderr; failed RPCs are logged with their code.

## Cluster Secret
The Secret uses the same keys as a csi-wekafs API secret, plus three:

| Key | Value |
|---|---|
| `username`, `password`, `organization` | the TenantAdmin user and its organization (e.g. `Root`) |
| `endpoints` | comma-separated `host:port` of the WEKA management API, e.g. `10.0.0.1:14000,10.0.0.2:14000` |
| `scheme` | `https` (default) or `http` |
| `caCertificate` | optional PEM CA of the WEKA cluster certificate; used for the API and handed to applications as `COSI_CERTIFICATE_AUTHORITY` |
| `s3Endpoint` | S3 URL applications use, e.g. `https://weka-s3.example:9000` (required) |
| `allowInsecureHttps` | `"true"` skips certificate checks on the management API, as embedded CSI does by default |

The driver checks the cluster's APIv3 version and reads its GUID the first time it uses a Secret.

**TLS.** WEKA's default certificate is self-signed for `localhost` with no IPs or host names, so
nothing can verify it. On such clusters set `allowInsecureHttps: "true"` (the API traffic stays
encrypted). Applications get the same certificate on the S3 endpoint: they can verify it only after an
admin installs a WEKA certificate (`weka security tls set`) whose names cover the S3 endpoint; until
then they must skip verification themselves.

## Class parameters
Unknown parameters are rejected with `InvalidArgument`; the claim or access stays failed and nothing
is created on WEKA.

| Parameter | Class | Meaning |
|---|---|---|
| `secretName` | both | WEKA cluster Secret for this class. Default: the driver's `--default-secret`. |
| `secretNamespace` | both | Namespace of `secretName`. Default: the driver namespace. |
| `filesystem` | BucketClass | WEKA filesystem for new buckets. Default: the S3 cluster default filesystem. |
| `hardQuota` | BucketClass | Bucket hard quota as a Kubernetes quantity (`500M`, `10Gi`). Default: none. |

Static buckets (`Bucket.spec.existingBucketID`) take the same parameters in `Bucket.spec.parameters`.

Example:

```yaml
apiVersion: objectstorage.k8s.io/v1alpha2
kind: BucketClaim
metadata:
  name: data
spec:
  bucketClassName: weka
  protocols: [S3]
---
apiVersion: objectstorage.k8s.io/v1alpha2
kind: BucketAccess
metadata:
  name: data-rw
spec:
  bucketAccessClassName: weka
  protocol: S3
  bucketClaims:
    - bucketClaimName: data
      accessSecretName: data-rw-creds
      accessModes:
        objectData: ReadWrite
```

The Secret `data-rw-creds` holds `BUCKET_NAME`, `AWS_ENDPOINT_URL`, `AWS_DEFAULT_REGION`,
`AWS_S3_ADDRESSING_STYLE` (`path`), `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY`, `COSI_PROTOCOL` (`S3`) and, if
set, `COSI_CERTIFICATE_AUTHORITY`.

## Identifiers

| Object | COSI id | WEKA object |
|---|---|---|
| Bucket | `<clusterGUID>/bc-<BucketClaim uid>` | S3 bucket `bc-<uid>` |
| Static bucket | `<bucket name>` (no cluster GUID) | the existing bucket |
| BucketAccess | `ba-<BucketAccess uid>` | S3 user and IAM policy `cosi-ba-<uid>` |

The cluster GUID in a bucket id must match the cluster of the class secret, so a key for one cluster
is never granted on a bucket of another (`FailedPrecondition`, retried: pointing the secret back
recovers). A static bucket id is the plain WEKA bucket name and belongs to the cluster of the class
secret; an id with a GUID is rejected for static buckets (`InvalidArgument`), because the missing GUID
is what keeps static buckets from being destroyed. The driver re-reads the cluster GUID at least every
5 minutes, so a Secret whose endpoints start reaching another cluster is caught.

## Access modes
Each `BucketAccess` gets one S3 user and one IAM policy over all its buckets. Buckets that need the
same actions share a statement. A category left unset (`ANY`) gets no actions.

| Category | ReadOnly | WriteOnly | ReadWrite |
|---|---|---|---|
| objectData (`bucket/*`) | GetObject, plus ListBucket on `bucket` | PutObject, AbortMultipartUpload, ListMultipartUploadParts | ReadOnly + WriteOnly + DeleteObject |
| objectMetadata (`bucket/*`) | GetObjectTagging | PutObjectTagging | Get/Put/DeleteObjectTagging |
| bucketMetadata (`bucket`) | GetBucketTagging, GetBucketLocation | PutBucketTagging | Get/PutBucketTagging, GetBucketLocation |

## Behaviour

| Operation | What happens on WEKA |
|---|---|
| BucketClaim | `createS3Bucket` with `filesystem` and `hardQuota`. If the bucket already exists in this tenant with the same filesystem and quota, that is success (a missing quota is set); different parameters are `AlreadyExists`; a name owned by another tenant is `AlreadyExists`. |
| Bucket delete (`deletionPolicy: Delete`) | `destroyS3Bucket`. A missing bucket is success. A bucket with objects or versions fails with `FailedPrecondition: bucket not empty` and is retried until it is emptied; the driver never deletes objects. `Retain` leaves the bucket on WEKA. A static bucket (id without a cluster GUID) is never destroyed, even with `Delete`: the claim is released and the bucket stays on WEKA. |
| BucketAccess | create the S3 user (random password, never used), upsert and attach the policy, issue the key pair once, store it with the cluster GUID in Secret `weka-cosi-ba-<uid>` in the driver namespace. |
| Re-grant (every sidecar reconcile, restart) | same request: re-create the policy if it drifted and return the stored key (no rotation). If the user itself was gone (deleted on WEKA, cluster rebuilt), it is re-created with a new key, which replaces the stored one. Different buckets, modes or parameters for the same access: `AlreadyExists`. If the class secret now points at another cluster than the one that issued the stored key, nothing changes (`FailedPrecondition`): point the secret back, or remove the user on the old cluster and the stored key Secret. |
| BucketAccess delete | delete the user, the policy and the stored key Secret; anything already gone is success. If the stored key was issued by another cluster or WEKA org than the class secret's, or a bucket of the access belongs to another cluster, nothing is deleted (`FailedPrecondition`). |

S3 bucket info returned to applications: `s3Endpoint` from the cluster Secret, region `us-east-1`
(WEKA accepts any region), path-style addressing.

## Errors
WEKA errors become gRPC codes without the backend message (it may echo request data); the driver log
has the full error. The sidecar retries every code except `InvalidArgument`, `AlreadyExists` and
`Unimplemented`.

| Cause | Code |
|---|---|
| bad parameter, bucket name, account id, protocol, auth type, static bucket id with a GUID, policy too large | `InvalidArgument` |
| cluster Secret missing or incomplete, WEKA APIv3 older than 3.4, bucket not empty, bucket or access of another cluster or WEKA org than the class secret's | `FailedPrecondition` |
| WEKA login rejected | `Unauthenticated` |
| no WEKA endpoint answers | `Unavailable` |
| bucket conflicts, changed access request | `AlreadyExists` |
| static bucket not found | `NotFound` |
| any other WEKA error | `Internal` (names the method and exception class) |

## Limits
- An IAM policy is at most 2048 bytes, so one BucketAccess covers at most 16 read-write buckets; more
  is rejected with `InvalidArgument`.
- Account ids longer than 123 characters are rejected (the policy name `cosi-<id>` must fit 128).
- WEKA user and policy names `cosi-<account id>` belong to the driver: the `cosi-` prefix keeps them
  apart from the org's other users; an existing user with such a name is adopted, and deleted when its
  BucketAccess is revoked.
- If issuing a key for a re-created user fails, the dead stored key is dropped first, so the retry
  issues a new one.
- A stored key records the cluster GUID and the id of the WEKA org the driver was logged in to (as WEKA
  reports it, so the spelling of `organization` in the Secret does not matter).
- Known limit: revoking an access whose stored key Secret is gone, through a class secret now pointing at
  another cluster, cannot be detected for static buckets (their ids carry no GUID); the original user
  stays on the old cluster.
- Known limit: if a WEKA user is deleted by hand and the driver's re-create of it fails in a way the
  driver cannot see (the create's answer is lost, or the process dies before the stored key is
  dropped), re-grants keep returning the old, now invalid key. WEKA cannot report that a key is stale.
  Fix: delete the stored-key Secret `weka-cosi-<account id>` in the driver namespace; the next re-grant
  issues a new key and the sidecar updates the application Secret.
- One driver replica; grants and revokes are serialized by an in-process lock.
- If the stored-key Secret `weka-cosi-<account id>` is lost, the next re-grant issues a new key (the old
  one stops working) and the sidecar updates the application Secret; pods that read it through `envFrom`
  or environment variables keep the old key until they restart.
- Revoking an access and deleting a Bucket need the class's cluster Secret: while it is missing they fail
  with `FailedPrecondition` and are retried, so the BucketAccess or Bucket stays in deletion. If the
  WEKA cluster is gone for good (its S3 users and buckets with it), delete the objects and then remove their
  finalizers by hand: `kubectl patch bucketaccess <name> -n <ns> --type merge -p '{"metadata":{"finalizers":null}}'`
  (and the same for the `BucketClaim` and the cluster-scoped `Bucket`). Patch only objects already being deleted:
  the COSI controller adds the finalizer back to a live object. Revoke does not succeed on a missing Secret on purpose: the
  Secret may only be in the middle of being re-created, and the S3 user and key would stay live.
- Keys are not rotated. Deleting and re-creating the BucketAccess issues a new user and key; so does a
  re-grant after the user was deleted on WEKA.
- The issued key reaches WEKA's S3 gateways asynchronously; on WEKA 6.1.1 it worked on the first
  request, about 2 s after the Secret appeared.
- Not supported: ServiceAccount (STS) authentication, bucket parameter changes after creation,
  lifecycle and versioning parameters, Azure and GCS protocols.

## Development
- Build: `make build-weka-cosi` (`bin/weka-cosi`). Image: the `weka-cosi` target of `image.Dockerfile`
  (distroless, non-root, multi-arch), pushed by `build-release.sh`.
- Unit tests (`go test ./cmd/weka-cosi/... ./internal/cosi/...`) run the driver against an in-memory
  WEKA JSON-RPC server (`internal/cosi/weka/wekatest`) and a fake Kubernetes client.

## Related
- `weka-s3.md` — S3 containers on a WekaCluster.
- `secrets-management.md` — operator-managed WEKA users and the CSI secret whose keys the cluster Secret reuses.
