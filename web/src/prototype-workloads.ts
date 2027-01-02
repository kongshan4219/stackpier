import { ApiError } from "./api";
import type { BackupRecord } from "./backup-records";
import type { Restore } from "./backup-restore";
import type { WorkloadBackupCfg } from "./backup-workload";
import type { Storage } from "./backups";
import type { ProjectWorkload } from "./instance-editor";
import type { Server, Task } from "./types";
import { demoApi } from "./demo";
import { conflict, type Operations } from "./prototype-operations";
import type { PrototypeProjects } from "./prototype-projects";

const now = () => new Date().toISOString();
type Changes = Partial<ProjectWorkload> & { clear_initial_backup?: boolean; deploy_token?: string;
  confirm_token?: string; remove_mode?: string; passed?: boolean; checks?: string[] };

export async function createWorkloads(records: BackupRecord[], ops: Operations, scene: string,
  configs: Map<string, WorkloadBackupCfg>, storage: Storage) {
  const workloads = scene === "empty" ? [] : structuredClone((await demoApi<ProjectWorkload[]>("/workloads")).data);
  for (const w of workloads) w.template_id ??= w.template_name;
  const servers = scene === "empty" ? [] : structuredClone((await demoApi<Server[]>("/servers")).data);
  const tasks = scene === "empty" ? [] : structuredClone((await demoApi<Task[]>("/tasks")).data);
  const restores = new Map<string, Restore>();
  const pending = new Map<Task, { w: ProjectWorkload; full: boolean }>();
  let projects: PrototypeProjects | undefined;
  let serial = 0;

  function bindProjects(next: PrototypeProjects) {
    projects = next;
    for (const w of workloads) {
      const tpl = next.resolve(w.template_id ?? w.template_name);
      if (tpl) {
        w.template_id = tpl.template_id ?? w.template_name;
        w.template_name = tpl.template_name;
        if (tpl.latest_version != null) w.latest_version = tpl.latest_version;
      }
    }
  }

  function workload(id: string) {
    return workloads.find(w => w.id === id) ?? conflict("当前场景没有此工作负载。");
  }

  function options(record: BackupRecord) {
    if (projects) return projects.restoreOptions(record);
    if (record.status !== "available") conflict("当前备份不可用于恢复。");
    return { version: record.version, template_id: record.template_id, snapshot_available: true,
      recommended_version: record.version, candidates: [{ template_id: record.template_id, target_version: record.version,
        supports_script_restore: true, supports_extract_restore: true, script_status: "available" }] };
  }

  function save(body: Changes, item?: ProjectWorkload) {
    if (item?.remote_touched && (body.initial_backup || body.clear_initial_backup)) conflict("只能修改未部署草稿的初始数据。");
    if (!item && workloads.some(w => w.slug === body.slug && w.server_id === body.server_id)) conflict("实例标识已存在。");
    const requestedTemplate = body.template_id ?? item?.template_id ?? item?.template_name ?? body.template_name!;
    const resolved = projects?.resolve(requestedTemplate);
    if (projects) {
      if (!resolved) conflict("当前场景没有此项目模板。");
      if (resolved.directory_missing) conflict("所选项目模板目录缺失。");
      if (resolved.latest_version == null) conflict("所选项目模板尚未登记版本，请先扫描登记。");
    }
    const templateId = resolved?.template_id ?? requestedTemplate;
    const templateName = resolved?.template_name ?? body.template_name ?? item?.template_name ?? requestedTemplate;
    const w: ProjectWorkload = {
      id: "draft-" + ++serial, name: "", slug: "", server_id: "", description: "", type: "docker_compose",
      desired_state: "running", observed_state: "unknown", spec_json: {}, env_json: {}, latest_version: 1,
      synced_version: null, sync_target_version: null, deployed_version: null, deployed_revision: 0,
      remote_touched: false, uninstalled: false, start_block_reason: null, ...item, ...body,
      template_id: templateId,
      template_name: templateName,
      config_revision: (item?.config_revision ?? 0) + 1,
      has_pending_changes: true,
    };
    if (body.clear_initial_backup) { restores.delete(w.id); delete w.initial_backup; }
    if (body.initial_backup) {
      const binding = body.initial_backup;
      const source = records.find(r => r.id === binding.backup_id);
      if (!source || source.status !== "available" || (source.template_id !== templateId && source.template_id !== templateName))
        conflict("请重新选择与模板匹配的可用备份。");
      const restoreOpts = options(source);
      if (!restoreOpts.candidates.some(c => c.target_version === binding.target_version))
        conflict("所选恢复目标版本不可用。");
      w.initial_backup = { ...binding, id: "restore-" + w.id, phase: "bound" };
      restores.set(w.id, { ...binding, revision: 1, phase: "bound", verification: "pending",
        awaiting_start: false, published: false, file_verified: false });
    }
    w.latest_version = resolved?.latest_version ?? workloads.find(other => other.template_name === templateName)?.latest_version ?? w.latest_version;
    w.validated_version = w.initial_backup?.phase === "bound" ? w.initial_backup.target_version : w.latest_version ?? 1;
    if (item) Object.assign(item, w);
    else workloads.unshift(w);
    return w;
  }

  function advance() {
    for (const [task, { w, full }] of pending) {
      const elapsed = Date.now() - Date.parse(task.created_at);
      const restore = task.action === "deploy" && w.initial_backup?.phase !== "consumed" ? restores.get(w.id) : undefined;
      const finished = elapsed >= (restore ? 4800 : 1800);
      const failed = scene === "failed" || servers.find(s => s.id === w.server_id)?.status === "offline";
      const review = !!restore && !failed && scene === "review";
      if (restore) {
        restore.phase = finished ? failed ? "failed" : review ? "needs_review" : "consumed" :
          ["deploying_files", "uploading", "restoring", "publish_intent"][Math.floor(elapsed / 1200)];
        w.initial_backup!.phase = restore.phase;
        restore.file_verified = elapsed >= 2400;
        restore.published = finished && !failed && !review;
      }
      if (!finished) continue;
      task.status = failed || review ? "failed" : "succeeded";
      task.finished_at = now();
      task.output = review ? "发布回执丢失，请核实恢复现场。" : failed ? "模拟执行失败，请核实现场。" : "模拟操作已完成。";
      pending.delete(task);
      if (failed || review) {
        task.error_message = task.output;
        if (restore) {
          w.remote_touched = true;
          w.observed_state = review ? "unknown" : "failed";
          w.start_block_reason = review ? "needs_review" : "restore_failed";
        }
        continue;
      }
      if (task.action === "remove") {
        if (full) workloads.splice(workloads.indexOf(w), 1);
        else { w.uninstalled = true; w.observed_state = "uninstalled"; }
        continue;
      }
      if (task.action === "deploy") {
        w.remote_touched = true;
        w.uninstalled = false;
        w.deployed_version = w.synced_version = task.target_version!;
        w.deployed_revision = w.config_revision;
        w.has_pending_changes = false;
        w.last_synced_at = now();
      }
      const timer = w.type === "systemd_timer";
      const stopped = task.action === "stop" || task.action === "deploy" && ["stopped", "disabled"].includes(w.desired_state);
      w.observed_state = stopped ? timer ? "disabled" : "stopped" : timer ? "enabled" : "running";
      const binding = restores.get(w.id);
      if (binding?.phase === "consumed" && (task.action === "start" || restore)) binding.awaiting_start = stopped;
      w.desired_state = w.observed_state;
      if (w.type === "docker_compose") {
        w.compose_services = [{ service: w.slug, containers: [{ name: w.slug + "-1",
          state: stopped ? "exited" : "running", health: stopped ? null : "healthy", exit_code: stopped ? 0 : null }] }];
      }
    }
  }

  function action(w: ProjectWorkload, name: string, body: Changes) {
    if (!["start", "stop", "restart", "trigger", "remove", "deploy"].includes(name)) conflict("不支持此操作。");
    if ([...pending.values()].some(p => p.w === w)) conflict("此实例已有任务执行中。");
    if (w.start_block_reason && !["remove", "stop"].includes(name)) conflict("恢复状态未确认，不能重复执行。");
    if (name === "deploy") {
      ops.confirm("deploy-" + w.id + "-" + w.config_revision, { confirm_token: body.deploy_token });
    }
    if (name === "remove" && body.remove_mode === "full") ops.confirm("remove-" + w.id, { confirm_token: body.confirm_token });
    const tpl = projects?.resolve(w.template_id ?? w.template_name);
    const targetVersion = w.initial_backup?.phase === "bound"
      ? w.initial_backup.target_version
      : (tpl?.latest_version ?? w.validated_version ?? w.latest_version ?? 1);
    const task: Task = { id: "task-sample-" + ++serial, action: name, status: "running", workload_id: w.id,
      server_id: w.server_id, template_name: tpl?.template_name ?? w.template_name, payload_json: { workload_name: w.name, workload_slug: w.slug, config_revision: w.config_revision },
      target_version: targetVersion, output: "模拟执行中…", error_code: "", error_message: "",
      created_at: now(), started_at: now(), finished_at: null };
    tasks.unshift(task);
    pending.set(task, { w, full: body.remove_mode === "full" });
    return { task_id: task.id };
  }

  function handle(id: string, section: string, detail: string, method: string, body: Changes, params: URLSearchParams) {
    if (!id && method === "POST") return save(body);
    if (!id && method === "GET") return workloads.filter(w => ["server_id", "type"].every(k =>
      !params.get(k) || params.get(k) === w[k as "server_id" | "type"]));
    const w = workload(id);
    if (!section && method === "GET") return w;
    if (!section && method === "PATCH") return save(body, w);
    if (!section && method === "DELETE" && !w.remote_touched) {
      workloads.splice(workloads.indexOf(w), 1);
      restores.delete(id);
      return {};
    }
    if (section === "logs") return { workload_id: id, content: "[原型] " + w.name + " · " + w.observed_state };
    if (section === "sync" && method === "POST") { w.last_synced_at = now(); return w; }
    if (section === "deploy-preview") {
      if (w.initial_backup?.phase === "failed" || w.initial_backup?.phase === "needs_review")
        conflict("请先核实恢复状态，不能重复执行。");
      const tplRef = w.template_id ?? w.template_name;
      const tpl = projects?.resolve(tplRef);
      if (tpl?.directory_missing) conflict("关联的项目模板目录缺失，暂无法部署。");
      const binding = w.initial_backup;
      const version = binding?.phase === "bound"
        ? binding.target_version
        : (tpl?.latest_version ?? w.validated_version ?? w.latest_version ?? 1);
      const fileChanges = projects
        ? projects.diffVersions(tplRef, w.deployed_version, version)
        : { added: 2, modified: 0, deleted: 0 };
      return { ...w, template_name: tpl?.template_name ?? w.template_name, target_version: version, sync_versions: [version], file_changes: fileChanges,
        repairs: [], extra_deletions: [], unexpected_overwrites: [], conflicts: [],
        restore: binding?.phase === "bound" ? { backup_id: binding.backup_id, target_version: binding.target_version,
          restore_mode: binding.restore_mode, extract_subdir: binding.extract_subdir } : undefined,
        deploy_token: ops.preview("deploy-" + id + "-" + w.config_revision, {}, {}).confirm_token };
    }
    if (section === "remove-preview") return { backup_impact: { retained_records: records.filter(r => r.workload_id === id).length },
      confirm_token: ops.preview("remove-" + id, {}, {}).confirm_token };
    if (section === "actions" && method === "POST") return action(w, detail, body);
    if (section === "restore") {
      const restore = restores.get(id) ?? conflict("此实例未绑定初始数据。");
      if (detail === "reconcile" && method === "POST" && restore.phase === "needs_review") {
        restore.phase = w.initial_backup!.phase = "consumed";
        restore.published = true;
        w.start_block_reason = null;
        w.synced_version = w.deployed_version = restore.target_version;
        w.deployed_revision = w.config_revision;
        w.has_pending_changes = false;
        w.observed_state = "running";
        restore.revision++;
      }
      if (detail === "verification" && method === "POST") {
        if (restore.phase !== "consumed" || restore.awaiting_start || !body.checks?.length) conflict("请先完成恢复并填写核验项。");
        restore.verification = body.passed ? "passed" : "failed";
        restore.verified_at = now();
        restore.checks = body.checks;
        restore.revision++;
        const source = records.find(r => r.id === restore.backup_id)!;
        source.verification = restore.verification;
        source.business_verified_at = restore.verified_at;
      }
      return restore;
    }
    const config: WorkloadBackupCfg = configs.get(id) ?? { workload_id: id, revision: 1, compression: "gzip",
      cache_enabled: false, max_bytes: 0, export_timeout_sec: 0, archive_timeout_sec: 0 };
    if (section === "backup-config") {
      if (method === "PUT") {
        Object.assign(config, body, { revision: config.revision + 1 });
        configs.set(id, config);
      }
      return config;
    }
    if (section === "backup-options") {
      const scriptStatus = projects?.versionBackupStatus(w.template_id ?? w.template_name, w.deployed_version);
      const supported = w.remote_touched && !w.uninstalled && (scriptStatus ? scriptStatus.status === "available" : true);
      const reason = !w.remote_touched || w.uninstalled
        ? "source_unavailable"
        : scriptStatus && scriptStatus.status !== "available"
          ? (scriptStatus.reasons?.[0] ?? "script_missing")
          : undefined;
      return { workload_id: id, deployed_version: w.deployed_version,
        deployed_revision: w.deployed_revision, supported,
        ...(scriptStatus && { script_status: scriptStatus }),
        ...(reason && { reason }),
        effective_config: { ...config, max_bytes: config.max_bytes || storage.limits.max_item_bytes,
          export_timeout_sec: config.export_timeout_sec || 3600,
          archive_timeout_sec: config.archive_timeout_sec || storage.limits.archive_timeout_sec || 3600 } };
    }
    if (section === "backup-preview") return ops.preview("backup-" + id, {}, { workload_name: w.name, server_id: w.server_id });
    conflict("原型未模拟此工作负载操作。");
  }

  function taskList(id: string, params: URLSearchParams) {
    if (id) {
      const task = tasks.find(t => t.id === id);
      if (!task) throw new ApiError(404, "NOT_FOUND", "当前场景中没有此任务。");
      return { data: task };
    }
    const rows = tasks.filter(t => (["server_id", "workload_id", "status"] as const).every(k => !params.get(k) || params.get(k) === t[k]));
    const start = Number(params.get("offset"));
    return { data: rows.slice(start, start + Number(params.get("limit") ?? rows.length)), meta: { total: rows.length } };
  }
  return { handle, workloads, workload, servers, tasks, taskList, advance, options, bindProjects };
}
