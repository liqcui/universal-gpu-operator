# ADR-0001 — 资源名：原生名优先，统一名可选（同一张卡只挂一个名字）

- 状态：Accepted（2026-12-15 修订，推翻初版的"单一统一资源"决策）
- 影响范围：API（`spec.compatibility`）、device plugin、webhook、extender、所有业务清单

## 背景

每家厂商都有自己的资源名：`nvidia.com/gpu`、`amd.com/gpu`、`huawei.com/Ascend910`、`alibabacloud.com/ppu`、`metax-tech.com/gpu`、`gpu.intel.com/{i915,xe}`。

初版决策是**只报 `accelerator.com/gpu`**，理由是"一张卡报两个名字会让 kubelet 记两份容量"。这个理由本身是对的，但它把问题解错了：

> **资源名不只是数量，它承载语义。**
> 推理服务和模型对硬件有限制：某个模型只能跑 A100/H100，某个服务只编了 CUDA 镜像，
> 某个训练框架只支持昇腾。一个整数 `accelerator.com/gpu: 1` 无法表达"我要 NVIDIA A100"，
> 于是调度器只能按数量筛，异构集群里 Pod 会被放到"有卡但不是那张卡"的节点上——
> 表现为容器起来了、CUDA 初始化失败、或性能差一个数量级。

## 决策

**默认报原生名（native 模式）；统一名是可选的聚合模式（unified 模式）。同一张卡在任何模式下只挂一个资源名。**

```yaml
spec:
  compatibility:
    mode: native          # 默认
    rewriteAliases: false # 仅 unified 模式下可置 true
```

| 模式 | 节点上报 | 用途 |
|---|---|---|
| `native`（默认） | 各厂商自己的名字，按卡决定 | 生产默认。资源名即硬件契约：`nvidia.com/gpu` 只可能落在 NVIDIA 节点 |
| `unified` | 只有 `accelerator.com/gpu` | 确实需要"任意加速卡"的场景（批处理、通用推理网关） |

**不变式（不可协商）**：一个设备 ID 在一个节点上只出现在一个资源名下。合并逻辑在 `pkg/agent.merge()`，回归断言在 `pkg/agent/agent_test.go`。

## 为什么不是"两个都报"

同一张卡同时出现在 `nvidia.com/gpu` 与 `accelerator.com/gpu` 下时：

1. kubelet 认为节点有 2N 张卡；
2. 两个 Pod 各请求 1 个不同的名字，都会被判为"有容量"；
3. device plugin 的 Allocate 不跨资源记账 → **同一张物理卡被分配给两个容器**。

这不是"可能"，是必然：kubelet 的记账单位是 (node, resource name)，它没有"这两个名字是同一批卡"的概念。任何"双报 + 靠调度器/插件去重"的方案都需要自己维护一张跨资源的占用表，而那张表一旦与 kubelet 不一致就变成更难查的故障。

## 模型/SKU 约束怎么表达（这才是异构集群的真问题）

三层，按"硬 → 软"排列，详见 [0007 模型约束与放置](../architecture/0007-model-constraints-and-placement.md)：

1. **资源名**（最硬）：原生名选厂商；生态自带 SKU 级名字时（Intel i915/xe、后续昇腾 910B/910B2）按卡决定。
2. **节点标签 + nodeSelector/affinity**（硬，调度器原生支持）：`accelerator.com/model`、`vendor`、`memory`、`product`，由 labeler 写。
3. **Pod 注解 + extender**（软硬结合）：`accelerator.com/vendor`、`accelerator.com/model`（逗号=OR，`*`=前缀）。
   extender 在 `/filter` 里剔除不匹配节点并给出原因，在 `/prioritize` 里加分。

## 代价

- **业务清单按厂商写**：跨厂商复用需要改一行 `limits`。这是刻意的——"跨厂商复用"与"按型号选卡"是互相矛盾的需求，先满足后者。
- **迁移**：`native → unified` 是一次集群级切换（本工程单例策略，只能整体切）。逐池切换需要多实例（见评审报告 P2-1）。
  webhook 的别名改写只在 `mode=unified && rewriteAliases=true` 时生效，避免"资源名被悄悄改掉"。
- **兼容性**：`publishNativeResources` 字段已删除（v0.1 无存量用户）。`spec.compatibility.mode` 取代它。

## 被否决

| 方案 | 原因 |
|---|---|
| 只报 `accelerator.com/gpu`（初版） | 丢失厂商/SKU 语义，异构集群里模型放错卡 |
| 两个名字都报 | 必然重复记账，同一张卡可被分配两次 |
| 只报原生名、完全不提供聚合 | 通用批处理任务必须写死厂商；unified 模式作为可选出口解决这一点 |
| 用标签代替资源名（只靠 nodeSelector） | 资源名是**准入**级别的厂商保证；标签是"软"约定，Pod 忘写就会跨厂商 |
