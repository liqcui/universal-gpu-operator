# ADR-0002 — 不做多租户、不做 WebUI

- 状态：Accepted
- 背景来源：参考工程 `accelerator-platform-v8` 含多租户隔离（Metal3 + 强隔离 + 配额）与静态 Web 安装器；本工程明确裁剪。

## 决策

本工程**只**做"把异构加速卡在 Kubernetes 里管好"：发现、驱动、运行时、资源上报、标签、拓扑、指标、验证。以下明确不在范围：

| 不做 | 归属 |
|---|---|
| 租户模型、节点强隔离（taint 分配）、配额 | 上层平台 / 独立的 tenant operator |
| 多租户下的计量与计费 | 计量系统 |
| WebUI / 安装器页面 | GitOps 仓库 + 静态清单 |
| 裸金属自动纳管（Metal3/BMO） | 集群生命周期工具 |
| 镜像分发 / 离线包管理 | 交付流水线 |

## 理由

这些需求每一个都会把工程重心从"设备正确性"转移到"平台产品化"：

- 多租户要求每个资源路径都带租户上下文，`Allocate` 要鉴权、`Profile` 要分区视图、配额 webhook 要与调度耦合；
- WebUI 需要前端、后端、鉴权、状态同步，与"卡能不能用"无关；
- 两者叠加会让核心包依赖集群外系统，单测从 fixture 变成需要一整套 mock。

而"卡能不能用"这件事本身的复杂度已经足够：六家厂商、八类设备节点、三种运行时模型、两种分区机制。

## 后果（必须接受）

- 多租户集群里，本工程需要与租户 Operator 共存：租户 Operator 负责 taint/配额，本工程负责设备与标签。边界是**本工程只写 `accelerator.com/*` 标签与统一资源，不碰 taint 与 ResourceQuota**。
- 没有 UI 意味着排障靠 `kubectl get anp` + 指标。这是有意的：Profile CRD 就是为"一屏看完"设计的。
- 如果未来要做多租户，正确做法是**在 `pkg/vendors` 之上加一层 `pkg/tenancy`**，而不是把租户信息塞进 `Device` 结构。

## 与参考工程的关系

沿用了它的分层（Vendor Registry、Driver/Device/Runtime Manager、统一资源模型、Profile 式状态），**裁剪**了租户模型与 WebUI，并把"Vendor Registry"从内存 map 改为编译期注册表 + 可选能力接口（见 ADR-0003）。
