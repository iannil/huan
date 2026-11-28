# 基于快照的增量构建（阶段一）验收报告

> 状态：**待验收**。代码写完并经逐任务评审与整分支评审，但没有任何一行被编译或运行过。
> 时间：2026-11-28 16:40+08:00  ·  分支：`feat/incremental-build-snapshot`（基于 `master` `6366be3`）
> 设计：[`docs/superpowers/specs/2026-11-28-incremental-build-snapshot-design.md`](../superpowers/specs/2026-11-28-incremental-build-snapshot-design.md)
> 计划：[`docs/superpowers/plans/2026-11-28-incremental-build-snapshot.md`](../superpowers/plans/2026-11-28-incremental-build-snapshot.md)
> 进展与「待 Mac 运行」命令清单：[`docs/progress/2026-11-28-incremental-build-snapshot.md`](../progress/2026-11-28-incremental-build-snapshot.md)

## 1. 概述

`build` / `dev` 每次仍完整渲染全部产物，但只把与上次快照不同的文件落盘、只删多余文件、只让插件处理变化的文件，目标是结果与干净全量构建逐字节一致。`dev` 改为原地重建，并加请求闸门保证浏览器只读到最新版本。

这是设计中的阶段一（方案 C）。阶段二（方案 B，按记录的依赖跳过渲染）未开始，需另行设计。

## 2. 本报告能证明什么、不能证明什么

本次工作在没有 Go 工具链的虚拟机里完成，用户决定不安装。

- **能证明的**：每个任务都由独立评审逐行读过代码；整分支又做了一次总评审，重点是任务之间的接缝；评审发现的问题都已修并复审。
- **不能证明的**：代码能编译、格式符合 gofmt、测试能通过、增量结果确实与全量一致、构建确实变快。这些全部要在 Mac 上跑进展文档里的命令清单才能确认。
- 本报告第 6 节的验收记录目前为空，待 Mac 运行后填写。

## 3. 新增依赖

无。哈希用标准库 SHA-256，快照编码用标准库 `encoding/gob`。

## 4. 新增 / 修改的包

| 路径 | 职责 | 关键文件 |
|---|---|---|
| `internal/build/snapshot`（新） | 快照存盘、可否增量的判定、发布目录核对、增量会话、目录树比对 | `snapshot.go` `decide.go` `verify_disk.go` `session.go` `session_scan.go` `compare.go` |
| `internal/output` | 写盘器经 `Recorder` 接口询问是否需要落盘；增量模式下先写临时文件再改名 | `recorder.go` `writer.go` |
| `internal/build` | 管线接入会话；每语言：静态拷贝 → 删多余 → 插件 → 扫描 → 门禁 | `pipeline_incremental.go` |
| `pkg/plugin` | 插件增量接口 `IncrementalPostBuildHook` 及完整契约说明 | `hook.go` |
| `cmd/huan` | 会话创建与收尾、指纹、`--full` / `--noSnapshot` / `--verify`、dev 重建路径选择 | `build_snapshot.go` `build_verify.go` `dev_rebuild.go` |
| `internal/dev` | 请求闸门；站点内容禁止缓存；每次文件事件通知闸门 | `gate.go` `server.go` `watcher.go` |
| `plugins/{seo-injector,html-injector,diagram-renderer,sitemap-enhancer}` | 实现增量接口 | 各自 `plugin.go` |
| `scripts/bench-build.py` | 给支持的二进制加 `--full`，保持与基线同口径；`--incremental` 专测增量 | |

## 5. CLI 与可见行为变更

| 项 | 说明 |
|---|---|
| `build --full` / `dev --full` | 强制全量，忽略上次快照 |
| `build --noSnapshot` / `dev --noSnapshot` | 关闭快照，不影响 Markdown 缓存 |
| `build --noCache` | 同时关闭快照与其他缓存，行为回到改动前 |
| `build --verify [--known-instability <文件>]` | 构建后在临时目录做一次干净全量构建并逐文件比对；不一致则非零退出，并把快照标记为不可信 |
| 新增一行标准输出 | `Snapshot: mode=<full\|incremental> reason=<原因码\|-> written=<n> skipped=<n> removed=<n>`；不启用快照的站点为 `Snapshot: disabled reason=<原因码>` |
| 新增标准错误输出 | 启用快照时每次构建一行 `snapshot_mode` JSON；每个被删除的路径一行 `snapshot_removed` JSON |
| 新目录 | `<站点根>/.huan/snapshots/<发布目录名>/`（`snapshot.bin`、`lock`、`in-progress`）。**站点仓库必须把 `.huan/` 加进 `.gitignore`**，否则 `git add -A` 会把每次都变的二进制文件提交进去 |
| `Output: N files` 计数 | 现在包含 `llms.txt` 与 `api/*.json`（它们改为经写盘器写出）；文件本身不变 |
| 空的 `api/` 目录 | 站点没有任何分类时不再创建 |
| dev 重建失败 | 由「继续提供上一版」改为返回带错误信息的 503 页面，修复后自动恢复 |
| dev 站点内容响应头 | 一律 `Cache-Control: no-store`，不再回答 304 |

## 6. 验收记录（待 Mac 运行后填写）

```
$ gofmt -l cmd internal pkg plugins
（待填）

$ go vet ./... && go build ./...
（待填）

$ HUAN_HOME=$(mktemp -d) go test ./...
（待填）

$ HUAN_HOME=$(mktemp -d) go test -race -run TestIncrementalEqualsCleanFull -v ./internal/build/
（待填；with-plugins 需另跑一次不带 -race，并确认它没有被 SKIP）

$ cd ../zhurongshuo && huan build && huan build && huan build --verify --known-instability <json>
（待填：两次构建的 Snapshot 行、Verify 结果）

$ scripts/bench-build.py …   # 同时记录 load1
（待填：改动前后中位数；带 --full 的结果即全量模式新增开销；带 --incremental 的结果即增量收益）
```

手动验收点：

- [ ] dev：保存一篇文章后浏览器只刷新一次，内容为最新
- [ ] dev：连续快速保存多次，最终显示的是最后一次保存的内容
- [ ] dev：把模板改坏，页面显示 503 错误页；改回后自动恢复
- [ ] 在 APFS 上把一个静态文件只改大小写重命名后构建，文件仍在，`--verify` 通过
- [ ] 确认 `TestRemoveStaleSkipsCaseAlias` 在 APFS 上真正运行而不是 SKIP

## 7. 关键设计决策

1. **不推断依赖，全部重算、只落盘变化**。任意模板可读全站数据，手写依赖规则漏一条就会静默过期。全部重渲染后按内容哈希比对，跳过写入的唯一条件是「本次核心输出与上次相同，且磁盘文件与上次全部插件处理后的结果相同」。
2. **拿不准就全量，并说明原因**。二进制、插件、配置、参数任一变化，上次构建未正常结束，发布目录有不属于快照的符号链接或特殊文件，插件未适配，启用图片处理或主题钩子，关闭了清空目录，都走全量。
3. **任何可疑情况都不保存快照**。写盘失败、页面渲染出错、插件钩子报错、构建崩溃、本次产出的文件在结束时不在磁盘上、对拍失败：快照不保存或被标记为不可信，下一次全量。
4. **同一路径写过一次之后必须每次都写**。主题与项目的同名静态文件、重复 slug 都会对同一路径写两次；快照只记最后一次，跳过后一次会留下前一次的内容。
5. **修改时间离构建开始不到 2 秒的文件不信任时间**。同一时间刻度内的等长修改无法靠大小和时间发现；这类条目下次一律比内容。
6. **dev 每次文件事件都关闸门**。只在一连串保存的第一次关闸门，会让一次已经读过旧文件的重建放行。
7. **插件契约要求单文件纯函数**。处理结果只能取决于文件内容、相对路径和插件配置；依赖外部状态的结果必须上报为「未定」，下次重做。

## 8. 已知限制

- **`image-pipeline`、主题钩子、`cleanPublishDir: false`、发布目录即源目录、语言并行（`HUAN_PARALLEL_LANGS=1`）**：一直全量，不启用快照。
- **站点专属插件**：未实现增量接口的插件会让该站点一直全量（原因码 `plugin_not_incremental`）。
- **插件文件名与自报名字不符合命名约定**：无法确认其身份，不启用快照并告警。根治需要插件注册表记住实际加载路径（改 `internal/plugin`），未做。
- **读取外部状态的第三方插件**：快照指纹看不到插件自己读取的环境变量或发布目录外的文件。契约要求这类结果上报「未定」，但核心无法强制。
- **`diagram-renderer`**：同一份图表源码如果被 Kroki 渲染出不同结果且磁盘缓存被清空，全量构建得到新图，增量构建保留旧图。把缓存目录配置到发布目录内会使增量与全量不一致（默认位置不受影响）。
- **`--verify`**：不比较文件权限；已知不稳定路径只核对存在、不比内容；对拍构建复用同一批已加载的插件。
- **时间精度保护的代价**：全量构建后的第一次增量构建，以及 dev 启动后的第一次重建，会把全部产物读一遍算哈希。还假定文件系统时间与本机时钟一致。
- **全量模式的新增开销**：每个文件写出后要读回算一次哈希并保存快照。CI、首次构建、`--full` 都受影响，幅度待实测；`--noSnapshot` 可关闭。
- **共享目录或网络文件系统**：文件锁可能不可用，此时每次都是 `Snapshot: disabled reason=snapshot_locked`。
- **dev 的文件监听延迟**：文件写入到监听器收到通知之间有极短间隙，恰在此间隙结束的重建会短暂放行上一个完整版本，随后的重建会再次刷新。不会出现新旧混合。
- **dev 渲染工作线程崩溃**：仍会使进程退出（改动前即如此）。
- **`with-plugins` 差分测试**：Go 插件无法加载进竞态检测程序，需不带 `-race` 单独运行；`.so` 缺失时会 SKIP，绿色不代表它跑过。
- **快照目录名**：发布目录 `a/b` 与 `a_b` 会映射到同一个目录名；结果仍正确（核对基于内容哈希），只是会互相触发重算。
- **配置指纹的键顺序**：依赖 YAML 库按固定顺序序列化，本机无法核实；若不稳定，表现为每次都是 `config_changed`。

## 9. 发现的与本功能无关的既有问题

- `loadI18nBundle` 丢弃 i18n 文件的加载错误，格式写错时翻译全部变空而没有报错（`internal/build/pipeline_setup.go`）。
- 管理后台触发的手动重建在请求处理线程里同步执行，退出时若正在进行会使关闭超时。

## 10. 后续

- 在 Mac 上完成第 6 节，全部通过后把本报告与进展文档按文档规范归档到 `docs/reports/completed/`。
- zhurongshuo：确认 `.huan/` 已忽略（现已在其 `.gitignore` 中）；适配或确认其站点专属插件；回放近期真实提交做 `--verify`。
- 阶段二（按记录的依赖跳过渲染）的进入条件见设计文档第 9 节，需先有阶段一的实测数据。
