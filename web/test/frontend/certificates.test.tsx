import { fireEvent, screen, waitFor } from "@testing-library/react";
import { render } from "./render-notifications";
import { expect, it, vi } from "vitest";
import { ApiError, makeApi } from "../../src/api";
import { CertificatesPage } from "../../src/certificates";
import { mockApi } from "./component-api";

it.each([
  ["dns_query_timeout", /查询超时.*53/],
  ["dns_query_failed", /查询失败.*代理/],
  ["dns_timeout", /生效超时.*TXT/],
] as const)("执行详情说明 DNS 故障 %s", async (reason, message) => {
  const api = mockApi(() => ({ id: "r1", action: "issue", status: "failed", stages: [], reason }));
  render(<CertificatesPage api={api} refresh={0} selectedId="runs:r1" />);
  expect((await screen.findByText(message)).className).toContain("project-warning");
});

const click = async (name: string) => fireEvent.click(await screen.findByRole("button", { name }));
const fill = async (name: string, value: string) => fireEvent.change(await screen.findByLabelText(name), { target: { value } });
const version = { id: "v3", domains: ["example.org"], fingerprint_sha256: "0123aabb", key_algorithm: "ec_p256" };
const scope = { name: "站点", directory_name: "example.org", paths: { directory: "/tmp/cert/example.org" },
  primary_domain: "example.org", additional_domains: [], dns_bindings: [], candidate: version };
const preview = { scope, confirm_token: "proof", warnings: [], blockers: [], expires_at: "2099-01-01T00:00:00Z" };
const settings = { publish_supported: true, check_time: "02:00", webhook_ids: [], available_webhook_ids: [], revision: 1 };

it("导入先只读预览，提交丢失响应仅按原键查证，私钥不出现在预览或地址", async () => {
  let key = "";
  const posts: string[] = [];
  const api = mockApi((path, options) => {
    if (path === "/certificate-settings") return settings;
    if (!options.method && path.startsWith("/certificates?")) return [];
    if (path.startsWith("/certificate-requests/")) {
      expect(path).toBe("/certificate-requests/" + key);
      return { status: 202, resource_id: "cert", run_id: "run" };
    }
    posts.push(path);
    const body = JSON.parse(String(options.body));
    expect(body.private_key_pem).toBe("SECRET");
    if (path.endsWith("/preview")) return preview;
    key = new Headers(options.headers).get("Idempotency-Key") ?? "";
    expect(body.confirm_token).toBe("proof");
    throw new ApiError(0, "NETWORK_ERROR", "");
  });
  render(<CertificatesPage api={api} refresh={0} />);
  await click("导入证书");
  await fill("证书名称", "站点");
  await fill("完整证书链 PEM", "CHAIN");
  await fill("私钥 PEM", "SECRET");
  await click("预览导入");
  await screen.findByText("0123aabb");
  expect(screen.queryByDisplayValue("SECRET")).toBeNull();
  expect(posts).toEqual(["/certificates/import/preview"]);
  await click("确认导入");
  await waitFor(() => expect(location.hash).toBe("#/certificates/runs:run"));
  expect(posts).toEqual(["/certificates/import/preview", "/certificates/import"]);
  expect(key).toMatch(/^[\da-f-]{36}$/);
  expect(JSON.stringify([localStorage,sessionStorage,location.href])).not.toContain("SECRET");
});

it("待核实执行不提供重新签发，核实仅携带原执行修订", async () => {
  const writes: unknown[] = [];
  const api = mockApi((path, options) => {
    if (path === "/certificate-runs/r1") return { id: "r1", action: "issue", status: "needs_review", stage: "order",
      revision: 7, stages: [], retryable_stages: ["issuance"], reason: "outcome_unknown" };
    writes.push([path, JSON.parse(String(options.body))]);
    return { run_id: "next" };
  });
  render(<CertificatesPage api={api} refresh={0} selectedId="runs:r1" />);
  await click("核实原执行");
  expect(screen.queryByRole("button", { name: /重试/ })).toBeNull();
  expect(writes).toEqual([["/certificate-runs/r1/reconcile", { revision: 7, stage: "order" }]]);
});

it("仅以 Bearer 请求公开 PEM 下载", async () => {
  const fetch = vi.fn(async () => new Response("PUBLIC", { headers: { "Content-Type": "application/x-pem-file" } }));
  vi.stubGlobal("fetch", fetch);
  const r = await makeApi("auth-token")<Response>("/certificates/c/versions/v/fullchain", { headers: { Accept: "application/x-pem-file" } });
  expect(await r.data.text()).toBe("PUBLIC");
  expect(fetch).toHaveBeenCalledWith("/api/v1/certificates/c/versions/v/fullchain", expect.objectContaining({ headers: expect.any(Headers) }));
});
it("申请表内登记凭据不会提前预览，泛域追加根域保留，按区单独选用", async () => {
  const credentials = [{ id: "first", name: "首选", enabled: true }];
  const posts: string[] = [];
  let input: Record<string, unknown> = {};
  const api = mockApi((path, options) => {
    if (path === "/certificate-settings") return settings;
    if (path === "/certificate-accounts") return [{ id: "a", name: "主账号", status: "active", environment: "production" }];
    if (path === "/cloudflare/credentials" && !options.method) return credentials;
    if (path === "/cloudflare/credentials/first/zones") return [{ name: "other.org", id: "z", status: "active" }];
    if (!options.method) return [];
    posts.push(path);
    input = JSON.parse(String(options.body));
    if (path === "/cloudflare/credentials") {
      const token = { id: "second", name: "备用", enabled: true };
      credentials.push(token);
      return token;
    }
    return { ...preview, blockers: ["path_conflict"], confirm_token: undefined };
  });
  render(<CertificatesPage api={api} refresh={0} />);
  await screen.findByText("暂无证书");
  await click("申请证书");
  await fill("证书名称", "站点");
  await fill("主域名", "example.org");
  await fill("附加域名", "other.org");
  fireEvent.click(screen.getByLabelText("同时申请泛域名"));
  await screen.findByRole("option", { name: /主账号/ });
  await fill("ACME 账户", "a");
  await click("新增凭据");
  await fill("凭据名称", "备用");
  await fill("API Token", "private-token");
  await click("保存凭据");
  await screen.findByRole("option", { name: "备用" });
  expect(posts).toEqual(["/cloudflare/credentials"]);
  expect(screen.queryByDisplayValue("private-token")).toBeNull();
  await click("按 Zone 指定凭据");
  await screen.findByRole("option", { name: "other.org" });
  await fill("Zone 1", "z");
  await click("预览申请");
  await screen.findByText(/目录已被占用/);
  expect((screen.getByRole("button", { name: "确认申请" }) as HTMLButtonElement).disabled).toBe(true);
  expect(input).toMatchObject({ primary_domain: "example.org", additional_domains: ["other.org", "*.example.org"],
    default_credential_id: "second", dns_bindings: [{ zone_id: "z", credential_id: "first" }] });
});

it("受理无证据时保留按原键查询入口，禁止再次写入", async () => {
  const calls: string[] = [];
  const api = mockApi((path, options) => {
    if (path === "/certificate-settings") return settings;
    if (options.method) { calls.push(path); throw new ApiError(0, "NETWORK_ERROR", ""); }
    if (path.startsWith("/certificate-requests/")) { calls.push(path); return { status: 0 }; }
    return [];
  });
  render(<CertificatesPage api={api} selectedId="credentials" refresh={0} />);
  await click("新增凭据");
  await fill("凭据名称", "站点");
  await fill("API Token", "unknown-secret");
  await click("保存凭据");
  await click("查询原请求");
  await waitFor(() => expect(calls.length).toBe(3));
  expect(calls[1]).toMatch(/^\/certificate-requests\//);
  expect(calls[2]).toBe(calls[1]);
  expect(screen.queryByDisplayValue("unknown-secret")).toBeNull();
});

it("非加密且非回环地址禁止输入 Cloudflare Token 或私钥", async () => {
  vi.stubGlobal("location", { protocol: "http:", hostname: "example.org" });
  const api = mockApi(path => path === "/certificate-settings" ? settings : []);
  const first = render(<CertificatesPage api={api} selectedId="credentials" refresh={0} />);
  await click("新增凭据");
  expect((screen.getByLabelText("API Token") as HTMLInputElement).disabled).toBe(true);
  first.unmount();
  render(<CertificatesPage api={api} refresh={0} />);
  await screen.findByText("暂无证书");
  await click("导入证书");
  expect((screen.getByLabelText("私钥 PEM") as HTMLTextAreaElement).disabled).toBe(true);
});

it("彻底删除必须精确匹配目录名，不接受显示名或额外空格", async () => {
  const cert = { ...scope, id: "c", source: "import", revision: 2, current_version: version, current_version_id: "v3" };
  let submitted: object | undefined;
  const api = mockApi((path, options) => {
    if (path.includes("/versions")) return [];
    if (path.endsWith("/preview")) return preview;
    if (options.method) { submitted = JSON.parse(String(options.body)); return { run_id: "delete" }; }
    return cert;
  });
  render(<CertificatesPage api={api} selectedId="list:c" refresh={0} />);
  await click("彻底删除");
  await click("预览彻底删除");
  const confirm = await screen.findByRole("button", { name: "确认彻底删除" }) as HTMLButtonElement;
  for (const value of ["站点", "example.org "]) {
    await fill("输入完整目录名以确认", value);
    expect(confirm.disabled).toBe(true);
  }
  await fill("输入完整目录名以确认", "example.org");
  fireEvent.click(confirm);
  await waitFor(() => expect(submitted).toEqual({ revision: 2, confirm_token: "proof", confirm_directory_name: "example.org" }));
});
