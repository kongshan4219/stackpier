import { afterEach, expect, it, vi } from "vitest";
import type { BackupRecord } from "../../src/backup-records";
import type { Preview } from "../../src/backup-common";
import type { ProjectWorkload } from "../../src/instance-editor";
import type { Storage } from "../../src/backups";
import { createBackupApi } from "../../src/prototype-backups";

afterEach(() => vi.useRealTimers());
function setup(scene = "normal") {
  vi.useFakeTimers();
  const api = createBackupApi(scene);
  const post = async <T>(path: string, body: object = {}) =>
    (await api<T>(path, { method: "POST", body: JSON.stringify(body) })).data;
  return { api, post };
}

it("导入保留会话元数据，未传完不能提交，完成后可预览样例下载", async () => {
  const { api, post } = setup();
  const draft = { template_id: "web", version: 1, entries: [{ path: "demo.sql", type: "file", size: 3, sha256: "a".repeat(64) }] };
  const preview = await post<Preview>("/backup-imports/preview", draft);
  const { import_id } = await post<{ import_id: string }>("/backup-imports", { ...draft, confirm_token: preview.confirm_token });
  const path = "/backup-imports/" + import_id;
  await expect(post(path + "/commit")).rejects.toThrow();
  const upload = api(path + "/files/0", { method: "PUT", body: new File(["abc"], "demo.sql") });
  await vi.advanceTimersByTimeAsync(1000);
  await upload;
  expect((await api(path)).data).toMatchObject({ entries: [{ received: true }] });
  await post(path + "/commit");
  await vi.advanceTimersByTimeAsync(5000);
  const { data: [record] } = await api<BackupRecord[]>("/workload-backups");
  expect(record.source_kind).toBe("import");
  const download = await post<Preview>("/workload-backups/" + record.id + "/download-preview", { object_id: record.objects![0].id });
  expect(download.scope).toMatchObject({ download_filename: expect.stringMatching(/\.txt$/) });
  const ticket = "/workload-backups/" + record.id + "/download-ticket";
  const request = { object_id: record.objects![0].id, confirm_token: download.confirm_token };
  const receipt = await post<{ sample: string }>(ticket, request);
  expect(receipt.sample).not.toContain("demo.sql");
  await expect(post(ticket, request)).rejects.toThrow(/预览/);
});

it("存储迁移拒绝无效路径，确认切换后可回滚，其他场景不受影响", async () => {
  const { api, post } = setup();
  const path = "/backup-storage";
  const original = (await api<Storage>(path)).data.primary.path;
  const body = { target_role: "primary", new_path: "/mnt/archive" };
  expect((await post<Preview>(path + "/migrate-preview", { ...body, new_path: "../bad" })).blockers.length).toBeGreaterThan(0);
  const { confirm_token } = await post<Preview>(path + "/migrate-preview", body);
  await expect(post(path + "/migrate", { ...body, new_path: "/other", confirm_token })).rejects.toThrow();
  const { operation_id } = await post<{ operation_id: string }>(path + "/migrate", { ...body, confirm_token });
  expect((await api<Storage>(path)).data.primary.path).toBe(body.new_path);
  expect((await createBackupApi("normal")<Storage>(path)).data.primary.path).toBe(original);
  await post(path + "/migrate-rollback", { operation_id });
  expect((await api<Storage>(path)).data.primary.path).toBe(original);
});

it.each([["script", "normal"], ["extract", "normal"], ["script", "review"], ["extract", "failed"]])(
  "从备份创建草稿，确认 %s 恢复并单独记录业务验证（%s）", async (restore_mode, scene) => {
  const { api, post } = setup(scene);
  const { data: [record] } = await api<BackupRecord[]>("/workload-backups");
  const source = "/workload-backups/" + record.id;
  const options = (await api<{ candidates: {target_version: number}[] }>(source + "/restore-options")).data;
  const initial_backup = { backup_id: record.id, restore_mode, target_version: options.candidates[0].target_version,
    ...(restore_mode === "extract" && { extract_subdir: "data" }) };
  const w = await post<ProjectWorkload>("/workloads", { name: "恢复样例", slug: "restore", server_id: "edge",
    type: "docker_compose", template_id: record.template_id, initial_backup, spec_json: {}, env_json: {} });
  const path = "/workloads/" + w.id;
  expect((await post<Preview>(source + "/delete-preview")).blockers).toMatchObject([{ reason: "backup_in_use" }]);
  const preview = await post<{deploy_token: string}>(path + "/deploy-preview");
  expect(preview).toMatchObject({ restore: initial_backup });
  const { task_id } = await post<{task_id: string}>(path + "/actions/deploy", { deploy_token: preview.deploy_token });
  expect((await api("/tasks/" + task_id)).data).toMatchObject({ status: "running" });
  vi.advanceTimersByTime(10000);
  if (scene === "failed") {
    expect((await api(path + "/restore")).data).toMatchObject({ phase: "failed", published: false });
    await expect(post(path + "/restore/verification", { passed: true, checks: ["登录"] })).rejects.toThrow();
    return;
  }
  if (scene === "review") {
    expect((await api(path + "/restore")).data).toMatchObject({ phase: "needs_review" });
    await post(path + "/restore/reconcile");
  }
  expect((await api(path + "/restore")).data).toMatchObject({ phase: "consumed", verification: "pending" });
  await post(path + "/restore/verification", { passed: true, checks: ["登录"] });
  expect((await api(source)).data).toMatchObject({ verification: "passed" });
});

it("转换旧库后，实例备份写入双盘，任务筛选跟随实例", async () => {
  const { api, post } = setup("legacy");
  const review = await post<Preview>("/backup-storage/legacy-convert-preview");
  await post("/backup-storage/legacy-convert", { confirm_token: review.confirm_token, selected_destination_id: "mirror" });
  expect((await api("/backup-storage")).data).toMatchObject({
    storage_mode: "dual", independent: { path: "/mnt/mirror" }, destinations: [{ id: "history", readonly: true }],
  });
  const { confirm_token } = await post<Preview>("/workloads/web/backup-preview");
  const batch = await post<{ batch_id: string }>("/workloads/web/backups", { confirm_token });
  vi.advanceTimersByTime(11000);
  const { data: [record] } = await api<BackupRecord[]>("/workload-backups?batch_id=" + batch.batch_id);
  expect(record.objects?.map(o => o.storage_tier)).toEqual(["primary", "independent"]);
  const { task_id } = await post<{ task_id: string }>("/workloads/web/actions/stop");
  expect((await api<{ id: string }[]>("/tasks?workload_id=web&status=running")).data[0].id).toBe(task_id);
  vi.advanceTimersByTime(3000);
  expect((await api("/workloads/web")).data).toMatchObject({ observed_state: "stopped" });
});
