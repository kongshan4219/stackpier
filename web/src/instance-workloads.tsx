import { useCallback, useEffect, useRef, useState } from "react";
import { ApiError, jsonBody } from "./api";
import type { Api } from "./api";
import { ProjectEditor, kinds } from "./instance-editor";
import type { ProjectWorkload } from "./instance-editor";
import { Dialog } from "./projects";
import { BackupConsequences, BackupDialog, type BackupImpact } from "./backup-workload";
import { RestoreStatus } from "./backup-restore";
import { Scope, backupRoute, describe } from "./backup-common";
import { AssignmentDialog, type Assignment } from "./backup-plan-editor";
import { useQuery } from "./query";
import type { Task } from "./types";
import { TimerShutdown, actionLabels, Badge, Empty, ErrorNotice, FilterToggle, formatDate, Icon, SearchField } from "./ui";
import "./instance-workloads.css";

type Props = { api: Api; selectedId?: string; refresh: number; readOnly?: boolean };
type Change = { path?: string; version?: number; message?: string; reason?: string };
type Preview = {
  restore?: object;
  backup_impact?: { affected_plans: number; plans: { plan_id: string; name: string; enabled: boolean; reason: string }[] };
  template_name: string; target_version: number; synced_version: number | null; deployed_version: number | null;
  sync_versions: number[]; config_revision: number; deployed_revision: number; has_pending_changes: boolean;
  file_changes: { added: number; modified: number; deleted: number };
  repairs: Change[]; extra_deletions: Change[]; unexpected_overwrites: Change[]; conflicts: Change[];
  create_directories?: string[]; removed_services?: { service: string; container: string }[];
  deploy_token?: string;
};
const pathFor = (id: string) => "/workloads/" + encodeURIComponent(id);
const label = (w: ProjectWorkload) => w.server_deleting ? "服务器删除中" : !w.remote_touched ? "草稿" : w.uninstalled ? "已卸载" : undefined;
function Versions({ item, compare = false }: { item: ProjectWorkload; compare?: boolean }) {
  const { latest_version: latest, synced_version: synced, deployed_version: deployed } = item;
  const syncDiff = compare && latest != null && synced != null && latest !== synced;
  const deployDiff = compare && synced != null && deployed != null && synced !== deployed;
  return <>
    <div className="instance-versions">
      <div>最新登记<code>{latest ?? "—"}</code></div>
      <div data-different={syncDiff}>完整同步<code>{synced ?? "—"}</code></div>
      <div data-different={deployDiff}>成功部署<code>{deployed ?? "—"}</code></div>
    </div>
    {syncDiff && <p>最新登记的版本与完整同步的版本不同。</p>}
    {deployDiff && <p>完整同步的版本与上次成功部署的版本不同。</p>}
  </>;
}

function Changes({ title, items }: { title: string; items: Change[] }) {
  if (!items.length) return null;
  return <section className="project-progress">
    <strong>{title} · {items.length}</strong>
    {items.map((entry, index) => <p key={index}>
      {entry.version && <code>{entry.version} · </code>}
      <code>{entry.path}</code> {entry.message || entry.reason}
    </p>)}
  </section>;
}

function Review({ plan, compose }: { plan: Preview; compose: boolean }) {
  const { added, modified, deleted } = plan.file_changes;
  return <>
    <p>{plan.template_name} · 目标版本 <strong>{plan.target_version ?? "—"}</strong></p>
    <p>已部署 {plan.deployed_version ?? "—"} · 已同步 {plan.synced_version ?? "—"}<br />
      配置修订 {plan.deployed_revision || "—"} → {plan.config_revision}{plan.has_pending_changes && "（待部署）"}</p>
    {!!plan.sync_versions.length && <p>同步顺序<br /><code>{plan.sync_versions.join(" → ")}</code></p>}
    <p>新增 {added} · 修改 {modified} · 删除 {deleted}</p>
    {plan.backup_impact && <section className="project-progress">
      <strong>影响 {plan.backup_impact.affected_plans} 个备份计划</strong>
      <p className="project-warning">发布后请核对模板备份配置与环境变量并重新批准计划，防止后续备份中断。</p>
      {plan.backup_impact.plans.map(item => <p key={item.plan_id}>
        <a href={backupRoute("plans", item.plan_id)}>{item.name}</a> · {item.enabled ? "已启用" : "已停用"}
        {" · "}{item.reason === "missing_credentials" ? "需补齐环境变量" : describe(item.reason)}
      </p>)}
    </section>}
    {plan.restore && <section className="project-progress">
      <strong>首次部署恢复</strong>
      <p className="project-warning">将初始数据写入空目标。请核对外部依赖、账号和跨环境风险，启动后仍需验证业务。</p>
      <Scope value={plan.restore} />
    </section>}
    <Changes title="需要先处理的冲突" items={plan.conflicts} />
    <Changes title="修复缺失项" items={plan.repairs} />
    <Changes title="额外删除" items={plan.extra_deletions} />
    <Changes title="覆盖现场修改" items={plan.unexpected_overwrites} />
    <Changes title="将创建运行数据目录" items={(plan.create_directories ?? []).map(path => ({ path }))} />
    <Changes title="将移除旧服务容器" items={(plan.removed_services ?? []).map(item => ({ path: item.service, message: item.container }))} />
    {!!plan.deploy_token && <p className="muted">{compose
      ? "先在目标机准备镜像。需要写入项目文件或期望停止时，先停止项目容器，再同步并发布最终版本。"
      : "部署会暂停现有服务，按顺序同步文件，仅发布最终版本。"}</p>}
  </>;
}

export function WorkloadsPage(props: Props) {
  return props.selectedId
    ? <Detail key={props.selectedId} {...props} id={props.selectedId} />
    : <List {...props} />;
}

function List({ api, refresh, readOnly }: Props) {
  const [search, setSearch] = useState("");
  const [kind, setKind] = useState("");
  const [pendingOnly, setPendingOnly] = useState(false);
  const [adding, add] = useState(false);
  const query = useQuery(useCallback(async (signal: AbortSignal) =>
    (await api<ProjectWorkload[]>("/workloads", { signal })).data, [api]), refresh);
  const term = search.trim().toLowerCase();
  const visible = query.data?.filter(item => (!pendingOnly || item.has_pending_changes) && (!kind || item.type === kind) && (!term ||
    [item.name, item.slug, item.template_name, item.server_id].some(field => field.toLowerCase().includes(term))));
  return <section className="collection instance-panel">
    <header className="page-heading">
      <div><h2>工作负载列表</h2>{visible && <span className="count">{visible.length}</span>}</div>
      <button className="button primary" disabled={readOnly} onClick={() => add(true)}><Icon name="plus" />新建工作负载</button>
    </header>
    <div className="list-filters">
      <SearchField label="搜索工作负载" placeholder="名称、标识、模板或服务器 ID" value={search} onChange={setSearch} />
      <select aria-label="筛选负载类型" value={kind} onChange={event => setKind(event.target.value)}>
        <option value="">全部类型</option>
        {Object.entries(kinds).map(([value, name]) => <option value={value} key={value}>{name}</option>)}
      </select>
      <FilterToggle label="仅待部署" active={pendingOnly} onChange={setPendingOnly} />
      {(term || kind || pendingOnly) && <button className="button ghost" onClick={() => { setSearch(""); setKind(""); setPendingOnly(false); }}>重置筛选</button>}
    </div>
    <ErrorNotice error={query.error} />
    {query.loading && !query.data && <p role="status">正在读取工作负载…</p>}
    {query.data?.length === 0 && <Empty title="暂无工作负载" description="从项目模板创建服务或定时任务，先保存草稿，再预览部署。" />}
    {!!query.data?.length && !visible?.length && <Empty title="没有匹配的工作负载" />}
    {!!visible?.length && <div className="instance-table">
      <table className="data-table" aria-label="工作负载列表">
        <thead><tr>{["工作负载", "运行状态", "部署提示", "项目模板", "服务器", "已部署版本"].map(label =>
          <th scope="col" key={label}>{label}</th>)}</tr></thead>
        {visible.map(item => <WorkloadRow key={item.id} item={item} />)}
      </table>
    </div>}
    {adding && <ProjectEditor api={api} close={() => add(false)} saved={item => {
      add(false); window.location.hash = pathFor(item.id);
    }} />}
  </section>;
}

function WorkloadRow({ item }: { item: ProjectWorkload }) {
  const [expanded, setExpanded] = useState(false);
  const hint = item.start_block_reason ? "需重新部署" : item.has_pending_changes ? "配置待部署" : null;
  const deployed = item.deployed_version;
  return <tbody>
    <tr className="instance-row">
      <td><div className="resource-name">
        <span className="resource-icon"><Icon name={item.type === "systemd_timer" ? "clock" : item.type === "docker_compose" ? "box" : "square-terminal"} size={17} /></span>
        <div className="project-name"><a href={"#" + pathFor(item.id)} className="resources-link">{item.name}</a>
          <small>{kinds[item.type]} · {item.slug}</small></div>
      </div></td>
      <td><Badge value={item.observed_state} label={label(item)} /></td>
      <td className="instance-hint">{hint
        ? <span><Icon name="circle-alert" size={14} />{hint}</span>
        : <span className="muted">—</span>}</td>
      <td className="instance-location"><span aria-hidden="true">项目模板</span>
        <a aria-label={"查看模板 " + item.template_name} href={"#/project-templates/" + encodeURIComponent(item.template_name)}>{item.template_name}</a></td>
      <td className="instance-location"><span aria-hidden="true">服务器</span>
        <a aria-label={"查看服务器 " + item.server_id} href={"#/servers/" + encodeURIComponent(item.server_id)}>{item.server_id}</a></td>
      <td className="instance-location"><span aria-hidden="true">已部署版本</span>
        <button type="button" className="version-toggle" aria-expanded={expanded} onClick={() => setExpanded(!expanded)}
          aria-label={item.name + " 版本信息，" + (deployed == null ? "未部署" : "已部署 " + deployed)}>
          {deployed ?? "—"}<Icon name="chevron-down" size={15} />
        </button></td>
    </tr>
    {expanded && <tr className="version-comparison"><td colSpan={6}>
      <Versions item={item} compare />
    </td></tr>}
  </tbody>;
}

const health = { starting: "检查中", healthy: "健康", unhealthy: "不健康", none: "未配置" };
function ComposeServices({ item }: { item: ProjectWorkload }) {
  const services = item.compose_services;
  if (!services || item.observed_state === "server_offline") return <p className="muted">暂无有效的容器观测</p>;
  if (!services.length) return <p className="muted">当前项目没有服务</p>;
  return <div className="compose-services">
    <table aria-label="服务与容器">
      <thead><tr>{["服务", "容器", "状态", "健康检查", "退出码"].map(name => <th key={name}>{name}</th>)}</tr></thead>
      <tbody>{services.map(group => group.containers.length ? group.containers.map(c =>
        <tr key={c.name}><th scope="row">{group.service}</th><td><code>{c.name}</code></td>
          <td>{c.completed ? "已完成" : c.state}</td><td>{c.health ? health[c.health] : "未知"}</td><td>{c.exit_code ?? "—"}</td></tr>)
        : <tr key={group.service}><th scope="row">{group.service}</th><td colSpan={4}>暂无容器</td></tr>)}</tbody>
    </table>
  </div>;
}

function Detail({ api, refresh, readOnly, id }: Props & { id: string }) {
  const path = pathFor(id);
  const [revision, update] = useState(0);
  const query = useQuery(useCallback(async (signal: AbortSignal) =>
    (await api<ProjectWorkload>(path, { signal })).data, [api, path]), refresh + "/" + revision);
  const w = query.data;
  const deployTrigger = useRef<HTMLButtonElement>(null);
  const logsTrigger = useRef<HTMLButtonElement>(null);
  const [dialog, open] = useState("");
  const [assignment, assign] = useState<Assignment>();
  const [plan, review] = useState<Preview>();
  const [impact, setImpact] = useState<BackupImpact>();
  const [removeToken, setRemoveToken] = useState<string>();
  const [logs, setLogs] = useState("");
  const [error, setError] = useState<unknown>();
  const [busy, setBusy] = useState(false);
  const [receipt, track] = useState<{ id: string; full: boolean }>();
  const [task, show] = useState<Task>();
  const [validated, setValidated] = useState<number>();
  const disabled = busy || !!receipt || readOnly || w?.server_deleting;
  const live = w?.remote_touched && !w.uninstalled;

  useEffect(() => {
    if (!receipt) return;
    const controller = new AbortController();
    let timer: number;
    async function poll(current: NonNullable<typeof receipt>) {
      try {
        const { data } = await api<Task>("/tasks/" + encodeURIComponent(current.id), { signal: controller.signal });
        if (controller.signal.aborted) return;
        show(data);
        if (data.status === "succeeded" || data.status === "failed") {
          track(undefined);
          if (data.status === "succeeded" && current.full) window.location.hash = "/workloads";
          else update(v => v + 1);
        } else timer = window.setTimeout(() => void poll(current), 1200);
      } catch (err) {
        if (!controller.signal.aborted) { setError(err); track(undefined); }
      }
    }
    void poll(receipt);
    return () => { controller.abort(); window.clearTimeout(timer); };
  }, [api, receipt]);

  async function perform(fn: () => Promise<void>) {
    if (busy) return;
    setBusy(true); setError(undefined);
    try { await fn(); }
    catch (err) {
      open(""); review(undefined); setError(err);
      if (err instanceof ApiError && err.status === 409) update(v => v + 1);
    }
    finally { setBusy(false); }
  }
  function action(name: string, body?: { deploy_token?: string; remove_mode?: string; confirm_token?: string }) {
    void perform(async () => {
      const { data } = await api<{ task_id: string }>(path + "/actions/" + name, {
        method: "POST", ...(body && jsonBody(body)),
      });
      open(""); review(undefined); show(undefined); setValidated(undefined);
      track({ id: data.task_id, full: body?.remove_mode === "full" });
    });
  }
  const close = () => open("");
  const compose = w?.type === "docker_compose";
  const [filter, setFilter] = useState("");
  function readLogs(service: string) {
    void perform(async () => {
      const suffix = service ? "?service=" + encodeURIComponent(service) : "";
      const { data } = await api<{ content: string }>(path + "/logs" + suffix);
      setLogs(data.content); setFilter(service); open("logs");
    });
  }
  const timer = w?.type === "systemd_timer";
  const actionName = (name: string) => timer && name === "start" ? "启用计划" : timer && name === "stop" ? "停用计划" : actionLabels[name];
  const control = (name: string) => <button key={name} className="button" disabled={disabled || (name !== "stop" && !!w?.start_block_reason)}
    onClick={() => action(name)}><Icon name={name === "stop" ? "pause" : name === "restart" ? "refresh" : "play"} size={14} />{actionName(name)}</button>;

  return <section className="panel resources-panel instance-panel">
    <header className="resources-toolbar"><h2>{w?.name ?? "工作负载详情"}</h2>
      {w && !readOnly && <a className="button" href={`#/servers/${encodeURIComponent(w.server_id)}/files/${encodeURIComponent(id)}`}>打开目录</a>}
      <a className="button" href="#/workloads"><Icon name="arrow-left" size={16} />返回列表</a></header>
    <ErrorNotice error={error ?? query.error} />
    {w && <>
      <div className="instance-meta"><Badge value={w.observed_state} label={label(w)} />
        <span>{kinds[w.type]} · {w.slug}</span>
        <a className="resources-link" href={"#/project-templates/" + encodeURIComponent(w.template_id ?? w.template_name)}><Icon name="package" size={15} />{w.template_name}</a>
        <a className="resources-link" href={"#/servers/" + encodeURIComponent(w.server_id)}><Icon name="server" size={15} />{w.server_id}</a>
      </div>
      <Versions item={w} />
      <dl className="instance-summary">
        <div><dt>配置修订</dt><dd>{w.config_revision} · 已发布 {w.deployed_revision || "—"} {w.has_pending_changes && <Badge value="pending" label="配置待部署" />}</dd></div>
        <div><dt>期望状态</dt><dd>{timer ? w.desired_state === "enabled" ? "启用计划" : "停用计划" : w.desired_state === "running" ? "运行" : "停止"}</dd></div>
        <div><dt>最近观测</dt><dd>{formatDate(w.last_synced_at)}</dd></div>
        {compose ? <div><dt>Compose 文件</dt><dd><code>{w.spec_json.compose_file}</code> · 操作应用于整个项目</dd></div> : <>
          <div><dt>{w.type === "binary" ? "程序" : "命令"}</dt><dd><code>{w.spec_json.executable ?? w.spec_json.exec_start}</code></dd></div>
          <div><dt>工作目录</dt><dd><code>{w.spec_json.working_dir}</code></dd></div>
        </>}
        {timer && <div><dt>{w.spec_json.schedule_type === "cron" ? "Cron" : "OnCalendar"}</dt>
          <dd><code>{w.spec_json.schedule}</code> · {w.spec_json.persistent ? "错过后补跑" : "不补跑"}</dd></div>}
        {w.description && <div className="description"><dt>备注</dt><dd>{w.description}</dd></div>}
      </dl>
      {validated && <p role="status">已按版本 {validated} 校验并保存。</p>}
      {compose && live && <ComposeServices item={w} />}
      {w.initial_backup && <RestoreStatus api={api} refresh={refresh + revision} selectedId={id} readOnly={disabled} />}
      {w.start_block_reason && <p className="project-warning" role="alert">
        {w.start_block_reason === "sync_incomplete" ? "同步未完成" : "无法核实已发布配置"}
        {w.sync_target_version && " · 目标版本 " + w.sync_target_version}，请重新部署后再{timer ? "启用计划或立即触发" : "启动或重启"}。
      </p>}
      <div className="resources-actions instance-controls">
        <button ref={deployTrigger} className="button primary" disabled={disabled || w.initial_backup?.phase === "abandoned"} onClick={() => void perform(async () => {
          review((await api<Preview>(path + "/deploy-preview", { method: "POST" })).data); open("preview");
        })}><Icon name="upload-cloud" size={16} />预览部署</button>
        <button className="button" disabled={busy || readOnly || w.server_deleting} onClick={() => open("edit")}><Icon name="pencil" size={15} />编辑配置</button>
        {live && <>
          <button className="button" disabled={disabled} onClick={() => open("backup")}>备份</button>
          {["start", "stop", timer ? "trigger" : "restart"].map(control)}
          <button className="button" disabled={busy || readOnly || w.server_deleting} onClick={() => void perform(async () => {
            query.replace((await api<ProjectWorkload>(path + "/sync", { method: "POST" })).data);
          })}>刷新状态</button>
          <button ref={logsTrigger} className="button" disabled={busy} onClick={() => readLogs("")}><Icon name="terminal" size={16} />查看日志</button>
        </>}
        <button className="button danger" disabled={disabled} onClick={() => void perform(async () => {
          if (!w.remote_touched) return open("delete");
          const { data } = await api<{ backup_impact: BackupImpact; confirm_token?: string }>(path + "/remove-preview", { method: "POST" });
          setRemoveToken(data.confirm_token);
          setImpact(data.backup_impact); open("remove");
        })}>
          {w.remote_touched ? "卸载" : "删除草稿"}</button>
      </div>
      {busy && <p role="status">正在核对目标状态…</p>}
      {(receipt || task) && <div className="project-progress" role="status">
        <a className="resources-link" href={"#/tasks/" + (receipt?.id ?? task?.id)}>
          {receipt ? "任务执行中" : task && actionName(task.action) + (task.status === "succeeded" ? "成功" : "失败")}
        </a>
        {task?.error_details?.timer_shutdown && <TimerShutdown result={task.error_details.timer_shutdown} />}
        {task?.error_message && <p>{task.error_message} {task.error_details?.version} {task.error_details?.service} {task.error_details?.path}</p>}
        {task?.error_details?.reason === "preview_stale" && <p>目标范围已变化，请重新预览部署。</p>}
      </div>}
      {dialog === "backup" && <BackupDialog api={api} id={id} close={close} join={value => { assign(value); open("assign"); }} />}
      {dialog === "assign" && assignment && <AssignmentDialog api={api} assignment={assignment} close={close} />}
      {dialog === "edit" && <ProjectEditor item={w} api={api} close={close} saved={item => {
        query.replace(item); setValidated(item.validated_version); close();
      }} />}
      {dialog === "preview" && plan && <Dialog sheet trigger={deployTrigger} title="部署预览" busy={busy} close={close}>
        <div className="dialog-body"><Review plan={plan} compose={compose} /></div>
        <footer className="dialog-actions"><button className="button" disabled={busy} onClick={close}>取消</button>
          {plan.deploy_token && !plan.conflicts.length && <button className="button primary" disabled={busy}
            onClick={() => action("deploy", { deploy_token: plan.deploy_token })}>确认部署</button>}</footer>
      </Dialog>}
      {dialog === "logs" && <Dialog sheet trigger={logsTrigger} title="服务日志" busy={busy} close={close}>
        <div className="dialog-body">
          {compose && <label className="field">筛选服务<select disabled={busy} value={filter} onChange={event => readLogs(event.target.value)}>
            <option value="">全部服务</option>{w.compose_services?.map(s => <option key={s.service}>{s.service}</option>)}
          </select></label>}
          <pre className="resources-output mono">{logs || "暂无日志"}</pre>
        </div>
      </Dialog>}
      {dialog === "delete" && <Dialog title="删除草稿" busy={busy} close={close}>
        <div className="dialog-body"><p>删除「{w.name}」的配置并释放项目模板引用。</p></div>
        <footer className="dialog-actions"><button className="button" disabled={busy} onClick={close}>取消</button>
          <button className="button danger" disabled={busy} onClick={() => void perform(async () => {
            await api(path, { method: "DELETE" }); window.location.hash = "/workloads";
          })}>确认删除</button></footer></Dialog>}
      {dialog === "remove" && <Dialog title={"卸载 " + w.name} busy={busy} close={close}>
        <div className="dialog-body">
          {compose && <p>两种卸载方式均保留 Docker 卷、外部挂载来源和镜像。</p>}
          {!w.uninstalled && <p>保留运行数据卸载会移除服务和模板文件，保留独立运行数据、配置和模板关联，之后可重新部署。</p>}
          <p className="project-warning">完全卸载会删除实例目录内的运行数据和工作负载记录，无法撤销。</p>
          <BackupConsequences impact={impact} />
        </div>
        <footer className="dialog-actions">
          <button className="button" disabled={busy} onClick={close}>取消</button>
          {!w.uninstalled && <button className="button" disabled={busy} onClick={() => action("remove", { remove_mode: "keep_data" })}>保留运行数据卸载</button>}
          <button className="button danger" disabled={busy || !!impact?.active_claims || (!!impact?.retained_records || !!impact?.affected_plans) && !removeToken}
            onClick={() => action("remove", { remove_mode: "full", confirm_token: removeToken })}>完全卸载</button>
        </footer></Dialog>}
    </>}
  </section>;
}
