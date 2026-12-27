# NVIDIA 实机端到端验证（2026-12-27）

> 环境：`nvidia-node-01`（脱敏；Kubernetes v1.35.8，containerd 2.3.5，Ubuntu 24.04）
> 硬件：NVIDIA GeForce RTX 5070 Ti（Blackwell，16303 MiB，PCI `0000:01:00.0`，class `0300`）
> 软件：NVIDIA driver 595.91.07，CUDA 13.2；官方 NVIDIA GPU Operator chart v26.7.2
> （验证期间暂停其 `devicePlugin` 与 `gfd`，保留 driver、toolkit/CDI、DCGM exporter 与 NFD）
> 被测：main 分支 + 本轮修复，验证镜像标签 `v0.4-e2e2`（从 main + 本地二进制构建并推送到
> harbor；正式发布需重新从仓库 Dockerfile 构建）
> 脱敏：GPU UUID 记为 `GPU-REF-00`，主机名记为 `nvidia-node-01`，不记录真实 IP。

## 1. 结论

**通过（30/30 断言）。** 验证期间生效的是 **universal-gpu-operator**，不是官方 NVIDIA
GPU Operator 的 device plugin/GFD：官方 `devicePlugin.enabled=false`、`gfd.enabled=false`，
其 `nvidia-device-plugin-daemonset` 与 `gpu-feature-discovery` DaemonSet 均不存在；我们的
agent 注册了 `nvidia.com/gpu`，labeler 写入统一标签与 GFD 兼容标签，独立 validator Job 与
CUDA 冒烟 Pod 都通过 CDI 拿到了真实设备并成功运行 `nvidia-smi`。

| 检查项 | 结果 |
|---|---|
| 生效方 | **universal-gpu-operator**：`accelerator-agent` 日志 `registered nvidia.com/gpu with kubelet`、`endpoint nvidia.com/gpu now advertises 1 device(s)`；官方 device plugin/GFD DS 在验证期间不存在 |
| PCI / NFD | `10de:2c05`，class `0300`；`NodeFeatureRule accelerator-detection` → NFD 写入 `accelerator.com/device=true`（GPU Operator NFD 的 `extraLabelNs: [nvidia.com]` 不影响 rule 标签） |
| 资源名 / 容量 | `nvidia.com/gpu` = 1（capacity/allocatable 均为 1） |
| 驱动 / 运行时 | `nvidia` + `nvidia_uvm` 模块，版本 595.91.07；CDI spec 优先，`Runtime` 报 `version=configured`（`/var/run/cdi/k8s.device-plugin.nvidia.com-gpu.json`）；toolkit 二进制在 `/usr/local/nvidia/toolkit` |
| 设备节点 / CDI | `/dev/nvidia0`、`/dev/nvidiactl`、`/dev/nvidia-uvm`、`/dev/nvidia-uvm-tools`；CDI 合格名 `k8s.device-plugin.nvidia.com/gpu=GPU-REF-00` |
| 统一标签 | `accelerator.com/{vendor=nvidia,installed=true,ready=true,count=1,model=NVIDIA_GeForce_RTX_5070_Ti,product=NVIDIA_GeForce_RTX_5070_Ti,memory=16GB,mixed=false,partition=none,driver-version=595.91.07}` |
| 官方兼容标签 | `nvidia.com/gpu.{present=true,count=1,product=NVIDIA-GeForce-RTX-5070-Ti,memory=16303,family=blackwell,compute.major=12,compute.minor=0,mode=graphics,replicas=1,sharing-strategy=none}`、`nvidia.com/mig.capable=false`、`nvidia.com/vgpu.present=false`、`nvidia.com/cuda.*`、`nvidia.com/gpu.machine=Standard-PC-Q35-ICH9-2009`；不代写 `nvidia.com/mig.strategy` |
| Profile / Condition | `AcceleratorNodeProfile.status.devices=1`；`AcceleratorReady=True`；Policy `phase: Ready`（validator 完成后） |
| Validator Job | `Complete 1/1`（13s）；独立 Pod 通过 CDI 获得 `/dev/nvidia0` |
| 冒烟 Pod | CUDA 容器内 `nvidia-smi`：`NVIDIA GeForce RTX 5070 Ti, 16303 MiB, 595.91.07, 12.0` |
| 指标 | `accelerator_*` 10 类；`accelerator_devices_total 1`、`DCGM_FI_DEV_FB_TOTAL 16303`、`DCGM_FI_DEV_GPU_UTIL` 带 `pci_bus_id`/`DCGM_FI_DRIVER_VERSION` 与分配时的 `pod`/`namespace`/`container` |
| PodResources 分配 | 分配探针 Pod 运行后：`accelerator_allocated_devices 1`、`accelerator_free_devices 0`、`accelerator_device_allocated{namespace=accelerator-system,pod=e2e-alloc-probe,container=probe,...}=1`、`allocated_num_devices 1` |
| e2e | `PASS=30 FAIL=0`（install / nfd / workload 三个阶段） |
| 收尾 | 已恢复官方 devicePlugin/gfd（节点容量 1/1、GFD 标签含 `nvidia.com/mig.strategy=single` 恢复）、恢复 `vla-nvidia` Pod 1/1 Running；删除本 Operator 的 policy、namespace、CRD、NodeFeatureRule 与 `accelerator.com/*` 标签/注解 |

原始脱敏样本见 [`docs/reference/nvidia-e2e-validation-sanitized.txt`](../reference/nvidia-e2e-validation-sanitized.txt)。

## 2. 生效方确认

- 官方 ClusterPolicy 被临时置为 `devicePlugin.enabled=false`、`gfd.enabled=false`；验证开始前
  节点 `nvidia.com/gpu` capacity 为 0，官方 device plugin/GFD Pod 已退出。
- 验证期间 `kubectl -n gpu-operator get ds` 中没有 `nvidia-device-plugin-daemonset` 与
  `gpu-feature-discovery`（仅保留 NFD worker）。
- 我们的 `accelerator-agent` 日志出现 `registered nvidia.com/gpu with kubelet` 且
  `endpoint nvidia.com/gpu now advertises 1 device(s)`；节点容量由我们的插件提供。
- 标签由我们的 labeler 写入（官方 GFD 已暂停）；NodePolicy 状态中所有组件最终为 Ready。
- 验证结束已删除我们的全部对象，并确认官方 device plugin/GFD 与节点容量恢复。

> CDI 说明：验证节点上的 `/var/run/cdi/k8s.device-plugin.nvidia.com-gpu.json` 是官方 GPU
> Operator 在此之前生成的 spec，验证期间保留在磁盘上供我们的设备插件消费；toolkit 的
> `management.nvidia.com/gpu` spec 也在。**本 Operator 不生成 CDI spec**；完全替换官方
> Operator 时需要独立提供 `nvidia-ctk cdi generate` 或等价生成器（见 §5）。

## 3. 本轮真机暴露并修复的问题

### 3.1 manager Deployment 的 blanket toleration 把副本放到 NotReady 节点

`deploy/manager/deployment.yaml` 原先用 `tolerations: [{operator: Exists}]`，它同时容忍
`node.kubernetes.io/not-ready` 与 `unreachable`。集群存在一个 NotReady 的 worker 时，调度器
把 manager 副本放到该节点，Pod 永远 Pending，rollout 卡住（真机首次运行即复现）。
改为只容忍 control-plane/master 的 `NoSchedule` 污点；`priorityClassName` 继续负责控制面保护。

### 3.2 labeler 组件被 NotReady 节点判成 NotReady，阻塞整个 policy

labeler 设计为在所有节点运行，因此不能靠删 toleration 跳过 NotReady 节点（它会容忍
unreachable，DaemonSet 仍为死节点建 Pending Pod）。新增
`ObserveEveryNodeDaemonSet`（`internal/controller/builder.go`），labeler 组件状态只按
Ready 节点的期望 Pod 比较，并在 message 中列出被忽略的 NotReady 节点；Ready 节点上的 Pod
仍必须全部 Ready。`internal/controller/observe_test.go` 覆盖两种分支。

### 3.3 非特权容器里 NVML 被 device cgroup 拒绝

agent/labeler 虽然挂载了 `/dev`，但非特权容器的 device cgroup 不允许打开 `/dev/nvidia*`：
agent 容器内 `nvidia-smi` 报 `Failed to initialize NVML: Unknown Error`，labeler 侧导致
`accelerator.com/memory` 为空、指标缺失。与 MetaX/PPU 相同的取舍：纯分配不需要
privileged，NVML 遥测和标签需要。新增
[`deploy/samples/acceleratorclusterpolicy_nvidia.yaml`](../../deploy/samples/acceleratorclusterpolicy_nvidia.yaml)
（`devicePlugin.privileged: true`、`labeler.privileged: true`），e2e 的 real 策略也设置
privileged；重启后 `memory=16GB`、`nvidia.com/gpu.memory=16303` 恢复。

### 3.4 labeler 遇到瞬时枚举失败时误撤回 vendor 标签（已知遗留）

69889e9 记录过一个已知遗留：rollout 期间 labeler 首轮枚举失败时，`Compute` 看不到
vendor 标签，`patchBody` 会把上一轮拥有的 `nvidia.com/*` 等键写成 null，下轮再恢复，形成
可见抖动。修复：

- `labeler.Input` 增加 `Incomplete`；检测到存在未就绪的 detected vendor 时，`Patcher.Sync`
  通过 `preserveOwned` 保留已拥有但本轮无法重算的键（值来自上一轮缓存或节点实时标签），
  统一标签仍如实写 `ready=false/count=0`；
- `agent.publish` 通过 `anyVendorFailed` 传递该状态；
- `pkg/labeler/labeler_test.go`、`pkg/agent/agent_test.go` 增加回归用例。

### 3.5 GPU Operator 的 NFD worker 名称/ConfigMap 不被识别

`internal/controller/nfd.go` 原先只认上游 `nfd-worker` DaemonSet，GPU Operator 的
`gpu-operator-node-feature-discovery-worker` 匹配不到；`syncWorkerConfig=true` 会报
`no nfd-worker DaemonSet found`。现在按后缀识别两种命名，且修复候选排序比较器不满足严格
弱序的问题；`internal/controller/nfd_test.go` 增加 GPU Operator 命名用例。
`deploy/nfd/README.md` 同步更新（不再描述已删除的 `accelerator-nfd-worker-conf`）。

另外实测：本集群 NFD master 的 `extraLabelNs: [nvidia.com]` 并不阻止 NodeFeatureRule 写入
`accelerator.com/device`（临时 rule 验证后已清理），因此无需改 NFD master 配置。

### 3.6 `hack/kind-e2e.sh` 真实集群模式的缺陷

- `GPU_MODEL`/`GPU_DRIVER` 无条件默认 A100/550.54.14，真实模式会拿真机标签和 A100 比较
  必然失败；现在 real 模式默认空、仅在调用方给出时断言。
- NFD 资源名硬编码 `nfd-master`/`nfd-worker`，无法用于 GPU Operator NFD；新增
  `NFD_NAMESPACE`/`NFD_MASTER_DEPLOY`/`NFD_WORKER_DS`/`NFD_WORKER_CM` 并支持 ConfigMap
  名覆盖；`nfd` 阶段“无匹配硬件”的诊断断言仅在 kind 模式执行。
- `TARGET=real BUILD=0` 不再强制要求 docker（可在只有 kubectl 的节点上执行）。
- “已有 nvidia.com/gpu 容量”预检把字符串 `"0"` 当成已有容量，误报警告；已过滤 `0`。
- 生成的策略显式禁用非 NVIDIA 适配器，避免在异构集群上写其他厂商的标签。
- real 模式策略为 devicePlugin/labeler 开启 privileged（见 §3.3）。
- 验证中 `docker.io/library/busybox:1.38.0` 在节点上有镜像记录但 kubelet 仍尝试外网拉取并
  超时；validator 镜像改用集群内置镜像
  `registry.cubestack.io:5000/mirrors/docker.io/library/busybox:1.38.0` 后正常。这是环境/
  镜像名配置问题，不是 Operator 逻辑缺陷。

### 3.7 文档一致性

- 删除 `nvidia.com/mig.strategy` 后的标签说明已同步到 README、架构文档与
  `docs/review/2026-12-24-nvidia-readonly-validation.md`。
- 新增 NVIDIA 样例策略；README 增加 NVIDIA 端到端验证记录。

## 4. 未验证 / 边界

1. **单卡单节点**：只验证了 1 张 RTX 5070 Ti；多卡 `NVIDIA_VISIBLE_DEVICES=a,b` 聚合仅有
   单元测试，未在真机多卡分配。
2. **MIG**：本卡 `mig.capable=false`，未验证 MIG 启用分支；本 build 只分配整卡，MIG 启用时
   会把设备标为 Unhealthy（依赖 `nvidia-smi` 检测）。
3. **CDI spec 生成者**：验证用的是官方组件既有的 CDI spec；本 Operator 不生成 spec，
   完全替换官方 Operator 需要独立生成器（`nvidia-ctk cdi generate` 或等价实现）以及
   kubelet `DevicePluginCDIDevices` 支持。
4. **e2e 阶段范围**：real 模式仅执行 `install,nfd,workload`；`switches`、`nfdconfig`、
   `webhook`、`extender` 阶段未在真实集群运行（kind/单测覆盖）。
5. **NotReady worker**：集群另一个节点 `worker01` 长期 NotReady；labeler 组件已忽略该节点
   并给出 message，但该节点本身未修复。

## 5. 复现命令（脱敏）

```bash
# 1) 临时暂停官方 device plugin/GFD（保留 driver/toolkit/NFD）
kubectl patch clusterpolicy cluster-policy --type=merge \
  -p '{"spec":{"devicePlugin":{"enabled":false},"gfd":{"enabled":false}}}'

# 2) 释放唯一 GPU 上正在运行的 DevEnvironment（验证后恢复 running=true）
kubectl -n cs-prj-nvidia patch devenvironment vla-nvidia --type=merge \
  -p '{"spec":{"running":false}}'

# 3) 在能访问集群的节点执行真实 e2e（镜像已推送到 harbor）
TARGET=real CONFIRM=1 BUILD=0 \
  OPERATOR_IMAGE=harbor.isuanova.com/hybrid-gpu/universal-gpu-operator:v0.4-e2e2 \
  AGENT_IMAGE=harbor.isuanova.com/hybrid-gpu/accelerator-agent:v0.4-e2e2 \
  SMOKE_IMAGE=registry.cubestack.io:5000/mirrors/docker.io/library/busybox:1.38.0 \
  SMOKE_GPU_IMAGE=docker.io/library/vla-suite-cuda:20261222 \
  NFD_NAMESPACE=gpu-operator \
  NFD_MASTER_DEPLOY=gpu-operator-node-feature-discovery-master \
  NFD_WORKER_DS=gpu-operator-node-feature-discovery-worker \
  NFD_WORKER_CM=gpu-operator-node-feature-discovery-worker-conf \
  GPU_MODEL="NVIDIA GeForce RTX 5070 Ti" GPU_COUNT=1 GPU_DRIVER=595.91.07 \
  PHASES=install,nfd,workload hack/kind-e2e.sh

# 4) 收尾：删除我们的 policy/namespace/CRD/NodeFeatureRule/accelerator.com 标签，
#    恢复官方 devicePlugin/gfd 与 vla-nvidia（见 §1 收尾）
kubectl patch clusterpolicy cluster-policy --type=merge \
  -p '{"spec":{"devicePlugin":{"enabled":true},"gfd":{"enabled":true}}}'
kubectl -n cs-prj-nvidia patch devenvironment vla-nvidia --type=merge \
  -p '{"spec":{"running":true}}'
```

## 6. 验证后恢复确认

- 官方 `nvidia-device-plugin-daemonset`、`gpu-feature-discovery` 均 1/1 Running；
  `nvidia.com/gpu` capacity/allocatable 均为 1；官方 GFD 标签
  `nvidia.com/gpu.present=true`、`nvidia.com/gpu.product=NVIDIA-GeForce-RTX-5070-Ti`、
  `nvidia.com/gpu.memory=16303`、`nvidia.com/mig.strategy=single` 恢复。
- `cs-prj-nvidia/vla-nvidia` DevEnvironment `spec.running=true`，Pod 1/1 Running。
- `accelerator-system` namespace、accelerator CRD、NodeFeatureRule、`accelerator.com/*`
  节点标签与 topology/managed-labels 注解均已清理；kubelet 设备插件 socket 恢复为官方的
  `nvidia-gpu.sock`。
