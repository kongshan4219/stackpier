# StackPier Web

`web/` 遵循仓库根目录的[开发规范](../AGENTS.md)。本目录维护控制台、API 客户端和浏览器验收脚本。

- 在 `web/` 中执行前端命令，提交前运行 `npm run build`。界面改动在浏览器验证，接口改动按需联调，在交付说明中记录结果。见[本地开发与构建](README.md)。
- 修改 API 客户端、表单或状态时，查阅[前端对接说明](../.agents/frontend-integration.md)，并按目标版本核对 [HTTP 协议](../docs/spec/api-protocol-spec.md)和[后端路由实现](../internal/api/)。
- 打包版联调使用[测试实例的站点地址](.agents/test-backend.md#当前验收入口)。主密钥和远端凭据仅用于对应请求或表单，避免写入源码、构建环境变量或日志。
