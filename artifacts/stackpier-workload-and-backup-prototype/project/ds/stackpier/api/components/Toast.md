# Toast

This component has no runtime bundle. Use its documented guidelines to implement it.

## Notes


瞬时操作反馈浮于页面右上角，显示操作结果和后续入口，不占文档流空间。

静态设计系统样例（成功、受理、非阻断失败），交互行为见当前版原型及 Web 设计规则第 6 节；不连接业务 API。

最多三条可见；第四条及后续显示队列数量和轮转按钮。全组在短视口内滚动，长详情可单独滚动。受理与终态按任务 ID 去重，会话内切页继续观测，不自动重发。

警告（amber）可持久保留，例如任务结果未核实，不将未知状态冒充已失败或已成功。

Preview: `components/Toast/preview.html`.
