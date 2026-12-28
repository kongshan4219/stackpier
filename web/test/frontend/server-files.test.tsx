import { fireEvent, screen, waitFor } from "@testing-library/react";
import { render } from "./render-notifications";
import { expect, it } from "vitest";
import { ServersPage } from "../../src/servers";
import { mockApi } from "./component-api";
import { ApiError } from "../../src/api";

const host = {
  id: "a",
  name: "edge",
  host: "example.test",
  port: 22,
  username: "root",
  status: "online",
  capabilities: {},
  managed_root: "/custom",
};
const entry = { name: ".env", kind: "file", version: "v1", size: 10, uid: 0, gid: 0, mode: "0600", risk: "平台" };
it("resolves the instance on its server and navigates to root", async () => {
  const visited: string[] = [];
  const api = mockApi((url, opt) => {
    if (url.endsWith("resolve")) {
      expect(JSON.parse(String(opt.body))).toEqual({ workload_id: "w" });
      return { path: "/custom/workloads/web" };
    }
    if (url.endsWith("list")) {
      const { path } = JSON.parse(String(opt.body));
      visited.push(path);
      return { path, entries: [entry], total: 1 };
    }
    return url === "/servers/a" ? host : [];
  });
  const props = { api, refresh: 0, selectedId: "a", files: "w" };
  render(<ServersPage {...props} />);
  fireEvent.click(await screen.findByRole("button", { name: "根目录" }));
  await waitFor(() => expect(visited).toEqual(["/custom/workloads/web", "/"]));
  fireEvent.click(await screen.findByRole("button", { name: "隐藏点文件" }));
  expect(screen.queryByText(".env")).toBeNull();
});
it("requires confirmation and retains a conflicting draft", async () => {
  let commits = 0;
  const api = mockApi((url, opt) => {
    if (url.endsWith("list")) return { path: "/", entries: [entry], total: 1 };
    if (url.endsWith("prepare")) {
      expect(JSON.parse(String(opt.body)).version).toBe("content");
      return { path: "/.env", operation_id: "op", risk: "平台", overwrite: true };
    }
    if (url.endsWith("read")) return { text: "test", version: "content" };
    if (url.endsWith("upload")) {
      commits++;
      throw new ApiError(409, "CONFLICT", "远端已变化");
    }
    return url === "/servers/a" ? host : [];
  });
  const props = { api, refresh: 0, selectedId: "a", files: "" };
  render(<ServersPage {...props} />);
  fireEvent.click(await screen.findByText(".env"));
  fireEvent.click(await screen.findByRole("button", { name: "保存" }));
  const submit = await screen.findByRole("button", { name: "确认覆盖" });
  expect(commits).toBe(0);
  fireEvent.click(submit);
  await screen.findByText("远端已变化");
  expect(commits).toBe(1);
  expect(screen.getByRole("button", { name: "保存" })).toBeTruthy();
});

it("previews a single permission change and cancels without committing", async () => {
  const actions: string[] = [];
  const api = mockApi((url, opt) => {
    if (url.endsWith("list")) return { path: "/", entries: [entry], total: 1 };
    if (url === "/servers/a") return host;
    actions.push(url.split("/").pop()!);
    if (url.endsWith("prepare")) {
      expect(JSON.parse(String(opt.body))).toMatchObject({ action: "chmod", path: "/.env", mode: "0700" });
      return { path: "/.env", operation_id: "mode", risk: "平台", overwrite: false };
    }
    return {};
  });
  render(<ServersPage api={api} refresh={0} selectedId="a" files="" />);
  fireEvent.click(await screen.findByRole("button", { name: ".env 更多操作" }));
  fireEvent.click(screen.getByRole("button", { name: "修改权限" }));
  fireEvent.click(screen.getAllByRole("checkbox", { name: "执行" })[0]);
  fireEvent.click(screen.getByRole("button", { name: "下一步" }));
  await screen.findByText("权限变更为 0700");
  fireEvent.click(screen.getByRole("button", { name: "返回" }));
  expect(actions).toEqual(["prepare", "cancel"]);
});

it("shows outstanding staging paths until the server confirms cleanup", async () => {
  let lists = 0;
  const temporary = "/data/.stackpier-00000000-0000-4000-8000-000000000001";
  const api = mockApi((url) => {
    if (url.endsWith("list")) return {
      path: "/", entries: [entry], total: 1,
      cleanup_pending: lists++ === 0 ? [temporary] : [],
    };
    expect(url).toBe("/servers/a");
    return host;
  });
  render(<ServersPage api={api} refresh={0} selectedId="a" files="" />);
  await screen.findByText(temporary);
  fireEvent.click(screen.getByRole("button", { name: "刷新目录" }));
  await waitFor(() => expect(screen.queryByText(temporary)).toBeNull());
  expect(lists).toBe(2);
});
