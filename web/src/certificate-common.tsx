import { useState } from "react";
import { ApiError, jsonBody, type Api } from "./api";
import { requestKey } from "./backup-common";
import { Badge, ErrorNotice, formatDate } from "./ui";

export type Props = { api: Api; selectedId?: string; refresh: number; readOnly?: boolean };
export type Reference = { id: string; name: string };
type Identity = Reference & { revision: number; reference_count: number; references: Reference[] };
export type Credential = Identity & { enabled: boolean; note: string; verified_at: string | null; valid: boolean; visible: boolean; writable: boolean };
export type Account = Identity & { status: string; email: string; environment: string; terms_url: string; terms_accepted_at: string };
export type Zone = { id: string; name: string; status: string; name_servers?: string[] };
export type Binding = { zone_id: string; zone_name: string; credential_id: string; domains: string[] };
export type Version = {
  id: string; number: number; source: string; domains: string[]; issuer: string; serial: string; fingerprint_sha256: string;
  key_algorithm: string; not_before: string; not_after: string; created_at: string; can_restore: boolean; protected_reasons: string[];
};
export type Run = {
  id: string; revision: number; action: string; trigger: string; status: string; stage: string;
  certificate_id: string | null; account_id: string | null; parent_run_id: string | null;
  before_version_id: string | null; after_version_id: string | null; started_at: string | null; ended_at: string | null;
  reason: string; retryable_stages: string[]; stages: { domain?: string; stage: string; status: string }[];
  cleanup_state: string; notification_state: string; next_retry_at: string | null;
};
export type Definition = {
  id: string; name: string; directory_name: string; revision: number; source: string; primary_domain: string;
  additional_domains: string[]; key_algorithm: string; account_id: string | null; default_credential_id: string | null;
  dns_bindings: Binding[]; auto_renew: boolean; renew_before_days: number; directory_state: string;
  paths: Record<"directory" | "cert" | "chain" | "fullchain" | "private_key", string>; current_version: Version | null;
};
export type Certificate = Definition & {
  validity: string; not_after: string | null; renewal_state: string; cleanup_state: string; reason: string;
  needs_attention: boolean; last_run_id: string | null; last_run: Run | null; current_version_id: string | null;
  next_check_at: string | null; renew_at: string | null;
};
export type Preview = {
  scope: Definition & { environment?: string; candidate?: Version; versions?: Version[]; pending_materials: boolean; sync_target_ids?: string[] };
  warnings: string[]; blockers: string[]; expires_at: string; confirm_token?: string;
};
export type Settings = {
  check_time: string; revision: number; webhook_ids: string[]; available_webhook_ids: string[];
  publish_supported: boolean; reason: string;
};
export type Receipt = { status?: number; resource_id?: string; id?: string; run_id?: string };
export const route = (tab: string, id = "") => "#/certificates/" + tab + (id ? ":" + encodeURIComponent(id) : "");
export const running = ({ status }: Run) => status === "running" || status === "pending";
export const secureInput = () => location.protocol === "https:" || ["localhost", "127.0.0.1", "[::1]"].includes(location.hostname);
export const secureWarning = "请先通过 HTTPS 或可信的本机回环隧道访问，再提交 API Token 或私钥。";
export const accountsPath = "/certificate-accounts";
export const credentialsPath = "/cloudflare/credentials";

const labels: Record<string, string> = {
  ec_p256: "ECC P-256", rsa_2048: "RSA 2048", production: "正式环境", staging: "测试环境", acme: "ACME", import: "手动导入",
  active: "可用", disabled: "已停用", updating: "更新中", pending: "待处理", processing: "处理中", completed: "已完成", not_required: "无需处理",
  not_applicable: "不适用", enabled: "已开启", paused: "已暂停", valid: "有效", invalid: "无效", expired: "已过期", expiring: "即将到期",
  not_yet_valid: "尚未生效", unpublished: "未发布", consistent: "一致", mismatch: "不一致", missing: "缺失", available: "可用",
  preflight: "预检", account: "账户", order: "下单", dns: "DNS 生效", validation: "域名验证", issuance: "签发", validate: "材料校验",
  publish: "文件发布", cleanup: "DNS 清理", notification: "通知", renew: "强制续签", issue: "申请证书", check: "立即检查",
  configure: "修改配置", restore: "恢复版本", delete: "彻底删除", delete_version: "清理版本", account_register: "注册账户",
  account_update: "更新账户", reconcile: "核实", retry: "重试", manual: "手动", automatic: "自动", scheduled: "定时",
  protected: "该版本仍受保护", current: "当前版本", recent: "最近三版", in_use: "正在使用", pending_version: "待发布版本",
  operation_pending: "请先处理尚未完成的执行或发布。", cleanup_pending: "请先核实并清理待处理的 TXT 记录。", busy: "已有执行正在处理。",
  invalid_material: "请核对证书链、域名、有效期与私钥。", path_conflict: "目录已被占用或内容异常，请核对原目录。",
  publish_unsupported: "管理机不支持安全切换证书目录，暂时无法签发和发布。", not_restorable: "当前版本无法恢复，请核对域名和有效期。",
  provider_unavailable: "上游服务暂不可用。", credential_denied: "凭据已停用或权限不足。", rate_limited: "上游限制了请求频率。",
  key_unavailable: "原密钥不可用，请核对管理机密钥。", identity_changed: "账户或凭据身份发生变化。",
  dns_timeout: "DNS 生效超时，未能确认全部 TXT 记录。请检查 DNS 缓存和代理。",
  dns_query_timeout: "权威 DNS 查询超时，请检查管理机到 DNS 服务器的 UDP/TCP 53 端口是否可达。",
  dns_query_failed: "权威 DNS 查询失败，请检查管理机的域名解析、出站网络和 DNS 代理。",
  ca_rejected: "CA 未批准申请。", publish_failed: "本地文件发布失败。", cleanup_failed: "DNS 清理尚未完成。", notification_failed: "通知投递失败。",
  outcome_unknown: "外部操作结果不明，请先核实原执行。", preview_expired: "预览已过期，请重新预览。", preview_changed: "范围变化，请重新预览。",
  retry_pending: "存在待重试的申请，请先核实原执行。", public_roots_unavailable: "本机缺少可信公开根证书。",
  file_cleanup_failed: "证书已发布，旧暂存文件待清理。", sent: "已送达",
  terms_changed: "条款已更新，请重新读取并确认。", zone_mismatch: "无法核实权威 Zone，请检查 DNS 委派和凭据权限。",
  syncing: "同步中", waiting: "等待发布", synced: "已同步", unchanged: "已同步（无变化）", rolled_back: "已回滚", superseded: "已由新发布替代",
  transfer: "传输", verify: "校验", switch: "切换", readback: "回读核验", rollback: "回滚",
  authorization_frozen: "平台恢复后授权已冻结，请解除关系后重新添加。",
  server_offline: "目标服务器离线或连接超时。",
  permission_denied: "目标机权限不足，请核对 root SSH 连接、证书目录权限及文件系统状态。",
  source_invalid: "管理机当前证书或目录状态异常，无法下发。",
  transfer_failed: "远端传输失败。",
  verification_failed: "目标机文件或权限核验未通过。",
  switch_failed: "远端目录切换失败。",
  rollback_failed: "远端回滚失败，请先只读核实目标机现场。",
  target_exists: "所选服务器已存在该证书的同步关系。",
  no_current_version: "当前证书尚未发布可用版本，无法立即同步。",
  no_eligible_targets: "当前没有可受理同步的服务器关系。",
  sync_targets_exist: "存在服务器证书同步关系，请先解除所有同步关系后再继续。",
  version_changed: "证书当前版本已变化，请刷新后重新操作。",
  revision_changed: "配置修订已变化，请刷新后重新操作。",
  not_requested: "仅保存关系，未请求立即同步",
  not_reconcilable: "当前状态无需核实。",
  not_retryable: "原任务当前不可重试。",
};
export const label = (s?: string) => s ? labels[s] ?? s : "—";
export function State({ value }: { value: string }) {
  const tone = ["expired", "invalid", "missing", "mismatch"].includes(value) ? "failed"
    : ["valid", "completed", "consistent", "active", "synced", "unchanged"].includes(value) ? "succeeded"
    : ["expiring", "rolled_back"].includes(value) ? "needs_review"
    : value === "syncing" ? "deploying"
    : value;
  return <Badge value={tone} label={labels[value]} />;
}
export function VersionFacts({ version: v }: { version: Version }) {
  return <dl className="backup-scope">
    <div><dt>实际 SAN</dt><dd>{v.domains.join("、")}</dd></div>
    <div><dt>有效期</dt><dd>{formatDate(v.not_before)} 至 {formatDate(v.not_after)}</dd></div>
    <div><dt>签发者</dt><dd>{v.issuer} · {label(v.key_algorithm)}</dd></div>
    <div><dt>指纹 SHA-256</dt><dd><code>{v.fingerprint_sha256}</code></dd></div>
    <div><dt>序列号</dt><dd><code>{v.serial}</code></dd></div>
  </dl>;
}

class Unconfirmed extends Error {
  constructor(readonly key: string) { super("未能确认受理结果，请先查询原请求。请求 ID " + key); }
}
async function checkReceipt(api: Api, key: string) {
  const reply = await api<Receipt>("/certificate-requests/" + key).catch(() => undefined);
  if (reply?.data.status) return reply.data;
  throw new Unconfirmed(key);
}

export function useWrite(api: Api) {
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>();
  const [pending, setPending] = useState<string>();
  async function submit(path: string, body: object | undefined, done: (r: Receipt) => void, method = "POST") {
    if (busy) return;
    setBusy(true);
    setError(undefined);
    try {
      if (pending) {
        const result = await checkReceipt(api, pending);
        setPending(undefined);
        return done(result);
      }
      const key = requestKey();
      const request = body ? jsonBody(body) : {};
      const headers = new Headers(request.headers);
      headers.set("Idempotency-Key", key);
      let result: Receipt;
      try {
        result = (await api<Receipt>(path, { ...request, method, headers })).data;
      } catch (e) {
        if (!(e instanceof ApiError) || e.status !== 0 && e.code !== "INVALID_RESPONSE") throw e;
        result = await checkReceipt(api, key);
      }
      done(result);
    } catch (e) {
      if (e instanceof Unconfirmed) setPending(e.key);
      setError(e);
    } finally { setBusy(false); }
  }
  return { submit, busy, error, pending, setError };
}

async function checkSyncReceipt<T>(api: Api, key: string): Promise<T> {
  const reply = await api<{ status: number; data?: T }>("/certificate-sync-requests/" + key).catch(() => undefined);
  if (reply?.data.status && reply.data.data !== undefined) return reply.data.data;
  throw new Unconfirmed(key);
}

export function useSyncWrite(api: Api) {
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>();
  const [pending, setPending] = useState<{ key: string; resolve: () => Promise<void> }>();
  async function retryReceipt() {
    if (!pending || busy) return;
    setBusy(true);
    setError(undefined);
    try {
      await pending.resolve();
      setPending(undefined);
    } catch (e) {
      setError(e);
    } finally { setBusy(false); }
  }
  async function submit<T>(path: string, body: object | undefined, done: (r: T) => void, method = "POST") {
    if (busy) return;
    if (pending) return retryReceipt();
    setBusy(true);
    setError(undefined);
    try {
      const key = requestKey();
      const request = body ? jsonBody(body) : {};
      const headers = new Headers(request.headers);
      headers.set("Idempotency-Key", key);
      let result: T;
      try {
        result = (await api<T>(path, { ...request, method, headers })).data;
      } catch (e) {
        if (!(e instanceof ApiError) || e.status !== 0 && e.code !== "INVALID_RESPONSE") throw e;
        result = await checkSyncReceipt<T>(api, key);
      }
      done(result);
    } catch (e) {
      if (e instanceof Unconfirmed) {
        // Only the original operation may interpret its receipt.
        setPending({ key: e.key, resolve: async () => done(await checkSyncReceipt<T>(api, e.key)) });
      }
      setError(e);
    } finally { setBusy(false); }
  }
  function resetPending() {
    setPending(undefined);
    setError(undefined);
  }
  return { submit, busy, error, pending: pending?.key, retryReceipt, setError, resetPending };
}

export function Problem({ error }: { error: unknown }) {
  if (!(error instanceof ApiError)) return <ErrorNotice error={error} />;
  const reason = String(error.details?.reason ?? "");
  const domain = error.details?.domain;
  const active = error.details?.active_run_id;
  return <>
    <ErrorNotice error={labels[reason] ? new Error(labels[reason]) : error} />
    {typeof domain === "string" && <p>受影响域名　{domain}</p>}
    {typeof active === "string" && <a href={route("runs", active)}>查看在途执行</a>}
  </>;
}
