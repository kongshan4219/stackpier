# StackPier 设计资产

本目录为 Open Artifacts 官方 workspace 目录，随项目代码管理版本。详细视觉规则以 [原生 Web 设计规则](stackpier-web-design-system/project/Web-设计规则.md) 为唯一维护来源；[设计工作流](../docs/design-system.md)用于指导工程实施和验收。

| 作品 | Open Artifacts 类型 | 本地入口 |
| --- | --- | --- |
| StackPier Web Design System | `design-system` | [README](stackpier-web-design-system/project/README.md) · [规则](stackpier-web-design-system/project/Web-设计规则.md) · [tokens](stackpier-web-design-system/project/tokens.json) |
| StackPier WebUI · 全模块交互原型 | `design` | [canvas.json](stackpier-workload-and-backup-prototype/project/canvas.json) · [运行总览](stackpier-workload-and-backup-prototype/project/Overview.dc.html) · [工作负载列表](stackpier-workload-and-backup-prototype/project/WorkloadListActual.dc.html) |

- 设计系统包含语义令牌、浅深主题、字体、文字规则、组件静态预览及资源；组件预览不包含产品 React 运行时。原型覆盖当前 WebUI 主导航模块及代表性详情、配置表单、安全确认流程、浅色/深色和 390 px 窄屏；使用合成数据，不是完整产品实现。
- 已配置 Open Artifacts 的 Agent 通过官方 `Artifact` 工具查找当前项目作品并打开、读取；无 MCP 时可用官方类型技能的 CLI。未连接时直接读本目录源文件，明确预览/同步缺口。其他 Agent 按各自官方接入方式安装工具，不需要复制项目配置；设备登录与凭据不入库。
- 使用原生画布及现有设计系统，读取它的 README、tokens 及所需组件/规则；通过官方设计系统安装和同步功能更新画布副本。安装的副本随原型保存且不能作为设计系统的独立编辑入口。
- Git clone 获得设计源文件，不自动获得已有远程连接。已有远程作品时，由有权限的设备核对并关联原作品；不要因本地服务元数据已忽略就另建同名共享作品。编辑前处理 Git 和 Open Artifacts 同步差异，确认稿与实现一起提交。
- [Manrope 字体许可证](LICENSE-Manrope.txt)。日常截图、录屏与临时导出不放在设计源码目录；证据归档见[可视化验收](../docs/testing.md#可视化验收)。不保存真实凭据、生产数据或私人评论。

## v0.11.7 历史原型覆盖（不代表当前入口）

基线为正式发布提交 d385310。保留原有九张场景示例，新增 103 张基于实际 WebUI React 组件离线渲染的原生可编辑画板，共 112 张、13 个画布页面。页面布局样式快照 project/webui-layout.css 来自当前发布版页面 CSS，基础色彩、排版与共用组件仍使用原生设计系统安装副本，不形成第二份正式视觉规则。

| 模块 | 画板数 | 主要覆盖 |
| --- | ---: | --- |
| 工作负载与部署 | 24 | 四类工作负载、筛选与版本对照、部署、日志、卸载、备份 |
| 备份管理与恢复 | 22 | 计划、批次进度、记录、独立归档、下载、导入、恢复、存储 |
| 窄屏与主题 | 9 | 窄屏与深色场景 |
| 运行总览与快速跳转 | 2 | 总览、快速跳转 |
| 服务器与监控 | 9 | 列表、在线/离线/待探测详情、监控、新建与编辑、旧 root 连接迁移 |
| 项目模板与版本 | 8 | 模板列表、上传、文件编辑、版本历史、备份配置与审批 |
| 服务器存储 | 3 | 服务器存储、Docker 卷清单与删除确认 |
| 证书管理 | 17 | 证书、申请/导入/续签、配置、同步、ACME 账户、执行、凭据及检查设置 |
| DNS 管理 | 6 | 域名选择、记录、增改删、共用凭据 |
| 任务记录 | 4 | 任务列表、执行中/成功/失败详情 |
| 系统设置 | 4 | 配置、访问密钥、备份目的地、Webhook |
| 系统更新 | 4 | 当前版本、新版本、升级确认、本机备份 |
| 登录与访问 | 1 | 登录入口 |

所有 112 张原生画板已核对实际加载；重点点击总览→工作负载、待部署筛选与计数、原位版本对照、部署预览→模拟成功及 390 px 导航，并检查备份详情和深色视觉。只演示代表性资源与主要业务状态，不执行真实 API、命令、删除、认证、上传或下载；未模拟的按钮明确标注不可执行。真实业务行为和全量异常组合仍以源码与测试为准。


#28：服务器原型更新为固定 root SSH、移除 sudo 选择，新增旧账号迁移画板（113 张画板）；与产品实现分支一同验收。

## 服务器文件管理

在原型中选择「服务器文件管理 · #15」。新增四张画板，分别展示[根目录](stackpier-workload-and-backup-prototype/project/ServerFiles.dc.html)、[实例目录](stackpier-workload-and-backup-prototype/project/InstanceFiles.dc.html)、[编辑模板文件](stackpier-workload-and-backup-prototype/project/FileEdit.dc.html)和[窄屏](stackpier-workload-and-backup-prototype/project/MobileFiles.dc.html)。从实例目录进入 project，打开 compose.yaml，修改后保存并确认覆盖。可通过面包屑返回根目录。改动仅保存在当前画板的内存中，传输、复制、移动和权限操作仅作示意。完整范围见[设计稿](../docs/drafts/designs/server-files.md)。

## 工作负载详情

在原型中选择「工作负载详情 · [#31](https://github.com/kongshan4219/stackpier/issues/31)」，打开[双栏概览](stackpier-workload-and-backup-prototype/project/WorkloadOverview.dc.html)或[窄屏](stackpier-workload-and-backup-prototype/project/MobileWorkloadOverview.dc.html)。以 nginx 的 Compose 项目为例，查看运行状态和版本差异，切换日志、部署记录和备份，点击「预览部署」并模拟确认后对照版本变化。窄屏可在运行状态中展开版本。

两张画板共用响应式布局。记录和日志均为合成数据，操作只改变画板内存，编辑和部署弹窗仅示意入口及反馈，卸载止于预览。关联页面沿用原有示例资源。

## #35：当前原型入口

现有 116 张画板、14 个画布页面。服务器存储、卷清单与卷删除确认三张历史画板及导航入口已移除；服务器详情保留监控和文件管理入口。两种 Compose 卸载均保留 Docker 卷，完全卸载仅删除不受挂载与其他容器引用保护的实例目录数据。历史数量与验收结论保留供追溯。

静态结构与画板链接可使用 `python3 -m unittest discover -s web/test -p test_design_canvas.py` 核验（从仓库根执行）；该检查不代替 Open Artifacts 原生渲染及远程同步验收。
