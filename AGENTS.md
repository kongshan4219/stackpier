# StackPier Web

本仓库负责 StackPier 的 M5 交互原型、Web 前端和 HTTP API 联调。后端在同级 `../stackpier`。

- 启动和构建命令见 [README](README.md)。提交前运行 `npm run build`。界面改动在浏览器验证，接口改动按需联调，结果简要写在交付说明里。
- 修改 API 客户端、表单或状态时，查阅 [前端 Agent 对接文档](.agents/frontend-integration.md)，并按后端版本核对 `../stackpier/docs/spec/` 和 `../stackpier/internal/api/`。
- 内网实例与代理配置见 [后端测试实例](.agents/test-backend.md)。主密钥和远端凭据仅用于对应请求或表单，避免写入源码、构建环境变量或日志。
