# Deploy & Use with HAMi

**English** | [中文](hami_cn.md)

This guide covers deploying `ascend-device-plugin` for use with the [HAMi](https://github.com/Project-HAMi/HAMi) scheduler.

## Prerequisites

[ascend-docker-runtime](https://gitcode.com/Ascend/mind-cluster/tree/master/component/ascend-docker-runtime)

- **Ascend Driver Version**: ≥ 25.5
- **`npu-smi` must be reachable inside the plugin container**, at one of the following paths (checked in order):
  1. `/usr/local/Ascend/driver/tools/npu-smi`
  2. `/usr/local/sbin/npu-smi`
  3. `/usr/local/bin/npu-smi`

  With manual driver mounts, add a hostPath for `/usr/local/bin/npu-smi` if the host installs it there.

- **HAMi Version**:
  - ≥ 2.7.0 for template-based hard slicing (vNPU)
  - ≥ 2.9.0 for `hami-core` soft slicing (hami-vnpu-core)
  - `enpu` runtime slicing requires ubs-virt-enpu/vCANN-RT artifacts built against the workload image's CANN version

  All of these modes require `devices.ascend.enabled: true` to be set when deploying HAMi.

  HAMi v2.9.0 moved the Ascend chip list from `vnpus` to `vnpus.configs` in the `hami-scheduler-device` ConfigMap. The plugin reads both layouts, and logs a warning when it falls back to the older one, so it can be upgraded ahead of HAMi.

**Note:** CI builds `hami-vnpu-core` libraries separately for Linux AMD64 and ARM64. Each plugin image packages the matching architecture. ENPU runtime assets remain ARM64-only.

## Deployment

### Label the Node with `ascend=on`

```bash
kubectl label node {ascend-node} ascend=on
```

### Deploy RuntimeClass

```bash
kubectl apply -f https://raw.githubusercontent.com/Project-HAMi/ascend-device-plugin/main/ascend-runtimeclass.yaml
```

### Deploy ConfigMap

* **HAMi and `ascend-device-plugin` in the same namespace (recommended)**: skip this step — HAMi's existing `hami-scheduler-device` ConfigMap already covers Ascend.
* **Different namespaces**: deploy the Ascend ConfigMap into `ascend-device-plugin`'s own namespace, then manually merge its `vnpus:` section into HAMi's existing `hami-scheduler-device` ConfigMap without touching HAMi's other device entries. On HAMi < v2.9.0, keep that ConfigMap's own `vnpus` list layout — its scheduler cannot read `vnpus.configs`. Keep both copies in sync whenever you change templates, resourceNames, or `hamiVnpuMode`.

  ```bash
  kubectl apply -f https://raw.githubusercontent.com/Project-HAMi/ascend-device-plugin/main/ascend-device-configmap.yaml
  ```

**Note:** `vnpus.hamiVnpuMode` selects `template`, `hami-core` (alias `hamiCore`), or `enpu`, matching the companion HAMi scheduler. Node `hamiVnpuMode` takes priority. An empty global mode uses `template`, or `hami-core` when the deprecated `vnpus.hamiVnpuCore` is true. The deprecated node `hami-vnpu-core` boolean is used only when node mode is empty; omitted node settings inherit the global mode. Replace the unreleased `vnpus.enpu` and node `enpu` flags with `hamiVnpuMode: enpu`; removed flags and invalid modes fail startup. Upgrade the scheduler before writing the new field to its shared ConfigMap.

The plugin publishes `hami.io/ascend-vnpu-mode-policy: v1:pod-annotation-or-node-default` on each registered Node. This policy describes device-plugin runtime selection: an explicit `huawei.com/vnpu-mode` Pod annotation takes precedence; when it is absent, the existing `hami-vnpu-core` node annotation identifies the soft-slicing default. It does not mean the scheduler applies that Node default when creating a Pod allocation. ENPU still requires an explicit Pod annotation. Consumers must treat a missing policy annotation as legacy or unknown and must not infer a Pod's effective mode from `hami-vnpu-core` alone. After rolling back to a plugin version that predates this annotation, remove any leftover value from each affected Node before treating it as current. Older versions do not clear it. Run `kubectl annotate node <node-name> hami.io/ascend-vnpu-mode-policy-` to remove it.

In `hami-core` and `enpu` modes, `vnpus.deviceSplitCount` sets virtual-device slots per physical NPU; omitted or nonpositive values default to `10`. HAMi Chart exposes `devices.ascend.deviceSplitCount`; the standalone plugin Chart exposes `deviceSplitCount` when it creates the configuration. A positive node `vDeviceCount` takes precedence. ENPU caps the effective count at `100`; template mode keeps its template-derived capacity.

With two healthy NPUs and count `5`, kubelet advertises `10` virtual devices and HAMi registers `Count=5` per NPU. The scheduler limits allocations using that registered count; memory and core limits may be reached earlier. Restart the plugin after changing the shared ConfigMap to reload it. Use a plugin image containing split-count support; the Chart value alone does not add support to an older image.


#### (Optional) **Node Custom Configuration Description**

The `hami-device-node-config` is used to enable or override hami-vnpu-core for specific nodes within the cluster. Node `hamiVnpuMode` takes priority over global `vnpus.hamiVnpuMode`; an omitted mode inherits the global setting. For hami-core compute scheduling, node `hamiCorePolicy` similarly overrides global `vnpus.hamiCorePolicy`.

It also supports `filterDevices` to configure devices ignored by HAMi on a specific node. By default, `filterDevices` is empty, which means no devices are ignored. A device is ignored when its UUID is listed in `uuid` or its index is listed in `index`, for example: `filterDevices: {index: [0, 1], uuid: []}`.

```bash
kubectl apply -f https://raw.githubusercontent.com/Project-HAMi/ascend-device-plugin/main/ascend-device-node-configmap.yaml
```

### Deploy `ascend-device-plugin`

```bash
kubectl apply -f https://raw.githubusercontent.com/Project-HAMi/ascend-device-plugin/main/ascend-device-plugin.yaml
```

#### Ascend 950DT device plugin image

From the repository root, stage the ARM64 `libvnpu.so` and `ld.so.preload` required by the plugin image.

```bash
git submodule update --init --recursive
make -C libvnpu build-in-docker PLATFORM=linux/arm64 OUT_DIR=../lib/hami-vnpu-core
test -s lib/hami-vnpu-core/libvnpu.so &&
  printf '%s\n' '/hami-vnpu-core/libvnpu.so' > lib/hami-vnpu-core/ld.so.preload
```

With those files in place, build the ARM64 plugin image with UMDK user-space libraries and providers for 950DT nodes using UB.

```bash
docker buildx build --platform linux/arm64 --target runtime-950dt \
  --build-arg BASE_IMAGE=ubuntu:24.04 \
  --tag registry.example.com/hami/ascend-device-plugin:950dt --push .
```

Use the resulting image in the DaemonSet, or set Helm `image.repository` and `image.tag` to the resulting image. Keep the existing host driver mounts and leave `ASCEND_VISIBLE_DEVICES` unset. Use a host driver compatible with the image's UMDK package.

Before deploying, ensure `device-config.yaml` in the referenced device ConfigMap contains a whole-card entry with the exact `chipName: Ascend950DT`. If it is missing, add the entry under `vnpus.configs` or the existing legacy `vnpus` list. This example is for 96 GiB of HBM and 32 AI cores. Match `memoryCapacity` (MiB) and `aiCore` to what DCMI reports, and set `memoryAllocatable` to a positive value at or below capacity.

```yaml
- chipName: Ascend950DT
  commonWord: Ascend950DT
  resourceName: huawei.com/Ascend950DT
  memoryAllocatable: 98304
  memoryCapacity: 98304
  aiCore: 32
  templates: []
```

950DT supports one whole-card device per physical card. In `node-config.yaml` in the `hami-device-node-config` ConfigMap, set `hamiVnpuMode: template` and `vDeviceCount: 1` in each 950DT node's `nodes` entry. The node mode overrides a shared `hami-core` or `enpu` default.

In a mixed cluster, label both node groups before changing either DaemonSet's `nodeSelector`. Keep the existing `ascend=on` label and repeat these commands with the actual names of your 950DT and other Ascend nodes.

```bash
kubectl label node worker-950dt-01 ascend-model=950dt
kubectl label node worker-910b-01 ascend-model=other
```

Keep `ascend: "on"` in both selectors. Set `ascend-model: other` on the existing DaemonSet and wait for its plugin Pods on 950DT nodes to terminate before deploying the new DaemonSet with `ascend-model: 950dt`. If copying the manifest, change the new DaemonSet's `metadata.name` and the `app.kubernetes.io/component` value in both its Pod selector and its Pod template labels.

For a second Helm release in the same namespace, set distinct `daemonSet.name`, `rbac.name`, and `serviceAccount.name`. Set `runtimeClass.create`, `config.create`, and `nodeConfigMap.create` to `false` to reuse the existing RuntimeClass and ConfigMaps. Add the 950DT settings above to the shared ConfigMaps before deploying.

#### Optional Ascend Docker Runtime mounts

In a local copy of `ascend-device-plugin.yaml`, set `spec.template.spec.runtimeClassName` to `ascend` and add `ASCEND_VISIBLE_DEVICES` to the `device-plugin` container's `env`. Use the target nodes' NPU IDs, such as `0-7`. Remove `hiai-driver` and `host-sbin` from both `volumeMounts` and `volumes`, then apply the edited manifest. On 950DT, keep Ascend Docker Runtime's UB mounts enabled.

After deployment, run `npu-smi info` inside the `device-plugin` container. Use the absolute path if needed, such as `/usr/local/Ascend/driver/tools/npu-smi info`. If the runtime does not mount the executable, add a `hostPath` volume of type `File` pointing to the host binary, with a read-only `volumeMount` at `/usr/local/bin/npu-smi` in the container. If the Pod fails to start, check its logs for `npu-smi not found`.

## Usage

**Note:** Each Ascend chip model has its own `resourceName`, `resourceMemoryName`, and `resourceCoreName`; see the `hami-scheduler-device` ConfigMap for the full mapping.

**Note:** To exclusively use an entire card or request multiple cards, you only need to set the corresponding resourceName.

**Note:** Pod mode resolution involves both the scheduler and the device plugin:
- A Pod that sets `huawei.com/vnpu-mode: hami-core` uses **soft slicing** (`libvnpu` / `hami-vnpu-core` mounts and environment) and is scheduled only onto hami-core-capable nodes.
- The device plugin can use the Node's `hami-vnpu-core` setting as a runtime default when the Pod omits its mode annotation. HAMi scheduler revision `5f0adaa7a5ba`, the module revision pinned in this plugin's `go.mod`, still treats that Pod as non-hami-core during scheduling. The scheduler installed in a cluster may use a different revision, so verify its behavior. Under revision `5f0adaa7a5ba`, a non-hami-core Pod requesting partial memory cannot schedule on a hami-core node, and a template Pod requesting partial memory must use a template node. Set `huawei.com/vnpu-mode: hami-core` explicitly on Pods intended for hami-core nodes so the scheduler records their per-Pod memory and compute quotas.
- ENPU Pods still require the explicit `huawei.com/vnpu-mode: enpu` annotation.

```yaml
...
metadata:
  name: ascend-soft-slice-pod
  annotations:
    huawei.com/vnpu-mode: 'hami-core' # Enables hami-vnpu-core soft-segmentation for this pod
spec:
  runtimeClassName: ascend
  containers:
    - name: npu_pod
      ...
      resources:
        limits:
          huawei.com/Ascend910B: "1"
          # if you don't specify Ascend910B-memory, it will use a whole NPU.
          huawei.com/Ascend910B-memory: "4096"
```

For more examples, see [examples](https://github.com/Project-HAMi/ascend-device-plugin/tree/main/examples)

### Soft Slicing Configuration (hami-vnpu-core)

Use `huawei.com/vnpu-mode: hami-core` to select soft slicing explicitly. Include this annotation on Pods intended for hami-core nodes so the scheduler supplies per-Pod quotas to the plugin. Template Pods requesting partial memory must use a template node. The hami-core compute policy defaults to `spatial`; the default backend remains `template`.

```yaml
apiVersion: v1
kind: Pod
metadata:
  name: ascend-soft-slice-pod
  annotations:
    huawei.com/vnpu-mode: 'hami-core' # Enables hami-vnpu-core soft-segmentation for this pod
spec:
  runtimeClassName: ascend
  containers:
    - name: npu_pod
      ...
      resources:
        limits:
          huawei.com/Ascend910B3: "4"           # Request shares on 4 physical NPUs
          huawei.com/Ascend910B3-memory: "20480" # 20 GiB on each NPU
          huawei.com/Ascend910B3-core: "50"      # 50% compute on each NPU
```

`-memory` is in MiB and defaults to the whole card when omitted. `-core` is optional: an omitted or zero value reserves no compute in HAMi and is translated to a runtime limit of **100**. Positive limits must be from 1 to 100; negative limits and limits above 100 are rejected. Use the explicit hami-core mode annotation when requesting a compute quota.

The plugin passes the scheduled quotas to the library as `NPU_MEMORY_LIMIT_MB` and `NPU_COMPUTE_LIMIT`, with `NPU_SCHED_POLICY` selecting the compute mechanism:

| Policy | Compute behavior |
| --- | --- |
| `spatial` (default) | Cooperative CANN Cube/Vector core budgets, rounded up independently. For 20 Cube / 40 Vector cores, 31% becomes 7 / 13. Resource-aware operators consume these budgets; they are not exclusive hardware partitions or guaranteed token-throughput ratios. |
| `dynamic` | Relative time-scheduling share, with idle capacity available for borrowing. |
| `fixed` | Target percentage for the time scheduler's run/rest ratio. |
| `overdraft` | Dynamic time scheduling with bounded borrowing while idle. |

Set global `vnpus.hamiCorePolicy` in the device ConfigMap, or `hamiVnpuCore.defaultPolicy` in the standalone Chart. A node's `hamiCorePolicy` overrides the global value; a Pod's `huawei.com/npu-sched-policy` overrides both. If all are omitted, the policy is `spatial`. The accepted values are the four policies above. ENPU uses its separate `huawei.com/enpu-policy` annotation.

```yaml
metadata:
  annotations:
    huawei.com/vnpu-mode: hami-core
    huawei.com/npu-sched-policy: overdraft
```

Deploy the updated plugin and its pinned hami-vnpu-core `9f7be4c` library together. Older libraries do not provide this per-card accounting behavior. The library rejects `NPU_MEM_QUOTA`, `NPU_PRIORITY`, and `NPU_FIXED_SHARE_RATIO`. Stop hami-core workloads before replacing the node library. When upgrading or changing policy, start new processes with fresh per-container local SHM files. Processes sharing one local SHM domain must use the same policy, quotas, and PID namespace. Spatial bypasses time scheduling while keeping shared HBM accounting and process cleanup.

CI builds the core with the pinned submodule's official CANN 8.5.2 Dockerfile. To build and verify locally, select the target node architecture and prepare the preload file alongside the core's exported library, build report and checksum manifest:

```bash
arch=amd64  # Use arm64 for ARM nodes.
make -C libvnpu build-in-docker PLATFORM="linux/${arch}" OUT_DIR=../artifacts
printf '%s\n' '/hami-vnpu-core/libvnpu.so' > artifacts/ld.so.preload
(cd artifacts && shasum -a 256 -c SHA256SUMS)
```

Multi-card allocations require the same memory and compute quotas on every selected card; unequal quotas are rejected. Both `NPU_MEMORY_LIMIT_MB` and `NPU_COMPUTE_LIMIT` apply independently to each card. In the example above, four cards each receive 20 GiB and 50% compute: the plugin sets `NPU_MEMORY_LIMIT_MB=20480` and `NPU_COMPUTE_LIMIT=50`. Request `-memory: "20480"`, not `"81920"`.

The plugin passes neutral base paths, `NPU_GLOBAL_SHM_PATH=/hami-shared-region/global_registry` and `NPU_LOCAL_SHM_PATH=/hami-vnpu-shmem/vnpu_local_shmem`. When an application first uses a card, the core appends `.device-<physicalID>` to both paths and initializes that card's domain. Local accounting is per container and physical card; global scheduling domains use the same shared base across containers. Neither base path selects the first card. Applications use the Ascend runtime's container-local logical device IDs, even when HAMi selects different host physical cards.

For multi-card inference, size `--gpu-memory-utilization` against each card's quota and physical capacity, leaving room for runtime allocations.

### vCANN-RT runtime slicing (`enpu`)

Follow the [official vCANN-RT configuration examples](https://docs.openeuler.org/zh/docs/24.03_LTS_SP3/unifiedbus/unifiedbus/ubs-virt/ubs-virt-enpu/vcann-rt/README.html) for hardware/runtime prerequisites, then the [HAMi ENPU guide](../examples/enpu/README.md) for per-node enablement, model-specific ConfigMap fields and manager integration. Complete Pod YAMLs: [ordinary soft slicing](../examples/enpu/soft-slicing.yaml), [mem-swap](../examples/enpu/mem-swap.yaml). A2/910B uses the same integration without A3's single-DIE mode requirement; this requirement applies only to A3/910C. 910A is not currently included in the ENPU support scope.

`enpu` uses the ubs-virt-enpu/vCANN-RT runtime hook for compute and memory quotas. Set `huawei.com/vnpu-mode: enpu` and reuse HAMi's existing resources: for example `huawei.com/Ascend910C: "1"`, the corresponding `-memory` in MiB, and `-core` from 1 to 100 percent. One container may request a share of only one physical DIE; an omitted `-core` uses 100 percent. Set `runtimeClassName: ascend`. Administrators must install compatible Ascend drivers on the node and CANN in the workload image.

The ENPU-enabled plugin installs `libvruntime.so`, `enpu-monitor`, and `ld.so.preload` from its image into `/usr/local/enpu/vcann-rt` on the node. Identical existing files are reused; different contents cause plugin startup to fail instead of being overwritten. Follow the [runtime build, upgrade and rollback instructions](../enpu-runtime-assets/README.md) when changing versions, including stopping ENPU workloads and pausing the plugin before replacing runtime files. Keep the hami-vnpu-core assets in place.

```yaml
metadata:
  annotations:
    huawei.com/vnpu-mode: enpu
    huawei.com/enpu-policy: elastic # fixed-share, elastic, or best-effort
spec:
  runtimeClassName: ascend
  containers:
    - name: npu
      resources:
        limits:
          huawei.com/Ascend910C: "1"
          huawei.com/Ascend910C-memory: "16384"
          huawei.com/Ascend910C-core: "20"
```

The plugin writes a per-container vCANN-RT config under `ENPU_CONFIG_ROOT` (default `/var/lib/hami-enpu`) and mounts it at `/etc/enpu/vcann-rt/npu_info.config`. It follows the official Kubernetes vCANN-RT layout by mounting the node's `/usr/local/sbin`, `/usr/local/Ascend/driver`, runtime library, monitor, `/etc/ld.so.preload`, and `/dev/shm` into the workload. The workload image must provide `systemd-detect-virt` at `/usr/bin/systemd-detect-virt`; if it does not, set `enpu.systemdDetectVirtPath` to a compatible host binary and HAMI will mount it there. This command is required before vCANN-RT can use DCMI. The `ascend` RuntimeClass remains required. The plugin sets only `ASCEND_VISIBLE_DEVICES` for the die selected by HAMi and leaves `enpu.exposeAllDevices=false`, so a workload does not receive every `/dev/davinci*` node.


On A3/910C, scheduling and quotas are per DIE. Each DIE UUID resolves to a `PhyID`; both `physical-npu-id` and `ASCEND_VISIBLE_DEVICES` use that ID, not the parent module's `CardID`. This follows the [official soft-partitioning requirement](https://www.hiascend.com/document/detail/en/mindcluster/2610/clustersched/schedulingug/docs/en/scheduling/usage/virtual_instance/virtual_instance_with_vcann_rt/01_soft_allocation_scheduling_inference.md) for `useSingleDieMode=true`. HAMi does not consume MindCluster's startup flags. Prepare an ENPU node with the equivalent driver setting:

```shell
npu-smi info -t multi-die-policy
# Run after confirming that existing workloads allow this node-wide change.
npu-smi set -t multi-die-policy -d 1
npu-smi info -t multi-die-policy # Must report INDEP_POLICY
```

Before an ENPU Ascend910C allocation, the plugin checks this prerequisite and returns an actionable error if it is missing. It does not change the node policy or expand device visibility automatically. The check does not apply to hami-core or template allocations. Applications use container-local logical device `npu:0`; no additional `ASCEND_RT_VISIBLE_DEVICES` is required.

The workload must be able to execute `systemd-detect-virt`, including all of its shared-library dependencies. Prefer installing the package from the workload image's own distribution. Mounting a binary from a different host distribution can fail due to missing dependencies or a glibc mismatch. Check `systemd-detect-virt --container` and `ldd /usr/bin/systemd-detect-virt` before running the workload.

Preview mem-swap sources must also include upstream multi-DIE fix `3d87a1d678cd9b4e9bf3b0770285dc6b53d357ee`: the CANN logical device ID must not be replaced with the DCMI card-relative chip ID. Official tag `1.0.0` includes this fix; preview checkout `1072945` does not. New swap threads and physical-memory operations must keep these ID spaces separate too. Expanding device visibility is not a substitute for this fix.

For mem-swap, set `huawei.com/enpu-memory-limit` in MiB; the limit may exceed the request when enpu-manager enables oversubscription. `huawei.com/enpu-memory-request` defaults to the memory resource allocated by HAMi and can normally be omitted. An explicit request must equal that `<chip>-memory` quota or the plugin rejects the allocation, keeping scheduler and manager reservations consistent. For example, the resource `huawei.com/Ascend910C-memory: 256` and annotation `huawei.com/enpu-memory-limit: "65536"` specify a 256 MiB request and 65536 MiB limit. Without these annotations, both retain the original memory quota. Fixed-share still requires request and limit to be equal. Set `enpu.managerURL` and point `enpu.managerConfigRoot` at the enpu-manager `config_dir` (for example `/etc/enpu`) or its already-expanded `/etc/enpu/vcann-rt` directory; both forms are accepted. The chart mounts that directory into the device-plugin when it differs from `enpu.configRoot`. HAMI keeps `/dev/shm` shared with the node because enpu-manager's `shm-id` must be visible to all Pods sharing a physical NPU. All ENPU Pods sharing a physical NPU must use the same scheduling policy. HAMI rejects mixing hami-core and ENPU tenants on one physical DIE.

ENPU is opt-in: a Pod must set `huawei.com/vnpu-mode: enpu`. An unannotated Pod is rejected on an ENPU-only node, which prevents a legacy workload from bypassing the runtime mounts.

### hami-vnpu-core: 2-Card Tensor Parallelism (TP=2) with vLLM

Assume each physical card has **64Gi** of memory, and you plan to use **32Gi** on each of the 2 cards (totaling 64Gi):

```yaml
apiVersion: v1
kind: Pod
metadata:
  name: vllm-npu-2card
  annotations:
    huawei.com/vnpu-mode: 'hami-core' # Enable hami-vnpu-core soft partitioning
spec:
  runtimeClassName: ascend
  containers:
    - name: vllm-container
      image: vllm-ascend:latest
      command: ["/bin/sh", "-c"]
      args:
        - |
          vllm serve /model/Qwen3-0.6B \
          --host 0.0.0.0 \
          --port 8002 \
          --enforce-eager \
          --tensor-parallel-size 2 \
          --gpu-memory-utilization 0.5   # Per card: 32 GiB quota / 64 GiB physical capacity
      resources:
        limits:
          huawei.com/Ascend910B3: "2"           # Request 2 virtual devices for parallel computation
          huawei.com/Ascend910B3-memory: "32768" # Independent 32 GiB limit on each card
          huawei.com/Ascend910B3-core: "50"
```

## Monitoring

When a node runs in **hami-vnpu-core (soft slicing) mode**, the device plugin starts an **embedded Prometheus exporter** on **`:9395/metrics`** that reports physical-device and per-container vNPU usage. It is **not** started for the legacy template-based vNPU (or whole-card) path, which has no soft-slice data to export.

Quick check from inside the cluster:

```bash
POD_IP=$(kubectl -n kube-system get pod -l app.kubernetes.io/component=hami-ascend-device-plugin -o jsonpath='{.items[0].status.podIP}')
curl -s $POD_IP:9395/metrics | grep hami_
```

### Exposed metrics

| Metric | Labels | Description |
| :--- | :--- | :--- |
| `hami_host_gpu_memory_used_bytes` | `device_index`, `device_uuid`, `device_type` | Physical NPU memory used (bytes) |
| `hami_host_gpu_utilization_ratio` | `device_index`, `device_uuid`, `device_type` | Physical NPU AICore utilization (0–100) |
| `hami_vgpu_memory_used_bytes` | `namespace`, `pod`, `container`, `vdevice_index`, `device_uuid` | Hook-accounted memory for this container on this NPU (bytes) |
| `hami_vgpu_memory_limit_bytes` | `namespace`, `pod`, `container`, `vdevice_index`, `device_uuid` | This container's memory limit on this NPU (bytes) |
| `hami_container_device_utilization_ratio` | `namespace`, `pod`, `container`, `vdevice_index`, `device_uuid` | AICore utilization of the device the container runs on (0–100) |

For per-device SHM domains, `vdevice_index` is the host physical device ID and `device_uuid` identifies that card. Legacy unsuffixed SHM retains its annotation/array ordinal. Only initialized domains are exported. Container memory describes hook-accounted allocations; host memory remains physical HBM usage reported by DCMI. The container utilization metric is the whole card's utilization, shared by containers on that card.
