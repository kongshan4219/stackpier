import { act, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { expect, it } from "vitest";
import { Overview } from "../../src/overview";
import { WorkloadsPage } from "../../src/instance-workloads";
import { deferred, mockApi } from "./component-api";

const servers = [
  { id: "legacy", host: "backup.test", port: 22, name: "备份", status: "offline", monitor_interval_sec: 30 },
  { id: "edge/eu", host: "edge.test", port: 22, name: "网关", status: "online", monitor_enabled: true, monitor_interval_sec: 30 },
];
const workloads = [
  { id: "job", server_id: "legacy", name: "夜间备份", slug: "backup", type: "systemd_timer", template_name: "daily", has_pending_changes: true },
  { id: "web", server_id: "edge/eu", name: "前台", slug: "portal", type: "binary", template_name: "release" },
];

it("总览按主机和时间范围切换采样，丢弃旧结果，保留异常入口", async () => {
  const late = deferred<unknown[]>();
  const requests: string[] = [];
  const api = mockApi(path => {
    if (path === "/servers") return servers;
    if (path === "/workloads") return workloads;
    if (!path.includes("/metrics?")) return [];
    requests.push(path);
    if (requests.length === 1) return late.promise;
    return [{ collected_at: new Date().toISOString(), cpu_percent: 38, mem_used_bytes: 4, mem_total_bytes: 10 }];
  });
  render(<Overview api={api} refresh={0} />);
  const selection = await screen.findByRole<HTMLSelectElement>("combobox", { name: "监控服务器" });
  expect(selection.value).toBe("edge/eu");
  await waitFor(() => expect(requests[0]).toMatch(/^\/servers\/edge%2Feu\/metrics\?/));
  fireEvent.change(selection, { target: { value: "legacy" } });
  expect(await screen.findByText("38%")).toBeTruthy();
  await act(async () => late.resolve([]));
  expect(screen.getByText("40%")).toBeTruthy();
  fireEvent.click(screen.getByRole("button", { name: "24 小时" }));
  expect(await screen.findByText("38%")).toBeTruthy();
  expect(requests.at(-1)).toMatch(/^\/servers\/legacy\/metrics\?.*step=600s/);
  const attention = within(screen.getByRole("region", { name: "待处理" }));
  expect(attention.getByRole("link", { name: /备份.*离线/ }).getAttribute("href")).toBe("#/servers/legacy");
  expect(attention.getByRole("link", { name: /夜间备份/ }).getAttribute("href")).toBe("#/workloads/job");
});

it("无法读取服务器时不展示虚假的健康状态，其他资源仍可访问", async () => {
  const api = mockApi(path => {
    if (path === "/servers") throw new Error("服务器读取失败");
    return path === "/workloads" ? workloads : [];
  });
  render(<Overview api={api} refresh={0} />);
  expect((await screen.findByRole("alert")).textContent).toContain("服务器读取失败");
  expect(screen.queryByText("暂无待处理事项")).toBeNull();
  expect(screen.getByRole("link", { name: /夜间备份/ })).toBeTruthy();
});

it("工作负载同时按关键词和类型筛选，支持一键重置", async () => {
  render(<WorkloadsPage api={mockApi(() => workloads)} refresh={0} readOnly />);
  await screen.findByText("夜间备份");
  fireEvent.change(screen.getByRole("searchbox", { name: "搜索工作负载" }), { target: { value: " PORTAL " } });
  expect(screen.queryByText("夜间备份")).toBeNull();
  expect(screen.getByText("前台")).toBeTruthy();
  fireEvent.change(screen.getByRole("combobox", { name: "筛选负载类型" }), { target: { value: "systemd_timer" } });
  fireEvent.click(screen.getByRole("button", { name: "重置筛选" }));
  expect(screen.getByText("夜间备份")).toBeTruthy();
  expect(screen.getByText("前台")).toBeTruthy();
});

it("待部署筛选能与搜索组合，重置后展示全部实例和列名", async () => {
  render(<WorkloadsPage api={mockApi(() => workloads)} refresh={0} readOnly />);
  await screen.findByText("夜间备份");
  expect(screen.getByRole("columnheader", { name: "项目模板" })).toBeTruthy();
  const pending = screen.getByRole("button", { name: "仅待部署" });
  fireEvent.click(pending);
  expect(pending.getAttribute("aria-pressed")).toBe("true");
  expect(screen.queryByText("前台")).toBeNull();
  fireEvent.change(screen.getByRole("searchbox"), { target: { value: "portal" } });
  expect(screen.getByText("没有匹配的工作负载")).toBeTruthy();
  fireEvent.click(screen.getByRole("button", { name: "重置筛选" }));
  expect(screen.getByText("前台")).toBeTruthy();
  expect(screen.getByText("夜间备份")).toBeTruthy();
});

it("空实例给出接入与部署入口，不请求没有目标的监控", async () => {
  const paths: string[] = [];
  render(<Overview api={mockApi(path => { paths.push(path); return []; })} refresh={0} />);
  const guide = within(await screen.findByRole("region", { name: "开始使用" }));
  expect(guide.getByRole("link", { name: /前往服务器/ }).getAttribute("href")).toBe("#/servers");
  expect(guide.getByRole("link", { name: /准备项目模板/ }).getAttribute("href")).toBe("#/project-templates");
  expect(guide.getByRole("link", { name: /创建工作负载/ }).getAttribute("href")).toBe("#/workloads");
  expect(paths.some(path => path.includes("/metrics"))).toBe(false);
});

it("趋势图用键盘查看较早的样本，保留缺失容量", async () => {
  const api = mockApi(path => {
    if (path === "/servers") return servers;
    return path.includes("/metrics?") ? [
      { collected_at: new Date().toISOString(), cpu_percent: 19, mem_used_bytes: 2, mem_total_bytes: 10 },
      { collected_at: new Date(Date.now() - 60_000).toISOString(), cpu_percent: 8, mem_used_bytes: 0, mem_total_bytes: 0 },
    ] : [];
  });
  render(<Overview api={api} refresh={0} />);
  const chart = await screen.findByRole("slider");
  expect(chart.getAttribute("aria-valuetext")).toContain("CPU 19%，内存 20%");
  fireEvent.keyDown(chart, { key: "ArrowLeft" });
  expect(chart.getAttribute("aria-valuetext")).toContain("CPU 8%，内存 —");
  fireEvent.keyDown(chart, { key: "End" });
  expect(chart.getAttribute("aria-valuenow")).toBe("1");
});
