# DialogSheet

This component has no runtime bundle. Use its documented guidelines to implement it.

## Notes


原生 Dialog/Sheet 使用 showModal 与 close；真实布局见 web/src/styles.css，回焦见 web/src/ui.tsx useModal。

居中模态用于确认和工作负载编辑；侧栏用于面向上下文的查看或配置。固定标题/底部操作，中段滚动，窄屏不隐藏操作。Esc 或取消关闭可取消弹窗，浏览器恢复焦点；不可取消的阻断场景按业务合同处理。提交可阻止重复，失败留在相关区域，成功回执使用全局 Toast。以下为等效静态/交互样例，不发起业务请求。

Preview: `components/DialogSheet/preview.html`.
