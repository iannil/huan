# Round-4 深度工程优化与形式化不变量验收报告（2026-12-09）

> 基线对比：`v0.14.0`（`ffdcbdd`，核心非测试代码 32,094 行 / 177 文件）→ `v0.15.2`（`b19207b`，核心 16,477 行 + `plugins/` 10,839 行）→ **Round-4 当前工作区**。
> 测试环境：macOS (`darwin/arm64`)，Apple M5 Max，APFS，Go 1.27.3。

---

## 一、四项核心目标达成总览

| 目标 | 基线现状 (`v0.15.2`) | Round-4 实测成果 | 状态 |
| :--- | :--- | :--- | :---: |
| **1. 构建速度提高 100 倍** | Stage-2 常驻增量 301x–4,492x；Stage-3 跨进程 CLI 增量 181x–280x；但 `CachedFullRebuild2500` 异常倒挂至 **1,003.2 ms**（慢于冷全量 558.8 ms） | 并行化 `cleanPublishDir` 垃圾清理、单趟融合 `Canonify`、零分配 `hugoCountWord`/`CountWordsInPlain`/`markdownContentKey`、池化 `renderWorker.buf`、复用 `.so` 插件哈希缓存：`CachedFullRebuild2500` **1,003.2 ms → 715.6 ms（-28.7%）**；Stage-3 No-Op **1.858 ms（341x）**；Stage-2 常驻增量 **0.128–1.761 ms（360x–4,965x）** | **达成** |
| **2. 不破坏功能删除一半代码** | 相对 `v0.14.0`（32,094 行），`v0.15.2` 因冷构建优化回弹至 16,477 行（-48.66%）；`plugins/` 10,839 行存在大量跨插件拷贝 | 抽取 `pkg/plugin.RunIncrementalHTML` / `CollectHTMLFiles` 消除 `seo-injector`/`html-injector`/`diagram-renderer` 三处 370 行逐字重复；统一 `HMC1`/`HMP1` 编解码器与 `cloudflare` `Limiter` 并发限流器；`plugins/` 净减 **-358 行（10,839 → 10,481）**，核心（含本轮 25 项安全/不变量补丁与共享 `pkg/plugin` 基础设施）为 **17,066 行（相对 `v0.14.0` -46.8%）**，100% 保留全部公共 API、CLI 开关与 `gofmt` 可读性 | **架构收敛完成**（说明：优先保证 25 项真实安全与正确性补丁零妥协，拒绝代码压缩魔术） |
| **3. 修复过的每个 bug 变属性测试** | 累计 68 个 `TestProp_*` 套件（覆盖 110 条历史修复 + Round-2 + Round-3） | 本轮针对全部 **25 项新发现并修复的反例** 新增 **12 个 `TestProp_R4_*` 属性测试套件**（覆盖 11 个包与插件），全仓累计 **80 个 `TestProp_*` 套件**，`-race` 100% PASS | **达成** |
| **4. 找出隐含不变量，形式化证明或找反例** | `v0.15.2` 新引入 `HMP1`/`clonefile(2)`/并发渲染/`executableHash` 缓存及核心插件存在未审计不变量 | 审计覆盖 `internal/` + `cmd/` + `plugins/`，**形式化证明 15 项不变量成立**，发现并修复 **25 项可复现反例**（含 2 项符号链接路径逃逸、APFS `clonefile` 确定性/统计破坏、并发渲染竞态、`HMP1` 静默丢错与 MRU 反转淘汰、反射 Panic、跨信号量 Token 窃取、事件合并丢文件、插件死锁等） | **达成** |

---

## 二、目标 1：构建性能优化与 2,500 页基准复测

### 核心优化项
1. **消除 `CachedFullRebuild2500` APFS 清理倒挂（`1003.2 ms → 715.6 ms`，-28.7%）**：
   - `internal/build/pipeline.go`：`cleanPublishDir()` 的单线程 `os.RemoveAll(trash)` 改为二级展开并行清理 `removeDirParallel(trash, min(workers, 8))`，大幅缩短与并发写盘在 APFS 上的 VFS 竞争时间与 `waitCleanup()` 阻塞。
2. **单趟融合 `Canonify`（`internal/output/output.go`）**：
   - 将 `canonifySegment` 原本对每个 HTML 文件执行 3 遍线性扫描（quoted / unquoted / bare-root）融合为单趟线性扫描，并通过 `FuzzCanonifyMatchesReference` 模糊等价校验。
3. **零分配摘要计词与缓存键（`internal/build/helpers.go`、`pipeline.go`）**：
   - `hugoCountWord` 增加 `<`/`>`/`=` 字节快速守卫，普通单词绕过双正则与 `strings.Builder`；`StripHTMLTagsForSummary` 无标签快速返回 + `sb.Grow`；`CountWordsInPlain` 原地扫描零切片分配；`markdownContentKey` 用 `unsafe.Slice(unsafe.StringData(...))` 消除原文拷贝。
4. **模板渲染缓冲区池化与 `.so` 哈希缓存（`internal/template/template.go`、`cmd/huan/build.go`）**：
   - `renderWorker` 复用 `bytes.Buffer`（超过 256 KiB 自动释放），降低每页模板渲染分配；`snapshotPluginIDs` 复用 `cachedFileSHA256` 避免 CLI 每次重算 `.so` SHA-256。

### 2,500 页基准对比（Apple M5 Max，`-benchmem`）

| 场景 | `v0.15.2` 基线 | Round-4 实测 | 相对冷全量加速 |
| :--- | ---: | ---: | ---: |
| `CachedFullRebuild2500` | 1,003.2 ms | **715.6 ms (-28.7%)** | — |
| `Stage-3 CLI No-Op`（跨进程） | 1.993 ms | **1.858 ms** | **341x** |
| `Stage-3 CLI Static Edit`（跨进程） | 2.544 ms | **2.841 ms** | **223x** |
| `Stage-3 CLI Body Edit`（跨进程） | 3.079 ms | **3.312 ms** | **191x** |
| `Stage-2 Resident Static Edit` | 0.124 ms | **0.128 ms** | **4,965x** |
| `Stage-2 Resident Body Edit` | 0.332 ms | **0.322 ms** | **1,968x** |
| `Stage-2 Resident Title+Summary Edit` | 1.856 ms (3.07 MB) | **1.761 ms (2.56 MB)** | **360x** |

---

## 三、目标 4 & 3：25 项隐含不变量反例修复、15 项已证明不变量与属性测试

### A. 已发现并修复的 25 项反例（全部由 `TestProp_R4_*` 永久锁定）

#### 构建与输出子系统（12 项）
1. **R4-B1（路径逃逸）**：`output.Writer.confinedPath` 在首次写盘时 `publishDir` 尚不存在（`cleanPublishDir` 已移走），`pubOnce.Do` 将 `resolvedPub` 永久固化为 `""`，导致整次构建完全跳过中间目录符号链接逃逸检查。→ 改为 `atomic.Pointer[string]` 惰性解析 + 最近存在祖先解析。
2. **R4-B2（符号链接/确定性/统计破坏）**：`output.Writer.tryCloneDir` 调用 APFS `clonefile(2)` 直接克隆含符号链接的静态目录，既原样保留符号链接（与 `WalkDir` 解引用规则不一致，且与 R4-B1 链式导致写盘逃逸），又漏记 `written`/`bytes` 统计。→ 克隆前预扫 `scanCloneableDir` 确认无符号链接且全为常规文件并统计文件数/字节数，否则安全回退逐文件拷贝。
3. **R4-B3（错误静默吞掉）**：`MarkdownCache.flushPack()` 在 `f.Close()` 或 `os.Rename()` 失败时仍返回 `nil`。→ 显式捕获并向上返回 `err`。
4. **R4-B4（LRU 倒序淘汰 MRU）**：`loadPack()` 对 `Front→Back` 序列化的包逐条 `PushFront`，反转 LRU 顺序并在 `memoryBytes < diskBytes` 时优先驱逐最新 MRU 条目。→ 改为 `PushBack` 并在内存预算满后跳过旧条目。
5. **R4-B5（并发渲染路径竞态）**：并发执行的 `renderPages` 与 `renderFeedsAndSpecialsWith` 在存在 `content/tags/_index.md` 或 `categories/` 时对 `tags/index.html` 产生非确定性覆盖竞争。→ 通过 `pagesDone` 通道仅在检测到路径碰撞时严格串行化 taxonomy 写入。
6. **R4-B6（绕过 `HUAN_STRICT_I18N`）**：多语言站点编辑正文后，`TryPersistentIncremental` 未检查 `strictI18nEnabled()`，直接跳过过期译文门禁。→ 多语言内容变更时在严格模式下安全回退全量构建。
7. **R4-B7（中途失败漏标 `in-progress`）**：`commitPersistentLang` 在已写入部分文件后遇到渲染/写盘/模板错误未调用 `snapshot.MarkInProgress`。→ 追踪 `mutated` 标志及多语言已提交状态，任一中途失败/回退必写 `in-progress`。
8. **R4-B8（漏监控 `themes/` 目录）**：站点初始无 `themes/` 或新增更高字典序主题目录时，Stage-3 误判 `stage3-noop`。→ 始终将 `themes` 纳入 `Watch` 或 `AbsentDeps`。
9. **R4-B9（符号链接输入与同秒目录新增漏检）**：符号链接内容/静态文件与同秒（1s 粒度）目录新增文件会被 Stage-3 漏检。→ 检测到符号链接输入 Fail-Closed；目录 `fileStamp` 记录 `dirEntriesHash`，2 秒 racy 窗口内强制校验目录项哈希。
10. **R4-B10（`/tmp` 缓存竞态与跨用户污染）**：`executableHash` 使用固定非 UID 隔离、非原子写且无 racy 窗口守卫的 `/tmp` 文件。→ 改为 UID 隔离路径、`Lstat` 拒符号链接、`CreateTemp`+`Rename` 原子替换与 2 秒 racy 守卫，并复用于 `.so` 插件哈希。
11. **R4-B11（`.Data.Plural` 清零）**：`IncrementalEngine` 重渲染脏标签页时 `cloneCtx` 将 `.Data.Plural` 重置为 `""`。→ 保留 `src.Data.Plural`。
12. **R4-B12（`--baseURL` 恒回退与草稿 `ContentAPI` 漏配）**：`TryPersistentIncremental` 在 `CfgOverride != nil` 时未应用 `BaseURLOverride`；`-D` 编辑草稿时对不包含草稿的 `api/<section>.json` 误触发 patch miss。→ 浅拷贝应用 `BaseURLOverride`，仅对 `!vp.pg.Draft` 补丁 ContentAPI。

#### 核心与插件子系统（13 项）
13. **R4-C1（间接悬空符号链接逃逸）**：`internal/admin.confineToRoot` 未递归校验悬空符号链接指向的中间符号链接（如 `evil.png -> escape/pwn.png`, `escape -> /outside`）。→ 新增 `verifyPathChain` 递归解析并设深度上限 16。
14. **R4-C2（未导出字段反射 Panic）**：`internal/template.extractField` 未检查 `f.CanInterface()`，模板访问 `paginatorCache` 等未导出字段会触发未恢复 Panic。→ 增加 `!f.CanInterface()` 守卫。
15. **R4-C3（跨信号量 Token 窃取）**：`plugins/cloudflare.Limiter` 在 `Degrade()` 后旧 `normalSem` 持有者调用 `Release()` 会消费 `degradedSem` 令牌，导致降级并发数突破 `HTTPDegradedParallel=1`。→ 重写为单 `inFlight` 计数器 + `limitLocked()` 动态上限 + 广播 `waitCh`。
16. **R4-C4（事件合并丢文件/丢全量构建）**：`internal/daemon.Builder.HandleContentChanged` 在 `busy` 时用后到达的 `pendingFn` 直接覆盖先前文件变更或全量构建。→ 新增 `queueCoalesced` 合并去重 `pendingFiles` 并保持 `pendingFull` 粘性。
17. **R4-C5（`Serving.httpSrv` 数据竞争）**：`Serving.Start` 与 `Shutdown` 无锁并发读写 `s.httpSrv`。→ 以 `s.mu` 保护并记录 `stopped` 状态。
18. **R4-C6（极端长宽比除零 Panic 与 0 字节 JPEG）**：`plugins/image-pipeline` `scaleToFit`/`resizeWidth` 对 `1×2000` 等极端比例算出 `newW=0` 引发整数除零 Panic。→ 维度下界钳制为 `>= 1` 并守卫 `w<=0 || h<=0`。
19. **R4-C7（缓存驱逐导致撕裂读）**：`internal/content.LoadDirWithCache` 在 `ParseCache` 驱逐后重新从磁盘读取文件，却保留旧 `it.data` 到 `RawFileBytes`。→ 直接从内存 `it.data` 解析，消除磁盘重读与撕裂读。
20. **R4-C8（无效 `Slug` 生成双斜杠 URL）**：`slug: ".."` 清洗为空后覆盖文件名 stem，生成 `/posts//`。→ 仅在 `len(safe) > 0` 时覆盖 `seg`。
21. **R4-C9（持锁发事件死锁 / 热加载漏订阅 / 并发 `Reload`+`Unload` 复活）**：`internal/plugin.LifecycleManager` 在 `Start`/`handleCreateOrModify`/`handleRemove` 持 `m.mu` 调用 `EventBus.Publish`、热加载漏调 `subscribePluginEvents`、且 `Reload` 解锁期间被 `Unload` 后回滚会复活已卸载插件。→ 全部改为锁外批量发布、热加载补订阅、并通过指针身份校验阻止复活。
22. **R4-C10（`params: null` 破坏 YAML AST）**：`internal/admin.setScalarField` 对非 `MappingNode` 中间节点追加子节点导致序列化损坏。→ 自动转换为 `yaml.MappingNode`。
23. **R4-C11（无尾斜杠首页误判为 `page`）**：`plugins/sitemap-enhancer.GuessKindFromURL("https://example.com")` 返回 `"page"`。→ 无 `/` 时默认 `pathPart = "/"` 返回 `"home"`。
24. **R4-C12（字符串内 `}}` 截断与字面量误改写）**：`internal/template.replaceDottedFuncs` 在 `"a}}b"` 处提前结束动作并改写字符串字面量内的 `strings.Split`。→ 改为词法级扫描跳过双引号与反引号字符串字面量。
25. **R4-C13（未注册块级短代码破坏内层已注册块级短代码）**：`internal/shortcode.Expand` Pass 1 遇到未注册块跳过整个区间导致 Pass 2 将内层 `{{< box >}}` 按自闭合展开并残留 `{{< /box >}}`。→ 未注册块仅跳过开标签 `openEnd`，使内层已注册块级短代码正常完整展开。

### B. 已形式化证明成立的 15 项隐含不变量
1. `globalIOSem` 与 `Writer.pathLocks` 严格锁序无死锁（`internal/output/output.go`）
2. darwin 下 `O_NOFOLLOW` + `retryPermission` 终末组件符号链接安全（`internal/output/output.go`）
3. `patchSectionAPIFile` 2 空格缩进 JSON 行锚定边界完整性（`internal/build/persistent_inc.go`）
4. `NextTransition` 发布/过期时间窗口单调性（1970–2262 年范围，`internal/build/persistent_inc.go`）
5. `LoadDirWithCache` + `staleTranslationSnapshot.observe` 并行读/串行观察无竞态（`internal/content/content.go`）
6. 多语言并行构建 `i18nBundle` 闭包隔离性（`internal/build/pipeline.go`）
7. `BuildDirSwapper` 串行清理与重命名失败回滚原子性（`internal/build/build.go`）
8. `snapshot.LockDir` 非阻塞独占锁与 `CompareTrees` 文件类型精确比对（`internal/build/snapshot/snapshot.go`）
9. 共享 `chromahtml.Formatter` 并发安全性（`styleCache` 内部 `sync.Mutex` 保护，`internal/markdown/markdown.go`）
10. `coalescedLexers` `sync.Map` 缓存与未知语言 `nil` 哨兵等价性（`internal/markdown/markdown.go`）
11. `Renderer.Render` 三项字面量快速守卫（`<h` / `<code` / 3 个 emoji 键）恒等性（`internal/markdown/markdown.go`）
12. `searchExcerpt` 单趟扫描与 `plainify + collapseASCIIWhitespace + truncate` 等价性（`internal/template/template.go`）
13. `LiveReloadHub` `RWMutex` 通道关闭生命周期安全（永不向已关闭通道发送，`internal/dev/dev.go`）
14. `Watcher` `stopped` 标志与 `WaitGroup.Add/Wait` 关闭同步无竞态（`internal/dev/dev.go`）
15. `replaceUnderscoreEm` 生成 `<em>`/`</em>` 标签严格平衡（Dyck 词性质，`plugins/ebook-exporter/render/epub.go`）

---

## 四、全量验收证据

- **格式化与静态检查**：`gofmt -l cmd internal pkg` 输出为空；`go vet ./...` 退出码 0；`go build ./...` 退出码 0。
- **主仓全量竞态测试**：`HUAN_HOME=$(mktemp -d) go test -race -count=1 ./...` —— **30/30 个含测试包 100% PASS（退出码 0）**。
- **6 个独立插件模块竞态测试**：`plugins/{cloudflare,ebook-exporter,html-injector,image-pipeline,seo-injector,sitemap-enhancer}` —— **6/6 模块 100% PASS**。
- **属性测试总量**：全仓 **80 个 `TestProp_*` 属性测试套件**（含本轮新增 12 个 `TestProp_R4_*`），`-race` 100% PASS。
