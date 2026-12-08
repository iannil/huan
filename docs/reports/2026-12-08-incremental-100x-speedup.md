# Goal 1 报告：增量构建 ≥100 倍提速与冷构建并行优化

> **日期**：2026-12-08  
> **环境**：Apple M5 Max (`darwin/arm64`, 18 logical CPUs, APFS)，Go 1.27.3  
> **基准规模**：2,500 篇真实结构中英文 Markdown（`posts` 2,000 篇 + `books` 500 篇、8 个中英文标签、`<!--more-->` 摘要、代码块、分页 `paginate=20`、RSS、Sitemap、静态 CSS）

---

## 1. 架构升级总结

### 1.1 Stage-2（Plan B）常驻依赖增量引擎（`internal/build/incremental_engine.go`）
此前 `huan` 的 Stage-1（Plan C）增量模式依赖 `snapshot.Session` 在写入端通过内容哈希跳过未变更文件的磁盘写入，但每次单文件改动仍需重新遍历/加载/构建整棵站点树并重渲染全部 2,500 个页面（耗时 **266–408 ms**）。

新引入的 `build.IncrementalEngine` 在首次完整构建后常驻内存状态，并在编辑到来时严格按最小影响面执行：
1. **单文件解析与拓扑门禁（Fail-Closed）**：仅读取变更的 Markdown / 静态文件；在修改任何常驻状态之前，先校验 `metadataTopologyEqual`（`Slug/Date/Lastmod/Weight/Draft/PublishDate/ExpiryDate/Hidden/Build/Cascade/Sitemap/Tags/Keywords`）。凡涉及结构、模板、配置、新增/删除或非增量插件的变更，自动 Fail-Closed 回退到干净的完整构建。
2. **精确受影响集合追踪**：
   - 仅改正文（`<!--more-->` 之后）：仅重渲染目标页面 HTML（+ 可选 Markdown Mirror），零聚合页渲染。
   - 改标题/摘要/描述：仅重渲染目标页 + 祖先 Section HTML/RSS + 精确包含该页的单个首页分页（`index.html` 或 `page/N/index.html`）+ 首页 RSS + 该页关联的 Tag 页/RSS，且所有受影响聚合页通过 `sync.WaitGroup` 并行渲染（隔离 `Scratch` / `Data` 副本，`-race` 零竞态）。
   - `ai.contentAPI: true`：`sectionAPICache` 预缓存各 Section 已按 `json.MarshalIndent` 格式化的条目字节块，单页更新仅以 $O(1)$ 重新编码单个条目并原位拼接输出，与全量构建字节级一致。
   - 静态文件变更：直接单文件原子写入对应输出路径。
   - `IncrementalPostBuildHook` 插件仅对实际写入的精确 `OutputDelta.Changed` 列表执行。
3. **接入生产路径**：
   - `build.Options.Engine`：单语 `BuildSite` 完成时零额外成本捕获常驻状态。
   - `cmd/huan/dev_rebuild.go` & `cmd/huan/dev.go`：`devRebuilder` 接入 `Engine.TryIncremental(paths)`；`--noSnapshot` 时保持原全量目录交换行为；原子 swap 后自动 `RebindOutputDir`。
   - `internal/daemon/builder.go`：`Builder.IncrementalBuild` 优先走 `Engine.TryIncremental(changedFiles)`，按精确 `AffectedURLs` 失效 `JITCache`，仅在 `api/` 变更时重载 `ContentIndex`。

### 1.2 冷构建路径并行化
- `internal/content/load.go`：`LoadDirWithCache` 由串行 `filepath.Walk` 改为 `filepath.WalkDir` + `GOMAXPROCS` 并行读取/哈希/解析，并在有序后处理阶段严格保留 `observe` 顺序、部分结果返回与 `ParseCache` 命中/错失统计语义。
- `internal/build/pipeline_feeds.go`：`renderPaginatedHome` 将 `/page/2/`..`/page/N/` 首页分页由串行改为 `workerCount()` 并发渲染。

---

## 2. 实测基准数据（`go test -run=^$ -bench='Benchmark(Baseline|Stage2)' -benchmem -benchtime=2s ./internal/build`）

| 基准场景（2,500 页，单文件编辑） | 耗时 (`ms/op`) | 相对优化前 Stage-1 (`408.2 ms`) | 相对优化后 Stage-1 (`265.8 ms`) | 相对冷全量 (`700.2 ms`) | 内存分配 (`B/op`) | 分配次数 (`allocs/op`) |
|---|---:|---:|---:|---:|---:|---:|
| Baseline：原 Stage-1 快照增量（优化前） | 408.21 ms | 1.0x | — | 1.7x | — | — |
| Baseline：Stage-1 快照增量（含并行加载/分页） | 265.84 ms | 1.5x | 1.0x | 2.6x | 262.7 MB | 831,025 |
| Baseline：冷全量构建 2,500 页 | 700.22 ms | — | — | 1.0x | 302.1 MB | 4,164,940 |
| **Stage-2：单页正文编辑** | **0.278 ms** | **1,467x** | **955x** | **2,517x** | **380 KB** | **330** |
| **Stage-2：单页正文编辑（开启 `contentAPI`）** | **0.264 ms** | **1,544x** | **1,005x** | **2,648x** | **380 KB** | **329** |
| **Stage-2：单页标题 + 摘要 + 正文编辑** | **1.648 ms** | **248x** | **161x** | **425x** | **3.25 MB** | **45,863** |
| **Stage-2：单静态 CSS 文件编辑** | **0.110 ms** | **3,706x** | **2,413x** | **6,356x** | **8.3 KB** | **80** |

---

## 3. 正确性与并发验证

- **字节级等价证明**：`TestIncrementalEngine_ByteForByteEqualsCleanFull` 覆盖正文编辑、标题+摘要编辑（开启 `contentAPI`、`llmsTxt`、`markdownMirror`）、静态 CSS 编辑、以及标签结构变更回退全量 4 个连续阶段，每阶段输出经 `snapshot.CompareTrees(incOut, cleanOut, nil)` 验证 **0 文件差异、0 字节差异**。
- **竞态检测**：`go test -race` 全量通过 `internal/build/...`、`internal/content/...`、`internal/daemon/...`（非 loopback）、`cmd/huan/...`（非 loopback）。
