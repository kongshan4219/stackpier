import { render, screen, fireEvent } from "@testing-library/react";
import { expect, it, vi } from "vitest";
import { BackupsPage } from "../../src/backups";
import { NotificationProvider } from "../../src/notifications";
import { createBackupApi as create } from "../../src/prototype-backups";
import type { BackupRecord } from "../../src/backup-records";
import type { Plan } from "../../src/backup-plan-editor";

it("原型通过正式备份页停用计划，重建场景恢复初始数据", async () => {
  const api = create("normal");
  render(<NotificationProvider><BackupsPage api={api} refresh={0} /></NotificationProvider>);
  fireEvent.click(await screen.findByRole("switch", { name: "停用 每日业务备份" }));
  expect(await screen.findByRole("switch", { name: "启用 每日业务备份" })).toBeTruthy();
  expect((await create("normal")<Plan>("/backup-plans/daily")).data.enabled).toBe(true);
});

it("模拟执行经过运行中到成功并生成可筛选的恢复点", async () => {
  const api = create("normal");
  const post = { method: "POST" };
  const { data } = await api<{ batch_id: string }>("/backup-plans/daily/run", post);
  const batch = "/backup-batches/" + data.batch_id;
  expect((await api(batch)).data).toMatchObject({ status: "running" });
  vi.useFakeTimers();
  try {
    vi.setSystemTime(Date.now() + 60000);
    expect((await api(batch)).data).toMatchObject({ status: "succeeded" });
    expect((await api("/workload-backups?batch_id=" + data.batch_id)).meta?.total).toBeGreaterThan(0);
  } finally { vi.useRealTimers(); }
});

it("新增计划默认停用，取消批次不会产生恢复点", async () => {
  const api = create("normal");
  const { data: sample } = await api<Plan>("/backup-plans/daily");
  const { data: copy } = await api<Plan>("/backup-plans", { method: "POST", body: JSON.stringify(sample) });
  expect(copy.enabled).toBe(false);
  expect(copy.next_runs).toHaveLength(3);
  const path = "/backup-plans/" + copy.id + "/run";
  const post = { method: "POST" };
  const { data } = await api<{ batch_id: string }>(path, post);
  await expect(api(path, post)).rejects.toMatchObject({ status: 409 });
  const batch = "/backup-batches/" + data.batch_id;
  await api(batch + "/cancel", post);
  expect((await api(batch)).data).toMatchObject({ status: "cancelled" });
  expect((await api("/workload-backups?batch_id=" + data.batch_id)).data).toEqual([]);
});

it("保护备份后预览阻断删除，旧响应保持不变", async () => {
  const api = create("normal");
  const { data: [record] } = await api<BackupRecord[]>("/workload-backups");
  const base = "/workload-backups/" + record.id;
  await api(base + "/protection", { method: "PUT", body: JSON.stringify({ protected: true }) });
  expect(record.protected).toBe(false);
  expect((await api(base + "/delete-preview", { method: "POST" })).data)
    .toMatchObject({ blockers: [{ reason: "backup_protected" }] });
  await expect(api(base + "/delete", { method: "POST" })).rejects.toThrow();
  expect((await api("/workload-backups?protected=true")).meta?.total).toBe(1);
});

it("空数据、读取失败、只读和未支持操作均不发网络请求", async () => {
  const fetch = vi.fn();
  vi.stubGlobal("fetch", fetch);
  expect((await create("empty")("/backup-plans")).data).toEqual([]);
  await expect(create("error")("/backup-plans")).rejects.toMatchObject({ status: 503 });
  await expect(create("readonly")("/backup-plans/daily/disable", { method: "POST" })).rejects.toMatchObject({ status: 403 });
  await expect(create("normal")("/workload-backups/a/download-ticket", { method: "POST" })).rejects.toMatchObject({ status: 409 });
  await expect(create("normal")("/system/settings/master-key", { method: "POST" })).rejects.toThrow(/未模拟/);
  expect(fetch).not.toHaveBeenCalled();
});
