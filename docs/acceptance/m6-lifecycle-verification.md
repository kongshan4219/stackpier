# M6 第五阶段验证记录

2026-12-13，在 `feat/directory-artifacts` 的第四阶段提交 `794112a` 上继续开发。被测源码为包含本记录的第五阶段提交。测试范围以[验收规范 §4.4](acceptance-spec.md#44-m6-验收标准)为准。

## 本地自动化与构建

| 对应条目 | 复查入口与本轮结果 |
| --- | --- |
| AT-17、AT-21、AT-22 | `cmd/stackpier` 的模板生命周期和路由测试，`internal/store` 的 M6 数据库识别、WAL 重开、结构版本 1 和 2 升级到 3，`internal/artifact` 的路径、归属和草稿引用测试通过。 |
| AT-18、AT-19、AT-20 | `internal/api` 的四类配置与受理测试、`internal/workload` 的中间版本依赖与部署范围测试、`internal/workload/driver` 的驱动测试通过。另见下方浏览器和实机记录。 |
| AT-23、SEC-06 | `internal/server/deletions_test.go` 使用独立 SQLite 和模拟远端。5 个待卸载实例和 1 个草稿中，第 3 项预检查失败时无卸载，第 3 项卸载失去确认时保留 2/5 进度。重试只检查剩余 3 项。用触发器使最终清理事务失败，重试不再卸载。另验活跃任务和变更互斥、重启中断、已销毁声明零远端调用、回执过期和同址隔离。 |
| AR-06、AR-07 | `internal/artifact/cleanup_test.go` 覆盖计划和逐版开始写入失败、清理未完成、标记已写而进度未提交、未知文件、再次清理及原始清单保留。`python -B scripts/test-project-backup.py` 通过，三种模板位置的模拟升级备份和回滚均未覆盖模板或恢复记录。 |
| AR-08 | `TestM6CleanupProtectsReferencesAndRechecksScope` 分别固定任务与恢复依赖，核实范围变化暂缓。`TestConcurrentTemplateOperations`、`TestM6AdmissionPinsVersionAndConfig` 和任务并发测试通过。 |
| AR-05、竞态 | Windows 本地 `go test ./... -count=1`、`go test -race ./... -count=1`、`go vet ./...`、Windows 常规构建和 `CGO_ENABLED=0 GOOS=linux GOARCH=amd64` 交叉构建通过。Go 驱动测试使用 Git Bash 和本机离线 Compose 解析器。 |

## Web 与隔离 SSH

`web/` 下 `npm test` 通过 12 个文件共 54 项，`npm run build` 通过。`test/frontend/lifecycle.test.tsx` 验证完整名称、每次重置销毁声明、清理中断恢复及回执 404 后按服务器 ID 核对。覆盖原记录仍在、同址新记录和列表读取失败。

打包版 Chrome 在临时目录启动全新管理端和回环 SSH。`browser-projects.py`、`browser-binary.py` 和 `browser-compose.py` 通过，覆盖目录上传拒绝、四类工作负载流程及故障恢复。模拟非 root 登录时核对远端命令的 `sudo -n` 前缀。完全卸载成功后丢弃 SSH 应答，重试确认实例已不存在，未再次调用卸载，暂存目录为空。`browser-trust.py` 的主机指纹更换、重新信任和 `--monitor-offline` 后台离线反馈通过。

## 双目标机现场

使用[双目标机脚本](../../web/test/README.md#m6-双目标机验收)，完整复跑标识为 `spm6eb193edc9b`。开发机运行打包版和临时 M6 库。A 为 `192.168.5.211`，B 为 `192.168.5.213`，均为 Linux x86_64、systemd 257、Docker Compose 2.26.1。使用现有测试凭据和受信任的主机密钥。断线只关闭本轮到 B 的 TCP 转发连接。

- A 首次使用 v2，B 首次使用 v4，最新登记 v5。B 失联时清理暂缓，恢复后通过 Chrome 清理仅回收 v1。停止 B 并升级 A 后只新增回收 v2、v3。五份 `version.json` 与初始字节完全一致。完全卸载 A 后，B 仍阻止删除模板。重新部署 A 后从浏览器彻底删除 A，B 的服务仍在运行。同址重新登记分配新 ID。
- 在 B 上分别复制 `test-artifacts/` 的二进制服务、systemd 常驻服务、定时任务、直接引用镜像和目标机构建五个样例。每项均从新日志读取 `smoke-v1` 和 `smoke-v2`，同版部署后写入独立测试数据。保留数据卸载后现场清单消失，运行数据保留。原地部署后清单恢复，运行数据未变。完全卸载后实例目录消失。定时任务额外停用计划并手动触发，确认日志条数增加。混合项目的 `built` 和 `heartbeat` 服务均读到 `smoke-v3`。
- 在 B 保留运行中、保留数据卸载、Compose 和草稿记录。向 Compose 实例目录放入未知文件，预检查失败，已卸载计数为 0，两个运行中的实例保持运行。移除测试文件，从 Chrome 重新预览并确认。删除完成后独立通过 Docker 和文件系统确认卷与外部挂载标记仍在。测试脚本随后单独清理本轮夹具。
- 收尾复核两台机器的本轮目录均不存在，按标识未发现对应单元、容器、网络和镜像标签。A 原有服务仍为 active，8080 首页返回 HTTP 200。

## 证据边界

本轮使用真实 Linux 目标机进行部署和卸载，管理机运行于 Windows。未在真实主机上销毁服务器、强制断电、修改 sudo 授权或替换常驻管理端。原机销毁、数据库提交失败、重启时的中间状态和回执过期由隔离测试构造。安装器备份与回滚使用临时夹具。本记录列出实际执行的场景，不替代[里程碑逐项放行判定](acceptance-spec.md#32-各里程碑最小必过集合)。
