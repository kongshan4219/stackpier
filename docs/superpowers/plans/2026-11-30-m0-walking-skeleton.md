# StackPier 后端 `M0`（纯步行骨架）实现计划

> **面向 AI 代理的工作者：** 必需子技能：使用 `subagent-driven-development`（推荐）或 `executing-plans` 逐任务实现此计划。步骤使用复选框（`- [ ]`）语法来跟踪进度。

**目标：** 交付 StackPier 后端里程碑 `M0` 纯步行骨架——初始化 Go 模块、构建二进制同目录 `config.json` 自动创建与校验、上海时区工具、纯 Go SQLite 初始化与嵌入式顺序迁移、`master_key` 单向同步、统一错误模型与 JSON 封包、主密钥 Bearer Token 鉴权中间件、`/api/v1/health` 与 `/api/v1/auth/verify`、优雅退出进程入口及 Windows/Linux 跨平台编译与隔离测试基线（不含任何具体业务模块）。

**架构：** 单 Go 二进制模块化单体，依赖方向严格自上而下（`apperr`/`clock`/`config` → `store` → `auth` → `api` → `cmd/stackpier`），禁止包循环导入。使用 `modernc.org/sqlite` 零 CGO 单写连接持久化，使用标准库 `net/http`（Go 1.22+ 路由）暴露 `/api/v1/*`，全部时间戳统一采用 `Asia/Shanghai` RFC 3339（`+08:00`）。

**技术栈：** Go 1.23+、标准库 `net/http` / `database/sql` / `log/slog` / `crypto/rand` / `crypto/subtle` / `embed` / `time/tzdata`、`modernc.org/sqlite`。

**权威规格（实现者必须对照阅读）：**
- 术语表：[docs/glossary.md](../../glossary.md)
- 产品设计：[docs/product/product-design.md](../../product/product-design.md)（`SYS-01`–`SYS-04`, `NFR-02`, `NFR-03`）
- 系统架构：[docs/architecture/architecture-design.md](../../architecture/architecture-design.md)（§1–§3, §5, §7, §8, `D04`–`D06`）
- API 规范：[docs/spec/api-protocol-spec.md](../../spec/api-protocol-spec.md)（§1–§3, §4.1）
- 数据模型与配置规范：[docs/spec/data-model-spec.md](../../spec/data-model-spec.md)（§1–§2, §3.1）
- 验收与测试规范：[docs/acceptance/acceptance-spec.md](../../acceptance/acceptance-spec.md)（`M0` 门槛：`AT-01`, `AT-02`, `AR-01`, `AR-05`, `SEC-01`）

## 全局约束

- **零业务耦合**：本计划仅构建 `M0` 步行骨架，不得提前创建 `servers` 表、`internal/remote`、`internal/server` 或任何业务模块。
- **平台与构建**：纯 Go 驱动 `modernc.org/sqlite`，零 CGO 依赖；Windows 本地测试与 `CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build` 均必须通过，不得调用宿主机外部命令行工具。
- **配置唯一位置与自动创建**：CLI 运行时只读写可执行文件同目录的 `config.json`（禁止 `-config` 标志与 `STACKPIER_CONFIG` 环境变量；自动化测试仅通过 Go 内部参数传入 `t.TempDir()` 路径）。缺省 `config.json` 时以 `0600` 权限自动创建并生成 32 字节随机十六进制（64 位小写 hex）`master_key` 直接启动；相对 `data_dir` 与 `db_path` 统一相对 `config.json` 所在目录解析。
- **SQLite 参数**：开启 `PRAGMA journal_mode=WAL`、`PRAGMA foreign_keys=ON`、`PRAGMA busy_timeout=5000`，单写连接（`SetMaxOpenConns(1)`、`SetMaxIdleConns(1)`）。
- **主密钥同步与鉴权**：`master_key` 存于 `config.json` 与 SQLite `system_settings` 表，启动时若库内无记录或不一致则以配置文件覆盖 SQLite；除 `GET /api/v1/health` 外，所有 `/api/v1/*` 请求必须携带 `Authorization: Bearer <master_key>`（常量时间比较），否则返回 `401 UNAUTHORIZED`。
- **时间与日志安全**：所有时间戳统一 `Asia/Shanghai` RFC 3339（`+08:00`）；`master_key` 及客户端提交的非法 Token 严禁进入运行日志与错误响应。
- **提交规范**：每个任务完成后按仓库 `AGENTS.md` 创建本地中文 Conventional Commit（无署名行，不自动 push）。

## 审查重点（Review Focus）

1. **自动生成不得静默覆盖损坏配置且不得打印主密钥**：若目标路径存在语法损坏的 `config.json` 或人工清空的 `master_key`，必须报错拒绝启动而非覆盖重写；首次自动创建时日志仅输出配置文件路径，不得包含生成的 `master_key` 明文。（钉入任务 1、任务 4）
2. **显式非法零值被默认值吞掉**：`config.json` 中显式写入 `"probe_timeout_sec": 0`、`"monitor_retention_days": 0` 或 `"master_key": "   "` 必须按非法值报错拒绝启动，不得静默回退默认值。（钉入任务 1）
3. **无系统 `zoneinfo` 环境下上海时区稳定输出**：导入 `_ "time/tzdata"` 并提供固定 `+08:00` 兜底，确保 Windows 本地与极简 Linux 容器均输出合法 `+08:00` RFC 3339 字符串。（钉入任务 1、任务 2）
4. **未注册 `/api/v1/*` 路径绕过鉴权返回 `404`**：鉴权中间件必须拦截除精确 `GET /api/v1/health` 外的全部 `/api/v1/*` 路径（包括不存在路径），缺 Token 或错 Token 均返回 `401 UNAUTHORIZED`。（钉入任务 3）
5. **相对 `data_dir` / `db_path` 随进程 cwd 漂移**：当从任意目录启动进程时，相对路径必须相对 `config.json` 所在目录解析，且测试不得触碰仓库默认目录。（钉入任务 1、任务 4）

---

## 文件结构

| 文件路径 | 操作 | 职责 |
| --- | --- | --- |
| `go.mod` / `go.sum` | 创建 | Go 模块 `github.com/kongshan4219/stackpier` 与 `modernc.org/sqlite` 依赖 |
| `.gitignore` | 修改 | 追加忽略 `/config.json`、`/data/`、`/bin/`、`*.db*`、`*.exe` |
| `internal/clock/clock.go` | 创建 | 统一 `Asia/Shanghai` 时区常量、`Now()` 与 `FormatRFC3339(t)` |
| `internal/clock/clock_test.go` | 创建 | 验证 `+08:00` 输出格式与无系统 tzdata 兼容性 |
| `internal/config/config.go` | 创建 | `DefaultPath()`、`LoadOrCreate(path)`、默认值/严格校验、相对路径解析与 `RedactedString()` |
| `internal/config/config_test.go` | 创建 | 缺省自动创建、64 位随机 hex `master_key`、损坏 JSON/空密钥/显式 0 值拒绝、相对路径解析与脱敏测试 |
| `internal/store/migrations/001_init.sql` | 创建 | `M0` 初始表 `system_settings` |
| `internal/store/sqlite.go` | 创建 | `Open(ctx, dbPath)`、WAL/外键/`busy_timeout`、单写连接、嵌入式顺序迁移、`SyncMasterKey`、`GetSetting` |
| `internal/store/sqlite_test.go` | 创建 | PRAGMA 断言、迁移幂等、`SyncMasterKey` 首次写入/相同不改/不同覆盖、16 goroutine 并发写无 `SQLITE_BUSY` |
| `internal/apperr/errors.go` | 创建 | 零内部依赖的 `AppError` 结构与全部标准错误码常量 |
| `internal/api/response.go` | 创建 | `WriteData`、`WriteList`、`WriteDeleted`、`WriteError`、`DecodeJSON`（1 MiB + `DisallowUnknownFields`） |
| `internal/api/response_test.go` | 创建 | JSON 封包、未知错误脱敏、未知字段拒绝与体积超限测试 |
| `internal/auth/middleware.go` | 创建 | 常量时间 Bearer Token 中间件与 `VerifyHandler` |
| `internal/auth/middleware_test.go` | 创建 | `/api/v1/health` 放行、`/api/v1/auth/verify` 与未知 `/api/v1/*` 拦截、错误 Token 不入日志测试 |
| `internal/api/router.go` | 创建 | `NewRouter` 路由装配（`/api/v1/health`、`/api/v1/auth/verify` 与扩展挂载点） |
| `cmd/stackpier/main.go` | 创建 | `run(ctx, cfgPath, logger, onListen)` 与信号监听优雅退出 |
| `cmd/stackpier/main_test.go` | 创建 | 端到端 Smoke 测试（自动建配置 → 鉴权 → 改主密钥重启同步 → 优雅关闭） |
| `README.md` | 修改 | 补充 `M0` 本地测试、静态检查与跨平台编译验收命令 |

---

### 任务 1：Go 模块、上海时区工具与二进制同目录 JSON 配置加载/自动创建

- **覆盖需求 ID**：`SYS-01`, `NFR-02`, `NFR-03`
- **覆盖验收 ID**：`AT-01`, `AR-05`, `SEC-01`
- **文件**：
  - 创建：`go.mod`、`go.sum`、`internal/clock/clock.go`、`internal/clock/clock_test.go`、`internal/config/config.go`、`internal/config/config_test.go`
  - 修改：`.gitignore`

- [ ] **步骤 1：初始化 Go 模块并追加 `.gitignore` 规则**

  - 运行 `go mod init github.com/kongshan4219/stackpier` 并安装 `modernc.org/sqlite`。
  - 在 `.gitignore` 末尾追加忽略本地运行产物：`/config.json`、`/data/`、`/bin/`、`*.db`、`*.db-wal`、`*.db-shm`、`*.exe`。

- [ ] **步骤 2：编写 `internal/clock/clock_test.go` 与 `internal/config/config_test.go` 失败测试**

  在 `internal/clock/clock_test.go` 中断言：
  - `TestFormatRFC3339_UsesShanghaiOffset`：给定任意 UTC `time.Time`，`clock.FormatRFC3339(t)` 必须以 `+08:00` 结尾且解析回原瞬时时刻相等。

  在 `internal/config/config_test.go` 中断言：
  - `TestLoadOrCreate_CreatesDefaultConfigWhenMissing`：传入 `filepath.Join(t.TempDir(), "config.json")` 不存在时，返回 `created == true`、磁盘文件已创建、生成 64 位小写 hex `MasterKey`、全部默认值对齐 `data-model-spec.md` §1.1、`DataDir` 与 `DBPath` 解析为配置目录内的绝对路径、`RedactedString()` 不包含 `MasterKey` 原文；再次调用同一路径返回 `created == false` 且读回同一个 `MasterKey`。
  - `TestLoadOrCreate_RejectsInvalidConfigsWithoutOverwriting`：覆盖空/纯空白 `master_key`、坏 JSON `{`、显式 `"probe_timeout_sec": 0`、`"monitor_default_interval_sec": 1`、`"monitor_retention_days": 0`、`"max_artifact_size_bytes": 100`、`"task_max_concurrency": 0`、`"task_output_max_bytes": 100`；断言全部返回错误且不覆盖原损坏文件。
  - `TestLoadOrCreate_ResolvesRelativePathsAgainstConfigDir`：配置文件位于 `sub/config.json` 且含 `"data_dir": "./data"` 时，无论当前工作目录在哪，解析后的 `DataDir` 严格等于 `filepath.Join(sub, "data")`，`DBPath` 等于 `filepath.Join(sub, "data", "stackpier.db")`。

- [ ] **步骤 3：运行测试确认失败**

  运行：`go test ./internal/clock/... ./internal/config/... -v`
  预期：FAIL（包或符号尚未定义）。

- [ ] **步骤 4：实现 `internal/clock/clock.go` 与 `internal/config/config.go`**

  - `internal/clock/clock.go`：
    - 导入 `_ "time/tzdata"`，包初始化加载 `time.LoadLocation("Asia/Shanghai")`（失败时保底 `time.FixedZone("CST", 8*3600)`）；
    - 提供 `Location() *time.Location`、`Now() time.Time`、`FormatRFC3339(t time.Time) string`（`t.In(loc).Format(time.RFC3339)`）。
  - `internal/config/config.go`：
    - 定义 `Config` 结构体（JSON tag 严格匹配 `data-model-spec.md` §1.1 的 10 个字段）；
    - `func DefaultPath() (string, error)`：通过 `os.Executable()`（尝试 `filepath.EvalSymlinks`）返回可执行文件同目录下的 `config.json`；
    - `func LoadOrCreate(path string) (Config, bool, error)`：
      - 文件不存在时用 `crypto/rand` 生成 32 字节 hex `master_key` 与默认值，以 `0600` 权限原子写入磁盘，再走同一解析校验链路返回 `(cfg, true, nil)`；
      - 使用指针字段解码 JSON 并启用 `DisallowUnknownFields()`，确保显式 `0`/负数与未知字段均触发校验失败，不静默回退；
      - 校验规则严格对齐 `data-model-spec.md` §1.1；相对 `data_dir` 与 `db_path` 相对 `filepath.Dir(path)` 解析；
    - `func (c Config) RedactedString() string`：固定输出 `master_key=[REDACTED]`。

- [ ] **步骤 5：运行测试确认通过**

  运行：`go test ./internal/clock/... ./internal/config/... -v -count=1`
  预期：PASS。

- [ ] **步骤 6：Commit**

  ```bash
  git add .gitignore go.mod go.sum internal/clock internal/config
  git commit -m "feat(core): 初始化 Go 模块、上海时区工具与 JSON 配置自动创建校验"
  ```

---

### 任务 2：纯 Go SQLite 初始化、嵌入式迁移与 `master_key` 单向同步

- **覆盖需求 ID**：`SYS-02`, `SYS-04`, `NFR-03`
- **覆盖验收 ID**：`AT-01`, `AR-01`
- **文件**：
  - 创建：`internal/store/migrations/001_init.sql`、`internal/store/sqlite.go`、`internal/store/sqlite_test.go`

- [ ] **步骤 1：编写 `internal/store/sqlite_test.go` 失败测试**

  覆盖以下测试函数（全部使用 `t.TempDir()`）：
  - `TestOpen_PragmasMigrationsAndMasterKeySync`：
    - 校验 `PRAGMA journal_mode == "wal"`、`PRAGMA foreign_keys == 1`、`PRAGMA busy_timeout == 5000`；
    - 校验 `schema_migrations` 已登记 `001_init.sql` 且 `applied_at` 带 `+08:00` 偏移；
    - `SyncMasterKey(ctx, db, "key-v1")` 返回 `(true, nil)`，`GetSetting` 读出 `"key-v1"` 且 `updated_at` 带 `+08:00`；
    - 再次 `SyncMasterKey(ctx, db, "key-v1")` 返回 `(false, nil)`（值相同时不更新）；
    - `SyncMasterKey(ctx, db, "key-v2")` 返回 `(true, nil)`，`GetSetting` 读出 `"key-v2"`；
    - 关闭后重新 `Open` 同一路径，迁移幂等不报错。
  - `TestOpen_ConcurrentWritesDoNotTriggerSQLiteBusy`：
    - 启动 16 个 goroutine 并发写 `system_settings`，全部无错误返回（零 `SQLITE_BUSY`）。

- [ ] **步骤 2：运行存储测试确认失败**

  运行：`go test ./internal/store/... -v`
  预期：FAIL（找不到 `internal/store`）。

- [ ] **步骤 3：创建 `internal/store/migrations/001_init.sql` 与 `internal/store/sqlite.go`**

  - `001_init.sql` 仅创建 `system_settings` 表：
    ```sql
    CREATE TABLE IF NOT EXISTS system_settings (
        key        TEXT PRIMARY KEY,
        value      TEXT NOT NULL,
        updated_at TEXT NOT NULL
    );
    ```
  - `internal/store/sqlite.go`：
    - `const SettingKeyMasterKey = "master_key"`；
    - `func Open(ctx context.Context, dbPath string) (*sql.DB, error)`：自动建父目录、`sql.Open("sqlite", dbPath)`、`SetMaxOpenConns(1)`、`SetMaxIdleConns(1)`、应用 3 条 PRAGMA、创建 `schema_migrations` 表、按文件名升序事务化执行 `//go:embed migrations/*.sql`；
    - `func SyncMasterKey(ctx context.Context, db *sql.DB, masterKey string) (bool, error)`；
    - `func GetSetting(ctx context.Context, db *sql.DB, key string) (string, error)`；
    - 所有写入时间戳使用 `clock.FormatRFC3339(clock.Now())`。

- [ ] **步骤 4：运行存储测试确认通过**

  运行：`go test ./internal/store/... -v -count=1`
  预期：PASS。

- [ ] **步骤 5：Commit**

  ```bash
  git add internal/store
  git commit -m "feat(store): 实现纯 Go SQLite 初始化、嵌入式迁移与主密钥同步"
  ```

---

### 任务 3：统一错误模型、API 响应封包、主密钥 Token 鉴权与 `M0` 路由

- **覆盖需求 ID**：`SYS-03`, `NFR-02`
- **覆盖验收 ID**：`AT-02`, `SEC-01`
- **文件**：
  - 创建：`internal/apperr/errors.go`、`internal/api/response.go`、`internal/api/response_test.go`、`internal/auth/middleware.go`、`internal/auth/middleware_test.go`、`internal/api/router.go`

- [ ] **步骤 1：编写 `internal/api/response_test.go` 与 `internal/auth/middleware_test.go` 失败测试**

  - `internal/api/response_test.go`：
    - `WriteData` 输出 `{"data": ...}`、`WriteList` 输出 `{"data": [...], "meta": {"total": N}}`、`WriteDeleted` 输出 `200` + `{"data": {"deleted": true}}`；
    - `WriteError` 对 `*apperr.AppError` 输出对应状态码与 `{"error": {"code": ..., "message": ..., "details": ...}}`；对未知普通 `error` 输出 `500 INTERNAL_ERROR` 且**不泄露**底层错误原文；
    - `DecodeJSON` 拒绝未知字段与超过 1 MiB 的请求体，均返回 `*apperr.AppError`（`VALIDATION_ERROR` 或 `PAYLOAD_TOO_LARGE`）。
  - `internal/auth/middleware_test.go`：
    - 使用 `api.NewRouter("secret-master-key", logger, nil)`；
    - `GET /api/v1/health` 不带 Token 返回 `200` + `{"data":{"status":"ok"}}`；
    - `GET /api/v1/auth/verify` 与任意未注册路径 `GET /api/v1/unknown` 在无 Token、格式错误（如 `Basic xxx`）、错误 Token（`Bearer wrong-token-999`）时均返回 `401` + `{"error":{"code":"UNAUTHORIZED",...}}`；
    - 正确 `Authorization: Bearer secret-master-key` 访问 `GET /api/v1/auth/verify` 返回 `200` + `{"data":{"valid":true}}`；
    - 断言捕获的 `slog` 日志缓冲中既不包含 `secret-master-key`，也不包含 `wrong-token-999`。

- [ ] **步骤 2：运行测试确认失败**

  运行：`go test ./internal/apperr/... ./internal/auth/... ./internal/api/... -v`
  预期：FAIL。

- [ ] **步骤 3：实现 `apperr`、`api/response.go`、`auth/middleware.go` 与 `api/router.go`**

  - `internal/apperr/errors.go`（零内部依赖）：定义 `AppError`、构造函数 `New(status int, code, message string, details any) *AppError` 及 `api-protocol-spec.md` §3.3 全部错误码常量。
  - `internal/api/response.go`：实现 `WriteData`、`WriteList`、`WriteDeleted`、`WriteError`、`DecodeJSON`（`http.MaxBytesReader` 限制 1 MiB；超限返回 `413 PAYLOAD_TOO_LARGE`，解码/未知字段返回 `400 VALIDATION_ERROR`）。
  - `internal/auth/middleware.go`（仅依赖 `apperr` 与标准库，禁止导入 `internal/api`）：
    - `func Middleware(masterKey string, logger *slog.Logger) func(http.Handler) http.Handler`：精确放行 `r.Method == http.MethodGet && r.URL.Path == "/api/v1/health"`；其余请求提取 `Authorization: Bearer <token>` 并用 `subtle.ConstantTimeCompare` 校验；失败记录不含任何 Token 的脱敏日志并写出 `401 UNAUTHORIZED` JSON；
    - `func VerifyHandler(w http.ResponseWriter, r *http.Request)`：返回 `200 {"data":{"valid":true}}`。
  - `internal/api/router.go`：
    - `func NewRouter(masterKey string, logger *slog.Logger, register func(mux *http.ServeMux)) http.Handler`：注册 `GET /api/v1/health`、`GET /api/v1/auth/verify`，若 `register != nil` 调用它以供后续切片挂载业务路由，最外层统一包裹 `auth.Middleware`。

- [ ] **步骤 4：运行测试确认通过**

  运行：`go test ./internal/apperr/... ./internal/auth/... ./internal/api/... -v -count=1`
  预期：PASS。

- [ ] **步骤 5：Commit**

  ```bash
  git add internal/apperr internal/auth internal/api
  git commit -m "feat(auth): 实现统一错误模型、JSON 封包与主密钥 Bearer Token 鉴权基座"
  ```

---

### 任务 4：`cmd/stackpier` 进程入口、优雅退出 Smoke 验收与跨平台构建基线

- **覆盖需求 ID**：`SYS-01`, `SYS-02`, `SYS-03`, `SYS-04`, `NFR-02`, `NFR-03`
- **覆盖验收 ID**：`AT-01`, `AT-02`, `AR-01`, `AR-05`, `SEC-01`
- **文件**：
  - 创建：`cmd/stackpier/main.go`、`cmd/stackpier/main_test.go`
  - 修改：`README.md`

- [ ] **步骤 1：编写 `cmd/stackpier/main_test.go` 端到端 Smoke 失败测试**

  测试 `TestRun_AutoCreatesConfigSyncsMasterKeyAndShutsDownGracefully`：
  1. 在 `t.TempDir()` 中指定尚不存在的 `cfgPath := filepath.Join(dir, "config.json")`，将 `listen_addr` 在二次启动时或通过传入监听覆写机制设为 `127.0.0.1:0`（可通过可选 `listenAddrOverride` 参数或先调用 `config.LoadOrCreate` 验证自动创建再以 `127.0.0.1:0` 启动 HTTP，**同时**单独测一次无配置文件直调 `run` 在 `127.0.0.1:0` 上自动创建配置——例如 `run` 签名接收 `opts` 允许测试覆盖监听地址而不暴露任何 CLI 参数）；
  2. 验证：自动生成的 `config.json` 存在且含 64 位 hex `master_key`；启动日志缓冲包含配置文件路径但**绝不含** `master_key` 明文；
  3. 请求 `/api/v1/health` 返回 `200`；不带 Token 请求 `/api/v1/auth/verify` 返回 `401`；带自动生成的 `Bearer <master_key>` 请求 `/api/v1/auth/verify` 返回 `200`；
  4. 取消 `ctx` 触发优雅退出，断言 `run` 返回 `nil` 且数据库 `system_settings.master_key` 等于自动生成的密钥；
  5. 修改 `config.json` 中的 `master_key` 为新值并二次调用 `run`，验证旧 Token 返回 `401`、新 Token 返回 `200`、SQLite `system_settings.master_key` 已同步更新为新值。

- [ ] **步骤 2：运行 Smoke 测试确认失败**

  运行：`go test ./cmd/stackpier/... -v`
  预期：FAIL。

- [ ] **步骤 3：实现 `cmd/stackpier/main.go`**

  - `main()` 严禁使用 `flag` 或环境变量覆写配置路径，直接通过 `config.DefaultPath()` 定位可执行文件同目录 `config.json`，注册 `signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)` 调用 `run`；
  - 定义 `type runOptions struct { configPath string; listenAddrOverride string; onListen func(addr string) }` 与 `func run(ctx context.Context, opts runOptions, logger *slog.Logger) error`，按架构设计 §3 顺序执行：加载/自动创建配置 → 打印脱敏摘要（仅路径与 `RedactedString()`）→ `store.Open` → `store.SyncMasterKey` → `api.NewRouter` → `net.Listen`（`opts.listenAddrOverride` 非空时优先使用该地址，监听成功后回调 `opts.onListen`）→ 启动 `http.Server`（配置 `ReadHeaderTimeout: 10 * time.Second`）→ 收到 `ctx.Done()` 后 5 秒超时 `Shutdown` 并关闭 DB。

- [ ] **步骤 4：运行 `M0` 全量验收与跨平台编译门禁**

  运行：
  ```bash
  go test ./... -v -count=1
  go vet ./...
  go build -o bin/stackpier.exe ./cmd/stackpier
  GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -o bin/stackpier-linux-amd64 ./cmd/stackpier
  rm -rf bin
  ```
  预期：全部测试 PASS、`go vet` 无告警、Windows 本地构建与 `CGO_ENABLED=0` Linux amd64 交叉编译均退出码 `0`，且工作区无残留 `bin/` 或 `data/`。

- [ ] **步骤 5：更新根目录 `README.md`**

  补充「本地开发与验收命令」小节，写明默认配置文件位置（二进制同目录 `config.json`，首次自动创建）、`go test ./... -count=1`、`go vet ./...` 与 `CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build ./cmd/stackpier`。

- [ ] **步骤 6：Commit**

  ```bash
  git add cmd/stackpier README.md
  git commit -m "feat(app): 完成 M0 步行骨架入口、优雅退出验收与开发命令说明"
  ```

---

## `M0` 完成放行门禁

本计划全部 4 个任务完成后，核对 [验收与测试规范 §3.2](../../acceptance/acceptance-spec.md#32-各里程碑最小必过集合) 中 `M0` 最小必过集合（`AT-01`, `AT-02`, `AR-01`, `AR-05`, `SEC-01`）全部绿灯，即可启动首个业务切片计划 [2026-11-30-m1-server-management.md](2026-11-30-m1-server-management.md)。
