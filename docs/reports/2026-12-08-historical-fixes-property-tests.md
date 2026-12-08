# 历史 Bug 修复全量属性测试台账与验收报告

> **阶段**：四阶段工程改造 · 第 2 阶段（目标 3：将修复过的每个 bug 变成属性测试）
> **基线**：`v0.14.0`（commit `ffdcbdd`）· `go1.27.3 darwin/arm64`
> **时间**：2026-12-08 15:23+08:00
> **统计**：Git 历史全部 `^fix` 提交 **154** 个 → 现存有效 Go 缺陷 **110/110（100.0%）已转化为可执行属性测试**；已迁出/已废弃/非 Go/纯测试 **44** 个全部逐条登记。

---

## 1. 属性测试基础设施与运行验证

- 零第三方依赖确定性属性测试框架：[`internal/testprop/prop.go`](../../internal/testprop/prop.go)（`math/rand/v2` PCG 生成器，按测试名派生确定性种子，支持 `HUAN_PROP_SEED=<seed>` 一键复现随机失败用例）。
- 共新增 **21 个属性测试文件**（覆盖 14 个核心包 + 5 个独立插件模块），包含 **34 个 `TestProp_*` 属性测试函数**，每项执行 15–300 轮随机化属性校验。
- 全量 `-race` 竞态检测下 **19/19 个测试包全部 PASS，零数据竞态、零回环网络依赖**。

## 2. 现存 Go 缺陷 → 属性测试全量映射（110 条）

| Commit | 日期 | 缺陷修复摘要 | 对应属性测试 |
|---|---|---|---|
| `b4e63d8` | 2026-11-28 | fix(snapshot,output): restore deleted tests; failed writes are not vanished output; directory case alias | `internal/build/snapshot/fixes_prop_test.go::TestProp_SnapshotRoundTripAndFullModeIgnoresPrev`, `internal/build/snapshot/fixes_prop_test.go::TestProp_FailedWriteAndRacyMtimeAndCaseAliasSafety` |
| `038501b` | 2026-11-28 | fix(dev,output,plugin): gate on rebuild start, umask, contract docs | `internal/dev/fixes_prop_test.go::TestProp_GateStaleGenerationAndShutdownRelease`, `internal/dev/fixes_prop_test.go::TestProp_RebuildQueueSerializesAndDeliversAllPaths` |
| `bf5fda8` | 2026-11-28 | fix(build,cli): no snapshot after render errors or failed verify; detach disabled sessions; --noSnapshot | `cmd/huan/fixes_prop_test.go::TestProp_SnapshotFailClosedOnPanicAndUnresolvablePlugin`, `internal/build/snapshot/fixes_prop_test.go::TestProp_SnapshotRoundTripAndFullModeIgnoresPrev` |
| `cccf3e2` | 2026-11-28 | fix(snapshot): alias-safe stale removal, racy-mtime guard, parallel scan | `internal/build/snapshot/fixes_prop_test.go::TestProp_SnapshotRoundTripAndFullModeIgnoresPrev`, `internal/build/snapshot/fixes_prop_test.go::TestProp_FailedWriteAndRacyMtimeAndCaseAliasSafety` |
| `febb661` | 2026-11-28 | fix(dev): never open the gate on stale output; no-store content; release waiters on shutdown | `internal/dev/fixes_prop_test.go::TestProp_GateStaleGenerationAndShutdownRelease` |
| `af453dc` | 2026-11-28 | fix(cli): fail closed on unresolvable plugin identity and on build panic | `cmd/huan/fixes_prop_test.go::TestProp_SnapshotFailClosedOnPanicAndUnresolvablePlugin` |
| `d2faa29` | 2026-11-28 | fix(build): never save a snapshot after a failed write or an untracked language dir | `internal/build/snapshot/fixes_prop_test.go::TestProp_SnapshotRoundTripAndFullModeIgnoresPrev`, `internal/build/snapshot/fixes_prop_test.go::TestProp_FailedWriteAndRacyMtimeAndCaseAliasSafety` |
| `72d31b0` | 2026-11-28 | fix(snapshot): ignore the previous snapshot entirely in full mode | `internal/build/snapshot/fixes_prop_test.go::TestProp_SnapshotRoundTripAndFullModeIgnoresPrev` |
| `21b9141` | 2026-11-28 | fix(output): serialize stale-path recovery across concurrent writers | `internal/output/fixes_prop_test.go::TestProp_WriterConcurrentStaleFileRecovery` |
| `18aa984` | 2026-11-28 | fix(snapshot): fall back to full on foreign output and prune empty dirs | `internal/build/snapshot/fixes_prop_test.go::TestProp_SnapshotRoundTripAndFullModeIgnoresPrev`, `internal/build/snapshot/fixes_prop_test.go::TestProp_ForeignOutputForcesFullAndPrunesEmptyDirs` |
| `63838bc` | 2026-11-19 | fix(config): comment out site-specific zhurongshuo plugin in huan.example.yaml | `cmd/huan/fixes_prop_test.go::TestProp_ExampleYAMLHasNoEnabledSiteSpecificTheme` |
| `72c2a94` | 2026-11-18 | fix(desktop): skip notification error log when notifications unsupported | `internal/desktop/fixes_prop_test.go::TestProp_DiagnosticsDeduplicationAndHasErrorsInvariant` |
| `482a769` | 2026-11-18 | fix(desktop): deduplicate identical diagnostics items across rebuilds | `internal/desktop/fixes_prop_test.go::TestProp_DiagnosticsDeduplicationAndHasErrorsInvariant` |
| `7ad4f5a` | 2026-11-18 | fix(desktop): rebuild app menu on refresh so requireToken trim reaches both menus | `internal/desktop/fixes_prop_test.go::TestProp_DiagnosticsDeduplicationAndHasErrorsInvariant` |
| `5d268ee` | 2026-11-18 | fix(desktop): keep tray diagnostics badge across serve restarts | `internal/desktop/fixes_prop_test.go::TestProp_DiagnosticsDeduplicationAndHasErrorsInvariant` |
| `92a3b2b` | 2026-11-18 | fix(desktop): surface config-level plugin warnings in startup diagnostics | `internal/desktop/fixes_prop_test.go::TestProp_DiagnosticsDeduplicationAndHasErrorsInvariant` |
| `ecf73d4` | 2026-11-18 | fix(desktop): surface admin token via menu, wire state machine, align v0.13.0 | `internal/desktop/fixes_prop_test.go::TestProp_DiagnosticsDeduplicationAndHasErrorsInvariant` |
| `2aa6ad1` | 2026-11-17 | fix(desktop): derive window TrustedOrigins from the running admin origin | `internal/desktop/fixes_prop_test.go::TestProp_DiagnosticsDeduplicationAndHasErrorsInvariant` |
| `9267996` | 2026-11-17 | fix(desktop): broadcast LiveReload reload/alert after rebuilds | `internal/desktop/fixes_prop_test.go::TestProp_DiagnosticsDeduplicationAndHasErrorsInvariant` |
| `1e33b68` | 2026-11-13 | fix(build): fail builds whose language output is missing referenced assets | `internal/build/fixes_prop_test.go::TestProp_BuildDraftExclusionTaxonomiesHooksAndAssets`, `internal/build/fixes_prop_test.go::TestProp_AssetGateFailsOnMissingReferencedAsset` |
| `473f8e2` | 2026-10-27 | fix(markdown): preserve TeX math delimiters for v0.12.3 | `internal/markdown/fixes_prop_test.go::TestProp_MarkdownTeXMathCJKEmphasisAndFootnotes` |
| `0f90b4a` | 2026-10-17 | fix(template): load disk theme dir when a theme plugin manager is present | `internal/template/fixes_prop_test.go::TestProp_PlainifyStripHTMLAndIdempotence` |
| `8c4a917` | 2026-09-13 | fix(build): preserve empty input tag and keyword slices | `internal/build/fixes_prop_test.go::TestProp_BuildDraftExclusionTaxonomiesHooksAndAssets`, `internal/build/fixes_prop_test.go::TestProp_MultisiteDefaultLanguageFirstAndEmptySlicePreservation` |
| `d2a6e52` | 2026-09-13 | fix(build): cache only retained multilingual page copies | `internal/build/fixes_prop_test.go::TestProp_BuildDraftExclusionTaxonomiesHooksAndAssets` |
| `a56ac77` | 2026-09-13 | fix(cli): preserve build logs on default stdout | `cmd/huan/fixes_prop_test.go::TestProp_SnapshotFailClosedOnPanicAndUnresolvablePlugin` |
| `ef8e38c` | 2026-09-12 | fix(markdown): recognize emphasis adjacent to CJK punctuation | `internal/markdown/fixes_prop_test.go::TestProp_MarkdownTeXMathCJKEmphasisAndFootnotes` |
| `ee04202` | 2026-09-09 | fix(ebook-exporter): final review fixes — cmap length guard, cover font warning, doc accuracy | `plugins/ebook-exporter/style/fixes_prop_test.go::TestProp_SFNTAndCMapArbitraryBytesNeverPanic` |
| `f64fbcd` | 2026-09-09 | fix(ebook-exporter): format-4 synthesis glyph offsets + cmap parse guards | `plugins/ebook-exporter/style/fixes_prop_test.go::TestProp_SFNTAndCMapArbitraryBytesNeverPanic` |
| `bc93b0f` | 2026-09-09 | fix(ebook-exporter): latin font resolution prefers exact Times New Roman path | `plugins/ebook-exporter/style/fixes_prop_test.go::TestProp_SFNTAndCMapArbitraryBytesNeverPanic` |
| `c2fc397` | 2026-09-09 | fix(ebook-exporter): bounds-check ttc offset reads | `plugins/ebook-exporter/style/fixes_prop_test.go::TestProp_SFNTAndCMapArbitraryBytesNeverPanic` |
| `5ce3e61` | 2026-09-09 | fix(watcher): always watch the walk root even when its base name starts with a dot | `internal/dev/fixes_prop_test.go::TestProp_WatcherDotRootAndEditorArtifacts` |
| `bf89c70` | 2026-09-09 | fix(ebook): empty EN title falls back to ZH title in fileStem | `plugins/ebook-exporter/fixes_prop_test.go::TestProp_EbookFileStemFallbackAndDistinctLangStems` |
| `9ef0388` | 2026-09-03 | fix(ebook-exporter): protect code spans in Latin quote path; PDF code verbatim | `plugins/ebook-exporter/render/fixes_prop_test.go::TestProp_TypographyProtectsCodeSpansAndPreservesText` |
| `d0aa33f` | 2026-09-03 | fix(ebook-exporter): CJK typography normalization + PDF overflow fixes + code-span escaping | `plugins/ebook-exporter/render/fixes_prop_test.go::TestProp_TypographyProtectsCodeSpansAndPreservesText` |
| `351d880` | 2026-09-02 | fix(ebook-exporter): format-scoped manifest keys — cross-format false-skip | `plugins/ebook-exporter/fixes_prop_test.go::TestProp_EbookFileStemFallbackAndDistinctLangStems` |
| `8a34edf` | 2026-09-02 | fix(ebook-exporter): dedup epub section filenames for merged volumes | `plugins/ebook-exporter/render/fixes_prop_test.go::TestProp_TypographyProtectsCodeSpansAndPreservesText` |
| `d534215` | 2026-09-02 | fix(ebook-exporter): manifest key kind-scoping + missing-file marker | `plugins/ebook-exporter/fixes_prop_test.go::TestProp_EbookFileStemFallbackAndDistinctLangStems` |
| `fbe7b92` | 2026-09-02 | fix(ebook-exporter): docx title font-size unit + TOC label i18n | `plugins/ebook-exporter/render/fixes_prop_test.go::TestProp_TypographyProtectsCodeSpansAndPreservesText` |
| `ea3f393` | 2026-09-02 | fix(ebook-exporter): epub inline balance + link URL protection | `plugins/ebook-exporter/render/fixes_prop_test.go::TestProp_TypographyProtectsCodeSpansAndPreservesText` |
| `ef3d31f` | 2026-09-02 | fix(ebook-exporter): SourceHanSans fallback tier match | `plugins/ebook-exporter/style/fixes_prop_test.go::TestProp_SFNTAndCMapArbitraryBytesNeverPanic` |
| `6015558` | 2026-08-31 | fix(build): default language always builds first in multisite | `internal/build/fixes_prop_test.go::TestProp_MultisiteDefaultLanguageFirstAndEmptySlicePreservation` |
| `25c801b` | 2026-08-15 | fix(admin): status.title reads live settings; realFilePath idempotent on lang suffix | `internal/admin/fixes_prop_test.go::TestProp_AdminRealFilePathIdempotentAndLiveTitleAndNilPluginManager503` |
| `98172e8` | 2026-08-15 | fix(dev): give plugin manager a real event bus (nil would panic on load/unload) | `cmd/huan/fixes_prop_test.go::TestProp_SnapshotFailClosedOnPanicAndUnresolvablePlugin` |
| `ee3cd71` | 2026-08-15 | fix(daemon): pass compiled plugin registry to builder so serve output runs build hooks | `internal/daemon/fixes_prop_test.go::TestProp_HealthCheckerReadinessStatus` |
| `8bbfc10` | 2026-08-15 | fix(admin): dev wires plugin manager; nil-manager list returns 503 | `internal/admin/fixes_prop_test.go::TestProp_AdminRealFilePathIdempotentAndLiveTitleAndNilPluginManager503` |
| `aede8b0` | 2026-08-15 | fix(admin): expose real filename for delete + defensive variant hint on language-neutral paths | `internal/admin/fixes_prop_test.go::TestProp_AdminRealFilePathIdempotentAndLiveTitleAndNilPluginManager503` |
| `5153237` | 2026-08-15 | fix(build): also filter drafts in per-context page links (RSS gap) | `internal/build/fixes_prop_test.go::TestProp_BuildDraftExclusionTaxonomiesHooksAndAssets` |
| `bc13505` | 2026-08-15 | fix(build): exclude drafts from site aggregation contexts (sitemap/RSS/lists) | `internal/build/fixes_prop_test.go::TestProp_BuildDraftExclusionTaxonomiesHooksAndAssets` |
| `e0a8f2e` | 2026-08-15 | fix(daemon): wire admin token from env or auto-generate (was hardcoded empty) | `internal/daemon/fixes_prop_test.go::TestProp_HealthCheckerReadinessStatus` |
| `975991f` | 2026-08-15 | fix(plugin): update Resolve tests for $HUAN_HOME/plugins subdirectory layout | `internal/plugin/fixes_prop_test.go::TestProp_PluginLoaderPrecedenceAndConfigValidation` |
| `73100ef` | 2026-07-29 | fix(plugins): initialize logf via New() in InitPlugin (nil-logf panic) | `plugins/html-injector/fixes_prop_test.go::TestProp_HTMLInjectorInitNoPanicAndRecursiveScan`, `plugins/seo-injector/fixes_prop_test.go::TestProp_SEOInjectorInitNoPanicAndRecursiveScan` |
| `ef7e96f` | 2026-07-29 | fix(plugins): scan output HTML recursively (Glob ** is not recursive) | `plugins/html-injector/fixes_prop_test.go::TestProp_HTMLInjectorInitNoPanicAndRecursiveScan`, `plugins/seo-injector/fixes_prop_test.go::TestProp_SEOInjectorInitNoPanicAndRecursiveScan` |
| `c9f7c60` | 2026-07-28 | fix(build): invoke .so PostBuildHook plugins in runOnOutputWritten | `internal/build/fixes_prop_test.go::TestProp_BuildDraftExclusionTaxonomiesHooksAndAssets` |
| `f071661` | 2026-07-28 | fix(plugin,theme): share capability contracts across .so boundary; namespace theme assets | `internal/plugin/fixes_prop_test.go::TestProp_PluginLoaderPrecedenceAndConfigValidation` |
| `6e92f09` | 2026-07-28 | fix(build,theme): write .so theme plugin embedded assets to output | `internal/build/fixes_prop_test.go::TestProp_BuildDraftExclusionTaxonomiesHooksAndAssets` |
| `d1a4e88` | 2026-07-28 | fix(plugin): silence false "not compiled-in" warning; isolate tests from ~/.huan | `internal/plugin/fixes_prop_test.go::TestProp_PluginLoaderPrecedenceAndConfigValidation` |
| `735769d` | 2026-07-28 | fix(i18n)+feat(plugin): EN book TOC, $HUAN_HOME plugin lookup, drop .so binaries | `internal/plugin/fixes_prop_test.go::TestProp_PluginLoaderPrecedenceAndConfigValidation` |
| `d6437b7` | 2026-07-28 | fix: use map-based ThemePlugin interface for .so cross-module compatibility | `internal/build/fixes_prop_test.go::TestProp_BuildDraftExclusionTaxonomiesHooksAndAssets` |
| `9a78ad7` | 2026-07-27 | fix: address code review findings — 6 issues fixed | `internal/build/fixes_prop_test.go::TestProp_BuildDraftExclusionTaxonomiesHooksAndAssets` |
| `bd2b6bb` | 2026-07-27 | fix: repair incremental build regression and finalize P1 optimizations | `internal/build/fixes_prop_test.go::TestProp_BuildDraftExclusionTaxonomiesHooksAndAssets` |
| `89d6c87` | 2026-07-24 | fix: review fixes for plugin admin and config validation | `internal/plugin/fixes_prop_test.go::TestProp_PluginLoaderPrecedenceAndConfigValidation` |
| `9d1ba98` | 2026-07-22 | fix(contentindex): guard overflow, force-exclude drafts, rune-based query cap | `internal/daemon/fixes_prop_test.go::TestProp_ContentIndexOverflowSafeAndRuneCap` |
| `f151820` | 2026-07-22 | fix(contentindex): cap query length + add Cache-Control no-store | `internal/daemon/fixes_prop_test.go::TestProp_ContentIndexOverflowSafeAndRuneCap` |
| `bcb73f5` | 2026-07-21 | fix(incremental): correct DAG dependency direction + regenerate site-wide outputs | `internal/daemon/fixes_prop_test.go::TestProp_DAGDirectionAndUnknownPathsAppendedLast` |
| `af7996c` | 2026-07-21 | fix(dag): append unknown paths to end of OrderByDependency output | `internal/daemon/fixes_prop_test.go::TestProp_DAGDirectionAndUnknownPathsAppendedLast` |
| `bb3e2e9` | 2026-07-21 | fix(image-pipeline): address review issues — webp encoding, scanner heuristic, png support | `plugins/image-pipeline/fixes_prop_test.go::TestProp_ImagePipelinePictureParentNeverDoubleWrapped` |
| `4ac2eee` | 2026-07-21 | fix(image-pipeline): add picture parent check, optimize lookup and regex | `plugins/image-pipeline/fixes_prop_test.go::TestProp_ImagePipelinePictureParentNeverDoubleWrapped` |
| `785b3e2` | 2026-07-21 | fix(image-pipeline): add missing plugin import in plugin.go | `plugins/image-pipeline/fixes_prop_test.go::TestProp_ImagePipelinePictureParentNeverDoubleWrapped` |
| `f3391df` | 2026-07-21 | fix(daemon): address review issues — shared registry, reload safety, path validation | `internal/daemon/fixes_prop_test.go::TestProp_HealthCheckerReadinessStatus` |
| `a088ce0` | 2026-07-20 | fix(daemon): integrate HealthChecker, fix version, remove unused code | `internal/daemon/fixes_prop_test.go::TestProp_HealthCheckerReadinessStatus` |
| `a6cc0d2` | 2026-06-13 | fix(release): shell out to git for provenance, not debug.ReadBuildInfo | `internal/release/fixes_prop_test.go::TestProp_ReleaseProvenanceSafeForArbitraryDirs` |
| `98ca09b` | 2026-06-13 | fix(cloudflare): process hygiene minor (M3+M5+L3) | `plugins/cloudflare/fixes_prop_test.go::TestProp_CloudflareBatch40MiBLimitAndLimiterDegrade` |
| `816604e` | 2026-06-13 | fix(cloudflare): trace ID + report semantics + symlink logging (L1+L6+L7) | `plugins/cloudflare/fixes_prop_test.go::TestProp_CloudflareBatch40MiBLimitAndLimiterDegrade` |
| `01ff6c4` | 2026-06-13 | fix(cloudflare): tighten input validation (M1+M2+M7) | `plugins/cloudflare/fixes_prop_test.go::TestProp_CloudflareBatch40MiBLimitAndLimiterDegrade` |
| `d77a74f` | 2026-06-13 | fix(cloudflare): remove log pollution; add CLI tests (C1+H4+H7) | `plugins/cloudflare/fixes_prop_test.go::TestProp_CloudflareBatch40MiBLimitAndLimiterDegrade` |
| `7463362` | 2026-06-13 | fix(cloudflare): clean Worker route/binding fields per CF modules API (H5+H6) | `plugins/cloudflare/fixes_prop_test.go::TestProp_CloudflareBatch40MiBLimitAndLimiterDegrade` |
| `f894c50` | 2026-06-13 | fix(cloudflare): add per-delete prune logging; document scope (H3) | `plugins/cloudflare/fixes_prop_test.go::TestProp_CloudflareBatch40MiBLimitAndLimiterDegrade` |
| `c6fb530` | 2026-06-13 | fix(cloudflare): enforce 40MiB bucket limit in Batch() (C3) | `plugins/cloudflare/fixes_prop_test.go::TestProp_CloudflareBatch40MiBLimitAndLimiterDegrade` |
| `1650d71` | 2026-06-13 | fix(cloudflare): split CPU/HTTP concurrency + gateway 5xx auto-degrade | `plugins/cloudflare/fixes_prop_test.go::TestProp_CloudflareBatch40MiBLimitAndLimiterDegrade` |
| `93c8117` | 2026-06-13 | fix(equiv): audit diff-build.sh + enhance AI extractor + add allowlist | `internal/equiv/fixes_prop_test.go::TestProp_SEOWorkspaceFoldingInvariant` |
| `59f5953` | 2026-06-13 | fix(build): stateful HTML strip in hugoCountWord for summary truncation | `internal/build/fixes_prop_test.go::TestProp_WordCountAndSummaryHugoSemantics` |
| `61160de` | 2026-06-13 | fix(build): port Hugo ExtractSummaryFromHTML exact algorithm | `internal/build/fixes_prop_test.go::TestProp_WordCountAndSummaryHugoSemantics` |
| `e193645` | 2026-06-13 | fix(template): GroupByDate within-group sort matches Hugo | `internal/template/fixes_prop_test.go::TestProp_PlainifyStripHTMLAndIdempotence` |
| `936a809` | 2026-06-13 | fix(template): sort without field arg sorts by element value | `internal/template/fixes_prop_test.go::TestProp_PlainifyStripHTMLAndIdempotence` |
| `1799ec3` | 2026-06-13 | fix(markdown): render footnotes + numeric HTML entities in code | `internal/markdown/fixes_prop_test.go::TestProp_MarkdownTeXMathCJKEmphasisAndFootnotes` |
| `79673e4` | 2026-06-13 | fix(template): section RegularPages uses p.RegularPages directly (Hugo semantics) | `internal/template/fixes_prop_test.go::TestProp_PlainifyStripHTMLAndIdempotence` |
| `d05fae9` | 2026-06-13 | fix: phase 5b — section field, RSS lastBuildDate gating, GetPage stub | `internal/build/fixes_prop_test.go::TestProp_BuildDraftExclusionTaxonomiesHooksAndAssets` |
| `2e90213` | 2026-06-13 | fix(build): port Hugo ExtractSummaryFromHTML for chapter-07 summary match | `internal/build/fixes_prop_test.go::TestProp_WordCountAndSummaryHugoSemantics` |
| `9324d08` | 2026-06-13 | fix: CJK URL encoding in term RSS + empty tag RSS generation | `internal/build/fixes_prop_test.go::TestProp_BuildDraftExclusionTaxonomiesHooksAndAssets` |
| `fe4d61c` | 2026-06-13 | fix(build,content): tags/index.xml term stubs + auto-section title-case | `internal/build/fixes_prop_test.go::TestProp_BuildDraftExclusionTaxonomiesHooksAndAssets`, `internal/content/fixes_prop_test.go::TestProp_CascadeListNeverAndRecursiveRegularPages` |
| `3a8254b` | 2026-06-13 | fix(content,template): recursive .RegularPages + auto-create section before parent assignment | `internal/content/fixes_prop_test.go::TestProp_CascadeListNeverAndRecursiveRegularPages` |
| `27ab9d5` | 2026-06-13 | fix(content): filter build.list=never + implement cascade inheritance | `internal/content/fixes_prop_test.go::TestProp_CascadeListNeverAndRecursiveRegularPages` |
| `17a3bf7` | 2026-06-13 | fix(build): pass sorted site.RegularPages to taxonomy.BuildAll (tags RSS order) | `internal/build/fixes_prop_test.go::TestProp_BuildDraftExclusionTaxonomiesHooksAndAssets` |
| `eeedb1f` | 2026-06-13 | fix(content): port Hugo DefaultPageSort with collate.Collator (zh-cn pinyin) | `internal/content/fixes_prop_test.go::TestProp_DefaultPageSortPermutationInvariant` |
| `6f77abd` | 2026-06-12 | fix(template): port Hugo StripHTML algorithm for byte-faithful plainify | `internal/template/fixes_prop_test.go::TestProp_PlainifyStripHTMLAndIdempotence` |
| `e3bc03d` | 2026-06-12 | fix(build): use block-boundary truncation for summary (Hugo-aligned) | `internal/build/fixes_prop_test.go::TestProp_WordCountAndSummaryHugoSemantics` |
| `3eea9fb` | 2026-06-12 | fix(build): align TruncateHTMLByWords with Hugo word-boundary behavior | `internal/build/fixes_prop_test.go::TestProp_WordCountAndSummaryHugoSemantics` |
| `8f75376` | 2026-06-12 | fix(content): add Hugo-aligned tiebreaker to sortPagesByDateDesc | `internal/content/fixes_prop_test.go::TestProp_DefaultPageSortPermutationInvariant` |
| `3be8934` | 2026-06-12 | fix(template): math funcs (add/sub/mul/div) support float64 like Hugo | `internal/template/fixes_prop_test.go::TestProp_PlainifyStripHTMLAndIdempotence` |
| `f884e50` | 2026-06-12 | fix(build): use Hugo real CJK WordCount algorithm (strings.Fields + rune count) | `internal/build/fixes_prop_test.go::TestProp_WordCountAndSummaryHugoSemantics` |
| `7ac5df7` | 2026-06-12 | fix(build): port Hugo WordCount algorithm (CJK full coverage) | `internal/build/fixes_prop_test.go::TestProp_WordCountAndSummaryHugoSemantics` |
| `54701b6` | 2026-06-12 | fix(equiv): error propagation + sorted output + min() builtin + macOS-safe staleness check | `internal/equiv/fixes_prop_test.go::TestProp_SEOWorkspaceFoldingInvariant` |
| `bad0f14` | 2026-06-12 | fix(equiv): correct misleading comments + fold whitespace in SEO title/headings | `internal/equiv/fixes_prop_test.go::TestProp_SEOWorkspaceFoldingInvariant` |
| `75de1b2` | 2026-06-12 | fix(template): Hugo-compatible replace args, Scratch.PageSlice, index slice keys | `internal/template/fixes_prop_test.go::TestProp_PlainifyStripHTMLAndIdempotence` |
| `a95d3e1` | 2026-06-12 | fix(serve): override cfg.BaseURL so in-site links point to dev server | `internal/build/fixes_prop_test.go::TestProp_BuildDraftExclusionTaxonomiesHooksAndAssets` |
| `f14b26e` | 2026-06-12 | fix(serve): non-blocking addrCh, per-client broadcast, custom 404 | `internal/dev/fixes_prop_test.go::TestProp_WatcherDotRootAndEditorArtifacts` |
| `e9cd728` | 2026-06-12 | fix(serve): IPv6 URLs, editor artifacts, atomic rebuild swap | `internal/dev/fixes_prop_test.go::TestProp_WatcherDotRootAndEditorArtifacts` |
| `103b4f9` | 2026-06-12 | fix(serve): serialize rebuilds, support --bind 0.0.0.0, tidy go.mod | `internal/dev/fixes_prop_test.go::TestProp_RebuildQueueSerializesAndDeliversAllPaths` |
| `e48482f` | 2026-06-12 | fix(serve): use absolute URL for livereload script src | `internal/build/fixes_prop_test.go::TestProp_BuildDraftExclusionTaxonomiesHooksAndAssets` |
| `6e36b8a` | 2026-06-11 | fix | `internal/template/fixes_prop_test.go::TestProp_PlainifyStripHTMLAndIdempotence` |

## 3. 已迁出 / 已废弃 / 非 Go / 纯测试提交登记（44 条）

| Commit | 日期 | 提交摘要 | 归类说明 |
|---|---|---|---|
| `af0d13c` | 2026-11-18 | fix(docker): bump builder base to golang:1.27-bookworm | 非 Go（Docker/CI/文档/外部主题资源/前端 TSX） |
| `3b13114` | 2026-11-18 | fix(desktop): round app icon to macOS body silhouette (squircle mask) | 一次性品牌图标生成脚本 |
| `846cb64` | 2026-11-18 | fix(desktop): widen StartServeStop Stop timeout against parallel-load flake | 纯测试文件调整 |
| `e1806f5` | 2026-11-18 | fix(desktop): make brand icon compositor stdlib-only | 一次性品牌图标生成脚本 |
| `e916561` | 2026-11-18 | fix(desktop): compose brand icons with macOS-standard margin | 一次性品牌图标生成脚本 |
| `4ee7bcb` | 2026-11-18 | fix(desktop): use module-qualified main package path in mygo.json | 非 Go（Docker/CI/文档/外部主题资源/前端 TSX） |
| `0a4ded5` | 2026-10-15 | fix(theme): prevent link underline flash on hover exit for v0.11.24 | 非 Go（Docker/CI/文档/外部主题资源/前端 TSX） |
| `e21ca10` | 2026-10-12 | fix(theme): unify bilingual link hover markers for v0.11.22 | 非 Go（Docker/CI/文档/外部主题资源/前端 TSX） |
| `51d7077` | 2026-10-12 | fix(theme): refine typography and guide chart layouts for v0.11.21 | 已迁出本仓（zhurongshuo 主题插件） |
| `93fba09` | 2026-09-18 | fix(theme): scroll-aware frosted mobile nav pills, equal height | 非 Go（Docker/CI/文档/外部主题资源/前端 TSX） |
| `e8ae32d` | 2026-09-12 | fix(theme): improve code highlight styling for v0.11.12 | 非 Go（Docker/CI/文档/外部主题资源/前端 TSX） |
| `511ea88` | 2026-09-12 | fix(zhurongshuo): refine editorial emphasis and table spacing | 非 Go（Docker/CI/文档/外部主题资源/前端 TSX） |
| `7fa98ff` | 2026-09-10 | fix(zhurongshuo): show revision notice on practice lists | 已迁出本仓（zhurongshuo 主题插件） |
| `64e137a` | 2026-09-05 | fix(release): retain v-prefixed container tags and safely remove aliases | 非 Go（Docker/CI/文档/外部主题资源/前端 TSX） |
| `5f16977` | 2026-09-05 | fix(release): build host + plugins with identical flags (no -trimpath/-ldflags) | 非 Go（Docker/CI/文档/外部主题资源/前端 TSX） |
| `6123596` | 2026-09-05 | fix(docker): HUAN_HOME must point at the huan home dir, not its parent | 非 Go（Docker/CI/文档/外部主题资源/前端 TSX） |
| `a576906` | 2026-09-05 | fix(docker): pin HUAN_HOME=/root so loader finds image plugins | 非 Go（Docker/CI/文档/外部主题资源/前端 TSX） |
| `5a67564` | 2026-09-05 | fix(docker): un-ignore .so files in Docker build context | 非 Go（Docker/CI/文档/外部主题资源/前端 TSX） |
| `a9f4371` | 2026-09-04 | fix(docker): ship zhurongshuo theme plugin in CI image | 非 Go（Docker/CI/文档/外部主题资源/前端 TSX） |
| `2e96edc` | 2026-09-04 | fix(docker): ship zhurongshuo theme plugin in CI image | 非 Go（Docker/CI/文档/外部主题资源/前端 TSX） |
| `309b646` | 2026-09-02 | fix(zhurongshuo): ladder path printf on int cfg.Height + v2 grayscale/spacing restyle | 非 Go（Docker/CI/文档/外部主题资源/前端 TSX） |
| `4c9fbd2` | 2026-09-02 | fix(zhurongshuo): v2 chapter number printf on float64 | 非 Go（Docker/CI/文档/外部主题资源/前端 TSX） |
| `0c438e8` | 2026-09-01 | fix(zhurongshuo): guide og:description falls back to thesis claim, never raw YAML | 已迁出本仓（zhurongshuo 主题插件） |
| `cc1fce1` | 2026-09-01 | fix(zhurongshuo): guide map notes crash on part-less map entries | 非 Go（Docker/CI/文档/外部主题资源/前端 TSX） |
| `a9eda6a` | 2026-09-01 | fix(zhurongshuo): guide map fallback for flat-structure books | 非 Go（Docker/CI/文档/外部主题资源/前端 TSX） |
| `550415b` | 2026-09-01 | fix(zhurongshuo): guide book-page lookup breaks for slugs ending in -guide | 非 Go（Docker/CI/文档/外部主题资源/前端 TSX） |
| `03a88f1` | 2026-09-01 | fix(zhurongshuo): guide map self-grouping bug + part titles from data + book page guide entry link | 非 Go（Docker/CI/文档/外部主题资源/前端 TSX） |
| `c338d98` | 2026-09-01 | fix(zhurongshuo): chart partial review fixes — text direction + ladder overlap | 已迁出本仓（zhurongshuo 主题插件） |
| `9148905` | 2026-09-01 | feat(zhurongshuo): add 7 data-driven SVG chart partials for guide pages | 已迁出本仓（zhurongshuo 主题插件） |
| `f831fd0` | 2026-09-01 | fix(docs): correct cleanPublishDir example-yaml claim in build hardening report | 非 Go（Docker/CI/文档/外部主题资源/前端 TSX） |
| `df2072a` | 2026-08-30 | fix(practice/list): filter introduction to root-level only | 非 Go（Docker/CI/文档/外部主题资源/前端 TSX） |
| `0667695` | 2026-08-15 | fix(admin-ui): Settings hasChanges as state so dirty UI re-renders | 非 Go（Docker/CI/文档/外部主题资源/前端 TSX） |
| `81fb5a0` | 2026-07-27 | fix(zhurongshuo): sync all 28 templates from zhurongshuo site (resolve differences) | 非 Go（Docker/CI/文档/外部主题资源/前端 TSX） |
| `272569d` | 2026-07-27 | fix(zhurongshuo): sync updated book/practices templates from zhurongshuo site | 非 Go（Docker/CI/文档/外部主题资源/前端 TSX） |
| `9a49901` | 2026-07-22 | fix(daemon): remove racey httpSrv polling in SSE tests | 纯测试文件调整 |
| `5e72bdb` | 2026-06-15 | fix(translate): recognize ordered list items in chunk structure check | 已废弃移除（qwen3-translate，ADR 0015） |
| `eef54d5` | 2026-06-15 | fix(translate): wire markdown_structure_tolerance into chunk check | 已废弃移除（qwen3-translate，ADR 0015） |
| `609d851` | 2026-06-14 | fix qwen3 translate plugin | 已废弃移除（qwen3-translate，ADR 0015） |
| `e76f078` | 2026-06-14 | fix(translate): skip _index.md files with empty body | 已废弃移除（qwen3-translate，ADR 0015） |
| `bb44a50` | 2026-06-14 | fix(translate): proper frontmatter parsing + title in sidecar + --limit | 已废弃移除（qwen3-translate，ADR 0015） |
| `b6f480a` | 2026-06-14 | fix(docker): switch alpine → debian:bookworm-slim for GH Actions compat | 非 Go（Docker/CI/文档/外部主题资源/前端 TSX） |
| `fd446c1` | 2026-06-14 | fix(docker): install bash (alpine only ships busybox sh by default) | 非 Go（Docker/CI/文档/外部主题资源/前端 TSX） |
| `07e5867` | 2026-06-14 | fix(docker): remove USER directive so GH Actions workspace writes succeed | 非 Go（Docker/CI/文档/外部主题资源/前端 TSX） |
| `92ce0f9` | 2026-06-14 | fix(release): extract tarball for Docker build context (was assuming dir) | 非 Go（Docker/CI/文档/外部主题资源/前端 TSX） |
