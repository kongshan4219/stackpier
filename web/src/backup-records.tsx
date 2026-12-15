import { useState } from "react";
import { jsonBody, type Api } from "./api";
import { BackupAction, Pagination, Progress, backupRoute, describe, plainRisk, requestKey, useOperation, type BackupProps, type Receipt } from "./backup-common";
import { ImportDialog } from "./backup-import";
import { RestoreButtons } from "./backup-restore";
import { ResourceTable, useResource } from "./resources";
import { Badge, Empty, ErrorNotice, formatDate, formatSize, Icon } from "./ui";

type StoredObject = {
  id: string; kind: string; store_id: string; destination_id?: string; status: string; size_bytes: number;
  digest: string; backup_ids: string[];
};
export type BackupRecord = {
  id: string; source_kind: string; workload_id?: string; workload_name?: string; server_id?: string; server_name?: string;
  template_id: string; template_name?: string; method_id?: string; format_id: string; format_version: number; plan_id?: string;
  batch_id?: string; content_mode: string; manifest_digest: string; status: string; version: number; deployed_revision?: number;
  revision: number; size_bytes: number; protected: boolean; source_verified: boolean; data_at?: string; saved_at: string;
  verified_at?: string; verification?: string; business_verified_at?: string; external_dependencies?: string[]; objects?: StoredObject[];
};
type BackupEvent = { operation_id: string; sequence: number; kind: string; reason?: string; created_at: string };
const path = "/workload-backups";
const filters = { workload_id: "实例 ID", server_id: "服务器 ID", template_id: "模板 ID", plan_id: "计划 ID", batch_id: "批次 ID", format_id: "格式" };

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
      <input name="query" type="search" aria-label="筛选值" placeholder="输入完整 ID 或格式" />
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
    {!!records?.length && <ResourceTable label="备份记录" columns={["来源", "项目模板 · 版本", "格式", "采集 / 保存时间", "大小", "状态"]}>
      {records.map(r => <tr key={r.id}>
        <td><a className="resources-link" href={backupRoute("records", r.id)}>{r.workload_name || (r.source_kind === "import" ? "手动导入" : r.workload_id)}</a>
          <small>{r.server_name || r.id}</small></td>
        <td>{r.template_name || r.template_id}<small>{r.version}</small></td>
        <td>{r.format_id} · v{r.format_version}<small>{describe(r.content_mode)}</small></td>
        <td>{formatDate(r.data_at)}<small>{formatDate(r.saved_at)}</small></td>
        <td>{formatSize(r.size_bytes)}</td>
        <td><Badge value={r.status} />{r.protected && <small>已保护</small>}</td>
      </tr>)}
    </ResourceTable>}
    <Pagination page={page} select={select} total={list.result?.meta?.total} />
    {importing && <ImportDialog api={api} close={() => show(false)} done={id => { show(false); track(id); }} />}
  </>;
}

async function download(api: Api, url: string, body: object, size: number, id: string) {
  const picker = (window as Window & { showSaveFilePicker?: (opts: { suggestedName: string }) => Promise<FileSystemFileHandle> }).showSaveFilePicker;
  const limit = 32 * 1024 * 1024;
  const tooLarge = new Error("此浏览器无法流式保存大文件。请在 HTTPS 或本机地址使用支持文件保存选择器的浏览器。");
  if (!picker && size > limit) throw tooLarge;
  const handle = await picker?.call(window, { suggestedName: id + ".backup" });
  const request = jsonBody(body);
  const headers = new Headers(request.headers);
  headers.set("Accept", "application/octet-stream");
  headers.set("Idempotency-Key", requestKey());
  const { data } = await api<Response>(url, { ...request, headers, method: "POST" });
  if (!data.body) throw new Error("下载中断，请检查审计记录。");
  if (handle) {
    await data.body.pipeTo(await handle.createWritable());
  } else {
    const blocks: BlobPart[] = [];
    let total = 0;
    await data.body.pipeTo(new WritableStream({ write(chunk: Uint8Array) {
      total += chunk.byteLength;
      if (total > limit) throw tooLarge;
      blocks.push(chunk.slice());
    } }));
    const link = document.createElement("a");
    link.href = URL.createObjectURL(new Blob(blocks, { type: "application/octet-stream" }));
    link.download = data.headers.get("Content-Disposition")?.match(/filename="?([^";]+)/i)?.[1] || id + ".backup";
    link.click();
    window.setTimeout(() => URL.revokeObjectURL(link.href), 30000);
  }
  return {};
}

function Objects({ record, api, disabled, done }: { record: BackupRecord; api: Api; disabled: boolean; done: () => void }) {
  const root = path + "/" + encodeURIComponent(record.id);
  return <section className="panel resources-panel"><header className="resources-toolbar"><h2>文件与副本</h2></header>
    {record.objects?.map(o => <div className="backup-section backup-stack" key={o.id}>
      <div className="resources-toolbar">
        <div><strong>{describe(o.kind)} · {o.destination_id || "主库"}</strong>　{formatSize(o.size_bytes)}　<Badge value={o.status} /></div>
        <div className="resources-actions">
          {(o.kind === "original" ? ["member"] : ["member", "package"]).map(scope => {
            const params = { object_id: o.id, scope };
            return <BackupAction key={scope} api={api} path={root + "/download"} previewPath={root + "/download-preview"} previewBody={params}
              label={scope === "package" ? "下载完整归档" : "下载此备份"} confirm="确认下载" disabled={disabled || o.status !== "available"}
              done={done} submit={token => download(api, root + "/download", { ...params, confirm_token: token }, scope === "package" ? o.size_bytes : record.size_bytes, record.id)}>
              <p className="project-warning">{plainRisk}</p>
              {scope === "package" && <p>完整归档可能还包含其他实例的数据，请核对下列成员。</p>}
            </BackupAction>;
          })}
        </div>
      </div>
      <small>存储 ID　{o.store_id} · 共 {o.backup_ids?.length ?? 1} 份备份</small>
      <code className="muted">SHA-256　{o.digest}</code>
    </div>)}
    {!record.objects?.length && <p className="muted">没有可读取的文件。</p>}
  </section>;
}

export function RecordDetail({ api, refresh, readOnly, selectedId, operationId }: BackupProps) {
  const base = path + "/" + encodeURIComponent(selectedId!);
  const query = useResource<BackupRecord>(api, base, refresh);
  const [page, select] = useState(0);
  const events = useResource<BackupEvent[]>(api, base + "/events?limit=20&offset=" + page * 20, refresh);
  const [operation, track] = useOperation("records", selectedId, operationId);
  const r = query.result?.data;
  const disabled = !!readOnly || !!query.error || query.pending || r?.status === "deleted";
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
          <div><dt>格式与内容</dt><dd>{r.format_id} · v{r.format_version} · {describe(r.content_mode)}</dd></div>
          <div><dt>来源 / 发布修订</dt><dd>{r.source_verified ? "已核实" : "未核实"} · {r.deployed_revision ?? "—"}</dd></div>
          <div><dt>大小</dt><dd>{formatSize(r.size_bytes)}</dd></div>
          <div><dt>采集时间</dt><dd>{formatDate(r.data_at)}</dd></div>
          <div><dt>保存时间</dt><dd>{formatDate(r.saved_at)}</dd></div>
          <div><dt>文件校验</dt><dd>{r.verified_at ? formatDate(r.verified_at) : "未校验"}</dd></div>
          <div><dt>业务验证</dt><dd><Badge value={r.verification || "unverified"} /> {formatDate(r.business_verified_at)}</dd></div>
        </dl>
        <code className="muted">清单 SHA-256　{r.manifest_digest}</code>
        {!!r.external_dependencies?.length && <p>外部依赖　{r.external_dependencies.join("、")}</p>}
        <div className="resources-actions">
          {r.batch_id && <a className="button" href={backupRoute("batches", r.batch_id)}>查看批次</a>}
          <RestoreButtons api={api} id={r.id} disaster={r.content_mode === "disaster"} disabled={disabled || r.status !== "available"} done={done} />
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
      <Objects api={api} record={r} disabled={disabled || r.status !== "available"} done={events.reload} />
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
