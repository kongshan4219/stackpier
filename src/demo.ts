import { ApiError } from "./api";
import type { Api, Envelope } from "./api";
import type { Artifact, Metric, Server, Task, Volume, Workload } from "./types";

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

const artifacts: Artifact[] = [
  { id: "worker-23", name: "build-worker", version: "2.3.0", filename: "worker-linux-amd64", size_bytes: 22_185_574, sha256: "1bba86d899b65078677a33e66ae8d02dbc159f5bf8a8fd100105c7886a0809e53", created_at: at(34) },
  { id: "worker-22", name: "build-worker", version: "2.2.1", filename: "worker-linux-amd64", size_bytes: 21_153_862, sha256: "fabbc740d798b75be2a131ff09088536dbefd721d68900ca4fed90abce978871a", created_at: at(5193) },
  { id: "collector-14", name: "collector", version: "1.4.2", filename: "collector-linux-amd64", size_bytes: 9_347_840, sha256: "4dd2816c073e967d25844318a87cf7217936d104268e8b40f1c4daf25a1f30d18", created_at: at(8400) },
];

function task(id: string, workload: Workload, action: string, status: string, age: number): Task {
  const failed = status === "failed";
  return {
    id, workload_id: workload.id, server_id: workload.server_id, action, status,
    payload_json: { workload_name: workload.name, workload_slug: workload.slug },
    output: failed ? "[stackpier] 目标主机连接超时。" : "[stackpier] 已读取目标服务器配置。\n[stackpier] " + (status === "running" ? "正在执行请求。" : "任务已执行完成。"),
    error_code: failed ? "SSH_TIMEOUT" : "", error_message: failed ? "连接目标服务器超时" : "",
    created_at: at(age), started_at: at(age), finished_at: status === "running" ? null : at(age - 1),
  };
}

const tasks = [
  task("task-419", workloads[3], "deploy", "running", 3),
  task("task-418", workloads[1], "restart", "succeeded", 14),
  task("task-417", workloads[4], "trigger", "failed", 31),
  task("task-416", workloads[0], "deploy", "succeeded", 69),
  task("task-415", workloads[5], "start", "succeeded", 117),
  task("task-414", workloads[2], "trigger", "succeeded", 143),
];

function sample(host: Server, minutes: number, index: number): Metric {
  const usedDisk = (host.id === "edge" ? 39 : 63) * gib;
  return {
    id: index, server_id: host.id, collected_at: at(minutes), cpu_percent: Math.round(21 + (Math.sin(index * 1.8) + 1) * 12 + (index % 5) * 2),
    load_1: 0.68, load_5: 0.57, load_15: 0.61,
    mem_used_bytes: Math.round(host.memory_total_bytes * (0.43 + Math.sin(index / 3) * 0.04)), mem_total_bytes: host.memory_total_bytes,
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

function readFixture(path: string): Envelope<unknown> {
  const { pathname, searchParams } = new URL(path, "http://demo.local");
  const [, group, encodedId, section, action] = pathname.split("/");
  const id = encodedId && decodeURIComponent(encodedId);
  switch (group) {
    case "health": return { data: { status: "ok" } };
    case "servers": {
      if (!id) return list(servers);
      const host = find(servers, id);
      if (section === "metrics") {
        if (!host.last_seen_at) return action === "latest" ? { data: null } : list([]);
        const minutes = host.status === "offline" ? 28 : 1;
        if (action === "latest") return { data: sample(host, minutes, 23) };
        const from = new Date(searchParams.get("from") ?? at(60)).getTime();
        const to = new Date(searchParams.get("to") ?? at(0)).getTime();
        const history = Array.from({ length: 24 }, (_, index) => sample(host, minutes + (23 - index) * 2, index));
        return list(history.filter((point) => {
          const collected = Date.parse(point.collected_at);
          return collected >= from && collected <= to;
        }));
      }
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
        const workload = find(workloads, id);
        if (section === "logs") return { data: { workload_id: id, lines: 2, content: "[示例] " + workload.name + " 已加载配置。\n[示例] 等待下一次任务。" } };
        return { data: workload };
      }
      const serverId = searchParams.get("server_id");
      const type = searchParams.get("type");
      return list(workloads.filter((item) => (!serverId || item.server_id === serverId) && (!type || item.type === type)));
    }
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
