# StackPier Web Design System

StackPier 控制台原生设计系统。详细视觉与交互规则、颜色、主题、排版、组件使用与资源统一在此作品维护。

## 使用入口

- **[Web 设计规则](Web-设计规则.md)** 是唯一正式视觉规则；布局、信息密度、状态表达、表单、反馈、无障碍与界面检查均见该文件。以下令牌、组件与资源由设计系统提供，不再另写一份详细规范。
- 设计流程和真实浏览器验收见仓库 `docs/design-system.md`、`docs/testing.md`；实际组件和样式实现见 `web/src/ui.tsx`、`web/src/styles.css`。产品/API 合同与业务行为不由原型替代。
- 设计系统编辑只修改源文件，使用官方生成及同步方式更新已安装的原型副本。预览为静态组件示例，不含产品 React 运行时；设计稿使用合成数据。CSS 响应式 clamp() 保留在 bundle.css，Manrope Latin 字体及中文回退与实际实现匹配。
- 加载 tokens.css 和 components/bundle.css。

- 维护基线见 tokens.json 的 meta.ref。更改产品基础 CSS 或 Toast 时同步对应 token，并以 web/src/styles.css（资源路径调整）与 web/src/notifications.css 为基础重新生成 components/bundle.css；运行官方 generate、ds-sync、check。新增组件卡与生成的 API 卡需显式复制到原型安装副本（官方 ds-sync 只更新已有文件）。Linux 可执行 `python3 -m unittest discover -s web/test -p test_design_system.py` 检查颜色对比度、共享 CSS 与安装副本；该静态检查不能替代真实浏览器。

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
- `api/components/DialogSheet.md` — DialogSheet
- `api/components/Empty.md` — Empty
- `api/components/ErrorNotice.md` — ErrorNotice
- `api/components/Field.md` — Field
- `api/components/FilterToggle.md` — FilterToggle
- `api/components/Icon.md` — Icon
- `api/components/Navigation.md` — Navigation
- `api/components/Progress.md` — Progress
- `api/components/SearchField.md` — SearchField
- `api/components/Table.md` — Table
- `api/components/TimerShutdown.md` — TimerShutdown
- `api/components/Toast.md` — Toast
- `api/README.md` — StackPier Web Design System — agent reference
<!-- /open-artifacts:usage -->
