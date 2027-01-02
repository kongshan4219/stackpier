import { fireEvent, screen, waitFor } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { ApiError, type Api } from "../../src/api";
import { WorkloadsPage } from "../../src/instance-workloads";
import { createBackupApi } from "../../src/prototype-backups";
import { ServersPage } from "../../src/servers";
import type { Metric, Server } from "../../src/types";
import { render } from "./render-notifications";

vi.mock("../../src/code-editor", async () => {
  const React = await import("react");
  return {
    default: ({ source, readOnly, onChange }: { source: { initialValue: string }; readOnly: boolean; onChange: (v: string) => void }) => {
      const [value, setValue] = React.useState(source.initialValue);
      React.useEffect(() => { setValue(source.initialValue); }, [source.initialValue]);
      return (
        <textarea
          aria-label="代码编辑器"
          readOnly={readOnly}
          value={value}
          onChange={(e) => {
            setValue(e.target.value);
            onChange(e.target.value);
          }}
        />
      );
    },
  };
});

afterEach(() => {
  vi.useRealTimers();
  vi.unstubAllGlobals();
  sessionStorage.clear();
});

const json = (body: object) => ({
  headers: { "Content-Type": "application/json" },
  body: JSON.stringify(body),
});

async function post<T>(api: Api, path: string, body: object = {}) {
  return (await api<T>(path, { method: "POST", ...json(body) })).data;
}

it("新建服务器校验参数并同步反映在工作负载编辑器及详情中，探测后产生多盘监控", async () => {
  const api = createBackupApi("normal");

  await expect(
    post(api, "/servers", { name: "bad", host: "10.0.2.1", port: 70000, username: "root", auth_type: "password", ssh_secret: "pw", managed_root: "/opt/sp" }),
  ).rejects.toMatchObject({ status: 400, code: "VALIDATION_ERROR", details: { field: "port", reason: "out_of_range" } });

  await expect(
    post(api, "/servers", { name: "bad", host: "10.0.2.1", port: 22, username: "root", auth_type: "password", ssh_secret: "pw", managed_root: "/" }),
  ).rejects.toMatchObject({ status: 400, code: "VALIDATION_ERROR", details: { field: "managed_root", reason: "forbidden_root" } });

  await expect(
    post(api, "/servers", { name: "", host: "10.0.2.1", port: 22, username: "root", auth_type: "password", ssh_secret: "pw", managed_root: "/opt/sp" }),
  ).rejects.toMatchObject({ status: 400, code: "VALIDATION_ERROR", details: { field: "name", reason: "required" } });

  const created = await post<Server>(api, "/servers", {
    name: "新建原型主机",
    host: "10.0.2.9",
    port: 22,
    username: "root",
    auth_type: "password",
    ssh_secret: "secret-not-stored",
    managed_root: "/opt/stackpier",
  });
  expect(created.status).toBe("unknown");
  expect("ssh_secret" in created).toBe(false);

  // New server is visible in WorkloadsPage creation dialog.
  const workloadsView = render(<WorkloadsPage api={api} refresh={0} />);
  fireEvent.click(await screen.findByRole("button", { name: "新建工作负载" }));
  expect(await screen.findByRole("option", { name: "新建原型主机" })).toBeTruthy();
  workloadsView.unmount();

  // Probe unknown -> online, producing multi-disk monitoring data.
  const probed = await post<Server>(api, `/servers/${created.id}/probe`);
  expect(probed.status).toBe("online");
  expect(probed.host_key_fingerprint).toMatch(/^SHA256:prototype-/);
  const latest = (await api<Metric>(`/servers/${created.id}/metrics/latest`)).data;
  expect(latest.disks?.length).toBeGreaterThanOrEqual(2);
  const history = (await api<Metric[]>(`/servers/${created.id}/metrics?from=${encodeURIComponent(new Date(Date.now() - 3600_000).toISOString())}&to=${encodeURIComponent(new Date().toISOString())}&step=60s`)).data;
  expect(history.length).toBeGreaterThan(0);

  // Editing an existing server's name propagates to workload detail.
  await api<Server>("/servers/application", { method: "PATCH", ...json({ name: "应用主机-已改名" }) });
  render(<WorkloadsPage api={api} refresh={0} selectedId="web" />);
  expect(await screen.findByRole("link", { name: "应用主机-已改名" })).toBeTruthy();

  // Changing host/port/managed_root on a server with deployed workload conflicts.
  await expect(
    api("/servers/application", { method: "PATCH", ...json({ port: 2222 }) }),
  ).rejects.toMatchObject({ status: 409, code: "CONFLICT", details: { server_id: "application" } });
});

it("离线探测同步标记工作负载，主机指纹变更后需确认新指纹再探测", async () => {
  const api = createBackupApi("normal");

  const offlineHost = await post<Server>(api, "/servers", {
    name: "离线测试机",
    host: "node.offline.local",
    port: 22,
    username: "root",
    auth_type: "password",
    ssh_secret: "pw",
    managed_root: "/opt/stackpier",
  });
  await expect(post(api, `/servers/${offlineHost.id}/probe`)).rejects.toMatchObject({
    status: 502,
    code: "SSH_CONNECT_FAILED",
  });
  expect((await api<Server>(`/servers/${offlineHost.id}`)).data.status).toBe("offline");

  // Existing offline server backup keeps workload server_offline.
  await expect(post(api, "/servers/backup/probe")).rejects.toMatchObject({ status: 502, code: "SSH_CONNECT_FAILED" });
  expect((await api<{ observed_state: string }>("/workloads/db-backup")).data.observed_state).toBe("server_offline");

  // Host key mismatch flow on a server with no deployed workloads.
  const rotateHost = await post<Server>(api, "/servers", {
    name: "指纹轮换机",
    host: "10.0.3.1",
    port: 22,
    username: "root",
    auth_type: "password",
    ssh_secret: "pw",
    managed_root: "/opt/stackpier",
  });
  const firstProbe = await post<Server>(api, `/servers/${rotateHost.id}/probe`);
  await api(`/servers/${rotateHost.id}`, { method: "PATCH", ...json({ host: "10.0.3.2" }) });
  await expect(post(api, `/servers/${rotateHost.id}/probe`)).rejects.toMatchObject({
    status: 409,
    code: "SSH_HOSTKEY_MISMATCH",
    details: { expected_fingerprint: firstProbe.host_key_fingerprint },
  });
  await expect(post(api, `/servers/${rotateHost.id}/trust-host-key`, { confirm_change: false })).rejects.toMatchObject({
    status: 400,
    code: "VALIDATION_ERROR",
  });
  const trusted = await post<Server>(api, `/servers/${rotateHost.id}/trust-host-key`, { confirm_change: true });
  expect(trusted.host_key_fingerprint).not.toBe(firstProbe.host_key_fingerprint);
  const secondProbe = await post<Server>(api, `/servers/${rotateHost.id}/probe`);
  expect(secondProbe.status).toBe("online");
});

it("服务器详情与工作负载入口共享同一内存目录树并支持全部文件操作及多字节下载", async () => {
  const api = createBackupApi("normal");
  const base = "/servers/application/files/";

  const resolved = await post<{ path: string }>(api, base + "resolve", { workload_id: "web" });
  expect(resolved.path).toBe("/opt/stackpier/workloads/web");

  // Edit compose.yaml from server entry path.
  const target = resolved.path + "/compose.yaml";
  const initial = await post<{ text: string; version: string }>(api, base + "read", { path: target });
  const updatedText = initial.text + "# 中文注释测试\n";
  const prep = await post<{ operation_id: string }>(api, base + "prepare", {
    action: "save",
    path: target,
    version: initial.version,
  });
  await api(base + "upload", {
    method: "POST",
    headers: { "X-Operation-ID": prep.operation_id, "Content-Type": "application/octet-stream" },
    body: new Blob([updatedText]),
  });

  // Read back through ServersPage mounted via workload shortcut.
  render(<ServersPage api={api} refresh={0} selectedId="application" files="web" />);
  expect(await screen.findByText("compose.yaml")).toBeTruthy();
  const after = await post<{ text: string; version: string }>(api, base + "read", { path: target });
  expect(after.text).toBe(updatedText);
  expect(after.version).not.toBe(initial.version);

  // Download returns exact UTF-8 byte length.
  const listing = await post<{ entries: { name: string; size: number }[] }>(api, base + "list", { path: resolved.path });
  const composeEntry = listing.entries.find((e) => e.name === "compose.yaml")!;
  const dl = (await api<Response>(base + "download", {
    method: "POST",
    headers: { Accept: "application/octet-stream", "Content-Type": "application/json" },
    body: JSON.stringify({ path: target, version: after.version }),
  })).data;
  expect(dl).toBeInstanceOf(Response);
  expect(dl.headers.get("Content-Length")).toBe(String(composeEntry.size));
  expect(await dl.text()).toBe(updatedText);

  // Create, mkdir, copy, move, chmod, chown, follow, delete.
  for (const [action, payload] of [
    ["mkdir", { path: resolved.path + "/sub" }],
    ["create", { path: resolved.path + "/sub/a.txt" }],
    ["copy", { path: resolved.path + "/sub/a.txt", destination: resolved.path + "/sub/b.txt" }],
    ["move", { path: resolved.path + "/sub/b.txt", destination: resolved.path + "/sub/c.txt" }],
    ["chmod", { path: resolved.path + "/sub/c.txt", mode: "0600" }],
    ["chown", { path: resolved.path + "/sub/c.txt", uid: 1000, gid: 1000 }],
    ["delete", { path: resolved.path + "/sub" }],
  ] as const) {
    const p = await post<{ operation_id: string }>(api, base + "prepare", { action, ...payload });
    await post(api, base + "commit", { operation_id: p.operation_id });
    const status = await post<{ status: string }>(api, base + "result", { operation_id: p.operation_id });
    expect(status.status).toBe("completed");
  }

  const followed = await post<{ path: string; entry: { kind: string } }>(api, base + "follow", {
    path: "/opt/stackpier/current-workload",
  });
  expect(followed.entry.kind).toBe("directory");
  expect(followed.path.startsWith("/opt/stackpier/workloads/")).toBe(true);
});

it("演练权限不足、版本冲突保留草稿并重读保存，以及未保存离开守卫", async () => {
  const api = createBackupApi("normal");
  const base = "/servers/application/files/";
  const dir = "/opt/stackpier/workloads/web";

  // Permission denied directory & read-only file.
  await expect(post(api, base + "list", { path: "/etc/restricted" })).rejects.toMatchObject({
    status: 403,
    code: "REMOTE_PERMISSION_DENIED",
  });
  await expect(
    post(api, base + "prepare", { action: "save", path: dir + "/immutable.conf" }),
  ).rejects.toMatchObject({
    status: 403,
    code: "REMOTE_PERMISSION_DENIED",
  });

  // Conflict flow via UI on conflict.conf.
  const confirmMock = vi.fn().mockReturnValue(false);
  vi.stubGlobal("confirm", confirmMock);

  render(<ServersPage api={api} refresh={0} selectedId="application" files="web" />);
  fireEvent.click(await screen.findByText("conflict.conf"));
  const editor = await screen.findByRole<HTMLTextAreaElement>("textbox", { name: "代码编辑器" });
  const original = await post<{ text: string; version: string }>(api, base + "read", { path: dir + "/conflict.conf" });
  expect(original.version).toBe("v1");
  const draftText = original.text + "# 本地草稿修改\n";
  fireEvent.change(editor, { target: { value: draftText } });

  // Save triggers first-time conflict on conflict.conf and retains draft.
  fireEvent.click(await screen.findByRole("button", { name: "保存" }));
  fireEvent.click(await screen.findByRole("button", { name: "确认覆盖" }));
  await screen.findByText(/版本冲突/);
  expect(editor.value).toBe(draftText);

  // Re-read confirms discard and fetches v2, then second save succeeds.
  confirmMock.mockReturnValueOnce(true);
  fireEvent.click(screen.getByRole("button", { name: "重新读取" }));
  await waitFor(() => expect(editor.value).toContain("远端并发更新"));
  fireEvent.click(screen.getByRole("button", { name: "保存" }));
  fireEvent.click(await screen.findByRole("button", { name: "确认覆盖" }));
  await screen.findByText("已保存，未触发重启或重新部署。");
});

it("未保存文件草稿会阻止导航，确认放弃后允许离开", async () => {
  const api = createBackupApi("normal");
  const confirmMock = vi.fn().mockReturnValueOnce(false).mockReturnValueOnce(true);
  vi.stubGlobal("confirm", confirmMock);

  render(<ServersPage api={api} refresh={0} selectedId="application" files="web" />);
  fireEvent.click(await screen.findByText("compose.yaml"));
  const editor = await screen.findByRole<HTMLTextAreaElement>("textbox", { name: "代码编辑器" });
  fireEvent.change(editor, { target: { value: "services:\n  edited: {}\n" } });

  const firstEvent = new Event("stackpier:before-navigate", { cancelable: true });
  window.dispatchEvent(firstEvent);
  expect(firstEvent.defaultPrevented).toBe(true);
  expect(confirmMock).toHaveBeenCalledTimes(1);

  const secondEvent = new Event("stackpier:before-navigate", { cancelable: true });
  window.dispatchEvent(secondEvent);
  expect(secondEvent.defaultPrevented).toBe(false);
  expect(confirmMock).toHaveBeenCalledTimes(2);
});

it("整机删除预检阻断、过期令牌、离线失败、销毁仅清记录、正常卸载、空机和失败场景", async () => {
  vi.useFakeTimers();

  // 1. Edge blocked by sync_targets_exist.
  const api = createBackupApi("normal");
  const edgePrev = await post<{ delete_token?: string; blockers: { reason: string }[] }>(api, "/servers/edge/delete-preview");
  expect(edgePrev.delete_token).toBeUndefined();
  expect(edgePrev.blockers.some((b) => b.reason === "sync_targets_exist")).toBe(true);

  // 2. Build blocked by active_tasks (server_busy).
  const buildPrev = await post<{ delete_token?: string; blockers: { reason: string }[] }>(api, "/servers/build/delete-preview");
  expect(buildPrev.delete_token).toBeUndefined();
  expect(buildPrev.blockers.some((b) => b.reason === "server_busy")).toBe(true);

  // 3. Running backup batch creates backup_impact.claims on application.
  await post(api, "/backup-plans/daily/run");
  const claimedPrev = await post<{ delete_token: string; backup_impact: { claims: unknown[] } }>(api, "/servers/application/delete-preview");
  expect(claimedPrev.backup_impact.claims.length).toBeGreaterThan(0);
  await expect(
    api("/servers/application", {
      method: "DELETE",
      ...json({ confirm_server_name: "应用主机", delete_token: claimedPrev.delete_token, confirm_original_server_destroyed: false }),
    }),
  ).rejects.toMatchObject({ status: 409, code: "CONFLICT" });

  // Stale preview token rejected after state changes.
  vi.advanceTimersByTime(15_000);
  await api("/backup-batches"); // advance batch to completion
  await expect(
    api("/servers/application", {
      method: "DELETE",
      ...json({ confirm_server_name: "应用主机", delete_token: claimedPrev.delete_token, confirm_original_server_destroyed: false }),
    }),
  ).rejects.toMatchObject({ status: 409, code: "CONFLICT", details: { reason: "preview_stale" } });

  // 4. Online application uninstall succeeds.
  const appPrev = await post<{ delete_token: string }>(api, "/servers/application/delete-preview");
  const appDel = (await api<{ operation_id: string }>("/servers/application", {
    method: "DELETE",
    ...json({ confirm_server_name: "应用主机", delete_token: appPrev.delete_token, confirm_original_server_destroyed: false }),
  })).data;
  vi.advanceTimersByTime(3000);
  expect((await api(`/server-deletions/${appDel.operation_id}`)).data).toMatchObject({ status: "succeeded", result: "uninstalled" });
  await expect(api("/servers/application")).rejects.toMatchObject({ status: 404 });

  // 5. Offline backup non-destroyed fails at precheck; destroyed clears records_only.
  const backupPrev = await post<{ delete_token: string }>(api, "/servers/backup/delete-preview");
  const backupFail = (await api<{ operation_id: string }>("/servers/backup", {
    method: "DELETE",
    ...json({ confirm_server_name: "备份节点", delete_token: backupPrev.delete_token, confirm_original_server_destroyed: false }),
  })).data;
  vi.advanceTimersByTime(1500);
  expect((await api(`/server-deletions/${backupFail.operation_id}`)).data).toMatchObject({
    status: "failed",
    phase: "precheck",
    reason: "precheck_failed",
  });
  const backupPrev2 = await post<{ delete_token: string }>(api, "/servers/backup/delete-preview");
  const backupOk = (await api<{ operation_id: string }>("/servers/backup", {
    method: "DELETE",
    ...json({ confirm_server_name: "备份节点", delete_token: backupPrev2.delete_token, confirm_original_server_destroyed: true }),
  })).data;
  vi.advanceTimersByTime(1500);
  expect((await api(`/server-deletions/${backupOk.operation_id}`)).data).toMatchObject({ status: "succeeded", result: "records_only" });

  // 6. Empty staging returns no_remote_work.
  const stagingPrev = await post<{ delete_token: string }>(api, "/servers/staging/delete-preview");
  const stagingOk = (await api<{ operation_id: string }>("/servers/staging", {
    method: "DELETE",
    ...json({ confirm_server_name: "预发主机", delete_token: stagingPrev.delete_token, confirm_original_server_destroyed: false }),
  })).data;
  vi.advanceTimersByTime(1500);
  expect((await api(`/server-deletions/${stagingOk.operation_id}`)).data).toMatchObject({ status: "succeeded", result: "no_remote_work" });

  // 7. Unknown deletion op returns 404.
  await expect(api("/server-deletions/does-not-exist")).rejects.toMatchObject({ status: 404 });

  // 8. Failed scene fails during uninstall.
  const failApi = createBackupApi("failed");
  const failPrev = await post<{ delete_token: string }>(failApi, "/servers/application/delete-preview");
  const failDel = (await failApi<{ operation_id: string }>("/servers/application", {
    method: "DELETE",
    ...json({ confirm_server_name: "应用主机", delete_token: failPrev.delete_token, confirm_original_server_destroyed: false }),
  })).data;
  vi.advanceTimersByTime(2000);
  expect((await failApi(`/server-deletions/${failDel.operation_id}`)).data).toMatchObject({
    status: "failed",
    phase: "uninstall",
    reason: "uninstall_unverified",
  });
});

it("场景隔离、只读、空数据、读取失败、未模拟写操作拒绝且零真实网络请求", async () => {
  const fetch = vi.fn();
  vi.stubGlobal("fetch", fetch);

  expect((await createBackupApi("empty")<Server[]>("/servers")).data).toEqual([]);
  await expect(createBackupApi("error")("/servers")).rejects.toMatchObject({ status: 503 });
  await expect(createBackupApi("readonly")("/servers/application/probe", { method: "POST" })).rejects.toMatchObject({ status: 403 });
  await expect(createBackupApi("normal")("/servers/application/unknown-action", { method: "POST" })).rejects.toMatchObject({
    status: 501,
    code: "NOT_SIMULATED",
  });
  await expect(createBackupApi("normal")("/server-deletions/op", { method: "POST" })).rejects.toBeInstanceOf(ApiError);

  // Fresh instance restores initial server list and file contents.
  const a = createBackupApi("normal");
  await apiUpdate();
  async function apiUpdate() {
    await a("/servers/application", { method: "PATCH", ...json({ name: "临时名称" }) });
  }
  expect((await createBackupApi("normal")<Server>("/servers/application")).data.name).toBe("应用主机");
  expect(fetch).not.toHaveBeenCalled();
});
