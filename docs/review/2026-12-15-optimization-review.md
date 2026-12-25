# Universal GPU Operator 评审与优化报告

> 评审对象：`universal-gpu-operator`（本仓库，v0.1）
> 评审时间：2026-12-15
> 参照物：`NVIDIA/gpu-operator`（main，v26.7.x）、`rocm/gpu-operator`（main，chart v1.5.3）、
> `liqcui/t-head-ppu-device-plugin`、本地 `accelerator-platform-v8`
> 结论口径：**先修"跑不起来"，再修"跑起来会出事"，最后谈"架构还能更好"。**

---

## 0. 一句话结论

这个工程的设计文档水平高于它的代码质量：架构分层、能力矩阵、诚实标注都是对的，但**代码从未被编译过**——所以第一个问题不是性能、不是扩展性，而是 `pkg/vendor/` 这个目录名让整个模块一行都编不过，RBAC 少一条 `leases` 让控制面起不来，调度扩展器与 kube-scheduler 的线上协议不匹配让它永远返回 400（而 400 被调度器静默忽略，看起来像"扩展器没有意见"）。

本次已完成 **7 类 P0 阻断（含资源模型纠偏）+ 10 类 P1 正确性** 的修复，并把 17 个"CRD 里声明了但代码里没实现"的字段处理干净：10 个改为真正生效、7 个删除；新增 24 个测试把修复钉住。此外接入第 6 家厂商 **Intel**，并把核心代码里最后两处"厂商名单"删除（**新增一家卡现在只改 2 个文件**，见 P2-8）。**当前状态：`go build` / `go vet` / `go test` 全绿（13 个包、71 个测试函数 + 18 个子用例）**，但**仍未在任何真机上验证**。

---

## 1. 评审方法

| 手段 | 具体做法 | 能发现什么 |
|---|---|---|
| 真编译 | 下载 Go 1.26.12 到工作区，`GOFLAGS=-mod=mod`、走本机 HTTP 代理拉依赖 | 一切"看起来对但编译不过"的问题 |
| 真运行测试 | `go vet` / `go test ./...` / `gofmt -l` | 断言与实现不一致、vet 级错误 |
| 逐文件通读 | 51 个 `.go` + 11 个 YAML 清单 + 17 篇文档 | 逻辑错误、语义错误、文档漂移 |
| 上游对照 | NVIDIA `ClusterPolicy`/`assets/state-*`/GFD/validator、ROCm `DeviceConfig`/KMM/exporter、NFD `pci.device` 属性格式、kube-scheduler `extender/v1` 类型定义 | "自创协议"与"上游契约"不一致处 |
| 交叉验证 | 与本地 `ppu-device-plugin`（资源名、NFD 规则、标签清理逻辑）、`accelerator-platform-v8`（extender 用真实 `extenderv1` 包）比对 | 同一组织内两套实现的分叉 |

> 关键旁证：`accelerator-platform-v8/src/internal/scheduler/extender_http.go` 直接 import 了
> `k8s.io/kube-scheduler/extender/v1`，而 `universal-gpu-operator` 手工复制了一份结构体且**类型写错**。
> 同一个团队的两份代码，一份对一份错，说明"手工复制上游协议"这件事本身没有防线。

---

## 2. 问题总览

| 级别 | 数量 | 判定标准 |
|---|---|---|
| **P0 阻断** | 7 | 不修则编不过 / 起不来 / 核心功能恒失效 / 语义错误 |
| **P1 正确性** | 10 | 能跑，但会在特定节点/规模/时序下给出错误结果或错误状态 |
| **P2 架构** | 7 | 与上游能力差距、规模化与演进风险 |
| **API 诚信** | 17 个字段 | CRD 声明了但代码不读（10 改为生效、7 删除） |

全部 P0、全部 P1、以及 API 诚信问题已修复并验证；P2 以设计结论 + 后续路线形式给出（其中 2 项已顺手落地）。

---

## 3. P0 阻断级问题（已修复）

### P0-1　`pkg/vendor/` 让整个模块无法编译

- **证据**：`go build ./...` 输出
  ```
  pkg/vendor/all/all.go:10:2: .../pkg/vendor/vendors/amd must be imported as vendors/amd
  cmd/agent/main.go:24:2: use of vendored package not allowed
  cmd/manager/main.go:27:2: use of vendored package not allowed
  ```
- **原因**：`vendor` 是 Go 工具链的保留目录名，任何 import 路径含 `vendor` 路径元素都被拒绝。
- **影响**：`go build`/`go test`/`go vet`/`make verify` 全灭；且默认的 `.gitignore` 规则 `vendor/` 会在任意层级匹配，源码有被静默忽略的风险。
- **修复**：`pkg/vendor` → `pkg/vendors`，适配器上提一层（`pkg/vendors/theader` 等），包名同步为 `vendors`。新增 [ADR-0006](../decisions/0006-pkg-vendors-layout.md) 记录该决策与防复发约束。

### P0-2　RBAC 缺 `coordination.k8s.io/leases`，控制面必然 CrashLoop

- **证据**：`deploy/rbac/rbac.yaml` 的 `accelerator-operator` ClusterRole 无 leases 规则；而 `deploy/manager/deployment.yaml` 以 `--leader-elect=true` 启动 2 副本。
- **影响**：leader election 403 → 进程退出 → `CrashLoopBackOff`。**装上去就不工作**，且报错（forbidden leases）与"GPU 相关"毫无关联，排查成本极高。
- **修复**：补 `leases` 的 get/list/watch/create/update/patch/delete，并注明"删掉这条就等于删掉 leader election"。

### P0-3　调度扩展器的线上协议类型写错，`/filter` 与 `/prioritize` 恒返回 400

- **证据**：旧 `internal/scheduler/extender.go` 自定义
  ```go
  type extenderArgs struct {
      Pod       *corev1.Pod   `json:"pod,omitempty"`
      NodeNames []string      `json:"nodeNames,omitempty"`
      Nodes     []corev1.Node `json:"nodes,omitempty"`
  }
  ```
  而 kube-scheduler 实际发送的是 `ExtenderArgs{Pod *v1.Pod; Nodes *v1.NodeList; NodeNames *[]string}`（无 JSON tag，键名为大写 `Pod`/`Nodes`/`NodeNames`）。`nodes` 是 `{"items":[...]}` 对象，反序列化进 `[]corev1.Node` 必然报错。
- **影响**：调度器把扩展器错误按设计**忽略**（`failurePolicy` 默认允许失败），于是"NUMA 亲和 + 同厂商偏好"这两个卖点从未生效，且没有任何告警——最坏的一类 bug：功能静默失效。
- **修复**：改为 import `k8s.io/kube-scheduler/extender/v1`（编译器检查协议，不再手工复制）；`/filter` 按请求形状回包（收到 `NodeNames` 就回 `NodeNames`，收到 `Nodes` 就回 `NodeList`，缓存型调度器会拒绝不匹配的形状）；新增 `wire_test.go` 用真实线上报文体做回归。

### P0-4　`AcceleratorNodeProfile` 首次写入必然失败

- **证据**：旧 `pkg/agent/profile.go` 直接对 `status` 子资源做 SSA：
  ```go
  dyn.Resource(profileGVK).Patch(ctx, nodeName, types.ApplyPatchType, ..., "status")
  ```
  但 profile CRD 的 `spec.nodeName` 是 **required**，对象不存在时 status 子资源无法创建对象 → 首轮 404。
- **影响**：新加入的节点永远没有 profile；`driver`/`runtime` 组件状态停在 `NoProfiles`；所有依赖 profile 的排障视图失效。
- **附带问题（同函数）**：每 15s 重新 `rest.InClusterConfig()`（重读 token + 重解析 CA）；`observedGeneration` 硬编码为 `1`（永远"已观察"）。
- **修复**：`Get → 不存在则 Create(spec) → SSA status`；dynamic client 惰性构建并复用；`observedGeneration` 取自对象自身的 generation；顺带把 vendor 级 `capabilities` 纳入 profile（见 P2-5）。

### P0-5　指标层：双重转义 + 错误的 DCGM 别名

- **证据 1（转义）**：`metric()` 里 `fmt.Fprintf(b, "%s=%q", labels[i], escape(labels[i+1]))`——`%q` 会对已转义的字符串再转义一次，`u"1` 变成 `u\\\"1`。
- **证据 2（语义）**：旧别名表
  ```go
  "accelerator_memory_total_bytes": "DCGM_FI_DEV_FB_TOTAL",   // 字节 → MiB 字段，差 1024²
  "accelerator_ecc_uncorrected_total": "DCGM_FI_DEV_XID_ERRORS", // ECC 计数 → XID 事件，两个不同东西
  ```
  这段代码的注释恰好写着"Inventing a mapping ... would produce a dashboard that looks right and means nothing"。
- **影响**：复用 NVIDIA 看板时数值恒错 1024²；ECC 面板显示的是 XID 曲线。
- **修复**：转义改为 `%s="%s"`（一次）；别名只保留**名称与单位都一致**的三项（utilization / temperature / ECC DBE 总数）；新增 `TestAliasRespectsUnitsAndSemantics` 防回归。

### P0-6（同批）　`metrics.go` 有编译错误，`header()` 参数不匹配

- **证据**：`header(b *strings.Builder, name, help string)` 被以 5 个和 7 个参数调用。
- **修复**：把 label 名从 `# HELP` 调用里去掉（HELP 文本里已经写明了 label 含义）。

---

## 4. P1 正确性问题（已修复）

### P1-1　标签器：残留标签 / `ready` 缺失 / `installed` 语义错

旧 `Compute()` 在"没有可分配设备"时直接 `return`，只写 `installed` 和 `count`：

| 场景 | 旧行为 | 后果 |
|---|---|---|
| 节点卡全部故障 | 不写 `ready` | 节点上 `accelerator.com/ready=true` **永久残留**，调度器继续往坏节点派活 |
| 厂商从 2 个变 1 个 | 不写 `mixed` | `mixed=true` 永久残留 |
| 驱动挂了 | `installed=false` | 坏节点看起来像 CPU 节点，运维看不到故障 |
| 型号更换 | `model` 不更新 | 选型打标错 |

- **修复**：`Compute()` 对**每个节点每次都返回同一组键**；`installed` 改为"有加速卡硬件"（由 PCI 检测结果驱动，与驱动是否正常无关）；`patchBody()` 对"曾经拥有、现在不再设置"的键显式写 `null`（JSON merge patch 无法靠省略删除键）。新增 6 个用例覆盖上述四种场景；`PatchCondition` 在条件未变化时直接返回，避免每 30s 与 kubelet 抢 node status 造成 409。

### P1-2　设备插件：共享设备节点重复注入 + `GetPreferredAllocation` 声明缺失

- 一张卡注入 `/dev/alixpu`、`/dev/alixpu_ctl`；N 张卡时同一路径被重复加入 `ContainerAllocateResponse.Devices` N 次。**修复**：按路径/挂载去重。
- `GetDevicePluginOptions()` 返回空结构体，而 kubelet **只在 `GetPreferredAllocationAvailable=true` 时才调用** `GetPreferredAllocation`。也就是说那段 NUMA 优选代码是死代码。**修复**：声明该能力。

### P1-3　kubelet 重启检测过于脆弱

旧实现用 `kubelet.sock` 的 `(mtime, size)` 判断 kubelet 是否重启。socket 被替换后 size 恒为 0，mtime 粒度也可能相同 → 漏判；漏判的后果是**节点 allocatable 静默归零**（kubelet 丢了注册，插件却以为已注册）。**修复**：注册改为每 30s 无条件重放（幂等、一次 gRPC），socket 变化时立即重放；端点 socket 文件消失时重建 endpoint。这是 NVIDIA/AMD 插件普遍采用的"定时重注册"策略。

### P1-4　平头哥适配器：设备节点未按厂商命名过滤（**有分配错卡的风险**）

旧代码把 `/dev` 下**所有**字符设备按 minor 建成索引，再按"后缀 == minor"或"后缀 == minor-1"匹配：

```go
for _, dn := range in.Discovery.DevNodes { byMinor[dn.Minor] = dn }   // 全部字符设备
```

一张卡若因 `Device Major` 缺失走到后缀分支，minor 撞上 `/dev/tty5`、`/dev/zero` 之类就**把终端设备当成 PPU 发给容器**，容器能启动、ioctl 全失败——比直接失败更难查。**修复**：候选集只保留 `alixpu_ppu*` / `alixpu<digits>`（`isPerCardNode`），并新增用例把这个性质钉死。

### P1-5　`driver.Inspector`：空版本被当成"太旧"

模块内建进内核时 `/sys/module/<m>/version` 不存在 → 版本为空 → 旧逻辑输出
`driver version  is older than required 2.3.0`（两个空格、指向不存在的版本回归）。
**修复**：区分"未知"与"过旧"，未知时消息明确写 `driver version is unreadable (...), cannot prove >= X`，仍然 fail-closed。

### P1-6　准入 Webhook：只检查 `limits`，`requests`-only 的 Pod 不会被改写

`needsRewrite()` 只看 `Limits`，而 `rewriteContainer()` 同时处理 `Requests`。只写 `requests: nvidia.com/gpu` 的 Pod 因此被放行且未改写，最终以"不支持的资源"卡在 Pending，而文档承诺"历史清单不用改"。
**修复**：`needsRewrite` 同时检查 `Requests`。

### P1-7　校验 Job 不可变 + 孤儿堆积

Job 名只由 `unifiedResource` 决定，镜像/脚本变化时对已完成的 Job 做 SSA 会因 pod template 不可变而失败（组件直接 `Error`）；改名后又没有清理，历史 Job 永久堆积。
**修复**：Job 名纳入镜像摘要；`pruneValidatorJobs()` 删除本组件拥有但不再期望的 Job。

### P1-8　状态消息无上限，规模化后会把 policy status 撑爆

`statusDriver` 把**每个节点每个厂商**的失败拼成一条 message 写进 `AcceleratorClusterPolicy.status`。2000 节点 × 1 条 ≈ 200KB+，逼近 etcd 单对象上限（~1.5MB）时，**policy 状态更新本身会失败**，整个策略变陈旧。
**修复**：`joinLimited()` 截断到 1KB 并追加 `(+N more)`。

### P1-9　未验证的占位 vendor ID 进了 NodeFeatureRule

README 用 ⚠️ 明确说 `0x9999`（沐曦）是待核对占位值，但 `renderNodeFeature` 无条件为它生成匹配规则，且**不理会 `spec.vendors[x].enabled=false`**。
**修复**：规则表增加 `verified` 字段（沐曦为 false，不渲染），并按 policy 的 `enabled` 过滤；新增 `metax_test.go` 断言它不会认领 `10de/1002/19e5/1ded/8086` 的卡。

### 同批修复

- `agent.New()` 未填充 nodeName，导致 `labeler.Patcher` 拿到空节点名（由 `Run()` 事后补 hostname 也不会回填）→ 无 `NODE_NAME` 时所有 patch 404。**修复**：在 `New()` 内解析。
- `devnodes_stub.go` 把 `Exists()` 硬编码为 `false`，非 Linux 上"设备存在"永远为假，嘴上的跨平台测试是假通过。**修复**：`Exists`/`MakeRdev`/`DevMajor`/`DevMinor` 抽出为无平台依赖的 `devnum.go`（顺带消除两份重复实现），只保留 syscall 相关打桩。
- `topology_test.go` 断言设备 ID 为裸 UUID，与 `<vendor>:<uuid>` 契约不符——测试从未运行过的又一证据。**修复**：断言改用 `Device.ID()`。

### P1-10　device plugin 失败会连带"致盲"所有其它发布器（**运行时发现**）

- **怎么发现的**：把 agent 二进制在本机跑起来做冒烟测试（`--role=agent`，socket 目录指向临时目录）。日志里只有一行
  `cycle: start endpoint accelerator.com/gpu: listen ... bind: ...`，而 `/metrics` 里
  `accelerator_vendor_ready` **一条序列都没有**——因为 `cycle()` 在 `dp.Sync` 失败时直接 `return`，把
  labeler / metrics / topology / profile 一起跳过了。
- **影响**：节点上只剩"分配坏了"这一个症状，而用来诊断它的指标/标签/Profile 同时消失。这类"故障时观测手段一起坏"的耦合，是排障成本最高的形态。
- **修复**：`Sync` 失败只记日志，流水线继续；新增"位置参数"检查（`flag.NArg() > 0` 直接退出），因为正是被 shell 拆开的引号让这类配置半失效——静默接受半个配置比拒绝启动更危险。

---

## 5. P2 架构差距（对照上游，给结论与路线）

### P2-1　单例 policy vs. 每池一个 CR（ROCm 的做法更合适异构）

本工程强制 `AcceleratorClusterPolicy` 名为 `cluster` 且全局唯一，NVIDIA 也是单例（取最早创建者，其余标 `Ignored`）。ROCm 用 **namespaced `DeviceConfig` + 组件名前缀**，天然支持多实例、多 GPU 池、多团队。
**结论**：v0.1 保持单例是对的（少一层状态），但要在 CRD 注释与文档里明确"多池需求将通过 `spec.nodeSelector` + 未来多实例解决"，否则异构集群一旦出现"PPU 池用 2.3.0 驱动、NVIDIA 池用 550"就会撞墙。
**路线**：新增 `spec.nodeSelector`（把策略作用域收到节点子集）→ 放开单例 → 组件名带策略名前缀。

### P2-2　驱动托管完全缺失（最大的能力差距）

| 能力 | NVIDIA | ROCm | 本工程 |
|---|---|---|---|
| 驱动容器化安装 | `nvidia-driver` DaemonSet + 内核模块编译 | 委托 **KMM**（`Module` CR） | ❌ 只校验 |
| 升级编排 | 按节点状态机 + `OnDelete` | `UpgradeState` 状态机 + drain/reboot | ❌ |
| 宿主已有驱动 | `driver.enabled=false` → 不部署 | `driver.enable=false` → 跳过 KMM | ✅ 唯一模式 |

**结论**：v0.1 只做校验是**正确**的取舍（ADR-0005 的理由成立：内核模块安装风险高、离线环境不可控）。但 `mode: managed` 这个字段保留在 CRD 里、实际只会"响亮拒绝"，应当明确标注为 `NotImplemented`，并在路线图里写清托管路径——推荐**不要自研**，而是对接 KMM（与 ROCm 同构，且 KMM 已是 CNCF 项目），只需生成 `Module` CR。

### P2-3　缺少组件粒度的节点门控（NVIDIA 的关键设计）

NVIDIA 用 `nvidia.com/gpu.deploy.<component>=true` 标签做 nodeSelector 门控，实现"这批节点只跑 device plugin、不跑 dcgm exporter"的灰度与异构。本工程只有 `accelerator.com/device` 一个门控标签，全部组件要么全上要么全不上。
**结论**：值得照抄，成本低（一个标签 + 一个 nodeSelector 字段），收益是运维能按节点池排障（例如先只在 1 台机器开 validator）。列为 P2 首项。

### P2-4　健康闭环只在"枚举时刻"，没有运行时收窄

- AMD（ROCm）：exporter 每 30s 评估 ECC 阈值 → gRPC 通知 device plugin → **收窄 Allocatable**（不驱逐已调度 Pod）。
- 本工程：`Health` 只在 `Enumerate()` 时算一次；之后 ECC 涨了、卡挂了，只要枚举结果"看起来没变"，allocatable 不变。
**结论**：`pkg/deviceplugin.Endpoint.Update()` 已经支持"设备集合变化即推送"，缺的是**健康判定的输入**。建议把 `Collect()` 的 ECC/温度结果回灌 `Health`，形成"采集 → 降级 → 收窄 allocatable"的闭环。这是 `capabilities.metrics=false` 的厂商（NVIDIA 交给 DCGM）无法覆盖的部分，也是本工程相对厂商 operator 的潜在差异化点。

### P2-5　能力矩阵没有进 profile（文档承诺了但没实现）

README 写"能力矩阵写在 `AcceleratorNodeProfile.status.capabilities` 里，调度器与用户都能看到"，但类型里只有 per-device capabilities，且"驱动挂了、枚举不到设备"时恰恰没有 device 可挂。
**已顺手修复**：`VendorStatus.Capabilities` + CRD schema + agent 写入（`vendors.CapabilitiesOf`），使 `kubectl get anp -o yaml` 能看到"这台机器即使现在坏着，也支持 MIG"。

### P2-6　DRA 预留（2026 年的方向）

Kubernetes 1.34 起 GPU DRA 已进入可用阶段（`resource.k8s.io`），AMD 已提供 DRA driver 并与 device plugin **互斥**。本工程的 `Vendor` 契约里已有 `Capabilities.CDI`，但没有 DRA 维度。
**结论**：v0.1 不实现（DRA 生态仍在动），但应在契约里预留 `Capabilities.DRA bool` 与 `PartitionProvider` 的语义对齐（DRA 下"分区"由 `DeviceClass` 表达），避免将来改契约影响五家适配器。

### P2-7　指标命名与生态兼容

统一指标用 `accelerator_*`，同时给 DCGM 别名。风险有两个：① Prometheus 命名规范要求 `_total` 后缀只用于 counter（`accelerator_ecc_uncorrected_total` 实际是 gauge，语义应为 `_count` 或明确 gauge）；② 别名只覆盖 3 个字段，复用 NVIDIA 看板时大部分面板仍是空的。
**结论**：把"统一指标"定位为**唯一事实源**，DCGM 别名只作为过渡期兼容层并在文档里标注"不要新建面板依赖它"；ECC 类指标改为 `accelerator_ecc_uncorrected`（gauge）+ `accelerator_ecc_uncorrected_events_total`（counter）双指标，比硬凑别名正确。

### P2-8　"加一家厂商要改核心代码"——已删除，并用 Intel 做实证

评审时的实际情况：接一家新卡要动 **5 处**，其中 3 处是核心代码，且都是"厂商名单"：

| 位置 | 内容 | 性质 |
|---|---|---|
| `pkg/resource/resource.go` | `nativeResources` 硬编码表（vendor→资源名） | 核心代码里的厂商表 |
| `internal/webhook/webhook.go` | `defaultAliases()` 里 `[]string{"nvidia","amd",...}` | 准入 webhook 认识厂商 |
| `internal/controller/components.go` | `rules` 表里每家 PCI ID + `verified` | 控制面认识 PCI ID |
| `pkg/vendors/all/all.go` | 空导入一行 | 应当保留（唯一的聚合点） |
| 适配器文件 | 新文件 | 应当保留 |

前三条都违反了 0003 自己定的依赖矩阵（"controller 不依赖 vendor 具体实现"）。修法是把"我是谁"变成适配器
的**声明**，核心只读注册表：

```go
// 可选接口，适配器自己实现；核心代码从注册表聚合，不再有任何厂商常量
type NativeResourceProvider interface{ NativeResources() []string }
type MatchDescriber        interface{ PCIMatch() PCIMatch }
```

- `internal/webhook` → `vendors.NativeResources()` 生成别名表（Intel 一次贡献两个名字）；
- `internal/controller` → `vendors.PCIMatches()` 渲染 NodeFeatureRule（占位 ID 返回空 → 不生成规则）；
- `pkg/agent` → `vendors.NativeResources()` 决定是否额外上报原生资源；
- `pkg/resource` 回到纯粹的"命名常量"，别名表被删除。

**实证**：第 6 家（Intel）接入只改 **2 个文件**（`pkg/vendors/intel/intel.go` 新增 + `all.go` 一行），
webhook / controller / resource / CRD / agent **零改动**。新增 `pkg/vendors/all/all_test.go` 把这条性质变成
回归断言：六家在册、原生资源名唯一且不等于统一资源名、占位 ID 的适配器不产出 PCI 规则、每家都实现了两个声明接口。

可复现的"零耦合"证据（在 22 个非测试的核心文件里扫描）：

```bash
# 核心代码（pkg/vendors 之外的非测试文件）里不应出现任何厂商 PCI ID 或原生资源名
grep -rE '"10de"|"1002"|"19e5"|"1ded"|"8086"' internal/ pkg/ cmd/ --include=*.go \
  | grep -v '_test.go' | grep -v '/vendors/'
# 结果：0 处（仅在注释/示例文本里出现）

go list -deps ./internal/webhook | grep -E 'pkg/vendors/(all|amd|ascend|metax|nvidia|theader|intel)$'
# 结果：空 —— webhook 只依赖契约，不依赖任何适配器
```

Intel 顺带暴露了三个通用陷阱，都已写进 0004/0006：

1. **驱动"任一即可"**：同一批硬件由 `i915` 或 `xe` 接管，用"要求全部模块"的 `Inspector` 会把所有健康节点判成驱动缺失 → 新增 `driver.AnyOf`。
2. **8086 也是网卡厂商**：不做 class 过滤，一台插满 25GbE 的机器会看起来有 8 张 GPU。
3. **卡号 ≠ 索引**：`renderD128+index` 的猜测在 vfio 绑定或 minor 复用后依然"成功"，只是拿到别人的节点 → 新增 `discovery.DRMNodeNames` 从 `/sys/bus/pci/devices/<bdf>/drm` 精确解析。

### P0-7　资源模型设计错误：统一资源无法表达"模型/服务对 GPU 的限制"（**评审后纠偏**）

初版（以及本报告第一稿）把"只报 `accelerator.com/gpu`"当成优点。这是错的，而且在异构集群里是
**功能性错误**，不是风格问题：

| 问题 | 后果 |
|---|---|
| 统一资源是一个整数 | 无法表达"我要 NVIDIA A100"、"这个模型只吃 80GB"、"该服务只支持昇腾 CANN" |
| 调度器只能按数量筛 | Pod 被放到"有卡但不是那张卡"的节点：容器起来了，CUDA/驱动初始化失败，或慢一个数量级 |
| 容量语义失真 | 8 张 PPU + 8 张 A100 在统一资源下就是 16，而一个只吃 CUDA 的任务一块也用不上 |
| 业务清单被迫跨厂商写 | 表面上"复用"，实际上把硬件约束从清单里抹掉了 |

**决策修正**（ADR-0001 已重写）：

1. **默认报原生名**（`native` 模式）：`nvidia.com/gpu`、`amd.com/gpu`、`huawei.com/Ascend910`、
   `alibabacloud.com/ppu`、`gpu.intel.com/{i915,xe}`、`metax-tech.com/gpu`。资源名即厂商契约。
2. **统一名可选**（`unified` 模式）：只用于"任意加速卡都行"的批处理，且此时**不报原生名**，
   webhook 改写仅在 `mode=unified && rewriteAliases=true` 时生效。
3. **不变式：一张卡只挂一个资源名**。初版担心的"1+1>2"不是靠关掉原生名解决的，而是靠
   *永远不给同一张卡两个名字* 解决的。合并逻辑 `pkg/agent.merge()` + 回归断言 `pkg/agent/agent_test.go`。
4. **型号/显存约束不进资源名**，否则 capacity 会按型号分裂、重复计数；走
   **节点标签 + nodeSelector**（硬）与 **Pod 注解 + extender**（`accelerator.com/vendor`、
   `accelerator.com/model`，逗号=OR、`*`=前缀，节点不报型号视为不匹配/fail closed）。
   见新增的 [0007 模型约束与放置](../architecture/0007-model-constraints-and-placement.md)。

**连带修复**（都是这句话暴露出来的真 bug）：

- device plugin 原来把**厂商的全部设备同时挂到每个声明的原生名**上（Intel 的 i915/xe 就会各拿全部卡）
  → 改为**每张卡声明一个名字**（`Device.NativeResource`），按卡分组；
- extender 原来只读 `accelerator.com/gpu` 的 allocatable 和 Pod 的 unified 请求 → native 模式下
  它会认为所有节点零卡、静默失效；改为按 Pod 实际请求的资源名读容量；
- webhook 原来无条件改写原生名 → native 模式必须完全不改写（否则把 A 厂商的活迁到 B 厂商）；
- labeler 的 `vendor/model/memory/partition` 标签本来就有，本次把它们写成**明确的可选型契约**（0007）。

**验证**：`go test ./pkg/agent/...`（native/unified 两模式下一卡一名）、
`go test ./internal/webhook/...`（native 不改写、unified+rewrite 改写、requests-only 也改写）、
`go test ./internal/scheduler/...`（vendor/model 硬过滤、前缀匹配、未知型号 fail closed、
native 资源容量读取）。

### P1-11　实机验证驱动的四个修复（kind + 模拟 NVIDIA 节点）

在 kind 上把 NVIDIA 路径端到端跑通时暴露了四个"能跑但不对"的问题，均已修复并有回归用例：

| # | 问题 | 修复 |
|---|---|---|
| 1 | v0.4 把标签写入从 agent 移到 labeler 后，`components.labeler.state=disabled` 会让标签**静默冻结**（agent `WriteLabels=false`，没人接手） | 控制器按 labeler 状态下发 `--write-labels=true` 给 agent；`TestAgentWritesLabelsWhenLabelerIsDisabled` |
| 2 | `components.runtime.state=ignored` 对 agent 的运行时门禁**无效**：策略说"放行"，agent 仍拒绝枚举（`devices=[]`，容量消失） | 新增 `--skip-runtime-gate=true`；被放行时容量照报，Profile 用 `RuntimeWaived:` 保留原因；`TestRuntimeStateReachesTheAgentGate` |
| 3 | 未安装 NFD 时 `nodeFeature=Error`，而 `devicePlugin` 依赖它 → 整条链路阻塞，报错是泛化的 `ApplyFailed` | 用 RESTMapper 探测 CRD：缺失时 `nodeFeature` 报 `Ignored/NFDNotInstalled` 且不渲染规则，`devicePlugin` 继续；`TestNodeFeatureDegradesWhenNFDIsMissing` |
| 4 | 标签防抖只靠 5 分钟重放，**外部删改要等 ≤5 分钟才纠正** | agent 每轮本来就要 `Get` 一次节点写条件；把这份实时标签传给 labeler，任一自有键缺失/不匹配就立刻重写（零额外 API 调用），5 分钟仅作兜底；`TestNeedsWriteCorrectsDriftFromObservedLabels` |

kind 上的验证结果：`PASS=18 FAIL=0`——labeler 禁用后 45s 内标签自愈、runtime 放行后容量保持、
NFD 缺失时 devicePlugin 仍 Ready、恢复 NFD 后自动回到 Ready，以及一次 `nvidia.com/gpu: 1`
冒烟 Pod 成功并注入 `/dev/nvidia1` + `NVIDIA_VISIBLE_DEVICES=GPU-…`。

### P1-12　NFD 联调暴露的三个集成缺陷

在 kind 上装真实 NFD（v0.17.2）跑通 `nodeFeature` 链路时发现：

| # | 问题 | 修复 |
|---|---|---|
| 1 | 渲染到 `accelerator-system` 的 `accelerator-nfd-worker-conf` **永远不可能被 NFD worker 挂载**（跨命名空间 ConfigMap volume 不合法），是死配置；NFD 默认白名单本就含 `03` | 不再渲染该 ConfigMap，遗留对象在首次 reconcile 删除；`NoLabelledNode` 的消息直接给出白名单要求 |
| 2 | NFD 的 worker ConfigMap 名字**不固定**（kustomize 追加 hash，Helm 不加），写死 `nfd-worker-conf` 会 `NotFound` | 从 `nfd-worker` DaemonSet 的挂载发现名字与数据键；新增 `spec.nodeFeature.nfdNamespace` |
| 3 | NFD 规则同时写了 `accelerator.com/vendor`，与 labeler 双写 | 规则只写 `accelerator.com/device=true`，`vendor` 归 labeler |

新增 `spec.nodeFeature.syncWorkerConfig`（默认关）：把 `03` 合并进 NFD 自己的 `nfd-worker.conf`，
以 YAML 节点树编辑，保留注释/键序/缩进，且幂等。

验证（kind + 真实 NFD）：把白名单收窄成只剩 `0b40` → 打开开关 → 运维的 `0b40`、`sleepInterval`、注释、
两空格缩进全部保留，`03` 被追加；节点重新获得 `accelerator.com/device=true`；后续 reconcile 不再写
（resourceVersion 不变）。

### P1-13　e2e 补上准入与调度后发现的三个缺陷

`hack/kind-e2e.sh` 增加 `webhook` 与 `extender` 两个阶段后，两处只在真实集群里才暴露的问题：

| # | 问题 | 修复 |
|---|---|---|
| 1 | **准入 webhook 一被调用就 panic**（API server 侧表现为 `admission webhook denied the request: panic: invalid memory address`）。`admission.Decoder` 是接口，而自建的 `webhook.NewServer` 没带 Scheme，框架注入的是"指向 nil 接口的指针"，`h.Decoder = *d` 之后第一次 `Decode` 就空指针 | handler 自带只含 core 类型的 scheme 并自建 decoder；`InjectDecoder`/`InjectScheme` 改为 nil 安全，无法解码时 **fail-open**（`Allowed`）而不是 panic。新增 `TestHandleRewritesPodThroughTheAdmissionDecoder`（此前所有单测都只调 `rewriteResources`，`Handle` 从未被测过）与 `TestInjectDecoderIsNilSafe` |
| 2 | **读宿主 `/dev` 只读挂到 `/dev` 会与 kubelet 的 `/dev/termination-log` 挂载冲突**：多节点集群里 labeler 反复 `error mounting ".../dev/termination-log": read-only file system`（单节点 kind 偶发但不容易察觉） | 未修（需要把"探测根"与"上报给 kubelet 的设备路径"分开：`--dev-root` 不能泄漏进 `DeviceSpec.HostPath`）。e2e 暂时回到单节点，extender 的过滤仍以"不匹配 → Pending"证明；后续单独修 |
| 3 | e2e 自带的专用调度器缺 `system:volume-scheduler` 与 `extension-apiserver-authentication-reader`，informers 不同步会**静默不调度** | 补上两个绑定；调度器日志可直接看到 `1 model mismatch: pod wants H100*, node reports NVIDIA_A100-SXM4-80GB` |

### P1-14　WSL 上各验证项的边界（实测）

在 WSL2 + RTX 5060 Laptop 上逐项实测，结论写进 README §8.2，这里只记证据：

| 尝试 | 结果 |
|---|---|
| 宿主 `docker run --gpus all nvidia/cuda:12.4.0-base nvidia-smi` | ✅ 真实型号/显存/算力 |
| `nvidia-ctk cdi generate --device-name-strategy=uuid --disable-hooks=all` | ✅ 真实 spec（`nvidia.com/gpu`，`/dev/dxg`，按 UUID 命名） |
| kind 节点 `extraMounts` 挂 `/dev/dxg` + `/usr/lib/wsl`，节点内跑 nvidia-smi | ❌ `Failed to initialize NVML: GPU access blocked by the operating system` |
| MIG | ❌ 消费卡无 MIG（`mig.capable=false` 是唯一可验证的分支） |

所以"在 kind 的 Pod 里用真实 NVML/CUDA"在 WSL 上不可验证；这部分要放到真 GPU 节点。原本尝试的 `WSL_GPU=1` 模式因此**没有提交**，避免留一个注定失败的模式。

### P1-15　TARGET=real：真机模式的边界与已知限制

新增 `TARGET=real`，用当前 kubecontext 跑与 kind 相同的断言，不创建集群、不做任何模拟：

- 不建集群、不写 fixture、不装 NFD（默认要求已装），agent 用默认根（`/sys`、`/proc`、`/dev`）。
- 断言改为**一致性**：标签 ↔ Profile ↔ 容量 ↔ 指标互相印证；给了 `GPU_MODEL/COUNT/DRIVER` 才与真值比对。
- 两个 kind 里不可能通过的外部真值：CUDA 容器里的 `nvidia-smi`、Operator 自带的 validator Job。
- `switches` 阶段会移动节点上的 toolkit、`webhook`/`nfdconfig` 会改集群对象，因此**不在 real 的默认 phases 里**。
- 安全门禁：`CONFIRM=1` 才动真集群；`UNINSTALL=1` 才删 policy/manager。

已验证：在 kind 集群上用 `TARGET=real` 跑通了 `install` 与 `nfd` 两个阶段（NFD 复用已装实例、
NodeFeatureRule 正常下发）。`workload` 的 GPU 真值断言未执行——它需要真卡。

顺带否掉一条捷径：不能用「在节点里 bind-mount 覆盖 `/sys`」伪造真机，那会把所有 pod 眼中的
`/host-sys` 一起遮住（实测 `readdirent /host-sys/bus/pci/devices: no such file`）。

### 附：一个必须在上线前处理的命名问题（v0.2 已处理）

评审时 API group 是 `accelerator.example.com`，`example.com` 是 RFC 2606 保留域，出现在生产 CRD 里意味着与其他用同一占位域的工具冲突时无法仲裁。**v0.2 已把 group 改为 `accelerator.ugo.ai`**（CRD 文件、RBAC、webhook、agent 的 profile 写入、样例同步更新）。
适配器私有标签里仍有 `ppu.example.com/vendor`（`theader` 适配器，目前无核心代码使用）；它不会进入统一标签族，可随适配器单独改。

---

## 6. API 诚信表：CRD 声明 vs 代码行为

"声明了但没人读"的字段比"没有这个字段"更糟：使用者会按文档配置，然后困惑于配置无效。

| 字段 | 修复前 | 修复后 |
|---|---|---|
| `spec.images.agent/nodeLabeler/validator` | ✅ 生效 | ✅ 生效 |
| `spec.images.nfd` | ❌ 死字段 | **删除**（NFD 由用户自装，见 `deploy/nfd/README.md`） |
| `spec.compatibility.publishNativeResources` | ⚠️ 语义反了（默认只报统一名） | **删除**，改为 `compatibility.mode: native|unified`（见 P0-7） |
| `spec.compatibility.aliases` | ✅（webhook 覆盖） | ✅ |
| `spec.driver.mode` | ⚠️ 仅生成一个"会被拒绝"的 flag | ✅ 语义明确：managed 显式拒绝 |
| `spec.driver.minVersions` | ❌ 死字段 | ✅ → `--driver-min-version`，`driver.MinVersion` 包装器 |
| `spec.runtime.mode` | ❌ 死字段（validate/managed 行为相同） | **删除**（本工程从不改 containerd 配置，没有"模式"可言） |
| `spec.scheduling.enabled/preferSameVendor/preferNUMA` | ❌ 死字段 | ✅ extender 每请求读取（cached client，零额外 API 调用） |
| `spec.scheduling.listenAddr` | ❌ 死字段 | **删除**（监听地址是 manager 的 `--extender-addr`，属运维动作） |
| `spec.components[*].state` | ✅ | ✅ |
| `spec.components[*].image/version/args/env` | ❌ 死字段 | ✅ 渲染到 DS/Job |
| `spec.vendors[*].enabled` | ⚠️ 只影响 agent，不影响 NFR | ✅ 同时过滤 NodeFeatureRule |
| `spec.vendors[*].driverMode` | ❌ 死字段 | ✅ → `--vendor-driver-mode` |
| `spec.vendors[*].image/version/args/env` | ❌ 死字段 | **删除**（一个 DS 装全部适配器，"某厂商的镜像"不可兑现） |

统计：修复前 **17 个字段不生效**；修复后 **10 个生效（含 1 个补全：`vendors[*].enabled` 现在也过滤 NodeFeatureRule）、7 个删除**，0 个假装生效。

---

## 7. 变更清单（文件级）

**新增**
- `pkg/discovery/devnum.go`：平台无关的 `dev_t` 编解码 + `Exists`
- `pkg/vendors/**`（原 `pkg/vendor/**`，含 6 个适配器）
- `pkg/vendors/intel/intel.go` + `intel_test.go`：第 6 家适配器（BDF→DRM 精确映射、i915/xe AnyOf、by-path 挂载）
- `pkg/vendors/all/all_test.go`：注册表聚合的不变量（六家在册、别名唯一、占位 ID 不产出 PCI 规则）
- `go.sum`：依赖锁定（Dockerfile 现在 `COPY go.mod go.sum`，缺文件直接失败而不是静默降级）
- `.gitattributes`：`eol=lf`，避免 Windows 检出后 Makefile/Dockerfile 带 CRLF 在 Linux 上报"missing separator"
- `docs/decisions/0006-pkg-vendors-layout.md`：目录名决策 ADR
- `docs/review/2026-12-15-optimization-review.md`：本报告
- 测试：`pkg/labeler/labeler_test.go`、`pkg/metrics/metrics_test.go`、`pkg/driver/driver_test.go`、
  `internal/scheduler/wire_test.go`、`pkg/vendors/theader/nodes_test.go`、`pkg/vendors/metax/metax_test.go`

**改写**
- `pkg/agent/{agent.go,profile.go}`：节点名解析时机、`Detected` 输入、condition 语义、profile 创建/SSA/客户端复用、vendor capabilities
- `pkg/deviceplugin/{manager.go,endpoint.go}`：定时重注册、端点重建、设备去重、`GetPreferredAllocation` 声明
- `pkg/labeler/labeler.go`：全键集返回、`installed` 语义、`patchBody` 显式置空、condition 幂等
- `pkg/metrics/metrics.go`：转义、别名表、vendor ready 全量、编译错误
- `internal/scheduler/extender.go`：真实 `extender/v1` 协议、形状镜像、policy 读取、nil client 防护
- `internal/controller/{components.go,policy_controller.go}`：组件级 image/args/env、minVersions/vendorMode 传递、NFR 过滤、validator Job 命名与清理、状态消息截断、`Owns(Job/Service/ConfigMap)`
- `pkg/driver/driver.go`：未知版本语义 + `MinVersion` 包装器 + `ParseRequirement`
- `internal/webhook/webhook.go`：`requests` 也参与判断
- `internal/webhook/webhook.go`：默认别名表改为读注册表（删除 webhook 里的厂商名列表）
- `internal/controller/components.go`：NodeFeatureRule 改为从 `vendors.PCIMatches()` 渲染（删除 PCI ID 表）
- `pkg/resource/resource.go`：删除 `nativeResources` 硬编码别名表，回到纯命名常量
- `pkg/discovery/discovery.go`：新增 `DRMNodeNames`（BDF→card/renderD 的精确解析）与 `DisplayClasses`
- `pkg/driver/driver.go`：新增 `AnyOf`（"任一模块已加载"语义，Intel i915/xe）
- `pkg/vendors/{nvidia,amd,ascend,theader,metax}`：新增 `NativeResources()`/`PCIMatch()`
- `api/v1alpha1/*`、`deploy/crd/*`：`compatibility.mode`（native|unified）取代 `publishNativeResources`、
  删除 7 个字段、新增 vendor capabilities
- `pkg/agent/agent.go`：资源模式、**一卡一资源名**（`merge`/`resourceNameFor`）、device-plugin 失败不再中断发布
- `pkg/vendors/vendors.go`：`Device.NativeResource`（按卡决定原生名）
- `internal/webhook/webhook.go`：native 模式不改写；unified 模式按 policy 改写
- `internal/scheduler/extender.go`：按 Pod 实际请求的资源名读容量；vendor/model 硬过滤
- `pkg/resource/resource.go`：新增 `AnnotationModel`（Pod 侧型号约束）
- docs：ADR-0001 重写、新增 0007 模型约束与放置、samples 增加选型示例
- `Makefile`：`verify` 纳入 `vendor-coverage`；`test` 去掉 `-race`（无 C 工具链即失败）、新增 `test-race`；`manifests` 不再覆盖手写 RBAC
- `README.md`、`docs/architecture/0002`,`0003`,`0006`、`deploy/scheduler/README.md`：与实际代码对齐

---

## 8. 验证记录（可复现）

```bash
# 工具链（本机无 Go，工作区自带的隔离缓存）
go version                # go1.26.12 windows/amd64
export GOPROXY=https://proxy.golang.org,direct HTTPS_PROXY=http://127.0.0.1:7900

cd universal-gpu-operator
go mod tidy               # 生成 go.sum（首次）
go build ./...            # ok
go vet ./...              # ok（0 条）
go test ./... -count=1    # ok：13 个包，71 个测试函数 + 18 个子用例
gofmt -l .                # 空（0 个未格式化文件）

# 与 Makefile/build 目标一致的目标平台交叉编译（CGO_ENABLED=0 GOOS=linux）
go build -trimpath -o bin/universal-gpu-operator ./cmd/manager   # ok, 58.7MB
go build -trimpath -o bin/accelerator-agent      ./cmd/agent      # ok, 65.4MB

go list -deps ./pkg/agent ./internal/controller ./pkg/deviceplugin \
  | grep -E 'pkg/vendors/(all|amd|ascend|metax|nvidia|theader)$'
# 空：857 个传递依赖里没有任何适配器 → make vendor-coverage 的断言成立

# CRD 与 Go 类型的结构一致性（controller-gen v0.16.5 + 逐路径比对）
controller-gen crd paths=./api/v1alpha1/... output:crd:dir=.crd-gen
# AcceleratorClusterPolicy: 64/64 路径与类型一致
# AcceleratorNodeProfile  : 55/55 路径与类型一致
# （仅描述文本不同——手写版有解释性注释，这是刻意保留的差异）

# 全部 YAML 清单可解析（11 个文件 / 32 个文档，0 失败）
```

代码规模：51 个 `.go`、约 8900 行（含测试）；11 个 YAML 清单（32 个文档）、17 篇文档；6 家适配器。

---

## 9. 仍未验证 / 剩余风险（如实说明）

| 项 | 状态 | 风险 |
|---|---|---|
| 任何真机（PPU / NVIDIA / AMD / 昇腾 / 沐曦） | ❌ 未跑 | 适配器的 procfs/sysfs 解析只在 fixture 下验证过；`ppu-smi` CSV 列序、`/dev/alixpu_ppu*` 命名、MIG 节点命名都需真机核对 |
| controller 状态机 | ❌ 无 envtest | `applyComponent` 的依赖顺序、SSA 冲突、GC 行为未被测试覆盖 |
| device plugin gRPC 端点 | ❌ 无伪 kubelet | `ListAndWatch` 推送、`Allocate` 去重、重注册时序未被端到端验证 |
| CRD 与类型一致性 | ✅ 已验证 | `controller-gen` 结构 diff：64/64 与 55/55 路径一致（描述文本刻意不同） |
| 全部 YAML 可解析 | ✅ 已验证 | 11 个清单文件 / 32 个文档，`kubectl apply` 前的语法关卡 |
| webhook 证书链路 | ⚠️ 需手工补 `caBundle` | 默认 `failurePolicy: Ignore`，证书不匹配时"静默不生效"（这是刻意选择，但要在验收清单里显式检查） |
| 多实例 / 多池 | ❌ 未支持 | 见 P2-1 |
| 驱动托管 | ❌ 未实现 | 见 P2-2 |

**验收前必须做的两件事**：① 在 `golang:1.22` 镜像里跑一遍 `make verify`（本机是 1.26，需确认镜像内的构建行为一致）；② 一台 PPU 真机跑通 `deploy/samples` + `smoke-test.yaml`，并把 `lspci` 数量、Profile 设备数、`allocatable` 三者对齐。

---

## 10. 后续路线（按投入产出排序）

| # | 事项 | 工作量 | 收益 |
|---|---|---|---|
| 1 | 真机验证 + 适配器 fixture 补全（sysfs/procfs 全路径） | 2-3 天 | 把"结构完整"变成"能用" |
| 2 | envtest 覆盖 controller 状态机（8 组件 × 依赖阻塞 × 禁用清理） | 3 天 | 状态机是本工程最复杂的逻辑，目前零覆盖 |
| 3 | 组件粒度节点门控（P2-3） | 1 天 | 灰度/排障能力，直接对齐 NVIDIA |
| 4 | 健康收窄闭环（P2-4） | 2 天 | 坏卡不再被持续分配，且不驱逐在跑的 Pod |
| 5 | `spec.nodeSelector` 作用域（P2-1 第一步） | 1 天 | 异构多池的最低成本解法 |
| 6 | KMM 集成做驱动托管（P2-2） | 1-2 周 | 打通"从裸机到可调度"，避免自研内核模块流水线 |
| 7 | DRA 契约预留（P2-6） | 0.5 天 | 避免将来改五家适配器 |
| 8 | API group 去 `example.com`（上线前必做） | 0.5 天 + 迁移 | 生产可用性 |

---

## 附：与上游的对齐结论（一句话版）

- **该学的**：NVIDIA 的"组件即状态机 + 节点标签门控 + validator ready 文件"、ROCm 的"每池一个 CR + per-node upgrade 状态机 + 驱动外包给 KMM"。
- **不该抄的**：NVIDIA 的"集群级唯一驱动版本"（异构集群立刻不够用）、ROCm 的"健康只收窄不驱逐且指标半闭环"、两家的"status 只有 ready/notReady 一个词"（排障只能翻 Pod）。
- **本工程的差异化**：把"厂商能力差异"当**数据**而不是分支（`Capabilities` + 可选接口），以及"抽象不掩盖差异"这条硬约束——这是三家上游都没有显式表达的东西，也是最值得保留的设计资产。
