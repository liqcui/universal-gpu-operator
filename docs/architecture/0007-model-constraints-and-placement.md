# 0007 — 模型约束与放置：资源名、标签、注解三层

> 异构集群的真正难点不是"把卡数报对"，而是**哪个模型能跑在哪张卡上**。
> 一个模型可能只支持 NVIDIA（CUDA 内核编译死了），或者只在 80GB 显存上放得下，
> 或者需要昇腾的 CANN。把这层约束交给"运维记得别放错"是行不通的。
>
> 相关决策：[ADR-0001](../decisions/0001-single-unified-resource.md)（原生名优先）。

## 1. 三层约束，从硬到软

| 层 | 表达 | 谁执行 | 适用 |
|---|---|---|---|
| **资源名** | `limits: nvidia.com/gpu: 1` | kubelet / 调度器（准入级） | 厂商级约束。**不做隐式改写**，写什么就落在什么上 |
| **节点标签** | `nodeSelector: accelerator.com/model: A100` | 调度器（准入级） | 型号覆盖率约束（显存、架构、代次） |
| **Pod 注解** | `annotations: accelerator.com/model: "A100*"` | 本工程 extender | 不想把池设计写进业务清单时；会给出"为什么没排上"的原因 |

三层是**叠加**的，不是替代关系：资源名决定厂商，标签/注解决定型号。

## 2. labeler 写出的可选择标签

| 标签 | 例子 | 说明 |
|---|---|---|
| `accelerator.com/vendor` | `nvidia` / `theader` / `intel` | 主厂商（按可分配卡数取多者） |
| `accelerator.com/model` | `A100` / `M890P` / `MI300X` | 从驱动/sysfs 读出的型号，已做标签值合法化 |
| `accelerator.com/product` | 同上 | 选型用（与 model 同值，稳定键名） |
| `accelerator.com/memory` | `80GB` | 单卡显存（同节点取多数） |
| `accelerator.com/partition` | `none` / `mig` / `sliced` | 分区模式 |
| `accelerator.com/mixed` | `true` / `false` | 同节点多厂商 |
| `accelerator.com/ready` | `true` / `false` | 驱动 + 运行时 + 至少一张可分配卡 |

全部键**每个节点每轮都写**（否则会残留上一轮的 `model`/`ready`，见评审报告 P1-1）。

### 2.1 厂商生态标签（与官方对齐）

labeler 同轮合并适配器 `Labels()` 返回的生态标签，让为官方 Operator 写的 nodeSelector/affinity
直接可用，同时保留上表的统一标签族：

- AMD：`amd.com/gpu.{product-name,device-id,vram,driver-version,family,cu-count,simd-count}` 与
  `beta.amd.com/gpu.*` 镜像，外加 `feature.node.kubernetes.io/amd-gpu=true`。产品名取自内嵌的
  libdrm `amdgpu.ids`（宿主文件较新时覆盖）；CU/SIMD/family 来自 KFD topology
  （`simd_count / simd_per_cu`、`gfx_target_version`），与 `amd-smi static` 一致。
- 平头哥：`thead.com/ppu.present=true`、`board-type=<model>`，以及参考实现的
  `ppu.alibabacloud.com/gpu.*`（installed/count/product/board/family/memory/mode/ready/driver.*）
  与 `ppu.alibabacloud.com/{device,vendor}`；另有 `ppu.example.com/*` 兼容镜像。
- 驱动版本同时写入统一键 `accelerator.com/driver-version`。

**不要**把厂商标签放进 `accelerator.com/*`：统一层只统一资源名/标签名/指标名/生命周期，
厂商生态名保留在原命名空间里，避免不同厂商的同名键冲突。

## 3. 三种写法（都是可执行的）

### 3.1 资源名选厂商（最低成本，推荐）

```yaml
resources:
  limits:
    nvidia.com/gpu: 1      # 只可能落在报 nvidia.com/gpu 的节点
```

平头哥 → `alibabacloud.com/ppu`；AMD → `amd.com/gpu`；昇腾 → `huawei.com/Ascend910`；
Intel → `gpu.intel.com/i915` 或 `gpu.intel.com/xe`（取决于内核里哪个 KMD 绑定了这张卡）；
沐曦 → `metax-tech.com/gpu`。

### 3.2 标签选型号（硬约束，不需要 extender）

```yaml
nodeSelector:
  accelerator.com/vendor: nvidia
  accelerator.com/model: A100
resources:
  limits:
    nvidia.com/gpu: 1
```

这是最稳的做法：调度器原生支持，故障时报 `FailedScheduling` 且原因明确。
显存约束可以配合 `accelerator.com/memory`，但标签是精确匹配，**不能表达"≥ 40GB"**——
需要范围约束时用 3.3 的 extender 或节点亲和性。

### 3.3 注解 + extender（不想把池设计写进清单）

```yaml
annotations:
  accelerator.com/vendor: nvidia
  accelerator.com/model: "A100*,H100"   # 逗号 = OR；结尾 *  = 前缀匹配
```

extender 在 `/filter` 里把不匹配的节点剔除，并在 `failedNodes` 里给出原因
（`model mismatch: pod wants A100*, node reports H100`），在 `/prioritize` 里为匹配项加分。
**"节点没报型号"被当作不匹配**（fail closed）：不确定不等于兼容。

启用方式见 [deploy/scheduler/README.md](../../deploy/scheduler/README.md)，并且 policy 里
`spec.scheduling.enabled=true`。

## 4. 为什么不把型号做成资源名

有人在别处这么做过：`nvidia.com/gpu-a100: 1`。本工程不做，理由：

1. 资源名一旦按型号分裂，kubelet 的 capacity 就按型号各算一份，**同一张卡会被重复计数**（与 ADR-0001 里"两个名字"是同一个坑）；
2. 型号数量是开放的（每家每年出新卡），资源名会无限膨胀，集群清单与 RBAC/配额都更难管；
3. 生态约定就是"一个厂商一个资源名 + 产品标签"（NVIDIA gpu-operator、AMD gpu-operator 都是这样）。

唯一的例外是**生态自己就按 KMD/SKU 分资源名**的情况（Intel i915/xe）——那时我们跟随生态，
因为不改会让上游已有的清单无法工作。

## 5. 已验证的行为（可复现）

```bash
go test ./internal/scheduler/... -run 'Filter|Model'   # 硬过滤 + 前缀匹配 + fail closed
go test ./pkg/agent/...                                # 一张卡一个资源名（native/unified 两种模式）
go test ./pkg/labeler/...                              # 标签全键恒返、坏驱动节点 installed=true/ready=false
```

## 6. 已知边界（诚实标注）

- **extender 是可选组件**：不启用时只有资源名 + 标签两层约束；注解不生效（不会"静默当作满足"，
  因为调度器根本不调用它）。
- **标签是精确匹配**：`accelerator.com/memory` 无法表达范围；需要范围约束时用 nodeAffinity
  （`Gt`/`Lt` 操作符）或 extender。
- **同节点多厂商**：`accelerator.com/model` 只能记录占多数的型号（`mixed=true` 标识存在多型号）；
  需要精确到某一张卡的放置，属于 device-level 调度（DRA / 拓扑感知），见评审报告 P2-6。
- **型号字符串来自厂商**：`A100-SXM4-80GB` 之类由适配器从 procfs/sysfs 读出，`A100*` 前缀匹配是
  为了吸收后缀差异，但型号本身没有"标准名"——不要在两个厂商之间做跨厂商型号匹配。
