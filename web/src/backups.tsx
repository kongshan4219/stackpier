import { BackupAction, Progress, backupRoute, describe, useOperation, type BackupProps } from "./backup-common";
import { useResource } from "./resources";
import { RecordDetail, Records } from "./backup-records";
import { PlanDetail, Plans } from "./backup-plans";
import { BatchDetail, Batches } from "./backup-batches";
import { Badge, ErrorNotice, formatSize, Icon } from "./ui";

type Store = { id: string; path: string; kind: string; destination_id?: string; device?: string; mount_point?: string;
  free_bytes?: number; min_free_bytes: number; status: string; reason?: string; applied_sequence?: number };
export type Storage = { primary: Store; destinations: Store[]; limits: { max_item_bytes: number; max_entries: number; fetch_concurrency: number };
  webhook_ids?: string[] };

function StorageRow({ item, primary }: { item: Store; primary?: boolean }) {
  return <div className="backup-store">
    <div className="resources-actions">
      <Icon name={primary ? "database" : "hard-drive"} />
      <h3>{primary ? "业务备份库" : item.destination_id || item.id}</h3>
      <Badge value={item.status} />
      {!primary && <span className="muted">{describe(item.kind)}</span>}
    </div>
    <code>{item.path}</code>
    {item.reason && <p className="project-warning">{describe(item.reason)}</p>}
    <dl className="backup-stats">
      <div><dt>可用空间</dt><dd>{formatSize(item.free_bytes)}</dd></div>
      <div><dt>最低保留空间</dt><dd>{formatSize(item.min_free_bytes)}</dd></div>
      <div><dt>设备 · 挂载点</dt><dd>{item.device || "—"} · {item.mount_point || "—"}</dd></div>
      {primary && <div><dt>已应用日志序号</dt><dd>{item.applied_sequence ?? "—"}</dd></div>}
    </dl>
    <small className="muted">库 ID　{item.id || "尚未绑定"}</small>
  </div>;
}

export function StorageSettings({ api, refresh, readOnly, operationId }: BackupProps) {
  const query = useResource<Storage>(api, "/backup-storage", refresh);
  const storage = query.result?.data;
  const [operation, track] = useOperation("storage", "", operationId);
  return <>
    {operation && <Progress api={api} refresh={refresh} id={operation} finished={query.reload} />}
    <section className="panel resources-panel">
      <header className="resources-toolbar"><div><h2>存储设置</h2>
        <p className="muted">管理机通过 config.json 配置存储。系统更新快照与业务备份分别保管。</p></div>
        <BackupAction api={api} label="核对索引" primary confirm="确认核对" previewPath="/backup-storage/reconcile-preview"
          path="/backup-storage/reconcile" disabled={readOnly || query.pending || !storage?.primary || !!query.error}
          done={r => { track(r.operation_id ?? ""); query.reload(); }}>
          <p>核对库身份、日志与已发布文件。重建的索引不会恢复执行授权。</p>
        </BackupAction>
      </header>
      <ErrorNotice error={query.error?.cause} />
      {query.pending && <p role="status">正在读取存储设置…</p>}
      {storage?.primary && <>
        <StorageRow item={storage.primary} primary />
        {storage.destinations?.map(d => <StorageRow key={d.destination_id || d.id} item={d} />)}
        {!storage.destinations?.length && <p className="muted">尚未配置副本目的地。可在管理机登记目录、挂载盘或同步目录。</p>}
        {storage.limits && <p>单项上限 {formatSize(storage.limits.max_item_bytes)} · 最多 {storage.limits.max_entries?.toLocaleString("zh-CN")} 条 · 并发取回 {storage.limits.fetch_concurrency}</p>}
        <p>Webhook 通知目的地　{storage.webhook_ids?.join("、") || "无"}</p>
      </>}
    </section>
  </>;
}

export function BackupsPage(props: BackupProps) {
  const [view = "plans", id, operationId] = props.selectedId?.split(":") ?? [];
  const resource = { ...props, selectedId: id, operationId };
  return <div className="resources-page backup-page">
    <nav className="backup-tabs" aria-label="备份管理页面">
      <a href={backupRoute("plans")} aria-current={view === "plans" ? "page" : undefined}>备份计划</a>
      <a href={backupRoute("batches")} aria-current={view === "batches" ? "page" : undefined}>执行批次</a>
      <a href={backupRoute("records")} aria-current={view === "records" ? "page" : undefined}>备份记录</a>
      <a href={backupRoute("storage")} aria-current={view === "storage" ? "page" : undefined}>存储设置</a>
    </nav>
    {view === "storage" ? <StorageSettings {...resource} />
      : view === "batches" ? id ? <BatchDetail key={id} {...resource} /> : <Batches {...resource} />
      : view === "records" ? id ? <RecordDetail key={id} {...resource} /> : <Records {...resource} />
      : id ? <PlanDetail key={id} {...resource} /> : <Plans {...resource} />}
  </div>;
}
