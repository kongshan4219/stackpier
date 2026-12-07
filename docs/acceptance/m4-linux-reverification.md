# M4 Linux 实机复验记录

**结论：M4 后端通过验收。** 在获授权的一台隔离 Linux VM 上，修复版完成了监控、四类工作负载和独立卷管理的实机复验。结合[本地隔离回归](m4-local-verification.md)、本次最终回归和独立审查，满足[验收规范 §3.2](acceptance-spec.md#32-各里程碑最小必过集合)。本次复验结束时，修复仍在本地 `fix/m4` 分支。

## 验证对象与环境

| 项目 | 实测值 |
| --- | --- |
| 源码与产物 | `fix/m4@6ef1db0`；在提交前从相同的生产源码构建，`CGO_ENABLED=0 GOOS=linux GOARCH=amd64`，本地及上传后二进制 SHA-256 均为 `0e8ede0c4195b47e8c0435f3635609ed265ada737e04d56496825270460cb5a4`。 |
| 环境 | Linux x86-64，systemd 257.13，Docker Engine 26.1.5（最高 API 1.45）、Compose 2.26.1。使用回环 HTTP、独立 SQLite 和测试前已存在的镜像，未访问镜像仓库。首次连接后固定核对 SSH 指纹；离线测试仅切断验收实例的回环 SSH 转发。 |
| 资源范围 | 每轮独立的受管目录、后端目录和名称前缀。最终轮 `m4v8b70c1`；附加的镜像 `VOLUME`、只读使用者及邻卷均是本轮专属可丢弃对照，不使用真实第三方资产。 |

## 关键现场证据

| 范围 | 输入与观测 |
| --- | --- |
| 主机监控 | 初次查询 `metrics/latest` 为 `null`；启用监控后取到 CPU、内存、磁盘、网络和 uptime 样本，history 可查。SSH 探测识别 systemd 与 Docker Compose。 |
| `binary` / `systemd_service` | 上传专属可执行成品，校验远端 release SHA-256、`current` 链接和 `.env` 权限。两类负载均经 HTTP 部署、PATCH、再部署、停止、启动、重启、同步、读实际 journal、卸载。修订依次为 `1/1 → 2/1 → 2/2`，重启后 systemd `InvocationID` 改变，卸载后详情为 404、目录和单元文件不存在。 |
| `AT-12` 定时任务 | v1 部署原生 `OnCalendar`；v2 的 `17 3 13 * mon` 渲染为 `*-*-13 03:17:00` 和 `Mon *-*-* 03:17:00`，由现场 `systemd-analyze calendar` 校验。验证 `.timer` 禁用/启用、手动触发 `.service`、journal 标记与卸载。 |
| `AT-13` 状态与离线 | 四类负载同时存在时，单独停止专属容器/服务及禁用 timer，手动 sync 观察到实际漂移。反向恢复时只轮询 GET，44.6 秒内后台更新了四项状态和同步时间。切断专属 SSH 转发后 HTTP 保持健康、四类详情和 sync 均为 `server_offline`；恢复转发后探测和同步重新在线。未改变主机防火墙。 |
| `AT-11` 更新与旧挂载 | v1 容器 `eff56a6baa16` 实际挂载自定义 archive、data 和只读 external。v2 部署任务 `a922a18f-8af3-450d-96e1-f83249fb5a57` 成功：新容器 `0252ae34fbc9` 的 `/archive` 改为镜像声明产生的匿名卷 `decf802566a9…`，没有继承旧 archive；旧卷仍在且变为 `unused`。两版均核对实际挂载、正式文件和 PID 1 的环境，分别覆盖 `env_file` 和插值。另走通停止、启动、重启、日志和 sync。 |
| 失败更新 | v3 候选引用未声明卷，任务 `84dbd75b-a1a1-476f-a639-22f8ec758fea` 按预期 `failed / VALIDATION_ERROR`。修订保持 `3/2`；v2 两个正式文件逐字节不变，原容器和挂载仍在，任务有进度且不含测试环境值。 |
| 保卷卸载 | `purge_volumes:true` 在入队前返回 400，任务 ID 集合未变。普通卸载任务 `aa048dd4-3c2b-472d-869a-469ec946a69f` 成功：工作负载和目录消失，命名、external 与匿名卷保留；直接 GET 即可查看两版的历史挂载。external 删除请求被拒。 |
| 独立手动删除 | 列表已显示退休卷空闲后，新加一个已停止且只读挂载它的对照容器。管理员 DELETE 返回 `409`，记录 `in_use`；没有导入外部容器或其独有卷。释放该引用后重新请求，返回 `200`、`absent/deleted`。现场核对只删除了选中卷；邻卷、external、当前数据卷、匿名卷、镜像和对照容器未变，后续 GET/刷新保留回执。 |

最终轮 SQLite 有 **26 个异步任务：25 个成功，1 个预期的 v3 候选失败**。手动删卷是同步接口，不计入任务数；结果表有两条 `in_use`（停止的项目容器、外部只读容器各一次）和一条 `deleted`。

## 发现、修复与回归

前一轮 `m4ve9115d` 使用旧后端（SHA-256 `c01bd1be4fc5cac714b7895584f6a92b648e277ad856c11f573f850306ce46e7`）。起初工具审批未允许启动；获得本次执行许可后，实机首次全链路运行到普通卸载时失败：由于不能核实目录引用，工作负载记录和目录被保留。没有将这条安全拒绝记作通过。

最小复现确认：在运行着 Docker 容器的主机，`/proc/self/mountinfo` 的 `nsfs` 行具有 `net:[4026532695]` 形态的 root，并非绝对路径。原逻辑因此拒绝整份挂载表。`6ef1db0` 仅对 `nsfs` 上符合该格式的 root 保留其文件系统内身份进行比较，不忽略该挂载；异常输入、真实目录引用、祖先/后代和 bind 别名仍受保护。先复现回归失败，再用真实 awk 投影验证成功及拒绝对照，在新资源上重跑全链路，并对修复做了独立审查。

- Windows 上使用独立 Compose 2.39.4 进行离线解析，`go test ./... -count=1` 全包通过；含子测试 1710 项通过，2 项 POSIX 权限断言按平台跳过。后两项在该 VM 以 `nobody` 运行 Linux 测试二进制，均实际输出 `PASS`：不可读配置和数据路径 `0700/0600` 权限。
- `internal/server`、`internal/remote/ssh`、`internal/workload`、`internal/workload/driver`、`internal/store`、`internal/task`、`internal/api` 七包使用[本地记录](m4-local-verification.md)中的 Windows `-race` 参数全部通过。`go vet ./...`、`go mod verify`、Windows amd64 和零 CGO Linux amd64 构建通过。

## 清理与验证边界

两轮结束均比对了 Docker 容器、卷、网络、镜像的标识、已有 `stackpier-*` 单元清单和暂存目录，差异为空：0 个容器、0 个卷、3 个网络、1 个既有镜像、245 个既有单元文件、0 个 staging 目录。验收后端收到 SIGTERM，退出码 0。SSH、Docker 和 containerd 的主 PID 与运行前相同。

确认专属后端不在运行、回环端口无监听、目录无挂载，按已知文件清单清除了两轮的 `/var/tmp/sp-verify-…` 和 `/opt/m4v…` 目录，包括第一轮因安全拒绝保留的两个控制文件，以及本轮配置、数据库和上传的测试二进制。未使用 Docker prune，未清理既有单元或镜像。

实机结论限于上述单机版本及本轮场景。Engine 更换、SSH 回执丢失、数据库终态写入故障和更多目录别名的故障注入由隔离测试覆盖，并非在 VM 上人为破坏主机或模拟所有故障。历史版本的实机结果另见[原 M4 记录](m4-linux-verification.md)。
