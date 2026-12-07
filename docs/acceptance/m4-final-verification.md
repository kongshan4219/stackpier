# M4 合并后定向复验

**结论：合并后发现的问题已修复并通过复验，本修复分支满足 M4 后端放行要求。** 验证源码是 `fix/m4-final-acceptance@709418c`（基准 `feat/m4-docker-timer-sync@6508385`，第一批修复 `cc038db`）。本次不改变卷的管理范围、任何 HTTP 字段或 SQLite 格式。此前四类工作负载的实机全链路见 [M4 Linux 实机复验记录](m4-linux-reverification.md)；下列项目是合并后发现的问题及其独立对照，不将历史运行计作本次复跑。

## 回归依据

| 范围 | 复验与判定 |
| --- | --- |
| `AT-11` 目录清理 | 旧版在容器枚举或 inspect 零退出但带部分结果警告时仍会删目录。进一步的任务级对照表明，仅处理 CLI 的 stderr 不够：`down` 后若换到另一个 Engine，或 Engine 返回 HTTP 200 且卷列表带 `Warnings`，旧任务同样会成功。现要求任务失败，保留工作负载记录和控制文件；恢复完整观测后重新卸载才移除二者。项目容器/网络残留、停止容器只读引用、已脱挂 local bind 卷的设备和路径别名仍单独检查。 |
| `AT-11` 卷状态与回执 | 旧版可能把替换 Engine 上的缺失写为原卷的 `absent`。改为在同一条连接核验身份、读全部容器摘要、按名查卷、必要时非强制删除。刷新与删除均覆盖身份不符：`GET` 仍可读取上次完整观测的状态、时间和挂载历史；未确认不写成 `absent`。大于 4 MiB 的合法容器清单有单独的回归，不靠提高整表大小阈值。 |
| `AT-02`、`AT-11` HTTP 合同 | 健康入口对缺失、错误和正确 Token 均返回 `200`。三个卷端点缺失或错 Token 返回 `401`；在两个有效服务器之间交叉提交真实卷记录 ID 返回 `404`；逐请求核对没有远端调用。共享卷 HTTP 历史核对实际容器 ID、挂载点、读写模式、首次/最近观测时间。 |
| `AT-11` 保卷与删除正例 | 两套独立数据库分别执行省略 `purge_volumes` 和显式 `false` 的卸载；核对当前、退休、external、匿名卷及其历史都保留。平台外已消失和本次成功删除分别得到 `absent/absent` 和 `absent/deleted`；DELETE 后立即 GET 对照，未用 refresh 补写回执。 |
| `AT-01` POSIX 权限 | 在本机一次性 WSL2 Linux 以 UID/GID `65534`、`umask 000` 执行 `TestLoadOrCreate_CreatesDefaultConfigWhenMissing`，实测新 `config.json` 为 `0600`；不可读配置拒绝和数据目录/文件 `0700/0600` 的 Linux 测试也通过。发行版及暂存测试文件已清理。 |

## 最终 Linux 定向联调

在本机一次性 WSL2 Alpine 中，从最终生产源码构建 Linux/amd64 二进制，核对运行文件 SHA-256 为 `ea6e66d0b4937cdccb8fc139801fa4af9e1f25ab5337ec80ef8bced36c3e3d56`。公开 HTTP 路由连接独立 SQLite，经生产 SSH 客户端、回环 OpenSSH，运行 Compose v2.36.2 和 Docker Engine 28.3.3。未使用历史测试主机。

- 停止容器以只读方式挂载目标卷，刷新结果为 `in_use`；DELETE 返回 `409 CONFLICT`，随后的 GET 仍记录占用。
- 普通卸载任务成功，工作负载 GET 返回 `404`，项目容器、网络和目录消失；三个卷均仍在，状态为 `unused`，挂载历史保留。
- 删除空闲卷和对平台外已删除的卷发起删除均返回 `200`，结果分别为 `deleted` 和 `absent`。每次立即 GET（不刷新），整条记录与 DELETE 返回一致。邻卷的 API 记录、Engine inspect 和卷内校验文件未变。
- 实际容器列表响应在 API v1.41 和 v1.51 下均为 **4,747,904 字节**；六个无挂载容器返回 `Mounts: []`，未阻断目录检查或空闲卷删除。本地卷列表的正常字段为 `Warnings: null`。非空警告、坏尾、截断、换 Engine、SSH 回执丢失属于隔离故障测试；没有在真实 Engine 上人为触发。
- 停止专属后端与 Engine，注销发行版并删除临时文件。复核 `wsl --list --quiet` 为空。没有操作宿主既有工作负载、历史 VM 或生产资源。

## 最终自动化与边界

Windows amd64、Go 1.26.0，指定离线 Compose v2.39.4 执行 `go test -json ./... -count=1`：14 个有测试的包全部通过，含子测试 **1749 项通过、0 失败、2 项 POSIX 测试在 Windows 跳过**；权限场景已在 Linux 单独执行。七个关键包的竞态检查（参数同[本地记录](m4-local-verification.md)）、`go vet ./...`、`go mod verify`、Windows amd64 与零 CGO Linux amd64 构建均通过。独立代码复审核对了连接绑定、警告处理和大清单正反路径。

本轮真实联调针对变更的 Compose 卸载和独立卷入口；未在新环境重复未变更的另外三类工作负载或 Swarm。目录清理检查与宿主递归删除不是原子操作，仍要求二者之间宿主挂载关系稳定（见[远端运行时规范](../spec/remote-runtime-spec.md)）。
