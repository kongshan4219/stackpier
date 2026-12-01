# StackPier 后端 `M2`（7×24 监控采集与历史查询）实现计划

> **过程稿声明**：本文件为 `M2` 里程碑单次实现计划过程稿，权威需求、架构与协议口径以 `docs/` 正式主题文档为准；`M2` 代码验收通过并完成同步后应按 [docs/documentation.md](../../documentation.md) 清理删除。
>
> **面向 AI 代理的工作者：** 必需子技能：使用 `subagent-driven-development`（推荐）或 `executing-plans` 逐任务实现此计划。步骤使用复选框（`- [ ]`）语法来跟踪进度。**前置门禁：`M0` 与 `M1` 全量测试已绿灯，且所有 `M2` 正式合同待评审事项已清零。**

**目标：** 在 `M1` 服务器管理基座之上交付 `M2` 垂直切片——实现纯 Go SSH 长连接复用与空闲回收、Linux `/proc`+`df` 轻量化主机资源探针与解析、`003_metric_samples.sql` 增量迁移与时间序列仓储、支持降采样与上海时区的历史查询、7×24 后台定时采集调度（单次 10 秒硬超时、连续失败 3 次置 `offline` 并退避重试、每小时清理超期 7 天样本），以及 `/api/v1/servers/{id}/metrics/latest` 与 `/api/v1/servers/{id}/metrics` 完整 HTTP API 与优雅启停集成验收。

**架构：** 传输层 `internal/remote/ssh.Client` 升级为带连接配置指纹校验与空闲回收的长连接复用池，不改变 `remote.Executor` 接口签名；新建业务包 `internal/monitor` 承担探针脚本生成/指标解析、SQLite 时间序列仓储、降采样查询与后台采集/清理调度，通过窄接口复用 `server.Repository` 的端点安全状态写入，严格维持单向依赖（不反向导入 `internal/api`）；最后在 `internal/api/metrics.go` 挂载路由并在 `cmd/stackpier/main.go` 按「HTTP → 监控调度 → SSH 连接池 → SQLite」顺序完成生命周期装配。

**技术栈：** Go 1.23+、`modernc.org/sqlite`、`golang.org/x/crypto/ssh`、标准库 `net/http` / `database/sql` / `log/slog` / `sync` / `time`。

**权威规格（实现者必须对照阅读）：**
- 术语表：[docs/glossary.md](../../glossary.md)
- 产品设计：[docs/product/product-design.md](../../product/product-design.md)（`WF-02`, §4.3, `MON-01`–`MON-03`, `NFR-02`, `NFR-03`）
- 系统架构：[docs/architecture/architecture-design.md](../../architecture/architecture-design.md)（§2, §3, §4.1–§4.2, §6, §8, `D01`, `D05`, `D07`）
- API 规范：[docs/spec/api-protocol-spec.md](../../spec/api-protocol-spec.md)（§1, §3, §4.3）
- 数据模型规范：[docs/spec/data-model-spec.md](../../spec/data-model-spec.md)（§1.1, §2, §3.3, §4.1）
- 远端运行时规范：[docs/spec/remote-runtime-spec.md](../../spec/remote-runtime-spec.md)（§4）
- 验收与测试规范：[docs/acceptance/acceptance-spec.md](../../acceptance/acceptance-spec.md)（`M2` 门槛：`M1` 回归 + `AT-06`, `AT-07`）

## 全局约束

- **零外部代理与零 CGO**：严禁调用宿主机 `ssh`/`rsync` 命令行或引入 CGO；目标机不得安装任何 Agent，监控完全经由纯 Go SSH 连接池执行原生 `/proc` 与 `df` 命令。
- **SSH 首次信任与复用安全**：后台监控首次连接（`host_key_fingerprint == ""`）必须同样触发 `OnHostKeyLearned` 写库回调，回调失败立即中止建连且不得执行远端命令；后续连接强制严格校验指纹并安全复用长连接；凭据、端点或期望指纹变化时必须立即驱逐旧连接并重新拨号。
- **时间统一上海时区**：所有落库与响应中的 `collected_at` 统一经由 `internal/clock` 输出 `Asia/Shanghai`（`+08:00`）RFC 3339 字符串；历史查询 `from`/`to` 按 RFC 3339 解析并归一化至 `+08:00` 后执行区间过滤。
- **状态所有权与单向依赖**：`internal/monitor` 不直接写 `servers` 表 SQL，统一通过 `server.Repository` 提供的端点安全方法更新 `online`/`offline`/`last_seen_at`/`last_error`/`host_key_fingerprint`；`internal/monitor` 不反向导入 `internal/api`。
- **凭据严禁入日志与错误摘要**：`master_key`、`ssh_secret`、`ssh_passphrase` 绝不得出现在运行日志、`servers.last_error` 或 HTTP 错误详情中。
- **测试完全隔离**：`go test ./... -count=1` 必须零配置离线通过，使用临时 SQLite 与进程内真 Go SSH Server / Mock `Executor`，不触碰仓库 `config.json` 或真实外部主机。
- **提交规范**：每个任务完成后在当前分支创建本地中文 Conventional Commit（无署名行，不自动 push）。

## 审查重点（Review Focus）

1. **单次请求超时上下文取消误杀连接池共享 TCP 连接**：在 `M1` 短连接实现中，`watchContextClose(ctx, conn)` 随单次 `ctx` 关闭底层 `net.Conn`。改为连接池后，拨号完成并入池前必须解除拨号阶段的 context watcher；命令执行阶段只对当前 `session` 执行关闭，仅当对端无响应导致 `session.Run` 无法在短宽限内返回时才驱逐并关闭疑似僵死的底层连接。（钉入任务 1）
2. **服务器配置变更（改 `host`/`port`/凭据/指纹）后误复用旧连接或跨主机计算错误差值**：连接池键必须包含完整端点、`username`、`auth_type`、凭据哈希与已验证指纹；同时监控内存快照（`prevCPU` / `prevNet` / 连续失败计数）必须绑定 `(host, port)`，端点变化时自动清空旧快照，防止拿旧主机累计字节数与新主机相减。（钉入任务 1、任务 4）
3. **单机网络黑洞或慢响应阻塞其他服务器调度或导致 goroutine 泄漏**：单台服务器同时最多允许 1 个在途采集、硬超时 10 秒（`probe_timeout_sec`），超时后必须准时返回并释放槽位，不得阻塞同一批次其他健康服务器的并发采集。（钉入任务 1、任务 4）
4. **查询参数边界与特殊文件系统/含空格挂载点**：历史查询需正确拒绝 `from > to`、非法时间戳、非正或非整秒 `step`（返回 `400 VALIDATION_ERROR`），正确归一化不同 RFC 3339 时区偏移（如 `Z`、`+00:00`、`+08:00`）；`df -B1 -P -T` 解析需兼容挂载点路径含空格并完整过滤 `tmpfs`、`devtmpfs`、`overlay`、`squashfs`、`proc`、`sysfs`、`cgroup*`、`ramfs`。（钉入任务 2、任务 3、任务 5）
5. **优雅退出竞态与误标离线**：进程收到退出信号时必须按 `HTTP Shutdown` → `取消并等待后台监控退出` → `关闭 SSH 连接池` → `关闭 SQLite` 顺序收尾，禁止向已关闭 SQLite 写入；父 `ctx` 取消导致的中断绝不得计入失败次数或将在线服务器误标为 `offline`。（钉入任务 4、任务 5）

---

## 文件结构总览

| 操作 | 文件路径 | 职责 |
| --- | --- | --- |
| 修改 | `internal/remote/ssh/client.go` | 为纯 Go SSH 客户端增加按目标键复用的长连接池、失效自动重连、空闲回收、`Invalidate` 与 `Close` |
| 修改 | `internal/remote/ssh/client_test.go` | 使用进程内真 Go SSH Server 验证连接复用、配置/指纹变更驱逐、断连重连、空闲回收与并发安全 |
| 创建 | `internal/monitor/model.go` | 定义 `DiskMount`、`MetricSample`、`CPUSnapshot`、`NetSnapshot`、`RawProbeSnapshot` 模型 |
| 创建 | `internal/monitor/probe.go` | 构造原生 Linux `/proc`+`df` 单次非交互采样脚本、输出解析与 CPU/网络差值计算 |
| 创建 | `internal/monitor/probe_test.go` | 验证多挂载点与虚拟文件系统过滤、无 `MemAvailable` 回退、首次双采样/差值 CPU 与网络回绕置 0 |
| 创建 | `internal/store/migrations/003_metric_samples.sql` | 创建 `metric_samples` 表（外键级联删除）与 `idx_metric_samples_server_time` 索引 |
| 修改 | `internal/store/sqlite_test.go` | 补充验证 `003_metric_samples.sql` 迁移、索引创建与删除 `servers` 时级联清理样本 |
| 创建 | `internal/monitor/repository.go` | 实现 `metric_samples` 插入、最新单条查询、区间升序查询与按截止时间批量清理 |
| 创建 | `internal/monitor/query.go` | 实现 `from`/`to`/`step` 参数解析校验（上海时区）与确定性时间桶降采样 |
| 创建 | `internal/monitor/repository_test.go` | 隔离临时 SQLite 验证样本读写、级联删除、上海时区区间边界、降采样与 7 天清理 |
| 修改 | `internal/server/repository.go` | 新增 `MarkOnlineForEndpoint`，供监控采集成功时只更新在线状态与 `last_seen_at` 而不覆盖探测元信息 |
| 创建 | `internal/monitor/service.go` | 实现监控查询服务（含 404 检查）、单机采集逻辑、首次信任回调、连续失败 3 次置离线与脱敏 `last_error` |
| 创建 | `internal/monitor/scheduler.go` | 实现 7×24 后台并发调度循环、退避重试、每小时超期样本清理与优雅退出等待 |
| 创建 | `internal/monitor/service_test.go` | 验证 `AT-06`/`AT-07` 核心流转：首次与二次采集、离线阈值与恢复、故障隔离、端点变更重置、取消不误标离线、7 天清理 |
| 创建 | `internal/api/metrics.go` | 注册 `GET /api/v1/servers/{id}/metrics/latest` 与 `GET /api/v1/servers/{id}/metrics` |
| 创建 | `internal/api/metrics_test.go` | 端到端 HTTP 集成测试（鉴权、404、空样本 `null`、区间/降采样、参数错误、真 SSH Server 联调与日志脱敏） |
| 修改 | `internal/server/service.go` | 在 `Patch`（端点/凭据变更）、`Delete`、`TrustHostKey` 成功后可选通知连接池失效对应 `serverID` 连接 |
| 修改 | `cmd/stackpier/main.go` | 装配 `monitor.Repository` / `monitor.Service`、挂载指标路由、启动后台调度并按序优雅关闭 |
| 修改 | `cmd/stackpier/main_test.go` | 补充端到端验证指标端点挂载与带后台监控调度的优雅关闭 |

---

### 任务 1：纯 Go SSH 长连接复用池与空闲回收

- **覆盖需求 ID**：`MON-01`, `NFR-02`, `NFR-03`（架构 §4.1, §3, `D01`, `D07`）
- **覆盖验收 ID**：`AT-06`（长连接复用基础）、`AR-02`（首次信任回调失败中止回归）、`SEC-01`（无凭据泄露）
- **文件**：
  - 修改：`internal/remote/ssh/client.go`
  - 修改：`internal/remote/ssh/client_test.go`

- [ ] **步骤 1：在 `internal/remote/ssh/client_test.go` 编写连接池行为的失败测试**

  基于已有的进程内真 Go SSH Server 夹具（为测试 server 增加原子 `AcceptCount() int64` 与按需踢断连接方法 `CloseAllConns()`），新增测试覆盖：
  - `TestClient_ReusesPooledConnectionAcrossExecs`：首次空指纹 `Exec` 触发 `OnHostKeyLearned` 落库后，用带该指纹的 `Target` 连续调用 2 次短 `context.WithTimeout`（调用结束后立即 `cancel()`）执行 `Exec`，断言全部成功且真 SSH Server 底层 TCP `AcceptCount() == 1`（同时验证前一次 `cancel()` 未误杀共享连接）；
  - `TestClient_EvictsPoolOnConfigOrFingerprintChange`：复用连接建立后，分别更改密码（触发认证失败 `AuthError`）或更改期望指纹（触发 `HostKeyMismatchError`）或更改服务端 HostKey，断言自动驱逐旧连接并重新拨号（`AcceptCount()` 递增），绝不误复用旧连接；
  - `TestClient_ReconnectsWhenRemoteClosesPooledConn`：首次 `Exec` 入池后，服务端调用 `CloseAllConns()` 强制断开连接，再次 `Exec` 自动驱逐死连接并重连成功（`AcceptCount() == 2`）；
  - `TestClient_ReapsIdleConnections`：使用 `NewClientWithOptions(ClientOptions{IdleTTL: 60 * time.Millisecond, ReapInterval: 20 * time.Millisecond})` 建连入池，等待超过 `IdleTTL + 2*ReapInterval` 后再次 `Exec`，断言发生重拨（`AcceptCount() == 2`）；调用 `Invalidate(serverID)` 与 `Close()` 后连接正确关闭。
  - `TestClient_ConcurrentExecAndSingleTimeoutIsolation`：对同一目标并发执行 1 个快速命令和 1 个挂起超时命令，断言快速命令正常返回、挂起命令准时返回 `*remote.TimeoutError` 且后续新 `Exec` 仍可正常工作，不产生卡死。

- [ ] **步骤 2：运行 SSH 传输层测试确认新用例失败**

  运行：`go test ./internal/remote/ssh/... -v -count=1`
  预期：FAIL（编译失败：`NewClientWithOptions` / `ClientOptions` / `Invalidate` / `Close` 尚未定义）。

- [ ] **步骤 3：在 `internal/remote/ssh/client.go` 实现带空闲回收与失效重连的连接池**

  - 定义配置与构造器：
    - `type ClientOptions struct { IdleTTL time.Duration; ReapInterval time.Duration }`（默认 `IdleTTL = 5 * time.Minute`，`ReapInterval = 1 * time.Minute`）；
    - `func NewClient() *Client`（使用默认配置）；
    - `func NewClientWithOptions(opts ClientOptions) *Client`；
    - `func (c *Client) Invalidate(serverID string)`；
    - `func (c *Client) Close() error`（幂等停止后台回收协程并关闭所有缓存 `*gossh.Client`）。
  - 连接池键与复用规则：
    - `poolSlotKey(target remote.Target) string`：优先用 `target.ServerID`，为空时回退 `host:port`；
    - `connSpec` 包含 `host`、`port`、`username`、`authType`、`secretHash`（`sha256.Sum256`）、`passphraseHash`（`sha256.Sum256`）与 `verifiedFingerprint`；
    - 当 `strings.TrimSpace(target.HostKeyFingerprint) != ""` 且槽位中已有未关闭的 `pooledConn` 且 `spec` 全部一致时，原子递增 `inFlight` 直接复用；
    - 若 `target.HostKeyFingerprint == ""`（首次信任模式）或 `spec` 不一致，先驱逐旧槽位连接并走新拨号，确保绝不绕过 `OnHostKeyLearned` 回调；新拨号验证/学习成功后将其以 `verifiedFingerprint = observedFP` 存入槽位（池未关闭时）。
  - 拨号与执行生命周期分离：
    - 拨号握手阶段用 `watchContextClose(ctx, rawConn)` 保护超时/取消，**握手成功后立刻调用 `stopWatch()` 解绑**，严禁把单次请求 `ctx` 留在长连接上；
    - 若复用连接 `NewSession()` 返回传输错误且 `ctx.Err() == nil`，驱逐该失效连接并最多重拨 1 次重试；
    - `session.Run(cmd)` 在独立 goroutine 执行，主协程 `select` 监听结果或 `<-ctx.Done()`；当 `<-ctx.Done()` 先触发时关闭 `session`，等待最多 `250ms` 让 `session.Run` 退出，若仍未退出则驱逐并强制关闭底层 `*gossh.Client` 后等待退出，保证绝不泄漏 goroutine；
    - 执行结束在 `defer` 递减 `inFlight` 并刷新 `lastUsed`。
  - 后台空闲回收协程仅在 `inFlight == 0 && now.Sub(lastUsed) >= idleTTL` 时移除并关闭连接，且在 `Close()` 时立即退出；`FetchHostKey` 保持独立一次性握手探测不入池。

- [ ] **步骤 4：运行 SSH 传输层全量测试确认全部通过**

  运行：`go test ./internal/remote/ssh/... -v -count=1`
  预期：PASS（包含所有新增连接池用例及全部 `M1` 既有测试）。

- [ ] **步骤 5：Commit**

  ```bash
  git add internal/remote/ssh/client.go internal/remote/ssh/client_test.go
  git commit -m "feat(remote): 实现纯 Go SSH 长连接复用池、失效重连与空闲回收"
  ```

---

### 任务 2：Linux 主机资源探针脚本构造与指标解析器

- **覆盖需求 ID**：`MON-01`（[remote-runtime-spec.md §4](../../spec/remote-runtime-spec.md#4-主机资源探针采样合同)）
- **覆盖验收 ID**：`AT-06`（`/proc/stat`、`/proc/meminfo`、`/proc/loadavg`、`/proc/uptime`、`/proc/net/dev` 与 `df` 多挂载点过滤解析）
- **文件**：
  - 创建：`internal/monitor/model.go`
  - 创建：`internal/monitor/probe.go`
  - 创建：`internal/monitor/probe_test.go`

- [ ] **步骤 1：编写 `internal/monitor/probe_test.go` 失败单元测试**

  覆盖以下确定性场景：
  - `TestBuildMetricCommand`：验证 `withInitialCPUSample=true` 包含 `===SP_STAT_1===`、`===SP_STAT_2===` 及短间隔等待逻辑；`withInitialCPUSample=false` 不含 `===SP_STAT_2===` 与 `sleep`；均包含 `df -B1 -P -T` 与全部 `/proc/*` 区块标记；
  - `TestParseMetricOutput_FullLinuxOutputAndVirtualFSFilter`：提供包含 `/`（`ext4`）、`/data`（`xfs`）、`/mnt/backup drive`（含空格挂载点，`ext4`）以及 `tmpfs`、`devtmpfs`、`overlay`、`squashfs`、`proc`、`sysfs`、`cgroup`、`cgroup2`、`ramfs` 的真实 `df -B1 -P -T` 输出与完整 `/proc/*` 输出，断言：
    - 8 类虚拟文件系统全部被过滤，仅保留 3 个真实挂载点且 `/mnt/backup drive` 路径完整；
    - `DiskUsedBytes` / `DiskTotalBytes` 准确等于 `/` 分区数值；
    - `MemTotalBytes = MemTotal * 1024`，`MemUsedBytes = (MemTotal - MemAvailable) * 1024`；
    - `Load1/5/15`、`UptimeSec` 精确匹配；
    - `NetTotalRx` / `NetTotalTx` 排除 `lo` 并正确累加 `eth0` + `eth1`；
  - `TestParseMetricOutput_MeminfoFallbackWithoutMemAvailable`：缺少 `MemAvailable` 行时按 `(MemTotal - MemFree - Buffers - Cached) * 1024` 计算并钳位至 `[0, MemTotalBytes]`；
  - `TestComputeSample_CPUInitialAndDeltaAndNetWraparound`：
    - 首次采样（`prevCPU == nil` 且存在 `CPU2`）：利用 `CPU2 - CPU1` 算出准确百分比（例如总 delta 200、idle delta 50 → `75.0`）；
    - 后续采样（`prevCPU != nil`）：利用 `curCPU - prevCPU` 算出准确百分比；
    - 正常网络速率（30 秒内 rx 增 30000 字节、tx 增 6000 字节 → `1000.0` / `200.0` B/s）；
    - 网卡计数器重启/回绕（`cur < prev`）或首次采集（`prevNet == nil`）时网络速率安全置 `0`；
    - `CollectedAt` 格式化为上海时区 `+08:00` RFC 3339；
  - `TestParseMetricOutput_RejectsMalformedOrMissingSections`：缺少 `/proc/stat` 或 `/proc/meminfo` 或 `/proc/loadavg` 或 `/proc/uptime` 时返回明确错误而不 panic。

- [ ] **步骤 2：运行 `internal/monitor` 测试确认失败**

  运行：`go test ./internal/monitor/... -v`
  预期：FAIL（包尚未创建）。

- [ ] **步骤 3：实现 `internal/monitor/model.go` 与 `internal/monitor/probe.go`**

  - `internal/monitor/model.go`：
    - 定义 `DiskMount`（JSON 标签：`device`, `mount_point`, `fs_type`, `used_bytes`, `total_bytes`, `avail_bytes`, `used_percent`）；
    - 定义 `MetricSample`（JSON 标签与 `metric_samples` 表一致：`id`, `server_id`, `collected_at`, `cpu_percent`, `load_1`, `load_5`, `load_15`, `mem_used_bytes`, `mem_total_bytes`, `disk_used_bytes`, `disk_total_bytes`, `disks`, `net_rx_bytes_per_sec`, `net_tx_bytes_per_sec`, `uptime_sec`）；
    - 定义 `CPUSnapshot`（`Total`, `Idle uint64`）、`NetSnapshot`（`RxBytes`, `TxBytes uint64`, `CapturedAt time.Time`）和 `RawProbeSnapshot`。
  - `internal/monitor/probe.go`：
    - 实现 `BuildMetricCommand(withInitialCPUSample bool) string`（纯 POSIX shell，使用 `===SP_*===` 区块分隔符，`withInitialCPUSample` 为 `true` 时使用 `sleep 0.2 2>/dev/null || sleep 1` 后二次读取 `/proc/stat`）；
    - 实现 `ParseMetricOutput(stdout string) (RawProbeSnapshot, error)`：按区块解析 `/proc/stat`（累计前 8 列 `user..steal`，`idle = idle + iowait`）、`/proc/loadavg`、`/proc/meminfo`、`df -B1 -P -T`（过滤 `tmpfs`/`devtmpfs`/`overlay`/`squashfs`/`proc`/`sysfs`/`ramfs`/`cgroup*`，保留含空格挂载点，提取 `/` 根分区）、`/proc/net/dev`（跳过 `lo` 累加 rx 列 1 与 tx 列 9）、`/proc/uptime`；
    - 实现 `ComputeSample(serverID string, collectedAt time.Time, raw RawProbeSnapshot, prevCPU *CPUSnapshot, prevNet *NetSnapshot) (MetricSample, CPUSnapshot, NetSnapshot)`：计算 CPU 与网络差值并做回绕/零分母保护，浮点指标四舍五入至 2 位小数，`CollectedAt` 使用 `clock.FormatRFC3339(collectedAt)`，`Disks` 始终为非 nil 切片。

- [ ] **步骤 4：运行测试确认通过**

  运行：`go test ./internal/monitor/... -v -count=1`
  预期：PASS。

- [ ] **步骤 5：Commit**

  ```bash
  git add internal/monitor/model.go internal/monitor/probe.go internal/monitor/probe_test.go
  git commit -m "feat(monitor): 实现 Linux /proc 与 df 资源探针采集脚本及指标解析器"
  ```

---

### 任务 3：`metric_samples` 数据库迁移、仓储与历史降采样查询

- **覆盖需求 ID**：`MON-02`, `MON-03`
- **覆盖验收 ID**：`AT-06`（样本落库、最新查询与上海时区历史查询）、`AT-07`（超期 7 天清理与期内保留）
- **文件**：
  - 创建：`internal/store/migrations/003_metric_samples.sql`
  - 修改：`internal/store/sqlite_test.go`
  - 创建：`internal/monitor/repository.go`
  - 创建：`internal/monitor/query.go`
  - 创建：`internal/monitor/repository_test.go`

- [ ] **步骤 1：编写失败测试（迁移校验 + 仓储与降采样查询）**

  - 在 `internal/store/sqlite_test.go` 补充断言：`store.Open` 自动执行 `003_metric_samples.sql`，`metric_samples` 表与索引 `idx_metric_samples_server_time` 存在，且删除 `servers` 行时关联的 `metric_samples` 行被 `ON DELETE CASCADE` 自动级联删除；
  - 创建 `internal/monitor/repository_test.go`，使用独立临时 SQLite 验证：
    - `TestRepository_InsertGetLatestAndCascadeDelete`：无样本时 `GetLatest` 返回 `(nil, nil)`；连续插入 3 条样本返回最新一条（含完整 `Disks` 数组反序列化）；删除服务器后样本自动清空；
    - `TestRepository_ListRangeAndDeleteBefore`：插入跨 10 天（第 -9 天、-8 天、-6 天、-1 天、当天）的上海时区 `+08:00` 样本；验证 `ListRange` 精确包含 `[from, to]` 闭区间并按 `collected_at ASC, id ASC` 返回；调用 `DeleteBefore(ctx, cutoff7d)` 后验证仅删除早于 7 天的 2 条，7 天内 3 条完整保留；
    - `TestParseHistoryParamsAndDownsample`：
      - 空 `from`/`to` 默认 `[now-1h, now]`；带 `Z` 或 `+00:00` 或 `+08:00` 的 RFC 3339 均被正确归一化到上海时区；
      - 非法 `from`/`to`、`from > to`、`step=0s`、`step=-5s`、`step=500ms`、`step=abc` 均返回 `*apperr.AppError`（`400 VALIDATION_ERROR`）；
      - `Downsample(samples, 60*time.Second)` 将同一 60 秒时间桶内多条样本聚合成均值点，单调递增且保留非 nil `Disks`；`step=0` 返回原始样本。

- [ ] **步骤 2：运行测试确认失败**

  运行：`go test ./internal/store/... ./internal/monitor/... -v`
  预期：FAIL。

- [ ] **步骤 3：实现 `003_metric_samples.sql`、`internal/monitor/repository.go` 与 `internal/monitor/query.go`**

  - `internal/store/migrations/003_metric_samples.sql`：按 [data-model-spec.md §3.3](../../spec/data-model-spec.md#33-metric_samples里程碑-m2) 创建 `metric_samples` 表与 `idx_metric_samples_server_time` 索引。
  - `internal/monitor/repository.go`：
    - `type Repository struct { db *sql.DB }`、`func NewRepository(db *sql.DB) *Repository`；
    - `InsertSample(ctx context.Context, sample MetricSample) (int64, error)`；
    - `GetLatest(ctx context.Context, serverID string) (*MetricSample, error)`（无行返回 `nil, nil`）；
    - `ListRange(ctx context.Context, serverID, fromRFC3339, toRFC3339 string) ([]MetricSample, error)`；
    - `DeleteBefore(ctx context.Context, cutoffRFC3339 string) (int64, error)`。
  - `internal/monitor/query.go`：
    - `type HistoryQuery struct { From time.Time; To time.Time; Step time.Duration }`；
    - `ParseHistoryParams(fromRaw, toRaw, stepRaw string, now time.Time) (HistoryQuery, error)`；
    - `Downsample(samples []MetricSample, step time.Duration) []MetricSample`。

- [ ] **步骤 4：运行测试确认通过**

  运行：`go test ./internal/store/... ./internal/monitor/... -v -count=1`
  预期：PASS。

- [ ] **步骤 5：Commit**

  ```bash
  git add internal/store/migrations/003_metric_samples.sql internal/store/sqlite_test.go internal/monitor/repository.go internal/monitor/query.go internal/monitor/repository_test.go
  git commit -m "feat(monitor): 添加 metric_samples 迁移、时间序列仓储与降采样查询"
  ```

---

### 任务 4：7×24 监控采集服务、离线判定、退避调度与 7 天清理

- **覆盖需求 ID**：`MON-01`, `MON-02`, `MON-03`, `SRV-03`, `NFR-02`
- **覆盖验收 ID**：`AT-06`, `AT-07`, `AR-02`, `SEC-01`
- **文件**：
  - 修改：`internal/server/repository.go`
  - 创建：`internal/monitor/service.go`
  - 创建：`internal/monitor/scheduler.go`
  - 创建：`internal/monitor/service_test.go`

- [ ] **步骤 1：编写 `internal/monitor/service_test.go` 失败测试**

  使用独立临时 SQLite + `server.Repository` + Mock `remote.Executor` + 可控内存时钟与 `slog` 日志缓冲，测试覆盖：
  - `TestService_CollectOnce_InitialAndSubsequentDeltaAndPreservesProbeMetadata`：
    - 预置已探测过的服务器（带 `os_info`、`arch`、`capabilities`）；
    - 首次 `CollectOnce`（带首次 `OnHostKeyLearned` 学习指纹）：落库第 1 条样本、保存指纹、服务器 `status` 变为 `online`、`last_seen_at` 更新，且原有 `os_info`/`capabilities` 完好保留不被清空；
    - 30 秒后二次 `CollectOnce`：发送无 `sleep` 轻量命令，准确计算跨次 CPU 与网络速率并落库第 2 条样本；
  - `TestService_CollectOnce_OfflineAfterThreeFailuresAndRecovery`：
    - 模拟连续 2 次采集失败：服务器状态仍保持原样（未标 `offline`）；
    - 第 3 次采集失败：服务器状态置为 `offline`，`last_error` 写入脱敏错误摘要，且日志缓冲与 `last_error` 严禁出现 `ssh_secret` / `ssh_passphrase` 原文；
    - 第 4 次恢复成功：服务器状态立刻恢复 `online`、`last_error` 清空，连续失败计数归零，随后再次单次失败不会立即变离线；
  - `TestService_CollectOnce_EndpointChangeResetsSnapshotsAndCancelDoesNotMarkOffline`：
    - 修改服务器 `host`/`port` 后，下一轮采集自动重置 `prevCPU`/`prevNet`（按首次采样处理，不跨主机做差）并重置失败计数；
    - 父 `ctx` 取消时不计入失败次数、不将在线服务器误标为 `offline`；
  - `TestService_QueryMethods_NotFoundAndEmptyLatest`：
    - 查询不存在服务器返回 `404 NOT_FOUND`；存在但无样本时 `GetLatest` 返回 `(nil, nil)`；
  - `TestService_Run_ConcurrentIsolationBackoffAndCleanup`：
    - 配置 2 台启用监控服务器（A 阻塞超时、B 正常响应）与 1 台 `monitor_enabled=false` 的服务器 C；
    - 预置 1 条超过 7 天的旧样本与 1 条当前样本；
    - 以短 `TickInterval`/`CleanupInterval`/`SampleTimeout` 运行 `Run(ctx)`，验证 B 正常持续入库不被 A 阻塞、C 不被采集、超期旧样本被自动清理且期内样本保留、取消 `ctx` 后 `Run` 干净退出无错误与竞态。

- [ ] **步骤 2：运行测试确认失败**

  运行：`go test ./internal/server/... ./internal/monitor/... -v`
  预期：FAIL。

- [ ] **步骤 3：扩展 `server.Repository` 并实现 `internal/monitor/service.go` 与 `internal/monitor/scheduler.go`**

  - `internal/server/repository.go`：新增 `MarkOnlineForEndpoint(ctx context.Context, id, expectedHost string, expectedPort int, lastSeenAt, updatedAt string) error`，仅更新 `status = 'online'`, `last_error = ''`, `last_seen_at = ?`, `updated_at = ?` 且条件为 `WHERE id = ? AND host = ? AND port = ?`（复用 `requireEndpointMatch`）。
  - `internal/monitor/service.go`：
    - 定义窄接口 `ServerStore`（由 `*server.Repository` 直接满足）：`List`、`GetByID`、`LearnHostKeyFingerprint`、`MarkOnlineForEndpoint`、`MarkOfflineForEndpoint`；
    - 定义 `Options`：`SampleTimeout time.Duration`（默认 10s）、`RetentionDays int`（默认 7）、`OfflineFailureThreshold int`（默认 3）、`MaxBackoff time.Duration`（默认 5m）、`TickInterval time.Duration`（默认 1s）、`CleanupInterval time.Duration`（默认 1h）、`Now func() time.Time`（默认 `clock.Now`）、`Logger *slog.Logger`；
    - 实现 `NewService(repo *Repository, servers ServerStore, exec remote.Executor, opts Options) *Service`；
    - 实现 `GetLatest(ctx context.Context, serverID string) (*MetricSample, error)` 与 `QueryHistory(ctx context.Context, serverID, fromRaw, toRaw, stepRaw string) ([]MetricSample, error)`（先查 `servers.GetByID` 校验存在性，缺失返回 `404 NOT_FOUND`）；
    - 实现 `CollectOnce(ctx context.Context, srv server.Server) error`：端点变化检测与内存状态重置、`SampleTimeout` 派生、`OnHostKeyLearned` 绑定、输出解析/计算/落库、`MarkOnlineForEndpoint` / 连续失败阈值 `MarkOfflineForEndpoint` 与退避时间计算、父 `ctx` 取消保护与凭据脱敏；
    - 实现 `PurgeExpired(ctx context.Context) (int64, error)`。
  - `internal/monitor/scheduler.go`：
    - 实现 `Run(ctx context.Context)`：主循环按 `TickInterval` 拉取服务器列表，清理已删除或关闭监控服务器的内存状态，对到期且不在途的启用服务器并发派发 `CollectOnce`（用 `sync.WaitGroup` + `inFlight` 集合保证每机至多 1 个并发且退出时等待全部在途任务收尾）；同时按 `CleanupInterval` 定时触发 `PurgeExpired`。

- [ ] **步骤 4：运行测试确认通过**

  运行：`go test ./internal/server/... ./internal/monitor/... -v -count=1`
  预期：PASS。

- [ ] **步骤 5：Commit**

  ```bash
  git add internal/server/repository.go internal/monitor/service.go internal/monitor/scheduler.go internal/monitor/service_test.go
  git commit -m "feat(monitor): 实现 7×24 监控采集调度、离线退避判定与过期样本清理"
  ```

---

### 任务 5：监控 HTTP 路由、进程生命周期装配与 `M2` 全链路集成验收

- **覆盖需求 ID**：`MON-01`, `MON-02`, `MON-03`, `SYS-04`, `NFR-02`, `NFR-03`
- **覆盖验收 ID**：`AT-06`, `AT-07`, `AR-01`, `AR-02`, `AR-05`, `SEC-01`（+ `M0`/`M1` 全量回归）
- **文件**：
  - 创建：`internal/api/metrics.go`
  - 创建：`internal/api/metrics_test.go`
  - 修改：`internal/server/service.go`（可选注入连接失效通知接口，在 `Patch`/`Delete`/`TrustHostKey` 变更连接参数后调用 `Invalidate(id)`）
  - 修改：`cmd/stackpier/main.go`
  - 修改：`cmd/stackpier/main_test.go`

- [ ] **步骤 1：编写 `internal/api/metrics_test.go` 端到端失败集成测试**

  通过隔离临时 SQLite + 完整 `api.NewRouter`（带鉴权中间件与内存 `slog` 缓冲）覆盖：
  - `TestMetricsRoutes_AuthNotFoundEmptyLatestAndHistoryQuery`：
    - 未带/错 Token 访问 `/api/v1/servers/{id}/metrics/latest` 与 `/api/v1/servers/{id}/metrics` 返回 `401 UNAUTHORIZED`；
    - 不存在的服务器 ID 返回 `404 NOT_FOUND`；
    - 新建服务器无样本时 `GET /api/v1/servers/{id}/metrics/latest` 返回 `200 {"data":null}`；
    - 经 `monitor.Service` 写入多条上海时区样本后，`GET /metrics/latest` 返回最新样本（含完整字段与过滤后的 `disks` 数组）；
    - `GET /metrics?from=...&to=...` 返回升序区间列表与 `meta.total`；带 `step=60s` 返回正确降采样结果；
    - 非法 `from`/`to`/`step` 或 `from > to` 返回 `400 VALIDATION_ERROR`。
  - `TestMetricsRoutes_RealSSHServerEndToEndLifecycle`：
    - 启动进程内真 Go SSH Server，对监控脚本返回逼真的 `/proc/*` + `df -B1 -P -T` 输出（含真实挂载点与虚拟文件系统）；
    - 经 HTTP `POST /api/v1/servers` 创建服务器后触发连续 2 次监控采集：断言首次自动学习并持久化 HostKey 指纹、2 次采集复用同一底层 SSH TCP 连接（`AcceptCount() == 1`）、通过 `GET /metrics/latest` 与 `GET /metrics` 查回准确指标；
    - 模拟真 SSH Server 连续返回失败达到阈值（3 次）：通过 `GET /api/v1/servers/{id}` 观察到 `status == "offline"` 且 `last_error` 非空；恢复后再次采集变回 `online`；
    - 断言全程捕获的运行日志与 `last_error` 严禁包含 `master_key`、`ssh_secret`、`ssh_passphrase` 原文。
  - 在 `cmd/stackpier/main_test.go` 补充断言：应用启动后鉴权访问 `/api/v1/servers/nonexistent/metrics/latest` 返回 `404 NOT_FOUND`，创建服务器（传 `"monitor_enabled": false` 避免向占位地址发起外部拨号）并查询 `/metrics/latest` 返回 `200 {"data":null}`，发送取消信号后 HTTP、监控后台调度器、SSH 连接池与 SQLite 均优雅关闭无错误。

- [ ] **步骤 2：运行集成测试确认失败**

  运行：`go test ./internal/api/... ./cmd/stackpier/... -v`
  预期：FAIL。

- [ ] **步骤 3：实现 `internal/api/metrics.go` 并完成 `server.Service` 与 `cmd/stackpier/main.go` 装配**

  - `internal/api/metrics.go`：实现 `RegisterMetricsRoutes(mux *http.ServeMux, svc *monitor.Service)`，挂载：
    - `GET /api/v1/servers/{id}/metrics/latest`（使用 `WriteData` / `WriteError`）；
    - `GET /api/v1/servers/{id}/metrics`（读取 `r.URL.Query().Get("from"|"to"|"step")`，使用 `WriteList` / `WriteError`）。
  - `internal/server/service.go`：提供 `type ConnectionInvalidator interface { Invalidate(serverID string) }` 与 `SetConnectionInvalidator(inv ConnectionInvalidator)`（或作为可选依赖），在 `Patch`（修改 host/port/username/auth_type/ssh_secret/ssh_passphrase）、`Delete`、`TrustHostKey` 成功后通知连接池失效对应 `serverID` 连接。
  - `cmd/stackpier/main.go`：
    - 装配 `sshClient := remotessh.NewClient()`、`serverSvc.SetConnectionInvalidator(sshClient)`、`monitorRepo := monitor.NewRepository(db)`、`monitorSvc := monitor.NewService(monitorRepo, serverRepo, sshClient, ...)`；
    - 在 `api.NewRouter` 回调同时注册 `api.RegisterServerRoutes` 与 `api.RegisterMetricsRoutes`；
    - 启动后台 `monitorSvc.Run(bgCtx)`；
    - 优雅退出严格按顺序执行：`srv.Shutdown`（5s 超时）→ `bgCancel()` 并等待 `monitorDone` → `sshClient.Close()` → `closeDB()`。

- [ ] **步骤 4：运行 `M2` 全量测试、回归与跨平台编译门禁**

  运行：
  ```bash
  go test ./... -v -count=1
  go vet ./...
  go build -o bin/stackpier.exe ./cmd/stackpier
  CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o bin/stackpier-linux-amd64 ./cmd/stackpier
  rm -rf bin
  ```
  预期：全部包测试（含进程内真 SSH Server、`M0`/`M1` 回归与 `M2` `AT-06`/`AT-07`）PASS、`go vet` 无告警、Windows 与零 CGO Linux amd64 构建全部退出码 0，工作区无残留产物。

- [ ] **步骤 5：Commit**

  ```bash
  git add internal/api/metrics.go internal/api/metrics_test.go internal/server/service.go cmd/stackpier/main.go cmd/stackpier/main_test.go
  git commit -m "feat(api): 挂载监控指标查询路由并完成 M2 后台调度与全链路验收"
  ```

---

## `M2` 完成放行门禁

本计划全部 5 个任务完成后，核对 [验收与测试规范 §3.2](../../acceptance/acceptance-spec.md#32-各里程碑最小必过集合) 中 `M2` 最小必过集合（`M1` 回归 + `AT-06`, `AT-07`）全部绿灯，并在确认代码与正式主题文档完全一致后，清理本实现计划过程稿，方可进入 `M3`（成品、异步任务与 `systemd` 工作负载切片）。
