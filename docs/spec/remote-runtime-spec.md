# StackPier 远端运行时与探针规范

> 当前产品以 M6 目录模板、M7 备份恢复及后续有效合同为准。早期 M3/M5 单文件成品、数据映射、服务器卷清单/删卷及相关 API/验收编号仅供历史追溯，不能作为当前实现要求；生产入口已退役。目标机连接仅支持 root SSH（UID 0），历史 sudo 正向场景不再适用。Compose 两种卸载均保留 Docker 卷及外部挂载来源。


> 定义目标 Linux 服务器的运行前提、能力探测输出格式、受管命名空间路径约束、四类工作负载的远端落盘/控制合同，以及主机资源探针采集口径。

本文属于规范层（`docs/spec/`），只定义目标服务器上的目录结构、命名规则、单元/Compose 模板约定与探针输入输出格式。内部执行机制见[系统架构设计](../architecture/architecture-design.md#4-远端执行与隔离机制)；数据库字段见[数据模型规范](data-model-spec.md)；术语见[术语表](../glossary.md)。

## 目录

- [1. 目标机运行前提与能力探测输出格式](#1-目标机运行前提与能力探测输出格式)
- [2. 受管命名空间与路径约束](#2-受管命名空间与路径约束)
  - [2.4 M9 目标机证书目录](#24-m9-目标机证书目录)
- [3. 四类 Workload 远端落盘与控制合同](#3-四类-workload-远端落盘与控制合同)
  - [3.6 M6 目录成品运行时](#36-m6-目录成品运行时)
  - [3.7 M7 备份与首次恢复](#37-m7-备份与首次恢复)
- [4. 主机资源探针采样合同](#4-主机资源探针采样合同)
- [5. 待评审事项](#5-待评审事项)

---

## 1. 目标机运行前提与能力探测输出格式

### 1.1 目标机前提

- 目标服务器为可通过纯 SSH 直连的 Linux 主机，托管 `binary` / `systemd_service` / `systemd_timer` 时需运行 `systemd`（已确认）。
- 托管 `docker_compose` 时目标机需运行 Docker Engine 与 `docker compose` v2 插件（仅支持 root SSH）。驱动通过纯 Go SSH/SFTP 同步模板目录至受管路径后，直接使用模板原始 `compose.yaml` 调用 `docker compose -p stackpier-<slug>`，不做 `labels.json` 覆盖注入、私有候选 `config --format json` 解析或 `MountSHA` 摘要核验。
- **全工作负载与 M7 零 Python**：四类工作负载（`binary`、`systemd_service`、`systemd_timer`、`docker_compose`）与 M7 备份/恢复全部由控制端纯 Go SSH/SFTP 与目标机原生命令（`sh`、`docker compose`、系统级 `systemd-run`、`tar`、`gzip`、`sha256sum`、`find` 等）编排，**目标机零 Python 依赖**。
- 目标机不安装 StackPier Agent 或第三方监控工具（已确认）。

### 1.2 能力探测（`Probe`）输出合同

连通探测在单次非交互 SSH 命令中输出以固定前缀分隔的键值行，各检测项独立兜底退出码（不得因某项失败中断整条探测脚本）：

| 输出键 | 采集方式 | 映射目标 |
| --- | --- | --- |
| `OS_PRETTY_NAME` | `/etc/os-release` 中的 `PRETTY_NAME`（回退 `uname -srm`） | `servers.os_info` |
| `ARCH` | `uname -m` | `servers.arch` |
| `CPU_CORES` | `nproc`（回退 `/proc/cpuinfo` 计数） | `servers.cpu_cores` |
| `MEM_TOTAL_BYTES` | `/proc/meminfo` 中 `MemTotal`（KiB × 1024） | `servers.memory_total_bytes` |
| `CAP_SYSTEMD` | `command -v systemctl >/dev/null && [ -d /run/systemd/system ]` | `capabilities_json.systemd` |
| `CAP_DOCKER_COMPOSE` | `docker compose version`成功为 `true` | `capabilities_json.docker_compose` |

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

### 2.4 M9 目标机证书目录

**固定路径。** `<managed_root>/cert/<directory_name>/` 与 `workloads/` 平级，沿用 §2.1 和[数据 §5.5](data-model-spec.md#55-m8-证书与凭据)的不可变单段目录名。每张证书有独立的稳定目录。以默认根目录为例：

```text
/opt/stackpier/cert/example.com/
  fullchain.pem -> .current/fullchain.pem
  privkey.pem   -> .current/privkey.pem
  cert.pem      -> .current/cert.pem
  chain.pem     -> .current/chain.pem
  .current      -> .versions/<交付 ID>
  .versions/<交付 ID>/{fullchain.pem,privkey.pem,cert.pem,chain.pem}
```

**权限和归属。** 仅使用已验证的 SSH 身份。按[架构 §4.3](../architecture/architecture-design.md#43-非-root-与-sudo-执行模型)在目标机以已验证的 root SSH 身份落盘，能力不足即明确失败。新建证书区和子目录 `root:root 0700`，私钥 `0600`，公开文件 `0644`。不修改既有祖先权限，不向普通账号自动授权。私钥通过受保护的 SSH 输入流进入私有暂存区，不能经命令参数、环境变量、公共临时文件或终端回显传递。读取方自行解决授权和重新打开文件，跨多次打开应固定同一版本或复核配对。

1. 写前和切换前核对根路径、父目录、文件类型、归属、权限及挂载边界。除上述精确、受管的相对链接外，拒绝符号链接、硬链接文件、挂载替换、路径穿越和不可信写入者。防止检查后替换。不同目标指向同一目录不得并行接管。
2. 首次仅在目标不存在时创建完整候选目录并无覆盖发布。持久标识须能核对管理实例、证书、服务器、目录和交付操作。只凭目录名、同名文件或相同叶证书不能认领。解除后重新关联仅可复用证据一致的原副本。外部目录、未知残留、同名新证书或归属冲突一律停止，保留现场。
3. 已受管目录在同一文件系统准备全套候选。管理机对固定版本校验配对及证书链，远端逐文件核对 SHA-256、属主和权限。内容与权限已一致则不重复上传，也要更新本次核验凭据。切换前记录旧指向、候选身份及操作意图，持久化候选，原子替换 `.current` 并持久化目录，重新从四条对外路径核对完整结果。禁止逐文件覆盖和非原子降级。
4. 切换前失败保留旧代。切换后核验失败且确认当前仍是本次候选时，原子切回可验证旧代并复核。首次无旧代不得报告已回滚。断线、回执丢失或回滚不明时先只读判定：完整期望代补记成功；确认旧代或未落盘则允许重试；其他情况保持待核实，不能盲写或盲删。核实无在途写入后只清理由本次或历史交付证据确认的暂存和过期代，正常保留当前及上一代。
5. 此目录不纳入工作负载安装、映射、卸载、卷清理或整机删除的清理集合。没有远端证书删除接口。不得借同步改变服务状态、扩大 Compose 挂载权限或授予任意脚本执行能力。

**无 Python 远端执行与安全简化边界。** 证书同步与只读对账由控制端 Go 通过现有纯 Go SSH/SFTP 通道直接编排，目标机仅需基础 Linux/POSIX 命令、`flock`、root SSH（UID 0） 以及可读的 `/proc/self/mountinfo`，**不再依赖目标机 Python**。同步严格保留 `PrepareUpload` → SFTP 上传与候选准备 → `AuthorizeSwitch` → 原子切换与回读核验两阶段流程；root SFTP 将私钥传入受保护的私有暂存区，校验 SHA-256 后以固定合同安装至候选代际目录并清理暂存。目标机关键变更临界区采用 `flock -n` 互斥，首次发布在创建锁下复查目标不存在后以同文件系统原子 `mv -T` 发布（不再依赖 `renameat2(RENAME_NOREPLACE)`），路径与祖先校验基于非跟随 `stat`/`readlink` 与 `/proc/self/mountinfo` 静态检查，不对单文件或目录强制 `fsync`（中断后通过只读对账与重试按目标机实际状态收敛）；该安全简化仅适用于 StackPier 专用受管目录，明确不提供内核级毫秒竞态（TOCTOU）防护。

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
- **部署步骤**：若配置 `data_mappings` 则先按 §3.5 完成两阶段数据同步 → 校验 `systemd` 与 root SSH 权限 → 创建受管目录 → 上传成品至 `releases/<artifact_id>/<filename>` 并校验远端 `sha256sum` 一致且 `chmod 0755` → 按各自 `mode` 写入配置文件，写入 `.env`（`0600`）→ 原子切换 `current` 软链 → 原子写入 `/etc/systemd/system/stackpier-<slug>.service`（`ExecStart=<workload_dir>/current ...`）→ `systemctl daemon-reload` → 期望 `running` 时先 `enable` 再 `restart`（重部署会重启服务），期望 `stopped` 时执行 `disable --now` → 读取 `systemctl show` 校验状态。
- **控制与日志**：
  - `start` / `stop` / `restart`：`systemctl start|stop|restart stackpier-<slug>.service`
  - 日志：`journalctl -u stackpier-<slug>.service -n <lines> --no-pager`
  - 卸载（`remove`）：`systemctl disable --now stackpier-<slug>.service` → 删除 unit 文件 → `systemctl daemon-reload` → 按 §3.5 清理 `<workload_dir>`（无保留映射目标时删除整目录，有保留目标时执行差集全删）。

### 3.2 `systemd_service`（自定义 systemd 服务）

- **`spec_json` 字段**：`exec_start`（必填）、`working_dir`（默认 `<workload_dir>`）、`run_user`（可选）、`restart_policy`（默认 `on-failure`）、`extra_unit_options`（可选白名单键值，如 `After`、`RestartSec`、`LimitNOFILE`）。
- **部署、控制与日志**：与 `binary` 共用 `systemd` 驱动的 `.env` 落盘、unit 生成、`systemctl` 启停、`journalctl` 日志与 `remove` 流程，跳过成品上传与软链切换步骤。

### 3.3 `docker_compose`（Docker Compose 项目）

- **`spec_json` 字段**：`compose_yaml`（必填，Compose YAML 原文）、`pull_before_up`（布尔，默认 `false`）。
- **目录与环境变量**：发布文件为 `<workload_dir>/compose.yaml`（原始 YAML，`0644`）和 `.env`（`0600`）。`RenderComposeEnvFile` 按键排序，通常用单引号保留值。值中有单引号或末尾有奇数个反斜杠时，改用双引号并转义反斜杠、双引号和 `$`。Compose 插值与服务的 `env_file: .env` 均使用本次工作负载配置的值。特例：Compose v2.39.4 用解析进程的实际工作目录覆盖项目插值变量 `PWD`。显式设置工作负载 `env.PWD` 时，驱动在相同权限（root SSH）下先核对 `${PWD}` 与受管文件中的值；不一致则返回 `VALIDATION_ERROR`（`compose_pwd_mismatch`），不解析工作负载模型，也不切换到用户指定的目录。需要任意值时，可改用 `WORKLOAD_DIR` 等键插值；仅需容器变量时可写 `environment: {PWD: "${WORKLOAD_DIR}"}`。未声明工作负载级 `PWD` 时不作此检查。
- **候选文件视图的实现范围**：按单个声明暂存本地输入，不复制整个工作负载目录。受管目录内的相对或绝对 `.env`、服务 `env_file` / `label_file` 和可安全解析的本地短格式 `include` 使用候选输入。递归外部文件引用、长格式 `include`、自带 `.env` 的被 include 子目录、引用正式 `compose.yaml` 的外部继承，以及外部基服务包含无法保持相对路径语义的字段，当前返回 `VALIDATION_ERROR`，不等于原生 Compose 不支持。未选中 profile 的文件声明也可能触发安全检查。文件型 `configs` / `secrets` 仅核验持久源文件，不将其重定向到任务结束即删除的暂存目录；命中受管控制文件或其别名时拒绝。引用还受文件、路径、文档数量和 YAML 展开大小上限约束。路径核验限于 SSH 可见的文件系统，不保证与 daemon 的挂载命名空间相同。
- **部署归属**：驱动检查 Compose 插件和 Engine 访问权限，使用 root SSH 直接访问；无权限时明确失败。首次部署先确认受管目录和项目资源未被占用，再绑定 socket 与 Engine ID。后续操作重新核对二者。Engine 已变更或已触及远端的旧记录缺少身份时，返回 `DOCKER_UNAVAILABLE`。
- **发布**：若工作负载配置 `data_mappings`，先按 §3.5 完成全部映射目标同步（`data_mappings` 为上传清单唯一来源，同步时不读取、比对或改写 Compose YAML 的 `volumes`），同步全部成功后才进入 Compose 发布；若 Compose 返回挂载或运行错误，在 `deploy_workload` 阶段报告该错误并保留已确认的同步结果与上次成功 `deployed_revision`。驱动在私有暂存目录解析候选配置：对服务的 `bind` 源和本地卷的 `bind` / `rbind` 设备路径做核验。允许与受管树分离的外部路径，由管理员维护，StackPier 同步、追踪和卸载清理均排除这些路径。拒绝工作目录本身、其祖先、受管控制文件，以及物理路径核验时与受管树重叠的外部别名。核验通过后用同一份解析结果执行项目命令。`pull_before_up` 为真时先 `pull`。期望 `running` 时执行 `up -d --remove-orphans --no-build`。期望 `stopped` 时执行 `up --no-start --remove-orphans --no-build` 后再 `stop`。服务声明 `build` 时必须同时指定成品 `image`。仅有构建来源的服务在发布、拉取或启动前返回 `VALIDATION_ERROR`。首次发布保留已校验的控制文件，供部分启动失败后卸载。更新时，驱动在操作、状态校验和本次卷账本确认均通过后才发布新文件；更新发布在受管文件系统私有目录保留旧 `compose.yaml` 和 `.env`，用 `flock` 串行替换与恢复；要求目标支持文件硬链接。若任务成功事务不能提交，核验文件身份与摘要后恢复旧文件，不重跑容器动作。SSH 发布/恢复回执丢失、目标已替换或进程中断时不声称自动恢复，应检查错误提示的备份位置。失败时保留上次成功修订，已发生的容器变更仍需同步观测。
- **更新退休挂载**：从 v1 到 v2，不能把从 YAML 删除卷声明等同于旧挂载消失。允许安全移除旧挂载并保留卷本身；新容器不得通过镜像 `VOLUME`、匿名目标或 `volumes_from` 继承已退休的旧卷或 bind 源。依据隔离解析的候选配置与绑定 Engine 上各副本的实际挂载决定能否变更；不直接加载未经核验的旧配置/引用文件为漂移放行。需要先拆除旧容器以防继承时，只能选择已绑定项目内能核对完整 ID 的常驻副本：原直接命名卷的服务、目标、实际名及读写方式须与上次成功发布修订的可信声明相符，其他实际挂载仍须通过候选检查。不能把单独的卷名/使用历史当作更新授权。这一规则也适用于从候选中移除整个服务：服务不再出现不能代替对旧容器及其挂载的核验。只停/移除核验过的容器，不删卷；应用候选前复查余下副本。不能排除继承时在风险动作前拒绝，不发布 v2、不推进 `deployed_revision`。若退休旧副本后后续动作失败，不承诺容器自动回滚，回查已发布项目的实际状态。
- **状态**：在绑定的 Engine 上按 `-p stackpier-<slug> ps -a --format json` 查询，接受 JSON 数组、逐行 JSON 对象和空输出。观测排除 `compose run` 的一次性容器。有运行容器时，要求常驻容器全部运行且预期服务均存在，才记 `running`。部署时从候选配置取得预期服务，独立同步时从已发布的 YAML 取得。异常退出或部分运行记 `failed`，空项目或全部正常停止记 `stopped`。正式 YAML 缺失时仍可按项目查询现存容器。
- **控制、日志与卸载**：
  - `start` / `stop` / `restart`：`docker compose -p stackpier-<slug> start|stop|restart`。启动或重启前逐副本核验已发布模型的显式挂载（来源、类型、容器内目标与读写方式），漂移时不执行项目动作。对没有显式源名称的卷（包括镜像声明的 `VOLUME`），只有当前容器的完整 ID 和实际卷名、目标、读写方式与该次成功部署的挂载证据相符时，才允许启动或重启原容器。这项核验不授权重建时继承匿名卷，也不授予删卷资格。
  - 日志：`docker compose -p stackpier-<slug> logs --tail <lines> --no-color`
  - **卷和目录的身份**：在该工作负载已绑定的 Engine 上，按有效 Compose 模型的实际卷名（包括自定义 `name:`）创建或复用命名卷；不验证它是不是上次部署时的卷实例。目录只认该工作负载完整的受管路径，不按目录末级名称或项目名前缀搜索。external 卷不清理，不从项目标签或匿名挂载推导清理对象。
  - **卸载始终保卷**：只对绑定的项目执行普通 `down`，即使正式 YAML 缺失也不扩大范围。不传 `-v`，不执行卷删除或 prune。若移除目标容器可能因 `AutoRemove` 等行为间接删卷，须在变更前拒绝。旧 `purge_volumes: true` 是不支持的请求，不能降级为一次普通卸载。
  - **目录删除与保卷分别判断**：清理 `<workload_dir>` 前（存在受保护映射目标时按 §3.5 仅针对实际待删路径集合，无保留目标时针对整个 `<workload_dir>`），在绑定 Engine 上核查存活的引用方（含已停止、一次性及只读容器）以及保留下来的卷对宿主待删路径的依赖，包括未入账、当前无容器挂载的本地卷的 bind 设备路径；不管理也不清理 `<workload_dir>` 之外由管理员自管的外部路径。目录保护中的只读核查不向卷清单导入资产。`down` 后、删除目录或待删路径前，在同一条只读 Engine 连接上协商 API 版本、核对部署时的 Engine ID，检查所有剩余容器、本地卷及项目资源；不同连接返回的空清单不能作为可删依据。本地卷列表即使返回 HTTP `200`，只要 `Warnings` 非空，也不视为完整。按规范化路径分量比较：命中待删路径本身、其祖先或后代均算占用（仅位于被保护保留的映射目标子树内的引用不阻断本次卸载，交由后续远端删除前复查拦截），同前缀的兄弟目录不算。发现待删区域被占用、实际路径（含别名）无法核验或全量检查失败（包括容器枚举或检查在成功退出时仍附带警告），不删除待删目录、报告失败并保留工作负载记录；不停止占用方，不为删除目录而删卷。检查与删除不是原子操作，两者之间要求宿主挂载关系保持稳定。

**内部挂载与卷引用核验**

1. 以服务器的部署记录、项目名、已绑定的本地 socket 与 Engine ID 定位实际容器；只将其 `Mounts` 里 `Type=volume` 的实际名称入账（包括匿名卷，不含 bind/tmpfs）。成功部署时保存已核实的容器完整 ID；后续盘点只认已记录的 ID。复制 Compose 标签的另一容器可以影响引用状态，但不能产生资产记录。单凭 YAML、标签、名称前缀或整机 `volume ls` 不得建档。可能拆除容器的操作前尽力取样，操作后再刷新；无历史、无部署的空清单不触发整机发现。两次取样之间已消失的容器不保证可追溯。
2. 对每个已知卷须确认存在性，并在**同一 Engine 的所有容器**中检查引用。停止、一次性、只读挂载均算引用；平台外引用只作占用信号。任何缺项、身份不符、离线或失败均不是「无人使用」，不能抹掉上次成功观测。
3. 通过 SSH 调用 `docker system dial-stdio`，在同一条连接上读取 `/v1.41/info` 核对 Engine、盘点容器引用，并按精确卷名查询存在性。仅明确缺失记为 `absent`，无法核实记为 `unknown`。不得发送删卷请求。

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
  - 远端权限位（`chmod`）沿用本地源（跟随软链后真实目标）权限；若工作负载配置了 `run_user`（三类 `systemd` 负载），同步目标自动归属 `run_user`（按需 `chown`），未配置则沿用 SSH root 默认属主。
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

### 3.6 M6 目录成品运行时

四类工作负载共用 §2 的受管根目录、实例命名、身份和占用检查。M6 的正式目录布局、实例身份、同步与发布记录、卸载保留范围及各驱动发布失败时的处理已确认。

**全工作负载纯 Go 执行条件。** `binary`、`systemd_service`、`systemd_timer` 与 `docker_compose` 均由控制端 Go 通过现有纯 Go SSH/SFTP 通道直接编排，目标机仅需基础 Linux/POSIX 命令、对应运行时（`systemd` 或 Docker Engine + `docker compose` v2）、root SSH（UID 0）（systemd 类另需可读 `/proc/self/mountinfo`），**不再依赖目标机 Python、rsync 或额外远端二进制**。三类 systemd 负载项目文件先经 SFTP 上传到独立暂存目录并校验 SHA-256，校验与同步完成后再写入/切换 unit 并执行 `daemon-reload`/启停；上传、校验或 unit 生成失败时不改动旧版本与运行中服务，切换失败时保留现场供重试或卸载收敛。首次建立实例目录采用控制端并发控制与目标机原子 `mkdir` 碰撞防护（不再依赖 `renameat2(RENAME_NOREPLACE)`）；写入/更新/删除前执行静态符号链接与受管目录祖先权限检查（受管目录及其祖先要求 root 所有且禁止组/其他用户写入），该安全简化仅适用于 StackPier 专用受管目录，明确不提供内核级毫秒竞态（TOCTOU）防护，也不对单文件/目录强制 `fsync`（异常断电或中断后通过重试按目标机实际状态收敛）。核验失败时不接管现场。

**极简 `docker_compose` 执行模型。** `docker_compose` 复用同一纯 Go SSH/SFTP 与受管路径安全原语（`execPrivSh`、祖先目录静态软链/权限检查、相对路径穿越拦截），去掉重型护栏（`labels.json` overlay 注入、`$$` 双美元符号转义、`MountSHA` 挂载摘要漂移拦截、逐字段 `verifyContainer`、私有副本 `docker compose config --format json` 复核以及多阶段逐版目录快照校验）：

1. **受管路径与项目隔离**：固定使用 `<managed_root>/workloads/<slug>` 与 `-p stackpier-<slug>`。同步与清理严格限制在受管根目录内，拒绝 `..` 路径穿越、绝对路径和危险软链越界。
2. **同步与发布**：将选定目标版本的模板目录通过 SFTP 暂存并校验后直接同步至 `<workload_dir>/project/`（清理旧受管文件与空目录，保留独立运行数据），写入 `<workload_dir>/.env`（`0600`）与轻量状态文件（`state/identity.json`、`state/version.json`、`state/release.json`），随后直接使用模板原始 `compose.yaml` 执行 `docker compose -p stackpier-<slug>`（若存在同目录 `.env` 与 `<workload_dir>/.env`，通过 `--env-file` 依次加载，后者优先）。
3. **环境报错**：缺少 `docker`、Docker Engine 不可用或 Compose 主版本 `< 2` 返回 `docker_unavailable`；非 root SSH 登录或 Docker socket 权限不足返回 `permission_denied`。

#### 目标机工作负载目录

每个实例独占 `<managed_root>/workloads/<slug>/`，下文记作 `<workload_dir>`。以默认根目录下的 Compose 实例为例，假设模板提供 `compose.yaml`、`Dockerfile`、`.env` 和 `config/`，应用另行创建 `data/`。

```text
/opt/stackpier/workloads/orders-api/
├── project/
│   ├── compose.yaml
│   ├── Dockerfile
│   ├── .env
│   ├── config/
│   └── data/
├── .env
└── state/
    ├── identity.json
    ├── version.json
    ├── sync-plan.json
    └── release.json
```

| 实例内相对路径 | 用途 |
| --- | --- |
| `project/` | 项目文件按模板内相对路径落盘。按[顶层路径归属](../product/product-design.md#47-m6-目录成品部署)保留独立运行数据。示例中的 `data/` 仅因模板未占用而属于运行数据，名称本身不决定归属。 |
| `.env` | 平台根据实例配置生成的环境文件，权限 `0600`。与项目自带的 `project/.env` 分开。嵌套 Compose 文件仍以所选文件同目录的 `.env` 提供插值默认值，平台变量优先，项目文件保持原样。 |
| `state/identity.json` | [本实例的身份记录](#实例身份的建立与核验)。重新部署和卸载时用于核实归属。不得仅凭同名目录或相同 `slug` 接管其他实例。 |
| `state/version.json` | 最后完整同步并核验的文件清单。首次同步尚未完成时可以不存在。 |
| `state/sync-plan.json` | 未完成同步步骤的操作计划，供中断恢复时核对。 |
| `state/release.json` | 最近一次成功发布的记录。仅凭文件同步完成不能判定发布成功。 |

`state/` 由平台私有管理，与任务私有暂存区隔离。实例根目录的 `.env` 和 `state/` 均不进入项目文件比较、同步或 Compose 构建上下文。`project/state/` 仍按项目路径处理。目标机不保存管理机的 `.history/` 或整套历史快照。任务暂存仅供本次执行，清理暂存时不得移除[同步与恢复记录](data-model-spec.md#工作负载同步进度)。

#### 实例身份的建立与核验

**身份文件（已确认）。** `<workload_dir>/state/identity.json` 由管理机根据受理时的工作负载生成，四类工作负载使用相同格式。

```json
{
  "server_id": "fecf73bb-909e-49c1-820a-c81c0df8b70e",
  "workload_id": "ae643e5d-48f7-4f8a-8051-b56c86a51ec0",
  "slug": "orders-api",
  "type": "docker_compose",
  "template_id": "7db37475-207c-463e-bd6b-fd80b005cf67"
}
```

`server_id`、`workload_id` 和 `template_id` 分别对应服务器、工作负载和模板的固定 UUID。身份文件仅含上述五项。旧格式用原 `template_name` 替代 `template_id`。身份文件不得写入凭据、环境变量、任务 ID、部署版本、配置修订或其他可变配置。

**模板显示名。** v0.6.0 起改名不再读取或改写实例身份文件。旧实例沿用迁移时固定的身份名称核对，独立于后续显示名。UUID 实例始终核对模板 UUID。身份迁移结果未知时不得猜测归属。

**首次建立。** 以下步骤适用于尚未建立过身份的新实例。创建回执丢失时按下文的恢复规则核对。

1. 保存草稿、首次部署预览时按 §2.2 只读检查目标路径，不创建实例目录或身份文件。发现同名目录（含空目录）、普通文件、符号链接（含断链）或无法核实时停止。即使已有文件内容与预期身份一致，也不得作为新实例接管。
2. 首次部署任务通过预检查和文件准备后，在与正式目录同一文件系统的私有暂存区准备实例目录及 `state/identity.json`。此时不得把项目内容写入正式路径。
3. 正式写入前复查目标路径和占用。将已核验的实例目录连同身份文件原子移入 `<workload_dir>`，目标必须不存在。并发出现同名路径时停止，不覆盖、不并入、不清除对方内容。
4. 移入成功即已写入目标机。回读并核对身份后，按[同步计划](#逐版同步与恢复)开始写入项目内容。身份建立本身不推进同步版本或发布版本。

**独立核验。** 连接时按[架构 §4.2](../architecture/architecture-design.md#42-ssh-首次信任与后续校验)核验 SSH 主机指纹。对已有实例，修改前按 §2 核验受管路径，确认身份文件为本实例 `state/` 下的普通文件，逐项与管理机记录比对。缺失、损坏、无法读取、符号链接或任一字段不符时拒绝修改并提示人工检查。不自动补建身份文件，不提供强制覆盖或接管。身份一致后仍须核对运行资源和路径归属，Compose 另核对目标 Docker Engine 的端点与 ID。

**创建回执丢失。** 只有管理机已记录本实例的首次建立尝试时，才可按中断恢复流程只读核对原任务、身份文件和现场。能确认目录已移入时保留原绑定，禁止再次创建目录。结果无法核实时保留记录和现场，不自动重放、不按未写入的草稿处理。

遇到“首次建立结果未确认”时，按以下顺序核实。

1. 在任务详情核对原服务器、工作负载和首次部署时间。核实 SSH 主机指纹、受管根目录和文件系统挂载。Compose 还要核对原 Docker Engine。若原盘未挂载或连接到了其他机器，先恢复对原现场的访问。
2. 只读核对原路径的 `state/identity.json`、发布记录和运行资源。身份与现场一致时，在原工作负载重新预览并确认部署。预览不会重建目录，原中断任务仍保留失败结果。
3. 仍无目录或身份无法核实时，保留绑定并排查原机及备份。不得手工补写身份、修改数据库或把暂时失联声明为原机已销毁。若需先恢复业务，在排除原服务仍运行和数据冲突后使用独立标识新建实例，原记录留待核实。

**卸载后复用。** 保留运行数据卸载后的原实例仍须校验原身份。完全卸载后同名新建使用新的工作负载 UUID，重新通过首次建立检查。

#### 运行配置与执行时限

**配置来源。** M6 按[四类工作负载配置](api-protocol-spec.md#工作负载配置与部署)读取 `spec_json` 和 `env_json`。`executable`、`working_dir` 和 `compose_file` 均从实例的 `project/` 根目录解析。Compose 再按所选文件的目录解析项目内引用。自定义服务和定时任务的命令由 `exec_start` 提供，二进制服务由平台按程序与 `args` 生成命令。§3.1–3.5 中的单文件、内联内容、绝对工作目录和文件映射输入不适用于 M6。

**定时计划。** 沿用 §3.4 的五段 Cron 转换规则。预览和执行时，管理机根据对应配置展开全部日历表达式，目标机逐条运行 `systemd-analyze calendar -- <表达式>`。计划控制和状态查询以 `.timer` 为准，日志及立即触发以 `.service` 为准。同步前先停止定时器并关闭开机自启，再复查 oneshot 是否空闲。仅在最终版本完成同步后按期望状态发布两份单元。单元归属与内容摘要分别核实，任一不符时拒绝接管。停用计划及发布失败时的停用操作均不终止正在执行的服务。

**执行时限。** 远端部署受[管理机全局配置](data-model-spec.md#11-配置字段) `deploy_timeout_sec` 限制，默认 1800 秒，包含文件传输、镜像构建和拉取。仅在 Compose 期望运行时，外层执行时限额外预留 `compose_wait_timeout_sec`，默认 120 秒，专供发布时等待就绪。普通启停、重启和卸载仍限 5 分钟。超时按所处阶段处理，不自动重试。

#### 同步与发布记录

**记录格式（已确认）。** 下列三个 JSON 文件均位于实例的 `state/` 目录。每份记录都含 `workload_id` 和 `task_id`，分别对应工作负载 UUID 和写入该记录的部署任务 UUID。先核对[实例身份](#实例身份的建立与核验)，再按各自的任务核对受理时固定的模板、版本链、配置和操作范围。三份记录可来自不同任务。不得保存凭据、环境变量或项目文件正文。

| 文件 | 其余字段 | 约束 |
| --- | --- | --- |
| `sync-plan.json` | `from_version`、`to_version`、`operations[]` | 每次仅记录当前一步。首次部署及卸载后重新部署的起点为 `null`。同版修复起止版本相同。升级时目标为本步相邻版。 |
| `version.json` | 同步时的 `template_id` 或旧 `template_name`、`version`、`entries[]` | 最后核验完整的版本及项目文件清单。条目沿用[版本清单格式](data-model-spec.md#版本清单与版本链)，包括空目录。排除平台文件和独立运行数据。 |
| `release.json` | `version`、`config_revision`、`released_at` | 最近一次成功发布的最终版、受理时配置修订和发布时间。时间沿用上海时区 RFC 3339 格式。 |

版本号均沿用模板登记时的毫秒时间戳。`operations[]` 按执行顺序列出 `action`、相对 `project/` 的 `path` 和条目 `type`。`action` 取 `create`、`update`、`delete` 或 `repair`。写入普通文件时另记目标内容的 `sha256`。目录按路径和类型核验，删除按预期条目是否已移除核验。结合版本清单、现场归属和本次已确认范围复核路径和动作，不得直接照旧计划删除或覆盖。

**写入顺序。** 每份记录先在同一文件系统写入临时文件，核验并持久化文件后原子替换对应记录，再持久化目录变更。替换前失败保留上次完整记录。临时文件不能作为已提交的记录。

1. **写入计划。** 改动 `project/` 前保存本步计划。写入失败则不改动项目。已有未完成计划时先核实原任务及现场，禁止直接覆盖恢复依据。
2. **提交文件清单。** 整步核验通过后按本次任务原子更新 `version.json`，确认已持久化才清除该步的 `sync-plan.json`。仅推进最后完整同步版本。中间版不发布。首次同步完成前可以没有清单。
3. **提交发布记录。** 最终版达到期望状态且资源归属及适用的镜像 ID 核实后才更新 `release.json`。确认写入成功后向管理机报告发布成功。首次成功发布前可以没有该记录。发布失败保留上次成功记录。

**中断核对。** 先只读核对远端记录、管理机任务和实际内容。预览不清理残留记录。不能仅凭记录存在、版本号相同、发布时间较新或服务正在运行推进进度。

| 现场 | 核对与处理 |
| --- | --- |
| 有未完成计划，清单仍在起点或尚无首次完整清单 | 按实际路径、类型和文件 SHA-256 核对已完成项。重新部署须经用户确认，以新任务继续未完成步骤，跳过已一致的内容。 |
| 新清单已提交，计划仍在 | 清单与计划的实例、任务及本步目标一致且现场通过核验时，认定文件步骤已完成。后续执行时仅清除该步残留计划，不重复写入。若同版修复仍是旧任务清单，按未完成计划核对。 |
| 文件已同步，发布记录仍属于旧任务 | 保留既有发布结果。同版重部署也须核对本次任务 ID，不能沿用旧任务的发布成功记录。 |
| 发布记录已提交但回执丢失 | 按本次任务核对实例、目标版本、配置修订、运行资源及适用的实际镜像 ID。核实后仅补记缺失结果，不重复发布，不改写已结束的任务。 |
| 记录损坏、必要记录缺失、路径越界或现场与记录存在无法解释的冲突 | 停止操作，保留恢复资料和依赖快照，报告无法核实的阶段或路径。不得猜测进度、自动重放或回滚。 |

#### 逐版同步与恢复

**只读预览。** 按[部署预览与确认](api-protocol-spec.md#部署预览与确认)只读检查目标机身份、已有清单、未完成记录、实际文件、挂载和运行资源。预览不传输项目文件、不创建远端目录、不构建或拉取镜像，不改变服务、容器或定时器状态。任务受理后仍须重新检查现场。

**全程预检查。** 核实目标身份、受管路径、别名、挂载和权限。首次部署和从「已卸载」状态重新部署只需目标版。后者须核对保留的运行数据，遇到目标版占用其顶层路径时拒绝写入。已有部署升级按完整版本链逐步推演路径增删与类型变化，核验每份必需清单和快照，不能只对比首尾。任一步将占用独立运行路径时，拒绝部署，报告版本和路径，不改动正式目录。入口、运行工作目录、构建上下文和运行能力按最终版检查。

**文件准备。** 首次部署及确认卸载后的重新部署传输完整目标快照，跳过中间版本。对已有部署，以最后完整同步的 `state/version.json` 和未完成记录核对现场。在目标机上为受管范围内的普通文件计算 SHA-256，不以大小、时间戳或版本号代替。先区分清单内计划的类型变化和现场意外的类型冲突，后者阻止部署。升级时通过 SFTP 提前将各步所需的新增、变化和修复内容送至任务私有暂存区并核验。已一致的文件不重复传输，空目录与删除只记录操作。保留中间版独有的文件变化。

**Compose 极简同步说明。** `docker_compose` 不执行多阶段逐版目录快照、隔离副本 `docker compose config --format json` 复核、`labels.json` overlay 注入或 `MountSHA` 核验。部署预览仅做轻量只读检查（受管目录身份、Docker Compose v2 可用性与基础路径合法性）；部署执行时直接同步目标版本模板目录至 `<workload_dir>/project/`（清理旧 `state/version.json` 中已移除的受管条目，保留独立运行数据），随后直接调用模板原始 `compose.yaml`。

**暂停和复查。** 二进制与 systemd 常驻服务在全部所需文件备妥后才停一次，停服失败不改正式目录。定时任务在预检查时和暂停定时器后均检查执行状态。若正在执行，拒绝部署并恢复被本次暂停的定时器，不终止在途执行。同步期间禁止手动及自动触发。Compose 期望停止时先执行 `stop` 再执行 `up --no-start`。

**写入计划。** 每步修改正式 `project/` 内容前，按[同步与发布记录](#同步与发布记录)保存本步 `state/sync-plan.json`。

**逐步同步。** 每步写入前核对路径归属和已确认的操作。对受管条目修复缺失、覆盖已确认的异常修改，严格镜像成品子目录，按旧清单定向移除退出管理的成品条目，保留独立运行路径。同版部署也做核对和修复。已确认的额外文件自行消失可继续，禁止因父目录在删除范围内就删除未确认的新增文件。发现未经确认的新删除项或异常覆盖项立即停止，要求重新确认。整步核验成功后提交 `state/version.json`，再清除本步计划。

**同步中断。** 正式目录已改动而同步未完成时不自动回滚或启动。本次为同步停止的服务、容器保持停止，定时器保持停用，保留未完成记录。重新部署时核对实例、上次写入计划和实际内容，能确认已完成的部分不重复传输或写入。首次部署中断也须识别本实例已写内容，归属不明时停止。

#### 最终版发布与清理

1. **systemd** 三类工作负载的服务单元均可设置 `WorkingDirectory`，默认值为 `<workload_dir>/project/`，可指定已核验的项目子目录。二进制入口始终从项目根目录解析为目标机绝对路径，再与逐项参数生成启动命令。自定义服务和定时任务按 `ExecStart` 原生语法执行，不自动包装 Shell。保留单元命名、运行用户、环境文件、定时规则校验与控制动作。上传缺少执行位的程序在部署时按入口赋予必要执行权限，不改快照。仅在最终版同步完成后按期望状态发布，常驻服务启动失败时报告失败和日志。
2. **Compose** 逐版同步完成后，使用已准备的镜像执行下方项目级发布动作。逐服务核对实际使用的镜像 ID。
3. **发布记录。** 按[同步与发布记录](#同步与发布记录)提交 `state/release.json`。文件清单不能代替发布记录。
4. **回执核验。** 断线后按[中断核对规则](#同步与发布记录)只读核实主机与实例身份、远端记录及现场。证据不足时保留现场和恢复记录，不自动补发命令。
5. **任务清理。** 清理任务私有暂存，不删除恢复记录、共享镜像或全局构建缓存。

#### 发布失败与运行控制

**systemd 日志隔离。** 三类工作负载的 `.service` 通过 `LogExtraFields=STACKPIER_WORKLOAD_ID=<工作负载 UUID>` 标记日志。查询日志及发布、手动触发失败时附加日志，都按 `_SYSTEMD_UNIT` 和工作负载 UUID 同时筛选，再取指定行数并脱敏。同名新实例不能读取旧实例或无标记的记录。既有未带标记的单元重新部署后开始提供带标记的日志。

**失败边界。** 区分文件同步中断、最终发布失败和仅丢失回执。文件已完整同步后发布失败，保留已同步的文件和清单、上次成功的发布记录及配置修订，记录本次失败阶段、脱敏错误和实际运行状态。不自动回滚、重试或销毁现场。若仅回执丢失，先按[同步与发布记录](#同步与发布记录)只读核实，不能据此认定发布失败或再次执行启停。

| 驱动 | 发布与失败处理 |
| --- | --- |
| 二进制服务、systemd 常驻服务 | 写入平台环境文件、安装单元、重载、启停或核验失败时停止后续发布步骤，保留现场，报告具体阶段和可获取的 systemd 日志。期望停止时核实服务已停止且禁用开机自启，不试启动。 |
| systemd 定时任务 | 期望停用时核实定时器已停止且未启用开机自启，不试触发。发布失败时尽量保持定时器停用。若本次已启用后确认发布失败，在归属可核实的前提下尝试停止并禁用该定时器，回读并报告结果。不终止已开始的任务。停用失败或无法确认时明确提示仍可能触发。 |
| Docker Compose | 同步文件后直接调用 `docker compose` 执行发布。发布、等待就绪或后续状态查询失败时保留现场容器与可用日志，不覆盖上次成功的 `release.json`，不自动回滚或销毁。 |

**控制条件。** 受理动作时检查已知限制，执行启动、重启或手动触发前复查现场能否按上次成功发布的文件和配置运行。检查实例身份、受管文件、平台环境与实际单元或 Compose 项目、容器及镜像归属。只有旧发布仍完整可用、没有未解除的同步限制且其他检查均通过时，才能继续正常控制。仅凭旧发布记录、相同版本号或进程仍在运行均不足以认定旧发布可用。

首次发布失败，或现场变化、回执不明等导致无法确认可用的已发布版本时，按[工作负载控制协议](api-protocol-spec.md#发布失败后的控制)阻止启动、重启及手动触发。允许查看详情和可核实归属的日志、编辑配置、重新部署。停止须核实运行资源归属，卸载仍执行完整安全检查。限制不主动停止仍在运行的服务或容器。重新部署并核实发布成功后解除限制。Compose 等待超时后即使容器自行恢复健康，也只更新运行观测，不补记发布成功。

#### 卸载后的目录与记录

卸载只作用于指定实例，保留管理机上的项目模板和版本历史。卸载前复查运行资源、路径归属、挂载和占用。下表为两种方式成功后的目标机状态，归属不明或无法核实时停止清理，保留现场，不得报告成功。

| 内容 | 卸载工作负载（保留运行数据） | 完全卸载工作负载 |
| --- | --- | --- |
| 实例运行资源、`project/` 内已部署的项目文件和实例根部的 `.env` | 移除 | 移除 |
| `project/` 内独立的顶层运行数据 | 原地保留 | 仅移除确认属于本实例的受管运行数据 |
| `state/identity.json` | 保留，即使没有剩余运行数据 | 移除 |
| `state/version.json`、`state/sync-plan.json`、`state/release.json` | 移除 | 移除 |
| 所有 Docker 卷及外部挂载来源 | 保留（`keep_data` 执行 `down --remove-orphans` 不传 `-v`） | 保留（`full` 同样执行 `down --remove-orphans`，不传 `-v`） |

保留运行数据卸载后，`state/` 只保留 `identity.json`。原实例重新部署或继续完全卸载时，须重新核实目标机、实例身份和保留路径的归属，复查路径和占用。不得仅凭相同的 `slug` 或目录名复用或删除数据。管理机保留的上次部署版本仅供追溯。完全卸载须移除本实例的受管目录，不能留下阻止同一标识重新使用的空目录。

**完全卸载结果待核实。** 实例目录消失时，先查验管理机保存的原完全卸载任务和目标范围，或整机删除中该项的执行记录。核实实例目录、服务和定时器均已移除。Compose 还须在原 Engine 上核实项目容器和网络均已移除，且没有资源继续引用受管路径。保留的卷本身不阻止确认。全部核实后只补办管理机清理，不重放远端删除。没有相应执行依据或现场不符时保留管理记录。

**卸载及更新后的卷状态。** Compose 操作可能移除容器时，按 §3.3 采集已登记容器的挂载，操作后复查已解除挂载的卷。即使发布或卸载中途失败，也须考虑已发生的容器变更。同一 Engine 上仍有引用时记为 `in_use`，确认卷存在且无引用时记为 `unused`，确认卷不存在时记为 `absent`，其余情况记为 `unknown`。保留历史挂载与最近完整核查结果，卸载不执行删卷。

**彻底删除服务器。** 删除预览不连接目标机。正常删除受理后，先以只读方式核对所有待卸载实例的身份、受管路径、挂载和占用。预检查期间不得停服、停用定时器或删除资源。任一项不通过则不开始卸载。全部通过后逐个执行完全卸载，执行每项时仍按驱动要求复查现场。新发现冲突、执行失败或结果不明时立即停止，不触碰后续实例。已保留运行数据卸载的实例仍要清除其受管运行数据。从未写入目标机的草稿不触发远端删除。不得直接递归删除服务器管理根目录。原服务器已销毁且用户明确确认时，删除操作不连接原地址，不执行远端预检查或卸载。

#### Compose 发布与控制

直接使用受管路径 `<workload_dir>/project/` 下的原始 `compose.yaml`、项目名 `-p stackpier-<slug>` 以及 `--project-directory`、`--env-file`（若存在同目录 `.env` 与 `<workload_dir>/.env`，后者覆盖前者）。不生成临时 `labels.json` overlay，不做 `$$` 转义。

| 期望状态 | 发布参数 | 通过条件 |
| --- | --- | --- |
| 运行 | `up -d --build --remove-orphans [--wait --wait-timeout <秒数>]` | 命令成功且 `ps -a --format json` 聚合状态为 `running`。 |
| 停止 | 先 `stop`（若存在运行容器），再 `up --no-start --build --remove-orphans` | 命令成功且容器保持停止。无需等待健康检查。 |

等待秒数取自[数据模型 §1.1](data-model-spec.md#11-配置字段)的 `compose_wait_timeout_sec`，仅在运行模式下传入 `--wait --wait-timeout`。就绪超时保留现场与日志，记录失败。

正常控制直接执行 `docker compose -p stackpier-<slug>` 的 `start`、`stop`、`restart`（`start`/`restart` 在 `compose.yaml` 存在时附带对应文件参数）。卸载直接执行 `down --remove-orphans`：`keep_data` 不传 `-v`，保留 Docker 卷、独立运行数据与 `state/identity.json`；`full` 同样不传 `-v`，保留命名卷、匿名卷和外部卷，仅安全删除 `<workload_dir>`。卸载前核验实例目录根及子挂载（包括 bind mount），检查目标项目容器 `AutoRemove`；`down` 后核实项目容器与网络消失，完全卸载进一步只读核验其余容器及本地卷引用和实际路径别名，复查挂载表后才能递归删除。挂载表错误、仍有引用、Docker 检查不完整或挂载边界冲突时保留目录和管理记录，不重试破坏性命令。此为权限受管目录的静态防线，不承诺抵御同时修改挂载关系的其他 root 进程。不再执行 `MountSHA` 挂载摘要校验或重型 `verifyContainer` 逐字段核验。

**状态与日志。** 通过 `docker compose -p stackpier-<slug> ps -a --format json` 读取容器观测（兼容 JSON 数组与 NDJSON，忽略 `com.docker.compose.oneoff=True` 的临时容器），按[服务与容器字段](api-protocol-spec.md#compose-服务状态与日志)汇总 `services` 与聚合状态（`running` / `stopped` / `failed` / `absent`）。`running` 且未返回健康状态时标记为 `none`。

日志直接调用 `docker compose -p stackpier-<slug> logs --no-color --tail <lines> [service]`。指定 `service` 时须校验名称格式并属于当前项目的服务列表；输出按默认尾部 512 KiB 限制截断并脱敏。

---

### 3.7 M7 备份与首次恢复

#25：runner 在私有 work/ 下原子发布固定枚举阶段标记（脚本、校验、压缩、摘要）；查询瞬态单元时顺带以非跟随 stat 读取标记及固定临时包大小，不读取用户正文，不新增 SSH 查询。标记缺失或不合规仅使观测不可用，sealed 回执和清理合同不变。

复用 §3.6 root SSH（UID 0）身份核验和一次性执行环境。管理机只主动连接已登记服务器。目标机不安装备份服务、定时器或 Python 备份执行器，也不获取管理机的登录凭据。执行配置、脚本状态与升级冻结见[架构 §9.3](../architecture/architecture-design.md#93-m7-备份管理)。

#### 脚本约定与安全环境变量契约

彻底移除配置文件（无 JSON 备份定义、无路径采集/可执行程序 ELF 校验、无输出清单匹配、无格式版本号与特例）。项目模板根目录以**约定优于配置**自动识别：

- **备份脚本 `backup.sh`**：项目根目录存在普通文件 `backup.sh` 即自动识别为支持备份。拒绝软链接、硬链接、特殊文件，以及组或其他用户可写的脚本。
- **恢复脚本 `restore.sh`（可选）**：项目根目录存在普通文件 `restore.sh` 即支持脚本恢复，安全检查与 `backup.sh` 相同。无 `restore.sh` 时仅支持管理机下载或在新建恢复向导中由管理员显式指定工作负载项目目录内一个不存在的相对子目录名进行安全解压。
- **执行配置来源**：`run_as`、`requires_running`、`container_access`、`env_names`、`timeout_sec`（默认 `600` 秒）、`max_bytes`（默认 `1 GiB`）全部在管理机侧按模板集中维护，不随模板文件读取。
- **执行绑定**：按 `(template_id, template_version, security_config_digest)` 校验实例实际部署的模板版本，覆盖 `backup.sh`、`restore.sh` 及全部模板文件摘要、执行用户、容器访问、环境变量白名单。模板配置启用即可使用，无人工审批；执行时仍核对固定版本及摘要、超时、体积限制。
- **容器访问权限**：`container_access` 不隐式修改系统组或动态提权，要求 `run_as` 自身具备 Docker socket 访问权限（或显式设为 `root`）。仅 `docker_compose` 工作负载允许开启 `container_access`。

执行 `backup.sh` 与 `restore.sh` 时使用对称的环境变量注入契约：

| 环境变量 | 注入条件与说明 |
| --- | --- |
| `STACKPIER_PROJECT_DIR` | 固定注入，指向目标机 `<workload_dir>/project` 绝对路径。 |
| `STACKPIER_BACKUP_DIR` | 固定注入，指向本次尝试私有导出目录（备份）或本次已安全解包的临时数据目录（恢复）。 |
| `STACKPIER_BACKUP_CACHE_DIR` | 仅当工作负载开启 `cache_enabled = true` 且目标机配置 `backup_cache_root` 时注入，指向 `<backup_cache_root>/<workload_id>/data`（按稳定 UUID 隔离）；未开启不创建缓存目录，未配置返回 `cache_root_unconfigured`。清理单次临时目录绝不删除持久缓存；使用缓存打包期间持有 `.archive-lock` 防并发覆盖与污染。 |
| `STACKPIER_COMPOSE_PROJECT` | 仅 `docker_compose` 且 `container_access = true` 时注入受管项目名 `stackpier-<slug>`；未开启时不注入。 |
| 白名单 `env_names` | 仅从 `backup_publications` 已发布运行环境（备份）或新实例部署配置（恢复）中按白名单键名注入。 |

**高危环境变量黑名单**：管理机在配置保存与派发前双重拦截以下键名与前缀，严禁通过 `env_names` 透传或覆写：`STACKPIER_*`、`LD_*`、`DOCKER_*`、`COMPOSE_*`、`PYTHON*`、`PATH`、`HOME`、`USER`、`LOGNAME`、`SHELL`、`IFS`、`ENV`、`BASH_ENV`、`CDPATH`、`TMPDIR`、`PERL*`、`RUBY*`、`NODE_OPTIONS`（大小写精确与前缀匹配）。敏感环境变量通过 `0600` 权限受限临时环境文件注入，随清理立即销毁，严禁出现在命令行参数、日志、异常响应或清单中。

#### 系统级 `systemd-run` 进程治理

备份与恢复脚本均由控制端 Go 通过 SSH 以 root SSH 调用目标机**系统级 `systemd-run`** 启动受管瞬态单元，不依赖 `systemd --user` 或 `lingering`：

- 单元名：备份使用 `stackpier-bk-<attempt_id>.service`，恢复使用 `stackpier-rs-<restore_id>.service`。
- 核心属性：`--unit=<name>`、`--property=User=<run_as>`、`--property=WorkingDirectory=<STACKPIER_PROJECT_DIR>`、`--property=RuntimeMaxSec=<timeout_sec>`、`--property=KillMode=control-group`、`--property=TimeoutStopSec=15`、`--property=EnvironmentFile=<0600 临时文件>`。不传 `--collect`，保留失败单元供终态查询。成功单元可能已由 systemd 自动回收，查询时结合落盘回执判断结果，确认清理时显式停止并重置残留单元。
- 导出执行与产物打包均在 **`run_as` 身份上下文**内完成，防止非 `root` 脚本通过软链接诱使高权限进程越权打包。
- 保障断线存活（SSH 断开不影响正在运行的瞬态单元）与超时整树强杀（`RuntimeMaxSec` + `KillMode=control-group`）。
- 退出码非 `0` 或 `$STACKPIER_BACKUP_DIR` 为空（没有任何常规文件或目录）一律判定失败拒收。

#### 三步可靠传输（纯 Go SSH/SFTP，无 Python）

取消旧版双工六步协议与 Python 远端脚本，收口为控制端 Go 通过现有 SSH/SFTP 与原生命令编排的三类远端能力：

| 步骤 | 远端能力 | 关键规则与安全边界 |
| --- | --- | --- |
| 1. 执行导出（Export & Seal） | 预检实例身份、`state/release.json`、模板版本、`backup.sh` 与全模板摘要、`requires_running`、定时任务互斥与可用空间；在 `<workload_dir>/backup/<attempt_id>/` 创建受限私有暂存目录并写意图与 `0600` 环境文件；经系统级 `systemd-run` 执行 `backup.sh`，并在同 `run_as` 上下文对 `$STACKPIER_BACKUP_DIR` 执行安全扫描后打包生成 `archive.tar.gz` 与 `receipt.json`。 | 同一 `attempt_id` 幂等：已存在且意图一致则转为查询状态，意图不符则拒绝。打包前拦截路径穿越、绝对路径、符号链接、硬链接、设备节点、FIFO、套接字、超限字节数（`min(模板 max_bytes, 全局上限)`）与超限条目数。脚本退出码非 `0` 或导出目录为空即记失败，不生成封存结果。 |
| 2. 查询 / 取回（Status & Fetch） | 查询瞬态单元状态与 `receipt.json`，状态收敛为 `running` / `sealed` / `failed` / `unknown`。若处于 `sealed`，管理机通过 SFTP/受控流式读取 `archive.tar.gz` 与 `receipt.json` 至本地 `.staging/<attempt_id>/`。 | **断线续取不重跑脚本**：连接中断后重新发起仅查询原瞬态单元与回执，已 `sealed` 直接续取原归档。管理机对取回的归档执行**二次全量安全校验**（逐项检查路径穿越、绝对路径、软硬链接、特殊文件、总字节数、解压膨胀上限、条目数及 SHA-256 摘要），全部通过并提交业务库独立日志与索引后，才进入下一步。 |
| 3. 确认清理（Ack & Cleanup） | 仅在管理机确认校验入库成功（或确认失败且进程已停止、无可用封存输出）后，执行 `systemctl stop/reset-failed` 回收对应瞬态单元，删除 `<workload_dir>/backup/<attempt_id>/`（含环境文件与暂存归档），并在 `backup/` 为空时移除该目录。 | 清理失败不回滚已入库的本地备份、不重跑导出脚本；保留告警并允许后续仅重发清理步骤。禁止按前缀盲目清空 `backup/` 下未知目录。结果不明（`unknown`）时严禁自动清理或解锁。 |

卸载盘点兼容新版 `<workload_dir>/backup/` 与 `state/restore.json`。活动、无主或未取回的暂存目录阻止卸载及整机删除；仅管理员在原服务器已销毁确认流程中显式确认放弃无法取回的输出时，才记录放弃事实，不向同地址新服务器发起任何清理。

#### 恢复顺序与安全边界

默认仅允许恢复到**未触及远端的新工作负载**，或同一恢复操作的中断核实与续办；中断或失败时**严禁自动重跑恢复脚本或覆盖数据**。

严格执行以下四步顺序：

1. **部署模板文件（不启动服务）**：按 §3.6 同步选定的可用模板快照文件到目标 `<workload_dir>/project/`，记录 `state/restore.json`（恢复 ID、备份 ID、模板版本、恢复模式、摘要与阶段）。Compose 镜像构建或拉取阶段不接触恢复数据，也不提前启动服务。
2. **上传并校验备份**：管理机经 SFTP 将选定归档上传至 `<workload_dir>/backup/restore-<restore_id>/` 私有暂存区，目标机校验归档 SHA-256 与大小限制，在 `run_as` 上下文安全校验归档条目。
3. **执行恢复**：
   - **`restore.sh` 脚本模式**（模板含安全的 `restore.sh` 且配置启用、完整快照校验通过）：将归档安全解包至临时 `$STACKPIER_BACKUP_DIR`，以与 `backup.sh` 对称的环境契约和系统级 `systemd-run` 瞬态单元执行 `restore.sh`。
     - **Compose 场景约定**：当 `container_access = true` 时，允许 `restore.sh` 在正式启动前自行拉起临时容器或数据库容器完成导入（如 `docker compose run --rm` 或临时 `up -d`），脚本退出前负责清理临时容器；若脚本执行失败或超时，平台仅清理本次新建实例对应 `STACKPIER_COMPOSE_PROJECT` 下的残留容器与网络，**绝不触碰外部卷或已有资源**。
   - **无 `restore.sh` 安全解压模式**：仅在管理员于新建恢复向导中显式指定项目目录内一个**不存在的相对子目录名**时允许执行。禁止 `..`、绝对路径、符号链接、硬链接、设备/FIFO/套接字、超限与覆盖已有目录。解压目标默认属主为工作负载运行用户（未指定时取部署默认用户）、目录权限 `0700`、普通文件去除执行位。
4. **成功后启动服务**：仅在第 3 步退出码为 `0` 且状态落稳后，平台按部署期望配置启动服务、记录 `release.json` 并将 `state/restore.json` 标记为 `consumed`。

- **失败与中断处理**：任一步骤失败或断线后记录阶段与受控原因（`restore.json` 转 `needs_review` 或失败）。管理员可定向核实当前现场，或确认影响后完全卸载并另建新实例，禁止盲目重跑。恢复成功或以停止状态完成创建后即消费绑定，后续重部署不再重复恢复。
- **无 Python 边界**：四类工作负载（`binary`、`systemd_service`、`systemd_timer`、`docker_compose`）的部署、控制、卸载以及 M7 备份、取回、清理与四步恢复链路（含 `requires_running=true` 与 `restore.sh`/安全解压）均完全无 Python 依赖，目标机零 Python。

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

M6 远端运行时待评审事项已全部确认，见 [§3.6 M6 目录成品运行时](#36-m6-目录成品运行时)。

M7 备份执行、文件交接和首次恢复已确认，见 [§3.7](#37-m7-备份与首次恢复)。

M9 文件交付见 [§2.4](#24-m9-目标机证书目录)。

## 服务器文件操作

独立的管理员入口复用已信任 root SSH 和 SFTP。部署路径限制仍只适用于原有受管操作。编辑仅限不含 NUL 的 UTF-8 普通文件（2 MiB），设备、管道、套接字和虚拟节点禁止通用内容读写。链接本身与目标分开处理。写入在同文件系统私有暂存，校验摘要、版本、权限后原子发布，失败不截断原件。冲突优先按实例判断，外部路径、别名或无法证明隔离时按服务器互斥。平台锁不阻止外部进程修改。浏览、编辑、上传、复制移动、删除和权限属主管理均不因路径位置、文件属主或权限位而限制 root。写入前逐级核对实际父目录类型和身份，普通用户可改写的路径只提示并发风险并采用整机互斥，不自动改变目录权限。软链需先进入实际目录。递归确认绑定整树名称、inode、权限、属主、大小及纳秒修改/变更时刻，复核变化或子挂载时拒绝；不按子树属主限制。静态复核不提供内核级 TOCTOU 防护，不能阻止普通用户、其他 root 进程或应用在复核后改变现场，应先停止并发修改。暂存目录创建前记录私有 `.file-staging/` 操作凭据（管理端数据目录），创建后绑定实际 inode；传输结束后独立连接清理，离线时下次浏览重试。身份或目录无法确认时只显示待核实路径，不扫描或删除未绑定的目录。
