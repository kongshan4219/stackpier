# StackPier 前端 Agent 对接交接

## 适用范围与来源

- 本说明供 `web/` 的 API 客户端、状态管理、表单和前后端联调共用。前端命令见 [Web README](../web/README.md)。后端已实现 `M0`–`M5`，包括部署时同步映射、保目标差集卸载和服务器级映射目标管理。全量自动化、Linux 竞态和隔离实机验收结果见 [M5 Linux 验收记录](../docs/acceptance/m5-linux-verification.md)。
- 按目标后端版本核对 [HTTP 协议](../docs/spec/api-protocol-spec.md)、[配置与状态](../docs/spec/data-model-spec.md)、[负载字段与远端限制](../docs/spec/remote-runtime-spec.md)、[验收场景](../docs/acceptance/acceptance-spec.md)及 [API 实现](../internal/api/)。遇到未提供的能力，将其列为待确认项，避免用模拟成功代替后端结果。

## HTTP 客户端

- 打包部署和联调使用一个 StackPier 站点地址。浏览器从 `/` 加载控制台，用相对路径 `/api/v1/*` 访问同一站点。后端无内置 CORS 中间件。使用反向代理时转发整个站点。Vite 热更新时的开发代理见 [Web 本地开发](../web/README.md#本地开发)。
- 首次访问弹窗提示输入访问密钥，验证成功后加载业务数据。退出时清除浏览器保存的凭据并回到密钥提示。只读演示仅在开发模式由用户从弹窗选择，鉴权失败时停留在密钥提示。
- `GET /api/v1/health` 免鉴权，返回 `200 {"data":{"status":"ok"}}`。其余请求带 `Authorization: Bearer <master_key>`，`GET /api/v1/auth/verify` 返回 `200 {"data":{"valid":true}}`。收到 `401 UNAUTHORIZED` 时进入客户端凭据校验或重新输入流程。后端鉴权使用主密钥，前端不调用登录、注册或刷新令牌接口。
- 普通带正文请求使用 `application/json`，单个 JSON 对象上限 `1 MiB`。发送允许的输入字段，局部更新时省略未编辑字段。服务器和工作负载的输入拒绝显式 `null`。无正文的操作直接发送空请求。成品上传使用 `FormData`，由浏览器生成包含 boundary 的 `Content-Type`。
- 单项或操作成功读取 `{data: T}`，列表读取 `{data: T[], meta: {total: number}}`。仅任务列表需要分页控件。空列表为 `[]`。删除本地服务器、成品或工作负载记录返回 `200 {"data":{"deleted":true}}`。Docker 卷删除与异步卸载各自采用下文的回执。
- 业务失败读取 HTTP 状态码和 `{error:{code,message,details?}}`。逻辑分支使用 `code`、可选 `details.field` 和 `details.reason`，保留未知错误兜底。解码前检查响应类型，为路由层的 `405`（见 `Allow`）、`3xx` 及代理的非 JSON 正文保留兜底；网络错误单独处理。请求断开或取消后先查询状态，再决定是否由用户重试变更操作。
- 时间戳使用带偏移量的 RFC 3339，通常为 `+08:00`，卷时间可能含小数秒。按时间点解析并保留原值。使用 URL 查询参数编码工具传参，特别是时间戳里的 `+`。URL 路径中的资源 ID 按不透明字符串编码。
- 主密钥、`ssh_secret`、`ssh_passphrase` 和 `env_json` 属于敏感数据。鉴权通过后，后端可能在列表和详情里回传这些资源字段。仅在相应编辑流程使用必要字段，避免把完整请求头、凭据或资源对象送入日志、遥测、错误上报或持久化查询缓存。把日志与错误文本作为纯文本渲染。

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
