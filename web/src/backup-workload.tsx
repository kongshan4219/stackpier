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
type TemplateApprovalStatus = {
  template_id: string;
  template_version: number;
  status: string;
  has_backup_script: boolean;
  has_restore_script: boolean;
  security_config_digest?: string;
  approved_digest?: string;
  approved_at?: string;
  reasons?: string[];
};
type TemplateBackupConfigView = {
  config: TemplateBackupConfig;
  limits: BackupLimits;
  versions: TemplateApprovalStatus[];
};
type Options = {
  workload_id: string;
  deployed_version?: number;
  deployed_revision?: number;
  supported: boolean;
  config?: TemplateBackupConfig;
  approval?: TemplateApprovalStatus;
  last_saved_at?: string;
  last_verified_at?: string;
  reason?: string;
  plans?: string[];
};

function ConfigSummary({ cfg, approval }: { cfg?: TemplateBackupConfig; approval?: TemplateApprovalStatus }) {
  if (!cfg && !approval) return null;
  return <div className="project-progress backup-stack">
    {approval && <div className="resources-actions">
      <Badge value={approval.status} label={describe(approval.status)} />
      <span>{approval.has_backup_script ? "含 backup.sh" : "缺 backup.sh"}</span>
      <span>{approval.has_restore_script ? "含 restore.sh" : "无 restore.sh（支持下载或安全解压）"}</span>
    </div>}
    {approval?.status === "stale" && !!approval.reasons?.length && <p className="project-warning">
      需要重审：{approval.reasons.map(describe).join("、")}
    </p>}
    {approval?.status === "unavailable" && !!approval.reasons?.length && <p className="project-warning">
      不可用原因：{approval.reasons.map(describe).join("、")}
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
  const [savedNotice, setSavedNotice] = useState(false);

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
  const canApprove = !!view?.config.enabled && !!currentVersion?.has_backup_script && currentVersion.status !== "approved";

  async function saveConfig() {
    if (!view || saving || readOnly) return;
    setSaving(true); setSaveError(undefined); setSavedNotice(false);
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
      setSavedNotice(true);
      query.reload();
    } catch (e) {
      setSaveError(e);
    } finally {
      setSaving(false);
    }
  }

  return <Dialog sheet title="备份配置与审批" busy={saving} close={close}>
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
          <small className="muted">禁止透传高危环境变量（STACKPIER_*、LD_*、DOCKER_*、COMPOSE_*、PYTHON*、PATH、HOME 等）。仅模板版本、run_as、container_access、env_names 变更触发重审；调整 timeout_sec、max_bytes、requires_running 不触发重审。</small>
          <div className="resources-actions">
            <button type="button" className="button primary" disabled={readOnly || saving} onClick={() => void saveConfig()}>
              {saving ? "保存中…" : "保存配置"}
            </button>
            {savedNotice && <span role="status" className="muted">配置已保存</span>}
          </div>
        </section>

        <section className="project-progress backup-stack">
          <strong>版本 {version} 审批状态</strong>
          {currentVersion ? <>
            <ConfigSummary approval={currentVersion} />
            {currentVersion.approved_at && <small className="muted">审批时间：{formatDate(currentVersion.approved_at)}</small>}
            {canApprove && <BackupAction
              api={api}
              label={currentVersion.status === "stale" ? "重新审批此版本" : "审批此版本"}
              confirm="确认审批"
              primary
              previewPath={base + "/versions/" + version + "/backup-approval/preview"}
              path={base + "/versions/" + version + "/backup-approval"}
              body={{}}
              disabled={readOnly || query.pending || !!query.error}
              done={query.reload}
            >
              <p>请核对模板根目录下的 <code>backup.sh</code>、可选的 <code>restore.sh</code>、执行用户及透传环境变量。</p>
              <p className="project-warning">审批绑定 (template_id, template_version, 安全配置摘要)。审批后禁止手动回滚到不支持业务备份的版本。</p>
            </BackupAction>}
          </> : <p className="muted">未查到版本 {version} 的审批状态。</p>}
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
      <ConfigSummary cfg={data.config} approval={data.approval} />
      {!data.supported && <p className="muted">请在项目模板的「备份配置与审批」中启用并审批对应版本。</p>}
    </>}
  </>;
}

export function WorkloadRecords({ api, id }: { api: Api; id: string }) {
  const list = useResource<BackupRecord[]>(api, "/workload-backups?workload_id=" + encodeURIComponent(id) + "&limit=10&offset=0", 0);
  return <div className="backup-stack backup-section">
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
        <ConfigSummary cfg={data.config} approval={data.approval} />
        {!data.supported ? <p className="project-warning">{describe(data.reason)}。请前往项目模板配置并审批对应版本。</p> : <>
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
