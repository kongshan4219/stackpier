import { SystemSettingsPage } from "./system-settings";
import { useDraftGuard } from "./draft-guard";
import type { Server } from "./types";
import { useNotify } from "./notifications";
import { useState } from "react";
import { BackupAction, PreviewSummary, Progress, backupRoute, describe, mutate, useOperation, type BackupProps, type Preview } from "./backup-common";
import { Dialog } from "./projects";
import { useResource } from "./resources";
import { RecordDetail, Records } from "./backup-records";
import { PlanDetail, Plans } from "./backup-plans";
import { BatchDetail, Batches } from "./backup-batches";
import { Badge, ErrorNotice, formatDate, formatSize } from "./ui";
import { jsonBody } from "./api";

type Store = { id: string; path: string; kind: string; destination_id?: string; device?: string; mount_point?: string;
  free_bytes?: number; min_free_bytes: number; status: string; reason?: string; applied_sequence?: number; readonly?: boolean };
type DiskInspectInfo = { path: string; exists: boolean; mount_point: string; device: string; filesystem: string; filesystem_type?: string; free_bytes: number; total_bytes: number; physical_disk: string; error?: string };
type PathInspection = { storage_mode: "single" | "dual"; primary: DiskInspectInfo; independent?: DiskInspectInfo; same_physical_disk: "yes" | "no" | "unknown" | "n/a"; warnings: string[] };
export type Storage = {
  storage_mode?: "single" | "dual";
  primary: Store;
  independent?: Store | null;
  path_inspection?: PathInspection;
  destinations: Store[];
  legacy_readonly?: boolean;
  limits: { max_item_bytes: number; max_entries: number; fetch_concurrency: number; archive_timeout_sec?: number };
  webhook_ids?: string[];
};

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
      旧版 M7 备份已进入只读冻结态（检测时间 {formatDate(status.legacy_detected_at)}）：已停用全部旧计划并禁止新备份、配置操作，仍可查询和下载导出旧记录。磁盘上的旧归档不会被自动删除。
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

function StorageRow({ item, primary, title, inspection }: { item: Store; primary?: boolean; title?: string; inspection?: DiskInspectInfo }) {
  const total = inspection?.total_bytes;
  const free = inspection?.free_bytes ?? item.free_bytes;
  const usage = total != null && total > 0 && free != null && free >= 0 && free <= total ? total-free : undefined;
  return <div className="backup-store panel">
    <div className="resources-toolbar"><h3>{title || item.destination_id || item.id}</h3>
      <div className="resources-actions"><Badge value={item.status} />
        {item.readonly && <Badge value="legacy_readonly" label="只读历史" />}
      </div>
    </div>
    {item.reason && <p className="project-warning">{describe(item.reason)}</p>}
    <div><small className="muted">{primary ? "保存历史归档" : title ? "保存最新有效恢复点" : describe(item.kind)}</small>
      <h2>{formatSize(free)} 可用</h2>
    </div>
    {usage != null && total != null && <div className="backup-phase-progress">
      <progress aria-label="磁盘使用量" max={total} value={usage}/>
      <div className="resources-toolbar muted"><small>已用 {formatSize(usage)}</small>
        <small>{Math.round(usage/total*100)}% 已使用 · {inspection?.filesystem_type || "文件系统未知"}</small>
      </div>
    </div>}
    <div className="backup-path"><small>{inspection?.device || item.device || "—"} · {inspection?.mount_point || item.mount_point || "—"}</small>
      <code>{item.path}</code></div>
    <details><summary>技术信息</summary>
      <dl className="backup-stats">
        <div><dt>总容量</dt><dd>{formatSize(total)}</dd></div>
        <div><dt>最低保留空间</dt><dd>{formatSize(item.min_free_bytes)}</dd></div>
      </dl>
      <small className="muted">库 ID　{item.id || "尚未绑定"}{primary && " · 已应用日志序号 "+(item.applied_sequence??"—")}</small>
    </details>
  </div>;
}

type LegacyConvertPreview = Preview & {
  plan?: {
    mode: "none" | "auto_single" | "manual_select";
    destinations: { id: string; kind: string; path: string }[];
    multi_rule_plans: string[];
    suggested_destination_id?: string;
    warnings: string[];
  };
};

type LegacyConvertResult = {
  storage_mode: "single" | "dual";
  backup_independent_dir?: string;
  readonly_legacy_ids: string[];
  simplified_plans: number;
};

function MigrateStorageDialog({ api, hasIndependent, disabled, onStarted }: {
  api: BackupProps["api"];
  hasIndependent: boolean;
  disabled?: boolean;
  onStarted: (opId: string) => void;
}) {
  const [open, setOpen] = useState(false);
  const [role, setRole] = useState<"primary" | "independent">("primary");
  const [newPath, setNewPath] = useState("");
  const [preview, setPreview] = useState<Preview>();
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>();

  async function runPreview() {
    if (!newPath.trim() || busy) return;
    setBusy(true); setError(undefined); setPreview(undefined);
    try {
      const { data } = await api<Preview>("/backup-storage/migrate-preview", {
        method: "POST",
        ...jsonBody({ target_role: role, new_path: newPath.trim() }),
      });
      setPreview(data);
    } catch (e) {
      setError(e);
    } finally {
      setBusy(false);
    }
  }

  async function runMigrate() {
    if (!preview?.confirm_token || preview.blockers?.length || busy) return;
    setBusy(true); setError(undefined);
    try {
      const r = await mutate<{ operation_id?: string }>(api, "/backup-storage/migrate", {
        target_role: role,
        new_path: newPath.trim(),
        confirm_token: preview.confirm_token,
      });
      setOpen(false);
      if (r.operation_id) onStarted(r.operation_id);
    } catch (e) {
      setError(e);
    } finally {
      setBusy(false);
    }
  }

  return <>
    <button type="button" className="button" disabled={disabled} onClick={() => { setOpen(true); setPreview(undefined); setError(undefined); }}>
      迁移存储目录
    </button>
    {open && <Dialog sheet title="迁移存储目录" busy={busy} close={() => setOpen(false)}>
      <div className="dialog-body backup-stack">
        <p>将现有备份目录逐文件校验复制到空的绝对路径，校验通过后自动切换配置与索引；<strong>源目录不会被删除</strong>，切换后支持一键回滚。</p>
        <div className="backup-grid">
          <label className="field">迁移目标
            <select value={role} disabled={busy} onChange={e => { setRole(e.target.value as "primary" | "independent"); setPreview(undefined); }}>
              <option value="primary">主备份目录（primary）</option>
              {hasIndependent && <option value="independent">独立备份目录（independent）</option>}
            </select>
          </label>
          <label className="field">新目录（空绝对路径）
            <input className="mono" value={newPath} disabled={busy} placeholder="/mnt/new-backup/stackpier"
              onChange={e => { setNewPath(e.target.value); setPreview(undefined); }} />
          </label>
        </div>
        <div className="resources-actions">
          <button type="button" className="button" disabled={busy || !newPath.trim()} onClick={() => void runPreview()}>
            {busy && !preview ? "正在核对…" : "预览迁移"}
          </button>
        </div>
        {preview && <PreviewSummary preview={preview} />}
        <ErrorNotice error={error} />
      </div>
      <footer className="dialog-actions">
        <button type="button" className="button" disabled={busy} onClick={() => setOpen(false)}>取消</button>
        <button type="button" className="button primary" disabled={busy || !preview?.confirm_token || !!preview.blockers?.length}
          onClick={() => void runMigrate()}>
          {busy && preview ? "正在提交…" : "确认迁移"}
        </button>
      </footer>
    </Dialog>}
  </>;
}

function LegacyConvertDialog({ api, disabled, onDone }: {
  api: BackupProps["api"];
  disabled?: boolean;
  onDone: (res: LegacyConvertResult) => void;
}) {
  const [open, setOpen] = useState(false);
  const [preview, setPreview] = useState<LegacyConvertPreview>();
  const [selected, setSelected] = useState("");
  const [simplifyPlans, setSimplifyPlans] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>();

  async function openDialog() {
    if (disabled || busy) return;
    setOpen(true); setPreview(undefined); setError(undefined); setBusy(true);
    try {
      const { data } = await api<LegacyConvertPreview>("/backup-storage/legacy-convert-preview", {
        method: "POST",
        ...jsonBody({}),
      });
      setPreview(data);
      setSelected(data.plan?.suggested_destination_id ?? "");
    } catch (e) {
      setError(e);
    } finally {
      setBusy(false);
    }
  }

  async function submit() {
    if (!preview?.confirm_token || preview.blockers?.length || busy) return;
    setBusy(true); setError(undefined);
    try {
      const res = await mutate<LegacyConvertResult>(api, "/backup-storage/legacy-convert", {
        confirm_token: preview.confirm_token,
        ...(selected ? { selected_destination_id: selected } : {}),
        simplify_plans: simplifyPlans,
      });
      setOpen(false);
      onDone(res);
    } catch (e) {
      setError(e);
    } finally {
      setBusy(false);
    }
  }

  return <>
    <button type="button" className="button" disabled={disabled} onClick={() => void openDialog()}>
      转换旧备份配置
    </button>
    {open && <Dialog sheet title="转换旧备份配置" busy={busy} close={() => setOpen(false)}>
      <div className="dialog-body backup-stack">
        <p>将旧版多目的地配置收敛为「主备份目录 + 可选单个独立备份目录」。未选中的旧目的地将转为只读历史库，<strong>不会删除任何旧归档文件</strong>。</p>
        {busy && !preview && <p role="status">正在核对旧配置…</p>}
        {preview && <>
          <PreviewSummary preview={preview} />
          <label className="field">选择提升为独立备份目录的旧目的地
            <select value={selected} disabled={busy} onChange={e => setSelected(e.target.value)}>
              <option value="">不提升（保持单盘模式，旧目的地全部只读）</option>
              {(preview.plan?.destinations ?? []).map(d => (
                <option key={d.id} value={d.id}>{d.id} · {d.path}</option>
              ))}
            </select>
          </label>
          <label className="instance-check">
            <input type="checkbox" checked={simplifyPlans} disabled={busy} onChange={e => setSimplifyPlans(e.target.checked)} />
            同时简化旧版多规则归档配置（保留原历史记录，不再按旧规则复制）
          </label>
        </>}
        <ErrorNotice error={error} />
      </div>
      <footer className="dialog-actions">
        <button type="button" className="button" disabled={busy} onClick={() => setOpen(false)}>取消</button>
        <button type="button" className="button primary" disabled={busy || !preview?.confirm_token || !!preview.blockers?.length}
          onClick={() => void submit()}>
          {busy && preview ? "正在转换…" : "确认转换"}
        </button>
      </footer>
    </Dialog>}
  </>;
}

function ServerCache({api, refresh, readOnly, operationId}: BackupProps) {
  const servers = useResource<Server[]>(api, "/servers", refresh);
  const [selected, select] = useState(operationId || "");
  const [draft, update] = useState<{backup_cache_root: string; backup_local_stream: boolean}>();
  const [saving, wait] = useState(false);
  const [error, fail] = useState<unknown>();
  const notify = useNotify();
  const guard = useDraftGuard(!!draft, "服务器备份缓存", saving);
  const server = servers.result?.data?.find(s => s.id === selected);
  const values = draft ?? {backup_cache_root:server?.backup_cache_root ?? "",backup_local_stream:!!server?.backup_local_stream};
  const disabled = readOnly || saving || !!servers.error || servers.pending;
  async function save() {
    if (!server || !draft || disabled) return;
    wait(true);
    fail(undefined);
    try {
      await api("/servers/" + encodeURIComponent(server.id), {method:"PATCH", ...jsonBody({...draft, backup_cache_root:draft.backup_cache_root.trim()})});
      guard.markSaved();
      update(undefined);
      notify({title:"备份缓存设置已保存",tone:"green"});
      location.hash = backupRoute("storage");
    } catch (cause) { fail(cause); }
    finally { wait(false); }
  }
  return <>
    <div className="backup-title"><a className="resources-link backup-back" href={backupRoute("storage")}>← 返回存储状态</a>
      <h2>服务器 · 备份缓存</h2><p className="muted">持久缓存属于目标服务器，归档目录属于管理端。</p></div>
    <section className="panel backup-stack backup-pad">
    <ErrorNotice error={error ?? servers.error?.cause} />
    <label className="field">目标服务器<select value={selected} disabled={saving} onChange={e=>{
      if (guard.allowDiscard()) { select(e.target.value); update(undefined); fail(undefined); }
    }}><option value="">选择服务器</option>{servers.result?.data?.map(s=><option key={s.id} value={s.id}>{s.name}</option>)}</select></label>
    {server && <>
      <label className="field">持久缓存根目录<input disabled={disabled} value={values.backup_cache_root}
        placeholder="/data/stackpier-cache" onChange={e=>update({...values,backup_cache_root:e.target.value})} /></label>
      <label className="instance-check"><input type="checkbox" disabled={disabled} checked={values.backup_local_stream}
        onChange={e=>update({...values,backup_local_stream:e.target.checked})} />允许本机安全流式直读（须经同机身份核验）</label>
      <p className="project-warning">缓存用于增量同步，不能作为可恢复的最终备份。</p>
      <div className="resources-actions cache-actions"><a className="button" href={backupRoute("storage")}>返回</a><button className="button primary" disabled={disabled || !draft} onClick={()=>void save()}>保存设置</button></div>
    </>}
    </section>
  </>;
}

export function StorageSettings({ api, refresh, readOnly, operationId }: BackupProps) {
  const query = useResource<Storage>(api, "/backup-storage", refresh);
  const storage = query.result?.data;
  const [operation, track] = useOperation("storage", "", operationId);
  const [lastMigrateOp, setLastMigrateOp] = useState("");
  const [rollingBack, setRollingBack] = useState(false);
  const [rollbackErr, setRollbackErr] = useState<unknown>();
  const notify = useNotify();

  async function rollbackMigration() {
    if (!lastMigrateOp || rollingBack) return;
    setRollingBack(true); setRollbackErr(undefined);
    try {
      await mutate(api, "/backup-storage/migrate-rollback", { operation_id: lastMigrateOp });
      notify({ title: "已回滚存储目录切换", detail: "config.json 与库索引已恢复至原目录。", tone: "amber" });
      setLastMigrateOp("");
      query.reload();
    } catch (e) {
      setRollbackErr(e);
    } finally {
      setRollingBack(false);
    }
  }

  return <>
    {operation && <Progress api={api} refresh={refresh} id={operation} finished={query.reload} clear={() => track("")} />}
    {lastMigrateOp && <section className="panel resources-panel">
      <div className="resources-toolbar">
        <span>最近一次存储迁移已完成（源目录已保留），如需恢复可回滚切换。</span>
        <button type="button" className="button danger" disabled={readOnly || rollingBack} onClick={() => void rollbackMigration()}>
          {rollingBack ? "正在回滚…" : "回滚切换"}
        </button>
      </div>
      <ErrorNotice error={rollbackErr} />
    </section>}
    <section className="resources-page backup-storage">
      <header className="resources-toolbar"><div><h2>存储设置</h2>
        <p className="muted">业务备份的存储位置、磁盘状态与保留策略。</p></div>
        <div className="resources-actions">
          <a className="button" href={backupRoute("storage","cache")}>服务器缓存设置</a>
          <a className="button" href={backupRoute("storage","settings")}>系统设置中配置</a>
          <BackupAction api={api} label="核对索引" confirm="确认核对" previewPath="/backup-storage/reconcile-preview"
            path="/backup-storage/reconcile" disabled={readOnly || query.pending || !storage?.primary || !!query.error}
            done={r => { track(r.operation_id ?? ""); query.reload(); }}>
            <p>核对库身份、日志与已发布文件。重建的索引不会恢复执行授权。</p>
          </BackupAction>
        </div>
      </header>
      <ErrorNotice error={query.error?.cause} />
      {query.pending && <p role="status">正在读取存储设置…</p>}
      {storage?.primary && <>
        <div className="panel resources-toolbar backup-pad">
          <strong>{storage.storage_mode === "dual" ? "双盘模式（独立盘优先归档，原样复制回主盘）" : "单盘模式（直接写入主备份目录）"}</strong>
          {storage.path_inspection?.same_physical_disk === "no" && storage.independent && <span className="backup-pill">两块不同物理磁盘</span>}
          {storage.path_inspection?.same_physical_disk === "yes" && " · 提示：主目录与独立目录位于同一物理盘，可能影响机械硬盘性能"}
          {storage.path_inspection?.same_physical_disk === "unknown" && " · 物理盘关系：未知"}
        </div>
        <div className="backup-disk-grid">
          {storage.independent && <StorageRow item={storage.independent} title="独立备份盘" inspection={storage.path_inspection?.independent} />}
          <StorageRow item={storage.primary} primary title="主备份盘" inspection={storage.path_inspection?.primary} />
        </div>
        <section className="panel backup-overview">
        <h3 className="backup-pad">默认限制与保留</h3>
        {storage.limits && <dl className="backup-stats">
          <div><dt>单项默认上限</dt><dd>{formatSize(storage.limits.max_item_bytes)}</dd></div>
          <div><dt>归档超时</dt><dd>{storage.limits.archive_timeout_sec ? storage.limits.archive_timeout_sec + " 秒" : "—"}</dd></div>
          <div><dt>主盘最低可用</dt><dd>{formatSize(storage.primary.min_free_bytes)}</dd></div>
          <div><dt>历史保留</dt><dd>按计划规定</dd></div>
        </dl>}
        {!storage.independent && <p className="muted">未配置独立备份目录，当前使用单盘模式。</p>}
        </section>
        <section className="panel backup-pad resources-toolbar">
        <div><h3>维护与迁移</h3><p className="muted">变更目录前请预览并校验迁移范围。旧版数据单独维护。</p></div>
        <div className="resources-actions">
          <MigrateStorageDialog api={api} hasIndependent={!!storage?.independent}
            disabled={readOnly || query.pending || !storage?.primary || !!query.error}
            onStarted={opId => { setLastMigrateOp(opId); track(opId); query.reload(); }} />
          {!!storage?.destinations?.length && <LegacyConvertDialog api={api}
            disabled={readOnly || query.pending || !!query.error}
            onDone={res => {
              notify({ title: "已完成旧备份配置转换", detail: `当前模式：${res.storage_mode === "dual" ? "双盘模式" : "单盘模式"} · 只读旧库：${res.readonly_legacy_ids?.length ?? 0} 个`, tone: "green" });
              query.reload();
            }} />}
          <a href="#/system-settings">完整系统设置</a>
        </div>
        </section>
        {!!storage.destinations?.length && <details><summary>旧版存储目的地</summary>{storage.destinations.map(d => <StorageRow key={d.destination_id || d.id} item={d} />)}</details>}
        {storage.legacy_readonly && <p className="project-warning">检测到旧版外部目的地配置，已保留为只读历史库以便恢复旧恢复点。</p>}
        <details className="panel backup-more"><summary>高级限制与通知</summary>
        {storage.limits && <p>最多 {storage.limits.max_entries?.toLocaleString("zh-CN")} 条 · 并发取回 {storage.limits.fetch_concurrency}</p>}
        <p>Webhook 通知目的地　{storage.webhook_ids?.join("、") || "无"}</p></details>
      </>}
    </section>
  </>;
}

export function BackupsPage(props: BackupProps) {
  const [view = "plans", id, operationId] = props.selectedId?.split(":") ?? [];
  const systemStatus = useResource<SystemStatus>(props.api, "/backup-system/status", props.refresh);
  const notify = useNotify();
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
    {isFrozen && status && <FrozenLegacyBanner
      api={props.api}
      status={status}
      readOnly={props.readOnly}
      onSwitched={res => { notify({ title: "已切换到新版备份模型", detail: res.notice + (res.preserved_archive_paths?.length ? "\n磁盘保留的旧归档路径：" + res.preserved_archive_paths.join("、") : ""), tone: "green", persistent: true }); systemStatus.reload(); }}
    />}
    {view === "storage" && id === "cache" ? <ServerCache {...resource} />
      : view === "storage" && id === "settings" ? <SystemSettingsPage {...resource} backupOnly />
      : view === "storage" ? <StorageSettings {...resource} />
      : view === "batches" ? id ? <BatchDetail key={id} {...resource} /> : <Batches {...resource} />
      : view === "records" ? id ? <RecordDetail key={id} {...resource} downloadReadOnly={!!props.readOnly} /> : <Records {...resource} />
      : id ? <PlanDetail key={id} {...resource} /> : <Plans {...resource} />}
  </div>;
}
