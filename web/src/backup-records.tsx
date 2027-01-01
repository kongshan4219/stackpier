import { useState } from "react";
import { jsonBody, type Api } from "./api";
import { BackupAction, Pagination, Progress, backupRoute, describe, plainRisk, requestKey, useOperation, type BackupProps, type Preview, type Receipt } from "./backup-common";
import { ImportDialog } from "./backup-import";
import { RestoreButtons } from "./backup-restore";
import { ResourceTable, useResource } from "./resources";
import { Badge, Empty, ErrorNotice, formatDate, formatSize, Icon } from "./ui";

type StoredObject = {
  id: string; kind: string; store_id: string; destination_id?: string; status: string; size_bytes: number;
  digest: string; backup_ids: string[]; layout?: string; compression?: string; storage_tier?: string; recovery_point?: string; member_size_bytes?: number; member_sha256?: string;
};
export type BackupRecord = {
  id: string; source_kind: string; workload_id?: string; workload_name?: string; server_id?: string; server_name?: string;
  template_id: string; template_name?: string; plan_id?: string; batch_id?: string;
  manifest_digest: string; archive_digest?: string; entry_count?: number;
  compression?: string; recovery_point?: string; storage_mode?: string; dual_sync_status?: string; cleanup_state?: string;
  status: string; version: number; deployed_revision?: number;
  revision: number; size_bytes: number; protected: boolean; source_verified: boolean; data_at?: string; saved_at: string;
  verified_at?: string; verification?: string; business_verified_at?: string; external_dependencies?: string[]; objects?: StoredObject[];
};
type BackupEvent = { operation_id: string; sequence: number; kind: string; reason?: string; created_at: string };
const path = "/workload-backups";
const filters = { workload_id: "实例 ID", server_id: "服务器 ID", template_id: "模板 ID", plan_id: "计划 ID", batch_id: "批次 ID" };

export function Records({ api, refresh, readOnly, operationId }: BackupProps) {
  const [page, select] = useState(0);
  const [params, filter] = useState("");
  const [importing, show] = useState(false);
  const [operation, track] = useOperation("records", "", operationId);
  const list = useResource<BackupRecord[]>(api, path + "?limit=20&offset=" + page * 20 + params, refresh);
  const records = list.result?.data;
  return <>
    <div className="resources-toolbar">
      <h2>备份记录</h2>
      <button className="button primary" disabled={readOnly} onClick={() => show(true)}><Icon name="upload" size={15} />导入备份</button>
    </div>
    <form className="resources-actions backup-filter" onSubmit={e => {
      e.preventDefault();
      const data = new FormData(e.currentTarget);
      const search = new URLSearchParams();
      if (data.get("query")) search.set(String(data.get("field")), String(data.get("query")).trim());
      for (const key of ["protected", "status"]) if (data.get(key)) search.set(key, String(data.get(key)));
      select(0); filter(search.size ? "&" + search : "");
    }} onReset={() => { select(0); filter(""); }}>
      <select name="field" aria-label="筛选字段">{Object.entries(filters).map(([key, label]) => <option key={key} value={key}>{label}</option>)}</select>
      <input name="query" type="search" aria-label="筛选值" placeholder="输入完整 ID" />
      <select name="protected" aria-label="保护状态"><option value="">全部保护状态</option><option value="true">已保护</option><option value="false">未保护</option></select>
      <select name="status" aria-label="备份状态"><option value="">全部状态</option><option value="available">可用</option>
        <option value="quarantined">已隔离</option><option value="deleting">删除中</option><option value="deleted">已删除</option></select>
      <button className="button" type="submit">筛选</button><button className="button ghost" type="reset">清除</button>
    </form>
    {operation && <Progress api={api} id={operation} refresh={refresh} finished={list.reload} />}
    <ErrorNotice error={list.error?.cause} />
    {list.pending && !records && <p role="status">正在读取备份…</p>}
    {!list.error && !list.pending && !records?.length && <Empty title={params ? "没有匹配的备份" : "暂无业务备份"}
      description={params ? "清除筛选条件后重试。" : "导入已有文件，或在工作负载详情中立即备份。"} />}
    {!!records?.length && <ResourceTable label="备份记录" columns={["来源", "项目模板 · 版本", "条目", "采集 / 保存时间", "大小", "状态"]}>
      {records.map(r => <tr key={r.id}>
        <td><a className="resources-link" href={backupRoute("records", r.id)}>{r.workload_name || (r.source_kind === "import" ? "手动导入" : r.workload_id)}</a>
          <small>{r.server_name || r.id}</small></td>
        <td>{r.template_name || r.template_id}<small>{r.version}</small></td>
        <td>{r.entry_count != null ? `${r.entry_count} 项` : "—"}<small>{describe(r.source_kind)}</small></td>
        <td>{formatDate(r.data_at)}<small>{formatDate(r.saved_at)}</small></td>
        <td>{formatSize(r.size_bytes)}</td>
        <td><Badge value={r.status} />{r.protected && <small>已保护</small>}</td>
      </tr>)}
    </ResourceTable>}
    <Pagination page={page} select={select} total={list.result?.meta?.total} />
    {importing && <ImportDialog api={api} close={() => show(false)} done={id => { show(false); track(id); }} />}
  </>;
}

export type DownloadFormat = "raw" | "tar_gz" | "tar";
type SavePickerType = { description: string; accept: Record<string, string[]> };
type SavePickerOptions = { suggestedName: string; types?: SavePickerType[] };
type DownloadProgress = { key: string; format: DownloadFormat; bytesDone: number; totalBytes?: number };

function isSafeFilename(name: string): boolean {
  if (!name || name === "." || name === "..") return false;
  for (let i = 0; i < name.length; i++) {
    const code = name.charCodeAt(i);
    if (name[i] === "/" || name[i] === "\\" || code < 0x20 || code === 0x7f) return false;
  }
  return true;
}

export function parseContentDispositionFilename(header: string | null): string | null {
  if (!header || !/^attachment\b/i.test(header.trim())) return null;
  const rest = header.trim().replace(/^attachment\b/i, "");
  let extFilename: string | null = null;
  let plainFilename: string | null = null;
  const paramRe = /;\s*([^=;\s]+)\s*=\s*(?:"((?:\\.|[^"\\])*)"|([^;]*))/g;
  let match: RegExpExecArray | null;
  while ((match = paramRe.exec(rest)) !== null) {
    const key = match[1].toLowerCase();
    const rawValue = match[2] !== undefined ? match[2].replace(/\\(.)/g, "$1") : match[3].trim();
    if (key === "filename*") {
      const parts = rawValue.match(/^([^']*)'[^']*'(.*)$/);
      if (!parts) return null;
      const charset = parts[1].toLowerCase();
      if (charset !== "utf-8" && charset !== "utf8") return null;
      try {
        extFilename = decodeURIComponent(parts[2]);
      } catch {
        return null;
      }
    } else if (key === "filename" && plainFilename === null) {
      plainFilename = rawValue;
    }
  }
  const chosen = extFilename ?? plainFilename;
  return chosen && isSafeFilename(chosen) ? chosen : null;
}

function extractDownloadPreview(review: Preview | undefined): { filename: string; format: DownloadFormat; sizeBytes?: number } {
  const scope = review?.scope && typeof review.scope === "object" && !Array.isArray(review.scope)
    ? (review.scope as Record<string, unknown>)
    : undefined;
  const filename = typeof scope?.download_filename === "string" ? scope.download_filename : "";
  const format = scope?.download_format;
  const sizeBytes = typeof scope?.download_size_bytes === "number" && Number.isFinite(scope.download_size_bytes) && scope.download_size_bytes >= 0
    ? scope.download_size_bytes
    : undefined;
  if (!isSafeFilename(filename) || (format !== "raw" && format !== "tar_gz" && format !== "tar")) {
    throw new Error("下载预览缺少有效的文件名或格式信息，请重新预览后重试。");
  }
  return { filename, format, sizeBytes };
}

function pickerTypes(filename: string, format: DownloadFormat): SavePickerType[] | undefined {
  if (format === "tar_gz") {
    return [{ description: "Gzip TAR 归档", accept: { "application/gzip": [".gz"] } }];
  }
  if (format === "tar") {
    return [{ description: "TAR 归档", accept: { "application/x-tar": [".tar"] } }];
  }
  const ext = filename.match(/(\.[a-zA-Z0-9]{1,16})$/)?.[1];
  if (ext) {
    return [{ description: "备份文件", accept: { "application/octet-stream": [ext] } }];
  }
  return undefined;
}

export async function streamBackupDownload(
  api: Api,
  url: string,
  body: object,
  fallbackSize: number,
  review: Preview | undefined,
  onProgress: (format: DownloadFormat, bytesDone: number, totalBytes?: number) => void,
) {
  const { filename, format, sizeBytes } = extractDownloadPreview(review);
  const expectedMime = format === "tar_gz" ? "application/gzip" : format === "tar" ? "application/x-tar" : "application/octet-stream";
  const picker = (window as Window & { showSaveFilePicker?: (opts: SavePickerOptions) => Promise<FileSystemFileHandle> }).showSaveFilePicker;
  const limit = 32 * 1024 * 1024;
  const tooLarge = new Error("此浏览器无法流式保存大文件。请在 HTTPS 或本机地址使用支持文件保存选择器的浏览器。");
  if (!picker && (sizeBytes ?? fallbackSize) > limit) throw tooLarge;

  const types = pickerTypes(filename, format);
  const handle = await picker?.call(window, types ? { suggestedName: filename, types } : { suggestedName: filename });
  onProgress(format, 0, sizeBytes);

  let writable: FileSystemWritableFileStream | undefined;
  let reader: ReadableStreamDefaultReader<Uint8Array> | undefined;
  try {
    const request = jsonBody(body);
    const headers = new Headers(request.headers);
    headers.set("Accept", "application/gzip, application/x-tar, application/octet-stream");
    headers.set("Idempotency-Key", requestKey());
    const { data } = await api<Response>(url, { ...request, headers, method: "POST" });
    if (!data.body) throw new Error("下载中断，请检查审计记录。");

    const encoding = data.headers.get("Content-Encoding")?.trim().toLowerCase();
    if (encoding && encoding !== "identity") {
      await data.body.cancel().catch(() => undefined);
      throw new Error("下载响应包含异常的内容编码，已中止保存，请重新预览后重试。");
    }
    const actualFilename = parseContentDispositionFilename(data.headers.get("Content-Disposition"));
    if (!actualFilename || actualFilename !== filename) {
      await data.body.cancel().catch(() => undefined);
      throw new Error("下载响应文件名与预览不一致，已中止保存，请重新预览后重试。");
    }
    const mediaType = data.headers.get("Content-Type")?.split(";", 1)[0].trim().toLowerCase();
    if (mediaType !== expectedMime) {
      await data.body.cancel().catch(() => undefined);
      throw new Error("下载响应格式与预览不一致，已中止保存，请重新预览后重试。");
    }
    const contentLength = data.headers.get("Content-Length")?.trim();
    if (sizeBytes != null && contentLength && contentLength !== String(sizeBytes)) {
      await data.body.cancel().catch(() => undefined);
      throw new Error("下载响应长度与预览不一致，已中止保存，请重新预览后重试。");
    }

    reader = data.body.getReader();
    if (handle) {
      writable = await handle.createWritable();
      let bytesDone = 0;
      for (;;) {
        const { done, value } = await reader.read();
        if (done) break;
        if (value && value.byteLength > 0) {
          await writable.write(value as BufferSource);
          bytesDone += value.byteLength;
          onProgress(format, bytesDone, sizeBytes);
        }
      }
      if (sizeBytes != null && bytesDone !== sizeBytes) {
        throw new Error("下载流提前结束，文件不完整，已中止保存。");
      }
      await writable.close();
      writable = undefined;
    } else {
      const blocks: BlobPart[] = [];
      let total = 0;
      for (;;) {
        const { done, value } = await reader.read();
        if (done) break;
        if (value && value.byteLength > 0) {
          total += value.byteLength;
          if (total > limit) throw tooLarge;
          blocks.push(value.slice());
          onProgress(format, total, sizeBytes);
        }
      }
      if (sizeBytes != null && total !== sizeBytes) {
        throw new Error("下载流提前结束，文件不完整，已中止保存。");
      }
      const link = document.createElement("a");
      link.href = URL.createObjectURL(new Blob(blocks, { type: expectedMime }));
      link.download = actualFilename;
      link.click();
      window.setTimeout(() => URL.revokeObjectURL(link.href), 30000);
    }
    return {};
  } catch (err) {
    if (writable) await writable.abort().catch(() => undefined);
    if (reader) await reader.cancel().catch(() => undefined);
    if (handle && !(err instanceof DOMException && err.name === "AbortError")) {
      const base = err instanceof Error ? err.message : "下载中断，请检查审计记录。";
      throw new Error(`${base} 未写入完整文件；若浏览器在目标位置创建了空占位文件，请删除后重新预览再试。`);
    }
    throw err;
  }
}

function Objects({ record, api, disabled, done }: { record: BackupRecord; api: Api; disabled: boolean; done: () => void }) {
  const root = path + "/" + encodeURIComponent(record.id);
  const [progress, setProgress] = useState<DownloadProgress | null>(null);
  const renderDownloadAction = (o: StoredObject, mode: "files" | "archive_member", label: string, primary = false) => {
    const key = o.id + ":" + mode;
    const activeProgress = progress?.key === key ? progress : null;
    const isDynamic = activeProgress && activeProgress.totalBytes == null;
    const busyLabel = activeProgress ? (isDynamic ? "正在打包并下载…" : "正在下载…") : undefined;
    const previewBody = mode === "archive_member" ? { object_id: o.id, mode } : { object_id: o.id };
    const fallbackSize = mode === "archive_member" ? (o.member_size_bytes || o.size_bytes || record.size_bytes) : (o.size_bytes || record.size_bytes);
    return <BackupAction key={key} api={api} path={root + "/download"} previewPath={root + "/download-preview"} previewBody={previewBody}
      label={label} confirm="确认下载" busyLabel={busyLabel} primary={primary} disabled={disabled || o.status !== "available"}
      done={done} submit={async (token, review) => {
        try {
          return await streamBackupDownload(
            api,
            root + "/download",
            { ...previewBody, confirm_token: token },
            fallbackSize,
            review,
            (format, bytesDone, totalBytes) => setProgress({ key, format, bytesDone, totalBytes }),
          );
        } finally {
          setProgress(current => (current?.key === key ? null : current));
        }
      }}>
      <p className="project-warning">{plainRisk}</p>
      {activeProgress && <p role="status">
        {isDynamic ? "正在打包并下载…" : "正在下载…"} 已传输 {formatSize(activeProgress.bytesDone)}
        {activeProgress.totalBytes != null ? ` / ${formatSize(activeProgress.totalBytes)}` : ""}
      </p>}
    </BackupAction>;
  };
  return <section className="panel resources-panel"><header className="resources-toolbar"><h2>文件与副本</h2></header>
    {record.objects?.map(o => {
      const independent = o.kind !== "original" && (o.layout === "independent_members" || o.layout === "recovery_point_v4");
      const tierLabel = o.storage_tier ? describe(o.storage_tier) : (o.destination_id || "主库");
      return <div className="backup-section backup-stack" key={o.id}>
        <div className="resources-toolbar">
          <div>
            <strong>{describe(o.kind)} · {tierLabel}</strong>
            　{formatSize(independent && o.member_size_bytes ? o.member_size_bytes : o.size_bytes)}
            　<Badge value={o.status} />
            {o.layout && <>　<small className="muted">{describe(o.layout)}</small></>}
            {o.compression && <>　<small className="muted">{o.compression === "none" ? "tar" : "tar.gz"}</small></>}
          </div>
          <div className="resources-actions">
            {independent && renderDownloadAction(o, "archive_member", "下载归档成员", true)}
            {renderDownloadAction(o, "files", "下载业务文件")}
          </div>
        </div>
        <small>存储 ID　{o.store_id} · 共 {o.backup_ids?.length ?? 1} 份备份{independent ? ` · 组总大小 ${formatSize(o.size_bytes)}` : ""}</small>
        <code className="muted">{independent && o.member_sha256 ? `成员 SHA-256　${o.member_sha256}` : `SHA-256　${o.digest}`}</code>
      </div>;
    })}
    {!record.objects?.length && <p className="muted">没有可读取的文件。</p>}
  </section>;
}

export function RecordDetail({ api, refresh, readOnly, downloadReadOnly, selectedId, operationId }: BackupProps & { downloadReadOnly?: boolean }) {
  const base = path + "/" + encodeURIComponent(selectedId!);
  const query = useResource<BackupRecord>(api, base, refresh);
  const [page, select] = useState(0);
  const events = useResource<BackupEvent[]>(api, base + "/events?limit=20&offset=" + page * 20, refresh);
  const [operation, track] = useOperation("records", selectedId, operationId);
  const r = query.result?.data;
  const disabled = !!readOnly || !!query.error || query.pending || r?.status === "deleted";
  const dlDisabled = !!(downloadReadOnly ?? readOnly) || !!query.error || query.pending || r?.status !== "available";
  const done = (result: Receipt) => {
    track(result.operation_id ?? ""); query.reload(); events.reload();
  };
  return <>
    <div className="resources-toolbar"><h2>备份详情</h2><a className="button" href={backupRoute("records")}><Icon name="arrow-left" size={15} />返回记录</a></div>
    <ErrorNotice error={query.error?.cause} />
    {operation && <Progress api={api} id={operation} refresh={refresh} finished={() => { query.reload(); events.reload(); }} />}
    {r && <>
      <section className="panel resources-panel">
        <header className="resources-toolbar"><div><h2>{r.workload_name || r.template_name || "手动导入"}</h2><p className="muted">{r.id}</p></div>
          <div className="resources-actions"><Badge value={r.status} />{r.protected && <Badge value="enabled" label="已保护" />}</div>
        </header>
        <dl className="backup-stats">
          <div><dt>模板与登记版本</dt><dd>{r.template_name || r.template_id} · {r.version}</dd></div>
          <div><dt>条目数</dt><dd>{r.entry_count != null ? `${r.entry_count} 项` : "—"}</dd></div>
          <div><dt>来源 / 发布修订</dt><dd>{r.source_verified ? "已核实" : "未核实"} · {r.deployed_revision ?? "—"}</dd></div>
          <div><dt>大小</dt><dd>{formatSize(r.size_bytes)}</dd></div>
          <div><dt>采集时间</dt><dd>{formatDate(r.data_at)}</dd></div>
          <div><dt>保存时间</dt><dd>{formatDate(r.saved_at)}</dd></div>
          {r.recovery_point && <div><dt>恢复点</dt><dd className="mono">{r.recovery_point}</dd></div>}
          {r.storage_mode && <div><dt>存储模式</dt><dd>{describe(r.storage_mode)}{r.dual_sync_status ? " · " + describe(r.dual_sync_status) : ""}</dd></div>}
          {r.compression && <div><dt>压缩格式</dt><dd>{r.compression === "none" ? "tar（无压缩）" : "tar.gz"}</dd></div>}
          <div><dt>文件校验</dt><dd>{r.verified_at ? formatDate(r.verified_at) : "未校验"}</dd></div>
          <div><dt>业务验证</dt><dd><Badge value={r.verification || "unverified"} /> {formatDate(r.business_verified_at)}</dd></div>
        </dl>
        <code className="muted">清单 SHA-256　{r.manifest_digest}</code>
        {r.archive_digest && <code className="muted">归档 SHA-256　{r.archive_digest}</code>}
        {!!r.external_dependencies?.length && <p>外部依赖　{r.external_dependencies.join("、")}</p>}
        <div className="resources-actions">
          {r.batch_id && <a className="button" href={backupRoute("batches", r.batch_id)}>查看批次</a>}
          <RestoreButtons api={api} id={r.id} sourceWorkloadId={r.workload_id} disabled={disabled || r.status !== "available"} />
          <BackupAction api={api} label="校验文件" confirm="开始校验" path={base + "/verify"} body={{}} disabled={disabled} done={done}>
            <p>重新读取文件并核对摘要，不启动应用，业务验证结果保持不变。</p>
          </BackupAction>
          <BackupAction api={api} label={r.protected ? "解除保护" : "保护备份"} confirm={r.protected ? "确认解除" : "确认保护"}
            path={base + "/protection"} method="PUT" body={{ revision: r.revision, protected: !r.protected, ...(r.protected && { confirm: true }) }}
            disabled={disabled} done={done}>
            <p>{r.protected ? "解除后，此备份可能按计划保留规则被回收。任务引用仍然有效。" : "保护后，手动删除和自动清理均会保留这份备份。"}</p>
          </BackupAction>
          <BackupAction api={api} label="删除备份" confirm="确认删除" path={base + "/delete"} previewPath={base + "/delete-preview"}
            repeat={r.id} body={{ revision: r.revision, confirm_id: r.id }} disabled={disabled} danger done={done}>
            <p>请核对共享对象、仍在使用的引用和剩余副本。删除后无法撤销。</p>
          </BackupAction>
        </div>
      </section>
      <Objects api={api} record={r} disabled={dlDisabled} done={events.reload} />
      <section className="panel resources-panel">
        <header className="resources-toolbar"><h2>操作记录</h2></header>
        <ErrorNotice error={events.error?.cause} />
        {events.result?.data?.map(e => <div className="resources-toolbar" key={e.operation_id + e.sequence}>
          <span>{formatDate(e.created_at)}　{describe(e.kind)}　{describe(e.reason)}</span><code className="muted">{e.operation_id}</code></div>)}
        {!events.pending && !events.error && !events.result?.data?.length && <p className="muted">暂无操作记录。</p>}
        <Pagination page={page} select={select} total={events.result?.meta?.total} />
      </section>
    </>}
  </>;
}
