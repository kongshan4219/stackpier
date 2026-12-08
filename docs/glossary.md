# StackPier 术语表

> 本表是 StackPier 全仓库领域术语的唯一权威来源。代码标识符、数据库列、API 字段、错误码及正式文档必须沿用此处定义，同一概念只使用一个词。

## 目录

- [1. 核心领域概念](#1-核心领域概念)
- [2. 状态与版本概念](#2-状态与版本概念)
- [3. 远端与边界概念](#3-远端与边界概念)
- [4. 中英文用词对照表](#4-中英文用词对照表)

---

## 1. 核心领域概念

| 术语 | 英文标识 | 定义 | 不用于 |
| --- | --- | --- | --- |
| 服务器 | `Server` | 由 StackPier 通过纯 SSH 连接与管理的单台 Linux 目标主机及其连接配置、能力标记与在线状态。 | 不称「节点（Node）」「主机（Host）」作为实体名；`host` 仅指网络地址字段。 |
| 工作负载 | `Workload` | 经 StackPier 统一配置、部署并控制生命周期的单个受管部署单元。一期固定覆盖 `binary`、`systemd_service`、`docker_compose`、`systemd_timer` 四类。 | 不与「项目（Project）」「服务（Service）」「应用（App）」混用指代数据库实体。 |
| 驱动 | `Driver` | 按工作负载运行形态封装远端落盘、启停、状态探测、日志读取与卸载清理逻辑的内部实现（如 `systemd` 驱动、`docker_compose` 驱动）。 | 不指数据库驱动（SQLite 驱动直称「SQLite 驱动」）。 |
| 成品 | `Artifact` | 用户上传至 StackPier 本地磁盘、按 SHA-256 校验的已编译交付物（如可执行二进制文件），供 `binary` 类工作负载部署引用。 | 不指源代码仓库、构建任务或 Git 提交。 |
| 异步任务 | `Task` | 记录一次工作负载变更操作（部署、启动、停止、重启、手动触发、卸载）从排队、执行到结束的全过程状态、输出日志与错误信息的持久化记录。 | 不指目标机上的定时任务（定时任务统一称 `systemd_timer` 或「定时任务」）。 |
| 监控样本 | `MetricSample` | 单次对某台服务器采集得到的资源占用快照（CPU、负载、内存、磁盘、网络速率与运行时长），按时间序列持久化于 SQLite。 | 不指工作负载的运行状态同步记录。 |
| 连通探测 | `Probe` | 对指定服务器发起的同步 SSH 连通检查，采集主机基础信息（OS、架构、CPU 核数、内存总量）与运行能力标记（`sudo` / `systemd` / `docker_compose`）。 | 不指后台周期性的监控样本采集。 |
| 主密钥 | `MasterKey` | 配置于 JSON 配置文件并同步至 SQLite 的服务端密钥，在无用户管理模式下直接作为 HTTP API 的 Bearer Token 使用。 | 不称「管理员密码」或「加密密钥」（当前版本不做库内加密）。 |
| 数据映射 | `data_mappings` | 四类工作负载共用的可选顶层配置对象，按 `file` 与 `directory` 声明部署期需从后端 Linux 主机同步至工作负载远端独占目录的路径对。 | 不称「挂载配置」「卷映射」。 |
| 映射目标 | `MappingTarget` | 按服务器与解析后的远端规范化绝对路径归集的持久化同步目标资产与历史记录，独立于单个工作负载生命周期存在。 | 不与 `Docker 卷` 混为一谈。 |

## 2. 状态与版本概念

| 术语 | 英文标识 | 定义 |
| --- | --- | --- |
| 期望状态 | `Desired State`（`desired_state`） | 用户希望工作负载保持的目标状态：常驻类为 `running` / `stopped`，定时任务类为 `enabled` / `disabled`。 |
| 观测状态 | `Observed State`（`observed_state`） | StackPier 最近一次经由远端同步观测到的工作负载实际运行状态（如 `running`、`stopped`、`failed`、`enabled`、`disabled`、`server_offline`、`unknown`）；所属服务器离线时明确标识为 `server_offline`，不使用上次同步结果。 |
| 配置修订号 | `Config Revision`（`config_revision`） | 工作负载在数据库中的期望配置版本号；每次修改配置时单调递增。 |
| 已部署修订号 | `Deployed Revision`（`deployed_revision`） | 已成功下发并在目标服务器生效的配置修订号；从未部署成功的草稿为 `0`。 |
| 主机指纹 | `HostKey Fingerprint`（`host_key_fingerprint`） | 目标服务器 SSH 公钥的 SHA-256 指纹（`SHA256:...`），首次连接自动信任并保存，后续每次连接强制比对；重装或换密钥后由用户以布尔确认重信覆盖。 |
| 能力标记 | Go `server.Capabilities`，HTTP `capabilities`，SQLite `servers.capabilities_json` | 通过 `Probe` 探测记录的目标机可执行能力集合（`sudo`、`systemd`、`docker_compose` 是否可用）。 |
| 引用状态 | `Reference State`（`reference_state`） | 映射目标与有效工作负载配置之间的关联状态：`referenced`（仍有有效映射引用）、`unreferenced`（有效映射已移除或负载已卸载）、`detached`（关联负载经强制删库解除关联）。 |
| 同步结果 | `Sync State`（`sync_state`） | 映射目标的远端写入证据。`configured_only` 表示仅有配置，`synced` 表示已确认写入，`unknown` 表示写入结果或原证据的适用性无法确认。判断能否删除还需查看引用状态和最近删除回执。 |

## 3. 远端与边界概念

| 术语 | 英文标识 | 定义 |
| --- | --- | --- |
| 远端执行器 | 架构名称 `RemoteExecutor` | Go 接口 `remote.Executor` 负责命令执行与主机密钥读取，`remote.Uploader` 负责文件上传。生产使用纯 Go SSH/SFTP 客户端，测试使用进程内 SSH Server 或替身。 |
| 受管根目录 | `managed_root` | 每台服务器存放工作负载文件与版本的专属根目录，默认 `/opt/stackpier`。受管 systemd 单元安装在系统单元目录，部署中转文件使用任务私有暂存目录，详见[远端运行时规范 §2](spec/remote-runtime-spec.md#2-受管命名空间与路径约束)及[系统架构设计 §4.3](architecture/architecture-design.md#43-非-root-与-sudo-执行模型)。 |
| 工作负载远端独占目录 | `<workload_dir>` | 目标服务器上归属单个工作负载的专属目录 `<managed_root>/workloads/<slug>/`，也是首版 `data_mappings` 远端相对目标的解析起点。 |
| 受管命名空间 | Managed Namespace | 由 `<managed_root>/workloads/<slug>/` 目录、`stackpier-<slug>.service` / `.timer` 单元名及 `docker compose -p stackpier-<slug>` 项目名共同构成的操作边界，用于与系统服务及 1Panel 彻底隔离。 |
| 工作负载标识 | `slug` | 同一服务器内唯一、仅包含小写字母/数字/连字符的短标识符，决定远端目录名、`systemd` 单元名与 Docker Compose 项目名。 |
| 步行骨架 | Walking Skeleton | 具备完整编译、配置、存储迁移、鉴权、健康检查与自动化测试流水线的最薄可运行后端基座（对应里程碑 `M0`），不含具体业务模块。 |

## 4. 中英文用词对照表

| 中文 | 英文 / 代码标识 | 约束说明 |
| --- | --- | --- |
| 服务器 | `Server` / `server` | 禁用「节点」「机器实例」作接口或表名 |
| 工作负载 | `Workload` / `workload` | 统一指代四类受管部署项；API 路径用 `/workloads` |
| 二进制工作负载 | `binary` | 对应 `workloads.type = "binary"` |
| systemd 服务 | `systemd_service` | 对应 `workloads.type = "systemd_service"` |
| Docker Compose 项目 | `docker_compose` | 对应 `workloads.type = "docker_compose"` |
| 本机定时任务 | `systemd_timer` | 对应 `workloads.type = "systemd_timer"` |
| 成品 | `Artifact` / `artifact` | 禁用「包（Package）」「构建物（Build）」混称 |
| 异步任务 | `Task` / `task` | 禁用「作业（Job）」在接口与表名中混用 |
| 监控样本 | `MetricSample` / `metric_samples` | 禁用「日志（Log）」指代资源指标 |
| 连通探测 | `Probe` / `probe` | 对应 `POST /api/v1/servers/{id}/probe` |
| 卸载移除 | `remove` | 指清理目标机受管资源并删除记录的异步动作；纯本地删除草稿或强制清理称「删除记录」 |
| 手动触发 | `trigger` | 专指立即执行一次 `systemd_timer` 对应的 `.service` |
| 数据映射 | `data_mappings` | 四类工作负载共用的可选顶层字段；不称「挂载配置」「卷映射」 |
| 映射目标 | Go `workload.MappingTarget`，SQLite `workload_mapping_targets` | 服务器级资源，API 路径为 `/servers/{id}/mapping-targets`，按 `(server_id, target_path)` 唯一标识一条路径记录。 |
| 远端内容删除 | `DELETE .../mapping-targets/{target_id}` | 经路径复述确认与现场复查删除目标机文件/目录并保留本地历史；不与工作负载 `remove` 或「删除历史记录」混称 |
| 删除历史记录 | `DELETE .../mapping-targets/{target_id}/record` | 仅删除无有效引用的本地映射目标历史记录，不操作远端；不统称「手动移除」 |
