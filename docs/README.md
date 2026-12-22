# StackPier 文档目录

本目录集中维护 StackPier 的工程规范、产品需求、系统架构、技术规范与验收标准，是项目的唯一权威来源。每个正式主题一篇完整文档、文首带目录；按任务定位并选读相关章节，不要通读全目录。

## 按任务阅读路线

| 本次任务 | 先读什么 |
| --- | --- |
| 了解项目定位、当前范围与技术栈 | [根 README](../README.md) |
| 设计或调整控制台页面、组件、主题与交互 | [Web 设计规范](design-system.md)、[Web 开发规范](../web/AGENTS.md) |
| 开发 Web 控制台、联调 HTTP API 或复跑浏览器工作流 | [Web README](../web/README.md)（[访问控制台与快捷键](../web/README.md#访问控制台)）、[前端对接说明](../.agents/frontend-integration.md)、[前端测试说明](../web/test/README.md) |
| 浏览已实现功能、按方法或路径筛选 HTTP 接口 | [已实现功能清单（HTML，可在浏览器中打开）](implemented-features.html) |
| 按改动选择前端、后端、跨端或发布测试，查找命令和通过标准 | [StackPier 测试指南](testing.md) |
| 明确阶段门、需求变更或接口调整 | [开发流程](development-workflow.md) |
| 处理分支、提交类型、首次提交、worktree 与收尾 | [工作区与版本管理](workspace.md) |
| 维护规范、放置规则、ID 规则、子目录文档或过程稿边界 | [规范维护](documentation.md) |
| 查阅统一领域词汇与中英文命名 | [术语表](glossary.md) |
| 确认产品范围、场景、需求 ID 与里程碑 | [产品设计](product/product-design.md) |
| 查阅 M6 项目模板与工作负载部署 | [产品范围](product/product-design.md#47-m6-目录成品部署)、[架构方案](architecture/architecture-design.md#91-m6-部署方案)、[HTTP](spec/api-protocol-spec.md#47-m6-接口协议)、[存储](spec/data-model-spec.md#53-m6-项目与版本)、[运行时](spec/remote-runtime-spec.md#36-m6-目录成品运行时)、[验收](acceptance/acceptance-spec.md#44-m6-验收标准) |
| 查阅 M7 备份管理 | [定稿总览](product/product-design.md#49-m7-备份管理)、[架构 §9.3](architecture/architecture-design.md#93-m7-备份管理)、[HTTP §4.9](spec/api-protocol-spec.md#49-m7-备份管理接口)、[数据模型 §5.4](spec/data-model-spec.md#54-m7-业务备份)、[远端运行时 §3.7](spec/remote-runtime-spec.md#37-m7-备份与首次恢复)、[验收 §4.6](acceptance/acceptance-spec.md#46-m7-备份管理)、[实测记录](acceptance/m7-final-verification.md)、[现有服务与 svrctl 接替](acceptance/m7-svrctl-transition.md)。 |
| 查阅 M8 证书管理 | [产品 §4.10](product/product-design.md#410-m8-证书管理)、[架构 §9.4](architecture/architecture-design.md#94-m8-证书管理)、[HTTP §4.10](spec/api-protocol-spec.md#410-m8-证书管理接口)、[数据模型 §5.5](spec/data-model-spec.md#55-m8-证书与凭据)、[验收 §4.7](acceptance/acceptance-spec.md#47-m8-证书管理)、[实测记录](acceptance/m8-final-verification.md)。管理机发布到固定目录，各服务自行复制。 |
| 查阅 M9 服务器证书同步 | [产品 §4.11](product/product-design.md#411-m9-服务器证书同步)、[架构 §9.5](architecture/architecture-design.md#95-m9-服务器证书同步)、[HTTP §4.12](spec/api-protocol-spec.md#412-m9-服务器证书同步)、[数据 §5.6](spec/data-model-spec.md#56-m9-服务器证书同步)、[远端 §2.4](spec/remote-runtime-spec.md#24-m9-目标机证书目录)、[验收 §4.8](acceptance/acceptance-spec.md#48-m9-服务器证书同步)。 |
| 查阅 M10 Cloudflare DNS 管理 | [产品 §4.12](product/product-design.md#412-m10-cloudflare-dns-管理)、[架构 §9.6](architecture/architecture-design.md#96-m10-cloudflare-dns-管理)、[HTTP §4.13](spec/api-protocol-spec.md#413-m10-cloudflare-dns-管理接口)、[验收 §4.9](acceptance/acceptance-spec.md#49-m10-cloudflare-dns-管理)。复用 Cloudflare 凭据，直连无状态管理。 |
| 确认模块边界、状态所有权、执行/存储/并发机制与架构决定 | [系统架构设计](architecture/architecture-design.md) |
| 查阅 HTTP 端点与错误码 / 配置与 SQLite Schema / 远端落盘格式 | [API 协议规范](spec/api-protocol-spec.md)、[数据模型规范](spec/data-model-spec.md)、[远端运行时规范](spec/remote-runtime-spec.md) |
| 设计测试、核对发布门槛或执行里程碑验收 | [验收与测试规范](acceptance/acceptance-spec.md) |
| 核对 systemd 卸载时的缺失诊断、目标身份与重试结果 | [systemd 卸载目标身份实机复验](acceptance/systemd-remove-unit-verification.md) |
| 查阅里程碑的实际验收结果与未测范围 | [M4 本地复验](acceptance/m4-local-verification.md)、[M4 首轮实机验收](acceptance/m4-linux-verification.md)、[M4 Linux 复验](acceptance/m4-linux-reverification.md)、[M4 合并后定向复验](acceptance/m4-final-verification.md)、[M4 合入主分支前复验](acceptance/m4-merge-verification.md)、[M5 Linux 实机验收](acceptance/m5-linux-verification.md)、[M6 第五阶段验证](acceptance/m6-lifecycle-verification.md)、[M6 第七批中断、时限与隔离复验](acceptance/m6-recovery-verification.md)、[M6 第八批表单、并发与权限复验](acceptance/m6-concurrency-verification.md)、[M6 部署与卸载中断复验](acceptance/m6-retry-verification.md)、[M6 正式验收与逐项放行](acceptance/m6-final-verification.md)、[M7 备份管理验收](acceptance/m7-final-verification.md)、[M8 证书管理验收](acceptance/m8-final-verification.md)、[M9 服务器证书同步本地复验](acceptance/m9-local-verification.md)、[M9 双机复验](acceptance/m9-linux-verification.md) |

## 工程规范

| 文档 | 内容 |
| --- | --- |
| [开发流程](development-workflow.md) | 阶段门、需求与决策、开工与阅读、实现变更、验证与交付。 |
| [Web 设计规范](design-system.md) | 以 Supabase Design System 为基准的控制台布局、视觉样式、交互与界面检查。 |
| [工作区与版本管理](workspace.md) | 资源隔离、分支与提交类型、首次提交、本地分支与 worktree 收尾。 |
| [规范维护](documentation.md) | 事实归属、放置规则、ID 规则、正式文档与过程稿分层、子目录规范维护规则。 |

## 正式主题文档（唯一权威来源）

| 文档 | 归属层 | 内容 |
| --- | --- | --- |
| [术语表](glossary.md) | 术语 | 核心领域概念、状态/版本术语、远端边界词汇与中英文唯一用词表。 |
| [产品设计](product/product-design.md) | 产品 | 定位与不可退回约束、目标/非目标/反目标、工作流 `WF-01`–`WF-06`、需求清单与后端里程碑。 |
| [系统架构设计](architecture/architecture-design.md) | 架构 | 模块边界与状态所有权、进程生命周期、远端执行与隔离、存储、任务调度、安全边界、代码组织、架构决定 `D01`–`D29`。 |
| [API 协议规范](spec/api-protocol-spec.md) | 规范 | HTTP `/api/v1` 协议、Bearer Token 鉴权、统一响应/错误封包、错误码表与全部端点 DTO。 |
| [数据模型规范](spec/data-model-spec.md) | 规范 | JSON 配置文件、SQLite 参数与迁移、数据表 Schema、状态枚举与流转、本地成品、备份与证书存储布局。 |
| [远端运行时规范](spec/remote-runtime-spec.md) | 规范 | 目标机前提与能力探测输出、受管命名空间与路径约束、四类 Workload 落盘与控制合同、服务器证书同步、主机探针采样口径。 |
| [验收与测试规范](acceptance/acceptance-spec.md) | 验收 | 测试分层与隔离策略、里程碑发布门槛、P0、M6–M10 验收矩阵 `AT-*`/`AR-*`/`SEC-*`。 |

## 文档约定

### 规范用语

- **必须 / 不得**：硬约束，违反即视为缺陷。
- **应 / 不应**：默认做法，偏离需说明理由并获确认。
- **可**：允许的实现选择。
- **〔待确认〕**：尚未经用户逐项拍板的默认假设，集中登记于所属文档末尾的「待评审事项」一章。

### 范围标记

| 标记 | 含义 |
| --- | --- |
| `P0` | 一期后端独立验收闭环必须具备 |
| `P1` | 后续扩展能力（一期仅预留边界，不实现） |
| `G` | 全阶段约束，对任意已实现里程碑始终生效，不可豁免 |

### ID 体系

完整编号规则见[规范维护](documentation.md#id-规则)。

| 前缀 | 含义 | 定义位置 |
| --- | --- | --- |
| `WF-01`–`WF-06` | 核心端到端工作流 | [产品设计 §3](product/product-design.md#3-核心闭环与端到端使用场景) |
| `SYS` `SRV` `MON` `ART` `WKL` `TSK` `CERT` `DNS` `NFR` | 产品与非功能需求 | [产品设计 §5](product/product-design.md#5-需求清单) |
| `M0`–`M10` | 后端交付里程碑 | [产品设计 §6](product/product-design.md#6-交付路线) |
| `D01`–`D29` | 关键架构决定 | [系统架构设计 §9](architecture/architecture-design.md#9-关键架构决定) |
| `AT` `AR` `SEC` | 功能 / 架构恢复 / 安全隔离验收条目 | [验收与测试规范 §4](acceptance/acceptance-spec.md#4-验收条目矩阵) |

## 过程稿

单次任务的设计稿与实现计划不替代正式主题文档；存放位置与清理时机见[规范维护](documentation.md#文档分层与过程稿)。

- [M7 脚本备份重构阶段 2–4 实施计划](drafts/plans/m7-script-backup-refactor.md) 明确存储 Schema、只读冻结切换、无 Python 三步执行器与 API/Web 验收切片。
- [M9 服务器证书同步实施计划](drafts/plans/m9-certificate-sync.md) 提供开发顺序和验收交接要求。

- [项目模板与工作负载部署方案](drafts/designs/artifact-deployment-requirements.md) 汇总 M6 开发顺序、四种表单和验收样例。
- 早期讨论示例可参阅[设计记录](drafts/designs/artifact-deployment.md)和 [HTML 阅读版](drafts/designs/artifact-deployment-discussion.html)。
