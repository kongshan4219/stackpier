import { type ReactNode, Fragment, useMemo, useRef, useState } from "react";
import { Folder } from "lucide-react";
import { formatSize, Icon } from "./ui";
import "./manifest-tree.css";

type Entry = { path: string; type: string; sha256?: string; size?: number };
type Choice = { value?: string; select: (path: string) => void };
type Props = {
  entries: Entry[];
  search?: string;
  clearSearch?: () => void;
  file?: Choice & { label?: "Compose 文件" | "程序文件"; disabled?: boolean };
  workingDir?: Choice;
  toolbar?: (folder: string) => ReactNode;
  actions?: (entry: Entry) => ReactNode;
  recommended?: (path: string) => boolean;
};

const pageSize = 100;
const order = new Intl.Collator("zh-CN", { numeric: true });
const basename = (path: string) => path.slice(path.lastIndexOf("/") + 1);

// Older servers supply file paths only. Inferred parents are navigable but
// never offered as working directories without a registered directory entry.
function indexPaths(entries: Entry[]) {
  const registered = new Map(entries.map(entry => [entry.path, entry]));
  const paths = new Map(registered);
  const children = new Map<string, Entry[]>();
  for (const entry of paths.values()) {
    const slash = entry.path.lastIndexOf("/");
    const parent = slash < 0 ? "." : entry.path.slice(0, slash);
    if (parent !== "." && !paths.has(parent)) paths.set(parent, { path: parent, type: "directory" });
    if (!children.has(parent)) children.set(parent, []);
    children.get(parent)!.push(entry);
  }
  return { registered, paths, children };
}

export function ManifestTree({ entries, search = "", clearSearch, file, workingDir, recommended, toolbar, actions }: Props) {
  const [folder, setFolder] = useState(".");
  const [page, setPage] = useState({ term: "", offset: 0 });
  const nav = useRef<HTMLElement>(null);
  const { registered, paths, children } = useMemo(() => indexPaths(entries), [entries]);
  const current = paths.get(folder)?.type === "directory" ? folder : ".";
  const crumbs = current === "." ? [] : current.split("/");
  const term = search.trim().toLowerCase();
  const foldersOnly = !!workingDir && !file;
  const rows = useMemo(() => {
    const source = term ? Array.from(paths.values()) : children.get(current) ?? [];
    const matches = source.filter(e => (!foldersOnly || e.type === "directory") &&
      (!term || e.path.toLowerCase().includes(term)));
    const rank = (e: Entry) => e.type === "directory" ? 0 : recommended?.(e.path) ? 1 : 2;
    const name = (e: Entry) => term ? e.path : basename(e.path);
    return matches.sort((a, b) => rank(a) - rank(b) || order.compare(name(a), name(b)));
  }, [children, paths, current, term, foldersOnly, recommended]);
  const start = page.term === term && page.offset < rows.length ? page.offset : 0;
  const visible = rows.slice(start, start + pageSize);
  const picker = !!file?.label || !!workingDir;
  const action = file?.label === "Compose 文件" ? "选择 Compose 文件 " : file?.label ? "选择程序文件 " : "";

  function open(path: string) {
    setFolder(path);
    setPage({ term: "", offset: 0 });
    clearSearch?.();
    nav.current?.focus();
  }

  function assign(path: string) {
    if (!workingDir || path !== "." && !registered.has(path)) return null;
    const selected = workingDir.value === path;
    return <button type="button" className="path-assign" aria-label={"设为工作目录 " + path}
      aria-pressed={selected} onClick={() => workingDir.select(path)}>
      {selected ? "工作目录" : "设为工作目录"}
    </button>;
  }

  function options(type: string, selected?: string) {
    const choices = new Set<string>();
    if (type === "directory") choices.add(".");
    if (selected && registered.get(selected)?.type === type) choices.add(selected);
    for (const e of visible) if (e.type === type && registered.has(e.path)) choices.add(e.path);
    return Array.from(choices, path => <option key={path}>{path}</option>);
  }

  return <>
    {toolbar?.(current)}
    <div className={"path-browser" + (picker ? " wide path-picker" : "")}>
      <div className="path-header">
        <nav aria-label="目录路径" tabIndex={-1} ref={nav}>
          {["根目录", ...crumbs].map((name, i) => <Fragment key={i}>
            {i > 0 && <Icon name="chevron-right" size={14} />}
            {i === crumbs.length && !term ? <strong aria-current="location">{name}</strong> :
              <button type="button" onClick={() => open(i ? crumbs.slice(0, i).join("/") : ".")}>{name}</button>}
          </Fragment>)}
          {term && <span>全局搜索 · {rows.length} 项</span>}
        </nav>
        {!term && (workingDir ? assign(current) : <small>{rows.length} 项</small>)}
      </div>
      <ul className="file-paths" key={JSON.stringify([current, term, start])} aria-label={term ? "相对路径搜索结果" : "当前目录"}>
        {visible.map(e => {
          const directory = e.type === "directory";
          const label = <>{directory ? <Folder size={16} aria-hidden /> : <Icon name="file-text" size={15} />}
            <code>{term ? e.path : basename(e.path)}</code></>;
          return <li key={e.path}>
            {directory ? <>
              <button type="button" className="path-name" title={e.path} aria-label={"展开目录 " + e.path}
                onClick={() => open(e.path)}>{label}<Icon name="chevron-right" size={14} /></button>
              {assign(e.path)}
            </> : file ? <button type="button" className="path-name" disabled={file.disabled} title={e.path}
              aria-label={action + e.path}
              aria-pressed={file.value === e.path} onClick={() => file.select(e.path)}>
              {label}{recommended?.(e.path) && <small>推荐</small>}
              {file.value === e.path && <Icon name="check" size={15} />}
            </button> : <div className="path-name" title={e.path}>
              {label}{e.sha256 && <small title={e.sha256}>{e.sha256.slice(0, 12)}</small>}
              {e.size != null && <small>{formatSize(e.size)}</small>}
            </div>}
            {actions?.(e)}
          </li>;
        })}
        {!rows.length && <li className="muted">{term ? "没有匹配的路径" : foldersOnly ? "无可选子目录" : "空目录"}</li>}
      </ul>
      {rows.length > pageSize && <div className="path-pages">
        <button type="button" disabled={!start} onClick={() => setPage({ term, offset: start - pageSize })}>上一页</button>
        <span>{start + 1}–{start + visible.length} / {rows.length}</span>
        <button type="button" disabled={start + pageSize >= rows.length} onClick={() => setPage({ term, offset: start + pageSize })}>下一页</button>
      </div>}
    </div>
    {file?.label && <label className={"field" + (workingDir ? "" : " wide")}>{file.label}
      <select required value={file.value} onChange={e => file.select(e.target.value)}>
        <option value="">选择文件</option>{options("file", file.value)}
      </select>
    </label>}
    {workingDir && <label className="field">工作目录<select value={workingDir.value} onChange={e => workingDir.select(e.target.value)}>
      {options("directory", workingDir.value)}
    </select></label>}
  </>;
}
