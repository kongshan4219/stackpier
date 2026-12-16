import { useCallback, useRef, useState } from "react";
import { ApiError, jsonBody, type Api } from "./api";
import { collectDirectory, droppedFolder, selectedUpload, type Directory } from "./project-directory";
import { Dialog } from "./projects";
import { useQuery } from "./query";
import { ErrorNotice, formatSize, Icon } from "./ui";

export type EntryAction = {
  kind: "create" | "upload" | "rename" | "delete";
  path: string;
  type: string;
};
type Preview = { entry_token: string; count: number };
type Selection = Awaited<ReturnType<typeof collectDirectory>>;

export default function EntryDialog({ api, url, action, limit, close, done }: {
  api: Api; url: string; action: EntryAction; limit: number; close: () => void; done: (file?: string) => void;
}) {
  const { kind, type, path } = action;
  const directory = type === "directory";
  const target = directory ? "目录" : "文件";
  const title = ({ create: "新建", upload: "上传", rename: "重命名", delete: "删除" })[kind] + target;
  const existing = kind === "delete" || kind === "rename";
  const original = path.split("/").pop()!;
  const [name, setName] = useState(kind === "rename" ? original : "");
  const [selection, setSelection] = useState<Selection>();
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>();
  const input = useRef<HTMLInputElement>(null);
  const picker = (window as Window & { showDirectoryPicker?: () => Promise<Directory> }).showDirectoryPicker;
  const endpoint = url + "/entries";
  const preview = useQuery(useCallback(async (signal: AbortSignal) => {
    if (!existing) return;
    return (await api<Preview>(endpoint, { method: "POST", signal, ...jsonBody({ action: "preview", path, type }) })).data;
  }, [api, endpoint, existing, path, type]), 0);

  async function choose(read: () => Promise<Selection>) {
    if (busy) return;
    setBusy(true); setError(undefined); setSelection(undefined);
    try { setSelection(await read()); }
    catch (cause) {
      if (!(cause instanceof DOMException && cause.name === "AbortError")) setError(cause);
    } finally { setBusy(false); }
  }

  async function folder(dir: Directory) {
    const result = await collectDirectory(dir, limit, "entry");
    return { ...result, entries: [
      { path: dir.name, type: "directory" as const },
      ...result.entries.map(entry => ({ ...entry, path: dir.name + "/" + entry.path })),
    ] };
  }

  const invalid = !name.trim() || name === "." || name === ".." || /[\\/:]/.test(name);
  const blocked = busy || (existing && (!preview.data || preview.loading || !!preview.error)) ||
    (kind === "upload" && !selection?.entries.length) ||
    ((kind === "rename" || kind === "create") && (invalid || kind === "rename" && name === original));

  async function submit() {
    if (blocked) return;
    setBusy(true); setError(undefined);
    try {
      if (kind === "upload" && selection) {
        const body = new FormData();
        body.append("manifest", JSON.stringify({ entries: selection.entries }));
        selection.files.forEach((file, index) => body.append("file_" + index, file, file.name));
        await api(endpoint + "/upload?parent=" + encodeURIComponent(path), { method: "POST", body });
        done();
      } else {
        const entry = kind === "create" ? (path === "." ? "" : path + "/") + name : path;
        await api(endpoint, { method: "POST", ...jsonBody({
          action: kind, path: entry, type, entry_token: preview.data?.entry_token,
          new_name: kind === "rename" ? name : undefined,
        }) });
        done(kind === "create" && !directory ? entry : undefined);
      }
    } catch (cause) {
      const reason = cause instanceof ApiError ? cause.details?.reason : undefined;
      setError(reason === "entry_exists" ? new Error("已存在同名文件或目录，请换个名称。") : cause);
      if (reason === "preview_stale") preview.reload();
    } finally { setBusy(false); }
  }

  return <Dialog title={title} busy={busy} close={close}>
    <div className="dialog-body entry-target">
      <p>{existing ? "所选" + target : "目标目录"}　<code>{path === "." ? "根目录" : path}</code></p>
      {existing && preview.loading && <p role="status">正在核对内容…</p>}
      {kind === "delete" && <p className="project-warning">
        {directory && preview.data && "目录内共 " + preview.data.count + " 项，将一并删除。"}
        删除后未登记的内容无法恢复，已登记版本保留。
      </p>}
      {(kind === "create" || kind === "rename") && <label className="field">
        {kind === "rename" ? "新名称" : target + "名称"}
        <input autoFocus value={name} disabled={busy} onChange={e => setName(e.target.value)}
          onKeyDown={e => { if (e.key === "Enter" && !e.nativeEvent.isComposing) void submit(); }} />
        {name && invalid && <small>请输入有效名称，不能包含路径分隔符。</small>}
      </label>}
      {kind === "upload" && <>
        <div className="project-drop" onDragOver={e => e.preventDefault()} onDrop={event => {
          event.preventDefault();
          const items = event.dataTransfer.items;
          const entry = items.length === 1 ? items[0].webkitGetAsEntry?.() : null;
          const file = items.length === 1 && items[0].getAsFile();
          void choose(async () => {
            if (directory && entry?.isDirectory) return folder(droppedFolder(entry as FileSystemDirectoryEntry));
            if (!directory && file && !entry?.isDirectory) return selectedUpload([file], false, limit);
            throw new Error("请拖入一个" + target + "。");
          });
        }}>
          <input hidden type="file" aria-label={"本地" + target} ref={input}
            {...(directory ? { webkitdirectory: "" } : {})}
            onChange={e => {
              const files = Array.from(e.target.files ?? []);
              e.target.value = "";
              if (files.length) void choose(async () => selectedUpload(files, directory, limit));
            }} />
          <button className="button" disabled={busy} onClick={() => {
            if (directory && picker) void choose(async () => folder(await picker.call(window)));
            else input.current?.click();
          }}><Icon name="upload" size={16} />选择{target}</button>
          <small>或将一个{target}拖到这里 · 上限 {formatSize(limit)}</small>
          {selection && <strong>{selection.entries[0]?.path} · {selection.files.length} 个文件 · {formatSize(selection.size)}</strong>}
        </div>
        {directory && !picker && <p className="muted">选择目录会跳过空目录。要保留空目录，请直接拖入。</p>}
        <p className="muted">同名文件或目录不会被覆盖。</p>
      </>}
      <ErrorNotice error={error ?? preview.error} />
    </div>
    <footer className="dialog-actions">
      <button className="button" disabled={busy} onClick={close}>取消</button>
      <button className={kind === "delete" ? "button danger" : "button primary"} disabled={blocked} onClick={() => void submit()}>
        {busy ? "处理中…" : { create: "确认新建", upload: "确认上传", rename: "确认重命名", delete: "确认删除" }[kind]}
      </button>
    </footer>
  </Dialog>;
}
