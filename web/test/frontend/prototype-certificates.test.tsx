import { fireEvent, screen, waitFor, within } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { ApiError, type Api } from "../../src/api";
import type { Account, Certificate, Credential, Preview, Receipt, Run, Settings, Version, Zone } from "../../src/certificate-common";
import type { SyncTarget } from "../../src/certificate-sync";
import { CertificatesPage } from "../../src/certificates";
import { createBackupApi } from "../../src/prototype-backups";
import { TasksPage } from "../../src/resources";
import { ServersPage } from "../../src/servers";
import { render } from "./render-notifications";

afterEach(() => {
  vi.useRealTimers();
  vi.unstubAllGlobals();
  location.hash = "";
  localStorage.clear();
  sessionStorage.clear();
});

const json = (body: object) => ({
  headers: { "Content-Type": "application/json" },
  body: JSON.stringify(body),
});

async function post<T>(api: Api, path: string, body: object = {}) {
  return (await api<T>(path, { method: "POST", ...json(body) })).data;
}

it("ACME 账户与 Cloudflare 凭据区分只读校验与挑战写权限，支持共享 Zone 范围与引用阻断", async () => {
  vi.useFakeTimers({ toFake: ["Date"] });
  const baseTime = Date.now();
  const api = createBackupApi("normal");

  // Initial ACME accounts and reference counts.
  const accounts = (await api<Account[]>("/certificate-accounts")).data;
  expect(accounts.map((a) => a.id)).toEqual(["acme-prod", "acme-staging", "acme-unused"]);
  expect(accounts.find((a) => a.id === "acme-prod")?.reference_count).toBe(2);
  expect(accounts.find((a) => a.id === "acme-unused")?.reference_count).toBe(0);

  // Referenced account cannot be deleted; unreferenced account can.
  await expect(api("/certificate-accounts/acme-prod?revision=1", { method: "DELETE" })).rejects.toMatchObject({
    status: 409,
    details: { reason: "in_use" },
  });
  await api("/certificate-accounts/acme-unused?revision=1", { method: "DELETE" });
  expect((await api<Account[]>("/certificate-accounts")).data.some((a) => a.id === "acme-unused")).toBe(false);

  // Register new ACME account with terms URL.
  const { terms_url } = (await api<{ terms_url: string }>("/certificate-accounts/terms?environment=staging")).data;
  expect(terms_url).toMatch(/^https:\/\//);
  const reg = await post<Receipt>(api, "/certificate-accounts", {
    name: "新增测试账户",
    email: "new@example.org",
    environment: "staging",
    terms_url,
  });
  expect(reg.run_id).toBeTruthy();
  expect((await api<Account>(`/certificate-accounts/${reg.resource_id}`)).data.status).toBe("pending");
  vi.setSystemTime(baseTime + 1_000);
  expect((await api<Account>(`/certificate-accounts/${reg.resource_id}`)).data.status).toBe("active");
  expect((await api<Run>(`/certificate-runs/${reg.run_id}`)).data.status).toBe("succeeded");

  // Cloudflare credentials: distinct zone scopes & read-only verify never flips writable to true.
  const creds = (await api<Credential[]>("/cloudflare/credentials")).data;
  expect(creds.map((c) => c.id)).toEqual(["cf-primary", "cf-staging", "cf-restricted"]);
  const primaryZones = (await api<Zone[]>("/cloudflare/credentials/cf-primary/zones")).data;
  const stagingZones = (await api<Zone[]>("/cloudflare/credentials/cf-staging/zones")).data;
  expect(primaryZones.map((z) => z.name)).toEqual(["example.org", "example.net"]);
  expect(stagingZones.map((z) => z.name)).toEqual(["staging.example.org", "pending.example.test"]);

  // Read-only verify on cf-staging keeps writable=false.
  const verifiedStaging = await post<Credential>(api, "/cloudflare/credentials/cf-staging/verify", { revision: 1 });
  expect(verifiedStaging.valid).toBe(true);
  expect(verifiedStaging.visible).toBe(true);
  expect(verifiedStaging.writable).toBe(false);

  // Referenced credential cannot be deleted.
  await expect(api("/cloudflare/credentials/cf-primary?revision=2", { method: "DELETE" })).rejects.toMatchObject({
    status: 409,
    details: { reason: "in_use" },
  });

  // Create invalid token credential -> raw token never echoed/stored; verify fails.
  const invalidToken = "proto-invalid-token-secret-123";
  const createdBad = await post<Credential>(api, "/cloudflare/credentials", {
    name: "无效 Token 样例",
    api_token: invalidToken,
    enabled: true,
    note: "测试校验失败",
  });
  expect(JSON.stringify(createdBad)).not.toContain(invalidToken);
  expect(createdBad.verified_at).toBeNull();
  await expect(post(api, `/cloudflare/credentials/${createdBad.id}/verify`, { revision: createdBad.revision })).rejects.toMatchObject({
    status: 403,
    details: { reason: "credential_denied" },
  });
  await expect(api(`/cloudflare/credentials/${createdBad.id}/zones`)).rejects.toMatchObject({
    status: 403,
    details: { reason: "credential_denied" },
  });
  await api(`/cloudflare/credentials/${createdBad.id}?revision=${createdBad.revision}`, { method: "DELETE" });

  // cf-restricted passes read-only verify but fails during ACME DNS challenge phase.
  const verifiedRestricted = await post<Credential>(api, "/cloudflare/credentials/cf-restricted/verify", { revision: 1 });
  expect(verifiedRestricted.valid).toBe(true);
  expect(verifiedRestricted.writable).toBe(false);

  const restrictedIssueBody = {
    name: "受限凭据测试证书",
    primary_domain: "denied.restricted.example.org",
    additional_domains: [],
    key_algorithm: "ec_p256",
    account_id: "acme-prod",
    default_credential_id: "cf-restricted",
    dns_bindings: [],
    auto_renew: true,
    renew_before_days: 15,
  };
  const restrictedPreview = await post<Preview>(api, "/certificates/preview", restrictedIssueBody);
  expect(restrictedPreview.blockers).toEqual([]);
  const restrictedRes = await post<Receipt>(api, "/certificates", {
    ...restrictedIssueBody,
    confirm_token: restrictedPreview.confirm_token,
  });
  vi.setSystemTime(baseTime + 2_000);
  const restrictedRun = (await api<Run>(`/certificate-runs/${restrictedRes.run_id}`)).data;
  expect(restrictedRun.status).toBe("failed");
  expect(restrictedRun.stage).toBe("dns");
  expect(restrictedRun.reason).toBe("credential_denied");
  expect((await api<Credential>("/cloudflare/credentials/cf-restricted")).data.writable).toBe(false);

  // cf-staging succeeds in ACME challenge and transitions writable -> true.
  const stagingIssueBody = {
    name: "预发凭据验证证书",
    primary_domain: "app.staging.example.org",
    additional_domains: [],
    key_algorithm: "ec_p256",
    account_id: "acme-prod",
    default_credential_id: "cf-staging",
    dns_bindings: [],
    auto_renew: true,
    renew_before_days: 15,
  };
  const stagingPreview = await post<Preview>(api, "/certificates/preview", stagingIssueBody);
  expect(stagingPreview.warnings.some((w) => w.includes("尚未通过挑战阶段"))).toBe(true);
  const stagingRes = await post<Receipt>(api, "/certificates", {
    ...stagingIssueBody,
    confirm_token: stagingPreview.confirm_token,
  });
  vi.setSystemTime(baseTime + 3_000);
  expect((await api<Run>(`/certificate-runs/${stagingRes.run_id}`)).data.status).toBe("succeeded");
  expect((await api<Credential>("/cloudflare/credentials/cf-staging")).data.writable).toBe(true);
});

it("演练证书申请、导入、配置变更、续签、恢复、版本清理与彻底删除", async () => {
  vi.useFakeTimers({ toFake: ["Date"] });
  const baseTime = Date.now();
  const api = createBackupApi("normal");

  // 1. Issue with zone mismatch blocker, then valid wildcard + zone override.
  const badZone = await post<Preview>(api, "/certificates/preview", {
    name: "错误域名",
    primary_domain: "unknown.invalid",
    additional_domains: [],
    key_algorithm: "ec_p256",
    account_id: "acme-prod",
    default_credential_id: "cf-primary",
    dns_bindings: [],
    auto_renew: true,
    renew_before_days: 15,
  });
  expect(badZone.blockers).toContain("zone_mismatch");
  expect(badZone.confirm_token).toBeUndefined();

  const issueBody = {
    name: "组合域名证书",
    primary_domain: "portal.example.org",
    additional_domains: ["*.portal.example.org", "sub.staging.example.org"],
    key_algorithm: "ec_p256",
    account_id: "acme-prod",
    default_credential_id: "cf-primary",
    dns_bindings: [{ zone_id: "zone-staging-example", credential_id: "cf-staging" }],
    auto_renew: true,
    renew_before_days: 15,
  };
  const issuePreview = await post<Preview>(api, "/certificates/preview", issueBody);
  expect(issuePreview.blockers).toEqual([]);
  expect(issuePreview.scope.dns_bindings).toHaveLength(2);
  const issueRes = await post<Receipt>(api, "/certificates", { ...issueBody, confirm_token: issuePreview.confirm_token });
  vi.setSystemTime(baseTime + 1_000);
  const issuedCert = (await api<Certificate>(`/certificates/${issueRes.resource_id}`)).data;
  expect(issuedCert.current_version?.number).toBe(1);
  expect(issuedCert.validity).toBe("valid");

  // Public fullchain PEM download returns synthetic placeholder without real key material.
  const pemResp = (
    await api<Response>(`/certificates/${issuedCert.id}/versions/${issuedCert.current_version_id}/fullchain`, {
      headers: { Accept: "application/x-pem-file" },
    })
  ).data;
  const pemText = await pemResp.text();
  expect(pemText).toContain("BEGIN CERTIFICATE");
  expect(pemText).toContain("合成公开证书链");
  expect(pemText).not.toContain("PRIVATE KEY");

  // 2. Import new cert & invalid material blocker.
  const badImport = await post<Preview>(api, "/certificates/import/preview", {
    name: "无效导入",
    fullchain_pem: "INVALID CHAIN",
    private_key_pem: "SYNTHETIC-KEY-DO-NOT-STORE",
  });
  expect(badImport.blockers).toContain("invalid_material");

  const secretPlaceholder = "SYNTHETIC-PRIVKEY-PLACEHOLDER-XYZ";
  const goodImportBody = {
    name: "新建导入证书",
    directory_name: "imported.example.org",
    fullchain_pem: "-----BEGIN CERTIFICATE-----\nSYNTHETIC\n-----END CERTIFICATE-----",
    private_key_pem: secretPlaceholder,
  };
  const importPreview = await post<Preview>(api, "/certificates/import/preview", goodImportBody);
  expect(JSON.stringify(importPreview)).not.toContain(secretPlaceholder);
  const importRes = await post<Receipt>(api, "/certificates/import", {
    ...goodImportBody,
    confirm_token: importPreview.confirm_token,
  });
  const importedCert = (await api<Certificate>(`/certificates/${importRes.resource_id}`)).data;
  expect(importedCert.source).toBe("import");
  expect(JSON.stringify(importedCert)).not.toContain(secretPlaceholder);

  // Import new version on cert-manual-import.
  const manual = (await api<Certificate>("/certificates/cert-manual-import")).data;
  const vImportPreview = await post<Preview>(api, `/certificates/${manual.id}/import/preview`, {
    revision: manual.revision,
    fullchain_pem: "SYNTHETIC-CHAIN-V3",
    private_key_pem: "SYNTHETIC-KEY-V3",
  });
  await post<Receipt>(api, `/certificates/${manual.id}/import`, {
    revision: manual.revision,
    fullchain_pem: "SYNTHETIC-CHAIN-V3",
    private_key_pem: "SYNTHETIC-KEY-V3",
    confirm_token: vImportPreview.confirm_token,
  });
  const manualAfterImport = (await api<Certificate>("/certificates/cert-manual-import")).data;
  expect(manualAfterImport.current_version?.number).toBe(3);

  // 3. Configure: convert import -> ACME without replacing current version.
  const convertBody = {
    revision: manualAfterImport.revision,
    name: manualAfterImport.name,
    primary_domain: "console.example.org",
    additional_domains: [],
    key_algorithm: "ec_p256",
    account_id: "acme-prod",
    default_credential_id: "cf-primary",
    dns_bindings: [],
    auto_renew: true,
    renew_before_days: 20,
  };
  const convertPreview = await post<Preview>(api, `/certificates/${manual.id}/configure/preview`, convertBody);
  const convertRes = await post<Receipt>(api, `/certificates/${manual.id}/configure`, {
    ...convertBody,
    confirm_token: convertPreview.confirm_token,
  });
  expect(convertRes.run_id).toBeUndefined();
  const converted = (await api<Certificate>("/certificates/cert-manual-import")).data;
  expect(converted.source).toBe("acme");
  expect(converted.current_version?.number).toBe(3);
  expect(converted.auto_renew).toBe(true);

  // Pause & resume auto_renew.
  const pausePreview = await post<Preview>(api, `/certificates/${manual.id}/configure/preview`, {
    revision: converted.revision,
    auto_renew: false,
  });
  await post(api, `/certificates/${manual.id}/configure`, {
    revision: converted.revision,
    auto_renew: false,
    confirm_token: pausePreview.confirm_token,
  });
  const paused = (await api<Certificate>("/certificates/cert-manual-import")).data;
  expect(paused.auto_renew).toBe(false);
  expect(paused.renewal_state).toBe("paused");

  // 4. Force renew cert-edge-gateway preserves auto_renew and triggers auto_sync on targets.
  const edge = (await api<Certificate>("/certificates/cert-edge-gateway")).data;
  const renewPreview = await post<Preview>(api, `/certificates/${edge.id}/renew/preview`, { revision: edge.revision });
  const renewRes = await post<Receipt>(api, `/certificates/${edge.id}/renew`, {
    revision: edge.revision,
    confirm_token: renewPreview.confirm_token,
  });
  vi.setSystemTime(baseTime + 2_000);
  expect((await api<Run>(`/certificate-runs/${renewRes.run_id}`)).data.status).toBe("succeeded");
  const edgeAfterRenew = (await api<Certificate>("/certificates/cert-edge-gateway")).data;
  expect(edgeAfterRenew.current_version?.number).toBe(5);
  expect(edgeAfterRenew.auto_renew).toBe(true);

  // 5. Restore version automatically pauses auto_renew.
  const restorePreview = await post<Preview>(api, `/certificates/${edge.id}/restore/preview`, {
    revision: edgeAfterRenew.revision,
    version_id: "ver-edge-3",
  });
  expect(restorePreview.blockers).toEqual([]);
  await post(api, `/certificates/${edge.id}/restore`, {
    revision: edgeAfterRenew.revision,
    version_id: "ver-edge-3",
    confirm_token: restorePreview.confirm_token,
  });
  const edgeAfterRestore = (await api<Certificate>("/certificates/cert-edge-gateway")).data;
  expect(edgeAfterRestore.current_version_id).toBe("ver-edge-3");
  expect(edgeAfterRestore.auto_renew).toBe(false);
  expect(edgeAfterRestore.renewal_state).toBe("paused");

  // 6. Version cleanup: protected version blocked, unprotected V1 deleted.
  const protectedPrev = await post<Preview>(api, `/certificates/${edge.id}/versions/ver-edge-3/delete/preview`, {
    revision: edgeAfterRestore.revision,
  });
  expect(protectedPrev.blockers).toContain("protected");

  const versions = (await api<Version[]>(`/certificates/${edge.id}/versions`)).data;
  const unprotected = versions.find((v) => v.protected_reasons.length === 0)!;
  expect(unprotected).toBeTruthy();
  const delVerPrev = await post<Preview>(api, `/certificates/${edge.id}/versions/${unprotected.id}/delete/preview`, {
    revision: edgeAfterRestore.revision,
  });
  expect(delVerPrev.blockers).toEqual([]);
  await post(api, `/certificates/${edge.id}/versions/${unprotected.id}/delete`, {
    revision: edgeAfterRestore.revision,
    confirm_token: delVerPrev.confirm_token,
  });
  const versionsAfter = (await api<Version[]>(`/certificates/${edge.id}/versions`)).data;
  expect(versionsAfter.some((v) => v.id === unprotected.id)).toBe(false);

  // 7. Delete blockers & exact directory name confirmation.
  const edgeDelPrev = await post<Preview>(api, `/certificates/${edge.id}/delete/preview`, {
    revision: (await api<Certificate>(`/certificates/${edge.id}`)).data.revision,
  });
  expect(edgeDelPrev.blockers).toContain("sync_targets_exist");

  const pay = (await api<Certificate>("/certificates/cert-review-pending")).data;
  const payDelPrev = await post<Preview>(api, `/certificates/${pay.id}/delete/preview`, { revision: pay.revision });
  expect(payDelPrev.blockers).toContain("operation_pending");

  const impDelPrev = await post<Preview>(api, `/certificates/${importedCert.id}/delete/preview`, {
    revision: importedCert.revision,
  });
  expect(impDelPrev.blockers).toEqual([]);
  await expect(
    post(api, `/certificates/${importedCert.id}/delete`, {
      revision: importedCert.revision,
      confirm_token: impDelPrev.confirm_token,
      confirm_directory_name: importedCert.name,
    }),
  ).rejects.toMatchObject({ status: 400 });

  const impDelPrev2 = await post<Preview>(api, `/certificates/${importedCert.id}/delete/preview`, {
    revision: importedCert.revision,
  });
  await post(api, `/certificates/${importedCert.id}/delete`, {
    revision: importedCert.revision,
    confirm_token: impDelPrev2.confirm_token,
    confirm_directory_name: importedCert.directory_name,
  });
  await expect(api(`/certificates/${importedCert.id}`)).rejects.toMatchObject({ status: 404 });
});

it("演练执行记录部分失败重试 DNS 清理、待核实收敛、立即检查与检查设置修订冲突", async () => {
  vi.useFakeTimers({ toFake: ["Date"] });
  const baseTime = Date.now();
  const api = createBackupApi("normal");

  // 1. Retry cleanup on run-api-partial clears cert-api-expiring needs_attention.
  const apiPartialView = render(<CertificatesPage api={api} refresh={0} selectedId="runs:run-api-partial" />);
  fireEvent.click(await screen.findByRole("button", { name: "重试DNS 清理" }));
  await waitFor(() => expect(location.hash).toMatch(/^#\/certificates\/runs:run-/));
  apiPartialView.unmount();

  vi.setSystemTime(baseTime + 1_000);
  const apiCert = (await api<Certificate>("/certificates/cert-api-expiring")).data;
  expect(apiCert.cleanup_state).toBe("completed");
  expect(apiCert.needs_attention).toBe(false);

  // 2. Reconcile run-pay-review converges to succeeded and publishes new version.
  const reviewView = render(<CertificatesPage api={api} refresh={0} selectedId="runs:run-pay-review" />);
  expect(await screen.findByRole("button", { name: "核实原执行" })).toBeTruthy();
  expect(screen.queryByRole("button", { name: /重试/ })).toBeNull();
  fireEvent.click(screen.getByRole("button", { name: "核实原执行" }));
  await waitFor(() => expect(location.hash).toMatch(/^#\/certificates\/runs:run-/));
  reviewView.unmount();

  vi.setSystemTime(baseTime + 2_000);
  const payCert = (await api<Certificate>("/certificates/cert-review-pending")).data;
  expect(payCert.validity).toBe("valid");
  expect(payCert.directory_state).toBe("consistent");
  expect(payCert.needs_attention).toBe(false);
  expect((await api<Run>("/certificate-runs/run-pay-review")).data.status).toBe("succeeded");

  // 3. Immediate check creates a check run.
  const checkRes = await post<Receipt>(api, `/certificates/${payCert.id}/check`, { revision: payCert.revision });
  vi.setSystemTime(baseTime + 3_000);
  expect((await api<Run>(`/certificate-runs/${checkRes.run_id}`)).data).toMatchObject({
    action: "check",
    status: "succeeded",
  });

  // 4. Settings save & revision conflict.
  const initialSettings = (await api<Settings>("/certificate-settings")).data;
  const savedSettings = (
    await api<Settings>("/certificate-settings", {
      method: "PUT",
      ...json({ revision: initialSettings.revision, check_time: "03:45", webhook_ids: ["ops-default", "sec-alert"] }),
    })
  ).data;
  expect(savedSettings.check_time).toBe("03:45");
  expect(savedSettings.revision).toBe(initialSettings.revision + 1);

  await expect(
    api("/certificate-settings", {
      method: "PUT",
      ...json({ revision: initialSettings.revision, check_time: "04:00", webhook_ids: [] }),
    }),
  ).rejects.toMatchObject({ status: 409, details: { reason: "revision_changed" } });
});

it("服务器同步联动服务器详情、任务记录与整机删除阻断，移除后解除阻断", async () => {
  vi.useFakeTimers({ toFake: ["Date"] });
  const baseTime = Date.now();
  const api = createBackupApi("normal");

  // 1. Server detail (edge) shows linked certificates read-only.
  const srvView = render(<ServersPage api={api} refresh={0} selectedId="edge" />);
  fireEvent.click(await screen.findByRole("tab", { name: "主机配置" }));
  expect(await screen.findByText("已关联证书（只读）")).toBeTruthy();
  expect(screen.getByRole("link", { name: "边缘网关主证书" })).toBeTruthy();
  expect(screen.getByRole("link", { name: "开放接口证书" })).toBeTruthy();
  srvView.unmount();

  // 2. Add application server to cert-edge-gateway (staging disabled because untrusted).
  const certView = render(<CertificatesPage api={api} refresh={0} selectedId="list:cert-edge-gateway" />);
  fireEvent.click(await screen.findByRole("button", { name: "添加服务器" }));
  const stagingBox = (await screen.findByLabelText(/预发主机/)) as HTMLInputElement;
  expect(stagingBox.disabled).toBe(true);
  fireEvent.click(screen.getByLabelText(/应用主机/));
  fireEvent.click(screen.getByRole("button", { name: "预览同步范围" }));
  await screen.findByText(/同步范围确认/);
  fireEvent.click(screen.getByRole("button", { name: "确认添加" }));
  await screen.findByText(/已添加 1 台服务器并受理 1 个同步任务/);
  certView.unmount();

  const edgeTargets = (await api<SyncTarget[]>("/certificates/cert-edge-gateway/sync-targets")).data;
  const appTarget = edgeTargets.find((t) => t.server_id === "application")!;
  expect(appTarget.last_task_id).toBeTruthy();

  // Verify certificate_sync task detail renders properly.
  const taskView = render(<TasksPage api={api} refresh={0} selectedId={appTarget.last_task_id!} />);
  expect(await screen.findByRole("heading", { name: "证书同步任务" })).toBeTruthy();
  expect(within(screen.getByRole("region", { name: "证书同步任务" })).getByText("边缘网关主证书")).toBeTruthy();
  taskView.unmount();

  vi.setSystemTime(baseTime + 1_000);
  const edgeTargetsAfter = (await api<SyncTarget[]>("/certificates/cert-edge-gateway/sync-targets")).data;
  expect(edgeTargetsAfter.find((t) => t.server_id === "application")?.state).toBe("synced");

  // 3. Retry failed build target carries retry_of.
  const buildTarget = edgeTargetsAfter.find((t) => t.server_id === "build")!;
  const prevFailTaskId = buildTarget.last_task_id!;
  const retrySync = await post<{ task_id: string }>(api, `/certificates/cert-edge-gateway/sync-targets/${buildTarget.id}/sync`, {
    revision: buildTarget.revision,
    version_id: buildTarget.current_version_id,
    retry_of: prevFailTaskId,
  });
  const retryTask = (await api<{ certificate_sync?: { retry_of: string | null } }>(`/tasks/${retrySync.task_id}`)).data;
  expect(retryTask.certificate_sync?.retry_of).toBe(prevFailTaskId);
  vi.setSystemTime(baseTime + 2_000);
  expect(
    (await api<SyncTarget[]>("/certificates/cert-edge-gateway/sync-targets")).data.find((t) => t.id === buildTarget.id)?.state,
  ).toBe("synced");

  // 4. Reconcile needs_review target on edge (cert-api-expiring).
  const apiTarget = (await api<SyncTarget[]>("/certificates/cert-api-expiring/sync-targets")).data[0];
  expect(apiTarget.state).toBe("needs_review");
  await expect(
    api(`/certificates/cert-api-expiring/sync-targets/${apiTarget.id}?revision=${apiTarget.revision}`, { method: "DELETE" }),
  ).rejects.toMatchObject({ status: 409, details: { reason: "outcome_unknown" } });

  await post(api, `/certificates/cert-api-expiring/sync-targets/${apiTarget.id}/reconcile`, { revision: apiTarget.revision });
  expect((await api<SyncTarget[]>("/certificates/cert-api-expiring/sync-targets")).data[0].state).toBe("needs_review");
  vi.setSystemTime(baseTime + 3_000);
  const reconciledTarget = (await api<SyncTarget[]>("/certificates/cert-api-expiring/sync-targets")).data[0];
  expect(reconciledTarget.state).toBe("synced");

  // 5. Removing all sync targets from edge lifts sync_targets_exist blocker in server delete preview.
  const beforeDel = await post<{ blockers: { reason: string }[] }>(api, "/servers/edge/delete-preview");
  expect(beforeDel.blockers.some((b) => b.reason === "sync_targets_exist")).toBe(true);

  for (const t of (await api<SyncTarget[]>("/servers/edge/certificate-sync-targets")).data) {
    await api(`/certificates/${t.certificate_id}/sync-targets/${t.id}?revision=${t.revision}`, { method: "DELETE" });
  }
  const afterDel = await post<{ blockers: { reason: string }[] }>(api, "/servers/edge/delete-preview");
  expect(afterDel.blockers.some((b) => b.reason === "sync_targets_exist")).toBe(false);
});

it("覆盖 empty、error、readonly、failed、review 场景与未模拟写拒绝且零真实网络请求", async () => {
  vi.useFakeTimers({ toFake: ["Date"] });
  const baseTime = Date.now();
  const fetchSpy = vi.fn();
  vi.stubGlobal("fetch", fetchSpy);

  // empty
  const emptyApi = createBackupApi("empty");
  expect((await emptyApi<Certificate[]>("/certificates")).data).toEqual([]);
  expect((await emptyApi<Account[]>("/certificate-accounts")).data).toEqual([]);
  expect((await emptyApi<Credential[]>("/cloudflare/credentials")).data).toEqual([]);

  // error
  const errorApi = createBackupApi("error");
  for (const path of ["/certificates", "/certificate-accounts", "/certificate-runs", "/certificate-settings", "/cloudflare/credentials"]) {
    await expect(errorApi(path)).rejects.toMatchObject({ status: 503 });
  }

  // readonly
  const readonlyApi = createBackupApi("readonly");
  await expect(readonlyApi("/certificate-settings", { method: "PUT", ...json({ revision: 1, check_time: "01:00", webhook_ids: [] }) }))
    .rejects.toMatchObject({ status: 403, code: "READ_ONLY" });
  await expect(readonlyApi("/cloudflare/credentials/cf-primary/verify", { method: "POST", ...json({ revision: 2 }) }))
    .rejects.toMatchObject({ status: 403, code: "READ_ONLY" });

  // failed scene -> renew fails at dns_timeout
  const failApi = createBackupApi("failed");
  const failCert = (await failApi<Certificate>("/certificates/cert-edge-gateway")).data;
  const failPrev = await post<Preview>(failApi, `/certificates/${failCert.id}/renew/preview`, { revision: failCert.revision });
  const failRes = await post<Receipt>(failApi, `/certificates/${failCert.id}/renew`, {
    revision: failCert.revision,
    confirm_token: failPrev.confirm_token,
  });
  vi.setSystemTime(baseTime + 1_000);
  expect((await failApi<Run>(`/certificate-runs/${failRes.run_id}`)).data).toMatchObject({
    status: "failed",
    reason: "dns_timeout",
  });

  // review scene -> renew lands in needs_review
  const revApi = createBackupApi("review");
  const revCert = (await revApi<Certificate>("/certificates/cert-edge-gateway")).data;
  const revPrev = await post<Preview>(revApi, `/certificates/${revCert.id}/renew/preview`, { revision: revCert.revision });
  const revRes = await post<Receipt>(revApi, `/certificates/${revCert.id}/renew`, {
    revision: revCert.revision,
    confirm_token: revPrev.confirm_token,
  });
  vi.setSystemTime(baseTime + 2_000);
  expect((await revApi<Run>(`/certificate-runs/${revRes.run_id}`)).data).toMatchObject({
    status: "needs_review",
    reason: "outcome_unknown",
  });

  // Reset restores initial sample.
  const first = createBackupApi("normal");
  const s1 = (await first<Settings>("/certificate-settings")).data;
  await first("/certificate-settings", { method: "PUT", ...json({ revision: s1.revision, check_time: "05:00", webhook_ids: [] }) });
  expect((await createBackupApi("normal")<Settings>("/certificate-settings")).data.check_time).toBe("02:30");

  // Unsimulated writes rejected with 501 NOT_SIMULATED.
  for (const [path, method] of [
    ["/cloudflare/credentials/cf-primary/zones/zone-example-org/records", "POST"],
    ["/certificates/cert-edge-gateway/unknown", "POST"],
    ["/certificate-runs", "DELETE"],
  ] as const) {
    const err = await first(path, { method }).catch((e: unknown) => e);
    expect(err).toBeInstanceOf(ApiError);
    expect(err).toMatchObject({ status: 501, code: "NOT_SIMULATED" });
  }

  expect(fetchSpy).not.toHaveBeenCalled();
});
