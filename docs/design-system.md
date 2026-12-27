# StackPier Web 设计规范

StackPier 控制台采用 [Supabase Design System](https://supabase.com/design-system) 作为视觉与交互设计基准。本文规定这些设计原则在 StackPier 中的用法，适用于新增和调整的页面、组件与主题。

## 目录

1. [适用范围](#1-适用范围)
2. [页面布局与信息密度](#2-页面布局与信息密度)
3. [颜色与排版](#3-颜色与排版)
4. [列表与监控](#4-列表与监控)
5. [表单与弹层](#5-表单与弹层)
6. [操作反馈与无障碍](#6-操作反馈与无障碍)
7. [界面检查](#7-界面检查)
8. [Open Artifacts 设计探索](#8-open-artifacts-设计探索)

## 1. 适用范围

- 界面设计先按本文选择布局、状态和交互。未覆盖的场景参考 Supabase 的 [UI 模式](https://supabase.com/design-system/docs/ui-patterns/introduction)与组件示例。
- 实现优先复用 StackPier 的 [CSS 变量和基础样式](../web/src/styles.css)与[共享组件](../web/src/ui.tsx)。上游的组件名用于说明设计模式，采用本规范无需引入 Supabase 服务、组件库或新的样式框架。
- 功能边界、操作条件和确认步骤以[产品设计 §4](product/product-design.md#4-功能范围与用户可见行为)与 [API 协议规范 §4](spec/api-protocol-spec.md#4-端点与-dto-合同)为准。界面文案沿用[术语表](glossary.md)。

## 2. 页面布局与信息密度

按 [Supabase 布局指南](https://supabase.com/design-system/docs/ui-patterns/layout)组织导航、页头与内容区。让用户进入页面就能识别当前位置、正在管理的对象和下一步操作。

- 侧栏标出当前模块。页头显示页面名称，详情页提供返回上级的入口。全局搜索与主题切换留在顶栏。
- 同一操作区突出一个主动作。以「工作负载」为例，「新建工作负载」放在列表标题旁，搜索与筛选紧邻列表，点击实例名称进入详情处理该实例。
- 页面两侧共用 `--inset`，同级区块间距用 `--gutter`。相关信息放在同一面板内，用标题、留白或细分隔线分组，避免逐字段套卡片。阴影主要用于浮层。
- 窄屏时先让工具栏换行、表单改单列。长名称与路径允许换行或提供查看全文的入口。宽表格、日志和命令在各自区域内横向滚动，页面宽度保持在视口内。

## 3. 颜色与排版

参照 [Supabase 配色](https://supabase.com/design-system/docs/color-usage)、[主题](https://supabase.com/design-system/docs/theming)与[排版](https://supabase.com/design-system/docs/typography)。StackPier 使用中性色区分层级，保留青绿色主操作和品牌标识。浅色与深色主题共用语义变量，新增颜色同时定义两套取值。

| 用途 | StackPier 样式 | 使用方式 |
| --- | --- | --- |
| 页面与表面 | `--canvas`、`--surface`、`--soft` | 分别用于页面底色、内容面板和局部弱底色 |
| 边界与悬停 | `--border`、`--control`、`--surface-hover` | 区分内容分隔线、控件轮廓和可交互行 |
| 文字 | `--ink`、`--muted` | 名称、数值和正文用主要文字色，次要说明降低对比度并保持可读 |
| 操作与焦点 | `--accent`、`--accent-hover`、`--accent-text`、`--accent-soft` | 分别用于主按钮、悬停、链接与焦点环、选中背景 |
| 状态 | `Badge` 和对应的色调 | 运行中用绿，部署中用蓝，排队中用琥珀色，失败用红，已停止用中性色。始终配文字 |

复用全局字体和中文回退字体。桌面页标题、区块标题、正文分别沿用 `h1`、`h2`、正文样式，当前为 21、16、14 px。控件沿用 `.button`、`.field` 的字号、圆角与高度。连续变化的数值使用等宽数字，命令和路径使用等宽字体。

## 4. 列表与监控

- [表格](https://supabase.com/design-system/docs/ui-patterns/tables)优先展示对象名称、关键状态和高频操作。次要标识放在名称下方。数值按列对齐，列标题或数值旁注明单位。只为可操作的列提供排序或筛选入口。
- [图表](https://supabase.com/design-system/docs/ui-patterns/charts)标明对象、时间范围、单位和采样时间。缺失采样显示断点或「暂无数据」，保留真实零值。参考[资源趋势](../web/src/usage-chart.tsx)，让鼠标、触摸和键盘都能读取采样值。
- [空状态](https://supabase.com/design-system/docs/ui-patterns/empty-states)用 `Empty` 说明原因和下一步。首次进入空列表时引导创建，筛选无结果时引导清除筛选。加载中显示进度，读取失败用 `ErrorNotice` 说明原因，避免误报资源为空。

- **分阶段进度**：采用原生 `progress` 与共享语义变量；数值附单位、阶段文字和最后观测时间。未知总量使用不确定进度，零总量显示零值而不计算百分比。业务终态由 Badge 和实际回执单独表达；历史、失败或陈旧观测不继续动画或展示 ETA。

## 5. 表单与弹层

按 [Supabase 弹层指南](https://supabase.com/design-system/docs/ui-patterns/modality)选择容器，按[表单指南](https://supabase.com/design-system/docs/ui-patterns/forms)组织字段。

| 场景 | 首选容器 | 布局 |
| --- | --- | --- |
| 单项确认、少量输入 | 居中对话框（[Dialog](../web/src/projects.tsx)） | 标题点明动作，正文说明对象与影响，确认按钮写明动作 |
| 新设计的长表单、需要对照列表的详情 | 右侧抽屉（Sheet） | 保留来源页面的上下文，固定标题和操作区，正文独立滚动 |
| 需要持续查看、跨区比较或多步操作 | 独立页面 | 分区展示内容，提供清晰的返回路径 |

- 标签始终可见，占位文字只给示例。相关短字段可并排，命令、路径和长说明横跨整行。错误贴近对应字段，指出修正方法，保留其他输入。
- **工作负载新建与编辑保留居中对话框**。标题与关闭按钮固定在顶部，取消与保存按钮固定在底部，仅中间表单随内容滚动。首尾与字段共用左右对齐线，最后一项、提示和错误可完整查看。见[工作负载编辑器](../web/src/instance-editor.tsx)与[弹窗样式](../web/src/instance-workloads.css)。
- 滚动条沿用[原生滚动与显隐逻辑](../web/src/scrollbars.ts)。静止时隐藏滑块，滚动时只显示当前区域的滑块，停止后淡出。保留拖动和键盘滚动能力。预留滚动条空间时两侧等距，显隐过程中内容不跳动。

## 6. 操作反馈与无障碍

- 按钮写明提交的动作。新建工作负载用「保存草稿」，编辑时用「保存配置」。有尚未部署的变更时提示「配置待部署」。异步部署受理后显示任务进度，收到成功回执后再显示「部署成功」。提交期间阻止重复提交，失败时保留可核对的对象和原因。
- 对卸载、删除等高风险操作，确认前展示目标、影响范围、保留项和阻止原因。危险按钮与普通操作分开，写明「删除项目模板」等具体动作，沿用相应流程的预览与确认要求。
- 按 [Supabase 无障碍指南](https://supabase.com/design-system/docs/accessibility)优先使用原生按钮、链接、标签与表单控件。纯图标按钮提供可访问名称，键盘焦点清晰可见。快捷键保留可点击入口，键位见 [Web README 的访问控制台](../web/README.md#访问控制台)。
- 模态弹层打开时将焦点移入并限制在内部，可取消时支持 Esc，关闭后将焦点交还触发控件。遵循系统的减少动态效果与强制颜色设置，避免动画或颜色成为唯一反馈。

## 7. 界面检查

按改动范围在浏览器中复核以下项目。构建和测试方式见 [Web 开发规范](../web/AGENTS.md)与[可视化验收](testing.md#可视化验收)。

- **布局**　检查桌面、窄屏和浏览器放大后的长中文名称、长路径与按钮换行，确认页面无意外横向滚动。
- **主题**　切换浅色和深色，检查正文、次要说明、边界、选中、悬停、焦点、禁用与错误提示。
- **滚动**　用足以溢出的内容滚到末尾再返回，核对标题与操作区位置、两侧留白、滚动条显隐和最后一个字段的可见性。
- **操作**　用键盘完成打开、填写、纠错、取消和返回。检查加载、空数据、失败和成功状态，确认界面与任务实际结果一致。

## 8. Open Artifacts 设计探索

已有明确方案的局部改动直接复用现有组件。用户要求先看设计，或页面层级、复杂表单、确认流程有多种合理选择时，使用 Open Artifacts 对比方案。只读分析保持设计文件不变。

1. **核对范围**　先看相关页面、组件与业务约束。按需读取项目 `artifacts/` 内现有设计系统与原型。未安装或未连接 Open Artifacts 时说明缺口，可先用文字梳理方案；未读取用户指定的设计稿不得声称已对照。
2. **绘制方案**　在获准的范围内新建探索画板，保留已确认稿。使用合成数据、可编辑文本和布局，复用已有设计系统。对比方案使用相同视口和数据，突出需要选择的差异，例如长路径、失败状态或危险操作的影响范围。
3. **检查与交付**　用 Open Artifacts 检查设计并提供作品、画板定位和预览，说明差异与建议。仅获设计授权时交付到此为止。存在未决选项时由用户选择，业务合同变化按[开发流程](development-workflow.md#需求与决策)处理。
4. **实现与复核**　获准实现后，以选定画板为本次视觉目标，沿用本文的通用规则和源码中的组件行为。按[可视化验收](testing.md#可视化验收)对照浏览器实测，说明响应式布局等必要差异。

### 设计资产与版本管理

- 项目级 `.agents/open-artifacts/settings.json` 统一采用官方 workspace 存放方式，设计资产保存在根目录 `artifacts/`。现有[设计系统](../artifacts/stackpier-web-design-system/project/design-system.json)和[交互原型](../artifacts/stackpier-workload-and-backup-prototype/project/canvas.json)的源文件随代码一同纳入 Git；原型内安装的设计系统副本及所需字体、资源也随原型提交。Manrope 字体许可证见 [LICENSE-Manrope.txt](../artifacts/LICENSE-Manrope.txt)。
- 按 [Open Artifacts 官方设置](https://github.com/openartifactsai/open-artifacts/blob/v0.38.0/docs/settings.md#choosing)跟踪设计源文件；本地服务元数据、版本快照、Agent 请求通道、分享凭据、日志与临时导出不提交，保留在本地。设计稿不得包含真实密钥、私有生产数据或敏感评论。
- Git 记录已确认设计与代码的版本，Open Artifacts 负责本地编辑和远程预览、协作。远程共享作品与 Git 提交是独立机制；编辑前核对当前版本，完成后检查差异，存在同步冲突先解决，不重建已存在的共享作品。
- 远程服务数据通过 StackPier 独立备份；备份与恢复遵循实际部署的模板及 [Open Artifacts 官方备份说明](https://github.com/openartifactsai/open-artifacts/blob/v0.38.0/docs/hosting-server.md#backup-and-restore)。同步不能代替备份，Git 不保存远程账号、权限及分享关系。
- 本文及产品/API 规范仍为正式规则，设计系统与原型是可编辑的视觉参考；不要求每次修改全量复刻页面。
