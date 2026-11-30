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
- 托管 `docker_compose` 时目标机需已安装 Docker Engine 与 `docker compose` v2 插件。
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
- **驱动防御断言**：任何写入、启停、日志或删除操作执行前必须校验目标单元名以 `stackpier-` 开头、删除目录严格等于 `<managed_root>/workloads/<slug>` 且经路径清理无越界。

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
- **目录布局**：`<workload_dir>/compose.yaml` + `<workload_dir>/.env`（`0600`）。
- **部署步骤**：校验目标机 `docker compose version` 可用（无 Docker Socket 权限且 `use_sudo = true` 时自动前置 `sudo -n`）→ 写入 `compose.yaml` 与 `.env` → 可选执行 `pull` → 执行 `docker compose -p stackpier-<slug> -f compose.yaml --env-file .env up -d --remove-orphans` → 解析 `docker compose -p stackpier-<slug> ps --format json` 判定 `observed_state`（全部服务 `running` 记 `running`，含异常退出记 `failed`，全停记 `stopped`）。
- **控制、日志与卸载**：
  - `start` / `stop` / `restart`：`docker compose -p stackpier-<slug> start|stop|restart`
  - 日志：`docker compose -p stackpier-<slug> logs --tail <lines> --no-color`
  - 卸载（`remove`）：默认执行 `docker compose -p stackpier-<slug> down`（**不加 `-v`，保留数据卷**；仅当任务参数显式指定 `purge_volumes: true` 时附加 `-v`）→ 删除 `<workload_dir>`。

### 3.4 `systemd_timer`（本机定时任务）

- **`spec_json` 字段**：
  - `exec_start`（若未提供 `script_content` 则必填）
  - `script_content`（可选，写入 `<workload_dir>/run.sh` 并 `0755`）
  - `schedule_type`（可选，枚举 `on_calendar` | `cron`，默认 `on_calendar`）
  - `schedule`（必填，定时表达式：当 `schedule_type == "on_calendar"` 时为 systemd 原生 `OnCalendar` 表达式；当 `schedule_type == "cron"` 时为标准 5 段 Cron 表达式 `分 时 日 月 周`，由后端确定性转换为等价 `OnCalendar` 表达式，支持数字、通配符 `*`、列表 `,`、范围 `-`、步进 `/` 与星期映射）
  - `persistent`（布尔，默认 `true`）
  - `working_dir`（默认 `<workload_dir>`）
  - `run_user`（可选）
- **部署步骤**：校验 `systemd` 与 `root`/`sudo` 权限 → 若为 `cron` 先在后端完成语法校验并转换为 `OnCalendar`（非法直接返回 `VALIDATION_ERROR`）→ 在目标机运行 `systemd-analyze calendar -- <on_calendar>` 校验最终 `OnCalendar` 规则（非法则任务失败并返回 `VALIDATION_ERROR`）→ 写入脚本（如有）与 `.env`（`0600`）→ 原子写入 `stackpier-<slug>.service`（`Type=oneshot`）与 `stackpier-<slug>.timer` → `systemctl daemon-reload` → 按 `desired_state` 执行 `enable --now` 或 `disable --now` `.timer`。
- **控制、观测与卸载**：
  - `start` / `stop`：`systemctl enable --now` / `disable --now stackpier-<slug>.timer`（`observed_state` 为 `enabled` / `disabled`）
  - `trigger`：`systemctl start stackpier-<slug>.service`（立即执行一次受管服务）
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
