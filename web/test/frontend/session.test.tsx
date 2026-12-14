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
  vi.stubGlobal("matchMedia", () => ({ matches: false, addEventListener() {}, removeEventListener() {} }));
  vi.stubGlobal("scrollTo", vi.fn());
});

afterEach(() => {
  const root = vi.mocked(createRoot).mock.results.at(-1)?.value;
  act(() => root?.unmount());
  localStorage.clear();
  document.body.replaceChildren();
});

it("恢复已保存的密钥，退出会话后关闭在途请求并清除密钥", async () => {
  localStorage.setItem(saved, "session-key");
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
  expect(localStorage.getItem(saved)).toBeNull();
  expect(options?.signal?.aborted).toBe(true);
});

it("恢复收到 401 时显示失效提示，清除旧值并接受新的密钥", async () => {
  localStorage.setItem(saved, "revoked");
  await loadApp(async (path, options) => {
    if (path !== "/api/v1/auth/verify") return Response.json({ data: [] });
    return new Headers(options?.headers).get("Authorization") === "Bearer new-key"
      ? Response.json({ data: { valid: true } })
      : Response.json({ error: { code: "UNAUTHORIZED" } }, { status: 401 });
  });
  const dialog = await screen.findByRole("dialog", { name: "输入访问密钥" });
  expect(within(dialog).getByText("当前密钥已失效。请输入新的访问密钥。")).toBeTruthy();
  expect(localStorage.getItem(saved)).toBeNull();
  fireEvent.change(within(dialog).getByPlaceholderText("输入 master_key"), { target: { value: " new-key " } });
  fireEvent.click(within(dialog).getByRole("button", { name: "验证密钥" }));
  await screen.findByRole("button", { name: "退出会话" });
  expect(localStorage.getItem(saved)).toBe("new-key");
});

it("网络中断时保留密钥，在页面重试后恢复会话", async () => {
  localStorage.setItem(saved, "remembered");
  let offline = true;
  await loadApp(async (path) => {
    if (offline) throw new TypeError("offline");
    return Response.json({ data: path === "/api/v1/auth/verify" ? { valid: true } : [] });
  });
  expect((await screen.findByRole("alert")).textContent).toContain("无法访问 StackPier 服务");
  expect(localStorage.getItem(saved)).toBe("remembered");
  offline = false;
  fireEvent.click(screen.getByRole("button", { name: "重试验证" }));
  await screen.findByRole("button", { name: "退出会话" });
});

it("先前页面迟到的 401 不会清除其他页面刚保存的密钥", async () => {
  localStorage.setItem(saved, "old-key");
  let finish!: (response: Response) => void;
  const pending = new Promise<Response>((resolve) => { finish = resolve; });
  await loadApp(() => pending);
  expect(screen.getByRole("status").textContent).toContain("正在验证已保存的访问密钥");
  localStorage.setItem(saved, "other-tab-key");
  await act(async () => finish(Response.json({}, { status: 401 })));
  await screen.findByRole("dialog", { name: "输入访问密钥" });
  expect(localStorage.getItem(saved)).toBe("other-tab-key");
  expect(screen.queryByRole("button", { name: "退出会话" })).toBeNull();
});

it("快速跳转仅在已接入时可用，按名称查找资源并通过键盘打开详情", async () => {
  localStorage.setItem(saved, "session-key");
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
