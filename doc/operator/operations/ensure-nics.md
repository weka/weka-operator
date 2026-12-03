# Ensure NICs (cloud data NICs)

The `ensure-nics` operation makes sure cloud nodes have data NICs and publishes them to Kubernetes as the extended resource `weka.io/weka-nics`, so WEKA pods that join the cluster can be scheduled. On AWS and OCI it attaches the missing NICs; on Azure it only checks them (see [Azure](#azure)).

## When you need it

On a detected cloud provider (AWS, OCI, Azure), WEKA pods that join the cluster (drive, compute, client, S3, NFS, …) request `weka.io/weka-nics` (one per core). Without data NICs on the node they stay `Pending` with:

```
0/N nodes are available: N Insufficient weka.io/weka-nics
```

The request is not made, and `ensure-nics` is not needed, when the cluster or container uses `network.udpMode: true`, explicit devices (`ethDevice`, `ethDevices`, `deviceSubnets`, selectors) or `allocateVfPerIoNode: false`. See [Network Configuration](../networking/network-configuration.md).

## How it works

The operation runs `cloud-helper` inside an adhoc WEKA container on each selected node (pods named `weka-adhoc-<operation-or-policy-name>-<node-uid>`), attaches the missing NICs through the cloud API (AWS, OCI) or checks them (Azure), and records them in the node annotation `weka.io/weka-nics`. The operator then sets `weka.io/weka-nics` capacity and allocatable on the node status.

## One-shot: WekaManualOperation

```yaml
apiVersion: weka.weka.io/v1alpha1
kind: WekaManualOperation
metadata:
  name: ensure-nics-backends
  namespace: default
spec:
  action: ensure-nics
  image: quay.io/weka.io/weka-in-container:5.1.31
  imagePullSecret: quay-io-robot-secret
  payload:
    ensureNICsPayload:
      type: aws   # or oci, azure
      dataNICsNumber: 3
      nodeSelector:
        weka.io/supports-backends: "true"
```

The example targets backend nodes only. `nodeSelector` must cover every node pool that runs WEKA pods joining the cluster, clients included; use one operation per pool if their labels differ.

## Periodic: WekaPolicy

Use a policy to cover nodes that join later. `interval` sets how often it re-runs.

```yaml
apiVersion: weka.weka.io/v1alpha1
kind: WekaPolicy
metadata:
  name: ensure-nics
  namespace: default
spec:
  type: ensure-nics
  image: quay.io/weka.io/weka-in-container:5.1.31
  imagePullSecret: quay-io-robot-secret
  payload:
    interval: 1h
    ensureNICsPayload:
      type: aws   # or oci, azure
      dataNICsNumber: 3
      nodeSelector:
        weka.io/supports-backends: "true"
```

## Azure

cloud-helper cannot attach NICs to a running Azure VM (the VM would have to be stopped). With `type: azure`, ensure-nics only checks that the VM already has the primary NIC plus `dataNICsNumber` data NICs, and publishes them. Otherwise it fails with `AttachNicUnsupportedError: Attaching additional NICs is not supported at azure, machine should be pre-provisioned with …`. Create the VMs (node pool) with the data NICs.

GCP is not a detected provider: pods there don't request `weka.io/weka-nics`, and ensure-nics does not accept `type: gcp`. cloud-helper cannot attach NICs on GCP either, so pre-provision them with the instance.

## Sizing `dataNICsNumber`

`dataNICsNumber` is the number of data NICs in addition to the primary NIC. The instance type's NIC limit applies to the total. Size it to cover the cores of all WEKA containers on the node.

Example: `i3en.3xlarge` allows 4 NICs in total, so `dataNICsNumber: 4` fails with:

```
MaxNicsExceededError: 5 NICs requested, but only 4 NICs are allowed for instance type i3en.3xlarge
```

## Credentials

- AWS: uses IRSA when the pod has a web-identity token (set `spec.serviceAccountName` on the WekaManualOperation or WekaPolicy to an IRSA-enabled service account); otherwise falls back to the node instance role through IMDS (log line starting with `ensure_nics: no IRSA web-identity in pod env`). EKS Pod Identity credentials are not forwarded into the nested container. The role needs EC2 network-interface permissions (create, attach, modify and describe network interfaces). The policy in [AWS EKS](../../providers/aws/eks.md) covers only Auto Scaling lifecycle hooks and does not include them.
- OCI: the IAM policy needed to attach VNICs is not documented yet.

## Verifying

The operation is complete when every selected node has the `weka.io/weka-nics` annotation and the manual operation reports `Done`:

```bash
kubectl get wekamanualoperation ensure-nics-backends -o jsonpath='{.status.status}'
kubectl get nodes -l weka.io/supports-backends=true \
  -o custom-columns='NODE:.metadata.name,NICS:.metadata.annotations.weka\.io/weka-nics'
kubectl get nodes -o custom-columns='NODE:.metadata.name,NICS:.status.allocatable.weka\.io/weka-nics'
```

## Troubleshooting

The per-node errors are in `status.result` and in Warning events on the WekaManualOperation or WekaPolicy:

```bash
kubectl get wekamanualoperation ensure-nics-backends -o jsonpath='{.status.result}'
kubectl describe wekamanualoperation ensure-nics-backends   # Events
```

| Situation | WekaManualOperation | WekaPolicy | Event |
|---|---|---|---|
| Permanent error, e.g. `MaxNicsExceededError` (AWS), `400 LimitExceeded` (OCI) or `AttachNicUnsupportedError` (Azure) | `Failed` | stays `Running`, retries after `max(interval, 15s)` | `EnsureNICsFailed`: `node <name>: <error>` |
| Transient cloud error: HTTP 409/429/5xx or throttling, e.g. OCI "instance is currently being modified" | stays `Running` while the node is retried | stays `Running` | `EnsureNICsRetrying`: `node <name>: attempt k/10: <error>` |

A transient error is retried on that node only, with the wait doubling from 15s up to 2m. Retry events read `attempt 1/10` … `9/10`; the 10th failure is final and ends with `(gave up after 10 attempts)`. Nodes that succeeded keep their `weka.io/weka-nics` even when other nodes fail.

The adhoc pods are deleted once the operation finishes. A failed WekaManualOperation is final: fix the cause and create a new one.

Common causes: `dataNICsNumber` above the instance limit (see [Sizing](#sizing-datanicsnumber)), and missing cloud permissions (see [Credentials](#credentials)).
