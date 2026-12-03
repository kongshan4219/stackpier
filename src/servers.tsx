import { useCallback, useEffect, useId, useRef, useState } from "react";
import type { FormEvent } from "react";
import { ApiError } from "./api";
import type { Api } from "./api";
import type { Metric, Server, Volume } from "./types";
import { Badge, Empty, ErrorNotice, formatDate, formatSize, Icon } from "./ui";
import "./servers.css";

interface ServersPageProps {
  api: Api;
  selectedId?: string;
  refresh: number;
  readOnly?: boolean;
}

type Query<T> = { data?: T; error?: unknown; loading: boolean };

function useQuery<T>(read: (signal: AbortSignal) => Promise<T>, refresh: number | string) {
  const [state, setState] = useState<Query<T>>({ loading: true });
  const [revision, setRevision] = useState(0);
  const active = useRef<AbortController | null>(null);

  useEffect(() => {
    const controller = new AbortController();
    active.current = controller;
    setState((previous) => ({ data: previous.data, loading: true }));
    read(controller.signal).then(
      (data) => {
        if (!controller.signal.aborted) setState({ data, loading: false });
      },
      (error: unknown) => {
        if (!controller.signal.aborted) {
          setState((previous) => ({ data: previous.data, error, loading: false }));
        }
      },
    );
    return () => controller.abort();
  }, [read, refresh, revision]);

  return {
    ...state,
    reload: () => setRevision((previous) => previous + 1),
    replace(data: T) {
      active.current?.abort();
      setState({ data, loading: false });
    },
  };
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

function hostAddress(server: Server) {
  const { host, port } = server;
  return `${host.includes(":") && !host.startsWith("[") ? `[${host}]` : host}:${port}`;
}

function displayDate(value?: string | null) {
  return value ? formatDate(value) : "—";
}

export function ServersPage({ api, selectedId, refresh, readOnly = false }: ServersPageProps) {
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
  const [search, setSearch] = useState("");
  const [status, setStatus] = useState("");
  const [creating, setCreating] = useState(false);
  const term = search.trim().toLowerCase();
  const matching = list.data?.filter((server) => (
    (!status || status === serverStatus(server)) &&
    (!term || [server.name, server.host, hostAddress(server), server.username].some((value) => value.toLowerCase().includes(term)))
  ));

  return (
    <section className="panel servers-panel" aria-label="服务器列表">
      <header className="panel-header servers-header">
        <div>
          <h2>服务器列表</h2>
          {list.data && <p className="muted">共 {list.data.length} 台服务器{readOnly && " · 本地只读演示"}</p>}
        </div>
        {!readOnly && <button type="button" className="button primary" onClick={() => setCreating(true)}><Icon name="plus" size={16} />新建服务器</button>}
      </header>
      <div className="servers-filters">
        <label className="field">
          <span>搜索服务器</span>
          <input type="search" placeholder="名称、主机或用户名" value={search} onChange={(event) => setSearch(event.target.value)} />
        </label>
        <label className="field">
          <span>服务器状态</span>
          <select value={status} onChange={(event) => setStatus(event.target.value)}>
            <option value="">全部状态</option>
            <option value="online">在线</option>
            <option value="offline">离线</option>
            <option value="unknown">待探测</option>
          </select>
        </label>
      </div>
      {list.error != null && (
        <div className="servers-feedback">
          <ErrorNotice error={list.error} />
          <button type="button" className="button ghost" onClick={list.reload}>重新读取列表</button>
        </div>
      )}
      {list.loading && !list.data && <p className="muted" role="status">正在读取服务器列表…</p>}
      {matching && (matching.length ? (
        <div className="table-scroll servers-list-wrap">
          <table className="data-table servers-list" role="table" aria-label="服务器">
            <thead role="rowgroup"><tr role="row">
              <th scope="col" role="columnheader">名称</th>
              <th scope="col" role="columnheader">状态</th>
              <th scope="col" role="columnheader">SSH 主机</th>
              <th scope="col" role="columnheader">最近连通</th>
            </tr></thead>
            <tbody role="rowgroup">
              {matching.map((server) => (
                <tr key={server.id} role="row">
                  <td role="cell">
                    <div className="servers-name">
                      <span className="servers-server-icon"><Icon name="server" size={17} /></span>
                      <a className="servers-link" href={`#${serverPath(server.id)}`}>{server.name}</a>
                    </div>
                  </td>
                  <td role="cell"><Badge value={serverStatus(server)} /></td>
                  <td role="cell" className="servers-host">
                    <span className="mono">{hostAddress(server)}</span>
                    <span className="muted">{server.username}</span>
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
  return server.status === "online" || server.status === "offline" ? server.status : "unknown";
}

function ServerDetail({ api, id, refresh, readOnly }: PageContext & { id: string }) {
  const path = serverPath(id);
  const read = useCallback(async (signal: AbortSignal) => {
    const { data } = await api<Server>(path, { signal });
    return withoutCredentials(data);
  }, [api, path]);
  const detail = useQuery(read, refresh);
  const server = detail.data;
  const [editing, setEditing] = useState<Server | null>(null);
  const [probing, setProbing] = useState(false);
  const [probeError, setProbeError] = useState<unknown>();
  const [feedback, setFeedback] = useState("");

  async function probe() {
    setProbing(true);
    setProbeError(undefined);
    setFeedback("");
    try {
      const { data } = await api<Server>(`${path}/probe`, { method: "POST" });
      detail.replace(withoutCredentials(data));
      setFeedback("探测完成，主机信息已更新。");
    } catch (error) {
      setProbeError(error);
      detail.reload();
    } finally {
      setProbing(false);
    }
  }

  return (
    <>
      <a className="servers-back servers-link" href="#/servers"><Icon name="arrow-left" size={16} />返回服务器列表</a>
      <section className="panel servers-panel" aria-label="服务器详情">
        <header className="panel-header servers-header">
          <div>
            <div className="servers-heading">
              <h2>{server?.name ?? "服务器详情"}</h2>
              {server && <Badge value={serverStatus(server)} />}
            </div>
            {server && <p className="muted"><span className="mono">{server.username}@{hostAddress(server)}</span>{readOnly && " · 本地只读演示"}</p>}
          </div>
          {server && !readOnly && (
            <div className="servers-actions">
              <button type="button" className="button ghost" disabled={probing} onClick={() => setEditing(server)}><Icon name="pencil" size={15} />编辑服务器</button>
              <button type="button" className="button primary" disabled={probing} onClick={probe}>
                <Icon name="activity" size={16} />{probing ? "正在探测…" : "同步探测"}
              </button>
            </div>
          )}
        </header>
        {detail.error != null && (
          <div className="servers-feedback">
            <ErrorNotice error={detail.error} />
            <button type="button" className="button ghost" onClick={detail.reload}>重新读取详情</button>
          </div>
        )}
        {detail.loading && !server && <p className="muted" role="status">正在读取服务器详情…</p>}
        {probeError != null && <ProbeError error={probeError} />}
        {(probing || feedback) && (
          <p className="servers-feedback muted" role="status">{probing ? "正在连接主机并读取系统信息…" : feedback}</p>
        )}
        {server && <ServerFacts server={server} />}
      </section>
      {server && (
        <>
          <ServerMonitoring api={api} path={path} server={server} refresh={refresh} />
          <ServerVolumes api={api} path={path} refresh={refresh} readOnly={readOnly} />
        </>
      )}
      {editing && !readOnly && (
        <ServerForm api={api} server={editing} onClose={() => setEditing(null)} onSaved={(saved) => {
          detail.replace(saved);
          setEditing(null);
          setProbeError(undefined);
          setFeedback("服务器配置已保存。");
        }} />
      )}
    </>
  );
}

function ServerFacts({ server }: { server: Server }) {
  const capable = [
    ["sudo", server.capabilities?.sudo],
    ["systemd", server.capabilities?.systemd],
    ["Docker Compose", server.capabilities?.docker_compose],
  ].filter(([, supported]) => supported).map(([label]) => label).join("、");
  const probed = Boolean(server.os_info || server.arch || server.cpu_cores || server.memory_total_bytes);
  return (
    <>
      {server.last_error && <p className="servers-last-error"><strong>最近连接错误</strong> {server.last_error}</p>}
      <dl className="servers-facts">
        <div><dt>操作系统</dt><dd>{server.os_info || "—"}</dd></div>
        <div><dt>CPU 架构与核数</dt><dd>{[server.arch, server.cpu_cores > 0 ? `${server.cpu_cores} 核` : ""].filter(Boolean).join(" · ") || "—"}</dd></div>
        <div><dt>总内存</dt><dd>{server.memory_total_bytes > 0 ? formatSize(server.memory_total_bytes) : "—"}</dd></div>
        <div><dt>最近连通</dt><dd>{displayDate(server.last_seen_at)}</dd></div>
        <div><dt>SSH 认证</dt><dd>{server.auth_type === "private_key" ? "私钥" : "密码"}{server.use_sudo && " · sudo 提权"}</dd></div>
        <div><dt>受管目录</dt><dd className="mono">{server.managed_root}</dd></div>
        <div><dt>已探测能力</dt><dd>{probed ? capable || "未检测到" : "待探测"}</dd></div>
        <div><dt>监控采集</dt><dd>{server.monitor_enabled ? `每 ${server.monitor_interval_sec} 秒采集` : "已停用"}</dd></div>
        <div className="servers-fingerprint"><dt>SSH 主机指纹（SHA-256）</dt><dd className="mono">{server.host_key_fingerprint || "首次连通后记录"}</dd></div>
      </dl>
    </>
  );
}

function ProbeError({ error }: { error: unknown }) {
  if (!(error instanceof ApiError)) return <ErrorNotice error={error} />;
  if (error.code === "SSH_HOSTKEY_MISMATCH") {
    const { expected_fingerprint: expected, observed_fingerprint: observed } = error.details ?? {};
    return (
      <div className="servers-last-error" role="alert">
        <strong>SSH 主机指纹不一致，请核对主机身份。</strong>
        <dl className="servers-facts">
          <div><dt>已保存指纹</dt><dd className="mono">{typeof expected === "string" ? expected : "—"}</dd></div>
          <div><dt>本次检测指纹</dt><dd className="mono">{typeof observed === "string" ? observed : "—"}</dd></div>
        </dl>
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
  const dialog = useRef<HTMLDialogElement>(null);
  const [auth, setAuth] = useState<Server["auth_type"]>(server?.auth_type ?? "password");
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState<unknown>();
  const isKey = auth === "private_key";
  const needsSecret = !server || auth !== server.auth_type;
  const secretHint = needsSecret ? undefined : "留空保留现有凭据";

  useEffect(() => {
    const element = dialog.current;
    element?.showModal();
    return () => element?.close();
  }, []);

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
      username: text("username").trim(),
      auth_type: auth,
      use_sudo: form.has("use_sudo"),
      managed_root: text("managed_root") || "/opt/stackpier",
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
    <dialog ref={dialog} className="servers-dialog" aria-labelledby={titleId} closedby={saving ? "none" : "closerequest"}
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
        </header>
        <fieldset disabled={saving} className="form-grid servers-form-grid">
          <label className="field">服务器名称<input name="name" defaultValue={server?.name} required autoFocus /></label>
          <label className="field">主机地址<input name="host" defaultValue={server?.host} placeholder="IP 地址或域名" required /></label>
          <label className="field">SSH 端口<input name="port" type="number" min="1" max="65535" step="1" defaultValue={server?.port ?? 22} required /></label>
          <label className="field">SSH 用户名<input name="username" defaultValue={server?.username} autoComplete="off" required /></label>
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
          <label className="field">受管目录<input name="managed_root" defaultValue={server?.managed_root ?? "/opt/stackpier"} required /></label>
          <label className="field">
            采集间隔（秒）
            <input name="monitor_interval_sec" type="number" min="5" step="1" defaultValue={server?.monitor_interval_sec} placeholder="沿用后端默认值" required={Boolean(server)} />
          </label>
          <label className="servers-checkbox"><input name="use_sudo" type="checkbox" defaultChecked={server?.use_sudo} />启用 sudo 提权</label>
          <label className="servers-checkbox"><input name="monitor_enabled" type="checkbox" defaultChecked={server?.monitor_enabled ?? true} />启用监控采集</label>
          {server && (
            <label className="field servers-form-wide">
              SSH 主机指纹（SHA-256，只读）
              <input className="mono" value={server.host_key_fingerprint || "首次连通后记录"} readOnly />
            </label>
          )}
        </fieldset>
        {error != null && <FormError error={error} />}
        <footer className="servers-actions servers-form-actions">
          <button type="button" className="button ghost" disabled={saving} onClick={dismiss}>取消</button>
          <button type="submit" className="button primary" disabled={saving}>{saving ? "正在保存…" : "保存服务器"}</button>
        </footer>
      </form>
    </dialog>
  );
}

const hour = 3_600_000;
const ranges = [
  { label: "最近 1 小时", duration: hour, step: 60 },
  { label: "最近 24 小时", duration: 24 * hour, step: 600 },
  { label: "最近 7 天", duration: 7 * 24 * hour, step: 3_600 },
];

type HistoryRange = typeof ranges[number];

function percentage(value: number) {
  return Number.isFinite(value) ? Math.min(Math.max(0, value), 100) : null;
}

function ratio(used: number, total: number) {
  return total > 0 ? percentage((used / total) * 100) : null;
}

const resources = [
  { key: "cpu", label: "CPU", icon: "cpu", read: (sample: Metric) => percentage(sample.cpu_percent) },
  { key: "memory", label: "内存", icon: "memory", read: (sample: Metric) => ratio(sample.mem_used_bytes, sample.mem_total_bytes) },
  { key: "disk", label: "根分区磁盘", icon: "hard-drive", read: (sample: Metric) => ratio(sample.disk_used_bytes, sample.disk_total_bytes) },
];

function percentLabel(value: number | null) {
  return value === null ? "—" : `${Number(value.toFixed(1))}%`;
}

function capacity(used: number, total: number) {
  return total > 0 ? `${formatSize(used)} / ${formatSize(total)}` : "暂无容量数据";
}

function ServerMonitoring({ api, path, server, refresh }: { api: Api; path: string; server: Server; refresh: number }) {
  const read = useCallback(async (signal: AbortSignal) => (
    await api<Metric | null>(`${path}/metrics/latest`, { signal })
  ).data, [api, path]);
  const latest = useQuery(read, refresh);
  const [range, setRange] = useState(0);
  const [historyRevision, setHistoryRevision] = useState(0);
  const sample = latest.data;
  const stale = sample && server.monitor_enabled &&
    (server.status === "offline" || Date.now() - Date.parse(sample.collected_at) > server.monitor_interval_sec * 3_000);

  return (
    <section className="panel servers-panel" aria-label="主机监控">
      <header className="panel-header servers-header">
        <div>
          <h2>主机监控</h2>
          {sample && <p className="muted">最近采集 {displayDate(sample.collected_at)}{stale && " · 样本已过期"}</p>}
        </div>
        <button type="button" className="button ghost" disabled={latest.loading} onClick={() => {
          latest.reload();
          setHistoryRevision((previous) => previous + 1);
        }}><Icon name="refresh" size={15} />刷新监控</button>
      </header>
      {latest.error != null && <ErrorNotice error={latest.error} />}
      {latest.loading && sample === undefined && <p className="muted" role="status">正在读取最近采样…</p>}
      {sample === null && <Empty title="暂无监控样本" description={server.monitor_enabled ? "首次采集完成后会显示资源占用。" : "此服务器已停用监控采集。"} />}
      {sample && (
        <div className="servers-metric-grid">
          {resources.map((resource) => {
            const value = resource.read(sample);
            return (
              <div className="servers-metric" data-resource={resource.key} key={resource.key}>
                <span><Icon name={resource.icon} size={16} />{resource.label}</span>
                <strong>{percentLabel(value)}</strong>
                <div className="metric-track" aria-hidden="true"><span style={{ width: `${value ?? 0}%` }} /></div>
                <small className="muted">{resource.key === "cpu" ? "使用率" : resource.key === "memory" ?
                  capacity(sample.mem_used_bytes, sample.mem_total_bytes) : capacity(sample.disk_used_bytes, sample.disk_total_bytes)}</small>
              </div>
            );
          })}
        </div>
      )}
      <div className="servers-history">
        <header className="servers-header">
          <h3>监控历史</h3>
          <label className="field servers-history-range">
            <span>时间范围</span>
            <select value={range} onChange={(event) => setRange(Number(event.target.value))}>
              {ranges.map(({ label }, index) => <option key={label} value={index}>{label}</option>)}
            </select>
          </label>
        </header>
        <MetricHistory key={range} api={api} path={path} range={ranges[range]} refresh={refresh} revision={historyRevision}
          interval={server.monitor_interval_sec} />
      </div>
    </section>
  );
}

function MetricHistory({ api, path, range, refresh, revision, interval }: {
  api: Api;
  path: string;
  range: HistoryRange;
  refresh: number;
  revision: number;
  interval: number;
}) {
  const read = useCallback(async (signal: AbortSignal) => {
    const to = Date.now();
    const from = to - range.duration;
    const params = new URLSearchParams({
      from: new Date(from).toISOString(),
      to: new Date(to).toISOString(),
      step: `${range.step}s`,
    });
    const { data } = await api<Metric[]>(`${path}/metrics?${params}`, { signal });
    const samples = data.map((sample) => ({ time: Date.parse(sample.collected_at), sample }))
      .filter(({ time }) => Number.isFinite(time)).sort((a, b) => a.time - b.time);
    return { from, to, samples };
  }, [api, path, range]);
  const history = useQuery(read, `${refresh}:${revision}`);
  const { data, loading, error, reload } = history;

  return (
    <>
      {error != null && (
        <div className="servers-feedback">
          <ErrorNotice error={error} />
          <button type="button" className="button ghost" onClick={reload}>重试历史查询</button>
        </div>
      )}
      {loading && !data && <p className="muted" role="status">正在读取监控历史…</p>}
      {data && (data.samples.length ? (
        <>
          <div className="servers-metric-grid">
            {resources.map((resource) => {
              const points = data.samples.map(({ time, sample }) => ({ time, value: resource.read(sample) }));
              return (
                <Trend key={resource.key} resource={resource} points={points} from={Math.min(data.from, data.samples[0].time)}
                  to={data.to} gap={Math.max(range.step, interval) * 2_500} />
              );
            })}
          </div>
          <p className="servers-history-dates muted"><span>{formatDate(new Date(data.from).toISOString())}</span><span>{formatDate(new Date(data.to).toISOString())}</span></p>
        </>
      ) : <Empty title="此时间范围内暂无样本" />)}
    </>
  );
}

type TrendPoint = { time: number; value: number | null };

function Trend({ resource, points, from, to, gap }: {
  resource: typeof resources[number];
  points: TrendPoint[];
  from: number;
  to: number;
  gap: number;
}) {
  const canvas = useRef<HTMLCanvasElement>(null);
  const values = points.flatMap(({ value }) => value === null ? [] : [value]);
  const summary = values.length ? `最低 ${percentLabel(Math.min(...values))}，最高 ${percentLabel(Math.max(...values))}` : "暂无有效数据";

  useEffect(() => {
    const element = canvas.current;
    const context = element?.getContext("2d");
    if (!element || !context) return;

    function draw() {
      if (!element || !context) return;
      const { clientWidth: width, clientHeight: height } = element;
      if (!width || !height) return;
      const density = window.devicePixelRatio || 1;
      element.width = Math.round(width * density);
      element.height = Math.round(height * density);
      context.setTransform(density, 0, 0, density, 0, 0);
      context.strokeStyle = getComputedStyle(element).color;
      context.fillStyle = context.strokeStyle;
      context.lineWidth = 1.6;
      const inset = 3;
      let previousTime: number | undefined;
      const dots: [number, number][] = [];
      context.beginPath();
      for (const { time, value } of points) {
        if (value === null) {
          previousTime = undefined;
          continue;
        }
        const x = inset + ((time - from) / (to - from)) * (width - 2 * inset);
        const y = inset + (1 - value / 100) * (height - 2 * inset);
        if (previousTime !== undefined && time - previousTime <= gap) {
          context.lineTo(x, y);
        } else {
          context.moveTo(x, y);
          dots.push([x, y]);
        }
        previousTime = time;
      }
      context.stroke();
      for (const [x, y] of dots) {
        context.beginPath();
        context.arc(x, y, 2, 0, 2 * Math.PI);
        context.fill();
      }
    }

    draw();
    const observer = new ResizeObserver(draw);
    observer.observe(element);
    return () => observer.disconnect();
  }, [points, from, to, gap]);

  return (
    <figure className="servers-trend" data-resource={resource.key}>
      <figcaption><strong>{resource.label}</strong><small className="muted">{summary}</small></figcaption>
      {values.length > 0 && (
        <div className="servers-plot">
          <div aria-hidden="true" className="servers-axis"><span>100%</span><span>50%</span><span>0%</span></div>
          <canvas ref={canvas} role="img" aria-label={`${resource.label}使用率趋势，${summary}`} />
        </div>
      )}
    </figure>
  );
}

const volumeStates: Record<string, string> = {
  in_use: "使用中", unused: "未使用", absent: "已不存在", unknown: "待核实",
};

function ServerVolumes({ api, path, refresh, readOnly }: PageContext & { path: string }) {
  const read = useCallback(async (signal: AbortSignal) => (
    await api<Volume[]>(`${path}/docker-volumes`, { signal })
  ).data, [api, path]);
  const volumes = useQuery(read, refresh);
  const [refreshing, setRefreshing] = useState(false);
  const [refreshError, setRefreshError] = useState<unknown>();
  const [message, setMessage] = useState("");

  async function refreshVolumes() {
    setRefreshing(true);
    setRefreshError(undefined);
    setMessage("");
    try {
      const { data } = await api<Volume[]>(`${path}/docker-volumes/refresh`, { method: "POST" });
      volumes.replace(data);
      setMessage("卷清单已刷新。");
    } catch (error) {
      setRefreshError(error);
      volumes.reload();
    } finally {
      setRefreshing(false);
    }
  }

  const reason = refreshError instanceof ApiError ? refreshError.details?.reason : undefined;
  const refreshHint = reason === "server_offline" ? "服务器离线，暂时无法盘点 Docker 卷。" :
    reason === "workload_busy" ? "有工作负载操作进行中，请稍后刷新。" : undefined;

  return (
    <section className="panel servers-panel" aria-label="Docker 卷">
      <header className="panel-header servers-header">
        <div>
          <h2>Docker 卷</h2>
          <p className="muted">已记录的当前和历史挂载</p>
        </div>
        {!readOnly && (
          <button type="button" className="button ghost" disabled={refreshing} onClick={refreshVolumes}>
            <Icon name="refresh" size={15} />{refreshing ? "正在盘点…" : "刷新卷清单"}
          </button>
        )}
      </header>
      {(refreshing || message) && <p className="muted" role="status">{refreshing ? "正在读取远端卷状态…" : message}</p>}
      {refreshHint ? <p className="servers-last-error" role="alert">{refreshHint}</p> : refreshError != null && <ErrorNotice error={refreshError} />}
      {volumes.error != null && (
        <div className="servers-feedback">
          <ErrorNotice error={volumes.error} />
          <button type="button" className="button ghost" onClick={volumes.reload}>重新读取卷清单</button>
        </div>
      )}
      {volumes.loading && !volumes.data && <p className="muted" role="status">正在读取卷清单…</p>}
      {volumes.data && (volumes.data.length ? (
        <div className="table-scroll servers-volume-wrap" tabIndex={0} role="region" aria-label="Docker 卷清单">
          <table className="data-table servers-volume-table">
            <thead><tr><th scope="col">卷名</th><th scope="col">状态</th><th scope="col">当前挂载</th><th scope="col">最近核实</th></tr></thead>
            <tbody>
              {volumes.data.map((volume) => {
                const mounts = volume.mounts?.filter((mount) => mount.current) ?? [];
                const users = [...new Set(mounts.map((mount) => mount.workload_name || mount.workload_slug).filter(Boolean))];
                return (
                  <tr key={volume.id}>
                    <td><strong className="mono">{volume.name}</strong><small className="muted">{volume.external ? "外部卷" : volume.managed ? "受管卷" : "已观察卷"}</small></td>
                    <td>{volumeStates[volume.state] ?? volumeStates.unknown}</td>
                    <td>{mounts.length ? `${mounts.length} 处${users.length ? ` · ${users.join("、")}` : ""}` : "—"}</td>
                    <td>{displayDate(volume.last_checked_at)}</td>
                  </tr>
                );
              })}
            </tbody>
          </table>
        </div>
      ) : <Empty title="暂无 Docker 卷记录" />)}
    </section>
  );
}
