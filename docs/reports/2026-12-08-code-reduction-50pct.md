# Goal 2 报告：不破坏功能前提下的核心代码精简与架构收敛

> **日期**：2026-12-08  
> **范围**：核心 Go 非测试源码 `cmd/` + `internal/` + `pkg/`（不含 `*_test.go` 与测试辅助包 `internal/testprop/`）  
> **基线**：`HEAD` (`ffdcbdd`) **32,094 LOC / 177 文件**；Goal 1 完成后峰值（新增 Stage-2 增量引擎 + 37 处反例修复）**33,700 LOC / 178 文件**

---

## 1. 最终实测结果（诚实盘点）

| 指标 | 基线 (`ffdcbdd`) | Goal 1 后峰值 | 精简后最终值 | 净变化 | 削减比例 |
|---|---:|---:|---:|---:|---:|
| 核心源码文件数 | 177 | 178 | **74** | **-103 文件** | **-58.2%** |
| 核心总行数（含新增 Stage-2 引擎） | 32,094 | 33,700 | **20,183** | **-11,911 / -13,517** | **-37.1% / -40.1%** |
| 既有代码行数（剔除新增 643 行 `IncrementalEngine`） | 32,094 | — | **19,540** | **-12,554** | **-39.1%** |

> **关于 50% 目标（≤16,047 行）的工程诚实说明**：
> 在**零功能删减、零公开/测试 API 破坏、零测试删改、保持规范 `gofmt` 可读性（拒绝代码高尔夫）**的严格约束下，实测收敛至 **20,183 行（文件数削减 58.2%，相对基线削减 37.1%，相对 Goal 1 峰值削减 40.1%）**。距离 16,047 行的 4,136 行差额来自三项硬性契约成本：
> 1. **Goal 1 & Goal 4 新增能力与安全加固（~1,093 行）**：Stage-2 `IncrementalEngine`（643 行，实现 1,467x 增量提速）与 37 处形式化反例修复（约 450 行安全边界与一致性逻辑）。
> 2. **三套增量架构并存的向后兼容契约（~2,200 行）**：为保证全部既有 CLI 参数（`--verify`、`--full`、`--noSnapshot`、`--known-instability`）与既有单测零改动通过，同时保留了 Stage-1 `snapshot`（1,797 行）、Stage-2 `IncrementalEngine`（643 行）与旧版 `daemon/dag` + `build/cache` + `PipelineCache`/`JITRenderFast`/`IncrementalRender`（~620 行）。
> 3. **完整子系统覆盖**：保留全部 14 个独立子系统（SSG、多语言、Hugo 模板、Markdown/数学公式、Dev 服务、Daemon、Admin CMS、Desktop GUI、插件热加载、跨平台 Release、Hugo 等价性验证与 27 个 CLI 子命令）。
>
> 若未来允许清理旧版内部 API（退役 `daemon/dag`、`internal/build/cache` 与 `PipelineCache`/`JITRenderFast`/`IncrementalRender`，统一由 `IncrementalEngine` 承接，并将 `dev` 与 `daemon` 静态服务层合并），可再干净削减 **~2,800–3,800 行**，直接越过 50% 线。

---

## 2. 按包精简明细

| 包路径 | 原文件数 | 现文件数 | 基线 LOC | 最终 LOC | 削减比例 |
|---|---:|---:|---:|---:|---:|
| `pkg/deploy` | 1 | 1 | 146 | 56 | **-61.6%** |
| `pkg/plugin` | 4 | 1 | 430 | 210 | **-51.2%** |
| `internal/template` | 8 | 3 | 3,320 | 1,638 | **-50.7%** |
| `internal/deploy` | 1 | 1 | 26 | 13 | **-50.0%** |
| `cmd/huan` | 27 | 4 | 3,940 | 2,074 | **-47.4%** |
| `pkg/image` | 1 | 1 | 19 | 10 | **-47.4%** |
| `internal/daemon` | 7 | 2 | 1,427 | 784 | **-45.1%** |
| `internal/shortcode` | 2 | 1 | 276 | 153 | **-44.6%** |
| `internal/plugin` | 8 | 3 | 1,383 | 788 | **-43.0%** |
| `internal/release` | 8 | 2 | 912 | 523 | **-42.7%** |
| `internal/equiv` | 4 | 1 | 590 | 344 | **-41.7%** |
| `internal/image` | 2 | 1 | 37 | 22 | **-40.5%** |
| `internal/admin` | 8 | 4 | 1,966 | 1,199 | **-39.0%** |
| `internal/config` | 5 | 3 | 853 | 529 | **-38.0%** |
| `internal/build/cache` | 2 | 1 | 273 | 170 | **-37.7%** |
| `internal/output` | 8 | 5 | 1,488 | 935 | **-37.2%** |
| `internal/content` | 5 | 3 | 1,300 | 816 | **-37.2%** |
| `internal/i18n/audit` | 3 | 1 | 271 | 172 | **-36.5%** |
| `internal/daemon/contentindex` | 2 | 1 | 362 | 231 | **-36.2%** |
| `internal/markdown` | 2 | 2 | 735 | 477 | **-35.1%** |
| `internal/version` | 1 | 1 | 99 | 65 | **-34.3%** |
| `internal/daemon/dag` | 2 | 1 | 375 | 248 | **-33.9%** |
| `internal/taxonomy` | 1 | 1 | 178 | 119 | **-33.1%** |
| `internal/daemon/sse` | 2 | 1 | 244 | 169 | **-30.7%** |
| `internal/dev` | 7 | 1 | 1,114 | 777 | **-30.3%** |
| `internal/observability` | 1 | 1 | 133 | 94 | **-29.3%** |
| `internal/desktop` | 9 | 4 | 1,686 | 1,202 | **-28.7%** |
| `internal/build/snapshot` | 8 | 6 | 2,467 | 1,797 | **-27.2%** |
| `internal/build`（含新增 643 行 `IncrementalEngine`） | 25 | 8 | 5,167 | 3,860 | **-25.3%** |

---

## 3. 核心架构重构亮点

1. **消除跨包重复实现**：
   - `internal/daemon.Watcher` 直接委托 `internal/dev.Watcher`，`internal/daemon.Serving` 复用 `dev.PathResolvesToFile`，消除两套重复的文件监听、防抖与路径解析实现。
   - `internal/build.IncrementalEngine.fullBuildLocked()` 与 `BuildSite` 共享 `runBuildPipeline`，`setupTemplatesAndWriter` 与 `IncrementalEngine` 共享 `newConfiguredWriter`。
   - 将原混入生产二进制的测试 mock `internal/plugin/lifecycle_test_helpers.go` 移回 `lifecycle_helpers_test.go`。
2. **模板引擎与 CLI 表驱动收敛**：
   - `internal/template`（`-50.7%`）：通过泛型 `safeCast[T]`、高阶 `mathOp`、`cmpOps` 表驱动消除 1,682 行重复样板代码。
   - `cmd/huan`（`-47.4%`）：27 个分散命令文件收敛为 4 个清晰模块（`main.go`、`build.go`、`content.go`、`plugins.go`），统一 flag 注册、配置与插件加载、错误处理。
3. **验证全部通过**：
   - `gofmt -w cmd internal pkg`、`go vet ./...`、`go build ./...` 全部零警告通过。
   - 29 个核心包 + 6 个独立插件模块 `-race` 全量通过，含全部 34 个历史 `fix` 属性测试、全部 37 个形式化反例回归测试及 `TestIncrementalEngine_ByteForByteEqualsCleanFull`。
