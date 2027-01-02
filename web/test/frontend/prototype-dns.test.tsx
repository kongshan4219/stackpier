import { fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { ApiError, jsonBody, type Api } from "../../src/api";
import type { Credential, Zone } from "../../src/certificate-common";
import { DNSPage, type DNSRecord } from "../../src/dns";
import { createBackupApi } from "../../src/prototype-backups";

afterEach(() => {
  vi.useRealTimers();
  vi.unstubAllGlobals();
  location.hash = "";
  localStorage.clear();
  sessionStorage.clear();
});

const RESERVED_DOMAIN_RE = /(?:^|\.)example\.(?:org|net|test|invalid)$/i;

async function listRecords(api: Api, credId: string, zoneId: string, query = "") {
  return api<DNSRecord[]>(
    `/cloudflare/credentials/${encodeURIComponent(credId)}/zones/${encodeURIComponent(zoneId)}/records${query}`,
  );
}

it("共享 Cloudflare 凭据与区域样例，支持凭据/区域隔离且全部初始记录仅使用保留示例域名", async () => {
  const api = createBackupApi("normal");

  const creds = (await api<Credential[]>("/cloudflare/credentials")).data;
  expect(creds.map((c) => c.id)).toEqual(["cf-primary", "cf-staging", "cf-restricted"]);

  const zoneIdsByCred = new Map<string, string[]>();
  for (const cred of creds) {
    const zones = (await api<Zone[]>(`/cloudflare/credentials/${cred.id}/zones`)).data;
    zoneIdsByCred.set(
      cred.id,
      zones.map((z) => z.id),
    );
    for (const z of zones) {
      expect(RESERVED_DOMAIN_RE.test(z.name)).toBe(true);
      const recs = (await listRecords(api, cred.id, z.id)).data;
      for (const r of recs) {
        expect(RESERVED_DOMAIN_RE.test(r.name)).toBe(true);
        expect(RESERVED_DOMAIN_RE.test(r.zone_name)).toBe(true);
      }
    }
  }

  expect(zoneIdsByCred.get("cf-primary")).toEqual(["zone-example-org", "zone-example-net"]);
  expect(zoneIdsByCred.get("cf-staging")).toEqual(["zone-staging-example", "zone-pending-example"]);
  expect(zoneIdsByCred.get("cf-restricted")).toEqual(["zone-restricted-example", "zone-example-org"]);

  // Cross-credential zone access is rejected with 404.
  await expect(listRecords(api, "cf-primary", "zone-staging-example")).rejects.toMatchObject({
    status: 404,
    code: "NOT_FOUND",
  });
  await expect(listRecords(api, "cf-staging", "zone-example-org")).rejects.toMatchObject({
    status: 404,
    code: "NOT_FOUND",
  });
  await expect(listRecords(api, "cf-restricted", "zone-example-net")).rejects.toMatchObject({
    status: 404,
    code: "NOT_FOUND",
  });

  // Unknown credential returns 404.
  await expect(listRecords(api, "cf-missing", "zone-example-org")).rejects.toMatchObject({
    status: 404,
    code: "NOT_FOUND",
  });

  // Query filtering via API (?type=&q=).
  const filtered = await listRecords(api, "cf-primary", "zone-example-org", "?type=TXT&q=spf");
  expect(filtered.data.map((r) => r.id)).toEqual(["rec-org-spf-txt"]);
  expect(filtered.meta?.total).toBe(1);

  await expect(listRecords(api, "cf-primary", "zone-example-org", "?unknown=1")).rejects.toMatchObject({
    status: 400,
    code: "VALIDATION_ERROR",
  });
  await expect(listRecords(api, "cf-primary", "zone-example-org", "?type=BAD-TYPE")).rejects.toMatchObject({
    status: 400,
    code: "VALIDATION_ERROR",
  });

  // UI credential -> zone -> search -> filter -> clear -> refresh flow.
  render(<DNSPage api={api} refresh={0} />);
  const credSelect = await screen.findByLabelText("选择 Cloudflare 凭据");
  fireEvent.change(credSelect, { target: { value: "cf-primary" } });

  const zoneCards = await screen.findAllByRole("listitem");
  expect(zoneCards.map((c) => c.textContent)).toEqual(
    expect.arrayContaining([expect.stringContaining("example.org"), expect.stringContaining("example.net")]),
  );
  fireEvent.click(zoneCards.find((c) => c.textContent?.includes("example.org"))!);

  const table = await screen.findByRole("table", { name: "DNS 记录列表" });
  expect(within(table).getByText("www.example.org")).toBeTruthy();

  fireEvent.change(screen.getByLabelText("按记录类型筛选"), { target: { value: "CNAME" } });
  expect(within(screen.getByRole("table", { name: "DNS 记录列表" })).getByText("www.example.org")).toBeTruthy();
  expect(within(screen.getByRole("table", { name: "DNS 记录列表" })).queryByText("direct.example.org")).toBeNull();

  fireEvent.change(screen.getByLabelText("搜索 DNS 记录"), { target: { value: "no-such-record" } });
  expect(await screen.findByText("没有匹配的 DNS 记录")).toBeTruthy();
  fireEvent.click(screen.getByRole("button", { name: "清除筛选" }));
  expect(await screen.findByText("direct.example.org")).toBeTruthy();

  fireEvent.click(screen.getByRole("button", { name: "刷新" }));
  expect(await screen.findByText("direct.example.org")).toBeTruthy();
});

it("空区域与空场景正确展示，cf-staging 首次写入后升级为已确认写入", async () => {
  const emptyApi = createBackupApi("empty");
  const { unmount } = render(<DNSPage api={emptyApi} refresh={0} />);
  expect(await screen.findByText("暂无可用的 Cloudflare 凭据")).toBeTruthy();
  unmount();

  const api = createBackupApi("normal");
  expect((await api<Credential>("/cloudflare/credentials/cf-staging")).data.writable).toBe(false);

  render(<DNSPage api={api} refresh={0} selectedId="records:cf-staging:zone-pending-example" />);
  expect(await screen.findByText("该域名下暂无 DNS 记录")).toBeTruthy();

  // Create the first record in the empty pending zone.
  fireEvent.click(screen.getAllByRole("button", { name: "新增记录" })[0]);
  const dialog = await screen.findByRole("dialog");
  fireEvent.change(within(dialog).getByLabelText("名称（输入 @ 表示根域）"), { target: { value: "@" } });
  fireEvent.change(within(dialog).getByLabelText("IPv4 地址"), { target: { value: "203.0.113.77" } });
  fireEvent.click(within(dialog).getByRole("button", { name: "创建记录" }));

  const table = await screen.findByRole("table", { name: "DNS 记录列表" });
  expect(within(table).getByText("203.0.113.77")).toBeTruthy();
  expect((await api<Credential>("/cloudflare/credentials/cf-staging")).data.writable).toBe(true);
});

it("复用正式表单校验、服务器 IP 快捷填入、提交回查、冲突拒绝与失败保留输入", async () => {
  const api = createBackupApi("normal");
  render(<DNSPage api={api} refresh={0} selectedId="records:cf-primary:zone-example-org" />);
  await screen.findByRole("table", { name: "DNS 记录列表" });

  // Open create dialog and check outside-zone preview blocks submit.
  fireEvent.click(screen.getByRole("button", { name: "新增记录" }));
  const dialog = await screen.findByRole("dialog");
  const nameInput = within(dialog).getByLabelText("名称（输入 @ 表示根域）") as HTMLInputElement;
  fireEvent.change(nameInput, { target: { value: "other.invalid." } });
  expect(within(dialog).getByText(/不属于当前 Zone example\.org/)).toBeTruthy();
  expect((within(dialog).getByRole("button", { name: "创建记录" }) as HTMLButtonElement).disabled).toBe(true);

  // Invalid IPv4 fails validation and preserves user input.
  fireEvent.change(nameInput, { target: { value: "portal" } });
  const ipInput = within(dialog).getByLabelText("IPv4 地址") as HTMLInputElement;
  fireEvent.change(ipInput, { target: { value: "999.1.1.1" } });
  fireEvent.change(within(dialog).getByLabelText("备注（可选）"), { target: { value: "门户入口" } });
  fireEvent.click(within(dialog).getByRole("button", { name: "创建记录" }));
  expect(await within(dialog).findByRole("alert")).toHaveProperty("textContent", expect.stringContaining("IPv4"));
  expect(nameInput.value).toBe("portal");
  expect(ipInput.value).toBe("999.1.1.1");
  expect((within(dialog).getByLabelText("备注（可选）") as HTMLInputElement).value).toBe("门户入口");

  // Use server IP quick-fill (edge: 10.0.1.11) and submit with custom TTL.
  fireEvent.change(within(dialog).getByLabelText("从已登记服务器快捷填入 IP"), { target: { value: "10.0.1.11" } });
  expect(ipInput.value).toBe("10.0.1.11");
  fireEvent.change(within(dialog).getByLabelText("TTL"), { target: { value: "custom" } });
  fireEvent.change(within(dialog).getByLabelText("自定义 TTL（60–86400 秒）"), { target: { value: "90" } });
  fireEvent.click(within(dialog).getByRole("button", { name: "创建记录" }));

  // Readback from list.
  await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
  await screen.findByText("portal.example.org");
  const portalRow = within(screen.getByRole("table", { name: "DNS 记录列表" }))
    .getAllByRole("row")
    .find((r) => r.textContent?.includes("portal.example.org"))!;
  expect(portalRow.textContent).toContain("10.0.1.11");
  expect(portalRow.textContent).toContain("90 秒");

  // Edit record & toggle proxy on.
  fireEvent.click(within(portalRow).getByRole("button", { name: "编辑" }));
  const editDialog = await screen.findByRole("dialog");
  fireEvent.click(within(editDialog).getByLabelText(/启用 Cloudflare 代理/));
  fireEvent.click(within(editDialog).getByRole("button", { name: "保存修改" }));
  await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
  await waitFor(() => {
    const row = within(screen.getByRole("table", { name: "DNS 记录列表" }))
      .getAllByRole("row")
      .find((r) => r.textContent?.includes("portal.example.org"));
    expect(row?.textContent).toContain("已代理");
    expect(row?.textContent).toContain("自动");
  });

  // API-level validation across AAAA, CNAME, TXT, MX, NS, CAA, SRV & conflicts.
  const base = "/cloudflare/credentials/cf-primary/zones/zone-example-org/records";
  const post = (body: object) => api<DNSRecord>(base, { method: "POST", ...jsonBody(body) });

  await expect(post({ type: "AAAA", name: "v6bad", content: "::ffff:192.0.2.1", ttl: 60 })).rejects.toMatchObject({
    status: 400,
    details: { reason: "invalid_ipv6" },
  });
  await expect(post({ type: "AAAA", name: "v6brk", content: "[2001:db8::2]", ttl: 60 })).rejects.toMatchObject({
    status: 400,
    details: { reason: "invalid_ipv6" },
  });
  expect((await post({ type: "AAAA", name: "v6ok", content: "2001:db8::2", ttl: 120 })).data.name).toBe(
    "v6ok.example.org",
  );
  expect((await post({ type: "CNAME", name: "alias", content: "edge.example.org", ttl: 300 })).data.type).toBe("CNAME");
  await expect(post({ type: "A", name: "alias", content: "192.0.2.99", ttl: 300 })).rejects.toMatchObject({
    status: 409,
    details: { reason: "record_conflict" },
  });
  await expect(post({ type: "TXT", name: "empty-txt", content: "", ttl: 60 })).rejects.toMatchObject({
    status: 400,
    details: { reason: "invalid_txt" },
  });
  await expect(post({ type: "TXT", name: "bad-proxy", content: "ok", proxied: true, ttl: 1 })).rejects.toMatchObject({
    status: 400,
    details: { reason: "not_proxiable" },
  });
  expect((await post({ type: "MX", name: "@", content: "mail2.example.org", priority: 20, ttl: 3600 })).data.priority).toBe(20);
  expect((await post({ type: "NS", name: "delegated", content: "ns2.example.invalid", ttl: 3600 })).data.type).toBe("NS");
  await expect(
    post({ type: "CAA", name: "@", content: "bad", data: { flags: 0, tag: "issue", value: "example.org" }, ttl: 300 }),
  ).rejects.toMatchObject({ status: 400, details: { reason: "invalid_caa" } });
  expect(
    (await post({ type: "CAA", name: "caa", data: { flags: 0, tag: "ISSUE", value: "letsencrypt.org" }, ttl: 300 })).data.data,
  ).toEqual({ flags: 0, tag: "issue", value: "letsencrypt.org" });
  expect(
    (await post({ type: "SRV", name: "_xmpp._tcp", data: { priority: 5, weight: 10, port: 5222, target: "xmpp.example.org" }, ttl: 300 })).data.data,
  ).toEqual({ priority: 5, weight: 10, port: 5222, target: "xmpp.example.org" });

  // Non-proxiable A record rejects proxied=true.
  await expect(
    api(`${base}/rec-org-noproxy-a`, { method: "PATCH", ...jsonBody({ proxied: true }) }),
  ).rejects.toMatchObject({ status: 400, details: { reason: "not_proxiable" } });

  // Duplicate conflict & immutable type & optimistic concurrency check.
  await expect(
    post({ type: "A", name: "@", content: "203.0.113.11", ttl: 1, proxied: true }),
  ).rejects.toMatchObject({ status: 409, details: { reason: "record_conflict" } });
  await expect(
    api(`${base}/rec-org-root-a`, { method: "PATCH", ...jsonBody({ type: "AAAA" }) }),
  ).rejects.toMatchObject({ status: 400, details: { reason: "type_immutable" } });
  await expect(
    api(`${base}/rec-org-root-a`, {
      method: "PATCH",
      ...jsonBody({ comment: "stale", expected_modified_on: "2020-01-01T00:00:00Z" }),
    }),
  ).rejects.toMatchObject({ status: 409, details: { reason: "record_changed" } });
  await expect(
    api(`${base}/rec-org-root-a?expected_modified_on=2020-01-01T00:00:00Z`, { method: "DELETE" }),
  ).rejects.toMatchObject({ status: 409, details: { reason: "record_changed" } });

  // Protected ACME & readonly HTTPS records reject PATCH/DELETE.
  await expect(
    api(`${base}/rec-org-acme-txt`, { method: "PATCH", ...jsonBody({ content: "tamper" }) }),
  ).rejects.toMatchObject({ status: 409, details: { reason: "acme_challenge_active" } });
  await expect(api(`${base}/rec-org-acme-txt`, { method: "DELETE" })).rejects.toMatchObject({
    status: 409,
    details: { reason: "acme_challenge_active" },
  });
  await expect(
    api(`${base}/rec-org-https-ro`, { method: "PATCH", ...jsonBody({ comment: "tamper" }) }),
  ).rejects.toMatchObject({ status: 400, details: { reason: "unsupported_record_type" } });
  await expect(api(`${base}/rec-org-https-ro`, { method: "DELETE" })).rejects.toMatchObject({
    status: 400,
    details: { reason: "unsupported_record_type" },
  });
});

it("高风险记录（根域、NS、MX）删除显示警告，取消保留且确认后移除", async () => {
  const api = createBackupApi("normal");
  render(<DNSPage api={api} refresh={0} selectedId="records:cf-primary:zone-example-org" />);
  await screen.findByRole("table", { name: "DNS 记录列表" });

  for (const labelText of ["主站边缘入口", "子域委派 NS", "主邮件交换"]) {
    const row = within(screen.getByRole("table", { name: "DNS 记录列表" }))
      .getAllByRole("row")
      .find((r) => r.textContent?.includes(labelText))!;
    fireEvent.click(within(row).getByRole("button", { name: "删除" }));
    const dialog = await screen.findByRole("dialog");
    expect(within(dialog).getByText(/高风险记录/)).toBeTruthy();

    // Cancel keeps record.
    fireEvent.click(within(dialog).getByRole("button", { name: "取消" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    expect(screen.getByText(labelText)).toBeTruthy();

    // Confirm removes record.
    const rowAgain = within(screen.getByRole("table", { name: "DNS 记录列表" }))
      .getAllByRole("row")
      .find((r) => r.textContent?.includes(labelText))!;
    fireEvent.click(within(rowAgain).getByRole("button", { name: "删除" }));
    fireEvent.click(await screen.findByRole("button", { name: "确认删除记录" }));
    await waitFor(() => expect(screen.queryByText(labelText)).toBeNull());
  }
});

it("覆盖 readonly、cf-restricted 权限不足、failed、partial、error、重置与未模拟操作拒绝且零真实请求", async () => {
  const fetchSpy = vi.fn();
  vi.stubGlobal("fetch", fetchSpy);

  // cf-restricted: read succeeds, write fails with credential_denied and preserves input.
  const normalApi = createBackupApi("normal");
  const { unmount } = render(
    <DNSPage api={normalApi} refresh={0} selectedId="records:cf-restricted:zone-restricted-example" />,
  );
  await screen.findByText("受限区域示例记录");
  fireEvent.click(screen.getByRole("button", { name: "新增记录" }));
  const restrictedDialog = await screen.findByRole("dialog");
  fireEvent.change(within(restrictedDialog).getByLabelText("名称（输入 @ 表示根域）"), { target: { value: "blocked" } });
  fireEvent.change(within(restrictedDialog).getByLabelText("IPv4 地址"), { target: { value: "192.0.2.55" } });
  fireEvent.click(within(restrictedDialog).getByRole("button", { name: "创建记录" }));
  expect(await within(restrictedDialog).findByText(/缺少所需 Zone \/ DNS 权限/)).toBeTruthy();
  expect((within(restrictedDialog).getByLabelText("名称（输入 @ 表示根域）") as HTMLInputElement).value).toBe("blocked");
  expect((within(restrictedDialog).getByLabelText("IPv4 地址") as HTMLInputElement).value).toBe("192.0.2.55");
  unmount();

  // failed scene: write fails with provider_unavailable and preserves input.
  const failedApi = createBackupApi("failed");
  const failedView = render(<DNSPage api={failedApi} refresh={0} selectedId="records:cf-primary:zone-example-net" />);
  await screen.findByText("开放接口入口");
  fireEvent.click(screen.getByRole("button", { name: "新增记录" }));
  const failedDialog = await screen.findByRole("dialog");
  fireEvent.change(within(failedDialog).getByLabelText("名称（输入 @ 表示根域）"), { target: { value: "retry-me" } });
  fireEvent.change(within(failedDialog).getByLabelText("IPv4 地址"), { target: { value: "198.51.100.77" } });
  fireEvent.click(within(failedDialog).getByRole("button", { name: "创建记录" }));
  expect(await within(failedDialog).findByText(/Cloudflare API 暂不可用/)).toBeTruthy();
  expect((within(failedDialog).getByLabelText("名称（输入 @ 表示根域）") as HTMLInputElement).value).toBe("retry-me");
  failedView.unmount();

  // readonly scene disables UI buttons and rejects API writes.
  const readonlyApi = createBackupApi("readonly");
  const roView = render(
    <DNSPage api={readonlyApi} refresh={0} readOnly selectedId="records:cf-primary:zone-example-org" />,
  );
  await screen.findByText("主站边缘入口");
  expect((screen.getByRole("button", { name: "新增记录" }) as HTMLButtonElement).disabled).toBe(true);
  roView.unmount();
  await expect(
    readonlyApi("/cloudflare/credentials/cf-primary/zones/zone-example-org/records", {
      method: "POST",
      ...jsonBody({ type: "A", name: "ro", content: "203.0.113.5", ttl: 60 }),
    }),
  ).rejects.toMatchObject({ status: 403, code: "READ_ONLY" });

  // partial scene: first read fails, retry succeeds.
  const partialApi = createBackupApi("partial");
  await expect(listRecords(partialApi, "cf-primary", "zone-example-org")).rejects.toMatchObject({ status: 503 });
  expect((await listRecords(partialApi, "cf-primary", "zone-example-org")).data.length).toBeGreaterThan(0);

  // error scene: 503.
  const errorApi = createBackupApi("error");
  await expect(listRecords(errorApi, "cf-primary", "zone-example-org")).rejects.toMatchObject({ status: 503 });

  // Reset restores initial sample.
  await normalApi("/cloudflare/credentials/cf-primary/zones/zone-example-org/records/rec-org-root-a", {
    method: "DELETE",
  });
  expect((await listRecords(normalApi, "cf-primary", "zone-example-org")).data.some((r) => r.id === "rec-org-root-a")).toBe(
    false,
  );
  expect(
    (await listRecords(createBackupApi("normal"), "cf-primary", "zone-example-org")).data.some(
      (r) => r.id === "rec-org-root-a",
    ),
  ).toBe(true);

  // Unsimulated methods/paths rejected with 501 NOT_SIMULATED.
  for (const [path, method] of [
    ["/cloudflare/credentials/cf-primary/zones/zone-example-org/records", "PUT"],
    ["/cloudflare/credentials/cf-primary/zones/zone-example-org/records/rec-org-root-a", "POST"],
    ["/cloudflare/credentials/cf-primary/zones/zone-example-org/records", "DELETE"],
    ["/cloudflare/credentials/cf-primary/zones/zone-example-org/unknown", "POST"],
  ] as const) {
    const err = await normalApi(path, { method }).catch((e: unknown) => e);
    expect(err).toBeInstanceOf(ApiError);
    expect(err).toMatchObject({ status: 501, code: "NOT_SIMULATED" });
  }

  expect(fetchSpy).not.toHaveBeenCalled();
});
