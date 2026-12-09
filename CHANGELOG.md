# Changelog

All notable changes to `huan` are documented in this file.

## v0.15.13 (2026-12-09)

### Bug Fixes

- **Render `.json` templates with `text/template` (fix HTML-escaped `search.json`)**:
  - Updated `internal/template/template.go` (`buildTextTemplates`, `Renderer.newWorker`, `Renderer.Render`) to execute `.json` templates via `text/template` using their unescaped parse trees, matching Hugo's plain-text output behavior and fixing `&#34;` HTML-entity escaping in `search.json` / `en/search.json` (`SyntaxError: Expected property name or '}' in JSON at position 2`).
  - Added concurrent property test `TestProp_JSONTemplate_UnescapedValidJSON` verifying unescaped valid JSON output for `.json` templates while keeping `html/template` auto-escaping intact for `.html` templates.

## v0.15.12 (2026-12-09)

### Highlights

- **100% Byte-for-Byte HTML Identity Restored (`12,403 / 12,403` files on `zhurongshuo`)**:
  - Restored `tdewolff/minify/v2/html` (keeping `cachedSubMinifier` for inline SVG/CSS/JS and pooled `Minifier` buffers) in `internal/output/output.go`, restoring exact byte-for-byte HTML equivalence with `v0.15.2` while preserving all `v0.15.3–v0.15.10` speedups (`InPlaceIndex`, `HTMLTransformHook`, overlapped `CopyStatic`, fast frontmatter parser, lazy `.so` loading).

## v0.15.11 (2026-12-09)

### Highlights

- **Closing Property-Test Guardrails (`84` Total `TestProp_*` Suites)**:
  - Added deterministic property tests locking the `v0.15.7–v0.15.10` fast paths: `TestProp_R5_TryParsePageFastMatchesYAMLv3`, `TestProp_R5_InPlaceIndex_SkipStaleAndSecondWriteInvariant`, `TestProp_R5_MinifyHTMLFast_PreservesRawTagsAndSpecialComments`, and `TestProp_R5_TransformHTMLMatchesOnOutputWritten`.
  - Verified 0-byte equivalence on `zhurongshuo` (2,889 bilingual pages + all 7 `.so` plugins) via `huan build --full --verify` (`442 ms`) and `huan build --verify` (`10.97 ms`).

## v0.15.10 (2026-12-09)

### Highlights

- **Activate In-Place Content-Hash Diff Full Builds (`zhurongshuo` `--full` 2.34s → `439 ms` core / `478 ms` CLI total!)**:
  - Wired `Options.AllowInPlaceDiff` from `cmd/huan/build.go` (`snap.reason != snapshot.ReasonInProgress`) so `BuildMultiSite` activates `buildLanguagesInPlace` even after `startBuildSnapshot` marks the current build `in-progress`, while still failing closed after any previously interrupted build.
  - On `zhurongshuo` (2,889 pages bilingual + all 7 `.so` plugins), `--full` rebuilds drop to **`439–499 ms` core / `478–555 ms` CLI total** (`pages render + write` `547 ms → 198 ms`), with `Stage-3` incremental at **`12.67 ms`**.

## v0.15.9 (2026-12-09)

### Highlights

- **In-Place Content-Hash Diff Full Builds (`HUANOI01` `outindex.bin`)**:
  - Added compact binary `InPlaceIndex` (`internal/output/inplace.go`) and wired parallel in-place skip-unchanged full builds into `BuildMultiSite` (`internal/build/multisite.go`, `pipeline.go`).
  - When rebuilding into an existing publish directory with a valid `outindex.bin`, files whose rendered bytes and on-disk `Lstat` match are skipped (0 `open`/`mkdir`/`write`/`unlink` syscalls), changed/new files are written in place, and stale files are safely removed with macOS case-alias (`os.SameFile`) and `in-progress` crash guards.

## v0.15.8 (2026-12-09)

### Highlights

- **Zero-Reflection Fast Flat Frontmatter Parser (`internal/content/content.go`)**:
  - Added `tryParsePageFast` to parse standard flat YAML frontmatter (`title`/`date`/`tags`/`keywords`/`draft`/`slug`/`description`/etc.) in a single line scan without `gopkg.in/yaml.v3` reflection or intermediate `map[string]any` allocations, falling back transparently to `yaml.v3` on nested/complex YAML.
- **Fast Single-Pass HTML Minifier (`internal/output/output.go`)**:
  - Replaced `tdewolff/minify/v2/html` on HTML pages with a zero-lexer single-pass `minifyHTMLFast` that strips comments and redundant whitespace while preserving `<pre>`/`<code>`/`<textarea>` verbatim and reusing cached `CSS`/`JS` sub-minifiers for `<style>` and `<script>` blocks.

## v0.15.7 (2026-12-09)

### Highlights

- **In-Memory Pre-Write `HTMLTransformHook` (`pkg/plugin`, `internal/output`, `internal/build`, `plugins/seo-injector`)**:
  - Added optional `pkg/plugin.HTMLTransformHook` capability so `seo-injector` transforms rendered HTML in-memory inside `Writer.Write` right before persisting to disk, eliminating the entire post-write `WalkDir` + 2,889-file disk re-read pass (~85–90 ms saved on `zhurongshuo`).
- **Overlapped `CopyStatic` Execution (`internal/build/build.go`, `pipeline.go`)**:
  - Overlapped `copyStatic` concurrently with `renderPages` and `renderFeedsAndSpecials` whenever `static/` contains no colliding `.html`/`.xml`/`.json` files (~65–85 ms saved on wall-clock time).

## v0.15.6 (2026-12-09)

### Highlights

- **Sub-Second Pure Cold Full Build WITH All 7 `.so` Plugins (`zhurongshuo` 1.20–1.23s → `935–989 ms` core / `956 ms` CLI total)**:
  - **Cached Sub-Minifiers & Pooled `Minifier` Buffers (`internal/output/output.go`)**: Wrapped `image/svg+xml`, `text/css`, and `application/javascript` sub-minifiers with `cachedSubMinifier` (`sync.Map` for snippets ≤8 KiB) to stop re-minifying identical inline `<svg>`/`<style>`/`<script>` blocks 30,000+ times per build, and pooled `Minifier.Minify` `bytes.Buffer`s.
  - **`Writer.SetFreshDir` Fast Path & Darwin Write Concurrency (`internal/output/output.go`, `copyclone_darwin.go`, `internal/build/pipeline.go`)**: Skipped redundant `os.Lstat`/`EvalSymlinks` ancestor walks on newly cleaned/empty publish directories (preserving lexical confinement + `O_NOFOLLOW`), and tuned `defaultWriteConcurrency` to 12 on macOS.
  - **8 KiB `<head>` Peek & Head-Only Injection in `seo-injector` (`plugins/seo-injector/`)**: Peeked only the first 8 KiB to prove all required SEO meta tags exist before falling back to `os.ReadFile`, and skipped full-body `html.Parse` when description tags are already present (`206 ms → 78–84 ms`, **2.5x faster**).
  - **Reduced CLI GC / `madvise` Churn (`cmd/huan/build.go`)**: Raised default CLI `GOGC` from `200` to `400` when unset.

## v0.15.5 (2026-12-09)

### Highlights

- **Lazy `.so` Plugin Loading for Stage-3 No-Op**:
  - Added `build.PeekPersistentPlugins` + `Options.EnsurePlugins` + `verifyLazyPluginHashes` in `cmd/huan/build.go` to skip `dlopen` of all `.so` plugins when `stage3-noop` detects zero changes, cutting end-to-end CLI no-op latency by ~3x.
- **Detached Multi-Language Trash Cleanup (`DetachTrashCleanup`)**:
  - Detached `/bin/rm -rf` of renamed previous `docs.trash-*` directories in CLI `huan build` (disabled during `--verify` and unit tests) so overwriting 12,000+ file publish dirs returns immediately after atomic swap.
- **Pooled `partial` Buffers, Real `partialCached`, and AST-Verified Pure/Site-Invariant Partial Caching**:
  - Replaced per-call `strings.Builder` allocations in `makePartialFunc` with a shared `bytes.Buffer` pool, implemented real `partialCached(name, ctx, variants...)`, and added AST-verified memoization in `internal/template` for pure scalar/dict partials (e.g. `icon.html`) and site-invariant partials.
- **Zero-Parse `<head>` Fast Path in `seo-injector`**:
  - Added `headHasAllMetaZeroParse` in `plugins/seo-injector` to scan `<meta>` tags in `<head>` directly without building an HTML DOM when all required tags are already present.

## v0.15.4 (2026-12-09)

### Highlights

- **Parallel Multi-Language Publish-Dir Replacement (`mergeStagedLanguageOutputsAsync`)**:
  - Replaced synchronous single-threaded `os.RemoveAll(finalDir)` in `internal/build/multisite.go` with atomic `os.Rename(finalDir, trash)` + crash-safe rollback + 2-level fanned-out `removeDirParallel(trash, min(GOMAXPROCS, 12))` overlapped with `saveMultiLangPersistentState`.
- **Head-Only Fast Path in `seo-injector`**:
  - Added `analyzeHTMLFast` in `plugins/seo-injector` to parse only up to `</head>` first and return immediately when all required SEO meta tags are already present, avoiding full-body `html.Parse` on thousands of pages.

## v0.15.3 (2026-12-09)

### Highlights

- **Sub-Second Cold Full Build (`zhurongshuo` 1.18–1.21s → ~0.90–0.94s) & Warm Rebuild Fix (`CachedFullRebuild2500` 1,003ms → 715.6ms, -28.7%)**:
  - Parallelized `cleanPublishDir` trash removal (`removeDirParallel`) to eliminate APFS VFS lock contention with concurrent page writes.
  - Fused `output.Canonify` from 3 linear scans into a single pass (verified against `FuzzCanonifyMatchesReference`), added zero-alloc fast paths for `hugoCountWord`, `StripHTMLTagsForSummary`, `CountWordsInPlain`, and `markdownContentKey`, pooled `renderWorker.buf` (`bytes.Buffer`), and reused `cachedFileSHA256` for `.so` plugin hashing.
- **25 Verified Round-4 Implicit-Invariant Fixes & 12 New `TestProp_R4_*` Suites (80 Total `TestProp_*`)**:
  - **Output & Build (12 fixes)**: Fixed `Writer.confinedPath` permanently skipping symlink checks when `publishDir` did not exist on first write; guarded APFS `tryCloneDir` (`scanCloneableDir`) against symlinks and missing stats; surfaced `flushPack` Close/Rename errors; preserved MRU→LRU order on `HMP1` `loadPack`; eliminated overlapped `renderPages`/`renderFeedsAndSpecialsWith` race on `tags/index.html` collisions; enforced `HUAN_STRICT_I18N` and `snapshot.MarkInProgress` on mid-commit errors in Stage-3; watched `themes/` directory, fail-closed on symlinked inputs, and added `dirEntriesHash` racy-mtime checks (`HUANIS10`); UID-isolated atomic `cachedFileSHA256` with 2s racy guard; preserved `.Data.Plural` on Stage-2 dirty tag re-renders; fixed `--baseURL` override with `CfgOverride` and draft `ContentAPI` patching.
  - **Core & Plugins (13 fixes)**: Blocked indirect dangling symlinks in `admin.confineToRoot` (`verifyPathChain`); converted non-mapping intermediates in `admin.setScalarField`; guarded unexported struct fields in `template.extractField` and string literals in `replaceDottedFuncs`; eliminated torn reads in `content.LoadDirWithCache` and double-slash URLs on empty sanitized slugs; fixed unregistered outer block shortcodes corrupting nested registered blocks; coalesced `daemon.Builder` pending files/full builds and guarded `Serving.httpSrv`; moved `plugin.LifecycleManager` event publishing outside lock, added hot-load subscriptions, and prevented `Reload`/`Unload` resurrection; eliminated cross-semaphore token theft in `cloudflare.Limiter`; prevented divide-by-zero panics on extreme aspect-ratio images in `image-pipeline`; fixed slashless home URL classification in `sitemap-enhancer`.
- **Shared HTML Plugin Harness**:
  - Extracted `pkg/plugin.CollectHTMLFiles` and `pkg/plugin.RunIncrementalHTML`, removing 370 duplicated lines across `seo-injector`, `html-injector`, and `diagram-renderer` (`plugins/` net -358 LOC).

## v0.15.2 (2026-12-09)

### Highlights

- **Cold Full-Build Optimization (`zhurongshuo` 1.723s → 1.18–1.21s; 2,500-page CLI 568ms → 299–309ms)**:
  - **Packed Single-File Markdown Disk Cache (`HMP1`)**: Replaced per-page `gob` + `CreateTemp`/`Rename` disk writes in CLI `huan build` with `NewPackedMarkdownCache` (1 read on startup, 0 disk syscalls during Markdown rendering, 1 atomic pack flush on `Close()`) and a zero-reflection binary codec (`HMC1`) for per-file persistent caches. Warm `--full` Markdown stage sped up **28.7x** (`64.6 ms → 2.25 ms`).
  - **Cached `executableHash`**: Avoids re-hashing the entire CLI binary on every invocation when `(size, mtime)` is unchanged (`14–24 ms → 0.11 ms`), dropping end-to-end Stage-3 CLI no-op latency to **~1.94 ms** (2,500 pages) / **~11.3 ms** (`zhurongshuo` stage3-noop).
  - **APFS Directory `clonefile(2)` & Bounded I/O Concurrency**: Added directory-level `clonefile` fast-path and excluded-dir `filepath.SkipDir` in `output.Writer.CopyStatic` (`zhurongshuo` static copy **6.0x–6.7x faster**: `291 ms → 44 ms`), decoupled CPU rendering from shared process-wide `globalIOSem`, switched to kernel `O_NOFOLLOW` symlink rejection, and moved writer stats to atomics.
  - **Shared Chroma Formatter & Markdown Fast-Paths**: Reused a single concurrency-safe `chromahtml.Formatter` and cached coalesced lexers across code blocks (-33.7% allocations on 2,500-page cold build), with literal fast-path guards for heading IDs, inline code, and emojis.
  - **Overlapped Pipeline & Parallel Persistent State**: Overlapped `renderPages` and `renderFeedsAndSpecials` (with parallel sub-feeds and race-free pre-snapshotted home contexts), parallelized `loadBuildInputsWithCache`, `checkStaticParity`, and `saveMultiLangPersistentState` (`186 ms → 28 ms`, **6.6x faster**), and reused `RawFileBytes` to eliminate duplicate `.md` reads in `MarkdownMirror` and persistent state hashing.
- **Stage-3 Persistent Incremental Invariant Fixes (`HUANIS09`) & Property Tests**:
  - Fixed 6 Stage-3 invariant counterexamples: racy-mtime hash verification on `st.Watch` files (`huan.yaml`/`layouts/`/`data/`/`i18n/`), `AbsentDeps` tracking for newly created dependency directories, `themes/<name>/static` watching, line-anchored `"url": ` matching in `patchSectionAPIFile`, theme `ShortcodeProvider` registration in `stagePersistentLang`, and `NextTransition` fallback when `publishDate`/`expiryDate` crosses `now`.
  - Added 5 new `TestProp_R3_*` suites in `internal/build/round3_prop_test.go` (covering `c5a31b7` low-water eviction, `HMC1`/`HMP1` codecs, Stage-3 fixes, and shared Chroma determinism).
- **Stage-3 CLI Incremental & 50% Core Consolidation** (carried from `0c61cf5` / `c5a31b7`):
  - Persistent cross-process CLI incremental engine (`internal/build/persistent_inc.go`) achieving **136x–317x** speedup on 2,500-page benchmarks, 50%+ core code consolidation vs `v0.14.0`, 30+ Round-2 invariant fixes, and 24 `TestProp_R2_*` suites.

## v0.15.0 (2026-12-08)

### Highlights

- **Stage-2 Resident Incremental Build Engine (`IncrementalEngine`)**:
  - Dependency-tracked incremental rebuild engine (`internal/build/incremental_engine.go`) wired into `huan dev` (`devRebuilder`) and `huan daemon` (`daemon.Builder`).
  - Supports both **single-language** and **multi-language** sites (`BuildMultiSite`, including per-language `staticRoot`, `staticExclude`, `neutralSections`, sidecar translations, and parallel-language builds).
  - Delivers **161x–3,740x** incremental speedup on 2,500-page benchmarks (body edit: `~0.35–0.44 ms/op`, title+summary edit: `~1.6–1.7 ms/op`, static CSS edit: `~0.11–0.12 ms/op`) with strict fail-closed fallback and byte-for-byte equivalence (`snapshot.CompareTrees`).
  - Automatic template AST dependency analysis: re-renders section siblings when leaf templates reference `.Parent` (e.g., book chapter TOC / prev-next navigation) and handles `.Site.RegularPages` / `site.RegularPages` / `GetPage` / `Taxonomies` dependencies cleanly.
  - Fail-closed eligibility gates for theme hooks, non-incremental output plugins, `image.ImageProcessor` plugins, `HUAN_STRICT_I18N=true`, and sort-order-changing title edits.
- **Cold Full-Build Parallelization**:
  - Parallelized `content.LoadDirWithCache` (worker pool with deterministic result ordering) and `pipeline.renderPaginatedHome`.
  - Real production site (`zhurongshuo`, 2,932 source pages / 12,400 output files, bilingual) cold full build improved from **2.222s → 1.538s (-30.8%)** (`shared input preparation/content` 5.8x faster, `paginated home` 10.4x faster).
- **37 Verified Formal Invariant & Security Fixes** (locked by permanent `TestRegression_*` suites):
  - **Snapshot & Verification**: `ENOTDIR` safe `RemoveStale`, file-to-directory delta reporting, APFS case-alias detection in `ScanAfterHooks`, symlink/non-regular rejection in `VerifyDisk`, safe `.huan-tmp-*` handling in `walkOutput`, strict file-type matching in `CompareTrees`.
  - **Build, Content & Markdown**: `ContentCache.GetOrLoad` race fix, `MarkdownCache.ClearAll()` dual-layer clear, `RenderPage` `noClean` protection, `IncrementalRender` draft filtering, `output.Writer` & `slug` path confinement, crash-safe `SwapBuildDir`, line-bounded `ParseFrontmatter`, shortcode `/` arg & multi-shortcode parsing, emoji shortcode guard fix, deterministic synthetic section & `site.Sections` ordering in `content.BuildTree`.
  - **Admin, Daemon & Dev**: Root confinement (`confineToRoot`) on Admin media & content endpoints, non-loopback empty bind rejection (`isLoopback("") == false`), empty/comment-only YAML settings update, DAG `OrderByDependency` cycle deduplication, mutex-queued `Builder.QueueBuild`, full rebuild on `TriggerRebuild`, race-free `LiveReloadHub` channel close.
  - **Template, Config & Plugins**: Numeric `compare` + typed-nil safety, non-mutating `reverse`, `append` on empty `slice()`, newest-first `GroupByDate`, safe `plainify` / `truncate`, theme funcmap preservation in `Renderer.newWorker`, POSIX `:-` fallback & `map[any]any` traversal in `config.Interpolate`, `diagram-renderer` `</div>` boundary safety, `seo-injector` `false` switch & UTF-8 rune truncation, `sitemap-enhancer` `xmlns:xhtml` / `hreflang` preservation.
- **Property-Based Regression Suite**:
  - Added zero-dependency deterministic property testing package (`internal/testprop`) converting **110/110** active historical Go bug-fix commits into **34 `TestProp_*` property tests** across 21 `fixes_prop_test.go` files.
- **Core Codebase Consolidation**:
  - Consolidated `cmd/`, `internal/`, and `pkg/` from **177 → 74 non-test Go files (-58.2%)** and **32,094 → ~20,600 LOC (-35.8%)** while preserving 100% of public APIs, CLI flags, features, and `gofmt` clarity.

### Upgrade & Breaking Notes

- **Go Plugin (`.so`) ABI Rebuild Required**: Because `pkg/plugin` was consolidated during the v0.15.0 refactor, previously compiled `.so` plugins (e.g., in `$HUAN_HOME/plugins/`) will fail to load with `plugin was built with a different version of package github.com/iannil/huan/pkg/plugin`. Rebuild all plugins alongside the `huan` binary using `./scripts/build-plugins.sh <plugin-dir>`.
- **Intentional Behavior Fixes**:
  - **Markdown Summary HTML Closing (V16)**: Truncated block summaries now properly close open outer tags (such as `</blockquote>`), eliminating unclosed tags in HTML, RSS XML, and Content API JSON outputs.
  - **Daemon JIT Draft Policy (G3e)**: `RenderPageJIT` strictly respects `BuildDrafts: false` and no longer leaks draft pages on demand.
  - **Admin Bind Safety (A2-bind)**: `--bind ""` is no longer treated as loopback; non-loopback binds require an Admin token unless explicitly configured.
  - **Template `compare` & `GroupByDate` (T6-A / T9)**: Numeric values compare numerically (instead of lexicographically as strings), and `GroupByDate` sorts date groups newest-first.
