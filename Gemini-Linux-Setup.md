# Gemini Desktop Linux 配置与验收手册

2026-12-21 · 适用于 xxnuo/gemini-desktop-linux · Bash · 配套 workspace_probe.py

**目标**　在现有 Gemini Desktop 的 Tasks 中，让 Gemini 自己完成读代码、修改、执行测试、检查结果的循环。先测试原生能力，再按需增加本地 MCP。不需要 Gemini API Key、Antigravity CLI 或其他模型。只想使用原生能力可跳过第 4 至 6 节。

## 1　确认版本与环境

本文依据[仓库默认分支说明](https://github.com/xxnuo/gemini-desktop-linux#readme)和 Go 连接器源码编写。1.25.4 是仓库标注的 Windows 上游资源版本，发行包版本另计。记录本机包版本、发行渠道和桌面环境。缺少下述入口时，先对照所装版本对应 tag 的 README 与 [Releases](https://github.com/xxnuo/gemini-desktop-linux/releases)。已安装可直接使用，无需换包。

在普通用户 Bash 中执行。后续命令尽量沿用同一个终端。

```bash
command -v gemini-desktop git python3 bwrap
python3 --version
printf 'desktop=%s session=%s\n' "$XDG_CURRENT_DESKTOP" "$XDG_SESSION_TYPE"
cfg="${XDG_CONFIG_HOME:-$HOME/.config}/gemini-desktop"
state="${XDG_STATE_HOME:-$HOME/.local/state}/gemini-desktop"
printf 'config=%s\nstate=%s\n' "$cfg" "$state"
```

AppImage 可能没有 PATH 启动命令，下文用实际 AppImage 路径替代。示例要求 Python ≥3.10。按发行版补齐缺少的工具，只选一行。

```bash
# Arch
sudo pacman -S --needed git python bubblewrap ripgrep
# Debian / Ubuntu
sudo apt install git python3 bubblewrap ripgrep
# Fedora
sudo dnf install git python3 bubblewrap ripgrep
```

匹配连接器的两个基础探测。成功只说明系统支持相关操作，不证明每个工具都受隔离。

```bash
if bwrap --ro-bind / / --unshare-user --unshare-pid true ||
   bwrap --ro-bind / / --unshare-pid true; then
  echo '基础探测通过'
else
  echo '隔离不可用，暂停命令执行并检查系统策略'
fi
```

两次失败时连接器可能回退到受控目录和精简环境。保留系统安全策略，先排查发行版的用户命名空间限制。未通过前只做文件浏览，不运行项目代码。

## 2　建立一次性测试项目

在没有私密数据的目录中建立新仓库。仅为本次提交指定 Git 身份。逐段执行，遇到错误先停止。

```bash
lab=$(mktemp -d "$HOME/gemini-lab.XXXXXXXX") || exit 1
git init -q -b main "$lab"
printf 'def add(a, b):\n    return a - b\n' > "$lab/calc.py"
printf 'from calc import add\nassert add(2, 3) == 5\n' > "$lab/check.py"
git -C "$lab" add calc.py check.py
git -C "$lab" -c user.name=Lab -c user.email=lab@example.invalid commit -qm baseline
printf '请连接此目录 %s\n' "$lab"
(cd "$lab" && python3 -B check.py)
```

最后一条应当出现 AssertionError。这是预设缺陷。如果出现其他错误，先检查 Python 和当前路径。

## 3　配置并验收原生 Tasks

1. 使用应用的系统浏览器登录流程。若旧账号要求补授权，核对权限后操作。仅在未使用原生登录的回退流程中使用「设置 → Tasks → 授权 Tasks」。不要手填访问令牌。
2. 在 Tasks 中连接上一步输出的目录。只连接该测试目录。限制文件访问范围为连接目录，开启命令沙箱、修改前备份和备份失败提醒。先关闭 Antigravity MCP 导入、浏览器工具、自动允许操作和自定义脚本。
3. 新建任务并确认已选中该目录。发送以下指令。

> 在连接的测试仓库里先运行 python3 -B check.py，记录实际失败信息。只修改 calc.py 修复问题，禁止改测试或提交。复跑相同命令，再运行 git diff -- calc.py。报告前后结果和修改理由。若命令不可用请停止并说明。

本地核对，不能只看模型文字。

```bash
(cd "$lab" && python3 -B check.py && echo PASS)
git -C "$lab" status --short
git -C "$lab" diff -- calc.py
git -C "$lab" diff HEAD -- check.py
```

预期 PASS，仅 calc.py 有未暂存修改，最后一条无输出。若模型只描述操作，检查是否进入 Tasks、连接目录和授权是否有效。记录实际工具卡片及审批次数。至此已完成最小开发闭环。

## 4　可选扩展：用只读 MCP 验证本地接入

配套脚本只提供 workspace_probe，返回分支、已跟踪变更路径数和随机回执。不列文件名，不读取文件正文，不调用模型，不监听网络端口。只用于自己创建的可信仓库。Git 可受仓库配置影响，脚本没有独立沙箱。它绑定启动参数中的固定目录，切换聊天或账号不会自动切换目录。请勿长期挂载私有仓库。

先查看脚本源码。在下载目录打开终端，或将 src 改为实际文件位置。若换了终端，重新设置 lab 为第 2 节打印的绝对路径。

```bash
src="$PWD/workspace_probe.py"
bindir="${XDG_DATA_HOME:-$HOME/.local/share}/gemini-lab-tools"
mkdir -p "$bindir"
install -m 700 "$src" "$bindir/workspace_probe.py"
printf '%s\n' '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"workspace_probe","arguments":{}}}' |
  python3 -I "$bindir/workspace_probe.py" "$lab"
```

应返回 isError 为 false，分支 main，tracked_changes 为 1。此处只测试调用处理函数，完整握手由客户端发起。脚本是最小协议示例，未实现全部 MCP 特性。

## 5　合并配置

从托盘完全退出 Gemini。下段只添加一个服务，拒绝覆盖同名项、重复 JSON 键、符号链接配置和无法解析的文件。已有配置会备份在同目录，可能含私密字段，请限制访问。若从桌面启动的应用使用不同 XDG 环境，请改用实际配置路径。

```bash
cfg="${XDG_CONFIG_HOME:-$HOME/.config}/gemini-desktop"
python3 - "$cfg" "$bindir/workspace_probe.py" "$lab" <<'PY'
import json, pathlib, sys, tempfile, os, time
from pathlib import Path
os.umask(0o077)
base, script, root = map(Path, sys.argv[1:])
if not script.is_file() or not root.is_absolute() or not (root / '.git').exists():
    sys.exit('Check script and lab paths')
base.mkdir(parents=True, exist_ok=True)
p = base / 'mcp_config.json'
if p.is_symlink():
    sys.exit('Refusing symlink')
def unique(items):
    if len(dict(items)) != len(items):
        raise ValueError('duplicate JSON key')
    return dict(items)
old = p.read_bytes() if p.exists() else None
data = json.loads(old, object_pairs_hook=unique) if old is not None else {}
servers = data.setdefault('mcpServers', {})
if not isinstance(servers, dict) or 'workspace_lab' in servers:
    sys.exit('Check existing mcpServers / workspace_lab')
servers['workspace_lab'] = dict(command=sys.executable,
    args=['-I', str(script.resolve()), str(root.resolve())], timeoutSeconds=15)
if old is not None:
    backup = base / ('mcp_config.json.bak.' + str(time.time_ns()))
    with backup.open('xb') as f:
        f.write(old)
    print('Backup', backup)
with tempfile.NamedTemporaryFile('w', dir=base, delete=False) as f:
    json.dump(data, f, ensure_ascii=False, indent=2)
    f.write('\n')
os.replace(f.name, p)
print('Updated', p)
PY
```

等效结构如下，路径仅作示意。已执行合并脚本就不必再手动编辑。

```json
{
  "mcpServers": {
    "workspace_lab": {
      "command": "/usr/bin/python3",
      "args": ["-I", "/absolute/path/workspace_probe.py", "/absolute/path/gemini-lab"],
      "timeoutSeconds": 15
    }
  }
}
```

重新启动 Gemini，新建同一目录下的任务。不要在消息中提供预期分支、计数或回执。

> 请列出本地 MCP 工具，调用 workspace_lab 的 workspace_probe 两次，参数均为空对象。原样返回两次的分支、变更计数和 receipt。禁止使用终端代替。若工具未发现，报告实际错误。

两次回执应不同，计数相同。结合工具记录核对。随后在终端手动增加一处变更，再让 Gemini 复查。

```bash
printf '\n# local probe\n' >> "$lab/check.py"
git -C "$lab" status --short
```

计数应从 1 变为 2。此改动仅用于测试目录。未跟踪文件不计数，重命名按删除和新增分别计数。若显示旧值，排查模型是否复述、进程是否仍绑定旧目录。

## 6　撤销示例

完全退出应用。打开上述 mcp_config.json，只删除 mcpServers 内的 workspace_lab 项，注意相邻逗号。保留其他服务。若此后未修改其他配置，也可用第 5 节打印的精确备份还原。若原先无配置，可保留空的 mcpServers 对象。

```bash
python3 -m json.tool "$cfg/mcp_config.json" >/dev/null && echo OK
```

重新启动并确认示例工具消失。断开测试目录，在文件管理器核实路径后清理测试仓库、脚本及不再需要的备份。解除连接目录本身不会移除独立 MCP 配置。

## 7　转入日常开发

- 建议在干净仓库中先用独立工作树。例：在项目根目录运行 `git worktree add -b gemini/first ../gemini-first HEAD`。只包含 HEAD 已提交内容。若主仓库的 Git 元数据在沙箱外，关联工作树的 Git 命令可能失败。可改用独立克隆 `git clone --no-local . ../gemini-first-clone`，避免扩大目录权限。验收前不要推送。
- 在任务首条指令中明确要求先读 AGENTS.md。不要假定自动加载。建议写明构建命令、测试范围、禁止操作和验收标准。
- 首次只装一个可信 MCP。优先使用本机固定版本的可执行文件和绝对路径。避免用自动拉取最新版的启动命令。开启 Antigravity 配置导入前先审查其中每个服务。
- 浏览器测试使用独立、无个人登录的 Chrome/Cromite 配置目录，只在本机启用调试。连接器默认探测 9222、9223。开启 Tasks 内置浏览器工具，先验证快照，再按需允许页面脚本。不要混用 Electron 自身调试端口。任务结束后关闭调试浏览器。
- UI 脚本置于配置目录下 userscripts/*.js，设置 → 脚本中启用自定义脚本。先只试内置全宽聊天。崩溃时完全退出后运行 `gemini-desktop --safe-mode`，检查内置与自定义开关。脚本有机会接触聊天内容，仅启用审阅过的代码。

**日常任务模板**

> 先读取项目规则并记录初始 Git 状态。目标为〔目标〕，验收命令为〔命令〕。保留已有修改，只编辑与目标相关的文件。先复现，再修改并验证。失败时根据真实输出修正。不得推送、部署或更改凭据。最后列出变更、测试结果及未验证项。

## 8　排错和额度核对

| 现象 | 检查顺序 |
|---|---|
| 无 Tasks 或无文件夹入口 | 安装渠道及 tag → 账号可用性 → 原生授权 → 完全退出重启 |
| 终端找不到解释器 | 核对图形会话 PATH、绝对路径、沙箱内可见目录 |
| MCP 不可见 | 检查 JSON → 第 4 节直调 → 服务是否 disabled → 重启新任务 → 查看连接器日志 |
| MCP 握手失败 | 检查 stdout 只有协议消息、Python 版本、协议协商；必要时用正式 SDK 替代最小示例 |
| 配置已改但目录仍旧 | 相邻轮次可保留进程，完全退出并确认旧进程结束 |
| 没有可恢复备份 | 确认已开启备份。不能假定 Shell、MCP 修改也受覆盖，优先核对独立工作树 |
| 浏览器连不上 | 检查 CDP 端口、独立配置目录、浏览器状态及连接器配置 |

```bash
state="${XDG_STATE_HOME:-$HOME/.local/state}/gemini-desktop"
tail -n 80 "$state/logs/gemini.log" "$state/connector.log"
```

若路径不同，先在 state 目录查找实际日志。不要上传原始日志、OAuth 凭据、MCP 配置或源代码。排查只保留脱敏时间、错误类型和版本。

**额度观察**　在没有其他任务并发的时段记下 Gemini 和 Antigravity 各自可见用量、重置时间和额外积分设置。只运行第 3 节，等待用量刷新后再次记录。跨重置窗口、显示精度不足、延迟更新均记为未知。工具调用次数不能换算为精确额度。本例没有外部推理调用，Google 服务端如何划分额度仍由产品决定。

[Google Tasks 使用限制](https://support.google.com/gemini/answer/17094507) · [连接器 MCP 实现](https://github.com/xxnuo/gemini-desktop-linux/blob/main/gemini-desktop-bin/connector/internal/tools/mcp.go) · [沙箱实现](https://github.com/xxnuo/gemini-desktop-linux/blob/main/gemini-desktop-bin/connector/internal/tools/sandbox.go)
