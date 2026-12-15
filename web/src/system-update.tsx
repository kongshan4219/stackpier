import { Component, lazy, Suspense, useCallback, useEffect, useState } from "react";
import { ApiError, jsonBody, type Api } from "./api";
import { BackupPanel } from "./update-backups";
import { Dialog } from "./projects";
import { useQuery } from "./query";
import { Badge, ErrorNotice, formatDate, Icon } from "./ui";
import "./system-update.css";

const ReleaseNotes = lazy(() => import("./release-notes"));
const path = "/system/update";
const phases = {
  downloading: ["正在下载更新", "deploying"],
  backing_up: ["正在备份", "deploying"],
  installing: ["正在安装", "deploying"],
  verifying: ["正在验证服务", "deploying"],
  rolling_back: ["正在回滚", "pending"],
  succeeded: ["升级成功", "succeeded"],
  failed: ["升级失败", "failed"],
  rolled_back: ["已回滚", "pending"],
  recovery_required: ["需要人工恢复", "failed"],
};
const restoreLabels: Partial<Record<keyof typeof phases, string>> = {
  backing_up: "正在备份当前状态", installing: "正在回滚", rolling_back: "正在恢复操作前状态",
  succeeded: "回滚成功", failed: "回滚失败", rolled_back: "回滚失败，已恢复原状态",
};
type Operation = {
  kind?: "restore" | "update";
  status: keyof typeof phases; previous_version: string; version: string;
  updated_at: string; message: string; backup: string;
};
type LocalStatus = { current_version: string; enabled: boolean; self_update: boolean; reason: string; operation: Operation | null };
type Release = { version: string; published_at: string; notes: string; url: string; newer: boolean; installable: boolean };
type Props = { api: Api; refresh: number; readOnly?: boolean };

// A missing JS chunk or malformed release must not take down the update controls.
class UpdateNotes extends Component<{ notes: string }> {
  state = { failed: false };

  static getDerivedStateFromError() {
    return { failed: true };
  }

  render() {
    const { notes } = this.props;
    if (!notes.trim()) return "此版本未提供更新日志。";
    if (this.state.failed) return <div style={{ whiteSpace: "pre-wrap" }}>{notes}</div>;
    return <Suspense fallback={<span role="status">正在加载更新日志…</span>}>
      <ReleaseNotes notes={notes} />
    </Suspense>;
  }
}

function UpdateRecord({ operation, offline }: { operation: Operation; offline: boolean }) {
  const { status, previous_version, version, updated_at, backup, message } = operation;
  const [label, tone] = phases[status] ?? ["正在获取状态", "unknown"];
  return <section className="panel" aria-live="polite">
    <div className="panel-header">
      <h2>{operation.kind === "restore" ? "最近回滚" : "最近更新"}</h2>
      <Badge value={tone} label={operation.kind === "restore" ? restoreLabels[status] ?? label : label} />
    </div>
    <div className="panel-body update-record">
      {version && <div className="update-version">{previous_version} <Icon name="arrow-right" size={15} /> {version}
        <span className="muted">{formatDate(updated_at)}</span></div>}
      {offline && <p>管理端暂时断开，正在自动重连。若长时间无法连接，请管理员检查服务日志和备份。</p>}
      {message && <p>{message}</p>}
      {backup && <p className="muted">备份目录 <code>{backup}</code></p>}
      {status === "succeeded" && <button className="button" onClick={() => location.reload()}>重新加载控制台</button>}
    </div>
  </section>;
}

export function SystemUpdatePage({ api, refresh, readOnly }: Props) {
  const query = useQuery(useCallback(async (signal: AbortSignal) =>
    (await api<LocalStatus>(path, { signal })).data, [api]), refresh);
  const [confirm, setConfirm] = useState(false);
  const [submitting, setSubmitting] = useState(false);
  const [error, setError] = useState<unknown>();
  const [lostReceipt, setLostReceipt] = useState<{ before: LocalStatus; version: string; restoring: boolean; error: unknown }>();
  const local = query.data;
  const op = local?.operation;
  const reconciling = !!lostReceipt && local === lostReceipt.before;
  const recovered = lostReceipt && op && op.version === lostReceipt.version && (op.kind === "restore") === lostReceipt.restoring &&
    (!lostReceipt.before.operation || op.updated_at !== lostReceipt.before.operation.updated_at);
  const running = !!op && !["succeeded", "rolled_back", "failed", "recovery_required"].includes(op.status);
  const blocked = running || op?.status === "recovery_required";
  const busy = submitting || running || reconciling;
  const canCheck = !!local && !running && !reconciling;
  const latest = useQuery(useCallback(async (signal: AbortSignal) => {
    if (canCheck) return (await api<Release>(path + "/latest", { signal })).data;
  }, [api, canCheck]), refresh);
  const checking = canCheck && latest.loading;
  const release = canCheck && !checking && !latest.error ? latest.data : undefined;
  const newer = release?.newer && release.version !== local?.current_version;
  const crossesStorageVersion = !!local && !!release && /^v0\.[0-5]\./.test(local.current_version) &&
    !/^v0\.[0-5]\./.test(release.version);
  const warning = <p className="update-warning">本次为跨版本升级。项目模板将迁移到 UUID 目录，升级成功后不能回滚到 v0.6.0 之前的版本。请先完整备份平台数据和项目模板。</p>;
  const canInstall = local?.enabled && local.self_update && !readOnly && !blocked && newer && release?.installable;

  // Poll only local state. A network error during restart must never resubmit the POST.
  useEffect(() => {
    if (query.loading || !(running || reconciling)) return;
    const timer = window.setTimeout(query.reload, 1500);
    return () => window.clearTimeout(timer);
  }, [query.loading, query.reload, running, reconciling]);

  function check() {
    setLostReceipt(undefined);
    setError(undefined);
    query.reload();
    latest.reload();
  }

  async function submit(endpoint: string, version: string) {
    const restoring = endpoint !== path;
    if (!local?.enabled || busy || blocked || readOnly || (!restoring && !canInstall)) return;
    setLostReceipt(undefined);
    setSubmitting(true);
    setError(undefined);
    try {
      const { data } = await api<Operation>(endpoint, { method: "POST", ...jsonBody({ version }) });
      query.replace({ ...local, operation: data });
    } catch (e) {
      latest.replace(undefined);
      if (e instanceof ApiError && e.status >= 400 && e.status < 500) setError(e);
      else setLostReceipt({ before: local, version, restoring, error: e });
      query.reload();
    } finally {
      setConfirm(false);
      setSubmitting(false);
    }
  }

  return <div className="update-page">
    <section className="panel">
      <div className="panel-header update-summary">
        <div className="update-version">
          <span className="update-mark"><Icon name="layers" size={24} /></span>
          <div><p>StackPier 管理端 · 当前版本</p>
            <h2>{local ? local.current_version || "版本未知" : query.error ? "读取失败" : "正在读取…"}</h2></div>
        </div>
        <button className={canInstall ? "button" : "button primary"} disabled={busy || checking || !local} onClick={check}>
          <Icon name={checking ? "loader" : "refresh"} size={15} />{checking ? "正在检查…" : "检查更新"}
        </button>
      </div>
      <div className="update-source"><Icon name="shield" size={16} />GitHub 官方正式版
        <span>{local?.reason || "升级前自动备份，验证失败自动回滚。"}</span></div>
    </section>
    {reconciling && <p role="status">提交回执未收到，正在重新连接并核实更新结果，请勿重复提交。</p>}
    {!running && !reconciling && !!query.error && <div><ErrorNotice error={query.error} />
      <button className="button" onClick={query.reload}>重新读取状态</button></div>}
    <ErrorNotice error={error ?? (!reconciling && !recovered && lostReceipt?.error)} />
    {op && <UpdateRecord operation={op} offline={running && !!query.error} />}
    {local && !running && !reconciling && (local.enabled || readOnly) && <BackupPanel api={api} readOnly={readOnly || blocked}
      refresh={[refresh, op?.updated_at, op?.status].join("/")} version={local.current_version}
      disabled={busy || query.loading || !!query.error}
      restore={submit} onDelete={query.reload} />}
    <section className="panel">
      <div className="panel-header">
        <h2>更新日志</h2>
        {release && <a className="update-link" href={release.url} target="_blank" rel="noopener noreferrer">
          在 GitHub 查看 <Icon name="external-link" size={14} /></a>}
      </div>
      {release ? <div className="panel-body">
        <div className="update-release">
          <div className="update-version">
            <strong>{release.version}</strong>
            {local?.current_version && !running && <Badge value={newer ? "enabled" : "unknown"}
              label={newer ? "有新版本" : local.current_version === release.version ? "已是最新版本" : "当前版本更高"} />}
            <span className="muted">发布于 {new Date(release.published_at).toLocaleDateString("zh-CN")}</span>
          </div>
          {canInstall && <button className="button primary" disabled={busy || !!query.error || query.loading}
            onClick={() => setConfirm(true)}><Icon name="download" size={15} />立即升级</button>}
        </div>
        {crossesStorageVersion && warning}
        {newer && !release.installable && <p className="update-warning">请核对发行版的程序、安装脚本和校验文件，暂时无法升级。</p>}
        <div className="update-notes"><UpdateNotes notes={release.notes} /></div>
      </div> : <div role="status" className="update-empty">
        <Icon name="file-text" size={26} />
        {canCheck && !!latest.error && <ErrorNotice error={latest.error} />}
        <p>{running || reconciling ? "操作完成后将自动获取更新日志。" :
          !local ? "等待读取本机状态。" :
          latest.error || error ? "点击「检查更新」重试。" : "正在获取最新正式版…"}</p>
      </div>}
    </section>
    {confirm && release && local && <Dialog title="升级 StackPier 管理端" close={() => setConfirm(false)} busy={submitting}>
      <div className="dialog-body">
        <strong className="update-version">{local.current_version} <Icon name="arrow-right" size={16} /> {release.version}</strong>
        {crossesStorageVersion && warning}
        <p>升级会短暂中断控制台，已部署的工作负载继续运行。请等待当前任务完成。</p>
        <p>这次会同步升级管理端程序、更新服务和 systemd 配置。</p>
        <p className="muted">系统会先校验发行文件，备份程序、服务配置和平台数据，并单独备份项目模板。切换或验证失败时，系统会恢复升级前的版本、服务和数据，保留现有模板。</p>
      </div>
      <footer className="dialog-actions">
        <button className="button" disabled={submitting} onClick={() => setConfirm(false)}>取消</button>
        <button className="button primary" disabled={!canInstall || submitting} onClick={() => submit(path, release.version)}>{submitting ? "正在提交…" : "确认升级"}</button>
      </footer>
    </Dialog>}
  </div>;
}
