# M7 零配置脚本备份重构：阶段 2–4 分切片实施计划

> **过程稿声明**：本文件为单次重构任务的实施计划过程稿，所有正式契约以 `docs/` 正式主题文档为准（[产品 §4.9](../../product/product-design.md#49-m7-备份管理)、[架构 §9.3](../../architecture/architecture-design.md#93-m7-备份管理)、[HTTP §4.9](../../spec/api-protocol-spec.md#49-m7-备份管理接口)、[数据模型 §5.4](../../spec/data-model-spec.md#54-m7-业务备份)、[远端运行时 §3.7](../../spec/remote-runtime-spec.md#37-m7-备份与首次恢复)、[验收 §4.6](../../acceptance/acceptance-spec.md#46-m7-备份管理)）。对应代码完成验收且长期变动同步回正式文档后，删除本文件。

关联 Issue：[#8 重构 M7 备份设计：移除 stackpier-backup.json，统一为 backup.sh + 管理机配置](https://github.com/kongshan4219/stackpier/issues/8)

## 总览与阶段依赖

```text
阶段 1（已完成）: 正式规范同步与本实施计划
    ↓ 确认后启动
阶段 2: 切片 2A（Schema v9 + 只读冻结切换）→ 切片 2B（精简旧模型 + 模板配置与版本审批）
    ↓
阶段 3: 切片 3A（纯 Go 无 Python 三步远端执行器）→ 切片 3B（编排/批次/续取重构）→ 切片 3C（四步恢复与无 Python systemd/binary/timer 恢复链路）
    ↓
阶段 4: 切片 4A（HTTP API 与装配）→ 切片 4B（Web UI）→ 切片 4C（全量验证、无 Python Debian 双身份实机验收与收尾）
```

**全局不变量**：
- 零配置文件（`stackpier-backup.json`、`paths`/`program`/ELF、`outputs[]`、`format_id`/`format_version`、`mysql-full-sql`、`content_mode` 彻底移除）。
- 无 Python 边界：本次保证备份/恢复三步执行器与 `systemd`/`binary`/`timer` 恢复链路完全无 Python；M6 Compose 部署引擎（`project_compose.py` / `project_restore.py`）去 Python 留待后续 Issue。
- 每个切片完成后保持 `go test` / `go vet` 通过，独立创建本地提交。

---

## 阶段 2 — 存储 Schema、只读冻结切换与精简旧模型

覆盖需求：`SYS-08`、`SYS-09`、`ART-06`
覆盖验收：`AT-26`、`AT-30`、`AR-11`、`SEC-07`、`SEC-08`

### 切片 2A：SQLite `schema_version=9` 迁移与旧 M7 只读冻结切换引擎

- **改动 / 新增文件**：
  - 新增 `internal/store/backup_v2.sql`：定义 `backup_system_state`、`backup_template_configs`、`backup_template_approvals`，以及升级至 `schema_version=9` 的表结构变更（`workload_backups` 移除 `method_id`/`format`/`format_version`/`content_mode` 并新增 `archive_digest`/`entry_count`；`backup_restores` 移除 `restore_profile_id`/`profile_json`/`cleaned_at` 并新增 `restore_mode`/`extract_subdir`/`approval_digest`/`systemd_unit`；`backup_attempts` 新增 `systemd_unit`；升级检测旧 M7 数据时置 `backup_system_state.mode='frozen_legacy'` 并停用旧计划）。
  - 修改 `internal/store/generation.go`：将 `backup_v2.sql` 加入 `m6Schemas`（推进至 `schema_version=9`），确保全新安装直接 `v2_active`、旧库 `6–8` 顺序迁移且事务失败回滚。
  - 修改 `internal/updater/backup_linux.go` 与 `internal/updater/backup_guard.go`：`supportsBackups` 与 schema 校验兼容 `schema_version=9`，保持 `backup_generation_unsupported` 回滚阻止逻辑。
  - 新增 `internal/backup/freeze.go`、`internal/backup/freeze_test.go`：实现冻结态读取、显式切换预览（汇总旧计划/旧记录/旧归档路径，明确不删除旧归档文件）、显式切换执行（核验 `confirm_token`、`confirm_exported=true`、`confirm_phrase="SWITCH_TO_V2"` 后清理旧索引元数据并置 `mode='v2_active'`，保留旧归档文件），以及冻结态写保护辅助函数。
  - 新增 `internal/store/m7_v2_upgrade_test.go`：覆盖 `schema_version` 6/7/8 → 9 迁移、无旧数据直接 `v2_active`、有旧数据自动 `frozen_legacy` 且停用全部旧计划、重启保持冻结、显式切换后 `v2_active` 与迁移失败回滚。
- **Schema / API 变更点**：
  - `stackpier_metadata`: `format_generation='M6'`, `schema_version=9`。
  - 业务库 `store.json`: `format_version=2`。
  - `backup_system_state`: 单行状态机（`v2_active` / `frozen_legacy`）。
- **测试项**：
  - `TestM7V2FreshInstallActive`、`TestM7V2UpgradeFreezesLegacyData`、`TestM7V2UpgradeEmptyLegacyActive`、`TestM7V2MigrationRollback`、`TestFreezeSwitchRequiresExplicitConfirmation`、`TestFreezePreservesLegacyArchives`。
- **验证命令**：
  ```bash
  go test ./internal/store ./internal/updater ./internal/backup -count=1 -run 'M7V2|Freeze|BackupGuard'
  go vet ./internal/store ./internal/updater ./internal/backup
  ```

### 切片 2B：精简旧模型、模板级配置与版本级审批

- **删除文件**：
  - `internal/backup/definition.go`
  - `internal/backup/definition_test.go`
  - `internal/backup/program.go`
  - `internal/workload/disaster.go`
- **新增文件**：
  - `internal/backup/template_config.go`：实现 `backup_template_configs` 读写（`run_as`、`requires_running`、`container_access`、`env_names`、`timeout_sec` 默认 `600`、`max_bytes` 默认 `1 GiB`，受全局 `backup_limits` 约束）、高危环境变量黑名单校验（`STACKPIER_*`、`LD_*`、`DOCKER_*`、`COMPOSE_*`、`PYTHON*`、`PATH`、`HOME`、`USER`、`LOGNAME`、`SHELL`、`IFS`、`ENV`、`BASH_ENV`、`CDPATH`、`TMPDIR`、`PERL*`、`RUBY*`、`NODE_OPTIONS`）、根目录 `backup.sh`/`restore.sh` 存在性与安全属性检查（普通文件、非链接、无组/其他写位）、`security_config_digest` 计算（覆盖全模板文件摘要 + `run_as` + `container_access` + 排序后 `env_names`；排除 `timeout_sec`/`max_bytes`/`requires_running`），以及 `backup_template_approvals` 审批写入与校验。
  - `internal/backup/template_config_test.go`：覆盖黑名单拦截、全局上限约束、敏感变更触发重审、运维调优不触发重审、脚本缺失/软链/可写拒绝。
- **修改文件**：
  - `internal/backup/plan.go`、`plan_test.go`、`plan_rules_test.go`：移除 `method_id`、`content_mode` 及方法级授权，接入模板级审批核验。
  - `internal/backup/library.go`、`library_types.go`、`library_index.go`、`library_journal.go`、`library_publish.go`、`library_management.go`、`library_operation.go`、`library_files.go`：统一单一归档模型（`manifest.json` + `archive.tar.gz`，移除 `deployment/`、`content_mode`、`format_id`/`format_version`），推进 `format_version=2`，保留 `.staging/`、`journal/`、校验/保护/删除/引用逻辑。
  - `internal/backup/import.go`、`import_test.go`：移除 `format_id`/`format_version`，仅绑定 `template_id` 与 `version`。
  - `internal/backup/archive.go`、`archive_test.go`、`archive_recovery_test.go`、`retention.go`、`retention_test.go`、`restore_guard.go`、`restore_guard_test.go`：适配新列与单一归档。
  - 更新 `internal/backup/library_*_test.go`：适配新 Schema 与 `format_version=2`。
- **测试项**：
  - 模板配置校验与审批变更矩阵测试；环境变量黑名单全覆盖测试；单一归档发布/索引/导入/保留/保护/删除回归测试。
- **验证命令**：
  ```bash
  go test ./internal/backup -count=1
  go test -race ./internal/backup -count=1
  go vet ./internal/backup
  ```

---

## 阶段 3 — 纯 Go 无 Python 远端三步执行器与编排/恢复重构

覆盖需求：`WKL-12`、`WKL-13`、`TSK-04`、`NFR-01`、`NFR-02`、`NFR-03`
覆盖验收：`AT-26`、`AT-27`、`AT-28`、`AT-29`、`AR-09`、`AR-10`、`SEC-07`、`SEC-08`

### 切片 3A：纯 Go SSH/SFTP + 系统级 `systemd-run` 三步远端执行器

- **删除文件**：
  - `internal/workload/driver/backup_remote.py`
  - `internal/workload/driver/backup_remote_test.py`
- **修改文件**：
  - `internal/workload/driver/backup.go`：彻底移除 `//go:embed backup_remote.py`、`ExecDuplex` 六步协议与 Python 依赖；改用控制端 Go + SSH/SFTP + 系统级 `systemd-run`（`root` 或 `sudo -n` 发起，`User=<run_as>`、`WorkingDirectory=<STACKPIER_PROJECT_DIR>`、`RuntimeMaxSec=<timeout_sec>`、`KillMode=control-group`、`TimeoutStopSec=15`、`EnvironmentFile=<0600 文件>`，不传 `--collect`），实现三类远端能力：
    1. `StartAndSealExport`（导出并封存）：预检身份/`release.json`/模板摘要/`backup.sh` 权限/`requires_running`/Timer 互斥/空间 → 写意图与 `0600` 环境文件 → 在 `run_as` 上下文运行 `backup.sh` 并检查导出目录非空、拦截路径穿越/软硬链/设备/FIFO/套接字/超限后打包生成 `archive.tar.gz` 与 `receipt.json`。
    2. `QueryAndFetchExport`（查询与取回）：查询瞬态 unit 状态与 `receipt.json`（`running`/`sealed`/`failed`/`unknown`），`sealed` 时经 SFTP/受控流取回并支持断线续取，不重跑脚本；管理机侧二次全量安全校验（路径穿越、绝对路径、软硬链、特殊文件、大小、解压膨胀、条目数、SHA-256）。
    3. `AckAndCleanupExport`（确认清理）：仅在入库成功（或失败确认进程停止且无封存）后 `systemctl stop/reset-failed` 并删除 `<attempt_id>` 目录与空 `backup/` 父目录。
  - `internal/workload/driver/backup_test.go`：用进程内 SSH/SFTP 模拟对端与伪造 `systemd-run` 测试双身份（`root` 与非 `root + sudo -n`）、超时属性、空产物拒收、非零退出、软硬链/穿越/FIFO/超限双重拦截、断线续取、环境黑名单与 `container_access=false` 不注入 `STACKPIER_COMPOSE_PROJECT`。
  - `internal/workload/driver/project_systemd_go.go`、`internal/workload/driver/project_remote.py`：兼容新版 `backup/` 暂存目录与 `state/restore.json` 盘点，活动/未取回暂存阻断卸载与整机删除。
  - `scripts/check-no-python-runtime.sh`：从 `allowed_python_files` 中**永久移除** `internal/workload/driver/backup_remote.py`。
- **协议变更点**：
  - 移除 `ExecDuplex` 六步帧协议（`begin/status/manifest/fetch/ack/discard`）。
  - 固化瞬态单元命名 `stackpier-bk-<attempt_id>.service` 与 `stackpier-rs-<restore_id>.service`。
- **测试项**：
  - 三步执行器全状态路径；`root` 与 `sudo -n` 命令生成与权限校验；归档安全解包/扫描恶意夹具；`check-no-python-runtime.sh` 守卫通过。
- **验证命令**：
  ```bash
  go test ./internal/workload/driver -count=1
  go test -race ./internal/workload/driver -count=1
  bash scripts/check-no-python-runtime.sh
  ```

### 切片 3B：编排调度、三步批次状态机与续取收尾重构

- **修改文件**：
  - `internal/backup/protocol.go`、`coordinator.go`、`batch.go`、`finalize.go`、`retry.go`、`triggers.go`：对接 3A 三步接口与 `systemd_unit` 字段；派发前重核 `(template_id, deployed_version, security_config_digest)` 审批及 `backup_system_state.mode == 'v2_active'`；断线/重启后从 `sealed` 直接续取而不重跑脚本；保留多实例分组串行/并行、前置依赖、失败 `continue`/`stop`、同服务器互斥、错过补跑、保留清理、副本同步与 Webhook 通知。
  - `internal/workload/backup_run.go`、`backup_source.go`：移除旧 `method_id`/`content_mode`/`format_id`/`EnvSHA` 耦合，对接模板配置/版本审批与三步执行器；`backup_publications` 仅向白名单 `env_names` 提供值。
  - 更新 `internal/backup/coordinator_test.go`、`coordinator_recovery_test.go`、`notify_test.go` 与 `internal/workload/backup_schema_test.go`。
- **测试项**：
  - 并发上限 `1` 与多线程无自锁；同批/跨批同机互斥；依赖跳过与 `stop` 策略；封存后断线续取脚本执行计数严格为 `1`；入库前不删远端、入库后清理失败不回滚本地；审批变更仅暂停受影响成员、运维调优不暂停；Webhook 独立失败记账。
- **验证命令**：
  ```bash
  go test ./internal/backup ./internal/workload -count=1
  go test -race ./internal/backup ./internal/workload -count=1
  go vet ./internal/backup ./internal/workload
  ```

### 切片 3C：四步严格恢复链路、`restore.sh` 与无 `restore.sh` 安全解压

- **修改文件**：
  - `internal/workload/initial_backup.go`、`project_admission.go`、`project_plan.go`、`project_run.go`、`restore_run.go`、`restore_actions.go`：
    - 取消 `restore_profile_id`、`config_source=disaster` 与 MySQL `sql/all_databases.sql` 专用清理逻辑。
    - 实现 `restore_mode`（`script` | `extract`）与 `extract_subdir` 校验（非空、相对路径、禁 `..`/绝对路径/特殊字符、工作负载项目目录内不存在的空子目录）。
    - 严格按四步执行：① 部署模板文件（不启动）→ ② SFTP 上传并校验归档 → ③ 执行 `restore.sh`（对称环境 + 系统级 `systemd-run`，Compose `container_access=true` 允许临时容器，失败仅清理本次 `STACKPIER_COMPOSE_PROJECT` 残留容器与网络、绝不触碰外部卷）或安全解压（默认工作负载运行用户、`0700`、普通文件去执行位）→ ④ 成功后按部署配置启动服务。
    - 失败或中断转 `failed`/`needs_review`，禁止自动重跑或覆盖数据。
  - `internal/workload/driver/project_systemd_restore_go.go`、`project_compose.go`、`project_remote.go`：确保 `systemd`/`binary`/`timer` 四步恢复链路完全无 Python；实现 Compose 失败时仅清理本次 `STACKPIER_COMPOSE_PROJECT` 残留容器与网络（不删外部卷/已有资源）；实现安全解压的二次条目安全检查、属主、`0700` 与去执行位。
  - 更新 `internal/workload/lifecycle_restore_test.go`、`project_plan_test.go`、`project_compose_run_test.go`。
- **测试项**：
  - 四步顺序断言（第 3 步完成前绝不启动服务）；`restore.sh` 与 `backup.sh` 环境变量和权限对称性；Compose `container_access=true` 失败仅清理本次项目残留容器/网络且外部卷不受影响；无 `restore.sh` 安全解压拒绝 `../escape`/绝对路径/已存在目录/软硬链/设备/FIFO/超限并验证 `0700` + 去执行位；中断或失败不重跑。
- **验证命令**：
  ```bash
  go test ./internal/workload/... -count=1
  go test -race ./internal/workload/... -count=1
  go vet ./internal/workload/...
  ```

---

## 阶段 4 — HTTP API、Web UI 与无 Python Debian 双身份实机验收

覆盖需求：`SYS-08`、`SYS-09`、`ART-06`、`WKL-12`、`WKL-13`、`TSK-04`、`NFR-01`–`NFR-03`
覆盖验收：`AT-26`–`AT-30`、`AR-09`–`AR-11`、`SEC-07`、`SEC-08`

### 切片 4A：HTTP API、路由守卫与装配层改造

- **修改文件**：
  - `internal/api/router.go`、`backup_requests.go`：注册新端点、对 `frozen_legacy` 模式下所有写入/执行请求统一返回 `409 CONFLICT`（`reason=backup_legacy_frozen`），保留旧记录查询与下载导出。
  - `internal/api/backup_workload.go`：
    - 移除 `backup-definition` 三个旧端点、`template-preview`/`recover-template` 及 MySQL 专用 `restore/cleanup-preview`/`restore/cleanup`。
    - 新增 `GET /backup-system/status`、`POST /backup-system/switch-v2/preview`、`POST /backup-system/switch-v2`。
    - 新增 `GET/PUT /project-templates/{template_id}/backup-config`、`POST /project-templates/{template_id}/versions/{version}/backup-approval/preview`、`POST /project-templates/{template_id}/versions/{version}/backup-approval`。
    - 更新 `GET /workloads/{id}/backup-options`、`GET /workload-backups/{id}/restore-options`、`GET /workloads/{id}/restore`、`POST /workloads/{id}/restore/verification`。
  - `internal/api/backup_plan.go`、`backup_library.go`、`project_workloads.go`、`updates.go`：移除 `method_id`/`content_mode`/`format_id`/`format_version`/`restore_profile_id`/`config_source=disaster`/`scope=package`；`POST /workloads` 接入新 `initial_backup` 结构；`deploy-preview` 返回四步 `restore` 区块。
  - `cmd/stackpier/main.go`：装配冻结态守卫、新模板配置/审批依赖与三步执行器回调。
  - 更新 `internal/api/backup_*_test.go`（`backup_library_test.go`、`backup_library_recovery_test.go`、`backup_requests_test.go`、`backup_requests_recovery_test.go`、`backup_server_test.go`、`backup_upgrade_test.go`、`backup_workload_test.go`、`backup_workload_run_test.go`）。
- **API 变更点**：严格对齐[HTTP §4.9](../../spec/api-protocol-spec.md#49-m7-备份管理接口)与新错误原因（`backup_legacy_frozen`、`approval_required`、`approval_stale`、`script_missing`、`env_forbidden`、`empty_backup`）。
- **测试项**：
  - 全新端点鉴权与封包格式；幂等键重放与不匹配 `409`；冻结态读通写阻与显式切换流程；高危环境变量 `400 env_forbidden`；版本审批与调优差异；无 `restore.sh` 非法 `extract_subdir` 拒绝；不兼容旧快照手动回滚 `409 backup_generation_unsupported`。
- **验证命令**：
  ```bash
  go test ./internal/api ./cmd/stackpier -count=1
  go test -race ./internal/api -count=1
  go vet ./...
  ```

### 切片 4B：Web 控制台 UI 与前端测试改造

- **修改文件**：
  - `web/src/types.ts`、`web/src/api.ts`、`web/src/demo.ts`：对齐新版 DTO、移除旧 `method_id`/`content_mode`/`format_id`/`restore_profile_id`/`scope=package` 类型与调用。
  - `web/src/backups.tsx`：接入 `GET /backup-system/status`、冻结态常驻横幅与显式切换确认弹窗（勾选已导出 + 输入 `SWITCH_TO_V2`）；按计划/批次/记录/存储设置组织。
  - `web/src/projects.tsx`：新增模板「备份配置与审批」表单（`run_as`、`requires_running`、`container_access`、`env_names`、`timeout_sec`、`max_bytes`）及版本审批预览/确认按钮；明确区分安全变更触发重审与运维调优免重审。
  - `web/src/backup-plans.tsx`、`backup-plan-editor.tsx`、`backup-batches.tsx`、`backup-records.tsx`、`backup-import.tsx`、`backup-workload.tsx`、`backup-common.tsx`：去除旧方法/模式/格式选择器，展示 `systemd_unit`、脚本存在状态、审批状态、明文风险提示与目的地。
  - `web/src/backup-restore.tsx`、`web/src/instance-editor.tsx`：重写「初始数据」四步恢复向导（`restore_mode="script"` 与无 `restore.sh` 的下载或显式相对子目录 `extract_subdir` 安全解压）；展示四步状态，移除 MySQL SQL 专用清理入口。
  - 更新 `web/test/frontend/` 下对应 Vitest 测试。
- **测试项**：
  - 冻结态禁用写按钮与切换确认交互；模板配置敏感变更重审提示；`initial_backup` 双模式校验（禁 `..`/绝对路径）；明文风险与无加密入口；失败/中断不自动重发。
- **验证命令**：
  ```bash
  cd web && npm test && npm run build
  ```

### 切片 4C：全量构建检查、无 Python Debian 双身份实机验收与收尾

- **验证命令（开发机）**：
  ```bash
  bash scripts/check-no-python-runtime.sh
  go test ./... -count=1
  go test -race ./...
  go test -tags webui ./... -count=1
  go vet ./...
  CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -tags webui -o bin/stackpier-linux-amd64 ./cmd/stackpier
  cd web && npm test && npm run build
  ```
- **无 Python Debian 双身份实机验收矩阵**（分别以 **`root`** 与 **非 `root + sudo -n`** 执行，确认环境无 `python3`）：
  1. 多实例编排备份（分组串行/并行、前置依赖、同机互斥、`continue`/`stop`）。
  2. 归档取回入库与入库后远端暂存及瞬态单元清理。
  3. 断线续取验证（封存后断 SSH 重连，脚本执行计数严格为 `1`）。
  4. 脚本非零退出、`$STACKPIER_BACKUP_DIR` 为空拒收、超时 `RuntimeMaxSec` + `KillMode=control-group` 整树强杀。
  5. 安全拦截（路径穿越、软硬链接、设备/FIFO、归档与解压超限、高危环境变量黑名单、未开 `container_access` 不注入项目名）。
  6. 模板版本或安全配置变更强制重审；调优项变更免重审。
  7. 新建实例四步恢复：`restore.sh` 脚本恢复（含 Compose `container_access=true` 临时容器及失败仅清理本次 `STACKPIER_COMPOSE_PROJECT` 残留容器与网络、外部卷完好）与无 `restore.sh` 下载/指定空相对子目录安全解压（验证 `0700` 与去执行位）。
  8. 恢复中断/失败不自动重跑或覆盖数据。
  9. 旧 M7 数据升级自动进入 `frozen_legacy`（停旧计划、禁新备份、保留旧记录查询与下载导出、旧归档未删）与显式切换至 `v2_active`。
- **收尾**：
  - 将无 Python Debian 双身份实测结果与构建/浏览器证据补录进 `docs/acceptance/m7-final-verification.md`。
  - 核对正式文档与实现完全一致后，删除本过程稿 `docs/drafts/plans/m7-script-backup-refactor.md` 并更新 `docs/README.md`。
