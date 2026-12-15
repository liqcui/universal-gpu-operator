# ADR-0006 — 契约包叫 `pkg/vendors`，不叫 `pkg/vendor`

- 状态：已采纳
- 日期：2026-12-15
- 影响面：`pkg/vendors/**`、所有 import 该契约的包、`docs/architecture/0003`、`docs/architecture/0006`

## 背景

最初的目录结构是：

```
pkg/vendor/            # 契约：Vendor 接口、注册表
pkg/vendor/vendors/    # 各家适配器
pkg/vendor/all/        # 空导入聚合
```

这套结构在文档里读起来很自然（"厂商契约" + "厂商实现"），在评审中也一直被认为是清晰的。

## 问题

`vendor` 是 Go 工具链的**保留目录名**。任何 import 路径里出现 `vendor` 路径元素，go 命令直接拒绝：

```
pkg/vendor/all/all.go:10:2: github.com/liqcui/universal-gpu-operator/pkg/vendor/vendors/amd must be imported as vendors/amd
cmd/agent/main.go:24:2: use of vendored package not allowed
cmd/manager/main.go:27:2: use of vendored package not allowed
```

也就是说：**整个模块一行都编译不过**。

这个错误没有在交付时被发现，原因是当时的环境里没有 Go 工具链，验证只能做到"括号配平 + 手工核对 import"，而这两项检查都不可能发现它——代码在语法、语义、括号配平上都是正确的，只有工具链的路径规则不接受它。

更麻烦的是它同时影响三处：

1. `go build ./...` / `go test ./...` / `go vet ./...` 全部失败；
2. `make verify`（文档声明的唯一 CI 门禁）必然失败；
3. `git`/打包工具的默认忽略规则（`vendor/`）会把 `pkg/vendor/` 当依赖目录忽略掉——一旦有人加 `.gitignore`，源码会静默消失。

## 决策

契约包改名为 `pkg/vendors`，适配器目录上提一层：

```
pkg/vendors/           # 契约 + 注册表（package vendors）
pkg/vendors/amd/       # 适配器
pkg/vendors/theader/
pkg/vendors/all/       # 空导入聚合
```

Go 包名同样是 `vendors`，代码里写 `vendors.Device`、`vendors.ID`、`vendors.Register`。**包名与路径末段一致**，避免"import 路径是 vendors、包名是 vendor"这种让 `goimports` 反复改写的状态。

## 代价

- 一次性的全量改名（26 个 Go 文件 + 9 篇文档 + Makefile 的 `vendor-coverage` 目标）；
- 注释里出现过 `vendor.` 的地方需要人工复核——机械替换会把 "for this vendor." 改成 "for this vendors."，这类语法破损必须逐个改回。

## 约束（防止复发）

1. **禁止**在任何路径段使用 Go 保留目录名：`vendor`、`testdata` 之外没有别的保留名，但 `vendor` 是唯一一个"看起来很像领域词"的陷阱。
2. 交付前的最低验证从"括号配平"升级为 `go build ./... && go vet ./... && go test ./...`。没有工具链就不算验证过——这条写进 README 的状态说明。
3. `make vendor-coverage` 断言核心包只 import `pkg/vendors` 契约、不 import 任何具体适配器；目录改名后这个断言的匹配串也必须同步（`pkg/vendors/(all|amd|ascend|metax|nvidia|theader)$`）。
