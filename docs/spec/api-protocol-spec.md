# StackPier HTTP API 协议与错误码规范

> 当前产品以 M6 目录模板、M7 备份恢复及后续有效合同为准。早期 M3/M5 单文件成品、数据映射、服务器卷清单/删卷及相关 API/验收编号仅供历史追溯，不能作为当前实现要求；生产入口已退役。目标机连接仅支持 root SSH（UID 0），历史 sudo 正向场景不再适用。Compose 两种卸载均保留 Docker 卷及外部挂载来源。


> 定义 StackPier 后端对外 HTTP JSON API 的版本前缀、Bearer Token 鉴权、响应封包、标准错误码与各资源端点 DTO 合同。

本文属于规范层（`docs/spec/`），只定义外部接口契约。产品范围与需求见[产品设计](../product/product-design.md)；内部模块与执行机制见[系统架构设计](../architecture/architecture-design.md)；底层配置与表字段见[数据模型规范](data-model-spec.md)；术语见[术语表](../glossary.md)。

## 目录

- [1. 协议基础](#1-协议基础)
- [2. 鉴权合同](#2-鉴权合同)
- [3. 响应封包与错误码表](#3-响应封包与错误码表)
- [4. 端点与 DTO 合同](#4-端点与-dto-合同)
  - [4.7 M6 接口协议](#47-m6-接口协议)
  - [4.8 系统更新](#48-系统更新)
  - [4.9 M7 备份管理接口](#49-m7-备份管理接口)
  - [4.10 M8 证书管理接口](#410-m8-证书管理接口)
  - [4.11 系统设置接口](#411-系统设置接口)
  - [4.12 M9 服务器证书同步](#412-m9-服务器证书同步)
  - [4.13 M10 Cloudflare DNS 管理接口](#413-m10-cloudflare-dns-管理接口)
- [5. 待评审事项](#5-待评审事项)

---

## 1. 协议基础

- **基础路径**：所有端点统一挂载在 `/api/v1` 前缀下。
- API 响应统一设置 `Cache-Control: no-store`，鉴权失败的 401 响应附带 `WWW-Authenticate: Bearer`。控制台禁止页面嵌套。
- HTTP 请求头限时 10 秒，连接空闲和请求读取限时均为 2 分钟。大文件上传每累计读取至少 1 MiB 后，读取期限延长至当前时间后 2 分钟。
- **编码与内容类型**：带正文的业务请求使用 UTF-8 `application/json`，成品上传使用 `multipart/form-data`。业务响应使用 JSON 封包。鉴权通过后，路由层可直接返回带 `Allow` 的 `405` 或路径规范化产生的 `3xx`，正文可能为非 JSON。
- **时间格式**：所有时间戳字段统一采用上海时区（`Asia/Shanghai`）的 RFC 3339 字符串（例如 `2026-11-30T13:30:00+08:00`）。
- **字段命名**：平台定义的 JSON 字段和枚举值使用英文 `snake_case`，错误码使用 `UPPER_SNAKE_CASE`。环境变量键保留原名，systemd 指令和策略沿用原生拼写，如 `RestartSec`、`on-failure`。
- **JSON 严格解码**：普通 JSON 请求体上限为 1 MiB，备份导入预览和创建的元数据上限为 64 MiB。超限返回 `413 PAYLOAD_TOO_LARGE`，`details.max_bytes` 表示该请求实际适用的字节上限。格式错误或含未知输入字段返回 `400 VALIDATION_ERROR`。

---

## 2. 鉴权合同

- **无用户管理（已确认）**：后端不提供用户注册、登录或会话签发接口，直接使用主密钥（`master_key`）作为 API Token。
- **传递方式**：客户端必须在 HTTP 请求头携带 `Authorization: Bearer <master_key>`。
- **比对与免鉴权范围**：
  - 服务端必须使用常量时间比较校验 Token；
  - 仅 `GET /api/v1/health` 免鉴权；其余所有 `/api/v1/*` 端点均强制校验 Token；
  - 缺少、格式错误或值不匹配的请求返回 `401 Unauthorized`（`UNAUTHORIZED`），且日志与响应中不得包含客户端提交的 Token 原文。
- 控制台仅向当前标签页的 `sessionStorage` 保存已验证的主密钥，刷新时重新验证，退出或鉴权失效时清除。升级后删除旧版 `localStorage` 中的 `stackpier-master-key`，不自动迁移。
- **Token 核验端点**：提供 `GET /api/v1/auth/verify`，用于客户端快速检查主密钥是否有效。

---

## 3. 响应封包与错误码表

### 3.1 成功响应封包

- **单对象 / 操作成功**：
```json
{
  "data": {}
}
```
- **列表响应**：
```json
{
  "data": [],
  "meta": {
    "total": 0
  }
}
```
  - 除 [M7 新列表](#49-m7-备份管理接口) 和 [M8 新列表](#410-m8-证书管理接口) 外，仅 `tasks` 列表使用 `limit`/`offset` 分页，`meta.total` 为符合过滤条件的任务总数。其余列表一次返回全部查询结果，`meta.total` 等于 `data` 的元素数。
- **删除成功响应**：除 §4.10 明确异步受理的清理操作外，删除本地资源记录（含映射目标历史记录 `DELETE .../mapping-targets/{target_id}/record`）返回 HTTP `200 OK`，正文为 `{"data": {"deleted": true}}`。手动删除远端 Docker 卷或远端映射目标只删除远端对象，本地历史保留，响应为更新后的记录（§4.2.1、§4.2.2）。
- **异步任务受理**：工作负载 `actions/{action}` 端点返回 HTTP `202 Accepted`，`data` 为新创建的 `Task` 对象。

### 3.2 错误响应封包

```json
{
  "error": {
    "code": "UPPER_SNAKE_CODE",
    "message": "human-readable error summary",
    "details": {}
  }
}
```

- `details` 为可选对象，无附加结构化信息时省略；
- 未预期的内部错误统一返回 `500 INTERNAL_ERROR`，不得将底层未知错误原文或任何敏感凭据泄露给客户端。

### 3.3 标准错误码表

| HTTP 状态 | 错误码 | 含义 | 典型 `details` 字段 |
| --- | --- | --- | --- |
| `400` | `VALIDATION_ERROR` | 请求体格式非法、字段缺失或参数越界（含非法 `managed_root` / `slug` / 定时规则 / `data_mappings` 路径与重叠 / `confirm_target_path` 不匹配） | `field`, `reason` |
| `401` | `UNAUTHORIZED` | 缺少或无效的 Bearer Token | — |
| `404` | `NOT_FOUND` | 请求的服务器、成品、工作负载、任务、M8 资源或该服务器下的卷/映射目标记录不存在 | `resource`, `id` |
| `409` | `CONFLICT` | M8 资源冲突（见 §4.10）、资源唯一约束冲突、试图更改已绑定的部署目的地、在途探测及指纹确认时服务器端点已改变、手动删除的历史卷仍被引用或受角色保护，或映射目标冲突/不可删/同 `slug` 存在残留 | `field`、`server_id`、`reason` 或 `paths` |
| `409` | `SERVER_HAS_WORKLOADS` | 删除服务器时其下仍存在工作负载记录 | `server_id`, `workload_count` |
| `409` | `ARTIFACT_IN_USE` | 删除成品时仍有工作负载期望配置或活跃异步任务引用该成品 | `artifact_id`, `workload_ids` |
| `409` | `WORKLOAD_BUSY` | 目标工作负载已有进行中的 `pending`/`running` 异步任务 | `workload_id`, `active_task_id` |
| `409` | `WORKLOAD_REMOTE_ACTIVE` | 直接 `DELETE` 已部署或已触及远端的工作负载且未指定 `?force_local=true` | `workload_id`, `deployed_revision` |
| `409` | `SSH_HOSTKEY_MISMATCH` | 目标服务器 SSH 公钥指纹与已存指纹不一致 | `expected_fingerprint`, `observed_fingerprint` |
| `413` | `PAYLOAD_TOO_LARGE` | 上传成品或请求体超过配置上限 | `max_bytes` |
| `422` | `REMOTE_PERMISSION_DENIED` | 目标机缺少 root、systemd 或其他所需权限；非 root SSH 返回 `details.reason=root_required` | `required` |
| `422` | `BACKUP_INCOMPATIBLE` | M7 备份来源或目标不兼容，见 [§4.9](#49-m7-备份管理接口) | `reason` |
| `503` | `BACKUP_UNAVAILABLE` | M7 业务库不可用或容量不足，见 [§4.9](#49-m7-备份管理接口) | `reason` |
| `422` | `CERTIFICATE_INVALID` | 证书材料、信任或版本校验失败，见 [§4.10](#410-m8-证书管理接口) | `reason` |
| `503` | `CERTIFICATE_UNAVAILABLE` | 本地存储、密钥或发布能力不可用 | `reason` |
| `502` | `CERTIFICATE_PROVIDER_FAILED` | ACME 或 Cloudflare 同步查询失败 | `provider`、`reason` |
| `429` | `RATE_LIMITED` | 上游服务（如 Cloudflare API）限流 | `provider`、`retry_after` |
| `502` | `CLOUDFLARE_API_FAILED` | Cloudflare DNS 管理上游请求被拒绝或不可用 | `provider`、`reason` |
| `422` | `DOCKER_UNAVAILABLE` | Compose v2 或目标 Engine 不可用，或无法确认当前 Engine 与部署时的绑定一致 | `reason` |
| `502` | `SSH_AUTH_FAILED` | SSH 用户名、密码、私钥或口令认证失败 | — |
| `502` | `SSH_CONNECT_FAILED` | 无法建立到目标服务器的 TCP/SSH 连接 | — |
| `502` | `UPDATE_CHECK_FAILED` | 无法取得有效的 GitHub 最新正式版信息 | — |
| `503` | `UPDATE_UNAVAILABLE` | 本机未启用更新服务、无法读取版本或无法确认受理 | — |
| `504` | `SSH_TIMEOUT` | 同步 SSH 操作（如 `probe`）超过硬超时 | `timeout_sec` |
| `500` | `INTERNAL_ERROR` | 未分类服务端内部错误 | — |

---

## 4. 端点与 DTO 合同

### 4.1 健康与鉴权（里程碑 `M0`）

| 方法与路径 | 鉴权 | 状态码 | 响应 `data` 概要 |
| --- | --- | --- | --- |
| `GET /api/v1/health` | 无 | `200` | `{"status": "ok"}` |
| `GET /api/v1/auth/verify` | 必需 | `200` | `{"valid": true}` |

### 4.2 服务器与探测（里程碑 `M1`）

| 方法与路径 | 说明 | 成功状态码 |
| --- | --- | --- |
| `GET /api/v1/servers` | 列出所有服务器 | `200` |
| `POST /api/v1/servers` | 创建服务器记录 | `201` |
| `GET /api/v1/servers/{id}` | 获取单台服务器详情 | `200` |
| `PATCH /api/v1/servers/{id}` | 局部更新服务器配置 | `200` |
| `DELETE /api/v1/servers/{id}` | 删除服务器（存在工作负载时返回 `409 SERVER_HAS_WORKLOADS`；成功返回 `{"data": {"deleted": true}}`） | `200` |
| `POST /api/v1/servers/{id}/probe` | 同步 SSH 连通与主机信息/能力探测（10 秒硬超时） | `200` |
| `POST /api/v1/servers/{id}/trust-host-key` | 传入 `{"confirm_change": true}` 显式确认预期变更后，重新建连抓取远端公钥指纹并覆盖保存（非 `true` 返回 `400 VALIDATION_ERROR`） | `200` |

**服务器请求/响应约定**：
- 创建请求体：`name`、`host`、`port`（默认 `22`）、`username`（固定 `root`）、`auth_type`（`password` | `private_key`）、`ssh_secret`、`ssh_passphrase`（可选）、`managed_root`（默认 `/opt/stackpier`）、`monitor_enabled`（默认 `true`）、`monitor_interval_sec`（默认沿用配置 `30`）。
- `PATCH` 保留省略字段。有已部署或已触及远端的工作负载，或有 `pending` / `running` 任务时，更改 `host`、`port` 或 `managed_root` 返回 `409 CONFLICT`。获准变更 `host` 或 `port` 后，服务器指纹清空，状态重置为 `unknown`，下次连接重新学习指纹。
- 仅有未触及远端的草稿且无活跃任务时，可修改 `managed_root`。草稿的有效映射引用随新根重新解析，旧绝对路径保留为历史。无工作负载且无活跃任务时，独立卷或映射历史不阻止修改根目录或删除服务器。删除服务器会级联清理本地历史，远端卷及映射内容保留。 有[证书同步关系](#412-m9-服务器证书同步)时另受身份和删除保护，覆盖修改 `managed_root`、SSH 地址、端口、登录用户、提权方式及重新信任主机密钥。
- **凭据只写**：创建、列表、详情、更新、探测及信任主机密钥等所有服务器响应均省略 `ssh_secret`、`ssh_passphrase`，保留认证类型、指纹、元数据和 `capabilities`。客户端不得依赖凭据回填。编辑时留空应在 PATCH 中省略对应字段以保留原值。

#### 4.2.1 独立 Docker 卷（里程碑 `M4`）

已撤销服务器下的 `docker-volumes` 列表、刷新和单卷删除路由。Compose 部署和卸载仍核验挂载，卸载保留卷。

#### 4.2.2 独立映射目标（里程碑 `M5`）

三个端点均须管理员 Bearer Token；鉴权不通过返回 `401 UNAUTHORIZED`。端点严格区分「远端内容删除」与「删除历史记录」。

| 方法与路径 | 同步语义 | 请求体与成功响应 |
| --- | --- | --- |
| `GET /api/v1/servers/{id}/mapping-targets` | 读取本地映射目标清单，不触发远端扫描 | 空正文与空查询参数；`200`，`data` 为映射目标记录数组，`meta.total` 为记录数 |
| `DELETE /api/v1/servers/{id}/mapping-targets/{target_id}` | **远端内容删除**：经路径复述确认与现场复查后删除所选的一个远端文件或目录（保留本地历史） | 必填 JSON 正文 `{"confirm_target_path": "<canonical_abs_path>"}`（`Content-Type: application/json`）；`200`，`data` 为更新后的映射目标记录（`last_delete_result` 为 `deleted` 或 `absent`，含 `last_delete_at`） |
| `DELETE /api/v1/servers/{id}/mapping-targets/{target_id}/record` | **删除历史记录**：仅删除本地数据库中无有效引用的映射目标历史记录，不操作远端 | 空正文与空查询参数；`200`，`{"data": {"deleted": true}}` |

**映射目标 DTO** 按 `(server_id, target_path)` 归集，`target_path` 为规范化后的完整绝对路径。

| 字段 | 说明 |
| --- | --- |
| `id`, `server_id`, `target_path`, `kind` | `id` 为平台记录 ID（用于 `{target_id}`）；`kind` 为 `file` \| `directory`。 |
| `reference_state`, `sync_state` | 正交双状态：`reference_state` 为 `referenced` \| `unreferenced` \| `detached`；`sync_state` 为 `configured_only` \| `synced` \| `unknown`。 |
| `first_seen_at`, `last_synced_at` | `first_seen_at` 为首次登记时间；`last_synced_at` 为最近一次确认写入时间（尚未确认写入则省略）。 |
| `last_delete_result`, `last_delete_at` | 可选；有远端删除操作记录才返回。`last_delete_result` 为 `deleted`（本次确认删除）\| `absent`（现场确认目标已不存在）\| `conflict`（被占用或路径冲突拒绝）\| `unknown`（连接中断或回执不明）\| `failed`（执行失败）。 |
| `references` | 关联工作负载历史数组，每项含 `workload_id`、`workload_slug`、`workload_name`、`raw_mapping`、`active`（布尔）、`detached`（布尔）、`updated_at`。工作负载卸载或 `?force_local=true` 仅删本地记录后历史保留，后者标记 `detached: true`。 |

- **校验与错误语义**：
  - 远端内容删除缺少 `confirm_target_path` 或与记录 `target_path` 不完全一致返回 `400 VALIDATION_ERROR`；
  - 服务器不存在或 `target_id` 不属于该服务器返回 `404 NOT_FOUND`（区别于远端目标已不存在时的 `200` + `last_delete_result: "absent"`）；
  - 两种删除均拒绝同服务器有在途 `deploy`/`remove`（`409 CONFLICT`，`details.reason=workload_busy`）或目标仍有有效引用（`mapping_target_in_use`）。仅删历史可在服务器离线时执行。
  - 远端删除另查本地记录。`sync_state` 非 `synced`、上次删除结果为 `deleted` / `absent`，或目标超出当前 `managed_root` 下所属工作负载目录时，返回 `409 CONFLICT`，`details.reason=mapping_target_not_deletable`。与有效映射或活动受管部署产物路径重叠时，原因为 `mapping_target_path_conflict`，附 `details.paths`。服务器离线时原因为 `server_offline`。本地准入拒绝保留原删除回执。
  - 现场复查类型、路径别名、挂载点及容器/本地卷占用，复查失败保留远端目标。远端检查或执行失败返回错误封包，已记录的 `conflict`、`unknown` 或 `failed` 可重新查询清单取得。删除回执不明记为 `unknown`，不自动重试。

### 4.3 监控指标（里程碑 `M2`）

| 方法与路径 | 说明 | 成功状态码 |
| --- | --- | --- |
| `GET /api/v1/servers/{id}/metrics/latest` | 获取服务器最新一条监控样本（尚无样本时返回 `200` + `{"data": null}`） | `200` |
| `GET /api/v1/servers/{id}/metrics?from=&to=&step=` | 按 RFC 3339 时间范围一次返回历史样本，可选正整秒步长 `step`（如 `60s`、`5m`）降采样 | `200` |

`MetricSample.id` 为 JSON 整数，`server_id` 为字符串。原始样本的 `collected_at` 为采集时间；指定 `step` 时为桶起点，`disks` 取桶内最新样本，`meta.total` 为返回的桶数。

### 4.4 成品管理（里程碑 `M3`）

| 方法与路径 | 说明 | 成功状态码 |
| --- | --- | --- |
| `GET /api/v1/artifacts` | 列出所有成品元数据 | `200` |
| `POST /api/v1/artifacts` | `multipart/form-data` 上传成品（字段 `file`、`name`、`version`） | `201` |
| `GET /api/v1/artifacts/{id}` | 查询单个成品元数据 | `200` |
| `DELETE /api/v1/artifacts/{id}` | 删除成品（若被引用返回 `409 ARTIFACT_IN_USE`；成功返回 `{"data": {"deleted": true}}`） | `200` |

### 4.5 工作负载与控制动作（里程碑 `M3`–`M4`）

| 方法与路径 | 说明 | 成功状态码 |
| --- | --- | --- |
| `GET /api/v1/workloads` | 列出工作负载（支持 `?server_id=`、`?type=` 过滤） | `200` |
| `POST /api/v1/workloads` | 创建工作负载配置（初始 `deployed_revision = 0`） | `201` |
| `GET /api/v1/workloads/{id}` | 查询工作负载详情（含 `has_pending_changes` 标记并明文返回 `env_json`；所属服务器离线时 `observed_state` 返回 `server_offline`） | `200` |
| `PATCH /api/v1/workloads/{id}` | 更新期望配置并递增 `config_revision`，不自动下发 | `200` |
| `DELETE /api/v1/workloads/{id}` | 同步删除未触及远端的草稿（`deployed_revision == 0` 且未进入远端部署变更），或带 `?force_local=true` 仅删本地记录；存在活跃任务返回 `409 WORKLOAD_BUSY`（成功返回 `{"data": {"deleted": true}}`） | `200` |
| `POST /api/v1/workloads/{id}/actions/{action}` | 触发异步动作：`action` ∈ `{deploy, start, stop, restart, trigger, remove}`；`remove` 可选 `{"purge_volumes": false}` | `202` |
| `POST /api/v1/workloads/{id}/sync` | 有 `pending` / `running` 任务时直接返回当前工作负载。其余情况读取远端状态，服务器离线时返回 `server_offline`。最近成功观测时间见 `last_synced_at` | `200` |
| `GET /api/v1/workloads/{id}/logs?lines=200` | 读取目标机近期日志（默认 `200` 行，单次上限 `2000` 行） | `200` |

四类工作负载的 `POST` 创建，以及对 `deployed_revision = 0` 且 `remote_touched = 0` 的草稿执行的 `PATCH`，均须在保存前只读核验同一服务器上由 `slug` 确定的工作目录路径。显示名称不参与占用判断。路径已有目录（含空目录）、文件或符号链接时返回 `409 CONFLICT`，`error.details.reason=namespace_residuals_exist`，`error.details.paths` 含被占用的工作目录路径。无法核验时返回对应的连接、权限或检查错误。`POST` 不创建记录，`PATCH` 保留原配置、修订号及映射引用。已部署或已进入远端变更阶段的工作负载可编辑自身配置。

四类工作负载都支持 `deploy`、`start`、`stop` 和 `remove`。`restart` 仅适用于常驻类，`trigger` 仅适用于 `systemd_timer`。尚未成功部署的工作负载只能受理 `deploy` 或 `remove`。动作名和请求体合法后，若同一工作负载已有活跃任务，返回 `409 WORKLOAD_BUSY`。通过互斥检查后，对该负载不适用的动作或参数在入队前返回 `400 VALIDATION_ERROR`。`remove` 接受省略或 `false` 的 `purge_volumes`；`true` 在入队前返回 `400 VALIDATION_ERROR`。Compose 卸载始终保卷。

五段 Cron 的字段之间仅允许 ASCII 空格（U+0020）；以 Tab（U+0009）分隔等非法五段 Cron 在创建或 PATCH 时返回 `400 VALIDATION_ERROR`。需要目标机判断的原生 `OnCalendar` 在部署时校验。动作已受理后，客户端通过任务终态 `failed` 和 `error_code = VALIDATION_ERROR` 取得校验失败的结果。

`spec_json` 和 `env_json` 均为 JSON 对象。创建与更新请求也接受旧字段 `spec` 和 `env`。同一请求同时提供一对新旧字段时返回 `400 VALIDATION_ERROR`。`details.field` 可能沿用 `spec.schedule`、`env.<键>` 等路径。响应同时提供两种字段名，值相同。

四类工作负载另共用可选顶层字段 `data_mappings`（仅此单字段名，不设 `data_mappings_json` 别名），对象结构为 `{"file": ["<src>:<dst>"], "directory": ["<src>:<dst>"]}`（两键均可省略或为空数组）：
- 创建时省略表示无映射。`PATCH` 省略该字段保留原映射，提交对象则整体替换：`{"data_mappings":{}}` 清空映射，`{"data_mappings":null}` 返回 `400 VALIDATION_ERROR`。请求体仅为 `{}` 时同样返回 `400 VALIDATION_ERROR`（`details.field=body`、`details.reason=empty_patch`）。
- 修改 `data_mappings` 保存后仅更新期望配置与本地映射引用并递增 `config_revision`（使 `has_pending_changes` 反映变更），不读取映射源文件或向远端写入内容。路径语法非法、含 `.` 或 `..`、首版远端目标以 `/` 开头、同批次或同服务器跨负载路径重叠、或命中受管部署产物时返回 `400 VALIDATION_ERROR`（路径与冲突细则见[远端运行时规范 §3.5](remote-runtime-spec.md#35-工作负载数据映射同步差集卸载与远端清理里程碑-m5)）。
- `src` 位于后端主机，相对路径以其可执行文件所在目录为基准。每次 `deploy` 受理时固定映射配置，执行时重读源内容并同步，`has_pending_changes=false` 时也执行目录镜像。
- **同 `slug` 残留禁用**：创建工作负载时，同服务器该目录下的 `synced` / `unknown` 历史目标若尚无 `deleted` / `absent` 回执，返回 HTTP `409 CONFLICT`，附 `error.details.reason=namespace_residuals_exist` 和 `error.details.paths`。首次 `deploy` 在 HTTP `202` 受理后复查工作目录路径，发现占用（含空目录）时，任务以 `status=failed`、`error_code=CONFLICT` 结束，原因和路径写入 `error_message`。无法核验时任务也须失败。见[验收规范 AT-15 / AT-16](../acceptance/acceptance-spec.md#at-15--at-16-映射同步与目标清理必测对照wkl-08)。

### 4.6 异步任务（里程碑 `M3`）

| 方法与路径 | 说明 | 成功状态码 |
| --- | --- | --- |
| `GET /api/v1/tasks` | 列出异步任务（支持 `?server_id=`、`?workload_id=`、`?status=`、`?limit=`、`?offset=` 过滤分页） | `200` |
| `GET /api/v1/tasks/{id}` | 查询任务状态、时间戳、输出及错误。`remove` 成功后 `workload_id` 为 `null`，任务和目标快照保留可查 | `200` |

任务对象同时返回 `payload_json` 和兼容字段 `payload`。动作受理响应中的 `data.task_id` 与 `data.id` 相同，均可用于查询任务。服务重启中断在途任务后，查询该任务返回 HTTP `200`，正文中 `data.status` 为 `failed`，`data.error_code` 为 `TASK_INTERRUPTED`。

含映射的部署任务在列表和详情中均可包含以下字段：

| 可选字段 | 含义 |
| --- | --- |
| `sync_failure_stage` | 同步相关失败阶段 `prepare`、`sync` 或 `deploy_workload`，成功时省略。 |
| `mapping_results` | 逐目标结果数组，每项含 `target_path`、`kind`、`raw_mapping`、`result`、`updated_at`。`result` 为 `confirmed`、`unknown` 或 `not_started`。成功任务也可有结果，无结果时省略。 |

### 4.7 M6 接口协议

本节用于 M6 全新安装，Web 与后端同步切换。§4.1–4.6 记录前序里程碑接口。M6 退出 §4.4 的单文件接口和 §4.2.2 的映射目标接口，不提供模板目录或历史快照下载。

**资源路径与名称（已确认）。** 路径以 `/api/v1` 为前缀。项目模板路径参数优先使用固定的 `template_id`（UUID）。兼容旧客户端按非 UUID 名称寻址。上传以显示名选择目标，工作负载可提交 UUID，返回当前 `template_name` 供展示。历史记录保留当时名称。Compose 的 `project_name` 独立。

工作负载详情沿用 `GET /workloads/{id}`。部署等工作负载动作按任务 ID 查询 `GET /tasks/{id}`。模板扫描和历史清理按操作 ID 查询 `GET /template-operations/{id}`。彻底删除服务器按操作 ID 查询 `GET /server-deletions/{operation_id}`，服务器记录清除后仍可在有效期内取得回执。

**实施进度。** M6 接口与[结构化错误](#结构化错误与预览阻止项)已确认。第一阶段接入项目模板的上传、扫描、版本查询、开关、删除及扫描进度查询。第二阶段接入二进制服务的配置、部署、运行控制、日志与卸载。第三阶段将共用部署流程扩展到 systemd 常驻服务与定时任务。第四阶段接入 Docker Compose 的项目部署、控制、服务状态和日志。第五阶段接入历史清理、服务器彻底删除及其进度与回执。

| 入口 | 用途与可观察结果 |
| --- | --- |
| `POST /servers/{id}/delete-preview` | 从管理机记录生成[整机删除预览](#彻底删除服务器)，离线时仍可查看。 |
| `DELETE /servers/{id}` | 核对整机范围、完整服务器名称、删除凭据和原机销毁声明。受理后返回 `202` 和 `data.operation_id`。 |
| `GET /server-deletions/{operation_id}` | 查询[服务器删除进度与成功回执](#服务器删除进度与成功回执)。返回 `200` 和当前进度或成功回执，操作不存在或回执失效时返回 `404`。 |
| `GET /project-templates` | 列出 `template_id`、`template_name`、`latest_version`（未登记时为 `null`）、`has_updates`、`auto_scan`、`locked`、`directory_missing`、`deployment_relations_verified` 及适用的 `problem`。列表的 `meta.max_artifact_size_bytes` 给出上传内容上限。 |
| `POST /project-templates/upload-preview` | 只提交 `template_name`，返回上传阻止项。允许上传时提供上传凭据和覆盖确认要求。检查不登记版本，不替换目录。 |
| `POST /project-templates/upload` | 按下方[目录上传协议](#目录上传协议)接收工作目录。成功只更新待登记内容，不登记版本、不自动部署。 |
| `GET /project-templates/{template_id}/files` | 列出工作目录的业务文件及目录相对路径。 |
| `POST /project-templates/{template_id}/entries` | 新建、预览、重命名或删除单个工作目录条目。 |
| `POST /project-templates/{template_id}/entries/upload?parent=…` | 向已有目录添加单个文件或整棵目录树，禁止覆盖。 |
| `GET /project-templates/{template_id}/file?path=…`、`PUT /project-templates/{template_id}/file` | [读取和保存模板文件](#模板文件编辑)。 |
| `POST /project-templates/scan`、`POST /project-templates/{template_id}/scan` | 分别受理「扫描全部」和单个模板的「立即扫描」，返回 `202` 和 `data.operation_id`，逐项报告登记、未变化、跳过或失败原因。 |
| `PATCH /project-templates/{template_id}` | 设置自动扫描开关，直接增删扫描标记并回读结果。也可单独提交模板改名，见下文。不能解除模板锁。 |
| `POST /project-templates/{template_id}/delete-preview` | 只读核对删除范围，返回模板信息、关联工作负载和阻止删除的原因。允许删除时才返回 `delete_token`。 |
| `DELETE /project-templates/{template_id}` | 按下方[删除项目模板](#删除项目模板)核验完整名称及凭据，重新检查删除条件。只操作管理机，不触发远端卸载。 |
| `GET /project-templates/{template_id}/versions`、`GET /project-templates/{template_id}/versions/{version}` | 分别返回各版状态（完整、已清理、清理未完成、已损坏）和指定版本的清单。文件选择器读取只读路径和类型。 |
| `POST /project-templates/{template_id}/cleanup` | 清理历史版本。返回 `202` 和 `data.operation_id`。每次都重新核实清理界限和受保护版本。无可靠界限时整项暂缓。 |
| `GET /template-operations/{id}` | 按操作 ID 查询[模板操作进度](#模板操作进度)，返回 `200` 和逐项结果。刷新或重新打开页面后仍可查。 |
| `POST /workloads`、`PATCH /workloads/{id}` | 按[工作负载配置与部署](#工作负载配置与部署)提交公共字段和 `spec_json`。创建或改选模板时拒绝未登记首版或目录缺失的模板。仅首次写入目标机前的草稿可改选模板。保存不自动部署。 |
| `GET /workloads/{id}` | 查询工作负载详情。Compose 通过 [`compose_services`](#compose-服务状态与日志) 按服务列出各容器的状态。 |
| `GET /workloads/{id}/logs` | 读取近期运行日志。Compose 可用 `service` 筛选单个服务，省略时查询整个项目。 |
| `DELETE /workloads/{id}` | 仅删除从未写入目标机且无活跃任务的草稿。成功返回 `200` 和 `{"data":{"deleted":true}}`。有活跃任务返回 `409 WORKLOAD_BUSY`，已写入目标机（含部分写入失败或「已卸载」）返回 `409 WORKLOAD_REMOTE_ACTIVE`。M6 不接受 `force_local` 参数，携带时返回 `400 VALIDATION_ERROR`，不删除记录。 |
| `POST /workloads/{id}/deploy-preview` | 只读核对目标机与版本链，按[部署预览与确认](#部署预览与确认)返回计划和阻止部署的原因。预览不创建任务。 |
| `POST /workloads/{id}/actions/{action}` | 沿用 `202` 和任务 ID。`deploy` 仅提交 `deploy_token`，客户端不能指定目标版本。`remove` 仅卸载指定工作负载，显式提交 `remove_mode`。`keep_data` 保留运行数据，`full` 完全卸载普通实例目录及记录。均保留 Docker 卷、外部挂载来源和项目模板，不接受删卷参数。若挂载边界、其他资源引用或检查结果不完整，任务失败，保留目录和记录。 |

**并发冲突。** 同一工作负载已有排队或执行中的变更任务时，重复或冲突动作立即返回 `409 WORKLOAD_BUSY`。同一模板的互斥操作、整机删除与其他变更冲突时返回 `409`，指出资源和占用原因，不再创建任务或操作。扫描全部时将冲突记为该模板的跳过原因，继续其他模板。仅因全局执行名额已满而等待的无冲突任务仍返回 `202`。

**卸载结果。** 客户端按任务 ID 查询终态。`keep_data` 成功后，工作负载列表和详情仍返回原 ID、配置、标识与模板引用，显示「已卸载」。允许对原 ID 执行 `deploy` 或 `remove`（`full`）。`full` 成功后原详情返回 `404`。彻底删除服务器前仍可查任务历史。任务受理、失败或结果不明时不得移除记录或释放标识。

**模板改名。** 对 `PATCH /project-templates/{template_id}` 提交 `{"template_name":"订单服务"}`，不能与 `auto_scan` 混用。旧名称路径改名须携带已索引模板的原 ID。成功返回 200 和更新后的模板。非法字段或名称返回 400，目录缺失返回 404，名称占用、模板身份不符、锁定或操作冲突返回 409。改名不依赖远端状态。创建或改选工作负载模板时若同时提交名称和 ID，必须一致。

#### 结构化错误与预览阻止项

**同步请求。** 沿用 [§3 的响应封包与错误码](#3-响应封包与错误码表)。请求失败时返回相应 HTTP 状态和 `error.code`、`error.message`，有可定位信息时附 `error.details`。已有专用错误码优先。M6 的项目模板与服务器删除保护按本节处理。

| HTTP 状态与错误码 | 场景及可用详情 |
| --- | --- |
| `400 VALIDATION_ERROR` | 请求字段、路径、确认名称或凭据格式错误，缺少确认或必填凭据，或将其他资源、操作的凭据用于本次请求。上传命中平台保留内容时整批拒绝，返回 `reason=reserved_name` 和相对路径 `path`。 |
| `401 UNAUTHORIZED` | 缺少或无效的主密钥。预览凭据失效不影响 API 鉴权。 |
| `404 NOT_FOUND` | 请求的资源或操作不存在，含已失效的整机删除成功回执。 |
| `409 CONFLICT` | 资源被占用、模板被引用、运行控制受限、原预览凭据失效或确认范围变化。已有专用码如 `WORKLOAD_BUSY`、`WORKLOAD_REMOTE_ACTIVE`、`SSH_HOSTKEY_MISMATCH` 时沿用。 |
| `413 PAYLOAD_TOO_LARGE` | 请求或上传超过限制，可附 `max_bytes`。 |
| `422 REMOTE_PERMISSION_DENIED`、`422 DOCKER_UNAVAILABLE` | 目标机权限不足、Compose 或目标 Engine 不可用等。 |
| `502 SSH_AUTH_FAILED`、`502 SSH_CONNECT_FAILED`、`504 SSH_TIMEOUT` | SSH 认证失败、连接失败或超时。 |
| `500 INTERNAL_ERROR` | 未预期的内部错误，不返回底层异常原文。 |

`reason` 是稳定的英文原因标识。按需携带 `field`、`path`、`template_name`、`version`、`stage`、`service`、`container` 等定位信息。字段使用请求中的名称，例如 `spec_json.executable`。项目内路径相对项目根目录。保留专用错误已有的 `paths`、`workload_ids`、`active_task_id` 等字段。可选的 `action` 提示下一步，`preview_again` 表示必须重新预览并由用户确认。

**预览。** 检查正常完成即返回 `200`。上传预检查、删除项目模板和彻底删除服务器使用 `data.blockers`，部署预览使用 `data.conflicts`。无阻止项时对应数组为 `[]`。每项包含 `reason`、`message` 及适用的定位信息。存在阻止项时省略对应的 `upload_token`、`delete_token` 或 `deploy_token`，页面展示原因并禁用确认。鉴权失败、参数非法、SSH 超时等导致检查未完成时按同步请求失败处理，不发凭据。

例如，部署预览发现运行数据冲突时，响应包含以下字段。

```json
{
  "data": {
    "conflicts": [
      {"reason": "runtime_data_conflict", "version": 1760000100000, "path": "data", "message": "该路径已被运行数据占用"}
    ]
  }
}
```

**确认提交。** 预览后版本、配置或操作范围发生变化，旧凭据失效时返回 `409 CONFLICT`，并设置 `details.reason=preview_stale` 和 `details.action=preview_again`。拒绝本次提交，不创建任务或操作，不替换文件或删除资源。清除旧凭据及确认选择，重新预览。以下示例适用于部署确认。

```json
{
  "error": {
    "code": "CONFLICT",
    "message": "项目模板版本已更新，请重新预览部署",
    "details": {"reason": "preview_stale", "template_name": "orders", "action": "preview_again"}
  }
}
```

**后台执行。** `202` 只表示已受理。`GET /api/v1/tasks/{id}` 查询到失败任务时仍返回 `200`，`data.status` 为 `failed`。沿用 `error_code`、`error_message`，在 `error_details` 中按上述规则给出可用的结构化信息。详情反映任务执行时的现场，不能按查询时的最新版本重算。例如同步前复核发现新增的未确认删除项时，任务详情包含以下字段。

```json
{
  "data": {
    "status": "failed",
    "error_code": "CONFLICT",
    "error_message": "发现未经确认的删除项，请重新预览部署",
    "error_details": {"reason": "preview_stale", "action": "preview_again", "stage": "sync", "version": 1760000100000, "path": "static/upload.jpg"}
  }
}
```

模板操作与整机删除仍按各自的 `status`、`items[].result` 和 `reason` 展示逐项结果。查询请求自身失败时返回相应 HTTP 错误。所有消息、详情和输出均须脱敏，禁止回显主密钥、预览凭据、SSH 凭据及环境变量值。Web 按状态、错误码、`reason` 和 `action` 判断处理方式，文案只供展示。未知原因保留通用提示。需要用户确认的操作禁止自动重试。

#### 彻底删除服务器

**整机预览（已确认）。** `POST /api/v1/servers/{id}/delete-preview` 只读管理机记录，不连接目标机，不执行卸载预检查。原服务器离线时仍可预览。返回 `200`，`data` 包含以下内容。

| 字段 | 含义 |
| --- | --- |
| `server_id`、`name`、`host`、`port` | 服务器身份、完整名称和地址。 |
| `workloads`、`template_names` | 全部工作负载及其记录状态、关联模板名称。`state_source` 固定为 `records`。逐项提供 `workload_id`、名称、`slug`、类型、模板、修订、在用及同步版本、`observed_state`、`uninstalled` 和 `requires_uninstall`。离线时明确标注状态来源，不把上次观测当成实时状态。关联模板不会被删除。 |
| `data_to_delete`、`retained_resources` | 按[数据模型 §5.3](data-model-spec.md#彻底删除服务器)列出服务器信息、部署记录、任务历史、监控、凭据等清除范围，仅列类别，不返回凭据值。明确保留所有 Docker 卷与外部挂载来源。 |
| `active_tasks`、`blockers` | 排队或执行中的任务 ID 数组及整机删除的[阻止项](#结构化错误与预览阻止项)。即使只有草稿或仅剩历史记录也要检查。 |
| `delete_token` | 仅满足受理条件时发放，绑定整机删除操作、服务器 ID、名称、地址和本次工作负载、模板引用及清理范围。不得跨服务器使用或与模板删除凭据混用。 |

预览时若后台观测或其他操作已占用服务器，无法受理整机删除，返回 `200`，在 `blockers` 中说明 `server_busy` 并省略凭据。预览不占用服务器。提交时再次检查互斥状态，预览后才发生的占用仍会导致 `409 CONFLICT`，原因是 `server_busy`。 存在证书同步关系时按相同流程报告 `sync_targets_exist`，附关系 ID。

**提交确认（已确认）。** M6 的 `DELETE /api/v1/servers/{id}` 按[产品设计 §4.7](../product/product-design.md#47-m6-目录成品部署)处理，取代 §4.2 中存在工作负载即返回 `SERVER_HAS_WORKLOADS` 的规则。用户手动输入完整服务器名称。正常删除请求示例如下。

```json
{
  "confirm_server_name": "production-01",
  "delete_token": "example-server-delete-token",
  "confirm_original_server_destroyed": false
}
```

服务端复核完整名称、凭据与原服务器 ID、当前删除范围和活跃任务。名称不符、缺少确认、凭据无效、范围变化或存在排队及执行中的任务时拒绝受理。范围变化须重新预览并确认。禁止选择部分工作负载、指定跳过项或传入 `force_local`。两种处理方式均执行以上检查。

服务器改名会使先前签发的凭据失效。携带原凭据和原名称提交时，按[确认提交](#结构化错误与预览阻止项)返回 `409 CONFLICT`、`preview_stale` 和 `preview_again`。凭据仍对应当前范围但输入名称有误时，返回 `400 VALIDATION_ERROR` 和 `name_mismatch`。

**异步受理。** 服务器列表和详情的可选字段 `deletion` 返回最近一次整机删除进度，结构与[进度查询](#服务器删除进度与成功回执)一致。工作负载的 `server_deleting` 表示其服务器正在删除。验证通过且受理成功后，立即返回 `202` 和 `data.operation_id`，不等待远端清理。服务器列表和详情返回删除状态、操作 ID、当前阶段、已完成数和待卸载总数，页面重新打开时可恢复查询。执行期间拒绝重复删除及对该服务器、工作负载、卷等资源的其他变更。

**原机销毁声明。** `confirm_original_server_destroyed` 使用布尔值。确认页默认不勾选，每次重新预览都重置选择。

- `false` 时先在后台对全部待卸载实例进行只读预检查，全部通过后才逐个完全卸载，全部核实完成后再清除管理机记录。超时、失联、认证或卸载失败时停止，不自动切换处理方式。
- 仅当用户在本次确认中额外勾选「原服务器已销毁，无法执行卸载」时才可提交 `true`。该删除操作不连接原地址，不做远端预检查或卸载，只清除管理机记录。回执明确未执行远端卸载。单个工作负载没有此选项。

#### 服务器删除进度与成功回执

**查询（已确认）。** 使用 `GET /api/v1/server-deletions/{operation_id}`，按受理时返回的操作 ID 查询。服务器记录清除后，原操作 ID 在回执有效期内仍可查询。返回 `200` 时，执行中、失败或中断的 `data` 包含以下字段。

| 字段 | 含义 |
| --- | --- |
| `operation_id`、`status` | 操作 ID 和状态。执行中为 `running`，失败为 `failed`，管理机重启打断执行为 `interrupted`。 |
| `phase` | 当前或停止时的阶段。整机预检查为 `precheck`，逐项卸载为 `uninstall`，管理机清理为 `cleanup`。已确认原机销毁或无需远端卸载时直接进入清理阶段。 |
| `completed`、`total` | 本次已核实完全卸载的实例数与本次待卸载总数。未写入的草稿不计入。总数为零时只显示阶段。 |
| `items`、`reason` | `items` 按 `workload_id` 列出逐项 `result`，可取 `not_started`、`running`、`uninstalled`、`failed` 或 `unknown`。`unknown` 表示结果待核实。失败或中断时在操作或对应项的 `reason` 中提供脱敏原因。 |

**中断与重试。** 预检查失败时指出阻塞项并说明尚未卸载。卸载中途停止时，仍可查询已确认的进度和剩余记录。管理机重启后不自动继续。重试须重新预览和确认，由服务端核实已完成项及剩余范围，结果不明时先核对现场。客户端不能指定跳过项。

**成功回执（已确认）。** 只有管理机清理事务提交成功后，才返回 `200` 和成功回执。事务一并清除服务器及关联数据、历史和持久化删除进度。旧服务器 ID 不再提供服务器、工作负载、任务、监控或卷历史的查询及操作。按操作 ID 在管理机进程内存中保留回执 **10 分钟**，从提交成功时起计，查询不续期。响应的 `data` 仅含以下两个字段，不含服务器信息、工作负载或逐项历史。

```json
{"data":{"status":"succeeded","result":"uninstalled"}}
```

| `result` | 含义 |
| --- | --- |
| `uninstalled` | 所需远端卸载均已核实完成，管理机记录已清除。包括先前已完成卸载、本次只需重试最终清理的情况。 |
| `records_only` | 本次明确确认原服务器已销毁，仅清除管理机记录，未执行远端卸载。 |
| `no_remote_work` | 正常删除时原本就没有需要远端卸载的实例，例如只有从未写入的草稿。管理机记录已清除。 |

**回执失效。** 操作 ID 不存在、成功回执已满 10 分钟或成功后管理机重启，查询均返回 `404 NOT_FOUND`。Web 重新获取服务器列表，按原 `server_id` 核对。原记录仍在时显示其实际状态，已不存在时只提示原服务器记录已不存在，无法取得本次回执。列表读取失败时提示结果待核实。不能仅凭 `404` 判定成功或重新提交删除，也不得按相同 IP 或名称转到新服务器。

#### 模板操作进度

**受理与查询（已确认）。** 「扫描全部」「立即扫描」「清理历史版本」受理成功后均返回 `202` 和 `{"data":{"operation_id":"op-1"}}`，由管理机后台执行。关闭页面不取消操作。使用 `GET /api/v1/template-operations/{id}` 查询同一条记录。工作负载任务仍通过 `/tasks/{id}` 查询。

| `data` 字段 | 含义 |
| --- | --- |
| `operation_id`、`kind` | 操作 ID 和类型。`scan_all` 扫描全部，`scan` 扫描单个模板，`cleanup` 清理一个模板的历史。 |
| `status`、`reason` | `pending` 待执行，`running` 执行中，`completed` 已处理完毕，`failed` 操作失败停止，`deferred` 清理暂缓，`interrupted` 管理机重启中断。暂缓、失败或中断时给出脱敏原因。 |
| `total`、`processed` | 扫描按模板计数，清理按计划版本计数。范围尚未确定时 `total` 为 `null`。`processed` 对扫描统计已得出逐项结果的模板，对清理只统计已确认清理完成的版本。 |
| `items` | 逐项列出对象、`result` 及适用的 `reason`。尚未处理的项为 `not_started`，正在处理的项为 `running`。未开始项不计入进度。 |

**扫描。** 每项显示 `template_name`。单模板扫描登记完成或确认未变化时，操作返回 `template_id` 供表单选用。`counts` 分别统计新登记 `registered`、未变化 `unchanged`、跳过 `skipped` 和失败 `failed`，四项之和等于 `processed`。锁定、复制中或读取期间内容变化时跳过，读取出错时报告失败。跳过或失败均保留原版本，继续其他模板。`completed` 只表示已扫描完全部模板，页面须明确展示失败和跳过的数量及原因。例如以下操作处理了 5 个模板。

```json
{
  "data": {
    "operation_id": "op-1", "kind": "scan_all", "status": "completed",
    "total": 5, "processed": 5,
    "counts": {"registered": 1, "unchanged": 1, "skipped": 2, "failed": 1},
    "items": [
      {"template_name": "nginx", "result": "registered"},
      {"template_name": "redis", "result": "unchanged"},
      {"template_name": "mysql", "result": "skipped", "reason": "locked"},
      {"template_name": "web-api", "result": "skipped", "reason": "content_changed"},
      {"template_name": "backup", "result": "failed", "reason": "read_failed"}
    ]
  }
}
```

**清理。** 返回 `template_name` 和最早在用版本 `cleanup_before_version`。无法确定可靠界限时该字段为 `null`，整项暂缓。每项用 `version` 标识。核实已清理后记 `cleaned`，开始删除正文后未能完成的版本记 `incomplete`，该版开始删除前检查失败记 `failed`。任一步失败时立即停止，操作状态为 `failed`，报告失败版本和原因，后续版本保持 `not_started`。保留[逐版清理记录](data-model-spec.md#磁盘恢复与索引)。

**管理机重启。** 尚未结束的操作标记为 `interrupted`，保留已确认的进度和结果，不自动重试。无法确认结果的进行中项记 `interrupted`，已知清理未完成的版本记 `incomplete`，后续未开始项保持 `not_started`。用户再次执行时受理为新操作，清理前重新核对保护范围。

#### 删除项目模板

**删除预览（已确认）。** `POST /api/v1/project-templates/{template_id}/delete-preview` 按[产品设计 §4.7](../product/product-design.md#47-m6-目录成品部署)核对删除条件。预览不修改模板或工作负载。检查完成后返回 `200`，`data` 包含以下信息。

| 字段 | 含义 |
| --- | --- |
| `template_id`、`template_name`、`storage_path`、`directory_missing` | 已索引模板的 UUID、完整模板名称、管理机上的存储路径及目录是否缺失。路径仅用于展示，服务端自行确定删除目标。 |
| `version_count`、`size_bytes`、`has_unregistered_changes` | 历史版本数、模板工作目录及历史所占的总字节数、是否有未登记修改。目录缺失时无法核实的值返回 `null`。 |
| `workloads`、`blockers` | 关联工作负载及删除的[阻止项](#结构化错误与预览阻止项)。包含草稿、已停止和保留运行数据卸载的实例。无关联或无阻塞项时对应数组为空。 |
| `delete_token` | 仅检查通过时发放。绑定模板名称、已有模板 ID、目录身份及存在状态、工作内容和版本历史。不能用 `upload_token` 代替。 |

**提交删除。** 用户手动输入完整模板名称后，向 `DELETE /api/v1/project-templates/{template_id}` 提交 JSON。以下示例对应 `my-app`。

```json
{
  "confirm_template_name": "my-app",
  "delete_token": "example-delete-token"
}
```

1. 按路径定位模板，当前显示名、`confirm_template_name` 与凭据绑定的名称须完全一致。缺少凭据、凭据无效或名称不符时拒绝删除。
2. 在模板互斥范围内复核现场。锁定、存在相关在途任务、有任何工作负载引用、目录归属不明或无法核实卸载结果时均拒绝。提交时对新增引用和删除互斥检查，二者不能同时成功。
3. 工作内容或版本历史变化、目录消失、重新出现或被替换时，旧凭据失效，须重新预览并确认。不得按同名路径删除替代目录。
4. 检查通过后，仅删除该模板的工作目录、全部历史和索引。若预览和提交时均确认目录缺失，只删除索引。完成后按 §3.1 返回 `200` 和 `{"data":{"deleted":true}}`。全程不调用目标机卸载。

#### 模板文件编辑

沿用主密钥鉴权，响应禁止缓存。路径相对当前工作目录，按目录上传的路径规则校验，不开放历史和平台元数据。三个接口成功均返回 `200`。

- `GET …/files` 的 `data` 为普通文件路径字符串数组，包含尚未登记的文件。`meta.total` 仍为文件数，`meta.directories` 为目录相对路径字符串数组，包含空目录。
- `GET …/file` 只接受一个 `path` 查询参数。返回 `data.path`、`content` 和 `edit_token`。凭据绑定模板、目录、路径、文件身份及原内容。
- `PUT …/file` 提交 JSON 字段 `path`、`content` 和 `edit_token`。正文可为空字符串。仅替换已有文件，成功返回与读取相同的结构及有效的新凭据。
- 读写限 256 KiB 以内的 UTF-8 文本，允许制表符、回车和换行，拒绝其他 ASCII 控制字符。路径非法、正文或字段不合规返回 `400 VALIDATION_ERROR`，文件或模板不存在返回 `404 NOT_FOUND`，超限返回 `413 PAYLOAD_TOO_LARGE`。锁定、占用、恢复未完成或编辑凭据失效返回 `409 CONFLICT`。凭据失效时 `details.reason=file_changed`，不得自动覆盖。

#### 工作目录条目

- `POST …/entries` 使用 JSON，`path` 为工作目录下的完整相对路径，`type` 为 `file` 或 `directory`。根目录、保留项及越界路径不可操作。请求沿用在线编辑的模板锁和目录校验。
- `action=create` 在已有父目录下创建空文件或空目录。`action=preview` 返回 `entry_token` 和后代条目数 `count`。`action=rename` 另传同级单段名称 `new_name`，`action=delete` 递归删除指定条目。重命名和删除都必须携带预览的 `entry_token`，内容变化时返回 `409 preview_stale`。
- `POST …/entries/upload` 的 `parent` 指定已有目录，根目录用 `.`。沿用下节 multipart 文件分片规则，首段 `manifest` 仅含 `entries` 数组，清单小于 16 MiB。首项为单个文件或目录，其余项必须位于该目录下，允许空目录。成功返回 `uploaded=true`。
- 新建、上传与重命名均不覆盖同名项，冲突返回 `409 entry_exists`。所有变更只影响工作目录，保留登记历史，不触发扫描或部署。

#### 目录上传协议

**上传预检查（已确认）。** Web 完整枚举并预检所选目录后，先向 `POST /api/v1/project-templates/upload-preview` 提交 JSON `{"template_name":"my-app"}`，不传文件。管理机检查当前目录、锁、历史归属和最新登记版，按相对路径、条目类型和逐文件 SHA-256 核对未登记修改，包含空目录的增删。不能只看更新提醒、文件大小或修改时间。

| 管理机现场 | 预检查结果 |
| --- | --- |
| 全新模板，或现有目录与最新登记版一致 | 返回 `upload_token`，`requires_overwrite_confirmation` 为 `false`。直接上传。 |
| 有未登记修改，或已有业务内容但从未登记首版 | 返回 `upload_token`，`requires_overwrite_confirmation` 为 `true`。用户确认前不发送文件。 |
| 已锁定、已知模板目录缺失或历史归属异常 | 返回 `blockers` 说明原因，不发放上传凭据。不能把缺失目录视为新模板。 |

预检查完成返回 `200`。无法完成检查时按[结构化错误](#结构化错误与预览阻止项)处理，不发放凭据。以下示例允许上传且需要确认覆盖。

```json
{"data":{"blockers":[],"upload_token":"example-token","requires_overwrite_confirmation":true}}
```

`upload_token` 是服务端签发的不透明凭据，绑定模板名称、已有模板 ID、目录是否存在、检查时的工作内容、登记版本及确认要求。等待用户确认期间不锁定模板。正式上传仍须鉴权，所有上传均须在 `manifest` 中携带对应凭据。需要确认时，只有用户明确同意后才附加 `confirm_overwrite: true`。取消则结束本次操作。无需确认时省略该字段。

**编码（已确认）。** `POST /api/v1/project-templates/upload` 使用一次 `multipart/form-data` 请求。第一部分为唯一的 `manifest` 文本字段，内容为 UTF-8 JSON。后续每个普通文件各占一个二进制字段。管理机在手动扫描登记版本时计算内容摘要并生成 `version.json`。下例为确认覆盖后的上传清单。

```json
{
  "template_name": "my-app",
  "upload_token": "example-token",
  "confirm_overwrite": true,
  "auto_scan": false,
  "entries": [
    {"path": "compose.yaml", "type": "file", "file_index": 0},
    {"path": "config", "type": "directory"},
    {"path": "config/app.yaml", "type": "file", "file_index": 1},
    {"path": "logs", "type": "directory"}
  ]
}
```

上例中 `file_0` 传输 `compose.yaml`，`file_1` 传输 `config/app.yaml`。`logs` 为空目录。`auto_scan` 为可选布尔值，新模板默认关闭，同名上传始终保留原开关。

| 校验对象 | 规则 |
| --- | --- |
| `entries` | 列出所选目录下的全部普通文件和子目录，含中间目录及空目录，至少一个普通文件。根目录本身不列入。`directory` 不带 `file_index`，不传文件内容。拒绝软链接和其他类型。 |
| `path` | 相对所选目录，用 `/` 分隔。保留中文、普通隐藏文件和不同目录中的同名文件。拒绝绝对路径、越界、空路径段、`.`、`..`、重复路径、缺失父目录或文件与目录冲突。任一层级命中[平台保留名称](data-model-spec.md#项目目录与保留名称)即整批拒绝并指出路径，不能过滤后继续。 |
| `file_index` | `file` 必填，值为从 0 开始连续且唯一的整数。每个索引 `n` 恰好对应一个 `file_<n>` 字段，按照索引匹配，不依赖接收顺序。缺少、多出或重复的文件字段均拒绝。零字节文件仍须有对应字段。 |
| 文件字段 | 落盘路径只取清单里的 `path`。`filename` 只允许普通文件名，不得包含路径或使用保留名称。拒绝重复清单、未知字段和格式错误的请求。 |

**接收与提交。** Web 预检保留名称和文件总大小，无法完整枚举时阻止上传并提示原因。服务端读取 `manifest` 后先核对凭据、模板名称和所需的覆盖确认，再独立校验清单、路径与实际文件字段，依次将文件流写入扫描范围外的暂存区，禁止将全部文件内容载入内存。按实际接收的全部文件内容累计字节，超过 `max_artifact_size_bytes` 返回 `413`。管理机直接扫描不受此限。

完整接收并核验整批内容后才允许更新工作目录。接收中断、超限或任一项校验失败时清除本次暂存，原工作目录、历史和标记不变。覆盖确认不能绕过上述检查。

**替换前复核。** 文件接收完成后，在同一模板的互斥范围内再次核实目录、工作内容、登记版本、锁和历史归属。若原本不存在的同名目录已经出现、工作内容或登记版本已改变，或不再满足上传条件，拒绝旧请求并清除本次暂存，保留现场、历史和标记。凭据缺失、无效、与模板不符或缺少必要确认时同样拒绝。`confirm_overwrite: true` 不能单独授权覆盖。重新预检查后按最新结果征求确认，不自动沿用上次选择。

#### 工作负载配置与部署

**创建与编辑（已确认）。** `POST /api/v1/workloads` 创建，成功返回 `201`。`PATCH /api/v1/workloads/{id}` 局部更新，成功返回 `200`。两者均返回保存后的工作负载，只使用 `spec_json` 和 `env_json`，不返回 `spec` 或 `env` 别名。请求使用下列公共字段，`spec_json` 和 `env_json` 直接传 JSON 对象。

| 字段 | 创建 | 编辑 |
| --- | --- | --- |
| `server_id`、`slug`、`type` | 必填。指定服务器、该服务器内唯一标识和工作负载类型。 | 创建后固定，不能提交。 |
| `template_name` | 兼容按名称选择，和 ID 至少提交一项。 | 仅首次写入目标机前可改选。 |
| `template_id` | 优先使用模板 UUID。 | 改选时建议使用 UUID。 |
| `name`、`description` | 显示名称必填，备注可选。 | 可分别修改。 |
| `desired_state` | 必填。常驻类选 `running` 或 `stopped`，定时任务选 `enabled` 或 `disabled`。表单分别预选 `running`、`enabled`。 | 可修改，按原类型校验。 |
| `env_json` | 可选。环境变量名到字符串值的映射，默认 `{}`。 | 提交时整体替换，`{}` 清空全部变量。 |
| `spec_json` | 必填。按下表校验类型专用配置。 | 提交时整体替换，必须包含该类型的全部必填项。 |

**类型专用配置（已确认）。** 表中列出每种 `type` 允许的全部 `spec_json` 字段。

| `type` | 必填 | 可选 |
| --- | --- | --- |
| `binary` | `executable` 程序文件相对路径 | `args` 按顺序传入的字符串数组，默认空数组。可设 `working_dir`、`run_user`、`restart_policy`。 |
| `systemd_service` | `exec_start` 启动命令 | `working_dir`、`run_user`、`restart_policy`。 |
| `systemd_timer` | `exec_start` 执行命令、`schedule_type`（`cron` 或 `on_calendar`）、`schedule`（五段 Cron 或原生 OnCalendar 表达式） | `working_dir`、`run_user`、`persistent`。补跑开关 `persistent` 默认 `true`。 |
| `docker_compose` | `compose_file` 项目内的 Compose 文件相对路径 | 无。构建、镜像、端口、网络、挂载和重启策略均由 Compose 文件声明。 |

三个 systemd 类型的 `working_dir` 默认 `.`，`run_user` 可省略。二进制服务和 systemd 常驻服务的 `restart_policy` 默认 `on-failure`。运行方式见[远端运行时 §3.6](remote-runtime-spec.md#36-m6-目录成品运行时)。

创建二进制服务的请求示例如下。

```json
{
  "server_id": "srv-1",
  "slug": "orders-api",
  "type": "binary",
  "template_name": "orders",
  "name": "订单服务",
  "description": "订单查询接口",
  "desired_state": "running",
  "env_json": {"LOG_LEVEL": "info"},
  "spec_json": {
    "executable": "bin/server",
    "args": ["--port", "8080"],
    "working_dir": ".",
    "run_user": "app",
    "restart_policy": "on-failure"
  }
}
```

`systemd_service` 的 `spec_json` 示例

```json
{"exec_start":"/bin/sh ./start.sh","working_dir":".","run_user":"app","restart_policy":"on-failure"}
```

`systemd_timer` 的 `spec_json` 示例

```json
{"exec_start":"/bin/sh ./run.sh","schedule_type":"cron","schedule":"0 2 * * *","persistent":true,"working_dir":".","run_user":"app"}
```

`docker_compose` 的 `spec_json` 示例

```json
{"compose_file":"compose.yaml"}
```

**普通编辑。** `PATCH` 省略的顶层字段保持原值。已提交的对象不与旧对象逐键合并，省略的可选配置按默认值处理。例如 `{"name":"订单查询","env_json":{}}` 只修改名称并清空环境变量，原 `spec_json` 完整保留。

**草稿改选模板。** 改选时按[产品设计 §4.7](../product/product-design.md#47-m6-目录成品部署)重置运行配置。保存时同时提交新的 `template_id` 和完整的 `spec_json`。此时省略 `env_json` 也会清空旧环境变量。可提交重新填写的变量。模板引用、配置和环境变量一起校验、一起保存，失败时原记录与配置修订号均不变。首次写入目标机后即使部署失败或已保留数据卸载，也不能更换模板。

**拒绝的输入。** 顶层和 `spec_json` 均只接受约定字段。拒绝空补丁、显式 `null`、别名 `spec`、`env`、跨类型字段和未知字段。客户端不能指定部署版本。M6 不接受 `artifact_id`、`config_files`、`script_content`、`compose_yaml`、`data_mappings`、`extra_unit_options`、`pull_before_up`、`dockerfile` 类型或独立的构建、端口及挂载字段。

**入口与路径校验。** `executable`、`compose_file` 和 `working_dir` 均相对项目根目录解析。保存时按最新已登记版核验所选文件和目录，部署受理时按本次目标版复核。所选入口文件必须是普通文件，不限制名称和扩展名。运行工作目录限项目根目录或清单中的目录。缺失或类型不符时返回具体路径。保存成功时以 `data.validated_version` 返回本次校验的版本，供表单提示版本变化。该字段只读，不固定下次部署版本。保存不会自动下发配置。命令、参数及环境变量不做路径推断，Compose 在部署时另行核验构建来源、卷及宿主路径。

#### 部署预览与确认

**只读预览（已确认）。** 首次部署、保留数据卸载后重新部署、跨版升级、同版重部署和中断恢复均先请求 `POST /api/v1/workloads/{id}/deploy-preview`。服务端根据最新登记版和最新保存的配置，按[远端运行时 §3.6](remote-runtime-spec.md#36-m6-目录成品运行时)连接目标机只读核实现场。预览期间不写入目标机、不构建或拉取镜像、不停服、不暂停定时器，也不创建部署任务。

| 预览字段 | 用途 |
| --- | --- |
| `template_name`、`deployed_version`、`synced_version`、`target_version` | 项目模板、上次成功发布版本、最后完整同步版本及本次目标版本。没有相应记录的版本为 `null`。 |
| `sync_versions` | 按同步顺序列出版本号。例如上次发布 v1、已同步 v2、目标 v4 时，返回 v2、v3、v4 对应的版本号。同版只列该版。首次部署和卸载后重新部署只列目标版。「已卸载」明确显示当前无部署，卸载前的版本仅供追溯。 |
| `config_revision`、`deployed_revision`、`has_pending_changes` | 最新保存的配置修订、最近成功发布的配置修订及配置变更提示。 |
| `file_changes` | `added`、`modified`、`deleted` 分别统计逐步同步计划中的文件新增、修改和删除次数。中间版本新增、下一版删除的文件分别计入新增与删除。 |
| `repairs`、`extra_deletions`、`unexpected_overwrites` | 分别列出需修复、额外删除和异常覆盖的相对路径，标明涉及的版本。 |
| `conflicts` | 按[预览阻止项](#结构化错误与预览阻止项)列出阻止部署的原因及适用的版本、路径，包括中间版占用独立运行数据及目标版与卸载后保留数据的冲突。 |
| `create_directories`、`removed_services` | `create_directories` 列出将创建的运行数据目录相对路径，`removed_services` 按容器列出 `service` 和 `container` 名称。没有相关变更时返回空数组。 |
| `deploy_token` | 只在检查通过后返回，绑定工作负载、目标机、模板、版本链、配置修订及待确认的变更范围。无法核实现场或存在阻塞冲突时不发放。 |

**确认与受理。** 用户确认后，请求 `POST /api/v1/workloads/{id}/actions/deploy`，JSON 正文只提交本次预览凭据。

```json
{"deploy_token":"example-deploy-token"}
```

1. 服务端核对实例、模板、目标版本、配置修订与预览范围。缺少凭据、凭据不匹配或自行指定版本、路径均拒绝。模板、目标版本或配置修订已变化时要求重新预览确认，不创建任务。
2. 受理时按[架构设计 §9.1](../architecture/architecture-design.md#91-m6-部署方案)固定执行输入、确认范围及版本引用，返回 `202` 和 `data.task_id`。通过 `GET /api/v1/tasks/{id}` 查询结果。排队或执行期间新登记的版本和保存的配置留待下次部署。
3. 执行时复查现场。出现未经确认的删除、异常覆盖或扩大 Compose 清理范围时，执行相关操作前停止，报告对应路径或容器并要求重新预览。已经受理的任务保留失败结果，不能自动扩大操作范围。已确认要额外删除的文件自行消失时允许继续。

#### 部署状态与运行控制

**实例状态。** `remote_touched` 表示曾写入正式目录或首次写入结果待核实。`uninstalled` 表示已保留运行数据卸载。`sync_incomplete` 和 `sync_target_version` 分别表示尚有同步限制及中断步骤目标版本。工作负载列表和详情均返回这些字段。

**同步进度与控制。** 工作负载查询保留配置修订、「配置待部署」标识和运行观测，单独返回最新登记版、最近成功部署版、最后完整同步版、「同步未完成」标识及中断步骤的目标版。任务详情给出固定目标版、阶段、进度及脱敏失败信息。已完成任务不得因后来登记新版而改写结果。

同步未完成时提示用户重新部署。详情、日志、配置编辑、停止和部署仍可用。正常启动和重启只使用已发布配置，部署才应用最新保存的配置。

**常驻服务和定时任务。** 常驻服务支持 `start`、`stop`、`restart`。定时任务通过 `start` 和 `stop` 启用和停用计划，`trigger` 立即执行一次已发布的 oneshot 服务。三项动作均不带业务参数，返回 `202` 和 `data.task_id`。手动执行不改变计划状态。目标机日历校验失败时预览返回 `invalid_calendar`，发现任务执行中时返回 `timer_running`，均不发放部署凭据。

定时器发布失败时，任务的 `error_details.timer_shutdown` 为 `disabled` 表示已核实计划停用或不存在，为 `unconfirmed` 表示无法核实停用，仍可能触发。该结果仅反映当次发布结束时的检查，已开始执行的任务不会因此退出。

#### 发布失败后的控制

M6 工作负载列表和详情返回只读字段 `start_block_reason`，说明[同步或发布异常](remote-runtime-spec.md#发布失败与运行控制)对适用的 `start`、`restart` 和 `trigger` 的限制。

| 值 | 含义 |
| --- | --- |
| `sync_incomplete` | 正式同步中断且限制尚未解除。与发布限制并存时优先返回。 |
| `release_unverified` | 首次发布失败，或不能确认当前资源仍可按上次成功发布运行。文件同步已完成时，单独的发布失败不标为同步中断。 |
| `null` | 无上述限制。仍须检查工作负载类型、草稿或卸载状态、任务互斥和资源归属。 |

有阻止原因时，Web 禁用相应动作并提示重新部署。服务端沿用 `WORKLOAD_BUSY` 等专用冲突检查，已知受限的适用动作在入队前返回 `409 CONFLICT`，`error.details.reason` 与查询值一致，不创建任务。受理后复查才发现限制时，执行前停止并通过[任务错误详情](#结构化错误与预览阻止项)报告原因。

详情、日志、配置编辑、重新部署、`stop` 和 `remove` 不受上述限制。首次发布失败后，即使没有成功发布记录，也可停止已核实归属的残留运行资源。沿用日志归属、卸载范围和其他安全检查。

#### Compose 服务状态与日志

**项目与容器（已确认）。** `GET /api/v1/workloads/{id}` 沿用 `observed_state` 和 `last_synced_at` 表示整体状态与最近成功观测时间。仅 `docker_compose` 详情增加 `compose_services`。每项按服务名 `service` 分组，`containers` 列出该服务的全部容器，每个副本单独展示。以下为详情响应的部分字段。

```json
{
  "data": {
    "observed_state": "running",
    "last_synced_at": "2026-12-13T10:30:00+08:00",
    "compose_services": [
      {"service": "api", "containers": [
        {"name": "api-1", "state": "running", "health": "healthy", "exit_code": null},
        {"name": "api-2", "state": "running", "health": "healthy", "exit_code": null}
      ]},
      {"service": "redis", "containers": [
        {"name": "redis-1", "state": "running", "health": "none", "exit_code": null}
      ]},
      {"service": "migrate", "containers": [
        {"name": "migrate-1", "state": "exited", "health": null, "exit_code": 0, "completed": true}
      ]}
    ]
  }
}
```

| 容器字段 | 展示与判断 |
| --- | --- |
| `name`、`state` | 容器名称与实际运行状态，不能用某个副本代替整个服务。 |
| `health` | `starting`、`healthy`、`unhealthy` 分别表示检查启动中、健康、不健康。已确认未配置健康检查时返回 `none`，显示「未配置」。不可用时返回 `null`。 |
| `exit_code` | 已退出且取得退出码时返回整数，包括 `0`。仍在运行或未知时为 `null`。 |
| `completed` | 仅当该服务被明确声明为 `service_completed_successfully` 依赖且容器正常退出时返回 `true`，页面显示「已完成」。其他情况省略，不能仅凭退出码为零推断。 |

服务已知但没有容器时返回空的 `containers`。已确认项目中没有服务时 `compose_services` 为 `[]`，尚无有效观测时为 `null`。服务器离线时 `observed_state` 为 `server_offline`，`compose_services` 为 `null`，可以保留最近成功观测时间，不显示过期的运行和健康状态。

**服务日志（已确认）。** 以下两种请求分别读取整个项目和 `api` 服务全部副本的日志。

```http
GET /api/v1/workloads/{id}/logs?lines=200
GET /api/v1/workloads/{id}/logs?service=api&lines=200
```

- 仅 Compose 支持可选参数 `service`。服务名必须精确匹配当前工作负载绑定项目内的一个服务。空值、重复传参、项目内不存在的服务名或非 Compose 负载携带该参数均返回 `400 VALIDATION_ERROR`，指明 `field` 为 `service`。无法核实归属时停止查询，不能退回全部日志。
- `lines` 只允许一个整数，默认 `200`，范围 `1` 至 `2000`，非法或重复返回 `400 VALIDATION_ERROR`。Compose 按每个容器取尾部行数，合并结果可超过请求行数。
- 成功返回 `200` 和 `data.workload_id`、`data.content`、`data.lines`。`lines` 回显实际采用的请求参数。`content` 保留容器前缀，按[远端运行时 §3.6](remote-runtime-spec.md#36-m6-目录成品运行时)限制长度并脱敏。

**控制范围。** 部署、启停、重启和卸载始终作用于整个项目，不接受服务或容器目标。服务状态和「已完成」标识只用于查看。Compose 就绪等待使用全局设置，工作负载和单次部署均无等待时间字段。超时在任务中报告就绪阶段失败，详情和日志继续可查。

---

### 4.8 系统更新

以下接口均要求主密钥，路径相对 `/api/v1`，沿用 §3 封包。版本采用 `vX.Y.Z`，已安装版本可能带 `-pre`。所有时间为 RFC 3339。

| 方法与路径 | 成功响应 data |
| --- | --- |
| GET `/system/update` | 200，`current_version`、`enabled`、`reason`、`operation`。版本未知用空字符串，无记录用 null。 |
| GET `/system/update/latest` | 200，`version`、`published_at`、`notes`（发行说明原文字符串，可含 Markdown）、`url`、`newer`、`installable`（发行资产齐全）。 |
| POST `/system/update` | 仅接收 JSON `{"version":"vX.Y.Z"}`。202 返回已受理操作，随后轮询本机状态。 |

自 `v0.3.4` 起，`GET /system/update` 增加 `self_update` 布尔值表示本机更新服务支持同步升级。旧服务不可执行同步升级时返回原因，原有 `enabled` 继续表示更新服务已安装。`installable` 要求 `stackpier-linux-amd64`、`install.sh`、`SHA256SUMS` 各一份。升级请求只接收版本号，不接受脚本、命令、路径或下载地址，未启用自更新返回 503。升级成功要求目标脚本执行成功且程序、更新服务及 systemd 配置均通过验证，沿用原有操作状态。

操作包含 `version`、`previous_version`、`status`、`updated_at`、`backup`、`message`。进度为 `downloading`、`backing_up`、`installing`、`verifying`、`rolling_back`，终态为 `succeeded`、`failed`、`rolled_back` 或 `recovery_required`。记录和错误不含令牌、上游原文或命令输出。

非法输入返回 400 VALIDATION_ERROR，忙碌、重复提交或不满足升级条件返回 409 CONFLICT，发行信息不可用返回 502 UPDATE_CHECK_FAILED，本机更新服务不可用返回 503 UPDATE_UNAVAILABLE。

**本机备份管理**　仅主密钥可访问。路径相对 `/api/v1`，备份 ID 由本机返回，为 32 位小写十六进制字符串。客户端不得提交文件路径、命令或下载地址。

| 方法与路径 | 成功响应 data |
| --- | --- |
| GET `/system/update/backups` | 200，按时间倒序的快照数组。每项有 `id`、`version`、`created_at`、`size_bytes`、`has_templates`、`can_delete`、`can_restore`、`reason`。 |
| DELETE `/system/update/backups/{id}` | 空正文。200 返回已删除的 `id`，仅删除该快照。 |
| POST `/system/update/backups/{id}/restore` | 仅接收 `{"version":"vX.Y.Z"}` 确认目标快照的版本。202 返回已受理操作。 |

手动回滚沿用 `GET /system/update` 轮询。操作新增可选 `kind`，升级为 `update`（旧记录省略），手动回滚为 `restore`。手动回滚时，`backup` 指向操作前的安全快照。沿用升级状态，`succeeded` 表示目标已验证，`rolled_back` 表示手动回滚失败后已恢复到操作前状态。非法输入返回 400，目标不存在返回 404，忙碌、受保护或不兼容返回 409，工作进程不可用或不支持返回 503。断线不得自动重发写请求。 v0.6.0 之前的备份返回 `can_restore=false` 与不可跨版本回滚原因。直接请求恢复返回 409。

### 4.9 M7 备份管理接口

对应[产品 §4.9](../product/product-design.md#49-m7-备份管理)。以下路径统一省略 `/api/v1`。沿用主密钥鉴权、§3 响应封包和 §4.7 的预览约定。M7 独立于 `/system/update/backups`。下表以 `{id}` 指对应行的资源 ID。

#### 通用约定

- 新增批次、备份和审计列表同任务列表一样支持 `limit`（1 至 200，默认 50）、`offset`（默认 0），按创建时间及 ID 倒序，`meta.total` 为过滤后总量。计划和单个批次的成员一次返回。所有时间使用带时区的 RFC3339。响应只含可展示元数据，详情也不返回脚本输出、环境值、令牌或私钥。
- 预览为只读 `POST`，即使有业务阻止项也返回 `200`。统一含 `blockers[]`、`warnings[]`、`scope`、`expires_at`。无阻止项才发 `confirm_token`，部署仍用 `conflicts[]` 与 `deploy_token`。凭据有效 10 分钟，绑定动作、资源、修订、所选版本、摘要、受信任目的地、执行绑定及删除范围。凭据不含明文敏感输入。预览不占用资源，确认时重新核对。不可将一次删除预览转换为恢复凭据。
- M7 新增的变更接口（不含只读预览）使用客户端生成的 `Idempotency-Key`（UUID）。以动作、资源、请求键和规范请求摘要核对，首次受理与结果引用原子登记。重试同一请求优先返回原结果标识，不重复执行。相同键不同内容返回 `409`。请求断开通过 `GET /backup-requests/{key}` 查原受理类型及 ID，状态 `status=0` 表示尚无可证实的受理结果。查不到先核对资源，客户端不得自动重放有副作用的请求。
- 更新计划、模板配置、保护和处置携带 `revision`。编辑冲突只返回当前修订和原因，不覆盖他人修改。耗时动作返回 `202` 和可查询的 `batch_id`、`operation_id` 或 `task_id`。

#### 升级只读冻结与切换

| 请求 | 结果及限制 |
| --- | --- |
| `GET /backup-system/status` | 返回 `mode`（`v2_active`/`frozen_legacy`）、`schema_generation`（`2`）、`legacy_detected_at`、`legacy_summary`、`switched_at`。升级检测到旧 M7 数据时为 `frozen_legacy`。 |
| `POST /backup-system/switch-v2/preview` | 仅 `frozen_legacy` 可用。返回待清理的旧索引元数据范围、旧计划数量、旧归档位置（**明确提示不会静默删除旧归档文件**）、阻止项及 10 分钟 `confirm_token`。 |
| `POST /backup-system/switch-v2` | 须带 `Idempotency-Key`、`confirm_token`、`confirm_exported: true` 及显式确认短语 `confirm_phrase: "SWITCH_TO_V2"`。清理旧索引元数据并切换 `mode` 至 `v2_active`，启用新版表结构。 |

`frozen_legacy` 模式下，**仅保留旧记录查询与流式下载导出**；所有模板配置写入、计划管理、手动备份、导入及恢复绑定接口一律返回 `409 CONFLICT`（`details.reason = "backup_legacy_frozen"`）。

**实时进度（#25）**：批次详情的 attempt 可选 `progress` 对象，批次可选 `postprocess_progress` 数组（按规则及目的地最新观测）。对象字段：`phase`、`started_at`、`observed_at`（管理机 UTC）、`generation`、可选 `bytes_done/bytes_total`、`entries_done/entries_total`、`rate_bytes_per_sec/eta_sec`、`rule_id/destination_id/member_id`、`members_done/members_total`、`status/reason`。缺失字段表示未知，不以零填补；历史记录允许缺失。观测不是成功凭据，stage、status、正式结果及回执仍是依据。attempt 原 bytes 字段仍仅表示本轮压缩归档实际接收量，重新从零接收时重置。手动重试副本仍通过现有操作记录展示 `copy_precheck/copying/copy_verify/copy_publish` 与本次实际复制字节，不改原批次历史观测。批次列表省略最新观测详情。批次详情活动时约 1 秒短轮询，隐藏页降频、失败退避、离开取消。

**v4 双盘实时进度**：`v4_archive_primary` / `v4_archive_independent` 统计实际写入归档的未压缩业务输入字节（仅封存总量已知时提供总量）；`v4_verify_{primary,independent}_hash` 为归档 SHA-256 校验读取字节，`v4_verify_{primary,independent}_structure` 为独立 TAR 结构检查的实际读取字节（不假定必然读到归档尾部，总量省略）；`v4_copy_primary` 为独立盘到主盘的实际复制字节。`v4_publish_{primary,independent}` 表示发布，只有正式结果为成功才认定归档可用。旧 attempt 的顶层 `bytes_done/total` 不能充当 v4 业务归档百分比。保留全部原有 SHA、结构校验和原子发布边界。

#### 模板备份配置与脚本状态

| 请求 | 结果及限制 |
| --- | --- |
| `GET /project-templates/{template_id}/backup-config` | 返回兼容配置记录、管理机全局上限 `limits`，以及各版本 `backup.sh`/`restore.sh` 的存在、可用状态（`available`/`unavailable`）及原因。备份能力取决于已登记且安全的 `backup.sh`，无需模板单独配置；列表只读登记清单，执行前仍检查完整快照并验证远端脚本。 |
| `PUT /project-templates/{template_id}/backup-config` | 保留旧客户端兼容入口（按 `revision`）；新 WebUI 不提供此表单。历史环境变量白名单和容量/超时继续生效，仍拒绝高危环境变量和越过全局上限的模板限制；新模板默认使用系统上限，工作负载可覆写。新备份及脚本恢复固定使用服务器 root SSH 连接、自动提供 Compose 项目上下文；旧 `enabled`、`run_as`、`requires_running`、`container_access` 不再控制执行。实际脚本自行判断服务状态和执行 Docker 操作。旧绑定的已封存备份仅可依据原安全摘要核实/取回，不重新导出。变更后的旧恢复预览需重新绑定。 |

（旧版 `backup-definition` 三个端点及 `stackpier-backup.json` 解析接口已移除。）

#### 计划和批次

| 请求 | 结果及限制 |
| --- | --- |
| `GET /workloads/{id}/backup-options` | 已部署版、发布修订、`has_backup_script`、`has_restore_script`、`script_status` 脚本状态与原因、关联计划、最近保存与演练时间、不可用原因，并返回工作负载实际生效的 `effective_config`（压缩、缓存、容量、导出/归档超时）。草稿及不可核实实例不提供执行凭据。 |
| `GET /backup-plans`、`GET /backup-plans/{id}` | 按启用状态、来源服务器或工作负载过滤。显示实际部署版本、执行条件与计划范围变化、上次批次、未来三次触发时间 `next_runs` 及最近五条 `last_triggers`。每条记录含 `from_at/scheduled_at/status`（`accepted/missed/skipped_overlap`）。 |
| `POST /backup-plans`、`PUT /backup-plans/{id}` | 新建返回 `201` 停用草稿。完整替换按修订返回 `200`。复制计划使用新建。 |
| `POST /backup-plans/{id}/preview` | 请求 `action=enable/run/delete`，返回调度时区、成员顺序、计划范围变化、空间上界、归档范围、副本去向、明文风险、执行身份和影响。删除展示保留的记录及停止轮换的范围。 |
| `POST /backup-plans/{id}/enable`、`POST /backup-plans/{id}/disable` | 启用须交预览凭据和修订。停用只需修订，只停止将来的触发。 |
| `POST /backup-plans/{id}/run`、`POST /backup-plans/{id}/delete` | 凭据确认后立即运行返回批次；运行和删除均需 `revision`，删除另需 `confirm_name`，有在途批次时拒绝。只移除计划，保留业务备份和历史。 |
| `POST /workloads/{id}/backup-preview`、`POST /workloads/{id}/backups` | 预览该实例当前部署版与执行绑定摘要对应的明文保存范围，确认后创建无计划单项批次。禁止从客户端传命令、方法名、内容模式或任意输出路径。 |
| `GET /backup-batches`、`GET /backup-batches/{id}` | 列表按 `plan_id/workload_id/server_id/status`、时间范围筛选。详情含冻结成员、尝试、依赖、跳过原因、归档、副本、清理和通知。 |
| `POST /backup-batches/{id}/cancel` | `202` 记录取消请求，停止派发。显示仍在运行或待核实的项目，已保存结果不撤销。 |
| `POST /backup-batches/{id}/retry-preview`、`POST /backup-batches/{id}/retry` | 指定 `scope=items` 和 `item_ids`、`scope=copy` 和 `object_id/destination_id` 或 `scope=notification` 和 `event_id/destination_id`。成员重试返回新批次，复制或通知只返回新操作。展示待复用的成功前置证据，数据时间不同不得显示同批完整。 |
| `POST /backup-attempts/{id}/reconcile` | `202` 发起定向核实。查询原 `systemd-run` 瞬态单元与回执，已封存则续取并入库，不重跑脚本；无可靠结果时返回需现场核实的证据，不能强制标成功。 |
| `POST /backup-attempts/{id}/resolve-preview`、`POST /backup-attempts/{id}/resolve` | 对已核实原主机身份、瞬态单元已停止且无可取回封存归档的未决项，展示证据。提交 `confirm_id` 复述执行号，连同 `reason`、`revision` 和 `confirm_token`，仅可结为失败并释放占用。 |

**计划写入字段。** `name`、`schedule`（`cron/timezone/catch_up`）、`retry`（`max_retries` 默认 `0`，范围 `0` 至 `5`，`interval_sec` `30` 至 `3600`）、`retention`、`groups[]`、`rules[]`、`webhook_ids[]`。组含 `mode=serial/parallel`、`members[]`。成员含稳定 `member_id`、`workload_id`、`requires_success[]`、`on_failure=continue/stop` 和可选 `retention`（**移除 `method_id` 与 `content_mode`**）。同计划来源唯一，依赖只能指向之前组内已存在的成员。

`retention.mode` 为 `count`、`duration` 或 `calendar`，默认按 7 份。每条归档规则含 `rule_id`、`member_ids`、`compression=none/gzip`、`destination_ids` 和 `retention`。省略规则时默认全成员、本地、gzip。

**批次读模型。** 头部含 `id/plan_id/plan_revision/trigger/scheduled_at/status/started_at/finished_at` 和各状态数量。成员含来源 ID 与名称快照、模板版本、修订、`item_id`、`status`、`reason`、`blocked_by`、`attempts[]`、可空 `backup_id`。尝试展示 `attempt_id/task_id/systemd_unit/stage/bytes_done/bytes_total`、核实状态和重试时间。`action=backup` 仅由管理机派发，不开放通用 `actions/backup`。

#### 文件与保管

| 请求 | 结果及限制 |
| --- | --- |
| `GET /backup-storage`、`GET /backup-operations/{id}` | 库、目的地、挂载身份、剩余和保留空间、挂载状态。操作返回 `kind/status/stage`、进度、阻止原因和结果引用。 |
| `POST /backup-storage/reconcile-preview`、`POST /backup-storage/reconcile` | 预览指定已配置库的身份、日志进度与孤立对象。确认后异步核对索引，不能按外部清单直接启用计划或复用旧计划授权。 |
| `GET /workload-backups`、`GET /workload-backups/{id}` | 支持实例、服务器、模板、计划、批次、保护和状态过滤。列表可传入 `from`（RFC 3339）按保存时间下限过滤，包含该时间，分页前生效。返回来源、采集与保存时间、实际版本、大小、条目数、摘要、对象及副本、恢复依赖、文件校验和业务验证（**无 `method_id`/`format`/`content_mode`**）。 |
| `GET /workload-backups/{id}/events`、`POST /workload-backups/{id}/verify` | 分页查看脱敏审计。异步重读归档、核对摘要和可提取性，不启动应用，不改变业务验证结果。 |
| `PUT /workload-backups/{id}/protection` | `protected` 布尔值与修订。解除须显示影响并提交 `confirm=true`，不能解除任务引用。 |
| `POST /workload-backups/{id}/download-preview`、`POST /workload-backups/{id}/download` | 可指定 `object_id` 选择原件、归档或副本，并通过可选 `mode`（默认 `files`；新独立成员归档/副本支持 `archive_member`）区分业务文件下载与单成员归档直出。预览列出内容范围、明文风险及下述下载目标，经 `confirm_token` 确认后流式导出。无 `scope=package` 灾备包分支。 |
| `GET /backup-objects/{id}` | 查询归档组或外部副本对象详情，返回布局类型（`independent_members` / `combined_legacy`）、压缩方式、成员列表及各成员独立归档大小与 SHA-256。 |
| `POST /backup-objects/{id}/download-preview`、`POST /backup-objects/{id}/download` | 预览并经 `confirm_token` 确认后按整组流式打包导出为 `<archive_id>.tar`（`application/x-tar`）。独立成员归档直接顺序封装 `manifest.json`、`manifests/<backup_id>.json` 与已落盘的 `members/<backup_id>.tar[.gz]`，不解压、不二次 gzip、不落盘中间文件；兼容旧组合归档的整组流式导出。 |
| `POST /workload-backups/{id}/delete-preview`、`POST /workload-backups/{id}/delete` | 列出对象、所有引用、剩余副本、共享包及不可回收空间。手动删除需 `revision`、`confirm_token` 与复述备份 ID 的 `confirm_id`。受保护或被引用时拒绝。 |
| `POST /backup-plans/{id}/cleanup-preview`、`POST /backup-plans/{id}/cleanup` | 逐条展示保留原因、候选及估计释放量。确认后异步逐项复核，变化时缩小或停止。 |

**下载合同与归档布局。** 新版双盘/单盘统一采用恢复点目录布局（`format_version=4`、`layout=recovery_point_v4`）：`<YYYYMMDD_HHMMSS>/<member_dir>/` 下存放 `payload.tar.gz`（压缩开启，默认）或 `payload.tar`（压缩关闭）、`manifest.json` 及 `SHA256SUMS`，顶层存放恢复点 `manifest.json`。双盘模式先流式直写独立备份目录再原字节复制回主备份目录（零二次压缩、SHA-256 完全一致）；独立盘仅保留每工作负载最新一份双盘均有效的恢复点，主盘按计划及工作负载覆盖策略保留历史。同时兼容旧版独立成员归档（`format_version=3`、`layout=independent_members`）和旧版组合归档（`format_version=1/2`、`layout=combined_legacy`）的查询、校验、恢复、复制与下载。

**双盘存储与工作负载备份配置接口。**
- `POST /backup-storage/inspect-paths`：无副作用检测 `workload_backup_dir` 与可选 `backup_independent_dir` 的挂载点、可用空间、物理盘及同盘性能风险（`same_physical_disk: "yes" | "no" | "unknown" | "n/a"`；同物理盘仅警告不拦截）。 `filesystem` 保留文件系统标识（如 major:minor），新增可选字段 `filesystem_type` 表示实际类型（如 `xfs` / `ext4`）；无法确认时省略。
- `GET /backup-batches` / `GET /backup-batches/{id}`：排队状态的 `storage_mode` 返回当前存储配置，启动时记录实际模式，不将尚未开始的双盘任务误标为单盘。
- `POST /backup-storage/migrate-preview`、`POST /backup-storage/migrate`：受控将主库或独立目录逐文件 SHA-256 校验复制到空目标目录（禁止覆盖、不先删源）。
- `POST /backup-storage/legacy-convert-preview`：分析既有 `backup_destinations` 与多规则计划并给出 `none` / `auto_single` / `manual_select` 转换建议。
- `GET /workloads/{id}/backup-config`、`PUT /workloads/{id}/backup-config`（带 `Idempotency-Key` 与乐观锁 `revision`）：管理工作负载级 `compression`（`gzip` | `none`）、`cache_enabled`、`max_bytes`（`0`=继承，支持超普通默认上限至 64 TiB）、`export_timeout_sec` 与 `archive_timeout_sec`。
- 服务器接口（`POST /servers`、`PATCH /servers/{id}`、`GET /servers`）支持可选 `backup_cache_root`（安全绝对路径且不与 `managed_root` 重叠）与 `backup_local_stream`（默认 `false`）。

控制台原生下载：持 Bearer 凭据调用 `POST /workload-backups/{id}/download-ticket` 或 `POST /backup-objects/{id}/download-ticket`，JSON 输入与对应正式下载接口完全相同（含 `confirm_token` 和适用的对象/模式）。受理后返回 `ticket`、`expires_in=60`，不向 JS 返回文件正文。浏览器将 `ticket` 作为唯一表单字段，以 `application/x-www-form-urlencoded` 同源 POST 到 `/api/v1/backup-native-download`；不传主密钥、不使用 URL 查询。票据仅保存在进程内、60 秒过期、只能消费一次，绑定原下载路径和请求正文；服务重启后失效。执行时仍复核原确认范围、幂等请求及内容摘要，向浏览器直接输出附件；错误或截断不标记为成功。旧 Bearer + JSON 下载 API 保留供机器调用。下载进度、取消和中断由浏览器负责。

`download-preview` 的 `scope` 返回 `download_filename`、`download_format`（`raw` / `tar_gz` / `tar`）、`download_mode`（单备份接口为 `files` / `archive_member`）及可选 `download_size_bytes`（仅已知精确字节长度的单文件或独立归档成员）。这些字段与已选对象、备份及清单摘要共同绑定确认凭据，正式下载复核。 独立布局的预览和执行均核对组目录声明的精确文件集合及类型，以及所选成员原始清单的大小、摘要与身份；单成员操作只枚举目录元数据，不读取其他成员的清单或压缩正文。整组下载和复制则核对全部成员原始清单，复制同时在源目录验证布局，拒绝缺失、混合或额外未声明文件。预览发现异常时返回 `source_unverified` 阻塞项且不签发凭据，执行复核失败返回 `BACKUP_INCOMPATIBLE`。

| 场景与内容 | 文件名 | 类型与长度 |
| --- | --- | --- |
| `mode=files` 且清单仅含一个普通文件 | 安全原始 basename（含中文/空格） | `application/octet-stream`，精确 `Content-Length`，原字节 |
| `mode=files` 且多条目或含目录 | `<backup_id>.tar.gz` | `application/gzip`，不预设 `Content-Length`，流式 TAR→gzip |
| `mode=archive_member`（独立成员归档/副本） | `<workload>-<short_id>.tar.gz` 或 `.tar` | `application/gzip` 或 `application/x-tar`，精确 `Content-Length`，原字节直出不重压 |
| 整组下载 `POST /backup-objects/{id}/download` | `<archive_id>.tar` | `application/x-tar`，不预设 `Content-Length`，流式外层 TAR |

附件响应使用标准 `Content-Disposition` 文件名编码（含 RFC 5987 UTF-8 文件名，拒绝路径分隔符和控制字符）、`no-store`、`nosniff`，不设置 `Content-Encoding`。主库、独立成员归档与旧组合归档均按流式输出，不落全量解压文件或中间 TAR/Gzip；单成员下载/校验/恢复仅读取目标成员不扫描无关成员，旧组合归档仍核对完整压缩摘要、成员清单、顺序、长度、逐文件摘要和归档结尾。响应前错误使用标准 JSON；响应开始后读取/校验/写入失败或取消则中止 HTTP 流、记 `download/failed`、释放引用，不拼接 JSON 或标记请求完成；重新预览可重试。

**导入。** `POST /backup-imports/preview` 提交 `template_id`、`version`、来源说明 `source`、可空数据时间 `data_at` 和文件树 `entries`（**移除 `format_id`/`format_version`**）。每项为规范相对路径、类型、长度及可选摘要。WebUI 对每个普通文件声明 SHA-256，并在创建会话和续传前分块复核完整源清单（包括已接收条目）；缺少原始声明或摘要不符的旧会话不得由 WebUI 续传，保留暂存，由用户明确重建或取消。通过后 `POST /backup-imports` 创建会话，`PUT /backup-imports/{id}/files/{index}` 流式上传，`GET /backup-imports/{id}` 查进度（会话包含 `template_id`、`version`、可选 `source` / `data_at`、有效期；文件项同时返回原始 `declared_sha256` [若曾声明]、`sha256` [已接收摘要或未收声明] 及 `received`），`POST /backup-imports/{id}/commit` 异步校验封存，`DELETE /backup-imports/{id}` 取消未提交会话。24 小时无进度清理未提交暂存。

**下载边界。** 响应设置 `Content-Disposition: attachment`、`Cache-Control: no-store` 和 `X-Content-Type-Options: nosniff`。禁止将主密钥放入 URL。

#### 新建与恢复

1. `GET /workload-backups/{id}/restore-options` 返回原模板与版本、可用完整快照候选、推荐理由，以及各候选版本的 `script_status`（`available`/`disabled`/`unavailable`）、`supports_script_restore`/`supports_extract_restore` 与允许的恢复模式（`script` / `extract`）。原版不在时禁止默认改选。（移除旧 `restore_profiles`、`template-preview` 和 `recover-template` 端点。）
2. `POST /workloads` 增加可选 `initial_backup`：`{backup_id, target_version, restore_mode: "script" | "extract", extract_subdir?: string}`（移除 `restore_profile_id` 与 `config_source=disaster`）。`restore_mode="script"` 要求所选模板版本存在安全的 `restore.sh`、模板备份配置启用且完整快照校验成功；`restore_mode="extract"` 仅在显式提供不存在的相对子目录名 `extract_subdir`（禁 `..` 与绝对路径）时允许。`PATCH /workloads/{id}` 仅未触及远端的草稿可替换，`clear_initial_backup=true` 显式解除。
3. 沿用 `POST /workloads/{id}/deploy-preview`，额外返回 `restore` 区块，按四步顺序（部署模板文件不启动 → 上传并校验备份 → 执行 `restore.sh` 或安全解压至 `extract_subdir` → 成功后启动服务）展示范围、摘要、权限（`run_as` / `container_access` 或解压属主与 `0700` 去执行位）、跨环境风险与容量。既有 `actions/deploy` 仍只收 `deploy_token`。部署可能影响计划执行条件时返回 `backup_impact.affected_plans` 和 `plans[]`，不阻止一般部署。
4. `GET /workloads/{id}/restore` 显示 `phase`（`bound/deploying_files/uploading/restoring/publish_intent/consumed/failed/needs_review/abandoned`）、`restore_mode`、`extract_subdir`、`systemd_unit`、业务验证状态。`POST /workloads/{id}/restore/reconcile` 只核实现有现场，禁止自动重跑。`POST /workloads/{id}/restore/verification` 提交 `revision`、`passed`、`checks` 与可选脱敏备注 `note`。（移除旧 MySQL 专用 `POST /workloads/{id}/restore/cleanup-preview` 与 `cleanup` 端点。）
5. 删除模板和彻底删除服务器的原预览增加 `backup_impact`。保留无请求体的 `POST /project-templates/{id}/cleanup-preview` 和 `POST /workloads/{id}/remove-preview`。原服务器已销毁确认流程允许提交 `confirm_abandon_backups=true` 放弃无法取回的暂存。
6. 沿用 §4.8 的快照列表及手动回滚入口。首次 M7 业务写入后，针对不兼容旧快照返回 `can_restore=false` 和 `reason=backup_generation_unsupported`，直接请求返回 `409 CONFLICT`。

#### 错误与前端行为

模板配置启用且已部署版本校验通过后无需人工批准。单实例备份预览在 `blockers` 中给出不可执行原因且不签发确认令牌。旧确认与恢复绑定的摘要变化返回 `preview_stale`；计划的源身份或目的地策略变化返回 `plan_scope_changed`。备份任务异步执行，受理后发现空产物时，在 `GET /backup-batches/{id}` 的 `items[].reason` 和对应 `attempts[].reason` 中返回 `empty_backup`。

| 状态 | `error.code` 与 `details.reason` | 处置 |
| --- | --- | --- |
| `400`、`401`、`404`、`413` | 沿用参数校验、未授权、资源不存在及超限错误；`env_forbidden` 标记命中高危环境变量黑名单。 | 修正输入、重新认证或缩小上传/归档范围。 |
| `409` | `CONFLICT`，原因 `backup_legacy_frozen`、`preview_stale`、`revision_changed`、`request_mismatch`、`plan_scope_changed`、`config_disabled`、`backup_in_use`、`backup_protected`、`restore_consumed`、`result_unknown`。仍优先使用 `WORKLOAD_BUSY` 和 `SSH_HOSTKEY_MISMATCH`。 | 冻结态引导导出并显式切换；计划范围变化引导重新确认计划；其余刷新、重新预览或核实原操作。 |
| `422` | `BACKUP_INCOMPATIBLE`，原因 `script_missing`、`empty_backup`、`snapshot_missing`、`unsafe_target`、`source_unverified`。 | 补齐 `backup.sh`/`restore.sh`、排查空产物、选择合法空相对子目录或可用快照。 |
| `503` | `BACKUP_UNAVAILABLE`，原因 `store_unavailable`、`mount_changed`、`insufficient_space`、`reconciliation_required`。 | 核实指定库、挂载或空间，检查通过后再预览。 |

校验错误沿用现有封包。预览里的阻止项复用上述原因。异步受理后的失败只更新资源状态，客户端不能将 `202` 当成已保存或已恢复。未知原因保留安全提示和操作 ID，不解析文案自动重试。

### 4.10 M8 证书管理接口

对应[产品 §4.10](../product/product-design.md#410-m8-证书管理)、[执行与恢复 §9.4](../architecture/architecture-design.md#94-m8-证书管理)及[数据模型 §5.5](data-model-spec.md#55-m8-证书与凭据)。路径省略 `/api/v1`，包括文件下载在内均执行 §2 鉴权。下文 `{id}` 为相应资源 ID，版本必须属于路径中的证书。本节只处理管理机证书。可选服务器同步见 [§4.12](#412-m9-服务器证书同步)，不提供工作负载绑定、服务重载或通用 DNS 写入端点。

#### 受理、预览与查询

- 使用 §1 严格 JSON、字段及时间规则。查询和修改默认返回 `200` 与 §3 封包，新建同步资源返回 `201`。证书、版本、执行列表按创建时间及 ID 倒序，沿用 §4.9 的 `limit`、`offset` 和过滤后 `meta.total`。其余集合返回全部，Zone 查询须读完上游分页。
- 变更请求使用 §4.9 的 `Idempotency-Key`（UUID）及去重规则，请求摘要不得泄露敏感输入。修改已有资源须提供 `revision`，无正文的删除用同名查询参数。相同请求重试返回原受理结果，不重复建单、创建 TXT 或发布。断线后 `GET /certificate-requests/{key}` 查原 `status`、`resource_id` 与 `run_id`，无受理证据时 `status=0`，不得自动重放。
- 下表标注「预览」的操作先向同路径追加 `/preview` 发只读 POST，提交同一业务输入，不带确认凭据。按 §4.9 返回 `scope`、`warnings[]`、`blockers[]`、`expires_at` 及无阻止项时有效 10 分钟的 `confirm_token`。预览可查 Zone、解析材料，禁止写 DNS、下单或发布。确认时重提交输入和凭据，绑定修订、环境、域名、Zone、目录身份、材料摘要、版本及受影响范围。导入预览不保留明文请求。冲突须重新预览。
- 标注「异步」的操作持久受理后返回 `202` 和 `run_id`、相应的 `resource_id`，关闭页面不取消。证书首次申请和导入返回已分配的证书 ID。执行结果以 `GET /certificate-runs/{id}` 为准，不能把受理、签发、发布和 DNS 清理视作同一结果。执行记录独立于 `/tasks`。
- Token、导入私钥仅允许作为写入字段，经可信加密通道提交。不返回私钥、Token、密文、挑战正文、原始供应商响应、订单密钥路径或密钥包。响应、预览和执行错误只包含展示所需的脱敏字段。资源详情及下载使用 `Cache-Control: no-store`。

#### 凭据、账户与全局设置

| 方法与路径 | 输入与结果 |
| --- | --- |
| GET、POST `/cloudflare/credentials` | 列表或登记。写入 `name`、`api_token`，可选 `enabled`、`note`。返回 ID、名称、备注、启用状态、修订、最近验证时间与结果及引用数量 |
| GET、PATCH、DELETE `/cloudflare/credentials/{id}` | 详情含引用列表。局部更新省略 Token 表示保留，提供非空值则轮换并重新核实原绑定。被引用或有待清理记录时拒绝删除 |
| POST `/cloudflare/credentials/{id}/verify`、GET `/cloudflare/credentials/{id}/zones` | 验证凭据，或列出可见 Zone 的 `id`、`name`、`status` 与只读 `name_servers`。单独报告有效性、可见性、写权限是否已确认，不通过创建测试记录预检 |
| GET、POST `/certificate-accounts` | 列表或异步注册。输入 `name`、`email`、`environment`、已确认的 `terms_url`。返回账户摘要含环境、邮箱、条款地址与确认时间、状态、修订、引用数 |
| GET `/certificate-accounts/terms?environment=…` | 从预设 CA 环境取得当前条款地址。仅 `production` 和隔离实例的 `staging`，不得由客户端指定 CA 服务地址 |
| GET、PATCH、DELETE `/certificate-accounts/{id}` | 详情含引用。修改名称、邮箱或停用状态，需联系 CA 的更新异步执行。禁止更换环境，引用或订单未解除时禁止删除 |
| GET、PUT `/certificate-settings` | 全局 `check_time`（上海时间 `HH:mm`）、`webhook_ids[]` 与修订。只可引用管理机已登记目的地。只读返回 `available_webhook_ids[]`、`publish_supported` 和 `reason`。受限原因为 `publish_unsupported`、`key_unavailable` 或 `public_roots_unavailable` |

#### 证书、版本和执行

**申请字段。** `name`、`primary_domain`、`additional_domains[]`、可选 `directory_name`、`key_algorithm`（`ec_p256` 或 `rsa_2048`）、`account_id`、`default_credential_id`、按 Zone 覆盖的 `dns_bindings[]`（`zone_id`、`credential_id`）、`auto_renew`、`renew_before_days`（正整数）。使用产品默认值。预览列出规范域名、每项解析的 Zone、凭据 ID、预检结果与最终路径。不可输入文件或目录绝对路径。

**导入字段。** 首次导入指定名称和可选目录名。材料为 `fullchain_pem` 或同时提供 `cert_pem`、`chain_pem`，二选一，另附 `private_key_pem`。沿用 §1 请求体限制。预览展示解析结果和差异，既有证书不允许改目录。不得在 URL、确认凭据或浏览器持久存储中携带材料。

| 方法与路径 | 输入与结果 |
| --- | --- |
| GET `/certificates` | `q` 搜索名称或域名，支持 `source`、`validity`、`needs_attention`。返回证书摘要，`meta.summary` 含过滤后分页前的总数、即将过期、已过期、异常数量，允许重叠 |
| POST `/certificates`、POST `/certificates/import` | 首次申请或导入（均预览、异步）。申请预览路径为 `/certificates/preview` |
| GET `/certificates/{id}` | 摘要及配置、实际当前版本、目录及四个文件的绝对路径、DNS 绑定、策略、下次检查与续签窗口、最近执行及异常 |
| POST `/certificates/{id}/configure` | 预览。修改显示名、期望域名、算法、账户、凭据绑定、开关或提前量，亦用于导入后转为 ACME 管理。省略字段保留，目录名不可改。返回新修订，不改变当前文件 |
| POST `/certificates/{id}/check`、POST `/certificates/{id}/renew` | 异步立即检查、异步强制续签。强制续签需预览，不改变自动续签开关 |
| POST `/certificates/{id}/import`、POST `/certificates/{id}/restore` | 预览、异步。前者导入新材料，后者指定 `version_id`，预览提示恢复后暂停自动续签 |
| GET `/certificates/{id}/versions`、GET `/certificates/{id}/versions/{version_id}` | 版本列表、详情，含保护原因与可恢复性 |
| GET `/certificates/{id}/versions/{version_id}/fullchain` | 仅下载公开链。成功返回 `200 application/x-pem-file` 附件 `fullchain.pem`，不带 JSON 封包。错误仍用 §3 |
| POST `/certificates/{id}/versions/{version_id}/delete` | 预览、异步。复核版本归属与保护引用后清理 |
| POST `/certificates/{id}/delete` | 预览、异步彻底删除。预览列出完整目录、版本和材料范围、未决项及外部依赖不可见警告。确认时另传 `confirm_directory_name` 精确匹配完整目录名。无仅移除管理或吊销模式 |
| GET `/certificate-runs`、GET `/certificate-runs/{id}` | 按 `certificate_id`、`action`、`status`、`from`、`to` 筛选或读取执行详情 |
| POST `/certificate-runs/{id}/retry`、POST `/certificate-runs/{id}/reconcile` | 异步，均传执行 `revision`。重试须从 `retryable_stages` 指定 `stage`。核实仅限 `needs_review`，可省略 `stage` 或指定原阶段。先查原订单、记录或发布证据。不得借重试改域名或重复签发，以 `run_id` 返回关联尝试 |

**响应字段**

- 证书摘要含 `id/name/revision/directory_name/source/primary_domain/additional_domains/current_version_id/not_after/validity/directory_state/renewal_state/cleanup_state/last_run_id/needs_attention`。
- 详情增加 `paths`（`directory/cert/chain/fullchain/private_key` 均仅为路径）、`current_version`、`dns_bindings`、`account_id`、`key_algorithm`、`auto_renew`、`renew_before_days`、`next_check_at`、`renew_at`。无版本或无计划时相应引用、时间为 `null`。
- 版本含 `id/number/source/domains/serial/fingerprint_sha256/issuer/key_algorithm/not_before/not_after/created_at/protected_reasons/can_restore`。
- 执行含 `id/revision/action/trigger/status/stage/certificate_id/account_id/parent_run_id/before_version_id/after_version_id/started_at/ended_at/next_retry_at/reason/retryable_stages` 及按域名列出的 `stages`。`cleanup_state` 和 `notification_state` 分别表示清理与通知状态。状态值见[数据模型 §5.5](data-model-spec.md#55-m8-证书与凭据)。

DNS 生效等待结束时，按最后一次检查区分查询超时 `dns_query_timeout`、其他查询失败 `dns_query_failed`、未确认全部 TXT（含无记录）`dns_timeout`。三者沿用原有重试策略，历史 `dns_timeout` 不追溯细分。运行中的原订单或其重试持有的临时 TXT 不单独触发 `needs_attention`，清理待核实和遗留待清理记录仍告警。

**失败语义。** 资源缺失、越权跨证书引用、输入不合法、超限分别按 §3 返回 404、404、400、413。修订、预览、幂等键、目录、占用或保护冲突用 `409 CONFLICT` 和 `reason`，有在途执行时带 `active_run_id`。同步材料校验、上游查询及本地能力错误见 §3.3。异步失败在执行详情区分 `credential_denied`、`dns_timeout`、`ca_rejected`、`invalid_material`、`path_conflict`、`publish_failed`、`cleanup_failed`、`outcome_unknown` 等原因，未知结果只能核实。平台快照沿用 §4.8 的 `can_restore`、`reason`，证书状态不兼容或无法核实时以 `certificate_snapshot_invalid` 阻止恢复。

---

### 4.11 系统设置接口

以下接口均要求主密钥，路径相对 `/api/v1`，沿用 §3 封包。用于从控制台读取并修改 `config.json` 中的受管系统配置，免去手工编辑文件。

| 方法与路径 | 成功响应 data |
| --- | --- |
| GET `/system/settings` | 200，返回配置路径、运行模式与权限能力、只读字段、可编辑字段当前磁盘值、`revision`、`restart_required`、`pending_fields`、`master_key_configured`、`master_key_changed_pending`、`last_operation` 与默认值说明。绝不返回 `master_key` 明文。 |
| PUT `/system/settings` | 接收 `{"revision":"...","restart":false\|true,"settings":{...}}`。仅修改非密钥可编辑字段（拒绝 `master_key`、`data_dir`、`db_path`）。`restart=false` 返回 200 及最新状态；`restart=true` 返回 202 及重启受理状态。 |
| POST `/system/settings/master-key` | 独立更换访问密钥，接收 `{"revision":"...","new_master_key":"...","restart":false\|true}`。`new_master_key` 去首尾空白后至少 16 个 Unicode 码点且不含空白或控制字符。响应与日志均不回显明文密钥。仅保存返回 200，保存并重启返回 202。 |
| POST `/system/settings/restart` | 空正文，仅在支持在线重启的托管安装模式下可用。校验当前磁盘 `config.json` 后重启服务并执行健康与鉴权检查，返回 202。 |

**字段范围与权限模型。**
- 只读展示：`config_path`、`data_dir`、`data_dir_resolved`、`db_path`、`db_path_resolved`。`PUT /system/settings` 不接受修改 `data_dir`、`db_path` 或 `master_key`。
- 可编辑字段：`listen_addr`、`artifact_dir`、`workload_backup_dir`、`max_artifact_size_bytes`、`monitor_default_interval_sec`、`monitor_retention_days`、`probe_timeout_sec`、`deploy_timeout_sec`、`compose_wait_timeout_sec`、`task_max_concurrency`、`task_output_max_bytes`、`backup_limits`、`backup_destinations`、`backup_webhooks`。所有校验规则与[数据模型 §1.1](data-model-spec.md#11-配置字段)及证书目录隔离一致。
- 运行模式：`mode` 为 `managed`（Linux 官方安装目录 `/opt/stackpier-server`，通过 `update.sock` 由 root 侧更新服务写入 `0640 root:stackpier` 并支持安全重启与失败自动回滚）或 `standalone`（独立运行，直接原子写入 `config.json`，`can_restart=false`，需手动重启服务生效）。若旧版更新服务不支持配置写入或文件不可写，则 `can_write=false` 并返回 `readonly_reason`。
- 并发与冲突：所有写操作均携带读取到的 `revision`（当前磁盘配置规范摘要），不匹配返回 `409 CONFLICT`（`details.reason="revision_changed"`）。触发重启前须满足空闲检查（无在途任务、模板操作、服务器删除、业务备份或证书执行），忙碌或系统更新进行中返回 `409 CONFLICT`。
- 重启与自动回滚：托管安装模式触发重启时，`last_operation` 记录 `action`（`apply_config` / `restart`）、`status`（`restarting` / `succeeded` / `rolled_back` / `failed`）、`updated_at` 与脱敏 `message`。重启后 30 秒内未通过健康与鉴权检查时，更新服务自动恢复原 `config.json` 并重新拉起原服务。

---

### 4.12 M9 服务器证书同步

路径省略 `/api/v1`。继承 §1–3 与 §4.10 的鉴权、严格 JSON、禁止缓存、时间、UUID 幂等键和预览确认规则。下表 `C` 表示 `/certificates/{id}/sync-targets`，`T` 表示 `C/{target_id}`。只在管理机保存关系，关系查询不发起 SSH。

| 接口 | 请求与行为 | 结果 |
| --- | --- | --- |
| `GET C`、`GET /servers/{id}/certificate-sync-targets` | 按证书或服务器列出全部关系，按服务器名、证书名、关系 ID 排序 | 200，关系数组 |
| `POST C` | 预览后批量添加。`{revision,server_ids,auto_sync,sync_now}`，证书修订、非空去重 ID 数组和两个必填布尔值 | 201，`{targets,items}` |
| `PATCH T` | `{revision,auto_sync}`，仅修改关系的自动开关，开启需预览确认 | 200，更新后关系 |
| `DELETE T?revision=…` | 确认保留副本后解除。未决另须 `acknowledge_unknown=true` | 200，`{deleted:true}` |
| `POST T/sync` | `{revision,version_id}`，同步当前版本。重试另带 `retry_of` 关联原失败任务 | 202，`{task_id}` |
| `POST C/sync` | 预览后全部同步。`{revision,version_id}`，证书修订与当前版本 ID | 202，`{items}`，无可受理项在预览时阻止 |
| `POST T/reconcile` | `{revision}`，针对未决结果按原目标只读核实 | 202，`{task_id}` |
| `GET /certificate-sync-requests/{key}` | 断线查原受理结果。无记录返回 `{status:0}` | 200，`{status,data}`，data 为原业务回执，无记录时省略 |

**确认和范围。** 预览为对应路径加 `/preview` 的 POST，不带确认字段。提交时附 `confirm_token`，绑定操作、原输入、证书及当前发布标识、各目标身份、关系修订、开关及跳过集合。预览 `scope` 返回 `certificate_id,version_id,targets[]`，各项含 `server_id,server_name,host_key_fingerprint,directory,auto_sync` 及适用的 `target_id,reason`，不传材料。批量添加中任一目标重复、身份未确认或无发布版本却要求立即同步时整批拒绝，不留部分关系。多台受理在本地一次提交，远端逐台结算。批量 `items[]` 每项含 `server_id,target_id` 和 `task_id` 或跳过 `reason`（`disabled/busy/needs_review/not_requested`）。立即同步与单台手动同步不受自动开关限制。每次写请求（预览除外）独立使用 `Idempotency-Key`，回执和任务不得因刷新重复创建。

**关系字段。** `id, revision, certificate_id, certificate_name, server_id, server_name, directory, auto_sync, current_version_id, not_after, verified_version_id, verified_at, state, last_task_id, last_attempt_at, reason`。无版本、时间、任务或原因时对应值为 null。`directory` 为只读绝对路径，`not_after` 属于管理机当前版本。`reason=authorization_frozen` 时提示解除并重新添加。枚举见[数据 §5.6](data-model-spec.md#56-m9-服务器证书同步)。沿用 `GET /tasks` 及详情，`action=certificate_sync`、`workload_id=null`。详情增加 `certificate_sync` 对象，返回该节任务的业务标识、版本、阶段、结果、通知状态及脱敏原因，禁止返回内部校验清单或原始 SSH 输出。

**错误。** 非法输入 400；不存在或跨证书、跨关系引用 404。409 `CONFLICT` 按 `details.reason` 区分 `revision_changed/version_changed/preview_changed/preview_expired/target_exists/no_current_version/no_eligible_targets/identity_changed/busy/needs_review/sync_targets_exist`。忙时附 `active_task_id`（若有）。存在关系时证书彻底删除、两种整机删除及端点身份变更均须阻止。预览返回 200，列入 `blockers` 且不发确认凭据，提交返回 409。均附 `target_ids`。恢复后冻结的关系须解除再重新添加。异步失败只查任务，不得重发本地签发或工作负载动作。

---

### 4.13 M10 Cloudflare DNS 管理接口

路径省略 `/api/v1`。继承 §1–3 的主密钥鉴权、严格 JSON 解码、统一封包、上海时区时间与 `Cache-Control: no-store`。凭据管理与可见 Zone 列表直接复用 §4.10 的 `/cloudflare/credentials` 与 `/cloudflare/credentials/{id}/zones`。下表 `Z` 表示 `/cloudflare/credentials/{id}/zones/{zone_id}`，`R` 表示 `Z/records`。所有接口均实时直连 Cloudflare，无本地记录缓存或异步任务队列。

| 方法与路径 | 查询参数 / 请求体 | 成功响应 |
| --- | --- | --- |
| `GET R` | 可选 `type`（大写记录类型，如 `A`、`TXT`）、`q`（按名称、内容、备注不区分大小写子串匹配） | `200`，`data` 为 DNS 记录数组，`meta` 含 `total`、`zone`（`id`、`name`、`status`、`name_servers`） |
| `POST R` | JSON 记录创建输入（见下表） | `201`，`data` 为新建的 DNS 记录对象 |
| `PATCH R/{record_id}` | JSON 记录更新输入：支持全字段更新或仅含 `proxied`（行内快捷切换代理）；可选 `expected_modified_on` 乐观并发保护 | `200`，`data` 为更新后的 DNS 记录对象 |
| `DELETE R/{record_id}` | 可选查询参数 `expected_modified_on`（RFC 3339 时间字符串） | `200`，`{"data": {"deleted": true}}` |

**响应记录对象（`DNSRecord`）**

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| `id` | `string` | Cloudflare DNS 记录 ID |
| `zone_id` | `string` | 所属 Zone ID |
| `zone_name` | `string` | 所属 Zone 域名（小写无末尾根点） |
| `type` | `string` | 记录类型（如 `A`、`AAAA`、`CNAME`、`TXT`、`MX`、`NS`、`CAA`、`SRV` 或其他既有类型） |
| `name` | `string` | 规范化完整记录名（小写无末尾根点，如 `example.com`、`www.example.com`） |
| `content` | `string` | 展示与常规类型使用的记录内容 |
| `ttl` | `int` | TTL 秒数，`1` 表示自动 |
| `proxied` | `bool` | 是否启用 Cloudflare 代理 |
| `proxiable` | `bool` | Cloudflare 是否允许代理该记录 |
| `priority` | `int \| null` | `MX` 优先级（0–65535）；非适用类型省略或为 `null` |
| `data` | `object \| null` | 结构化数据：`CAA` 为 `{flags, tag, value}`，`SRV` 为 `{priority, weight, port, target}`；其余类型省略或为 `null` |
| `comment` | `string` | 备注（可为空字符串） |
| `editable` | `bool` | 类型属于首期可编辑集合（`A/AAAA/CNAME/TXT/MX/NS/CAA/SRV`）且未受保护时为 `true` |
| `protected` | `bool` | 是否受本地保护（如正在进行证书 DNS-01 验证的记录） |
| `protected_reason` | `string` | 受保护原因（如 `acme_challenge_active`），无保护时省略 |
| `created_on` | `string \| null` | 创建时间（上海时区 RFC 3339） |
| `modified_on` | `string \| null` | 最近修改时间（上海时区 RFC 3339），保留上游小数秒。更新和删除时按原值回传 `expected_modified_on`，时间点不一致时返回 409 |

**可编辑记录输入与校验规则**

- **支持创建与编辑的 8 种类型**：`A`、`AAAA`、`CNAME`、`TXT`、`MX`、`NS`、`CAA`、`SRV`。对其他既有类型（`editable=false`）发起 `PATCH` 或 `DELETE` 一律返回 `400 VALIDATION_ERROR`（`details.reason = "unsupported_record_type"`），禁止改写或误删非支持结构化记录。
- **`name`**：必填。允许 `@`（表示 Zone 根域）、相对子域名（自动追加 `.<zone_name>`）或已归属当前 Zone 的 FQDN（允许末尾根点并自动去除）；拒绝空值、空白、越出当前 Zone 的其他域名或非法字符。
- **`ttl`**：`1`（自动）或 `60`–`86400` 整数（创建省略时默认 `1`）；当 `proxied=true` 时服务端强制规范为 `1`。
- **`proxied`**：仅允许在 `A`、`AAAA`、`CNAME` 类型设为 `true`；对 `TXT`/`MX`/`NS`/`CAA`/`SRV` 提交 `proxied=true`，或对 Cloudflare 标记 `proxiable=false` 的记录开启代理，返回 `400 VALIDATION_ERROR`（`details.reason = "not_proxiable"`）。
- **类型专属字段**：
  - `A`：必填合法 IPv4 地址；`AAAA`：必填合法 IPv6 地址；
  - `CNAME`、`NS`：必填非空主机名（拒绝 IP 与非法空白）；
  - `TXT`：必填非空文本内容（单条不超过 2048 字节）；
  - `MX`：必填非空邮件主机名 `content` 与整数 `priority`（`0`–`65535`）；
  - `CAA`：必填 `data` 对象，含 `flags`（`0`–`255`）、非空 `tag`（如 `issue`、`issuewild`、`iodef`）与 `value`；
  - `SRV`：必填 `data` 对象，含 `priority`（`0`–`65535`）、`weight`（`0`–`65535`）、`port`（`0`–`65535`）与非空 `target`。
- **`PATCH` 两种调用形态**：
  1. **行内快捷代理切换**：仅提交 `{"proxied": true|false}`（可附 `expected_modified_on`），服务端先回读记录核验类型、`proxiable` 与保护状态，保留原 `name`/`content`/`comment`，开启代理时 `ttl=1`。
  2. **完整记录编辑**：可更新 `name`、`content`、`ttl`、`proxied`、`priority`、`data`、`comment`（不允许跨类型更改 `type`；若传入 `type` 须与原记录一致，否则返回 `400 VALIDATION_ERROR`）。
- **快捷 IP 填充来源**：控制台复用既有 `GET /api/v1/servers` 获取已登记服务器列表及其 `host` 字段，仅在前端筛选合法 IPv4 / IPv6 地址供 `A` / `AAAA` 表单快速填入，后端不新增服务器-DNS 绑定接口。

**错误与安全语义**

- `400 VALIDATION_ERROR`：未知查询参数、非法 `zone_id`/`record_id`、非法记录类型或字段值、`not_proxiable`、`unsupported_record_type`、`type_immutable`；上游因参数规则拒绝时返回 `details.reason = "provider_rejected"`。
- `404 NOT_FOUND`：凭据不存在、Zone 对该凭据不可见或不存在、记录不存在。
- `409 CONFLICT`：`details.reason` 区分 `acme_challenge_active`（活跃证书 DNS-01 验证 TXT 禁止改删）、`record_changed`（`expected_modified_on` 与 Cloudflare 当前记录不一致）、`record_conflict`（Cloudflare 报告重复记录或同名 CNAME 冲突）、`system_busy`（系统更新或回滚期间暂停写入）。
- `429 RATE_LIMITED`：Cloudflare 限流，`details` 含 `provider: "cloudflare"` 及可选 `retry_after`（RFC 3339 时间字符串）。
- `502 CLOUDFLARE_API_FAILED`：`details` 含 `provider: "cloudflare"` 与 `reason`（`credential_denied` 表示凭据停用或缺少 Zone/DNS 权限；`provider_unavailable` 表示上游不可达、超时或异常响应）。
- `503 CERTIFICATE_UNAVAILABLE`：本地密钥不可用导致凭据无法解密（`details.reason = "key_unavailable"`）。
- 所有错误与响应均不得透传 API Token、密文或 Cloudflare 原始错误文本。

---

## 5. 待评审事项

系统更新、更新服务自更新与本机备份管理已确认，见 §4.8。

当前一期（`P0`）HTTP API 协议与错误码规范待评审事项已全部确认并整合至上述对应章节。

M6 HTTP API 待评审事项已全部确认，见 [§4.7](#47-m6-接口协议)。

M7 备份管理接口及确认范围已确定，见 [§4.9](#49-m7-备份管理接口)。

M8 证书管理接口范围已确认，见 [§4.10](#410-m8-证书管理接口)。

M9 同步接口见 [§4.12](#412-m9-服务器证书同步)。

M10 Cloudflare DNS 管理接口已确认，见 [§4.13](#413-m10-cloudflare-dns-管理接口)。


**root SSH 连接变更（#28）**：创建和修改用户名必须是 root；旧客户端的 `use_sudo=false` 可被忽略，`true` 返回 400 VALIDATION_ERROR（root_required）。旧非 root 记录 status=root_required；更改原记录时必须提交新 root 凭据并核验实际 UID、保留端点和主机指纹；未迁移禁止执行远端操作。

## 服务器文件管理

管理员 POST `/api/v1/servers/{id}/files/{action}`，无查询参数，响应不缓存。JSON 请求用绝对 path，禁止 NUL、相对路径、点段。resolve 用 workload_id 返回所属实例 path。list 返回 path、entries（name、kind、size、mtime、mode、uid、gid、risk、version、可选 target）和分页信息。stat 返回单项。read 返回 text、version。download 使用附件流。

prepare 接收 action（create、mkdir、save、upload、copy、move、delete、chmod、chown）、path、可选 destination、version、mode、uid、gid、size，返回短期 operation_id、risk、overwrite 与实际路径。客户端展示影响后确认。commit 用 operation_id 提交元数据操作，upload 用 X-Operation-ID 和原始字节流提交 save 或 upload，发布与传输同请求完成。cancel 取消未开始的预览，传输中断开请求。result 查询同进程回执。过期或服务重启后重查现场，禁止自动重放。400 非法参数，404 路径缺失，409 版本或任务冲突，413 编辑超限，远端失败不返回原始 stderr。

| 操作 | 约定 |
| --- | --- |
| list / follow | list 的 offset 默认 0，每页最多 200 项，total 为本次读取的条目数；可返回 cleanup_pending（待核实的暂存绝对路径数组）。follow 返回真实 path 和 entry。文件类型 kind 为 directory、file、link 或 special。mtime 使用 RFC 3339，mode 使用八进制字符串，属主和组使用数字 ID。 |
| read / save | 列表 version 用于对象预检。保存必须提交 read 返回的内容版本，size 为实际 UTF-8 字节数。超过 2 MiB 只提供下载。 |
| prepare / commit | 重命名使用 move。复制和移动传完整 destination。预览绑定目标服务器、实际源与目标、对象版本、属性和长度。operation_id 仅允许执行一次，预览和终态各保留 5 分钟。不同服务器、过期或重复确认返回 409。 |
| result | status 为 prepared、running、cancelled、completed 或 unconfirmed。transferred 为已写入的字节数，不表示已经发布。服务重启后内存回执失效。 |
| 冲突和失败 | WORKLOAD_BUSY 可带 active_task_id。403 表示远端拒绝访问，429 表示待处理记录达到限额，502 FILE_IO_ERROR 表示需要核对远端结果。409 FILE_CLEANUP_PENDING 表示临时目录未确认清理，details 含 operation_id、cleanup_path、operation_completed、manual_check；不要重放原操作。 |
