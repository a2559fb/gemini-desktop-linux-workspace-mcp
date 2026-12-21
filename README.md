# Gemini Desktop Linux · workspace-mcp 本地开发增强实现

本仓库实现《Gemini Desktop Linux 开发增强方案》中的本地组件：一个绑定显式 Git 仓库的 **stdio MCP 服务**（Go，官方 MCP Go SDK）与一个 **本地审查 CLI**。模型推理仍由 Gemini Tasks 负责；本实现不调用任何其他模型、不需要 API Key、不监听网络端口、不代理登录、不重放请求、不抓取令牌、不自动发送聊天消息，也不自动执行高权限操作。

实现范围（对应方案 0.1–1.0）：

- **0.1** 配套 `workspace_probe.py` 与测试仓库流程保留（见 `Gemini-Linux-Setup.md`）
- **0.2** 正式 SDK stdio MCP：`workspace_overview`、`workspace_changes`、`workspace_diff` 三个只读工具
- **0.3** 本地审查 CLI、内容寻址快照、恢复预览、逐文件原子恢复、冲突保护、隔离区、恢复日志与恢复后检查
- **0.4** Code 工具：`code_symbol`（LSP 优先，内置可重建词法索引回退）、`code_references`、`code_diagnostics`；Go `gopls` 通过 stdio JSON-RPC 接入，测试覆盖 UTF-16/UTF-8/UTF-32 与中文、emoji 坐标转换
- **0.5** 可选只读 Userscript 呈现示例（幂等挂载/卸载，不触碰聊天内容）；未修改上游 Electron
- **1.0** SQLite 迁移前备份、失败只读回退、事件 14 天/快照 72 小时保留清理、保护未解决恢复项、撤销与卸载说明

## 1. 构建与测试

要求：Go（已用 1.27.5 验证）、git、gcc（`go-sqlite3` 需要 CGO）、Python 3.10+（仅配套探针/手册），Node.js 仅用于可选 userscript 测试。

```bash
make build        # 生成 bin/workspace-mcp 与 bin/review
make test         # go test ./...
make test-js      # node userscripts/task-summary.test.js
make check        # build + vet + test + test-js
```

已构建可执行文件位于 `bin/workspace-mcp`、`bin/review`（`bin/` 不纳入版本控制）。

## 2. 配置 Gemini Desktop Tasks

退出 Gemini 后编辑 `~/.config/gemini-desktop/mcp_config.json`（或桌面环境实际 XDG 配置目录）。示例见 `config/mcp_config.example.json`：

```json
{
  "mcpServers": {
    "workspace": {
      "command": "/absolute/path/to/Gemini Linux/bin/workspace-mcp",
      "args": ["--root", "/absolute/path/to/trusted-git-repo"],
      "timeoutSeconds": 30
    }
  }
}
```

要点：

- `--root` 必须是本地明确选择的可信 Git 仓库（绝对路径）。工具参数永远不能指定或切换根目录。
- 在 设置 → Tasks 中：开启 **命令沙箱**、**限制文件工具到连接目录**、**修改前备份**；关闭 **Antigravity MCP 配置导入**、**内置浏览器工具**、**自定义脚本**（尤其是实验阶段）。`useAntigravityMcp` 关闭后才会读取 `~/.config/gemini-desktop/mcp_config.json`。
- 服务器状态目录默认 `$XDG_STATE_HOME/gemini-workspace`（或 `~/.local/state/gemini-workspace`），也可用 `--state-dir` 指定。它不能位于被授权仓库内部（防止快照递归）。
- 单用户、单项目、单写会话：同一仓库同时只允许一个活跃写入会话（`--root` 的 MCP 进程或本地恢复执行），第二个会收到 `BUSY`。
- 会话默认 24 小时过期（`--ttl` 可调，`--ttl 0` 关闭过期）；根目录被替换、会话过期或进程退出时撤销句柄并释放锁。

任务首条指令建议：

> 先读取项目规则（AGENTS.md 等）并记录初始 Git 状态。目标为〔目标〕，验收命令为〔命令〕。保留已有修改，只编辑与目标相关的文件。先复现，再修改并验证。失败时根据真实输出修正。不得推送、部署或更改凭据。最后列出变更、测试结果及未验证项。

## 3. MCP 工具契约

所有工具输入使用 JSON Schema，`additionalProperties: false`，未知字段/缺失必填/类型错误以 JSON-RPC `-32602` 返回。用户可修正的工具错误以 `isError: true` 返回统一 JSON 信封；成功/错误同时返回一致的 `content` 文本与 `structuredContent`：

```json
{
  "ok": true,
  "revision": "r17",
  "data": {"branch": "main", "tracked_changes": 1, "rules": ["AGENTS.md"]},
  "truncated": false,
  "next_cursor": null
}
```

错误信封为 `{"ok":false,"revision":"rN","data":null,"truncated":false,"next_cursor":null,"error":{"code":"...","message":"..."}}`。错误码：`OUT_OF_SCOPE`、`STALE_REVISION`、`BUSY`、`TIMEOUT`、`UNAVAILABLE`、`CONFLICT`、`INCOMPLETE_SNAPSHOT`。

| 工具 | 参数 | 行为与限制 |
|---|---|---|
| `workspace_overview` | `{}` | 分支、HEAD、变更计数（tracked/total/staged/unstaged/untracked/conflicted）、规则候选路径、能力、基线 ID、会话 ID。默认输出预算 4 KiB |
| `workspace_changes` | `baseline?`、`cursor?` | 文件状态与前后摘要。`baseline` 省略/`HEAD` 表示相对 HEAD；`session` 或概览中的 `baseline_id` 表示自会话基线；也可传 checkpoint ID。每页最多 50 项，按 UTF-8 字节预算进一步收窄。游标绑定 revision+baseline，过期返回 `STALE_REVISION` |
| `workspace_diff` | `file_id`、`revision`、`cursor?` | 统一差异，默认 16 KiB 输出预算，按完整 UTF-8 字符截断并可续页。二进制、符号链接、子模块、超大文件只返回元数据/说明。revision 或游标过期返回 `STALE_REVISION` |
| `code_symbol` | `query`、`language?` | 最多 20 项。LSP 可用时 `source=lsp,index_state=ready`；否则内置可重建词法索引 `source=builtin,index_state=partial` |
| `code_references` | `file_id`、`line`、`column` | 通过 LSP 查询引用；无 LSP 返回 `UNAVAILABLE` 而不猜测。`line`、`column` 为 0 起始；`column` 以 Unicode 码点（rune）计，服务端按协商编码（UTF-16/UTF-8/UTF-32）转换 |
| `code_diagnostics` | `file_id`、`revision` | 返回 LSP 诊断与 `index_state`（`indexed`/`indexing`）。`indexing` 时为空列表不代表没有错误。revision 过期返回 `STALE_REVISION` |
| `checkpoint_list` | `{}` | 本会话快照时间、范围、覆盖率、完整性与未覆盖路径/原因 |
| `restore_preview` | `checkpoint_id`、`file_ids` | 只生成计划与预览 ID，不写工作区。快照不完整返回 `INCOMPLETE_SNAPSHOT`；冲突项列在 `conflicts` 且 `allowed=false`；执行只允许本地审查 CLI |
| `memory_search` | `query`、`limit?`（默认 5，最大 50） | 搜索本工作区 L3 项目决策（已撤销/被取代的不返回），带来源、日期与关联提交 |

所有工具输出量为本地代理指标（字节数），**不得**换算为真实 token、缓存命中率或剩余额度。

### 坐标与转义约定

- 文件路径、分支名和终端展示文本中的控制字符在 JSON 中正常转义；CLI 人类输出会转义控制字符/ESC（`esc()`）。
- Git 命令只使用参数数组（无 shell）、固定最小环境、`--no-optional-locks`、`-c core.fsmonitor=false -c core.untrackedCache=false`、5 秒超时与有界输出；路径使用 NUL 分隔输出解析。
- `workspace_changes` 覆盖未跟踪、删除、重命名、符号链接、子模块、二进制、冲突与中文路径。

## 4. 本地审查 CLI

Gemini 退出后仍可审查与恢复。所有命令需要 `--root`（与 `--state-dir` 可选），`--json` 输出机器可读结果：

```bash
bin/review overview --root /path/to/repo
bin/review changes --root /path/to/repo [--baseline HEAD|session|<checkpoint_id>]
bin/review diff --root /path/to/repo --file-id f_xxxx
bin/review checkpoints --root /path/to/repo
bin/review create-checkpoint --root /path/to/repo
bin/review restore-preview --root /path/to/repo --checkpoint s_xxx --file-id f_xxx [--file-id f_yyy]
bin/review restore --root /path/to/repo --preview p_xxx            # 仅展示，退出码 2
bin/review restore --root /path/to/repo --preview p_xxx --approve  # 明确批准后写入
bin/review recover --root /path/to/repo
bin/review memory-add --root /path/to/repo --text "..."
bin/review memory-search --root /path/to/repo --query "..."
bin/review memory-list --root /path/to/repo
bin/review sessions --root /path/to/repo
bin/review events --root /path/to/repo --session <id>
bin/review cleanup --root /path/to/repo [--snapshot-grace 72h] [--events-retention 336h] [--apply]
```

恢复安全规则：

- 只有 `restore --approve` 会写文件；执行前重新校验工作区设备号/inode、HEAD、索引指纹、状态指纹和每个目标的当前内容哈希。
- 预览后再编辑、索引变化、预览过期或重复执行都会以 `CONFLICT` 拒绝，不覆盖已有改动；恢复不修改 Git 索引。
- 原会话新增的文件在恢复基线时移入仓库外的 quarantine 目录（保留内容）。
- 每文件操作先写同目录临时文件、`fsync` 后原子 `rename`；拒绝符号链接和特殊文件目标。
- 每个文件操作写入 JSONL 恢复日志（不含正文/凭据）；中断、磁盘满或部分失败后 `review recover` 按当前哈希显示每项状态（`target`/`original`/`changed`/`missing`/`unreadable` 等），修复冲突后可重试同一预览。
- 清理会保护未过期预览或未完成恢复日志引用的快照；删除失败只告警，不删除唯一可恢复副本；存在损坏 manifest 时跳过 blob GC。

## 5. 状态目录、数据与安全边界

```text
$XDG_STATE_HOME/gemini-workspace/
  state.db                      SQLite（sessions/events/snapshots/decisions）
  state.db.bak.<ns>             迁移前备份
  locks/<workspace_id>.lock     单写会话锁（pid + session_id，0600）
  store/
    blobs/<aa>/<sha256>         内容寻址快照内容（0600）
    manifests/<id>.json         快照清单（含清单哈希，防篡改）
    previews/<id>.json          恢复预览（含预期哈希，默认 10 分钟有效）
    journals/<restore_id>.jsonl 恢复日志
    quarantine/<restore_id>/... 新增文件隔离区
```

- 授权根目录在启动参数显式给出；记录设备号与 inode，每次工具调用前校验，替换根目录立即撤销（`OUT_OF_SCOPE`）。
- 文件访问使用 Linux `openat2` + `RESOLVE_BENEATH|RESOLVE_NO_MAGICLINKS|RESOLVE_NO_SYMLINKS`（读取/创建/重命名/删除均不跟随符号链接，拒绝 `.git` 元数据目录与特殊文件）；不是字符串前缀检查。
- L1 事件只保存元数据（session/seq/source/tool/duration_ms/exit_code/bytes/status/error_code），**不保存**命令全文、聊天、凭据或原始输出。
- L3 决策只由用户/审查 CLI 写入，带来源与关联提交；模型推断不自动写入。`memory_search` 不跨工作区。
- L2 内置符号索引在内存中按需重建，可丢弃，不持久化。
- 语言服务器子进程使用独立进程组并限制环境变量（不继承代理/云凭据等），退出/超时时关闭并回收；LSP 仅用于本地代码智能，不扩大 Shell 权限。
- MCP 进程不提供 PTY、不执行恢复写回、不监听网络端口。上游 Tasks 的原生文件/终端能力仍由 Gemini 提供；禁用扩展后原生任务可复现。

## 6. 故障处理与退出

- 上游/工具错误：保留本地状态，不伪造成功；参数协议错误走 JSON-RPC，用户可修正错误以 `isError` 返回。
- Git 超时/取消：`TIMEOUT`；LSP 超时：`TIMEOUT`，崩溃/缺失：`UNAVAILABLE`；无残留进程。
- SQLite 迁移失败：保留备份并可在审查 CLI 以只读模式打开旧库继续查看。
- 磁盘满/中断：基线快照失败不会注册“完整” manifest；恢复中断留下日志与隔离副本，可检查后重试。
- 清理失败只告警，不删除唯一可恢复副本。

## 7. 已知边界与后续工作

- 本实现是独立 stdio MCP + 本地 CLI；没有修改 `xxnuo/gemini-desktop-linux` 上游代码（见 `patches/README.md`），也没有 Electron 面板补丁。
- 上游模型端工具呈现、原生终端跨轮状态、AGENTS.md 自动读取、用户脚本可见事件、账号/项目标识稳定性等仍按方案列为“尚未验证”，本实现不依赖这些能力。
- 没有实现 PTY、自动外部 Agent、自动记忆写入、Electron 任意命令 IPC；`restore_preview` 只生成计划。
- LSP 默认查找 `gopls`；也可通过 `--lsp-command`/`--lsp-arg` 指定语言服务器。未安装 `gopls` 时 `code_symbol` 使用内置部分索引，`code_references`/`code_diagnostics` 明确返回 `UNAVAILABLE`。
- 可选只读 Userscript 只是呈现层示例，等待稳定只读事件出口后再接线；不读取聊天内容，不联网。
- 一次真实 Gemini Tasks 记录模板见 `docs/REAL-TASK-RECORD.md`（需在切换正式二进制后实际运行并填写）。
- 必测用例 A01–A10 的自动/手工对照见 `docs/TEST-MATRIX.md`；A01、A09、A10 与对照实验为人工流程。

## 8. 目录结构

```text
cmd/workspace-mcp/      stdio MCP 入口
cmd/review/             本地审查、预览、批准恢复、恢复检查、内存与清理 CLI
internal/workspace/     授权、会话锁、根身份校验、openat2 文件边界
internal/gitview/       仓库状态、增量差异、统一 diff 算法
internal/snapshots/     基线清单、内容寻址存储、预览/恢复/隔离区/日志/清理
internal/events/        SQLite 迁移与脱敏事件、决策记忆
internal/lsp/           LSP stdio 客户端、位置编码转换
internal/service/       工具编排、预算/分页/修订、事件记录
internal/mcpserver/     官方 MCP SDK 严格 Schema 注册与分发
internal/review/        本地审查引擎
userscripts/            可选只读呈现脚本及测试
patches/                上游补丁说明（当前无需补丁）
config/                 MCP 配置示例
testdata/fakelsp/       仅测试用最小 LSP 服务
docs/                   测试矩阵、真实任务记录模板
Gemini-Linux-*.md       原始方案与配置验收手册
workspace_probe.py      0.1 最小协议探针
```
