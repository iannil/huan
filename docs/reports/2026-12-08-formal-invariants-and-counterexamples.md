# huan 全库隐含不变量形式化证明与反例报告

> **阶段**：四阶段工程改造 · 第 1 阶段（目标 4：找出所有隐含不变量，形式化证明或找出反例）
> **基线**：`v0.14.0`（commit `ffdcbdd`）· `go1.27.3 darwin/arm64` · macOS APFS
> **时间**：2026-12-08 14:02+08:00
> **可执行证人套件**：9 个 `//go:build counterexamples` 测试文件，**37/37 个关键反例已通过 `go test -tags counterexamples` 及 `-race` 实证复现**（默认 `go test ./...` 零回归影响）

---

## 1. 执行摘要

对 `huan` 全部核心子系统（`internal/build/snapshot`、`internal/output`、`internal/build`、`internal/content`、`internal/markdown`、`internal/shortcode`、`internal/taxonomy`、`internal/dev`、`internal/daemon`、`internal/admin`、`internal/template`、`internal/config`、`internal/i18n`、`internal/plugin`、`internal/theme`、`pkg/plugin` 及 4 个内置增量插件）进行了代码级隐含不变量提取与形式化审计，共提炼 **42 条核心隐含不变量**：

| 结论 | 数量 | 说明 |
|---|---:|---|
| **形式化证明成立（Proved）** | **13** | 给出明确前置条件与证明草图（含 1 条初判疑似反例经实测证伪后确认成立：`INV-C1a` Go typed-nil 保护） |
| **证伪 / 存在反例（Refuted）** | **29** | 共定位 **80+ 具名反例**，其中 **37 个高危/代表性反例**已写成可执行 Go 测试并实证通过 |

### 1.1 严重安全与数据完整性反例（Top 15）

| 编号 | 级别 | 子系统 | 精确位置 | 失效后果 | 实证测试 |
|---|---|---|---|---|---|
| **A1b** | **CRITICAL** | Admin Media | `internal/admin/media.go:119-145` | `POST /admin/api/media` 的表单字段 `dir` 未校验，可写任意路径（含 `.svg`） | `TestCE_AdminMediaUploadPathTraversal` ✅ |
| **A1a** | **CRITICAL** | Admin Content | `internal/admin/content.go:114-141` | `POST /admin/api/content` 的 JSON `section`/`filename` 绕过 `ServeMux`，可在任意目录 `MkdirAll` 并写 `.md` | `TestCE_AdminContentCreatePathTraversal` ✅ |
| **A2-bind** | **CRITICAL** | Admin Auth | `internal/admin/auth.go:54-63` | `isLoopback("") == true` 放行 `requireToken: false`，但 `net.Listen(":port")` 绑定全网卡 `0.0.0.0`/`::` | `TestCE_AdminEmptyBindPassesCheckBindSafety` ✅ |
| **CE-3** | **CRITICAL** | Snapshot / Output | `internal/build/snapshot/verify_disk.go:138-155` | `owned` 分支遮蔽 `!d.IsDir()`，已归属文件被换成外部目录符号链接时不回退全量，后续写盘逃逸出 `publishDir` | `TestCE_OwnedPathReplacedBySymlinkNotFlaggedForeign` ✅ |
| **V8** | **CRITICAL** | Taxonomy / Content | `internal/taxonomy/taxonomy.go:163-178`, `content/tree.go:506-515` | `tags: ["../../pwned"]` 与 `slug: "../../pwned"` 逃逸出 `publishDir` 写文件 | `TestCE_TagAndSlugPathTraversalWritesOutsidePublishDir` ✅ |
| **CE-1** | **CRITICAL** | Snapshot | `internal/build/snapshot/session_scan.go:52-68` | 增量构建中「目录 → 普通文件」形态切换必触发 `ENOTDIR != fs.ErrNotExist`，构建直接崩溃 | `TestCE_DirToFileMorphingCrashesRemoveStale` ✅ |
| **CE-2** | **CRITICAL** | Snapshot (APFS) | `internal/build/snapshot/session_scan.go:367-382, 506` | APFS 上大小写碰撞的同批产出键（`a/Foo.txt` + `a/foo.txt`）在删掉其一后静默输出已删文件的内容 | `TestCE_APFSCaseCollidingProducedKeysCorruptContent` ✅ |
| **V1** | **CRITICAL** | Build Cache | `internal/build/cache/content.go:66-72` | `ContentCache.GetOrLoad` 在 `RLock()` 下调用 `c.lru.MoveToFront` 并发修改双向链表 | `TestCE_ContentCacheRLockConcurrency` (`-race` 命中) ✅ |
| **V4 / V5 / G3e** | **CRITICAL** | Content / Build / Daemon | `content/load.go:33`, `build/build.go:427-464`, `daemon/builder.go:380,412` | 3 条独立草稿泄露链路：YAML 注释 `---` 提前截断丢弃 `draft: true`；`IncrementalRender` 漏掉 `shouldRender`；`RenderPageJIT` 硬编码 `IncludeDrafts: true` | `TestCE_FrontmatterDelimiterInjectionLeaksDraft` / `TestCE_IncrementalRenderLeaksDrafts` / `TestCE_DaemonJITServesUnpublishedDraftWhenBuildDraftsFalse` ✅ |
| **V6** | **CRITICAL** | Build | `internal/build/build.go:269`, `pipeline_setup.go:42-46` | 纯渲染单页的 `RenderPage` 调用 `cleanPublishDir()`，直接清空整个 `OutputDir` | `TestCE_RenderPageWipesOutputDir` ✅ |
| **V2 / V3** | **CRITICAL** | Shortcode / Markdown | `shortcode/shortcode.go:57`, `markdown/renderer.go:504-507` | 短代码正则 `[^>/%]*?` 禁止 `/`（所有带路径/URL 的短代码失效）；Emoji 展开反向守卫 `len(protected) == 0` 导致无代码页全部不展开 | `TestCE_ShortcodeForbidsSlashAndBreaksOnInline` / `TestCE_EmojiSkippedWhenNoCodeBlock` ✅ |
| **D3a** | **HIGH** | Dev LiveReload | `internal/dev/livereload.go:86, 117-133` | 断连关闭通道与 `broadcast` 无锁快照并发发送，触发未捕获 `panic: send on closed channel` 击溃 `huan dev` | 代码轨迹精确确认 |
| **G2a** | **HIGH** | Daemon DAG | `internal/daemon/dag/graph.go:291-350` | `OrderByDependency` 输入含重复已知路径时持 `RLock` 进入 100% CPU 死循环 | `TestCE_DAGOrderByDependencyInfiniteLoopOnDuplicate` ✅ |
| **T6-A** | **HIGH** | Template | `internal/template/funcs.go:1296-1308` | `compare` 用 `%v` 转字符串字典序比较：`gt 10 2 == false`、`eq (add 999999 1) 1000000 == false`、`eq nil "<nil>" == true` | `TestCE_CompareLexicographicBreaksNumericOrder` ✅ |
| **SM-1 / DR-2** | **HIGH** | Plugins | `plugins/sitemap-enhancer/plugin.go:215-226`, `plugins/diagram-renderer/extract.go:21-22` | `sitemap-enhancer` 重写时抹除全部 `hreflang`/`xmlns:xhtml`；`diagram-renderer` 正则跨块吞删正文 | `TestCE_SitemapEnhancerStripsHreflang` / `TestCE_DiagramRendererHighlightRegexDeletesProse` ✅ |

### 1.2 历史遗留谜题破解：`2026-11-28` 报告中「`written=4` 却只找到 3 个新 mtime 文件」

`docs/reports/2026-11-28-incremental-build-snapshot-verification.md` 记录无改动增量构建时 `written=4`，但按文件修改时间只找到 3 个 `en/general/paper/**/index.html`。本次形式化审计定位到精确根因：

1. 在 macOS APFS 上，`output.Writer.copyAtomic`（`internal/output/recorder.go:315-373`）调用 `unix.Clonefile(src, tmp, 0)`（`internal/output/copyclone_darwin.go:11`）后再 `os.Rename(tmp, dst)`；**APFS `clonefile(2)` 保留源文件的历史 `mtime`**。
2. 当 `ai.llmsTxt: true` 且存在 `static/en/llms.txt` 时（`pipeline_write.go:72` 注释显式提及此模式）：
   - `renderAIOutputs` 先以 `SourceCore` 写出 `en/llms.txt`（因为上次快照记录其为 `SourceStatic`，`skippableLocked` 判为类型不匹配 → 写盘并标记 `rec.written = true`）；
   - `copyStatic` 随后将 `static/en/llms.txt` 覆盖写入 `en/llms.txt`（因 `rec.written == true` 必须再写），通过 `clonefile` 将 `docs/en/llms.txt` 的 `mtime` **回拨为源静态文件的历史时间戳**。
3. 另外 3 个是 `.html`，后续被 `seo-injector`/`html-injector` 重新写盘刷新了 `mtime`；而 `en/llms.txt` 是 `.txt` 不经过 HTML 插件，因此 `Stats().Written == 4` 但按最近 `mtime` 只能查到 3 个文件。

---

## 2. 域一：快照增量与输出写盘（`internal/build/snapshot`, `internal/output`, `cmd/huan/build_*.go`）

### 2.1 已证明成立的不变量

| 编号 | 形式化表述 | 源码位置 | 证明草图 |
|---|---|---|---|
| **INV-S0a** | **写盘前观测完备性**：无论 `CheckCore` 返回 `write=true` 还是 `false`，`CanonifyOptions.OnRewrite`（资产门禁采集）与 `Minify` 均已对当前内容执行完毕 | `internal/output/writer.go:80-88` | `Write` 线性顺序为 `Minify` → `Canonify`（触发 `OnRewrite`）→ `sha256` → `CheckCore`。跳过写盘分支在 `CheckCore` 之后，因此不丢失任何资产引用记录。 |
| **INV-S0b** | **单路径写失败必作废快照**：`Writer.Write`/`WriteBytes`/`WriteBytesPath`/`CopyStatic` 任一 I/O 错误（即使调用方丢弃返回值）均阻止 `Finish` 保存快照 | `internal/output/recorder.go:61-88`, `pipeline_incremental.go:133-145` | 所有写盘错误路径统一调用 `recordPathFailure`/`recordFailure`，既递增 `w.failures` 又调用 `recorder.WriteFailed`（置 `s.hookFailed = true`）。`Finish` 检查 `s.hookFailed` 并拒绝 `snap.Save`。 |
| **INV-S0c** | **单进程崩溃恢复性（`in-progress` 标记）**：在唯一锁目录前提下，打开会话后若发生 panic/SIGKILL/构建错误，磁盘必残留 `in-progress` 使下次退回全量 | `snapshot/session.go:154, 342-348`, `cmd/huan/build_snapshot.go:325-331` | `MarkInProgress` 先于一切写盘执行；`finishSnapshot` 用 `recover()` 捕获 panic 并转错误传入 `Finish`；`ClearInProgress` 仅在 `snap.Save` 返回 `nil` 后执行（注：掉电级别仍缺父目录 `fsync`）。 |

### 2.2 已证伪的不变量与反例

1. **INV-S1（键到 inode 单射）**：$\forall k_1 \neq k_2 \in \mathrm{dom}(\text{produced}) \cup \mathrm{dom}(\text{derived}),\; \mathrm{inode}(k_1) \neq \mathrm{inode}(k_2)$
   - **状态：证伪（CE-2，已实证 `TestCE_APFSCaseCollidingProducedKeysCorruptContent` ✅）**
   - 位置：`internal/build/snapshot/session_scan.go:367-382, 506`、`internal/output/writer.go:343-350`。
   - 反例：APFS 上 Build 1 依次产出 `a/Foo.txt` (`"AAA"`) 与 `a/foo.txt` (`"BBB"`)，磁盘仅存一个 inode（拼写 `a/Foo.txt`，内容 `"BBB"`），`ScanAfterHooks` 对两键分别打开同一 inode 均记录 `FinalHash = H("BBB")`。Build 2 仅产出 `a/Foo.txt` (`"AAA"`)，`VerifyDisk` 信任 `a/Foo.txt`，`CheckCore` 命中 `CoreHash == H("AAA")` 直接跳过写盘，`RemoveStale` 对 `a/foo.txt` 触发别名保护保留文件——最终构建零报错却在 `a/Foo.txt` 静默输出已删除文件的 `"BBB"`。
2. **INV-S2（文件 ↔ 目录形态切换等价性）**
   - **状态：双方向证伪（CE-1 & CE-4，已实证 `TestCE_DirToFileMorphingCrashesRemoveStale` ✅、`TestCE_FileToDirMorphingDropsDeltaRemoved` ✅）**
   - **目录 → 文件（CE-1）**：`Writer.emitReplacingStaleDir` 成功删除旧目录 `foo/` 并写出普通文件 `foo`；随后 `LangSession.RemoveStale()`（`session_scan.go:52, 66`）对旧键 `foo/index.html` 执行 `os.Lstat` 返回 `syscall.ENOTDIR`，而 `errors.Is(syscall.ENOTDIR, fs.ErrNotExist) == false`，导致构建直接崩溃。
   - **文件 → 目录（CE-4）**：`ensureDirRecorded` 删掉旧普通文件 `foo` 并建目录 `foo/`；随后 `RemoveStale()`（`session_scan.go:54-56`）见 `info.IsDir()` 直接 `continue`，跳过向 `removed` 与 `Delta().Removed` 追加 `"foo"`，导致依赖 `delta.Removed` 清理派生文件的插件永久遗留孤儿 `SourceDerived` 文件。
3. **INV-S3（发布目录封闭性与非常规文件拒收）**
   - **状态：证伪（CE-3，已实证 `TestCE_OwnedPathReplacedBySymlinkNotFlaggedForeign` ✅）**
   - 位置：`internal/build/snapshot/verify_disk.go:138-155`。
   - 反例：已归属文件 `posts/a` 被外部替换为指向 `/tmp/outside` 的符号链接。`scanPublishDir` 先命中 `case owned:`（置 `untrusted`）而遮蔽了 `case !d.IsDir():`（`foreign = true`），若占比 ≤20% 仍走增量模式；当本次构建改为产出 `posts/a/index.html` 时，`os.MkdirAll` 跟随符号链接，将文件直接写出到 `/tmp/outside/index.html`（逃逸出 `publishDir`）。
4. **INV-S4（`output.Writer` 并发写与目录缓存一致性）**
   - **状态：证伪（CE-5）**
   - 位置：`internal/output/recorder.go:438-446`、`internal/output/writer.go:132-138, 318`、`recorder.go:305`。
   - 反例：`Write("foo")` 与 `Write("foo/new.html")` 落在不同 `pathMutex` 桶；前者通过 `StalePath("foo")` 检查后、执行 `os.RemoveAll("foo")` 前，后者完成写入并缓存 `w.dirs["foo"]`，随即被 `RemoveAll` 静默删除；同时 `ensureDir` 在不持 `staleMu` 下 `w.dirs.Store` 可被删除竞态毒化；`copyFile`/`copyDirect` 均 `defer out.Close()` 丢弃关闭期刷盘错误。
5. **INV-S5（多语言所有权隔离）**
   - **状态：证伪（CE-6a~d）**
   - 位置：`internal/build/snapshot/session.go:426-450`、`session_scan.go:339-346, 475`。
   - 反例：默认语言 `zh-cn` 写入 `en/foo.html` 触发插件生成派生文件 `en/diagrams/d1.svg`，`zh-cn` 的 `walkOutput` 跳过 `en/`，随后 `en` 在增量模式下不清空 `en/` 并将其收编为 `SourceDerived`，而 `strandedCrossLangLocked` 仅查 `s.produced` 不查 `s.derived`，永久污染快照（Linux/macOS 均复现）；APFS 上 `EN/` 与 `en/` 大小写别名绕过 `ownerLocked` 大小写敏感前缀匹配导致 `en` 跳过写盘输出旧内容。
6. **INV-S6（临时文件命名空间与用户产出不相交）**
   - **状态：证伪（CE-7，已实证 `TestCE_TempPrefixUserFileDeletedAfterHashing` ✅）**
   - 位置：`internal/build/snapshot/session_scan.go:367-386, 478-481`。
   - 反例：用户静态/核心产出 `.huan-tmp-notes.txt` 在第 1 步 `producedJobs()` 被正常哈希记录，紧接着第 2 步 `walkOutput()` 见前缀 `.huan-tmp-` 不查 `s.produced` 直接 `os.Remove`，磁盘丢失文件而 `snapshot.bin` 仍谎称存在。
7. **INV-S7（mtime 安全窗口、`clonefile` 等价性与多写者计账）**
   - **状态：证伪（CE-11）**
   - 位置：`session_scan.go:764-774`、`output/recorder.go:210-238, 291-331`。
   - 反例：宿主机 NTP 回拨或共享盘时钟落后 >2s 击穿 `forgetRacyMtimes`；`copyFileRecorded` 分三次打开 `src`（`Stat`/`hashFile`/`copy`）存在 TOCTOU；`0444` 静态文件被覆盖时全量（`copyDirect` → `os.Create` 报 `EACCES`）与增量（`copyAtomic` → `os.Rename` 成功）行为分叉。
8. **INV-S8（快照锁跨别名互斥与 `--verify` 持锁）**
   - **状态：证伪（CE-9a~d）**
   - 位置：`snapshot/snapshot.go:101-131`、`cmd/huan/main.go:97-105`、`build_verify.go:183-195`、`session.go:149-163`。
   - 反例：`snapshot.Dir` 未做 `EvalSymlinks`，经符号链接或 APFS 外部大小写别名指向同一物理发布目录时会获取两把不同的锁；`--verify` 在释放快照锁后才执行干净构建与 `CompareTrees` 并在无锁下写 `in-progress`。
9. **INV-S9（`CompareTrees` / `--verify` 判定完备性）**
   - **状态：证伪（CE-8，已实证 `TestCE_CompareTreesPresenceOnlyIgnoresKindMismatch` ✅）**
   - 位置：`internal/build/snapshot/compare.go:170-180`、`cmd/huan/build_verify.go:146-154`。
   - 反例：`presenceOnly` 豁免路径在一侧为普通文件、另一侧为符号链接或 FIFO 时直接落入 `case presenceOnly:` 返回 `Verify: OK`；此外 `--verify` 复用主构建已带状态的 `env.reg`/`env.themeMgr`。
10. **INV-S10（错误传播与增量 `Present` 一致性）**
    - **状态：证伪（CE-10a~c）**
    - 位置：`session_scan.go:339-346`、`pipeline_incremental.go:133-145, 188-194`、`pipeline_feeds.go:40-177`。
    - 反例：`Delta().Changed` 漏判 `rec.failed` 向插件喂入写失败路径；`sitemap`/`terms`/`search`/`markdown mirror` 渲染或读盘失败不递增 `p.result.Errors` 导致不完整快照被保存；APFS 上 `Present` 大小写敏感而全量 `os.Stat` 不敏感，导致同一站点全量过而增量报缺失资产。

---

## 3. 域二：构建管线、缓存、内容、Markdown、Shortcode 与 Taxonomy

### 3.1 已证明成立的不变量

| 编号 | 形式化表述 | 源码位置 | 证明草图 |
|---|---|---|---|
| **INV-B0a** | **`ParseCache` 新鲜度与不可变隔离**：每次加载均反映磁盘当前字节，修改返回 `*content.Page` 永不污染缓存或后续加载 | `internal/content/parse_cache.go:62-154`, `load.go:169-242` | `LoadDirWithCache` 每次必先 `os.ReadFile` + 全字节 `sha256` 再查表，杜绝同 mtime/同大小/inode 复用陈旧命中；`put`/`get` 深拷贝结构体及 `Tags`/`Keywords` 并 `strings.Clone` 所有字符串（核查 `content.Page` 与嵌套配置无其他引用字段）。 |
| **INV-B0b** | **`MarkdownCache` 内存容量上界与磁盘抗截断安全**：`c.bytes <= c.maxBytes` 恒成立，磁盘部分写入/损坏只降级为 miss | `internal/build/markdown_cache.go:132-166`, `markdown_disk.go:245-347` | 每条记录 `size >= 512 > 0`，超限条目拒收，循环淘汰前必满足 `c.bytes > 0` 故 `lru.Back() != nil`；磁盘经临时文件原子 `Rename`，读取校验常规文件、精确长度、魔数 `"HUANMD01"`、32B id 与完整载荷 SHA-256。 |
| **INV-B0c** | **`DefaultPageSort` 非 nil 严格弱序** | `internal/content/tree.go:403-431` | `(weight == 0, weight)` 升序 → `Date` 降序 → UCA `collate.Collator` → 字节序 `RelPath`，均为全序/严格弱序的字典序复合，满足非自反、不对称、传递与等价传递性。 |

### 3.2 已证伪的不变量与反例

1. **INV-B1（`MarkdownCache.Clear()` 失效完备性与键纯函数性）**
   - **状态：证伪（M2，已实证 `TestCE_MarkdownCacheClearDoesNotClearDiskTier` ✅）**
   - 位置：`internal/build/markdown_cache.go:65-76, 88-116`、`pipeline.go:512-525`。
   - 反例：`Clear()` 仅清空内存 map/LRU，未清磁盘层；下次 `get(k)` 穿透到磁盘层命中旧值并回填内存。另 `<!--more-->` 摘要直接切未展开短代码的 `pg.RawContent`；`cfg.SummaryLen`/`HasCJKLang`/`EnableEmoji`/`Renderer.Unsafe` 均被硬编码忽略且未入缓存键。
2. **INV-B2（`ContentCache` 并发安全、新鲜度与多语言键隔离）**
   - **状态：全部三项证伪（V1 / C2a~c，已实证 `TestCE_ContentCacheRLockConcurrency` `-race` 命中 ✅）**
   - 位置：`internal/build/cache/content.go:66-72`、`pipeline.go:306-314, 349-355`。
   - 反例：`GetOrLoad` 在 `RLock()` 下调用 `c.lru.MoveToFront` 并发改写双向链表；`entry.mtime` 存而不用；多语言同名 sidecar 共享去语言后缀的 `RelPath` 互相覆盖。
3. **INV-B3（`JITRenderFast` 与 `RenderPage` 正确性及非破坏性）**
   - **状态：证伪（V6 & V9，已实证 `TestCE_RenderPageWipesOutputDir` ✅）**
   - 位置：`internal/build/build.go:269`、`jit.go:27-44, 99`、`jit_fast.go:36-102`、`pipeline_setup.go:42-46`。
   - 反例：`RenderPage` 及 `cache==nil` 时的 `RenderPageWithCache` 调用 `setupTemplatesAndWriter()` → `cleanPublishDir()` 清空整个 `OutputDir`；`JITRenderFast` 在每次缓存未命中时因 `LoadPageFromFrontmatterData` 未填 `pg.Kind` 必报 `no template` 失败，命中时无锁就地改写共享 `pg.Content` 且零值 `SiteContext` 缺 `Language`；`ResolveSourceFromURL` 对根页/叶束错配且允许 `../` 逃逸 `content/`。
4. **INV-B4（草稿、定时发布、过期与 `build.*`/`cascade.*` 隔离边界）**
   - **状态：证伪（V4、V5、V11，已实证 `TestCE_FrontmatterDelimiterInjectionLeaksDraft` ✅、`TestCE_IncrementalRenderLeaksDrafts` ✅）**
   - 反例：
     - `content/load.go:33`：`bytes.Index(data[3:], "---")` 匹配 YAML 注释中的 `# ---`，截断 frontmatter 使 `draft: true` 落入正文被公开发布。
     - `build/build.go:427-464`：`IncrementalRender` 漏掉 `shouldRender(pg)`，将草稿/未来/过期/`build.render: never` 页面写出到磁盘。
     - `content/tree.go:69-111`：纯草稿子目录自动合成非草稿 section 页并发布至 HTML/RSS/sitemap。
     - `build/inputs.go:94-107`：`availableTranslationsFromPages` 不过滤草稿，泄漏草稿译文 `hreflang`。
     - `template/context.go:573-665` 与 `taxonomy/taxonomy.go:35-101`：未来/过期文章泄漏到全部列表/RSS/sitemap/标签页；`build.list: never`/`render: never` 泄漏到 `sitemap.xml` 与 `/api/{section}.json`；`cascade.build.render` 与 `cascade.sitemap.disable` 解析后从未继承。
5. **INV-B5（多语言并行安全与目录清理安全）**
   - **状态：证伪（V7 / L1~L4）**
   - 位置：`internal/build/multisite.go:104-142, 181-238, 295-327`、`pipeline_write.go:66`、`content/data.go:67-83`。
   - 反例：并行模式 `mergeStagedLanguageOutputs` 无条件 `os.RemoveAll(finalDir)`（忽略 `CleanPublishDir=false` 与 `OutputDir == SourceDir`），且多语言 goroutine 并发竞态写入共享 `opts.PipelineCache`；串行模式下嵌套前缀语言（`/en/fr` 先于 `/en`）被后者清空；`StaticRoot` 末尾斜杠未统一导致 `static/en/*` 复制两份；`LanguageConfig.ContentDir` 未实现；`convertYAMLToMap` 不递归 `map[string]interface{}`。
6. **INV-B6（资产门禁完备性与无误报）**
   - **状态：证伪（V14 / A1）**
   - 位置：`internal/build/asset_gate.go:31-125`、`internal/output/canonify.go:27-235`。
   - 反例：误报 HTML 注释、内联 `<script>` 模板字符串、`data-src`/`data-href` 及跨语言 `.txt`/`.xml` 链接；漏报 CSS `url(...)`、`srcset`/`poster`/`og:image`、单引号/大写属性、`absURL`、空 `BaseURL` 及 `/../` 越界路径。
7. **INV-B7（`BuildTree` 确定性、摘要/字数、Markdown 渲染、Math 与 Shortcode）**
   - **状态：证伪（V2、V3、V10、V16，已实证 `TestCE_ShortcodeForbidsSlashAndBreaksOnInline` ✅、`TestCE_EmojiSkippedWhenNoCodeBlock` ✅、`TestCE_SummaryBlockAndCommentCorruption` ✅、`TestCE_MathBlockSwallowsDocumentAfterQuotedClose` ✅）**
   - 反例：
     - `content/tree.go:78-111, 257-281`：遍历 `topLevelDirs`/`sectionMap` 依赖 Go 随机 map 迭代顺序致 `sitemap.xml` 非确定性；存在 `content/_index.md` 时 `homePage.RegularPages` 恒空（首页 RSS 为空）；无 `_index.md` 时循环读尚未填充的 `site.Sections` 为死代码。
     - `shortcode/shortcode.go:57, 102-105, 159-162`：正则 `[^>/%]*?` 禁止 `/` 使内置 `img`/`audio` 路径参数全部失败；遇行内或未知短代码直接 `break` 中断后续全部短代码。
     - `markdown/renderer.go:504-507, 380-409`：`expandEmojiShortcodes` 的 `if len(protected) == 0 { return s }` 反向守卫使所有无代码页跳过 Emoji 展开；`rewriteHeadingIDs` 对 `# Foo`/`# Foo`/`# Foo-1` 生成重复 `id="foo-1"`；fence 语言未转义可属性注入。
     - `markdown/math.go:135-162`：顶层 `$$` 后遇引用块 `> $$` 时，前瞻剥离 `>` 判可闭合，但 `Continue` 不剥离 `>`，导致吞掉全文至 EOF。
     - `build/summary.go:18-103, 150-196, 318-332`：`TruncateHTMLToBlockBoundary` 遗留未闭合 `<blockquote>`/`<div>`/`<li>`；`TruncateHTMLByWords` 对注释输出 `</!-->`；`StripHTMLTagsForSummary` 遇未闭合 `<` 吞掉余文。
8. **INV-B8（输出路径封闭性 & 目录原子交换 `SwapBuildDir`）**
   - **状态：证伪（V8 & V12，已实证 `TestCE_TagAndSlugPathTraversalWritesOutsidePublishDir` ✅、`TestCE_SwapBuildDirCrashWindowUnrecoverable` ✅）**
   - 反例：`tags: ["../../escaped-tag"]` 与 `slug: "../../escaped-slug"` 写出到 `publishDir` 之外；`SwapBuildDir` 在第一次 `Rename(live, live.old)` 后崩溃会导致下次先 `RemoveAll(live.old)` 销毁唯一备份再对缺失 `live` 报 `ENOENT` 永久无法恢复，且尾斜杠触发 `EINVAL`、跨设备无 `EXDEV` 回退。
9. **INV-B9（`renderPages` 并发数据隔离）**
   - **状态：证伪（V13 / P1）**
   - 位置：`internal/build/pipeline_render.go:32-70`、`template/context.go:669-675`、`build/context.go:78`。
   - 反例：并发渲染中 section goroutine 无锁写 `ctx.Data` 与 `ctx.paginatorCache`，子页 goroutine 可并发读取；`CloneContextForPagination` 浅拷贝共享 `homeCtx.Scratch` 导致状态跨 `/`、`/page/2/`、`search.json` 污染。

---

## 4. 域三：开发服务、守护进程、DAG、JIT 缓存、ContentIndex、SSE 与管理后台

### 4.1 已证明成立的不变量

| 编号 | 形式化表述 | 源码位置 | 证明草图 |
|---|---|---|---|
| **INV-D0a** | **`Gate.wait` 独立唤醒活性与有界等待**：每次状态变更均唤醒全部等待者，无丢失唤醒，总等待不超过 `maxWait` | `internal/dev/gate.go:59-171` | 所有写操作持 `g.mu` 更新 `(state, gen, err)` 后 `close(g.changed)` 并重建通道；`wait` 在 `g.mu` 内快照 `(state, err, changed)`，解锁后的任何跃迁必关闭该精确通道；`timer` 在循环外单次分配，总耗时受 `maxWait` 严格约束。 |
| **INV-D0b** | **`ContentIndex` 分页防整数溢出与排序稳定性**：对任意 `int` 的 `Page`/`Limit` 永不溢出或切片越界；同日期条目保序 | `internal/daemon/contentindex/index.go:152-213, 254-260` | `Page ∈ [1, 100000]`、`Limit ∈ [1, 50]`，乘积上界 `4,999,950 < 2^31-1`；下界/上界夹紧保证 `0 <= start <= end <= len(matched)`；插入排序仅在严格 `<` 时交换，严格稳定。 |
| **INV-D0c** | **`SSEHub` 通道无 send-on-closed panic 与连接上限** | `internal/daemon/sse/hub.go:60-101` | `Broadcast` 持 `RLock` 非阻塞发送，`unregisterClient` 持 `Lock` 从 map 删除且从不 `close(ch)`；`registerClient` 在 `Lock` 内原子检查 `len(h.clients) >= maxClients`。 |
| **INV-D0d** | **`ChannelBus` 订阅表切片无竞态** | `internal/daemon/eventbus/bus.go:52-113` | `Publish` 持 `RLock` 遍历并复制 `handler`/`id` 后起 goroutine，`Unsubscribe` 持 `Lock` 修改，无并发切片读写竞态。 |
| **INV-D0e** | **`OrderByDependency` 在无重复无环输入上的正确性与终止性** | `internal/daemon/dag/graph.go:281-355` | 有限无环图中每轮必存在至少一个出度为 0 的未渲染节点，每轮 `len(result)` 严格递增 ≥1，至多 `|V|` 轮终止且依赖先于被依赖节点。 |

### 4.2 已证伪的不变量与反例

1. **INV-D1（`dev` 请求读写隔离与活性）**
   - **状态：证伪（D1a~b、D2a~b）**
   - 反例：`Gate.Middleware`（`gate.go:175-199`）放行后不追踪在途读请求，原地增量覆写或 `SwapBuildDir` 窗口内可导致响应截断或 404；持续高频保存（<400ms 防抖）可致 `Gate` 永久 `gateClosed` 饿死返回 503；`RebuildQueue.Submit`（`rebuild.go:54-70`）未用 `defer` 复位 `q.running`，回调 panic 将永久死锁队列；`dev.go:75` 启动时捕获旧 `cfg` 未随热改 `huan.yaml` 刷新。
2. **INV-D2（`LiveReloadHub` 广播并发无 panic）**
   - **状态：证伪（D3a）**
   - 位置：`internal/dev/livereload.go:86, 117-133`。
   - 反例：`broadcast` 持 `RLock` 复制 `chans` 后释放锁；若客户端此时断连，`HandleConn` 执行 `close(send)`（第 86 行），`broadcast` 第 128 行 `ch <- data` 触发未捕获 `panic: send on closed channel` 击溃整个 `huan dev` 进程。
3. **INV-D3（`Daemon Builder.QueueBuild` 序列化与合并活性）**
   - **状态：证伪（B1a~d，已实证 `TestCE_DaemonQueueBuildDropsSecondClosure` ✅）**
   - 位置：`internal/daemon/builder.go:156-182`。
   - 反例：(a) `pending.CAS` 与 `busy.Store(false)` 间存在丢失唤醒窗口；(b) 排队请求丢弃新 `buildFn` 闭包，尾随构建重跑旧闭包、静默丢弃新 `changedFiles`；(c) 首轮出错直接返回丢弃 `pending`；(d) panic 永久卡死 `busy = true`。
4. **INV-D4（`Daemon TriggerRebuild` 有效性 & `Watcher`/隐私边界）**
   - **状态：证伪（B2a、B3a~b、B4，已实证 `TestCE_DaemonTriggerRebuildIsNoOp` ✅）**
   - 反例：`TriggerRebuild()` 不传 `changed_files`，`HandleContentChanged` 走 `IncrementalBuild([])` → `AffectedBy([]) == []` 静默空操作；`daemon/watcher.go:83-87` 跳过 `layouts`/`themes`/`static` 致模板改动永不触发；`.dag.json` 落盘在 `OutputDir` 且可经 `GET /.dag.json` 公开下载；`SSEHub` 无 `Close()` 导致有活跃客户端时优雅关机卡满 30s，且公开 `/api/v1/events` 泄露服务器绝对路径与草稿文件名。
5. **INV-D5（DAG 依赖闭包完备性、`OrderByDependency` 通用终止性与 JIT 边界）**
   - **状态：证伪（G1a~g、G2a、G3e、J2a~d，已实证 `TestCE_DAGOrderByDependencyInfiniteLoopOnDuplicate` ✅、`TestCE_DaemonJITServesUnpublishedDraftWhenBuildDraftsFalse` ✅）**
   - 反例：
     - `OrderByDependency` 对重复输入 `["/posts/a/", "/posts/a/"]` 因未去重导致 `len(result)=1 < len(known)=2` 永久自旋死循环且死锁 `RLock`。
     - `AffectedBy` 漏根页、叶束、嵌套子 section、非 tag 分类、带空格/大写 tag、前后篇链接、新增/重命名/删除文件、`data/` 及多语言 sidecar，且增量构建从不更新 DAG。
     - `RenderPageJIT` 硬编码 `IncludeDrafts: true`（`builder.go:380, 412`），在 `BuildDrafts: false` 生产模式下对外公开渲染并缓存未发布草稿；`JITCache` 存在无尾斜杠键失配（`/posts/x` vs `/posts/x/`）与在途渲染回写旧版本 ABA 竞态；`ContentIndex` 公开接口在 `RLock` 下跑 $O(N^2)$ 插入排序且 `api/` 目录消失时不清空旧缓存。
6. **INV-D6（Admin 路径封闭性、绑定安全与并发写原子性）**
   - **状态：严重证伪（A1a~c、A2-bind、A2a、A3a~b、A4a~d，已全部实证 5 项 ✅）**
   - 反例：
     - `TestCE_AdminMediaUploadPathTraversal` ✅：`dir=../..` 任意路径写文件（含 `.svg`）。
     - `TestCE_AdminContentCreatePathTraversal` ✅：JSON `section`/`filename` 逃逸 `content/` 任意创建目录与 `.md`。
     - `TestCE_AdminMediaDeleteSiblingPrefixBypass` ✅：`HasPrefix` 缺路径分隔符，可删兄弟目录 `static-backup/`。
     - `TestCE_AdminEmptyBindPassesCheckBindSafety` ✅：`isLoopback("") == true` 允许无 token 绑定 `0.0.0.0`/`::`；默认无 token + 无 `Origin`/`Content-Type` 校验可遭跨站 CSRF。
     - `TestCE_AdminUpdateSettingsPanicsOnEmptyYAML` ✅：空/纯注释 `huan.yaml` 在 `doc.Content[0]` 越界 panic；且所有写操作就地覆盖非原子。

---

## 5. 域四：模板引擎、配置、i18n、主题与插件契约

### 5.1 已证明成立的不变量

| 编号 | 形式化表述 | 源码位置 | 证明草图 |
|---|---|---|---|
| **INV-T0a** | **`Renderer.Render` 并发执行隔离**：多 goroutine 通过 `Renderer.Render` 共享工厂模板无 `html/template` 内部数据竞态 | `internal/template/context.go:906-989`, `loader.go:71` | 工厂 `tmpl` 仅在 `loadMu` 下构建且永不执行；`Renderer.Render` 从 `sync.Pool` 获取独占 `*renderWorker`（基于 `tmpl.Clone()`）并绑定私有 `partial`/`site` 闭包，归还前清空。 |
| **INV-T0b** | **`searchExcerpt` 单趟融合等价性**：$\forall L, s,\; \mathrm{searchExcerpt}(L, s) = \mathrm{truncate}(L, \mathrm{collapseSpace}(\mathrm{plainify}(s)))$ | `internal/template/search_excerpt.go:12-76` | 无标记时直接单趟等价折叠 ASCII 空白并按同 UTF-8 截断；有标记时遇任何边界歧义（未闭合 `<`、嵌套 `<`、字面 `_`、非法 UTF-8）均精确回退至 `fallback()` 执行原组合，非歧义路径逐字节对应 `plainify` 与空白折叠。 |
| **INV-T0c** | **空/纯注释 `huan.yaml` 加载安全性**（实测确认成立，驳回初判假阳性） | `internal/config/load.go:40-56`, `interpolate.go:54-95` | `yaml.Unmarshal` 保留 typed-nil `map[string]any(nil)`；`walkValue` 的类型开关匹配 `case map[string]any:` 并返回新分配空 map，因此 `config.Load` 正常回退到 `Defaults()` 不报错。 |
| **INV-P0a** | **`sitemap-enhancer` 增量纯函数契约**：`Incremental == Full` 在输出集合语义上成立 | `plugins/sitemap-enhancer/plugin.go:164-172` | 仅当 `delta.Full \|\| slices.Contains(delta.Changed, "sitemap.xml")` 时读写 `sitemap.xml`，无外部状态依赖，不触碰其他文件（但其 XML 模型本身存在破坏 `hreflang` 的功能 bug SM-1）。 |

### 5.2 已证伪的不变量与反例

1. **INV-T1（模板函数类型与语义正确性）**
   - **状态：证伪（T3、T6-A~C、T7、T8-A~C、T9，已实证 5 项 ✅）**
   - 反例：
     - `TestCE_CompareLexicographicBreaksNumericOrder` ✅：`gt 10 2 == false`、`eq (add 999999 1) 1000000 == false`、`eq nil "<nil>" == true`。
     - `TestCE_ReverseMutatesSharedSiteDataInPlace` ✅：`reverse` 就地反转 `.Site.Data` 的 `[]interface{}`，并发读写竞态且页面间顺序翻转。
     - `TestCE_EmptySliceAppendFails` ✅：`append (slice) "a"` 报错 `no slice argument found`；`first -1`/`last -1` panic；`index` 不支持 `.Site.Taxonomies`/`.Site.Menus`。
     - `TestCE_GroupByDateLexicographicOrder` ✅：`GroupByDate "January 2006"` 将 `"March 2024"` 排在 `"January 2025"` 前。
     - `TestCE_PlainifyXSSAndTruncateTypeCrash` ✅：未闭合 `<img/src=x/onerror=alert(1)//` 以 `template.HTML` 原样输出（XSS）；字面 `"___hugonl_"` 被替换成换行；`plainify | truncate 5` 因返回 `template.HTML` 而类型错误崩溃。
     - `mod 5 0` 除零 panic；`toInt` 对 `int64` 静默返回 `0`；`replaceDottedFuncs` 误改模板外正文中的 `os.Getenv`；`resolveSitePath("./..")` 绕过路径校验。
2. **INV-T2（主题覆盖优先级与 `ThemePlugin.FuncMap()` 生效性）**
   - **状态：证伪（T5-A~D，已实证 `TestCE_RendererNewWorkerClobbersThemeOverride` ✅）**
   - 反例：`Renderer.newWorker()` 用内置 `r.funcMap` 覆盖主题插件的同名函数；`LoadAllTemplates`/`DetectThemeName` 忽略 `cfg.Theme` 永远按字母序取 `themes/` 首个目录；内置 `_default/rss.xml` 与 `_default/sitemap.xml` 无条件覆盖项目 `layouts/` 自定义模板。
3. **INV-C1（配置插值、`.env` 隔离与 `BaseURL` / 多语言一致性）**
   - **状态：证伪（C1-B/D、C2-A~C、C3、C4-A~D，已实证 `TestCE_InterpolateViolatesPOSIXEmptyDefault` ✅、`TestCE_InterpolateSkipsMapAnyAny` ✅）**
   - 反例：环境变量设为 `""` 时 `${VAR:-fallback}` 返回 `""` 违反 POSIX `:-`；`map[any]any` 子树绕过插值与 `rejectRemovedKeys`；`loadDotEnv` 污染进程全局 `os.Environ` 并暴露给模板 `os.Getenv`；`BaseURL` 无尾斜杠导致全站拼接出 `https://example.composts/`；`languages.<code>.languageCode != <code>` 同时击穿 6 项多语言不变量（生成 `/en/en/` 双前缀、破坏 `IsDefaultLanguage` 与 `excludeSections`）。
4. **INV-I1（i18n 加载、严格模式与语言检测）**
   - **状态：证伪（I1、I2-A~D）**
   - 反例：`loadI18nBundle` 丢弃 YAML 错误且单语言 `LoadDir` 按字母序互相覆盖；`i18n_strict` 对 `node.js.md` 等含点文件名误判为 sidecar 且不支持 CRLF/`+++`；`langdetect.StripInlineCode` 对未配对反引号吞掉后续全部文本（与自身注释相反）。
5. **INV-P1（插件发现、`LifecycleManager` 状态机与 4 插件增量契约）**
   - **状态：证伪（P1-A~E、P2-A~G、DR-1/2、SEO-1/2、HI-1/2、SM-1，已实证 3 项 ✅）**
   - 反例：
     - `cmd/huan/main.go:171` 丢弃 `newPluginRegistry` 错误，配置校验失败时 `cfg.Theme != ""` 直接 nil panic，否则静默零插件无快照构建；`$HUAN_HOME/plugins` 压制 `--plugins`。
     - `LifecycleManager.Reload` 无路径校验（任意 `.so` 载入）、泄漏旧 EventBus 订阅且不订阅新插件；`publishEventUnsafe` 持 `m.mu` 发布事件可自死锁；`PluginWatcher` 存在 `pendingEvent` 数据竞态且未归一化连字符插件名。
     - `diagram-renderer`：外部磁盘缓存/Kroki 状态未入 `Unsettled` 直接违反契约第 2 条（`Incremental != Full`），且 `highlightBlockRe` 跨块吞删正文（`TestCE_DiagramRendererHighlightRegexDeletesProse` ✅）。
     - `seo-injector`：`setDefaults()` 强制将 `InjectOG`/`InjectTwitter` 改回 `true` 无法关闭，且 `TruncateToWordBoundary` 按字节切 CJK 产出非法 UTF-8（`TestCE_SEOInjectorDisableAndUTF8Corruption` ✅）。
     - `sitemap-enhancer`：重写 XML 丢失全部 `<xhtml:link rel="alternate" hreflang="..."/>` 与 `xmlns:xhtml`（`TestCE_SitemapEnhancerStripsHreflang` ✅）。

---

## 6. 可执行反例证人运行记录（2026-12-08）

```bash
# 根模块 35 个反例证人（34 功能性 PASS + 1 并发竞态）
go test -tags counterexamples -count=1 -v -run '^TestCE_' \
  ./internal/build/snapshot ./internal/build ./internal/admin \
  ./internal/daemon ./internal/template ./internal/config ./plugins/diagram-renderer
# → 全部 PASS (35/35)

# 独立子模块插件反例证人（2 个）
(cd plugins/seo-injector && go test -tags counterexamples -count=1 -v -run '^TestCE_' .)
(cd plugins/sitemap-enhancer && go test -tags counterexamples -count=1 -v -run '^TestCE_' .)
# → 全部 PASS (2/2)

# ContentCache RLock 数据竞态实证
go test -race -tags counterexamples -count=1 -v -run '^TestCE_ContentCacheRLockConcurrency$' ./internal/build
# → 命中 WARNING: DATA RACE at internal/build/cache/content.go:68 (container/list.(*List).MoveToFront)
```

---

## 7. 对后续三阶段的直接架构输入

1. **输入至第 2 阶段（目标 3：历史 `fix` 提交全转属性测试）**：
   - 上述 29 条被证伪不变量中，相当一部分是历史 `fix`（如草稿隔离、APFS 别名、快照完整性、Admin 安全、CJK 摘要、插件增量契约）的**未闭合缺口**；在将 154 个历史 `fix` 提交转为属性测试时，可同步为这些不变量建立参数化属性测试。
2. **输入至第 3 阶段（目标 1：增量/dev 100x 提速，1,740ms → ≤17ms）**：
   - 当前阶段一（方案 C）慢在每次仍全量读/解/渲染全部页面；而现有 `daemon` 的 `DAG` + `ContentCache` + `JITRenderFast` 因存在 **V1（RLock 竞态）、G1（DAG 7 类漏依赖）、G2a（死循环）、B1（QueueBuild 丢变更）、J2（JIT 缓存陈旧）** 而不可直接复用。
   - 必须构建一套**声音完备（sound）的依赖追踪引擎 + 单一正确缓存层**，从根上同时消灭这些反例并达成 ≤17ms 增量重建。
3. **输入至第 4 阶段（目标 2：核心代码减半，32,094 → ≤16,047 行）**：
   - 审计暴露出大量反例正是**架构分裂与代码重复**的产物：`dev` 与 `daemon` 各有一套 watcher/rebuild/server；`build` 同时维护 `BuildSite`、`IncrementalRender`、`RenderPage`、`RenderPageWithCache`、`JITRenderFast` 五条渲染路径；缓存叠了 `ParseCache` + `ContentCache` + `ContextCache` + `MarkdownCache` + `JITCache` + `PipelineCache` 六层。统一合并这些重复路径，既能大幅砍掉代码行数，又能一举消除多处不变量分叉。
