import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { expect, it, vi } from "vitest";
import { ApiError, makeApi } from "../../src/api";
import { BackupsPage } from "../../src/backups";
import { WorkloadsPage } from "../../src/instance-workloads";
import { ProjectsPage } from "../../src/projects";
import { mutate, PreviewSummary } from "../../src/backup-common";
import { mockApi } from "./component-api";

const click = async (name: string) => fireEvent.click(await screen.findByRole("button", { name }));
const preview = { confirm_token: "ticket", scope: { store_id: "store" }, warnings: [], blockers: [] };
const method = { id: "full", name: "全库", format_id: "sql", format_version: 1, run_as: "mysql", env_names: ["DB_PASS"] };

it.each([["default", undefined], ["original", []]])("新建计划使用稳定成员 ID，明确区分归档默认值及仅保留原件 %s", async (archive, expected) => {
  const writes: object[] = [];
  const api = mockApi((path, options) => {
    if (path === "/workloads") return [{ id: "db", name: "主库", server_id: "server", remote_touched: true, deployed_version: 7 }];
    if (path.endsWith("/backup-options")) return { methods: [method], deployed_version: 7 };
    if (path === "/backup-storage") return { destinations: [], webhook_ids: [] };
    if (options.method) { writes.push(JSON.parse(String(options.body))); return { id: "saved" }; }
    return [];
  });
  render(<BackupsPage api={api} refresh={0} selectedId="plans" />);
  await click("新建计划");
  fireEvent.change(await screen.findByLabelText("计划名称"), { target: { value: "夜间" } });
  await screen.findByRole("option", { name: /主库/ });
  fireEvent.change(screen.getByLabelText("工作负载"), { target: { value: "db" } });
  await screen.findByRole("option", { name: /全库/ });
  fireEvent.change(screen.getByLabelText("备份方法"), { target: { value: "full" } });
  fireEvent.change(screen.getByLabelText("归档方式"), { target: { value: archive } });
  await click("保存计划");
  await waitFor(() => expect(writes).toHaveLength(1));
  expect(writes[0]).toMatchObject({ name: "夜间", schedule: { timezone: "Asia/Shanghai", catch_up: true },
    groups: [{ members: [{ member_id: expect.any(String), workload_id: "db", method_id: "full", requires_success: [] }] }] });
  if (expected) expect(writes[0]).toHaveProperty("rules", expected);
  else expect(writes[0]).not.toHaveProperty("rules");
  expect(writes[0]).not.toHaveProperty("enabled");
});

it("计划按偏移和 UTC 区分夏令时切换前后，保留错过、重叠与补跑记录", async () => {
  const api = mockApi(() => ({
    id: "plan", name: "夜间", enabled: true, schedule: { timezone: "America/New_York", cron: "30 1 * * *" },
    groups: [], retry: {}, retention: { mode: "count", count: 2 },
    next_runs: ["2026-11-01T01:30:00-04:00", "2026-11-02T01:30:00-05:00", "2026-11-03T01:30:00-05:00"],
    last_triggers: [
      { from_at: "2026-10-01T05:30:00Z", scheduled_at: "2026-10-02T05:30:00Z", status: "missed" },
      { from_at: "2026-10-03T05:30:00Z", scheduled_at: "2026-10-03T05:30:00Z", status: "skipped_overlap" },
      { from_at: "2026-10-04T05:30:00Z", scheduled_at: "2026-10-04T05:30:00Z", status: "accepted", batch_id: "batch", trigger: "catch_up" },
    ],
  }));
  render(<BackupsPage api={api} refresh={0} selectedId="plans:plan" />);
  await screen.findByText("2026-11-01 01:30:00 -04:00");
  screen.getByText("2026-11-02 01:30:00 -05:00");
  screen.getByText("2026-11-01 05:30:00 UTC");
  screen.getByText("2026-11-02 06:30:00 UTC");
  screen.getByText("已错过");
  screen.getByText("重叠跳过");
  expect(screen.getByRole("link", { name: "补跑" }).getAttribute("href")).toBe("#/backups/batches:batch");
});

it("批次显示错过的完整时间区间", async () => {
  const api = mockApi(() => ({ id: "batch", status: "succeeded", trigger: "catch_up", items: [],
    missed_from: "2026-10-01T05:30:00Z", scheduled_at: "2026-10-03T05:30:00Z" }));
  render(<BackupsPage api={api} refresh={0} selectedId="batches:batch" />);
  await screen.findByText(/错过区间.*2026-10-01.*至.*2026-10-03/);
});

it("批次仅重试选中的失败项，不重跑已有备份", async () => {
  const writes: unknown[] = [];
  const api = mockApi((path, options) => {
    if (path.endsWith("/retry-preview")) return preview;
    if (path.endsWith("/retry")) { writes.push(JSON.parse(String(options.body))); return { batch_id: "next" }; }
    return { id: "batch", status: "partial", items: [
      { item_id: "one", status: "succeeded", backup_id: "demo", source: { workload_name: "成功项" }, attempts: [] },
      { item_id: "two", status: "failed", source: { workload_name: "失败项" }, attempts: [{ task_id: "task", attempt_id: "last", stage: "sealed", bytes_total: null }] },
    ] };
  });
  render(<BackupsPage api={api} refresh={0} selectedId="batches:batch" />);
  await screen.findByText("远端已封存");
  expect(screen.getAllByRole("checkbox")).toHaveLength(1);
  fireEvent.click(screen.getByRole("checkbox", { name: /失败项/ }));
  await click("重试所选成员");
  await click("确认重试");
  await waitFor(() => expect(location.hash).toBe("#/backups/batches:next"));
  expect(writes).toEqual([{ scope: "items", item_ids: ["two"], confirm_token: "ticket" }]);
});

it("结果未知仅核实或凭证据按本次修订登记失败", async () => {
  const writes: unknown[] = [];
  const api = mockApi((path, options) => {
    if (path.endsWith("/resolve-preview")) return { ...preview, scope: { revision: 4, stopped_no_output: true } };
    if (path.endsWith("/resolve")) { writes.push(JSON.parse(String(options.body))); return {}; }
    return { id: "batch", status: "running", items: [
      { item_id: "item", status: "needs_review", reason: "result_unknown", source: { workload_name: "待查" }, attempts: [{ attempt_id: "pending-id", stage: "dispatched" }] },
    ] };
  });
  render(<BackupsPage api={api} refresh={0} selectedId="batches:batch" />);
  await click("登记失败");
  expect(screen.queryByText("确认重试")).toBeNull();
  fireEvent.change(await screen.findByLabelText(/输入 pending-id/), { target: { value: "pending-id" } });
  fireEvent.change(screen.getByLabelText("处置原因"), { target: { value: "未生成输出" } });
  await click("确认登记失败");
  await waitFor(() => expect(writes).toEqual([{ revision: 4, confirm_token: "ticket", confirm_id: "pending-id", reason: "未生成输出" }]));
});

it("登记版备份定义显式预览确认后启用", async () => {
  const writes: unknown[] = [];
  const api = mockApi((path, options) => {
    if (path.endsWith("/versions")) return [{ version: 7, state: "complete" }];
    if (path.endsWith("/versions/7")) return { entries: [{ type: "file", path: "stackpier-backup.json" }] };
    if (path.endsWith("/backup-definition")) return { enabled: !!writes.length, valid: true, methods: [method], version: 7, revision: 0, digest: "digest" };
    if (path.endsWith("/preview")) return preview;
    if (path.endsWith("/enable")) { writes.push(JSON.parse(String(options.body))); return {}; }
    return [{ template_id: "template", template_name: "MySQL" }];
  });
  render(<ProjectsPage api={api} refresh={0} selectedId="template" versions />);
  await click("备份定义");
  await screen.findByText(/DB_PASS/);
  await click("启用定义");
  expect(writes).toHaveLength(0);
  await click("确认启用");
  await screen.findByText("已启用");
  expect(writes).toEqual([{ version: 7, revision: 0, digest: "digest", confirm_token: "ticket" }]);
});

it("单实例备份只提交已部署版本的方法、内容模式与预览凭据", async () => {
  const writes: unknown[] = [];
  const api = mockApi((path, options) => {
    if (path.endsWith("/backup-options")) return { methods: [method], deployed_version: 5, deployed_revision: 3 };
    if (path.startsWith("/workload-backups?")) return [];
    if (path.endsWith("/backup-preview")) return preview;
    if (path.endsWith("/backups")) { writes.push(JSON.parse(String(options.body))); return { batch_id: "test-batch" }; }
    return { id: "instance", type: "binary", name: "主库", remote_touched: true, deployed_version: 5, latest_version: 7, spec_json: {} };
  });
  render(<WorkloadsPage api={api} refresh={0} selectedId="instance" />);
  await click("备份");
  await screen.findByText(/已部署版本 5/);
  await click("立即备份");
  await click("确认备份");
  await waitFor(() => expect(location.hash).toBe("#/backups/batches:test-batch"));
  expect(writes).toEqual([{ method_id: "full", content_mode: "data", confirm_token: "ticket" }]);
});

it("从备份创建新草稿须显式选择恢复版本，只绑定所选备份", async () => {
  const writes: unknown[] = [];
  const api = mockApi((path, options) => {
    if (path === "/servers") return [{ id: "server", name: "目标机" }];
    if (path === "/project-templates") return [{ template_id: "template", template_name: "数据库", latest_version: 7 }];
    if (path.endsWith("/versions/5")) return { entries: [{ type: "file", path: "compose.yml" }] };
    if (path.endsWith("/restore-options")) return { version: 3, snapshot_available: false, candidates: [
      { template_id: "template", target_version: 5, restore_profile_id: "db", workload_types: ["docker_compose"], target: "sql" },
    ] };
    if (path.includes("/events")) return [];
    if (path === "/workloads") { writes.push(JSON.parse(String(options.body))); return { id: "new" }; }
    return { id: "record", status: "available", content_mode: "data", template_id: "template", version: 3 };
  });
  render(<BackupsPage api={api} selectedId="records:record" refresh={0} />);
  await click("从备份新建");
  const selection = await screen.findByLabelText<HTMLSelectElement>("兼容版本和恢复方式");
  expect(selection.value).toBe("");
  fireEvent.change(selection, { target: { value: selection.options[1].value } });
  await click("填写新实例");
  await screen.findByText("目标机");
  const set = (key: string, value: string) => fireEvent.change(screen.getByLabelText(key), { target: { value } });
  set("服务器", "server"); set("实例标识", "demo"); set("显示名称", "第二实例");
  await screen.findByRole("option", { name: "compose.yml" });
  set("Compose 文件", "compose.yml");
  await click("保存草稿");
  await waitFor(() => expect(writes[0]).toMatchObject({ template_id: "template", initial_backup: { backup_id: "record", target_version: 5, restore_profile_id: "db" } }));
});

it("按备份 ID 复述确认，页面不把 202 当作删除完成", async () => {
  const writes: unknown[] = [];
  const api = mockApi((path, options) => {
    if (path.endsWith("/delete-preview")) return preview;
    if (path.endsWith("/delete")) {
      writes.push(JSON.parse(String(options.body)));
      return { operation_id: "task" };
    }
    if (path.endsWith("/task")) return { kind: "delete", status: "queued", operation_id: "task" };
    if (path.includes("/events")) return [];
    return { id: "example-id", source_kind: "import", status: "available", revision: 4, version: 5, format_id: "sql", format_version: 1, objects: [] };
  });
  render(<BackupsPage api={api} refresh={0} selectedId="records:example-id" />);
  await click("删除备份");
  expect((await screen.findByRole("button", { name: "确认删除" })).hasAttribute("disabled")).toBe(true);
  fireEvent.change(await screen.findByLabelText(/输入 example-id/), { target: { value: "example-id" } });
  await click("确认删除");
  await screen.findByText("排队中");
  expect(writes).toEqual([{ revision: 4, confirm_id: "example-id", confirm_token: "ticket" }]);
});

it("导入已有 SQL 先预览清单，再逐文件上传和提交", async () => {
  const writes: string[] = [];
  const api = mockApi((path, options) => {
    if (path === "/project-templates") return [{ template_id: "template", template_name: "MySQL", latest_version: 7 }];
    if (path.endsWith("/backup-definition")) return { enabled: true, valid: true, restore_profiles: [{ id: "db", format_id: "sql", format_version: 1 }] };
    if (path.endsWith("/versions")) return [{ version: 7, state: "complete" }];
    if (path.endsWith("/preview")) {
      expect(JSON.parse(String(options.body))).toMatchObject({ format_id: "sql", template_id: "template", version: 7, entries: [{ path: "db.sql", type: "file", size: 4 }] });
      return preview;
    }
    if (path.startsWith("/backup-operations/")) return { status: "succeeded", result_id: "record", kind: "import" };
    if (options.method) writes.push(path);
    if (path === "/backup-imports") return { import_id: "session", status: "uploading", entries: [{ path: "db.sql", type: "file", size: 4, index: 0, received: false }] };
    if (path.endsWith("/files/0")) {
      expect(options.body).toBeInstanceOf(File);
      expect(options.method).toBe("PUT");
      return { received: true };
    }
    if (path.endsWith("/commit")) return { operation_id: "session" };
    return [];
  });
  render(<BackupsPage api={api} refresh={0} selectedId="records" />);
  await click("导入备份");
  await screen.findByRole("option", { name: "MySQL" });
  fireEvent.change(screen.getByLabelText("项目模板"), { target: { value: "template" } });
  await screen.findByRole("option", { name: "sql · v1" });
  fireEvent.change(screen.getByLabelText("选择文件"), { target: { files: [new File(["data"], "db.sql")] } });
  await click("预览导入");
  await screen.findByText(/明文保存/);
  expect(writes).toEqual([]);
  await click("确认导入");
  await screen.findByText("查看备份");
  expect(writes).toEqual(["/backup-imports", "/backup-imports/session/files/0", "/backup-imports/session/commit"]);
});

it("导入会话创建回执中断，按原键重新打开会话，保留已传条目", async () => {
  const paths: string[] = [];
  const session = { import_id: "session", status: "uploading", entries: [{ path: "db.sql", received: true }] };
  const api = mockApi((path, options) => {
    paths.push(path);
    if (options.method) throw new ApiError(0, "NETWORK_ERROR", "未收到回执");
    return path.startsWith("/backup-requests/") ? { kind: "import", result_id: "session", status: 201 } : session;
  });
  expect(await mutate(api, "/backup-imports", {})).toEqual(session);
  expect(paths).toEqual(["/backup-imports", expect.stringMatching(/^\/backup-requests\//), "/backup-imports/session"]);
});

it("写入回执丢失仅按原键查询，不自动重发", async () => {
  const writes: string[] = [];
  const api = mockApi((path, options) => {
    if (options.method) {
      writes.push(new Headers(options.headers).get("Idempotency-Key")!);
      throw new ApiError(0, "NETWORK_ERROR", "未收到回执");
    }
    expect(path).toBe("/backup-requests/" + writes[0]);
    return { kind: "batch", result_id: "batch" };
  });
  expect((await mutate(api, "/workloads/demo/backups", {})).batch_id).toBe("batch");
  expect(writes).toHaveLength(1);
});

it("下载在同源请求头发送凭据并保持响应流", async () => {
  const mock = vi.fn<typeof fetch>(async () => new Response("data", { headers: { "Content-Disposition": "attachment", "Content-Type": "application/octet-stream" } }));
  vi.stubGlobal("fetch", mock);
  const { data } = await makeApi("token")<Response>("/workload-backups/record/download", { method: "POST", headers: { Accept: "application/octet-stream" } });
  expect(data.bodyUsed).toBe(false);
  expect(await data.text()).toBe("data");
  await waitFor(() => expect(mock).toHaveBeenCalledTimes(1));
  const [url, options] = mock.mock.calls[0];
  expect(url).toBe("/api/v1/workload-backups/record/download");
  expect(new Headers(options?.headers).get("Authorization")).toBe("Bearer token");
});

it("按地址恢复操作进度，终态刷新清单且不重发请求", async () => {
  let reads = 0;
  const api = mockApi((path, options) => {
    expect(options.method).toBeUndefined();
    if (path === "/backup-operations/recovered") return { status: "succeeded", kind: "import", result_id: "record" };
    if (path.startsWith("/workload-backups?")) reads++;
    return [];
  });
  render(<BackupsPage api={api} refresh={0} selectedId="records::recovered" />);
  await screen.findByText("查看备份");
  await waitFor(() => expect(reads).toBe(2));
});

it("预览展示容量、输出路径与前置采集证据，隐藏配置和凭据", () => {
  const { container } = render(<PreviewSummary preview={{ ...preview, expires_at: "", scope: {
    max_bytes: { "": 4096 }, outputs: [{ path: "exports/main.sql", type: "file" }],
    env_json: { PW: "敏感值" }, private_key: "敏感值", credential: "敏感值", output: "敏感值",
  }, warnings: [{ reason: "reused_prior_evidence", backup_id: "prior-id", saved_at: "2026-01-01T01:00:00Z" }] }} />);
  expect(container.textContent).toContain("主库");
  expect(container.textContent).toContain("exports/main.sql");
  expect(container.textContent).toContain("prior-id");
  expect(container.textContent).not.toContain("敏感值");
});

it("已放弃的恢复不能重新部署或核实", async () => {
  const api = mockApi(path => path.endsWith("/restore") ? { phase: "abandoned", awaiting_start: true } :
    { id: "db", name: "演练", type: "binary", spec_json: {}, initial_backup: { backup_id: "record", phase: "abandoned" } });
  render(<WorkloadsPage api={api} selectedId="db" refresh={0} />);
  await screen.findByText(/本次恢复已放弃/);
  expect(screen.getByRole("button", { name: "预览部署" }).hasAttribute("disabled")).toBe(true);
  expect(screen.queryByRole("button", { name: "核实恢复现场" })).toBeNull();
});

it("MySQL 恢复分别显示写入、发布、业务验证和清理，验证通过后方可清理", async () => {
  const writes: unknown[] = [];
  const checks = ["tables", "records", "routines", "accounts", "login"];
  const api = mockApi((path, options) => {
    if (path.endsWith("/restore")) return { id: "restore", target_version: 8, target: "sql", format_id: "mysql-full-sql", phase: "consumed",
      written: true, published: true, verification: writes.length ? "passed" : "pending", checks, revision: 3, cleaned_at: writes.length > 1 ? "time" : null };
    if (path.endsWith("/cleanup-preview")) return preview;
    if (options.method) { writes.push(JSON.parse(String(options.body))); return {}; }
    return { id: "db", name: "演练", type: "binary", spec_json: {}, initial_backup: { backup_id: "record", phase: "consumed" }, remote_touched: true };
  });
  render(<WorkloadsPage api={api} selectedId="db" refresh={0} />);
  await screen.findByText("文件已就位");
  await screen.findByText("发布完成");
  expect(screen.queryByRole("button", { name: "清理初始化文件" })).toBeNull();
  for (const c of screen.getAllByRole("checkbox")) fireEvent.click(c);
  await click("验证通过");
  await click("记录结果");
  await click("清理初始化文件");
  await click("确认清理");
  await screen.findByText(/已清理初始化文件/);
  expect(writes).toEqual([{ checks, note: "", passed: true, revision: 3 }, { confirm_token: "ticket" }]);
});

it("控制台显示失败项、缺失副本与独立通知告警", async () => {
  const api = mockApi(path => {
    if (path.startsWith("/backup-batches?")) return [{ id: "batch", status: "partial", items: [], counts: { succeeded: 2, failed: 1 },
      archives: [{ copies: [{ status: "failed" }] }], notifications: [{ status: "failed" }] }];
    if (path === "/backup-storage") return { primary: { id: "primary", status: "ready", free_bytes: 200, min_free_bytes: 500 }, destinations: [] };
    return [];
  });
  render(<BackupsPage api={api} selectedId="plans" refresh={0} />);
  await screen.findByText(/缺失 1 个副本/);
  await screen.findByText(/1 条通知未送达/);
  await screen.findByText(/主库剩余空间不足/);
});

it("实例加入计划预填当前方法，改选另一台机器时清空实例与方法", async () => {
  const api = mockApi(path => {
    if (path.endsWith("/backup-options")) return { deployed_version: 1, methods: [method] };
    if (path === "/backup-plans") return [];
    if (path.startsWith("/workload-backups?")) return [{ id: "old", version: 1, status: "available" }];
    if (path === "/backup-storage") return { destinations: [], webhook_ids: [] };
    if (path === "/workloads") return ["one", "two"].map(id => ({ id, name: "db-" + id, server_id: id, template_id: "mysql", template_name: "MySQL", deployed_version: 1 }));
    return { id: "one", name: "db-one", remote_touched: true, type: "binary", spec_json: {} };
  });
  render(<WorkloadsPage api={api} refresh={0} selectedId="one" />);
  await click("备份");
  await click("加入计划");
  await click("配置成员");
  await screen.findByRole("option", { name: /db-one/ });
  expect(screen.getByLabelText<HTMLSelectElement>("工作负载").value).toBe("one");
  expect((await screen.findByLabelText<HTMLSelectElement>("备份方法")).value).toBe("full");
  fireEvent.change(screen.getByLabelText("按服务器选择"), { target: { value: "two" } });
  expect(screen.getByLabelText<HTMLSelectElement>("工作负载").value).toBe("");
  expect(screen.queryByLabelText("备份方法")).toBeNull();
  fireEvent.change(screen.getByLabelText("工作负载"), { target: { value: "two" } });
  expect((await screen.findByLabelText<HTMLSelectElement>("备份方法")).value).toBe("");
});
