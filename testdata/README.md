# 测试数据

- 自动化测试全部在 `t.TempDir()` 中创建一次性 Git 仓库（见 `internal/testutil/repo.go`），不使用真实隐私数据，也不会写入 `testdata/`。
- `testdata/fakelsp/` 是仅用于测试的最小 LSP stdio 服务（utf-8 坐标、固定符号/引用/诊断），不属于正式运行时依赖。
- 手工验收可使用 `Gemini-Linux-Setup.md` 建立的测试仓库，或 `docs/TEST-MATRIX.md` 中的命令创建临时仓库。
