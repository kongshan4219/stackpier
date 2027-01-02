import { ApiError, type Envelope } from "./api";
import type {
  Account,
  Binding,
  Certificate,
  Definition,
  Preview,
  Receipt,
  Reference,
  Run,
  Settings,
  Version,
  Zone,
} from "./certificate-common";
import type { SyncTarget } from "./certificate-sync";
import type { PrototypeCloudflare } from "./prototype-cloudflare";
import type { Server, Task } from "./types";

const DAY_MS = 86_400_000;
const MIN_MS = 60_000;
const PREVIEW_TTL_MS = 5 * MIN_MS;
const RUN_DURATION_MS = 400;
const SYNC_DURATION_MS = 400;
const TERMS_URL = "https://letsencrypt.org/documents/LE-SA-v1.5-February-24-2025.pdf";

type StoredAccount = Account & {
  pendingRegisterRunId?: string;
};

type StoredCertificate = Certificate & {
  versions: Version[];
};

type PreviewRecord = {
  action: string;
  targetId: string;
  fingerprint: string;
  expiresAt: number;
};

type PendingRunJob = {
  runId: string;
  startedAt: number;
  durationMs: number;
  finish: () => void;
};

type PendingSyncJob = {
  taskId: string;
  targetId: string;
  certificateId: string;
  versionId: string;
  startedAt: number;
  durationMs: number;
  kind: "sync" | "reconcile";
  finish: () => void;
};

export type CreateCertificatesOptions = {
  servers: Server[];
  tasks: Task[];
  scene: string;
  cloudflare: PrototypeCloudflare;
};

const nowIso = (offsetMs = 0) => new Date(Date.now() + offsetMs).toISOString();

function unsupported(): never {
  throw new ApiError(501, "NOT_SIMULATED", "原型未模拟此操作，未连接真实服务。");
}

function conflict(reason: string, message: string, extra?: Record<string, unknown>): never {
  throw new ApiError(409, "CONFLICT", message, { reason, ...extra });
}

function notFound(message: string): never {
  throw new ApiError(404, "NOT_FOUND", message);
}

function validation(field: string, reason: string, message: string): never {
  throw new ApiError(400, "VALIDATION_ERROR", message, { field, reason });
}

function readIdempotencyKey(options: RequestInit): string | undefined {
  const headers = new Headers(options.headers);
  return headers.get("Idempotency-Key")?.trim() || undefined;
}

function makePaths(directoryName: string): Definition["paths"] {
  const directory = `/opt/stackpier-server/data/cert/${directoryName}`;
  return {
    directory,
    cert: `${directory}/cert.pem`,
    chain: `${directory}/chain.pem`,
    fullchain: `${directory}/fullchain.pem`,
    private_key: `${directory}/privkey.pem`,
  };
}

function makeServerCertDir(server: Server, directoryName: string): string {
  const root = (server.managed_root || "/opt/stackpier").replace(/\/+$/, "");
  return `${root}/cert/${directoryName}`;
}

function sanitizeDirName(raw: string): string {
  return raw
    .trim()
    .toLowerCase()
    .replace(/^\*\./, "")
    .replace(/[^a-z0-9._-]+/g, "-")
    .replace(/^-+|-+$/g, "") || "cert-demo";
}

function normalizeDomains(primary: string, additional: unknown): string[] {
  const cleanPrimary = primary.trim().toLowerCase();
  const list = Array.isArray(additional)
    ? additional.map((d) => String(d).trim().toLowerCase()).filter(Boolean)
    : [];
  const seen = new Set<string>();
  const result: string[] = [];
  for (const d of [cleanPrimary, ...list]) {
    if (!d || seen.has(d)) continue;
    seen.add(d);
    result.push(d);
  }
  return result;
}

function domainMatchesZone(domain: string, zoneName: string): boolean {
  const clean = domain.toLowerCase().replace(/^\*\./, "").replace(/\.$/, "");
  const z = zoneName.toLowerCase().replace(/\.$/, "");
  return clean === z || clean.endsWith("." + z);
}

function makeSyntheticFingerprint(seed: string): string {
  let hash = 2166136261;
  for (let i = 0; i < seed.length; i++) {
    hash ^= seed.charCodeAt(i);
    hash = Math.imul(hash, 16777619) >>> 0;
  }
  const part = hash.toString(16).padStart(8, "0");
  return `proto-sha256-${part}-${seed.replace(/[^a-z0-9]/gi, "").slice(0, 12).toLowerCase()}`;
}

function makeSyntheticSerial(seed: string): string {
  let acc = 0;
  for (let i = 0; i < seed.length; i++) acc = (acc * 131 + seed.charCodeAt(i)) >>> 0;
  return `0xPROTOTYPE${acc.toString(16).toUpperCase().padStart(8, "0")}`;
}

function computeValidity(version: Version | null): string {
  if (!version) return "unpublished";
  const now = Date.now();
  const notBefore = Date.parse(version.not_before);
  const notAfter = Date.parse(version.not_after);
  if (Number.isFinite(notBefore) && notBefore > now) return "not_yet_valid";
  if (!Number.isFinite(notAfter)) return "invalid";
  if (notAfter <= now) return "expired";
  if (notAfter - now <= 15 * DAY_MS) return "expiring";
  return "valid";
}

function computeRenewAt(version: Version | null, renewBeforeDays: number, autoRenew: boolean, source: string): string | null {
  if (!autoRenew || source !== "acme" || !version) return null;
  const notBefore = Date.parse(version.not_before);
  const notAfter = Date.parse(version.not_after);
  if (!Number.isFinite(notAfter)) return null;
  const span = Number.isFinite(notBefore) ? Math.max(0, notAfter - notBefore) : 90 * DAY_MS;
  const lead = Math.min(renewBeforeDays * DAY_MS, Math.floor(span / 3));
  return new Date(notAfter - lead).toISOString();
}

function computeRenewalState(cert: Pick<StoredCertificate, "source" | "auto_renew">): string {
  if (cert.source !== "acme") return "not_applicable";
  return cert.auto_renew ? "enabled" : "paused";
}

function makeSyntheticPem(cert: Certificate, version: Version): string {
  return [
    "# StackPier 交互原型合成公开证书链（非真实 X.509 证书，不含私钥，不可用于生产）",
    `# certificate=${cert.id} name=${cert.name}`,
    `# version=V${version.number} (${version.id}) source=${version.source}`,
    `# domains=${version.domains.join(", ")}`,
    `# issuer=${version.issuer}`,
    `# not_before=${version.not_before} not_after=${version.not_after}`,
    `# fingerprint_sha256=${version.fingerprint_sha256}`,
    "-----BEGIN CERTIFICATE-----",
    "UFJPVE9UWVBFX1NZTlRIRVRJQ19QVUJMSUNfQ0hBSU5fT05MWV9OT1RfQV9SRUFM",
    "X1g1MDlfQ0VSVElGSUNBVEVfTk9SX0FfUFJJVkFURV9LRVlfTU9DS19EQVRBXzY0",
    "-----END CERTIFICATE-----",
    "",
  ].join("\n");
}

function refreshVersionProtections(cert: StoredCertificate, hasPendingRun: boolean) {
  cert.versions.sort((a, b) => b.number - a.number);
  for (let i = 0; i < cert.versions.length; i++) {
    const v = cert.versions[i];
    const reasons: string[] = [];
    if (v.id === cert.current_version_id) reasons.push("current");
    if (i < 3) reasons.push("recent");
    if (hasPendingRun && i === 0 && v.id !== cert.current_version_id) reasons.push("pending_version");
    v.protected_reasons = reasons;
  }
}

function toDefinition(cert: StoredCertificate): Definition {
  return {
    id: cert.id,
    name: cert.name,
    directory_name: cert.directory_name,
    revision: cert.revision,
    source: cert.source,
    primary_domain: cert.primary_domain,
    additional_domains: [...cert.additional_domains],
    key_algorithm: cert.key_algorithm,
    account_id: cert.account_id,
    default_credential_id: cert.default_credential_id,
    dns_bindings: structuredClone(cert.dns_bindings),
    auto_renew: cert.auto_renew,
    renew_before_days: cert.renew_before_days,
    directory_state: cert.directory_state,
    paths: structuredClone(cert.paths),
    current_version: cert.current_version ? structuredClone(cert.current_version) : null,
  };
}

function paginate<T>(items: T[], searchParams: URLSearchParams) {
  const offset = Math.max(0, Number.parseInt(searchParams.get("offset") ?? "0", 10) || 0);
  const limitRaw = searchParams.get("limit");
  const limit = limitRaw !== null ? Math.max(1, Number.parseInt(limitRaw, 10) || 20) : items.length;
  return {
    slice: items.slice(offset, offset + limit),
    total: items.length,
  };
}

function extractCredentialIdsFromCert(cert: StoredCertificate): Set<string> {
  const ids = new Set<string>();
  if (cert.default_credential_id) ids.add(cert.default_credential_id);
  for (const b of cert.dns_bindings) {
    if (b.credential_id) ids.add(b.credential_id);
  }
  return ids;
}

export function createCertificates({ servers, tasks, scene, cloudflare }: CreateCertificatesOptions) {
  const accounts = new Map<string, StoredAccount>();
  const certs = new Map<string, StoredCertificate>();
  const runs = new Map<string, Run>();
  const syncTargets = new Map<string, SyncTarget>();
  const previews = new Map<string, PreviewRecord>();
  const certReceipts = new Map<string, Receipt>();
  const syncReceipts = new Map<string, { status: number; data?: unknown }>();
  const pendingRuns: PendingRunJob[] = [];
  const pendingSyncs: PendingSyncJob[] = [];

  let settings: Settings = {
    check_time: "02:30",
    revision: 1,
    webhook_ids: ["ops-default"],
    available_webhook_ids: ["ops-default", "sec-alert"],
    publish_supported: true,
    reason: "",
  };

  let certSeq = 0;
  let versionSeq = 0;
  let accountSeq = 0;
  let runSeq = 0;
  let syncSeq = 0;
  let taskSeq = 0;
  let previewSeq = 0;

  if (scene !== "empty") {
    const prodAccepted = nowIso(-180 * DAY_MS);
    const stagingAccepted = nowIso(-90 * DAY_MS);
    const seedAccounts: StoredAccount[] = [
      {
        id: "acme-prod",
        name: "Let's Encrypt 正式账户",
        revision: 1,
        status: "active",
        email: "ops@example.org",
        environment: "production",
        terms_url: TERMS_URL,
        terms_accepted_at: prodAccepted,
        reference_count: 0,
        references: [],
      },
      {
        id: "acme-staging",
        name: "Let's Encrypt 测试账户",
        revision: 1,
        status: "active",
        email: "staging@example.org",
        environment: "staging",
        terms_url: TERMS_URL,
        terms_accepted_at: stagingAccepted,
        reference_count: 0,
        references: [],
      },
      {
        id: "acme-unused",
        name: "备用测试账户（未引用）",
        revision: 1,
        status: "active",
        email: "unused@example.org",
        environment: "staging",
        terms_url: TERMS_URL,
        terms_accepted_at: stagingAccepted,
        reference_count: 0,
        references: [],
      },
    ];
    for (const acc of seedAccounts) accounts.set(acc.id, acc);

    // 1. cert-edge-gateway: valid ACME cert with 4 versions (V1 cleanable) & 2 sync targets (edge synced, build failed).
    const edgeV4: Version = {
      id: "ver-edge-4",
      number: 4,
      source: "acme",
      domains: ["edge.example.org", "*.edge.example.org"],
      issuer: "Prototype CA (Synthetic)",
      serial: makeSyntheticSerial("edge-v4"),
      fingerprint_sha256: makeSyntheticFingerprint("edge-v4"),
      key_algorithm: "ec_p256",
      not_before: nowIso(-18 * DAY_MS),
      not_after: nowIso(72 * DAY_MS),
      created_at: nowIso(-18 * DAY_MS),
      can_restore: true,
      protected_reasons: ["current", "recent"],
    };
    const edgeV3: Version = {
      id: "ver-edge-3",
      number: 3,
      source: "acme",
      domains: ["edge.example.org", "*.edge.example.org"],
      issuer: "Prototype CA (Synthetic)",
      serial: makeSyntheticSerial("edge-v3"),
      fingerprint_sha256: makeSyntheticFingerprint("edge-v3"),
      key_algorithm: "ec_p256",
      not_before: nowIso(-48 * DAY_MS),
      not_after: nowIso(42 * DAY_MS),
      created_at: nowIso(-48 * DAY_MS),
      can_restore: true,
      protected_reasons: ["recent"],
    };
    const edgeV2: Version = {
      id: "ver-edge-2",
      number: 2,
      source: "import",
      domains: ["edge.example.org", "*.edge.example.org"],
      issuer: "Imported Synthetic CA",
      serial: makeSyntheticSerial("edge-v2"),
      fingerprint_sha256: makeSyntheticFingerprint("edge-v2"),
      key_algorithm: "rsa_2048",
      not_before: nowIso(-75 * DAY_MS),
      not_after: nowIso(15 * DAY_MS),
      created_at: nowIso(-75 * DAY_MS),
      can_restore: true,
      protected_reasons: ["recent"],
    };
    const edgeV1: Version = {
      id: "ver-edge-1",
      number: 1,
      source: "acme",
      domains: ["edge.example.org"],
      issuer: "Prototype CA (Synthetic)",
      serial: makeSyntheticSerial("edge-v1"),
      fingerprint_sha256: makeSyntheticFingerprint("edge-v1"),
      key_algorithm: "ec_p256",
      not_before: nowIso(-180 * DAY_MS),
      not_after: nowIso(-90 * DAY_MS),
      created_at: nowIso(-180 * DAY_MS),
      can_restore: false,
      protected_reasons: [],
    };
    const edgeRun: Run = {
      id: "run-edge-renew-ok",
      revision: 2,
      action: "renew",
      trigger: "scheduled",
      status: "succeeded",
      stage: "cleanup",
      certificate_id: "cert-edge-gateway",
      account_id: "acme-prod",
      parent_run_id: null,
      before_version_id: "ver-edge-3",
      after_version_id: "ver-edge-4",
      started_at: nowIso(-18 * DAY_MS),
      ended_at: nowIso(-18 * DAY_MS + 45_000),
      reason: "",
      retryable_stages: [],
      stages: [
        { stage: "preflight", status: "succeeded" },
        { stage: "order", status: "succeeded" },
        { stage: "dns", domain: "edge.example.org", status: "succeeded" },
        { stage: "dns", domain: "*.edge.example.org", status: "succeeded" },
        { stage: "validation", status: "succeeded" },
        { stage: "issuance", status: "succeeded" },
        { stage: "publish", status: "succeeded" },
        { stage: "cleanup", domain: "edge.example.org", status: "succeeded" },
        { stage: "cleanup", domain: "*.edge.example.org", status: "succeeded" },
      ],
      cleanup_state: "completed",
      notification_state: "sent",
      next_retry_at: null,
    };
    runs.set(edgeRun.id, edgeRun);

    certs.set("cert-edge-gateway", {
      id: "cert-edge-gateway",
      name: "边缘网关主证书",
      directory_name: "edge.example.org",
      revision: 4,
      source: "acme",
      primary_domain: "edge.example.org",
      additional_domains: ["*.edge.example.org"],
      key_algorithm: "ec_p256",
      account_id: "acme-prod",
      default_credential_id: "cf-primary",
      dns_bindings: [
        {
          zone_id: "zone-example-org",
          zone_name: "example.org",
          credential_id: "cf-primary",
          domains: ["edge.example.org", "*.edge.example.org"],
        },
      ],
      auto_renew: true,
      renew_before_days: 15,
      directory_state: "consistent",
      paths: makePaths("edge.example.org"),
      current_version_id: edgeV4.id,
      current_version: edgeV4,
      versions: [edgeV4, edgeV3, edgeV2, edgeV1],
      validity: "valid",
      not_after: edgeV4.not_after,
      renewal_state: "enabled",
      cleanup_state: "completed",
      reason: "",
      needs_attention: false,
      last_run_id: edgeRun.id,
      last_run: edgeRun,
      next_check_at: nowIso(12 * 3600_000),
      renew_at: computeRenewAt(edgeV4, 15, true, "acme"),
    });

    // 2. cert-api-expiring: expiring ACME cert with partial failure (cleanup failed) & edge needs_review sync target.
    const apiV2: Version = {
      id: "ver-api-2",
      number: 2,
      source: "acme",
      domains: ["api.example.net", "admin.staging.example.org"],
      issuer: "Prototype CA (Synthetic)",
      serial: makeSyntheticSerial("api-v2"),
      fingerprint_sha256: makeSyntheticFingerprint("api-v2"),
      key_algorithm: "rsa_2048",
      not_before: nowIso(-82 * DAY_MS),
      not_after: nowIso(8 * DAY_MS),
      created_at: nowIso(-82 * DAY_MS),
      can_restore: true,
      protected_reasons: ["current", "recent"],
    };
    const apiV1: Version = {
      id: "ver-api-1",
      number: 1,
      source: "acme",
      domains: ["api.example.net", "admin.staging.example.org"],
      issuer: "Prototype CA (Synthetic)",
      serial: makeSyntheticSerial("api-v1"),
      fingerprint_sha256: makeSyntheticFingerprint("api-v1"),
      key_algorithm: "rsa_2048",
      not_before: nowIso(-65 * DAY_MS),
      not_after: nowIso(25 * DAY_MS),
      created_at: nowIso(-65 * DAY_MS),
      can_restore: true,
      protected_reasons: ["recent"],
    };
    const apiRun: Run = {
      id: "run-api-partial",
      revision: 3,
      action: "issue",
      trigger: "manual",
      status: "failed",
      stage: "cleanup",
      certificate_id: "cert-api-expiring",
      account_id: "acme-prod",
      parent_run_id: null,
      before_version_id: "ver-api-1",
      after_version_id: "ver-api-2",
      started_at: nowIso(-3 * 3600_000),
      ended_at: nowIso(-3 * 3600_000 + 62_000),
      reason: "cleanup_failed",
      retryable_stages: ["cleanup"],
      stages: [
        { stage: "preflight", status: "succeeded" },
        { stage: "order", status: "succeeded" },
        { stage: "dns", domain: "api.example.net", status: "succeeded" },
        { stage: "dns", domain: "admin.staging.example.org", status: "succeeded" },
        { stage: "validation", status: "succeeded" },
        { stage: "issuance", status: "succeeded" },
        { stage: "publish", status: "succeeded" },
        { stage: "cleanup", domain: "api.example.net", status: "succeeded" },
        { stage: "cleanup", domain: "admin.staging.example.org", status: "failed" },
      ],
      cleanup_state: "failed",
      notification_state: "sent",
      next_retry_at: nowIso(20 * MIN_MS),
    };
    runs.set(apiRun.id, apiRun);

    certs.set("cert-api-expiring", {
      id: "cert-api-expiring",
      name: "开放接口证书",
      directory_name: "api.example.net",
      revision: 3,
      source: "acme",
      primary_domain: "api.example.net",
      additional_domains: ["admin.staging.example.org"],
      key_algorithm: "rsa_2048",
      account_id: "acme-prod",
      default_credential_id: "cf-primary",
      dns_bindings: [
        {
          zone_id: "zone-example-net",
          zone_name: "example.net",
          credential_id: "cf-primary",
          domains: ["api.example.net"],
        },
        {
          zone_id: "zone-staging-example",
          zone_name: "staging.example.org",
          credential_id: "cf-staging",
          domains: ["admin.staging.example.org"],
        },
      ],
      auto_renew: true,
      renew_before_days: 15,
      directory_state: "consistent",
      paths: makePaths("api.example.net"),
      current_version_id: apiV2.id,
      current_version: apiV2,
      versions: [apiV2, apiV1],
      validity: "expiring",
      not_after: apiV2.not_after,
      renewal_state: "enabled",
      cleanup_state: "failed",
      reason: "cleanup_failed",
      needs_attention: true,
      last_run_id: apiRun.id,
      last_run: apiRun,
      next_check_at: nowIso(6 * 3600_000),
      renew_at: computeRenewAt(apiV2, 15, true, "acme"),
    });

    // 3. cert-manual-import: valid imported cert without sync targets.
    const importV2: Version = {
      id: "ver-import-2",
      number: 2,
      source: "import",
      domains: ["console.example.org"],
      issuer: "Imported Synthetic CA",
      serial: makeSyntheticSerial("import-v2"),
      fingerprint_sha256: makeSyntheticFingerprint("import-v2"),
      key_algorithm: "ec_p256",
      not_before: nowIso(-10 * DAY_MS),
      not_after: nowIso(120 * DAY_MS),
      created_at: nowIso(-10 * DAY_MS),
      can_restore: true,
      protected_reasons: ["current", "recent"],
    };
    const importV1: Version = {
      id: "ver-import-1",
      number: 1,
      source: "import",
      domains: ["console.example.org"],
      issuer: "Imported Synthetic CA",
      serial: makeSyntheticSerial("import-v1"),
      fingerprint_sha256: makeSyntheticFingerprint("import-v1"),
      key_algorithm: "ec_p256",
      not_before: nowIso(-40 * DAY_MS),
      not_after: nowIso(60 * DAY_MS),
      created_at: nowIso(-40 * DAY_MS),
      can_restore: true,
      protected_reasons: ["recent"],
    };
    const importRun: Run = {
      id: "run-import-ok",
      revision: 1,
      action: "import",
      trigger: "manual",
      status: "succeeded",
      stage: "publish",
      certificate_id: "cert-manual-import",
      account_id: null,
      parent_run_id: null,
      before_version_id: "ver-import-1",
      after_version_id: "ver-import-2",
      started_at: nowIso(-10 * DAY_MS),
      ended_at: nowIso(-10 * DAY_MS + 3_000),
      reason: "",
      retryable_stages: [],
      stages: [
        { stage: "validate", status: "succeeded" },
        { stage: "publish", status: "succeeded" },
      ],
      cleanup_state: "not_applicable",
      notification_state: "not_required",
      next_retry_at: null,
    };
    runs.set(importRun.id, importRun);

    certs.set("cert-manual-import", {
      id: "cert-manual-import",
      name: "内部管理证书（手动导入）",
      directory_name: "console.example.org",
      revision: 2,
      source: "import",
      primary_domain: "console.example.org",
      additional_domains: [],
      key_algorithm: "ec_p256",
      account_id: null,
      default_credential_id: null,
      dns_bindings: [],
      auto_renew: false,
      renew_before_days: 15,
      directory_state: "consistent",
      paths: makePaths("console.example.org"),
      current_version_id: importV2.id,
      current_version: importV2,
      versions: [importV2, importV1],
      validity: "valid",
      not_after: importV2.not_after,
      renewal_state: "not_applicable",
      cleanup_state: "not_applicable",
      reason: "",
      needs_attention: false,
      last_run_id: importRun.id,
      last_run: importRun,
      next_check_at: nowIso(24 * 3600_000),
      renew_at: null,
    });

    // 4. cert-review-pending: expired cert with needs_review run (blocks deletion with operation_pending).
    const payV1: Version = {
      id: "ver-pay-1",
      number: 1,
      source: "acme",
      domains: ["pay.example.org"],
      issuer: "Prototype CA (Staging)",
      serial: makeSyntheticSerial("pay-v1"),
      fingerprint_sha256: makeSyntheticFingerprint("pay-v1"),
      key_algorithm: "ec_p256",
      not_before: nowIso(-93 * DAY_MS),
      not_after: nowIso(-3 * DAY_MS),
      created_at: nowIso(-93 * DAY_MS),
      can_restore: false,
      protected_reasons: ["current", "recent"],
    };
    const payRun: Run = {
      id: "run-pay-review",
      revision: 2,
      action: "renew",
      trigger: "automatic",
      status: "needs_review",
      stage: "order",
      certificate_id: "cert-review-pending",
      account_id: "acme-staging",
      parent_run_id: null,
      before_version_id: "ver-pay-1",
      after_version_id: null,
      started_at: nowIso(-2 * 3600_000),
      ended_at: nowIso(-2 * 3600_000 + 18_000),
      reason: "outcome_unknown",
      retryable_stages: [],
      stages: [
        { stage: "preflight", status: "succeeded" },
        { stage: "order", status: "needs_review" },
      ],
      cleanup_state: "pending",
      notification_state: "sent",
      next_retry_at: null,
    };
    runs.set(payRun.id, payRun);

    certs.set("cert-review-pending", {
      id: "cert-review-pending",
      name: "支付回调证书",
      directory_name: "pay.example.org",
      revision: 2,
      source: "acme",
      primary_domain: "pay.example.org",
      additional_domains: [],
      key_algorithm: "ec_p256",
      account_id: "acme-staging",
      default_credential_id: "cf-primary",
      dns_bindings: [
        {
          zone_id: "zone-example-org",
          zone_name: "example.org",
          credential_id: "cf-primary",
          domains: ["pay.example.org"],
        },
      ],
      auto_renew: false,
      renew_before_days: 15,
      directory_state: "mismatch",
      paths: makePaths("pay.example.org"),
      current_version_id: payV1.id,
      current_version: payV1,
      versions: [payV1],
      validity: "expired",
      not_after: payV1.not_after,
      renewal_state: "paused",
      cleanup_state: "pending",
      reason: "outcome_unknown",
      needs_attention: true,
      last_run_id: payRun.id,
      last_run: payRun,
      next_check_at: nowIso(3600_000),
      renew_at: null,
    });

    // Seed certificate sync targets ONLY on edge and build (never application, backup, or staging).
    const edgeSrv = servers.find((s) => s.id === "edge");
    const buildSrv = servers.find((s) => s.id === "build");

    const seedHistoricalTask = (
      id: string,
      target: SyncTarget,
      status: "succeeded" | "failed",
      minutesAgo: number,
      beforeVersionId: string | null,
      result: string,
      reason: string | null,
      output: string,
    ) => {
      const createdAt = nowIso(-minutesAgo * MIN_MS);
      const finishedAt = nowIso(-minutesAgo * MIN_MS + 4_000);
      tasks.push({
        id,
        action: "certificate_sync",
        status,
        server_id: target.server_id,
        workload_id: null,
        payload_json: {
          certificate_id: target.certificate_id,
          certificate_name: target.certificate_name,
          server_name: target.server_name,
          directory: target.directory,
          trigger: "publish",
          version_id: target.current_version_id,
        },
        output,
        error_code: status === "failed" ? (reason === "outcome_unknown" ? "OUTCOME_UNKNOWN" : "TRANSFER_FAILED") : "",
        error_message: status === "failed" ? (reason === "outcome_unknown" ? "远端切换回执丢失，请执行只读核实。" : "目标机文件传输中断（合成示例）。") : "",
        created_at: createdAt,
        started_at: createdAt,
        finished_at: finishedAt,
        certificate_sync: {
          target_id: target.id,
          certificate_id: target.certificate_id,
          certificate_name: target.certificate_name,
          server_id: target.server_id,
          server_name: target.server_name,
          directory: target.directory,
          trigger: "publish",
          version_id: target.current_version_id,
          before_version_id: beforeVersionId,
          verified_version_id: target.verified_version_id,
          retry_of: null,
          stage: status === "succeeded" ? "readback" : reason === "outcome_unknown" ? "switch" : "transfer",
          result,
          reason,
          notification_state: status === "succeeded" ? "not_required" : "sent",
        },
      });
    };

    if (edgeSrv) {
      const tEdgeMain: SyncTarget = {
        id: "sync-edge-main",
        revision: 2,
        certificate_id: "cert-edge-gateway",
        certificate_name: "边缘网关主证书",
        server_id: edgeSrv.id,
        server_name: edgeSrv.name,
        directory: makeServerCertDir(edgeSrv, "edge.example.org"),
        auto_sync: true,
        current_version_id: edgeV4.id,
        not_after: edgeV4.not_after,
        verified_version_id: edgeV4.id,
        verified_at: nowIso(-45 * MIN_MS),
        state: "synced",
        last_task_id: "task-cert-sync-1",
        last_attempt_at: nowIso(-45 * MIN_MS),
        reason: null,
      };
      syncTargets.set(tEdgeMain.id, tEdgeMain);
      seedHistoricalTask(
        "task-cert-sync-1",
        tEdgeMain,
        "succeeded",
        45,
        edgeV3.id,
        "synced",
        null,
        "[prototype] 四份文件校验与回读核验通过，未重载任何服务。",
      );

      const tEdgeReview: SyncTarget = {
        id: "sync-edge-review",
        revision: 3,
        certificate_id: "cert-api-expiring",
        certificate_name: "开放接口证书",
        server_id: edgeSrv.id,
        server_name: edgeSrv.name,
        directory: makeServerCertDir(edgeSrv, "api.example.net"),
        auto_sync: true,
        current_version_id: apiV2.id,
        not_after: apiV2.not_after,
        verified_version_id: null,
        verified_at: null,
        state: "needs_review",
        last_task_id: "task-cert-sync-3",
        last_attempt_at: nowIso(-95 * MIN_MS),
        reason: "outcome_unknown",
      };
      syncTargets.set(tEdgeReview.id, tEdgeReview);
      seedHistoricalTask(
        "task-cert-sync-3",
        tEdgeReview,
        "failed",
        95,
        apiV1.id,
        "needs_review",
        "outcome_unknown",
        "[prototype] 远端切换期间连接中断，需先执行只读核实。",
      );
    }

    if (buildSrv) {
      const tBuildFail: SyncTarget = {
        id: "sync-build-fail",
        revision: 2,
        certificate_id: "cert-edge-gateway",
        certificate_name: "边缘网关主证书",
        server_id: buildSrv.id,
        server_name: buildSrv.name,
        directory: makeServerCertDir(buildSrv, "edge.example.org"),
        auto_sync: true,
        current_version_id: edgeV4.id,
        not_after: edgeV4.not_after,
        verified_version_id: edgeV3.id,
        verified_at: nowIso(-2 * DAY_MS),
        state: "failed",
        last_task_id: "task-cert-sync-2",
        last_attempt_at: nowIso(-70 * MIN_MS),
        reason: "transfer_failed",
      };
      syncTargets.set(tBuildFail.id, tBuildFail);
      seedHistoricalTask(
        "task-cert-sync-2",
        tBuildFail,
        "failed",
        70,
        edgeV3.id,
        "failed",
        "transfer_failed",
        "[prototype] SFTP 传输暂存目录失败，原版本仍保留。",
      );
    }
  }

  function recordCertReceipt(options: RequestInit, receipt: Receipt) {
    const key = readIdempotencyKey(options);
    if (key) certReceipts.set(key, structuredClone(receipt));
  }

  function recordSyncReceipt(options: RequestInit, status: number, data: unknown) {
    const key = readIdempotencyKey(options);
    if (key) syncReceipts.set(key, { status, data: structuredClone(data) });
  }

  function getReferencesForAccount(accountId: string): Reference[] {
    return Array.from(certs.values())
      .filter((c) => c.account_id === accountId)
      .map((c) => ({ id: c.id, name: c.name }));
  }

  function getReferencesForCredential(credentialId: string): Reference[] {
    return Array.from(certs.values())
      .filter((c) => extractCredentialIdsFromCert(c).has(credentialId))
      .map((c) => ({ id: c.id, name: c.name }));
  }

  function hasActiveRunForAccount(accountId: string): boolean {
    return Array.from(runs.values()).some(
      (r) =>
        r.account_id === accountId &&
        (r.status === "running" || r.status === "pending" || r.status === "needs_review"),
    );
  }

  function hasActiveRunForCredential(credentialId: string): boolean {
    for (const r of runs.values()) {
      if (r.status !== "running" && r.status !== "pending" && r.status !== "needs_review") continue;
      if (!r.certificate_id) continue;
      const cert = certs.get(r.certificate_id);
      if (cert && extractCredentialIdsFromCert(cert).has(credentialId)) return true;
    }
    return false;
  }

  function hasPendingCertRun(certId: string): boolean {
    return Array.from(runs.values()).some(
      (r) =>
        r.certificate_id === certId &&
        (r.status === "running" || r.status === "pending" || r.status === "needs_review"),
    );
  }

  function syncAccountView(acc: StoredAccount): Account {
    const refs = getReferencesForAccount(acc.id);
    const { pendingRegisterRunId: _unused, ...rest } = acc;
    return {
      ...rest,
      reference_count: refs.length,
      references: refs,
    };
  }

  function syncCertDerived(cert: StoredCertificate): Certificate {
    const current = cert.current_version_id
      ? cert.versions.find((v) => v.id === cert.current_version_id) ?? null
      : null;
    cert.current_version = current;
    cert.not_after = current?.not_after ?? null;
    cert.validity = computeValidity(current);
    cert.renewal_state = computeRenewalState(cert);
    cert.renew_at = computeRenewAt(current, cert.renew_before_days, cert.auto_renew, cert.source);
    refreshVersionProtections(cert, hasPendingCertRun(cert.id));
    if (cert.last_run_id) {
      const latest = runs.get(cert.last_run_id) ?? null;
      cert.last_run = latest ? structuredClone(latest) : null;
    } else {
      cert.last_run = null;
    }
    const { versions: _versions, ...rest } = cert;
    return structuredClone(rest);
  }

  function requireAccount(id: string): StoredAccount {
    const acc = accounts.get(id);
    if (!acc) notFound("当前场景中没有此 ACME 账户。");
    return acc;
  }

  function requireCert(id: string): StoredCertificate {
    const cert = certs.get(id);
    if (!cert) notFound("当前场景中没有此证书。");
    return cert;
  }

  function requireRun(id: string): Run {
    const run = runs.get(id);
    if (!run) notFound("当前场景中没有此执行记录。");
    return run;
  }

  function requireTarget(certId: string, targetId: string): SyncTarget {
    const target = syncTargets.get(targetId);
    if (!target || target.certificate_id !== certId) notFound("当前场景中没有此服务器同步关系。");
    return target;
  }

  function serverById(serverId: string): Server | undefined {
    return servers.find((s) => s.id === serverId);
  }

  function refreshTargetView(target: SyncTarget): SyncTarget | undefined {
    const server = serverById(target.server_id);
    const cert = certs.get(target.certificate_id);
    if (!server || !cert) return undefined;
    target.server_name = server.name;
    target.certificate_name = cert.name;
    target.current_version_id = cert.current_version_id;
    target.not_after = cert.not_after;
    return structuredClone(target);
  }

  function syncTargetsForCert(certId: string): SyncTarget[] {
    const out: SyncTarget[] = [];
    for (const target of syncTargets.values()) {
      if (target.certificate_id !== certId) continue;
      const view = refreshTargetView(target);
      if (view) out.push(view);
    }
    return out;
  }

  function syncTargetsForServer(serverId: string): SyncTarget[] {
    const out: SyncTarget[] = [];
    for (const target of syncTargets.values()) {
      if (target.server_id !== serverId) continue;
      const view = refreshTargetView(target);
      if (view) out.push(view);
    }
    return out;
  }

  function createPreview(action: string, targetId: string, fingerprint: string, payload: Omit<Preview, "expires_at" | "confirm_token">): Preview {
    const expiresAt = Date.now() + PREVIEW_TTL_MS;
    const expires_at = new Date(expiresAt).toISOString();
    if (payload.blockers.length > 0) {
      return { ...payload, expires_at };
    }
    const token = "cert-tok-" + ++previewSeq;
    previews.set(token, { action, targetId, fingerprint, expiresAt });
    return { ...payload, expires_at, confirm_token: token };
  }

  function consumePreview(token: unknown, action: string, targetId: string, fingerprint: string) {
    if (typeof token !== "string" || !token) {
      conflict("preview_changed", "请先预览操作范围后再确认。");
    }
    const record = previews.get(token);
    if (!record) conflict("preview_changed", "预览已失效或不存在，请重新预览。");
    if (record.expiresAt <= Date.now()) {
      previews.delete(token);
      conflict("preview_expired", "预览已过期，请重新预览。");
    }
    if (record.action !== action || record.targetId !== targetId || record.fingerprint !== fingerprint) {
      conflict("preview_changed", "范围变化，请重新预览。");
    }
    previews.delete(token);
  }

  function createRun(fields: Partial<Run> & { action: string; trigger: string; status: string; stage: string }): Run {
    const id = "run-" + ++runSeq;
    const run: Run = {
      id,
      revision: 1,
      certificate_id: null,
      account_id: null,
      parent_run_id: null,
      before_version_id: null,
      after_version_id: null,
      started_at: nowIso(),
      ended_at: fields.status === "running" || fields.status === "pending" ? null : nowIso(),
      reason: "",
      retryable_stages: [],
      stages: [],
      cleanup_state: "not_required",
      notification_state: "not_required",
      next_retry_at: null,
      ...fields,
    };
    runs.set(run.id, run);
    return run;
  }

  function scheduleRun(run: Run, finish: () => void, durationMs = RUN_DURATION_MS) {
    pendingRuns.push({
      runId: run.id,
      startedAt: Date.now(),
      durationMs,
      finish,
    });
  }

  function createVersionForCert(
    cert: StoredCertificate,
    source: string,
    domains: string[],
    keyAlgorithm: string,
    options?: { issuer?: string; daysValid?: number },
  ): Version {
    const nextNumber = cert.versions.reduce((max, v) => Math.max(max, v.number), 0) + 1;
    const id = `ver-${cert.id}-${++versionSeq}`;
    const daysValid = options?.daysValid ?? 90;
    const issuer = options?.issuer ?? (source === "import" ? "Imported Synthetic CA" : "Prototype CA (Synthetic)");
    const createdAt = nowIso();
    const version: Version = {
      id,
      number: nextNumber,
      source,
      domains: [...domains],
      issuer,
      serial: makeSyntheticSerial(`${cert.id}-${nextNumber}-${versionSeq}`),
      fingerprint_sha256: makeSyntheticFingerprint(`${cert.id}-${nextNumber}-${versionSeq}`),
      key_algorithm: keyAlgorithm,
      not_before: createdAt,
      not_after: nowIso(daysValid * DAY_MS),
      created_at: createdAt,
      can_restore: true,
      protected_reasons: [],
    };
    cert.versions.unshift(version);
    cert.current_version_id = version.id;
    cert.current_version = version;
    cert.directory_state = "consistent";
    cert.not_after = version.not_after;
    cert.validity = computeValidity(version);
    cert.renew_at = computeRenewAt(version, cert.renew_before_days, cert.auto_renew, cert.source);
    refreshVersionProtections(cert, hasPendingCertRun(cert.id));
    return version;
  }

  function startSyncTask(
    target: SyncTarget,
    cert: StoredCertificate,
    trigger: "publish" | "manual" | "retry" | "reconcile",
    retryOf: string | null = null,
  ): string {
    const server = serverById(target.server_id);
    if (!server) notFound("目标服务器不存在。");
    const versionId = cert.current_version_id;
    const beforeVersionId = target.verified_version_id;
    const taskId = `task-cert-sync-${10 + ++taskSeq}`;
    const createdAt = nowIso();
    const isReconcile = trigger === "reconcile";

    const task: Task = {
      id: taskId,
      action: "certificate_sync",
      status: "running",
      server_id: server.id,
      workload_id: null,
      payload_json: {
        certificate_id: cert.id,
        certificate_name: cert.name,
        server_name: server.name,
        directory: target.directory,
        trigger,
        version_id: versionId,
      },
      output: isReconcile
        ? `[prototype] 正在只读核实 ${server.name}:${target.directory} …`
        : `[prototype] 正在向 ${server.name}:${target.directory} 同步版本 ${versionId ?? "—"} …`,
      error_code: "",
      error_message: "",
      created_at: createdAt,
      started_at: createdAt,
      finished_at: null,
      certificate_sync: {
        target_id: target.id,
        certificate_id: cert.id,
        certificate_name: cert.name,
        server_id: server.id,
        server_name: server.name,
        directory: target.directory,
        trigger,
        version_id: versionId,
        before_version_id: beforeVersionId,
        verified_version_id: target.verified_version_id,
        retry_of: retryOf,
        stage: isReconcile ? "readback" : "transfer",
        result: isReconcile ? "needs_review" : "syncing",
        reason: null,
        notification_state: "not_required",
      },
    };
    tasks.unshift(task);

    target.revision++;
    target.last_task_id = taskId;
    target.last_attempt_at = createdAt;
    // Keep target in needs_review throughout a read-only reconcile check.
    if (!isReconcile) {
      target.state = "syncing";
      target.reason = null;
    }

    pendingSyncs.push({
      taskId,
      targetId: target.id,
      certificateId: cert.id,
      versionId: versionId ?? "",
      startedAt: Date.now(),
      durationMs: SYNC_DURATION_MS,
      kind: isReconcile ? "reconcile" : "sync",
      finish: () => {
        const liveTarget = syncTargets.get(target.id);
        const liveServer = serverById(target.server_id);
        const liveCert = certs.get(target.certificate_id);
        const finishedAt = nowIso();
        task.finished_at = finishedAt;

        if (!liveTarget || !liveServer || !liveCert) {
          task.status = "failed";
          task.error_code = "NOT_FOUND";
          task.error_message = "同步目标或证书已移除。";
          return;
        }

        const offline = liveServer.status === "offline";
        if (isReconcile) {
          if (offline) {
            task.status = "failed";
            task.error_code = "SSH_CONNECT_FAILED";
            task.error_message = "目标服务器离线，无法完成只读核实。";
            task.output = "[prototype] 只读核实失败：目标机离线。";
            if (task.certificate_sync) {
              task.certificate_sync.result = "needs_review";
              task.certificate_sync.reason = "server_offline";
            }
            liveTarget.state = "needs_review";
            liveTarget.reason = "server_offline";
            liveTarget.revision++;
            return;
          }
          task.status = "succeeded";
          task.output = "[prototype] 只读核实完成：目标机四份文件哈希与当前版本一致。";
          if (task.certificate_sync) {
            task.certificate_sync.stage = "readback";
            task.certificate_sync.result = "synced";
            task.certificate_sync.verified_version_id = liveCert.current_version_id;
            task.certificate_sync.reason = null;
          }
          liveTarget.state = "synced";
          liveTarget.verified_version_id = liveCert.current_version_id;
          liveTarget.verified_at = finishedAt;
          liveTarget.reason = null;
          liveTarget.revision++;
          return;
        }

        if (offline) {
          task.status = "failed";
          task.error_code = "SSH_CONNECT_FAILED";
          task.error_message = "目标服务器离线或连接超时。";
          task.output = "[prototype] 同步失败：无法连接目标服务器。";
          if (task.certificate_sync) {
            task.certificate_sync.stage = "transfer";
            task.certificate_sync.result = "failed";
            task.certificate_sync.reason = "server_offline";
            task.certificate_sync.notification_state = "sent";
          }
          liveTarget.state = "failed";
          liveTarget.reason = "server_offline";
          liveTarget.revision++;
          return;
        }

        if (scene === "failed") {
          task.status = "failed";
          task.error_code = "VERIFICATION_FAILED";
          task.error_message = "目标机文件或权限核验未通过（模拟失败场景）。";
          task.output = "[prototype] 远端校验失败：未切换活动目录。";
          if (task.certificate_sync) {
            task.certificate_sync.stage = "verify";
            task.certificate_sync.result = "failed";
            task.certificate_sync.reason = "verification_failed";
            task.certificate_sync.notification_state = "sent";
          }
          liveTarget.state = "failed";
          liveTarget.reason = "verification_failed";
          liveTarget.revision++;
          return;
        }

        if (scene === "review") {
          task.status = "failed";
          task.error_code = "OUTCOME_UNKNOWN";
          task.error_message = "远端目录切换回执丢失，请执行只读核实。";
          task.output = "[prototype] 切换阶段连接中断，目标机状态待核实。";
          if (task.certificate_sync) {
            task.certificate_sync.stage = "switch";
            task.certificate_sync.result = "needs_review";
            task.certificate_sync.reason = "outcome_unknown";
            task.certificate_sync.notification_state = "sent";
          }
          liveTarget.state = "needs_review";
          liveTarget.reason = "outcome_unknown";
          liveTarget.revision++;
          return;
        }

        task.status = "succeeded";
        task.output = "[prototype] 传输、校验、切换与回读核验完成（未操作目标服务）。";
        if (task.certificate_sync) {
          task.certificate_sync.stage = "readback";
          task.certificate_sync.result = "synced";
          task.certificate_sync.verified_version_id = versionId;
          task.certificate_sync.reason = null;
        }
        liveTarget.state = "synced";
        liveTarget.verified_version_id = versionId;
        liveTarget.verified_at = finishedAt;
        liveTarget.reason = null;
        liveTarget.revision++;
      },
    });
    return taskId;
  }

  function triggerAutoSyncForCert(cert: StoredCertificate) {
    if (!cert.current_version_id) return;
    for (const target of syncTargets.values()) {
      if (target.certificate_id !== cert.id || !target.auto_sync) continue;
      if (target.state === "syncing" || target.state === "needs_review") continue;
      if (!serverById(target.server_id)) continue;
      startSyncTask(target, cert, "publish");
    }
  }

  function resolveDnsBindings(
    domains: string[],
    defaultCredentialId: string,
    rawOverrides: unknown,
  ): { bindings: Binding[]; blockers: string[]; warnings: string[] } {
    const blockers: string[] = [];
    const warnings: string[] = [];
    const defaultCred = cloudflare.get(defaultCredentialId);
    if (!defaultCred || !defaultCred.enabled) {
      blockers.push("credential_denied");
      return { bindings: [], blockers, warnings };
    }
    const defaultZones = cloudflare.zonesFor(defaultCredentialId);
    const overrides = Array.isArray(rawOverrides)
      ? rawOverrides.map((entry) => {
          const item = (entry && typeof entry === "object" ? entry : {}) as Record<string, unknown>;
          return {
            zone_id: String(item.zone_id ?? "").trim(),
            credential_id: String(item.credential_id ?? "").trim(),
          };
        }).filter((o) => o.zone_id && o.credential_id)
      : [];

    const zoneBuckets = new Map<string, { zone: Zone; credentialId: string; domains: string[] }>();

    for (const domain of domains) {
      // Match explicit override zones first.
      let matched: { zone: Zone; credentialId: string } | undefined;
      for (const ov of overrides) {
        const cred = cloudflare.get(ov.credential_id);
        if (!cred || !cred.enabled) {
          if (!blockers.includes("credential_denied")) blockers.push("credential_denied");
          continue;
        }
        const z = cloudflare.zonesFor(ov.credential_id).find((item) => item.id === ov.zone_id);
        if (z && z.status === "active" && domainMatchesZone(domain, z.name)) {
          matched = { zone: z, credentialId: ov.credential_id };
          break;
        }
      }
      if (!matched) {
        const candidates = defaultZones
          .filter((z) => z.status === "active" && domainMatchesZone(domain, z.name))
          .sort((a, b) => b.name.length - a.name.length);
        if (candidates[0]) {
          matched = { zone: candidates[0], credentialId: defaultCredentialId };
        }
      }
      if (!matched) {
        if (!blockers.includes("zone_mismatch")) blockers.push("zone_mismatch");
        continue;
      }
      const existing = zoneBuckets.get(matched.zone.id);
      if (existing) {
        if (!existing.domains.includes(domain)) existing.domains.push(domain);
      } else {
        zoneBuckets.set(matched.zone.id, { zone: matched.zone, credentialId: matched.credentialId, domains: [domain] });
      }
    }

    const bindings: Binding[] = Array.from(zoneBuckets.values(), ({ zone, credentialId, domains: ds }) => {
      const cred = cloudflare.get(credentialId);
      if (cred && !cred.writable) {
        const w = `凭据「${cred.name}」尚未通过挑战阶段确认 DNS 写权限，签发时将实际演练写入。`;
        if (!warnings.includes(w)) warnings.push(w);
      }
      return {
        zone_id: zone.id,
        zone_name: zone.name,
        credential_id: credentialId,
        domains: ds,
      };
    });

    return { bindings, blockers, warnings };
  }

  function advance() {
    const now = Date.now();
    for (let i = pendingRuns.length - 1; i >= 0; i--) {
      const job = pendingRuns[i];
      if (now - job.startedAt >= job.durationMs) {
        pendingRuns.splice(i, 1);
        job.finish();
      }
    }
    for (let i = pendingSyncs.length - 1; i >= 0; i--) {
      const job = pendingSyncs[i];
      if (now - job.startedAt >= job.durationMs) {
        pendingSyncs.splice(i, 1);
        job.finish();
      }
    }
  }

  function startAcmeRun(
    cert: StoredCertificate,
    action: "issue" | "renew",
    trigger: "manual" | "retry",
    parentRunId: string | null = null,
  ): Run {
    const domains = normalizeDomains(cert.primary_domain, cert.additional_domains);
    const credIds = Array.from(extractCredentialIdsFromCert(cert));
    const run = createRun({
      action,
      trigger,
      status: "running",
      stage: "preflight",
      certificate_id: cert.id,
      account_id: cert.account_id,
      parent_run_id: parentRunId,
      before_version_id: cert.current_version_id,
      cleanup_state: "pending",
      stages: [{ stage: "preflight", status: "running" }],
    });
    cert.last_run_id = run.id;
    cert.last_run = structuredClone(run);

    scheduleRun(run, () => {
      const deniedCred = credIds.find((cid) => !cloudflare.canWriteChallenge(cid));
      const allText = domains.join(" ");
      const hasTimeout = scene === "failed" || domains.some((d) => d.includes("timeout."));
      const hasReview = scene === "review" || domains.some((d) => d.includes("review."));
      const hasPartial = scene === "partial" || domains.some((d) => d.includes("partial."));

      run.ended_at = nowIso();
      run.revision++;

      if (deniedCred) {
        run.status = "failed";
        run.stage = "dns";
        run.reason = "credential_denied";
        run.cleanup_state = "not_required";
        run.notification_state = "sent";
        run.retryable_stages = ["dns"];
        run.stages = [
          { stage: "preflight", status: "succeeded" },
          { stage: "order", status: "succeeded" },
          ...domains.map((d) => ({ stage: "dns", domain: d, status: "failed" })),
        ];
        cert.needs_attention = true;
        cert.reason = "credential_denied";
        cert.last_run = structuredClone(run);
        return;
      }

      if (hasTimeout) {
        run.status = "failed";
        run.stage = "dns";
        run.reason = "dns_timeout";
        run.cleanup_state = "pending";
        run.notification_state = "sent";
        run.retryable_stages = ["dns"];
        run.stages = [
          { stage: "preflight", status: "succeeded" },
          { stage: "order", status: "succeeded" },
          ...domains.map((d, idx) => ({ stage: "dns", domain: d, status: idx === 0 ? "failed" : "succeeded" })),
        ];
        cert.needs_attention = true;
        cert.reason = "dns_timeout";
        cert.cleanup_state = "pending";
        cert.last_run = structuredClone(run);
        return;
      }

      if (hasReview) {
        run.status = "needs_review";
        run.stage = "order";
        run.reason = "outcome_unknown";
        run.cleanup_state = "pending";
        run.notification_state = "sent";
        run.retryable_stages = [];
        run.stages = [
          { stage: "preflight", status: "succeeded" },
          { stage: "order", status: "needs_review" },
        ];
        cert.needs_attention = true;
        cert.reason = "outcome_unknown";
        cert.cleanup_state = "pending";
        cert.last_run = structuredClone(run);
        return;
      }

      // Challenge write succeeded: mark all used credentials writable!
      for (const cid of credIds) cloudflare.confirmWritable(cid);

      const newVersion = createVersionForCert(cert, "acme", domains, cert.key_algorithm, {
        issuer: accounts.get(cert.account_id ?? "")?.environment === "staging"
          ? "Prototype CA (Staging)"
          : "Prototype CA (Synthetic)",
        daysValid: 90,
      });
      run.after_version_id = newVersion.id;

      if (hasPartial && !allText.includes("fixed.")) {
        run.status = "failed";
        run.stage = "cleanup";
        run.reason = "cleanup_failed";
        run.cleanup_state = "failed";
        run.notification_state = "sent";
        run.retryable_stages = ["cleanup"];
        run.stages = [
          { stage: "preflight", status: "succeeded" },
          { stage: "order", status: "succeeded" },
          ...domains.map((d) => ({ stage: "dns", domain: d, status: "succeeded" })),
          { stage: "validation", status: "succeeded" },
          { stage: "issuance", status: "succeeded" },
          { stage: "publish", status: "succeeded" },
          ...domains.map((d, idx) => ({ stage: "cleanup", domain: d, status: idx === domains.length - 1 ? "failed" : "succeeded" })),
        ];
        cert.cleanup_state = "failed";
        cert.needs_attention = true;
        cert.reason = "cleanup_failed";
        cert.last_run = structuredClone(run);
        triggerAutoSyncForCert(cert);
        return;
      }

      run.status = "succeeded";
      run.stage = "cleanup";
      run.reason = "";
      run.cleanup_state = "completed";
      run.notification_state = "sent";
      run.retryable_stages = [];
      run.stages = [
        { stage: "preflight", status: "succeeded" },
        { stage: "order", status: "succeeded" },
        ...domains.map((d) => ({ stage: "dns", domain: d, status: "succeeded" })),
        { stage: "validation", status: "succeeded" },
        { stage: "issuance", status: "succeeded" },
        { stage: "publish", status: "succeeded" },
        ...domains.map((d) => ({ stage: "cleanup", domain: d, status: "succeeded" })),
      ];
      cert.cleanup_state = "completed";
      cert.needs_attention = false;
      cert.reason = "";
      cert.last_run = structuredClone(run);
      triggerAutoSyncForCert(cert);
    });

    return run;
  }

  function handleSettings(method: string, body: Record<string, unknown>): Envelope<unknown> {
    if (method === "GET") return { data: structuredClone(settings) };
    if (method === "PUT") {
      if (body.revision !== undefined && Number(body.revision) !== settings.revision) {
        conflict("revision_changed", "配置修订已变化，请刷新后重新操作。");
      }
      const checkTime = typeof body.check_time === "string" ? body.check_time.trim() : "";
      if (!/^\d{2}:\d{2}$/.test(checkTime)) {
        validation("check_time", "invalid_format", "请输入有效的检查时间（HH:MM）。");
      }
      const hooks = Array.isArray(body.webhook_ids)
        ? body.webhook_ids.map(String).filter((id) => settings.available_webhook_ids.includes(id))
        : [];
      settings = {
        ...settings,
        check_time: checkTime,
        webhook_ids: hooks,
        revision: settings.revision + 1,
      };
      return { data: structuredClone(settings) };
    }
    unsupported();
  }

  function handleAccounts(
    segments: string[],
    method: string,
    body: Record<string, unknown>,
    searchParams: URLSearchParams,
    options: RequestInit,
  ): Envelope<unknown> {
    const id = segments[1] ? decodeURIComponent(segments[1]) : "";
    if (!id) {
      if (method === "GET") {
        const list = Array.from(accounts.values(), syncAccountView);
        return { data: list, meta: { total: list.length } };
      }
      if (method === "POST") {
        const name = typeof body.name === "string" ? body.name.trim() : "";
        const email = typeof body.email === "string" ? body.email.trim() : "";
        const environment = body.environment === "staging" ? "staging" : "production";
        const termsUrl = typeof body.terms_url === "string" ? body.terms_url.trim() : "";
        if (!name) validation("name", "required", "请输入账户名称。");
        if (!email) validation("email", "required", "请输入联系邮箱。");
        if (!termsUrl.startsWith("https://")) conflict("terms_changed", "请先读取并同意服务条款。");

        const accId = "acme-custom-" + ++accountSeq;
        const acc: StoredAccount = {
          id: accId,
          name,
          revision: 1,
          status: "pending",
          email,
          environment,
          terms_url: termsUrl,
          terms_accepted_at: nowIso(),
          reference_count: 0,
          references: [],
        };
        const run = createRun({
          action: "account_register",
          trigger: "manual",
          status: "running",
          stage: "account",
          account_id: accId,
          stages: [{ stage: "account", status: "running" }],
        });
        acc.pendingRegisterRunId = run.id;
        accounts.set(accId, acc);

        scheduleRun(run, () => {
          run.ended_at = nowIso();
          run.revision++;
          if (scene === "failed") {
            run.status = "failed";
            run.reason = "ca_rejected";
            run.stages = [{ stage: "account", status: "failed" }];
            acc.status = "disabled";
          } else {
            run.status = "succeeded";
            run.stages = [{ stage: "account", status: "succeeded" }];
            acc.status = "active";
          }
          acc.revision++;
          acc.pendingRegisterRunId = undefined;
        });

        const receipt: Receipt = { status: 202, resource_id: accId, id: accId, run_id: run.id };
        recordCertReceipt(options, receipt);
        return { data: { ...syncAccountView(acc), resource_id: accId, run_id: run.id } };
      }
      unsupported();
    }

    if (id === "terms" && segments.length === 2 && method === "GET") {
      return { data: { terms_url: TERMS_URL } };
    }

    const acc = requireAccount(id);
    if (segments.length !== 2) unsupported();

    if (method === "GET") return { data: syncAccountView(acc) };
    if (method === "PATCH") {
      if (body.revision !== undefined && Number(body.revision) !== acc.revision) {
        conflict("revision_changed", "配置修订已变化，请刷新后重新操作。");
      }
      if (typeof body.name === "string") {
        const nextName = body.name.trim();
        if (!nextName) validation("name", "required", "请输入账户名称。");
        acc.name = nextName;
      }
      if (typeof body.email === "string" && body.email.trim()) acc.email = body.email.trim();
      if (body.enabled !== undefined) acc.status = body.enabled ? "active" : "disabled";
      acc.revision++;
      const run = createRun({
        action: "account_update",
        trigger: "manual",
        status: "succeeded",
        stage: "account",
        account_id: acc.id,
        stages: [{ stage: "account", status: "succeeded" }],
      });
      recordCertReceipt(options, { status: 200, resource_id: acc.id, id: acc.id });
      return { data: { ...syncAccountView(acc), resource_id: acc.id, run_id: undefined, last_run_id: run.id } };
    }
    if (method === "DELETE") {
      const rawRev = searchParams.get("revision");
      if (rawRev !== null && Number(rawRev) !== acc.revision) {
        conflict("revision_changed", "配置修订已变化，请刷新后重新操作。");
      }
      if (getReferencesForAccount(acc.id).length > 0 || hasActiveRunForAccount(acc.id)) {
        conflict("in_use", "账户仍被证书引用或存在未决执行，无法删除。");
      }
      accounts.delete(acc.id);
      recordCertReceipt(options, { status: 200, resource_id: acc.id, id: acc.id });
      return { data: { deleted: true } };
    }
    unsupported();
  }

  function handleRuns(segments: string[], method: string, body: Record<string, unknown>, searchParams: URLSearchParams, options: RequestInit): Envelope<unknown> {
    const id = segments[1] ? decodeURIComponent(segments[1]) : "";
    const action = segments[2] ?? "";

    if (!id) {
      if (method !== "GET") unsupported();
      const certId = searchParams.get("certificate_id")?.trim() ?? "";
      const actionFilter = searchParams.get("action")?.trim() ?? "";
      const statusFilter = searchParams.get("status")?.trim() ?? "";
      const fromTs = Date.parse(searchParams.get("from") ?? "");
      const toTs = Date.parse(searchParams.get("to") ?? "");

      const filtered = Array.from(runs.values())
        .sort((a, b) => (b.started_at ?? "").localeCompare(a.started_at ?? ""))
        .filter((r) => {
          if (certId && r.certificate_id !== certId) return false;
          if (actionFilter && r.action !== actionFilter) return false;
          if (statusFilter && r.status !== statusFilter) return false;
          const started = r.started_at ? Date.parse(r.started_at) : NaN;
          if (Number.isFinite(fromTs) && (!Number.isFinite(started) || started < fromTs)) return false;
          if (Number.isFinite(toTs) && (!Number.isFinite(started) || started > toTs)) return false;
          return true;
        })
        .map((r) => structuredClone(r));

      const { slice, total } = paginate(filtered, searchParams);
      return { data: slice, meta: { total } };
    }

    const original = requireRun(id);
    if (!action) {
      if (method !== "GET") unsupported();
      return { data: structuredClone(original) };
    }

    if (action === "retry" && method === "POST") {
      if (body.revision !== undefined && Number(body.revision) !== original.revision) {
        conflict("revision_changed", "配置修订已变化，请刷新后重新操作。");
      }
      const stage = String(body.stage ?? "");
      if (!original.retryable_stages.includes(stage)) {
        conflict("not_retryable", "原执行当前不可重试该阶段。");
      }
      const cert = original.certificate_id ? certs.get(original.certificate_id) : undefined;
      if (!cert) conflict("not_retryable", "关联证书已不存在。");

      original.retryable_stages = [];
      original.revision++;

      if (stage === "cleanup") {
        const retryRun = createRun({
          action: "retry",
          trigger: "retry",
          status: "running",
          stage: "cleanup",
          certificate_id: cert.id,
          account_id: cert.account_id,
          parent_run_id: original.id,
          before_version_id: cert.current_version_id,
          after_version_id: cert.current_version_id,
          cleanup_state: "pending",
          stages: [{ stage: "cleanup", status: "running" }],
        });
        cert.last_run_id = retryRun.id;
        cert.last_run = structuredClone(retryRun);

        scheduleRun(retryRun, () => {
          const domains = normalizeDomains(cert.primary_domain, cert.additional_domains);
          retryRun.ended_at = nowIso();
          retryRun.revision++;
          retryRun.status = "succeeded";
          retryRun.cleanup_state = "completed";
          retryRun.notification_state = "sent";
          retryRun.stages = domains.map((d) => ({ stage: "cleanup", domain: d, status: "succeeded" }));
          original.cleanup_state = "completed";
          original.next_retry_at = null;
          cert.cleanup_state = "completed";
          cert.needs_attention = false;
          cert.reason = "";
          cert.last_run = structuredClone(retryRun);
        });

        recordCertReceipt(options, { status: 202, run_id: retryRun.id, resource_id: cert.id });
        return { data: { run_id: retryRun.id, resource_id: cert.id } };
      }

      // Retry dns / issuance / publish by starting a fresh ACME attempt linked via parent_run_id.
      const retryRun = startAcmeRun(cert, cert.current_version_id ? "renew" : "issue", "retry", original.id);
      recordCertReceipt(options, { status: 202, run_id: retryRun.id, resource_id: cert.id });
      return { data: { run_id: retryRun.id, resource_id: cert.id } };
    }

    if (action === "reconcile" && method === "POST") {
      if (body.revision !== undefined && Number(body.revision) !== original.revision) {
        conflict("revision_changed", "配置修订已变化，请刷新后重新操作。");
      }
      if (original.status !== "needs_review") {
        conflict("not_reconcilable", "当前状态无需核实。");
      }
      const cert = original.certificate_id ? certs.get(original.certificate_id) : undefined;
      if (!cert) conflict("not_reconcilable", "关联证书已不存在。");

      const reconcileRun = createRun({
        action: "reconcile",
        trigger: "manual",
        status: "running",
        stage: original.stage,
        certificate_id: cert.id,
        account_id: cert.account_id,
        parent_run_id: original.id,
        before_version_id: cert.current_version_id,
        cleanup_state: "pending",
        stages: [{ stage: original.stage, status: "running" }],
      });
      cert.last_run_id = reconcileRun.id;
      cert.last_run = structuredClone(reconcileRun);

      scheduleRun(reconcileRun, () => {
        const domains = normalizeDomains(cert.primary_domain, cert.additional_domains);
        const newVersion = createVersionForCert(cert, "acme", domains, cert.key_algorithm, {
          issuer: accounts.get(cert.account_id ?? "")?.environment === "staging"
            ? "Prototype CA (Staging)"
            : "Prototype CA (Synthetic)",
          daysValid: 90,
        });
        reconcileRun.ended_at = nowIso();
        reconcileRun.revision++;
        reconcileRun.status = "succeeded";
        reconcileRun.after_version_id = newVersion.id;
        reconcileRun.cleanup_state = "completed";
        reconcileRun.notification_state = "sent";
        reconcileRun.stages = [
          { stage: "order", status: "succeeded" },
          { stage: "issuance", status: "succeeded" },
          { stage: "publish", status: "succeeded" },
          { stage: "cleanup", status: "succeeded" },
        ];
        original.status = "succeeded";
        original.reason = "";
        original.after_version_id = newVersion.id;
        original.cleanup_state = "completed";
        original.revision++;

        cert.directory_state = "consistent";
        cert.cleanup_state = "completed";
        cert.needs_attention = false;
        cert.reason = "";
        cert.last_run = structuredClone(reconcileRun);
        triggerAutoSyncForCert(cert);
      });

      recordCertReceipt(options, { status: 202, run_id: reconcileRun.id, resource_id: cert.id });
      return { data: { run_id: reconcileRun.id, resource_id: cert.id } };
    }

    unsupported();
  }

  function handleSyncTargets(
    cert: StoredCertificate,
    segments: string[],
    method: string,
    body: Record<string, unknown>,
    searchParams: URLSearchParams,
    options: RequestInit,
  ): Envelope<unknown> {
    // segments starts at "sync-targets"
    const sub = segments[1] ? decodeURIComponent(segments[1]) : "";
    const detail = segments[2] ?? "";

    // GET /certificates/:id/sync-targets
    if (!sub && method === "GET") {
      return { data: syncTargetsForCert(cert.id) };
    }

    // POST /certificates/:id/sync-targets/preview (add servers)
    if (sub === "preview" && !detail && method === "POST") {
      if (body.revision !== undefined && Number(body.revision) !== cert.revision) {
        conflict("revision_changed", "配置修订已变化，请刷新后重新操作。");
      }
      const serverIds = Array.isArray(body.server_ids) ? body.server_ids.map(String) : [];
      const existing = new Set(syncTargetsForCert(cert.id).map((t) => t.server_id));
      const blockers: string[] = [];
      const warnings: string[] = [];
      const targets = serverIds.map((sid) => {
        const srv = serverById(sid);
        if (!srv) {
          if (!blockers.includes("target_exists")) blockers.push("server_offline");
          return { server_id: sid, server_name: sid, host_key_fingerprint: "", directory: "", auto_sync: Boolean(body.auto_sync), reason: "server_offline" };
        }
        let reason: string | undefined;
        if (existing.has(sid)) {
          reason = "target_exists";
          if (!blockers.includes("target_exists")) blockers.push("target_exists");
        } else if (!srv.host_key_fingerprint) {
          reason = "permission_denied";
          if (!blockers.includes("permission_denied")) blockers.push("permission_denied");
        }
        return {
          server_id: srv.id,
          server_name: srv.name,
          host_key_fingerprint: srv.host_key_fingerprint,
          directory: makeServerCertDir(srv, cert.directory_name),
          auto_sync: Boolean(body.auto_sync),
          ...(reason && { reason }),
        };
      });
      if (serverIds.length === 0) blockers.push("no_eligible_targets");
      if (blockers.length === 0) {
        warnings.push("将向所选服务器的固定目录复制该证书的完整文件与私钥（privkey.pem），不会操作目标服务。");
      }
      const syncNow = Boolean(cert.current_version_id) && Boolean(body.sync_now);
      const fingerprint = JSON.stringify({ rev: cert.revision, serverIds: [...serverIds].sort(), auto_sync: Boolean(body.auto_sync), sync_now: syncNow });
      const preview = createPreview("sync-add", cert.id, fingerprint, {
        scope: {
          certificate_id: cert.id,
          version_id: cert.current_version_id,
          targets,
        } as unknown as Preview["scope"],
        warnings,
        blockers,
      });
      return { data: preview };
    }

    // POST /certificates/:id/sync-targets (confirm add servers)
    if (!sub && method === "POST") {
      if (body.revision !== undefined && Number(body.revision) !== cert.revision) {
        conflict("revision_changed", "配置修订已变化，请刷新后重新操作。");
      }
      const serverIds = Array.isArray(body.server_ids) ? body.server_ids.map(String) : [];
      const syncNow = Boolean(cert.current_version_id) && Boolean(body.sync_now);
      const fingerprint = JSON.stringify({ rev: cert.revision, serverIds: [...serverIds].sort(), auto_sync: Boolean(body.auto_sync), sync_now: syncNow });
      consumePreview(body.confirm_token, "sync-add", cert.id, fingerprint);

      const created: SyncTarget[] = [];
      const items: { server_id: string; target_id: string; task_id?: string; reason?: string }[] = [];
      for (const sid of serverIds) {
        const srv = serverById(sid);
        if (!srv) continue;
        const targetId = "sync-" + ++syncSeq;
        const target: SyncTarget = {
          id: targetId,
          revision: 1,
          certificate_id: cert.id,
          certificate_name: cert.name,
          server_id: srv.id,
          server_name: srv.name,
          directory: makeServerCertDir(srv, cert.directory_name),
          auto_sync: Boolean(body.auto_sync),
          current_version_id: cert.current_version_id,
          not_after: cert.not_after,
          verified_version_id: null,
          verified_at: null,
          state: cert.current_version_id ? "pending" : "waiting",
          last_task_id: null,
          last_attempt_at: null,
          reason: cert.current_version_id ? null : "not_requested",
        };
        syncTargets.set(targetId, target);
        let taskId: string | undefined;
        if (syncNow) {
          taskId = startSyncTask(target, cert, "manual");
        }
        created.push(structuredClone(target));
        items.push({ server_id: srv.id, target_id: targetId, ...(taskId && { task_id: taskId }) });
      }
      const result = { targets: created, items };
      recordSyncReceipt(options, 201, result);
      return { data: result };
    }

    // POST /certificates/:id/sync-targets/sync/preview
    if (sub === "sync" && detail === "preview" && method === "POST") {
      if (body.revision !== undefined && Number(body.revision) !== cert.revision) {
        conflict("revision_changed", "配置修订已变化，请刷新后重新操作。");
      }
      if (!cert.current_version_id) {
        conflict("no_current_version", "当前证书尚未发布可用版本，无法立即同步。");
      }
      const currentTargets = syncTargetsForCert(cert.id);
      const previewTargets = currentTargets.map((t) => {
        const srv = serverById(t.server_id);
        const reason = !t.auto_sync
          ? "not_requested"
          : t.state === "syncing"
            ? "busy"
            : t.state === "needs_review"
              ? "outcome_unknown"
              : undefined;
        return {
          target_id: t.id,
          server_id: t.server_id,
          server_name: t.server_name,
          host_key_fingerprint: srv?.host_key_fingerprint ?? "",
          directory: t.directory,
          auto_sync: t.auto_sync,
          ...(reason && { reason }),
        };
      });
      const eligibleCount = previewTargets.filter((t) => !t.reason).length;
      const blockers = eligibleCount === 0 ? ["no_eligible_targets"] : [];
      const fingerprint = JSON.stringify({ rev: cert.revision, version: cert.current_version_id, targets: currentTargets.map((t) => [t.id, t.revision]) });
      const preview = createPreview("sync-all", cert.id, fingerprint, {
        scope: {
          certificate_id: cert.id,
          version_id: cert.current_version_id,
          targets: previewTargets,
        } as unknown as Preview["scope"],
        warnings: eligibleCount > 0 ? ["将向所有符合条件的服务器同步当前版本与私钥。"] : [],
        blockers,
      });
      return { data: preview };
    }

    // POST /certificates/:id/sync-targets/sync
    if (sub === "sync" && !detail && method === "POST") {
      if (body.revision !== undefined && Number(body.revision) !== cert.revision) {
        conflict("revision_changed", "配置修订已变化，请刷新后重新操作。");
      }
      if (body.version_id !== undefined && body.version_id !== cert.current_version_id) {
        conflict("version_changed", "证书当前版本已变化，请刷新后重新操作。");
      }
      const currentTargets = syncTargetsForCert(cert.id);
      const fingerprint = JSON.stringify({ rev: cert.revision, version: cert.current_version_id, targets: currentTargets.map((t) => [t.id, t.revision]) });
      consumePreview(body.confirm_token, "sync-all", cert.id, fingerprint);

      const items: { server_id: string; target_id: string; task_id?: string; reason?: string }[] = [];
      for (const view of currentTargets) {
        const live = syncTargets.get(view.id);
        if (!live) continue;
        if (!live.auto_sync) {
          items.push({ server_id: live.server_id, target_id: live.id, reason: "not_requested" });
        } else if (live.state === "syncing") {
          items.push({ server_id: live.server_id, target_id: live.id, reason: "busy" });
        } else if (live.state === "needs_review") {
          items.push({ server_id: live.server_id, target_id: live.id, reason: "outcome_unknown" });
        } else {
          const taskId = startSyncTask(live, cert, "manual");
          items.push({ server_id: live.server_id, target_id: live.id, task_id: taskId });
        }
      }
      const result = { items };
      recordSyncReceipt(options, 202, result);
      return { data: result };
    }

    const target = requireTarget(cert.id, sub);

    // POST /certificates/:id/sync-targets/:targetId/preview (enable auto_sync)
    if (detail === "preview" && method === "POST") {
      if (body.revision !== undefined && Number(body.revision) !== target.revision) {
        conflict("revision_changed", "配置修订已变化，请刷新后重新操作。");
      }
      const srv = serverById(target.server_id);
      const blockers: string[] = [];
      if (target.reason === "authorization_frozen") blockers.push("authorization_frozen");
      if (!srv?.host_key_fingerprint) blockers.push("permission_denied");
      const fingerprint = JSON.stringify({ id: target.id, rev: target.revision, auto_sync: Boolean(body.auto_sync) });
      const preview = createPreview("sync-enable", target.id, fingerprint, {
        scope: {
          certificate_id: cert.id,
          version_id: cert.current_version_id,
          targets: [
            {
              target_id: target.id,
              server_id: target.server_id,
              server_name: srv?.name ?? target.server_name,
              host_key_fingerprint: srv?.host_key_fingerprint ?? "",
              directory: target.directory,
              auto_sync: Boolean(body.auto_sync),
            },
          ],
        } as unknown as Preview["scope"],
        warnings: ["开启自动同步后，后续发布的版本与私钥将自动同步到该目录。"],
        blockers,
      });
      return { data: preview };
    }

    // PATCH /certificates/:id/sync-targets/:targetId
    if (!detail && method === "PATCH") {
      if (body.revision !== undefined && Number(body.revision) !== target.revision) {
        conflict("revision_changed", "配置修订已变化，请刷新后重新操作。");
      }
      const nextAuto = Boolean(body.auto_sync);
      if (nextAuto && !target.auto_sync) {
        const fingerprint = JSON.stringify({ id: target.id, rev: target.revision, auto_sync: true });
        consumePreview(body.confirm_token, "sync-enable", target.id, fingerprint);
      }
      target.auto_sync = nextAuto;
      target.revision++;
      const view = refreshTargetView(target) ?? structuredClone(target);
      recordSyncReceipt(options, 200, view);
      return { data: view };
    }

    // DELETE /certificates/:id/sync-targets/:targetId
    if (!detail && method === "DELETE") {
      const rawRev = searchParams.get("revision");
      if (rawRev !== null && Number(rawRev) !== target.revision) {
        conflict("revision_changed", "配置修订已变化，请刷新后重新操作。");
      }
      if (target.state === "syncing") {
        conflict("busy", "同步任务执行中，请等待结束后再解除。");
      }
      if (target.state === "needs_review" && searchParams.get("acknowledge_unknown") !== "true") {
        conflict("outcome_unknown", "待核实关系必须明确确认后才可解除。");
      }
      syncTargets.delete(target.id);
      const result = { deleted: true };
      recordSyncReceipt(options, 200, result);
      return { data: result };
    }

    // POST /certificates/:id/sync-targets/:targetId/sync
    if (detail === "sync" && method === "POST") {
      if (body.revision !== undefined && Number(body.revision) !== target.revision) {
        conflict("revision_changed", "配置修订已变化，请刷新后重新操作。");
      }
      if (!cert.current_version_id) {
        conflict("no_current_version", "当前证书尚未发布可用版本，无法立即同步。");
      }
      if (body.version_id !== undefined && body.version_id !== cert.current_version_id) {
        conflict("version_changed", "证书当前版本已变化，请刷新后重新操作。");
      }
      if (target.state === "syncing") conflict("busy", "当前服务器正在同步中。");
      if (target.state === "needs_review") conflict("outcome_unknown", "请先执行只读核实。");
      const retryOf = typeof body.retry_of === "string" && body.retry_of ? body.retry_of : null;
      const taskId = startSyncTask(target, cert, retryOf ? "retry" : "manual", retryOf);
      const result = { task_id: taskId };
      recordSyncReceipt(options, 202, result);
      return { data: result };
    }

    // POST /certificates/:id/sync-targets/:targetId/reconcile
    if (detail === "reconcile" && method === "POST") {
      if (body.revision !== undefined && Number(body.revision) !== target.revision) {
        conflict("revision_changed", "配置修订已变化，请刷新后重新操作。");
      }
      if (target.state !== "needs_review") {
        conflict("not_reconcilable", "当前状态无需核实。");
      }
      const taskId = startSyncTask(target, cert, "reconcile");
      const result = { task_id: taskId };
      recordSyncReceipt(options, 202, result);
      return { data: result };
    }

    unsupported();
  }

  function validateImportMaterials(body: Record<string, unknown>): { blockers: string[] } {
    const blockers: string[] = [];
    const privateKey = typeof body.private_key_pem === "string" ? body.private_key_pem.trim() : "";
    const fullchain = typeof body.fullchain_pem === "string" ? body.fullchain_pem.trim() : "";
    const leaf = typeof body.cert_pem === "string" ? body.cert_pem.trim() : "";
    const chain = typeof body.chain_pem === "string" ? body.chain_pem.trim() : "";
    const hasChain = Boolean(fullchain || (leaf && chain));
    const combined = `${privateKey}\n${fullchain}\n${leaf}\n${chain}`;
    if (!privateKey || !hasChain || combined.toUpperCase().includes("INVALID")) {
      blockers.push("invalid_material");
    }
    return { blockers };
  }

  function handleCertCreateOrImport(
    action: "issue" | "import",
    isPreview: boolean,
    body: Record<string, unknown>,
    options: RequestInit,
  ): Envelope<unknown> {
    if (action === "import") {
      const name = typeof body.name === "string" ? body.name.trim() : "";
      if (!name) validation("name", "required", "请输入证书名称。");
      const directoryName = sanitizeDirName(
        typeof body.directory_name === "string" && body.directory_name.trim() ? body.directory_name : name,
      );
      const existingDir = Array.from(certs.values()).some((c) => c.directory_name === directoryName);
      const { blockers } = validateImportMaterials(body);
      if (existingDir) blockers.push("path_conflict");
      const domains = [`${directoryName.includes(".") ? directoryName : `${directoryName}.example.org`}`];
      const candidate: Version = {
        id: "candidate-import",
        number: 1,
        source: "import",
        domains,
        issuer: "Imported Synthetic CA",
        serial: makeSyntheticSerial(`import-${directoryName}`),
        fingerprint_sha256: makeSyntheticFingerprint(`import-${directoryName}`),
        key_algorithm: "ec_p256",
        not_before: nowIso(),
        not_after: nowIso(90 * DAY_MS),
        created_at: nowIso(),
        can_restore: true,
        protected_reasons: [],
      };
      const fingerprint = JSON.stringify({ name, directoryName, kind: "import" });
      if (isPreview) {
        return {
          data: createPreview("import-new", directoryName, fingerprint, {
            scope: {
              id: "pending-import",
              name,
              directory_name: directoryName,
              revision: 1,
              source: "import",
              primary_domain: domains[0],
              additional_domains: [],
              key_algorithm: "ec_p256",
              account_id: null,
              default_credential_id: null,
              dns_bindings: [],
              auto_renew: false,
              renew_before_days: 15,
              directory_state: "unpublished",
              paths: makePaths(directoryName),
              current_version: null,
              candidate,
              pending_materials: false,
            },
            warnings: ["原型仅校验合成材料格式，不会存储或回显提交的私钥内容。"],
            blockers,
          }),
        };
      }
      consumePreview(body.confirm_token, "import-new", directoryName, fingerprint);
      const id = "cert-custom-" + ++certSeq;
      const cert: StoredCertificate = {
        id,
        name,
        directory_name: directoryName,
        revision: 1,
        source: "import",
        primary_domain: domains[0],
        additional_domains: [],
        key_algorithm: "ec_p256",
        account_id: null,
        default_credential_id: null,
        dns_bindings: [],
        auto_renew: false,
        renew_before_days: 15,
        directory_state: "consistent",
        paths: makePaths(directoryName),
        current_version_id: null,
        current_version: null,
        versions: [],
        validity: "valid",
        not_after: null,
        renewal_state: "not_applicable",
        cleanup_state: "not_applicable",
        reason: "",
        needs_attention: false,
        last_run_id: null,
        last_run: null,
        next_check_at: nowIso(24 * 3600_000),
        renew_at: null,
      };
      const version = createVersionForCert(cert, "import", domains, "ec_p256", { daysValid: 90 });
      const run = createRun({
        action: "import",
        trigger: "manual",
        status: "succeeded",
        stage: "publish",
        certificate_id: cert.id,
        before_version_id: null,
        after_version_id: version.id,
        cleanup_state: "not_applicable",
        notification_state: "not_required",
        stages: [
          { stage: "validate", status: "succeeded" },
          { stage: "publish", status: "succeeded" },
        ],
      });
      cert.last_run_id = run.id;
      cert.last_run = structuredClone(run);
      certs.set(cert.id, cert);
      const receipt: Receipt = { status: 201, resource_id: cert.id, id: cert.id, run_id: run.id };
      recordCertReceipt(options, receipt);
      return { data: receipt };
    }

    // ACME issue
    const name = typeof body.name === "string" ? body.name.trim() : "";
    const primary = typeof body.primary_domain === "string" ? body.primary_domain.trim().toLowerCase() : "";
    if (!name) validation("name", "required", "请输入证书名称。");
    if (!primary) validation("primary_domain", "required", "请输入主域名。");
    const directoryName = sanitizeDirName(
      typeof body.directory_name === "string" && body.directory_name.trim() ? body.directory_name : primary,
    );
    const additional = Array.isArray(body.additional_domains)
      ? body.additional_domains.map((d) => String(d).trim().toLowerCase()).filter(Boolean)
      : [];
    const domains = normalizeDomains(primary, additional);
    const keyAlgorithm = body.key_algorithm === "rsa_2048" ? "rsa_2048" : "ec_p256";
    const accountId = String(body.account_id ?? "").trim();
    const defaultCredId = String(body.default_credential_id ?? "").trim();
    const autoRenew = body.auto_renew === undefined ? true : Boolean(body.auto_renew);
    const renewBeforeDays = Math.max(1, Number(body.renew_before_days ?? 15) || 15);

    const blockers: string[] = [];
    const warnings: string[] = [];
    if (Array.from(certs.values()).some((c) => c.directory_name === directoryName)) blockers.push("path_conflict");
    const acc = accounts.get(accountId);
    if (!acc || acc.status !== "active") blockers.push("identity_changed");

    const resolved = resolveDnsBindings(domains, defaultCredId, body.dns_bindings);
    for (const b of resolved.blockers) if (!blockers.includes(b)) blockers.push(b);
    warnings.push(...resolved.warnings);

    const fingerprint = JSON.stringify({
      name,
      directoryName,
      domains,
      keyAlgorithm,
      accountId,
      defaultCredId,
      dns_bindings: body.dns_bindings ?? [],
      autoRenew,
      renewBeforeDays,
    });

    if (isPreview) {
      return {
        data: createPreview("issue-new", directoryName, fingerprint, {
          scope: {
            id: "pending-issue",
            name,
            directory_name: directoryName,
            revision: 1,
            source: "acme",
            primary_domain: primary,
            additional_domains: domains.filter((d) => d !== primary),
            key_algorithm: keyAlgorithm,
            account_id: accountId,
            default_credential_id: defaultCredId,
            dns_bindings: resolved.bindings,
            auto_renew: autoRenew,
            renew_before_days: renewBeforeDays,
            directory_state: "unpublished",
            paths: makePaths(directoryName),
            current_version: null,
            environment: acc?.environment ?? "production",
            pending_materials: false,
          },
          warnings,
          blockers,
        }),
      };
    }

    consumePreview(body.confirm_token, "issue-new", directoryName, fingerprint);
    const id = "cert-custom-" + ++certSeq;
    const cert: StoredCertificate = {
      id,
      name,
      directory_name: directoryName,
      revision: 1,
      source: "acme",
      primary_domain: primary,
      additional_domains: domains.filter((d) => d !== primary),
      key_algorithm: keyAlgorithm,
      account_id: accountId,
      default_credential_id: defaultCredId,
      dns_bindings: resolved.bindings,
      auto_renew: autoRenew,
      renew_before_days: renewBeforeDays,
      directory_state: "unpublished",
      paths: makePaths(directoryName),
      current_version_id: null,
      current_version: null,
      versions: [],
      validity: "unpublished",
      not_after: null,
      renewal_state: autoRenew ? "enabled" : "paused",
      cleanup_state: "pending",
      reason: "",
      needs_attention: false,
      last_run_id: null,
      last_run: null,
      next_check_at: nowIso(12 * 3600_000),
      renew_at: null,
    };
    certs.set(cert.id, cert);
    const run = startAcmeRun(cert, "issue", "manual");
    const receipt: Receipt = { status: 202, resource_id: cert.id, id: cert.id, run_id: run.id };
    recordCertReceipt(options, receipt);
    return { data: receipt };
  }

  function handleCerts(
    segments: string[],
    method: string,
    body: Record<string, unknown>,
    searchParams: URLSearchParams,
    options: RequestInit,
  ): Envelope<unknown> {
    const first = segments[1] ? decodeURIComponent(segments[1]) : "";
    const second = segments[2] ?? "";
    const third = segments[3] ? decodeURIComponent(segments[3]) : "";
    const fourth = segments[4] ?? "";
    const fifth = segments[5] ?? "";

    // GET /certificates
    if (!first && method === "GET") {
      const q = (searchParams.get("q") ?? "").trim().toLowerCase();
      const validityFilter = (searchParams.get("validity") ?? "").trim();
      const sourceFilter = (searchParams.get("source") ?? "").trim();
      const attentionOnly = searchParams.get("needs_attention") === "true";

      const all = Array.from(certs.values(), syncCertDerived);
      const summary = {
        total: all.length,
        expiring: all.filter((c) => c.validity === "expiring").length,
        expired: all.filter((c) => c.validity === "expired").length,
        needs_attention: all.filter((c) => c.needs_attention).length,
      };
      const filtered = all.filter((c) => {
        if (sourceFilter && c.source !== sourceFilter) return false;
        if (validityFilter && c.validity !== validityFilter) return false;
        if (attentionOnly && !c.needs_attention) return false;
        if (q) {
          const hay = [c.name, c.primary_domain, ...c.additional_domains, c.directory_name].join(" ").toLowerCase();
          if (!hay.includes(q)) return false;
        }
        return true;
      });
      const { slice, total } = paginate(filtered, searchParams);
      return { data: slice, meta: { total, summary } };
    }

    // POST /certificates/preview or /certificates
    if (first === "preview" && !second && method === "POST") {
      return handleCertCreateOrImport("issue", true, body, options);
    }
    if (!first && method === "POST") {
      return handleCertCreateOrImport("issue", false, body, options);
    }
    // POST /certificates/import/preview or /certificates/import
    if (first === "import" && second === "preview" && method === "POST") {
      return handleCertCreateOrImport("import", true, body, options);
    }
    if (first === "import" && !second && method === "POST") {
      return handleCertCreateOrImport("import", false, body, options);
    }

    const cert = requireCert(first);

    // GET /certificates/:id
    if (!second && method === "GET") {
      return { data: syncCertDerived(cert) };
    }

    // /certificates/:id/sync-targets...
    if (second === "sync-targets") {
      return handleSyncTargets(cert, segments.slice(2), method, body, searchParams, options);
    }

    // /certificates/:id/versions...
    if (second === "versions") {
      if (!third && method === "GET") {
        refreshVersionProtections(cert, hasPendingCertRun(cert.id));
        const { slice, total } = paginate(cert.versions.map((v) => structuredClone(v)), searchParams);
        return { data: slice, meta: { total } };
      }
      const version = cert.versions.find((v) => v.id === third);
      if (!version) notFound("当前证书中没有此版本。");

      if (fourth === "fullchain" && method === "GET") {
        const pem = makeSyntheticPem(cert, version);
        return {
          data: new Response(pem, {
            status: 200,
            headers: {
              "Content-Type": "application/x-pem-file",
              "Content-Disposition": 'attachment; filename="fullchain.pem"',
            },
          }),
        };
      }

      if (fourth === "delete" && fifth === "preview" && method === "POST") {
        if (body.revision !== undefined && Number(body.revision) !== cert.revision) {
          conflict("revision_changed", "配置修订已变化，请刷新后重新操作。");
        }
        refreshVersionProtections(cert, hasPendingCertRun(cert.id));
        const blockers = version.protected_reasons.length > 0 ? ["protected"] : [];
        const fingerprint = JSON.stringify({ certRev: cert.revision, versionId: version.id });
        return {
          data: createPreview("delete-version", `${cert.id}:${version.id}`, fingerprint, {
            scope: {
              ...toDefinition(cert),
              candidate: structuredClone(version),
              pending_materials: false,
            },
            warnings: [],
            blockers,
          }),
        };
      }

      if (fourth === "delete" && !fifth && method === "POST") {
        if (body.revision !== undefined && Number(body.revision) !== cert.revision) {
          conflict("revision_changed", "配置修订已变化，请刷新后重新操作。");
        }
        const fingerprint = JSON.stringify({ certRev: cert.revision, versionId: version.id });
        consumePreview(body.confirm_token, "delete-version", `${cert.id}:${version.id}`, fingerprint);
        cert.versions = cert.versions.filter((v) => v.id !== version.id);
        cert.revision++;
        refreshVersionProtections(cert, hasPendingCertRun(cert.id));
        const run = createRun({
          action: "delete_version",
          trigger: "manual",
          status: "succeeded",
          stage: "cleanup",
          certificate_id: cert.id,
          before_version_id: version.id,
          after_version_id: cert.current_version_id,
          stages: [{ stage: "cleanup", status: "succeeded" }],
        });
        cert.last_run_id = run.id;
        cert.last_run = structuredClone(run);
        const receipt: Receipt = { status: 200, resource_id: cert.id, run_id: run.id };
        recordCertReceipt(options, receipt);
        return { data: receipt };
      }
      unsupported();
    }

    // POST /certificates/:id/check
    if (second === "check" && !third && method === "POST") {
      if (body.revision !== undefined && Number(body.revision) !== cert.revision) {
        conflict("revision_changed", "配置修订已变化，请刷新后重新操作。");
      }
      if (hasPendingCertRun(cert.id)) conflict("busy", "已有执行正在处理。");
      const run = createRun({
        action: "check",
        trigger: "manual",
        status: "running",
        stage: "preflight",
        certificate_id: cert.id,
        account_id: cert.account_id,
        before_version_id: cert.current_version_id,
        after_version_id: cert.current_version_id,
        stages: [{ stage: "preflight", status: "running" }],
      });
      cert.last_run_id = run.id;
      cert.last_run = structuredClone(run);
      scheduleRun(run, () => {
        run.ended_at = nowIso();
        run.revision++;
        run.status = "succeeded";
        run.stage = "validate";
        run.stages = [
          { stage: "preflight", status: "succeeded" },
          { stage: "validate", status: "succeeded" },
        ];
        cert.next_check_at = nowIso(12 * 3600_000);
        cert.last_run = structuredClone(run);
      });
      const receipt: Receipt = { status: 202, resource_id: cert.id, run_id: run.id };
      recordCertReceipt(options, receipt);
      return { data: receipt };
    }

    const isPreview = third === "preview";
    if (method !== "POST" || (third && !isPreview)) unsupported();

    // Check revision for mutation previews and confirmations on existing certs.
    if (body.revision !== undefined && Number(body.revision) !== cert.revision) {
      conflict("revision_changed", "配置修订已变化，请刷新后重新操作。");
    }

    // POST /certificates/:id/import(/preview)
    if (second === "import") {
      const { blockers } = validateImportMaterials(body);
      const nextNum = cert.versions.reduce((m, v) => Math.max(m, v.number), 0) + 1;
      const domains = normalizeDomains(cert.primary_domain, cert.additional_domains);
      const candidate: Version = {
        id: "candidate-import",
        number: nextNum,
        source: "import",
        domains,
        issuer: "Imported Synthetic CA",
        serial: makeSyntheticSerial(`${cert.id}-${nextNum}`),
        fingerprint_sha256: makeSyntheticFingerprint(`${cert.id}-${nextNum}`),
        key_algorithm: cert.key_algorithm,
        not_before: nowIso(),
        not_after: nowIso(120 * DAY_MS),
        created_at: nowIso(),
        can_restore: true,
        protected_reasons: [],
      };
      const fingerprint = JSON.stringify({ certRev: cert.revision, action: "import" });
      if (isPreview) {
        return {
          data: createPreview("import-version", cert.id, fingerprint, {
            scope: { ...toDefinition(cert), candidate, pending_materials: false },
            warnings: ["原型仅校验合成材料格式，不会存储或回显提交的私钥内容。"],
            blockers,
          }),
        };
      }
      consumePreview(body.confirm_token, "import-version", cert.id, fingerprint);
      const beforeId = cert.current_version_id;
      const newVersion = createVersionForCert(cert, "import", domains, cert.key_algorithm, { daysValid: 120 });
      cert.revision++;
      cert.needs_attention = false;
      cert.reason = "";
      const run = createRun({
        action: "import",
        trigger: "manual",
        status: "succeeded",
        stage: "publish",
        certificate_id: cert.id,
        before_version_id: beforeId,
        after_version_id: newVersion.id,
        cleanup_state: cert.cleanup_state,
        stages: [
          { stage: "validate", status: "succeeded" },
          { stage: "publish", status: "succeeded" },
        ],
      });
      cert.last_run_id = run.id;
      cert.last_run = structuredClone(run);
      triggerAutoSyncForCert(cert);
      const receipt: Receipt = { status: 202, resource_id: cert.id, run_id: run.id };
      recordCertReceipt(options, receipt);
      return { data: receipt };
    }

    // POST /certificates/:id/configure(/preview)
    if (second === "configure") {
      const toggleOnly = body.primary_domain === undefined;
      if (toggleOnly) {
        const nextAuto = Boolean(body.auto_renew);
        const fingerprint = JSON.stringify({ certRev: cert.revision, auto_renew: nextAuto });
        if (isPreview) {
          const scope = toDefinition(cert);
          scope.auto_renew = nextAuto;
          return {
            data: createPreview("configure-toggle", cert.id, fingerprint, {
              scope: { ...scope, pending_materials: false },
              warnings: [],
              blockers: [],
            }),
          };
        }
        consumePreview(body.confirm_token, "configure-toggle", cert.id, fingerprint);
        cert.auto_renew = nextAuto;
        cert.revision++;
        cert.renewal_state = computeRenewalState(cert);
        cert.renew_at = computeRenewAt(cert.current_version, cert.renew_before_days, cert.auto_renew, cert.source);
        const run = createRun({
          action: "configure",
          trigger: "manual",
          status: "succeeded",
          stage: "validate",
          certificate_id: cert.id,
          before_version_id: cert.current_version_id,
          after_version_id: cert.current_version_id,
          stages: [{ stage: "validate", status: "succeeded" }],
        });
        cert.last_run_id = run.id;
        cert.last_run = structuredClone(run);
        const receipt: Receipt = { status: 200, resource_id: cert.id };
        recordCertReceipt(options, receipt);
        return { data: receipt };
      }

      const nextName = String(body.name ?? cert.name).trim();
      const nextPrimary = String(body.primary_domain ?? cert.primary_domain).trim().toLowerCase();
      const nextDomains = normalizeDomains(nextPrimary, body.additional_domains);
      const nextAlg = body.key_algorithm === "rsa_2048" ? "rsa_2048" : "ec_p256";
      const nextAccountId = String(body.account_id ?? cert.account_id ?? "").trim();
      const nextDefaultCredId = String(body.default_credential_id ?? cert.default_credential_id ?? "").trim();
      const nextAuto = body.auto_renew === undefined ? cert.auto_renew : Boolean(body.auto_renew);
      const nextDays = Math.max(1, Number(body.renew_before_days ?? cert.renew_before_days) || 15);

      const blockers: string[] = [];
      const acc = accounts.get(nextAccountId);
      if (!acc || acc.status !== "active") blockers.push("identity_changed");
      const resolved = resolveDnsBindings(nextDomains, nextDefaultCredId, body.dns_bindings);
      for (const b of resolved.blockers) if (!blockers.includes(b)) blockers.push(b);

      const fingerprint = JSON.stringify({
        certRev: cert.revision,
        nextName,
        nextDomains,
        nextAlg,
        nextAccountId,
        nextDefaultCredId,
        dns_bindings: body.dns_bindings ?? [],
        nextAuto,
        nextDays,
      });
      if (isPreview) {
        return {
          data: createPreview("configure-full", cert.id, fingerprint, {
            scope: {
              ...toDefinition(cert),
              name: nextName,
              source: "acme",
              primary_domain: nextPrimary,
              additional_domains: nextDomains.filter((d) => d !== nextPrimary),
              key_algorithm: nextAlg,
              account_id: nextAccountId,
              default_credential_id: nextDefaultCredId,
              dns_bindings: resolved.bindings,
              auto_renew: nextAuto,
              renew_before_days: nextDays,
              environment: acc?.environment ?? "production",
              pending_materials: false,
            },
            warnings: resolved.warnings,
            blockers,
          }),
        };
      }
      consumePreview(body.confirm_token, "configure-full", cert.id, fingerprint);
      cert.name = nextName;
      cert.source = "acme";
      cert.primary_domain = nextPrimary;
      cert.additional_domains = nextDomains.filter((d) => d !== nextPrimary);
      cert.key_algorithm = nextAlg;
      cert.account_id = nextAccountId;
      cert.default_credential_id = nextDefaultCredId;
      cert.dns_bindings = resolved.bindings;
      cert.auto_renew = nextAuto;
      cert.renew_before_days = nextDays;
      cert.revision++;
      cert.renewal_state = computeRenewalState(cert);
      cert.renew_at = computeRenewAt(cert.current_version, cert.renew_before_days, cert.auto_renew, cert.source);
      const run = createRun({
        action: "configure",
        trigger: "manual",
        status: "succeeded",
        stage: "validate",
        certificate_id: cert.id,
        account_id: cert.account_id,
        before_version_id: cert.current_version_id,
        after_version_id: cert.current_version_id,
        stages: [{ stage: "validate", status: "succeeded" }],
      });
      cert.last_run_id = run.id;
      cert.last_run = structuredClone(run);
      const receipt: Receipt = { status: 200, resource_id: cert.id };
      recordCertReceipt(options, receipt);
      return { data: receipt };
    }

    // POST /certificates/:id/renew(/preview)
    if (second === "renew") {
      const blockers: string[] = [];
      if (cert.source !== "acme") blockers.push("identity_changed");
      if (hasPendingCertRun(cert.id)) blockers.push("busy");
      const acc = cert.account_id ? accounts.get(cert.account_id) : undefined;
      if (!acc || acc.status !== "active") blockers.push("identity_changed");
      for (const cid of extractCredentialIdsFromCert(cert)) {
        const cred = cloudflare.get(cid);
        if (!cred || !cred.enabled) {
          if (!blockers.includes("credential_denied")) blockers.push("credential_denied");
        }
      }
      const fingerprint = JSON.stringify({ certRev: cert.revision, action: "renew" });
      if (isPreview) {
        return {
          data: createPreview("renew", cert.id, fingerprint, {
            scope: {
              ...toDefinition(cert),
              environment: acc?.environment ?? "production",
              pending_materials: false,
            },
            warnings: [],
            blockers,
          }),
        };
      }
      consumePreview(body.confirm_token, "renew", cert.id, fingerprint);
      const run = startAcmeRun(cert, "renew", "manual");
      cert.revision++;
      const receipt: Receipt = { status: 202, resource_id: cert.id, run_id: run.id };
      recordCertReceipt(options, receipt);
      return { data: receipt };
    }

    // POST /certificates/:id/restore(/preview)
    if (second === "restore") {
      const versionId = String(body.version_id ?? "");
      const targetVersion = cert.versions.find((v) => v.id === versionId);
      const blockers: string[] = [];
      if (!targetVersion || !targetVersion.can_restore || targetVersion.id === cert.current_version_id) {
        blockers.push("not_restorable");
      }
      const fingerprint = JSON.stringify({ certRev: cert.revision, action: "restore", versionId });
      if (isPreview) {
        return {
          data: createPreview("restore", cert.id, fingerprint, {
            scope: {
              ...toDefinition(cert),
              candidate: targetVersion ? structuredClone(targetVersion) : undefined,
              pending_materials: false,
            },
            warnings: cert.source === "acme" ? ["恢复历史版本后将自动暂停自动续签，请确认后按需重新开启。"] : [],
            blockers,
          }),
        };
      }
      consumePreview(body.confirm_token, "restore", cert.id, fingerprint);
      const beforeId = cert.current_version_id;
      cert.current_version_id = targetVersion!.id;
      cert.current_version = targetVersion!;
      cert.directory_state = "consistent";
      cert.auto_renew = false;
      cert.renewal_state = computeRenewalState(cert);
      cert.renew_at = null;
      cert.revision++;
      refreshVersionProtections(cert, hasPendingCertRun(cert.id));
      const run = createRun({
        action: "restore",
        trigger: "manual",
        status: "succeeded",
        stage: "publish",
        certificate_id: cert.id,
        before_version_id: beforeId,
        after_version_id: targetVersion!.id,
        stages: [
          { stage: "validate", status: "succeeded" },
          { stage: "publish", status: "succeeded" },
        ],
      });
      cert.last_run_id = run.id;
      cert.last_run = structuredClone(run);
      triggerAutoSyncForCert(cert);
      const receipt: Receipt = { status: 202, resource_id: cert.id, run_id: run.id };
      recordCertReceipt(options, receipt);
      return { data: receipt };
    }

    // POST /certificates/:id/delete(/preview)
    if (second === "delete") {
      const targets = syncTargetsForCert(cert.id);
      const blockers: string[] = [];
      if (targets.length > 0) blockers.push("sync_targets_exist");
      if (hasPendingCertRun(cert.id)) blockers.push("operation_pending");
      if (cert.cleanup_state === "failed" || cert.cleanup_state === "pending") {
        blockers.push("cleanup_pending");
      }
      const fingerprint = JSON.stringify({ certRev: cert.revision, action: "delete" });
      if (isPreview) {
        return {
          data: createPreview("delete", cert.id, fingerprint, {
            scope: {
              ...toDefinition(cert),
              versions: cert.versions.map((v) => structuredClone(v)),
              pending_materials: hasPendingCertRun(cert.id),
              sync_target_ids: targets.map((t) => t.id),
            },
            warnings: [],
            blockers,
          }),
        };
      }
      consumePreview(body.confirm_token, "delete", cert.id, fingerprint);
      if (body.confirm_directory_name !== cert.directory_name) {
        validation("confirm_directory_name", "mismatch", "请输入完整目录名以确认彻底删除。");
      }
      const run = createRun({
        action: "delete",
        trigger: "manual",
        status: "succeeded",
        stage: "cleanup",
        certificate_id: cert.id,
        before_version_id: cert.current_version_id,
        after_version_id: null,
        cleanup_state: "completed",
        stages: [{ stage: "cleanup", status: "succeeded" }],
      });
      certs.delete(cert.id);
      const receipt: Receipt = { status: 202, resource_id: cert.id, run_id: run.id };
      recordCertReceipt(options, receipt);
      return { data: receipt };
    }

    unsupported();
  }

  function handle(
    pathname: string,
    method: string,
    body: Record<string, unknown>,
    searchParams: URLSearchParams,
    options: RequestInit,
  ): Envelope<unknown> {
    const segments = pathname.split("/").filter(Boolean);
    const group = segments[0];
    if (group === "certificate-settings" && segments.length === 1) {
      return handleSettings(method, body);
    }
    if (group === "certificate-accounts") {
      return handleAccounts(segments, method, body, searchParams, options);
    }
    if (group === "certificates") {
      return handleCerts(segments, method, body, searchParams, options);
    }
    if (group === "certificate-runs") {
      return handleRuns(segments, method, body, searchParams, options);
    }
    if (group === "certificate-requests" && segments.length === 2 && method === "GET") {
      const key = decodeURIComponent(segments[1]);
      return { data: certReceipts.get(key) ?? cloudflare.getReceipt(key) ?? { status: 0 } };
    }
    if (group === "certificate-sync-requests" && segments.length === 2 && method === "GET") {
      const key = decodeURIComponent(segments[1]);
      return { data: syncReceipts.get(key) ?? { status: 0 } };
    }
    unsupported();
  }

  return {
    advance,
    syncTargetsForServer,
    getReferencesForCredential,
    hasActiveRunForCredential,
    handle,
  };
}

export type PrototypeCertificates = ReturnType<typeof createCertificates>;
