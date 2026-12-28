import { act, fireEvent, render, screen, within } from "@testing-library/react";
import { expect, it, vi } from "vitest";
import type { MappingTarget } from "../../src/types";
import { MappingTargetInventory } from "../../src/mapping-targets";
import { deferred, mockApi } from "./component-api";

const server = { id: "edge", name: "边缘节点", host: "edge.test" };
const mappingsPath = "/servers/edge/mapping-targets";
const timestamp = "2026-01-12T10:00:00Z";
const target: MappingTarget = {
  id: "old-assets", server_id: server.id, target_path: "/srv/reports/assets", kind: "directory",
  reference_state: "detached", sync_state: "synced", first_seen_at: timestamp, references: [],
};
type InventoryResponses = {
  targets?: () => MappingTarget[];
  remove?: (path: string, options: RequestInit) => unknown;
};

function renderInventory({ targets = () => [], remove = vi.fn() }: InventoryResponses) {
  const api = mockApi((path, options) => {
    if (options.method === "DELETE") return remove(path, options);
    if ((options.method ?? "GET") === "GET") {
      if (path === mappingsPath) return targets();
    }
    throw new Error(`Unexpected request ${options.method} ${path}`);
  });
  const inventory = (refresh: number) => <MappingTargetInventory api={api} server={server} refresh={refresh} readOnly={false} />;
  const view = render(inventory(0));
  return { refresh: () => view.rerender(inventory(1)) };
}

it("requires the exact remote path, allows cancellation, and reloads the inventory after a matching receipt", async () => {
  const receipt = deferred<MappingTarget>();
  const remove = vi.fn((_path: string, _options: RequestInit) => receipt.promise);
  const deleted = { ...target, last_delete_result: "deleted", last_delete_at: timestamp };
  renderInventory({ targets: vi.fn().mockReturnValueOnce([target]).mockReturnValue([deleted]), remove });
  const open = await screen.findByRole("button", { name: "删除远端内容" });
  fireEvent.click(open);
  let dialog = within(screen.getByRole("dialog", { name: "删除远端内容" }));
  expect(dialog.getByText(target.target_path)).toBeTruthy();
  expect(dialog.getByText(/将递归删除该目录/)).toBeTruthy();
  fireEvent.click(dialog.getByRole("button", { name: "取消" }));
  expect(screen.queryByRole("dialog")).toBeNull();
  expect(remove).not.toHaveBeenCalled();

  fireEvent.click(open);
  dialog = within(screen.getByRole("dialog", { name: "删除远端内容" }));
  const input = dialog.getByRole("textbox", { name: "输入完整目标路径以确认" });
  const confirm = dialog.getByRole<HTMLButtonElement>("button", { name: "确认删除远端内容" });
  expect(confirm.disabled).toBe(true);
  fireEvent.change(input, { target: { value: target.target_path + "/" } });
  expect(confirm.disabled).toBe(true);
  fireEvent.click(confirm);
  expect(remove).not.toHaveBeenCalled();
  fireEvent.change(input, { target: { value: target.target_path } });
  expect(confirm.disabled).toBe(false);
  fireEvent.click(confirm);

  expect(remove).toHaveBeenCalledTimes(1);
  const [path, options] = remove.mock.calls[0];
  expect(path).toBe(`${mappingsPath}/${target.id}`);
  expect(JSON.parse(String(options.body))).toEqual({ confirm_target_path: target.target_path });
  expect(screen.getByRole("status").textContent).toContain("正在核实并删除远端内容");
  await act(async () => receipt.resolve(deleted));
  expect(screen.getByRole("status").textContent).toBe(`${target.target_path} · 已删除`);
  const row = within(screen.getByRole("row", { name: /\/srv\/reports\/assets/ }));
  expect(row.queryByRole("button", { name: "删除远端内容" })).toBeNull();
  expect(row.getByRole("button", { name: "删除历史记录" })).toBeTruthy();
});

it("confirms local history removal and sends a bodyless DELETE to the record endpoint", async () => {
  const remove = vi.fn((_path: string, _options: RequestInit) => ({ deleted: true }));
  renderInventory({ targets: vi.fn().mockReturnValueOnce([target]).mockReturnValue([]), remove });
  fireEvent.click(await screen.findByRole("button", { name: "删除历史记录" }));
  const dialog = within(screen.getByRole("dialog", { name: "删除本地历史记录" }));
  expect(dialog.getByText(/远端内容保留/)).toBeTruthy();
  expect(dialog.queryByRole("textbox")).toBeNull();
  expect(remove).not.toHaveBeenCalled();
  fireEvent.click(dialog.getByRole("button", { name: "确认删除历史记录" }));
  expect(await screen.findByText("暂无映射目标")).toBeTruthy();
  expect(remove).toHaveBeenCalledTimes(1);
  const [path, options] = remove.mock.calls[0];
  expect(path).toBe(`${mappingsPath}/${target.id}/record`);
  expect(options.body).toBeUndefined();
  expect(screen.getByRole("status").textContent).toBe(`${target.target_path} · 本地历史记录已删除`);
});
