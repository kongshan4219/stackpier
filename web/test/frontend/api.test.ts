import { describe, expect, it, vi } from "vitest";
import { jsonBody, makeApi } from "../../src/api";

function respond(response: Response) {
  const fetch = vi.fn<typeof globalThis.fetch>().mockResolvedValue(response);
  vi.stubGlobal("fetch", fetch);
  return fetch;
}

describe("API 请求与错误反馈", () => {
  it("提交 Bearer 凭据和 JSON 正文，接受带 +json 的响应", async () => {
    const fetch = respond(new Response('{"data":{"valid":true}}', {
      headers: { "Content-Type": "application/vnd.stackpier+json; charset=utf-8" },
    }));
    const result = await makeApi("test-only")("/example", { method: "POST", ...jsonBody({ limit: 3 }) });
    expect(result.data).toEqual({ valid: true });
    const [url, options] = fetch.mock.calls[0];
    expect(url).toBe("/api/v1/example");
    expect(options).toMatchObject({ method: "POST", body: '{"limit":3}', cache: "no-store", redirect: "manual" });
    const headers = new Headers(options?.headers);
    expect(headers.get("Authorization")).toBe("Bearer test-only");
    expect(headers.get("Content-Type")).toBe("application/json");
    expect(headers.get("Accept")).toBe("application/json");
  });

  it("401 通知会话过期，并保留后端的错误码和结构化详情", async () => {
    const expired = vi.fn();
    respond(Response.json({ error: { code: "UNAUTHORIZED", message: "凭据无效", details: { reason: "expired" } } }, { status: 401 }));
    await expect(makeApi("old", expired)("/tasks")).rejects.toMatchObject({
      status: 401, code: "UNAUTHORIZED", message: "凭据无效", details: { reason: "expired" },
    });
    expect(expired).toHaveBeenCalledTimes(1);
  });

  it.each([
    [new Response(null, { status: 302 }), "UNEXPECTED_REDIRECT", "重定向"],
    [new Response(null, { status: 405, headers: { Allow: "GET" } }), "HTTP_ERROR", "允许的方法为 GET"],
    [new Response("<html></html>", { status: 502 }), "HTTP_ERROR", "HTTP 502"],
    [new Response("{", { headers: { "Content-Type": "application/json" } }), "INVALID_RESPONSE", "响应格式异常"],
    [Response.json({ meta: {} }), "INVALID_RESPONSE", "响应格式异常"],
  ] as const)("拒绝异常响应 %#，返回可显示的诊断", async (response, code, message) => {
    respond(response);
    await expect(makeApi()("/servers")).rejects.toMatchObject({ code, message: expect.stringContaining(message) });
  });

  it("连接失败时给出网络诊断", async () => {
    vi.stubGlobal("fetch", vi.fn().mockRejectedValue(new TypeError("offline")));
    await expect(makeApi()("/servers")).rejects.toMatchObject({
      status: 0, code: "NETWORK_ERROR", message: "无法访问 StackPier 服务，请检查网络或稍后重试。",
    });
  });

  it.each(["session", "request"] as const)("%s 取消时，保留取消原因", async (cancel) => {
    const session = new AbortController();
    const request = new AbortController();
    const error = new DOMException("取消请求", "AbortError");
    vi.stubGlobal("fetch", vi.fn((_url, options: RequestInit) => new Promise((_resolve, reject) => {
      options.signal!.addEventListener("abort", () => reject(options.signal!.reason), { once: true });
    })));
    const pending = makeApi("key", undefined, session.signal)("/tasks", { signal: request.signal });
    (cancel === "session" ? session : request).abort(error);
    await expect(pending).rejects.toBe(error);
  });
});
