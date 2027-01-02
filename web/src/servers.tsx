import { useNotify } from "./notifications";
import { useCallback, useEffect, useId, useState } from "react";
import type { FormEvent } from "react";
import { ApiError, jsonBody } from "./api";
import type { Api } from "./api";
import { useMetricHistory, ranges, resources, percentLabel, diskMounts, diskMountKey, diskResource, loadLabel, loadResource, type HistoryRange } from "./metrics";
import { MetricChart } from "./usage-chart";
import { useQuery } from "./query";
import { useResourceOperation } from "./resource-operation";
import type { Metric, Server } from "./types";
import { Badge, Empty, ErrorNotice, formatDate, formatSize, hostAddress, Icon, SearchField, useModal } from "./ui";
import { DeletionPanel, deletionSummary } from "./server-deletion";
import { ServerCertificateSyncSection } from "./certificate-sync";
import "./servers.css";
import { ServerFiles } from "./server-files";

interface ServersPageProps {
  files?: string;
  api: Api;
  selectedId?: string;
  refresh: number;
  readOnly?: boolean;
}

function withoutCredentials({ ssh_secret: _secret, ssh_passphrase: _passphrase, ...server }: Server & {
  ssh_secret?: string;
  ssh_passphrase?: string;
}): Server {
  return server;
}

function serverPath(id: string) {
  return `/servers/${encodeURIComponent(id)}`;
}

function displayDate(value?: string | null) {
  return value ? formatDate(value) : "—";
}

export function ServersPage({ api, selectedId, refresh, readOnly = false, files }: ServersPageProps) {
  if (selectedId && files !== undefined && !readOnly) {
    return <ServerFiles api={api} id={selectedId} workload={files} refresh={refresh} />;
  }
  return (
    <div className="servers-page">
      {selectedId === undefined ? (
        <ServerList api={api} refresh={refresh} readOnly={readOnly} />
      ) : (
        <ServerDetail key={selectedId} api={api} id={selectedId} refresh={refresh} readOnly={readOnly} />
      )}
    </div>
  );
}

type PageContext = { api: Api; refresh: number; readOnly: boolean };

function ServerList({ api, refresh, readOnly }: PageContext) {
  const read = useCallback(async (signal: AbortSignal) => {
    const { data } = await api<Server[]>("/servers", { signal });
    return data.map(withoutCredentials);
  }, [api]);
  const list = useQuery(read, refresh);
  useEffect(() => {
    if (!list.data?.some(s => s.deletion?.status === "running")) return;
    const timer = window.setTimeout(list.reload, 1200);
    return () => clearTimeout(timer);
  }, [list.data, list.error]);
  const [search, setSearch] = useState("");
  const [status, setStatus] = useState("");
  const [creating, setCreating] = useState(false);
  const term = search.trim().toLowerCase();
  const matching = list.data?.filter((server) => (
    (!status || status === serverStatus(server)) &&
    (!term || [server.name, server.host, hostAddress(server), server.username].some((value) => value.toLowerCase().includes(term)))
  ));

  return (
    <section className="collection" aria-label="服务器列表">
      <header className="page-heading servers-header">
        <div>
          <h2>服务器列表</h2>
          {list.data && <p className="muted">共 {list.data.length} 台服务器{(term || status) && " · 匹配 " + matching?.length + " 台"}</p>}
        </div>
        {!readOnly && <button type="button" className="button primary" onClick={() => setCreating(true)}><Icon name="plus" size={16} />新建服务器</button>}
      </header>
      <div className="list-filters">
        <SearchField label="搜索服务器" placeholder="名称、主机或用户名" value={search} onChange={setSearch} />
        <select aria-label="服务器状态" value={status} onChange={event => setStatus(event.target.value)}>
          <option value="">全部状态</option>
          <option value="online">在线</option>
          <option value="offline">离线</option>
          <option value="unknown">待探测</option>
          <option value="root_required">需要迁移至 root SSH</option>
        </select>
        {(term || status) && <button className="button ghost" onClick={() => { setSearch(""); setStatus(""); }}>重置筛选</button>}
      </div>
      {list.error != null && (
        <div className="servers-feedback">
          <ErrorNotice error={list.error} />
          <button type="button" className="button ghost" onClick={list.reload}>重新读取列表</button>
        </div>
      )}
      {list.loading && !list.data && <p className="muted" role="status">正在读取服务器列表…</p>}
      {matching && (matching.length ? (
        <div className="panel table-scroll servers-list-wrap">
          <table className="data-table servers-list" role="table" aria-label="服务器">
            <thead role="rowgroup"><tr role="row">
              <th scope="col" role="columnheader">名称</th>
              <th scope="col" role="columnheader">状态</th>
              <th scope="col" role="columnheader">SSH 主机</th>
              <th scope="col" role="columnheader">系统与配置</th>
              <th scope="col" role="columnheader">最近连通</th>
            </tr></thead>
            <tbody role="rowgroup">
              {matching.map((server) => (
                <tr className="detail-row" key={server.id} role="row">
                  <td role="cell">
                    <div className="servers-name">
                      <span className="resource-icon"><Icon name="server" size={17} /></span>
                      <a className="servers-link" href={`#${serverPath(server.id)}`}>{server.name}</a>
                    </div>
                  </td>
                  <td role="cell"><Badge value={serverStatus(server)} />{server.deletion && <div>{deletionSummary(server.deletion)}</div>}</td>
                  <td role="cell" className="servers-host">
                    <span className="mono">{hostAddress(server)}</span>
                    <span className="muted">{server.username}</span>
                  </td>
                  <td role="cell" className="servers-config">
                    {server.os_info || "—"}
                    <small>{[server.cpu_cores > 0 && server.cpu_cores + " 核", server.memory_total_bytes > 0 && formatSize(server.memory_total_bytes)].filter(Boolean).join(" · ")}</small>
                  </td>
                  <td role="cell" className="servers-last-seen">
                    <span className="servers-mobile-label" aria-hidden="true">最近连通 </span>{displayDate(server.last_seen_at)}
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      ) : list.data?.length ? (
        <Empty title="没有匹配的服务器" description="可以更换关键词或状态。" />
      ) : (
        <Empty title="暂无服务器" description={readOnly ? undefined : "添加服务器后即可探测连通性并查看监控。"} />
      ))}
      {creating && !readOnly && (
        <ServerForm api={api} onClose={() => setCreating(false)} onSaved={(server) => {
          setCreating(false);
          window.location.hash = serverPath(server.id);
        }} />
      )}
    </section>
  );
}

function serverStatus(server: Server) {
  return server.username !== "root" || server.status === "root_required" ? "root_required" : server.status === "online" || server.status === "offline" ? server.status : "unknown";
}

const detailTabs = [
  { id: "overview", label: "概览" }, { id: "history", label: "监控历史" }, { id: "config", label: "主机配置" },
] as const;
type DetailTab = typeof detailTabs[number]["id"];

function ServerDetail({ api, id, refresh, readOnly }: PageContext & { id: string }) {
  const path = serverPath(id);
  const read = useCallback(async (signal: AbortSignal) => {
    const { data } = await api<Server>(path, { signal });
    return withoutCredentials(data);
  }, [api, path]);
  const trust = useResourceOperation(api, path);
  const { revision, pending, message, error: trustError } = trust.operation;
  const detail = useQuery(read, `${refresh}:${revision}`);
  const [deleting, setDeleting] = useState(false);
  const [gone, setGone] = useState(false);
  const server = gone ? undefined : detail.data;
  const [editing, setEditing] = useState<Server | null>(null);
  const [tab, setTab] = useState<DetailTab>("overview");
  const tabId = useId();
  const [probing, setProbing] = useState(false);
  const [failure, setFailure] = useState<{ error: unknown; address: string }>();
  const notify = useNotify();
  const busy = probing || !!pending || deleting || server?.deletion?.status === "running";

  useEffect(() => {
    if (deleting || server?.deletion?.status === "running" || trustError != null || message) setTab("config");
  }, [deleting, server?.deletion?.status, trustError, message]);

  async function probe() {
    if (!server || trust.get().pending) return;
    trust.set({ revision });
    setProbing(true);
    setFailure(undefined);
    try {
      const { data } = await api<Server>(`${path}/probe`, { method: "POST" });
      detail.replace(withoutCredentials(data));
      notify({ title: "探测完成，主机信息已更新。", tone: "green", detail: server.name });
    } catch (error) {
      setFailure({ error, address: hostAddress(server) });
      detail.reload();
    } finally {
      setProbing(false);
    }
  }

  async function confirmHostKey(observed: string) {
    if (!server || busy || readOnly || trust.get() !== trust.operation) return;
    trust.set({ revision, pending: "trust-host-key" });
    setFailure(undefined);
    try {
      const { data } = await api<Server>(`${path}/trust-host-key`, { method: "POST", ...jsonBody({ confirm_change: true }) });
      if (data?.id !== server.id || typeof data.host !== "string" || !Number.isInteger(data.port) || !data.host_key_fingerprint) {
        throw new Error("确认指纹的回执不完整。");
      }
      if (data.host !== server.host || data.port !== server.port) {
        throw new Error(`回执中的 SSH 端点已变为 ${hostAddress(data)}。`);
      }
      if (data.host_key_fingerprint !== observed) {
        throw new Error(`回执中保存的指纹 ${data.host_key_fingerprint} 与本次检测的指纹不同。`);
      }
      trust.set({ revision: revision + 1 });
      notify({ title: "新指纹已保存", detail: "请点击「同步探测」验证连接。", tone: "blue", persistent: true });
    } catch (error) {
      trust.set({ revision: revision + 1, error, message: `本次核对的是 ${hostAddress(server)} 的 ${observed}。请核对服务器详情中最新保存的指纹。` });
    }
  }

  return (
    <>
      <a className="servers-back servers-link" href="#/servers"><Icon name="arrow-left" size={16} />返回服务器列表</a>
      <section className="servers-detail-page" aria-label="服务器详情">
      <div className="servers-detail-heading">
        <header className="servers-header">
          <div>
            <div className="servers-heading">
              <h2>{server?.name ?? "服务器详情"}</h2>
              {server && <Badge value={serverStatus(server)} />}
            </div>
            {server && <p className="servers-identity-line muted">
              <span className="mono">{server.username}@{hostAddress(server)}</span>
              {server.os_info && <span>{server.os_info}</span>}
              {server.cpu_cores > 0 && <span>{server.cpu_cores} 核</span>}
              {server.memory_total_bytes > 0 && <span>{formatSize(server.memory_total_bytes)}</span>}
              {readOnly && <span>本地只读演示</span>}
            </p>}
          </div>
          {server && !readOnly && (
            <div className="servers-actions">
              <a className="button" href={"#" + path + "/files"}>文件管理</a>
              <button type="button" className="button ghost" disabled={busy} onClick={() => setEditing(server)}><Icon name="pencil" size={15} />编辑服务器</button>
              <button type="button" className="button primary" disabled={busy} onClick={probe}>
                <Icon name="activity" size={16} />{probing ? "正在探测…" : "同步探测"}
              </button>
            </div>
          )}
        </header>
        {!gone && detail.error != null && (
          <div className="servers-feedback">
            <ErrorNotice error={detail.error} />
            <button type="button" className="button ghost" onClick={detail.reload}>重新读取详情</button>
          </div>
        )}
        {detail.loading && !server && <p className="muted" role="status">正在读取服务器详情…</p>}
        {failure && <ProbeError error={failure.error} server={server} onTrust={
          server && hostAddress(server) === failure.address && !readOnly && !busy && !detail.loading && !detail.error ? confirmHostKey : undefined
        } />}
        <ErrorNotice error={trustError} />
        {message && <p className="servers-feedback muted" role="status">{message}</p>}
        {(deleting || server?.deletion) && <p className="servers-feedback muted" role="status">
          {server?.deletion ? deletionSummary(server.deletion) : "正在处理服务器删除任务。"} <button type="button" className="button ghost" onClick={() => setTab("config")}>查看删除进度</button>
        </p>}
        {server?.last_error && <p className="servers-last-error"><strong>最近连接错误</strong> {server.last_error}</p>}
      </div>
      {server && <nav className="servers-detail-tabs" role="tablist" aria-label="服务器详情标签">
        {detailTabs.map(({ id: key, label }, index) => <button key={key} type="button" role="tab"
          id={`${tabId}-tab-${key}`} aria-controls={`${tabId}-panel-${key}`} aria-selected={tab === key}
          tabIndex={tab === key ? 0 : -1} onClick={() => setTab(key)} onKeyDown={event => {
            const next = event.key === "ArrowRight" ? (index + 1) % detailTabs.length :
              event.key === "ArrowLeft" ? (index + detailTabs.length - 1) % detailTabs.length :
              event.key === "Home" ? 0 : event.key === "End" ? detailTabs.length - 1 : -1;
            if (next < 0) return;
            event.preventDefault();
            setTab(detailTabs[next].id);
            document.getElementById(`${tabId}-tab-${detailTabs[next].id}`)?.focus();
          }}>{label}</button>)}
      </nav>}
      {server && <ServerMonitoring api={api} path={path} server={server} refresh={refresh} tab={tab} tabId={tabId} onHistory={() => setTab("history")} />}
      <div className="servers-detail-pane" role={server ? "tabpanel" : undefined} id={`${tabId}-panel-config`}
        aria-labelledby={server ? `${tabId}-tab-config` : undefined} hidden={!!server && tab !== "config"}>
        {server && <>
          <section className="panel servers-host-config" aria-label="基本信息与连接配置">
            <header className="servers-header">
              <h3>基本信息与连接配置</h3>
              <a href={"#/backups/storage:cache:" + encodeURIComponent(server.id)}>备份缓存设置</a>
              {!readOnly && <button type="button" className="button" disabled={busy} onClick={() => setEditing(server)}>编辑配置</button>}
            </header>
            <ServerFacts server={server} />
          </section>
          <ServerCertificateSyncSection api={api} serverId={server.id} refresh={refresh} />
        </>}
        {!readOnly && <div className="servers-config-danger">
          {server && <div><strong>彻底删除服务器</strong><p className="muted">预览受管资源与备份影响，确认后才能执行。</p></div>}
          <DeletionPanel api={api} id={id} server={server} setDeleting={setDeleting} setGone={setGone} disabled={busy} reload={detail.reload} />
        </div>}
      </div>
      </section>
      {editing && !readOnly && (
        <ServerForm api={api} server={editing} onClose={() => setEditing(null)} onSaved={(saved) => {
          detail.replace(saved);
          trust.set({ revision });
          setEditing(null);
          setFailure(undefined);
          notify({ title: "服务器配置已保存", detail: saved.name, tone: "green" });
        }} />
      )}
    </>
  );
}

function ServerFacts({ server }: { server: Server }) {
  const capable = [
    ["systemd", server.capabilities?.systemd],
    ["Docker Compose", server.capabilities?.docker_compose],
  ].filter(([, supported]) => supported).map(([label]) => label).join("、");
  const probed = Boolean(server.os_info || server.arch || server.cpu_cores || server.memory_total_bytes);
  return (
    <>
      <dl className="servers-facts">
        <div><dt>操作系统</dt><dd>{server.os_info || "—"}</dd></div>
        <div><dt>CPU 架构与核数</dt><dd>{[server.arch, server.cpu_cores > 0 ? `${server.cpu_cores} 核` : ""].filter(Boolean).join(" · ") || "—"}</dd></div>
        <div><dt>总内存</dt><dd>{server.memory_total_bytes > 0 ? formatSize(server.memory_total_bytes) : "—"}</dd></div>
        <div><dt>最近连通</dt><dd>{displayDate(server.last_seen_at)}</dd></div>
        <div><dt>SSH 认证</dt><dd>{server.auth_type === "private_key" ? "私钥" : "密码"}</dd></div>
        <div><dt>受管目录</dt><dd className="mono">{server.managed_root}</dd></div>
        <div><dt>持久缓存根目录</dt><dd className="mono">{server.backup_cache_root || "未配置"}</dd></div>
        <div><dt>本机流式直读</dt><dd>{server.backup_local_stream ? "已开启" : "关闭"}</dd></div>
        <div><dt>已探测能力</dt><dd>{probed ? capable || "未检测到" : "待探测"}</dd></div>
        <div><dt>监控采集</dt><dd>{server.monitor_enabled ? `每 ${server.monitor_interval_sec} 秒采集` : "已停用"}</dd></div>
        <div className="servers-fingerprint"><dt>SSH 主机指纹（SHA-256）</dt><dd className="mono">{server.host_key_fingerprint || "首次连通后记录"}</dd></div>
      </dl>
    </>
  );
}

function ProbeError({ error, server, onTrust }: { error: unknown; server?: Server; onTrust?: (observed: string) => void }) {
  if (!(error instanceof ApiError)) return <ErrorNotice error={error} />;
  if (error.code === "SSH_HOSTKEY_MISMATCH") {
    const { expected_fingerprint: expected, observed_fingerprint: observed } = error.details ?? {};
    const canConfirm = error.status === 409 && server && expected === server.host_key_fingerprint && !!expected &&
      typeof observed === "string" && observed.length > 0 && observed.trim() === observed && observed !== expected;
    return (
      <div className="servers-last-error" role="alert">
        <strong>SSH 主机指纹不一致，请核对主机身份。</strong>
        <dl className="servers-facts">
          <div><dt>已保存指纹</dt><dd className="mono">{typeof expected === "string" ? expected : "—"}</dd></div>
          <div><dt>本次检测指纹</dt><dd className="mono">{typeof observed === "string" ? observed : "—"}</dd></div>
        </dl>
        {canConfirm && onTrust && <>
          <p>请通过可信渠道核对 {hostAddress(server)} 的新指纹。确认后，后端会重新连接并保存当时读取的指纹。</p>
          <button type="button" className="button ghost" onClick={() => onTrust(observed)}>确认新指纹</button>
        </>}
      </div>
    );
  }
  const messages: Record<string, string> = {
    SSH_AUTH_FAILED: "SSH 认证失败，请核对用户名和凭据。",
    SSH_CONNECT_FAILED: "无法连接 SSH 主机，请核对主机地址、端口和网络。",
    SSH_TIMEOUT: "SSH 探测超时。",
    REMOTE_PERMISSION_DENIED: "探测权限不足，请核对 SSH 用户权限。",
  };
  const message = messages[error.code];
  return message ? <p className="servers-last-error" role="alert">{message}</p> : <ErrorNotice error={error} />;
}

const fieldLabels: Record<string, string> = {
  name: "服务器名称", host: "主机地址", port: "SSH 端口", username: "SSH 用户名", auth_type: "认证方式",
  ssh_secret: "SSH 凭据", ssh_passphrase: "私钥口令", managed_root: "受管目录", monitor_interval_sec: "采集间隔",
};

function FormError({ error }: { error: unknown }) {
  if (typeof error === "string") return <p className="servers-last-error" role="alert">{error}</p>;
  if (error instanceof ApiError && error.code === "CONFLICT" && typeof error.details?.server_id === "string") {
    return <p className="servers-last-error" role="alert">服务器有已部署的工作负载或进行中的任务，暂时无法更改主机地址、SSH 端口或受管目录。</p>;
  }
  if (error instanceof ApiError && error.code === "VALIDATION_ERROR" && typeof error.details?.field === "string") {
    const { field, reason } = error.details;
    const label = fieldLabels[field] || "配置";
    const hints: Record<string, string> = {
      required: "为必填项。",
      out_of_range: field === "port" ? "须为 1 至 65535 之间的整数。" : "超出允许范围，采集间隔至少为 5 秒。",
      must_be_absolute: "须使用以 / 开头的绝对路径。",
      forbidden_root: "须填写专用目录。",
      forbidden_system_root: "须填写允许使用的专用目录。",
      path_traversal: "不能包含 . 或 .. 路径段。",
      invalid_characters: "含有空格或无效字符。",
    };
    return <p className="servers-last-error" role="alert">「{label}」{typeof reason === "string" && hints[reason] || "格式无效，请检查输入。"}</p>;
  }
  return <ErrorNotice error={error} />;
}

function ServerForm({ api, server, onClose, onSaved }: {
  api: Api;
  server?: Server;
  onClose: () => void;
  onSaved: (server: Server) => void;
}) {
  const titleId = useId();
  const dialog = useModal();
  const [auth, setAuth] = useState<Server["auth_type"]>(server?.auth_type ?? "password");
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState<unknown>();
  const isKey = auth === "private_key";
  const migratingRoot = Boolean(server && server.username !== "root");
  const needsSecret = !server || migratingRoot || auth !== server.auth_type;
  const secretHint = needsSecret ? undefined : "留空保留现有凭据";

  function dismiss() {
    dialog.current?.close();
    onClose();
  }

  async function save(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (saving) return;
    const form = new FormData(event.currentTarget);
    const text = (key: string) => String(form.get(key) ?? "");
    const values = {
      name: text("name").trim(),
      host: text("host").trim(),
      port: Number(text("port") || 22),
      username: "root",
      auth_type: auth,
      managed_root: text("managed_root") || "/opt/stackpier",
      backup_cache_root: text("backup_cache_root").trim(),
      backup_local_stream: form.has("backup_local_stream"),
      monitor_enabled: form.has("monitor_enabled"),
      monitor_interval_sec: text("monitor_interval_sec") ? Number(text("monitor_interval_sec")) : undefined,
    };
    const secret = text("ssh_secret");
    const passphrase = text("ssh_passphrase");
    setError(undefined);
    if (!values.name || !values.host || !values.username) {
      setError("请填写服务器名称、主机地址和 SSH 用户名。");
      return;
    }
    if (needsSecret && !(isKey ? secret.trim() : secret)) {
      setError(isKey ? "请输入 SSH 私钥。" : "请输入 SSH 密码。");
      return;
    }
    const payload = Object.fromEntries(Object.entries(values).filter(([key, value]) =>
      value !== undefined && (!server || server[key as keyof typeof values] !== value),
    ));
    if (isKey ? secret.trim() : secret) payload.ssh_secret = secret;
    if (isKey && passphrase) payload.ssh_passphrase = passphrase;

    if (server && !Object.keys(payload).length) {
      dismiss();
      return;
    }
    setSaving(true);
    try {
      const { data } = await api<Server>(server ? serverPath(server.id) : "/servers", {
        method: server ? "PATCH" : "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(payload),
      });
      if (dialog.current) {
        dialog.current.close();
        onSaved(withoutCredentials(data));
      }
    } catch (failure) {
      setError(failure);
    } finally {
      setSaving(false);
    }
  }

  return (
    <dialog ref={dialog} className="servers-dialog sheet" aria-labelledby={titleId} closedby={saving ? "none" : "closerequest"}
      onCancel={(event) => {
        event.preventDefault();
        if (!saving) dismiss();
      }}
      onClose={(event) => {
        if (event.currentTarget.open) return;
        if (saving) event.currentTarget.showModal();
        else onClose();
      }}
    >
      <form onSubmit={save}>
        <header className="servers-header">
          <h2 id={titleId}>{server ? "编辑服务器" : "新建服务器"}</h2>
          <button className="icon-button" type="button" aria-label="关闭" disabled={saving} onClick={dismiss}><Icon name="x" /></button>
        </header>
        <div className="sheet-content">
          <fieldset disabled={saving} className="form-grid servers-form-grid">
            <h3 className="servers-form-wide">连接信息</h3>
            <label className="field">服务器名称<input name="name" defaultValue={server?.name} required autoFocus /></label>
            <label className="field">主机地址<input name="host" defaultValue={server?.host} placeholder="IP 地址或域名" required /></label>
            <label className="field">SSH 端口<input name="port" type="number" min="1" max="65535" step="1" defaultValue={server?.port ?? 22} required /></label>
            <label className="field">SSH 用户名<input name="username" value="root" readOnly /></label>
            {migratingRoot && <p className="servers-form-wide">原连接使用普通账号。请输入 root SSH 凭据，保持主机、端口和受管目录不变。</p>}
            <h3 className="servers-form-wide">SSH 认证</h3>
            <label className="field servers-form-wide">
              认证方式
              <select value={auth} onChange={(event) => setAuth(event.target.value === "private_key" ? "private_key" : "password")}>
                <option value="password">密码</option><option value="private_key">私钥</option>
              </select>
            </label>
            {isKey ? (
              <>
                <label className="field servers-form-wide">
                  SSH 私钥
                  <textarea name="ssh_secret" rows={4} placeholder={secretHint} required={needsSecret} spellCheck={false} autoComplete="off" />
                </label>
                <label className="field servers-form-wide">
                  私钥口令（可选）
                  <input name="ssh_passphrase" type="password" placeholder={server ? "留空保留现有口令" : undefined} autoComplete="new-password" />
                </label>
              </>
            ) : (
              <label className="field servers-form-wide">
                SSH 密码
                <input name="ssh_secret" type="password" placeholder={secretHint} required={needsSecret} autoComplete="new-password" />
              </label>
            )}
            <h3 className="servers-form-wide">管理与监控</h3>
            <label className="field">受管目录<input name="managed_root" defaultValue={server?.managed_root ?? "/opt/stackpier"} required /></label>
            <label className="field">
              持久缓存根目录（可选）
              <input name="backup_cache_root" defaultValue={server?.backup_cache_root ?? ""} placeholder="/data/stackpier-cache" />
            </label>
            <label className="servers-checkbox">
              <input name="backup_local_stream" type="checkbox" defaultChecked={server?.backup_local_stream ?? false} />
              允许本机安全流式直读（须经同机身份核验）
            </label>
            <label className="field">
              采集间隔（秒）
              <input name="monitor_interval_sec" type="number" min="5" step="1" defaultValue={server?.monitor_interval_sec} placeholder="沿用后端默认值" required={Boolean(server)} />
            </label>
            <label className="servers-checkbox"><input name="monitor_enabled" type="checkbox" defaultChecked={server?.monitor_enabled ?? true} />启用监控采集</label>
            {server && (
              <label className="field servers-form-wide">
                SSH 主机指纹（SHA-256，只读）
                <input className="mono" value={server.host_key_fingerprint || "首次连通后记录"} readOnly />
              </label>
            )}
          </fieldset>
        </div>
        <footer className="servers-actions servers-form-actions">
          {error != null && <div className="form-error"><FormError error={error} /></div>}
          <button type="button" className="button ghost" disabled={saving} onClick={dismiss}>取消</button>
          <button type="submit" className="button primary" disabled={saving}>{saving ? "正在保存…" : "保存服务器"}</button>
        </footer>
      </form>
    </dialog>
  );
}

function capacity(used: number, total: number) {
  return total > 0 ? `${formatSize(used)} / ${formatSize(total)}` : "暂无容量数据";
}

function ServerMonitoring({ api, path, server, refresh, tab, tabId, onHistory }: {
  api: Api; path: string; server: Server; refresh: number; tab: DetailTab; tabId: string; onHistory: () => void;
}) {
  const read = useCallback(async (signal: AbortSignal) => (
    await api<Metric | null>(`${path}/metrics/latest`, { signal })
  ).data, [api, path]);
  const latest = useQuery(read, refresh);
  const [range, setRange] = useState(0);
  const [historyRevision, setHistoryRevision] = useState(0);
  const [diskChoice, chooseDisk] = useState("");
  const sample = latest.data;
  const stale = sample && server.monitor_enabled &&
    (server.status === "offline" || Date.now() - Date.parse(sample.collected_at) > server.monitor_interval_sec * 3_000);
  const mounts = sample ? diskMounts(sample) : [];

  return (
    <>
      <div className="servers-detail-pane" role="tabpanel" id={`${tabId}-panel-overview`}
        aria-labelledby={`${tabId}-tab-overview`} hidden={tab !== "overview"}>
        <section className="servers-detail-pane" aria-label="主机监控">
          <header className="servers-header servers-monitor-toolbar">
            <div>
              <h3>实时资源</h3>
              <p className="muted">{sample ? <>最近采集 {displayDate(sample.collected_at)}{stale && " · 样本已过期"}</> : "最近采集 —"}
                {" · "}{server.monitor_enabled ? `每 ${server.monitor_interval_sec} 秒采集` : "监控采集已停用"}</p>
            </div>
            <div className="servers-actions">
              <button type="button" className="button ghost" onClick={onHistory}>监控历史 <Icon name="arrow-right" size={14} /></button>
              <button type="button" className="button" disabled={latest.loading} onClick={() => {
                latest.reload();
                setHistoryRevision(previous => previous + 1);
              }}><Icon name="refresh" size={15} />刷新监控</button>
            </div>
          </header>
          {latest.error != null && <ErrorNotice error={latest.error} />}
          {latest.loading && sample === undefined && <p className="muted" role="status">正在读取最近采样…</p>}
          {sample === null && <div className="panel servers-panel"><Empty title="暂无监控样本" description={server.monitor_enabled ? "首次采集完成后会显示资源占用。" : "此服务器已停用监控采集。"} /></div>}
          {sample && <>
            <div className="panel servers-metric-grid servers-health-grid">
              {resources.slice(0, 2).map(resource => {
                const value = resource.read(sample);
                return <div className="servers-metric servers-health-stat" data-resource={resource.key} key={resource.key}>
                  <span>{resource.label}使用率</span>
                  <strong>{percentLabel(value)}</strong>
                  <div className="metric-track" aria-hidden="true"><span style={{ width: `${value ?? 0}%` }} /></div>
                  <small className="muted">{resource.key === "cpu" ? server.cpu_cores > 0 ? `${server.cpu_cores} 核 · 当前使用率` : "当前使用率" :
                    capacity(sample.mem_used_bytes, sample.mem_total_bytes)}</small>
                </div>;
              })}
              <div className="servers-health-stat servers-load-stat">
                <span>平均负载（1 分钟）</span>
                <strong>{loadLabel(loadResource.read(sample))}</strong>
                <div className="servers-load-detail"><span>5 分钟 <b>{loadLabel(sample.load_5)}</b></span><span>15 分钟 <b>{loadLabel(sample.load_15)}</b></span></div>
                <small className="muted">{server.cpu_cores > 0 ? `${server.cpu_cores} 核 · ` : ""}负载与 CPU 使用率分别统计</small>
              </div>
            </div>
            <section className="panel servers-disk-panel" aria-label="磁盘分区">
              <header className="panel-header">
                <div><h3>磁盘分区</h3><p>{mounts.length ? `${mounts.length} 个挂载点 · 容量与使用情况` : "旧采样 · 仅根分区容量"}</p></div>
                <button type="button" className="button ghost" onClick={onHistory}>查看磁盘历史 <Icon name="arrow-right" size={14} /></button>
              </header>
              <div className="table-scroll servers-disks-table" role="region" aria-label="磁盘容量" tabIndex={0}>
                <table className="data-table">
                  <thead><tr><th scope="col">挂载点 / 设备</th><th scope="col">总容量</th><th scope="col">已用</th><th scope="col">可用</th><th scope="col">使用率</th></tr></thead>
                  <tbody>{mounts.length ? mounts.map(disk => {
                    const value = diskResource(disk).read(sample);
                    return <tr key={diskMountKey(disk)} aria-label={`${disk.mount_point} · ${disk.device}`}>
                      <td><strong className="mono">{disk.mount_point}</strong><small className="mono">{disk.device} · {disk.fs_type}</small></td>
                      <td>{formatSize(disk.total_bytes)}</td><td>{formatSize(disk.used_bytes)}</td><td>{formatSize(disk.avail_bytes)}</td>
                      <td><DiskUsage value={value} /></td>
                    </tr>;
                  }) : <tr>
                    <td><strong className="mono">/</strong><small>根分区（旧采样）</small></td>
                    <td>{sample.disk_total_bytes > 0 ? formatSize(sample.disk_total_bytes) : "—"}</td>
                    <td>{sample.disk_total_bytes > 0 ? formatSize(sample.disk_used_bytes) : "—"}</td>
                    <td>—</td><td><DiskUsage value={resources[2].read(sample)} /></td>
                  </tr>}</tbody>
                </table>
              </div>
              {!mounts.length && sample.disk_total_bytes <= 0 ? <p className="servers-disk-note muted">暂无容量数据</p> :
                <p className="servers-disk-note muted">可用空间按文件系统报告值显示</p>}
            </section>
          </>}
        </section>
      </div>
      <div className="servers-detail-pane" role="tabpanel" id={`${tabId}-panel-history`}
        aria-labelledby={`${tabId}-tab-history`} hidden={tab !== "history"}>
        <MetricHistory key={range} api={api} path={path} range={ranges[range]} rangeIndex={range} setRange={setRange} refresh={refresh}
          revision={historyRevision} interval={server.monitor_interval_sec} diskChoice={diskChoice} chooseDisk={chooseDisk} />
      </div>
    </>
  );
}

function DiskUsage({ value }: { value: number | null }) {
  return <div className="servers-disk-usage" data-resource="disk">
    <div className="metric-track" aria-hidden="true"><span style={{ width: `${value ?? 0}%` }} /></div>
    <strong>{percentLabel(value)}</strong>
  </div>;
}

function MetricHistory({ api, path, range, rangeIndex, setRange, refresh, revision, interval, diskChoice, chooseDisk }: {
  api: Api; path: string; range: HistoryRange; rangeIndex: number; setRange: (range: number) => void;
  refresh: number; revision: number; interval: number; diskChoice: string; chooseDisk: (key: string) => void;
}) {
  const { data, loading, error, reload } = useMetricHistory(api, path, range, `${refresh}:${revision}`);
  const disks = new Map((data?.samples ?? []).flatMap(({ sample }) =>
    diskMounts(sample).map(disk => [diskMountKey(disk), disk] as const)));
  const options = [...disks.entries()].sort(([, a], [, b]) =>
    Number(b.mount_point === "/") - Number(a.mount_point === "/") ||
    a.mount_point.localeCompare(b.mount_point) || a.device.localeCompare(b.device));
  const selected = disks.get(diskChoice) ?? [...disks.values()].sort((a, b) => b.total_bytes - a.total_bytes)[0];
  const disk = selected ? diskResource(selected) : resources[2];
  const gap = Math.max(range.step, interval) * 2_500;

  return (
    <section className="servers-detail-pane" aria-label="监控历史">
      <header className="servers-header servers-monitor-toolbar">
        <div><h3>监控历史</h3>
          {data && <p className="muted">{displayDate(new Date(data.from).toISOString())} – {displayDate(new Date(data.to).toISOString())} · 每 {range.step / 60} 分钟汇总</p>}
        </div>
        <div className="servers-actions">
          <select aria-label="时间范围" value={rangeIndex} onChange={event => setRange(Number(event.target.value))}>
            {ranges.map(({ label }, index) => <option key={label} value={index}>{label}</option>)}
          </select>
          <button type="button" className="button" disabled={loading} onClick={reload}><Icon name="refresh" size={15} />刷新</button>
        </div>
      </header>
      {error != null && <div className="servers-feedback"><ErrorNotice error={error} />
        <button type="button" className="button ghost" onClick={reload}>重试历史查询</button></div>}
      {loading && !data && <p className="muted" role="status">正在读取监控历史…</p>}
      {data && (data.samples.length ? <>
        <div className="servers-history-grid">
          {[...resources.slice(0, 2), loadResource].map(resource => <div className="panel servers-history-card" key={resource.key}>
            <MetricChart key={resource.key + data.to} data={data} resource={resource} gap={gap} showTimeAxis /></div>)}
          <section className="panel servers-history-card servers-disk-chart" aria-label="磁盘分区历史">
            <header className="servers-header"><h3>磁盘使用率</h3>
              {selected && <select aria-label="选择磁盘分区" value={diskMountKey(selected)} onChange={event => chooseDisk(event.target.value)}>
                {options.map(([key, item]) => <option key={key} value={key}>{item.mount_point} · {item.device} · {item.fs_type}</option>)}
              </select>}
            </header>
            <MetricChart key={(selected ? diskMountKey(selected) : "legacy-root") + data.to} data={data} resource={disk} gap={gap} showTimeAxis />
          </section>
        </div>
        <p className="servers-history-dates muted"><span>每 {range.step / 60} 分钟汇总，时间为区间起点</span><span>时间范围采用浏览器本地时间</span></p>
      </> : <div className="panel servers-panel"><Empty title="此时间范围内暂无样本" /></div>)}
    </section>
  );
}
