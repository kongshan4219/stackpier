import { useDraftGuard } from "./draft-guard";
import { useId, useRef, useState, type FormEvent } from "react";
import type { Api } from "./api";
import { backupRoute, describe, mutate, plainRisk, requestKey } from "./backup-common";
import { BackupMemberOptions } from "./backup-workload";
import type { Storage } from "./backups";
import type { ProjectWorkload } from "./instance-editor";
import type { Server } from "./types";
import { Dialog } from "./projects";
import { useResource } from "./resources";
import { ErrorNotice, Icon } from "./ui";

type Policy = { mode: string; count?: number; days?: number };
type Member = {
  member_id: string; workload_id: string; requires_success: string[];
  on_failure: string; retention?: Policy; reason?: string; source?: { workload_name: string; template_name?: string; server_name: string; server_id: string; version: number; revision: number };
};
type Group = { mode: string; members: Member[] };
type Rule = { rule_id: string; member_ids: string[]; compression: string; destination_ids: string[]; retention: Policy };
type Draft = {
  name: string; schedule: { cron: string; timezone: string; catch_up: boolean };
  retry: { max_retries: number; interval_sec: number }; retention: Policy; webhook_ids: string[]; groups: Group[]; rules?: Rule[];
};
export type Plan = Draft & {
  id: string; enabled: boolean; revision: number; next_runs?: string[]; last_batch_id?: string; last_status?: string;
  last_triggers?: { from_at: string; scheduled_at: string; status: string; trigger?: string; batch_id?: string }[];
};
export type Assignment = Pick<Member, "workload_id">;

const defaultPolicy = { mode: "count", count: 7 };
const newMember = (): Member => ({ member_id: requestKey(), workload_id: "", requires_success: [], on_failure: "continue" });
const newGroup = (): Group => ({ mode: "serial", members: [newMember()] });
const initialDraft = (plan?: Plan, copy?: boolean): Draft => plan ? {
  name: plan.name + (copy ? " 副本" : ""), schedule: plan.schedule, retry: plan.retry, webhook_ids: plan.webhook_ids ?? [],
  retention: plan.retention, rules: plan.rules ?? [], groups: plan.groups.map(g => ({ mode: g.mode, members: g.members.map(m => ({
    member_id: m.member_id, workload_id: m.workload_id,
    on_failure: m.on_failure, retention: m.retention, requires_success: m.requires_success ?? [],
  })) })),
} : {
  name: "", groups: [newGroup()], webhook_ids: [], retention: defaultPolicy,
  schedule: { cron: "0 2 * * *", timezone: "Asia/Shanghai", catch_up: true }, retry: { max_retries: 0, interval_sec: 60 },
};
const toggle = (ids: string[], id: string) => ids.includes(id) ? ids.filter(x => x !== id) : [...ids, id];
const replace = <T,>(items: T[], index: number, value: T) => items.map((t, i) => i === index ? value : t);
const swap = <T,>(items: T[], index: number, delta: number) => replace(replace(items, index + delta, items[index]), index, items[index + delta]);
export const policyLabel = (p: Policy) => p.mode === "calendar" ? "按日历保留" : p.mode === "count" ? "最近 " + p.count + " 份" : "最近 " + p.days + " 天";
type Frequency = "daily" | "weekly" | "monthly" | "custom";
const days = ["星期日","星期一","星期二","星期三","星期四","星期五","星期六"];
function parseSchedule(cron: string) {
  const [m,h,dom,month,dow,...extra] = cron.trim().split(/\s+/);
  const valid = (value: string, max: number, min = 0) => /^\d+$/.test(value || "") && Number(value) >= min && Number(value) <= max;
  const time = valid(m,59) && valid(h,23) ? String(Number(h)).padStart(2,"0") + ":" + String(Number(m)).padStart(2,"0") : "05:00";
  const simple = !extra.length && month === "*" && valid(m,59) && valid(h,23);
  const frequency: Frequency = simple && dom === "*" && dow === "*" ? "daily" :
    simple && dom === "*" && valid(dow,6) ? "weekly" :
    simple && valid(dom,31,1) && dow === "*" ? "monthly" : "custom";
  return {frequency,time,day: frequency === "monthly" ? Number(dom) : frequency === "weekly" ? Number(dow) : 1};
}
export function scheduleLabel(cron:string) {
  const {frequency,time,day} = parseSchedule(cron);
  return frequency === "daily" ? "每天 " + time : frequency === "weekly" ? "每周" + days[day].slice(2) + " " + time :
    frequency === "monthly" ? "每月 " + day + " 日 " + time : "自定义 · " + cron;
}
function scheduleCron(frequency:Frequency,time:string,day:number) {
  const [h,m] = time.split(":").map(Number);
  return m + " " + h + " " + (frequency === "monthly" ? day : "*") + " * " + (frequency === "weekly" ? day : "*");
}
function ScheduleEditor({value,set}:{value:Draft["schedule"];set:(value:Draft["schedule"])=>void}) {
  const parsed = parseSchedule(value.cron);
  const [custom, chooseCustom] = useState(parsed.frequency === "custom");
  const freq = custom ? "custom" : parsed.frequency;
  const change = (frequency:Frequency, time=parsed.time, day=parsed.day) => {
    chooseCustom(frequency === "custom");
    if (frequency !== "custom") set({...value, cron:scheduleCron(frequency,time,frequency === "monthly" ? Math.max(1,day) : day)});
  };
  return <div className="backup-grid">
    <label className="field">执行周期<select value={freq} onChange={e => change(e.target.value as Frequency)}><option value="daily">每天</option><option value="weekly">每周</option><option value="monthly">每月</option><option value="custom">自定义 Cron</option></select></label>
    {freq === "custom" ? <label className="field">五段 Cron<input required value={value.cron} onChange={e=>set({...value,cron:e.target.value})}/></label> :
      <label className="field">执行时间<input type="time" required value={parsed.time} onChange={e=>{if(e.target.value)change(freq,e.target.value)}}/></label>}
    {freq === "weekly" && <label className="field">星期<select value={parsed.day} onChange={e=>change(freq,parsed.time,Number(e.target.value))}>{days.map((day,i)=><option value={i} key={i}>{day}</option>)}</select></label>}
    {freq === "monthly" && <label className="field">日期<select value={parsed.day} onChange={e=>change(freq,parsed.time,Number(e.target.value))}>{Array.from({length:31},(_,i)=><option key={i+1} value={i+1}>{i+1} 日</option>)}</select></label>}
    <label className="field">时区<input required value={value.timezone} onChange={e=>set({...value,timezone:e.target.value})}/></label>
    <p className="muted wide">启用后按所选时区执行。每月所选日期不存在时，当月不会触发。</p>
  </div>;
}

export function AssignmentDialog({ api, assignment, close }: { api: Api; assignment: Assignment; close: () => void }) {
  const list = useResource<Plan[]>(api, "/backup-plans", 0);
  const [id, choose] = useState("");
  const [open, configure] = useState(false);
  const plan = list.result?.data?.find(p => p.id === id);
  if (open) return <PlanEditor api={api} assignment={assignment} plan={plan} close={() => configure(false)}
    saved={id => { close(); location.hash = backupRoute("plans", id); }} />;
  return <Dialog title="加入计划" close={close} busy={false}>
    <div className="dialog-body backup-stack">
      <ErrorNotice error={list.error?.cause} />
      <label className="field">加入计划<select value={id} onChange={e => choose(e.target.value)}>
        <option value="">新建计划</option>
        {list.result?.data?.map(p => <option key={p.id} value={p.id} disabled={p.groups.some(g => g.members.some(m => m.workload_id === assignment.workload_id))}>{p.name}</option>)}
      </select></label>
      <p>同一个实例在一个计划中只能出现一次。加入已有计划时，默认放在最后一个新分组，请核对依赖与归档范围。</p>
    </div>
    <footer className="dialog-actions">
      <button className="button" onClick={close}>取消</button>
      <button className="button primary" disabled={list.pending || !!list.error} onClick={() => configure(true)}>配置成员</button>
    </footer>
  </Dialog>;
}

function MemberPicker({ instances, serverNames, member, all, select }: {
  instances: ProjectWorkload[]; serverNames: Map<string,string>; member: Member; all: Member[]; select: (id: string) => void;
}) {
  const [server, onServer] = useState("");
  const [template, onTemplate] = useState("");
  const servers = [...new Set(instances.map(w => w.server_id))];
  const templates = new Map(instances.filter(w => w.template_id).map(w => [w.template_id!, w.template_name]));
  const filtered = instances.filter(w => (!server || w.server_id === server) && (!template || w.template_id === template));
  return <>
    <div className="backup-grid">
      <label className="field">按服务器选择<select value={server} onChange={e => { onServer(e.target.value); select(""); }}>
        <option value="">全部服务器</option>
        {servers.map(id => <option key={id} value={id}>{serverNames.get(id) || id}</option>)}
      </select></label>
      <label className="field">按模板选择<select value={template} onChange={e => { onTemplate(e.target.value); select(""); }}>
        <option value="">全部模板</option>
        {[...templates].map(([id, name]) => <option key={id} value={id}>{name}</option>)}
      </select></label>
    </div>
    <label className="field">工作负载<select required value={member.workload_id} onChange={e => select(e.target.value)}>
      <option value="">选择已部署实例</option>
      {member.workload_id && !filtered.some(w => w.id === member.workload_id) && <option value={member.workload_id}>{member.workload_id}（请核实来源）</option>}
      {filtered.map(w => <option value={w.id} key={w.id} disabled={!w.deployed_version || w.uninstalled || w.server_deleting || all.some(x => x !== member && x.workload_id === w.id)}>
        {w.name} · {serverNames.get(w.server_id) || w.server_id} · {w.deployed_version || "未部署"}
      </option>)}
    </select></label>
  </>;
}

function PolicyEditor({ value, set }: { value: Policy; set: (value: Policy) => void }) {
  return <div className="backup-grid">
    <label className="field">保留规则<select value={value.mode} onChange={e => {
      const mode = e.target.value;
      set(mode === "count" ? defaultPolicy : mode === "duration" ? { mode, days: 7 } : { mode });
    }}><option value="count">按份数</option><option value="duration">按天数</option><option value="calendar">日历保留</option></select></label>
    {value.mode === "calendar" ? <p className="muted">按计划时区保留近 7 天、月内指定日期与近 6 个月的 15 日。清理前可预览每条去留。</p>
      : <label className="field">{value.mode === "count" ? "份数" : "天数"}
        <input type="number" min={1} required value={value.count ?? value.days ?? ""} onChange={e =>
          set({ mode: value.mode, [value.mode === "count" ? "count" : "days"]: Number(e.target.value) })} /></label>}
  </div>;
}

function Position({ index, length, move }: { index: number; length: number; move: (delta: number) => void }) {
  return <>
    <button type="button" className="button ghost" disabled={!index} onClick={() => move(-1)}>上移</button>
    <button type="button" className="button ghost" disabled={index === length - 1} onClick={() => move(1)}>下移</button>
  </>;
}

function Choices({ title, items, ids, set }: { title: string; items: Record<string, string>; ids: string[]; set: (ids: string[]) => void }) {
  return <div className="backup-stack">
    <strong>{title}</strong>
    <div className="resources-actions">
      {[...new Set([...Object.keys(items), ...ids])].map(id =>
        <label key={id} className="instance-check"><input type="checkbox" checked={ids.includes(id)} onChange={() => set(toggle(ids, id))} />
          {items[id] || id + "（已失效，请取消选择）"}</label>)}
    </div>
  </div>;
}

export function PlanEditor({ api, plan, copy, assignment, close, saved }: {
  api: Api; plan?: Plan; copy?: boolean; assignment?: Assignment; close: () => void; saved: (id: string) => void;
}) {
  const workloads = useResource<ProjectWorkload[]>(api, "/workloads", 0);
  const stores = useResource<Storage>(api, "/backup-storage", 0);
  const serverQuery = useResource<Server[]>(api, "/servers", 0);
  const serverNames = new Map((Array.isArray(serverQuery.result?.data) ? serverQuery.result!.data : []).map(w=>[w.id,w.name]));
  const [bulkGroup, setBulkGroup] = useState<number | null>(null);
  const [bulkIDs, setBulkIDs] = useState<string[]>([]);
  const [bulkSearch, setBulkSearch] = useState("");
  const [draft, setDraft] = useState(() => {
    const d = initialDraft(plan, copy);
    if (assignment) d.groups = [...(plan ? d.groups : []), { mode: "serial", members: [{ ...newMember(), ...assignment }] }];
    return d;
  });
  const edit = !!plan && !copy;
  const [busy, wait] = useState(false);
  const original = useRef(JSON.stringify(draft));
  const baseRevision = useRef(plan?.revision);
  const guard = useDraftGuard(JSON.stringify(draft) !== original.current, "备份计划草稿", busy);
  const closeEditor = () => { if (guard.allowDiscard()) close(); };
  const [error, fail] = useState<unknown>();
  const form = useId();
  const [step, setStep] = useState(0);
  const { groups, rules, retry, schedule } = draft;
  const all = groups.flatMap(g => g.members);
  const instances = workloads.result?.data ?? [];
  const storage = stores.result?.data;
  const names = (members: Member[]) => Object.fromEntries(members.map((m, i) => {
    const w = instances.find(w => w.id === m.workload_id);
    return [m.member_id, w ? w.name + " · " + (serverNames.get(w.server_id) || w.server_id) : m.workload_id || "待选择的成员 " + (i + 1)];
  }));
  const labels = names(all);
  const set = (partial: Partial<Draft>) => setDraft({ ...draft, ...partial });
  const createRule = (): Rule => ({ rule_id: requestKey(), compression: "gzip", member_ids: all.map(m => m.member_id), destination_ids: [], retention: draft.retention });
  const archive = rules ? rules.length ? "custom" : "original" : "default";
  const invalid = groups.some((g, i) => g.members.some(m => !m.workload_id ||
    m.requires_success.some(key => !groups.slice(0, i).some(g => g.members.some(m => m.member_id === key))))) ||
    rules?.some(r => !r.member_ids.length || r.member_ids.some(id => !labels[id]));
  async function submit(e: FormEvent<HTMLFormElement>) {
    e.preventDefault();
    if (busy || invalid) return;
    wait(true); fail(undefined);
    try {
      const result = await mutate<Plan>(api, "/backup-plans" + (edit ? "/" + encodeURIComponent(plan.id) : ""),
        { ...draft, ...(edit && { revision: baseRevision.current }) }, edit ? "PUT" : "POST");
      guard.markSaved();
      saved(result.id);
    } catch (err) { fail(err); }
    finally { wait(false); }
  }
  const content = <section className="backup-stack plan-editor" onKeyDown={e=>{if(e.key==="Escape" && !busy && !assignment) closeEditor();}}>
    <div className="resources-toolbar">
      <div className="backup-title"><button type="button" className="resources-link backup-back" disabled={busy} onClick={closeEditor}>← 返回计划</button>
        <h2>{edit ? "编辑计划" : copy ? "复制计划" : "新建备份计划"}</h2>
        <p className="muted">按备份流程配置，保存不会立即执行。</p></div>
      <div className="resources-actions">
        <button className="button" disabled={busy} onClick={closeEditor}>取消</button>
        <button className="button primary" type="submit" form={form} disabled={busy || invalid || !draft.name.trim()}>保存计划</button>
      </div>
    </div>
    <div className="plan-layout">
    <nav aria-label="计划配置步骤">
      {["基本设置","工作负载与顺序","保存与保留","通知与高级选项"].map((label,index) =>
        <button key={label} type="button" className="button ghost" aria-current={step===index ? "step" : undefined} onClick={() => {
          setStep(index);
          const section = document.getElementById(form + index);
          section?.focus();
          section?.scrollIntoView({ block:"start" });
        }}>{index + 1}　{label}</button>)}
    </nav>
    <form className="backup-stack" id={form} onSubmit={submit}>
      <fieldset className="backup-stack" disabled={busy}>
        <section className="panel backup-stack backup-pad">
        <h3 tabIndex={-1} id={form + 0}>基本设置</h3>
        <ErrorNotice error={workloads.error?.cause ?? stores.error?.cause} />
        <div className="plan-schedule">
        <label className="field">计划名称<input value={draft.name} required onChange={e => set({ name: e.target.value })} /></label>
        <ScheduleEditor value={schedule} set={schedule=>set({schedule})}/>
        </div>
        <details><summary>高级调度设置</summary>
        <div className="backup-grid">
          <label className="field">自动重试次数<input type="number" min={0} max={5} required value={retry.max_retries}
            onChange={e => set({ retry: { ...retry, max_retries: Number(e.target.value) } })} /></label>
          <label className="field">重试间隔（秒）<input type="number" min={30} max={3600} required value={retry.interval_sec}
            onChange={e => set({ retry: { ...retry, interval_sec: Number(e.target.value) } })} /></label>
        </div>
        <label className="instance-check"><input type="checkbox" checked={schedule.catch_up}
          onChange={e => set({ schedule: { ...schedule, catch_up: e.target.checked } })} />恢复后补跑最近一次错过的计划</label></details>
        </section>
        <section className="panel backup-stack backup-pad">
        <div className="resources-toolbar">
          <h3 tabIndex={-1} id={form + 1}>工作负载与顺序</h3>
          <button className="button" type="button" onClick={() => set({ groups: [...groups, newGroup()] })}><Icon name="plus" size={15} />添加分组</button>
        </div>
        <p className="muted">按组依次执行。并行组里的同机成员仍串行执行，前置条件只能选更早的组。</p>
        {groups.map((g, i) => {
          const updateGroup = (change: Partial<Group>) => set({ groups: replace(groups, i, { ...g, ...change }) });
          const prior = names(groups.slice(0, i).flatMap(g => g.members));
          return <div className="backup-stack backup-section" key={i}>
            <div className="resources-toolbar"><strong>第 {i + 1} 组</strong>
            <div className="resources-actions"><button className="button" type="button" onClick={() => updateGroup({ members: [...g.members, newMember()] })}>添加成员</button>
            <button className="button primary" type="button" onClick={()=>{setBulkGroup(i);setBulkIDs([]);setBulkSearch("")}}>批量添加</button></div>
            </div>
            <details className="plan-group-options"><summary>执行方式与分组顺序 · {g.mode === "serial" ? "串行" : "并行"}</summary>
              <div className="resources-actions">
                <Position index={i} length={groups.length} move={delta => set({ groups: swap(groups, i, delta) })} />
                <button className="button danger" type="button" disabled={groups.length === 1} onClick={() => set({ groups: groups.filter(x => x !== g) })}>移除组</button>
              </div>
            <label className="field">执行方式<select value={g.mode} onChange={e => updateGroup({ mode: e.target.value })}>
              <option value="serial">串行</option><option value="parallel">并行</option>
            </select></label></details>
            <div className="plan-row muted" aria-hidden="true"><span>顺序</span><span>工作负载</span><span>服务器</span><span>有效格式</span><span>失败后</span><span>操作</span></div>
            {g.members.map((m, j) => {
              const instance = instances.find(w => w.id === m.workload_id);
              const update = (change: Partial<Member>) => updateGroup({ members: replace(g.members, j, { ...m, ...change }) });
              const row = (format: string, summary: React.ReactNode) => <details className="backup-member-editor" key={m.member_id} open={!m.workload_id || undefined}>
                <summary className="plan-row"><span>{j+1}</span><span>{instance?.name || m.source?.workload_name || "选择工作负载"}</span>
                  <span>{instance && serverNames.get(instance.server_id) || m.source?.server_name || "—"}</span>
                  <span>{format}</span><span>{m.on_failure === "stop" ? "停止" : "继续"}</span><span>高级 ▾</span></summary>
                <div className="project-progress"><div className="resources-toolbar"><strong>成员 {i + 1}.{j + 1}</strong>
                  <div className="resources-actions">
                    <Position index={j} length={g.members.length} move={delta => updateGroup({ members: swap(g.members, j, delta) })} />
                    <button className="button danger" type="button" disabled={g.members.length === 1}
                      onClick={() => updateGroup({ members: g.members.filter(x => x !== m) })}>移除成员</button>
                  </div>
                </div>
                <MemberPicker instances={instances} serverNames={serverNames} member={m} all={all} select={id => update({ workload_id: id })} />
                {summary}
                <label className="field">失败处理<select value={m.on_failure} onChange={e => update({ on_failure: e.target.value })}>
                  <option value="continue">继续其他成员</option><option value="stop">停止派发</option></select></label>
                {(i > 0 || m.requires_success.length > 0) && <Choices title="须先成功的成员" items={prior} ids={m.requires_success} set={requires_success => update({ requires_success })} />}
                <label className="instance-check"><input type="checkbox" checked={!!m.retention}
                  onChange={e => update({ retention: e.target.checked ? draft.retention : undefined })} />单独设置保留规则</label>
                {m.retention && <PolicyEditor value={m.retention} set={retention => update({ retention })} />}
              </div></details>;
              return m.workload_id ? <BackupMemberOptions key={m.member_id} api={api} id={m.workload_id}>{row}</BackupMemberOptions> : row("—", null);
            })}
            {bulkGroup === i && <section className="project-progress backup-stack" aria-label="批量选择工作负载">
              <div className="resources-toolbar"><strong>选择工作负载</strong><button className="button ghost" type="button" onClick={()=>setBulkGroup(null)}>取消</button></div>
              <input type="search" aria-label="搜索可选工作负载" value={bulkSearch} onChange={e=>setBulkSearch(e.target.value)} placeholder="搜索工作负载或服务器"/>
              <div className="backup-bulk-list">{instances.filter(w=>w.deployed_version && !w.uninstalled && !w.server_deleting && !all.some(m=>m.workload_id===w.id) && (w.name+" "+(serverNames.get(w.server_id)||w.server_id)).toLowerCase().includes(bulkSearch.toLowerCase())).map(w=><label className="instance-check" key={w.id}><input type="checkbox" checked={bulkIDs.includes(w.id)} onChange={()=>setBulkIDs(toggle(bulkIDs,w.id))}/>{w.name} · {serverNames.get(w.server_id)||w.server_id}</label>)}</div>
              <button className="button primary" type="button" disabled={!bulkIDs.length} onClick={()=>{updateGroup({members:[...g.members.filter(m=>m.workload_id),...bulkIDs.filter(id=>!all.some(m=>m.workload_id===id)).map(id=>({...newMember(),workload_id:id}))]});setBulkGroup(null)}}>添加已选 {bulkIDs.length} 个</button>
            </section>}
          </div>;
        })}
        </section>
        <section className="panel backup-stack backup-pad">
        <h3 tabIndex={-1} id={form + 2}>保存与保留</h3>
        <PolicyEditor value={draft.retention} set={retention => set({ retention })} />
        <p className="muted">{storage?.storage_mode==="dual" ? "双盘：先归档到独立盘，再复制到主盘；独立盘保留最新有效恢复点。" : "按系统存储配置保存；主盘按日历或指定规则保留历史恢复点。"}</p>
        </section>
        <section className="panel backup-stack backup-pad">
        <h3 tabIndex={-1} id={form + 3}>通知与高级选项</h3>
        <details><summary>旧版归档规则与通知等高级选项</summary>
        <label className="field">归档方式<select value={archive} onChange={e => set({ rules: e.target.value === "default" ? undefined : e.target.value === "original" ? [] : [createRule()] })}>
          <option value="default">按工作负载格式与系统存储设置</option><option value="original">不追加旧版归档规则</option><option value="custom">自定义旧版归档规则</option>
        </select></label>
        {archive === "default" && <p className="muted">每个成员按工作负载设置归档，双盘由系统存储配置决定。</p>}
        {rules?.map((r, i) => {
          const update = (value: Partial<Rule>) => set({ rules: replace(rules, i, { ...r, ...value }) });
          return <div key={r.rule_id} className="project-progress">
            <div className="resources-toolbar"><strong>规则 {i + 1}</strong>
              <button className="button danger" type="button" onClick={() => set({ rules: rules.filter(item => item !== r) })}>移除规则</button>
            </div>
            <Choices title="包含成员" items={labels} ids={r.member_ids} set={member_ids => update({ member_ids })} />
            <p>排除　{all.filter(m => !r.member_ids.includes(m.member_id)).map(m => labels[m.member_id]).join("、") || "无"}</p>
            <label className="field">压缩方式<select value={r.compression} onChange={e => update({ compression: e.target.value })}>
              <option value="gzip">gzip</option><option value="none">不压缩</option></select></label>
            <PolicyEditor value={r.retention} set={retention => update({ retention })} />
            <Choices title="副本目的地" ids={r.destination_ids} set={destination_ids => update({ destination_ids })}
              items={Object.fromEntries((storage?.destinations ?? []).map(d => [d.destination_id, d.destination_id + " · " + describe(d.kind) + " · " + d.path]))} />
            {!storage?.destinations?.length && <p className="muted">主库保存归档。尚未配置副本目的地。</p>}
          </div>;
        })}
        {archive === "custom" && <button className="button" type="button" onClick={() => set({ rules: [...rules!, createRule()] })}>添加规则</button>}
        <Choices title="Webhook 通知" items={Object.fromEntries((storage?.webhook_ids ?? []).map(id => [id, id]))}
          ids={draft.webhook_ids} set={webhook_ids => set({ webhook_ids })} />
        {!storage?.webhook_ids?.length && <p className="muted">尚未配置通知目的地。</p>}</details>
        </section>
        <p className="project-warning">{plainRisk}保存计划后，系统更新将阻止回滚到不支持业务备份的版本。</p>
        <ErrorNotice error={error} />
      </fieldset>
    </form>
    </div>
  </section>;
  return assignment ? <Dialog sheet title="配置成员" busy={busy} close={closeEditor}>
    <div className="dialog-body">{content}</div>
  </Dialog> : content;
}
