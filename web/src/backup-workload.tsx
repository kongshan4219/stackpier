import { useNotify } from "./notifications";
import { useEffect, useState } from "react";
import type { Api } from "./api";
import { BackupAction, backupRoute, describe, mutate, plainRisk, type BackupProps } from "./backup-common";
import { Dialog } from "./projects";
import type { Assignment } from "./backup-plan-editor";
import type { BackupRecord } from "./backup-records";
import { useResource } from "./resources";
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
  script_status?: TemplateVersionStatus;
  last_saved_at?: string;
  last_verified_at?: string;
  reason?: string;
  plans?: string[];
};

function ConfigSummary({ cfg, scriptStatus }: { cfg?: TemplateBackupConfig; scriptStatus?: TemplateVersionStatus }) {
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
      <p>执行用户 {cfg.run_as || "root"} · {cfg.container_access ? "允许访问容器" : "不访问容器"} · {cfg.requires_running ? "要求运行中" : "无需运行"}</p>
      {!!cfg.env_names?.length && <p>透传环境变量　{cfg.env_names.join("、")}</p>}
      <small>单项上限 {formatSize(cfg.max_bytes)} · 导出超时 {cfg.timeout_sec} 秒</small>
    </>}
  </div>;
}

export function TemplateBackupDialog({ api, refresh, selectedId, version, readOnly, close }: BackupProps & { version: number; close: () => void }) {
  const base = "/project-templates/" + encodeURIComponent(selectedId!);
  const query = useResource<TemplateBackupConfigView>(api, base + "/backup-config", refresh);
  const view = query.result?.data;
  const [enabled, setEnabled] = useState(false);
  const [runAs, setRunAs] = useState("root");
  const [requiresRunning, setRequiresRunning] = useState(false);
  const [containerAccess, setContainerAccess] = useState(false);
  const [envText, setEnvText] = useState("");
  const [timeoutSec, setTimeoutSec] = useState(600);
  const [maxBytes, setMaxBytes] = useState(1073741824);
  const [saving, setSaving] = useState(false);
  const [saveError, setSaveError] = useState<unknown>();
  const notify = useNotify();

  useEffect(() => {
    if (!view?.config) return;
    setEnabled(view.config.enabled);
    setRunAs(view.config.run_as || "root");
    setRequiresRunning(view.config.requires_running);
    setContainerAccess(view.config.container_access);
    setEnvText((view.config.env_names ?? []).join(", "));
    setTimeoutSec(view.config.timeout_sec);
    setMaxBytes(view.config.max_bytes);
  }, [view?.config.revision, view?.config.updated_at]);

  const currentVersion = view?.versions?.find(v => v.template_version === version);

  async function saveConfig() {
    if (!view || saving || readOnly) return;
    setSaving(true); setSaveError(undefined);
    const env_names = envText.split(/[,\n，]+/).map(s => s.trim()).filter(Boolean);
    try {
      await mutate(api, base + "/backup-config", {
        revision: view.config.revision,
        enabled,
        run_as: runAs.trim() || "root",
        requires_running: requiresRunning,
        container_access: containerAccess,
        env_names,
        timeout_sec: Number(timeoutSec),
        max_bytes: Number(maxBytes),
      }, "PUT");
      notify({ title: "备份配置已保存", tone: "green" });
      query.reload();
    } catch (e) {
      setSaveError(e);
    } finally {
      setSaving(false);
    }
  }

  return <Dialog sheet title="备份配置" busy={saving} close={close}>
    <div className="dialog-body backup-stack">
      <p>当前查看版本 <strong>{version}</strong> · 模板根目录存在 <code>backup.sh</code> 即支持备份，可选 <code>restore.sh</code> 支持脚本恢复。</p>
      <ErrorNotice error={query.error?.cause ?? saveError} />
      {query.pending && !view && <p role="status">正在读取备份配置…</p>}
      {!query.pending && !view && !!query.error && <div className="resources-actions">
        <button type="button" className="button" onClick={query.reload}>重新读取</button>
      </div>}
      {view && <>
        <section className="project-progress backup-stack">
          <div className="resources-toolbar">
            <strong>模板级执行配置</strong>
            <span className="muted">修订 {view.config.revision}</span>
          </div>
          <label className="instance-check">
            <input type="checkbox" checked={enabled} disabled={readOnly || saving} onChange={e => setEnabled(e.target.checked)} />
            启用此模板备份
          </label>
          <div className="backup-grid">
            <label className="field">执行用户（run_as）
              <input value={runAs} disabled={readOnly || saving} onChange={e => setRunAs(e.target.value)} placeholder="root" />
            </label>
            <label className="field">导出超时（秒）
              <input type="number" min={1} max={view.limits.export_timeout_sec} value={timeoutSec} disabled={readOnly || saving} onChange={e => setTimeoutSec(Number(e.target.value))} />
            </label>
            <label className="field">归档上限（字节）
              <input type="number" min={1} max={view.limits.max_item_bytes} value={maxBytes} disabled={readOnly || saving} onChange={e => setMaxBytes(Number(e.target.value))} />
            </label>
          </div>
          <div className="resources-actions">
            <label className="instance-check">
              <input type="checkbox" checked={requiresRunning} disabled={readOnly || saving} onChange={e => setRequiresRunning(e.target.checked)} />
              要求服务运行中（requires_running）
            </label>
            <label className="instance-check">
              <input type="checkbox" checked={containerAccess} disabled={readOnly || saving} onChange={e => setContainerAccess(e.target.checked)} />
              允许访问 Compose 容器（container_access）
            </label>
          </div>
          <label className="field">透传环境变量名（env_names，逗号分隔）
            <input className="mono" value={envText} disabled={readOnly || saving} onChange={e => setEnvText(e.target.value)} placeholder="APP_TOKEN, DB_PASS" />
          </label>
          <small className="muted">禁止透传高危环境变量（STACKPIER_*、LD_*、DOCKER_*、COMPOSE_*、PYTHON*、PATH、HOME 等）。启用配置且部署对应版本后可直接备份；执行前仍校验脚本内容和权限。</small>
          <div className="resources-actions">
            <button type="button" className="button primary" disabled={readOnly || saving} onClick={() => void saveConfig()}>
              {saving ? "保存中…" : "保存配置"}
            </button>
          </div>
        </section>

        <section className="project-progress backup-stack">
          <strong>版本 {version} 脚本状态</strong>
          {currentVersion ? <ConfigSummary scriptStatus={currentVersion} /> : <p className="muted">未查到版本 {version} 的脚本状态。</p>}
        </section>
      </>}
    </div>
  </Dialog>;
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
      <ConfigSummary cfg={data.config} scriptStatus={data.script_status} />
      {!data.supported && <p className="muted">请在项目模板的「备份配置」中启用备份并部署对应版本。</p>}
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

export function WorkloadRecords({ api, id }: { api: Api; id: string }) {
  const list = useResource<BackupRecord[]>(api, "/workload-backups?workload_id=" + encodeURIComponent(id) + "&limit=10&offset=0", 0);
  return <div className="backup-stack backup-section">
    <WorkloadBackupConfigPanel api={api} id={id} />
    <strong>本实例最近十份备份</strong>
    <ErrorNotice error={list.error?.cause} />
    {list.pending && <p role="status">正在读取备份记录…</p>}
    {list.error && <button className="button" disabled={list.pending} onClick={list.reload}>重新读取</button>}
    {!list.error && !list.pending && list.result?.data?.length === 0 && <p className="muted">暂无已保存备份。</p>}
    {!list.pending && !list.error && list.result?.data?.map(r => <div key={r.id} className="resources-actions">
      <a href={backupRoute("records", r.id)}>{formatDate(r.saved_at)} · v{r.version}</a><Badge value={r.status} />
    </div>)}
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
        <ConfigSummary cfg={data.config} scriptStatus={data.script_status} />
        {!data.supported ? <p className="project-warning">{describe(data.reason)}。请前往项目模板配置并部署对应版本。</p> : <>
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
