import { useCallback, useEffect, useRef, useState } from "react";
import { jsonBody } from "./api";
import type { Api } from "./api";
import { useQuery } from "./query";
import { useResourceOperation } from "./resource-operation";
import type { MappingTarget, Server } from "./types";
import { Badge, Empty, ErrorNotice, formatDate, Icon, mappingDeleteResultLabels, mappingKindLabels } from "./ui";
import "./mapping-targets.css";

type Candidate = { target: MappingTarget; action: "remote" | "record" };
type TargetServer = Pick<Server, "id" | "name" | "host">;

function canDelete(target: MappingTarget, action: Candidate["action"]) {
  if (target.reference_state !== "unreferenced" && target.reference_state !== "detached") return false;
  if (action === "record") return true;
  return target.sync_state === "synced" && (target.kind === "file" || target.kind === "directory") &&
    target.last_delete_result !== "deleted" && target.last_delete_result !== "absent";
}

export function MappingTargetInventory({ api, server, refresh, readOnly }: {
  api: Api; server: TargetServer; refresh: number | string; readOnly: boolean;
}) {
  const path = `/servers/${encodeURIComponent(server.id)}/mapping-targets`;
  const operations = useResourceOperation(api, path);
  const { revision, pending, message, error } = operations.operation;
  const [candidate, setCandidate] = useState<Candidate>();
  const read = useCallback(async (signal: AbortSignal) => {
    const { data } = await api<MappingTarget[]>(path, { signal: AbortSignal.any([signal, AbortSignal.timeout(15_000)]) });
    return { targets: data, revision, refresh };
  }, [api, path, revision, refresh]);
  const inventory = useQuery(read, refresh);
  const targets = inventory.data?.targets;
  const busy = !!pending || inventory.loading || inventory.data?.revision !== revision || inventory.data?.refresh !== refresh;
  const blocked = busy || !!inventory.error || readOnly;

  async function confirm(confirmPath: string) {
    if (!candidate || blocked || operations.get() !== operations.operation) return;
    const { action, target } = candidate;
    const item = targets?.find((entry) => entry.id === target.id);
    setCandidate(undefined);
    if (!item || item.server_id !== server.id || item.target_path !== target.target_path || item.kind !== target.kind || !canDelete(item, action)) return;
    if (action === "remote" && confirmPath !== item.target_path) return;
    operations.set({ revision, pending: action });
    const endpoint = `${path}/${encodeURIComponent(item.id)}`;
    const options = { method: "DELETE", signal: AbortSignal.timeout(130_000) };
    try {
      let receipt: string;
      if (action === "remote") {
        const { data } = await api<MappingTarget>(endpoint, { ...options, ...jsonBody({ confirm_target_path: confirmPath }) });
        if (data?.id !== item.id || data.server_id !== server.id || data.target_path !== confirmPath ||
          (data.last_delete_result !== "deleted" && data.last_delete_result !== "absent")) {
          throw new Error("远端删除回执不完整。");
        }
        receipt = mappingDeleteResultLabels[data.last_delete_result] ?? data.last_delete_result;
      } else {
        const { data } = await api<{ deleted: boolean }>(endpoint + "/record", options);
        if (data?.deleted !== true) throw new Error("后端未确认历史记录已删除。");
        receipt = "本地历史记录已删除";
      }
      operations.set({ revision: revision + 1, message: `${item.target_path} · ${receipt}` });
    } catch (failure) {
      operations.set({ revision: revision + 1, error: failure, message: `请核对 ${item.target_path} 的最新记录和回执时间。` });
    }
  }

  return <section className="panel" aria-label="工作负载映射目标">
    <header className="panel-header">
      <div><h2>工作负载映射目标</h2><p>当前服务器的配置引用与部署同步记录</p></div>
      <button type="button" className="button" disabled={busy && !inventory.error} onClick={inventory.reload}><Icon name="refresh" size={15} />读取本地清单</button>
    </header>
    {pending && <p className="volumes-message muted" role="status">{pending === "remote" ? "正在核实并删除远端内容…" : "正在删除本地历史记录…"}</p>}
    {message && <p className="volumes-message mapping-path" role="status">{message}</p>}
    {error != null && <div className="volumes-message"><ErrorNotice error={error} /></div>}
    {inventory.error != null && <div className="volumes-message"><ErrorNotice error={inventory.error} /></div>}
    {inventory.loading && !targets && <p className="volumes-message muted" role="status">正在读取映射目标…</p>}
    {targets && (targets.length ? <div className="table-scroll volumes-table" tabIndex={0} role="region" aria-label="映射目标记录">
      <table className="data-table"><thead><tr>
        <th scope="col">远端目标路径</th><th scope="col">引用状态</th><th scope="col">同步状态</th><th scope="col">最近删除回执</th>{!readOnly && <th scope="col">操作</th>}
      </tr></thead><tbody>{targets.map((target) => <tr key={target.id}>
        <td><strong className="mono">{target.target_path}</strong><small>{mappingKindLabels[target.kind]} · 首次登记 {formatDate(target.first_seen_at)}</small></td>
        <td><Badge value={target.reference_state} /><MappingReferences target={target} /></td>
        <td><Badge value={target.sync_state} label={target.sync_state === "unknown" ? "同步结果未知" : undefined} />
          {target.last_synced_at && <small>{formatDate(target.last_synced_at)}</small>}</td>
        <td>{target.last_delete_result ? <>{mappingDeleteResultLabels[target.last_delete_result] ?? target.last_delete_result}<small>{formatDate(target.last_delete_at)}</small></> : "—"}</td>
        {!readOnly && <td><div className="mapping-row-actions">
          {canDelete(target, "remote") && <button className="button danger" disabled={blocked} onClick={() => setCandidate({ action: "remote", target })}>删除远端内容</button>}
          {canDelete(target, "record") ? <button className="button" disabled={blocked} onClick={() => setCandidate({ action: "record", target })}>删除历史记录</button> : "—"}
        </div></td>}
      </tr>)}</tbody></table>
    </div> : <Empty title="暂无映射目标" description="在工作负载配置中添加文件或目录映射后，可在这里查看目标及其引用。" />)}
    {candidate && <ConfirmDelete candidate={candidate} server={server} blocked={blocked} onCancel={() => setCandidate(undefined)} onConfirm={confirm} />}
  </section>;
}

function MappingReferences({ target }: { target: MappingTarget }) {
  const refs = target.references ?? [];
  if (!refs.length) return null;
  return <details className="volumes-mounts"><summary>查看引用（{refs.length}）</summary>
    <ul>{refs.map((ref) => <li key={ref.workload_id}>
      {ref.active ? <a href={`#/workloads/${encodeURIComponent(ref.workload_id)}`}>{ref.workload_name || ref.workload_slug}</a> : ref.workload_name || ref.workload_slug}
      <small>{ref.active ? "当前引用" : ref.detached ? "已解除关联" : "历史引用"} · {formatDate(ref.updated_at)}</small>
      <small className="mono">{ref.raw_mapping}</small>
    </li>)}</ul>
  </details>;
}

function ConfirmDelete({ candidate: { target, action }, server, blocked, onConfirm, onCancel }: {
  candidate: Candidate; server: TargetServer; blocked: boolean; onConfirm: (path: string) => void; onCancel: () => void;
}) {
  const dialog = useRef<HTMLDialogElement>(null);
  const [confirmation, setConfirmation] = useState("");
  const remote = action === "remote";
  useEffect(() => {
    const element = dialog.current;
    element?.showModal();
    return () => element?.close();
  }, []);
  return <dialog ref={dialog} className="modal volumes-dialog" aria-labelledby="mapping-delete-title" onCancel={(event) => { event.preventDefault(); onCancel(); }}>
    <h2 id="mapping-delete-title">{remote ? "删除远端内容" : "删除本地历史记录"}</h2>
    <dl><dt>服务器</dt><dd>{server.name} · {server.host}</dd><dt>目标{mappingKindLabels[target.kind]}</dt><dd><code>{target.target_path}</code></dd></dl>
    {remote ? <>
      <p>{target.kind === "directory" ? "将递归删除该目录当前的全部内容，包括同步后新增的文件和子目录。" : "将删除该路径的远端文件。"}删除成功后保留本地历史。</p>
      <label className="field mapping-confirm">输入完整目标路径以确认<input className="mono" autoComplete="off" spellCheck={false} value={confirmation} onChange={(event) => setConfirmation(event.target.value)} /></label>
    </> : <p>仅清理本地映射历史，远端内容保留。清理后无法再通过这条记录删除远端内容。</p>}
    <div className="dialog-actions"><button type="button" className="button" autoFocus onClick={onCancel}>取消</button>
      <button type="button" className="button danger" disabled={blocked || (remote && confirmation !== target.target_path)} onClick={() => onConfirm(confirmation)}>{remote ? "确认删除远端内容" : "确认删除历史记录"}</button></div>
  </dialog>;
}
