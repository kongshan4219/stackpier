import { useNotify } from "./notifications";
import { useEffect, useState } from "react";
import type { Api } from "./api";
import { BackupAction, backupRoute, describe, mutate, plainRisk, type BackupProps } from "./backup-common";
import { Dialog } from "./projects";
import type { Assignment } from "./backup-plan-editor";
import { archiveSize, tierStatus, type BackupRecord } from "./backup-records";
import { ResourceTable, useResource } from "./resources";
import { Badge, ErrorNotice, formatDate, formatSize } from "./ui";

type TemplateBackupConfig = {
  template_id: string;
  revision: number;
  enabled: boolean;
  run_as: string;
  requires_running: boolean;
  container_access: boolean;
  env_names: string[];
  timeout_sec: number;
  max_bytes: number;
  updated_at?: string;
};
type BackupLimits = {
  max_item_bytes: number;
  max_entries: number;
  export_timeout_sec: number;
  fetch_concurrency: number;
};
type TemplateVersionStatus = {
  template_id: string;
  template_version: number;
  status: string;
  has_backup_script: boolean;
  has_restore_script: boolean;
  security_config_digest?: string;
  reasons?: string[];
};
type TemplateBackupConfigView = {
  config: TemplateBackupConfig;
  limits: BackupLimits;
  versions: TemplateVersionStatus[];
};
type Options = {
  workload_id: string;
  deployed_version?: number;
  deployed_revision?: number;
  supported: boolean;
  config?: TemplateBackupConfig;
  effective_config?: { compression: string; cache_enabled: boolean; max_bytes: number; export_timeout_sec: number; archive_timeout_sec: number };
  script_status?: TemplateVersionStatus;
  last_saved_at?: string;
  last_verified_at?: string;
  reason?: string;
  plans?: string[];
};

function ConfigSummary({ cfg, scriptStatus, effective }: { cfg?: TemplateBackupConfig; scriptStatus?: TemplateVersionStatus; effective?: Options["effective_config"] }) {
  if (!cfg && !scriptStatus) return null;
  return <div className="project-progress backup-stack">
    {scriptStatus && <div className="resources-actions">
      <Badge value={scriptStatus.status} label={describe(scriptStatus.status)} />
      <span>{scriptStatus.has_backup_script ? "含 backup.sh" : "缺 backup.sh"}</span>
      <span>{scriptStatus.has_restore_script ? "含 restore.sh" : "无 restore.sh（支持下载或安全解压）"}</span>
    </div>}
    {scriptStatus?.status === "unavailable" && !!scriptStatus.reasons?.length && <p className="project-warning">
      不可用原因：{scriptStatus.reasons.map(describe).join("、")}
    </p>}
    {cfg && <>
      <p>执行身份 root · 复用服务器 SSH 连接</p>
      {!!cfg.env_names?.length && <p>透传环境变量　{cfg.env_names.join("、")}</p>}
      {effective ? <>
        <div className="resources-actions"><span>{effective.compression === "none" ? "不压缩 tar" : "tar.gz"}</span><span>{effective.cache_enabled ? "持久增量缓存" : "临时输出"}</span></div>
        <small>单项上限 {formatSize(effective.max_bytes)} · 导出 / 归档超时 {effective.export_timeout_sec} / {effective.archive_timeout_sec} 秒</small>
      </> : <small>模板兼容上限 {formatSize(cfg.max_bytes)} · 导出超时 {cfg.timeout_sec} 秒（工作负载可覆写）</small>}
    </>}
  </div>;
}

// Template versions may advertise backup capability from registered script
// metadata. The actual execution path still verifies the complete snapshot.
export function TemplateBackupStatus({ api, refresh, selectedId, version }: BackupProps & { version: number }) {
  const query = useResource<TemplateBackupConfigView>(api, "/project-templates/" + encodeURIComponent(selectedId!) + "/backup-config", refresh);
  const status = query.result?.data?.versions?.find(v => v.template_version === version);
  if (query.error) return <span className="resources-actions"><ErrorNotice error={query.error.cause} /><button className="button" onClick={query.reload}>重新读取</button></span>;
  if (!status) return <span className="muted">{query.pending ? "正在检查备份脚本…" : "未登记备份脚本"}</span>;
  return <span className="resources-actions" aria-label="备份脚本状态">
    <Badge value={status.status === "available" ? "available" : "unavailable"} label={status.status === "available" ? "支持备份" : "备份不可用"} />
    {status.status !== "available" && !!status.reasons?.length && <small className="project-warning">不可用原因：{status.reasons.map(describe).join("、")}</small>}
    {status.has_restore_script && <small className="muted">支持脚本恢复</small>}
  </span>;
}

// Read-only compatibility view for callers that still use the prior dialog.
export function TemplateBackupDialog({ close, ...props }: BackupProps & { version: number; close: () => void }) {
  return <Dialog sheet title="备份脚本" busy={false} close={close}><div className="dialog-body backup-stack">
    <p>模板根目录存在 <code>backup.sh</code> 即支持备份；执行时复用服务器 root SSH 连接。<code>restore.sh</code> 可选。</p>
    <TemplateBackupStatus {...props} />
  </div></Dialog>;
}

export function BackupMemberOptions({ api, id, children }: {
  api: Api; id: string; children: (format: string, summary: React.ReactNode) => React.ReactNode;
}) {
  const query = useResource<Options>(api, "/workloads/" + encodeURIComponent(id) + "/backup-options", 0);
  const data = query.result?.data;
  const compression = data?.effective_config?.compression;
  return children(compression === "none" ? "tar" : compression === "gzip" ? "tar.gz" : "—", <>
    <ErrorNotice error={query.error?.cause} />
    {query.pending && <p role="status">正在核对已部署版本…</p>}
    {data && <>
      <p>已部署版本 {data.deployed_version ?? "—"} · 发布修订 {data.deployed_revision ?? "—"}</p>
      {data.reason && !data.supported && <p className="project-warning">{describe(data.reason)}</p>}
      <ConfigSummary cfg={data.config} scriptStatus={data.script_status} effective={data.effective_config} />
      {!data.supported && <p className="muted">请核对项目模板中的 backup.sh，并部署对应版本。</p>}
    </>}
  </>);
}

export type WorkloadBackupCfg = {
  workload_id: string;
  revision: number;
  compression: "gzip" | "none";
  cache_enabled: boolean;
  max_bytes: number;
  export_timeout_sec: number;
  archive_timeout_sec: number;
  updated_at?: string;
};

export function WorkloadBackupConfigPanel({ api, id, readOnly, onCancel, onSaved }: { onCancel?: () => void; onSaved?: () => void; api: Api; id: string; readOnly?: boolean }) {
  const path = "/workloads/" + encodeURIComponent(id) + "/backup-config";
  const query = useResource<WorkloadBackupCfg>(api, path, 0);
  const cfg = query.result?.data;
  const [compression, setCompression] = useState<"gzip" | "none">("gzip");
  const [cacheEnabled, setCacheEnabled] = useState(false);
  const [maxBytes, setMaxBytes] = useState(0);
  const [exportTimeout, setExportTimeout] = useState(0);
  const [archiveTimeout, setArchiveTimeout] = useState(0);
  const [saving, setSaving] = useState(false);
  const [customLimit, setCustomLimit] = useState(false);
  const [customTimeout, setCustomTimeout] = useState(false);
  const [err, setErr] = useState<unknown>();
  const notify = useNotify();

  useEffect(() => {
    if (!cfg) return;
    setCompression(cfg.compression === "none" ? "none" : "gzip");
    setCacheEnabled(!!cfg.cache_enabled);
    setCustomLimit(!!cfg.max_bytes);
    setCustomTimeout(!!cfg.export_timeout_sec || !!cfg.archive_timeout_sec);
    setMaxBytes(cfg.max_bytes || 0);
    setExportTimeout(cfg.export_timeout_sec || 0);
    setArchiveTimeout(cfg.archive_timeout_sec || 0);
  }, [cfg?.revision, cfg?.updated_at]);

  async function save() {
    if (!cfg || saving || readOnly) return;
    setSaving(true); setErr(undefined);
    try {
      await mutate(api, path, {
        revision: cfg.revision,
        compression,
        cache_enabled: cacheEnabled,
        max_bytes: customLimit ? Number(maxBytes) || 0 : 0,
        export_timeout_sec: customTimeout ? Number(exportTimeout) || 0 : 0,
        archive_timeout_sec: customTimeout ? Number(archiveTimeout) || 0 : 0,
      }, "PUT");
      notify({ title: "工作负载备份设置已保存", tone: "green" });
      query.reload();
      onSaved?.();
    } catch (e) {
      setErr(e);
    } finally {
      setSaving(false);
    }
  }

  return <div className="workload-backup-policy backup-stack">
    <strong>备份策略</strong>
    <ErrorNotice error={query.error?.cause ?? err} />
    {query.pending && <p role="status">正在读取工作负载备份设置…</p>}
    {cfg && <>
      <details><summary>高级配置 · 归档压缩与持久缓存</summary>
      <div className="resources-actions">
        <label className="field">归档压缩
          <select value={compression} disabled={readOnly || saving} onChange={e => setCompression(e.target.value as "gzip" | "none")}>
            <option value="gzip">开启压缩（tar.gz，默认）</option>
            <option value="none">关闭压缩（tar，适合已压缩/大体积数据）</option>
          </select>
        </label>
        <label className="instance-check">
          <input type="checkbox" checked={cacheEnabled} disabled={readOnly || saving} onChange={e => setCacheEnabled(e.target.checked)} />
          启用持久增量缓存（STACKPIER_BACKUP_CACHE_DIR）
        </label>
      </div>
      </details>
      <div className="backup-stack">
        <label className="field">容量上限<select disabled={readOnly || saving} value={customLimit ? "custom" : "inherit"} onChange={e=>setCustomLimit(e.target.value==="custom")}>
          <option value="inherit">继承系统默认</option><option value="custom">自定义</option>
        </select></label>
        {customLimit && <label className="field">大小上限覆写（字节） · {maxBytes ? "自定义" : "继承系统默认"}
          <input type="number" min={0} value={maxBytes} disabled={readOnly || saving} onChange={e => setMaxBytes(Number(e.target.value) || 0)} />
        </label>}
        <label className="field">执行超时<select disabled={readOnly || saving} value={customTimeout ? "custom" : "inherit"} onChange={e=>setCustomTimeout(e.target.value==="custom")}>
          <option value="inherit">继承系统默认</option><option value="custom">自定义</option>
        </select></label>
        {customTimeout && <><label className="field">导出超时覆写（秒） · {exportTimeout ? "自定义" : "继承系统默认"}
          <input type="number" min={0} value={exportTimeout} disabled={readOnly || saving} onChange={e => setExportTimeout(Number(e.target.value) || 0)} />
        </label>
        <label className="field">归档/复制超时覆写（秒） · {archiveTimeout ? "自定义" : "继承系统默认"}
          <input type="number" min={0} value={archiveTimeout} disabled={readOnly || saving} onChange={e => setArchiveTimeout(Number(e.target.value) || 0)} />
        </label></>}
      </div>
      <div className="resources-actions">
        {onCancel && <button type="button" className="button" disabled={saving} onClick={onCancel}>取消</button>}
        <button type="button" className="button primary" disabled={readOnly || saving} onClick={() => void save()}>
          {saving ? "正在保存…" : "保存备份设置"}
        </button>
      </div>
    </>}
  </div>;
}

function RunBackup({api, base, disabled, options, name}: {name?: string; api: Api; base: string; disabled?: boolean; options?: Options}) {
  const effective = options?.effective_config;
  return <BackupAction api={api} primary disabled={disabled} label="立即备份"
    page={name ? {title:"立即备份 " + name, back:"返回工作负载备份", description:"执行前核对备份方法、路径及影响"} : undefined} confirm="确认备份" path={base + "/backups"}
    previewPath={base + "/backup-preview"} previewBody={{}} body={{}} done={r => { location.hash = backupRoute("batches", r.batch_id || r.id); }}>
    <dl className="backup-scope">
      <div><dt>备份脚本</dt><dd>backup.sh · 已部署版本 {options?.deployed_version ?? "—"}</dd></div>
      <div><dt>执行身份</dt><dd>root · 复用服务器 SSH 连接</dd></div>
      {effective && <div><dt>归档方式</dt><dd>{effective.compression === "none" ? "tar" : "tar.gz"}</dd></div>}
    </dl>
    <p className="project-warning">不会自动启用定时计划。{plainRisk}</p>
  </BackupAction>;
}

export function WorkloadRecords({ api, id, name, manage, readOnly, join, disabled, refresh = 0 }: { name?: string; manage?: () => void; api: Api; id: string; readOnly?: boolean; disabled?: boolean; refresh?: number; join?: (value: Assignment) => void }) {
  const [settings, showSettings] = useState(false);
  const base = "/workloads/" + encodeURIComponent(id);
  const options = useResource<Options>(api, base + "/backup-options", refresh);
  const data = options.result?.data;
  const effective = data?.effective_config;
  const cannotRun = readOnly || disabled || !data?.supported || !!options.error || options.pending;
  const list = useResource<BackupRecord[]>(api, "/workload-backups?workload_id=" + encodeURIComponent(id) + "&limit=10&offset=0", refresh);
  const latest = list.result?.data?.[0];
  if (settings) return <section className="backup-stack workload-settings">
    <div className="backup-title">
      <button className="resources-link backup-back" onClick={() => showSettings(false)}>← 返回工作负载备份</button>
      <h2>{name ? name + " · 备份设置" : "工作负载备份设置"}</h2>
      <p className="muted">显示实际生效的配置及来源</p>
    </div>
    <div className="panel backup-stack backup-pad">
    <p className="muted">容量和超时填 0 时继承系统默认值。</p>
    <dl className="backup-scope">
      <div><dt>备份方式</dt><dd>backup.sh · root SSH</dd></div>
      {effective && <>
        <div><dt>归档格式</dt><dd>{effective.compression === "none" ? "tar" : "tar.gz"}</dd></div>
        <div><dt>缓存策略</dt><dd>{effective.cache_enabled ? "持久增量缓存" : "临时目录"}</dd></div>
      </>}
    </dl>
    {effective && <p>当前生效　{formatSize(effective.max_bytes)} · 导出 {effective.export_timeout_sec} 秒 · 归档 / 复制 {effective.archive_timeout_sec} 秒</p>}
    <WorkloadBackupConfigPanel api={api} id={id} readOnly={readOnly} onCancel={()=>showSettings(false)} onSaved={() => {options.reload(); showSettings(false);}} />
    </div>
  </section>;
  return <div className="backup-stack workload-backups">
    {join && <>
      <div className="resources-toolbar">
        <div><h2>备份</h2><p className="muted">查看恢复点与本实例备份设置。</p></div>
        <div className="resources-actions">
          <button className="button" disabled={cannotRun} onClick={() => join({ workload_id: id })}>加入计划</button>
          <button className="button" onClick={() => showSettings(true)}>备份设置</button>
          <RunBackup api={api} base={base} options={data} name={name} disabled={cannotRun} />
        </div>
      </div>
      <ErrorNotice error={options.error?.cause} />
      {data && !data.supported && <p className="project-warning">{describe(data.reason)}。请核对 backup.sh 并部署对应版本。</p>}
      <section className="panel backup-overview">
      <div className="resources-toolbar">
        <span>最近一次备份　<strong>{formatDate(latest?.saved_at || data?.last_saved_at)}</strong>　{describe(latest?.dual_sync_status || latest?.storage_mode)}</span>
        {latest?.batch_id && <a href={backupRoute("batches",latest.batch_id)}>查看所属批次 →</a>}
      </div>
      <dl className="backup-stats">
        {effective && <>
          <div><dt>归档格式</dt><dd>{effective.compression === "none" ? "tar" : "tar.gz"}</dd></div>
          <div><dt>持久缓存</dt><dd>{effective.cache_enabled ? "已启用" : "未启用"}</dd></div>
          <div><dt>数据上限</dt><dd>{formatSize(effective.max_bytes)}</dd></div>
          <div><dt>导出 / 归档超时</dt><dd>{effective.export_timeout_sec} / {effective.archive_timeout_sec} 秒</dd></div>
        </>}
      </dl>
      </section>
    </>}
    <section className="panel backup-table-panel">
    <div className="resources-toolbar">
      <strong>备份记录</strong>
      <div className="resources-actions">
      {manage && <button className="button ghost" disabled={disabled} onClick={manage}>管理备份</button>}
      {!join && <button className="button" onClick={() => showSettings(true)}>备份设置</button>}
      <a className="resources-link" href={backupRoute("records", "")}>查看全部记录 →</a></div>
    </div>
    <ErrorNotice error={list.error?.cause} />
    {list.pending && <p role="status">正在读取备份记录…</p>}
    {list.error && <button className="button" disabled={list.pending} onClick={list.reload}>重新读取</button>}
    {!list.error && !list.pending && list.result?.data?.length === 0 && <p className="muted">暂无已保存备份。</p>}
    {!list.error && !!list.result?.data?.length && <ResourceTable label="本实例备份" columns={["恢复点", "状态", "归档大小", "独立盘", "主盘", "操作"]}>
      {list.result.data.map(r => <tr key={r.id}><td>{formatDate(r.saved_at)}<small>{r.recovery_point || "v" + r.version}</small></td><td><Badge value={r.status} /></td>
        <td>{archiveSize(r)}<small>原始 {formatSize(r.size_bytes)}</small></td><td>{tierStatus(r,"independent")}</td><td>{tierStatus(r,"primary")}<small>{describe(r.dual_sync_status || r.storage_mode || "—")}</small></td>
        <td><a className="resources-link" aria-label={"查看备份 v"+r.version+" · "+formatDate(r.saved_at)} href={backupRoute("records", r.id)}>查看详情</a></td></tr>)}
    </ResourceTable>}
    </section>
  </div>;
}

export function BackupDialog({ api, id, close, join }: { api: Api; id: string; close: () => void; join: (value: Assignment) => void }) {
  const base = "/workloads/" + encodeURIComponent(id);
  const options = useResource<Options>(api, base + "/backup-options", 0);
  const data = options.result?.data;
  return <Dialog sheet title="工作负载备份" busy={false} close={close}>
    <div className="dialog-body backup-stack">
      <ErrorNotice error={options.error?.cause} />
      {options.pending && <p role="status">正在核对已部署版本…</p>}
      {options.error && <button className="button" disabled={options.pending} onClick={options.reload}>重新读取</button>}
      {!options.pending && !options.error && data && <>
        <p>已部署版本 {data.deployed_version ?? "—"} · 发布修订 {data.deployed_revision ?? "—"}</p>
        <p className="muted">最近保存 {formatDate(data.last_saved_at)} · 最近演练 {formatDate(data.last_verified_at)}</p>
        {!!data.plans?.length && <div className="resources-actions">{data.plans.map(pid => <a key={pid} href={backupRoute("plans", pid)}>计划 {pid}</a>)}</div>}
        <ConfigSummary cfg={data.config} scriptStatus={data.script_status} effective={data.effective_config} />
        {!data.supported ? <p className="project-warning">{describe(data.reason)}。请核对 backup.sh 并部署对应版本。</p> : <>
          <RunBackup api={api} base={base} options={data} />
          <button className="button" onClick={() => join({ workload_id: id })}>加入计划</button>
        </>}
        <WorkloadRecords api={api} id={id} />
      </>}
    </div>
  </Dialog>;
}

export type BackupImpact = { retained_records?: number; original_version_dependencies?: number; affected_plans?: number; active_claims?: number; unretrieved?: number; pending_restores?: number };
export function BackupConsequences({ impact }: { impact?: BackupImpact }) {
  if (!impact) return null;
  return <div className="project-progress">
    <strong>备份影响</strong>
    <p>保留 {impact.retained_records ?? 0} 份历史备份 · 影响 {impact.affected_plans ?? 0} 个计划</p>
    <p>活动占用 {impact.active_claims ?? 0} 项 · 尚未取回 {impact.unretrieved ?? 0} 项</p>
    {!!impact.pending_restores && <p className="project-warning">{impact.pending_restores} 个恢复任务或草稿仍引用模板版本。</p>}
    {!!impact.original_version_dependencies && <p className="project-warning">{impact.original_version_dependencies} 份备份依赖原模板版本，请先核实恢复路径。</p>}
  </div>;
}
