# 基于快照的增量构建（阶段一）

> 状态：Mac 自动化验证与基准实测已通过（待浏览器手动验收与合入决策）  ·  起始：2026-11-28  ·  分支：`feat/incremental-build-snapshot`

设计：[`docs/superpowers/specs/2026-11-28-incremental-build-snapshot-design.md`](../superpowers/specs/2026-11-28-incremental-build-snapshot-design.md)
计划：[`docs/superpowers/plans/2026-11-28-incremental-build-snapshot.md`](../superpowers/plans/2026-11-28-incremental-build-snapshot.md)

## 背景

`build` 每次清空发布目录并整站重写，`dev` 每次保存整站重建。前两轮微观优化已做尽（干净全量约 1.72s，其中落盘 0.67–0.87s）。用户要求：每次构建后保存快照，下次与快照比对，只处理增量部分，且功能与产物不得减少。

## 目标

- 增量构建后的发布目录与同源码的干净全量构建逐字节一致，可用 `huan build --verify` 证明。
- 少量改动时 `build` 与 `dev` 重建耗时明显下降（数值待 Mac 实测，本文不预设）。
- 拿不准一律退回全量并给出原因码。
- dev：浏览器只在重建完成后刷新，不读旧版本或新旧混合内容。

## 范围

**做**：快照与增量会话、写盘器跳过未变化文件、插件增量接口与四个自带插件适配、`build --full` / `--verify`、dev 请求闸门与原地重建、差分测试套件。

**不做**：跳过渲染计算（阶段二）、daemon 的 DAG 增量路径、`image-pipeline` 的增量、站点专属插件的适配。

## 重要前提：本机没有 Go

本次全部代码在 Parallels Linux 虚拟机内写成，该环境没有 Go 工具链，用户决定不安装（2026-11-28 13:43）。因此：

- 没有任何代码被编译、格式化（gofmt）、静态检查（vet）或运行过。
- 每个任务的「评审通过」都只是另一个评审逐行读代码的结论。
- 下文「待 Mac 运行」是验收的第一步；在它通过之前，不能说功能可用。

## 实施步骤

| # | 内容 | 提交 | 评审 |
|---|---|---|---|
| 1 | 快照类型与存盘 | `c15d7db` | 通过 |
| 2 | 「可否增量」判定与原因码 | `3fb0404` | 通过 |
| 3 | 发布目录与快照核对 | `bc851cd` `18aa984` | 返工 1 轮后通过 |
| 4 | 写盘器跳过未变化文件 | `9aeb65f` `21b9141` | 返工 1 轮后通过 |
| 5 | 增量会话 | `c86b75f` `72d31b0` | 返工 1 轮后通过 |
| 6 | 管线接线与插件增量接口 | `d6471eb` `d2faa29` | 返工 1 轮后通过 |
| 7 | `build` 命令接线、`--full` | `a808007` `af453dc` | 返工 1 轮后通过 |
| 8 | 适配四个自带插件 | `fa45275` | 通过 |
| 9 | `build --verify` | `495b879` | 通过 |
| 10 | dev 请求闸门与原地重建 | `4d27f68` `febb661` | 返工 1 轮后通过 |
| 11 | 差分测试套件、基准脚本、RUNBOOK | `7827d61` `cadc114` | 返工 1 轮后通过 |
| — | 整分支评审后的统一修复 | `cccf3e2` `bf5fda8` `038501b` | 见下文 |
| — | 统一修复之后的补修 | `b4e63d8` | 见下文 |

## 评审中发现并已修的问题（按任务）

- **任务 3**：发布目录里不属于快照的符号链接、特殊文件、旧的空目录既不删也不报。改为前两者触发全量（原因码 `foreign_output`），空目录在增量模式下一律清理。
- **任务 4**：旧文件挡住新目录时，并发写入会互相删对方刚建的目录。改为串行清理并重新确认。
- **任务 5**：全量构建仍参考旧快照的语言归属，默认语言变更后插件生成的文件会漏记并在下次被误删。改为全量模式完全不看旧快照。
- **任务 6**：写盘失败的文件仍被记入快照，之后永远被跳过。改为任何一次写盘失败都不保存快照。另：语言输出目录不在发布目录下时无兜底，改为该语言按今天的方式全量并不保存快照。`api/*.json` 与 `llms.txt` 原先绕过写盘器，已改为经写盘器写出。
- **任务 7**：找不到 `.so` 文件的插件被记为「内置」，替换后察觉不到。改为此时不启用快照并告警。另：构建崩溃时快照反而被保存，改为按失败处理。
- **任务 10**：一连串保存只关一次闸门，会在旧内容上放行，随后在闸门打开时原地改文件。改为每次文件事件都关闸门。另：浏览器缓存可能返回旧版本，站点内容改为一律禁止缓存；退出时等待中的请求不释放，改为立即返回 503；重建崩溃会卡死队列，改为按失败处理。
- **任务 11**：单步场景可能在「悄悄退回全量」的情况下通过。改为每次构建后断言快照确实保存、且有文件被跳过。

### 整分支评审后的最终修复（2026-11-28 16:30+08:00，未编译、未运行）

整分支评审的结论与遗留项见[验收报告](../reports/2026-11-28-incremental-build-snapshot-verification.md)。

- **C1**：大小写不敏感的文件系统上，只改大小写的重命名（`Robots.txt` → `robots.txt`）会让删除旧文件时删掉本次刚写的唯一副本。删除前改为比对是否同一文件，是则保留并作废本次快照（下次全量）；钩子后发现本次产出的文件消失时一律不保存快照，增量模式下构建直接报错。
- **I1**：修改时间距构建开始 2 秒以内的条目改存 `-1`，下次必定重算哈希；同一路径有多个静态来源时源文件时间也存 `-1`。代价：上一次写过的文件在下一次构建开头会被重算一次哈希。
- **I2 / I3**：有页面渲染失败（`Errors > 0`）不保存快照；`--verify` 发现差异时写入「进行中」标记，下次全量。
- **I4**：钩子后扫描改为并行哈希。
- **I5 / M10**：被禁用的会话不再挂到写盘器上，构建行为与没有会话时完全相同，只打印一行 `Snapshot: disabled reason=<原因码>`；语言并行时打印 `reason=parallel_languages`。
- **I6**：`pkg/plugin/hook.go` 写明增量插件的完整契约（8 条）。
- **I8**：`build` / `dev` 新增 `--noSnapshot`，只关快照不关其他缓存。
- **M1**：一个语言写进另一个语言目录、且该语言自己没有再写的文件，会让本次不保存快照（全量构建时它会被该语言的清理删掉）。
- **M2–M7**：dev 每次重建开始时关闸门；dev 的插件身份只在 `.so` 的路径、大小、时间变化时重算；原子写入的临时文件按 umask 建权限；每个删除的路径各发一条结构化事件；带快照的写盘器不进 `PipelineCache`；dev 剥离全部条件请求头。

### 统一修复之后的补修（2026-11-28 16:50+08:00，未编译、未运行）

统一修复的复审发现它自己带进了四个问题，已在 `b4e63d8` 补修：

- 快照包测试文件留下三个未使用的 import（会导致该包测试无法编译）。
- 误删了十个原有的会话测试，已从修复前的版本恢复。
- 新加的兜底把「写盘失败」误判为「产出后消失」并让构建报错退出。改为写盘器逐个文件通知会话写入失败；这类文件只打警告、不进快照、本次不保存快照。
- 只有目录名大小写不同时（旧 `About/x.html`、新 `about/y.html`），新文件被当成插件生成的文件记录。改为扫描时发现同一文件的不同拼写就不记录，并作废本次快照。

新增原因相关输出：`Snapshot: disabled reason=clean_disabled|image_processor|theme_hooks|parallel_languages|snapshot_locked`。

## 四个自带插件的适配依据（任务 8，评审独立复核）

每个插件对单个文件的处理结果只取决于该文件的内容、相对输出目录的路径和插件配置：

- `seo-injector`：逐文件处理，每个文件独立构造选项，标签按固定顺序输出，工作线程间只共享带锁的失败列表。
- `html-injector`：纯字符串拼接，只用配置和由路径推出的页面类型，串行处理。
- `diagram-renderer`：缓存键是「语言 + 图表源码」的哈希；降级与脚本注入只看当前文档；唯一的外部依赖是 Kroki 与磁盘缓存，降级的页面会上报为「未定」并在下次重做。
- `sitemap-enhancer`：只解析 sitemap 一个文件，不读其他产物；增量模式下仅当 sitemap 在变化清单里才处理。

四个插件都导入本模块的 `pkg/plugin`，没有本地复制类型。

## 待 Mac 运行

在仓库根目录，分支 `feat/incremental-build-snapshot`。任何一步失败都先停下，把输出发回。

```bash
# 1. 格式、静态检查、编译
gofmt -l cmd internal pkg plugins          # 期望无输出；有输出则是手工格式化的偏差
go vet ./...
go build ./...
go build -o /tmp/huan-new ./cmd/huan

# 2. 全量测试（HUAN_HOME 隔离宿主机的旧插件）
HUAN_HOME=$(mktemp -d) go test ./...
HUAN_HOME=$(mktemp -d) go test -race ./internal/build/... ./internal/output/ ./internal/dev/ ./pkg/plugin/ ./cmd/huan/

# 3. 插件：必须与宿主同树编译
bash scripts/build-plugins.sh
for p in seo-injector html-injector sitemap-enhancer; do (cd plugins/$p && go test -race ./...); done
go test -race ./plugins/diagram-renderer/...

# 4. 差分套件；with-plugins 站点不能带 -race（Go 插件无法加载进竞态检测程序）
HUAN_HOME=$(mktemp -d) go test -race -run TestIncrementalEqualsCleanFull -v ./internal/build/
HUAN_HOME=$(mktemp -d) go test -run 'TestIncrementalEqualsCleanFull/with-plugins' -v ./internal/build/

# 5. 并发相关的重复运行
go test -race -count=20 -run 'ConcurrentWritesUnderStaleFile|ReplacesStale' ./internal/output/
go test -race -count=5 -run 'TestGate|TestWatcher|TestServer' ./internal/dev/
go test -race -count=3 -run 'TestDevRebuild' -v ./cmd/huan/

# 6. 写盘热路径是否退化（不启用增量时应与改动前一致）
go test -run '^$' -bench 'BenchmarkWriteStringFile|BenchmarkWriterDirectories' -benchmem ./internal/output/
go test -run '^$' -bench BenchmarkSaveLoad9000 ./internal/build/snapshot/     # 设计目标：读写合计 < 20ms

# 7. 大小写重名（必须在 APFS 上跑，确认不是 SKIP）
go test -run 'RemoveStaleSkipsCaseAlias|RacyMtime|TwoWriters' -v ./internal/build/snapshot/

# 8. 真实站点
cd ../zhurongshuo
/tmp/huan-new build                    # 第一次：mode=full reason=no_snapshot
/tmp/huan-new build                    # 第二次：期望 mode=incremental；若仍是 full，看 reason
/tmp/huan-new build --verify --known-instability <历史不稳定路径 JSON>
# 改一篇文章后：
/tmp/huan-new build --verify --known-instability <同上> --timings
```

第 8 步里如果第二次仍是 `mode=full`，原因码说明了为什么，常见的几种：

| 原因码 | 含义 | 处理 |
|---|---|---|
| `plugin_not_incremental` | 有插件未实现增量接口（例如站点专属插件） | 适配该插件，或接受一直全量 |
| `theme_hooks` | 主题实现了渲染前后钩子 | 一直全量 |
| `image_processor` | 启用了图片处理插件 | 一直全量 |
| `config_changed` 每次都出现 | 配置序列化的键顺序不稳定（YAML 库行为未能在本机核实） | 把输出发回，需要修 |
| `Snapshot: disabled reason=snapshot_locked` | 站点所在文件系统不支持文件锁（共享目录、网络盘） | 把站点放在本地磁盘 |
| 没有 `Snapshot:` 行且有告警 | 某个插件的 `.so` 文件名与其自报名字不符合约定 | 见下文遗留项 |

性能数字用 `scripts/bench-build.py`（默认给支持的二进制加 `--full`，保持与基线同口径；加 `--incremental` 专测增量）和 `scripts/bench-dev.py` 测，同时记录 load1。

## 合并前剩余两项（2026-11-28 17:30+08:00）

### 1. 回放 zhurongshuo 近期提交

`scripts/replay-verify.py` 把站点近期的源码提交逐个检出到临时克隆里，每步用 `build --verify` 与干净全量构建对拍，最后再对最后一个提交做一次不改任何内容的重建，并列出每步增量构建实际重写了哪些文件。站点仓库本身不会被改动（临时克隆 + 发布目录重定向到克隆之外）。脚本自测 `python3 -I scripts/replay_verify_test.py` 已在虚拟机通过（8 项，用假的二进制）；真实回放需要在 Mac 上跑：

```bash
go build -o /tmp/huan-new ./cmd/huan && bash scripts/build-plugins.sh
python3 scripts/replay-verify.py --site ../zhurongshuo --bin /tmp/huan-new \
  --plugins release/plugins --commits 20 --summary /tmp/huan-replay-summary.json
```

判定：退出码为 0 且每一步都是 `PASS`。第一步是全量（`no_snapshot`），之后应为增量。最后的「no-change rebuild」一步列出的文件，就是无改动时每次仍被重写的那几个文件。

### 2. dev 浏览器验收

```bash
cd ../zhurongshuo && /tmp/huan-new dev --plugins ../baseline/huan/release/plugins
```

- 保存一篇文章：浏览器只刷新一次，内容为最新。
- 连续快速保存同一篇文章三四次：最终显示最后一次保存的内容。
- 把一个模板改坏：页面显示带错误信息的 503；改回后自动恢复。

## 风险与回滚

- 风险：代码未经编译，Mac 上可能出现编译错误或测试失败。缓解：按上面的顺序逐步跑，问题会在最早的一步暴露。
- 风险：增量结果与全量不一致。缓解：`--verify` 对拍；任何不一致都应视为缺陷而不是放宽比对。
- 回滚：功能在独立分支上，`master` 未动。合入后可用 `--noCache` 完全关闭快照，行为回到改动前。

## 验收

- [x] 「待 Mac 运行」第 1–7 步全部通过
- [x] zhurongshuo 上第二次构建为 `mode=incremental`，`--verify` 输出 `Verify: OK`
- [ ] 回放最近若干次真实提交，每步 `--verify` 通过
- [x] `bench-build.py` / `bench-dev.py` 前后中位数与 load1 记录进验收报告
- [ ] dev：保存后浏览器只刷新一次且内容为最新；重建失败显示 503 错误页，修复后自动恢复
