# StackPier 数据模型与配置规范

> 当前产品以 M6 目录模板、M7 备份恢复及后续有效合同为准。早期 M3/M5 单文件成品、数据映射、服务器卷清单/删卷及相关 API/验收编号仅供历史追溯，不能作为当前实现要求；生产入口已退役。目标机连接仅支持 root SSH（UID 0），历史 sudo 正向场景不再适用。Compose 两种卸载均保留 Docker 卷及外部挂载来源。


> 定义 JSON 配置文件格式、SQLite 运行参数与迁移表、核心数据表 Schema、状态枚举流转及本地数据目录文件布局。

本文属于规范层（`docs/spec/`），只定义持久化结构与配置格式。产品行为见[产品设计](../product/product-design.md)；存储并发与状态所有权见[系统架构设计](../architecture/architecture-design.md)；HTTP DTO 见[API 协议规范](api-protocol-spec.md)；术语见[术语表](../glossary.md)。

## 目录

- [1. JSON 配置文件格式](#1-json-配置文件格式)
- [2. SQLite 运行参数与迁移约定](#2-sqlite-运行参数与迁移约定)
- [3. 数据表 Schema](#3-数据表-schema)
- [4. 状态枚举与流转规则](#4-状态枚举与流转规则)
- [5. 本地数据目录文件布局](#5-本地数据目录文件布局)
  - [5.3 M6 项目与版本](#53-m6-项目与版本)
  - [5.4 M7 业务备份](#54-m7-业务备份)
  - [5.5 M8 证书与凭据](#55-m8-证书与凭据)
  - [5.6 M9 服务器证书同步](#56-m9-服务器证书同步)
- [6. 待评审事项](#6-待评审事项)

---

## 1. JSON 配置文件格式

服务使用唯一固定位置的 JSON 配置文件：**构建后的二进制可执行文件同目录下的 `config.json`**（不提供命令行 `-config` 标志与环境变量覆盖；自动化测试仅通过 Go 内部函数参数注入临时路径隔离）。

- **缺省自动创建**：当二进制同目录不存在 `config.json` 时，服务自动创建该文件（文件权限 `0600`）并写入全部默认值，其中 `master_key` 自动生成 **32 字节随机十六进制字符串**（64 位小写 hex），随后正常完成主密钥同步与启动；启动日志仅提示已生成的配置文件路径，严禁打印 `master_key` 明文。
- **相对路径基准**：配置中的 `data_dir` 与 `db_path` 若为相对路径，统一相对于 `config.json` 所在目录解析，避免因进程当前工作目录不同导致数据分散。

### 1.1 配置字段

| 字段 | 类型 | 必填 | 默认值 | 校验规则 |
| --- | --- | --- | --- | --- |
| `listen_addr` | `string` | 否 | `":8080"` | TCP 监听地址，支持 `host:port`、`:port` 和 `[IPv6]:port`。修改后重启生效。Linux 安装器首次配置从 `127.0.0.1:8080` 起选择可用端口，安装器健康检查使用固定端口（1–65535） |
| `data_dir` | `string` | 否 | `"./data"` | 非空目录路径，启动按需创建 |
| `db_path` | `string` | 否 | `<data_dir>/stackpier.db` | 非空 SQLite 文件路径 |
| `master_key` | `string` | **是** | 首次自动生成 32 字节随机 hex | 去首尾空白后必须非空（人工清空或置为空白时拒绝启动；不足 16 个 Unicode 码点的既有密钥仍可启动，记录不含密钥内容的轮换警告；启动时单向同步到 SQLite） |
| `artifact_dir` | `string` | 否 | M6 为 `<data_dir>/artifacts/` | M6 新增，可独立设置项目模板存储根目录。存储与备份见 §5.3 |
| `max_artifact_size_bytes` | `int64` | 否 | M0–M5 为 `268435456`，M6 为 `1073741824`（1 GiB） | `>= 1024`。M6 限制单次 Web 上传的文件内容总字节数，无额外单文件上限，不计历史快照，不限制管理机扫描 |
| `monitor_default_interval_sec` | `int` | 否 | `30`（已确认） | `>= 5` |
| `monitor_retention_days` | `int` | 否 | `7`（已确认） | `>= 1` |
| `probe_timeout_sec` | `int` | 否 | `10` | `>= 1`；同步服务器探测最多使用 10 秒，并遵守调用方更早的截止时间 |
| `deploy_timeout_sec` | `int` | 否 | M6 为 `1800` | `>= 1`。全局部署执行时限，单位为秒。含文件传输、镜像构建与拉取，期望运行的 Compose 部署另计就绪等待时间。 |
| `compose_wait_timeout_sec` | `int` | 否 | M6 为 `120` | `>= 1`。仅用于期望运行的 Compose 部署，单位为秒。管理机全局配置，不提供工作负载级覆盖。详见[远端运行时 §3.6](remote-runtime-spec.md#36-m6-目录成品运行时) |
| `task_max_concurrency` | `int` | 否 | `4` | `>= 1` |
| `task_output_max_bytes` | `int` | 否 | `524288`（512 KiB） | `>= 4096` |
| `workload_backup_dir` | `string` | 否 | `"/opt/stackpier-server/workload-backups"` | 必填主备份目录，独立的绝对路径，目录约束见 [§5.4](#54-m7-业务备份) |
| `backup_independent_dir` | `string` | 否 | `""` | 可选独立备份目录；留空进入单盘模式，非空须为非重叠绝对路径，优先写入归档并仅保留每工作负载最新有效恢复点 |
| `backup_independent_mount_point` | `string` | 否 | `""` | 独立备份目录可选挂载点校验 |
| `backup_independent_expected_device` | `string` | 否 | `""` | 独立备份目录可选设备校验（配置挂载点时必填） |
| `backup_independent_min_free_bytes` | `int64` | 否 | `0`（沿用 `backup_limits.min_free_bytes`） | 独立备份目录最低保留空间，`>= 0` |
| `backup_destinations` | `array` | 否 | `[]` | 兼容保留的旧版外部副本目的地（升级后按只读历史库处理），见 §5.4 |
| `backup_webhooks` | `array` | 否 | `[]` | 预配置 HTTPS 通知目的地，见 §5.4，M8 按 ID 复用，见 §5.5 |
| `backup_limits` | `object` | 否 | 见 §5.4 | 只覆盖显式指定的上限（含 `archive_timeout_sec` 默认 `3600`），省略项使用默认值 |

- 用户显式将数值字段写为 `0` 或负数时，必须按非法值报错拒绝启动，不得静默回退为默认值。
- 配置文件摘要打日志时，`master_key` 必须替换为 `[REDACTED]`。

---

## 2. SQLite 运行参数与迁移约定

M0–M5 的迁移脚本与连接标记仅适用于原有数据库。M6 使用独立基线，须先通过[数据库识别与初始化](#数据库识别与初始化)，再为已确认兼容的数据库设置运行参数。

- **驱动（已确认）**：使用纯 Go 驱动 `modernc.org/sqlite`，零 CGO 依赖。
- **连接与 PRAGMA 参数**：
  - `PRAGMA journal_mode = WAL;`
  - `PRAGMA foreign_keys = ON;`
  - `PRAGMA busy_timeout = 5000;`
  - 写连接限制为单写并发（如 `db.SetMaxOpenConns(1)`、`db.SetMaxIdleConns(1)`），防止多 goroutine 并发写触发 `SQLITE_BUSY`。
- **嵌入式顺序迁移**：
  - 迁移文件存放于 `internal/store/migrations/`（如 `001_init.sql`、`002_servers.sql`、`003_metric_samples.sql`），经 `//go:embed` 嵌入二进制；
  - 由 `schema_migrations(version TEXT PRIMARY KEY, applied_at TEXT NOT NULL)` 跟踪已执行版本；
  - 启动时按文件名升序在事务内幂等应用未执行脚本，重复打开数据库不报错。
  - 自 `011_compose_volume_evidence.sql` 起，每条新版写连接（含重连）须声明连接私有的 `temp.stackpier_writer_011` 标记。库内触发器拒绝无该标记的连接创建、修改、删除 Compose 工作负载，以及受理或领取其任务（包括升级前已排队的任务）。旧程序不知道新版迁移号，单靠 `schema_migrations` 不能提供降级写保护。标记用于版本兼容，不是抵抗拥有数据库写权限者的安全边界；降级运行应恢复升级前一致备份。
  - `012_docker_volume_inventory.sql` 顺序追加，不修改 `011`。新版物理写连接同时设置 `temp.stackpier_writer_011` 与 `temp.stackpier_writer_012`（含重连）。只有 `011` 标记的旧连接即使升级前已准备好语句，升级后也不能增改删 Compose 工作负载、受理或领取其任务、准备或确认其部署尝试，或删除仍有卷历史/角色的服务器。升级不创建挂载观测，不恢复任何旧卸载清单。
  - `013_compose_deployed_mounts.sql` 追加最近成功部署的实际卷挂载表。普通卷历史仍可刷新，但不作为匿名卷控制回执。升级不改变已有卷记录，也不为旧部署补造回执。
  - `014_workload_data_mappings.sql`（里程碑 `M5`）顺序追加，不修改 `011`–`013`。新版物理写连接同时设置 `temp.stackpier_writer_011`、`temp.stackpier_writer_012` 与 `temp.stackpier_writer_014`（含重连）。库内触发器拒绝未声明 `temp.stackpier_writer_014` 的旧版写连接创建、修改、删除带 `data_mappings` 的工作负载，受理或领取其任务，或删除映射目标历史，防止旧程序绕过保目标差集卸载、同 `slug` 残留保护与映射清理约束。升级将既有工作负载的 `data_mappings_json` 默认置为 `'{}'`，不回造任何映射目标记录。
  - `015_mapping_deletion_evidence.sql` 增加 `workloads.deployed_config_paths_json`。升级时仅对 `deployed_revision > 0` 且 `config_revision = deployed_revision` 的 `binary` 回填可确认的配置路径，已部署但有待发布修改的记录保留 `NULL`。旧写连接推进部署修订而路径列值未变时，触发器将其置为 `NULL`。新表 `compose_engine_history` 从已有工作负载绑定、卷起点、部署尝试、卷清单和角色回填 Engine 身份，后续绑定继续登记。更新、删除历史及删除仍有此历史的服务器沿用 `014` 写连接标记。
  - `015` 的路径回填依赖旧 `config_files` 符合工作负载校验规则。若历史数组元素缺少 `path` 或类型异常，当前迁移可能产生空数组或执行失败；这类记录的空数组不能证明旧部署没有配置文件。

---

## 3. 数据表 Schema

服务器、工作负载、成品、任务、Docker 卷清单记录及映射目标的 `id` 由后端生成 UUID v4，存为 `TEXT`。`metric_samples.id` 与 `docker_volume_delete_results.id` 为整数，迁移版本使用完整 SQL 文件名，关联与历史表的复合键见各表说明。时间戳存为 RFC 3339 字符串 `TEXT`。M7 业务备份表采用 UTC，见 [§5.4](#54-m7-业务备份)。其他表采用上海时区（`Asia/Shanghai`），例如 `2026-11-30T13:30:00+08:00`。卷观测时间的精度见 §3.5.2。所有表名与列名必须为英文 `snake_case`。

### 3.1 `system_settings`（里程碑 `M0`）

保存服务端系统级键值，其中 `key = 'master_key'` 用于与 JSON 配置文件双存并单向同步（已确认）。

| 列名 | 类型与约束 | 说明 |
| --- | --- | --- |
| `key` | `TEXT PRIMARY KEY` | 配置键（如 `master_key`） |
| `value` | `TEXT NOT NULL` | 配置值（`master_key` 明文存储，已确认） |
| `updated_at` | `TEXT NOT NULL` | 最近同步时间 |

### 3.2 `servers`（里程碑 `M1`）

| 列名 | 类型与约束 | 说明 |
| --- | --- | --- |
| `id` | `TEXT PRIMARY KEY` | 服务器唯一标识 |
| `name` | `TEXT NOT NULL` | 服务器显示名称 |
| `host` | `TEXT NOT NULL` | SSH 主机地址（IP 或域名） |
| `port` | `INTEGER NOT NULL DEFAULT 22` | SSH 端口（1–65535） |
| `username` | `TEXT NOT NULL` | SSH 登录用户名 |
| `auth_type` | `TEXT NOT NULL CHECK(auth_type IN ('password','private_key'))` | 认证方式 |
| `ssh_secret` | `TEXT NOT NULL` | SSH 密码或私钥 PEM 原文（明文存库，已确认） |
| `ssh_passphrase` | `TEXT NOT NULL DEFAULT ''` | 私钥口令原文（可选，明文存库，已确认） |
| `host_key_fingerprint` | `TEXT NOT NULL DEFAULT ''` | SSH 公钥 SHA-256 指纹（空表示尚未首次连接） |
| `use_sudo` | `INTEGER NOT NULL DEFAULT 0` | 历史兼容列，不再启用提权；root 记录固定 0 |
| `managed_root` | `TEXT NOT NULL DEFAULT '/opt/stackpier'` | 目标机受管根目录 |
| `monitor_enabled` | `INTEGER NOT NULL DEFAULT 1` | 是否参与 7×24 监控采集 |
| `monitor_interval_sec` | `INTEGER NOT NULL DEFAULT 30` | 单机采集间隔（秒） |
| `status` | `TEXT NOT NULL DEFAULT 'unknown'` | 见 §4.1 |
| `last_error` | `TEXT NOT NULL DEFAULT ''` | 最近一次连接/探测/采集错误摘要（脱敏） |
| `os_info` | `TEXT NOT NULL DEFAULT ''` | 目标机发行版信息 |
| `arch` | `TEXT NOT NULL DEFAULT ''` | CPU 架构（如 `x86_64`、`aarch64`） |
| `cpu_cores` | `INTEGER NOT NULL DEFAULT 0` | CPU 逻辑核数 |
| `memory_total_bytes` | `INTEGER NOT NULL DEFAULT 0` | 总内存字节数 |
| `capabilities_json` | `TEXT NOT NULL DEFAULT '{}'` | `probe` 探测的能力 JSON（`systemd`/`docker_compose`） |
| `last_seen_at` | `TEXT` | 最近一次连通或采集成功时间（可空） |
| `observation_generation` | `INTEGER NOT NULL DEFAULT 0` | 更新 `status` 或 `last_seen_at` 时由触发器递增。探测失败按端点与读取时的世代号写入，防止旧失败覆盖后到的成功观测 |
| `created_at` | `TEXT NOT NULL` | 创建时间 |
| `updated_at` | `TEXT NOT NULL` | 更新时间 |

### 3.3 `metric_samples`（里程碑 `M2`）

| 列名 | 类型与约束 | 说明 |
| --- | --- | --- |
| `id` | `INTEGER PRIMARY KEY AUTOINCREMENT` | 样本自增主键（时间序列高频写入） |
| `server_id` | `TEXT NOT NULL REFERENCES servers(id) ON DELETE CASCADE` | 所属服务器（删服务器级联清理历史样本） |
| `collected_at` | `TEXT NOT NULL` | 采集时间（`Asia/Shanghai`，RFC 3339 `+08:00`） |
| `cpu_percent` | `REAL NOT NULL` | CPU 使用率（0–100） |
| `load_1` / `load_5` / `load_15` | `REAL NOT NULL` | 1/5/15 分钟平均负载 |
| `mem_used_bytes` / `mem_total_bytes` | `INTEGER NOT NULL` | 已用与总内存字节 |
| `disk_used_bytes` / `disk_total_bytes` | `INTEGER NOT NULL` | 根分区 `/` 已用与总字节 |
| `disks_json` | `TEXT NOT NULL DEFAULT '[]'` | 过滤虚拟文件系统后的真实挂载点快照 |
| `net_rx_bytes_per_sec` / `net_tx_bytes_per_sec` | `REAL NOT NULL DEFAULT 0` | 网卡聚合收发速率（字节/秒） |
| `uptime_sec` | `INTEGER NOT NULL` | 主机运行时长（秒） |

**索引**：`CREATE INDEX idx_metric_samples_server_time ON metric_samples(server_id, collected_at DESC);`

### 3.4 `artifacts`（里程碑 `M3`）

| 列名 | 类型与约束 | 说明 |
| --- | --- | --- |
| `id` | `TEXT PRIMARY KEY` | 成品唯一标识 |
| `name` | `TEXT NOT NULL` | 成品名称 |
| `version` | `TEXT NOT NULL` | 版本号（用户自定义标签） |
| `filename` | `TEXT NOT NULL` | 原始文件名（清洗后仅保留基础文件名，禁止含路径分隔符） |
| `sha256` | `TEXT NOT NULL` | 文件 SHA-256 十六进制小写摘要 |
| `size_bytes` | `INTEGER NOT NULL` | 文件字节大小 |
| `storage_path` | `TEXT NOT NULL` | 相对于 `<data_dir>` 的本地存储路径（如 `artifacts/<sha256>`） |
| `created_at` | `TEXT NOT NULL` | 上传时间 |

**索引与待回收表**：
- `CREATE INDEX artifacts_sha256_idx ON artifacts(sha256);`
- `artifact_pending_deletes(sha256 TEXT PRIMARY KEY, created_at TEXT NOT NULL)`：保存待回收的文件摘要。登记与删除最后一条成品元数据在同一事务提交，回收流程见 §5.1。

### 3.5 `workloads`（里程碑 `M3`–`M5`）

| 列名 | 类型与约束 | 说明 |
| --- | --- | --- |
| `id` | `TEXT PRIMARY KEY` | 工作负载唯一标识 |
| `server_id` | `TEXT NOT NULL REFERENCES servers(id) ON DELETE RESTRICT` | 所属服务器（外键限制防误删） |
| `slug` | `TEXT NOT NULL` | 同一服务器内唯一受管标识，正则 `^[a-z0-9][a-z0-9-]{0,47}$` |
| `name` | `TEXT NOT NULL` | 显示名称 |
| `description` | `TEXT NOT NULL DEFAULT ''` | 备注说明 |
| `type` | `TEXT NOT NULL CHECK(type IN ('binary','systemd_service','docker_compose','systemd_timer'))` | 一期锁定的四类工作负载（已确认） |
| `spec_json` | `TEXT NOT NULL` | 按 `type` 校验的配置 JSON（结构见[远端运行时规范](remote-runtime-spec.md#3-四类-workload-远端落盘与控制合同)） |
| `env_json` | `TEXT NOT NULL DEFAULT '{}'` | 环境变量键值对 JSON（明文存库，已确认） |
| `data_mappings_json` | `TEXT NOT NULL DEFAULT '{}'` | 可选部署文件/目录映射配置 JSON（`{"file":[],"directory":[]}`，结构见[远端运行时规范 §3.5](remote-runtime-spec.md#35-工作负载数据映射同步差集卸载与远端清理里程碑-m5)） |
| `config_revision` | `INTEGER NOT NULL DEFAULT 1` | 期望配置修订号 |
| `deployed_revision` | `INTEGER NOT NULL DEFAULT 0` | 最近一次成功部署的修订号，`0` 表示尚无成功部署。草稿能否直接删除还取决于 `remote_touched` 和活跃任务 |
| `desired_state` | `TEXT NOT NULL` | 见 §4.2 |
| `observed_state` | `TEXT NOT NULL DEFAULT 'unknown'` | 见 §4.2 |
| `last_synced_at` | `TEXT` | 最近一次远端状态同步时间（可空） |
| `sync_generation` | `INTEGER NOT NULL DEFAULT 0` | 同步观测世代号，防止过期的远端探测覆写较新观测或任务终态 |
| `remote_touched` | `INTEGER NOT NULL DEFAULT 0` | 是否已进入远端变更阶段（`0`/`1`）。映射准备失败保留原值，写正式目标前先置 `1`，用于阻止中途失败后直接删除草稿 |
| `deployed_config_paths_json` | `TEXT`（可空，`015`） | `binary` 受管配置的相对路径 JSON 数组。`[]` 表示已确认没有配置路径；`NULL` 表示缺少证据。部署中途失败时的保护范围见 §3.5.3 |
| `compose_endpoint` | `TEXT NOT NULL DEFAULT ''` | Compose 首次部署绑定的目标机 Unix socket 端点 |
| `compose_engine_id` | `TEXT NOT NULL DEFAULT ''` | 与端点同时绑定的 Docker Engine ID。已部署或已触及远端的旧记录若缺少绑定信息，驱动拒绝操作，防止接管其他 Engine 上的同名项目 |
| `created_at` | `TEXT NOT NULL` | 创建时间 |
| `updated_at` | `TEXT NOT NULL` | 更新时间 |

**唯一约束、索引与关联表**：
- 唯一约束：`UNIQUE(server_id, slug)`；索引：`idx_workloads_server_id(server_id)`、`idx_workloads_type(type)`。
- `workload_artifact_refs(workload_id TEXT PRIMARY KEY REFERENCES workloads(id) ON DELETE CASCADE, artifact_id TEXT NOT NULL REFERENCES artifacts(id) ON DELETE RESTRICT)`（索引 `idx_workload_artifact_refs_artifact(artifact_id)`）：维护工作负载期望配置到成品的外键引用保护。
- `workload_env_history(server_id TEXT NOT NULL REFERENCES servers(id) ON DELETE CASCADE, slug TEXT NOT NULL, workload_id TEXT NOT NULL, revision INTEGER NOT NULL, sealed_values BLOB NOT NULL, PRIMARY KEY (workload_id, revision))`（索引 `workload_env_namespace(server_id, slug)`）：按 `(server_id, slug)` 保存历次已受理部署的环境变量值 AES-GCM 密文，用于环境轮换及同 `slug` 重建后的任务与日志输出脱敏。

#### 3.5.1 Compose 逐卷证据（`011`，后端私有）

| 表 | 键与证据 | 写入时机 |
| --- | --- | --- |
| `compose_volume_origins` | `workload_id` 主键，`complete`（0/1）、`endpoint`、`engine_id` | 迁移时对所有已有 Compose 记录保守登记不完整，不回填任何卷。仅新草稿通过原有空项目检查后，在首次绑定 Engine 的事务中登记完整起点。无映射的草稿在该事务置 `remote_touched=1`；已进入映射写入的草稿凭本次工作负载的映射证据继续绑定。起点缺失按不完整处理，后续部署成功不提升可信度。 |
| `compose_volume_attempts` | 主键 `(workload_id, attempt_id)`；`endpoint`、`engine_id`、`revision`、`confirmed`（0/1） | 在可能变更卷的远端动作前，以唯一尝试 ID（如任务 ID）登记实际使用的有效模型修订。同修订重试不覆盖旧尝试；不依赖任务保留期。 |
| `compose_volume_items` | 主键 `(workload_id, attempt_id, logical_name)`；`actual_name`、`role`（`managed` / `external`）、`instance` | 与尝试同事务登记逻辑卷及实际名称。external 排除按实际名生效；`instance` 是 `011` 的兼容字段，不作为新部署或清理的前提。 |

- 起点与尝试外键引用 `workloads(id)`，卷项以复合外键引用尝试，均 `ON DELETE CASCADE`。按工作负载 ID、绑定端点和 Engine ID 隔离，不以 slug 继承，不保存环境变量或完整 inspect 输出。
- `011` 回答“部署尝试的有效模型声明过哪些实际名称”，不是卷实例凭证，也不能证明卷曾实际挂载。部署尝试状态与受管 / external 角色分别记录；不构造实例 ID 去填充旧字段，不从不存在的历史中猜卷名。同名替换不改变名称的含义。
- 工作负载卸载不读声明来生成卷删除集。内部挂载证据、实际观测与旧版回执分别保存如下。

#### 3.5.2 独立 Docker 卷清单与部署挂载证据（`012`、`013`）

| 表 | 数据来源与作用 | 不能据此推断 |
| --- | --- | --- |
| `compose_deployed_volume_bindings` | 主键 `(workload_id,service,target)`；在成功发布修订上保存 `endpoint`, `engine_id`, `revision`, `name`, `read_only`。只存该工作负载最近成功模型的直接命名卷绑定，供更新时逐项核验退休挂载，随工作负载删除。 | 不是卷资产或现场使用者；升级时为空，不能从 `011` 补造旧服务的挂载目标/方式，也不能读不可信的旧 YAML 补齐。 |
| `docker_volumes` | 仅观察到 StackPier 已部署容器的实际卷挂载才建档。`id` 为主键，`UNIQUE(server_id,endpoint,engine_id,name)`。`first_seen_at` / `last_seen_at` 是挂载观测时间；`state` / `state_at` 是当前观测及其时间；`last_checked_state` / `last_checked_at` 是最后完整核查的结果及时间（尚无则为空串）。`last_no_refs_at` 保存最近一次确认 `unused` 或 `absent` 的时间，查询当前使用者时排除该时间及以前的挂载观测。 | YAML 未使用的声明、第三方独有卷、bind/tmpfs 不是资产。同名重建按名管理，不是同一卷实例的证明。 |
| `docker_volume_mount_scans` | 以 `(workload_id,endpoint,engine_id)` 保存该项目最近成功采样时间 `scanned_at`，包括完整空集。随工作负载删除。 | 单个项目的空集不能证明整个 Engine 无引用。 |
| `docker_volume_mounts` | 主键 `(volume_id,workload_id,project_name,container_id,destination,read_only)`，保存 `workload_slug`、`workload_name` 快照及 `first_seen_at` / `last_seen_at`。`read_only=1` 为只读，`0` 为读写；与最近项目扫描比对区分当前与历史使用者。重复采样不重复建使用者。 | 平台外占用只影响卷状态，不把外部容器详情或它的其他卷写成使用者。挂载只读仍是引用；读写方式不决定受管角色。 |
| `compose_volume_deploy_sources` | 保存已确认且成功的部署任务 ID 及其 Engine 绑定，不依赖任务日志保留期限。 | 可依据 `011` 中可信的成功部署回填来源，不能回填容器身份。 |
| `compose_deployed_containers` | 在成功部署事务保存现场核实的容器完整 ID，供刷新过滤使用。 | 随工作负载删除；标签类似而 ID 不同的容器不成为历史使用者。 |
| `compose_deployed_mounts`（`013`） | 与成功部署的容器记录一起提交，按同一工作负载、服务器、Engine、完整容器 ID、容器内目标保存实际卷名与读写方式。 | 用于原容器的启动/重启核验，不授予删卷权限。普通刷新、失败部署不更新这份证据；容器部署记录被替换或移除时对应证据级联删除。`012` 的挂载历史不能证明采样来自成功部署，升级不回填；没有证据的匿名挂载仍保守拒绝。 |
| `docker_volume_roles` | 主键 `(server_id,endpoint,engine_id,name,role)`，可先有角色而没有卷记录。`managed` 只来自已确认且部署成功的对应尝试；未确认、失败、回滚或缺失部署证明不能授权。任何已知 `external` 声明（含未成功尝试）优先否决，不因后来同名受管声明或删除工作负载而解除。 | 没有角色证据只是未知，不是默认受管。匿名卷有挂载历史也不自动可删。仅有 `011` 回执或工作负载有非零 `deployed_revision`，不能证明每次声明对应的部署成功。 |
| `docker_volume_delete_results` | `id` 整数主键；`volume_id`、`result`、`recorded_at` 保留旧版本写入的单卷删除结果，现行版本不再追加。`deleted` / `in_use` / `absent` / `unknown` / `failed` 分别表示回执确认删除、占用、已不存在、无法核实和执行失败。由 `(volume_id,recorded_at DESC,id DESC)` 取最近一条。 | 盘点发现卷消失不能伪造成功删除回执；结果不是待后台重试的任务。 |

- **升级与持久性**：`011 → 012` 可带入原绑定上已知的 external 否决；受管声明只有能关联到同一工作负载、同次已确认尝试和成功 `deploy` 时才可作证。没有实际容器挂载前，清单仍为空。成功角色与成功部署的终态一起生效，事务回滚不授权。
- **状态与时间**：卷的 `state` 为 `in_use`、`unused`、`absent` 或 `unknown`。卷时间戳统一为 `+08:00` 且固定九位小数，以时间而不是请求完成顺序比较。区分卷被挂载的时间、最后完整检查时间及删除尝试时间。扫描不完整不将未看到的使用者改作无引用；保留上次完整结果并标状态未知。迟到的盘点或失败不能覆盖较新的观测。仅保存投影字段，不留原始 inspect、环境变量、驱动选项或凭据。
- **生命周期**：同一绑定、实际名可跨工作负载共享记录与角色。工作负载卸载或仅删本地记录不得级联删除该卷及其历史，不能把相同 slug 的新工作负载当作旧使用者。显式删除服务器才级联清理该服务器的卷历史、角色及结果，不触碰远端卷。

#### 3.5.3 工作负载映射目标与引用历史（`014`，里程碑 `M5`）

| 表 | 键与核心字段 | 职责与生命周期 |
| --- | --- | --- |
| `workload_mapping_targets` | `id TEXT PRIMARY KEY`、`server_id REFERENCES servers(id) ON DELETE CASCADE`、`target_path`（规范化绝对路径）、`kind`（`file` \| `directory`）、`workload_slug`（所属受管目录 slug，便于同 `slug` 残留判定）、`sync_state`（`configured_only` \| `synced` \| `unknown`）、`first_seen_at`、`last_synced_at`、`last_delete_result`、`last_delete_at`；唯一约束 `UNIQUE(server_id, target_path)` | 按服务器与解析后规范化目标路径归集持久化同步目标。工作负载卸载或 `?force_local=true` 删库时**不级联删除**；仅管理员调用删除历史记录端点（无有效引用时）或显式删除无工作负载的服务器时清理本地记录，绝不因删库操作远端。 |
| `workload_mapping_refs` | `target_id REFERENCES workload_mapping_targets(id) ON DELETE CASCADE`、`workload_id`（逻辑归属，不级联删除）、`workload_slug`、`workload_name`、`raw_mapping`、`active`（0/1）、`detached`（0/1）、`updated_at`；主键 `(target_id, workload_id)` | 记录历代工作负载对目标的引用与解除关联状态。移除配置项或正常卸载将 `active` 置 `0`；`?force_local=true` 仅删本地记录时将 `active` 置 `0` 且 `detached` 置 `1`。目标的 `reference_state` 由有效引用与 `detached` 推导。 |
| `task_mapping_results` | `task_id REFERENCES tasks(id) ON DELETE CASCADE`、`seq`、`target_path`、`kind`、`raw_mapping`、`result`（`confirmed` \| `unknown` \| `not_started`）、`updated_at`；主键 `(task_id, target_path)` | 保存单次 `deploy` 任务的逐目标执行结果，与 `tasks.sync_failure_stage` 一同供 `GET /api/v1/tasks/{id}` 返回；后端重启恢复将遗留任务置为 `TASK_INTERRUPTED` 时，同步将已开始写入且未确认的目标记为 `unknown` 并回写 `workload_mapping_targets.sync_state = 'unknown'`。 |
| `compose_engine_history`（`015`） | `server_id REFERENCES servers(id) ON DELETE CASCADE`、`endpoint TEXT NOT NULL`、`engine_id TEXT NOT NULL`；主键 `(server_id, endpoint, engine_id)` | 记录服务器历史上绑定过的 Compose Engine 身份。即使该服务器最后一个 Compose 工作负载已卸载，远端删除映射目标前仍据此在已绑定 Engine 上复查容器与本地卷占用，防止删除仍被外部容器挂载的目标目录。 |

- **执行快照与活动产物保护**：`task_executions.input_json` 在 `deploy` 受理时同步固化该次任务的 `data_mappings` 配置快照，执行时按快照重读后端源内容；远端删除历史映射目标前须核对同目录的期望配置和 `deployed_config_paths_json`。`binary` 开始修改部署产物前，将本次尝试的配置路径并入已知路径；成功提交部署后，以实际发布修订的路径替换。对已部署或已触及远端而路径证据为 `NULL` 的 `binary` 工作负载，拒绝删除其目录内的目标，直至成功部署重新建立证据。

### 3.6 `tasks`（里程碑 `M3`）

`014` 为任务增加映射同步失败阶段，逐目标结果见 §3.5.3。

| 列名 | 类型与约束 | 说明 |
| --- | --- | --- |
| `id` | `TEXT PRIMARY KEY` | 任务唯一标识 |
| `server_id` | `TEXT NOT NULL REFERENCES servers(id) ON DELETE CASCADE` | 关联服务器 |
| `workload_id` | `TEXT REFERENCES workloads(id) ON DELETE SET NULL` | 关联工作负载（可空；`remove` 成功删除工作负载后置为 `NULL`，任务记录与 `payload_json` 中的 `workload_slug`/`workload_name` 快照保留可查） |
| `action` | `TEXT NOT NULL CHECK(action IN ('deploy','start','stop','restart','remove','trigger','backup','certificate_sync'))` | 结构版本 6 增加内部备份动作，见 [§5.4](#54-m7-业务备份)，版本 8 增加内部证书同步动作，见 [§5.6](#56-m9-服务器证书同步) |
| `status` | `TEXT NOT NULL CHECK(status IN ('pending','running','succeeded','failed'))` | 见 §4.3 |
| `payload_json` | `TEXT NOT NULL DEFAULT '{}'` | 动作快照及兼容参数（`remove` 可省略 `purge_volumes` 或传 `false`，不再受理 `true`） |
| `output` | `TEXT NOT NULL DEFAULT ''` | 远端命令输出日志（受最大长度上限截断保护） |
| `error_code` | `TEXT NOT NULL DEFAULT ''` | 失败时的标准错误码 |
| `error_message` | `TEXT NOT NULL DEFAULT ''` | 失败时的脱敏错误摘要 |
| `sync_failure_stage` | `TEXT NOT NULL DEFAULT ''`（`014`） | 带映射的部署任务失败阶段为 `prepare`、`sync` 或 `deploy_workload`。空串表示未记录映射失败阶段 |
| `started_at` | `TEXT` | 开始执行时间 |
| `finished_at` | `TEXT` | 结束时间 |
| `created_at` | `TEXT NOT NULL` | 创建入队时间 |

**索引与执行快照表**：
- 部分唯一索引：`CREATE UNIQUE INDEX idx_tasks_active_workload ON tasks(workload_id) WHERE workload_id IS NOT NULL AND status IN ('pending', 'running');`（保证同工作负载至多一个活跃任务）。
- 查询索引：`idx_tasks_workload_created(workload_id, created_at DESC)`、`idx_tasks_server_created(server_id, created_at DESC)`、`idx_tasks_status_created(status, created_at ASC)`。
- `task_executions(task_id TEXT PRIMARY KEY REFERENCES tasks(id) ON DELETE CASCADE, workload_id TEXT NOT NULL, artifact_id TEXT REFERENCES artifacts(id) ON DELETE RESTRICT, input_json TEXT NOT NULL, created_at TEXT NOT NULL)`（索引 `idx_task_executions_artifact(artifact_id)`）：保存受理时固定的完整执行输入快照并通过 `artifact_id` 外键保护活跃任务引用的成品；任务进入终态（含启动恢复置为 `TASK_INTERRUPTED`）时清理，不通过任务查询 API 暴露。

---

## 4. 状态枚举与流转规则

### 4.1 `servers.status`

- 枚举值：`unknown` | `online` | `offline`
- 流转：新建或修改 `host`/`port` 时为 `unknown`；`probe` 或监控采集成功置为 `online` 并更新 `last_seen_at`；监控连续失败达阈值（默认 3 次）或 `probe` 失败置为 `offline` 并写入 `last_error`。

### 4.2 `workloads.desired_state` 与 `observed_state`

- `desired_state`：
  - 常驻类（`binary` / `systemd_service` / `docker_compose`）：`running` | `stopped`，默认 `running`。
  - 定时任务类（`systemd_timer`）：`enabled` | `disabled`，默认 `enabled`。
- `observed_state`：
  - 枚举：`unknown` | `deploying` | `running` | `stopped` | `failed` | `enabled` | `disabled` | `removing` | `server_offline`
  - **服务器离线规则**：当所属服务器处于 `offline` 时，必须明确标识工作负载状态为 `server_offline`（服务器离线），不使用上次同步结果，避免误报。

### 4.3 `tasks.status`

- 枚举值：`pending` | `running` | `succeeded` | `failed`
- 流转：`pending` → `running` → `succeeded` / `failed`；服务端重启恢复时将遗留 `pending` / `running` 置为 `failed`（`error_code = 'TASK_INTERRUPTED'`）。

### 4.4 映射目标与任务同步状态（里程碑 `M5`）

- **`reference_state`**（由 `workload_mapping_refs` 推导）：`referenced`（存在 `active = 1` 的关联）| `unreferenced`（无 `active = 1` 且非解除关联）| `detached`（无 `active = 1` 且最近关联因 `force_local=true` 解除关联）。
- **`sync_state`**：`configured_only` | `synced` | `unknown`。新目标保存为 `configured_only`。阶段二逐项写入前先将该目标置为 `unknown`，收到写入回执后置 `synced`。中断时保留已确认与尚未开始目标的原状态，仅进行中目标保持 `unknown`。服务器 `host` 或 `port` 改变时，原 `synced` 凭据降为 `unknown`；后续成功同步可重新建立凭据。
- **`last_delete_result`**：`deleted` | `absent` | `conflict` | `unknown` | `failed`（仅执行远端内容删除后记录；删除历史记录不写入此值而是删除本地行）。
- **任务同步阶段与逐目标结果**：失败阶段为 `prepare` | `sync` | `deploy_workload`；逐目标结果为 `confirmed` | `unknown` | `not_started`。

---

## 5. 本地数据目录文件布局

### 5.1 成品存储

- M0–M5 单文件成品保存在本地磁盘 `<data_dir>/artifacts/<sha256>`。
- 写入流程：先流式写入 `<data_dir>/artifacts/.tmp-<uuid>` 并同步计算 SHA-256 与校验字节上限；超过上限立即删除临时文件并返回 `413 PAYLOAD_TOO_LARGE`；校验通过后若目标 `<sha256>` 文件不存在则原子重命名落盘，已存在则复用底层文件并登记新的 `artifacts` 元数据记录。
- 删除成品元数据记录时，仅当数据库不再有任何其他 `artifacts` 记录引用相同 `sha256` 时，才物理删除磁盘文件。删除最后一条引用时，同事务写入 `artifact_pending_deletes`，提交后尝试删除文件。成功回收或确认文件已不存在后清除待回收行；失败或进程中断时，由启动清理及后续成品操作重试。

### 5.2 历史脱敏密钥与存储锁

- **`<data_dir>/.env-history.key`**：32 字节本地随机 AES-GCM 密钥文件（独立于 SQLite 与 `master_key`，文件权限 `0600`），用于加解密 `workload_env_history` 中的历史环境变量值。当 `workload_env_history` 已有记录但缺失该密钥文件时，服务必须拒绝启动；备份与恢复数据时须将 `.env-history.key` 与 SQLite 数据库文件一并保留。
- **`<data_dir>/.file-staging/`**：文件管理临时传输的私有操作凭据目录（`0700`，JSON 文件 `0600`）。只记录操作 ID、服务器及已核验目录身份，不保存正文或连接密钥；重启后按同一主机身份核对清理，不能作为文件操作重放授权。
- **单实例存储锁**：启动时在 `<data_dir>/.stackpier.lock` 与 `<db_path>.lock` 持有非阻塞文件锁直至进程退出，防止多个进程并发共用同一数据目录或 SQLite 数据库。

---

### 5.3 M6 项目与版本

#### 数据库识别与初始化

**当前结构。** M6 结构版本 5 将模板及其版本、工作负载、任务和恢复引用迁移到 UUID。已核验的结构版本 1 至 4 在同一事务内按顺序升级，保留已有 UUID、任务名称快照和老实例的固定身份名称，无需连接目标机。结构版本 4 的实例若仍在迁移旧身份，须先用原版本完成改名。

**结构版本 3。** 第五阶段增加 `server_deletions`，按服务器 ID 级联删除，部分唯一索引保证每台服务器最多一个 `running` 操作。`scope_json` 保存不含确认凭据的受理范围，`records_only` 保存本次销毁声明，`progress_json` 保存逐项进度。成功回执只在内存保存。

**结构版本 2。** 第二阶段新建 M6 库使用结构版本 2。启动时仅对已核验的 M6 结构版本 1 在事务内增加 `workloads.runtime_json` 并更新版本号。该列保存首次建立意图、未完成步骤、同步和发布任务标识、核验摘要、限制及卸载状态。第三阶段沿用结构版本 2，增加定时器单元的待发布及已发布摘要，与服务单元和环境文件分别核对。第四阶段沿用该结构，Compose 在同一列记录运行配置入口、服务及完成条件、核验过的容器和网络 ID、最近一次服务观测。Engine 绑定和卷引用核验继续使用专用列与表。不会在此保存原始环境变量、凭据或文件内容。

**独立基线（已确认）。** M6 从全新数据库开始，不在 M0–M5 的迁移序列上追加脚本。在库内的 StackPier 元数据中分别记录格式代际 `format_generation` 和结构版本 `schema_version`。识别现有库时核对代际为 `M6`、版本在当前程序支持范围内、该版必需的结构完整。不得仅凭文件名、SQLite 文件头或旧 `schema_migrations` 表认定兼容。

取得[单实例存储锁](#52-历史脱敏密钥与存储锁)后，按配置解析出的 `db_path` 判定。`data_dir` 是否为空不决定能否建库。既有库通过识别前不得写入数据库、修改文件权限、切换日志模式、建表、执行迁移或同步主密钥。检查须保留主库及其 [SQLite 辅助文件](https://www.sqlite.org/tempfiles.html)的原状。对 [WAL 数据库](https://www.sqlite.org/wal.html)须考虑已提交但尚未写回主库的内容，检查过程不得在原位置新建或改写辅助文件。

| 启动时的存储状态 | 处理方式 |
| --- | --- |
| `db_path` 不存在，且无对应数据库遗留文件 | 允许初始化。一次事务提交 M6 基线结构、格式代际和结构版本，完成后才进入正常启动流程。 |
| 已识别为兼容且完整的 M6 数据库 | 允许正常打开，保留已有数据。主库存在时不能仅因携带配套的 WAL 文件就断定损坏。 |
| M5 或更早版本数据库 | 拒绝启动，提示另设新的 `db_path`。不升级、迁移或清空原库。 |
| 代际未知、无有效标识、结构版本超出支持范围 | 拒绝启动，说明无法识别或版本不受支持。不得降级写入或自动改用空库。 |
| 文件为空、损坏、首次建库中断后结构不完整，或无法可靠核验 | 拒绝启动，保留现场。不得补建缺表、删除或改名原文件后重建。 |
| 主库缺失但遗留对应的 `-wal`、`-shm` 或 `-journal` 等数据库文件 | 拒绝自动初始化，保留遗留文件并提示检查数据库路径。存储锁文件本身不属于此类。 |

拒绝启动时说明目标路径和原因，提示检查配置、另选新库路径或恢复兼容备份。不输出凭据，不启动任务、监控和 HTTP 服务，不触碰项目模板或远端资源。首次初始化中断后，下次启动仍按上表判断。

#### 项目目录与保留名称

每份受管模板的工作目录为 `<artifact_dir>/<template_id>/`。唯一显示名由 `.history/template.json` 保存，同时记录固定 UUID 和旧格式清单归属信息。规范小写 UUID 保留给目录标识。下表五个名称在**任意层级的业务路径**均保留，包括文件名、目录名和中间路径段。Web 整次上传没有例外。管理机仅在下列位置识别对应类型的平台元数据，不将其作为业务条目参与比较、快照或部署。

| 保留名称 | 管理机上的合法位置与用途 |
| --- | --- |
| `.history` | 模板根部的历史目录。工作内容扫描跳过该树，恢复时单独核验其内部结构。 |
| `.stackpier-scan` | 模板根部的长期自动扫描标记文件，允许为空。 |
| `.stackpier-lock` | 模板根部的临时锁文件。平台不自动移除。 |
| `version.json` | 版本清单，固定路径为 `.history/<版本>/version.json`。 |
| `.pruned` | 仅在 `.history/<版本>/` 根部标识快照正文已主动回收。 |

普通业务内容仅允许普通文件和目录。拒绝软链接、越界路径、特殊文件和跨挂载遍历。保留名称用在错误位置或类型不符时报告具体相对路径，不能忽略后继续登记。至少有一个普通业务文件才可登记，空目录本身也须记入清单。

#### 上传替换与中断恢复记录

**存放与归属。** 在模板所在的同一文件系统内设置私有区，位置须在各模板目录和扫描范围之外。按服务端生成的操作 ID 隔离暂存内容、原业务内容备份和持久化记录。私有区仅供管理机使用，不允许客户端指定位置，不增加业务目录的保留名称。无法建立同一文件系统内的私有区时，在修改模板前停止。操作 ID 仅用于本次上传的内部恢复，沿用[目录上传协议](api-protocol-spec.md#目录上传协议)。

| 记录 | 内容与约束 |
| --- | --- |
| `operation_id`、`template_name`、`phase` | 唯一操作 ID、模板名称和持久化阶段。记录原目录是否存在、目录身份、历史归属和扫描开关。新建时记录本次创建的目录身份及选定的开关。 |
| `old_entries`、`new_entries` | 替换开始前固定新旧业务清单。逐项记录相对路径、类型、普通权限位和普通文件的 SHA-256，含空目录。旧清单取自实际工作目录，包括未登记修改。 |
| `moves` | 按业务顶层条目记录移动方向、相对路径、条目身份和进度。移动前持久化意图，移动时不得覆盖已有目标。核实移动结果并持久化目录变更后，再记录完成。恢复时同样记录。 |

**提交顺序。** 暂存前持久化 `receiving` 记录，整批接收和校验通过后记为 `prepared`。在模板互斥范围内按上传协议复核，任何检查失败均不改动原目录。持久化清单和 `replacing` 阶段后才能改动工作目录。不得删除或绕过 `.stackpier-lock`。

- 同名替换时，先将原业务条目移入备份区，再移入新业务条目。模板根目录、`.history/` 和原 `.stackpier-scan` 保持原位。
- 新建时，在私有区备好新目录及选定的扫描标记，记录身份后整体移入。目标已存在时不得覆盖。

新工作内容经完整校验，文件及相关目录变更持久化后，才原子更新并持久化 `committed` 记录。以此作为提交点，之后才能报告成功和清理旧内容备份。不能从文件已写齐、客户端断线或 SQLite 索引推定提交结果。

| 中断时的持久化阶段 | 核实后执行的恢复 |
| --- | --- |
| `receiving` 接收中、`prepared` 整批校验通过但尚未替换 | 原目录未动，仅清理本次暂存和记录。 |
| `replacing` 已开始替换、`restoring` 正在恢复 | 提交前即使新内容已写齐也恢复原状。先持久化 `restoring`，将本次已放入的新条目移回暂存区，再从备份还原已移走的旧条目。新建时仅撤回能证明属于本次操作的新目录与内容。核对原状并持久化 `restored`。 |
| `restored` 恢复完成 | 保留原状，仅清理本次残留。 |
| `committed` 提交完成 | 保留新内容，仅清理本次暂存和备份。响应丢失或清理中断均不回滚。 |

**重复中断与异常。** 重启后先核对记录、工作目录、暂存和备份。若移动已发生但进度未写入，依据两端的条目身份和清单核实后补记，跳过已完成步骤。清理可重复执行，确认本次残留已清除后才移除记录。禁止按路径前缀清扫未知目录。

记录损坏、目录被替换、替换开始后出现模板锁、发生无法解释的增删改或不能证明条目归属时，保留现场、备份和记录，停止修改该模板并提示人工检查。禁止覆盖外部修改或把混合内容登记为新版本。阻止范围见[架构 §9.1](../architecture/architecture-design.md#并发控制已确认)。

#### 版本清单与版本链

在同一模板内串行登记，版本号取当前毫秒时间戳与上一版加一的较大值。每份快照保存在 `.history/<版本>/`，与可编辑文件不得共享可写内容。

| `version.json` 字段 | 约束 |
| --- | --- |
| `template_name`、`template_id` | 登记时的显示名和固定 UUID。改名不重写清单或摘要。按模板 ID 核验归属，无 ID 的旧清单按已核验的原名称和历史边界校验。 |
| `version` | 毫秒时间戳，与版本目录同名。 |
| `previous_version` | 首版为 `null`，其他版本指向上一版时间戳。核验相邻关系，缺档时指出版本，禁止跨缺档升级。 |
| `entries[]` | 每条记录相对路径 `path`、类型 `type` 和普通权限位 `mode`，包含空目录。普通文件另记内容 `sha256`。 |

管理机文件保留实际普通权限位。Web 无法获取源权限时文件默认 `0644`、目录默认 `0755`。只改变权限不登记，下一次内容变化时记录最新权限。来源用户和组不随快照交付，目标机按运行配置处理，程序入口按需补执行权限。

#### 手动登记与快照发布

**发布顺序（已确认）。** 只有手动扫描会登记新版本。对同一模板，先按[磁盘恢复与索引](#磁盘恢复与索引)核实已有历史，再与最新已登记版比较，避免因索引落后重复登记。无业务变化时沿用原版。

1. **准备快照。** 暂存区位于扫描范围外，与目标历史目录在同一文件系统内。按扫描操作 ID 和模板名称隔离本次暂存。生成完整快照和 `version.json`，校验模板名、版本号、前驱、全部条目及文件摘要，并持久化文件和目录。
2. **复核工作目录。** 发布前再次核对目录身份、模板锁、工作内容和前驱版本。发现复制中、内容变化或读取不一致时放弃本次登记，保留原版本。暂停中的外部复制可能无法通过两次读取识别，可用项目锁覆盖整个复制过程。
3. **发布到历史目录。** 将暂存的完整版本目录原子移入 `.history/<版本>/`，禁止覆盖已有目标。持久化相关目录变更后再更新索引。不得直接在正式版本目录中逐个写入文件。
4. **更新索引。** 在 SQLite 短事务中写入该模板的版本索引、前驱和清单摘要，更新最新登记版并记录本项登记结果。事务提交后才报告登记成功。写入失败时保留已发布快照，不能删除快照或另取版本号重发。

**中断恢复。** 依据磁盘上的正式版本目录判断快照是否已发布。恢复索引与原扫描操作的状态分别处理。

| 核对结果 | 恢复动作 |
| --- | --- |
| 快照仍在生成或已生成但尚未移入历史目录 | 只清理确认归属本次操作的暂存内容。不得把暂存快照补发为正式版本。 |
| 正式目录已发布，索引缺失或落后 | 核实清单、版本链及实际内容，沿用原版本号补齐索引。即使工作目录已被再次编辑，也不得拿当前内容重建该版。 |
| 版本索引与正式目录一致 | 保留原记录。重复恢复不新增版本，也不重复计入扫描结果。 |
| 目标已存在且归属不明、快照损坏或版本链异常 | 保留现场并报告冲突版本或路径。不得覆盖目录、使用异常版本或跨缺档升级。 |

重启时按[模板操作进度](api-protocol-spec.md#模板操作进度)将未结束的扫描标为 `interrupted`，保留已确认的逐项结果。修复索引不改写原操作为成功，不继续扫描其余模板，不自动登记工作目录的后续修改或触发部署。

#### 磁盘恢复与索引

**挂接模板根目录。** 数据库检查通过后，默认的 `<data_dir>/artifacts/` 和独立配置的 `artifact_dir` 均可挂接已有 M6 项目模板。全新数据库只恢复可核验的模板及版本索引，保留原版本号和历史。未登记首版的业务目录保持未登记。根目录中旧版单文件和遗留临时文件不作为模板导入，也不自动清理。平台备份和回滚边界见[系统架构 §9.1](../architecture/architecture-design.md#91-m6-部署方案)。

扫描按名称、清单和版本链恢复模板与历史，校验快照实际条目及摘要。历史清理不修改 `version.json`，不得仅因正文缺失就推断已清理。

| 核验结果 | 依据 |
| --- | --- |
| 完整 | 清单有效、快照内容一致，无 `.pruned`，也没有未完成的清理步骤。 |
| 已清理 | 清单有效，正文已移除且有有效 `.pruned`，前驱关系仍可核实。 |
| 清理未完成 | 该版有匹配的清理开始记录，原始清单完好，剩余内容与记录相符，尚未写入 `.pruned`。保留进度，不作为完整快照使用。 |
| 已损坏 | 清单缺失、清单或剩余条目校验失败、标记与现场矛盾，或正文缺失且既无有效 `.pruned` 也无匹配的清理开始记录。仅列入计划不能证明该版已开始清理。 |

SQLite 维护按模板 ID 和版本号检索的索引、扫描状态和任务记录。以磁盘中已完整发布且通过校验的版本修复缺失或落后的索引，禁止用旧索引覆盖磁盘。已知模板目录失踪则保留缺失记录，恢复原历史后再核验。服务器、工作负载、任务和部署关系由数据库单独维护，禁止通过版本清单猜测。不能凭新库中没有引用就判定既有模板从未部署或允许删除。

**模板迁移与改名。** v0.6.0 首次启动在模板存储锁内核验旧目录、历史、数据库 ID 与迁移目标，保留已有 UUID。仅向空闲的 UUID 路径原子移动，保留原文件、历史、扫描标记和锁。中断后按已经写入的 ID 继续，不按重名接管其他模板。冲突时保留现场。

改名仅原子替换元数据的显示名并更新唯一索引。恢复时用目录 UUID 核对元数据，按 UUID 对齐显示名，禁止把旧名复用当成原身份。新建同名模板使用新 UUID。恢复模板索引不推断部署关系。

**模板操作。** 扫描全部、扫描单个模板和清理历史按操作 ID 独立持久化，和工作负载任务分开。保存操作类型、状态、范围、逐项进度、结果及脱敏原因，按[HTTP API §4.7](api-protocol-spec.md#模板操作进度)汇总。受理记录提交后返回操作 ID。管理机重启时只将尚未结束的操作标记为中断，保留已完成项和未处理范围，不自动重试。

**清理进度。** `template_operations` 另存模板、清理界限、计划版本和逐版进度。`template_versions.state` 的 `planned` 只阻止新增引用。进入 `incomplete` 时，版本主键和已校验的 `manifest_sha256` 共同构成开始记录，与该项进度一并提交。核实正文已清空、标记已落盘后转为 `pruned`。每版开始删除前，记录版本号和原始清单摘要，区分已开始和未处理的版本。恢复时须核对模板、版本、清单及剩余条目。发现清单被替换或有无法解释的新增、变更时停止，禁止删除这些内容。清理记录不写入业务目录，不新增保留名称。

若正文已清空、原始清单与 `.pruned` 均有效，但操作进度尚未更新，可据此核对该版已完成。若正文已清空但仍缺少标记，只有匹配的清理开始记录才能证明清理中断。重启或扫描不自动补写标记。用户再次清理并通过保护检查后，才可处理剩余正文或补写标记。

#### 部署关系的核实与解除限制

`project_templates.deployment_relations_verified` 为非空布尔值，按模板记录部署关系是否已核实。该值与版本完整性、目录锁定和单次任务结果分别判断。

| 情况 | 写入或保留的状态 |
| --- | --- |
| 正常新建模板，无既有登记历史 | 关联记录从创建时起由本库维护，记为 `true`。 |
| 新库挂接既有历史，或数据库回滚后无法证明关联记录完整 | 恢复索引时在同一事务内记为 `false`（部署关系待核实）。即使当前没有引用，也不能推定可以删除。 |
| 正常启动修复缺失或落后的版本索引，关联记录未丢失 | 保留原状态。仅补齐版本不会触发或解除限制。 |
| 重启、重新扫描、同名上传、登记新版、新增部署或卸载新实例 | 保留原状态。这些操作均无法证明此前的部署关系已完整恢复。 |

**解除条件。** 恢复备份时不得直接沿用备份中的 `true` 解除限制。须确认恢复的 M6 数据库来源可信且覆盖该模板的完整关联记录，包括恢复期间新增或变更的关联，并按实例身份核实相关实例。仅有版本清单、可正常打开的旧备份或部分实例的核验结果均不足以解除限制。核实期间关联发生变化时重新核对。证据不全、核实失败或提交中断时保持 `false`，没有强制解除途径。

**独立核对依据。** M6 库在 `system_settings` 保存随机来源标识 `relations-source` 和本次运行标识 `relations-run`。模板存储的私有恢复区保存 `relations.json`，随模板存储保留，排除在平台升级备份和回滚之外。管理端正常停止时按模板保存来源、实例身份、目标范围、配置修订、同步版、部署版及发布回执的摘要，不保存连接凭据或环境变量明文。待核实时保留此前的完整范围，并按本次运行期间的实际增删和变更修订。不能用缺少实例的备份覆盖完整范围。异常退出后切换数据库、摘要丢失或损坏时，不使用旧摘要解除限制。

**恢复时机。** 安装器恢复数据库后留下 `.stackpier-restored`。管理端先持久化待核实状态再消费标记。仅在这次启动中，对来源和完整关联摘要均匹配的模板逐实例核实。未接触目标机的草稿核对本地身份，保留数据卸载的实例核实归属及运行资源已移除，已发布实例核对现场身份、文件和发布回执，Compose 还须核对容器与挂载。远端检查在写事务外进行。提交前重新比对来源与全部关联，排除在途任务、恢复依赖和服务器删除。核实失败后，须在具备完整证据时重新走恢复流程，普通重启不重试。

**删除与清理。** 待核实时，[删除预览](api-protocol-spec.md#删除项目模板)在 `blockers` 中说明原因，不发放 `delete_token`。提交删除时复核，目录缺失时同样不得删除索引。[清理操作进度](api-protocol-spec.md#模板操作进度)显示 `deferred` 和原因，`cleanup_before_version` 为 `null`，不执行旧计划或补写清理标记。核实完成后记为 `true`，仍须分别通过正常的模板删除和历史清理检查，不自动执行先前受阻的操作。

#### 模板与版本引用

**核心表与约束（已确认）。** 以下六张表描述 M6 的模板、实例和版本依赖。完整清单与快照正文保存在磁盘。SQLite 记录可重建的索引，以及必须单独保留的业务关系和执行进度。

| 表 | 主键或唯一约束 | 关联与用途 |
| --- | --- | --- |
| `project_templates` | 主键 `template_id`，唯一显示名 `template_name` | ID 与一级目录名称一致。保存目录状态、扫描状态及部署关系核实状态。目录缺失时保留索引和已有引用。 |
| `template_versions` | 主键 `(template_id, version)` | `template_id` 引用模板。记录 `previous_version`、清单摘要和[核验状态](#磁盘恢复与索引)。同一模板的版本号唯一，不同模板可有相同版本号。 |
| `workloads` | 主键 `id`，唯一约束 `(server_id, slug)` | `template_id` 必填，外键指向模板，使用 `ON DELETE RESTRICT`。保存 `deployed_version`、`synced_version`、`config_revision` 和 `deployed_revision`。 |
| `tasks` | 主键 `id` | 按服务器和工作负载追踪任务。部署任务固定受理时的模板名称、目标版、配置修订和执行输入。按任务保存历史信息，沿用脱敏和敏感输入清理规则。 |
| `task_version_refs` | 主键 `(task_id, template_id, version)` | `task_id` 引用任务。按任务实际所需的版本链逐版记录，排队期间同样保护。 |
| `recovery_version_refs` | 主键 `(workload_id, template_id, version)` | `workload_id` 引用原实例。保留该实例所有未完成步骤仍需的版本，独立于任务终态。 |

**引用范围。** 两张版本引用表均以 `(template_id, version)` 复合外键指向 `template_versions`，禁止删除被引用的版本索引。写入时核对模板与所属任务或实例一致。上述主键与唯一约束涉及的列均不可为空。工作负载的部署版、同步版按本模板定位，尚无相应记录时为 `null`。前驱关系也只在本模板内核验，不能用其他模板的同号版本补链。索引存在不代表快照正文可用。

**删除保护。** 所有工作负载记录均阻止删除所引用的模板，包括草稿、已停止和保留运行数据卸载的实例。删除模板与新增引用互斥，须按[模板删除协议](api-protocol-spec.md#删除项目模板)复核关联、在途操作及恢复依赖。不得级联删除工作负载或引用记录以绕过保护。清理历史版本只回收符合条件的快照正文，保留版本索引、原始 `version.json` 和清理标记。

**删除中断恢复。** 在模板目录移入私有恢复区之前持久化 `delete-<操作 ID>.json`，记录模板名、目录和条目身份以及校验摘要。删除索引的同一事务在 `system_settings` 写入 `template-delete:<操作 ID>` 回执，未建索引的目录同样需要回执。启动时先处理删除记录，再恢复索引。未提交时按原目录身份无覆盖地还原。回执匹配时只清理隔离目录中仍匹配的条目，保留原路径上新建的内容。若还原目标被占用、身份或回执不符、隔离目录有未知变化，保留现场并限制该模板的进一步操作。目录清理完成并同步后再移除记录和回执。

**历史与当前引用。** 任务结束后保留的模板名、目标版和配置修订供追溯，不作为活动引用。单个工作负载完全卸载后，历史任务保留 `server_id`，`workload_id` 置空。符合删除条件的模板及版本索引可独立移除。以后重建同名模板或同标识实例，不得按名称或版本号把旧历史关联到新资源。彻底删除服务器仍按[整机清理范围](#彻底删除服务器)清除其历史。

#### 工作负载配置

按[创建与编辑协议](api-protocol-spec.md#工作负载配置与部署)保存 `template_name`、按类型校验的 `spec_json`、独立的 `env_json` 和期望状态。服务器、`slug` 和类型从创建起固定。程序和 Compose 文件保存项目内相对路径。保存时校验的版本号仅供本次响应使用，不能据此固定部署版本。

普通编辑先保留省略的顶层字段，提交的对象分别整体替换。草稿改选模板时从新配置生成运行选项，不沿用旧配置或旧环境变量。模板引用、配置、环境变量及修订号在同一事务中更新。校验或提交失败时保持原记录，不改变已发布配置。

#### 工作负载同步进度

按[架构设计 §9.1](../architecture/architecture-design.md#91-m6-部署方案)分别保存以下记录。目标机文件以[实例目录](remote-runtime-spec.md#目标机工作负载目录)为基准。三份[同步与发布记录](remote-runtime-spec.md#同步与发布记录)分别关联各自的工作负载与任务。

| 记录 | 含义与约束 |
| --- | --- |
| 目标机 `state/identity.json` | 按[实例身份规范](remote-runtime-spec.md#实例身份的建立与核验)固定 `server_id`、`workload_id`、`slug`、`type` 和 `template_id`（旧实例迁移前使用 `template_name`），保留运行数据卸载后仍用于核验归属。 |
| 目标机 `state/sync-plan.json` | 保存起止版本、本步路径与操作，普通文件写入包含预期 SHA-256。首次写入可以没有起始版本，同版修复可以起止版本相同。 |
| 目标机 `state/version.json` | 最近一次完整同步并核验的版本号、模板身份和文件清单。首次同步中断时可能尚无清单。 |
| 目标机 `state/release.json` | 最近一次已核实发布成功的版本、配置修订及发布时间。Compose 另存各服务实际使用的镜像 ID。失败或未核实的发布不得覆盖上次成功记录。 |
| 管理机记录 | 分别保存最后完整同步版本、最近成功部署版本与配置修订、任务结果和运行观测。失败任务按[结构化错误](api-protocol-spec.md#结构化错误与预览阻止项)保存脱敏后的 `error_code`、`error_message` 与适用的 `error_details`，查询时不按当前配置重算。保留核实中断操作所需的任务身份与受理信息。 |

「同步未完成」不能仅靠比较两个版本号或读取最近一次任务结果判断。只能更新已核实的进度。「结果待核实」描述远端结果的不确定性，任务本身仍沿用既有终态。任务私有暂存区及执行输入清理不得销毁恢复所需的记录。

**Compose 发布回执。** 现场发布记录与原任务、版本、配置修订、文件及实际镜像一致后，按同一实例和 Engine 核对该次卷声明。在同一事务提交发布版本、配置修订、部署来源、容器完整 ID、实际挂载、卷角色与清单，并解除对应的恢复引用。延迟核实成功时保留原任务的失败终态。声明只确定角色，匿名卷的挂载记录不授予删除权限，已知 external 声明继续优先否决。任一写入失败则整笔回滚。

**发布失败后的控制依据。** 已完整同步的文件不因最终发布失败退回旧版本。按实例保存旧发布是否仍可核实及相关任务依据，供[工作负载查询与控制](api-protocol-spec.md#发布失败后的控制)使用。首次发布失败或无法确认已发布版本仍可用时保留启动限制。重启管理机、编辑配置、后续观测变为健康或其他操作成功均不解除限制。核实旧发布仍完整可用、本次发布实际成功或重新部署成功后更新发布依据。同步未完成的限制仍按原恢复规则解除。卸载成功后按卸载状态处理。

**版本引用的事务边界。** 按[模板与版本引用](#模板与版本引用)分别维护任务依赖和恢复依赖。

1. **预览与受理。** 预览不占用任务名额或固定版本引用。部署受理时在同一事务内保存任务及执行输入，固定实例、模板、起点、中间版、目标版、配置修订、入口及已确认的路径和容器操作范围，并一次性写入全部 `task_version_refs`。首次部署及卸载后重部署仅需目标版，升级保护起点、中间版和目标版，同版只记一次。任一必要引用无法建立时整笔回滚，不入队。
2. **执行与清理。** 排队及执行期间保留引用。清理计划提交与受理相互复核。已进入回收的快照不能接受新引用，已有任务或恢复引用的快照不得回收。文件和远端操作在写事务之外执行。
3. **结束与中断。** 正常结束或重启处理遗留任务时，在同一事务内记录任务终态及已核实的进度。仍需恢复时先持久化未完成步骤和 `recovery_version_refs`，再释放该任务的 `task_version_refs`。事务失败则保留原引用。无需恢复时直接释放该任务的引用，不能影响其他任务或实例。
4. **恢复与解除。** 重新受理任务不能清空原恢复引用。失败或结果待核实时继续保护。核实恢复完成后只释放已无其他未完成步骤依赖的版本。确认卸载或彻底删除服务器时，在对应清理事务中解除该实例已终结的恢复依赖。

草稿删除与改选模板共用是否曾写入目标机的判据。只读检查不算写入。首次建立时保留任务与预期身份，区分建立意图和已核实的写入结果。实例目录及身份文件已移入正式位置即视为写入，结果待核实时不得放行草稿删除或改选模板。即使首次部署仅写入部分内容就中断，或随后保留运行数据卸载，也须保留曾写入的事实。不得凭当前没有部署版本、没有成功任务或找不到远端目录判定为草稿。

M6 的「已卸载」随原工作负载记录持久化，与运行观测、最近成功部署版本分开。上次部署版仅供追溯，不作为当前在用版本或重新部署的同步起点。保留配置和模板引用，继续占用原服务器上的 `slug`。该记录仍绑定原实例，不能转为可改选模板的草稿。单独移除此记录须先完全卸载成功。整台服务器的删除按下文处理。

**完全卸载回执。** 单实例完全卸载核实归属后，在发出最终移除命令前，将原任务 ID 和目标范围摘要写入实例运行记录。摘要绑定实例身份、服务器地址、管理根目录、SSH 主机密钥指纹和适用的 Engine 绑定。回执丢失或本地提交中断时保留该依据。重试完全卸载或彻底删除服务器时，核对原任务及[目标机现场](remote-runtime-spec.md#卸载后的目录与记录)后才可完成本地清理。保留运行数据卸载不适用此规则。

#### 彻底删除服务器

按[整机删除协议](api-protocol-spec.md#彻底删除服务器)受理时，保存操作 ID、服务器 ID、本次确认的范围、是否明确声明原机已销毁、操作状态及当前阶段。重试时必须重新确认，不从旧操作继承销毁声明。按工作负载 ID 保存处理顺序、逐项进度、必要的核验信息及脱敏失败原因。已完成项的进度不依赖原工作负载记录继续存在。保留失败和未处理实例的原记录及模板引用。管理机重启后不得将未确认的结果视为已完成。

全部完成或明确确认原机已销毁后，在同一事务中按服务器 ID 清除该服务器及其全部关联数据，包括历次删除操作和进度。单独卸载工作负载后，部分任务的 `workload_id` 已为空。这些历史仍须按 `server_id` 一并清除。

清理事务提交前失败或中断时，保留进度，不发布成功回执。[成功回执](api-protocol-spec.md#服务器删除进度与成功回执)只在进程内存中按操作 ID 保存 10 分钟，仅含 `status` 和 `result`，不写入数据库或历史记录。

解除模板引用，保留模板目录、历史快照和其他服务器的数据。重新登记同一地址时分配新 ID，不继承原主机指纹或资源绑定。

| 数据 | 管理机上的清除范围 |
| --- | --- |
| 服务器与工作负载 | 服务器配置、连接信息、指纹、能力与观测状态、全部工作负载及配置、部署和同步进度、中断恢复记录。 |
| 操作历史 | 所有任务、输出、结果和执行快照，部署与卸载历史、Docker Engine 绑定、卷清单、挂载关系及卷操作历史。 |
| 凭据与配置 | SSH 密码、私钥、口令、当前与历史环境变量及其他敏感配置。保留平台共享的 `.env-history.key`，不影响其他服务器。 |
| 监控 | 该服务器的全部监控样本，删除时一并清理。 |

---

### 5.4 M7 业务备份

对应[架构 §9.3](../architecture/architecture-design.md#93-m7-备份管理)和[HTTP §4.9](api-protocol-spec.md#49-m7-备份管理接口)。`stackpier_metadata` 继续使用 `format_generation='M6'`，在 M9（`schema_version=8`）基础上推进至 **`schema_version=9`**。业务库独立格式升至 **`format_version=2`**。

#### 配置与启动

| 配置项 | 缺省与校验 |
| --- | --- |
| `workload_backup_dir` | 默认 `/opt/stackpier-server/workload-backups/`。隔离实例须显式指向各自临时根。绝对路径，不允许与其他受管目录、库、数据库文件、升级快照、缓存和凭据文件所在的私有目录交叠。 |
| `backup_destinations` | 默认空数组。每项含固定 `id`、`kind`（`directory`、`mount`、`sync`）、绝对路径 `path`、正整数 `min_free_bytes`。`mount` 必须指定 `expected_device` 和包含 `path` 的绝对挂载点 `mount_point`。其他类型如指定这组约束，也在绑定前核对。ID 不可通过改路径转移历史副本。 |
| `backup_webhooks` | 默认空数组。每项含 `id`、HTTPS `url`、非空 CIDR 列表 `allowed_cidrs` 及可选凭据绝对路径 `credential_file`。URL 禁止用户信息和片段。存储接口仅返回 `webhook_ids`。 |
| `backup_limits` | 管理机全局硬上限，默认 `fetch_concurrency=2`、`destination_concurrency=1`、`min_free_bytes=1073741824`、`max_item_bytes=4294967296`、`max_entries=100000`、`export_timeout_sec=3600`、`no_progress_timeout_sec=120`。模板级 `timeout_sec`（默认 `600`）与 `max_bytes`（默认 `1073741824`）只能收紧，不得突破全局上限。 |

两类目的地的 `id` 在各自列表内唯一，由 1–64 个 ASCII 字母、数字、下划线或连字符组成。嵌套配置拒绝未知字段和显式 `null`。

沿用严格 JSON 校验。安装器只创建缺失的默认目录，服务账号拥有目录，目录 `0700`，文件 `0600`，不递归改属主。自定义库及副本根由管理员准备。启用前保存库 UUID 与受信任路径、设备及挂载身份。库根有独占锁。已绑定目录丢失、变盘、只读、格式过新或锁冲突时，业务备份进入受限状态，禁止在底层空目录自动建新库。管理、监控和不涉及该库的操作保持可用。

#### 迁移、只读冻结态与表结构

沿用 §5.3 写入前只读识别和精确结构核对。支持的旧库（`schema_version` 6–10）升至 **`11`**，全新库直接建立相同最终结构。旧版不得直接打开 `11`。

**升级只读冻结与显式切换**：不做旧版 M7 备份定义、旧备份记录或旧计划的自动迁移。升级至 `schema_version=9` 时检测是否存在已有旧 M7 数据（如旧计划、旧备份记录、旧模板定义启用记录、旧恢复记录或旧业务库标记）：

- **检测到旧 M7 数据**：自动将 `backup_system_state.mode` 置为 `'frozen_legacy'`，记录检测时间与汇总统计（`legacy_summary_json`），**立即将所有旧计划置为停用**，保留旧备份记录与归档对象原样可读、可下载导出，**绝不静默删除任何旧归档**。冻结态下所有新备份/计划/配置/导入/恢复写入均返回 `409 CONFLICT`（`reason=backup_legacy_frozen`）。管理员在控制台或接口显式确认“已导出并切换到新版备份模型”后，清理旧索引元数据并将 `mode` 切换为 `'v2_active'`，启用新版表结构运行。
- **未检测到旧 M7 数据（全新安装或未使用旧 M7）**：直接初始化 `backup_system_state.mode='v2_active'`。

**连接身份迁移（#28）**：`schema_version=11` 保持旧服务器身份，在 server_root_migrations 保存非秘密的旧连接身份（仅经验证相同端点与指纹时允许旧备份尝试对账），清除 root 记录无效 sudo 设置；普通用户记录设为 root_required、关闭监控，停相关计划与证书自动同步。保留所有业务和历史，需管理员验证 root 凭据后原记录迁移。

**进度观测增量（#25）**：`schema_version=10` 在 9 上事务增加 `backup_attempts.progress_json`（默认 null JSON）与 `backup_batches.progress_json`（默认空数组）。仅保存最新阶段、计数、观测时刻和身份；不修改业务库格式、不重跑、不清理原数据。旧版 9 不能打开 10。

以下为 `schema_version=11` 的核心表及约束（其余合同沿用 9）。资源 ID 用 UUID 文本，预配置目的地等标识沿用配置值。修订、计数、字节数为整数，布尔值仅 `0`/`1`。时刻使用 UTC RFC 3339 文本，摘要为 SHA-256 小写十六进制，结构化快照使用 JSON 文本。业务历史不以外键级联到服务器、工作负载、模板或任务。删除计划不抹除批次和备份历史。

| 表 | 关键列与约束 |
| --- | --- |
| `backup_system_state` | 单行（`id=1`）。`mode`（`v2_active`/`frozen_legacy`）、`legacy_detected_at`、`legacy_summary_json`、`switched_at`、`schema_generation`（固定 `2`）。 |
| `backup_stores` | `id` 主键。`role` 为 `primary/directory/mount/sync`。`destination_id` 与 `root` 各自唯一，主库目的地 ID 为空串。保存 `device`、`mount_point`、`format_version`、`applied_sequence`、`applied_digest` 和 `status`。 |
| `backup_template_configs` | `template_id` 主键，随模板删除。保存 `revision`、`enabled`、`run_as`、`requires_running`、`container_access`、`env_names_json`、`timeout_sec`（默认 `600`）、`max_bytes`（默认 `1073741824`）、`updated_at`。替代旧 `backup_template_settings`。 |
| `backup_template_approvals` | `(template_id, template_version)` 复合主键，随模板删除。旧版本审批历史表，为升级/回滚兼容保留；新版不读取、不写入、不作为执行条件。安全配置摘要仍由模板完整快照与当前 `run_as`、`container_access`、`env_names` 计算。 |
| `backup_plans` | `id` 主键。更新比较 `revision`。`name`、`enabled`、`cursor`、`next_at`、`created_at`、`deleted_at` 独立存储。`plan_json` 保存计划快照，含时区、Cron、补跑、重试、保留、通知、顺序分组和规则。 |
| `backup_members`、`backup_rules` | 分别以 `(plan_id,member_id)`、`(plan_id,rule_id)` 为主键。`(plan_id,workload_id)` 唯一。`member_json` 保存来源、前置集合、失败处理和保留覆盖（不含脚本方法与内容模式字段）。`rule_json` 保存成员集、压缩、目的地和保留。 |
| `backup_publications` | `workload_id` 主键，随实例删除。保存最近一次成功发布的 `version`、`revision`、`task_id`、`release_digest`、`spec_json`、`env_json` 和 `desired_state`。与可编辑配置分开保管，仅按已批准 `env_names` 白名单透传。 |
| `backup_triggers` | `(plan_id,scheduled_at)` 主键，`status` 记录触发结果。`from_at` 标明缺口起点，`batch_id` 可空。游标、触发和批次在同一事务内推进。 |
| `backup_batches` | `id` 主键。`plan_id` 可空，`plan_revision` 非空。保存 `trigger`（`scheduled/manual/catch_up/retry`）、`scheduled_at`、`origin_id`、冻结的 `snapshot_json`、`status`、`cancelled`、`summary_json` 及创建、开始、完成时刻。`queued/running/needs_review` 按计划设部分唯一索引。 |
| `backup_items` | `id` 主键，`(batch_id,member_id)` 唯一。保存 `workload_id`、`server_id`、`source_json`、`status`、`reason`、`blocked_by` 和可空 `backup_id`。 |
| `backup_attempts` | `id` 主键兼远端操作号，`(item_id,seq)` 唯一，`task_id` 非空时唯一。保存 `systemd_unit`、`run_json`、`stage`、`bytes_done`、可空 `bytes_total`（本轮压缩归档字节；入库后不覆盖为原始大小）、`progress_json`、`reason`、`retry_at`、`reconcile_count` 及创建、更新时间。 |
| `backup_claims` | `workload_id` 主键，`operation_id` 唯一。保存 `server_id`、`reason`、`evidence` 和 `exporting`。`exporting=1` 时 `server_id` 唯一。占用阻止绕过队列的整机删除和实例变更，任务中断不级联清除。 |
| `backup_abandonments` | `operation_id` 主键，`workload_id`、`server_id` 非空。管理员确认机器已销毁后登记，后台核对并补写 `server_destroyed` 日志后删除匹配行。 |
| `workload_backups` | `id` 主键，`attempt_id` 非空时唯一。`source_kind` 为 `workload/import`。保存来源、计划、批次、模板与版本、部署修订 `deployed_revision`、记录修订 `revision`、`data_at`、`source_verified`、`saved_at`、`manifest_digest`、`archive_digest`、`size_bytes`、`entry_count`、`status`、`protected`、`verified_at`、`metadata_json`。**移除旧 `method_id`、`format`、`format_version`、`content_mode` 列。** |
| `backup_objects`、`backup_object_members` | 对象 `id` 主键，`kind` 为 `original/archive/copy`。`(store_id,relative_path)` 唯一，`parent_id` 引用原归档。另存 `rule_id`、`digest`、`size_bytes`、`status`、`verified_at`、`created_at`。成员关系以 `(object_id,backup_id)` 为主键。 |
| `backup_refs` | `(holder_kind,holder_id,backup_id,object_id,template_id,version)` 为主键，未用的引用列取空串或 `0`。读取、验证、下载、归档、复制、重试证据和恢复绑定期间限制删除。 |
| `backup_restores` | `id` 主键，`workload_id` 唯一。冻结 `backup_id`、`template_id`、`target_version`、`restore_mode`（`script`/`extract`）、`extract_subdir`、`approval_digest`（兼容字段名，实际为执行绑定摘要）、`manifest_digest`、`binding_digest`。另存 `revision`、`phase`、`task_id`、`systemd_unit`、`receipt_json`、`consumed_at`、`awaiting_start`、`verification`、`checks_json`、`verified_at`、`created_at`。**移除旧 `restore_profile_id`、`profile_json`、`cleaned_at` 列。** 删除实例时触发器释放其恢复引用，删除未执行的 `bound` 绑定并将未消费的其他阶段改为 `abandoned`。 |
| `backup_requests` | `request_key` 主键。`action` 和 `digest` 绑定请求及范围，`created_at`、`status`（`0` 表示尚无结果）、`result_json`。资源删除后保留去重事实。 |
| `backup_operations` | `id` 主键。`kind` 区分导入、校验、索引核对、删除、清理、复制重试、通知重试与冻结切换。保存 `status`、`stage`、`target_id`、`request_id`、`request_digest`、`bytes_done`、`bytes_total`、`reason`、`result_id`、`created_at`、`updated_at`、`expires_at`、`metadata_json`。 |
| `backup_import_entries` | `(operation_id,entry_index)` 主键，`(operation_id,relative_path)` 唯一。保存 `entry_type`（`file/directory`）、`size_bytes`、`declared_sha256`、实收 `sha256` 和 `received`。有效期 `24` 小时。 |
| `backup_events` | `(operation_id,sequence)` 主键，保存 `backup_id`、`kind`、`reason`、`created_at`。 |
| `backup_notifications` | `(event_id,destination_id)` 主键。保存白名单载荷 `body`、`status`、`tries`、`next_at` 和 `reason`。 |

注：旧表 `backup_template_settings` 与 `backup_recovered_templates` 在新版结构中不再使用（冻结切换时随旧索引元数据一并清理）。

#### 状态与事务边界

- 批次 `queued → running → succeeded / partial / failed / cancelled`。存在结果不明项优先展示 `needs_review`，仍占用计划，核实后重算。全部必要项、归档和副本成功才成功。至少一份有效但缺必需结果为部分成功。无有效结果且有失败则失败。取消保留已完成结果。通知失败只追加告警。
- 项 `waiting → queued → running → succeeded / failed / skipped / cancelled`。不明进入 `needs_review`。三步尝试的 `stage` 依次为 `prepared → exporting → sealed → fetching → indexed → acknowledged`，明确失败记为 `failed`。管理机二次安全校验、发布与索引提交发生在 `fetching` 与 `indexed` 之间；`indexed` 已可用，远端清理滞后单独可见。断线后从 `sealed` 直接续取，不重跑导出脚本。
- 本地操作 `queued → running → succeeded / failed / cancelled / needs_review`。导入提交前为 `uploading`，支持按文件续传。Webhook 单独记录 `pending/sent/failed`。
- 备份 `staging → available → deleting → deleted`。校验异常或来源冲突进入 `quarantined`，重新核实前禁止恢复和自动清理。文件已验、发布完成、业务验证为三种独立证据。
- 恢复 `bound → deploying_files → uploading → restoring → publish_intent → consumed`（异常为 `failed`、`needs_review`、`abandoned`）。发布成功与消费标记同一管理机事务提交。停止状态也消费，另记 `awaiting_start`。应用验证 `unverified/passed/failed` 独立记录。取消绑定仅在未产生远端副作用时允许。
- 每个破坏性操作先在写事务内抢占并复核活动引用。长时间 I/O 不跨数据库写事务。下载和恢复持有只读引用。

#### 文件发布、索引与回滚

库根独立于 `data_dir` 与系统更新 `backups/`。主库和每个目的地均有独占锁 `.lock`。根标识 `store.json` 记录 `id`、`role`、`destination_id`、`format_version`、`device`、`mount_point` 和 `identity`。Linux 使用设备号和根目录 inode 绑定身份，从 `/proc/self/mountinfo` 核对设备来源与挂载点。运行中重新核对根身份和标识文件摘要，清理不得跨越嵌套挂载。

| 相对位置 | 内容 |
| --- | --- |
| `.staging/<operation_id>/` | 同文件系统私有暂存区。导出以尝试 ID 为操作号。未完成内容不列为可用。 |
| `.staging/deleting-<operation_id>/` | 持久删除意图对应的隔离区。删除中断后按同一意图、对象和目录继续核对。 |
| `plans/<plan_id>/<batch_id>/<workload_id>/<backup_id>/` | 原件含 `manifest.json` 和 `archive.tar.gz`（**统一单一归档模型，不再产生 `deployment/` 完整灾备包目录**）。无计划的单项使用 `manual/<batch_id>/<backup_id>/`，导入使用 `imports/<backup_id>/`。 |
| `archives/<plan_id>/<batch_id>/<rule_id>/<object_id>/` | `manifest.json` 和 `payload.tar` 或 `payload.tar.gz`。归档内每个成员以 `<backup_id>/` 为顶层，含原件清单和对应归档。 |
| `<primary_store_id>/<copy_object_id>/` | 副本根相对路径。原样存放归档清单和归档文件，副本有独立对象 ID。 |
| `journal/<sequence>-<operation_id>.json` | 主库独立日志。序号为左侧补零的 20 位十进制数字。每条含 `store_id`、`sequence`、`previous`、`operation_id`、`stage` 和 `created_at`，按阶段追加非敏感身份、位置、记录与校验信息。 |

1. 核对根身份并预留空间。把清单与归档写完、同步文件和目录，逐项复算，记持久意图。仅在同一文件系统内以禁止覆盖的原子改名发布，落稳父目录后写完成日志，再提交索引。跨设备复制在目标根重新暂存、校验和发布。
2. 独立日志先于远端不可逆操作、保护变更和删除。首次业务写入前（不含安装自检与只读预览）在 `<data_dir>/.stackpier-backup-used` 原子登记主库 UUID，文件权限 `0600`。安装快照和平台回滚不得覆盖、降级或清除该标记。
3. 启动检查冻结态、日志连续性、UUID、数据库进度和未决意图。冻结态期间禁止自动重放任何写入或清理；非冻结态下按原意图和摘要幂等核对并补登记未完成提交。
4. 导出 `exporting` 与恢复 `uploading/restoring/publish_intent` 表示可能已有远端副作用，只给仍未核实的操作补占用。`acknowledged`、`resolved` 和 `server_destroyed` 只解除身份匹配的占用。

#### 归档与保留

按[产品设计 §4.9](../product/product-design.md#49-m7-备份管理)保留原件或生成 `tar`、`tar.gz`。所有备份对象均不加密。先完整回读归档，逐个成员核对实际文件、长度及摘要，确认可以单独提取，再将归档计入有效副本。

以计划和来源 ID 分区。按实际采集时间降序，时间相同按备份 ID 确定顺序。最近 7 份包含最新原件。同一备份有多份副本仍只计一次。按时长从成功采集结束起算。日历按计划时区取每日最后一份成功记录，保留含今天的最近 7 天、当月 1/8/15/22/29 日、上月尚未被当月对应成功记录替代的日期，以及含本月的最近 6 个自然月的 15 日。成员覆盖优先于计划，归档和副本规则再独立算一次。

清理时先求必须保留的备份集合，再为每份保留已验证可读取的对象与指定副本。最新原件、保留期内未归档的历史原件、仍被保护或引用的对象、手工备份、导入记录及最后一份有效备份不得自动删除。共享归档只要有一个成员还依赖它就保留整包。自动清理仅在整批成功后执行，先算候选再逐个重验。不得将源删除传播到第二盘。容量预检按每个文件系统分别累计原件、在途暂存、归档上界、并发预留和最小余量，超限中止并保留上一份有效数据。

### 5.5 M8 证书与凭据

对应[产品 §4.10](../product/product-design.md#410-m8-证书管理)、[架构 §9.4](../architecture/architecture-design.md#94-m8-证书管理)和[HTTP §4.10](api-protocol-spec.md#410-m8-证书管理接口)。

#### 版本与配置归属

沿用 `stackpier_metadata.format_generation='M6'`，M8 的 `schema_version=7`。按 §5.3 先只读识别库及完整结构。支持的旧库依次通过既有迁移到 6，再事务性建立证书表、索引与约束，校验后推进至 7。新库直接建立相同最终结构。失败不得留下半套表或空库替代。M5 及更早、不明、超出支持范围或结构不符的库拒绝打开。升级不改已有任务动作、M7 业务库格式、服务器或工作负载内容，不扫描旧脚本，不自动注册账户、导入材料或发起外网请求。

`data_dir` 决定根路径，无单独的远程证书目录配置。全局检查时刻和已选通知 ID 由 SQLite 持有，HTTPS 地址与凭据文件仍由 §5.4 的 `backup_webhooks` 持有。默认无选中目的地。禁用或缺失通知配置不应使签发结果失效。日检、窗口和通知策略见[产品 §4.10](../product/product-design.md#410-m8-证书管理)。

#### 关键关系与约束

物理列、索引、约束和初始值见 [certificate.sql](../../internal/store/certificate.sql)。下表按业务含义列出持久化信息，包括保存在 `data_json` 中的字段。内部资源 ID 用 UUID 文本，供应商 ID 按原值存文本，修订为递增整数。可修改对象保存创建及更新时间。有效期、截止时间与调度游标按同一绝对时刻比较，对外显示按 HTTP 时间合同。无当前版本、未开始或尚无结果时相应列为空，不用占位版本或零时间。

| 表 | 关键字段与约束 |
| --- | --- |
| `cloudflare_credentials` | `id`、名称、备注、启用状态、修订、认证加密的 Token、最近验证时间和结果。引用或清理责任未解除时限制删除 |
| `certificate_accounts` | `id`、名称、`environment`、邮箱、账户 URL、密钥引用、条款 URL 与确认时刻、状态和修订。环境固定，注册成功后环境与账户 URL 组合唯一 |
| `certificate_settings` | 单例，`check_time`、`webhook_ids`、修订及日检游标。时区固定为 `Asia/Shanghai`。`key_id` 记录本机加密密钥标识 |
| `certificate_key_operations` | 主键 `(kind, id)`。在创建账户、订单或能力探测工作目录前登记唯一 `workspace`，记录目录身份 `identity` 和密文摘要 `digest`。异常退出后核实原目录及使用关系，确认已清除再撤销登记 |
| `certificates` | `id`、名称、唯一规范目录名、来源、主域名、有序附加域名、算法、账户引用、自动续签开关、正整数提前天数、配置修订、当前版本引用、下次检查和重试时刻。域名去重，手动管理允许无账户 |
| `certificate_dns_bindings` | 主键 `(certificate_id, zone_id)`，保存 Zone 名称与凭据 ID。多个域名可共用一条绑定，跨 Zone 能独立选凭据。禁止账户或凭据级联删除证书 |
| `certificate_versions` | `id`、`certificate_id`、单调递增序号、来源、实际 SAN、序列号、叶证书 SHA-256、签发者、算法、生效及到期时间、执行 ID、清单摘要与材料引用。证书内序号唯一，当前指针必须属于本证书，内容不可变。完整材料判重，不能只看叶证书指纹 |
| `certificate_runs` | 执行 ID、修订、动作、触发来源、证书或账户 ID、原执行 ID、配置快照、前后版本、当前阶段、状态、分阶段结果、脱敏原因、起止时间、下一次重试。活动执行与目录排他，按证书和时间索引，定时触发按证书、策略修订、时刻去重 |
| `certificate_orders` | 关联执行、环境、账户、域名快照、建单意图、订单及授权 URL、Finalize URL、证书 URL、原 CSR 与摘要、加密订单密钥引用、到期时刻、提交意图和 CA 状态。已知订单 URL 在环境与账户内唯一 |
| `certificate_challenges` | 关联订单、授权、Zone、凭据修订、规范 TXT 名、值摘要、操作标识、记录 ID、归属、创建及清理进度。按 Zone 和名称协调，不能对名称单独设唯一约束。保留同名多值及共享记录的授权依赖，借用值不产生删除权 |
| `certificate_file_operations` | 操作 ID、执行 ID、目录名和身份、原版、候选版、范围摘要、阶段及已核实结果。发布、恢复和删除意图先于文件切换，未完成操作保护所引用材料及目录 |
| `certificate_requests` | 请求键、动作、资源、规范请求的受保护摘要、首次受理状态和结果引用，唯一键阻止重复受理。不保存明文敏感输入 |
| `certificate_notifications` | 事件、证书及版本、阈值、目的地 ID、状态和重试时刻。每个事件向同一目的地只登记一次，首次发布前以证书和故障事件识别 |

M8 本地证书业务表不引用服务器、工作负载或远端任务。清理受保护版本前复核当前指针、待发布引用及所有在途操作。彻底删除完成后，相关记录只留审计与请求去重所需的最少脱敏信息，不保留可恢复私钥的副本或重新执行的授权。未决挑战不能因删除执行历史而免除清理责任。

#### 状态与恢复依据

| 字段 | 枚举与约束 |
| --- | --- |
| `source`、`key_algorithm` | `acme`、`import`。算法为 `ec_p256`、`rsa_2048`。版本取实际来源，证书取当前管理方式 |
| `validity` | `unpublished`、`not_yet_valid`、`valid`、`expiring`、`expired`、`invalid`。由实际材料和时间计算。到达首次到期提醒阈值时标记即将过期，若续签窗口更早则以窗口起点为准 |
| `directory_state` | `unpublished`、`consistent`、`missing`、`mismatch`、`needs_review`。必须核对目录与清单，不能由指针推断发布成功 |
| `renewal_state` | `enabled`、`paused`、`needs_review`、`not_applicable`。人工恢复后与当前指针一并置为暂停，纯导入仍不自动下单 |
| `cleanup_state` | `not_required`、`pending`、`completed`、`needs_review`。按各授权记录汇总，清理待办不回退已发布版本 |
| `status`、`stage` | 本地执行从 `pending` 到 `running`，结果为 `succeeded`、`skipped`、`failed` 或 `needs_review`。阶段区分预检、账户、订单、DNS、验证、签发、校验、文件发布、清理和通知。独立保存 CA 订单状态。结果未知只能先核实原执行 |
| `needs_attention` | 汇总无效、过期、文件异常、未决故障、清理待核实等情况。正常暂停不单独构成失败。与有效期分开统计 |

#### 当前目录与读取约定

根目录采用 `<data_dir>/cert/`，遵循[数据模型 §1](#1-json-配置文件格式)的路径解析规则。标准安装的根目录为 **`/opt/stackpier-server/data/cert/`**。自定义数据目录或隔离测试实例使用各自的根目录，禁止回退到生产绝对路径。控制台显示解析后的绝对路径。

以同时覆盖 `example.com` 和 `*.example.com` 的一张证书为例，两者共用以下四个文件。

| 固定路径 | 内容 |
| --- | --- |
| `/opt/stackpier-server/data/cert/example.com/cert.pem` | 一张叶证书 |
| `/opt/stackpier-server/data/cert/example.com/chain.pem` | 从叶证书的签发者开始排列的中间证书链，不含叶证书和根证书 |
| `/opt/stackpier-server/data/cert/example.com/fullchain.pem` | `cert.pem` 后按顺序拼接 `chain.pem` |
| `/opt/stackpier-server/data/cert/example.com/privkey.pem` | 与叶证书配对、无口令的 PEM 私钥，统一输出 PKCS#8 |

常见 HTTPS 服务只需复制 `fullchain.pem` 和 `privkey.pem`。文件名不含域名、时间或版本号。首次成功发布前不创建供业务读取的空目录。后续签发、导入新版本、恢复历史版本都沿用相同入口。

**名称与路径。** 显示名、内部 UUID 和目录名分开。目录名默认取去掉开头 `*.` 的小写主域名，创建时可自定义。只接受单个安全目录名，拒绝绝对路径、路径分隔符、点开头、控制字符、路径回退及保留名称。以规范化后的名称唯一占用目录。同域名的另一张证书需要显式选择不同目录。已有未登记目录不自动接管或覆盖。

**路径稳定性。** 创建后固定目录名。修改显示名、调整域名、续签和恢复历史版本均不改变路径。变更整个 `data_dir` 属于管理机迁移，需由管理员协调全部读取方。彻底删除后同名路径的复用规则见[产品 §4.10](../product/product-design.md#410-m8-证书管理)。

### 2.2 文件权限与复制一致性

- 标准安装下，当前证书目录和四个文件的属主、属组均为 `stackpier:stackpier`。目录权限 `0700`、私钥 `0600`、三个公开证书文件 `0644`。每次发布和恢复都要核对权限。即使公开证书为 `0644`，普通服务账号也不能直接穿过该目录。
- **读取授权。** 各服务通过有读取权限的进程（`stackpier` 或 root）复制指定文件，在自己的目录按需设置副本权限。不把管理账号交给各服务，不放宽整个 `data/` 的权限，不向读取方暴露 SQLite、历史区或账户目录。
- 四个文件只供读取。读取方将副本放到自己的目录，禁止改写当前目录、占用临时文件名或通过硬链接共用可写文件。不要把整个 `cert/` 递归复制出去。
- **目录一次切换仍可能遇到跨版本读取。** 读取方若先打开证书、切换后再按路径打开私钥，可能拿到两代文件。建议先固定同一个目录句柄并相对读取，复制到私有暂存区，确认完整链、叶证书与私钥匹配，再替换自己的副本。按路径逐个复制时还应核对复制前后叶证书指纹及副本指纹。文件消失、指纹变化或不匹配时丢弃整批并重试，保留原有可用副本。
- StackPier 不保证旧目录句柄或单文件挂载长期跟随新版本。读取方每轮从固定路径重新打开，不能以曾经复制成功推断后续自动同步。

#### 私有材料与平台快照

| 目录 | 用途 |
| --- | --- |
| `cert/.accounts/<账户 ID>/` | 加密的 ACME 账户私钥，按环境隔离 |
| `cert/.history/<证书 ID>/<版本 ID>/` | 不可变版本，保存证书链、加密私钥和不含密钥正文的清单，含当前版本的恢复来源 |
| `cert/.staging/<操作 ID>/` | 订单私钥、候选文件、切换前后的临时目录及恢复材料，仅服务账号可用 |

隐藏目录均为私有实现细节，不承诺路径稳定。当前目录只发布四个 PEM 文件，版本清单、DNS 凭据、账户私钥和操作记录均不得混入。

管理机的证书加密密钥文件 `<data_dir>/.certificate.key` 独立于登录主密钥及环境历史密钥，仅服务账号可读写（`0600`）。认证加密绑定对象和用途，密文须能识别所用密钥、格式与认证参数。禁止把密钥、原始 Token 或私钥写入普通 SQLite 字段。明文当前文件和交换时短暂材料的保护规则见[架构 §9.4](../architecture/architecture-design.md#94-m8-证书管理)。

平台快照须能核对证书状态、数据库与解密材料是否成套，保护级别按含明文私钥处理。恢复前同时核验当前实例和目标快照，已有证书状态时禁止恢复到不认识这些数据的版本，禁止用空密钥或旧密钥覆盖无法核实的状态。兼容恢复后逐项重核订单、挑战与本地文件，禁止直接重放旧写入。M7 业务备份的独立存储和回滚标记保持原规则。

---

### 5.6 M9 服务器证书同步

沿用 `format_generation='M6'`，`schema_version=8`。从 7 事务迁移，保留原任务、外键、索引和组合唯一键，扩展 §3.6 的动作约束。新库与逐级升级库结构一致。旧证书默认无同步关系，不扫描或下发。未知版本与残缺结构拒绝启动。不得让不识别同步状态的程序直接打开新库；平台恢复预检须防止静默丢失关系和未决操作。恢复时适用[架构 §9.5](../architecture/architecture-design.md#95-m9-服务器证书同步)。

| 持久对象 | 最小字段与约束 |
| --- | --- |
| `certificate_sync_targets` | UUID 主键，`certificate_id/server_id` 外键限制删除，二者联合唯一。配置修订 `revision`、`auto_sync`、目标身份快照、受管目录身份、`verified_version_id/verified_at`、最后任务及尝试时间、未决标识、创建与更新时间。配置变化递增修订。 |
| `certificate_sync_pending` | 每关系至多一个待办，持久保存来源发布 ID、版本 ID、授权修订。首次发布、恢复与补记按原发布操作 ID 去重。接收顺序以本地提交顺序为准。旧完成回执不得复活已消费的待办。 |
| `tasks` 与 `certificate_sync_tasks` | `action=certificate_sync`，工作负载及模板字段为空，不写工作负载执行快照。扩展表以任务 ID 为主键关联任务，保存 `target_id,certificate_id,server_id,trigger,publication_id,version_id,before_version_id,verified_version_id,retry_of,stage,result,reason,notification_state` 及内部操作标识、授权和切换证据。每关系最多一个在途任务，任务受理与领取待办同事务。 |
| 请求与通知 | 同步写请求持久保存 UUID 键、操作与作用域、请求摘要、受理回执。复用 §5.5 的去重与通知语义，按实际任务 ID 独立索引，不伪造本地证书执行。 |

- 关系 `state` 优先级依次为未决或恢复冻结 `needs_review`、在途 `syncing`、无发布 `waiting`、最近一次当前发布尝试失败 `failed`、当前版本核验一致 `synced`、其余 `pending`。自动开关独立。过去成功的 ID 和时间不表示当前远端仍一致，失败或检测到偏差后不得仅凭旧 ID 显示已同步。只读核实确认未落盘或仍是已知旧代时，以 `failed` 或 `rolled_back` 结束，解除未决并允许重新同步。未决结果由核实任务消解，冻结授权不得靠核实自动恢复。
- 任务沿用 §4.3。`trigger` 为 `publish/manual/retry/reconcile`，阶段 `preflight/transfer/verify/switch/readback/rollback/reconcile`。终态 `succeeded` 对应 `synced/unchanged`；`failed` 对应 `failed/rolled_back/needs_review/superseded`。`superseded` 表示旧意图被替代，不计入新发布故障。中断任务保留原始证据和后续核实关联，不能只标记普通中断并重写。通知状态沿用 M8。
- 原因使用固定安全分类，如 `server_offline, identity_changed, permission_denied, path_conflict, source_invalid, transfer_failed, verification_failed, switch_failed, rollback_failed, outcome_unknown`。任务时间沿用 §3.6。历史版本 ID 仅作追溯，活动任务结束后不无限阻止 M8 历史清理。解除关系保留脱敏任务历史，整机删除沿用任务级联规则。禁止持久化私钥副本、可重放凭据及未过滤的远端输出。

---

## 6. 待评审事项

当前一期（`P0`）数据模型与配置规范待评审事项已全部确认并整合至上述对应章节。

M6 数据模型待评审事项已全部确认，见 [§5.3 M6 项目与版本](#53-m6-项目与版本)。

M7 业务备份的配置、存储、状态与回滚边界已确认，见 [§5.4](#54-m7-业务备份)。

M8 证书、凭据及本地文件格式见 [§5.5](#55-m8-证书与凭据)。

M9 结构和状态见 [§5.6](#56-m9-服务器证书同步)。
