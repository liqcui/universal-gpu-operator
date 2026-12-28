# 0004 — 厂商抽象契约

> 这一篇是新厂商接入的**唯一依据**。写完适配器再看 [0006 接入清单](0006-adding-a-vendor.md)。

## 1. 契约全景

```
                  ┌──────────────────────────────┐
                  │         Vendor               │
                  │  ID / Match / Capabilities   │
                  │  Enumerate / Labels / Collect│
                  └──────┬───────────────┬───────┘
                         │               │
              ┌──────────▼──────┐  ┌─────▼──────────┐
              │ DriverProvider  │  │ RuntimeProvider │
              │ Validate        │  │ Required        │
              │ Install(可选)    │  │ Detect / Ensure │
              └─────────────────┘  └─────────────────┘
                         │
              ┌──────────▼──────────────┐
              │ PartitionProvider(可选)  │
              │ MIG / vGPU / slicing     │
              └──────────────────────────┘
```

`Vendor` 是必须实现的；`PartitionProvider` 通过类型断言探测。

另外两个**可选的声明式接口**决定了"新增厂商要不要改核心代码"：

| 接口 | 方法 | 谁在用 | 不实现的后果 |
|---|---|---|---|
| `NativeResourceProvider` | `NativeResources() []string` | `internal/webhook`（别名改写表）、`pkg/agent`（原生资源别名端点） | 该厂商的历史清单不会被自动改写；核心代码里**没有**兜底表 |
| `MatchDescriber` | `PCIMatch() vendors.PCIMatch` | `internal/controller`（渲染 NodeFeatureRule） | 该厂商不会自动获得 PCI 检测规则，需要人工打标签 |

这两个接口存在的理由很具体：它们的读者是**控制面**，而控制面不允许出现厂商名单。把
`nvidia.com/gpu`、`10de` 这类常量写进 webhook/controller，就等于每接一家卡都要改核心代码——
那正是本工程要避免的事。实现它们是声明式的（返回几个字符串/结构体），不是逻辑。

## 2. 数据结构

```go
type ID string   // "nvidia" | "amd" | "theader" | "metax" | "ascend" | "intel"

type Device struct {
    Vendor    ID
    UUID      string   // vendor-native UUID；缺失时用 BDF
    BDF       string   // 0000:3b:00.0
    Index     int      // 厂商内部序号，仅用于展示
    Model     string   // A100 / MI300X / 910B / M890P
    MemoryMiB int
    NUMA      int      // -1 = 未知
    Health    Health   // Healthy | Degraded | Unhealthy | Unknown
    Reason    string   // 健康判定的具体原因
    DevNodes  []string // 注入容器时需要的 /dev 路径（厂商负责给出完整集合）
    Mounts    []Mount  // 驱动库等非设备节点挂载（NVIDIA 需要，平头哥不需要）
    Envs      map[string]string // 厂商约定的可见设备变量
    CDI       []string // 厂商合格 CDI 名（如 k8s.device-plugin.nvidia.com/gpu=GPU-...）；设置后设备插件只返回 CDIDevices
    Capabilities Capabilities
    Labels    map[string]string // 厂商专有标签
}
```

关键约定：

- **`DevNodes` 必须包含共享控制节点**（如 NVIDIA 的 `/dev/nvidiactl`、平头哥的 `/dev/alixpu`）。适配器给全，设备插件不补。因为"哪些共享节点是必需的"只有厂商知道。
- **`CDI` 与 `DevNodes`/`Envs` 二选一**：CDI spec 已包含设备节点、驱动库挂载、hook 和环境；同时返回两者会重复注入，并可能与 toolkit 的 `NVIDIA_VISIBLE_DEVICES` 处理冲突。
- **`Health=Unknown` 不参与分配**。适配器无法确认时必须报 Unknown，不能默认 Healthy。
- **`UUID` 必须节点内唯一且重启后稳定**。BDF 在 PCI 重枚举时可能变，但仍是比"序号"更好的兜底。

## 3. 能力矩阵

```go
type Capabilities struct {
    NeedsRuntimeHook bool     // 注入驱动库/改 OCI spec 才能用
    CDI              bool     // 支持 CDI spec 注入
    MIG              bool     // 硬件分区
    Slicing          bool     // 软件切分（时间片/显存配额）
    Metrics          bool     // 有可采集的设备指标
    Topology         bool     // 能给出互连/NUMA 拓扑
    SharedControl    bool     // 有全卡共享的控制设备节点
}
```

当前实现值：

| 厂商 | NeedsRuntimeHook | CDI | MIG | Slicing | Metrics | Topology | SharedControl |
|---|---|---|---|---|---|---|---|
| nvidia | ✅ | ✅ `/var/run/cdi`、`/etc/cdi` | ⚠️ 硬件支持，本实现只分配整卡（MIG enabled → Unhealthy） | ❌ vGPU 未实现 | ✅ `nvidia-smi` | ✅ NUMA（互连质量需厂商工具） | ✅ `/dev/nvidiactl` |
| amd | ❌ | ⚠️（ROCm 可选） | ❌ | ❌ | ✅ | ✅ XGMI/NUMA | ❌ |
| theader | ❌ | ❌ | ⚠️（仅 810E/610E 支持，本实现不启用） | ❌ | ✅ ppu-smi | ⚠️ 仅 NUMA | ✅ `/dev/alixpu`、`/dev/alixpu_ctl` |
| metax | ❌ | ❌ | ❌ | ❌（厂商 SDK 支持，本实现不启用） | ✅ mx-smi + sysfs | ✅ NUMA | ✅ `/dev/mxcd` |
| ascend | ✅ | ❌ | ❌ | ❌ | ⚠️ `npu-smi` | ⚠️ HCCS | ✅ `/dev/davinci_manager` |

`⚠️` = 硬件/驱动或本实现未覆盖，Profile 里如实写 false/未验证，**不许写 true 然后靠运行时报错**。

## 4. 错误语义

```go
var (
    ErrUnsupported = errors.New("vendor: capability not supported")
    ErrNotReady    = errors.New("vendor: hardware not ready")
)
```

| 场景 | 返回 | 上层行为 |
|---|---|---|
| 能力不支持（如对 M890P 请求 MIG） | `ErrUnsupported` | 拒绝，Profile 标注，告警（用户错误） |
| 硬件未就绪（驱动未加载） | `ErrNotReady` | 不注册该厂商设备，`ready=false`，节点 Condition 说明 |
| 枚举内部错误（解析失败） | 包装后的 error | 该厂商本次跳过，保留上一次成功列表（避免抖动） |
| 设备健康异常 | 不返回 error | `Device.Health=Unhealthy`，从 allocatable 中剔除 |

**保留上一次列表**这条很关键：解析失败是瞬时的（`/proc` 读一半），如果直接清空，正在运行的 Pod 会被 kubelet 判为 `UnexpectedAdmissionError`。宁可短暂滞后，不可清空。

## 5. 六个适配器的实现要点

### nvidia

- 匹配：PCI vendor `10de`，class `0300/0302/0380`。
- 枚举：`/proc/driver/nvidia/gpus/<bdf>/information` 取 `Model`、`GPU UUID` 与 **`Device Minor`**；设备节点用 `/dev/nvidia<minor>`（**不能用枚举序号猜**），必须包含 `/dev/nvidiactl`、`/dev/nvidia-uvm`、`/dev/nvidia-uvm-tools`，存在时加入 `/dev/nvidia-modeset`。
- 驱动：校验 `nvidia` + `nvidia_uvm` 模块与 `/sys/module/nvidia/version`；`Install` 返回 `ErrUnsupported`（本构建不装驱动）。
- 遥测/标签：宿主机 `nvidia-smi --query-gpu`（官方 GPU Operator 的 driver root `/run/nvidia/driver`，通过 `LD_LIBRARY_PATH` 使用其中的 `libnvidia-ml`），输出 `accelerator_*` + DCGM 别名；节点标签对齐官方 GFD 的 `nvidia.com/gpu.*` / `cuda.*` / `mig.*`。NVML 直接打开 `/dev/nvidia*`，非特权容器的 device cgroup 会拒绝（`Failed to initialize NVML`），所以 agent/labeler 需要 `privileged: true`；仅 CDI 分配不需要。
- 运行时：CDI spec 优先；只有 toolkit 二进制时仍 ready，但在 message 里提示未验证 containerd runtime handler；两者都缺失才 NotReady。`Ensure` 只检测，**从不修改 containerd 配置**。
- 分配：CDI spec 存在时返回合格名 `kind=GPU-UUID`；否则回退设备节点 + `NVIDIA_VISIBLE_DEVICES=<GPU UUID>`。MIG 已启用时本构建把设备标为 Unhealthy（只分配整卡）。

### amd

- 匹配：`1002`，class `0300/0380`。
- 枚举：`/sys/class/drm/card*/device/` 取 `device`、`hwmon` 温度、`mem_info_vram_total`；设备节点 `/dev/kfd` + `/dev/dri/renderD<128+i>`。
- 无 runtime hook：ROCm 容器只要设备节点与用户组，和 PPU 同构。
- 指标：`amd_gpu_*` 通用名 + 可选 DCGM 别名。

### theader（平头哥，主实现）

- 匹配：`1ded`，class `0302`（放宽到 class 前缀 `03`）。
- 枚举：`/proc/driver/alixpu/ppus/*/information` 取 UUID 与 `Device Minor`/`Device Major`，再用 `stat(2)` 的 rdev 与 `/dev/alixpu_ppu*` 交叉校验；Rdev 不匹配的卡报 `Unknown`。
- 共享控制节点：`/dev/alixpu`、`/dev/alixpu_ctl` 必须存在，否则整机不上报。
- 驱动：三模块（`alipci`/`alixpu`/`alixpu_peermem`）+ `/sys/module/alixpu/version`。
- 指标：`ppu-smi --query-ppu` CSV，映射到 `DCGM_FI_DEV_*`（复用现成看板）。

### metax（沐曦）

- 匹配：`9999`，class 前缀 `03`（cluster-c 实机确认 `9999:4000`，class `0380`，MetaX C550）。
- 枚举：`/dev/mxcd` 共享控制节点必须存在；每张卡按 BDF 从 `/sys/bus/pci/devices/<bdf>/drm` 读出 `cardN` / `renderDN`（BMC 占 `card0`，GPU 是 `card1..`，不能按索引猜），设备节点为 `/dev/mxcd + /dev/dri/cardN + /dev/dri/renderDN`；`/dev/mxcd` 缺失时整机 `ErrNotReady`，DRM 缺失的卡报 `Unknown` 不可分配。
- UUID/型号：`mx-smi -L` 给出 `GPU-<uuid>` 与 `MXC550`；`mx-smi` 不可用时退回 BDF 与 sysfs `smi/showcardname`。宿主机二进制在 `/opt/mxdriver/bin/mx-smi`（`/usr/bin/mx-smi` 是指向它的符号链接），由 hostPath 挂载，不烘焙进镜像。
- 驱动：`metax` 模块 + `/sys/module/metax/version`（实测 3.100.2）。
- 显存：`mem_vram_total/used` 为 kB（67108864 kB = 65536 MiB = 64 GiB）；`mem_vram_*` 在非 privileged 容器也可读，是 `smi` 不可读时的降级路径。
- 指标：`mx-smi -j`（实测 3.100.2 返回退出码 26 但 stdout 是完整 JSON，必须解析 stdout 而非 gate 在退出码）+ per-card `smi` sysfs（`showtemp` 单位为 0.01 °C、`showclocks`、`pcicurrentlinkspeed/width`）→ 显存/利用率/hotspot 温度/板卡功耗/XCORE+MC 时钟/PCIe 宽度与代际/ECC；`showmem*`、`showtemp`、`showclocks` 等在非 privileged 容器返回 EPERM（"MetaX Sysfs File Unaccessible"），因此 agent/labeler 需 `privileged=true`。
- 标签：`metax-tech.com/gpu.{installed,product,memory,family,driver.major,driver.minor,driver.patch}` 与官方 `metax-gpu-label` 对齐；`sriov`/`maca.ready`/`runtime.ready` 属官方运行时组件，不代写。
- 运行时：无 hook（`NeedsRuntimeHook=false`），分配时注入与官方一致的 `MACA_PATH`/`MACA_CLANG_PATH`；`/opt/maca` 与 `metax` containerd runtime 由节点预装或官方 `metax-container-runtime`/`metax-maca` 提供。
- 能力：Slicing/SR-IOV/vfio-gpu 标 false（未实现），MIG false，Topology true（PCI sysfs NUMA）。

### ascend（昇腾）

- 匹配：`19e5`。
- 枚举：`/dev/davinci0..N`；共享节点 `/dev/davinci_manager`、`/dev/devmm_svm`、`/dev/hisi_hdc`。
- 运行时：**必须** `ascend-docker-runtime`（NeedsRuntimeHook=true），否则容器内看不到 `libascend*`。
- 资源：`huawei.com/Ascend910`（昇腾生态普遍硬编码该资源名，native 模式下直接可用）。若真机确认了 910B/910B2 的 device ID，按卡改 `NativeResource` 即可分 SKU 上报，核心代码不动。

### intel（Intel，第六家，用于验证"解耦"是否真的成立）

- 匹配：`8086`，class `0300/0302/0380`。**class 过滤是必须的**：8086 同时是 Intel 网卡的 vendor ID，
  不过滤的话一台插满 25GbE 的机器会看起来有 8 张 GPU。
- 驱动：`driver.AnyOf{Modules: ["i915","xe"]}`。同一批硬件可能由 legacy `i915` 或新 `xe` KMD 接管，
  一台机器只会有一个；用 `Inspector`（要求全部加载）会把**所有健康的 Intel 节点**判成驱动缺失。
- 枚举：`/sys/bus/pci/devices/<bdf>/drm` 读出 `cardN` / `renderD<M>`。**不要**用 `renderD128+i`
  猜编号：一张卡绑到 vfio 或内核复用 minor 之后，猜测依然会"成功"，只是拿到别人的节点。
- 挂载：`/dev/dri/by-path` 目录通过 `Device.Mounts` 注入，Intel 的 UMD 靠它解析硬件属性。
  这是契约里 `Mounts` 字段存在的第一个真实用例。
- 原生资源：`gpu.intel.com/i915` 与 `gpu.intel.com/xe`（上游 Intel GPU plugin 按 KMD 分两个资源名）。
  一个适配器可以声明多个候选名，但**每张卡只用其中一个**（`Device.NativeResource`），否则同一张卡会在两个资源名下各算一份容量。
- 指标：`Metrics=false`。Intel 的计数器来自 `intel_gpu_top`（需要 CAP_PERFMON 与宿主工具），
  编一个"看起来像利用率"的 sysfs 数字只会让人误解。

## 6. 为什么适配器不 import client-go

三条理由：

1. 可测试：适配器用 fixture 目录就能跑，不需要 envtest/kind。
2. 可复用：`ppu-doctor`、安装前检查脚本可以直接调同一个适配器。
3. 防泄漏：一旦适配器能访问 API，就会有人写"读 Node 标签决定枚举什么"，厂商逻辑与集群状态纠缠，再也没法单独验证。

需要集群信息怎么办？由 `NodeContext` 显式传入（节点名、标签子集、facts），而不是让适配器自己去查。
