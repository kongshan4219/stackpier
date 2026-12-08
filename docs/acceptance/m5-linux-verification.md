# M5 后端实机验收记录

**结论：M5（工作负载部署时数据映射同步、保目标差集卸载与服务器级映射目标独立管理）后端已通过全量本地回归、原生 Linux 全量测试、Linux 竞态检查与隔离 Linux 实机验收，无阻断级缺陷，满足合并与放行要求。**

## 一、实机环境与被测源码

- **目标主机**：隔离的 Debian GNU/Linux 13（trixie，`x86_64`）测试机，内核 `6.12.111+deb13-amd64`
- **基础软件**：`systemd 257 (257.13-1~deb13u1)`、`Docker Engine 26.1.5+dfsg1`、`Docker Compose 2.26.1-4`、`mawk 1.3.4`、`go1.27.4 linux/amd64`、`gcc (Debian 14.2.0-19) 14.2.0`
- **隔离方式**：通过授权 SSH 账号操作独立工作目录与测试 `managed_root`，后端 HTTP 仅监听回环端口（经 SSH 隧道访问），使用独立 `config.json`、数据目录、SQLite 数据库、临时非 `root` sudo 账号与 `run_user` 系统账号，复用宿主机已有 `nginx:1.26.3` 镜像，不触碰宿主机既有服务、单元或容器。
- **被测源码与二进制**：
  - 第一轮全场景实机验收：分支 `feat/m5-workload-data-mappings@3044800`，零 CGO Linux amd64 二进制 `SHA-256 = a80865f58df87aa0c4f371705580d663eb6f70cf763f3d7e88ff5f034e539c88`
  - 原生 Linux 回归及第二轮崩溃恢复实机验收：修复提交 `feat/m5-workload-data-mappings@ff150e3`，零 CGO Linux amd64 二进制 `SHA-256 = a42128f38b800ddbd344258777c6f3b7ed5e52f21bb02d58fe80fda5256fbb8a`

## 二、隔离 Linux 实机验收结果

### 2.1 第一轮全功能与安全边界验收（`3044800`）

共执行 20 个异步任务（15 个预期成功，5 个预期拦截失败）与对应 HTTP/文件系统/Docker/systemd 断言：

| 验收范围 | 对应条款 | 实际观察 |
| --- | --- | --- |
| 启动、默认配置与鉴权 | `AT-01`, `AT-02`, `SEC-01` | 缺省 `config.json` 自动创建且权限 `0600`，生成 64 位 hex `master_key`，启动日志脱敏；`/api/v1/health` 返回 `200`，`/api/v1/auth/verify` 与 `/mapping-targets` 未鉴权返回 `401`、正确 Bearer Token 返回 `200`；`SIGTERM` 优雅停机退出码 `0` |
| 非 `root` + `use_sudo` 同步、权限、`run_user` 与脱敏 | `AT-15`, `SEC-04`, `SEC-05` | ① 循环软链源在 Stage 1（`prepare`）拦截，`mapping_results=[not_started]`、`/tmp/stackpier-stage-*` 残留为 `0`、不建 `<workload_dir>`；② 相对文件软链与绝对目录软链解引用同步成功，实测 `app.toml=640`、`assets=750`、`a.txt=640`、`b.sh=755`、`empty-dir=750` 且属主均为 `run_user:run_user`，`.env=600`，`systemd_service` 在 `run_user` 下处于 `active`；③ 任务输出与后端运行日志均未泄露文件内容、`env` 敏感值与 `master_key`；④ `restart` 不触发重传，远端目标替换为符号链接陷阱在 `prepare` 被拦截且原指向目标完好 |
| 目录镜像与旧文件映射覆盖 | `AT-15`, `AT-16` | 同修订重部署拉取最新本地源内容；目录镜像正确完成新增、覆盖、保留空子目录、删除远端独有文件/子目录、保留兄弟目录；空源目录清空目标子树并保留目标目录自身；移除旧文件映射并改为父目录镜像后，远端多余旧 `app.toml` 被准确清除 |
| 保目标差集卸载与挂载点对照 | `AT-16` | 待删区挂载真实 `tmpfs` 时阻断 `remove` 并保留工作负载记录与目录；卸载待删区挂载、保留受保护映射子树内 `tmpfs` 后差集 `remove` 成功，单元、`.env`、兄弟目录与运行期残留被清理，受保护映射目标、父目录及子树挂载完整保留 |
| 同 `slug` 残留禁用、远端删除与 `/record` 分离 | `AT-15`, `AT-16`, `SEC-05` | 存在映射残留时同服务器重建同 `slug` 返回 `409 namespace_residuals_exist`；错填 `confirm_target_path` 返回 `400`；受保护目录内存在 `tmpfs` 挂载返回 `409 mount_point`；已被目录镜像清除的旧文件目标删除返回 `200 absent`，重复删除返回 `409 mapping_target_not_deletable`；有效目录目标删除返回 `200 deleted`；清理 `/record` 后若远端目录仍非空，首次部署仍被 `namespace_residuals_exist` 拦截，清完残留后顺利部署并卸载 |
| Docker Compose + 外部自管 bind + 目录别名拦截 + 占用复查 | `AT-11`, `AT-15`, `AT-16`, `SEC-05` | 容器内同时读取同步目录 `./data/hello.txt` 与宿主机外部自管 bind 挂载，`/docker-volumes` 仅列出 `appvol` 不含外部 bind 路径；宿主机真实 `mount --bind <workload_dir> <alias>` 作为外部 bind 在 `deploy_workload` 阶段被 `VALIDATION_ERROR` 拦截；保卷保目标差集卸载后 `compose.yaml`/`.env` 清理而映射目录、外部 bind 与 `appvol` 卷保留；卸载该机最后一个 Compose 工作负载后，第三方容器挂载目标目录仍命中 `compose_engine_history` 返回 `409 mapping_target_occupied`；移除外部容器后远端删除成功，并完成独立删卷回归 |
| `binary` / `systemd_timer` 与服务器寿命 | `AT-09`, `AT-12`, `AT-16`, `SEC-05` | `binary` 拦截与 `config_files` 碰撞（`400`），部署运行后差集卸载保留映射文件并清理 `releases`/`current`/`config_files`；`systemd_timer`（5 段 Cron）部署、`trigger` 读到同步文件并在 `/logs` 可见、差集卸载清理单元与 `run.sh` 并保留映射文件；无负载仅剩映射历史的服务器允许 `PATCH managed_root` 与 `DELETE /servers/{id}`，删服务器仅清本地历史不动远端文件 |

### 2.2 原生 Linux 测试中捕获的 Debian `mawk` 缺陷修复（`ff150e3`）

在目标机执行原生 Linux `go test ./... -count=1` 时，`TestCandidateSourceIdentityBeforeOpen/{parent-mount,input-mount,live-mounted}` 在 Debian 默认 `mawk 1.3.4` 下失败。根因是 `internal/workload/driver/compose_candidate.go` 原 `awk` 表达式 `gsub(/ /,"\\\\040",p)` 在 `mawk` 下输出双反斜杠 `\\040` 而非 `\040`，会漏检含空格路径的挂载点。提交 `ff150e3` 将 `compose_candidate.go` 与 `mapping_target_delete.go` 统一改为跨 `mawk`/`gawk`/`busybox awk` 的逐字符八进制单遍解码，并补充 `\040` 与字面量 `\134040` 的回归测试。

### 2.3 第二轮真实进程 `SIGKILL` 崩溃与重启恢复验收（`ff150e3`）

| 场景 | 对应条款 | 实际观察 |
| --- | --- | --- |
| Stage 1（`prepare`）途中 `SIGKILL` 强杀 | `AT-15`, `AR-04` | 部署含 2000 个小文件的源目录期间发送 `kill -9` 并重启同配置后端；任务恢复为 `failed / TASK_INTERRUPTED / sync_failure_stage=prepare`，3 个目标结果均为 `not_started`，清单状态保持 `configured_only`，远端未建 `<workload_dir>` |
| Stage 2（`sync`）逐目标写入途中 `SIGKILL` 强杀 | `AT-15`, `AR-04` | 观测到目标 0 `confirmed`、目标 1 `unknown`、目标 2 `not_started` 瞬间发送 `kill -9` 并重启；任务精确恢复为 `failed / TASK_INTERRUPTED / sync_failure_stage=sync`，`mapping_results=[confirmed, unknown, not_started]`，`deployed_revision=0`，映射目标状态为 `[synced, unknown, configured_only]`；随后重新部署成功全部恢复 `synced`，并完成差集卸载、远端清理与 `SIGTERM` 退出码 `0` 校验 |

### 2.4 宿主机清理与基线一致核验

两轮实机验收结束后均核对宿主机状态：`sshd`、`docker`、`containerd` 主 PID、`/etc/systemd/system/stackpier-*` 单元清单 SHA-256、Docker 容器、卷、网络、镜像与验收前基线逐项一致；临时测试目录、回环监听端口、测试进程、测试账号/用户组与 `/tmp/stackpier-stage-*` 残留均为 `0`。

## 三、全量自动化、竞态与跨平台构建验证（`ff150e3`）

| 环境 | 执行命令 | 结果 |
| --- | --- | --- |
| Linux amd64（Debian 13，`go1.27.4`，`gcc 14.2.0`） | `go vet -mod=vendor ./...` | 通过（退出码 `0`） |
| Linux amd64（Debian 13，`go1.27.4`） | `go test -mod=vendor ./... -count=1` | 全部 14 个有测试包均 `ok` |
| Linux amd64（Debian 13，`go1.27.4`，`gcc 14.2.0`） | `CGO_ENABLED=1 go test -mod=vendor -race ./... -count=1` | 全部 14 个有测试包均 `ok`，零数据竞争 |
| Windows amd64（`go1.26.0`） | `go vet ./...`、`go test ./... -count=1` | 全部 14 个有测试包均 `ok`（注：本机 Windows TSan 存在环境限制 `error code: 87`，竞态检查已由上述 Linux 原生全量 `-race` 覆盖） |
| Windows amd64（`go1.26.0`） | `go build ./cmd/stackpier`、`CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build ./cmd/stackpier` | 均通过（退出码 `0`） |

## 四、验收范围与边界说明

- 上表按包记录测试结果。`ff150e3` 的 Git 树未包含 `vendor/`，记录未说明实机如何准备 `-mod=vendor` 所用依赖，也未列出 `STACKPIER_TEST_COMPOSE` 的设置或可选 Compose 回放用例的逐项运行、跳过情况。
- 本轮 `systemd_timer` 的运行证据来自手动 `trigger` 和 journal 输出。现存 M4、M5 记录均未记载后端停机或断网期间跨过计划触发点的直接观测；该场景的产品约定见[产品设计 WF-04](../product/product-design.md#wf-04本机定时任务部署开关与立即手动触发)。

- 实机覆盖单台 Debian 13 主机与上述 systemd / Docker Engine / Compose 版本；进程崩溃恢复、非特权 sudo、真实 `tmpfs`/`mount --bind` 挂载与四类工作负载同步/差集卸载均已实机闭环。
- 远端删除的现场复查与递归删除并非内核级原子操作，仍要求二者之间宿主机挂载关系保持稳定（见[远端运行时规范](../spec/remote-runtime-spec.md)）。
- 升级自旧库的 `binary` 工作负载在未完成新一次部署前，`workloads.deployed_config_paths_json` 为 `NULL` 时按 fail-closed 策略保守拦截其 `<workload_dir>` 下历史映射目标的远端删除，直至部署刷新或卸载工作负载。完整验收标准见[验收与测试规范 §4](acceptance-spec.md#4-验收条目矩阵)。
