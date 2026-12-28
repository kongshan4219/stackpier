import { fireEvent, screen } from "@testing-library/react";
import { render } from "./render-notifications";
import { beforeAll, expect, it } from "vitest";
import { SystemUpdatePage } from "../../src/system-update";
import { deferred, mockApi } from "./component-api";

// Keep markdown module initialization out of the request lifecycle assertions.
beforeAll(async () => { await import("../../src/release-notes"); });

const status = { current_version: "v0.3.0", enabled: true, self_update: true, operation: null };
const release = { version: "v0.4.0", newer: true, installable: true, notes: "<img src=x onerror=alert(1)>", published_at: "2026-12-01T12:00:00Z" };
const click = async (name: string) => fireEvent.click(await screen.findByRole("button", { name }));

it("进入、刷新页面和手动检查各读取一次正式版，离开页面取消未完成的请求", async () => {
  const pending = deferred<typeof release>();
  const signals: AbortSignal[] = [];
  const api = mockApi((path, options) => {
    expect(options.method ?? "GET").toBe("GET");
    if (path === "/system/update") return status;
    expect(path).toBe("/system/update/latest");
    signals.push(options.signal!);
    return signals.length === 3 ? pending.promise : { ...release, notes: `说明 ${signals.length}` };
  });
  const view = render(<SystemUpdatePage api={api} refresh={0} />);
  await screen.findByText("说明 1");
  view.rerender(<SystemUpdatePage api={api} refresh={1} />);
  await screen.findByText("说明 2");
  await click("检查更新");
  await screen.findByText("正在获取最新正式版…");
  expect(screen.getByRole("button", { name: "正在检查…" }).hasAttribute("disabled")).toBe(true);
  expect(screen.getByRole("button", { name: "查看备份" }).hasAttribute("disabled")).toBe(false);
  expect(signals).toHaveLength(3);
  view.unmount();
  expect(signals[2].aborted).toBe(true);
  pending.resolve(release);
});

it("自动展示 HTML 原文，取消不会升级，确认只提交目标版本", async () => {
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
  expect(await screen.findByText(release.notes)).toBeTruthy();
  await click("立即升级");
  expect(screen.getByRole("dialog").textContent).toMatch(/更新服务.*systemd/);
  await click("取消");
  expect(bodies).toHaveLength(0);
  await click("立即升级");
  await click("确认升级");
  await screen.findByText("正在下载更新");
  expect(bodies).toEqual([{ version: "v0.4.0" }]);
});

it("旧更新服务可查看备份和日志，但不能仅升级主程序", async () => {
  const api = mockApi(path => path.endsWith("/latest") ? release :
    { ...status, self_update: false, reason: "请管理员运行新版安装脚本" });
  render(<SystemUpdatePage api={api} refresh={0} />);
  await screen.findByText(/请管理员运行新版安装脚本/);
  await screen.findByText(release.notes);
  expect(screen.queryByRole("button", { name: "立即升级" })).toBeNull();
  expect(screen.getByRole("button", { name: "查看备份" })).toBeTruthy();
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
  await screen.findByText(/网络不可用/);
  fail = false;
  await click("检查更新");
  expect(await screen.findByText(release.notes)).toBeTruthy();
  expect(screen.queryByRole("button", { name: "立即升级" })).toBeNull();
});

it("返回页面后重连，恢复时展示旧版本和备份，不重发升级", async () => {
  let reads = 0, writes = 0;
  let checks = 0;
  const api = mockApi((path, options) => {
    if (path.endsWith("/latest")) {
      checks++;
      return release;
    }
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
  expect(checks).toBe(0);
  await screen.findByText("已回滚", {}, { timeout: 3000 });
  await screen.findByText(release.notes);
  expect(checks).toBe(1);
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
  await click("立即升级");
  await click("确认升级");
  await screen.findByText("升级成功", {}, { timeout: 3000 });
  expect(screen.queryByText("回执丢失")).toBeNull();
  expect(writes).toEqual(1);
});

async function renderNotes(notes: string) {
  const api = mockApi(path => path.endsWith("/latest") ? { ...release, notes } : status);
  const { container } = render(<SystemUpdatePage api={api} refresh={0} />);
  await screen.findByText(status.current_version);
  await screen.findByRole("heading", { name: "发行说明" });
  return container.querySelector(".update-notes")!;
}

it("将发行说明中的标题、列表、强调、代码、表格和链接排版", async () => {
  const notes = await renderNotes([
    "### 发行说明", "", "**从旧版升级前请先备份。**", "",
    "- [x] 检查 `db_path`", "- [ ] *升级*后验证服务", "",
    "> 保留项目模板", "", "```sh", "echo '<input>'", "```", "",
    "| 模块 | 版本 |", "| --- | --- |", "| 控制台 | v0.3.1 |", "",
    "[安装与升级说明](https://github.com/kongshan4219/stackpier/blob/v0.3.1/README.md#安装)",
  ].join("\n"));
  expect(notes.querySelector("strong")?.textContent).toBe("从旧版升级前请先备份。");
  expect(notes.querySelectorAll("li")).toHaveLength(2);
  expect(notes.querySelector("li code")?.textContent).toBe("db_path");
  expect(notes.querySelector("li")?.textContent).toContain("☑");
  expect(notes.querySelector("em")?.textContent).toBe("升级");
  expect(notes.querySelector("blockquote")?.textContent).toContain("保留项目模板");
  expect(notes.querySelector("pre code")?.textContent).toContain("echo '<input>'");
  expect(notes.querySelector("input")).toBeNull();
  expect(screen.getByRole("cell", { name: "控制台" })).toBeTruthy();
  const link = screen.getByRole("link", { name: "安装与升级说明" });
  expect(link.getAttribute("href")).toContain("https://github.com/kongshan4219/stackpier/blob/v0.3.1/README.md#");
  expect(link.getAttribute("target")).toBe("_blank");
  expect(link.getAttribute("rel")).toContain("noopener");
  expect(link.getAttribute("rel")).toContain("noreferrer");
});

it("不执行 HTML、不加载图片，非 HTTPS 或含凭据的链接仅显示文字", async () => {
  const unsafe = [
    "javascript:alert(1)", "JaVaScRiPt&#58;alert(1)", "data:text/html,attack", "//example.com",
    "http://example.com", "/api/v1/health", "#/servers", "https://user:pass@example.com", "file:///test",
    "https://[invalid", "https://user@example.com", "mailto:test@example.com",
  ];
  const notes = await renderNotes([
    "### 发行说明", "<script>alert(1)</script>", "",
    "<img src=x onerror=alert(1)>", "", '<a href="https://example.com">伪装</a>', "",
    "![图片说明](https://example.com/tracker.png)", "",
    ...unsafe.map((url, i) => " [不安全链接" + i + "](" + url + ") "),
    "", "https://github.com/kongshan4219/stackpier/releases",
  ].join("\n"));
  expect(notes.querySelector("script, img, iframe, svg, object, embed, [onerror]")).toBeNull();
  expect(notes.textContent).toContain("<script>alert(1)</script>");
  expect(notes.textContent).toContain("图片说明");
  unsafe.forEach((_, i) => expect(notes.textContent).toContain("不安全链接" + i));
  expect(notes.querySelectorAll("a")).toHaveLength(1);
  expect(notes.querySelector("a")?.href).toBe("https://github.com/kongshan4219/stackpier/releases");
});

it("普通文本保留原有换行", async () => {
  const notes = await renderNotes("### 发行说明\n\n第一行\n第二行");
  expect(notes.querySelector("p")?.textContent).toBe("第一行\n第二行");
});

it("空白日志保留占位提示", async () => {
  const api = mockApi(path => path.endsWith("/latest") ? { ...release, notes: "  \n " } : status);
  render(<SystemUpdatePage api={api} refresh={0} />);
  await screen.findByText(status.current_version);
  await screen.findByText("此版本未提供更新日志。");
});

const snapshot = {
  id: "abcd1234abcd1234abcd1234abcd1234", version: "v0.2.9", size_bytes: 1024,
  created_at: "2026-12-01T08:00:00Z", has_templates: true, can_delete: true, can_restore: true, reason: "",
};

it("M7 已使用时说明旧快照的回滚限制，仍可独立删除", async () => {
  const api = mockApi(path => path.endsWith("/latest") ? release : path.endsWith("/backups") ?
    [{ ...snapshot, version: "v0.6.1", can_restore: false, reason: "backup_generation_unsupported" }] : status);
  render(<SystemUpdatePage api={api} refresh={0} />);
  await click("查看备份");
  await screen.findByText(/已使用业务备份/);
  expect(screen.getByRole("button", { name: "回滚" }).hasAttribute("disabled")).toBe(true);
  expect(screen.getByRole("button", { name: "删除" }).hasAttribute("disabled")).toBe(false);
});

it("备份管理显示保护原因，仅在确认后删除指定快照并刷新", async () => {
  const deleted: string[] = [];
  const api = mockApi((path, options) => {
    if (path.endsWith("/latest")) throw new Error("正式版查询失败");
    if (options.method === "DELETE") {
      deleted.push(path);
      return { id: snapshot.id };
    }
    if (path.endsWith("/backups")) return deleted.length ? [] : [snapshot,
      { ...snapshot, id: "b".repeat(32), can_delete: false, can_restore: false, reason: "恢复中，已保护" }];
    return status;
  });
  render(<SystemUpdatePage api={api} refresh={0} />);
  await screen.findByText(/正式版查询失败/);
  await click("查看备份");
  await screen.findByText("恢复中，已保护");
  expect(screen.getAllByRole("button", { name: "删除" })[1].hasAttribute("disabled")).toBe(true);
  fireEvent.click(screen.getAllByRole("button", { name: "删除" })[0]);
  await click("取消");
  expect(deleted).toHaveLength(0);
  fireEvent.click(screen.getAllByRole("button", { name: "删除" })[0]);
  await click("确认删除");
  await screen.findByText("暂无本机备份。");
  expect(deleted).toEqual(["/system/update/backups/" + snapshot.id]);
});

it("手动回滚明确覆盖范围，回执丢失后只读核实结果", async () => {
  const writes: unknown[] = [];
  const api = mockApi((path, options) => {
    if (path.endsWith("/latest")) return release;
    if (path.endsWith("/backups")) return [snapshot];
    if (options.method === "POST") {
      writes.push([path, JSON.parse(String(options.body))]);
      throw new Error("回执丢失");
    }
    return writes.length ? { ...status, current_version: snapshot.version, operation: {
      kind: "restore", version: snapshot.version, previous_version: status.current_version, status: "succeeded",
    } } : status;
  });
  render(<SystemUpdatePage api={api} refresh={0} />);
  await click("查看备份");
  await click("回滚");
  await screen.findByText(/覆盖.*平台数据/);
  await click("确认回滚");
  await screen.findByText("回滚成功");
  expect(writes).toEqual([["/system/update/backups/" + snapshot.id + "/restore", { version: snapshot.version }]]);
  expect(screen.queryByText("回执丢失")).toBeNull();
});

it("旧版更新服务不可管理备份，仍可检查正式版", async () => {
  const api = mockApi(path => {
    if (path.endsWith("/backups")) throw new Error("请管理员重新运行安装脚本");
    return path.endsWith("/latest") ? release : status;
  });
  render(<SystemUpdatePage api={api} refresh={0} />);
  await click("查看备份");
  await screen.findByText(/请管理员重新运行安装脚本/);
  await screen.findByText(release.notes);
});

it("跨版本升级前明确提示不可回滚", async () => {
  const api = mockApi(path => path.endsWith("/latest") ? { ...release, version: "v0.6.0" } : { ...status, current_version: "v0.5.0" });
  render(<SystemUpdatePage api={api} refresh={0} />);
  await screen.findByText("v0.6.0");
  await click("立即升级");
  expect(screen.getByRole("dialog").textContent).toMatch(/跨版本升级.*不能回滚/);
});
