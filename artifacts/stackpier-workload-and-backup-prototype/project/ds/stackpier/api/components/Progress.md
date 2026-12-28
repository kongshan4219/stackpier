# Progress

This component has no runtime bundle. Use its documented guidelines to implement it.

## Notes


真实业务阶段与进度分开。总量未知时不展示百分比、ETA；过时观察不展示实时速度。

静态示例；依据 web/src/ui.tsx 与 web/src/styles.css，不连接业务 API。

过时观测保留最后观测时间和已知量，不补造速度及 ETA；最终成功/失败由任务状态 Badge、持久结果与任务记录表示。

Preview: `components/Progress/preview.html`.
