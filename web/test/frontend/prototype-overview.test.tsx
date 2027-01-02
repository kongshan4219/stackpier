import { fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { ApiError, type Api } from "../../src/api";
import { Overview } from "../../src/overview";
import { createBackupApi } from "../../src/prototype-backups";
import { TasksPage } from "../../src/resources";
import type { Metric, Server, Task } from "../../src/types";

afterEach(() => {
  vi.useRealTimers();
  vi.unstubAllGlobals();
});

const json = (body: object) => ({
  headers: { "Content-Type": "application/json" },
  body: JSON.stringify(body),
});

async function post<T>(api: Api, path: string, body: object = {}) {
  return (await api<T>(path, { method: "POST", ...json(body) })).data;
}

it("复用服务器、工作负载和任务数据，启停、部署和探测后刷新总览与详情一致", async () => {
  vi.useFakeTimers({ toFake: ["Date"] });
  const baseTime = Date.now();
  const api = createBackupApi("normal");

  const view = render(<Overview api={api} refresh={0} />);
  const stats = within(await screen.findByRole("region", { name: "资源统计" }));
  expect((await stats.findByRole("link", { name: /服务器/ })).textContent).toContain("5");
  expect(stats.getByRole("link", { name: /服务器/ }).textContent).toContain("3 在线 · 1 离线 · 1 待探测");
  expect(stats.getByRole("link", { name: /工作负载/ }).textContent).toContain("6");
  expect(stats.getByRole("link", { name: /工作负载/ }).textContent).toContain("5 运行或启用 · 1 待部署");
  expect(stats.getByRole("link", { name: /项目模板/ }).textContent).toContain("8");
  expect(stats.getByRole("link", { name: /进行中任务/ }).textContent).toContain("1 运行中 · 0 排队中");

  const attention = within(screen.getByRole("region", { name: "待处理" }));
  expect(attention.getByRole("link", { name: /备份节点.*服务器离线/ })).toBeTruthy();
  expect(attention.getByRole("link", { name: /构建 Worker.*配置待部署/ })).toBeTruthy();
  expect(attention.getByRole("link", { name: /预发主机.*待探测/ })).toBeTruthy();
  expect(within(screen.getByRole("region", { name: "服务器状态" })).getByRole("link", { name: "边缘网关" })).toBeTruthy();
  expect(within(screen.getByRole("region", { name: "最近任务" })).getByRole("link", { name: /构建 Worker/ })).toBeTruthy();

  // Stop web workload -> in-progress task increments and matches task detail.
  const stop = await post<{ task_id: string }>(api, "/workloads/web/actions/stop");
  view.rerender(<Overview api={api} refresh={1} />);
  await waitFor(() => {
    expect(within(screen.getByRole("region", { name: "资源统计" })).getByRole("link", { name: /进行中任务/ }).textContent)
      .toContain("2 运行中 · 0 排队中");
  });
  const recentDuringStop = within(screen.getByRole("region", { name: "最近任务" }));
  const stopTaskLink = recentDuringStop.getByRole("link", { name: /Web 应用.*停止/ });
  expect(stopTaskLink.getAttribute("href")).toBe(`#/tasks/${stop.task_id}`);
  expect(stopTaskLink.textContent).toContain("运行中");

  const runningDetail = render(<TasksPage api={api} refresh={0} selectedId={stop.task_id} />);
  expect(await screen.findByRole("heading", { name: "停止任务" })).toBeTruthy();
  const runningRegion = within(screen.getByRole("region", { name: "停止任务" }));
  expect(runningRegion.getByText("运行中")).toBeTruthy();
  expect(runningRegion.getByText("Web 应用")).toBeTruthy();
  expect(runningRegion.getByText("项目模板").nextElementSibling?.textContent).toBe("web");
  runningDetail.unmount();

  // Advance clock so stop finishes -> running/enabled drops to 4, in-progress returns to 1.
  vi.setSystemTime(baseTime + 5_000);
  view.rerender(<Overview api={api} refresh={2} />);
  await waitFor(() => {
    expect(within(screen.getByRole("region", { name: "资源统计" })).getByRole("link", { name: /工作负载/ }).textContent)
      .toContain("4 运行或启用 · 1 待部署");
  });
  expect(within(screen.getByRole("region", { name: "资源统计" })).getByRole("link", { name: /进行中任务/ }).textContent)
    .toContain("1 运行中 · 0 排队中");
  expect(within(screen.getByRole("region", { name: "最近任务" })).getByRole("link", { name: /Web 应用.*停止/ }).textContent)
    .toContain("成功");

  const doneDetail = render(<TasksPage api={api} refresh={0} selectedId={stop.task_id} />);
  expect(await screen.findByRole("heading", { name: "停止任务" })).toBeTruthy();
  expect(within(screen.getByRole("region", { name: "停止任务" })).getByText("成功")).toBeTruthy();
  doneDetail.unmount();

  // Start web + deploy worker -> pending drops to 0, running/enabled returns to 5.
  await post<{ task_id: string }>(api, "/workloads/web/actions/start");
  const deployPreview = await post<{ deploy_token: string }>(api, "/workloads/worker/deploy-preview");
  const deploy = await post<{ task_id: string }>(api, "/workloads/worker/actions/deploy", {
    deploy_token: deployPreview.deploy_token,
  });
  vi.setSystemTime(baseTime + 10_000);
  view.rerender(<Overview api={api} refresh={3} />);
  await waitFor(() => {
    expect(within(screen.getByRole("region", { name: "资源统计" })).getByRole("link", { name: /工作负载/ }).textContent)
      .toContain("5 运行或启用 · 0 待部署");
  });
  expect(within(screen.getByRole("region", { name: "待处理" })).queryByRole("link", { name: /构建 Worker/ })).toBeNull();
  const deployLink = within(screen.getByRole("region", { name: "最近任务" })).getByRole("link", { name: /构建 Worker.*部署.*成功/ });
  expect(deployLink.getAttribute("href")).toBe(`#/tasks/${deploy.task_id}`);
  expect(deployLink.textContent).toContain("成功");

  const deployDetail = render(<TasksPage api={api} refresh={0} selectedId={deploy.task_id} />);
  expect(await screen.findByRole("heading", { name: "部署任务" })).toBeTruthy();
  expect(within(screen.getByRole("region", { name: "部署任务" })).getByText("成功")).toBeTruthy();
  deployDetail.unmount();

  // Probe staging -> 4 online, 1 offline, 0 unknown; staging leaves attention and shows metrics.
  await post<Server>(api, "/servers/staging/probe");
  view.rerender(<Overview api={api} refresh={4} />);
  await waitFor(() => {
    expect(within(screen.getByRole("region", { name: "资源统计" })).getByRole("link", { name: /服务器/ }).textContent)
      .toContain("4 在线 · 1 离线 · 0 待探测");
  });
  expect(within(screen.getByRole("region", { name: "待处理" })).queryByRole("link", { name: /预发主机/ })).toBeNull();
  const hostSelect = screen.getByRole<HTMLSelectElement>("combobox", { name: "监控服务器" });
  fireEvent.change(hostSelect, { target: { value: "staging" } });
  expect(await screen.findByRole("slider", { name: "查看历史采样" })).toBeTruthy();
});

it("支持切换主机和时间范围、悬停触摸及键盘查看趋势图，并保留详情链接", async () => {
  const api = createBackupApi("normal");
  render(<Overview api={api} refresh={0} />);

  const hostSelect = await screen.findByRole<HTMLSelectElement>("combobox", { name: "监控服务器" });
  expect(hostSelect.value).toBe("edge");
  let slider = await screen.findByRole("slider", { name: "查看历史采样" });
  const max1h = Number(slider.getAttribute("aria-valuemax"));
  expect(max1h).toBeGreaterThan(1);

  fireEvent.change(hostSelect, { target: { value: "application" } });
  slider = await screen.findByRole("slider", { name: "查看历史采样" });
  expect(hostSelect.value).toBe("application");

  // Switch time ranges and verify sample count updates.
  fireEvent.click(screen.getByRole("button", { name: "24 小时" }));
  await waitFor(() => {
    const current = screen.getByRole("slider", { name: "查看历史采样" });
    expect(Number(current.getAttribute("aria-valuemax"))).toBeGreaterThan(max1h);
  });
  const max24h = Number(screen.getByRole("slider", { name: "查看历史采样" }).getAttribute("aria-valuemax"));

  fireEvent.click(screen.getByRole("button", { name: "7 天" }));
  await waitFor(() => {
    const current = screen.getByRole("slider", { name: "查看历史采样" });
    expect(Number(current.getAttribute("aria-valuemax"))).toBeGreaterThan(max24h);
  });
  slider = screen.getByRole("slider", { name: "查看历史采样" });
  const last = Number(slider.getAttribute("aria-valuemax"));

  // Keyboard navigation.
  fireEvent.keyDown(slider, { key: "Home" });
  expect(slider.getAttribute("aria-valuenow")).toBe("0");
  const startText = slider.getAttribute("aria-valuetext");
  fireEvent.keyDown(slider, { key: "ArrowRight" });
  expect(slider.getAttribute("aria-valuenow")).toBe("1");
  fireEvent.keyDown(slider, { key: "ArrowLeft" });
  expect(slider.getAttribute("aria-valuenow")).toBe("0");
  fireEvent.keyDown(slider, { key: "End" });
  expect(slider.getAttribute("aria-valuenow")).toBe(String(last));
  const endText = slider.getAttribute("aria-valuetext");
  expect(endText).not.toBe(startText);

  // Mock layout rect for pointer hover (mouse) and touch interaction.
  vi.spyOn(slider, "getBoundingClientRect").mockReturnValue({
    x: 0,
    y: 0,
    left: 0,
    top: 0,
    right: 200,
    bottom: 100,
    width: 200,
    height: 100,
    toJSON: () => ({}),
  });

  const dispatchPointer = (type: string, init: { clientX?: number; pointerType: string; relatedTarget?: EventTarget | null }) => {
    const event = new Event(type, { bubbles: true, cancelable: true });
    Object.assign(event, init);
    fireEvent(slider, event);
  };

  dispatchPointer("pointermove", { clientX: 20, pointerType: "mouse" });
  const hoveredIndex = Number(slider.getAttribute("aria-valuenow"));
  expect(hoveredIndex).toBeLessThan(last);
  // React synthesizes onPointerLeave from pointerout.
  dispatchPointer("pointerout", { pointerType: "mouse", relatedTarget: document.body });
  expect(slider.getAttribute("aria-valuenow")).toBe(String(last));

  dispatchPointer("pointerdown", { clientX: 40, pointerType: "touch" });
  const touchedIndex = Number(slider.getAttribute("aria-valuenow"));
  expect(touchedIndex).toBeLessThan(last);
  dispatchPointer("pointerout", { pointerType: "touch", relatedTarget: document.body });
  expect(slider.getAttribute("aria-valuenow")).toBe(String(touchedIndex));

  // Verify navigation links to resource details.
  const stats = within(screen.getByRole("region", { name: "资源统计" }));
  expect(stats.getByRole("link", { name: /服务器/ }).getAttribute("href")).toBe("#/servers");
  expect(stats.getByRole("link", { name: /工作负载/ }).getAttribute("href")).toBe("#/workloads");
  expect(stats.getByRole("link", { name: /项目模板/ }).getAttribute("href")).toBe("#/project-templates");
  expect(stats.getByRole("link", { name: /进行中任务/ }).getAttribute("href")).toBe("#/tasks");
  expect(within(screen.getByRole("region", { name: "服务器状态" })).getByRole("link", { name: "边缘网关" }).getAttribute("href"))
    .toBe("#/servers/edge");
  expect(within(screen.getByRole("region", { name: "最近任务" })).getByRole("link", { name: /构建 Worker/ }).getAttribute("href"))
    .toBe("#/tasks/task-419");
});

it("empty 场景进入无主机引导页且不发起监控查询", async () => {
  const base = createBackupApi("empty");
  const requested: string[] = [];
  const spyApi: Api = (path, options) => {
    requested.push(path);
    return base(path, options);
  };
  render(<Overview api={spyApi} refresh={0} />);
  const guide = within(await screen.findByRole("region", { name: "开始使用" }));
  expect(guide.getByRole("heading", { name: "接入第一台服务器" })).toBeTruthy();
  expect(guide.getByRole("link", { name: /前往服务器/ }).getAttribute("href")).toBe("#/servers");
  expect(guide.getByRole("link", { name: /准备项目模板/ }).getAttribute("href")).toBe("#/project-templates");
  expect(guide.getByRole("link", { name: /创建工作负载/ }).getAttribute("href")).toBe("#/workloads");
  expect(guide.getByRole("link", { name: /查看任务记录/ }).getAttribute("href")).toBe("#/tasks");
  expect(requested.some((p) => p.includes("/metrics"))).toBe(false);
});

it("离线主机缺失内存显示占位符而非零值，未探测与停用监控主机无采样", async () => {
  const api = createBackupApi("normal");
  const disabledHost = await post<Server>(api, "/servers", {
    name: "无监控主机",
    host: "10.0.9.9",
    port: 22,
    username: "root",
    auth_type: "password",
    ssh_secret: "pw",
    managed_root: "/opt/stackpier",
    monitor_enabled: false,
  });
  await post<Server>(api, `/servers/${disabledHost.id}/probe`);
  expect((await api<Metric | null>(`/servers/${disabledHost.id}/metrics/latest`)).data).toBeNull();
  expect((await api<Metric[]>(`/servers/${disabledHost.id}/metrics`)).data).toEqual([]);

  render(<Overview api={api} refresh={0} />);
  const hostSelect = await screen.findByRole<HTMLSelectElement>("combobox", { name: "监控服务器" });

  // Offline host backup has missing memory on the latest sample while earlier points stay valid.
  fireEvent.change(hostSelect, { target: { value: "backup" } });
  const slider = await screen.findByRole("slider", { name: "查看历史采样" });
  const valueText = slider.getAttribute("aria-valuetext") ?? "";
  expect(valueText).toContain("内存 —");
  expect(valueText).not.toContain("内存 0%");
  fireEvent.keyDown(slider, { key: "ArrowLeft" });
  expect(slider.getAttribute("aria-valuetext")).toMatch(/内存 \d+(\.\d+)?%/);

  // Unprobed staging host shows no samples with detail link.
  fireEvent.change(hostSelect, { target: { value: "staging" } });
  expect(await screen.findByText("此时间范围内暂无样本")).toBeTruthy();
  expect(screen.getByRole("link", { name: "查看服务器详情" }).getAttribute("href")).toBe("#/servers/staging");
});

it("partial 场景模拟局部读取失败且不显示虚假零值，重试与刷新后恢复", async () => {
  const api = createBackupApi("partial");
  const view = render(<Overview api={api} refresh={0} />);

  expect((await screen.findByRole("alert")).textContent).toContain("模拟任务数据局部读取失败");
  const stats = within(screen.getByRole("region", { name: "资源统计" }));
  expect(stats.getByRole("link", { name: /服务器/ }).textContent).toContain("5");
  expect(stats.getByRole("link", { name: /工作负载/ }).textContent).toContain("6");
  expect(stats.getByRole("link", { name: /项目模板/ }).textContent).toContain("8");
  const tasksCard = stats.getByRole("link", { name: /进行中任务/ }).textContent ?? "";
  expect(tasksCard).toContain("—");
  expect(tasksCard).not.toContain("0 运行中");
  expect(within(screen.getByRole("region", { name: "最近任务" })).getByText("任务数据暂不可用")).toBeTruthy();

  const usage = within(screen.getByRole("region", { name: "资源趋势" }));
  expect(await usage.findByRole("alert")).toBeTruthy();
  fireEvent.click(usage.getByRole("button", { name: "重新读取" }));
  expect(await usage.findByRole("slider", { name: "查看历史采样" })).toBeTruthy();

  view.rerender(<Overview api={api} refresh={1} />);
  await waitFor(() => {
    expect(within(screen.getByRole("region", { name: "资源统计" })).getByRole("link", { name: /进行中任务/ }).textContent)
      .toContain("1 运行中 · 0 排队中");
  });
  expect(screen.queryByRole("alert")).toBeNull();
  expect(within(screen.getByRole("region", { name: "最近任务" })).getByRole("link", { name: /构建 Worker/ })).toBeTruthy();
});

it("error 场景全量读取失败时不展示虚假健康状态或零值", async () => {
  const api = createBackupApi("error");
  render(<Overview api={api} refresh={0} />);
  expect((await screen.findByRole("alert")).textContent).toContain("模拟读取失败");
  const stats = within(screen.getByRole("region", { name: "资源统计" }));
  for (const name of [/服务器/, /工作负载/, /项目模板/, /进行中任务/]) {
    expect(stats.getByRole("link", { name }).textContent).toContain("—");
  }
  expect(screen.queryByText("暂无待处理事项")).toBeNull();
});

it("会话隔离可恢复初始样例，拒绝未模拟写操作、只读写入和未知任务且零真实网络请求", async () => {
  const fetchSpy = vi.fn();
  vi.stubGlobal("fetch", fetchSpy);

  const first = createBackupApi("normal");
  await first("/servers/application", { method: "PATCH", ...json({ name: "临时主机名" }) });
  expect((await first<Server>("/servers/application")).data.name).toBe("临时主机名");
  expect((await createBackupApi("normal")<Server>("/servers/application")).data.name).toBe("应用主机");

  for (const [path, method] of [
    ["/tasks", "POST"],
    ["/tasks/task-419", "DELETE"],
    ["/servers/edge/metrics", "POST"],
    ["/project-templates", "POST"],
    ["/overview", "PUT"],
  ] as const) {
    await expect(first(path, { method })).rejects.toMatchObject({
      status: 501,
      code: "NOT_SIMULATED",
    });
  }

  await expect(createBackupApi("readonly")("/workloads/web/actions/stop", { method: "POST" })).rejects.toMatchObject({
    status: 403,
    code: "READ_ONLY",
  });

  const missingTaskErr = await first<Task>("/tasks/does-not-exist").catch((e: unknown) => e);
  expect(missingTaskErr).toBeInstanceOf(ApiError);
  expect(missingTaskErr).toMatchObject({ status: 404, code: "NOT_FOUND" });
  expect(fetchSpy).not.toHaveBeenCalled();
});
