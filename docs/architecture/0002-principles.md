# 0002 — 设计原理

## 1. 抽象的合适厚度

统一异构管理最容易犯的错是**抽象过厚**：定义"通用加速器"的庞大模型（计算单元、内存层级、引擎、队列……），然后为对齐模型写一堆适配代码。结果是加一种卡要改 8 个文件，且模型永远追不上硬件。

本工程的抽象只有三层，且每层都窄：

```
Device      —— 一张可分配的卡：ID、厂商、型号、显存、NUMA、设备路径、健康
Capability  —— 这张卡**能**做什么：分区方式、是否 CDI、是否需要 runtime hook
Provider    —— 这个厂商**怎么**做：驱动怎么校验、运行时怎么接、指标怎么采
```

刻意**不抽象**的东西：计算单元数、SM/CU 数、频率、带宽。它们是监控指标，不是调度依据；抽象它们只会制造维护负担。要这些数据就读厂商指标，原样透出（`accelerator_vendor_*`）。

判断标准一句话：**调度器需要用到的信息才进模型，其余透传。**

## 2. 核心代码零厂商分支

这条是硬性架构约束，可被工具检查：

```bash
# 必须返回空
go list -deps ./internal/controller ./pkg/deviceplugin ./pkg/labeler \
  | grep 'pkg/vendor/vendors/'
```

允许出现厂商名的地方只有四处：

1. `pkg/vendor/vendors/*`（适配器本体）；
2. `pkg/vendor/all/all.go`（空导入注册）；
3. `deploy/samples/*`（示例清单里写真实型号做人话说明）；
4. `docs/*`（能力矩阵）。

`pkg/vendor` 公共类型里如果需要判断"这个厂商是否支持 X"，用 `Capabilities` 字段，不用 `switch vendorID`。一旦有人在核心代码里写了 `if vendor == "nvidia"`，就说明适配器契约缺一个能力位——补字段，不改分支。

## 3. 能力诚实：不支持就报错，不静默降级

```go
var ErrUnsupported = errors.New("vendor: operation not supported by this accelerator")
```

典型场景：业务请求 MIG 切片，节点是 M890P（无硬件 MIG）。

- ❌ 静默降级为整卡：业务以为拿到了 1/7 卡，实际独占一张，配额与计费全错。
- ❌ 静默失败：Pod Pending，无事件。
- ✅ `PartitionProvider` 返回 `ErrUnsupported`，devicePlugin 拒绝该 profile 的请求，Profile CR 里 `capabilities.mig=false`，调度器/用户都能提前看到。

同理，`runtime.Ensure` 在"厂商需要 hook 但节点上没有"时返回错误并置 `accelerator.com/ready=false`，而不是让 Pod 起来后才发现 `libcuda.so` 不在。

## 4. 运行时供给是节点级、动态的

NVIDIA 的 GPU Operator 在集群级决定"是否部署 toolkit"。这在纯 NVIDIA 集群成立，在混合集群不成立：同一份 DaemonSet 不能既改 containerd 配置（NVIDIA 节点需要）又不改（平头哥节点不需要，改了反而增加故障面）。

所以本工程把 runtime 供给下沉到**节点 agent 的启动流水线**：

```
detect vendor → vendor.Runtime().Required()?
   ├─ false → 跳过（记 profile.runtime.required=false）
   └─ true  → 检查宿主是否已就绪（如 nvidia-container-runtime 在 containerd 的 runtime handler 里）
              ├─ 已就绪 → 记录版本，继续
              └─ 未就绪 → 尝试配置（需 spec.runtime.mode=managed）
                          └─ 失败 → 节点 ready=false，reason=RuntimeNotConfigured
```

**默认 `mode=validate`**：检查但不改 containerd。离线集群里改 `config.toml` 再重启 containerd 是最危险的操作之一，不应由 Operator 静默执行。`managed` 模式显式打开，并且只做"幂等追加 runtime handler + 不动默认 runtime"这一种改动。

## 5. 驱动：先校验，后托管

与任务 1 相同的判断（见那边的 ADR-0002），这里更彻底：`DriverProvider` 接口分成两段。

```go
type DriverProvider interface {
    // Validate 只读：返回版本与错误，绝不改动系统。
    Validate(ctx context.Context, node NodeContext) (DriverInfo, error)
    // Install 可选：返回 ErrUnsupported 表示"本厂商/本构建不支持安装"。
    Install(ctx context.Context, node NodeContext, spec InstallSpec) error
}
```

默认 `mode=validate`，`Install` 对多数厂商返回 `ErrUnsupported`。理由：离线场景驱动由装机镜像管，双所有者比没有所有者更糟。这条在 [ADR-0005](decisions/0005-validate-only-driver.md) 有完整论证。

## 6. 单一真相：发现只做一次

节点 agent 每个周期只跑一次 `discover()`，产出一个不可变 `Snapshot`，然后：

```
deviceplugin.Update(snapshot)
labeler.Sync(snapshot)
metrics.Set(snapshot)
topology.Annotate(snapshot)
profile.Write(snapshot)
```

五个消费者读同一份快照。这是"一个二进制多子系统"的根本原因（同任务 1 ADR-0003）：五份独立扫描在热插拔/驱动重载的瞬间必然互相矛盾，而这种矛盾最难排查——标签说 8 张、allocatable 说 7 张、指标说 6 张。

## 7. 命名即契约

四个名字必须唯一且稳定：资源名、标签前缀、指标名、设备 ID 格式。它们分布在 CRD、DaemonSet、业务清单、Grafana 面板、告警规则里，改一次要动五个地方。

所以：

- 资源名与标签前缀集中在 `pkg/resource`，其他包**只能**引用常量，不许拼字符串；
- 指标名集中在 `pkg/metrics` 的 `const` 块，DCGM 兼容别名映射表也在这里；
- 设备 ID 的构造/解析只有 `vendor.ParseDeviceID` / `vendor.Device.ID()` 两个入口。

`grep -rn '"nvidia.com/gpu"' --include=*.go` 应该只命中 `pkg/vendor/vendors/nvidia` 与测试。命中别处就是契约泄漏。

## 8. 失败模式

| 失败 | 谁发现 | 处置 |
|---|---|---|
| 厂商适配器 Detect 不匹配 | 节点 agent | 该厂商不参与，其他厂商继续；profile 记录 `unmatched` |
| 适配器 Enumerate 抛错 | 节点 agent | 本厂商 `ready=false`，不影响其他厂商 |
| 驱动缺失/版本不符 | driver.Validate | `accelerator.com/ready=false`，不注册设备插件 |
| 运行时未就绪 | runtime.Ensure | 同上，reason 区分 `RuntimeNotConfigured` |
| 设备节点 rdev 不匹配 | 适配器枚举 | 该卡 `Health=Unknown`，不进入 allocatable |
| 控制面挂掉 | Deployment | 数据面不受影响（已注册的插件继续工作） |
| Profile 写失败 | agent 日志 + metrics | 标签仍然正确（标签是调度的依据），Profile 是增强 |

最后一条很重要：**Profile 不在关键路径上**。它挂了不影响业务，只是运维少了一个视图。
