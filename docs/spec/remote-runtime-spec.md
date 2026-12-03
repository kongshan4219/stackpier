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
  3. 清洗后不得包含 `..` 路径段；
  4. 仅允许字符集 `^[A-Za-z0-9/_.-]+$`（禁止空白字符与任何 Shell 元字符如 `;`、`|`、`&`、`$`、`` ` ``、`'`、`"`）；
  5. 存储前移除尾部多余 `/`。

### 2.2 `slug` 与受管命名空间规则

- `slug` 正则：`^[a-z0-9][a-z0-9-]{0,47}$`（1–48 位小写字母、数字与连字符，以字母或数字开头），在同一 `server_id` 内唯一。
- **远端独占目录**：`<managed_root>/workloads/<slug>/`。
- **受管 `systemd` 单元名**：
  - 服务单元：`/etc/systemd/system/stackpier-<slug>.service`
  - 定时单元：`/etc/systemd/system/stackpier-<slug>.timer`
- **受管 Docker Compose 项目名**：`-p stackpier-<slug>`。
- **驱动防御断言**：写入、启停、读取日志或删除前校验目标单元或项目名称及受管路径。三种 systemd 负载和已绑定 Engine 的 Compose 负载在卸载变更前检查 `/proc/self/mountinfo`，递归删除目录前再次检查。工作负载目录本身或其下存在挂载点，或无法完成检查时，任务失败并保留记录供重试。未绑定的 Compose 草稿只读确认目录及该项目的容器、网络和卷均不存在后，可完成默认保卷卸载；显式清卷因无绑定 Engine 和可信历史而失败，不删除记录。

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
  - `run_user`（可选，默认 `root` 或 SSH 登录用户）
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
- **部署步骤**：校验 `systemd` 与 `root`/`sudo` 权限 → 创建受管目录 → 上传成品至 `releases/<artifact_id>/<filename>` 并校验远端 `sha256sum` 一致且 `chmod 0755` → 写入配置文件与 `.env`（`0600`）→ 原子切换 `current` 软链 → 原子写入 `/etc/systemd/system/stackpier-<slug>.service`（`ExecStart=<workload_dir>/current ...`）→ `systemctl daemon-reload` → 按 `desired_state` 执行 `enable --now` 或 `disable --now` → 读取 `systemctl show` 校验状态。
- **控制与日志**：
  - `start` / `stop` / `restart`：`systemctl start|stop|restart stackpier-<slug>.service`
  - 日志：`journalctl -u stackpier-<slug>.service -n <lines> --no-pager`
  - 卸载（`remove`）：`systemctl disable --now stackpier-<slug>.service` → 删除 unit 文件 → `systemctl daemon-reload` → 删除 `<workload_dir>`。

### 3.2 `systemd_service`（自定义 systemd 服务）

- **`spec_json` 字段**：`exec_start`（必填）、`working_dir`（默认 `<workload_dir>`）、`run_user`（可选）、`restart_policy`（默认 `on-failure`）、`extra_unit_options`（可选白名单键值，如 `After`、`RestartSec`、`LimitNOFILE`）。
- **部署、控制与日志**：与 `binary` 共用 `systemd` 驱动的 `.env` 落盘、unit 生成、`systemctl` 启停、`journalctl` 日志与 `remove` 流程，跳过成品上传与软链切换步骤。

### 3.3 `docker_compose`（Docker Compose 项目）

- **`spec_json` 字段**：`compose_yaml`（必填，Compose YAML 原文）、`pull_before_up`（布尔，默认 `false`）。
- **目录与环境变量**：发布文件为 `<workload_dir>/compose.yaml`（原始 YAML，`0644`）和 `.env`（`0600`）。`RenderComposeEnvFile` 按键排序，通常用单引号保留值。值中有单引号或末尾有奇数个反斜杠时，改用双引号并转义反斜杠、双引号和 `$`。Compose 插值与服务的 `env_file: .env` 均使用本次工作负载配置的值。
- **候选文件视图的实现范围**：按单个声明暂存本地输入，不复制整个工作负载目录。受管目录内的相对或绝对 `.env`、服务 `env_file` / `label_file` 和可安全解析的本地短格式 `include` 使用候选输入。递归外部文件引用、长格式 `include`、自带 `.env` 的被 include 子目录、引用正式 `compose.yaml` 的外部继承，以及外部基服务包含无法保持相对路径语义的字段，当前返回 `VALIDATION_ERROR`，不等于原生 Compose 不支持。未选中 profile 的文件声明也可能触发安全检查。文件型 `configs` / `secrets` 仅核验持久源文件，不将其重定向到任务结束即删除的暂存目录；命中受管控制文件或其别名时拒绝。引用还受文件、路径、文档数量和 YAML 展开大小上限约束。路径核验限于 SSH 可见的文件系统，不保证与 daemon 的挂载命名空间相同。
- **部署归属**：驱动检查 Compose 插件和 Engine 访问权限，必要时按 `use_sudo` 使用 `sudo -n`。首次部署先确认受管目录和项目资源未被占用，再绑定 socket 与 Engine ID。后续操作重新核对二者。Engine 已变更或已触及远端的旧记录缺少身份时，返回 `DOCKER_UNAVAILABLE`。
- **发布**：驱动在私有暂存目录解析候选配置，检查有效配置中的 bind 源严格位于工作负载目录内，然后用同一份解析结果执行项目命令。`pull_before_up` 为真时先 `pull`。期望 `running` 时执行 `up -d --remove-orphans --no-build`。期望 `stopped` 时执行 `up --no-start --remove-orphans --no-build` 后再 `stop`。服务声明 `build` 时必须同时指定成品 `image`。仅有构建来源的服务在发布、拉取或启动前返回 `VALIDATION_ERROR`。首次发布保留已校验的控制文件，供部分启动失败后卸载。更新时，驱动在操作、状态校验和本次卷账本确认均通过后才发布新文件；回执落库失败不覆盖旧控制文件。失败时保留上次成功修订，已发生的容器变更仍需同步观测。
- **状态**：在绑定的 Engine 上按 `-p stackpier-<slug> ps -a --format json` 查询，接受 JSON 数组、逐行 JSON 对象和空输出。观测排除 `compose run` 的一次性容器。有运行容器时，要求常驻容器全部运行且预期服务均存在，才记 `running`。部署时从候选配置取得预期服务，独立同步时从已发布的 YAML 取得。异常退出或部分运行记 `failed`，空项目或全部正常停止记 `stopped`。正式 YAML 缺失时仍可按项目查询现存容器。
- **控制、日志与卸载**：
  - `start` / `stop` / `restart`：`docker compose -p stackpier-<slug> start|stop|restart`
  - 日志：`docker compose -p stackpier-<slug> logs --tail <lines> --no-color`
  - 卷归属：保留自定义卷名。首次部署、更新及显式清卷均须在所选且绑定一致的 Engine 上核对实际卷。卷不存在时可按模型创建；既有非 external 卷不得仅凭名称、前缀或单个项目标签接管。不能证明属于该工作负载时，在可能修改或删除该卷的动作前拒绝。external 卷不纳管、永不清理。同一有效模型若用不同逻辑键把同一实际卷同时声明为受管和 external，拒绝部署和显式清卷，仍允许默认保卷卸载。
  - 逐卷记录从新草稿首次确认空项目并绑定 Engine 开始，以动作实际使用的有效模型记账。待确认记录、历史不完整的旧记录、项目标签或卷名均不授予删除权；同一实例转为 external 后不得凭旧受管记录删除。受管卷的创建、挂载和清理须在动作执行时约束原实例，或由覆盖该 Engine 所有相关写入者的排他条件保护。没有这类保证时拒绝风险动作，不能用两次检查或 StackPier 自身任务锁代替。
  - 现有普通 Docker 客户端的边界：共享 Engine 的命名卷 API 按名称操作，不提供预期实例条件。因此部署不能创建或接管非 external 命名卷，显式清卷也不能删除非空受管集合。`up` 重建时可能从旧容器继承挂载；不把旧容器的匿名目标、镜像 `VOLUME` 或 `volumes_from` 推断为可信的零卷模型。变更或移除既有挂载声明时，若旧容器仍有无法匹配的挂载，部署可能被拒绝。对既有容器的检查是拒绝已观察到的矛盾，不是锁定所有并发写者。
  - 卸载（`remove`）：在绑定的 Engine 上执行不带 `-v` 的 `down`，默认保留卷，只有显式 `purge_volumes: true` 才清理经重新取证的当前及已退出配置的受管卷。按项目标签确认容器和网络已清零，显式清卷还要核对历史及现场卷；项目标签只用于发现矛盾，已记账的 external 卷不计为残留受管卷。普通 `down` 也可能触发 Engine 自动删除一次性容器及其匿名卷；含此类风险时在 `down` 或部署的 `up --remove-orphans` 前拒绝。正式 YAML 缺失时，安全条件允许则按项目名尝试普通 `down`，不得回退到 `down -v`；若显式清卷且无法排除现存卷挂载，在 `down` 前失败，避免丢失唯一的现场挂载证据。显式清卷缺少可信逐卷证据或无法确认清理结果时，任务失败并保留记录和工作负载目录。确认后复检目录挂载点，再移除工作负载目录。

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
- **部署**：逐条执行 `systemd-analyze calendar -- <表达式>`，全部通过才进入远端变更阶段。非法规则返回 `VALIDATION_ERROR`，首次部署的草稿仍可直接删除。写入 `.env`（`0600`）和可选的 `run.sh`（`0755`，CRLF 转为 LF）。显式 `exec_start` 优先。仅提供脚本时，有 shebang 则直接执行，否则使用 `/bin/sh <workload_dir>/run.sh`。安装 `Type=oneshot` 的 `.service` 和引用该服务的 `.timer`，执行 `daemon-reload`，再按期望状态启用或停用 `.timer`。切换至仅 `exec_start` 时，在新单元生效后清理旧脚本。
- **控制、观测与卸载**：
  - `start` / `stop`：`systemctl enable --now` / `disable --now stackpier-<slug>.timer`（`observed_state` 为 `enabled` / `disabled`）
  - `trigger`：`systemctl start stackpier-<slug>.service` 立即执行一次受管服务。动作结束后和单独同步时均查询 `.timer`，已启用的计划在 oneshot 退出后仍显示 `enabled`。
  - 日志：`journalctl -u stackpier-<slug>.service -n <lines> --no-pager`
  - 卸载（`remove`）：停用并删除 `.timer` 与 `.service` → `systemctl daemon-reload` → 删除 `<workload_dir>`。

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

---

## 5. 待评审事项

当前一期（`P0`）远端运行时与探针规范待评审事项已全部确认并整合至上述对应章节。
