import { fireEvent, screen, waitFor } from "@testing-library/react";
import { render } from "./render-notifications";
import { expect, it, vi } from "vitest";
import { WorkloadsPage } from "../../src/instance-workloads";
import { mockApi } from "./component-api";

const app = {
  id: "stack", type: "docker_compose", name: "网站", template_name: "web", remote_touched: true,
  spec_json: { compose_file: "ops/stack" }, desired_state: "running", observed_state: "running",
  compose_services: [{ service: "api", containers: [
    { name: "api-1", state: "running", health: "none", exit_code: null },
    { name: "api-2", state: "exited", completed: true, health: null, exit_code: 0 },
  ] }],
};

it("only submits the selected Compose file from the template", async () => {
  const save = vi.fn();
  const api = mockApi((path, opts) => {
    if (path === "/servers") return [{ id: "s", name: "目标机" }];
    if (path === "/project-templates") return [{ template_name: "web", latest_version: 1 }];
    if (path.endsWith("/versions/1")) return { entries: [{ type: "file", path: "ops/stack" }] };
    if (opts.method === "POST") { save(JSON.parse(String(opts.body))); return app; }
    return [];
  });
  render(<WorkloadsPage api={api} refresh={0} />);
  fireEvent.click(screen.getByText("新建工作负载"));
  await screen.findByText("目标机");
  const change = (label: string, value: string) => fireEvent.change(screen.getByLabelText(label), { target: { value } });
  change("工作负载类型", "docker_compose");
  change("服务器", "s"); change("实例标识", "demo"); change("显示名称", "网站"); change("项目模板", "web");
  fireEvent.click(await screen.findByRole("button", { name: "展开目录 ops" }));
  change("Compose 文件", "ops/stack");
  expect(screen.queryByLabelText("工作目录")).toBeNull();
  expect(screen.queryByLabelText("运行用户")).toBeNull();
  fireEvent.click(screen.getByText("保存草稿"));
  await waitFor(() => expect(save).toHaveBeenCalledWith(expect.objectContaining({ type: app.type, spec_json: app.spec_json })));
});

it("keeps controls project-wide, shows both replicas and resets the log filter", async () => {
  const api = mockApi(path => path.includes("/logs") ? { content: path } : app);
  render(<WorkloadsPage selectedId="stack" api={api} refresh={0} />);
  await screen.findByText("api-1");
  expect(screen.getByText("期望状态").nextElementSibling?.textContent).toBe("运行");
  for (const label of ["api-2", "未配置", "已完成", "0"]) expect(screen.getByText(label)).toBeTruthy();
  expect(screen.getAllByText("重启")).toHaveLength(1);
  fireEvent.click(screen.getByText("查看日志"));
  const select = await screen.findByLabelText("筛选服务");
  for (const value of ["api", ""]) {
    fireEvent.change(select, { target: { value } });
    await screen.findByText("/workloads/stack/logs" + (value ? "?service=api" : ""));
  }
});
