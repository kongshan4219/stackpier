import { useCallback, useState } from "react";
import { ApiError } from "./api";
import type { Api } from "./api";
import { useQuery } from "./query";
import { useResourceOperation } from "./resource-operation";
import type { Server, Volume } from "./types";
import { Badge, Empty, ErrorNotice, formatDate, Icon, SearchField, useModal } from "./ui";
import "./volumes.css";

type VolumeServer = Pick<Server, "id" | "name" | "host" | "deletion">;
type VolumeAction = { kind: "refresh" } | { kind: "delete"; volume: Volume };
type Pending = VolumeAction["kind"];
const volumeStates = { in_use: "使用中", unused: "未使用", absent: "已不存在", unknown: "待核实" };
const receiptLabels: Record<string, string> = {
  deleted: "已删除", absent: "现场确认已不存在", in_use: "仍有占用", unknown: "未能核实", failed: "删除失败",
};

function selectVolumeServer({ id, name, host, deletion }: Server): VolumeServer {
  return { id, name, host, deletion };
}

export function VolumesPage({ api, selectedId, refresh, readOnly }: {
  api: Api;
  selectedId?: string;
  refresh: number;
  readOnly: boolean;
}) {
  const read = useCallback(async (signal: AbortSignal) => {
    const { data } = await api<Server[]>("/servers", { signal });
    return data.map(selectVolumeServer);
  }, [api]);
  const servers = useQuery(read, refresh);
  const selected = selectedId ? servers.data?.find((item) => item.id === selectedId) : servers.data?.[0];

  if (!servers.data && servers.loading) return <p role="status" className="muted">正在读取服务器…</p>;
  return <div className="volumes-page">
    <ErrorNotice error={servers.error} />
    {servers.data?.length ? <>
      <div className="volumes-toolbar">
        <div className="field">
          <label htmlFor="volume-server"><Icon name="server" size={17} />服务器</label>
          <select id="volume-server" value={selected?.id ?? ""} onChange={(event) => { location.hash = "#/volumes/" + encodeURIComponent(event.target.value); }}>
            {!selected && <option value="" disabled>请选择服务器</option>}
            {servers.data.map((item) => <option value={item.id} key={item.id}>{item.name} · {item.host}</option>)}
          </select>
        </div>
        {selected && <a className="text-link" href={"#/servers/" + encodeURIComponent(selected.id)}>服务器详情 <Icon name="arrow-right" size={15} /></a>}
      </div>
      {selected ? <StorageInventories key={selected.id} api={api} server={selected} refresh={refresh} readOnly={readOnly || !!servers.error || selected.deletion?.status === "running"} /> : <div className="panel"><Empty title="找不到所选服务器" /></div>}
    </> : servers.data && <div className="panel"><Empty title="暂无服务器"><a className="button" href="#/servers">打开服务器列表</a></Empty></div>}
  </div>;
}

function canDelete(volume: Volume) {
  return volume.state === "unused" && volume.managed && !volume.external;
}

function operationError(error: unknown, kind: Pending): string | undefined {
  const reason = error instanceof ApiError && error.details?.reason;
  if (reason === "workload_busy") return "该服务器有 Compose 部署或卸载任务在运行。请等任务结束后再核对卷状态。";
  if (reason === "server_offline") return "服务器离线，当前无法核实 Docker 卷。";
  if (reason === "volume_protected") return "后端判定该卷受保护。";
  if (kind === "delete") return "删除未获确认。请核对卷清单中的最新状态和删除回执，再决定是否重试。";
}

type InventoryProps = { api: Api; server: VolumeServer; refresh: number | string; readOnly: boolean; linked?: boolean };

export function StorageInventories(props: InventoryProps) {
  return <VolumeInventory {...props} />;
}

function VolumeInventory({ api, server, refresh, readOnly, linked }: InventoryProps) {
  const path = "/servers/" + encodeURIComponent(server.id) + "/docker-volumes";
  const operations = useResourceOperation(api, path);
  const { operation } = operations;
  const { revision, pending } = operation;
  const [candidate, setCandidate] = useState<Volume>();
  const read = useCallback(async (signal: AbortSignal) => {
    const { data } = await api<Volume[]>(path, { signal: AbortSignal.any([signal, AbortSignal.timeout(15_000)]) });
    return { items: data, revision };
  }, [api, path, revision]);
  const inventory = useQuery(read, refresh);
  const busy = !!pending || inventory.loading || (inventory.data !== undefined && inventory.data.revision !== revision);
  const volumes = inventory.data?.items;
  const [search, setSearch] = useState("");
  const term = search.trim().toLowerCase();
  const visible = volumes?.filter(volume => volume.name.toLowerCase().includes(term));

  async function operate(action: VolumeAction) {
    const { kind } = action;
    const current = operations.get();
    if (readOnly || current.pending || inventory.loading || current.revision !== revision) return;
    setCandidate(undefined);
    operations.set({ revision, pending: kind });
    const finished = { revision: revision + 1 };
    const signal = AbortSignal.timeout(130_000);
    try {
      if (action.kind === "delete") {
        const { volume } = action;
        const { data } = await api<Volume>(path + "/" + encodeURIComponent(volume.id), { method: "DELETE", signal });
        const result = data?.last_delete_result;
        if (data?.id !== volume.id || data.server_id !== server.id || data.state !== "absent" || (result !== "deleted" && result !== "absent")) {
          throw new Error("后端未返回明确的删除回执。");
        }
        operations.set({ ...finished, message: volume.name + " · " + receiptLabels[result] });
      } else {
        await api<Volume[]>(path + "/refresh", { method: "POST", signal });
        operations.set({ ...finished, message: "卷清单已刷新。" });
      }
    } catch (error) {
      const failure = signal.aborted ? new Error("请求超时。") : error;
      operations.set({ ...finished, message: operationError(failure, kind), error: failure });
    }
  }

  function confirmDelete() {
    if (!candidate || busy || inventory.error) return;
    const item = volumes?.find((volume) => volume.id === candidate.id);
    if (!item || !canDelete(item) || item.name !== candidate.name || item.engine_id !== candidate.engine_id || item.endpoint !== candidate.endpoint) {
      setCandidate(undefined);
      return;
    }
    void operate({ kind: "delete", volume: item });
  }

  return <section className="panel volumes-inventory" aria-label="Docker 卷清单">
    <header className="panel-header">
      <div><h2>Docker 卷清单 {visible && <span className="count">{visible.length}</span>}</h2><p>StackPier 工作负载使用过的 Docker 卷</p></div>
      <div className="volumes-actions">
        {!!volumes?.length && <SearchField label="搜索 Docker 卷" placeholder="搜索卷名" value={search} onChange={setSearch} />}
        {search && <button className="button ghost" onClick={() => setSearch("")}>重置筛选</button>}
        {linked && <a className="text-link" href={"#/volumes/" + encodeURIComponent(server.id)}>打开服务器存储<Icon name="arrow-right" size={15} /></a>}
        {!readOnly && <button type="button" className="button" disabled={busy} onClick={() => void operate({ kind: "refresh" })}><Icon name="refresh" size={15} />刷新卷清单</button>}
      </div>
    </header>
    {pending && <p className="volumes-message muted" role="status">{pending === "refresh" ? "正在盘点远端 Docker 卷…" : "正在核实占用并删除卷…"}</p>}
    {operation.message && <p className="volumes-message" role="status">{operation.message}</p>}
    {operation.error != null && <div className="volumes-message"><ErrorNotice error={operation.error} /></div>}
    {inventory.error != null && <div className="volumes-message"><ErrorNotice error={inventory.error} /><button type="button" className="button" onClick={inventory.reload}>重新读取本地清单</button></div>}
    {inventory.loading && !volumes && <p role="status" className="volumes-message muted">正在读取卷清单…</p>}
    {visible && (visible.length > 0 ? <div className="table-scroll volumes-table" tabIndex={0} role="region" aria-label="卷记录">
      <table className="data-table">
        <thead><tr><th scope="col">卷名</th><th scope="col">状态</th><th scope="col">挂载</th><th scope="col">最近核实</th><th scope="col">最近删除回执</th>{!readOnly && <th scope="col">操作</th>}</tr></thead>
        <tbody>{visible.map((volume) => {
          const state = Object.hasOwn(volumeStates, volume.state) ? volume.state as keyof typeof volumeStates : "unknown";
          return <tr key={volume.id}>
            <td><strong className="mono volume-name"><Icon name="database" size={16} />{volume.name}</strong><small>{volume.external ? "外部卷" : volume.managed ? "受管卷" : "已观察卷"}</small></td>
            <td><Badge value={state} label={volumeStates[state]} /></td>
            <td data-label="挂载"><VolumeMounts volume={volume} /></td>
            <td data-label="最近核实">{formatDate(volume.last_checked_at)}</td>
            <td data-label="最近删除回执">{volume.last_delete_result ? <><span>{receiptLabels[volume.last_delete_result] ?? volume.last_delete_result}</span><small>{formatDate(volume.last_delete_at)}</small></> : "—"}</td>
            {!readOnly && <td>{canDelete(volume) ? <button type="button" className="button danger" disabled={busy || !!inventory.error} aria-label={"删除卷 " + volume.name} onClick={() => setCandidate(volume)}>删除</button> : "—"}</td>}
          </tr>;
        })}</tbody>
      </table>
    </div> : volumes?.length ? <Empty title="没有匹配的卷" description="更换卷名或重置筛选。" /> : <Empty title="暂无 Docker 卷记录" description="已部署的 Compose 工作负载使用的卷会出现在这里。" />)}
    {candidate && <ConfirmVolumeDelete volume={candidate} server={server} blocked={busy || !!inventory.error} onCancel={() => setCandidate(undefined)} onConfirm={confirmDelete} />}
  </section>;
}

function VolumeMounts({ volume }: { volume: Volume }) {
  const mounts = volume.mounts ?? [];
  if (!mounts.length) return <span className="muted">—</span>;
  const current = mounts.filter((mount) => mount.current).length;
  return <details className="volumes-mounts">
    <summary>{current} 处当前{mounts.length > current && " · " + (mounts.length - current) + " 处历史"}</summary>
    <ul>{mounts.map((mount) => <li key={JSON.stringify([mount.workload_id, mount.container_id, mount.destination])}>
      <span>{mount.current ? "当前" : "历史"} · {mount.workload_name || mount.workload_slug || mount.project_name}{mount.read_only ? " · 只读" : ""}</span>
      <small className="mono">{mount.destination}</small>
    </li>)}</ul>
  </details>;
}

function ConfirmVolumeDelete({ volume, server, blocked, onCancel, onConfirm }: {
  volume: Volume;
  server: VolumeServer;
  blocked: boolean;
  onCancel: () => void;
  onConfirm: () => void;
}) {
  const dialog = useModal();
  return <dialog className="modal volumes-dialog" ref={dialog} aria-labelledby="delete-volume-title" onCancel={(event) => { event.preventDefault(); onCancel(); }}>
    <h2 id="delete-volume-title">删除 Docker 卷</h2>
    <div className="dialog-body">
      <dl>
        <dt>服务器</dt><dd>{server.name} · {server.host}</dd>
        <dt>卷名</dt><dd><code>{volume.name}</code></dd>
        <dt>Docker Engine</dt><dd><code>{volume.engine_id} · {volume.endpoint}</code></dd>
      </dl>
      <p>后端会在删除前复查卷是否仍被引用。删除成功后，卷内数据无法恢复。</p>
    </div>
    <div className="dialog-actions">
      <button type="button" className="button" autoFocus onClick={onCancel}>取消</button>
      <button type="button" className="button danger" disabled={blocked} onClick={onConfirm}>确认删除</button>
    </div>
  </dialog>;
}
