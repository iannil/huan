# 基于快照的增量构建（阶段一）Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** `huan build` / `huan dev` 每次仍完整渲染，但只把与上次快照不同的文件落盘、只删多余文件、只让插件处理变化的文件，结果与干净全量构建逐字节一致。

**Architecture:** 新包 `internal/build/snapshot` 持有快照、增量会话与磁盘核对；`output.Writer` 通过一个小接口向会话询问「这个文件要不要写」；管线在每个语言的静态拷贝之后依次做删除、钩子、钩子后扫描、门禁；会话由 `build` / `dev` 命令创建并收尾，为空时一切行为与今天相同。dev 另加请求闸门，保证浏览器只读到最新版本。

**Tech Stack:** Go 1.27（标准库 `crypto/sha256`、`encoding/gob` 或等价，不新增第三方依赖）、现有 `internal/observability`、cobra。

**Spec:** `docs/superpowers/specs/2026-11-28-incremental-build-snapshot-design.md`（执行者须同时阅读；本计划只实现其阶段一）。

## Global Constraints

- 增量构建后的发布目录必须与同源码、同二进制、同插件、同参数的干净全量构建逐字节一致（文件集合与内容）。
- 会话为 `nil` 时（`deploy --build`、daemon、现有测试）行为零变化；现有 `go test ./...` 必须保持全绿。
- 任何拿不准的情况退回全量并给出原因码；永不静默跳过未适配的插件。
- 变化判定以内容哈希（SHA-256）为准，大小 + 修改时间只作免哈希快速路径。
- 快照固定存放在 `<项目根>/.huan/snapshots/<发布目录相对路径的安全化名字>/`，不随 `--cacheDir` 迁移；格式与机器无关（不写绝对路径）。
- 不新增第三方依赖；不改变 400ms 防抖；不改 daemon 的 DAG 增量路径。
- 代码与标识符用英文，文档与提交说明正文可中文；结构化日志走 `internal/observability`，埋点不混入业务逻辑。
- 批量改动前把原文件备份到 `/backup` 对应相对路径（CLAUDE.md 约定）。
- 环境（用户 2026-11-28 13:43 决定）：本机（Parallels Linux 虚拟机）没有 Go，**不安装**。所有代码在未编译、未运行的状态下写成，全部测试由用户在 Mac 宿主机上运行。因此：凡步骤写「运行确认失败 / 通过」的，在本机一律改为「静态自查」——逐个打开被调用的现有函数核对签名与导入路径、检查无循环导入、检查每个新标识符都有定义——并把该命令记入 `docs/progress/2026-11-28-incremental-build-snapshot.md` 的「待 Mac 运行」清单。任何报告都不得声称测试通过或代码可编译。Mac 上运行时带 `HUAN_HOME=$(mktemp -d)` 隔离，`.so` 插件须与宿主同树编译。
- 代表性性能数字只能在用户的 Mac 上测，并记录 load1；本计划内不得把虚拟机上的耗时写成结论。
- 每个任务结束时把进展追加到 `docs/progress/2026-11-28-incremental-build-snapshot.md`（带实际时间）并回勾本文件的 checkbox。

## Review Focus

1. **发布目录被外部改动**：有人手工改了或删了 `docs/` 里的某个文件 → 下次增量构建必须把它恢复成正确内容。（Task 3）
2. **路径形态变化**：某产物从文件变成目录或反过来（`a.html` → `a/index.html`），旧文件挡住新目录 → 构建必须成功且旧路径消失。（Task 4）
3. **构建被杀或并发构建**：上次构建中途被杀，或 dev 运行时另起一个 `build` 指向同一发布目录 → 不得损坏快照；被杀后下次走全量，并发时后到者不使用也不保存快照。（Task 2、Task 7）
4. **非 ASCII 路径**：中文路径在 macOS 上的 Unicode 归一化与写入时不同 → 磁盘核对不得把它判为「多余文件」而误删。（Task 3）
5. **dev 连续保存**：重建进行中又保存了一次 → 浏览器请求必须等到最后一次重建完成，不得在两次重建之间拿到中间版本。（Task 10）

---

## File Structure

| 文件 | 责任 |
|---|---|
| `internal/build/snapshot/snapshot.go` | 快照类型、编解码、原子保存、位置计算、进行中标记、目录锁 |
| `internal/build/snapshot/decide.go` | 原因码与「可否增量」判定 |
| `internal/build/snapshot/verify_disk.go` | 磁盘可信性检查、删除快照外文件 |
| `internal/build/snapshot/session.go` | `Session` / `LangSession`：登记产出、删除、清单、钩子后扫描、收尾 |
| `internal/build/snapshot/compare.go` | 两棵目录树逐文件比对（`--verify` 用） |
| `internal/output/recorder.go` | `Recorder` 接口、原子写入、写盘器计数 |
| `internal/output/writer.go` | 接入 `Recorder`（修改） |
| `pkg/plugin/hook.go` | `OutputDelta` / `OutputReport` / `IncrementalPostBuildHook`（修改） |
| `internal/build/pipeline_incremental.go` | 管线中的删除、钩子分发、扫描、门禁过滤 |
| `internal/build/build.go` `pipeline_setup.go` `pipeline_write.go` `asset_gate.go` `multisite.go` | 接线（修改） |
| `cmd/huan/build_snapshot.go` | 命令层：头部指纹、会话创建与收尾、摘要 |
| `cmd/huan/build_verify.go` | `--verify` |
| `internal/dev/gate.go` | dev 请求闸门 |
| `cmd/huan/dev.go` `internal/dev/server.go` `internal/dev/watcher.go` | dev 接线（修改） |
| `plugins/{seo-injector,html-injector,diagram-renderer,sitemap-enhancer}/plugin.go` | 适配增量接口（修改） |
| `internal/build/incremental_equivalence_test.go` | 差分测试套件 |

---

### Task 1: 快照类型与持久化

**Files:**
- Create: `internal/build/snapshot/snapshot.go`
- Test: `internal/build/snapshot/snapshot_test.go`

**Interfaces — Produces:**

```go
package snapshot

const FormatVersion = 1

type Hash [32]byte
type Source uint8
const ( SourceCore Source = iota + 1; SourceStatic; SourceDerived )

type Entry struct {
    Path      string            // slash-separated, relative to publish root
    Lang      string            // owning language code ("" for single-language)
    Source    Source
    CoreHash  Hash              // core: bytes handed to disk before plugins; static: source file content
    SrcSize   int64             // static only
    SrcModNS  int64             // static only
    FinalHash Hash              // on-disk content after all plugins
    Size      int64
    ModNS     int64
    Unsettled bool
    Ext       map[string][]byte // reserved for phase 2; round-trips untouched
}

type PluginID struct{ Name, Hash string } // Hash "builtin" for compiled-in plugins

type Params struct {
    IncludeDrafts, IncludeFuture, IncludeExpired, InjectLiveReload bool
    BaseURLOverride, LiveReloadURL, StrictI18N string
    MinifyOverride string // "", "true", "false"
}

type Header struct {
    Format     int
    Executable string
    Plugins    []PluginID // sorted by Name
    ConfigHash Hash
    Params     Params
}

type Snapshot struct {
    Header  Header
    Entries map[string]*Entry
}

func Dir(projectRoot, publishDir string) string        // <projectRoot>/.huan/snapshots/<safe name>
func Load(dir string) (*Snapshot, error)               // os.ErrNotExist when absent
func (s *Snapshot) Save(dir string) error              // temp file + rename
func MarkInProgress(dir string) error
func ClearInProgress(dir string) error
func InProgress(dir string) bool
func Lock(dir string) (unlock func(), ok bool, err error) // non-blocking exclusive lock
```

- [ ] **Step 2: 写失败测试** `snapshot_test.go`：
  - `TestSaveLoadRoundTrip`：含三种 `Source`、`Unsettled=true`、非 ASCII 路径 `posts/法不净空/index.html`、`Ext{"k":[]byte{1}}` 的快照保存后读回，`reflect.DeepEqual`。
  - `TestLoadMissingReturnsNotExist`：`errors.Is(err, os.ErrNotExist)`。
  - `TestLoadCorruptReturnsError`：往快照文件写入随机字节，`Load` 返回非 nil、非 `ErrNotExist` 的错误且不 panic。
  - `TestSaveIsAtomic`：保存后目录内不存在临时文件；对只读目录保存返回错误且旧快照内容不变。
  - `TestDirIsUnderProjectRoot`：`Dir("/p/site", "/p/site/docs") == "/p/site/.huan/snapshots/docs"`；`Dir("/p/site", "/elsewhere/out")` 仍位于 `/p/site/.huan/snapshots/` 下且不含路径分隔符之外的不安全字符。
  - `TestInProgressMarker`：Mark → `InProgress` 为 true → Clear → false。
  - `TestLockExcludesSecondHolder`：第二次 `Lock` 返回 `ok=false`；`unlock` 后可再次获得。
- [ ] **Step 3: 运行确认失败。** `go test ./internal/build/snapshot/` → 编译失败（包不存在）。
- [ ] **Step 4: 实现。** 编码用 `encoding/gob` 加 8 字节魔数与格式版本前缀；锁沿用 `internal/build/markdown_lock_unix.go` / `markdown_lock_other.go` 的平台拆分方式（非 unix 平台 `Lock` 返回 `ok=false`，即该平台不做增量）。
- [ ] **Step 5: 运行确认通过，** 并加一条基准 `BenchmarkSaveLoad9000`（9000 条目），记录结果到 progress 文档（规格目标读写合计 < 20ms；虚拟机上超标只记录不阻塞）。
- [ ] **Step 6: Commit** `feat(snapshot): add build snapshot types and persistence`

---

### Task 2: 「可否增量」判定

**Files:**
- Create: `internal/build/snapshot/decide.go`
- Test: `internal/build/snapshot/decide_test.go`

**Interfaces — Produces:**

```go
type Reason string // "" means incremental
const (
    ReasonNoSnapshot Reason = "no_snapshot";            ReasonUnreadable = "snapshot_unreadable"
    ReasonFormat = "format_changed";                    ReasonExecutable = "executable_changed"
    ReasonPlugins = "plugins_changed";                  ReasonConfig = "config_changed"
    ReasonParams = "params_changed";                    ReasonInProgress = "previous_build_incomplete"
    ReasonNoOutputDir = "output_dir_missing";           ReasonPluginNotIncremental = "plugin_not_incremental"
    ReasonForced = "forced_full";                       ReasonParallelLanguages = "parallel_languages"
    ReasonNoClean = "clean_disabled";                   ReasonImageProcessor = "image_processor"
    ReasonThemeHooks = "theme_hooks";                   ReasonDerivedUntrusted = "derived_untrusted"
    ReasonTooManyUntrusted = "too_many_untrusted";      ReasonLocked = "snapshot_locked"
)

// DisablesSnapshot reports reasons under which no snapshot is saved either
// (spec 5.3 items 8-10, --noCache, and a lock held by another process).
func (r Reason) DisablesSnapshot() bool

type Blockers struct { // facts the caller gathers
    ForceFull, NoCache, ParallelLanguages, CleanDisabled, OutputIsSource bool
    ImageProcessor, ThemeHooks bool
    NonIncrementalPlugin string // name of first offending plugin, "" if none
}

func Decide(prev *Snapshot, loadErr error, cur Header, b Blockers, inProgress, outputDirExists bool) Reason
```

- [ ] **Step 1: 写失败测试** `TestDecide`，表驱动，每个原因码一行，断言返回值；另加 `TestDecideIncrementalWhenAllMatch`（返回 `""`）与 `TestDisablesSnapshot`（`ReasonNoClean`、`ReasonImageProcessor`、`ReasonThemeHooks`、`ReasonLocked` 为 true，`NoCache` 导致的 `ReasonForced` 由调用方用 `Blockers.NoCache` 判断，其余为 false）。优先级：`DisablesSnapshot` 类原因先于其他原因返回。
- [ ] **Step 2: 运行确认失败。**
- [ ] **Step 3: 实现 `Decide`。** 头部比较顺序：Format → Executable → Plugins → ConfigHash → Params。
- [ ] **Step 4: 运行确认通过。**
- [ ] **Step 5: Commit** `feat(snapshot): decide incremental eligibility with reason codes`

---

### Task 3: 磁盘可信性检查

**Files:**
- Create: `internal/build/snapshot/verify_disk.go`
- Test: `internal/build/snapshot/verify_disk_test.go`

**Interfaces — Produces:**

```go
type DiskReport struct {
    Untrusted    map[string]bool // entry paths whose disk content no longer matches FinalHash, or missing
    RemovedExtra []string        // files deleted because no entry owns them
    Rehashed     int
}

const UntrustedFullThreshold = 0.20

// VerifyDisk walks publishDir, compares each file with prev, refreshes ModNS
// for entries whose content still matches, deletes files no entry owns, and
// marks Unsettled entries untrusted. It returns ReasonTooManyUntrusted or
// ReasonDerivedUntrusted when the build must fall back to full.
func VerifyDisk(publishDir string, prev *Snapshot, workers int) (DiskReport, Reason, error)
```

- [ ] **Step 1: 写失败测试：**
  - `TestVerifyDiskAllTrusted`：与快照一致 → `Untrusted` 为空、`Rehashed == 0`。
  - `TestVerifyDiskMtimeOnlyChange`：只 `os.Chtimes` → 仍可信，`Rehashed == 1`，条目 `ModNS` 被更新。
  - `TestVerifyDiskEditedFileUntrusted`（Review Focus 1）：改写一个文件内容 → 该路径在 `Untrusted` 中。
  - `TestVerifyDiskMissingFileUntrusted`。
  - `TestVerifyDiskRemovesExtraFile`：放入快照外的 `stray.txt` → 被删除并出现在 `RemovedExtra`。
  - `TestVerifyDiskUnsettledIsUntrusted`。
  - `TestVerifyDiskDerivedUntrustedForcesFull`：改写 `SourceDerived` 条目 → 返回 `ReasonDerivedUntrusted`。
  - `TestVerifyDiskThreshold`：10 个条目改 3 个 → `ReasonTooManyUntrusted`；改 2 个 → `""`。
  - `TestVerifyDiskUnicodeNormalization`（Review Focus 4）：条目路径为 NFC 的 `posts/é/index.html`，磁盘上以 NFD 名字创建同一文件 → 不得被当作多余文件删除；该条目记为不可信即可（下次重写）。实现要求：判定「多余」前，对未匹配到条目的文件，用 `os.SameFile` 与所有尚未匹配条目的 `os.Stat` 结果核对同目录项。
  - `TestVerifyDiskSkipsSymlinksAndDirs`：符号链接不跟随、不删除其目标。
- [ ] **Step 2: 运行确认失败。**
- [ ] **Step 3: 实现。** 并行 stat / 哈希；删除多余文件后自底向上清理空目录。
- [ ] **Step 4: 运行确认通过（含 `-race`）。**
- [ ] **Step 5: Commit** `feat(snapshot): verify publish dir against snapshot`

---

### Task 4: 写盘器接入

**Files:**
- Create: `internal/output/recorder.go`
- Modify: `internal/output/writer.go`（`Write`、`WriteBytes`、`WriteBytesPath`、`CopyStatic`/`copyFile`、`ensureDir`）
- Test: `internal/output/recorder_test.go`

**Interfaces — Produces:**

```go
package output

// Recorder decides, per output file, whether the Writer must touch the disk.
// Paths are slash-separated and relative to the Writer's publishDir.
type Recorder interface {
    // CheckCore records relPath as produced and reports whether it must be written.
    CheckCore(relPath string, contentHash [32]byte) (write bool)
    // CheckStatic does the same for a static copy. hash is called only when
    // size+mtime do not match the previous build.
    CheckStatic(relPath string, srcSize, srcModNS int64, hash func() ([32]byte, error)) (write bool, err error)
    // Atomic reports whether writes must go through temp file + rename.
    Atomic() bool
    // StalePath reports whether a path that blocks a write (a file where a
    // directory is needed, or the reverse) is a leftover the Writer may remove.
    StalePath(relPath string) bool
}

func (w *Writer) SetRecorder(r Recorder)
func (w *Writer) Counts() (written, skipped int) // disk writes vs. skipped; Stats() keeps counting every produced file
```

- [ ] **Step 1: 写失败测试**（用测试内的假 `Recorder`）：
  - `TestWriterNilRecorderUnchanged`：不设 Recorder，`Write` 后文件内容、`Stats()` 与现状一致。
  - `TestWriterSkipsWhenRecorderSaysNo`：`CheckCore` 返回 false → 磁盘上预置的旧内容与 mtime 不变；`Stats()` 仍计 1 个文件与其字节数；`Counts() == (0, 1)`。
  - `TestWriterHashesPostTransformContent`：开启 minify + canonify，断言传给 `CheckCore` 的哈希等于实际落盘内容的 SHA-256。
  - `TestWriterAtomicWrite`：`Atomic()` 为 true 时写入后目录内无临时文件、权限 0644、内容正确。
  - `TestWriterAllThreeEntryPointsConsultRecorder`：`Write` / `WriteBytes` / `WriteBytesPath` 各一次，Recorder 收到 3 个路径。
  - `TestCopyStaticSkipsUnchanged`：`CheckStatic` 返回 false 的文件不被拷贝（目标 mtime 不变）；返回 true 的被拷贝。
  - `TestWriterReplacesStaleFileWithDir`（Review Focus 2）：发布目录里已有文件 `a`，`StalePath("a")` 为 true，写入 `a/index.html` 成功且 `a` 成为目录；`StalePath` 为 false 时返回错误（保持今天的失败语义）。反向（已有目录 `b/`，写入文件 `b`）同样处理。
  - `TestWriterDuplicatePathLastWriteWins`：同一路径写两次不同内容，磁盘为第二次内容。
- [ ] **Step 2: 运行确认失败。**
- [ ] **Step 3: 实现。** 哈希在路径锁内、压缩与 canonify 之后计算；`Recorder == nil` 时不计算哈希、不改变任何 syscall 序列。静态拷贝的 clonefile 路径在 `Atomic()` 时先克隆到临时名再重命名。
- [ ] **Step 4: 运行** `go test -race ./internal/output/` → 全部通过，含原有测试。
- [ ] **Step 5: Commit** `feat(output): let a recorder skip unchanged writes`

---

### Task 5: 会话

**Files:**
- Create: `internal/build/snapshot/session.go`
- Test: `internal/build/snapshot/session_test.go`

**Interfaces — Consumes:** Task 1–3 全部；`output.Recorder`（Task 4）。

**Interfaces — Produces:**

```go
type SessionOptions struct {
    Dir        string    // snapshot dir; "" keeps the snapshot in memory only (dev)
    PublishDir string    // absolute publish root
    Header     Header
    Blockers   Blockers
    Prev       *Snapshot // dev passes the previous in-memory snapshot; nil loads from Dir
    Workers    int
    Logf       func(string, ...any)
}

type Stats struct{ Written, Skipped, Removed, Untrusted int }

// Open decides the mode, takes the lock, runs VerifyDisk when incremental and
// writes the in-progress marker. It never fails the build: any error degrades
// to full mode with a reason.
func Open(opts SessionOptions) *Session

func (s *Session) Incremental() bool
func (s *Session) Reason() Reason
func (s *Session) Disabled() bool                       // no snapshot will be saved
func (s *Session) Lang(code, outputDir string) *LangSession
func (s *Session) HookFailed()                          // any hook returned an error
func (s *Session) Stats() Stats
func (s *Session) Result() *Snapshot                    // valid after a successful Finish
// Finish saves the new snapshot and clears the marker when buildErr is nil,
// no hook failed and the session is not disabled; otherwise it leaves the
// marker in place. Always releases the lock.
func (s *Session) Finish(buildErr error) error

// LangSession implements output.Recorder for one language's output dir.
func (l *LangSession) RemoveStale() (removed []string, err error) // deletes this language's core/static entries not produced this run; prunes empty dirs
func (l *LangSession) Delta() (changed, removed []string)         // relative to this language's output dir
func (l *LangSession) MarkUnsettled(paths []string)
func (l *LangSession) ScanAfterHooks() error
func (l *LangSession) Present(relPath string) bool                // asset gate: produced this run by this or an earlier language, or derived thereof
```

要点（签名与测试无法确定的部分）：

- 条目以发布根相对路径为键；`LangSession` 用 `outputDir` 相对 `PublishDir` 的前缀做换算。默认语言的输出目录就是发布根，包含其他语言的子目录：凡快照中归属其他语言的路径，以及其他语言本次已登记的路径，在本语言的 `RemoveStale` / `ScanAfterHooks` / `Delta` 中一律不碰。
- `CheckCore` 返回 false 的条件：增量模式、快照有该路径、`CoreHash` 相同、条目不在 `Untrusted` 中。全量模式恒返回 true，但仍登记，以便保存快照。
- `ScanAfterHooks`：对本语言本次登记的路径以及输出目录内未被任何条目拥有的文件做 stat；大小或时间与写入时不同者重算 `FinalHash`；未被拥有的文件记为本语言的 `SourceDerived`。
- `Atomic()` 仅在增量模式为 true。

- [ ] **Step 1: 写失败测试：**
  - `TestSessionFullModeRecordsAndSaves`：无快照 → `Reason()==ReasonNoSnapshot`，`CheckCore` 恒 true，`Finish(nil)` 后 `Load` 得到含全部条目的快照，标记不存在。
  - `TestSessionIncrementalSkipsUnchanged`：第二次会话对相同哈希返回 false，对不同哈希返回 true，`Stats()` 计数正确。
  - `TestSessionUntrustedEntryIsRewritten`：先改磁盘文件，再开会话 → 该路径 `CheckCore` 返回 true 且出现在 `Delta()` 的 changed 中。
  - `TestRemoveStaleDeletesAndPrunes`：上次有 `old/index.html`，本次未产出 → 文件与空目录 `old/` 被删，出现在 removed。
  - `TestRemoveStaleLeavesOtherLanguageAndDerived`：`en/` 下归属 `en` 的条目、归属本语言的 `SourceDerived` 条目都不被默认语言删除。
  - `TestScanAfterHooksCapturesPluginRewrite`：登记后改写文件 → 保存的 `FinalHash` 为改写后内容；下次会话相同 `CoreHash` 时返回 false（跳过），磁盘保持插件处理后的内容。
  - `TestScanAfterHooksRecordsDerived`：钩子阶段新建 `img-480w.jpg` → 记为 `SourceDerived`、归属当前语言。
  - `TestMarkUnsettledForcesRewriteNextTime`。
  - `TestFinishKeepsMarkerOnError`：`Finish(errors.New("x"))` 与 `HookFailed()` 两种情况下不写新快照、标记保留；下一次 `Open` 的 `Reason()==ReasonInProgress`。
  - `TestOpenWhenLockedIsDisabled`（Review Focus 3）：另一持有者占着锁 → `Reason()==ReasonLocked`、`Disabled()`、`Finish` 不写快照也不动标记。
  - `TestDisabledReasonsSaveNothing`：`Blockers.CleanDisabled` → 目录内不产生任何文件。
  - `TestPresentIgnoresNotYetBuiltLanguage`：快照里有归属 `en` 的 `en/css/a.css` 且磁盘存在；默认语言会话中 `Present("en/css/a.css")` 为 false；`en` 语言登记后为 true。
  - `TestMemoryOnlySession`：`Dir==""` 时不触碰文件系统上的快照目录，`Result()` 可作为下一次的 `Prev`。
- [ ] **Step 2: 运行确认失败。**
- [ ] **Step 3: 实现。**
- [ ] **Step 4: 运行** `go test -race ./internal/build/snapshot/` → 通过。
- [ ] **Step 5: Commit** `feat(snapshot): add incremental session`

---

### Task 6: 插件契约与管线接线

**Files:**
- Modify: `pkg/plugin/hook.go`
- Create: `internal/build/pipeline_incremental.go`
- Modify: `internal/build/build.go`（`Options` 加字段）、`pipeline_setup.go:41`（清空条件）、`pipeline_write.go`（`copyStaticAndFinalize` / `finalize`）、`pipeline.go`（`runOnOutputWritten`）、`asset_gate.go:107-125`、`multisite.go`
- Test: `internal/build/pipeline_incremental_test.go`、`pkg/plugin/hook_test.go`

**Interfaces — Consumes:** `snapshot.Session` / `LangSession`（Task 5）、`output.Writer.SetRecorder`（Task 4）。

**Interfaces — Produces:**

```go
// pkg/plugin
type OutputDelta struct {
    Full    bool
    Changed []string
    Removed []string
}
type OutputReport struct{ Unsettled []string }
type IncrementalPostBuildHook interface {
    PostBuildHook
    ProcessOutput(ctx context.Context, outputDir string, delta OutputDelta) (OutputReport, error)
}

// internal/build
// Options.Snapshot, when non-nil, enables snapshot recording and (when the
// session is incremental) skipping of unchanged output. Nil keeps today's behavior.
Snapshot *snapshot.Session

// NonIncrementalOutputPlugin returns the name of the first registered plugin
// that post-processes output without implementing IncrementalPostBuildHook.
func NonIncrementalOutputPlugin(reg *plugin.Registry) string
```

管线行为（每个语言，顺序固定）：静态拷贝 → `RemoveStale`（仅增量）→ 钩子 → `ScanAfterHooks` → 资产门禁。

- `cleanPublishDir` 只在会话为空或会话非增量时执行。
- 钩子分发：实现 `IncrementalPostBuildHook` 的插件两种模式都走 `ProcessOutput`（全量 `Full=true`、清单为空），返回的 `Unsettled` 交给 `MarkUnsettled`；其余插件照旧走 `OnOutputWritten`。编译期 `build.Hook` 优先级与互斥规则不变。任一钩子返回错误：照旧只告警，另调 `Session.HookFailed()`。
- 资产门禁：会话为增量时用 `LangSession.Present` 取代 `os.Stat` 判断存在；否则不变。
- `BuildMultiSite` 把同一个 `Session` 传给每个语言的 `Options`；`ParallelLanguages` 由调用方通过 `Blockers` 排除，这里不再判断。

- [ ] **Step 1: 写失败测试**（复用 `internal/build/incremental_test.go` 的 `writeSite` 风格，站点含 2 篇文章 + 1 个静态文件）：
  - `TestBuildWithNilSnapshotUnchanged`：与现有行为一致（文件集合与内容对比一次不带会话的构建）。
  - `TestSecondBuildWritesNothing`：连续两次带会话构建，第二次 `Stats().Written == 0`，所有文件 mtime 不变。
  - `TestEditOnePageRewritesOnlyAffected`：改一篇正文 → 该页被重写；另一篇文章页 mtime 不变；与干净全量构建的目录逐字节相同（用 Task 9 之前先在测试内写一个最小目录比较辅助函数，Task 9 落地后改用 `snapshot.CompareTrees`）。
  - `TestDeletePageRemovesOutput`：删一篇 → 其输出目录消失，结果与干净全量相同。
  - `TestIncrementalHookReceivesDelta`：注册假的 `IncrementalPostBuildHook`，首次构建收到 `Full=true`；改一篇后收到的 `Changed` 含该页 HTML、不含未变页面；删一篇后 `Removed` 含其路径。
  - `TestNonIncrementalHookDetected`：注册只实现 `PostBuildHook` 的假插件 → `NonIncrementalOutputPlugin` 返回其名字。
  - `TestHookErrorBlocksSnapshot`：钩子返回错误 → 构建成功、有告警、会话 `Finish(nil)` 后无新快照。
  - `TestUnsettledIsReprocessed`：钩子把某页列入 `Unsettled` → 下次构建即使内容未变，该页也出现在 `Changed`。
  - `TestMultiSiteIncrementalDeltasArePerLanguage`：双语 fixture，改一篇只有中文的文章 → `en` 语言钩子收到的 `Changed` 不含中文路径；`en/` 下文件 mtime 不变。
  - `TestAssetGateNotSatisfiedByStaleOtherLanguage`：默认语言页面引用 `/en/css/x.css`，该文件仅因上次构建留在磁盘 → 增量构建与全量构建一样使门禁失败。
- [ ] **Step 2: 运行确认失败。**
- [ ] **Step 3: 实现。** 新逻辑集中在 `pipeline_incremental.go`，其他文件只加调用点。
- [ ] **Step 4: 运行** `go test -race ./internal/build/ ./pkg/plugin/ ./internal/output/` → 通过。
- [ ] **Step 5: Commit** `feat(build): wire snapshot session and incremental hook contract into the pipeline`

---

### Task 7: `build` 命令接线

**Files:**
- Create: `cmd/huan/build_snapshot.go`
- Modify: `cmd/huan/main.go:100-180`、`cmd/huan/build_cache.go`（`executableNamespace` 拆出不带前缀的可执行文件哈希供两处复用）
- Test: `cmd/huan/build_snapshot_test.go`

**Interfaces — Produces:**

```go
// snapshotHeader fingerprints everything outside content that affects output.
func snapshotHeader(cfg *config.Config, reg *plugin.Registry, pluginsDir string, p snapshot.Params) (snapshot.Header, error)
// snapshotBlockers gathers the facts that rule out incremental mode.
func snapshotBlockers(cmd *cobra.Command, cfg *config.Config, reg *plugin.Registry, themeMgr *theme.Manager, sourceDir, outputDir string, parallel bool) snapshot.Blockers
// openBuildSnapshot returns nil when --noCache is set.
func openBuildSnapshot(cmd *cobra.Command, sourceDir, outputDir string, h snapshot.Header, b snapshot.Blockers) *snapshot.Session
func printSnapshotSummary(w io.Writer, s *snapshot.Session)
```

- `ConfigHash`：对解析并展开环境变量后的 `*config.Config` 做确定性序列化再求 SHA-256。
- `PluginID.Hash`：`.so` 插件为其文件内容 SHA-256（路径经 `plugin.Loader.Resolve` 得到），编译期内置为 `"builtin"`。
- `Blockers.ImageProcessor`：`plugin.Find[image.ImageProcessor](reg)` 非空；`ThemeHooks`：当前主题实现 `theme.ThemeHooks`；`CleanDisabled`：`!cfg.ShouldCleanPublishDir()`；`OutputIsSource`：与 `pipeline_setup.go` 的 `sameDir` 同口径。
- 新增 flag `--full`（`build` 与 `dev` 都注册，放在 `addBuildCacheFlags`）。
- 收尾：`Finish(err)` 在图片处理之后调用；`Finish` 自身的错误只打印警告。
- 摘要行固定格式：`Snapshot: mode=<full|incremental> reason=<code|-> written=<n> skipped=<n> removed=<n>`；`--timings` 新增阶段 `snapshot open`（含磁盘核对）、`snapshot finish`；结构化日志事件 `snapshot_mode`（payload：mode、reason、untrusted）与 `snapshot_removed`（payload：paths），写法参照 `internal/release/release.go` 对 `observability.Logger` 的用法。

- [ ] **Step 1: 写失败测试**（用 `tests/e2e/fixtures` 的 minimal 站点拷贝到临时目录，直接调用命令的 `RunE`）：
  - `TestBuildCreatesSnapshotUnderProjectRoot`：构建后存在 `<site>/.huan/snapshots/<name>/` 下的快照文件，输出含 `mode=full reason=no_snapshot`。
  - `TestSecondBuildIsIncremental`：输出含 `mode=incremental reason=- written=0`。
  - `TestFullFlagForcesFull`：`--full` → `reason=forced_full`。
  - `TestNoCacheDisablesSnapshot`：`--noCache` → 不产生 `.huan/snapshots`，无 `Snapshot:` 行。
  - `TestConfigChangeForcesFull`：改 `huan.yaml` 的 `title` → `reason=config_changed`。
  - `TestParamChangeForcesFull`：第二次加 `--buildDrafts` → `reason=params_changed`。
  - `TestCleanDisabledKeepsTodayBehavior`：`cleanPublishDir: false` 且发布目录里放一个无关文件 → 两次构建后该文件仍在，无快照。
  - `TestInterruptedBuildForcesFull`（Review Focus 3）：手工创建进行中标记 → `reason=previous_build_incomplete`，构建后标记消失。
  - `TestSnapshotHeaderStable`：同输入两次 `snapshotHeader` 结果相等；改插件配置后 `ConfigHash` 不同。
- [ ] **Step 2: 运行确认失败。**
- [ ] **Step 3: 实现。**
- [ ] **Step 4: 运行** `go test ./cmd/huan/ ./internal/...` → 通过。
- [ ] **Step 5: Commit** `feat(cli): incremental build via snapshot for huan build`

---

### Task 8: 适配四个自带插件

**Files:**
- Modify: `plugins/seo-injector/plugin.go`、`plugins/html-injector/plugin.go`、`plugins/diagram-renderer/plugin.go`、`plugins/sitemap-enhancer/plugin.go`
- Test: 各插件目录下 `incremental_test.go`

**Interfaces — Consumes:** `pkg/plugin.IncrementalPostBuildHook`（Task 6）。各插件加编译期断言 `var _ pkgplugin.IncrementalPostBuildHook = (*X)(nil)`。

- [ ] **Step 1: 逐个核实前提。** 阅读四个插件的逐文件处理函数，确认每个文件的处理结果只取决于该文件内容与插件配置。把结论（含 file:line 证据）写进 progress 文档。任何一个不满足：不适配它，在 progress 中说明，并在本任务末尾向用户报告（该站点将一直走全量）。
- [ ] **Step 2: 写失败测试，** 每个插件一组，结构相同：
  - `TestProcessOutputFullEqualsOnOutputWritten`：同一份输入目录的两个拷贝，一个调 `OnOutputWritten`，一个调 `ProcessOutput(Full=true)`，两棵树逐字节相同。
  - `TestProcessOutputIncrementalEqualsFull`：目录 A 先全量处理，再把其中一个 HTML 换成新的未处理内容并以 `Changed=[该文件]` 调用；目录 B 用同样的最终未处理内容做全量处理；A 与 B 逐字节相同，且 A 中其他文件 mtime 未变。
  - `TestProcessOutputIgnoresRemoved`：`Removed` 中的路径不存在时不报错。
  - `sitemap-enhancer` 额外：`Changed` 不含 sitemap 时不触碰任何文件。
  - `diagram-renderer` 额外：`TestKrokiUnreachableReportsUnsettled`——Kroki 地址指向关闭的端口，含 mermaid 围栏的页面出现在 `OutputReport.Unsettled`；`seo-injector` / `html-injector` 额外：单文件读写失败（把文件设为不可读）时该文件出现在 `Unsettled`。
- [ ] **Step 3: 运行确认失败。**
- [ ] **Step 4: 实现。** 复用现有逐文件函数；`Full=true` 走现有遍历。
- [ ] **Step 5: 运行** 各插件 `go test -race`，再 `bash scripts/build-plugins.sh` 确认四个 `.so` 能构建。
- [ ] **Step 6: Commit** `feat(plugins): implement incremental output hook in bundled plugins`

---

### Task 9: `--verify` 对拍

**Files:**
- Create: `internal/build/snapshot/compare.go`、`cmd/huan/build_verify.go`
- Modify: `cmd/huan/main.go`（注册 flag、构建后调用）
- Test: `internal/build/snapshot/compare_test.go`、`cmd/huan/build_verify_test.go`

**Interfaces — Produces:**

```go
type TreeDiff struct {
    OnlyInA, OnlyInB, Different []string // sorted, slash-separated
    Exempt []string                      // present in both, content not compared
}
func (d TreeDiff) Empty() bool
// CompareTrees compares two directories file by file. Paths in presenceOnly
// are checked for existence only.
func CompareTrees(a, b string, presenceOnly map[string]bool) (TreeDiff, error)
```

- `huan build --verify [--known-instability <file>]`：正常构建完成后，用相同参数、`Snapshot: nil` 在临时目录做一次全量构建（含图片处理），`CompareTrees(发布目录, 临时目录, …)`；有差异则打印三类路径并以非零退出码返回；无差异打印 `Verify: OK (<n> files, <m> exempt)` 并逐条列出豁免路径。临时目录用后删除。
- `--known-instability` 文件格式沿用 `scripts/bench-build.py:15-31` 读取的那种路径清单。

- [ ] **Step 1: 写失败测试：** `TestCompareTreesIdentical`、`TestCompareTreesDetectsEachKind`（多一个、少一个、内容不同各一）、`TestCompareTreesPresenceOnly`（内容不同但在豁免表里 → 进 `Exempt`；豁免路径缺失仍进 `OnlyInA/B`）；命令层把对拍核心写成 `verifyAgainstFull(publishDir string, runFull func(dir string) error, presenceOnly map[string]bool, out io.Writer) error`，测试两条：`TestVerifyPassesOnCleanIncremental`（真实 `runFull`，返回 nil，输出含 `Verify: OK`）、`TestVerifyFailsOnDifference`（`runFull` 在全量构建后改写临时目录中的 `index.html`，返回错误且输出列出 `index.html`）。
- [ ] **Step 2: 运行确认失败。**
- [ ] **Step 3: 实现。**
- [ ] **Step 4: 运行确认通过；** 把 Task 6 测试里的临时目录比较辅助函数替换为 `CompareTrees`。
- [ ] **Step 5: Commit** `feat(cli): add build --verify against a clean full build`

---

### Task 10: dev 请求闸门与原地重建

**Files:**
- Create: `internal/dev/gate.go`
- Modify: `internal/dev/server.go`（站点内容处理器包一层闸门）、`internal/dev/watcher.go`（`WatcherOptions.OnDirty func()`，在收到第一个原始事件、进入防抖之前调用）、`cmd/huan/dev.go:181-217`
- Test: `internal/dev/gate_test.go`、`cmd/huan/dev_incremental_test.go`

**Interfaces — Produces:**

```go
package dev

type Gate struct{ /* ... */ }
func NewGate(maxWait time.Duration) *Gate   // dev passes 30 * time.Second
// Dirty closes the gate and returns a new generation. Safe to call repeatedly.
func (g *Gate) Dirty() uint64
func (g *Gate) Generation() uint64
// Open opens the gate only if no Dirty call happened after gen.
func (g *Gate) Open(gen uint64) (opened bool)
// Fail keeps the gate closed for content and makes waiters return err.
func (g *Gate) Fail(gen uint64, err error)
// Middleware blocks requests while the gate is closed. bypass returns true
// for requests that must never wait (/admin, its API, the LiveReload endpoint).
func (g *Gate) Middleware(next http.Handler, bypass func(*http.Request) bool) http.Handler
```

行为：

- 关闭期间的请求挂起，放行后由 `next` 处理；等待超过 `maxWait` 返回 503，正文说明正在重建；`Fail` 状态下立即返回 503，正文含重建错误；请求的 context 取消时立即返回。所有 503 带 `Cache-Control: no-store`，HTML 请求的 503 页面包含 LiveReload 脚本（否则重建成功后浏览器不会自动恢复）。
- 重建回调：开始时 `gen := gate.Generation()`；成功 → `gate.Open(gen)`，仅当返回 true 才 `hub.BroadcastReload()`；失败 → `gate.Fail(gen, err)` 并保留现有 `BroadcastAlert`。
- 重建路径：dev 持有内存会话（`SessionOptions.Dir == ""`，`Prev` 为上一次 `Result()`）。上次成功且会话可增量 → 直接在 `tmpDir` 原地构建；否则（首次、上次失败、会话因任何原因为全量）→ 走现有 `.next` + `swapper.Swap`，`Prev` 置空后重新记录。两条路径都受闸门保护。
- 监听器忽略目录追加 `<sourceDir>/.huan`，避免并行的 `huan build` 写快照触发 dev 重建。

- [ ] **Step 1: 写失败测试：**
  - `TestGateOpenByDefault`：未 `Dirty` 时请求直接通过。
  - `TestGateBlocksUntilOpen`：`Dirty` 后发请求，50ms 内未返回；`Open(gen)` 后返回 200 且处理器看到的是放行之后的状态。
  - `TestGateStaysClosedOnNewerDirty`（Review Focus 5）：`g1 := Dirty()`；`g2 := Dirty()`；`Open(g1)` 返回 false 且请求仍挂起；`Open(g2)` 后放行。
  - `TestGateFailReturns503WithError`：正文含错误文本，`Cache-Control: no-store`，HTML 请求的正文含 LiveReload 脚本标记。
  - `TestGateTimeoutReturns503`：`maxWait=20ms`。
  - `TestGateBypass`：`/admin/` 请求在关闭期间立即通过。
  - `TestGateRequestContextCancel`：取消后处理器未被调用。
  - `TestGateRecoversAfterFail`：`Fail` 后新的 `Dirty` + `Open` 恢复 200。
  - `TestWatcherCallsOnDirtyBeforeDebounce`：写文件后 `OnDirty` 在 `OnChanges` 之前被调用，且间隔不小于防抖时间的一半。
  - `TestWatcherIgnoresHuanDir`：写 `<source>/.huan/snapshots/x` 不触发 `OnChanges`。
  - `TestDevRebuildInPlaceServesLatest`（`cmd` 层，minimal fixture，随机端口）：启动 → 改一篇正文 → 立即请求该页 → 响应含新标记；另一未变页面文件的 inode 不变（证明原地、未换目录）。
  - `TestDevRebuildFailureServes503ThenRecovers`：把模板改坏 → 503；改回 → 200 且内容正确。
- [ ] **Step 2: 运行确认失败。**
- [ ] **Step 3: 实现。**
- [ ] **Step 4: 运行** `go test -race ./internal/dev/ ./cmd/huan/` → 通过。
- [ ] **Step 5: Commit** `feat(dev): gate requests during rebuild and rebuild in place`

---

### Task 11: 差分测试套件、文档与验收

**Files:**
- Create: `internal/build/incremental_equivalence_test.go`
- Create: `docs/reports/2026-11-28-incremental-build-snapshot-verification.md`（按 `docs/templates/report-template.md`）
- Modify: `docs/progress/CURRENT_STATE.md`、`docs/INDEX.md`、`memory/MEMORY.md`、`huan.example.yaml`（若新增说明）、`tests/e2e/runbooks/RUNBOOK.md`（新增 `--full` / `--verify` 说明）

- [ ] **Step 1: 写差分测试** `TestIncrementalEqualsCleanFull`：对 `tests/e2e/fixtures` 的 minimal、multilang、with-plugins 三个站点（with-plugins 需先同树编译 `.so`，缺失时 `t.Skip` 并说明），表驱动执行下列场景；每个场景：拷贝站点 → 构建 → 施加改动 → 增量构建 → 在另一临时目录对同一源码做干净全量构建 → `CompareTrees` 必须为空，且会话 `Incremental()` 与预期一致。

  | 场景 | 预期模式 |
  |---|---|
  | 改正文 / 改标题 / 改标签 / 改日期 | 增量 |
  | 新增页面 / 删除页面 / 改名 | 增量 |
  | draft 切换（`draft: true` ↔ `false`） | 增量 |
  | 新增 / 修改 / 删除静态文件 | 增量 |
  | 改模板 / 改 i18n 文件 / 改 `data/` 文件 | 增量（全部重渲染，只写变化） |
  | 只 `touch` 不改内容 | 增量，`Written == 0` |
  | 连续 5 次不同改动 | 每次都相等 |
  | 改 `huan.yaml` | 全量 |
  | 页面由 `a.md` 改为 `a/index.md` | 增量 |

- [ ] **Step 2: 运行** `go test -race ./...`（带 `HUAN_HOME=$(mktemp -d)`）→ 全部通过。失败的场景按 superpowers:systematic-debugging 处理，不得放宽断言。
- [ ] **Step 3: 写验收报告**，列出每个规格章节对应的测试、未适配项（`image-pipeline`、站点专属插件）、已知限制（`--verify` 对不稳定路径只核对存在），并写明「性能数字待 Mac 实测」。同步 `CURRENT_STATE.md`、`INDEX.md`、`memory/MEMORY.md`（新增「增量构建快照」小节：快照位置、原因码、插件契约、dev 闸门）。
- [ ] **Step 4: 交给用户在 Mac 上验收**（本机无法代做，需明确告知并等待结果）：
  ```bash
  go install ./cmd/huan && bash scripts/build-plugins.sh
  cd ../zhurongshuo && huan build --verify --known-instability <历史不稳定路径文件>
  # 改一篇文章后再次：
  huan build --verify --known-instability <同上> --timings
  ```
  再用 `scripts/bench-build.py` / `scripts/bench-dev.py` 测改动前后中位数并记录 load1；结果补进验收报告。
- [ ] **Step 5: Commit** `test(build): incremental-vs-clean equivalence suite; docs: verification report`

---

## 规格覆盖对照

| 规格 | 任务 |
|---|---|
| 5.1 流程、5.5 删除与门禁 | 5、6 |
| 5.2 快照内容与位置 | 1、7 |
| 5.3 判定与磁盘核对 | 2、3、7 |
| 5.4 写盘器 | 4 |
| 5.6 插件契约 | 6、8 |
| 5.7 失败与中断 | 5、7 |
| 5.8 dev | 10 |
| 5.9 命令行与可观测性 | 7、9 |
| 6 测试 | 各任务 + 11 |
| 9 阶段二预留字段 | 1（`Entry.Ext`） |
