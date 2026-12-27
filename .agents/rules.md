# 技能选择与 StackPier 项目映射

按任务主要意图选读 `.agents/skills/<name>/SKILL.md`，有明确需要时再叠加辅助技能。简单查询、文案调整和纯文档维护无需强制选择主技能。通用方法由技能提供，项目约束见[开发规范](../AGENTS.md)。工具和技能不扩大用户授权。

## 技能选择

| 主要任务 | 技能 |
| --- | --- |
| 新功能或功能改造 | [implement](skills/implement/SKILL.md) |
| 诊断或修复异常 | [debug-fix](skills/debug-fix/SKILL.md)，区分只读诊断与修复 |
| 行为等价的结构或性能调整 | [refactor](skills/refactor/SKILL.md) |
| 审查差异、设计、契约或指定范围 | [code-review](skills/code-review/SKILL.md) |

- 编写测试或为新增功能、缺陷修复建立回归保护时用 [tdd](skills/tdd/SKILL.md)。术语歧义影响行为、状态或契约时用 [domain-modeling](skills/domain-modeling/SKILL.md)。
- 用户明确要求深入追问时用 [grilling](skills/grilling/SKILL.md)。[grill-with-docs](skills/grill-with-docs/SKILL.md) 仅手动调用，组合追问与领域建模。两者由 [skills-lock.json](../skills-lock.json) 锁定，其余六项由仓库自维护。

## StackPier 项目映射

| 通用概念 | 归属 |
| --- | --- |
| 术语、架构决策 | [术语表](../docs/glossary.md)、[架构 §9](../docs/architecture/architecture-design.md#9-关键架构决定)（沿用 `D*` 编号） |
| 设计过程稿、实施计划 | [规范维护](../docs/documentation.md#文档分层与过程稿) |
| 风险、合同与验证 | [开发流程](../docs/development-workflow.md)、[测试指南](../docs/testing.md) |
| 控制台设计、实现与联调 | [Web 规范](../web/AGENTS.md)、[Open Artifacts 设计探索](../docs/design-system.md#8-open-artifacts-设计探索) |
| 分支、提交与推送 | [强制完成门](../AGENTS.md#强制完成门)、[工作区与版本管理](../docs/workspace.md) |
