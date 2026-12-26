# M9 服务器证书同步实施计划

> 已完成[本地复验](../../acceptance/m9-local-verification.md)和[双机主流程复验](../../acceptance/m9-linux-verification.md)，未测范围见对应记录。此计划只供剩余验收交接，以正式主题文档为准。完成验收与长期规则同步后按[规范维护](../../documentation.md#文档分层与过程稿)清理。

## 交接入口

按当前待验版本核对[产品 §4.11](../../product/product-design.md#411-m9-服务器证书同步)与[验收 §4.8](../../acceptance/acceptance-spec.md#48-m9-服务器证书同步)。M8 基线证据见[验收记录](../../acceptance/m8-final-verification.md)。

**完成目标**　用户选定 A、B 两台服务器。泛域名证书续签后，A 文件已核验，B 离线可单独重试。两台机器均无需登记工作负载。交付止于文件，不操作服务，不调整 Compose、证书签发方式或管理机发布目录。

## 实施顺序

下表保留原切片与验收 ID 的对应关系，供定位复验范围。

| 顺序 | 交付切片与起点 | 需求 | 验收 |
| --- | --- | --- | --- |
| 1 | 从 `internal/store/generation.go`、`backup_tasks.sql`、`certificate.sql` 核对结构与外键，按[数据 §5.6](../../spec/data-model-spec.md#56-m9-服务器证书同步)完成迁移、关系、任务和升级恢复保护。 | `CERT-09`, `CERT-10` | `AT-37`, `AR-17` |
| 2 | 对照 `internal/api/certificates.go`、`internal/server` 和[HTTP §4.12](../../spec/api-protocol-spec.md#412-m9-服务器证书同步)，实现关系、预览确认、去重回执、删除和身份保护。 | `CERT-09` | `AT-37`, `AR-17`, `SEC-12` |
| 3 | 从 `internal/remote/duplex.go`、`internal/remote/ssh` 和 `internal/certificate/material` 实现受控传输。按[远端 §2.4](../../spec/remote-runtime-spec.md#24-m9-目标机证书目录)验证首次交付、切换、回滚和只读核实。 | `CERT-11` | `AT-38`, `AR-16`, `SEC-12`, `SEC-13` |
| 4 | 串联 `internal/certificate/execute.go`、`recovery.go`、`notify.go` 与 `internal/task/worker.go`、`internal/updater`。按[架构 §9.5](../../architecture/architecture-design.md#95-m9-服务器证书同步)覆盖正常及补记发布、手动同步、恢复和通知，不能仅挂在 ACME 成功分支。 | `CERT-10`, `CERT-11` | `AT-38`, `AT-39`, `AR-15`, `AR-16`, `AR-17`, `SEC-13` |
| 5 | 从 `web/src/certificates.tsx`、服务器详情和任务记录接入，遵循 [Web 规范](../../../web/AGENTS.md)和[前端对接](../../../.agents/frontend-integration.md#m9-服务器证书同步)。核对多选、跳过原因、路径、错误和断线恢复。 | `CERT-09`, `CERT-10` | `AT-37`, `AT-39`, `AT-40`, `SEC-13` |
| 6 | 隔离环境跑通 [WF-06](../../product/product-design.md#wf-06将泛域名证书同步到两台服务器)。更新待实现标记，整理逐项证据，提交后交回独立验收。 | `CERT-09`–`CERT-11` | `AT-37`–`AT-40`, `AR-15`–`AR-17`, `SEC-12`, `SEC-13` |

## 验收交接

实现方按[测试指南](../../testing.md)提供可重复运行的命令或脚本、夹具前提和清理步骤。独立验收以实际提交和复验为准。

- **版本与范围**　分支、基准与最终提交、变更文件、数据迁移与兼容性、已知限制。
- **自动化**　仓库根目录 Go 测试、静态检查、构建、竞态和嵌入控制台测试，`web/` 下前端测试和生产构建。记录命令、环境、退出码及失败复跑。
- **验收矩阵**　逐项填写「ID｜子场景｜环境｜操作或测试名｜期望｜实测及证据位置｜通过／失败／未测」。隔离模拟、Linux 双机实测和打包版浏览器结果分别记录。
- **实机证据**　记录测试根目录、任务与版本对应、四文件比对结论、属主权限、断线恢复和无服务操作的证据。仅用合成材料，不附私钥或凭据。没有授权环境时列出缺口，不以模拟替代。
- **收尾**　清理本轮隔离资源，说明遗留项。交回验收时保留提交和可复跑测试，不擅自合并、推送、发布或部署。
