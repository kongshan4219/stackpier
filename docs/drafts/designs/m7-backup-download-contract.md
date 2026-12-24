# M7 备份下载流式输出合同（Issue #20）

本文档汇总 `POST /api/v1/workload-backups/{id}/download-preview` 与 `POST /api/v1/workload-backups/{id}/download` 的下载合同，用于指导验收及同步至 `docs/spec/api-protocol-spec.md` 与 `docs/product/product-design.md`。

## 1. 下载格式与文件名判定

基于所选对象（`original` / `archive` / `copy`）已通过摘要校验的 `manifest.json` 条目列表判定：

| 备份内容形态 | `download_format` | `download_filename` | `Content-Type` | `Content-Length` | `Content-Encoding` | 输出方式 |
| --- | --- | --- | --- | --- | --- | --- |
| 仅 1 个普通文件（`len(entries)==1 && entries[0].Type=="file"`） | `raw` | 原文件 `basename`（经安全校验，拒绝空名、`.`、`..`、路径分隔符与控制字符） | `application/octet-stream` | 精确文件字节数 | 不设置 | 直接流式输出原始字节，不重复压缩（例如 `.sql`、`.tar.gz`、`.7z` 保持原样） |
| 多个条目，或包含目录（含空目录） | `tar_gz` | `<backup_id>.tar.gz` | `application/gzip` | 不设置（chunked 流式输出） | 不设置（防止浏览器自动解压） | 直接通过 `tar.Writer -> gzip.Writer -> http.ResponseWriter` 边读边校验每文件 SHA-256 边压缩输出，不在管理机暂存完整 `.tar` / `.tar.gz` |

- `Content-Disposition` 统一使用 `mime.FormatMediaType("attachment", map[string]string{"filename": target.Filename})`，支持 RFC 5987 / 6266（中文、空格、引号等特殊文件名）。
- 统一附加 `Cache-Control: no-store`、`X-Content-Type-Options: nosniff`。

## 2. 预览与确认绑定

- `download-preview` 返回的 `scope` 包含：
  - `download_filename`（字符串）
  - `download_format`（`raw` 或 `tar_gz`）
  - `download_size_bytes`（仅 `raw` 单文件返回精确字节数；`tar_gz` 省略，避免提供不准确的压缩前体积或假百分比）
- 上述字段均纳入 `confirm_token` 摘要绑定；执行 `download` 时重新打开已校验对象并复核目标信息完全一致，不一致则直接拒绝。

## 3. 断流与失败语义

- **响应头写出前失败**：返回标准 JSON 错误响应。
- **开始流式输出后失败**（客户端取消/断开、读取错误、压缩错误、逐文件 SHA-256 校验不匹配等）：
  - 立即停止写入并通过 `panic(http.ErrAbortHandler)` 中止 HTTP 连接，绝不向二进制流尾部拼接 JSON 错误体。
  - 使用 `context.WithoutCancel(ctx)` 记录审计事件 `download / failed`；立即释放 `backup_refs` 下载读引用；`backup_requests` 不标记为完成。
  - 中断后允许重新预览并发起新的下载请求。

## 4. WebUI 行为

- 默认使用 `download-preview` 返回的 `download_filename` 作为 `showSaveFilePicker({ suggestedName })` 默认文件名，不再使用 `.backup` 后缀。
- 在开始写盘前严格核对 `Content-Disposition`（解析 `filename*` 与 `filename` 并拦截路径注入）、`Content-Type`、`Content-Encoding` 与 `raw` 模式的 `Content-Length`；不一致则立即取消流且不创建/提交文件。
- 流式下载过程仅展示已传输字节数（单文件额外展示总大小），不为 `tar_gz` 伪造进度百分比。
- 发生断流或写入失败时调用 `writable.abort()` 不提交半成品，并提示用户重新预览重试；不支持 `showSaveFilePicker` 的浏览器保留 32 MiB 有界 Blob fallback 保护。
