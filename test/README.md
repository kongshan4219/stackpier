# 用 Web 验证四类工作负载的部署与文件同步

## 两台测试机的分工

| 位置 | 准备和用途 | 收尾检查 |
| --- | --- | --- |
| 服务机 `192.168.5.211` | `stackpier.service` 在 `8080` 提供已安装版本。浏览器验收从该版本复制可执行文件，在 `18082` 启动独立实例，使用本轮自己的配置、SQLite、成品和映射源。 | 临时服务退出、`18082` 释放、本轮目录消失，`8080` 健康检查仍返回 `ok`。 |
| 目标机 `192.168.5.213` | 通过 SSH 登记为本轮唯一目标。systemd 和 Docker Compose 承载工作负载，`managed_root` 使用 `/opt/sp-web-<run>`。 | 本轮单元、计时器、容器、Compose 网络及工作目录已清理，原有镜像、容器和卷与准备前一致。 |
| 开发机 | 在本仓库根目录执行下列命令。准备好 Python、`uv`、Chrome、两台机器的可信 SSH 主机密钥，以及 Git 忽略的 `.agents/test-backend.local.md`。 | 浏览器退出测试会话，保留本轮结果。 |

## 准备、执行和回收

本地凭据表有三行，第一列分别为 `` 当前后端 `master_key` ``、`SSH 用户` 和 `SSH 密码`，第二列的值用反引号包裹。当前环境使用同一组 root SSH 凭据连接两台机器。`prepare` 在隔离实例配置中写入当前测试密钥，浏览器脚本从本机文件读取密钥和 SSH 密码。

每轮选一个新的短标识，例如 `qa1209a`，并在本轮所有命令中使用同一个值。先确认 `.211:8080/api/v1/health` 正常，再核对 `.213` 的 `docker compose version`、`docker image inspect busybox:1.37.0`、`docker ps -a`、`docker network ls`、`docker volume ls` 和 `systemctl list-unit-files 'stackpier-*'`。记录基线，按本轮标识判断新增资源。

```bash
uv run --no-project --with paramiko python test/browser-env.py prepare qa1209a
uv run --no-project --with paramiko python test/browser-env.py status qa1209a
uv run --no-project --with playwright --with paramiko python test/browser-smoke.py --run qa1209a
uv run --no-project --with paramiko python test/browser-env.py clean qa1209a
uv run --no-project --with paramiko python test/browser-env.py status qa1209a
```

手工执行时，从准备完成的实例打开 `http://192.168.5.211:18082/`。使用新的浏览器上下文，确认弹出「输入访问密钥」且没有演示入口。输入本轮实例的密钥，验证通过后刷新页面，应继续显示总览。通过「服务器」添加 `.213:22`、填写本轮 `managed_root`，连接探测成功后再上传成品并执行下表。结束时退出会话，重新打开应再次要求密钥。

### 安装器验收

在 `.211` 记录 `VERSION`、`systemctl show stackpier.service -p InvocationID -p MainPID` 和 `8080` 健康状态。安装测试在同机独立的 systemd 客体内运行；搭建、运行、异常回收和宿主复验的完整命令见[安装器实机测试流程](install-check.md)。

首次安装、升级和回滚用一次性 Linux amd64 客体执行。客体需要 systemd 作为 PID 1、独立的 `/opt`、账号库和网络。将同一 Release 的 `stackpier-linux-amd64`、版本化 `install.sh`、`SHA256SUMS` 以及后端 `scripts/test-install.sh` 放入客体测试目录，执行以下命令。

```bash
sha256sum -c SHA256SUMS
bash test-install.sh --disposable-vm ./stackpier-linux-amd64 ./install.sh
```

以退出码 `0` 和 `Installation black-box tests passed` 为通过。该脚本把 Release 下载重定向到本地夹具，测试真实的安装、升级和回滚。测试服务和备份留在客体内，成功或失败后都应销毁本轮客体及其临时磁盘，再复核 `.211` 的原服务。

## 准备测试数据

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

1. 保存后点击「部署」，等任务成功。打开任务详情，在「映射执行结果」核对目标和「已确认」。前三类工作负载预期为 `running`，定时任务预期为 `enabled`。定时任务可点「立即触发」，等任务成功后点「读取日志」，按上表核对输出。其余三类直接读取日志。
2. 打开该服务器的「服务器存储」，在映射目标中核对绝对路径和「已同步」。文件映射的目标以 `/smoke-data/message.txt` 结尾，Compose 目录映射以 `/smoke-data` 结尾。Compose YAML 将该目录只读挂载到容器内的 `/smoke-data`。
3. 在开发机运行 `uv run --no-project --with paramiko python test/browser-env.py update-source qa1209a`，将 `.211` 本轮的源文件更新为 `smoke-v2`。对一个已部署的工作负载先重启（定时任务用「立即触发」），读取最新日志，仍应看到 `smoke-v1`。再点「重新部署」，等任务成功并产生下一条日志（定时任务可再次触发），同一标记后的值应变为 `smoke-v2`。逐个重新部署其他用例时，各自在部署后读到新值。

目录映射会镜像整个源目录，重新部署时会删除远端 `smoke-data` 中源端没有的内容。复测时始终使用这份专用测试目录。

## 卸载与清理

1. 在工作负载详情执行「卸载」，等任务成功。工作负载记录随之移除。若同机同时部署了本轮的 service 和 binary，先卸载其中一个，再读取另一个的最新心跳，可核对 systemd 卸载的作用范围。
2. 回到「服务器存储」查看已解除关联的目标。卸载会保留已同步的文件或目录。测试数据可以丢弃时，核对服务器、slug 和完整目标路径，选择「删除远端内容」并输入清单显示的绝对路径。确认删除回执后，再按需「删除历史记录」。只删历史记录会保留远端数据，并失去通过该记录清理数据的入口。
3. 删除本轮成品和服务器登记，退出浏览器会话。运行 `clean` 回收两台机器上的临时目录和服务，隔离数据库中的任务历史也随之清除。
4. 若部署超时、断线或测试中止，先用同一轮标识运行 `status`，打开 `18082` 的「任务记录」检查已有任务。等任务进入终态后，运行 `uv run --no-project --with playwright --with paramiko python test/browser-smoke.py --run qa1209a --cleanup-only` 回收已创建的业务数据，再运行 `clean`。若中止在登记服务器之前，可直接运行 `clean`。遇到挂载或资源占用，按任务和完整路径核对后处理并重试。最后确认两台 `status` 均显示 `phase=absent` 并复核基线。

## 双机实测记录（2026-12-09）

`v0.0.6` 在 `.211` 运行。最终轮次 `qa1209c` 用新的 Chrome 会话完成无效密钥拒绝、登录与刷新、SSH 探测、成品哈希核对、四类部署、四条映射、`smoke-v1` 日志和 `smoke-v2` 重部署。卸载后逐条删除远端映射与历史，清除成品和服务器登记，退出并复查密钥提示。

回收后，两台 `status` 均为 `absent`。`.211:18082` 拒绝连接，`:8080` 返回 `200` 和 `ok`，常驻服务的 PID 与 InvocationID 与测试前一致。`.213` 无本轮单元、计时戳、容器和网络；原有卷 `sp-ext-vol` 及两个镜像仍在。安装器在独立客体内完成黑盒流程，模拟 Release 下载及跨启动恢复的范围见[安装验收记录](install-check.md)。

## 历史联调环境（供对照）

本用例按 StackPier 后端 `9662eca` 编写。联调时，`192.168.5.211` 托管 Web 静态文件并运行 Linux 后端，后端通过 SSH 将工作负载部署到 Linux 测试服务器 `192.168.5.213`。四个用例可以单独运行，均通过日志核对实际同步的文件内容。

### 旧常驻实例入口验收（2026-12-09）

| 检查路径 | 实测结果 |
| --- | --- |
| 开发机 `.200` 的 Chrome `kongshan` → `http://127.0.0.1:5173` → `.211:18081` | **未通过。** 控制台显示「连接超时，请检查后端与代理配置。」同源 `/api/v1/health` 也超时。`.211` 上的路由查询显示，向 `.200` 返回 TCP 源端口 `18081` 的流量走 `lanproxytun`，SSH 源端口 `22` 的回包走 `ens33`。 |
| `.211` 本机 → `stackpier-test.service` → `.213` | **通过。** 常驻 API 健康检查返回 `200`。测试工作负载 `entry-qa-4a437ac7` 部署成功，状态为 `running`，日志接口读到 `entry-qa-4a437ac7-started`。卸载成功后，`.213` 的 systemd 单元为 `not-found`，本次临时目录和服务器登记均已清理。 |

部署任务 `32636c54-5857-4473-a855-05135f90e2e3`，卸载任务 `c3ab585d-c574-4206-9375-60d4acca86ea`。上次双 Linux 主机联调使用临时 Web 入口。本次检查时 `.211` 只监听 SSH 和 StackPier API 等服务。正式 Web 入口仍待提供地址并完成浏览器验收。
