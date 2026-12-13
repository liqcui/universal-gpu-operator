# ADR-0004 — 用 AcceleratorNodeProfile CRD 承载设备级状态

- 状态：Accepted

## 背景

节点硬件事实可以只放标签（NFD/GFD 的做法），也可以放 CRD。标签是调度器唯一能直接消费的形式；CRD 是运维与审计能查询的形式。

## 决策

**两者都要，各管一段**：

- 标签：`accelerator.com/{vendor,installed,ready,count,model,memory,mixed,partition}` —— 调度与选择器用；
- `AcceleratorNodeProfile`（每节点一个，名 = 节点名）：设备级明细、驱动/运行时详情、能力矩阵、拓扑分组、每厂商 lastError —— 运维、排障、聚合用。

两者由**同一份**发现快照生成，不允许各自探测。

## 理由

标签放不下的东西恰恰是排障最需要的：

| 信息 | 标签价值 | 为什么标签不够 |
|---|---|---|
| 每卡 UUID/BDF/NUMA/健康 | 无 | 标签是键值对，不是列表；一张卡一个键会爆 Node 对象大小限制 |
| 驱动版本 + 模块列表 | 有限 | 只能放版本号，放不下"哪个模块缺失" |
| 能力矩阵 | 无 | 布尔位可以有，但 6 个能力位 × 5 厂商 = 标签膨胀，且调度器不需要 |
| 每厂商 lastError | 无 | 标签值有 63 字符限制，错误消息放不下 |

同时，把它做成 CRD 让"跨节点聚合"变成一个普通 List：控制面统计"全集群健康卡数""驱动版本分布"不再需要遍历 Pod 日志。

## 代价

- 每节点一个 CR，1000 节点 = 1000 对象。etcd 压力可接受（Profile 约 2-5KB），但需要 TTL/裁剪：`status.devices` 上限 16 张卡，超出部分只记数量。
- Agent 需要 CRD 写权限（`acceleratornodeprofiles` create/update/patch），比只 patch Node 略大。用 ResourceName 级 RBAC 限定到 `accelerator.example.com` 组。
- Profile 写失败不影响数据面（见 0002 §8）。这一点必须保证，否则一个 CRD 的写入抖动会连带设备插件。

## 被否决

| 方案 | 原因 |
|---|---|
| 只用标签 + 注解 | 注解 JSON 无法用 `-o jsonpath` 稳定查询，无法做服务端聚合，无法被其他控制器 watch |
| 放 ConfigMap | 与节点生命周期无关联，删节点后残留；无法用 ownerReference |
| 放 Node 的 status.conditions | Condition 只有 reason/message 字符串，塞 JSON 进去等于自建格式且无法校验 |
