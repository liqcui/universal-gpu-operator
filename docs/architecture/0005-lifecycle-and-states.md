# 0005 — 生命周期与状态机

## 1. 组件顺序与依赖

```
nodeFeature ──► driver ──► runtime ──► devicePlugin ──► validator
                  │                        ▲
                  └──► labeler ────────────┘
                  └──► topology
                  └──► metrics
```

| 组件 | dependsOn | 说明 |
|---|---|---|
| `nodeFeature` | — | 让节点能被后续组件选中（PCI 标签） |
| `driver` | nodeFeature | 驱动校验通过 → `accelerator.com/ready=true` |
| `runtime` | driver | 仅当**节点上**存在需要 hook 的厂商时才真正产生对象 |
| `devicePlugin` | **nodeFeature**（不是 driver/runtime） | 上报资源；agent 自己校验驱动并写 Profile |
| `labeler` | — | 全节点写 `installed`（含 false），不能被 driver 阻塞 |
| `topology` | devicePlugin | 需要设备枚举结果 |
| `metrics` | devicePlugin | 需要设备枚举结果 |
| `validator` | devicePlugin, labeler | 真起 Pod 验证 |

> **引导不变式（2026-12-21 cluster-c）**：`driver`/`runtime` 的状态由 agent 写出的
> `AcceleratorNodeProfile` 汇总而来。若 `devicePlugin` 依赖它们，首次安装就会死锁：
> 没有 agent → 没有 profile → driver NotReady → agent 永不渲染。因此 devicePlugin 只依赖
> `nodeFeature`；agent 启动后先校验驱动，校验失败就不上报可分配设备。`internal/controller`
> 的测试固定了这条依赖。

`runtime` 的特殊性：它是一个组件，但在**某些节点上产生零对象**。这不是"未启用"，而是"本节点不需要"。所以它的状态必须按节点视角解释：

```
runtime 组件 Ready 条件：
  所有存在 NeedsRuntimeHook 厂商的节点，其 runtime 均 Detect 成功
  不存在此类节点 → Ready（空真），message = "no node requires a runtime hook"
```

写成 `Ready（空真）/Ready(no nodes require hook)` 比 `NotReady` 或 `Blocked` 都准确。这是"组件状态必须能表达空集"的一个例子。

## 2. 集群级状态机

`AcceleratorClusterPolicy.status.phase`：

```
Pending ──► Ready
   │          │
   └──► NotReady ◄──┘
          │
          └──► Error
```

与任务 1 相同的四态与优先级（Error > NotReady > Ready），但多两个 reason：

| reason | 含义 |
|---|---|
| `NoAcceleratorNode` | 全集群没有匹配到任何厂商，通常是 PCI ID 或 NFD 配置问题 |
| `VendorMismatch` | 策略启用了某厂商但集群里没有该厂商节点（配置错误，不阻断其他厂商） |

`VendorMismatch` 只告警不阻断：一个策略同时服务 NVIDIA 池和平头哥池是合法用法。

## 3. 节点级状态：三态而非二态

节点 Condition `AcceleratorReady`：

| status | reason | 何时 |
|---|---|---|
| True | `Ready` | 至少一个厂商 ready，且 allocatable 数量与枚举一致 |
| False | `DriverNotReady` | 所有厂商驱动校验失败 |
| False | `RuntimeNotReady` | 需要 hook 但 runtime 未就绪 |
| False | `DeviceEnumerationFailed` | 适配器枚举持续失败 |
| False | `NoCapabilityMatch` | 有硬件但适配器拒绝（如未知 SKU） |
| Unknown | `NoAcceleratorHardware` | 节点无卡（**不是故障**，是全节点 labeler 的正常状态） |

最后一行是关键：无卡节点必须是 `Unknown` 而不是 `False`，否则集群级"多少节点异常"的告警会被无卡节点淹没。

## 4. 设备级状态

设备不进 Condition，进 `AcceleratorNodeProfile`：

```yaml
status:
  vendors:
  - id: theader
    ready: true
    driver: {version: 2.3.0, modules: [alipci, alixpu, alixpu_peermem]}
    runtime: {required: false}
    devices:
    - {uuid: "0000:3b:00.0", bdf: "0000:3b:00.0", index: 0, model: M890P,
       memoryMiB: 65536, numa: 0, health: Healthy, devNodes: [...]}
```

设备状态机（每次 discover 重算，无记忆）：

```
       ┌──────────┐  rdev 校验失败 / 严重告警   ┌───────────┐
       │ Healthy  │──────────────────────────►│ Unhealthy │
       └────┬─────┘                            └─────┬─────┘
            │ 温度高 / ECC 可纠正多                  │ 恢复
            ▼                                        │
       ┌──────────┐                                  │
       │ Degraded │◄─────────────────────────────────┘
       └────┬─────┘
            │ 无法读取
            ▼
       ┌──────────┐
       │ Unknown  │  ← 不分配
       └──────────┘
```

`Degraded` 仍可分配（容量不该因为告警被拿走），`Unhealthy`/`Unknown` 立即从 `ListAndWatch` 中移除。

## 5. 收敛时序（混合集群）

```
t0     apply policy（nvidia + theader 两个厂商池）
t0     nodeFeature → 两厂商 NodeFeatureRule 生效
t0+20s A 节点(NVIDIA) 得 accelerator.com/vendor=nvidia；B 节点得 t-head
t0+21s driver DS 在两节点启动，校验各自驱动
t0+25s A: ready=true（nvidia 模块 + smi 正常）；B: ready=true（PPU 三模块）
t0+26s runtime: A 节点需要 toolkit → 检测 containerd handler，存在则 Ready
                B 节点 NeedsRuntimeHook=false → 不产生对象，空真 Ready
t0+30s devicePlugin → A 上报 8（如 nvidia.com/gpu），B 上报 8（各自原生资源名）
t0+31s labeler → 全节点写 installed；无卡节点写 false
t0+35s profiles 出现两条，vendors 分别为 nvidia/theader
t0+40s validator → 每个厂商池各起一个 Pod（按 vendor 标签分组）
t0+45s phase=Ready
```

第 6 行是 `runtime` 与 `validator` 在混合集群里最容易写错的地方：validator 必须**按厂商池**分别验证，否则它可能永远只验证第一个池。

## 6. 故障路径

### 6.1 某厂商驱动缺失（另一厂商正常）

```
driver.Status = NotReady{reason: VendorDriverNotReady, message: "theader: alixpu not loaded on 3/8 nodes"}
devicePlugin = Ready（NVIDIA 部分正常上报）
phase = NotReady（有组件未 Ready）
节点 B1..B3: AcceleratorReady=False{DriverNotReady}
节点 A1..A8: 正常分配
```

**不因为一个厂商坏了就整体停摆**。这是统一 Operator 必须做到的事。

### 6.2 运行时未配置

```
runtime.Status = NotReady{reason: RuntimeNotConfigured,
  message: "nvidia nodes: nvidia-container-runtime missing from containerd handlers"}
devicePlugin = Blocked{reason: DependencyNotReady}
```

于此同时 `theader` 节点的设备插件也 Blocked 了——这是**当前实现的已知代价**：`devicePlugin` 组件是节点级 DaemonSet，runtime 未就绪只影响部分节点，但组件状态是集群级的，表现为整体 Blocked。

处置：见 0006 的后续工作——把 `devicePlugin` 的 Ready 判定改为"按节点多数就绪"，并在 Profile 层暴露 per-node 差异。当前实现接受这个粗糙度，因为它只影响状态展示，不影响数据面（B 节点插件仍工作）。

### 6.3 适配器解析瞬时失败

```
Enumerate 返回 error → agent 保留上一次成功的设备列表
profile.status.vendors[i].lastError 记录原因
标签不变（避免调度抖动）
metrics 的 accelerator_vendor_scrape_errors 递增
```

### 6.4 设备热插拔

```
discover 发现 7 张（原 8 张）
→ deviceplugin.Update 只对变化 endpoint 推送 ListAndWatch
→ kubelet 更新 allocatable
→ labeler 写 count=7
→ profile 更新
```

四个消费者在同一周期内一致。这就是"单一快照"的价值。

## 7. 升级与回滚

组件版本通过 `spec.vendors[id].image/version` 或全局 `spec.images.agent` 表达。变更触发 DaemonSet 滚动（`maxUnavailable=1`）。

`Ready` 判定包含 `observedGeneration`，升级期间 phase 保持 NotReady。

回滚 = Git 里改回版本号。`validator` 的 Job 名带镜像 hash，升级后自动重跑，升级失败不会等到业务报障才发现。

## 8. 卸载与垃圾回收

三类对象的归属必须分清楚，否则"卸载"会变成"删掉别人的东西"：

| 对象 | 归属 | 卸载时 |
|---|---|---|
| DaemonSet / Job / Service / ConfigMap | 本 Operator（`app.kubernetes.io/managed-by=universal-gpu-operator`） | 随策略删除被 GC 回收 |
| `NodeFeatureRule` | NFD 的 CRD | **不删**：它属于 NFD 的扩展点，另一个 NFD 配置可能引用同名规则 |
| 宿主上的 `/dev`、驱动、`/etc/accelerator` | 宿主 | 从不触碰 |

实现上靠两件事：

1. **ownerReference**：`attachOwner` 给每个渲染出的对象设 controller 引用（策略是 cluster-scoped，可以拥有 namespaced 的从属对象，反向不允许）。没有它，删除策略后 DaemonSet 会留在集群里，而 `Owns(&appsv1.DaemonSet{})` 也永远不会触发——drift 只能靠 30s 定时 requeue 发现。
2. **`components[x].state=disabled`**：走 `Cleanup`，只删带本 Operator managed-by 标签的对象，且拒绝碰 `ignored`。

`ignored` 与 `disabled` 的差别在这里体现得最清楚：`ignored` 表示"这对象可能是别人的，我不管"；`disabled` 表示"这是我建的，现在拆掉"。

### 8.1 两个组件状态会改变节点行为

组件状态不只是"渲不渲染"，有两处会**改变 agent 的行为**，并因此必须以 flag 形式下发（agent 没有 API 访问）：

| 设置 | 控制器下发 | 效果 |
|---|---|---|
| `components.labeler.state=disabled/ignored` | `--write-labels=true` | agent 接管标签写入。v0.4 之后 agent 只写 Profile 与节点条件，标签由 labeler 独占；禁用 labeler 而不交接，标签会静默冻结（`accelerator.com/model` 这类选择器随即指向过期硬件） |
| labeler 组件状态 | 只按 Ready 节点比较 | labeler 期望在所有节点运行，但 NotReady 节点无法运行任何 Pod。`ObserveEveryNodeDaemonSet` 把它从 Desired/Ready 比较中剔除并在 message 列出，否则一个死节点会让整个 policy 永远 NotReady、validator 永不渲染；Ready 节点上缺 Pod 仍判 NotReady |
| `components.runtime.state=disabled/ignored` | `--skip-runtime-gate=true` | 即使厂商的容器运行时集成缺失，也继续枚举并上报容量。运行时问题仍在 Profile 的 vendor `reason` 里以 `RuntimeWaived:` 开头保留 |

这两个 flag 存在的理由和 `--driver-min-version` 一样：**策略里的开关必须与 agent 的实际行为一致**，否则就是又一个"声明了但不生效"的字段（见评审报告）。

### 8.3 NFD 集成：配置从哪来

NFD 是外部服务，本 Operator 只做两件事：发布 `NodeFeatureRule`，以及（可选）把 **display 类 `03`** 合并进
NFD worker 的 PCI 白名单。

| 项 | 默认 | 说明 |
|---|---|---|
| `spec.nodeFeature.syncWorkerConfig` | `false` | **默认关**：改的是别人组件的配置文件，必须显式同意 |
| `spec.nodeFeature.nfdNamespace` | `node-feature-discovery` | NFD 安装位置；留空按默认 |

关闭时，`nodeFeature=NoLabelledNode` 的消息会直接指出"`sources.pci.deviceClassWhitelist` 必须包含 `03`
（NFD 默认 `["03","0b40","12"]`）"，让失败可诊断而不是沉默。

打开时的三个实现细节，都是被现实撞出来的：

1. **ConfigMap 名字不是固定的**：kustomize 安装用 `configMapGenerator`，实际叫 `nfd-worker-conf-c2mbm9t788`；
   Helm 安装则叫 `nfd-worker-conf`。所以名字从 NFD worker 的 DaemonSet 里读（挂载在
   `/etc/kubernetes/node-feature-discovery` 的那个 volume），而不是猜。
2. **只改一个键**：以 YAML 节点树编辑，保留管理员的其他键、注释、键序和两空格缩进；已经有 `03` 时不写
   （幂等，避免 30s 一次的 reconcile 反复触发 NFD 重载）。
3. **跨命名空间挂 ConfigMap 不存在**：早期版本在本 Operator 命名空间里渲染
   `accelerator-nfd-worker-conf`，NFD worker 永远挂不到（跨命名空间 volume 不合法），是纯粹的死配置；
   本版本不再渲染，并会在首次 reconcile 时删除遗留对象。

### 8.2 标签所有权与升级时的撤回

节点上的 `accelerator.com/managed-labels` 注解记录**本 Operator 写过哪些标签键**（排序后的逗号列表）：

- 停止产出某个键（适配器改版、`nvidia.com/mig.strategy` 这类被删除的推断标签）后，下一次 patch 会把它写成 `null`，即使写它的进程早已重启；
- 没有这份记录，`Patcher.last` 只是进程内存：升级后旧版本的键无人认领，**永久残留**在节点上，选择器会继续按它匹配；
- 只撤回记录里的键，别的组件（NFD/GFD/MIG manager）写的同名键不会被误删。

代价是每个 labeler 进程启动时多一次 `GET node`（此后只靠 watch/周期）。

### 8.3 缺少 NFD 时的降级

`nodeFeature` 依赖 `nodefeaturerules.nfd.k8s-sigs.io`。CRD 不存在时该组件报 `Ignored / NFDNotInstalled`
（并提示 `deploy/nfd/README.md`），**而不是 `Error`**：`devicePlugin` 依赖 `nodeFeature` 的状态，
`Error` 会把整条链路卡死，让一个没装 NFD 的集群连 device plugin 都没有。
此时节点标签需要由 NFD 或人工提供，其余组件照常工作。

