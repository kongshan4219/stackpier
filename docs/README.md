# StackPier 文档目录

## 按任务阅读路线

- 了解项目从[根 README](../README.md)开始。按功能或接口路径查找实现见[功能清单](implemented-features.html)。
- 调整控制台先读 [Web 开发规范](../web/AGENTS.md)与[设计工作流](design-system.md)，视觉与交互规则、原生设计系统和原型见[设计资产](../artifacts/README.md)。本地启动和快捷键见 [Web README](../web/README.md)。
- 对接业务数据时查阅[前端对接说明](../.agents/frontend-integration.md)对应章节。复跑浏览器流程见[前端测试说明](../web/test/README.md)。
- 按功能查找需求与验收入口见[里程碑索引](#里程碑索引)。

## 工程规范

| 任务 | 入口 |
| --- | --- |
| 选择开发流程、判断契约变更与风险 | [开发流程](development-workflow.md) · [技能选择与项目映射](../.agents/rules.md) |
| 确认资源隔离、分支、提交与收尾要求 | [工作区与版本管理](workspace.md) |
| 选择测试命令、环境与交付证据 | [测试指南](testing.md) |
| 维护规范、子目录文档与过程稿 | [规范维护](documentation.md) |

## 正式主题文档（业务与工程合同的权威来源）

| 文档 | 查阅内容 |
| --- | --- |
| [术语表](glossary.md) | 领域概念、中英文用词 |
| [产品设计](product/product-design.md) | 功能范围、工作流、需求与里程碑 |
| [系统架构设计](architecture/architecture-design.md) | 模块职责、状态归属、执行机制与架构决定 |
| [API 协议规范](spec/api-protocol-spec.md) | HTTP 端点、鉴权、请求、响应与错误码 |
| [数据模型规范](spec/data-model-spec.md) | 配置、SQLite、状态流转与本地存储 |
| [远端运行时规范](spec/remote-runtime-spec.md) | 目标机、受管目录、工作负载与探针 |
| [验收与测试规范](acceptance/acceptance-spec.md) | 测试分层、隔离、发布门槛与验收条目 |

## 里程碑索引

完整范围见[产品设计 §6](product/product-design.md#6-交付路线)，放行条件见[验收规范 §3](acceptance/acceptance-spec.md#3-里程碑发布门槛)。[历次复验记录](acceptance/)仅说明被测版本及覆盖范围。

| 产品范围 | 相关规范 | 验收与记录 |
| --- | --- | --- |
| [M6 项目模板与工作负载部署](product/product-design.md#47-m6-目录成品部署) | [架构](architecture/architecture-design.md#91-m6-部署方案) · [HTTP](spec/api-protocol-spec.md#47-m6-接口协议) · [数据](spec/data-model-spec.md#53-m6-项目与版本) · [远端](spec/remote-runtime-spec.md#36-m6-目录成品运行时) | [§4.4](acceptance/acceptance-spec.md#44-m6-验收标准) · [正式验收](acceptance/m6-final-verification.md) |
| [M7 备份管理](product/product-design.md#49-m7-备份管理) | [架构](architecture/architecture-design.md#93-m7-备份管理) · [HTTP](spec/api-protocol-spec.md#49-m7-备份管理接口) · [数据](spec/data-model-spec.md#54-m7-业务备份) · [远端](spec/remote-runtime-spec.md#37-m7-备份与首次恢复) | [§4.6](acceptance/acceptance-spec.md#46-m7-备份管理) · [实测](acceptance/m7-final-verification.md) · [服务接替](acceptance/m7-svrctl-transition.md) |
| [M8 证书管理](product/product-design.md#410-m8-证书管理) | [架构](architecture/architecture-design.md#94-m8-证书管理) · [HTTP](spec/api-protocol-spec.md#410-m8-证书管理接口) · [数据](spec/data-model-spec.md#55-m8-证书与凭据) | [§4.7](acceptance/acceptance-spec.md#47-m8-证书管理) · [实测](acceptance/m8-final-verification.md) |
| [M9 服务器证书同步](product/product-design.md#411-m9-服务器证书同步) | [架构](architecture/architecture-design.md#95-m9-服务器证书同步) · [HTTP](spec/api-protocol-spec.md#412-m9-服务器证书同步) · [数据](spec/data-model-spec.md#56-m9-服务器证书同步) · [远端](spec/remote-runtime-spec.md#24-m9-目标机证书目录) | [§4.8](acceptance/acceptance-spec.md#48-m9-服务器证书同步) · [本地](acceptance/m9-local-verification.md) · [双机](acceptance/m9-linux-verification.md) |
| [M10 Cloudflare DNS 管理](product/product-design.md#412-m10-cloudflare-dns-管理) | [架构](architecture/architecture-design.md#96-m10-cloudflare-dns-管理) · [HTTP](spec/api-protocol-spec.md#413-m10-cloudflare-dns-管理接口) | [§4.9](acceptance/acceptance-spec.md#49-m10-cloudflare-dns-管理) |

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

[#15 服务器文件管理与工作负载目录快捷访问](drafts/designs/server-files.md)已确认，暂留供双机验收交接，配套[交互原型](../artifacts/README.md#服务器文件管理)。

[M9 服务器证书同步计划](drafts/plans/m9-certificate-sync.md)仅供验收交接。当前范围与复验结果见[里程碑索引](#里程碑索引)。过程稿的存放与清理见[规范维护](documentation.md#文档分层与过程稿)。
