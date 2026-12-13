# 0006 — 新增一个厂商：六步

> 目标：加一种卡只改 3 个文件 + 1 行注册 + 1 个 NodeFeatureRule，**不改任何核心代码**。如果做不到，说明契约缺东西，先补契约。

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

`pkg/vendor/vendors/<id>/<id>.go`：

```go
package foo

import (
    "context"

    "github.com/liqcui/universal-gpu-operator/pkg/discovery"
    "github.com/liqcui/universal-gpu-operator/pkg/vendor"
)

const ID vendor.ID = "foo"

type Adapter struct{}

func New() *Adapter { return &Adapter{} }

func (a *Adapter) ID() vendor.ID          { return ID }
func (a *Adapter) DisplayName() string    { return "Foo Accelerator" }
func (a *Adapter) Capabilities() vendor.Capabilities {
    return vendor.Capabilities{
        NeedsRuntimeHook: false,
        Metrics:          true,
        SharedControl:    true,
    }
}

func (a *Adapter) Match(d discovery.PCIDevice) bool {
    return d.VendorID == "1234" && strings.HasPrefix(d.Class, "03")
}

func (a *Adapter) Driver() vendor.DriverProvider   { return driver{} }
func (a *Adapter) Runtime() vendor.RuntimeProvider { return runtime{} }

func (a *Adapter) Enumerate(ctx context.Context, in vendor.EnumerateInput) ([]vendor.Device, error) {
    // 只读 in.DevRoot / in.SysRoot / in.ProcRoot，便于 fixture 测试
}

func (a *Adapter) Labels(devices []vendor.Device) map[string]string {
    return map[string]string{"foo.com/gpu.family": "..."}
}

func (a *Adapter) Collect(ctx context.Context, devices []vendor.Device) ([]vendor.Metric, error) {
    return nil, vendor.ErrUnsupported // 或真实实现
}
```

工程惯例：

- 适配器**不写** `DevNodes` 里的猜测量：所有路径必须 `os.Stat` 过；
- 无法确认健康的卡 → `Health: vendor.HealthUnknown`，不要默认 Healthy；
- 所有外部命令走 `exec.CommandContext` 并带超时，禁止裸 `exec.Command`。

## 第二步：注册（1 行）

`pkg/vendor/all/all.go` 追加空导入：

```go
import _ "github.com/liqcui/universal-gpu-operator/pkg/vendor/vendors/foo"
```

适配器在 `init()` 里 `vendor.Register(New())`。注册表按 ID 排序，保证 `All()` 输出稳定（便于测试与 diff）。

## 第三步：PCI 检测规则（1 个 YAML 片段）

`internal/component/nfd/manifests` 或代码里追加一条 NodeFeatureRule：

```yaml
- name: foo-accelerator
  labels:
    accelerator.com/device: "true"
    accelerator.com/vendor: foo
  matchFeatures:
  - feature: pci.device
    matchExpressions:
      vendor: {op: In, value: ["1234"]}
      class: {op: In, value: ["030000", "030200"]}
```

同时确认 NFD 的 `deviceClassWhitelist` 包含 `03`——PPU 踩过的坑，所有 AI 加速卡都会踩。

## 第四步：能力矩阵与文档（如实填写）

更新 `docs/architecture/0004-vendor-abstraction.md` 的能力表和 README 的成熟度矩阵。写 `false` 不丢人，写 `true` 但跑不起来才是事故。

## 第五步：测试（fixture，不需要真机）

```
pkg/vendor/vendors/foo/testdata/
├── sys/bus/pci/devices/0000:3b:00.0/{vendor,class,device,numa_node}
├── proc/driver/foo/devices/0/information
└── dev/  (只读路径列表，rdev 校验用注入的期望值)
```

断言三件事：

1. `Match` 对正确 PCI 返回 true，对 NVIDIA 的 `10de` 返回 false；
2. `Enumerate` 在 fixture 下返回期望的 device 数、UUID、NUMA；
3. 缺共享控制节点时 `Enumerate` 返回错误或全部 Unknown（取决于你的策略，但要一致）。

## 第六步：样例与端到端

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
