import { useNotify } from "./notifications";
import { lazy, Suspense, useCallback, useEffect, useRef, useState } from "react";
import type { ReactNode, RefObject } from "react";
import { ApiError, jsonBody } from "./api";
import type { Api } from "./api";
import type { EditorActions, Source } from "./code-editor";
import { fileLanguage, maxEditableBytes, normalizeNewlines, utf8Size } from "./editor-file";
import { collectDirectory, droppedFolder } from "./project-directory";
import type { Directory } from "./project-directory";
import { useQuery } from "./query";
import { useTemplateOperation, type OperationProgress } from "./template-operation";
import { Empty, ErrorNotice, FilterToggle, formatDate, formatSize, Icon, SearchField, useModal } from "./ui";
import type { EntryAction } from "./project-entries";
import { ManifestTree } from "./manifest-tree";
import "./projects.css";
import { BackupConsequences, TemplateBackupStatus, type BackupImpact } from "./backup-workload";

type Props = { api: Api; selectedId?: string; versions?: boolean; refresh: number; readOnly?: boolean };
export type Project = {
  template_id?: string;
  template_name: string; latest_version: number | null; locked: boolean; auto_scan: boolean;
  directory_missing: boolean; has_updates: boolean; problem?: string; deployment_relations_verified: boolean;
};
type Blocker = { reason: string; message: string };
type CleanupCheck = { backup_impact: BackupImpact; requires_confirmation: boolean; confirm_token?: string; blockers?: Blocker[] };
type UploadCheck = { blockers: Blocker[]; upload_token?: string; requires_overwrite_confirmation: boolean };
type DeleteCheck = {
  backup_impact?: BackupImpact;
  template_id?: string;
  blockers: Blocker[]; template_name: string; delete_token?: string; storage_path: string;
  version_count: number | null; size_bytes: number | null; has_unregistered_changes: boolean | null;
  directory_missing: boolean; workloads: { id: string; name: string; server_id: string; observed_state: string }[];
};
type Version = { version: number; state: string };
export type Manifest = { entries: { path: string; type: string; sha256?: string }[] };
const base = "/project-templates";
const project = (name: string) => base + "/" + encodeURIComponent(name);
const messages: Record<string, string> = {
  registered: "已登记", unchanged: "未变化", skipped: "已跳过", failed: "失败", interrupted: "已中断",
  locked: "模板已锁定", content_changed: "读取期间目录有变化", recovery_required: "需要检查模板恢复记录",
  file_changed: "文件已变化，请先复制需要保留的修改，再重新读取文件。",
  directory_missing: "目录缺失", history_conflict: "请核对历史版本归属", history_missing: "历史版本缺失",
  read_failed: "读取失败", template_busy: "模板正被使用", empty_project: "没有普通文件",
  reserved_name: "含平台保留内容", unsafe_entry: "包含不支持的文件类型", manager_restarted: "管理机已重启",
  pending: "等待扫描", running: "扫描中", completed: "扫描结束", not_started: "未开始",
  unsafe_directory: "目录不可用，请核对类型和挂载位置", mount_boundary: "目录跨越挂载点", invalid_path: "路径无效",
  invalid_version: "版本号无效", snapshot_damaged: "版本快照已损坏", manifest_missing: "缺少版本清单",
  deferred: "清理暂缓", cleaned: "已清理", no_deployment: "暂无已部署实例，保留全部版本",
  relations_unverified: "部署关系待核实", version_unverified: "无法核实所有目标机的在用版本，请检查连接和部署记录",
  scope_changed: "保护范围已变化，请重新清理", directory_unavailable: "模板目录不可用",
  storage_error: "无法保存操作进度", name_mismatch: "模板名称与预期不一致",
  invalid_name: "请输入有效的模板名称，避免使用 UUID、保留名称、路径分隔符和冒号。",
  name_taken: "该名称已被其他模板或目录占用，请换一个名称。",
  template_changed: "模板已变更，请关闭弹窗并刷新列表。",
  complete: "完整", pruned: "已清理", damaged: "已损坏", incomplete: "清理未完成",
};
const label = (value: string) => messages[value] ?? value;

export function Dialog({ title, close, busy, sheet, trigger, children }: {
  title: string; close: () => void; busy: boolean; sheet?: boolean; children: ReactNode;
  trigger?: RefObject<HTMLButtonElement | null>;
}) {
  const ref = useModal(trigger);
  return <dialog className={sheet ? "project-dialog sheet" : "project-dialog modal"} ref={ref} aria-label={title} onCancel={event => {
    event.preventDefault();
    if (!busy) close();
  }}>
    <div className="resources-toolbar"><h2>{title}</h2>
      <button type="button" disabled={busy} className="icon-button" aria-label="关闭" onClick={close}><Icon name="x" /></button>
    </div>
    {children}
  </dialog>;
}

function UploadDialog({ api, limit, close, uploaded }: { api: Api; limit: number; close: () => void; uploaded: () => void }) {
  const [name, setName] = useState("");
  const [auto, setAuto] = useState(false);
  const [selection, setSelection] = useState<Awaited<ReturnType<typeof collectDirectory>>>();
  const [check, setCheck] = useState<UploadCheck>();
  const [error, setError] = useState<unknown>();
  const [busy, setBusy] = useState(false);

  async function select(drop?: FileSystemEntry | null) {
    setSelection(undefined); setCheck(undefined); setError(undefined); setBusy(true);
    try {
      const picker = (window as Window & { showDirectoryPicker?: () => Promise<Directory> }).showDirectoryPicker;
      if (drop !== undefined && !drop?.isDirectory) throw new Error("请拖入一个完整的目录。");
      if (!drop && !picker) throw new Error("浏览器无法完整枚举目录。请拖入目录，或通过 HTTPS 或本机地址使用支持目录选择的浏览器。");
      const dir = drop ? droppedFolder(drop as FileSystemDirectoryEntry) : await picker!.call(window);
      const contents = await collectDirectory(dir, limit);
      setSelection(contents); setName(dir.name);
    } catch (cause) {
      if (!(cause instanceof DOMException && cause.name === "AbortError")) {
        setError(cause instanceof DOMException ? new Error("无法完整读取目录，已取消本次上传。") : cause);
      }
    } finally { setBusy(false); }
  }

  async function submit() {
    if (!selection || busy || !name.trim()) return;
    setError(undefined); setBusy(true);
    try {
      const preview = check ?? (await api<UploadCheck>(base + "/upload-preview", {
        method: "POST", ...jsonBody({ template_name: name }),
      })).data;
      if (preview.blockers.length || !preview.upload_token) {
        throw new Error(preview.blockers.map(item => item.message).join(" ") || "无法取得上传凭据。");
      }
      if (preview.requires_overwrite_confirmation && !check) { setCheck(preview); return; }
      const data = new FormData();
      data.append("manifest", JSON.stringify({
        template_name: name, upload_token: preview.upload_token, entries: selection.entries,
        auto_scan: auto, ...(check ? { confirm_overwrite: true } : {}),
      }));
      selection.files.forEach((file, index) => data.append("file_" + index, file));
      await api(base + "/upload", { method: "POST", body: data });
      uploaded();
    } catch (cause) { setCheck(undefined); setError(cause); }
    finally { setBusy(false); }
  }

  return <Dialog title="上传项目目录" close={close} busy={busy}>
    <div className="dialog-body">
      <p className="muted">包含隐藏文件和空目录。上传后需手动扫描，才能登记新版本。</p>
      <div className="project-drop" onDragOver={e => e.preventDefault()} onDrop={event => {
        event.preventDefault();
        if (!busy) void select(event.dataTransfer.items.length === 1 ? event.dataTransfer.items[0].webkitGetAsEntry?.() ?? null : null);
      }}>
        <Icon name="upload-cloud" size={28} />
        <button type="button" className="button" onClick={() => void select()} disabled={busy}>选择目录</button>
        <small>{selection ? selection.files.length + " 个文件 · " + (selection.entries.length - selection.files.length) + " 个目录 · " + formatSize(selection.size)
          : "或将一个目录拖到这里 · 上限 " + formatSize(limit)}</small>
      </div>
      {selection && <details><summary>查看上传清单</summary><ManifestTree entries={selection.entries} /></details>}
      <label className="field">模板名称<input value={name} disabled={busy} onChange={e => { setName(e.target.value); setCheck(undefined); }} /></label>
      <label><input type="checkbox" checked={auto} disabled={busy} onChange={e => setAuto(e.target.checked)} /> 新建时开启每日检查，同名模板保留原设置</label>
      {check && <p className="project-warning" role="alert">「{name}」有未登记的内容。上传会替换整个工作目录，已登记的历史版本将保留。</p>}
      <ErrorNotice error={error} />
    </div>
    <footer className="dialog-actions">
      <button className="button" disabled={busy} onClick={close}>取消</button>
      <button className="button primary" disabled={busy || !selection || !name.trim()} onClick={() => void submit()}>
        {busy ? "处理中…" : check ? "确认覆盖" : "检查并上传"}
      </button>
    </footer>
  </Dialog>;
}

const EntryDialog = lazy(() => import("./project-entries"));
const CodeEditor = lazy(() => import("./code-editor"));
type ProjectFile = { path: string; content: string; edit_token: string };

function WorkingDirectory({ api, url, refresh, value, disabled, select, limit, changed }: {
  limit?: number; changed?: () => void;
  api: Api; url: string; refresh: number; value?: string; disabled?: boolean; select?: (path: string) => void;
}) {
  const [search, setSearch] = useState("");
  const [action, setAction] = useState<EntryAction>();
  const files = useQuery(useCallback(async (signal: AbortSignal) => {
    const { data, meta } = await api<string[]>(url + "/files", { signal });
    return [
      ...(meta?.directories ?? []).map(path => ({ path, type: "directory" })),
      ...data.map(path => ({ path, type: "file" })),
    ];
  }, [api, url]), refresh);
  const manage = !!changed && !!select;
  const blocked = disabled || files.loading;
  const searchBox = <SearchField label="搜索文件" placeholder="搜索文件路径" value={search} onChange={setSearch} />;
  return <>
    {!manage && searchBox}
    {files.loading && <p role="status">正在读取工作目录…</p>}
    <ErrorNotice error={files.error} />
    {!!files.error && <button className="button" onClick={files.reload}>重新加载目录</button>}
    {files.data && !files.error && <ManifestTree entries={files.data} search={search} clearSearch={() => setSearch("")}
      toolbar={manage ? folder => <div className="resources-toolbar entry-toolbar">
        {searchBox}
        <div className="resources-actions">
          {(["create", "upload"] as const).map(kind => (["file", "directory"] as const).map(type =>
            <button type="button" className="button" key={kind + type} disabled={blocked}
              onClick={() => setAction({ kind, type, path: folder })}>
              <Icon name={kind === "create" ? "plus" : "upload"} size={15} />
              {kind === "create" ? "新建" : "上传"}{type === "file" ? "文件" : "目录"}
            </button>))}
        </div>
      </div> : undefined}
      actions={manage ? entry => <div className="entry-actions">
        {(["rename", "delete"] as const).map(kind => {
          const label = kind === "rename" ? "重命名" : "删除";
          return <button type="button" key={kind} disabled={blocked} title={label} aria-label={label + " " + entry.path}
            onClick={() => setAction({ kind, path: entry.path, type: entry.type })}>
            <Icon name={kind === "rename" ? "pencil" : "trash"} size={15} />
          </button>;
        })}
      </div> : undefined}
      file={select && { value, disabled: blocked, select }} />}
    {action && <Suspense fallback={<p role="status">正在加载操作…</p>}><EntryDialog api={api} url={url} action={action} limit={limit ?? 1073741824}
      close={() => setAction(undefined)} done={created => {
        setAction(undefined); setSearch(""); changed?.();
        // Listing and reading share the per-template lock. Open the new file
        // without racing its first read against a second directory request.
        if (created && files.data) {
          files.replace([...files.data, { path: created, type: "file" }]);
          select?.(created);
        } else files.reload();
      }} /></Suspense>}
  </>;
}

function FileEditor({ api, item, initialPath, close }: {
  api: Api; item: Project; initialPath?: string; close: () => void;
}) {
  const name = item.template_name;
  const url = project(item.template_id ?? name);
  const [path, setPath] = useState("");
  const [file, setFile] = useState<ProjectFile & { source: Source }>();
  const editor = useRef<EditorActions>(null);
  const [fullscreen, setFullscreen] = useState(false);
  const [draft, setDraft] = useState("");
  const [busy, setBusy] = useState<"reading" | "saving">();
  const [error, setError] = useState<unknown>();
  const [saved, setSaved] = useState(false);
  const dirty = !!file && draft !== normalizeNewlines(file.content);
  // The editor uses LF internally. Keep the file's original newline convention on disk.
  const newline = file?.content.match(/\r\n?|\n/)?.[0] ?? "\n";
  const content = newline === "\n" ? draft : draft.replaceAll("\n", newline);
  const size = utf8Size(content);
  const tooLarge = size > maxEditableBytes;
  const reason = error instanceof ApiError ? error.details?.reason : undefined;
  const canSave = dirty && !tooLarge && !busy && reason !== "file_changed";
  const changeDraft = useCallback((value: string) => { setDraft(value); setSaved(false); }, []);
  const allowDiscard = useCallback(() =>
    !dirty || window.confirm("放弃「" + path + "」尚未保存的修改？"), [dirty, path]);

  function finish() {
    if (allowDiscard()) close();
  }

  function toggleFullscreen() {
    setFullscreen(value => !value);
    editor.current?.focus();
  }

  useEffect(() => {
    // A disabled dialog button can leave focus on the body. Capture before CodeMirror and native Esc.
    function shortcut(event: KeyboardEvent) {
      if (!editor.current || event.isComposing) return;
      const key = event.key.toLowerCase();
      if (key === "escape") {
        if (!editor.current.closeSearch()) {
          if (!fullscreen) return;
          setFullscreen(false);
          editor.current.focus();
        }
      } else if ((event.ctrlKey || event.metaKey) && !event.altKey && !event.shiftKey && (key === "f" || key === "h")) {
        editor.current.openSearch(key === "h");
      } else return;
      event.preventDefault();
      event.stopPropagation();
    }
    window.addEventListener("keydown", shortcut, true);
    return () => window.removeEventListener("keydown", shortcut, true);
  }, [fullscreen]);

  useEffect(() => {
    if (!dirty) return;
    const warn = (event: BeforeUnloadEvent) => event.preventDefault();
    const navigate = (event: Event) => {
      if (!allowDiscard()) event.preventDefault();
    };
    window.addEventListener("beforeunload", warn);
    window.addEventListener("stackpier:before-navigate", navigate);
    return () => {
      window.removeEventListener("beforeunload", warn);
      window.removeEventListener("stackpier:before-navigate", navigate);
    };
  }, [dirty, allowDiscard]);

  async function read(next: string) {
    if (busy || !allowDiscard()) return;
    setBusy("reading"); setError(undefined); setSaved(false);
    if (path !== next) { setFile(undefined); setDraft(""); setPath(next); }
    try {
      const { data } = await api<ProjectFile>(url + "/file?path=" + encodeURIComponent(next));
      const initialValue = normalizeNewlines(data.content);
      setFile({ ...data, source: { initialValue, language: fileLanguage(next, initialValue) } });
      setDraft(initialValue);
    } catch (cause) { setError(cause); }
    finally { setBusy(undefined); }
  }

  const opened = useRef(false);
  useEffect(() => {
    if (initialPath && !opened.current) {
      opened.current = true;
      void read(initialPath);
    }
  }, [initialPath]);

  async function save() {
    if (!file || !canSave) return;
    setBusy("saving"); setError(undefined);
    try {
      const { data } = await api<ProjectFile>(url + "/file", {
        method: "PUT", ...jsonBody({ path, content, edit_token: file.edit_token }),
      });
      setFile({ ...data, source: file.source }); setDraft(normalizeNewlines(data.content)); setSaved(true);
    } catch (cause) { setError(cause); }
    finally { setBusy(undefined); }
  }

  return <Dialog title="编辑文件" sheet busy={busy === "saving"} close={finish}>
    <div className={"sheet-content file-editor" + (fullscreen ? " is-fullscreen" : initialPath ? " is-single" : "")}>
      {!initialPath && <div className="file-browser">
        <strong>{name}</strong>
        <WorkingDirectory api={api} url={url} refresh={0} value={path} disabled={!!busy}
          select={next => { if (path !== next) void read(next); }} />
      </div>}
      <div className="file-content" onKeyDown={event => {
        if ((event.ctrlKey || event.metaKey) && event.key.toLowerCase() === "s") {
          event.preventDefault(); void save();
        }
      }}>
        {!path && <Empty title="选择文件开始编辑" description="支持不超过 256 KiB 的 UTF-8 文本文件。" />}
        {path && <div className="file-toolbar">
          <strong className="mono">{fullscreen || initialPath ? name + "/" + path : path}</strong>
          <div className="file-tools">
            {file && <>
              <button className="icon-button" aria-label="查找" title="查找 (Ctrl+F)" aria-keyshortcuts="Control+f"
                onClick={() => editor.current?.openSearch(false)}><Icon name="search" size={16} /></button>
              <button className="icon-button" aria-label="替换" title="替换 (Ctrl+H)" aria-keyshortcuts="Control+h"
                onClick={() => editor.current?.openSearch(true)}><Icon name="replace" size={16} /></button>
            </>}
            <button className="button ghost" disabled={!!busy} onClick={() => void read(path)}>
              <Icon name="refresh" size={14} />重新读取
            </button>
            {file && <button className="icon-button" aria-label={fullscreen ? "退出全屏" : "全屏编辑"}
              title={fullscreen ? "退出全屏 (Esc)" : "全屏编辑"} onClick={toggleFullscreen}>
              <Icon name={fullscreen ? "minimize" : "maximize"} size={16} />
            </button>}
          </div>
        </div>}
        {busy === "reading" && <p role="status">正在读取文件…</p>}
        <ErrorNotice error={typeof reason === "string" && messages[reason] ? new Error(label(reason)) : error} />
        {file && <>
          <Suspense fallback={<p role="status">正在加载编辑器…</p>}>
            <CodeEditor ref={editor} source={file.source} readOnly={!!busy} onChange={changeDraft} />
          </Suspense>
          {tooLarge && <p role="alert" className="project-warning">文件超过 256 KiB，请缩减内容后保存。</p>}
          <div className="file-status">
            <span role="status">{dirty ? "未保存" : saved ? "已保存到工作目录" : "UTF-8"}</span>
            <span>{file.source.language} · {formatSize(size)} · {newline === "\r\n" ? "CRLF" : newline === "\r" ? "CR" : "LF"}</span>
          </div>
        </>}
      </div>
    </div>
    <footer className="dialog-actions">
      <span className="muted">保存后需「立即扫描」登记版本，再手动部署。</span>
      <button className="button" disabled={busy === "saving"} onClick={finish}>完成</button>
      <button className="button primary" disabled={!canSave} onClick={() => void save()} title="Ctrl / ⌘ + S">
        {busy === "saving" ? "正在保存…" : "保存文件"}
      </button>
    </footer>
  </Dialog>;
}

function RenameDialog({ api, item, close, saved }: {
  api: Api; item: Project; close: () => void; saved: (name: string) => void;
}) {
  const [name, setName] = useState(item.template_name);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>();
  const next = name.trim();
  const disabled = busy || !next || next === item.template_name;
  async function submit() {
    if (disabled) return;
    setBusy(true);
    setError(undefined);
    try {
      const { data } = await api<Project>(project(item.template_id ?? item.template_name), {
        method: "PATCH", ...jsonBody({ template_name: next }),
      });
      saved(data.template_name);
    } catch (cause) {
      const reason = cause instanceof ApiError && cause.details?.reason;
      setError(typeof reason === "string" && messages[reason] ? new Error(label(reason)) : cause);
    } finally { setBusy(false); }
  }
  return <Dialog title="重命名项目模板" busy={busy} close={close}>
    <form className="dialog-body" id="rename-template" onSubmit={event => { event.preventDefault(); void submit(); }}>
      <p>仅修改「{item.template_name}」的显示名称。模板目录、版本历史和工作负载绑定保持不变。</p>
      <label className="field">新模板名称<input autoFocus required value={name} disabled={busy}
        onFocus={event => event.target.select()} onChange={event => { setName(event.target.value); setError(undefined); }} /></label>
      <p className="muted">服务器离线时也可改名，无需重启或重新部署。</p>
      <ErrorNotice error={error} />
    </form>
    <footer className="dialog-actions">
      <button type="button" className="button" disabled={busy} onClick={close}>取消</button>
      <button type="submit" form="rename-template" className="button primary" disabled={disabled}>{busy ? "正在改名…" : "确认改名"}</button>
    </footer>
  </Dialog>;
}

function DeleteDialog({ api, check, close, removed, trigger }: {
  api: Api; check: DeleteCheck; close: () => void; removed: () => void; trigger: RefObject<HTMLButtonElement | null>;
}) {
  const [confirmation, setConfirmation] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>();
  const allowed = check.delete_token && !check.blockers.length && !error;
  async function remove() {
    if (!allowed || busy || confirmation !== check.template_name) return;
    setBusy(true);
    try {
      const result = await api<{ deleted: boolean }>(project(check.template_id ?? check.template_name), {
        method: "DELETE", ...jsonBody({ confirm_template_name: confirmation, delete_token: check.delete_token }),
      });
      if (!result.data.deleted) throw new Error("删除结果待核实。请刷新列表。");
      removed();
    } catch (cause) { setError(cause); setConfirmation(""); }
    finally { setBusy(false); }
  }
  return <Dialog title="删除项目模板" trigger={trigger} close={close} busy={busy}>
    <div className="dialog-body">
      <strong>{check.template_name}</strong><code>{check.storage_path}</code>
      <p>{check.directory_missing ? "目录已缺失，仅删除管理机上的索引记录。" : check.version_count === null ? "无法核实目录内容，暂时无法删除。" :
        "将删除管理机上的工作目录和全部 " + check.version_count + " 个历史版本，共 " + formatSize(check.size_bytes) + "。此操作无法撤销。"}</p>
      {check.has_unregistered_changes && <p className="project-warning">包含尚未登记的内容。</p>}
      <BackupConsequences impact={check.backup_impact} />
      {check.workloads.map(w => <div key={w.id}>{w.name} · {w.server_id} · {w.observed_state}</div>)}
      {check.blockers.map(b => <p role="alert" key={b.reason}>{b.message}</p>)}
      <ErrorNotice error={error} />
      {allowed && <label className="field">输入完整模板名称以确认<input value={confirmation} onChange={e => setConfirmation(e.target.value)} /></label>}
    </div>
    <footer className="dialog-actions">
      <button className="button" disabled={busy} onClick={close}>取消</button>
      <button className="button danger" disabled={busy || !allowed || confirmation !== check.template_name} onClick={() => void remove()}>确认删除</button>
    </footer>
  </Dialog>;
}

function BackupDefinition(props: Props & { version: number }) {
  return <TemplateBackupStatus {...props} />;
}

function Versions({ api, name, refresh, readOnly }: Props & { name: string }) {
  const path = project(name) + "/versions";
  const displayName = useQuery(useCallback(async (signal: AbortSignal) =>
    (await api<Project[]>(base, { signal })).data.find(item => item.template_id === name)?.template_name,
  [api, name]), refresh);
  const versions = useQuery(useCallback(async (signal: AbortSignal) => (await api<Version[]>(path, { signal })).data, [api, path]), refresh);
  const [chosen, choose] = useState<number>();
  const version = chosen ?? versions.data?.[0]?.version;
  const manifest = useQuery(useCallback(async (signal: AbortSignal) =>
    version ? (await api<Manifest>(path + "/" + version, { signal })).data : undefined, [api, path, version]), refresh);
  return <section className="panel resources-panel">
    <div className="panel-header"><h2>{displayName.data ?? (/^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$/.test(name) ? "版本历史" : name)}</h2>
      <div className="resources-actions"><a className="button" href={"#" + project(name)}>工作目录</a>
        <a className="button" href={"#" + base}><Icon name="arrow-left" size={16} />返回列表</a></div>
    </div>
    <ErrorNotice error={versions.error ?? manifest.error} />
    {version && <div className="resources-actions">
      <BackupDefinition api={api} refresh={refresh} version={version} selectedId={name} readOnly={readOnly} />
    </div>}
    {versions.data?.length === 0 && <Empty title="尚未登记版本" description="在模板列表点击「立即扫描」登记首版。" />}
    {!!versions.data?.length && <div className="project-versions">
      <div>{versions.data.map(v => <button type="button" key={v.version} aria-pressed={v.version === version} onClick={() => choose(v.version)}>
        <strong>{v.version}</strong><small>{formatDate(new Date(v.version).toISOString())} · {label(v.state)}</small>
      </button>)}</div>
      <div className="project-manifest"><h3>版本清单 {manifest.data && <span className="count">{manifest.data.entries.length}</span>}</h3>
        {manifest.loading ? <p>读取中…</p> : !manifest.error && manifest.data &&
          <ManifestTree key={version} entries={manifest.data.entries} />}
      </div>
    </div>}
  </section>;
}

export function TemplateProgress({ operation }: { operation: ReturnType<typeof useTemplateOperation> }) {
  return <>{operation.items.map(item => <ProgressItem key={item.id} {...item} />)}</>;
}

function ProgressItem({ progress, active, error, retry, dismiss }: OperationProgress) {
  if (error) return <div className="wide">
    <ErrorNotice error={error} />
    {active && <button type="button" className="button" onClick={retry}>重新查询进度</button>}
  </div>;
  if (!progress) return active ? <p className="wide muted" role="status">正在查询模板操作进度…</p> : null;
  if (progress.kind === "cleanup") return <details className="project-progress" open>
    <summary>{progress.template_name} · {({ pending: "等待清理", running: "清理中", completed: "清理完成" } as Record<string, string>)[progress.status] ?? label(progress.status)}
      {progress.total !== null && ` · ${progress.processed}/${progress.total}`}
      {progress.reason && " · " + label(progress.reason)}</summary>
    {progress.cleanup_before_version && <p>最早在用版本 {progress.cleanup_before_version}，保留该版本及以后的正文和全部清单。</p>}
    {progress.items.map(item => <p key={item.version}>{item.version} · {item.result === "running" ? "清理中" : label(item.result)} {item.reason && label(item.reason)}</p>)}
    {dismiss && <button className="button" type="button" onClick={dismiss}>关闭此结果</button>}
  </details>;
  return <details className="project-progress wide" open={progress.kind === "scan" || progress.counts.failed + progress.counts.skipped > 0}>
    <summary>{label(progress.status)} · {progress.processed}/{progress.total ?? "—"} {progress.reason && label(progress.reason)}
      <span>{Object.entries(progress.counts).map(([k, n]) => label(k) + " " + n).join("　")}</span>
    </summary>
    {progress.items.map(i => <p key={i.template_name}>{i.template_name} · {label(i.result)} {i.reason && label(i.reason)} {i.path && <code>{i.path}</code>}</p>)}
  </details>;
}

export function ProjectsPage(props: Props) {
  return props.versions && props.selectedId
    ? <Versions key={props.selectedId} {...props} name={props.selectedId} />
    : <ProjectList key={props.selectedId} {...props} />;
}

function ScriptFiles({api, refresh, id}: {api: Api; refresh: number; id: string}) {
  const query = useQuery(useCallback((signal: AbortSignal) => api<string[]>(project(id) + "/files", {signal}), [api,id]), refresh);
  const files = query.data?.data;
  return <>
    <ErrorNotice error={query.error} />
    {query.loading && <p role="status">正在读取工作目录…</p>}
    <dl className="backup-scope script-files">{files?.filter(file=>!file.includes("/")).map(file=><div key={file}>
      <dt><Icon name="file-text" size={15}/> <code>{file}</code></dt>
      <dd>{file==="backup.sh" ? <span className="backup-pill">备份脚本</span> : file==="restore.sh" ? "恢复脚本（可选）" : "文件"}</dd>
    </div>)}</dl>
    {files && !files.includes("backup.sh") && <p className="project-warning">当前工作目录未找到 backup.sh。已登记版本的能力以版本状态为准。</p>}
  </>;
}

function ProjectList({ api, refresh, readOnly, selectedId }: Props) {
  const [search, setSearch] = useState("");
  const [scripts, showScripts] = useState(false);
  const [updatesOnly, setUpdatesOnly] = useState(false);
  const [upload, setUpload] = useState(false);
  const [editing, setEditing] = useState<{ item: Project; initialPath?: string }>();
  const [renaming, setRenaming] = useState<Project>();
  const deleteTrigger = useRef<HTMLButtonElement>(null);
  const [prompt, setPrompt] = useState<DeleteCheck>();
  const [cleanup, setCleanup] = useState<{ name: string; check: CleanupCheck }>();
  const cleanupTrigger = useRef<HTMLButtonElement>(null);
  const [busy, setBusy] = useState(false);
  const notify = useNotify();
  const [error, setError] = useState<unknown>();
  const query = useQuery(useCallback((signal: AbortSignal) => api<Project[]>(base, { signal }), [api]), refresh);
  const { reload } = query;
  const operation = useTemplateOperation(api, "templates", reload, !readOnly);
  const editorScan = useTemplateOperation(api, "editor", reload, !readOnly);

  async function run(action: () => Promise<void>) {
    if (busy) return;
    setBusy(true); setError(undefined);
    try { await action(); } catch (cause) { setError(cause); }
    finally { setBusy(false); }
  }
  function scan(name?: string, action = "scan", token?: string) {
    void run(async () => {
      const url = (name ? project(name) : base) + "/" + action;
      if (action === "cleanup" && name && !token) {
        const { data: check } = await api<CleanupCheck>(url + "-preview", { method: "POST" });
        if (check.requires_confirmation || check.blockers?.length) {
          setCleanup({ name, check });
          return;
        }
      }
      setCleanup(undefined);
      const { data } = await api<{ operation_id: string }>(url, { method: "POST", ...(token && jsonBody({ confirm_token: token })) });
      operation.track(data.operation_id);
    });
  }

  const items = query.data?.data;
  const term = search.trim().toLowerCase();
  const selected = selectedId ? items?.find(item => item.template_id === selectedId) ??
    items?.find(item => item.template_name === selectedId) : undefined;
  const visible = selectedId ? (selected ? [selected] : []) : items?.filter(item => (!updatesOnly || item.has_updates) && item.template_name.toLowerCase().includes(term));
  const disabled = busy || operation.active;
  if (scripts && selected?.latest_version) return <div className="resources-page projects">
    <div className="backup-title">
      <button className="backup-back resources-link" onClick={() => showScripts(false)}>← 返回项目模板</button>
      <div className="resources-toolbar"><h2>{selected.template_name}</h2>
        <BackupDefinition api={api} refresh={refresh} version={selected.latest_version} selectedId={selectedId} readOnly={readOnly} /></div>
      <p className="muted">最新登记版 {selected.latest_version}</p>
    </div>
    <section className="panel backup-table-panel">
      <h3 className="backup-pad">工作目录</h3>
      <ScriptFiles api={api} refresh={refresh} id={selected.template_id ?? selected.template_name} />
    </section>
    <div className="muted">
      <p>在模板根目录添加 backup.sh，登记并部署对应版本后即可备份。执行时复用服务器 root SSH 连接，停机、容器操作及数据导出由脚本处理。</p>
      <a className="resources-link" href={"#" + project(selectedId!) + "/versions"}>核对历史版本 →</a>
    </div>
  </div>;
  return <div className="resources-page projects">
    <section className="collection">
      {selectedId ? <header className="page-heading">
        <h2 className="project-title">{selected?.template_name ?? "工作目录"}</h2>
        <a className="button" href={"#" + base}><Icon name="arrow-left" size={16} />返回列表</a>
      </header> : <>
        <header className="page-heading">
          <div><h2>模板目录</h2>{visible && <span className="count">{visible.length}</span>}</div>
          {!readOnly && <div className="resources-actions">
            <button className="button" disabled={disabled} onClick={() => scan()}><Icon name="refresh" size={16} />扫描全部</button>
            <button className="button primary" disabled={busy || query.loading || !!query.error} onClick={() => setUpload(true)}><Icon name="upload" size={16} />上传目录</button>
          </div>}
        </header>
        <div className="list-filters">
          <SearchField label="搜索模板" placeholder="搜索模板名称" value={search} onChange={setSearch} />
          <FilterToggle label="仅有更新" active={updatesOnly} onChange={setUpdatesOnly} />
          {(search || updatesOnly) && <button className="button ghost" onClick={() => { setSearch(""); setUpdatesOnly(false); }}>重置筛选</button>}
        </div>
      </>}
      <ErrorNotice error={error ?? query.error} />
      <TemplateProgress operation={operation} />
      <TemplateProgress operation={editorScan} />
      {!items && query.loading && <p role="status">正在读取模板…</p>}
      {selectedId && items && !selected && <Empty title="未找到项目模板" />}
      {!selectedId && items?.length === 0 && <Empty title="还没有项目模板" description="上传完整的项目目录，或在管理机准备目录后点击「扫描全部」。"/>}
      {!selectedId && !!items?.length && !visible?.length && <Empty title="没有匹配的模板" />}
      {!!visible?.length && <div className="panel project-list">{visible.map(item => {
        const name = item.template_name;
        const ref = item.template_id ?? name;
        const url = project(ref);
        return <article className="project-row" key={item.template_id ?? name}>
          <span className="resource-icon"><Icon name="package" size={17} /></span>
          <div className="project-name">{!selectedId && <a className="resources-link" href={"#" + url}>{name}</a>}
            <small>{item.directory_missing ? "目录缺失" : item.latest_version ? "最新登记版 " + item.latest_version : "尚未登记"}</small>
            {item.locked && <small className="project-warning">已锁定，请由创建者在管理机移除锁文件。</small>}
            {!item.deployment_relations_verified && <small className="project-warning">部署关系待核实</small>}
            {item.problem && <small className="project-warning">{label(item.problem)}</small>}
          </div>
          {item.has_updates && <span className="project-warning">有更新</span>}
          <div className="resources-actions">
            <label><input type="checkbox" checked={item.auto_scan} disabled={readOnly || busy || item.directory_missing || item.locked}
              onChange={() => void run(async () => {
                await api(url, { method: "PATCH", ...jsonBody({ auto_scan: !item.auto_scan }) }); reload();
              })} /> 每日检查</label>
            <a className="button ghost" href={"#" + url + "/versions"}><Icon name="clock" size={16} />版本历史</a>
            {selectedId && !!item.latest_version && <button className="button ghost" onClick={()=>showScripts(true)}>备份脚本</button>}
            {selectedId && !!item.latest_version &&
              <BackupDefinition api={api} refresh={refresh} version={item.latest_version} selectedId={ref} readOnly={readOnly} />}
            {!readOnly && <>
              {!selectedId && <button className="button ghost" aria-label={"编辑文件 " + name}
                disabled={disabled || item.locked || item.directory_missing || !!item.problem}
                onClick={() => { setEditing({ item }); setError(undefined); }}>
                <Icon name="file-text" size={15} />编辑文件
              </button>}
              <button className="button ghost" aria-label={"重命名模板 " + name}
                disabled={disabled || item.locked || item.directory_missing || !!item.problem}
                onClick={() => { setRenaming(item); setError(undefined); }}>
                <Icon name="pencil" size={15} />重命名
              </button>
              <button className="button" disabled={disabled || item.locked || item.directory_missing ||
                editorScan.items.some(scan => scan.active && scan.progress?.items.some(i => i.template_name === name))}
                onClick={() => scan(ref)}>立即扫描</button>
              <button className="button" disabled={disabled || !item.latest_version || item.directory_missing}
                title="核实全部目标机后，清理早于最早在用版本且没有任务依赖的快照正文，保留全部清单"
                onClick={event => { cleanupTrigger.current = event.currentTarget; scan(ref, "cleanup"); }}>清理历史版本</button>
              <button className="icon-button" aria-label={"删除模板 " + name} disabled={busy}
                onClick={event => {
                  deleteTrigger.current = event.currentTarget;
                  void run(async () => setPrompt((await api<DeleteCheck>(url + "/delete-preview", { method: "POST" })).data));
                }}>
                <Icon name="trash" size={17} />
              </button>
            </>}
          </div>
        </article>;
      })}</div>}
      {selected && !selected.locked && !selected.directory_missing && !selected.problem &&
        <div className="panel resources-panel project-manifest">
          <WorkingDirectory api={api} url={project(selected.template_id ?? selected.template_name)} refresh={refresh}
            limit={query.data?.meta?.max_artifact_size_bytes} changed={reload}
            disabled={disabled || !!query.error} select={readOnly ? undefined : initialPath => setEditing({ item: selected, initialPath })} />
          {!readOnly && <p className="collection-footnote">点击文件查看或编辑不超过 256 KiB 的 UTF-8 文本。保存后点击「立即扫描」登记版本，再手动部署。</p>}
        </div>}
      {!selectedId && <p className="collection-footnote"><Icon name="clock" size={14} />每日 05:00（北京时间）检查已开启提醒的模板。手动扫描会登记有变化的版本。</p>}
    </section>
    {upload && <UploadDialog api={api} limit={query.data?.meta?.max_artifact_size_bytes ?? 1073741824}
      close={() => setUpload(false)} uploaded={() => { setUpload(false); notify({ title: "上传完成", detail: "请点击「立即扫描」登记版本。", tone: "green" }); reload(); }} />}
    {editing && <FileEditor api={api} {...editing} close={() => { setEditing(undefined); reload(); }} />}
    {renaming && <RenameDialog api={api} item={renaming} close={() => { setRenaming(undefined); reload(); }}
      saved={name => {
        setRenaming(undefined);
        if (selectedId && selectedId !== renaming.template_id) location.hash = "#" + project(renaming.template_id ?? name);
        if (!name.toLowerCase().includes(term)) setSearch("");
        notify({ title: "项目模板已重命名", detail: name, tone: "green" });
        reload();
      }} />}
    {prompt && <DeleteDialog trigger={deleteTrigger} api={api} check={prompt} close={() => { setPrompt(undefined); reload(); }}
      removed={() => {
        setPrompt(undefined);
        notify({ title: "项目模板已删除", tone: "green" });
        if (selectedId) location.hash = "#" + base;
        else reload();
      }} />}
    {cleanup && <Dialog title="清理历史版本" close={() => setCleanup(undefined)} busy={busy} trigger={cleanupTrigger}>
      <div className="dialog-body">
        <p>清理历史快照正文后，部分业务备份可能需要另选兼容版本恢复。原有备份文件仍保留。</p>
        <BackupConsequences impact={cleanup.check.backup_impact} />
        {cleanup.check.blockers?.map(b => <p role="alert" key={b.reason}>{b.message || "存在尚未释放的备份引用。"}</p>)}
      </div>
      <footer className="dialog-actions">
        <button className="button" disabled={busy} onClick={() => setCleanup(undefined)}>取消</button>
        <button className="button danger" disabled={disabled || !cleanup.check.confirm_token || !!cleanup.check.blockers?.length}
          onClick={() => scan(cleanup.name, "cleanup", cleanup.check.confirm_token)}>确认清理</button>
      </footer>
    </Dialog>}
  </div>;
}
