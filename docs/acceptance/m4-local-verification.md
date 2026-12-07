# M4 后端隔离复验记录

**本阶段结论：本地自动化门槛通过，当时尚待实机放行。** 本文保留 `0cbd3e7` 的隔离证据；后续实机发现、修复及最终放行决定见[Linux 实机复验记录](m4-linux-reverification.md)。 验证源码为 `fix/m4@0cbd3e7`，数据库切片 `04898b5`，起点 `e5af11c`。环境：Windows amd64、Go 1.26.0、独立 Compose v2.39.4。使用临时 SQLite、模拟 Engine、回环 SSH、临时目录中的文件操作和不连接 Engine 的 `compose config`；未访问真实 Linux 主机、Docker Engine 或生产数据。实机门槛见[验收规范 §3.2](acceptance-spec.md#32-各里程碑最小必过集合)。

## 已执行的检查

| 检查 | 本次结果 |
| --- | --- |
| 指向独立解析器的 `STACKPIER_TEST_COMPOSE` + `go test -json ./... -count=1` | 14 个有测试的包通过，另 2 个包无测试。按 Go JSON 测试事件计，含子测试 1706 项通过、2 项平台跳过；无失败。`TestOfflineComposeCandidateReplay`、`TestOfflineComposeCandidateDifferential`、`TestOfflineComposeExplicitPWD` 均执行。 |
| `AT-11` 更新和卸载 | `TestM4ComposeRetiredVolume` 在模拟 Engine 上实际完成 v1、v2 动作：镜像在相同目标声明 `VOLUME` 不再继承旧卷。`TestAT11_DockerComposeLifecycle` 走通保卷卸载；旧 `purge_volumes:true` 被拒，不是模拟删除成功。目录占用、未知、挂载别名、未入账的闲置 local bind 卷、one-off 残留和 `AutoRemove` 另有防误删回归。 |
| `AT-11` 独立卷管理 | 真实 HTTP 路由 → 临时 SQLite → 模拟 Engine。两个工作负载共享的卷只入账一次；停止且只读的引用仍阻止删除，卸载最后一个使用者后无需手动刷新也能查到 `unused` 和历史。`TestAT11_DockerVolumeLifecycle`、`TestAT11_DockerVolumeMutationConnection`、`TestAT11_DockerVolumeHTTPRoutes` 验证正常手动删除、执行前新增引用、回执、Engine 替换、external 保护、第三方排除和鉴权。 |
| `AT-12` / `AT-13` | `TestAT12_SystemdTimerLifecycle`、`TestAT13_AllWorkloadTypesSyncAndOffline`、`TestAT13ComposeRollbackObservation` 通过。恢复旧模型后才回查，恢复或回查未确认时不按候选模型报告运行，也不推进同步时间。 |
| 竞态 | `go test -race -p 1 -ldflags='-linkmode=external -extldflags=-Wl,--disable-dynamicbase,--disable-high-entropy-va' ./internal/server ./internal/remote/ssh ./internal/workload ./internal/workload/driver ./internal/store ./internal/task ./internal/api -count=1` 全部通过。离线 CLI 回放计入普通全量，不计入竞态轮。 |
| 依赖、静态检查与构建 | `go mod verify`、`go vet ./...`、`git diff --check` 通过；Windows amd64 产物为 PE32+，`CGO_ENABLED=0 GOOS=linux GOARCH=amd64` 产物为静态链接的 ELF x86-64，两者均写到临时目录。 |

独立审查后补充了旧任务标签不能给陌生容器 ID 重新登记、只退休上次登记的完整 ID、同连接核对 Engine 后只发一次非强制 DELETE、服务器改址与回执互斥、失败更新或卸载后复查及超时写 `unknown`、控制前核验文件资源别名、失败发布后的模型与观测一致性等回归。`011` 未改写，`012` 没有从历史声明补造已挂载的卷。

## 未验证与放行条件

- Windows 未执行 `TestLoadOrCreate_RejectsPathAndDirectoryErrors/unreadable_config_file_permission_error` 与 `TestOpen_TightensDirectoryAndFilePermissions` 的 POSIX 权限断言。Linux 交叉编译不替代 Linux 运行。
- 本版未在真实 `systemd`、Compose 或 Engine 上执行部署、卸载、删卷。须另行授权一台隔离 Linux 测试主机、专属目录、工作负载和可丢弃卷；按正式门槛复验监控和四类工作负载，重点留存 v2 实际挂载、卸载后卷仍在、外部占用阻止删除、释放后精确删除及对照资源未变的前后证据。不得用[历史实机记录](m4-linux-verification.md)替代。
- 当前手动删除要求 Engine 支持本地 API v1.41；不支持即拒绝，不回退到可能匹配集群卷前缀的版本。发布或恢复回执不明时需要人工核查，不能把任务失败等同于现场自动回滚；详见[远端运行时 §3.3](../spec/remote-runtime-spec.md#33-docker_composedocker-compose-项目)。
