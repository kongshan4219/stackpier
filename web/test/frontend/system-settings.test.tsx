import { fireEvent, screen, waitFor } from "@testing-library/react";
import { render } from "./render-notifications";
import { expect, it, vi } from "vitest";
import { SystemSettingsPage } from "../../src/system-settings";
import { deferred, mockApi } from "./component-api";
import { ApiError } from "../../src/api";

it("跨组保存校验失败时返回出错分类，保留草稿并能统一放弃", async () => {
  const api = mockApi((_, options) => {
    if (options.method === "PUT") throw new ApiError(400, "VALIDATION_ERROR", "天数至少为 1", { field: "monitor_retention_days" });
    return makePayload();
  });
  render(<SystemSettingsPage api={api} refresh={0} />);
  const monitor = await screen.findByRole("button", { name: "监控探测" });
  fireEvent.click(monitor);
  fireEvent.change(screen.getByLabelText(/监控历史保留天数/), { target: { value: "0" } });
  fireEvent.click(screen.getByRole("button", { name: "通知" }));
  fireEvent.click(screen.getByRole("button", { name: "保存设置" }));
  await screen.findByRole("button", { name: "监控探测", pressed: true });
  await waitFor(() => expect(document.activeElement).toBe(screen.getByLabelText("监控历史保留天数")));
  expect(screen.getByRole<HTMLInputElement>("spinbutton", { name: /监控历史保留天数/ }).value).toBe("0");
  fireEvent.click(screen.getByRole("button", { name: "放弃更改" }));
  expect(screen.getByRole<HTMLInputElement>("spinbutton", { name: /监控历史保留天数/ }).value).toBe("7");
  expect(screen.queryByRole("button", { name: "保存设置" })).toBeNull();
});

function makePayload(overrides: Record<string, unknown> = {}) {
  return {
    config_path: "/opt/stackpier-server/config.json",
    mode: "managed",
    can_write: true,
    can_restart: true,
    revision: "rev-001",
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
    ...overrides,
  };
}

it("加载系统设置展示只读路径，不回显密钥，修改常规参数可直接保存", async () => {
  const puts: unknown[] = [];
  const api = mockApi((path, options) => {
    expect(path).toBe("/system/settings");
    if (options.method === "PUT") {
      const parsed = JSON.parse(String(options.body));
      puts.push(parsed);
      return makePayload({
        revision: "rev-002",
        restart_required: true,
        pending_fields: ["monitor_retention_days"],
        settings: parsed.settings,
      });
    }
    return makePayload();
  });

  render(<SystemSettingsPage api={api} refresh={0} />);
  await screen.findByText("运行配置与磁盘一致");
  expect(screen.getByText(/密钥不显示明文/)).toBeTruthy();
  expect(screen.queryByRole("spinbutton")).toBeNull();
  fireEvent.click(screen.getByRole("button", { name: "存储路径" }));
  expect(screen.getByText(/\/opt\/stackpier-server\/data\/stackpier\.db/)).toBeTruthy();
  fireEvent.click(screen.getByRole("button", { name: "监控探测" }));

  const retentionInput = screen.getByLabelText(/监控历史保留天数/) as HTMLInputElement;
  fireEvent.change(retentionInput, { target: { value: "14" } });

  fireEvent.click(await screen.findByRole("button", { name: "保存设置" }));
  await screen.findByText(/已保存但尚未重启生效：监控保留天数/);

  expect(puts).toHaveLength(1);
  expect((puts[0] as { revision: string; restart: boolean; settings: { monitor_retention_days: number } })).toMatchObject({
    revision: "rev-001",
    restart: false,
    settings: { monitor_retention_days: 14 },
  });
});

it("修改监听地址或选择保存并重启生效时要求二次确认，确认后提交重启请求", async () => {
  const puts: unknown[] = [];
  const api = mockApi((path, options) => {
    expect(path).toBe("/system/settings");
    if (options.method === "PUT") {
      const parsed = JSON.parse(String(options.body));
      puts.push(parsed);
      return makePayload({
        revision: "rev-002",
        settings: parsed.settings,
        last_operation: {
          action: "apply_config",
          status: "succeeded",
          updated_at: "2026-12-17T04:00:00Z",
          message: "新配置已生效，服务已通过健康与鉴权检查。",
        },
      });
    }
    return makePayload();
  });

  render(<SystemSettingsPage api={api} refresh={0} />);
  const listenInput = await screen.findByLabelText(/监听地址/) as HTMLInputElement;
  fireEvent.change(listenInput, { target: { value: "127.0.0.1:9090" } });

  expect(screen.getByText(/同步更新上游地址/)).toBeTruthy();
  fireEvent.click(screen.getByRole("button", { name: "监控探测" }));
  fireEvent.change(screen.getByLabelText(/监控历史保留天数/), { target: { value: "14" } });
  expect(screen.getByText("已修改 2 项")).toBeTruthy();
  fireEvent.click(await screen.findByRole("button", { name: "保存并重启" }));
  const dialog = await screen.findByRole("dialog");
  expect(dialog.textContent).toMatch(/监听地址已变更/);
  expect(dialog.textContent).toContain("127.0.0.1:8080 → 127.0.0.1:9090");
  expect(dialog.textContent).toContain("7 → 14");

  fireEvent.click(screen.getByRole("button", { name: "确认保存并重启" }));
  fireEvent.click(await screen.findByRole("button", { name: "查看应用记录" }));
  await screen.findByText("最近配置应用记录");
  expect(screen.getAllByText(/新配置已生效，服务已通过健康与鉴权检查/).length).toBeGreaterThan(0);
  expect(puts).toHaveLength(1);
  expect((puts[0] as { restart: boolean; settings: { listen_addr: string } })).toMatchObject({
    restart: true,
    settings: { listen_addr: "127.0.0.1:9090", monitor_retention_days: 14 },
  });
});

it("支持通过独立弹窗生成随机密钥并更换访问密钥", async () => {
  const posts: unknown[] = [];
  const api = mockApi((path, options) => {
    if (path === "/system/settings/master-key" && options.method === "POST") {
      posts.push(JSON.parse(String(options.body)));
      return makePayload({
        revision: "rev-003",
        restart_required: true,
        pending_fields: ["master_key"],
        master_key_changed_pending: true,
      });
    }
    return makePayload();
  });

  render(<SystemSettingsPage api={api} refresh={0} />);
  fireEvent.click(await screen.findByRole("button", { name: "更换访问密钥" }));
  const dialog = await screen.findByRole("dialog");
  expect(dialog.textContent).toMatch(/更换访问密钥/);

  fireEvent.click(screen.getByRole("button", { name: "生成 64 位随机密钥" }));
  const keyInput = screen.getByLabelText(/新访问密钥/) as HTMLInputElement;
  expect(keyInput.value).toMatch(/^[0-9a-f]{64}$/);

  const submitBtn = screen.getByRole("button", { name: "确认保存新密钥" }) as HTMLButtonElement;
  expect(submitBtn.disabled).toBe(true);

  fireEvent.click(screen.getByLabelText(/我已妥善记录新的访问密钥/));
  expect(submitBtn.disabled).toBe(false);

  const generated = keyInput.value;
  fireEvent.change(keyInput, { target: { value: "🔐".repeat(15) } });
  fireEvent.click(submitBtn);
  await screen.findByText(/新访问密钥至少需要 16 个字符/);
  expect(posts).toHaveLength(0);
  fireEvent.change(keyInput, { target: { value: generated } });
  fireEvent.click(submitBtn);
  await screen.findByText("新密钥待重启生效");
  expect(posts).toHaveLength(1);
  expect(posts[0]).toMatchObject({
    revision: "rev-001",
    new_master_key: keyInput.value,
    restart: false,
  });
});

it("支持动态增删 Webhook 并将逗号分隔的 CIDR 拆分为数组提交", async () => {
  const puts: unknown[] = [];
  const api = mockApi((path, options) => {
    expect(path).toBe("/system/settings");
    if (options.method === "PUT") {
      const parsed = JSON.parse(String(options.body));
      puts.push(parsed);
      return makePayload({ mode: "standalone", can_restart: false, revision: "rev-002", settings: parsed.settings });
    }
    return makePayload({ mode: "standalone", can_restart: false });
  });

  render(<SystemSettingsPage api={api} refresh={0} />);
  fireEvent.click(await screen.findByRole("button", { name: "通知" }));
  fireEvent.click(await screen.findByRole("button", { name: "添加 Webhook" }));

  fireEvent.change(screen.getByLabelText("Webhook ID"), { target: { value: "ops-alert" } });
  fireEvent.change(screen.getByLabelText("HTTPS 地址"), { target: { value: "https://hooks.example.com/notify" } });
  fireEvent.change(screen.getByLabelText(/允许解析的目标网段/), { target: { value: "198.51.100.0/24, 203.0.113.0/24" } });

  fireEvent.click(await screen.findByRole("button", { name: "保存设置" }));
  await screen.findByText(/请在主机手动重启/);

  expect(puts).toHaveLength(1);
  expect((puts[0] as { settings: { backup_webhooks: unknown[] } }).settings.backup_webhooks).toEqual([{
    id: "ops-alert",
    url: "https://hooks.example.com/notify",
    allowed_cidrs: ["198.51.100.0/24", "203.0.113.0/24"],
  }]);
});

it("所有大小字段拆分数值与单位下拉框展示，并在修改数值或切换单位后换算为字节提交", async () => {
  const puts: unknown[] = [];
  const api = mockApi((path, options) => {
    expect(path).toBe("/system/settings");
    if (options.method === "PUT") {
      const parsed = JSON.parse(String(options.body));
      puts.push(parsed);
      return makePayload({ mode: "standalone", can_restart: false, revision: "rev-002", settings: parsed.settings });
    }
    return makePayload({ mode: "standalone", can_restart: false });
  });

  render(<SystemSettingsPage api={api} refresh={0} />);
  fireEvent.click(await screen.findByRole("button", { name: "部署任务" }));
  const artifactNum = await screen.findByLabelText(/单次模板上传大小上限/, { selector: "input" }) as HTMLInputElement;
  const artifactUnit = screen.getByLabelText("单次模板上传大小上限单位") as HTMLSelectElement;
  expect(artifactNum.value).toBe("1");
  expect(artifactUnit.value).toBe("GiB");

  const outputNum = screen.getByLabelText(/任务输出尾部保留上限/, { selector: "input" }) as HTMLInputElement;
  const outputUnit = screen.getByLabelText("任务输出尾部保留上限单位") as HTMLSelectElement;
  expect(outputNum.value).toBe("512");
  expect(outputUnit.value).toBe("KiB");

  // 改为 512 MiB 与 2 MiB
  fireEvent.change(artifactNum, { target: { value: "512" } });
  fireEvent.change(artifactUnit, { target: { value: "MiB" } });
  fireEvent.change(outputNum, { target: { value: "2" } });
  fireEvent.change(outputUnit, { target: { value: "MiB" } });

  // 新增目的地并改为 20 GiB
  fireEvent.click(screen.getByRole("button", { name: "业务备份" }));
  const maxItemNum = screen.getByLabelText(/单项归档大小上限/, { selector: "input" }) as HTMLInputElement;
  const maxItemUnit = screen.getByLabelText("单项归档大小上限单位") as HTMLSelectElement;
  expect(maxItemNum.value).toBe("4");
  expect(maxItemUnit.value).toBe("GiB");
  fireEvent.click(screen.getByRole("button", { name: "添加目的地" }));
  fireEvent.change(screen.getByLabelText("目的地 ID"), { target: { value: "nas-1" } });
  fireEvent.change(screen.getByLabelText(/目标路径/), { target: { value: "/mnt/nas/backup" } });
  const destNum = screen.getByLabelText(/^最低保留空间/, { selector: "input" }) as HTMLInputElement;
  const destUnit = screen.getByLabelText("目的地 #1 最低保留空间单位") as HTMLSelectElement;
  expect(destNum.value).toBe("1");
  expect(destUnit.value).toBe("GiB");
  fireEvent.change(destNum, { target: { value: "20" } });

  fireEvent.click(await screen.findByRole("button", { name: "保存设置" }));
  await screen.findByText(/请在主机手动重启/);

  expect(puts).toHaveLength(1);
  expect((puts[0] as { settings: Record<string, unknown> }).settings).toMatchObject({
    max_artifact_size_bytes: 512 * 1024 ** 2,
    task_output_max_bytes: 2 * 1024 ** 2,
    backup_destinations: [{
      id: "nas-1",
      kind: "directory",
      path: "/mnt/nas/backup",
      min_free_bytes: 20 * 1024 ** 3,
    }],
  });
});

it("刷新外部修订保留本地草稿，要求显式核对再提交", async () => {
  let current = makePayload();
  const writes: unknown[] = [];
  const api = mockApi((_, opts) => {
    if (opts.method === "PUT") { writes.push(JSON.parse(String(opts.body))); }
    return current;
  });
  const view = render(<SystemSettingsPage api={api} refresh={0} />);
  fireEvent.click(await screen.findByRole("button", { name: "监控探测" }));
  fireEvent.change(screen.getByLabelText("监控历史保留天数"), { target: { value: "14" } });
  current = makePayload({ revision: "rev-002", settings: { ...current.settings, monitor_default_interval_sec: 60 } });
  view.rerender(<SystemSettingsPage api={api} refresh={1} />);
  await screen.findByText(/外部修订已变化/);
  expect((screen.getByLabelText("监控历史保留天数") as HTMLInputElement).value).toBe("14");
  expect((screen.getByRole("button", { name: "保存设置" }) as HTMLButtonElement).disabled).toBe(true);
  expect(writes).toHaveLength(0);
  fireEvent.click(screen.getByRole("button", { name: "按最新修订核对草稿" }));
  expect((screen.getByLabelText("监控历史保留天数") as HTMLInputElement).value).toBe("14");
  fireEvent.click(screen.getByRole("button", { name: "保存设置" }));
  await waitFor(() => expect(writes).toEqual([expect.objectContaining({ revision: "rev-002", settings: expect.objectContaining({ monitor_retention_days: 14, monitor_default_interval_sec: 60 }) })]));
});

it("保存期间冻结设置输入且失败后保留草稿", async () => {
  const pending = deferred<ReturnType<typeof makePayload>>();
  const api = mockApi((_, opts) => opts.method === "PUT" ? pending.promise.then(() => { throw Error("offline"); }) : makePayload());
  render(<SystemSettingsPage api={api} refresh={0} />);
  fireEvent.click(await screen.findByRole("button", { name: "监控探测" }));
  const input = screen.getByLabelText("监控历史保留天数") as HTMLInputElement;
  fireEvent.change(input, { target: { value: "14" } });
  fireEvent.click(screen.getByRole("button", { name: "保存设置" }));
  expect(input.disabled).toBe(true);
  pending.resolve(makePayload());
  await waitFor(() => expect(input.disabled).toBe(false));
  expect(input.value).toBe("14");
});
it("同一配置项的外部冲突不经明确确认不得采用新修订", async () => {
  const confirm = vi.spyOn(window, "confirm").mockReturnValue(false);
  try {
    let current = makePayload();
    const api = mockApi(() => current);
    const view = render(<SystemSettingsPage api={api} refresh={0} />);
    fireEvent.click(await screen.findByRole("button", { name: "监控探测" }));
    fireEvent.change(screen.getByLabelText("监控历史保留天数"), { target: { value: "14" } });
    current = makePayload({ revision: "rev-002", settings: { ...current.settings, monitor_retention_days: 30 } });
    view.rerender(<SystemSettingsPage api={api} refresh={1} />);
    await screen.findByText(/外部修订已变化/);
    fireEvent.click(screen.getByRole("button", { name: "按最新修订核对草稿" }));
    expect(confirm).toHaveBeenCalledWith(expect.stringContaining("监控保留天数"));
    expect((screen.getByRole("button", { name: "保存设置" }) as HTMLButtonElement).disabled).toBe(true);
    expect((screen.getByLabelText("监控历史保留天数") as HTMLInputElement).value).toBe("14");
    fireEvent.click(screen.getByRole("button", { name: "放弃更改" }));
    expect((screen.getByLabelText("监控历史保留天数") as HTMLInputElement).value).toBe("30");
    expect(screen.queryByRole("button", { name: "保存设置" })).toBeNull();
  } finally { confirm.mockRestore(); }
});