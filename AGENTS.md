# AGENTS.md

StackPier 的项目级开发规范入口。按任务查阅以下文档，子目录内的 `README.md` 与 `AGENTS.md` 补充局部说明与约束。

## 阅读与语言

- 默认跟随用户输入的语言回复；代码标识符、命令与已有术语保持原样。
- 接到任务时，按下表查阅项目规范；按任务匹配技能与本项目映射时查阅[技能与映射说明](.agents/rules.md)。
- 开工时由 Agent 按[开工与阅读](docs/development-workflow.md#开工与阅读)判断任务涉及前端、后端、跨端或构建发布，再选择相应的阅读入口和验收方式。
- 为代码标识、枚举或错误码命名时，见[实现变更](docs/development-workflow.md#实现变更)中的术语与语言约定。

## 按需阅读

| 何时 | 读什么 |
| --- | --- |
| 了解项目定位、当前范围、技术栈或文档索引 | [根 README](README.md)、[文档目录](docs/README.md) |
| 确定功能范围、架构或技术栈 | [需求与决策](docs/development-workflow.md#需求与决策) |
| 修改 `web/` 控制台或联调 HTTP API | [Web 开发规范](web/AGENTS.md)、[前端对接说明](.agents/frontend-integration.md) |
| 修改接口、协议、持久化格式或依赖 | [实现变更](docs/development-workflow.md#实现变更) |
| 新增或调整开发规范、子目录 `README.md` / `AGENTS.md` 或过程稿边界 | [规范维护](docs/documentation.md) |
| 修复缺陷或设计后端验收用例 | [验证与交付](docs/development-workflow.md#验证与交付) |

## 通用约束

- 实现与规范不符，或拟改变公开行为、兼容性或验收标准时，按[需求与决策](docs/development-workflow.md#需求与决策)判断是否需要确认。
- 编辑工作区、运行测试实例或操作真实资源前，按[工作区与版本管理](docs/workspace.md)检查现有改动、数据隔离和授权范围。

## 强制完成门

凡是修改文件的任务，都必须在最终回复前创建本地 git commit；受阻时如实报告原因和未提交范围。

- 开始编辑前记录分支、基准 HEAD 与 `git status`，检查相关 worktree 与活动资源；已有及并发改动视为用户所有。尚无提交时先按[首次提交](docs/workspace.md#首次提交)建立基线。
- 提交前审阅最终 diff，按风险完成[适用验证](docs/development-workflow.md#验证与交付)；只暂存本任务文件或改动块，`git add` 后复核 `git diff --cached`。
- 新任务默认在当前仓库新建独立 `<类型>/<简短描述>` 分支，分支与提交类型见[分支与提交类型](docs/workspace.md#分支与提交类型)，续作沿用；提交用 `type(scope): summary`，稳定 scope、默认中文、无署名行；交付报告 commit hash、实际检查和未测项。
- 完成任务只创建本地 commit，不自动 push（包括 force push）；推送必须由用户针对当前任务明确要求，之前任务的授权不得沿用。合并与部署分别按当前任务授权执行。
- 合并前将本任务提交整理为一条或少量有意义的提交；除此或用户明确要求外，不 amend 或改写历史。只读或无文件改动的任务不创建空提交。
- 普通任务分支获准合并后，核实完整合入并清理本地分支；squash 合入按[分支收尾](docs/workspace.md#本地分支收尾)核验，不自动删除远端分支。
- 默认直接在当前仓库切任务分支，不另建 git worktree；仅在用户明确要求或需并发隔离时使用，完成后按[任务收尾](docs/workspace.md#任务收尾)合并后删除，或提交并打归档 tag 后删除本任务 worktree 与本地分支。待用户裁决、待约定验收、有冲突或仍被使用时保留，并报告路径与原因。
