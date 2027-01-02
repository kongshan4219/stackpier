import { ManifestTree } from "./manifest-tree";
import { useEffect, useRef, useState } from "react";
import { ApiError, jsonBody, type Api } from "./api";
import { digestImportFile } from "./import-digest";
import { mutate, plainRisk, PreviewSummary, type Preview } from "./backup-common";
import { collectDirectory, droppedFolder, type Directory } from "./project-directory";
import { Dialog, type Project } from "./projects";
import { useResource } from "./resources";
import { ErrorNotice, formatDate, formatSize, Icon } from "./ui";

type ImportFile = { path: string; type: "file" | "directory"; size: number; sha256?: string };
type SessionEntry = ImportFile & { index: number; received: boolean; declared_sha256?: string };
export type Session = {
  import_id: string; status: string; expires_at: string; entries: SessionEntry[];
  template_id?: string; version?: number; source?: string; data_at?: string;
};
type Selection = { entries: ImportFile[]; files: Map<string, File>; size: number };
export type ImportBody = { template_id: string; version: number; source: string; data_at?: string; entries: ImportFile[] };
const digestPattern = /^[a-f0-9]{64}$/;
const mismatch = () => new Error("源文件清单或摘要不一致，请重新选择完整原始备份；未继续上传或提交。");

async function hashSelection(selection: Selection, signal: AbortSignal, report: (text: string) => void): Promise<ImportFile[]> {
  const entries: ImportFile[] = [];
  let bytes = 0;
  const paths = new Set<string>();
  for (const entry of selection.entries) {
    signal.throwIfAborted();
    if (paths.has(entry.path)) throw mismatch();
    paths.add(entry.path);
    if (entry.type === "directory") { entries.push({ ...entry }); continue; }
    const file = selection.files.get(entry.path);
    if (!file || file.size !== entry.size) throw mismatch();
    const digest = await digestImportFile(file, signal, done =>
      report("正在校验源文件摘要 · " + entry.path + " · " + formatSize(bytes + done) + " / " + formatSize(selection.size)));
    entries.push({ ...entry, sha256: digest });
    bytes += entry.size;
  }
  if (bytes !== selection.size || selection.files.size !== entries.filter(e => e.type === "file").length) throw mismatch();
  return entries.sort((a, b) => a.path < b.path ? -1 : a.path > b.path ? 1 : 0);
}

function checkSession(entries: ImportFile[], session: Session) {
  if (!Array.isArray(session.entries) || session.entries.length !== entries.length) throw mismatch();
  const originals = new Map(entries.map(e => [e.path, e]));
  const indexes = new Set<number>();
  for (const entry of session.entries) {
    const candidate = originals.get(entry.path);
    if (!candidate || candidate.type !== entry.type || candidate.size !== entry.size ||
        typeof entry.received !== "boolean" || !Number.isSafeInteger(entry.index) || entry.index < 0 || indexes.has(entry.index)) throw mismatch();
    originals.delete(entry.path);
    indexes.add(entry.index);
    if (entry.type === "file") {
      if (!entry.declared_sha256 || !digestPattern.test(entry.declared_sha256)) {
        throw new Error("此历史会话缺少原始内容摘要，无法证明完整源一致。请保留旧暂存并新建导入会话，或明确取消旧会话。");
      }
      if (candidate.sha256 !== entry.declared_sha256 || entry.sha256 !== entry.declared_sha256) throw mismatch();
    }
  }
  if (originals.size) throw mismatch();
}

function VersionPicker({ api, template, version, select }: {
  api: Api; template: string; version: number; select: (version: number) => void;
}) {
  const path = "/project-templates/" + encodeURIComponent(template) + "/versions";
  const versions = useResource<{ version: number; state: string }[]>(api, path, 0);
  return <>
    <label className="field">登记版本<select value={version} onChange={e => select(Number(e.target.value))}>
      {versions.result?.data?.filter(v => v.state === "complete").map(v => <option key={v.version} value={v.version}>{v.version}</option>)}
    </select></label>
    <ErrorNotice error={versions.error?.cause} />
  </>;
}

export function ImportDialog({ api, close, done }: { api: Api; close: () => void; done: (operation: string) => void }) {
  const projects = useResource<Project[]>(api, "/project-templates", 0);
  const [template, choose] = useState("");
  const [version, withVersion] = useState(0);
  const [source, setSource] = useState("");
  const [date, setDate] = useState("");
  const [selection, setSelection] = useState<Selection>();
  const [review, setReview] = useState<{ preview: Preview; body: ImportBody }>();
  const [error, fail] = useState<unknown>();
  const [busy, wait] = useState(false);
  const [progress, report] = useState("");
  const [resume, setResume] = useState("");
  const [session, setSession] = useState<Session>();
  const [checkedSession, setCheckedSession] = useState(false);
  const [retainedSession, setRetainedSession] = useState("");
  const [phase, setPhase] = useState<"hash" | "upload" | "remote">("hash");
  const uploading = useRef<AbortController | null>(null);
  useEffect(() => () => uploading.current?.abort(), []);

  async function directory(entry?: FileSystemEntry) {
    setSelection(undefined); setReview(undefined); setCheckedSession(false); fail(undefined); wait(true);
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
    const controller = new AbortController();
    const { signal } = controller;
    uploading.current = controller;
    setPhase("hash"); fail(undefined); wait(true);
    try {
      let current: Session | undefined;
      if (resume) {
        report("正在读取续传会话…");
        current = (await api<Session>("/backup-imports/" + encodeURIComponent(resume), { signal })).data;
        signal.throwIfAborted();
        setSession(current);
        if (current.import_id !== resume) throw new Error("续传会话 ID 不一致，请重新核对。");
        if (current.status === "cancelled" || (current.status === "uploading" && Date.parse(current.expires_at) <= Date.now()))
          throw new Error("导入会话已过期或取消，请新建导入会话。");
        if (current.status !== "uploading") return done(current.import_id);
      }
      const entries = await hashSelection(selection, signal, report);
      signal.throwIfAborted();
      if (!review && !resume) {
        const body: ImportBody = {
          template_id: template,
          version,
          source,
          data_at: date ? new Date(date).toISOString() : undefined,
          entries,
        };
        report("正在预览导入…");
        const { data } = await api<Preview>("/backup-imports/preview", { method: "POST", ...jsonBody(body), signal });
        signal.throwIfAborted();
        setReview({ preview: data, body });
        return;
      }
      if (current) {
        checkSession(entries, current);
        if (!checkedSession) {
          setCheckedSession(true);
          return;
        }
      } else {
        if (!review || JSON.stringify(entries) !== JSON.stringify(review.body.entries)) {
          setReview(undefined);
          throw mismatch();
        }
        // Session creation and commit retain the existing idempotency/receipt recovery.
        // Do not abort a mutation after it has been dispatched.
        setPhase("remote");
        report("正在创建导入会话…");
        current = await mutate<Session>(api, "/backup-imports", { ...review.body, confirm_token: review.preview.confirm_token });
        signal.throwIfAborted();
        if (current.status !== "uploading") return done(current.import_id);
        setSession(current); setResume(current.import_id); setReview(undefined);
        checkSession(entries, current);
        setCheckedSession(true);
        uploading.current = controller;
      }
      setPhase("upload");
      const path = "/backup-imports/" + encodeURIComponent(current.import_id);
      const missing = current.entries.filter(e => e.type === "file" && !e.received);
      for (const [i, entry] of missing.entries()) {
        const file = selection.files.get(entry.path);
        if (!file || file.size !== entry.size) throw mismatch();
        report("正在上传 " + (i + 1) + " / " + missing.length + " · " + entry.path);
        const receipt = (await api<SessionEntry>(path + "/files/" + entry.index, { method: "PUT", body: file, signal,
          headers: { "Content-Type": "application/octet-stream" } })).data;
        if (!receipt?.received || receipt.sha256 !== entry.declared_sha256) throw new Error("上传回执摘要不一致，请暂停并核对会话。");
        setSession(previous => previous && { ...previous, entries: previous.entries.map(e => e.index === entry.index ?
          { ...e, received: true, sha256: receipt.sha256 } : e) });
      }
      signal.throwIfAborted();
      setPhase("remote");
      report("正在提交校验…");
      const result = await mutate(api, path + "/commit", {});
      done(result.operation_id ?? current.import_id);
    } catch (e) {
      if (e instanceof ApiError && e.status === 409) setReview(undefined);
      setCheckedSession(false);
      fail(signal.aborted ? new Error("已暂停。再次继续前会重新校验完整源文件摘要；已传文件保留。") : e);
    } finally { report(""); wait(false); uploading.current = null; }
  }
  function startFresh() {
    if (session) setRetainedSession(session.import_id);
    setSession(undefined); setResume(""); setReview(undefined); setCheckedSession(false); fail(undefined);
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
      <p className="muted">导入已有备份文件或目录并绑定到项目模板版本。管理机保留已传完的文件，24 小时无进度后清理未提交内容。</p>
      <fieldset className="backup-stack" disabled={busy} onChange={() => { setReview(undefined); setCheckedSession(false); fail(undefined); }}>
        {!session && <>
          <details open={resume ? true : undefined}><summary>继续未完成的导入（首次导入无需展开）</summary><label className="field">续传会话 ID（可选）<input value={resume} onChange={e => setResume(e.target.value.trim())} placeholder="填入之前的会话 ID" /></label><p className="muted">重新选择同一源文件或目录；会核对完整清单与摘要，已上传的正确文件不会重复上传。</p></details>
          {!resume && <div className="backup-grid">
            <label className="field wide">项目模板<select value={template} onChange={e => {
              choose(e.target.value); withVersion(projects.result?.data.find(p => p.template_id === e.target.value)?.latest_version ?? 0);
            }}>
              <option value="">选择已登记的模板</option>
              {projects.result?.data?.filter(p => p.template_id && p.latest_version).map(p =>
                <option key={p.template_id} value={p.template_id}>{p.template_name}</option>)}
            </select></label>
            {template && <VersionPicker key={template} api={api} template={template} version={version} select={n => withVersion(n)} />}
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
          <ManifestTree entries={selection.entries} />
        </details>}
      </fieldset>
      {session && <section className="project-progress backup-stack">
        <strong>续传会话</strong>
        <dl className="backup-stats">

          <div><dt>目标模板版本</dt><dd>{projects.result?.data.find(p => p.template_id === session.template_id)?.template_name || session.template_id || "—"} · {session.version ?? "—"}</dd></div>
          <div><dt>来源说明</dt><dd>{session.source || "—"}</dd></div>
          <div><dt>采集时间</dt><dd>{formatDate(session.data_at)}</dd></div>
          <div><dt>有效至</dt><dd>{formatDate(session.expires_at)}</dd></div>
          <div><dt>已接收文件</dt><dd>{session.entries?.filter(e => e.type === "file" && e.received).length ?? 0} / {session.entries?.filter(e => e.type === "file").length ?? 0}</dd></div>
        </dl>
        <details><summary>会话技术信息</summary><code>{session.import_id}</code></details>
        {checkedSession && !busy && <p role="status">完整源文件已校验，请核对会话身份后确认继续上传。</p>}
        {!busy && <button type="button" className="button" onClick={startFresh}>新建会话（保留旧暂存）</button>}
      </section>}
      {retainedSession && <p className="muted">旧会话 <code>{retainedSession}</code> 未删除；仍受原会话有效期限制。</p>}
      {review && <><p className="project-warning">{plainRisk}</p><PreviewSummary preview={review.preview} /></>}
      {progress && <section className="project-progress backup-stack" aria-label="导入执行进度"><p role="status">{progress}</p>{phase==="upload" && session ? <progress aria-label="已确认上传的文件数" max={Math.max(1,session.entries.filter(e=>e.type==="file").length)} value={session.entries.filter(e=>e.type==="file"&&e.received).length}/> : <progress aria-label="处理中，进度总量未知"/>}</section>}
      <ErrorNotice error={error ?? projects.error?.cause} />
    </div>
    <footer className="dialog-actions">
      {session?.status === "uploading" && !busy && <button className="button danger" onClick={cancel}>取消并清理暂存</button>}
      {progress && uploading.current && phase !== "remote" ? <button className="button" onClick={() => uploading.current?.abort()}>{phase === "upload" ? "暂停上传" : "取消校验"}</button> :
        <button className="button" disabled={busy} onClick={close}>关闭</button>}
      <button className="button primary" disabled={busy || !selection || !resume && (!template || !version ||
        !!review && (!review.preview.confirm_token || !!review.preview.blockers.length))} onClick={start}>
        {busy ? "正在处理…" : resume ? checkedSession ? "确认继续上传" : "继续上传" : review ? "确认导入" : "预览导入"}
      </button>
    </footer>
  </Dialog>;
}
