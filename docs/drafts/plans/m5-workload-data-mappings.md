# M5 实现计划：工作负载部署文件同步与映射目标管理

> 本文是实现计划过程稿，不替代正式主题文档；权威行为、接口、数据模型与验收标准以[正式主题文档](../../README.md)为准。
>
> `M5` 完成验收（含本地全量回归与授权 Linux 实机联调）并将长期生效变动同步回正式主题文档后，按[规范维护](../../documentation.md#文档分层与过程稿)删除本稿。

## 目录

- [1. 目标、范围与风险分析](#1-目标范围与风险分析)
- [2. 需求与验收双向追溯总表](#2-需求与验收双向追溯总表)
- [3. 模块归属与代码变更地图](#3-模块归属与代码变更地图)
- [4. 分步实现切片（T1–T9）](#4-分步实现切片t1t9)
- [5. 验证门禁与收尾清单](#5-验证门禁与收尾清单)

---

## 1. 目标、范围与风险分析

### 1.1 交付目标

在 `M0`–`M4` 后端基线之上完成里程碑 `M5`（见[产品设计 §6](../../product/product-design.md#6-交付路线)）：
1. 为 `binary`、`systemd_service`、`systemd_timer`、`docker_compose` 四类工作负载实现可选顶层字段 `data_mappings` 的配置校验、两阶段远端同步（本地源跟随软链、保留源权限、自动归属 `run_user`）、失败阶段与逐目标结果记录及重启恢复；
2. 实现四类工作负载的保目标差集卸载（保留受保护映射目标及父目录、删除 `<workload_dir>` 内其余受管产物与非映射运行文件，按实际待删范围检查挂载点与 Compose 占用）与同 `slug` 残留禁用；
3. 修订 `docker_compose` 驱动 `checkBindSources` 合同：放开 Compose YAML 指向 `<workload_dir>` 之外的外部自管 `bind` 挂载，同时保留 `<workload_dir>` 内受管控制文件保护；
4. 新增服务器级独立映射目标管理 API（清单查询、带 `confirm_target_path` 复述确认与现场复查的远端内容删除、仅删本地历史记录）及 `014` SQLite 降级写保护迁移。

### 1.2 范围护栏与实现经济性

- **正确优先，优化单独立项**：首版严格按合同执行整批准备、远端暂存校验与按目标写入，不在本里程碑夹带增量差异比对、块级同步或并发分片传输等优化。
- **深模块复用**：同步引擎、差集卸载引擎与远端删除复查在 `internal/workload/driver/` 内聚为共享组件，由 `SystemdDriver` 与 `DockerComposeDriver` 共同调用，避免在四类负载间重复实现。
- **零新依赖与跨平台测试隔离**：复用 `modernc.org/sqlite`、Go 原生 SSH/SFTP `remote.Executor`/`remote.Uploader` 与 `server.Repository.AcquireOperation`，不引入新第三方依赖或外部 `ssh`/`rsync` 命令；本地源相对路径生产默认取 `os.Executable()` 所在目录，测试通过 `Operations` 依赖注入临时目录隔离（满足 `AR-05`）。

### 1.3 高风险点与穿刺顺序

按“不确定性 × 失败代价”优先打通以下 4 项高风险边界，再铺开外围接入：
1. **数据一致性与降级保护**：`014_workload_data_mappings.sql` 顺序迁移、`temp.stackpier_writer_014` 触发器、工作负载删除留史 vs 服务器删除级联清史，以及 `RecoverInterrupted` 事务内回写 `unknown`。
2. **两阶段远端同步与中断容错**：本地软链跟随防环、流式 SFTP 上传至私有暂存区、阶段一全量碰撞/挂载点拦截、进入阶段二前原子置 `remote_touched = 1`、逐目标状态落库与成败清理暂存区。
3. **差集全删与按待删范围核查**：准确计算保留集及其祖先父目录链，将 `/proc/self/mountinfo` 与 Compose Engine 占用检查精准收窄到实际待删路径集合，避免保留子树阻断卸载或误删受保护文件/挂点。
4. **Compose `checkBindSources` 合同修订回归**：移除对 `<workload_dir>` 外部 bind 源的拒绝时，确保不削弱受管控制文件（`.env`、`compose.yaml`）保护、候选文件视图安全检查与退休挂载核验。

---

## 2. 需求与验收双向追溯总表

对照[产品设计 §5](../../product/product-design.md#5-需求清单)与[验收与测试规范 §3–§4](../../acceptance/acceptance-spec.md#32-各里程碑最小必过集合)：

| 任务切片 | 覆盖需求 ID | 验证验收 ID |
| --- | --- | --- |
| `T1` SQLite `014` 迁移与降级写保护 | `WKL-08`, `SYS-04`, `NFR-03` | `AT-16`, `AR-01`, `AR-05` |
| `T2` `data_mappings` 模型校验与引用落库 | `WKL-08`, `WKL-06`, `NFR-01` | `AT-15`, `SEC-05` |
| `T3` 两阶段数据映射同步驱动核心 | `WKL-08`, `WKL-01`–`WKL-04`, `NFR-01`–`NFR-03` | `AT-15`, `SEC-01`, `SEC-04`, `SEC-05` |
| `T4` 差集保目标卸载与 Compose 外部 bind 修订 | `WKL-08`, `WKL-01`–`WKL-04`, `NFR-01` | `AT-11`, `AT-15`, `AT-16`, `SEC-03`, `SEC-05` |
| `T5` 任务快照、阶段/逐目标持久化与重启恢复 | `WKL-08`, `WKL-06`, `TSK-01`, `TSK-02` | `AT-14`, `AT-15`, `AR-03`, `AR-04` |
| `T6` 服务器映射目标管理与安全远端删除 | `WKL-08`, `SRV-01`, `SRV-04`, `NFR-01` | `AT-16`, `SEC-05` |
| `T7` HTTP API 路由、严格解码与错误码映射 | `WKL-08`, `WKL-06`, `TSK-01`, `SYS-03` | `AT-02`, `AT-15`, `AT-16`, `SEC-05` |
| `T8` 全量本地回归、竞态、跨平台构建与审查 | `M4` 全量回归 + `WKL-08`, `NFR-01`–`NFR-03` | `M4` 回归 + `AT-15`, `AT-16`, `AR-05`, `SEC-05` |
| `T9` Linux 实机联调验收与文档收尾 | `WKL-08`, `WKL-01`–`WKL-04`, `NFR-01`–`NFR-03` | `AT-11`, `AT-15`, `AT-16`, `SEC-04`, `SEC-05` |

---

## 3. 模块归属与代码变更地图

严格遵守[系统架构设计 §8](../../architecture/architecture-design.md#8-代码组织)单向依赖约束：

| 包 / 目录 | 拟新增或修改文件 | 职责 |
| --- | --- | --- |
| `internal/store` | `migrations/014_workload_data_mappings.sql`（新）、`sqlite.go`、`mapping_targets.go`（新）、`mapping_targets_migration_test.go`（新） | `014` 迁移与 `temp.stackpier_writer_014` 连接标记及降级写保护触发器、映射目标与任务结果底层仓储辅助 |
| `internal/task` | `model.go`、`service.go`、`worker.go`、`service_test.go` | 扩展任务详情输出映射同步阶段与逐目标结果（读视图聚合或结构化字段），确保 `RecoverInterrupted` 回调覆盖未确认同步目标 |
| `internal/workload` | `model.go`、`validate.go`、`data_mappings.go`（新）、`service.go`、`operations.go`、`mapping_targets.go`（新）及对应 `*_test.go` | `data_mappings` 解析与碰撞/跨负载/同 `slug` 残留校验、本地源根目录默认与测试注入、受理快照与两阶段编排、服务器级映射目标查询/删除历史/删除远端 |
| `internal/workload/driver` | `data_mappings.go`（新）、`remove_directory.go`（新）、`mapping_target_delete.go`（新）、`systemd.go`、`systemd_timer.go`、`docker_compose.go`、`compose_config.go`、`compose_remove_directory.go`、`compose_directory_inventory.go` 及更新/新增 `*_test.go` | 两阶段远端暂存同步、软链跟随与防环、权限与 `run_user` 属主落盘、差集全删与按待删范围核查挂载点/Engine 占用、修订 `checkBindSources` 放开外部自管 bind、远端内容删除现场复查 |
| `internal/server` | `repository.go`（核对与单测补充）、`service_test.go` | 验证无工作负载仅剩映射目标历史时允许修改 `managed_root` 与级联删除服务器本地历史 |
| `internal/systemd` | `runtime.go` | 透传本地源根目录配置（默认可执行文件目录，测试可覆写）与 `Recover` 装配 |
| `internal/api` | `mapping_targets.go`（新）、`router.go`、`workloads.go`、`tasks.go`、`m5_mapping_test.go`（新） | 注册 3 个 `M5` 映射目标路由、严格解码 `confirm_target_path` 与 `data_mappings`、映射结构化错误码与 `details.reason` / `paths[]` |

---

## 4. 分步实现切片（T1–T9）

每个编码切片均按 TDD（先红后绿再重构）推进，完成后运行受影响包单测确认绿灯再进入下一切片。

### T1：SQLite `014` 迁移与降级写保护基础设施

- **对应需求**：`WKL-08`, `SYS-04`, `NFR-03` ｜ **对应验收**：`AT-16`, `AR-01`, `AR-05`
- **合同依据**：[数据模型规范 §2 & §3.5.3 & §4.4](../../spec/data-model-spec.md#353-工作负载映射目标与引用历史014里程碑-m5)
- **具体内容**：
  1. 在 `internal/store/sqlite.go` 的 `applyConnectionPragmas` 中追加 `CREATE TEMP TABLE stackpier_writer_014(marker INTEGER)`，确保每次物理建连/重连声明新版写能力。
  2. 新增 `internal/store/migrations/014_workload_data_mappings.sql`：
     - `ALTER TABLE workloads ADD COLUMN data_mappings_json TEXT NOT NULL DEFAULT '{}'`；
     - `ALTER TABLE tasks ADD COLUMN sync_failure_stage TEXT NOT NULL DEFAULT ''`（约束 `'' | 'prepare' | 'sync' | 'deploy_workload'`）；
     - 创建 `workload_mapping_targets`（`UNIQUE(server_id, target_path)`、`server_id REFERENCES servers(id) ON DELETE CASCADE`、`kind`、`workload_slug`、`sync_state`、`first_seen_at`、`last_synced_at`、`last_delete_result`、`last_delete_at`）；
     - 创建 `workload_mapping_refs`（主键 `(target_id, workload_id)`、`target_id REFERENCES workload_mapping_targets(id) ON DELETE CASCADE`、`workload_id` 不设 `ON DELETE CASCADE` 以在负载卸载/删库后留史）；
     - 创建 `task_mapping_results`（主键 `(task_id, target_path)`、`task_id REFERENCES tasks(id) ON DELETE CASCADE`、`seq`、`kind`、`raw_mapping`、`result`）；
     - 创建视图 `mapping_legacy_writer` 与触发器，拦截缺少 `temp.stackpier_writer_014` 的旧连接对带 `data_mappings` 工作负载的增改删、任务受理/领取、以及对映射目标表的修改或删除带映射历史服务器的误操作。
  3. 编写 `internal/store/mapping_targets_migration_test.go`：覆盖全新库、从 `013` 升级、`schema_migrations` 幂等重开、模拟仅有 `011`/`012` 标记的旧连接被触发器拦截、删服务器级联清历史、删工作负载不删目标历史。

### T2：`data_mappings` 模型校验、路径解析与映射引用事务维护

- **对应需求**：`WKL-08`, `WKL-06`, `NFR-01` ｜ **对应验收**：`AT-15`, `SEC-05`
- **合同依据**：[API 协议规范 §4.5](../../spec/api-protocol-spec.md#45-工作负载与控制动作里程碑-m3m4)、[远端运行时规范 §3.5](../../spec/remote-runtime-spec.md#35-工作负载数据映射同步差集卸载与远端清理里程碑-m5)
- **具体内容**：
  1. 在 `internal/workload/model.go` 与 `data_mappings.go` 定义 `DataMappings{File []string, Directory []string}` 及解析后的 `ParsedMappingEntry`（`Kind`、`RawMapping`、`LocalSource`、`RemoteRelPath`、`RemoteAbsPath`）。
  2. 在 `validate.go` 实现严格校验：
     - 仅认顶层字段 `data_mappings`（不接受别名）；`PATCH` 区分省略（指针 `nil`）、显式 `null`（`400 VALIDATION_ERROR`）与 `{}` 清空；
     - 校验单冒号、两侧非空、无控制字符/NUL、无空段 `//`、无 `.` 与 `..` 路径段；远端目标拒绝 `/` 开头；
     - 校验同批次内目标重复与父子路径重叠；
     - 校验与当前工作负载全部受管产物碰撞：`.env`、`current`、`releases`（及子树）、`compose.yaml`、Compose 更新备份/锁私有文件、`run.sh`、`binary.config_files` 全部目标；
     - 在保存事务内校验同服务器跨工作负载规范化目标不重叠（`400 VALIDATION_ERROR` / 冲突详情带路径）。
  3. 在 `internal/workload/service.go` 扩展 `Create`、`Patch`、`Get`、`List`、`Delete`：
     - `Create` 前置检查 `workload_mapping_targets` 是否存在归属 `(server_id, slug)` 且未确认清除远端（`sync_state IN ('synced','unknown')` 且 `last_delete_result NOT IN ('deleted','absent')`）的残留记录；若有则返回 `409 CONFLICT`（`details.reason = namespace_residuals_exist`、`paths[]`）；
     - `Create` / `Patch` 在同一事务内更新 `workloads.data_mappings_json`、按变更递增 `config_revision`、同步 `workload_mapping_targets`（新建为 `configured_only`，保留已有 `sync_state`）与 `workload_mapping_refs`（旧引用置 `active = 0`，当前引用 upsert `active = 1, detached = 0`）；
     - `Delete(..., forceLocal=true)` 在删库同一事务内将该 `workload_id` 的 `workload_mapping_refs` 置 `active = 0, detached = 1`；普通未触及远端草稿 `Delete` 仅清理其 `configured_only` 且无其他关联的引用状态（保持历史可查语义一致）。
  4. 先行编写单元测试与存储集成测试，覆盖以上全部正反路径与边界。

### T3：两阶段数据映射同步驱动核心（高风险穿刺 1）

- **对应需求**：`WKL-08`, `WKL-01`–`WKL-04`, `NFR-01`–`NFR-03` ｜ **对应验收**：`AT-15`, `SEC-01`, `SEC-04`, `SEC-05`
- **合同依据**：[远端运行时规范 §3.5](../../spec/remote-runtime-spec.md#35-工作负载数据映射同步差集卸载与远端清理里程碑-m5)
- **具体内容**：
  1. 新建 `internal/workload/driver/data_mappings.go`，定义统一同步入口 `SyncDataMappings(ctx, req SyncDataMappingsRequest) (SyncDataMappingsResult, error)`，注入：
     - `SourceRoot`（相对路径解析起点，生产为可执行文件目录，单测注入 `t.TempDir()`）；
     - `OnEnteringApply func() error`（阶段一全部通过、即将变更第一个正式目标前回调，由上层原子置 `remote_touched = 1` 并初始化任务结果行）；
     - `OnTargetState func(targetPath, state string) error`（写入单个目标前登记 `unknown` / 确认后登记 `confirmed`，确保断连或进程崩溃后持久化证据准确）。
  2. **阶段一（准备整批数据）**：
     - 扫描后端本地源：不设体积/文件数上限；使用 `os.Stat` 跟随符号链接，目录递归遍历时按 `(dev, ino)` 祖先栈严格检测循环符号链接；断链、循环链、类型不符、特殊文件、不可读或扫描不完整均直接报错；
     - 校验本地扫描结果不向日志/错误信息输出文件内容明文；
     - 创建任务私有远端暂存区 `/tmp/stackpier-stage-<task_id>-<rand>`（`defer` 成败均清理，对齐 `SEC-04`），通过 `remote.Uploader` 流式上传全部文件及元数据清单（含空子目录清单、SHA-256 摘要、源权限位）；
     - 远端单脚本校验：核对暂存文件摘要完整、核对 `<workload_dir>` 及全部目标路径与父目录无异常软链/硬链/特殊文件、经 `/proc/self/mountinfo` 核对所有目录镜像目标子树内无挂载点；遇任意失败直接中止且不动任何正式目标。
  3. **阶段二（写入正式目标）**：
     - 触发 `OnEnteringApply`；
     - 按序发布每个目标：写入前回调 `unknown` → 文件目标原子替换并保留同级内容 / 目录目标保留目标目录本身、创建空子目录、覆盖普通文件、删除远端独有项且不触及兄弟目录（仅完整扫描成功的空源目录清空目标）→ 应用本地源权限位 `chmod`；若 `RunUser != ""` 则按需 `sudo -n chown` 归属 `RunUser` → 收到明确确认回执后回调 `confirmed`；
     - 任一目标写入失败或断连立即中止后续目标（剩余项保留 `not_started`），向上返回结构化阶段与错误。
  4. 使用 Mock `RemoteExecutor` 与进程内真实 Go SSH Server 编写完备测试（覆盖空源目录、源扫描失败、循环软链/断链、权限保留、`run_user` 属主、断连中断、暂存区成败清理与敏感内容不入输出）。

### T4：保目标差集卸载引擎与 Compose 外部 bind 合同修订（高风险穿刺 2）

- **对应需求**：`WKL-08`, `WKL-01`–`WKL-04`, `NFR-01` ｜ **对应验收**：`AT-11`, `AT-15`, `AT-16`, `SEC-03`, `SEC-05`
- **合同依据**：[远端运行时规范 §2.2 & §3.3 & §3.5](../../spec/remote-runtime-spec.md#33-docker_composedocker-compose-项目)
- **具体内容**：
  1. **修订 Compose `checkBindSources` 合同**：
     - 修改 `internal/workload/driver/compose_config.go` 的 `checkBindSources`：不再拒绝指向 `<workload_dir>` 之外的宿主机外部 `bind` 源与 `driver_opts` bind `device`；仅保留对命中 `<workload_dir>` 内部受管控制文件（`.env`、`compose.yaml` 及其别名）和非法控制字符的拒绝，并保留 `<workload_dir>` 内 bind 源既有路径安全检查；
     - 核对并同步更新 `internal/workload/driver/compose_config_test.go` 及 `internal/workload/driver/compose_control_mounts_test.go` 中原期望“外部 bind 被 `unsafe_bind_source` 拒绝”的旧用例，补充“外部自管 bind 放行且不入卷清单、不纳入目录清理”的正例回归测试。
  2. **统一首次部署非空目录残留检查**：
     - 在 `internal/workload/driver/data_mappings.go`（或 `preflight.go`）提供 `CheckWorkloadDirEmpty(ctx, target, useSudo, workloadDir)`：对 `deployed_revision == 0 && !remote_touched` 的首次 `deploy`，检查 `<workload_dir>` 是否已存在远端残留文件/目录；若非空列出实际残留路径并返回结构化 `namespace_residuals_exist` 错误（与 Compose 首次空目录检查口径一致）。
  3. **统一保目标差集卸载引擎（`internal/workload/driver/remove_directory.go`）**：
     - 输入 `<workload_dir>` 与该目录下需保留的映射目标列表 `ProtectedTargets`（含 `file`/`directory`，覆盖 `synced` 与保守保留的 `unknown`）；
     - 当 `ProtectedTargets` 为空时，沿用既有整目录挂载点/占用检查与 `rm -rf <workload_dir>`；
     - 当 `ProtectedTargets` 非空时：
       - 枚举 `<workload_dir>` 下所有目录项，计算**保留集合**（每个受保护文件本身、每个受保护目录及其子树、以及通往全部受保护项的祖先父目录链）与**实际待删路径集合**（`<workload_dir>` 内不在保留集合中的所有顶层可删项——同时覆盖受管产物与服务运行期自建非映射文件/目录）；
       - 仅针对**实际待删路径集合**执行 `/proc/self/mountinfo` 挂载点核查（以及对 Compose 负载在 `compose_directory_inventory.go` / `compose_remove_directory.go` 中仅针对实际待删路径集合执行绑定 Engine 容器与本地卷占用检查）；保留目标子树内的挂载点或占用不阻断本次卸载，待删区域命中挂载点/占用或无法核实时阻断卸载并保留工作负载记录；
       - 检查通过后逐项安全删除待删路径集合，绝不触碰保留集合。
  4. 将 `SystemdDriver.Remove`（`systemd.go`）、`SystemdDriver.RemoveTimer`（`systemd_timer.go`）与 `DockerComposeDriver.Remove`（`docker_compose.go`）统一接入该差集卸载引擎，并兼容“阶段二失败、`remote_touched == 1` 但 systemd 单元或 Compose 项目尚未安装”的半成品卸载态。
  5. 编写四类负载的差集卸载、挂载点（保留区 vs 待删区对照）与 Compose 外部 bind 回归测试。

### T5：异步任务快照、阶段/逐目标持久化与重启恢复

- **对应需求**：`WKL-08`, `WKL-06`, `TSK-01`, `TSK-02` ｜ **对应验收**：`AT-14`, `AT-15`, `AR-03`, `AR-04`
- **合同依据**：[系统架构设计 §6](../../architecture/architecture-design.md#6-异步任务调度与并发控制)、[数据模型规范 §3.5.3 & §3.6](../../spec/data-model-spec.md#36-tasks里程碑-m3)
- **具体内容**：
  1. 在 `internal/workload/operations.go` 的 `executionSnapshot` 中确认随 `snapshotWorkload` 一并固化受理时的 `DataMappings`，并在 `Operations` 中增加可测试注入的 `sourceRoot`（空时默认 `filepath.Dir(os.Executable())`），在 `internal/systemd/runtime.go` 保持默认零配置装配。
  2. 在 `Operations.Run` 的 `deploy` 路径中编排三阶段：
     - 非 `deploy` 动作（`start`/`stop`/`restart`/`trigger`/`remove`）绝不调用同步；
     - 无映射负载跳过同步、零额外远端目录或依赖；
     - 含映射或首次部署先执行同 `slug` 远端空目录检查与 `SyncDataMappings`：阶段一失败记 `sync_failure_stage = 'prepare'`、`remote_touched` 保持 `0`；进入阶段二前事务内将 `workloads.remote_touched = 1` 并写入 `task_mapping_results` 初始 `not_started` 行；逐目标切换为 `unknown` / `confirmed` 时实时更新 `task_mapping_results` 与 `workload_mapping_targets`（`sync_state` / `last_synced_at`）；阶段二失败记 `sync_failure_stage = 'sync'`；全部确认后进入对应驱动部署新版，若新版部署失败记 `sync_failure_stage = 'deploy_workload'` 并保留上次成功 `deployed_revision` 与已确认同步结果；
     - `remove` 路径读取该 `<workload_dir>` 下所有 `sync_state IN ('synced', 'unknown')` 的映射目标作为 `ProtectedTargets` 传入驱动；卸载成功事务内删除 `workloads` 行并将 `workload_mapping_refs.active` 置 `0`（不删目标与引用历史）。
  3. 在 `internal/task/model.go` 与 `service.go` 扩展 `Task` DTO 读取 `sync_failure_stage` 与 `mapping_results[]`（无映射任务省略），保证不泄露文件内容明文。
  4. 在 `Operations.Recover(ctx)` 传给 `tasks.RecoverInterrupted` 的恢复事务回调中：将所有被置为 `TASK_INTERRUPTED` 的 `deploy` 任务中处于未确认状态的目标结果统一标为 `unknown`（若已进入阶段二），同步更新 `workload_mapping_targets.sync_state = 'unknown'`。
  5. 编写集成测试覆盖：同修订重复 `deploy`、受理后编辑映射仍按旧快照执行、阶段一/二/三失败状态与 `remote_touched`、`TASK_INTERRUPTED` 重启恢复。

### T6：服务器级独立映射目标管理与安全远端清理（高风险穿刺 3）

- **对应需求**：`WKL-08`, `SRV-01`, `SRV-04`, `NFR-01` ｜ **对应验收**：`AT-16`, `SEC-05`
- **合同依据**：[API 协议规范 §4.2.2](../../spec/api-protocol-spec.md#422-独立映射目标里程碑-m5)、[远端运行时规范 §3.5](../../spec/remote-runtime-spec.md#35-工作负载数据映射同步差集卸载与远端清理里程碑-m5)
- **具体内容**：
  1. 新建 `internal/workload/mapping_targets.go` 与 `internal/workload/driver/mapping_target_delete.go`，在 `Operations` 上提供三个服务方法：
     - `ListMappingTargets(ctx, serverID)`：只读本地表，聚合 `workload_mapping_targets` 与 `workload_mapping_refs`，推导 `reference_state`（`referenced` | `unreferenced` | `detached`），返回稳定排序切片；
     - `DeleteMappingTargetRecord(ctx, serverID, targetID)`：在服务器操作门控下检查目标归属该服务器且无 `active = 1` 引用（有引用返回 `409 CONFLICT` `mapping_target_in_use`），仅删本地记录，绝不执行 SSH；
     - `DeleteMappingTargetRemote(ctx, serverID, targetID, confirmTargetPath)`：
       1. 校验 `confirmTargetPath` 非空且与记录 `target_path` 精确一致（否则 `400 VALIDATION_ERROR`）；
       2. 通过 `servers.AcquireOperation(ctx, serverID)` 获取服务器级操作门控，防并发删除、配置改写与删服务器竞态；
       3. 事务内核对：服务器非离线（离线返回 `409 CONFLICT` `server_offline`）、同服务器无 `pending`/`running` 的 `deploy`/`remove` 任务（否则 `409 CONFLICT` `workload_busy`）、目标无有效引用（`mapping_target_in_use`）、`sync_state == 'synced'`（否则 `mapping_target_not_deletable`）、同服务器无任意有效工作负载映射与 `target_path` 相同或呈父子路径关系（`mapping_target_path_conflict` 附 `paths[]`）；
       4. 远端现场复查：核对目标仍严格位于 `<managed_root>/workloads/` 受管目录内、检查实际类型（文件/目录）及是否已不存在（若明确 `ENOENT` 则记录 `last_delete_result = 'absent'` 并返回更新后记录）、检查路径别名与 `/proc/self/mountinfo` 挂载点、若该服务器托管 Compose 且目标位于受管目录则按已绑定 Engine 复查无存活容器/本地卷引用该路径（冲突或无法核实时记录/返回 `conflict` 或拒绝并保留目标）；
       5. 复查全部通过后执行单文件删除或目录递归删除：明确回执记 `deleted`；传输超时或回执不明记 `unknown`，执行失败记 `failed`，绝不自动重试；在本地持久化 `last_delete_result` 与 `last_delete_at` 并返回完整目标记录。
  2. 核对 `internal/server/repository.go`：验证无工作负载且无活跃任务、仅剩映射目标历史时允许修改 `managed_root` 与 `DELETE /servers/{id}`（级联清理本地历史，不动远端），并在 `internal/server/service_test.go` 补充回归测试。
  3. 编写完备单测与模拟测试覆盖全部准入拒绝、父子路径冲突、`deleted` vs `absent` vs `unknown` 回执与同服务器在途 `deploy` 互斥。

### T7：HTTP API 路由、严格解码与结构化错误码映射

- **对应需求**：`WKL-08`, `WKL-06`, `TSK-01`, `SYS-03` ｜ **对应验收**：`AT-02`, `AT-15`, `AT-16`, `SEC-05`
- **合同依据**：[API 协议规范 §3 & §4.2.2 & §4.5 & §4.6](../../spec/api-protocol-spec.md#422-独立映射目标里程碑-m5)、[前端对接说明](../../../.agents/frontend-integration.md)
- **具体内容**：
  1. 新建 `internal/api/mapping_targets.go` 并在 `internal/api/router.go` 的 `RegisterSystemdRoutes` 注册 3 个端点：
     - `GET /api/v1/servers/{id}/mapping-targets`（严格空查询、空正文，鉴权失败 `401`）；
     - `DELETE /api/v1/servers/{id}/mapping-targets/{target_id}`（严格空查询、严格 JSON 解码 `{"confirm_target_path":"..."}`，返回 `200 {"data": <MappingTarget>}`）；
     - `DELETE /api/v1/servers/{id}/mapping-targets/{target_id}/record`（严格空查询、空正文，返回 `200 {"data":{"deleted":true}}`）。
  2. 核对 `internal/api/workloads.go` 与 `internal/api/tasks.go`：透传 `data_mappings`、`sync_failure_stage` 与 `mapping_results`，验证 `DisallowUnknownFields` 拒绝 `data_mappings_json` 及 `"data_mappings": null`。
  3. 编写 `internal/api/m5_mapping_test.go` 端到端 HTTP 集成测试，完整覆盖 `AT-02`（三端点鉴权）、`AT-15`、`AT-16` 与 `SEC-05` 的所有 HTTP 状态码、`details.reason` 与 `paths[]` 断言。

### T8：全量本地回归、竞态检查、跨平台构建与独立双轴审查

- **对应需求**：`M4` 回归 + `WKL-08`, `NFR-01`–`NFR-03` ｜ **对应验收**：`M4` 回归 + `AT-15`, `AT-16`, `AR-05`, `SEC-05`
- **具体内容**：
  1. 基于最终代码执行全套自动化验证并核实退出码与输出：
     - `go test ./... -count=1`
     - `go test -race ./... -count=1`
     - `go vet ./...`
     - `go build ./cmd/stackpier`
     - `CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build ./cmd/stackpier`
  2. 按 [code-review/SKILL.md](../../../.agents/skills/code-review/SKILL.md) 对 `main...HEAD` 全量 diff 做只读双轴审查（Standards 轴 + Spec 轴），清零所有 `blocking` 及需要处理的 `important` 问题后重跑全部检查。

### T9：授权隔离 Linux 实机联调验收与收尾文档同步

- **对应需求**：`WKL-08`, `WKL-01`–`WKL-04`, `NFR-01`–`NFR-03` ｜ **对应验收**：`AT-11`, `AT-15`, `AT-16`, `SEC-04`, `SEC-05`
- **合同依据**：[验收与测试规范 §1.1 & §2 & §3.2](../../acceptance/acceptance-spec.md#32-各里程碑最小必过集合)
- **具体内容**：
  1. 在明确授权的隔离测试 Linux 主机与独立测试资源上逐项实测并记录证据：
     - 非 `root` + `use_sudo = true` 下 `data_mappings` 同步：本地跟随软链、保留源权限位、`run_user` 属主生效、成功与失败路径均清理 `/tmp/stackpier-stage-*`；
     - 目录镜像补齐、覆盖、保留空子目录、删除远端独有项、保留兄弟目录与空源目录清空；
     - 保目标差集卸载（验证删除受管产物与运行期自建文件、保留映射目标及父目录；验证保留子树挂载点不阻断卸载 vs 待删区域挂载点阻断卸载）；
     - 同 `slug` 残留目录拦截及清理后恢复；
     - `docker_compose` 负载结合 `data_mappings` 同步与宿主机外部自管 bind 挂载（验证不再触发 `unsafe_bind_source` 且不进入 Docker 卷清单或卸载清理）；
     - 远端内容删除（`confirm_target_path`、递归删除目录、`deleted`/`absent` 区分）与删除历史记录分离。
  2. 记录验证证据：参考 `M4` 留档模式编写本地隔离验证与 Linux 实机验证记录，核对正式文档与实际实现 100% 一致；更新 [frontend-integration.md](../../../.agents/frontend-integration.md) 将 `M5` 路由标记更新为已实现状态，并按[规范维护](../../documentation.md#文档分层与过程稿)删除本计划过程稿 `docs/drafts/plans/m5-workload-data-mappings.md`。

---

## 5. 验证门禁与收尾清单

- [ ] `go test ./... -count=1` 全部通过，无跳过核心回归，工作区无测试残留文件；
- [ ] `go test -race ./... -count=1` 零数据竞争；
- [ ] `go vet ./...` 零告警；
- [ ] 本地构建与 `CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build ./cmd/stackpier` 均通过；
- [ ] `AT-15`、`AT-16`、`SEC-05` 及修订后的 `AT-11` 全部自动化与 Linux 实机对照通过，且无[验收与测试规范 §3.1](../../acceptance/acceptance-spec.md#31-阻断级缺陷任意里程碑出现即判定不通过)所列阻断级缺陷；
- [ ] 正式主题文档与 [frontend-integration.md](../../../.agents/frontend-integration.md) 已同步至最终实现状态，并已清理本实现计划过程稿；
- [ ] 合并前整理提交并按[强制完成门](../../../AGENTS.md#强制完成门)完成分支核验与收尾（不自动 push）。
