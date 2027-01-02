import { useState } from "react";
import { BackupAction, Progress, backupRoute, describe, mutate, plainRisk, useOperation, utcTime, type BackupProps } from "./backup-common";
import { BackupAlerts, BatchSummary, PreviousBatch, useRecentBatches } from "./backup-batches";
import { PlanEditor, policyLabel, scheduleLabel, type Plan } from "./backup-plan-editor";
import { useNotify } from "./notifications";
import { ResourceTable, useResource } from "./resources";
import { Badge, Empty, ErrorNotice, Icon } from "./ui";

const plans = "/backup-plans";
const members = (p: Plan) => p.groups.flatMap(g => g.members);
// Go returns each occurrence in the plan timezone, including that date's offset.
const localTime = (value: string) => value.replace("T", " ").replace(/Z$/, "+00:00").replace(/([+-]\d\d:\d\d)$/, " $1");

function TriggerTimes({ plan }: { plan: Plan }) {
  return <>
    <p>未来三次触发时间 · {plan.schedule.timezone}{!plan.enabled && "（启用后生效）"}</p>
    <dl className="backup-stats">
      {plan.next_runs?.map(time => <div key={time}><dt>{utcTime(time)}</dt><dd>{localTime(time)}</dd></div>)}
    </dl>
    {!!plan.last_triggers?.length && <>
      <p>最近触发记录</p>
      <dl className="backup-scope">
        {plan.last_triggers.map(t => <div key={t.scheduled_at}>
          <dt>{t.batch_id ? <a href={backupRoute("batches", t.batch_id)}>{describe(t.trigger || t.status)}</a> : describe(t.status)}</dt>
          <dd>{t.from_at && t.from_at !== t.scheduled_at && utcTime(t.from_at) + " 至 "}{utcTime(t.scheduled_at)}</dd>
        </div>)}
      </dl>
    </>}
  </>;
}

function PlanSwitch({api,plan,disabled,reload}:{api:BackupProps["api"];plan:Plan;disabled:boolean;reload:()=>void}) {
  const [busy,wait]=useState(false);
  const notify=useNotify();
  const path=plans+"/"+encodeURIComponent(plan.id);
  async function disable() {
    if(busy||disabled)return;
    wait(true);
    try {
      await mutate(api,path+"/disable",{revision:plan.revision});
      notify({title:"已停用备份计划",detail:"正在执行的批次不受影响。",tone:"green"});
      reload();
    } catch(e) {
      notify({title:"停用失败",detail:e instanceof Error?e.message:"请刷新计划后重试。",tone:"red"});
      reload();
    } finally {wait(false);}
  }
  return plan.enabled ? <button type="button" role="switch" aria-checked="true" aria-label={"停用 "+plan.name} className="backup-plan-switch" disabled={disabled||busy} onClick={()=>void disable()}><span aria-hidden="true"/></button> :
    <BackupAction api={api} label={"启用 "+plan.name} confirm="确认启用" switchChecked={false} path={path+"/enable"} previewPath={path+"/preview"} previewBody={{action:"enable"}}
      body={{revision:plan.revision}} disabled={disabled||busy} done={()=>{notify({title:"已启用备份计划",tone:"green"});reload();}}>
      <p>核实成员范围、执行身份和存储位置，启用后按计划自动备份。</p><p className="project-warning">{plainRisk}</p>
    </BackupAction>;
}
export function Plans({ api, refresh, readOnly }: BackupProps) {
  const [filters, filter] = useState({ name: "", enabled: "", server: "", workload: "" });
  const [open, create] = useState(false);
  const query = useResource<Plan[]>(api, plans, refresh);
  const recent = useRecentBatches(api, refresh);
  const all = query.result?.data;
  const sources = (all ?? []).flatMap(members);
  const servers = [...new Map(sources.filter(m => m.source?.server_id).map(m => [m.source!.server_id, m.source!.server_name || "未命名服务器"])).entries()];
  const workloads = [...new Map(sources.map(m => [m.workload_id, m.source?.workload_name || "未命名工作负载"])).entries()];
  const filtering = Object.values(filters).some(Boolean);
  const list = all?.filter(p =>
    (!filters.name || p.name.toLocaleLowerCase().includes(filters.name.toLocaleLowerCase())) &&
    (!filters.enabled || String(p.enabled) === filters.enabled) &&
    (!filters.server || members(p).some(m => m.source?.server_id === filters.server)) &&
    (!filters.workload || members(p).some(m => m.workload_id === filters.workload)));
  if (open) return <PlanEditor api={api} close={() => create(false)} saved={id => { create(false); location.hash = backupRoute("plans", id); }} />;
  return <>
    <div className="resources-toolbar"><div><h2>备份计划</h2><p className="muted">配置备份时间、成员与历史保留策略。</p></div>
      <button className="button primary" disabled={readOnly} onClick={() => create(true)}><Icon name="plus" size={15} />新建计划</button>
    </div>
    <BackupAlerts batches={recent} api={api} refresh={refresh} />
    <div className="resources-actions backup-filter">
      <input type="search" aria-label="搜索计划名称" placeholder="搜索计划名称" value={filters.name} onChange={e => filter({...filters, name:e.target.value})} />
      <select aria-label="计划状态" value={filters.enabled} onChange={e => filter({...filters, enabled:e.target.value})}><option value="">全部状态</option><option value="true">已启用</option><option value="false">已停用</option></select>
      <select aria-label="服务器" value={filters.server} onChange={e => filter({...filters, server:e.target.value})}><option value="">所有服务器</option>{servers.map(([id,name]) => <option key={id} value={id}>{name}</option>)}</select>
      <select aria-label="筛选工作负载" value={filters.workload} onChange={e => filter({...filters, workload:e.target.value})}><option value="">所有工作负载</option>{workloads.map(([id,name]) => <option key={id} value={id}>{name}</option>)}</select>
      <button className="button ghost" disabled={!filtering} onClick={() => filter({name:"",enabled:"",server:"",workload:""})}>清除筛选</button>
    </div>
    <ErrorNotice error={query.error?.cause} />
    {query.pending && !list && <p role="status">正在读取备份计划…</p>}
    {list?.length === 0 && <Empty title={filtering ? "没有匹配的计划" : "暂无备份计划"}
      description={filtering ? "请清除筛选条件。" : "部署包含 backup.sh 的版本后，可集中安排定时备份。"} />}
    {!!list?.length && <ResourceTable label="备份计划" columns={["计划名称", "计划状态", "执行周期", "成员", "最近执行"]}>
      {list.map(p => {
        const last = recent.result?.data?.find(b => b.id === p.last_batch_id);
        return <tr key={p.id}>
        <td><a className="resources-link" href={backupRoute("plans", p.id)}>{p.name}</a><small>{policyLabel(p.retention)}</small></td>
        <td><div className="backup-switch-row"><PlanSwitch api={api} plan={p} disabled={!!readOnly || query.pending || !!query.error} reload={query.reload}/><Badge value={p.enabled ? "enabled" : "disabled"} /></div>
        <small>{p.enabled && p.next_runs?.[0] ? "下次 " + localTime(p.next_runs[0]) : "不会自动执行"}</small>
        {members(p).some(m => m.reason) && <small className="project-warning">有成员待核实</small>}</td>
        <td>{scheduleLabel(p.schedule.cron)}<small>{p.schedule.timezone}</small></td>
        <td>{members(p).length} 个工作负载 · {p.groups.length} 组</td>
        <td>{p.last_batch_id ? <a href={backupRoute("batches", p.last_batch_id)}>
          {last ? <BatchSummary batch={last} /> : recent.result && !recent.error
            ? <PreviousBatch api={api} id={p.last_batch_id} status={p.last_status} refresh={refresh} />
            : <Badge value={p.last_status ?? ""} />}
        </a> : "—"}</td>
      </tr>; })}
    </ResourceTable>}
    {!!list?.length && <small className="muted">共 {list.length} 个计划</small>}

  </>;
}

export function PlanDetail({ api, refresh, selectedId, readOnly, operationId }: BackupProps) {
  const path = plans + "/" + encodeURIComponent(selectedId!);
  const query = useResource<Plan>(api, path, refresh);
  const recent = useRecentBatches(api, refresh, selectedId);
  const [editor, edit] = useState("");
  const [operation, track] = useOperation("plans", selectedId, operationId);
  const plan = query.result?.data;
  const disabled = readOnly || query.pending || !!query.error;
  const revision = { revision: plan?.revision };
  const all = plan ? members(plan) : [];
  const name = (id: string) => all.find(m => m.member_id === id)?.source?.workload_name || id;
  if (editor && plan) return <PlanEditor api={api} plan={plan} copy={editor === "copy"} close={() => edit("")}
        saved={id => { edit(""); if (id === plan.id) query.reload(); else location.hash = backupRoute("plans", id); }} />;
  return <>
    <div className="backup-title">
      <a className="resources-link backup-back" href={backupRoute("plans")}><Icon name="arrow-left" size={15} />返回计划</a>
      <h2>{plan?.name || "计划详情"}</h2><p className="muted">计划信息与最近执行</p>
    </div>
    <ErrorNotice error={query.error?.cause} />
    {query.pending && !plan && <p role="status">正在读取计划…</p>}
    {operation && <Progress api={api} id={operation} refresh={refresh} finished={query.reload} clear={() => track("")} />}
    {plan && <>
      <section className="panel resources-panel">
        <header className="resources-toolbar"><div className="resources-actions">
          <div><small className="muted">自动执行周期</small>
            <h3>{scheduleLabel(plan.schedule.cron)} · {plan.schedule.timezone}</h3>
            <p className="muted">在备份计划列表快速启停，不影响当前批次。手动执行不改变计划状态。</p>
          </div><Badge value={plan.enabled ? "enabled" : "disabled"} />
          {plan.last_batch_id && <a className="resources-link" href={backupRoute("batches", plan.last_batch_id)}>查看最近批次</a>}
        </div>
          <div className="resources-actions">
            <button className="button" disabled={disabled} onClick={() => edit("edit")}>编辑计划</button>
            <button className="button" disabled={disabled} onClick={() => edit("copy")}>复制计划</button>
          <BackupAction api={api} label="立即执行" page={{title:"执行" + plan.name, back:"返回计划详情", description:"运行前检查 · " + all.length + " 个工作负载"}} confirm="确认执行" primary disabled={disabled} path={path + "/run"}
            previewPath={path + "/preview"} previewBody={{ action: "run" }} body={revision} done={r => { location.hash = backupRoute("batches", r.batch_id); }}>
            <h3>将执行 {all.length} 个工作负载</h3>
            <p>按计划顺序执行，当前运行中的同一工作负载不能重复启动。</p>
            <div className="backup-grid">{plan.groups.map((group,i)=><div key={i} className="panel backup-pad">
              <strong>第 {i+1} 组 · {describe(group.mode)}</strong>
              <p>{group.members.map(m=>name(m.member_id)).join("、")}</p>
            </div>)}</div>
            <p>只授权本次执行，不会改变定时计划。</p><p className="project-warning">{plainRisk}</p>
          </BackupAction>
          </div></header>
      </section>
      <div className="backup-grid">
        <section className="panel resources-panel">
          <h2>{all.length} 个工作负载</h2>
          <p className="muted">{plan.groups.length} 组 · 同一服务器按顺序执行</p>
          <details open={all.some(m=>m.reason) || undefined}><summary>查看成员与保留规则</summary>
        {plan.groups.map((g, i) => <div key={i} className="backup-stack backup-section">
          <h3>第 {i + 1} 组 · {describe(g.mode)}</h3>
          {g.members.map(m => <div className="project-progress" key={m.member_id}>
            <a href={"#/workloads/" + encodeURIComponent(m.workload_id)}>{name(m.member_id)}</a> · {m.source?.server_name || m.source?.server_id}
            <p>已部署版本 {m.source?.version || "—"} · 修订 {m.source?.revision || "—"}</p>
            <p>须先成功　{m.requires_success?.map(name).join("、") || "无"} · 失败后{m.on_failure === "stop" ? "停止派发" : "继续"} · {policyLabel(m.retention ?? plan.retention)}</p>
            {m.reason && <p className="project-warning">{describe(m.reason)}</p>}
          </div>)}
        </div>)}
        </details></section>
      <section className="panel resources-panel"><header className="resources-toolbar"><h2>归档与保留</h2><a href={backupRoute("storage")}>查看存储设置 →</a></header>
        {!plan.rules?.length && <p>按工作负载的归档格式与系统存储设置保存；独立盘配置后先归档到独立盘，再复制至主盘。</p>}
        {plan.rules?.map((r, i) => <div className="backup-section" key={r.rule_id}>
          <strong>规则 {i + 1} · {r.compression === "gzip" ? "gzip" : "不压缩"} · {policyLabel(r.retention)}</strong>
          <p>包含　{r.member_ids.map(name).join("、")}</p>
          <p>排除　{all.filter(m => !r.member_ids.includes(m.member_id)).map(m => name(m.member_id)).join("、") || "无"}</p>
          <p>副本目的地　{r.destination_ids?.join("、") || "无"}</p>
        </div>)}
      </section>
      </div>
      <section className="panel resources-panel">
        <header className="resources-toolbar"><h2>最近执行</h2><a href={backupRoute("batches")}>查看执行批次 →</a></header>
        <ErrorNotice error={recent.error?.cause} />
        {recent.result?.data?.length === 0 && <p className="muted">暂无执行记录</p>}
        {recent.result?.data?.map(b => <a key={b.id} className="resources-toolbar backup-section" href={backupRoute("batches", b.id)}>
          <BatchSummary batch={b} /><span>{b.status === "running" ? "查看进度" : "查看详情"} →</span>
        </a>)}
      </section>
      <details className="panel backup-more"><summary>调度、触发记录与通知</summary>
        <dl className="backup-stats">
          <div><dt>执行时间 · {plan.schedule.timezone}</dt><dd>{scheduleLabel(plan.schedule.cron)}</dd></div>
          <div><dt>错过后补跑</dt><dd>{plan.schedule.catch_up ? "最近一次" : "关闭"}</dd></div>
          <div><dt>自动重试</dt><dd>{plan.retry.max_retries} 次 · 间隔 {plan.retry.interval_sec} 秒</dd></div>
          <div><dt>默认保留</dt><dd>{policyLabel(plan.retention)}</dd></div>
        </dl>
        <TriggerTimes plan={plan} />
        <p>通知目的地　{plan.webhook_ids?.join("、") || "无"}</p>
      </details>
      <div className="resources-toolbar"><p className="muted">删除计划不会自动删除历史备份。</p>
        <div className="resources-actions">
          {plan.enabled && <BackupAction api={api} label="重新确认计划范围" confirm="确认计划" disabled={disabled}
            path={path + "/enable"} previewPath={path + "/preview"} previewBody={{ action: "enable" }} body={revision} done={query.reload}>
            <p>部署版本或执行范围变化后，按当前状态重新确认。</p><p className="project-warning">{plainRisk}</p>
          </BackupAction>}
          <BackupAction api={api} label="按规则清理" confirm="确认清理" danger disabled={disabled} previewPath={path + "/cleanup-preview"}
            path={path + "/cleanup"} body={revision} done={r => track(r.operation_id ?? "")}>
            <p>按采集时间逐条核实。共享归档、手动保护或任务正在引用的文件可能无法释放。</p>
          </BackupAction>
          <BackupAction api={api} label="删除计划" page={{title:"删除" + plan.name, back:"返回计划详情", description:"危险操作预览"}} confirm="确认删除" danger disabled={disabled} path={path + "/delete"}
            previewPath={path + "/preview"} previewBody={{ action: "delete" }} body={{ ...revision, confirm_name: plan.name }} repeat={plan.name}
            done={() => { location.hash = backupRoute("plans"); }}>
            <h3>删除前核对</h3>
            <p>历史批次与已保存备份仍会保留，此计划不再自动轮转。</p>
            <p className="project-warning">将删除计划及将来的定时触发。请核对计划名称后再确认。</p>
          </BackupAction>
        </div>
      </div>

    </>}
  </>;
}
