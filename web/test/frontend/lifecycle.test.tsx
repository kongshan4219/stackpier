import { fireEvent, screen, waitFor } from "@testing-library/react";
import { render } from "./render-notifications";
import { afterEach, expect, it, vi } from "vitest";
import { ApiError } from "../../src/api";
import { ProjectsPage } from "../../src/projects";
import { DeletionPanel } from "../../src/server-deletion";
import type { Server } from "../../src/types";
import { mockApi } from "./component-api";

afterEach(() => { sessionStorage.clear(); localStorage.clear(); });

const server = { id: "a", name: "edge", host: "test.example", port: 22 } as Server;
const props = { server, id: server.id, setDeleting: vi.fn(), setGone: vi.fn(), disabled: false, reload: vi.fn() };
const preview = { ...server, delete_token: "token", workloads: [], template_names: ["demo"], blockers: [],
  active_tasks: [], data_to_delete: ["凭据"], retained_resources: ["Docker 卷", "外部挂载"] };

it("requires a fresh exact name and explicit destroyed declaration on each preview", async () => {
  const calls: unknown[] = [];
  const api = mockApi((path, options) => {
    if (path.endsWith("/delete-preview")) return preview;
    if (options.method === "DELETE") {
      calls.push(JSON.parse(String(options.body)));
      return { operation_id: "op" };
    }
    return { status: "succeeded", result: "records_only" };
  });
  render(<DeletionPanel {...props} api={api} />);
  const open = () => fireEvent.click(screen.getByRole("button", { name: "彻底删除" }));
  open();
  fireEvent.click(await screen.findByRole("checkbox"));
  fireEvent.click(screen.getByRole("button", { name: "取消" }));
  open();
  const check = await screen.findByRole<HTMLInputElement>("checkbox");
  expect(check.checked).toBe(false);
  const confirm = screen.getByRole<HTMLButtonElement>("button", { name: "确认彻底删除" });
  const field = screen.getByRole("textbox");
  fireEvent.change(field, { target: { value: "edge " } });
  expect(confirm.disabled).toBe(true);
  fireEvent.change(field, { target: { value: "edge" } });
  fireEvent.click(check);
  fireEvent.click(confirm);
  await screen.findByText("仅清除了管理机记录，未执行远端卸载。");
  expect(calls).toEqual([{ confirm_server_name: "edge", delete_token: "token", confirm_original_server_destroyed: true }]);
});

it("requires separate confirmation before abandoning an unretrieved backup on a destroyed host", async () => {
  const writes: unknown[] = [];
  const api = mockApi((path, options) => {
    if (path.endsWith("/delete-preview")) return { ...preview, backup_impact: {
      retained_backups: 2, plan_ids: ["plan"], claims: [{ workload_id: "db", operation_id: "attempt", reason: "result_unknown" }],
    } };
    if (options.method === "DELETE") { writes.push(JSON.parse(String(options.body))); return { operation_id: "op" }; }
    return { status: "succeeded", result: "records_only" };
  });
  render(<DeletionPanel {...props} api={api} />);
  fireEvent.click(screen.getByRole("button", { name: "彻底删除" }));
  fireEvent.change(await screen.findByRole("textbox"), { target: { value: "edge" } });
  const confirm = screen.getByRole<HTMLButtonElement>("button", { name: "确认彻底删除" });
  expect(confirm.disabled).toBe(true);
  const destroyed = screen.getByRole("checkbox", { name: /原服务器已销毁/ });
  fireEvent.click(destroyed);
  expect(confirm.disabled).toBe(true);
  fireEvent.click(screen.getByRole("checkbox", { name: /放弃/ }));
  fireEvent.click(destroyed);
  fireEvent.click(destroyed);
  expect(confirm.disabled).toBe(true);
  fireEvent.click(screen.getByRole("checkbox", { name: /放弃/ }));
  fireEvent.click(confirm);
  await screen.findByText("仅清除了管理机记录，未执行远端卸载。");
  expect(writes).toEqual([expect.objectContaining({ confirm_abandon_backups: true, confirm_original_server_destroyed: true })]);
});

it("disables both deletion paths when the server is busy", async () => {
  const calls: string[] = [];
  const api = mockApi(path => {
    calls.push(path);
    return { ...preview, delete_token: undefined, blockers: [{ reason: "server_busy", message: "服务器正在执行其他操作" }] };
  });
  render(<DeletionPanel {...props} api={api} />);
  fireEvent.click(screen.getByRole("button", { name: "彻底删除" }));
  await screen.findByText("服务器正在执行其他操作");
  fireEvent.change(screen.getByRole("textbox"), { target: { value: "edge" } });
  const confirm = screen.getByRole<HTMLButtonElement>("button", { name: "确认彻底删除" });
  expect(confirm.disabled).toBe(true);
  fireEvent.click(screen.getByRole("checkbox"));
  expect(confirm.disabled).toBe(true);
  expect(calls).toEqual(["/servers/a/delete-preview"]);
});

it("discards a stale deletion preview and requires a new name and declaration without replay", async () => {
  const calls: string[] = [];
  const api = mockApi((path, options) => {
    calls.push(options.method + " " + path);
    if (path.endsWith("/delete-preview")) return preview;
    throw new ApiError(409, "CONFLICT", "服务器删除范围已变化，请重新预览", { reason: "preview_stale", action: "preview_again" });
  });
  render(<DeletionPanel {...props} api={api} />);
  const open = () => fireEvent.click(screen.getByRole("button", { name: "彻底删除" }));
  open();
  fireEvent.change(await screen.findByRole("textbox"), { target: { value: "edge" } });
  fireEvent.click(screen.getByRole("checkbox"));
  fireEvent.click(screen.getByRole("button", { name: "确认彻底删除" }));
  await screen.findByText(/服务器删除范围已变化/);
  expect(screen.queryByRole("dialog")).toBeNull();
  open();
  expect((await screen.findByRole<HTMLInputElement>("textbox")).value).toBe("");
  expect(screen.getByRole<HTMLInputElement>("checkbox").checked).toBe(false);
  expect(calls).toEqual(["POST /servers/a/delete-preview", "DELETE /servers/a", "POST /servers/a/delete-preview"]);
});

it.each(["same", "replaced", "offline"])("checks the original ID when the receipt expires (%s)", async state => {
  sessionStorage.setItem("stackpier.delete.a", "op");
  const calls: string[] = [];
  const api = mockApi((path, options) => {
    calls.push(options.method ?? "GET");
    if (path === "/server-deletions/op") throw new ApiError(404, "NOT_FOUND", "expired");
    if (path !== "/servers" || state === "offline") throw new Error("offline");
    return state === "same" ? [server] : [{ ...server, id: "new" }];
  });
  render(<DeletionPanel {...props} api={api} />);
  await screen.findByText(state === "same" ? /原服务器记录仍在/ : state === "replaced" ? /原服务器记录已不存在/ : /删除结果待核实/);
  expect(calls).toEqual(["GET", "GET"]);
});

it("reopens interrupted cleanup at the original progress without resubmitting", async () => {
  const requests: string[] = [];
  const api = mockApi((path, options) => {
    if (path === "/project-templates") return [{ template_name: "demo", latest_version: 4, deployment_relations_verified: true }];
    if (path.endsWith("/cleanup-preview")) { requests.push(path); return { requires_confirmation: false }; }
    if (options.method === "POST") { requests.push(path); return { operation_id: "cleanup" }; }
    if (path !== "/template-operations/cleanup") throw Error("unexpected request");
    return { kind: "cleanup", template_name: "demo", cleanup_before_version: 4, status: "interrupted", total: 3, processed: 1,
      items: [{ version: 1, result: "cleaned" }, { version: 2, result: "incomplete" }, { version: 3, result: "not_started" }] };
  });
  const first = render(<ProjectsPage api={api} refresh={0} />);
  fireEvent.click(await screen.findByRole("button", { name: "清理历史版本" }));
  await screen.findByText(/已中断.*1\/3/);
  first.unmount();
  render(<ProjectsPage api={api} refresh={0} />);
  await waitFor(() => expect(screen.getByText(/2 · 清理未完成/)).toBeTruthy());
  fireEvent.click(screen.getByRole("button", { name: "关闭此结果" }));
  expect(screen.queryByText(/2 · 清理未完成/)).toBeNull();
  expect(requests).toEqual(["/project-templates/demo/cleanup-preview", "/project-templates/demo/cleanup"]);
});

it("模板历史清理需显示原版本依赖并按当前预览确认", async () => {
  const requests: object[] = [];
  const api = mockApi((path, options) => {
    if (path === "/project-templates") return [{ template_name: "demo", latest_version: 4, deployment_relations_verified: true }];
    if (path.endsWith("/cleanup-preview")) return { requires_confirmation: true, confirm_token: "scope", backup_impact: { original_version_dependencies: 2 } };
    if (path.endsWith("/cleanup")) { requests.push(JSON.parse(String(options.body))); return { operation_id: "id" }; }
    return { kind: "cleanup", template_name: "demo", status: "completed", total: 0, processed: 0, items: [] };
  });
  render(<ProjectsPage api={api} refresh={0} />);
  fireEvent.click(await screen.findByRole("button", { name: "清理历史版本" }));
  await screen.findByText(/2 份备份依赖原模板版本/);
  expect(requests).toHaveLength(0);
  fireEvent.click(screen.getByRole("button", { name: "确认清理" }));
  await screen.findByText(/清理完成/);
  expect(requests).toEqual([{ confirm_token: "scope" }]);
});

it("clears only the selected cleanup result while recovering a previous operation", async () => {
  localStorage.setItem("stackpier.template-operation", "older");
  localStorage.setItem("stackpier.template-operation:newer", "newer");
  const reads: string[] = [];
  const api = mockApi(path => {
    if (path === "/project-templates") return [];
    const id = path.split("/").at(-1)!;
    reads.push(id);
    return { kind: "cleanup", template_name: id, status: "interrupted", total: 1, processed: 0, items: [] };
  });
  const page = render(<ProjectsPage api={api} refresh={0} />);
  await screen.findByText(/newer · 已中断/);
  await screen.findByText(/older · 已中断/);
  fireEvent.click(screen.getAllByRole("button", { name: "关闭此结果" })[0]);
  expect(screen.queryByText(/older · 已中断/)).toBeNull();
  page.unmount();
  reads.length = 0;
  render(<ProjectsPage api={api} refresh={0} />);
  await screen.findByText(/newer · 已中断/);
  expect(reads).toEqual(["newer"]);
});
