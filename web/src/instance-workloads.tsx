import { useNotify } from "./notifications";
import { useCallback, useEffect, useId, useRef, useState, type ReactNode } from "react";
import { ApiError, jsonBody } from "./api";
import type { Api } from "./api";
import { ProjectEditor, kinds } from "./instance-editor";
import type { ProjectWorkload } from "./instance-editor";
import { Dialog } from "./projects";
import { BackupConsequences, BackupDialog, WorkloadRecords, type BackupImpact } from "./backup-workload";
import { RestoreStatus, type InitialBackup } from "./backup-restore";
import { Scope, backupRoute, describe } from "./backup-common";
import { AssignmentDialog, type Assignment } from "./backup-plan-editor";
import { useQuery } from "./query";
import { ResourceTable, useResource } from "./resources";
import type { Server, Task } from "./types";
import { TimerShutdown, actionLabels, Badge, Empty, ErrorNotice, FilterToggle, formatDate, Icon, SearchField } from "./ui";
import "./instance-workloads.css";

type Props = { api: Api; selectedId?: string; refresh: number; readOnly?: boolean };
type Change = { path?: string; version?: number; message?: string; reason?: string };
type Preview = {
  restore?: InitialBackup & Record<string, unknown>;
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
      <p>已绑定备份 <code>{plan.restore.backup_id}</code> · 目标模板 {plan.template_name} · 版本 {plan.restore.target_version}</p>
      <p>恢复模式：{plan.restore.restore_mode === "script" ? "执行 restore.sh（script）" : "安全解压（extract）"}
        {plan.restore.extract_subdir && <> · 解压目录 <code>{plan.restore.extract_subdir}</code></>}</p>
      <ol><li>部署模板文件（不启动）</li><li>上传并校验备份</li><li>执行恢复脚本或安全解压</li><li>成功后启动服务</li></ol>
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
const containerStates: Record<string, string> = {
  running: "运行中", exited: "已退出", created: "已创建", restarting: "重启中",
  paused: "已暂停", dead: "异常退出", removing: "删除中", stopped: "已停止",
};
function ComposeServices({ item }: { item: ProjectWorkload }) {
  const services = item.compose_services;
  if (!services || item.observed_state === "server_offline" || item.observed_state === "unknown")
    return <p className="muted">暂无有效的容器观测</p>;
  if (!services.length) return <p className="muted">当前项目没有服务</p>;
  return <div className="compose-services">
    <table aria-label="服务与容器">
      <thead><tr>{["服务 / 容器", "状态", "健康检查", "退出码"].map(name => <th scope="col" key={name}>{name}</th>)}</tr></thead>
      <tbody>{services.map(group => group.containers.length ? group.containers.map(c =>
        <tr key={c.name}><th scope="row">{group.service}<code>{c.name}</code></th>
          <td><Badge value={c.completed ? "succeeded" : c.state === "dead" ? "failed" : c.state} label={c.completed ? "已完成" : containerStates[c.state] ?? c.state} /></td>
          <td>{c.health ? health[c.health] : "未知"}</td><td>{c.exit_code ?? "—"}</td></tr>)
        : <tr key={group.service}><th scope="row">{group.service}</th><td colSpan={3}>暂无容器</td></tr>)}</tbody>
    </table>
  </div>;
}

function DeploymentVersions({ item }: { item: ProjectWorkload }) {
  const { latest_version: latest, synced_version: synced, deployed_version: deployed } = item;
  const syncDiff = latest != null && synced != null && latest !== synced;
  const deployDiff = synced != null && deployed != null && synced !== deployed;
  const unknown = latest == null || synced == null || deployed == null;
  return <>
    {syncDiff && <p className="workload-version-warning"><Icon name="circle-alert" size={16} />最新登记的版本与完整同步的版本不同。</p>}
    {deployDiff && <p className="workload-version-warning"><Icon name="circle-alert" size={16} />完整同步的版本与上次成功部署的版本不同。</p>}
    {unknown && <p className="muted">部分版本未知，无法确认全部版本一致。</p>}
    {!unknown && !syncDiff && !deployDiff && <p className="workload-version-ok"><Icon name="circle-check" size={16} />登记、同步与部署版本一致</p>}
    {item.has_pending_changes && <Badge value="pending" label="配置待部署" />}
    <dl className="workload-facts">
      <div><dt>最新登记</dt><dd><code>{latest ?? "未知"}</code></dd></div>
      <div><dt>完整同步</dt><dd data-different={syncDiff}><code>{synced ?? "未知"}</code></dd></div>
      <div><dt>成功部署</dt><dd data-different={deployDiff}><code>{deployed ?? "未知"}</code></dd></div>
      <div><dt>配置修订</dt><dd>{item.config_revision ?? "未知"}</dd></div>
      <div><dt>已发布修订</dt><dd>{item.deployed_revision || "—"}</dd></div>
    </dl>
  </>;
}

function DetailCard({ title, className = "", action, children }: { title: string; className?: string; action?: ReactNode; children: ReactNode }) {
  return <section className={"panel workload-card " + className}>
    <header><h2>{title}</h2>{action}</header>
    {children}
  </section>;
}

function WorkloadMenu({ live, disabled, remote, onBackup, onRemove, trigger }: {
  live: boolean; disabled?: boolean; remote: boolean; onBackup: () => void; onRemove: () => void;
  trigger: React.RefObject<HTMLButtonElement | null>;
}) {
  const [opened, setOpened] = useState(false);
  const root = useRef<HTMLDivElement>(null);
  const menu = useRef<HTMLDivElement>(null);
  const menuId = useId();
  const items = () => Array.from(menu.current?.querySelectorAll<HTMLButtonElement>("button:not(:disabled)") ?? []);
  useEffect(() => {
    if (!opened) return;
    (items()[0] ?? menu.current)?.focus();
    const dismiss = (event: PointerEvent) => {
      if (!root.current?.contains(event.target as Node)) setOpened(false);
    };
    document.addEventListener("pointerdown", dismiss);
    return () => document.removeEventListener("pointerdown", dismiss);
  }, [opened]);
  function choose(action: () => void) {
    setOpened(false); trigger.current?.focus(); action();
  }
  return <div ref={root} className="workload-more" onBlur={event => {
    if (!event.currentTarget.contains(event.relatedTarget)) setOpened(false);
  }}>
    <button ref={trigger} type="button" className="button" aria-label="更多操作" aria-haspopup="menu"
      aria-expanded={opened} aria-controls={opened ? menuId : undefined} onClick={() => setOpened(!opened)}
      onKeyDown={event => { if (event.key === "ArrowDown") { event.preventDefault(); setOpened(true); } }}>
      <Icon name="ellipsis" size={18} />
    </button>
    {opened && <div id={menuId} ref={menu} role="menu" tabIndex={-1} aria-label="更多操作" className="workload-menu"
      onKeyDown={event => {
        if (event.key === "Escape") { event.preventDefault(); setOpened(false); trigger.current?.focus(); return; }
        const all = items(), index = all.indexOf(document.activeElement as HTMLButtonElement);
        const next = event.key === "ArrowDown" ? (index + 1) % all.length : event.key === "ArrowUp" ? (index - 1 + all.length) % all.length
          : event.key === "Home" ? 0 : event.key === "End" ? all.length - 1 : -1;
        if (next >= 0) { event.preventDefault(); all[next]?.focus(); }
      }}>
      {live && <button role="menuitem" type="button" disabled={disabled} onClick={() => choose(onBackup)}><Icon name="database" size={15} />备份</button>}
      <button role="menuitem" type="button" disabled={disabled} className="workload-remove" onClick={() => choose(onRemove)}>
        <Icon name="trash" size={15} />{remote ? "卸载" : "删除草稿"}
      </button>
    </div>}
  </div>;
}

function LogsPanel({ api, path, item }: { api: Api; path: string; item: ProjectWorkload }) {
  const [service, setService] = useState("");
  const query = useResource<{ content: string }>(api, path + "/logs" + (service ? "?service=" + encodeURIComponent(service) : ""), 0);
  return <div className="workload-log-content">
    <div className="resources-actions">
      {item.type === "docker_compose" && <label className="field">筛选服务<select value={service}
        onChange={event => setService(event.target.value)}>
        <option value="">全部服务</option>{item.compose_services?.map(s => <option key={s.service}>{s.service}</option>)}
      </select></label>}
      <button className="button" onClick={query.reload} disabled={query.pending}><Icon name="refresh" size={15} />{query.error ? "重新读取" : "刷新日志"}</button>
    </div>
    <ErrorNotice error={query.error?.cause} />
    {query.pending && <p role="status">正在读取日志…</p>}
    {!query.pending && !query.error && <pre className="resources-output mono">{query.result?.data?.content || "暂无日志"}</pre>}
  </div>;
}

function RecentLogs({ api, path, openLogs }: { api: Api; path: string; openLogs: () => void }) {
  const [loaded, setLoaded] = useState(false);
  return <DetailCard title="近期日志" className="workload-logs-card" action={<button className="button" onClick={openLogs}>
    查看全部<Icon name="arrow-right" size={15} /></button>}>
    {loaded ? <RecentLogContent api={api} path={path} /> : <>
      <p className="muted">按需读取最近 20 行目标机日志。</p>
      <button className="button" onClick={() => setLoaded(true)}>读取近期日志</button>
    </>}
  </DetailCard>;
}

function RecentLogContent({ api, path }: { api: Api; path: string }) {
  const query = useResource<{ content: string }>(api, path + "/logs?lines=20", 0);
  return <>
    <ErrorNotice error={query.error?.cause} />
    {query.pending && <p role="status">正在读取近期日志…</p>}
    {!query.pending && !query.error && <pre className="resources-output workload-recent-log mono">{query.result?.data?.content || "暂无日志"}</pre>}
    <button className="button" disabled={query.pending} onClick={query.reload}>{query.error ? "重新读取" : "刷新近期日志"}</button>
  </>;
}

function DeploymentHistory({ api, id, refresh }: { api: Api; id: string; refresh: number }) {
  const query = useResource<Task[]>(api, "/tasks?workload_id=" + encodeURIComponent(id) + "&limit=20&offset=0", refresh);
  const tasks = query.result?.data.filter(t => t.action === "deploy") ?? [];
  return <DetailCard title="部署记录" action={<button className="button" disabled={query.pending} onClick={query.reload}>
    <Icon name="refresh" size={15} />{query.error ? "重新读取" : "刷新记录"}</button>}>
    <p className="muted">最近 20 项工作负载任务中的部署记录。<a href="#/tasks">查看全部任务</a></p>
    <ErrorNotice error={query.error?.cause} />
    {query.pending && <p role="status">正在读取部署记录…</p>}
    {!query.pending && !query.error && (tasks.length ? <ResourceTable label="部署记录" columns={["任务", "目标版本", "状态", "创建时间"]}>
      {tasks.map(t => <tr key={t.id}><td><a href={"#/tasks/" + encodeURIComponent(t.id)}>查看部署任务</a></td>
        <td><code>{t.target_version ?? "未知"}</code></td><td><Badge value={t.status} /></td><td>{formatDate(t.created_at)}</td></tr>)}
    </ResourceTable> : <Empty title="最近任务暂无部署记录" />)}
  </DetailCard>;
}

function Detail({ api, refresh, readOnly, id }: Props & { id: string }) {
  const path = pathFor(id);
  const [revision, update] = useState(0);
  const query = useQuery(useCallback(async (signal: AbortSignal) =>
    (await api<ProjectWorkload>(path, { signal })).data, [api, path]), refresh + "/" + revision);
  const w = query.data;
  const serverId = w?.server_id;
  const servers = useQuery(useCallback(async (signal: AbortSignal) =>
    serverId ? (await api<Server[]>("/servers", { signal })).data : [], [api, serverId]), refresh);
  const server = Array.isArray(servers.data) ? servers.data.find(s => s.id === serverId) : undefined;
  const deployTrigger = useRef<HTMLButtonElement>(null);
  const logsTrigger = useRef<HTMLButtonElement>(null);
  const moreTrigger = useRef<HTMLButtonElement>(null);
  const [tab, selectTab] = useState("overview");
  const tabId = useId();
  const tabsRef = useRef<HTMLDivElement>(null);
  const [dialog, open] = useState("");
  const [assignment, assign] = useState<Assignment>();
  const [plan, review] = useState<Preview>();
  const expectedRestore = w?.initial_backup?.phase === "bound" ? w.initial_backup : undefined;
  const restoreMismatch = !!expectedRestore && !!plan && (
    plan.restore?.backup_id !== expectedRestore.backup_id ||
    plan.restore?.target_version !== expectedRestore.target_version ||
    plan.target_version !== expectedRestore.target_version ||
    plan.restore?.restore_mode !== expectedRestore.restore_mode ||
    (plan.restore?.extract_subdir ?? "") !== (expectedRestore.extract_subdir ?? "")
  );
  const [impact, setImpact] = useState<BackupImpact>();
  const [removeToken, setRemoveToken] = useState<string>();
  const [error, setError] = useState<unknown>();
  const [busy, setBusy] = useState(false);
  const [receipt, track] = useState<{ id: string; full: boolean }>();
  const [task, show] = useState<Task>();
  const notify = useNotify();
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
          const name = data.action === "start" && w?.type === "systemd_timer" ? "启用计划"
            : data.action === "stop" && w?.type === "systemd_timer" ? "停用计划" : actionLabels[data.action] ?? "任务";
          notify({ title: name + (data.status === "succeeded" ? "成功" : "失败"),
            tone: data.status === "succeeded" ? "green" : "red", detail: data.status === "succeeded" ? w?.name : [w?.name, data.error_message, data.error_details?.version, data.error_details?.service, data.error_details?.path].filter(Boolean).join(" · "),
            href: "#/tasks/" + encodeURIComponent(data.id), onceKey: "task:" + data.id + ":terminal" });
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
  }, [api, receipt, notify]);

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
      open(""); review(undefined); show(undefined);
      notify({ title: actionName(name) + "请求已受理", tone: "blue", detail: w?.name,
        href: "#/tasks/" + encodeURIComponent(data.task_id), onceKey: "task:" + data.task_id + ":accepted" });
      track({ id: data.task_id, full: body?.remove_mode === "full" });
    });
  }
  const close = () => open("");
  const compose = w?.type === "docker_compose";
  const timer = w?.type === "systemd_timer";
  const actionName = (name: string) => timer && name === "start" ? "启用计划" : timer && name === "stop" ? "停用计划" : actionLabels[name];
  const control = (name: string) => <button key={name} className="button" disabled={disabled || (name !== "stop" && !!w?.start_block_reason)}
    onClick={() => action(name)}><Icon name={name === "stop" ? "pause" : name === "restart" ? "refresh" : "play"} size={14} />{actionName(name)}</button>;

  const tabs = [["overview", "概览"], ...(compose && live ? [["services", "服务与容器"]] : []),
    ["deployments", "部署记录"], ...(live ? [["logs", "日志"]] : []), ...(w?.remote_touched ? [["backups", "备份"]] : [])];
  const currentTab = tabs.some(([key]) => key === tab) ? tab : "overview";
  const remove = () => void perform(async () => {
    if (!w?.remote_touched) return open("delete");
    const { data } = await api<{ backup_impact: BackupImpact; confirm_token?: string }>(path + "/remove-preview", { method: "POST" });
    setRemoveToken(data.confirm_token); setImpact(data.backup_impact); open("remove");
  });
  const servicePanel = w && compose && live ? <DetailCard title="服务与容器" className="workload-services-card">
    <ComposeServices item={w} />
  </DetailCard> : null;
  return <section className="collection instance-panel workload-detail">
    <a className="workload-back resources-link" href="#/workloads"><Icon name="arrow-left" size={16} />返回列表</a>
    <header className="workload-heading">
      <div className="workload-identity">
        <div><h2>{w?.name ?? "工作负载详情"}</h2>{w && <Badge value={w.observed_state} label={label(w)} />}</div>
        {w && <p className="muted">{kinds[w.type]} · <code>{w.slug}</code></p>}
      </div>
      {w && <div className="workload-heading-actions">
        {live && <button ref={logsTrigger} className="button" disabled={busy} onClick={() => open("logs")}><Icon name="terminal" size={16} />查看日志</button>}
        <button className="button" disabled={busy || readOnly || w.server_deleting} onClick={() => open("edit")}><Icon name="pencil" size={15} />编辑配置</button>
        <button ref={deployTrigger} className="button primary" disabled={disabled || w.initial_backup?.phase === "abandoned"} onClick={() => void perform(async () => {
          review((await api<Preview>(path + "/deploy-preview", { method: "POST" })).data); open("preview");
        })}><Icon name="upload-cloud" size={16} />{receipt ? "任务执行中" : busy ? "正在核对…" : "预览部署"}</button>
        <WorkloadMenu live={!!live} remote={!!w.remote_touched} disabled={disabled} trigger={moreTrigger}
          onBackup={() => open("backup")} onRemove={remove} />
      </div>}
    </header>
    <ErrorNotice error={error ?? query.error} />
    {query.loading && !w && <p role="status">正在读取工作负载…</p>}
    {w && <>
      {w.initial_backup && <RestoreStatus api={api} refresh={refresh + revision} selectedId={id} readOnly={disabled} />}
      {w.start_block_reason && <p className="project-warning" role="alert">
        {w.start_block_reason === "sync_incomplete" ? "同步未完成" : "无法核实已发布配置"}
        {w.sync_target_version && " · 目标版本 " + w.sync_target_version}，请重新部署后再{timer ? "启用计划或立即触发" : "启动或重启"}。
      </p>}
      {task?.status === "failed" && (task.error_details?.timer_shutdown || task.error_details?.reason === "preview_stale") && <div className="project-progress" role="alert">
        <a className="resources-link" href={"#/tasks/" + encodeURIComponent(task.id)}>查看失败任务及处理原因</a>
        {task?.error_details?.timer_shutdown && <TimerShutdown result={task.error_details.timer_shutdown} />}
        {task?.error_message && <p>{task.error_message} {task.error_details?.version} {task.error_details?.service} {task.error_details?.path}</p>}
        {task?.error_details?.reason === "preview_stale" && <p>目标范围已变化，请重新预览部署。</p>}
      </div>}
      <div ref={tabsRef} className="workload-tabs" role="tablist" aria-label="工作负载详情">
        {tabs.map(([key, name], index) => <button type="button" key={key} role="tab" id={tabId + "-" + key}
          aria-selected={currentTab === key} aria-controls={tabId + "-panel"} tabIndex={currentTab === key ? 0 : -1}
          onClick={() => selectTab(key)} onKeyDown={event => {
            const target = event.key === "ArrowRight" ? (index + 1) % tabs.length : event.key === "ArrowLeft" ? (index - 1 + tabs.length) % tabs.length
              : event.key === "Home" ? 0 : event.key === "End" ? tabs.length - 1 : -1;
            if (target < 0) return;
            event.preventDefault(); selectTab(tabs[target][0]);
            tabsRef.current?.querySelectorAll<HTMLButtonElement>('[role="tab"]')[target]?.focus();
          }}>{name}</button>)}
      </div>
      <div id={tabId + "-panel"} role="tabpanel" tabIndex={0} aria-labelledby={tabId + "-" + currentTab}>
        {currentTab === "overview" && <div className="workload-overview">
          <div className="workload-main-column">
            <DetailCard title="运行状态" className="workload-runtime-card" action={live && <button className="button" disabled={busy || readOnly || w.server_deleting} onClick={() => void perform(async () => {
              query.replace((await api<ProjectWorkload>(path + "/sync", { method: "POST" })).data);
              notify({ title: "状态已刷新", tone: "green", detail: w.name });
            })}><Icon name="refresh" size={15} />刷新状态</button>}>
              <dl className="workload-runtime">
                <div><dt>当前状态</dt><dd><Badge value={w.observed_state} label={label(w)} /></dd></div>
                <div><dt>期望状态</dt><dd>{timer ? w.desired_state === "enabled" ? "启用计划" : "停用计划" : w.desired_state === "running" ? "运行" : "停止"}</dd></div>
                <div><dt>最近观测</dt><dd>{formatDate(w.last_synced_at)}</dd></div>
              </dl>
              {live && <div className="workload-runtime-actions">
                {["start", "stop", timer ? "trigger" : "restart"].map(control)}
                {compose && <p className="muted">操作应用于整个项目</p>}
              </div>}
            </DetailCard>
            {servicePanel}
            {live && <RecentLogs api={api} path={path} openLogs={() => { selectTab("logs"); document.getElementById(tabId + "-logs")?.focus(); }} />}
          </div>
          <div className="workload-side-column">
            <DetailCard title="基本信息" className="workload-info-card">
              <dl className="workload-facts">
                <div><dt>服务器</dt><dd><a className="resources-link" href={"#/servers/" + encodeURIComponent(w.server_id)}>{server?.name || w.server_id}</a>
                  {server?.name && server.name !== w.server_id && <code className="muted workload-server-id">{w.server_id}</code>}</dd></div>
                <div><dt>项目模板</dt><dd><a className="resources-link" href={"#/project-templates/" + encodeURIComponent(w.template_id ?? w.template_name)}>{w.template_name}</a></dd></div>
                <div><dt>类型</dt><dd>{kinds[w.type]}</dd></div>
                <div><dt>标识</dt><dd><code>{w.slug}</code></dd></div>
                {compose ? <div><dt>Compose 文件</dt><dd><code>{w.spec_json.compose_file}</code></dd></div> : <>
                  <div><dt>{w.type === "binary" ? "程序" : "命令"}</dt><dd><code>{w.spec_json.executable ?? w.spec_json.exec_start}</code></dd></div>
                  <div><dt>工作目录</dt><dd><code>{w.spec_json.working_dir}</code></dd></div>
                </>}
                {timer && <div><dt>{w.spec_json.schedule_type === "cron" ? "Cron" : "OnCalendar"}</dt>
                  <dd><code>{w.spec_json.schedule}</code> · {w.spec_json.persistent ? "错过后补跑" : "不补跑"}</dd></div>}
                {w.description && <div><dt>备注</dt><dd>{w.description}</dd></div>}
              </dl>
              {!readOnly && <a className="button" href={`#/servers/${encodeURIComponent(w.server_id)}/files/${encodeURIComponent(id)}`}>打开目录<Icon name="arrow-up-right" size={15} /></a>}
            </DetailCard>
            <DetailCard title="部署信息" className="workload-versions-card"><DeploymentVersions item={w} /></DetailCard>
          </div>
        </div>}
        {currentTab === "services" && servicePanel}
        {currentTab === "deployments" && <DeploymentHistory api={api} id={id} refresh={refresh + revision} />}
        {currentTab === "logs" && <DetailCard title="运行日志"><LogsPanel api={api} path={path} item={w} /></DetailCard>}
        {currentTab === "backups" && <DetailCard title="备份记录" action={live && <button className="button" disabled={disabled} onClick={() => open("backup")}>管理备份</button>}>
          <WorkloadRecords api={api} id={id} />
        </DetailCard>}
      </div>
      {dialog === "backup" && <BackupDialog api={api} id={id} close={close} join={value => { assign(value); open("assign"); }} />}
      {dialog === "assign" && assignment && <AssignmentDialog api={api} assignment={assignment} close={close} />}
      {dialog === "edit" && <ProjectEditor item={w} api={api} close={close} saved={item => {
        query.replace(item); notify({ title: "配置已保存", detail: "已按版本 " + item.validated_version + " 校验并保存。", tone: "green" }); close();
      }} />}
      {dialog === "preview" && plan && <Dialog sheet trigger={deployTrigger} title="部署预览" busy={busy} close={close}>
        <div className="dialog-body"><Review plan={plan} compose={compose} />
          {restoreMismatch && <p className="project-warning" role="alert">部署预览与已绑定的备份、目标版本或恢复方式不一致。请关闭预览并刷新实例后重新核对，不得按空实例部署。</p>}
        </div>
        <footer className="dialog-actions"><button className="button" disabled={busy} onClick={close}>取消</button>
          {plan.deploy_token && !plan.conflicts.length && !restoreMismatch && <button className="button primary" disabled={busy}
            onClick={() => action("deploy", { deploy_token: plan.deploy_token })}>确认部署</button>}</footer>
      </Dialog>}
      {dialog === "logs" && <Dialog sheet trigger={logsTrigger} title="服务日志" busy={false} close={close}>
        <div className="dialog-body"><LogsPanel api={api} path={path} item={w} /></div>
      </Dialog>}
      {dialog === "delete" && <Dialog trigger={moreTrigger} title="删除草稿" busy={busy} close={close}>
        <div className="dialog-body"><p>删除「{w.name}」的配置并释放项目模板引用。</p></div>
        <footer className="dialog-actions"><button className="button" disabled={busy} onClick={close}>取消</button>
          <button className="button danger" disabled={busy} onClick={() => void perform(async () => {
            await api(path, { method: "DELETE" }); notify({ title: "草稿已删除", tone: "green", detail: w.name }); window.location.hash = "/workloads";
          })}>确认删除</button></footer></Dialog>}
      {dialog === "remove" && <Dialog trigger={moreTrigger} title={"卸载 " + w.name} busy={busy} close={close}>
        <div className="dialog-body">
          {compose && <p>两种卸载方式均保留 Docker 卷、外部挂载来源和镜像。完全卸载仍会删除实例目录内普通运行数据；发现挂载或其他容器引用时停止清理。</p>}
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
