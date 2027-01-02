import { act, fireEvent, screen, within } from "@testing-library/react";
import { createRoot } from "react-dom/client";
import { afterEach, beforeEach, expect, it, vi } from "vitest";

// Capture the real root created by main.tsx so each simulated page load can unmount it.
vi.mock("react-dom/client", async (original) => {
  const client = await original<typeof import("react-dom/client")>();
  return { ...client, createRoot: vi.fn(client.createRoot) };
});

const saved = "stackpier-master-key";

async function loadApp(fetch: typeof globalThis.fetch) {
  vi.stubGlobal("fetch", fetch);
  await act(async () => { await import("../../src/main"); });
}

beforeEach(() => {
  vi.resetModules();
  vi.mocked(createRoot).mockClear();
  document.body.innerHTML = '<div id="root"></div>';
  history.replaceState(null, "", "/");
  localStorage.clear();
  sessionStorage.clear();
  vi.stubGlobal("matchMedia", () => ({ matches: false, addEventListener() {}, removeEventListener() {} }));
  vi.stubGlobal("scrollTo", vi.fn());
});

afterEach(() => {
  vi.unstubAllEnvs();
  const root = vi.mocked(createRoot).mock.results.at(-1)?.value;
  act(() => root?.unmount());
  localStorage.clear();
  sessionStorage.clear();
  document.body.replaceChildren();
});

it("原型入口直接加载备份管理，保留已有密钥且不请求后端", async () => {
  vi.stubEnv("MODE", "prototype");
  localStorage.setItem(saved, "legacy");
  sessionStorage.setItem(saved, "session-key");
  const fetch = vi.fn<typeof globalThis.fetch>();
  await loadApp(fetch);
  await screen.findByRole("link", { name: "每日业务备份" });
  expect(location.hash).toBe("#/backups/plans");
  expect(screen.getByRole("combobox", { name: "备份原型场景" })).toBeTruthy();
  expect(screen.queryByRole("button", { name: "输入访问密钥" })).toBeNull();
  expect(localStorage.getItem(saved)).toBe("legacy");
  expect(sessionStorage.getItem(saved)).toBe("session-key");
  expect(fetch).not.toHaveBeenCalled();
});

it("启动时只删除旧版长期密钥，不用它验证或恢复会话", async () => {
  localStorage.setItem(saved, "legacy");
  localStorage.setItem("unrelated", "keep");
  const fetch = vi.fn<typeof globalThis.fetch>(async () => Response.json({ data: { valid: true } }));
  await loadApp(fetch);
  await screen.findByRole("dialog", { name: "输入访问密钥" });
  expect(fetch).not.toHaveBeenCalled();
  expect(localStorage.getItem(saved)).toBeNull();
  expect(sessionStorage.getItem(saved)).toBeNull();
  expect(localStorage.getItem("unrelated")).toBe("keep");
});

it("从备份管理查看挂载状态，仅在核对范围并确认后发起操作", async () => {
  history.replaceState(null, "", "/#/backups/storage");
  sessionStorage.setItem(saved, "session-key");
  const requests: string[] = [];
  await loadApp(async (path, options) => {
    if (path === "/api/v1/auth/verify") return Response.json({ data: { valid: true } });
    if (path === "/api/v1/backup-storage") return Response.json({ data: {
      primary: { id: "primary", path: "/private", status: "ready", free_bytes: 2147483648, min_free_bytes: 1073741824, applied_sequence: 4 },
      destinations: [{ id: "copy", kind: "mount", status: "unavailable", reason: "mount_changed" }], limits: {},
    } });
    if (path === "/api/v1/backup-storage/reconcile-preview") {
      expect(new Headers(options?.headers).has("Idempotency-Key")).toBe(false);
      return Response.json({ data: { confirm_token: "token", blockers: [], warnings: [], scope: { store_id: "primary" } } });
    }
    if (path === "/api/v1/backup-storage/reconcile") {
      expect(new Headers(options?.headers).get("Idempotency-Key")).toMatch(/^[a-f0-9-]{36}$/);
      expect(JSON.parse(String(options?.body))).toEqual({ confirm_token: "token" });
      requests.push(String(path));
      return Response.json({ data: { operation_id: "op" } });
    }
    if (path === "/api/v1/backup-operations/op") return Response.json({ data: { operation_id: "op", kind: "reconcile", status: "succeeded" } });
    return Response.json({ data: [] });
  });
  expect(await screen.findByRole("link", { name: "备份管理" })).toBeTruthy();
  expect(await screen.findByText("/private")).toBeTruthy();
  expect(await screen.findByText(/挂载身份已变化/)).toBeTruthy();
  fireEvent.click(screen.getByRole("button", { name: "核对索引" }));
  const confirm = await screen.findByRole("button", { name: "确认核对" });
  expect(requests).toHaveLength(0);
  fireEvent.click(confirm);
  await screen.findByText("核对索引成功");
  expect(screen.queryByRole("heading", { name: "操作进度" })).toBeNull();
  expect(requests).toHaveLength(1);
});

it("恢复已保存的密钥，退出会话后关闭在途请求并清除密钥", async () => {
  sessionStorage.setItem(saved, "session-key");
  const fetch = vi.fn<typeof globalThis.fetch>(async (path, options) => {
    if (path === "/api/v1/servers") return new Promise<Response>((_resolve, reject) => {
      options?.signal?.addEventListener("abort", () => reject(options.signal?.reason), { once: true });
    });
    return Response.json({ data: path === "/api/v1/auth/verify" ? { valid: true } : [] });
  });
  await loadApp(fetch);
  const logout = await screen.findByRole("button", { name: "退出会话" });
  const overviewRequest = fetch.mock.calls.find(([path, options]) => path === "/api/v1/servers" && !options?.signal?.aborted);
  const options = overviewRequest?.[1];
  expect(new Headers(options?.headers).get("Authorization")).toBe("Bearer session-key");
  expect(options?.signal?.aborted).toBe(false);
  fireEvent.click(logout);
  const dialog = await screen.findByRole("dialog", { name: "输入访问密钥" });
  expect(within(dialog).getByPlaceholderText<HTMLInputElement>("输入 master_key").value).toBe("");
  expect(sessionStorage.getItem(saved)).toBeNull();
  expect(options?.signal?.aborted).toBe(true);
});

it("恢复收到 401 时显示失效提示，清除旧值并接受新的密钥", async () => {
  sessionStorage.setItem(saved, "revoked");
  await loadApp(async (path, options) => {
    if (path !== "/api/v1/auth/verify") return Response.json({ data: [] });
    return new Headers(options?.headers).get("Authorization") === "Bearer new-key"
      ? Response.json({ data: { valid: true } })
      : Response.json({ error: { code: "UNAUTHORIZED" } }, { status: 401 });
  });
  const dialog = await screen.findByRole("dialog", { name: "输入访问密钥" });
  expect(within(dialog).getByText("当前密钥已失效。请输入新的访问密钥。")).toBeTruthy();
  expect(sessionStorage.getItem(saved)).toBeNull();
  fireEvent.change(within(dialog).getByPlaceholderText("输入 master_key"), { target: { value: " new-key " } });
  fireEvent.click(within(dialog).getByRole("button", { name: "验证密钥" }));
  await screen.findByRole("button", { name: "退出会话" });
  expect(sessionStorage.getItem(saved)).toBe("new-key");
  expect(localStorage.getItem(saved)).toBeNull();
});

it("网络中断时保留密钥，在页面重试后恢复会话", async () => {
  sessionStorage.setItem(saved, "remembered");
  let offline = true;
  await loadApp(async (path) => {
    if (offline) throw new TypeError("offline");
    return Response.json({ data: path === "/api/v1/auth/verify" ? { valid: true } : [] });
  });
  expect((await screen.findByRole("alert")).textContent).toContain("无法访问 StackPier 服务");
  expect(sessionStorage.getItem(saved)).toBe("remembered");
  offline = false;
  fireEvent.click(screen.getByRole("button", { name: "重试验证" }));
  await screen.findByRole("button", { name: "退出会话" });
});

it("先前页面迟到的 401 不会清除当前标签页刚保存的密钥", async () => {
  sessionStorage.setItem(saved, "old-key");
  let finish!: (response: Response) => void;
  const pending = new Promise<Response>((resolve) => { finish = resolve; });
  await loadApp(() => pending);
  expect(screen.getByRole("status").textContent).toContain("正在验证已保存的访问密钥");
  sessionStorage.setItem(saved, "replacement-key");
  await act(async () => finish(Response.json({}, { status: 401 })));
  await screen.findByRole("dialog", { name: "输入访问密钥" });
  expect(sessionStorage.getItem(saved)).toBe("replacement-key");
  expect(screen.queryByRole("button", { name: "退出会话" })).toBeNull();
});

it("快速跳转仅在已接入时可用，按名称查找资源并通过键盘打开详情", async () => {
  sessionStorage.setItem(saved, "session-key");
  await loadApp(async path => {
    if (path === "/api/v1/auth/verify") return Response.json({ data: { valid: true } });
    if (path === "/api/v1/project-templates") return Response.json({ data: [{ template_name: "web #1" }] });
    return Response.json({ data: [] });
  });
  await screen.findByRole("button", { name: "退出会话" });
  fireEvent.keyDown(window, { key: "k", ctrlKey: true });
  const search = within(await screen.findByRole("dialog", { name: "快速跳转" }));
  const input = search.getByRole("combobox");
  fireEvent.change(input, { target: { value: "web" } });
  await search.findByRole("option", { name: /web #1/ });
  fireEvent.keyDown(input, { key: "Enter" });
  expect(location.hash).toBe("#/project-templates/web%20%231");
  expect(screen.queryByRole("dialog", { name: "快速跳转" })).toBeNull();
  fireEvent.click(screen.getByRole("button", { name: "退出会话" }));
  fireEvent.keyDown(window, { key: "k", ctrlKey: true });
  expect(screen.queryByRole("dialog", { name: "快速跳转" })).toBeNull();
});

it("主动退出先询问导航守卫，拒绝保留会话，确认仅询问一次", async () => {
  sessionStorage.setItem(saved, "session-key");
  history.replaceState(null, "", "/#/servers");
  await loadApp(async path => Response.json({ data: path === "/api/v1/auth/verify" ? { valid: true } : [] }));
  const logout = await screen.findByRole("button", { name: "退出会话" });
  let allow = false;
  const guard = vi.fn((event: Event) => { if (!allow) event.preventDefault(); });
  window.addEventListener("stackpier:before-navigate", guard);
  try {
    fireEvent.click(logout);
    expect(sessionStorage.getItem(saved)).toBe("session-key");
    expect(location.hash).toBe("#/servers");
    allow = true;
    fireEvent.click(logout);
    await screen.findByRole("dialog", { name: "输入访问密钥" });
    expect(sessionStorage.getItem(saved)).toBeNull();
    expect(location.hash).toBe("#/overview");
    expect(guard).toHaveBeenCalledTimes(2);
  } finally { window.removeEventListener("stackpier:before-navigate", guard); }
});

it("认证失效不询问放弃草稿，清空密钥并退出", async () => {
  sessionStorage.setItem(saved, "session-key");
  history.replaceState(null, "", "/#/servers");
  let revoked = false;
  await loadApp(async path => {
    if (path === "/api/v1/auth/verify") return Response.json({ data: { valid: true } });
    if (revoked) return Response.json({ error: { code: "UNAUTHORIZED" } }, { status: 401 });
    return Response.json({ data: [] });
  });
  await screen.findByRole("button", { name: "退出会话" });
  const guard = vi.fn((event: Event) => event.preventDefault());
  window.addEventListener("stackpier:before-navigate", guard);
  try {
    revoked = true;
    fireEvent.click(screen.getByRole("button", { name: "刷新" }));
    await screen.findByText("当前密钥已失效。请输入新的访问密钥。");
    expect(sessionStorage.getItem(saved)).toBeNull();
    expect(localStorage.getItem(saved)).toBeNull();
    expect(guard).not.toHaveBeenCalled();
  } finally { window.removeEventListener("stackpier:before-navigate", guard); }
});
