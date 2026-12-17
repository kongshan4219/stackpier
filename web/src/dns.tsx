import { useEffect, useMemo, useState } from "react";
import { ApiError, jsonBody, type Api } from "./api";
import { credentialsPath, State, type Credential, type Props, type Zone } from "./certificate-common";
import { Identities } from "./certificate-identities";
import { Dialog } from "./projects";
import { ResourceTable, useResource } from "./resources";
import type { Server } from "./types";
import { Badge, Empty, ErrorNotice, formatDate, Icon, SearchField } from "./ui";
import "./dns.css";

export type CAAData = { flags: number; tag: string; value: string };
export type SRVData = { priority: number; weight: number; port: number; target: string };

export type DNSRecord = {
  id: string;
  zone_id: string;
  zone_name: string;
  type: string;
  name: string;
  content: string;
  ttl: number;
  proxied: boolean;
  proxiable: boolean;
  priority?: number | null;
  data?: CAAData | SRVData | null;
  comment: string;
  editable: boolean;
  protected: boolean;
  protected_reason?: string;
  created_on?: string | null;
  modified_on?: string | null;
};

type RecordsMeta = {
  total: number;
  zone?: Zone;
};

const EDITABLE_TYPES = ["A", "AAAA", "CNAME", "TXT", "MX", "NS", "CAA", "SRV"] as const;
const PROXIABLE_TYPES = new Set(["A", "AAAA", "CNAME"]);
const TTL_PRESETS = [
  { value: 1, label: "自动" },
  { value: 60, label: "1 分钟（60s）" },
  { value: 120, label: "2 分钟（120s）" },
  { value: 300, label: "5 分钟（300s）" },
  { value: 600, label: "10 分钟（600s）" },
  { value: 1800, label: "30 分钟（1800s）" },
  { value: 3600, label: "1 小时（3600s）" },
  { value: 86400, label: "1 天（86400s）" },
];

const IPV4_RE = /^((25[0-5]|2[0-4]\d|1\d\d|[1-9]?\d)\.){3}(25[0-5]|2[0-4]\d|1\d\d|[1-9]?\d)$/;

function stripBrackets(host: string): string {
  const trimmed = host.trim();
  return trimmed.startsWith("[") && trimmed.endsWith("]") ? trimmed.slice(1, -1) : trimmed;
}

export function isValidIPv4(host: string): boolean {
  return IPV4_RE.test(host.trim());
}

export function isValidIPv6(host: string): boolean {
  const raw = stripBrackets(host);
  if (!raw.includes(":") || !/^[0-9a-fA-F:.]+$/.test(raw)) return false;
  if (raw.includes(":::")) return false;
  const parts = raw.split("::");
  if (parts.length > 2) return false;
  const checkGroups = (segment: string) => {
    if (!segment) return [];
    return segment.split(":");
  };
  const left = checkGroups(parts[0]);
  const right = parts.length === 2 ? checkGroups(parts[1]) : [];
  const all = [...left, ...right];
  if (all.length === 0) return raw === "::";
  for (let i = 0; i < all.length; i++) {
    const g = all[i];
    if (i === all.length - 1 && g.includes(".")) {
      if (!isValidIPv4(g)) return false;
      continue;
    }
    if (!/^[0-9a-fA-F]{1,4}$/.test(g)) return false;
  }
  const hasIPv4Tail = all[all.length - 1]?.includes(".");
  const totalGroups = all.length + (hasIPv4Tail ? 1 : 0);
  return parts.length === 2 ? totalGroups < 8 : totalGroups === 8;
}

function dnsRoute(tab: "records" | "credentials", credId = "", zoneId = "") {
  if (tab === "credentials") return "#/dns/credentials";
  if (credId && zoneId) return `#/dns/records:${encodeURIComponent(credId)}:${encodeURIComponent(zoneId)}`;
  if (credId) return `#/dns/records:${encodeURIComponent(credId)}`;
  return "#/dns/records";
}

function relativeDisplayName(fullName: string, zoneName: string): string {
  const n = fullName.toLowerCase().replace(/\.$/, "");
  const z = zoneName.toLowerCase().replace(/\.$/, "");
  if (n === z) return "@";
  if (n.endsWith("." + z)) return n.slice(0, -(z.length + 1));
  return n;
}

function previewFQDN(input: string, zoneName: string): { fqdn: string; outside?: boolean } {
  const raw = input.trim();
  const z = zoneName.toLowerCase().replace(/\.$/, "");
  if (!raw || raw === "@") return { fqdn: z };
  const trailingDot = raw.endsWith(".");
  const clean = raw.toLowerCase().replace(/\.$/, "");
  if (!clean) return { fqdn: z };
  if (clean === z || clean.endsWith("." + z)) return { fqdn: clean };
  if (trailingDot) return { fqdn: clean, outside: true };
  return { fqdn: `${clean}.${z}` };
}

function formatTTL(ttl: number, proxied: boolean): string {
  if (proxied || ttl === 1) return "自动";
  if (ttl % 3600 === 0 && ttl >= 3600) return `${ttl / 3600} 小时`;
  if (ttl % 60 === 0 && ttl >= 60) return `${ttl / 60} 分钟`;
  return `${ttl} 秒`;
}

function formatRecordSummary(r: DNSRecord): string {
  if (r.type === "MX" && r.priority != null) return `[优先级 ${r.priority}] ${r.content}`;
  if (r.type === "CAA" && r.data && "tag" in r.data) return `${r.data.flags} ${r.data.tag} "${r.data.value}"`;
  if (r.type === "SRV" && r.data && "port" in r.data) {
    return `优先级 ${r.data.priority} · 权重 ${r.data.weight} · 端口 ${r.data.port} → ${r.data.target}`;
  }
  return r.content;
}

type EditorProps = {
  api: Api;
  credId: string;
  zone: Zone;
  record?: DNSRecord;
  servers: Server[];
  close: () => void;
  saved: () => void;
};

function RecordEditorDialog({ api, credId, zone, record, servers, close, saved }: EditorProps) {
  const isEdit = Boolean(record);
  const initialCAA = record?.type === "CAA" && record.data && "tag" in record.data ? record.data : undefined;
  const initialSRV = record?.type === "SRV" && record.data && "port" in record.data ? record.data : undefined;

  const [type, setType] = useState<string>(record?.type ?? "A");
  const [name, setName] = useState<string>(record ? relativeDisplayName(record.name, zone.name) : "");
  const [content, setContent] = useState<string>(record?.content ?? "");
  const [proxied, setProxied] = useState<boolean>(record?.proxied ?? false);
  const presetMatch = TTL_PRESETS.some(p => p.value === (record?.ttl ?? 1));
  const [ttlMode, setTtlMode] = useState<string>(presetMatch ? String(record?.ttl ?? 1) : "custom");
  const [customTTL, setCustomTTL] = useState<string>(presetMatch ? "300" : String(record?.ttl ?? 300));
  const [priority, setPriority] = useState<string>(record?.priority != null ? String(record.priority) : "10");
  const [caaFlags, setCaaFlags] = useState<string>(initialCAA ? String(initialCAA.flags) : "0");
  const [caaTag, setCaaTag] = useState<string>(initialCAA?.tag ?? "issue");
  const [caaValue, setCaaValue] = useState<string>(initialCAA?.value ?? "");
  const [srvPriority, setSrvPriority] = useState<string>(initialSRV ? String(initialSRV.priority) : "10");
  const [srvWeight, setSrvWeight] = useState<string>(initialSRV ? String(initialSRV.weight) : "5");
  const [srvPort, setSrvPort] = useState<string>(initialSRV ? String(initialSRV.port) : "443");
  const [srvTarget, setSrvTarget] = useState<string>(initialSRV?.target ?? "");
  const [comment, setComment] = useState<string>(record?.comment ?? "");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>();

  const canProxy = PROXIABLE_TYPES.has(type) && (!isEdit || Boolean(record?.proxiable));
  const fqdnPreview = previewFQDN(name || "@", zone.name);

  const matchingServers = useMemo(() => {
    if (type === "A") {
      return servers.filter(s => isValidIPv4(s.host)).map(s => ({ id: s.id, name: s.name, ip: s.host.trim() }));
    }
    if (type === "AAAA") {
      return servers.filter(s => isValidIPv6(s.host)).map(s => ({ id: s.id, name: s.name, ip: stripBrackets(s.host) }));
    }
    return [];
  }, [servers, type]);

  async function submit() {
    if (busy) return;
    setBusy(true);
    setError(undefined);
    try {
      const effectiveProxied = canProxy ? proxied : false;
      const ttlValue = effectiveProxied ? 1 : ttlMode === "custom" ? Number(customTTL) : Number(ttlMode);
      if (!Number.isInteger(ttlValue) || (ttlValue !== 1 && (ttlValue < 60 || ttlValue > 86400))) {
        throw new Error("TTL 必须为自动（1）或 60–86400 之间的整数秒。");
      }

      const payload: Record<string, unknown> = {
        name: name.trim() || "@",
        ttl: ttlValue,
        comment: comment.trim(),
      };
      if (!isEdit) payload.type = type;
      if (canProxy) payload.proxied = effectiveProxied;

      if (type === "CAA") {
        const flags = Number(caaFlags);
        if (!Number.isInteger(flags) || flags < 0 || flags > 255) {
          throw new Error("CAA Flags 必须为 0–255 的整数。");
        }
        payload.data = { flags, tag: caaTag.trim(), value: caaValue.trim() };
      } else if (type === "SRV") {
        const p = Number(srvPriority);
        const w = Number(srvWeight);
        const port = Number(srvPort);
        if (![p, w, port].every(v => Number.isInteger(v) && v >= 0 && v <= 65535)) {
          throw new Error("SRV 的优先级、权重和端口必须为 0–65535 的整数。");
        }
        payload.data = { priority: p, weight: w, port, target: srvTarget.trim() };
      } else {
        payload.content = type === "TXT" ? content : content.trim();
        if (type === "MX") {
          const p = Number(priority);
          if (!Number.isInteger(p) || p < 0 || p > 65535) {
            throw new Error("MX 优先级必须为 0–65535 的整数。");
          }
          payload.priority = p;
        }
      }

      const basePath = `${credentialsPath}/${encodeURIComponent(credId)}/zones/${encodeURIComponent(zone.id)}/records`;
      if (isEdit && record) {
        if (record.modified_on) payload.expected_modified_on = record.modified_on;
        await api<DNSRecord>(`${basePath}/${encodeURIComponent(record.id)}`, {
          method: "PATCH",
          ...jsonBody(payload),
        });
      } else {
        await api<DNSRecord>(basePath, {
          method: "POST",
          ...jsonBody(payload),
        });
      }
      saved();
      close();
    } catch (e) {
      setError(e);
    } finally {
      setBusy(false);
    }
  }

  return (
    <Dialog title={isEdit ? `编辑 ${record?.type} 记录` : "新增 DNS 记录"} close={close} busy={busy}>
      <form
        id="dns-record-form"
        className="dialog-body backup-stack"
        onSubmit={e => { e.preventDefault(); void submit(); }}
      >
        <fieldset disabled={busy} className="backup-stack">
          <div className="dns-form-row">
            <label className="field">
              记录类型
              {isEdit ? (
                <input value={type} disabled />
              ) : (
                <select value={type} onChange={e => {
                  const next = e.target.value;
                  setType(next);
                  if (!PROXIABLE_TYPES.has(next)) setProxied(false);
                }}>
                  {EDITABLE_TYPES.map(t => <option key={t} value={t}>{t}</option>)}
                </select>
              )}
            </label>
            <label className="field">
              名称（输入 @ 表示根域）
              <input
                required
                placeholder="@ 或子域名，如 www"
                value={name}
                onChange={e => setName(e.target.value)}
              />
            </label>
          </div>
          <p className="dns-preview-note">
            完整记录名：<code>{fqdnPreview.fqdn}</code>
            {fqdnPreview.outside && <span className="resources-error-text">（不属于当前 Zone {zone.name}）</span>}
          </p>

          {(type === "A" || type === "AAAA") && (
            <>
              <label className="field">
                {type === "A" ? "IPv4 地址" : "IPv6 地址"}
                <input
                  required
                  placeholder={type === "A" ? "例如 203.0.113.10" : "例如 2001:db8::1"}
                  value={content}
                  onChange={e => setContent(e.target.value)}
                />
              </label>
              <div className="dns-server-picker">
                <label className="field" style={{ flex: 1 }}>
                  从已登记服务器快捷填入 IP（可选）
                  <select
                    aria-label="从已登记服务器快捷填入 IP"
                    value=""
                    disabled={matchingServers.length === 0}
                    onChange={e => { if (e.target.value) setContent(e.target.value); }}
                  >
                    <option value="">
                      {matchingServers.length > 0
                        ? `选择服务器地址（共 ${matchingServers.length} 台匹配 ${type === "A" ? "IPv4" : "IPv6"}）`
                        : `暂无含合法 ${type === "A" ? "IPv4" : "IPv6"} 地址的已登记服务器`}
                    </option>
                    {matchingServers.map(s => (
                      <option key={s.id} value={s.ip}>{s.name} ({s.ip})</option>
                    ))}
                  </select>
                </label>
              </div>
            </>
          )}

          {(type === "CNAME" || type === "NS") && (
            <label className="field">
              {type === "CNAME" ? "目标主机名" : "域名服务器主机名"}
              <input
                required
                placeholder={type === "CNAME" ? "例如 target.example.com" : "例如 ns1.example.net"}
                value={content}
                onChange={e => setContent(e.target.value)}
              />
            </label>
          )}

          {type === "TXT" && (
            <label className="field">
              TXT 内容
              <textarea
                required
                rows={3}
                placeholder="例如 v=spf1 include:_spf.example.com ~all"
                value={content}
                onChange={e => setContent(e.target.value)}
              />
            </label>
          )}

          {type === "MX" && (
            <div className="dns-form-row">
              <label className="field">
                邮件服务器主机名
                <input
                  required
                  placeholder="例如 mail.example.com"
                  value={content}
                  onChange={e => setContent(e.target.value)}
                />
              </label>
              <label className="field">
                优先级（0–65535）
                <input
                  type="number"
                  min={0}
                  max={65535}
                  required
                  value={priority}
                  onChange={e => setPriority(e.target.value)}
                />
              </label>
            </div>
          )}

          {type === "CAA" && (
            <div className="dns-form-row-3">
              <label className="field">
                Flags（0–255）
                <input
                  type="number"
                  min={0}
                  max={255}
                  required
                  value={caaFlags}
                  onChange={e => setCaaFlags(e.target.value)}
                />
              </label>
              <label className="field">
                Tag
                <input
                  required
                  list="dns-caa-tags"
                  placeholder="issue / issuewild / iodef"
                  value={caaTag}
                  onChange={e => setCaaTag(e.target.value)}
                />
                <datalist id="dns-caa-tags">
                  <option value="issue" />
                  <option value="issuewild" />
                  <option value="iodef" />
                </datalist>
              </label>
              <label className="field">
                Value
                <input
                  placeholder="例如 letsencrypt.org"
                  value={caaValue}
                  onChange={e => setCaaValue(e.target.value)}
                />
              </label>
            </div>
          )}

          {type === "SRV" && (
            <>
              <div className="dns-form-row-3">
                <label className="field">
                  优先级
                  <input type="number" min={0} max={65535} required value={srvPriority} onChange={e => setSrvPriority(e.target.value)} />
                </label>
                <label className="field">
                  权重
                  <input type="number" min={0} max={65535} required value={srvWeight} onChange={e => setSrvWeight(e.target.value)} />
                </label>
                <label className="field">
                  端口
                  <input type="number" min={0} max={65535} required value={srvPort} onChange={e => setSrvPort(e.target.value)} />
                </label>
              </div>
              <label className="field">
                目标主机名（Target）
                <input required placeholder="例如 sip.example.com" value={srvTarget} onChange={e => setSrvTarget(e.target.value)} />
              </label>
            </>
          )}

          {PROXIABLE_TYPES.has(type) && (
            <label className="dns-inline-switch">
              <input
                type="checkbox"
                checked={canProxy && proxied}
                disabled={!canProxy}
                onChange={e => setProxied(e.target.checked)}
              />
              <span>启用 Cloudflare 代理（小黄云）</span>
              {!canProxy && <small className="muted">（Cloudflare 标记该记录不可代理）</small>}
            </label>
          )}

          <div className="dns-form-row">
            <label className="field">
              TTL
              <select
                value={canProxy && proxied ? "1" : ttlMode}
                disabled={canProxy && proxied}
                onChange={e => setTtlMode(e.target.value)}
              >
                {TTL_PRESETS.map(opt => (
                  <option key={opt.value} value={String(opt.value)}>{opt.label}</option>
                ))}
                <option value="custom">自定义秒数</option>
              </select>
            </label>
            {!(canProxy && proxied) && ttlMode === "custom" ? (
              <label className="field">
                自定义 TTL（60–86400 秒）
                <input
                  type="number"
                  min={60}
                  max={86400}
                  required
                  value={customTTL}
                  onChange={e => setCustomTTL(e.target.value)}
                />
              </label>
            ) : (
              <label className="field">
                备注（可选）
                <input
                  maxLength={500}
                  placeholder="说明用途，不影响 DNS 解析"
                  value={comment}
                  onChange={e => setComment(e.target.value)}
                />
              </label>
            )}
          </div>

          {!(canProxy && proxied) && ttlMode === "custom" && (
            <label className="field">
              备注（可选）
              <input
                maxLength={500}
                placeholder="说明用途，不影响 DNS 解析"
                value={comment}
                onChange={e => setComment(e.target.value)}
              />
            </label>
          )}
        </fieldset>
        <ErrorNotice error={error} />
      </form>
      <footer className="dialog-actions">
        <button type="button" className="button" disabled={busy} onClick={close}>取消</button>
        <button type="submit" className="button primary" form="dns-record-form" disabled={busy || fqdnPreview.outside}>
          {busy ? "正在保存…" : isEdit ? "保存修改" : "创建记录"}
        </button>
      </footer>
    </Dialog>
  );
}

function DeleteRecordDialog({ api, credId, zone, record, close, deleted }: {
  api: Api; credId: string; zone: Zone; record: DNSRecord; close: () => void; deleted: () => void;
}) {
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>();
  const highRisk = record.name === zone.name || record.type === "NS" || record.type === "MX";

  async function confirmDelete() {
    if (busy) return;
    setBusy(true);
    setError(undefined);
    try {
      const params = new URLSearchParams();
      if (record.modified_on) params.set("expected_modified_on", record.modified_on);
      const query = params.toString() ? `?${params.toString()}` : "";
      await api(`${credentialsPath}/${encodeURIComponent(credId)}/zones/${encodeURIComponent(zone.id)}/records/${encodeURIComponent(record.id)}${query}`, {
        method: "DELETE",
      });
      deleted();
      close();
    } catch (e) {
      setError(e);
    } finally {
      setBusy(false);
    }
  }

  return (
    <Dialog title="删除 DNS 记录" close={close} busy={busy}>
      <div className="dialog-body backup-stack">
        <p>确认从 Cloudflare 立即删除以下解析记录？此操作不可撤销。</p>
        {highRisk && (
          <p className="project-warning" role="alert">
            高风险记录：删除根域（@）、NS 或 MX 记录可能直接导致主站或邮件收发中断，请仔细核对。
          </p>
        )}
        <dl className="backup-scope">
          <div><dt>记录类型</dt><dd><code>{record.type}</code></dd></div>
          <div><dt>记录名称</dt><dd><code>{record.name}</code></dd></div>
          <div><dt>记录内容</dt><dd><code>{formatRecordSummary(record)}</code></dd></div>
          <div><dt>代理状态</dt><dd>{record.proxied ? "已开启 Cloudflare 代理" : "仅 DNS"}</dd></div>
          <div><dt>TTL</dt><dd>{formatTTL(record.ttl, record.proxied)}</dd></div>
          {record.comment && <div><dt>备注</dt><dd>{record.comment}</dd></div>}
        </dl>
        <ErrorNotice error={error} />
      </div>
      <footer className="dialog-actions">
        <button type="button" className="button" disabled={busy} onClick={close}>取消</button>
        <button type="button" className="button danger" disabled={busy} onClick={() => void confirmDelete()}>
          {busy ? "正在删除…" : "确认删除记录"}
        </button>
      </footer>
    </Dialog>
  );
}

function ZoneRecordsView({ api, refresh, readOnly, credId, zone, zones, onSwitchZone, onBack }: {
  api: Api;
  refresh: number;
  readOnly?: boolean;
  credId: string;
  zone: Zone;
  zones: Zone[];
  onSwitchZone: (zoneId: string) => void;
  onBack: () => void;
}) {
  const [search, setSearch] = useState("");
  const [typeFilter, setTypeFilter] = useState("");
  const [editor, setEditor] = useState<{ mode: "create" } | { mode: "edit"; record: DNSRecord }>();
  const [deleting, setDeleting] = useState<DNSRecord>();
  const [toggling, setToggling] = useState<Record<string, boolean>>({});
  const [inlineError, setInlineError] = useState<unknown>();

  const recordsPath = `${credentialsPath}/${encodeURIComponent(credId)}/zones/${encodeURIComponent(zone.id)}/records`;
  const recordsQuery = useResource<DNSRecord[]>(api, recordsPath, refresh);
  const serversQuery = useResource<Server[]>(api, "/servers", refresh);

  const records = recordsQuery.result?.data ?? [];
  const meta = recordsQuery.result?.meta as RecordsMeta | undefined;
  const activeZone = meta?.zone ?? zone;
  const servers = serversQuery.result?.data ?? [];

  const availableTypes = useMemo(() => {
    const set = new Set<string>(EDITABLE_TYPES);
    for (const r of records) set.add(r.type);
    return Array.from(set);
  }, [records]);

  const filtered = useMemo(() => {
    const q = search.trim().toLowerCase();
    return records.filter(r => {
      if (typeFilter && r.type !== typeFilter) return false;
      if (q) {
        return r.name.toLowerCase().includes(q)
          || r.content.toLowerCase().includes(q)
          || r.comment.toLowerCase().includes(q)
          || formatRecordSummary(r).toLowerCase().includes(q);
      }
      return true;
    });
  }, [records, search, typeFilter]);

  async function toggleProxied(record: DNSRecord) {
    if (readOnly || toggling[record.id] || !record.editable || !record.proxiable) return;
    setInlineError(undefined);
    setToggling(prev => ({ ...prev, [record.id]: true }));
    try {
      const body: Record<string, unknown> = { proxied: !record.proxied };
      if (record.modified_on) body.expected_modified_on = record.modified_on;
      await api<DNSRecord>(`${recordsPath}/${encodeURIComponent(record.id)}`, {
        method: "PATCH",
        ...jsonBody(body),
      });
      recordsQuery.reload();
    } catch (e) {
      setInlineError(e);
      if (e instanceof ApiError && e.details?.reason === "record_changed") {
        recordsQuery.reload();
      }
    } finally {
      setToggling(prev => {
        const next = { ...prev };
        delete next[record.id];
        return next;
      });
    }
  }

  return (
    <section className="backup-stack">
      <div className="dns-zone-header">
        <div className="dns-controls">
          <button type="button" className="button ghost" onClick={onBack}>
            <Icon name="arrow-left" size={16} />返回域名列表
          </button>
          {zones.length > 1 && (
            <select
              aria-label="切换域名"
              value={zone.id}
              onChange={e => onSwitchZone(e.target.value)}
            >
              {zones.map(z => <option key={z.id} value={z.id}>{z.name}</option>)}
            </select>
          )}
        </div>
        <div className="resources-actions">
          <button type="button" className="button" disabled={recordsQuery.pending} onClick={recordsQuery.reload}>
            <Icon name="refresh" size={15} />刷新
          </button>
          <button
            type="button"
            className="button primary"
            disabled={readOnly}
            onClick={() => setEditor({ mode: "create" })}
          >
            <Icon name="plus" size={15} />新增记录
          </button>
        </div>
      </div>

      <section className="panel resources-panel">
        <header className="dns-zone-header">
          <div>
            <h2>{activeZone.name}</h2>
            <div className="dns-zone-meta">
              <span>Zone ID：<code>{activeZone.id}</code></span>
              <span>共 {records.length} 条记录</span>
            </div>
          </div>
          <State value={activeZone.status} />
        </header>
        {!!activeZone.name_servers?.length && (
          <div className="dns-zone-ns">
            <span>权威 NS：</span>
            {activeZone.name_servers.map(ns => <code key={ns}>{ns}</code>)}
          </div>
        )}
      </section>

      <div className="list-filters">
        <SearchField label="搜索 DNS 记录" placeholder="名称、内容或备注" value={search} onChange={setSearch} />
        <select aria-label="按记录类型筛选" value={typeFilter} onChange={e => setTypeFilter(e.target.value)}>
          <option value="">全部类型</option>
          {availableTypes.map(t => <option key={t} value={t}>{t}</option>)}
        </select>
      </div>

      <ErrorNotice error={recordsQuery.error?.cause ?? inlineError} />
      {recordsQuery.pending && !recordsQuery.result && <p className="muted" role="status">正在从 Cloudflare 读取 DNS 记录…</p>}

      {recordsQuery.result && filtered.length > 0 && (
        <ResourceTable label="DNS 记录列表" columns={["类型", "名称", "内容", "代理状态", "TTL", "备注 / 更新时间", "操作"]}>
          {filtered.map(r => {
            const rel = relativeDisplayName(r.name, activeZone.name);
            const canToggleProxy = !readOnly && r.editable && r.proxiable && PROXIABLE_TYPES.has(r.type);
            const busyRow = Boolean(toggling[r.id]);
            return (
              <tr key={r.id}>
                <td><span className="dns-type-chip">{r.type}</span></td>
                <td>
                  <div className="dns-record-name">
                    <strong>{rel}</strong>
                    <small className="muted mono">{r.name}</small>
                    {r.protected && <Badge value="needs_review" label="证书验证中" />}
                    {!r.editable && !r.protected && <Badge value="stopped" label="只读" />}
                  </div>
                </td>
                <td className="dns-record-content"><code className="mono">{formatRecordSummary(r)}</code></td>
                <td>
                  {PROXIABLE_TYPES.has(r.type) && r.proxiable ? (
                    <button
                      type="button"
                      role="switch"
                      aria-checked={r.proxied}
                      aria-label={`切换 ${r.name} 的 Cloudflare 代理状态`}
                      className="dns-proxy-switch"
                      disabled={!canToggleProxy || busyRow}
                      title={r.protected ? "证书验证中的记录禁止修改" : r.proxied ? "点击切换为仅 DNS" : "点击开启 Cloudflare 代理"}
                      onClick={() => void toggleProxied(r)}
                    >
                      <Icon name="cloud" size={14} />
                      <span>{busyRow ? "切换中…" : r.proxied ? "已代理" : "仅 DNS"}</span>
                    </button>
                  ) : (
                    <span className="dns-proxy-static">
                      <Icon name="cloud" size={14} />仅 DNS
                    </span>
                  )}
                </td>
                <td className="resources-nowrap">{formatTTL(r.ttl, r.proxied)}</td>
                <td>
                  <div>{r.comment || "—"}</div>
                  <small className="muted">{formatDate(r.modified_on)}</small>
                </td>
                <td>
                  <div className="resources-actions">
                    <button
                      type="button"
                      className="button"
                      disabled={readOnly || !r.editable || busyRow}
                      title={r.protected ? "证书 DNS 验证中，禁止编辑" : !r.editable ? "该类型仅支持只读展示" : undefined}
                      onClick={() => setEditor({ mode: "edit", record: r })}
                    >
                      编辑
                    </button>
                    <button
                      type="button"
                      className="button danger"
                      disabled={readOnly || !r.editable || busyRow}
                      title={r.protected ? "证书 DNS 验证中，禁止删除" : !r.editable ? "该类型仅支持只读展示" : undefined}
                      onClick={() => setDeleting(r)}
                    >
                      删除
                    </button>
                  </div>
                </td>
              </tr>
            );
          })}
        </ResourceTable>
      )}

      {recordsQuery.result && filtered.length === 0 && (
        search || typeFilter ? (
          <Empty title="没有匹配的 DNS 记录">
            <button type="button" className="button" onClick={() => { setSearch(""); setTypeFilter(""); }}>清除筛选</button>
          </Empty>
        ) : (
          <Empty title="该域名下暂无 DNS 记录" description="点击「新增记录」直接在 Cloudflare 创建解析。">
            <button type="button" className="button primary" disabled={readOnly} onClick={() => setEditor({ mode: "create" })}>
              新增记录
            </button>
          </Empty>
        )
      )}

      {editor && (
        <RecordEditorDialog
          api={api}
          credId={credId}
          zone={activeZone}
          record={editor.mode === "edit" ? editor.record : undefined}
          servers={servers}
          close={() => setEditor(undefined)}
          saved={recordsQuery.reload}
        />
      )}
      {deleting && (
        <DeleteRecordDialog
          api={api}
          credId={credId}
          zone={activeZone}
          record={deleting}
          close={() => setDeleting(undefined)}
          deleted={recordsQuery.reload}
        />
      )}
    </section>
  );
}

function ZonesContent({ api, refresh, readOnly, activeCredId, selectedZoneId, onSelectZone }: {
  api: Api;
  refresh: number;
  readOnly?: boolean;
  activeCredId: string;
  selectedZoneId: string;
  onSelectZone: (zoneId: string) => void;
}) {
  const zonesPath = `${credentialsPath}/${encodeURIComponent(activeCredId)}/zones`;
  const zonesQuery = useResource<Zone[]>(api, zonesPath, refresh);
  const zones = zonesQuery.result?.data ?? [];
  const activeZone = useMemo(
    () => zones.find(z => z.id === selectedZoneId),
    [zones, selectedZoneId],
  );

  if (activeZone) {
    return (
      <ZoneRecordsView
        key={`${activeCredId}:${activeZone.id}`}
        api={api}
        refresh={refresh}
        readOnly={readOnly}
        credId={activeCredId}
        zone={activeZone}
        zones={zones}
        onSwitchZone={onSelectZone}
        onBack={() => onSelectZone("")}
      />
    );
  }

  return (
    <>
      <div className="resources-actions" style={{ justifyContent: "flex-end" }}>
        <button type="button" className="button" disabled={zonesQuery.pending} onClick={zonesQuery.reload}>
          <Icon name="refresh" size={15} />刷新域名
        </button>
      </div>
      <ErrorNotice error={zonesQuery.error?.cause} />
      {zonesQuery.pending && !zonesQuery.result && <p className="muted" role="status">正在从 Cloudflare 读取可见域名…</p>}
      {selectedZoneId && zonesQuery.result && !activeZone && (
        <p className="project-warning" role="alert">未在当前凭据下找到指定的 Zone，请重新选择域名。</p>
      )}
      {zonesQuery.result && zones.length === 0 && (
        <Empty title="该凭据下没有可见域名" description="请核对 Cloudflare API Token 的 Zone 读取和 DNS 编辑权限。" />
      )}
      {zones.length > 0 && (
        <div className="dns-zone-grid" role="list" aria-label="托管域名列表">
          {zones.map(z => (
            <button
              key={z.id}
              type="button"
              role="listitem"
              className="dns-zone-card"
              onClick={() => onSelectZone(z.id)}
            >
              <div className="dns-zone-card-head">
                <span className="dns-zone-card-name">
                  <Icon name="globe" size={16} />
                  {z.name}
                </span>
                <State value={z.status} />
              </div>
              <div className="dns-zone-meta">
                <span>Zone ID：<code>{z.id}</code></span>
              </div>
              {!!z.name_servers?.length && (
                <div className="dns-zone-meta">
                  <span>NS：{z.name_servers.join("、")}</span>
                </div>
              )}
            </button>
          ))}
        </div>
      )}
    </>
  );
}

function ZonesBrowser({ api, refresh, readOnly, initialCredId, initialZoneId }: Props & {
  initialCredId?: string;
  initialZoneId?: string;
}) {
  const credsQuery = useResource<Credential[]>(api, credentialsPath, refresh);
  const allCreds = credsQuery.result?.data ?? [];
  const enabledCreds = useMemo(() => allCreds.filter(c => c.enabled), [allCreds]);

  const [selectedCredId, setSelectedCredId] = useState(initialCredId ?? "");
  const [selectedZoneId, setSelectedZoneId] = useState(initialZoneId ?? "");

  useEffect(() => {
    setSelectedCredId(initialCredId ?? "");
    setSelectedZoneId(initialZoneId ?? "");
  }, [initialCredId, initialZoneId]);

  const activeCredId = useMemo(() => {
    if (selectedCredId && enabledCreds.some(c => c.id === selectedCredId)) return selectedCredId;
    if (enabledCreds.length === 1) return enabledCreds[0].id;
    return "";
  }, [selectedCredId, enabledCreds]);

  function selectCredential(nextCredId: string) {
    setSelectedCredId(nextCredId);
    setSelectedZoneId("");
    location.hash = dnsRoute("records", nextCredId);
  }

  function selectZone(zoneId: string) {
    setSelectedZoneId(zoneId);
    location.hash = dnsRoute("records", activeCredId, zoneId);
  }

  if (credsQuery.pending && !credsQuery.result) {
    return <p className="muted" role="status">正在读取 Cloudflare 凭据…</p>;
  }
  if (credsQuery.error) {
    return <ErrorNotice error={credsQuery.error.cause} />;
  }
  if (enabledCreds.length === 0) {
    return (
      <Empty
        title="暂无可用的 Cloudflare 凭据"
        description="DNS 管理与证书管理共用同一套 Cloudflare API Token。请先在「Cloudflare 凭据」页签添加或启用凭据。"
      >
        <a className="button primary" href={dnsRoute("credentials")}>前往管理 Cloudflare 凭据</a>
      </Empty>
    );
  }

  return (
    <div className="backup-stack">
      <header className="resources-toolbar">
        <div>
          <h2>域名解析</h2>
          <p className="muted">直连 Cloudflare 实时管理 DNS 记录，与证书管理共用 API Token。</p>
        </div>
        <div className="dns-controls">
          <label className="dns-controls">
            <span className="muted">Cloudflare 凭据</span>
            <select
              aria-label="选择 Cloudflare 凭据"
              value={activeCredId}
              onChange={e => selectCredential(e.target.value)}
            >
              {enabledCreds.length > 1 && <option value="">请选择凭据</option>}
              {enabledCreds.map(c => (
                <option key={c.id} value={c.id}>{c.name}{c.note ? `（${c.note}）` : ""}</option>
              ))}
            </select>
          </label>
        </div>
      </header>

      {!activeCredId ? (
        <Empty title="请选择 Cloudflare 凭据" description="当前有多个已启用凭据，请先选择一个凭据加载其托管域名。" />
      ) : (
        <ZonesContent
          key={activeCredId}
          api={api}
          refresh={refresh}
          readOnly={readOnly}
          activeCredId={activeCredId}
          selectedZoneId={selectedZoneId}
          onSelectZone={selectZone}
        />
      )}
    </div>
  );
}

const dnsTabs = { records: "域名解析", credentials: "Cloudflare 凭据" } as const;

export function DNSPage(props: Props) {
  const parts = props.selectedId?.split(":") ?? [];
  const tab: "records" | "credentials" = parts[0] === "credentials" ? "credentials" : "records";
  const initialCredId = tab === "records" ? parts[1] : undefined;
  const initialZoneId = tab === "records" ? parts[2] : undefined;

  return (
    <div className="resources-page backup-page dns-page">
      <nav className="backup-tabs" aria-label="DNS 管理页面">
        {(Object.entries(dnsTabs) as [keyof typeof dnsTabs, string][]).map(([key, label]) => (
          <a key={key} href={dnsRoute(key)} aria-current={tab === key ? "page" : undefined}>{label}</a>
        ))}
      </nav>
      {tab === "credentials" ? (
        <Identities {...props} selectedId={undefined} account={false} />
      ) : (
        <ZonesBrowser {...props} initialCredId={initialCredId} initialZoneId={initialZoneId} />
      )}
    </div>
  );
}
