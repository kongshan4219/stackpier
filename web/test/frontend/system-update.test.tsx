import { fireEvent, render, screen } from "@testing-library/react";
import { expect, it } from "vitest";
import { SystemUpdatePage } from "../../src/system-update";
import { mockApi } from "./component-api";

const status = { current_version: "v0.3.0", enabled: true, operation: null };
const release = { version: "v0.4.0", newer: true, installable: true, notes: "<img src=x onerror=alert(1)>", published_at: "2026-12-01T12:00:00Z" };
const click = async (name: string) => fireEvent.click(await screen.findByRole("button", { name }));

it("检查后展示纯文本，取消不会升级，确认只提交目标版本", async () => {
  const bodies: unknown[] = [];
  const api = mockApi((path, options) => {
    if (path.endsWith("/latest")) return release;
    if (options.method === "POST") {
      bodies.push(JSON.parse(String(options.body)));
      return { version: release.version, previous_version: status.current_version, status: "downloading" };
    }
    return status;
  });
  render(<SystemUpdatePage api={api} refresh={0} />);
  await screen.findByText("v0.3.0");
  await click("检查更新");
  expect(await screen.findByText(release.notes)).toBeTruthy();
  await click("立即升级");
  await click("取消");
  expect(bodies).toHaveLength(0);
  await click("立即升级");
  await click("确认升级");
  await screen.findByText("正在下载更新");
  expect(bodies).toEqual([{ version: "v0.4.0" }]);
});

it("断网后可重试，未安装更新服务时仍可查看日志", async () => {
  let fail = true;
  const api = mockApi((path) => {
    if (!path.endsWith("/latest")) return { ...status, enabled: false, reason: "需要安装更新服务" };
    if (fail) throw new Error("网络不可用");
    return release;
  });
  render(<SystemUpdatePage api={api} refresh={0} />);
  await screen.findByText("需要安装更新服务");
  await click("检查更新");
  await screen.findByText(/网络不可用/);
  fail = false;
  await click("检查更新");
  expect(await screen.findByText(release.notes)).toBeTruthy();
  expect(screen.queryByRole("button", { name: "立即升级" })).toBeNull();
});

it("返回页面后重连，恢复时展示旧版本和备份，不重发升级", async () => {
  let reads = 0, writes = 0;
  const api = mockApi((_, options) => {
    if (options.method === "POST") writes++;
    if (++reads === 2) throw new Error("服务重启");
    return { ...status, operation: {
      version: release.version, previous_version: status.current_version, backup: "/backups/test",
      status: reads === 1 ? "verifying" : "rolled_back",
    } };
  });
  render(<SystemUpdatePage api={api} refresh={0} />);
  await screen.findByText("正在验证服务");
  await screen.findByText(/正在自动重连/, {}, { timeout: 3000 });
  await screen.findByText("已回滚", {}, { timeout: 3000 });
  expect(screen.getByText("/backups/test")).toBeTruthy();
  expect(writes).toEqual(0);
});

it("同一版本、缺失资产和手工恢复状态均不允许安装", async () => {
  for (const [latest, operation] of [
    [{ ...release, version: status.current_version }, null],
    [{ ...release, installable: false }, null],
    [release, { status: "recovery_required", message: "请检查服务日志" }],
  ]) {
    const api = mockApi(path => path.endsWith("/latest") ? latest : { ...status, operation });
    const view = render(<SystemUpdatePage api={api} refresh={0} />);
    await screen.findByText(status.current_version);
    await click("检查更新");
    await screen.findByText(release.notes);
    expect(screen.queryByRole("button", { name: "立即升级" })).toBeNull();
    view.unmount();
  }
});

it("提交回执丢失时自动核实结果，不重复提交", async () => {
  let writes = 0, readsAfterSubmit = 0;
  const api = mockApi((path, options) => {
    if (path.endsWith("/latest")) return release;
    if (options.method === "POST") {
      writes++;
      throw new Error("回执丢失");
    }
    if (!writes) return status;
    if (!readsAfterSubmit++) throw new Error("重启中");
    return { ...status, current_version: release.version, operation: {
      version: release.version, previous_version: status.current_version, status: "succeeded",
    } };
  });
  render(<SystemUpdatePage api={api} refresh={0} />);
  await screen.findByText(status.current_version);
  await click("检查更新");
  await click("立即升级");
  await click("确认升级");
  await screen.findByText("升级成功", {}, { timeout: 3000 });
  expect(screen.queryByText("回执丢失")).toBeNull();
  expect(writes).toEqual(1);
});
