# Field

This component has no runtime bundle. Use its documented guidelines to implement it.

## Notes


复用 .field、原生 input/select/textarea、明确 label 与 aria-describedby，校验失败同步 aria-invalid 和错误文本；真实样式来源 web/src/styles.css 与 system-settings.css。

默认、禁用、读取中、错误与空值只用文字和交互状态区别，禁止仅凭颜色。高优先级错误留在字段下方。窄屏单列，长路径可断行，输入不挤压正文。Tab 可到达当前控件，focus-visible 清晰标示；不要用占位文字替代标签。

Preview: `components/Field/preview.html`.
