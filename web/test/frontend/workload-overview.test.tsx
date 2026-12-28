import { fireEvent, screen, waitFor, within } from "@testing-library/react";
import { render } from "./render-notifications";
import { expect, it, vi } from "vitest";
import { WorkloadsPage } from "../../src/instance-workloads";
import { mockApi } from "./component-api";

const workload = {
  id: "w", name: "网站", slug: "nginx", type: "docker_compose", server_id: "server-id",
  template_name: "web", spec_json: { compose_file: "compose.yaml" }, remote_touched: true,
  observed_state: "running", desired_state: "running", latest_version: 3, synced_version: 2,
  deployed_version: 1, config_revision: 4, deployed_revision: 3, has_pending_changes: true,
  compose_services: [{ service: "web", containers: [{ name: "web-1", state: "running", health: "healthy", exit_code: null }] }],
};

it("separates operation and deployment context and shows real version differences without eagerly reading logs", async () => {
  const requests = vi.fn((path: string) => path === "/servers" ? [{ id: "server-id", name: "生产服务器" }] : workload);
  render(<WorkloadsPage selectedId="w" api={mockApi(requests)} refresh={0} />);
  await screen.findByRole("heading", { name: "网站" });
  expect(await screen.findByRole("link", { name: "生产服务器" })).toBeTruthy();
  expect(screen.getByText("最新登记的版本与完整同步的版本不同。")).toBeTruthy();
  expect(screen.getByText("完整同步的版本与上次成功部署的版本不同。")).toBeTruthy();
  expect(screen.getByText("配置待部署")).toBeTruthy();
  expect(screen.getByRole("button", { name: "预览部署" })).toBeTruthy();
  expect(screen.getByRole("tab", { name: "概览" }).getAttribute("aria-selected")).toBe("true");
  expect(requests.mock.calls.some(([path]) => path.includes("/logs"))).toBe(false);
});

it("loads logs only on demand, recovers failed reads and retains service filter", async () => {
  let failed = true;
  const api = mockApi(path => {
    if (path === "/servers") return [];
    if (path.includes("/logs")) {
      if (failed) { failed = false; throw new Error("读取失败"); }
      return { content: path.endsWith("service=web") ? "web log" : "" };
    }
    return workload;
  });
  render(<WorkloadsPage selectedId="w" api={api} refresh={0} />);
  fireEvent.click(await screen.findByRole("tab", { name: "日志" }));
  await screen.findByText("读取失败");
  fireEvent.click(screen.getByRole("button", { name: "重新读取" }));
  await screen.findByText("暂无日志");
  fireEvent.change(screen.getByLabelText("筛选服务"), { target: { value: "web" } });
  await screen.findByText("web log");
  expect(screen.getByRole("tab", { name: "日志" }).getAttribute("aria-selected")).toBe("true");
});

it("keeps destructive actions in an accessible menu and uses the existing preview", async () => {
  const preview = vi.fn(() => ({ backup_impact: {}, confirm_token: "token" }));
  render(<WorkloadsPage selectedId="w" api={mockApi(path => path.endsWith("/remove-preview") ? preview() : path === "/servers" ? [] : workload)} refresh={0} />);
  const menu = await screen.findByRole("button", { name: "更多操作" });
  expect(screen.queryByRole("menuitem", { name: "卸载" })).toBeNull();
  fireEvent.click(menu);
  fireEvent.keyDown(screen.getByRole("menuitem", { name: "备份" }), { key: "Escape" });
  expect(screen.queryByRole("menuitem", { name: "卸载" })).toBeNull();
  expect(document.activeElement).toBe(menu);
  fireEvent.click(menu);
  fireEvent.click(screen.getByRole("menuitem", { name: "卸载" }));
  const dialog = await screen.findByRole("dialog", { name: "卸载 网站" });
  expect(within(dialog).getByRole("button", { name: "完全卸载" })).toBeTruthy();
  expect(preview).toHaveBeenCalledTimes(1);
  fireEvent.click(within(dialog).getByRole("button", { name: "取消" }));
  await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
});

it.each([
  [3, 3, 3, "登记、同步与部署版本一致"],
  [3, null, 2, "部分版本未知，无法确认全部版本一致。"],
  [null, 2, 1, "部分版本未知，无法确认全部版本一致。"],
])("compares version identity, without treating absent IDs as equal (%s/%s/%s)", async (latest, synced, deployed, message) => {
  render(<WorkloadsPage selectedId="w" refresh={0} api={mockApi(path => path === "/servers" ? [] : {
    ...workload, latest_version: latest, synced_version: synced, deployed_version: deployed, has_pending_changes: false,
  })} />);
  await screen.findByText(message);
  expect(screen.queryByText("配置待部署")).toBeNull();
  if (synced == null || latest == null) expect(screen.queryByText("登记、同步与部署版本一致")).toBeNull();
});

it("does not show cached Compose observations after server offline", async () => {
  render(<WorkloadsPage selectedId="w" refresh={0} api={mockApi(path => path === "/servers" ? [] : {
    ...workload, observed_state: "server_offline",
  })} />);
  await screen.findByText("暂无有效的容器观测");
  expect(screen.queryByText("web-1")).toBeNull();
});

it.each([
  { remote_touched: false, uninstalled: false, server_deleting: false },
  { remote_touched: true, uninstalled: true, server_deleting: false },
])("does not introduce live operations for draft or uninstalled workloads", async (state) => {
  render(<WorkloadsPage selectedId="w" refresh={0} api={mockApi(path => path === "/servers" ? [] : { ...workload, ...state })} />);
  const menu = await screen.findByRole("button", { name: "更多操作" });
  expect(screen.queryByRole("button", { name: "启动" })).toBeNull();
  expect(screen.queryByRole("button", { name: "查看日志" })).toBeNull();
  fireEvent.click(menu);
  expect(screen.queryByRole("menuitem", { name: "备份" })).toBeNull();
  expect(screen.getByRole("menuitem", { name: state.remote_touched ? "卸载" : "删除草稿" })).toBeTruthy();
});

it.each([true, false])("preserves read-only and deleting guards (%s)", async (readOnly) => {
  render(<WorkloadsPage selectedId="w" refresh={0} readOnly={readOnly} api={mockApi(path => path === "/servers" ? [] : {
    ...workload, server_deleting: !readOnly,
  })} />);
  expect((await screen.findByRole<HTMLButtonElement>("button", { name: "预览部署" })).disabled).toBe(true);
  expect(screen.getByRole<HTMLButtonElement>("button", { name: "停止" }).disabled).toBe(true);
  expect(screen.getByRole<HTMLButtonElement>("button", { name: "编辑配置" }).disabled).toBe(true);
  fireEvent.click(screen.getByRole("button", { name: "更多操作" }));
  expect(screen.getByRole<HTMLButtonElement>("menuitem", { name: "卸载" }).disabled).toBe(true);
  expect(screen.getByRole<HTMLButtonElement>("menuitem", { name: "备份" }).disabled).toBe(true);
});

it("lazily reads workload-scoped deployment tasks and backup records with retry and real links", async () => {
  let fail = true;
  const requests = vi.fn((path: string) => {
    if (path === "/servers") return [];
    if (path.startsWith("/tasks?")) return [
      { id: "d", action: "deploy", status: "succeeded", target_version: 3, created_at: "2026-12-27T12:00:00Z" },
      { id: "s", action: "stop", status: "succeeded" },
    ];
    if (path.startsWith("/workload-backups?")) {
      if (fail) { fail = false; throw new Error("暂时不可用"); }
      return [{ id: "bk", version: 3, status: "available", saved_at: "2026-12-27T12:00:00Z" }];
    }
    return workload;
  });
  render(<WorkloadsPage selectedId="w" api={mockApi(requests)} refresh={0} />);
  const overview = await screen.findByRole("tab", { name: "概览" });
  expect(requests.mock.calls.some(([path]) => path.includes("/tasks?") || path.includes("/workload-backups?"))).toBe(false);
  overview.focus();
  fireEvent.keyDown(overview, { key: "ArrowRight" });
  expect(screen.getByRole("tab", { name: "服务与容器" }).getAttribute("aria-selected")).toBe("true");
  fireEvent.keyDown(document.activeElement!, { key: "ArrowRight" });
  expect((await screen.findByRole("link", { name: "查看部署任务" })).getAttribute("href")).toBe("#/tasks/d");
  expect(requests).toHaveBeenCalledWith("/tasks?workload_id=w&limit=20&offset=0", expect.anything());
  expect(screen.getAllByRole("row")).toHaveLength(2);
  fireEvent.click(screen.getByRole("tab", { name: "备份" }));
  await screen.findByText("暂时不可用");
  fireEvent.click(screen.getByRole("button", { name: "重新读取" }));
  const record = await screen.findByRole("link", { name: /v3/ });
  expect(record.getAttribute("href")).toBe("#/backups/records:bk");
  expect(requests).toHaveBeenCalledWith("/workload-backups?workload_id=w&limit=10&offset=0", expect.anything());
});

it("reads only a bounded preview after the user opts in", async () => {
  const requests = vi.fn((path: string) => path === "/servers" ? [] : path.includes("/logs") ? { content: "短日志" } : workload);
  render(<WorkloadsPage api={mockApi(requests)} selectedId="w" refresh={0} />);
  const read = await screen.findByRole("button", { name: "读取近期日志" });
  expect(requests.mock.calls.some(([path]) => path.includes("/logs"))).toBe(false);
  fireEvent.click(read);
  await screen.findByText("短日志");
  expect(requests).toHaveBeenCalledWith("/workloads/w/logs?lines=20", expect.anything());
});
