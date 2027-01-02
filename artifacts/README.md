# StackPier 设计资产

运行总览、服务器与文件管理、项目模板、证书管理、DNS 管理、备份管理、工作负载、任务记录、系统设置和系统更新已接入[共享 React 交互原型](../web/README.md#交互原型)。已覆盖流程的现行界面、场景、端口与验证步骤以该入口为准，下方画板保留为设计参考及尚未模拟流程的演示。设计系统仍在这里维护。

本目录为 Open Artifacts 官方 workspace 目录，随项目代码管理版本。详细视觉规则以 [原生 Web 设计规则](stackpier-web-design-system/project/Web-设计规则.md) 为唯一维护来源；[设计工作流](../docs/design-system.md)用于指导工程实施和验收。

| 作品 | Open Artifacts 类型 | 本地入口 |
| --- | --- | --- |
| StackPier Web Design System | `design-system` | [README](stackpier-web-design-system/project/README.md) · [规则](stackpier-web-design-system/project/Web-设计规则.md) · [tokens](stackpier-web-design-system/project/tokens.json) |
| StackPier WebUI · 全模块交互原型 | `design` | [canvas.json](stackpier-workload-and-backup-prototype/project/canvas.json) · [运行总览](stackpier-workload-and-backup-prototype/project/Overview.dc.html) · [工作负载列表](stackpier-workload-and-backup-prototype/project/Main.dc.html) |

- 设计系统包含语义令牌、浅深主题、字体、文字规则、组件静态预览及资源；组件预览不包含产品 React 运行时。原型覆盖当前 WebUI 主导航模块及代表性详情、配置表单、安全确认流程、浅色/深色和 390 px 窄屏；使用合成数据，不是完整产品实现。
- 已配置 Open Artifacts 的 Agent 通过官方 `Artifact` 工具查找当前项目作品并打开、读取；无 MCP 时可用官方类型技能的 CLI。未连接时直接读本目录源文件，明确预览/同步缺口。其他 Agent 按各自官方接入方式安装工具，不需要复制项目配置；设备登录与凭据不入库。
- 使用原生画布及现有设计系统，读取它的 README、tokens 及所需组件/规则；通过官方设计系统安装和同步功能更新画布副本。安装的副本随原型保存且不能作为设计系统的独立编辑入口。
- Git clone 获得设计源文件，不自动获得已有远程连接。已有远程作品时，由有权限的设备核对并关联原作品；不要因本地服务元数据已忽略就另建同名共享作品。编辑前处理 Git 和 Open Artifacts 同步差异，确认稿与实现一起提交。
- [Manrope 字体许可证](LICENSE-Manrope.txt)。日常截图、录屏与临时导出不放在设计源码目录；证据归档见[可视化验收](../docs/testing.md#可视化验收)。不保存真实凭据、生产数据或私人评论。

## 当前版（v0.11.12 + #41–46 已合入，源码基线 `1648e01`）

基线指 GitHub `main` 已合入的产品源码提交 `1648e01427cbb0842b13bcffaebf101982216d6f`，不是后续设计元数据校准提交或已发布版本号。

同一份原型只展示当前产品：**140 张画板，12 个模块页面**。早期示意稿、已被替代的工作负载列表与详情实现、旧实时备份示意状态以及独立卷管理仅保留在 Git 历史；不再列入当前画布。

- **工作负载与部署**：[列表](stackpier-workload-and-backup-prototype/project/Main.dc.html) → [Compose 概览](stackpier-workload-and-backup-prototype/project/WorkloadOverview.dc.html)。详情和四种类型、离线状态、服务与容器、部署记录、日志与备份等页面以 v0.11.12 实际 React 组件渲染后的页面为基准；通过画板链接演示菜单与各状态。保留真实部署预览、编辑、备份及卸载确认，旧背景全部替换为新版详情。两种卸载保留 Docker 卷，完全卸载仍可删除没有挂载或其他引用保护的普通实例目录数据。
- **服务器与监控**：[服务器详情](stackpier-workload-and-backup-prototype/project/ServerDetail.dc.html) → [文件管理根目录](stackpier-workload-and-backup-prototype/project/ServerFiles.dc.html) → [实例目录](stackpier-workload-and-backup-prototype/project/InstanceFiles.dc.html) → [文件编辑](stackpier-workload-and-backup-prototype/project/FileEdit.dc.html)。仅模拟示例资源，编辑保存不执行真实 SFTP。文件管理与服务器详情同一模块，不另建历史 Issue 页面。
- **备份管理与恢复**：采用已确认的备份交互重设计；[计划列表](stackpier-workload-and-backup-prototype/project/BackupPlans.dc.html)直接启停，详情编辑或手动执行；[执行批次](stackpier-workload-and-backup-prototype/project/BackupBatchRunning.dc.html)按真实阶段展示进度；[恢复点](stackpier-workload-and-backup-prototype/project/BackupRecords.dc.html)分别展示主盘与独立盘。[模板备份脚本](stackpier-workload-and-backup-prototype/project/ProjectBackup.dc.html)以存在 backup.sh 为支持条件，管理端复用服务器 root SSH 连接；[下载](stackpier-workload-and-backup-prototype/project/BackupDownload.dc.html)由浏览器管理进度。实例备份确认后进入当前批次状态，不再跳回早期实时备份示意稿。
- **系统设置**：[分类编辑、跨组草稿与确认](stackpier-workload-and-backup-prototype/project/Settings.dc.html) 为唯一当前入口；支持示例错误定位、添加目的地与 Webhook、密钥对话框预览。旧版纵向全量表单与独立添加状态已退役，[窄屏设置](stackpier-workload-and-backup-prototype/project/MobileSettingsFlow.dc.html) 使用同版交互。
- **窄屏与主题**：保留 390 px、深色的当前布局；[窄屏列表](stackpier-workload-and-backup-prototype/project/MobileWorkloadsActual.dc.html)、[展开版本对照](stackpier-workload-and-backup-prototype/project/MobileWorkloadComparison.dc.html)、[窄屏详情](stackpier-workload-and-backup-prototype/project/MobileWorkloadOverview.dc.html) 与桌面同版。其余模块保留当前的运行总览、项目模板、证书、DNS、任务、系统设置、系统更新及登录示例。

布局快照 `project/webui-layout.css` 中工作负载样式取自当前 `web/src/instance-workloads.css`，不保留已退出 M3/M5 的样式模块。原型面向交互沟通，仅使用合成资源和示例历史；未模拟的操作标注不可执行。不同状态不是不同版本。真实业务合同和实际行为以项目规范与生产源码为准。

后续修改页面时**原位替换已过期画板**并更新跳转，不能在另一画布页面叠加新版而保留旧页面作为当前入口。旧设计通过 Git 历史追溯。静态结构检查：在仓库根执行 `python3 -m unittest discover -s web/test -p test_design_canvas.py`；此外使用官方 Open Artifacts 原生校验及实际预览核对变更，区分静态检查、预览与真实业务验收。

### 关键流程补齐（#45）

- [整机删除](stackpier-workload-and-backup-prototype/project/ServerDelete.dc.html)：预检、阻断、确认、进度与核实。
- [脚本恢复状态](stackpier-workload-and-backup-prototype/project/RestoreScriptStatus.dc.html) 与 [安全解压状态](stackpier-workload-and-backup-prototype/project/RestoreExtractStatus.dc.html)：新实例草稿、四步恢复、失败/核实及业务验证。
- [整组下载](stackpier-workload-and-backup-prototype/project/BackupGroupDownload.dc.html)、[业务文件下载](stackpier-workload-and-backup-prototype/project/BackupFilesDownload.dc.html)、[历史版本异常](stackpier-workload-and-backup-prototype/project/ProjectBackupUnavailable.dc.html)：浏览器下载交接、脚本状态读取失败与异常隔离；仅合成示例，不请求真实服务。
