# StackPier 文档目录

本目录集中维护 StackPier 的工程规范、已确认需求、架构与模块设计。按任务定位并选读相关章节，不要通读全目录。

## 按任务阅读路线

| 本次任务 | 先读什么 |
| --- | --- |
| 了解项目定位、当前范围与技术栈 | [根 README](../README.md) |
| 明确需求、变更范围、接口调整或验收方式 | [开发流程](development-workflow.md) |
| 处理分支、提交类型、首次提交、worktree 与收尾 | [工作区与版本管理](workspace.md) |
| 维护规范、子目录 `README.md` / `AGENTS.md` 或过程稿边界 | [规范维护](documentation.md) |
| 设计或实现具体业务模块 | 下方「业务与架构主题」对应文档 → 目标目录 `README.md` / `AGENTS.md` 与相邻测试 |

## 工程规范

| 文档 | 内容 |
| --- | --- |
| [开发流程](development-workflow.md) | 需求与决策、开工与阅读、实现变更、验证与交付。 |
| [工作区与版本管理](workspace.md) | 资源隔离、分支与提交类型、首次提交、本地分支与 worktree 收尾。 |
| [规范维护](documentation.md) | 事实归属、正式主题文档与过程稿分层、根与子目录规范维护规则。 |

## 业务与架构主题

具体业务模块（如服务器管理、部署、网络、巡检等）与整体架构随设计确认后逐个落盘并登记于此。历史仓库 `stackpier-legacy` 仅作参考，不自动视为本仓库已确认规范。

## 过程稿（`docs/superpowers/`）

`docs/superpowers/specs/` 与 `docs/superpowers/plans/` 用于保存技能流程产出的单次任务设计稿与实现计划。它们属于过程记录，不替代正式主题文档；实现落地后，长期生效的接口、行为与决策须同步回 `docs/` 正式主题文档（见[规范维护](documentation.md#文档分层与过程稿)）。
