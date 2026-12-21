# 卸载与撤销说明

本实现不修改 Gemini Desktop 安装包或上游源码，撤销只需移除配置、可选脚本与本地状态。以下步骤先完全退出 Gemini（包括托盘进程）。

## 1. 移除 MCP 配置

编辑 `~/.config/gemini-desktop/mcp_config.json`：

- 只删除 `mcpServers` 内的 `workspace` 项（或旧的 `workspace_lab` 示例项），注意相邻逗号，保留其他服务。
- 如果该文件原本不存在，可直接删除整个文件。
- 校验 JSON：

```bash
python3 -m json.tool ~/.config/gemini-desktop/mcp_config.json >/dev/null && echo OK
```

- 若此前用 `Gemini-Linux-Setup.md` 第 5 节合并过探针配置，并按第 6 节保留了备份 `mcp_config.json.bak.<ns>`，且之后未修改其他配置，可还原该备份。

## 2. 恢复 Tasks 设置（可选）

在 设置 → Tasks 中按原状调整：文件工具范围、命令沙箱、修改前备份、Antigravity MCP 导入、内置浏览器工具、自定义脚本。若之前从 `sandbox.json.bak.<ns>` 备份恢复（本实现安装时写入 `sandbox.json`），可：

```bash
# 确认备份文件后执行，文件名以实际为准
cp ~/.config/gemini-desktop/sandbox.json.bak.<ns> ~/.config/gemini-desktop/sandbox.json
```

## 3. 停止/移除可执行文件与配置示例

- 本实现构建产物在仓库 `bin/`（`workspace-mcp`、`review`）；直接删除仓库目录或其中的 `bin/` 即可。
- 如果曾将二进制复制到其他路径（例如 `~/.local/share/gemini-workspace-tools/`），一并删除对应目录。
- 0.1 探针安装在 `~/.local/share/gemini-lab-tools/`，如不再需要可删除。

## 4. 清除本地状态（快照可能包含仓库内容副本）

默认状态目录 `$XDG_STATE_HOME/gemini-workspace` 或 `~/.local/state/gemini-workspace`。**确认不再需要恢复副本后再删除**；quarantine 目录可能保存了被移动出的文件：

```bash
state="${XDG_STATE_HOME:-$HOME/.local/state}/gemini-workspace"
ls -la "$state"          # 先检查 manifests/previews/journals/quarantine
rm -rf "$state"          # 确认后删除
```

如果曾用 `--state-dir` 自定义位置，请删除对应目录。

## 5. 移除 Userscript（可选）

- 在 设置 → 脚本 中停用自定义脚本并移除 `userscripts/task-summary.js`。
- 该脚本只创建 `#gemini-workspace-task-summary` 面板并监听 `gemini-workspace-status` 事件；卸载/停用后原生功能不受影响（热重载时旧实例会先 `unmount()` 清理自身面板与监听器）。

## 6. 清理测试仓库与探针

仅清理自己创建的测试目录，不要误删日常仓库。例如：

```bash
rm -rf ~/gemini-lab.XXXXXXXX          # 以实际路径为准
rm -rf ~/.local/share/gemini-lab-tools
```

在 Gemini 设置中断开连接目录；解除连接目录不会自动删除独立 MCP 配置（反之亦然）。

## 7. 验证

重新启动 Gemini，新建任务确认：

- 工具列表中不再出现 `workspace_*` / `code_*` / `checkpoint_list` / `restore_preview` / `memory_search`。
- 原生 Tasks 文件/终端能力正常。
- 没有残留 `workspace-mcp` / LSP 子进程：

```bash
ps -eo pid,args | grep -E 'workspace-mcp|gopls|fakelsp' | grep -v grep
ls "$state/locks" 2>/dev/null   # 若状态目录已删则不存在
```
