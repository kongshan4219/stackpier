import { sha256 } from "@noble/hashes/sha2.js";
import { bytesToHex } from "@noble/hashes/utils.js";
import { ApiError, type Envelope } from "./api";
import type { Batch } from "./backup-batches";
import type { Plan } from "./backup-plan-editor";
import type { BackupRecord } from "./backup-records";
import type { BackupImpact } from "./backup-workload";
import { maxEditableBytes, utf8Size } from "./editor-file";
import type { ProjectWorkload } from "./instance-editor";
import type { Manifest, Project } from "./projects";
import type { TemplateOperation } from "./template-operation";
import type { Task } from "./types";

const maxArtifactSizeBytes = 1073741824;
const reservedNames = new Set([".history", ".stackpier-scan", ".stackpier-lock", "version.json", ".pruned"]);
const uuidPattern = /^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$/i;
const encoder = new TextEncoder();
const nowIso = () => new Date().toISOString();

type WorkingNode =
  | { type: "directory" }
  | { type: "file"; content: string; version: number; sha256: string; conflictOnce?: boolean };

type RegisteredEntry = {
  path: string;
  type: "directory" | "file";
  sha256?: string;
  content?: string;
};

type RegisteredVersion = {
  version: number;
  state: "complete" | "pruned" | "damaged" | "incomplete";
  entries: RegisteredEntry[];
  snapshotDigest: string;
  hasBackupScript: boolean;
  hasRestoreScript: boolean;
  sizeBytes: number;
};

type TemplateRecord = {
  template_id: string;
  template_name: string;
  locked: boolean;
  auto_scan: boolean;
  directory_missing: boolean;
  problem?: string;
  deployment_relations_verified: boolean;
  workingTree: Map<string, WorkingNode>;
  versions: RegisteredVersion[];
};

type TemplateVersionStatus = {
  template_id: string;
  template_version: number;
  status: string;
  has_backup_script: boolean;
  has_restore_script: boolean;
  security_config_digest?: string;
  reasons?: string[];
};

type UploadEntryManifest = {
  path: string;
  type: "directory" | "file";
  file_index?: number;
};

type PendingOperation = {
  id: string;
  startedAt: number;
  durationMs: number;
  operation: TemplateOperation;
  onComplete?: () => void;
};

type UploadPreviewToken = {
  name: string;
  expiresAt: number;
  requiresOverwrite: boolean;
  existingId?: string;
  fingerprint: string;
};

type EntryPreviewToken = {
  templateId: string;
  path: string;
  type: string;
  fingerprint: string;
  expiresAt: number;
};

type DeletePreviewToken = {
  templateId: string;
  fingerprint: string;
  expiresAt: number;
};

type CleanupPreviewToken = {
  templateId: string;
  fingerprint: string;
  expiresAt: number;
};

type CreateProjectsOptions = {
  workloads: ProjectWorkload[];
  tasks: Task[];
  records: BackupRecord[];
  plans: Plan[];
  batches: Batch[];
  scene: string;
};

function unsupported(): never {
  throw new ApiError(501, "NOT_SIMULATED", "原型未模拟此操作，未连接真实服务。");
}

function conflict(reason: string, message: string): never {
  throw new ApiError(409, "CONFLICT", message, { reason });
}

function invalid(reason: string, message = "输入参数无效。"): never {
  throw new ApiError(400, "VALIDATION_ERROR", message, { reason });
}

function computeHash(text: string): string {
  return bytesToHex(sha256(encoder.encode(text)));
}

function computeSnapshotDigest(entries: { path: string; type: "directory" | "file"; sha256?: string }[]): string {
  const sorted = [...entries].sort((a, b) => a.path.localeCompare(b.path));
  const payload = sorted.map((e) => (e.type === "directory" ? `d:${e.path}` : `f:${e.path}:${e.sha256 ?? ""}`)).join("\n");
  return computeHash(payload);
}

function treeToEntries(tree: Map<string, WorkingNode>): RegisteredEntry[] {
  const entries: RegisteredEntry[] = [];
  for (const [path, node] of tree.entries()) {
    if (node.type === "directory") {
      entries.push({ path, type: "directory" });
    } else {
      entries.push({ path, type: "file", sha256: node.sha256, content: node.content });
    }
  }
  return entries.sort((a, b) => a.path.localeCompare(b.path));
}

function treeSizeBytes(tree: Map<string, WorkingNode>): number {
  let total = 0;
  for (const node of tree.values()) {
    if (node.type === "file") total += utf8Size(node.content);
  }
  return total;
}

function validateTemplateName(raw: unknown): string {
  if (typeof raw !== "string") invalid("invalid_name", "请输入有效的模板名称。");
  const name = raw.trim();
  if (!name || name === "." || name === ".." || /[\\/:]/.test(name) || reservedNames.has(name) || uuidPattern.test(name)) {
    invalid("invalid_name", "请输入有效的模板名称，避免使用 UUID、保留名称、路径分隔符和冒号。");
  }
  return name;
}

function normalizeRelativePath(raw: unknown, allowRoot = false): string {
  if (typeof raw !== "string") invalid("invalid_path", "路径无效。");
  if (allowRoot && raw === ".") return ".";
  if (!raw || raw.startsWith("/") || raw.endsWith("/") || raw.includes("\\") || raw.includes("\0")) {
    invalid("invalid_path", "路径无效。");
  }
  const parts = raw.split("/");
  if (parts.some((seg) => !seg || seg === "." || seg === ".." || reservedNames.has(seg))) {
    invalid("invalid_path", "路径无效或包含平台保留内容。");
  }
  return parts.join("/");
}

function validateEntryName(raw: unknown): string {
  if (typeof raw !== "string") invalid("invalid_path", "名称无效。");
  if (!raw || raw === "." || raw === ".." || /[\\/:]/.test(raw) || raw.includes("\0") || reservedNames.has(raw)) {
    invalid("invalid_path", "名称无效或包含平台保留内容。");
  }
  return raw;
}

function parentDirs(path: string): string[] {
  const parts = path.split("/");
  const out: string[] = [];
  for (let i = 1; i < parts.length; i++) {
    out.push(parts.slice(0, i).join("/"));
  }
  return out;
}

function ensureParents(tree: Map<string, WorkingNode>, path: string) {
  for (const dir of parentDirs(path)) {
    if (!tree.has(dir)) tree.set(dir, { type: "directory" });
  }
}

function makeFileNode(content: string, version = 1, conflictOnce = false): WorkingNode {
  return { type: "file", content, version, sha256: computeHash(content), ...(conflictOnce && { conflictOnce }) };
}

function makeTree(files: Record<string, string>, dirs: string[] = [], conflictFiles: string[] = []): Map<string, WorkingNode> {
  const conflictSet = new Set(conflictFiles);
  const tree = new Map<string, WorkingNode>();
  for (const dir of dirs) {
    ensureParents(tree, dir);
    tree.set(dir, { type: "directory" });
  }
  for (const [path, content] of Object.entries(files)) {
    ensureParents(tree, path);
    tree.set(path, makeFileNode(content, 1, conflictSet.has(path)));
  }
  return tree;
}

function freezeVersion(version: number, tree: Map<string, WorkingNode>, state: RegisteredVersion["state"] = "complete"): RegisteredVersion {
  const entries = treeToEntries(tree);
  return {
    version,
    state,
    entries,
    snapshotDigest: computeSnapshotDigest(entries),
    hasBackupScript: tree.get("backup.sh")?.type === "file",
    hasRestoreScript: tree.get("restore.sh")?.type === "file",
    sizeBytes: treeSizeBytes(tree),
  };
}

function treeDigest(tree: Map<string, WorkingNode>): string {
  return computeSnapshotDigest(treeToEntries(tree));
}

function hasRegularFile(tree: Map<string, WorkingNode>): boolean {
  for (const node of tree.values()) {
    if (node.type === "file") return true;
  }
  return false;
}

async function readBlobText(blob: Blob): Promise<string> {
  if (typeof blob.text === "function") return blob.text();
  return new Promise<string>((resolve, reject) => {
    const reader = new FileReader();
    reader.onload = () => resolve(String(reader.result ?? ""));
    reader.onerror = () => reject(reader.error ?? new Error("无法读取上传文件内容。"));
    reader.readAsText(blob);
  });
}

function formatEditToken(templateId: string, path: string, version: number, hash: string): string {
  return `${templateId}:${path}:${version}:${hash.slice(0, 12)}`;
}

function parseJsonBody(options: RequestInit): Record<string, unknown> {
  if (typeof options.body !== "string") return {};
  try {
    const parsed: unknown = JSON.parse(options.body);
    return parsed && typeof parsed === "object" && !Array.isArray(parsed) ? (parsed as Record<string, unknown>) : {};
  } catch {
    return {};
  }
}

export function createProjects({ workloads, tasks, records, plans, batches, scene }: CreateProjectsOptions) {
  const templates = new Map<string, TemplateRecord>();
  const operations = new Map<string, PendingOperation>();
  const uploadTokens = new Map<string, UploadPreviewToken>();
  const entryTokens = new Map<string, EntryPreviewToken>();
  const deleteTokens = new Map<string, DeletePreviewToken>();
  const cleanupTokens = new Map<string, CleanupPreviewToken>();
  let seq = 0;
  let tokenSeq = 0;
  let opSeq = 0;

  const baseVersion = workloads.find((w) => w.latest_version != null)?.latest_version ?? Date.now() - 3600_000;
  const prevVersion = baseVersion - 86_400_000;

  if (scene !== "empty") {
    const webPrevTree = makeTree({
      "compose.yaml": "services:\n  web:\n    image: nginx:1.26-alpine\n    ports:\n      - \"8080:80\"\n",
      "backup.sh": "#!/bin/sh\nset -eu\necho \"[prototype] backing up web v1\"\n",
      "restore.sh": "#!/bin/sh\nset -eu\necho \"[prototype] restoring web v1\"\n",
      ".env": "APP_ENV=production\nLOG_LEVEL=info\n",
      "conflict.conf": "# prototype conflict sample\nworker_connections 512;\n",
      "config/app.yaml": "app:\n  name: web\n  version: \"1\"\n",
    });
    const webBaseTree = makeTree({
      "compose.yaml": "services:\n  web:\n    image: nginx:1.27-alpine\n    ports:\n      - \"8080:80\"\n    volumes:\n      - ./config/app.yaml:/etc/web/app.yaml:ro\n",
      "backup.sh": "#!/bin/sh\nset -eu\necho \"[prototype] backing up web v2\"\n",
      "restore.sh": "#!/bin/sh\nset -eu\necho \"[prototype] restoring web v2\"\n",
      ".env": "APP_ENV=production\nLOG_LEVEL=info\n",
      "conflict.conf": "# prototype conflict sample\nworker_connections 1024;\n",
      "config/app.yaml": "app:\n  name: web\n  version: \"2\"\n",
    });
    const webWorkingTree = makeTree(
      {
        "compose.yaml": "services:\n  web:\n    image: nginx:1.27-alpine\n    ports:\n      - \"8080:80\"\n    volumes:\n      - ./config/app.yaml:/etc/web/app.yaml:ro\n",
        "backup.sh": "#!/bin/sh\nset -eu\necho \"[prototype] backing up web v2\"\n",
        "restore.sh": "#!/bin/sh\nset -eu\necho \"[prototype] restoring web v2\"\n",
        ".env": "APP_ENV=production\nLOG_LEVEL=info\n",
        "conflict.conf": "# prototype conflict sample\nworker_connections 1024;\n",
        "config/app.yaml": "app:\n  name: web\n  version: \"2\"\n  # working directory change (unregistered)\n",
      },
      [],
      ["conflict.conf"],
    );

    const gatewayTree = makeTree({
      "compose.yaml": "services:\n  gateway:\n    image: nginx:1.27-alpine\n    ports:\n      - \"80:80\"\n      - \"443:443\"\n",
      "nginx/default.conf": "server {\n  listen 80;\n  location / { return 200 \"ok\\n\"; }\n}\n",
      "backup.sh": "#!/bin/sh\nset -eu\necho \"[prototype] backing up gateway\"\n",
    });

    const reportTree = makeTree({
      "run.sh": "#!/bin/sh\nset -eu\necho \"[prototype] generating report\"\n",
      "config/report.toml": "[report]\nretention_days = 14\n",
    });

    const workerTree = makeTree({
      "bin/worker": "#!/bin/sh\necho \"[prototype] worker binary placeholder\"\n",
      "config/worker.env": "WORKER_CONCURRENCY=4\n",
      "README.md": "# worker\n\n原型示例二进制服务模板。\n",
    });

    const dbBackupTree = makeTree({
      "run.sh": "#!/bin/sh\nset -eu\necho \"[prototype] scheduled db backup\"\n",
      "backup.sh": "#!/bin/sh\nset -eu\necho \"[prototype] exporting db snapshot\"\n",
      "restore.sh": "#!/bin/sh\nset -eu\necho \"[prototype] restoring db snapshot\"\n",
    });

    const collectTree = makeTree({
      "run.sh": "#!/bin/sh\nset -eu\necho \"[prototype] collector started\"\n",
      "collector.yaml": "pipeline:\n  flush_interval: 10s\n",
    });

    const sandboxTree = makeTree(
      {
        "compose.yaml": "services:\n  sandbox:\n    image: alpine:3.20\n    command: [\"sleep\", \"infinity\"]\n",
        "config/app.env": "MODE=sandbox\n",
        "backup.sh": "#!/bin/sh\nset -eu\necho \"[prototype] backing up sandbox\"\n",
      },
      ["empty-dir"],
    );

    const missingTree = makeTree({
      "compose.yaml": "services:\n  legacy:\n    image: alpine:3.19\n",
      "README.md": "# missing-template\n\n模拟目录已缺失但保留索引和历史版本的模板。\n",
    });

    const initial: TemplateRecord[] = [
      {
        template_id: "web",
        template_name: "web",
        locked: false,
        auto_scan: true,
        directory_missing: false,
        deployment_relations_verified: true,
        workingTree: webWorkingTree,
        versions: [freezeVersion(baseVersion, webBaseTree), freezeVersion(prevVersion, webPrevTree)],
      },
      {
        template_id: "gateway",
        template_name: "gateway",
        locked: false,
        auto_scan: true,
        directory_missing: false,
        deployment_relations_verified: true,
        workingTree: gatewayTree,
        versions: [freezeVersion(baseVersion, gatewayTree)],
      },
      {
        template_id: "report",
        template_name: "report",
        locked: false,
        auto_scan: false,
        directory_missing: false,
        deployment_relations_verified: true,
        workingTree: reportTree,
        versions: [freezeVersion(baseVersion, reportTree)],
      },
      {
        template_id: "worker",
        template_name: "worker",
        locked: false,
        auto_scan: false,
        directory_missing: false,
        deployment_relations_verified: true,
        workingTree: workerTree,
        versions: [freezeVersion(baseVersion, workerTree)],
      },
      {
        template_id: "db-backup",
        template_name: "db-backup",
        locked: false,
        auto_scan: false,
        directory_missing: false,
        deployment_relations_verified: true,
        workingTree: dbBackupTree,
        versions: [freezeVersion(baseVersion, dbBackupTree)],
      },
      {
        template_id: "collect",
        template_name: "collect",
        locked: false,
        auto_scan: false,
        directory_missing: false,
        deployment_relations_verified: true,
        workingTree: collectTree,
        versions: [freezeVersion(baseVersion, collectTree)],
      },
      {
        template_id: "sandbox-app",
        template_name: "sandbox-app",
        locked: false,
        auto_scan: false,
        directory_missing: false,
        deployment_relations_verified: true,
        workingTree: sandboxTree,
        versions: [],
      },
      {
        template_id: "missing-template",
        template_name: "missing-template",
        locked: false,
        auto_scan: false,
        directory_missing: true,
        deployment_relations_verified: true,
        workingTree: new Map(),
        versions: [freezeVersion(baseVersion, missingTree)],
      },
    ];

    for (const tpl of initial) templates.set(tpl.template_id, tpl);
  }

  function resolve(ref: string): TemplateRecord | undefined {
    const direct = templates.get(ref);
    if (direct) return direct;
    for (const tpl of templates.values()) {
      if (tpl.template_name === ref) return tpl;
    }
    return undefined;
  }

  function requireTemplate(ref: string): TemplateRecord {
    const tpl = resolve(ref);
    if (!tpl) throw new ApiError(404, "NOT_FOUND", "当前场景中没有此项目模板。");
    return tpl;
  }

  function latestRegistered(tpl: TemplateRecord): RegisteredVersion | undefined {
    return tpl.versions[0];
  }

  function hasUpdates(tpl: TemplateRecord): boolean {
    if (tpl.directory_missing) return false;
    const latest = latestRegistered(tpl);
    if (!latest) return hasRegularFile(tpl.workingTree) || tpl.workingTree.size > 0;
    return treeDigest(tpl.workingTree) !== latest.snapshotDigest;
  }

  function toProject(tpl: TemplateRecord): Project {
    const latest = latestRegistered(tpl);
    return {
      template_id: tpl.template_id,
      template_name: tpl.template_name,
      latest_version: latest?.version ?? null,
      locked: tpl.locked,
      auto_scan: tpl.auto_scan,
      directory_missing: tpl.directory_missing,
      ...(tpl.problem && { problem: tpl.problem }),
      has_updates: hasUpdates(tpl),
      deployment_relations_verified: tpl.deployment_relations_verified,
    };
  }

  function templateWorkloads(tpl: TemplateRecord): ProjectWorkload[] {
    return workloads.filter(
      (w) => (w.template_id && w.template_id === tpl.template_id) || (!w.template_id && w.template_name === tpl.template_name),
    );
  }

  function backupImpact(tpl: TemplateRecord): BackupImpact {
    const refs = templateWorkloads(tpl);
    const workloadIds = new Set(refs.map((w) => w.id));
    const retainedRecords = records.filter(
      (r) =>
        r.status !== "deleted" &&
        (r.template_id === tpl.template_id || r.template_name === tpl.template_name || (r.workload_id && workloadIds.has(r.workload_id))),
    ).length;
    const affectedPlans = plans.filter((p) =>
      p.groups.some((g) =>
        g.members.some((m) => workloadIds.has(m.workload_id) || m.source?.template_name === tpl.template_name),
      ),
    ).length;
    let activeClaims = 0;
    for (const batch of batches) {
      if (batch.status !== "running") continue;
      for (const item of batch.items) {
        if (workloadIds.has(item.workload_id) || item.source.template_name === tpl.template_name) activeClaims++;
      }
    }
    const pendingRestores = refs.filter(
      (w) => w.initial_backup && !["consumed", "abandoned"].includes(w.initial_backup.phase),
    ).length;
    return {
      retained_records: retainedRecords,
      original_version_dependencies: retainedRecords,
      affected_plans: affectedPlans,
      active_claims: activeClaims,
      unretrieved: 0,
      pending_restores: pendingRestores,
    };
  }

  function stateFingerprint(tpl: TemplateRecord): string {
    const refs = templateWorkloads(tpl).map((w) => `${w.id}:${w.deployed_version ?? ""}:${w.config_revision}`).sort();
    const activeTaskIds = tasks
      .filter((t) => (t.status === "running" || t.status === "pending") && (t.template_name === tpl.template_name || templateWorkloads(tpl).some((w) => w.id === t.workload_id)))
      .map((t) => t.id)
      .sort();
    const impact = backupImpact(tpl);
    return JSON.stringify({
      id: tpl.template_id,
      name: tpl.template_name,
      missing: tpl.directory_missing,
      locked: tpl.locked,
      latest: latestRegistered(tpl)?.version ?? null,
      digest: tpl.directory_missing ? "" : treeDigest(tpl.workingTree),
      refs,
      activeTaskIds,
      claims: impact.active_claims,
      restores: impact.pending_restores,
    });
  }

  function versionBackupStatus(ref: string, version: number | null | undefined): TemplateVersionStatus | undefined {
    const tpl = resolve(ref);
    if (!tpl || version == null) return undefined;
    const found = tpl.versions.find((v) => v.version === version);
    if (!found) return undefined;
    const available = found.state === "complete" && found.hasBackupScript;
    const reasons: string[] = [];
    if (found.state !== "complete") reasons.push("snapshot_unavailable");
    if (!found.hasBackupScript) reasons.push("script_missing");
    return {
      template_id: tpl.template_id,
      template_version: found.version,
      status: available ? "available" : "unavailable",
      has_backup_script: found.hasBackupScript,
      has_restore_script: found.hasRestoreScript,
      security_config_digest: found.snapshotDigest.slice(0, 16),
      ...(reasons.length && { reasons }),
    };
  }

  function backupConfigView(tpl: TemplateRecord) {
    return {
      config: {
        template_id: tpl.template_id,
        revision: 1,
        enabled: tpl.versions.some((v) => v.hasBackupScript),
        run_as: "root",
        requires_running: false,
        container_access: true,
        env_names: [],
        timeout_sec: 3600,
        max_bytes: maxArtifactSizeBytes,
        updated_at: nowIso(),
      },
      limits: {
        max_item_bytes: maxArtifactSizeBytes * 4,
        max_entries: 100000,
        export_timeout_sec: 3600,
        fetch_concurrency: 2,
      },
      versions: tpl.versions
        .map((v) => versionBackupStatus(tpl.template_id, v.version))
        .filter((item): item is TemplateVersionStatus => !!item),
    };
  }

  function restoreOptions(record: BackupRecord) {
    if (record.status !== "available") {
      throw new ApiError(409, "PROTOTYPE_CONFLICT", "当前备份不可用于恢复。");
    }
    const tpl = resolve(record.template_id) ?? (record.template_name ? resolve(record.template_name) : undefined);
    const completeVersions = tpl ? tpl.versions.filter((v) => v.state === "complete") : [];
    const matching = completeVersions.find((v) => v.version === record.version);
    const ordered = matching
      ? [matching, ...completeVersions.filter((v) => v.version !== record.version)]
      : completeVersions;
    const candidates = ordered.map((v) => ({
      template_id: tpl?.template_id ?? record.template_id,
      target_version: v.version,
      supports_script_restore: v.hasRestoreScript,
      supports_extract_restore: true,
      script_status: v.hasRestoreScript ? "available" : "restore_script_missing",
    }));
    const recommended = matching?.version ?? candidates[0]?.target_version;
    return {
      version: record.version,
      template_id: tpl?.template_id ?? record.template_id,
      snapshot_available: !!matching,
      ...(recommended != null && { recommended_version: recommended }),
      candidates,
      ...(!candidates.length && { reason: tpl?.directory_missing ? "directory_missing" : "snapshot_unavailable" }),
    };
  }

  function diffVersions(ref: string, fromVersion: number | null | undefined, toVersion: number | null | undefined) {
    const tpl = resolve(ref);
    if (!tpl || toVersion == null) return { added: 0, modified: 0, deleted: 0 };
    const target = tpl.versions.find((v) => v.version === toVersion);
    if (!target) return { added: 0, modified: 0, deleted: 0 };
    const source = fromVersion != null ? tpl.versions.find((v) => v.version === fromVersion) : undefined;
    const before = new Map((source?.entries ?? []).filter((e) => e.type === "file").map((e) => [e.path, e.sha256 ?? ""]));
    const after = new Map(target.entries.filter((e) => e.type === "file").map((e) => [e.path, e.sha256 ?? ""]));
    let added = 0;
    let modified = 0;
    let deleted = 0;
    for (const [path, hash] of after) {
      if (!before.has(path)) added++;
      else if (before.get(path) !== hash) modified++;
    }
    for (const path of before.keys()) {
      if (!after.has(path)) deleted++;
    }
    return { added, modified, deleted };
  }

  function isTemplateBusy(tpl: TemplateRecord): boolean {
    for (const pending of operations.values()) {
      if (pending.operation.status !== "running" && pending.operation.status !== "pending") continue;
      if (pending.operation.kind === "scan_all") return true;
      if (pending.operation.template_id === tpl.template_id || pending.operation.template_name === tpl.template_name) {
        return true;
      }
    }
    return false;
  }

  function scanSingleResult(tpl: TemplateRecord): { result: "registered" | "unchanged" | "failed"; reason?: string } {
    if (tpl.directory_missing) return { result: "failed", reason: "directory_missing" };
    if (tpl.locked) return { result: "failed", reason: "locked" };
    if (scene === "failed" || tpl.workingTree.has("scan-fail.err")) return { result: "failed", reason: "read_failed" };
    if (!hasRegularFile(tpl.workingTree)) return { result: "failed", reason: "empty_project" };
    const latest = latestRegistered(tpl);
    if (latest && treeDigest(tpl.workingTree) === latest.snapshotDigest) {
      return { result: "unchanged" };
    }
    const nextVersion = Math.max(Date.now(), (latest?.version ?? 0) + 1);
    tpl.versions.unshift(freezeVersion(nextVersion, tpl.workingTree, "complete"));
    for (const w of templateWorkloads(tpl)) {
      w.latest_version = nextVersion;
    }
    return { result: "registered" };
  }

  function startScan(targets: TemplateRecord[], kind: "scan" | "scan_all"): { operation_id: string } {
    const id = "tpl-op-" + ++opSeq;
    const operation: TemplateOperation = {
      kind,
      ...(kind === "scan" && targets[0] && { template_id: targets[0].template_id, template_name: targets[0].template_name }),
      status: "running",
      total: targets.length,
      processed: 0,
      counts: { registered: 0, unchanged: 0, skipped: 0, failed: 0 },
      items: targets.map((t) => ({ template_name: t.template_name, result: "running" })),
    };
    const pending: PendingOperation = {
      id,
      startedAt: Date.now(),
      durationMs: 350,
      operation,
      onComplete() {
        const counts = { registered: 0, unchanged: 0, skipped: 0, failed: 0 };
        const items: TemplateOperation["items"] = [];
        for (const tpl of targets) {
          const outcome = scanSingleResult(tpl);
          counts[outcome.result]++;
          items.push({
            template_name: tpl.template_name,
            result: outcome.result,
            ...(outcome.reason && { reason: outcome.reason }),
          });
        }
        operation.status = "completed";
        operation.processed = targets.length;
        operation.counts = counts;
        operation.items = items;
      },
    };
    operations.set(id, pending);
    return { operation_id: id };
  }

  function startCleanup(tpl: TemplateRecord): { operation_id: string } {
    const id = "tpl-op-" + ++opSeq;
    const deployed = templateWorkloads(tpl)
      .map((w) => w.deployed_version)
      .filter((v): v is number => v != null);
    const earliestInUse = deployed.length ? Math.min(...deployed) : null;
    const candidates = earliestInUse != null
      ? tpl.versions.filter((v) => v.state === "complete" && v.version < earliestInUse)
      : [];
    const operation: TemplateOperation = {
      kind: "cleanup",
      template_id: tpl.template_id,
      template_name: tpl.template_name,
      cleanup_before_version: earliestInUse,
      status: "running",
      total: candidates.length,
      processed: 0,
      counts: {},
      items: candidates.map((v) => ({ version: v.version, result: "running" })),
    };
    const pending: PendingOperation = {
      id,
      startedAt: Date.now(),
      durationMs: 350,
      operation,
      onComplete() {
        if (scene === "failed") {
          operation.status = "interrupted";
          operation.reason = "storage_error";
          operation.items = candidates.map((v) => ({ version: v.version, result: "failed", reason: "storage_error" }));
          return;
        }
        if (earliestInUse == null) {
          operation.status = "completed";
          operation.reason = "no_deployment";
          operation.total = 0;
          operation.processed = 0;
          operation.items = [];
          return;
        }
        const items: TemplateOperation["items"] = [];
        for (const v of candidates) {
          v.state = "pruned";
          items.push({ version: v.version, result: "cleaned" });
        }
        operation.status = "completed";
        operation.processed = candidates.length;
        operation.items = items;
      },
    };
    operations.set(id, pending);
    return { operation_id: id };
  }

  function advance() {
    const now = Date.now();
    for (const pending of operations.values()) {
      if (pending.onComplete && now - pending.startedAt >= pending.durationMs) {
        const done = pending.onComplete;
        pending.onComplete = undefined;
        done();
      }
    }
  }

  function listFiles(tpl: TemplateRecord): Envelope<string[]> {
    if (tpl.directory_missing) conflict("directory_missing", "目录缺失，无法读取工作目录。");
    const files: string[] = [];
    const directories: string[] = [];
    for (const [path, node] of tpl.workingTree.entries()) {
      if (node.type === "directory") directories.push(path);
      else files.push(path);
    }
    files.sort((a, b) => a.localeCompare(b));
    directories.sort((a, b) => a.localeCompare(b));
    return {
      data: files,
      meta: { total: files.length, directories },
    };
  }

  function readFile(tpl: TemplateRecord, rawPath: string | null) {
    if (tpl.directory_missing) conflict("directory_missing", "目录缺失，无法读取文件。");
    if (tpl.locked) conflict("locked", "模板已锁定。");
    const path = normalizeRelativePath(rawPath ?? "");
    const node = tpl.workingTree.get(path);
    if (!node || node.type !== "file") {
      throw new ApiError(404, "NOT_FOUND", "当前工作目录中没有此文件。");
    }
    if (utf8Size(node.content) > maxEditableBytes) {
      invalid("too_large", "文件超过 256 KiB，无法在线编辑。");
    }
    return {
      path,
      content: node.content,
      edit_token: formatEditToken(tpl.template_id, path, node.version, node.sha256),
    };
  }

  function saveFile(tpl: TemplateRecord, body: Record<string, unknown>) {
    if (tpl.directory_missing) conflict("directory_missing", "目录缺失，无法保存文件。");
    if (tpl.locked) conflict("locked", "模板已锁定。");
    const path = normalizeRelativePath(body.path);
    if (typeof body.content !== "string") invalid("content", "文件内容必须为 UTF-8 文本。");
    if (utf8Size(body.content) > maxEditableBytes) {
      invalid("too_large", "文件超过 256 KiB，请缩减内容后保存。");
    }
    const node = tpl.workingTree.get(path);
    if (!node || node.type !== "file") {
      conflict("file_changed", "文件已变化，请先复制需要保留的修改，再重新读取文件。");
    }
    if (node.conflictOnce) {
      node.conflictOnce = false;
      node.version += 1;
      node.content = node.content.trimEnd() + "\n# external prototype update (version conflict simulation)\n";
      node.sha256 = computeHash(node.content);
      conflict("file_changed", "文件已变化，请先复制需要保留的修改，再重新读取文件。");
    }
    const currentToken = formatEditToken(tpl.template_id, path, node.version, node.sha256);
    if (typeof body.edit_token !== "string" || body.edit_token !== currentToken) {
      conflict("file_changed", "文件已变化，请先复制需要保留的修改，再重新读取文件。");
    }
    node.content = body.content;
    node.version += 1;
    node.sha256 = computeHash(body.content);
    return {
      path,
      content: node.content,
      edit_token: formatEditToken(tpl.template_id, path, node.version, node.sha256),
    };
  }

  function countSubtree(tpl: TemplateRecord, path: string, type: string): number {
    if (type !== "directory") return 1;
    const prefix = path + "/";
    let count = 0;
    for (const key of tpl.workingTree.keys()) {
      if (key.startsWith(prefix)) count++;
    }
    return count;
  }

  function changeEntry(tpl: TemplateRecord, body: Record<string, unknown>) {
    if (tpl.directory_missing) conflict("directory_missing", "目录缺失，无法修改工作目录。");
    if (tpl.locked) conflict("locked", "模板已锁定。");
    const action = String(body.action ?? "");
    const type = body.type === "directory" ? "directory" : "file";
    const path = normalizeRelativePath(body.path);
    if (action === "preview") {
      const node = tpl.workingTree.get(path);
      if (!node || node.type !== type) {
        throw new ApiError(404, "NOT_FOUND", "当前工作目录中没有此条目。");
      }
      const token = "entry-" + ++tokenSeq;
      const fingerprint = treeDigest(tpl.workingTree);
      entryTokens.set(token, { templateId: tpl.template_id, path, type, fingerprint, expiresAt: Date.now() + 300_000 });
      return { entry_token: token, count: countSubtree(tpl, path, type) };
    }
    if (action === "create") {
      if (tpl.workingTree.has(path)) conflict("entry_exists", "已存在同名文件或目录，请换个名称。");
      const name = path.split("/").pop()!;
      validateEntryName(name);
      ensureParents(tpl.workingTree, path);
      tpl.workingTree.set(path, type === "directory" ? { type: "directory" } : makeFileNode(""));
      return { created: true, path };
    }
    const tokenKey = typeof body.entry_token === "string" ? body.entry_token : "";
    const token = entryTokens.get(tokenKey);
    if (
      !token ||
      token.templateId !== tpl.template_id ||
      token.path !== path ||
      token.type !== type ||
      token.expiresAt <= Date.now() ||
      token.fingerprint !== treeDigest(tpl.workingTree)
    ) {
      conflict("preview_stale", "目录内容已变化，请重新打开操作确认。");
    }
    entryTokens.delete(tokenKey);
    const existing = tpl.workingTree.get(path);
    if (!existing || existing.type !== type) {
      conflict("preview_stale", "目录内容已变化，请重新打开操作确认。");
    }
    if (action === "rename") {
      const nextName = validateEntryName(body.new_name);
      const slash = path.lastIndexOf("/");
      const nextPath = slash >= 0 ? path.slice(0, slash + 1) + nextName : nextName;
      if (tpl.workingTree.has(nextPath)) conflict("entry_exists", "已存在同名文件或目录，请换个名称。");
      if (type === "directory") {
        const prefix = path + "/";
        const moved: [string, WorkingNode][] = [];
        for (const [key, node] of tpl.workingTree.entries()) {
          if (key === path) moved.push([nextPath, node]);
          else if (key.startsWith(prefix)) moved.push([nextPath + key.slice(path.length), node]);
        }
        for (const key of [...tpl.workingTree.keys()]) {
          if (key === path || key.startsWith(prefix)) tpl.workingTree.delete(key);
        }
        for (const [key, node] of moved) tpl.workingTree.set(key, node);
      } else {
        tpl.workingTree.delete(path);
        tpl.workingTree.set(nextPath, existing);
      }
      return { renamed: true, path: nextPath };
    }
    if (action === "delete") {
      if (type === "directory") {
        const prefix = path + "/";
        for (const key of [...tpl.workingTree.keys()]) {
          if (key === path || key.startsWith(prefix)) tpl.workingTree.delete(key);
        }
      } else {
        tpl.workingTree.delete(path);
      }
      return { deleted: true };
    }
    invalid("action", "不支持的目录操作。");
  }

  async function readUploadForm(options: RequestInit): Promise<{
    manifest: Record<string, unknown>;
    entries: UploadEntryManifest[];
    files: Map<number, Blob>;
  }> {
    if (!(options.body instanceof FormData)) {
      invalid("multipart", "上传请求必须使用 FormData。");
    }
    const rawManifest = options.body.get("manifest");
    if (typeof rawManifest !== "string") invalid("manifest", "缺少上传清单。");
    let manifest: Record<string, unknown>;
    try {
      manifest = JSON.parse(rawManifest) as Record<string, unknown>;
    } catch {
      invalid("manifest", "上传清单格式无效。");
    }
    const entries = Array.isArray(manifest.entries) ? (manifest.entries as UploadEntryManifest[]) : [];
    const files = new Map<number, Blob>();
    for (const [key, value] of options.body.entries()) {
      const match = /^file_(\d+)$/.exec(key);
      if (match && value instanceof Blob) {
        files.set(Number(match[1]), value);
      }
    }
    return { manifest, entries, files };
  }

  async function uploadEntry(tpl: TemplateRecord, parentParam: string | null, options: RequestInit) {
    if (tpl.directory_missing) conflict("directory_missing", "目录缺失，无法上传。");
    if (tpl.locked) conflict("locked", "模板已锁定。");
    const parent = normalizeRelativePath(parentParam ?? ".", true);
    if (parent !== "." && tpl.workingTree.get(parent)?.type !== "directory") {
      throw new ApiError(404, "NOT_FOUND", "目标目录不存在。");
    }
    const { entries, files } = await readUploadForm(options);
    if (!entries.length) invalid("empty_project", "上传清单为空。");
    const staged: { targetPath: string; entry: UploadEntryManifest }[] = [];
    let totalSize = 0;
    for (const entry of entries) {
      const rel = normalizeRelativePath(entry.path);
      const targetPath = parent === "." ? rel : parent + "/" + rel;
      if (tpl.workingTree.has(targetPath)) {
        conflict("entry_exists", "已存在同名文件或目录，请换个名称。");
      }
      staged.push({ targetPath, entry });
    }
    const contents = new Map<string, string>();
    for (const { targetPath, entry } of staged) {
      if (entry.type === "file") {
        const blob = entry.file_index != null ? files.get(entry.file_index) : undefined;
        if (!blob) invalid("multipart", "缺少上传文件 " + targetPath);
        totalSize += blob.size;
        if (totalSize > maxArtifactSizeBytes) invalid("too_large", "上传内容超过大小上限。");
        contents.set(targetPath, await readBlobText(blob));
      }
    }
    for (const { targetPath, entry } of staged) {
      ensureParents(tpl.workingTree, targetPath);
      if (entry.type === "directory") {
        tpl.workingTree.set(targetPath, { type: "directory" });
      } else {
        tpl.workingTree.set(targetPath, makeFileNode(contents.get(targetPath) ?? ""));
      }
    }
    return { uploaded: true };
  }

  function previewUpload(body: Record<string, unknown>) {
    const name = validateTemplateName(body.template_name);
    const existing = resolve(name);
    const blockers: { reason: string; message: string }[] = [];
    if (existing?.directory_missing) {
      blockers.push({ reason: "directory_missing", message: "原项目目录缺失，不能用新上传替代。" });
    }
    if (existing?.locked) {
      blockers.push({ reason: "locked", message: "模板已锁定，无法覆盖上传。" });
    }
    const requiresOverwrite = Boolean(existing && hasUpdates(existing));
    const token = blockers.length ? undefined : "upload-" + ++tokenSeq;
    if (token) {
      uploadTokens.set(token, {
        name,
        expiresAt: Date.now() + 300_000,
        requiresOverwrite,
        existingId: existing?.template_id,
        fingerprint: existing ? stateFingerprint(existing) : "",
      });
    }
    return {
      blockers,
      ...(token && { upload_token: token }),
      requires_overwrite_confirmation: requiresOverwrite,
    };
  }

  async function uploadTemplate(options: RequestInit) {
    const { manifest, entries, files } = await readUploadForm(options);
    const name = validateTemplateName(manifest.template_name);
    const tokenKey = typeof manifest.upload_token === "string" ? manifest.upload_token : "";
    const token = uploadTokens.get(tokenKey);
    const existing = resolve(name);
    if (
      !token ||
      token.name !== name ||
      token.expiresAt <= Date.now() ||
      (token.existingId ?? "") !== (existing?.template_id ?? "") ||
      (existing ? stateFingerprint(existing) : "") !== token.fingerprint
    ) {
      conflict("preview_stale", "上传预览已失效，请重新检查并上传。");
    }
    if (token.requiresOverwrite && manifest.confirm_overwrite !== true) {
      conflict("overwrite_confirmation_required", "覆盖包含未登记内容的模板前必须明确确认。");
    }
    uploadTokens.delete(tokenKey);

    const nextTree = new Map<string, WorkingNode>();
    let fileCount = 0;
    let totalSize = 0;
    for (const entry of entries) {
      const path = normalizeRelativePath(entry.path);
      if (entry.type === "directory") {
        ensureParents(nextTree, path);
        nextTree.set(path, { type: "directory" });
      } else {
        const blob = entry.file_index != null ? files.get(entry.file_index) : undefined;
        if (!blob) invalid("multipart", "缺少上传文件 " + path);
        totalSize += blob.size;
        if (totalSize > maxArtifactSizeBytes) invalid("too_large", "目录内容超过服务器允许的上传大小。");
        ensureParents(nextTree, path);
        nextTree.set(path, makeFileNode(await readBlobText(blob)));
        fileCount++;
      }
    }
    if (!fileCount) invalid("empty_project", "目录中至少需要一个普通文件。");

    if (existing) {
      existing.workingTree = nextTree;
      return toProject(existing);
    }
    const id = "tpl-" + ++seq;
    const created: TemplateRecord = {
      template_id: id,
      template_name: name,
      locked: false,
      auto_scan: Boolean(manifest.auto_scan),
      directory_missing: false,
      deployment_relations_verified: true,
      workingTree: nextTree,
      versions: [],
    };
    templates.set(id, created);
    return toProject(created);
  }

  function patchTemplate(tpl: TemplateRecord, body: Record<string, unknown>) {
    if (tpl.directory_missing) conflict("directory_missing", "目录缺失，无法修改模板。");
    if (tpl.locked) conflict("locked", "模板已锁定，无法修改模板。");
    if ("auto_scan" in body && Object.keys(body).length === 1) {
      if (typeof body.auto_scan !== "boolean") invalid("auto_scan", "auto_scan 必须为布尔值。");
      tpl.auto_scan = body.auto_scan;
      return toProject(tpl);
    }
    if ("template_name" in body) {
      if (typeof body.template_id === "string" && body.template_id !== tpl.template_id) {
        conflict("template_changed", "模板已变更，请关闭弹窗并刷新列表。");
      }
      const nextName = validateTemplateName(body.template_name);
      for (const other of templates.values()) {
        if (other.template_id !== tpl.template_id && other.template_name === nextName) {
          conflict("name_taken", "该名称已被其他模板或目录占用，请换一个名称。");
        }
      }
      const oldName = tpl.template_name;
      tpl.template_name = nextName;
      for (const w of templateWorkloads(tpl)) {
        w.template_id = tpl.template_id;
        w.template_name = nextName;
      }
      for (const r of records) {
        if (r.template_id === tpl.template_id || r.template_name === oldName) {
          r.template_name = nextName;
        }
      }
      for (const p of plans) {
        for (const g of p.groups) {
          for (const m of g.members) {
            if (m.source && m.source.template_name === oldName) {
              m.source.template_name = nextName;
            }
          }
        }
      }
      return toProject(tpl);
    }
    unsupported();
  }

  function previewCleanup(tpl: TemplateRecord) {
    const impact = backupImpact(tpl);
    const blockers: { reason: string; message: string }[] = [];
    if (tpl.locked) blockers.push({ reason: "locked", message: "模板已锁定，暂无法清理。" });
    if (tpl.directory_missing) blockers.push({ reason: "directory_missing", message: "模板目录缺失。" });
    if ((impact.active_claims ?? 0) > 0) {
      blockers.push({ reason: "backup_active", message: "存在尚未释放的备份引用，暂无法清理历史版本。" });
    }
    const token = blockers.length ? undefined : "cleanup-" + ++tokenSeq;
    if (token) {
      cleanupTokens.set(token, {
        templateId: tpl.template_id,
        fingerprint: stateFingerprint(tpl),
        expiresAt: Date.now() + 300_000,
      });
    }
    const requiresConfirmation =
      (impact.original_version_dependencies ?? 0) > 0 ||
      (impact.retained_records ?? 0) > 0 ||
      (impact.affected_plans ?? 0) > 0 ||
      (impact.pending_restores ?? 0) > 0;
    return {
      backup_impact: impact,
      requires_confirmation: requiresConfirmation,
      ...(token && { confirm_token: token }),
      blockers,
    };
  }

  function previewDelete(tpl: TemplateRecord) {
    const refs = templateWorkloads(tpl);
    const impact = backupImpact(tpl);
    const blockers: { reason: string; message: string }[] = [];
    if (refs.length > 0) {
      blockers.push({ reason: "template_in_use", message: "仍有工作负载引用此模板，请先核对关联实例。" });
    }
    const hasActiveTask = tasks.some(
      (t) => (t.status === "running" || t.status === "pending") && (t.template_name === tpl.template_name || refs.some((w) => w.id === t.workload_id)),
    );
    if (hasActiveTask || (impact.pending_restores ?? 0) > 0 || (impact.active_claims ?? 0) > 0) {
      blockers.push({ reason: "task_active", message: "存在在途任务或未完成的恢复。" });
    }
    if (!tpl.deployment_relations_verified) {
      blockers.push({ reason: "relations_unverified", message: "部署关系待核实，暂时无法删除。" });
    }
    const token = blockers.length ? undefined : "tpl-del-" + ++tokenSeq;
    if (token) {
      deleteTokens.set(token, {
        templateId: tpl.template_id,
        fingerprint: stateFingerprint(tpl),
        expiresAt: Date.now() + 300_000,
      });
    }
    const sizeBytes = tpl.directory_missing
      ? 0
      : treeSizeBytes(tpl.workingTree) + tpl.versions.reduce((sum, v) => sum + (v.state === "complete" ? v.sizeBytes : 0), 0);
    return {
      template_id: tpl.template_id,
      template_name: tpl.template_name,
      storage_path: `/opt/stackpier-prototype/templates/${tpl.template_id}`,
      version_count: tpl.versions.length,
      size_bytes: sizeBytes,
      has_unregistered_changes: tpl.directory_missing ? false : hasUpdates(tpl),
      directory_missing: tpl.directory_missing,
      workloads: refs.map((w) => ({
        id: w.id,
        name: w.name,
        server_id: w.server_id,
        observed_state: w.observed_state,
      })),
      backup_impact: impact,
      blockers,
      ...(token && { delete_token: token }),
    };
  }

  function deleteTemplate(tpl: TemplateRecord, body: Record<string, unknown>) {
    const tokenKey = typeof body.delete_token === "string" ? body.delete_token : "";
    const token = deleteTokens.get(tokenKey);
    if (!token || token.templateId !== tpl.template_id || token.expiresAt <= Date.now() || token.fingerprint !== stateFingerprint(tpl)) {
      conflict("template_changed", "模板已变更，请关闭弹窗并刷新列表。");
    }
    if (body.confirm_template_name !== tpl.template_name) {
      invalid("name_mismatch", "模板名称与预期不一致。");
    }
    deleteTokens.delete(tokenKey);
    templates.delete(tpl.template_id);
    return { deleted: true };
  }

  async function handleTemplate(
    id: string,
    action: string,
    detail: string,
    method: string,
    searchParams: URLSearchParams,
    options: RequestInit,
  ): Promise<Envelope<unknown>> {
    const body = parseJsonBody(options);

    if (!id) {
      if (method === "GET") {
        const list = [...templates.values()].map(toProject);
        return { data: list, meta: { total: list.length, max_artifact_size_bytes: maxArtifactSizeBytes } };
      }
      unsupported();
    }

    if (!action) {
      if (id === "upload-preview" && method === "POST") return { data: previewUpload(body) };
      if (id === "upload" && method === "POST") return { data: await uploadTemplate(options) };
      if (id === "scan" && method === "POST") {
        if ([...operations.values()].some((p) => p.operation.status === "running" && p.operation.kind === "scan_all")) {
          conflict("template_busy", "已有全部扫描任务在执行中。");
        }
        return { data: startScan([...templates.values()], "scan_all") };
      }
      const tpl = requireTemplate(id);
      if (method === "GET") return { data: toProject(tpl) };
      if (method === "PATCH") return { data: patchTemplate(tpl, body) };
      if (method === "DELETE") return { data: deleteTemplate(tpl, body) };
      unsupported();
    }

    const tpl = requireTemplate(id);
    if (action === "files" && method === "GET" && !detail) return listFiles(tpl);
    if (action === "file" && method === "GET" && !detail) return { data: readFile(tpl, searchParams.get("path")) };
    if (action === "file" && method === "PUT" && !detail) return { data: saveFile(tpl, body) };
    if (action === "entries" && method === "POST" && !detail) return { data: changeEntry(tpl, body) };
    if (action === "entries" && method === "POST" && detail === "upload") {
      return { data: await uploadEntry(tpl, searchParams.get("parent"), options) };
    }
    if (action === "scan" && method === "POST" && !detail) {
      if (tpl.directory_missing) conflict("directory_missing", "目录缺失，无法扫描。");
      if (tpl.locked) conflict("locked", "模板已锁定，无法扫描。");
      if (isTemplateBusy(tpl)) conflict("template_busy", "模板正被使用，请稍后重试。");
      return { data: startScan([tpl], "scan") };
    }
    if (action === "cleanup-preview" && method === "POST" && !detail) return { data: previewCleanup(tpl) };
    if (action === "cleanup" && method === "POST" && !detail) {
      const tokenKey = typeof body.confirm_token === "string" ? body.confirm_token : "";
      if (tokenKey) {
        const token = cleanupTokens.get(tokenKey);
        if (!token || token.templateId !== tpl.template_id || token.expiresAt <= Date.now() || token.fingerprint !== stateFingerprint(tpl)) {
          conflict("scope_changed", "保护范围已变化，请重新清理。");
        }
        cleanupTokens.delete(tokenKey);
      }
      if (tpl.locked) conflict("locked", "模板已锁定，无法清理。");
      if (tpl.directory_missing) conflict("directory_missing", "模板目录缺失，无法清理。");
      return { data: startCleanup(tpl) };
    }
    if (action === "versions" && method === "GET") {
      if (!detail) {
        const versions = tpl.versions.map((v) => ({ version: v.version, state: v.state }));
        return { data: versions, meta: { total: versions.length } };
      }
      const verNum = Number(detail);
      if (!Number.isInteger(verNum) || verNum <= 0) invalid("version", "版本号无效。");
      const found = tpl.versions.find((v) => v.version === verNum);
      if (!found) throw new ApiError(404, "NOT_FOUND", "当前模板中没有此版本。");
      const manifest: Manifest = {
        entries: found.entries.map(({ path, type, sha256 }) => ({ path, type, ...(sha256 && { sha256 }) })),
      };
      return { data: manifest };
    }
    if (action === "backup-config" && method === "GET" && !detail) {
      return { data: backupConfigView(tpl) };
    }
    if (action === "delete-preview" && method === "POST" && !detail) {
      return { data: previewDelete(tpl) };
    }
    unsupported();
  }

  function handleOperation(id: string, method: string): Envelope<unknown> {
    if (method !== "GET" || !id) unsupported();
    const pending = operations.get(id);
    if (!pending) throw new ApiError(404, "NOT_FOUND", "当前场景中没有此模板操作。");
    return { data: pending.operation };
  }

  return {
    advance,
    resolve: (ref: string) => {
      const tpl = resolve(ref);
      return tpl ? toProject(tpl) : undefined;
    },
    latestVersion: (ref: string) => {
      const tpl = resolve(ref);
      return tpl ? (latestRegistered(tpl)?.version ?? null) : null;
    },
    diffVersions,
    versionBackupStatus,
    restoreOptions,
    handleTemplate,
    handleOperation,
  };
}

export type PrototypeProjects = ReturnType<typeof createProjects>;
