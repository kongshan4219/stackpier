# M4 合入主分支前复验

**结论：`a823e63` 通过 M4 后端验收，可合入 `main`。** 上一轮隔离回归虽然通过，代码审查仍发现匿名卷启停、移除带卷服务、Timer 停止失败后继续清理等问题。本记录验证这些修复，不替代[此前的四类负载联调](m4.1-linux-verification.md)和[绑定 Engine 的卷盘点与目录核验](m4-final-verification.md)。本轮未合并、推送或部署生产实例。

## 本轮 Linux 实测

使用获授权的 x86-64 测试机，systemd 257.13、Docker Engine 26.1.5、Compose 2.26.1。固定 SSH 主机密钥，后端只监听回环地址，使用本轮独立目录和 SQLite；复用已有测试镜像，不拉取镜像。最终资源前缀 `m4q719cd287`。`CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -buildvcs=false ./cmd/stackpier` 从修复提交重建的产物与上传运行文件逐字节相同，SHA-256 为 `ac7ca0543babe468b7c575570615137533e4ca8cf46be28e4e9b73a8969b68fd`。

| 条目 | 现场观测 |
| --- | --- |
| 监控及四类负载 | 监控启用前 latest 为空，启用后有 CPU、内存、磁盘、网络及 uptime 样本。通过公开 HTTP 路由上传成品并核对 SHA-256，部署 binary、systemd_service、systemd_timer 和两个 Compose 项目。五个负载均取得正确在线状态及同步时间，远端 `.env` 权限均为 `0600`。两类常驻 systemd 负载通过停止、启动、重启、日志及卸载；Timer 的 Cron 经部署、停止、启动及手动触发，journal 中出现本轮标记。 |
| `AT-11` 匿名卷 | 服务声明只有目标 `/data` 的匿名卷。停止后重新启动，再重启，三项任务均成功。操作前后完整容器 ID `f01916f4…`、实际卷 `acc44621…` 和挂载目标一致；没有通过换容器或换卷来取得成功。 |
| `AT-11` 多服务更新 | 操作前确认 `retire` 的容器完整 ID 和其 `/data` 的实际卷名。从候选中移除整个 `retire` 服务后，任务 `0f860426-1bd3-4c05-b629-6bf211c78b31` 成功，原容器消失，剩余 `keep` 服务在运行，修订为 `2/2`；Engine 仍可按名检查原卷。 |
| `AT-12` 停用失败 | 仅在本轮自建的活动 Timer 上暂设 `RefuseManualStop=yes`，由 systemd 自己拒绝 `disable --now`。任务 `c66a4899-1fab-45d6-85b2-342a78204399` 如期失败（退出码 4）；通过 API 查到工作负载，现场确认 `.timer`、`.service` 和工作目录均保留。恢复原文件及配置后，重试任务 `d31432df-33f8-4b1d-9d36-afbbde63f705` 成功。该实测是管理器真实拒绝，不冒充缺失诊断；含歧义诊断和真正缺失的分支另有隔离测试。 |
| 保卷、删除和清理 | 五个负载卸载后详情均为 404、各自目录消失。刷新可见原命名卷与匿名卷均为 `unused`。单独删除命名卷返回 `absent/deleted`，立即 GET 与回执一致；相邻匿名卷仍在。清理时仅按原容器采样到的精确名称移除本轮匿名卷。后端收到 SIGTERM 正常退出。 |

最终轮共 **24 个异步任务：23 个成功，1 个为上述预期拒绝**。已按清单清理本轮生成的文件、成品、数据库及专属目录；比较完整的 Docker 对象标识、`stackpier-*` 单元清单与暂存目录，运行前后相同：0 个容器、0 个卷、3 个网络、1 个镜像、245 个既有单元、0 个 staging 目录。未执行 prune。

## 自动化、审查与边界

- Windows amd64、Go 1.26.0，指定独立 Compose v2.39.4 运行 `go test -json ./... -count=1`：14 个有测试的包全部通过，含子测试 **1800 项通过、0 失败**，另有两个包无测试。2 项 Windows 跳过的 POSIX 断言（不可读配置、数据目录及文件权限）已从修复提交交叉编译测试，在上述 Linux 以 `nobody` 实际运行通过；另核对缺省配置权限。
- `internal/server`、`internal/remote/ssh`、`internal/workload`、`internal/workload/driver`、`internal/store`、`internal/task`、`internal/api` 七包 `-race` 通过，参数同[本地记录](m4.1-local-verification.md)。`go vet ./...`、`go mod verify`、Windows amd64 与零 CGO Linux amd64 构建通过。
- 以隔离 SQLite、模拟 Engine 和 SSH 返回验证：只有成功部署事务才发布匿名挂载证据，刷新和 `012 → 013` 升级不补造证据；容器 ID、源、目标、模式不符及应有的命名挂载全部或部分缺失时拒绝变更。独立复核检查了退休后复查、systemd 身份和权限判断、回滚后的状态与同步时间配对。中途全量回归发现单单元 `show` 输出的兼容性回归，已保留旧断言并修正，以上为最终复跑结果。
- SSH 建连失败返回 `502 SSH_CONNECT_FAILED`、同服务器任务忙碌时的冲突原因、事务回滚时序、非 root 的只读 `sudo` 回退均由隔离用例覆盖。本轮 root 实机未人为断开宿主 SSH、制造数据库故障、改变 Docker 命名空间或测试 Swarm。已有 `012` 部署若没有可信的匿名卷快照，升级后不会仅凭历史放行原容器控制；不应为通过测试而降低此保护。
