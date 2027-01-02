import { ApiError, type Api, type Envelope } from "./api";
import type { Batch } from "./backup-batches";
import type { Plan } from "./backup-plan-editor";
import type { BackupRecord } from "./backup-records";
import type { WorkloadBackupCfg } from "./backup-workload";
import { demoApi } from "./demo";
import { createCertificates, type PrototypeCertificates } from "./prototype-certificates";
import { createCloudflare } from "./prototype-cloudflare";
import { createDns } from "./prototype-dns";
import { createOperations } from "./prototype-operations";
import { createProjects } from "./prototype-projects";
import { createServers } from "./prototype-servers";
import { createStorage } from "./prototype-storage";
import { createSystemUpdate } from "./prototype-system-update";
import { createTransfers } from "./prototype-transfers";
import { createWorkloads } from "./prototype-workloads";

const mib = 1024 ** 2;

// Preview the editor's common daily/weekly/monthly presets, without running a scheduler.
function nextRuns({ cron, timezone }: Plan["schedule"]) {
  const match = /^(\d+) (\d+) (\d+|\*) \* (\d|\*)$/.exec(cron);
  if (!match || !["Asia/Shanghai", "UTC"].includes(timezone)) return;
  const [, minute, hour, day, weekday] = match;
  const shanghai = timezone === "Asia/Shanghai";
  const now = Date.now() + (shanghai ? 8 * 3600000 : 0);
  const next = new Date(now);
  next.setUTCHours(Number(hour), Number(minute), 0, 0);
  const times: string[] = [];
  for (let i = 0; i < 200 && times.length < 3; i++, next.setUTCDate(next.getUTCDate() + 1)) {
    if (next.getTime() <= now || day !== "*" && Number(day) !== next.getUTCDate() ||
        weekday !== "*" && Number(weekday) !== next.getUTCDay()) continue;
    times.push(next.toISOString().slice(0, 19) + (shanghai ? "+08:00" : "+00:00"));
  }
  return times;
}

function samplePlan(id: string, name: string, enabled: boolean): Plan {
  const schedule = { cron: enabled ? "0 2 * * *" : "0 3 * * 0", timezone: "Asia/Shanghai", catch_up: true };
  return {
    next_runs: nextRuns(schedule), schedule,
    id, name, enabled, revision: 1, retention: { mode: "count", count: 7 },
    retry: { max_retries: 0, interval_sec: 60 }, webhook_ids: [],
    groups: [{ mode: "serial", members: [{
      member_id: id, workload_id: enabled ? "web" : "gateway", requires_success: [], on_failure: "continue",
      source: { workload_name: enabled ? "Web 应用" : "边缘反向代理", server_name: enabled ? "应用主机" : "边缘网关",
        server_id: enabled ? "application" : "edge", version: 1, revision: 1 },
    }] }],
  };
}

function page<T extends Batch | BackupRecord>(rows: T[], params: URLSearchParams) {
  const selected = rows.filter(row => Array.from(params).every(([key, value]) => {
    const date = "items" in row ? row.created_at : row.saved_at;
    if (key === "from") return date >= value;
    if (key === "to") return date <= value;
    if (key === "limit" || key === "offset") return true;
    if ("items" in row && (key === "server_id" || key === "workload_id")) return row.items.some(i => i[key] === value);
    return String(row[key as keyof T]) === value;
  }));
  const start = Number(params.get("offset"));
  return { data: selected.slice(start, start + Number(params.get("limit") ?? selected.length)), meta: { total: selected.length } };
}

function requireItem<T extends { id: string }>(rows: T[], id: string) {
  const row = rows.find(item => item.id === id);
  if (!row) throw new ApiError(404, "NOT_FOUND", "当前场景中没有此对象，请返回列表。");
  return row;
}

const iso = (time: number) => new Date(time).toISOString();
const duration = 10000;

// One in-memory dataset per preview. Advance on reads so navigation and React
// StrictMode do not start duplicate timers or leave background jobs running.
export function createBackupApi(scene: string): Api {
  const plans = scene === "empty" ? [] : [samplePlan("daily", "每日业务备份", true), samplePlan("weekly", "网关周备份", false)];
  const batches: Batch[] = [];
  const records: BackupRecord[] = [];
  const ops = createOperations();
  const stores = createStorage(ops, scene);
  const systemUpdate = createSystemUpdate(scene);
  const transfers = createTransfers(records, ops);
  const configs = new Map<string, WorkloadBackupCfg>();
  const runtime = createWorkloads(records, ops, scene, configs, stores.storage);
  const projectRuntime = runtime.then((app) => {
    const projectSim = createProjects({
      workloads: app.workloads,
      tasks: app.tasks,
      records,
      plans,
      batches,
      scene,
    });
    app.bindProjects(projectSim);
    // Align initial synthetic plans, batches, and records to registered template versions.
    for (const plan of plans) {
      for (const member of plan.groups.flatMap((g) => g.members)) {
        const w = app.workloads.find((item) => item.id === member.workload_id);
        const version = w?.deployed_version ?? projectSim.latestVersion(member.source?.template_name ?? member.workload_id);
        if (member.source && version != null) {
          member.source.template_name = w?.template_name ?? member.source.template_name ?? member.workload_id;
          member.source.version = version;
        }
      }
    }
    for (const batch of batches) {
      for (const item of batch.items) {
        const w = app.workloads.find((row) => row.id === item.workload_id);
        const version = w?.deployed_version ?? projectSim.latestVersion(item.source.template_name ?? item.workload_id);
        if (version != null) {
          item.source.template_name = w?.template_name ?? item.source.template_name ?? item.workload_id;
          item.source.version = version;
        }
      }
    }
    for (const record of records) {
      const w = record.workload_id ? app.workloads.find((row) => row.id === record.workload_id) : undefined;
      const version = w?.deployed_version ?? projectSim.latestVersion(record.template_id);
      if (version != null) record.version = version;
      if (w?.template_id) record.template_id = w.template_id;
      if (w?.template_name) record.template_name = w.template_name;
    }
    return projectSim;
  });
  const certRuntime = runtime.then((app) => {
    let certSim: PrototypeCertificates | undefined;
    const cloudflare = createCloudflare({
      scene,
      getReferences: (credentialId) => certSim?.getReferencesForCredential(credentialId) ?? [],
      hasActiveRun: (credentialId) => certSim?.hasActiveRunForCredential(credentialId) ?? false,
    });
    certSim = createCertificates({ servers: app.servers, tasks: app.tasks, scene, cloudflare });
    const dnsSim = createDns({ scene, cloudflare });
    return { cloudflare, certSim, dnsSim };
  });
  const serverRuntime = Promise.all([runtime, certRuntime]).then(([app, { certSim }]) =>
    createServers({
      servers: app.servers,
      workloads: app.workloads,
      tasks: app.tasks,
      records,
      plans,
      batches,
      scene,
      getCertificateSyncTargets: (serverId) => certSim.syncTargetsForServer(serverId),
    }),
  );
  const standalone = new Map<string, Plan>();
  const partialFailed = new Set<string>();
  let sequence = 0;

  function run(plan: Plan, start = Date.now(), trigger = "manual", manual = false) {
    if (batches.some(b => b.status === "running" && (b.plan_id === plan.id || standalone.get(b.id)?.id === plan.id)))
      throw new ApiError(409, "BUSY", "此计划已有批次正在执行。");
    const id = "batch-" + ++sequence;
    const created = iso(start);
    const items = plan.groups.flatMap(g => g.members).map((m, i) => ({
      item_id: id + "-" + i, member_id: m.member_id, workload_id: m.workload_id, server_id: m.source!.server_id,
      source: m.source!, status: "running", attempts: [{ attempt_id: id + "-attempt-" + i, stage: "remote_script",
        updated_at: created, bytes_done: 0, bytes_total: 128 * mib, reconcile_count: 0 }],
    }));
    if (manual) standalone.set(id, plan);
    batches.unshift({ id, plan_id: manual ? undefined : plan.id, plan_revision: plan.revision, trigger, status: "running", items,
      created_at: created, started_at: created, snapshot: { name: plan.name }, cancel_requested: false,
      storage_mode: stores.storage.storage_mode, recovery_point: created.slice(0,19).replace(/[-:]/g, "").replace("T", "_") + "_" + id,
      archives: [], notifications: [] });
    plan.last_batch_id = id;
    plan.last_status = "running";
    return { batch_id: id };
  }

  function advance(batch: Batch, cancel = false) {
    if (batch.status !== "running") return;
    const start = Date.parse(batch.created_at);
    const ratio = Math.min(1, (Date.now() - start) / duration);
    const failed = scene === "failed" && batch.id !== "batch-1";
    const status = cancel ? "cancelled" : ratio < 1 ? "running" : failed ? "failed" : "succeeded";
    batch.status = status;
    const plan = plans.find(p => p.last_batch_id === batch.id);
    if (plan) plan.last_status = status;
    if (status !== "running") batch.finished_at = iso(start + ratio * duration);
    for (const item of batch.items) {
      item.status = status;
      const attempt = item.attempts[0];
      attempt.stage = ratio < 0.4 ? "remote_script" : ratio < 0.8 ? "v4_archive_primary" : "cleanup";
      attempt.bytes_done = Math.round(ratio * 128 * mib);
      attempt.updated_at = batch.finished_at ?? iso(Date.now());
      attempt.progress = { phase: attempt.stage, generation: batch.id, started_at: batch.created_at,
        observed_at: attempt.updated_at, bytes_done: attempt.bytes_done, bytes_total: attempt.bytes_total, status };
      if (status === "failed") item.reason = attempt.reason = "insufficient_space";
      if (status !== "succeeded") continue;
      const id = "backup-" + item.item_id;
      item.backup_id = id;
      const template = item.source.template_name ?? item.workload_id;
      const format = configs.get(item.workload_id)?.compression ?? "gzip";
      const object = { id: "object-" + id, kind: "archive", store_id: "primary", storage_tier: "primary", compression: format,
        layout: "recovery_point_v4", status: "available", size_bytes: (format === "gzip" ? 37 : 128) * mib,
        digest: "sample-" + id, backup_ids: [id] };
      const objects = [object];
      if (batch.storage_mode === "dual") {
        for (const old of records.filter(r => r.workload_id === item.workload_id))
          old.objects = old.objects?.filter(o => o.storage_tier !== "independent");
        objects.push({ ...object, id: "copy-" + id, store_id: "independent", storage_tier: "independent" });
      }
      batch.archives.push({ rule_id: item.member_id, status: "succeeded", object_id: object.id, copies: [] });
      records.unshift({ id, batch_id: batch.id, plan_id: batch.plan_id, source_kind: "workload",
        workload_id: item.workload_id, workload_name: item.source.workload_name, server_id: item.server_id,
        server_name: item.source.server_name, template_id: template, template_name: template,
        version: item.source.version, revision: 1, manifest_digest: "sample-" + id, size_bytes: 128 * mib,
        recovery_point: batch.recovery_point, storage_mode: batch.storage_mode, saved_at: attempt.updated_at, data_at: batch.created_at,
        status: "available", protected: false, source_verified: true, compression: format, entry_count: 245,
        objects });
    }
  }

  for (const plan of [...plans].reverse()) {
    run(plan, Date.now() - (plan.enabled ? 3600000 : 172800000), "scheduled");
    advance(batches[0]);
  }

  async function respond(path: string, options: RequestInit): Promise<Envelope<unknown>> {
    const { pathname, searchParams } = new URL(path, "http://prototype.local");
    const [, group, rawId = "", action = "", detail = ""] = pathname.split("/");
    const id = rawId && decodeURIComponent(rawId);
    const method = options.method ?? "GET";
    const read = method === "GET";
    if (!read && scene === "readonly") throw new ApiError(403, "READ_ONLY", "当前场景只读。");
    if (scene === "slow") await new Promise(resolve => setTimeout(resolve, 1500));
    options.signal?.throwIfAborted();
    if (scene === "error" && (pathname === "/system/settings" ||
        pathname === "/system/update" || pathname.startsWith("/system/update/") ||
        ["servers", "server-deletions", "workloads", "tasks", "project-templates", "template-operations",
          "certificates", "certificate-accounts", "certificate-runs", "certificate-settings",
          "certificate-requests", "certificate-sync-requests", "cloudflare",
          "backup-plans", "workload-backups", "backup-batches", "backup-storage"].includes(group)))
      throw new ApiError(503, "UNAVAILABLE", "模拟读取失败，请切换原型场景。");
    const app = await runtime;
    const projectSim = await projectRuntime;
    const { cloudflare, certSim, dnsSim } = await certRuntime;
    const serverSim = await serverRuntime;
    options.signal?.throwIfAborted();
    projectSim.advance();
    certSim.advance();
    app.advance();
    serverSim.advance();
    ops.advance();
    for (const batch of batches) advance(batch);
    const body = typeof options.body === "string" ? JSON.parse(options.body) : {};
    const unsupported = new ApiError(501, "NOT_SIMULATED", "原型未模拟此操作，未连接真实服务。");
    if (pathname === "/system/update" || pathname.startsWith("/system/update/")) {
      return systemUpdate.handle(pathname, method, body, searchParams);
    }
    if (group === "cloudflare") {
      if (dnsSim.matches(pathname)) {
        return dnsSim.handle(
          pathname,
          method,
          body,
          searchParams,
          typeof options.body === "string" ? options.body : undefined,
        );
      }
      return cloudflare.handle(pathname, method, body, searchParams, options);
    }
    if (["certificates", "certificate-accounts", "certificate-runs", "certificate-settings",
      "certificate-requests", "certificate-sync-requests"].includes(group))
      return certSim.handle(pathname, method, body, searchParams, options);
    if (read && pathname === "/backup-system/status") return { data: { mode: "v2_active", schema_generation: 2 } };
    if (read && pathname === "/backup-storage") return { data: stores.snapshot() };
    if (group === "backup-storage" && method === "POST") return { data: stores.maintain(id, body) };
    if (pathname === "/system/settings" && (read || method === "PUT")) return { data: await stores.settings(read ? undefined : body) };
    if (read && group === "servers" && id === "edge" && action === "metrics" && !detail && scene === "partial") {
      const key = "metrics:" + id;
      if (!partialFailed.has(key)) {
        partialFailed.add(key);
        throw new ApiError(503, "UNAVAILABLE", "模拟监控历史读取失败，请点击重新读取。");
      }
    }
    if (group === "servers") return serverSim.handleServer(id, action, detail, method, body, searchParams, options);
    if (group === "server-deletions") return serverSim.handleDeletion(id, method);
    if (group === "backup-imports") return { data: await transfers.imports(id, action, detail, method, body, options) };
    if (group === "backup-objects" && read) return { data: transfers.archive(id) };
    if ((group === "workload-backups" || group === "backup-objects") && method === "POST" &&
        (action === "download-preview" || action === "download-ticket"))
      return { data: transfers.download(group, id, action, body) };
    if (read && group === "tasks" && !id && scene === "partial") {
      const key = pathname + "?" + searchParams.toString();
      if (!partialFailed.has(key)) {
        partialFailed.add(key);
        throw new ApiError(503, "UNAVAILABLE", "模拟任务数据局部读取失败，请点击刷新重试。");
      }
    }
    if (read && group === "tasks") return app.taskList(id, searchParams);
    if (group === "workloads") {
      if (action === "backups" && method === "POST") {
        ops.confirm("backup-" + id, body);
        const w = app.workload(id);
        const plan = samplePlan("manual-" + id, w.name, false);
        const member = plan.groups[0].members[0];
        member.workload_id = id;
        member.source = { workload_name: w.name, template_name: w.template_name, server_id: w.server_id,
          server_name: requireItem(app.servers, w.server_id).name, version: w.deployed_version ?? 1, revision: w.deployed_revision };
        return { data: run(plan, Date.now(), "manual", true) };
      }
      return { data: app.handle(id, action, detail, method, body, searchParams) };
    }
    if (group === "project-templates") return projectSim.handleTemplate(id, action, detail, method, searchParams, options);
    if (group === "template-operations") return projectSim.handleOperation(id, method);
    if (method === "POST" && (group === "backup-plans" && action === "preview" ||
        group === "workload-backups" && action === "delete-preview" ||
        group === "backup-batches" && action === "retry-preview")) {
      const blocked = group === "workload-backups" && requireItem(records, id).protected;
      const bound = group === "workload-backups" && app.workloads.some(w =>
        w.initial_backup?.backup_id === id && w.initial_backup.phase !== "consumed");
      return { data: { scope: { id }, expires_at: iso(Date.now() + 300000), warnings: [],
        blockers: blocked ? [{ reason: "backup_protected" }] : bound ? [{ reason: "backup_in_use" }] : [], confirm_token: "sample-confirm" } };
    }
    if (group === "backup-plans") {
      if (read && action) throw unsupported;
      if (read) return { data: id ? requireItem(plans, id) : plans };
      if ((!id && method === "POST") || (id && !action && method === "PUT")) {
        const previous = id ? requireItem(plans, id) : undefined;
        const plan: Plan = { ...body, id: id || "plan-" + ++sequence, revision: (previous?.revision ?? 0) + 1,
          next_runs: nextRuns(body.schedule),
          enabled: previous?.enabled ?? false, last_batch_id: previous?.last_batch_id, last_status: previous?.last_status };
        const { workloads, servers } = app;
        for (const member of plan.groups.flatMap(g => g.members)) {
          const w = requireItem(workloads, member.workload_id);
          member.source = { workload_name: w.name, server_name: requireItem(servers, w.server_id).name,
            server_id: w.server_id, template_name: w.template_name, version: w.deployed_version ?? 1, revision: w.deployed_revision };
        }
        if (previous) plans.splice(plans.indexOf(previous), 1, plan);
        else plans.unshift(plan);
        return { data: plan };
      }
      if (method !== "POST") throw unsupported;
      const plan = requireItem(plans, id);
      if (action === "run") return { data: run(plan) };
      if (action === "delete") plans.splice(plans.indexOf(plan), 1);
      else if (action === "enable" || action === "disable") {
        plan.enabled = action === "enable";
        plan.revision++;
      } else throw unsupported;
      return { data: plan };
    }
    if (group === "backup-batches") {
      if (read && action) throw unsupported;
      if (read) return id ? { data: requireItem(batches, id) } : page(batches, searchParams);
      if (method !== "POST") throw unsupported;
      const batch = requireItem(batches, id);
      if (action === "cancel") { advance(batch, true); return { data: {} }; }
      if (action === "retry") return { data: run(standalone.get(id) ?? requireItem(plans, batch.plan_id!), Date.now(), "retry", standalone.has(id)) };
    }
    if (group === "workload-backups") {
      if (read && !id) return page(records, searchParams);
      if (read && action === "restore-options") return { data: app.options(requireItem(records, id)) };
      if (read && action === "events") return { data: [], meta: { total: 0 } };
      if (read && action) throw unsupported;
      if (!read && !["protection", "delete", "verify"].includes(action)) throw unsupported;
      const record = requireItem(records, id);
      if (read && !action) return { data: record };
      if (method === "PUT" && action === "protection") {
        record.protected = body.protected;
        record.revision++;
        return { data: {} };
      }
      if (method === "POST" && action === "delete" && !record.protected &&
          !app.workloads.some(w => w.initial_backup?.backup_id === id && w.initial_backup.phase !== "consumed")) {
        const batch = batches.find(b => b.id === record.batch_id);
        if (batch) batch.archives = batch.archives.filter(a => !record.objects?.some(o => o.id === a.object_id));
        record.status = "deleted";
        record.objects = [];
        return { data: {} };
      }
      if (method === "POST" && action === "verify") {
        return { data: ops.start("verify", 3000, { size: record.objects?.[0]?.size_bytes,
          finish() { record.verified_at = iso(Date.now()); } }) };
      }
    }
    if (read && group === "backup-operations") return { data: ops.status(id) };
    if (read && !group.startsWith("backup-")) return demoApi(path, options);
    throw unsupported;
  }

  return async <T>(path: string, options: RequestInit = {}) => {
    const result = await respond(path, options);
    return (result.data instanceof Response ? result : structuredClone(result)) as Envelope<T>;
  };
}
