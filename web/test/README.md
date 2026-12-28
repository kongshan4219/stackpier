# 前端测试与浏览器验收

前端、后端和跨端测试的命令与适用范围见[统一测试指南](../../docs/testing.md)。本页涵盖本机回环与授权实机验收，开发机上的 `test/` 路径均相对于 `web/`。源码基线、逐文件明细、模拟 API 用例、独立 SSH 夹具的复跑命令和 WF-01 至 WF-04 实测结果见[前端覆盖率与工作流验收](frontend-coverage.md)。

## 视觉证据

- 按[可视化验收](../../docs/testing.md#可视化验收)选择场景。日常检查可通过浏览器直接采集，无需修改脚本。仅使用合成或已脱敏数据，避开密钥输入、环境变量、真实地址、私钥、请求头和原始日志，交付前逐张或逐段检查。
- 需要落盘时，在仓库根的 `bin/evidence/<本轮标识>/` 使用本轮独立空目录，以页面、状态、视口和主题命名，区分 Open Artifacts 设计画板与实际 WebUI 图；对照时同时注明画板路径、Git 提交、视口、主题和状态。日常证据不提交 Git，不单独编写验收文档。正式里程碑按[验收规范](../../docs/acceptance/acceptance-spec.md#11-一条验收如何判定通过)记录。
- [证书管理脚本](browser-certificates.py)支持下文的 `STACKPIER_CERT_EVIDENCE`，保留 `list.png`、`detail.png` 和 `narrow.png`。该开关仅适用于[证书管理回环检查](#证书管理回环检查)，执行仍需授权环境。其他场景按实际脚本能力或手动操作采集。

## 项目与工作负载回环检查

从 `web/` 选择下列命令。默认使用 Playwright Chromium，使用本机 Chrome 时可设置 `STACKPIER_BROWSER=chrome`。脚本使用临时打包版和隔离夹具。

```bash
uv run --with playwright --with asyncssh python -B test/browser-projects.py
uv run --with playwright --with asyncssh python -B test/browser-binary.py
uv run --with playwright --with asyncssh python -B test/browser-compose.py
```

- 项目目录流程在回环地址验证，用浏览器私有目录代替系统文件对话框。
- 三类 systemd 负载覆盖草稿、预览、部署、控制、中断恢复和卸载。定时任务还检查日历、手动触发、执行中拒绝部署、暂停竞争和发布失败后的停用。SSH/SFTP 在本机回环，systemd、日历解析、日志、宿主路径检查、Linux 原子移动和目录刷盘由夹具替代。
- Compose 覆盖混合项目、服务状态与日志、镜像准备失败、容器清理预览、发布失败、控制与保卷卸载。使用模拟 Docker 命令和只读 Engine 响应。可将 `STACKPIER_TEST_COMPOSE` 指向独立 Compose v2 可执行文件，离线解析 `config --format json`。

实际 systemd 行为、镜像构建与拉取、健康检查和卷操作另需授权 Linux 实机验证。

## 服务器证书同步双机检查

[M9 双机复验](../../docs/acceptance/m9-linux-verification.md#复跑与清理)说明了 `live-certificate-sync.py` 的环境、命令及清理范围。仅在两台测试机均获授权时使用。脚本为目标机建立独立的临时 SSH 服务，在 A 上运行隔离管理实例，使用合成材料验证同步，不操作工作负载。

## 证书管理回环检查

在 `web/` 下运行。参数指定已授权的 Debian 测试机和本地 Linux amd64 打包程序。使用现有测试凭据及已核实的 SSH 主机密钥，可另选 `213`。使用本机 Chrome 时设置 `STACKPIER_BROWSER=chrome`。

```bash
uv run --offline --with playwright --with asyncssh python -B test/browser-certificates.py --authorized-vm 211 ../bin/stackpier-linux-amd64
```

脚本上传测试程序与两个协议夹具，核对 SHA-256，通过 SSH 转发临时回环端口。每轮使用空库与合成材料，浏览器访问同一打包站点和 API。仅在私有挂载中替换测试进程使用的解析和信任文件。环境要求与独立 HTTP 验收见[测试指南](../../docs/testing.md#m8-证书管理)。

检查导入回执丢失、刷新、复制路径、公开链下载、两个凭据及账户、全局时间、多域名申请、强制续签、单独补清理、恢复、暂停和重开、执行筛选及删除。与磁盘指纹和模拟供应商调用次数交叉核对。可将 `STACKPIER_CERT_EVIDENCE` 指向本机独立空目录，保留列表及桌面、窄屏详情截图。结束后核实本轮 `/var/tmp/spm8-ui-*` 目录已回收。

## 备份管理回环检查

从 `web/` 执行下列命令。需本地已安装前端依赖、Go、Node.js、uv 缓存的 Playwright 和 AsyncSSH，以及 Playwright 匹配的 Chromium。使用本机 Chrome 时可设置 `STACKPIER_BROWSER=chrome`。可将 `STACKPIER_TEST_BINARY` 设为带控制台的本机候选程序绝对路径，脚本复制到临时目录后运行。未指定时使用当前工作区构建。

```bash
uv run --offline --with playwright --with asyncssh python -B test/browser-backups.py
```

脚本启动临时管理端、独立业务备份库和两个回环 SSH/SFTP 目标。浏览器操作真实接口，目标夹具模拟部署和导出协议，两个同名实例提供不同的合成内容。定时检查等待下一个自然分钟。Webhook 的测试地址由临时配置拒绝，不向外部服务发信。

- 核对模板定义审核、计划确认和明文提醒。按计划时区和 UTC 核对触发时刻，从定时记录进入批次和任务。
- 丢弃手动执行与创建导入会话的回执，检查按原键查询和页面刷新。让一名成员失败、一个副本目的地短时离线，核对部分成功、告警、单独重试以及通知重发次数。
- 从完整灾备包在另一台目标创建草稿，核对清理历史版本的影响范围及独立模板的默认授权。导入 SQL，检查保护阻止删除、文件校验、小文件下载字节、恢复草稿、清除绑定、删除及窄屏布局。

授权 Linux 机器上的实际导出、恢复和应用验证见[统一测试指南](../../docs/testing.md)。

## M6 回环中断恢复

从 `web/` 运行 `uv run --offline --with playwright --with asyncssh python -B test/loopback-recovery.py`。脚本在临时目录构建带控制台的管理端，使用两个回环 SSH/SFTP 目标和独立 SQLite。它在一个任务尚在执行时结束临时管理端，重新启动后核对两实例的版本引用，再逐步中断计划、文件、清单和发布记录的写入。另验同版修复、异常记录、身份变更和保留数据卸载。脚本模拟 systemd 和远端主机权限，不连接虚拟机。

另用两个独立目标在首次建立移入前后分别中断管理端，核对结果不明时保留绑定、已移入时只建立一次。恢复用例还覆盖中间版本缺档、两次连续中断、暂存归属、已确认的额外项自行消失、保留数据卸载回执丢失，以及整机删除遇同址新主机。

## M6 项目模板

从 `web/` 运行 `uv run --offline --with playwright --with asyncssh python -B test/browser-templates.py`。使用本机 Chrome 时设置 `STACKPIER_BROWSER=chrome`。脚本在四个独立目录中验证上传、取消确认、保留项拒绝、同名覆盖、真实读失败及全量扫描断线恢复。Windows 用字节锁制造读失败，Linux 需要以普通用户运行。流式上传按 1 KiB 和 1 GiB 两个上限分别测试恰好达到上限与多一个字节，临时盘建议预留 4 GiB。

## M6 跨资源和发布故障

从 `web/` 执行以下命令，默认从源码构建嵌入控制台的程序。若要复验已构建的交付文件，可将 `STACKPIER_TEST_BINARY` 设为已核对哈希的本机可执行文件绝对路径。夹具只复制程序到临时目录，以全新配置和数据库启动。Compose 离线解析可通过 `STACKPIER_TEST_COMPOSE` 指向 Docker Compose v2 独立程序。

```sh
uv run --offline --with playwright --with asyncssh python -B test/loopback-boundaries.py
uv run --offline --with playwright --with asyncssh python -B test/loopback-publication.py
```

第一组覆盖数据库回滚、丢失实例关系、身份文件、整机删除及回执失效。第二组覆盖表单、版本顺序、运行限制、Compose 与发布事务。两组各自使用临时 SQLite、回环 SSH 与模拟运行时。可将 `M6_CASE` 设为相应脚本末尾 `run_cases` 列出的单个用例名。完整复跑前取消该变量。

从 `web/` 运行 `M6_CASE=rename uv run --offline --with playwright --with asyncssh python -B test/loopback-boundaries.py` 验证模板改名。用运行中和保留数据的实例核对离线改名、UUID 目录、身份文件不变、重启、旧名复用、恢复改名前的数据库快照、部署和卸载。可将 `STACKPIER_LEGACY_BINARY` 指向受信任的本机 M6 结构版本 3 或 4 的可执行文件绝对路径，先用副本部署，再切换到当前源码的打包版验证升级。

## M6 并发与整机删除

从 `web/` 运行 `uv run --offline --with playwright --with asyncssh python -B test/loopback-concurrency.py`。使用本机 Chrome 时设置 `STACKPIER_BROWSER=chrome`。脚本只在临时目录运行打包版与两台回环 SSH/SFTP 目标，模拟 systemd，分别使用默认并发数和上限 2。它会强制结束自己启动的管理端，在同一数据目录重新启动，复核部署引用、清理和整机删除进度。

验收时核对两组排队与重启结果，以及「删除中断」和「删除失败」各自的 `2/5`。脚本还会在临时数据库注入清理写入故障，检查刷新后的逐版状态、重新清理和模板删除确认失效。在 Windows 上另用打开的文件阻止第二项清理，检查部分正文已删除时原操作的 `1/3` 进度。

## M6 双目标机验收

默认完整运行还对比三类 systemd 在根目录和子目录的执行结果，使用同一模板的两个 Compose 项目核对环境插值、构建隔离、镜像与卷挂载。可分别用 `M6_ONLY=locations`、`M6_ONLY=context` 定向复跑。非 root 用户与 sudo 场景另用 `M6_ONLY=sudo`，其中也会验证首次建立前已有同名路径、断链和身份文件链接。完整运行前须取消 `M6_ONLY`。

本轮使用开发机上的临时打包版管理端，另将 `.211` 和 `.213` 都作为测试目标。仅在确认两台虚拟机可用于实机部署、启停及卸载后，从 `web/` 运行 `uv run --offline --with playwright --with asyncssh python -B test/live-lifecycle.py --authorized-vms`。Chrome 可用时设置 `STACKPIER_BROWSER=chrome`。依赖本机受信任的 SSH 主机密钥、下文的本地凭据文件、仓库根目录的 `test-artifacts/` 副本来源和 `.213` 的 `busybox:1.37.0` 镜像。

脚本以随机 `spm6` 前缀创建受管目录与实例，使用本机 TCP 转发隔离 B 的断线场景。A 在用 v2、B 在用 v4 时正常停止临时管理端，分别在 B 离线和重新连通时恢复同一份临时 SQLite 备份。核对部署关系状态、删除保护和锁定模板的历史清理边界。Windows 上用独立进程组向临时管理端发送 Ctrl+Break，需在支持控制台信号的终端运行。

完整运行还会用相同标识分别验证两台机器上的运行数据、保留数据卸载和重部署冲突。Compose 就绪测试只将临时管理端的等待时间设为 3 秒。在 B 使用已有的 BusyBox 镜像部署两个包含同名服务的项目。等待失败后检查两副本日志、健康恢复和原任务状态，再恢复管理端默认配置。已授权的环境可设置 `M6_ONLY=bounds` 单独运行该场景。

其余检查覆盖五个样例、混合 Compose、整机预检查失败和重试、保卷及外部挂载、同址重建。测试脚本遇到明确的 `server_busy` 时限时等待，重新预览后再提交。已受理的操作只查询进度。收尾时先完成实例卸载，再移除本轮专属测试镜像、卷和外部挂载夹具。按随机前缀核对两台机器的目录、单元、容器、网络、卷与镜像。既有的 `8080` 服务不参与本轮部署。

从 `web/` 运行 `uv run --offline --with playwright --with asyncssh python -B -m unittest discover -s test -p test_live_lifecycle.py` 可离线验证预览与提交占用、异常收尾顺序和残留检测。测试使用模拟接口与 SSH 端点，不连接虚拟机。

### 非 root 实测

单独设置 `M6_ONLY=sudo` 后运行同一条 `live-lifecycle.py --authorized-vms` 命令，常规全量运行跳过本项。只在授权范围包含临时账号、sudo、文件属性和挂载操作的隔离测试机使用。B 需具备 `sudo`、`visudo`、`chattr` 及绑定挂载能力。A 只做清点。

脚本在 B 使用随机测试名创建临时系统用户，公钥仅允许本次开发机来源。临时 sudo 规则在 10 分钟后过期，允许以 root 执行目录检查和 Python 远端程序，期间应按 root 权限保护测试会话。脚本使用 `nobody` 运行服务，给测试实例的 `.env` 临时加不可修改属性制造发布失败，并用符号链接和绑定挂载验证边界。正常收尾会检查临时用户、组、`/run/<测试名>` 和 `/etc/sudoers.d/<测试名>` 均已移除。意外中断时按输出的测试名复查这些资源和 `/opt/<测试名>` 下的挂载，核实归属后再清理。

## 两台测试机的分工

| 位置 | 准备和用途 | 收尾检查 |
| --- | --- | --- |
| 服务机 `192.168.5.211` | `stackpier.service` 在 `8080` 提供已安装版本。浏览器验收从该版本复制可执行文件，在 `18082` 启动独立实例，使用本轮自己的配置、SQLite、成品和映射源。 | 临时服务退出、`18082` 释放、本轮目录消失，`8080` 健康检查仍返回 `ok`。 |
| 目标机 `192.168.5.213` | 通过 SSH 登记为本轮唯一目标。systemd 和 Docker Compose 承载工作负载，`managed_root` 使用 `/opt/sp-web-<run>`。 | 本轮单元、计时器、容器、Compose 网络及工作目录已清理，原有镜像、容器和卷与准备前一致。 |
| 开发机 | 在 `web/` 执行下列命令。准备好 Python、`uv`、Chrome 和两台机器的可信 SSH 主机密钥。双机脚本在运行时读取用户在开发机上提供的 `web/.agents/test-backend.local.md`（相对于仓库根，已由 Git 忽略）。 | 浏览器退出测试会话，保留本轮结果。 |

## 准备、执行和回收

本地凭据表有三行，第一列分别为 `` 当前后端 `master_key` ``、`SSH 用户` 和 `SSH 密码`，第二列的值用反引号包裹。当前环境使用同一组 root SSH 凭据连接两台机器。`prepare` 在隔离实例配置中写入当前测试密钥，浏览器脚本从本机文件读取密钥和 SSH 密码。

每轮选一个新的短标识，例如 `qa1209a`，并在本轮所有命令中使用同一个值。先确认 `.211:8080/api/v1/health` 正常，再核对 `.213` 的 `docker compose version`、`docker image inspect busybox:1.37.0`、`docker ps -a`、`docker network ls`、`docker volume ls` 和 `systemctl list-unit-files 'stackpier-*'`。记录基线，按本轮标识判断新增资源。

```bash
RUN="qa$(python -c 'import secrets; print(secrets.token_hex(5))')"
echo "$RUN"
uv run --no-project --with paramiko python test/browser-env.py prepare "$RUN" &&
uv run --no-project --with paramiko python test/browser-env.py status "$RUN" &&
uv run --script test/browser-smoke.py --run "$RUN" &&
uv run --no-project --with paramiko python test/browser-env.py clean "$RUN" &&
uv run --no-project --with paramiko python test/browser-env.py status "$RUN"
```

手工执行时，从准备完成的实例打开 `http://192.168.5.211:18082/`。使用新的浏览器上下文，确认弹出「输入访问密钥」且没有演示入口。输入本轮实例的密钥，验证通过后刷新页面，应继续显示总览。通过「服务器」添加 `.213:22`、填写本轮 `managed_root`，连接探测成功后再上传成品并执行下表。结束时退出会话，重新打开应再次要求密钥。

### WF-04 控制端停机期间的自主调度

在 `18082` 空闲时单独开一轮，沿用上面的双机基线和凭据。在 `web/` 的 Bash 中执行下列命令。记下打印的 `RUN` 供中断恢复使用。目标机 systemd 需要向计时器启动的服务提供 `TRIGGER_UNIT` 和 `TRIGGER_TIMER_MONOTONIC_USEC`。

```bash
RUN="wf04-$(python -c 'import secrets; print(secrets.token_hex(5))')"
echo "$RUN"
uv run --no-project --with paramiko python test/browser-env.py prepare "$RUN" &&
uv run --script test/browser-smoke.py --run "$RUN" --offline-timer &&
uv run --no-project --with paramiko python test/browser-env.py clean "$RUN" &&
uv run --no-project --with paramiko python test/browser-env.py status "$RUN"
```

1. 浏览器登记并探测 `.213`。脚本取得两机轮次锁、核对所有权后，通过页面部署本轮每分钟计时器。部署任务成功且页面显示「已启用」后，脚本停止 `.211` 上对应的临时单元，保留原配置和 SQLite，并在等待期间绑定 `18082` 的地址，不监听连接。
2. 临时单元被 systemd 回收且 `18082` 拒绝连接后，在 `.213` 读取 boot ID 和单调时钟下界。等待 135 秒后在 `.213` 读取上界，再确认控制端仍离线。这个窗口覆盖每分钟计划及 systemd 默认的 60 秒精度余量。
3. 脚本核对原可执行文件、配置和数据库的设备号与 inode，按准备时的参数启动同一轮实例。浏览器重新加载原工作负载 ID 并点击「读取日志」。通过需要页面显示同一条 journal 消息，含本轮 timer 名、相同 boot ID、systemd invocation ID 和映射值 `smoke-v1`，且满足 `下界 < timer 触发时刻 ≤ 脚本执行时刻 < 上界`。两个时刻均为 `.213` 的单调微秒值。验收输出记录窗口和匹配的完整消息，可随执行记录保存。
4. 浏览器随后卸载计时器、清除映射和服务器登记并退出。`clean` 回收计时戳和两机目录。最后一次 `status` 应显示两机均为 `phase=absent`，按上面的基线复查宿主。

中断后先用原 `RUN` 查询 `status`。若显示 `phase=offline`（退出码 3），执行下面第一条恢复原实例。实例 `ready` 且已有本轮服务器登记时，等待在途任务结束，执行第二条回收业务数据，然后执行上面的 `clean` 和 `status`。若尚未登记服务器，可直接走 `clean`。重新验收时另选新轮次。

```bash
uv run --no-project --with paramiko python test/browser-env.py resume "$RUN"
uv run --script test/browser-smoke.py --run "$RUN" --cleanup-only
```

### 安装器验收

在 `.211` 记录 `VERSION`、`systemctl show stackpier.service -p InvocationID -p MainPID` 和 `8080` 健康状态。安装测试在同机独立的 systemd 客体内运行；搭建、运行、异常回收和宿主复验的完整命令见[安装器实机测试流程](install-check.md)。

首次安装、升级和回滚用一次性 Linux amd64 客体执行。客体需要 systemd 作为 PID 1、独立的 `/opt`、账号库和网络。将同一 Release 的 `stackpier-linux-amd64`、版本化 `install.sh`、`SHA256SUMS` 以及同版本的[安装器测试脚本](../../scripts/test-install.sh) 放入客体测试目录，执行以下命令。

```bash
sha256sum -c SHA256SUMS
bash test-install.sh --disposable-vm ./stackpier-linux-amd64 ./install.sh
```

以退出码 `0` 和 `Installation black-box tests passed` 为通过。该脚本把 Release 下载重定向到本地夹具，测试真实的安装、升级和回滚。测试服务和备份留在客体内，成功或失败后都应销毁本轮客体及其临时磁盘，再复核 `.211` 的原服务。

## 准备测试数据

以下映射目标流程仅适用于 M5 历史版本，当前控制台已撤销服务器存储入口。

1. 通过上述当前测试入口验证访问密钥后，选一台已登记的 Linux 测试服务器。三个 systemd 用例需要可用的 systemd 和 journal，SSH 账号使用 root 或已配置的免密 sudo。Compose 用例需要可访问的 Docker Engine、Docker Compose v2 和 `busybox:1.37.0` 镜像。四例均无需开放业务端口。
2. `prepare` 会将本仓库的映射源复制到 `.211` 本轮实例目录下的 `stackpier-smoke-input/`。初始 `message.txt` 的内容为 `smoke-v1`。文件映射读取该目录内的文件，目录映射读取整个目录。成品文件则从开发机通过浏览器上传。[映射源](mapping-source/)
3. 自动化会按轮次生成 slug。手工复现也使用相同名字，便于按轮次回收 systemd 单元、计时戳和 Compose 资源。下表的 `<tag>` 是 run 的 SHA-256 小写十六进制前 10 位，可用 `python -c "import hashlib;print(hashlib.sha256(b'qa1209a').hexdigest()[:10])"` 计算。新建表单时让名称与 slug 相同，选择本轮服务器，只填下表指定的一种映射。

## 表单与预期日志

| 类型和建议 slug | 表单配置 | 数据映射（整行复制） | 首次部署后的预期日志 |
| --- | --- | --- | --- |
| `binary` · `web-binary-<tag>` | 在「成品库」上传 [heartbeat.sh](binary/heartbeat.sh)，名称 `heartbeat-<tag>`、版本 `1.0.0`。在「部署成品」中选择本次上传项，部署期望选「运行」。 | **文件映射** `stackpier-smoke-input/message.txt:smoke-data/message.txt` | 每 10 秒一行 `stackpier-smoke-binary smoke-v1` |
| `systemd_service` · `web-service-<tag>` | 把 [exec-start.txt](systemd-service/exec-start.txt) 的整行命令粘到「启动命令（ExecStart）」，部署期望选「运行」。 | **文件映射** `stackpier-smoke-input/message.txt:smoke-data/message.txt` | 每 10 秒一行 `stackpier-smoke-service smoke-v1` |
| `docker_compose` · `web-compose-<tag>` | 把 [compose.yaml](docker-compose/compose.yaml) 全文粘到「Compose YAML」，部署期望选「运行」。目标机需要拉取镜像时勾选「启动前拉取镜像」。 | **目录映射** `stackpier-smoke-input:smoke-data` | 每 5 秒一行 `stackpier-smoke-compose smoke-v1` |
| `systemd_timer` · `web-timer-<tag>` | 计划格式选 `Cron`，表达式填 `* * * * *`（每分钟）。把 [run.sh](systemd-timer/run.sh) 全文粘到「脚本内容」，启动命令留空，部署期望选「启用」。 | **文件映射** `stackpier-smoke-input/message.txt:smoke-data/message.txt` | 每次执行一行 `stackpier-smoke-timer smoke-v1` |

## 核对部署与重部署

完整浏览器脚本会在本轮服务器探测成功后临时启用监控，最多等 90 秒取得首个样本，再核对三个时间范围并停采。在 service 草稿上，它先将 `stackpier-smoke-input` 目录作为文件源，核对部署失败的任务详情，然后改回 `stackpier-smoke-input/message.txt`。三个常驻负载会各停止、启动一次，定时计划会停用、启用一次，每一步都检查本次任务和页面观测状态。

1. 保存后点击「部署」，等任务成功。打开任务详情，在「映射执行结果」核对目标和「已确认」。前三类工作负载预期为 `running`，定时任务预期为 `enabled`。定时任务可点「立即触发」，等任务成功后点「读取日志」，按上表核对输出。其余三类直接读取日志。
2. 打开该服务器的「服务器存储」，在映射目标中核对绝对路径和「已同步」。文件映射的目标以 `/smoke-data/message.txt` 结尾，Compose 目录映射以 `/smoke-data` 结尾。Compose YAML 将该目录只读挂载到容器内的 `/smoke-data`。
3. 在开发机运行 `uv run --no-project --with paramiko python test/browser-env.py update-source "$RUN"`，将 `.211` 本轮的源文件更新为 `smoke-v2`。对一个已部署的工作负载先重启（定时任务用「立即触发」），读取最新日志，仍应看到 `smoke-v1`。再点「重新部署」，等任务成功并产生下一条日志（定时任务可再次触发），同一标记后的值应变为 `smoke-v2`。逐个重新部署其他用例时，各自在部署后读到新值。

目录映射会镜像整个源目录，重新部署时会删除远端 `smoke-data` 中源端没有的内容。复测时始终使用这份专用测试目录。

## 卸载与清理

1. 在工作负载详情执行「卸载」，等任务成功。工作负载记录随之移除。若同机同时部署了本轮的 service 和 binary，先卸载其中一个，再读取另一个的最新心跳，可核对 systemd 卸载的作用范围。
2. 回到「服务器存储」查看已解除关联的目标。卸载会保留已同步的文件或目录。测试数据可以丢弃时，核对服务器、slug 和完整目标路径，选择「删除远端内容」并输入清单显示的绝对路径。确认删除回执后，再按需「删除历史记录」。只删历史记录会保留远端数据，并失去通过该记录清理数据的入口。
3. 删除本轮成品和服务器登记，退出浏览器会话。运行 `clean` 回收两台机器上的临时目录和服务，隔离数据库中的任务历史也随之清除。
4. 若部署超时、断线或测试中止，先用同一轮标识运行 `status`，打开 `18082` 的「任务记录」检查已有任务。等任务进入终态后，运行 `uv run --no-project --with playwright --with paramiko python test/browser-smoke.py --run "$RUN" --cleanup-only` 回收已创建的业务数据，再运行 `clean`。若中止在登记服务器之前，可直接运行 `clean`。遇到挂载或资源占用，按任务和完整路径核对后处理并重试。最后确认两台 `status` 均显示 `phase=absent` 并复核基线。

## 双机实测记录（2026-12-09）

`v0.0.6` 在 `.211` 运行。最终轮次 `qa1209c` 用新的 Chrome 会话完成无效密钥拒绝、登录与刷新、SSH 探测、成品哈希核对、四类部署、四条映射、`smoke-v1` 日志和 `smoke-v2` 重部署。卸载后逐条删除远端映射与历史，清除成品和服务器登记，退出并复查密钥提示。

回收后，两台 `status` 均为 `absent`。`.211:18082` 拒绝连接，`:8080` 返回 `200` 和 `ok`，常驻服务的 PID 与 InvocationID 与测试前一致。`.213` 无本轮单元、计时戳、容器和网络；原有卷 `sp-ext-vol` 及两个镜像仍在。安装器在独立客体内完成黑盒流程，模拟 Release 下载及跨启动恢复的范围见[安装验收记录](install-check.md)。

## 服务器文件管理回环检查

在 web 目录运行 `uv run --with playwright --with asyncssh python -B test/browser-server-files.py`。可指定 `STACKPIER_BROWSER=chrome`，用 `STACKPIER_FILES_EVIDENCE` 指向本轮独立截图目录。夹具构建临时打包版，使用独立数据库和回环 SSH/SFTP，模拟 Linux 命令。覆盖两种入口、缺失目录、确认编辑、并发冲突、短上传、二进制、超限下载、重命名、删除、主题和窄屏。实际权限、挂载和生命周期仍需 Debian 验收。
