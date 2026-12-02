> **过程稿声明**：本文档为 `M4` 单次里程碑实现计划过程稿，权威需求、架构、协议与验收标准一律以 `docs/` 正式主题文档为准；`M4` 代码完成验收并完成正式文档终审同步后应删除本过程稿。

# StackPier M4（Docker Compose、定时任务、状态同步与后端总验收）实现计划

> **面向 AI 代理的工作者：** 必需子技能：使用 `subagent-driven-development`（推荐）或 `executing-plans` 逐任务实现此计划。步骤使用复选框（`- [ ]`）语法来跟踪进度。

**目标：** 完成一期后端剩余两类工作负载（`docker_compose` 与 `systemd_timer`）、四类工作负载统一状态同步与离线标识（`WKL-03`–`WKL-05`），并通过全链路自动化回归、真实测试 Linux 主机实机联调与正式文档终审，达成 `M4` 后端封板门槛。

**架构：** 在现有统一 `Workload` 模型与 `Operations` 异步任务编排之上，将 `internal/workload/driver` 扩展为两大驱动：`SystemdDriver` 补齐 `systemd_timer`（`.service` + `.timer` + `systemd-analyze calendar` + 确定性 5 段 Cron 转换），新增 `DockerComposeDriver` 负责 Docker Compose v2 权限自适应探测、`.env`/`compose.yaml` 原子落盘、`ps -a --format json` 状态解析与安全卸载。`Operations` 按工作负载类型分派动作、日志与状态同步，并以有界并发刷新在线服务器负载状态。

**技术栈：** Go 1.26（纯 Go、零 CGO，复用现有 `modernc.org/sqlite`、`golang.org/x/crypto/ssh`、`github.com/pkg/sftp`，不新增外部依赖）。

**规格：**
- [产品设计 §4.5, §5, §6](../../product/product-design.md)（`WKL-03`, `WKL-04`, `WKL-05`, `M4`）
- [系统架构设计 §4, §6, §7, §8, §9](../../architecture/architecture-design.md)（`D04`, `D08`, `D09`, `D11`, `D12`）
- [API 协议规范 §3.3, §4.5, §4.6](../../spec/api-protocol-spec.md)
- [数据模型规范 §3, §4.2](../../spec/data-model-spec.md)
- [远端运行时规范 §2, §3.3, §3.4](../../spec/remote-runtime-spec.md)
- [验收与测试规范 §2, §3, §4](../../acceptance/acceptance-spec.md)（`AT-11`, `AT-12`, `AT-13`, `AR-01`–`AR-05`, `SEC-01`–`SEC-04`）

---

## 全局约束

- 纯 Go、零 CGO；必须保证 Windows 本地 `go test ./... -count=1`、`go vet ./...`、`go build ./cmd/stackpier` 及 `CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build ./cmd/stackpier` 全部退出码为 `0`（`AR-05`）。
- 严格遵守单向包依赖：`workload` 与 `workload/driver` 不依赖 `api`；`systemd` 负责装配服务与双驱动，不依赖 `api`；`api` 不直接操作 SQL 或 SSH。
- 所有时间字段统一使用 `internal/clock`（`Asia/Shanghai` `+08:00` RFC 3339）；JSON 解码拒绝未知字段与 `null` 字段，支持 `spec`/`spec_json` 与 `env`/`env_json` 别名且禁止同请求混传。
- 受管命名空间硬隔离（`SEC-03`）：远端目录严格等于 `<managed_root>/workloads/<slug>`；`systemd` 单元严格为 `/etc/systemd/system/stackpier-<slug>.{service,timer}`；Docker Compose 项目名严格为 `-p stackpier-<slug>`；所有写/删前均执行驱动前置断言。
- 凭据与环境变量安全（`SEC-01`, `SEC-04`）：`.env` 权限固定 `0600`，严禁将环境变量拼入命令行；非 `root` + `use_sudo = true` 经 `/tmp/stackpier-stage-*` 原子中转并在成功/失败路径均清理；日志、任务输出与错误消息严禁泄漏 `master_key`、`ssh_secret`、`ssh_passphrase` 与 `env_json` 敏感值。
- 本地分支策略：当前仓库在 `feat/m4-docker-timer-sync` 分支直接开发，不创建 worktree，每完成一个任务即提交清晰中文 Conventional Commit，绝不自动 `git push`。
- 实机联调门禁：任何真实 Linux 主机连接与测试必须先经用户明确提供隔离测试主机并授权，严禁触碰未授权或生产主机。

## 审查重点（Review Focus）

1. **`docker_compose` `.env` 中 `$` 与 `'` 的静默破坏**：`docker compose --env-file` 在双引号内会展开 `$VAR`，若复用 systemd 双引号转义，含 `$` 的密码或哈希会被截断。**预期行为**：提供 `RenderComposeEnvFile`，值不含 `'` 时用单引号字面输出，含 `'` 时用双引号并转义 `\`、`"`、`$`。→ 在**任务 3**单元测试钉死。
2. **`docker compose ps` 默认省略已退出容器及数组/NDJSON 双格式差异**：不加 `-a` 会把全崩溃退出（`ExitCode != 0`）的栈误判为 `stopped`；仅解析 JSON 数组会在 Compose v2.21+ NDJSON 输出上失败。**预期行为**：始终执行 `ps -a --format json`，同时兼容 JSON 数组、NDJSON、空输出，并按规格准确映射 `running` / `failed` / `stopped`。→ 在**任务 3**单元测试钉死。
3. **5 段 Cron 中 `dom` 与 `dow` 同时非 `*` 的 OR 语义与语法差异**：systemd `OnCalendar` 单行对星期与日期取 AND，且范围符为 `..` 而非 `-`。**预期行为**：`dom != "*"` 且 `dow != "*"` 时输出两条 `OnCalendar`（分别约束日期与星期）；范围转为 `..`；星期展开为规范英文缩写逗号列表。→ 在**任务 1**、**任务 2**单元测试钉死。
4. **`systemd_timer` 脚本 CRLF / 缺 shebang 及 `trigger` 后观测对象错误**：Windows CRLF 换行会导致 Linux `bad interpreter`，缺 `#!` 会 `ENOEXEC`；`trigger` 后回查 oneshot `.service` 会把已启用 timer 误写成 `stopped`。**预期行为**：落盘 `run.sh` 规范化 `\r\n` 为 `\n`；缺 `#!` 且未传 `exec_start` 时生成 `ExecStart=/bin/sh <workload_dir>/run.sh`；`trigger` 与 `SyncTimerStatus` 始终观测 `.timer` 单元状态。→ 在**任务 2**、**任务 4**单元测试钉死。
5. **`systemd-analyze calendar` 校验失败时误污染远端或锁定草稿状态**：若在日历校验前调用 `BeforeMutation` 或创建 staging 目录，非法规则会导致 `remote_touched=1` 或残留远端文件。**预期行为**：`systemd-analyze calendar` 在 `BeforeMutation` 及所有远端写入前执行，失败直接返回 `400 VALIDATION_ERROR` 且不触碰远端文件与 `remote_touched`。→ 在**任务 2**、**任务 5**测试钉死。

---

## 文件结构

| 操作 | 文件路径 | 职责 |
| --- | --- | --- |
| 创建 | `internal/workload/cron.go` | 标准 5 段 Cron 解析、校验与确定性 `OnCalendar` 转换器 |
| 创建 | `internal/workload/cron_test.go` | Cron 解析/转换与边界/非法输入测试 |
| 修改 | `internal/workload/model.go` | 新增 `DockerComposeSpec`、`SystemdTimerSpec` 及对应解码器、`DesiredStateEnabled/Disabled` 常量 |
| 修改 | `internal/workload/validate.go` | 开放 `docker_compose` / `systemd_timer` 校验、按类型默认 `desired_state` 及 spec 校验 |
| 修改 | `internal/workload/service.go` | `Create` 按类型设置默认 `desired_state`（`systemd_timer` 默认 `enabled`） |
| 修改 | `internal/workload/workload_test.go` | 更新 M4 类型启用用例，覆盖两类新 spec 正反向校验与修订号递增 |
| 修改 | `internal/api/workloads_test.go` | 更新原 M3 拒绝 M4 类型测试，覆盖四类工作负载 HTTP CRUD |
| 修改 | `internal/workload/driver/namespace.go` | 新增 timer/compose 命名空间校验、`RenderComposeEnvFile` 与状态常量 |
| 修改 | `internal/workload/driver/preflight.go` | 新增 `checkManagedTimer` 与面向 compose 的路径安全检查辅助 |
| 修改 | `internal/workload/driver/systemd.go` | 导出/复用包内 helper（如 `systemd-analyze`、共享 staging/install 逻辑） |
| 创建 | `internal/workload/driver/systemd_timer.go` | `SystemdDriver` 定时任务部署、开关、手动触发、状态同步与卸载 |
| 创建 | `internal/workload/driver/systemd_timer_test.go` | `systemd_timer` 驱动单元测试（含 `SEC-03`/`SEC-04` 与日历校验前置） |
| 创建 | `internal/workload/driver/docker_compose.go` | `DockerComposeDriver`：权限/可用性预检、部署、启停重启、日志、状态同步、卸载与 `ps` JSON 解析 |
| 创建 | `internal/workload/driver/docker_compose_test.go` | `docker_compose` 驱动单元测试（含 `sudo -n`、`DOCKER_UNAVAILABLE`、`.env`、`-v` 与 `ps` 解析） |
| 修改 | `internal/workload/operations.go` | 接入双驱动、扩展动作/参数校验矩阵、按类型路由 `deploy`/`execute`/`Sync`/`Logs`、有界并发 `Refresh` |
| 修改 | `internal/systemd/runtime.go` | 同时装配 `SystemdDriver` 与 `DockerComposeDriver` 注入 `Operations` |
| 创建 | `internal/workload/operations_m4_test.go` | `Operations` 层 M4 动作矩阵、失败状态回查、并发 `Refresh` 与离线标识单测 |
| 创建 | `internal/api/m4_integration_test.go` | `AT-11`、`AT-12`、`AT-13`、`SEC-01`–`SEC-04` 端到端 HTTP 集成验收测试 |
| 按需修改 | `docs/` 正式主题文档 | M4 终审同步（实现与文档零偏差） |

---

### 任务 1：四类工作负载模型、校验与 5 段 Cron 转换器

**覆盖需求：** `WKL-03`, `WKL-04`
**关联验收：** `AT-11`, `AT-12`, `SEC-02`

**文件：**
- 创建：`internal/workload/cron.go`
- 创建：`internal/workload/cron_test.go`
- 修改：`internal/workload/model.go`
- 修改：`internal/workload/validate.go`
- 修改：`internal/workload/service.go`
- 修改：`internal/workload/workload_test.go`
- 修改：`internal/api/workloads_test.go`

**Interfaces（供后续任务引用）：**
- `internal/workload/model.go`:
  - 常量：`DesiredStateEnabled = "enabled"`、`DesiredStateDisabled = "disabled"`、`ObservedStateEnabled = "enabled"`、`ObservedStateDisabled = "disabled"`、`ScheduleTypeOnCalendar = "on_calendar"`、`ScheduleTypeCron = "cron"`
  - `type DockerComposeSpec struct { ComposeYAML string \`json:"compose_yaml"\`; PullBeforeUp bool \`json:"pull_before_up"\` }`
  - `type SystemdTimerSpec struct { ExecStart string \`json:"exec_start,omitempty"\`; ScriptContent string \`json:"script_content,omitempty"\`; ScheduleType string \`json:"schedule_type"\`; Schedule string \`json:"schedule"\`; Persistent bool \`json:"persistent"\`; WorkingDir string \`json:"working_dir,omitempty"\`; RunUser string \`json:"run_user,omitempty"\` }`
  - `func DecodeDockerComposeSpec(raw json.RawMessage) (DockerComposeSpec, error)`
  - `func DecodeSystemdTimerSpec(raw json.RawMessage) (SystemdTimerSpec, error)`
- `internal/workload/cron.go`:
  - `func ParseCronToOnCalendar(expr string) ([]string, error)`（输入标准 5 段 Cron `min hour dom month dow`，返回 1 或 2 条确定性 `OnCalendar` 表达式；非法返回 `400 VALIDATION_ERROR`，`field: "spec.schedule"`）
  - `func ResolveTimerSchedules(scheduleType, schedule string) ([]string, error)`（`on_calendar` 返回 `[schedule]`，`cron` 调用 `ParseCronToOnCalendar`）

- [ ] **步骤 1：编写 Cron 转换与校验失败测试**
  - 在 `internal/workload/cron_test.go` 中覆盖：
    - 通配与固定值：`* * * * *` → `["*-*-* *:*:00"]`；`30 3 * * *` → `["*-*-* 03:30:00"]`
    - 列表/范围/步进：`*/5 9-17/2 * * 1-5` → `["Mon,Tue,Wed,Thu,Fri *-*-* 09..17/2:00/5:00"]`
    - 星期映射：`0 0 * * 0` 与 `0 0 * * 7` 均含 `Sun`；`0 8 * * 5-7` 含 `Fri,Sat,Sun`；`0 8 * * mon,wed,fri` 含 `Mon,Wed,Fri`；月份缩写 `0 0 1 jan,dec *` → `["*-01,12-01 00:00:00"]`
    - `dom` 与 `dow` 同时非 `*`（审查重点 #3）：`15 4 1,15 * 1` → 返回两条表达式 `["*-*-01,15 04:15:00", "Mon *-*-* 04:15:00"]`
    - 非法输入全部返回 `400 VALIDATION_ERROR`：空串、4 段、6 段、越界（`60 * * * *`、`0 24 * * *`、`0 0 0 * *`、`0 0 32 * *`、`0 0 * 13 *`、`0 0 * * 8`）、步进 0（`*/0 * * * *`）、倒置范围（`10-5 * * * *`）、非法字符（`0 0 * * ;id`）

- [ ] **步骤 2：运行测试验证失败**
  - 命令：`go test ./internal/workload -run TestParseCron -count=1`
  - 预期：编译失败（`ParseCronToOnCalendar` 未定义）。

- [ ] **步骤 3：实现 `internal/workload/cron.go`**
  - 实现 5 段 Cron 解析器，严格校验每段范围（min `0..59`、hour `0..23`、dom `1..31`、month `1..12`、dow `0..7`）、列表 `,`、范围 `-`（`A <= B`，输出 `..`）、步进 `/`（`step >= 1`，`*/step` 映射 `00/step` 或 `01/step`，`N/step` 映射 `NN..MAX/step`）；星期按 `Sun..Sat` 去重规范输出（统一 `Mon,Tue,Wed,Thu,Fri,Sat,Sun` 顺序），`dom != "*"` 且 `dow != "*"` 时输出两条 `OnCalendar`。

- [ ] **步骤 4：运行 Cron 测试验证通过**
  - 命令：`go test ./internal/workload -run TestParseCron -count=1`
  - 预期：全部通过。

- [ ] **步骤 5：编写 `docker_compose` 与 `systemd_timer` 模型/服务/API 校验失败测试**
  - 在 `internal/workload/workload_test.go` 与 `internal/api/workloads_test.go` 中：
    - 替换原 `"M4 docker_compose rejected in M3"` / `"M4 systemd_timer rejected in M3"` / `"unsupported M4 type"` 用例，改为验证两类均可创建与 PATCH：
    - `docker_compose`：合法创建默认 `desired_state = "running"`、`pull_before_up = false`、`deployed_revision = 0`；允许 `desired_state = "stopped"`，拒绝 `desired_state = "enabled"`；拒绝空/纯空白/含 `\x00` 的 `compose_yaml`、未知字段及 `null` 字段。
    - `systemd_timer`：合法创建默认 `desired_state = "enabled"`、`schedule_type = "on_calendar"`、`persistent = true`；允许 `desired_state = "disabled"`，拒绝 `desired_state = "running"`；允许仅 `exec_start`、仅 `script_content` 或两者同时提供，拒绝两者均空；拒绝非法 `schedule_type`、空 `schedule`、含换行/控制字符/尾随反斜杠 `schedule`、非法 5 段 Cron、含 `\x00` 的 `script_content`、非法 `working_dir` 或 `run_user`。
    - `PATCH` 更新 spec 递增 `config_revision` 且保持 `deployed_revision = 0`、`has_pending_changes = true`。

- [ ] **步骤 6：运行测试验证失败**
  - 命令：`go test ./internal/workload ./internal/api -run "Test.*Workload" -count=1`
  - 预期：失败（新类型被拒绝或 spec 解码/默认状态不符）。

- [ ] **步骤 7：更新 `model.go`、`validate.go`、`service.go`**
  - 在 `model.go` 新增常量、`DockerComposeSpec`、`SystemdTimerSpec` 及解码函数。
  - 在 `validate.go` 放开 `TypeDockerCompose` / `TypeSystemdTimer`，新增 `defaultDesiredState(wtype)`、`parseAndValidateDockerComposeSpec`、`parseAndValidateSystemdTimerSpec`，扩展 `validateDesiredState` 与 `validateSpec`。
  - 在 `service.go` 的 `Create` 中将默认 `desiredState` 改为 `defaultDesiredState(in.Type)`。

- [ ] **步骤 8：运行包测试并提交**
  - 命令：`go test ./internal/workload ./internal/api -count=1`
  - 预期：全部通过。
  - Commit：`git add internal/workload internal/api/workloads_test.go && git commit -m "feat(workload): 支持 docker_compose 与 systemd_timer 配置模型校验及 Cron 转换"`

---

### 任务 2：受管命名空间扩展、`RenderComposeEnvFile` 与 `systemd_timer` 驱动

**覆盖需求：** `WKL-04`
**关联验收：** `AT-12`, `SEC-03`, `SEC-04`

**文件：**
- 修改：`internal/workload/driver/namespace.go`
- 修改：`internal/workload/driver/preflight.go`
- 修改：`internal/workload/driver/systemd.go`
- 创建：`internal/workload/driver/systemd_timer.go`
- 创建：`internal/workload/driver/systemd_timer_test.go`
- 修改：`internal/workload/driver/preflight_test.go`

**Interfaces（供后续任务引用）：**
- `internal/workload/driver/namespace.go`:
  - 常量：`ManagedTimerExt = ".timer"`、`DesiredStateEnabled = "enabled"`、`DesiredStateDisabled = "disabled"`、`ObservedStateEnabled = "enabled"`、`ObservedStateDisabled = "disabled"`
  - `func ManagedTimerUnitName(slug string) string` → `stackpier-<slug>.timer`
  - `func ManagedTimerUnitPath(slug string) string` → `/etc/systemd/system/stackpier-<slug>.timer`
  - `func ManagedComposeProjectName(slug string) string` → `stackpier-<slug>`
  - `type TimerNamespace struct { Namespace; TimerUnitName string; TimerUnitPath string }`
  - `func ValidateTimerNamespace(managedRoot, slug, serviceUnit, timerUnit, workloadDir string) (TimerNamespace, error)`
  - `type ComposeNamespace struct { ManagedRoot string; Slug string; ProjectName string; WorkloadDir string; ComposePath string; EnvPath string }`
  - `func ValidateComposeNamespace(managedRoot, slug, projectName, workloadDir string) (ComposeNamespace, error)`
  - `func RenderComposeEnvFile(env map[string]string) (string, error)`
- `internal/workload/driver/systemd.go`:
  - 在 `WorkloadRef` 中补充可选字段 `TimerUnitName string` 与 `ProjectName string`（为空时由 `Slug` 派生，非空时在驱动前置断言中严格校验是否匹配受管命名空间，`SEC-03`）
- `internal/workload/driver/systemd_timer.go`:
  - `type DeploySystemdTimerRequest struct { WorkloadRef; BeforeMutation func() error; TaskID string; Description string; DesiredState string; ExecStart string; ScriptContent string; OnCalendars []string; Persistent bool; WorkingDir string; RunUser string; Env map[string]string; Output io.Writer }`
  - `func (d *SystemdDriver) DeploySystemdTimer(ctx context.Context, req DeploySystemdTimerRequest) (DeployResult, error)`
  - `func (d *SystemdDriver) StartTimer(ctx context.Context, req ControlRequest) (string, error)`
  - `func (d *SystemdDriver) StopTimer(ctx context.Context, req ControlRequest) (string, error)`
  - `func (d *SystemdDriver) TriggerTimer(ctx context.Context, req ControlRequest) (string, error)`
  - `func (d *SystemdDriver) SyncTimerStatus(ctx context.Context, req SyncStatusRequest) (string, error)`
  - `func (d *SystemdDriver) RemoveTimer(ctx context.Context, req ControlRequest) error`
  - `func ParseSystemdTimerShow(output string) string`

- [ ] **步骤 1：编写 `systemd_timer` 驱动与命名空间失败测试**
  - 在 `internal/workload/driver/systemd_timer_test.go` 中覆盖：
    - 命名空间断言（`SEC-03`）：非 `stackpier-` 的 `.service` / `.timer` 名、越界 `workloadDir` 均直接拒绝，零 `Exec`/`Upload` 调用。
    - 日历远端校验前置（审查重点 #5 / `AT-12`）：当 `systemd-analyze calendar -- <expr>` 返回非 0 退出码时，`DeploySystemdTimer` 返回 `400 VALIDATION_ERROR`，断言 `BeforeMutation` 未被调用、未创建 `/tmp/stackpier-stage-*`、未上传任何文件。
    - 合法原生 `OnCalendar` 与多条 `OnCalendar` 部署：验证落盘 `.env`（`0600`）、`Type=oneshot` `.service`（含 `EnvironmentFile=<dir>/.env`，不含环境变量明文，`SEC-04`）、`.timer`（含每条 `OnCalendar=`、`Persistent=`、`Unit=stackpier-<slug>.service`、`WantedBy=timers.target`）、`daemon-reload`、`enable --now`（`desired_state=enabled`）或 `disable --now`（`desired_state=disabled`）及 staging 清理（成功与中途失败均清理）。
    - `script_content` 处理（审查重点 #4）：
      - 仅传 `script_content` 且带 Windows `\r\n` + 无 shebang：落盘 `run.sh`（`0755`）仅含 `\n`，unit `ExecStart=/bin/sh <workload_dir>/run.sh`。
      - 仅传 `script_content` 且带 `#!/usr/bin/env bash`：落盘 `run.sh`（`0755`），unit `ExecStart=<workload_dir>/run.sh`。
      - 从有脚本更新为仅 `exec_start`：清理旧 `run.sh` 并按 `exec_start` 生成 unit。
    - `StartTimer`（`enable --now .timer` → `enabled`）、`StopTimer`（`disable --now .timer` → `disabled`）、`TriggerTimer`（`systemctl start -- stackpier-<slug>.service` 后查询 `.timer` 状态，返回 `enabled` 而非 `.service` 的 `stopped`，审查重点 #4）。
    - `ParseSystemdTimerShow`：覆盖 `active` → `enabled`、`inactive` → `disabled`、`failed` → `failed`、`not-found` → `unknown`、`activating` → `deploying`。
    - `RemoveTimer`：依次 `disable --now .timer`、`stop .service`、删除 `.timer` 与 `.service`、`daemon-reload`、`rm -rf <workload_dir>`，断言双单元与目录均经过安全校验。
    - `checkManagedTimer`（`preflight_test.go`）：拒绝未受管同名 `.timer` 或 `.service`（如指向 `/lib/systemd/system/...`）。

- [ ] **步骤 2：运行测试验证失败**
  - 命令：`go test ./internal/workload/driver -count=1`
  - 预期：编译失败（新增类型与方法尚未定义）。

- [ ] **步骤 3：实现命名空间、预检与 `systemd_timer.go`**
  - 在 `namespace.go` 实现 `ManagedTimerUnitName/Path`、`ManagedComposeProjectName`、`ValidateTimerNamespace`、`ValidateComposeNamespace`、`RenderComposeEnvFile`。
  - 在 `preflight.go` 实现 `checkManagedTimer`（单次只读脚本同时验证 `.service` 与 `.timer` 路径及 `systemctl show` 归属）。
  - 在 `systemd_timer.go` 实现 `DeploySystemdTimer`、`StartTimer`、`StopTimer`、`TriggerTimer`、`SyncTimerStatus`、`RemoveTimer`、`ParseSystemdTimerShow` 及 `.service`/`.timer` 模板渲染（严格单行 Description/OnCalendar/ExecStart 校验防注入）。

- [ ] **步骤 4：运行驱动测试并提交**
  - 命令：`go test ./internal/workload/driver -count=1`
  - 预期：全部通过。
  - Commit：`git add internal/workload/driver && git commit -m "feat(driver): 实现 systemd_timer 驱动与扩展命名空间校验"`

---

### 任务 3：实现 `docker_compose` 远端驱动

**覆盖需求：** `WKL-03`
**关联验收：** `AT-11`, `SEC-03`, `SEC-04`

**文件：**
- 创建：`internal/workload/driver/docker_compose.go`
- 创建：`internal/workload/driver/docker_compose_test.go`

**Interfaces（供后续任务引用）：**
- `internal/workload/driver/docker_compose.go`:
  - `type DockerComposeDriver struct { ... }`
  - `func NewDockerComposeDriver(exec remote.Executor, uploader remote.Uploader) *DockerComposeDriver`
  - `type DeployComposeRequest struct { WorkloadRef; BeforeMutation func() error; TaskID string; DesiredState string; ComposeYAML string; PullBeforeUp bool; Env map[string]string; Output io.Writer }`
  - `type RemoveComposeRequest struct { ControlRequest; PurgeVolumes bool }`
  - `func (d *DockerComposeDriver) Deploy(ctx context.Context, req DeployComposeRequest) (DeployResult, error)`
  - `func (d *DockerComposeDriver) Start(ctx context.Context, req ControlRequest) (string, error)`
  - `func (d *DockerComposeDriver) Stop(ctx context.Context, req ControlRequest) (string, error)`
  - `func (d *DockerComposeDriver) Restart(ctx context.Context, req ControlRequest) (string, error)`
  - `func (d *DockerComposeDriver) SyncStatus(ctx context.Context, req SyncStatusRequest) (string, error)`
  - `func (d *DockerComposeDriver) ReadLogs(ctx context.Context, req ReadLogsRequest) (string, error)`
  - `func (d *DockerComposeDriver) Remove(ctx context.Context, req RemoveComposeRequest) error`
  - `func ParseComposePSJSON(output string) (string, error)`

- [ ] **步骤 1：编写 `docker_compose` 驱动失败测试**
  - 在 `internal/workload/driver/docker_compose_test.go` 中覆盖：
    - `RenderComposeEnvFile`（审查重点 #1）：含 `$SECRET` / `$2a$10$abc` 密码用单引号保留字面 `$`；含单引号 `it's$1` 时切双引号并转义 `\\`、`\"`、`\$`；按键字典序稳定输出；非法键或含换行/NUL 返回 `400 VALIDATION_ERROR`。
    - `ParseComposePSJSON`（审查重点 #2）：
      - JSON 数组格式：全部 `running` → `running`；全 `exited(0)` / `stopped` / `[]` / 空串 → `stopped`；含 `exited(1)` / `dead` / `restarting` → `failed`；部分 `running` 部分 `exited(0)` → `failed`；非法 JSON → 返回错误。
      - NDJSON 格式（多行对象）：同样覆盖 `running` / `stopped` / `failed` 全部路径。
    - 命名空间隔离（`SEC-03`）：非 `stackpier-` 项目名或越界 `workloadDir` 拒绝且零远端命令。
    - 权限与可用性探测：
      - 普通用户有 Docker socket 权限 → 不加 `sudo -n`；
      - 普通用户无 Docker socket 权限且 `use_sudo = true` → 自动前置 `sudo -n` 执行 `docker compose` 与 staging 安装，且无论部署成功还是 `up` 中途失败均清理 `/tmp/stackpier-stage-*`（`AT-11`, `SEC-04`）；
      - 目标机未安装 `docker compose` v2 或 daemon 未运行 → 返回 `422 DOCKER_UNAVAILABLE`；
      - 无 Docker socket 权限且 `use_sudo = false`，或 `use_sudo = true` 但免密 sudo 不可用 → 返回 `422 REMOTE_PERMISSION_DENIED`。
    - `Deploy`：写入 `compose.yaml`（`0644`）与 `.env`（`0600`），验证命令均携带 `-p stackpier-<slug> -f <workload_dir>/compose.yaml --env-file <workload_dir>/.env`；`pull_before_up=true` 时先 `pull`；`desired_state=running` 执行 `up -d --remove-orphans`；`desired_state=stopped` 执行 `up --no-start --remove-orphans` + `stop`；结束后调用 `ps -a --format json`。
    - `Start`/`Stop`/`Restart`、`ReadLogs`（`logs --tail <lines> --no-color` 且有界尾部截断）、`SyncStatus`（直接按 `-p stackpier-<slug> ps -a --format json` 查询，不依赖 `compose.yaml` 存在）。
    - `Remove`：`PurgeVolumes=false` 执行 `down`（断言**不含** `-v`）并删 `<workload_dir>`；`PurgeVolumes=true` 执行 `down -v` 并删 `<workload_dir>`；`compose.yaml` 缺失时仍可按 `-p stackpier-<slug> down [-v]` 清理。

- [ ] **步骤 2：运行测试验证失败**
  - 命令：`go test ./internal/workload/driver -run "Test.*Compose|TestRenderComposeEnv" -count=1`
  - 预期：编译失败（`DockerComposeDriver` 未定义）。

- [ ] **步骤 3：实现 `internal/workload/driver/docker_compose.go`**
  - 实现 `DockerComposeDriver` 全部方法、Docker 权限/可用性单次探测脚本、路径安全检查（`fileSudo == false && !isRoot` 时允许当前用户属主目录且禁止 symlink 与 `022` 写位）、`ParseComposePSJSON` 与 `422 DOCKER_UNAVAILABLE` / `422 REMOTE_PERMISSION_DENIED` 错误映射。

- [ ] **步骤 4：运行驱动测试并提交**
  - 命令：`go test ./internal/workload/driver -count=1`
  - 预期：全部通过。
  - Commit：`git add internal/workload/driver && git commit -m "feat(driver): 实现 docker_compose 驱动与权限探测状态解析"`

---

### 任务 4：编排层四类动作路由、状态同步与运行时装配

**覆盖需求：** `WKL-03`, `WKL-04`, `WKL-05`
**关联验收：** `AT-11`, `AT-12`, `AT-13`, `AR-03`, `SEC-01`

**文件：**
- 修改：`internal/workload/operations.go`
- 修改：`internal/systemd/runtime.go`
- 修改：`internal/systemd/runtime_test.go`
- 创建：`internal/workload/operations_m4_test.go`

**Interfaces（供后续任务引用）：**
- `internal/workload/operations.go`:
  - `func NewOperations(w *Service, t *task.Service, s *server.Repository, sd *driver.SystemdDriver, cd *driver.DockerComposeDriver, c config.Config) *Operations`（若 `cd == nil` 且调用 compose 操作返回内部配置错误）
  - 保持 `Enqueue`、`Run`、`Sync`、`Logs`、`Refresh`、`Recover` 签名兼容 HTTP 层与 `runtime.go`。

- [ ] **步骤 1：编写编排层 M4 动作矩阵、同步与刷新失败测试**
  - 在 `internal/workload/operations_m4_test.go` 中覆盖：
    - 动作校验矩阵：`docker_compose` 允许 `deploy/start/stop/restart/remove`（支持 `purge_volumes: true/false`），拒绝 `trigger`；`systemd_timer` 允许 `deploy/start/stop/trigger/remove`，拒绝 `restart` 与 `purge_volumes: true`；`binary`/`systemd_service` 拒绝 `trigger` 与 `purge_volumes: true`；四类未部署（`deployed_revision == 0`）均拒绝 `start/stop/restart/trigger`。
    - `docker_compose` 异步执行链路：`deploy`、`start`/`stop`/`restart`、`remove`（分别验证 `purge_volumes` 默认 `false` 与显式 `true` 写入 `payload_json` 与传递给驱动）、`Logs` 与 `Sync`（含任务失败时调用 `DockerComposeDriver.SyncStatus` 刷新而非 `SystemdDriver.SyncStatus`）。
    - `systemd_timer` 异步执行链路：Cron 规则转换后传给 `DeploySystemdTimer`、`start`/`stop`/`trigger`、`Logs`（读 `.service` 的 `journalctl`）、`Sync`（调 `SyncTimerStatus`）、`remove`（调 `RemoveTimer`），以及 `trigger` 后观测状态保持 `enabled`（审查重点 #4）。
    - `Refresh`（`WKL-05` / `AT-13`）：多服务器四类工作负载并发刷新，一台慢主机不阻塞其他主机完成；离线服务器工作负载不触发 SSH 并置 `observed_state = "server_offline"`。

- [ ] **步骤 2：运行测试验证失败**
  - 命令：`go test ./internal/workload ./internal/systemd -count=1`
  - 预期：编译或用例失败。

- [ ] **步骤 3：更新 `internal/workload/operations.go` 与 `internal/systemd/runtime.go`**
  - 在 `operations.go` 扩展 `Operations` 持有 `systemd *driver.SystemdDriver` 与 `compose *driver.DockerComposeDriver`；更新 `executionSnapshot` 记录 `PurgeVolumes bool`；按四类工作负载完善 `Enqueue`、`deploy`、`execute`、`syncByType`、`Logs`；将 `Refresh` 升级为有界并发（并发度 `cfg.TaskMaxConcurrency`，最小 1）。
  - 在 `internal/systemd/runtime.go` 装配 `driver.NewDockerComposeDriver(exec, nil)` 并传入 `workload.NewOperations(...)`。

- [ ] **步骤 4：运行包测试并提交**
  - 命令：`go test ./internal/workload ./internal/systemd ./internal/api ./cmd/stackpier -count=1`
  - 预期：全部通过。
  - Commit：`git add internal/workload internal/systemd && git commit -m "feat(workload): 接入 docker_compose 与 systemd_timer 编排及四类并发状态同步"`

---

### 任务 5：M4 全链路 HTTP 集成验收测试（`AT-11`–`AT-13`）

**覆盖需求：** `WKL-03`, `WKL-04`, `WKL-05`, `TSK-01`, `TSK-02`, `NFR-01`, `NFR-02`
**关联验收：** `AT-11`, `AT-12`, `AT-13`, `AT-14`, `AR-03`, `SEC-01`, `SEC-03`, `SEC-04`

**文件：**
- 创建：`internal/api/m4_integration_test.go`

- [ ] **步骤 1：编写 `AT-11`（`docker_compose` 全生命周期）集成测试**
  - 通过完整 HTTP 路由 + 真实 SQLite + 内存双驱动远端夹具执行：
    - 创建 `docker_compose` → `deploy`（验证 `-p stackpier-<slug>`、`compose.yaml`、`.env` `0600`、`use_sudo = true` 无 socket 权限切 `sudo -n`、`deployed_revision = 1`、`observed_state = "running"`）→ `PATCH` 更新环境变量与 YAML（验证配置编辑与发布分离 `has_pending_changes = true`）→ `stop`/`start`/`restart` → `GET /logs`（断言 `env_json`、`ssh_secret`、`master_key` 全脱敏 `SEC-01`）→ 默认 `remove`（断言不含 `-v`，`tasks.workload_id` 置空但 `payload_json` 保留可查）→ 第二份 workload 带 `{"purge_volumes": true}` 执行 `remove`（断言含 `-v`）→ 目标机无 Docker Compose 返回任务失败且 `error_code == DOCKER_UNAVAILABLE`。

- [ ] **步骤 2：编写 `AT-12`（`systemd_timer` 全生命周期）集成测试**
  - 验证：
    - 非法 5 段 Cron 创建即返回 `400 VALIDATION_ERROR`；
    - 远端 `systemd-analyze calendar` 拒绝的 `OnCalendar` 部署任务失败返回 `VALIDATION_ERROR`，且 `remote_touched == 0`（允许直接 `DELETE` 草稿，审查重点 #5）；
    - 合法原生 `OnCalendar` 与合法 5 段 Cron（含 `dom`+`dow` 双条件）均部署落地 `stackpier-<slug>.service` + `.timer`，`observed_state = "enabled"`；
    - `stop` → `disabled`、`start` → `enabled`、`trigger` → 触发 `.service` 且维持 `enabled`、`restart` 返回 `400 VALIDATION_ERROR`；
    - `GET /logs` 从 `journalctl -u stackpier-<slug>.service` 返回并脱敏；
    - `remove` 清理 `.timer`、`.service` 与 `<workload_dir>` 并删除负载记录。

- [ ] **步骤 3：编写 `AT-13`（四类工作负载状态同步与离线标识）集成测试**
  - 在同一台在线服务器上部署 `binary`、`systemd_service`、`docker_compose`、`systemd_timer` 四类负载：
    - 远端状态漂移后分别验证单工作负载 `POST /api/v1/workloads/{id}/sync` 与 `runtime.Operations.Refresh` 更新全部四类的 `observed_state` 与 `last_synced_at`；
    - 将服务器置为 `offline`：验证 `GET /api/v1/workloads`、`GET /api/v1/workloads/{id}` 与 `POST /api/v1/workloads/{id}/sync` 全部返回 `observed_state == "server_offline"`，不使用上次同步结果且不触发远端 SSH 命令；
    - 服务器恢复 `online` 并再次 `sync` 后恢复真实远端状态。

- [ ] **步骤 4：运行集成测试并提交**
  - 命令：`go test ./internal/api -run "TestAT11|TestAT12|TestAT13" -v -count=1`
  - 预期：全部通过。
  - Commit：`git add internal/api/m4_integration_test.go && git commit -m "test(api): 补齐 M4 docker_compose、systemd_timer 与四类状态同步端到端验收测试"`

---

### 任务 6：后端全链路回归验证与跨平台编译（`M4` 自动化总验收）

**覆盖需求：** 一期全部 `P0` 需求（`SYS-01`–`SYS-04`, `SRV-01`–`SRV-04`, `MON-01`–`MON-03`, `ART-01`–`ART-02`, `WKL-01`–`WKL-06`, `TSK-01`–`TSK-02`, `NFR-01`–`NFR-03`）
**关联验收：** `AT-01`–`AT-14`, `AR-01`–`AR-05`, `SEC-01`–`SEC-04`

**文件：** 无预期代码修改（若回归暴露缺陷则按 TDD 单独修复并提交）

- [ ] **步骤 1：运行全量测试与静态检查**
  - 命令：
    - `go test ./... -count=1`
    - `go vet ./...`
  - 预期：所有包 `ok`、退出码 `0`。

- [ ] **步骤 2：验证本地与 Linux amd64 零 CGO 交叉编译（`AR-05`）**
  - 命令（将二进制输出到系统临时目录并在验证后清理，避免污染工作区）：
    - `tmp=$(mktemp -d) && go build -o "$tmp/stackpier-local" ./cmd/stackpier && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o "$tmp/stackpier-linux-amd64" ./cmd/stackpier && rm -rf "$tmp"`
    - 检查 `git status --short` 为空（工作区零残留）。
  - 预期：全部退出码 `0`，无编译产物遗留仓库。

- [ ] **步骤 3：逐条核对验收矩阵覆盖度**
  - 对照 `docs/acceptance/acceptance-spec.md §4` 核对 `AT-01`–`AT-14`、`AR-01`–`AR-05`、`SEC-01`–`SEC-04` 的自动化测试映射与运行结果。

---

### 任务 7：真实 Linux 主机实机联调与正式文档终审（`M4` 封板门禁）

**覆盖需求：** `M4` 封板门槛
**关联验收：** [验收与测试规范 §2 & §3.2](../../acceptance/acceptance-spec.md)

**文件：**
- 按需修改：`docs/architecture/architecture-design.md`、`docs/spec/remote-runtime-spec.md`、`docs/spec/api-protocol-spec.md`、`docs/spec/data-model-spec.md`、`docs/acceptance/acceptance-spec.md`
- 封板清理：删除本计划过程稿 `docs/superpowers/plans/2026-12-02-m4-docker-timer-sync.md`

- [ ] **步骤 1：向用户确认真实测试 Linux 主机授权**
  - 明确说明所需测试环境：1 台隔离测试 Linux 主机（含真实 `systemd` + `journalctl` + `systemd-analyze` + Docker Engine + `docker compose` v2），取得连接方式与测试授权后方可操作；不触碰任何生产服务。

- [ ] **步骤 2：执行实机联调并记录证据**
  - 启动隔离测试实例（临时 `config.json` + 临时 `data_dir`），通过真实 HTTP API 跑通：
    1. `POST /servers` + `POST /servers/{id}/probe`（验证 HostKey 首次信任、`/etc/os-release`、`systemd`/`docker_compose`/`sudo` 能力识别）
    2. 后台监控采集 + `GET /metrics/latest` & `GET /metrics`（验证真实 `/proc` 与 `df` 解析）
    3. `binary`、`systemd_service`、`docker_compose`（含默认卸载与 `-v` 卸载）、`systemd_timer`（含原生 `OnCalendar`、5 段 Cron 转换与 `systemd-analyze calendar` 校验、`trigger`、`journalctl`）四类工作负载部署、状态同步、日志与卸载清理
    4. 验证卸载后目标机 `<managed_root>/workloads/<slug>` 与 `stackpier-*` 单元/容器清理干净，且不影响目标机任何既有服务。

- [ ] **步骤 3：终审 `docs/` 正式主题文档并与实现核对一致**
  - 逐篇核对 `docs/product/product-design.md`、`docs/architecture/architecture-design.md`、`docs/spec/*.md`、`docs/acceptance/acceptance-spec.md`、`docs/glossary.md` 与最终代码行为（如 `internal/systemd/` 双驱动装配说明、`docker compose ps -a` / `RenderComposeEnvFile` / `systemd_timer` 细节）。
  - 同步所有长期变动并提交文档终审 commit；`M4` 全部验收完成后删除本过程稿并提交清理 commit。
