# M4 独立卷管理与复验实现计划

> 使用 subagent-driven-development 执行；本计划是过程稿，以正式主题文档为准。继续当前 `fix/m4`，不应用旧卸载草案。

**目标：** 交付仅收录 StackPier 部署容器实际挂载的卷清单，使更新、卸载保卷、手动删除构成独立可验收的后端链路。范围依据[设计](../specs/2026-12-03-docker-volume-management-design.md)。

**架构：** driver 在已绑定的主机本地 Engine 取实际挂载和删除时引用，store 按服务器、Engine、卷保存历史与独立的声明证据；workload 协调任务、刷新和删除，API 只接受持久化资源标识。不从标签扫描整机纳管。不开发 M5 界面。

**本地执行记录：**见[隔离复验](../../acceptance/m4.1-local-verification.md)。以下勾选仅代表本地工作完成。真实 Linux 与 Engine 复验未执行，M4 未放行。

- [x] WKL-03 / AT-11 / SEC-03：`internal/workload/driver` 复现 v2 退休旧挂载。仅在能避免旧来源继承的路径更新；保留卷与外部卷，不为回退直接读取旧模型中的不安全输入。
- [x] WKL-03 / AT-11 / SEC-03：`Remove`、任务入队及 HTTP 拒绝 `purge_volumes:true`；普通卸载不处理卷，保留 AutoRemove、目录及 Engine 保护。修订旧参数的验收用例，保留默认成功、占用与实际手动删除正例。
- [x] WKL-03 / AT-11 / AR-01：以新的库存迁移及临时 SQLite 测试实际观测、历史使用者、成功角色证据、external 否决、跨工作负载共享及卸载后保留。不导入旧声明冒充挂载。
- [x] WKL-03 / AT-11 / SEC-01/03：已绑定 Engine 的 driver 返回限字段挂载，服务对仅属于已部署项目的实际卷建档；完整复查当前引用，以非强制、精确本地名称执行单卷手动删除。覆盖停止/只读占用、失败与竞态。
- [x] WKL-03 / AT-11 / SEC-01：`GET /api/v1/servers/{id}/docker-volumes`、`POST .../docker-volumes/refresh`、`DELETE .../docker-volumes/{volume_id}`。加入真实 HTTP + 临时 SQLite + 模拟 Engine 的鉴权、发现、卸载及删除端到端测试。
- [x] 正式产品、数据、API、远端与验收合同对齐。运行带离线 CLI 的全量回归、AT-11/12/13、vet、竞态与跨平台构建，独立审查。实机复验单列，未获本次隔离资源授权不连接、不宣告封板。
