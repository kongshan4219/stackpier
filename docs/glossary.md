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
| 彻底删除服务器 | `Delete Server` | 一次移除整台服务器及其全部工作负载和服务器相关历史。先完全卸载，原机已销毁且用户明确确认时仅清除管理机记录。 | M7 保留已保存的业务备份。与单个工作负载的「完全卸载」及「删除项目模板」区分。 |
| 工作负载 | `Workload` | 经 StackPier 统一配置、部署并控制生命周期的单个受管部署单元。覆盖 `binary`、`systemd_service`、`docker_compose`、`systemd_timer` 四类。 | 不与「项目（Project）」「服务（Service）」「应用（App）」混用指代数据库实体。 |
| 驱动 | `Driver` | 封装 systemd 或 Docker Compose 特有的运行资源管理、发布、启停、状态、日志和卸载操作。四类工作负载共用的文件同步与恢复逻辑由部署流程统一管理。 | 不指数据库驱动（SQLite 驱动直称「SQLite 驱动」）。 |
| 成品 | `Artifact` | 可部署的交付内容。M0–M5 以单个二进制文件交付，M6 以项目目录交付。 | 不与工作负载、镜像或构建任务混用。 |
| 项目模板 | `Project Template`（固定标识 `template_id`，名称 `template_name`） | 管理机上可复用的项目目录，以 UUID 标识，目录使用 UUID，显示名独立保存，包含待登记内容和独立的版本历史。多个工作负载可以引用同一模板，分别部署和升级。 | 与目标机上的工作负载、Compose 项目分开。`project_name` 专指 Docker Compose 项目名。 |
| 部署关系待核实 | `Unverified Deployment Relations` | 恢复项目模板后，尚不能确认该模板关联的工作负载记录是否完整。 | 按模板判断，区别于单个实例暂时离线或一次部署结果待核实。 |
| 版本清单 | `version.json` | 记录项目模板 ID、登记时的名称、版本号、前驱版本以及各条目的路径、类型、权限和文件内容摘要。 | `version` 是清单中的版本号字段。 |
| 成品快照 | `Artifact Snapshot` | 某次登记时保存的完整项目内容。历史清理可以回收文件并留下清单。 | 编辑中的工作目录不属于快照。 |
| 异步任务 | `Task` | 记录一次工作负载变更操作（部署、启动、停止、重启、手动触发、卸载）从排队、执行到结束的全过程状态、输出日志与错误信息的持久化记录。 | 不指目标机上的定时任务（定时任务统一称 `systemd_timer` 或「定时任务」）。 |
| 备份计划 | `Backup Plan` | 管理机按周期编排一组工作负载的备份执行顺序、归档和保留策略。 | M7 平台功能，与目标机上的定时任务分开。 |
| 备份批次 | `Backup Batch` | 一次触发产生的执行记录，汇总参与的工作负载、各项结果、归档与副本。 | 一个计划可产生多个批次。手动备份也可独立产生批次。 |
| 业务备份 | `Workload Backup` | 某个工作负载通过 `backup.sh` 导出保存的单一归档数据及恢复元信息，或人工导入的同类数据。 | 独立于模板版本、系统更新快照和平台自身灾备。一个归档可以包含多份业务备份。 |
| 模板备份配置 | `Template Backup Config` | 管理机侧按模板维护的统一执行配置（`run_as`、`requires_running`、`container_access`、`env_names`、`timeout_sec`、`max_bytes`），各版本脚本可用状态由清单与配置计算；真正执行绑定版本及安全配置摘要。 | 不存放在项目模板目录内，与具体备份计划的周期和保留策略分开。 |
| 备份只读冻结态 | `Backup Freeze Mode` | 升级检测到旧版 M7 数据时自动进入的保护状态：停用全部旧计划并禁止新备份写入，保留旧记录查询与下载导出，绝不静默删除旧归档，直至管理员显式确认切换至新版结构。 | 不同于单次计划停用或普通维护模式。 |
| 备份执行项 | `Backup Item` | 一个批次内一个来源工作负载的备份目标及最终结果。 | 因依赖未满足而跳过时也有执行项。 |
| 备份尝试 | `Backup Attempt` | 对单个执行项的一次实际派发，具有唯一远端操作号与对应的系统级瞬态单元名。 | 重新取回同一份已封存归档不产生新的远端导出尝试。 |
| 备份对象 | `Backup Object` | 在一个存储位置独立校验和保留的一份原件、归档或副本。 | 同一业务备份可由多个对象承载，一个归档也可包含多个业务备份。 |
| 恢复点 | `Recovery Point` | 按批次采集/归档时间生成的 `YYYYMMDD_HHMMSS`（同秒碰撞追加 `-01` 等后缀）顶层目录，按工作负载独立存放归档成员。 | 仅组织目录与顶层清单；保留策略仍按工作负载独立计算。 |
| 持久增量缓存 | `Persistent Backup Cache` | 目标机上按 `backup_cache_root/<workload_id>/data/` 隔离存放的工作副本（经 `STACKPIER_BACKUP_CACHE_DIR` 注入 `backup.sh`）。 | 不是可代替归档的历史恢复点，不随每次运行临时清理或历史保留删除。 |
| 证书 | `Certificate` | 长期管理的一组域名、签发策略和固定目录，独立于服务器及工作负载。 | 与某次取得的证书版本区分。 |
| 证书版本 | `Certificate Version` | 一次签发或导入形成的不可变证书链及配对密钥。当前版本决定固定目录应提供的材料。 | 版本的来源可与下一次申请配置不同。 |
| 证书发布 | `Certificate Publication` | 将一套已校验的证书文件切换到管理机固定目录并核实结果。 | 不表示服务已复制、重载或正在使用。 |
| 证书执行记录 | `Certificate Run` | 一次本地证书操作及各阶段的结果，可以追溯原尝试和未完成的清理。 | 独立于有服务器归属的任务。 |
| 证书同步关系 | `Certificate Sync Target` | 授权将一张证书的当前版本同步到一台已登记服务器，包含自动同步选择。 | 不指代工作负载或证书使用方。 |
| 证书同步任务 | `Certificate Sync Task` | 针对一条关系的一次远端同步或只读核实，关联服务器任务记录。 | 与管理机的证书执行记录分开。 |
| ACME 账户 | `ACME Account` | 在指定 CA 环境登记、用于授权签发请求的身份。 | 账户私钥与每个订单的证书私钥分开。 |
| Cloudflare 凭据 | `Cloudflare Credential` | 由管理机保管、可独立引用和轮换的 Cloudflare API Token，供证书 DNS-01 验证与 DNS 记录管理共用。 | 与 ACME 账户、StackPier 登录主密钥区分。 |
| DNS 区域 | `DNS Zone` | 托管在 Cloudflare、通过 Cloudflare 凭据可见的权威域名区域，包含 Zone ID、域名、状态及权威域名服务器。 | 不在本地缓存或替代 Cloudflare 权威状态。 |
| DNS 记录 | `DNS Record` | 归属于某个 Cloudflare Zone 的单条解析记录（如 `A`、`AAAA`、`CNAME`、`TXT`、`MX`、`NS`、`CAA`、`SRV` 等）。 | 与证书的持久化 `DNS Binding` 区分。 |
| DNS 绑定 | `DNS Binding` | 一张证书对一个权威区域（Zone）及其 Cloudflare 凭据的明确选择。 | 与临时 DNS-01 挑战记录及通用 `DNS Record` 区分。 |
| 监控样本 | `MetricSample` | 单次对某台服务器采集得到的资源占用快照（CPU、负载、内存、磁盘、网络速率与运行时长），按时间序列持久化于 SQLite。 | 不指工作负载的运行状态同步记录。 |
| 连通探测 | `Probe` | 对指定服务器发起的同步 SSH 连通检查，采集主机基础信息（OS、架构、CPU 核数、内存总量）与运行能力标记（`sudo` / `systemd` / `docker_compose`）。 | 不指后台周期性的监控样本采集。 |
| 主密钥 | `MasterKey` | 配置于 JSON 配置文件并同步至 SQLite 的服务端密钥，在无用户管理模式下直接作为 HTTP API 的 Bearer Token 使用。 | 不称「管理员密码」或「加密密钥」，不用于证书材料加解密。 |
| 数据映射 | `data_mappings` | 四类工作负载共用的可选顶层配置对象，按 `file` 与 `directory` 声明部署期需从后端 Linux 主机同步至工作负载远端独占目录的路径对。 | 不称「挂载配置」「卷映射」。 |
| 映射目标 | `MappingTarget` | 按服务器与解析后的远端规范化绝对路径归集的持久化同步目标资产与历史记录，独立于单个工作负载生命周期存在。 | 不与 `Docker 卷` 混为一谈。 |

## 2. 状态与版本概念

| 术语 | 英文标识 | 定义 |
| --- | --- | --- |
| 期望状态 | `Desired State`（`desired_state`） | 用户希望工作负载保持的目标状态：常驻类为 `running` / `stopped`，定时任务类为 `enabled` / `disabled`。 |
| 观测状态 | `Observed State`（`observed_state`） | StackPier 最近一次经由远端同步观测到的工作负载实际运行状态（如 `running`、`stopped`、`failed`、`enabled`、`disabled`、`server_offline`、`unknown`）；所属服务器离线时明确标识为 `server_offline`，不使用上次同步结果。 |
| 配置修订号 | `Config Revision`（`config_revision`） | 工作负载在数据库中的期望配置版本号；每次修改配置时单调递增。 |
| 已部署修订号 | `Deployed Revision`（`deployed_revision`） | 已成功下发并在目标服务器生效的配置修订号；从未部署成功的草稿为 `0`。 |
| 成品版本 | `Artifact Version` | 项目模板内一次登记的标识。修改工作负载配置与登记成品版本相互独立。 |
| 已同步版本 | `Synced Version` | 目标机完整接收并核验项目文件后记下的版本。 |
| 同步未完成 | `Incomplete Sync` | 正式部署目录已发生变更，但逐版同步中断，尚未成功恢复部署。该状态限制运行操作，独立于任务结果和实际运行状态。 |
| 已卸载 | `Uninstalled` | M6 工作负载已移除运行资源和部署文件，仍保留运行数据、配置、标识与模板引用。可在原记录上重新部署或完全卸载。 |
| 已部署成品版本 | `Deployed Version` | 工作负载最近一次确认发布成功的成品版本。运行状态另由观测结果表示。 |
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
| 工作负载 | `Workload` / `workload` | 统一指代受管部署项；API 路径用 `/workloads` |
| 二进制工作负载 | `binary` | 对应 `workloads.type = "binary"` |
| systemd 服务 | `systemd_service` | 对应 `workloads.type = "systemd_service"` |
| Docker Compose 工作负载 | `docker_compose` | 一个受管 Compose 项目对应一个工作负载，可包含多个服务。M6 中 Dockerfile 由服务的 `build` 声明引用。 |
| 本机定时任务 | `systemd_timer` | 对应 `workloads.type = "systemd_timer"` |
| 成品 | `Artifact` / `artifact` | 禁用「包（Package）」「构建物（Build）」混称 |
| 异步任务 | `Task` / `task` | 禁用「作业（Job）」在接口与表名中混用 |
| 监控样本 | `MetricSample` / `metric_samples` | 禁用「日志（Log）」指代资源指标 |
| 连通探测 | `Probe` / `probe` | 对应 `POST /api/v1/servers/{id}/probe` |
| 卸载工作负载 | `remove` | 清理目标机上指定工作负载的受管资源。与管理机上的「删除项目模板」「清理历史版本」及 M6 的「删除草稿」区分。 |
| 手动触发 | `trigger` | 专指立即执行一次 `systemd_timer` 对应的 `.service` |
| 数据映射 | `data_mappings` | 四类工作负载共用的可选顶层字段；不称「挂载配置」「卷映射」 |
| 映射目标 | Go `workload.MappingTarget`，SQLite `workload_mapping_targets` | 服务器级资源，API 路径为 `/servers/{id}/mapping-targets`，按 `(server_id, target_path)` 唯一标识一条路径记录。 |
| 远端内容删除 | `DELETE .../mapping-targets/{target_id}` | 经路径复述确认与现场复查删除目标机文件/目录并保留本地历史；不与工作负载 `remove` 或「删除历史记录」混称 |
| 删除历史记录 | `DELETE .../mapping-targets/{target_id}/record` | 仅删除无有效引用的本地映射目标历史记录，不操作远端；不统称「手动移除」 |
