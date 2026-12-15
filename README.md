# Universal GPU Operator（统一异构加速器 Operator）

一个 Go 编写的 Kubernetes Operator，用**同一套控制面**纳管 NVIDIA、AMD、华为昇腾、平头哥 PPU、沐曦等加速卡，对外只暴露一个扩展资源 `accelerator.com/gpu`。厂商差异被收敛进 `pkg/vendors` 的适配器契约里，核心调度、资源上报、标签、指标、拓扑代码**不含任何厂商 if 分支**。

**对标**：[NVIDIA/gpu-operator](https://github.com/NVIDIA/gpu-operator)、[rocm/gpu-operator](https://github.com/rocm/gpu-operator)、[liqcui/t-head-ppu-device-plugin](https://github.com/liqcui/t-head-ppu-device-plugin)。参考本地 `accelerator-platform-v8` 的分层与 Vendor Registry 思路，但**去掉了多租户与 WebUI**：这两个需求会把工程重心从"把卡管好"拉到"把平台做成产品"，与本工程目标不同（见 [ADR-0002](docs/decisions/0002-no-multitenancy-no-webui.md)）。

**当前优先级**：平头哥 PPU 为第一优先实现（`pkg/vendors/theader` 最完整），其余厂商适配器是同一契约下的可编译实现，硬件侧验证程度不同，见 [§6 成熟度矩阵](#6-厂商适配器成熟度)。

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
│ Vendor Plane：nvidia / amd / theader / metax / ascend                       │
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
| 沐曦 | `metax-tech.com/gpu` | PCI ID 待核对 |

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

**每个节点、每个周期都返回同一组键**：JSON merge patch 只改动它显式命名的键，"不再成立"必须写成 `false`/`""`，不能靠省略。省略就是残留。

厂商自有标签由适配器 `Labels()` 追加，保留原有语义（如 `nvidia.com/mig.config`），但**不作为统一契约的一部分**。

---

## 4. 组件与顺序

`AcceleratorClusterPolicy` 的字段即组件，顺序由依赖决定（[0005 生命周期](docs/architecture/0005-lifecycle-and-states.md)）：

| # | 组件 | 何时需要 | 说明 |
|---|---|---|---|
| 1 | `nodeFeature` | 总是 | NFD 配置 + 各厂商 PCI ID 的 NodeFeatureRule |
| 2 | `driver` | 总是 | `mode=validate`（默认，驱动由装机镜像提供）。`mode=managed` 会被**显式拒绝**而不是静默降级（见 P2-2 路线：托管交给 KMM） |
| 3 | `runtime` | 仅 `NeedsRuntimeHook` 的厂商 | NVIDIA toolkit / 昇腾 runtime；平头哥、AMD、沐曦跳过。**只检测、从不改 containerd 配置**，所以没有 validate/managed 之分 |
| 4 | `devicePlugin` | 总是 | 资源上报：默认按卡报各厂商原生名（unified 模式则只报聚合名） |
| 5 | `labeler` | 总是 | 统一标签，全节点 |
| 6 | `topology` | 可选 | NUMA/PCIe/互连注解 |
| 7 | `metrics` | 可选 | 统一指标名 + DCGM 兼容别名（仅名称与单位一致的三项，见 `pkg/metrics.Alias`） |
| 8 | `validator` | 可选 | 部署后真实分配一张卡验证 |

`runtime` 组件是本工程与"每家 operator 各自实现"最本质的差异：它按节点上检测到的厂商**动态决定**是否部署 toolkit，而不是按集群级开关。混合集群里，NVIDIA 节点需要 toolkit、平头哥节点不需要，同一份策略必须同时成立。

组件级覆盖（`spec.components.<name>.{image,version,args,env}`）在渲染时生效：DaemonSet/Job 的镜像、参数、环境变量都取自策略，而不是写死在代码里。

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

已经有一份 `nvidia.com/gpu` 的历史清单时不必改它：webhook 会把它改写成
`accelerator.com/gpu`（按 max 合并，不是相加），并打上
`accelerator.com/rewritten` 注解说明改过什么。

---

## 6. 厂商适配器成熟度

诚实标注，因为"编译通过"不等于"能在卡上跑"。

| 厂商 | PCI 匹配 | 设备枚举 | 驱动校验 | 运行时 | 指标 | 验证程度 |
|---|---|---|---|---|---|---|
| 平头哥 T-Head | `1ded` / class `0302` ✅ | `/proc/driver/alixpu` + `/dev/alixpu_ppu*` + Rdev 校验 ✅ | 三模块 + 版本 ✅ | 无 hook（正确） | `ppu-smi` CSV | **主实现**，逻辑与 `t-head-gpu-operator` 一致，仍需真机 |
| NVIDIA | `10de` ✅ | `/proc/driver/nvidia/gpus` + `/dev/nvidia*` ✅ | `nvidia` 模块 + 版本 | nvidia-container-toolkit | DCGM 字段名 | 结构完整，未在真机验证 |
| AMD | `1002` ✅ | `/sys/class/drm/card*` + `/dev/kfd`、`/dev/dri/renderD*` ✅ | `amdgpu` 模块 | 无 hook | `amd_*` 通用指标 | 结构完整，未在真机验证 |
| 昇腾 Ascend | `19e5` ✅ | `/dev/davinci*` + `/dev/davinci_manager` ✅ | `ascend` 驱动 + `npu-smi` | ascend-docker-runtime（必须） | `npu-smi` 解析（未实现） | 骨架，枚举与节点名靠约定 |
| 沐曦 MetaX | **`0x9999` 为待确认占位** ⚠️ | `/dev/mxcd` + `/sys/class/drm` | `metax` 模块 | 无 hook | 未实现 | 骨架；**必须先用 `lspci -nn` 核对 vendor ID 再上生产**；占位 ID 不会被写进自动 NFR |
| Intel | `8086` + class `03` ✅ | BDF→`/sys/bus/pci/devices/<bdf>/drm` 精确映射 ✅ | `i915` **或** `xe`（AnyOf）✅ | 无 hook（by-path 目录用 Mount 注入） | `intel_gpu_top` 需 CAP_PERFMON，本实现不采 | 结构完整 + fixture 测试；未在真机验证 |

`⚠️` 标记是刻意保留的：一个错误的 vendor ID 会把错误的驱动装到错误的卡上，比不匹配更糟。参考工程 ADR-0006 也做了同样标记，这里沿用以保持一致的谨慎程度。

因此沐曦的占位 ID **不会**被写进自动渲染的 NodeFeatureRule（规则表里 `verified=false`）。在真机核对并改成 `true` 之前，沐曦节点只能靠人工打标签接入——这是刻意的，因为"自动标错厂商"的代价高于"需要人工确认一次"。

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
  nfd/                 NFD 前置说明与类白名单陷阱
  scheduler/           extender 启用方式与打分表
  samples/             默认策略、平头哥优先策略、冒烟测试 Pod
docs/                  architecture/（7 篇）+ decisions/（6 篇 ADR）+ review/（评审报告）
```

测试当前覆盖（13 个包、71 个测试函数）：

| 包 | 断言什么 |
|---|---|
| `pkg/vendors` | 注册表去重/排序、PCI 驱动检测不依赖驱动已加载、可分配过滤 |
| `pkg/vendors/all` | **六家适配器都在册**、原生资源名唯一且不等于统一资源名、占位 ID 的厂商不产出 PCI 规则 |
| `pkg/vendors/theader` | procfs 宽松解析、Rdev/后缀三态、共享控制节点拒绝、**设备节点必须按厂商命名过滤**（防把 `/dev/ttyN` 当卡）、指标不臆造 |
| `pkg/vendors/metax` | 占位 ID 不认领任何已验证厂商的卡 |
| `pkg/vendors/intel` | BDF→DRM 节点精确映射、未绑定驱动的卡报 Unknown 而非隐藏、8086 网卡不被误判成 GPU、两个 KMD 资源名 |
| `pkg/labeler` | 全键恒返、`installed` vs `ready` 语义、残留键显式置空、坏驱动可见 |
| `pkg/metrics` | 标签值只转义一次、ready 厂商仍有序列、别名单位/语义正确 |
| `pkg/driver` | 版本比较、`minVersion` 包装器、未知版本 ≠ 旧版本 |
| `internal/scheduler` | 13 个打分用例 + **真实 kube-scheduler 线上报文**的解码/回包形状 + vendor/model 硬过滤与 fail-closed |
| `pkg/agent` | 资源模式：native 一卡一名、unified 只报聚合名、未就绪厂商不报容量 |
| `internal/webhook` | max 合并、initContainer、别名覆盖、容忍度幂等 |

**未覆盖**：controller 状态机（需要 envtest）、deviceplugin 的 gRPC 端点（需要伪 kubelet）、
任何真机上的适配器行为。完整评审结论见 [评审与优化报告](docs/review/2026-12-15-optimization-review.md)。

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

**当前状态（如实说明）**：代码已用 Go 1.26.12 编译、vet、测试通过（`go.sum` 已提交，构建可复现）。
上一版 README 在这里写的是"未编译、未测试"——那不只是免责声明，它掩盖了一个事实：
**这个工程当时一行都编译不过**（`pkg/vendor` 是 Go 保留目录名）。修复过程与教训见
[ADR-0006](docs/decisions/0006-pkg-vendors-layout.md)。

仍然**没有**验证过的部分，请当成"未验证"而不是"已完成"：

1. 任何真机（PPU/NVIDIA/AMD/昇腾/沐曦）——适配器的 procfs/sysfs 解析只在 fixture 下跑过；
2. controller 状态机与 device plugin 的 gRPC 端点（无 envtest、无伪 kubelet）；
3. `make verify` 是在 Go 1.26 上跑的，而 Dockerfile 用 `golang:1.22`，镜像内需再跑一次；
4. CRD 是手写的，`controller-gen` 的产出可能与它不一致，需在有工具链的机器上 diff 一次。

---

## 9. 许可证

Apache-2.0。
