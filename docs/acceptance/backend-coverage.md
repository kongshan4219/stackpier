# 默认 Go 构建：覆盖率与工作流证据

本记录比较 `e32e5f2` 和本轮补测，不是新的发布门槛。复跑入口见[测试指南 · 后端测试](../testing.md#后端测试)。依赖已缓存时可设置 `GOPROXY=off` 离线运行；`STACKPIER_TEST_COMPOSE` 指向本地独立 Compose v2 可执行文件的绝对路径，不需要 Docker daemon。

## 测量口径

两轮均为 Go 1.26.0、`windows/amd64`、`CGO_ENABLED=1`、`GOFLAGS` 为空、无构建标签，使用 Git Bash 的 `sh`、离线 Compose v2.39.4。以下是覆盖率入口执行的等价 Bash 命令；在没有该脚本的基准提交也可原样运行（两轮分别指定输出目录）：

```bash
out=bin/coverage-before  # 补测后改用 bin/coverage-final
mkdir -p "$out"
tested=$(go list -f '{{if or .TestGoFiles .XTestGoFiles}}{{.ImportPath}}{{end}}' ./...)
go test -json -count=1 -coverpkg=./... -coverprofile="$out/coverage.out" $tested > "$out/events.jsonl"
go tool cover -func="$out/coverage.out"
go tool cover -html="$out/coverage.out" -o "$out/coverage.html"
```

覆盖率脚本用 `go list ./...` 核对包清单。为兼容部分 Windows 工具链对无测试包报告 `go: no such tool "covdata"` 的情况，仅运行有测试的包，通过 `-coverpkg=./...` 对全项目插桩。`coverage.out` 保存语句块，`coverage.html` 可逐文件查看，`events.jsonl` 保存跳过原因与失败输出。

按源码块取各测试二进制命中的并集，以块内语句数加权，不平均各包或各测试二进制的百分比。`go list` 和 profile 均有 **17 包**：`cmd/stackpier` 及 `internal/` 下的 `api`、`apperr`、`artifact`、`auth`、`clock`、`config`、`monitor`、`remote`、`remote/ssh`、`server`、`store`、`systemd`、`task`、`webui`、`workload`、`workload/driver`。其中 `internal/apperr`、`internal/remote` 和 `internal/webui` 没有独立测试，仍分别计入 8、26 和 1 条语句。`webui` 此处为默认 API-only 分支，不是嵌入前端的发布构建。

两份 profile 的 8,702 个源码块及其语句权重完全相同；`go tool cover -func` 的全局百分比与汇总一致。

| 范围 | 基准覆盖 / 总数 | 补测后覆盖 / 总数 | 未覆盖：前 → 后 | 净减少 |
| --- | ---: | ---: | ---: | ---: |
| 全项目 | 10,269 / 12,047（85.2%） | 10,303 / 12,047（85.5%） | 1,778 → 1,744 | 34 |
| `internal/workload` | 2,390 / 2,879（83.0%） | 2,410 / 2,879（83.7%） | 489 → 469 | 20 |
| `internal/workload/driver` | 3,677 / 4,215（87.2%） | 3,693 / 4,215（87.6%） | 538 → 522 | 16 |

本轮基准的 `workload` 未覆盖数为 489，不沿用参考值 488。两重点包新增命中共 36 条；`internal/server/operation.go` 中令牌与取消同时就绪时的 2 条语句仅在基准轮命中，故全局**净**增加 34 条。该处没有代码改动，不把调度差异计作新增测试收益。

## WF-01 至 WF-04：后端可观察证据

对应[产品场景](../product/product-design.md#3-核心闭环与端到端使用场景)及[验收矩阵](acceptance-spec.md#4-验收条目矩阵)。除明确列为历史实机的记录外，下表均为临时 SQLite、进程内 SSH 或模拟远端上的自动化断言。

| 工作流 | 已有证据 | 本轮新增或加强的断言 |
| --- | --- | --- |
| WF-01 服务器接入（AT-03 至 AT-05） | [servers_test.go](../../internal/api/servers_test.go) `TestServerRoutes_FullLifecycleAndSecurityInvariants`；[service_test.go](../../internal/server/service_test.go) `TestService_Probe_FullAndPartialCapabilities`。回环真 SSH 的 `TestServerRoutes_RealSSHServerHostKeyLifecycle` 已验证首次信任、再次探测和换钥后的 `409 SSH_HOSTKEY_MISMATCH`。 | 加强同一回环测试：拒绝重信后旧指纹仍有效、换钥仍被拒；重信前再换一次钥，确认后从 SQLite 独立读到的是**此刻**的指纹，而非上次报错中的指纹。随后探测恢复 `online`。 |
| WF-02 采集、历史与清理（AT-06、AT-07） | [metrics_test.go](../../internal/api/metrics_test.go) `TestMetricsRoutes_AuthNotFoundEmptyLatestAndHistoryQuery`、`TestMetricsRoutes_RealSSHServerEndToEndLifecycle`：空快照、经 SSH 采集的 CPU/网络与磁盘结果、时间区间及降采样。[service_test.go](../../internal/monitor/service_test.go) `TestService_Run_ConcurrentIsolationBackoffAndCleanup`、`TestService_PurgeExpiredBoundaryAndLongIntervalBackoffCap`：调度清理，保留恰满 7 天的样本、删除再老 1 秒的样本。 | [wf_server_monitor_test.go](../../internal/api/wf_server_monitor_test.go) `TestMetricsRoutes_ScheduledRecoveryWhilePeerKeepsSampling`：只由后台调度写样本。受控时钟下，连续失败使 A 离线并记录错误；退避未到不重试。A 的重试阻塞期间 B 仍有新快照；恢复后 A 在线、错误清空、按原间隔继续采集，历史中没有失败或他机样本。 |
| WF-03 常驻负载（AT-08 至 AT-11、AT-14） | [systemd_integration_test.go](../../internal/api/systemd_integration_test.go) `TestSystemdHTTP`：成品上传、排队部署快照、服务启停和重启后的观测状态、日志脱敏、失败原因、卸载后保留任务；[m4_integration_test.go](../../internal/api/m4_integration_test.go) `TestAT11_DockerComposeLifecycle`、`TestMountedWorkloadRemoveRetry` 覆盖 Compose 生命周期、卸载被占用后重试。 | [workload_task_retry_test.go](../../internal/api/workload_task_retry_test.go) `TestBinaryPartialRedeployProtectsAttemptedConfigPathsUntilRetry`：第二个配置文件安装失败、远端写成但 SQLite 提交失败两种情况下均保留旧修订和新旧路径保护，成功重试才推进修订。`TestSystemdControlFailureAndRetryWithPendingRevision` 区分动作被拒与已生效但状态查询失败；控制动作不部署待发布版本。 |
| WF-04 定时任务（AT-12、AT-14） | [m4_integration_test.go](../../internal/api/m4_integration_test.go) `TestAT12_SystemdTimerLifecycle` 核对日历校验、两单元内容、启停、手动触发、日志及卸载；[operations_m4_test.go](../../internal/workload/operations_m4_test.go) `TestOperationsM4_SystemdTimerLifecycleAndTriggerState` 核对任务和定时器状态。 | [workload_task_retry_test.go](../../internal/api/workload_task_retry_test.go) 的控制动作测试同时覆盖 Timer：停用时触发失败保留输出原因，显式重试只启动配对 `.service` 一次，不启用 `.timer`。`TestTimerRemoveRetryAfterUnitDeletion`：单元已删但 reload 失败时保留工作文件和记录；重试后只清理本目标，同前缀邻居仍启用，失败任务历史仍可查。 |

## 重部署与部分清理

- [docker_volumes_acceptance_test.go](../../internal/api/docker_volumes_acceptance_test.go) `TestAT11_RedeployRetiresContainerOnlyAfterMountDriftIsResolved` 通过真实任务读取上次发布到 SQLite 的绑定。实际挂载与绑定的读写模式不符时任务失败，旧版仍运行；恢复匹配后重试只退休原容器 ID，挂载已分离但卷仍在。`TestAT11_OfflineServerRetainsIdleVolume` 核对服务器已标离线时即使缓存为 `unused` 也不访问 Engine，刷新和删除都返回 `409 / server_offline`，最近完整观测保留，恢复后可重新盘点。
- [compose_redeploy_retry_test.go](../../internal/workload/driver/compose_redeploy_retry_test.go) `TestComposeStoppedRedeployRetriesFromActualContainers` 分别中断旧容器停止、删除、新容器创建和停止；失败不提交新控制文件或绑定。重试按剩余容器收尾，最终为停止状态且保留退休卷。
- [systemd_remove_retry_test.go](../../internal/workload/driver/systemd_remove_retry_test.go) `TestSystemdRemoveRetriesAfterPartialCleanup` 核对卸载单元后目录清单不完整、差集删除只完成一部分两种结果；重试重新盘点，只删剩余允许路径，不退回整目录删除。[systemd_timer_test.go](../../internal/workload/driver/systemd_timer_test.go) `TestDeploySystemdTimer_ScriptContentHandling` 增加 reload 后单元身份不符、状态查询失败、旧脚本删除失败的断言。

## 证据边界

- Windows 两轮均跳过 `TestLoadOrCreate_RejectsPathAndDirectoryErrors/unreadable_config_file_permission_error`（POSIX `chmod 0000`）与 `TestOpen_TightensDirectoryAndFilePermissions`（POSIX `0700/0600`）。离线 Compose 解析器用例未跳过。Windows 定向 `go test -race` 在运行测试前因 `ThreadSanitizer failed to allocate`（error code 87）退出，不能作为无竞态证据。
- 仍值得补测的未执行分支：`operations_mappings.go` 中恢复时执行快照缺失/损坏或写回失败；`driver/data_mappings.go` 中写入目标的 `unknown` / `confirmed` 回执无法持久化；`driver/systemd.go` 中安装成品、切换 `current` 或写 `.env` 失败。这些与已经覆盖的配置文件安装失败不是同一故障点。Go 语句命中也不等于远端 shell 脚本每个分支均已执行。
- 本轮未连接真实目标机。历史 Linux 的服务启停、Timer 手动触发与 journal、真实拒绝停用及重试见 [M4 合入前复验](m4-merge-verification.md)；[M5 实机记录](m5-linux-verification.md)明确区分了手动触发和按计划执行。**控制端断网或停机期间跨过计划触发点，目标机仍自行执行：没有直接实机观测，本轮未验证。** Linux amd64 交叉构建也不证明该性质。
