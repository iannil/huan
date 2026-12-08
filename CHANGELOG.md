# Changelog

All notable changes to `huan` are documented in this file.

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
