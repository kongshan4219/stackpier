import { fireEvent, screen, waitFor, within } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { ApiError, type Api } from "../../src/api";
import { ProjectEditor, type ProjectWorkload } from "../../src/instance-editor";
import { WorkloadsPage } from "../../src/instance-workloads";
import { createBackupApi } from "../../src/prototype-backups";
import { ProjectsPage, type Manifest, type Project } from "../../src/projects";
import type { TemplateOperation } from "../../src/template-operation";
import { render } from "./render-notifications";

vi.mock("../../src/code-editor", async () => {
  const React = await import("react");
  return {
    default: React.forwardRef(function MockCodeEditor(
      { source, readOnly, onChange }: { source: { initialValue: string }; readOnly: boolean; onChange: (v: string) => void },
      ref: React.ForwardedRef<unknown>,
    ) {
      const [value, setValue] = React.useState(source.initialValue);
      React.useEffect(() => {
        setValue(source.initialValue);
      }, [source.initialValue]);
      React.useImperativeHandle(ref, () => ({
        focus: () => {},
        openSearch: () => {},
        closeSearch: () => false,
      }));
      return (
        <textarea
          aria-label="文件内容"
          readOnly={readOnly}
          value={value}
          onChange={(e) => {
            setValue(e.target.value);
            onChange(e.target.value);
          }}
        />
      );
    }),
  };
});

afterEach(() => {
  vi.useRealTimers();
  vi.unstubAllGlobals();
  localStorage.clear();
  sessionStorage.clear();
});

const json = (body: object) => ({
  headers: { "Content-Type": "application/json" },
  body: JSON.stringify(body),
});

async function post<T>(api: Api, path: string, body: object = {}) {
  return (await api<T>(path, { method: "POST", ...json(body) })).data;
}

function folder(name: string, children: unknown[]) {
  return {
    name,
    kind: "directory",
    async *values() {
      yield* children;
    },
  };
}

function fileEntry(name: string, value: string) {
  return { name, kind: "file", getFile: async () => new File([value], name) };
}

async function waitForOp(api: Api, opId: string): Promise<TemplateOperation> {
  const running = (await api<TemplateOperation>(`/template-operations/${opId}`)).data;
  expect(["running", "completed", "interrupted"]).toContain(running.status);
  vi.advanceTimersByTime(500);
  return (await api<TemplateOperation>(`/template-operations/${opId}`)).data;
}

it("从模板列表进入工作目录，支持新建、重命名、上传、删除条目及样例导入（含覆盖确认与保留名拒绝）", async () => {
  const api = createBackupApi("normal");

  // Upload flow via UI: reject reserved entry before upload request.
  vi.stubGlobal("showDirectoryPicker", async () =>
    folder("bad-tpl", [fileEntry("compose.yaml", "services: {}\n"), folder(".history", [])]),
  );
  const view = render(<ProjectsPage api={api} refresh={0} />);
  expect(await screen.findByRole("link", { name: "web" })).toBeTruthy();
  expect(screen.getByRole("link", { name: "sandbox-app" })).toBeTruthy();
  expect(screen.getByRole("link", { name: "missing-template" })).toBeTruthy();

  fireEvent.click(screen.getByRole("button", { name: "上传目录" }));
  fireEvent.click(screen.getByRole("button", { name: "选择目录" }));
  expect((await screen.findByRole("alert")).textContent).toContain(".history");
  fireEvent.click(screen.getByRole("button", { name: "取消" }));

  // Valid upload of a brand new template.
  vi.stubGlobal("showDirectoryPicker", async () =>
    folder("demo-upload", [fileEntry("compose.yaml", "services:\n  demo:\n    image: alpine:3.20\n"), folder("empty-sub", [])]),
  );
  fireEvent.click(screen.getByRole("button", { name: "上传目录" }));
  fireEvent.click(screen.getByRole("button", { name: "选择目录" }));
  await screen.findByDisplayValue("demo-upload");
  fireEvent.click(screen.getByRole("button", { name: "检查并上传" }));
  await waitFor(() => expect(screen.getByRole("link", { name: "demo-upload" })).toBeTruthy());

  // Overwrite upload on web (which has unregistered changes) requires explicit confirmation.
  const webPreview = await post<{ blockers: unknown[]; upload_token?: string; requires_overwrite_confirmation: boolean }>(
    api,
    "/project-templates/upload-preview",
    { template_name: "web" },
  );
  expect(webPreview.blockers).toEqual([]);
  expect(webPreview.requires_overwrite_confirmation).toBe(true);
  const unconfirmed = new FormData();
  unconfirmed.append("manifest", JSON.stringify({
    template_name: "web",
    upload_token: webPreview.upload_token,
    entries: [{ path: "compose.yaml", type: "file", file_index: 0 }],
  }));
  unconfirmed.append("file_0", new File(["services: {}\n"], "compose.yaml"));
  await expect(api("/project-templates/upload", { method: "POST", body: unconfirmed })).rejects.toMatchObject({
    status: 409,
    details: { reason: "overwrite_confirmation_required" },
  });

  // Upload missing-template is blocked by directory_missing.
  const missingPreview = await post<{ blockers: { reason: string }[]; upload_token?: string }>(
    api,
    "/project-templates/upload-preview",
    { template_name: "missing-template" },
  );
  expect(missingPreview.blockers[0]?.reason).toBe("directory_missing");
  expect(missingPreview.upload_token).toBeUndefined();

  view.unmount();

  // Working directory CRUD: create, duplicate reject, rename, upload entry, delete.
  const dirView = render(<ProjectsPage api={api} selectedId="sandbox-app" refresh={0} />);
  await screen.findByRole("button", { name: "compose.yaml" });
  await post(api, "/project-templates/sandbox-app/entries", { action: "create", path: "notes.txt", type: "file" });
  await expect(
    post(api, "/project-templates/sandbox-app/entries", { action: "create", path: "notes.txt", type: "file" }),
  ).rejects.toMatchObject({ status: 409, details: { reason: "entry_exists" } });

  const renamePreview = await post<{ entry_token: string }>(api, "/project-templates/sandbox-app/entries", {
    action: "preview",
    path: "notes.txt",
    type: "file",
  });
  await post(api, "/project-templates/sandbox-app/entries", {
    action: "rename",
    path: "notes.txt",
    type: "file",
    entry_token: renamePreview.entry_token,
    new_name: "notes-renamed.txt",
  });
  // Stale token rejected.
  await expect(
    post(api, "/project-templates/sandbox-app/entries", {
      action: "delete",
      path: "notes-renamed.txt",
      type: "file",
      entry_token: renamePreview.entry_token,
    }),
  ).rejects.toMatchObject({ status: 409, details: { reason: "preview_stale" } });

  const entryUpload = new FormData();
  entryUpload.append("manifest", JSON.stringify({ entries: [{ path: "extra.env", type: "file", file_index: 0 }] }));
  entryUpload.append("file_0", new File(["A=1\n"], "extra.env"));
  await api("/project-templates/sandbox-app/entries/upload?parent=config", { method: "POST", body: entryUpload });
  // Duplicate upload rejected without overwrite.
  await expect(api("/project-templates/sandbox-app/entries/upload?parent=config", { method: "POST", body: entryUpload })).rejects.toMatchObject({
    status: 409,
    details: { reason: "entry_exists" },
  });

  const delPreview = await post<{ entry_token: string }>(api, "/project-templates/sandbox-app/entries", {
    action: "preview",
    path: "notes-renamed.txt",
    type: "file",
  });
  await post(api, "/project-templates/sandbox-app/entries", {
    action: "delete",
    path: "notes-renamed.txt",
    type: "file",
    entry_token: delPreview.entry_token,
  });
  const listed = (await api<string[]>("/project-templates/sandbox-app/files")).data;
  expect(listed).toContain("config/extra.env");
  expect(listed).not.toContain("notes-renamed.txt");
  dirView.unmount();
});

it("区分扫描结果：未变化、登记成功与失败（目录缺失、空目录、读取失败）", async () => {
  vi.useFakeTimers({ toFake: ["Date"] });
  const api = createBackupApi("normal");

  // gateway has no unregistered changes -> unchanged
  const gwOp = await post<{ operation_id: string }>(api, "/project-templates/gateway/scan");
  const gwDone = await waitForOp(api, gwOp.operation_id);
  expect(gwDone.counts.unchanged).toBe(1);
  expect(gwDone.items[0]).toMatchObject({ template_name: "gateway", result: "unchanged" });

  // web has unregistered change in config/app.yaml -> registered
  const webBefore = (await api<Project>("/project-templates/web")).data.latest_version!;
  const webOp = await post<{ operation_id: string }>(api, "/project-templates/web/scan");
  const webDone = await waitForOp(api, webOp.operation_id);
  expect(webDone.counts.registered).toBe(1);
  expect(webDone.items[0]).toMatchObject({ template_name: "web", result: "registered" });
  const webAfter = (await api<Project>("/project-templates/web")).data;
  expect(webAfter.latest_version!).toBeGreaterThan(webBefore);
  expect(webAfter.has_updates).toBe(false);

  // missing-template single scan rejected directly with directory_missing
  await expect(post(api, "/project-templates/missing-template/scan")).rejects.toMatchObject({
    status: 409,
    details: { reason: "directory_missing" },
  });

  // empty project scan fails with empty_project
  const preview = await post<{ upload_token: string }>(api, "/project-templates/upload-preview", { template_name: "will-be-empty" });
  const uploadForm = new FormData();
  uploadForm.append("manifest", JSON.stringify({
    template_name: "will-be-empty",
    upload_token: preview.upload_token,
    entries: [{ path: "only.txt", type: "file", file_index: 0 }],
  }));
  uploadForm.append("file_0", new File(["temp"], "only.txt"));
  await api("/project-templates/upload", { method: "POST", body: uploadForm });
  const entryDel = await post<{ entry_token: string }>(api, "/project-templates/will-be-empty/entries", {
    action: "preview",
    path: "only.txt",
    type: "file",
  });
  await post(api, "/project-templates/will-be-empty/entries", {
    action: "delete",
    path: "only.txt",
    type: "file",
    entry_token: entryDel.entry_token,
  });
  const emptyOp = await post<{ operation_id: string }>(api, "/project-templates/will-be-empty/scan");
  const emptyDone = await waitForOp(api, emptyOp.operation_id);
  expect(emptyDone.counts.failed).toBe(1);
  expect(emptyDone.items[0]).toMatchObject({ result: "failed", reason: "empty_project" });

  // read_failed marker file
  await post(api, "/project-templates/report/entries", { action: "create", path: "scan-fail.err", type: "file" });
  const failOp = await post<{ operation_id: string }>(api, "/project-templates/report/scan");
  const failDone = await waitForOp(api, failOp.operation_id);
  expect(failDone.counts.failed).toBe(1);
  expect(failDone.items[0]).toMatchObject({ result: "failed", reason: "read_failed" });

  // scan_all reports registered, unchanged, and failed together
  const allOp = await post<{ operation_id: string }>(api, "/project-templates/scan");
  const allDone = await waitForOp(api, allOp.operation_id);
  expect(allDone.counts.registered).toBeGreaterThanOrEqual(1); // sandbox-app
  expect(allDone.counts.unchanged).toBeGreaterThanOrEqual(2); // web, gateway, ...
  expect(allDone.counts.failed).toBeGreaterThanOrEqual(3); // missing-template, will-be-empty, report
});

it("编辑未扫描时不改变已登记版本；扫描后版本历史、备份脚本状态、实例选择器与部署预览保持一致", async () => {
  vi.useFakeTimers({ toFake: ["Date"] });
  const api = createBackupApi("normal");

  const initialWeb = (await api<Project>("/project-templates/web")).data;
  const v0 = initialWeb.latest_version!;
  expect(initialWeb.has_updates).toBe(true);

  // Save a change and remove backup.sh in working tree WITHOUT scanning.
  const composeFile = (await api<{ path: string; content: string; edit_token: string }>("/project-templates/web/file?path=compose.yaml")).data;
  await api("/project-templates/web/file", {
    method: "PUT",
    ...json({ path: "compose.yaml", content: composeFile.content + "# edited-not-scanned\n", edit_token: composeFile.edit_token }),
  });
  const rmBackup = await post<{ entry_token: string }>(api, "/project-templates/web/entries", {
    action: "preview",
    path: "backup.sh",
    type: "file",
  });
  await post(api, "/project-templates/web/entries", {
    action: "delete",
    path: "backup.sh",
    type: "file",
    entry_token: rmBackup.entry_token,
  });

  // Registered version, manifest, backup script status, workload selector & deploy preview are unchanged!
  expect((await api<Project>("/project-templates/web")).data.latest_version).toBe(v0);
  const manifestBefore = (await api<Manifest>(`/project-templates/web/versions/${v0}`)).data;
  expect(manifestBefore.entries.some((e) => e.path === "backup.sh")).toBe(true);
  const backupCfgBefore = (await api<{ versions: { template_version: number; status: string; has_backup_script: boolean }[] }>(
    "/project-templates/web/backup-config",
  )).data;
  expect(backupCfgBefore.versions.find((v) => v.template_version === v0)).toMatchObject({
    status: "available",
    has_backup_script: true,
  });
  const previewBefore = await post<{ target_version: number; file_changes: { added: number; modified: number; deleted: number } }>(
    api,
    "/workloads/web/deploy-preview",
  );
  expect(previewBefore.target_version).toBe(v0);
  expect(previewBefore.file_changes).toEqual({ added: 0, modified: 0, deleted: 0 });

  // Verify workload backup-options for web (has backup.sh) vs report (no backup.sh).
  expect((await api<{ supported: boolean }>("/workloads/web/backup-options")).data.supported).toBe(true);
  expect((await api<{ supported: boolean; reason?: string }>("/workloads/report/backup-options")).data).toMatchObject({
    supported: false,
    reason: "script_missing",
  });

  // Scan web -> registers a new version where backup.sh is deleted and compose.yaml is modified.
  const scanOp = await post<{ operation_id: string }>(api, "/project-templates/web/scan");
  const done = await waitForOp(api, scanOp.operation_id);
  expect(done.items[0]).toMatchObject({ template_name: "web", result: "registered" });
  const v1 = (await api<Project>("/project-templates/web")).data.latest_version!;
  expect(v1).toBeGreaterThan(v0);

  // Version history, backup config, workload editor selector, and deploy preview all point to v1.
  const versions = (await api<{ version: number; state: string }[]>("/project-templates/web/versions")).data;
  expect(versions[0].version).toBe(v1);
  const manifestAfter = (await api<Manifest>(`/project-templates/web/versions/${v1}`)).data;
  expect(manifestAfter.entries.some((e) => e.path === "backup.sh")).toBe(false);
  const backupCfgAfter = (await api<{ versions: { template_version: number; status: string; reasons?: string[] }[] }>(
    "/project-templates/web/backup-config",
  )).data;
  expect(backupCfgAfter.versions.find((v) => v.template_version === v1)).toMatchObject({
    status: "unavailable",
    reasons: ["script_missing"],
  });
  const previewAfter = await post<{ target_version: number; file_changes: { added: number; modified: number; deleted: number } }>(
    api,
    "/workloads/web/deploy-preview",
  );
  expect(previewAfter.target_version).toBe(v1);
  expect(previewAfter.file_changes.modified).toBeGreaterThanOrEqual(1);
  expect(previewAfter.file_changes.deleted).toBe(1);

  // Instance editor selector reflects v1 and shows missing-template disabled.
  const editorView = render(<ProjectEditor api={api} close={vi.fn()} saved={vi.fn()} />);
  expect(await screen.findByRole("option", { name: new RegExp(`web · ${v1}`) })).toBeTruthy();
  const missingOption = screen.getByRole<HTMLOptionElement>("option", { name: /missing-template · 目录缺失/ });
  expect(missingOption.disabled).toBe(true);
  editorView.unmount();

  // Rename web template -> propagates to workload detail and keeps template_id stable.
  await api<Project>("/project-templates/web", { method: "PATCH", ...json({ template_name: "web-renamed" }) });
  expect((await api<ProjectWorkload>("/workloads/web")).data).toMatchObject({
    template_id: "web",
    template_name: "web-renamed",
  });
  const wlView = render(<WorkloadsPage api={api} selectedId="web" refresh={0} />);
  expect(await screen.findByRole("link", { name: "web-renamed" })).toBeTruthy();
  wlView.unmount();
});

it("覆盖未保存草稿、版本冲突、目录缺失、删除确认与引用保护及历史版本清理", async () => {
  vi.useFakeTimers({ toFake: ["Date"] });
  const api = createBackupApi("normal");

  // 1. Version conflict on conflict.conf, keeping draft, then reload & save succeeds.
  const confirmSpy = vi.spyOn(window, "confirm").mockReturnValue(false);
  const editorView = render(<ProjectsPage api={api} selectedId="web" refresh={0} />);
  fireEvent.click(await screen.findByRole("button", { name: "conflict.conf" }));
  const textbox = await screen.findByLabelText("文件内容");
  fireEvent.change(textbox, { target: { value: "worker_connections 2048;\n" } });

  // Unsaved draft guard blocks closing editor when confirm returns false.
  fireEvent.click(screen.getByRole("button", { name: "完成" }));
  expect(confirmSpy).toHaveBeenCalled();
  expect(screen.getByLabelText("文件内容")).toBeTruthy();

  fireEvent.click(screen.getByRole("button", { name: "保存文件" }));
  expect((await screen.findByRole("alert")).textContent).toContain("重新读取");

  // Allow discard and reload to get external update + fresh edit_token.
  confirmSpy.mockReturnValue(true);
  fireEvent.click(screen.getByRole("button", { name: "重新读取" }));
  await waitFor(() => expect((screen.getByLabelText("文件内容") as HTMLTextAreaElement).value).toContain("external prototype update"));
  fireEvent.change(screen.getByLabelText("文件内容"), { target: { value: "worker_connections 4096;\n" } });
  fireEvent.click(screen.getByRole("button", { name: "保存文件" }));
  expect(await screen.findByText(/已保存到工作目录/)).toBeTruthy();
  fireEvent.click(screen.getByRole("button", { name: "完成" }));
  editorView.unmount();

  // 2. Reference protection: web cannot be deleted while referenced by workload.
  const webDel = await post<{ blockers: { reason: string }[]; delete_token?: string; workloads: { id: string }[] }>(
    api,
    "/project-templates/web/delete-preview",
  );
  expect(webDel.blockers[0]?.reason).toBe("template_in_use");
  expect(webDel.workloads.some((w) => w.id === "web")).toBe(true);
  expect(webDel.delete_token).toBeUndefined();

  // 3. Delete confirmation on missing-template (index-only deletion).
  const missingDel = await post<{ directory_missing: boolean; delete_token?: string; storage_path: string }>(
    api,
    "/project-templates/missing-template/delete-preview",
  );
  expect(missingDel.directory_missing).toBe(true);
  expect(missingDel.storage_path).toContain("/opt/stackpier-prototype/templates/missing-template");
  expect(missingDel.delete_token).toBeTruthy();
  await expect(
    api("/project-templates/missing-template", {
      method: "DELETE",
      ...json({ confirm_template_name: "wrong-name", delete_token: missingDel.delete_token }),
    }),
  ).rejects.toMatchObject({ status: 400, details: { reason: "name_mismatch" } });
  const deleted = (await api<{ deleted: boolean }>("/project-templates/missing-template", {
    method: "DELETE",
    ...json({ confirm_template_name: "missing-template", delete_token: missingDel.delete_token }),
  })).data;
  expect(deleted.deleted).toBe(true);
  expect((await api<Project[]>("/project-templates")).data.some((t) => t.template_name === "missing-template")).toBe(false);

  // 4. Delete confirmation via UI for unreferenced sandbox-app.
  const listView = render(<ProjectsPage api={api} refresh={0} />);
  fireEvent.click(await screen.findByRole("button", { name: "删除模板 sandbox-app" }));
  const dialog = within(await screen.findByRole("dialog", { name: "删除项目模板" }));
  const confirmBtn = dialog.getByRole<HTMLButtonElement>("button", { name: "确认删除" });
  expect(confirmBtn.disabled).toBe(true);
  fireEvent.change(dialog.getByRole("textbox"), { target: { value: "sandbox-app" } });
  expect(confirmBtn.disabled).toBe(false);
  fireEvent.click(confirmBtn);
  await waitFor(() => expect(screen.queryByRole("link", { name: "sandbox-app" })).toBeNull());
  listView.unmount();

  // 5. History cleanup prunes versions older than earliest deployed version on web.
  const cleanupPreview = await post<{ confirm_token?: string; requires_confirmation: boolean }>(
    api,
    "/project-templates/web/cleanup-preview",
  );
  expect(cleanupPreview.confirm_token).toBeTruthy();
  const cleanupOp = await post<{ operation_id: string }>(api, "/project-templates/web/cleanup", {
    confirm_token: cleanupPreview.confirm_token,
  });
  const cleanupDone = await waitForOp(api, cleanupOp.operation_id);
  expect(cleanupDone.status).toBe("completed");
  expect(cleanupDone.items[0]?.result).toBe("cleaned");
  const webVersions = (await api<{ version: number; state: string }[]>("/project-templates/web/versions")).data;
  expect(webVersions[1].state).toBe("pruned");
});

it("重建场景恢复初始样例，empty/readonly/error 场景及未模拟写操作严格隔离且零真实网络请求", async () => {
  const fetchSpy = vi.fn();
  vi.stubGlobal("fetch", fetchSpy);

  const first = createBackupApi("normal");
  await apiRename(first);
  expect((await first<Project>("/project-templates/web")).data.template_name).toBe("web-temp");

  // Re-creating the scenario resets all in-memory mutations.
  const fresh = createBackupApi("normal");
  expect((await fresh<Project>("/project-templates/web")).data.template_name).toBe("web");

  // Empty, error, readonly scenes.
  expect((await createBackupApi("empty")<Project[]>("/project-templates")).data).toEqual([]);
  await expect(createBackupApi("error")("/project-templates")).rejects.toMatchObject({ status: 503 });
  await expect(createBackupApi("error")("/template-operations/op-1")).rejects.toMatchObject({ status: 503 });
  await expect(createBackupApi("readonly")("/project-templates/web/scan", { method: "POST" })).rejects.toMatchObject({
    status: 403,
    code: "READ_ONLY",
  });

  // Unsimulated writes return 501 NOT_SIMULATED and never fall back to real API.
  for (const [path, method] of [
    ["/project-templates", "POST"],
    ["/project-templates/web/backup-config", "PUT"],
    ["/template-operations/tpl-op-1", "DELETE"],
  ] as const) {
    await expect(fresh(path, { method })).rejects.toMatchObject({ status: 501, code: "NOT_SIMULATED" });
  }

  const missing = await fresh("/project-templates/no-such-tpl").catch((e: unknown) => e);
  expect(missing).toBeInstanceOf(ApiError);
  expect(missing).toMatchObject({ status: 404, code: "NOT_FOUND" });
  expect(fetchSpy).not.toHaveBeenCalled();
});

async function apiRename(api: Api) {
  await api("/project-templates/web", { method: "PATCH", ...json({ template_name: "web-temp" }) });
}
