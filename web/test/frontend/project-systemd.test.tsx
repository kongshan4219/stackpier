import { fireEvent, screen, waitFor } from "@testing-library/react";
import { render } from "./render-notifications";
import { expect, it, vi } from "vitest";
import { WorkloadsPage } from "../../src/instance-workloads";
import { mockApi } from "./component-api";

const timer = {
  id: "timer", name: "日报", server_id: "s", slug: "daily", type: "systemd_timer",
  template_name: "reports", desired_state: "disabled", observed_state: "disabled",
  spec_json: { exec_start: "/bin/sh ./run.sh", working_dir: ".", schedule_type: "cron", schedule: "0 8 * * *", persistent: false },
  env_json: {}, config_revision: 2, deployed_revision: 2, remote_touched: true,
};

it("switches configuration shape, preserves disabled and explicitly turns off persistent catch-up", async () => {
  const send = vi.fn();
  const api = mockApi((path, opts) => {
    if (path === "/servers") return [{ id: "s", name: "测试" }];
    if (path === "/project-templates") return [{ template_name: "reports", latest_version: 55 }];
    if (path.endsWith("/versions/55")) return { entries: [{ path: "run.sh", type: "file" }] };
    if (opts.method === "POST") { send(JSON.parse(String(opts.body))); return timer; }
    return [];
  });
  render(<WorkloadsPage api={api} refresh={0} />);
  fireEvent.click(screen.getByRole("button", { name: "新建工作负载" }));
  await screen.findByRole("option", { name: "测试" });
  const change = (label: string, value: string) => fireEvent.change(screen.getByLabelText(label), { target: { value } });
  change("服务器", "s"); change("实例标识", "daily"); change("显示名称", "日报");
  change("工作负载类型", "systemd_service");
  expect(screen.getByLabelText("重启策略")).toBeTruthy();
  change("工作负载类型", "systemd_timer");
  expect(screen.queryByLabelText("程序文件")).toBeNull();
  expect(screen.queryByLabelText("重启策略")).toBeNull();
  expect((screen.getByLabelText("期望状态") as HTMLSelectElement).value).toBe("enabled");
  change("项目模板", "reports"); change("期望状态", "disabled");
  change("执行命令", timer.spec_json.exec_start); change("定时规则", "cron"); change("定时表达式", "0 8 * * *");
  fireEvent.click(screen.getByLabelText("错过后补跑"));
  const save = screen.getByRole("button", { name: "保存草稿" }) as HTMLButtonElement;
  await waitFor(() => expect(save.disabled).toBe(false));
  fireEvent.click(save);
  await waitFor(() => expect(send).toHaveBeenCalledWith(expect.objectContaining({
    desired_state: "disabled", type: "systemd_timer", spec_json: timer.spec_json,
  })));
});

it("keeps schedule controls separate from manual execution and blocks trigger during recovery", async () => {
  render(<WorkloadsPage selectedId="timer" api={mockApi(() => ({ ...timer, start_block_reason: "sync_incomplete" }))} refresh={0} />);
  const trigger = await screen.findByRole("button", { name: "立即触发" });
  expect((trigger as HTMLButtonElement).disabled).toBe(true);
  expect((screen.getByRole("button", { name: "启用计划" }) as HTMLButtonElement).disabled).toBe(true);
  expect((screen.getByRole("button", { name: "停用计划" }) as HTMLButtonElement).disabled).toBe(false);
  expect(screen.queryByRole("button", { name: "重启" })).toBeNull();
});

it("retains rejected edits in the current project editor and resubmits the complete corrected spec", async () => {
  const send = vi.fn();
  const state = { ...timer, description: "", latest_version: 55, deployed_version: 55, synced_version: 55 };
  const api = mockApi((path, opts) => {
    if (path === "/servers") return [{ id: "s", name: "测试" }];
    if (path === "/project-templates") return [{ template_name: "reports", latest_version: 55 }];
    if (path.endsWith("/versions/55")) return { entries: [{ path: "run.sh", type: "file" }] };
    if (opts.method === "PATCH" && path === "/workloads/timer") {
      send(JSON.parse(String(opts.body)));
      if (send.mock.calls.length === 1) throw new Error("无效执行命令");
      return { ...state, config_revision: 3, spec_json: { ...timer.spec_json, exec_start: "/bin/sh ./run.sh --ok" } };
    }
    if (path === "/workloads/timer") return state;
    return [];
  });
  render(<WorkloadsPage selectedId="timer" api={api} refresh={0} />);
  fireEvent.click(await screen.findByRole("button", { name: "编辑配置" }));
  const command = await screen.findByLabelText("执行命令");
  fireEvent.change(command, { target: { value: "bad command" } });
  const save = screen.getByRole<HTMLButtonElement>("button", { name: "保存配置" });
  await waitFor(() => expect(save.disabled).toBe(false));
  fireEvent.click(save);
  await screen.findByText("无效执行命令");
  expect((command as HTMLInputElement).value).toBe("bad command");
  fireEvent.change(command, { target: { value: "/bin/sh ./run.sh --ok" } });
  await waitFor(() => expect(save.disabled).toBe(false));
  fireEvent.click(save);
  await waitFor(() => expect(send).toHaveBeenLastCalledWith(expect.objectContaining({ spec_json: { ...timer.spec_json, exec_start: "/bin/sh ./run.sh --ok" } })));
});
