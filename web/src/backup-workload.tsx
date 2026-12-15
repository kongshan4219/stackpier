import { useState } from "react";
import type { Api } from "./api";
import { BackupAction, backupRoute, describe, plainRisk, type BackupProps } from "./backup-common";
import { Dialog } from "./projects";
import type { Assignment } from "./backup-plan-editor";
import type { BackupRecord } from "./backup-records";
import { useResource } from "./resources";
import { Badge, ErrorNotice, formatDate, formatSize } from "./ui";

type Method = {
  id: string; name: string; description?: string; kind: string; entry?: string; run_as: string;
  requires_running: boolean; container_access: boolean; env_names?: string[]; dependencies?: string[];
  sources?: string[]; format_id: string; format_version: number; outputs?: { path: string; type: string }[];
  max_bytes?: number; timeout_sec?: number; digest?: string;
};
type Definition = {
  enabled: boolean; valid: boolean; version: number; digest: string; revision: number; reason?: string;
  methods: Method[]; restore_profiles?: { id: string; format_id: string; format_version: number; target: string; compatibility: string }[];
};
type Options = { deployed_version?: number; deployed_revision?: number; methods?: Method[]; last_saved_at?: string; last_verified_at?: string; reason?: string; plans?: string[] };

function MethodDetails({ method: m }: { method: Method }) {
  return <div className="project-progress">
    <strong>{m.name} · {m.format_id} v{m.format_version}</strong>
    {m.description && <p>{m.description}</p>}
    <p>执行用户 {m.run_as || "未声明"} · {m.container_access ? "允许访问容器" : "不访问容器"} · {m.requires_running ? "要求运行中" : "无需运行"}</p>
    {!!m.env_names?.length && <p>授权变量名　{m.env_names.join("、")}</p>}
    {m.entry && <p>程序　<code>{m.entry}</code></p>}
    {!!m.dependencies?.length && <p>依赖　{m.dependencies.join("、")}</p>}
    {!!m.sources?.length && <p>采集　{m.sources.join("、")}</p>}
    {!!m.outputs?.length && <p>输出　{m.outputs.map(o => o.path).join("、")}</p>}
    {m.max_bytes && <small>单项上限 {formatSize(m.max_bytes)} · 导出超时 {m.timeout_sec} 秒</small>}
    {m.digest && <code className="muted">{m.digest}</code>}
  </div>;
}

export function DefinitionDialog({ api, refresh, selectedId, version, readOnly, close }: BackupProps & { version: number; close: () => void }) {
  const base = "/project-templates/" + encodeURIComponent(selectedId!);
  const query = useResource<Definition>(api, base + "/versions/" + version + "/backup-definition", refresh);
  const d = query.result?.data;
  const body = { version, digest: d?.digest, revision: d?.revision };
  return <Dialog sheet title="备份定义" busy={false} close={close}>
    <div className="dialog-body backup-stack">
      <p>登记版本 {version} · <code>stackpier-backup.json</code></p>
      <ErrorNotice error={query.error?.cause} />
      {query.pending && <p role="status">正在读取定义…</p>}
      {d && <>
        <div className="resources-actions"><Badge value={d.enabled ? "enabled" : "disabled"} /><span>修订 {d.revision}</span></div>
        {!d.valid && <p className="project-warning">请在模板中补齐备份定义并登记新版本。{describe(d.reason)}</p>}
        {d.methods?.map(m => <MethodDetails key={m.id} method={m} />)}
        {!!d.restore_profiles?.length && <h3>恢复方式</h3>}
        {d.restore_profiles?.map(p => <p key={p.id}>{p.id} · {p.format_id} v{p.format_version} → <code>{p.target}</code> · {p.compatibility}</p>)}
        {d.valid && !d.enabled && <BackupAction api={api} label="启用定义" confirm="确认启用" path={base + "/backup-definition/enable"}
          previewPath={base + "/backup-definition/preview"} previewBody={body} body={body} disabled={readOnly || query.pending || !!query.error} primary done={query.reload}>
          <p>请核对受信任程序、执行用户及读取范围。启用后仍须分别授权实例，不会立即执行备份。</p>
          <p className="project-warning">启用后禁止手动回滚到不支持业务备份的版本。</p>
        </BackupAction>}
      </>}
    </div>
  </Dialog>;
}

export function MethodPicker({ api, id, selected, change }: {
  api: Api; id: string; selected: string; change: (method: string) => void;
}) {
  const query = useResource<Options>(api, "/workloads/" + encodeURIComponent(id) + "/backup-options", 0);
  const data = query.result?.data;
  const methods = data?.methods ?? [];
  const current = methods.find(m => m.id === selected);
  return <>
    <ErrorNotice error={query.error?.cause} />
    {query.pending && <p role="status">正在核对已部署版本…</p>}
    {data && <>
      <p>已部署版本 {data.deployed_version ?? "—"} · 发布修订 {data.deployed_revision ?? "—"}</p>
      {data.reason && <p className="project-warning">{describe(data.reason)}</p>}
      {!methods.length ? <p>暂无可用方法。请核实发布记录，并在项目模板的版本历史中启用备份定义。</p> :
        <label className="field">备份方法<select required value={selected} onChange={e => change(e.target.value)}>
          <option value="">选择方法</option>
          {methods.map(m => <option key={m.id} value={m.id}>{m.name} · {m.format_id} v{m.format_version}</option>)}
        </select></label>}
      {current && <MethodDetails method={current} />}
      {selected && !current && <p className="project-warning">原备份方法已不可用，请重新选择。</p>}
    </>}
  </>;
}

export function ContentPicker({ mode, change }: { mode: string; change: (mode: string) => void }) {
  return <label className="field">备份内容<select value={mode} onChange={e => change(e.target.value)}>
    <option value="data">业务数据</option><option value="disaster">完整灾备包（含部署配置）</option>
  </select></label>;
}

function WorkloadRecords({ api, id }: { api: Api; id: string }) {
  const list = useResource<BackupRecord[]>(api, "/workload-backups?workload_id=" + encodeURIComponent(id) + "&limit=10&offset=0", 0);
  return <div className="backup-stack backup-section">
    <strong>本实例最近十份备份</strong>
    <ErrorNotice error={list.error?.cause} />
    {list.result?.data?.length === 0 && <p className="muted">暂无已保存备份。</p>}
    {list.result?.data?.map(r => <div key={r.id} className="resources-actions">
      <a href={backupRoute("records", r.id)}>{formatDate(r.saved_at)} · {r.method_id}</a><Badge value={r.status} />
    </div>)}
  </div>;
}

export function BackupDialog({ api, id, close, join }: { api: Api; id: string; close: () => void; join: (value: Assignment) => void }) {
  const base = "/workloads/" + encodeURIComponent(id);
  const options = useResource<Options>(api, base + "/backup-options", 0);
  const [method, choose] = useState("");
  const [mode, setMode] = useState("data");
  const data = options.result?.data;
  const methods = data?.methods ?? [];
  const current = methods.find(m => m.id === method) ?? methods[0];
  const body = { method_id: current?.id, content_mode: mode };
  return <Dialog sheet title="工作负载备份" busy={false} close={close}>
    <div className="dialog-body backup-stack">
      <ErrorNotice error={options.error?.cause} />
      {options.pending && <p role="status">正在核对已部署版本…</p>}
      {data && <>
        <p>已部署版本 {data.deployed_version ?? "—"} · 发布修订 {data.deployed_revision ?? "—"}</p>
        <p className="muted">最近保存 {formatDate(data.last_saved_at)} · 最近演练 {formatDate(data.last_verified_at)}</p>
        {!!data.plans?.length && <div className="resources-actions">{data.plans.map(id => <a key={id} href={backupRoute("plans", id)}>计划 {id}</a>)}</div>}
        {!current || data.reason ? <p className="project-warning">{describe(data.reason)}。请核实发布记录与模板备份定义。</p> : <>
          <label className="field">备份方法<select value={current.id} onChange={e => choose(e.target.value)}>
            {methods.map(m => <option key={m.id} value={m.id}>{m.name}</option>)}
          </select></label>
          <MethodDetails method={current} />
          <ContentPicker mode={mode} change={setMode} />
          <BackupAction api={api} primary label="立即备份" confirm="确认备份" path={base + "/backups"}
            previewPath={base + "/backup-preview"} previewBody={body} body={body} done={r => { location.hash = backupRoute("batches", r.batch_id || r.id); }}>
            <p className="project-warning">{plainRisk}</p>
          </BackupAction>
          <button className="button" onClick={() => join({ workload_id: id, method_id: current.id, content_mode: mode })}>加入计划</button>
        </>}
        <WorkloadRecords api={api} id={id} />
      </>}
    </div>
  </Dialog>;
}

export type BackupImpact = { retained_records?: number; original_version_dependencies?: number; affected_plans?: number; active_claims?: number; unretrieved?: number; pending_restores?: number };
export function BackupConsequences({ impact }: { impact?: BackupImpact }) {
  if (!impact) return null;
  return <div className="project-progress">
    <strong>备份影响</strong>
    <p>保留 {impact.retained_records ?? 0} 份历史备份 · 影响 {impact.affected_plans ?? 0} 个计划</p>
    <p>活动占用 {impact.active_claims ?? 0} 项 · 尚未取回 {impact.unretrieved ?? 0} 项</p>
    {!!impact.pending_restores && <p className="project-warning">{impact.pending_restores} 个恢复任务或草稿仍引用模板版本。</p>}
    {!!impact.original_version_dependencies && <p className="project-warning">{impact.original_version_dependencies} 份备份依赖原模板版本，请先核实恢复路径。</p>}
  </div>;
}
