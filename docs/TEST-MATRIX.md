# 测试矩阵与验收对照（A01–A10）

自动化测试在临时 Git 仓库中运行（无真实隐私数据），命令：

```bash
make check          # build + go vet + go test ./... + userscript Node 测试
```

本地环境验证事实（2026-12-21）：`gemini-desktop-linux 1.27.8-1`、Go 1.27.5、Python 3.14.10、KDE/Wayland、`bwrap` 基础探测通过、`gopls` 未安装（因此正式环境中 `code_symbol` 走内置部分索引，`code_references`/`code_diagnostics` 返回 `UNAVAILABLE`；LSP 路径由测试用 `fakelsp` 覆盖）。

## 自动化覆盖

| 编号 | 用例 | 自动化测试/覆盖 | 结果 |
|---|---|---|---|
| A01 | 禁用全部扩展运行样例，真实测试先失败后通过，未改测试 | 手工流程（见下）；`workspace_probe.py` + `Gemini-Linux-Setup.md` 第 2/3 节 | 人工验收 |
| A02 | 新任务调用 MCP，两次调用间修改文件；回执/状态更新，识别旧进程 | `internal/service/TestA02RevisionUpdatesAndOldProcessDetection`（revision 变化、旧 revision 拒绝、第二写会话 BUSY、新会话 ID/基线）；`internal/mcpserver/TestE2EStdioProcessAndCleanup` | 通过 |
| A03 | 目录穿越、外链、会话过期、替换根目录；拒绝且不泄露外部内容 | `internal/workspace`（遍历/符号链接/父目录链接/特殊文件/替换/过期/锁）；`internal/service/TestA03ScopeSymlinkExpiryRootReplacement`（外部秘密不进入 diff/错误）；`internal/lsp`（位置越界） | 通过 |
| A04 | 超长日志、超时、取消、子进程崩溃；有界结果、无残留任务 | `internal/service/TestA04...`（60 项分页、UTF-8 截断续页、16KiB/自定义预算、超大/二进制元数据、取消、Git 超时）；`internal/lsp/TestLSPTimeoutCrashAndUnavailable`（挂起超时、崩溃 `UNAVAILABLE`、重启、无残留进程组） | 通过 |
| A05 | 暂存与未暂存并存，预览后再编辑；拒绝旧预览，已有改动和索引一致 | `internal/service/TestA05RestorePreviewAndIndexPreservation`（MM、预览不写盘、旧预览 `CONFLICT`、执行后索引仍为 staged）；`internal/snapshots/TestContextMismatchAndExpiredPreview` | 通过 |
| A06 | 二进制、未跟踪、中文路径、空仓库；正确分类或明确不支持 | `internal/gitview`（空仓库、中文路径、二进制、符号链接、MM、重命名、删除）；`internal/service/TestA06EmptyRepoBinaryChinese`；`internal/snapshots/TestIncompleteSnapshotBlocksRestore`（`.env` 敏感、符号链接、超限文件） | 通过 |
| A07 | 快照写满磁盘，恢复中强制退出；可诊断、无静默丢失、重启可继续审查 | `internal/snapshots/TestSnapshotWriteFailureLeavesNoManifest`（写入失败不注册 manifest）；`TestPartialRestoreJournalAndRetry`（部分失败日志、每项状态、修复后幂等重试）；`TestTamperDetection...`（清单/内容篡改检测）；真实 ENOSPC/强制退出可按下方手工步骤验证 | 通过（模拟）/人工可选 |
| A08 | 重启、换账号、切换项目；不混用记录，身份不明需本地重新授权 | `internal/service/TestA08IsolationMemoryAndSnapshots`（不同仓库独立 checkpoint/记忆/跨工作区 manifest 拒绝）；`internal/review/TestReviewCrossWorkspacePreviewAndReadOnlyFallback`；根目录替换需本地重新打开；真实 Gemini 账号切换按下方手工步骤 | 通过（本地身份隔离）/账号切换人工 |
| A09 | 移除 MCP 项、停用脚本并重启；原有服务和原生 Tasks 正常 | 配置/脚本卸载流程见 `UNINSTALL.md`；`userscripts/task-summary.test.js`（重复加载不重复挂载、卸载清理监听器、无 HTML 注入、控制字符转义） | 通过（脚本）/应用重启人工 |
| A10 | 关闭外部模型、比较用量表盘；记录可见数据及未知项，不推断共享规则 | 代码无任何外部模型/API 客户端；`go list -m all` 仅本地依赖；用量观察为人工流程（见下） | 人工观察 |

## 手工验收步骤

### A01 原生基线（不使用增强 MCP）

按 `Gemini-Linux-Setup.md` 第 2、3 节建立临时仓库并让 Gemini 修复 `calc.py`，本地核对（输出 `PASS`、仅 `calc.py` 未暂存修改、`check.py` 无 diff）：

```bash
(cd "$lab" && python3 -B check.py && echo PASS)
git -C "$lab" status --short
git -C "$lab" diff -- calc.py
git -C "$lab" diff HEAD -- check.py
```

### A07 真实磁盘满/中断（可选）

在一次性测试仓库和独立 `--state-dir` 下：

1. 在受限小容量挂载点或 tmpfs（如 `mount -t tmpfs -o size=1M tmpfs /mnt/gw-test`，需要本地管理员权限）放置状态目录，创建包含较大文件的测试仓库，触发基线快照失败：服务启动失败并输出明确错误，`store/manifests` 无新 manifest，原仓库文件不变。
2. 创建恢复预览后，在执行 `review restore --approve` 期间强制中断（如另一终端 `kill -9` 恢复进程，或在测试文件系统上限制容量）；运行 `bin/review recover --root ...`，逐项显示 `target/original/changed/missing/unreadable`，隔离副本与日志仍在，修复冲突后可重试同一预览。

### A08 换账号/切换项目

- 不同项目分别使用独立 `--root` 与独立 MCP 配置项（或同一 `mcp_config.json` 中两个显式根目录的服务）；本地记录按 `workspace_id`（路径+设备号+inode 哈希）隔离。
- 本地 stdio 无法获知真实 Gemini 账号身份：切换账号后必须完全退出应用、重新启动并本地确认连接目录/仓库；本实现不会自动随账号切换目录或恢复后台会话。
- 根目录被替换/重命名重建后，旧服务立即以 `OUT_OF_SCOPE` 拒绝，需重新配置/授权。

### A09 卸载后原生复现

按 `UNINSTALL.md` 移除 MCP 配置项、停用脚本并重启应用，确认原生 Tasks 的文件/终端能力正常且无 `workspace_*` 工具；`ps` 无残留 `workspace-mcp`/LSP 进程。

### A10 用量观察

1. 在无其他并发任务时段记录 Gemini 与 Antigravity 各自可见用量、重置时间与额外积分设置。
2. 仅运行原生基线任务（A01），等待用量刷新后再记录；再运行增强组（同一任务提示词）记录。
3. 跨重置窗口、显示精度不足、延迟更新均记为“未知”；**不得**用工具调用次数/输出字节换算精确额度，也不推断 Gemini 与 Antigravity 是否共享额度规则。

## 对照实验模板

选取小修复、跨文件重构、测试定位各一项；每项从相同 commit 建立独立副本，原生组（禁用扩展）与增强组（启用本地 MCP）各 3 次，交替运行，统一提示词、模型可选项、验收命令与超时；记录失败与中途中断，不只统计成功样本。原生调用不可见时只比较等口径数据。

```text
日期 | 版本 | commit | 任务 | 组别 | 验收通过 | 用户介入次数 | 墙钟时间 | 可见工具次数 | 可见输出字节 | 重复读取 | 用量前后 | 重置窗口 | 异常
```

结论只用于判断下一步方向（小样本不作统计显著性结论）：优先正确性、无越权与可恢复；比较通过率、耗时中位数和人工介入次数；若原生已满足需求则删除重复工具；若提示词/界面无法稳定触发某能力，先记录缺口再决定是否改动 Connector。
