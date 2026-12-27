# StackPier Web Design System

管理后台的实际 Web 设计系统，基线为本地 main @ 91b8d4f。以 StackPier 原始 CSS、UI 组件及设计规范为唯一实现依据，延续 Supabase 风格的简洁、紧凑、语义化设计。

## 设计原则
- 使用原有的浅色、深色语义令牌，正文 14px、页标题 21px、子标题 16px。
- 层级清晰：分隔线、间距和语义状态优先，避免层层卡片和装饰性阴影。
- 列表支持窄屏适配、状态过滤、版本对比；危险操作需明确目标、影响范围、预览与确认。
- 实时进度只有总量已知才显示比例；未知总量显示已处理数量与时间，不制造百分比或 ETA。
- 设计只使用合成数据；不含真实主机、密钥或生产数据。

## 来源及更新
Git 中 docs/design-system.md、web/src/styles.css、web/src/ui.tsx 仍是权威来源。此系统是可编辑、可同步的设计资产，不替代源码合同。源码变更后再有意识地更新设计系统及原型副本，不回写未经批准的设计修改。

预览为按实际组件结构及 CSS 编写的静态示例，不包含生产 React 运行时及业务行为，也未构建 StackPier。视觉规则见“Web 设计规则”；原型协作流程见仓库 docs/design-system.md §8。CSS 的响应式 clamp() 保留在 bundle.css，令牌中只列出精确上下限。字体使用实际 Manrope Latin 变量字体，其他字符由原源码字体栈回退。

加载 tokens.css 和 components/bundle.css。

<!-- open-artifacts:usage (generated, do not edit) -->
## Consuming this system (generated — do not edit)

Load the compiled tokens; every token is a CSS custom property and every text style a class:

```html
<link rel="stylesheet" href="tokens.css">
```

Themes: `light`, `dark`. The first applies by default; set `data-theme="<id>"` on any element to switch its subtree.

For example `var(--canvas)`, `var(--sidebar-width)`, `var(--radius)`.

Text styles are classes: `<h1 class="h1">`.

- Manrope Variable (200 800, normal): `fonts/manrope-latin-wght-normal.woff2`.

## Index (generated — do not edit)

- `api/tokens.md` — Tokens
- `api/assets.md` — Assets
- `api/assets/Logos.md` — Logos
- `api/assets/Illustrations.md` — Illustrations
- Guidelines (the rest of this brand book, a file each): `Web-设计规则.md`
- `api/components/Badge.md` — Badge
- `api/components/Buttons.md` — Buttons
- `api/components/Empty.md` — Empty
- `api/components/ErrorNotice.md` — ErrorNotice
- `api/components/FilterToggle.md` — FilterToggle
- `api/components/Icon.md` — Icon
- `api/components/Progress.md` — Progress
- `api/components/SearchField.md` — SearchField
- `api/components/Table.md` — Table
- `api/components/TimerShutdown.md` — TimerShutdown
- `api/README.md` — StackPier Web Design System — agent reference
<!-- /open-artifacts:usage -->
