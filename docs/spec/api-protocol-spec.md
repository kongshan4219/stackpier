# StackPier HTTP API 协议与错误码规范

> 定义 StackPier 后端对外 HTTP JSON API 的版本前缀、Bearer Token 鉴权、响应封包、标准错误码与各资源端点 DTO 合同。

本文属于规范层（`docs/spec/`），只定义外部接口契约。产品范围与需求见[产品设计](../product/product-design.md)；内部模块与执行机制见[系统架构设计](../architecture/architecture-design.md)；底层配置与表字段见[数据模型规范](data-model-spec.md)；术语见[术语表](../glossary.md)。

## 目录

- [1. 协议基础](#1-协议基础)
- [2. 鉴权合同](#2-鉴权合同)
- [3. 响应封包与错误码表](#3-响应封包与错误码表)
- [4. 端点与 DTO 合同](#4-端点与-dto-合同)
- [5. 待评审事项](#5-待评审事项)

---

## 1. 协议基础

- **基础路径**：所有端点统一挂载在 `/api/v1` 前缀下。
- **编码与内容类型**：除成品上传接口使用 `multipart/form-data` 外，所有请求体与响应体均使用 UTF-8 编码的 `application/json`。
- **时间格式**：所有时间戳字段统一采用上海时区（`Asia/Shanghai`）的 RFC 3339 字符串（例如 `2026-11-30T13:30:00+08:00`）。
- **字段命名**：所有 JSON 键名、枚举值与错误码必须使用英文 `snake_case`（错误码使用 `UPPER_SNAKE_CASE`）。
- **JSON 严格解码**：普通 JSON 请求体上限 1 MiB，默认拒绝未知字段（`DisallowUnknownFields`），解码失败返回 `400 VALIDATION_ERROR`。

---

## 2. 鉴权合同

- **无用户管理（已确认）**：后端不提供用户注册、登录或会话签发接口，直接使用主密钥（`master_key`）作为 API Token。
- **传递方式**：客户端必须在 HTTP 请求头携带 `Authorization: Bearer <master_key>`。
- **比对与免鉴权范围**：
  - 服务端必须使用常量时间比较校验 Token；
  - 仅 `GET /api/v1/health` 免鉴权；其余所有 `/api/v1/*` 端点均强制校验 Token；
  - 缺少、格式错误或值不匹配的请求返回 `401 Unauthorized`（`UNAUTHORIZED`），且日志与响应中不得包含客户端提交的 Token 原文。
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
  - 一期 `servers`、`artifacts`、`workloads`、服务器下的 `docker-volumes` 与 `mapping-targets` 列表全量返回并附 `meta.total`（不强制分页）；仅监控历史（时间范围 + 降采样 `step`）与 `tasks` 列表（`limit`/`offset`）分页。
- **删除成功响应**：删除本地资源记录（含映射目标历史记录 `DELETE .../mapping-targets/{target_id}/record`）返回 HTTP `200 OK`，正文为 `{"data": {"deleted": true}}`。手动删除远端 Docker 卷或远端映射目标只删除远端对象，本地历史保留，响应为更新后的记录（§4.2.1、§4.2.2）。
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
| `404` | `NOT_FOUND` | 请求的服务器、成品、工作负载、任务或该服务器下的卷/映射目标记录不存在 | `resource`, `id` |
| `409` | `CONFLICT` | 资源唯一约束冲突、试图更改已绑定的部署目的地、在途探测及指纹确认时服务器端点已改变、手动删除的历史卷仍被引用或受角色保护，或映射目标冲突/不可删/同 `slug` 存在残留 | `field`、`server_id`、`reason` 或 `paths` |
| `409` | `SERVER_HAS_WORKLOADS` | 删除服务器时其下仍存在工作负载记录 | `server_id`, `workload_count` |
| `409` | `ARTIFACT_IN_USE` | 删除成品时仍有工作负载期望配置或活跃异步任务引用该成品 | `artifact_id`, `workload_ids` |
| `409` | `WORKLOAD_BUSY` | 目标工作负载已有进行中的 `pending`/`running` 异步任务 | `workload_id`, `active_task_id` |
| `409` | `WORKLOAD_REMOTE_ACTIVE` | 直接 `DELETE` 已部署或已触及远端的工作负载且未指定 `?force_local=true` | `workload_id`, `deployed_revision` |
| `409` | `SSH_HOSTKEY_MISMATCH` | 目标服务器 SSH 公钥指纹与已存指纹不一致 | `expected_fingerprint`, `observed_fingerprint` |
| `413` | `PAYLOAD_TOO_LARGE` | 上传成品或请求体超过配置上限 | `max_bytes` |
| `422` | `REMOTE_PERMISSION_DENIED` | 目标机缺少执行 `systemd` 或受管目录操作所需的 `root`/免密 `sudo` 权限 | `required` |
| `422` | `DOCKER_UNAVAILABLE` | Compose v2 或目标 Engine 不可用，或无法确认当前 Engine 与部署时的绑定一致 | `reason` |
| `502` | `SSH_AUTH_FAILED` | SSH 用户名、密码、私钥或口令认证失败 | — |
| `502` | `SSH_CONNECT_FAILED` | 无法建立到目标服务器的 TCP/SSH 连接 | — |
| `504` | `SSH_TIMEOUT` | 同步 SSH 操作（如 `probe`）超过硬超时 | `timeout_sec` |
| `500` | `TASK_INTERRUPTED` | 服务端异常重启导致在途异步任务被中断（写入 `tasks.error_code`） | — |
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
- 创建请求体：`name`、`host`、`port`（默认 `22`）、`username`、`auth_type`（`password` | `private_key`）、`ssh_secret`、`ssh_passphrase`（可选）、`use_sudo`（默认 `false`）、`managed_root`（默认 `/opt/stackpier`）、`monitor_enabled`（默认 `true`）、`monitor_interval_sec`（默认沿用配置 `30`）。
- 局部更新（`PATCH`）保留省略字段的原值。服务器上有已部署、已触及远端的工作负载，或有 `pending` / `running` 任务时，更改 `host`、`port` 或 `managed_root` 返回 `409 CONFLICT`。无工作负载且无活跃任务、仅留有独立 Docker 卷或映射目标历史记录时，允许修改 `managed_root`（已有映射目标历史保留原解析的完整绝对路径）及删除服务器（仅级联清理本地历史，不操作远端）。允许更改 `host` 或 `port` 时，清空指纹并将状态重置为 `unknown`，下次连接重新学习指纹。
- 响应 DTO 明文回显：鉴权通过后的服务器查询接口全部明文返回 `ssh_secret`、`ssh_passphrase` 及完整元数据与 `capabilities`（但运行日志与错误详情仍严禁打印明文）。

#### 4.2.1 独立 Docker 卷（里程碑 `M4`）

三个端点均须管理员 Bearer Token；鉴权不通过返回 `401 UNAUTHORIZED`，不盘点、不执行删除。请求无需正文；客户端只选择服务器及列表返回的记录 ID，不能指定 Engine、宿主路径、任意卷名、批次或强制选项。

| 方法与路径 | 同步语义 | 成功响应 |
| --- | --- | --- |
| `GET /api/v1/servers/{id}/docker-volumes` | 读取本地清单，不触发远端发现 | `200`，`data` 为卷记录数组，`meta.total` 为记录数 |
| `POST /api/v1/servers/{id}/docker-volumes/refresh` | 对已部署项目采集实际挂载，对已有历史卷核对存在性与所有引用；无项目无历史时不访问 Engine | `200`，与列表相同；空清单为 `{"data":[],"meta":{"total":0}}` |
| `DELETE /api/v1/servers/{id}/docker-volumes/{volume_id}` | 管理员确认删除所选的**一个**远端卷；按持久化绑定现场复查，只执行非强制精确本地名称删除 | `200`，`data` 为该条卷记录（含删除结果），不是 `Task` 或 `deleted: true` |

同服务器存在尚未结束的 Compose 部署或卸载时，刷新和手动删除返回 `409 CONFLICT`（`details.reason=workload_busy`）；读取本地清单不受影响。客户端应在任务结束后重新确认目标。

**卷记录 DTO**（一个绑定下多个使用者不重复列卷）：

| 字段 | 读取方式 |
| --- | --- |
| `id`, `server_id`, `endpoint`, `engine_id`, `name` | `id` 是平台记录 ID（用于 `{volume_id}`），`name` 是该绑定下的实际卷名；绑定字段只读，不是操作参数。 |
| `state`, `state_at` | `in_use` 有引用、`unused` 卷存在且完整盘点无引用、`absent` 已确认不存在、`unknown` 当前无法核实。`state_at` 是持久化状态时间；服务器离线时对外显示 `unknown`。 |
| `first_seen_at`, `last_seen_at`, `last_checked_state`, `last_checked_at` | 前两项是看到实际挂载的时间，不是创建时间；后两项是最近一次完整检查（从未完成则省略），当前未知时仅作历史参考。 |
| `managed`, `external` | 布尔。`managed` 表示有成功受管证据且未被 external 否决，不表示当前无人使用；两者都为假表示没有删除授权。 |
| `mounts` | 平台使用者数组：`workload_id`, `workload_slug`, `workload_name`, `project_name`, `container_id`, `name`, `destination`, `read_only`, `first_seen_at`, `last_seen_at`, `current`。`destination` 是容器内挂载点；`read_only: true` 为只读；`current` 区分项目最近一次采样中的挂载与历史挂载。不公开外部容器详情、宿主源路径或完整 inspect。 |
| `last_delete_result`, `last_delete_at` | 可选；有操作记录才返回。`deleted` 是确认删除，`in_use` 是占用，`absent` 是目标已不存在，`unknown` 是无法核实，`failed` 是执行失败。刷新本身不产生删除记录。 |

- 服务器不存在或 `volume_id` 不属于该服务器时返回 `404 NOT_FOUND`，不按该字符串当 Docker 名称重试。**本地记录不存在**不同于**记录所指的远端卷已不存在**：若复查或删除时 Engine 明确报告该本地卷不存在，`DELETE` 返回 `200` 与 `state: "absent", last_delete_result: "absent"`；只有收到本次删除的明确回执才是 `state: "absent", last_delete_result: "deleted"`。两种结果均保留历史。
- 有引用（包括点击后才新增的引用及 Engine 执行时的占用拒绝）、external 或无成功受管证据不能删。现场占用、角色受保护（`details.reason = volume_protected`）、同服务器有在途 Compose 部署/卸载（`workload_busy`）、服务器已标离线而需核验（`server_offline`）均返回 `409 CONFLICT`。无法核实 Engine/完整盘点时返回 `422 DOCKER_UNAVAILABLE`；传输或执行失败按相应结构化错误返回，不自动重发。刷新或删除失败后仍可 `GET` 查看历史与最后一次完整观测。

#### 4.2.2 独立映射目标（里程碑 `M5`）

三个端点均须管理员 Bearer Token；鉴权不通过返回 `401 UNAUTHORIZED`。端点严格区分「远端内容删除」与「删除历史记录」。

| 方法与路径 | 同步语义 | 请求体与成功响应 |
| --- | --- | --- |
| `GET /api/v1/servers/{id}/mapping-targets` | 读取本地映射目标清单，不触发远端扫描 | 空正文与空查询参数；`200`，`data` 为映射目标记录数组，`meta.total` 为记录数 |
| `DELETE /api/v1/servers/{id}/mapping-targets/{target_id}` | **远端内容删除**：经路径复述确认与现场复查后删除所选的一个远端文件或目录（对齐 Docker 卷删除语义，保留本地历史） | 必填 JSON 正文 `{"confirm_target_path": "<canonical_abs_path>"}`（`Content-Type: application/json`）；`200`，`data` 为更新后的映射目标记录（含 `last_delete_result`、`last_delete_at`），不是 `Task` 或 `deleted: true` |
| `DELETE /api/v1/servers/{id}/mapping-targets/{target_id}/record` | **删除历史记录**：仅删除本地数据库中无有效引用的映射目标历史记录，不操作远端 | 空正文与空查询参数；`200`，`{"data": {"deleted": true}}` |

**映射目标 DTO**（按 `(server_id, canonical_target_path)` 归集）：

| 字段 | 说明 |
| --- | --- |
| `id`, `server_id`, `target_path`, `kind` | `id` 为平台记录 ID（用于 `{target_id}`）；`target_path` 为规范化完整绝对路径；`kind` 为 `file` \| `directory`。 |
| `reference_state`, `sync_state` | 正交双状态：`reference_state` 为 `referenced` \| `unreferenced` \| `detached`；`sync_state` 为 `configured_only` \| `synced` \| `unknown`。 |
| `first_seen_at`, `last_synced_at` | `first_seen_at` 为首次登记时间；`last_synced_at` 为最近一次确认写入时间（尚未确认写入则省略）。 |
| `last_delete_result`, `last_delete_at` | 可选；有远端删除操作记录才返回。`last_delete_result` 为 `deleted`（本次确认删除）\| `absent`（现场确认目标已不存在）\| `conflict`（被占用或路径冲突拒绝）\| `unknown`（连接中断或回执不明）\| `failed`（执行失败）。 |
| `references` | 关联工作负载历史数组，每项含 `workload_id`、`workload_slug`、`workload_name`、`raw_mapping`、`active`（布尔）、`detached`（布尔）、`updated_at`。工作负载卸载或 `?force_local=true` 仅删本地记录后历史保留，后者标记 `detached: true`。 |

- **校验与错误语义**：
  - 远端内容删除缺少 `confirm_target_path` 或与记录 `target_path` 不完全一致返回 `400 VALIDATION_ERROR`；
  - 服务器不存在或 `target_id` 不属于该服务器返回 `404 NOT_FOUND`（区别于远端目标已不存在时的 `200` + `last_delete_result: "absent"`）；
  - 以下情况返回 `409 CONFLICT` 并保持远端与本地现状不变：同服务器存在在途 `deploy`/`remove` 任务（`details.reason = workload_busy`）、目标仍被引用（`mapping_target_in_use`，删历史记录与删远端均适用）、存在同服务器有效映射相同或父子路径冲突（`mapping_target_path_conflict`，附 `paths[]`）、`sync_state` 为 `configured_only` 或 `unknown` 不具备远端删除凭据（`mapping_target_not_deletable`）、服务器已离线（`server_offline`）；
  - 远端类型不符、路径别名/挂载点无法核实或存在容器/本地卷占用时拒绝删除并保留远端目标；超时或回执不明时如实记录 `unknown`，不宣告成功、不自动重试。

### 4.3 监控指标（里程碑 `M2`）

| 方法与路径 | 说明 | 成功状态码 |
| --- | --- | --- |
| `GET /api/v1/servers/{id}/metrics/latest` | 获取服务器最新一条监控样本（尚无样本时返回 `200` + `{"data": null}`） | `200` |
| `GET /api/v1/servers/{id}/metrics?from=&to=&step=` | 按上海时区 RFC 3339 时间范围查询历史指标，可选 `step` 降采样步长（如 `60s`/`5m`） | `200` |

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
| `POST /api/v1/workloads/{id}/sync` | 同步刷新单个工作负载的远端 `observed_state`（所属服务器离线时置为 `server_offline`） | `200` |
| `GET /api/v1/workloads/{id}/logs?lines=200` | 读取目标机近期日志（默认 `200` 行，单次上限 `2000` 行） | `200` |

四类工作负载都支持 `deploy`、`start`、`stop` 和 `remove`。`restart` 仅适用于常驻类，`trigger` 仅适用于 `systemd_timer`。尚未成功部署的工作负载只能受理 `deploy` 或 `remove`。动作名和请求体合法后，若同一工作负载已有活跃任务，返回 `409 WORKLOAD_BUSY`。通过互斥检查后，对该负载不适用的动作或参数在入队前返回 `400 VALIDATION_ERROR`。`remove` 接受省略或 `false` 的 `purge_volumes`；`true` 在入队前返回 `400 VALIDATION_ERROR`。Compose 卸载始终保卷。管理员经服务器下的独立 `docker-volumes` 资源列出、刷新及手动删除单卷，不在工作负载动作中清卷。

五段 Cron 的字段之间仅允许 ASCII 空格（U+0020）；以 Tab（U+0009）分隔等非法五段 Cron 在创建或 PATCH 时返回 `400 VALIDATION_ERROR`。需要目标机判断的原生 `OnCalendar` 在部署时校验。动作已受理后，客户端通过任务终态 `failed` 和 `error_code = VALIDATION_ERROR` 取得校验失败的结果。

`spec_json` 和 `env_json` 均为 JSON 对象。创建与更新请求也接受旧字段 `spec` 和 `env`。同一请求同时提供一对新旧字段时返回 `400 VALIDATION_ERROR`。工作负载响应同时提供两种字段名，值相同。

四类工作负载另共用可选顶层字段 `data_mappings`（仅此单字段名，不设 `data_mappings_json` 别名），对象结构为 `{"file": ["<src>:<dst>"], "directory": ["<src>:<dst>"]}`（两键均可省略或为空数组）：
- 创建时省略表示无映射；`PATCH` 时省略表示保留原配置，提交对象表示整体替换，提交 `{}` 表示清空全部映射；显式传入 `"data_mappings": null` 返回 `400 VALIDATION_ERROR`。
- 修改 `data_mappings` 保存后仅更新期望配置与本地映射引用并递增 `config_revision`（使 `has_pending_changes` 反映变更），不读取本地文件、不触发远端操作。路径语法非法、含 `.` 或 `..`、首版远端目标以 `/` 开头、同批次或同服务器跨负载路径重叠、或命中受管部署产物时返回 `400 VALIDATION_ERROR`（路径与冲突细则见[远端运行时规范 §3.5](remote-runtime-spec.md#35-工作负载数据映射同步差集卸载与远端清理里程碑-m5)）。
- **同 `slug` 残留禁用**：创建工作负载时，若同服务器已存在属于该 `slug` 受管目录且尚未确认清除远端内容（`sync_state` 为 `synced` 或 `unknown`，且 `last_delete_result` 非 `deleted` / `absent`）的映射目标历史，返回 `409 CONFLICT`（`details.reason = namespace_residuals_exist`，附 `paths[]`）；首次 `deploy` 远端目录非空时同样拒绝并列出残留路径，不提供复用确认流。

### 4.6 异步任务（里程碑 `M3`）

| 方法与路径 | 说明 | 成功状态码 |
| --- | --- | --- |
| `GET /api/v1/tasks` | 列出异步任务（支持 `?server_id=`、`?workload_id=`、`?status=`、`?limit=`、`?offset=` 过滤分页） | `200` |
| `GET /api/v1/tasks/{id}` | 查询单个任务状态、时间戳、输出日志、错误码及（涉及 `data_mappings` 部署时的）同步失败阶段与逐目标结果明细（`remove` 成功后 `workload_id` 为空，但任务记录与 `payload_json` 目标快照保留可查） | `200` |

---

任务对象同时返回 `payload_json` 和兼容字段 `payload`。动作受理响应中的 `data.task_id` 与 `data.id` 相同，均可用于查询任务。含 `data_mappings` 的 `deploy` 任务在 `GET /api/v1/tasks/{id}` 中返回同步阶段信息（失败阶段 `prepare` \| `sync` \| `deploy_workload`）及各目标执行结果（`confirmed` \| `unknown` \| `not_started`）。

## 5. 待评审事项

当前一期（`P0`）HTTP API 协议与错误码规范待评审事项已全部确认并整合至上述对应章节。
