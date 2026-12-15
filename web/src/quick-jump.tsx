import { useEffect, useState } from "react";
import type { Api } from "./api";
import type { Project } from "./projects";
import type { Server, Workload } from "./types";
import { Icon, useModal } from "./ui";

type Destination = { path: string; title: string; icon: string; note: string };
type Props = { api: Api; pages: Destination[]; close: () => void };

async function readDestinations(api: Api, signal: AbortSignal) {
  const results = await Promise.allSettled([
    api<Server[]>("/servers", { signal }).then(({ data }) => data.map(s => ({
      path: "servers/" + encodeURIComponent(s.id), title: s.name, note: s.host, icon: "server",
    }))),
    api<Workload[]>("/workloads", { signal }).then(({ data }) => data.map(w => ({
      path: "workloads/" + encodeURIComponent(w.id), title: w.name, note: w.slug, icon: "layers",
    }))),
    api<Project[]>("/project-templates", { signal }).then(({ data }) => data.map(t => ({
      path: "project-templates/" + encodeURIComponent(t.template_id ?? t.template_name), title: t.template_name, note: "项目模板", icon: "package",
    }))),
  ]);
  return {
    resources: results.flatMap(result => result.status === "fulfilled" ? result.value : []),
    incomplete: results.some(result => result.status === "rejected"),
  };
}

export function QuickJump({ api, pages, close }: Props) {
  const dialog = useModal();
  const [query, setQuery] = useState("");
  const [index, setIndex] = useState(0);
  const [data, setData] = useState<Awaited<ReturnType<typeof readDestinations>>>();
  const term = query.trim().toLowerCase();
  const results = term ? [...pages, ...data?.resources ?? []].filter(item =>
    [item.title, item.note, item.path.split("/")[0]].some(field => field.toLowerCase().includes(term))) : pages;

  useEffect(() => {
    const controller = new AbortController();
    void readDestinations(api, controller.signal).then(result => {
      if (!controller.signal.aborted) setData(result);
    });
    return () => controller.abort();
  }, [api]);

  useEffect(() => {
    document.getElementById("destination-" + index)?.scrollIntoView?.({ block: "nearest" });
  }, [index, term]);

  function go(item: Destination) {
    close();
    location.hash = "#/" + item.path;
  }

  return <dialog ref={dialog} className="modal quick-jump" aria-label="快速跳转" onCancel={close}
    onClick={event => { if (event.target === event.currentTarget) close(); }}>
    <div className="jump-input">
      <Icon name="search" size={20} />
      <input autoFocus role="combobox" aria-expanded="true" aria-controls="destinations" aria-autocomplete="list"
        aria-activedescendant={results[index] ? "destination-" + index : undefined} autoComplete="off"
        aria-label="搜索页面和资源" placeholder="搜索页面、服务器、工作负载和模板" value={query}
        onChange={event => { setQuery(event.target.value); setIndex(0); }}
        onKeyDown={event => {
          if (event.nativeEvent.isComposing || !results.length) return;
          if (event.key === "Enter") {
            // The dialog returns focus to its button. Don't activate it again.
            event.preventDefault();
            go(results[index]);
          }
          if (event.key === "ArrowUp" || event.key === "ArrowDown") {
            event.preventDefault();
            setIndex((index + (event.key === "ArrowDown" ? 1 : -1) + results.length) % results.length);
          }
        }} />
      <button className="icon-button" aria-label="关闭" onClick={close}><Icon name="x" /></button>
    </div>
    <ul id="destinations" role="listbox" aria-label="跳转结果">
      {results.map((item, i) => <li key={item.path} role="option" aria-selected={i === index} id={"destination-" + i}
        onMouseMove={() => setIndex(i)} onClick={() => go(item)}>
        <Icon name={item.icon} /><span>{item.title}</span><small>{item.note}</small>
      </li>)}
    </ul>
    <footer>{term && !data ? "正在读取资源…" : term && data?.incomplete ? "部分资源读取失败" :
      !results.length ? "没有匹配的页面或资源" : <><kbd>↑</kbd><kbd>↓</kbd> 选择　<kbd>Enter</kbd> 打开　<kbd>Esc</kbd> 关闭</>}</footer>
  </dialog>;
}
