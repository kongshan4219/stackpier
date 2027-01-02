# StackPier Web

在 `web/` 执行前端命令，遵循[仓库规范](../AGENTS.md)。

## 按需阅读

- 页面、组件、主题和交互先查[原生 Web 设计规则](../artifacts/stackpier-web-design-system/project/Web-设计规则.md)及[工程设计流程](../docs/design-system.md)，复用现有样式和共享组件。纯样式调整只需核对相关页面、样式和测试。
- 修改 API 客户端、表单或业务状态时，选读[前端对接说明](../.agents/frontend-integration.md)对应章节，按目标版本核对 [HTTP 协议](../docs/spec/api-protocol-spec.md)、[后端实现](../internal/api/)和实际响应。
- 打包版联调见[测试实例](.agents/test-backend.md#当前验收入口)。主密钥与远端凭据仅用于对应请求或表单，禁止写入源码、构建环境变量、日志、设计与验收材料。

## 设计探索

已接入[交互原型](README.md#交互原型)的模块（首批为备份管理）优先在原型模式开发和检查共享 UI，再联调正式接口。改动模拟数据或入口还要运行 `npm run build:prototype`。用户要求设计稿或信息组织、操作流程有实质取舍时，按[Open Artifacts 设计探索](../docs/design-system.md#open-artifacts-设计探索)处理。只读分析不改画板，只交付设计时不改产品代码。

## 验收

前端实现按[测试指南](../docs/testing.md#前端测试)执行回归，提交前运行 `npm run build`。界面改动在浏览器复核[受影响的场景](../artifacts/stackpier-web-design-system/project/Web-设计规则.md#7-界面检查)，涉及跨端行为时做[同站验收](../docs/testing.md#跨端验收)。交付[视觉证据](../docs/testing.md#可视化验收)与实际检查结果，列明未测范围。
