import { fireEvent, render, screen, within } from "@testing-library/react";
import { expect, it, vi } from "vitest";
import { ApiError } from "../../src/api";
import type { Workload } from "../../src/types";
import { WorkloadsPage } from "../../src/workloads";
import { mockApi } from "./component-api";

type Config = Workload & { spec_json: Record<string, unknown>; env_json: Record<string, string> };
const server = { id: "edge", name: "边缘节点", host: "edge.test" };
const workload: Config = {
  id: "report-service", server_id: server.id, slug: "reports", name: "报表服务", description: "生成日报",
  type: "systemd_service", desired_state: "running", observed_state: "running",
  config_revision: 4, deployed_revision: 4, has_pending_changes: false,
  spec_json: { exec_start: "/usr/bin/reports", run_user: "reports", extra_unit_options: { RestartSec: "5s" } },
  env_json: { LOG_LEVEL: "info" }, data_mappings: { file: ["reports.ini:conf/reports.ini"] },
  last_synced_at: null, created_at: "2026-01-11T10:00:00Z", updated_at: "2026-01-12T10:00:00Z",
};

function renderWorkload() {
  let current = workload;
  function persist(changes: Partial<Config>) {
    current = { ...current, ...changes, config_revision: current.config_revision + 1, has_pending_changes: true };
    return current;
  }
  const patch = vi.fn(persist);
  const api = mockApi((path, options) => {
    const method = options.method ?? "GET";
    if (path === `/workloads/${workload.id}`) {
      if (method === "GET") return current;
      if (method === "PATCH") return patch(JSON.parse(String(options.body)));
    }
    if (method === "GET" && path === "/servers") return [server];
    if (method === "GET" && new URL(path, "http://stackpier.test").pathname === "/tasks") return [];
    throw new Error(`Unexpected request ${method} ${path}`);
  });
  render(<WorkloadsPage api={api} selectedId={workload.id} refresh={0} />);
  return { patch, persist };
}

async function openEditor() {
  fireEvent.click(await screen.findByRole("button", { name: "编辑配置" }));
  const editor = within(screen.getByRole("region", { name: "编辑期望配置" }));
  const save = await editor.findByRole<HTMLButtonElement>("button", { name: "保存配置" });
  return { editor, save };
}

it("identifies the invalid mapping line and saves the corrected directories alongside the existing file mapping", async () => {
  const { patch } = renderWorkload();
  const { editor, save } = await openEditor();
  const directories = editor.getByRole<HTMLTextAreaElement>("textbox", { name: "目录映射" });
  const mirrorWarning = "下次部署将删除此目标目录中本地没有的内容。";
  expect(screen.getByText("修订一致")).toBeTruthy();
  expect(editor.queryByText(mirrorWarning)).toBeNull();

  const invalid = "templates:views\nassets:../public";
  fireEvent.change(directories, { target: { value: invalid } });
  expect(editor.getByText(mirrorWarning)).toBeTruthy();
  fireEvent.click(save);
  expect((await editor.findByRole("alert")).textContent).toContain("目录映射第 2 行的路径不能含有空路径段、. 或 ..");
  expect(directories.value).toBe(invalid);
  expect(patch).not.toHaveBeenCalled();

  fireEvent.change(directories, { target: { value: "templates:views\nassets:public" } });
  fireEvent.click(save);
  expect(await screen.findByText("待部署")).toBeTruthy();
  expect(screen.getByText("配置已保存。通过部署将变更应用到目标服务器。")).toBeTruthy();
  expect(screen.queryByRole("region", { name: "编辑期望配置" })).toBeNull();
  expect(screen.getByRole("row", { name: "目录 assets public" })).toBeTruthy();
  expect(screen.getByText(mirrorWarning)).toBeTruthy();
  expect(patch.mock.calls).toEqual([[{ data_mappings: {
    file: ["reports.ini:conf/reports.ini"], directory: ["templates:views", "assets:public"],
  } }]]);
});

it("retains a rejected command for correction and preserves the other systemd options in the replacement spec", async () => {
  const { patch } = renderWorkload();
  const invalidCommand = "/usr/bin/reports \\";
  const correctedCommand = "/usr/bin/reports --daily";
  patch.mockImplementationOnce(() => {
    throw new ApiError(400, "VALIDATION_ERROR", "启动命令不能以反斜杠结尾", {
      field: "spec.exec_start", reason: "trailing_backslash",
    });
  });
  const { editor, save } = await openEditor();
  const command = editor.getByRole<HTMLInputElement>("textbox", { name: "启动命令（ExecStart）" });
  fireEvent.change(command, { target: { value: invalidCommand } });
  fireEvent.click(save);
  expect((await editor.findByRole("alert")).textContent).toContain("启动命令不能以反斜杠结尾");
  expect(editor.getByText("spec_json.exec_start")).toBeTruthy();
  expect(command.value).toBe(invalidCommand);
  expect(screen.getByText("修订一致")).toBeTruthy();

  fireEvent.change(command, { target: { value: correctedCommand } });
  fireEvent.click(save);
  expect(await screen.findByText("待部署")).toBeTruthy();
  expect(patch.mock.calls).toEqual([
    [{ spec_json: { ...workload.spec_json, exec_start: invalidCommand } }],
    [{ spec_json: { ...workload.spec_json, exec_start: correctedCommand } }],
  ]);
});

it("blocks a second save when a lost response is followed by a newer revision", async () => {
  const { patch, persist } = renderWorkload();
  patch.mockImplementationOnce((changes) => {
    persist(changes);
    throw new ApiError(0, "NETWORK_ERROR", "连接已中断");
  });
  const { editor, save } = await openEditor();
  const name = editor.getByRole<HTMLInputElement>("textbox", { name: "名称" });
  fireEvent.change(name, { target: { value: "每日报表" } });
  fireEvent.click(save);
  expect(await editor.findByText(/当前为修订 5，编辑时为修订 4/)).toBeTruthy();
  expect(name.value).toBe("每日报表");
  expect(save.disabled).toBe(true);
  fireEvent.click(save);
  expect(patch.mock.calls).toEqual([[{ name: "每日报表" }]]);

  fireEvent.click(editor.getByRole("button", { name: "取消" }));
  expect(await screen.findByRole("heading", { name: "每日报表" })).toBeTruthy();
  expect(screen.getByText("待部署")).toBeTruthy();
});
