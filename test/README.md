# 用 Web 验证四类工作负载的部署与文件同步

## 当前测试入口

1. 由用户提前手动发布标题为 `test` 的版本，并在测试机安装该版本。版本未就绪时，保留验收项待测，不改用生产实例。
2. 在浏览器打开已安装的 StackPier 测试实例地址。页面由后端内嵌提供，API 请求发往同源 `/api/v1/*`；无需代理到生产或单独部署静态资源。
3. 首次访问应弹出访问密钥提示。输入测试实例的密钥后再执行下方用例；结束时退出，确认再次打开会重新提示输入密钥。发布版不应出现演示入口；开发环境才可从弹窗进入只读演示，演示结果不计作实机验收。

## 历史联调环境

本用例按 StackPier 后端 `9662eca` 编写。联调时，`192.168.5.211` 托管 Web 静态文件并运行 Linux 后端，后端通过 SSH 将工作负载部署到 Linux 测试服务器 `192.168.5.213`。四个用例可以单独运行，均通过日志核对实际同步的文件内容。

## 常驻实例入口验收（2026-12-09）

| 检查路径 | 实测结果 |
| --- | --- |
| 开发机 `.200` 的 Chrome `kongshan` → `http://127.0.0.1:5173` → `.211:18081` | **未通过。** 控制台显示「连接超时，请检查后端与代理配置。」同源 `/api/v1/health` 也超时。`.211` 上的路由查询显示，向 `.200` 返回 TCP 源端口 `18081` 的流量走 `lanproxytun`，SSH 源端口 `22` 的回包走 `ens33`。 |
| `.211` 本机 → `stackpier-test.service` → `.213` | **通过。** 常驻 API 健康检查返回 `200`。测试工作负载 `entry-qa-4a437ac7` 部署成功，状态为 `running`，日志接口读到 `entry-qa-4a437ac7-started`。卸载成功后，`.213` 的 systemd 单元为 `not-found`，本次临时目录和服务器登记均已清理。 |

部署任务 `32636c54-5857-4473-a855-05135f90e2e3`，卸载任务 `c3ab585d-c574-4206-9375-60d4acca86ea`。上次双 Linux 主机联调使用临时 Web 入口。本次检查时 `.211` 只监听 SSH 和 StackPier API 等服务。正式 Web 入口仍待提供地址并完成浏览器验收。

## 准备测试数据

1. 通过上述当前测试入口验证访问密钥后，选一台已登记的 Linux 测试服务器。三个 systemd 用例需要可用的 systemd 和 journal，SSH 账号使用 root 或已配置的免密 sudo。Compose 用例需要可访问的 Docker Engine、Docker Compose v2 和 `busybox:1.37.0` 镜像。四例均无需开放业务端口。
2. 在**运行后端的机器**上，把本目录的 [mapping-source](mapping-source/) 复制到 **StackPier 可执行文件所在目录**，副本命名为 `stackpier-smoke-input`。将目录权限设为 `0755`、其中的 `message.txt` 设为 `0644`，确认后端进程可以读取文件，首行是 `smoke-v1`。浏览器上传成品与后端读取映射源是两个独立步骤。
3. 在「工作负载」中为要测的类型新建记录，选择测试服务器。名称可自定，slug 使用下表中该服务器尚未占用的值。文件映射和目录映射只填写表中指定的一栏。每个目标都位于该工作负载自己的工作目录下。

## 表单与预期日志

| 类型和建议 slug | 表单配置 | 数据映射（整行复制） | 首次部署后的预期日志 |
| --- | --- | --- | --- |
| `binary` · `smoke-binary` | 在「成品库」上传 [heartbeat.sh](binary/heartbeat.sh)，名称 `smoke-binary`、版本 `1.0.0`。在「部署成品」中选择本次上传项，部署期望选「运行」。 | **文件映射** `stackpier-smoke-input/message.txt:smoke-data/message.txt` | 每 10 秒一行 `stackpier-smoke-binary smoke-v1` |
| `systemd_service` · `smoke-service` | 把 [exec-start.txt](systemd-service/exec-start.txt) 的整行命令粘到「启动命令（ExecStart）」，部署期望选「运行」。 | **文件映射** `stackpier-smoke-input/message.txt:smoke-data/message.txt` | 每 10 秒一行 `stackpier-smoke-service smoke-v1` |
| `docker_compose` · `smoke-compose` | 把 [compose.yaml](docker-compose/compose.yaml) 全文粘到「Compose YAML」，部署期望选「运行」。目标机需要拉取镜像时勾选「启动前拉取镜像」。 | **目录映射** `stackpier-smoke-input:smoke-data` | 每 5 秒一行 `stackpier-smoke-compose smoke-v1` |
| `systemd_timer` · `smoke-timer` | 计划格式选 `Cron`，表达式填 `* * * * *`（每分钟）。把 [run.sh](systemd-timer/run.sh) 全文粘到「脚本内容」，启动命令留空，部署期望选「启用」。 | **文件映射** `stackpier-smoke-input/message.txt:smoke-data/message.txt` | 每次执行一行 `stackpier-smoke-timer smoke-v1` |

## 核对部署与重部署

1. 保存后点击「部署」，等任务成功。打开任务详情，在「映射执行结果」核对目标和「已确认」。前三类工作负载预期为 `running`，定时任务预期为 `enabled`。定时任务可点「立即触发」，等任务成功后点「读取日志」，按上表核对输出。其余三类直接读取日志。
2. 打开该服务器的「服务器存储」，在映射目标中核对绝对路径和「已同步」。文件映射的目标以 `/smoke-data/message.txt` 结尾，Compose 目录映射以 `/smoke-data` 结尾。Compose YAML 将该目录只读挂载到容器内的 `/smoke-data`。
3. 在**后端副本**中把 `message.txt` 改成单行 `smoke-v2`。对一个已部署的工作负载先重启（定时任务用「立即触发」），读取最新日志，仍应看到 `smoke-v1`。再点「重新部署」，等任务成功并产生下一条日志（定时任务可再次触发），同一标记后的值应变为 `smoke-v2`。逐个重新部署其他用例时，各自在部署后读到新值。

目录映射会镜像整个源目录，重新部署时会删除远端 `smoke-data` 中源端没有的内容。复测时始终使用这份专用测试目录。

## 卸载与清理

1. 在工作负载详情执行「卸载」，等任务成功。工作负载记录随之移除。若同机同时部署了 `smoke-service` 和 `smoke-binary`，先卸载其中一个，再读取另一个的最新心跳，可核对 systemd 卸载的作用范围。
2. 回到「服务器存储」查看已解除关联的目标。卸载会保留已同步的文件或目录。测试数据可以丢弃时，核对服务器、slug 和完整目标路径，选择「删除远端内容」并输入清单显示的绝对路径。确认删除回执后，再按需「删除历史记录」。只删历史记录会保留远端数据，并失去通过该记录清理数据的入口。
3. 成品工作负载卸载后，可在成品库清理本次上传项。全部测试完成后，可移除后端的 `stackpier-smoke-input` 副本。再次测试前从仓库复制初始数据，并使用空闲的 slug。
