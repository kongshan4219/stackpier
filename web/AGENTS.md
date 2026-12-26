# StackPier Web

在 `web/` 执行前端命令，遵循[仓库规范](../AGENTS.md)。

## 按需阅读

- 页面、组件、主题和交互先查[Web 设计规范](../docs/design-system.md)，复用现有样式和共享组件。纯样式调整只需核对相关页面、样式和测试。
- 修改 API 客户端、表单或业务状态时，选读[前端对接说明](../.agents/frontend-integration.md)对应章节，按目标版本核对 [HTTP 协议](../docs/spec/api-protocol-spec.md)、[后端实现](../internal/api/)和实际响应。
- 打包版联调见[测试实例](.agents/test-backend.md#当前验收入口)。主密钥与远端凭据仅用于对应请求或表单，禁止写入源码、构建环境变量、日志、设计与验收材料。

## 验收

前端实现按[测试指南](../docs/testing.md#前端测试)执行回归，提交前运行 `npm run build`。界面改动在浏览器复核[受影响的场景](../docs/design-system.md#7-界面检查)，涉及跨端行为时做[同站验收](../docs/testing.md#跨端验收)，交付时记录结果和未测范围。
