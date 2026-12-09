# 用 Web 验证四类工作负载的部署与文件同步

本用例按 StackPier 后端 `9662eca` 编写。四个工作负载读取同一份测试数据，各自从日志输出类型标记和文件内容。可以单独运行任意一行，也可以在同一台测试机上运行四行。

## 准备测试数据

1. 在 Web 中连接后端，选一台已登记的 Linux 测试服务器。三个 systemd 用例需要可用的 systemd 和 journal，SSH 账号使用 root 或已配置的免密 sudo。Compose 用例需要可访问的 Docker Engine、Docker Compose v2 和 `busybox:1.37.0` 镜像。四例均无需开放业务端口。
2. 在**运行后端的机器**上，把本目录的 [mapping-source](mapping-source/) 复制到 **StackPier 可执行文件所在目录**，副本命名为 `stackpier-smoke-input`。确认后端进程能读取 `stackpier-smoke-input/message.txt`，首行是 `smoke-v1`。浏览器上传成品与后端读取映射源是两个独立步骤。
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

**Compose 的权限要求。** 本轮实测中，Windows 后端把目录同步为 `0777`，任务详情显示映射「已确认」，随后 Compose 发布因 `unsafe_bind_source` 失败。要复现成功路径，可在 Linux 上运行同版本后端，将后端副本 `stackpier-smoke-input` 设为 `0755`、其中的 `message.txt` 设为 `0644`，再点击部署。容器的只读挂载和宿主目录的权限需要分别核对。

## 卸载与清理

1. 在工作负载详情执行「卸载」，等任务成功。工作负载记录随之移除。若同机同时部署了 `smoke-service` 和 `smoke-binary`，先卸载其中一个，再读取另一个的最新心跳，可核对 systemd 卸载的作用范围。
2. 回到「服务器存储」查看已解除关联的目标。卸载会保留已同步的文件或目录。测试数据可以丢弃时，核对服务器、slug 和完整目标路径，选择「删除远端内容」并输入清单显示的绝对路径。确认删除回执后，再按需「删除历史记录」。只删历史记录会保留远端数据，并失去通过该记录清理数据的入口。
3. 成品工作负载卸载后，可在成品库清理本次上传项。全部测试完成后，可移除后端的 `stackpier-smoke-input` 副本。再次测试前从仓库复制初始数据，并使用空闲的 slug。
