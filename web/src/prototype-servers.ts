import { ApiError, type Envelope } from "./api";
import type { Batch } from "./backup-batches";
import type { Plan } from "./backup-plan-editor";
import type { BackupRecord } from "./backup-records";
import type { SyncTarget } from "./certificate-sync";
import type { ProjectWorkload } from "./instance-editor";
import { createServerFiles } from "./prototype-server-files";
import type { Deletion, Metric, Server, Task } from "./types";

const gib = 1024 ** 3;
const nowIso = () => new Date().toISOString();

type DeletePreviewData = {
  name: string;
  host: string;
  port: number;
  delete_token?: string;
  workloads: {
    workload_id: string;
    name: string;
    slug: string;
    template_name: string;
    requires_uninstall: boolean;
    uninstalled: boolean;
    observed_state: string;
    deployed_version: number | null;
  }[];
  template_names: string[];
  active_tasks: string[];
  blockers: { reason: string; message: string }[];
  data_to_delete: string[];
  retained_resources: string[];
  backup_impact: {
    retained_backups: number;
    plan_ids: string[];
    claims: { operation_id: string; workload_id: string; reason: string }[];
  };
};

type DeletePreviewRecord = {
  serverId: string;
  scopeKey: string;
  expiresAt: number;
  claimsCount: number;
};

type DeletionReceipt = { status: "succeeded"; result: "uninstalled" | "no_remote_work" | "records_only" };

type DeletionState = {
  operationId: string;
  serverId: string;
  startedAt: number;
  destroyed: boolean;
  noRemoteWork: boolean;
  offlineAtStart: boolean;
  workloadIds: string[];
  current: Deletion;
  receipt?: DeletionReceipt;
};

type CreateServersOptions = {
  servers: Server[];
  workloads: ProjectWorkload[];
  tasks: Task[];
  records: BackupRecord[];
  plans: Plan[];
  batches: Batch[];
  scene: string;
};

function fieldError(field: string, reason: string, message = "输入参数无效。"): never {
  throw new ApiError(400, "VALIDATION_ERROR", message, { field, reason });
}

function validateManagedRoot(raw: unknown): string {
  if (typeof raw !== "string" || !raw.length) fieldError("managed_root", "required");
  if (/\s/.test(raw)) fieldError("managed_root", "invalid_characters");
  if (!raw.startsWith("/")) fieldError("managed_root", "must_be_absolute");
  if (raw === "/") fieldError("managed_root", "forbidden_root");
  const segments = raw.split("/");
  if (segments.some((s) => s === "." || s === "..")) fieldError("managed_root", "path_traversal");
  return raw.replace(/\/+$/, "") || "/";
}

function validatePort(raw: unknown): number {
  const port = Number(raw);
  if (!Number.isInteger(port) || port < 1 || port > 65535) fieldError("port", "out_of_range");
  return port;
}

function validateMonitorInterval(raw: unknown): number {
  const sec = Number(raw);
  if (!Number.isInteger(sec) || sec < 5) fieldError("monitor_interval_sec", "out_of_range");
  return sec;
}

function hashSeed(id: string): number {
  let acc = 0;
  for (let i = 0; i < id.length; i++) acc = (acc * 31 + id.charCodeAt(i)) % 997;
  return acc;
}

function makeMetricSample(
  server: Server,
  collectedAtMs: number,
  index: number,
  options?: { missingMemory?: boolean },
): Metric {
  const seed = hashSeed(server.id);
  const phase = index + seed;
  const hasMemory = !options?.missingMemory && server.memory_total_bytes > 0;
  const totalMem = hasMemory ? server.memory_total_bytes : 0;
  const cpu = 22 + 12 * Math.sin(phase / 3) + 8 * Math.sin(phase * 1.6) + 28 * Math.max(0, Math.cos(phase / 2.9)) ** 6;
  const memRatio = 0.48 + 0.1 * Math.sin(phase / 6) + 0.04 * Math.cos(phase / 2.5);
  const rootTotal = 120 * gib;
  const rootUsed = Math.round((36 + (seed % 25) + (index % 5)) * gib);
  const dataTotal = 200 * gib;
  const dataUsed = Math.round((68 + (seed % 40) + (index % 7)) * gib);
  return {
    id: index + 1,
    server_id: server.id,
    collected_at: new Date(collectedAtMs).toISOString(),
    cpu_percent: Math.round(Math.min(100, Math.max(0, cpu)) * 10) / 10,
    load_1: Number((0.45 + (cpu / 100) * 1.8).toFixed(2)),
    load_5: Number((0.42 + (cpu / 100) * 1.5).toFixed(2)),
    load_15: Number((0.39 + (cpu / 100) * 1.2).toFixed(2)),
    mem_used_bytes: hasMemory ? Math.round(totalMem * Math.min(0.95, Math.max(0.1, memRatio))) : 0,
    mem_total_bytes: totalMem,
    disk_used_bytes: rootUsed,
    disk_total_bytes: rootTotal,
    uptime_sec: 864000 + index * 60,
    disks: [
      {
        device: "/dev/vda1",
        mount_point: "/",
        fs_type: "ext4",
        used_bytes: rootUsed,
        total_bytes: rootTotal,
        avail_bytes: rootTotal - rootUsed,
        used_percent: Number(((rootUsed / rootTotal) * 100).toFixed(1)),
      },
      {
        device: "/dev/vdb1",
        mount_point: "/data",
        fs_type: "xfs",
        used_bytes: dataUsed,
        total_bytes: dataTotal,
        avail_bytes: dataTotal - dataUsed,
        used_percent: Number(((dataUsed / dataTotal) * 100).toFixed(1)),
      },
    ],
    net_rx_bytes_per_sec: 48_000 + index * 320,
    net_tx_bytes_per_sec: 16_500 + index * 180,
  };
}

function unsupported(): never {
  throw new ApiError(501, "NOT_SIMULATED", "原型未模拟此操作，未连接真实服务。");
}

function makeFingerprint(seed: string): string {
  return "SHA256:prototype-" + seed.replace(/[^a-zA-Z0-9_-]/g, "").slice(0, 24);
}

export function createServers({ servers, workloads, tasks, records, plans, batches, scene }: CreateServersOptions) {
  let seq = 0;
  let tokenSeq = 0;
  let keySeq = 0;
  let deleteSeq = 0;

  const sampledServers = new Set<string>();

  for (const s of servers) {
    if (s.last_seen_at && !s.host_key_fingerprint) {
      s.host_key_fingerprint = makeFingerprint(s.id + "-initial");
    }
    if (s.last_seen_at && s.monitor_enabled) {
      sampledServers.add(s.id);
    }
  }

  const certSyncTargets = new Map<string, SyncTarget[]>();
  const edge = servers.find((s) => s.id === "edge");
  if (edge) {
    certSyncTargets.set(edge.id, [
      {
        id: "sync-edge-demo",
        revision: 1,
        certificate_id: "cert-demo-edge",
        certificate_name: "edge.prototype.local",
        server_id: edge.id,
        server_name: edge.name,
        directory: "/etc/ssl/stackpier/edge-demo",
        auto_sync: true,
        current_version_id: "ver-20260101",
        not_after: new Date(Date.now() + 60 * 86400_000).toISOString(),
        verified_version_id: "ver-20260101",
        verified_at: new Date(Date.now() - 3600_000).toISOString(),
        state: "synced",
        last_task_id: null,
        last_attempt_at: null,
        reason: null,
      },
    ]);
  }

  const files = createServerFiles({ workloads, scene });
  const pendingFingerprints = new Map<string, string>();
  const deletePreviews = new Map<string, DeletePreviewRecord>();
  const deletions = new Map<string, DeletionState>();

  function requireServer(id: string): Server {
    const server = servers.find((s) => s.id === id);
    if (!server) throw new ApiError(404, "NOT_FOUND", "当前场景中没有此服务器。");
    return server;
  }

  function serverWorkloads(serverId: string) {
    return workloads.filter((w) => w.server_id === serverId);
  }

  function activeTasksFor(serverId: string) {
    return tasks.filter((t) => t.server_id === serverId && (t.status === "running" || t.status === "pending"));
  }

  function backupImpactFor(serverId: string, hosted: ProjectWorkload[]) {
    const workloadIds = new Set(hosted.map((w) => w.id));
    const retainedBackups = records.filter((r) => r.server_id === serverId && r.status !== "deleted").length;
    const planIds = plans
      .filter((p) => p.groups.some((g) => g.members.some((m) => m.source?.server_id === serverId || workloadIds.has(m.workload_id))))
      .map((p) => p.id);
    const claims: { operation_id: string; workload_id: string; reason: string }[] = [];
    for (const batch of batches) {
      if (batch.status !== "running") continue;
      for (const item of batch.items) {
        if (item.server_id === serverId || workloadIds.has(item.workload_id)) {
          claims.push({
            operation_id: batch.id + ":" + item.item_id,
            workload_id: item.workload_id,
            reason: "backup_running",
          });
        }
      }
    }
    return { retained_backups: retainedBackups, plan_ids: planIds, claims };
  }

  function computeDeletePreview(server: Server) {
    const hosted = serverWorkloads(server.id);
    const active = activeTasksFor(server.id);
    const syncTargets = certSyncTargets.get(server.id) ?? [];
    const impact = backupImpactFor(server.id, hosted);
    const blockers: { reason: string; message: string }[] = [];
    if (server.deletion?.status === "running") {
      blockers.push({ reason: "deletion_running", message: "此服务器已有正在执行的删除任务。" });
    }
    if (active.length > 0) {
      blockers.push({ reason: "server_busy", message: `服务器仍有 ${active.length} 个进行中的任务，请等待结束后重试。` });
    }
    if (syncTargets.length > 0) {
      blockers.push({ reason: "sync_targets_exist", message: "此服务器仍关联证书同步关系，请先前往证书管理解除。" });
    }
    const scopeKey = JSON.stringify({
      name: server.name,
      status: server.status,
      workloads: hosted.map((w) => [w.id, w.deployed_revision, w.uninstalled, w.remote_touched]),
      active: active.map((t) => t.id),
      claims: impact.claims.map((c) => c.operation_id),
      sync: syncTargets.map((t) => t.id),
    });
    return {
      hosted,
      active,
      impact,
      blockers,
      scopeKey,
    };
  }

  function removeServerRecords(serverId: string) {
    const sIdx = servers.findIndex((s) => s.id === serverId);
    if (sIdx >= 0) servers.splice(sIdx, 1);
    for (let i = workloads.length - 1; i >= 0; i--) {
      if (workloads[i].server_id === serverId) workloads.splice(i, 1);
    }
    pendingFingerprints.delete(serverId);
    certSyncTargets.delete(serverId);
    sampledServers.delete(serverId);
    files.removeServer(serverId);
  }

  function advance() {
    const now = Date.now();
    for (const state of deletions.values()) {
      if (state.receipt || state.current.status !== "running") continue;
      const elapsed = now - state.startedAt;
      const server = servers.find((s) => s.id === state.serverId);

      if (state.destroyed || state.noRemoteWork) {
        state.current.phase = "cleanup";
        if (server) server.deletion = state.current;
        if (elapsed >= 800) {
          removeServerRecords(state.serverId);
          state.receipt = {
            status: "succeeded",
            result: state.destroyed ? "records_only" : "no_remote_work",
          };
        }
        continue;
      }

      if (elapsed < 900) {
        state.current.phase = "precheck";
        if (server) server.deletion = state.current;
        continue;
      }

      if (state.offlineAtStart) {
        state.current.status = "failed";
        state.current.phase = "precheck";
        state.current.reason = "precheck_failed";
        state.current.items = state.workloadIds.map((wid) => ({
          workload_id: wid,
          result: "failed",
          reason: "server_offline",
        }));
        if (server) server.deletion = state.current;
        for (const w of workloads) {
          if (w.server_id === state.serverId) w.server_deleting = false;
        }
        continue;
      }

      if (scene === "failed") {
        state.current.status = "failed";
        state.current.phase = "uninstall";
        state.current.reason = "uninstall_unverified";
        state.current.items = state.workloadIds.map((wid, i) => ({
          workload_id: wid,
          result: i === 0 ? "unknown" : "not_started",
          ...(i === 0 && { reason: "remove_unverified" }),
        }));
        if (server) server.deletion = state.current;
        for (const w of workloads) {
          if (w.server_id === state.serverId) w.server_deleting = false;
        }
        continue;
      }

      if (elapsed < 1800) {
        state.current.phase = "uninstall";
        const count = state.workloadIds.length;
        const done = Math.min(count, Math.max(0, Math.floor(((elapsed - 900) / 900) * count)));
        state.current.completed = done;
        state.current.items = state.workloadIds.map((wid, i) => ({
          workload_id: wid,
          result: i < done ? "uninstalled" : i === done ? "running" : "not_started",
        }));
        if (server) server.deletion = state.current;
      } else if (elapsed < 2400) {
        state.current.phase = "cleanup";
        state.current.completed = state.current.total;
        state.current.items = state.workloadIds.map((wid) => ({
          workload_id: wid,
          result: "uninstalled",
        }));
        if (server) server.deletion = state.current;
      } else {
        removeServerRecords(state.serverId);
        state.receipt = { status: "succeeded", result: "uninstalled" };
      }
    }
  }

  function createServer(body: Record<string, unknown>): Server {
    const name = typeof body.name === "string" ? body.name.trim() : "";
    if (!name) fieldError("name", "required");
    const host = typeof body.host === "string" ? body.host.trim() : "";
    if (!host) fieldError("host", "required");
    const port = validatePort(body.port ?? 22);
    const username = body.username === undefined ? "root" : String(body.username);
    if (username !== "root") fieldError("username", "invalid_characters", "仅支持 root SSH 登录。");
    const authType = body.auth_type === "private_key" ? "private_key" : body.auth_type === "password" ? "password" : "";
    if (!authType) fieldError("auth_type", "required");
    const secret = typeof body.ssh_secret === "string" ? body.ssh_secret : "";
    if (!(authType === "private_key" ? secret.trim() : secret)) fieldError("ssh_secret", "required");
    const managedRoot = validateManagedRoot(body.managed_root ?? "/opt/stackpier");
    const monitorInterval = body.monitor_interval_sec === undefined
      ? 30
      : validateMonitorInterval(body.monitor_interval_sec);
    const stamp = nowIso();
    const server: Server = {
      id: "srv-" + ++seq,
      name,
      host,
      port,
      username: "root",
      auth_type: authType,
      managed_root: managedRoot,
      ...(typeof body.backup_cache_root === "string" && { backup_cache_root: body.backup_cache_root.trim() }),
      ...(typeof body.backup_local_stream === "boolean" && { backup_local_stream: body.backup_local_stream }),
      monitor_enabled: body.monitor_enabled === undefined ? true : Boolean(body.monitor_enabled),
      monitor_interval_sec: monitorInterval,
      status: "unknown",
      last_error: "",
      last_seen_at: null,
      host_key_fingerprint: "",
      os_info: "",
      arch: "",
      cpu_cores: 0,
      memory_total_bytes: 0,
      capabilities: { systemd: false, docker_compose: false },
      created_at: stamp,
      updated_at: stamp,
    };
    servers.push(server);
    return server;
  }

  function patchServer(server: Server, body: Record<string, unknown>): Server {
    const nextHost = body.host !== undefined ? String(body.host).trim() : server.host;
    const nextPort = body.port !== undefined ? validatePort(body.port) : server.port;
    const nextRoot = body.managed_root !== undefined ? validateManagedRoot(body.managed_root) : server.managed_root;
    if (body.name !== undefined && !String(body.name).trim()) fieldError("name", "required");
    if (body.host !== undefined && !nextHost) fieldError("host", "required");
    if (body.username !== undefined && body.username !== "root") {
      fieldError("username", "invalid_characters", "仅支持 root SSH 登录。");
    }
    if (body.monitor_interval_sec !== undefined) validateMonitorInterval(body.monitor_interval_sec);

    const endpointChanged = nextHost !== server.host || nextPort !== server.port || nextRoot !== server.managed_root;
    if (endpointChanged) {
      const hasDeployed = serverWorkloads(server.id).some((w) => w.remote_touched);
      const hasRunning = activeTasksFor(server.id).length > 0;
      if (hasDeployed || hasRunning) {
        throw new ApiError(409, "CONFLICT", "服务器有已部署的工作负载或进行中的任务。", { server_id: server.id });
      }
    }

    const hostOrPortChanged = nextHost !== server.host || nextPort !== server.port;
    if (hostOrPortChanged && server.host_key_fingerprint) {
      pendingFingerprints.set(server.id, makeFingerprint(server.id + "-rot-" + ++keySeq));
    }

    if (body.name !== undefined) server.name = String(body.name).trim();
    if (body.host !== undefined) server.host = nextHost;
    if (body.port !== undefined) server.port = nextPort;
    if (body.auth_type === "password" || body.auth_type === "private_key") server.auth_type = body.auth_type;
    if (body.managed_root !== undefined) server.managed_root = nextRoot;
    if (body.backup_cache_root !== undefined) server.backup_cache_root = String(body.backup_cache_root).trim();
    if (body.backup_local_stream !== undefined) server.backup_local_stream = Boolean(body.backup_local_stream);
    if (body.monitor_enabled !== undefined) server.monitor_enabled = Boolean(body.monitor_enabled);
    if (body.monitor_interval_sec !== undefined) server.monitor_interval_sec = Number(body.monitor_interval_sec);

    if (server.host_key_fingerprint && (server.host.includes("mismatch") || server.host.includes("rotate"))) {
      if (!pendingFingerprints.has(server.id)) {
        pendingFingerprints.set(server.id, makeFingerprint(server.id + "-rot-" + ++keySeq));
      }
    }
    if (server.status === "online" && server.monitor_enabled && server.last_seen_at) {
      sampledServers.add(server.id);
    }
    server.updated_at = nowIso();
    return server;
  }

  function probeServer(server: Server): Server {
    if (
      pendingFingerprints.has(server.id) ||
      (server.host_key_fingerprint && (server.host.includes("mismatch") || server.host.includes("rotate")))
    ) {
      if (!pendingFingerprints.has(server.id)) {
        pendingFingerprints.set(server.id, makeFingerprint(server.id + "-rot-" + ++keySeq));
      }
      const observed = pendingFingerprints.get(server.id)!;
      throw new ApiError(409, "SSH_HOSTKEY_MISMATCH", "SSH 主机指纹不一致，请核对主机身份。", {
        expected_fingerprint: server.host_key_fingerprint,
        observed_fingerprint: observed,
      });
    }
    if (server.host.includes("denied")) {
      throw new ApiError(403, "REMOTE_PERMISSION_DENIED", "探测权限不足，请核对 SSH 用户权限。");
    }
    if (scene === "failed" || server.host === "10.0.1.42" || server.host.includes("offline")) {
      server.status = "offline";
      server.last_error = "SSH 连接超时（模拟离线状态）";
      for (const w of serverWorkloads(server.id)) {
        if (w.remote_touched && !w.uninstalled) w.observed_state = "server_offline";
      }
      throw new ApiError(502, "SSH_CONNECT_FAILED", "无法连接 SSH 主机。");
    }
    server.status = "online";
    server.last_error = "";
    server.last_seen_at = nowIso();
    if (server.monitor_enabled) sampledServers.add(server.id);
    if (!server.os_info) server.os_info = "Debian 12 (prototype)";
    if (!server.arch) server.arch = "x86_64";
    if (!server.cpu_cores) server.cpu_cores = 4;
    if (!server.memory_total_bytes) server.memory_total_bytes = 8 * gib;
    if (!server.capabilities.systemd && !server.capabilities.docker_compose) {
      server.capabilities = { systemd: true, docker_compose: true };
    }
    if (!server.host_key_fingerprint) {
      server.host_key_fingerprint = makeFingerprint(server.id + "-initial");
    }
    for (const w of serverWorkloads(server.id)) {
      if (w.observed_state === "server_offline") {
        w.observed_state = w.desired_state;
      }
    }
    server.updated_at = server.last_seen_at;
    return server;
  }

  function trustHostKey(server: Server, body: Record<string, unknown>): Server {
    if (body.confirm_change !== true) {
      fieldError("confirm_change", "required", "须明确确认变更 SSH 主机指纹。");
    }
    const observed = pendingFingerprints.get(server.id) ?? makeFingerprint("trusted-" + server.id);
    server.host_key_fingerprint = observed;
    pendingFingerprints.delete(server.id);
    if (server.status === "online" && server.monitor_enabled && server.last_seen_at) {
      sampledServers.add(server.id);
    }
    server.updated_at = nowIso();
    return server;
  }

  function metricsFor(server: Server, detail: string, searchParams: URLSearchParams): Envelope<unknown> {
    if (!server.last_seen_at || !sampledServers.has(server.id)) {
      return detail === "latest" ? { data: null } : { data: [], meta: { total: 0 } };
    }
    const offline = server.status === "offline";
    const anchor = Date.now() - (offline ? 28 : 1) * 60_000;
    if (detail === "latest") {
      return { data: makeMetricSample(server, anchor, 168, { missingMemory: offline }) };
    }
    const parsedFrom = new Date(searchParams.get("from") ?? "").getTime();
    const parsedTo = new Date(searchParams.get("to") ?? "").getTime();
    const from = Number.isFinite(parsedFrom) ? parsedFrom : anchor - 3600_000;
    const to = Number.isFinite(parsedTo) ? parsedTo : anchor;
    const stepSec = Math.max(60, Number.parseInt(searchParams.get("step") ?? "60", 10) || 60);
    const stepMs = stepSec * 1000;
    const count = Math.min(169, Math.max(1, Math.ceil((to - from) / stepMs)));
    const samples: Metric[] = [];
    for (let i = 0; i < count; i++) {
      const ts = anchor - (count - 1 - i) * stepMs;
      if (ts >= from && ts <= to + 60_000) {
        samples.push(makeMetricSample(server, ts, 169 - count + i, { missingMemory: offline && i === count - 1 }));
      }
    }
    return { data: samples, meta: { total: samples.length } };
  }

  async function handleServer(
    id: string,
    action: string,
    detail: string,
    method: string,
    body: Record<string, unknown>,
    searchParams: URLSearchParams,
    options: RequestInit,
  ): Promise<Envelope<unknown>> {
    if (!id && !action) {
      if (method === "GET") return { data: servers, meta: { total: servers.length } };
      if (method === "POST") return { data: createServer(body) };
      unsupported();
    }
    const server = requireServer(id);
    if (!action) {
      if (method === "GET") return { data: server };
      if (method === "PATCH") return { data: patchServer(server, body) };
      if (method === "DELETE") {
        const previewRecord = deletePreviews.get(String(body.delete_token ?? ""));
        const { hosted, blockers, scopeKey, impact } = computeDeletePreview(server);
        if (
          !previewRecord ||
          previewRecord.serverId !== server.id ||
          previewRecord.expiresAt <= Date.now() ||
          previewRecord.scopeKey !== scopeKey ||
          blockers.length > 0
        ) {
          throw new ApiError(409, "CONFLICT", "服务器删除范围已变化，请重新预览。", {
            reason: "preview_stale",
            action: "preview_again",
          });
        }
        if (body.confirm_server_name !== server.name) {
          fieldError("confirm_server_name", "invalid_characters", "请输入完整的服务器名称以确认删除。");
        }
        const destroyed = Boolean(body.confirm_original_server_destroyed);
        if (impact.claims.length > 0 && (!destroyed || !body.confirm_abandon_backups)) {
          throw new ApiError(409, "CONFLICT", "请先核实或确认放弃进行中的备份占用。", {
            reason: "backup_claims_exist",
          });
        }
        deletePreviews.delete(String(body.delete_token));
        const opId = "del-op-" + ++deleteSeq;
        const uninstallTargets = hosted.filter((w) => w.remote_touched && !w.uninstalled);
        const state: DeletionState = {
          operationId: opId,
          serverId: server.id,
          startedAt: Date.now(),
          destroyed,
          noRemoteWork: uninstallTargets.length === 0,
          offlineAtStart: server.status === "offline",
          workloadIds: uninstallTargets.map((w) => w.id),
          current: {
            operation_id: opId,
            status: "running",
            phase: destroyed || uninstallTargets.length === 0 ? "cleanup" : "precheck",
            completed: 0,
            total: uninstallTargets.length,
            items: uninstallTargets.map((w) => ({ workload_id: w.id, result: "not_started" })),
          },
        };
        deletions.set(opId, state);
        server.deletion = state.current;
        for (const w of hosted) w.server_deleting = true;
        return { data: { operation_id: opId } };
      }
      unsupported();
    }

    if (action === "probe" && method === "POST") return { data: probeServer(server) };
    if (action === "trust-host-key" && method === "POST") return { data: trustHostKey(server, body) };
    if (action === "metrics" && method === "GET") return metricsFor(server, detail, searchParams);
    if (action === "certificate-sync-targets" && method === "GET") {
      return { data: certSyncTargets.get(server.id) ?? [] };
    }
    if (action === "delete-preview" && method === "POST") {
      const { hosted, active, impact, blockers, scopeKey } = computeDeletePreview(server);
      const token = blockers.length === 0 ? "del-token-" + ++tokenSeq : undefined;
      if (token) {
        deletePreviews.set(token, {
          serverId: server.id,
          scopeKey,
          expiresAt: Date.now() + 300_000,
          claimsCount: impact.claims.length,
        });
      }
      const preview: DeletePreviewData = {
        name: server.name,
        host: server.host,
        port: server.port,
        ...(token && { delete_token: token }),
        workloads: hosted.map((w) => ({
          workload_id: w.id,
          name: w.name,
          slug: w.slug,
          template_name: w.template_name,
          requires_uninstall: w.remote_touched && !w.uninstalled,
          uninstalled: w.uninstalled,
          observed_state: w.observed_state,
          deployed_version: w.deployed_version,
        })),
        template_names: [...new Set(hosted.map((w) => w.template_name))],
        active_tasks: active.map((t) => t.id),
        blockers,
        data_to_delete: ["服务器连接凭据", "受管实例目录", "工作负载记录"],
        retained_resources: ["Docker 卷", "外部挂载", "历史备份记录", "项目模板"],
        backup_impact: impact,
      };
      return { data: preview };
    }
    if (action === "files" && method === "POST") {
      return { data: await files.handle(server, detail, body, options) };
    }
    unsupported();
  }

  function handleDeletion(opId: string, method: string): Envelope<unknown> {
    if (method !== "GET") unsupported();
    const state = deletions.get(opId);
    if (!state) throw new ApiError(404, "NOT_FOUND", "当前场景中没有此删除操作。");
    return { data: state.receipt ?? state.current };
  }

  return { advance, handleServer, handleDeletion };
}
