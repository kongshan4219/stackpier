# M4 后端实机验收记录

> 版本说明：下文 `AT-11` 显式清卷的观测适用于 `91b05aa` 和 `6b36f71`。`4df4da9` 将合同改为保卷卸载及独立单卷删除。现行 M4 放行证据见[合入前复验](m4-merge-verification.md)。

前两轮验收运行版本 `91b05aa`，目标为一台隔离的 Debian GNU/Linux 13（x86-64）虚拟机，后端使用零 CGO 的 Linux amd64 二进制。目标机使用 systemd 257.13、Docker Engine 26.1.5 和 Docker Compose 2.26.1。测试通过授权 SSH 账号管理专属资源，后端 HTTP 仅监听回环地址，使用独立配置、数据目录和 SQLite 数据库。两轮均使用既有测试镜像。

## 监控与四类工作负载

| 验收范围 | 输入与实际观察 |
| --- | --- |
| 配置、主机指纹与探测 | 缺省生成的 `config.json` 为 `0600`。首次 `probe` 学得的指纹与目标机公钥匹配。同库重启、重新建连后指纹一致。探测识别了 Debian、CPU、内存及三项能力。Linux 进程收到 SIGTERM 后优雅退出，退出码为 0。 |
| 主机监控 | 开启监控前 `metrics/latest` 返回 `null`。开启后，latest 返回含 CPU、内存、磁盘和 uptime 的样本。同一采样时间可用带 `from`、`to` 和 `step` 的 history 请求查回。 |
| `binary` 与 `systemd_service` | 经 HTTP 部署、停止、启动、重启、读日志、同步及卸载。上传成品的 SHA-256 与远端 release 一致。`binary` 的 PATCH 使配置修订和部署修订变为 2/1，第二次部署后为 2/2。两种服务进程均读到期望的环境值。 |
| `AT-11` Docker Compose | 两个项目分别经过部署、停止、启动、重启、日志、同步和卸载。首轮两个项目均使用 `env_file: .env`，第二轮使用 `environment` 插值，两种用法的容器进程环境值均与期望值匹配。默认 `remove` 后项目卷仍存在。显式 `purge_volumes: true` 后对应卷消失。 |
| `AT-12` systemd 定时任务 | 原生 `OnCalendar` 生成一条规则。Cron `17 3 13 * mon` 生成 `*-*-13 03:17:00` 与 `Mon *-*-* 03:17:00`，分别通过目标机 `systemd-analyze calendar`。两个 timer 均实际停用、启用和手动触发。`.service` 的 journal 记录了本次触发，随后同步 `.timer` 仍为 `enabled`。非法日历部署得到 `failed / VALIDATION_ERROR`，原草稿可直接删除。 |
| `AT-13` 状态同步与离线 | 四类负载同时部署后，对测试服务和容器单独制造状态漂移。逐项 HTTP sync 得到三个 `stopped` 和一个 `disabled`。再次制造漂移后只轮询详情，23.4 秒内后台刷新了全部四项状态和同步时间。限制测试后端连接目标 IP 后，回环健康检查仍可用，SSH probe 超时，四类详情与 sync 均返回 `server_offline`。恢复连接后，probe 和同步恢复在线状态。 |
| 权限与清理 | 四类工作负载的 `.env` 均为 `0600`。API 卸载后受管单元和目录消失。确认默认保留卷的项目标签后单独清理该测试卷。测试前后单元清单和 Docker 资源标识一致，容器 0、卷 0、网络 3、镜像 1、staging 目录 0。专属配置、数据库、临时监听和进程均已清理。 |

前两轮共 49 个异步任务，48 个成功，1 个为非法日历的预期失败。

## 卸载保护与成品镜像复验

第三轮使用与修复提交 `6b36f71` 相同的 Go 源码。二进制于提交前构建，通过源码补丁摘要核对版本。目标机运行的二进制 SHA-256 为 `9e4511e5b859e2c42a26a2306e3a12f81365c05251ab57782382ece9381b4e53`。

| 用例 | 实际观察 |
| --- | --- |
| Compose 两种期望状态 | 两个项目都声明已有 `image` 和不存在的 `build.context`。目标机进程参数分别出现 `up -d --remove-orphans --no-build` 与 `up --no-start --remove-orphans --no-build`。前者容器在运行，后者为 `created`、PID 为 0。两者均复用测试前的镜像 ID。默认卸载保留其卷，显式清卷移除其卷。 |
| 仅含 `build` 的项目 | 候选在创建正式目录前返回 `failed / VALIDATION_ERROR`。部署修订为 0，未产生项目 Docker 事件，可通过 `remove` 清理记录。 |
| 四类负载卸载 | 两个 Compose 项目、一个 binary、一个 service 和一个 timer 的受管目录均通过实机挂载表检查。五次卸载均成功，受管目录及相应单元或容器清除。三种 systemd 负载的详情请求均返回 404。遇到挂载或检查异常时保留记录、解除故障后重试成功，由隔离测试覆盖。 |

第三轮 12 个任务中 11 个成功，1 个为仅含 `build` 的预期失败。清理后资源标识与本轮启动前逐项一致，SSH、Docker、containerd 主 PID 相同，临时进程、监听、目录和专属卷均已清理。

## 验收范围

三轮共 61 个异步任务，59 个成功，2 个为预期校验失败。另在 Windows 上通过 `go test ./... -count=1`、`go vet ./...`、Windows amd64 构建及 `CGO_ENABLED=0` 的 Linux amd64 构建。23 项 P0 验收中，`AT-01` 的 Linux 配置权限与退出信号已由实机补齐。

实机覆盖单台主机、上述软件版本以及 timer 的手动触发。非特权 sudo 回退、主机换钥拒绝、多服务器并发和监控保留期使用隔离自动化测试验证。卸载的末次挂载检查与递归删除分别执行，要求两者之间宿主机的挂载关系保持稳定。完整验收标准见[验收与测试规范 §4](acceptance-spec.md#4-验收条目矩阵)。
