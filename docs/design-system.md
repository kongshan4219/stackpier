# StackPier Web 设计入口与工作流

StackPier 的视觉与交互规范以项目原生 Open Artifacts Design System 为唯一维护入口，仍与代码一起存于 Git。本文仅说明如何使用设计系统、探索方案、实现与验收，不再保存第二份视觉规则。

## 设计系统入口

- **[Web 设计规则](../artifacts/stackpier-web-design-system/project/Web-设计规则.md)**：页面布局、颜色与排版、表格和监控、表单、反馈及无障碍、[界面检查](../artifacts/stackpier-web-design-system/project/Web-设计规则.md#7-界面检查)。新增或调整界面时必须先读相关章节。
- [设计系统 README](../artifacts/stackpier-web-design-system/project/README.md) 提供原生 Design System 的规则、令牌、组件和资源入口；[设计资产目录](../artifacts/README.md) 提供交互原型及 Open Artifacts 接入方式。
- 产品范围、操作条件、确认要求以[产品设计](product/product-design.md)、[API 协议](spec/api-protocol-spec.md)和[术语表](glossary.md)为准；实现复用[CSS 变量](../web/src/styles.css)和[共享组件](../web/src/ui.tsx)，实际业务行为仍以源码与测试为准。

## 共享 UI 原型优先

运行总览、服务器与文件管理、项目模板、证书管理、DNS 管理、备份管理、工作负载、任务记录、系统设置及系统更新中已接入的流程以[可运行交互原型](../web/README.md#交互原型)展示现行 UI。已授权的界面开发先在任务分支用 `npm run prototype` 调整共享 React 组件，按需从[模拟 API 入口](../web/src/prototype-backups.ts)接入模块场景和回归测试。复用正式页面、样式、表单校验与交互逻辑，不复制页面。明确的小调整直接在原型模式核对。有实质取舍时先确认方案，再接入真实接口并按[可视化验收](testing.md#可视化验收)复核正式页面。模拟回执不能证明真实操作成功。

Open Artifacts 继续维护设计系统、方案探索和未迁移流程。已覆盖的流程无需逐次手工同步同版画板，旧画板仅供参考。场景、端口与验证步骤见 [Web 交互原型](../web/README.md#交互原型)。原型优先不扩大设计或实现授权。

## Open Artifacts 设计探索

已有明确方案的局部改动直接复用现有样式和组件。用户要求先看设计，或布局、信息组织、交互流程存在实质取舍时，才进入设计探索。只读分析不写设计源文件，仅获设计授权不修改产品代码。

1. **定位设计**　从项目 [artifacts/](../artifacts/README.md) 查找相关作品，先读当前产品合同、页面实现与现有设计；需要设计系统时按官方 `design-system` 和 `design` 技能读取 README、tokens 与所需组件，不另造一套视觉规则。优先使用已安装的 Open Artifacts MCP 工具，只有 CLI 时按官方技能调用。未安装、未连接或没有指定作品访问权时如实说明；可以继续读取仓库中的设计源文件，不能宣称已完成未实际执行的原型预览或远程同步。
2. **探索与确认**　复用已有原生 `design` 作品，新增或修改相关页面与 `.dc.html` 画板，保留已确认方案。新画板安装 StackPier 原生设计系统（`canvas.json` 的 `designSystems` 与 `project/ds/stackpier/` 一并保存）。用合成数据表达真实业务状态；对比方案使用相同视口、主题及数据。需要选择时提供画板/交互预览链接、明确差异与建议，不擅自改变正式业务合同。
3. **原型检查**　按官方类型技能执行 `check`（MCP 的 `Artifact call` 或该类型 CLI），在原型预览实际点击受影响的交互并检查桌面与必要的窄屏。设计系统修改后按官方流程生成派生文件，并按需同步受影响原型的安装副本；不要直接修改副本或生成文件。`check` 只验证结构和资源，不等同于视觉、交互或生产验收。
4. **实现与验收**　用户确认视觉方案、且已授权实现后，以选定画板为视觉目标，按原生设计系统的视觉规则与产品/API 合同复用实际代码组件。按[可视化验收](testing.md#可视化验收)在真实 WebUI 浏览器操作对照，明确原型和实测的不同行为；业务实机验收不能用原型顶替。无需为每次小修改强制绘稿或全量复刻页面。

### 设计资产与版本管理

- 项目级 `.agents/open-artifacts/settings.json` 采用官方 workspace 方式，不同 Agent 共用项目根 `artifacts/`。目录、原生类型与打开方式见[设计资产入口](../artifacts/README.md)，无需复制到其他设计目录或为各 Agent 创建独立规范。
- 详细视觉与交互规则只在原生 Design System 中维护；本文件仅规定工程流程。正式产品/API 合同和实际业务行为仍以对应规范及源码为准。修改视觉规则时直接更新原生设计系统，按需生成派生文件及同步使用它的原型；不要重复维护另一份规范或把未确认的探索稿当成正式规则。
- [官方 Git 方案](https://github.com/openartifactsai/open-artifacts/blob/v0.38.0/docs/settings.md#choosing)用于保存设计源文件、所需资源与安装的设计系统副本。本机运行状态、历史快照、分享凭据、临时导出不入库。Git 记录确认的版本，Open Artifacts 负责编辑、预览和协作；远程共享与 git push 是独立操作。跨设备先核对已有远端作品、权限和本地文件，不重新发布同名作品或盲目覆盖，冲突需处理后再提交。
- 远程数据由 StackPier 独立备份；备份与恢复遵循实际部署模板及 [Open Artifacts 官方备份说明](https://github.com/openartifactsai/open-artifacts/blob/v0.38.0/docs/hosting-server.md#backup-and-restore)。同步不等于备份，Git 不保存远程账号、权限和分享关系。

- 对仍由画布维护的流程，同一用户流程的新版设计原位替换旧画板与链接，必要状态（例如展开、对话框、响应式、离线）按实际模块归类。旧版本和探索稿只通过 Git 历史追踪，不在当前入口并排展示。
