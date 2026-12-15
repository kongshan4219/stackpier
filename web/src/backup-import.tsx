import { useRef, useState, type RefObject } from "react";
import { ApiError, jsonBody, type Api } from "./api";
import { mutate, plainRisk, PreviewSummary, type Preview } from "./backup-common";
import { collectDirectory, droppedFolder, type Directory } from "./project-directory";
import { Dialog, type Project } from "./projects";
import { useResource } from "./resources";
import { ErrorNotice, formatDate, formatSize, Icon } from "./ui";

type ImportFile = { path: string; type: "file" | "directory"; size: number };
type Session = { import_id: string; status: string; expires_at: string; entries: (ImportFile & { index: number; received: boolean })[] };
type Selection = { entries: ImportFile[]; files: Map<string, File>; size: number };
type Definition = { enabled: boolean; valid: boolean; restore_profiles?: { format_id: string; format_version: number }[] };

function FormatPicker({ api, template, version, select, format }: {
  api: Api; template: string; version: number; select: (version: number) => void;
  format: RefObject<HTMLSelectElement | null>;
}) {
  const path = "/project-templates/" + encodeURIComponent(template) + "/versions";
  const versions = useResource<{ version: number; state: string }[]>(api, path, 0);
  const definition = useResource<Definition>(api, path + "/" + version + "/backup-definition", 0);
  const d = definition.result?.data;
  const formats = Array.from(new Set(d?.restore_profiles?.map(p => p.format_id + " · v" + p.format_version)));
  return <>
    <label className="field">登记版本<select value={version} onChange={e => select(Number(e.target.value))}>
      {versions.result?.data?.filter(v => v.state === "complete").map(v => <option key={v.version}>{v.version}</option>)}
    </select></label>
    <label className="field">数据格式<select ref={format} key={version} disabled={!d?.enabled || !d.valid || !formats.length || !!definition.error}>
      {formats.map(f => <option key={f}>{f}</option>)}
    </select></label>
    <ErrorNotice error={definition.error?.cause ?? versions.error?.cause} />
    {d && (!d.enabled || !d.valid || !formats.length) && <p className="wide project-warning">
      请先在<a href={"#/project-templates/" + encodeURIComponent(template)}>项目模板的版本历史</a>启用含恢复方式的备份定义。
    </p>}
  </>;
}

export function ImportDialog({ api, close, done }: { api: Api; close: () => void; done: (operation: string) => void }) {
  const projects = useResource<Project[]>(api, "/project-templates", 0);
  const [template, choose] = useState("");
  const [version, withVersion] = useState(0);
  const [source, setSource] = useState("");
  const [date, setDate] = useState("");
  const [selection, setSelection] = useState<Selection>();
  const [review, setReview] = useState<{ preview: Preview; body: object }>();
  const [error, fail] = useState<unknown>();
  const [busy, wait] = useState(false);
  const [progress, report] = useState("");
  const [resume, setResume] = useState("");
  const [session, setSession] = useState<Session>();
  const uploading = useRef<AbortController | null>(null);
  const format = useRef<HTMLSelectElement>(null);

  async function directory(entry?: FileSystemEntry) {
    setSelection(undefined); setReview(undefined); fail(undefined); wait(true);
    try {
      const picker = (window as Window & { showDirectoryPicker?: () => Promise<Directory> }).showDirectoryPicker;
      if (!entry && !picker) throw new Error("此浏览器无法完整读取目录。请拖入一个目录，或在 HTTPS 或本机地址使用目录选择器。");
      if (entry && !entry.isDirectory) throw new Error("请拖入一个完整的目录。");
      const root = entry ? droppedFolder(entry as FileSystemDirectoryEntry) : await picker!.call(window);
      const tree = await collectDirectory(root, Number.MAX_SAFE_INTEGER, "backup");
      const files = new Map<string, File>();
      const entries = tree.entries.map(({ path, type, file_index }) => {
        const file = file_index === undefined ? undefined : tree.files[file_index];
        if (file) files.set(path, file);
        return { path, type, size: file?.size ?? 0 };
      });
      setSelection({ entries, files, size: tree.size });
    } catch (err) { if (!(err instanceof DOMException && err.name === "AbortError")) fail(err); }
    finally { wait(false); }
  }
  async function start() {
    if (busy || !selection) return;
    fail(undefined); wait(true);
    try {
      if (!review && !resume) {
        const [format_id, n] = format.current?.value.split(" · v") ?? [];
        if (!format_id || format.current?.disabled) throw new Error("请选择已启用的恢复格式。");
        const body = { template_id: template, version, format_id, format_version: Number(n), source,
          data_at: date ? new Date(date).toISOString() : undefined, entries: selection.entries };
        const { data } = await api<Preview>("/backup-imports/preview", { method: "POST", ...jsonBody(body) });
        setReview({ preview: data, body });
        return;
      }
      const current = resume ? (await api<Session>("/backup-imports/" + encodeURIComponent(resume))).data :
        await mutate<Session>(api, "/backup-imports", { ...review!.body, confirm_token: review!.preview.confirm_token });
      if (current.status !== "uploading") return done(current.import_id);
      setSession(current); setResume(current.import_id); setReview(undefined);
      const path = "/backup-imports/" + encodeURIComponent(current.import_id);
      const missing = current.entries.filter(e => e.type === "file" && !e.received);
      const controller = new AbortController();
      uploading.current = controller;
      for (const [i, entry] of missing.entries()) {
        const file = selection.files.get(entry.path);
        if (!file || file.size !== entry.size) throw new Error("文件清单不一致，请重新选择原始内容。");
        report("正在上传 " + (i + 1) + " / " + missing.length + " · " + entry.path);
        await api(path + "/files/" + entry.index, { method: "PUT", body: file, signal: controller.signal,
          headers: { "Content-Type": "application/octet-stream" } });
      }
      controller.signal.throwIfAborted();
      uploading.current = null;
      report("正在提交校验…");
      const result = await mutate(api, path + "/commit", {});
      done(result.operation_id ?? current.import_id);
    } catch (e) {
      if (e instanceof ApiError && e.status === 409) setReview(undefined);
      fail(e instanceof DOMException && e.name === "AbortError" ? new Error("已暂停。继续时只重传未完成的文件。") : e);
    } finally { report(""); wait(false); uploading.current = null; }
  }
  async function cancel() {
    if (!session || busy) return;
    wait(true);
    try { await mutate(api, "/backup-imports/" + encodeURIComponent(session.import_id), undefined, "DELETE"); close(); }
    catch (e) { fail(e); }
    finally { wait(false); }
  }
  return <Dialog sheet title="导入备份" close={close} busy={busy}>
    <div className="dialog-body backup-stack">
      <p className="muted">导入已有 SQL 或完整目录。管理机保留已传完的文件，24 小时无进度后清理未提交内容。</p>
      <fieldset className="backup-stack" disabled={busy} onChange={() => { setReview(undefined); fail(undefined); }}>
        {!session && <>
          <label className="field">续传会话 ID（可选）<input value={resume} onChange={e => setResume(e.target.value.trim())} placeholder="首次导入留空" /></label>
          {!resume && <div className="backup-grid">
            <label className="field wide">项目模板<select value={template} onChange={e => {
              choose(e.target.value); withVersion(projects.result?.data.find(p => p.template_id === e.target.value)?.latest_version ?? 0);
            }}>
              <option value="">选择已登记的模板</option>
              {projects.result?.data?.filter(p => p.template_id && p.latest_version).map(p =>
                <option key={p.template_id} value={p.template_id}>{p.template_name}</option>)}
            </select></label>
            {template && <FormatPicker key={template} api={api} template={template} version={version} format={format} select={n => withVersion(n)} />}
            <label className="field wide">来源说明（可选）<input value={source} maxLength={512} onChange={e => setSource(e.target.value)} /></label>
            <label className="field wide">采集时间（未知时留空）<input type="datetime-local" value={date} onChange={e => setDate(e.target.value)} /></label>
          </div>}
        </>}
        <div className="project-drop" onDragOver={e => e.preventDefault()} onDrop={e => {
          e.preventDefault();
          if (!busy) void directory(e.dataTransfer.items[0]?.webkitGetAsEntry?.() ?? undefined);
        }}>
          <label className="field">选择文件<input type="file" onChange={e => {
            const file = e.target.files?.[0];
            setSelection(file ? { files: new Map([[file.name, file]]), size: file.size, entries: [{ type: "file", path: file.name, size: file.size }] } : undefined);
          }} /></label>
          <button type="button" className="button" onClick={() => directory()}><Icon name="upload" size={16} />选择目录</button>
          <small>也可以将目录拖到这里，空目录会保留。</small>
        </div>
        {selection && <details><summary>{selection.entries.length} 个条目 · {formatSize(selection.size)}</summary>
          {selection.entries.slice(0, 100).map(e => <p key={e.path}>{e.path} · {e.type === "file" ? formatSize(e.size) : "目录"}</p>)}
          {selection.entries.length > 100 && <p>仅展示前 100 项。</p>}
        </details>}
      </fieldset>
      {session && <p>会话 ID <code>{session.import_id}</code> · 有效至 {formatDate(session.expires_at)}</p>}
      {review && <><p className="project-warning">{plainRisk}</p><PreviewSummary preview={review.preview} /></>}
      {progress && <p role="status">{progress}</p>}
      <ErrorNotice error={error ?? projects.error?.cause} />
    </div>
    <footer className="dialog-actions">
      {session && !busy && <button className="button danger" onClick={cancel}>取消并清理暂存</button>}
      {progress && uploading.current ? <button className="button" onClick={() => uploading.current?.abort()}>暂停上传</button> :
        <button className="button" disabled={busy} onClick={close}>关闭</button>}
      <button className="button primary" disabled={busy || !selection || !resume && (!template || !version ||
        !!review && (!review.preview.confirm_token || !!review.preview.blockers.length))} onClick={start}>
        {busy ? "正在处理…" : resume ? "继续上传" : review ? "确认导入" : "预览导入"}
      </button>
    </footer>
  </Dialog>;
}
