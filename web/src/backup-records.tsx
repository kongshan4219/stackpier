import { useState } from "react";
import { useNotify, type Notification } from "./notifications";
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


// Use recorded member archive bytes, never the uncompressed export or a
// shared legacy group's total as though it were an individual archive.
function archiveObject(r: BackupRecord): StoredObject | undefined {
  const archives = (r.objects ?? []).filter(o => o.kind !== "original" && o.status === "available" &&
    (o.member_size_bytes != null || o.layout === "recovery_point_v4" && o.backup_ids?.length === 1));
  return archives.find(o => o.storage_tier === "primary") ?? archives[0];
}
export function archiveSize(r: BackupRecord): string {
  const o = archiveObject(r);
  return o ? formatSize(o.member_size_bytes ?? o.size_bytes) : "—";
}
function archiveFormat(r: BackupRecord): string {
  const mode = archiveObject(r)?.compression ?? r.compression;
  return mode === "none" ? "tar" : mode === "gzip" ? "tar.gz" : "—";
}
export function tierStatus(r: BackupRecord, tier: "primary" | "independent"): string {
  const objects = (r.objects ?? []).filter(o => o.storage_tier === tier);
  if (objects.some(o => o.status === "available")) return "可用";
  if (objects.length) return objects.map(o => describe(o.status)).join("、");
  return "—";
}
function recoveryGroups(records: BackupRecord[]) {
  const groups = new Map<string, { title: string; records: BackupRecord[] }>();
  for (const record of records) {
    const key = record.recovery_point ? "point:"+record.recovery_point : record.batch_id ? "batch:"+record.batch_id : "record:"+record.id;
    if (!groups.has(key)) groups.set(key,{ title: record.recovery_point?.replace(/^(\d{4})(\d{2})(\d{2})_(\d{2})(\d{2})(\d{2})$/,"$1-$2-$3 $4:$5:$6") || formatDate(record.data_at ?? record.saved_at),records:[] });
    groups.get(key)!.records.push(record);
  }
  return [...groups.entries()];
}

export function Records({ api, refresh, readOnly, operationId }: BackupProps) {
  const [page, select] = useState(0);
  const [search, setSearch] = useState("");
  const [params, filter] = useState("");
  const workloads = useResource<{id:string;name:string}[]>(api,"/workloads",refresh);
  const servers = useResource<{id:string;name:string}[]>(api,"/servers",refresh);
  const plans = useResource<{id:string;name:string}[]>(api,"/backup-plans",refresh);
  const templates = useResource<{template_id:string;template_name:string}[]>(api,"/project-templates",refresh);
  const [importing, show] = useState(false);
  const [operation, track] = useOperation("records", "", operationId);
  const list = useResource<BackupRecord[]>(api, path + "?limit=20&offset=" + page * 20 + params, refresh);
  const term = search.trim().toLocaleLowerCase();
  const records = list.result?.data?.filter(r => !term || [r.workload_name,r.template_name,r.recovery_point].some(value=>value?.toLocaleLowerCase().includes(term)));
  return <>
    <div className="resources-toolbar">
      <div><h2>备份记录</h2><p className="muted">按恢复点或工作负载查看已保存数据，业务恢复和文件校验分别记录。</p></div>
      <button className="button primary" disabled={readOnly} onClick={() => show(true)}><Icon name="upload" size={15} />导入备份</button>
    </div>
    <form className="resources-actions backup-filter" onSubmit={e => {
      e.preventDefault();
      const data = new FormData(e.currentTarget);
      const search = new URLSearchParams();
      const days = Number(data.get("days"));
      if (days) search.set("from", new Date(Date.now() - days * 86400000).toISOString());
      for (const key of ["workload_id","server_id","plan_id","template_id","batch_id"]) if (data.get(key)) search.set(key,String(data.get(key)).trim());
      for (const key of ["protected", "status"]) if (data.get(key)) search.set(key, String(data.get(key)));
      select(0); filter(search.size ? "&" + search : "");
    }} onReset={() => { select(0); filter(""); setSearch(""); }}>
      <input type="search" value={search} onChange={e=>setSearch(e.target.value)} aria-label="搜索本页备份" placeholder="工作负载 / 模板 / 恢复点" />
      <select name="workload_id" aria-label="筛选工作负载"><option value="">所有工作负载</option>{Array.isArray(workloads.result?.data) && workloads.result.data.map(w=><option key={w.id} value={w.id}>{w.name}</option>)}</select>
      <select name="status" aria-label="备份状态"><option value="">全部状态</option><option value="available">可用</option>
        <option value="quarantined">已隔离</option><option value="deleting">删除中</option><option value="deleted">已删除</option></select>
      <select name="days" aria-label="保存时间范围"><option value="">全部时间</option><option value="7">最近 7 天</option><option value="30">最近 30 天</option><option value="90">最近 90 天</option></select>
      <details><summary>更多筛选</summary><div className="resources-actions">
      <select name="server_id" aria-label="筛选服务器"><option value="">所有服务器</option>{Array.isArray(servers.result?.data) && servers.result.data.map(w=><option key={w.id} value={w.id}>{w.name}</option>)}</select>
      <select name="plan_id" aria-label="筛选计划"><option value="">所有计划</option>{Array.isArray(plans.result?.data) && plans.result.data.map(w=><option key={w.id} value={w.id}>{w.name}</option>)}</select>
        <select name="template_id" aria-label="筛选项目模板"><option value="">所有模板</option>{Array.isArray(templates.result?.data) && templates.result.data.filter(t=>t.template_id).map(t=><option key={t.template_id} value={t.template_id}>{t.template_name}</option>)}</select>
        <input name="batch_id" type="search" aria-label="批次 ID" placeholder="按历史批次 ID查找"/>
      <select name="protected" aria-label="保护状态"><option value="">全部保护状态</option><option value="true">已保护</option><option value="false">未保护</option></select>
      </div></details>
      <button className="button" type="submit">筛选</button><button className="button ghost" type="reset">清除</button>
    </form>
    {operation && <Progress api={api} id={operation} refresh={refresh} finished={list.reload} clear={() => track("")} />}
    <ErrorNotice error={list.error?.cause} />
    {list.pending && !records && <p role="status">正在读取备份…</p>}
    {!list.error && !list.pending && !records?.length && <Empty title={params || term ? "没有匹配的备份" : "暂无业务备份"}
      description={params || term ? "清除筛选条件后重试。" : "导入已有文件，或在工作负载详情中立即备份。"} />}
    {!!records?.length && recoveryGroups(records).map(([key, group]) => <section className="panel backup-record-group backup-table-panel" key={key}>
      <header className="resources-toolbar"><div className="resources-actions"><h3>恢复点 · {group.title}</h3>{group.records[0].storage_mode && <span className="backup-pill">{describe(group.records[0].storage_mode)}</span>}<small className="muted">本页 {group.records.length} 份备份</small></div>
        {group.records[0].batch_id && <a href={backupRoute("batches", group.records[0].batch_id)}>查看执行批次</a>}</header>
      <ResourceTable label={"恢复点 "+group.title} columns={["工作负载", "文件状态", "实际归档大小", "归档格式", "独立盘", "主盘", "操作"]}>
        {group.records.map(r => <tr key={r.id}>
          <td><a className="resources-link" href={backupRoute("records", r.id)}>{r.workload_name || (r.source_kind === "import" ? "手动导入" : r.template_name || "未命名工作负载")}</a>
            <small>{r.server_name || "—"} · {r.template_name || "—"} · {r.version}</small></td>
          <td><Badge value={r.status} />{r.protected && <small>已保护</small>}<small>{formatDate(r.saved_at)}</small></td>
          <td>{archiveSize(r)}</td><td>{archiveFormat(r)}</td>
          <td>{tierStatus(r,"independent")}</td><td>{tierStatus(r,"primary")}</td>
          <td><a className="resources-link" href={backupRoute("records", r.id)}>查看详情</a></td>
        </tr>)}
      </ResourceTable>
    </section>)}
    <Pagination page={page} select={select} total={list.result?.meta?.total} />
    {importing && <ImportDialog api={api} close={() => show(false)} done={id => { show(false); track(id); }} />}
  </>;
}

export type DownloadFormat = "raw" | "tar_gz" | "tar";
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

// The browser owns the attachment stream; a protected exchange supplies a
// short-lived, single-use form POST ticket instead of the master key.
export async function nativeBackupDownload(
  api: Api, url: string, body: object, review: Preview | undefined,
  notify: (notice: Notification) => void,
): Promise<Receipt> {
  const preview = extractDownloadPreview(review);
  if (import.meta.env.MODE === "prototype") {
    const { data } = await api<{ sample: string }>(url + "-ticket", { ...jsonBody(body), method: "POST" });
    const link = document.createElement("a");
    link.download = preview.filename;
    link.href = URL.createObjectURL(new Blob([data.sample], { type: "text/plain" }));
    try { link.click(); } finally { setTimeout(() => URL.revokeObjectURL(link.href), 1000); }
    notify({ title: "已将原型样例交给浏览器", detail: "仅含合成说明，不能用于恢复。", tone: "blue" });
    return {};
  }
  const { data } = await api<{ ticket: string }>(url + "-ticket", { ...jsonBody(body), method: "POST" });
  if (!/^[a-f0-9]{64}$/.test(data.ticket)) throw new Error("Invalid download ticket.");
  const frame = document.createElement("iframe");
  frame.name = "backup-download-" + requestKey();
  frame.hidden = true;
  frame.title = "备份下载";
  // Attachments do not load a document. A JSON error before streaming does.
  frame.addEventListener("load", () => {
    try {
      const doc = frame.contentDocument;
      if (!doc || doc.URL === "about:blank") return;
      const response = JSON.parse(doc.body?.textContent ?? "{}");
      notify({ title: "无法开始下载", detail: response.error?.message || "请重新预览后重试。", tone: "red" });
    } catch {
      notify({ title: "无法开始下载", detail: "请重新预览后重试。", tone: "red" });
    } finally {
      try { if (frame.contentDocument?.URL !== "about:blank") frame.remove(); } catch { frame.remove(); }
    }
  });
  document.body.appendChild(frame);
  const form = document.createElement("form");
  form.method = "POST";
  form.action = "/api/v1/backup-native-download";
  form.target = frame.name;
  form.hidden = true;
  const field = document.createElement("input");
  field.type = "hidden";
  field.name = "ticket";
  field.value = data.ticket;
  form.appendChild(field);
  document.body.appendChild(form);
  try { form.submit(); } catch (e) { frame.remove(); throw e; } finally { form.remove(); }
  notify({ title: "下载已交给浏览器", detail: "请在浏览器下载列表查看进度或取消。", tone: "blue" });
  return {};
}

function Objects({ record, api, disabled, done }: { record: BackupRecord; api: Api; disabled: boolean; done: () => void }) {
  const root = path + "/" + encodeURIComponent(record.id);
  const notify = useNotify();
  const renderDownloadAction = (o: StoredObject, mode: "files" | "archive_member", label: string, primary = false) => {
    const key = o.id + ":" + mode;
    const previewBody = mode === "archive_member" ? { object_id: o.id, mode } : { object_id: o.id };
    return <BackupAction key={key} api={api} path={root + "/download"} previewPath={root + "/download-preview"} previewBody={previewBody}
      label={label} confirm="确认下载" primary={primary} disabled={disabled || o.status !== "available"}
      done={done} submit={(token, review) => nativeBackupDownload(api, root + "/download", { ...previewBody, confirm_token: token }, review, notify)}>
      <p className="project-warning">{plainRisk}</p>
      <p className="muted">确认后交给浏览器下载，进度与取消由浏览器管理。</p>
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
        <details><summary className="muted">技术信息</summary><small>存储 ID　{o.store_id} · 共 {o.backup_ids?.length ?? 1} 份备份{independent ? ` · 组总大小 ${formatSize(o.size_bytes)}` : ""}</small>
        <code className="muted">{independent && o.member_sha256 ? `成员 SHA-256　${o.member_sha256}` : `SHA-256　${o.digest}`}</code></details>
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
    {operation && <Progress api={api} id={operation} refresh={refresh} finished={() => { query.reload(); events.reload(); }} clear={() => track("")} />}
    {r && <>
      <section className="panel resources-panel">
        <header className="resources-toolbar"><div><h2>{r.workload_name || r.template_name || "手动导入"}</h2><p className="muted">{r.server_name || "—"}</p></div>
          <div className="resources-actions"><Badge value={r.status} />{r.protected && <Badge value="enabled" label="已保护" />}</div>
        </header>
        <dl className="backup-stats">
          <div><dt>模板与登记版本</dt><dd>{r.template_name || r.template_id} · {r.version}</dd></div>
          <div><dt>条目数</dt><dd>{r.entry_count != null ? `${r.entry_count} 项` : "—"}</dd></div>
          <div><dt>来源 / 发布修订</dt><dd>{r.source_verified ? "已核实" : "未核实"} · {r.deployed_revision ?? "—"}</dd></div>
          <div><dt>归档大小</dt><dd>{archiveSize(r)}</dd></div><div><dt>原始数据大小</dt><dd>{formatSize(r.size_bytes)}</dd></div>
          <div><dt>采集时间</dt><dd>{formatDate(r.data_at)}</dd></div>
          <div><dt>保存时间</dt><dd>{formatDate(r.saved_at)}</dd></div>
          {r.recovery_point && <div><dt>恢复点</dt><dd className="mono">{r.recovery_point}</dd></div>}
          {r.storage_mode && <div><dt>存储模式</dt><dd>{describe(r.storage_mode)}{r.dual_sync_status ? " · " + describe(r.dual_sync_status) : ""}</dd></div>}
          {r.compression && <div><dt>压缩格式</dt><dd>{r.compression === "none" ? "tar（无压缩）" : "tar.gz"}</dd></div>}
          <div><dt>文件校验</dt><dd>{r.verified_at ? formatDate(r.verified_at) : "未校验"}</dd></div>
          <div><dt>业务验证</dt><dd><Badge value={r.verification || "unverified"} /> {formatDate(r.business_verified_at)}</dd></div>
        </dl>
        <details><summary className="muted">技术信息</summary><p>备份 ID　<code>{r.id}</code></p><p>模板 ID　<code>{r.template_id}</code></p><code className="muted">清单 SHA-256　{r.manifest_digest}</code>
        {r.archive_digest && <code className="muted">归档 SHA-256　{r.archive_digest}</code>}</details>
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
