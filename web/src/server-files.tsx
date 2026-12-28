import { useNotify } from "./notifications";
import { lazy, Suspense, useCallback, useEffect, useMemo, useRef, useState } from "react";
import { File, Folder, Link2 } from "lucide-react";
import { ApiError, jsonBody, type Api } from "./api";
import { useQuery } from "./query";
import { Badge, ErrorNotice, formatDate, formatSize, hostAddress, Icon, useModal } from "./ui";
import { fileLanguage, normalizeNewlines } from "./editor-file";
import type { Server } from "./types";
import "./server-files.css";

const Editor = lazy(() => import("./code-editor"));
type Entry = {
  name: string;
  kind: "file" | "directory" | "link" | "special";
  mode: string;
  size: number;
  uid: number;
  gid: number;
  mtime: string;
  target?: string;
  version: string;
  risk: string;
};
type Listing = { path: string; entries: Entry[]; total: number; cleanup_pending?: string[] };
type Props = { api: Api; id: string; workload: string; refresh: number };
type Action =
  | "menu"
  | "new"
  | "path"
  | "create"
  | "mkdir"
  | "save"
  | "upload"
  | "move"
  | "rename"
  | "copy"
  | "delete"
  | "chmod"
  | "chown";
const labels = {
  menu: "文件操作",
  new: "新建",
  path: "输入路径",
  create: "新建文件",
  mkdir: "新建目录",
  save: "编辑文件",
  upload: "上传文件",
  move: "移动",
  rename: "重命名",
  copy: "复制",
  delete: "删除",
  chmod: "修改权限",
  chown: "修改属主",
};
type Selection = { action: Action; entry?: Entry; uploads?: File[] };
type Plan = { operation_id: string; path: string; destination?: string; risk: string; overwrite: boolean };
type Content = { text: string; version: string };
const join = (dir: string, name: string) => (dir === "/" ? "" : dir) + "/" + name;
const parent = (p: string) => p.slice(0, p.lastIndexOf("/")) || "/";
const showPath = (p: string) => JSON.stringify(p).slice(1, -1);
const post = async <T,>(api: Api, url: string, body: object, signal?: AbortSignal) =>
  (await api<T>(url, { method: "POST", ...jsonBody(body), signal })).data;

export function ServerFiles({ api, id, workload, refresh }: Props) {
  const url = "/servers/" + encodeURIComponent(id),
    base = url + "/files/";
  const server = useQuery(
    useCallback(async (signal: AbortSignal) => (await api<Server>(url, { signal })).data, [api, url]),
    refresh,
  );
  const [dir, setDir] = useState(workload ? "" : "/");
  const [listing, setListing] = useState<Listing>();
  const [error, setError] = useState<unknown>();
  const notify = useNotify();
  const [loading, setLoading] = useState(false);
  const [filter, setFilter] = useState("");
  const [hide, setHide] = useState(false);
  const [selection, setSelection] = useState<Selection>();
  const visits = useRef<string[]>([]);
  const active = useRef<AbortController | null>(null);
  const picker = useRef<HTMLInputElement>(null);
  const load = useCallback(
    async (path: string, old?: Listing) => {
      active.current?.abort();
      const controller = new AbortController();
      active.current = controller;
      const signal = controller.signal;
      setError(undefined);
      setLoading(true);
      if (!old) {
        setListing(undefined);
        setDir(path);
        setFilter("");
      }
      try {
        if (!path) {
          path = (await post<{ path: string }>(api, base + "resolve", { workload_id: workload }, signal)).path;
          if (signal.aborted) return;
          setDir(path);
        }
        const data = await post<Listing>(api, base + "list", { path, offset: old?.entries.length ?? 0 }, signal);
        if (signal.aborted) return;
        setDir(data.path);
        setListing(old ? { ...data, entries: old.entries.concat(data.entries) } : data);
        return true;
      } catch (e) {
        if (!signal.aborted) setError(e);
      } finally {
        if (!signal.aborted) setLoading(false);
      }
    },
    [api, base, workload],
  );
  const initial = workload ? "" : "/";
  const lastDir = useRef(initial);
  useEffect(() => {
    void load(lastDir.current);
    return () => active.current?.abort();
  }, [load, refresh]);
  useEffect(() => {
    lastDir.current = dir;
  }, [dir]);
  const back = workload ? "#/workloads/" + encodeURIComponent(workload) : "#" + url;
  // Keep remote paths out of URLs and browser history state.
  useEffect(() => {
    const hash = location.hash;
    function restore(e: PopStateEvent) {
      if (location.hash !== hash) return;
      const p = visits.current[e.state?.filesIndex];
      if (p === undefined) return;
      if (!window.dispatchEvent(new Event("stackpier:before-navigate", { cancelable: true }))) {
        history.pushState({ filesIndex: visits.current.push(lastDir.current) - 1 }, "");
        return;
      }
      setSelection(undefined);
      void load(p);
    }
    window.addEventListener("popstate", restore);
    return () => window.removeEventListener("popstate", restore);
  }, [load]);
  function navigate(p: string) {
    if (p !== dir) {
      if (!visits.current.length) history.replaceState({ filesIndex: visits.current.push(dir) - 1 }, "");
      history.pushState({ filesIndex: visits.current.push(p) - 1 }, "");
    }
    void load(p);
  }
  const parts = dir.split("/").filter(Boolean);
  const crumbs = ["根目录", ...parts];
  const entries =
    listing?.entries.filter(
      (e) => (!hide || !e.name.startsWith(".")) && e.name.toLowerCase().includes(filter.toLowerCase()),
    ) ?? [];
  function open(e: Entry) {
    if (e.kind === "directory") navigate(join(dir, e.name));
    else setSelection({ entry: e, action: e.kind === "file" ? "save" : "menu" });
  }
  const host = server.data;
  return (
    <div className="fm">
      <a className="servers-back servers-link" href={back}>
        <Icon name="arrow-left" size={16} />
        返回{workload ? "工作负载" : "服务器"}详情
      </a>
      <ErrorNotice error={server.error} />
      {host && (
        <section className="panel">
          <header className="panel-header fmbar">
            <div>
              <div className="servers-heading">
                <h2>{host.name}</h2>
                <Badge value={host.status} />
              </div>
              <div className="muted mono">
                {host.username}@{hostAddress(host)}
              </div>
            </div>
            <div className="fmgroup">
              <button className="button" disabled={!listing} onClick={() => setSelection({ action: "new" })}>
                <Icon name="plus" size={15} />
                新建
              </button>
              <button className="button primary" disabled={!listing} onClick={() => picker.current?.click()}>
                <Icon name="upload" size={15} />
                上传文件
              </button>
              <input
                hidden
                multiple
                ref={picker}
                type="file"
                onChange={(e) => {
                  const uploads = Array.from(e.target.files ?? []);
                  e.target.value = "";
                  if (uploads.length) setSelection({ action: "upload", uploads });
                }}
              />
            </div>
          </header>
          <div className="fmpath">
            <button
              className="button"
              aria-label="上一级"
              disabled={!dir || dir === "/"}
              onClick={() => navigate(parent(dir))}
            >
              <Icon name="arrow-up" size={16} />
            </button>
            <nav className="fmtrail" aria-label="目录路径">
              {crumbs.map((label, i) => (
                <button
                  key={i}
                  aria-label={showPath(label)}
                  onClick={() => navigate("/" + parts.slice(0, i).join("/"))}
                >
                  {showPath(label)}
                </button>
              ))}
            </nav>
            <button className="button" onClick={() => setSelection({ action: "path" })}>
              输入路径
            </button>
            <button className="button" aria-label="刷新目录" disabled={loading} onClick={() => void load(dir).then(ok => { if (ok) notify({ title: "目录已刷新", tone: "green" }); })}>
              <Icon name="refresh" size={16} />
            </button>
          </div>
          <div className="fmbar fmtools">
            <input
              aria-label="按名称筛选"
              placeholder="筛选已加载项"
              value={filter}
              onChange={(e) => setFilter(e.target.value)}
            />
            <button onClick={() => setHide(!hide)}>{hide ? "显示点文件" : "隐藏点文件"}</button>
          </div>
          <ErrorNotice error={error} />
          {loading && (
            <p className="fmnote" role="status">
              正在读取目录…
            </p>
          )}
          {listing && (
            <>
              {!!listing.cleanup_pending?.length && (
                <div className="fmwarn" role="status">
                  存在未确认清理的文件暂存目录。请核对现场，不要重复原操作；无法自动清理的目录需管理员确认后单独删除。
                  {listing.cleanup_pending.map((p) => <div className="mono fmfull" key={p}>{showPath(p)}</div>)}
                </div>
              )}
              <table>
                <thead>
                  <tr>
                    <th>名称</th>
                    <th>大小</th>
                    <th>修改时间</th>
                    <th>权限</th>
                    <th>UID : GID</th>
                    <th>操作</th>
                  </tr>
                </thead>
                <tbody>
                  {entries.map((e) => {
                    const Glyph = e.kind === "directory" ? Folder : e.kind === "link" ? Link2 : File;
                    return (
                      <tr key={e.name}>
                        <td>
                          <button className="fmname" title={showPath(e.name)} onClick={() => open(e)}>
                            <Glyph size={18} color={e.kind === "directory" ? "var(--accent)" : "var(--muted)"} />
                            <span>{showPath(e.name)}</span>
                          </button>
                          {e.risk && <small>{e.risk}</small>}
                        </td>
                        <td>{e.kind === "file" ? formatSize(e.size) : "—"}</td>
                        <td>{formatDate(e.mtime)}</td>
                        <td className="mono">{e.mode}</td>
                        <td className="mono">
                          {e.uid}:{e.gid}
                        </td>
                        <td>
                          {e.kind !== "special" && (
                            <button className="fmopen" onClick={() => open(e)}>
                              {e.kind === "file" ? "编辑" : "打开"}
                            </button>
                          )}
                          <button
                            aria-label={e.name + " 更多操作"}
                            onClick={() => setSelection({ entry: e, action: "menu" })}
                          >
                            <Icon name="ellipsis" />
                          </button>
                        </td>
                      </tr>
                    );
                  })}
                </tbody>
              </table>
              {!entries.length && (
                <div className="fmnote">
                  {listing.total ? "没有匹配项，请调整筛选条件。" : "目录为空，可新建或上传文件。"}
                </div>
              )}
              <footer>
                已加载 {listing.entries.length} / {listing.total} 项　
                {listing.entries.length < listing.total && (
                  <button className="button" disabled={loading} onClick={() => void load(dir, listing)}>
                    加载更多
                  </button>
                )}
              </footer>
            </>
          )}
        </section>
      )}
      {selection && host && (
        <FileDialog
          api={api}
          base={base}
          host={host}
          dir={dir}
          selection={selection}
          close={() => setSelection(undefined)}
          navigate={navigate}
          done={(msg) => {
            notify({ title: "操作完成", detail: msg, tone: "green" });
            setSelection(undefined);
            void load(dir);
          }}
        />
      )}
    </div>
  );
}

type DialogProps = {
  api: Api;
  base: string;
  host: Server;
  dir: string;
  selection: Selection;
  close: () => void;
  navigate: (path: string) => void;
  done: (msg: string) => void;
};
function FileDialog({ api, base, host, dir, selection, close, navigate, done }: DialogProps) {
  const ref = useModal();
  const { entry, uploads } = selection;
  const [index, setIndex] = useState(0);
  const upload = uploads?.[index];
  const [action, setAction] = useState(selection.action);
  const [input, setInput] = useState(action === "path" ? dir : (upload?.name ?? ""));
  const [uid, setUid] = useState(String(entry?.uid ?? 0)),
    [gid, setGid] = useState(String(entry?.gid ?? 0));
  const [error, setError] = useState<unknown>();
  const [plan, setPlan] = useState<Plan>();
  const [busy, setBusy] = useState(false);
  const [progress, setProgress] = useState<number>();
  const [content, setContent] = useState<Content>();
  const [draft, setDraft] = useState("");
  const controller = useRef<AbortController | null>(null);
  const path = entry ? join(dir, entry.name) : dir;
  const editing = action === "save";
  const source = useMemo(
    () =>
      content &&
      ({ initialValue: normalizeNewlines(content.text), language: fileLanguage(path, content.text) } as const),
    [content, path],
  );
  const dirty = editing && source && source.initialValue !== draft;
  const data = useMemo(() => {
    if (!editing) return upload;
    const original = content?.text ?? "";
    const newline = original.match(/\r\n?|\n/)?.[0] ?? "\n";
    return new Blob([draft === normalizeNewlines(original) ? original : draft.replaceAll("\n", newline)]);
  }, [editing, content, draft, upload]);
  const read = useCallback(
    async (signal: AbortSignal) => {
      const value = await post<Content>(api, base + "read", { path }, signal);
      if (!signal.aborted) {
        setContent(value);
        setDraft(normalizeNewlines(value.text));
      }
    },
    [api, base, path],
  );
  useEffect(() => {
    const c = new AbortController();
    if (selection.action === "save")
      void read(c.signal).catch((e) => {
        if (!c.signal.aborted) setError(e);
      });
    return () => {
      c.abort();
      controller.current?.abort();
    };
  }, [read, selection.action]);
  useEffect(() => {
    if (!dirty && !busy) return;
    function leave(e: Event) {
      if (e.type === "beforeunload" || !window.confirm("离开将放弃草稿或中止传输，确定离开？")) e.preventDefault();
    }
    window.addEventListener("beforeunload", leave);
    window.addEventListener("stackpier:before-navigate", leave);
    return () => {
      window.removeEventListener("beforeunload", leave);
      window.removeEventListener("stackpier:before-navigate", leave);
    };
  }, [dirty, busy]);
  function cancel() {
    if (busy) {
      controller.current?.abort();
      return;
    }
    if (plan) {
      void post(api, base + "cancel", { operation_id: plan.operation_id }).catch(() => {});
      setPlan(undefined);
      return;
    }
    if (!dirty || window.confirm("放弃未保存的内容？")) close();
  }
  function choose(next: Action) {
    setError(undefined);
    setAction(next);
    setInput(
      next === "chmod" ? entry!.mode : next === "rename" ? entry!.name : next === "move" || next === "copy" ? path : "",
    );
  }
  function nextFile(message: string) {
    if (uploads && index + 1 < uploads.length) {
      setIndex(index + 1);
      setInput(uploads[index + 1].name);
      setPlan(undefined);
      setError(undefined);
    } else done(message);
  }
  async function perform(fn: (signal: AbortSignal) => Promise<void>) {
    if (busy) return;
    const c = new AbortController();
    controller.current = c;
    setBusy(true);
    setError(undefined);
    try {
      await fn(c.signal);
    } catch (e) {
      setPlan(undefined);
      setError(c.signal.aborted ? new Error("操作中止，请核对远端结果后再重试。") : e);
    } finally {
      setBusy(false);
      setProgress(undefined);
    }
  }
  async function submit(signal: AbortSignal) {
    if (action === "path") {
      close();
      navigate(input);
      return;
    }
    if (!plan) {
      if (
        ["create", "mkdir", "rename", "upload"].includes(action) &&
        (!input || input.includes("/") || input === "." || input === "..")
      )
        throw new Error("请输入单个有效名称");
      const request = {
        action: action === "rename" ? "move" : action,
        path: entry ? path : join(dir, input),
        destination:
          action === "rename" ? join(dir, input) : action === "copy" || action === "move" ? input : undefined,
        version: editing ? content?.version : entry?.version,
        size: data?.size,
        mode: action === "chmod" ? input : undefined,
        uid: action === "chown" ? Number(uid) : undefined,
        gid: action === "chown" ? Number(gid) : undefined,
      };
      setPlan(await post<Plan>(api, base + "prepare", request, signal));
      return;
    }
    const operation_id = plan.operation_id;
    const poll = new AbortController();
    let reading = false;
    const timer =
      data &&
      setInterval(async () => {
        if (reading) return;
        reading = true;
        try {
          const result = await post<{ transferred: number }>(api, base + "result", { operation_id }, poll.signal);
          if (!poll.signal.aborted) setProgress(result.transferred);
        } catch {
          /* The commit response determines the outcome. */
        } finally {
          reading = false;
        }
      }, 700);
    try {
      if (data)
        await api(base + "upload", {
          method: "POST",
          headers: { "X-Operation-ID": operation_id, "Content-Type": "application/octet-stream" },
          body: data,
          signal,
        });
      else await post(api, base + "commit", { operation_id }, signal);
    } catch (e) {
      if (signal.aborted || !(e instanceof ApiError) || (e.status > 0 && e.status < 500)) throw e;
      // A lost reply does not mean that the remote write failed. Never replay it.
      const result = await post<{ status: string }>(api, base + "result", { operation_id }, signal).catch(
        () => undefined,
      );
      if (result?.status !== "completed") throw new Error("操作结果待核实，请刷新目录并检查目标内容，避免重复操作。");
    } finally {
      clearInterval(timer);
      poll.abort();
    }
    nextFile(editing ? "已保存，未触发重启或重新部署。" : labels[action] + "成功");
  }
  const menu = action === "menu" || action === "new";
  const choices: Action[] = entry
    ? ["rename", "move", "copy", ...(entry.kind === "link" ? [] : ["chmod" as const]), "chown", "delete"]
    : ["create", "mkdir"];
  const risk = plan?.risk ?? entry?.risk;
  const submitLabel = plan
    ? action === "delete"
      ? "永久删除"
      : plan.overwrite
        ? "确认覆盖"
        : "确认" + labels[action]
    : editing
      ? "保存"
      : action === "path"
        ? "前往"
        : "下一步";
  function download() {
    void perform(async (signal) => {
      await saveFile(api, base, path, entry!, signal, setProgress);
      if (!dirty) close();
    });
  }
  return (
    <dialog
      className="fmdialog panel"
      ref={ref}
      aria-label={labels[action]}
      onCancel={(e) => {
        e.preventDefault();
        cancel();
      }}
      onKeyDown={(e) => {
        if (editing && (e.ctrlKey || e.metaKey) && e.key === "s") {
          e.preventDefault();
          if (!plan && content && !busy) void perform(submit);
        }
      }}
    >
      <form
        onSubmit={(e) => {
          e.preventDefault();
          if (!menu) void perform(submit);
        }}
      >
        <header className="panel-header">
          <h2>{plan ? "确认操作" : labels[action]}</h2>
          <button type="button" aria-label="关闭" onClick={cancel}>
            <Icon name="x" />
          </button>
        </header>
        <div className="fminner">
          <b>
            {host.name} · {host.username}@{hostAddress(host)}
          </b>
          <div className="mono fmfull">
            {showPath(plan?.path ?? path)}
            {plan?.destination && <> → {showPath(plan.destination)}</>}
          </div>
          {risk && (
            <p className="fmwarn">
              {risk} ·{" "}
              {risk.includes("模板")
                ? "部署可能覆盖手工修改，长期变更请登记模板新版。"
                : risk.includes("平台")
                  ? "更改可能影响平台管理或恢复。"
                  : "请核对对系统和服务的影响。"}
            </p>
          )}
          {action === "delete" && (
            <p className="fmwarn">永久删除{entry?.kind === "directory" ? "目录及全部子项" : "该对象"}，无法撤销。</p>
          )}
          {entry && (
            <p className="muted">
              权限 {entry.mode} · UID:GID {entry.uid}:{entry.gid} · {formatDate(entry.mtime)}
              {entry.kind === "file" && " · " + formatSize(entry.size)}
              {entry.target && " → " + showPath(entry.target)}
            </p>
          )}
          {plan?.overwrite && <p className="fmwarn">将替换现有文件内容。硬链接和已挂载的单个文件可能仍指向旧内容。</p>}
          {plan && action === "chmod" && <p>权限变更为 {input}</p>}
          {plan && action === "chown" && (
            <p>
              UID : GID 变更为 {uid} : {gid}
            </p>
          )}
          {uploads && upload && (
            <p>
              {index + 1} / {uploads.length}　{upload.name} · {formatSize(upload.size)}
            </p>
          )}
          {menu && (
            <div className="fmgrid">
              {choices.map((a) => (
                <button type="button" key={a} className="button" onClick={() => choose(a)}>
                  {labels[a]}
                </button>
              ))}
              {entry?.kind === "link" && (
                <button
                  type="button"
                  className="button"
                  onClick={() =>
                    void perform(async (signal) => {
                      const result = await post<{ path: string; entry: Entry }>(api, base + "follow", { path }, signal);
                      close();
                      navigate(result.entry.kind === "directory" ? result.path : parent(result.path));
                    })
                  }
                >
                  打开链接目标
                </button>
              )}
            </div>
          )}
          {editing && source && (
            <>
              <Suspense fallback="正在加载编辑器…">
                <Editor ref={null} source={source} readOnly={busy || !!plan} onChange={setDraft} />
              </Suspense>
              <p>UTF-8 · {content?.text.includes("\r\n") ? "CRLF" : "LF"} · 保存不会自动重启或重新部署</p>
            </>
          )}
          {!plan &&
            !menu &&
            !editing &&
            (action === "chown" ? (
              <div className="fmgrid">
                <label>
                  UID
                  <input required type="number" min="0" value={uid} onChange={(e) => setUid(e.target.value)} />
                </label>
                <label>
                  GID
                  <input required type="number" min="0" value={gid} onChange={(e) => setGid(e.target.value)} />
                </label>
              </div>
            ) : (
              action !== "delete" && (
                <label>
                  {action === "chmod"
                    ? "八进制权限"
                    : action === "copy" || action === "move" || action === "path"
                      ? "绝对路径"
                      : "名称"}
                  <input required value={input} onChange={(e) => setInput(e.target.value)} />
                </label>
              )
            ))}
          {action === "chmod" && !plan && (
            <fieldset className="fmflags">
              <legend>权限位</legend>
              {["属主", "属组", "其他", "特殊位"].map((group, row) => (
                <div key={group}>
                  <span>{group}</span>
                  {(row === 3 ? ["Set UID", "Set GID", "Sticky"] : ["读", "写", "执行"]).map((label, col) => {
                    const mask = 1 << ((row === 3 ? 3 : 2 - row) * 3 + 2 - col);
                    const mode = /^[0-7]{1,4}$/.test(input) ? parseInt(input, 8) : 0;
                    return (
                      <label key={label}>
                        <input
                          type="checkbox"
                          checked={!!(mode & mask)}
                          onChange={() => setInput((mode ^ mask).toString(8).padStart(4, "0"))}
                        />
                        {label}
                      </label>
                    );
                  })}
                </div>
              ))}
            </fieldset>
          )}
          <ErrorNotice error={error} />
          {busy && (
            <p role="status">
              {progress === undefined ? "处理中…" : plan && progress === data?.size ? "校验中…" : formatSize(progress)}{" "}
              <progress value={progress} max={(plan ? data?.size : entry?.size) || 1} />
            </p>
          )}
        </div>
        <footer className="fmgroup">
          {entry?.kind === "file" && !plan && (menu || editing) && (
            <button type="button" className="button" disabled={busy} onClick={download}>
              下载
            </button>
          )}
          {editing && !!error && content && (
            <button
              type="button"
              className="button"
              disabled={busy}
              onClick={() =>
                void perform(async () => {
                  if (!navigator.clipboard) throw new Error("请在编辑器内全选并复制草稿。");
                  await navigator.clipboard.writeText(draft);
                })
              }
            >
              复制草稿
            </button>
          )}
          {editing && !!error && (
            <button
              type="button"
              className="button"
              disabled={busy}
              onClick={() => {
                if (!dirty || window.confirm("放弃草稿并重新读取？")) void perform(read);
              }}
            >
              重新读取
            </button>
          )}
          {upload && !plan && (
            <button type="button" className="button" disabled={busy} onClick={() => nextFile("已跳过")}>
              跳过
            </button>
          )}
          <button className="button" type="button" onClick={cancel}>
            {busy ? "中止" : plan ? "返回" : "关闭"}
          </button>
          {!menu && (
            <button
              type="submit"
              disabled={busy || (editing && !content)}
              className={action === "delete" && plan ? "button remove" : "button primary"}
            >
              {submitLabel}
            </button>
          )}
        </footer>
      </form>
    </dialog>
  );
}

async function saveFile(
  api: Api,
  base: string,
  path: string,
  entry: Entry,
  signal: AbortSignal,
  progress: (n: number) => void,
) {
  const picker = (
    window as Window & { showSaveFilePicker?: (opts: { suggestedName: string }) => Promise<FileSystemFileHandle> }
  ).showSaveFilePicker;
  if (!picker && entry.size > 32 * 1024 * 1024)
    throw new Error("大文件请在 HTTPS 或本机地址使用支持流式保存的浏览器。");
  const handle = await picker?.call(window, { suggestedName: entry.name });
  const { data } = await api<Response>(base + "download", {
    method: "POST",
    headers: { Accept: "application/octet-stream", "Content-Type": "application/json" },
    body: JSON.stringify({ path, version: entry.version }),
    signal,
  });
  if (!data.body || data.headers.get("Content-Length") !== String(entry.size))
    throw new Error("文件大小不一致，请刷新目录。");
  let count = 0;
  const stream = data.body.pipeThrough(
    new TransformStream<Uint8Array, Uint8Array>({
      transform(chunk, c) {
        count += chunk.length;
        if (count > entry.size) throw new Error("下载长度异常");
        progress(count);
        c.enqueue(chunk);
      },
      flush() {
        if (count !== entry.size) throw new Error("下载中断");
      },
    }),
  );
  if (handle) {
    await stream.pipeTo(await handle.createWritable(), { signal });
    return;
  }
  const a = document.createElement("a");
  a.download = entry.name;
  a.href = URL.createObjectURL(await new Response(stream).blob());
  a.click();
  setTimeout(() => URL.revokeObjectURL(a.href), 30000);
}
