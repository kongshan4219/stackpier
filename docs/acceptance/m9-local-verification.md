# M9 服务器证书同步本地复验

2026-12-17，分支 `feat/m9-certificate-sync`。方案基线 `2496ae6`，初版 `e085dfc`，复验代码 `783ad74`。按[验收与测试规范 §4.8](acceptance-spec.md#48-m9-服务器证书同步)记录。本次使用 Windows amd64、Go 1.26.0、Node.js 26.13.0、Python 3.10 和本机 Chrome。测试仅涉及独立临时库、合成材料、回环服务及模拟远端。**尚缺双机真实 SSH 和完整打包版流程证据，暂不放行。**

后续双机 SSH、打包版与验收结论见[M9 双机复验](m9-linux-verification.md)。下表的待验范围截至本地复验结束。

## 回归证据

| ID | 隔离测试及实测 | 待验 |
| --- | --- | --- |
| AT-37 | `TestAT37RelationshipsPreviewIdempotencyAndValidation`、`TestCertificateSyncHTTPContractAndProtection` 通过。关系变更、预览和幂等回执覆盖见 [Go 用例](../../internal/certificate/sync/sync_test.go)。 | 双机路径及权限确认 |
| AT-38 | `TestWF06WildcardCertificateSyncTwoServers` 在回环管理机接入模拟目标，直接构造合成发布，验证多目标分发。 | 用模拟 CA、DNS 驱动首次签发、两种续签、导入、历史恢复和清理失败，核对两机文件、摘要、权限和保留代 |
| AT-39 | 模拟 A 成功、B 离线、B 单独重试、未变更零上传与通知重发。测试见 `TestAT38AT39PublishPartialFailureRetryZeroUploadAndWebhook`。 | 双机实际断线和重连 |
| AT-40 | 初版用 A 的回执触发 B 的成功回调，慢核实也会漏掉刷新。修复后 [Chrome 脚本](../../web/test/browser-certificate-sync.py) 验证仅查询 A 两次、未发出其他写操作，B 的核实从运行中到成功后刷新关系。1440 和 390 像素宽度下无页面横向溢出。 | 当前脚本使用内嵌页面、真实本地鉴权和模拟证书接口，完整同站点双机操作待验 |
| AR-15 | `TestAR15DisableQueuedPublication` 上传次数从 1 变为 0。原实现重启后再次调度返回 0 且待办丢失，`TestAR15ResumeInterruptedPublicationOnce` 验证排队和已领取两次恢复后沿用原任务，只上传一次。`TestAR15RestoreAtSwitch` 从旧任务错误成功变为 `superseded`，新发布保留待办。 | SSH 慢传输与管理进程重启组合 |
| AR-16 | `TestAR16AmbiguousUploadErrorBlocksRetry` 从普通失败变为待核实并拦截重试。`TestRemoteCommitProtocol` 验证确认、取消和不明回执。模拟文件系统下取消首次及覆盖切换均保留原状态，回读失败切回上一代。 | 实机断线、杀进程、空间不足和回滚失败 |
| AR-17 | 版本 7 迁移、恢复冻结、删除保护和更新门禁的现有自动化通过。 | 真实升级和快照恢复组合 |
| SEC-12 | [远端故障测试](../../internal/certificate/sync/remote_fault_test.py) 六项由失败转为通过，覆盖挂载表读取失败、创建锁冲突、未知残留、操作和交付身份、切换后 I/O 异常。内存模拟额外核对未知目录仍在，切换停止。 | 真实换钥、挂载、非 root 加免密 sudo 和哨兵文件 |
| SEC-13 | 合成材料的数据库、任务输出及零工作负载断言通过。本次不改工作负载、Compose 或服务动作。 | 真实目标上的服务进程、参数、配置、日志以及通知端完整核查 |

## 复跑与环境

在仓库根目录执行以下命令。常规验证使用本机缓存。内嵌版验证在临时源码副本中将 `web/dist` 复制到 `internal/webui/dist`，构建产物和临时数据库用后清理。

```powershell
go vet ./...
go build -o NUL ./cmd/stackpier
go test ./... -count=1
go test -race ./... -count=1
python -B internal/certificate/sync/remote_fault_test.py
Push-Location web
npm run build
npm test -- --maxWorkers=2
Pop-Location
$env:STACKPIER_BROWSER = "chrome"
uv run --offline --with playwright --with asyncssh python -B web/test/browser-certificate-sync.py
```

Go 常规测试、静态检查、构建、内嵌版 `go test -tags webui ./... -count=1` 和 `CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -buildvcs=false -tags webui -o stackpier-linux ./cmd/stackpier` 均退出 0。竞态检查首次与常规测试并跑，SSH 认证用例在 5 秒上下文内超时。单独执行 `go test -race ./internal/remote/ssh -count=3` 三次通过。随后独立执行 `go test -race ./...` 时，`TestClient_PrivateKeyWithPassphraseAuthAndNoSecretLeak` 再次超出共享的 5 秒时限。改用 `go test -race -p 1 ./...` 退出 0，SSH 包实际运行 7.884 秒，其余已通过的包命中缓存。两次默认并发运行没有报告数据竞争。未修改 SSH 用例及超时。

Web 初次全量运行的系统更新用例等待超时，三工作进程复跑时总览断言失败。两工作进程复跑 20 个文件共 156 项通过。生产构建及浏览器脚本均退出 0，打包器仍提示部分分块大于 500 kB。文件切换补测使用临时 pyfakefs 内存模拟，替代文件描述符、系统调用及锁，仅作分支验证，项目未新增依赖。

Linux 独立检查使用[远端脚本用例](../../internal/certificate/sync/remote_sync_test.py)。在获授权的隔离 Linux 环境中以 root 执行 `TMPDIR=/root python3 -B internal/certificate/sync/remote_sync_test.py`，使用可信父目录下的新临时目录。该脚本直接启动 Python 子进程，双机 SSH 仍需独立核验。Windows 本轮该用例明确跳过。未向真实服务器发送材料，也未触发实际签发、部署或服务操作。
