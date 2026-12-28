# 前端测试与浏览器验收

前端、后端和跨端测试的命令与适用范围见[统一测试指南](../../docs/testing.md)。本页涵盖本机回环与授权实机验收，开发机上的 `test/` 路径均相对于 `web/`。源码基线、逐文件明细、模拟 API 用例、独立 SSH 夹具的复跑命令和 WF-01 至 WF-04 实测结果见[前端覆盖率与工作流验收](frontend-coverage.md)。

## 视觉证据

- 按[可视化验收](../../docs/testing.md#可视化验收)选择场景。日常检查可通过浏览器直接采集，无需修改脚本。仅使用合成或已脱敏数据，避开密钥输入、环境变量、真实地址、私钥、请求头和原始日志，交付前逐张或逐段检查。
- 需要落盘时，在仓库根的 `bin/evidence/<本轮标识>/` 使用本轮独立空目录，以页面、状态、视口和主题命名，区分 Open Artifacts 设计画板与实际 WebUI 图；对照时同时注明画板路径、Git 提交、视口、主题和状态。日常证据不提交 Git，不单独编写验收文档。正式里程碑按[验收规范](../../docs/acceptance/acceptance-spec.md#11-一条验收如何判定通过)记录。
- [证书管理脚本](browser-certificates.py)支持下文的 `STACKPIER_CERT_EVIDENCE`，保留 `list.png`、`detail.png` 和 `narrow.png`。该开关仅适用于[证书管理回环检查](#证书管理回环检查)，执行仍需授权环境。其他场景按实际脚本能力或手动操作采集。

## 项目与工作负载回归

从 `web/` 运行：

```bash
uv run --with playwright --with asyncssh python -B test/browser-projects.py
uv run --with playwright --with asyncssh python -B test/browser-server-files.py
```

M6/M7 生产路径以 Linux Go 测试、当前 WebUI 前端测试、授权实机脚本复验为准。旧 Python 驱动回环脚本已退出维护；不要以旧夹具代替当前 Go 驱动。历史证据保留在相应提交及验收文档中。

```bash
# Linux 仓库根目录
go test -count=1 ./internal/workload/driver ./internal/workload ./internal/api ./internal/backup
go test -race -count=1 ./internal/workload/driver
bash scripts/check-no-python-runtime.sh
```

重点核对 `TestM6RuntimeRoutes`、M6 Compose 保卷卸载、挂载和剩余引用拦截、整机删除与 M7 恢复回归。真实 Docker/systemd 测试不得以 skip 计作通过。

## 服务器证书同步双机检查

[M9 双机复验](../../docs/acceptance/m9-linux-verification.md#复跑与清理)说明了 `live-certificate-sync.py` 的环境、命令及清理范围。仅在两台测试机均获授权时使用。脚本为目标机建立独立的临时 SSH 服务，在 A 上运行隔离管理实例，使用合成材料验证同步，不操作工作负载。

## 证书管理回环检查

在 `web/` 下运行。参数指定已授权的 Debian 测试机和本地 Linux amd64 打包程序。使用现有测试凭据及已核实的 SSH 主机密钥，可另选 `213`。使用本机 Chrome 时设置 `STACKPIER_BROWSER=chrome`。

```bash
uv run --offline --with playwright --with asyncssh python -B test/browser-certificates.py --authorized-vm 211 ../bin/stackpier-linux-amd64
```

脚本上传测试程序与两个协议夹具，核对 SHA-256，通过 SSH 转发临时回环端口。每轮使用空库与合成材料，浏览器访问同一打包站点和 API。仅在私有挂载中替换测试进程使用的解析和信任文件。环境要求与独立 HTTP 验收见[测试指南](../../docs/testing.md#m8-证书管理)。

检查导入回执丢失、刷新、复制路径、公开链下载、两个凭据及账户、全局时间、多域名申请、强制续签、单独补清理、恢复、暂停和重开、执行筛选及删除。与磁盘指纹和模拟供应商调用次数交叉核对。可将 `STACKPIER_CERT_EVIDENCE` 指向本机独立空目录，保留列表及桌面、窄屏详情截图。结束后核实本轮 `/var/tmp/spm8-ui-*` 目录已回收。

## M7 备份与恢复实机检查

当前备份使用脚本式 M7 及 Go 驱动。开发机运行测试控制程序（Python 仅限测试），实际业务在两台已授权 Debian VM 上使用原始打包程序与 root SSH。先运行上述 Go 测试，再按 `live-backup.py --authorized-vms` 复验真实业务；使用 `M7_ONLY` 选择脚本已定义的场景，测试结果仅覆盖实际执行的范围。镜像、数据库样本和回收要求见[统一测试指南](../../docs/testing.md)。

## M6 项目模板

从 `web/` 运行 `uv run --offline --with playwright --with asyncssh python -B test/browser-templates.py`。使用本机 Chrome 时设置 `STACKPIER_BROWSER=chrome`。脚本在四个独立目录中验证上传、取消确认、保留项拒绝、同名覆盖、真实读失败及全量扫描断线恢复。Windows 用字节锁制造读失败，Linux 需要以普通用户运行。流式上传按 1 KiB 和 1 GiB 两个上限分别测试恰好达到上限与多一个字节，临时盘建议预留 4 GiB。

## M6 双目标机验收

默认完整运行还对比三类 systemd 在根目录和子目录的执行结果，使用同一模板的两个 Compose 项目核对环境插值、构建隔离、镜像与卷挂载。可分别用 `M6_ONLY=locations`、`M6_ONLY=context` 定向复跑。两台机器都使用 root SSH；非 root 或 sudo 注册请求应在 API 层拒绝。完整运行前须取消 `M6_ONLY`。

本轮使用开发机上的临时打包版管理端，另将 `.211` 和 `.213` 都作为测试目标。仅在确认两台虚拟机可用于实机部署、启停及卸载后，从 `web/` 运行 `uv run --offline --with playwright --with asyncssh python -B test/live-lifecycle.py --authorized-vms`。Chrome 可用时设置 `STACKPIER_BROWSER=chrome`。依赖本机受信任的 SSH 主机密钥、下文的本地凭据文件、仓库自带的合成 `m6_samples.py`和 `.213` 的 `busybox:1.37.0` 镜像。

脚本以随机 `spm6` 前缀创建受管目录与实例，使用本机 TCP 转发隔离 B 的断线场景。A 在用 v2、B 在用 v4 时正常停止临时管理端，分别在 B 离线和重新连通时恢复同一份临时 SQLite 备份。核对部署关系状态、删除保护和锁定模板的历史清理边界。Windows 上用独立进程组向临时管理端发送 Ctrl+Break，需在支持控制台信号的终端运行。

完整运行还会用相同标识分别验证两台机器上的运行数据、保留数据卸载和重部署冲突。Compose 就绪测试只将临时管理端的等待时间设为 3 秒。在 B 使用已有的 BusyBox 镜像部署两个包含同名服务的项目。等待失败后检查两副本日志、健康恢复和原任务状态，再恢复管理端默认配置。已授权的环境可设置 `M6_ONLY=bounds` 单独运行该场景。

其余检查覆盖五个样例、混合 Compose、整机预检查失败和重试、保卷及外部挂载、同址重建。测试脚本遇到明确的 `server_busy` 时限时等待，重新预览后再提交。已受理的操作只查询进度。收尾时先完成实例卸载，再移除本轮专属测试镜像、卷和外部挂载夹具。按随机前缀核对两台机器的目录、单元、容器、网络、卷与镜像。既有的 `8080` 服务不参与本轮部署。

从 `web/` 运行 `uv run --offline --with playwright --with asyncssh python -B -m unittest discover -s test -p test_live_lifecycle.py` 可离线验证预览与提交占用、异常收尾顺序和残留检测。测试使用模拟接口与 SSH 端点，不连接虚拟机。

## 两台测试机的分工

- `.211`、`.213` 都是授权 Debian 测试目标；对照测试前后的容器、网络、卷、镜像、systemd 单元和目录清单。
- Windows 仅作为构建、浏览器和 SSH/SCP 桥接。Go 测试以及 Linux 服务、真实 Docker / systemd 操作在 Linux 执行，不覆盖 `.211:8080` 常驻实例。
- 历史 M5 `browser-smoke.py` 和配套环境脚本不再执行；当前 M6/M7 见本页现行入口。

### 安装器验收

在 `.211` 记录 `VERSION`、`systemctl show stackpier.service -p InvocationID -p MainPID` 和 `8080` 健康状态。安装测试在同机独立的 systemd 客体内运行；搭建、运行、异常回收和宿主复验的完整命令见[安装器实机测试流程](install-check.md)。

首次安装、升级和回滚用一次性 Linux amd64 客体执行。客体需要 systemd 作为 PID 1、独立的 `/opt`、账号库和网络。将同一 Release 的 `stackpier-linux-amd64`、版本化 `install.sh`、`SHA256SUMS` 以及同版本的[安装器测试脚本](../../scripts/test-install.sh) 放入客体测试目录，执行以下命令。

```bash
sha256sum -c SHA256SUMS
bash test-install.sh --disposable-vm ./stackpier-linux-amd64 ./install.sh
```

以退出码 `0` 和 `Installation black-box tests passed` 为通过。该脚本把 Release 下载重定向到本地夹具，测试真实的安装、升级和回滚。测试服务和备份留在客体内，成功或失败后都应销毁本轮客体及其临时磁盘，再复核 `.211` 的原服务。

## 历史 M5 手工流程

早期成品上传、数据映射和卷清单相关流程已退役。通过 Git 历史查阅旧版测试步骤，不在当前 API 或 WebUI 上复跑。当前部署使用目录模板，卸载保留 Docker 卷和外部挂载来源；本轮专用卷仅由测试清理逻辑在核对归属后回收。

## 双机实测记录（2026-12-09）

`v0.0.6` 在 `.211` 运行。最终轮次 `qa1209c` 用新的 Chrome 会话完成无效密钥拒绝、登录与刷新、SSH 探测、成品哈希核对、四类部署、四条映射、`smoke-v1` 日志和 `smoke-v2` 重部署。卸载后逐条删除远端映射与历史，清除成品和服务器登记，退出并复查密钥提示。

回收后，两台 `status` 均为 `absent`。`.211:18082` 拒绝连接，`:8080` 返回 `200` 和 `ok`，常驻服务的 PID 与 InvocationID 与测试前一致。`.213` 无本轮单元、计时戳、容器和网络；原有卷 `sp-ext-vol` 及两个镜像仍在。安装器在独立客体内完成黑盒流程，模拟 Release 下载及跨启动恢复的范围见[安装验收记录](install-check.md)。

## 服务器文件管理回环检查

在 web 目录运行 `uv run --with playwright --with asyncssh python -B test/browser-server-files.py`。可指定 `STACKPIER_BROWSER=chrome`，用 `STACKPIER_FILES_EVIDENCE` 指向本轮独立截图目录。夹具构建临时打包版，使用独立数据库和回环 SSH/SFTP，模拟 Linux 命令。覆盖两种入口、缺失目录、确认编辑、并发冲突、短上传、二进制、超限下载、重命名、删除、主题和窄屏。实际权限、挂载和生命周期仍需 Debian 验收。
