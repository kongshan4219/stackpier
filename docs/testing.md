# StackPier 测试指南

从本次改动影响的行为选择测试。在下表找到对应入口，再按该节的命令和预期结果验收。命令使用 Bash 或 Git Bash，每个代码块都从仓库根目录开始。

| 本次改动 | 跑什么 | 观察什么 |
| --- | --- | --- |
| 仅设计系统、交互原型或设计规则 | [设计探索](design-system.md#open-artifacts-设计探索)中的原生检查与预览 | 源文件、资源和所涉原型交互；不声称产品实机通过 |
| 页面、表单或客户端状态，现有 API 已提供所需数据 | [前端测试](#前端测试) | 组件对成功和失败响应的处理，以及浏览器里用户看到的状态 |
| Go 服务、SQLite、任务调度或 SSH，接口行为保持一致 | [后端测试](#后端测试) | API 回执、持久化状态或远端操作符合预期，覆盖受影响的失败路径 |
| 接口字段、错误语义或页面依赖的后端状态变化 | 两端各跑相应用例，再做[跨端验收](#跨端验收) | 从同一站点完成一次用户操作，核对页面、API 和任务终态 |
| 控制台嵌入、打包或安装 | [打包与安装验证](#打包与安装验证) | 同一提交的页面和 API 一起交付，安装或回滚后服务可用 |

## 前端测试

使用 Node.js 22.12 或更高版本。首次检出或 `web/package-lock.json` 变化后，在 `web/` 运行 `npm ci --include=dev` 安装锁定依赖。用下面两条 npm 命令完成日常回归。

```bash
cd web
npm test
npm run build
```

`npm test` 运行 Vitest。修改某个表单或页面时，可先定向运行，例如在 `web/` 执行 `npm test -- test/frontend/task-detail.test.tsx`。`npm run build` 执行 TypeScript 检查并生成 `web/dist/`。界面改动还要在浏览器操作受影响的入口，例如打开失败任务，核对失败原因是否显示、轮询是否停止。[Web 本地开发](../web/README.md#本地开发)

需要测量前端源码覆盖率时，在 `web/` 运行 `npm run test:coverage`，打开 `web/coverage/frontend/index.html`。该报告统计 Vitest 执行的 TS/TSX，浏览器实测结果单独记录。[历史前端覆盖率与工作流验收](../web/test/frontend-coverage.md)

### 可视化验收

界面变更按[界面检查](../artifacts/stackpier-web-design-system/project/Web-设计规则.md#7-界面检查)实际操作受影响的入口。按下表选择能说明结果的证据，多个条件同时命中时可复用同一张图。纯后端或文档改动无需界面截图。

| 改动 | 检查与交付 |
| --- | --- |
| 文案、颜色、间距 | 展示受影响区域，检查可读性和换行 |
| 视觉缺陷或按画板实现 | 同视口、主题、数据和状态下对比修复前后或 Open Artifacts 已确认画板与实测图，指出差异 |
| 布局或全局组件 | 桌面与窄屏截图，检查长内容、工具栏换行及页面无意外横向溢出。共享组件抽查代表性调用页 |
| 主题 | 切换应用主题，核实根元素的 `data-theme` 并展示浅色、深色效果。只改变系统配色偏好不足以证明实际切换 |
| 表单与弹窗 | 按改动展示正常、校验失败或提交结果，操作键盘、焦点与长内容滚动，核对末项可达 |
| 异步任务或多步操作 | 用关键步骤截图或短视频展示过程，核对受理、执行与终态，失败时检查恢复入口 |

桌面建议 1440 × 900，窄屏 390 × 844，较小桌面可用 1280 × 800。具体缺陷优先复现原尺寸。等待字体和目标状态就绪，静态对比时避免动画干扰。实际执行交互和断言，不能仅凭截图推断键盘行为或任务成功。

本地只读演示可核对布局，模拟响应只代表覆盖的场景。跨端行为按[跨端验收](#跨端验收)核对同站页面、API 与任务结果，真实远端操作另列授权实测证据。Open Artifacts 原型预览只说明预期效果，原生 check 通过不等于 WebUI 测试通过。

交付时在会话展示脱敏证据，标注环境、状态、视口、主题、实际观察与未测项。无法安全截图或缺少对比基线时说明原因、已做检查与证据缺口。材料存放和脚本能力见[浏览器验收手册](../web/test/README.md#视觉证据)。

设计系统令牌、对比度、共享 CSS 与原型安装副本的离线检查：在仓库根目录执行 `python3 -m unittest discover -s web/test -p test_design_system.py`。该检查不启动业务实例、不替代浏览器验收。

## 后端测试

使用 Go 1.26.12 或更高版本。在仓库根目录运行 `go version` 确认实际工具链。可先针对受影响的包复现问题，例如 `go test ./internal/api -count=1`。以下三条命令验证常规后端基线。

```bash
go test ./... -count=1
go vet ./...
go build ./cmd/stackpier
```

本地测试使用临时 SQLite、模拟远端或进程内 SSH 服务。按改动核对返回值和操作结果，例如重试部署后检查任务终态与已部署修订。涉及真实 `systemd` 或 Docker 行为时，在已授权的隔离 Linux 环境验证相应场景。各里程碑的必过条目和隔离要求见[后端验收与测试规范](acceptance/acceptance-spec.md#3-里程碑发布门槛)。

需要检查 Linux amd64 目标能否编译时，运行 `CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o bin/stackpier-linux-amd64 ./cmd/stackpier`。这是默认 Go 构建，内嵌控制台的验证见[打包与安装验证](#打包与安装验证)。

测量 Go 语句覆盖率时，使用 Python 3.8+ 并保持 `GOFLAGS` 为空。从仓库根运行 `python scripts/coverage.py bin/coverage`。如已安装独立 Docker Compose v2 解析器，可设置 `STACKPIER_TEST_COMPOSE` 为其绝对路径，启用离线 `config` 回放。打开 `bin/coverage/coverage.html` 查看逐文件结果，在 `events.jsonl` 核对跳过项和失败输出。报告按默认构建统计全项目，含 `webui` 构建标签的测试另行运行。[后端覆盖率口径与工作流证据](acceptance/backend-coverage.md#测量口径)

## 跨端验收

用同一份源码构建 Go 和控制台，从实例的 `/` 打开页面，浏览器使用同一站点的 `/api/v1/`。沿改动涉及的用户操作核对结果。例如，部署返回任务 ID 后，等任务进入终态，再核对页面显示的状态与失败原因。两端各自的单测用于定位问题，打包版上的操作结果用于判定这条流程是否通过。

**本机回环验收。** 服务器接入与监控场景可用仓库自带的浏览器脚本。准备好 Go、前端依赖、Python 3.10+、`uv` 和 Chrome 后，按场景选择命令。脚本从当前源码构建内嵌控制台，启动临时实例和回环 SSH 服务。

```bash
cd web
# WF-01：通过 API 确认变更的 SSH 指纹，再从页面探测并刷新
uv run --script test/browser-trust.py --api-confirm
# WF-02：后台采集失败后，核对页面的离线状态与最近错误
uv run --script test/browser-trust.py --monitor-offline
```

在 `web/` 运行 `uv run --script test/browser-trust.py` 验收完整的 WF-01。脚本在同一 SSH 端口轮换主机密钥，在服务器详情核对新旧指纹，点击「确认新指纹」，再同步探测并刷新页面，确认已保存的新指纹和在线状态。`--api-confirm` 单独验证重信接口与后续页面恢复。[各场景的断言与实测记录](../web/test/frontend-coverage.md#真实前后端浏览器验收)

**双 Linux 主机验收。** 验证真实部署、重部署、卸载或定时任务时，先核对服务机 `8080` 常驻实例运行的是本次待测版本。`prepare` 从正在运行的服务复制二进制，在 `18082` 启动本轮隔离实例。每个实例都有自己的同源页面和 API。准备本机凭据文件 `web/.agents/test-backend.local.md`，按同一轮标识完成准备、操作和回收。验收时核对页面、任务与目标机日志，收尾确认两台机器的 `status` 均为 `absent` 且常驻实例仍健康。[当前测试实例](../web/.agents/test-backend.md#当前验收入口) · [双机命令、预期日志与中断恢复](../web/test/README.md#准备执行和回收)

按[验收规范 §4.4](acceptance/acceptance-spec.md#两台目标机的交叉验证)验证 M6 两台独立目标机之间的版本保护与操作隔离时，使用[开发机临时管理端和双目标机脚本](../web/test/README.md#m6-双目标机验收)。复查[第五阶段验证记录](acceptance/m6-lifecycle-verification.md)了解环境、场景及未测范围。

### M6 Compose 与 M7 备份管理

先做常规测试、`go test -race -count=1 ./internal/workload/driver ./internal/workload ./internal/backup ./internal/api`、带控制台的 `go test -tags webui ./...` 以及 `bash scripts/check-no-python-runtime.sh`（确认 `cmd/` 与 `internal/` 零 `.py` 文件、生产 Go 代码零 Python 运行时引用，覆盖全部四类工作负载与 M7 备份/恢复）。测试库和副本目录均单独建立。需要大文件及挂载证据时另跑以下命令。挂载用例仅限授权的 Linux 测试机，在系统盘有足够空间的全新临时目录中执行。命名空间建立失败时终止该组测试。

```bash
go test ./internal/backup -count=1
go test ./internal/workload/driver -count=1
bash scripts/check-no-python-runtime.sh
STACKPIER_TEST_LARGE_STREAM=1 go test ./internal/backup -count=1 -timeout 5m -v -run '^TestLibraryLargeStream$'
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go test -c -o bin/backup.test ./internal/backup
# 将 backup.test 放入测试机的空临时目录后，在该目录中运行
unshare --mount --propagation private -- env STACKPIER_TEST_PRIVATE_MOUNTS=1 STACKPIER_TEST_LARGE_STREAM=1 TMPDIR="$PWD" ./backup.test -test.v -test.timeout=300s -test.run '^(TestLinuxLibraryMounts|TestLibraryLargeStreamManySmallFiles)$'
```

**无 Python Debian root SSH 验收**：在隔离 Linux 目标机以 root SSH 执行以下完整业务矩阵；非 root（包括具备免密 sudo）仅做拒绝测试，不再做双身份完整业务矩阵。另验证旧连接原地迁移与独立业务用户：
- **M6 极简 Compose**：纯 Go 同步与直接调用 `docker compose -p stackpier-<slug>`（`up -d --build`、停止态 `up --no-start`、`start`/`stop`/`restart`、`ps -a --format json`、`logs --tail`、`keep_data` 与 `full` 都保卷卸载，后者安全删除实例目录）、路径越界拦截、`docker_unavailable` / `permission_denied` 报错。
- **M7 备份与恢复**：多实例编排备份（含 Compose `requires_running=true`）、三步导出/取回/入库后清理、断线续取不重跑、`systemd-run` 超时整树强杀、安全拦截、执行绑定与模板更新无需人工审批、四步顺序恢复（含 `restore.sh` 及无 `restore.sh` 指定空相对子目录安全解压）及旧 M7 只读冻结态显式切换。

用独立的打包版程序按下列步骤复验控制台与本轮隔离环境（浏览器夹具见[备份管理回环检查](../web/test/README.md#备份管理回环检查)）。完整判据见[验收规范 §4.6](acceptance/acceptance-spec.md#46-m7-备份管理)。

### M8 证书管理

先运行全量常规测试、竞态检查、Web 测试及下方嵌入构建。可用 `go test -count=1 ./internal/certificate/... ./internal/cloudflare ./internal/store ./internal/api ./internal/updater ./cmd/stackpier` 定位。Windows 可验证发布受限、策略、迁移和协议。目录交换和完整 HTTP 流程须在 Linux 运行。

在授权 Debian 测试机的全新私有目录准备当前 Linux 测试程序、内嵌控制台的 `stackpier-linux-amd64` 及 [loopback-certificates.py](../web/test/loopback-certificates.py)、[certificate_fixture.py](../web/test/certificate_fixture.py)。下列命令需 root、独立的挂载与网络命名空间、Python 3.11+、OpenSSL、iproute2 和 Debian 公开根目录。不要在生产机运行。先从仓库根构建材料测试程序 `CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go test -c -o bin/material.test ./internal/certificate/material`。

```bash
unshare --mount --propagation private -- bash -eu <<'M8'
disk=$(mktemp -d "$PWD/disk.XXXXXXXX")
mount -t tmpfs -o size=16m,mode=1777 tmpfs "$disk"
trap 'umount "$disk"; rmdir "$disk"' EXIT
STACKPIER_TEST_CERT_TMPFS="$disk" ./material.test -test.v -test.timeout=3m
M8
python3 -B loopback-certificates.py ./stackpier-linux-amd64
```

第一组在专用临时盘触发 ENOSPC，并用真实进程中断验证发布、恢复和删除。第二组自动建立独立网络与挂载，临时 CA、Cloudflare、DNS 只监听内部回环。程序以非特权账号运行。核对导入、接替与回退、同名 TXT、跨区签发、丢回执、清理、目录、密钥和重启恢复。浏览器步骤见[证书管理回环检查](../web/test/README.md#证书管理回环检查)。另复验 M7 业务备份及下方一次性更新客体。真实 Staging 和 Cloudflare 测试域需单独授权。

## 打包与安装验证

在仓库根目录按改动选择离线回归。在 Git Bash 或 Linux Bash 中准备 GNU Make、Git 和 Go。发布回归脚本用临时 Git 仓库和模拟的 `gh` 校验版本与附件，安装器测试在本地校验版本参数和下载选择。

```bash
bash scripts/test-publish.sh
bash scripts/test-install-offline.sh
# 在 Linux 运行下列测试，或交叉编译后放入一次性客体
# CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go test -c -o bin/updater.test ./internal/updater
go test ./internal/updater -count=1
```

Linux 下的 Go 测试覆盖模板隔离、摘要、恢复保护和进程超时。需要 root 的用例只在一次性客体中用 `./updater.test -test.v` 运行。下述 Python 脚本仅提供测试用的 HTTPS 发行源和断言，不随产品发布。

系统更新实测沿用[一次性客体步骤](../web/test/install-check.md)的宿主基线、命名空间检查及清理。使用全新的 `spbb-*` 客体，仅允许回环网络。把带 Web 的 Linux amd64 二进制 `stackpier-linux-amd64`、`scripts/install.sh`、`scripts/test-update-guest.py` 放在客体 `/root/bb`。把客体运行脚本中从 `cd v0.0.6` 开始的安装测试替换为 `python3 -I -u test-update-guest.py --disposable-guest`，通过标志为 `System update guest tests passed`。不可在宿主运行。结束后销毁整个客体并比对宿主基线。

测试在客体内用临时 TLS 证书和 hosts 模拟 GitHub，版本标签仅为夹具。核实管理端的普通用户身份、脚本进程的父进程和权限、执行时的恢复标记、每次升级的脚本执行次数，以及错误校验和拒绝执行。备份管理验收应看到 `Backup list, protection, restore and deletion passed`，覆盖旧快照、删除保护、手动回滚和模板保留。自更新验收应看到 `Consecutive updater upgrades and failed activation rollback passed`，覆盖连续切换、目标脚本异常退出、启动失败、更新服务及单元故障，核对恢复后的文件、systemd 加载结果和套接字请求。

验证控制台嵌入时，再用实际构建的产物检查同一地址的首页、静态资源、健康检查及鉴权接口。`make publish vX.Y.Z test` 会推送标签并发布测试版。它从固定的 `HEAD` 构建 Web、运行带 `webui` 标签的 Go 测试并生成 Linux amd64 二进制。待发布版本含前端改动时，单独运行该提交的 `npm test`。安装、升级和回滚的实机验收使用一次性 Linux/systemd 客体。[维护者本地发布](../README.md#维护者本地发布) · [安装器实机复跑步骤](../web/test/install-check.md)

交付时记录被测提交或已安装版本、运行的命令、环境、实际观察结果及跳过项。源码覆盖率、本机回环浏览器、双机实测和交叉编译各自注明，里程碑放行按[验收条目矩阵](acceptance/acceptance-spec.md#4-验收条目矩阵)核对。

### M6 当前生产入口与历史夹具

M3/M5 单文件成品、独立映射和服务器卷管理的接口与页面已退役，历史验收链接指向对应 Git 版本。相关测试只证明旧结构或迁移行为，不计作当前 M6 生产验收。详见[历史夹具边界](acceptance/legacy-fixtures.md)。

- 现行 Compose 两种卸载均保留命名卷、匿名卷和外部卷。Linux Go 测试 `TestM6ComposeRemovalPreservesVolumes` 经过实际 M6 API/任务路径，使用模拟 SSH；`TestComposeGoFullRemovalRefusesMountedOrReferencedDirectory` 验证挂载和引用不明时的失败保护。
- 实机复验使用两台已授权 Debian 的 root SSH，不能通过旧的 sudo 或 Python 业务执行夹具替代。实际 Docker/systemd 可执行场景和清理流程见 [Web 测试入口](../web/test/README.md)。没有可用实机、浏览器或 Open Artifacts 原生预览时，分别记录未覆盖，不用单测、静态链接检查代替实测。
