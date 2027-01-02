import { fireEvent, screen, waitFor } from "@testing-library/react";
import { render } from "./render-notifications";
import { expect, it, vi } from "vitest";
import { ApiError, makeApi } from "../../src/api";
import { PlanEditor } from "../../src/backup-plan-editor";
import { BackupsPage } from "../../src/backups";
import { WorkloadsPage } from "../../src/instance-workloads";
import { ImportDialog } from "../../src/backup-import";
import { createHash } from "node:crypto";
import type { Directory } from "../../src/project-directory";
import { ProjectEditor, type ProjectWorkload } from "../../src/instance-editor";
import { ProjectsPage } from "../../src/projects";
import { describe as describeBackup, mutate, PreviewSummary } from "../../src/backup-common";
import { TemplateBackupDialog } from "../../src/backup-workload";
import { mockApi } from "./component-api";

it("区分空备份、尚未审批和审批失效", () => {
  expect(describeBackup("empty_backup")).toBe("备份输出为空");
  expect(describeBackup("plan_scope_changed")).toBe("计划执行范围已变化，请重新确认计划");
  expect(describeBackup("disabled")).toBe("已停用");
});

const click = async (name: string) => fireEvent.click(await screen.findByRole("button", { name }));
const preview = { confirm_token: "ticket", scope: { store_id: "store" }, warnings: [], blockers: [] };
const sampleConfig = {
  template_id: "template", revision: 1, enabled: true, run_as: "root",
  requires_running: false, container_access: false, env_names: ["DB_PASS"],
  timeout_sec: 600, max_bytes: 1048576,
};
const sampleLimits = { max_item_bytes: 1073741824, max_entries: 100000, export_timeout_sec: 3600, fetch_concurrency: 2 };
const availableStatus = {
  template_id: "template", template_version: 7, status: "available",
  has_backup_script: true, has_restore_script: true,
};
const v2Active = { mode: "v2_active", schema_generation: 9 };

it.each([["default", undefined], ["original", []]])("新建计划使用稳定成员 ID 且不含 method_id/content_mode (%s)", async (archive, expected) => {
  const writes: object[] = [];
  const api = mockApi((path, options) => {
    if (path === "/backup-system/status") return v2Active;
    if (path === "/workloads") return [{ id: "db", name: "主库", server_id: "server", remote_touched: true, deployed_version: 7 }];
    if (path.endsWith("/backup-options")) return { supported: true, deployed_version: 7, deployed_revision: 1, config: sampleConfig, script_status: availableStatus };
    if (path === "/backup-storage") return { destinations: [], webhook_ids: [] };
    if (options.method) { writes.push(JSON.parse(String(options.body))); return { id: "saved" }; }
    return [];
  });
  render(<BackupsPage api={api} refresh={0} selectedId="plans" />);
  await click("新建计划");
  fireEvent.change(await screen.findByLabelText("计划名称"), { target: { value: "夜间" } });
  await screen.findByRole("option", { name: /主库/ });
  fireEvent.change(screen.getByLabelText("工作负载"), { target: { value: "db" } });
  await screen.findByText(/含 backup\.sh/);
  expect(screen.queryByLabelText("备份方法")).toBeNull();
  expect(screen.queryByLabelText("备份内容")).toBeNull();
  fireEvent.change(screen.getByLabelText("归档方式"), { target: { value: archive } });
  await click("保存计划");
  await waitFor(() => expect(writes).toHaveLength(1));
  expect(writes[0]).toMatchObject({
    name: "夜间",
    schedule: { timezone: "Asia/Shanghai", catch_up: true },
    groups: [{ members: [{ member_id: expect.any(String), workload_id: "db", requires_success: [] }] }],
  });
  const member = (writes[0] as { groups: { members: Record<string, unknown>[] }[] }).groups[0].members[0];
  expect(member).not.toHaveProperty("method_id");
  expect(member).not.toHaveProperty("content_mode");
  if (expected) expect(writes[0]).toHaveProperty("rules", expected);
  else expect(writes[0]).not.toHaveProperty("rules");
  expect(writes[0]).not.toHaveProperty("enabled");
});

it("计划按偏移和 UTC 区分夏令时切换前后，保留错过、重叠与补跑记录", async () => {
  const api = mockApi(path => {
    if (path === "/backup-system/status") return v2Active;
    return {
      id: "plan", name: "夜间", enabled: true, schedule: { timezone: "America/New_York", cron: "30 1 * * *" },
      groups: [], retry: {}, retention: { mode: "count", count: 2 },
      next_runs: ["2026-11-01T01:30:00-04:00", "2026-11-02T01:30:00-05:00", "2026-11-03T01:30:00-05:00"],
      last_triggers: [
        { from_at: "2026-10-01T05:30:00Z", scheduled_at: "2026-10-02T05:30:00Z", status: "missed" },
        { from_at: "2026-10-03T05:30:00Z", scheduled_at: "2026-10-03T05:30:00Z", status: "skipped_overlap" },
        { from_at: "2026-10-04T05:30:00Z", scheduled_at: "2026-10-04T05:30:00Z", status: "accepted", batch_id: "batch", trigger: "catch_up" },
      ],
    };
  });
  render(<BackupsPage api={api} refresh={0} selectedId="plans:plan" />);
  await screen.findByText("2026-11-01 01:30:00 -04:00");
  screen.getByText("2026-11-02 01:30:00 -05:00");
  screen.getByText("2026-11-01 05:30:00 UTC");
  screen.getByText("2026-11-02 06:30:00 UTC");
  screen.getByText("已错过");
  screen.getByText("重叠跳过");
  expect(screen.getByRole("link", { name: "补跑" }).getAttribute("href")).toBe("#/backups/batches:batch");
});

it("批次显示错过的完整时间区间和 systemd_unit", async () => {
  const api = mockApi(path => {
    if (path.startsWith("/workload-backups?")) return [];
    if (path === "/backup-system/status") return v2Active;
    return {
      id: "batch", status: "succeeded", trigger: "catch_up",
      items: [{ item_id: "i1", status: "succeeded", source: { workload_name: "主库", version: 7, revision: 1 }, attempts: [{ attempt_id: "a1", systemd_unit: "stackpier-bk-a1.service", stage: "acknowledged", bytes_done: 10, bytes_total: 10, updated_at: "2026-10-03T05:30:00Z", reconcile_count: 0 }] }],
      missed_from: "2026-10-01T05:30:00Z", scheduled_at: "2026-10-03T05:30:00Z",
    };
  });
  render(<BackupsPage api={api} refresh={0} selectedId="batches:batch" />);
  await screen.findByText(/错过区间.*2026-10-01.*至.*2026-10-03/);
  await screen.findByText(/stackpier-bk-a1\.service/);
});

it("批次仅重试选中的失败项，不重跑已有备份", async () => {
  const writes: unknown[] = [];
  const api = mockApi((path, options) => {
    if (path === "/backup-system/status") return v2Active;
    if (path.startsWith("/workload-backups?")) return [];
    if (path.endsWith("/retry-preview")) return preview;
    if (path.endsWith("/retry")) { writes.push(JSON.parse(String(options.body))); return { batch_id: "next" }; }
    return {
      id: "batch", status: "partial", items: [
        { item_id: "one", status: "succeeded", backup_id: "demo", source: { workload_name: "成功项" }, attempts: [] },
        { item_id: "two", status: "failed", source: { workload_name: "失败项" }, attempts: [{ task_id: "task", attempt_id: "last", stage: "sealed", bytes_total: null }] },
      ],
    };
  });
  render(<BackupsPage api={api} refresh={0} selectedId="batches:batch" />);
  fireEvent.click(await screen.findByText(/成员与尝试 · 查看已成功记录/));
  await screen.findByText("远端已封存");
  expect(screen.getAllByRole("checkbox")).toHaveLength(1);
  fireEvent.click(screen.getByRole("checkbox", { name: /失败项/ }));
  await click("重试所选成员");
  expect(await screen.findByRole("heading", {name:"重试所选成员"})).toBeTruthy();
  expect(screen.getByRole("button", {name:"返回批次详情"})).toBeTruthy();
  await click("确认重试");
  await waitFor(() => expect(location.hash).toBe("#/backups/batches:next"));
  expect(writes).toEqual([{ scope: "items", item_ids: ["two"], confirm_token: "ticket" }]);
});

it("结果未知仅核实或凭证据按本次修订登记失败", async () => {
  const writes: unknown[] = [];
  const api = mockApi((path, options) => {
    if (path.startsWith("/workload-backups?")) return [];
    if (path === "/backup-system/status") return v2Active;
    if (path.endsWith("/resolve-preview")) return { ...preview, scope: { revision: 4, stopped_no_output: true } };
    if (path.endsWith("/resolve")) { writes.push(JSON.parse(String(options.body))); return {}; }
    return {
      id: "batch", status: "running", items: [
        { item_id: "item", status: "needs_review", reason: "result_unknown", source: { workload_name: "待查" }, attempts: [{ attempt_id: "pending-id", stage: "exporting" }] },
      ],
    };
  });
  render(<BackupsPage api={api} refresh={0} selectedId="batches:batch" />);
  await screen.findByText("远端导出中");
  await click("登记失败");
  expect(screen.queryByText("确认重试")).toBeNull();
  fireEvent.change(await screen.findByLabelText(/输入 pending-id/), { target: { value: "pending-id" } });
  fireEvent.change(screen.getByLabelText("处置原因"), { target: { value: "未生成输出" } });
  await click("确认登记失败");
  await waitFor(() => expect(writes).toEqual([{ revision: 4, confirm_token: "ticket", confirm_id: "pending-id", reason: "未生成输出" }]));
});

it("模板版本直接显示脚本状态，不再需要配置或审批", async () => {
  const saves: unknown[] = [];
  const api = mockApi((path, options) => {
    if (path.endsWith("/versions")) return [{ version: 7, state: "complete" }];
    if (path.endsWith("/versions/7")) return { entries: [{ type: "file", path: "backup.sh" }, { type: "file", path: "restore.sh" }] };
    if (path.endsWith("/backup-config") && options.method === "PUT") {
      saves.push(JSON.parse(String(options.body))); return {};
    }
    if (path.endsWith("/backup-config")) return { config: {...sampleConfig, enabled:false,run_as:"mysql"}, limits:sampleLimits,
      versions:[{template_id:"template",template_version:7,status:"available",has_backup_script:true,has_restore_script:true}] };
    if(path.includes("/backup-approval")) throw new Error("approval endpoint must not be called");
    return [{template_id:"template",template_name:"MySQL"}];
  });
  render(<ProjectsPage api={api} refresh={0} selectedId="template" versions />);
  expect(await screen.findByText("支持备份")).toBeTruthy();
  expect(screen.getByText("支持脚本恢复")).toBeTruthy();
  expect(screen.queryByRole("button", { name: /审批|备份配置|保存配置/ })).toBeNull();
  expect(saves).toHaveLength(0);
});

it("单实例备份直接预览并提交 confirm_token（无 method_id/content_mode）", async () => {
  const writes: unknown[] = [];
  const api = mockApi((path, options) => {
    if (path.endsWith("/backup-options")) return { supported: true, deployed_version: 5, deployed_revision: 3, config: sampleConfig, script_status: availableStatus };
    if (path.startsWith("/workload-backups?")) return [];
    if (path.endsWith("/backup-preview")) return preview;
    if (path.endsWith("/backups")) { writes.push(JSON.parse(String(options.body))); return { batch_id: "test-batch" }; }
    return { id: "instance", type: "binary", name: "主库", remote_touched: true, deployed_version: 5, latest_version: 7, spec_json: {} };
  });
  render(<WorkloadsPage api={api} refresh={0} selectedId="instance" />);
  await click("更多操作");
  fireEvent.click(screen.getByRole("menuitem", { name: "备份" }));
  await screen.findByText(/已部署版本 5/);
  expect(screen.queryByLabelText("备份方法")).toBeNull();
  await click("立即备份");
  await click("确认备份");
  await waitFor(() => expect(location.hash).toBe("#/backups/batches:test-batch"));
  expect(writes).toEqual([{ confirm_token: "ticket" }]);
});

it("从备份新建支持 script 和 extract 模式，并拦截越界/绝对路径", async () => {
  const writes: unknown[] = [];
  const api = mockApi((path, options) => {
    if (path === "/backup-system/status") return v2Active;
    if (path === "/servers") return [{ id: "server", name: "目标机" }];
    if (path === "/project-templates") return [{ template_id: "template", template_name: "数据库", latest_version: 7 }];
    if (path.endsWith("/versions/5")) return { entries: [{ type: "file", path: "app" }] };
    if (path.endsWith("/restore-options")) {
      return {
        version: 5, snapshot_available: true, recommended_version: 5, template_id: "template",
        candidates: [{ template_id: "template", target_version: 5, supports_script_restore: false, supports_extract_restore: true, script_status: "disabled" }],
      };
    }
    if (path.includes("/events")) return [];
    if (path === "/workloads") { writes.push(JSON.parse(String(options.body))); return { id: "new" }; }
    return { id: "record", status: "available", template_id: "template", version: 5, entry_count: 2 };
  });
  render(<BackupsPage api={api} selectedId="records:record" refresh={0} />);
  await click("从备份新建");
  fireEvent.change(await screen.findByLabelText("目标工作负载类型"), { target: { value: "binary" } });
  const select = await screen.findByLabelText<HTMLSelectElement>("目标模板版本");
  fireEvent.change(select, { target: { value: "0" } });
  const subdir = await screen.findByLabelText("目标相对子目录");
  fireEvent.change(subdir, { target: { value: "../escape" } });
  await screen.findByText(/禁止绝对路径/);
  expect(screen.getByRole("button", { name: "填写新实例" }).hasAttribute("disabled")).toBe(true);
  fireEvent.change(subdir, { target: { value: "/abs/dir" } });
  expect(screen.getByRole("button", { name: "填写新实例" }).hasAttribute("disabled")).toBe(true);
  fireEvent.change(subdir, { target: { value: "restore-data" } });
  await click("填写新实例");
  await screen.findByText("目标机");
  const set = (key: string, value: string) => fireEvent.change(screen.getByLabelText(key), { target: { value } });
  set("服务器", "server"); set("实例标识", "demo"); set("显示名称", "第二实例");
  await screen.findByRole("option", { name: "app" });
  set("程序文件", "app");
  await click("保存草稿");
  await waitFor(() => expect(writes[0]).toMatchObject({
    template_id: "template",
    initial_backup: { backup_id: "record", target_version: 5, restore_mode: "extract", extract_subdir: "restore-data" },
  }));
});

it("旧版只读冻结态禁用写操作、保留下载并支持 SWITCH_TO_V2 切换", async () => {
  let mode = "frozen_legacy";
  const switches: unknown[] = [];
  const api = mockApi((path, options) => {
    if (path === "/backup-system/status") {
      return { mode, schema_generation: 9, legacy_detected_at: "2026-12-01T00:00:00Z", legacy_summary: { workload_backups: 3 } };
    }
    if (path === "/backup-system/switch-v2/preview") return preview;
    if (path === "/backup-system/switch-v2") {
      switches.push(JSON.parse(String(options.body)));
      mode = "v2_active";
      return { mode: "v2_active", switched_at: "2026-12-22T00:00:00Z", cleared_metadata: { workload_backups: 3 }, preserved_archive_paths: ["/var/lib/stackpier/legacy"], notice: "已切换，旧归档未删" };
    }
    if (path.includes("/events")) return [];
    return {
      id: "legacy-rec", source_kind: "backup", status: "available", revision: 1, version: 2,
      objects: [{ id: "obj-1", kind: "original", store_id: "s1", status: "available", size_bytes: 10, digest: "abc", backup_ids: ["legacy-rec"] }],
    };
  });
  render(<BackupsPage api={api} refresh={0} selectedId="records:legacy-rec" />);
  await screen.findByText(/旧版 M7 备份已进入只读冻结态/);
  expect(screen.getByRole("button", { name: "删除备份" }).hasAttribute("disabled")).toBe(true);
  expect(screen.getByRole("button", { name: "下载业务文件" }).hasAttribute("disabled")).toBe(false);
  await click("切换到新版");
  const confirmBtn = await screen.findByRole("button", { name: "确认切换" });
  expect(confirmBtn.hasAttribute("disabled")).toBe(true);
  fireEvent.click(screen.getByLabelText("我已确认导出所需旧版备份数据"));
  fireEvent.change(screen.getByPlaceholderText("SWITCH_TO_V2"), { target: { value: "SWITCH_TO_V2" } });
  expect(confirmBtn.hasAttribute("disabled")).toBe(false);
  fireEvent.click(confirmBtn);
  await screen.findByText(/\/var\/lib\/stackpier\/legacy/);
  expect(switches).toEqual([{ confirm_exported: true, confirm_phrase: "SWITCH_TO_V2", confirm_token: "ticket" }]);
});

it("按备份 ID 复述确认，页面不把 202 当作删除完成", async () => {
  const writes: unknown[] = [];
  const api = mockApi((path, options) => {
    if (path === "/backup-system/status") return v2Active;
    if (path.endsWith("/delete-preview")) return preview;
    if (path.endsWith("/delete")) {
      writes.push(JSON.parse(String(options.body)));
      return { operation_id: "task" };
    }
    if (path.endsWith("/task")) return { kind: "delete", status: "queued", operation_id: "task" };
    if (path.includes("/events")) return [];
    return { id: "example-id", source_kind: "import", status: "available", revision: 4, version: 5, objects: [] };
  });
  render(<BackupsPage api={api} refresh={0} selectedId="records:example-id" />);
  await click("删除备份");
  expect((await screen.findByRole("button", { name: "确认删除" })).hasAttribute("disabled")).toBe(true);
  fireEvent.change(await screen.findByLabelText(/输入 example-id/), { target: { value: "example-id" } });
  await click("确认删除");
  await screen.findByText("删除排队中");
  expect(screen.queryByRole("heading", { name: "操作进度" })).toBeNull();
  expect(writes).toEqual([{ revision: 4, confirm_id: "example-id", confirm_token: "ticket" }]);
});

it("导入备份不查 backup-definition 且不提交 format_id/format_version", async () => {
  const writes: string[] = [];
  const api = mockApi((path, options) => {
    if (path === "/backup-system/status") return v2Active;
    expect(path).not.toContain("backup-definition");
    if (path === "/project-templates") return [{ template_id: "template", template_name: "MySQL", latest_version: 7 }];
    if (path.endsWith("/versions")) return [{ version: 7, state: "complete" }];
    if (path.endsWith("/preview")) {
      const body = JSON.parse(String(options.body));
      expect(body).toMatchObject({ template_id: "template", version: 7, entries: [{ path: "db.sql", type: "file", size: 4, sha256: importHash("data") }] });
      expect(body).not.toHaveProperty("format_id");
      expect(body).not.toHaveProperty("format_version");
      return preview;
    }
    if (path.startsWith("/backup-operations/")) return { status: "succeeded", result_id: "record", kind: "import" };
    if (options.method) writes.push(path);
    if (path === "/backup-imports") return { import_id: "session", status: "uploading", expires_at: "2099-01-01T00:00:00Z", entries: [{ path: "db.sql", type: "file", size: 4, index: 0, received: false, sha256: importHash("data"), declared_sha256: importHash("data") }] };
    if (path.endsWith("/files/0")) {
      expect(options.body).toBeInstanceOf(File);
      expect(options.method).toBe("PUT");
      return { received: true, sha256: importHash("data") };
    }
    if (path.endsWith("/commit")) return { operation_id: "session" };
    return [];
  });
  render(<BackupsPage api={api} refresh={0} selectedId="records" />);
  await click("导入备份");
  await screen.findByRole("option", { name: "MySQL" });
  fireEvent.change(screen.getByLabelText("项目模板"), { target: { value: "template" } });
  await screen.findByRole("option", { name: "7" });
  fireEvent.change(screen.getByLabelText("选择文件"), { target: { files: [new File(["data"], "db.sql")] } });
  await click("预览导入");
  await screen.findByText(/明文保存/);
  expect(writes).toEqual([]);
  await click("确认导入");
  await screen.findByText("查看备份");
  expect(writes).toEqual(["/backup-imports", "/backup-imports/session/files/0", "/backup-imports/session/commit"]);
});

const importHash = (content: string) => createHash("sha256").update(content).digest("hex");
const resumeEntries = [
  { path: "empty", type: "directory", size: 0, index: 0, received: true },
  { path: "a.txt", type: "file", size: 2, index: 1, received: true, sha256: importHash("aa"), declared_sha256: importHash("aa") },
  { path: "b.txt", type: "file", size: 2, index: 2, received: false, sha256: importHash("bb"), declared_sha256: importHash("bb") },
];
function backupFolder(a: string | undefined, b: string | undefined, extra = false): Directory {
  return { name: "snapshot", kind: "directory", async *values() {
    yield { name: "empty", kind: "directory", async *values() {} };
    if (a !== undefined) yield { kind: "file", name: "a.txt", getFile: async () => new File([a], "a.txt") };
    if (b !== undefined) yield { kind: "file", name: "b.txt", getFile: async () => new File([b], "b.txt") };
    if (extra) yield { kind: "file", name: "extra.txt", getFile: async () => new File(["xx"], "extra.txt") };
  } };
}

it.each([
  ["aa", "bb", false, false, true],
  ["AA", "bb", false, false, false],
  ["aa", "BB", false, false, false],
  ["aa", "bb", true, false, false],
  [undefined, "bb", false, false, false],
  ["aa", "bb", false, true, false],
] as const)("导入续传必须核对全部原始源（%s/%s extra=%s legacy=%s）", async (a, b, extra, legacy, accepted) => {
  const writes: string[] = [];
  const done = vi.fn();
  vi.stubGlobal("showDirectoryPicker", async () => backupFolder(a, b, extra));
  try {
    const entries = resumeEntries.map(e => legacy && !e.received ? { ...e, sha256: undefined, declared_sha256: undefined } : e);
    const api = mockApi((path, options) => {
      if (path === "/project-templates") return [];
      if (path === "/backup-imports/session") return {
        import_id: "session", status: "uploading", expires_at: "2099-01-01T00:00:00Z",
        template_id: "template", version: 7, source: "snapshot A", entries,
      };
      if (options.method) writes.push(path);
      if (path.endsWith("/files/2")) return { received: true, sha256: importHash("bb") };
      if (path.endsWith("/commit")) return { operation_id: "session" };
      return [];
    });
    render(<ImportDialog api={api} close={() => {}} done={done} />);
    fireEvent.change(screen.getByLabelText(/续传会话 ID/), { target: { value: "session" } });
    await click("选择目录");
    const resume = await screen.findByRole("button", { name: "继续上传" });
    await waitFor(() => expect(resume.hasAttribute("disabled")).toBe(false));
    fireEvent.click(resume);
    if (accepted) {
      await screen.findByText(/完整源文件已校验/);
      expect(writes).toEqual([]);
      await click("确认继续上传");
      await waitFor(() => expect(done).toHaveBeenCalledWith("session"));
      expect(writes).toEqual(["/backup-imports/session/files/2", "/backup-imports/session/commit"]);
    } else {
      await screen.findByText(/源文件清单或摘要不一致|缺少原始内容摘要/);
      expect(writes).toEqual([]);
      expect(done).not.toHaveBeenCalled();
    }
  } finally { vi.unstubAllGlobals(); }
});

it("导入预览后源文件内容变化（同长度）必须重新预览，不能创建会话", async () => {
  const writes: string[] = [];
  let content = "data";
  const file = new File([content], "db.sql");
  vi.spyOn(file, "slice").mockImplementation((start, end) => new Blob([content.slice(start, end)]));
  const api = mockApi((path, options) => {
    if (path === "/project-templates") return [{ template_id: "template", template_name: "服务", latest_version: 7 }];
    if (path.endsWith("/versions")) return [{ version: 7, state: "complete" }];
    if (path.endsWith("/preview")) return preview;
    if (options.method) writes.push(path);
    return [];
  });
  render(<ImportDialog api={api} close={() => {}} done={() => {}} />);
  await screen.findByRole("option", { name: "服务" });
  fireEvent.change(screen.getByLabelText("项目模板"), { target: { value: "template" } });
  await screen.findByRole("option", { name: "7" });
  fireEvent.change(screen.getByLabelText("选择文件"), { target: { files: [file] } });
  await click("预览导入");
  await screen.findByText(/明文保存/);
  content = "DATA";
  await click("确认导入");
  await screen.findByText(/源文件清单或摘要不一致/);
  expect(writes).toEqual([]);
});

it("过期导入会话无法继续，不删除暂存或提交", async () => {
  const writes: string[] = [];
  const done = vi.fn();
  const api = mockApi((path, options) => {
    if (path === "/project-templates") return [];
    if (path === "/backup-imports/session") return { import_id: "session", status: "uploading",
      expires_at: "2000-01-01T00:00:00Z", entries: resumeEntries };
    if (options.method) writes.push(path);
    return [];
  });
  render(<ImportDialog api={api} close={() => {}} done={done} />);
  fireEvent.change(screen.getByLabelText(/续传会话 ID/), { target: { value: "session" } });
  fireEvent.change(screen.getByLabelText("选择文件"), { target: { files: [new File(["aa"], "a.txt")] } });
  await click("继续上传");
  await screen.findByText(/会话已过期或取消/);
  expect(writes).toEqual([]);
  expect(done).not.toHaveBeenCalled();
  await screen.findByRole("button", { name: "新建会话（保留旧暂存）" });
});

it("上传中暂停保留旧暂存和已完成文件，不发送 commit", async () => {
  const writes: string[] = [];
  const done = vi.fn();
  vi.stubGlobal("showDirectoryPicker", async () => backupFolder("aa", "bb"));
  try {
    const api = mockApi((path, options) => {
      if (path === "/project-templates") return [];
      if (path === "/backup-imports/session") return { import_id: "session", status: "uploading",
        expires_at: "2099-01-01T00:00:00Z", entries: resumeEntries };
      if (options.method) writes.push(path);
      if (path.endsWith("/files/2")) return new Promise((_, reject) =>
        options.signal!.addEventListener("abort", () => reject(new DOMException("Aborted", "AbortError")), { once: true }));
      return [];
    });
    render(<ImportDialog api={api} close={() => {}} done={done} />);
    fireEvent.change(screen.getByLabelText(/续传会话 ID/), { target: { value: "session" } });
    await click("选择目录");
    const resume = await screen.findByRole("button", { name: "继续上传" });
    await waitFor(() => expect(resume.hasAttribute("disabled")).toBe(false));
    fireEvent.click(resume);
    await screen.findByText(/完整源文件已校验/);
    await click("确认继续上传");
    await screen.findByText(/正在上传 1/);
    await click("暂停上传");
    await screen.findByText(/已暂停.*已传文件保留/);
    expect(writes).toEqual(["/backup-imports/session/files/2"]);
    expect(done).not.toHaveBeenCalled();
    await screen.findByRole("button", { name: "新建会话（保留旧暂存）" });
  } finally { vi.unstubAllGlobals(); }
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

it.each([
  ["binary", "extract"],
  ["docker_compose", "script"],
  ["systemd_service", "script"],
  ["systemd_timer", "extract"],
] as const)("从备份新建 %s：类型切换后保留历史版本和 %s 恢复绑定", async (kind, mode) => {
  const writes: Record<string, unknown>[] = [];
  const api = mockApi((path, options) => {
    if (path === "/backup-system/status") return v2Active;
    if (path === "/servers") return [{ id: "server", name: "目标机" }];
    if (path === "/project-templates") return [{ template_id: "template", template_name: "服务", latest_version: 7 }];
    if (path.endsWith("/versions/5")) return { entries: [{ type: "file", path: "app" }, { type: "file", path: "compose.yaml" }] };
    if (path.endsWith("/restore-options")) return {
      version: 5, snapshot_available: true, recommended_version: 5, template_id: "template",
      candidates: [{ template_id: "template", target_version: 5, supports_script_restore: true, supports_extract_restore: true, script_status: "available" }],
    };
    if (path.includes("/events")) return [];
    if (path === "/workloads") { writes.push(JSON.parse(String(options.body))); return { id: "created" }; }
    return { id: "record", status: "available", template_id: "template", version: 5, entry_count: 2 };
  });
  render(<BackupsPage api={api} selectedId="records:record" refresh={0} />);
  await click("从备份新建");
  const target = await screen.findByLabelText("目标工作负载类型");
  const set = (key: string, value: string) => fireEvent.change(screen.getByLabelText(key), { target: { value } });
  fireEvent.change(target, { target: { value: kind === "binary" ? "docker_compose" : "binary" } });
  set("目标模板版本", "0");
  fireEvent.click(screen.getByRole("radio", { name: mode === "script" ? /执行 restore.sh/ : /安全解压/ }));
  if (mode === "extract") set("目标相对子目录", "restored-data");
  await click("填写新实例");
  await screen.findByText("目标机");
  set("工作负载类型", kind);
  set("服务器", "server"); set("实例标识", "demo"); set("显示名称", "第二实例");
  if (kind === "binary") {
    await screen.findByRole("option", { name: "app" });
    fireEvent.change(await screen.findByLabelText("程序文件"), { target: { value: "app" } });
  } else if (kind === "docker_compose") {
    await screen.findByRole("option", { name: "compose.yaml" });
    fireEvent.change(await screen.findByLabelText("Compose 文件"), { target: { value: "compose.yaml" } });
  } else {
    set(kind === "systemd_timer" ? "执行命令" : "启动命令", "/bin/sh ./app");
    if (kind === "systemd_timer") set("定时表达式", "Mon..Fri 08:00");
  }
  await waitFor(() => expect(screen.getByRole("button", { name: "保存草稿" }).hasAttribute("disabled")).toBe(false));
  await click("保存草稿");
  await waitFor(() => expect(writes[0]).toMatchObject({
    type: kind, template_id: "template",
    initial_backup: { backup_id: "record", target_version: 5, restore_mode: mode,
      ...(mode === "extract" ? { extract_subdir: "restored-data" } : {}) },
  }));
});

it.each([true, false])("已绑定恢复的草稿仅在明确确认后清除，模板切换可以取消（直接解除=%s）", async directClear => {
  const writes: unknown[] = [];
  const api = mockApi((path, options) => {
    if (path === "/servers") return [{ id: "server", name: "目标机" }];
    if (path === "/project-templates") return [
      { template_id: "old", template_name: "旧模板", latest_version: 7 },
      { template_id: "new", template_name: "新模板", latest_version: 9 },
    ];
    if (path.endsWith("/versions/5") || path.endsWith("/versions/7") || path.endsWith("/versions/9")) return { entries: [{ type: "file", path: "compose.yaml" }] };
    if (path === "/workloads") { writes.push(JSON.parse(String(options.body))); return { id: "created" }; }
    return [];
  });
  render(<ProjectEditor api={api} initialSelection={{ type: "docker_compose", template_id: "old",
    initial_backup: { backup_id: "backup-old", target_version: 5, restore_mode: "script" } }}
    close={() => {}} saved={() => {}} />);
  await screen.findByRole("option", { name: "compose.yaml" });
  const set = (key: string, value: string) => fireEvent.change(screen.getByLabelText(key), { target: { value } });
  set("服务器", "server"); set("实例标识", "instance"); set("显示名称", "测试");
  set("Compose 文件", "compose.yaml");
  await click("清除绑定");
  expect(screen.getByRole("button", { name: "保存草稿" }).hasAttribute("disabled")).toBe(true);
  await click("保留绑定");
  expect(screen.getByText("backup-old")).toBeDefined();
  set("项目模板", "new");
  await click("取消更换");
  expect(screen.getByText("backup-old")).toBeDefined();
  if (directClear) {
    await click("清除绑定");
    await click("确认解除绑定");
  } else {
    set("项目模板", "new");
    await click("确认更换");
  }
  await screen.findByText(/已明确解除初始备份绑定/);
  await screen.findByRole("option", { name: "compose.yaml" });
  set("Compose 文件", "compose.yaml");
  await waitFor(() => expect(screen.getByRole("button", { name: "保存草稿" }).hasAttribute("disabled")).toBe(false));
  await click("保存草稿");
  await waitFor(() => expect(writes[0]).toMatchObject({ type: "docker_compose", template_id: directClear ? "old" : "new" }));
  expect(writes[0]).not.toHaveProperty("initial_backup");
});

it("恢复原版不可用时不默认改选，源实例类型仅作推荐，取消返回记录", async () => {
  const api = mockApi(path => {
    if (path === "/backup-system/status") return v2Active;
    if (path === "/workloads/source") return { type: "docker_compose" };
    if (path === "/servers") return [];
    if (path === "/project-templates") return [{ template_id: "template", template_name: "服务", latest_version: 7 }];
    if (path.endsWith("/versions/7")) return { entries: [{ type: "file", path: "compose.yaml" }] };
    if (path.endsWith("/restore-options")) return {
      version: 5, snapshot_available: false, template_id: "template",
      candidates: [{ template_id: "template", target_version: 7, supports_script_restore: true, supports_extract_restore: true, script_status: "available" }],
    };
    if (path.includes("/events")) return [];
    return { id: "record", source_kind: "workload", workload_id: "source", status: "available", template_id: "template", version: 5, entry_count: 2 };
  });
  render(<BackupsPage api={api} selectedId="records:record" refresh={0} />);
  await click("从备份新建");
  await screen.findByRole("option", { name: /Docker Compose.*推荐/ });
  expect(screen.getByLabelText<HTMLSelectElement>("目标工作负载类型").value).toBe("");
  expect(screen.getByLabelText<HTMLSelectElement>("目标模板版本").value).toBe("");
  expect(screen.getByRole("button", { name: "填写新实例" }).hasAttribute("disabled")).toBe(true);
  fireEvent.change(screen.getByLabelText("目标工作负载类型"), { target: { value: "docker_compose" } });
  fireEvent.change(screen.getByLabelText("目标模板版本"), { target: { value: "0" } });
  await click("填写新实例");
  await click("取消");
  expect((await screen.findByLabelText<HTMLSelectElement>("目标工作负载类型")).value).toBe("docker_compose");
  await waitFor(() => expect(screen.getByLabelText<HTMLSelectElement>("目标模板版本").value).toBe("0"));
  await click("取消");
  expect(screen.queryByRole("dialog", { name: "选择初始数据" })).toBeNull();
  await screen.findByRole("button", { name: "从备份新建" });
});

it.each(["failed", "needs_review"])("恢复 %s 时不引导重复部署，核实后更新工作负载状态", async phase => {
  let reconciled = false;
  const api = mockApi(path => {
    if (path.endsWith("/reconcile")) { reconciled = true; return {}; }
    const binding = { backup_id: "record", target_version: 5, restore_mode: "script", phase: reconciled ? "consumed" : phase };
    if (path.endsWith("/restore")) return { ...binding, published: reconciled };
    if (path === "/workloads/instance") return { id: "instance", name: "恢复演练", type: "docker_compose",
      spec_json: {}, initial_backup: binding, remote_touched: true, observed_state: reconciled ? "running" : "unknown",
      start_block_reason: reconciled ? null : "unconfirmed" };
    if (path.includes("/logs")) return { content: "示例" };
    return [];
  });
  render(<WorkloadsPage api={api} selectedId="instance" refresh={0} />);
  await screen.findByText("初始数据与四步恢复状态");
  expect(screen.queryByText(/请重新部署后再/)).toBeNull();
  if (phase === "needs_review") {
    await click("核实恢复现场");
    await click("开始核实");
    await screen.findByText("发布完成");
    await waitFor(() => expect(screen.getByRole("button", { name: "启动" }).hasAttribute("disabled")).toBe(false));
  }
});

it.each([true, false])("首次恢复部署预览校验绑定（匹配=%s）", async matches => {
  const initial = { id: "binding", backup_id: "record", target_version: 5, restore_mode: "extract", extract_subdir: "restored-data", phase: "bound" };
  const api = mockApi(path => {
    if (path === "/servers") return [];
    if (path.endsWith("/restore")) return { ...initial, verification: "pending", awaiting_start: false };
    if (path.endsWith("/deploy-preview")) return {
      template_name: "服务", target_version: 5, synced_version: null, deployed_version: null,
      sync_versions: [5], config_revision: 1, deployed_revision: 0, has_pending_changes: true,
      file_changes: { added: 1, modified: 0, deleted: 0 }, repairs: [], extra_deletions: [], unexpected_overwrites: [], conflicts: [],
      deploy_token: "ticket", ...(matches ? { restore: initial } : {}),
    };
    return { id: "instance", name: "演练实例", slug: "demo", type: "docker_compose", template_name: "服务",
      spec_json: { compose_file: "compose.yaml" }, initial_backup: initial, remote_touched: false };
  });
  render(<WorkloadsPage api={api} selectedId="instance" refresh={0} />);
  await click("预览部署");
  if (matches) {
    await screen.findByText("部署模板文件（不启动）");
    expect(screen.getByRole("button", { name: "确认部署" }).hasAttribute("disabled")).toBe(false);
  } else {
    await screen.findByText(/部署预览与已绑定的备份/);
    expect(screen.queryByRole("button", { name: "确认部署" })).toBeNull();
  }
});

it("已 consumed 的安全解压恢复工作负载后续编辑不受新模板目录同名影响", async () => {
  const writes: unknown[] = [];
  const item = {
    id: "instance", type: "docker_compose", name: "原实例", server_id: "server", slug: "demo", description: "", desired_state: "running",
    template_id: "template", template_name: "服务", spec_json: { compose_file: "compose.yaml" }, env_json: {},
    latest_version: 7, synced_version: 5, deployed_version: 5, config_revision: 1, deployed_revision: 1, has_pending_changes: false,
    remote_touched: true, uninstalled: false, start_block_reason: null, sync_target_version: null, observed_state: "running",
    initial_backup: { id: "binding", phase: "consumed", backup_id: "record", target_version: 5, restore_mode: "extract", extract_subdir: "restored-data" },
  } satisfies ProjectWorkload;
  const api = mockApi((path, options) => {
    if (path === "/servers") return [{ id: "server", name: "目标机" }];
    if (path === "/project-templates") return [{ template_id: "template", template_name: "服务", latest_version: 7 }];
    if (path.endsWith("/versions/7")) return { entries: [{ type: "file", path: "compose.yaml" }, { type: "directory", path: "restored-data" }] };
    if (path === "/workloads/instance") { writes.push(JSON.parse(String(options.body))); return item; }
    return [];
  });
  render(<ProjectEditor api={api} item={item} close={() => {}} saved={() => {}} />);
  await screen.findByRole("option", { name: "compose.yaml" });
  fireEvent.change(screen.getByLabelText("显示名称"), { target: { value: "新名称" } });
  await waitFor(() => expect(screen.getByRole("button", { name: "保存配置" }).hasAttribute("disabled")).toBe(false));
  await click("保存配置");
  await waitFor(() => expect(writes[0]).toMatchObject({ name: "新名称" }));
  expect(writes[0]).not.toHaveProperty("initial_backup");
});

it("按地址恢复操作进度，终态刷新清单且不重发请求", async () => {
  let reads = 0;
  const api = mockApi((path, options) => {
    expect(options.method).toBeUndefined();
    if (path === "/backup-system/status") return v2Active;
    if (path === "/backup-operations/recovered") return { status: "succeeded", kind: "import", result_id: "record" };
    if (path.startsWith("/workload-backups?")) reads++;
    return [];
  });
  render(<BackupsPage api={api} refresh={0} selectedId="records::recovered" />);
  await screen.findByText("查看备份");
  expect(screen.queryByRole("heading", { name: "操作进度" })).toBeNull();
  await waitFor(() => expect(reads).toBe(2));
});

it("备份详情校验文件通过全局 Toast 展示进度与成功结果，不插入正文卡片且完成后刷新并清理地址", async () => {
  let detailReads = 0;
  let eventReads = 0;
  let opReads = 0;
  history.replaceState(null, "", "/#/backups/records:rec-1");
  const api = mockApi((path, options) => {
    if (path === "/backup-system/status") return v2Active;
    if (path === "/workload-backups/rec-1") {
      detailReads++;
      return {
        id: "rec-1", source_kind: "manual", workload_name: "nginx", server_name: "local-root",
        template_id: "tpl-1", template_name: "nginx-website", manifest_digest: "abc",
        status: "available", version: 1, revision: 1, size_bytes: 1024, protected: false,
        source_verified: true, saved_at: "2027-01-01T13:18:00Z",
        verified_at: detailReads > 1 ? "2027-01-02T07:43:00Z" : undefined,
        objects: [],
      };
    }
    if (path.startsWith("/workload-backups/rec-1/events")) {
      eventReads++;
      return eventReads > 1 ? [{ operation_id: "op-verify-1", sequence: 1, kind: "verify", created_at: "2027-01-02T07:43:00Z" }] : [];
    }
    if (path === "/workload-backups/rec-1/verify" && options.method === "POST") {
      return { operation_id: "op-verify-1" };
    }
    if (path === "/backup-operations/op-verify-1") {
      opReads++;
      return opReads === 1
        ? { operation_id: "op-verify-1", kind: "verify", status: "running", stage: "verify", bytes_done: 0 }
        : { operation_id: "op-verify-1", kind: "verify", status: "succeeded", stage: "completed", bytes_done: 0 };
    }
    return [];
  });
  render(<BackupsPage api={api} refresh={0} selectedId="records:rec-1" />);
  await screen.findByRole("heading", { name: "nginx" });
  await click("校验文件");
  await click("开始校验");
  await screen.findByText("校验文件进行中");
  expect(screen.queryByRole("heading", { name: "操作进度" })).toBeNull();
  expect(document.querySelector(".backup-page")?.textContent).not.toContain("操作进度");
  // The successful response arrives on the next 1 s poll, after the default assertion timeout.
  await screen.findByText("校验文件成功", {}, { timeout: 2500 });
  expect(screen.queryByRole("heading", { name: "操作进度" })).toBeNull();
  await waitFor(() => {
    expect(detailReads).toBeGreaterThanOrEqual(2);
    expect(eventReads).toBeGreaterThanOrEqual(2);
    expect(location.hash).toBe("#/backups/records:rec-1");
  });
});

it("备份详情操作失败时弹出红色持久告警 Toast 且不插入正文卡片", async () => {
  const api = mockApi((path, options) => {
    if (path === "/backup-system/status") return v2Active;
    if (path === "/workload-backups/rec-fail") {
      return {
        id: "rec-fail", source_kind: "manual", workload_name: "nginx", server_name: "local-root",
        template_id: "tpl-1", template_name: "nginx-website", manifest_digest: "abc",
        status: "available", version: 1, revision: 1, size_bytes: 1024, protected: false,
        source_verified: true, saved_at: "2027-01-01T13:18:00Z", objects: [],
      };
    }
    if (path.startsWith("/workload-backups/rec-fail/events")) return [];
    if (path === "/workload-backups/rec-fail/verify" && options.method === "POST") {
      return { operation_id: "op-verify-fail" };
    }
    if (path === "/backup-operations/op-verify-fail") {
      return { operation_id: "op-verify-fail", kind: "verify", status: "failed", stage: "verify", reason: "manifest_digest_mismatch", bytes_done: 0 };
    }
    return [];
  });
  render(<BackupsPage api={api} refresh={0} selectedId="records:rec-fail" />);
  await screen.findByRole("heading", { name: "nginx" });
  await click("校验文件");
  await click("开始校验");
  const alert = await screen.findByRole("alert");
  expect(alert.textContent).toContain("校验文件失败");
  expect(alert.textContent).toContain("版本清单摘要与索引不一致");
  expect(alert.textContent).toContain("op-verify-fail");
  expect(screen.queryByRole("heading", { name: "操作进度" })).toBeNull();
});

it("预览展示容量与前置采集证据，隐藏配置和凭据", () => {
  const { container } = render(<PreviewSummary preview={{
    ...preview, expires_at: "", scope: {
      max_bytes: { "": 4096 },
      env_json: { PW: "敏感值" }, private_key: "敏感值", credential: "敏感值", output: "敏感值",
    }, warnings: [{ reason: "reused_prior_evidence", backup_id: "prior-id", saved_at: "2026-01-01T01:00:00Z" }],
  }} />);
  expect(container.textContent).toContain("主库");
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

it("四步恢复展示 systemd_unit、阶段和业务验证（无 MySQL 清理按钮）", async () => {
  const writes: unknown[] = [];
  const api = mockApi((path, options) => {
    if (path.endsWith("/restore")) {
      return {
        id: "restore", backup_id: "bk", target_version: 8, restore_mode: "script",
        systemd_unit: "stackpier-rs-demo.service", phase: "consumed",
        published: true, file_verified: true, verification: writes.length ? "passed" : "unverified",
        checks: writes.length ? ["登录", "数据"] : [], revision: 3,
      };
    }
    if (options.method) { writes.push(JSON.parse(String(options.body))); return {}; }
    return { id: "db", name: "演练", type: "binary", spec_json: {}, initial_backup: { backup_id: "bk", target_version: 8, restore_mode: "script", phase: "consumed" }, remote_touched: true };
  });
  render(<WorkloadsPage api={api} selectedId="db" refresh={0} />);
  await screen.findByText(/stackpier-rs-demo\.service/);
  expect(screen.queryByRole("button", { name: "清理初始化文件" })).toBeNull();
  fireEvent.change(screen.getByLabelText("核验项"), { target: { value: "登录、数据" } });
  await click("验证通过");
  await click("记录结果");
  await screen.findByText(/已记录核验项：登录、数据/);
  expect(writes).toEqual([{ checks: ["登录", "数据"], note: "", passed: true, revision: 3 }]);
});

it("控制台显示失败项、缺失副本与独立通知告警", async () => {
  const api = mockApi(path => {
    if (path === "/backup-system/status") return v2Active;
    if (path.startsWith("/backup-batches?")) {
      return [{ id: "batch", status: "partial", items: [], counts: { succeeded: 2, failed: 1 },
        archives: [{ copies: [{ status: "failed" }] }], notifications: [{ status: "failed" }] }];
    }
    if (path === "/backup-storage") return { primary: { id: "primary", status: "ready", free_bytes: 200, min_free_bytes: 500 }, destinations: [] };
    return [];
  });
  render(<BackupsPage api={api} selectedId="plans" refresh={0} />);
  await screen.findByText(/缺失 1 个副本/);
  await screen.findByText(/1 条通知未送达/);
  await screen.findByText(/主库剩余空间不足/);
});

it("实例加入计划预填当前实例，改选另一台机器时清空实例", async () => {
  const api = mockApi(path => {
    if (path.endsWith("/backup-options")) return { supported: true, deployed_version: 1, config: sampleConfig, script_status: availableStatus };
    if (path === "/backup-plans") return [];
    if (path.startsWith("/workload-backups?")) return [{ id: "old", version: 1, status: "available" }];
    if (path === "/backup-storage") return { destinations: [], webhook_ids: [] };
    if (path === "/workloads") return ["one", "two"].map(id => ({ id, name: "db-" + id, server_id: id, template_id: "mysql", template_name: "MySQL", deployed_version: 1 }));
    return { id: "one", name: "db-one", remote_touched: true, type: "binary", spec_json: {} };
  });
  render(<WorkloadsPage api={api} refresh={0} selectedId="one" />);
  await click("更多操作");
  fireEvent.click(screen.getByRole("menuitem", { name: "备份" }));
  await click("加入计划");
  await click("配置成员");
  await screen.findByRole("option", { name: /db-one/ });
  expect(screen.getByLabelText<HTMLSelectElement>("工作负载").value).toBe("one");
  fireEvent.change(screen.getByLabelText("按服务器选择"), { target: { value: "two" } });
  expect(screen.getByLabelText<HTMLSelectElement>("工作负载").value).toBe("");
});

it("模板备份脚本状态只读展示不可用原因，并在读取失败时结束加载状态", async () => {
  const unavailableApi = mockApi(path => {
    if (path === "/project-templates/tpl-1/backup-config") {
      return {
        config: sampleConfig,
        limits: { max_item_bytes: 1073741824, max_entries: 1000, export_timeout_sec: 3600, fetch_concurrency: 2 },
        versions: [
          { template_id: "tpl-1", template_version: 2, status: "unavailable", has_backup_script: false, has_restore_script: false, reasons: ["manifest_digest_mismatch"] },
        ],
      };
    }
    return {};
  });
  const { unmount } = render(<TemplateBackupDialog api={unavailableApi} refresh={0} selectedId="tpl-1" version={2} close={() => {}} />);
  await screen.findByText(/不可用原因：版本清单摘要与索引不一致/);
  expect(screen.queryByRole("button", { name: "保存配置" })).toBeNull();
  expect(screen.queryByLabelText(/执行用户/)).toBeNull();
  expect(screen.queryByText("正在读取备份配置…")).toBeNull();
  unmount();

  const failingApi = mockApi(() => {
    throw new ApiError(500, "INTERNAL_ERROR", "读取失败");
  });
  render(<TemplateBackupDialog api={failingApi} refresh={0} selectedId="tpl-1" version={2} close={() => {}} />);
  await screen.findByText(/读取失败/);
  expect(screen.queryByText("正在读取备份配置…")).toBeNull();
  expect(screen.getByRole("button", { name: "重新读取" })).toBeTruthy();
});

it("备份计划未保存关闭和离开均须确认，复原后无拦截", async () => {
  const confirm = vi.spyOn(window, "confirm").mockReturnValue(false);
  const close = vi.fn();
  try {
    render(<PlanEditor api={mockApi(() => [])} close={close} saved={vi.fn()} />);
    const name = await screen.findByLabelText("计划名称") as HTMLInputElement;
    const initial = name.value;
    fireEvent.change(name, { target: { value: "暂存计划" } });
    fireEvent.click(screen.getByRole("button", { name: /返回计划/ }));
    fireEvent.keyDown(name, { key: "Escape" });
    expect(confirm).toHaveBeenCalledTimes(2);
    expect(close).not.toHaveBeenCalled();
    expect(window.dispatchEvent(new Event("stackpier:before-navigate", { cancelable: true }))).toBe(false);
    expect(window.dispatchEvent(new Event("beforeunload", { cancelable: true }))).toBe(false);
    expect(name.value).toBe("暂存计划");
    fireEvent.change(name, { target: { value: initial } });
    expect(window.dispatchEvent(new Event("stackpier:before-navigate", { cancelable: true }))).toBe(true);
    fireEvent.click(screen.getByRole("button", { name: "取消" }));
    expect(close).toHaveBeenCalledTimes(1);
  } finally { confirm.mockRestore(); }
});
it("实例整页备份预览保留阻断原因和返回路径，禁止提交被阻断的范围", async () => {
  const writes: string[] = [];
  const api = mockApi((path, options) => {
    if (path.endsWith("/backup-options")) return { supported:true, deployed_version:5 };
    if (path.startsWith("/workload-backups?") || path === "/servers") return [];
    if (path.endsWith("/backup-preview")) return {...preview, blockers:[{message:"存储空间不足"}]};
    if (options.method) writes.push(path);
    return {id:"w",name:"主库",type:"binary",remote_touched:true,deployed_version:5,spec_json:{}};
  });
  render(<WorkloadsPage api={api} refresh={0} selectedId="w"/>);
  fireEvent.click(await screen.findByRole("tab",{name:"备份"}));
  const start = await screen.findByRole<HTMLButtonElement>("button",{name:"立即备份"});
  await waitFor(()=>expect(start.disabled).toBe(false));
  fireEvent.click(start);
  await screen.findByText("存储空间不足");
  expect(screen.getByRole<HTMLButtonElement>("button",{name:"确认备份"}).disabled).toBe(true);
  await click("返回工作负载备份");
  expect(screen.queryByText("存储空间不足")).toBeNull();
  expect(writes).toEqual([]);
});
