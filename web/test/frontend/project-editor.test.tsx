import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { ApiError } from "../../src/api";
import { ProjectEditor, type ProjectWorkload } from "../../src/instance-editor";
import { ProjectsPage } from "../../src/projects";
import { deferred, mockApi } from "./component-api";

afterEach(() => { vi.restoreAllMocks(); localStorage.clear(); });
const editor = { saved: vi.fn(), close: vi.fn() };
const pending = { kind: "scan", status: "running", processed: 0, total: 1,
  counts: { registered: 0, unchanged: 0, skipped: 0, failed: 0 }, items: [{ template_name: "demo", result: "running" }] };
const complete = { ...pending, status: "completed", processed: 1,
  counts: { ...pending.counts, registered: 1 }, items: [{ template_name: "demo", result: "registered" }] };

it.each(["form", "templates"])("resumes a scan started in the editor on reopening the %s", async page => {
  let done = false;
  const requests: string[] = [];
  const signals: (AbortSignal | null | undefined)[] = [];
  const api = mockApi((path, options) => {
    if (path === "/servers") return [];
    if (path === "/project-templates") return [{ template_name: "demo", latest_version: done ? 2 : null }];
    requests.push((options.method ?? "GET") + " " + path);
    if (path.endsWith("/scan")) return { operation_id: "op-1" };
    if (path !== "/template-operations/op-1") throw Error(path);
    signals.push(options.signal);
    return done ? complete : pending;
  });
  const first = render(<ProjectEditor {...editor} api={api} />);
  fireEvent.click(await screen.findByText("立即扫描 · demo"));
  await waitFor(() => expect(signals).toHaveLength(1));
  first.unmount();
  expect(signals[0]?.aborted).toBe(true);
  done = true;
  render(page === "form" ? <ProjectEditor {...editor} api={api} /> : <ProjectsPage api={api} refresh={0} />);
  await screen.findByText(/扫描结束.*1\/1/);
  expect(requests).toEqual(["POST /project-templates/demo/scan", "GET /template-operations/op-1", "GET /template-operations/op-1"]);
  if (page === "form") {
    expect((screen.getByLabelText("项目模板") as HTMLSelectElement).value).toBe("");
    expect(screen.getByRole<HTMLOptionElement>("option", { name: /demo · 2/ }).disabled).toBe(false);
  }
});

it.each(["editor", "templates"])("recovers both %s scans across tabs and retires results independently", async source => {
  const posts: string[] = [];
  const reads: string[] = [];
  let reopen = false;
  const api = mockApi((path, options) => {
    if (path === "/servers") return [];
    if (path === "/project-templates") return [{ template_name: "demo", latest_version: null }];
    if (options.method === "POST") {
      posts.push(path);
      return { operation_id: "scan-" + posts.length };
    }
    const id = path.split("/").at(-1)!;
    reads.push(id);
    if (!reopen) return pending;
    if (id === "scan-1" && reads.length <= 4) throw Error("offline");
    return { ...complete, items: [{ template_name: id, result: "registered" }] };
  });
  const tab = () => render(source === "editor" ? <ProjectEditor {...editor} api={api} /> : <ProjectsPage api={api} refresh={0} />);
  const a = tab(), b = tab();
  const label = source === "editor" ? "立即扫描 · demo" : "扫描全部";
  await waitFor(() => expect(screen.getAllByText(label)).toHaveLength(2));
  const buttons = screen.getAllByText(label);
  fireEvent.click(buttons[0]);
  await waitFor(() => expect(reads).toEqual(["scan-1"]));
  fireEvent.click(buttons[1]);
  await waitFor(() => expect(reads).toEqual(["scan-1", "scan-2"]));
  a.unmount(); b.unmount();
  reopen = true;
  const first = tab();
  await screen.findByText(/scan-2 · 已登记/);
  expect(reads.slice(2).sort()).toEqual(["scan-1", "scan-2"]);
  await screen.findByText("重新查询进度");
  first.unmount();
  const second = tab();
  await screen.findByText(/scan-1 · 已登记/);
  second.unmount();
  tab();
  expect(reads.slice(4)).toEqual(["scan-1"]);
  expect(posts).toHaveLength(2);
});

it("retries only the progress read when browser storage is unavailable and releases a missing operation", async () => {
  vi.spyOn(Storage.prototype, "setItem").mockImplementation(() => { throw new Error("storage unavailable"); });
  const requests: string[] = [];
  const api = mockApi((path, options) => {
    if (path === "/servers") return [];
    if (path === "/project-templates") return [{ template_name: "demo", latest_version: null }];
    requests.push((options.method ?? "GET") + " " + path);
    if (path.endsWith("/scan")) return { operation_id: "op-4" };
    if (requests.length === 2) throw new Error("offline");
    throw new ApiError(404, "NOT_FOUND", "操作不存在");
  });
  render(<ProjectEditor {...editor} api={api} />);
  const scan = await screen.findByRole<HTMLButtonElement>("button", { name: "立即扫描 · demo" });
  fireEvent.click(scan);
  const retry = await screen.findByRole("button", { name: "重新查询进度" });
  expect(scan.disabled).toBe(true);
  fireEvent.click(retry);
  await waitFor(() => expect(scan.disabled).toBe(false));
  expect(screen.queryByText("重新查询进度")).toBeNull();
  expect(requests).toEqual(["POST /project-templates/demo/scan", "GET /template-operations/op-4", "GET /template-operations/op-4"]);
});

it("keeps form scans and cleanup separate until the progress is visible", async () => {
  const reads: string[] = [];
  const api = mockApi((path, options) => {
    if (path === "/servers" || path.endsWith("/versions")) return [];
    if (path === "/project-templates") return [{ template_name: "old", latest_version: 3 }, { template_name: "demo", latest_version: null }];
    if (path.endsWith("/cleanup-preview")) return { requires_confirmation: false };
    if (options.method === "POST") return { operation_id: path.endsWith("/cleanup") ? "cleanup" : "editor" };
    reads.push(path);
    if (path.endsWith("/cleanup")) return { kind: "cleanup", status: "interrupted", template_name: "old",
      processed: 1, total: 2, items: [{ version: 1, result: "cleaned" }] };
    return reads.length === 2 ? pending : complete;
  });
  const list = render(<ProjectsPage api={api} refresh={0} />);
  fireEvent.click((await screen.findAllByText("清理历史版本"))[0]);
  await screen.findByText(/已中断.*1\/2/);
  list.unmount();
  const form = render(<ProjectEditor {...editor} api={api} />);
  fireEvent.click(await screen.findByText("立即扫描 · demo"));
  await screen.findByText(/扫描中.*0\/1/);
  form.unmount();
  const history = render(<ProjectsPage api={api} refresh={0} selectedId="old" versions />);
  await screen.findByText("尚未登记版本");
  expect(reads).toEqual(["/template-operations/cleanup", "/template-operations/editor"]);
  history.rerender(<ProjectsPage api={api} refresh={0} />);
  await screen.findByText(/已中断.*1\/2/);
  await screen.findByText(/扫描结束.*1\/1/);
  expect(reads.slice(2).sort()).toEqual(["/template-operations/cleanup", "/template-operations/editor"]);
});

it("disables only templates with active scans restored from forms", async () => {
  for (const id of ["one", "two", "three"]) localStorage.setItem("stackpier.template-operation.editor:" + id, id);
  const api = mockApi(path => {
    if (path === "/project-templates") return ["one", "two", "three"].map(template_name => ({ template_name }));
    const name = path.split("/").at(-1)!;
    const done = name === "three";
    return { ...(done ? complete : pending), items: [{ template_name: name, result: done ? "registered" : "running" }] };
  });
  render(<ProjectsPage api={api} refresh={0} />);
  await screen.findByText(/three · 已登记/);
  await waitFor(() => expect(screen.getAllByRole<HTMLButtonElement>("button", { name: "立即扫描" })
    .map(button => button.disabled)).toEqual([true, true, false]));
});

it("stops polling on interruption and shows the original reason on reopening", async () => {
  const receipt = deferred<unknown>();
  const post = vi.fn(() => ({ operation_id: "op-2" }));
  const api = mockApi((path, options) => {
    if (path === "/servers") return [];
    if (path === "/project-templates") return [{ template_name: "demo", latest_version: null }];
    if (options.method === "POST") return post();
    return receipt.promise;
  });
  const first = render(<ProjectEditor {...editor} api={api} />);
  fireEvent.click(await screen.findByText("立即扫描 · demo"));
  await waitFor(() => expect(post).toHaveBeenCalledOnce());
  first.unmount();
  receipt.resolve({ ...pending, status: "interrupted", reason: "manager_restarted", items: [{ template_name: "demo", result: "interrupted" }] });
  render(<ProjectEditor {...editor} api={api} />);
  await screen.findByText(/已中断.*管理机已重启/);
  expect(post).toHaveBeenCalledOnce();
});

const entries = [
  { path: "ops", type: "directory" }, { path: "ops/bin", type: "directory" },
  { path: "ops/bin/server", type: "file" }, { path: "ops/bin/worker", type: "file" },
  { path: "ops/compose.prod.yaml", type: "file" }, { path: "custom", type: "file" },
  { path: "empty", type: "directory" },
];
const change = (label: string, value: string) => fireEvent.change(screen.getByLabelText(label), { target: { value } });
const value = (label: string) => (screen.getByLabelText(label) as HTMLSelectElement).value;
const click = (name: string) => fireEvent.click(screen.getByRole("button", { name }));

it.each(["binary", "systemd_service", "systemd_timer", "docker_compose"] as const)(
  "keeps explicitly re-entered variables when changing a %s draft's template", async type => {
    const old = { working_dir: "ops", run_user: "worker" };
    const programs: Record<typeof type, ProjectWorkload["spec_json"]> = {
      binary: { ...old, executable: "ops/bin/server", args: ["old"], restart_policy: "always" },
      systemd_service: { ...old, exec_start: "/bin/true", restart_policy: "always" },
      systemd_timer: { ...old, exec_start: "/bin/true", schedule_type: "cron", schedule: "0 8 * * *", persistent: false },
      docker_compose: { compose_file: "ops/compose.prod.yaml" },
    };
    const item: ProjectWorkload = {
      type, id: "w", server_id: "s", slug: "slug", name: "App", description: "initial", template_name: "one", template_id: "id-one",
      spec_json: programs[type], env_json: { MODE: "local" }, desired_state: type === "systemd_timer" ? "disabled" : "stopped",
      latest_version: 1, synced_version: null, deployed_version: null, config_revision: 1, deployed_revision: 0,
      has_pending_changes: true, remote_touched: false, uninstalled: false, start_block_reason: null,
      sync_target_version: null, observed_state: "unknown",
    };
    const writes: unknown[] = [];
    const api = mockApi((path, options) => {
      if (path === "/servers") return [{ id: "s", name: "server" }];
      if (path === "/project-templates") return ["one", "two"].map(template_name => ({ template_name, template_id: "id-" + template_name, latest_version: 1 }));
      if (path.endsWith("/versions/1")) return { entries };
      if (path === "/workloads/w" && options.method === "PATCH") {
        writes.push(JSON.parse(String(options.body)));
        return item;
      }
      throw Error(path);
    });
    render(<ProjectEditor {...editor} item={item} api={api} />);
    await screen.findByLabelText("搜索相对路径");
    change("备注", "edited");
    change("项目模板", "id-two");
    click("取消更换");
    expect([value("项目模板"), value("变量名"), value("变量值")]).toEqual(["id-one", "MODE", "local"]);
    change("项目模板", "id-two");
    click("确认更换");
    await screen.findByLabelText("搜索相对路径");
    expect(screen.queryByLabelText("变量名")).toBeNull();
    expect([value("备注"), value("期望状态")]).toEqual(["edited", item.desired_state]);
    if (type !== "docker_compose") expect([value("运行用户"), value("工作目录")]).toEqual(["", "."]);
    if (type === "binary") {
      expect(screen.queryByLabelText("参数 1")).toBeNull();
      change("程序文件", "custom");
    } else if (type === "docker_compose") {
      click("展开目录 ops");
      change("Compose 文件", "ops/compose.prod.yaml");
    } else if (type === "systemd_service") change("启动命令", "/bin/false");
    else {
      change("执行命令", "/bin/false");
      change("定时表达式", "daily");
    }
    click("添加环境变量");
    change("变量名", "MODE");
    change("变量值", "local");
    click("保存配置");
    expect(writes).toEqual([{ template_id: "id-two", description: "edited", env_json: { MODE: "local" },
      spec_json: expect.any(Object) }]);
  });

it("refreshes the manifest in place and selects the template after a successful editor scan", async () => {
  let registered = false;
  const api = mockApi(path => {
    if (path === "/servers") return [];
    if (path === "/project-templates") return [{ template_name: "demo", latest_version: registered ? 4 : null }];
    if (path.endsWith("/scan")) return { operation_id: "op-3" };
    if (path === "/template-operations/op-3") { registered = true; return complete; }
    if (path === "/project-templates/demo/versions/4") return { entries };
    throw Error(path);
  });
  render(<ProjectEditor {...editor} api={api} />);
  change("显示名称", "保留表单");
  fireEvent.click(await screen.findByText("立即扫描 · demo"));
  await screen.findByRole("button", { name: "展开目录 ops" });
  expect(screen.queryByRole("option", { name: "ops/bin/worker" })).toBeNull();
  click("展开目录 ops");
  click("展开目录 ops/bin");
  await screen.findByRole("option", { name: "ops/bin/worker" });
  expect(value("项目模板")).toBe("demo");
  expect(value("显示名称")).toBe("保留表单");
});

it.each(["binary", "docker_compose", "systemd_service", "systemd_timer"])("browses registered paths by directory and search for %s", async kind => {
  const api = mockApi(path => {
    if (path === "/servers") return [];
    if (path === "/project-templates") return [{ template_name: "demo", latest_version: 4, locked: true }];
    if (path === "/project-templates/demo/versions/4") return { entries };
    throw Error(path);
  });
  render(<ProjectEditor {...editor} api={api} />);
  await screen.findByRole("option", { name: /demo · 4/ });
  change("工作负载类型", kind);
  change("项目模板", "demo");
  await screen.findByLabelText("搜索相对路径");
  expect(screen.queryByRole("button", { name: "展开目录 ops/bin" })).toBeNull();
  click("展开目录 ops");
  if (kind === "docker_compose") {
    expect(screen.queryByRole("button", { name: /设为工作目录/ })).toBeNull();
    click("选择 Compose 文件 ops/compose.prod.yaml");
    expect(value("Compose 文件")).toBe("ops/compose.prod.yaml");
    change("搜索相对路径", "CUSTOM");
    click("选择 Compose 文件 custom");
    expect(value("Compose 文件")).toBe("custom");
    return;
  }
  click("设为工作目录 ops/bin");
  expect(value("工作目录")).toBe("ops/bin");
  if (kind === "binary") {
    expect(screen.queryByRole("button", { name: "选择程序文件 ops/bin" })).toBeNull();
    click("展开目录 ops/bin");
    click("选择程序文件 ops/bin/worker");
    expect(value("程序文件")).toBe("ops/bin/worker");
    click("ops");
    change("搜索相对路径", "bin/ser");
    click("选择程序文件 ops/bin/server");
    expect(value("程序文件")).toBe("ops/bin/server");
    expect(value("工作目录")).toBe("ops/bin");
    change("搜索相对路径", "");
  } else {
    expect(screen.queryByRole("button", { name: /选择程序文件/ })).toBeNull();
  }
  click("根目录");
  click("设为工作目录 empty");
  expect(value("工作目录")).toBe("empty");
  click("设为工作目录 .");
  expect(value("工作目录")).toBe(".");
});

it("工作负载草稿关闭、Esc 和导航均须确认；拒绝后保留输入", async () => {
  const confirm = vi.spyOn(window, "confirm").mockReturnValue(false);
  const close = vi.fn();
  render(<ProjectEditor api={mockApi(() => [])} close={close} saved={vi.fn()} />);
  const field = await screen.findByLabelText("显示名称") as HTMLInputElement;
  expect(window.dispatchEvent(new Event("stackpier:before-navigate", { cancelable: true }))).toBe(true);
  expect(confirm).not.toHaveBeenCalled();
  fireEvent.change(field, { target: { value: "保留的草稿" } });
  fireEvent.click(screen.getByRole("button", { name: "关闭" }));
  fireEvent(screen.getByRole("dialog"), new Event("cancel", { cancelable: true }));
  expect(close).not.toHaveBeenCalled();
  expect(window.dispatchEvent(new Event("stackpier:before-navigate", { cancelable: true }))).toBe(false);
  expect(window.dispatchEvent(new Event("beforeunload", { cancelable: true }))).toBe(false);
  expect(field.value).toBe("保留的草稿");
  confirm.mockReturnValue(true);
  fireEvent.click(screen.getByRole("button", { name: "取消" }));
  expect(close).toHaveBeenCalledTimes(1);
});