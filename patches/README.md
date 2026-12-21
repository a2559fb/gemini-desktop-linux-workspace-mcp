# 上游补丁说明

当前实现**不需要修改** `xxnuo/gemini-desktop-linux` 上游源码：

- 能力通过独立 stdio MCP 服务提供，配置从 `~/.config/gemini-desktop/mcp_config.json` 读取（需关闭 Antigravity MCP 导入）。
- 审查与恢复由独立命令行 `bin/review` 提供，不注入 Electron 或网页上下文。
- 禁用/移除 MCP 配置后，原生 Gemini Tasks 能力保持不变，可复现原生任务行为。

如果将来必须增加最小上游修复/适配，请在此目录按以下规则存放并记录：

1. 先固定并在报告写入本地 `git rev-parse HEAD`、上游资源版本（如 1.25.4）与补丁清单。
2. 使用上游 `Makefile` 的 `make dev DEV_ISOLATED=1` 与 `make test` 进行独立开发配置验证；隔离配置只隔离开发数据，不替代命令沙箱。
3. 补丁匹配失败时禁用相关功能，不静默降级到不安全路径。
4. 不放宽任何 Electron 任意命令 IPC / Node 暴露给网页的边界；必要事件出口优先独立面板与最小 Go Unix socket（0700 目录、0600 文件、校验同用户对端身份）。

当前无补丁文件。
