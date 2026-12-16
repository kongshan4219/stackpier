# M8 证书管理验收记录

2026-12-17，`feat/m8-certificate-management`。按[验收规范 §3.1、§3.2](acceptance-spec.md#3-里程碑发布门槛)和 [§4.7](acceptance-spec.md#47-m8-证书管理)核对，**12 项必过条目、21 个子场景通过**。结论覆盖本地构建、模拟外部协议、隔离 Linux 实机和打包版同站点。未向公网 CA 下单或写入真实 DNS，未切换生产服务。

- [被测版本与隔离范围](#被测版本与隔离范围)
- [逐项判定](#逐项判定)
- [双机中断与文件证据](#双机中断与文件证据)
- [打包版控制台](#打包版控制台)
- [自动化与既有功能回归](#自动化与既有功能回归)
- [复验和清理](#复验和清理)

## 被测版本与隔离范围

计划基线为 `76618b3`。实现、迁移、安装器和复验脚本来自同一提交 `7658bc3503e11cfe537d92788f5aead816950bb9`。从该提交归档，按 [Makefile](../../Makefile) 的嵌入步骤构建，未执行打标签或发布操作。下表为带 `webui` 标签的产物。

| 目标 | SHA-256 | 用途 |
| --- | --- | --- |
| Linux amd64，CGO 关闭 | `407806a45827de91dc99c173d36729e4ba23ce56baa42a7eb6d93ed7e70fb6fb` | 两台虚拟机，证书 HTTP、Chrome、系统更新客体 |
| Windows amd64 | `05d0458e2d8928cb6a114bf6adc755067408e902466ceafd4527e81d405864c4` | M7 备份控制台和双机恢复 |

- Windows 使用 Go 1.26.0、Node.js 26.13.0、npm 11.20.0、Chrome 158。两台虚拟机分别为 `192.168.5.211` 和 `192.168.5.213`，均为 Debian 13.7、Linux 6.12.111+deb13-amd64。竞态检查使用 .213 的 Go 1.27.4 和离线依赖。
- [协议夹具](../../web/test/certificate_fixture.py)在独立网络和挂载命名空间中提供 HTTPS CA、Cloudflare 和 DNS，只有回环网络。每轮新建凭据、账户、测试根、配置、SQLite 和证书目录。发布使用真实程序、X.509、文件系统及非特权 UID/GID 65534。测试信任材料只在该命名空间内可见。通知使用可控投递器和已有 Webhook 防护测试。
- .211 的标准安装、升级和回滚只在一次性 `systemd-nspawn` 客体执行。启动前核实网络、用户、PID、挂载、cgroup 命名空间均与宿主分离，客体只有回环接口，无宿主 Docker 套接字。M7 另用合成业务数据和专用 SSH 测试项目。

## 逐项判定

以下每行均通过。用例名可在[证书模块](../../internal/certificate)、[Cloudflare](../../internal/cloudflare)、[HTTP](../../internal/api/certificates_test.go)、[存储](../../internal/store/m8_upgrade_test.go)和[更新器](../../internal/updater)中定位。复跑入口见[测试指南](../testing.md#m8-证书管理)。

| 条目 | 核验结果与证据 |
| --- | --- |
| AT-31 | 两机均从空服务器、空工作负载导入、申请、续签、恢复和删除。打包版可复制路径、下载公开链、筛选执行和刷新回查。没有远端任务、部署或重载请求。见下方浏览器记录和 `TestCertificateHTTPFlow`。 |
| AT-32 | 根域、泛域及第二个 Zone 进入同一证书。两个 Token 分区使用，同名 TXT 并存，预检零写入。子区不可见、借用值、已生效的授权、并发订单和清理依赖见 `TestDelegationStopsPreflight`、`TestConcurrentSharedValue`、`TestCrossZoneIssuanceAndPreciseCleanup`。 |
| AT-33 | 完整链、拆分链等价，手动导入可转 ACME。P-256 和 RSA 2048 均签发，原单保留密钥，新单更换。拒绝错配、缺链、链顺序错误、加密私钥、无效时间或用途、私有根及不符的 SAN。见 `TestValidateChainPairAndExactSAN`、`TestWrongSANIsRejected` 和双机反例。 |
| AT-34 | 相同材料重导跳过，换链可区分。最近 3 版、当前及在途引用受保护。拒绝过期、域名不足或删除受保护版本。恢复后路径不变，续签暂停，提醒继续。见 `TestIdenticalLeafDistinctChain`、`TestPublishRestoreRetentionAndRemoval`。 |
| AT-35 | 可控时钟验证上海 02:00 和改时、错过多日只补最近一次、回拨去重及窗口独立唤醒。90 天和 30 天的默认窗口为 15 天和 10 天，短证书上限为有效期的三分之一。失败按 1、6、12、24 小时退避，修改策略仍受供应商时限约束。见 `TestLastDailySlot`、`TestWindowWakeAndRetryEligibility`、`TestChangedPolicyCannotBypassProviderTime` 及下方时限核对。 |
| AT-36 | 暂停保留版本，可手动续签且保持暂停。目录名不符、挑战未决及过期确认均拒绝。彻底删除后名称可复用，外部副本、账户和共用凭据保留。15、7、3、1 天及过期按最紧急阈值去重，首次失败、连续失败及恢复分别核对，成功发布抑制旧版提醒。见 `TestPausedWithoutProvider`、`TestExpiryEventsAndIndependentDelivery` 和双机删除。 |
| AR-12 | 在 TXT 写入、验证提交、CSR 提交、下载和删除回执处中断，恢复已知订单，建单响应丢失转待核实。拒绝按名称删记录，遇外部修改或多匹配即停止。见下方计数、`TestRecoverProtocolInterruptions`、`TestIndependentCleanupRefusesExternalEdits`、`TestAmbiguousCreateDoesNotAuthorizeOrDelete`。 |
| AR-13 | 两机逐点终止进程，复验重启补记、交换、磁盘写满、并发读取及删除范围。客体禁用目录交换后阻止新发布，原文件不变。见 `TestLinuxProcessCrash`、`TestLinuxFullDisk`、`TestLinuxPinnedReaderAndPathConflict` 和下方实测。 |
| AR-14 | 新库直接建立结构 7，结构 6 迁移失败可重试，重开不重复，拒绝空文件、未知和过新库。旧流程接替及回退保留其他定时职责。实际快照可恢复，缺少摘要、密钥或版本不兼容时拒绝。恢复冻结未决外部操作，不按旧快照重放。见 `TestM8MigrationRetryAndReopen`、`TestPlatformRestoreFreezesExternalWriteAndReusesReceipt` 及更新客体。 |
| SEC-09 | 泛域名默认去掉 `*.`，可自定目录。校验目录身份、权限和跨证书归属。拒绝回退、目录占用、软硬链接、同设备绑定挂载及不明内容。无权进程不能读取私钥。见 `TestDomainsAndDirectory`、`TestRejectUnknownDirectory`、`TestReconcileOnlyKnownFileIdentities` 与双机文件检查。 |
| SEC-10 | 跨账号轮换拒绝，合法轮换后旧确认失效。引用期间不可删除，未显式提供凭据不能继承环境 Token。正式实例拒绝 Staging 与测试信任链。缺钥、换钥、密文串换时保留现场。见 `TestExplicitCredentialsAndPagination`、`TestCredentialRotationPreservesZoneAndSecrets`、`TestVaultBindingAndLoss`。 |
| SEC-11 | DNS 清理和通知独立重试，不触发重签。错误、SDK 返回、执行、页面、URL、Web 存储、日志、证书业务表和 Webhook 不含测试秘密。模板、业务库及 Web 静态文件不暴露证书私有区。见 `TestCertificateStorageDisjoint`、`TestFailedWebhookRetryDoesNotReopenOrder`、`TestWebhookPolicyAndBoundedResponses` 及下方负例。 |

## 双机中断与文件证据

每台各运行一轮 [loopback-certificates.py](../../web/test/loopback-certificates.py)。下表执行 ID 取前 8 位，叶证书 DER 的 SHA-256 取前 16 位。每次都用完整摘要比对接口与磁盘，另以 OpenSSL 核对密钥配对与链顺序。首次导入后、换版并重启后、恢复后均复查目录 inode。

| 核对点 | .211 | .213 |
| --- | --- | --- |
| 旧流程导入 V1 | `81fe0da398d476f3`，153183 | `8e3fa0b6bf1c9d54`，526290 |
| 导入 V2，重启前后一致 | `58baf10dc00bbbff`，153192 | `9c6c250423026146`，526299 |
| 历史恢复 V1 | `81fe0da398d476f3`，153177 | `8e3fa0b6bf1c9d54`，526284 |
| 跨区申请 V1 | `14992575`，指纹 `015eab62da1b3508` | `130897ba`，指纹 `9ca028469a830d1e` |
| V2 已发布，清理受阻后单独重试 | `714f48cb` → `222264a7` | `a2e7233d` → `d3600472` |
| V3–V7 五个中断点依次恢复 | `b46d5e8c`、`45ea6d55`、`f7ad6e8d`、`f515fd8c`、`72a0700c` | `2e4cddeb`、`243cb703`、`ad57ebfa`、`16849ab1`、`9bf5b931` |
| V7 叶证书与目录 | `3f8b8611cf90f9be`，153227 | `c6d0d7520361e91f`，526362 |
| 建单结果未知 | `e69a49d7`，`needs_review` | `8155b2f1`，`needs_review` |

**协议中断。** 在模拟服务已经处理请求、管理端尚未取得结果时强制结束管理端，分别覆盖创建 TXT、提交验证、提交 CSR、取链和删除 TXT。每个已知订单均只完成一次。最后一次建单丢失 URL，重启后保留原证书，禁止自动重建。每台总计 8 个订单、7 次签发、7 次同名双值验证，创建和清理 TXT 各 21 条，外部预置 1 条仍在，夹具错误为零。拒绝清理期间不能彻底删除。

**文件中断。** 两台均在独立挂载空间中跑[真实进程与盘满测试](../../internal/certificate/material/recovery_linux_test.go)。13 次 `SIGKILL` 分别覆盖历史材料、候选目录、意图、交换、确认、提交、移出目录、删除版本、清除完成、密钥预留、保存、移除和探测暂存。16 MiB 专用 tmpfs 写满后旧版完整。故意跨切换分别读取公钥与私钥时，读者发现密钥和指纹不一致，拒绝替换服务副本。固定目录句柄、无权读取和绑定挂载反例均未改变已发布状态。

**接替演练。** 从旧流程输出的隔离副本导入，复查指纹，先停模拟签发再启用自动续签。退回时顺序相反。上传和另一项独立定时职责各执行 4 次，两套签发入口未同时开启。另在 .211 以 `*.example.com` 为主域申请，默认目录为 `example.com`。暂停时手动续签 `184d42a9` 将 V1 更新为 V2，开关仍为暂停。彻底删除后以同名目录重新导入，获得独立 ID 和 V1。

**时间与恢复。** `TestPropagationDeadlineAndOrderReuse` 用可控等待验证首次 3 秒，单次间隔不超过 15 秒，5 分钟后超时，再试复用原订单。另在候选源码临时副本中通过 `issuance.Options.DNS.Check` 读取 `Issue` 传入的上下文，3 轮都观察到约 15 分钟的截止时间。另在 `issuance.Options.Wait` 主动取消上下文，3 轮各建 1 单，分别创建 4、3、3 条记录，清理均为 `completed`，每轮仅余 1 条外部记录。未以真实网络等待 15 分钟。未知结果、清理退避及恢复后的修订核实分别见 `TestUnknownOutcomeReconcileOnly`、`TestCleanupHonorsProviderBackoff`、`TestManualReconcileRestoredOrderAfterRotation`。

## 打包版控制台

用 [browser-certificates.py](../../web/test/browser-certificates.py) 对同一 Linux 包执行，浏览器与 API 使用同一临时站点。SSH 仅用于测试隧道、夹具管理和文件核对。所有时间均为上海时间。

| 观测 | .211，回环端口 8776 | .213，回环端口 4451 |
| --- | --- | --- |
| 导入与账户注册 | `9d45a07f`、`b99b3346` | `b1e8e121`、`c1cf3acd` |
| 首次申请与到期 | `7219b05f`，2026-12-25 01:06:52 | `26c2bfa7`，2026-12-25 01:06:09 |
| 续签后补清理 | `4e44ce22` → `de4145d5` | `57c4d2a0` → `2cd7e962` |
| 恢复、彻底删除 | `09bb6351`、`51b2e4a7` | `ec6e5f75`、`55b1d9db` |
| V1 → V2 → 恢复 V1 | `a244ce09dfb21100` → `555c0511303fe5a6` → `a244ce09dfb21100` | `0919782da7d967a0` → `b33679511e03910d` → `0919782da7d967a0` |

- 模拟导入回执丢失后，浏览器只提交一次，通过请求键查回。刷新能继续查看执行。剪贴板内容为私钥路径字符串，下载仅含公开证书链。分别核对实际 SAN、期望域名、文件状态、两组凭据、检查时间及执行筛选。
- 两轮各签发 2 次，TXT 各创建 6 条、删除 6 条，均保留 1 条外部记录。拒绝清理时新版已发布，解除拒绝后只补清理。恢复 V1 后自动续签关闭，再开启、暂停、开启均与 API 一致。目录名错误时删除按钮禁用。删除后原导入证书、账户及两个凭据均在。
- 桌面与 390 像素窄屏检查列表及详情。另在 .213 验证深浅主题、键盘打开和返回、错误私钥纠正、取消重开不回填、滚动到末尾和焦点。用长中文名称和长路径检查 360 像素窄屏及 1280 像素放大至 125% 两种布局，主内容滚动宽度均等于对应可视宽度，分别为 360 和 808 像素。
- .211 从[功能索引](../implemented-features.html)枚举 42 个 M8 方法与路径。缺失和错误 Bearer Token 的 84 次请求均为 401。25 个接收 JSON 的操作传未知字段均为 400。账户、凭据、证书导入三类超限请求均为 413。证书、凭据、账户、执行、服务器和工作负载保持空集合，外部写入为零。

## 自动化与既有功能回归

表中各组的最终退出码均为 `0`。命令和环境见[测试指南](../testing.md)、[浏览器步骤](../../web/test/README.md)及[一次性客体说明](../../web/test/install-check.md)。

| 环境 | 命令与结果 |
| --- | --- |
| Windows | `go mod verify`、`go test ./... -count=1 -timeout=15m`、`go vet ./...`、`go build ./cmd/stackpier` 及 `CGO_ENABLED=0 GOOS=linux GOARCH=amd64` 默认构建通过。输出放入临时目录。 |
| 控制台与嵌入 | `npm ci --offline --include=dev`，`npm test` 18 个文件 143 项通过。默认 `npm run build` 和归档内 `npm run build -- --outDir ../internal/webui/dist --emptyOutDir` 均通过。再跑 `go test -tags webui ./... -count=1 -timeout=15m`、`go vet -tags webui ./...` 及两平台嵌入构建。另有 7 项 Python 浏览器夹具测试通过。 |
| .211 常规 | Go 1.26.0 交叉编译 21 个 Linux 测试包，在候选源码相应包目录内运行，启用专用挂载、盘满、大流和独立 Compose 配置解析。root 下 698 个顶层用例通过。切换 UID/GID 65534 补跑 `TestTemplatePOSIXScan` 和 `TestLoadOrCreate_RejectsPathAndDirectoryErrors/unreadable_config_file_permission_error`，两项权限检查均通过。 |
| .213 竞态 | `GOPROXY=off GOFLAGS=-mod=vendor go test -race -p 2 -count=1 -timeout=15m ./...`，21 个含测试的包均通过，未报告数据竞争。另跑 `backup_remote_test.py` 和 `project_restore_test.py`，分别通过 5 项和 8 项。 |
| M7 业务库 | .211 的 128 MiB 单文件、2,048 个小文件按 SHA-256 校验。真实盘满、挂载缺失、嵌套绑定挂载及回收忙时保留原件。`browser-backups.py` 同站点回归通过。 |
| M7 双机 | `live-backup.py --authorized-vms` 使用 Docker Compose 2.26.1-4。MySQL 8.4.4 数据、例程、登录、重部署、全量和精简包、业务验证后清理 SQL 通过。Vaultwarden 1.34.3 的 SQLite、附件、RSA 成套恢复，服务健康。思源 v3.1.28 恢复工作空间，应用自行同步模式未复制本机数据且保持未验证。导出、取回、确认、管理端重启四次中断各只有一次导出和一条记录。 |
| 安装与更新 | `bash -n scripts/install.sh`、离线安装检查、模拟发布 20 项及 `test-update-guest.py --disposable-guest` 通过。测试版本标签仅供夹具使用。 |

**更新客体。** 标准目录 `/opt/stackpier-server/data/cert/guest.example.org/` 的目录、私钥、公开文件分别为 `0700`、`0600`、`0644`，均属 `stackpier:stackpier`。当前或快照密钥缺失、旧结构伪装、摘要篡改及缺失均不能恢复。完成兼容手动恢复、连续更新及部分替换、脚本、更新进程、套接字、服务五种故障回退。恢复前后目录 inode 从 309151 变为 309141，叶证书指纹始终为 `c2d81e4dc449a674`。更新准入和无更新器范围时的中断恢复另由 `TestUpdateExcludesLocalCertificateOperations` 和 `TestCertificateSnapshotRequiresManifestWithoutUpdater` 核实。

在同一客体内，仅对被测服务临时令 `renameat2` 返回 `EOPNOTSUPP`。重启后设置和导入预览均报告 `publish_unsupported`，没有确认凭据。旧目录及每个文件的 inode 和内容摘要不变，工作负载接口仍可用。撤销限制重启后重新具备发布能力。

## 复验和清理

1. 预验收中发现取链失败可能丢失已提交订单的恢复依据、限流时间未保留及轮换后核实失败。候选版本通过 `TestQueriesDoNotInvalidateOrder`、`TestCertificateFetchFailureKeepsSubmittedCSR`、`TestRespectACMERateLimits`、`TestCleanupReturnsRetryAfter` 和 `TestKnownOrderCredentialRevisionRecovery`。补充密钥工作目录回收、旧快照及缺摘要保护后重跑了上述双机和更新客体测试。
2. 归档首次运行 Vitest 时，系统更新页的懒加载日志超过单次查找时限。同一归档保持源码和断言不变，连续两轮通过，工作区全量复跑也通过。首次直接运行 Linux 测试文件时缺少相对路径下的 SQL 样本，主机 Compose 2.26.1-4 也未通过一组离线回放。按原包目录补齐源码样本，使用验过 SHA-256 的独立 Compose 2.39.4 后，21 包和四组离线配置回放全部通过，宿主 Compose 未替换。
3. 两机独立目录、临时密钥、客体、隧道、业务测试项目及临时账号和 sudo 规则均已回收。只移除本轮新增且未被容器引用的测试镜像标签，两机镜像 ID 清单均与基线一致。虚拟机 .211 原有服务的进程、配置和程序摘要及健康检查与启动前一致。
4. **未测范围。** 未调用真实 Let's Encrypt 生产或 Staging、Cloudflare 测试 Zone 或外部通知目的地。未连接生产机、执行旧脚本、停用生产定时器或让业务服务接替使用证书。外部实测须单独明确测试域名、账号和清理范围。生产发布要求管理机支持目录交换并提供[运行条件](../../README.md#证书管理)中的公开根。
