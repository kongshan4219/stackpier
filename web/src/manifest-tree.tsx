import { useState } from "react";
import { Folder, FolderOpen } from "lucide-react";
import { Icon } from "./ui";

type Props = {
  directories: string[];
  files: string[];
  search: string;
  recommended: (path: string) => boolean;
  file?: { label: string; value?: string; select: (path: string) => void };
  workingDir?: { value?: string; select: (path: string) => void };
};

// Only registered manifest entries can become choices. Expanding a directory
// is separate from assigning it as the systemd working directory.
export function ManifestTree({ directories, files, search, recommended, file, workingDir }: Props) {
  const [expanded, setExpanded] = useState<string[]>([]);
  const matches = (path: string) => path.toLowerCase().includes(search.toLowerCase());
  const shortName = (path: string) => search ? path : path.slice(path.lastIndexOf("/") + 1);

  function directoryChoice(path: string) {
    if (!workingDir) return null;
    const selected = path === workingDir.value;
    return <button type="button" className="manifest-assign" aria-label={"设为工作目录 " + path}
      aria-pressed={selected} onClick={() => workingDir.select(path)}>
      {selected ? <><Icon name="check" size={14} />工作目录</> : "设为工作目录"}
    </button>;
  }

  function fileRow(path: string) {
    if (!file) return null;
    return <li key={path}>
      <button type="button" className="manifest-file" aria-label={file.label + " " + path}
        aria-pressed={file.value === path} title={path} onClick={() => file.select(path)}>
        <Icon name="file-text" size={15} /><code>{shortName(path)}</code>
        {recommended(path) && <small>推荐</small>}
        {file.value === path && <Icon name="check" size={16} />}
      </button>
    </li>;
  }

  const folders = directories.filter(path => path !== ".");
  if (search) {
    const dirs = workingDir ? directories.filter(matches) : [];
    const results = file ? files.filter(matches) : [];
    return <div className="manifest-tree wide">
      <div className="manifest-header" role="status">{dirs.length + results.length ? "搜索结果" : "没有匹配的路径"}</div>
      <ul aria-label="相对路径搜索结果">
        {results.map(fileRow)}
        {dirs.map(path => <li key={path} className="manifest-row">
          <Folder size={15} aria-hidden="true" /><code>{path}</code>{directoryChoice(path)}
        </li>)}
      </ul>
    </div>;
  }

  const children = new Map<string, string[]>();
  for (const path of file ? [...folders, ...files] : folders) {
    const slash = path.lastIndexOf("/");
    const parent = slash < 0 ? "." : path.slice(0, slash);
    if (!children.has(parent)) children.set(parent, []);
    children.get(parent)!.push(path);
  }
  const dirs = new Set(folders);
  function branch(parent: string): React.ReactNode {
    return children.get(parent)?.map(path => {
      if (!dirs.has(path)) return fileRow(path);
      const open = expanded.includes(path);
      const Glyph = open ? FolderOpen : Folder;
      return <li key={path}>
        <div className="manifest-row">
          <button type="button" aria-expanded={open} aria-label={(open ? "收起目录 " : "展开目录 ") + path}
            title={path} onClick={() => setExpanded(open ? expanded.filter(p => p !== path) : [...expanded, path])}>
            <Icon name={open ? "chevron-down" : "chevron-right"} size={14} />
            <Glyph size={16} aria-hidden="true" /><code>{shortName(path)}</code>
          </button>
          {directoryChoice(path)}
        </div>
        {open && <ul>{branch(path) ?? <li className="muted">无可选子项</li>}</ul>}
      </li>;
    });
  }
  return <div className="manifest-tree wide">
    <div className="manifest-header"><span>项目根目录</span>{directoryChoice(".")}</div>
    <ul aria-label="项目目录树">{branch(".")}</ul>
  </div>;
}
