# StackPier 后端 `M1`（服务器管理与 SSH 探测）实现计划

> **面向 AI 代理的工作者：** 必需子技能：使用 `subagent-driven-development`（推荐）或 `executing-plans` 逐任务实现此计划。步骤使用复选框（`- [ ]`）语法来跟踪进度。**前置门禁：仅在 `M0` 步行骨架全部验收通过后开始执行本计划。**

**目标：** 在 `M0` 步行骨架之上交付首个业务切片 `M1`——实现纯 Go SSH 远端执行层（密码/带口令私钥认证、首次连接自动信任回调落库、回调失败立即中止、后续严格校验与布尔确认抓取重信）、`002_servers.sql` 增量迁移、`managed_root` 路径安全校验、服务器台账 CRUD 与关联删除保护、10 秒硬超时同步连通/能力探测，以及 `/api/v1/servers*` 完整 HTTP API 与全链路集成测试。

**架构：** 业务层 `internal/server` 通过 `internal/remote.Executor` 接口与底层纯 Go SSH 实现 `internal/remote/ssh` 彻底解耦。传输层用进程内真 Go SSH Server 验证真实握手与指纹语义；业务与 HTTP 集成测试注入 Mock `Executor` + 隔离临时 SQLite 验证全套契约，零外部服务器依赖。

**技术栈：** Go 1.23+、`modernc.org/sqlite`、`golang.org/x/crypto/ssh`、`github.com/google/uuid`。

**权威规格（实现者必须对照阅读）：**
- 术语表：[docs/glossary.md](../../glossary.md)
- 产品设计：[docs/product/product-design.md](../../product/product-design.md)（`WF-01`, `SRV-01`–`SRV-04`, `NFR-01`–`NFR-03`）
- 系统架构：[docs/architecture/architecture-design.md](../../architecture/architecture-design.md)（§4, §7, §8, `D01`, `D07`, `D09`, `D10`, `D11`）
- API 规范：[docs/spec/api-protocol-spec.md](../../spec/api-protocol-spec.md)（§3.3, §4.2）
- 数据模型规范：[docs/spec/data-model-spec.md](../../spec/data-model-spec.md)（§3.2, §4.1）
- 远端运行时规范：[docs/spec/remote-runtime-spec.md](../../spec/remote-runtime-spec.md)（§1, §2.1）
- 验收与测试规范：[docs/acceptance/acceptance-spec.md](../../acceptance/acceptance-spec.md)（`M1` 门槛：`M0` 回归 + `AT-03`, `AT-04`, `AT-05`, `AR-02`, `SEC-02`）

## 全局约束

- **明文存库与鉴权 API 明文回显**：`ssh_secret` 与 `ssh_passphrase` 明文存入 SQLite，经 Bearer Token 鉴权后的 `GET/POST/PATCH /api/v1/servers*` 响应均明文返回完整字段；但**运行日志、错误详情与 `last_error` 严禁包含任何凭据原文**。
- **SSH 首次信任与布尔重信**：指纹为空时首次连接自动信任并通过 `OnHostKeyLearned` 持久化，回调失败必须立即中止握手不得执行任何远端命令；后续连接严格比对指纹，不一致返回 `409 SSH_HOSTKEY_MISMATCH`（`details` 含 `expected_fingerprint` 与 `observed_fingerprint`）；重信接口 `POST /api/v1/servers/{id}/trust-host-key` 仅接收 `{"confirm_change": true}`，非 `true` 返回 `400 VALIDATION_ERROR`，为 `true` 时重新建连抓取当前远端公钥指纹并覆盖保存。
- **同步探测与能力标记**：`POST /api/v1/servers/{id}/probe` 固定同步执行、硬超时按配置 `probe_timeout_sec`（默认 10 秒），超时返回 `504 SSH_TIMEOUT`；缺少 `sudo` 或 `docker compose` 不算探测失败，按 `remote-runtime-spec.md` §1.2 如实写入 `capabilities_json`。
- **路径与删除保护**：入库前严格校验 `managed_root`（拒绝 `/`、系统核心根目录、相对路径、`..`、空白与 Shell 元字符，非法返回 `400 VALIDATION_ERROR`）；局部 `PATCH` 修改 `host`/`port` 自动清空 `host_key_fingerprint` 并将 `status` 重置为 `unknown`；存在外键关联工作负载时 `DELETE` 返回 `409 SERVER_HAS_WORKLOADS`，删除成功统一返回 `200 {"data":{"deleted":true}}`。
- **时间与包边界**：所有时间字段统一使用 `internal/clock` 输出上海时区 `+08:00` RFC 3339；严格保持 `internal/server` 不反向导入 `internal/api`。
- **提交规范**：每个任务完成后按仓库 `AGENTS.md` 创建本地中文 Conventional Commit（无署名行，不自动 push）。

## 审查重点（Review Focus）

1. **首次连接学习回调失败却放行命令执行**：`OnHostKeyLearned` 落库报错时，SSH 拨号必须直接失败中止，远端服务器不得收到任何 exec 请求。（钉入任务 1，`AR-02`）
2. **局部 `PATCH` 误清空凭据或修改 `host`/`port` 遗留旧指纹**：仅改 `name` 时必须完整保留 `ssh_secret`、`ssh_passphrase` 与 `host_key_fingerprint`；改 `host` 或 `port` 必须清空指纹并重置 `status = "unknown"`。（钉入任务 2、任务 4，`AT-03`）
3. **`managed_root` 路径注入或逃逸到系统根目录**：`/`、`/etc`、`/usr`、`/var`、`/root`、`relative/path`、`/opt/../etc`、`/opt/a b`、`/opt/sp;id` 均必须在入库前拦截返回 `400 VALIDATION_ERROR`。（钉入任务 2、任务 4，`SEC-02`）
4. **重信接口缺失确认布尔值误覆盖指纹**：`POST /api/v1/servers/{id}/trust-host-key` 传 `{}` 或 `{"confirm_change": false}` 必须返回 `400 VALIDATION_ERROR`，绝不拨号也不修改原指纹。（钉入任务 3、任务 4，`AT-05`）
5. **明文 API 回显与运行日志禁泄的双重核验**：鉴权查询 API 断言返回真实 `ssh_secret`/`ssh_passphrase` 原文，同时在认证失败、连接失败与正常 CRUD 场景下断言日志缓冲与 `last_error` 均不含任何凭据原文。（钉入任务 1、任务 4，`AT-03`, `SEC-01`）

---

## 文件结构

| 文件路径 | 操作 | 职责 |
| --- | --- | --- |
| `go.mod` / `go.sum` | 修改 | 添加 `golang.org/x/crypto`、`github.com/google/uuid` 依赖 |
| `internal/remote/remote.go` | 创建 | `Target`、`CommandResult`、`Executor` 接口与传输层结构化错误类型 |
| `internal/remote/ssh/client.go` | 创建 | 纯 Go SSH 客户端（密码/私钥+口令认证、首次信任回调、指纹比对、`FetchHostKey` 与超时控制） |
| `internal/remote/ssh/client_test.go` | 创建 | 进程内真 Go SSH Server 传输层测试 |
| `internal/store/migrations/002_servers.sql` | 创建 | `servers` 表 Schema（23 列，严格对齐 `data-model-spec.md` §3.2） |
| `internal/server/model.go` | 创建 | `Server`、`Capabilities`、Create/Patch 输入结构体与状态常量 |
| `internal/server/validate.go` | 创建 | `ValidateManagedRoot`、端口/认证方式/间隔校验 |
| `internal/server/repository.go` | 创建 | SQLite CRUD、指纹更新、探测结果落盘、外键冲突映射 `ErrServerHasWorkloads` |
| `internal/server/probe.go` | 创建 | 探针 Shell 命令构造与键值输出解析器（`OS_PRETTY_NAME` … `CAP_DOCKER_COMPOSE`） |
| `internal/server/service.go` | 创建 | 服务器业务编排（CRUD、`Probe` 10s 硬超时、`TrustHostKey` 布尔确认） |
| `internal/server/service_test.go` | 创建 | 校验规则、CRUD、外键删除保护、探测解析与超时、指纹更新测试 |
| `internal/api/servers.go` | 创建 | 7 个 `/api/v1/servers*` HTTP Handler 与参数/错误映射 |
| `internal/api/servers_test.go` | 创建 | 隔离 SQLite + Mock `Executor` 全链路 HTTP 集成测试（明文回显 + 日志脱敏） |
| `cmd/stackpier/main.go` | 修改 | 装配真实 `ssh.NewClient()`、`server.NewService(...)` 并注册服务器路由 |
| `cmd/stackpier/main_test.go` | 修改 | 补充服务器路由已挂载与鉴权保护的 Smoke 断言 |

---

### 任务 1：`internal/remote` 抽象接口与纯 Go SSH 客户端（进程内真 SSH Server 测试）

- **覆盖需求 ID**：`SRV-02`, `SRV-03`, `NFR-02`, `NFR-03`
- **覆盖验收 ID**：`AT-05`, `AR-02`, `SEC-01`
- **文件**：
  - 修改：`go.mod`、`go.sum`
  - 创建：`internal/remote/remote.go`、`internal/remote/ssh/client.go`、`internal/remote/ssh/client_test.go`

- [ ] **步骤 1：添加依赖并编写 `internal/remote/ssh/client_test.go` 失败测试**

  运行 `go get golang.org/x/crypto/ssh github.com/google/uuid`。
  在测试中用 `net.Listen("tcp", "127.0.0.1:0")` + `ssh.NewServerConn` 启动进程内真实 SSH Server，编写并断言：
  - `TestClient_FirstConnectLearnsHostKeyAndSubsequentVerifies`：
    - 首次 `HostKeyFingerprint == ""` 执行 `echo hello` 返回 `Stdout == "hello\n"`、`ExitCode == 0`，且 `OnHostKeyLearned` 收到 `SHA256:...`；
    - 第二次携带该指纹执行成功；
    - 服务端更换新主机密钥后携带旧指纹执行，返回 `*remote.HostKeyMismatchError`，且 `ExpectedFingerprint == oldFP`、`ObservedFingerprint == newFP`。
  - `TestClient_FirstConnectAbortsWhenCallbackFails`（`AR-02`）：
    - `OnHostKeyLearned` 返回错误 → `Exec` 返回非 nil 错误，且服务端记录的 `execCount == 0`（未执行任何远端命令）。
  - `TestClient_PrivateKeyWithPassphraseAuthAndNoSecretLeak`（`SEC-01`）：
    - 用 `ssh.MarshalPrivateKeyWithPassphrase` 生成加密私钥；正确口令认证成功；错误口令返回 `*remote.AuthError` 且 `err.Error()` 不含私钥 PEM 或口令原文。
  - `TestClient_FetchHostKeyReadsCurrentFingerprint`：
    - 服务端更换主机密钥后，调用 `FetchHostKey(ctx, target)` 返回新指纹 `newFP` 且不执行任何命令（`execCount == 0`）。
  - `TestClient_ContextTimeout`：
    - 服务端延迟响应、传入 100ms 超时 `ctx` → 返回 `*remote.TimeoutError`。

- [ ] **步骤 2：运行 SSH 测试确认失败**

  运行：`go test ./internal/remote/... -v`
  预期：FAIL。

- [ ] **步骤 3：实现 `internal/remote/remote.go` 与 `internal/remote/ssh/client.go`**

  - `internal/remote/remote.go`：
    - 常量 `AuthTypePassword = "password"`、`AuthTypePrivateKey = "private_key"`；
    - `Target` 结构体：`ServerID`, `Host`, `Port`, `Username`, `AuthType`, `Secret`, `Passphrase`, `HostKeyFingerprint`, `UseSudo`, `OnHostKeyLearned func(ctx context.Context, fingerprint string) error`；
    - `CommandResult` 结构体：`Stdout`, `Stderr`, `ExitCode`；
    - `Executor` 接口：
      - `Exec(ctx context.Context, target Target, cmd string) (CommandResult, error)`
      - `FetchHostKey(ctx context.Context, target Target) (string, error)`
    - 结构化错误：`*HostKeyMismatchError`（含 `ExpectedFingerprint`, `ObservedFingerprint`）、`*AuthError`、`*ConnectError`、`*TimeoutError`。
  - `internal/remote/ssh/client.go`：
    - `NewClient() *Client` 实现 `remote.Executor`；
    - 拨号严格遵守 `ctx` 截止时间（`net.Dialer.DialContext` + 连接 deadline）；
    - `Exec` 模式 `HostKeyCallback`：`HostKeyFingerprint == ""` 时接受公钥并同步调用 `OnHostKeyLearned`，回调出错立即返回该错误中止握手；非空时严格比对，不匹配返回 `*remote.HostKeyMismatchError`；
    - `FetchHostKey` 模式：独立握手记录观测指纹 `ssh.FingerprintSHA256(key)` 后立即关闭连接返回该指纹，不启动会话也不执行命令；
    - 凭据解析与认证失败统一包装为 `*remote.AuthError` 且不带任何明文凭据。

- [ ] **步骤 4：运行 SSH 测试确认通过**

  运行：`go test ./internal/remote/... -v -count=1`
  预期：PASS。

- [ ] **步骤 5：Commit**

  ```bash
  git add go.mod go.sum internal/remote
  git commit -m "feat(remote): 实现纯 Go SSH 执行层、首次信任回调与指纹抓取重信"
  ```

---

### 任务 2：`002_servers.sql` 增量迁移、`managed_root` 校验与服务器台账 CRUD

- **覆盖需求 ID**：`SRV-01`, `SRV-04`, `NFR-01`, `NFR-02`
- **覆盖验收 ID**：`AT-03`, `SEC-02`
- **文件**：
  - 创建：`internal/store/migrations/002_servers.sql`、`internal/server/model.go`、`internal/server/validate.go`、`internal/server/repository.go`、`internal/server/service.go`、`internal/server/service_test.go`

- [ ] **步骤 1：编写 `internal/server/service_test.go`（CRUD、路径防护与外键保护部分）失败测试**

  使用真实隔离临时 SQLite（经 `store.Open` 自动执行 `001` + `002` 迁移）编写并断言：
  - `TestValidateManagedRoot`（`SEC-02`）：
    - 合法：`/opt/stackpier`、`/opt/stackpier/`（规范化去尾斜杠）、`/srv/sp_01/root-a`；
    - 非法返回 `*apperr.AppError`（`VALIDATION_ERROR`）：`""`、`"/"`、`"/etc"`、`"/bin"`、`"/usr"`、`"/var"`、`"/proc"`、`"/sys"`、`"/dev"`、`"/root"`、`"relative/path"`、`"/opt/../etc"`、`"/opt/stack pier"`、`"/opt/sp;rm -rf /"`、`"/opt/sp|id"`。
  - `TestService_CRUD_PatchPreservesSecretsAndResetsHostKeyOnEndpointChange`（`AT-03`）：
    - 创建服务器后读取，验证默认值（`port=22`, `managed_root="/opt/stackpier"`, `status="unknown"`, `monitor_enabled=true`, `monitor_interval_sec=30`）、UUID 主键、`created_at`/`updated_at` 带 `+08:00`；
    - 预置 `host_key_fingerprint = "SHA256:abc"` 与 `status = "online"` 后，仅 `Patch` `name`：断言 `ssh_secret`、`ssh_passphrase`、`host_key_fingerprint`、`status` 全部原样保留；
    - `Patch` 修改 `host` 或 `port`：断言 `host_key_fingerprint == ""` 且 `status == "unknown"`；
    - 删除无关联服务器成功，再查返回 `NOT_FOUND`。
  - `TestService_DeleteBlockedWhenWorkloadsExist`（`SRV-04`, `AT-03`）：
    - 在测试 SQLite 中临时创建一张带 `FOREIGN KEY(server_id) REFERENCES servers(id) ON DELETE RESTRICT` 的测试表并插入一条关联记录；
    - 调用 `svc.Delete(ctx, srv.ID)` 断言返回 `*apperr.AppError` 且 `Status == 409`、`Code == "SERVER_HAS_WORKLOADS"`。

- [ ] **步骤 2：运行测试确认失败**

  运行：`go test ./internal/store/... ./internal/server/... -v`
  预期：FAIL。

- [ ] **步骤 3：创建 `002_servers.sql` 与实现 `model.go` / `validate.go` / `repository.go` / `service.go`（CRUD 部分）**

  - `internal/store/migrations/002_servers.sql`：创建 `servers` 表，全部 23 列、类型、默认值与 `CHECK(auth_type IN ('password','private_key'))` 严格对齐 `docs/spec/data-model-spec.md` §3.2。
  - `internal/server/validate.go`：实现 `ValidateManagedRoot(raw string) (string, error)` 及端口（1–65535）、`auth_type`、`monitor_interval_sec`（`>= 5`）等入库校验。
  - `internal/server/repository.go`：`NewRepository(db *sql.DB)` 实现 `Create`、`GetByID`、`List`、`Update`、`Delete`（捕获 SQLite `FOREIGN KEY constraint failed` 返回哨兵错误 `ErrServerHasWorkloads`）、`UpdateHostKeyFingerprint`、`UpdateProbeResult`、`MarkOffline`。
  - `internal/server/service.go`：`NewService(repo *Repository, exec remote.Executor, defaultMonitorIntervalSec, probeTimeoutSec int, logger *slog.Logger)` 实现 CRUD 编排及 `host`/`port` 变更时清指纹置 `unknown` 规则。

- [ ] **步骤 4：运行测试确认通过**

  运行：`go test ./internal/store/... ./internal/server/... -v -count=1`
  预期：PASS（同时验证 `store` 的 `001` → `002` 顺序迁移幂等通过）。

- [ ] **步骤 5：Commit**

  ```bash
  git add internal/store/migrations/002_servers.sql internal/server
  git commit -m "feat(server): 添加 servers 迁移、managed_root 校验与服务器台账 CRUD"
  ```

---

### 任务 3：同步连通与能力探测 `Probe` 与布尔确认重信 `TrustHostKey`

- **覆盖需求 ID**：`SRV-02`, `SRV-03`, `NFR-02`
- **覆盖验收 ID**：`AT-04`, `AT-05`, `SEC-01`
- **文件**：
  - 创建：`internal/server/probe.go`
  - 修改：`internal/server/service.go`、`internal/server/service_test.go`

- [ ] **步骤 1：在 `internal/server/service_test.go` 补充 `Probe` 与 `TrustHostKey` 失败测试**

  使用 Mock `remote.Executor` 覆盖并断言：
  - `TestService_Probe_FullAndPartialCapabilities`（`AT-04`）：
    - 完整权限输出（`OS_PRETTY_NAME`、`ARCH`、`CPU_CORES`、`MEM_TOTAL_BYTES`、`CAP_SUDO=true`、`CAP_SYSTEMD=true`、`CAP_DOCKER_COMPOSE=true`）→ 更新 `servers` 字段、`status == "online"`、`last_seen_at` 非空且带 `+08:00`；
    - 缺失 `sudo` / `docker_compose`（`CAP_SUDO=false`、`CAP_DOCKER_COMPOSE=false`）→ 依然成功返回且准确写入 `capabilities_json`；
    - 首次连接 `host_key_fingerprint == ""` 时，模拟 Mock 调用 `target.OnHostKeyLearned(ctx, "SHA256:first")` → 指纹立即持久化落库。
  - `TestService_Probe_TimeoutAndMismatchAndAuthError`（`AT-04`, `AT-05`, `SEC-01`）：
    - Mock 返回 `*remote.TimeoutError`（或阻塞超过测试配置的短超时）→ 返回 `504 SSH_TIMEOUT`，服务器置 `offline` 且 `last_error` 非空；
    - Mock 返回 `*remote.HostKeyMismatchError{ExpectedFingerprint: "SHA256:old", ObservedFingerprint: "SHA256:new"}` → 返回 `409 SSH_HOSTKEY_MISMATCH` 且 `details` 包含 `expected_fingerprint` 与 `observed_fingerprint`，数据库原指纹不被覆盖；
    - Mock 返回 `*remote.AuthError` → 返回 `502 SSH_AUTH_FAILED`，数据库 `last_error` 与日志不含 `ssh_secret` 原文。
  - `TestService_TrustHostKey_RequiresConfirmBoolAndUpdatesFingerprint`（`AT-05`）：
    - `TrustHostKey(ctx, id, false)` 直接返回 `400 VALIDATION_ERROR`，Mock `FetchHostKey` 调用次数为 `0`，原指纹不变；
    - `TrustHostKey(ctx, id, true)` 调用 `FetchHostKey` 返回 `"SHA256:rotated"` → 数据库 `host_key_fingerprint` 更新为 `"SHA256:rotated"`。

- [ ] **步骤 2：运行测试确认失败**

  运行：`go test ./internal/server/... -v`
  预期：FAIL。

- [ ] **步骤 3：实现 `internal/server/probe.go` 并在 `internal/server/service.go` 实现 `Probe` 与 `TrustHostKey`**

  - `internal/server/probe.go`：
    - `BuildProbeCommand(useSudo bool) string`：按 `remote-runtime-spec.md` §1.2 构造单次非交互探针命令，各检测项独立兜底退出码，输出固定键前缀（`OS_PRETTY_NAME=`、`ARCH=`、`CPU_CORES=`、`MEM_TOTAL_BYTES=`、`CAP_SUDO=`、`CAP_SYSTEMD=`、`CAP_DOCKER_COMPOSE=`）；
    - `ParseProbeOutput(stdout string) (ProbeInfo, error)`：容错解析键值行。
  - `internal/server/service.go`：
    - `Probe(ctx context.Context, id string) (Server, error)`：以 `probeTimeoutSec` 派生超时上下文；构造 `remote.Target` 并绑定 `OnHostKeyLearned` 写库回调；执行 `Exec` 并按结果更新 `online`/`offline` 状态，将传输错误映射为标准 `*apperr.AppError`（`SSH_HOSTKEY_MISMATCH` / `SSH_AUTH_FAILED` / `SSH_CONNECT_FAILED` / `SSH_TIMEOUT`）。
    - `TrustHostKey(ctx context.Context, id string, confirmChange bool) (Server, error)`：校验 `confirmChange == true` 后在超时上下文内调用 `exec.FetchHostKey` 并覆盖保存指纹。

- [ ] **步骤 4：运行测试确认通过**

  运行：`go test ./internal/server/... -v -count=1`
  预期：PASS。

- [ ] **步骤 5：Commit**

  ```bash
  git add internal/server
  git commit -m "feat(server): 实现同步连通能力探测与布尔确认 HostKey 重信"
  ```

---

### 任务 4：服务器 HTTP 路由挂载、进程装配与 `M1` 全链路集成验收

- **覆盖需求 ID**：`SRV-01`, `SRV-02`, `SRV-03`, `SRV-04`, `NFR-01`, `NFR-02`, `NFR-03`
- **覆盖验收 ID**：`AT-03`, `AT-04`, `AT-05`, `AR-02`, `SEC-01`, `SEC-02`（+ `M0` 回归）
- **文件**：
  - 创建：`internal/api/servers.go`、`internal/api/servers_test.go`
  - 修改：`cmd/stackpier/main.go`、`cmd/stackpier/main_test.go`

- [ ] **步骤 1：编写 `internal/api/servers_test.go` 端到端 HTTP 集成失败测试**

  通过隔离临时 SQLite + Mock `remote.Executor` + 完整 `api.NewRouter`（带鉴权中间件与内存 `slog` 日志缓冲）测试全部 7 个端点：
  - 未带 Token 访问 `/api/v1/servers` 返回 `401 UNAUTHORIZED`；
  - `POST /api/v1/servers` 创建成功返回 `201`，响应正文明文包含 `ssh_secret` 与 `ssh_passphrase`；提交非法 `managed_root` 返回 `400 VALIDATION_ERROR`；
  - `GET /api/v1/servers` 返回 `200` + `{"data": [...], "meta": {"total": 1}}`，`GET /api/v1/servers/{id}` 返回明文凭据；
  - `PATCH /api/v1/servers/{id}` 仅改 `name` 保留凭据与指纹；改 `host` 自动清空指纹并重置 `status = "unknown"`；
  - `POST /api/v1/servers/{id}/probe` 正常返回 `200` 更新主机信息与能力；模拟指纹变更返回 `409 SSH_HOSTKEY_MISMATCH`（`details` 含双指纹）；模拟超时返回 `504 SSH_TIMEOUT`；
  - `POST /api/v1/servers/{id}/trust-host-key` 传 `{"confirm_change": false}` 返回 `400 VALIDATION_ERROR`；传 `{"confirm_change": true}` 返回 `200` 并更新为新指纹；
  - `DELETE /api/v1/servers/{id}` 存在外键关联工作负载返回 `409 SERVER_HAS_WORKLOADS`；无关联删除成功返回 `200 {"data": {"deleted": true}}`；
  - 断言全程捕获的日志缓冲中严禁出现 `master_key`、`ssh_secret`、`ssh_passphrase` 原文。

- [ ] **步骤 2：运行集成测试确认失败**

  运行：`go test ./internal/api/... -v`
  预期：FAIL。

- [ ] **步骤 3：实现 `internal/api/servers.go` 并在 `cmd/stackpier/main.go` 完成装配**

  - `internal/api/servers.go`：实现 `RegisterServerRoutes(mux *http.ServeMux, svc *server.Service)`，挂载全部 7 条路径，使用 `DecodeJSON`、`WriteData`、`WriteList`、`WriteDeleted`、`WriteError`。
  - `cmd/stackpier/main.go`：装配 `ssh.NewClient()`、`server.NewRepository(db)`、`server.NewService(...)`，通过 `api.NewRouter` 回调注册服务器路由。
  - `cmd/stackpier/main_test.go`：补充断言 `GET /api/v1/servers` 在鉴权通过后返回 `200 {"data":[],"meta":{"total":0}}`。

- [ ] **步骤 4：运行 `M1` 全量测试、回归与跨平台编译门禁**

  运行：
  ```bash
  go test ./... -v -count=1
  go vet ./...
  go build -o bin/stackpier.exe ./cmd/stackpier
  GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -o bin/stackpier-linux-amd64 ./cmd/stackpier
  rm -rf bin
  ```
  预期：全部测试（含进程内真 SSH Server 与 `M0` 回归）PASS、`go vet` 无告警、Windows 与 `CGO_ENABLED=0` Linux amd64 构建均成功，工作区无残留产物。

- [ ] **步骤 5：Commit**

  ```bash
  git add internal/api cmd/stackpier
  git commit -m "feat(api): 挂载服务器管理与探测路由并完成 M1 全链路集成验收"
  ```

---

## `M1` 完成放行门禁

本计划全部 4 个任务完成后，核对 [验收与测试规范 §3.2](../../acceptance/acceptance-spec.md#32-各里程碑最小必过集合) 中 `M1` 最小必过集合（`M0` 回归 + `AT-03`, `AT-04`, `AT-05`, `AR-02`, `SEC-02`）全部绿灯，即可基于已锁定的正式合同编写 `M2`（7×24 监控采集与历史查询）实现计划。
