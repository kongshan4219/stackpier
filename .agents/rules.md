# 技能索引与 StackPier 项目映射

`.agents/skills/` 中存放**项目无关的通用工程技能**；StackPier 的开发约束、目录归宿与验收门禁以 [AGENTS.md](../AGENTS.md) 及其引用的 `docs/` 规范为准。任务匹配以下技能时，读取对应的 `.agents/skills/<skill-name>/SKILL.md`。

## 通用自维护技能

参考来源见各 `SKILL.md` frontmatter，不纳入 `skills-lock.json`：

| 技能 | 适用场景 |
| --- | --- |
| **domain-modeling** | 澄清业务术语、消除歧义、用边界场景压测概念关系，以及维护术语表或架构决策（仅在歧义影响行为或契约时触发） |
| **implement** | 实现新功能或功能改造；按风险分级叠加最少必要保障，遵循实现经济性与深模块原则 |
| **debug-fix** | 诊断或修复 bug、报错、性能回退或行为异常；严格区分只读诊断与获授权修复 |
| **refactor** | 行为等价的结构调整、模块拆分与内部性能优化；严禁夹带新需求或行为变更 |
| **tdd** | 测试驱动开发（红-绿-重构）与高质量隔离测试编写 |
| **code-review** | 只读叶子双轴审查（`diff` / `design` / `contract` / `audit`），以及处理审查反馈时的核实纪律 |

## 外部锁定技能

来源与版本见 [skills-lock.json](../skills-lock.json)：

| 技能 | 适用场景 |
| --- | --- |
| **grilling** | 通过设计树分轮追问对计划、决定或想法做压力测试 |
| **grill-with-docs** | 手动组合入口，串联 `grilling` 与 `domain-modeling` 打磨设计并同步沉淀文档 |

## StackPier 项目映射

通用技能不硬编码特定仓库路径；在 StackPier 中执行时，按以下规则映射到本项目唯一事实来源：

| 通用技能中的概念 | StackPier 本项目归宿 / 依据 |
| --- | --- |
| 术语表 | [docs/glossary.md](../docs/glossary.md) |
| 架构决策（ADR） | [docs/architecture/architecture-design.md](../docs/architecture/architecture-design.md#9-关键架构决定)（沿用 `D*` 编号） |
| 设计过程稿 / 实现计划 | `docs/drafts/designs/` 与 `docs/drafts/plans/`（落地同步后清理，见[规范维护](../docs/documentation.md#文档分层与过程稿)） |
| 高风险边界、契约同步与验证证据 | [docs/development-workflow.md](../docs/development-workflow.md)（HTTP 契约同步另见 [frontend-integration.md](frontend-integration.md)） |
| 分支、工作区、本地提交与推送门禁 | [AGENTS.md](../AGENTS.md#强制完成门) 与 [docs/workspace.md](../docs/workspace.md) |
