import { useState } from "react";
import { BackupAction, PreviewSummary, Progress, backupRoute, describe, mutate, useOperation, type BackupProps, type Preview } from "./backup-common";
import { Dialog } from "./projects";
import { useResource } from "./resources";
import { RecordDetail, Records } from "./backup-records";
import { PlanDetail, Plans } from "./backup-plans";
import { BatchDetail, Batches } from "./backup-batches";
import { Badge, ErrorNotice, formatDate, formatSize, Icon } from "./ui";

type Store = { id: string; path: string; kind: string; destination_id?: string; device?: string; mount_point?: string;
  free_bytes?: number; min_free_bytes: number; status: string; reason?: string; applied_sequence?: number };
export type Storage = { primary: Store; destinations: Store[]; limits: { max_item_bytes: number; max_entries: number; fetch_concurrency: number };
  webhook_ids?: string[] };

type SystemStatus = {
  mode: string;
  schema_generation: number;
  legacy_detected_at?: string;
  legacy_summary?: Record<string, number>;
  switched_at?: string;
};
type SwitchV2Result = {
  mode: string;
  switched_at: string;
  cleared_metadata: Record<string, number>;
  preserved_archive_paths: string[];
  notice: string;
};

function FrozenLegacyBanner({ api, status, readOnly, onSwitched }: {
  api: BackupProps["api"];
  status: SystemStatus;
  readOnly?: boolean;
  onSwitched: (res: SwitchV2Result) => void;
}) {
  const [open, setOpen] = useState(false);
  const [exported, setExported] = useState(false);
  const [phrase, setPhrase] = useState("");
  const [preview, setPreview] = useState<Preview>();
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>();
  const summary = Object.entries(status.legacy_summary ?? {}).filter(([, n]) => n > 0);

  async function openSwitch() {
    if (readOnly || busy) return;
    setOpen(true); setExported(false); setPhrase(""); setPreview(undefined); setError(undefined);
    setBusy(true);
    try {
      const { data } = await api<Preview>("/backup-system/switch-v2/preview", { method: "POST" });
      setPreview(data);
    } catch (e) {
      setError(e);
    } finally {
      setBusy(false);
    }
  }

  async function confirmSwitch() {
    if (readOnly || busy || !preview?.confirm_token || !exported || phrase !== "SWITCH_TO_V2") return;
    setBusy(true); setError(undefined);
    try {
      const res = await mutate<SwitchV2Result>(api, "/backup-system/switch-v2", {
        confirm_exported: exported,
        confirm_phrase: phrase,
        confirm_token: preview.confirm_token,
      });
      setOpen(false);
      onSwitched(res);
    } catch (e) {
      setError(e);
    } finally {
      setBusy(false);
    }
  }

  return <section className="project-progress backup-stack" role="alert" aria-label="旧版只读冻结提示">
    <div className="resources-toolbar">
      <div className="resources-actions">
        <Badge value="frozen_legacy" label="旧版只读冻结" />
        <strong>检测到旧版 M7 备份数据</strong>
      </div>
      <button type="button" className="button danger" disabled={readOnly} onClick={() => void openSwitch()}>
        切换到新版
      </button>
    </div>
    <p className="project-warning">
      旧版 M7 备份已进入只读冻结态（检测时间 {formatDate(status.legacy_detected_at)}）：已停用全部旧计划并禁止新备份、配置与审批操作，仍可查询和下载导出旧记录。磁盘上的旧归档不会被自动删除。
    </p>
    {!!summary.length && <p className="muted">旧版元数据摘要：{summary.map(([k, n]) => `${k}: ${n}`).join(" · ")}</p>}
    {open && <Dialog sheet title="切换到新版备份模型" busy={busy} close={() => setOpen(false)}>
      <div className="dialog-body backup-stack">
        <p>切换仅清理旧版 SQLite 索引元数据并启用新版零配置脚本备份模型，<strong>绝不会删除磁盘上已有的旧归档文件</strong>。</p>
        {busy && !preview && <p role="status">正在核对切换范围…</p>}
        {preview && <PreviewSummary preview={preview} />}
        <label className="instance-check">
          <input type="checkbox" checked={exported} onChange={e => setExported(e.target.checked)} />
          我已确认导出所需旧版备份数据
        </label>
        <label className="field">
          输入 <code>SWITCH_TO_V2</code> 以确认切换
          <input autoComplete="off" value={phrase} onChange={e => setPhrase(e.target.value)} placeholder="SWITCH_TO_V2" />
        </label>
        <ErrorNotice error={error} />
      </div>
      <footer className="dialog-actions">
        <button type="button" className="button" disabled={busy} onClick={() => setOpen(false)}>取消</button>
        <button type="button" className="button danger"
          disabled={busy || !preview?.confirm_token || !!preview.blockers?.length || !exported || phrase !== "SWITCH_TO_V2"}
          onClick={() => void confirmSwitch()}>
          {busy ? "正在切换…" : "确认切换"}
        </button>
      </footer>
    </Dialog>}
  </section>;
}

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
  const systemStatus = useResource<SystemStatus>(props.api, "/backup-system/status", props.refresh);
  const [switchNotice, setSwitchNotice] = useState<SwitchV2Result>();
  const status = systemStatus.result?.data;
  const isFrozen = status?.mode === "frozen_legacy";
  const effectiveReadOnly = !!props.readOnly || isFrozen;
  const resource = { ...props, selectedId: id, operationId, readOnly: effectiveReadOnly };
  return <div className="resources-page backup-page">
    <nav className="backup-tabs" aria-label="备份管理页面">
      <a href={backupRoute("plans")} aria-current={view === "plans" ? "page" : undefined}>备份计划</a>
      <a href={backupRoute("batches")} aria-current={view === "batches" ? "page" : undefined}>执行批次</a>
      <a href={backupRoute("records")} aria-current={view === "records" ? "page" : undefined}>备份记录</a>
      <a href={backupRoute("storage")} aria-current={view === "storage" ? "page" : undefined}>存储设置</a>
    </nav>
    {switchNotice && <section className="project-progress backup-stack" role="status">
      <strong>已切换到新版备份模型</strong>
      <p>{switchNotice.notice}</p>
      {!!switchNotice.preserved_archive_paths?.length && <p className="muted">
        磁盘保留的旧归档路径：{switchNotice.preserved_archive_paths.join("、")}
      </p>}
    </section>}
    {isFrozen && status && <FrozenLegacyBanner
      api={props.api}
      status={status}
      readOnly={props.readOnly}
      onSwitched={res => { setSwitchNotice(res); systemStatus.reload(); }}
    />}
    {view === "storage" ? <StorageSettings {...resource} />
      : view === "batches" ? id ? <BatchDetail key={id} {...resource} /> : <Batches {...resource} />
      : view === "records" ? id ? <RecordDetail key={id} {...resource} downloadReadOnly={!!props.readOnly} /> : <Records {...resource} />
      : id ? <PlanDetail key={id} {...resource} /> : <Plans {...resource} />}
  </div>;
}
