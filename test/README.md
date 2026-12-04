# 工作负载部署测试用例

在 StackPier Web 中连接后端，选择已添加的 Linux 测试服务器。成品服务、Systemd 服务和定时任务需要目标服务器运行 systemd，SSH 账号需要 root 或相应的免密 sudo 权限。Compose 用例需要 Docker Compose v2、可访问的 Docker Engine，以及从 Docker Hub 拉取 `busybox:1.37.0` 的能力。四个用例均无需开放端口。

在「工作负载」点击「新建工作负载」，按下表填写类型、名称和标识（slug），选择测试服务器后保存。在各用例详情点击「部署」，等任务显示成功后，核对观测状态并点击「读取日志」。

| 类型 | 名称和标识（slug） | 表单配置 | 预期观测状态和运行日志 |
| --- | --- | --- | --- |
| `binary` | 成品心跳 · `smoke-binary` | 先在「成品库」上传 [heartbeat.sh](binary/heartbeat.sh)，成品名称填 `smoke-binary`、版本填 `1.0.0`。回到工作负载表单，在「部署成品」选择它，「部署期望」选「运行」。 | 运行中（`running`），每 10 秒输出 `stackpier-smoke-binary`。 |
| `systemd_service` | Systemd 服务心跳 · `smoke-service` | 将 [exec-start.txt](systemd-service/exec-start.txt) 里的单行命令复制到「启动命令（ExecStart）」，「部署期望」选「运行」。 | 运行中（`running`），每 10 秒输出 `stackpier-smoke-service`。 |
| `docker_compose` | Compose 心跳 · `smoke-compose` | 将 [compose.yaml](docker-compose/compose.yaml) 全文复制到「Compose YAML」，勾选「启动前拉取镜像」，「部署期望」选「运行」。 | 运行中（`running`），每 5 秒输出 `stackpier-smoke-compose`。 |
| `systemd_timer` | 定时任务心跳 · `smoke-timer` | 「计划格式」选 `OnCalendar`，「计划表达式」填 `*-*-* *:*:00`，将 [run.sh](systemd-timer/run.sh) 全文复制到「脚本内容」，「启动命令（ExecStart）」留空，「部署期望」选「启用」。 | 已启用（`enabled`）。点击「立即触发」后产生一条 `stackpier-smoke-timer`，也可等待每分钟的计划执行。 |

如需复测启动和停止，前三个用例可尝试「停止」后再「启动」。定时任务可尝试「停用计划」后再「启用计划」。测试完成后，在各用例详情执行「卸载」。如需清理上传文件，等成品工作负载卸载成功后再从「成品库」删除 `smoke-binary` 成品。
