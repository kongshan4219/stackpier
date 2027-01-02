import { ApiError, type Envelope } from "./api";
import type { Credential, Receipt, Reference, Zone } from "./certificate-common";

type TokenBehavior = "ok" | "readonly" | "invalid";

type StoredCredential = {
  id: string;
  revision: number;
  name: string;
  enabled: boolean;
  note: string;
  verified_at: string | null;
  valid: boolean;
  visible: boolean;
  writable: boolean;
  behavior: TokenBehavior;
  zoneIds: string[];
};

export type CreateCloudflareOptions = {
  scene: string;
  getReferences: (credentialId: string) => Reference[];
  hasActiveRun: (credentialId: string) => boolean;
};

const nowIso = () => new Date().toISOString();

function unsupported(): never {
  throw new ApiError(501, "NOT_SIMULATED", "原型未模拟此操作，未连接真实服务。");
}

function classifyToken(raw: string): TokenBehavior {
  const lower = raw.toLowerCase();
  if (lower.includes("invalid")) return "invalid";
  if (lower.includes("readonly") || lower.includes("denied")) return "readonly";
  return "ok";
}

function readIdempotencyKey(options: RequestInit): string | undefined {
  const headers = new Headers(options.headers);
  return headers.get("Idempotency-Key")?.trim() || undefined;
}

export const SHARED_PROTOTYPE_ZONES: readonly Zone[] = [
  {
    id: "zone-example-org",
    name: "example.org",
    status: "active",
    name_servers: ["ns1.example.invalid", "ns2.example.invalid"],
  },
  {
    id: "zone-example-net",
    name: "example.net",
    status: "active",
    name_servers: ["ns1.example.invalid", "ns2.example.invalid"],
  },
  {
    id: "zone-staging-example",
    name: "staging.example.org",
    status: "active",
    name_servers: ["ns1.example.invalid", "ns2.example.invalid"],
  },
  {
    id: "zone-pending-example",
    name: "pending.example.test",
    status: "pending",
    name_servers: ["ns1.example.invalid", "ns2.example.invalid"],
  },
  {
    id: "zone-restricted-example",
    name: "restricted.example.org",
    status: "active",
    name_servers: ["ns1.example.invalid", "ns2.example.invalid"],
  },
];

export function createCloudflare({ scene, getReferences, hasActiveRun }: CreateCloudflareOptions) {
  const zoneMap = new Map<string, Zone>(SHARED_PROTOTYPE_ZONES.map((z) => [z.id, structuredClone(z)]));
  const credentials = new Map<string, StoredCredential>();
  const receipts = new Map<string, Receipt>();
  let seq = 0;

  if (scene !== "empty") {
    const initialVerified = new Date(Date.now() - 2 * 3600_000).toISOString();
    const seed: StoredCredential[] = [
      {
        id: "cf-primary",
        revision: 2,
        name: "Cloudflare 主凭据",
        enabled: true,
        note: "合成示例 · 可见 example.org 与 example.net（已确认写入）",
        verified_at: initialVerified,
        valid: true,
        visible: true,
        writable: true,
        behavior: "ok",
        zoneIds: ["zone-example-org", "zone-example-net"],
      },
      {
        id: "cf-staging",
        revision: 1,
        name: "Cloudflare 预发凭据",
        enabled: true,
        note: "合成示例 · 仅完成只读校验，首次挑战成功后确认写入",
        verified_at: initialVerified,
        valid: true,
        visible: true,
        writable: false,
        behavior: "ok",
        zoneIds: ["zone-staging-example", "zone-pending-example"],
      },
      {
        id: "cf-restricted",
        revision: 1,
        name: "Cloudflare 只读受限凭据",
        enabled: true,
        note: "合成示例 · 只读校验可通过，挑战写入阶段将模拟权限不足",
        verified_at: initialVerified,
        valid: true,
        visible: true,
        writable: false,
        behavior: "readonly",
        zoneIds: ["zone-restricted-example", "zone-example-org"],
      },
    ];
    for (const item of seed) credentials.set(item.id, item);
  }

  function recordReceipt(options: RequestInit, receipt: Receipt) {
    const key = readIdempotencyKey(options);
    if (key) receipts.set(key, structuredClone(receipt));
  }

  function toView(item: StoredCredential): Credential {
    const references = getReferences(item.id);
    return {
      id: item.id,
      revision: item.revision,
      name: item.name,
      enabled: item.enabled,
      note: item.note,
      verified_at: item.verified_at,
      valid: item.valid,
      visible: item.visible,
      writable: item.writable,
      reference_count: references.length,
      references,
    };
  }

  function requireCredential(id: string): StoredCredential {
    const item = credentials.get(id);
    if (!item) throw new ApiError(404, "NOT_FOUND", "当前场景中没有此 Cloudflare 凭据。");
    return item;
  }

  function zonesFor(id: string): Zone[] {
    const item = credentials.get(id);
    if (!item) return [];
    return item.zoneIds
      .map((zoneId) => zoneMap.get(zoneId))
      .filter((z): z is Zone => Boolean(z))
      .map((z) => structuredClone(z));
  }

  function get(id: string): Credential | undefined {
    const item = credentials.get(id);
    return item ? toView(item) : undefined;
  }

  function canRead(id: string): boolean {
    const item = credentials.get(id);
    return Boolean(item && item.enabled && item.behavior !== "invalid");
  }

  function canWriteChallenge(id: string): boolean {
    const item = credentials.get(id);
    if (!item || !item.enabled) return false;
    return item.behavior === "ok";
  }

  function confirmWritable(id: string) {
    const item = credentials.get(id);
    if (!item || !item.enabled || item.behavior !== "ok") return;
    item.valid = true;
    item.visible = true;
    item.writable = true;
    if (!item.verified_at) item.verified_at = nowIso();
  }

  function findZoneById(zoneId: string): Zone | undefined {
    const zone = zoneMap.get(zoneId);
    return zone ? structuredClone(zone) : undefined;
  }

  function getReceipt(key: string): Receipt | undefined {
    return receipts.get(key);
  }

  function handle(
    pathname: string,
    method: string,
    body: Record<string, unknown>,
    searchParams: URLSearchParams,
    options: RequestInit,
  ): Envelope<unknown> {
    const segments = pathname.split("/").filter(Boolean);
    if (segments[0] !== "cloudflare" || segments[1] !== "credentials") unsupported();

    const id = segments[2] ? decodeURIComponent(segments[2]) : "";
    const sub = segments[3] ?? "";

    // GET/POST /cloudflare/credentials
    if (!id) {
      if (method === "GET") {
        const list = Array.from(credentials.values(), toView);
        return { data: list, meta: { total: list.length } };
      }
      if (method === "POST") {
        const name = typeof body.name === "string" ? body.name.trim() : "";
        if (!name) throw new ApiError(400, "VALIDATION_ERROR", "请输入凭据名称。", { field: "name", reason: "required" });
        const token = typeof body.api_token === "string" ? body.api_token.trim() : "";
        if (!token) throw new ApiError(400, "VALIDATION_ERROR", "请输入 API Token。", { field: "api_token", reason: "required" });

        const nextId = "cf-custom-" + ++seq;
        const item: StoredCredential = {
          id: nextId,
          revision: 1,
          name,
          enabled: body.enabled === undefined ? true : Boolean(body.enabled),
          note: typeof body.note === "string" ? body.note.trim() : "",
          verified_at: null,
          valid: false,
          visible: false,
          writable: false,
          behavior: classifyToken(token),
          zoneIds: ["zone-example-org", "zone-example-net"],
        };
        credentials.set(item.id, item);
        const view = toView(item);
        recordReceipt(options, { status: 201, resource_id: item.id, id: item.id });
        return { data: { ...view, resource_id: item.id } };
      }
      unsupported();
    }

    const item = requireCredential(id);

    // GET/PATCH/DELETE /cloudflare/credentials/:id
    if (!sub) {
      if (method === "GET") return { data: toView(item) };
      if (method === "PATCH") {
        const expected = Number(body.revision);
        if (body.revision !== undefined && expected !== item.revision) {
          throw new ApiError(409, "CONFLICT", "配置修订已变化，请刷新后重新操作。", { reason: "revision_changed" });
        }
        if (typeof body.name === "string") {
          const nextName = body.name.trim();
          if (!nextName) throw new ApiError(400, "VALIDATION_ERROR", "请输入凭据名称。", { field: "name", reason: "required" });
          item.name = nextName;
        }
        if (body.enabled !== undefined) item.enabled = Boolean(body.enabled);
        if (typeof body.note === "string") item.note = body.note.trim();
        if (typeof body.api_token === "string" && body.api_token.trim()) {
          // Never retain the raw token; only record synthetic capability behavior and reset writable proof.
          item.behavior = classifyToken(body.api_token.trim());
          item.writable = false;
          item.valid = false;
          item.visible = false;
          item.verified_at = null;
        }
        item.revision++;
        const view = toView(item);
        recordReceipt(options, { status: 200, resource_id: item.id, id: item.id });
        return { data: { ...view, resource_id: item.id } };
      }
      if (method === "DELETE") {
        const rawRev = searchParams.get("revision");
        if (rawRev !== null && Number(rawRev) !== item.revision) {
          throw new ApiError(409, "CONFLICT", "配置修订已变化，请刷新后重新操作。", { reason: "revision_changed" });
        }
        const refs = getReferences(item.id);
        if (refs.length > 0 || hasActiveRun(item.id)) {
          throw new ApiError(409, "CONFLICT", "凭据仍被证书引用或存在未决执行，无法删除。", { reason: "in_use" });
        }
        credentials.delete(item.id);
        recordReceipt(options, { status: 200, resource_id: item.id, id: item.id });
        return { data: { deleted: true } };
      }
      unsupported();
    }

    // POST /cloudflare/credentials/:id/verify (read-only check; never flips writable from false to true)
    if (sub === "verify" && segments.length === 4 && method === "POST") {
      if (body.revision !== undefined && Number(body.revision) !== item.revision) {
        throw new ApiError(409, "CONFLICT", "配置修订已变化，请刷新后重新操作。", { reason: "revision_changed" });
      }
      if (!item.enabled) {
        throw new ApiError(403, "FORBIDDEN", "凭据已停用，无法执行校验。", { reason: "credential_denied" });
      }
      item.verified_at = nowIso();
      if (item.behavior === "invalid") {
        item.valid = false;
        item.visible = false;
        item.writable = false;
        throw new ApiError(403, "FORBIDDEN", "Token 校验失败。", { reason: "credential_denied" });
      }
      item.valid = true;
      item.visible = true;
      const view = toView(item);
      recordReceipt(options, { status: 200, resource_id: item.id, id: item.id });
      return { data: { ...view, resource_id: item.id } };
    }

    // GET /cloudflare/credentials/:id/zones
    if (sub === "zones" && segments.length === 4 && method === "GET") {
      if (!item.enabled || item.behavior === "invalid") {
        throw new ApiError(403, "FORBIDDEN", "凭据已停用或无效，无法读取 Zone。", { reason: "credential_denied" });
      }
      const zones = zonesFor(item.id);
      return { data: zones, meta: { total: zones.length } };
    }

    unsupported();
  }

  return {
    get,
    zonesFor,
    findZoneById,
    canRead,
    canWriteChallenge,
    confirmWritable,
    getReceipt,
    handle,
  };
}

export type PrototypeCloudflare = ReturnType<typeof createCloudflare>;
