# Draining backends from a node

A node annotation deletes the pods of all WekaCluster containers on the node, ssdproxy included, and keeps them from
being created again until the drain ends. Clients are not affected.

```bash
# drain
kubectl annotate node <node> weka.io/drain-backends=true --overwrite
# wait until every backend on the node is Drained
kubectl get wekacontainer -A -o wide | grep <node>
# bring the backends back
kubectl annotate node <node> weka.io/drain-backends-
```

The pods go through the regular pod deletion flow. The container status is `Draining` until the pod is gone, then
`Drained`.

Special cases:

- **ssdproxy** keeps its pod until the node has no drive pods, of any cluster. While it is drained, a drive container
  being deleted waits with a `VirtualDrivesRemovalBlocked` event, see
  [Drive Sharing](drive-sharing.md#deleting-a-container-on-a-cordoned-node).
- **New backends** are not placed on the node.
- **With helm `evictContainerOnDeletion: true`** a drain removes drive, compute and data-services containers for good, as
  any deletion of their pods does.
- **A container being deleted** ignores the drain: it keeps its pod, or gets it back, until it is deactivated.
- **A cluster image upgrade** waits for drained containers.

## The annotation

The operator copies the annotation into `spec.draining` of the node's backend WekaContainers.

| Annotation | Effect |
|---|---|
| `true`, `1`, `yes` | drains |
| absent | ends a drain the annotation started; `spec.draining` set by hand stays |
| `false`, `0`, `no` | ends any drain |
| anything else | ignored, with an `InvalidDrainAnnotation` event on the container |

`spec.draining` can also be set by hand, on any WekaContainer, clients included.

The configuration `WekaPolicy` field `scheduling.backendsDrainAnnotation` changes the annotation name. An empty string
turns the feature off, which counts as removing the annotation.

## With kubectl drain

`kubectl drain` alone keeps backends off a node, unless `scheduling.backendsTolerateCordon` is set: their pods are then
recreated on the cordoned node. In that case drain the backends with the annotation first, wait for `Drained`, then run
`kubectl drain`. Automation that only cordons and drains, such as a node termination handler, has to do the same.

To stop a whole cluster and its clients instead, see [Pause](pause.md).
