# Navigation

This component has no runtime bundle. Use its documented guidelines to implement it.

## Notes


区别三种导航语义，而非为相似外观统一 ARIA：路由链接用 nav + aria-current；工作负载内容切换用 role=tablist/tab/tabpanel + roving tab index，支持 ←/→、Home/End；设置分类用按钮 aria-pressed 并保留未保存标记，Tab 自然访问。

来源 web/src/backups.tsx、instance-workloads.tsx、system-settings.tsx；视觉样例摘自对应 CSS。窄屏允许横向滚动或换行，焦点必须可见，不用颜色单独表达选中。以下切换仅演示本地样式。

Preview: `components/Navigation/preview.html`.
