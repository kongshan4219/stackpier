# StackPier（栈桥）

个人自用的多服务器监控与工作负载管理平台。

## 当前范围与边界

- 本仓库同时维护 **Go + SQLite 后端**和 **Web 控制台**。后端可通过 HTTP API、任务入口和自动化测试独立验收。Linux amd64 发布版将控制台静态文件嵌入同一个可执行文件。
- 当前开发分支为 M6 第五阶段。已接入服务器监控、项目模板、二进制服务、systemd 常驻服务、定时任务、Docker Compose、任务查询和独立 Docker 卷管理。四类工作负载共用草稿、部署预览、逐版同步、日志、两种卸载和原地重部署。常驻服务可启停与重启。定时计划支持五段 Cron 和 OnCalendar，可单独启停或立即执行一次。Compose 在目标机准备镜像、按项目发布与启停，支持按服务查看各副本和日志。[M5 功能清单](docs/implemented-features.html)仅供查阅上一版。
- 「清理历史版本」核对全部相关目标机，保留最早在用版及以后的正文、任务和恢复所需快照、全部版本清单。无法核实时暂缓。服务器详情中的「彻底删除」先统一检查，再逐项完全卸载，最后清除该服务器记录。保留项目模板、Docker 卷和外部挂载。仅在原机已销毁时额外确认只清记录。
- **首次运行 M6 请使用全新的数据库路径**。结构版本 1 至 4 的 M6 库核验通过后自动升级到结构版本 5。程序拒绝 M5 及更早的库、空文件和无法核实的库。请保留旧数据，另设新的 `db_path`。项目模板默认存放在 `<data_dir>/artifacts/`，可通过 `artifact_dir` 独立设置。Web 单次上传文件内容默认上限为 1 GiB，可配置 `max_artifact_size_bytes`。
- **v0.6.0 为跨版本升级。请先完整备份平台数据和模板，升级成功后不能回滚到 v0.6.0 之前。** 安装验证失败仍会自动恢复。v0.6.0 及后续版本之间可使用兼容快照回滚。
- 管理机自动将已有项目模板迁移到 `<artifact_dir>/<template_id>/`，保留 UUID、历史和未登记内容。显示名保存在 `.history/template.json`。在 Web 中重命名只改显示名，离线实例不影响操作。目标机继续使用 `workloads/<slug>`。请勿手动移动受管目录。
- 直接放入的普通目录以原目录名作为初始显示名，启动或首次扫描时导入。规范小写 UUID 保留给模板标识。若旧模板使用这种名称或上次改名仍在迁移实例身份，请先用原版完成改名。
- 部署目标机需支持 SSH、SFTP、systemd、Python 3.8+ 与 Linux `renameat2`，使用 root 或可免密 sudo 的账号。定时任务还需要 `systemd-analyze calendar` 校验日历规则。Compose 使用本机 Docker Engine、Compose v2 插件与 `/var/run/docker.sock`。含 `build` 的服务还需要目标机具备构建能力。目标机不安装常驻代理。`deploy_timeout_sec` 默认 1800 秒，包含传输、拉取和构建。仅运行模式的 Compose 发布额外预留 `compose_wait_timeout_sec`，默认 120 秒。首次部署前可先查看[运行时约束](docs/spec/remote-runtime-spec.md#36-m6-目录成品运行时)。
- Compose 模板选择项目内的一个普通文件作为入口。当前预览对 `include`、`extends` 和 `build.additional_contexts` 采取保守处理，无法核实快照边界时会阻止部署。`volumes_from` 暂不支持。两种卸载均保留 Docker 卷、镜像及外部挂载来源。
- 前端源码、依赖锁文件和浏览器验收脚本位于 `web/`。开发与构建见 [Web 控制台](web/README.md)，API 联调见[前端对接说明](.agents/frontend-integration.md)。
- **权威合同**：产品需求、系统架构、技术规范与验收标准以本仓库 `docs/` 正式主题文档为唯一权威来源。

## 文档入口

| 入口 | 内容 |
| --- | --- |
| [开发规范](AGENTS.md) | 全局约束、强制完成门与按任务阅读入口。 |
| [文档目录](docs/README.md) | 按任务阅读路线、工程规范、业务主题索引与过程稿说明。 |
| [开发流程](docs/development-workflow.md) | 需求与决策、开工阅读、实现变更与验收交付。 |
| [测试指南](docs/testing.md) | 前端、后端、跨端与打包测试的命令、环境和通过标准。 |
| [工作区与版本管理](docs/workspace.md) | 隔离资源、分支与提交类型、首次提交与收尾核验。 |
| [规范维护](docs/documentation.md) | 文档分层、子目录 `README.md` / `AGENTS.md` 与过程稿同步规则。 |

首次阅读顺序：`AGENTS.md` → `docs/README.md` → 当前任务对应的主题文档、目标目录的 `README.md` / `AGENTS.md` 与相邻测试。

## 在 Linux amd64 上安装

正式版本通过 [GitHub Releases](https://github.com/kongshan4219/stackpier/releases) 分发。在使用 systemd 243 或更高版本的 Linux x86_64 服务器上，以有 sudo 权限的账号在 Bash 中执行下列命令。目标机需要能访问 GitHub Release 资产，并提供 Bash、curl、GNU coreutils、grep、getent 和 useradd。管理端安装和自更新无需 Python。

```bash
(set -o pipefail; curl -fsSL https://github.com/kongshan4219/stackpier/releases/latest/download/install.sh | sudo bash)
```

默认入口安装标记为 Latest 的正式版。固定安装正式版时，将 URL 中的 `latest/download` 换成 `download/v0.0.4`。以 `v0.0.4-pre` 为例，测试版的安装命令为

```bash
(set -o pipefail; curl -fsSL https://github.com/kongshan4219/stackpier/releases/download/v0.0.4-pre/install.sh | sudo bash)
```

每份 Release 安装脚本都已写入实际标签，执行时从该标签下载 `stackpier-linux-amd64` 和 `SHA256SUMS`。首次启动从 `127.0.0.1:8080` 起按端口号递增选择可用端口。安装成功后，脚本打印实际 nginx 上游地址，例如 `http://127.0.0.1:8081`。nginx 与后端部署在同一台主机时，将对应 `location` 的 `proxy_pass` 设为这个地址。

- `/opt/stackpier-server/config.json` 保存监听地址和管理 API 的 `master_key`，由 root 和专用服务账号读取。修改其中的 `listen_addr` 后执行 `sudo systemctl restart stackpier` 生效。例如，`"listen_addr": "0.0.0.0:8080"` 监听全部 IPv4 接口，也可指定本机网卡地址或使用 `[::]:8080` 监听 IPv6。安装器使用配置的固定端口检查服务，重复安装和升级会沿用该地址。
- `/opt/stackpier-server/data/` 默认保存 SQLite、项目模板和环境历史密钥。程序、版本记录、systemd 单元文件及备份也位于 `/opt/stackpier-server` 下。systemd 在系统目录登记服务链接，运行日志由 journal 管理。
- 同版本重复执行会检查服务、健康接口和鉴权接口。升级时先下载并核对 SHA-256，再停服，将原程序、配置、单元文件、版本和平台数据备份到 `backups/`。使用新版安装器跨越 v0.6.0 边界时还会单独备份项目模板。日常命令行升级请自行备份模板。平台快照排除模板根目录及其上传恢复区，回滚时保留它们。新版本验证失败会恢复该快照并启动旧服务。若升级进程意外中断，重新执行安装命令会先处理已登记的待恢复快照。备份包含凭据，由 root 保管。
- 可用 `systemctl status stackpier` 查看服务状态，用 `sudo journalctl -u stackpier -n 50` 查看近期日志。将输出的上游地址加上 `/api/v1/health` 即可检查健康状态。

发布版在 `/` 提供 Web 控制台，在 `/api/v1/` 提供 API。nginx 将整个站点转发到安装器输出的上游地址即可。浏览器从同一站点加载页面、资源并访问 API。

### 在控制台更新管理端

**已有实例首次启用自更新**时，管理员需在管理端主机运行一次 `v0.3.4` 或更高版本的官方安装脚本。若已通过旧版控制台升级主程序，请运行与当前版本匹配的脚本，再刷新「系统更新」。全新安装会自动启用。之后一键升级会同时更新程序、本机更新服务和 StackPier 的 systemd 配置。

控制台以 `stackpier` 账号运行，无需 sudo 权限。systemd 通过 `stackpier-update.socket` 启动独立的 root 更新服务 `stackpier-update`。这个 Go 进程持有安装锁，下载并校验程序和脚本，完成备份后启动 Bash 子进程执行目标版本的 `install.sh`。原 Go 进程负责验收和失败恢复，管理端重启不会中断更新。首次切换成功后，安装器会移除旧版的 `update.py`，保留已有备份。

更新服务会以 root 权限执行官方发行版的代码，仅向可信管理员提供主密钥，不要向其他用户开放此套接字。升级会替换安装器管理的三个单元文件，请勿直接在这些文件中保存自定义设置。

1. 使用主密钥进入「系统 → 系统更新」，页面自动显示 GitHub 最新正式版及更新日志。点击「检查更新」可手动刷新或重试。检查由管理端发起，需要能访问 GitHub API 和 Release 资产。
2. 等待部署、项目模板操作和服务器删除结束，确认备份目录有足够空间，再点击「立即升级」核对版本并确认。仅允许安装更高的官方最新正式版。更新服务会核对同一版本的 `stackpier-linux-amd64`、`install.sh` 和 `SHA256SUMS`。校验失败时不会停服切换。
3. 更新期间会暂停写操作并短暂重启管理端，已部署的工作负载保持运行。切换前自动保存平台快照和 `stackpier.service`，在 `updater/` 保存 `stackpier-update`、`stackpier-update.socket` 和 `stackpier-update@.service`，在 `templates/` 保存模板和上传恢复区副本。备份包含敏感数据，需要管理员按需清理并另行异机备份。
4. 页面会自动重连，也可稍后返回查看最近结果。更新服务会重载 systemd，验证新套接字能启动新版更新进程，并检查管理端健康和鉴权。切换或验证失败时自动恢复并复验旧程序、更新服务、三个单元、版本和平台数据，原模板目录保持不变。若提示人工恢复或控制台无法连接，先检查 `sudo journalctl -u 'stackpier-update*' -u stackpier.service -n 100` 和备份。保留 `.pending-upgrade` 和备份，排除故障后使用支持自更新的安装脚本和升级前的版本号恢复。

#### 查看和恢复本机备份

在「系统更新 → 本机备份」点击「查看备份」，按时间查看版本、大小、模板副本和限制原因。备份没有自动过期时间。确认删除会永久移除选中的整份快照（含其中的模板副本）。正在更新或等待恢复时不能清理。建议定期将重要备份另存至安全位置。

**手动回滚会覆盖快照之后的平台数据。** 确认目标版本和时间后，管理端先备份当前状态，再切换程序并恢复平台数据。当前配置、主密钥、模板、上传恢复区和远端负载保持不变。回滚后请核对服务器、部署记录和模板关联。验证失败时自动恢复操作前的状态。如提示需人工恢复，保留备份及恢复标记，按上文处理。

- 列表识别安装器在 `/opt/stackpier-server/backups/` 创建的标准快照。自定义归档不在管理范围内。v0.6.0 以前的备份可查看，无法手动恢复。
- 手动回滚会保留当前更新服务与 systemd 配置。恢复兼容的平台快照后按模板 UUID 核对当前显示名和版本。

### 维护者本地发布

在维护机的仓库根目录运行发布命令。将本次前后端改动和 `web/package-lock.json` 的变更提交到待发布版本。维护机需要 Go、Node.js、npm 和已登录的 GitHub CLI。下面以 `v0.0.4` 为例。

```bash
# 正式版：标签 v0.0.4，公开时设为 Latest
make publish v0.0.4

# 测试版：标签 v0.0.4-pre，公开为 pre-release，默认安装入口继续指向正式版
make publish v0.0.4 test
```

两个命令都填写基础版本 `vX.Y.Z`。仅末尾的 `test` 会追加 `-pre`。同一基础版本的正式版与测试版可按任意顺序发布，也可指向同一仓库提交。

命令按实际标签全名查重。本地或远端已存在该标签时，即使指向当前 `HEAD`，也会在构建前退出。远端查询失败或已有同名 Release（含草稿）也会停止。若发布中断后已留下标签或草稿，再次发布需选用新的实际标签。

发布命令在启动时固定 `HEAD` 的提交。预检通过后，从该提交取出 Go 源码、安装脚本和 `web/` 到临时目录，在快照的 `web/` 内按 `web/package-lock.json` 执行 `npm ci --include=dev`，再构建控制台到快照的 `internal/webui/dist/`。启用 `webui` 的 Go 测试和 Linux amd64 嵌入式构建通过后，为同一提交创建并推送实际标签。产物保存在 `bin/releases/<实际标签>/`。命令使用本机已登录的 `gh` 创建草稿、生成更新日志并上传附件，重新下载并核对 SHA-256，校验通过后按发布类型公开。

离线验证发布规则与安装器附件选择的命令见[测试指南 · 打包与安装验证](docs/testing.md#打包与安装验证)。

在一次性 Linux amd64/systemd 测试虚拟机中，可运行 `bash scripts/test-install.sh --disposable-vm <二进制路径> <版本化安装脚本路径>` 验证安装、端口顺延、升级与回滚。验收后该虚拟机上会保留测试服务。

## 本地开发与验收命令

前端、后端和跨端测试统一从[测试指南](docs/testing.md)进入，可按改动查找命令、运行目录与通过标准。启动本地 Web 开发服务器见 [Web 本地开发](web/README.md#本地开发)。

- **默认配置文件位置**：程序固定使用二进制可执行文件同目录下的 `config.json`（不提供 CLI 参数或环境变量覆盖路径）；首次启动且文件缺失时会自动创建默认配置并生成 32 字节随机十六进制 `master_key`，日志仅输出配置文件路径与脱敏摘要。
