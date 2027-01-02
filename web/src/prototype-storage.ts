import type { Storage } from "./backups";
import type { SettingsPayload } from "./system-settings";
import { demoApi } from "./demo";
import { conflict, type Operations } from "./prototype-operations";

const gib = 1024 ** 3;
const disk = (path: string, device: string) => ({ path, device, exists: true, filesystem: "ext4", filesystem_type: "ext4",
  mount_point: device === "vda" ? "/" : "/mnt", physical_disk: device, free_bytes: 84 * gib, total_bytes: 128 * gib });

function inspect(primary: string, independent = ""): NonNullable<Storage["path_inspection"]> {
  const second = independent ? disk(independent, independent.startsWith("/mnt/") ? "vdb" : "vda") : undefined;
  return { storage_mode: second ? "dual" : "single", primary: disk(primary, "vda"), independent: second,
    same_physical_disk: !second ? "n/a" : second.device === "vda" ? "yes" : "no", warnings: [] };
}

function invalid(path: string, other?: string) {
  return !path.startsWith("/") || path === "/" || path.split("/").includes("..") ||
    !!other && (path === other || path.startsWith(other + "/") || other.startsWith(path + "/"));
}

export function createStorage(ops: Operations, scene: string) {
  const storage: Storage = { storage_mode: "single", destinations: [], webhook_ids: [],
    primary: { id: "primary", kind: "primary", path: "/var/lib/stackpier/workload-backups", status: "ready",
      free_bytes: 84 * gib, min_free_bytes: gib },
    limits: { max_item_bytes: 4 * gib, max_entries: 100000, fetch_concurrency: 2 } };
  const initial = demoApi<SettingsPayload>("/system/settings").then(r => structuredClone(r.data));
  if (scene === "legacy") storage.destinations = ["history", "mirror"].map(id => ({
    id, destination_id: id, path: "/mnt/" + id, status: "ready", kind: "directory", min_free_bytes: gib,
  }));
  let migration: { id: string; store: Storage["primary"]; previous: string } | undefined;
  let revision = 0;

  function maintain(action: string, body: { target_role: string; new_path: string; operation_id: string;
    confirm_token?: string; workload_backup_dir: string; backup_independent_dir: string; selected_destination_id?: string }) {
    if (action === "inspect-paths") return inspect(body.workload_backup_dir, body.backup_independent_dir);
    const legacy = storage.destinations.filter(d => !d.readonly);
    if (action === "legacy-convert-preview") return {
      ...ops.preview("legacy-" + revision, {}, { count: legacy.length }, legacy.length ? undefined : "旧库已转为只读。"),
      plan: { mode: "manual_select", destinations: legacy, multi_rule_plans: [], warnings: [] },
    };
    if (action === "legacy-convert") {
      ops.confirm("legacy-" + revision, { confirm_token: body.confirm_token });
      const selected = legacy.find(d => d.id === body.selected_destination_id);
      if (selected) {
        storage.independent = { ...selected, id: "independent", kind: "independent", free_bytes: 84 * gib };
        storage.storage_mode = "dual";
      }
      storage.destinations = storage.destinations.filter(d => d !== selected).map(d => ({ ...d, readonly: true }));
      storage.legacy_readonly = true;
      migration = undefined;
      revision++;
      return { storage_mode: storage.storage_mode, readonly_legacy_ids: storage.destinations.map(d => d.id), simplified_plans: 0 };
    }
    if (action === "migrate-rollback") {
      if (!migration || migration.id !== body.operation_id) conflict("没有可回滚的迁移。");
      migration.store.path = migration.previous;
      migration = undefined;
      revision++;
      return {};
    }
    const store = body.target_role === "independent" ? storage.independent : storage.primary;
    const other = store === storage.primary ? storage.independent : storage.primary;
    if (!store) conflict("请先配置独立盘。");
    if (action === "reconcile-preview") return ops.preview("reconcile", {}, { path: store.path });
    if (action === "reconcile") {
      ops.confirm("reconcile", body);
      return ops.start("reconcile", 2000);
    }
    const key = "migrate-" + revision;
    if (action === "migrate-preview") return ops.preview(key, body, { path: store.path, new_path: body.new_path,
      target_role: body.target_role }, invalid(body.new_path, store.path) || invalid(body.new_path, other?.path)
      ? "请输入与现有目录互不重叠的绝对路径。" : undefined);
    if (action !== "migrate") conflict("当前没有需要转换的旧版存储。");
    ops.confirm(key, body);
    const result = ops.start("migrate_storage");
    migration = { id: result.operation_id, previous: store.path, store };
    store.path = body.new_path;
    revision++;
    return result;
  }

  function snapshot(): Storage {
    return { ...storage, path_inspection: inspect(storage.primary.path, storage.independent?.path) };
  }

  async function settings(update?: Pick<SettingsPayload, "settings" | "revision">) {
    const payload = await initial;
    if (update) {
      if (update.revision !== "settings-" + revision) conflict("配置已变化，请刷新后重试。");
      const s = update.settings;
      if (invalid(s.workload_backup_dir) || s.backup_independent_dir && invalid(s.backup_independent_dir, s.workload_backup_dir))
        conflict("备份路径须为互不重叠的绝对路径。");
      payload.settings = s;
      storage.primary.path = s.workload_backup_dir;
      storage.primary.min_free_bytes = s.backup_limits.min_free_bytes;
      storage.independent = s.backup_independent_dir ? { ...storage.primary, id: "independent", kind: "independent",
        path: s.backup_independent_dir, min_free_bytes: s.backup_independent_min_free_bytes } : undefined;
      storage.storage_mode = storage.independent ? "dual" : "single";
      storage.limits = s.backup_limits;
      storage.webhook_ids = s.backup_webhooks.map(h => h.id);
      storage.destinations = [...storage.destinations.filter(d => d.readonly),
        ...s.backup_destinations.map(d => ({ ...d, destination_id: d.id, status: "ready" }))];
      migration = undefined;
      revision++;
    }
    return { ...payload, can_write: true, readonly_reason: "", revision: "settings-" + revision,
      backup_storage_inspection: snapshot().path_inspection, settings: { ...payload.settings,
        workload_backup_dir: storage.primary.path, backup_independent_dir: storage.independent?.path ?? "",
        backup_destinations: storage.destinations.filter(d => !d.readonly) } };
  }
  return { storage, snapshot, maintain, settings };
}
