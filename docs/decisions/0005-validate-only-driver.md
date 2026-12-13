# ADR-0005 — 驱动默认只校验，不安装

- 状态：Accepted
- 关联：`t-head-gpu-operator` ADR-0002（同一判断在单一厂商工程里的版本）

## 背景

NVIDIA/ROCm 的 Operator 默认容器化安装驱动。统一 Operator 面对五家厂商，如果都做安装，会得到五个不同形态的"驱动安装器"，且每个都需要匹配内核头文件、firmware、版本矩阵。

## 决策

`spec.driver.mode` 默认 `validate`。`Install` 在适配器里可选实现；本构建对**所有**厂商实现返回 `ErrUnsupported`，并在组件状态里明确写 `DriverInstallNotImplemented`（而不是静默成功）。

## 理由

1. **双所有者问题**：离线集群的驱动、firmware、SDK 由装机镜像整体交付，版本与内核强绑定。Operator 再装一次，出问题时无法判断谁覆盖了谁。
2. **风险不对称**：校验失败 → 节点不 ready，业务不调度，影响可控；安装失败 → 可能留下半加载模块（`alipci` 加载了、`alixpu` 失败），主机侧需要人工介入，且可能影响同节点其他工作负载。
3. **收益接近零**：驱动不会"自己坏"。真坏了通常要重启或重装，这正是 Operator 不该自动做的事。
4. **统一层的诚实**：如果为五家都实现安装，等于把 NVIDIA 的 3000 行驱动安装逻辑写五遍，而本工程的定位是"编排"而不是"宿主运维"。

## 后果

- 节点上驱动缺失时，Operator 只能报告，不能自愈。MTTR 依赖报告质量：`AcceleratorReady=False{DriverNotReady}` + Profile 里 `driver.missingModules` 直接给出缺哪个模块。
- 需要在交付文档中明确"驱动属于装机阶段"，避免运维以为装完 Operator 就完事。
- 未来若某场景确需安装（如云上自动扩缩容节点），正确做法是新增 `spec.driver.installPolicy` 并在适配器实现 `Install`，同时要求 `mode=managed`，不接受"默认装"。

## 相关文档

- [0002-principles §5](../architecture/0002-principles.md)
- [0004-vendor-abstraction §5](../architecture/0004-vendor-abstraction.md)
