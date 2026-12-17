import { fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { expect, it } from "vitest";
import { DNSPage, isValidIPv4, isValidIPv6, type DNSRecord } from "../../src/dns";
import { mockApi } from "./component-api";

const cred = {
  id: "cred1",
  name: "主账号 Token",
  note: "生产域名",
  enabled: true,
  revision: 1,
  verified_at: "2026-12-17T10:00:00+08:00",
  valid: true,
  visible: true,
  writable: true,
  reference_count: 1,
  references: [],
};

const zone = {
  id: "zone1",
  name: "example.com",
  status: "active",
  name_servers: ["ns1.cloudflare.com", "ns2.cloudflare.com"],
};

const servers = [
  { id: "s1", name: "边缘节点", host: "203.0.113.10", port: 22, status: "online" },
  { id: "s2", name: "IPv6 节点", host: "2001:db8::8", port: 22, status: "online" },
  { id: "s3", name: "域名主机", host: "host.internal", port: 22, status: "online" },
];

function sampleRecords(): DNSRecord[] {
  return [
    {
      id: "r_root",
      zone_id: "zone1",
      zone_name: "example.com",
      type: "A",
      name: "example.com",
      content: "203.0.113.10",
      ttl: 1,
      proxied: true,
      proxiable: true,
      comment: "主站",
      editable: true,
      protected: false,
      modified_on: "2026-12-17T12:00:00+08:00",
    },
    {
      id: "r_acme",
      zone_id: "zone1",
      zone_name: "example.com",
      type: "TXT",
      name: "_acme-challenge.example.com",
      content: "challenge-token",
      ttl: 60,
      proxied: false,
      proxiable: false,
      comment: "acme-op",
      editable: false,
      protected: true,
      protected_reason: "acme_challenge_active",
      modified_on: "2026-12-17T12:01:00+08:00",
    },
    {
      id: "r_https",
      zone_id: "zone1",
      zone_name: "example.com",
      type: "HTTPS",
      name: "example.com",
      content: "1 . alpn=h2",
      ttl: 300,
      proxied: false,
      proxiable: false,
      comment: "",
      editable: false,
      protected: false,
      modified_on: "2026-12-17T12:02:00+08:00",
    },
  ];
}

it("IPv4 与 IPv6 地址识别仅接受纯 IP", () => {
  expect(isValidIPv4("203.0.113.10")).toBe(true);
  expect(isValidIPv4("999.1.1.1")).toBe(false);
  expect(isValidIPv4("host.example.com")).toBe(false);
  expect(isValidIPv6("2001:db8::8")).toBe(true);
  expect(isValidIPv6("[2001:db8::8]")).toBe(true);
  expect(isValidIPv6("203.0.113.10")).toBe(false);
});

it("自动选中唯一凭据，支持行内小黄云一键切换、服务器 IP 快捷填入、保护禁用及删除确认", async () => {
  const records = sampleRecords();
  const requests: Array<{ method: string; path: string; body?: unknown }> = [];

  const api = mockApi((path, options) => {
    const method = options.method ?? "GET";
    if (path === "/cloudflare/credentials" && method === "GET") return [cred];
    if (path === "/cloudflare/credentials/cred1/zones" && method === "GET") return [zone];
    if (path === "/servers" && method === "GET") return servers;
    if (path === "/cloudflare/credentials/cred1/zones/zone1/records" && method === "GET") {
      return [...records];
    }
    if (path === "/cloudflare/credentials/cred1/zones/zone1/records/r_root" && method === "PATCH") {
      const body = JSON.parse(String(options.body));
      requests.push({ method, path, body });
      records[0] = { ...records[0], proxied: Boolean(body.proxied), ttl: body.proxied ? 1 : records[0].ttl };
      return records[0];
    }
    if (path === "/cloudflare/credentials/cred1/zones/zone1/records" && method === "POST") {
      const body = JSON.parse(String(options.body));
      requests.push({ method, path, body });
      const created: DNSRecord = {
        id: "r_new",
        zone_id: "zone1",
        zone_name: "example.com",
        type: body.type,
        name: `${body.name}.example.com`,
        content: body.content,
        ttl: body.ttl,
        proxied: Boolean(body.proxied),
        proxiable: true,
        comment: body.comment ?? "",
        editable: true,
        protected: false,
        modified_on: "2026-12-17T12:10:00+08:00",
      };
      records.push(created);
      return created;
    }
    if (path.startsWith("/cloudflare/credentials/cred1/zones/zone1/records/r_root") && method === "DELETE") {
      requests.push({ method, path });
      records.splice(0, 1);
      return { deleted: true };
    }
    throw new Error(`unexpected request: ${method} ${path}`);
  });

  render(<DNSPage api={api} refresh={0} />);

  // Auto-selected credential loads zones and shows NS.
  const zoneCard = await screen.findByRole("listitem");
  expect(zoneCard.textContent).toContain("example.com");
  expect(zoneCard.textContent).toContain("ns1.cloudflare.com");
  fireEvent.click(zoneCard);

  // Records loaded: verify ACME protected and HTTPS readonly rows disable edit/delete.
  const table = await screen.findByRole("table", { name: "DNS 记录列表" });
  const rows = within(table).getAllByRole("row");
  const acmeRow = rows.find(r => r.textContent?.includes("_acme-challenge.example.com"))!;
  expect(acmeRow.textContent).toContain("证书验证中");
  expect((within(acmeRow).getByRole("button", { name: "编辑" }) as HTMLButtonElement).disabled).toBe(true);
  expect((within(acmeRow).getByRole("button", { name: "删除" }) as HTMLButtonElement).disabled).toBe(true);

  const httpsRow = rows.find(r => r.textContent?.includes("HTTPS"))!;
  expect(httpsRow.textContent).toContain("只读");
  expect((within(httpsRow).getByRole("button", { name: "编辑" }) as HTMLButtonElement).disabled).toBe(true);
  expect((within(httpsRow).getByRole("button", { name: "删除" }) as HTMLButtonElement).disabled).toBe(true);

  // Inline proxy toggle switch sends PATCH with proxied and expected_modified_on.
  const proxySwitch = screen.getByRole("switch", { name: "切换 example.com 的 Cloudflare 代理状态" });
  expect(proxySwitch.getAttribute("aria-checked")).toBe("true");
  fireEvent.click(proxySwitch);
  await waitFor(() => expect(requests).toHaveLength(1));
  expect(requests[0]).toEqual({
    method: "PATCH",
    path: "/cloudflare/credentials/cred1/zones/zone1/records/r_root",
    body: { proxied: false, expected_modified_on: "2026-12-17T12:00:00+08:00" },
  });

  // Create A record using server IP quick-fill (only IPv4 server appears).
  fireEvent.click(screen.getByRole("button", { name: "新增记录" }));
  const picker = await screen.findByLabelText("从已登记服务器快捷填入 IP");
  const options = within(picker).getAllByRole("option").map(o => o.textContent);
  expect(options.some(t => t?.includes("边缘节点 (203.0.113.10)"))).toBe(true);
  expect(options.some(t => t?.includes("IPv6 节点"))).toBe(false);
  expect(options.some(t => t?.includes("域名主机"))).toBe(false);

  fireEvent.change(screen.getByLabelText("名称（输入 @ 表示根域）"), { target: { value: "api" } });
  fireEvent.change(picker, { target: { value: "203.0.113.10" } });
  expect((screen.getByLabelText("IPv4 地址") as HTMLInputElement).value).toBe("203.0.113.10");
  fireEvent.click(screen.getByLabelText(/启用 Cloudflare 代理/));
  fireEvent.click(screen.getByRole("button", { name: "创建记录" }));
  await waitFor(() => expect(requests).toHaveLength(2));
  expect(requests[1]).toEqual({
    method: "POST",
    path: "/cloudflare/credentials/cred1/zones/zone1/records",
    body: { type: "A", name: "api", content: "203.0.113.10", ttl: 1, proxied: true, comment: "" },
  });

  // Delete root record displays high-risk warning before submitting DELETE.
  const rootRow = within(screen.getByRole("table", { name: "DNS 记录列表" }))
    .getAllByRole("row")
    .find(r => r.textContent?.includes("主站"))!;
  fireEvent.click(within(rootRow).getByRole("button", { name: "删除" }));
  expect(await screen.findByText(/高风险记录/)).toBeTruthy();
  fireEvent.click(screen.getByRole("button", { name: "确认删除记录" }));
  await waitFor(() => expect(requests).toHaveLength(3));
  expect(requests[2].method).toBe("DELETE");
  expect(requests[2].path).toContain("expected_modified_on=");
});

it("Cloudflare 凭据页签直接复用既有凭据管理界面", async () => {
  const api = mockApi((path) => {
    if (path === "/cloudflare/credentials") return [cred];
    return [];
  });
  render(<DNSPage api={api} refresh={0} selectedId="credentials" />);
  expect(await screen.findByText("主账号 Token")).toBeTruthy();
  expect(screen.getByRole("button", { name: "新增凭据" })).toBeTruthy();
});

it("编辑弹窗可修改记录并切换代理，AAAA 记录支持 IPv6 服务器快捷填入", async () => {
  const records = sampleRecords();
  const writes: Array<{ method: string; path: string; body: unknown }> = [];
  const api = mockApi((path, options) => {
    const method = options.method ?? "GET";
    if (path === "/cloudflare/credentials" && method === "GET") return [cred];
    if (path === "/cloudflare/credentials/cred1/zones" && method === "GET") return [zone];
    if (path === "/servers" && method === "GET") return servers;
    if (path === "/cloudflare/credentials/cred1/zones/zone1/records" && method === "GET") return [...records];
    if (method === "PATCH" || method === "POST") {
      const body = JSON.parse(String(options.body));
      writes.push({ method, path, body });
      return records[0];
    }
    return [];
  });

  render(<DNSPage api={api} refresh={0} selectedId="records:cred1:zone1" />);
  const table = await screen.findByRole("table", { name: "DNS 记录列表" });
  const rootRow = within(table).getAllByRole("row").find(r => r.textContent?.includes("主站"))!;
  fireEvent.click(within(rootRow).getByRole("button", { name: "编辑" }));

  // Uncheck proxied in dialog and change TTL to 300.
  fireEvent.click(await screen.findByLabelText(/启用 Cloudflare 代理/));
  fireEvent.change(screen.getByLabelText("TTL"), { target: { value: "300" } });
  fireEvent.change(screen.getByLabelText("IPv4 地址"), { target: { value: "198.51.100.20" } });
  fireEvent.click(screen.getByRole("button", { name: "保存修改" }));
  await waitFor(() => expect(writes).toHaveLength(1));
  expect(writes[0]).toEqual({
    method: "PATCH",
    path: "/cloudflare/credentials/cred1/zones/zone1/records/r_root",
    body: {
      name: "@",
      content: "198.51.100.20",
      ttl: 300,
      proxied: false,
      comment: "主站",
      expected_modified_on: "2026-12-17T12:00:00+08:00",
    },
  });

  // Open create dialog, switch to AAAA and pick IPv6 server.
  fireEvent.click(screen.getByRole("button", { name: "新增记录" }));
  const dialog = await screen.findByRole("dialog");
  fireEvent.change(within(dialog).getByLabelText("记录类型"), { target: { value: "AAAA" } });
  const picker = within(dialog).getByLabelText("从已登记服务器快捷填入 IP");
  expect(within(picker).getAllByRole("option").some(o => o.textContent?.includes("IPv6 节点 (2001:db8::8)"))).toBe(true);
  fireEvent.change(picker, { target: { value: "2001:db8::8" } });
  expect((within(dialog).getByLabelText("IPv6 地址") as HTMLInputElement).value).toBe("2001:db8::8");
});
