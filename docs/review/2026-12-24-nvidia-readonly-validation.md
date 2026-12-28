# NVIDIA 只读实机验证与对齐（2026-12-24）

> 环境：`nvidia-node-01`（Kubernetes v1.35.8，containerd 2.3.5，Ubuntu 24.04，内核 6.8.0-151）
> 硬件：NVIDIA GeForce RTX 5070 Ti（Blackwell，16303 MiB，PCI `0000:01:00.0`，class `0300`）
> 软件：NVIDIA driver 595.91.07，CUDA 13.2；官方 GPU Operator chart v26.7.2
> （GFD / `nvidia.com/gpu` device plugin / DCGM Exporter 4.8.4 均在运行）
> 版本：`v0.4`（本地构建；本轮未推送镜像）
> 约束：**只读**。官方 GPU Operator 原样保留，没有部署 universal-gpu-operator，
> 没有替换/暂停任何官方 DaemonSet，没有写入节点标签、容量或 CRD。

> 脱敏说明：GPU UUID 统一记为 `GPU-REF-00`；日志/指标中的真实 UUID、主机名与
> 用户名不进入本报告。PCI BDF、vendor/device ID、产品型号、驱动/CUDA 版本、标签键值和
> 指标数值是硬件事实，予以保留。

## 1. 结论

**通过（只读链路）。** 用本仓库代码构建的只读 probe 直接在 GPU 节点主机上运行，
真实读取 `/proc/driver/nvidia`、`/sys`、`/dev`、`/run/nvidia/driver`（`nvidia-smi` +
`libnvidia-ml`）与 `/var/run/cdi`，确认自研 NVIDIA 适配器的**发现、GFD 标签、指标、
CDI 分配描述**与官方 GPU Operator/GFD/DCGM 的数值一致。

本轮修复前，自研 NVIDIA 适配器只有 procfs + `/dev/nvidia<index>` 的骨架：
不采集指标、不写官方兼容标签、显存标签为空、设备节点按枚举序号猜、runtime 只看
`/usr/bin`，在官方 GPU Operator 的“驱动/工具链在容器里”的部署形态下会被判为
`RuntimeNotReady` 或拿到空指标。本轮已全部补齐，`make verify` 通过（18 个测试包、
135 个测试函数）。

| 检查项 | 结果 |
|---|---|
| PCI 识别 | `10de:2c05`，class `0300`；`0000:02:00.0` 的 `10de:22e9`（class `0403`，HDMI audio）**未被**误认成 GPU |
| 驱动校验 | `nvidia` + `nvidia_uvm` 模块均加载，版本 `595.91.07`，`Ready=true` |
| 发现 | `/proc/driver/nvidia/gpus/0000:01:00.0/information` → `GPU UUID=GPU-REF-00`、`Device Minor=0`；设备节点 `/dev/nvidia0`、`/dev/nvidiactl`、`/dev/nvidia-uvm`、`/dev/nvidia-uvm-tools` |
| 显存 / 型号 | `memory.total=16303 MiB`，`NVIDIA GeForce RTX 5070 Ti` |
| 统一标签 | `accelerator.com/{vendor=nvidia,installed=true,ready=true,count=1,model=NVIDIA_GeForce_RTX_5070_Ti,product=NVIDIA_GeForce_RTX_5070_Ti,memory=16GB,mixed=false,partition=none,driver-version=595.91.07}` |
| 官方兼容标签 | `nvidia.com/gpu.{present=true,count=1,product=NVIDIA-GeForce-RTX-5070-Ti,memory=16303,family=blackwell,compute.major=12,compute.minor=0,mode=graphics,replicas=1,sharing-strategy=none}`、`nvidia.com/mig.capable=false`、`nvidia.com/vgpu.present=false`、`nvidia.com/cuda.driver-version.{full,major,minor,revision}`、`nvidia.com/cuda.driver.{major,minor,rev}`、`nvidia.com/cuda.runtime-version.{full,major,minor}`、`nvidia.com/cuda.runtime.{major,minor}`、`nvidia.com/gpu.machine=Standard-PC-Q35-ICH9-2009`；除官方组件自身状态键（`gpu.deploy.*`/`gfd.timestamp`/`gpu-driver-upgrade-state`）与 `mig.strategy`（MIG manager 配置值，本 Operator 不代写）外，与官方 GFD 在节点上的数值一致 |
| 指标 | `accelerator_memory_{total,used}_bytes`、`accelerator_utilization_percent`、`accelerator_temperature_celsius`、`accelerator_memory_copy_utilization_percent`、`accelerator_pcie_link_{width,gen}`、`accelerator_gpu_clock_mhz`、`accelerator_memory_clock_mhz`、`accelerator_power_watts`，共 10 类；每条样本带 `pci_bus_id`（8 位 domain）与 `DCGM_FI_DRIVER_VERSION` 标签，DCGM 别名据此对齐；设备被分配时别名带 `pod`/`namespace`/`container`；`temperature.memory`/ECC/retired/XID 在本卡返回 `N/A`，按“未测量”省略而不是写 0 |
| CDI | `/var/run/cdi/k8s.device-plugin.nvidia.com-gpu.json` → 合格名 `k8s.device-plugin.nvidia.com/gpu=GPU-REF-00` |
| 分配描述 | CDI 存在时只返回 `CDIDevices`；否则回退 `DevNodes` + `NVIDIA_VISIBLE_DEVICES=GPU-REF-00`（UUID，不再是索引） |
| Runtime | CDI spec 优先（`version=configured`）；仅有 toolkit 二进制时 `Ready=true`，但 message 明确提示未验证 containerd runtime handler |
| MIG | 本卡 `mig.mode.current=[N/A]`，`mig.capable=false`；capable 与 active 分开建模 |

> 注：main 分支后续提交 `69889e9` 已移除对 `nvidia.com/mig.strategy` 的写入（它是
> MIG manager 的配置值，不是硬件事实）；上表已按当前 main 的标签集合更新。

## 2. 官方参照物（部署中的真实行为）

本轮无法稳定地从 GitHub 拉取完整官方源码（网络多次超时）；验证以节点上**正在运行的
官方组件**为准，这比源码更直接：

1. **GFD 标签**：`kubectl get node -o json` 取到官方写入的全部 `nvidia.com/*` 键值，
   作为标签对齐的 ground truth（见上表）。
2. **设备插件**：DaemonSet env 为 `DEVICE_ID_STRATEGY=uuid`、`CDI_ENABLED=true`、
   `DEVICE_LIST_STRATEGY=cdi-annotations,cdi-cri`；说明官方用 UUID 暴露设备，并在
   可用时走 CDI。
3. **CDI spec**（由官方 k8s-device-plugin 在 `CDI_ENABLED=true` 时写入；toolkit 另有
   `management.nvidia.com/gpu` spec）：`/var/run/cdi/k8s.device-plugin.nvidia.com-gpu.json` 的
   `kind=k8s.device-plugin.nvidia.com/gpu`、`devices[0].name=GPU-...`，全局
   `containerEdits` 负责 `/dev/nvidia{ctl,uvm,uvm-tools,modeset}`、驱动库挂载与
   `nvidia-cdi-hook`。自研实现按 `<kind>=<name>` 生成合格名，与官方
   `cdi.Interface.QualifiedName` 的格式一致。
4. **container runtime**：`/etc/containerd/config.toml` 只有 `runc`
   （`default_runtime_name=runc`），没有 nvidia runtime hook；官方 Pod 的 spec 里也没有
   `NVIDIA_VISIBLE_DEVICES` 环境变量。**CDI 是这台集群上 GPU 能进容器的唯一机制**。
   自研旧实现只注入设备节点 + 索引环境变量，在这一形态下无法注入驱动库。
5. **DCGM Exporter**：抓取 `:9400/metrics` 得到官方指标名与标签维度
   （`gpu`/`UUID`/`pci_bus_id`/`device`/`modelName`/`hostname`），用于核对别名语义。
   本卡官方导出 `FB_USED/FB_FREE/GPU_TEMP/GPU_UTIL/MEM_CLOCK/MEM_COPY_UTIL/POWER_USAGE/SM_CLOCK`
   等；ECC/XID 在本卡不导出，与自研“N/A 不产线”一致。

## 3. 真机暴露并修复的问题

### 3.1 设备节点必须用 driver 的 `Device Minor`，不能按枚举序号

`information` 明确给出 `Device Minor: 0`。旧实现用排序后的枚举下标拼
`/dev/nvidia%d`；单卡时偶然正确，多卡时 probe 顺序、vfio 绑定、内核重新分配 minor
都会让序号与节点不再一致，结果是容器拿到别人的卡——静默且危险。
现在按 `Device Minor` 映射，枚举序号只用于度量标签 `device`（且优先采用
`nvidia-smi` 的 index）。回归测试用“BDF 顺序与 minor 相反”的两卡场景锁定。

### 3.2 指标从“不支持”补齐

旧实现以“DCGM 已经做得很好”为由 `Collect` 返回 `ErrUnsupported`，因此自研指标端点
在 NVIDIA 节点上没有任何 GPU 指标。现在通过宿主机 `nvidia-smi --query-gpu` 采集：
`memory.total/used`、`utilization.gpu/memory`、`temperature.gpu/memory`、`power.draw`、
`clocks.sm/mem`、`ecc.errors.uncorrected.volatile.total`、`retired_pages.pending`、
`pcie.link.gen/width`、`compute_cap`、`mig.mode.current`。字段分组回退（全量 → 常用 →
最小），避免某个新字段被旧驱动拒绝时整次查询失败；`[N/A]`、`Not Supported`、
`deprecated` 等统一视为“未测量”。真实输出：

```
0, GPU-REF-00, NVIDIA GeForce RTX 5070 Ti, 00000000:01:00.0, 16303, 4, 0, 0, 38,
N/A, 9.40, 180, 405, [N/A], [N/A], 1, 8, 12.0, [N/A], 595.91.07
```

`nvidia-smi` 位于官方驱动容器的 driver root（`/run/nvidia/driver/usr/bin/nvidia-smi`），
主机 `/usr/bin/nvidia-smi` 与 `/usr/lib/.../libnvidia-ml.so` 都不存在。适配器按
hint → `/usr/bin` → `/usr/local/bin` → `/usr/local/nvidia/bin` → driver root 的顺序解析，
并把 `driverRoot/usr/lib/x86_64-linux-gnu` 等加入 `LD_LIBRARY_PATH`；镜像里依旧不打包
任何厂商二进制。

### 3.3 官方 GFD 标签族缺失，显存标签为空

旧实现只在一个未被任何代码消费的 `Device.Labels` 里写
`accelerator.com/nvidia.gpu.product`，`Labels()` 返回空 map；`MemoryMiB` 也未赋值，
所以 `accelerator.com/memory` 为空。现在：

- `Device.MemoryMiB` 来自 `memory.total`；
- `Labels()` 输出上表中的 GFD 兼容族；
- 产品名按 GFD 的规则把**连续的非字母数字折叠成一个 `-`**：
  `NVIDIA GeForce RTX 5070 Ti` → `NVIDIA-GeForce-RTX-5070-Ti`，
  `Standard PC (Q35 + ICH9, 2009)` → `Standard-PC-Q35-ICH9-2009`；
- 驱动版本 `595.91.07` 拆成 full/major/minor/revision 与旧版 major/minor/rev，
  CUDA 13.2 拆成 runtime-version 与 runtime 两族；
- `nvidia.com/gpu.deploy.*`、`gfd.timestamp`、`gpu-driver-upgrade-state` 描述的是
  官方组件自身状态（哪些 DaemonSet 要部署、GFD 何时跑、驱动升级阶段），自研 operator
  不代写，避免与官方控制面争抢同一批键。

### 3.4 分配：CDI 优先，UUID 回退

官方节点没有 nvidia runtime hook，containerd 默认 `runc`，GPU Pod 的 spec 里也没有
`NVIDIA_VISIBLE_DEVICES`；GPU 完全依赖 CDI 注解。旧自研设备插件只返回
`/dev/nvidiaN` + `NVIDIA_VISIBLE_DEVICES=<index>`，容器能起来但看不到驱动库。
现在：

- 枚举时读取 `CDIRoot`（默认 `/var/run/cdi:/etc/cdi`）下的 JSON/YAML spec，把 GPU UUID
  映射为 `kind=name`；
- `Allocate` 对带 CDI 的设备只返回 `pluginapi.CDIDevice`，不再重复返回原始设备节点/
  环境（CDI spec 已包含 `/dev/nvidia*`、驱动库、`nvidia-cdi-hook` 与
  `NVIDIA_VISIBLE_DEVICES` 处理，重复注入会冲突）；
- 没有 CDI spec 时才回退到设备节点 + `NVIDIA_VISIBLE_DEVICES=<GPU UUID>`；
- `NVIDIA_VISIBLE_DEVICES` 从索引改为 UUID：索引在 probe 顺序与 BDF 顺序不一致时会选错卡。

**边界**：验证节点上的 `k8s.device-plugin.nvidia.com/gpu` spec 由官方
k8s-device-plugin（`CDI_ENABLED=true`）生成，不是本 Operator 生成的；toolkit 的
`management.nvidia.com/gpu` spec 也能被解析。若将来完全替换官方 Operator，必须独立
提供 CDI spec 生成器（`nvidia-ctk cdi generate`，或自研 device plugin 生成），或配置
nvidia runtime hook；这是本适配器能力之外的前置条件。CDI 分配还要求 kubelet 启用
`DevicePluginCDIDevices` 且 containerd 支持 CDI（本次验证：v1.35.8 / containerd 2.3.5）。

### 3.5 Runtime 检测漏掉官方 toolkit 的真实位置

官方 toolkit 在容器里，主机上只有 `/usr/local/nvidia/toolkit/nvidia-container-runtime`
与 `/usr/local/nvidia/toolkit/nvidia-container-toolkit`；旧 `BinaryChecker` 只检查
`/usr/bin/nvidia-container-{runtime,toolkit}`，会把正常节点判为 `RuntimeNotReady`，
进而让 agent 不枚举、labeler 不写型号/显存标签。现在：

- `BinaryChecker` 增加 `ReadyPaths`：CDI spec 优先；只有工具链二进制时仍 ready，但在
  `Runtime.Message` 里明确提示“未找到 CDI spec，需确认 containerd runtime handler”；
  两者都缺失才 NotReady；
- NVIDIA 的二进制列表加入 `/usr/local/nvidia/toolkit/*`；
- agent 与 labeler 的 DaemonSet 挂载 `/run/nvidia/driver`、`/usr/local/nvidia`、
  `/var/run/cdi`、`/etc/cdi`（只读）。

### 3.6 MIG：capable 与 active 分开

旧实现用静态 SKU 表把 `Capabilities.MIG` 设为 true，`labeler` 据此把任何 A100 节点
标成 `partition=mig`——即使 MIG 处于 Disabled。现在 `mig.capable` 来自
`mig.mode.current`（或 SKU 表回退），`mig.active` 只有 `Enabled` 才为真；
`partition` 看 active。vendor 级 `Capabilities.MIG` 同时改为 false：本 build 没有
`PartitionProvider`，不能分配 MIG，profile 不应声称可以。若检测到 MIG 已启用，本 build
将设备标为 `Unhealthy`（reason 说明“只分配整卡”），避免把整个物理卡错分给一个请求。

## 4. 验证方法（只读）

1. 在开发机用仓库代码构建一个临时 probe（`cmd/nvidiaprobe`，验证后已删除），
   静态链接，`scp` 到 GPU 节点 `/tmp`。
2. probe 调用真实的 `discovery.Discover` + `nvidia.(*Adapter).Enumerate/Collect/Labels`
   + `labeler.Compute`，参数为 `/proc`、`/sys`、`/dev`、`/var/run/cdi`，
   `--sdk-path` 模拟控制面传入的 `/usr/local/bin/ppu-smi`。
3. probe 只读 `nvidia-smi --query-gpu` 与 `nvidia-smi`（读取 CUDA 版本），不写节点、
   不注册 device plugin、不创建 CRD/标签。
4. 逐项对比官方 GFD 节点标签、官方 CDI spec 与 DCGM 指标名（见 §2）。

真实 probe 输出（节选，UUID 已脱敏）：

```json
{
  "uuid": "GPU-REF-00",
  "bdf": "0000:01:00.0",
  "index": 0,
  "model": "NVIDIA GeForce RTX 5070 Ti",
  "memoryMiB": 16303,
  "devNodes": ["/dev/nvidia0", "/dev/nvidiactl", "/dev/nvidia-uvm", "/dev/nvidia-uvm-tools"],
  "envs": {"NVIDIA_VISIBLE_DEVICES": "GPU-REF-00", "NVIDIA_DRIVER_CAPABILITIES": "all"},
  "cdi": ["k8s.device-plugin.nvidia.com/gpu=GPU-REF-00"],
  "health": "Healthy"
}
```

原始 `nvidia-smi` / procfs / CDI 样本见
[`docs/reference/nvidia-smi-rtx5070ti-sanitized.txt`](../reference/nvidia-smi-rtx5070ti-sanitized.txt)。

## 5. 测试与回归

新增/更新测试：

| 包 | 断言 |
|---|---|
| `pkg/vendors/nvidia` | 真实 procfs 解析（UUID/型号/minor）、两卡 BDF 顺序与 minor 相反时节点映射、真实 `nvidia-smi` CSV、GFD 标签逐键比对、分隔符折叠、CDI UUID→合格名（JSON+YAML）、多 CDI 根目录、N/A 字段不产线、family/mode、版本拆分保留前导零 |
| `pkg/runtime` | CDI spec 优先；仅二进制时 ready 但 message 警告；两者都缺失时给出原因 |
| `pkg/deviceplugin` | CDI 设备只返回 `CDIDevices`；无 CDI 时回退设备节点 + UUID 环境 |
| `pkg/metrics` | DCGM 别名在设备被分配时带 `pod`/`namespace`/`container`（官方 DCGM 样本同样带这些维度） |
| `internal/controller` | agent/labeler 均挂载 `/run/nvidia/driver`、`/usr/local/nvidia`、`/var/run/cdi`、`/etc/cdi`；agent args 含 `--cdi-root` |

`make verify`（gofmt + vet + test + build + vendor-coverage）通过。

## 6. 未验证 / 明确边界

1. **分配链路仍未部署实测**：CDI 注入、kubelet v1.35 + containerd 2.3 真正起 Pod、
   `PodResources` 回读，均需在允许替换官方 operator 的窗口内验证。
2. **CDI spec 的生成者**：本 Operator 不生成 CDI spec。验证节点的
   `k8s.device-plugin.nvidia.com/gpu` 由官方 k8s-device-plugin 生成，toolkit 另有
   `management.nvidia.com/gpu`；完全替换官方 Operator 时需要独立生成器
   （`nvidia-ctk cdi generate` 或自研），并满足 kubelet `DevicePluginCDIDevices` 要求。
3. **主机预装驱动（非 driver root）**：适配器会尝试 `/usr/bin/nvidia-smi`，但 agent
   镜像没有挂载主机的 `/usr/lib/...`；这种形态目前只能发现、不能取指标。driver root
   （官方 GPU Operator 默认）已验证可用。
4. **XID / ECC / memory temperature**：本卡的 `nvidia-smi` 返回 `N/A`；XID 无
   `--query-gpu` 字段，未采集。数据中心卡上 ECC/retired 会自动出现，XID 仍缺；
   若需要 XID，应引入 NVML 或解析 `nvidia-smi -q`。
5. **MIG 分配**：本 build 只分配整卡；MIG 启用时设备会被标为 Unhealthy 而不是错分。
   MIG 状态来自 `nvidia-smi mig.mode.current`；若 SMI 不可用，无法检测 MIG-enabled，
   此时应确保 SMI 可用或不要把该节点用于分配。
6. **官方组件标签**：`nvidia.com/gpu.deploy.*`、`gfd.timestamp`、
   `gpu-driver-upgrade-state` 不代写；与官方 GFD 并存时两者会争抢
   `nvidia.com/gpu.*`，**同一集群只应保留一个写者**。

## 7. 后续建议

1. 在允许替换官方 operator 的窗口内，做一次 NVIDIA **端到端**验证：暂停官方
   `nvidia-device-plugin`/GFD/DCGM（保留 driver + toolkit + CDI），部署自研
   v0.4，验证容量 1、CDI Pod 启动、指标/PodResources、标签与 validator。
2. 若目标集群没有官方 toolkit 容器，增加一个可选的“toolkit/CDI 前置”组件渲染，
   或明确要求节点预装。
3. 为数据中心卡补 XID/ECC 采集（NVML 或 `nvidia-smi -q`），并按官方 device plugin
   的忽略 XID 列表做健康判定。
