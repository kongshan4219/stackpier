import { useCallback, useEffect, useRef, useSyncExternalStore, useState } from "react";
import { ApiError } from "./api";
import type { Api } from "./api";
import { useQuery } from "./query";
import type { Server, Volume } from "./types";
import { Badge, Empty, ErrorNotice, formatDate, Icon } from "./ui";
import "./volumes.css";

type VolumeServer = Pick<Server, "id" | "name" | "host">;
type VolumeAction = { kind: "refresh" } | { kind: "delete"; volume: Volume };
type Pending = VolumeAction["kind"];
type Operation = { revision: number; pending?: Pending; message?: string; error?: unknown };
const idle: Operation = { revision: 0 };
const volumeStates = { in_use: "使用中", unused: "未使用", absent: "已不存在", unknown: "待核实" };
const receiptLabels: Record<string, string> = {
  deleted: "已删除", absent: "现场确认已不存在", in_use: "仍有占用", unknown: "未能核实", failed: "删除失败",
};

function createOperations() {
  const operations = new Map<string, Operation>();
  const listeners = new Set<() => void>();
  return {
    get: (serverId: string) => operations.get(serverId) ?? idle,
    set(serverId: string, operation: Operation) {
      operations.set(serverId, operation);
      listeners.forEach((listener) => listener());
    },
    subscribe(listener: () => void) {
      listeners.add(listener);
      return () => { listeners.delete(listener); };
    },
  };
}

// Keep submissions and their receipts associated with the server across navigation.
const sessionOperations = new WeakMap<Api, ReturnType<typeof createOperations>>();

function operationsFor(api: Api) {
  let operations = sessionOperations.get(api);
  if (!operations) {
    operations = createOperations();
    sessionOperations.set(api, operations);
  }
  return operations;
}

function selectVolumeServer({ id, name, host }: Server): VolumeServer {
  return { id, name, host };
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
          <label htmlFor="volume-server">服务器</label>
          <select id="volume-server" value={selected?.id ?? ""} onChange={(event) => { location.hash = "#/volumes/" + encodeURIComponent(event.target.value); }}>
            {!selected && <option value="" disabled>请选择服务器</option>}
            {servers.data.map((item) => <option value={item.id} key={item.id}>{item.name} · {item.host}</option>)}
          </select>
        </div>
        {selected && <a className="text-link" href={"#/servers/" + encodeURIComponent(selected.id)}>服务器详情 <Icon name="arrow-right" size={15} /></a>}
      </div>
      {selected ? <VolumeInventory key={selected.id} api={api} server={selected} refresh={refresh} readOnly={readOnly || !!servers.error} /> : <div className="panel"><Empty title="找不到所选服务器" /></div>}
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

export function VolumeInventory({ api, server, refresh, readOnly, linked }: {
  api: Api;
  server: VolumeServer;
  refresh: number;
  readOnly: boolean;
  linked?: boolean;
}) {
  const path = "/servers/" + encodeURIComponent(server.id) + "/docker-volumes";
  const operations = operationsFor(api);
  const getOperation = useCallback(() => operations.get(server.id), [operations, server.id]);
  const operation = useSyncExternalStore(operations.subscribe, getOperation);
  const { revision, pending } = operation;
  const [candidate, setCandidate] = useState<Volume>();
  const read = useCallback(async (signal: AbortSignal) => {
    const { data } = await api<Volume[]>(path, { signal: AbortSignal.any([signal, AbortSignal.timeout(15_000)]) });
    return { items: data, revision };
  }, [api, path, revision]);
  const inventory = useQuery(read, refresh);
  const busy = !!pending || inventory.loading || (inventory.data !== undefined && inventory.data.revision !== revision);
  const volumes = inventory.data?.items;

  async function operate(action: VolumeAction) {
    const { kind } = action;
    const current = operations.get(server.id);
    if (readOnly || current.pending || inventory.loading || current.revision !== revision) return;
    setCandidate(undefined);
    operations.set(server.id, { revision, pending: kind });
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
        operations.set(server.id, { ...finished, message: volume.name + " · " + receiptLabels[result] });
      } else {
        await api<Volume[]>(path + "/refresh", { method: "POST", signal });
        operations.set(server.id, { ...finished, message: "卷清单已刷新。" });
      }
    } catch (error) {
      const failure = signal.aborted ? new Error("请求超时。") : error;
      operations.set(server.id, { ...finished, message: operationError(failure, kind), error: failure });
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
      <div><h2>卷清单</h2><p>StackPier 工作负载使用过的 Docker 卷</p></div>
      <div className="volumes-actions">
        {linked && <a className="text-link" href={"#/volumes/" + encodeURIComponent(server.id)}>打开卷管理<Icon name="arrow-right" size={15} /></a>}
        {!readOnly && <button type="button" className="button" disabled={busy} onClick={() => void operate({ kind: "refresh" })}><Icon name="refresh" size={15} />刷新卷清单</button>}
      </div>
    </header>
    {pending && <p className="volumes-message muted" role="status">{pending === "refresh" ? "正在盘点远端 Docker 卷…" : "正在核实占用并删除卷…"}</p>}
    {operation.message && <p className="volumes-message" role="status">{operation.message}</p>}
    {operation.error != null && <div className="volumes-message"><ErrorNotice error={operation.error} /></div>}
    {inventory.error != null && <div className="volumes-message"><ErrorNotice error={inventory.error} /><button type="button" className="button" onClick={inventory.reload}>重新读取本地清单</button></div>}
    {inventory.loading && !volumes && <p role="status" className="volumes-message muted">正在读取卷清单…</p>}
    {volumes && (volumes.length > 0 ? <div className="table-scroll volumes-table" tabIndex={0} role="region" aria-label="卷记录">
      <table className="data-table">
        <thead><tr><th scope="col">卷名</th><th scope="col">状态</th><th scope="col">挂载</th><th scope="col">最近核实</th><th scope="col">最近删除回执</th>{!readOnly && <th scope="col">操作</th>}</tr></thead>
        <tbody>{volumes.map((volume) => {
          const state = Object.hasOwn(volumeStates, volume.state) ? volume.state as keyof typeof volumeStates : "unknown";
          return <tr key={volume.id}>
            <td><strong className="mono">{volume.name}</strong><small>{volume.external ? "外部卷" : volume.managed ? "受管卷" : "已观察卷"}</small></td>
            <td><Badge value={state} label={volumeStates[state]} /></td>
            <td><VolumeMounts volume={volume} /></td>
            <td>{formatDate(volume.last_checked_at)}</td>
            <td>{volume.last_delete_result ? <><span>{receiptLabels[volume.last_delete_result] ?? volume.last_delete_result}</span><small>{formatDate(volume.last_delete_at)}</small></> : "—"}</td>
            {!readOnly && <td>{canDelete(volume) ? <button type="button" className="button danger" disabled={busy || !!inventory.error} aria-label={"删除卷 " + volume.name} onClick={() => setCandidate(volume)}>删除</button> : "—"}</td>}
          </tr>;
        })}</tbody>
      </table>
    </div> : <Empty title="暂无 Docker 卷记录" description="已部署的 Compose 工作负载使用的卷会出现在这里。" />)}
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
  const dialog = useRef<HTMLDialogElement>(null);
  useEffect(() => {
    const element = dialog.current;
    element?.showModal();
    return () => element?.close();
  }, []);
  return <dialog className="modal volumes-dialog" ref={dialog} aria-labelledby="delete-volume-title" onCancel={(event) => { event.preventDefault(); onCancel(); }}>
    <h2 id="delete-volume-title">删除 Docker 卷</h2>
    <dl>
      <dt>服务器</dt><dd>{server.name} · {server.host}</dd>
      <dt>卷名</dt><dd><code>{volume.name}</code></dd>
      <dt>Docker Engine</dt><dd><code>{volume.engine_id} · {volume.endpoint}</code></dd>
    </dl>
    <p>后端会在删除前复查卷是否仍被引用。删除成功后，卷内数据无法恢复。</p>
    <div className="dialog-actions">
      <button type="button" className="button" autoFocus onClick={onCancel}>取消</button>
      <button type="button" className="button danger" disabled={blocked} onClick={onConfirm}>确认删除</button>
    </div>
  </dialog>;
}
