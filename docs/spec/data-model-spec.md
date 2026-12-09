# StackPier 数据模型与配置规范

> 定义 JSON 配置文件格式、SQLite 运行参数与迁移表、核心数据表 Schema、状态枚举流转及本地数据目录文件布局。

本文属于规范层（`docs/spec/`），只定义持久化结构与配置格式。产品行为见[产品设计](../product/product-design.md)；存储并发与状态所有权见[系统架构设计](../architecture/architecture-design.md)；HTTP DTO 见[API 协议规范](api-protocol-spec.md)；术语见[术语表](../glossary.md)。

## 目录

- [1. JSON 配置文件格式](#1-json-配置文件格式)
- [2. SQLite 运行参数与迁移约定](#2-sqlite-运行参数与迁移约定)
- [3. 数据表 Schema](#3-数据表-schema)
- [4. 状态枚举与流转规则](#4-状态枚举与流转规则)
- [5. 本地数据目录文件布局](#5-本地数据目录文件布局)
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
| `master_key` | `string` | **是** | 首次自动生成 32 字节随机 hex | 去首尾空白后必须非空（人工清空或置为空白时拒绝启动；启动时单向同步到 SQLite） |
| `max_artifact_size_bytes` | `int64` | 否 | `268435456`（256 MiB） | `>= 1024` |
| `monitor_default_interval_sec` | `int` | 否 | `30`（已确认） | `>= 5` |
| `monitor_retention_days` | `int` | 否 | `7`（已确认） | `>= 1` |
| `probe_timeout_sec` | `int` | 否 | `10` | `>= 1`；同步服务器探测最多使用 10 秒，并遵守调用方更早的截止时间 |
| `task_max_concurrency` | `int` | 否 | `4` | `>= 1` |
| `task_output_max_bytes` | `int` | 否 | `524288`（512 KiB） | `>= 4096` |

- 用户显式将数值字段写为 `0` 或负数时，必须按非法值报错拒绝启动，不得静默回退为默认值。
- 配置文件摘要打日志时，`master_key` 必须替换为 `[REDACTED]`。

---

## 2. SQLite 运行参数与迁移约定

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

服务器、工作负载、成品、任务、Docker 卷清单记录及映射目标的 `id` 由后端生成 UUID v4，存为 `TEXT`。`metric_samples.id` 与 `docker_volume_delete_results.id` 为整数，迁移版本使用完整 SQL 文件名，关联与历史表的复合键见各表说明。时间戳统一存为上海时区（`Asia/Shanghai`）的 RFC 3339 字符串 `TEXT`，例如 `2026-11-30T13:30:00+08:00`；卷观测时间的精度见 §3.5.2。所有表名与列名必须为英文 `snake_case`。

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
| `use_sudo` | `INTEGER NOT NULL DEFAULT 0` | 是否以 `sudo -n` 提权（`0`/`1`） |
| `managed_root` | `TEXT NOT NULL DEFAULT '/opt/stackpier'` | 目标机受管根目录 |
| `monitor_enabled` | `INTEGER NOT NULL DEFAULT 1` | 是否参与 7×24 监控采集 |
| `monitor_interval_sec` | `INTEGER NOT NULL DEFAULT 30` | 单机采集间隔（秒） |
| `status` | `TEXT NOT NULL DEFAULT 'unknown'` | 见 §4.1 |
| `last_error` | `TEXT NOT NULL DEFAULT ''` | 最近一次连接/探测/采集错误摘要（脱敏） |
| `os_info` | `TEXT NOT NULL DEFAULT ''` | 目标机发行版信息 |
| `arch` | `TEXT NOT NULL DEFAULT ''` | CPU 架构（如 `x86_64`、`aarch64`） |
| `cpu_cores` | `INTEGER NOT NULL DEFAULT 0` | CPU 逻辑核数 |
| `memory_total_bytes` | `INTEGER NOT NULL DEFAULT 0` | 总内存字节数 |
| `capabilities_json` | `TEXT NOT NULL DEFAULT '{}'` | `probe` 探测的能力 JSON（`sudo`/`systemd`/`docker_compose`） |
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
- 工作负载卸载不读声明来生成卷删除集。独立卷资源的声明证据、实际观测、删除回执分别保存如下。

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
| `docker_volume_delete_results` | `id` 整数主键；`volume_id`、`result`、`recorded_at` 追加记录进入执行路径的单卷删除结果。`deleted` / `in_use` / `absent` / `unknown` / `failed` 分别表示回执确认删除、占用、已不存在、无法核实和执行失败。由 `(volume_id,recorded_at DESC,id DESC)` 取最近一条。 | 盘点发现卷消失不能伪造成功删除回执；结果不是待后台重试的任务。 |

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
| `action` | `TEXT NOT NULL CHECK(action IN ('deploy','start','stop','restart','remove','trigger'))` | 异步动作类型 |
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

- 成品文件保存在本地磁盘（已确认）：`<data_dir>/artifacts/<sha256>`。
- 写入流程：先流式写入 `<data_dir>/artifacts/.tmp-<uuid>` 并同步计算 SHA-256 与校验字节上限；超过上限立即删除临时文件并返回 `413 PAYLOAD_TOO_LARGE`；校验通过后若目标 `<sha256>` 文件不存在则原子重命名落盘，已存在则复用底层文件并登记新的 `artifacts` 元数据记录。
- 删除成品元数据记录时，仅当数据库不再有任何其他 `artifacts` 记录引用相同 `sha256` 时，才物理删除磁盘文件。删除最后一条引用时，同事务写入 `artifact_pending_deletes`，提交后尝试删除文件。成功回收或确认文件已不存在后清除待回收行；失败或进程中断时，由启动清理及后续成品操作重试。

### 5.2 历史脱敏密钥与存储锁

- **`<data_dir>/.env-history.key`**：32 字节本地随机 AES-GCM 密钥文件（独立于 SQLite 与 `master_key`，文件权限 `0600`），用于加解密 `workload_env_history` 中的历史环境变量值。当 `workload_env_history` 已有记录但缺失该密钥文件时，服务必须拒绝启动；备份与恢复数据时须将 `.env-history.key` 与 SQLite 数据库文件一并保留。
- **单实例存储锁**：启动时在 `<data_dir>/.stackpier.lock` 与 `<db_path>.lock` 持有非阻塞文件锁直至进程退出，防止多个进程并发共用同一数据目录或 SQLite 数据库。

---

## 6. 待评审事项

当前一期（`P0`）数据模型与配置规范待评审事项已全部确认并整合至上述对应章节。
