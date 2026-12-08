# StackPier 后端验收与测试规范

> 定义后端独立验收的判定原则、测试分层与隔离夹具策略、里程碑发布门槛，以及与产品需求 ID 双向映射的可判定 P0 验收矩阵。

本文属于验收层（`docs/acceptance/`），只定义通过标准与验证方式。需求来源见[产品设计](../product/product-design.md#5-需求清单)；系统机制见[系统架构设计](../architecture/architecture-design.md)；协议、Schema 与远端合同见 [`docs/spec/`](../spec/api-protocol-spec.md)；术语见[术语表](../glossary.md)。

## 目录

- [1. 验收原则与范围等级](#1-验收原则与范围等级)
- [2. 测试分层与隔离夹具策略](#2-测试分层与隔离夹具策略)
- [3. 里程碑发布门槛](#3-里程碑发布门槛)
- [4. 验收条目矩阵](#4-验收条目矩阵)
- [5. 待评审事项](#5-待评审事项)

---

## 1. 验收原则与范围等级

### 1.1 一条验收如何判定通过

- 条目中「必须观察到的结果」均已通过可重复执行的测试命令或明确记录的实机验证观察到；
- 没有触发任何阻断级缺陷（见 §3.1）；
- 交付记录区分**模拟环境（Mock/进程内 SSH Server）**、**真实 Linux 联调**与**跨平台构建**各自证据，不以 Mock 测试冒充真实 Linux `systemd`/Docker 联调通过。

### 1.2 验收条目分类

验收 ID 发布后不复用、不改含义；废弃条目保留编号并标注废弃。

| 前缀 | 类别 | 条目范围 | 说明 |
| --- | --- | --- | --- |
| `AT` | 功能验收 | `AT-01`–`AT-16` | 对应业务需求与用户可见 API / 任务行为 |
| `AR` | 架构与恢复验收 | `AR-01`–`AR-05` | 存储并发、回调中止、任务互斥/恢复与跨平台编译隔离 |
| `SEC` | 安全与隔离验收 | `SEC-01`–`SEC-05` | 日志脱敏、输入防护、受管命名空间、权限清理与映射目标删改护栏 |

---

## 2. 测试分层与隔离夹具策略

| 测试层 | 运行对象 | 隔离方式与夹具 | 重点验证 |
| --- | --- | --- | --- |
| 单元测试 | `config`、`apperr`、探针解析器、命名空间校验、模板渲染 | 纯内存与 `t.TempDir()` 临时文件 | 参数校验、边界字符拒绝、指标/状态解析精度、脱敏输出 |
| 传输层测试 | `internal/remote/ssh` | 进程内真实 Go SSH Server（`net.Listen("tcp", "127.0.0.1:0")` + 临时生成密钥对） | 密码与带口令私钥认证、首次信任学习与回调失败中止、指纹变更拒绝、超时控制 |
| 存储与集成测试 | `store`、业务服务、`api` 路由、`cmd/stackpier` 启停 | 每个用例独立临时 SQLite（`t.TempDir()`）+ Mock `RemoteExecutor` | 迁移幂等、主密钥同步、并发写、HTTP 合同、错误码映射、任务状态机与重启恢复 |
| 静态检查与跨平台构建 | 全仓库 Go 代码 | `go vet ./...`、`go build ./cmd/stackpier` 与 `CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build ./cmd/stackpier` | 零 CGO、零外部命令依赖、Windows 本地与 Linux 目标产物可构建 |
| 实机联调验收 | 真实测试 Linux 服务器（含 `systemd` / Docker） | 显式授权的隔离测试主机或容器，不触碰生产服务 | `M4` 后端封板前强制至少在 1 台真实测试 Linux 主机跑通监控与四类 Workload，验证真实 `systemctl`、`journalctl`、`docker compose`、`systemd-analyze calendar` 与 `/proc` 解析并记录证据 |

**测试隔离硬规则**：自动化测试（`go test ./...`）必须可离线在任意开发机零配置跑通，严禁访问真实外部服务器，严禁读写仓库默认 `config.json` 或 `./data/` 目录。

---

## 3. 里程碑发布门槛

### 3.1 阻断级缺陷（任意里程碑出现即判定不通过）

- 受管命名空间越界：任意代码路径可修改、停用或删除受管目录范围外的文件、非 `stackpier-` 前缀的单元或项目，或卸载时直接/间接删卷、独立入口越过实际挂载/角色/现场复查而删卷、越过路径复述确认/`synced` 凭据/有效引用或冲突复查而执行映射目标远端删除，或删除仍被引用的卷、受保护映射目标与待删占用的目录；
- 凭据泄露：`master_key`、`ssh_secret`、`ssh_passphrase` 或 `env_json` 原文进入运行日志、任务输出或未授权响应（鉴权通过后的查询 API 按已确认策略允许明文回显）；
- 鉴权旁路：除 `GET /api/v1/health` 外的任意 `/api/v1/*` 端点在缺少或错误 Bearer Token 时返回非 `401`；
- 构建违约：引入 CGO 强依赖或调用宿主机 `ssh`/`rsync` 命令行；
- 全量回归失败：`go test ./... -count=1` 或 `go vet ./...` 存在失败项。

### 3.2 各里程碑最小必过集合

跨阶段条目随对应入口交付逐项验收，后续里程碑累积回归已交付的场景。例如 `SEC-01` 在 M0 覆盖配置和鉴权日志，M1 增加 SSH 认证失败，M3 增加部署任务输出。`SEC-02` 的 `managed_root` 与 `slug` 校验分别对应 M1 服务器和 M3 工作负载入口。

| 里程碑 | 名称 | 最小必过验收条目 | 放行前提 |
| --- | --- | --- | --- |
| `M0` | 步行骨架 | `AT-01`, `AT-02`, `AR-01`, `AR-05`, `SEC-01` | 全部自动化通过 + `CGO_ENABLED=0` Linux amd64 编译通过 |
| `M1` | 服务器管理切片 | `M0` 回归 + `AT-03`, `AT-04`, `AT-05`, `AR-02`, `SEC-02` | 含进程内真 SSH Server 全套指纹与认证测试通过 |
| `M2` | 7×24 监控切片 | `M1` 回归 + `AT-06`, `AT-07` | 覆盖多挂载点解析、离线标记与 7 天样本清理 |
| `M3` | 成品、任务与 `systemd` 切片 | `M2` 回归 + `AT-08`, `AT-09`, `AT-10`, `AT-14`, `AR-03`, `AR-04`, `SEC-03`, `SEC-04` | 覆盖 `binary`/`systemd_service` 全生命周期、并发互斥与重启恢复 |
| `M4` | Docker、定时任务与后端总验收 | `M3` 回归 + `AT-11`, `AT-12`, `AT-13` + 后端全链路回归。重点复跑 `AT-01`, `AT-04`, `AT-09`, `AT-11`–`AT-14`, `AR-04`, `AR-05`, `SEC-01`, `SEC-03`, `SEC-04` | 截至 M4 的全部 P0 条目通过，`docs/` 正式文档与实现核对一致。至少在 1 台真实测试 Linux 主机完成监控与四类 Workload 联调并记录证据。本地隔离回归、竞态检查、独立审查及另行授权的 Linux 隔离资源复验均须通过，复验证据单独记录。 |
| `M5` | 工作负载部署文件同步与映射目标管理 | `M4` 回归 + `AT-15`, `AT-16`, `SEC-05` | 本地模拟/进程内 SSH Server 全量回归、竞态检查与 `014` 降级写保护验证通过；至少在 1 台授权隔离测试 Linux 主机实测非 `root` + `use_sudo` 暂存清理、源权限保留与 `run_user` 属主、目录镜像清空、保目标差集卸载、Compose 外部自管 bind 挂载及远端递归删除，并分别记录模拟与实机证据。 |

[M4 后端实机验收记录](m4-linux-verification.md)保留原版本的现场观测。旧版显式清卷结果不能证明现行保卷卸载、更新退休挂载或独立单卷删除通过；本版[本地隔离复验记录](m4-local-verification.md)列出自动化结果与未测项；修复版的[Linux 实机复验记录](m4-linux-reverification.md)覆盖监控、四类工作负载、保卷卸载、独立删卷及清理对照。目录清理、Engine 归属和 HTTP 回执见[绑定 Engine 的定向复验](m4-final-verification.md)。主分支放行以[合入前复验](m4-merge-verification.md)为准：`a823e63` 已通过匿名卷启停、整服务退休、Timer 拒绝停用的保留及恢复、四类负载联调和全量回归。

M5 已在 `d28c0b0` 合入。第一轮四类负载、映射同步与清理的实机观测对应 `3044800`。修复 Debian `mawk` 兼容性后的全量自动化、Linux 竞态检查及第二轮 `SIGKILL` 恢复实测对应 `ff150e3`。两轮范围与构建结果见 [M5 实机验收记录](m5-linux-verification.md)。

---

## 4. 验收条目矩阵

### 4.1 功能验收（`AT-01`–`AT-16`）

| ID | 里程碑 | 覆盖需求 | 场景与输入 | 必须观察到的结果 |
| --- | --- | --- | --- | --- |
| `AT-01` | `M0` | `SYS-01`, `SYS-02`, `SYS-04` | 缺省 `config.json` 启动、以合法/非法 `config.json` 启动；修改配置文件 `master_key` 重启；发送退出信号 | 二进制同目录缺失 `config.json` 时自动创建默认配置（权限 `0600`）并自动生成 32 字节随机 hex `master_key` 同步入库直接启动，日志仅提示配置路径不打印明文；显式非法数值或手动置空主密钥拒绝启动；首次启动写入 `system_settings.master_key`，值相同时不误改，值不同时以配置文件覆盖 SQLite；重新打开库迁移幂等；收到退出信号优雅关闭无错误 |
| `AT-02` | `M0` | `SYS-03` | 不带 Token、带错 Token、带正确 `Bearer <master_key>` 分别请求 `/api/v1/health`、`/api/v1/auth/verify` 与任意业务路径 | `/api/v1/health` 恒返回 `200`；其余路径缺失或错 Token 返回 `401 UNAUTHORIZED`；正确 Token 访问 `/api/v1/auth/verify` 返回 `200` |
| `AT-03` | `M1` | `SRV-01`, `SRV-04` | 创建、列出、查询、局部 `PATCH` 更新、删除服务器（含存在工作负载的服务器） | 鉴权通过后的详情/列表响应明文返回凭据，运行日志不含凭据原文；仅改 `name` 时保留已有 `ssh_secret`/`ssh_passphrase` 与指纹；允许修改 `host`/`port` 时自动清空 `host_key_fingerprint` 并将 `status` 重置为 `unknown`；存在关联工作负载时删除返回 `409 SERVER_HAS_WORKLOADS`，无工作负载删除成功返回 `200 {"data":{"deleted":true}}` |
| `AT-04` | `M1` | `SRV-02` | 对目标服务器调用 `POST /api/v1/servers/{id}/probe`，分别覆盖完整权限、缺 `sudo`、缺 `docker compose` 与响应超时 | 正常与缺部分权限均返回 `200` 并准确更新 `os_info`/`arch`/`cpu_cores`/`memory_total_bytes` 与能力标记（HTTP 响应字段 `capabilities`，SQLite 列 `capabilities_json`）；超过 10 秒硬超时返回 `504 SSH_TIMEOUT` |
| `AT-05` | `M1` | `SRV-03` | 进程内真 SSH Server 首次连接、二次正常连接、服务端更换 HostKey 后重连、调用 `trust-host-key`（`confirm_change: false` vs `confirm_change: true`） | 首次连接成功并持久化 `SHA256:...` 指纹；二次连接通过；换密钥后拒绝并返回 `409 SSH_HOSTKEY_MISMATCH`（`details` 含期望与观测指纹）；`confirm_change: false` 返回 `400 VALIDATION_ERROR`，`confirm_change: true` 重新抓取当前远端指纹更新并恢复连通 |
| `AT-06` | `M2` | `MON-01`, `MON-02` | 无样本时查询 `/metrics/latest`；启用监控的服务器按调度运行采集后，查询 `/metrics/latest` 与 `/metrics?from=&to=&step=` | 无样本时 `/metrics/latest` 返回 `200 {"data": null}`；采集后准确解析 `/proc/stat`、`/proc/meminfo`、`/proc/loadavg`、`/proc/uptime`、`/proc/net/dev` 与 `df`（过滤虚拟文件系统），入库并可通过最新与上海时区历史接口查回 |
| `AT-07` | `M2` | `MON-03` | 模拟目标服务器连续采集失败与恢复；插入超过保留天数（7 天）的旧样本运行清理 | 连续失败达阈值后服务器 `status` 置为 `offline` 并记录 `last_error`，恢复后重新变回 `online`；超期样本被清理且期内样本保留 |
| `AT-08` | `M3` | `ART-01`, `ART-02` | 上传合法二进制成品、上传超上限文件、删除被引用成品与未引用成品 | 合法上传按 `<data_dir>/artifacts/<sha256>` 落盘并返回准确 `sha256` 与 `size_bytes`；超上限返回 `413 PAYLOAD_TOO_LARGE` 且不留临时文件；被引用删除返回 `409 ARTIFACT_IN_USE`，无引用删除清理元数据与无共享磁盘文件 |
| `AT-09` | `M3` | `WKL-01`, `WKL-06` | 创建 `binary` 工作负载 → `deploy` → `PATCH` 改参数（验证不自动部署）→ 再次 `deploy` → `stop`/`start`/`restart` → 查 `logs` → 尝试直接 `DELETE`（被拒）→ `actions/remove` | 远端生成 `releases/<id>/<fn>`、`current` 软链、`.env`（`0600`）与 `stackpier-<slug>.service`；改配置递增 `config_revision` 但不改 `deployed_revision`；`remove` 清理单元与目录后再删库记录 |
| `AT-10` | `M3` | `WKL-02` | 创建 `systemd_service` 工作负载 → `deploy` → `stop`/`start`/`restart` → 查 `logs` → `actions/remove` | 生成受管 `stackpier-<slug>.service` 与 `.env`，无需成品上传；启停、日志与卸载均作用于受管单元并正确更新状态 |
| `AT-11` | `M4` | `WKL-03` | 创建 `docker_compose` 工作负载 → `deploy` → `stop`/`start`/`restart` → 查 `logs` → 执行保卷卸载 → 独立卷入口手动删除无引用历史卷 | 远端落盘 `compose.yaml` 与 `.env`，Compose 项目动作均指定 `-p stackpier-<slug>`；无 Docker 权限且开 `use_sudo` 时使用 `sudo -n`；卸载始终保卷，旧 `purge_volumes: true` 在入队前拒绝；历史不随工作负载删除。独立入口只展示平台已部署容器的实际挂载；管理员选中一卷，再次盘点同一 Engine，已停止或只读容器的占用仍阻止删除，空闲的受管历史卷可单独删除，external 和第三方独有卷不删。目录安全检查独立于删卷 |
| `AT-12` | `M4` | `WKL-04` | 创建 `systemd_timer` 工作负载（非法规则 vs 合法原生 `OnCalendar` vs 合法 5 段 Cron）→ `deploy` → `stop`/`start` 开关 → `trigger` 手动触发 → 查 `logs` → `remove` | 五段 Cron 在创建、PATCH 与直接转换时均接受空格分隔，Tab 分隔返回 `VALIDATION_ERROR`；原生 `OnCalendar` 与标准 5 段 Cron 均正确转换并经 `systemd-analyze calendar` 校验落地 `stackpier-<slug>.service` + `.timer`；启停控制 `.timer` 状态（`enabled`/`disabled`）；`trigger` 触发 `.service` 执行；日志来自 `journalctl`；卸载时若未确认停用或停止成功，也未结构化确认目标单元已缺失，任务失败并保留两个单元文件、工作目录和记录 |
| `AT-13` | `M4` | `WKL-05` | 在线服务器触发批量/单工作负载 `sync`；随后将服务器置为 `offline` 再查询/同步工作负载 | 在线同步更新 `observed_state` 与 `last_synced_at`；服务器处于 `offline` 时明确标识为 `server_offline`，不使用上次同步结果 |
| `AT-14` | `M3` | `TSK-01` | 发起部署/启停/卸载等变更动作并轮询 `GET /api/v1/tasks` 与 `GET /api/v1/tasks/{id}` | 接口立即返回 `202` 与 `task_id`；任务状态沿 `pending` → `running` → `succeeded`/`failed` 演进，记录时间戳、脱敏后的有界输出与失败错误码；`remove` 完成后 `tasks.workload_id` 置空但任务记录与 `payload_json` 快照保留可查 |
| `AT-15` | `M5` | `WKL-08`, `WKL-06`, `TSK-01`, `TSK-02` | 四类工作负载配置与编辑 `data_mappings`、同修订重复 `deploy`、源扫描失败与空源目录镜像、写入中断与进程重启恢复、同 `slug` 残留禁用，以及 Compose 同步与外部自管 bind 挂载协作 | 保存成功递增 `config_revision`，不写远端，`null` 返回 `400`；无映射负载保持原流程；`deploy` 重读源内容且阶段一失败不改正式目标（`remote_touched` 保持原值，未触及远端的草稿仍为 `0`）；阶段二中断/重启保留上次 `deployed_revision`、置 `remote_touched = 1` 并按目标记录 `confirmed` / `unknown` / `not_started`；同 `slug` 的本地残留历史阻止创建，草稿保存及首次部署均须确认工作目录路径不存在；通过路径核验的外部 bind 挂载由管理员自管 |
| `AT-16` | `M5` | `WKL-08`, `WKL-01`–`WKL-04` | 移除映射与目录镜像覆盖、保目标差集卸载（含待删区 vs 保留区挂载点/占用对照）、强制删本地记录解除关联、独立映射目标列表与远端内容删除/删除历史记录分离、无负载服务器改 `managed_root`/删库及 `014` 升级降级写保护 | 卸载保留受保护映射目标及父目录并差集删其余受管产物与非映射运行文件；保留子树挂载/占用不阻断卸载，待删区挂载/占用阻断卸载；`DELETE .../record` 仅清本地不动远端；`DELETE .../{target_id}` 经路径复述与现场复查执行远端删并区分 `deleted`/`absent`/`unknown`；无负载服务器删库仅清本地历史；旧版写连接被 `014` 触发器拦截 |

`AT-08` 的查询与去重证据见 [成品 HTTP 集成测试](../../internal/api/artifacts_test.go)。`TestArtifactEmptyListAndDeleteNotFound` 核对空列表；`TestArtifactSharedFile` 核对相同内容对应两个元数据 ID、共享一份磁盘文件，并按 ID 查询详情、核对删除后的 `404`。

`AT-09` 并发用例：阻塞 worker，使第 3 版（成品 A）的部署处于 `pending`。通过 `PATCH` 将参数、环境变量与成品更新为第 4 版（成品 B）。尝试删除 A 应返回 `409 ARTIFACT_IN_USE`。放行 worker，检查远端收到 A 及第 3 版参数和环境，详情返回 `config_revision = 4`、`deployed_revision = 3`、`has_pending_changes = true`。再次部署成功后，两修订号均为 4。

#### AT-11 卷与目录的必测对照（`WKL-03`）

用受鉴权的 HTTP 入口、临时 SQLite、可独立改变容器挂载与卷存在性的模拟 Engine。沿真实业务路径部署、更新、卸载、刷新、删除；同时断言响应/任务、数据库历史和 Engine 最终资源，不以返回码、伪造清单或「没发命令」代替成功正例。

| 场景 | 判定依据 |
| --- | --- |
| 发现范围与鉴权 | 三个卷端点缺少或错 Token 均为 `401`，无远端调用。无部署/历史时列表及刷新为空，不扫描整机。部署后，只列该平台容器实际 `Type=volume` 的卷（含匿名卷），不含仅声明未挂载的卷、bind、tmpfs、仅有同前缀/标签或第三方独用的卷。直接提交卷名、别台服务器的记录 ID 均不得命中远端目标。 |
| 名称、角色与方式 | 同一绑定的两个工作负载共享一卷只列一项，分别查得到容器、目标、只读/读写、首次与最近观测；另一 Engine 的同名卷不共享历史或删除权。成功受管声明才能作为删除依据；未确认声明不能授权。已知 external 即使有同名受管声明或使用者已卸载也不可删。 |
| v1 → v2 退休挂载 | v1 使用自定义命名卷及 external，v2 安全移除旧挂载后部署成功；核对实际容器不再继承旧来源、旧卷及对照卷仍在、控制文件与部署修订对应 v2。另造镜像隐式挂载、旧 bind 或无法确认的漂移：不能阻止旧来源继承时必须事前拒绝，不能借不安全的旧配置回退。不能用拒绝所有更新顶替正例。多服务项目下线整个带命名卷的服务时，与上次成功部署证据相符的旧容器应能安全移除；剩余服务继续运行，旧卷保留，修订推进。另对原容器执行停止、启动与重启，核对成功部署时的匿名卷仍挂在同一目标；证据不符仍须拒绝。 |
| 保卷卸载与目录 | `purge_volumes: true` 返回 `400 VALIDATION_ERROR`，不入队、不触碰远端；省略和 `false` 分别跑通卸载，当前、已退休、external 和匿名卷均保留。能触发容器自动删卷时不得执行风险动作。其他容器（含停止/只读）或保留卷的设备仍引用实际待删目录/路径本身、祖先或子路径时，或检查失败时，待删目录和工作负载记录不删（仅位于受保护保留映射目标子树内的引用不阻断本次卸载，交由后续远端删除复查）；同前缀兄弟路径不阻断安全目录清理。M5 的外部 bind 规则见下方 `AT-15` 对照。管理员自管的外部路径在卸载后保留。普通卸载成功后项目容器消失、可安全清理的目录或待删项已清理，工作负载记录移除，卷与映射目标历史保留。 |
| 最后一次完整观测 | 让已停止/一次性平台外容器只读引用该历史卷：该卷仍为有引用，不展示其容器详情或导入其其他卷。移除该引用后刷新，仍存在才为无引用。模拟卷在平台外消失，应为已不存在而非管理员删除成功。断连、身份变更、不完整扫描应标未知并保留最后完整结果与时间；迟到结果不得反转新观测。 |
| 单卷删除 | 从列表取符合条件的已退休卷 ID，点击前新增引用须拒绝且不发删除命令；复查后才产生引用，Engine 占用拒绝也不能报成功。对真正空闲的受管历史卷，精确按名非强制删除**只改变该卷**，保留历史与结果；external、未知角色、邻卷和集群 ID 前缀碰撞对照均不受影响。`DELETE` 返回的卷记录与随后 `GET` 的状态、删除结果应一致；`absent/deleted`（本次确已删除）与 `absent/absent`（目标已不存在）不能混淆。超时或回执丢失不报成功、不自动重发。 |
| 升级与记录寿命 | 带已确认/未确认声明和排队任务的 `011` 库升至 `012` 后重开，声明不得凭空生成实际挂载；旧写连接不得领取 Compose 任务绕过新合同。删工作负载不删卷历史、角色和结果；显式删无负载的服务器仅清理其本地历史，不操作远端。 |

#### AT-15 / AT-16 映射同步与目标清理必测对照（`WKL-08`）

| 场景 | 判定依据 |
| --- | --- |
| 无映射与配置语义 | 旧负载无映射或首次部署前提交 `{}` 清空映射时，按原流程部署，不创建映射目录、不增加环境变量或远端工具依赖。`PATCH` 省略保留原值、整体替换与 `{}` 递增 `config_revision` 且不写远端；`"data_mappings": null` 返回 `400 VALIDATION_ERROR`。 |
| 触发范围与重读源 | 修改本地文件并保持 `config_revision` 不变：先 `restart` 不传文件；再 `deploy` 重读最新内容并仅覆盖目标文件，保留同级其他内容。 |
| 两阶段准备与空源镜像 | 批量两项中第二项源目录扫描失败（或遇断链/循环软链）：第一次两项正式目标均不变，首次草稿 `remote_touched` 仍为 `0`；改用完整扫描成功的空源目录重试，清空该目标子树并保留目标目录本身及兄弟目录。 |
| 中断、重启与失败阶段 | 第一项已写入、第二项回执前断连：任务失败，可查第一项 `confirmed`、第二项 `unknown`、剩余 `not_started`，`deployed_revision` 不推进，`remote_touched == 1`。写入途中重启服务端：任务置 `TASK_INTERRUPTED`，进行中目标保守标 `unknown`。 |
| 保目标差集卸载与覆盖 | 先移除 `a:config/app.yaml` 再 `remove`：保留原文件与必要父目录，差集清理 `<workload_dir>` 内其余受管产物与服务运行期非映射文件；保留目标内有挂载点/外部占用时不阻断卸载，待删区域有挂载点/占用时阻断卸载。改为部署 `templates:config` 时，新目录镜像可删除本地不存在的 `app.yaml`。 |
| 同 `slug` 残留禁用 | 创建时命中同服务器、同 `slug` 的未清理映射历史，HTTP 返回 `409 CONFLICT`，`details.reason` 为 `namespace_residuals_exist`，`details.paths` 列出路径。 |
| 草稿保存 | 对新草稿和未部署且 `remote_touched = 0` 的旧草稿，分别在同服务器、同 `slug` 的工作目录路径预置空目录、非空目录、文件、符号链接或断链，另模拟无法核验。保存均失败。新草稿查不到记录，旧草稿的配置、修订号及映射引用保持原值。路径不存在且无历史冲突时可保存，同服务器仅显示名称重复也可保存。已部署或 `remote_touched = 1` 的半成品可编辑自身配置。 |
| 保存后首次部署 | 保存成功后再占用工作目录路径（含新建空目录），首次部署接口返回 `202`，任务为 `failed / CONFLICT`，诊断中可查占用路径。另模拟复查失败，任务也须在写入前失败。带映射的任务记录失败阶段 `prepare`，正式目标保持原状。 |
| systemd 草稿卸载 | 对三种 systemd 类型分别保存草稿，在目标路径放入既有数据。确认 `deployed_revision = 0` 且 `remote_touched = 0` 后发起 `remove`，待任务结束，核对原目录仍在且文件内容完整。 |
| Compose 同步与外部自管 bind | Compose 声明映射但 YAML 未引用仍按 `data_mappings` 同步；YAML 可额外引用外部自管 bind 路径，该路径不增加上传项，卸载后保留。路径检查仍拒绝工作目录的祖先，以及实际指向工作目录、其祖先或受管控制文件的别名。上传失败时不应用新版配置；上传成功后 Compose 报挂载错时，记录上传成功与 `deploy_workload` 失败、报告 Compose 错误且不推进 `deployed_revision`。 |
| 远端删除、历史删除与服务器寿命 | 缺少或错填 `confirm_target_path` 返回 `400`；对 `configured_only` / `unknown`、有效引用、有效映射的父子路径冲突、同服务器在途 `deploy` / `remove` 或离线服务器发起远端删除一律返回 `409` 并保留远端目标。`DELETE .../record` 仅删库不动远端并返回 `deleted: true`；`DELETE .../{target_id}` 保留历史并区分 `deleted` / `absent` / `unknown`。无负载仅剩映射历史的服务器允许改 `managed_root` 或删服务器（仅清本地历史）。`014` 升级后旧版写连接被触发器拦截。 |

`AT-16` 的升级证据还包括 `015`。`TestMappingDeletionEvidenceUpgrade` 核对最后一个 Compose 工作负载移除后保留 Engine 绑定，以及旧 `binary` 的已部署配置路径可确定时回填、无法确定时保持 `NULL`。[迁移测试](../../internal/store/mapping_targets_migration_test.go) · [数据模型规范 §2](../spec/data-model-spec.md)

M5 实机记录另有两项现场对照：移除最后一个 Compose 工作负载后，既有 Engine 上的容器占用仍阻止删除；远端目标返回 `absent` 后，再次删除被拒绝。`deleted` 或 `absent` 回执均耗尽原有写入证据的删除授权。[M5 实机验收记录 §2.1](m5-linux-verification.md) · [删除回执测试](../../internal/api/m5_mapping_test.go)

### 4.2 架构与恢复验收（`AR-01`–`AR-05`）

| ID | 里程碑 | 覆盖需求 | 场景与输入 | 必须观察到的结果 |
| --- | --- | --- | --- | --- |
| `AR-01` | `M0` | `SYS-04`, `NFR-03` | 打开 SQLite 后检查 PRAGMA，并启动 16 个并发 goroutine 同时写入 | `journal_mode == wal`、`foreign_keys == 1`、`busy_timeout == 5000`；并发写入全部成功，零 `SQLITE_BUSY` 错误 |
| `AR-02` | `M1` | `SRV-03` | 首次连接进程内真 SSH Server，且 `OnHostKeyLearned` 持久化回调返回错误 | 建连立即失败中止，绝不建立会话或执行后续远端命令 |
| `AR-03` | `M3` | `TSK-02` | 同一 `Workload` 有任务处于 `running` 时提交第二个变更动作；同时对另一 `Workload` 提交变更动作 | 同 `Workload` 第二个请求立即返回 `409 WORKLOAD_BUSY`；另一 `Workload` 在并发上限内正常并行执行 |
| `AR-04` | `M3` | `TSK-02` | 数据库预置 `pending`/`running` 遗留任务后重启服务；执行产生超过日志上限（默认 512 KiB）输出的任务 | 启动后遗留任务全部转为 `failed` 且 `error_code == TASK_INTERRUPTED`；超长输出安全截断保留尾部，不崩溃也不撑爆库 |
| `AR-05` | `M0` | `NFR-03` | 在 Windows 本地执行全量 `go test ./... -count=1`、`go vet ./...`、`go build ./cmd/stackpier`，并在 `CGO_ENABLED=0`、`GOOS=linux`、`GOARCH=amd64` 环境下执行 `go build ./cmd/stackpier` | 全部命令退出码为 `0`；测试全程仅使用临时目录与内存/进程内服务，仓库工作区无未清理残留文件 |

### 4.3 安全与隔离验收（`SEC-01`–`SEC-05`）

| ID | 里程碑 | 覆盖需求 | 场景与输入 | 必须观察到的结果 |
| --- | --- | --- | --- | --- |
| `SEC-01` | `M0` | `NFR-02` | 触发配置摘要日志、鉴权拒绝日志、SSH 认证失败日志与工作负载部署任务输出 | 运行日志缓冲、错误详情、任务输出与未授权响应中均不含 `master_key`、`ssh_secret`、`ssh_passphrase` 与 `env_json` 敏感值原文 |
| `SEC-02` | `M1` | `NFR-01` | 提交非法 `managed_root`（`/`、相对路径、含 `..`、含空格或 `;`/`\|` 等 Shell 元字符）或非法 `slug` | 均在入库前拦截并返回 `400 VALIDATION_ERROR` |
| `SEC-03` | `M3` | `NFR-01` | 驱动层尝试传入非 `stackpier-` 单元名、非受管目录或含越界路径的配置文件相对路径 | 驱动前置断言直接拒绝执行，不向 `RemoteExecutor` 发送任何远端修改/删除命令 |
| `SEC-04` | `M3` | `NFR-01`, `NFR-02` | 非 `root` + `use_sudo = true` 部署成功与中途失败两种路径 | 无论成功或失败均清理 `/tmp/stackpier-stage-*` 临时目录；远端 `.env` 权限为 `0600`；`ExecStart` 命令行不含环境变量明文 |
| `SEC-05` | `M5` | `WKL-08`, `NFR-01`, `NFR-02` | 提交非法映射语法（无冒号/多冒号/空侧/`.`/`..`/首版远端 `/` 绝对路径）、碰撞全部受管产物（`.env`/`current`/`releases/`/`compose.yaml`/`run.sh`/`binary.config_files`）、远端别名/特殊文件/挂载点、本地跟随软链与循环软链、非 `root` + `use_sudo` 保留源权限与 `run_user` 属主、以及无/错 `confirm_target_path` 删除远端目标 | 非法路径、碰撞、远端异常及错误确认路径均在正式变更前被拦截并指出具体路径；同步文件内容不泄露至运行日志或任务输出；源权限与 `run_user` 属主准确生效；远端暂存区成败均清理 |

---

## 5. 待评审事项

当前一期（`P0`）后端验收与测试规范待评审事项已全部确认并整合至上述对应章节。
