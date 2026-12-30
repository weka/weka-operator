WekaCluster/WekaClient property
- `cpuPolicy` - default set to `auto` , which will automatically discover whether nodes are running with hyperthreading or not, allocating cores accordingly.
    - 2 weka cores == 2 full cores, meaning 5 hyperthreads reserved for a pod. 2 full cores + 1 additional hyperthread for non-dpdk processes, like weka management, telemetry processes, weka agent and so on
    - `coreIds` - used in combination with `cpuPolicy: manual`
    - unless advised by Weka personal, avoid using any other policy rather then default `auto`
    - when specifying manual cores IDs should also include siblings if hyperthreading is enabled, and also keep one additional core(HT or full core, depending on hyperthreading status) free for non-dpdk processes

WekaClient admission (`client_cpu_policy_core_ids`, always rejects; an empty `cpuPolicy` counts as `auto`):
- `manual` requires non-empty `coreIds`; `coreIds` is valid only with `manual`; `nonDatapathCoreIds` is valid only with `manual` or `shared`.
- Update: these rules apply only when the policy changes. Existing objects that already violate them stay editable.
- Core lists are copied to client containers only at creation, and existing containers keep them after the WekaClient's lists are cleared. So an update cannot move a WekaClient into `manual` or `shared` (the policies that apply the lists) or change `coreIds` / `nonDatapathCoreIds`: recreate it. The exception is clearing both lists while moving to `auto`, `dedicated` or `dedicated_ht`.

Non-exclusive policies (`manual`, `shared`) are rejected at admission unless an admin sets `admissionPolicies.policies.unsafe_non_exclusive_cpu_policy: warn` (see `operations/admission-control.md`).

Exclusive cores (`auto`, `dedicated`, `dedicated_ht`):
- These policies need cores no other pod uses. The kubelet gives a container exclusive CPUs only with `cpuManagerPolicy: static` and a Guaranteed pod (every container, init containers included, with CPU and memory requests equal to limits). Without that the pod runs on the node's shared CPU pool.
- The operator passes the weka container's CPU limit to the runtime (`CPU_LIMIT`) when the pod is sized for exclusive CPUs: a whole-core CPU limit, and every container, init containers included, Guaranteed. It is not set under `numa.method: dra`, or when a `spec.resources` override or the optional OTEL installer init container already makes the pod non-exclusive. When the container sees more CPUs than that limit, the runtime logs a line starting with `NON-EXCLUSIVE CORES`:
    - On the container's first creation on a host (new deployment or new node) the pod exits, and keeps restarting until the node or pod is fixed.
    - An existing container only logs a warning and keeps running, so upgrading the operator never stops a running cluster.

See `numa-alignment.md` for placing those cores on a NUMA node (`spec.numa`, `spec.roleNuma`) and the kubelet/host configuration required to keep them exclusive.
