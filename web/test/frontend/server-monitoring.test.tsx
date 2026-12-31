import { act, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { expect, it, vi } from "vitest";
import { ServersPage } from "../../src/servers";
import type { Deletion, Metric, Server } from "../../src/types";
import { deferred, mockApi } from "./component-api";
import { render as renderWithNotifications } from "./render-notifications";

const now = Date.parse("2026-01-12T12:00:00Z");
const server: Server = {
  id: "edge", name: "边缘节点", host: "edge.test", port: 22, username: "root", auth_type: "private_key",
  managed_root: "/srv/stackpier", monitor_enabled: true, monitor_interval_sec: 30,
  status: "online", last_error: "", last_seen_at: null, host_key_fingerprint: "", os_info: "Linux",
  arch: "x86_64", cpu_cores: 4, memory_total_bytes: 4096,
  capabilities: { systemd: true, docker_compose: false },
  created_at: "2026-01-01T00:00:00Z", updated_at: "2026-01-12T10:00:00Z",
};
const sample: Metric = {
  id: 1, server_id: server.id, collected_at: new Date(now - 120_000).toISOString(), cpu_percent: 32.5,
  mem_used_bytes: 1024, mem_total_bytes: 4096, disk_used_bytes: 0, disk_total_bytes: 0,
  load_1: 1, load_5: 1, load_15: 1, disks: null, net_rx_bytes_per_sec: 0, net_tx_bytes_per_sec: 0,
  uptime_sec: 3600,
};

async function renderMonitoring(latest: () => Promise<Metric | null>, history: (url: URL, options: RequestInit) => Promise<Metric[]>) {
  vi.spyOn(Date, "now").mockReturnValue(now);
  const api = mockApi((path, options) => {
    const url = new URL(path, "http://stackpier.test");
    switch (url.pathname) {
      case "/servers/edge": return server;
      case "/servers/edge/metrics/latest": return latest();
      case "/servers/edge/metrics": return history(url, options);
      case "/servers/edge/certificate-sync-targets": return [];
      default: throw new Error(`Unexpected request ${path}`);
    }
  });
  render(<ServersPage selectedId={server.id} api={api} refresh={0} readOnly />);
  const panel = await screen.findByRole("region", { name: "主机监控" });
  expect(screen.queryByRole("region", { name: "Docker 卷清单" })).toBeNull();
  return within(panel);
}

function selectTab(name: string) {
  fireEvent.click(screen.getByRole("tab", { name }));
}
function historyPanel() {
  return within(screen.getByRole("region", { name: "监控历史" }));
}

it("shows independent loading and empty states, then refreshes both monitoring queries", async () => {
  const firstLatest = deferred<Metric | null>();
  const firstHistory = deferred<Metric[]>();
  const latest = vi.fn().mockReturnValueOnce(firstLatest.promise).mockResolvedValue(sample);
  const history = vi.fn().mockReturnValueOnce(firstHistory.promise).mockResolvedValue([]);
  const panel = await renderMonitoring(latest, history);
  const refresh = panel.getByRole<HTMLButtonElement>("button", { name: "刷新监控" });
  expect(refresh.disabled).toBe(true);
  expect(panel.getByText("正在读取最近采样…")).toBeTruthy();
  // History is loaded independently but is not presented in the overview.
  expect(screen.queryByRole("region", { name: "监控历史" })).toBeNull();
  selectTab("监控历史");
  expect(historyPanel().getByText("正在读取监控历史…")).toBeTruthy();
  selectTab("概览");

  await act(async () => firstLatest.resolve(null));
  expect(panel.getByText("暂无监控样本")).toBeTruthy();
  selectTab("监控历史");
  expect(historyPanel().getByText("正在读取监控历史…")).toBeTruthy();
  await act(async () => firstHistory.resolve([]));
  expect(historyPanel().getByText("此时间范围内暂无样本")).toBeTruthy();
  selectTab("概览");
  expect(refresh.disabled).toBe(false);

  fireEvent.click(refresh);
  expect(await panel.findByText(/样本已过期/)).toBeTruthy();
  expect(panel.getByText("32.5%")).toBeTruthy();
  expect(panel.getByText("25%")).toBeTruthy();
  expect(panel.getByText("1 KiB / 4 KiB")).toBeTruthy();
  expect(panel.getByText("暂无容量数据")).toBeTruthy();
  expect(latest).toHaveBeenCalledTimes(2);
  expect(history).toHaveBeenCalledTimes(2);
});

it("preserves the last sample when refreshing it fails and clears the error on recovery", async () => {
  const latest = vi.fn().mockResolvedValueOnce(sample).mockRejectedValueOnce(new Error("最近采样读取失败"))
    .mockResolvedValue({ ...sample, collected_at: new Date(now).toISOString(), cpu_percent: 48 });
  const panel = await renderMonitoring(latest, async () => []);
  expect(await panel.findByText("32.5%")).toBeTruthy();
  const refresh = panel.getByRole("button", { name: "刷新监控" });
  fireEvent.click(refresh);
  expect((await panel.findByRole("alert")).textContent).toContain("最近采样读取失败");
  expect(panel.getByText("32.5%")).toBeTruthy();
  selectTab("监控历史");
  expect(historyPanel().getByText("此时间范围内暂无样本")).toBeTruthy();
  selectTab("概览");
  fireEvent.click(refresh);
  expect(await panel.findByText("48%")).toBeTruthy();
  expect(panel.queryByText("32.5%")).toBeNull();
  expect(panel.queryByRole("alert")).toBeNull();
  expect(panel.queryByText(/样本已过期/)).toBeNull();
});

it("keeps the latest sample visible when history fails and retries only the history query", async () => {
  const latest = vi.fn().mockResolvedValue({ ...sample, collected_at: new Date(now).toISOString() });
  const history = vi.fn().mockRejectedValueOnce(new Error("历史查询暂不可用")).mockResolvedValue([
    { ...sample, collected_at: new Date(now).toISOString(), cpu_percent: 61 },
    sample,
    { ...sample, collected_at: "invalid", cpu_percent: 100 },
  ]);
  const panel = await renderMonitoring(latest, history);
  expect(await panel.findByText("32.5%")).toBeTruthy();
  expect(panel.queryByText(/样本已过期/)).toBeNull();
  selectTab("监控历史");
  const historic = historyPanel();
  expect((await historic.findByRole("alert")).textContent).toContain("历史查询暂不可用");

  fireEvent.click(historic.getByRole("button", { name: "重试历史查询" }));
  expect(await historic.findByRole("img", { name: "CPU使用率趋势，最低 32.5%，最高 61%" })).toBeTruthy();
  expect(historic.getByText("暂无有效数据")).toBeTruthy();
  expect(historic.queryByRole("alert")).toBeNull();
  selectTab("概览");
  expect(panel.getByText("32.5%")).toBeTruthy();
  expect(latest).toHaveBeenCalledTimes(1);
  expect(history).toHaveBeenCalledTimes(2);
});

it("可用键盘查看主机历史采样，区分零值和缺失值", async () => {
  await renderMonitoring(async () => null, async () => [
    { ...sample, cpu_percent: 0 },
    { ...sample, collected_at: new Date(now).toISOString(), mem_total_bytes: 0 },
  ]);
  selectTab("监控历史");
  const panel = historyPanel();
  const cpu = await panel.findByRole("slider", { name: "查看 CPU 历史采样" });
  fireEvent.keyDown(cpu, { key: "ArrowLeft" });
  expect(cpu.getAttribute("aria-valuetext")).toContain("CPU 0%");
  const memory = panel.getByRole("slider", { name: "查看 内存 历史采样" });
  expect(memory.getAttribute("aria-valuetext")).toContain("内存 —");
  fireEvent.keyDown(memory, { key: "Home" });
  expect(memory.getAttribute("aria-valuetext")).toContain("内存 25%");
});

it("renders real mounts and independent histories without inventing values", async () => {
  const disk = (device: string, mount_point: string, used_bytes: number, total_bytes = 4096,
    fs_type = "ext4") => ({ device, mount_point, fs_type, used_bytes, total_bytes,
    avail_bytes: 512, used_percent: used_bytes / total_bytes * 100 });
  const root = disk("/dev/sdb2", "/", 1024);
  const backup = disk("/dev/sda1", "/data-backup", 2048);
  const data = disk("/dev/sdc1", "/data", 3072, 4096, "xfs");
  const optane = disk("/dev/nvme0n1", "/var", 1536);
  const efi = disk("/dev/sdb1", "/boot/efi", 256);
  const virtual = disk("efivarfs", "/sys/firmware/efi/efivars", 512, 4096, "efivarfs");
  const current = { ...sample, collected_at: new Date(now).toISOString(),
    disks: [root, backup, data, optane, efi, virtual] };
  const panel = await renderMonitoring(async () => current, async () => [
    { ...sample, disks: [root, disk("/dev/old", "/data", 4096)] },
    current,
  ]);
  const disks = within(await panel.findByRole("region", { name: "磁盘分区" }));
  expect(disks.getAllByRole("row").length).toBe(6);
  expect(within(disks.getByRole("row", { name: "/data · /dev/sdc1" })).getByText("75%")).toBeTruthy();
  expect(within(disks.getByRole("row", { name: "/data-backup · /dev/sda1" })).getByText("512 B")).toBeTruthy();
  expect(disks.getByRole("row", { name: "/var · /dev/nvme0n1" })).toBeTruthy();
  expect(disks.queryByText(/efivarfs/)).toBeNull();
  selectTab("监控历史");
  const history = within(await historyPanel().findByRole("region", { name: "磁盘分区历史" }));
  const selector = history.getByRole<HTMLSelectElement>("combobox", { name: "选择磁盘分区" });
  expect(selector.options).toHaveLength(6);
  fireEvent.change(selector, { target: { value: JSON.stringify(["/dev/sdc1", "/data", "xfs"]) } });
  const dataHistory = history.getByRole("slider", { name: "查看 /data · /dev/sdc1 历史采样" });
  expect(dataHistory.getAttribute("aria-valuetext")).toContain("75%");
  fireEvent.keyDown(dataHistory, { key: "Home" });
  expect(dataHistory.getAttribute("aria-valuetext")).not.toContain("100%");
  expect(dataHistory.getAttribute("aria-valuetext")).toContain("—");
  expect(history.queryByRole("slider", { name: "查看 /data · /dev/old 历史采样" })).toBeNull();
  fireEvent.change(selector, { target: { value: JSON.stringify(["/dev/old", "/data", "ext4"]) } });
  expect(history.getByRole("slider", { name: "查看 /data · /dev/old 历史采样" })).toBeTruthy();
  selectTab("概览"); selectTab("监控历史");
  expect(selector.value).toBe(JSON.stringify(["/dev/old", "/data", "ext4"]));
});

it("switches history duration and aggregation step and ignores the late response for the old range", async () => {
  const previous = deferred<Metric[]>();
  const history = vi.fn<(url: URL, options: RequestInit) => Promise<Metric[]>>()
    .mockReturnValueOnce(previous.promise).mockResolvedValue([]);
  await renderMonitoring(async () => null, history);
  selectTab("监控历史");
  const range = () => historyPanel().getByRole<HTMLSelectElement>("combobox", { name: "时间范围" });
  await waitFor(() => expect(history).toHaveBeenCalledTimes(1));
  const originalSignal = history.mock.calls[0][1].signal;

  fireEvent.change(range(), { target: { value: "1" } });
  expect(await historyPanel().findByText("此时间范围内暂无样本")).toBeTruthy();
  expect(originalSignal?.aborted).toBe(true);
  await act(async () => previous.resolve([sample]));
  expect(historyPanel().getByText("此时间范围内暂无样本")).toBeTruthy();
  expect(historyPanel().queryByRole("img", { name: /使用率趋势/ })).toBeNull();

  fireEvent.change(range(), { target: { value: "2" } });
  expect(await historyPanel().findByText("此时间范围内暂无样本")).toBeTruthy();
  await waitFor(() => expect(history).toHaveBeenCalledTimes(3));
  const ranges = history.mock.calls.map(([url]) => {
    const from = Date.parse(url.searchParams.get("from") ?? "");
    const to = Date.parse(url.searchParams.get("to") ?? "");
    return { to, hours: (to - from) / 3_600_000, step: url.searchParams.get("step") };
  });
  expect(ranges).toEqual([
    { to: now, hours: 1, step: "60s" },
    { to: now, hours: 24, step: "600s" },
    { to: now, hours: 168, step: "3600s" },
  ]);
});

it("keeps host identity compact and switches tabs by keyboard without losing the current sample", async () => {
  const panel = await renderMonitoring(async () => sample, async () => []);
  const host = screen.getByRole("region", { name: "服务器详情" });
  expect(host.textContent).toContain("root@edge.test:22");
  expect(screen.getByRole("tab", { name: "概览" }).getAttribute("aria-selected")).toBe("true");
  expect(screen.queryByRole("region", { name: "基本信息与连接配置" })).toBeNull();
  expect(await panel.findByText("32.5%")).toBeTruthy();
  const overview = screen.getByRole("tab", { name: "概览" });
  fireEvent.keyDown(overview, { key: "End" });
  expect(document.activeElement).toBe(screen.getByRole("tab", { name: "主机配置" }));
  expect(within(screen.getByRole("region", { name: "基本信息与连接配置" })).getByText("SSH 主机指纹（SHA-256）")).toBeTruthy();
  fireEvent.keyDown(screen.getByRole("tab", { name: "主机配置" }), { key: "Home" });
  expect(panel.getByText("32.5%")).toBeTruthy();
  expect(screen.queryByRole("button", { name: "彻底删除" })).toBeNull();
});

it("shows absolute load averages including values over 100 without percentage clamping", async () => {
  await renderMonitoring(async () => ({ ...sample, load_1: 123.45, load_5: 80, load_15: 45 }), async () => [
    { ...sample, load_1: 0 }, { ...sample, collected_at: new Date(now).toISOString(), load_1: 123.45 },
  ]);
  expect(await within(screen.getByRole("region", { name: "主机监控" })).findByText("123.45")).toBeTruthy();
  selectTab("监控历史");
  const load = await historyPanel().findByRole("slider", { name: "查看 平均负载（1 分钟） 历史采样" });
  expect(load.getAttribute("aria-valuetext")).toContain("123.45");
  expect(load.getAttribute("aria-valuetext")).not.toContain("123.45%");
  fireEvent.keyDown(load, { key: "Home" });
  expect(load.getAttribute("aria-valuetext")).toContain("平均负载（1 分钟） 0");
});

it("keeps the offline warning visible on every tab and labels disabled collection", async () => {
  const api = mockApi(path => {
    if (path === "/servers/edge") return { ...server, status: "offline", last_error: "SSH timeout", monitor_enabled: false };
    if (path.endsWith("/metrics/latest")) return sample;
    return [];
  });
  render(<ServersPage selectedId={server.id} api={api} refresh={0} readOnly />);
  expect(await screen.findByText(/SSH timeout/)).toBeTruthy();
  expect(await screen.findByText(/监控采集已停用/)).toBeTruthy();
  selectTab("监控历史");
  expect(screen.getByText(/SSH timeout/)).toBeTruthy();
  selectTab("主机配置");
  expect(screen.getByText(/SSH timeout/)).toBeTruthy();
});

it("does not interrupt an in-flight deletion query when changing tabs and exposes failed deletion progress", async () => {
  const running: Deletion = { operation_id: "delete-tab", status: "running", phase: "uninstall", completed: 0, total: 1, items: [] };
  const failed: Deletion = { ...running, status: "failed", reason: "stop_failed" };
  const receipt = deferred<Deletion>();
  const poll = vi.fn((_options: RequestInit) => receipt.promise);
  let current = { ...server, deletion: running };
  const api = mockApi((path, options) => {
    if (path === "/servers/edge") return current;
    if (path === "/server-deletions/delete-tab") return poll(options);
    if (path.endsWith("/metrics/latest")) return sample;
    return [];
  });
  renderWithNotifications(<ServersPage selectedId={server.id} api={api} refresh={0} />);
  await waitFor(() => expect(poll).toHaveBeenCalledTimes(1));
  expect(screen.getByRole("tab", { name: "主机配置" }).getAttribute("aria-selected")).toBe("true");
  const signal = poll.mock.calls[0][0].signal;
  selectTab("概览");
  expect(signal?.aborted).toBe(false);
  current = { ...server, deletion: failed };
  await act(async () => receipt.resolve(failed));
  expect(await screen.findByRole("button", { name: "查看删除进度" })).toBeTruthy();
  fireEvent.click(screen.getByRole("button", { name: "查看删除进度" }));
  expect(await screen.findByText("停止失败")).toBeTruthy();
  expect(poll).toHaveBeenCalledTimes(1);
  sessionStorage.clear();
});
