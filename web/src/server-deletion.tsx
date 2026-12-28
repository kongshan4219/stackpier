import { useNotify } from "./notifications";
import { useEffect, useRef, useState } from "react";
import { ApiError, jsonBody, type Api } from "./api";
import { Dialog } from "./projects";
import type { Deletion, Server } from "./types";
import { ErrorNotice, Icon } from "./ui";

type Preview = {
  name: string; host: string; port: number; delete_token?: string;
  workloads: { workload_id: string; name: string; slug: string; template_name: string; requires_uninstall: boolean; uninstalled: boolean; observed_state: string; deployed_version: number | null }[];
  template_names: string[]; active_tasks: string[]; blockers: { reason: string; message: string }[];
  data_to_delete: string[]; retained_resources: string[];
  backup_impact?: { retained_backups: number; plan_ids: string[]; claims: { operation_id: string; workload_id: string; reason: string }[] };
};

const observations: Record<string, string> = {
  running: "运行中", stopped: "已停止", enabled: "已启用", disabled: "已停用", failed: "失败", server_offline: "服务器离线",
};
const outcomes = {
  uninstalled: "已核实全部卸载，服务器记录已清除。",
  no_remote_work: "没有需卸载的实例，服务器记录已清除。",
  records_only: "仅清除了管理机记录，未执行远端卸载。",
};
type Receipt = { status: "succeeded"; result: keyof typeof outcomes };
const reasons: Record<string, string> = {
  identity_mismatch: "实例身份不一致", unverified_ownership: "无法核实资源归属", unit_identity: "单元归属不一致",
  unknown_instance_content: "实例目录存在未知内容", unknown_state: "状态目录存在未知内容", directory_referenced: "目录仍被占用",
  directory_references_unconfirmed: "目录占用情况待核实", mount_boundary: "目录存在挂载点", timer_running: "定时任务执行中",
  docker_unavailable: "Docker 不可用", unsafe_entry: "目录存在不安全条目", preview_stale: "现场已变化", permission_denied: "权限不足",
  stop_failed: "停止失败", down_failed: "Compose 卸载失败", release_unverified: "发布记录待核实", remove_unverified: "卸载待核实",
  host_key_mismatch: "SSH 主机指纹不一致",
  precheck_failed: "整机预检查未通过，尚未卸载任何实例。请检查连接、实例归属和目录占用。",
  uninstall_unverified: "卸载结果待核实，请排查故障后重新预览。",
  cleanup_failed: "管理机记录清理失败，已完成的卸载无需重复执行。",
  manager_restarted: "管理机重启导致操作中断，请重新预览核对剩余范围。",
  storage_error: "保存进度失败，请检查管理机存储。",
  not_started: "未开始", running: "正在卸载", uninstalled: "已卸载", failed: "失败", unknown: "待核实",
};
export function deletionSummary(p: Deletion) {
  const status = { running: "删除中", failed: "删除失败", interrupted: "删除中断" }[p.status];
  const phase = { precheck: "整机预检查", uninstall: "完全卸载", cleanup: "清除记录" }[p.phase];
  return status + " · " + phase + (p.total ? " · " + p.completed + "/" + p.total : "");
}

type Props = {
  api: Api; id: string; server?: Server; disabled: boolean; reload: () => void;
  setDeleting: (value: boolean) => void; setGone: (value: boolean) => void;
};

function saved(key: string, value?: string) {
  try {
    if (value === "") sessionStorage.removeItem(key);
    else if (value) sessionStorage.setItem(key, value);
    return sessionStorage.getItem(key) || "";
  } catch { return ""; }
}

export function DeletionPanel({ api, id, server, disabled, reload, setDeleting, setGone }: Props) {
  const path = "/servers/" + encodeURIComponent(id);
  const key = "stackpier.delete." + id;
  const [op, track] = useState(() => saved(key));
  const [progress, show] = useState<Deletion>();
  const [notice, inform] = useState("");
  const notify = useNotify();
  const [error, fail] = useState<unknown>();
  const deleteTrigger = useRef<HTMLButtonElement>(null);
  const [preview, review] = useState<Preview>();
  const [name, setName] = useState("");
  const [destroyed, declare] = useState(false);
  const [abandon, setAbandon] = useState(false);
  const claims = preview?.backup_impact?.claims ?? [];
  const unresolved = claims.length > 0 && (!destroyed || !abandon);
  const [pending, wait] = useState(false);
  const [attempt, retry] = useState(0);
  const [paused, pause] = useState(false);

  useEffect(() => {
    if (!op && server?.deletion?.status === "running") {
      const current = server.deletion.operation_id;
      saved(key, current);
      track(current);
    }
  }, [server?.deletion?.operation_id, server?.deletion?.status]);

  useEffect(() => {
    if (!op) return;
    const controller = new AbortController();
    const { signal } = controller;
    let timer: number;
    setDeleting(true);
    pause(false);
    function finish() {
      saved(key, "");
      track("");
      setDeleting(false);
    }
    async function poll() {
      try {
        const { data } = await api<Deletion | Receipt>("/server-deletions/" + encodeURIComponent(op), { signal });
        if (signal.aborted) return;
        if (data.status === "succeeded") {
          show(undefined);
          inform("");
          notify({ title: "服务器记录已清除", detail: outcomes[data.result], tone: data.result === "records_only" ? "amber" : "green", persistent: data.result === "records_only", onceKey: "server-delete:" + op });
          setGone(true);
          finish();
        } else {
          show(data);
          if (data.status === "running") timer = window.setTimeout(poll, 850);
          else { finish(); reload(); }
        }
      } catch (cause) {
        if (signal.aborted) return;
        if (cause instanceof ApiError && cause.status === 404) {
          try {
            const { data } = await api<Server[]>("/servers", { signal });
            if (signal.aborted) return;
            const current = data.find(s => s.id === id);
            show(current?.deletion);
            inform(current ? "未取得本次回执，原服务器记录仍在。" : "原服务器记录已不存在，无法取得本次回执。");
            if (current) reload();
            else setGone(true);
            finish();
            return;
          } catch { if (signal.aborted) return; }
        }
        inform("删除结果待核实，请重新查询。");
        pause(true);
      }
    }
    void poll();
    return () => { controller.abort(); clearTimeout(timer); };
  }, [api, id, op, attempt, notify]);

  async function confirm(submit: boolean) {
    if (pending || disabled || op) return;
    wait(true); fail(undefined); inform("");
    try {
      if (!submit) {
        setName(""); declare(false); setAbandon(false);
        review((await api<Preview>(path + "/delete-preview", { method: "POST" })).data);
      } else if (preview?.delete_token && name === preview.name && !unresolved) {
        const { data } = await api<{ operation_id: string }>(path, {
          method: "DELETE", ...jsonBody({ confirm_server_name: name, delete_token: preview.delete_token, confirm_original_server_destroyed: destroyed,
            ...(claims.length > 0 && { confirm_abandon_backups: true }) }),
        });
        saved(key, data.operation_id);
        show(undefined); setDeleting(true); track(data.operation_id); review(undefined);
      }
    } catch (cause) {
      fail(cause); review(undefined); reload();
    } finally { wait(false); }
  }

  const p = progress ?? server?.deletion;
  return <div className="servers-feedback server-removal">
    {server && !op && <button ref={deleteTrigger} className="button danger" disabled={disabled || pending} onClick={() => void confirm(false)}>
      <Icon name="trash" size={15} />彻底删除
    </button>}
    {p && <details open>
      <summary>{deletionSummary(p)}</summary>
      {p.reason && <p>{reasons[p.reason] ?? p.reason}</p>}
      {p.items.map(item => <p key={item.workload_id}><code>{item.workload_id}</code> · {reasons[item.result] ?? item.result}
        {item.reason && item.reason !== p.reason && " · " + (reasons[item.reason] ?? item.reason)}</p>)}
    </details>}
    {notice && <p role="status">{notice}</p>}
    {op && paused && <button className="button" onClick={() => { inform(""); retry(n => n + 1); }}>重新查询</button>}
    <ErrorNotice error={error} />
    {preview && <Dialog title="彻底删除服务器" trigger={deleteTrigger} close={() => review(undefined)} busy={pending}>
      <div className="dialog-body">
        <p><strong>{preview.name}</strong> · {preview.host}:{preview.port}</p>
        <p>以下为管理机记录，未连接目标机。共 {preview.workloads.length} 个工作负载。</p>
        {preview.workloads.map(w => <p key={w.workload_id}>{w.name}（{w.slug}） · {w.template_name} · {
          w.uninstalled ? "已卸载，仍有运行数据" : !w.requires_uninstall ? "草稿" : w.deployed_version ? "部署版 " + w.deployed_version + " · " + (observations[w.observed_state] ?? "状态未知") : "首次写入待核实"}</p>)}
        <p>将清除{preview.data_to_delete.join("、")}。此操作无法撤销。</p>
        <p>保留{preview.retained_resources.join("、")}。关联模板为{preview.template_names.join("、") || "无"}。</p>
        {preview.active_tasks.map(task => <p key={task}>活跃任务 {task}</p>)}
        {preview.backup_impact && <p>保留 {preview.backup_impact.retained_backups} 份历史备份。影响计划 {preview.backup_impact.plan_ids?.join("、") || "无"}。</p>}
        {claims.map(c => <p className="project-warning" key={c.operation_id}>请先核实实例 {c.workload_id} 的备份操作 {c.operation_id}。</p>)}
        {preview.blockers.map(b => <p role="alert" key={b.reason}>
          {b.message}
          {b.reason === "sync_targets_exist" && <> <a href="#/certificates/list">前往证书管理解除同步关系</a></>}
        </p>)}
        <label className="field">输入完整服务器名称以确认<input autoComplete="off" disabled={pending} value={name} onChange={e => setName(e.target.value)} /></label>
        <label className="servers-checkbox"><input type="checkbox" disabled={pending} checked={destroyed} onChange={e => { declare(e.target.checked); setAbandon(false); }} />原服务器已销毁，无法执行卸载</label>
        {destroyed && claims.length > 0 && <label className="servers-checkbox"><input type="checkbox" disabled={pending}
          checked={abandon} onChange={e => setAbandon(e.target.checked)} />确认放弃尚未取回或结果未知的备份，释放其占用</label>}
        <p>{destroyed ? "仅清除管理机记录，不连接原地址，不执行远端卸载。" : "先检查所有实例，再逐个完全卸载。遇到失败立即停止。"}</p>
      </div>
      <div className="dialog-actions">
        <button className="button" disabled={pending} onClick={() => review(undefined)}>取消</button>
        <button className="button danger" disabled={pending || !preview.delete_token || !!preview.blockers.length || name !== preview.name || unresolved}
          onClick={() => void confirm(true)}>确认彻底删除</button>
      </div>
    </Dialog>}
  </div>;
}
