import { fireEvent, screen, waitFor } from "@testing-library/react";
import { render } from "./render-notifications";
import { expect, it, vi } from "vitest";
import { WorkloadsPage } from "../../src/instance-workloads";
import { demoApi } from "../../src/demo";
import { mockApi } from "./component-api";

const draft = {
  id: "w", name: "网站", server_id: "s", slug: "site", type: "binary", template_name: "web",
  latest_version: 3, spec_json: { executable: "bin/app", args: [] }, env_json: {}, desired_state: "running",
  observed_state: "unknown", config_revision: 1, deployed_revision: 0, has_pending_changes: true,
};
const plan = {
  template_name: "web", target_version: 3, config_revision: 1, sync_versions: [2, 3],
  file_changes: { added: 1, modified: 2, deleted: 0 }, extra_deletions: [{ path: "bin/tmp", version: 2 }],
  repairs: [], unexpected_overwrites: [], conflicts: [], deploy_token: "unique",
};

it("opens the read-only demo using a registered binary template", async () => {
  render(<WorkloadsPage refresh={0} selectedId="worker" api={demoApi} readOnly />);
  await screen.findByText("bin/worker");
  expect((screen.getByRole("button", { name: "预览部署" }) as HTMLButtonElement).disabled).toBe(true);
});

it("shows all intermediate risks and sends only the confirmed token", async () => {
  const send = vi.fn();
  render(<WorkloadsPage refresh={0} selectedId="w" api={mockApi((path, init) => {
    if (path === "/workloads/w/deploy-preview") return { ...plan, backup_impact: { affected_plans: 1,
      plans: [{ plan_id: "affected", name: "每日复制", enabled: true, reason: "missing_credentials" }] } };
    if (path === "/workloads/w/actions/deploy") {
      send(JSON.parse(String(init.body)));
      return { task_id: "t" };
    }
    if (path === "/tasks/t") return { id: "t", action: "deploy", status: "succeeded" };
    return draft;
  })} />);
  fireEvent.click(await screen.findByRole("button", { name: "预览部署" }));
  await screen.findByText(/bin\/tmp/);
  expect(screen.getByRole("link", { name: "每日复制" }).getAttribute("href")).toBe("#/backups/plans:affected");
  screen.getByText(/需补齐环境变量/);
  expect(send).not.toHaveBeenCalled();
  fireEvent.click(await screen.findByRole("button", { name: "确认部署" }));
  await waitFor(() => expect(send).toHaveBeenCalledWith({ deploy_token: "unique" }));
  await screen.findByText("部署成功");
});

it("keeps stop available during recovery and blocks a conflicting preview", async () => {
  render(<WorkloadsPage refresh={0} selectedId="w" api={mockApi(path => path.endsWith("deploy-preview")
    ? { ...plan, conflicts: [{ message: "中间版冲突", path: "data", version: 2 }], deploy_token: undefined }
    : { ...draft, remote_touched: true, start_block_reason: "sync_incomplete", sync_incomplete: true })} />);
  expect((await screen.findByRole("button", { name: "启动" }) as HTMLButtonElement).disabled).toBe(true);
  expect((screen.getByRole("button", { name: "停止" }) as HTMLButtonElement).disabled).toBe(false);
  fireEvent.click(screen.getByRole("button", { name: "预览部署" }));
  await screen.findByText(/中间版冲突/);
  expect(screen.queryByRole("button", { name: "确认部署" })).toBeNull();
});
