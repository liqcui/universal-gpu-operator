# 0006 — 新增一个厂商：只改 2 个文件

> **实测基线（Intel 接入）**：新增一个厂商只动 **2 个文件** ——
> `pkg/vendors/<id>/<id>.go`（新文件）+ `pkg/vendors/all/all.go`（1 行空导入）。
> 别名改写表、NodeFeatureRule、能力矩阵、资源上报、调度、标签、指标全部由注册表自动获得。
> 如果哪一步做不到，说明契约缺东西 —— 先补契约，不要改核心代码。

## 前置：需要先查清的五件事

| 要查的 | 怎么查 | 为什么 |
|---|---|---|
| PCI vendor ID / class | `lspci -nn -d ::03xx` | 匹配依据；**不要猜**，猜错会装错驱动 |
| 设备节点集合 | 有卡机器上 `ls -l /dev/*` 对比无卡机器 | `DevNodes` 必须包含共享控制节点 |
| 驱动模块与版本路径 | `lsmod`、`/sys/module/<m>/version` | `Validate` 的输入 |
| 是否需要 runtime hook | 官方容器文档："是否需要 --runtime=nvidia 之类的 handler" | 决定 `Capabilities.NeedsRuntimeHook` |
| 指标来源 | 厂商 smi 命令及其 CSV/JSON 输出 | `Collect` 实现 |

查不到就**标未知**（能力位 false + 注释），不要照抄别人的常量。沐曦的 vendor ID 在本仓库就是占位值，这是刻意的诚实。

## 第一步：实现适配器（1 个文件）

`pkg/vendors/<id>/<id>.go`：

```go
package foo

import (
    "context"

    "github.com/liqcui/universal-gpu-operator/pkg/discovery"
    "github.com/liqcui/universal-gpu-operator/pkg/vendors"
)

const ID vendors.ID = "foo"

type Adapter struct{}

func New() *Adapter { return &Adapter{} }

// init 注册：import pkg/vendors/all 即生效，重复注册会在进程启动时 panic。
func init() { vendors.Register(New()) }

func (a *Adapter) ID() vendors.ID          { return ID }
func (a *Adapter) DisplayName() string    { return "Foo Accelerator" }
func (a *Adapter) Capabilities() vendors.Capabilities {
    return vendors.Capabilities{
        NeedsRuntimeHook: false,
        Metrics:          true,
        SharedControl:    true,
    }
}

func (a *Adapter) Match(d discovery.PCIDevice) bool {
    return d.VendorID == "1234" && strings.HasPrefix(d.Class, "03")
}

func (a *Adapter) Driver() vendors.DriverProvider   { return driver{} }
func (a *Adapter) Runtime() vendors.RuntimeProvider { return runtime{} }

func (a *Adapter) Enumerate(ctx context.Context, in vendors.EnumerateInput) ([]vendors.Device, error) {
    // 只读 in.DevRoot / in.SysRoot / in.ProcRoot，便于 fixture 测试
}

func (a *Adapter) Labels(devices []vendors.Device) map[string]string {
    return map[string]string{"foo.com/gpu.family": "..."}
}

func (a *Adapter) Collect(ctx context.Context, devices []vendors.Device) ([]vendors.Metric, error) {
    return nil, vendors.ErrUnsupported // 或真实实现
}
```

工程惯例：

- 适配器**不写** `DevNodes` 里的猜测量：所有路径必须 `os.Stat` 过；
- 无法确认健康的卡 → `Health: vendors.HealthUnknown`，不要默认 Healthy；
- 设备节点候选集必须按**本厂商命名**过滤后再匹配（参考 `theader.isPerCardNode`）。把 `/dev` 下所有字符设备按 minor 建索引，会让你把 `/dev/tty5` 当成卡发给容器；
- 所有外部命令走 `exec.CommandContext` 并带超时（参考 `pkg/vendors/theader/smi.go`）。

## 第二步：注册（1 行）

`pkg/vendors/all/all.go` 追加空导入：

```go
import _ "github.com/liqcui/universal-gpu-operator/pkg/vendors/foo"
```

适配器在 `init()` 里 `vendors.Register(New())`。注册表按 ID 排序，保证 `All()` 输出稳定（便于测试与 diff）。

## 第三步：把"我是谁"声明出来（两个方法，不是 1 个 YAML）

核心代码不保存任何厂商名单，所以适配器必须自己说清楚两件事：

```go
// 生态里已有的资源名（候选集）。可返回多个：Intel 一家就有两个（i915/xe）。
// 具体某张卡用哪个名字由 Device.NativeResource 决定。
func (a *Adapter) NativeResources() []string {
    return []string{"foo.com/gpu"}
}

// PCI 匹配描述，控制面据此自动渲染 NodeFeatureRule。
// 返回空的 VendorIDs 表示"我还不能担保这个 ID"，此时不会生成任何规则。
func (a *Adapter) PCIMatch() vendors.PCIMatch {
    return vendors.PCIMatch{VendorIDs: []string{"1234"}, Classes: discovery.DisplayClasses}
}
```

这两条**不是**可选的锦上添花：

| 不实现 | 后果 |
|---|---|
| `NativeResources()` | 该厂商的历史清单不会被 webhook 改写，节点也不会额外上报原生资源名 |
| `PCIMatch()` | 该厂商节点不会自动获得 `accelerator.com/device=true`，agent 的 nodeSelector 选不到它 |
| `PCIMatch()` 返回占位 ID | 更糟：别人的卡会被标成本厂商并被分配出去（沐曦的 `0x9999` 在 2026-12-23 真机核对前就因此不产出规则） |

生成出来的 NodeFeatureRule 形如（`accelerator-detection`，由 controller 每轮渲染）：

```yaml
- name: foo-accelerator
  labels:
    accelerator.com/device: "true"
    accelerator.com/vendor: foo
  matchFeatures:
  - feature: pci.device
    matchExpressions:
      vendor: {op: In, value: ["1234"]}
      class:  {op: In, value: ["0300", "0302", "0380"]}
```

值**不带 `0x` 前缀**；class 是 NFD 的**四位** class+subclass 形式（丢掉 programming
interface 字节）。2026-12-21 在 cluster-c 实机确认：NFD 写出的标签是
`pci-0300_1002.present` / `pci-0302_1ded.present`，写成六位 `030000` 的规则**一条都不会匹配**
（旧版本本工程正是这样，nodeFeature 一直 NotReady）。同时确认 NFD 的
`deviceClassWhitelist` 包含 `03`：PPU 踩过的坑，所有 AI 加速卡都会踩。

## 第四步：能力矩阵与文档（如实填写）

更新 `docs/architecture/0004-vendor-abstraction.md` 的能力表和 README 的成熟度矩阵。写 `false` 不丢人，写 `true` 但跑不起来才是事故。

## 第五步：测试（fixture，不需要真机）

```
pkg/vendors/foo/testdata/
├── sys/bus/pci/devices/0000:3b:00.0/{vendor,class,device,numa_node}
├── sys/bus/pci/devices/0000:3b:00.0/drm/{card3,renderD131}   # 卡号≠索引，故意的
├── sys/class/drm/card3/device/{device,mem_info_vram_total}
└── dev/dri/{card3,renderD131} + dev/dri/by-path/
```

> Windows 上无法创建带 `:` 的目录（PCI BDF 含冒号），所以 fixture 用例在 Windows 上会 SKIP 并说明原因，
> 在 Linux 上必须真的跑（见 `pkg/vendors/intel`）。

断言三件事：

1. `Match` 对正确 PCI 返回 true，对 NVIDIA 的 `10de` 返回 false；
2. `Enumerate` 在 fixture 下返回期望的 device 数、UUID、NUMA；
3. 缺共享控制节点时 `Enumerate` 返回错误或全部 Unknown（取决于你的策略，但要一致）。

## 第六步：端到端验证（三处必须一致）

在 `deploy/samples/` 加一个 `acceleratorpolicy_foo.yaml`，并在真机跑：

```bash
kubectl get acceleratornodeprofile <node> -o yaml   # devices 数量与 lspci 一致？
kubectl get node <node> -o jsonpath='{.status.allocatable.accelerator\.com/gpu}'
kubectl run t --image=busybox --restart=Never \
  --overrides='{"spec":{"containers":[{"name":"t","image":"busybox","command":["ls","-l","/dev"],"resources":{"limits":{"accelerator.com/gpu":1}}}]}}'
kubectl logs t
```

三处必须一致：`lspci` 数量 = Profile 里 devices 数 = `allocatable`。

## 反模式清单（评审时逐条对照）

| 反模式 | 为什么不行 |
|---|---|
| 在 `pkg/agent` 里写 `if id == "foo"` | 核心代码出现厂商分支，契约失效 |
| 适配器里读 `corev1.Node` | 破坏可测试性与分层 |
| 枚举时"看到 /dev 就上报"，不校验 rdev | 会把别人的卡分配给容器（vfio 重编号场景） |
| `Health` 默认 Healthy | 未知状态被当成可用，故障卡会被持续调度 |
| `Install` 里 `systemctl restart` 容器运行时 | Operator 不应重启宿主关键服务 |
| 把厂商 smi 的 JSON 字段名硬编码进核心指标层 | 字段名属于适配器，别名映射才属于核心 |
