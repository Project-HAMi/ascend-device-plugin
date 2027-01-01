# 在 HAMi 中部署与使用

[English](hami.md) | **中文**

本文档介绍如何在 [HAMi](https://github.com/Project-HAMi/HAMi) 调度器下部署和使用 `ascend-device-plugin`。

## 环境要求

部署 [ascend-docker-runtime](https://gitcode.com/Ascend/mind-cluster/tree/master/component/ascend-docker-runtime)

- Ascend 驱动版本：≥ 25.5
- **DP 容器内必须能访问 `npu-smi`**，按以下顺序查找：
  1. `/usr/local/Ascend/driver/tools/npu-smi`
  2. `/usr/local/sbin/npu-smi`
  3. `/usr/local/bin/npu-smi`

  手动挂载驱动时，如果宿主机的 `npu-smi` 安装在 `/usr/local/bin/npu-smi`，请为该路径添加 `hostPath`。

- **HAMi 版本**：
  - 基于模板的硬切分 (vNPU) 最低版本：≥ 2.7.0
  - `hami-core` 软切分 (hami-vnpu-core) 最低版本：≥ 2.9.0
  - `enpu` 运行时软切分：需要与业务镜像 CANN 版本匹配的 ubs-virt-enpu/vCANN-RT 产物

  这些模式都需要在部署 HAMi 时设置 `devices.ascend.enabled: true`。

  HAMi v2.9.0 把 `hami-scheduler-device` ConfigMap 中的 Ascend 芯片列表从 `vnpus` 挪到了 `vnpus.configs`。插件两种格式都能读，回退到旧格式时会打一条告警日志，因此可以先于 HAMi 升级。

**注意：** CI 分别编译 Linux AMD64 和 ARM64 的 `hami-vnpu-core` 动态库，插件镜像使用对应架构的产物。ENPU 运行时产物仍仅支持 ARM64。

## 部署

### 给 Node 打 ascend 标签

```bash
kubectl label node {ascend-node} ascend=on
```

### 部署 RuntimeClass

```bash
kubectl apply -f https://raw.githubusercontent.com/Project-HAMi/ascend-device-plugin/main/ascend-runtimeclass.yaml
```

### 部署 ConfigMap

* **HAMi 和 `ascend-device-plugin` 在同一命名空间(推荐)**：跳过这一步，HAMi 现有的 `hami-scheduler-device` 已经包含 Ascend 配置。
* **不同命名空间**：把 Ascend 的 ConfigMap 部署到 `ascend-device-plugin` 自己的命名空间下，然后手动把其中的 `vnpus:` 部分合并进 HAMi 现有的 `hami-scheduler-device`，不要动 HAMi 其他设备的配置。若 HAMi < v2.9.0，合并时要保留它自己的 `vnpus` 列表写法——那边的调度器读不了 `vnpus.configs`。以后修改模板、resourceName 或 `hamiVnpuMode` 时，两边同步更新。

  ```bash
  kubectl apply -f https://raw.githubusercontent.com/Project-HAMi/ascend-device-plugin/main/ascend-device-configmap.yaml
  ```

**注意：** `vnpus.hamiVnpuMode` 与配套 HAMi scheduler 一致，可选 `template`、`hami-core`（别名 `hamiCore`）或 `enpu`。节点 `hamiVnpuMode` 优先于全局模式。全局模式为空时默认 `template`；若旧的 `vnpus.hamiVnpuCore: true` 则使用 `hami-core`。旧节点 `hami-vnpu-core` 布尔值仅在节点模式为空时生效，未设置时继承全局模式。将尚未发布的 `vnpus.enpu` 和节点 `enpu` 开关改为对应层级的 `hamiVnpuMode: enpu`；已删除的开关和无效模式会导致启动失败。共享 ConfigMap 写入新字段前，应先升级配套 scheduler。

插件会在已注册的 Node 上发布 `hami.io/ascend-vnpu-mode-policy: v1:pod-annotation-or-node-default`。该策略描述设备插件的运行时模式选择：显式的 Pod 注解 `huawei.com/vnpu-mode` 优先；未设置时，现有的节点注解 `hami-vnpu-core` 表示软切分默认模式。这不代表 scheduler 在生成 Pod 分配信息时也会应用该节点默认值。ENPU 仍要求 Pod 显式设置注解。若缺少策略注解，消费者应将其视为旧版本或未知状态，不能仅根据 `hami-vnpu-core` 推断 Pod 的最终模式。回滚到不写入该策略注解的旧版插件后，应先从每个受影响的 Node 删除遗留值，再将该值视为当前状态。旧版插件不会主动清除此注解。可运行 `kubectl annotate node <node-name> hami.io/ascend-vnpu-mode-policy-` 删除它。

在 `hami-core` 和 `enpu` 模式下，`vnpus.deviceSplitCount` 指定每张物理 NPU 的虚拟设备槽位数，省略或非正数时默认为 `10`。HAMi Chart 对应的参数是 `devices.ascend.deviceSplitCount`；独立插件 Chart 创建配置时使用 `deviceSplitCount`。正数节点配置 `vDeviceCount` 优先。ENPU 将最终槽位数限制为最多 `100`；模板模式保留按模板计算的容量。

例如，两张健康 NPU 的切分数量为 `5` 时，kubelet 上报 `10` 个虚拟设备，HAMi 为每张 NPU 注册 `Count=5`。调度器按注册数量限制分配，显存和算力可能先耗尽。修改共享 ConfigMap 后，需要重启插件以重新读取配置。插件镜像必须包含切分数量支持；只设置 Chart 参数不能使旧镜像获得该功能。


#### （可选）节点自定义配置说明

`hami-device-node-config` 用于对集群中特定节点的 hami-vnpu-core 进行启用或覆盖。节点 `hamiVnpuMode` 优先于全局 `vnpus.hamiVnpuMode`，未设置模式时继承全局。hami-core 算力调度策略同样支持节点 `hamiCorePolicy` 覆盖全局 `vnpus.hamiCorePolicy`。

同时支持 `filterDevices`，用于配置某个节点上 HAMi 需要忽略的设备。默认情况下 `filterDevices` 为空，表示不忽略任何设备。当设备 UUID 在 `uuid` 列表中，或设备索引在 `index` 列表中时，该设备会被 HAMi 忽略，例如：`filterDevices: {index: [0, 1], uuid: []}`。

```bash
kubectl apply -f https://raw.githubusercontent.com/Project-HAMi/ascend-device-plugin/main/ascend-device-node-configmap.yaml
```

### 部署 `ascend-device-plugin`

```bash
kubectl apply -f https://raw.githubusercontent.com/Project-HAMi/ascend-device-plugin/main/ascend-device-plugin.yaml
```

#### Ascend 950DT 插件镜像

在仓库根目录准备插件镜像所需的 ARM64 `libvnpu.so` 和 `ld.so.preload`。

```bash
git submodule update --init --recursive
make -C libvnpu build-in-docker PLATFORM=linux/arm64 OUT_DIR=../lib/hami-vnpu-core
test -s lib/hami-vnpu-core/libvnpu.so &&
  printf '%s\n' '/hami-vnpu-core/libvnpu.so' > lib/hami-vnpu-core/ld.so.preload
```

准备好上述文件后，为使用 UB 的 950DT 节点构建带 UMDK 用户态库和 provider 的 ARM64 插件镜像。

```bash
docker buildx build --platform linux/arm64 --target runtime-950dt \
  --build-arg BASE_IMAGE=ubuntu:24.04 \
  --tag registry.example.com/hami/ascend-device-plugin:950dt --push .
```

将 DaemonSet 的插件镜像或 Helm 的 `image.repository` 和 `image.tag` 指向构建产物。保留原有宿主机驱动挂载，且不设置 `ASCEND_VISIBLE_DEVICES`。宿主机驱动需兼容镜像内的 UMDK 软件包。

部署前，确认插件引用的设备 ConfigMap 在 `device-config.yaml` 中包含 `chipName` 为 `Ascend950DT` 的整卡条目。缺少时将其添加到 `vnpus.configs` 或现有的旧版 `vnpus` 列表。以下示例对应 96 GiB HBM 和 32 个 AI Core。`memoryCapacity`（MiB）和 `aiCore` 必须与 DCMI 上报值一致，`memoryAllocatable` 必须大于零且不超过容量。

```yaml
- chipName: Ascend950DT
  commonWord: Ascend950DT
  resourceName: huawei.com/Ascend950DT
  memoryAllocatable: 98304
  memoryCapacity: 98304
  aiCore: 32
  templates: []
```

950DT 每张物理卡只提供一个整卡设备。在 `hami-device-node-config` 的 `node-config.yaml` 中，为 `nodes` 列表里的每个 950DT 节点设置 `hamiVnpuMode: template` 和 `vDeviceCount: 1`。节点模式会覆盖共享配置中的 `hami-core` 或 `enpu` 默认值。

在混合集群中，先给两组节点打标签，再修改 DaemonSet 的 `nodeSelector`。保留已有的 `ascend=on`，将示例节点名换成实际名称，并对每个 950DT 和其他 Ascend 节点执行对应命令。

```bash
kubectl label node worker-950dt-01 ascend-model=950dt
kubectl label node worker-910b-01 ascend-model=other
```

两个选择器都保留 `ascend: "on"`。给现有 DaemonSet 添加 `ascend-model: other`，等待它在 950DT 节点上的插件 Pod 退出，再部署选择 `ascend-model: 950dt` 的新 DaemonSet。如果复制 YAML，修改新 DaemonSet 的 `metadata.name`，并将 Pod 选择器和 Pod 模板标签里的 `app.kubernetes.io/component` 都改成同一个新值。

在同一命名空间部署第二个 Helm release 时，为其设置独立的 `daemonSet.name`、`rbac.name` 和 `serviceAccount.name`。将 `runtimeClass.create`、`config.create` 和 `nodeConfigMap.create` 设为 `false`，以复用现有的 RuntimeClass 和 ConfigMap。部署前在共用的 ConfigMap 中补齐上述 950DT 配置。

#### 可选的 Ascend Docker Runtime 挂载

在本地的 `ascend-device-plugin.yaml` 中，将 `spec.template.spec.runtimeClassName` 设为 `ascend`，并在 `device-plugin` 容器的 `env` 中设置 `ASCEND_VISIBLE_DEVICES`，值为目标节点的 NPU 编号，例如 `0-7`。从 `volumeMounts` 和 `volumes` 中都移除 `hiai-driver` 和 `host-sbin`，然后应用修改后的 YAML。950DT 节点需保持 Ascend Docker Runtime 的 UB 挂载开启。

部署后在 `device-plugin` 容器内运行 `npu-smi info`，必要时使用绝对路径，例如 `/usr/local/Ascend/driver/tools/npu-smi info`。如果运行时没有挂载该命令，添加一个类型为 `File` 的 `hostPath` 指向宿主机上的可执行文件，并通过只读的 `volumeMount` 挂载到容器内的 `/usr/local/bin/npu-smi`。如果 Pod 启动失败，先在日志中检查是否出现 `npu-smi not found`。

## 使用

**注意：** 每种 Ascend 芯片型号都有各自对应的 `resourceName`、`resourceMemoryName`、`resourceCoreName`，完整对应关系请参考 `hami-scheduler-device` ConfigMap。

**注意：** 如果要独占整卡或者申请多张卡只需要设置对应的 resourceName 即可。如果多个任务要共享同一张卡，需要将 resourceName 设置为 1，并且设置对应的 ResourceMemoryName。

**注意：** Pod 模式选择同时涉及 scheduler 和设备插件：
- 显式设置 `huawei.com/vnpu-mode: hami-core` 的 Pod 使用软切分，并且只调度到支持 hami-core 的节点。
- Pod 省略模式注解时，设备插件运行时可以使用 Node 的 `hami-vnpu-core` 设置作为默认值。本插件 `go.mod` 锁定的 HAMi module revision `5f0adaa7a5ba` 在调度时仍将该 Pod 视为非 hami-core。集群实际部署的 scheduler 可能使用不同 revision，依赖此行为前请先核对。在 revision `5f0adaa7a5ba` 下，申请部分显存的非 hami-core Pod 不能调度到 hami-core 节点，申请部分显存的 template Pod 应使用 template 节点。要让 scheduler 为 hami-core Pod 写入显存和算力配额，目标节点为 hami-core 时应显式设置 `huawei.com/vnpu-mode: hami-core`。
- ENPU Pod 仍须显式设置 `huawei.com/vnpu-mode: enpu`。

```yaml
...
metadata:
  name: ascend-soft-slice-pod
  annotations:
    huawei.com/vnpu-mode: 'hami-core' # 添加该注解的走 hami-vnpu-core 软切分
spec:
  runtimeClassName: ascend
  containers:
    - name: npu_pod
      ...
      resources:
        limits:
          huawei.com/Ascend910B: "1"
          # 如果不指定显存大小，就会使用整张卡
          huawei.com/Ascend910B-memory: "4096"
```

更多示例请参阅 [examples](https://github.com/Project-HAMi/ascend-device-plugin/tree/main/examples)

### 软切分配置 (hami-vnpu-core)

设置 `huawei.com/vnpu-mode: hami-core` 可显式选择软切分。目标节点为 hami-core 时，Pod 应包含该注解，以便 scheduler 向插件提供每 Pod 配额。申请部分显存的 template Pod 应使用 template 节点。hami-core 的算力策略默认使用 `spatial`；后端默认值仍为 `template`。

```yaml
apiVersion: v1
kind: Pod
metadata:
  name: ascend-soft-slice-pod
  annotations:
    huawei.com/vnpu-mode: 'hami-core' # 添加该注解的走 hami-vnpu-core 软切分
spec:
  runtimeClassName: ascend
  containers:
    - name: npu_pod
      ...
      resources:
        limits:
          huawei.com/Ascend910B3: "4"           # 在 4 张物理 NPU 上各申请一份资源
          huawei.com/Ascend910B3-memory: "20480" # 每张卡 20 GiB 显存
          huawei.com/Ascend910B3-core: "50"      # 每张卡 50% 算力
```

`-memory` 单位为 MiB，省略时默认使用整卡。`-core` 是可选的：省略或为零时，HAMi 不预留算力，插件将运行时上限设为 **100**。正数上限必须在 1–100 之间；负数和大于 100 的配额会被拒绝。申请算力配额时请显式添加 hami-core 模式注解。

插件通过 `NPU_MEMORY_LIMIT_MB` 和 `NPU_COMPUTE_LIMIT` 将调度配额传给运行库，由 `NPU_SCHED_POLICY` 选择算力机制：

| 策略 | 算力行为 |
| --- | --- |
| `spatial`（默认） | 通过 CANN 设置协作式 Cube/Vector 核数预算，两类核分别向上取整。20 Cube / 40 Vector 的 31% 配置得到 7 / 13。支持资源预算的算子使用这些设置；它不等同于独占硬件分区，也不保证 token 吞吐按比例分配。 |
| `dynamic` | 按相对份额进行时间调度，允许借用空闲算力。 |
| `fixed` | 以运行/休眠时间比例控制目标百分比。 |
| `overdraft` | 在 Dynamic 时间调度基础上允许 IDLE 状态下的有界借用。 |

全局策略通过设备 ConfigMap 的 `vnpus.hamiCorePolicy` 设置，独立 Chart 对应 `hamiVnpuCore.defaultPolicy`。节点 `hamiCorePolicy` 覆盖全局值，Pod 的 `huawei.com/npu-sched-policy` 覆盖前两者，全部省略时使用 `spatial`。合法值为上表中的四种策略；ENPU 继续使用独立的 `huawei.com/enpu-policy` 注解。

```yaml
metadata:
  annotations:
    huawei.com/vnpu-mode: hami-core
    huawei.com/npu-sched-policy: overdraft
```

应同时部署更新后的插件及其锁定的 hami-vnpu-core `9f7be4c` 运行库。旧运行库不提供本次逐卡独立记账语义。运行库会拒绝 `NPU_MEM_QUOTA`、`NPU_PRIORITY` 和 `NPU_FIXED_SHARE_RATIO`。替换节点运行库前先停止 hami-core 业务。升级或切换策略时，使用新进程及新的容器级本地 SHM 文件；共享同一本地 SHM 域的进程必须使用相同策略、配额和 PID 命名空间。Spatial 绕过时间调度，同时保留共享 HBM 记账和进程清理。

CI 使用锁定子模块中的官方 CANN 8.5.2 Dockerfile 编译 core。本地构建验证时，先选择目标节点架构，再为 core 导出的动态库、构建信息和校验清单补齐 preload 文件：

```bash
arch=amd64  # ARM 节点改为 arm64。
make -C libvnpu build-in-docker PLATFORM="linux/${arch}" OUT_DIR=../artifacts
printf '%s\n' '/hami-vnpu-core/libvnpu.so' > artifacts/ld.so.preload
(cd artifacts && shasum -a 256 -c SHA256SUMS)
```

多卡分配要求每张卡的显存和算力配额分别相同，不同配额会被拒绝。`NPU_MEMORY_LIMIT_MB` 和 `NPU_COMPUTE_LIMIT` 都对每张卡独立生效。上例申请 4 张卡，每张卡 20 GiB 显存、50% 算力，插件注入 `NPU_MEMORY_LIMIT_MB=20480` 和 `NPU_COMPUTE_LIMIT=50`。`-memory` 应填写 `"20480"`，不要填写 `"81920"`。

插件传入不绑定首卡的基础路径：`NPU_GLOBAL_SHM_PATH=/hami-shared-region/global_registry` 和 `NPU_LOCAL_SHM_PATH=/hami-vnpu-shmem/vnpu_local_shmem`。应用首次使用某张卡时，core 在两个路径后追加 `.device-<physicalID>`，初始化该物理卡对应的域。本地记账按容器、物理卡分别隔离；跨容器的全局调度域使用相同的共享基础路径。业务仍使用 Ascend 运行时在容器内的逻辑设备号，不能把 HAMi 选中的宿主机物理卡号直接当作逻辑设备号。

多卡推理时，按每张卡的显存配额与物理容量设置 `--gpu-memory-utilization`，并为运行时分配留出空间。

### vCANN-RT 运行时软切分（enpu）

硬件与运行时前提请按 [vCANN-RT 官方配置示例](https://docs.openeuler.org/zh/docs/24.03_LTS_SP3/unifiedbus/unifiedbus/ubs-virt/ubs-virt-enpu/vcann-rt/README.html) 准备；节点启用方式、不同型号 ConfigMap 字段和 manager 接入见 [HAMi ENPU 使用说明](../examples/enpu/README_cn.md)。完整 Pod YAML：[普通软切分](../examples/enpu/soft-slicing.yaml)、[mem-swap 显存超分](../examples/enpu/mem-swap.yaml)。A2/910B 使用同一套适配，不需要 A3 的独立 DIE 模式设置；该要求仅适用于 A3/910C。910A 暂不列入 ENPU 支持范围。

`enpu` 使用 ubs-virt-enpu/vCANN-RT 的 runtime hook 实现算力和显存配额。为 Pod 添加 `huawei.com/vnpu-mode: enpu`，并使用现有 HAMi 资源：例如 `huawei.com/Ascend910C: "1"`、对应的 `-memory`（MB）和 `-core`（1–100%）。ENPU 每个容器只支持一个物理 DIE 上的共享份额；省略 `-core` 时按 100% 配置。必须设置 `runtimeClassName: ascend`。管理员负责在节点安装 Ascend 驱动，并在业务镜像中安装兼容版本的 CANN。

启用 ENPU 后，插件从自身镜像把 `libvruntime.so`、`enpu-monitor` 和 `ld.so.preload` 安装到宿主机 `/usr/local/enpu/vcann-rt`。已有文件内容相同时直接复用；内容不同时拒绝覆盖，插件启动失败。更换版本时遵循[运行库构建、升级与回滚说明](../enpu-runtime-assets/README.md)，先停止 ENPU 业务并暂停插件，再替换运行库文件。保留原有 hami-vnpu-core 文件。

```yaml
metadata:
  annotations:
    huawei.com/vnpu-mode: enpu
    huawei.com/enpu-policy: elastic # fixed-share、elastic 或 best-effort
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

设备插件把每个容器的 vCANN-RT 配置写入 `ENPU_CONFIG_ROOT`（默认 `/var/lib/hami-enpu`），再挂载到容器的 `/etc/enpu/vcann-rt/npu_info.config`。挂载布局与官方 Kubernetes 示例一致：将节点的 `/usr/local/sbin`、`/usr/local/Ascend/driver`、运行库、监控器、`/etc/ld.so.preload` 和 `/dev/shm` 注入业务容器。业务镜像必须在 `/usr/bin/systemd-detect-virt` 提供该命令；如果镜像没有，可设置 `enpu.systemdDetectVirtPath`，插件会把兼容的主机二进制挂载到该路径。这是 vCANN-RT 调用 DCMI 的前置条件。仍需使用 `ascend` RuntimeClass。插件只设置 HAMi 选中的 DIE 对应的 `ASCEND_VISIBLE_DEVICES`，默认保持 `enpu.exposeAllDevices=false`，不会把全部 `/dev/davinci*` 暴露给业务容器。


A3/910C 的调度与配额单位是单个 DIE：一个 DIE UUID 对应一个 `PhyID`，配置中的 `physical-npu-id` 和 `ASCEND_VISIBLE_DEVICES` 使用同一个 `PhyID`，不是双 DIE 模块的 `CardID`。这与[官方软切分部署要求](https://www.hiascend.com/document/detail/en/mindcluster/2610/clustersched/schedulingug/docs/en/scheduling/usage/virtual_instance/virtual_instance_with_vcann_rt/01_soft_allocation_scheduling_inference.md)中的 `useSingleDieMode=true` 一致。HAMi 不使用 MindCluster 的启动参数；部署 ENPU 节点前，在主机配置等效的单 DIE 独立模式：

```shell
npu-smi info -t multi-die-policy
# 在确认节点业务允许切换后执行；该设置作用于整个节点。
npu-smi set -t multi-die-policy -d 1
npu-smi info -t multi-die-policy # 应为 INDEP_POLICY
```

ENPU 在 A3 分配前检查该模式，未启用时返回具体配置提示；插件不会自动改变节点模式，也不会为此扩大设备挂载。此检查仅针对 ENPU 的 Ascend910C 分配，不改变 hami-core 或模板分配路径。业务使用容器内的逻辑设备 `npu:0`；无需额外设置 `ASCEND_RT_VISIBLE_DEVICES`。

`systemd-detect-virt` 必须能在业务镜像内实际执行；优先通过镜像自身的软件包安装，并一同提供动态库依赖。仅挂载另一发行版的宿主机二进制可能因依赖或 glibc 不匹配而失败。运行前检查 `systemd-detect-virt --container` 和 `ldd /usr/bin/systemd-detect-virt`。

预发布 mem-swap 源码还必须包含上游 `3d87a1d678cd9b4e9bf3b0770285dc6b53d357ee` 的多 DIE 编号修复：CANN 逻辑设备号不能被 DCMI 卡内芯片号覆盖。官方 `1.0.0` 已包含该修复；测试分支 `1072945` 尚未包含。新增 swap 线程及物理内存操作也需要保持这两类编号分离；扩大设备可见范围不能替代此修复。

使用 mem-swap 时，设置 `huawei.com/enpu-memory-limit`（单位 MiB）；manager 开启超分后，limit 可以大于 request。`huawei.com/enpu-memory-request` 默认使用 HAMi 已调度的 `<chip>-memory` 资源，通常可省略；若显式设置，插件要求它与该资源配额相等，否则拒绝分配，保证调度器和 manager 预留同一个 request。例如资源 `huawei.com/Ascend910C-memory: 256` 配合注解 `huawei.com/enpu-memory-limit: "65536"` 即表示 request=256 MiB、limit=65536 MiB。没有这些注解时仍保持 request=limit=原显存配额；fixed-share 不允许 request 与 limit 不同。设置 `enpu.managerURL`，并让 `enpu.managerConfigRoot` 指向 enpu-manager 的 `config_dir`（例如 `/etc/enpu`）或已经展开的 `/etc/enpu/vcann-rt` 目录，两种写法都支持；两者不同时 chart 会把该目录额外挂载到 device-plugin。HAMI 保持 `/dev/shm` 使用主机共享空间，以便同一物理 NPU 上的多个 Pod 看到 manager 生成的 `shm-id`。同一物理 NPU 上的 Pod 必须使用同一种调度策略，且不会让 hami-core 与 ENPU 混用同一个物理 DIE。

ENPU 采用显式启用：业务 Pod 必须设置 `huawei.com/vnpu-mode: enpu`。ENPU-only 节点会拒绝没有该注解的普通 Pod，避免旧业务绕过运行时挂载。

### hami-vnpu-core 多卡 vLLM 示例（TP=2）

假设单块物理卡显存为 **64Gi**，计划在 2 块卡上各使用 **32Gi**（总计 64Gi）：

```yaml
apiVersion: v1
kind: Pod
metadata:
  name: vllm-npu-2card
  annotations:
    huawei.com/vnpu-mode: 'hami-core' # 启用 hami-vnpu-core 软切分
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
          --gpu-memory-utilization 0.5   # 按每卡计算：32 GiB 配额 / 64 GiB 物理容量
      resources:
        limits:
          huawei.com/Ascend910B3: "2"           # 申请 2 块虚拟设备进行并行计算
          huawei.com/Ascend910B3-memory: "32768" # 每张卡独立限制为 32 GiB
          huawei.com/Ascend910B3-core: "50"
```

## 监控

当节点运行在 **hami-vnpu-core(软切)模式**时，设备插件会在 **`:9395/metrics`** 启动内置 **Prometheus exporter**，上报物理设备级和每容器的 vNPU 使用指标。传统的模板 vNPU(或整卡)模式**不会**启动它——那种模式没有软切数据可导出。

在集群内部快速验证：

```bash
POD_IP=$(kubectl -n kube-system get pod -l app.kubernetes.io/component=hami-ascend-device-plugin -o jsonpath='{.items[0].status.podIP}')
curl -s $POD_IP:9395/metrics | grep hami_
```

### 暴露的指标

| 指标 | 标签 | 说明 |
| :--- | :--- | :--- |
| `hami_host_gpu_memory_used_bytes` | `device_index`, `device_uuid`, `device_type` | 物理 NPU 已用显存(字节) |
| `hami_host_gpu_utilization_ratio` | `device_index`, `device_uuid`, `device_type` | 物理 NPU AICore 利用率(0–100) |
| `hami_vgpu_memory_used_bytes` | `namespace`, `pod`, `container`, `vdevice_index`, `device_uuid` | 该容器在该 NPU 上由 hook 记账的显存(字节) |
| `hami_vgpu_memory_limit_bytes` | `namespace`, `pod`, `container`, `vdevice_index`, `device_uuid` | 该容器在该 NPU 上的显存上限(字节) |
| `hami_container_device_utilization_ratio` | `namespace`, `pod`, `container`, `vdevice_index`, `device_uuid` | 容器所在设备的 AICore 利用率(0–100) |

对于逐卡 SHM 域，`vdevice_index` 为宿主机物理设备 ID，`device_uuid` 标识对应物理卡；旧版无后缀 SHM 保留注解/数组的顺序索引。仅导出已初始化的域。容器显存指标表示 hook 记账的分配量，宿主机显存指标保留 DCMI 上报的物理 HBM 使用量。容器利用率指标取所在整张卡的利用率，同卡容器共享这个数值。
