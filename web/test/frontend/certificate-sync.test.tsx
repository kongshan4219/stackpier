import { fireEvent, screen, waitFor } from "@testing-library/react";
import { render } from "./render-notifications";
import { expect, it, vi } from "vitest";
import { ApiError } from "../../src/api";
import { CertificatesPage } from "../../src/certificates";
import { ServersPage } from "../../src/servers";
import { TasksPage } from "../../src/resources";
import { mockApi } from "./component-api";

const certDetail = {
  id: "cert-1",
  name: "泛域名证书",
  directory_name: "example.com",
  revision: 3,
  source: "acme",
  primary_domain: "example.com",
  additional_domains: ["*.example.com"],
  key_algorithm: "ec_p256",
  account_id: "acc-1",
  default_credential_id: "cred-1",
  dns_bindings: [],
  auto_renew: true,
  renew_before_days: 15,
  directory_state: "consistent",
  paths: {
    directory: "/opt/stackpier-server/data/cert/example.com",
    cert: "/opt/stackpier-server/data/cert/example.com/cert.pem",
    chain: "/opt/stackpier-server/data/cert/example.com/chain.pem",
    fullchain: "/opt/stackpier-server/data/cert/example.com/fullchain.pem",
    private_key: "/opt/stackpier-server/data/cert/example.com/privkey.pem",
  },
  current_version_id: "ver-33333333",
  current_version: {
    id: "ver-33333333",
    number: 3,
    source: "acme",
    domains: ["example.com", "*.example.com"],
    issuer: "Test CA",
    serial: "abc",
    fingerprint_sha256: "fp3",
    key_algorithm: "ec_p256",
    not_before: "2026-01-01T00:00:00Z",
    not_after: "2027-01-01T00:00:00Z",
    created_at: "2026-01-01T00:00:00Z",
    can_restore: false,
    protected_reasons: ["current"],
  },
  validity: "valid",
  not_after: "2027-01-01T00:00:00Z",
  renewal_state: "enabled",
  cleanup_state: "completed",
  reason: "",
  needs_attention: false,
  last_run_id: null,
  last_run: null,
  next_check_at: null,
  renew_at: null,
};

const serversList = [
  {
    id: "srv-a", name: "Edge-A", host: "10.0.0.1", port: 22, username: "root",
    auth_type: "password", managed_root: "/opt/stackpier",
    monitor_enabled: true, monitor_interval_sec: 30, status: "online",
    last_error: "", last_seen_at: "2026-12-17T08:00:00Z",
    host_key_fingerprint: "SHA256:aaa", os_info: "Debian 12", arch: "amd64",
    cpu_cores: 2, memory_total_bytes: 2147483648,
    capabilities: { systemd: true, docker_compose: true },
    created_at: "2026-01-01T00:00:00Z", updated_at: "2026-01-01T00:00:00Z",
  },
  {
    id: "srv-b", name: "Edge-B", host: "10.0.0.2", port: 22, username: "ops",
    auth_type: "password", managed_root: "/opt/custom",
    monitor_enabled: true, monitor_interval_sec: 30, status: "online",
    last_error: "", last_seen_at: "2026-12-17T08:00:00Z",
    host_key_fingerprint: "SHA256:bbb", os_info: "Debian 12", arch: "amd64",
    cpu_cores: 2, memory_total_bytes: 2147483648,
    capabilities: { systemd: true, docker_compose: true },
    created_at: "2026-01-01T00:00:00Z", updated_at: "2026-01-01T00:00:00Z",
  },
  {
    id: "srv-u", name: "Untrusted", host: "10.0.0.3", port: 22, username: "root",
    auth_type: "password", managed_root: "/opt/stackpier",
    monitor_enabled: true, monitor_interval_sec: 30, status: "unknown",
    last_error: "", last_seen_at: null,
    host_key_fingerprint: "", os_info: "", arch: "",
    cpu_cores: 0, memory_total_bytes: 0,
    capabilities: { systemd: false, docker_compose: false },
    created_at: "2026-01-01T00:00:00Z", updated_at: "2026-01-01T00:00:00Z",
  },
];

it("多选添加服务器先预览私钥范围，回执丢失按同步请求键恢复，不重发写请求", async () => {
  let idemKey = "";
  const posts: string[] = [];
  let targets: unknown[] = [];
  const api = mockApi((path, options) => {
    if (path === "/certificates/cert-1") return certDetail;
    if (path.startsWith("/certificates/cert-1/versions")) return [certDetail.current_version];
    if (path === "/certificates/cert-1/sync-targets" && !options.method) return targets;
    if (path === "/servers") return serversList;
    if (path === "/certificates/cert-1/sync-targets/preview") {
      posts.push(path);
      return {
        scope: {
          certificate_id: "cert-1",
          version_id: "ver-33333333",
          targets: [
            { server_id: "srv-a", server_name: "Edge-A", host_key_fingerprint: "SHA256:aaa", directory: "/opt/stackpier/cert/example.com", auto_sync: true },
            { server_id: "srv-b", server_name: "Edge-B", host_key_fingerprint: "SHA256:bbb", directory: "/opt/custom/cert/example.com", auto_sync: true },
          ],
        },
        warnings: ["将向所选服务器的固定目录复制该证书的完整文件与私钥（privkey.pem）。"],
        blockers: [],
        expires_at: "2099-01-01T00:00:00Z",
        confirm_token: "tok-add",
      };
    }
    if (path === "/certificates/cert-1/sync-targets" && options.method === "POST") {
      posts.push(path);
      idemKey = new Headers(options.headers).get("Idempotency-Key") ?? "";
      const body = JSON.parse(String(options.body));
      expect(body.confirm_token).toBe("tok-add");
      expect(body.server_ids).toEqual(["srv-a", "srv-b"]);
      targets = [
        {
          id: "t-a", revision: 1, certificate_id: "cert-1", certificate_name: "泛域名证书",
          server_id: "srv-a", server_name: "Edge-A", directory: "/opt/stackpier/cert/example.com",
          auto_sync: true, current_version_id: "ver-33333333", not_after: "2027-01-01T00:00:00Z",
          verified_version_id: "ver-33333333", verified_at: "2026-12-17T08:01:00Z",
          state: "synced", last_task_id: "task-a", last_attempt_at: "2026-12-17T08:01:00Z", reason: null,
        },
      ];
      throw new ApiError(0, "NETWORK_ERROR", "");
    }
    if (path.startsWith("/certificate-sync-requests/")) {
      expect(path).toBe("/certificate-sync-requests/" + idemKey);
      return {
        status: 201,
        data: {
          targets,
          items: [
            { server_id: "srv-a", target_id: "t-a", task_id: "task-a" },
            { server_id: "srv-b", target_id: "t-b", task_id: "task-b" },
          ],
        },
      };
    }
    return [];
  });

  render(<CertificatesPage api={api} refresh={0} selectedId="list:cert-1" />);
  fireEvent.click(await screen.findByRole("button", { name: "添加服务器" }));
  const untrustedCheckbox = await screen.findByLabelText(/Untrusted/);
  expect((untrustedCheckbox as HTMLInputElement).disabled).toBe(true);
  fireEvent.click(await screen.findByLabelText(/Edge-A/));
  fireEvent.click(await screen.findByLabelText(/Edge-B/));
  fireEvent.click(screen.getByRole("button", { name: "预览同步范围" }));
  await screen.findByText("/opt/custom/cert/example.com");
  await screen.findByText(/SHA256:bbb/);
  await screen.findByText(/复制该证书的完整文件与私钥/);
  fireEvent.click(screen.getByRole("button", { name: "确认添加" }));
  await screen.findByText(/已添加 1 台服务器并受理 2 个同步任务/);
  expect(posts).toEqual(["/certificates/cert-1/sync-targets/preview", "/certificates/cert-1/sync-targets"]);
  expect(idemKey).toMatch(/^[\da-f-]{36}$/);
});

it("失败重试携带 retry_of、待核实仅允许核实或显式确认移除、路径直接复制后端返回值", async () => {
  const writeClipboard = vi.fn(async () => undefined);
  Object.defineProperty(navigator, "clipboard", { value: { writeText: writeClipboard }, configurable: true });
  const calls: Array<[string, string, unknown]> = [];
  const targets = [
    {
      id: "t-fail", revision: 2, certificate_id: "cert-1", certificate_name: "泛域名证书",
      server_id: "srv-b", server_name: "Edge-B", directory: "/opt/custom/cert/example.com",
      auto_sync: true, current_version_id: "ver-33333333", not_after: "2027-01-01T00:00:00Z",
      verified_version_id: "ver-22222222", verified_at: "2026-12-16T08:00:00Z",
      state: "failed", last_task_id: "task-old-fail", last_attempt_at: "2026-12-17T08:00:00Z", reason: "server_offline",
    },
    {
      id: "t-rev", revision: 4, certificate_id: "cert-1", certificate_name: "泛域名证书",
      server_id: "srv-a", server_name: "Edge-A", directory: "/opt/stackpier/cert/example.com",
      auto_sync: true, current_version_id: "ver-33333333", not_after: "2027-01-01T00:00:00Z",
      verified_version_id: null, verified_at: null,
      state: "needs_review", last_task_id: "task-unk", last_attempt_at: "2026-12-17T08:00:00Z", reason: "outcome_unknown",
    },
  ];
  const api = mockApi((path, options) => {
    if (path === "/certificates/cert-1") return certDetail;
    if (path.startsWith("/certificates/cert-1/versions")) return [certDetail.current_version];
    if (path === "/certificates/cert-1/sync-targets" && !options.method) return targets;
    calls.push([options.method ?? "GET", path, options.body ? JSON.parse(String(options.body)) : undefined]);
    if (path === "/tasks/task-new") return { status: "succeeded" };
    if (path.endsWith("/sync") || path.endsWith("/reconcile")) return { task_id: "task-new" };
    if (options.method === "DELETE") return { deleted: true };
    return [];
  });

  render(<CertificatesPage api={api} refresh={0} selectedId="list:cert-1" />);
  await screen.findByText("/opt/custom/cert/example.com");
  fireEvent.click(screen.getByRole("button", { name: "复制 Edge-B 目标目录" }));
  await waitFor(() => expect(writeClipboard).toHaveBeenCalledWith("/opt/custom/cert/example.com"));

  fireEvent.click(screen.getByRole("button", { name: "重试" }));
  await waitFor(() => expect(calls).toContainEqual([
    "POST",
    "/certificates/cert-1/sync-targets/t-fail/sync",
    { revision: 2, version_id: "ver-33333333", retry_of: "task-old-fail" },
  ]));

  fireEvent.click(screen.getByRole("button", { name: "核实" }));
  await waitFor(() => expect(calls).toContainEqual([
    "POST",
    "/certificates/cert-1/sync-targets/t-rev/reconcile",
    { revision: 4 },
  ]));

  // Removing needs_review target requires explicit acknowledge_unknown checkbox.
  const removeButtons = screen.getAllByRole("button", { name: "移除" });
  await waitFor(() => expect((removeButtons[1] as HTMLButtonElement).disabled).toBe(false));
  fireEvent.click(removeButtons[1]);
  const confirmRemove = await screen.findByRole("button", { name: "确认解除关系" });
  expect((confirmRemove as HTMLButtonElement).disabled).toBe(true);
  fireEvent.click(screen.getByLabelText(/确认放弃跟踪并保留远端文件/));
  expect((confirmRemove as HTMLButtonElement).disabled).toBe(false);
  fireEvent.click(confirmRemove);
  await waitFor(() => expect(calls).toContainEqual([
    "DELETE",
    "/certificates/cert-1/sync-targets/t-rev?revision=4&acknowledge_unknown=true",
    undefined,
  ]));
});

it("服务器详情只读展示已关联证书，任务详情支持无工作负载的证书同步任务", async () => {
  const api = mockApi((path) => {
    if (path === "/servers/srv-a") return serversList[0];
    if (path === "/servers/srv-a/certificate-sync-targets") {
      return [{
        id: "t-a", revision: 1, certificate_id: "cert-1", certificate_name: "泛域名证书",
        server_id: "srv-a", server_name: "Edge-A", directory: "/opt/stackpier/cert/example.com",
        auto_sync: true, current_version_id: "ver-33333333", not_after: "2027-01-01T00:00:00Z",
        verified_version_id: "ver-33333333", verified_at: "2026-12-17T08:01:00Z",
        state: "synced", last_task_id: "task-sync-1", last_attempt_at: "2026-12-17T08:01:00Z", reason: null,
      }];
    }
    if (path === "/tasks/task-sync-1") {
      return {
        id: "task-sync-1",
        action: "certificate_sync",
        status: "succeeded",
        server_id: "srv-a",
        workload_id: null,
        payload_json: { certificate_name: "泛域名证书", server_name: "Edge-A" },
        output: "certificate sync completed and verified\n",
        error_code: "",
        error_message: "",
        created_at: "2026-12-17T08:01:00Z",
        started_at: "2026-12-17T08:01:01Z",
        finished_at: "2026-12-17T08:01:02Z",
        certificate_sync: {
          target_id: "t-a",
          certificate_id: "cert-1",
          certificate_name: "泛域名证书",
          server_id: "srv-a",
          server_name: "Edge-A",
          directory: "/opt/stackpier/cert/example.com",
          trigger: "publish",
          version_id: "ver-33333333",
          before_version_id: "ver-22222222",
          verified_version_id: "ver-33333333",
          retry_of: null,
          stage: "readback",
          result: "synced",
          reason: null,
          notification_state: "not_required",
        },
      };
    }
    if (path.startsWith("/servers/srv-a/metrics")) return path.endsWith("/latest") ? null : [];
    return [];
  });

  const { unmount } = render(<ServersPage api={api} selectedId="srv-a" refresh={0} />);
  fireEvent.click(await screen.findByRole("tab", { name: "主机配置" }));
  await screen.findByText("已关联证书（只读）");
  await screen.findByText("泛域名证书");
  await screen.findByText("/opt/stackpier/cert/example.com");
  expect(screen.queryByRole("button", { name: "添加服务器" })).toBeNull();
  expect(screen.queryByRole("button", { name: "同步" })).toBeNull();
  unmount();

  render(<TasksPage api={api} selectedId="task-sync-1" refresh={0} />);
  await screen.findByText("证书同步任务");
  await screen.findByText("泛域名证书");
  await screen.findByText("/opt/stackpier/cert/example.com");
  expect(screen.queryByText("工作负载 ID")).toBeNull();
});

it("跨服务器操作不能消费上一次丢失的同步回执", async () => {
  const targets = ["A", "B"].map(id => ({
    id, revision: 1, server_id: id, server_name: "Edge-" + id, auto_sync: true,
    directory: "/opt/stackpier/cert/example.com", state: "pending", current_version_id: certDetail.current_version_id,
  }));
  let lookups = 0;
  const api = mockApi((path, options) => {
    if (path === "/certificates/cert-1") return certDetail;
    if (path.endsWith("/sync-targets")) return targets;
    if (path.endsWith("/A/sync")) throw new ApiError(0, "NETWORK_ERROR", "");
    if (path.startsWith("/certificate-sync-requests/")) return ++lookups === 1 ? {status: 0} : {status: 202, data:{task_id:"task-A"}};
    if (options.method === "PATCH") throw new Error("unexpected PATCH");
    return [];
  });
  render(<CertificatesPage api={api} refresh={0} selectedId="list:cert-1" />);
  fireEvent.click((await screen.findAllByRole("button",{name:"同步"}))[0]);
  const check = await screen.findByRole("button",{name:"查询原同步请求"});
  const disableB = screen.getAllByRole("button",{name:"关闭"})[1] as HTMLButtonElement;
  expect(disableB.disabled).toBe(true);
  fireEvent.click(check);
  await waitFor(()=>expect(disableB.disabled).toBe(false));
  expect(screen.queryByText(/已为 Edge-B 关闭/)).toBeNull();
});

it("只读核实后跟踪任务直到关系刷新", async () => {
  let accepted = false, reads = 0;
  const api = mockApi((path) => {
    if (path === "/certificates/cert-1") return certDetail;
    if (path.endsWith("/reconcile")) { accepted = true; return {task_id:"review"}; }
    if (path === "/tasks/review") return {id:"review",status:"succeeded"};
    if (path.endsWith("/sync-targets")) return [{
      id:"A", revision:1, server_id:"A", server_name:"Edge-A", auto_sync:true, directory:"/opt/stackpier/cert/example.com",
      state:accepted && ++reads>1 ? "synced":"needs_review", last_task_id:accepted?"review":"original",
    }];
    return [];
  });
  render(<CertificatesPage api={api} refresh={0} selectedId="list:cert-1" />);
  fireEvent.click(await screen.findByRole("button",{name:"核实"}));
  await waitFor(() => expect(reads).toBeGreaterThan(1));
  await waitFor(() => expect(screen.queryByRole("button", {name:"核实"})).toBeNull());
}, 7000);
