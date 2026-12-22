# cluster-c 实机验证：AMD W7900D + 平头哥 M890P（2026-12-21/22）

> 环境：cluster-c（Kubernetes v1.35.8，containerd 2.3.5，Ubuntu 24.04）
> 节点（脱敏命名）：`node-amd-01`（8×Radeon Pro W7900D）、`node-ppu-01`（8×ZW-M890P）
> 版本：`v0.2`（API group `accelerator.ugo.ai`）
> 目标：同一个 Operator 同时发现两类加速卡；Pod 按原生资源名申请；标签、Profile、指标
> 与官方 Operator 对齐并更丰富；卸载重装后仍可一键收敛。

> 脱敏说明：本文及 `docs/reference/` 中的真机样本已移除真实 IP、用户名、密码、主机名；
> 设备 UUID 统一替换为 `GPU-REF-NN`，序列号替换为 `<redacted-serial>`。PCI BDF、产品型号、
> 驱动版本与指标数值是硬件事实，予以保留。

## 1. 结论

**通过（含干净卸载 → 全新安装复测）。**

| 检查项 | AMD 节点 | 平头哥节点 |
|---|---|---|
| 资源名 | `amd.com/gpu: 8` | `alibabacloud.com/ppu: 8` |
| 驱动 | `amdgpu 7.2.3.31700000`（`amdkfd` 内建） | `alipci`/`alixpu 2.3.1-r684ce`（`alixpu_peermem` 未加载） |
| 统一标签 | `accelerator.com/{vendor=amd,model=AMD_Radeon_Pro_W7900D,memory=48GB,count=8,ready=true,driver-version=7.2.3.31700000}` | `accelerator.com/{vendor=theader,model=ZW-M890P,memory=144GB,count=8,ready=true,driver-version=2.3.1-r684ce111119}` |
| 官方兼容标签 | `amd.com/gpu.{product-name=AMD_Radeon_Pro_W7900D,device-id=744b,vram=48G,driver-version=7.2.3.31700000,family=GC_11_0_0,cu-count=96,simd-count=192}` 及 `beta.amd.com/gpu.*` 镜像、`feature.node.kubernetes.io/amd-gpu=true` | `thead.com/ppu.present=true`、`board-type=ZW-M890P`、`ppu.alibabacloud.com/gpu.{installed,count=8,product=M890P,board=ZW-M890P,family=gpgpu2,memory=144GiB,mode=passthrough,ready=true,driver.major=2,driver.minor=3,driver.patch=1}`、`ppu.alibabacloud.com/{device,vendor}`、`ppu.example.com/*` |
| Profile | 8 devices，UUID/BDF/NUMA 0/1，model=AMD Radeon Pro W7900D | 8 devices，PPU UUID/BDF/NUMA 2/4/6，memoryMiB=147456 |
| 指标 | VRAM、利用率、edge/junction/mem 温度、功耗、sclk/mclk、按 Pod 分配 | VRAM used/free、利用率、GPU/显存温度、功耗、SM/MEM 时钟、PCIe Gen/Width、ECC、retired、XID、按 Pod 分配 |
| 冒烟 Pod | `/dev/kfd` + `/dev/dri/renderD*` | `/dev/alixpu`、`/dev/alixpu_ctl`、`/dev/alixpu_ppu*` |
| 分配指标 | PodResources 精确映射到 Pod/namespace/container | 同左 |
| Node Condition / Phase | `AcceleratorReady=True`，Policy `Ready`（7 Ready / 1 Ignored） | 同左 |

## 2. 真机暴露并修复的问题

### 2.1 NFD 的 PCI class 是 4 位，不是 6 位

生成的 `NodeFeatureRule` 写 `class: ["030000","030200","038000"]`，而 NFD 写出的标签是
`feature.node.kubernetes.io/pci-0300_1002.present`（`0300`/`0302`）。规则从不匹配 →
`accelerator.com/device` 不存在 → agent DaemonSet desired=0。改为 `0300/0302/0380` 后
两个节点立即被标记，agent 才被调度。

### 2.2 agent 首装自锁

`devicePlugin` 组件依赖 `driver`/`runtime` 状态，而这两个状态由 agent 自己写出的
`AcceleratorNodeProfile` 汇总——没有 agent 就没有 profile，没有 profile 就永远不创建 agent。
改为只依赖 `nodeFeature`：agent 启动后先校验驱动，驱动不通过时它本来就不会上报设备。
新增 `internal/controller/components_test.go` 固定该不变式。

### 2.3 平头哥 procfs 的真实字段名

真实 `information` 文件是 `PPU UUID:`、`Bus Location:`、`Device Minor:`（无 `Device Major`），
旧解析只认 `uuid`/`PCI Bus ID`，导致 UUID/BDF 全空、NUMA 丢失、设备 ID 退化成 `ppu-N`。
现在兼容真实字段，并以目录名（BDF）兜底。设备节点按 **dev_t minor** 精确匹配
（`/dev/alixpu_ppu0` 的 minor 是 1，不是 0）。

### 2.4 可选内核模块

- AMD：`/dev/kfd` 存在但内核把 `amdkfd` 编进内核（无 `/sys/module/amdkfd`）；
- 平头哥：`alixpu_peermem` 未加载。

`Inspector` 新增 `OptionalModules`：报告但不阻塞。

### 2.5 ppu-smi 查询字段分组回退

旧查询包含被 ppu-smi 1.31 拒绝的
`ecc.volatile.uncorrected.aggregate.total`，一条无效字段使**整个 CSV** 失败 → 指标全空。
现在按「base + health + extended」分组尝试，逐级降级（`all → base+health → base+ext → base`），
并把健康字段改成文档拼写 `ecc.errors.uncorrected.volatile.total` / `...volatile.dram`。

健康判定与参考实现一致：**volatile uncorrected ECC > 0、`remapped_rows.failure=Yes`、
`xid.correctable.*` 非零**才标记 `Unhealthy` 并停止分配；历史计数（aggregate ECC、retired pages）
只上报指标，不摘除容量。

### 2.6 SMI 需要 privileged 才能打开设备节点

hostPath 挂载只让节点文件出现，device cgroup 仍拒绝 `open(2)`：
`head /dev/alixpu` 返回 `Operation not permitted`，ppu-smi 报 `driver is not loaded`。
新增显式 `spec.components.<name>.privileged`（默认 false），仅在采集厂商 SMI 指标时开启；
纯分配路径不需要。标签里的 `accelerator.com/memory=144GB` 依赖 ppu-smi，labeler 也需开启。

### 2.7 Profile status 数组不能为 null

`status.warnings` 是 CRD 里的 array；Go 的 nil `[]string` 编码成 `null`，API server 以
`status.warnings: Invalid value: "null"` 拒绝**整个** status apply。改为非 nil 空数组，
并新增 `status.devices` 总数字段，`kubectl get anp` 直接显示 8。

### 2.8 AMD 的 DRM 映射不能按枚举序号

`card0` 是 ASPEED BMC（vendor `1a03`），Radeon 是 `card1..card8`。改为
`/sys/bus/pci/devices/<bdf>/drm` 精确映射；同时读取 `unique_id`、`mem_info_vram_total/used`、
`gpu_busy_percent`、`hwmon`。

### 2.9 两种角色的写入边界

agent 与 labeler 之前都写 labels/profile/condition：labeler 没有 `nodes/status update` 权限，
条件写入一直 Forbidden；两个 writers 还会互相覆盖 profile。现在：

- labeler：只写节点标签（全节点），接收与 agent 相同的 policy 参数；
- agent（仅加速节点）：写 Profile、topology、node condition，运行 device plugin 与指标；
- RBAC 给 agent 增加 `nodes/status update`，labeler 收紧为只 patch nodes。

### 2.10 其它基线修复

- `accelerator.com/memory` 向上取整：49136 MiB → 48GB（截断会显示 47GB）；
- API group 从 `accelerator.example.com` 改为 `accelerator.ugo.ai`；
- agent 运行时改为最小 Ubuntu 24.04（宿主 ppu-smi 动态链接）；镜像 `v0.2`。

### 2.11 AMD 型号来自 libdrm 的 `amdgpu.ids`，并内嵌官方表

官方 ROCm node-labeller 用 `/usr/share/libdrm/amdgpu.ids` 把 PCI ID 映射成产品名。
cluster-c 节点自带的 libdrm 表**缺少 744B**（只有 7448/7449/744A/744C），因此我们：
1. 从官方 device-plugin 镜像提取同款 `amdgpu.ids` 内嵌进二进制；
2. 优先合并宿主文件（更新时覆盖）；
3. 都没有时退回 `gfx-<device-id>`。

节点标签 `accelerator.com/model` 与 `amd.com/gpu.product-name` 因此变成
`AMD_Radeon_Pro_W7900D`，与官方一致。

### 2.12 AMD runtime-PM 挂起导致 sysfs EBUSY → 打开 render 节点唤醒

空闲时 `hwmon/*` 与 `gpu_busy_percent` 返回 `EBUSY`。在 privileged agent 内短暂
`open(/dev/dri/renderD<N>, O_RDWR)` 后读取并立即关闭，即可拿到真实值：
edge/junction/mem 温度、PPT 功耗、sclk/mclk、利用率。无法打开（无权限/设备节点缺失）时
仍只上报可读的 VRAM 计数，不伪报 0。

### 2.13 T-Head SMI 扩展字段

新增并解析：`power.draw`、`clocks.current.cu`、`clocks.current.memory`、
`temperature.memory`、`utilization.memory`、`pcie.link.width.current`、
`pcie.link.gen.current`、`retired_pages.pending`、`remapped_rows.failure`、
`xid.correctable.*`。实测 `retired_pages.pending` 返回 `No/Yes`，解析器兼容数字与布尔。

### 2.14 官方兼容指标族（DCGM / ACK）

- 同名同单位别名：`DCGM_FI_DEV_GPU_UTIL/GPU_TEMP/POWER_USAGE/SM_CLOCK/MEM_CLOCK/
  MEMORY_TEMP/MEM_COPY_UTIL/PCIE_LINK_WIDTH/PCIE_LINK_GEN/RETIRED_PENDING/XID_ERRORS/
  ECC_DBE_VOL_TOTAL`。
- 单位换算派生族（不进 Alias，单位不同必须显式换算）：由字节计数得到 MiB 的
  `DCGM_FI_DEV_FB_TOTAL`、`DCGM_CUSTOM_DEV_FB_TOTAL`、`DCGM_FI_DEV_FB_USED`、`DCGM_FI_DEV_FB_FREE`。
- 别名标签补齐官方常见维度：`gpu`、`UUID`、`modelName`、`hostname`（同时保留统一标签）。
- 节点级 `DCGM_FI_DEV_COUNT`、`num_devices`、`allocated_num_devices`。

### 2.15 按 Pod 的分配指标（kubelet PodResources API）

agent 挂载 `/var/lib/kubelet/pod-resources`，每周期调用 `v1.PodResourcesLister.List`，
用设备插件上报的 DeviceID（`amd:<uuid>` / `theader:<GPU-uuid>`）精确映射到
namespace/pod/container，输出：

```
accelerator_allocated_devices / accelerator_free_devices
accelerator_device_allocated{...,namespace,pod,container} 0|1
num_devices / allocated_num_devices
```

不需要集群级 Pods list RBAC，也不依赖 Pod limits 估算。socket 缺失时静默降级为 0 分配。

### 2.16 官方一致甚至更丰富的节点标签

| 家族 | AMD | 平头哥 |
|---|---|---|
| 统一 | `accelerator.com/{installed,ready,count,vendor,model,product,memory,mixed,partition,device,driver-version}` | 同左 |
| 官方/生态 | `amd.com/gpu.{product-name,device-id,vram,driver-version,family,cu-count,simd-count}` + `beta.amd.com/gpu.*` + `feature.node.kubernetes.io/amd-gpu=true` | `thead.com/ppu.present=true`、`board-type=ZW-M890P`、`ppu.alibabacloud.com/{device,vendor}`、`ppu.alibabacloud.com/gpu.{installed,count,product,board,family,memory,mode,ready,driver.major,driver.minor,driver.patch}` |
| 兼容镜像 | — | `ppu.example.com/{vendor,model,memory,driver-version}` |

AMD 的 `cu-count=96`、`simd-count=192`、`family=GC_11_0_0` 来自 KFD topology
（`simd_count/simd_per_cu`、`gfx_target_version=110000`），与 `amd-smi static` 的
`NUM_COMPUTE_UNITS: 96`、`TARGET_GRAPHICS_VERSION: gfx1100` 及官方标签一致。

## 3. 官方代码/指标对比

对比对象：官方 ROCm `device-metrics-exporter:v1.5.1`、`k8s-device-plugin:1.31.0.12` +
`k8s-node-labeller`（离线镜像）、官方 ACK `gpu-prometheus-exporter-ppu`（节点 :9400 实测）、
以及仓库 `t-head-ppu-device-plugin` / `t-head-ppu-operator` 参考实现。

### 3.1 AMD

| 官方指标（v1.5.1） | 官方实测值（GPU0） | 本 Operator 对应 | 对齐方式 |
|---|---:|---|---|
| `gpu_total_vram` / `used` / `free` (MB) | 49136 / 25 / 49111 | `DCGM_FI_DEV_FB_TOTAL` / `USED` / `FREE` (MiB) + `accelerator_memory_*_bytes` | 同值（MiB） |
| `gpu_edge_temperature` / `junction` / `memory` | 28 / 36 / 32 °C | `accelerator_temperature_celsius` / `junction` / `memory` + DCGM 别名 | 同义（采样时刻不同） |
| `gpu_average_package_power` | 18 W（平均） | `accelerator_power_watts`（hwmon `power1_average`，瞬时均值） | 语义相近，非同一平滑窗口 |
| `gpu_clock{clock_type=memory}` | 96 MHz | `accelerator_memory_clock_mhz` | 同值 |
| `gpu_clock{clock_type=data}` | 25 MHz | `accelerator_gpu_clock_mhz`（hwmon sclk） | 不同时钟域（sclk vs data），不冒充等价 |
| `gpu_gfx_activity` | 0 % | `accelerator_utilization_percent`（`gpu_busy_percent`） | 同义 |
| `gpu_health` | 1 | `accelerator_device_health` | 对齐 |
| `gpu_nodes_total` | 8 | `accelerator_devices_total` / `DCGM_FI_DEV_COUNT` | 对齐 |
| `gpu_ecc_correct_total` / `uncorrect_total` 及分块族 | 18648 / 18648（W7900D GECC 未启用时的 UMC 假计数） | **不采纳** | 见 §5：会误摘除容量 |
| `gpu_clock` video/system、电压、能量、GTT、visible VRAM、XGMI、VCN 分块族 | 有 | 未输出 | sysfs 可得子集之外不扩展 |

AMD 官方 node-labeller 的标签（`amd.com/gpu.*` + beta + `feature.node.kubernetes.io/amd-gpu`）
已完整对齐；我们额外提供 `accelerator.com/*` 统一标签族。

### 3.2 平头哥 PPU

| 官方 ACK exporter（:9400 实测） | 官方值（GPU0） | 本 Operator | 对齐方式 |
|---|---:|---|---|
| `DCGM_CUSTOM_DEV_FB_TOTAL` | 147456 MiB | `DCGM_FI_DEV_FB_TOTAL` + `DCGM_CUSTOM_DEV_FB_TOTAL` | 同值 |
| `DCGM_FI_DEV_FB_USED` / `FREE` | 1 / 147455 MiB | 同名 + `accelerator_memory_used_bytes` | 同值 |
| `DCGM_FI_DEV_GPU_TEMP` / `MEMORY_TEMP` | 38 / 41 °C | 同名 + 统一名 | 同值 |
| `DCGM_FI_DEV_POWER_USAGE` | 218.22 W | 同名 + `accelerator_power_watts` | 同值（CSV 每周期重新采样） |
| `DCGM_FI_DEV_SM_CLOCK` / `MEM_CLOCK` | 1300 / 1600 MHz | 同名 + 统一名 | 同值 |
| `DCGM_FI_DEV_GPU_UTIL` | 0 % | 同名 + 统一名 | 同值 |
| `DCGM_FI_DEV_PCIE_LINK_WIDTH` | 16 | 同名 + 统一名 | 同值 |
| `DCGM_FI_DEV_ECC_DBE_VOL_TOTAL` / `RETIRED_PENDING` / `XID_ERRORS` | 0 / 0 / 0 | 同名 + 统一名（XID 在 SDK 返回 `[N/A]` 时不输出） | 同语义 |
| `DCGM_CUSTOM_ALLOCATE_MODE`、`DCGM_CUSTOM_DEV_FB_ALLOCATED` | 0（pod 映射未启用） | `accelerator_allocated_devices` / `device_allocated{namespace,pod,container}` | 用 PodResources 给出更可靠的真实分配 |
| `DCGM_FI_PROF_*`、NVLINK、ENC/DEC、`nvidia_gpu_*` | 有 | 不输出 | ppu-smi 不暴露 / NVIDIA 专属，不伪造 |

参考实现（`t-head-ppu-device-plugin/pkg/exporter`）的值得借鉴点均已吸收：字段分组回退、
扩展/健康字段、DCGM 命名、`DCGM_FI_DEV_FB_*` 计算、包级 `ppu_devices_*`（我们以统一
`accelerator_*` + 分配指标覆盖）。

## 4. 脱敏真机数据

完整样本：

- [amd-smi-w7900d-sanitized.txt](../reference/amd-smi-w7900d-sanitized.txt)（`amd-smi version/static/metric --gpu 0`）
- [ppu-smi-m890p-sanitized.txt](../reference/ppu-smi-m890p-sanitized.txt)（`ppu-smi` 汇总 + 遥测 CSV + 健康 CSV）

### 4.1 AMD `amd-smi` 节选

```text
AMDSMI Tool: 25.5.1+41065ee6 | AMDSMI Library version: 25.5.1 | ROCm version: 6.4.2 | amdgpu version: 7.2.3.31700000
GPU: 0
    ASIC:
        MARKET_NAME: AMD Radeon PRO W7900D
        VENDOR_ID: 0x1002
        DEVICE_ID: 0x744b
        ASIC_SERIAL: <redacted-serial>
        NUM_COMPUTE_UNITS: 96
        TARGET_GRAPHICS_VERSION: gfx1100
    BUS:
        BDF: 0000:03:00.0
        MAX_PCIE_WIDTH: 16
        PCIE_INTERFACE_VERSION: Gen 4
    DRIVER:
        NAME: amdgpu
        VERSION: 7.2.3.31700000
    VRAM:
        TYPE: GDDR6
        SIZE: 49136 MB
        BIT_WIDTH: 384
    TEMPERATURE:
        EDGE: 29 °C
        HOTSPOT: 36 °C
        MEM: 34 °C
    POWER:
        SOCKET_POWER: 25 W
```

### 4.2 平头哥 `ppu-smi` 节选（UUID 已脱敏为 GPU-REF-NN）

```text
PPU-SMI 1.31          Driver Version: 2.3.1-r684ce  HGGC Version: N/A
| 0  ZW-M890P | 00000000:ED:00.0 | Volatile Uncorr. ECC 0 |
|   38C       | 1MiB / 147456MiB | 0% | Default | Disabled |

uuid,name,index,minor_number,pci.bus_id,memory.total,memory.used,utilization.ppu,
temperature.ppu,power.draw,clocks.current.cu,clocks.current.memory,temperature.memory,
utilization.memory,pcie.link.width.current,pcie.link.gen.current
GPU-REF-00, ZW-M890P, 0, 1, 00000000:ED:00.0, 147456, 1, 0, 38, 218.21, 1300, 1600, 40, 0, 16, 5

# 健康查询（volatile ECC total, aggregate ECC total, retired_pending, remap_failure, xid*）
GPU-REF-00, 0, 0, No, No, [N/A], [N/A], [N/A]
```

## 5. 重新卸载/安装验证（仅 AMD + 平头哥 Operator）

只清理 `accelerator*` 资源与 `accelerator-system` 命名空间；未触碰 NVIDIA/MetaX/NFD/
monitoring 等其他组件；官方 AMD/PPU 插件保持停用状态。

```bash
# 卸载
kubectl delete servicemonitor -n accelerator-system accelerator-metrics --ignore-not-found
kubectl delete acceleratorclusterpolicy.accelerator.ugo.ai cluster --ignore-not-found
kubectl delete namespace accelerator-system --ignore-not-found
kubectl delete crd acceleratorclusterpolicies.accelerator.ugo.ai acceleratornodeprofiles.accelerator.ugo.ai --ignore-not-found
kubectl delete clusterrole accelerator-operator accelerator-agent accelerator-labeler accelerator-webhook --ignore-not-found
kubectl delete clusterrolebinding accelerator-operator accelerator-agent accelerator-labeler accelerator-webhook --ignore-not-found
kubectl delete nodefeaturerule.nfd.k8s-sigs.io accelerator-detection --ignore-not-found
# 可选：清理节点上 accelerator.com/*、amd.com/gpu.* 等标签与 topology 注解，验证从零重建

# 重新安装（镜像 v0.2，manager 关闭 webhook 或按 deploy/webhook 生成证书）
kubectl apply -f deploy/namespace.yaml
kubectl apply -f deploy/crd/ deploy/rbac/
# 创建 accelerator-system/accelerator-webhook-cert 后：
kubectl apply -f deploy/manager/deployment.yaml
kubectl apply -f deploy/samples/acceleratorclusterpolicy_amd_thead.yaml
kubectl apply -f deploy/metrics/servicemonitor.yaml
```

重装后观测（同一轮验证）：

```text
policy phase: Ready
nodeFeature/driver/runtime/devicePlugin/labeler/topology/metrics: Ready
node-amd-01   amd.com/gpu=8
node-ppu-01 alibabacloud.com/ppu=8

# labels（AMD）
accelerator.com/model=AMD_Radeon_Pro_W7900D
accelerator.com/driver-version=7.2.3.31700000
amd.com/gpu.product-name=AMD_Radeon_Pro_W7900D
amd.com/gpu.device-id=744b
amd.com/gpu.family=GC_11_0_0
amd.com/gpu.cu-count=96
amd.com/gpu.simd-count=192
amd.com/gpu.vram=48G
# labels（PPU）
ppu.alibabacloud.com/gpu.product=M890P
ppu.alibabacloud.com/gpu.family=gpgpu2
ppu.alibabacloud.com/gpu.memory=144GiB
thead.com/ppu.present=true

# 指标（Prometheus 实测）
up{job="accelerator-metrics"} = 1（2 targets）
DCGM_FI_DEV_FB_USED{vendor="theader"} = 1 MiB（8 条）
DCGM_FI_DEV_FB_USED{vendor="amd"} = 25 MiB（8 条）
accelerator_power_watts = 218.2W（PPU）/ 15~76W（AMD 空闲采样）
accelerator_temperature_celsius{device="0"} = 38（PPU）/ 29~30（AMD）
accelerator_memory_temperature_celsius{device="0"} = 41（PPU）/ 33（AMD）

# PodResources 分配（运行 1 个申请 GPU 的 Pod 时）
accelerator_allocated_devices = 1（每节点）
accelerator_device_allocated{namespace="accelerator-system",pod="alloc-amd",container="app",...} = 1
accelerator_device_allocated{namespace="accelerator-system",pod="alloc-ppu",container="app",...} = 1
allocated_num_devices{hostname="node-amd-01"} = 1
```

冒烟 Pod 再次通过：

```text
smoke-amd: /dev/kfd + /dev/dri/renderD134 -> amd-ok
smoke-ppu: /dev/alixpu /dev/alixpu_ctl /dev/alixpu_ppu4 -> ppu-ok
```

## 6. 已知边界

- AMD 温度/功耗/时钟/利用率依赖 agent 打开 render 节点唤醒 runtime-PM；同时需要
  privileged + `/dev` 访问。无法唤醒时只上报 VRAM 计数，不伪报 0。
- AMD 官方 exporter 的 UMC ECC 在 W7900D（GECC 未启用）上是递增假计数，会误触发
  unhealthy；本 Operator 不将其用于健康判定，也不输出该假计数。
- 官方 AMD 的 `gpu_clock data/video/system`、电压、能量、GTT、visible VRAM、XGMI/VCN
  分块指标，以及官方 PPU 的 `DCGM_FI_PROF_*`、NVLINK、ENC/DEC、`nvidia_gpu_*` 兼容族
  未实现（sysfs/ppu-smi 未暴露或为 NVIDIA 专属，不伪造）。
- `DCGM_FI_DEV_MEM_COPY_UTIL` 在 PPU 上当前 ppu-smi 返回 0；AMD 未暴露该字段，不输出。
- PodResources 指标需要在 DaemonSet 挂载 `/var/lib/kubelet/pod-resources`；socket 缺失时
  分配计数降级为 0，不影响设备发现与分配。
- `accelerator.com/memory` 是每卡容量（向上取整 GiB）；范围约束仍需 nodeAffinity/extender。
- `harbor.isuanova.com/hybrid-gpu` 为私有项目，匿名拉取返回 401；跨集群使用需
  imagePullSecret。本次集群运行使用集群内置 registry 的同一镜像。

## 7. 测试后状态：恢复官方 Operator（2026-12-22）

本轮验证结束后，为确认测试期间确实是 `universal-gpu-operator` v0.2 在服务，并恢复集群原状：

1. **确认测试期生效方**：官方 AMD operator deployment 为 0/0，`default-device-plugin` /
   `default-metrics-exporter` / `default-node-labeller` 与 `ppu-device-plugin` 均 desired=0；
   我们的 `accelerator-agent` 日志持续输出 `registered amd.com/gpu with kubelet` /
   `registered alibabacloud.com/ppu with kubelet`，节点容量 8/8，`AcceleratorReady=True`。
2. **卸载本 Operator**：删除 `accelerator-metrics` ServiceMonitor、`AcceleratorClusterPolicy`、
   `accelerator-system` 命名空间、`accelerator.ugo.ai` 两个 CRD、四个 `accelerator-*`
   ClusterRole/Binding、`accelerator-detection` NodeFeatureRule，并移除节点上的
   `accelerator.com/*`、`ppu.alibabacloud.com/*`、`ppu.example.com/*` 标签与 topology 注解
   （保留官方/装机器标签 `amd.com/gpu.*`、`thead.com/ppu.present`、`board-type` 等）。
   卸载后两节点容量回到 0。
3. **恢复官方插件**：`kube-amd-gpu` 控制器 scale 回 1，`default-device-plugin` /
   `default-metrics-exporter` / `default-node-labeller` 的 nodeSelector 恢复为
   `feature.node.kubernetes.io/amd-gpu: "true"`；`thead-ppu/ppu-device-plugin` 的
   nodeAffinity 恢复为 `pci-1ded.present` / `thead.com/ppu.present`。
4. **恢复后验证**：
   - 官方 Pod 全部 Running：AMD controller + 三个 DaemonSet、PPU device plugin + exporter；
   - 官方日志：AMD `Found 8 AMDGPUs / Reporting 8 devices as gpu`；PPU
     `device plugin started and registered to kubelet`；
   - 节点容量恢复 `amd.com/gpu=8`、`alibabacloud.com/ppu=8`；
   - 官方插件申请测试 Pod 均 Completed：AMD 看到 `/dev/kfd` + `/dev/dri/renderD128`，
     平头哥看到 `/dev/alixpu` + `/dev/alixpu_ctl`；
   - `accelerator-system` 命名空间、统一 CRD 与 `accelerator.com/*` 节点标签均已移除。
