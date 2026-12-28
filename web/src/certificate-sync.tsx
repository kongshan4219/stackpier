import { useNotify } from "./notifications";
import { useEffect, useState } from "react";
import { jsonBody, type Api } from "./api";
import {
  label, Problem, route, State, useSyncWrite, type Certificate, type Props,
} from "./certificate-common";
import { Dialog } from "./projects";
import { ResourceTable, useResource } from "./resources";
import type { Server } from "./types";
import { Empty, ErrorNotice, formatDate, Icon } from "./ui";

export type SyncTarget = {
  id: string;
  revision: number;
  certificate_id: string;
  certificate_name: string;
  server_id: string;
  server_name: string;
  directory: string;
  auto_sync: boolean;
  current_version_id: string | null;
  not_after: string | null;
  verified_version_id: string | null;
  verified_at: string | null;
  state: string;
  last_task_id: string | null;
  last_attempt_at: string | null;
  reason: string | null;
};

type PreviewTarget = {
  target_id?: string;
  server_id: string;
  server_name: string;
  host_key_fingerprint: string;
  directory: string;
  auto_sync: boolean;
  reason?: string;
};

type SyncPreview = {
  scope: {
    certificate_id: string;
    version_id: string | null;
    targets: PreviewTarget[];
  };
  warnings: string[];
  blockers: string[];
  expires_at: string;
  confirm_token?: string;
};

type BatchItem = {
  server_id: string;
  target_id: string;
  task_id?: string;
  reason?: string;
};

type AddResult = { targets: SyncTarget[]; items: BatchItem[] };
type SyncAllResult = { items: BatchItem[] };
type TaskReceipt = { task_id: string };

const taskRunning = (task: { status: string }) => task.status === "running" || task.status === "pending";

// A relationship stays needs_review throughout a read-only check.
function ReconcileProgress({ api, id, finish }: { api: Api; id: string; finish: () => void }) {
  const task = useResource<{ status: string }>(api, "/tasks/" + encodeURIComponent(id), 0, taskRunning);
  const status = task.result?.data.status;
  useEffect(() => {
    if (status && !taskRunning({ status })) finish();
  }, [status, finish]);
  if (task.error) return <button type="button" className="button" onClick={task.reload}>重新查询核实任务</button>;
  return <span role="status">正在核实</span>;
}

const pollTargets = (items: SyncTarget[]) => items.some(t => t.state === "syncing");

function shortID(id: string | null) {
  return id ? id.slice(0, 8) : "—";
}

function stripServerCreds(list: Server[]): Server[] {
  return list.map(({ ...s }) => {
    const raw = s as Server & { ssh_secret?: string; ssh_passphrase?: string };
    delete raw.ssh_secret;
    delete raw.ssh_passphrase;
    return raw;
  });
}

function AddServersDialog({ api, cert, existingServerIDs, refresh, close, done }: {
  api: Api; cert: Certificate; existingServerIDs: Set<string>; refresh: number; close: () => void; done: (msg: string) => void;
}) {
  const serversQuery = useResource<Server[]>(api, "/servers", refresh);
  const servers = serversQuery.result?.data ? stripServerCreds(serversQuery.result.data) : [];
  const available = servers.filter(s => !existingServerIDs.has(s.id));
  const hasCurrentVersion = !!cert.current_version_id;

  const [selected, setSelected] = useState<string[]>([]);
  const [autoSync, setAutoSync] = useState(true);
  const [syncNow, setSyncNow] = useState(hasCurrentVersion);
  const [preview, setPreview] = useState<SyncPreview>();
  const [previewBusy, setPreviewBusy] = useState(false);
  const [previewError, setPreviewError] = useState<unknown>();
  const write = useSyncWrite(api);
  const busy = previewBusy || write.busy;

  const basePath = "/certificates/" + encodeURIComponent(cert.id) + "/sync-targets";

  function toggleServer(id: string) {
    setPreview(undefined);
    setPreviewError(undefined);
    setSelected(prev => prev.includes(id) ? prev.filter(x => x !== id) : [...prev, id]);
  }

  async function requestPreview() {
    if (busy || selected.length === 0) return;
    setPreviewBusy(true);
    setPreviewError(undefined);
    write.resetPending();
    try {
      const effectiveSyncNow = hasCurrentVersion ? syncNow : false;
      const { data } = await api<SyncPreview>(basePath + "/preview", {
        method: "POST",
        ...jsonBody({
          revision: cert.revision,
          server_ids: selected,
          auto_sync: autoSync,
          sync_now: effectiveSyncNow,
        }),
      });
      setPreview(data);
    } catch (e) {
      setPreviewError(e);
    } finally {
      setPreviewBusy(false);
    }
  }

  function submitAdd() {
    if (!preview?.confirm_token) return;
    const effectiveSyncNow = hasCurrentVersion ? syncNow : false;
    void write.submit<AddResult>(
      basePath,
      {
        revision: cert.revision,
        server_ids: selected,
        auto_sync: autoSync,
        sync_now: effectiveSyncNow,
        confirm_token: preview.confirm_token,
      },
      result => {
        const started = result.items.filter(i => i.task_id).length;
        done(started > 0 ? `已添加 ${result.targets.length} 台服务器并受理 ${started} 个同步任务。` : `已添加 ${result.targets.length} 台服务器。`);
      },
    );
  }

  return <Dialog title="添加同步服务器" close={close} busy={busy}>
    <div className="dialog-body">
      <ErrorNotice error={serversQuery.error?.cause} />
      <Problem error={previewError ?? write.error} />
      {serversQuery.pending && !serversQuery.result && <p role="status">正在读取服务器列表…</p>}
      {!preview && <>
        <p className="muted">选择要同步该证书的已验证服务器。每台服务器只需添加一次，交付止于目标机固定目录，不操作服务。</p>
        {available.length === 0 && !serversQuery.pending && <p className="muted">没有可新增的服务器（所有已登记服务器均已关联，或尚未登记服务器）。</p>}
        {available.length > 0 && <div className="backup-stack" role="group" aria-label="选择目标服务器">
          {available.map(s => {
            const trusted = !!s.host_key_fingerprint;
            return <label key={s.id} className="servers-checkbox">
              <input
                type="checkbox"
                disabled={busy || !trusted}
                checked={selected.includes(s.id)}
                onChange={() => toggleServer(s.id)}
              />
              <span>
                <strong>{s.name}</strong> · <span className="mono">{s.username}@{s.host}:{s.port}</span>
                {!trusted && <span className="resources-error-text">（未登记 SSH 主机指纹，请先探测确认）</span>}
              </span>
            </label>;
          })}
        </div>}
        <label className="servers-checkbox">
          <input type="checkbox" disabled={busy} checked={autoSync} onChange={e => setAutoSync(e.target.checked)} />
          自动同步（后续发布新版本时自动同步，含私钥）
        </label>
        <label className="servers-checkbox">
          <input type="checkbox" disabled={busy || !hasCurrentVersion} checked={hasCurrentVersion && syncNow} onChange={e => setSyncNow(e.target.checked)} />
          保存后立即同步当前版本
        </label>
        {!hasCurrentVersion && <p className="muted">证书尚未发布当前版本，已禁用立即同步；可先保存关系，等待首次发布自动触发。</p>}
      </>}
      {preview && <>
        <p><strong>同步范围确认</strong> · 当前版本 {shortID(preview.scope.version_id)}</p>
        {preview.scope.targets.map(t => <section className="project-progress" key={t.server_id}>
          <strong>{t.server_name}</strong> · {t.auto_sync ? "自动同步" : "手动同步"}
          <p>目标目录　<code>{t.directory}</code></p>
          <small>主机指纹　<code>{t.host_key_fingerprint || "未登记"}</code></small>
          {t.reason && <p className="resources-error-text">{label(t.reason)}</p>}
        </section>)}
        {preview.warnings.map(w => <p className="project-warning" key={w}>{w}</p>)}
        {preview.blockers.map(b => <p role="alert" className="resources-error-text" key={b}>{label(b)}</p>)}
        {preview.confirm_token && <small className="muted">请在 {formatDate(preview.expires_at)} 前确认</small>}
      </>}
    </div>
    <div className="dialog-actions">
      <button type="button" className="button" disabled={busy} onClick={preview ? () => { setPreview(undefined); write.resetPending(); } : close}>
        {preview ? "返回修改" : "取消"}
      </button>
      {!preview
        ? <button type="button" className="button primary" disabled={busy || selected.length === 0} onClick={() => void requestPreview()}>
            {previewBusy ? "正在预览…" : "预览同步范围"}
          </button>
        : <button type="button" className="button primary" disabled={busy || !preview.confirm_token || preview.blockers.length > 0} onClick={submitAdd}>
            {write.pending ? "查询原请求" : "确认添加"}
          </button>}
    </div>
  </Dialog>;
}

function SyncAllDialog({ api, cert, close, done }: {
  api: Api; cert: Certificate; close: () => void; done: (msg: string) => void;
}) {
  const [preview, setPreview] = useState<SyncPreview>();
  const [loading, setLoading] = useState(false);
  const [loadError, setLoadError] = useState<unknown>();
  const write = useSyncWrite(api);
  const busy = loading || write.busy;
  const syncPath = "/certificates/" + encodeURIComponent(cert.id) + "/sync-targets/sync";

  async function loadPreview() {
    if (busy || !cert.current_version_id) return;
    setLoading(true);
    setLoadError(undefined);
    write.resetPending();
    try {
      const { data } = await api<SyncPreview>(syncPath + "/preview", {
        method: "POST",
        ...jsonBody({ revision: cert.revision, version_id: cert.current_version_id }),
      });
      setPreview(data);
    } catch (e) {
      setLoadError(e);
    } finally {
      setLoading(false);
    }
  }

  function submit() {
    if (!preview?.confirm_token || !cert.current_version_id) return;
    void write.submit<SyncAllResult>(
      syncPath,
      { revision: cert.revision, version_id: cert.current_version_id, confirm_token: preview.confirm_token },
      res => {
        const accepted = res.items.filter(i => i.task_id).length;
        const skipped = res.items.length - accepted;
        done(`全部同步已受理 ${accepted} 台${skipped > 0 ? `，跳过 ${skipped} 台` : ""}。`);
      },
    );
  }

  return <Dialog title="全部同步" close={close} busy={busy}>
    <div className="dialog-body">
      <Problem error={loadError ?? write.error} />
      {!preview && <>
        <p>仅面向已开启自动同步且当前空闲、非待核实的服务器同步当前版本 <code>{shortID(cert.current_version_id)}</code>。</p>
        <p className="muted">提交前请先预览每台服务器的目标目录、主机指纹与跳过原因。</p>
      </>}
      {preview && <>
        <p><strong>目标版本</strong> <code>{shortID(preview.scope.version_id)}</code></p>
        {preview.scope.targets.map(t => <section className="project-progress" key={t.server_id}>
          <strong>{t.server_name}</strong> · {t.reason ? `跳过（${label(t.reason)}）` : "将受理同步"}
          <p>目标目录　<code>{t.directory}</code></p>
          <small>主机指纹　<code>{t.host_key_fingerprint || "未登记"}</code></small>
        </section>)}
        {preview.warnings.map(w => <p className="project-warning" key={w}>{w}</p>)}
        {preview.blockers.map(b => <p role="alert" className="resources-error-text" key={b}>{label(b)}</p>)}
        {preview.confirm_token && <small className="muted">请在 {formatDate(preview.expires_at)} 前确认</small>}
      </>}
    </div>
    <div className="dialog-actions">
      <button type="button" className="button" disabled={busy} onClick={close}>取消</button>
      {!preview
        ? <button type="button" className="button primary" disabled={busy || !cert.current_version_id} onClick={() => void loadPreview()}>
            {loading ? "正在预览…" : "预览全部同步"}
          </button>
        : <button type="button" className="button primary" disabled={busy || !preview.confirm_token || preview.blockers.length > 0} onClick={submit}>
            {write.pending ? "查询原请求" : "确认全部同步"}
          </button>}
    </div>
  </Dialog>;
}

function EnableAutoSyncDialog({ api, target, close, done }: {
  api: Api; target: SyncTarget; close: () => void; done: (msg: string) => void;
}) {
  const [preview, setPreview] = useState<SyncPreview>();
  const [loading, setLoading] = useState(false);
  const [loadError, setLoadError] = useState<unknown>();
  const write = useSyncWrite(api);
  const busy = loading || write.busy;
  const targetPath = "/certificates/" + encodeURIComponent(target.certificate_id) + "/sync-targets/" + encodeURIComponent(target.id);

  async function loadPreview() {
    if (busy) return;
    setLoading(true);
    setLoadError(undefined);
    write.resetPending();
    try {
      const { data } = await api<SyncPreview>(targetPath + "/preview", {
        method: "POST",
        ...jsonBody({ revision: target.revision, auto_sync: true }),
      });
      setPreview(data);
    } catch (e) {
      setLoadError(e);
    } finally {
      setLoading(false);
    }
  }

  function submit() {
    if (!preview?.confirm_token) return;
    void write.submit<SyncTarget>(
      targetPath,
      { revision: target.revision, auto_sync: true, confirm_token: preview.confirm_token },
      () => done(`已为 ${target.server_name} 开启自动同步。`),
      "PATCH",
    );
  }

  return <Dialog title="开启自动同步" close={close} busy={busy}>
    <div className="dialog-body">
      <Problem error={loadError ?? write.error} />
      <p>目标服务器：<strong>{target.server_name}</strong></p>
      <p>目标目录：<code>{target.directory}</code></p>
      {!preview && <p className="muted">开启自动同步后，未来发布的版本（含私钥）将自动同步到此目录。开启本身不会立即下发当前版本，如需补齐请手动点击同步。</p>}
      {preview && <>
        {preview.scope.targets.map(t => <section className="project-progress" key={t.server_id}>
          <small>主机指纹　<code>{t.host_key_fingerprint || "未登记"}</code></small>
          {t.reason && <p className="resources-error-text">{label(t.reason)}</p>}
        </section>)}
        {preview.warnings.map(w => <p className="project-warning" key={w}>{w}</p>)}
        {preview.blockers.map(b => <p role="alert" className="resources-error-text" key={b}>{label(b)}</p>)}
      </>}
    </div>
    <div className="dialog-actions">
      <button type="button" className="button" disabled={busy} onClick={close}>取消</button>
      {!preview
        ? <button type="button" className="button primary" disabled={busy} onClick={() => void loadPreview()}>
            {loading ? "正在核对…" : "预览授权范围"}
          </button>
        : <button type="button" className="button primary" disabled={busy || !preview.confirm_token || preview.blockers.length > 0} onClick={submit}>
            {write.pending ? "查询原请求" : "确认开启自动同步"}
          </button>}
    </div>
  </Dialog>;
}

function RemoveTargetDialog({ api, target, close, done }: {
  api: Api; target: SyncTarget; close: () => void; done: (msg: string) => void;
}) {
  const needsAck = target.state === "needs_review";
  const [ack, setAck] = useState(false);
  const write = useSyncWrite(api);
  const targetPath = "/certificates/" + encodeURIComponent(target.certificate_id) + "/sync-targets/" + encodeURIComponent(target.id);

  function submit() {
    if (needsAck && !ack) return;
    const qs = new URLSearchParams({ revision: String(target.revision) });
    if (needsAck) qs.set("acknowledge_unknown", "true");
    void write.submit<{ deleted: boolean }>(
      targetPath + "?" + qs.toString(),
      undefined,
      () => done(`已解除 ${target.server_name} 的同步关系（远端已落盘副本保留）。`),
      "DELETE",
    );
  }

  return <Dialog title="解除服务器同步关系" close={close} busy={write.busy}>
    <div className="dialog-body">
      <Problem error={write.error} />
      <p>目标服务器：<strong>{target.server_name}</strong></p>
      <p>目标目录：<code>{target.directory}</code></p>
      <p className="project-warning">解除关系后将停止后续同步，但不会删除目标服务器上已存在的证书与私钥副本。</p>
      {needsAck && <label className="servers-checkbox">
        <input type="checkbox" disabled={write.busy} checked={ack} onChange={e => setAck(e.target.checked)} />
        我已了解当前远端结果待核实或授权已冻结，确认放弃跟踪并保留远端文件
      </label>}
    </div>
    <div className="dialog-actions">
      <button type="button" className="button" disabled={write.busy} onClick={close}>取消</button>
      <button type="button" className="button danger" disabled={write.busy || (needsAck && !ack)} onClick={submit}>
        {write.pending ? "查询原请求" : "确认解除关系"}
      </button>
    </div>
  </Dialog>;
}

export function CertificateSyncSection({ props, cert }: { props: Props; cert: Certificate }) {
  const { api, refresh, readOnly } = props;
  const path = "/certificates/" + encodeURIComponent(cert.id) + "/sync-targets";
  const query = useResource<SyncTarget[]>(api, path, refresh, pollTargets);
  const targets = query.result?.data ?? [];
  const existingServerIDs = new Set(targets.map(t => t.server_id));

  const [adding, setAdding] = useState(false);
  const [syncingAll, setSyncingAll] = useState(false);
  const [enabling, setEnabling] = useState<SyncTarget>();
  const [removing, setRemoving] = useState<SyncTarget>();
  const notify = useNotify();
  const write = useSyncWrite(api);
  const blocked = write.busy || !!write.pending;
  const [checks, setChecks] = useState<Record<string, string>>({});

  async function copyDirectory(dir: string) {
    try {
      await navigator.clipboard.writeText(dir);
      notify({ title: "已复制目标路径", tone: "green" });
    } catch {
      notify({ title: "复制失败", detail: "浏览器无法写入剪贴板，请手动复制路径。", tone: "red" });
    }
  }

  function disableAutoSync(t: SyncTarget) {
    const tPath = path + "/" + encodeURIComponent(t.id);
    void write.submit<SyncTarget>(
      tPath,
      { revision: t.revision, auto_sync: false },
      () => {
        notify({ title: "已关闭自动同步", detail: t.server_name + (t.state === "syncing" ? " · 已开始的任务将继续完成。" : ""), tone: "green" });
        query.reload();
      },
      "PATCH",
    );
  }

  function triggerSingleSync(t: SyncTarget) {
    if (!cert.current_version_id) return;
    const tPath = path + "/" + encodeURIComponent(t.id) + "/sync";
    const body: Record<string, unknown> = { revision: t.revision, version_id: cert.current_version_id };
    if (t.state === "failed" && t.last_task_id) body.retry_of = t.last_task_id;
    void write.submit<TaskReceipt>(
      tPath,
      body,
      r => {
        notify({ title: "同步任务已受理", detail: t.server_name, tone: "blue", href: "#/tasks/" + encodeURIComponent(r.task_id), onceKey: "task:" + r.task_id + ":accepted" });
        query.reload();
      },
    );
  }

  function triggerReconcile(t: SyncTarget) {
    const tPath = path + "/" + encodeURIComponent(t.id) + "/reconcile";
    void write.submit<TaskReceipt>(
      tPath,
      { revision: t.revision },
      r => {
        setChecks(prev => ({ ...prev, [t.id]: r.task_id }));
        notify({ title: "只读核实任务已受理", detail: t.server_name, tone: "blue", href: "#/tasks/" + encodeURIComponent(r.task_id), onceKey: "task:" + r.task_id + ":accepted" });
        query.reload();
      },
    );
  }

  return <section className="panel resources-panel" aria-labelledby="cert-sync-heading">
    <header className="resources-toolbar">
      <div>
        <h2 id="cert-sync-heading">服务器同步</h2>
        <p className="muted">同步止于目标机固定目录的四份文件核验，不绑定工作负载、不重载或重启服务。</p>
      </div>
      {!readOnly && <div className="resources-actions">
        {targets.length > 0 && <button type="button" className="button" disabled={blocked || !cert.current_version_id} onClick={() => setSyncingAll(true)}>
          <Icon name="refresh" size={15} />全部同步
        </button>}
        <button type="button" className="button primary" disabled={blocked} onClick={() => setAdding(true)}>
          <Icon name="plus" size={15} />添加服务器
        </button>
      </div>}
    </header>
    <ErrorNotice error={query.error?.cause} />
    <Problem error={write.error} />
    {write.pending && <button type="button" className="button" disabled={write.busy} onClick={() => void write.retryReceipt()}>查询原同步请求</button>}
    {query.pending && !query.result && <p role="status">正在读取服务器同步关系…</p>}
    {!query.error && query.result && targets.length === 0 && (
      <Empty title="尚未配置服务器同步" description="可多选已验证 SSH 指纹的服务器，将本证书同步到固定目录。" />
    )}
    {targets.length > 0 && <ResourceTable label="服务器同步关系" columns={["服务器 / 目标目录", "自动同步", "版本与核验", "状态", "最近任务", "操作"]}>
      {targets.map(t => {
        const frozen = t.reason === "authorization_frozen";
        const busy = blocked || t.state === "syncing" || !!checks[t.id];
        return <tr key={t.id}>
          <td>
            <a className="resources-link" href={"#/servers/" + encodeURIComponent(t.server_id)}>{t.server_name}</a>
            <div className="certificate-path">
              <code>{t.directory}</code>
              <button type="button" aria-label={"复制 " + t.server_name + " 目标目录"} className="icon-button" onClick={() => void copyDirectory(t.directory)}>
                <Icon name="copy" size={14} />
              </button>
            </div>
          </td>
          <td>
            <State value={t.auto_sync ? "enabled" : "disabled"} />
            {!readOnly && !frozen && <div>
              <button type="button" className="button ghost" disabled={blocked}
                onClick={() => t.auto_sync ? disableAutoSync(t) : setEnabling(t)}>
                {t.auto_sync ? "关闭" : "开启"}
              </button>
            </div>}
          </td>
          <td>
            <div>当前 <code>{shortID(t.current_version_id)}</code></div>
            <small className="muted">已核验 <code>{shortID(t.verified_version_id)}</code> · {formatDate(t.verified_at)}</small>
          </td>
          <td>
            <State value={t.state} />
            {t.reason && <div className="resources-error-text">{label(t.reason)}</div>}
          </td>
          <td>
            {t.last_task_id
              ? <><a className="resources-link" href={"#/tasks/" + encodeURIComponent(t.last_task_id)}>查看任务</a><br /><small className="muted">{formatDate(t.last_attempt_at)}</small></>
              : "—"}
          </td>
          <td>
            {!readOnly && <div className="resources-actions">
              {checks[t.id] ? <ReconcileProgress key={checks[t.id]} api={api} id={checks[t.id]} finish={() => {
                setChecks(prev => { const next = { ...prev }; delete next[t.id]; return next; });
                query.reload();
              }} /> : t.state === "needs_review" && !frozen && (
                <button type="button" className="button" disabled={busy} onClick={() => triggerReconcile(t)}>核实</button>
              )}
              {t.state !== "needs_review" && (
                <button type="button" className="button" disabled={busy || !cert.current_version_id} onClick={() => triggerSingleSync(t)}>
                  {t.state === "failed" ? "重试" : "同步"}
                </button>
              )}
              <button type="button" className="button danger" disabled={busy} onClick={() => setRemoving(t)}>移除</button>
            </div>}
          </td>
        </tr>;
      })}
    </ResourceTable>}
    {adding && <AddServersDialog api={api} cert={cert} existingServerIDs={existingServerIDs} refresh={refresh}
      close={() => setAdding(false)} done={msg => { setAdding(false); notify({ title: msg, tone: msg.includes("受理") ? "blue" : "green", ...(msg.includes("受理") ? { href: "#/tasks" } : {}) }); query.reload(); }} />}
    {syncingAll && <SyncAllDialog api={api} cert={cert}
      close={() => setSyncingAll(false)} done={msg => { setSyncingAll(false); notify({ title: msg, tone: msg.includes("受理") ? "blue" : "green", ...(msg.includes("受理") ? { href: "#/tasks" } : {}) }); query.reload(); }} />}
    {enabling && <EnableAutoSyncDialog api={api} target={enabling}
      close={() => setEnabling(undefined)} done={msg => { setEnabling(undefined); notify({ title: msg, tone: msg.includes("受理") ? "blue" : "green", ...(msg.includes("受理") ? { href: "#/tasks" } : {}) }); query.reload(); }} />}
    {removing && <RemoveTargetDialog api={api} target={removing}
      close={() => setRemoving(undefined)} done={msg => { setRemoving(undefined); notify({ title: msg, tone: msg.includes("受理") ? "blue" : "green", ...(msg.includes("受理") ? { href: "#/tasks" } : {}) }); query.reload(); }} />}
  </section>;
}

export function ServerCertificateSyncSection({ api, serverId, refresh }: { api: Api; serverId: string; refresh: number }) {
  const path = "/servers/" + encodeURIComponent(serverId) + "/certificate-sync-targets";
  const query = useResource<SyncTarget[]>(api, path, refresh, pollTargets);
  const targets = query.result?.data ?? [];
  const notify = useNotify();

  async function copyDirectory(dir: string) {
    try {
      await navigator.clipboard.writeText(dir);
      notify({ title: "已复制目标路径", tone: "green" });
    } catch {
      notify({ title: "复制失败", detail: "浏览器无法写入剪贴板，请手动复制路径。", tone: "red" });
    }
  }

  return <section className="panel servers-panel" aria-labelledby="server-cert-sync-heading">
    <header className="panel-header servers-header">
      <div>
        <h3 id="server-cert-sync-heading">已关联证书（只读）</h3>
        <p className="muted">同步关系的添加、开关、手动同步与解除请在对应证书详情中操作。</p>
      </div>
    </header>
    <ErrorNotice error={query.error?.cause} />
    {query.pending && !query.result && <p className="muted" role="status">正在读取关联证书…</p>}
    {!query.error && query.result && targets.length === 0 && <p className="muted">该服务器尚未关联任何证书同步关系。</p>}
    {targets.length > 0 && <ResourceTable label="服务器已关联证书" columns={["证书", "目标目录", "证书到期", "自动同步", "同步状态", "最近任务"]}>
      {targets.map(t => <tr key={t.id}>
        <td><a className="resources-link" href={route("list", t.certificate_id)}>{t.certificate_name}</a></td>
        <td>
          <div className="certificate-path">
            <code>{t.directory}</code>
            <button type="button" aria-label={"复制 " + t.certificate_name + " 目标目录"} className="icon-button" onClick={() => void copyDirectory(t.directory)}>
              <Icon name="copy" size={14} />
            </button>
          </div>
        </td>
        <td>{formatDate(t.not_after)}</td>
        <td><State value={t.auto_sync ? "enabled" : "disabled"} /></td>
        <td>
          <State value={t.state} />
          {t.reason && <div className="resources-error-text">{label(t.reason)}</div>}
        </td>
        <td>{t.last_task_id ? <a className="resources-link" href={"#/tasks/" + encodeURIComponent(t.last_task_id)}>查看任务</a> : "—"}</td>
      </tr>)}
    </ResourceTable>}
  </section>;
}
