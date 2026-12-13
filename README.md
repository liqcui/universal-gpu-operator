# Universal GPU Operator（统一异构加速器 Operator）

一个 Go 编写的 Kubernetes Operator，用**同一套控制面**纳管 NVIDIA、AMD、华为昇腾、平头哥 PPU、沐曦等加速卡，对外只暴露一个扩展资源 `accelerator.com/gpu`。厂商差异被收敛进 `pkg/vendor` 的适配器契约里，核心调度、资源上报、标签、指标、拓扑代码**不含任何厂商 if 分支**。

**对标**：[NVIDIA/gpu-operator](https://github.com/NVIDIA/gpu-operator)、[rocm/gpu-operator](https://github.com/rocm/gpu-operator)、[liqcui/t-head-ppu-device-plugin](https://github.com/liqcui/t-head-ppu-device-plugin)。参考本地 `accelerator-platform-v8` 的分层与 Vendor Registry 思路，但**去掉了多租户与 WebUI**：这两个需求会把工程重心从"把卡管好"拉到"把平台做成产品"，与本工程目标不同（见 [ADR-0002](docs/decisions/0002-no-multitenancy-no-webui.md)）。

**当前优先级**：平头哥 PPU 为第一优先实现（`pkg/vendor/vendors/theader` 最完整），其余厂商适配器是同一契约下的可编译实现，硬件侧验证程度不同，见 [§6 成熟度矩阵](#6-厂商适配器成熟度)。

---

## 1. 为什么需要一个"统一" Operator

厂商 Operator 的问题不是不能干活，而是**每加一种卡就多一套控制面**：

| 现状（多 Operator 并存） | 后果 |
|---|---|
| 每厂商一个 ClusterPolicy/DeviceConfig | 三份状态、三套 CRD、三种排障入口 |
| 各自的资源名（`nvidia.com/gpu`、`amd.com/gpu`、`huawei.com/Ascend910`、`alibabacloud.com/ppu`） | 业务清单无法跨机型复用；调度器要认识 N 种资源 |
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

## 3. 统一资源模型

### 3.1 资源名

```
accelerator.com/gpu          # 唯一调度资源，整数，跨厂商通用
```

原生资源名（`nvidia.com/gpu` 等）默认**不上报**，只在 `spec.compatibility.publishNativeResources=true` 时作为**别名**额外上报，用于迁移期。为什么默认关闭：同一张卡上报两个资源，kubelet 会认为节点有两份容量，调度会超额分配（这是 1+1>2 的经典事故）。

迁移策略见 [ADR-0001](docs/decisions/0001-single-unified-resource.md)：别名 + webhook 改写，双轨一个发布周期后关掉别名。

### 3.2 设备 ID

```
<vendorID>:<vendorDeviceUUID>      例如 nvidia:GPU-8a3f...  theader:0000:3b:00.0
```

Unified 资源的 capacity 是一个整数，但 `Allocate` 必须知道"这 1 个额度是哪张卡"。设备 ID 前缀是唯一的反查依据，也是混合厂商节点（少见但合法）能工作的原因。

### 3.3 标签契约（统一命名）

| 键 | 取值 | 含义 |
|---|---|---|
| `accelerator.com/vendor` | `nvidia`/`amd`/`ascend`/`theader`/`metax` | 节点主厂商（多厂商节点取数量最多者，并置 `mixed=true`） |
| `accelerator.com/installed` | `true`/`false` | **全节点都写**，无卡节点写 false |
| `accelerator.com/ready` | `true`/`false` | 驱动 + 运行时 + 设备三者就绪 |
| `accelerator.com/count` | `0..N` | 可分配卡数 |
| `accelerator.com/model` | `A100`/`MI300X`/`910B`/`M890P` | 型号 |
| `accelerator.com/product` | 规范化后的 SKU | 同 model，用于选型 |
| `accelerator.com/memory` | `80GB` | 单卡显存 |
| `accelerator.com/mixed` | `true` | 同节点多厂商 |
| `accelerator.com/partition` | `none`/`mig`/`sliced` | 分区模式 |

厂商自有标签由适配器 `Labels()` 追加，保留原有语义（如 `nvidia.com/mig.config`），但**不作为统一契约的一部分**。

---

## 4. 组件与顺序

`AcceleratorClusterPolicy` 的字段即组件，顺序由依赖决定（[0005 生命周期](docs/architecture/0005-lifecycle-and-states.md)）：

| # | 组件 | 何时需要 | 说明 |
|---|---|---|---|
| 1 | `nodeFeature` | 总是 | NFD 配置 + 各厂商 PCI ID 的 NodeFeatureRule |
| 2 | `driver` | 总是 | `mode=validate`（默认，驱动由装机镜像提供）/ `mode=managed`（容器化安装，按厂商能力） |
| 3 | `runtime` | 仅 `NeedsRuntimeHook` 的厂商 | NVIDIA toolkit / 昇腾 runtime；平头哥、AMD、沐曦跳过 |
| 4 | `devicePlugin` | 总是 | 统一资源上报（+ 可选原生别名） |
| 5 | `labeler` | 总是 | 统一标签，全节点 |
| 6 | `topology` | 可选 | NUMA/PCIe/互连注解 |
| 7 | `metrics` | 可选 | 统一指标名 + DCGM 兼容别名 |
| 8 | `validator` | 可选 | 部署后真实分配一张卡验证 |

`runtime` 组件是本工程与"每家 operator 各自实现"最本质的差异：它按节点上检测到的厂商**动态决定**是否部署 toolkit，而不是按集群级开关。混合集群里，NVIDIA 节点需要 toolkit、平头哥节点不需要，同一份策略必须同时成立。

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
| 沐曦 MetaX | **`0x9999` 为待确认占位** ⚠️ | `/dev/mxcd` + `/sys/class/drm` | `metax` 模块 | 无 hook | 未实现 | 骨架；**必须先用 `lspci -nn` 核对 vendor ID 再上生产** |

`⚠️` 标记是刻意保留的：一个错误的 vendor ID 会把错误的驱动装到错误的卡上，比不匹配更糟。参考工程 ADR-0006 也做了同样标记，这里沿用以保持一致的谨慎程度。

---

## 7. 仓库结构

```
api/v1alpha1/          AcceleratorClusterPolicy、AcceleratorNodeProfile
cmd/manager, cmd/agent 控制面 / 节点面入口
internal/controller/   状态机、节点汇总、DS/Job/Service 渲染与 SSA
internal/webhook/      容忍度注入 + 资源别名改写（含单测）
internal/scheduler/    调度扩展（纯函数打分 + HTTP extender）
pkg/vendor/            契约 + 编译期注册表 + 适配器（vendors/*）
pkg/discovery/         PCI/sysfs/procfs 原始事实，无厂商语义
pkg/deviceplugin/      多资源 gRPC 端点管理（每资源一个 socket）
pkg/driver, pkg/runtime 驱动与运行时供给（接口 + 通用实现）
pkg/labeler, pkg/metrics, pkg/topology
pkg/resource/          资源命名与别名规则（单一事实源）
pkg/agent/             节点流水线（discover → evaluate → merge → sync → publish）
deploy/
  crd/                 两个 CRD（手写 v1 structural schema）
  rbac/                4 个 SA / 5 个 Role（控制面、agent、labeler、webhook）
  manager/             控制面 Deployment
  webhook/             Service + MutatingWebhookConfiguration
  nfd/                 NFD 前置说明与类白名单陷阱
  scheduler/           extender 启用方式与打分表
  samples/             默认策略、平头哥优先策略、冒烟测试 Pod
docs/                  architecture/（6 篇）+ decisions/（5 篇 ADR）
```

测试当前覆盖：`pkg/vendor`（注册表/检测/可分配过滤）、`pkg/vendor/vendors/theader`
（procfs 宽松解析、Rdev/后缀三态、共享控制节点拒绝、指标不臆造）、
`pkg/resource`（别名表往返）、`pkg/topology`（分组、Fingerprint 抑制重复写）、
`internal/scheduler`（13 个打分用例的分数带）、`internal/webhook`（max 合并、
initContainer、别名覆盖、容忍度幂等）。**未覆盖**：controller 状态机
（需要 envtest）、deviceplugin 的 gRPC 端点（需要伪 kubelet）。

---

## 8. 构建与验证

```bash
make verify          # gofmt + vet + build + test（CI 的唯一入口）
make vendor-coverage # 断言核心包不 import 任何 pkg/vendor/vendors/*
make manifests       # controller-gen 生成 CRD/RBAC，产出需与已提交文件一致
make image push
make offline-bundle  # 单 tar + sha256，适合离线转运
```

**当前状态（如实说明）**：代码在无 Go 工具链、无外网的环境下编写，**未编译、未测试**。
已做的静态自检只有两项，且都是弱检查：

1. 剥离字符串与注释后的括号配平（全工程 0 处不配平）；
2. 未使用 import 扫描——结果里 6 处 `k8s.io/klog/v2` 与 1 处 `errors` 均为误报
   （工具按路径末段猜别名，而这两个包的别名是 `klog`/`errors`；已逐个人工核对使用点）。

因此 `make verify` 仍必须第一次跑，最可能先报错的点：`pkg/vendor/vendors/*` 的
导入路径、`internal/scheduler` 的 HTTP 处理、以及 CRD 与 `api/v1alpha1` 的手写
deepcopy 是否与类型对齐。**不要假设"写了就能跑"**。

---

## 9. 许可证

Apache-2.0。
