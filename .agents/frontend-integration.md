# StackPier 前端 Agent 对接交接

## 适用范围与来源

- 本说明供 `web/` 的 API 客户端、状态管理、表单和前后端联调共用。前端命令见 [Web README](../web/README.md)。当前工作负载使用项目模板版本、部署预览和实例目录模型。历史版本的验收结果见 [M5 Linux 验收记录](../docs/acceptance/m5-linux-verification.md)。
- 按目标后端版本核对 [HTTP 协议](../docs/spec/api-protocol-spec.md)、[配置与状态](../docs/spec/data-model-spec.md)、[负载字段与远端限制](../docs/spec/remote-runtime-spec.md)、[验收场景](../docs/acceptance/acceptance-spec.md)及 [API 实现](../internal/api/)。遇到未提供的能力，将其列为待确认项，避免用模拟成功代替后端结果。

## M7 实时备份进度

批次详情沿用 GET 接口；attempt.progress 与 postprocess_progress 是独立观测，不能据此判定成功。已知总量显示阶段进度，未知量显示计数或耗时；失败保留最后观测，刷新不清空已选中或展开的项目。

## M10 Cloudflare DNS 管理

- 侧边栏「资源与任务」提供 `#/dns` 入口（页签含「域名解析」和「Cloudflare 凭据」），复用 `/cloudflare/credentials` 与 `/cloudflare/credentials/{id}/zones`（含只读 `name_servers`）以及既有凭据维护组件。按[产品 §4.12](../docs/product/product-design.md#412-m10-cloudflare-dns-管理)与[HTTP §4.13](../docs/spec/api-protocol-spec.md#413-m10-cloudflare-dns-管理接口)对接。
- DNS 记录实时查询 `GET /cloudflare/credentials/{id}/zones/{zone_id}/records`（支持 `type` 与 `q`），创建用 `POST`，编辑与行内小黄云切换均用 `PATCH`，删除用 `DELETE`。修改和删除随请求附带当前记录的 `modified_on` 作为 `expected_modified_on`，遇 `409 CONFLICT`（`reason=record_changed`）提示记录已被外部更新并引导刷新。
- 仅 `editable=true`（`A/AAAA/CNAME/TXT/MX/NS/CAA/SRV` 且 `protected=false`）的记录允许编辑与删除。`protected=true`（`protected_reason=acme_challenge_active`）显示「证书验证中」并禁用改删；其余非支持类型标注只读并禁用改删。
- 代理（小黄云）开关同时支持在列表行内一键切换（仅发 `{"proxied": ..., "expected_modified_on": ...}`）与在编辑弹窗内随表单保存；仅 `A`/`AAAA`/`CNAME` 且 `proxiable=true` 且未受保护时允许切换，开启代理时 TTL 自动固定为 `1`（自动）。
- 新增/编辑 `A` / `AAAA` 记录时可读取 `GET /servers`，仅筛选合法 IPv4 / IPv6 的 `host` 供快捷填入，不建立任何服务器绑定关系。
- 上游权限错误返回 `502 CLOUDFLARE_API_FAILED`（`reason=credential_denied`），限流返回 `429 RATE_LIMITED`（可含 `retry_after`），不会触发主密钥失效登出。

## M9 服务器证书同步

- 入口与行为见[产品 §4.11](../docs/product/product-design.md#411-m9-服务器证书同步)，按[HTTP §4.12](../docs/spec/api-protocol-spec.md#412-m9-服务器证书同步)和[数据 §5.6](../docs/spec/data-model-spec.md#56-m9-服务器证书同步)区分本地执行、远端任务和自动开关。前端从关系响应复制目标路径，不自行拼接。任务详情不假定有工作负载。
- 预览逐台展示私钥接收范围，回执丢失按同步请求键查询。受理后按任务 ID 跟踪，未决只允许核实或明确放弃跟踪。服务器详情只读，删除保护给出关联入口。打包版按[验收 §4.8](../docs/acceptance/acceptance-spec.md#48-m9-服务器证书同步)验证。

## M8 证书管理

- DNS 生效阶段按最后一次检查区分查询超时（`dns_query_timeout`）、查询失败（`dns_query_failed`）和未确认全部 TXT（`dns_timeout`，兼容旧记录）。仅展示固定提示，不回显原始错误。签发中的临时 TXT 可显示清理待处理，是否告警以 `needs_attention` 为准。

- 页面入口 `#/certificates`，含证书、ACME 账户、执行记录、Cloudflare 凭据和检查设置。按 [HTTP §4.10](../docs/spec/api-protocol-spec.md#410-m8-证书管理接口)、[证书路由](../internal/api/certificates.go)及[返回结构](../internal/certificate/types.go)核对。证书操作独立于服务器、工作负载和任务。
- 修改请求用 UUID `Idempotency-Key`，已有资源带修订。预览不传确认字段，确认时重提交原输入和 `confirm_token`，彻底删除另传完整目录名。回执丢失用 `/certificate-requests/{key}` 查原结果，查不到时不自动重发。异步受理按 `run_id` 跟踪终态，未知结果只能核实。
- 申请展示每个 Zone 的凭据和域名，详情区分下次申请配置与当前 SAN。文件操作只复制路径、下载公开链。Token 和私钥限 HTTPS 或可信回环入口，留在当前表单，禁止写入地址、浏览器持久存储、错误详情及日志。输入 Token 留空只在编辑时表示保留。
- 目录发布、DNS 清理、通知投递分别核对。清理或投递重试不能产生新订单。关闭自动续签仍保留提醒。系统快照 `certificate_snapshot_invalid` 时禁止恢复并展示原因。复验见[证书管理回环检查](../web/test/README.md#证书管理回环检查)。

## M7 备份管理

按[HTTP §4.9](../docs/spec/api-protocol-spec.md#49-m7-备份管理接口)和[架构 §9.3](../docs/architecture/architecture-design.md#93-m7-备份管理)对接。控制台入口见 [backups.tsx](../web/src/backups.tsx)，打包版验收见[备份管理回环检查](../web/test/README.md#备份管理回环检查)。

- **只读冻结态与切换**：进入备份页面首先读取 `GET /backup-system/status`。当 `mode === "frozen_legacy"` 时顶部常驻只读冻结横幅，停用并禁用所有新建/编辑/启用/运行/导入/恢复等写操作（后端返回 `409 backup_legacy_frozen`），仅保留旧记录查询与流式下载导出。提供「确认已导出并切换到新版」入口，先调 `POST /backup-system/switch-v2/preview` 展示清理范围与旧归档保留说明，经用户勾选已导出并输入 `SWITCH_TO_V2` 后调用 `POST /backup-system/switch-v2`（附带 UUID `Idempotency-Key` 与 `confirm_token`）。
- **失败原因**：单实例备份预览的 `blockers` 与提交时的 `409 error.details.reason` 区分 `approval_required`（待审批）和 `approval_stale`（审批失效）。异步备份从批次成员和对应尝试的 `reason` 读取 `empty_backup`（备份输出为空）。
- **模板级备份配置与版本审批**：在项目模板「备份配置与审批」中对接 `GET/PUT /project-templates/{template_id}/backup-config`（字段：`enabled`、`run_as`、`requires_running`、`container_access`、`env_names`、`timeout_sec`、`max_bytes`、`revision`）及 `POST /project-templates/{template_id}/versions/{version}/backup-approval/preview|backup-approval`。不展示旧版 `backup-definition`、`method_id`、`format_id`、`content_mode` 或 JSON 配置文件编辑器。仅在模板版本、`run_as`、`container_access`、`env_names` 变化时提示待重新审批；调整 `timeout_sec`、`max_bytes`、`requires_running` 不触发重审提示。
- **备份计划、批次与记录**：按备份计划、执行批次、备份记录、存储设置组织。各视图使用 `#/backups/<view>`，可追加 `:<资源 ID>:<操作 ID>`。除预览和逐文件上传外，备份写请求携带 UUID 格式的 `Idempotency-Key`，丢失回执时按原键查询 `GET /backup-requests/{key}`。状态按批次、成员、尝试和单机任务分别轮询，`202` 后使用对应资源 ID，网络超时通过请求键核对，不自动重放。展示跳过、待核实、`systemd_unit`、保留的有效文件、缺失副本与独立 Webhook 失败状态。
- **外部导入与下载**：`POST /backup-imports/preview` 仅传 `template_id`、`version`、`source`、可选 `data_at` 与 `entries`（不再传 `format_id`/`format_version`）。下载按 API 下载合同使用预览 scope 中 `download_filename` / `download_format` / 可选 `download_size_bytes`；保存选择器在确认用户手势中启动，校验实际 MIME、文件名及单文件长度后流式写入。失败 abort，不提交半成品；不支持流式保存时维持 32 MiB 有界 Blob fallback，未知压缩大小只展示已传输字节。保持 Bearer 请求头，禁止将主密钥写入 URL、日志、持久化状态或错误提示。不提供备份加密或密钥管理入口，无 `scope=package` 灾备包分支，计划启用、立即备份和下载前明确展示明文风险与副本目的地。
- **「初始数据」四步恢复向导**：仅未触及远端的新草稿可改。从 `GET /workload-backups/{id}/restore-options` 读取候选版本、`has_restore_script` 与审批状态。`POST /workloads` 的 `initial_backup` 提交 `{backup_id, target_version, restore_mode: "script" | "extract", extract_subdir?}`（移除 `restore_profile_id` 与 `config_source=disaster`）。目标版本无 `restore.sh` 时，提示管理员下载归档或显式填写工作负载项目目录内不存在的相对子目录名进行安全解压（禁止 `..` 与绝对路径）。预览按四步顺序展示（部署模板文件不启动 → 上传并校验备份 → 执行 `restore.sh` 或安全解压 → 成功后启动服务），确认部署仍只提交 `deploy_token`。详情读 `GET /workloads/{id}/restore` 展示阶段、验证状态与核实入口（无 MySQL SQL 专用清理按钮），中断或失败不自动重跑。
- **清理、保护与回滚**：清理、保护、删除与回滚页面列出保留或阻止原因。同步目录只显示本地写入状态。预览凭据失效后保留表单并重新预览。首次写入 M7 业务状态后，按服务端返回的 `can_restore` 和 `reason=backup_generation_unsupported` 禁用不兼容旧版手动回滚。未知原因使用安全文案。

## 系统设置

- 侧边栏「系统」区域在「系统更新」上方提供 `#/system-settings` 入口，对接 [HTTP API §4.11](../docs/spec/api-protocol-spec.md#411-系统设置接口)。进入页面读取 `GET /system/settings`，展示只读基础路径（`config_path`、`data_dir`、`db_path`）与全量可编辑配置（`listen_addr`、监控与探测、部署与任务、模板/备份存储路径、`backup_limits`、`backup_destinations`、`backup_webhooks`）。
- 提交修改使用 `PUT /system/settings`，携带 `revision`、`restart` 与 `settings`。修改 `listen_addr`、`artifact_dir`、`workload_backup_dir` 或勾选重启生效前须二次确认。
- 访问密钥不回显当前明文，仅显示配置与待生效状态；通过独立确认弹窗调用 `POST /system/settings/master-key` 更换（支持客户端生成 64 位随机十六进制密钥，不写入 URL、持久存储或日志）。
- 当 `restart_required=true` 且 `can_restart=true` 时提供「立即重启服务生效」调用 `POST /system/settings/restart`；重启受理（`202`）后仅轮询 `GET /system/settings` 跟踪 `last_operation`，断线期间自动重连、不自动重发写请求。若本次重启修改了 `master_key` 或 `listen_addr`，提示用户使用新密钥重新验证或同步调整反向代理上游。

## 系统更新

- `#/system-update` 使用[HTTP API §4.8](../docs/spec/api-protocol-spec.md#48-系统更新)。主密钥只发送给本站 API。进入或刷新页面时读取 `GET /system/update`，自动请求一次 `GET /system/update/latest` 显示最新正式版说明。「检查更新」可手动刷新或重试。升级、回滚和核实提交回执期间只轮询本机状态。
- `notes` 是不可信的 Markdown 原文。仅渲染允许的元素，保留 HTML 字面文本，禁止加载图片。只允许无凭据的绝对 HTTPS 链接，以 `noopener noreferrer` 在新标签页打开。空日志保留提示。
- `enabled` 表示已安装更新服务。仅在 `self_update=true`、目标版本更高、程序与安装脚本及校验清单齐全、当前无更新或恢复阻塞时允许升级。旧服务仍可检查更新和管理已有备份，按 `reason` 提示管理员首次运行新版安装脚本。确认时说明管理端、更新服务和 systemd 配置会一同切换或恢复。确认后向 `POST /system/update` 提交目标 `version`。202 表示已受理。轮询本机状态，重启断线期间保留进度并重连，不自动重发写请求。区分升级成功、未切换失败、已回滚和需要人工恢复。

- 点击「查看备份」时读取 `GET /system/update/backups`。仅用返回的 `id`，按 `can_delete`、`can_restore` 和 `reason` 展示限制。v0.6.0 跨版本升级成功后禁止回到更早版本。首次写入业务备份状态后，`backup_generation_unsupported` 表示不能手动恢复不兼容的旧版。验证失败仍自动恢复。旧更新器返回 503 时提示管理员更新安装脚本，保留检查正式版入口。
- 单份删除需确认，`DELETE /system/update/backups/{id}` 不带正文。回滚需明确提示平台数据的覆盖范围，以 `POST /system/update/backups/{id}/restore` 确认目标 `version`。操作 `kind=restore` 时，`succeeded` 表示手动回滚成功，`rolled_back` 表示手动回滚失败且已恢复操作前状态。断线后只查询进度，禁止自动重发写请求。

## M6 项目模板接口

[M6 HTTP API §4.7](../docs/spec/api-protocol-spec.md#47-m6-接口协议) 已接入项目模板、历史清理、彻底删除服务器、二进制服务、systemd 常驻服务、定时任务、Docker Compose 与共用部署流程。下文「HTTP 客户端」及后续章节仍按 M0–M5 编写。

- 使用 `/api/v1/project-templates` 管理项目模板。已索引模板的路径参数、工作负载表单选择及保存使用 `template_id`。Web 展示 `template_name`。上传按显示名定位。直接放入的未索引目录暂按名称访问，扫描成功后使用返回的 ID。`project_name` 仅表示 Docker Compose 项目名。
- 在「项目模板」中使用 `PATCH /api/v1/project-templates/{template_id}` 改名，正文只提交 `{"template_name":"订单服务"}`，与 `auto_scan` 分开提交。改名无需连接目标机。成功后刷新显示名，失败时保留输入并展示原因，不自动重试。
- 扫描和清理历史按操作 ID 查询 `/api/v1/template-operations/{id}`。工作负载按实例 ID 访问 `/api/v1/workloads/{id}`，部署等动作按任务 ID 查询 `/api/v1/tasks/{id}`。
- 手动扫描和历史清理受理后，按站点保留尚需查询的 `data.operation_id`，重新打开页面时用原 ID 恢复查询。按[HTTP 协议 §4.7](../docs/spec/api-protocol-spec.md#模板操作进度)展示逐项结果。扫描 `completed` 时仍须区分新登记、未变化、跳过和失败。清理展示逐版进度及暂缓或停止原因。管理机重启导致的 `interrupted` 显示为中断，不自动再次提交。
- 同一站点多个标签页发起的操作按 ID 分别保存。重开页面时逐项查询，完成、关闭结果或重试读取只影响对应操作。恢复其他表单的进度时不得自动替当前表单选择模板。
- M6 不提供模板目录或快照下载，移除旧单文件上传、内联内容和文件映射流程。独立卷管理继续使用原接口。

**编辑模板文件。** 按[HTTP 协议 §4.7](../docs/spec/api-protocol-spec.md#模板文件编辑)从 `GET /project-templates/{name}/files` 获取工作目录路径。用户选择后才通过 `GET …/file?path=…` 读取单个文件。用 `PUT …/file` 提交路径、完整正文和本次读取的 `edit_token`，成功后换用返回的凭据。正文和凭据只保留在编辑器内存中。遇到 `file_changed` 时保留草稿并提示重新读取，放弃修改前需确认。保存不触发扫描或部署。

**目录上传。** 先完整枚举所选目录，包含隐藏文件、子目录和空目录。无法枚举、发现保留名称或超限时提示原因并停止，不得丢弃条目后上传。向 `POST /api/v1/project-templates/upload-preview` 只提交 `template_name`。预检查被拒绝或用户取消时不发送文件。

按 [HTTP 协议 §4.7](../docs/spec/api-protocol-spec.md#目录上传协议) 构造 `FormData`，先追加 `manifest` JSON 文本，再按 `file_index` 追加 `file_0`、`file_1` 等文件字段。`manifest` 始终携带 `data.upload_token` 的值，字段名为 `upload_token`。仅当 `data.requires_overwrite_confirmation` 为 `true` 且用户明确确认后才发送 `confirm_overwrite: true`。文件直接使用 `File` 对象，路径写在清单中。无需压缩、计算哈希或手动设置 multipart 边界。模板名称或现场变更后重新预检查，不复用旧凭据或上次确认。上传成功后刷新工作目录状态，等待用户手动扫描登记。

**删除项目模板。** 先调用 `POST /api/v1/project-templates/{name}/delete-preview`，按 [HTTP 协议 §4.7](../docs/spec/api-protocol-spec.md#删除项目模板) 展示范围、关联工作负载和阻止原因。`directory_missing` 为真时明确提示只移除索引。存在阻塞项或没有 `delete_token` 时禁止提交。让用户手动输入完整名称，完全一致后向 `DELETE /api/v1/project-templates/{name}` 发送 JSON 字段 `confirm_template_name` 和 `delete_token`。范围变化时清空确认内容并重新预览，不自动重试或调用卸载。

## M6 工作负载创建与编辑（四类均已接入）

按[HTTP 协议 §4.7](../docs/spec/api-protocol-spec.md#工作负载配置与部署)向 `POST /api/v1/workloads` 提交 `server_id`、`slug`、`type`、`template_name`、`name`、`desired_state`、`spec_json`，可补充 `description` 和 `env_json`。常驻默认选 `running`，定时任务默认选 `enabled`。`spec_json` 和 `env_json` 均传对象。禁止发送旧别名、内联文件、文件映射和客户端选定的版本。

- `binary` 选 `executable`，`args` 逐项填写。
- `systemd_service` 填 `exec_start`。
- `systemd_timer` 填 `exec_start`、`schedule_type` 和 `schedule`，`persistent` 默认开启。
- 上述三类可设 `working_dir`（默认 `.`）及 `run_user`。前两类可设 `restart_policy`（默认 `on-failure`）。
- `docker_compose` 的 `spec_json` 只传 `compose_file`。程序、Compose 文件和工作目录路径均相对项目根目录。

`PATCH /api/v1/workloads/{id}` 不发送 `server_id`、`slug`、`type`。普通编辑只提交变更字段。修改 `spec_json` 或 `env_json` 时发送对应对象的完整新值，二者分别整体替换。用 `env_json: {}` 清空环境变量。仅首次写入目标机前可改选模板，确认后重置表单运行选项并清空环境变量，保存时一并提交新 `template_name` 和完整 `spec_json`。换模板时省略 `env_json` 也不保留旧值。

创建返回 `201`，编辑返回 `200`。对比 `data.validated_version` 与表单所用版本，版本变化时提示用户。路径校验失败时标出路径、保留其他输入。保存后展示「配置待部署」，不自动部署。

## M6 工作负载部署（四类均已接入）

列表和详情使用 `remote_touched` 区分草稿和已写入或结果待核实的实例，`uninstalled` 表示已保留运行数据卸载。仅草稿可直接 `DELETE /api/v1/workloads/{id}`。卸载动作必须显式发送 `remove_mode`，值为 `keep_data` 或 `full`。后者成功后返回工作负载列表。

首次部署、升级、同版重部署、卸载后重新部署和中断恢复都先请求 `POST /api/v1/workloads/{id}/deploy-preview`。按[HTTP 协议 §4.7](../docs/spec/api-protocol-spec.md#部署预览与确认)分开展示发布和同步版本、目标与同步顺序、配置变化、文件统计、风险路径和 Compose 变更。`create_directories` 按项目相对路径展示，`removed_services` 每项显示 `service` 和 `container`。存在冲突或缺少 `deploy_token` 时不允许部署。用户确认后仅将 `deploy_token` 提交到 `POST /api/v1/workloads/{id}/actions/deploy`，收到 `202` 后用 `data.task_id` 查询任务。预览失效或执行时发现新的风险项，提示重新预览，不自动重提。

按[发布失败后的控制](../docs/spec/api-protocol-spec.md#发布失败后的控制)读取列表和详情的 `start_block_reason`。`sync_incomplete` 提示同步未完成，`release_unverified` 提示无法确认可用的已发布版本。两者均禁用适用的 `start`、`restart`、`trigger`，提示重新部署。`null` 只表示没有这两类限制。不得根据版本号差异、最近任务失败或容器健康状态自行推断。

保留详情、日志、配置编辑、重新部署及符合条件的 `stop`、`remove`。首次发布失败后允许停止归属明确的残留资源。定时任务以 `start`、`stop` 开关计划，以 `trigger` 立即执行一次，不提供重启。任务详情的 `error_details.timer_shutdown` 为 `disabled` 时提示已核实停用，为 `unconfirmed` 时明确提示仍可能触发。控制请求返回 `409 CONFLICT` 时按 `error.details.reason` 提示并刷新，后台失败时读取任务错误详情。重新部署成功后刷新工作负载状态，不自动重试原动作。

## M6 Compose 服务状态与日志

按[服务状态与日志协议](../docs/spec/api-protocol-spec.md#compose-服务状态与日志)读取 `GET /api/v1/workloads/{id}`。整体显示 `observed_state` 和 `last_synced_at`，按 `compose_services[].service` 分组，逐个展示 `containers` 的 `name`、`state`、`health` 和 `exit_code`。区分 `health` 为 `none`（未配置）和 `null`（不可用）。退出码 `0` 仍须显示，仅 `completed` 为真时标为「已完成」。`server_offline` 时显示离线，`compose_services` 为 `null` 时不沿用旧容器行。控制按钮只放在项目级。

日志默认请求 `GET /api/v1/workloads/{id}/logs`。在下拉框选择 `api` 后，请求 `?service=api`，显示该服务全部副本的日志，保留容器前缀。切回全部时省略 `service`。按每个容器取最近 1 至 2000 行，默认 200 行，合并输出仍受尾部 512 KiB 限制。服务无效或查询失败时提示原因，不自动切换为全部日志。

## M6 彻底删除服务器

服务器列表和详情的 `deletion` 包含最近一次删除的进度。状态为 `running` 时禁用服务器、卷和工作负载的变更入口。工作负载响应中的 `server_deleting` 表示所属服务器正在删除。删除预览的 `state_source` 为 `records`，`active_tasks` 是任务 ID 数组。

按[HTTP 协议 §4.7](../docs/spec/api-protocol-spec.md#彻底删除服务器)先请求 `POST /api/v1/servers/{id}/delete-preview`。离线时也可查看管理机记录。展示整机删除范围、保留资源和阻止原因。无有效 `delete_token` 或存在阻塞项时禁止提交。不能选择部分工作负载。

服务器被观测或其他操作占用时，预览可返回 `server_busy` 阻止项，提交也可能因新增占用返回 `409`。提示用户稍后重新预览，不重放删除请求。预览后改名按 `preview_stale` 处理，当前凭据下误填名称才是 `name_mismatch`。

用户手动输入完整名称后，向 `DELETE /api/v1/servers/{id}` 提交 `confirm_server_name`、本次服务器预览的 `delete_token` 及 `confirm_original_server_destroyed`。默认发送 `false`，只有用户额外勾选「原服务器已销毁，无法执行卸载」时才发送 `true` 并提示不连接原地址、只清除管理机记录。不得按离线或卸载失败自动选择。范围变化须重新预览并重置确认。收到 `202` 后保留 `data.operation_id` 用于查询，不能立即提示删除成功。

按站点保留待查询的操作 ID 和原 `server_id`。使用 `GET /api/v1/server-deletions/{operation_id}` 查询[服务器删除进度与成功回执](../docs/spec/api-protocol-spec.md#服务器删除进度与成功回执)。`running` 时显示 `phase`，卸载期间显示 `completed/total`。遇到 `failed` 或 `interrupted` 时展示逐项进度和脱敏原因，重试须重新预览确认。

`data.status` 为 `succeeded` 时按 `data.result` 展示结果。`uninstalled` 表示卸载并清理完成，`records_only` 须明确提示本次只清除管理机记录、未执行远端卸载，`no_remote_work` 表示原本无需远端卸载。刷新列表并清除已结束的查询及其本地标识。回执仅在管理机内存中保留 10 分钟，重启即失效。收到 `404 NOT_FOUND` 时按原 `server_id` 核对最新列表，记录仍在则显示实际状态，已不存在则提示记录已不存在且无法取得回执。列表查询失败时提示结果待核实。禁止按 IP 或名称匹配、直接提示成功或自动重提删除。

## M6 结构化错误（设计阶段）

按[结构化错误与预览阻止项](../docs/spec/api-protocol-spec.md#结构化错误与预览阻止项)区分三种情况。

- 预览检查完成返回 `200`。上传和两类删除读取 `data.blockers`，部署读取 `data.conflicts`。逐项展示原因及定位信息。存在阻止项或缺少对应凭据时禁用确认，上传不发送文件。检查本身失败时展示请求错误。
- 请求失败时按 HTTP 状态、`error.code`、`error.details.reason` 和 `error.details.action` 处理。按 `field` 或 `path` 定位问题。收到 `409 CONFLICT` 且 `reason=preview_stale`、`action=preview_again` 时，清空旧凭据和确认选择，提示重新预览。仅主密钥鉴权失败才需要重新输入访问密钥。
- 后台任务查询返回 `200` 仍须检查 `data.status`。失败时读取 `error_code`、`error_message` 和 `error_details`，显示适用的阶段、版本、路径及服务。模板操作和整机删除沿用操作与逐项结果。

文案仅作纯文本展示，不解析文案决定交互。未知原因显示通用提示，需确认的操作不自动重试。不得将凭据、环境变量值或完整请求写入日志或错误上报。

## HTTP 客户端

- 打包部署和联调使用一个 StackPier 站点地址。浏览器从 `/` 加载控制台，用相对路径 `/api/v1/*` 访问同一站点。后端无内置 CORS 中间件。使用反向代理时转发整个站点。Vite 热更新时的开发代理见 [Web 本地开发](../web/README.md#本地开发)。
- 首次访问弹窗提示输入访问密钥，验证成功后加载业务数据。仅在当前标签页的 `sessionStorage` 保存密钥，刷新后重新验证，退出或收到 401 时清除。删除旧版 `localStorage` 密钥，不自动迁移。只读演示仅在开发模式由用户从弹窗选择，鉴权失败时停留在密钥提示。
- `GET /api/v1/health` 免鉴权，返回 `200 {"data":{"status":"ok"}}`。其余请求带 `Authorization: Bearer <master_key>`，`GET /api/v1/auth/verify` 返回 `200 {"data":{"valid":true}}`。收到 `401 UNAUTHORIZED` 时进入客户端凭据校验或重新输入流程。后端鉴权使用主密钥，前端不调用登录、注册或刷新令牌接口。
- 普通带正文请求使用 `application/json`，单个 JSON 对象上限 `1 MiB`。发送允许的输入字段，局部更新时省略未编辑字段。服务器和工作负载的输入拒绝显式 `null`。无正文的操作直接发送空请求。成品上传使用 `FormData`，由浏览器生成包含 boundary 的 `Content-Type`。
- 单项或操作成功读取 `{data: T}`，列表读取 `{data: T[], meta: {total: number}}`。仅任务列表需要分页控件。空列表为 `[]`。删除本地服务器、成品或工作负载记录返回 `200 {"data":{"deleted":true}}`。Docker 卷删除与异步卸载各自采用下文的回执。
- 业务失败读取 HTTP 状态码和 `{error:{code,message,details?}}`。逻辑分支使用 `code`、可选 `details.field` 和 `details.reason`，保留未知错误兜底。解码前检查响应类型，为路由层的 `405`（见 `Allow`）、`3xx` 及代理的非 JSON 正文保留兜底；网络错误单独处理。请求断开或取消后先查询状态，再决定是否由用户重试变更操作。
- 时间戳使用带偏移量的 RFC 3339，通常为 `+08:00`，卷时间可能含小数秒。按时间点解析并保留原值。使用 URL 查询参数编码工具传参，特别是时间戳里的 `+`。URL 路径中的资源 ID 按不透明字符串编码。
- 主密钥、`ssh_secret`、`ssh_passphrase` 和 `env_json` 属于敏感数据。服务器响应省略 SSH 凭据，编辑留空时省略对应 PATCH 字段。鉴权后的工作负载查询可返回环境变量。仅在相应编辑流程使用必要字段，避免把完整请求头、凭据或资源对象送入日志、遥测、错误上报或持久化查询缓存。把日志与错误文本作为纯文本渲染。

## 路由索引

所有路径前加 `/api/v1`。`{id}` 对应所在资源的 ID，`{volume_id}` 是服务器卷清单返回的 `id`，`{target_id}` 是服务器映射目标清单返回的 `id`。以下为 `M0`–`M5` 共 31 个已注册端点。

| 方法及相对路径 | 成功状态 | 输入或结果 |
| --- | --- | --- |
| `GET /health` | `200` | 健康状态，免鉴权 |
| `GET /auth/verify` | `200` | 主密钥有效性 |
| `GET /servers` | `200` | 服务器列表 |
| `POST /servers` | `201` | 创建服务器，返回 `Server` |
| `GET /servers/{id}` | `200` | 服务器详情 |
| `PATCH /servers/{id}` | `200` | 局部更新，返回 `Server` |
| `DELETE /servers/{id}` | `200` | 删除无关联工作负载的服务器记录 |
| `POST /servers/{id}/probe` | `200` | 无正文，同步探测并返回 `Server` |
| `POST /servers/{id}/trust-host-key` | `200` | `{"confirm_change":true}`，返回更新后的 `Server` |
| `GET /servers/{id}/metrics/latest` | `200` | 最近 `MetricSample` 或 `null` |
| `GET /servers/{id}/metrics` | `200` | `from`、`to`、`step` 均可省略，返回样本列表 |
| `GET /servers/{id}/docker-volumes` | `200` | 读取本地卷清单 |
| `POST /servers/{id}/docker-volumes/refresh` | `200` | 空请求，现场盘点后返回卷清单 |
| `DELETE /servers/{id}/docker-volumes/{volume_id}` | `200` | 空请求，返回带结果的卷记录 |
| `GET /servers/{id}/mapping-targets` | `200` | 空请求，读取本地映射目标清单 |
| `DELETE /servers/{id}/mapping-targets/{target_id}` | `200` | 必填 `{"confirm_target_path":"..."}`，删除远端内容并保留本地历史，返回更新后的目标记录 |
| `DELETE /servers/{id}/mapping-targets/{target_id}/record` | `200` | 空请求，仅删除无有效引用的本地映射目标历史记录 |
| `GET /artifacts` | `200` | 成品元数据列表 |
| `POST /artifacts` | `201` | `multipart/form-data`，返回成品元数据 |
| `GET /artifacts/{id}` | `200` | 成品元数据详情 |
| `DELETE /artifacts/{id}` | `200` | 删除未被引用的成品 |
| `GET /workloads` | `200` | 可按 `server_id`、`type` 过滤 |
| `POST /workloads` | `201` | 创建工作负载配置，返回 `Workload` |
| `GET /workloads/{id}` | `200` | 工作负载详情 |
| `PATCH /workloads/{id}` | `200` | 局部更新期望配置，返回 `Workload` |
| `DELETE /workloads/{id}` | `200` | 删本地草稿或显式 `force_local=true` |
| `POST /workloads/{id}/actions/{action}` | `202` | 提交动作，返回 `Task` |
| `POST /workloads/{id}/sync` | `200` | 主动同步一项，返回 `Workload` |
| `GET /workloads/{id}/logs` | `200` | `lines` 可选，返回 `{workload_id,content,lines}` |
| `GET /tasks` | `200` | `server_id`、`workload_id`、`status`、`limit`、`offset` 可选 |
| `GET /tasks/{id}` | `200` | 任务详情、输出、时间与失败信息 |

## 服务器、监控和成品

- **创建服务器**必填 `name`、`host`、`username`、`auth_type`、`ssh_secret`。`auth_type` 为 `password` 或 `private_key`，后者的 `ssh_secret` 放私钥文本，`ssh_passphrase` 可选。可选参数还有 `port`（`22`）、`use_sudo`（`false`）、`managed_root`（`/opt/stackpier`）、`monitor_enabled`（`true`）、`monitor_interval_sec`（沿用后端默认值 `30`，最小 `5`）。服务器 `PATCH` 支持这些同名输入字段。
- **服务器状态**读 `status: unknown | online | offline`、`last_error`、`last_seen_at`（可为 `null`）。探测可取得 `os_info`、`arch`、`cpu_cores`、`memory_total_bytes`、`capabilities: {sudo,systemd,docker_compose}`。能力值为 `false` 时仍可能探测成功。探测为同步请求，后端硬上限 `10s`。首次 SSH 保存 `host_key_fingerprint`，后续不匹配走 `SSH_HOSTKEY_MISMATCH`，见错误处置。变更 `host` 或 `port` 获准时旧指纹会清空，状态变为 `unknown`。有已部署、已触及远端的负载或活跃任务时，`host`、`port`、`managed_root` 受保护。修改 `managed_root` 后重新读取映射清单，未触及远端的草稿引用会迁到新根，旧路径保留为历史。删除服务器会清理本地卷与映射历史，远端内容保留。
- **监控**默认每 `30s` 采样，默认保留 `7` 天，连续 `3` 次采集失败标为 `offline`。区分 `latest.data=null`、历史列表为空和旧样本。历史默认结束于当前时间，开始于结束时间前 `1h`，支持 RFC 3339 `from`、`to` 和整秒正步长 `step`（如 `60s`、`5m`）。按 `collected_at` 绘图，降采样时将其标为桶起点；磁盘挂载点来自桶内最新样本。`meta.total` 为此次返回的点数。
- **监控字段** `MetricSample.id` 为整数，`server_id` 为字符串。采样值含 `cpu_percent`、`load_1`/`load_5`/`load_15`、`mem_used_bytes`/`mem_total_bytes`、`disk_used_bytes`/`disk_total_bytes`、`net_rx_bytes_per_sec`/`net_tx_bytes_per_sec`、`uptime_sec`。`disks` 是对象数组，每项含 `device`、`mount_point`、`fs_type`、`used_bytes`、`total_bytes`、`avail_bytes`、`used_percent`。单位按字段名处理，负载均值为数值而非百分比。
- **成品上传**提交 `file`、`name`、`version` 各一次，默认文件上限 `256 MiB`，以服务端配置和 `413` 响应为准。返回 `id`、`name`、`version`、`filename`、`sha256`、`size_bytes`、`storage_path`、`created_at`。部署时引用 `id`。`storage_path` 是后端存储路径，仅作元数据。被期望配置或活跃任务引用的成品受删除保护。成品接口提供元数据查询与上传，前端功能范围按路由表实现。

## 工作负载表单与生命周期

### 输入

- 创建字段为 `server_id`、`slug`、`name`、`type`、`spec_json`，另可选 `description`、`env_json`、`data_mappings`、`desired_state`。`slug` 同服务器唯一，匹配 `^[a-z0-9][a-z0-9-]{0,47}$`。`server_id`、`slug`、`type` 创建后固定。
- `PATCH` 至少发送一个已编辑字段，可选 `name`、`description`、`spec_json`、`env_json`、`data_mappings`、`desired_state`。空请求体对象 `{}` 会触发 `empty_patch`。三个对象字段均整体替换，`{"env_json":{}}` 清空环境变量，`{"data_mappings":{}}` 清空映射。
- 请求使用 `spec_json`、`env_json`，响应也提供同值的 `spec`、`env`。保留环境变量键原名（`^[A-Za-z_][A-Za-z0-9_]*$`），值禁止 NUL、CR、LF。
- `data_mappings` 仅此字段名，结构为 `{"file":["<src>:<dst>"],"directory":["<src>:<dst>"]}`。`src` 是后端主机路径，相对源从后端可执行文件所在目录解析。`dst` 相对 `<workload_dir>`，两端均禁止 `.` / `..` 路径段。配置目录映射时，表单须提示“下次部署将删除此目标目录中本地没有的内容”。

| `type` | `spec_json` |
| --- | --- |
| `binary` | 必填 `artifact_id`。可选 `args: string[]`、`working_dir`、`run_user`、`restart_policy`（默认 `on-failure`）、`config_files: {path,content,mode?}[]`（相对受管目录路径，`mode` 为八进制字符串，默认 `0644`） |
| `systemd_service` | 必填 `exec_start`。可选 `working_dir`、`run_user`、`restart_policy`（默认 `on-failure`）、`extra_unit_options: Record<string,string>`（使用后端白名单，如 `After`、`RestartSec`、`LimitNOFILE`，完整列表见 `internal/workload/validate.go`） |
| `docker_compose` | 必填 `compose_yaml`（YAML 字符串），可选 `pull_before_up`（默认 `false`）。服务须使用成品镜像。远端会校验候选配置、文件引用和 Engine，保留后端字段错误与任务错误 |
| `systemd_timer` | 必填 `schedule`，并至少提供 `exec_start` 或 `script_content`，同时提供时 `exec_start` 优先。可选 `schedule_type: on_calendar \| cron`（默认 `on_calendar`）、`persistent`（默认 `true`）、`working_dir`、`run_user` |

示例创建请求。将 `SERVER_ID` 替换成后端返回的服务器 ID。

```json
{
  "server_id": "SERVER_ID",
  "slug": "sample-timer",
  "name": "Sample timer",
  "type": "systemd_timer",
  "spec_json": {
    "exec_start": "/bin/true",
    "schedule_type": "cron",
    "schedule": "0 3 * * *"
  },
  "env_json": {},
  "desired_state": "disabled"
}
```

### 状态与动作

- 把 `desired_state`（部署期望）、`observed_state`（远端观测）和 `Task.status`（操作状态）建成独立字段。常驻类型的期望值为 `running | stopped`，默认 `running`。Timer 为 `enabled | disabled`，默认 `enabled`。观测值为 `unknown | deploying | running | stopped | failed | enabled | disabled | removing | server_offline`。所属服务器离线时使用 `server_offline`，同步时间 `last_synced_at` 可为空或指向最后一次成功观测。
- 新建 `config_revision=1`、`deployed_revision=0`。以 `has_pending_changes` 表示修订差异。新建草稿或编辑未部署且从未进入远端变更阶段的草稿时，后端在保存前核验目标服务器上 `slug` 对应的工作目录。空目录、非空目录、文件和链接都算占用。占用或无法核验时，保留表单输入并显示接口错误，修订号仅在保存成功后更新。显示名称可重复。已部署或已触及远端的半成品可编辑自身配置。部署使用受理时的配置，执行时重读映射源文件，成功后回读 `deployed_revision`。有映射时，即使修订相同也应保留重新部署入口和目录镜像提示。
- 四类共用 `deploy`、`start`、`stop`、`remove`。`restart` 用于常驻类型，`trigger` 仅用于 `systemd_timer`。Timer 的 `start`/`stop` 开关计划，`trigger` 手动执行一次服务。首次成功部署前仅 `deploy`、`remove` 可受理。五段 Cron 使用 ASCII 空格分隔，Tab 会在保存时拒绝，`OnCalendar` 由目标机在部署阶段校验。
- 动作请求通常无正文。`remove` 兼容 `{"purge_volumes":false}`，常规卸载省略正文即可。`purge_volumes:true` 会被拒绝。卸载 Compose 始终保卷，若目录或 Timer 单元清理无法确认，任务可能失败并保留工作负载记录。
- `DELETE /workloads/{id}` 用于未触及远端且无活跃任务的草稿。遇到 `WORKLOAD_REMOTE_ACTIVE` 后改用卸载流程。`deployed_revision=0` 也可能已触及远端。仅当用户明确要清理本地记录时提供 `force_local=true`，该操作不处理远端资源且仍受活跃任务限制。
- 后端默认每 `60s` 同步远端状态。手动 `sync` 遇到该负载有活跃任务时直接返回当前记录；界面以 `last_synced_at` 显示最近成功观测时间。工作负载运行日志使用 `logs?lines=`，范围 `1`–`2000`，默认 `200`。任务执行输出从 `Task.output` 读取，另行处理。

## 任务轮询

1. `POST .../actions/{action}` 收到 `202` 后保存 `data.task_id`（同 `data.id`），将操作显示为已受理。使用 `GET /tasks/{id}` 轮询，按 `pending | running | succeeded | failed` 更新状态。
2. 轮询到终态后停止，使用 `error_code`、`error_message`、`output` 给出结果，然后重新读取工作负载。卸载成功后详情返回 `404` 是预期结果，任务记录仍可按任务 ID 读取。`workload_id` 可能变为 `null`，目标名称和 slug 可从 `payload_json` 获取，`payload` 是兼容名。
3. `started_at`、`finished_at` 可为 `null`。任务输出为有上限的文本，默认保留尾部 `512 KiB`，Compose 过程输出也通过这里获取。列表和详情中的 `mapping_results` 可省略，有值时按 `target_path` 展示各项 `result`（`confirmed`、`unknown`、`not_started`），成功任务也可返回。失败时按可选的 `sync_failure_stage` 展示 `prepare`、`sync` 或 `deploy_workload` 阶段。
4. 同一工作负载仅一个活跃任务。收到 `409 WORKLOAD_BUSY` 读 `details.active_task_id` 并跟踪已有任务。服务重启可能使旧任务以 `TASK_INTERRUPTED` 失败，读取实际资源状态后再决定下一步。
5. `GET /tasks` 的 `limit` 默认 `50`、范围 `1`–`200`，`offset` 默认 `0`、最小 `0`。用 `meta.total` 做分页，终态详情以 `GET /tasks/{id}` 为准。

## Docker 卷交互

- 服务器卷清单覆盖 StackPier 已部署容器实际使用过的 Docker 卷，包含当前和历史挂载。同一绑定里的共享卷返回一条记录。记录提供 `id`、`server_id`、`endpoint`、`engine_id`、`name`，其中 `endpoint`、`engine_id` 为只读绑定信息。`mounts[]` 包含 `workload_id`、`workload_slug`、`workload_name`、`project_name`、`container_id`、`name`、`destination`、`read_only`、`first_seen_at`、`last_seen_at`、`current`。外部使用者只影响占用判断，external 卷有挂载证据时也可出现在清单里。
- `GET` 只读本地清单。刷新 `POST .../refresh` 会访问已绑定 Engine 并返回新清单，离线或无法完整盘点时仍可读历史。状态为 `in_use | unused | absent | unknown`，用 `state_at` 和可选 `last_checked_state`、`last_checked_at` 展示当前状态与最近成功检查。`unknown` 单独显示为待核实。
- 将 `state=unused && managed && !external` 作为单卷删除入口的前端条件。显示确认时带上服务器和实际卷名，调用时仅传路径上的服务器 ID 与卷记录 ID。卷查询、刷新和删除接口均用空正文及空查询参数。后端会在同一 Engine 进行最终占用复查，停止的容器和只读挂载仍可能阻止删除。客户端保留服务端拒绝结果和刷新入口。
- 删除返回 `200` 和更新后的卷记录，原清单行及历史继续保留。`state=absent,last_delete_result=deleted` 表示本次已删除，`state=absent,last_delete_result=absent` 表示现场确认已不存在。其他结果可能为 `in_use`、`unknown`、`failed`，删除时间 `last_delete_at` 仅有记录时返回。删除失败或网络结果不明时先读清单，再由用户决定是否重试。卸载动作与单卷删除分别确认和展示结果。

## 映射目标交互

- 服务器“存储”页面并列展示「工作负载映射目标」与「Docker 卷」。`GET /servers/{id}/mapping-targets` 只读本地清单，返回按 `(server_id, target_path)` 归集的记录：`id`、`server_id`、`target_path`、`kind`（`file | directory`）、`reference_state`（`referenced | unreferenced | detached`）、`sync_state`（`configured_only | synced | unknown`）、`first_seen_at`、可选 `last_synced_at` / `last_delete_result` / `last_delete_at` 与 `references[]`。页面须将引用状态与同步结果分开呈现，卸载或 `force_local=true` 删库后历史仍可查（后者显示解除关联）。变更服务器 `host`/`port` 或目标 `kind` 时，后端会将原 `synced` 目标降级为 `unknown` 并撤销远端删除授权，直至再次确认同步。
- 界面须严格区分「删除远端内容」与「删除历史记录」两个独立入口：
  - **删除远端内容**要求目标为 `synced`、无有效引用且上次结果不为 `deleted` / `absent`。确认时展示并要求复述完整 `target_path`；目录须提示将递归删除当前全部内容（含同步后新增文件）。以 `application/json` 提交 `confirm_target_path`。收到 `200` 时保留清单行，按 `last_delete_result` 显示本次已删除（`deleted`）或现场已缺失（`absent`）。收到错误或连接中断后重新读取清单，查看已记录的删除时间和结果；本地准入拒绝会保留旧回执，不自动重试。
  - **删除历史记录**使用空正文和空查询参数，成功返回 `{"data":{"deleted":true}}`。有有效引用或同服务器有在途 `deploy` / `remove` 时两种删除均受阻。仅删历史可在服务器离线时执行。

## 结构化错误处置

| HTTP 与 `code` | 前端处理 |
| --- | --- |
| `400 VALIDATION_ERROR` | 按 `details.field` 和 `details.reason` 定位表单项，例如将 `spec.schedule` 映射到 `spec_json.schedule`、`env.<键>` 映射到 `env_json.<键>`。保留通用错误入口。收到任务终态的同名错误时，保留任务输出并返回配置修正流程 |
| `401 UNAUTHORIZED` | 提示校验或重新输入主密钥，暂停需鉴权的轮询 |
| `404 NOT_FOUND` | 重新读列表或返回上一级。卷/映射目标记录找不到与远端对象已不存在（`absent`）是不同结果 |
| `409 SSH_HOSTKEY_MISMATCH` | 展示 `details.expected_fingerprint`、`details.observed_fingerprint`。经核验后由用户显式选择重信，再发送 `confirm_change:true` |
| `409 WORKLOAD_BUSY` | 读取 `details.active_task_id` 并跟踪已有任务 |
| `409 WORKLOAD_REMOTE_ACTIVE` | 提供正常卸载流程 |
| `409 SERVER_HAS_WORKLOADS` / `ARTIFACT_IN_USE` | 说明关联保护，提供相关资源入口。成品冲突可能附 `workload_ids` |
| `409 CONFLICT` | 卷与映射目标按 `details.reason` 提示占用、离线或删除保护，如 `volume_protected`、`mapping_target_not_deletable`、`mapping_target_path_conflict`、`mapping_target_occupied`；刷新清单后再确认。保存草稿遇到 `namespace_residuals_exist` 时展示返回的 `details.paths`。首次部署受理后若目录被占用，展示失败任务的 `error_message`。不提供强制复用入口 |
| `413 PAYLOAD_TOO_LARGE` | 提示用户缩小请求，使用 `details.max_bytes`（若有） |
| `422 REMOTE_PERMISSION_DENIED` / `DOCKER_UNAVAILABLE` | 提示核对服务器能力、远端权限和 Docker 状态，保留结构化原因 |
| `502 SSH_AUTH_FAILED` / `SSH_CONNECT_FAILED`、`504 SSH_TIMEOUT` | 保留表单并提示核对连接或认证，刷新实际状态 |
| `500 INTERNAL_ERROR` | 显示失败与可用诊断，刷新实际状态，再由用户发起新操作 |

## 联调验收清单

- 使用隔离后端实例、数据库、成品目录与测试凭据。后端从可执行文件同目录读取 `config.json`，联调时可绑定回环接口。真实远端动作使用明确授权的 Linux 测试主机及专用资源。真实后端不可用时，以 API 封包构建前端测试夹具，并标明实机联调待验。
- 验收内嵌控制台时，由用户按[维护者发布说明](../README.md#维护者本地发布)发布测试版并在测试机安装对应的 `vX.Y.Z-pre`。从该实例的同源入口验证首次密钥提示、退出后重新提示及发布版无演示入口。在本地开发模式另验弹窗中的只读演示。
- 从同一站点验证公开健康检查、鉴权成功和失败、空列表与 `latest.data=null`、任务分页和服务器离线状态。
- 验证服务器创建、同步探测、指纹冲突及显式重信。验证成品上传的 multipart、`413` 和引用保护。
- 验证四类表单和动作矩阵、配置与部署修订差异、受理与终态分离、活跃任务冲突、卸载成功后的详情与任务历史。用异步校验失败覆盖从终态回表单的流程。
- 验证卷清单读取、刷新、保卷卸载、删除前确认、占用或未知时的拒绝提示，以及两种 `absent` 回执。覆盖删除请求后连接中断时的查证流程。
- 验证 `data_mappings` 表单编辑（`{"data_mappings":{}}` 清空与拒绝 `null`）、目录镜像覆盖警告、任务 `sync_failure_stage` 与逐目标 `mapping_results` 展示、保目标差集卸载、同 `slug` 残留 `namespace_residuals_exist` 提示、映射目标清单中「删除远端内容（需精确复述 `confirm_target_path`）」与「删除历史记录（`/record`）」入口分离及 `deleted`/`absent` 后禁止重复删远端。
