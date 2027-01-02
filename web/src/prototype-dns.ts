import { ApiError, type Envelope } from "./api";
import type { Zone } from "./certificate-common";
import { isValidIPv4, isValidIPv6, type CAAData, type DNSRecord, type SRVData } from "./dns";
import type { PrototypeCloudflare } from "./prototype-cloudflare";

const EDITABLE_TYPES = new Set(["A", "AAAA", "CNAME", "TXT", "MX", "NS", "CAA", "SRV"]);
const PROXIABLE_TYPES = new Set(["A", "AAAA", "CNAME"]);
const POST_ALLOWED_FIELDS = new Set(["type", "name", "content", "ttl", "proxied", "priority", "data", "comment"]);
const PATCH_ALLOWED_FIELDS = new Set([
  "type",
  "name",
  "content",
  "ttl",
  "proxied",
  "priority",
  "data",
  "comment",
  "expected_modified_on",
]);
const CAA_FIELDS = new Set(["flags", "tag", "value"]);
const SRV_FIELDS = new Set(["priority", "weight", "port", "target"]);
const QUERY_TYPE_RE = /^[A-Z0-9]{1,16}$/;
const CAA_TAG_RE = /^[A-Za-z0-9]{1,32}$/;
const MAX_COMMENT_LEN = 500;
const MAX_TXT_BYTES = 2048;
const MIN_CUSTOM_TTL = 60;
const MAX_CUSTOM_TTL = 86400;
const textEncoder = new TextEncoder();

export type CreateDnsOptions = {
  scene: string;
  cloudflare: PrototypeCloudflare;
};

function unsupported(): never {
  throw new ApiError(501, "NOT_SIMULATED", "原型未模拟此操作，未连接真实服务。");
}

function validation(field: string, reason: string, message: string): never {
  throw new ApiError(400, "VALIDATION_ERROR", message, { field, reason });
}

function isPlainObject(value: unknown): value is Record<string, unknown> {
  return typeof value === "object" && value !== null && !Array.isArray(value);
}

function isIntInRange(value: unknown, min: number, max: number): value is number {
  return typeof value === "number" && Number.isInteger(value) && value >= min && value <= max;
}

function isStrictIPv6(raw: string): boolean {
  const trimmed = raw.trim();
  if (!trimmed || trimmed.startsWith("[") || trimmed.endsWith("]") || trimmed.includes(".")) return false;
  if (/^(0*:){0,5}ffff:/i.test(trimmed) || /^::ffff:/i.test(trimmed)) return false;
  return isValidIPv6(trimmed);
}

function normalizeRecordName(raw: string, zoneName: string): string {
  const trimmed = raw.trim();
  if (!trimmed) validation("name", "invalid_name", "记录名称不能为空");
  if (trimmed !== "@" && /[\s/:\\@]/.test(trimmed)) {
    validation("name", "invalid_name", "记录名称包含非法字符");
  }
  const zone = zoneName.trim().toLowerCase().replace(/\.$/, "");
  if (trimmed === "@") return zone;
  const hasTrailingDot = trimmed.endsWith(".");
  const clean = trimmed.toLowerCase().replace(/\.$/, "");
  if (!clean) validation("name", "invalid_name", "记录名称无效");
  let fqdn: string;
  if (clean === zone || clean.endsWith("." + zone)) {
    fqdn = clean;
  } else if (hasTrailingDot) {
    validation("name", "outside_zone", "记录名称不属于当前 Zone");
  } else {
    fqdn = `${clean}.${zone}`;
  }
  if (fqdn.length > 253) validation("name", "invalid_name", "记录名称长度超限");
  const labels = fqdn.split(".");
  for (let i = 0; i < labels.length; i++) {
    const label = labels[i];
    if (!label || label.length > 63) validation("name", "invalid_name", "记录名称标签格式无效");
    if (label === "*") {
      if (i !== 0) validation("name", "invalid_name", "泛域名通配符只能位于最左侧标签");
      continue;
    }
    if (label.startsWith("-") || label.endsWith("-")) {
      validation("name", "invalid_name", "记录名称标签不能以连字符开头或结尾");
    }
    if (!/^[a-z0-9_-]+$/.test(label)) {
      validation("name", "invalid_name", "记录名称包含不受支持的字符");
    }
  }
  return fqdn;
}

function normalizeHostname(raw: string, field: string, allowRootDot: boolean): string {
  const trimmed = raw.trim();
  if (!trimmed) validation(field, "invalid_hostname", "主机名不能为空");
  if (allowRootDot && trimmed === ".") return ".";
  if (/[\s/:\\@]/.test(trimmed)) validation(field, "invalid_hostname", "主机名格式无效");
  const clean = trimmed.toLowerCase().replace(/\.$/, "");
  if (!clean || clean.length > 253) validation(field, "invalid_hostname", "主机名格式无效");
  if (isValidIPv4(clean) || isValidIPv6(clean)) {
    validation(field, "invalid_hostname", "此处需要主机名而非 IP 地址");
  }
  const labels = clean.split(".");
  for (const label of labels) {
    if (!label || label.length > 63 || label.startsWith("-") || label.endsWith("-")) {
      validation(field, "invalid_hostname", "主机名格式无效");
    }
    if (!/^[a-z0-9_-]+$/.test(label)) {
      validation(field, "invalid_hostname", "主机名格式无效");
    }
  }
  return clean;
}

function validateTTL(ttl: number, proxied: boolean, allowExisting = 0): number {
  if (!Number.isInteger(ttl) || (ttl !== 1 && (ttl < MIN_CUSTOM_TTL || ttl > MAX_CUSTOM_TTL))) {
    if (!(allowExisting > 0 && ttl === allowExisting)) {
      validation("ttl", "invalid_ttl", "TTL 必须为 1（自动）或 60–86400 秒");
    }
  }
  return proxied ? 1 : ttl;
}

function validateComment(comment: string): string {
  if ([...comment].length > MAX_COMMENT_LEN) {
    validation("comment", "invalid_comment", "备注长度不能超过 500 个字符");
  }
  return comment;
}

function parseExpectedModifiedOn(raw: string): number {
  const trimmed = raw.trim();
  if (!/^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:\d{2})$/.test(trimmed)) {
    validation("expected_modified_on", "invalid_timestamp", "expected_modified_on 必须为 RFC 3339 时间字符串");
  }
  const ms = Date.parse(trimmed);
  if (!Number.isFinite(ms)) {
    validation("expected_modified_on", "invalid_timestamp", "expected_modified_on 必须为 RFC 3339 时间字符串");
  }
  return ms;
}

function parseCAAData(raw: unknown): CAAData {
  if (!isPlainObject(raw)) validation("data", "invalid_caa", "CAA 记录必须提供 data");
  for (const key of Object.keys(raw)) {
    if (!CAA_FIELDS.has(key) || raw[key] === null) {
      validation("data", "invalid_caa", "CAA data 包含无关或空字段");
    }
  }
  if (raw.flags === undefined || raw.tag === undefined || raw.value === undefined) {
    validation("data", "invalid_caa", "CAA data 必须包含 flags、tag 和 value");
  }
  if (!isIntInRange(raw.flags, 0, 255)) {
    validation("data.flags", "invalid_caa", "CAA flags 必须为 0–255 的整数");
  }
  if (typeof raw.tag !== "string") {
    validation("data.tag", "invalid_caa", "CAA tag 不能为空");
  }
  const tag = raw.tag.trim();
  if (!CAA_TAG_RE.test(tag)) {
    validation("data.tag", "invalid_caa", "CAA tag 仅允许字母与数字且不能为空");
  }
  if (typeof raw.value !== "string") {
    validation("data.value", "invalid_caa", "CAA value 必须为字符串");
  }
  return { flags: raw.flags, tag: tag.toLowerCase(), value: raw.value.trim() };
}

function parseSRVData(raw: unknown): SRVData {
  if (!isPlainObject(raw)) validation("data", "invalid_srv", "SRV 记录必须提供 data");
  for (const key of Object.keys(raw)) {
    if (!SRV_FIELDS.has(key) || raw[key] === null) {
      validation("data", "invalid_srv", "SRV data 包含无关或空字段");
    }
  }
  if (
    raw.priority === undefined ||
    raw.weight === undefined ||
    raw.port === undefined ||
    raw.target === undefined
  ) {
    validation("data", "invalid_srv", "SRV data 必须包含 priority、weight、port 和 target");
  }
  if (!isIntInRange(raw.priority, 0, 65535)) {
    validation("data.priority", "invalid_srv", "SRV priority 必须为 0–65535 的整数");
  }
  if (!isIntInRange(raw.weight, 0, 65535)) {
    validation("data.weight", "invalid_srv", "SRV weight 必须为 0–65535 的整数");
  }
  if (!isIntInRange(raw.port, 0, 65535)) {
    validation("data.port", "invalid_srv", "SRV port 必须为 0–65535 的整数");
  }
  if (typeof raw.target !== "string") {
    validation("data.target", "invalid_hostname", "主机名不能为空");
  }
  const target = normalizeHostname(raw.target, "data.target", true);
  return { priority: raw.priority, weight: raw.weight, port: raw.port, target };
}

function parseAndCheckBody(rawBody: string | undefined, fallback: Record<string, unknown>, allowed: Set<string>): Record<string, unknown> {
  let obj: unknown = fallback;
  if (rawBody !== undefined && rawBody.trim() !== "") {
    try {
      obj = JSON.parse(rawBody);
    } catch {
      validation("body", "invalid_body", "请求体 JSON 格式无效");
    }
  }
  if (!isPlainObject(obj)) validation("body", "invalid_body", "请求体必须为 JSON 对象");
  for (const [key, value] of Object.entries(obj)) {
    if (!allowed.has(key) || value === null) {
      validation("body", "invalid_body", "请求体包含不支持或为 null 的字段");
    }
  }
  return obj;
}

type NormalizedRecordDraft = {
  type: string;
  name: string;
  content: string;
  ttl: number;
  proxied: boolean;
  priority?: number;
  data?: CAAData | SRVData;
  comment: string;
};

function validateDraft(
  zoneName: string,
  draft: {
    type: string;
    name: string;
    content: string;
    ttl: number;
    proxied: boolean;
    priority?: number;
    data?: unknown;
    comment: string;
  },
  existingTTL = 0,
): NormalizedRecordDraft {
  const type = draft.type.trim().toUpperCase();
  if (!EDITABLE_TYPES.has(type)) {
    validation("type", "unsupported_record_type", "不支持编辑该记录类型");
  }
  const name = normalizeRecordName(draft.name, zoneName);
  if (draft.proxied && !PROXIABLE_TYPES.has(type)) {
    validation("proxied", "not_proxiable", "该记录类型不支持 Cloudflare 代理");
  }
  const ttl = validateTTL(draft.ttl, draft.proxied, existingTTL);
  const comment = validateComment(draft.comment);

  switch (type) {
    case "A": {
      const content = draft.content.trim();
      if (!isValidIPv4(content)) {
        validation("content", "invalid_ipv4", "A 记录内容必须为有效的 IPv4 地址");
      }
      return { type, name, content, ttl, proxied: draft.proxied, comment };
    }
    case "AAAA": {
      const content = draft.content.trim();
      if (!isStrictIPv6(content)) {
        validation("content", "invalid_ipv6", "AAAA 记录内容必须为有效的 IPv6 地址");
      }
      return { type, name, content: content.toLowerCase(), ttl, proxied: draft.proxied, comment };
    }
    case "CNAME":
    case "NS": {
      const content = normalizeHostname(draft.content, "content", false);
      return { type, name, content, ttl, proxied: draft.proxied, comment };
    }
    case "TXT": {
      if (!draft.content) {
        validation("content", "invalid_txt", "TXT 记录内容不能为空");
      }
      if (textEncoder.encode(draft.content).length > MAX_TXT_BYTES) {
        validation("content", "invalid_txt", "TXT 记录内容长度超限");
      }
      return { type, name, content: draft.content, ttl, proxied: draft.proxied, comment };
    }
    case "MX": {
      const content = normalizeHostname(draft.content, "content", false);
      if (!isIntInRange(draft.priority, 0, 65535)) {
        validation("priority", "invalid_priority", "MX 优先级必须为 0–65535 的整数");
      }
      return { type, name, content, ttl, proxied: draft.proxied, priority: draft.priority, comment };
    }
    case "CAA": {
      const caa = parseCAAData(draft.data);
      return {
        type,
        name,
        content: `${caa.flags} ${caa.tag} "${caa.value}"`,
        ttl,
        proxied: draft.proxied,
        data: caa,
        comment,
      };
    }
    case "SRV": {
      const srv = parseSRVData(draft.data);
      return {
        type,
        name,
        content: `${srv.weight} ${srv.port} ${srv.target}`,
        ttl,
        proxied: draft.proxied,
        priority: srv.priority,
        data: srv,
        comment,
      };
    }
    default:
      validation("type", "unsupported_record_type", "不支持编辑该记录类型");
  }
}

function recordValueKey(record: {
  type: string;
  content: string;
  priority?: number | null;
  data?: CAAData | SRVData | null;
}): string {
  if (record.type === "MX") return `${record.priority ?? ""}|${record.content}`;
  if (record.type === "CAA" && record.data && "tag" in record.data) {
    return `${record.data.flags}|${record.data.tag}|${record.data.value}`;
  }
  if (record.type === "SRV" && record.data && "port" in record.data) {
    return `${record.data.priority}|${record.data.weight}|${record.data.port}|${record.data.target}`;
  }
  return record.content;
}

function assertNoConflict(records: DNSRecord[], draft: NormalizedRecordDraft, excludeId?: string) {
  const draftKey = recordValueKey(draft);
  for (const existing of records) {
    if (excludeId && existing.id === excludeId) continue;
    if (existing.name.toLowerCase() !== draft.name.toLowerCase()) continue;
    if (existing.type === "CNAME" || draft.type === "CNAME") {
      throw new ApiError(409, "CONFLICT", "DNS 记录与现有解析冲突或已存在重复记录", {
        provider: "cloudflare",
        reason: "record_conflict",
      });
    }
    if (existing.type === draft.type && recordValueKey(existing) === draftKey) {
      throw new ApiError(409, "CONFLICT", "DNS 记录与现有解析冲突或已存在重复记录", {
        provider: "cloudflare",
        reason: "record_conflict",
      });
    }
  }
}

function makeSeedRecords(baseIso: string): Map<string, DNSRecord[]> {
  const map = new Map<string, DNSRecord[]>();
  const rec = (item: Omit<DNSRecord, "created_on" | "modified_on">): DNSRecord => ({
    ...item,
    created_on: baseIso,
    modified_on: baseIso,
  });

  map.set("zone-example-org", [
    rec({
      id: "rec-org-root-a",
      zone_id: "zone-example-org",
      zone_name: "example.org",
      type: "A",
      name: "example.org",
      content: "203.0.113.11",
      ttl: 1,
      proxied: true,
      proxiable: true,
      comment: "主站边缘入口",
      editable: true,
      protected: false,
    }),
    rec({
      id: "rec-org-www-cname",
      zone_id: "zone-example-org",
      zone_name: "example.org",
      type: "CNAME",
      name: "www.example.org",
      content: "edge.example.org",
      ttl: 1,
      proxied: true,
      proxiable: true,
      comment: "主站 WWW 别名",
      editable: true,
      protected: false,
    }),
    rec({
      id: "rec-org-edge-aaaa",
      zone_id: "zone-example-org",
      zone_name: "example.org",
      type: "AAAA",
      name: "edge.example.org",
      content: "2001:db8::11",
      ttl: 300,
      proxied: false,
      proxiable: true,
      comment: "边缘网关 IPv6",
      editable: true,
      protected: false,
    }),
    rec({
      id: "rec-org-noproxy-a",
      zone_id: "zone-example-org",
      zone_name: "example.org",
      type: "A",
      name: "direct.example.org",
      content: "198.51.100.24",
      ttl: 120,
      proxied: false,
      proxiable: false,
      comment: "直连节点（不可代理示例）",
      editable: true,
      protected: false,
    }),
    rec({
      id: "rec-org-mail-mx",
      zone_id: "zone-example-org",
      zone_name: "example.org",
      type: "MX",
      name: "example.org",
      content: "mail.example.org",
      priority: 10,
      ttl: 3600,
      proxied: false,
      proxiable: false,
      comment: "主邮件交换",
      editable: true,
      protected: false,
    }),
    rec({
      id: "rec-org-sub-ns",
      zone_id: "zone-example-org",
      zone_name: "example.org",
      type: "NS",
      name: "sub.example.org",
      content: "ns1.example.invalid",
      ttl: 3600,
      proxied: false,
      proxiable: false,
      comment: "子域委派 NS",
      editable: true,
      protected: false,
    }),
    rec({
      id: "rec-org-spf-txt",
      zone_id: "zone-example-org",
      zone_name: "example.org",
      type: "TXT",
      name: "example.org",
      content: "v=spf1 include:_spf.example.org ~all",
      ttl: 600,
      proxied: false,
      proxiable: false,
      comment: "SPF 发信策略",
      editable: true,
      protected: false,
    }),
    rec({
      id: "rec-org-caa",
      zone_id: "zone-example-org",
      zone_name: "example.org",
      type: "CAA",
      name: "example.org",
      content: '0 issue "letsencrypt.org"',
      data: { flags: 0, tag: "issue", value: "letsencrypt.org" },
      ttl: 3600,
      proxied: false,
      proxiable: false,
      comment: "CA 签发约束",
      editable: true,
      protected: false,
    }),
    rec({
      id: "rec-org-srv",
      zone_id: "zone-example-org",
      zone_name: "example.org",
      type: "SRV",
      name: "_sip._tcp.example.org",
      content: "5 443 sip.example.org",
      priority: 10,
      data: { priority: 10, weight: 5, port: 443, target: "sip.example.org" },
      ttl: 300,
      proxied: false,
      proxiable: false,
      comment: "SIP 服务发现",
      editable: true,
      protected: false,
    }),
    rec({
      id: "rec-org-acme-txt",
      zone_id: "zone-example-org",
      zone_name: "example.org",
      type: "TXT",
      name: "_acme-challenge.pay.example.org",
      content: "proto-acme-challenge-token-sample",
      ttl: 60,
      proxied: false,
      proxiable: false,
      comment: "acme-op-pay-review",
      editable: false,
      protected: true,
      protected_reason: "acme_challenge_active",
    }),
    rec({
      id: "rec-org-https-ro",
      zone_id: "zone-example-org",
      zone_name: "example.org",
      type: "HTTPS",
      name: "example.org",
      content: "1 . alpn=h2",
      ttl: 300,
      proxied: false,
      proxiable: false,
      comment: "只读记录示例",
      editable: false,
      protected: false,
    }),
  ]);

  map.set("zone-example-net", [
    rec({
      id: "rec-net-api-a",
      zone_id: "zone-example-net",
      zone_name: "example.net",
      type: "A",
      name: "api.example.net",
      content: "198.51.100.40",
      ttl: 1,
      proxied: true,
      proxiable: true,
      comment: "开放接口入口",
      editable: true,
      protected: false,
    }),
    rec({
      id: "rec-net-docs-cname",
      zone_id: "zone-example-net",
      zone_name: "example.net",
      type: "CNAME",
      name: "docs.example.net",
      content: "portal.example.net",
      ttl: 300,
      proxied: false,
      proxiable: true,
      comment: "文档站别名",
      editable: true,
      protected: false,
    }),
    rec({
      id: "rec-net-spf-txt",
      zone_id: "zone-example-net",
      zone_name: "example.net",
      type: "TXT",
      name: "example.net",
      content: "v=spf1 -all",
      ttl: 3600,
      proxied: false,
      proxiable: false,
      comment: "拒绝发信",
      editable: true,
      protected: false,
    }),
  ]);

  map.set("zone-staging-example", [
    rec({
      id: "rec-stg-app-a",
      zone_id: "zone-staging-example",
      zone_name: "staging.example.org",
      type: "A",
      name: "app.staging.example.org",
      content: "192.0.2.20",
      ttl: 120,
      proxied: false,
      proxiable: true,
      comment: "预发应用节点",
      editable: true,
      protected: false,
    }),
    rec({
      id: "rec-stg-admin-cname",
      zone_id: "zone-staging-example",
      zone_name: "staging.example.org",
      type: "CNAME",
      name: "admin.staging.example.org",
      content: "app.staging.example.org",
      ttl: 300,
      proxied: false,
      proxiable: true,
      comment: "预发管理台",
      editable: true,
      protected: false,
    }),
  ]);

  map.set("zone-pending-example", []);

  map.set("zone-restricted-example", [
    rec({
      id: "rec-rst-root-a",
      zone_id: "zone-restricted-example",
      zone_name: "restricted.example.org",
      type: "A",
      name: "restricted.example.org",
      content: "192.0.2.88",
      ttl: 300,
      proxied: false,
      proxiable: true,
      comment: "受限区域示例记录",
      editable: true,
      protected: false,
    }),
    rec({
      id: "rec-rst-mx",
      zone_id: "zone-restricted-example",
      zone_name: "restricted.example.org",
      type: "MX",
      name: "restricted.example.org",
      content: "mail.restricted.example.org",
      priority: 20,
      ttl: 3600,
      proxied: false,
      proxiable: false,
      comment: "受限区域邮件",
      editable: true,
      protected: false,
    }),
  ]);

  return map;
}

export function createDns({ scene, cloudflare }: CreateDnsOptions) {
  let lastTimestampMs = Date.now() - 3600_000;
  let seq = 0;
  const partialFailed = new Set<string>();

  function nextIsoTimestamp(): string {
    const now = Date.now();
    lastTimestampMs = Math.max(now, lastTimestampMs + 1);
    return new Date(lastTimestampMs).toISOString();
  }

  const seedTime = nextIsoTimestamp();
  const recordsByZone = scene === "empty" ? new Map<string, DNSRecord[]>() : makeSeedRecords(seedTime);

  function matches(pathname: string): boolean {
    const segments = pathname.split("/").filter(Boolean);
    return (
      segments[0] === "cloudflare" &&
      segments[1] === "credentials" &&
      segments[3] === "zones" &&
      segments[5] === "records" &&
      (segments.length === 6 || segments.length === 7)
    );
  }

  function resolveCredAndZone(credId: string, zoneId: string, forWrite: boolean): Zone {
    if (!credId.trim()) validation("credential_id", "invalid_credential_id", "凭据 ID 不能为空");
    if (!cloudflare.get(credId)) {
      throw new ApiError(404, "NOT_FOUND", "当前场景中没有此 Cloudflare 凭据。");
    }
    if (!cloudflare.canRead(credId)) {
      throw new ApiError(502, "CLOUDFLARE_API_FAILED", "Cloudflare 凭据已停用或缺少所需权限", {
        provider: "cloudflare",
        reason: "credential_denied",
      });
    }
    const zone = cloudflare.zonesFor(credId).find((z) => z.id === zoneId);
    if (!zone) {
      throw new ApiError(404, "NOT_FOUND", "该凭据下未找到指定 Zone", { resource: "zone", id: zoneId });
    }
    if (forWrite) {
      if (!cloudflare.canWriteChallenge(credId)) {
        throw new ApiError(502, "CLOUDFLARE_API_FAILED", "Cloudflare 凭据已停用或缺少所需权限", {
          provider: "cloudflare",
          reason: "credential_denied",
        });
      }
      if (scene === "failed") {
        throw new ApiError(502, "CLOUDFLARE_API_FAILED", "Cloudflare API 暂不可用，请稍后重试", {
          provider: "cloudflare",
          reason: "provider_unavailable",
        });
      }
    }
    return zone;
  }

  function getZoneRecords(zoneId: string): DNSRecord[] {
    let list = recordsByZone.get(zoneId);
    if (!list) {
      list = [];
      recordsByZone.set(zoneId, list);
    }
    return list;
  }

  function checkExpectedModifiedOn(expected: string | undefined, actual: string | null | undefined) {
    if (expected === undefined) return;
    const wantMs = parseExpectedModifiedOn(expected);
    const actualMs = actual ? Date.parse(actual) : Number.NaN;
    if (!Number.isFinite(actualMs) || actualMs !== wantMs) {
      throw new ApiError(409, "CONFLICT", "DNS 记录已被其他操作修改，请刷新后重试", {
        reason: "record_changed",
      });
    }
  }

  function handle(
    pathname: string,
    method: string,
    body: Record<string, unknown>,
    searchParams: URLSearchParams,
    rawBody?: string,
  ): Envelope<unknown> {
    const segments = pathname.split("/").filter(Boolean);
    if (!matches(pathname)) unsupported();

    const credId = decodeURIComponent(segments[2]);
    const zoneId = decodeURIComponent(segments[4]);
    const recordId = segments[6] ? decodeURIComponent(segments[6]) : "";

    // GET /cloudflare/credentials/:id/zones/:zone_id/records
    if (!recordId && method === "GET") {
      for (const key of new Set(searchParams.keys())) {
        if (searchParams.getAll(key).length !== 1 || (key !== "type" && key !== "q")) {
          validation("query", "invalid_query", "查询参数无效");
        }
      }
      const filterType = (searchParams.get("type") ?? "").trim().toUpperCase();
      if (filterType && !QUERY_TYPE_RE.test(filterType)) {
        validation("type", "invalid_type", "记录类型筛选参数无效");
      }
      const q = (searchParams.get("q") ?? "").trim().toLowerCase();

      const zone = resolveCredAndZone(credId, zoneId, false);
      if (scene === "partial") {
        const key = `${credId}:${zoneId}`;
        if (!partialFailed.has(key)) {
          partialFailed.add(key);
          throw new ApiError(503, "UNAVAILABLE", "模拟 DNS 记录局部读取失败，请点击刷新重试。");
        }
      }

      const list = getZoneRecords(zone.id)
        .filter((r) => {
          if (filterType && r.type !== filterType) return false;
          if (q) {
            return (
              r.name.toLowerCase().includes(q) ||
              r.content.toLowerCase().includes(q) ||
              r.comment.toLowerCase().includes(q)
            );
          }
          return true;
        })
        .sort((a, b) => {
          if (a.name !== b.name) return a.name < b.name ? -1 : 1;
          if (a.type !== b.type) return a.type < b.type ? -1 : 1;
          return a.id < b.id ? -1 : a.id > b.id ? 1 : 0;
        })
        .map((r) => structuredClone(r));

      return {
        data: list,
        meta: { total: list.length, zone: structuredClone(zone) } as Envelope<unknown>["meta"],
      };
    }

    // POST /cloudflare/credentials/:id/zones/:zone_id/records
    if (!recordId && method === "POST") {
      if ([...searchParams.keys()].length > 0) validation("query", "invalid_query", "此接口不接受查询参数");
      const input = parseAndCheckBody(rawBody, body, POST_ALLOWED_FIELDS);

      const type = typeof input.type === "string" ? input.type.trim().toUpperCase() : "";
      if (!EDITABLE_TYPES.has(type)) {
        validation("type", "unsupported_record_type", "不支持创建该记录类型");
      }
      if (typeof input.name !== "string") validation("name", "invalid_name", "记录名称不能为空");
      if (input.ttl !== undefined && !Number.isInteger(input.ttl)) {
        validation("ttl", "invalid_ttl", "TTL 必须为 1（自动）或 60–86400 秒");
      }
      if (input.proxied !== undefined && typeof input.proxied !== "boolean") {
        validation("proxied", "invalid_proxied", "proxied 必须为布尔值");
      }
      if (input.comment !== undefined && typeof input.comment !== "string") {
        validation("comment", "invalid_comment", "备注必须为字符串");
      }
      if (input.content !== undefined && typeof input.content !== "string") {
        validation("content", "invalid_content", "记录内容必须为字符串");
      }

      if (type === "CAA") {
        if ((typeof input.content === "string" && input.content !== "") || input.priority !== undefined) {
          validation("body", "invalid_caa", "CAA 记录请通过 data 提供 flags、tag 与 value");
        }
      } else if (type === "SRV") {
        if ((typeof input.content === "string" && input.content !== "") || input.priority !== undefined) {
          validation("body", "invalid_srv", "SRV 记录请通过 data 提供 priority、weight、port 与 target");
        }
      } else {
        if (input.data !== undefined) {
          validation("data", "unexpected_data", "该记录类型不支持 data 字段");
        }
        if (type !== "MX" && input.priority !== undefined) {
          validation("priority", "unexpected_priority", "仅 MX 记录支持 priority 字段");
        }
      }

      const zone = resolveCredAndZone(credId, zoneId, true);
      const draft = validateDraft(zone.name, {
        type,
        name: input.name,
        content: typeof input.content === "string" ? input.content : "",
        ttl: input.ttl !== undefined ? (input.ttl as number) : 1,
        proxied: input.proxied === true,
        priority: input.priority as number | undefined,
        data: input.data,
        comment: typeof input.comment === "string" ? input.comment : "",
      });

      const list = getZoneRecords(zone.id);
      assertNoConflict(list, draft);

      const ts = nextIsoTimestamp();
      const created: DNSRecord = {
        id: `rec-proto-${++seq}`,
        zone_id: zone.id,
        zone_name: zone.name,
        type: draft.type,
        name: draft.name,
        content: draft.content,
        ttl: draft.ttl,
        proxied: draft.proxied,
        proxiable: PROXIABLE_TYPES.has(draft.type),
        ...(draft.priority !== undefined ? { priority: draft.priority } : {}),
        ...(draft.data !== undefined ? { data: draft.data } : {}),
        comment: draft.comment,
        editable: true,
        protected: false,
        created_on: ts,
        modified_on: ts,
      };
      list.push(created);
      cloudflare.confirmWritable(credId);
      return { data: structuredClone(created) };
    }

    // PATCH /cloudflare/credentials/:id/zones/:zone_id/records/:record_id
    if (recordId && method === "PATCH") {
      if ([...searchParams.keys()].length > 0) validation("query", "invalid_query", "此接口不接受查询参数");
      const input = parseAndCheckBody(rawBody, body, PATCH_ALLOWED_FIELDS);
      const hasUpdate =
        input.type !== undefined ||
        input.name !== undefined ||
        input.content !== undefined ||
        input.ttl !== undefined ||
        input.proxied !== undefined ||
        input.priority !== undefined ||
        input.data !== undefined ||
        input.comment !== undefined;
      if (!hasUpdate) validation("body", "empty_patch", "至少需要提供一个要修改的字段");

      if (input.expected_modified_on !== undefined) {
        if (typeof input.expected_modified_on !== "string") {
          validation("expected_modified_on", "invalid_timestamp", "expected_modified_on 必须为 RFC 3339 时间字符串");
        }
        parseExpectedModifiedOn(input.expected_modified_on);
      }

      const zone = resolveCredAndZone(credId, zoneId, true);
      const list = getZoneRecords(zone.id);
      const current = list.find((r) => r.id === recordId);
      if (!current) {
        throw new ApiError(404, "NOT_FOUND", "目标 DNS 资源不存在", { resource: "dns_record" });
      }
      if (current.protected) {
        throw new ApiError(409, "CONFLICT", "该记录正在用于证书 DNS 验证，禁止修改", {
          reason: "acme_challenge_active",
        });
      }
      if (!EDITABLE_TYPES.has(current.type) || !current.editable) {
        validation("type", "unsupported_record_type", "该记录类型仅支持只读查看，禁止修改");
      }
      checkExpectedModifiedOn(input.expected_modified_on as string | undefined, current.modified_on);

      if (input.type !== undefined) {
        if (typeof input.type !== "string" || input.type.trim().toUpperCase() !== current.type) {
          validation("type", "type_immutable", "不支持修改已有 DNS 记录的类型");
        }
      }
      if (input.name !== undefined && typeof input.name !== "string") {
        validation("name", "invalid_name", "记录名称必须为字符串");
      }
      if (input.content !== undefined) {
        if (typeof input.content !== "string") validation("content", "invalid_content", "记录内容必须为字符串");
        if (current.type === "CAA" || current.type === "SRV") {
          validation("content", "invalid_field", "该记录类型请通过 data 修改内容");
        }
      }
      if (input.ttl !== undefined && !Number.isInteger(input.ttl)) {
        validation("ttl", "invalid_ttl", "TTL 必须为 1（自动）或 60–86400 秒");
      }
      if (input.proxied !== undefined) {
        if (typeof input.proxied !== "boolean") validation("proxied", "invalid_proxied", "proxied 必须为布尔值");
        if (input.proxied && (!PROXIABLE_TYPES.has(current.type) || !current.proxiable)) {
          validation("proxied", "not_proxiable", "该记录不允许开启 Cloudflare 代理");
        }
      }
      if (input.comment !== undefined && typeof input.comment !== "string") {
        validation("comment", "invalid_comment", "备注必须为字符串");
      }
      if (input.priority !== undefined && current.type !== "MX") {
        validation("priority", "unexpected_priority", "仅 MX 记录支持 priority 字段");
      }
      if (input.data !== undefined && current.type !== "CAA" && current.type !== "SRV") {
        validation("data", "unexpected_data", "该记录类型不支持 data 字段");
      }

      const existingTTL = input.ttl === undefined ? current.ttl : 0;
      const draft = validateDraft(
        zone.name,
        {
          type: current.type,
          name: input.name !== undefined ? (input.name as string) : current.name,
          content: input.content !== undefined ? (input.content as string) : current.content,
          ttl: input.ttl !== undefined ? (input.ttl as number) : current.ttl,
          proxied: input.proxied !== undefined ? (input.proxied as boolean) : current.proxied,
          priority: input.priority !== undefined ? (input.priority as number) : current.priority ?? undefined,
          data: input.data !== undefined ? input.data : current.data ?? undefined,
          comment: input.comment !== undefined ? (input.comment as string) : current.comment,
        },
        existingTTL,
      );

      assertNoConflict(list, draft, current.id);

      current.name = draft.name;
      current.content = draft.content;
      current.ttl = draft.ttl;
      current.proxied = draft.proxied;
      current.comment = draft.comment;
      if (draft.priority !== undefined) current.priority = draft.priority;
      else delete current.priority;
      if (draft.data !== undefined) current.data = draft.data;
      else delete current.data;
      current.modified_on = nextIsoTimestamp();

      cloudflare.confirmWritable(credId);
      return { data: structuredClone(current) };
    }

    // DELETE /cloudflare/credentials/:id/zones/:zone_id/records/:record_id
    if (recordId && method === "DELETE") {
      for (const key of new Set(searchParams.keys())) {
        if (searchParams.getAll(key).length !== 1 || key !== "expected_modified_on") {
          validation("query", "invalid_query", "查询参数无效");
        }
      }
      if (rawBody !== undefined && rawBody.trim() !== "") {
        validation("body", "invalid_body", "DELETE 请求不接受请求体");
      }
      const expected = searchParams.get("expected_modified_on")?.trim();
      if (expected !== undefined && expected !== "") {
        parseExpectedModifiedOn(expected);
      }

      const zone = resolveCredAndZone(credId, zoneId, true);
      const list = getZoneRecords(zone.id);
      const index = list.findIndex((r) => r.id === recordId);
      if (index < 0) {
        throw new ApiError(404, "NOT_FOUND", "目标 DNS 资源不存在", { resource: "dns_record" });
      }
      const current = list[index];
      if (current.protected) {
        throw new ApiError(409, "CONFLICT", "该记录正在用于证书 DNS 验证，禁止删除", {
          reason: "acme_challenge_active",
        });
      }
      if (!EDITABLE_TYPES.has(current.type) || !current.editable) {
        validation("type", "unsupported_record_type", "该记录类型仅支持只读查看，禁止删除");
      }
      if (expected !== undefined && expected !== "") {
        checkExpectedModifiedOn(expected, current.modified_on);
      }
      list.splice(index, 1);
      cloudflare.confirmWritable(credId);
      return { data: { deleted: true } };
    }

    unsupported();
  }

  return { matches, handle };
}

export type PrototypeDns = ReturnType<typeof createDns>;
