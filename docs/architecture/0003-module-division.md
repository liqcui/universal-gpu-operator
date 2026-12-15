# 0003 — 模块划分

> 依赖方向：`cmd → internal → pkg → (stdlib)`；`pkg/vendors/*` 是叶子，不被任何人 import（除 `all`）；`internal/controller` 不得 import `pkg/vendors`。

## 1. 包清单与职责

| 包 | 职责 | 不做什么 |
|---|---|---|
| `api/v1alpha1` | CRD 类型、默认值、状态结构 | 不含业务逻辑 |
| `cmd/manager` | 装配 controller/webhook，读 flag | 不含逻辑 |
| `cmd/agent` | 解析 flag，装配 agent，退出码 | 不含逻辑 |
| `internal/controller` | 策略状态机、节点聚合 | 不碰设备；不 import vendor |
| `internal/webhook` | 容忍度注入、unified 模式下的别名改写 | 不校验硬件；native 模式下**不改写**资源名 |
| `internal/scheduler` | 拓扑/厂商打分（纯函数）+ HTTP extender 适配 | 不直接调用 kube-scheduler API |
| `pkg/vendors` | **契约**：Vendor 接口、Device/Capability/Health 类型、注册表、设备 ID 编解码 | 不知道 Kubernetes |
| `pkg/vendors/*` | 六家适配器（nvidia/amd/ascend/theader/metax/intel） | 不 import client-go；不写日志到 stdout 以外 |
| `pkg/vendors/all` | 空导入，聚合注册 | 无逻辑 |
| `pkg/discovery` | sysfs/procfs 原始事实 → `PCIDevice`、`DevNode`、模块版本 | 无厂商语义 |
| `pkg/driver` | `Provider` 接口 + 通用校验器 + 状态机 | 不含厂商特定安装步骤（在适配器里） |
| `pkg/runtime` | `Provider` 接口 + runtime handler 检测/追加 | 不重启 containerd（返回"需重启"给上层） |
| `pkg/deviceplugin` | 多资源 gRPC 端点、注册、kubelet socket 监视、Allocate 路由 | 不枚举设备 |
| `pkg/labeler` | 统一标签计算 + merge patch | 不写厂商专有键（由适配器提供） |
| `pkg/metrics` | 统一指标渲染 + DCGM 别名映射 + 厂商采集器调度 | 不实现采集（适配器实现） |
| `pkg/topology` | NUMA/互连分组 + 注解 | 不做调度决策 |
| `pkg/resource` | 统一资源名、标签/注解常量 | 不含任何厂商名（厂商名由适配器声明） |
| `pkg/agent` | 节点流水线：discover→detect→ensure→publish | 不含任何厂商 if |
| `internal/version` | 构建信息 | — |

## 1.1 为什么契约包叫 `pkg/vendors` 而不是 `pkg/vendor`

`vendor` 是 Go 工具链的保留目录名：任何 import 路径里出现 `vendor` 路径元素都会被拒绝
（`use of vendored package not allowed`）。本仓库最初就叫 `pkg/vendor`，结果是**整个模块
无法编译**，而当时没有工具链、没人发现。见 [ADR-0006](../decisions/0006-pkg-vendors-layout.md)。

包名是 `vendors`，所以代码里写 `vendors.Device`、`vendors.ID`。

## 2. 依赖矩阵

|  | api | controller | webhook | scheduler | vendor | discovery | driver | runtime | dp | labeler | metrics | topo | resource | agent |
|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|
| controller | ● | — | | | | | | | | | | | ● | |
| webhook | ● | | — | | | | | | | | | | ● | |
| scheduler | | | | — | ● | | | | | | | ● | ● | |
| vendor | | | | | — | ● | | | | | | | ● | |
| discovery | | | | | | — | | | | | | | | |
| driver | ●(可选) | | | | ● | ● | — | | | | | | ● | |
| runtime | | | | | ● | | | — | | | | | ● | |
| deviceplugin | | | | | ● | | | | — | | | | ● | |
| labeler | | | | | ● | | | | | — | | | ● | |
| metrics | | | | | ● | | | | | | — | | ● | |
| topology | | | | | ● | | | | | | | — | ● | |
| resource | | | | | | | | | | | | | — | |
| agent | | | | | ● | ● | ● | ● | ● | ● | ● | ● | ● | — |

注意 `scheduler` 依赖 `vendor`（读能力矩阵做打分），而 `controller` 不依赖。这是刻意的：调度器需要"这台机器能不能 MIG"，控制面只需要"这台机器 ready 没有"。

## 3. 核心接口（签名即契约）

```go
// pkg/vendors/vendor.go
type Vendor interface {
    ID() ID
    DisplayName() string
    Match(pci discovery.PCIDevice) bool
    Capabilities() Capabilities
    Enumerate(ctx context.Context, in EnumerateInput) ([]Device, error)
    Driver() DriverProvider
    Runtime() RuntimeProvider
    Labels(devices []Device) map[string]string
    Collect(ctx context.Context, devices []Device) ([]Metric, error)
}

// 可选能力，用类型断言探测，不放进主接口
type PartitionProvider interface {
    Profiles(ctx context.Context) ([]PartitionProfile, error)
    Apply(ctx context.Context, d Device, p PartitionProfile) ([]Device, error)
}

// 驱动：两段式，Install 可返回 ErrUnsupported
type DriverProvider interface {
    Validate(ctx context.Context, in ValidateInput) (DriverInfo, error)
    Install(ctx context.Context, in ValidateInput, spec InstallSpec) error
}

// 运行时：只检测与"幂等追加 handler"，不重启容器运行时
type RuntimeProvider interface {
    Required() bool
    Detect(ctx context.Context, in RuntimeInput) (RuntimeInfo, error)
    Ensure(ctx context.Context, in RuntimeInput) (RuntimeInfo, error)
}
```

三条设计取舍：

1. **`Enumerate` 收 `EnumerateInput` 而不是裸 `[]PCIDevice`**：输入里带 `DevRoot/SysRoot/ProcRoot/SMIPath`，让适配器在测试里能被指向 fixture 目录。这是"可测试性驱动接口设计"的具体体现。
2. **可选能力用独立接口而非 `Capabilities` 布尔位**：调用方用类型断言，编译期就知道自己是否支持分区；布尔位只能在运行期 if。
3. **`Runtime.Ensure` 不改 containerd 配置的"写入"部分**：它只做检测与（managed 模式下的）幂等追加，重启决策留给运维。理由见 0002 §4。

## 4. 节点流水线（`pkg/agent`）

```
Run(ctx):
  1. discovery.Snapshot()                      // 一次，不可变
  2. vendors := registry.Detect(snapshot.PCI)  // 按 PCI 匹配，可能 0..N 个
  3. for v in vendors:
       cap := v.Capabilities()
       drv := v.Driver().Validate()            // 失败 → 标记，跳过本厂商
       if cap.NeedsRuntimeHook: rtm := v.Runtime().Ensure()
       devices := v.Enumerate(...)              // 失败 → 标记，跳过本厂商
       collect[v] = {devices, driver, runtime}
  4. merged := merge(collect)                  // 多厂商合并，处理 ID 冲突
  5. publish(merged):
       deviceplugin.Update(...)                 // 注册/更新资源
       labeler.Sync(...)
       metrics.Set(...)
       topology.Annotate(...)
       profile.Write(...)                       // 写 AcceleratorNodeProfile
  6. sleep(period); goto 1
```

第 3 步的"逐厂商独立失败"是核心：NVIDIA 适配器抛错不应让平头哥节点停止上报。每个厂商的失败被收集成 `VendorStatus{Ready, Reason}` 写进 Profile 与节点 Condition。

## 5. 多资源 gRPC 端点的组织

kubelet 以 **resource name** 为键注册插件，一个进程可以服务多个资源，但每个资源要独立 socket + 独立 Register。

```
pkg/deviceplugin.Manager
  ├─ endpoint("accelerator.com/gpu")   → socket accelerator-com-gpu-device-plugin.sock
  └─ endpoint("nvidia.com/gpu")        → native 模式（默认）：一张卡一个名字
  └─ endpoint("accelerator.com/gpu")   → 仅 unified 模式
```

`Manager.Sync(ctx, byResource)` 按资源名分组计算 device 列表（native 模式下按每张卡声明的名字分组），然后只对**变化了的** endpoint 推送 `ListAndWatch`；资源名从地图里消失时停止该 endpoint，kubelet 随即清掉陈旧容量。

## 6. 规模预期

| 包 | 行数 |
|---|---|
| pkg/vendors（含 5 适配器） | ~1400 |
| pkg/discovery | ~450 |
| pkg/deviceplugin | ~450 |
| pkg/driver + runtime | ~350 |
| pkg/agent | ~350 |
| internal/controller + scheduler + webhook | ~700 |
| pkg/labeler + metrics + topology + resource | ~600 |
| **合计** | **~4300** |

适配器是主力（平均 ~250 行/家）。如果适配器超过 400 行，通常说明它把发现逻辑复制了一份而不是用 `pkg/discovery`。

上表是设计期的估算。仓库当前实测：**40 个 `.go` 文件、约 7400 行（含测试）**。差额主要来自三处，都是事后看合理的：

1. 6 个适配器的 `Enumerate` 比估算长——每家都要处理「设备节点号 ≠ 索引」的兜底与 reason 记录，这一块无法靠共享代码压缩；
2. `internal/controller/components.go` 的 8 个组件渲染与状态判定（~400 行）在估算时被低估；
3. 测试（~1100 行）未计入原估算，因为设计期没把测试当交付物看，这是估算错误而不是代码膨胀。
