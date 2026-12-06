# 外部导入技能

来源与版本见 `skills-lock.json`。

- **code-review**: 从固定基点（commit、分支、tag 或 merge-base）审查改动，并行核对是否符合仓库规范与原始需求。
- **domain-modeling**: 梳理项目领域模型；讨论代码术语、编写 GLOSSARY.md 或记录 ADR 时使用。
- **grill-with-docs**: 通过连续追问打磨计划或设计，同时产出 ADR 与术语表。
- **grilling**: 连续追问用户的计划、决定或想法；用户要求压力测试或使用 grill 类触发词时使用。
- **open-code-review**: 使用 OCR 原生审查流程与独立配置的模型审查工作区改动、PR、提交或分支差异。

任务匹配以上技能时，读取对应的 `.agents/skills/<skill-name>/SKILL.md`。项目的开发与验收要求以 [AGENTS.md](../AGENTS.md) 及其引用的规范为准。
