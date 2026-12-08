# StackPier 远端运行时与探针规范

> 定义目标 Linux 服务器的运行前提、能力探测输出格式、受管命名空间路径约束、四类工作负载的远端落盘/控制合同，以及主机资源探针采集口径。

本文属于规范层（`docs/spec/`），只定义目标服务器上的目录结构、命名规则、单元/Compose 模板约定与探针输入输出格式。内部执行机制见[系统架构设计](../architecture/architecture-design.md#4-远端执行与隔离机制)；数据库字段见[数据模型规范](data-model-spec.md)；术语见[术语表](../glossary.md)。

## 目录

- [1. 目标机运行前提与能力探测输出格式](#1-目标机运行前提与能力探测输出格式)
- [2. 受管命名空间与路径约束](#2-受管命名空间与路径约束)
- [3. 四类 Workload 远端落盘与控制合同](#3-四类-workload-远端落盘与控制合同)
- [4. 主机资源探针采样合同](#4-主机资源探针采样合同)
- [5. 待评审事项](#5-待评审事项)

---

## 1. 目标机运行前提与能力探测输出格式

### 1.1 目标机前提

- 目标服务器为可通过纯 SSH 直连的 Linux 主机，托管 `binary` / `systemd_service` / `systemd_timer` 时需运行 `systemd`（已确认）。
- 托管 `docker_compose` 时目标机需运行 Docker Engine，并安装支持 `config --format json` 的 `docker compose` v2 插件。驱动只接受指向该主机的绝对 Unix socket。候选解析不能把正式 `.env` 或 `compose.yaml` 当作候选输入。驱动在私有暂存区解析受管文件引用；文件名插值、服务继承、profiles 和最终模型由 Compose 执行。无法建立一致文件视图时拒绝部署，不改正式文件，也不回退到先读正式配置再检查结果。
- 目标机不安装 StackPier Agent 或第三方监控工具（已确认）。

### 1.2 能力探测（`Probe`）输出合同

连通探测在单次非交互 SSH 命令中输出以固定前缀分隔的键值行，各检测项独立兜底退出码（不得因某项失败中断整条探测脚本）：

| 输出键 | 采集方式 | 映射目标 |
| --- | --- | --- |
| `OS_PRETTY_NAME` | `/etc/os-release` 中的 `PRETTY_NAME`（回退 `uname -srm`） | `servers.os_info` |
| `ARCH` | `uname -m` | `servers.arch` |
| `CPU_CORES` | `nproc`（回退 `/proc/cpuinfo` 计数） | `servers.cpu_cores` |
| `MEM_TOTAL_BYTES` | `/proc/meminfo` 中 `MemTotal`（KiB × 1024） | `servers.memory_total_bytes` |
| `CAP_SUDO` | `id -u == 0` 或 `sudo -n true` 成功为 `true` | `capabilities_json.sudo` |
| `CAP_SYSTEMD` | `command -v systemctl >/dev/null && [ -d /run/systemd/system ]` | `capabilities_json.systemd` |
| `CAP_DOCKER_COMPOSE` | `docker compose version`（或开启 `use_sudo` 时 `sudo -n docker compose version`）成功为 `true` | `capabilities_json.docker_compose` |

---

## 2. 受管命名空间与路径约束

为确保绝对不误伤系统服务与 1Panel 服务，所有远端路径与名称必须受以下规则约束：

### 2.1 `managed_root` 路径规则

- 默认值：`/opt/stackpier`。
- 合法性校验（入库前强制拦截，非法返回 `400 VALIDATION_ERROR`）：
  1. 必须以 `/` 开头的绝对路径；
  2. 不得为 `/`（根目录）或系统核心敏感根目录（如 `/etc`、`/bin`、`/usr`、`/var`、`/proc`、`/sys`、`/dev`、`/root`）；
  3. 规范化前拒绝 `.` 和 `..` 路径段；规范化后拒绝 `/dev/`、`/etc/`、`/proc/`、`/sys/` 下的路径；
  4. 仅允许字符集 `^[A-Za-z0-9/_.-]+$`（禁止空白字符与任何 Shell 元字符如 `;`、`|`、`&`、`$`、`` ` ``、`'`、`"`）；
  5. 存储前移除尾部多余 `/`。

### 2.2 `slug` 与受管命名空间规则

- `slug` 正则：`^[a-z0-9][a-z0-9-]{0,47}$`（1–48 位小写字母、数字与连字符，以字母或数字开头），在同一 `server_id` 内唯一。
- **远端独占目录**：`<managed_root>/workloads/<slug>/`（简称 `<workload_dir>`，同时作为首版 `data_mappings` 远端相对目标的解析起点）。
- 新建草稿，或编辑 `deployed_revision = 0` 且 `remote_touched = 0` 的草稿时，须在保存前只读确认 `<workload_dir>` 路径不存在。路径上有目录（含空目录）、文件或符号链接（含断链），均视为占用。无法核验时也拒绝保存。此检查不改变 `remote_touched`。已部署或已进入远端变更阶段的工作负载可编辑自身配置。首次部署任务须在进入远端变更前复查同一路径，即使未配置映射也须复查。路径已被占用或无法核验时，任务失败。
- **受管 `systemd` 单元名**：
  - 服务单元：`/etc/systemd/system/stackpier-<slug>.service`
  - 定时单元：`/etc/systemd/system/stackpier-<slug>.timer`
- **受管 Docker Compose 项目名**：`-p stackpier-<slug>`。
- **驱动防御断言**：写入、启停、读取日志或删除前校验目标单元或项目名称及受管路径。三种 systemd 负载和已绑定 Engine 的 Compose 负载在卸载变更前检查 `/proc/self/mountinfo`，执行目录清理前再次检查。存在需保留的映射目标时按 §3.5 实施保目标差集清理，挂载点与外部占用检查按**实际待删除的路径集合**执行（无保留目标时按整目录检查）；待删区域本身或其下存在挂载点、外部占用或无法完成检查时，不得删除该目录且任务不得报卸载成功，保留目录及工作负载记录供重试。Compose 还要按待删范围检查 §3.3 所列的 Engine 侧路径占用。未触及远端的 Compose 草稿须只读确认目录及项目的容器、网络和卷均不存在，方可完成保卷卸载。若有本工作负载进入映射写入的证据、尚无成功部署且尚未绑定 Engine，则须确认正式 `compose.yaml` 和 `.env` 不存在且项目资源为空，再对实际待删范围复查 Engine 占用和宿主挂载点，按 §3.5 保留映射目标。两种卸载均不得绑定 Engine 或接管同名项目。

**systemd 卸载的实现边界。** 对未部署且从未进入远端变更阶段的草稿，三种 systemd 驱动执行 `remove` 时必须保留远端原有数据。此类草稿也可使用工作负载的本地删除接口。卸载对占用的复查限于宿主挂载表；Docker Engine 的引用检查在 Compose 驱动中执行。`binary` 和 `systemd_service` 卸载时清理本工作负载的受管单元和目录，独立登记的工作负载各自管理。停用或停止失败且诊断提示单元缺失时，驱动按本次操作的准确单元名查询 systemd。只有 `Id` 匹配、`LoadState=not-found` 且 `FragmentPath` 明确为空，才可按单元已不存在继续清理。目标仍存在或无法确认时，卸载任务失败，保留单元文件、工作目录与工作负载记录。

### 2.3 环境变量文件合同

- 环境变量统一渲染为 `<workload_dir>/.env`（权限 `0600`），通过 `systemd` 的 `EnvironmentFile=` 或 `docker compose --env-file` 加载，严禁直接拼接到 `ExecStart` 或命令行参数中。

---

## 3. 四类 Workload 远端落盘与控制合同

一期锁定以下四类工作负载（已确认）。

### 3.1 `binary`（二进制成品服务）

- **`spec_json` 字段**：
  - `artifact_id`（必填，引用 `artifacts.id`）
  - `args`（可选字符串数组，启动参数）
  - `working_dir`（可选绝对路径，默认 `<workload_dir>`）
  - `run_user`（可选，写入系统级 service 的 `User=`；省略时使用 systemd 的默认服务身份 `root`）
  - `restart_policy`（可选，默认 `on-failure`）
  - `config_files`（可选数组：`path` 为相对 `<workload_dir>` 的安全相对路径、`content` 为文本内容、`mode` 默认 `0644`）
- **目录布局**：
  ```text
  <managed_root>/workloads/<slug>/
  ├── .env                          # 0600
  ├── current -> releases/<id>/<fn> # 原子切换软链
  ├── releases/<artifact_id>/<fn>   # 0755 可执行成品
  └── <可选配置文件...>
  ```
- **部署步骤**：若配置 `data_mappings` 则先按 §3.5 完成两阶段数据同步 → 校验 `systemd` 与 `root`/`sudo` 权限 → 创建受管目录 → 上传成品至 `releases/<artifact_id>/<filename>` 并校验远端 `sha256sum` 一致且 `chmod 0755` → 按各自 `mode` 写入配置文件，写入 `.env`（`0600`）→ 原子切换 `current` 软链 → 原子写入 `/etc/systemd/system/stackpier-<slug>.service`（`ExecStart=<workload_dir>/current ...`）→ `systemctl daemon-reload` → 期望 `running` 时先 `enable` 再 `restart`（重部署会重启服务），期望 `stopped` 时执行 `disable --now` → 读取 `systemctl show` 校验状态。
- **控制与日志**：
  - `start` / `stop` / `restart`：`systemctl start|stop|restart stackpier-<slug>.service`
  - 日志：`journalctl -u stackpier-<slug>.service -n <lines> --no-pager`
  - 卸载（`remove`）：`systemctl disable --now stackpier-<slug>.service` → 删除 unit 文件 → `systemctl daemon-reload` → 按 §3.5 清理 `<workload_dir>`（无保留映射目标时删除整目录，有保留目标时执行差集全删）。

### 3.2 `systemd_service`（自定义 systemd 服务）

- **`spec_json` 字段**：`exec_start`（必填）、`working_dir`（默认 `<workload_dir>`）、`run_user`（可选）、`restart_policy`（默认 `on-failure`）、`extra_unit_options`（可选白名单键值，如 `After`、`RestartSec`、`LimitNOFILE`）。
- **部署、控制与日志**：与 `binary` 共用 `systemd` 驱动的 `.env` 落盘、unit 生成、`systemctl` 启停、`journalctl` 日志与 `remove` 流程，跳过成品上传与软链切换步骤。

### 3.3 `docker_compose`（Docker Compose 项目）

- **`spec_json` 字段**：`compose_yaml`（必填，Compose YAML 原文）、`pull_before_up`（布尔，默认 `false`）。
- **目录与环境变量**：发布文件为 `<workload_dir>/compose.yaml`（原始 YAML，`0644`）和 `.env`（`0600`）。`RenderComposeEnvFile` 按键排序，通常用单引号保留值。值中有单引号或末尾有奇数个反斜杠时，改用双引号并转义反斜杠、双引号和 `$`。Compose 插值与服务的 `env_file: .env` 均使用本次工作负载配置的值。特例：Compose v2.39.4 用解析进程的实际工作目录覆盖项目插值变量 `PWD`。显式设置工作负载 `env.PWD` 时，驱动在相同权限（含 `sudo`）下先核对 `${PWD}` 与受管文件中的值；不一致则返回 `VALIDATION_ERROR`（`compose_pwd_mismatch`），不解析工作负载模型，也不切换到用户指定的目录。需要任意值时，可改用 `WORKLOAD_DIR` 等键插值；仅需容器变量时可写 `environment: {PWD: "${WORKLOAD_DIR}"}`。未声明工作负载级 `PWD` 时不作此检查。
- **候选文件视图的实现范围**：按单个声明暂存本地输入，不复制整个工作负载目录。受管目录内的相对或绝对 `.env`、服务 `env_file` / `label_file` 和可安全解析的本地短格式 `include` 使用候选输入。递归外部文件引用、长格式 `include`、自带 `.env` 的被 include 子目录、引用正式 `compose.yaml` 的外部继承，以及外部基服务包含无法保持相对路径语义的字段，当前返回 `VALIDATION_ERROR`，不等于原生 Compose 不支持。未选中 profile 的文件声明也可能触发安全检查。文件型 `configs` / `secrets` 仅核验持久源文件，不将其重定向到任务结束即删除的暂存目录；命中受管控制文件或其别名时拒绝。引用还受文件、路径、文档数量和 YAML 展开大小上限约束。路径核验限于 SSH 可见的文件系统，不保证与 daemon 的挂载命名空间相同。
- **部署归属**：驱动检查 Compose 插件和 Engine 访问权限，必要时按 `use_sudo` 使用 `sudo -n`。首次部署先确认受管目录和项目资源未被占用，再绑定 socket 与 Engine ID。后续操作重新核对二者。Engine 已变更或已触及远端的旧记录缺少身份时，返回 `DOCKER_UNAVAILABLE`。
- **发布**：若工作负载配置 `data_mappings`，先按 §3.5 完成全部映射目标同步（`data_mappings` 为上传清单唯一来源，同步时不读取、比对或改写 Compose YAML 的 `volumes`），同步全部成功后才进入 Compose 发布；若 Compose 返回挂载或运行错误，在 `deploy_workload` 阶段报告该错误并保留已确认的同步结果与上次成功 `deployed_revision`。驱动在私有暂存目录解析候选配置：对服务的 `bind` 源和本地卷的 `bind` / `rbind` 设备路径做核验。允许与受管树分离的外部路径，由管理员维护，StackPier 同步、追踪和卸载清理均排除这些路径。拒绝工作目录本身、其祖先、受管控制文件，以及物理路径核验时与受管树重叠的外部别名。核验通过后用同一份解析结果执行项目命令。`pull_before_up` 为真时先 `pull`。期望 `running` 时执行 `up -d --remove-orphans --no-build`。期望 `stopped` 时执行 `up --no-start --remove-orphans --no-build` 后再 `stop`。服务声明 `build` 时必须同时指定成品 `image`。仅有构建来源的服务在发布、拉取或启动前返回 `VALIDATION_ERROR`。首次发布保留已校验的控制文件，供部分启动失败后卸载。更新时，驱动在操作、状态校验和本次卷账本确认均通过后才发布新文件；更新发布在受管文件系统私有目录保留旧 `compose.yaml` 和 `.env`，用 `flock` 串行替换与恢复；要求目标支持文件硬链接。若任务成功事务不能提交，核验文件身份与摘要后恢复旧文件，不重跑容器动作。SSH 发布/恢复回执丢失、目标已替换或进程中断时不声称自动恢复，应检查错误提示的备份位置。失败时保留上次成功修订，已发生的容器变更仍需同步观测。
- **更新退休挂载**：从 v1 到 v2，不能把从 YAML 删除卷声明等同于旧挂载消失。允许安全移除旧挂载并保留卷本身；新容器不得通过镜像 `VOLUME`、匿名目标或 `volumes_from` 继承已退休的旧卷或 bind 源。依据隔离解析的候选配置与绑定 Engine 上各副本的实际挂载决定能否变更；不直接加载未经核验的旧配置/引用文件为漂移放行。需要先拆除旧容器以防继承时，只能选择已绑定项目内能核对完整 ID 的常驻副本：原直接命名卷的服务、目标、实际名及读写方式须与上次成功发布修订的可信声明相符，其他实际挂载仍须通过候选检查。不能把单独的卷名/使用历史当作更新授权。这一规则也适用于从候选中移除整个服务：服务不再出现不能代替对旧容器及其挂载的核验。只停/移除核验过的容器，不删卷；应用候选前复查余下副本。不能排除继承时在风险动作前拒绝，不发布 v2、不推进 `deployed_revision`。若退休旧副本后后续动作失败，不承诺容器自动回滚，回查已发布项目的实际状态。
- **状态**：在绑定的 Engine 上按 `-p stackpier-<slug> ps -a --format json` 查询，接受 JSON 数组、逐行 JSON 对象和空输出。观测排除 `compose run` 的一次性容器。有运行容器时，要求常驻容器全部运行且预期服务均存在，才记 `running`。部署时从候选配置取得预期服务，独立同步时从已发布的 YAML 取得。异常退出或部分运行记 `failed`，空项目或全部正常停止记 `stopped`。正式 YAML 缺失时仍可按项目查询现存容器。
- **控制、日志与卸载**：
  - `start` / `stop` / `restart`：`docker compose -p stackpier-<slug> start|stop|restart`。启动或重启前逐副本核验已发布模型的显式挂载（来源、类型、容器内目标与读写方式），漂移时不执行项目动作。对没有显式源名称的卷（包括镜像声明的 `VOLUME`），只有当前容器的完整 ID 和实际卷名、目标、读写方式与该次成功部署的挂载证据相符时，才允许启动或重启原容器。这项核验不授权重建时继承匿名卷，也不授予删卷资格。
  - 日志：`docker compose -p stackpier-<slug> logs --tail <lines> --no-color`
  - **卷和目录的身份**：在该工作负载已绑定的 Engine 上，按有效 Compose 模型的实际卷名（包括自定义 `name:`）创建或复用命名卷；不验证它是不是上次部署时的卷实例。目录只认该工作负载完整的受管路径，不按目录末级名称或项目名前缀搜索。external 卷不清理，不从项目标签或匿名挂载推导清理对象。
  - **卸载始终保卷**：只对绑定的项目执行普通 `down`，即使正式 YAML 缺失也不扩大范围。不传 `-v`，不执行卷删除或 prune。若移除目标容器可能因 `AutoRemove` 等行为间接删卷，须在变更前拒绝。旧 `purge_volumes: true` 是不支持的请求，不能降级为一次普通卸载。
  - **目录删除与保卷分别判断**：清理 `<workload_dir>` 前（存在受保护映射目标时按 §3.5 仅针对实际待删路径集合，无保留目标时针对整个 `<workload_dir>`），在绑定 Engine 上核查存活的引用方（含已停止、一次性及只读容器）以及保留下来的卷对宿主待删路径的依赖，包括未入账、当前无容器挂载的本地卷的 bind 设备路径；不管理也不清理 `<workload_dir>` 之外由管理员自管的外部路径。目录保护中的只读核查不向卷清单导入资产。`down` 后、删除目录或待删路径前，在同一条只读 Engine 连接上协商 API 版本、核对部署时的 Engine ID，检查所有剩余容器、本地卷及项目资源；不同连接返回的空清单不能作为可删依据。本地卷列表即使返回 HTTP `200`，只要 `Warnings` 非空，也不视为完整。按规范化路径分量比较：命中待删路径本身、其祖先或后代均算占用（仅位于被保护保留的映射目标子树内的引用不阻断本次卸载，交由后续远端删除前复查拦截），同前缀的兄弟目录不算。发现待删区域被占用、实际路径（含别名）无法核验或全量检查失败（包括容器枚举或检查在成功退出时仍附带警告），不删除待删目录、报告失败并保留工作负载记录；不停止占用方，不为删除目录而删卷。检查与删除不是原子操作，两者之间要求宿主挂载关系保持稳定。

**独立卷盘点与手动删除**：

1. 以服务器的部署记录、项目名、已绑定的本地 socket 与 Engine ID 定位实际容器；只将其 `Mounts` 里 `Type=volume` 的实际名称入账（包括匿名卷，不含 bind/tmpfs）。成功部署时保存已核实的容器完整 ID；后续盘点只认已记录的 ID。复制 Compose 标签的另一容器可阻止删卷，但不能产生资产记录。单凭 YAML、标签、名称前缀或整机 `volume ls` 不得建档。可能拆除容器的操作前尽力取样，操作后再刷新；无历史、无部署的空清单不触发整机发现。两次取样之间已消失的容器不保证可追溯。
2. 对每个已知卷须确认存在性，并在**同一 Engine 的所有容器**中检查引用。停止、一次性、只读挂载均算引用；平台外引用只作占用信号。任何缺项、身份不符、离线或失败均不是「无人使用」，不能抹掉上次成功观测。
3. 管理员的删除请求只指向服务器清单中的一个记录。即使上次显示无引用，仍须核对角色证据，重新确认绑定、卷存在且无任何容器引用。卷状态复查与手动删除均通过 SSH 调用 `docker system dial-stdio`：在同一条连接上读取 `/v1.41/info` 核对 Engine、盘点全部容器引用，并按精确卷名查询存在性。只有从该连接得到的明确缺失才可记为 `absent`；绑定无法核实时记为 `unknown`。若请求删除且卷存在、无引用，才在原连接上发送精确卷名的非强制 `DELETE`，不重连重发，不回退到集群卷 ID 前缀。Engine 不接受该版本，或无法保证精确本地名称语义时，不删除、也不改用默认协商版本重试。现场复查不是锁：若随后新增挂载，以 Engine 的占用拒绝为准。超时、执行失败或回执不明均不得报已删除；保留历史供刷新，不自动重发。

### 3.4 `systemd_timer`（本机定时任务）

- **`spec_json` 字段**：
  - `exec_start`（若未提供 `script_content` 则必填）
  - `script_content`（可选，写入 `<workload_dir>/run.sh` 并 `0755`）
  - `schedule_type`（可选，枚举 `on_calendar` | `cron`，默认 `on_calendar`）
  - `schedule`（必填，定时表达式：当 `schedule_type == "on_calendar"` 时为 systemd 原生 `OnCalendar` 表达式；当 `schedule_type == "cron"` 时为标准 5 段 Cron 表达式 `分 时 日 月 周`，由后端确定性转换为等价 `OnCalendar` 表达式，支持数字、通配符 `*`、列表 `,`、范围 `-`、步进 `/` 与星期映射）
  - `persistent`（布尔，默认 `true`）
  - `working_dir`（默认 `<workload_dir>`）
  - `run_user`（可选）
- **Cron 转换**：创建、PATCH 与直接转换均只接受 ASCII 空格（U+0020）分隔五个字段；以 ASCII Tab（U+0009）分隔返回 `VALIDATION_ERROR`。该限制不改变原生 `OnCalendar` 的校验。月份和星期支持英文缩写，`0` 和 `7` 都表示周日。数值区间可表示为 `..`，星期区间展开为星期名称列表，如 `1-5` 对应 `Mon,Tue,Wed,Thu,Fri`。日期与星期都以明确取值开头时取并集，例如 `17 3 13 * mon` 生成 `*-*-13 03:17:00` 和 `Mon *-*-* 03:17:00` 两行。任一字段以 `*` 开头时取交集，例如 `0 0 */2 * 1` 只在同时为奇数日和周一的午夜触发。
- **部署**：逐条执行 `systemd-analyze calendar -- <表达式>`；非法规则返回 `VALIDATION_ERROR`。首次部署的日历校验应在正式远端变更前完成，以便校验失败的草稿仍可直接删除。当前无映射时符合此顺序；带映射时，编排先按 §3.5 写入正式目标，再校验日历。此时失败阶段为 `deploy_workload`，已确认的映射保留，`remote_touched=1` 的半成品须走卸载或显式仅删本地记录。写入 `.env`（`0600`）和可选的 `run.sh`（`0755`，CRLF 转为 LF）。显式 `exec_start` 优先。仅提供脚本时，有 shebang 则直接执行，否则使用 `/bin/sh <workload_dir>/run.sh`。安装 `Type=oneshot` 的 `.service` 和引用该服务的 `.timer`，执行 `daemon-reload`，再按期望状态启用或停用 `.timer`。切换至仅 `exec_start` 时，在新单元生效后清理旧脚本。
- **控制、观测与卸载**：
  - `start` / `stop`：`systemctl enable --now` / `disable --now stackpier-<slug>.timer`（`observed_state` 为 `enabled` / `disabled`）
  - `trigger`：`systemctl start stackpier-<slug>.service` 立即执行一次受管服务。动作结束后和单独同步时均查询 `.timer`，已启用的计划在 oneshot 退出后仍显示 `enabled`。
  - 日志：`journalctl -u stackpier-<slug>.service -n <lines> --no-pager`
  - 卸载（`remove`）：停用 `.timer`、停止 `.service`，再删除两个单元文件 → `systemctl daemon-reload` → 按 §3.5 清理 `<workload_dir>`（无保留映射目标时删除整目录，有保留目标时执行差集全删）。停用或停止失败时按 [§2.2](#22-slug-与受管命名空间规则) 分别核验本次操作的单元。

### 3.5 工作负载数据映射同步、差集卸载与远端清理（里程碑 `M5`）

- **路径语法与解析**：
  - `data_mappings` 包含可选字符串数组 `file` 与 `directory`，每项采用 Linux POSIX 路径语法（分隔符 `/`），以单个 `:` 分隔本地源路径与远端目标路径，两侧均非空；禁止 NUL 字节、换行符、控制字符、空路径段（如 `//`）以及 `.`、`..` 路径段。
  - **本地源**：支持 `/` 开头的绝对路径与无前导 `/` 的相对路径（相对路径直接拼接到后端可执行文件所在目录；单元测试通过依赖注入临时源根目录隔离）。不额外禁止读取宿主机特定文件，但文件内容严禁输出到运行日志、错误详情或任务输出。
  - **远端目标（首版）**：仅允许无前导 `/` 的相对路径，直接拼接到 `<workload_dir>/`（禁止 `/` 开头，不突破 `managed_root` 命名空间）。不创建按工作负载 ID 分配的数据根，不注入 `STACKPIER_DATA_DIR`。
- **触发时机与同 `slug` 残留兜底**：
  - 仅在 `deploy` 执行时按任务受理快照重读后端源内容并同步（`config_revision == deployed_revision` 同样同步）；`start`、`stop`、`restart`、`trigger`、状态同步与 `remove` 均不触发。
  - 创建同 `slug` 的工作负载时核对本地映射历史。首次 `deploy` 按 §2.2 复查 `<workload_dir>` 时发现占用，已受理的任务以 `error_code=CONFLICT` 失败，`error_message` 记录原因 `namespace_residuals_exist` 和占用路径。
- **阶段一（准备整批数据）**：
  - 不配置单文件或整批同步体积/文件数上限。扫描后端本地源时**跟随符号链接**并按目标普通文件/目录内容读取；遇到源缺失、断链、循环符号链接、类型不符、特殊文件（FIFO/socket/设备文件）、不可读或扫描不完整时部署失败，所有正式目标保持原状。
  - 全量数据经 `RemoteExecutor`（纯 Go SSH/SFTP）传输至任务私有远端暂存区 `/tmp/stackpier-stage-<task_id>-<rand>`（无论成败均须清理），校验内容摘要、权限位与目录清单（含空子目录）。
  - 按规范化绝对路径拒绝以下目标冲突并指出具体路径：同批次重复或父子重叠目标；同服务器跨工作负载相同或父子重叠目标；会覆盖/包含/删除受管部署产物的目标（`.env`、`current`、`releases` 及子树、`compose.yaml`、Compose 更新备份/锁私有文件、`run.sh`、本次部署配置声明的 `binary.config_files`、Compose 候选视图受管控制文件）；远端无法安全核实的路径别名、特殊文件或镜像目标子树中的挂载点（`/proc/self/mountinfo`）。
- **阶段二（写入正式目标）与 `remote_touched`**：
  - 阶段一失败时 `remote_touched` 保留原值：未触及远端的草稿仍为 `0`，此前已触及远端的工作负载仍为 `1`。进入阶段二写入正式目标前先将 `remote_touched` 置为 `1`（此后失败须走 `remove` 或 `?force_local=true`，`remove` 须兼容单元/项目尚未建立的半成品态）。
  - 文件映射创建或原子覆盖目标文件，保留同级其他内容；目录映射保留目标目录本身，镜像普通文件与目录结构（补齐缺项、覆盖同名、保留空子目录、删除远端独有内容），兄弟目录不受影响；仅完整扫描成功的空源目录才可清空远端目标。
  - 远端权限位（`chmod`）沿用本地源（跟随软链后真实目标）权限；若工作负载配置了 `run_user`（三类 `systemd` 负载），同步目标自动归属 `run_user`（按需 `sudo -n chown`），未配置则沿用 SSH/提权默认属主。
- **阶段三（部署新版与失败语义）**：
  - 全部映射目标确认写入后才进入对应工作负载新版部署。正式目标开始变更后中断或新版部署失败，均报任务失败并保留上次成功 `deployed_revision`，持久记录失败阶段（`prepare` / `sync` / `deploy_workload`）与逐目标结果（`confirmed` / `unknown` / `not_started`），不承诺整批回滚；后端进程重启触发 `TASK_INTERRUPTED` 时将进行中目标保守标为 `unknown`。
  - `binary` 重部署时，若旧版仍需某个已从本次 `config_files` 移除的文件，管理员负责在安排映射前保留它，并在需要回退时恢复它。目录镜像仍按本次映射源执行，可能覆盖或移除该旧文件。
- **当前实现的边界**：任务在取得服务器操作锁等准备步骤就失败时，逐目标结果可能缺失。暂存区清理失败只记录警告，成功终态无法证明暂存区已回收。
- **保目标差集卸载**：
  - 卸载按服务器核对 `<workload_dir>` 内需保留的当前及历史映射目标（含 `synced` 与保守保留的 `unknown`）。无保留项时按整目录删除；有保留项时仅保留受保护目标（文件保自身，目录保其子树）及通往它们的必要父目录，差集删除 `<workload_dir>` 内其余受管产物与服务运行期非映射文件/目录。挂载点与 Compose 外部占用检查按实际待删范围执行；仅位于保留目标子树内的挂载/占用不阻断卸载。
- **映射目标远端内容删除**：
  - 仅允许 `sync_state == synced`、无有效引用且最近一次删除结果非 `deleted` / `absent` 的单个目标，在通过 `confirm_target_path` 精确复述校验、同服务器无在途 `deploy`/`remove`、同服务器无有效映射相同或父子路径冲突、与活动受管部署产物无碰撞（含已部署的 `binary.config_files`，证据见[数据模型 §3.5.3](data-model-spec.md#353-工作负载映射目标与引用历史014里程碑-m5)）、远端类型与路径别名/挂载点及 Compose 容器/本地卷占用复查后执行删除（文件只删指定文件，目录递归删除该绝对路径下当前全部内容）。
  - 本地保留记录并记录 `last_delete_result`（`deleted` | `absent` | `conflict` | `unknown` | `failed`）与 `last_delete_at`；回执不明时如实记录 `unknown`，不宣告成功、不自动重试。

---

## 4. 主机资源探针采样合同

主机监控通过复用 SSH 连接执行单次轻量 Linux 原生命令采集，不依赖任何第三方监控工具（已确认）。字段与计算口径如下：

| 指标 | 数据源 | 计算与过滤规则 |
| --- | --- | --- |
| CPU 使用率 | `/proc/stat` 首行 `cpu ...` | 与内存中该服务器上次采样累计 ticks 做差计算百分比；首次采样在单次脚本内做短间隔（如 200ms）两次采样差值 |
| 负载 | `/proc/loadavg` | 读取前 3 列 `load_1`、`load_5`、`load_15` |
| 内存 | `/proc/meminfo` | `mem_total_bytes = MemTotal * 1024`；`mem_used_bytes = (MemTotal - MemAvailable) * 1024`（无 `MemAvailable` 时回退 `MemFree + Buffers + Cached`） |
| 磁盘 | `df -B1 -P -T` | 根分区 `/` 写入 `disk_used_bytes` / `disk_total_bytes`；过滤 `tmpfs`、`devtmpfs`、`overlay`、`squashfs`、`proc`、`sysfs`、`cgroup*`、`ramfs` 后的真实挂载点快照数组写入 `disks_json` |
| 网络速率 | `/proc/net/dev` | 排除 `lo` 回环网卡，汇总所有其余接口接收/发送累计字节，与上次快照按时间间隔做差得到 `net_rx_bytes_per_sec` / `net_tx_bytes_per_sec`（计数器回绕或重启重置时置 `0`） |
| 运行时长 | `/proc/uptime` | 读取首列取整为 `uptime_sec` |

当前探针会先过滤虚拟文件系统，再提取根分区数据。若 `/` 由 `overlay` 等被过滤的文件系统承载，根分区的两个容量字段可能均为 `0`。

---

## 5. 待评审事项

当前一期（`P0`）远端运行时与探针规范待评审事项已全部确认并整合至上述对应章节。
