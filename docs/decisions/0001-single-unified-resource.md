# ADR-0001 — 单一统一资源名，原生资源仅作别名

- 状态：Accepted
- 影响范围：API、device plugin、webhook、所有业务清单

## 背景

每家厂商都有自己的资源名：`nvidia.com/gpu`、`amd.com/gpu`、`huawei.com/Ascend910`、`alibabacloud.com/ppu`、`metax-tech.com/gpu`。统一层必须选一个：统一名，还是原生名，还是两者都报。

## 决策

`accelerator.com/gpu` 是**唯一**调度资源。原生资源名默认不上报，仅在 `spec.compatibility.publishNativeResources=true` 时作为别名额外上报，并通过 webhook 把业务清单里的原生资源名**改写**为统一名。

## 理由

- 同时上报两个资源会让 kubelet 认为节点有两份容量。一张卡被 `accelerator.com/gpu` 分配后，`nvidia.com/gpu` 仍然显示可用 → 超额分配。这是最坏的结果，比"业务清单不兼容"严重得多。
- 只报统一名，业务清单必须改——但一次改完，之后跨机型复用。
- 别名 + webhook 改写可以两者兼得：`limits: nvidia.com/gpu: 1` 在准入时被改写为 `accelerator.com/gpu: 1`，节点只需报统一名，不会重复计数。

## 代价

- webhook 在准入链路上，故障会阻塞 Pod 创建。缓解：`failurePolicy: Ignore` + 只改写已知别名 + 超时 2s。
- 别名映射表是配置，写错会改写错。缓解：只允许 `spec.compatibility.aliases` 中显式列出的键，不做前缀猜测。
- 迁移期需要一个"关掉别名"的动作：关掉后仍有清单用旧名 → Pod 永远 Pending。缓解：`publishNativeResources=false` 时，webhook 对使用原生名的 Pod 直接拒绝并给出迁移提示（快速失败优于静默 Pending）。

## 被否决

| 方案 | 原因 |
|---|---|
| 只报原生名，统一名做别名 | 统一层降级为装饰，业务不改就没收益 |
| 两者都报，靠调度器去重 | 需要自定义调度器理解"这两个资源是同一批卡"，复杂度爆炸 |
| 用 DeviceClass/sysfs 让 kubelet 自动聚合 | kubelet 没有这个机制 |
