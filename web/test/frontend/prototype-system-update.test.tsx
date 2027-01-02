import { act, fireEvent, screen, within } from "@testing-library/react";
import { afterEach, beforeAll, expect, it, vi } from "vitest";
import type { Api } from "../../src/api";
import { createBackupApi } from "../../src/prototype-backups";
import type { LocalBackupSnapshot, LocalUpdateStatus, ReleaseInfo } from "../../src/prototype-system-update";
import { SystemUpdatePage } from "../../src/system-update";
import { render } from "./render-notifications";

// Keep lazy release-notes chunk initialization out of timing-sensitive assertions.
beforeAll(async () => {
  await import("../../src/release-notes");
});

afterEach(() => {
  vi.useRealTimers();
  vi.unstubAllGlobals();
});

const json = (body: object) => ({
  headers: { "Content-Type": "application/json" },
  body: JSON.stringify(body),
});

async function flushMicrotasks() {
  await act(async () => {
    await Promise.resolve();
    await Promise.resolve();
    await Promise.resolve();
  });
}

async function advancePoll(ms: number) {
  await act(async () => {
    await vi.advanceTimersByTimeAsync(ms);
  });
  await flushMicrotasks();
}

function stubNoFetch() {
  const fetchMock = vi.fn(() => {
    throw new Error("Unexpected network fetch in prototype mode");
  });
  vi.stubGlobal("fetch", fetchMock);
  return fetchMock;
}

it("常规场景渲染本地发行说明，完整推进升级生命周期并与工作负载备份隔离", async () => {
  const fetchMock = stubNoFetch();
  vi.useFakeTimers();
  const api = createBackupApi("normal");

  const workloadBackupsBefore = (await api<{ id: string }[]>("/workload-backups")).data;
  expect(workloadBackupsBefore.length).toBeGreaterThan(0);

  render(<SystemUpdatePage api={api} refresh={0} />);
  await flushMicrotasks();

  expect(screen.getByText("v0.11.20")).toBeTruthy();
  expect(screen.getByText("v0.12.0")).toBeTruthy();
  expect(screen.getByText("有新版本")).toBeTruthy();

  // Local GFM Markdown release notes rendered cleanly without unsafe elements.
  const notes = document.querySelector(".update-notes")!;
  expect(screen.getByRole("heading", { name: "核心更新（本地合成样例）" })).toBeTruthy();
  expect(screen.getByRole("cell", { name: "本机快照" })).toBeTruthy();
  expect(notes.querySelector("img, script, iframe")).toBeNull();
  const link = screen.getByRole("link", { name: "StackPier v0.12.0" });
  expect(link.getAttribute("href")).toBe("https://github.com/kongshan4219/stackpier/releases/tag/v0.12.0");

  // Cancel leaves version unchanged.
  fireEvent.click(screen.getByRole("button", { name: "立即升级" }));
  expect(screen.getByRole("dialog")).toBeTruthy();
  fireEvent.click(screen.getByRole("button", { name: "取消" }));
  expect(screen.queryByRole("dialog")).toBeNull();

  // Confirm upgrade and step through all phases.
  fireEvent.click(screen.getByRole("button", { name: "立即升级" }));
  fireEvent.click(screen.getByRole("button", { name: "确认升级" }));
  await flushMicrotasks();
  expect(screen.getByText("正在下载更新")).toBeTruthy();

  await advancePoll(1500); // t=1500ms: backing_up
  expect(screen.getByText("正在备份")).toBeTruthy();

  await advancePoll(1500); // t=3000ms: installing
  expect(screen.getByText("正在安装")).toBeTruthy();

  await advancePoll(1500); // t=4500ms: restart disconnect
  expect(screen.getByText(/管理端暂时断开，正在自动重连/)).toBeTruthy();

  await advancePoll(1500); // t=6000ms: reconnected verifying
  expect(screen.getByText("正在验证服务")).toBeTruthy();
  expect(screen.queryByText(/管理端暂时断开，正在自动重连/)).toBeNull();

  await advancePoll(1500); // t=7500ms: succeeded
  expect(screen.getByText("升级成功")).toBeTruthy();
  expect(screen.getByText("已是最新版本")).toBeTruthy();
  expect(screen.getByRole("button", { name: "重新加载控制台" })).toBeTruthy();
  expect(screen.queryByRole("button", { name: "立即升级" })).toBeNull();

  // New pre-upgrade snapshot created in local update backups; workload backups untouched.
  const localBackups = (await api<LocalBackupSnapshot[]>("/system/update/backups")).data;
  expect(localBackups[0]).toMatchObject({ version: "v0.11.20", has_templates: true, can_restore: true, can_delete: true });
  const workloadBackupsAfter = (await api<{ id: string }[]>("/workload-backups")).data;
  expect(workloadBackupsAfter).toEqual(workloadBackupsBefore);
  expect(fetchMock).not.toHaveBeenCalled();
});

it("空数据场景呈现已是最新版本与空本机快照，直接提交升级返回 409", async () => {
  const fetchMock = stubNoFetch();
  const api = createBackupApi("empty");
  render(<SystemUpdatePage api={api} refresh={0} />);

  expect(await screen.findByText("已是最新版本")).toBeTruthy();
  expect(screen.queryByRole("button", { name: "立即升级" })).toBeNull();
  fireEvent.click(screen.getByRole("button", { name: "查看备份" }));
  expect(await screen.findByText("暂无本机备份。")).toBeTruthy();

  await expect(api("/system/update", { method: "POST", ...json({ version: "v0.12.0" }) })).rejects.toMatchObject({
    status: 409,
    code: "CONFLICT",
  });
  expect(fetchMock).not.toHaveBeenCalled();
});

it("更新服务不可用、局部检查失败重试与全局读取失败分别呈现正确状态", async () => {
  const fetchMock = stubNoFetch();

  // update-unavailable
  const unavailableApi = createBackupApi("update-unavailable");
  const unavailableView = render(<SystemUpdatePage api={unavailableApi} refresh={0} />);
  expect(await screen.findByText(/本机更新服务不可用/)).toBeTruthy();
  expect(await screen.findByRole("heading", { name: "核心更新（本地合成样例）" })).toBeTruthy();
  expect(screen.queryByRole("button", { name: "立即升级" })).toBeNull();
  expect(screen.queryByRole("button", { name: "查看备份" })).toBeNull();
  await expect(unavailableApi("/system/update/backups")).rejects.toMatchObject({ status: 503, code: "UPDATE_UNAVAILABLE" });
  await expect(unavailableApi("/system/update", { method: "POST", ...json({ version: "v0.12.0" }) })).rejects.toMatchObject({ status: 503 });
  unavailableView.unmount();

  // partial: first latest check fails with 502, manual retry succeeds
  const partialApi = createBackupApi("partial");
  const partialView = render(<SystemUpdatePage api={partialApi} refresh={0} />);
  expect(await screen.findByText(/无法从发行源读取最新正式版/)).toBeTruthy();
  expect(screen.getByText("点击「检查更新」重试。")).toBeTruthy();
  fireEvent.click(screen.getByRole("button", { name: "检查更新" }));
  expect(await screen.findByRole("heading", { name: "核心更新（本地合成样例）" })).toBeTruthy();
  expect(screen.getByRole("button", { name: "立即升级" })).toBeTruthy();
  partialView.unmount();

  // error: global 503 read failure
  const errorApi = createBackupApi("error");
  render(<SystemUpdatePage api={errorApi} refresh={0} />);
  expect(await screen.findByText("读取失败")).toBeTruthy();
  expect(screen.getByRole("button", { name: "重新读取状态" })).toBeTruthy();
  expect(fetchMock).not.toHaveBeenCalled();
});

it("版本不兼容与跨存储版本场景正确提示并阻断不合法升级和恢复", async () => {
  const fetchMock = stubNoFetch();
  vi.useFakeTimers();

  // update-incompatible
  const incompatApi = createBackupApi("update-incompatible");
  const view1 = render(<SystemUpdatePage api={incompatApi} refresh={0} />);
  await flushMicrotasks();
  expect(screen.getByText("v0.5.8")).toBeTruthy();
  expect(screen.getByText(/本次为跨版本升级/)).toBeTruthy();
  expect(screen.getByText(/请核对发行版的程序、安装脚本和校验文件/)).toBeTruthy();
  expect(screen.queryByRole("button", { name: "立即升级" })).toBeNull();
  fireEvent.click(screen.getByRole("button", { name: "查看备份" }));
  await flushMicrotasks();
  expect(screen.getByText(/证书快照与当前实例不兼容/)).toBeTruthy();
  expect(screen.getByText(/已使用业务备份/)).toBeTruthy();
  expect(screen.getByText(/v0\.6\.0 起采用 UUID 模板目录/)).toBeTruthy();
  for (const btn of screen.getAllByRole("button", { name: "回滚" })) {
    expect(btn.hasAttribute("disabled")).toBe(true);
  }
  await expect(incompatApi("/system/update", { method: "POST", ...json({ version: "v0.12.0" }) })).rejects.toMatchObject({ status: 409 });
  view1.unmount();

  // legacy cross-version upgrade locks pre-v0.6.0 snapshots after success
  const legacyApi = createBackupApi("legacy");
  render(<SystemUpdatePage api={legacyApi} refresh={0} />);
  await flushMicrotasks();
  expect(screen.getByText("v0.5.8")).toBeTruthy();
  fireEvent.click(screen.getByRole("button", { name: "立即升级" }));
  expect(screen.getByRole("dialog").textContent).toMatch(/跨版本升级.*不能回滚/);
  fireEvent.click(screen.getByRole("button", { name: "确认升级" }));
  await flushMicrotasks();
  await advancePoll(1500);
  await advancePoll(1500);
  await advancePoll(1500);
  await advancePoll(1500);
  await advancePoll(1500);
  expect(screen.getByText("升级成功")).toBeTruthy();
  const afterBackups = (await legacyApi<LocalBackupSnapshot[]>("/system/update/backups")).data;
  expect(afterBackups.every((item) => !item.can_restore)).toBe(true);
  expect(fetchMock).not.toHaveBeenCalled();
});

it("区分升级失败、已自动回滚与需要人工恢复终态", async () => {
  const fetchMock = stubNoFetch();
  vi.useFakeTimers();

  // failed
  const failedApi = createBackupApi("failed");
  const vFailed = render(<SystemUpdatePage api={failedApi} refresh={0} />);
  await flushMicrotasks();
  fireEvent.click(screen.getByRole("button", { name: "立即升级" }));
  fireEvent.click(screen.getByRole("button", { name: "确认升级" }));
  await flushMicrotasks();
  for (let i = 0; i < 5; i++) await advancePoll(1500);
  expect(screen.getByText("升级失败")).toBeTruthy();
  expect((await failedApi<LocalUpdateStatus>("/system/update")).data.current_version).toBe("v0.11.20");
  vFailed.unmount();

  // update-rollback
  const rollbackApi = createBackupApi("update-rollback");
  const vRollback = render(<SystemUpdatePage api={rollbackApi} refresh={0} />);
  await flushMicrotasks();
  fireEvent.click(screen.getByRole("button", { name: "立即升级" }));
  fireEvent.click(screen.getByRole("button", { name: "确认升级" }));
  await flushMicrotasks();
  await advancePoll(1500); // backing_up
  await advancePoll(1500); // installing
  await advancePoll(1500); // disconnect
  await advancePoll(1500); // verifying
  await advancePoll(1500); // rolling_back (7500ms)
  expect(screen.getByText("正在回滚")).toBeTruthy();
  await advancePoll(1500); // rolled_back (9000ms)
  expect(screen.getByText("已回滚")).toBeTruthy();
  expect((await rollbackApi<LocalUpdateStatus>("/system/update")).data.current_version).toBe("v0.11.20");
  const rollbackOp = (await rollbackApi<LocalUpdateStatus>("/system/update")).data.operation!;
  expect(rollbackOp.backup).toMatch(/^\/opt\/stackpier-server\/backups\/[a-f0-9]{32}$/);
  vRollback.unmount();

  // update-recovery blocks subsequent upgrade and backup writes
  const recoveryApi = createBackupApi("update-recovery");
  render(<SystemUpdatePage api={recoveryApi} refresh={0} />);
  await flushMicrotasks();
  fireEvent.click(screen.getByRole("button", { name: "立即升级" }));
  fireEvent.click(screen.getByRole("button", { name: "确认升级" }));
  await flushMicrotasks();
  for (let i = 0; i < 6; i++) await advancePoll(1500);
  expect(screen.getByText("需要人工恢复")).toBeTruthy();
  expect(screen.queryByRole("button", { name: "立即升级" })).toBeNull();
  await expect(recoveryApi("/system/update", { method: "POST", ...json({ version: "v0.12.0" }) })).rejects.toMatchObject({ status: 409 });
  await expect(recoveryApi("/system/update/backups/a1b2c3d4e5f60718293a4b5c6d7e8f01", { method: "DELETE" })).rejects.toMatchObject({ status: 409 });
  await expect(recoveryApi("/system/update/backups/a1b2c3d4e5f60718293a4b5c6d7e8f01/restore", { method: "POST", ...json({ version: "v0.11.19" }) })).rejects.toMatchObject({ status: 409 });
  expect(fetchMock).not.toHaveBeenCalled();
});

it("本机快照支持查看、删除确认、受保护阻断、回滚条件检查与结果回查", async () => {
  const fetchMock = stubNoFetch();
  vi.useFakeTimers();

  const api = createBackupApi("normal");
  const view1 = render(<SystemUpdatePage api={api} refresh={0} />);
  await flushMicrotasks();
  fireEvent.click(screen.getByRole("button", { name: "查看备份" }));
  await flushMicrotasks();

  expect(screen.getByText(/6 份/)).toBeTruthy();
  expect(screen.getByText(/受保护的基线快照/)).toBeTruthy();
  expect(screen.getByText(/已使用业务备份/)).toBeTruthy();
  expect(screen.getByText(/证书快照与当前实例不兼容/)).toBeTruthy();
  expect(screen.getByText(/v0\.6\.0 起采用 UUID 模板目录/)).toBeTruthy();

  // Protected snapshot (index 5) has both actions disabled.
  const rows = document.querySelectorAll(".backup-row");
  expect(rows).toHaveLength(6);
  expect(within(rows[5] as HTMLElement).getByRole("button", { name: "删除" }).hasAttribute("disabled")).toBe(true);
  expect(within(rows[5] as HTMLElement).getByRole("button", { name: "回滚" }).hasAttribute("disabled")).toBe(true);

  // Cancel delete preserves snapshot; confirm deletes it.
  fireEvent.click(within(rows[1] as HTMLElement).getByRole("button", { name: "删除" }));
  fireEvent.click(screen.getByRole("button", { name: "取消" }));
  expect(document.querySelectorAll(".backup-row")).toHaveLength(6);

  fireEvent.click(within(rows[1] as HTMLElement).getByRole("button", { name: "删除" }));
  fireEvent.click(screen.getByRole("button", { name: "确认删除" }));
  await flushMicrotasks();
  expect(screen.getByText("本机备份已删除")).toBeTruthy();
  expect(document.querySelectorAll(".backup-row")).toHaveLength(5);

  // Direct API rejects protected and incompatible snapshots.
  await expect(api("/system/update/backups/f60718293a4b5c6d7e8f060606060606", { method: "DELETE" })).rejects.toMatchObject({ status: 409 });
  await expect(api("/system/update/backups/d4e5f60718293a4b5c6d7e8f04040404/restore", { method: "POST", ...json({ version: "v0.9.4" }) }))
    .rejects.toMatchObject({ status: 409, details: { reason: "backup_generation_unsupported" } });
  await expect(api("/system/update/backups/c3d4e5f60718293a4b5c6d7e8f030303/restore", { method: "POST", ...json({ version: "v0.10.2" }) }))
    .rejects.toMatchObject({ status: 409, details: { reason: "certificate_snapshot_invalid" } });

  // Rollback v0.11.19 displays reconciliation warning and progresses to succeeded.
  fireEvent.click(within(document.querySelectorAll(".backup-row")[0] as HTMLElement).getByRole("button", { name: "回滚" }));
  expect(screen.getByRole("dialog").textContent).toMatch(/回滚后请先核对索引/);
  fireEvent.click(screen.getByRole("button", { name: "确认回滚" }));
  await flushMicrotasks();
  expect(screen.getByText("正在备份当前状态")).toBeTruthy();

  await advancePoll(1500); // installing
  expect(screen.getByText("正在回滚")).toBeTruthy();
  await advancePoll(1500); // disconnect
  expect(screen.getByText(/管理端暂时断开，正在自动重连/)).toBeTruthy();
  await advancePoll(1500); // verifying
  expect(screen.getByText("正在验证服务")).toBeTruthy();
  await advancePoll(1500); // succeeded
  expect(screen.getByText("回滚成功")).toBeTruthy();
  expect((await api<LocalUpdateStatus>("/system/update")).data.current_version).toBe("v0.11.19");
  view1.unmount();

  // Manual rollback auto-restores original version in update-rollback scene.
  const rbApi = createBackupApi("update-rollback");
  render(<SystemUpdatePage api={rbApi} refresh={0} />);
  await flushMicrotasks();
  fireEvent.click(screen.getByRole("button", { name: "查看备份" }));
  await flushMicrotasks();
  fireEvent.click(within(document.querySelectorAll(".backup-row")[0] as HTMLElement).getByRole("button", { name: "回滚" }));
  fireEvent.click(screen.getByRole("button", { name: "确认回滚" }));
  await flushMicrotasks();
  for (let i = 0; i < 5; i++) await advancePoll(1500);
  expect(screen.getByText("回滚失败，已恢复原状态")).toBeTruthy();
  expect((await rbApi<LocalUpdateStatus>("/system/update")).data.current_version).toBe("v0.11.20");
  expect(fetchMock).not.toHaveBeenCalled();
});

it("review 场景在回执丢失后只读核实结果，不重复提交 POST", async () => {
  const fetchMock = stubNoFetch();
  vi.useFakeTimers();
  const baseApi = createBackupApi("review");
  let postCount = 0;
  const trackingApi: Api = async (path, options) => {
    if (options?.method === "POST") postCount++;
    return baseApi(path, options);
  };

  render(<SystemUpdatePage api={trackingApi} refresh={0} />);
  await flushMicrotasks();
  fireEvent.click(screen.getByRole("button", { name: "立即升级" }));
  fireEvent.click(screen.getByRole("button", { name: "确认升级" }));
  await flushMicrotasks();

  expect(screen.getByText(/提交回执未收到，正在重新连接并核实更新结果/)).toBeTruthy();
  expect(postCount).toBe(1);

  await advancePoll(1500); // backing_up (reconciled!)
  expect(screen.getByText("正在备份")).toBeTruthy();
  expect(postCount).toBe(1);

  await advancePoll(1500); // installing
  await advancePoll(1500); // disconnect
  await advancePoll(1500); // verifying
  await advancePoll(1500); // succeeded
  expect(screen.getByText("升级成功")).toBeTruthy();
  expect(postCount).toBe(1);
  expect(fetchMock).not.toHaveBeenCalled();
});

it("只读场景拒绝写入，重载重建恢复初始样例，严格校验输入与拒绝未模拟写操作", async () => {
  const fetchMock = stubNoFetch();

  // readonly
  const roApi = createBackupApi("readonly");
  render(<SystemUpdatePage api={roApi} refresh={0} readOnly />);
  expect(await screen.findByText("v0.11.20")).toBeTruthy();
  expect(screen.queryByRole("button", { name: "立即升级" })).toBeNull();
  fireEvent.click(screen.getByRole("button", { name: "查看备份" }));
  await screen.findByText(/6 份/);
  for (const btn of screen.getAllByRole("button", { name: /回滚|删除/ })) {
    expect(btn.hasAttribute("disabled")).toBe(true);
  }
  await expect(roApi("/system/update", { method: "POST", ...json({ version: "v0.12.0" }) })).rejects.toMatchObject({ status: 403 });
  await expect(roApi("/system/update/backups/a1b2c3d4e5f60718293a4b5c6d7e8f01", { method: "DELETE" })).rejects.toMatchObject({ status: 403 });

  // Reset / reload creates clean state independent of mutations.
  const api = createBackupApi("normal");
  await api("/system/update/backups/b2c3d4e5f60718293a4b5c6d7e8f0202", { method: "DELETE" });
  expect((await api<LocalBackupSnapshot[]>("/system/update/backups")).data).toHaveLength(5);
  expect((await createBackupApi("normal")<LocalBackupSnapshot[]>("/system/update/backups")).data).toHaveLength(6);
  expect((await createBackupApi("normal")<ReleaseInfo>("/system/update/latest")).data.version).toBe("v0.12.0");

  // Input validation (400 / 404 / 409).
  await expect(api("/system/update?force=1", { method: "POST", ...json({ version: "v0.12.0" }) })).rejects.toMatchObject({ status: 400 });
  await expect(api("/system/update", { method: "POST", ...json({ version: "v0.12.0-pre" }) })).rejects.toMatchObject({ status: 400 });
  await expect(api("/system/update", { method: "POST", ...json({ version: "v0.12.0", script: "evil" }) })).rejects.toMatchObject({ status: 400 });
  await expect(api("/system/update", { method: "POST", ...json({ version: "v0.12.0", url: "https://example.com" }) })).rejects.toMatchObject({ status: 400 });
  await expect(api("/system/update/backups/invalid-id", { method: "DELETE" })).rejects.toMatchObject({ status: 400 });
  await expect(api("/system/update/backups/00000000000000000000000000000000", { method: "DELETE" })).rejects.toMatchObject({ status: 404 });
  await expect(api("/system/update/backups/a1b2c3d4e5f60718293a4b5c6d7e8f01/restore", { method: "POST", ...json({ version: "v0.11.18" }) })).rejects.toMatchObject({ status: 409 });

  // Unsimulated writes explicitly rejected with 501.
  await expect(api("/system/update/custom", { method: "POST" })).rejects.toMatchObject({ status: 501, code: "NOT_SIMULATED" });
  await expect(api("/system/update/backups", { method: "POST" })).rejects.toMatchObject({ status: 501, code: "NOT_SIMULATED" });
  await expect(api("/system/update/backups/a1b2c3d4e5f60718293a4b5c6d7e8f01/extra", { method: "POST" })).rejects.toMatchObject({ status: 501, code: "NOT_SIMULATED" });
  expect(fetchMock).not.toHaveBeenCalled();
});
