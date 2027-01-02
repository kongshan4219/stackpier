import { ApiError } from "./api";
import type { Preview } from "./backup-common";

export function conflict(message: string): never {
  throw new ApiError(409, "PROTOTYPE_CONFLICT", message);
}

type Job = { id?: string; result?: string; finish?: () => void; size?: number };

export function createOperations() {
  const approvals = new Map<string, { key: string; expires: number }>();
  const jobs = new Map<string, Job & { kind: string; start: number; duration: number }>();
  let serial = 0;
  function preview(path: string, input: object, scope: object, blocker?: string): Preview {
    const expires = Date.now() + 300000;
    const token = "preview-" + ++serial;
    if (!blocker) approvals.set(token, { key: path + JSON.stringify(input), expires });
    return { scope, confirm_token: blocker ? undefined : token, expires_at: new Date(expires).toISOString(),
      blockers: blocker ? [{ message: blocker }] : [], warnings: [] };
  }
  function confirm(path: string, input: object & { confirm_token?: string }) {
    const { confirm_token = "", ...fields } = input;
    const approval = approvals.get(confirm_token);
    if (!approval || approval.key !== path + JSON.stringify(fields) || approval.expires <= Date.now())
      conflict("预览已失效或操作范围变化，请重新预览。");
    approvals.delete(confirm_token);
  }
  function start(kind: string, duration = 0, job: Job = {}) {
    const id = job.id ?? kind + "-" + ++serial;
    jobs.set(id, { ...job, kind, duration, start: Date.now() });
    return { operation_id: id };
  }
  function advance() {
    for (const job of jobs.values()) {
      if (job.finish && Date.now() - job.start >= job.duration) {
        job.finish();
        job.finish = undefined;
      }
    }
  }
  function status(id: string) {
    const job = jobs.get(id);
    if (!job) throw new ApiError(404, "NOT_FOUND", "当前场景没有此操作。");
    const ratio = job.duration ? Math.min(1, (Date.now() - job.start) / job.duration) : 1;
    return { operation_id: id, kind: job.kind, status: ratio === 1 ? "succeeded" : "running",
      stage: ratio === 1 ? "completed" : job.kind === "reconcile" ? "reconcile" : "verify",
      bytes_done: Math.round(ratio * (job.size ?? 0)), bytes_total: job.size, result_id: ratio === 1 ? job.result : undefined };
  }
  return { preview, confirm, start, advance, status };
}

export type Operations = ReturnType<typeof createOperations>;
