import { act, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { EditorView } from "@codemirror/view";
import { afterEach, expect, it, vi } from "vitest";
import { ProjectsPage } from "../../src/projects";
import { ApiError } from "../../src/api";
import { collectDirectory, droppedFolder } from "../../src/project-directory";
import { StorageInventories } from "../../src/volumes";
import { mockApi } from "./component-api";

afterEach(() => { vi.unstubAllGlobals(); localStorage.clear(); });

function folder(name: string, children: unknown[]) {
  return { name, kind: "directory", async *values() { yield* children; } };
}

function file(name: string, value: string) {
  return { name, kind: "file", getFile: async () => new File([value], name) };
}

async function choose(entries: unknown[]) {
  const call = vi.fn((path: string, _options: RequestInit) => {
    if (path === "/project-templates") return [];
    if (path.endsWith("/upload-preview")) return { blockers: [], upload_token: "token", requires_overwrite_confirmation: true };
    if (path.endsWith("/upload")) return { template_name: "站点" };
    throw new Error(path);
  });
  vi.stubGlobal("showDirectoryPicker", async () => folder("站点", entries));
  render(<ProjectsPage api={mockApi((path, options) => call(path, options))} refresh={0} />);
  await screen.findByText("还没有项目模板");
  fireEvent.click(screen.getByRole("button", { name: "上传目录" }));
  fireEvent.click(screen.getByRole("button", { name: "选择目录" }));
  return call;
}

it("模板可单独查看有更新的目录，再清空组合筛选", async () => {
  render(<ProjectsPage api={mockApi(() => [
    { template_name: "old", has_updates: false, auto_scan: false },
    { template_name: "new", has_updates: true, auto_scan: true },
  ])} refresh={0} readOnly />);
  await screen.findByText("old");
  fireEvent.click(screen.getByRole("button", { name: "仅有更新" }));
  expect(screen.queryByText("old")).toBeNull();
  expect(screen.getByText("new")).toBeTruthy();
  fireEvent.change(screen.getByRole("searchbox"), { target: { value: "old" } });
  expect(screen.getByText("没有匹配的模板")).toBeTruthy();
  fireEvent.click(screen.getByRole("button", { name: "重置筛选" }));
  expect(screen.getByText("old")).toBeTruthy();
});

it("改名按 UUID 提交，冲突时保留输入，成功后按新名称打开", async () => {
  const template = { template_name: "原 名", template_id: "fixed", deployment_relations_verified: true };
  const attempts: RequestInit[] = [];
  render(<ProjectsPage api={mockApi((path, options) => {
    if (path === "/project-templates") return [{ ...template }];
    if (path !== "/project-templates/fixed") throw new Error(path);
    attempts.push(options);
    if (attempts.length === 1) throw new Error("名称已被占用");
    template.template_name = "新名";
    return template;
  })} refresh={0} />);
  fireEvent.click(await screen.findByRole("button", { name: "重命名模板 原 名" }));
  const input = screen.getByLabelText("新模板名称") as HTMLInputElement;
  const save = screen.getByRole("button", { name: "确认改名" });
  expect(save.hasAttribute("disabled")).toBe(true);
  fireEvent.change(input, { target: { value: "已存在" } });
  fireEvent.click(save);
  expect((await screen.findByRole("alert")).textContent).toContain("名称已被占用");
  expect(input.value).toBe("已存在");
  fireEvent.change(input, { target: { value: "新名" } });
  fireEvent.click(save);
  const link = await screen.findByRole("link", { name: "新名" });
  expect(link.getAttribute("href")).toBe("#/project-templates/fixed");
  expect(attempts[1].method).toBe("PATCH");
  expect(JSON.parse(String(attempts[1].body))).toEqual({ template_name: "新名" });
});

it("keeps history cleanup available while a template lock stops scans", async () => {
  render(<ProjectsPage api={mockApi(() => [{ template_name: "demo", locked: true, latest_version: 4,
    deployment_relations_verified: true }])} refresh={0} />);
  const cleanup = await screen.findByRole("button", { name: "清理历史版本" });
  expect(cleanup.hasAttribute("disabled")).toBe(false);
  expect(screen.getByRole("button", { name: "立即扫描" }).hasAttribute("disabled")).toBe(true);
  expect(screen.getByRole("checkbox").hasAttribute("disabled")).toBe(true);
  expect(screen.getByRole("button", { name: "重命名模板 demo" }).hasAttribute("disabled")).toBe(true);
  expect(screen.getByRole("button", { name: "编辑文件 demo" }).hasAttribute("disabled")).toBe(true);
});

function replaceCode(editor: HTMLElement, insert: string) {
  const view = EditorView.findFromDOM(editor)!;
  act(() => view.dispatch({ changes: { from: 0, to: view.state.doc.length, insert } }));
}

it("模板详情直接显示未登记的工作目录，点击文件打开编辑器并保留目录位置", async () => {
  const calls: string[] = [];
  render(<ProjectsPage selectedId="fixed" refresh={0} api={mockApi(path => {
    calls.push(path);
    if (path === "/project-templates") return [{ template_id: "fixed", template_name: "demo", auto_scan: false }];
    if (path === "/project-templates/fixed/files") return ["conf/new.conf", ".env"];
    if (path.endsWith("/file?path=conf%2Fnew.conf")) return { path: "conf/new.conf", content: "new", edit_token: "token" };
    throw new Error(path);
  })} />);
  await screen.findByRole("button", { name: ".env" });
  expect(screen.getByRole("link", { name: "版本历史" }).getAttribute("href")).toBe("#/project-templates/fixed/versions");
  for (const name of ["重命名模板 demo", "立即扫描", "删除模板 demo", "清理历史版本"]) {
    expect(screen.getByRole("button", { name })).toBeTruthy();
  }
  const click = (name: string) => fireEvent.click(screen.getByRole("button", { name }));
  click("展开目录 conf");
  for (const name of ["上传文件", "上传目录", "新建文件", "新建目录", "重命名 conf/new.conf", "删除 conf/new.conf"]) {
    expect(screen.getByRole("button", { name })).toBeTruthy();
  }
  click("新建文件");
  expect((await screen.findByRole("dialog")).textContent).toContain("conf");
  click("取消");
  click("conf/new.conf");
  await screen.findByText("UTF-8");
  click("完成");
  expect(screen.getByRole("button", { name: "conf/new.conf" })).toBeTruthy();
  expect(calls.some(path => path.includes("/versions"))).toBe(false);
});

it("版本清单按层级展示，可跳回祖先、查看空目录并在切换版本后回到根目录", async () => {
  const entries = [
    { path: "README", type: "file" },
    { path: "ops", type: "directory" }, { path: "ops/bin", type: "directory" },
    { path: "ops/bin/app", type: "file", sha256: "123456789012abcdef" },
    { path: "empty", type: "directory" },
  ];
  render(<ProjectsPage selectedId="test" versions refresh={0} api={mockApi(path => {
    if (path === "/project-templates") return [];
    if (path.endsWith("/versions")) return [2, 1].map(version => ({ version, state: "complete" }));
    return { entries: path.endsWith("/2") ? entries : [{ path: "old", type: "file" }] };
  })} />);
  await screen.findByText("README");
  expect(screen.queryByText("ops/bin/app")).toBeNull();
  const click = (name: string) => fireEvent.click(screen.getByRole("button", { name }));
  click("展开目录 ops");
  click("展开目录 ops/bin");
  expect(screen.getByText("app")).toBeTruthy();
  expect(screen.getByTitle("123456789012abcdef").textContent).toBe("123456789012");
  click("ops");
  expect(screen.queryByText("app")).toBeNull();
  click("根目录");
  click("展开目录 empty");
  expect(screen.getByText("空目录")).toBeTruthy();
  fireEvent.click(screen.getByText("1", { selector: "strong" }));
  await screen.findByText("old");
  expect(screen.queryByText("empty")).toBeNull();
});

it("万条路径仅渲染当前层的一页，切换搜索词从第一页显示，清空后回到原目录", async () => {
  const files = Array.from({ length: 10870 }, (_, i) => "sites/" + (i < 200 ? "images/" : "other/") + i + ".png");
  render(<ProjectsPage api={mockApi(path => path.endsWith("/files") ? files : [{ template_name: "test" }])} refresh={0} />);
  fireEvent.click(await screen.findByRole("button", { name: "编辑文件 test" }));
  fireEvent.click(await screen.findByRole("button", { name: "展开目录 sites" }));
  const list = () => screen.getByRole("list", { name: "当前目录" });
  expect(list().children.length).toBe(2);
  fireEvent.click(screen.getByRole("button", { name: "展开目录 sites/images" }));
  expect(list().children.length).toBe(100);
  fireEvent.click(screen.getByRole("button", { name: "下一页" }));
  expect(screen.getByText("199.png")).toBeTruthy();
  const search = screen.getByRole("searchbox", { name: "搜索文件" });
  fireEvent.change(search, { target: { value: "OTHER/" } });
  expect(screen.getByText("sites/other/200.png")).toBeTruthy();
  fireEvent.change(search, { target: { value: "" } });
  expect(screen.getByText("images", { selector: "strong" })).toBeTruthy();
  expect(list().children.length).toBe(100);
});

it("脚本高亮和行号随输入和文件切换更新，未识别的文件仍可编辑", async () => {
  const files = new Map([
    ["scripts/Deploy.SH", "if true; then\n  echo 'ok'\nfi\n"],
    ["demo.py", "def hello():\n    return 42"],
    ["start", "#!/usr/bin/env python3\nimport os"],
    ["notes.unknown", "<b>def</b>\n\nplain"],
  ]);
  render(<ProjectsPage api={mockApi(path => {
    if (path === "/project-templates") return [{ template_name: "test" }];
    if (path.endsWith("/files")) return [...files.keys()];
    const name = new URL(path, "http://localhost").searchParams.get("path")!;
    return { path: name, content: files.get(name), edit_token: "token" };
  })} refresh={0} />);
  fireEvent.click(await screen.findByRole("button", { name: "编辑文件 test" }));
  async function open(name: string) {
    fireEvent.click(await screen.findByRole("button", { name }));
    return screen.findByRole("textbox", { name: "文件内容" });
  }
  fireEvent.click(await screen.findByRole("button", { name: "展开目录 scripts" }));
  const shell = await open("scripts/Deploy.SH");
  expect(shell.querySelector(".tok-keyword")?.textContent).toBe("if");
  expect(shell.querySelector(".tok-builtin")?.textContent).toBe("echo");
  expect(shell.querySelector(".tok-string")?.textContent).toBe("'ok'");
  expect(screen.getByText("4", { selector: ".cm-lineNumbers .cm-gutterElement" })).toBeTruthy();
  fireEvent.click(screen.getByRole("button", { name: "根目录" }));
  const python = await open("demo.py");
  expect(python.querySelector(".tok-keyword")?.textContent).toBe("def");
  expect(python.querySelector(".tok-number")?.textContent).toBe("42");
  replaceCode(python, "# comment\nprint(1)\n\n\n");
  expect(python.querySelector(".tok-comment")?.textContent).toBe("# comment");
  expect(python.querySelector(".tok-builtin")?.textContent).toBe("print");
  expect(screen.getByText("5", { selector: ".cm-lineNumbers .cm-gutterElement" })).toBeTruthy();
  vi.stubGlobal("confirm", () => true);
  expect((await open("start")).querySelector(".tok-keyword")?.textContent).toBe("import");
  const plain = await open("notes.unknown");
  expect(plain.querySelector("b, .tok-keyword")).toBeNull();
  expect(plain.textContent).toContain("<b>def</b>");
  expect(screen.getByText("3", { selector: ".cm-lineNumbers .cm-gutterElement" })).toBeTruthy();
});

it("全屏中按 Ctrl+F 查找、Ctrl+H 替换，分层退出后保留草稿和撤销记录", async () => {
  const file = { path: "start.sh", content: "echo a.b\necho axb\necho a.b a.b\n", edit_token: "token" };
  const saves = vi.fn();
  render(<ProjectsPage api={mockApi((path, options) => {
    if (path === "/project-templates") return [{ template_name: "demo" }];
    if (path.endsWith("/files")) return [file.path];
    if (options.method === "PUT") saves(options.body);
    return file;
  })} refresh={0} />);
  fireEvent.click(await screen.findByRole("button", { name: "编辑文件 demo" }));
  fireEvent.click(await screen.findByRole("button", { name: file.path }));
  const editor = await screen.findByLabelText("文件内容");
  const view = EditorView.findFromDOM(editor)!;
  const click = (name: string) => fireEvent.click(screen.getByRole("button", { name }));
  click("全屏编辑");
  expect(fireEvent.keyDown(editor, { key: "f", ctrlKey: true })).toBe(false);
  const find = screen.getByLabelText("查找内容");
  expect(document.activeElement).toBe(find);
  expect(screen.queryByLabelText("替换为")).toBeNull();
  fireEvent.change(find, { target: { value: "missing" } });
  expect(screen.getByText("无匹配")).toBeTruthy();
  fireEvent.change(find, { target: { value: "a.b" } });
  expect(view.state.selection.main.from).toBe(5);
  fireEvent.keyDown(find, { key: "Enter" });
  expect(view.state.selection.main.from).toBe(23);
  fireEvent.keyDown(find, { key: "Enter", shiftKey: true });
  expect(view.state.selection.main.from).toBe(5);
  expect(fireEvent.keyDown(find, { key: "h", ctrlKey: true })).toBe(false);
  const replace = screen.getByLabelText("替换为");
  expect(document.activeElement).toBe(replace);
  fireEvent.change(replace, { target: { value: "\\n" } });
  click("替换当前");
  expect(view.state.doc.toString()).toBe("echo \\n\necho axb\necho a.b a.b\n");
  fireEvent.change(replace, { target: { value: "" } });
  click("全部替换");
  expect(view.state.doc.toString()).toBe("echo \\n\necho axb\necho  \n");
  expect(fireEvent.keyDown(replace, { key: "Escape" })).toBe(false);
  expect(screen.queryByLabelText("查找内容")).toBeNull();
  expect(screen.getByRole("button", { name: "退出全屏" })).toBeTruthy();
  expect(fireEvent.keyDown(editor, { key: "Escape" })).toBe(false);
  expect(screen.getByRole("button", { name: "全屏编辑" })).toBeTruthy();
  expect(screen.getByText("未保存")).toBeTruthy();
  fireEvent.keyDown(editor, { key: "z", ctrlKey: true });
  expect(view.state.doc.toString()).toBe("echo \\n\necho axb\necho a.b a.b\n");
  expect(saves).not.toHaveBeenCalled();
});

it("从选区查找，可忽略大小写，阻止批量插入超过文件上限的 UTF-8 内容", async () => {
  render(<ProjectsPage api={mockApi(path => {
    if (path === "/project-templates") return [{ template_name: "demo" }];
    if (path.endsWith("/files")) return ["notes.txt"];
    return { path: "notes.txt", content: "Port port PORT", edit_token: "token" };
  })} refresh={0} />);
  fireEvent.click(await screen.findByRole("button", { name: "编辑文件 demo" }));
  fireEvent.click(await screen.findByRole("button", { name: "notes.txt" }));
  const view = EditorView.findFromDOM(await screen.findByLabelText("文件内容"))!;
  act(() => view.dispatch({ selection: { anchor: 0, head: 4 } }));
  fireEvent.click(screen.getByRole("button", { name: "查找" }));
  expect(screen.getByDisplayValue("Port")).toBeTruthy();
  expect(screen.getByText("1 处")).toBeTruthy();
  fireEvent.click(screen.getByRole("button", { name: "区分大小写" }));
  expect(screen.getByText("3 处")).toBeTruthy();
  fireEvent.click(screen.getByRole("button", { name: "替换" }));
  const replace = screen.getByLabelText("替换为");
  const all = screen.getByRole("button", { name: "全部替换" });
  fireEvent.change(replace, { target: { value: "端口".repeat(15000) } });
  expect(all.hasAttribute("disabled")).toBe(true);
  expect(screen.getByRole("alert").textContent).toContain("256 KiB");
  expect(view.state.doc.toString()).toBe("Port port PORT");
  fireEvent.change(replace, { target: { value: "端口" } });
  fireEvent.click(all);
  expect(view.state.doc.toString()).toBe("端口 端口 端口");
});

it("从工作目录选择文件，保留换行、刷新保存凭据，允许清空内容", async () => {
  const file = { path: "配置/a #.env", content: "a\r\nb\r\n", edit_token: "first" };
  const saves: unknown[] = [];
  render(<ProjectsPage api={mockApi((path, options) => {
    if (path === "/project-templates") return [{ template_name: "test" }];
    if (path === "/project-templates/test/files") return ["bin", file.path];
    if (path === "/project-templates/test/file?path=" + encodeURIComponent(file.path)) return file;
    if (path === "/project-templates/test/file" && options.method === "PUT") {
      const body = JSON.parse(String(options.body));
      saves.push(body);
      return { ...body, edit_token: "next" };
    }
    throw new Error(path);
  })} refresh={0} />);
  fireEvent.click(await screen.findByRole("button", { name: "编辑文件 test" }));
  fireEvent.click(await screen.findByRole("button", { name: "展开目录 配置" }));
  fireEvent.click(await screen.findByRole("button", { name: file.path }));
  const editor = await screen.findByLabelText("文件内容");
  const save = screen.getByRole("button", { name: "保存文件" });
  expect(save.hasAttribute("disabled")).toBe(true);
  replaceCode(editor, "one\ntwo\n");
  fireEvent.click(screen.getByRole("button", { name: "根目录" }));
  expect(editor.textContent).toContain("two");
  fireEvent.keyDown(editor, { key: "s", ctrlKey: true });
  await screen.findByText(/已保存/);
  replaceCode(editor, "");
  fireEvent.click(save);
  await waitFor(() => expect(saves).toEqual([
    { ...file, content: "one\r\ntwo\r\n" }, { ...file, content: "", edit_token: "next" },
  ]));
});

it("保存冲突保留草稿，切换、关闭和重新读取前确认放弃修改", async () => {
  const confirm = vi.fn(() => false);
  vi.stubGlobal("confirm", confirm);
  let reads = 0;
  render(<ProjectsPage api={mockApi((path, options) => {
    if (path === "/project-templates") return [{ template_name: "test" }];
    if (path.endsWith("/files")) return ["a", "b"];
    if (options.method === "PUT") throw new ApiError(409, "CONFLICT", "conflict", { reason: "file_changed" });
    return { path: "a", content: ++reads === 1 ? "old" : "new", edit_token: "token" };
  })} refresh={0} />);
  fireEvent.click(await screen.findByRole("button", { name: "编辑文件 test" }));
  fireEvent.click(await screen.findByRole("button", { name: "a" }));
  const editor = await screen.findByLabelText("文件内容");
  replaceCode(editor, "draft");
  fireEvent.click(screen.getByRole("button", { name: "保存文件" }));
  expect((await screen.findByRole("alert")).textContent).toContain("重新读取");
  fireEvent.click(screen.getByRole("button", { name: "b" }));
  fireEvent.click(screen.getByRole("button", { name: "关闭" }));
  expect(editor.textContent).toBe("draft");
  expect(reads).toBe(1);
  confirm.mockReturnValue(true);
  fireEvent.click(screen.getByRole("button", { name: "重新读取" }));
  await screen.findByText("new", { selector: ".cm-line" });
  expect(confirm).toHaveBeenCalledTimes(3);
});

it("rejects platform content anywhere before sending any upload request", async () => {
  const call = await choose([file("ok", "hello"), folder("子目录", [folder(".history", [])])]);
  expect((await screen.findByRole("alert")).textContent).toContain("子目录/.history");
  expect(call.mock.calls.every(([path]) => path === "/project-templates")).toBe(true);
});

it("includes empty directories, hidden files and waits for explicit overwrite confirmation", async () => {
  const call = await choose([file(".env", ""), folder("空目录", [])]);
  await screen.findByDisplayValue("站点");
  fireEvent.click(screen.getByText("查看上传清单"));
  fireEvent.click(screen.getByRole("button", { name: "展开目录 空目录" }));
  expect(screen.getByRole("list", { name: "当前目录" }).textContent).toBe("空目录");
  fireEvent.click(screen.getByRole("button", { name: "根目录" }));
  expect(screen.getByText(".env")).toBeTruthy();
  fireEvent.click(screen.getByRole("button", { name: "检查并上传" }));
  const confirm = await screen.findByRole("button", { name: "确认覆盖" });
  expect(call.mock.calls.some(([path]) => path.endsWith("/upload"))).toBe(false);
  fireEvent.click(confirm);
  await waitFor(() => expect(call.mock.calls.some(([path]) => path.endsWith("/upload"))).toBe(true));
  const data = call.mock.calls.find(([path]) => path.endsWith("/upload"))![1].body as FormData;
  expect([...data.keys()]).toEqual(["manifest", "file_0"]);
  expect(JSON.parse(String(data.get("manifest")))).toMatchObject({
    template_name: "站点", upload_token: "token", confirm_overwrite: true,
    entries: [{ path: ".env", type: "file", file_index: 0 }, { path: "空目录", type: "directory" }],
  });
});

it("reads every drag-and-drop batch and rejects reserved entries even in the last batch", async () => {
  const batches = [
    [{ name: "app", isFile: true, file: (ok: (f: File) => void) => ok(new File(["ok"], "app")) }],
    [{ name: ".history", isDirectory: true }],
    [],
  ];
  const directory = droppedFolder({
    name: "demo", createReader: () => ({ readEntries: (next: (entries: unknown) => void) => next(batches.shift()) }),
  } as unknown as FileSystemDirectoryEntry);
  await expect(collectDirectory(directory, 1024)).rejects.toThrow(".history");
});

it("does not offer upload if the browser cannot enumerate the full directory", async () => {
  vi.stubGlobal("showDirectoryPicker", undefined);
  render(<ProjectsPage api={mockApi(() => [])} refresh={0} />);
  await screen.findByText("还没有项目模板");
  fireEvent.click(screen.getByRole("button", { name: "上传目录" }));
  fireEvent.click(screen.getByRole("button", { name: "选择目录" }));
  expect((await screen.findByRole("alert")).textContent).toContain("无法完整枚举目录");
  expect(screen.getByRole("button", { name: "检查并上传" }).hasAttribute("disabled")).toBe(true);
});

it("only queries Docker volumes from server storage", async () => {
  const paths: string[] = [];
  render(<StorageInventories api={mockApi((path) => { paths.push(path); return []; })}
    server={{ id: "edge", name: "edge", host: "edge.test" }} readOnly={false} refresh={0} />);
  await waitFor(() => expect(paths).toContain("/servers/edge/docker-volumes"));
  expect(paths).toEqual(["/servers/edge/docker-volumes"]);
});
