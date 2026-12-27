# StackPier 设计资产

本目录为 Open Artifacts 官方 workspace 目录，随项目代码管理版本。详细视觉规则以 [原生 Web 设计规则](stackpier-web-design-system/project/Web-设计规则.md) 为唯一维护来源；[设计工作流](../docs/design-system.md)用于指导工程实施和验收。

| 作品 | Open Artifacts 类型 | 本地入口 |
| --- | --- | --- |
| StackPier Web Design System | `design-system` | [README](stackpier-web-design-system/project/README.md) · [规则](stackpier-web-design-system/project/Web-设计规则.md) · [tokens](stackpier-web-design-system/project/tokens.json) |
| StackPier Workload and Backup Prototype | `design` | [canvas.json](stackpier-workload-and-backup-prototype/project/canvas.json) · [工作负载列表](stackpier-workload-and-backup-prototype/project/Main.dc.html) |

- 设计系统包含语义令牌、浅深主题、字体、文字规则、组件静态预览及资源；组件预览不包含产品 React 运行时。原型包含工作负载列表、详情、部署、备份进度和窄屏示例；使用合成数据，不是完整产品实现。
- 已配置 Open Artifacts 的 Agent 通过官方 `Artifact` 工具查找当前项目作品并打开、读取；无 MCP 时可用官方类型技能的 CLI。未连接时直接读本目录源文件，明确预览/同步缺口。其他 Agent 按各自官方接入方式安装工具，不需要复制项目配置；设备登录与凭据不入库。
- 使用原生画布及现有设计系统，读取它的 README、tokens 及所需组件/规则；通过官方设计系统安装和同步功能更新画布副本。安装的副本随原型保存且不能作为设计系统的独立编辑入口。
- Git clone 获得设计源文件，不自动获得已有远程连接。已有远程作品时，由有权限的设备核对并关联原作品；不要因本地服务元数据已忽略就另建同名共享作品。编辑前处理 Git 和 Open Artifacts 同步差异，确认稿与实现一起提交。
- [Manrope 字体许可证](LICENSE-Manrope.txt)。日常截图、录屏与临时导出不放在设计源码目录；证据归档见[可视化验收](../docs/testing.md#可视化验收)。不保存真实凭据、生产数据或私人评论。
