import { act, render, screen, within } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { TasksPage } from "../../src/resources";
import type { MappingResult, Task } from "../../src/types";
import { deferred, mockApi } from "./component-api";

const running: Task = {
  id: "deployment-12", action: "deploy", status: "running", server_id: "edge", workload_id: "reports",
  payload_json: { workload_name: "报表服务", workload_slug: "reports", config_revision: 7 },
  output: "", error_code: "", error_message: "", created_at: "2026-01-12T11:00:00Z",
  started_at: "2026-01-12T11:00:05Z", finished_at: null,
};
const finishedAt = "2026-01-12T11:01:00Z";
const mapping: MappingResult = {
  target_path: "/srv/reports/config/app.toml", kind: "file", raw_mapping: "app.toml:config/app.toml",
  result: "confirmed", updated_at: finishedAt,
};

afterEach(() => { vi.useRealTimers(); });

async function pollTo(terminal: Task) {
  vi.useFakeTimers();
  const first = deferred<Task>();
  const read = vi.fn().mockReturnValueOnce(first.promise).mockResolvedValue(terminal);
  const api = mockApi((path, options) => {
    if (path !== "/tasks/deployment-12" || (options.method ?? "GET") !== "GET") {
      throw new Error(`Unexpected task request ${path}`);
    }
    return read();
  });
  render(<TasksPage api={api} selectedId={running.id} refresh={0} />);
  expect(screen.getByRole("status").textContent).toContain("正在读取任务");
  await act(async () => first.resolve(running));
  expect(screen.getByText("运行中")).toBeTruthy();
  expect(screen.getByText("等待任务输出…")).toBeTruthy();
  await act(async () => { await vi.advanceTimersByTimeAsync(2_999); });
  expect(read).toHaveBeenCalledTimes(1);
  await act(async () => { await vi.advanceTimersByTimeAsync(1); });
  expect(read).toHaveBeenCalledTimes(2);
  return read;
}

it("polls a running deployment to success and presents its output and confirmed mapping", async () => {
  const output = "读取配置完成\n部署完成";
  const read = await pollTo({ ...running, status: "succeeded", finished_at: finishedAt, output, mapping_results: [mapping] });
  const details = within(screen.getByRole("region", { name: "部署任务" }));
  expect(details.getByText("成功")).toBeTruthy();
  expect(details.getByText("报表服务")).toBeTruthy();
  expect(details.getByText("7")).toBeTruthy();
  expect(details.queryByText("失败原因")).toBeNull();
  expect(screen.getByLabelText("任务输出", { selector: "pre" }).textContent).toBe(output);
  const row = within(screen.getByRole("row", { name: /config\/app\.toml/ }));
  for (const name of [mapping.target_path, "文件", mapping.raw_mapping, "已确认"]) {
    expect(row.getByRole("cell", { name })).toBeTruthy();
  }
  await act(async () => { await vi.advanceTimersByTimeAsync(9_000); });
  expect(read).toHaveBeenCalledTimes(2);
});

it("polls to a failed deployment and links a namespace conflict to the affected server's inventory", async () => {
  const reason = "首次部署复查失败 (reason=namespace_residuals_exist; paths=/srv/reports/data)";
  const read = await pollTo({ ...running, status: "failed", finished_at: finishedAt, sync_failure_stage: "prepare",
    error_code: "CONFLICT", error_message: reason, mapping_results: [{ ...mapping, result: "not_started" }],
  });
  const details = within(screen.getByRole("region", { name: "部署任务" }));
  expect(details.getByText("失败")).toBeTruthy();
  expect(details.getByText("CONFLICT")).toBeTruthy();
  expect(details.getByText(reason)).toBeTruthy();
  expect(details.getByText("准备与校验（prepare）")).toBeTruthy();
  const guidance = within(details.getByRole("complementary", { name: "首次部署复查发现工作目录路径已被占用" }));
  expect(guidance.getByRole("link", { name: "映射目标清单" }).getAttribute("href")).toBe("#/volumes/edge");
  expect(screen.getByRole("cell", { name: "未开始" })).toBeTruthy();
  expect(screen.getByText("此任务没有输出。")).toBeTruthy();
  await act(async () => { await vi.advanceTimersByTimeAsync(9_000); });
  expect(read).toHaveBeenCalledTimes(2);
});
