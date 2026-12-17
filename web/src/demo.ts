import { version as webVersion } from "../package.json";
import { ApiError } from "./api";
import type { Api, Envelope } from "./api";
import type { Artifact, MappingKind, MappingResult, MappingTarget, Metric, Server, Task, Volume, Workload } from "./types";

const demoTime = Date.now();
const at = (minutesAgo: number) => new Date(demoTime - minutesAgo * 60_000).toISOString();
const gib = 1024 ** 3;

function server(id: string, name: string, host: string, status: string, os: string, ram: number): Server {
  return {
    id, name, host, status, os_info: os, port: 22, username: "ops", auth_type: "private_key",
    use_sudo: false, managed_root: "/opt/stackpier", monitor_enabled: true, monitor_interval_sec: 30,
    last_error: status === "offline" ? "最近一次 SSH 连接超时" : "",
    last_seen_at: status === "unknown" ? null : at(status === "offline" ? 28 : 2),
    host_key_fingerprint: "", arch: os ? "x86_64" : "", cpu_cores: os ? ram / 2 : 0,
    memory_total_bytes: ram * gib, capabilities: { sudo: true, systemd: true, docker_compose: id !== "backup" },
    created_at: at(8760), updated_at: at(2),
  };
}

const servers = [
  server("edge", "边缘网关", "10.0.1.11", "online", "Debian 12", 8),
  server("application", "应用主机", "10.0.1.24", "online", "Ubuntu 24.04 LTS", 16),
  server("build", "构建节点", "10.0.1.31", "online", "Debian 12", 16),
  server("backup", "备份节点", "10.0.1.42", "offline", "Ubuntu 22.04 LTS", 8),
  server("staging", "预发主机", "10.0.1.55", "unknown", "", 0),
];

const workloadSamples = [
  ["gateway", "edge", "边缘反向代理", "docker_compose", "running"],
  ["web", "application", "Web 应用", "docker_compose", "running"],
  ["report", "application", "报表生成", "systemd_timer", "enabled"],
  ["worker", "build", "构建 Worker", "binary", "running"],
  ["db-backup", "backup", "数据库备份", "systemd_timer", "server_offline"],
  ["collect", "edge", "日志采集", "systemd_service", "running"],
] as const;

const workloads: Workload[] = workloadSamples.map(([id, serverId, name, type, state]) => ({
  id, server_id: serverId, name, type, slug: id, description: "",
  desired_state: type === "systemd_timer" ? "enabled" : "running", observed_state: state,
  config_revision: id === "worker" ? 3 : 1, deployed_revision: 1, has_pending_changes: id === "worker",
  last_synced_at: at(3), created_at: at(4380), updated_at: at(18),
}));

const previewSlug = "report-preview";
const previewDir = `/opt/stackpier/workloads/${previewSlug}`;
const previewEntries = [
  { kind: "file", source: "reports/app.toml", target: "config/app.toml", result: "confirmed" },
  { kind: "directory", source: "reports/templates", target: "templates", result: "unknown" },
  { kind: "directory", source: "reports/assets", target: "assets", result: "not_started" },
] as const;

function previewResults(interrupted: boolean, updatedAt: string): MappingResult[] {
  return previewEntries.map(({ kind, source, target, result }) => ({
    kind, raw_mapping: `${source}:${target}`, target_path: `${previewDir}/${target}`,
    result: interrupted ? result : "not_started", updated_at: updatedAt,
  }));
}

const interruptedResults = previewResults(true, at(6));
const mappingsOfKind = (kind: MappingKind) => interruptedResults.filter((row) => row.kind === kind).map((row) => row.raw_mapping);
const preview: Workload & { spec_json: Record<string, string> } = {
  id: previewSlug, slug: previewSlug, server_id: "edge", name: "报表预览", type: "systemd_service",
  description: "从后端同步报表配置、模板和静态资源。", spec_json: { exec_start: "/usr/local/bin/report-preview" },
  data_mappings: { file: mappingsOfKind("file"), directory: mappingsOfKind("directory") },
  desired_state: "running", observed_state: "unknown", config_revision: 1, deployed_revision: 0,
  has_pending_changes: true, last_synced_at: null, created_at: at(30), updated_at: at(6),
};
workloads.push(preview);

const mappingTargets: MappingTarget[] = interruptedResults.map((row, index) => ({
  id: `preview-target-${index}`, server_id: preview.server_id, target_path: row.target_path, kind: row.kind,
  reference_state: "referenced", sync_state: previewEntries[index].result === "not_started" ? "configured_only" : row.result === "confirmed" ? "synced" : "unknown",
  first_seen_at: preview.created_at, last_synced_at: row.result === "confirmed" ? row.updated_at : undefined,
  references: [{ workload_id: preview.id, workload_slug: preview.slug, workload_name: preview.name,
    raw_mapping: row.raw_mapping, active: true, detached: false, updated_at: preview.created_at }],
}));
mappingTargets.push({
  id: "old-report-assets", server_id: "edge", target_path: "/opt/stackpier/workloads/old-report/assets", kind: "directory",
  reference_state: "unreferenced", sync_state: "synced", first_seen_at: at(4380), last_synced_at: at(190),
  references: [{ workload_id: "old-report", workload_slug: "old-report", workload_name: "旧版报表",
    raw_mapping: "reports/assets:assets", active: false, detached: false, updated_at: at(120) }],
});

const artifacts: Artifact[] = [
  { id: "worker-23", name: "build-worker", version: "2.3.0", filename: "worker-linux-amd64", size_bytes: 22_185_574, sha256: "1bba86d899b65078677a33e66ae8d02dbc159f5bf8a8fd100105c7886a0809e53", created_at: at(34) },
  { id: "worker-22", name: "build-worker", version: "2.2.1", filename: "worker-linux-amd64", size_bytes: 21_153_862, sha256: "fabbc740d798b75be2a131ff09088536dbefd721d68900ca4fed90abce978871a", created_at: at(5193) },
  { id: "collector-14", name: "collector", version: "1.4.2", filename: "collector-linux-amd64", size_bytes: 9_347_840, sha256: "4dd2816c073e967d25844318a87cf7217936d104268e8b40f1c4daf25a1f30d18", created_at: at(8400) },
];

function task(id: string, workload: Workload, action: string, status: string, age: number): Task {
  const failed = status === "failed";
  return {
    id, workload_id: workload.id, server_id: workload.server_id, action, status,
    payload_json: { workload_name: workload.name, workload_slug: workload.slug, config_revision: workload.config_revision },
    output: failed ? "[stackpier] 目标主机连接超时。" : "[stackpier] 已读取目标服务器配置。\n[stackpier] " + (status === "running" ? "正在执行请求。" : "任务已执行完成。"),
    error_code: failed ? "SSH_TIMEOUT" : "", error_message: failed ? "连接目标服务器超时" : "",
    created_at: at(age), started_at: at(age), finished_at: status === "running" ? null : at(age - 1),
  };
}

const tasks: Task[] = [
  task("task-419", workloads[3], "deploy", "running", 3),
  {
    ...task("preview-interrupted", preview, "deploy", "failed", 7),
    output: interruptedResults.slice(0, 2).map((row) => `[sync] applying ${row.kind} target ${row.target_path}`).join("\n"),
    error_code: "TASK_INTERRUPTED", error_message: "task interrupted by server restart",
    sync_failure_stage: "sync", mapping_results: interruptedResults,
  },
  task("task-418", workloads[1], "restart", "succeeded", 14),
  {
    ...task("preview-residuals", preview, "deploy", "failed", 21),
    error_code: "CONFLICT", output: "",
    error_message: `remote workload directory is not empty; clean residual files before first deploy (reason=namespace_residuals_exist; paths=${previewDir}/.old, ${previewDir}/data)`,
    sync_failure_stage: "prepare", mapping_results: previewResults(false, at(20)),
  },
  task("task-417", workloads[4], "trigger", "failed", 31),
  task("task-416", workloads[0], "deploy", "succeeded", 69),
  task("task-415", workloads[5], "start", "succeeded", 117),
  task("task-414", workloads[2], "trigger", "succeeded", 143),
];

function sample(host: Server, minutes: number, index: number): Metric {
  const usedDisk = (host.id === "edge" ? 39 : 63) * gib;
  const phase = index + servers.indexOf(host) * 13;
  const cpu = 28 + 9 * Math.sin(phase / 3) + 6 * Math.sin(phase * 1.8) + 35 * Math.max(0, Math.cos(phase / 2.7)) ** 8;
  const memory = 0.57 + Math.sin(phase / 7) * 0.08 + Math.cos(phase / 3) * 0.035;
  return {
    id: index, server_id: host.id, collected_at: at(minutes), cpu_percent: Math.round(cpu),
    load_1: 0.68, load_5: 0.57, load_15: 0.61,
    mem_used_bytes: Math.round(host.memory_total_bytes * memory), mem_total_bytes: host.memory_total_bytes,
    disk_used_bytes: usedDisk, disk_total_bytes: 160 * gib, uptime_sec: 984002,
    disks: [{ device: "/dev/vda1", mount_point: "/", fs_type: "ext4", used_bytes: usedDisk, total_bytes: 160 * gib, avail_bytes: 160 * gib - usedDisk, used_percent: usedDisk / (160 * gib) * 100 }],
    net_rx_bytes_per_sec: 51_920 + index * 215, net_tx_bytes_per_sec: 19_407 + index * 240,
  };
}

function list<T>(data: T[], total = data.length): Envelope<T[]> {
  return { data, meta: { total } };
}

function find<T extends { id: string }>(data: T[], id: string): T {
  const value = data.find((item) => item.id === id);
  if (!value) throw new ApiError(404, "NOT_FOUND", "未找到演示资源。");
  return value;
}

const exampleVersion = demoTime - 60 * 60_000;
const instances = workloads.filter(w => w !== preview).map(w => ({
  ...w, template_name: w.slug, latest_version: exampleVersion, synced_version: exampleVersion,
  deployed_version: exampleVersion, remote_touched: true, uninstalled: false, start_block_reason: null,
  spec_json: w.type === "docker_compose" ? { compose_file: "compose.yaml" }
    : w.type === "binary" ? { executable: "bin/worker", working_dir: ".", args: [], restart_policy: "on-failure" }
    : { exec_start: "/bin/sh ./run.sh", working_dir: ".", ...(w.type === "systemd_timer" && {
      persistent: true, schedule_type: "cron", schedule: "0 3 * * *",
    }) },
  compose_services: w.type === "docker_compose" ? [{ service: w.slug, containers: [
    { name: w.slug + "-1", state: "running", health: "healthy", exit_code: null },
  ] }] : null,
  env_json: {},
}));

const templates = instances.map(w => ({
  template_name: w.template_name, latest_version: exampleVersion, directory_missing: false,
  deployment_relations_verified: true, has_updates: w.id === "web", locked: false, auto_scan: w.type === "docker_compose",
}));

function readFixture(path: string): Envelope<unknown> {
  const { pathname, searchParams } = new URL(path, "http://demo.local");
  const [, group, encodedId, section, action] = pathname.split("/");
  const id = encodedId && decodeURIComponent(encodedId);
  switch (group) {
    case "system":
      if (id === "update" && section === "backups") return { data: [
        { id: "demo-1", version: "v0.3.1", size_bytes: 46200315, created_at: at(180), has_templates: true,
          can_delete: true, can_restore: true, reason: "" },
        { id: "demo-2", version: "v0.1.1", size_bytes: 23915724, created_at: at(8640), has_templates: false,
          can_delete: true, can_restore: false, reason: "备份不完整或与当前安装不兼容" },
      ] };
      if (id === "settings") return { data: {
        config_path: "/opt/stackpier-server/config.json",
        mode: "managed",
        can_write: false,
        can_restart: false,
        readonly_reason: "只读演示仅展示示例系统配置，连接真实后端后可修改并保存。",
        revision: "demo-revision-00000000000000000000",
        restart_required: false,
        pending_fields: [],
        master_key_configured: true,
        master_key_changed_pending: false,
        readonly: {
          data_dir: "./data",
          data_dir_resolved: "/opt/stackpier-server/data",
          db_path: "./data/stackpier.db",
          db_path_resolved: "/opt/stackpier-server/data/stackpier.db",
          artifact_dir_resolved: "/opt/stackpier-server/data/artifacts",
        },
        settings: {
          listen_addr: "127.0.0.1:8080",
          artifact_dir: "./data/artifacts",
          max_artifact_size_bytes: 1073741824,
          monitor_default_interval_sec: 30,
          monitor_retention_days: 7,
          deploy_timeout_sec: 1800,
          compose_wait_timeout_sec: 120,
          probe_timeout_sec: 10,
          task_max_concurrency: 4,
          task_output_max_bytes: 524288,
          workload_backup_dir: "/opt/stackpier-server/workload-backups",
          backup_destinations: [],
          backup_webhooks: [],
          backup_limits: {
            fetch_concurrency: 2,
            destination_concurrency: 1,
            min_free_bytes: 1073741824,
            max_item_bytes: 4294967296,
            max_entries: 100000,
            export_timeout_sec: 3600,
            no_progress_timeout_sec: 120,
          },
        },
        defaults: {
          min_max_artifact_size_bytes: 1024,
          min_monitor_interval_sec: 5,
          min_monitor_retention_days: 1,
          min_probe_timeout_sec: 1,
          min_task_max_concurrency: 1,
          min_task_output_max_bytes: 4096,
          min_master_key_length: 16,
          backup_limits: {
            fetch_concurrency: 2,
            destination_concurrency: 1,
            min_free_bytes: 1073741824,
            max_item_bytes: 4294967296,
            max_entries: 100000,
            export_timeout_sec: 3600,
            no_progress_timeout_sec: 120,
          },
        },
        last_operation: null,
      } };
      if (id === "update") return { data: section === "latest"
        ? { version: "v0.4.0", newer: true, installable: true, published_at: at(60),
          notes: "### 演示发行说明\n\n- 支持在控制台检查更新并查看发行说明。\n- 升级前**自动备份**平台数据与项目模板。\n- 服务重启后自动恢复进度。", url: "https://github.com/kongshan4219/stackpier/releases" }
        : { current_version: `v${webVersion}`, enabled: false, reason: "只读演示仅展示示例版本、备份和更新日志。", operation: null } };
      throw new Error("未知系统接口");
    case "health": return { data: { status: "ok" } };
    case "servers": {
      if (!id) return list(servers);
      const host = find(servers, id);
      if (section === "metrics") {
        if (!host.last_seen_at) return action === "latest" ? { data: null } : list([]);
        const minutes = host.status === "offline" ? 28 : 1;
        if (action === "latest") return { data: sample(host, minutes, 168) };
        const from = new Date(searchParams.get("from") ?? at(60)).getTime();
        const to = new Date(searchParams.get("to") ?? at(0)).getTime();
        const step = Math.max(1, parseInt(searchParams.get("step") ?? "60", 10) / 60);
        const count = Math.min(169, Math.ceil((to - from) / (step * 60_000)));
        const history = Array.from({ length: count }, (_, index) =>
          sample(host, minutes + (count - 1 - index) * step, 169 - count + index));
        return list(history.filter(point => Date.parse(point.collected_at) >= from));
      }
      if (section === "mapping-targets" && !action) return list(mappingTargets.filter((target) => target.server_id === id));
      if (section === "docker-volumes") {
        if (id !== "edge") return list([]);
        const binding = { server_id: id, endpoint: "unix:///var/run/docker.sock", engine_id: "demo-engine", state_at: at(4), last_checked_at: at(4), managed: true, external: false };
        const mount = { workload_id: "gateway", workload_slug: "gateway", workload_name: "边缘反向代理", project_name: "gateway", container_id: "gateway-1", name: "data", destination: "/data", read_only: false, first_seen_at: at(69), last_seen_at: at(4) };
        const volumes: Volume[] = [
          { ...binding, id: "gateway-data", name: "gateway_data", state: "in_use", mounts: [{ ...mount, current: true }] },
          { ...binding, id: "gateway-cache", name: "gateway_cache", state: "unused", mounts: [{ ...mount, name: "cache", destination: "/cache", current: false }] },
        ];
        return list(volumes);
      }
      return { data: host };
    }
    case "workloads": {
      if (id) {
        const workload = find(instances, id);
        if (section === "logs") return { data: { workload_id: id, lines: 2, content: "[示例] " + workload.name + " 已加载配置。\n[示例] 等待下一次任务。" } };
        return { data: workload };
      }
      const serverId = searchParams.get("server_id");
      const type = searchParams.get("type");
      return list(instances.filter((item) => (!serverId || item.server_id === serverId) && (!type || item.type === type)));
    }
    case "project-templates": {
      if (!id) return list(templates);
      const template = templates.find(t => t.template_name === id);
      if (!template) throw new ApiError(404, "NOT_FOUND", "未找到演示模板。");
      if (section === "versions" && !action) return list([{ version: exampleVersion, state: "complete" }]);
      const type = find(instances, id).type;
      const entries = type === "binary" ? [{ path: "bin", type: "directory" }, { path: "bin/worker", type: "file" }]
        : [{ path: type === "docker_compose" ? "compose.yaml" : "run.sh", type: "file" }];
      if (section === "files") return list(entries.filter(e => e.type === "file").map(e => e.path));
      if (section !== "versions") return { data: template };
      return { data: { entries } };
    }
    case "backup-batches":
    case "workload-backups":
    case "backup-plans": return list([]);
    case "backup-storage": return { data: {
      primary: { id: "demo", path: "/var/lib/stackpier/workload-backups", kind: "primary", status: "ready", free_bytes: 10737418240, min_free_bytes: 1073741824 },
      destinations: [], webhook_ids: [],
    } };
    case "artifacts": return id ? { data: find(artifacts, id) } : list(artifacts);
    case "tasks": {
      if (id) return { data: find(tasks, id) };
      const status = searchParams.get("status");
      const target = searchParams.get("workload_id");
      const serverId = searchParams.get("server_id");
      const selected = tasks.filter((item) => (!status || item.status === status) && (!target || item.workload_id === target) && (!serverId || item.server_id === serverId));
      const start = Number(searchParams.get("offset") ?? 0);
      const limit = Number(searchParams.get("limit") ?? 50);
      return list(selected.slice(start, start + limit), selected.length);
    }
    default: throw new ApiError(404, "NOT_FOUND", "未找到演示资源。");
  }
}

export const demoApi: Api = async <T>(path: string, options?: RequestInit): Promise<Envelope<T>> => {
  options?.signal?.throwIfAborted();
  if (options?.method && options.method !== "GET") {
    throw new ApiError(403, "DEMO_READ_ONLY", "连接后端后可执行此操作。");
  }
  return readFixture(path) as Envelope<T>;
};
