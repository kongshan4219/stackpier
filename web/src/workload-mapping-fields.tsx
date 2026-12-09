import { useState } from "react";
import type { DataMappings } from "./types";
import { mappingKindLabels } from "./ui";

const kinds = ["file", "directory"] as const;

export function DirectoryMirrorWarning() {
  return <p className="workloads-mirror-warning">下次部署将删除此目标目录中本地没有的内容。</p>;
}

export function MappingFields({ mappings }: { mappings?: DataMappings }) {
  const [directories, setDirectories] = useState(mappings?.directory?.join("\n") ?? "");
  return <fieldset className="workloads-mappings workloads-wide">
    <legend>数据映射（可选）</legend>
    <p className="muted">每行填写一条「后端源路径:远端目标路径」。源路径可相对后端可执行文件目录，目标路径相对工作负载目录。路径使用 / 分隔。</p>
    <label className="field"><span>文件映射</span>
      <textarea className="mono" name="mapping_file" rows={2} spellCheck={false} placeholder="config/app.ini:conf/app.ini"
        defaultValue={mappings?.file?.join("\n")} />
    </label>
    <label className="field"><span>目录映射</span>
      <textarea className="mono" name="mapping_directory" rows={2} spellCheck={false} placeholder="assets:public/assets"
        value={directories} onChange={(event) => setDirectories(event.target.value)} />
    </label>
    {directories.length > 0 && <DirectoryMirrorWarning />}
  </fieldset>;
}

export function readMappings(fields: FormData): DataMappings {
  const mappings: DataMappings = {};
  for (const kind of kinds) {
    const entries = String(fields.get(`mapping_${kind}`) ?? "").split(/\r?\n/);
    for (const [index, entry] of entries.entries()) {
      if (!entry) continue;
      const [source, target, extra] = entry.split(":");
      const label = `${mappingKindLabels[kind]}映射第 ${index + 1} 行`;
      if (!source || !target || extra !== undefined) throw new Error(`${label}须用一个冒号分隔源路径和目标路径。`);
      if (target.startsWith("/")) throw new Error(`${label}的目标须为相对工作负载目录的路径。`);
      if (/[\\\p{Cc}]/u.test(entry)) throw new Error(`${label}含有反斜杠或控制字符。`);
      const segments = [...source.replace(/^\//, "").split("/"), ...target.split("/")];
      if (segments.some((segment) => !segment || segment === "." || segment === "..")) {
        throw new Error(`${label}的路径不能含有空路径段、. 或 ..。`);
      }
      (mappings[kind] ??= []).push(entry);
    }
  }
  return mappings;
}

export function MappingDetail({ mappings }: { mappings?: DataMappings }) {
  const rows = kinds.flatMap((kind) => (mappings?.[kind] ?? []).map((entry) => {
    const [source, target] = entry.split(":");
    return <tr key={`${kind}:${entry}`}><td>{mappingKindLabels[kind]}</td><td className="mono">{source}</td><td className="mono">{target}</td></tr>;
  }));
  return <section className="panel workloads-mapping-detail">
    <h3>数据映射</h3>
    {rows.length ? <div className="table-scroll"><table className="data-table">
      <thead><tr><th scope="col">类型</th><th scope="col">后端源路径</th><th scope="col">远端目标（相对工作负载目录）</th></tr></thead>
      <tbody>{rows}</tbody>
    </table></div> : <p className="muted">未配置数据映射</p>}
  </section>;
}
