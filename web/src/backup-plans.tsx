import { useState } from "react";
import { BackupAction, Progress, backupRoute, describe, plainRisk, useOperation, utcTime, type BackupProps } from "./backup-common";
import { BackupAlerts } from "./backup-batches";
import { PlanEditor, policyLabel, type Plan } from "./backup-plan-editor";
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

export function Plans({ api, refresh, readOnly }: BackupProps) {
  const [filters, filter] = useState("");
  const [open, create] = useState(false);
  const query = useResource<Plan[]>(api, plans + filters, refresh);
  const list = query.result?.data;
  return <>
    <div className="resources-toolbar"><h2>备份计划</h2>
      <button className="button primary" disabled={readOnly} onClick={() => create(true)}><Icon name="plus" size={15} />新建计划</button>
    </div>
    <BackupAlerts api={api} refresh={refresh} />
    <form className="resources-actions backup-filter" onSubmit={e => {
      e.preventDefault();
      const params = new URLSearchParams();
      new FormData(e.currentTarget).forEach((value, key) => { if (value) params.set(key, String(value).trim()); });
      filter(params.size ? "?" + params : "");
    }} onReset={() => filter("")}>
      <select name="enabled" aria-label="计划状态"><option value="">全部状态</option><option value="true">已启用</option><option value="false">已停用</option></select>
      <input name="server_id" type="search" aria-label="服务器 ID" placeholder="服务器 ID" />
      <input name="workload_id" type="search" aria-label="实例 ID" placeholder="实例 ID" />
      <button className="button" type="submit">筛选</button><button className="button ghost" type="reset">清除</button>
    </form>
    <ErrorNotice error={query.error?.cause} />
    {query.pending && !list && <p role="status">正在读取备份计划…</p>}
    {list?.length === 0 && <Empty title={filters ? "没有匹配的计划" : "暂无备份计划"}
      description={filters ? "请清除筛选条件。" : "在已部署实例的模板版本中启用备份定义后，可集中安排定时备份。"} />}
    {!!list?.length && <ResourceTable label="备份计划" columns={["计划", "状态", "成员", "下次执行", "最近批次"]}>
      {list.map(p => <tr key={p.id}>
        <td><a className="resources-link" href={backupRoute("plans", p.id)}>{p.name}</a><small>修订 {p.revision}</small></td>
        <td><Badge value={p.enabled ? "enabled" : "disabled"} />{members(p).some(m => m.reason) && <small className="project-warning">有成员待核实</small>}</td>
        <td>{members(p).length} 项 · {p.groups.length} 组</td>
        <td>{p.enabled && p.next_runs?.[0] ? localTime(p.next_runs[0]) : "—"}<small>{p.schedule.cron} · {p.schedule.timezone}</small></td>
        <td>{p.last_batch_id ? <a href={backupRoute("batches", p.last_batch_id)}><Badge value={p.last_status ?? ""} /></a> : "—"}</td>
      </tr>)}
    </ResourceTable>}
    {open && <PlanEditor api={api} close={() => create(false)} saved={id => { create(false); location.hash = backupRoute("plans", id); }} />}
  </>;
}

export function PlanDetail({ api, refresh, selectedId, readOnly, operationId }: BackupProps) {
  const path = plans + "/" + encodeURIComponent(selectedId!);
  const query = useResource<Plan>(api, path, refresh);
  const [editor, edit] = useState("");
  const [operation, track] = useOperation("plans", selectedId, operationId);
  const plan = query.result?.data;
  const disabled = readOnly || query.pending || !!query.error;
  const revision = { revision: plan?.revision };
  const all = plan ? members(plan) : [];
  const name = (id: string) => all.find(m => m.member_id === id)?.source?.workload_name || id;
  return <>
    <div className="resources-toolbar"><h2>{plan?.name || "计划详情"}</h2>
      <a className="button" href={backupRoute("plans")}><Icon name="arrow-left" size={15} />返回计划</a>
    </div>
    <ErrorNotice error={query.error?.cause} />
    {query.pending && !plan && <p role="status">正在读取计划…</p>}
    {operation && <Progress api={api} id={operation} refresh={refresh} finished={query.reload} />}
    {plan && <>
      <section className="panel resources-panel">
        <header className="resources-toolbar"><div className="resources-actions">
          <Badge value={plan.enabled ? "enabled" : "disabled"} />修订 {plan.revision}
          {plan.last_batch_id && <a className="resources-link" href={backupRoute("batches", plan.last_batch_id)}>查看最近批次</a>}
        </div>
          <div className="resources-actions">
            <button className="button" disabled={disabled} onClick={() => edit("edit")}>编辑计划</button>
            <button className="button" disabled={disabled} onClick={() => edit("copy")}>复制计划</button>
          </div></header>
        <dl className="backup-stats">
          <div><dt>执行时间 · {plan.schedule.timezone}</dt><dd>{plan.schedule.cron}</dd></div>
          <div><dt>错过后补跑</dt><dd>{plan.schedule.catch_up ? "最近一次" : "关闭"}</dd></div>
          <div><dt>自动重试</dt><dd>{plan.retry.max_retries} 次 · 间隔 {plan.retry.interval_sec} 秒</dd></div>
          <div><dt>默认保留</dt><dd>{policyLabel(plan.retention)}</dd></div>
        </dl>
        <TriggerTimes plan={plan} />
        <p>通知目的地　{plan.webhook_ids?.join("、") || "无"}</p>
        <div className="resources-actions">
          <BackupAction api={api} label="立即执行" confirm="确认执行" primary disabled={disabled} path={path + "/run"}
            previewPath={path + "/preview"} previewBody={{ action: "run" }} body={revision} done={r => { location.hash = backupRoute("batches", r.batch_id); }}>
            <p>只授权本次执行，不会改变定时审批。</p><p className="project-warning">{plainRisk}</p>
          </BackupAction>
          <BackupAction api={api} label={plan.enabled ? "重新批准" : "启用计划"} confirm="确认批准" disabled={disabled}
            path={path + "/enable"} previewPath={path + "/preview"} previewBody={{ action: "enable" }} body={revision} done={query.reload}>
            <p>请逐项核实读取范围、执行用户、容量和副本位置。批准后可按计划自动执行。</p><p className="project-warning">{plainRisk}</p>
          </BackupAction>
          {plan.enabled && <BackupAction api={api} label="停用计划" confirm="确认停用" disabled={disabled}
            path={path + "/disable"} body={revision} done={query.reload}><p>停用后不再自动触发新批次。现有批次保留。</p></BackupAction>}
          <BackupAction api={api} label="按规则清理" confirm="确认清理" danger disabled={disabled} previewPath={path + "/cleanup-preview"}
            path={path + "/cleanup"} body={revision} done={r => track(r.operation_id ?? "")}>
            <p>按采集时间逐条核实。共享归档、手动保护或任务正在引用的文件可能无法释放。</p>
          </BackupAction>
          <BackupAction api={api} label="删除计划" confirm="确认删除" danger disabled={disabled} path={path + "/delete"}
            previewPath={path + "/preview"} previewBody={{ action: "delete" }} body={{ ...revision, confirm_name: plan.name }} repeat={plan.name}
            done={() => { location.hash = backupRoute("plans"); }}>
            <p>历史批次与已保存备份仍会保留，此计划不再自动轮转。</p>
          </BackupAction>
        </div>
      </section>
      <section className="panel resources-panel">
        <header className="resources-toolbar"><h2>成员与顺序</h2><span className="muted">同机仍串行执行</span></header>
        {plan.groups.map((g, i) => <div key={i} className="backup-stack backup-section">
          <h3>第 {i + 1} 组 · {describe(g.mode)}</h3>
          {g.members.map(m => <div className="project-progress" key={m.member_id}>
            <a href={"#/workloads/" + encodeURIComponent(m.workload_id)}>{name(m.member_id)}</a> · {m.source?.server_name || m.source?.server_id}
            <p>{m.method_id} · {describe(m.content_mode)} · 已部署版本 {m.source?.version || "—"} · 修订 {m.source?.revision || "—"}</p>
            <p>须先成功　{m.requires_success?.map(name).join("、") || "无"} · 失败后{m.on_failure === "stop" ? "停止派发" : "继续"} · {policyLabel(m.retention ?? plan.retention)}</p>
            {m.reason && <p className="project-warning">{describe(m.reason)}</p>}
          </div>)}
        </div>)}
      </section>
      <section className="panel resources-panel"><header className="resources-toolbar"><h2>归档与副本</h2></header>
        {!plan.rules?.length && <p>仅保留原件。</p>}
        {plan.rules?.map((r, i) => <div className="backup-section" key={r.rule_id}>
          <strong>规则 {i + 1} · {r.compression === "gzip" ? "gzip" : "不压缩"} · {policyLabel(r.retention)}</strong>
          <p>包含　{r.member_ids.map(name).join("、")}</p>
          <p>排除　{all.filter(m => !r.member_ids.includes(m.member_id)).map(m => name(m.member_id)).join("、") || "无"}</p>
          <p>副本目的地　{r.destination_ids?.join("、") || "无"}</p>
        </div>)}
      </section>
      {editor && <PlanEditor api={api} plan={plan} copy={editor === "copy"} close={() => edit("")}
        saved={id => { edit(""); if (id === plan.id) query.reload(); else location.hash = backupRoute("plans", id); }} />}
    </>}
  </>;
}
