# M6 正式验收记录

2026-12-14，分支 `feat/directory-artifacts`。**通过**。[验收规范 §3.2](acceptance-spec.md#32-各里程碑最小必过集合) 要求的 11 项全部通过。[§4.4](acceptance-spec.md#44-m6-验收标准) 按表格行及独立场景段落拆为 199 项，全部有通过证据。适用既有功能回归通过，本次未发现未解决的阻断级缺陷。

- [被测版本与放行条目](#被测版本与放行条目)
- [环境与复验入口](#环境与复验入口)
- [既有功能与阻断检查](#既有功能与阻断检查)
- [逐项记录](#逐项记录)

## 被测版本与放行条目

被测产品提交为 `930e5e1a66886c50a11fa006c7e058e3e6ab6643`，测试脚本补全至 `76c07a1`。两者之间只修改了测试脚本、夹具和测试说明。行号对应本次验收规范，Git 文件对象为 `929a511d0d30bdf5e96f7613a57c26f5cbe835de`。各条目的完整预期以该版[验收规范 §4.4](acceptance-spec.md#44-m6-验收标准) 为准。下表中的 L 表示规范行号，范围内只计实际场景。

| 条目 | 本次核验内容 | 主要证据所在行 | 判定 |
| --- | --- | --- | --- |
| AT-17 | 保留项拒绝、上传边界、扫描与版本登记、异常恢复 | L245–248、L391、L401–446 | 通过 |
| AT-18 | 四类配置、部署顺序、工作目录、控制限制、五个样例升级 | L190–196、L256–271、L300–358、L470–489 | 通过 |
| AT-19 | 运行数据隔离、两种卸载、重部署、清理边界、卷保留 | L204–208、L352–357、L379–385、L452–462、L484–495 | 通过 |
| AT-20 | Compose 拉取与构建、实际镜像、服务状态、日志和失败保护 | L193–196、L261、L277–294、L314–316、L326–328、L343 | 通过 |
| AT-21 | 新建和重开数据库、旧库原件保护、旧表单和协议退出 | L232–237、L256–259、L277 | 通过 |
| AT-22 | 模板删除条件、同名替换、引用和缺失目录保护 | L245–248、L353、L358、L366–371、L493–506 | 通过 |
| AT-23 | 整机删除预览、受理、进度、重启、回执及跨机隔离 | L208、L245–248、L358、L512–533 | 通过 |
| AR-06 | 上传、发布、首次建立、逐版同步和回执中断 | L249、L300–344、L356–357、L426–446、L470–489 | 通过 |
| AR-07 | 模板与数据库分离备份、索引与关系重建、历史清理中断 | L232–237、L352–357、L366–385、L426–432 | 通过 |
| AR-08 | 同资源互斥、并发上限、任务和恢复引用 | L354–357、L391–395、L453、L516–518 | 通过 |
| SEC-06 | 路径和归属、非 root 与 sudo、脱敏、服务器数据隔离 | L250、L277–294、L324–344、L401–446、L470–489、L512–533 | 通过 |

本轮新增修复涉及同名上传回滚。备份缺失、备份改写或工作目录出现外来文件时，旧实现会在确认整组文件是否可恢复前移动部分内容。三个用例先复现失败，修复后连同目录替换、锁和损坏记录共六组均通过。现在[回滚前核对](../../internal/artifact/upload.go#L568)工作区、备份、暂存目录和移动记录，无法确认就保留现场。此前[中断复验](m6-retry-verification.md)修复的五个阻断问题也已在本版验证通过，见 L305、L310、L312、L487、L524。

## 环境与复验入口

本轮从独立目录、全新配置和临时 SQLite 启动。升级、损坏、备份和重启场景只操作各自夹具。开发机为 Windows amd64，Go 1.26.0、Node.js 26.13.0、npm 11.20.0。浏览器使用 Chrome，从嵌入控制台的程序访问同源 API。Compose 命令回放使用独立离线解析器，真实构建在目标机执行。

### 自动化与构建

| 入口 | 实测结果 |
| --- | --- |
| `go test ./... -count=1`、`go test -race ./... -count=1`、`go test -tags webui ./... -count=1` | 三轮都用 `-json` 留存事件。每轮 14 个有测试的包、515 个顶层用例通过，零失败、无竞态报告。带标签的一轮使用导出源码及已构建的控制台。 |
| `go vet ./...`、`go test -run '^TestM6AdmissionPinsVersionAndConfig$' -count=15 ./internal/api` | 静态检查和 15 次部署受理回归均通过。 |
| Linux 补测 | Windows 跳过两个顶层用例和一个子用例。分别将 artifact、config、store 的测试程序交叉编译后在 A 以 `nobody` 运行。含子用例分别通过 65、2、1 项，零跳过，临时目录已清除。覆盖 `TestTemplatePOSIXScan`、`TestOpen_TightensDirectoryAndFilePermissions` 及 `TestLoadOrCreate_RejectsPathAndDirectoryErrors/unreadable_config_file_permission_error`。 |
| [模板故障注入](../../scripts/test-project-boundaries.py) | 从仓库根运行 `python scripts/test-project-boundaries.py`。Go 临时 overlay 在获取互斥权后、正式发布前插入检查点，带竞态检测运行。覆盖 16 种资源冲突、8 次快照变动及 5 次预览失效，生产程序无注入代码。 |
| 在 `web/` 执行 `npm test` 和 `npm run build` | 13 个文件的 75 个测试通过，TypeScript 检查和 Vite 生产构建成功。 |
| [备份与回滚](https://github.com/kongshan4219/stackpier/blob/v0.3.3/scripts/test-project-backup.py)、[离线安装](../../scripts/test-install-offline.sh)、[模拟发布](../../scripts/test-publish.sh) | 分别执行 Python 备份脚本、两个 Bash 离线脚本。默认及独立模板目录均未被备份恢复覆盖。安装检查通过，模拟发布 16/16。双机夹具的 [4 项离线自测](../../web/test/test_live_lifecycle.py) 通过。 |

默认 `go build ./cmd/stackpier` 在 Windows 与 `CGO_ENABLED=0 GOOS=linux GOARCH=amd64` 两种环境均成功，输出指定到临时目录。交付程序另在导出源码中放入 `web/dist`，使用 `CGO_ENABLED=0`、`-tags webui -trimpath -ldflags="-s -w"` 构建。以下文件保存在本机 `bin/m6-930e5e1/`，不随 Git 提交。

| 文件 | SHA-256 |
| --- | --- |
| `windows/stackpier.exe` | `74ee1297b1b6194086c7be8025d65a6777d42576c00246cc66e2573d00d0213d` |
| `linux/stackpier-linux-amd64` | `a00479ce4608bf102b33af573d3e3f27af3db72339d7f995050ea3e27c7cb9f0` |

### 打包版与实机

从 `web/` 运行 `uv run --offline --with playwright --with asyncssh python -B test/<脚本>.py`，按[浏览器验收手册](../../web/test/README.md)设置环境。下文使用文件名或表中简称加函数名定位观察点。使用 `STACKPIER_TEST_BINARY` 时在独立目录中运行程序副本。回环场景通过真实 HTTP、SSH 和 SFTP 通信，systemd 和 Docker 故障由隔离夹具产生。模拟换机、丢回执及强制结束进程均未破坏实机服务。

| 入口 | 范围与实际结果 |
| --- | --- |
| [browser-templates](../../web/test/browser-templates.py)、[browser-projects](../../web/test/browser-projects.py) | 选择目录、错误提示、取消与确认、流式上传、操作进度、模板详情和删除。 |
| [browser-binary](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/browser-binary.py)、[browser-compose](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/browser-compose.py) | 三类 systemd 与 Compose 的页面、API、受理、运行控制、故障、卸载和日志。 |
| [recovery](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-recovery.py)、[concurrency](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-concurrency.py) | 强制中断、重启、分阶段故障、排队、清理与整机删除重试。 |
| [boundaries](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-boundaries.py)、[publication](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-publication.py) | 五组跨资源场景和六组发布场景均通过。清空 `M6_CASE` 后执行全部。 |
| [browser-trust](../../web/test/browser-trust.py) | 默认、`--api-confirm`、`--monitor-offline` 三种运行均通过。关闭回环 SSH 后 14.5 秒观测到管理端和页面均离线。 |
| [live](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/live-lifecycle.py) | 加 `--authorized-vms`。开发机运行临时管理端，A 为 `192.168.5.211`，B 为 `192.168.5.213`。使用脚本内生成的独立名称和目录。 |

- 双机完整运行 `spm625820bfcea` 使用相同产品源码构建的嵌入版，未设置 `M6_ONLY`。两台分别有实际运行的实例，断开 B 仅影响测试转发。五个样例分别读取新版和旧版的运行输出，另核对混合 Compose、镜像与卷归属、超时、同址重建和删除重试。
- `M6_ONLY=sudo` 使用 Windows 交付程序副本复跑 `spm6c14392906b`。确认非 root 登录、最小范围 sudo、服务用户、暂存清理、身份链接和挂载边界。已检查两台机器的测试目录、单元及 Docker 资源，临时账号、密钥和 sudo 规则均已移除。
- Linux 交付程序在 A 的独立临时目录启动。校验 SHA-256 后实测首页、JS、CSS、健康、未授权 401 及授权后模板列表。临时进程正常退出且目录移除，原有 `8080` 服务健康检查为 200。
- 本记录仅确认 M6 验收结果。未合并、推送、发布版本或替换现有服务。

## 既有功能与阻断检查

| 核对范围 | 结论与依据 |
| --- | --- |
| 服务器管理、SSH 与指纹 | 通过。密码、带口令私钥、指纹不符阻止操作和明确重信见 [SSH 客户端测试](../../internal/remote/ssh/client_test.go)、browser-trust 与 L475。 |
| 监控与历史 | 通过。[采集和清理用例](../../internal/monitor/service_test.go)覆盖增量采集、退避及过期边界，实测页面离线反馈，删除后迟到写回不污染同址新机。 |
| 任务队列、互斥和恢复 | 通过。L300–357、L391–395、L516–525 同时核对任务终态、SQLite 引用、远端文件和页面。 |
| 四类运行控制及独立卷管理 | 通过。browser-binary、browser-compose 和 live 核对启停、重启、触发和两种卸载。独立删卷复查归属、角色与占用，实机验证卸载保卷及后续独立删除。 |
| 鉴权与脱敏 | 通过。[鉴权中间件](../../internal/auth/middleware_test.go)、API 鉴权回归与同源浏览器验证健康接口、缺失和错误 Bearer 凭据。检查错误、任务、日志、历史和跨实例隔离，未见测试密钥或环境值泄露。 |
| 受管边界 | 通过。L245–250、L405–412、L470–489、L512–533 核对越界拒绝、身份、主机指纹、Engine、挂载与跨机资源隔离。未观察到误停、误删或越权接管。 |
| 构建与旧流程 | 通过。AR-05 两种构建完成。生产 Go 代码检索未发现 CGO 或通过 `os/exec` 调用宿主机 ssh、rsync 的路径。AT-21 对已退出的单文件、内联及映射接口检查拒绝行为，旧版操作手册未用作 M6 测试入口。 |

## 逐项记录

共 21 组、199 项。行号指向[验收规范 §4.4](acceptance-spec.md#44-m6-验收标准) 的完整操作和预期，版本号 v1、v2 等表示各对应场景的登记顺序。测试名称链接到复验入口。

- [五个样例与混合 Compose](#五个样例与混合-compose)、[两台目标机交叉验证](#两台目标机交叉验证)、[数据库启动与模板恢复](#数据库启动与模板恢复)、[结构化错误](#结构化错误)、[模板选择与配置](#模板选择与配置)、[Compose 项目运行](#compose-项目运行)、[部署与恢复](#部署与恢复)
- [发布失败](#发布失败)、[同步与发布记录](#同步与发布记录)、[模板与版本引用](#模板与版本引用)、[部署关系核实](#部署关系核实)、[历史清理中断](#历史清理中断)、[并发和排队](#并发和排队)
- [目录上传与扫描](#目录上传与扫描)、[快照发布中断](#快照发布中断)、[上传替换中断](#上传替换中断)、[草稿与卸载](#草稿与卸载)、[实例身份](#实例身份)、[目标机目录](#目标机目录)、[模板删除保护](#模板删除保护)、[彻底删除服务器](#彻底删除服务器)

### 五个样例与混合 Compose

| 规范行 | 操作或条件 | 观察结果与证据 | 判定 |
| --- | --- | --- | --- |
| L190 | `binary/` | [`live.samples`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/live-lifecycle.py#L383) 用 heartbeat.sh 创建二进制服务，日志依次读出 smoke-v1、smoke-v2，同版、保留数据重部署和完全卸载通过。 | 通过 |
| L191 | `systemd-service/` | [`live.samples`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/live-lifecycle.py#L383) 以 /bin/sh ./start.sh 运行常驻服务，两版服务日志均符合标记，验证两种卸载及原地部署。 | 通过 |
| L192 | `systemd-timer/` | [`live.samples`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/live-lifecycle.py#L383) 以 /bin/sh ./run.sh 运行定时任务，两版均有对应输出。停用后手动触发增加一条记录，原地部署和完全卸载通过。 | 通过 |
| L193 | `docker-compose/` | [`live.samples`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/live-lifecycle.py#L383) 用 compose.yaml 直接调用镜像，容器日志分别读到挂载文件的两版内容，同版和两种卸载均通过。 | 通过 |
| L194 | `dockerfile/` | [`live.samples`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/live-lifecycle.py#L383) 在副本补充 build 声明，两次目标机构建后容器日志分别读到两版镜像内文件，保留数据重部署和完全卸载通过。 | 通过 |
| L196 | 同一 Compose 项目混用镜像与构建 | [`live.samples`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/live-lifecycle.py#L383) 混合 built 与 heartbeat，分别读到 smoke-v3，Docker inspect 的镜像 ID 与 release.json 逐服务相同，状态均为 running。 | 通过 |

### 两台目标机交叉验证

| 规范行 | 操作或条件 | 观察结果与证据 | 判定 |
| --- | --- | --- | --- |
| L204 | 保持两台在线，检查历史清理范围 | [`live.cross`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/live-lifecycle.py#L290) 在 A 使用 v2、B 使用 v4、最新 v5 时只清 v1 正文。五份原始清单逐字节核对。 | 通过 |
| L205 | 只升级或卸载 A 上的实例 | [`live.retained_pair`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/live-lifecycle.py#L210) 两机同标识分别写入不同内容，A 保留数据卸载并部署 v5，B 仍停在 v4，分别读回原内容。 | 通过 |
| L206 | 停止 B 上的实例，再将 A 升级到 v5 | [`live.cross`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/live-lifecycle.py#L290) 停止 B 后 A 升至 v5，可回收版本只到 v3。B 的停止记录继续阻止模板删除。 | 通过 |
| L207 | 使 B 离线 | [`live.cross`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/live-lifecycle.py#L290) 只断开 B 的测试转发，清理 deferred，边界为空，全部历史未动。恢复连接后重新探测。 | 通过 |
| L208 | 彻底删除服务器 A | [`live.cross`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/live-lifecycle.py#L290) 删除 A 后原 ID 返回 404，B 仍运行并保护模板。同址登记产生新 ID，[`deletion_isolation_test.go`](../../internal/server/deletion_isolation_test.go) 另核对数据库隔离。 | 通过 |

### 数据库启动与模板恢复

| 规范行 | 操作或条件 | 观察结果与证据 | 判定 |
| --- | --- | --- | --- |
| L232 | 分别使用默认和独立的 `db_path`，主库和对应遗留文件均不存在，另测已有存储锁文件但未被占用 | [`TestM6StartupStorageMatrix`](../../cmd/stackpier/storage_matrix_test.go#L58) 两种路径分别测试空目录、空闲锁和占用锁。新建基线符合 M6 结构版本 3，重开可读原记录。 | 通过 |
| L233 | 兼容 M6 库带有尚未写回主库的已提交 WAL 数据 | [`TestM6BaselineReopensWithCommittedWAL`](../../internal/store/generation_test.go#L88) 重开时保留 WAL 中已提交的数据。 | 通过 |
| L234 | M5 或更早库、其他 SQLite 库、非数据库文件、代际不符、结构版本过高 | [`TestM6StartupStorageMatrix`](../../cmd/stackpier/storage_matrix_test.go#L58) 两种路径拒绝旧库、外来库、非库、错误代际和过高版本，启动前后原件清单、内容及权限相同。 | 通过 |
| L235 | 零字节文件、截断损坏、缺少必需结构，另测首次建库事务提交前中断后遗留不完整库 | [`TestM6StartupStorageMatrix`](../../cmd/stackpier/storage_matrix_test.go#L58) 拒绝空、损坏、结构缺失和建库未提交的原件，不自动补建。完整提交可重开。 | 通过 |
| L236 | 主库缺失，分别仅保留同路径的 `-wal`、`-shm` 或 `-journal` | [`TestM6StartupStorageMatrix`](../../cmd/stackpier/storage_matrix_test.go#L58) 独存 WAL、SHM 或 journal 均阻止新建，原辅助文件保持不变。 | 通过 |
| L237 | 在默认和独立 `artifact_dir` 预置合法的多版历史、未登记目录和旧版单文件，再启用全新库 | [`TestM6FreshDatabasePreservesExistingProjects`](../../cmd/stackpier/storage_matrix_test.go#L184) 两个模板根目录均只补合法索引，原单文件和未登记目录保留，重启后限制仍在。 | 通过 |

### 结构化错误

| 规范行 | 操作或条件 | 观察结果与证据 | 判定 |
| --- | --- | --- | --- |
| L245 | `AT-17`、`AT-22`、`AT-23` 分别预检查锁定模板上传、有引用的模板删除和有在途任务的整机删除 | [`browser-templates`](../../web/test/browser-templates.py) 锁定上传，[`boundaries.permissions`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-boundaries.py#L222) 在部署中打开服务器及引用模板删除框。预览 200，逐项有原因和提示，无凭据，确认不可用。 | 通过 |
| L246 | `AT-18`、`AT-19` 分别制造运行数据冲突和预览 SSH 超时 | [`browser-binary`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/browser-binary.py) 运行数据冲突返回结构化路径和版本，[`TestM6ProjectDeadlines`](../../internal/api/project_deadlines_test.go#L103) 超时返回 504，均不能取得部署凭据或新增任务。 | 通过 |
| L247 | `AT-17` 直接提交包含 `config/version.json` 的目录，另测缺少覆盖确认及超限 | [`browser-templates.check_api`](../../web/test/browser-templates.py#L37) 核对嵌套保留名、未确认和超限的 400/400/413，逐路径比对旧目录。 | 通过 |
| L248 | `AT-17`、`AT-18`、`AT-22`、`AT-23` 预览通过后改变版本或操作范围再提交 | [`browser-templates`](../../web/test/browser-templates.py)、[`concurrency`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-concurrency.py)、[`publication.editor`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-publication.py#L135)、[`browser-binary`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/browser-binary.py) 分别实测上传、模板删除、部署与整机删除。预览后改变范围，提交 409，旧确认清空，无自动重放。 | 通过 |
| L249 | `AT-18`、`AR-06` 任务受理后发现新增的未确认删除项，另测后台 Compose 服务执行失败 | [`browser-binary`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/browser-binary.py) 在 verify 阶段新增未确认文件后任务失败，错误详情含路径、版本和重做预览动作，新增文件仍在。[`browser-compose`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/browser-compose.py) 的 build 故障指出 api 服务和失败阶段。 | 通过 |
| L250 | `SEC-06` 在请求和执行环境中使用测试凭据，变更提示文案并模拟未知原因 | [`publication.observations`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-publication.py#L227) 模拟改变文案及未知原因，两次点击只发两次请求且显示提示。[`publication`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-publication.py)、[`browser-compose`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/browser-compose.py)、[`live.permissions`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/live-lifecycle.py#L663) 核对错误、任务及日志脱敏。 | 通过 |

### 模板选择与配置

| 规范行 | 操作或条件 | 观察结果与证据 | 判定 |
| --- | --- | --- | --- |
| L256 | 按四类配置协议分别创建工作负载，包含仅传必填项的请求 | [`TestM6ProjectForms`](../../internal/api/project_forms_test.go#L23) 四类必填配置均可创建，返回 201，字段按类型保存，无部署任务。 | 通过 |
| L257 | 省略可选运行配置，另测显式设置 `persistent: false`、期望停止或停用 | [`TestM6ProjectForms`](../../internal/api/project_forms_test.go#L23) 核对默认工作目录、重启策略和补跑开关，显式关闭补跑、停止和停用按输入保存。 | 通过 |
| L258 | 提交别名 `spec`、`env`、旧单文件、内联内容、文件映射、指定版本、未知或其他类型字段，另测空补丁和显式 `null` | [`TestM6ProjectForms`](../../internal/api/project_forms_test.go#L23) 与 [`TestM6FormerProjectRoutes`](../../internal/api/project_forms_test.go#L10) 拒绝别名、旧字段、跨类型字段、指定版本、空补丁与 null，原配置及修订不变。 | 通过 |
| L259 | 普通 `PATCH` 仅改名称，再分别提交完整 `spec_json`、仅含一个新键的 `env_json` 和 `env_json: {}` | [`TestM6ProjectForms`](../../internal/api/project_forms_test.go#L23) 部分更新名称保留未提交字段，提交对象整体替换，空环境清空旧值，缺必填项原子拒绝。 | 通过 |
| L260 | 新建或给草稿换模板，包含未登记首版和目录缺失的模板 | [`publication.editor`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-publication.py#L135) 未登记和缺目录选项禁用且 API 拒绝。表单内扫描后刷新并选中刚登记的模板。 | 通过 |
| L261 | 用同一模板部署两个标识不同、使用 Docker 卷的 Compose 工作负载，再用 `project_name` 代替模板引用提交 | [`live.compose_context`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/live-lifecycle.py#L590) 同一模板注册两个独立 ID，任务按 ID 查终态，卷挂载项目名与各自 slug 相符。仅传 project_name 返回 400。 | 通过 |
| L262 | 已有登记版，目录正常，分别测试有未登记修改和模板锁定 | [`publication.editor`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-publication.py#L135) 修改未登记和锁定时仍可选择，程序下拉仅含已登记 app，锁定无立即扫描入口。 | 通过 |
| L263 | 草稿改选另一可用模板，再尝试修改服务器、标识或类型 | [`TestM6ProjectForms`](../../internal/api/project_forms_test.go#L23) 四类草稿能改模板，服务器、标识和类型不能改。只读检查未建立实例。 | 通过 |
| L264 | 首次部署写入部分文件后失败，另测首次部署成功 | [`TestM6ProjectForms`](../../internal/api/project_forms_test.go#L23) 与 [`browser-binary`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/browser-binary.py) 分别验证首次写入失败和成功，模板固定，名称和运行配置仍可编辑。 | 通过 |
| L265 | 草稿从 A 改选 B，分别取消、确认后放弃编辑、确认后保存 | [`project-editor.test.tsx`](../../web/test/frontend/project-editor.test.tsx) 验证四类草稿取消、更换、重填。[`browser-binary`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/browser-binary.py) 放弃编辑后原模板和环境仍在，保存后新模板不继承旧值。 | 通过 |
| L266 | 草稿换模板只提交新 `template_name`，再补齐新 `spec_json`，分别省略和重新填写环境变量 | [`TestM6ProjectForms`](../../internal/api/project_forms_test.go#L23) 换模板未给完整 spec_json 时修订保持不变。省略 env_json 为空对象，重填则使用新值。 | 通过 |
| L267 | 在 v1 打开表单，保存前登记 v2 | [`browser-binary`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/browser-binary.py) 复核提交时新版有效的提示，[`publication.editor`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-publication.py#L135) 移除入口或目录变文件均保留输入、标明路径，保存后再移除入口不能受理。 | 通过 |
| L268 | 从目录树和搜索结果选取无扩展名程序、`compose.prod.yaml` 及其他文件名 | [`browser-projects`](../../web/test/browser-projects.py)、[`project-editor.test.tsx`](../../web/test/frontend/project-editor.test.tsx) 核对树、搜索和非推荐文件，API 拒绝目录入口及越界工作目录。 | 通过 |
| L269 | 三类 systemd 负载分别使用默认目录和子目录，另核对 Compose 服务 | [`live.working_dirs`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/live-lifecycle.py#L535) 三类各跑根目录和 backend/，核对单元、journal 与 API 日志。[`live.compose_context`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/live-lifecycle.py#L590) 另查镜像与 Compose 指定工作目录。 | 通过 |
| L270 | 自定义服务和定时任务分别执行直接命令和显式 Shell 命令 | [`live.working_dirs`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/live-lifecycle.py#L535) 服务及定时器各跑直接命令和显式 Shell，核对 ExecStart 原文和实际输出。不存在的参数及环境路径不参与清单校验。 | 通过 |
| L271 | v1 运行中，登记 v2 后修改环境变量，分别启动、重启、部署，再仅修改配置并部署 | [`browser-binary`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/browser-binary.py) 编辑后显示配置待部署，启停和重启仍用原发布与环境。升级及同版重新部署后文件和修订对应最新确认。 | 通过 |

### Compose 项目运行

| 规范行 | 操作或条件 | 观察结果与证据 | 判定 |
| --- | --- | --- | --- |
| L277 | 使用四类表单，另给 Dockerfile 样例副本添加含 `build: .` 的 Compose 文件 | [`TestM6ComposeProject`](../../internal/api/compose_project_test.go#L10) 与表单测试拒绝独立 dockerfile 类型、旧拉取字段和内联配置。[`live.samples`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/live-lifecycle.py#L383) 通过 Compose 声明 build。 | 通过 |
| L278 | 同一项目混用 `image`、`build` 和同时声明二者的服务，重复部署同一版 | [`live.compose_context`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/live-lifecycle.py#L590) 实测混合项目两次部署的镜像与标签。[`publication.compose`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-publication.py#L312) 检查两项 build 每次执行，镜像服务分别走默认 missing、never、missing、always。 | 通过 |
| L279 | Compose 位于子目录，使用 `../backend`、自定义 Dockerfile、忽略项、运行数据，另测绝对路径、远程上下文和越界 | [`live.compose_context`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/live-lifecycle.py#L590) 子目录 ../backend、Custom、.dockerignore 实机构建。容器内有证明文件，无忽略项或运行数据。driver 及 API 另验越界拒绝。 | 通过 |
| L280 | 旧容器挂载 `./config`，分别使拉取、构建、停容器和同步失败 | [`browser-compose`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/browser-compose.py) 在有 bind 的旧项目注入 pull、build、stop、sync 失败，前三类保留正式文件，同步失败容器停止。无变更只执行镜像准备和 up。 | 通过 |
| L281 | 项目 `.env`、平台和 SSH 会话含同名变量 | [`browser-compose`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/browser-compose.py) 同时设置管理机、模拟 SSH 会话、项目和平台 TAG，实际 Compose config 解析为平台值，CLI 只继承 PATH。[`live.compose_context`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/live-lifecycle.py#L590) 检查容器仅收到显式变量。 | 通过 |
| L282 | 绑定挂载涉及成品、独立运行数据、外部路径及缺失来源 | [`publication.compose`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-publication.py#L312) 核对短语法、越界、已交付目录内缺失和独立目录。[`browser-compose`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/browser-compose.py) 验证 create_host_path、外部缺失和挂载变化。[`live.deletion`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/live-lifecycle.py#L759) 核实两种卸载保卷和外部文件。 | 通过 |
| L283 | 多服务项目整体部署、启停、卸载及按服务查看 | [`live.samples`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/live-lifecycle.py#L383) 逐服务核对镜像、运行与日志。[`browser-compose`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/browser-compose.py) 核对项目级启停、重启和卸载，拒绝单服务控制。 | 通过 |
| L284 | 按详情协议查询含两个 `api` 副本的项目，分别让其中一个不健康、退出 | [`browser-compose`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/browser-compose.py) 核对两副本的健康状态、未配置、未知、运行时退出码及退出码 0，Chrome 各行与 API 对应。 | 通过 |
| L285 | 在依赖显式要求 `service_completed_successfully` 和未声明完成条件两种情况下令容器以 `0` 退出 | [`browser-compose`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/browser-compose.py) 前置迁移退出 0 标记已完成，普通容器相同退出码仅显示退出。 | 通过 |
| L286 | 有成功观测后使服务器离线，再次请求详情 | [`TestM6ComposeOfflineAndReplicaDetails`](../../internal/api/compose_project_test.go#L47) 和 [`browser-compose`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/browser-compose.py) 观测失败后服务列表为空值、旧表格消失，保留最近观测时间。 | 通过 |
| L287 | 同一 Engine 上两个项目均有 `api`，分别查询全部日志与 `service=api`，再切回全部 | [`live.compose_bounds`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/live-lifecycle.py#L439) 同一 Engine 两个 api 项目的日志相互隔离，[`browser-compose`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/browser-compose.py) 从全部切换单服务再切回。 | 通过 |
| L288 | 测试 `service` 为空、重复、服务不在项目内及非 Compose 负载携带该参数，另测归属无法核实、向控制动作指定服务或容器 | [`browser-compose`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/browser-compose.py) 空值、重复、项目外服务以及单服务或单容器控制均返回 400，归属不明拒读。[`browser-binary`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/browser-binary.py) 非 Compose 过滤返回 400。 | 通过 |
| L289 | 每个副本均写入超过 200 行的可区分日志，测试省略 `lines`、1、2000、越界、重复和超长输出 | [`live.compose_bounds`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/live-lifecycle.py#L439) 两副本各输出 2100 行，复核默认值、1、2000、合并 512 KiB 上限和脱敏。API 拒绝越界和重复参数。 | 通过 |
| L290 | 多服务项目含健康检查、无健康检查的服务和 `service_completed_successfully` 迁移依赖 | [`browser-compose`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/browser-compose.py) 迁移依赖完成后可发布，退出 17 时 readiness 失败，旧回执不变，仍可读日志。 | 通过 |
| L291 | 运行模式分别使用默认和自定义等待值，令前置准备耗时超过等待值，再测试就绪超时 | [`TestM6ProjectDeadlines`](../../internal/api/project_deadlines_test.go#L103) 分阶段核对时限，[`live.compose_bounds`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/live-lifecycle.py#L439) 设 3 秒等待，超时后实际转健康，任务和部署版未被改写。 | 通过 |
| L292 | 模拟部署准备耗时 1790 秒，再分别测试准备超时和自定义部署时限 | [`TestM6ProjectDeadlines`](../../internal/api/project_deadlines_test.go#L103) 用虚拟时钟分开计时，覆盖长传输、镜像准备、默认及自定义等待、停止模式和普通控制。 | 通过 |
| L293 | 期望停止，分别测试首次部署和已有运行容器且文件无变化 | [`publication.compose`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-publication.py#L312) 首次停止部署使用 --no-start，无等待，全部 created。[`browser-compose`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/browser-compose.py) 对运行项目先停再创建，普通 start 无镜像准备。 | 通过 |
| L294 | 两种部署模式均移除一个旧服务，另测清理对象超出预览或归属不明 | [`browser-compose`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/browser-compose.py) 运行模式移除 db 并保留卷，[`publication.compose`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-publication.py#L312) 停止模式在发布前新增 db-2，阻止 up。排除后只移除已确认的 db-1。 | 通过 |

### 部署与恢复

| 规范行 | 操作或条件 | 观察结果与证据 | 判定 |
| --- | --- | --- | --- |
| L300 | 首次部署、升级、同版、保留数据卸载后重新部署和中断恢复，分别只请求预览 | [`publication.observations`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-publication.py#L227) 五种预览逐次对照目录、任务数、SSH 操作与运行状态，仅 inspect。[`publication.compose`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-publication.py#L312) 检查预览无构建和拉取。 | 通过 |
| L301 | 上次发布 v1、已同步 v2，预览到 v4。v3 新增文件，v4 删除该文件 | [`publication.sequence`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-publication.py#L526) 核对成功 v1、同步 v2、目标 v4、配置修订 2 及待部署提示，序列 v2 → v3 → v4，新增 1、删除 1。 | 通过 |
| L302 | 中间版与独立运行数据冲突，另测目标机无法核实 | [`browser-binary`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/browser-binary.py) 与 [`live.retained_pair`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/live-lifecycle.py#L210) 对中间版路径冲突拒发凭据，明确指出版本和路径。[`TestM6ProjectDeadlines`](../../internal/api/project_deadlines_test.go#L103) 核对 SSH 超时。 | 通过 |
| L303 | 直接请求部署，缺少凭据、跨实例使用凭据或额外指定目标版本、删除路径 | [`publication.sequence`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-publication.py#L526) 缺部署凭据、跨实例、指定目标版或删除路径均 400 且零任务，正确确认后 202 并按 ID 查询。 | 通过 |
| L304 | 预览后更换草稿模板、登记新版或保存新配置，另测任务受理后再变化 | [`publication.editor`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-publication.py#L135) 模板、版本和配置变更分别使确认失效，旧请求零任务。[`concurrency`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-concurrency.py) 与 [`TestM6AdmissionPinsVersionAndConfig`](../../internal/api/binary_project_test.go#L132) 复核受理后固定输入。 | 通过 |
| L305 | v1 升至 v4，v3 缺档、快照损坏或首次占用独立运行路径 | [`recovery`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-recovery.py) 缺 v3 报 .history 下实际 v3 目录。[`TestDeploymentChainLocatesDamagedIntermediateVersion`](../../internal/artifact/projects_test.go#L44) 拒绝损坏正文及错误清单。[`publication.sequence`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-publication.py#L526) 只在中间版出现运行路径冲突即拒绝，缺最终入口的中间版可跨越。 | 通过 |
| L306 | 首次部署、跨版升级及同版部署，记录传输文件和同步顺序 | [`publication.sequence`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-publication.py#L526) 逐次读取暂存文件，首次仅 v1，升级仅传 v3 临时文件，空目录及删除无正文，最终不留中间项。 | 通过 |
| L307 | 二进制或 systemd 常驻服务运行中，分别在传输、停服和最终启动时注入失败 | [`publication.publication`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-publication.py#L35) 对二进制与自定义服务分别破坏传输校验、停服、启动。前两者旧文件及服务仍在，跨版仅停一次，失败日志可查。 | 通过 |
| L308 | 在预检查前或传输期间触发定时任务，另测同步期间触发 | [`browser-binary`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/browser-binary.py) 预检及传输校验期间作业运行即拒绝，暂停竞争恢复原状态。同步期间计划关闭、手动调用 409，触发数不变。 | 通过 |
| L309 | 同版重新部署，受管文件等长修改且时间不变，另测文件或目录缺失、类型异常 | [`publication.sequence`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-publication.py#L526) 等长改写后恢复时间戳仍识别异常，类型变化阻止写入，缺失可修复，独立数据不变。[`recovery`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-recovery.py) 另验目录。 | 通过 |
| L310 | 预览列出 `static/upload.jpg` 待删除，确认后分别测试自行消失、另增文件或新出现异常覆盖项 | [`recovery`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-recovery.py) 分别在 pause、stop、sync 让已确认项消失，可继续发布。[`browser-binary`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/browser-binary.py) 新增未确认项后保留现场并恢复服务或定时计划。 | 通过 |
| L311 | 已部署 v1、已同步 v2，写入 v3 时断线。另测首次部署及同版修复中断 | [`publication.interruption`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-publication.py#L459)、[`publication.publication`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-publication.py#L35) 覆盖发布 v1 同步 v2 写 v3 失败、首次、同版及定时器，页面和 API 限制一致，保留查看、停止和修复入口。 | 通过 |
| L312 | 重启管理端，再次部署恢复，分别测试重试失败和成功 | [`recovery`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-recovery.py) 与 [`concurrency`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-concurrency.py) 重启后保留计划及依赖，重试中断继续受限，再次恢复时跳过一致文件，完成后释放引用。 | 通过 |
| L313 | 从 v1 升至 v3，分别在 v2 清单原子替换前后断线 | [`recovery`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-recovery.py) 在 version.json 原子替换前后分别中断，对照任务 ID、清单和文件，均未将中间版记为成功发布。 | 通过 |
| L314 | 上次发布为 v1，文件同步至 v3 后让容器启动失败 | [`publication.compose`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-publication.py#L312) 跨两版同步后 up 失败，新文件版本可见且发布仍为旧版。[`browser-compose`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/browser-compose.py) 页面展示两个版本，核对容器现场。 | 通过 |
| L315 | 在目标机写入成功发布记录后丢弃 SSH 回执，另测管理机提交失败 | [`publication.publication`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-publication.py#L35) 及 [`publication.compose`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-publication.py#L312) 对四类负载 四类注入本地终态提交失败，核对并补记，无重复发布。[`publication.interruption`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-publication.py#L459) 在远端发布后杀进程，重启后 TASK_INTERRUPTED 不改写。 | 通过 |
| L316 | 同版部署只留下旧任务的成功记录，另测配置修订不符、无法回读 | [`publication.observations`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-publication.py#L227) 分别单改任务 ID、修订号，服务虽运行仍受限并保留恢复引用。恢复准确回执后只读补记。[`browser-binary`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/browser-binary.py) 另测断线。 | 通过 |

### 发布失败

| 规范行 | 操作或条件 | 观察结果与证据 | 判定 |
| --- | --- | --- | --- |
| L324 | 二进制及 systemd 常驻服务分别在写环境文件、安装单元、重载、启动和状态核验时失败 | [`publication.publication`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-publication.py#L35) 对两种常驻类逐一注入环境、单元、重载、启动及核验失败。原回执不变，日志脱敏，期望停止未启动。 | 通过 |
| L325 | 定时器启用后确认发布失败，分别模拟停用成功、停用失败和已有任务开始运行 | [`browser-binary`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/browser-binary.py) 定时器启用后失败，任务和 Chrome 区分已停用与无法确认，已执行作业未被停止，停用部署无触发。 | 通过 |
| L326 | Compose 创建或替换一部分后失败、停止模式创建失败、命令成功后镜像或卷核验失败 | [`publication.compose`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-publication.py#L312) 停止模式创建、重启策略、镜像和挂载核验逐项失败，保留文件与容器。[`browser-compose`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/browser-compose.py) 运行模式失败后仍可查日志。 | 通过 |
| L327 | Compose 等待超时后自行恢复健康，另测仅丢失 SSH 发布回执 | [`live.compose_bounds`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/live-lifecycle.py#L439) 健康恢复只刷新观测。[`browser-compose`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/browser-compose.py) 发布回执丢失后按记录补记，未重复创建或停容器。 | 通过 |
| L328 | 新版准备失败，旧发布完整可核实，另测同版更新已改写配置但启动失败 | [`browser-compose`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/browser-compose.py) 拉取失败但旧发布完整时不封锁控制。[`browser-binary`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/browser-binary.py) 同版改配置后启动失败返回 release_unverified。 | 通过 |
| L329 | 首次发布失败、升级后无法确认旧发布，另测已有同步未完成限制 | [`publication.restricted`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-publication.py#L18) 首次及升级发布失败、同步中断，列表详情一致，Chrome 控制禁用，API 409 指明原因，任务数不变。 | 通过 |
| L330 | 已受理控制动作后现场变化，另测受限实例的查看、编辑、停止、卸载及重新部署 | [`publication.publication`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-publication.py#L35) 和 [`publication.observations`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-publication.py#L227) 覆盖查看、编辑、重启、停止、重新发布。[`browser-compose`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/browser-compose.py) 在控制受理后改变挂载，[`recovery`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-recovery.py) 改写身份拒绝停止和卸载。 | 通过 |

### 同步与发布记录

| 规范行 | 操作或条件 | 观察结果与证据 | 判定 |
| --- | --- | --- | --- |
| L338 | 首次部署、保留运行数据卸载后重新部署，另测计划写入失败 | [`recovery`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-recovery.py) 在同步计划落盘前中断，只剩身份和空项目。首发及保留数据后的部署起始版均为空。 | 通过 |
| L339 | 从 v1 升至 v4，写入 v3 时断线，含增删改、修复和空目录 | [`recovery`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-recovery.py) 对 v1 至 v4 的计划、清单、空目录、文件 SHA-256 与旧发布逐项核对，重试只补未完成部分。 | 通过 |
| L340 | 替换 `version.json` 后、删除 `sync-plan.json` 前中断 | [`recovery`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-recovery.py) 清单已替换但计划尚在时以相同任务 ID 识别完成项，预览只读，恢复不重写已完成文件。 | 通过 |
| L341 | 同版修复时起止版本相同，分别留下旧任务清单和本次已提交的清单 | [`recovery`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-recovery.py) 同版修复对照计划、清单和任务 ID，修复后身份未变。 | 通过 |
| L342 | 最终版发布失败、写入发布记录前中断，另测成功写入后丢失回执 | [`recovery`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-recovery.py) 在发布记录写入前后中断，写前保留旧记录，写后只核对任务与版本，未重放发布。 | 通过 |
| L343 | Compose 以相同标签发布不同镜像，另测同版旧任务回执 | [`browser-compose`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/browser-compose.py) 同标签换镜像后逐副本核对真实 ID。[`publication.compose`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-publication.py#L312) 错误任务 ID 配新时间无法核实发布。 | 通过 |
| L344 | 调换实例的记录、损坏必要清单或在计划中加入越界路径 | [`recovery`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-recovery.py) 交换、损坏、移除记录及非法同步计划均被拒绝，文件及恢复引用保持不变。 | 通过 |

### 模板与版本引用

| 规范行 | 操作或条件 | 观察结果与证据 | 判定 |
| --- | --- | --- | --- |
| L352 | `AT-18`、`AR-07` 两个模板各有 v1，另测同一模板重复登记同一版本号、跨模板引用同号版本 | 在内存 SQLite 启用外键，加载 [M6 结构](../../internal/store/m6.sql#L73)，登记 a/v1、b/v1 和 b/v2。重复写 a/v1、将 a 已部署或已同步版本改成 2、将任务或恢复引用改至 b/v1 或 a/v2，7 次均被拒绝。两条引用仍指向 a/v1，外键检查无异常。 | 通过 |
| L353 | `AT-18`、`AT-22` 在同一和不同服务器复用 `slug`，尝试删除草稿、已停止或「已卸载」实例引用的模板 | [`TestTemplateReferenceAndPreview`](../../internal/artifact/template_acceptance_test.go#L488)、[`TestTemplateReferenceBlocksEvenDraftOrUninstalled`](../../internal/artifact/projects_test.go#L114) 覆盖跨机同名和全部引用状态。接口与外键均阻止删除。 | 通过 |
| L354 | `AR-08` 从 v2 升级至 v5，分别只预览、正式受理并排队、在写入中间版本引用时注入失败 | [`binary_project_test.go`](../../internal/api/binary_project_test.go) 校验受理事务回滚。[`concurrency.inspect_pins`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-concurrency.py#L99) 读取排队实例恰有 v2–v5 四行。 | 通过 |
| L355 | `AT-18`、`AT-19` 首次部署、同版重部署及保留运行数据卸载后重部署 | [`publication.sequence`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-publication.py#L526) 在实际同步前读 SQLite，首发、同版和保留数据后重部署都只有本次目标引用。 | 通过 |
| L356 | `AR-06`、`AR-08` 在保存恢复引用与释放任务引用之间中断，另测终态提交成功、重启和再次恢复失败 | [`TestM6AdmissionPinsVersionAndConfig`](../../internal/api/binary_project_test.go#L132) 与 [`concurrency`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-concurrency.py) 重启对照，转存失败保留原任务引用，终态成功转入恢复引用，恢复重试失败仍受保护。 | 通过 |
| L357 | `AT-19`、`AR-08` 两个实例的任务同时引用同一版，另测两个实例同时需要恢复，分别完成一项任务或一次恢复 | [`recovery`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-recovery.py) 两实例各持有四个版本，完成其中一个不释放另一实例的依赖。[`concurrency`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-concurrency.py) 核对回收后版本清单及标记仍在。 | 通过 |
| L358 | `AT-22`、`AT-23` 完全卸载最后一个实例，确认无依赖后删除模板，再以相同模板名和 `slug` 新建 | [`concurrency.template_deletion`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-concurrency.py#L349) 完全卸载后同名重建，原任务的模板、版号及配置修订未变，实例关联为空。原服务器删除后任务 404。 | 通过 |

### 部署关系核实

| 规范行 | 操作或条件 | 观察结果与证据 | 判定 |
| --- | --- | --- | --- |
| L366 | 正常新建模板，再模拟索引落后一版后重启。另在同一库中保留一个待核实模板 | [`TestTemplateRestrictedIndexAndIndependentRepair`](../../internal/artifact/template_acceptance_test.go#L349) 同库补齐落后索引，另一个模板保持待核实。 | 通过 |
| L367 | A 使用 v2，全新库从已有历史恢复索引，另测数据库回滚丢失 A 的记录 | [`boundaries.relations`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-boundaries.py#L15) 真实 SQLite 回滚与全新库分别丢失 A，移走目录前后均有阻止项且无凭据。 | 通过 |
| L368 | 在新库查看历史、同名上传、扫描登记 v4 并部署至 B，再清理历史 | [`boundaries.relations`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-boundaries.py#L15) 新库读出 v1–v3，覆盖并扫描 v4，部署 B，A 仍为 v2。清理 deferred，relations_unverified，边界为空。 | 通过 |
| L369 | 完全卸载 B，重启并再次扫描。原库与可信备份均不可得 | [`boundaries.relations`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-boundaries.py#L15) 完全卸载 B，写入遗留 planned 状态后重启扫描，旧凭据无效，全部快照逐字节相同。 | 通过 |
| L370 | 分别恢复缺少 B 现有记录的旧备份、恢复完整库但 A 无法核实、核实结果提交前中断 | [`TestRestoreDeploymentRelations`](../../internal/artifact/relations_test.go#L39) 和 [`TestPendingRestoreTracksInterveningDeployments`](../../internal/artifact/relations_test.go#L106) 缺实例、离线、核实期间变更或写入失败均不能恢复信任，重启仍受限。 | 通过 |
| L371 | 恢复完整可信库，核实 A 在用 v2、B 在用 v4，且没有其他依赖 | [`live.cross`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/live-lifecycle.py#L290) 恢复完整备份，离线时拒绝，恢复双机连接且核验一致后解除限制，没有自动清理。 | 通过 |

### 历史清理中断

| 规范行 | 操作或条件 | 观察结果与证据 | 判定 |
| --- | --- | --- | --- |
| L379 | 计划保存失败，另测 v1 开始记录保存失败 | [`TestM6CleanupStorageFailure`](../../internal/artifact/cleanup_test.go#L135) 在写计划和开始首项时分别注入数据库故障，均未删除正文或写回收标记。 | 通过 |
| L380 | v1 完成、v2 只删了部分正文时中断，再重启并扫描 | [`TestM6CleanupRecovery`](../../internal/artifact/cleanup_test.go#L67) 重建删除部分正文后的现场，重启显示首项完成、第二项未完成、第三项未开始，未自行续做。 | 通过 |
| L381 | 清理 v1 至 v3，关闭页面后让 v2 在移除部分正文时失败，再次打开 | [`concurrency.partial_cleanup`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-concurrency.py#L282) Windows 文件占用使三个候选中的第二项仅删除部分正文。重开原操作显示失败 1/3，第三项未动，手动重试完成。 | 通过 |
| L382 | v2 正文全部移除，分别在写入 `.pruned` 前、写入后但尚未更新操作进度时中断 | [`TestM6CleanupRecovery`](../../internal/artifact/cleanup_test.go#L67) 在写标记前后分别中断，重启后按已有文件判断是否需要补标记，未重复删除。 | 通过 |
| L383 | 再次执行时某服务器失联，另测保护范围改变 | [`TestM6CleanupRecovery`](../../internal/artifact/cleanup_test.go#L67)、[`TestM6CleanupProtectsReferencesAndRechecksScope`](../../internal/artifact/cleanup_test.go#L153) 与 [`live.cross`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/live-lifecycle.py#L290) 验证无法核实或保护范围变化时暂缓，手动重试重新核对。 | 通过 |
| L384 | v2 清理中断后重新执行，当前仍允许清理 v2、v3 | [`TestM6CleanupRecovery`](../../internal/artifact/cleanup_test.go#L67) 与 [`concurrency.partial_cleanup`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-concurrency.py#L282) 只处理未完成项，完成后每份原始清单不变，已回收版本有标记。 | 通过 |
| L385 | v3 仅列入计划却缺少正文，另测未完成版本的清单被替换或出现未知文件 | [`TestTemplateCleanupDamage`](../../internal/artifact/template_acceptance_test.go#L253) 计划前缺正文、异常清单和外来内容均未当成正常清理。 | 通过 |

### 并发和排队

| 规范行 | 操作或条件 | 观察结果与证据 | 判定 |
| --- | --- | --- | --- |
| L391 | 同一模板的上传、登记、清理和删除两两冲突，另测扫描全部 | 临时 Go overlay [`TestAcceptanceGateMatrix`](../../scripts/testdata/project-boundaries_test.go#L17) 在获得模板锁后逐一插入四种操作，16 组均 template_busy。全量扫描跳过当前项并登记另一项。 | 通过 |
| L392 | 默认配置下提交 5 个独立部署，让前 4 个在 SSH 阶段等待，覆盖同机不同实例、同模板跨机 | [`concurrency`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-concurrency.py) 默认并发 4 时四执行一排队，调整为 2 后两执行一排队，跨目标和同机不同实例均覆盖。 | 通过 |
| L393 | 对排队和执行中的同一工作负载提交其他变更动作 | [`concurrency`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-concurrency.py) 及 task 包分别验证运行中、排队时同实例动作返回 WORKLOAD_BUSY，不追加任务。 | 通过 |
| L394 | A 从 v2 升级至 v5，受理后登记 v6 并清理历史。分别在排队、执行中和中断待恢复时检查 | [`concurrency`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-concurrency.py) 排队、执行、重启后仍保护 v2–v5，新增 v6 不改变原任务目标 v5，只有 v1 可清理。 | 通过 |
| L395 | 历史清理复核期间受理部署，另测远端 SSH 长时间等待 | [`concurrency`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-concurrency.py) 在 B 的 SSH 检查阻塞时受理 A 并锁定引用。[`TestAdmissionRefusesVersionClaimedForCleanup`](../../internal/api/binary_project_test.go#L213) 验证清理先占用时任务和引用一同回滚。 | 通过 |

### 目录上传与扫描

| 规范行 | 操作或条件 | 观察结果与证据 | 判定 |
| --- | --- | --- | --- |
| L401 | 普通文件、`.env`、`.dockerignore`、嵌套空目录 | [`browser-templates.check_api`](../../web/test/browser-templates.py#L37) 与 [`TestTemplatePOSIXScan`](../../internal/artifact/template_acceptance_test.go#L299) 对照上传树、隐藏文件、空目录和 Linux 权限。 | 通过 |
| L402 | 按目录上传协议上传示例，另测中文路径、不同目录的同名文件、零字节文件和文件字段顺序颠倒 | [`browser-templates.check_api`](../../web/test/browser-templates.py#L37) 反序 file_index 与同名叶文件、中文路径及零长度内容逐字节核对。 | 通过 |
| L403 | 浏览器只能提供文件列表、无法识别空目录，或遍历子目录失败 | [`browser-templates.check_web`](../../web/test/browser-templates.py#L134) 模拟只有文件列表和子目录遍历出错，显示无法完整读取的原因，上传按钮禁用，请求计数为零。 | 通过 |
| L404 | 直接提交缺失、重复或非首位的 `manifest`，另测索引重复或跳号、目录带索引、文件字段缺失、重复或多出 | [`browser-templates.check_api`](../../web/test/browser-templates.py#L37) 缺失、重复、后置清单，错误索引及缺失、重复、多余字段均 400，目录、历史和标记不变。 | 通过 |
| L405 | 提交重复或越界路径、缺失父目录、同一路径既是文件又是目录、文件下含子条目，另测文件字段的 `filename` 夹带保留名称 | [`browser-templates.check_api`](../../web/test/browser-templates.py#L37) 缺父目录、重复、越界、类型冲突、文件下子项及保留 filename 均拒绝整批。 | 通过 |
| L406 | 同名上传在传输最后一个文件时断线，另测最后一个字段校验失败 | [`TestUploadRechecksWhileReceiving`](../../internal/artifact/publication_conflict_test.go#L17) 中途断线，[`browser-templates.check_api`](../../web/test/browser-templates.py#L37) 末尾多余字段，工作区、历史和扫描开关均未被替换。 | 通过 |
| L407 | 上传后手动扫描，核对操作进度和版本清单 | [`browser-templates.check_api`](../../web/test/browser-templates.py#L37) 手动扫描后按操作 ID 查询，对照上传、列表、磁盘 version.json 和版本 API，模板名一致且清单内容相同。 | 通过 |
| L408 | 空模板、仅含空子目录的模板、软链接、每种保留名称分别放在根部和子目录，另测 `config/version.json`、空的 `config/.history/` 和路径中段 | [`TestTemplateDiskReservedPositions`](../../internal/artifact/template_acceptance_test.go#L122) 与 [`browser-templates`](../../web/test/browser-templates.py) 核对根部和嵌套保留项，拒绝整次上传。 | 通过 |
| L409 | 多文件合计恰达默认 1 GiB、超过 1 字节，再调整限额 | [`browser-templates.limits`](../../web/test/browser-templates.py#L303) 两文件合计 1,073,741,824 与 1,024 字节分别成功，各超一字节均 413，原文件保留且无上传暂存，直接扫描均能登记。 | 通过 |
| L410 | 新模板和已登记且未修改的模板分别上传，另测有内容但未登记首版、已登记后存在修改 | [`browser-templates.check_web`](../../web/test/browser-templates.py#L134) 四种覆盖提示逐次检查，取消未传文件，确认只发一次。 | 通过 |
| L411 | 直接提交缺失、无效或属于另一模板的 `upload_token`，另测需要确认但未传 `confirm_overwrite: true` | [`browser-templates.check_api`](../../web/test/browser-templates.py#L37) 缺失、无效和跨模板 upload_token 均 400，省略必要确认也被拒绝。确认有效时保留名仍阻止上传。 | 通过 |
| L412 | 等待确认期间等长修改文件并保持时间不变，另测接收期间新增空目录、出现模板锁或同名新模板 | [`TestUploadRechecksWhileReceiving`](../../internal/artifact/publication_conflict_test.go#L17) 等长改写、空目录、锁和同名抢占分别阻止旧上传，暂存已清，Chrome 未自动重传。 | 通过 |
| L413 | 已知目录缺失或同名目录的历史归属不符时预检查 | [`browser-templates.check_web`](../../web/test/browser-templates.py#L134) 移走目录和改写历史归属时确认框分别提示缺失和归属异常，预检查无凭据，未发文件。 | 通过 |
| L414 | 切换 Web 开关并在磁盘增删标记，分别定时扫描、手动扫描全部模板和手动扫描单个模板 | [`TestTemplateScanIsolation`](../../internal/artifact/template_acceptance_test.go#L41) 与 [`browser-templates.check_web`](../../web/test/browser-templates.py#L134) 核对手动、定时、标记及锁定的扫描范围。 | 通过 |
| L415 | 分别受理扫描全部、立即扫描和历史清理，受理后关闭页面再重新打开 | [`browser-templates.check_scans`](../../web/test/browser-templates.py#L229) 在进度查询断开后按原 ID 重连，5/5 分项结果与页面一致，无负载任务。 | 通过 |
| L416 | 扫描 5 个模板，安排 1 个读失败、1 个锁定、1 个复制中、1 个无变化，最后 1 个可登记 | [`browser-templates.check_scans`](../../web/test/browser-templates.py#L229) 文件锁制造读失败，multipart 保持接收中。5/5 结果为 1 登记、1 未变、2 跳过、1 失败。[`TestTemplatePOSIXScan`](../../internal/artifact/template_acceptance_test.go#L299) 补测真实权限。 | 通过 |
| L417 | 分别在扫描或清理执行中重启管理机，用原操作 ID 查询，另测已结束的操作 | [`TestTemplateCommittedScanRestart`](../../internal/artifact/template_acceptance_test.go#L163) 与 [`TestM6CleanupRecovery`](../../internal/artifact/cleanup_test.go#L67) 两次启动后保持已提交进度和未开始项，未自动续做，手动重试产生新 ID。 | 通过 |
| L418 | 在模板根部放入 `.stackpier-lock`，再由创建者移除 | [`TestTemplateScanIsolation`](../../internal/artifact/template_acceptance_test.go#L41)、[`TestM6CleanupWhileLocked`](../../internal/artifact/cleanup_test.go#L42)、[`live.cross`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/live-lifecycle.py#L290) 核对三种扫描、上传与删除阻止、历史可查及按条件部署清理。外部解除锁后可登记。 | 通过 |

### 快照发布中断

| 规范行 | 操作或条件 | 观察结果与证据 | 判定 |
| --- | --- | --- | --- |
| L426 | 在生成文件期间、清单校验完成但尚未移入历史目录时分别中断 | [`TestTemplateVerifiedStageRestart`](../../internal/artifact/template_acceptance_test.go#L204) 在清单核对后正式移入前重启，覆盖首版及后续版。 | 通过 |
| L427 | 发布前等长改写文件、增删空目录或放入模板锁 | 临时 Go overlay [`TestAcceptanceSnapshotChange`](../../scripts/testdata/project-boundaries_test.go#L73) 在首版与后续版最终复核前分别改等长内容、增删空目录、加锁。八组均跳过，下一项成功。 | 通过 |
| L428 | 发布时目标版本目录已被占用 | [`TestSnapshotPublicationDoesNotMerge`](../../internal/artifact/publication_conflict_test.go#L94) 对已占用的空目录及非空目录执行正式移动，目录身份及原文件不变。 | 通过 |
| L429 | 正式目录已发布，在 SQLite 提交前重启，另测索引写入失败 | [`TestSnapshotPublishedBeforeIndexCommit`](../../internal/artifact/publication_recovery_test.go#L16) 正式移入后事务回滚，连续两次启动只补一行同号索引，重新扫描不重复登记。 | 通过 |
| L430 | 发布后索引尚未写入，重启前再次编辑工作目录 | [`TestSnapshotPublishedBeforeIndexCommit`](../../internal/artifact/publication_recovery_test.go#L16) 在索引缺失时编辑工作区，恢复后清单和快照仍为发布内容，最新编辑等待手动扫描。 | 通过 |
| L431 | 已提交一项版本索引和登记结果，扫描全部尚未结束时重启 | [`TestTemplateCommittedScanRestart`](../../internal/artifact/template_acceptance_test.go#L163) 保留原操作与分项，手动重试分配新 ID。 | 通过 |
| L432 | 正式快照正文损坏、清单模板名不符或缺少前驱 | [`TestDeploymentChainLocatesDamagedIntermediateVersion`](../../internal/artifact/projects_test.go#L44) 缺档、正文损坏、错误前驱、错误模板名均准确定位到版本路径并拒绝跨越。 | 通过 |

### 上传替换中断

| 规范行 | 操作或条件 | 观察结果与证据 | 判定 |
| --- | --- | --- | --- |
| L440 | 文件流尚未接收完整、整批校验后尚未替换，另测无法建立同一文件系统内的私有区 | [`TestUploadRechecksWhileReceiving`](../../internal/artifact/publication_conflict_test.go#L17)、[`TestUploadMoveBoundaries`](../../internal/artifact/publication_recovery_test.go#L101) 与 [`TestTemplatePrivateStorageUnavailable`](../../internal/artifact/template_acceptance_test.go#L459) 覆盖接收不完整、替换前中断和私有区不可用，原内容与外来文件不变。 | 通过 |
| L441 | 备份一半、移入一半、移动已完成但进度未写入 | [`TestUploadMoveBoundaries`](../../internal/artifact/publication_recovery_test.go#L101) 分别中断备份、移入和进度落盘，文件目录互换及同名内容均恢复到实际旧工作区。 | 通过 |
| L442 | 新文件已全部写入并校验，尚未持久化提交记录 | [`TestUploadMoveBoundaries`](../../internal/artifact/publication_recovery_test.go#L101) 完成写入但未持久化提交、恢复中再次中断，重启仍完整恢复旧内容。 | 通过 |
| L443 | 已持久化提交记录，分别在 HTTP 响应前和清理旧备份期间中断 | [`TestUploadMoveBoundaries`](../../internal/artifact/publication_recovery_test.go#L101) 提交后在应答和清备份时中断，重复重启只清残留，保留新内容、历史和开关。 | 通过 |
| L444 | 新建模板，分别在目录移入前、移入后提交前和提交后中断 | [`TestUploadMoveBoundaries`](../../internal/artifact/publication_recovery_test.go#L101) 新建在移入前、提交前、提交后分别中断，只有已提交模板保留。[`TestUploadRechecksWhileReceiving`](../../internal/artifact/publication_conflict_test.go#L17) 另验同名占用。 | 通过 |
| L445 | 替换后发现外部修改、同名目录被调换、备份缺失、记录损坏或出现模板锁 | [`TestTemplateUnverifiableRollback`](../../internal/artifact/template_acceptance_test.go#L395) 缺失或改写备份、外来文件、替换目录、加锁和记录损坏均在移动前停止。重复重启后工作区、备份和记录逐字节不变。 | 通过 |
| L446 | 恢复未完成时发起定时扫描、手动扫描、同名覆盖及其他模板操作 | [`TestTemplateUnverifiableRollback`](../../internal/artifact/template_acceptance_test.go#L395) 阻止单扫和同名上传。定时检查未改现场，全量扫描报告 recovery_required，另一模板仍能登记。 | 通过 |

### 草稿与卸载

| 规范行 | 操作或条件 | 观察结果与证据 | 判定 |
| --- | --- | --- | --- |
| L452 | 仅执行只读检查的草稿，无在途任务，分别从 Web 和 API 删除 | [`boundaries.lifecycle`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-boundaries.py#L124) 在只读预览后通过 Web 和 API 各删除一次草稿，远端调用未增，标识可复用，历史完全相同。 | 通过 |
| L453 | 草稿已排队或正在部署，再测删除与部署同时请求 | [`boundaries.lifecycle`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-boundaries.py#L124) 和 [`boundaries.permissions`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-boundaries.py#L222) 验证并发删除与部署只有一方成功，进行中返回 WORKLOAD_BUSY。task 包覆盖排队态。 | 通过 |
| L454 | 首次部分写入后失败、已部署、已停止及「已卸载」时直接删除，另测服务器离线 | [`boundaries.lifecycle`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-boundaries.py#L124) 和 [`boundaries.permissions`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-boundaries.py#L222) 覆盖首次部分写入、运行、停止、已卸载和离线，直接删除均 WORKLOAD_REMOTE_ACTIVE，页面不提供强制删除。 | 通过 |
| L455 | 对草稿及已写入目标机的工作负载分别提交 `DELETE` 并附带 `?force_local=true` | [`publication.sequence`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-publication.py#L526) 草稿和已部署实例附带 force_local=true 均为 400，记录未移除。 | 通过 |
| L456 | 实例写入 `uploads/a.jpg` 后保留运行数据卸载，重启管理机再查列表和详情 | [`boundaries.lifecycle`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-boundaries.py#L124) 重启后原配置、标识、状态、模板和 uploads/a.jpg 保留。单元及部署文件已清除，重名、换模板和模板删除均被阻止。 | 通过 |
| L457 | A 在 v2 保留运行数据卸载，B 仍部署 v4 并已停止，最新登记版为 v5，核实无其他依赖后清理历史 | [`live.retained_pair`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/live-lifecycle.py#L210) 在 A 保留数据、B 停止于 v4 时仅回收 v1–v3 正文，清单、v4 和 v5 均保留。 | 通过 |
| L458 | 清理后在 A 的原记录上重新部署，只有 v3 曾交付 `uploads/` | [`live.retained_pair`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/live-lifecycle.py#L210) A 原地部署只列 v5，跳过曾占用 uploads 的 v3。两台读回各自原数据，B 保持 v4。 | 通过 |
| L459 | 另测 v5 交付 `uploads/` 且 A 已保留同名运行目录 | [`live.retained_pair`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/live-lifecycle.py#L210) 继续登记交付 uploads 的下一版，两台保留实例都报告冲突且无凭据，原内容不变。 | 通过 |
| L460 | A、B 均已保留运行数据卸载，再次清理历史 | [`live.retained_pair`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/live-lifecycle.py#L210) 两机均已卸载时返回 deferred 和 no_deployment，清单逐字节一致，原回收标记不变。 | 通过 |
| L461 | 分别从已部署和「已卸载」状态完全卸载 | [`live.samples`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/live-lifecycle.py#L383)、[`live.retained_pair`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/live-lifecycle.py#L210) 与 [`concurrency.template_deletion`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-concurrency.py#L349) 两种起始状态完全卸载后旧详情 404、任务仍可查。重建得到新 ID。 | 通过 |
| L462 | 卸载中断且结果无法核实 | [`browser-binary`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/browser-binary.py)、[`browser-compose`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/browser-compose.py)、[`recovery`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-recovery.py) 分别丢弃卸载回执，结果未确认时保留绑定和原引用，未误报成功。 | 通过 |

### 实例身份

| 规范行 | 操作或条件 | 观察结果与证据 | 判定 |
| --- | --- | --- | --- |
| L470 | 保存草稿和首次预览，分别设置目标不存在、空目录、普通文件、断链和无法核验的路径 | [`live.permissions`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/live-lifecycle.py#L663) Linux 实测不存在、空目录、文件、断链、同身份占用。[`TestCheckWorkloadDirAbsentUnverifiable`](../../internal/workload/driver/workload_dir_absent_test.go#L126) 另验不能核实。 | 通过 |
| L471 | 正式移入前插入同名目录，另测准备身份文件失败 | [`boundaries.namespace`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-boundaries.py#L420) 在身份原子写入及正式移入前注入故障，前者未建正式路径，后者只保留外来文件。 | 通过 |
| L472 | 核对首次部署、修改显示名称、修改环境变量、升级及同版重部署后的身份文件 | [`recovery`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-recovery.py) 逐项比对身份文件五字段，修改名称、环境和版本后仍相同，无凭据和可变配置。 | 通过 |
| L473 | 目录移入后、首个项目文件写入前断线并重启管理机 | [`recovery`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-recovery.py) 在首次建立移入后、应答前结束管理端，重启初始任务已中断，无版本推进且禁止删除换模板。重试只建立一次。 | 通过 |
| L474 | 分别移除、损坏、替换为符号链接或逐项改写身份文件，再尝试部署、控制及卸载 | [`recovery`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-recovery.py) 逐字段改写、移除、损坏和互换，[`live.permissions`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/live-lifecycle.py#L663) 另以链接替换身份文件。部署、控制和卸载受阻，服务仍运行。 | 通过 |
| L475 | 文件一致，另行改变 SSH 主机指纹或已绑定的 Docker Engine 身份 | [`boundaries.namespace`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-boundaries.py#L420) 更换 SSH 指纹后无远端业务调用，[`browser-compose`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/browser-compose.py) 更换 Engine 后同步、部署、控制与卸载均受阻，Docker 无变更命令。 | 通过 |
| L476 | 保留运行数据卸载后原地重部署，随后完全卸载再同名新建 | [`recovery`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-recovery.py) 保留数据卸载后身份不变，[`concurrency.template_deletion`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-concurrency.py#L349) 完全卸载再建生成新实例 ID。 | 通过 |

### 目标机目录

| 规范行 | 操作或条件 | 观察结果与证据 | 判定 |
| --- | --- | --- | --- |
| L484 | 四种工作负载分别部署，另在模板中提供 `state/cache.json` 作为普通业务文件 | [`live.working_dirs`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/live-lifecycle.py#L535) 和 [`live.compose_context`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/live-lifecycle.py#L590) 对照四类工作目录，项目 state/cache.json、平台身份文件各自独立，项目无 .history。 | 通过 |
| L485 | Compose 文件放在项目根部和子目录，分别在其同目录的 `.env` 与平台配置设置同名变量 | [`live.compose_context`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/live-lifecycle.py#L590) 根部及 ops/ 同目录 .env 不变，平台值参与插值且实例环境文件 0600。镜像中无私有环境和记录。 | 通过 |
| L486 | 首次同步中断、完成文件同步但发布失败、最终发布成功，分别清理任务暂存 | [`recovery`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-recovery.py) 逐阶段核对 identity、sync-plan、version 和 release 文件。[`live.permissions`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/live-lifecycle.py#L663) 实测失败与成功后的临时目录均清除。 | 通过 |
| L487 | 应用写入独立的 `project/data/`，保留运行数据卸载后重启 | [`recovery`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-recovery.py) 与 [`browser-compose`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/browser-compose.py) 保留数据卸载丢回执后先核实，再补记或重部署。未重复卸载，独立数据不变。 | 通过 |
| L488 | 没有独立运行数据时保留运行数据卸载，另测替换身份文件为其他实例的记录 | [`boundaries.namespace`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-boundaries.py#L420) 无独立数据时仅保留项目空目录、状态目录和身份文件。换成其他实例身份后预览和完全卸载受阻，现场不变。 | 通过 |
| L489 | 分别从已部署和保留运行数据卸载后的状态完全卸载，另有其他实例、Docker 卷和外部挂载 | [`live.samples`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/live-lifecycle.py#L383)、[`live.retained_pair`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/live-lifecycle.py#L210) 和 [`live.deletion`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/live-lifecycle.py#L759) 验证完全卸载后无占用标识的目录，邻居实例、Docker 卷与外部来源保持原状。 | 通过 |

### 模板删除保护

| 规范行 | 操作或条件 | 观察结果与证据 | 判定 |
| --- | --- | --- | --- |
| L493 | 双机共享模板，A 运行、B 停止，再完全卸载 A | [`live.retained_pair`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/live-lifecycle.py#L210) 双机共享模板，在 B 停止和仅剩 B 时，页面与接口均阻止删除。B 的部署和历史未变。 | 通过 |
| L495 | 仅剩 B 保留数据卸载记录，再完全卸载 B | [`live.retained_pair`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/live-lifecycle.py#L210) 仅剩 B 的已卸载记录时仍不给删除凭据，完全移除 B 后才放行。 | 通过 |
| L501 | 模板有多版历史、未登记修改和关联实例，另测模板被锁定或存在在途任务 | [`TestTemplateReferenceAndPreview`](../../internal/artifact/template_acceptance_test.go#L488) 核对名称、路径、引用、版数、字节数及未登记修改，锁定、在用、任务活跃三项同时可见，无凭据。 | 通过 |
| L502 | 缺少凭据、输入名称仅大小写不同、提交其他模板的凭据或用上传凭据代替 | [`browser-templates.check_api`](../../web/test/browser-templates.py#L37) 对空凭据、大小写不符、其他模板及上传凭据均返回 400，原目录和历史不变。 | 通过 |
| L503 | 预览通过后新增草稿引用，另测在提交时并发创建引用 | [`concurrency.template_deletion`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-concurrency.py#L349) 新增草稿使旧删除请求失效。并发创建、删除至多一个成功，目录与引用相符。 | 通过 |
| L504 | 预览后更改工作内容、登记新版、清理历史、移走或替换目录 | 临时 Go overlay [`TestAcceptanceDeleteChanges`](../../scripts/testdata/project-boundaries_test.go#L127) 预览后修改工作内容、登记、清理、移走、替换五种情况，均 preview_stale，替换目录不受影响。 | 通过 |
| L505 | 预览时目录缺失，分别在提交前恢复和保持缺失 | [`concurrency.template_deletion`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-concurrency.py#L349) 验证目录缺失时页面提示仅清索引，恢复目录后旧确认失效。[`delete_test.go`](../../internal/artifact/delete_test.go) 复核中断恢复。 | 通过 |
| L506 | 无引用且符合条件，正确提交本次凭据及完整名称 | [`browser-projects`](../../web/test/browser-projects.py)、[`concurrency.template_deletion`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-concurrency.py#L349) 与 [`delete_test.go`](../../internal/artifact/delete_test.go) 对照管理机目录和索引的删除范围，同名新目录及其他模板保持不变。 | 通过 |

### 彻底删除服务器

| 规范行 | 操作或条件 | 观察结果与证据 | 判定 |
| --- | --- | --- | --- |
| L512 | A 上有草稿、首次写入中断、已部署、已停止和保留运行数据卸载的工作负载。另测 A 无工作负载但有历史 | [`boundaries.lifecycle`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-boundaries.py#L124) 和 [`boundaries.deletion`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-boundaries.py#L339) 分别预览五种混合状态和已无实例仅有历史的服务器，核对模板与清理范围。 | 通过 |
| L513 | 目标机离线，另测其地址已分配给其他机器，调用整机删除预览 | [`boundaries.permissions`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-boundaries.py#L222) 离线和同址新监听器均可预览。核对管理记录、保留资源、在途任务及敏感字段，新地址握手计数为零。 | 通过 |
| L514 | 错填服务器名称、缺少确认、仅选择部分工作负载，或预览后改变关联范围 | [`boundaries.permissions`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-boundaries.py#L222) 与 [`browser-binary`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/browser-binary.py) 覆盖错名、缺少确认、部分范围和过期，页面禁止提交或清空旧确认。 | 通过 |
| L515 | 传入另一台服务器或模板的删除凭据，另测预览后新增实例、改选模板或出现排队任务 | [`boundaries.permissions`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-boundaries.py#L222) 别机和模板凭据、增实例、换模板及任务执行中，两种删除路径均拒绝。 | 通过 |
| L516 | 该服务器有排队或执行中的任务，另测删除与任务受理、采集回写并发 | [`TestM6ServerRemovalMutualExclusion`](../../internal/server/deletions_test.go#L171)、[`TestM6LateMonitorWritesAfterDeletion`](../../internal/api/lifecycle_test.go#L72) 和 [`concurrency`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-concurrency.py) 核对与任务受理、监控写回互斥，旧结果不复活已删记录。 | 通过 |
| L517 | 模拟远端预检查延迟。收到受理响应后关闭页面，待后台卸载 5 个实例中的 2 个后重新打开 | [`concurrency`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-concurrency.py) 收到 202 后关页，重开列表和原操作均为完全卸载 2/5，只有前两项完成。 | 通过 |
| L518 | 删除期间通过页面和 API 重复提交删除、编辑服务器、创建或变更负载、请求删卷 | [`concurrency.exercise`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-concurrency.py#L50) 删除中页面禁用修改，API 拒绝重删、编辑、新建、负载动作和删卷，另一台仍可编辑，进度 2/5 可查。 | 通过 |
| L519 | 在可连接的 A 上彻底删除，含已停止、首次写入中断、保留运行数据卸载的实例和未写入的草稿 | [`boundaries.lifecycle`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-boundaries.py#L124) 五状态统一核验后逐项清除，草稿无远端删除。[`live.deletion`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/live-lifecycle.py#L759) 另核实卷及外部来源。 | 通过 |
| L520 | 模拟断网、认证失败、资源占用或卸载中断 | [`boundaries.permissions`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-boundaries.py#L222) 认证失败与断网均无完成项并保留记录和引用。[`concurrency`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-concurrency.py) 另验卸载中断。 | 通过 |
| L521 | 列出 5 个待卸载实例，第 3 个只读预检查不通过 | [`TestM6ServerRemovalRetry`](../../internal/server/deletions_test.go#L112) 第三项预检查失败时卸载次数为零。[`live.deletion`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/live-lifecycle.py#L759) 制造实际目录障碍后服务仍运行。 | 通过 |
| L522 | 5 个实例均通过预检查，第 3 个卸载时失败，另测预检查后现场新增占用 | [`boundaries.deletion`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-boundaries.py#L339) 预检查后第三个实例出现新占用，刷新后仍为失败 2/5，前两项已清除，后三个引用、占用文件及运行状态保留。 | 通过 |
| L523 | 卸载中管理机重启，另测第 3 个实例失败后再重启 | [`concurrency`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-concurrency.py) 在卸载中和失败后分别重启，原操作保持 interrupted 与 failed，未开始项和待核实项保留，无自动续做。 | 通过 |
| L524 | 排除故障，重启管理机后再次执行，另测第 3 个卸载回执丢失 | [`concurrency`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-concurrency.py) 失去第三次回执后只复查剩余三项。[`recovery`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-recovery.py) 同址换机重信后不能凭新主机缺目录确认旧机删除。 | 通过 |
| L525 | 全部卸载成功，在管理机最终清理事务提交前注入失败，再重新执行 | [`TestM6ServerRemovalRetry`](../../internal/server/deletions_test.go#L112) 最终记录清理事务失败后重试，已完成的卸载不重做，最终回执 uninstalled。 | 通过 |
| L526 | 正常卸载完成、明确确认原机已销毁、只有未写入的草稿三种情况，分别在删除完成后立即查询、经过 9 分钟再查询 | [`TestDeletionReceiptClock`](../../internal/server/deletion_isolation_test.go#L12) 对比三种成功结果及第 9 分钟回执，仅返回状态和结果。HTTP 和存储测试复核删除范围。 | 通过 |
| L527 | 成功后满 10 分钟、成功后立即重启管理机或使用未知操作 ID 查询 | [服务器回执测试](../../internal/server/deletions_test.go#L158)验证 10 分钟到期，[`boundaries.purge_history`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-boundaries.py#L88) 重启后原回执 404，[`boundaries.deletion`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-boundaries.py#L339) 验证未知 ID，页面只读刷新。 | 通过 |
| L528 | 回执不可查时分别模拟原记录仍在、已移除后同 IP 重新登记、服务器列表请求失败 | [`boundaries.deletion`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-boundaries.py#L339) 按原 ID 验证仍有记录、查询失败和同址新 ID 三种页面反馈，未重发删除。 | 通过 |
| L529 | 模拟原机已销毁，分别测试默认选择、明确额外确认、重新预览及仅传 `force_local` | [`boundaries.permissions`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-boundaries.py#L222) 重新预览取消原声明，拒绝 force_local。明确声明后回执说明仅清记录，新监听地址零连接。 | 通过 |
| L530 | A 与 B 共用一个模板，另有一个模板仅 A 使用 | [`boundaries.lifecycle`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-boundaries.py#L124) 整机删除后两模板和历史逐字节未变。共享模板受 B 保护，独占模板清理延后，可独立预览删除。 | 通过 |
| L531 | 分别在完成远端卸载及确认原机已销毁后重启管理机，查列表、详情、任务和卷操作历史，含先前已单独卸载的工作负载 | [`boundaries.purge_history`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/loopback-boundaries.py#L88) 两条路径均含先前完全卸载的任务和卷操作，重启复核旧 ID 404，数据库无相关任务、卷及操作记录。 | 通过 |
| L532 | A、B 均有测试凭据、轮换过的环境变量和监控样本，彻底删除 A 后检查管理机数据 | [`deletion_isolation_test.go`](../../internal/server/deletion_isolation_test.go) 对正常卸载与仅清管理记录逐表核对，A 凭据、历史、输入、监控、引用和卷记录清除，B 全列不变。 | 通过 |
| L533 | 用 A 的 IP 重新登记服务器，使用同名工作负载或卷测试隔离 | [`live.cross`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/live-lifecycle.py#L290) 同址重登记得到新 ID，[`browser-binary`](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/browser-binary.py) 复核旧日志隔离，迟到的旧监控写回不污染新记录。 | 通过 |
