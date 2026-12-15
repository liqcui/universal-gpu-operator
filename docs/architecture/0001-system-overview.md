# 0001 — 系统总览

> 状态：已实现（`pkg/`、`internal/`）。任务 1 的 `t-head-gpu-operator` 是本工程在单一厂商上的具体化版本，两者的设备发现逻辑同源。

## 1. 一句话

一层薄控制面 + 一层薄节点面 + 一组编译期注册的厂商适配器，把「哪种卡」从核心代码里彻底移除，只留一个资源名 `accelerator.com/gpu`。

## 2. 三平面视图

与任务 1 的两层（控制面/节点面）不同，这里是**三平面**，因为多厂商引入了「适配器」这个第三维：

```
控制平面 (Control Plane)
  Policy Controller / Profile Aggregator / Webhook / Scheduler Extender
        │ 只认 CRD 与节点标签
节点平面 (Node Plane)
  discovery → vendor.Detect → driver.Ensure → runtime.Ensure → 上报/打标/指标/拓扑
        │ 只认 pkg/vendors 接口
厂商平面 (Vendor Plane)
  nvidia / amd / theader / metax / ascend
        │ 纯硬件描述，不 import client-go
```

三平面之间的依赖是单向的：控制面不知道 `pkg/vendors` 的存在（它只读 `AcceleratorNodeProfile`）；节点面只依赖 `vendor.Vendor` 接口；适配器只依赖 `pkg/vendors` 的公共类型与 `pkg/discovery` 的 `PCIDevice`。

**这条"控制面不认识 vendor"的性质是可验证的**：`internal/controller` 里没有任何 `vendors/` 的 import。做 code review 时用 `go list -deps` 一查就知道有没有破。

## 3. 一次调度的完整链路

```
业务 Pod: limits: accelerator.com/gpu: 4
   │
   ├─[1] kube-scheduler 过滤：node.status.allocatable["accelerator.com/gpu"] >= 4
   │       （可选）Extender 打分：拓扑聚合度、同厂商、剩余卡数
   │
   ├─[2] kubelet → device plugin Allocate(IDs)
   │       插件按 ID 前缀路由到厂商适配器：
   │         nvidia:GPU-xxx  →  nvidia.DevicePath()  → /dev/nvidia3, /dev/nvidiactl, /dev/nvidia-uvm
   │         theader:0000:3b:00.0 → theader.DevicePath() → /dev/alixpu_ppu3, /dev/alixpu, /dev/alixpu_ctl
   │
   └─[3] CRI 注入 DeviceSpec
           NVIDIA/昇腾还需 runtime hook 改写 OCI spec 并注入驱动库；
           平头哥/AMD/沐曦只注入设备节点。
```

第 3 步的差异是**节点级**的，不是集群级的——同一集群可以同时存在需要 hook 和不需要 hook 的节点。所以 `runtime` 组件由节点 agent 在本地判断是否需要，而不是控制面下发一个全局开关（详见 [0002 §4](0002-principles.md)）。

## 4. 两个 CRD，各管一件事

### AcceleratorClusterPolicy（集群级单例 `cluster`）

描述**期望状态**：启用哪些组件、资源模式（native/unified）、别名改写开关、调度开关、组件级镜像与参数覆盖。

设计上刻意**没有** per-vendor 的一等字段（不存在 `spec.nvidia.driver.version`）。厂商参数统一走 `spec.vendors[nvidia].overrides`（map），因为每加一个厂商就改 CRD schema 会让 API 版本迭代变成体力活。代价是 overrides 的类型安全弱一些，用 validating webhook 兜。

### AcceleratorNodeProfile（每节点一个）

描述**观测状态**：这台机器上有哪些卡、什么厂商、驱动版本、运行时是否就绪、能力矩阵、拓扑分组。

为什么需要一个 CRD 而不是只靠标签：

| 信息 | 标签 | Profile |
|---|---|---|
| 卡数、厂商、型号 | ✅ | ✅ |
| 每张卡的 UUID / BDF / NUMA / 健康 | ❌（标签放不下） | ✅ |
| 驱动版本、运行时版本 | ✅（有限） | ✅ |
| 能力矩阵（MIG/slicing/CDI） | ❌ | ✅ |
| 拓扑分组 | 注解（JSON，难查询） | ✅（结构化） |

标签给调度器用（`nodeSelector` 必须快、必须在 Node 对象上）；Profile 给运维与审计用（`kubectl get anp` 一屏看完，可以 `-o jsonpath` 查询、可以做聚合）。两者由同一份发现快照生成，不会漂移。

## 5. 为什么"原生资源为主、统一资源可选"而不是反过来

初版选择"统一资源为准、原生名做别名"，理由是业务清单可以跨机型复用。这个理由在**同构**集群成立，在**异构**集群是错的：

- 资源名承载语义。模型和推理服务对硬件的限制是真实存在的（CUDA 只认 NVIDIA、80GB 显存、
  昇腾 CANN），而 `accelerator.com/gpu: 1` 是一个纯整数，表达不了"我要 A100"；
- 于是 Pod 会被调度到"有卡但不是那张卡"的节点上：容器起来了、初始化失败、或慢一个数量级；
- 空出来的统一资源还会让"容量够不够"这个判断失真——8 张 PPU 加 8 张 A100 在统一资源下就是 16，
  而一个只吃 CUDA 的任务一块也用不上。

所以现在的决策（ADR-0001）：**默认报原生名**（`nvidia.com/gpu`、`alibabacloud.com/ppu`、
`gpu.intel.com/{i915,xe}`…），资源名即厂商/平台契约；`mode: unified` 是可选的聚合模式，
用于确实"任意加速卡都行"的批处理。

型号/显存这类更强的约束不进资源名（那会让 capacity 按型号分裂、重复计数），而是走
**节点标签 + nodeSelector**（硬）和 **Pod 注解 + extender**（软硬结合），见
[0007 模型约束与放置](0007-model-constraints-and-placement.md)。

不变式：**一张卡只挂一个资源名**（ADR-0001）。两个名字必然重复记账，同一张卡会被分配给两个容器。

## 6. 与任务 1（平头哥专用 Operator）的关系

| 维度 | t-head-gpu-operator | universal-gpu-operator |
|---|---|---|
| 目标 | 把一种卡管到极致（MIG 预留、ICN 拓扑、板型映射） | 把多种卡管到"足够好且同构" |
| 组件数 | 7，全部围绕 PPU | 8，其中 `runtime` 按厂商动态启用 |
| 状态粒度 | 组件状态 + 节点 Condition | 组件状态 + 节点 Condition + **设备级 Profile** |
| 设备 ID | `ppu-0` / UUID | `<vendor>:<uuid>` |
| 适用 | 单一机型集群、离线交付 | 混合机型/混合代际、多团队共用集群 |
| 复用关系 | 设备发现的"Rdev 校验"逻辑被 `vendors/theader` 继承 | 可下沉为 `t-head-gpu-operator` 的上游 |

建议的落地顺序：单机型先用任务 1 拿到确定性；出现第二种卡时再切到任务 2。业务清单按各自厂商的原生资源名写，
需要"任意加速卡"的批处理任务用 unified 模式（可同时用 webhook 改写做过渡）。
