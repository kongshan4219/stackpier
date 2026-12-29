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

it("运行状态和部署提示独立展示，版本对照可在原行展开收起", async () => {
  const item = { ...workloads[0], remote_touched: true, observed_state: "failed",
    start_block_reason: "sync_incomplete", latest_version: 30, synced_version: 30, deployed_version: 20 };
  render(<WorkloadsPage api={mockApi(() => [item])} refresh={0} readOnly />);
  await screen.findByText("夜间备份");
  expect(screen.getAllByRole("columnheader").map(th => th.textContent))
    .toEqual(["工作负载", "运行状态", "部署提示", "项目模板", "服务器", "已部署版本"]);
  const cells = screen.getAllByRole("cell");
  expect(cells[1].textContent).toBe("失败");
  expect(cells[2].textContent).toBe("需重新部署");
  const toggle = screen.getByRole("button", { name: /夜间备份.*版本.*20/, expanded: false });
  fireEvent.click(toggle);
  expect(toggle.getAttribute("aria-expanded")).toBe("true");
  expect(screen.getByText("最新登记").textContent).toContain("30");
  expect(screen.getByText("完整同步").textContent).toContain("30");
  expect(screen.getByText("成功部署").textContent).toContain("20");
  expect(screen.getByText(/完整同步.*成功部署.*不同/)).toBeTruthy();
  fireEvent.click(toggle);
  expect(screen.queryByText("成功部署")).toBeNull();
});

it("部署版本缺失不产生模板更新提示，配置待部署可与版本一致并存", async () => {
  const items = [
    { ...workloads[1], latest_version: 11, synced_version: 10, deployed_version: null },
    { ...workloads[0], latest_version: 11, synced_version: 11, deployed_version: 11 },
  ];
  render(<WorkloadsPage api={mockApi(() => items)} refresh={0} />);
  const row = within(await screen.findByRole("row", { name: /前台/ }));
  expect(row.getAllByRole("cell")[2].textContent).toBe("—");
  expect(row.getByRole("link", { name: "查看服务器 edge/eu" }).getAttribute("href")).toBe("#/servers/edge%2Feu");
  fireEvent.click(row.getByRole("button", { name: /未部署/ }));
  expect(screen.getByText("成功部署").textContent).toContain("—");
  expect(screen.getByText(/最新登记.*完整同步.*不同/)).toBeTruthy();
  expect(screen.queryByText(/成功部署.*不同/)).toBeNull();
  fireEvent.click(screen.getByRole("button", { name: "仅待部署" }));
  expect(screen.queryByText("前台")).toBeNull();
  expect(screen.getByText("配置待部署")).toBeTruthy();
  fireEvent.click(screen.getByRole("button", { name: /夜间备份.*版本/ }));
  expect(screen.getByText("成功部署").textContent).toContain("11");
  expect(screen.queryByText(/不同/)).toBeNull();
});

it("已登记新模板时列表、仅待部署筛选和总览保持一致", async () => {
  const version = { latest_version: 1798543560715, synced_version: 1798541115517, deployed_version: 1798541115517,
    remote_touched: true, observed_state: "running", has_pending_changes: false };
  const items = [
    { ...workloads[1], ...version, id: "template", name: "模板更新" },
    { ...workloads[1], ...version, id: "both", name: "模板和配置", has_pending_changes: true },
    { ...workloads[1], ...version, id: "repair", name: "需要恢复", start_block_reason: "sync_incomplete" },
    { ...workloads[1], ...version, id: "current", name: "版本一致", latest_version: version.deployed_version },
    { ...workloads[1], ...version, id: "unknown", name: "未知版本", deployed_version: null },
    { ...workloads[0], ...version, id: "config", name: "仅配置修改", latest_version: version.deployed_version, has_pending_changes: true },
  ];
  const api = mockApi(path => path === "/workloads" ? items : path === "/servers" ? servers : []);
  const list = render(<WorkloadsPage api={api} refresh={0} />);
  const hint = async (name: string) => (await screen.findByRole("row", { name: new RegExp(name) })).querySelector(".instance-hint")?.textContent;
  expect(await hint("模板更新")).toBe("模板有更新");
  expect(await hint("模板和配置")).toBe("模板有更新 · 配置待部署");
  expect(await hint("需要恢复")).toBe("需重新部署");
  expect(await hint("版本一致")).toBe("—");
  expect(await hint("未知版本")).toBe("—");
  expect(await hint("仅配置修改")).toBe("配置待部署");
  fireEvent.click(screen.getByRole("button", { name: "仅待部署" }));
  expect(screen.queryByText("版本一致")).toBeNull();
  expect(screen.queryByText("未知版本")).toBeNull();
  expect(screen.getByText("模板更新")).toBeTruthy();
  expect(screen.getByText("模板和配置")).toBeTruthy();
  expect(screen.getByText("需要恢复")).toBeTruthy();
  expect(screen.getByText("仅配置修改")).toBeTruthy();
  list.unmount();
  render(<Overview api={api} refresh={0} />);
  const stats = within(await screen.findByRole("region", { name: "资源统计" }));
  expect((await stats.findByRole("link", { name: /工作负载.*4 待部署/ })).textContent).toContain("4 待部署");
  const attention = within(screen.getByRole("region", { name: "待处理" }));
  expect(attention.getByRole("link", { name: /模板更新.*模板有更新/ })).toBeTruthy();
  expect(attention.getByRole("link", { name: /模板和配置.*模板有更新.*配置待部署/ })).toBeTruthy();
  expect(attention.getByRole("link", { name: /需要恢复.*需重新部署/ })).toBeTruthy();
  expect(attention.getByRole("link", { name: /仅配置修改.*配置待部署/ })).toBeTruthy();
  expect(attention.queryByRole("link", { name: /版本一致|未知版本/ })).toBeNull();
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
