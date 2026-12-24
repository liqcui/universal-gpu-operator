# cluster-c 实机验证：沐曦 MetaX C550（2026-12-23）

> 环境：cluster-c（Kubernetes v1.35.8，containerd 2.3.5，Ubuntu 24.04，内核 6.8.0-139-generic）
> 节点（脱敏命名）：`node-metax-01`（8×MetaX C550 / MXC550，64 GiB HBM2e）
> 驱动/软件：`metax` 模块 3.100.2，`mx-smi` 3.100.2，MACA 3.10.2.6，BIOS 1.38.5.0
> 版本：`v0.3`（cluster-c 实测 `v0.3-metax-rc2`，代码与最终 `v0.3` 相同）
> 目标：验证 universal-gpu-operator 对沐曦 GPU 的支持；以官方 MetaX GPU Operator
> （metax-operator 0.15.3 + mx-exporter）为参照，补齐 PCI 匹配、设备枚举、标签、指标、
> 分配与验证链路。

> 脱敏说明：本文与 `docs/reference/mx-smi-mxc550-sanitized.txt` 中的真机样本已移除
> 真实 IP、主机名、用户名、密码与序列号；GPU UUID 统一替换为 `GPU-REF-00..07`。
> PCI BDF、PCI vendor/device ID、产品型号、驱动版本与指标数值是硬件事实，予以保留。

## 1. 结论

**通过。** MetaX 节点已加入 cluster-c（`cluster.conf` 中 worker `<metaX-worker-IP>`，官方
`metax-operator` 已就绪）。验证期间曾暂停官方 `metax-gpu-device`/`metax-gpu-label`
（desired=0，不提供 `metax-tech.com/gpu` 容量，也不写标签），只保留官方
`metax-container-runtime`/`metax-maca` 作为节点 MACA 运行时的前置组件，由
universal-gpu-operator v0.3 提供资源/标签/指标/Profile，并完成了两轮测试（首次安装
与保留新 Operator 的复测）；**测试结束后按用户要求恢复官方 GPU Operator**（见 §7），
集群当前由官方 MetaX 插件提供资源与标签，universal-gpu-operator 资源已卸载。

| 检查项 | 结果 |
|---|---|
| 生效方 | **universal-gpu-operator v0.3**：agent 日志 `registered metax-tech.com/gpu with kubelet`；kubelet 检查点 DeviceID 为 `metax:GPU-...`（新 Operator 格式）；官方 `metax-gpu-device`/`metax-gpu-label` desired=0、无 Pod |
| PCI 识别 | `9999:4000`，class `0380`，8 张卡；NFD 生成 `metax-accelerator` NodeFeatureRule → `accelerator.com/device=true`、`vendor=metax` |
| 资源名 / 容量 | `metax-tech.com/gpu` = 8（capacity/allocatable 均为 8） |
| 驱动校验 | `metax` 模块 + 版本 `3.100.2`（`/sys/module/metax/version`）；`minVersions.metax: 3.100.0` 通过 |
| 设备节点 | `/dev/mxcd` + `/dev/dri/cardN` + `/dev/dri/renderDN`，按 PCI BDF 从 sysfs `drm` 映射（BMC `card0` 被排除；GPU0=card1/renderD128 … GPU7=card8/renderD135） |
| 统一标签 | `accelerator.com/{vendor=metax,installed=true,ready=true,count=8,model=MXC550,product=MXC550,memory=64GB,mixed=false,partition=none,driver-version=3.100.2}` |
| 官方兼容标签 | `metax-tech.com/gpu.{installed=true,product=MXC550,memory=64GB,family=MXC,driver.major=3,driver.minor=100,driver.patch=2}`，由新 Operator 的 labeler 写入并在节点上保留（验证前已删除这些标签、官方 labeler 已暂停，安装后由新 labeler 重新写入）；`maca.ready`/`runtime.ready` 为保留的运行时前置标签 |
| Profile | 8 devices：UUID 为 `mx-smi -L` 的 `GPU-REF-00..07`，BDF 正确，NUMA 为 0/0/2/2/4/4/6/6，memoryMiB=65536，model=MXC550，Health=Healthy，warnings=[] |
| 拓扑注解 | `accelerator.com/topology` 按 NUMA 分组（每节点 2 卡），与 `mx-smi topo -m` 的 Node Affinity 0/2/4/6 一致 |
| 指标 | `accelerator_*` 8/8 设备：显存 total/used、利用率、hotspot 温度、板卡功耗、XCORE/MC 时钟、PCIe 宽度/代际、ECC；DCGM 兼容别名 + FB MiB 派生 + `gpu`/`UUID`/`modelName`/`hostname` 标签 |
| PodResources 分配 | 分配 Pod 运行时 `accelerator_allocated_devices=1`、`accelerator_device_allocated{namespace,pod,container,...}=1`、`allocated_num_devices=1`，精确映射到 Pod/namespace/container |
| 冒烟 Pod | `/dev/mxcd`、`/dev/dri/card2`、`/dev/dri/renderD129` 可见，`MACA_PATH=/opt/maca`，输出 `metax-ok` |
| Validator Job | 申请 `metax-tech.com/gpu: 1` 的 Job Completed，日志看到 `/dev/mxcd`，组件状态 `Ready / ValidationSucceeded` |
| Node Condition / Policy | `AcceleratorReady=True`；Policy `phase: Ready`（7 Ready / 1 Ignored） |

## 2. 真机暴露并修复的问题

### 2.1 PCI ID 已核实：`9999:4000`，class `0380`

上一版适配器把 `0x9999` 当占位值并刻意不产出 NodeFeatureRule。真机 `lspci -nn -d ::03xx`
输出 `Display controller [0380]: Device [9999:4000]`，确认 `9999` 就是沐曦 vendor ID，
class 为 `0380`（display controller）。现在 `Match` 与 `PCIMatch` 正式启用
`9999` + `03` 前缀，NFD 规则 `metax-accelerator` 正常命中已有
`feature.node.kubernetes.io/pci-0380_9999.present=true` 的节点；同时仍拒绝
`10de/1002/19e5/1ded/8086` 与非 class-03 设备。

### 2.2 DRM 节点必须按 BDF 映射，不能按索引猜

与 AMD 节点相同，`card0` 是 ASPEED BMC（`1a03:2000`），8 张 MetaX 卡是 `card1..card8`，
`renderD128..renderD135`。旧骨架用 `renderD(128+i)` 猜测；现在通过
`/sys/bus/pci/devices/<bdf>/drm` 精确映射出 `cardN` 与 `renderDN`，并且设备节点集合包含
共享 `/dev/mxcd`、`cardN`、`renderDN`（与官方设备插件注入到 Pod 的三个节点一致）。
缺少 DRM 映射的卡报 `Unknown`，不参与分配；缺少 `/dev/mxcd` 时整机 `ErrNotReady`。

### 2.3 `mx-smi -j` 在 3.100.2 上返回退出码 26，但 stdout 是完整 JSON

这是本轮最隐蔽的问题：宿主机/容器内执行 `/opt/mxdriver/bin/mx-smi -j` 输出完整 JSON
（banner 之后），但进程退出码为 **26**。旧实现用 `cmd.Output()` 后在 `err != nil` 时丢弃
stdout，结果利用率、板卡功耗、ECC 三个指标全部消失（温度/时钟因 sysfs 回退仍在）。
修复为解析 stdout 且不 gate 在退出码（`-L` 仍兼容正常/非零情况），并在 fixture 中让假
`mx-smi -j` 同样以 26 退出以锁定回归。

### 2.4 非 privileged 容器读不到 `smi/` sysfs 与设备查询

未加 `privileged: true` 时，agent 容器内 `mx-smi -L` 全部显示
`Not Available(MetaX Sysfs File Unaccessible)`，`cat /sys/.../smi/showcardname` 返回
`Operation not permitted`，`mx-smi -j` 只有 banner。即使 `/dev`、`/sys` hostPath 已挂载，
设备 cgroup/驱动权限仍会拒绝。因此 MetaX 策略样例把 `devicePlugin`/`labeler` 设为
`privileged: true`（与平头哥 ppu-smi 相同），文档说明「纯分配不需要、遥测/标签需要」。
分配路径在非 privileged 下仍可用；`mem_vram_total/used` 可直接读取作为降级。

### 2.5 `mx-smi` 宿主机路径是 `/opt/mxdriver/bin/mx-smi`

宿主机 `/usr/bin/mx-smi` 是指向 `/opt/mxdriver/bin/mx-smi` 的符号链接；agent 镜像挂载
`/usr/local/bin` 的 hostPath 拿不到它（`/usr/bin` 不被宿主覆盖）。控制器为 agent 与
labeler 增加 hostPath `/opt/mxdriver`（`Create: true`，非 MetaX 节点为空目录无害），
适配器按「调用方 hint → 同目录 → 候选路径」解析 `mx-smi`，二进制不烘焙进镜像。

### 2.6 设备信息与单位

- UUID/型号：只有 `mx-smi -L` 给出 `GPU-<uuid>` 与 `MXC550`（`mx-smi -j` 按 BDF 索引，
  无 UUID）。不可用时回退 BDF 与 sysfs `smi/showcardname`，并为每个设备注入官方设备插件
  相同的 `MACA_PATH=/opt/maca`、`MACA_CLANG_PATH=/opt/maca/mxgpu_llvm/bin`。
- 显存：`mem_vram_total`/`mem_vram_used` 的值带 `kB` 单位（`67108864 kB` = 65536 MiB =
  64 GiB；`60880764 kB` = 59453 MiB），驱动还暴露 `xtt` 内存但不并入显存口径。
- 温度：`smi/showtemp` 的 `hotspot` 是 0.01 °C 单位（`4525` → 45.25 °C），与 `mx-smi -j`
  的 `"hotspot": "45.250"` 一致；`accel/` 指标按整数摄氏度上报（`math.Round`）。
- PCIe：`pcicurrentlinkspeed` 为 `32 GT/s`，映射 Gen5；`pcicurrentlinkwidth` 为 16。
- 功耗：`board_power.power` 的 Way0（约 121.3 W）求和作为 `accelerator_power_watts`，
  与官方 `mx_board_power`（mW）语义一致；`smi/showpower` 的 soc/core/hbm 分量不冒充板卡功耗。
- 健康：`unavailable_reason` 非空或 uncorrected ECC > 0 标记 `Unhealthy` 并从可分配集合剔除；
  硬件状态正常为 `Healthy`。

### 2.7 Validator 脚本与 CRD/样例

validator 脚本的厂商设备节点列表补上 `/dev/mxcd`，使 validator Job 在 MetaX 节点可完成；
新增 `deploy/samples/acceleratorclusterpolicy_metax.yaml` 与
`deploy/samples/smoke-test-metax.yaml`。

## 3. 官方 MetaX GPU Operator 对比

对照对象：官方 `metax-operator 0.15.3`（namespace `metax-operator`：`metax-gpu-label`、
`metax-gpu-device`、`metax-container-runtime`、`metax-maca`）、官方节点标签/拓扑注解、
以及节点上官方 `mx-exporter` 服务（:18000）实测值。验证期间保留
`metax-container-runtime`/`metax-maca`/`metax-gpu-label` 运行，仅暂停
`metax-gpu-device` 避免两个插件同时注册 `metax-tech.com/gpu`。

### 3.1 标签

| 标签 | 官方 | 本 Operator |
|---|---|---|
| GPU 事实 | `metax-tech.com/gpu.{installed,product,memory,family,driver.major,driver.minor,driver.patch}` | 同名同值（`installed=true`、`product=MXC550`、`memory=64GB`、`family=MXC`、`3/100/2`）；最终状态下由本 Operator 的 labeler 唯一写入 |
| 运行时配置 | `metax-tech.com/gpu.sriov=forbidden`、`maca.ready=true`、`runtime.ready=true` | `maca.ready`/`runtime.ready` 作为官方 `metax-maca`/`metax-container-runtime` 的 nodeSelector 前置标签保留；`sriov` 不再保留/不代写（官方设备插件已暂停，本 Operator 不声称该能力） |
| 统一标签 | — | `accelerator.com/*` 全键恒返（vendor/model/product/memory/count/installed/ready/mixed/partition/driver-version/device） |
| NFD | `feature.node.kubernetes.io/pci-0380_9999.present=true` | 生成 `metax-accelerator` NodeFeatureRule（`9999` + `0300/0302/0380`），由此标签链驱动 agent 调度 |

### 3.2 设备插件与分配

官方 `metax-gpu-device` 为申请 1 张卡的 Pod 注入：

```text
/dev/mxcd
/dev/dri/card1
/dev/dri/renderD128
MACA_PATH=/opt/maca
MACA_CLANG_PATH=/opt/maca/mxgpu_llvm/bin
```

本 Operator 的冒烟 Pod 通过 `metax-tech.com/gpu: 1` 获得：

```text
/dev/mxcd
/dev/dri/card2
/dev/dri/renderD129
MACA_PATH=/opt/maca
MACA_CLANG_PATH=/opt/maca/mxgpu_llvm/bin
```

device plugin 注册的 DeviceID 为 `metax:GPU-...`，与 kubelet 设备检查点一致；
PodResources API 能精确反查 `accelerator-system/alloc-metax2/app`。

### 3.3 指标（GPU 0 实测对比）

官方 `mx-exporter` 的 `mx_*` 指标在节点 :18000 暴露；本 Operator 用统一的
`accelerator_*` + DCGM 兼容别名覆盖核心信号：

| 官方 mx-exporter（GPU0） | 官方实测 | 本 Operator | 对齐方式 |
|---|---:|---|---|
| `mx_memory_total{type="vram"}` (KB) | 6.7108864e+07 | `accelerator_memory_total_bytes` = 68719476736；`DCGM_FI_DEV_FB_TOTAL` = 65536 MiB | 同一容量（65536 MiB，标签 `memory=64GB`） |
| `mx_memory_used{type="vram"}` (KB) | 6.0880764e+07 | `accelerator_memory_used_bytes` = 62340988928；`DCGM_FI_DEV_FB_USED` = 59453 MiB；`FB_FREE` = 6083 MiB | 同值（KB→MiB 取整与官方 summary 59453/65536 一致） |
| `mx_gpu_usage` | 0.0 | `accelerator_utilization_percent` = 0；`DCGM_FI_DEV_GPU_UTIL` | 同值 |
| `mx_chip_hotspot_temp` | 45.25 °C | `accelerator_temperature_celsius` = 45；`DCGM_FI_DEV_GPU_TEMP` | 同一传感器（本 Operator 整数摄氏度，采样时刻可差 ±0.5 °C） |
| `mx_board_power` (mW) | 121276 ~ 121362 mW | `accelerator_power_watts` ≈ 121.3 W；`DCGM_FI_DEV_POWER_USAGE` | 同语义（W），采样时刻略有差异 |
| `mx_gpu_clock` | 1371 MHz | `accelerator_gpu_clock_mhz` = 1371；`DCGM_FI_DEV_SM_CLOCK` | 同值（XCORE） |
| `mx_mem_clock` | 1800 MHz | `accelerator_memory_clock_mhz` = 1800；`DCGM_FI_DEV_MEM_CLOCK` | 同值（MC） |
| `mx_pcie_speed` / `mx_pcie_width` | 32 GT/s / 16 | `accelerator_pcie_link_gen` = 5 / `accelerator_pcie_link_width` = 16；`DCGM_FI_DEV_PCIE_LINK_GEN/WIDTH` | 32 GT/s → Gen5，宽度同值 |
| `mx_gpu_state{unavailable_reason=""}` | 1 | `accelerator_device_health` = 1（Healthy）；`unavailable_reason` 非空转 Unhealthy | 同语义 |
| `mx_ecc_error_count{type=*}` | 全 0 | `accelerator_ecc_uncorrected_total` = 0；`DCGM_FI_DEV_ECC_DBE_VOL_TOTAL` | sum 语义；仅 uncorrected 计健康 |
| `mx_memory_total/used{type="xtt"}`、`mx_reserved_memory`、`mx_energy_consumption_total`、`mx_dram_active`、`mx_mma_usage`、`mx_vpue/vpud_*`、`mxlk_*`、`mx_topo_info`、`mx_sgpu_*` | 有 | 未输出 | 边界见 §5；不伪造 |
| `DCGM_FI_DEV_COUNT`、`num_devices`、`allocated_num_devices`、PodResources 分配指标 | 官方另用 pod 映射组件 | `DCGM_FI_DEV_COUNT{hostname}=8`、`num_devices=8`、`allocated_num_devices=1`、`accelerator_allocated_devices/free_devices`、按 Pod 标注的 `accelerator_device_allocated` | 用 kubelet PodResources 精确映射，不依赖 Pod limits 估算 |

Prometheus 通过 ServiceMonitor 抓取 `accelerator-metrics`：`up{job="accelerator-metrics"}=1`，
`DCGM_FI_DEV_FB_USED{vendor="metax",device="0"}=59453` 可查询；目标标签补
`gpu/UUID/modelName/hostname`。

### 3.4 拓扑

官方节点注解 `metax-tech.com/gpu.topology.{zones,scores,losses}` 与 `mx-smi topo -m`
描述 MetaXLink 全连接与 NUMA 亲和（GPU0/1→NUMA0、2/3→NUMA2、4/5→NUMA4、6/7→NUMA6）；
本 Operator 的 `accelerator.com/topology` 注解按 NUMA 分组得到同样的 4 组、每组 2 卡，
且 Profile 每卡 NUMA 与 sysfs `numa_node` 一致。互连质量评分（MetaXLink）不在通用拓扑层
重复实现，官方注解在节点上保持可用。

## 4. 新 Operator 生效状态与复测数据（测试后已恢复官方，见 §7）

第一次验证结束后曾恢复官方插件原状；随后按用户要求重新安装 **universal-gpu-operator
v0.3** 并保持其生效，确认提供 `metax-tech.com/gpu` 容量与节点标签的是新 Operator
而不是官方 GPU Operator（该状态在测试结束时再次切换回官方，证据与数据保留如下）：

1. **官方侧**：
   - 暂停 `metax-gpu-device` 与 `metax-gpu-label`：DaemonSet 没有 scale 子资源，给
     `spec.template.spec.nodeSelector` 加上不存在的 `universal-gpu-operator.local/pause=true`，
     两者 desired/current/ready 均为 0，官方 Pod 不存在（无任何官方 Pod 注册
     `metax-tech.com/gpu` 或生成标签）；
   - 保留 `metax-container-runtime`（1/1 Running）与 `metax-maca`（1/1 Running），
     因为节点容器运行时与 `/opt/maca` 用户态依赖它们；`metax-operator` 控制器 Pod 保留但不管理
     devicePlugin/label；
   - 暂停官方 labeler 后其 Finalizer 清除了 `metax-tech.com/gpu.*`；随后删除节点上
     `product/memory/family/driver.*` 标签，用新 Operator 做一次全新安装，新 labeler 在官方
     labeler 保持 desired=0 的情况下重新写入这些标签，证明标签来源是新 Operator；
   - 节点保留 `metax-tech.com/maca.ready=true` 与 `metax-tech.com/runtime.ready=true`
     （`metax-maca`/`metax-container-runtime` 的 nodeSelector 前置）；
   - 官方设备插件暂停前 kubelet 检查点 `RegisteredDevices[metax-tech.com/gpu]` 是裸 UUID
     （`GPU-...`）；新 Operator 注册后变为 `metax:GPU-...`（本工程 DeviceID 格式），
     从 kubelet 视角直接证明生效方已切换。
2. **新 Operator 侧（最终保留状态）**：
   - 全新安装 `accelerator-system` 命名空间、两个 CRD、RBAC、manager（2/2）、
     `accelerator-agent`（1/1，c550）、`accelerator-node-labeler`（5/5）、metrics Service、
     ServiceMonitor、webhook；Policy `phase=Ready`（nodeFeature/driver/runtime/
     devicePlugin/labeler/topology/metrics 全部 Ready，validator=Ignored）；
   - 镜像使用新构建的 `v0.3`（已推送到 `harbor.isuanova.com/hybrid-gpu/*:v0.3`，cluster-c
     使用同 digest 的内置 registry 镜像 `registry.cubestack.io:5000/suanova/*:v0.3`）。

### 4.1 最终节点标签（保留）

```text
accelerator.com/count=8
accelerator.com/device=true
accelerator.com/driver-version=3.100.2
accelerator.com/installed=true
accelerator.com/memory=64GB
accelerator.com/mixed=false
accelerator.com/model=MXC550
accelerator.com/partition=none
accelerator.com/product=MXC550
accelerator.com/ready=true
accelerator.com/vendor=metax
metax-tech.com/gpu.driver.major=3
metax-tech.com/gpu.driver.minor=100
metax-tech.com/gpu.driver.patch=2
metax-tech.com/gpu.family=MXC
metax-tech.com/gpu.installed=true
metax-tech.com/gpu.memory=64GB
metax-tech.com/gpu.product=MXC550
metax-tech.com/maca.ready=true
metax-tech.com/runtime.ready=true
```

### 4.2 最终复测结果

| 项目 | 实测结果 |
|---|---|
| 容量 | `metax-tech.com/gpu` capacity=8 / allocatable=8；agent 日志 `endpoint metax-tech.com/gpu now advertises 8 device(s)`、`registered metax-tech.com/gpu with kubelet` |
| Profile | `devices=8, vendors[0].id=metax, ready=true, driver.version=3.100.2, warnings=[]`；8 卡 UUID/BDF/NUMA 与 `mx-smi -L`、sysfs `numa_node` 一致 |
| Node Condition | `AcceleratorReady=True / Ready` |
| 指标（GPU0，最终周期） | `accelerator_memory_total_bytes=6.8719476736e+10`（65536 MiB）、`memory_used_bytes=6.2340988928e+10`（59453 MiB）、`utilization_percent=0`、`temperature_celsius=46`、`power_watts=121.434`、`gpu_clock_mhz=1371`、`memory_clock_mhz=1800`、`pcie_link_width=16`、`pcie_link_gen=5`、`ecc_uncorrected_total=0`；每类各 8/8 设备 |
| Prometheus | `up{job="accelerator-metrics",instance="<node-IP>:9403"}=1`；`DCGM_FI_DEV_FB_USED{vendor="metax"}` 返回 8 条序列（device 0 = 59453） |
| 冒烟 Pod | 申请 `metax-tech.com/gpu:1`，输出 `/dev/dri/card4`、`/dev/dri/renderD131`、`/dev/mxcd`，`MACA_PATH=/opt/maca` 校验通过，`metax-ok` |
| 分配 Pod / PodResources | `alloc-metax` Running 时 `accelerator_allocated_devices=2`（含完成的 smoke Pod）、`accelerator_device_allocated{namespace="accelerator-system",pod="alloc-metax",container="app",device="4"}=1`、`allocated_num_devices=2`；清理测试 Pod 后回到 `allocated_devices=0`、`free_devices=8` |
| Validator Job | 镜像使用 cluster-c 内置 `busybox:1.36` 时 Job Complete，Policy `validator=Ready / ValidationSucceeded`，日志可见 `/dev/mxcd`；验证后已清理 Job 并保持 validator=Ignored |
| 测试 Pod 清理 | `smoke-metax`/`alloc-metax`/validator Job 已删除；Policy、controller、agent、labeler、ServiceMonitor、节点标签均保留 |

### 4.3 如需恢复官方插件

```bash
# 恢复官方 device plugin / labeler 的 nodeSelector（移除暂停键）
kubectl -n metax-operator patch ds metax-gpu-device --type=json \
  -p '[{"op":"remove","path":"/spec/template/spec/nodeSelector/universal-gpu-operator.local~1pause"}]'
kubectl -n metax-operator patch ds metax-gpu-label --type=json \
  -p '[{"op":"remove","path":"/spec/template/spec/nodeSelector/universal-gpu-operator.local~1pause"}]'
# 并卸载 accelerator-system 资源（见 §6）
```

## 7. 测试后状态：恢复官方 MetaX GPU Operator（2026-12-23）

按用户要求已将集群恢复为官方 GPU Operator 生效，并清理本 Operator 的全部资源：

1. **卸载 universal-gpu-operator**：删除 ServiceMonitor `accelerator-metrics`、
   `AcceleratorClusterPolicy cluster`、`accelerator-system` 命名空间、两个
   `accelerator.ugo.ai` CRD、四个 `accelerator-*` ClusterRole/ClusterRoleBinding、
   `accelerator-detection` NodeFeatureRule 与 `accelerator-pod-rewrite`
   MutatingWebhookConfiguration；移除全部 5 个节点上的 `accelerator.com/*` 标签与
   `accelerator.com/topology` 注解（每节点残留 0 个）。
2. **恢复官方插件**：移除 `metax-gpu-device` 与 `metax-gpu-label` 上的
   `universal-gpu-operator.local/pause` nodeSelector 暂停键；恢复后：
   - `metax-gpu-device` 1/1、`metax-gpu-label` 5/5、`metax-container-runtime` 1/1、
     `metax-maca` 1/1 全部 Running，`metax-operator` 控制器保持正常；
   - 节点 `metax-tech.com/gpu` capacity/allocatable 恢复 8/8；
   - kubelet 检查点 `RegisteredDevices[metax-tech.com/gpu]` 恢复为官方格式的裸 UUID
     （`GPU-...`），证明资源已由官方设备插件提供；
   - 官方标签恢复完整：`metax-tech.com/gpu.{installed=true,product=MXC550,memory=64GB,
     family=MXC,driver.major=3,driver.minor=100,driver.patch=2,sriov=forbidden}`、
     `metax-tech.com/maca.ready=true`、`metax-tech.com/runtime.ready=true`；
   - 官方插件申请测试 Pod（`metax-tech.com/gpu: 1`）成功注入
     `/dev/mxcd`、`/dev/dri/card1`、`/dev/dri/renderD128`、`MACA_PATH=/opt/maca`，
     输出 `official-restore-ok`（测试后已删除 Pod）；
   - 验证后节点上 `accelerator.com/*` 标签数为 0，`accelerator-system`/CRD/
     NodeFeatureRule/Webhook 均不存在，T-Head/NVIDIA/NFD/monitoring/Ceph 等组件未触碰，
     worker02 的 `alibabacloud.com/ppu` 仍为 8。
3. **保留的历史证据**：§1–§6 中关于 universal-gpu-operator 的资源、标签、Profile、指标、
   分配、冒烟与 validator 测试结果以及脱敏真机样本仍然有效，仅表示测试期间新 Operator
   生效时的实测数据；当前集群生效方已切回官方 MetaX GPU Operator。

## 5. 已知边界

- **指标命名**：本 Operator 对外是 `accelerator_*` + DCGM 兼容别名，不暴露官方 `mx_*`
  （`mx_memory_total{type=vram|xtt}` 等）命名；单位换算（KB→MiB/bytes、mW→W、GT/s→gen）
  已在统一层完成。需要 mx_* 看板可在 Prometheus 查询侧做映射，后续如需内置别名可扩展
  `pkg/metrics`。
- **温度精度**：`Usage` 结构体温度字段为整数（沿用 AMD/平头哥），官方
  `mx_chip_hotspot_temp` 为浮点（45.25）；实现取整，采样时刻也导致 ±0.5 °C 差异。
- **未暴露字段**：该 C550 上 `mx_chip_hbm_temp` 本来为空（无显存温度），本 Operator 不输出
  `accelerator_memory_temperature_celsius`；XID/retired pages、xtt 内存、reserved memory、
  energy、DRAM active/MMA/VPUE/VPUD、MetaXLink 流量/错误、sGPU 指标未采集。
- **sGPU/SR-IOV/vfio-gpu**：官方支持 sGPU 切分与 vfio-gpu，本 Operator 明确
  `Capabilities.Slicing=false`，只做整卡 `metax-tech.com/gpu`；不伪造分区能力。
- **privileged**：MetaX 驱动的 `smi/` sysfs 与 `mx-smi` 查询在非 privileged 容器中
  返回 EPERM/不可访问；要指标和 `metax-tech.com/gpu.*` 标签必须在策略里开启
  `components.devicePlugin.privileged=true` 与 `components.labeler.privileged=true`。
  纯分配路径不需要 privileged；`mem_vram_total/used` 可降级读取。
- **运行时/MACA**：`/opt/maca` 注入与 containerd `metax` runtime 由节点预装或官方
  `metax-container-runtime`/`metax-maca` 提供；本 Operator 校验 `metax` 驱动并注入
  `MACA_PATH`/`MACA_CLANG_PATH`/设备节点，不安装/修改 containerd 配置（符合 ADR-0005）。
- **镜像**：`harbor.isuanova.com/hybrid-gpu` 为私有项目（匿名拉取 401）；本轮镜像已推送到
  Harbor（`v0.3-metax-rc1/rc2`，最终 `v0.3`）并同步到 cluster-c 内置 registry
  `registry.cubestack.io:5000/suanova/*` 供节点拉取。
- 节点上已有宿主 sglang 进程占用每卡约 58 GiB（`mx_memory_used ≈ 59453 MiB`）；冒烟/
  validator/分配 Pod 只做轻量验证，未干扰该进程。

## 6. 复现命令（验证时使用的命令）

```bash
# 1) 暂停官方设备插件与标签生成器（DaemonSet 无 scale 子资源，用不匹配 nodeSelector）；
#    保留 metax-container-runtime / metax-maca
kubectl -n metax-operator patch ds metax-gpu-device --type=merge \
  -p '{"spec":{"template":{"spec":{"nodeSelector":{"universal-gpu-operator.local/pause":"true"}}}}}'
kubectl -n metax-operator patch ds metax-gpu-label --type=merge \
  -p '{"spec":{"template":{"spec":{"nodeSelector":{"universal-gpu-operator.local/pause":"true"}}}}}'

# 2) 安装本 Operator（v0.3 镜像；cluster-c 同步到内置 registry）
kubectl apply -f deploy/namespace.yaml
kubectl apply -f deploy/crd/ deploy/rbac/
OUT=/tmp/ugo-certs NAMESPACE=accelerator-system ./deploy/webhook/gen-certs.sh
kubectl apply -f deploy/webhook/webhook.yaml
# 用生成的 tls.crt 更新 accelerator-pod-rewrite 的 caBundle 后：
kubectl apply -f deploy/manager/deployment.yaml
kubectl apply -f deploy/samples/acceleratorclusterpolicy_metax.yaml
kubectl apply -f deploy/metrics/servicemonitor.yaml
# cluster-c 上如需 validator，可把 spec.images.validator 指向集群内置 busybox:1.36

# 3) 验证（最终保留 Operator 运行与节点标签，不恢复官方插件）
kubectl get acceleratorclusterpolicy cluster
kubectl get acceleratornodeprofile <node> -o yaml
kubectl get node <node> --show-labels
kubectl get --raw "/api/v1/namespaces/accelerator-system/services/accelerator-metrics:9403/proxy/metrics"
kubectl apply -f deploy/samples/smoke-test-metax.yaml
kubectl -n accelerator-system logs smoke-metax
```
