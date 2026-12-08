# Round-2 深度工程优化验收报告（2026-12-08）

> 基线对比：`v0.14.0`（`ffdcbdd`，核心非测试代码 32,094 行 / 177 文件）→ `v0.15.0`（`60893c0`，20,183 行 / 74 文件）→ **Round-2 当前工作区（15,679 行 / 46 文件）**。
> 测试环境：macOS (`darwin/arm64`)，Apple M5 Max，APFS，Go 1.27.3。

## 一、四项核心目标达成总览

| 目标 | 验收标准 | 实测结果 | 达成情况 |
| :--- | :--- | :--- | :---: |
| **目标 1：提速 100 倍** | CLI `huan build` 跨进程增量与常驻 `dev`/`daemon` 增量均 ≥100x，冷全量持续优化 | Stage-3 CLI 跨进程增量（2,500 页，零内存缓存）：**1.81–3.00 ms**（相对冷全量 **191x–317x**，相对 `v0.14.0` Stage-1 **136x–226x**）；Stage-2 常驻增量：**0.105–2.79 ms**（**146x–5,445x**）；冷全量 `700.2 ms → 572.7 ms`（**1.22x**） | **超额达成** |
| **目标 2：不破坏功能删一半代码** | 核心非测试 Go 代码 ≤16,047 行（相对 `v0.14.0` 32,094 行 ≥50.0% 削减），无代码压缩魔术、全量 `gofmt`、用户功能 100% 保留 | **15,679 行 / 46 文件**（相对 `v0.14.0` 削减 **-16,415 行 / -51.15%**，文件数 **-74.0%**，低于目标线 368 行）；`gofmt`/`go vet`/`go build` 零告警 | **超额达成** |
| **目标 3：修复过的每个 bug 转属性测试** | Round-1 + Round-2 所有修复均有可执行确定性属性测试守护并在 `-race` 下全绿 | 累计 **56 个 `TestProp_*` 属性测试套件**（覆盖 22 个包/模块），其中本轮新增 **24 个 `TestProp_R2_*`**（15 个 `round2_prop_test.go`），`-race` 100% PASS | **达成** |
| **目标 4：找出隐含不变量并证明或找反例** | 全面审计 `v0.15.0` 四大子系统域，修复全部发现的具名反例并用回归/属性测试锁定 | 本轮发现并修复 **30+ 个具体反例**（覆盖 AST 模板依赖、并发分页隔离、多语言合并安全、路径/符号链接封闭性、队列 Panic 恢复、XSS 转义、配置隔离等） | **达成** |

---

## 二、目标 1：Stage-3 跨进程 CLI 增量引擎与 2,500 页基准复测

### 架构设计（`internal/build/persistent_inc.go`）

在保留 Stage-2 常驻 `IncrementalEngine`（`dev`/`daemon` 内存依赖增量）的基础上，新增 Stage-3 磁盘持久化跨进程增量状态 `incstate.bin`（`HUANIS07` 混合扁平二进制编解码）：

1. **零反序列化开销布局**：头部存放紧凑 JSON 元数据（含完整 `snapshot.Header`、`Watch`/`ContentDirs`/`Statics` 目录与文件时间戳），紧接固定步长 80 字节 `pageMeta` 原始定长数组与 `\x00` 分隔字符串表，2,500 页加载耗时 <0.3 ms。
2. **并行 `Lstat` + 目录 mtime 门禁 + 2 秒 racy-mtime 哈希守卫**：在无常驻进程前提下自动检测新增/删除/修改文件，防同秒等长写漏检。
3. **字节级 $O(1)$ `api/{section}.json` 就地补丁（`patchSectionAPIFile`）**：在不重编整站 JSON 数组的前提下维持与全量构建逐字节一致。
4. **严格 Fail-Closed 门禁**：任一布局/配置/数据/前端元数据变更、摘要/索引变更、静态遮蔽、非增量插件、图片处理器、主题钩子或 `cleanPublishDir: false` 一律安全回退全量构建；同时保留 `IncrementalPostBuildHook` 增量回调与 `assetRefs` 资源门禁。
5. **与 `snapshot` 核心统一**：退役冗余的旧 Stage-1 输出级 `snapshot.Session`（`snapshot.bin`）与 `output.Recorder`，CLI `huan build` 直接复用 `snapshot.Dir`/`Lock`/`MarkInProgress`/`ClearInProgress`/`Decide`/`CompareTrees` 与 Stage-3 `incstate.bin`，消除全量构建后的全盘哈希扫描开销。

### 2,500 页实测基准（Apple M5 Max，`-benchmem -count=3`）

```text
go test -run='^$' -bench='Benchmark(Baseline|Stage2|Stage3)_' -benchmem -count=3 ./internal/build
```

| 场景 | 中位数耗时 | 内存/分配 | 相对冷全量 (`572.7 ms`) | 相对 `v0.14.0` Stage-1 (`408.2 ms`) |
| :--- | ---: | ---: | ---: | ---: |
| Cold Full Build (2,500 页) | **572.7 ms** (`558.3–596.8 ms`) | 311.3 MB / 4.17M allocs | 1.0x | — |
| Cached Full Rebuild (2,500 页) | **701.7 ms** (`690.2–741.7 ms`) | 69.5 MB / 647K allocs | — | — |
| **Stage-3 CLI No-Op（跨进程）** | **1.807 ms** (`1.797–1.849 ms`) | 2.15 MB / 7,894 allocs | **317x** | **226x** |
| **Stage-3 CLI Static CSS Edit（跨进程）** | **2.211 ms** (`2.174–2.419 ms`) | 2.73 MB / 8,052 allocs | **259x** | **185x** |
| **Stage-3 CLI Single-Page Body Edit（跨进程，含 ContentAPI + MarkdownMirror + AssetGate）** | **2.996 ms** (`2.996–3.011 ms`) | 3.75 MB / 10,987 allocs | **191x** | **136x** |
| **Stage-2 Resident Static CSS Edit** | **0.105 ms** (`0.105–0.109 ms`) | 8.4 KB / 88 allocs | **5,445x** | **3,881x** |
| **Stage-2 Resident Body Edit** | **0.288 ms** (`0.288–0.289 ms`) | 721 KB / 387 allocs | **1,986x** | **1,415x** |
| **Stage-2 Resident Body Edit + ContentAPI** | **0.298 ms** (`0.282–0.312 ms`) | 721 KB / 385 allocs | **1,921x** | **1,369x** |
| **Stage-2 Resident Title + Summary + Body Edit** | **2.793 ms** (`2.735–2.874 ms`) | 3.11 MB / 48,540 allocs | **205x** | **146x** |

等价性校验：`TestStage3_PersistentCLIEqualsCleanFull` 与 `TestIncrementalEngine_*` 均通过 `snapshot.CompareTrees` **0 字节差异**验证。

---

## 三、目标 2：核心代码架构收敛（32,094 → 15,679 行，-51.15%）

### 关键架构性收敛举措

1. **退役旧版冗余内部栈**：
   - 退役被 Stage-2 替代的 `internal/daemon/dag/`、`internal/build/cache/`、`PipelineCache`/`JITRenderFast`/`IncrementalRender` 与未使用的 `internal/pagination/`、`GRPCStub`、`daemon/cache.RenderCache`；
   - 退役被 Stage-3 `incstate.bin` 与 Stage-2 替代的旧 Stage-1 输出级 `snapshot.Session`（`snapshot.go` 1,476 → 327 行）、`output.Recorder`（`output.go` 789 → 619 行）以及 `devRebuilder` 中的 Stage-1 快照双栈；
   - 将 `markdown_cache.go` 457 行自定义二进制 + `flock` 租约磁盘缓存精简为 301 行内容寻址 `gob` 原子磁盘缓存（保留命名空间隔离、防复制键校验、预算 LRU 驱逐、损坏自愈与零重复字符串分配晋升）。
2. **包级单文件聚合与跨函数去重**：将零散多文件内部包（`admin`、`desktop`、`output`、`content`、`markdown`、`template`、`plugin`、`config`、`release`、`daemon`、`dev`、`cmd/huan`）收敛为高内聚单一职责模块，核心非测试源码从 **177 文件降至 46 文件（-74.0%）**。
3. **100% 功能与可读性保障**：全部命令行子命令及参数（含 `--full`、`--noSnapshot`、`--noCache`、`--verify`、`--known-instability`、`--timings` 等）、Admin/Daemon/SSE/Content API、Desktop 应用、`equiv-check`、多语言构建与全部 `pkg/` 插件契约保持完整，`gofmt -l cmd internal pkg` 输出为空。

### 最终核心非测试 Go LOC 分布（46 文件，总计 15,679 行）

| 包 / 文件 | LOC | 说明 |
| :--- | ---: | :--- |
| `internal/build/`（含 `incremental_engine.go` 1,076、`pipeline.go` 755、`helpers.go` 658、`persistent_inc.go` 555、`markdown_cache.go` 301、`build.go` 278、`multisite.go` 257） | 3,880 | 核心构建管线 + Stage-2 常驻增量 + Stage-3 持久 CLI 增量 |
| `internal/template/template.go` | 1,496 | 模板加载、并发渲染池、Hugo 兼容函数集与流式 `searchExcerpt` |
| `cmd/huan/`（`main.go` 1,069、`build.go` 715） | 1,784 | 全量 CLI 子命令（`build`/`dev`/`daemon`/`deploy`/`release`/`plugin`/`theme`/`toc`/`export`/`list`/`new`/`sync`/`config`/`env`/`version`） |
| `internal/admin/admin.go` | 1,007 | Admin REST API、Token 鉴权、路径封闭、YAML 保留编辑与审计日志 |
| `internal/desktop/desktop.go` | 885 | 桌面端托盘/菜单/窗口/诊断与本地预览运行时 |
| `internal/content/content.go` | 725 | 并行内容加载、ParseCache、Frontmatter、多语言与站点树 |
| `internal/dev/dev.go` | 669 | Dev HTTP 服务、Gate 闸门、LiveReload Hub、RebuildQueue、Watcher |
| `internal/plugin/plugin.go` | 662 | 插件加载器、热重载生命周期、配置 schema 校验 |
| `internal/output/output.go` | 619 | 封闭写盘器、APFS clonefile、Canonify、Minifier、ContentAPI、`llms.txt` |
| `internal/daemon/`（`daemon.go` 545 + `contentindex` 184 + `sse` 150 + `eventbus` 120 + `cache` 99） | 1,098 | 生产守护进程、JIT 缓存、ContentIndex REST API、SSE Hub、EventBus |
| `internal/config/config.go` | 434 | 配置加载、`.env` 隔离插值、多语言配置 |
| `internal/release/release.go` | 387 | 跨平台发布打包与校验和/Manifest |
| `internal/build/snapshot/`（`snapshot.go` 327 + `lock_*.go` 30） | 357 | Header 指纹、目录锁/marker、决策器、`CompareTrees` 对拍 |
| `internal/markdown/markdown.go` | 333 | Goldmark 渲染、数学公式、唯一标题 ID、代码高亮 |
| `internal/equiv/equiv.go` + `cmd/equiv-check/main.go` | 356 | HTML/SEO/AI 三维度等价检查工具 |
| 其余核心包（`pkg/*`、`shortcode`、`i18n/*`、`taxonomy`、`theme`、`observability`、`version`、`image`、`deploy`、`cmd/huan-desktop`） | 1,020 | 公共契约、短代码、多语言审计/检测、分类、主题与可观测性 |
| **合计** | **15,679** | **较 `v0.14.0`（32,094 行）净减 16,415 行（-51.15%）** |

---

## 四、目标 3 & 4：Round-2 隐含不变量修复与 24 项新增属性测试

本轮审计覆盖 `v0.15.0` 全部四大子系统域，针对发现的 30+ 个具体反例完成修复并全部沉淀为 `TestProp_R2_*` 属性测试（15 个 `round2_prop_test.go` 文件）：

| 包 | 修复的关键不变量反例 | 新增 `TestProp_R2_*` 套件 |
| :--- | :--- | :--- |
| `internal/build` | 模板 AST 依赖遗漏 `site`/`$s` 变量/链式表达式；`CloneContextForPagination` 共享 `Scratch` 引发并发竞态；多语言合并在 `cleanPublishDir=false` 或 `outputDir==sourceDir` 时误清目录；`availableTranslationsFromPages` 纳入草稿或漏掉 neutral section；`IncrementalEngine` 随机增改与干净全量等价 | `TestProp_R2_TemplateDepsAST_SiteExpressions`、`TestProp_R2_CloneContextForPagination_IsolatedScratchAndRaceFree`、`TestProp_R2_IncrementalEngine_RandomEditsMatchCleanFull`、`TestProp_R2_MultisiteMerge_NeverWipesSourceOrUncleanPublishDir`、`TestProp_R2_AvailableTranslations_ExcludesDraftsAndIncludesNeutralSections` |
| `internal/build/snapshot` | 外部 `publishDir` 经符号链接指向同一目录时映射到不同快照目录 | `TestProp_R2_Snapshot_DirSymlinkCanonicalization` |
| `internal/output` | 写盘器路径封闭性（拒绝对外符号链接与父目录符号链接逃逸）；只读文件覆写重试与并发写安全性 | `TestProp_R2_Writer_PathConfinementAndSymlinkRejection`、`TestProp_R2_Writer_ReadOnlyOverwriteAndConcurrentSafety` |
| `internal/admin` | `confineToRoot` 阻断悬空符号链接逃逸且允许新根创建；`updateSettings` 原子写入缺失键不丢失原 YAML 注释 | `TestProp_R2_Admin_ConfineToRootBlocksDanglingSymlinksAndAllowsNewRoot`、`TestProp_R2_Admin_UpdateSettingsInsertsMissingKeysAtomically` |
| `internal/content` | `BuildTree` 合成 section 顺序非确定性、cascade 继承与草稿排除；`convertYAMLToMap` 深层 `map[any]any` 与 `map[string]any` 规范化 | `TestProp_R2_BuildTree_DeterministicSectionsCascadeAndDraftExclusion`、`TestProp_R2_ConvertYAMLToMap_NestedStringAndInterfaceMaps` |
| `internal/template` | `mod` 除零、`first`/`last` 越界、`toInt`/`index` 边界与 `resolveSitePath` 路径逃逸；用户模板覆写内置 RSS/Sitemap；`Paginator` 并发 `atomic.Pointer` 无竞态与 `ReadingTime` 下界 | `TestProp_R2_Funcs_SafeModFirstLastToIntIndexAndSitePath`、`TestProp_R2_Loader_UserOverridesRSSAndSitemap`、`TestProp_R2_Context_ConcurrentPaginatorAndReadingTime` |
| `internal/markdown` | 重复标题 ID 冲突未去重；未声明 lexer 的 fence 语言属性未 HTML 转义 | `TestProp_R2_Markdown_UniqueHeadingIDsAndEscapedFenceLang` |
| `internal/shortcode` | 短代码参数单引号/XSS 注入与连字符属性处理 | `TestProp_R2_Shortcode_EscapesXSSSingleQuotesAndHyphens` |
| `internal/taxonomy` | 空 tag 键与同页重复 tag 导致重复入列 | `TestProp_R2_Taxonomy_NonEmptyKeysAndPageDedup` |
| `internal/config` | `.env` 文件隔离加载与 `map[any]any` 移除键规范化 | `TestProp_R2_Config_DotEnvIsolationAndMapAnyAnyRemovedKeys` |
| `internal/i18n/langdetect` | 未配对反引号与多反引号行内代码剥离异常 | `TestProp_R2_Langdetect_StripInlineCodeUnpairedAndMultiTicks` |
| `internal/plugin` | `Reload` 未先校验插件存在导致返回 500 而非 404 及 `.so` 路径封闭性；`ValidateConfig` 报错顺序确定性 | `TestProp_R2_Plugin_ReloadConfinementAndValidateConfigDeterminism` |
| `internal/dev` | `RebuildQueue` 回调 panic 后未复位 `running` 导致 `Wait()` 永久死锁 | `TestProp_R2_RebuildQueue_PanicRecoveryNeverDeadlocks` |
| `internal/daemon` & `contentindex` | `Builder.QueueBuild` 串行队列 panic 恢复防死锁；`ContentIndex` 目录缺失清空旧索引及无 `baseURL` 时 URL 剥离安全 | `TestProp_R2_Daemon_QueueBuildSerializesAndRecoversPanic`、`TestProp_R2_ContentIndex_ClearsOnMissingDirAndStripsURLWithoutBase` |

---

## 五、端到端验证证据

- **格式与静态检查**：`gofmt -l cmd internal pkg` 输出为空；`go vet ./...` 退出码 0；`go build ./...` 退出码 0。
- **主仓全量竞态测试**：`go test -race -count=1 ./...`（含全部本地端口 HTTP/WebSocket/SSE/Admin/Dev/Daemon/Desktop/Diagram-Renderer 测试）—— **30/30 个含测试包 100% PASS，退出码 0**。
- **6 个独立插件模块竞态测试**：`plugins/{cloudflare,ebook-exporter,html-injector,image-pipeline,seo-injector,sitemap-enhancer}` —— **6/6 独立模块 100% PASS，退出码 0**。
- **2,500 页基准验证**：Stage-3 跨进程 CLI 增量 **1.81–3.00 ms**（**136x–317x**），Stage-2 常驻增量 **0.105–2.79 ms**（**146x–5,445x**），零退化。
