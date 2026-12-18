# M9 服务器证书同步双机复验

2026-12-17，`feat/m9-certificate-sync`，实测版本 `aeb7e41`，产品代码 `783ad74`。本记录补充[本地复验](m9-local-verification.md)，判定依据为[验收规范 §4.8](acceptance-spec.md#48-m9-服务器证书同步)。**双机同步主流程通过。** 按项目负责人决定，既有服务器查询接口的凭据回显不作为本轮阻塞项。矩阵列出未测范围，本记录不代替完整发布验收。

> **后续变更**（`20f301a`）：[服务器接口](../spec/api-protocol-spec.md#42-服务器与探测里程碑-m1)已改为 SSH 凭据只写，控制台仅在当前标签页的 `sessionStorage` 保存已验证的主密钥。下文记录的是 `aeb7e41` 的实测结果。

## 环境与边界

- 两台 Debian 13.7 amd64 测试机。A（.211）用 root，B（.213）用非 root 加免密 sudo。两机原有 SSH 主机公钥相同，本轮使用已登记的管理连接，分别启动仅监听回环的临时 sshd，生成独立主机密钥和登录密钥，在 StackPier 核对登记指纹。仅允许执行与打包脚本匹配的固定同步命令。B 的测试 sudo 规则通过私有挂载生效。
- 在 A 的私有网络和挂载命名空间运行 Linux 内嵌控制台版、合成 CA、DNS 和 Cloudflare。新库、零工作负载，Chrome 经回环转发访问同一站点。证书来自模拟签发及导入。模拟 CA 将首张泛域名证书的有效期设为前四天至后一天，打开自动续签后由调度器执行。未调整系统时间。
- Linux 二进制 SHA-256 为 `f4d6e98976ab32d40f31c055051b88ba019ecd34891b689c55757c6806bf6677`。下表对应轮次的受管根为 A 的 `/opt/spm9-f2faee940e9c4694/managed` 和 B 的 `/opt/spm9-48b2f7aee2466072/custom`。固定目录为各自根下的 `cert/example.com/` 和 `cert/legacy.example.com/`。
- 核对 `cert.pem`、`chain.pem`、`fullchain.pem`、`privkey.pem` 与管理机相应版本的 SHA-256，每次检查均为 4/4。另核对公钥配对、完整链拼接、四个链接均指向同一 `.current`，属主 root:root，目录 0700，私钥 0600，其余 0644。首次一代，后续检查保留两代。

## 双机证据

表内版本、执行和任务 ID 仅保留前八位。脚本退出 0 表示所列行为断言完成，服务器选择响应中有凭据时另行报告数量。

| 场景 | 版本 | A 任务 | B 任务 | 期望与实测 |
| --- | --- | --- | --- | --- |
| 无服务器时导入，随后添加两台 | `2dc8a260` | `1cdca3e2` | `fd1998d1` | 管理机先发布，添加后两机同步。复用幂等键返回相同回执 |
| 更新导入 | `ede05092` | `f91a4fbc` | `703811e7` | 两机切换 |
| 恢复旧版 | `2dc8a260` | `470becee` | `bccc7c0f` | 两机按最新发布恢复旧内容 |
| 泛域名首次签发 | `608f48da` | `ff08a0cc` | `8da7cb54` | 发布前多选两机，发布后自动同步 |
| 定时续签 | `56769403` | `fdb38b01` | `32b487ad` | 调度触发，版本改变，两机核验一致 |
| 关闭 B，全部同步后单台同步 | `56769403` | `b5d7b7f0` | `a767845c` | 全部同步跳过 B，单台仍可手动同步，均为 `unchanged` |
| 强制续签，断开 B 的 SSH 转发 | `a27eb12d` | `a62488a4` | `9c136e06` | A 成功，B 报 `server_offline`，旧代四文件完整 |
| 依次接入错误主机、撤销测试 sudo、恢复 | `a27eb12d` | 无新任务 | `d5710e0c`、`503b4477`、`cd2a0949` | 先报 `identity_changed` 和 `permission_denied`，旧版不变，最后仅 B 更新，未重新签发 |
| 切换后丢失回执 | `020f8239` | `8a5a064d` | `36128ee7`、`4941af51` | B 待核实，拒绝再次同步（409）。只读核实确认新代 `b7be7812`，链接和摘要不变 |
| 续签成功，DNS 清理失败 | `20f2cf68` | `e2424339` | `d237f071` | 两机均更新。清理重试 `3d8c0b02` 成功，未重发或新增订单。解除后仍能读取两机文件 |

共 22 个同步任务，发布 14、手动 4、重试 3、核实 1。模拟 CA 订单和签发各 5 次，TXT 新建和清理各 10 条，仅剩预置外部记录。没有其他任务或工作负载关联。

## 验收矩阵

| ID | 补充验证与实测 | 判定与边界 |
| --- | --- | --- |
| AT-37 | 已发布证书拒绝指定目录（400）、错误修订（409），关系仍为空。未发布证书默认开启自动同步，禁用立即同步。两个受管根各接收两张证书。 | 双机通过，过期预览等见本地复验 |
| AT-38 | 上表覆盖五类发布和 DNS 清理失败。逐文件比对，清理重试未增发。 | 双机通过。重复补记用 Go 夹具验证 |
| AT-39 | 断线、换钥、权限不足、单台重试和未变更见上表。 | 双机通过。零上传和 Webhook 重发使用独立脚本和 Go 夹具 |
| AT-40 | 打包版 Chrome 实际点击添加、复制、开关、全部和单台同步、重试、核实和解除。关闭自动续签后同步开关保留。从服务器详情进入任务并刷新，核对版本、路径和关系接口。 | 主流程通过，未逐项断言界面时间文案 |
| AR-15 | 重跑同步包的排队、领取、关闭、慢传输恢复旧版和最终切换互斥测试。 | 确定性夹具通过，未在测试机强杀管理机 |
| AR-16 | 两机各跑 13 个独立场景。首次和覆盖均截断上传、在确认前关闭输入、注入错误摘要、空间不足和回读失败、切换后在回执前杀死子进程。覆盖另测回滚失败。只读核实确认未写、原代或完整新代，首次回读失败返回待核实。 | 两机通过。使用真实文件系统，ENOSPC 和 EIO 由测试子进程注入 |
| AR-17 | `TestM9MigrationFromVersion7AndConstraints`、恢复冻结、身份和删除保护及更新门禁测试通过，双机实测解除后不删文件。 | 升级回滚使用隔离 SQLite，未覆盖整套真实快照升级恢复组合 |
| SEC-12 | 替换合成主机指纹、撤销测试 sudo、目录别名、私有 bind mount、同名异证书、异常权限和未知残留均拒绝，哨兵未变。 | 上述场景通过 |
| SEC-13 | 同步接口、任务及五张同步表、管理实例日志、弹窗文本、localStorage 与 sessionStorage 未检出测试密钥。临时 SSH 服务检查原始命令摘要，服务基线和任务范围未变。 | 本轮忽略既有接口回显。点击添加时，鉴权后的 `GET /servers` 响应包含两把临时 SSH 登录私钥，未涉及生产凭据。前端在收到后才移除字段。既有 [HTTP §4.2](../spec/api-protocol-spec.md#42-服务器与探测里程碑-m1)规定回显，本轮保留原接口。未对所有系统进程和日志进行持续采集 |

## 复跑与清理

在已授权的两台测试机上使用受信任的 SSH 管理连接。需要 Python 3、OpenSSL 3.5、OpenSSH、unshare、挂载权限、B 的测试用户和 sudo。客户端沿用 [M8 测试配置](../../web/test/README.md#证书管理回环检查)，本轮使用 Windows、Python 3.12、Chrome 和 uv 缓存。构建时在临时源码副本将 `web/dist` 复制到 `internal/webui/dist`，按[本地复验](m9-local-verification.md)构建 Linux amd64 内嵌版，传入二进制路径。

```powershell
go test -count=1 ./internal/certificate/... ./internal/api ./internal/store ./internal/server ./internal/task ./internal/updater
ruff check web/test/m9_guest.py web/test/live-certificate-sync.py internal/certificate/sync/remote_sync_test.py
$env:STACKPIER_BROWSER = "chrome"
uv run --offline --with playwright --with asyncssh python -X utf8 -B web/test/live-certificate-sync.py --authorized-vms bin/m9-linux-aeb7e41
```

在两机分别将 `internal/certificate/sync/` 下的三个 Python 文件放入 root 专有临时目录，进入该目录执行以下命令，结束后清理本次目录。

```sh
python3 -B remote_fault_test.py
M9_TEST_BIND=1 TMPDIR="$PWD" python3 -B remote_sync_test.py
```

以上验证均退出 0。初轮测试助手生成字节码导致回收受阻，已补上子进程 `-B` 并逐项清除两处遗留。双机脚本退出时关闭临时监听与转发，删除独立试验根和合成材料，核对原 StackPier、SSH 服务的主进程、启动时间和 SSH、sudo 配置摘要未变。收紧测试密钥创建权限后再跑一轮，22 个任务数量及结果一致，退出 0。最终检查两机 `/opt` 和 `/root` 无本轮临时目录，临时进程为零。A 的 StackPier 仍运行，B 仍停用，两机 SSH 均运行。未触发真实 CA、DNS 写入、工作负载操作、部署或服务重载。
