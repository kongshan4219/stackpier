# StackPier 系统架构设计

> 单二进制 Go 模块化单体 + 单 SQLite 文件；以 `RemoteExecutor` 隔离纯 SSH 远端通信，以统一 `Workload` / `Driver` 与异步 `Task` 承接四类成品托管。

本文定义 StackPier 后端的模块职责边界、状态所有权、进程生命周期、远端执行机制、存储与并发调度架构及关键架构决定。用户可见行为与需求见[产品设计](../product/product-design.md)；API、数据模型与远端落盘格式见 [`docs/spec/`](../spec/api-protocol-spec.md)；通过标准见[验收与测试](../acceptance/acceptance-spec.md)；术语见[术语表](../glossary.md)。

## 目录

- [1. 总体架构与模块职责边界](#1-总体架构与模块职责边界)
- [2. 状态所有权](#2-状态所有权)
- [3. 进程模型与生命周期](#3-进程模型与生命周期)
- [4. 远端执行与隔离机制](#4-远端执行与隔离机制)
- [5. 存储架构](#5-存储架构)
- [6. 异步任务调度与并发控制](#6-异步任务调度与并发控制)
- [7. 安全边界](#7-安全边界)
- [8. 代码组织](#8-代码组织)
- [9. 关键架构决定](#9-关键架构决定)
- [10. 待评审事项](#10-待评审事项)

---

## 1. 总体架构与模块职责边界

技术栈：Go（模块要求 1.26.0）、标准库 `net/http` / `database/sql` / `log/slog` / `crypto/subtle` / `embed`、`modernc.org/sqlite`、`golang.org/x/crypto/ssh`。

```text
HTTP 客户端（包括仓库 web/ 下的 Web 控制台）
             |
       HTTP JSON API (/api/v1)
             |
  api (路由 / 封包) + auth (主密钥 Bearer Token)
             |
   +---------+----------+-----------+-----------+
   |         |          |           |           |
 server   monitor   artifact    workload      task
 台账/探测  采集/历史   成品存储    模型/同步/编排  异步执行引擎
   |         |          |           |           |
   +----+----+          |     workload/driver   |
        |               |  (systemd / compose)  |
        |               |           |           |
        +-------+-------+-----------+-----------+
                |                   |
         store (SQLite)       remote (Executor)
         本地磁盘成品库          remote/ssh (纯 Go SSH/SFTP)
                                    |
                          多台 Linux 目标服务器
```

### 模块职责

| 模块 | 唯一职责 | 不承担 |
| --- | --- | --- |
| `config` | 加载并校验 JSON 配置文件，提供脱敏配置摘要 | 写入数据库、管理业务状态 |
| `store` | 初始化 SQLite、执行嵌入式迁移、同步 `master_key`，持久化 Compose 部署证据与 Docker 卷清单 | 业务逻辑校验、HTTP 响应拼装 |
| `apperr` | 定义零内部依赖的结构化错误 `AppError` 与标准错误码常量 | 任何业务或传输实现 |
| `auth` | 基于主密钥常量时间比较拦截受保护 HTTP 请求，提供 Token 核验处理器 | 用户管理、会话签发、数据库查询 |
| `remote` / `remote/ssh` | 定义远端命令执行与文件传输抽象；通过 Go 原生 SSH/SFTP 实现连接复用、首次信任回调与指纹校验 | 业务表结构读写、驱动模板拼装 |
| `server` | 管理服务器台账 CRUD、参数校验、同步连通与能力探测、指纹更新 | 后台轮询采集、工作负载控制 |
| `monitor` | 调度 7×24 指标采集、解析主机资源输出、写入/查询/清理时间序列与离线判定 | 工作负载部署与启停 |
| `artifact` | 管理本地磁盘成品文件落盘、SHA-256 校验与元数据查询/删除保护 | 远端 SFTP 分发、源码编译 |
| `task` | 异步任务持久化、同 `Workload` 互斥锁、全局 worker 并发控制、日志截断与重启恢复 | 具体工作负载的远端命令拼装 |
| `workload` / `driver` | 统一工作负载生命周期编排、配置修订管理、状态同步，以及按类型隔离的 `systemd` / `docker_compose` 远端操作 | 直接管理 HTTP 路由或底层 SSH 拨号 |
| `api` | 注册 `/api/v1/*` 路由、解码校验请求 DTO、映射 `AppError` 为统一 JSON 响应 | 业务规则与远端命令执行 |

---

## 2. 状态所有权

下表列出各类状态的写入职责。跨模块变更须遵守对应的事务边界，例如修改服务器端点时，原映射同步凭据须在同一事务中失效。

| 状态 | 权威拥有方 | 持久化位置 | 其他组件可持有 |
| --- | --- | --- | --- |
| 运行配置与主密钥基准 | `config`（JSON 配置文件） | 二进制同目录 `config.json`（缺失时自动创建；启动时单向同步至 SQLite `system_settings`） | `auth` 中间件持有只读 `master_key` 副本 |
| 服务器配置、HostKey 指纹、在线状态与能力标记 | `server`（在线状态由 `server` 探测与 `monitor` 采集通过仓储接口更新） | SQLite `servers` | `remote` 仅通过回调请求 `server` 写回首次学习的指纹 |
| 主机资源时间序列 | `monitor` | SQLite `metric_samples` | 内存仅保留每台主机上次 `/proc/stat` 与 `/proc/net/dev` 差值快照 |
| 成品二进制文件与元数据 | `artifact` | 本地 `<data_dir>/artifacts/<sha256>` + SQLite `artifacts` | `workload` 只按 `artifact_id` 只读引用 |
| 工作负载期望配置、`config_revision`、`deployed_revision`、`observed_state` | `workload` | SQLite `workloads` | 目标服务器承载实际运行态；`observed_state` 为同步投影（服务器离线时明确呈现 `server_offline`） |
| Docker 卷使用历史、声明角色与删除结果 | `workload` 协调、经 `store` 持久化 | SQLite 独立卷清单（[数据模型 §3.5.2](../spec/data-model-spec.md#352-独立-docker-卷清单与部署挂载证据012013)） | `driver` 只返回已绑定 Engine 上的限字段观测与命令结果；`api` 不接受客户端提供的 Engine 或卷名作为删除目标 |
| 工作负载数据映射与映射目标历史 | `workload` 直接读写映射配置、引用、逐目标结果和删除回执；`server` 在端点变更事务中撤销原同步凭据，在 `managed_root` 变更时迁移草稿引用 | SQLite `workloads.data_mappings_json` 与映射目标历史表（[数据模型 §3.5.3](../spec/data-model-spec.md#353-工作负载映射目标与引用历史014里程碑-m5)） | `driver` 负责两阶段远端暂存同步、差集卸载与远端删除现场复查；`task` 在 `task_executions` 固化受理快照；恢复中断任务时，`workload` 在任务终态事务内保留 `confirmed`、`not_started`，将已开始但未确认的目标按 `unknown` 处理 |
| 异步任务队列状态与执行输出 | `task` | SQLite `tasks` | 内存仅维护正在运行任务的互斥锁与 worker 槽位 |

---

## 3. 进程模型与生命周期

StackPier 后端以**单个常驻进程**部署在 7×24 Linux 服务器上（支持在 Windows 本地开发与单测）。

### 启动顺序

1. **配置加载与存储锁**：定位当前可执行文件同目录的 `config.json`（唯一配置位置；文件缺失时自动创建并填入默认值），加载并校验配置（格式与初始化细则见[数据模型规范 §1](../spec/data-model-spec.md#1-json-配置文件格式)），打印脱敏后的启动摘要；随后创建数据目录并获取 `<data_dir>/.stackpier.lock` 与 `<db_path>.lock` 文件锁，防止多实例共用存储。
2. **存储初始化与迁移**：打开 SQLite 数据库，配置运行参数并按序执行未应用的嵌入式 SQL 迁移。
3. **主密钥同步与服务装配**：以配置文件为准同步 SQLite `system_settings` 中 `key='master_key'` 的记录，随后创建 SSH 客户端，装配服务器、监控和工作负载服务。
4. **脱敏历史初始化、成品清理与中断任务恢复**：初始化 `<data_dir>/.env-history.key` 并补齐既有在途部署的环境脱敏历史，清理残余成品临时文件与待回收摘要，再将数据库中异常遗留的 `pending`/`running` 任务统一置为 `failed`（错误码 `TASK_INTERRUPTED`）并释放对应成品引用。
5. **任务队列与监听**：启动任务 worker，注册 HTTP 路由，绑定配置的 TCP 监听地址。
6. **后台循环与 HTTP 服务**：监听绑定成功后启动工作负载状态刷新、监控采集及过期清理循环，然后对外提供 `/api/v1/*` 服务。

### 优雅退出

收到 `SIGINT` 或 `SIGTERM` 后：

1. 停止受理新探测并暂停任务领取，关闭 HTTP 监听，给在途 HTTP 请求最多 5 秒收尾。
2. 取消后台调度器上下文，等待监控采集、过期清理和工作负载刷新循环退出。
3. 给在途任务 5 秒收尾；超时后取消任务执行，等待 worker 写回终态并退出。
4. 等待已受理探测及其延迟写入结束，再关闭 SSH、SQLite 并释放存储锁。

---

## 4. 远端执行与隔离机制

### 4.1 远端抽象层（`RemoteExecutor`）

`RemoteExecutor` 是远端抽象层的架构名称。`remote.Executor` 提供命令执行与主机公钥指纹读取，`remote.Uploader` 提供流式上传，`remote.StreamExecutor` / `remote.SplitStreamExecutor` 提供命令输出流，`remote.DuplexExecutor` 提供同一连接上的双向通信。业务层与驱动层须通过这些接口访问目标机。

- **生产实现**：`internal/remote/ssh` 基于 Go 原生 SSH 与 SFTP，维护按服务器复用的长连接池与空闲回收机制，不依赖宿主机 `ssh`/`rsync` 命令行。
- **测试替身**：传输层测试使用进程内真实 Go SSH Server；业务层与 HTTP 集成测试注入 Mock `RemoteExecutor`，不触碰真实网络主机。

### 4.2 SSH 首次信任与后续校验

- **首次连接（指纹为空）**：无论由 `probe`、后台监控还是工作负载操作触发，当 `servers.host_key_fingerprint` 为空时，SSH 拨号默认接受对端主机公钥，并通过持久化回调立即将 SHA-256 指纹写入 SQLite；**若持久化回调失败，必须立即中止建连，不得继续执行远端命令**。
- **后续连接（指纹非空）**：严格比对对端公钥指纹与已存指纹；不匹配时立即拒绝连接并返回结构化 `HostKeyMismatchError`（携带期望指纹与观测指纹）。
- **指纹更新**：用户确认目标机重装或换密钥后调用 `trust-host-key`，只需传入显式布尔标记（表示本次预期指纹变更），后端重新建连抓取当前远端公钥指纹并覆盖写入 SQLite；未传确认布尔值或值为 `false` 时拒绝更新。

### 4.3 非 `root` 与 `sudo` 执行模型

- 当服务器配置 `use_sudo = true` 且 SSH 登录用户非 `root` 时，架构假设该用户具备免密 `NOPASSWD: ALL` 权限，统一使用非交互 `sudo -n` 执行提权命令，不维护受限 `sudoers` 命令白名单。
- **SFTP 中转原子落盘**：Go 原生 SFTP 会话始终以 SSH 登录用户身份运行，无法直接写入 `/etc/systemd/system/` 或 `root` 属主的 `<managed_root>`。当需要提权落盘时，驱动先经 SFTP 将文件传至目标机临时目录（`/tmp/stackpier-stage-<task_id>-<rand>`），再通过 `sudo -n install` / `sudo -n mv` 原子移动到目标路径并设置属主与权限；任务结束时无论成败均清理临时目录。
- **Docker 权限回退**：执行 `docker_compose` 时，若当前用户无 Docker Socket 访问权限且 `use_sudo = true`，自动切换为 `sudo -n docker compose`。

### 4.4 探测与部署期权限检查分离

- `POST /api/v1/servers/{id}/probe` 从入口查询、SSH 执行到响应前写库共用一个截止时间，最多 10 秒。它采集主机信息与 `sudo`、`systemd`、`docker_compose` 能力。读取服务器后用尽时限，接口返回 `504 SSH_TIMEOUT`，后台在有限时限内补写离线状态。同步和延迟的失败写入都会核对端点和观测世代，避免过期失败覆盖较新的成功记录。
- 目标机缺少 `sudo` 或 `docker compose` 不导致 `probe` 整体失败（例如纯监控服务器或仅跑 Docker 的服务器仍可正常接入）；实际部署需要对应权限的工作负载前再校验并拦截。

### 4.5 受管命名空间强隔离

驱动在执行工作负载的写入、启停、日志或卸载命令前，必须先通过公共命名空间校验辅助函数确认目标路径严格位于 `<managed_root>/workloads/<slug>/` 内、单元名严格匹配 `stackpier-<slug>.(service|timer)`、Compose 项目名严格匹配 `stackpier-<slug>`（细则见[远端运行时规范](../spec/remote-runtime-spec.md#2-受管命名空间与路径约束)）。

### 4.6 卷的发现范围与引用检查

卷清单属于服务器，不是 Compose 项目的卸载清单。`workload` 从部署记录定位绑定的项目，`driver` 检查这些容器的实际挂载；已有历史卷即使项目已卸载也可以复查。全 Engine 的容器检查只为判定已知卷或受管目录是否被引用，不将平台外的容器或它的其他卷纳管。声明用来说明角色，不能代替实际挂载观测；列表快照用来展示，不能代替执行前的复查。

远端调用不能与本地事务一起提交。项目挂载按完整项目快照记账，卷状态按单卷现场检查写入；刷新出错可返回错误，不要求回滚已确认的其他卷。失败保留最后成功观测，旧盘点不能覆盖新结果。平台内须协调同服务器的刷新、角色变更和单卷删除，避免在执行中使用失效的删除资格。单卷删除绑定持久化记录中的 Engine 与实际名，不能依赖工作负载互斥锁排除其他 Docker 客户端。删除中遇占用、身份无法确认或回执丢失时不得宣告成功，也不由后台重试。具体远端约束见[运行时 §3.3](../spec/remote-runtime-spec.md#33-docker_composedocker-compose-项目)。

### 4.7 部署文件同步与映射目标边界

- **两阶段远端落盘**：`deploy` 同步由 `workload` / `driver` 经统一 `RemoteExecutor` 完成，零外部 `ssh`/`rsync` 依赖。阶段一全量扫描后端源（跟随软链并拦截循环链、断链与特殊文件）、上传至任务私有远端暂存区并校验目标碰撞与挂载点；阶段二按序写入正式目标（保留源权限、按 `run_user` 设属主）；全部成功后才进入工作负载新版程序部署。正式写入中断不承诺整批回滚，持久记录失败阶段与逐目标结果。
- **受管边界与 Compose 外部 bind 分离**：首版 `data_mappings` 远端目标仅允许相对路径，严格位于 `<workload_dir>` 内，不突破 `D11`。通过路径核验的外部 `bind` 挂载由管理员维护，StackPier 的同步、追踪与卸载清理均排除这些路径。工作目录祖先和与受管树重叠的别名由驱动拦截，见[远端运行时规范 §3.3](../spec/remote-runtime-spec.md#33-docker_composedocker-compose-项目)。
- **保目标差集卸载与同服务器协调**：卸载保留受保护映射目标及必要父目录，差集清理 `<workload_dir>` 内其余文件与目录，挂载点与外部占用检查按实际待删范围执行；同 `slug` 有 `synced` 或 `unknown` 的映射目标且尚无 `deleted` / `absent` 回执时阻止创建。新建草稿及编辑未部署且从未进入远端变更阶段的草稿时，在写入工作负载前只读核验工作目录路径。首次部署在远端变更前独立复查。路径已存在或无法核验时中止相应操作。服务器级「远端内容删除」与同服务器在途 `deploy`/`remove` 互斥并做串行写回协调；详见[运行时 §3.5](../spec/remote-runtime-spec.md#35-工作负载数据映射同步差集卸载与远端清理里程碑-m5)。

---

## 5. 存储架构

- **SQLite 引擎**：使用纯 Go 驱动 `modernc.org/sqlite`，零 CGO 依赖。
- **并发策略**：开启 `PRAGMA journal_mode=WAL`、`PRAGMA foreign_keys=ON`、`PRAGMA busy_timeout=5000`；写入路径通过单连接（`SetMaxOpenConns(1)`）或读写分离连接池串行化写入，规避 `SQLITE_BUSY`。
- **Schema 迁移**：版本化 SQL 文件通过 `//go:embed` 打入单一二进制，启动时在事务中按文件名升序幂等执行并登记于 `schema_migrations` 表（Schema 细则见[数据模型规范](../spec/data-model-spec.md#3-数据表-schema)）。
- **成品与数据目录文件**：上传的二进制文件以内容寻址形式保存于本地磁盘 `<data_dir>/artifacts/<sha256>`，SQLite 仅保存元数据，避免数据库膨胀；数据目录另维护单实例存储锁（`.stackpier.lock`、`<db_path>.lock`）及用于历史环境变量脱敏的本地密钥 `.env-history.key`（布局与备份恢复要求见[数据模型规范 §5](../spec/data-model-spec.md#5-本地数据目录文件布局)）。

---

## 6. 异步任务调度与并发控制

- **异步边界**：工作负载的变更动作（`deploy`、`start`、`stop`、`restart`、`trigger`、`remove`）一律先在 SQLite 创建 `pending` 状态 `Task` 后立即返回 HTTP `202`，由后台 worker 异步执行并实时落盘结果。服务器级卷刷新、单卷删除，以及映射目标的远端内容删除和删除历史记录均为独立的同步请求，不复用 `remove`、不返回工作负载任务。
- **部署修订与同步快照**：受理 `deploy` 时固定 `config_revision`、该版完整配置（含 `data_mappings` 快照）及其引用的成品；执行时重读后端本地源内容，即使修订号未变也执行同步。排队和执行期间允许编辑期望配置，活跃任务引用的成品受删除保护。部署成功仅将 `deployed_revision` 更新为实际部署的修订，失败时保留上次成功修订并持久化失败阶段与逐目标同步结果。
- **同工作负载与同服务器互斥**：同一 `Workload` 同一时刻只允许存在一个 `pending` 或 `running` 状态的任务；并发提交返回 `409 Conflict`（`WORKLOAD_BUSY`）。同服务器存在在途 `deploy` 或 `remove` 时，映射目标远端内容删除返回 `409 Conflict`（`details.reason = workload_busy`）。
- **全局并发限制**：不同服务器或同一服务器上的不同工作负载可并发执行，由固定大小的内存 worker 池控制上限（默认 `4`），避免突发大并发耗尽 SSH 连接或目标机 I/O。
- **输出日志保护**：任务执行过程中的远端 stdout/stderr 流式追加并做长度上限控制（默认保留尾部 512 KiB，即 524288 字节），防止失控输出撑爆 SQLite。
- **监控与状态同步调度**：
  - 监控采集调度器按每台服务器的 `monitor_interval_sec`（默认 30 秒）异步并发拉取，单次超时 10 秒，连续失败 3 次置为 `offline` 并退避重试，单机故障不阻塞其他服务器。非默认 `probe_timeout_sec` 下后台采集时限的实现差异见[产品设计 §4.3](../product/product-design.md#43-持续状态监控)。
  - 监控过期清理任务每小时运行一次，删除早于 `monitor_retention_days`（默认 7 天）的样本；
  - 工作负载状态同步每 60 秒触发一次，变更任务完成也会唤醒刷新循环。每批按服务器分组，最多并发刷新 `task_max_concurrency` 台服务器，组内逐个同步，以免一台慢服务器占满并发槽位。离线服务器跳过 SSH，其工作负载对外显示 `server_offline`。

---

## 7. 安全边界

- **传输与接口鉴权**：无用户管理与登录会话，所有受保护 `/api/v1/*` 接口必须通过 `Authorization: Bearer <master_key>` 校验（常量时间比较）；仅 `GET /api/v1/health` 免鉴权。
- **存储与日志脱敏边界**：按已确认决策，主密钥保存在 `config.json` 并单向同步到 SQLite；SSH 密码、私钥、口令及工作负载当前环境变量明文保存在 SQLite。数据库与配置文件的宿主操作系统权限（建议 `0600`）构成静态保护边界；**运行日志、错误详情、任务输出与未鉴权响应严禁出现上述任何敏感明文**。历次已受理部署的环境变量值另经 `<data_dir>/.env-history.key` 加密存于 `workload_env_history`，确保环境轮换或同 `slug` 重建后仍能持续脱敏历史任务与远端日志输出。
- **API 响应明文策略**：经 Bearer Token 鉴权通过后的服务器与工作负载查询接口允许全部明文返回 `ssh_secret`、`ssh_passphrase` 与 `env_json`，方便个人客户端直接回填编辑。
- **输入与路径安全**：严格校验 `managed_root`（拒绝 `/`、相对路径、`..`、空白与 Shell 元字符）、`slug`（仅 `[a-z0-9-]`）及 `data_mappings`（禁止 `.`/`..`、控制字符，首版远端目标仅允许相对路径且严格限定在 `<workload_dir>` 内）；所有拼入远端 Shell 的参数统一按单引号安全转义或经临时清单文件传递，杜绝命令注入与路径逃逸。本地源读取由 Linux 宿主机管理员自主授权，但同步文件内容严禁写入运行日志、错误详情与任务输出明文。
- **远端环境隔离**：敏感环境变量写入远端 `<workload_dir>/.env`（权限 `0600`）并通过 `EnvironmentFile=` / `--env-file` 加载，不拼入 `ExecStart` 命令行。

---

## 8. 代码组织

代码采用标准 Go `cmd/` + `internal/` 布局，依赖方向严格自上而下，**禁止任何包循环导入**：

```text
stackpier/
├── web/                        # React + TypeScript 控制台、npm 锁文件和浏览器验收脚本
├── cmd/
│   └── stackpier/              # 程序入口、配置加载、依赖装配、优雅退出
└── internal/
    ├── apperr/                 # 零内部依赖的统一错误模型与错误码常量
    ├── clock/                  # 统一 Asia/Shanghai (+08:00) RFC 3339 时间工具（嵌入 time/tzdata）
    ├── config/                 # JSON 配置加载、自动创建、校验与脱敏摘要
    ├── store/                  # SQLite 打开、PRAGMA、嵌入式迁移与 system_settings
    │   └── migrations/         # 001_init.sql ...
    ├── auth/                   # 主密钥 Bearer Token 中间件与 /auth/verify
    ├── remote/                 # Executor、Uploader、流式与双工执行接口及传输错误类型
    │   └── ssh/                # Go 原生 SSH + SFTP 连接池实现
    ├── server/                 # 服务器台账、参数校验、连通探测与指纹管理
    ├── monitor/                # 7×24 主机探针、指标解析、定时调度与过期清理
    ├── artifact/               # 成品本地磁盘存储、SHA-256 校验与元数据管理
    ├── task/                   # 异步任务队列、互斥锁、输出截断与重启恢复
    ├── workload/               # 工作负载模型、状态同步与变更编排
    │   └── driver/             # systemd 与 docker_compose 驱动及命名空间辅助
    ├── systemd/                # 装配成品、工作负载、任务和 systemd / Docker Compose 双驱动，运行状态刷新循环
    ├── webui/                  # 带 webui 标签的发布构建嵌入控制台静态资源
    └── api/                    # HTTP 路由注册、JSON 编解码与错误响应映射
```

**单向依赖约束**：
- `apperr`、`clock`、`config`、`remote` 不依赖任何业务包；
- `auth` 仅依赖 `apperr` 与标准库，不依赖 `api`；
- `server`、`monitor`、`artifact`、`task`、`workload` 可依赖 `apperr`、`store`、`remote`，不得反向依赖 `api`；
- `systemd` 仅负责组合装配业务服务与驱动运行时，供入口层调用，不依赖 `api`；
- `api` 仅负责组合路由和调用各业务服务，不直接操作 SQL 或 SSH。

---

## 9. 关键架构决定

架构决定 ID 发布后不复用、不改含义。

| ID | 决定 | 状态 | 理由与主要取舍 |
| --- | --- | --- | --- |
| `D01` | 纯 SSH 无代理连接目标服务器 | 已确认 | 零目标机安装与升级成本，个人多机规模足够；取舍是监控为秒级轮询且需 StackPier 可直连目标 SSH |
| `D02` | 不做存量服务/容器/crontab 自动扫描与纳管 | 已确认 | 边界干净，避免与 1Panel 及系统服务缠绕；旧服务由用户手动停用后经 StackPier 重部署 |
| `D03` | 只部署成品，不内置 Git 拉取与源码构建 | 已确认 | 聚焦分发、配置、启停与观测，避免演变为复杂 CI 系统 |
| `D04` | 单二进制模块化单体 + 统一 `Workload`/`Driver` + 异步 `Task`（方案 A） | 已确认 | 四类工作负载共享模型、状态同步、任务追踪与测试框架，慢操作不阻塞 HTTP；相比平铺方案初期抽象略高 |
| `D05` | 纯 Go SQLite（`modernc.org/sqlite`）+ 本地磁盘成品存储 | 已确认 | 零 CGO，Windows 本地开发测试与 Linux 生产二进制一致；大文件不进 SQLite BLOB |
| `D06` | 二进制同目录唯一 `config.json`（缺省自动创建）、主密钥双存单向同步、明文存库与鉴权 API 明文回显、主密钥作 Bearer Token | 已确认 | 个人自用极简运维，免用户体系、路径多源混乱与密钥轮换重加密复杂度；由宿主机文件权限、Bearer 鉴权与日志脱敏守住边界 |
| `D07` | SSH 首次连接默认信任并保存指纹，后续严格校验；重信通过布尔确认覆盖 | 已确认 | 降低首次接入与重装恢复操作成本，同时防御未授权主机替换；首次回调落库失败必须中止连接 |
| `D08` | 定时任务落地为目标机本机 `systemd timer`（兼容 `OnCalendar` 与 5 段 Cron） | 已确认 | StackPier 重启或短时断网不影响定时任务准时触发；历史输出依赖目标机 `journalctl` |
| `D09` | 非 `root` + `use_sudo` 按 `NOPASSWD: ALL` + `sudo -n` + SFTP 临时中转落盘 | 已确认 | 兼顾普通用户登录与系统目录写权限，逻辑统一；不兼容精细化命令白名单 `sudoers` |
| `D10` | 同步 `probe`（10s 超时）采集能力标记，权限不足延迟到部署期拦截 | 已确认 | 允许纯监控机或仅 Docker 机无障碍接入，且不把异步任务引擎提前耦合进服务器基础切片 |
| `D11` | 强隔离命名空间（`/opt/stackpier` + `stackpier-<slug>`）与关联删除保护 | 已确认 | 防止误伤系统与 1Panel 服务、防止产生远端孤儿服务；删除已部署负载需走异步 `remove` |
| `D12` | 异步任务同 `Workload` 互斥、全局并发限制（默认 4）、日志尾部截断（默认 512 KiB）与启动中断恢复 | 已确认 | 避免同一工作负载竞态覆盖与重启后任务永久卡死 |
| `D13` | 部署文件同步采用 `<workload_dir>` 内相对远端目标、两阶段远端暂存落盘、保目标差集卸载、同 `slug` 残留禁用与 Compose 外部 bind 自管边界 | 已确认 | 维持 `D11` 受管目录写删边界不外溢，同时解耦 Compose 宿主机既有挂载路径；通过差集清理与禁用残留复用消除卸载误删与同名覆盖歧义，路径复述确认与现场复查守住不可逆远端删除护栏 |

---

## 10. 待评审事项

当前一期（`P0`）架构层待评审事项已全部确认并整合至上述对应章节。
