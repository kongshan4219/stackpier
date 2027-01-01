import { useNotify } from "./notifications";
import { useEffect, useState } from "react";
import type { Api } from "./api";
import { BackupAction, backupRoute, describe, mutate, plainRisk, type BackupProps } from "./backup-common";
import { Dialog } from "./projects";
import type { Assignment } from "./backup-plan-editor";
import type { BackupRecord } from "./backup-records";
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

export function BackupOptionsSummary({ api, id }: { api: Api; id: string }) {
  const query = useResource<Options>(api, "/workloads/" + encodeURIComponent(id) + "/backup-options", 0);
  const data = query.result?.data;
  return <>
    <ErrorNotice error={query.error?.cause} />
    {query.pending && <p role="status">正在核对已部署版本…</p>}
    {data && <>
      <p>已部署版本 {data.deployed_version ?? "—"} · 发布修订 {data.deployed_revision ?? "—"}</p>
      {data.reason && !data.supported && <p className="project-warning">{describe(data.reason)}</p>}
      <ConfigSummary cfg={data.config} scriptStatus={data.script_status} effective={data.effective_config} />
      {!data.supported && <p className="muted">请核对项目模板中的 backup.sh，并部署对应版本。</p>}
    </>}
  </>;
}

type WorkloadBackupCfg = {
  workload_id: string;
  revision: number;
  compression: "gzip" | "none";
  cache_enabled: boolean;
  max_bytes: number;
  export_timeout_sec: number;
  archive_timeout_sec: number;
  updated_at?: string;
};

export function WorkloadBackupConfigPanel({ api, id, readOnly }: { api: Api; id: string; readOnly?: boolean }) {
  const path = "/workloads/" + encodeURIComponent(id) + "/backup-config";
  const query = useResource<WorkloadBackupCfg>(api, path, 0);
  const cfg = query.result?.data;
  const [compression, setCompression] = useState<"gzip" | "none">("gzip");
  const [cacheEnabled, setCacheEnabled] = useState(false);
  const [maxBytes, setMaxBytes] = useState(0);
  const [exportTimeout, setExportTimeout] = useState(0);
  const [archiveTimeout, setArchiveTimeout] = useState(0);
  const [saving, setSaving] = useState(false);
  const [err, setErr] = useState<unknown>();
  const notify = useNotify();

  useEffect(() => {
    if (!cfg) return;
    setCompression(cfg.compression === "none" ? "none" : "gzip");
    setCacheEnabled(!!cfg.cache_enabled);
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
        max_bytes: Number(maxBytes) || 0,
        export_timeout_sec: Number(exportTimeout) || 0,
        archive_timeout_sec: Number(archiveTimeout) || 0,
      }, "PUT");
      notify({ title: "工作负载备份设置已保存", tone: "green" });
      query.reload();
    } catch (e) {
      setErr(e);
    } finally {
      setSaving(false);
    }
  }

  return <div className="project-progress backup-stack">
    <strong>备份格式、缓存与大体积限制</strong>
    <ErrorNotice error={query.error?.cause ?? err} />
    {query.pending && <p role="status">正在读取工作负载备份设置…</p>}
    {cfg && <>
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
      <div className="resources-actions">
        <label className="field">大小上限覆写（字节，0=继承）
          <input type="number" min={0} value={maxBytes} disabled={readOnly || saving} onChange={e => setMaxBytes(Number(e.target.value) || 0)} />
        </label>
        <label className="field">导出超时覆写（秒，0=继承）
          <input type="number" min={0} value={exportTimeout} disabled={readOnly || saving} onChange={e => setExportTimeout(Number(e.target.value) || 0)} />
        </label>
        <label className="field">归档/复制超时覆写（秒，0=继承）
          <input type="number" min={0} value={archiveTimeout} disabled={readOnly || saving} onChange={e => setArchiveTimeout(Number(e.target.value) || 0)} />
        </label>
      </div>
      <div className="resources-actions">
        <button type="button" className="button primary" disabled={readOnly || saving} onClick={() => void save()}>
          {saving ? "正在保存…" : "保存备份设置"}
        </button>
      </div>
    </>}
  </div>;
}

export function WorkloadRecords({ api, id, readOnly }: { api: Api; id: string; readOnly?: boolean }) {
  const [settings, showSettings] = useState(false);
  const list = useResource<BackupRecord[]>(api, "/workload-backups?workload_id=" + encodeURIComponent(id) + "&limit=10&offset=0", 0);
  return <div className="backup-stack backup-section">
    <div className="resources-toolbar">
      <strong>本实例最近十份备份</strong>
      <button className="button" onClick={() => showSettings(true)}>备份设置</button>
    </div>
    {settings && <Dialog sheet title="工作负载备份设置" busy={false} close={() => showSettings(false)}>
      <div className="dialog-body"><WorkloadBackupConfigPanel api={api} id={id} readOnly={readOnly} /></div>
    </Dialog>}
    <ErrorNotice error={list.error?.cause} />
    {list.pending && <p role="status">正在读取备份记录…</p>}
    {list.error && <button className="button" disabled={list.pending} onClick={list.reload}>重新读取</button>}
    {!list.error && !list.pending && list.result?.data?.length === 0 && <p className="muted">暂无已保存备份。</p>}
    {!list.error && !!list.result?.data?.length && <ResourceTable label="本实例备份" columns={["恢复点", "状态", "数据大小", "存储", "操作"]}>
      {list.result.data.map(r => <tr key={r.id}><td>{formatDate(r.saved_at)}<small>{r.recovery_point || "v" + r.version}</small></td><td><Badge value={r.status} /></td>
        <td>{formatSize(r.size_bytes)}</td><td>{r.dual_sync_status ? describe(r.dual_sync_status) : describe(r.storage_mode || "—")}</td>
        <td><a className="resources-link" aria-label={"查看备份 v"+r.version+" · "+formatDate(r.saved_at)} href={backupRoute("records", r.id)}>查看详情</a></td></tr>)}
    </ResourceTable>}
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
          <BackupAction api={api} primary label="立即备份" confirm="确认备份" path={base + "/backups"}
            previewPath={base + "/backup-preview"} previewBody={{}} body={{}} done={r => { location.hash = backupRoute("batches", r.batch_id || r.id); }}>
            <p className="project-warning">{plainRisk}</p>
          </BackupAction>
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
