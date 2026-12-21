# Examples Navigation

Location: `doc/examples/`

## By Goal

| I want to... | Example |
|--------------|---------|
| Deploy a cluster | [clusters/minimal.yaml](../../doc/examples/clusters/minimal.yaml) |
| Deploy cluster with S3 | [clusters/with-s3.yaml](../../doc/examples/clusters/with-s3.yaml) |
| Connect clients | [clients/basic.yaml](../../doc/examples/clients/basic.yaml) |
| Auto-sign drives | [drive-operations/sign-drives-policy.yaml](../../doc/examples/drive-operations/sign-drives-policy.yaml) |
| Sign drives once (manual operation) | [drive-operations/sign-drives-manual.yaml](../../doc/examples/drive-operations/sign-drives-manual.yaml) |
| Drivers distribution container | [containers/drivers-dist.yaml](../../doc/examples/containers/drivers-dist.yaml) |
| Sign drives for sharing | [drive-sharing/sign-shared-drives-policy.yaml](../../doc/examples/drive-sharing/sign-shared-drives-policy.yaml) |
| Cluster with containerCapacity | [drive-sharing/cluster-container-capacity.yaml](../../doc/examples/drive-sharing/cluster-container-capacity.yaml) |
| Cluster with driveCapacity | [drive-sharing/cluster-drive-capacity.yaml](../../doc/examples/drive-sharing/cluster-drive-capacity.yaml) |
| Enable remote traces | [remote-traces/remote-traces-policy.yaml](../../doc/examples/remote-traces/remote-traces-policy.yaml) |

## By CRD

- **WekaCluster**: `doc/examples/clusters/`, `doc/examples/drive-sharing/`
- **WekaClient**: `doc/examples/clients/`
- **WekaPolicy**: `doc/examples/drive-operations/`, `doc/examples/drive-sharing/`, `doc/examples/remote-traces/`

## API Reference

- [WekaCluster API](../../doc/api_dump/wekacluster.md)
- [WekaClient API](../../doc/api_dump/wekaclient.md)
- [WekaPolicy API](../../doc/api_dump/wekapolicy.md)
