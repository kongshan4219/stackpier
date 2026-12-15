import { useId, useState, type FormEvent } from "react";
import type { Api } from "./api";
import { backupRoute, describe, mutate, plainRisk, requestKey } from "./backup-common";
import { ContentPicker, MethodPicker } from "./backup-workload";
import type { Storage } from "./backups";
import type { ProjectWorkload } from "./instance-editor";
import { Dialog } from "./projects";
import { useResource } from "./resources";
import { ErrorNotice, Icon } from "./ui";

type Policy = { mode: string; count?: number; days?: number };
type Member = {
  member_id: string; workload_id: string; method_id: string; content_mode: string; requires_success: string[];
  on_failure: string; retention?: Policy; reason?: string; source?: { workload_name: string; server_name: string; server_id: string; version: number; revision: number };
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
export type Assignment = Pick<Member, "workload_id" | "method_id" | "content_mode">;

const defaultPolicy = { mode: "count", count: 7 };
const newMember = (): Member => ({ member_id: requestKey(), workload_id: "", method_id: "", content_mode: "data", requires_success: [], on_failure: "continue" });
const newGroup = (): Group => ({ mode: "serial", members: [newMember()] });
const initialDraft = (plan?: Plan, copy?: boolean): Draft => plan ? {
  name: plan.name + (copy ? " 副本" : ""), schedule: plan.schedule, retry: plan.retry, webhook_ids: plan.webhook_ids ?? [],
  retention: plan.retention, rules: plan.rules ?? [], groups: plan.groups.map(g => ({ mode: g.mode, members: g.members.map(m => ({
    member_id: m.member_id, workload_id: m.workload_id, method_id: m.method_id, content_mode: m.content_mode,
    on_failure: m.on_failure, retention: m.retention, requires_success: m.requires_success ?? [],
  })) })),
} : {
  name: "", groups: [newGroup()], webhook_ids: [], retention: defaultPolicy,
  schedule: { cron: "0 2 * * *", timezone: "Asia/Shanghai", catch_up: true }, retry: { max_retries: 0, interval_sec: 60 },
};
const toggle = (ids: string[], id: string) => ids.includes(id) ? ids.filter(x => x !== id) : [...ids, id];
const replace = <T,>(items: T[], index: number, value: T) => items.map((t, i) => i === index ? value : t);
const swap = <T,>(items: T[], index: number, delta: number) => replace(replace(items, index + delta, items[index]), index, items[index + delta]);
export const policyLabel = (p: Policy) => p.mode === "calendar" ? "日历" : p.mode === "count" ? "最近 " + p.count + " 份" : "最近 " + p.days + " 天";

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

function MemberPicker({ instances, member, all, select }: {
  instances: ProjectWorkload[]; member: Member; all: Member[]; select: (id: string) => void;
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
        {servers.map(id => <option key={id} value={id}>{id}</option>)}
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
        {w.name} · {w.server_id} · {w.deployed_version || "未部署"}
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
  const [draft, setDraft] = useState(() => {
    const d = initialDraft(plan, copy);
    if (assignment) d.groups = [...(plan ? d.groups : []), { mode: "serial", members: [{ ...newMember(), ...assignment }] }];
    return d;
  });
  const edit = !!plan && !copy;
  const [busy, wait] = useState(false);
  const [error, fail] = useState<unknown>();
  const form = useId();
  const { groups, rules, retry, schedule } = draft;
  const all = groups.flatMap(g => g.members);
  const instances = workloads.result?.data ?? [];
  const storage = stores.result?.data;
  const names = (members: Member[]) => Object.fromEntries(members.map((m, i) => {
    const w = instances.find(w => w.id === m.workload_id);
    return [m.member_id, w ? w.name + " · " + w.server_id : m.workload_id || "待选择的成员 " + (i + 1)];
  }));
  const labels = names(all);
  const set = (partial: Partial<Draft>) => setDraft({ ...draft, ...partial });
  const createRule = (): Rule => ({ rule_id: requestKey(), compression: "gzip", member_ids: all.map(m => m.member_id), destination_ids: [], retention: draft.retention });
  const archive = rules ? rules.length ? "custom" : "original" : "default";
  const invalid = groups.some((g, i) => g.members.some(m => !m.method_id || !m.workload_id ||
    m.requires_success.some(key => !groups.slice(0, i).some(g => g.members.some(m => m.member_id === key))))) ||
    rules?.some(r => !r.member_ids.length || r.member_ids.some(id => !labels[id]));
  async function submit(e: FormEvent<HTMLFormElement>) {
    e.preventDefault();
    if (busy || invalid) return;
    wait(true); fail(undefined);
    try {
      const result = await mutate<Plan>(api, "/backup-plans" + (edit ? "/" + encodeURIComponent(plan.id) : ""),
        { ...draft, ...(edit && { revision: plan.revision }) }, edit ? "PUT" : "POST");
      saved(result.id);
    } catch (err) { fail(err); }
    finally { wait(false); }
  }
  return <Dialog sheet title={edit ? "编辑计划" : copy ? "复制计划" : "新建计划"} busy={busy} close={close}>
    <form className="dialog-body backup-stack" id={form} onSubmit={submit}>
      <fieldset className="backup-stack" disabled={busy}>
        <ErrorNotice error={workloads.error?.cause ?? stores.error?.cause} />
        <label className="field">计划名称<input value={draft.name} required onChange={e => set({ name: e.target.value })} /></label>
        <div className="backup-grid">
          <label className="field">五段 Cron<input required value={schedule.cron} onChange={e => set({ schedule: { ...schedule, cron: e.target.value } })} /></label>
          <label className="field">时区<input required value={schedule.timezone} onChange={e => set({ schedule: { ...schedule, timezone: e.target.value } })} /></label>
          <label className="field">自动重试次数<input type="number" min={0} max={5} required value={retry.max_retries}
            onChange={e => set({ retry: { ...retry, max_retries: Number(e.target.value) } })} /></label>
          <label className="field">重试间隔（秒）<input type="number" min={30} max={3600} required value={retry.interval_sec}
            onChange={e => set({ retry: { ...retry, interval_sec: Number(e.target.value) } })} /></label>
        </div>
        <label className="instance-check"><input type="checkbox" checked={schedule.catch_up}
          onChange={e => set({ schedule: { ...schedule, catch_up: e.target.checked } })} />恢复后补跑最近一次错过的计划</label>
        <PolicyEditor value={draft.retention} set={retention => set({ retention })} />
        <h3 className="backup-section">成员与顺序</h3>
        <p className="muted">按组依次执行。并行组里的同机成员仍串行执行，前置条件只能选更早的组。</p>
        {groups.map((g, i) => {
          const updateGroup = (change: Partial<Group>) => set({ groups: replace(groups, i, { ...g, ...change }) });
          const prior = names(groups.slice(0, i).flatMap(g => g.members));
          return <div className="backup-stack backup-section" key={i}>
            <div className="resources-toolbar"><strong>第 {i + 1} 组</strong>
              <div className="resources-actions">
                <Position index={i} length={groups.length} move={delta => set({ groups: swap(groups, i, delta) })} />
                <button className="button danger" type="button" disabled={groups.length === 1} onClick={() => set({ groups: groups.filter(x => x !== g) })}>移除组</button>
              </div>
            </div>
            <label className="field">执行方式<select value={g.mode} onChange={e => updateGroup({ mode: e.target.value })}>
              <option value="serial">串行</option><option value="parallel">并行</option>
            </select></label>
            {g.members.map((m, j) => {
              const update = (change: Partial<Member>) => updateGroup({ members: replace(g.members, j, { ...m, ...change }) });
              return <div className="project-progress" key={m.member_id}>
                <div className="resources-toolbar"><strong>成员 {i + 1}.{j + 1}</strong>
                  <div className="resources-actions">
                    <Position index={j} length={g.members.length} move={delta => updateGroup({ members: swap(g.members, j, delta) })} />
                    <button className="button danger" type="button" disabled={g.members.length === 1}
                      onClick={() => updateGroup({ members: g.members.filter(x => x !== m) })}>移除成员</button>
                  </div>
                </div>
                <MemberPicker instances={instances} member={m} all={all} select={id => update({ workload_id: id, method_id: "" })} />
                {m.workload_id && <MethodPicker key={m.workload_id} api={api} id={m.workload_id} selected={m.method_id} change={method_id => update({ method_id })} />}
                <div className="backup-grid">
                  <ContentPicker mode={m.content_mode} change={content_mode => update({ content_mode })} />
                  <label className="field">失败处理<select value={m.on_failure} onChange={e => update({ on_failure: e.target.value })}>
                    <option value="continue">继续其他成员</option><option value="stop">停止派发</option></select></label>
                </div>
                {(i > 0 || m.requires_success.length > 0) && <Choices title="须先成功的成员" items={prior} ids={m.requires_success} set={requires_success => update({ requires_success })} />}
                <label className="instance-check"><input type="checkbox" checked={!!m.retention}
                  onChange={e => update({ retention: e.target.checked ? draft.retention : undefined })} />单独设置保留规则</label>
                {m.retention && <PolicyEditor value={m.retention} set={retention => update({ retention })} />}
              </div>;
            })}
            <button className="button" type="button" onClick={() => updateGroup({ members: [...g.members, newMember()] })}>添加成员</button>
          </div>;
        })}
        <button className="button" type="button" onClick={() => set({ groups: [...groups, newGroup()] })}><Icon name="plus" size={15} />添加分组</button>
        <h3 className="backup-section">归档与通知</h3>
        <label className="field">归档方式<select value={archive} onChange={e => set({ rules: e.target.value === "default" ? undefined : e.target.value === "original" ? [] : [createRule()] })}>
          <option value="default">全部成员 · 本地 gzip</option><option value="original">仅保留原件</option><option value="custom">自定义归档规则</option>
        </select></label>
        {archive === "default" && <p className="muted">包含所有成员，不排除任何成员，不复制到其他位置。</p>}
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
        {!storage?.webhook_ids?.length && <p className="muted">尚未配置通知目的地。</p>}
        <p className="project-warning">{plainRisk}保存计划后，系统更新将阻止回滚到不支持业务备份的版本。</p>
        <ErrorNotice error={error} />
      </fieldset>
    </form>
    <footer className="dialog-actions">
      <button className="button" disabled={busy} onClick={close}>取消</button>
      <button className="button primary" type="submit" form={form} disabled={busy || invalid || !draft.name.trim()}>保存计划</button>
    </footer>
  </Dialog>;
}
