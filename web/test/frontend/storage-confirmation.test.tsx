import { act, fireEvent, render, screen, within } from "@testing-library/react";
import { expect, it, vi } from "vitest";
import type { MappingTarget, Volume } from "../../src/types";
import { MappingTargetInventory } from "../../src/mapping-targets";
import { StorageInventories } from "../../src/volumes";
import { deferred, mockApi } from "./component-api";

const server = { id: "edge", name: "边缘节点", host: "edge.test" };
const mappingsPath = "/servers/edge/mapping-targets";
const volumesPath = "/servers/edge/docker-volumes";
const timestamp = "2026-01-12T10:00:00Z";
const target: MappingTarget = {
  id: "old-assets", server_id: server.id, target_path: "/srv/reports/assets", kind: "directory",
  reference_state: "detached", sync_state: "synced", first_seen_at: timestamp, references: [],
};
const volume: Volume = {
  id: "cache", server_id: server.id, name: "report_cache", endpoint: "unix:///var/run/docker.sock",
  engine_id: "engine-1", state: "unused", state_at: timestamp, managed: true, external: false, mounts: [],
};
const deletedVolume: Volume = { ...volume, state: "absent", last_delete_result: "deleted", last_delete_at: timestamp };

type InventoryResponses = {
  targets?: () => MappingTarget[];
  volumes?: () => Volume[];
  remove?: (path: string, options: RequestInit) => unknown;
};

function renderInventory({ targets = () => [], volumes = () => [], remove = vi.fn() }: InventoryResponses) {
  const api = mockApi((path, options) => {
    if (options.method === "DELETE") return remove(path, options);
    if ((options.method ?? "GET") === "GET") {
      if (path === mappingsPath) return targets();
      if (path === volumesPath) return volumes();
    }
    throw new Error(`Unexpected request ${options.method} ${path}`);
  });
  const inventory = (refresh: number) => <><MappingTargetInventory api={api} server={server} refresh={refresh} readOnly={false} /><StorageInventories api={api} server={server} refresh={refresh} readOnly={false} /></>;
  const view = render(inventory(0));
  return { refresh: () => view.rerender(inventory(1)) };
}

it("按卷名筛选本地清单并重置，保留每条记录对应的删除权限", async () => {
  renderInventory({ volumes: () => [volume, { ...volume, id: "log", state: "in_use", name: "gateway_log" }] });
  const search = await screen.findByRole("searchbox", { name: "搜索 Docker 卷" });
  fireEvent.change(search, { target: { value: " LOG " } });
  expect(screen.getByText("gateway_log")).toBeTruthy();
  expect(screen.queryByText(volume.name)).toBeNull();
  expect(screen.queryByRole("button", { name: /^删除卷 / })).toBeNull();
  fireEvent.change(search, { target: { value: "db" } });
  expect(screen.getByText("没有匹配的卷")).toBeTruthy();
  fireEvent.click(screen.getByRole("button", { name: "重置筛选" }));
  expect(screen.getByText(volume.name)).toBeTruthy();
  expect(screen.getByRole("button", { name: "删除卷 " + volume.name })).toBeTruthy();
});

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

it("shows the volume and engine to confirm, then updates the row after the deletion receipt", async () => {
  const receipt = deferred<Volume>();
  const remove = vi.fn(() => receipt.promise);
  renderInventory({ volumes: vi.fn().mockReturnValueOnce([volume]).mockReturnValue([deletedVolume]), remove });
  const open = await screen.findByRole("button", { name: "删除卷 report_cache" });
  fireEvent.click(open);
  const dialog = within(screen.getByRole("dialog", { name: "删除 Docker 卷" }));
  expect(dialog.getByText(`${server.name} · ${server.host}`)).toBeTruthy();
  expect(dialog.getByText(volume.name)).toBeTruthy();
  expect(dialog.getByText(`${volume.engine_id} · ${volume.endpoint}`)).toBeTruthy();
  expect(remove).not.toHaveBeenCalled();
  fireEvent.click(dialog.getByRole("button", { name: "确认删除" }));
  expect(remove).toHaveBeenCalledTimes(1);
  expect(remove).toHaveBeenCalledWith(`${volumesPath}/${volume.id}`, expect.objectContaining({ method: "DELETE" }));
  expect(screen.getByRole("status").textContent).toContain("正在核实占用并删除卷");
  await act(async () => receipt.resolve(deletedVolume));
  expect(screen.getByRole("status").textContent).toBe(`${volume.name} · 已删除`);
  expect(screen.getByRole("cell", { name: "已不存在" })).toBeTruthy();
  expect(screen.queryByRole("button", { name: "删除卷 report_cache" })).toBeNull();
});

it("reports an unconfirmed volume deletion if a successful response names a different volume", async () => {
  const volumes = vi.fn(() => [volume]);
  renderInventory({ volumes, remove: () => ({ ...deletedVolume, id: "other" }) });
  fireEvent.click(await screen.findByRole("button", { name: "删除卷 report_cache" }));
  const dialog = within(screen.getByRole("dialog", { name: "删除 Docker 卷" }));
  fireEvent.click(dialog.getByRole("button", { name: "确认删除" }));
  expect((await screen.findByRole("alert")).textContent).toContain("后端未返回明确的删除回执");
  expect(screen.getByRole("status").textContent).toContain("删除未获确认");
  expect(volumes).toHaveBeenCalledTimes(2);
  expect(screen.getByRole("cell", { name: "未使用" })).toBeTruthy();
});

it("dismisses a stale confirmation without deleting when the volume moves to another engine", async () => {
  const remove = vi.fn();
  const view = renderInventory({ volumes: vi.fn().mockReturnValueOnce([volume]).mockReturnValue([{ ...volume, engine_id: "engine-2" }]), remove });
  fireEvent.click(await screen.findByRole("button", { name: "删除卷 report_cache" }));
  const dialog = within(screen.getByRole("dialog", { name: "删除 Docker 卷" }));
  expect(dialog.getByText(`${volume.engine_id} · ${volume.endpoint}`)).toBeTruthy();
  await act(async () => view.refresh());
  const confirm = dialog.getByRole<HTMLButtonElement>("button", { name: "确认删除" });
  expect(confirm.disabled).toBe(false);
  fireEvent.click(confirm);
  expect(screen.queryByRole("dialog")).toBeNull();
  expect(remove).not.toHaveBeenCalled();
});
