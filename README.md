# StackPier（栈桥）

个人自用的多服务器监控与工作负载管理平台。

## 当前范围与边界

- 本仓库同时维护 **Go + SQLite 后端**和 **Web 控制台**。后端可通过 HTTP API、任务入口和自动化测试独立验收。Linux amd64 发布版将控制台静态文件嵌入同一个可执行文件。
- M7 增加[工作负载备份与恢复](#工作负载备份与恢复)。已接入服务器监控、项目模板、二进制服务、systemd 常驻服务、定时任务、Docker Compose、任务查询和独立 Docker 卷管理。四类工作负载共用草稿、部署预览、逐版同步、日志、两种卸载和原地重部署。常驻服务可启停与重启。定时计划支持五段 Cron 和 OnCalendar，可单独启停或立即执行一次。Compose 在目标机准备镜像、按项目发布与启停，支持按服务查看各副本和日志。
- 「清理历史版本」核对全部相关目标机，保留最早在用版及以后的正文、任务和恢复所需快照、全部版本清单。无法核实时暂缓。服务器详情中的「彻底删除」先统一检查，再逐项完全卸载，最后清除该服务器记录。保留项目模板、Docker 卷和外部挂载。仅在原机已销毁时额外确认只清记录。
- M8 增加独立的[证书管理](#证书管理)。管理机可导入、签发、续签和恢复证书。M9 支持将发布的证书和私钥同步到指定服务器。M10 增加复用现有 Cloudflare 凭据的[DNS 管理](#dns-管理)。
- 经核验的 M6 代际结构版本 1 至 7 自动升级到结构版本 8。程序拒绝 M5 及更早的库、空文件和无法核实的库。此时请保留旧数据，另设新的 `db_path`。项目模板默认存放在 `<data_dir>/artifacts/`，可通过 `artifact_dir` 独立设置。Web 单次上传模板文件内容默认上限为 1 GiB，可配置 `max_artifact_size_bytes`。
- **跨版本升级前请完整备份平台数据和模板。** v0.6.0 升级成功后不能手动回滚到更早版本。首次写入业务备份状态后，禁止手动回滚到不支持业务备份的版本。安装验证失败仍会自动恢复。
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
| [已实现功能清单](docs/implemented-features.html) | 功能概览，可按关键词、方法和路径筛选当前 HTTP 操作。 |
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

### 工作负载备份与恢复

「资源与任务 → 备份管理」管理实例数据、归档和副本。管理机的系统更新快照单独保存在 `backups/`。平台升级、自动恢复及手动回滚均保留业务备份库。**业务备份以明文保存**，完整灾备包包含模板、运行配置、环境变量和凭据。请限制目录、下载文件和副本的访问权限。

1. 使用本版安装器首次安装或从 M6 升级时，会为 `stackpier` 服务账号准备默认目录 `/opt/stackpier-server/workload-backups/`。已有目录不自动改权限。自定义目录、挂载盘和同步目录需预先就绪，首次绑定时使用独立空目录。Linux 上服务账号须能读写，目录权限设为 `0700`。在「存储设置」检查路径、设备、挂载点和剩余空间。
2. 在项目模板根目录维护 `stackpier-backup.json` 并登记版本。在版本历史中审核备份定义、执行用户、授权变量和文件范围，确认后启用。在已部署实例的「备份」中立即执行或加入定时计划。计划保存后单独批准，按实际部署版本执行。可在「执行批次」查看结果、重试或核实未知状态。
3. 在「备份记录」选择已保存的数据或导入现有文件，选择兼容版本和恢复方式，从备份新建实例。也可在尚未触及目标机的草稿中绑定初始数据。首次部署写入空目标后，先验证业务再记录演练结果。MySQL 初始化 SQL 需另行预览并确认清理。

存储和通知由管理员编辑 `config.json` 后重启管理端配置。以下字段可按需添加到现有配置，保留原有主密钥和其他设置。

```json
{
  "workload_backup_dir": "/opt/stackpier-server/workload-backups",
  "backup_destinations": [
    {"id": "secondary", "kind": "directory", "path": "/srv/stackpier-copies", "min_free_bytes": 1073741824}
  ],
  "backup_limits": {"max_item_bytes": 4294967296, "min_free_bytes": 1073741824}
}
```

- 主库及副本使用互不交叠的绝对路径，避开平台数据、数据库、模板、升级快照、缓存和凭据目录。挂载盘使用 `kind=mount` 并指定 `expected_device` 与 `mount_point`。同步目录使用 `kind=sync`，控制台仅核实本地写入结果。已有库缺失或身份变化时，请先检查原设备和挂载，勿以新建空目录替代原库。
- `backup_limits` 未填写的项沿用默认值。默认每项最多 4 GiB、10 万条目，主库保留 1 GiB，最多同时取回 2 项，每个目的地并发 1 项。默认导出超时 3600 秒，无进度超时 120 秒。
- 可选 `backup_webhooks` 为数组，每项指定 `id`、HTTPS `url`、允许访问的网段 `allowed_cidrs`。需要认证时另配 `credential_file` 绝对路径，文件只存 Bearer 令牌，限制为服务账号可读，最多 4096 字节。计划仅选择已配置的 ID。配置约束与默认值见[数据模型 §5.4](docs/spec/data-model-spec.md#54-m7-业务备份)。

### 证书管理

从「资源与任务 → 证书管理」进入，无需先添加服务器。提交私钥或 API Token 请使用可信 HTTPS，或通过 SSH 隧道访问本机回环地址。TLS 在代理终止时应保护代理与管理端之间的链路。

1. **导入已有证书**时，提交 PEM 完整链和无口令私钥，或分别提交叶证书、中间链和私钥。确认域名、有效期和目录。首次导入默认只提醒。接替原续签流程前，先比对叶证书指纹，单独停用旧签发入口，保留原上传和其他定时任务，再修改证书配置启用自动续签。
2. **申请新证书**时，先登记 Cloudflare API Token，授权范围限所需 Zone 的读取和 DNS 编辑。验证有效性、核对可见 Zone，注册 Let's Encrypt 账户并确认条款。根域和泛域分别填写，跨 Zone 可覆盖默认凭据。预览只做核对。确认后从「执行记录」跟踪 DNS-01、签发、发布和 TXT 清理。
3. **核对续签与提醒**时，在「检查设置」选择已配置的 `backup_webhooks` 目的地。默认每天上海时间 02:00 检查，自动续签默认提前 15 天，最多提前本版有效期的三分之一。恢复历史版本会暂停自动续签，仍有到期提醒。清理失败只重试清理，结果不明先核实。

标准安装的示例目录为 `/opt/stackpier-server/data/cert/example.com/`。自定义 `data_dir` 时位于 `<data_dir>/cert/<目录名>/`。目录创建后固定，每次发布整组切换。目录为 `0700`，`cert.pem`、`chain.pem` 和 `fullchain.pem` 为 `0644`，无口令私钥 `privkey.pem` 为 `0600`。控制台仅可下载公开链。

**服务器同步。** 在证书详情的「服务器同步」中点击「添加服务器」，选择已核对 SSH 主机指纹的目标，确认接收私钥的服务器和目录。升级后默认没有同步关系。添加时可选择立即同步当前版本，开启自动同步后，首次签发、续签、导入新版本或恢复历史版本成功时会同步到所选服务器。暂停自动续签不会关闭同步。

目标机路径固定为 `<managed_root>/cert/<目录名>/`，例如 `/opt/stackpier/cert/example.com/`。可在证书详情复制。目标机由 root 持有目录和四份文件，权限见[远端目录规范](docs/spec/remote-runtime-spec.md#24-m9-目标机证书目录)。有权限的服务可直接读取固定路径。自行复制文件时，请按[复制一致性要求](docs/spec/data-model-spec.md#22-文件权限与复制一致性)核对链、指纹和密钥配对。StackPier 不绑定工作负载，也不会重载或重启服务。

单台同步失败时可独立重试，结果不明时先点「核实」。移除关系后，目标机仍保留证书和私钥。彻底删除证书或服务器前请先解除关系，并自行清理不再使用的副本。

**运行条件。** 管理机需支持 Linux `openat2` 与同一挂载内的 `renameat2` 目录交换。公开信任根取自 `/etc/ca-certificates.conf` 已启用的 `/usr/share/ca-certificates/mozilla/*.crt`。仅添加到系统信任库的私有根无法用于导入。缺少受支持的根目录或交换能力时，检查设置会显示发布受限。申请和续签需能访问 Let's Encrypt、Cloudflare API 和权威 DNS。

**备份和恢复。** 完整保管平台库、`<data_dir>/.certificate.key` 和整个 `cert/`，包括隐藏的账户、历史及暂存区。快照按含明文私钥保护。缺钥时保留原状并查找同一套备份。已有证书状态时，平台恢复会拒绝无法核验或不支持该结构的快照。恢复后先核对未决订单、TXT 和当前文件，再手动开启自动续签。

### DNS 管理

从「资源与任务 → DNS 管理」进入，直接复用[证书管理](#证书管理)中已登记的 Cloudflare API Token，无需维护第二套凭据，也不在本地 SQLite 缓存解析记录。

1. **查看域名与记录**：按启用中的 Cloudflare 凭据实时列出可见 Zone（域名、状态、Zone ID 与权威 NS）及解析记录，支持按记录类型和关键词筛选。
2. **增删改与代理切换**：支持 `A`、`AAAA`、`CNAME`、`TXT`、`MX`、`NS`、`CAA`、`SRV` 八类记录的单条增删改，其余既有类型只读展示。`A`、`AAAA`、`CNAME` 同时支持在列表行内一键切换 Cloudflare 代理（小黄云）与在编辑弹窗内保存；新增或编辑 `A` / `AAAA` 记录时可从已登记服务器列表快捷填入 IP。
3. **证书验证保护**：正在进行证书 DNS-01 验证的 `_acme-challenge` TXT 记录会标注「证书验证中」，前后端均禁止编辑或删除，防止打断自动签发与续签。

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
- 首次写入业务备份状态前会在 `<data_dir>/.stackpier-backup-used` 记录主库身份。此标记独立于平台快照，即使备份盘暂时离线也不能回滚到不兼容版本。请勿删除或替换标记。未使用业务备份时，旧版无法读取当前配置也会阻止手动回滚。恢复兼容快照后按「备份管理 → 存储设置」提示核对索引，再检查计划授权。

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

隔离开发或测试实例应将 `workload_backup_dir` 显式指向各自的临时目录，和 `data_dir` 并列。不要复用安装版业务备份库。

- **默认配置文件位置**：程序固定使用二进制可执行文件同目录下的 `config.json`（不提供 CLI 参数或环境变量覆盖路径）；首次启动且文件缺失时会自动创建默认配置并生成 32 字节随机十六进制 `master_key`，日志仅输出配置文件路径与脱敏摘要。
