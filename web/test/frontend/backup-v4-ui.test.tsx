import { fireEvent, screen, waitFor } from "@testing-library/react";
import { expect, it } from "vitest";
import { render } from "./render-notifications";
import { mockApi } from "./component-api";
import { SystemSettingsPage } from "../../src/system-settings";
import { StorageSettings } from "../../src/backups";
import { BatchDetail } from "../../src/backup-batches";
import { WorkloadBackupConfigPanel } from "../../src/backup-workload";

function settingsPayload(overrides: Record<string, unknown> = {}) {
  return {
    config_path: "/opt/stackpier-server/config.json",
    mode: "managed",
    can_write: true,
    can_restart: true,
    revision: "rev-1",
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
      workload_backup_dir: "/data/primary",
      backup_independent_dir: "/data/independent",
      backup_independent_mount_point: "/data",
      backup_independent_expected_device: "",
      backup_independent_min_free_bytes: 0,
      backup_destinations: [],
      backup_webhooks: [],
      backup_limits: {
        fetch_concurrency: 2,
        destination_concurrency: 1,
        min_free_bytes: 1073741824,
        max_item_bytes: 4294967296,
        max_entries: 100000,
        export_timeout_sec: 3600,
        archive_timeout_sec: 3600,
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
        archive_timeout_sec: 3600,
        no_progress_timeout_sec: 120,
      },
    },
    last_operation: null,
    ...overrides,
  };
}

it("系统设置支持实时检测备份路径与物理盘关系并提示同盘警告", async () => {
  const calls: { path: string; body?: unknown }[] = [];
  const api = mockApi((path, options) => {
    const body = options.body ? JSON.parse(String(options.body)) : undefined;
    calls.push({ path, body });
    if (path === "/system/settings") return settingsPayload();
    if (path === "/backup-storage/inspect-paths") {
      return {
        storage_mode: "dual",
        primary: {
          path: body.workload_backup_dir,
          exists: true,
          mount_point: "/mnt/hdd",
          device: "/dev/sda1",
          filesystem: "ext4",
          free_bytes: 10 * 1024 ** 3,
          total_bytes: 100 * 1024 ** 3,
          physical_disk: "/dev/sda",
        },
        independent: {
          path: body.backup_independent_dir,
          exists: true,
          mount_point: "/mnt/hdd",
          device: "/dev/sda1",
          filesystem: "ext4",
          free_bytes: 10 * 1024 ** 3,
          total_bytes: 100 * 1024 ** 3,
          physical_disk: "/dev/sda",
        },
        same_physical_disk: "yes",
        warnings: ["same_physical_disk"],
      };
    }
    throw new Error("unexpected " + path);
  });

  render(<SystemSettingsPage api={api} refresh={0} />);
  await screen.findByText("运行配置与磁盘一致");
  fireEvent.click(screen.getByRole("button", { name: "存储路径" }));
  fireEvent.change(screen.getByLabelText(/独立备份目录/), { target: { value: "/mnt/hdd/indep" } });
  fireEvent.click(screen.getByRole("button", { name: "检测路径与物理盘" }));

  await screen.findByText(/位于同一物理盘/);
  const inspectCall = calls.find(c => c.path === "/backup-storage/inspect-paths");
  expect(inspectCall?.body).toEqual({
    workload_backup_dir: "/data/primary",
    backup_independent_dir: "/mnt/hdd/indep",
  });
});

it("存储设置支持迁移预览/执行/回滚与旧备份配置转换", async () => {
  const calls: { path: string; body?: unknown }[] = [];
  const api = mockApi((path, options) => {
    const body = options.body ? JSON.parse(String(options.body)) : undefined;
    calls.push({ path, body });
    if (path === "/backup-storage") {
      return {
        storage_mode: "single",
        primary: { id: "pri-1", path: "/data/pri", kind: "primary", min_free_bytes: 1024, status: "ready", free_bytes: 4096 },
        independent: null,
        destinations: [{ id: "old-1", destination_id: "old-1", path: "/mnt/old", kind: "directory", min_free_bytes: 1024, status: "ready" }],
        limits: { max_item_bytes: 1024, max_entries: 100, fetch_concurrency: 1 },
      };
    }
    if (path === "/backup-storage/migrate-preview") {
      return { scope: { target_role: body.target_role, new_path: body.new_path }, expires_at: "2027-01-01T00:00:00Z", blockers: [], warnings: [], confirm_token: "tok-mig" };
    }
    if (path === "/backup-storage/migrate") {
      return { operation_id: "op-mig-1" };
    }
    if (path === "/backup-operations/op-mig-1") {
      return { operation_id: "op-mig-1", kind: "migrate_storage", status: "succeeded", stage: "completed", bytes_done: 10, bytes_total: 10 };
    }
    if (path === "/backup-storage/migrate-rollback") {
      return { rolled_back: true };
    }
    if (path === "/backup-storage/legacy-convert-preview") {
      return {
        scope: { mode: "auto_single" },
        expires_at: "2027-01-01T00:00:00Z",
        blockers: [],
        warnings: [],
        confirm_token: "tok-conv",
        plan: {
          mode: "auto_single",
          destinations: [{ id: "old-1", kind: "directory", path: "/mnt/old" }],
          multi_rule_plans: [],
          suggested_destination_id: "old-1",
          warnings: [],
        },
      };
    }
    if (path === "/backup-storage/legacy-convert") {
      return { storage_mode: "dual", backup_independent_dir: "/mnt/old", readonly_legacy_ids: [], simplified_plans: 0 };
    }
    throw new Error("unexpected " + path);
  });

  render(<StorageSettings api={api} refresh={0} />);
  await screen.findByText(/单盘模式（直接写入主备份目录）/);

  // Legacy conversion flow
  fireEvent.click(screen.getByRole("button", { name: "转换旧备份配置" }));
  await screen.findByRole("button", { name: "确认转换" });
  fireEvent.click(screen.getByRole("button", { name: "确认转换" }));
  await waitFor(() => expect(calls.some(c => c.path === "/backup-storage/legacy-convert")).toBe(true));
  expect(calls.find(c => c.path === "/backup-storage/legacy-convert")?.body).toEqual({
    confirm_token: "tok-conv",
    selected_destination_id: "old-1",
    simplify_plans: false,
  });

  // Storage migration + rollback flow
  fireEvent.click(screen.getByRole("button", { name: "迁移存储目录" }));
  fireEvent.change(screen.getByLabelText(/新目录/), { target: { value: "/mnt/new-pri" } });
  fireEvent.click(screen.getByRole("button", { name: "预览迁移" }));
  await screen.findByRole("button", { name: "确认迁移" });
  fireEvent.click(screen.getByRole("button", { name: "确认迁移" }));

  const rollbackBtn = await screen.findByRole("button", { name: "回滚切换" });
  fireEvent.click(rollbackBtn);
  await waitFor(() => expect(calls.some(c => c.path === "/backup-storage/migrate-rollback")).toBe(true));
  expect(calls.find(c => c.path === "/backup-storage/migrate-rollback")?.body).toEqual({ operation_id: "op-mig-1" });
});

it("批次详情展示主盘复制失败重试按钮并提交 copy scope", async () => {
  const calls: { path: string; body?: unknown }[] = [];
  const api = mockApi((path, options) => {
    const body = options.body ? JSON.parse(String(options.body)) : undefined;
    calls.push({ path, body });
    if (path === "/backup-batches/b-1") {
      return {
        id: "b-1",
        plan_revision: 1,
        trigger: "manual",
        status: "partial",
        created_at: "2027-01-01T00:00:00Z",
        cancel_requested: false,
        recovery_point: "20270101_000000",
        storage_mode: "dual",
        items: [],
        archives: [{
          rule_id: "v4:m1",
          object_id: "obj-ind-1",
          status: "succeeded",
          copies: [{ destination_id: "primary", status: "failed", reason: "copy_failed" }],
        }],
        notifications: [],
      };
    }
    if (path === "/backup-batches/b-1/retry-preview") {
      return { scope: body, expires_at: "2027-01-01T00:00:00Z", blockers: [], warnings: [], confirm_token: "tok-retry" };
    }
    if (path === "/backup-batches/b-1/retry") {
      return { operation_id: "op-retry-1" };
    }
    if (path === "/backup-operations/op-retry-1") {
      return { operation_id: "op-retry-1", kind: "retry_copy", status: "succeeded", stage: "completed", bytes_done: 0 };
    }
    throw new Error("unexpected " + path);
  });

  render(<BatchDetail api={api} refresh={0} selectedId="b-1" />);
  const btn = await screen.findByRole("button", { name: "重试复制到主盘" });
  fireEvent.click(btn);
  await screen.findByRole("button", { name: "确认重试" });
  fireEvent.click(screen.getByRole("button", { name: "确认重试" }));
  await waitFor(() => expect(calls.some(c => c.path === "/backup-batches/b-1/retry")).toBe(true));
  expect(calls.find(c => c.path === "/backup-batches/b-1/retry")?.body).toEqual({
    scope: "copy",
    object_id: "obj-ind-1",
    destination_id: "primary",
    confirm_token: "tok-retry",
  });
});

it("工作负载备份设置面板可切换压缩开关、持久缓存与覆写阈值", async () => {
  const puts: unknown[] = [];
  const api = mockApi((path, options) => {
    if (path === "/workloads/w-1/backup-config" && options.method === "PUT") {
      const body = JSON.parse(String(options.body));
      puts.push(body);
      return { ...body, workload_id: "w-1", revision: 2 };
    }
    if (path === "/workloads/w-1/backup-config") {
      return {
        workload_id: "w-1",
        revision: 1,
        compression: "gzip",
        cache_enabled: false,
        max_bytes: 0,
        export_timeout_sec: 0,
        archive_timeout_sec: 0,
      };
    }
    throw new Error("unexpected " + path);
  });

  render(<WorkloadBackupConfigPanel api={api} id="w-1" />);
  fireEvent.click(await screen.findByText(/高级配置 · 归档压缩/));
  fireEvent.change(screen.getByRole("combobox", { name: "容量上限" }), { target: { value: "custom" } });
  const compSelect = screen.getByLabelText("归档压缩");
  fireEvent.change(compSelect, { target: { value: "none" } });
  fireEvent.click(screen.getByLabelText(/启用持久增量缓存/));
  fireEvent.change(screen.getByLabelText(/大小上限覆写/), { target: { value: "10737418240" } });
  fireEvent.click(screen.getByRole("button", { name: "保存备份设置" }));

  await waitFor(() => expect(puts.length).toBe(1));
  expect(puts[0]).toEqual({
    revision: 1,
    compression: "none",
    cache_enabled: true,
    max_bytes: 10737418240,
    export_timeout_sec: 0,
    archive_timeout_sec: 0,
  });
});

it("恢复默认超时保留自定义容量、压缩和缓存", async () => {
  const cfg = { revision: 2, compression: "none", cache_enabled: true, max_bytes: 1024, export_timeout_sec: 60, archive_timeout_sec: 120 };
  let saved: unknown;
  const api = mockApi((_path, options) => {
    if (options.method === "PUT") saved = JSON.parse(String(options.body));
    return cfg;
  });
  render(<WorkloadBackupConfigPanel api={api} id="w-1" />);
  await screen.findByLabelText(/导出超时覆写/);
  fireEvent.change(screen.getByRole("combobox", { name: "执行超时" }), { target: { value: "inherit" } });
  expect(screen.queryByLabelText(/归档.复制超时覆写/)).toBeNull();
  fireEvent.click(screen.getByRole("button", { name: "保存备份设置" }));
  await waitFor(() => expect(saved).toEqual({ ...cfg, export_timeout_sec: 0, archive_timeout_sec: 0 }));
});
