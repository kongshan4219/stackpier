# M7 备份管理验收记录

2026-12-16，`feat/m7-backup-management`。**[M7 验收规范 §4.6](acceptance-spec.md#46-m7-备份管理) 的 10 项必过条目通过。** 结论适用于下述候选版本、隔离数据和实测规模。生产环境继续沿用原有备份任务，切换前按[服务接替核对表](m7-svrctl-transition.md)逐项演练。

- [被测版本和环境](#被测版本和环境)
- [逐项结论](#逐项结论)
- [双机数据核验](#双机数据核验)
- [自动化与回归](#自动化与回归)
- [服务接替边界](#服务接替边界)

## 被测版本和环境

六阶段计划基线为 `b3f7961`，产品提交为 `472c8b052672c47be1e34b28927b83a4c2767cfe`。`627eaed` 只调整更新客体和浏览器测试夹具，`9e03372` 补充同步目录用例。测试程序来自同一产品提交，内嵌 Vite 生产构建，使用 Go 1.26.0 和 `CGO_ENABLED=0`。复验命令见[测试指南](../testing.md#m6-compose-与-m7-备份管理)。

| 产物 | SHA-256 | 用途 |
| --- | --- | --- |
| Windows amd64，`webui` | `b3eaa7e377f06e5de71fba1a353c7a21384b2b744a677c6f9b3eb859b2fd8920` | 临时管理机、Chrome 158 同源页面与 API、双机 SSH |
| Linux amd64，`webui` | `9dd7fde0b27c974e8de0d9da6f253d63bf9f0ed2a68aa396edc1ffca851e8df4` | 一次性系统更新客体的安装和升级样本 |

管理机对每轮单独创建配置、SQLite、模板、业务库和副本目录。两台目标机为 `192.168.5.211` 与 `192.168.5.213`，均为 Debian 13，使用 Docker Compose 2.26.1-4。M7 在 .211 使用 root，在 .213 使用临时非 root 账号、密钥和限时 sudo。SSH 中断只切断本轮转发连接。自更新只在 .211 上隔离的 `systemd-nspawn` 客体内运行。工作负载和凭据均为合成样本。

## 逐项结论

| 条目 | 结果 | 实际观测与复验入口 |
| --- | --- | --- |
| AT-26 | 通过 | 两机分别部署模板第 2、3 版，当前第 4 版。脚本、Linux 可执行程序、稳定路径按已发布版本导出。未发布的变量编辑未生效。全库和单库计划独立，导出未新增版本。`TestBackupPublicationUsesDeployedInputs`、`TestPlanApprovalScope`、双机 MySQL。 |
| AT-27 | 通过 | 固定时钟跨天、停机三天、回拨、停用与补跑、夏令时和并发受理均按预期去重。空输出使依赖项跳过，独立项仍可派发，停止策略阻止后续派发。部分成功跳过清理。`TestCalendar`、`TestCatchUpOnlyLatestAndDisable`、`TestCompetingTriggersAndClockRollback`、`TestDependenciesAndStop`、浏览器实测。 |
| AT-28 | 通过 | 同批全量和精简包分别建档，主库、本地副本、挂载盘及同步目录本地文件可核对。单成员提取隔离，归档损坏时保留有效数据。跨月、闰月、默认 7 份、保护和在途引用参与清理判定。删除计划后仍能查旧批次并恢复。`TestSharedArchiveRecoversOneMemberFromSecondDisk`、`TestRetentionCalendarAndDefaultSeven`、`TestLinuxLibraryMounts`、`TestSyncDirectoryLocalCopyAndOfflineRecovery` 及浏览器实测。 |
| AT-29 | 通过 | 文件及目录导入、断点续传、历史版本选择与引用保护通过。MySQL 两机往返、完整灾备重建、停止状态首次启动、人工核验和单独清理见下节。`TestImportDirectoryResumeAfterCrash`、`TestRestoreDraftUsesHistoricalSnapshotAndPinsChain`、`TestCompatibleRestore`。 |
| AT-30 | 通过 | 默认库属主和 `0700` 权限、已存在目录保护、自定义目录、缺盘及回滚门槛通过。平台快照不带业务备份。首次使用前允许兼容操作，写入后旧代恢复请求返回 409，有未决占用时阻止回滚。`TestDefaultBackupDirectory`、`TestSystemRestoreProtectsBackupGeneration`、`TestUpgradeExcludesBackupWorkers` 及更新客体。 |
| AR-09 | 通过 | 并发上限 1、同机串行、跨机并行、同实例互斥及重启核实通过。对结果未知的操作禁止再次启动脚本。`TestParallelMembersSerializeByServer`、`TestUnknownExportBlocksRedispatchAfterRestart`、`TestBackupWorkloadExclusionAndRemoval`、实机四处中断。 |
| AR-10 | 通过 | 落位中断、已发布未确认、归档登记后中断及清理失败均可恢复或阻止不安全操作。缺副本、截断、盘满和跨盘异常不破坏有效数据。`project_restore_test.py`、`TestLibraryPublishesExactlyOnce`、`TestArchiveFinalizationResumesAfterIndexCommit`、`TestArchiveRotationChecksAllRequiredCopies`。 |
| AR-11 | 通过 | 带 WAL 的结构 1 至 5 升至 6，重开后任务、版本保护、外键、互斥索引和卷归属可用。失败迁移回退，未知结构拒绝打开。日志断档冻结写入，回退后追补保护和删除记录、重新核对调度。`TestM6TemplateDatabaseUpgrade`、`TestM7UpgradeTaskHistoryAndPins`、`TestM7UpgradeRollsBackBrokenReference`、`library_recovery_test.go` 以及新旧二进制对照。 |
| SEC-07 | 通过 | 定义须显式启用，按实际发布身份审查。链接、目录替换、挂载越界和不可信发布记录会阻止相关动作。`TestM7DefinitionExplicitEnable`、`TestBackupPreflightGuardsCommand`、`TestBackupExchangeRejectsBadFrames`、`backup_remote_test.py`、Chrome 主机重信及 Linux 提权场景。 |
| SEC-08 | 通过 | 入口鉴权、确认范围、清单限制、提取隔离、凭据脱敏、目录权限及下载审计通过。本地 TLS 接收器核对 Webhook 拒绝跳转及超大响应。明文提示可见，完整包能恢复所选配置。`TestM7RequiresAuthenticationBeforeRequestAdmission`、`TestConfirmationScope`、`TestValidatedManifestBoundaries`、`TestWebhookPolicyAndBoundedResponses`、`TestLibraryDisasterDoesNotLeakConfiguration`。 |

## 双机数据核验

运行 [live-backup.py](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/live-backup.py) 两轮，标识为 `spm7f4cb3517fe`、`spm77cfad97ea0`。下列标识来自第二轮，可在同一轮内关联导出、任务和验证记录。样本在收尾时销毁。

- **MySQL 8.4.4**　导入含 A 的 SQL，.211 写入 B，修改 `my.cnf` 后重部署，核对两版连接数上限分别为 152 和 153。导出 `0ed88cd8-65d3-49c9-abeb-7ecc5e8ad05a`，在 .213 恢复 A、B，执行例程并用样本账号连接。只在 .213 写入 C，重部署后仍在，.211 不含 C。未通过业务核验时 SQL 清理预览被阻止，Chrome 勾选五项后单独确认，刷新仍显示结果。两机本次 SQL 已移除，管理机原件可用。
- **计划和灾备**　批次 `d2db63d6-c5ab-41f1-9eb3-ca080b681f34` 两个成员都成功，生成两条归档并从副本提取单成员。另一单库计划导出样本库，不含系统库。完整包登记新模板，在 .211 创建停止状态实例，首次启动可查 A、B、C。原模板共四版。
- **Vaultwarden 1.34.3**　记录 `65bbcf02-baaa-4088-b6cb-f297e7292edd` 在 .213 恢复。两机 SQLite 完整性检查均为 `ok`，合成表返回 4219，测试用户数为零。附件与 RSA 文件的两组 SHA-256 一致，私钥可解析，服务健康。
- **思源 3.1.28**　源实例停止后采集工作空间，恢复后核对样本笔记及资源。选择应用自行同步时不下发工作空间，业务验证保持未验证。
- **中断与重启**　在 .213 按执行号核查导出时断线 `4d000988`、取回时断线 `c410d198`、入库后确认前断线 `11f58a78` 和终止临时管理端 `945fc0a2`。这四个执行号仅列前八位。原任务均保留失败历史，核实任务 ID 独立，原执行号达到 `acknowledged`。每次远端计数只增加 1，SQLite 每个执行号仅 1 条备份，远端暂存已清理。

## 自动化与回归

| 复验入口 | 环境与结果 |
| --- | --- |
| Go 与构建 | Windows amd64 Go 1.26.0，常规和 `-tags webui` 的 `go test -count=1 ./...` 均通过 17 个有测试的包，两种构建的 `go vet`、`go mod verify` 通过。Windows 和 Linux amd64 默认及带控制台的构建通过。 |
| 竞态与平台差异 | Windows 与 .213 均用 Go 1.27.4 执行 `go test -race -count=1 -timeout 15m ./...`，两端各 17 包通过。补充的同步目录用例在两端的竞态检查也通过。在 .213 用 `nobody` 补测 POSIX 模式位和不可读配置。 |
| 安装及发布 | `test-publish.sh` 的 17 项及 `test-install-offline.sh` 通过。`test-update-guest.py` 在客体 `spbb-1amecn4e` 经本地模拟发行源测试新装、连续升级、快照保护、恢复和删除，注入安装脚本、启动、更新进程、套接字和单元故障后回滚。客体测试、销毁和宿主基线比对均返回 0。未发布版本。 |
| 旧数据库 | 从 `b3f7961` 在临时目录构建 M6，实际生成结构 5。候选程序升级至 6 再重开，外键检查为空，无计划和首次使用标记。旧程序再次打开返回退出码 1，报错在打开数据库阶段。主数据库和 WAL 摘要不变，候选程序仍可重开。 |
| 前端 | Node 26.13.0、npm 11.20.0，`npm test` 17 个文件、133 项通过。`npm run build` 含 TypeScript 检查通过。Python 离线夹具测试 7 项通过。 |
| [打包版控制台](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/browser-backups.py) | Chrome 使用内嵌页面、实际 API、临时 SQLite 和可控回环 SSH。启用定义、创建和审批、丢回执后按请求 ID 查询、手动触发、等到下一分钟实际定时触发、部分成功、刷新、通知与副本重试、指定成员重试、导入、下载审计、保护、恢复草稿、重建模板及删除通过。核对 390 px 布局、明文提示和 URL。重发通知、补副本均未增加导出次数。 |
| Linux 挂载与流处理 | .213 私有挂载命名空间内使用 16 MiB tmpfs。错盘、掉盘、嵌套绑定挂载均被拒绝，实际 `ENOSPC` 仍可读取上次原件，`EBUSY` 中止回收后能核对。2,048 个小文件共 1 MiB，归档、副本、提取全部摘要一致。Windows 128 MiB 单文件经压缩、复制、提取和下载后摘要相符。Go 堆采样从 896,984 到峰值 3,259,160 字节，软限制 32 MiB。采样值不代表进程常驻内存上限。 |
| 远端协议 | .213 上 `backup_remote_test.py` 5 项和 `project_restore_test.py` 8 项通过。覆盖执行回执、重入、程序、路径、初始化、目录丢失和清理拒绝。 |
| M6 回归 | [双机生命周期](https://github.com/kongshan4219/stackpier/blob/51674bd5cd1feb31fc8798a97b6da9cb0ce482ed/web/test/live-lifecycle.py) `spm6bd0cc296b7` 和单独提权 `spm620d5b0de0b` 通过。二进制、systemd 服务与定时器、Compose 及 Dockerfile、双机版本保护、回滚、卷归属、保卷卸载与整机删除均通过。打包版 `browser-trust` 三种模式、`browser-templates`、`browser-projects`、`browser-binary`、`browser-compose` 及 `loopback-concurrency/recovery/publication/boundaries` 通过。模板上传接受 1 GiB，增加 1 字节即被拒绝。 |

**复验中遇到的问题。** Windows Go 1.26.0 在 Git Bash 下启动竞态检测器时出现地址分配错误，改用已安装的 Go 1.27.4 完成全量检查。两台虚拟机的 Compose 2.26.1-4 对离线回放样本返回 `unsupported env_file format "raw"`，离线四组用例在 Windows 独立 Compose 2.39.4 通过。双机实测保留原版本。并行测试时出现过丢回执查询超时、Compose 扫描超时，两者独立重跑通过，备份控制台随后连续两轮通过。

Windows 原生 PowerShell 运行全量测试时，`TestCandidateSourceIdentityBeforeOpen/copy-regular` 曾间歇返回 `MISSING`。让前后两个子进程使用不同的临时目录，复现了 Git Shell 将同一 `/tmp` 路径解析到不同位置的现象。夹具改用带盘符的绝对路径，沿用宿主机的临时目录设置，保留全部原断言和失败诊断。PowerShell 与 Git Bash 下 12 个子场景、Windows 全量和 Linux 驱动包竞态复验通过。

回滚终态和模板迁移完成之间可能短暂返回 503，验收脚本只对明确的迁移响应限时重查只读接口。浏览器夹具仅在交付地址前遇到禁用端口时重新启动本轮临时进程。修正后的发布和更新场景通过。两机均已核查本次创建的目录、容器、网络、卷、单元和临时授权，确认清理完成。仅移除本轮新增、摘要相符且无容器使用的三个服务镜像。

## 服务接替边界

| 处置 | 服务及条件 |
| --- | --- |
| 可进入生产切换前演练 | MySQL 全库导出与首次恢复、Vaultwarden 数据成套收集、思源一致工作空间恢复均有双机样本。实际切换前仍应使用授权副本核对真实账号与业务内容、Vaultwarden 登录和条目解密、附件下载、笔记与资源。 |
| 仍由旧流程或应用负责 | 思源远端 S3 的方向、密钥和云端内容，外部同步服务的最终送达，以及磁盘 SMART、证书续签分发、DNS 和整棵服务树镜像。未调整 `svrctl` 或其定时器。 |
| 需独立评估 | OpenList 的数据库和外部存储、Nginx 站点和证书、FRP 凭据、qBittorrent 的约 48 GiB 下载、SeaweedFS 的约 217 GiB 卷和元数据、Mihomo 及剩余目录。未用生产数据验证容量、吞吐、停写窗口或这些服务的恢复效果。 |

业务备份库默认位于管理机 `/opt/stackpier-server/workload-backups/`，系统更新快照另存。**备份文件和灾备包均以明文保存。** 完整灾备包可能包含密码、令牌和部署配置，目录、副本和下载件都需要限制访问。生产切换和原备份任务停用需单独授权。
