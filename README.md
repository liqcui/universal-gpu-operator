# Universal GPU Operator（统一异构加速器 Operator）

一个 Go 编写的 Kubernetes Operator，用**同一套控制面**纳管 NVIDIA、AMD、华为昇腾、平头哥 PPU、沐曦等加速卡。**默认按各厂商原生资源名上报**（`nvidia.com/gpu`、`amd.com/gpu`、`alibabacloud.com/ppu`…），业务清单保持厂商语义；可选 `spec.compatibility.mode: unified` 只报聚合名 `accelerator.com/gpu`。厂商差异被收敛进 `pkg/vendors` 的适配器契约里，核心调度、资源上报、标签、指标、拓扑代码**不含任何厂商 if 分支**。

**对标**：[NVIDIA/gpu-operator](https://github.com/NVIDIA/gpu-operator)、[rocm/gpu-operator](https://github.com/rocm/gpu-operator)、[liqcui/t-head-ppu-device-plugin](https://github.com/liqcui/t-head-ppu-device-plugin)。参考本地 `accelerator-platform-v8` 的分层与 Vendor Registry 思路，但**去掉了多租户与 WebUI**：这两个需求会把工程重心从"把卡管好"拉到"把平台做成产品"，与本工程目标不同（见 [ADR-0002](docs/decisions/0002-no-multitenancy-no-webui.md)）。

**当前优先级**：平头哥 PPU、AMD 与沐曦 MetaX 已在 cluster-c 完成**实机端到端验证**（2026-12-21 AMD/PPU，2026-12-23 MetaX：资源发现、Pod 分配、指标、标签、Profile 全部通过，见 [AMD/PPU 验证报告](docs/review/2026-12-21-cluster-c-validation.md) 与 [MetaX 验证报告](docs/review/2026-12-23-cluster-c-metax-validation.md)）。NVIDIA 已在 nvidia-node-01 完成**只读实机验证**（2026-12-24）与**端到端分配验证**（2026-12-27，30/30 断言：CDI 分配、`nvidia-smi` 指标、PodResources；见 [只读报告](docs/review/2026-12-24-nvidia-readonly-validation.md) 与 [端到端报告](docs/review/2026-12-27-nvidia-e2e-validation.md)）。其余厂商适配器是同一契约下的可编译实现，硬件侧验证程度不同，见 [§6 成熟度矩阵](#6-厂商适配器成熟度)。

---

## 1. 为什么需要一个"统一" Operator

厂商 Operator 的问题不是不能干活，而是**每加一种卡就多一套控制面**：

| 现状（多 Operator 并存） | 后果 |
|---|---|
| 每厂商一个 ClusterPolicy/DeviceConfig | 三份状态、三套 CRD、三种排障入口 |
| 各自的资源名（`nvidia.com/gpu`、`amd.com/gpu`、`huawei.com/Ascend910`、`alibabacloud.com/ppu`、`gpu.intel.com/xe`…） | 业务清单无法跨机型复用；调度器要认识 N 种资源 |
| 各自的标签语义（`nvidia.com/gpu.product` vs `metax-tech.com/gpu.*` vs `ppu.example.com/gpu.*`） | 巡检脚本、看板、GPU 池划分要写 N 份 |
| 各自的指标名（DCGM / device-metrics-exporter / pg-exporter） | 每接一种卡重做一次看板 |
| 各自的准入与调度扩展 | N 份 webhook，冲突后行为不可预测 |

统一 Operator 的收益：**一次接入，处处同构**。业务只写 `accelerator.com/gpu`，运维只学一套标签，监控只有一套指标名。代价是抽象层必须足够薄、足够诚实——下面这条是硬约束。

### 硬约束：抽象不能掩盖能力差异

不同卡的**能力**真的不同（MIG vs 软切分 vs 无分区；有无 runtime hook；显存是否可计量）。统一层只统一**资源名、标签名、指标名、生命周期**这四件事，**不假装**所有卡都能做 MIG。

所以：

- 分区能力通过 `PartitionProvider` 可选接口暴露，没有就返回 `ErrUnsupported`，而不是静默降级；
- 需要 runtime hook 的厂商（NVIDIA、昇腾）必须显式声明 `Capabilities.NeedsRuntimeHook=true`，运行时组件才会被启用；
- 能力矩阵写在 `AcceleratorNodeProfile.status.capabilities` 里，调度器与用户都能看到"这台机器不支持 MIG"。

---

## 2. 分层架构

```
┌──────────────────────────── 控制面（Deployment） ────────────────────────────┐
│  Policy Controller        Node Profile Aggregator      Scheduler Extender    │
│  （组件状态机 + 收敛）      （跨节点汇总/健康视图）        （拓扑与厂商打分，可选）  │
│                                                                             │
│  Admission Webhook：容忍度注入 + 厂商亲和提示 + 资源别名改写（可选）             │
└───────────────────────────────────┬─────────────────────────────────────────┘
                                    │ 渲染 DaemonSet / CR / Service
┌───────────────────────────────────▼─────────────────────────────────────────┐
│ 节点面（DaemonSet，单进程多子系统）                                            │
│                                                                             │
│  discovery(PCI/sysfs) → vendor.Detect → vendor.Enumerate → ┬─ deviceplugin   │
│                                                            ├─ labeler        │
│                                                            ├─ metrics        │
│                                                            ├─ topology       │
│                                                            └─ profile writer │
│  driver.Ensure（校验/安装）  runtime.Ensure（hook/CDI）                          │
└───────────────────────────────────┬─────────────────────────────────────────┘
                                    │ 厂商适配器（编译期注册）
┌───────────────────────────────────▼─────────────────────────────────────────┐
│ Vendor Plane：nvidia / amd / theader / metax / ascend / intel               │
│   每个适配器只做四件事：Match、Enumerate、Driver、Runtime/Metrics/Labels      │
└─────────────────────────────────────────────────────────────────────────────┘
```

四层职责边界（[0003 模块划分](docs/architecture/0003-module-division.md) 有完整的依赖矩阵）：

| 层 | 允许知道什么 | 禁止知道什么 |
|---|---|---|
| 控制面 | CRD、组件、节点标签 | 设备路径、PCI ID、`/dev` 名字 |
| 节点面 | 发现结果、适配器接口 | 具体厂商的设备路径（必须经适配器） |
| 适配器 | 本厂商的 PCI ID、设备节点、驱动、指标 | 其他厂商、集群状态、Kubernetes API |
| 发现层 | sysfs/procfs | 任何厂商语义（只输出 `PCIDevice`） |

**"适配器不碰 Kubernetes API"** 这条是设计红线：适配器是纯函数式硬件描述，可以在单测里用 fixture 跑，也可以在 `ppu-doctor` 这类离线工具里复用。

---

## 3. 资源模型：原生名优先，统一名可选

### 3.1 资源名

**默认（`mode: native`）每个厂商报自己的名字**，工作负载按资源名天然选厂商：

| 厂商 | 原生资源名 | 说明 |
|---|---|---|
| 平头哥 | `alibabacloud.com/ppu` | 主实现 |
| NVIDIA | `nvidia.com/gpu` | |
| AMD | `amd.com/gpu` | |
| 华为昇腾 | `huawei.com/Ascend910` | 生态普遍硬编码该名 |
| Intel | `gpu.intel.com/i915` 或 `gpu.intel.com/xe` | **按卡决定**：内核里哪个 KMD 绑定了它 |
| 沐曦 | `metax-tech.com/gpu` | 已在 cluster-c 实机验证（C550，PCI `9999:4000`） |

**为什么原生名是默认**：资源名不只表示数量，它承载语义。推理服务和模型对硬件的限制是真实存在的——
某个模型只支持 CUDA、某个服务只在 80GB 显存上放得下、某个框架只认昇腾。一个整数
`accelerator.com/gpu: 1` 无法表达"我要 NVIDIA A100"，调度器只能按数量筛，Pod 就会被放到
"有卡但不是那张卡"的节点上：容器起来了、CUDA 初始化失败，或者慢一个数量级。

`mode: unified` 是可选的聚合模式：所有卡只报 `accelerator.com/gpu`，用于确实需要"任意加速卡"的场景。

```yaml
spec:
  compatibility:
    mode: native          # 默认
    rewriteAliases: false # 仅 unified 模式可开：准入时把原生名改写成统一名
```

**不变式：一张卡在任何模式下只挂一个资源名。** 同一张卡同时出现在 `nvidia.com/gpu` 和
`accelerator.com/gpu` 下时，kubelet 会记两份容量，两个各要一个名字的 Pod 都能通过调度，
而 device plugin 不跨资源记账——**同一张物理卡会被分配给两个容器**。这是必然，不是概率。
合并逻辑在 `pkg/agent.merge()`，回归断言在 `pkg/agent/agent_test.go`。

选型（厂商 → 型号 → 显存）见 [0007 模型约束与放置](docs/architecture/0007-model-constraints-and-placement.md)：
资源名管厂商，节点标签 `accelerator.com/model` 管型号，`nodeSelector` 是硬约束；
需要"不想把池设计写进业务清单"时，用 Pod 注解 `accelerator.com/model: "A100*"` + extender。

原生资源名的清单**不在核心代码里**：每个适配器通过 `NativeResources()` 声明生态名，
每张卡通过 `Device.NativeResource` 声明自己用哪一个（Intel 的两套 KMD 靠这个分开），
webhook / agent / extender 从注册表读取。接新卡不需要改核心代码。

迁移到 unified 是一次集群级切换（本工程单例策略），逐池切换需要多实例（评审报告 P2-1）。

### 3.2 设备 ID

```
<vendorID>:<vendorDeviceUUID>      例如 nvidia:GPU-8a3f...  theader:0000:3b:00.0
```

每个资源的 capacity 都是整数，但 `Allocate` 必须知道"这 1 个额度是哪张卡"。设备 ID 前缀是唯一的反查依据，
也是混合厂商节点（少见但合法）能工作的原因；同一个节点上不同厂商的卡走各自的原生资源名。

### 3.3 标签契约（统一命名）

| 键 | 取值 | 含义 |
|---|---|---|
| `accelerator.com/vendor` | `nvidia`/`amd`/`ascend`/`theader`/`metax`/`intel`/`none` | 节点主厂商（按可分配卡数取最多者；驱动坏了仍报 PCI 检测到的厂商；无卡写 `none`） |
| `accelerator.com/installed` | `true`/`false` | **硬件是否存在**，不是"是否可用"。驱动挂了要报 `true`+`ready=false`，否则坏节点会伪装成 CPU 节点 |
| `accelerator.com/ready` | `true`/`false` | 出现的每个厂商都 healthy，且至少 1 张可分配卡 |
| `accelerator.com/count` | `0..N` | 可分配卡数（= 调度器会执行的那个数） |
| `accelerator.com/model` | `A100`/`MI300X`/`910B`/`M890P` | 型号 |
| `accelerator.com/product` | 规范化后的 SKU | 同 model，用于选型 |
| `accelerator.com/memory` | `80GB` | 单卡显存 |
| `accelerator.com/mixed` | `true`/`false` | 同节点多厂商；**恒写**，否则拆掉一张卡后 `mixed=true` 会永久残留 |
| `accelerator.com/partition` | `none`/`mig`/`sliced` | 分区模式 |
| `accelerator.com/driver-version` | `7.2.3.31700000` / `2.3.1-r684ce…` | 主厂商驱动版本 |

**每个节点、每个周期都返回同一组键**：JSON merge patch 只改动它显式命名的键，"不再成立"必须写成 `false`/`""`，不能靠省略。省略就是残留。

写过的键记录在节点注解 `accelerator.com/managed-labels` 上，因此**跨版本升级也能撤回**：
某个键不再产出时（例如适配器停止推断 `nvidia.com/mig.strategy`），新进程会把它从节点上删除，
而不是留下一个永远无人认领的旧标签；只撤回自己记录过的键，别的组件写的同名键不受影响。

`accelerator.com/device` 是 **NFD 的规则标签，只增不减**：实测把 NFD 的 PCI 白名单收窄后
`feature.node.kubernetes.io/pci-*` 消失，但 `accelerator.com/device=true` 至少在 4 分钟内不会被回收。
它只用来把 agent 调度到"曾经出现过加速卡"的节点，**不要用它判断硬件现在是否可用**——
那个判断看 `accelerator.com/installed` / `count` / `ready`（labeler 每周期重算）。

**厂商生态标签**由各适配器的 `Labels()` 追加并与统一标签同轮写入（值走同一套标签值脱敏规则）：

| 厂商 | 标签 |
|---|---|
| NVIDIA | `nvidia.com/gpu.{present,count,product,memory,family,compute.major,compute.minor,mode,replicas,sharing-strategy}`、`nvidia.com/mig.capable`、`nvidia.com/vgpu.present`、`nvidia.com/cuda.{driver-version,driver,runtime-version,runtime}.*`、`nvidia.com/gpu.machine`（与官方 GPU Feature Discovery 对齐；`gpu.deploy.*`、`gfd.timestamp`、`gpu-driver-upgrade-state` 描述官方组件自身状态，`mig.strategy` 属于 MIG manager 的配置值而非硬件事实，均不代写） |
| AMD | `amd.com/gpu.{product-name,device-id,vram,driver-version,family,cu-count,simd-count}`、`beta.amd.com/gpu.*` 镜像、`feature.node.kubernetes.io/amd-gpu=true`（与官方 ROCm node-labeller 对齐；产品名用内嵌 libdrm `amdgpu.ids`） |
| 平头哥 | `thead.com/ppu.present=true`、`board-type=ZW-M890P`（装机器/官方约定）；`ppu.alibabacloud.com/{device,vendor}` 与 `ppu.alibabacloud.com/gpu.{installed,count,product,board,family,memory,mode,ready,driver.major,driver.minor,driver.patch}`（参考 `t-head-gpu-operator`）；`ppu.example.com/{vendor,model,memory,driver-version}` 兼容镜像 |
| 沐曦 | `metax-tech.com/gpu.{installed,product,memory,family,driver.major,driver.minor,driver.patch}`（与官方 `metax-gpu-label` 对齐；`sriov`/`maca.ready`/`runtime.ready` 描述官方运行时组件，不代写） |

厂商自有标签由适配器 `Labels()` 追加，保留原有语义（如 `nvidia.com/mig.capable`），但**不作为统一契约的一部分**。

---

## 4. 组件与顺序

`AcceleratorClusterPolicy` 的字段即组件，顺序由依赖决定（[0005 生命周期](docs/architecture/0005-lifecycle-and-states.md)）：

| # | 组件 | 何时需要 | 说明 |
|---|---|---|---|
| 1 | `nodeFeature` | 总是 | 各厂商 PCI ID 的 NodeFeatureRule；可选（`spec.nodeFeature.syncWorkerConfig`，默认关）把 `03` PCI 类合并进 NFD 自己的 `nfd-worker.conf`。NFD 据此打 `accelerator.com/device=true` |
| 2 | `driver` | 总是 | `mode=validate`（默认，驱动由装机镜像提供）。`mode=managed` 会被**显式拒绝**而不是静默降级（见 P2-2 路线：托管交给 KMM） |
| 3 | `runtime` | 仅 `NeedsRuntimeHook` 的厂商 | NVIDIA toolkit / 昇腾 runtime；平头哥、AMD、沐曦跳过。**只检测、从不改 containerd 配置**，所以没有 validate/managed 之分。`state: ignored` 会**放行**该厂商（容量照报、Profile 里标 `RuntimeWaived`），适合"我知道缺运行时，先让卡可见" |
| 4 | `devicePlugin` | 总是 | 资源上报：默认按卡报各厂商原生名（unified 模式则只报聚合名） |
| 5 | `labeler` | 总是 | 统一标签，全节点。**禁用/忽略它时控制器会让 agent 接管写标签**（否则标签会静默冻结） |
| 6 | `topology` | 可选 | NUMA/PCIe/互连注解 |
| 7 | `metrics` | 可选 | 统一指标名 + DCGM 兼容别名（仅名称与单位一致的三项，见 `pkg/metrics.Alias`） |
| 8 | `validator` | 可选 | 部署后真实分配一张卡验证 |

`runtime` 组件是本工程与"每家 operator 各自实现"最本质的差异：它按节点上检测到的厂商**动态决定**是否部署 toolkit，而不是按集群级开关。混合集群里，NVIDIA 节点需要 toolkit、平头哥节点不需要，同一份策略必须同时成立。

组件级覆盖（`spec.components.<name>.{image,version,args,env,privileged}`）在渲染时生效：DaemonSet/Job 的镜像、参数、环境变量都取自策略，而不是写死在代码里。`privileged` 默认 false，只有需要执行厂商 SMI（平头哥 `ppu-smi` 打开 `/dev/alixpu`、沐曦 `mx-smi`/per-card `smi` sysfs）采集指标/标签时才显式开启；纯分配路径不需要它。

---

## 5. 快速开始

```bash
# 0) 前置：各节点驱动已由装机镜像安装（本 Operator 默认只校验）；
#    NFD 需自行安装一套，见 deploy/nfd/README.md
# 0.1) webhook 证书：无 cert-manager 时用脚本生成（会同时创建 Secret 并打印 caBundle 补丁命令）
./deploy/webhook/gen-certs.sh
#   已有 cert-manager：kubectl apply -f deploy/webhook/cert-manager.yaml，
#   再给 webhook 加上 inject-ca-from 注解（文件末尾有命令）

kubectl apply -k deploy/
kubectl -n accelerator-system rollout status deploy/universal-gpu-operator

kubectl apply -f deploy/samples/acceleratorclusterpolicy_default.yaml

kubectl get acceleratorclusterpolicy cluster -o jsonpath='{.status.phase}'
kubectl get acceleratornodeprofiles
kubectl get nodes -L accelerator.com/vendor,accelerator.com/count,accelerator.com/ready

# 业务侧：与厂商无关的清单
kubectl apply -f deploy/samples/smoke-test.yaml
kubectl -n accelerator-system logs smoke-accelerator
```

已经有一份 `nvidia.com/gpu` 的历史清单时通常不必改它：默认 native 模式本来就按原生名上报。
只有切到 `mode: unified` 并显式 `rewriteAliases: true` 时，webhook 才会把原生名改写成
`accelerator.com/gpu`（按 max 合并，不是相加），并打上 `accelerator.com/rewritten` 注解。

---

## 6. 厂商适配器成熟度

诚实标注，因为"编译通过"不等于"能在卡上跑"。

| 厂商 | PCI 匹配 | 设备枚举 | 驱动校验 | 运行时 | 指标 | 验证程度 |
|---|---|---|---|---|---|---|
| 平头哥 T-Head | `1ded` / class `0302` ✅ | `/proc/driver/alixpu` + `/dev/alixpu_ppu*` + dev_t 校验 ✅ | `alipci`+`alixpu`（`alixpu_peermem` 可选）+ 版本 ✅ | 无 hook（正确） | `ppu-smi` CSV：内存/利用率/GPU+显存温度/功耗/时钟/PCIe/ECC/retired/XID，字段分组回退 + DCGM 兼容别名 | **cluster-c 实机验证**：8×M890P、`alibabacloud.com/ppu`=8、144GB 标签、指标 8/8、PodResources 分配、`thead.com/ppu.present`+`ppu.alibabacloud.com/gpu.*` 标签；SMI 需 privileged |
| NVIDIA | `10de` ✅ | `/proc/driver/nvidia/gpus/<bdf>/information` 的 UUID/型号/**Device Minor**（不是枚举序号）+ `/dev/nvidia<minor>`/ctl/uvm ✅ | `nvidia`+`nvidia_uvm` + 版本 ✅ | nvidia-container-toolkit 或 CDI spec（`/var/run/cdi`、`/etc/cdi`；CDI 优先，需 kubelet 支持 `DevicePluginCDIDevices`） | `nvidia-smi --query-gpu`：显存/利用率/温度/功耗/SM+显存时钟/PCIe/ECC/retired/compute_cap/MIG 状态 + DCGM 兼容别名 | **2026-12-27 端到端实机验证**（nvidia-node-01，RTX 5070 Ti，driver 595.91.07）：30/30 断言、`nvidia.com/gpu=1`、CDI 分配、GFD 标签族、10 类指标、PodResources 分配；遥测/标签需 `privileged: true`（NVML 打开 `/dev/nvidia*` 被非特权 device cgroup 拒绝），样例见 [NVIDIA 策略样例](deploy/samples/acceleratorclusterpolicy_nvidia.yaml)；官方 devicePlugin/GFD 需暂停或替换 |
| AMD | `1002` + class `03` ✅ | BDF→`/sys/bus/pci/devices/<bdf>/drm` 精确映射 + `/dev/kfd`、render 节点 ✅ | `amdgpu`（`amdkfd` 内建时可选） | 无 hook | sysfs + render 节点唤醒：VRAM/利用率/edge+junction+mem 温度/功耗/sclk+mclk + DCGM 兼容别名 | **cluster-c 实机验证**：8×W7900D、`amd.com/gpu`=8、48GB 与官方标签对齐（内嵌 `amdgpu.ids` 型号）、指标 8/8、PodResources 分配；BMC `card0` 不再被误当 GPU |
| 昇腾 Ascend | `19e5` ✅ | `/dev/davinci*` + `/dev/davinci_manager` ✅ | `ascend` 驱动 + `npu-smi` | ascend-docker-runtime（必须） | `npu-smi` 解析（未实现） | 骨架，枚举与节点名靠约定 |
| 沐曦 MetaX | `9999` + class `03` ✅（`0380`/`9999:4000` 已实机核对） | BDF→`/sys/bus/pci/devices/<bdf>/drm` 精确映射 + `/dev/mxcd`、`cardN`、`renderDN` ✅；UUID 来自 `mx-smi -L`（缺失时退回 BDF） | `metax` 模块 + 版本（3.100.2） | 无 hook（节点 `metax` runtime/MACA 由官方组件或预装提供） | `mx-smi -j` + per-card `smi` sysfs：显存/利用率/hotspot 温度/板卡功耗/XCORE+MC 时钟/PCIe 宽度+代际/ECC + DCGM 兼容别名；`mx-smi -j` 非零退出仍解析 stdout | **cluster-c 实机验证**：8×C550、`metax-tech.com/gpu`=8、64GB 与官方标签对齐、指标 8/8、PodResources 分配、`metax-tech.com/gpu.*` 标签；SMI/sysfs 需 privileged；BMC `card0` 不再被误当 GPU |
| Intel | `8086` + class `03` ✅ | BDF→`/sys/bus/pci/devices/<bdf>/drm` 精确映射 ✅ | `i915` **或** `xe`（AnyOf）✅ | 无 hook（by-path 目录用 Mount 注入） | `intel_gpu_top` 需 CAP_PERFMON，本实现不采 | 结构完整 + fixture 测试；未在真机验证 |

`⚠️` 标记仍用于未在真机核实的厂商/PCI ID：一个错误的 vendor ID 会把错误的驱动装到错误的卡上，比不匹配更糟。MetaX 的 `0x9999` 已在 cluster-c 用 `lspci -nn` 核对（`9999:4000`，class `0380`），因此现在会正常渲染 `metax-accelerator` NodeFeatureRule；核对前该占位 ID 不产出规则的历史见 [2026-12-15 评审](docs/review/2026-12-15-optimization-review.md)。

> NVIDIA 的 CDI 分配要求 kubelet/containerd 支持 `DevicePluginCDIDevices` + CDI（本次验证：
> Kubernetes v1.35.8 / containerd 2.3.5）。更老的 kubelet 会忽略 `CDIDevices`，Pod 可能
> 拿不到 GPU；回退路径（设备节点 + `NVIDIA_VISIBLE_DEVICES`）需要 nvidia runtime hook。
> 另外，验证节点上的 CDI spec 由官方 k8s-device-plugin 生成；完全替换官方 operator 时需
> 独立提供 CDI spec 生成器或 runtime hook（见验证报告 §6）。

---

## 7. 仓库结构

```
api/v1alpha1/          AcceleratorClusterPolicy、AcceleratorNodeProfile
cmd/manager, cmd/agent 控制面 / 节点面入口
internal/controller/   状态机、节点汇总、DS/Job/Service 渲染与 SSA
internal/webhook/      容忍度注入 + unified 模式下的别名改写（含单测）
internal/scheduler/    调度扩展（纯函数打分 + HTTP extender）
pkg/vendors/           契约 + 编译期注册表（package vendors）
pkg/vendors/amd|ascend|intel|metax|nvidia|theader/  六家适配器
pkg/vendors/all/       空导入聚合（唯一认识全部适配器的地方）
pkg/discovery/         PCI/sysfs/procfs 原始事实，无厂商语义
pkg/deviceplugin/      多资源 gRPC 端点管理（每资源一个 socket）
pkg/driver, pkg/runtime 驱动与运行时供给（接口 + 通用实现）
pkg/labeler, pkg/metrics, pkg/topology
pkg/resource/          标签/注解/统一资源命名常量（不含厂商名）
pkg/agent/             节点流水线（discover → evaluate → merge → sync → publish）
deploy/
  crd/                 两个 CRD（手写 v1 structural schema）
  rbac/                4 个 SA / 5 个 Role（控制面、agent、labeler、webhook）
  manager/             控制面 Deployment
  webhook/             Service + MutatingWebhookConfiguration
  metrics/             ServiceMonitor（需 Prometheus Operator；可选，不随默认 kustomize 安装）
  nfd/                 NFD 前置说明与类白名单陷阱
  scheduler/           extender 启用方式与打分表
  samples/             默认策略、平头哥优先策略、AMD/平头哥/MetaX 样例与冒烟测试 Pod
docs/                  architecture/（7 篇）+ decisions/（6 篇 ADR）
  reference/           脱敏真机样本（amd-smi / ppu-smi / mx-smi / nvidia-smi）
  review/              静态评审 + 实机/只读验证报告
```

测试当前覆盖（18 个测试包、163 个测试函数）：

| 包 | 断言什么 |
|---|---|
| `pkg/vendors` | 注册表去重/排序、PCI 驱动检测不依赖驱动已加载、可分配过滤 |
| `pkg/vendors/nvidia` | procfs UUID/**Device Minor**→设备节点（不是枚举序号）、真实 `nvidia-smi` CSV 解析、`retired_pages` Yes/No 解码、GFD 官方标签族（含分隔符折叠）、CDI UUID→合格名（JSON/YAML，device-plugin spec 优先）、Enumerate→Labels 全链路、N/A 字段不产出指标 |
| `pkg/runtime` | CDI spec 优先；仅工具链二进制时 ready 但 message 提示未验证 containerd handler；两者都缺失才 NotReady |
| `pkg/deviceplugin` | 有 CDI 时只返回 `CDIDevices`（不重复注设备节点/环境）；无 CDI 时回退设备节点+UUID 环境，多卡 env 去重后逗号聚合 |
| `pkg/vendors/all` | **六家适配器都在册**、原生资源名唯一且不等于统一资源名、六家都发布已核实的 PCI 规则且 class 为 NFD 四位格式 |
| `pkg/vendors/theader` | procfs 宽松解析、Rdev/后缀三态、共享控制节点拒绝、**设备节点必须按厂商命名过滤**、SMI 字段分组回退、健康判定（volatile ECC/remap/XID）、官方/参考标签族 |
| `pkg/vendors/metax` | 已核实 `9999`/class `03` 匹配且不认领其他厂商、BDF→DRM 精确映射（BMC card0 被排除）、UUID/型号/64GiB 显存、`mx-smi -j` 非零退出仍解析、sysfs 回退、健康/ECC、官方 `metax-tech.com/gpu.*` 标签族与统一指标 |
| `pkg/vendors/intel` | BDF→DRM 节点精确映射、未绑定驱动的卡报 Unknown 而非隐藏、8086 网卡不被误判成 GPU、两个 KMD 资源名 |
| `pkg/labeler` | 全键恒返、`installed` vs `ready` 语义、残留键显式置空、坏驱动可见、厂商标签合并与空格→下划线脱敏 |
| `pkg/metrics` | 标签值只转义一次、ready 厂商仍有序列、别名单位/语义正确、DCGM 内存 MiB 派生、官方标签维度、分配时别名带 pod/namespace/container、PodResources 分配指标 |
| `pkg/driver` | 版本比较、`minVersion` 包装器、未知版本 ≠ 旧版本 |
| `internal/scheduler` | 13 个打分用例 + **真实 kube-scheduler 线上报文**的解码/回包形状 + vendor/model 硬过滤与 fail-closed |
| `pkg/agent` | 资源模式：native 一卡一名、unified 只报聚合名、未就绪厂商不报容量、profile 数组不为 null、PodResources 映射 |
| `pkg/vendors/amd` | BDF→DRM 精确映射（BMC card0 不被当成 GPU）、KFD 事实（CU/SIMD/GC family）、内嵌 `amdgpu.ids`、hwmon/唤醒遥测、render 缺失不算可分配 |
| `internal/controller` | agent DaemonSet 不被自己的 driver/profile 状态反锁（首装引导不变式）、privileged 仅显式开启、hostPath 挂载（含 `/opt/mxdriver`） |
| `internal/webhook` | max 合并、initContainer、别名覆盖、容忍度幂等 |

**未覆盖**：controller 状态机的 envtest、deviceplugin 的伪 kubelet 端到端、NVIDIA 分配链路的部署实测（只读验证已完成，见下）、昇腾真机。
AMD、平头哥 PPU 与沐曦 MetaX 已在 cluster-c 实机验证；完整证据见
[AMD/PPU 验证报告](docs/review/2026-12-21-cluster-c-validation.md)、
[MetaX 验证报告](docs/review/2026-12-23-cluster-c-metax-validation.md)，上一轮静态评审见
[评审与优化报告](docs/review/2026-12-15-optimization-review.md)。

---

## 8. 构建与验证

```bash
make verify          # gofmt + vet + build + test + vendor-coverage（CI 的唯一入口）
make test-race       # 需要 cgo/C 工具链，故不在 verify 里
make vendor-coverage # 断言核心包只 import 契约，不 import 任何适配器
make manifests       # 只生成 CRD；RBAC 是手写的（4 个 SA 权限不同，生成会把它们合并）
make image push
make offline-bundle  # 单 tar + sha256，适合离线转运
```

### 8.1 一条命令的端到端验证（kind）

```bash
hack/kind-e2e.sh                          # 建集群 → 装 NFD → 装 operator → 57 条断言 → 删集群
KEEP=1 hack/kind-e2e.sh                   # 保留集群以便排查
MIRRORS=daocloud hack/kind-e2e.sh         # 节点镜像走 daocloud（可直连时省略）
GPU_MODEL="NVIDIA A100-SXM4-80GB" GPU_COUNT=2 hack/kind-e2e.sh
```

脚本从**空 Docker** 开始：创建 kind 集群、用仓库里的 `Dockerfile.operator`/`Dockerfile.agent`
构建镜像、先在**没有 NFD** 的集群上装 operator（验证降级而不是死锁）、再装真实 NFD、写入
模拟的 PCI/procfs//dev 事实，最后按五个阶段断言：

| phase | 断言数 | 内容 |
|---|---|---|
| `install` / `nfd` | 14 | 无 NFD 时降级、NFD 消费我们的规则、状态消息可诊断 |
| `workload` | 18 | fixture → 标签 → 容量 → Profile/条件/指标 → 冒烟 Pod 拿到设备与 UUID |
| `switches` | 11 | labeler 接管与漂移纠正、runtime 放行/收回 |
| `nfdconfig` | 12 | 合并 NFD 配置（保留注释/缩进/键序，幂等） |
| `webhook` | 12 | 真实准入：unified 下改写 `nvidia.com/gpu`→`accelerator.com/gpu` 且 Pod 能跑；native 下不改写 |
| `extender` | 5 | 专用调度器实例 + extender：型号不匹配 → `Pending`，匹配 → 落到加速节点 |

`PHASES=install,workload` 只跑指定阶段；`REUSE_CLUSTER=1` 复用上次 `KEEP=1` 留下的集群。

硬件是唯一被模拟的部分：容器里没有 GPU，所以 PCI 属性、`/proc/driver/nvidia/gpus/*`、
`/dev/nvidia*` 与一个 stub `nvidia-container-toolkit` 写进 kind 节点；kubelet、设备插件注册、
调度、Allocate、NFD、标签、指标全部是真实组件。

脚本自带两个环境门禁，因为它们在真实主机上会把现象伪装成产品 bug：

- **`fs.inotify.max_user_instances`** 被其它负载耗尽时，kube-proxy 报的是
  `too many open files`，随后所有 Service（包括 apiserver）不通，operator 永远写不出状态；
- **宿主的 `HTTP_PROXY` 指向 localhost** 时，kind 节点继承它但那个地址在节点网络里不可达，
  所有镜像拉取失败；脚本会在创建节点时剥离它。


**当前状态（如实说明）**：代码已用 Go 1.24 编译、vet、测试通过（`go.sum` 已提交，构建可复现；`go.mod` 目标版本仍为 1.22）。
版本 **v0.4**（本地构建；正式发布镜像尚未推送，最近已推送版本为 v0.3；实机验证使用 harbor 上的验证标签 `v0.4-e2e2`）。

2026-12-21/22 在 cluster-c 完成**真机验证 + 干净卸载/重装复测**：AMD W7900D ×8 与平头哥 M890P ×8
同时被同一套控制面纳管，`amd.com/gpu` 与 `alibabacloud.com/ppu` 各报 8；冒烟 Pod 与分配测试 Pod
都能申请到卡；标签同时提供统一 `accelerator.com/*` 与官方兼容
`amd.com/gpu.*`/`beta.amd.com/gpu.*`、`thead.com/ppu.present`、`board-type`、
`ppu.alibabacloud.com/gpu.*`；指标提供 `accelerator_*` 与 DCGM 兼容族（含 FB MiB 派生、
`gpu`/`UUID`/`modelName`/`hostname` 标签）及基于 kubelet PodResources 的按 Pod 分配指标。

2026-12-23 在 cluster-c 的 MetaX C550 节点（8×C550，64 GiB，driver 3.100.2）完成
**MetaX 实机端到端验证**：`metax-tech.com/gpu`=8、`/dev/mxcd` + `cardN` + `renderDN` 按 BDF
注入、容器获得 `MACA_PATH`、`metax-tech.com/gpu.*` 标签与官方 `mx-exporter` 数值对齐、
`accelerator_*` + DCGM 兼容指标 8/8、PodResources 分配、validator Job 与官方 `mx-smi` JSON
非零退出容忍；详见 [MetaX 验证报告](docs/review/2026-12-23-cluster-c-metax-validation.md) 与
[mx-smi 样本](docs/reference/mx-smi-mxc550-sanitized.txt)。验证期间新 Operator 一度保持
生效（节点标签与指标服务保留复测），测试结束后已按要求**恢复官方 MetaX GPU Operator**，
`accelerator-system` 及 `accelerator.com/*` 标签已清理。

本轮还修掉了只在 MetaX 真机上暴露的问题：`mx-smi -j` 退出码 26 但 stdout 是完整 JSON、
per-card `smi` sysfs 在非 privileged 容器中 EPERM、`mx-smi` 位于 `/opt/mxdriver/bin`
而非 `/usr/local/bin`、DRM 节点必须按 BDF 映射（BMC 占 card0）、显存 sysfs 单位是 kB、
`showtemp` 是 0.01 °C。

2026-12-24 在 nvidia-node-01（NVIDIA GeForce RTX 5070 Ti，Kubernetes v1.35.8，
containerd 2.3.5，driver 595.91.07 / CUDA 13.2）完成 NVIDIA **只读实机验证**：官方 GPU Operator
v26.7.2（含 GFD、DCGM Exporter）原样保留，未部署、未替换。用本仓库代码构建的只读 probe 在主机上
真实读取 `/proc/driver/nvidia`、`/dev`、`/run/nvidia/driver`（`nvidia-smi` + `libnvidia-ml`）与
`/var/run/cdi`，确认：UUID 与 **Device Minor**（0）→ `/dev/nvidia0`；GFD 标签族
`nvidia.com/gpu.{product,memory,family,compute.*,mode,count,replicas,sharing-strategy}`、
`nvidia.com/cuda.*`、`nvidia.com/mig.*` 与官方数值一致；`nvidia-smi` 指标 10 类；CDI 合格名
`k8s.device-plugin.nvidia.com/gpu=GPU-...`。本轮修复：NVIDIA 从"不采集指标"补齐为
`nvidia-smi --query-gpu`；补 GFD 官方标签族；设备节点改用 **Device Minor**（不再假设枚举序号）；
分配优先 CDI、回退 UUID+设备节点；runtime 检测接受 `/usr/local/nvidia/toolkit` 与 CDI spec；
MIG 区分 capable 与 active。详见 [NVIDIA 只读验证报告](docs/review/2026-12-24-nvidia-readonly-validation.md)。

2026-12-27 在同一节点完成 NVIDIA **端到端分配验证**：暂停官方 GPU Operator 的 devicePlugin/GFD
（保留 driver、toolkit/CDI 与 NFD），部署 universal-gpu-operator v0.4-e2e2。30/30 断言通过：
NFD 标签、容量 1、统一与 GFD 兼容标签、`AcceleratorReady=True`、Profile、10 类指标、validator Job、
CUDA 冒烟 Pod 的 `nvidia-smi`、PodResources 分配指标与 DCGM 别名的 pod 标签；确认生效方是我们的
agent（`registered nvidia.com/gpu with kubelet`），不是官方 device plugin。验证后已恢复官方
operator 与 `vla-nvidia` workload。本轮修复：manager 的 blanket toleration 把副本放到 NotReady
节点、labeler 被 NotReady 节点判成 NotReady、非特权容器 NVML 失败、labeler 瞬时枚举失败误撤回
vendor 标签、GPU Operator NFD worker 名称识别，以及 `TARGET=real` e2e 的若干缺陷。详见
[NVIDIA 端到端验证报告](docs/review/2026-12-27-nvidia-e2e-validation.md)。

其余验证细节见上述验证报告；脱敏后的真机原始数据
（`amd-smi`、`ppu-smi`、`mx-smi`、`nvidia-smi`、官方指标对比）见：
[amd-smi 样本](docs/reference/amd-smi-w7900d-sanitized.txt)、
[ppu-smi 样本](docs/reference/ppu-smi-m890p-sanitized.txt)、
[mx-smi 样本](docs/reference/mx-smi-mxc550-sanitized.txt)、
[nvidia-smi 样本](docs/reference/nvidia-smi-rtx5070ti-sanitized.txt)、
[nvidia-e2e 样本](docs/reference/nvidia-e2e-validation-sanitized.txt)。

仍然**没有**验证过的部分，请当成"未验证"而不是"已完成"：

1. 昇腾真机仍未验证；NVIDIA 的 procfs/`nvidia-smi`/标签/指标与单卡 CDI 分配已在 nvidia-node-01 验证，但多卡分配、MIG 启用分支与独立 CDI spec 生成未验证（验证使用官方组件既有的 CDI spec）；
2. controller 状态机的 envtest、device plugin 的伪 kubelet 端到端（真机链路已通，单元级仍未覆盖）；
3. `make verify` 是在 Go 1.24.0 上跑的，而 Dockerfile 用 `golang:1.22`，镜像内需再跑一次；
4. `controller-gen` 的产出与手写 CRD 需在有工具链的机器上再 diff 一次；
5. `harbor.isuanova.com/hybrid-gpu` 是私有项目，跨集群部署需要 imagePullSecret
   （cluster-c 验证时使用集群内置 registry 同步同一镜像规避该前提）；
6. MetaX 的 sGPU/SR-IOV/vfio-gpu 未实现（Slicing=false）；MACA 用户态运行时与
   `/opt/maca` 注入依赖节点预装或官方 `metax-container-runtime`/`metax-maca`，
   本 Operator 只校验驱动并提供设备/环境变量/标签/指标。

---

### 8.2 WSL 里验不了什么（实测结论）

这台开发机是 WSL2 + RTX 5060 Laptop（驱动 591.76，`/dev/dxg` 10:258）。逐项结论：

| 项 | WSL 结论 | 证据 |
|---|---|---|
| GPU 在容器里能用（NVML/CUDA） | **宿主 container 可以**：`docker run --gpus all nvidia/cuda:12.4.0-base nvidia-smi` 返回真实型号/显存/算力；`nvidia-ctk cdi generate` 能产出真实 CDI spec（`nvidia.com/gpu`，deviceNode `/dev/dxg`） | 实跑通过 |
| GPU 在 **kind 节点/Pod** 里能用 | **不可以**：把 `/dev/dxg` + `/usr/lib/wsl/lib` 通过 kind `extraMounts` 挂进节点后，节点内 `nvidia-smi` 报 `Failed to initialize NVML: GPU access blocked by the operating system`（节点是 privileged）。这是 WSL2 对嵌套容器的限制，不是本 Operator 的路径问题 | 实跑失败 |
| MIG | **不可以**：消费级 5060 不支持 MIG（`mig.mode.current=N/A`），只能验证 `mig.capable=false` 的负向分支 | nvidia-smi 查询 |
| CDI 分配路径 | **部分**：spec 生成是真的；注入依赖运行时可用的真实设备，而设备在嵌套容器里不可用，因此"注入后能用"验不了。可验证的是"有 spec → 适配器按 UUID 选中 CDI 名 → 运行时注入设备节点"这一段 | 代码 + 上述限制 |

要验这几项需要**真正的 GPU 节点**（裸金属或 Linux 宿主 + GPU 直通）：那边不需要任何模拟，`hack/kind-e2e.sh` 里的 fixture 段可以跳过，冒烟 Pod 直接跑 `nvidia-smi`。

### 8.3 对真实 GPU 集群跑同一套断言（TARGET=real）

```bash
TARGET=real CONFIRM=1 \
  OPERATOR_IMAGE=<registry>/universal-gpu-operator:<tag> \
  AGENT_IMAGE=<registry>/accelerator-agent:<tag> \
  BUILD=0 hack/kind-e2e.sh
```

与 kind 模式的区别：

| 项 | kind | real |
|---|---|---|
| 集群 | 现建现删 | 用当前 kubecontext（不建不删，需 `CONFIRM=1`） |
| 硬件事实 | fixture 写入节点 | 节点自己的驱动，无任何模拟 |
| NFD | 现场安装 | 要求已装（`INSTALL_NFD=1` 才会安装） |
| agent 参数 | `--sys-root/--proc-root/--cdi-root` 指 fixture | 用默认值（`/sys`、`/proc`、`/dev`、`/var/run/cdi:/etc/cdi`） |
| 镜像 | 本地 build + kind load | `BUILD=1` 构建、`PUSH=1` 推送 |
| validator | `ignored` | 默认 `enabled`：Job 能拿到设备节点才算过 |
| 断言 | 与固定期望值比较 | 标签/Profile/容量/指标互相一致；给了 `GPU_MODEL`/`GPU_COUNT`/`GPU_DRIVER` 时再与真值比对 |
| 默认 phases | 全部 | `install,nfd,workload`（`switches` 会动节点 toolkit，`webhook`/`nfdconfig` 动集群，需显式指定） |
| 收尾 | 删 kind 集群 | 不动集群；`UNINSTALL=1` 删 policy 与 manager |

真机模式额外拿两个**外部真值**：一个 CUDA 容器跑 `nvidia-smi`（`SMOKE_GPU_IMAGE`，默认 `nvidia/cuda:12.4.0-base`），以及 Operator 自己的 validator Job。
这两条是 kind 里不可能通过的，也是 `TARGET=real` 存在的理由。

> 验证状态：2026-12-27 在 nvidia-node-01（RTX 5070 Ti）以 `TARGET=real` 跑通
> `install`/`nfd`/`workload` 三个阶段，`PASS=30 FAIL=0`；真实 GPU 上的 `nvidia-smi`、
> validator Job、CDI 分配与 PodResources 指标均通过，详见
> [NVIDIA 端到端验证报告](docs/review/2026-12-27-nvidia-e2e-validation.md)。
> 真实集群上 agent/labeler 需 `privileged: true` 才能让 NVML 访问 `/dev/nvidia*`；GPU Operator
> NFD 可通过 `NFD_NAMESPACE`/`NFD_MASTER_DEPLOY`/`NFD_WORKER_DS`/`NFD_WORKER_CM` 指定。
> 试图用「在节点里 bind-mount 覆盖 `/sys`」来伪造真机是行不通的：那会把 NFD/agent 看到的
> `/host-sys` 一起遮住（实测 `readdirent /host-sys/bus/pci/devices: no such file`）。

## 9. 许可证

Apache-2.0。
