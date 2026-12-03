# StackPier Web

本仓库负责 StackPier 的 M5 交互原型、Web 前端和 HTTP API 联调。后端在同级 `../stackpier`。

- 修改 API 客户端、表单、状态或联调流程前，先读 [前端 Agent 对接文档](.agents/frontend-integration.md)，再按使用的后端版本核对 `../stackpier/docs/spec/` 和 `../stackpier/internal/api/`。当前交接文档取自后端提交 `ba97769`。
- 内网联调地址和代理配置见 [后端测试实例](.agents/test-backend.md)。
- 开发和构建命令见 [README](README.md)。提交前运行 `npm run build`，会执行 TypeScript 检查和生产构建。
- 主密钥和远端凭据只在对应的调用或表单流程中使用，避免写入源码、构建环境变量或日志。
