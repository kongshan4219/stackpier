import { useEffect, useState } from "react";
import type { Api, Envelope } from "./api";
import type { Project } from "./projects";
import { UsageChart } from "./usage-chart";
import type { Server, Task } from "./types";
import type { ProjectWorkload } from "./instance-editor";
import { deploymentHint } from "./deployment-hint";
import { actionLabels, Badge, Empty, ErrorNotice, formatDate, hostAddress, Icon } from "./ui";
import "./overview.css";

interface Snapshot {
  servers?: Server[];
  workloads?: ProjectWorkload[];
  tasks?: Task[];
  templates?: Project[];
  running?: number;
  queued?: number;
  errors: unknown[];
  readAt: Date;
}

function data<T>(result: PromiseSettledResult<Envelope<T>>) {
  return result.status === "fulfilled" ? result.value.data : undefined;
}

function total<T>(result: PromiseSettledResult<Envelope<T[]>>) {
  return result.status === "fulfilled" ? result.value.meta?.total ?? result.value.data.length : undefined;
}

function GettingStarted() {
  return <section className="panel start-guide" aria-label="开始使用">
    <div className="guide-intro">
      <span><Icon name="server" size={26} /></span>
      <h2>接入第一台服务器</h2>
      <p>在「服务器」中新建 Linux 主机并同步探测。启用监控后，这里会显示 CPU 和内存使用趋势。</p>
      <a className="button primary" href="#/servers">前往服务器<Icon name="arrow-right" size={16} /></a>
    </div>
    <div className="guide-links">
      <h3>部署应用</h3>
      <a href="#/project-templates"><Icon name="package" size={21} /><span>准备项目模板
        <small>上传项目目录，扫描并登记版本。</small></span><Icon name="chevron-right" /></a>
      <a href="#/workloads"><Icon name="layers" size={21} /><span>创建工作负载
        <small>选择模板与目标主机，保存草稿后预览部署。</small></span><Icon name="chevron-right" /></a>
      <a href="#/tasks"><Icon name="clipboard-list" size={21} /><span>查看任务记录
        <small>跟踪部署进度，查看执行结果和错误信息。</small></span><Icon name="chevron-right" /></a>
    </div>
  </section>;
}

export function Overview({ api, refresh }: { api: Api; refresh: number }) {
  const [snapshot, setSnapshot] = useState<Snapshot>();

  useEffect(() => {
    const controller = new AbortController();
    const options = { signal: controller.signal };
    Promise.allSettled([
      api<Server[]>("/servers", options), api<ProjectWorkload[]>("/workloads", options),
      api<Project[]>("/project-templates", options), api<Task[]>("/tasks?limit=5", options),
      api<Task[]>("/tasks?limit=1&status=running", options), api<Task[]>("/tasks?limit=1&status=pending", options),
    ]).then((results) => {
      if (controller.signal.aborted) return;
      const [servers, workloads, templates, tasks, runningResult, pendingResult] = results;
      const running = total(runningResult);
      const pending = total(pendingResult);
      setSnapshot({
        readAt: new Date(),
        servers: data(servers), workloads: data(workloads), tasks: data(tasks), templates: data(templates), running, queued: pending,
        errors: results.flatMap((result) => result.status === "rejected" ? [result.reason] : []),
      });
    });
    return () => controller.abort();
  }, [api, refresh]);

  const servers = snapshot?.servers;
  const workloads = snapshot?.workloads;
  const online = servers?.filter((server) => server.status === "online").length;
  const templates = snapshot?.templates;
  const offline = servers?.filter(s => s.status === "offline");
  const unknown = servers?.filter(s => s.status === "unknown");
  const pending = workloads?.flatMap(w => {
    const label = deploymentHint(w);
    return label ? [{ ...w, label }] : [];
  });
  const running = snapshot?.running;
  const queued = snapshot?.queued;
  const empty = servers?.length === 0 && workloads?.length === 0 && snapshot?.tasks?.length === 0
    && templates?.length === 0 && running === 0 && queued === 0;
  if (empty) return <GettingStarted />;
  const stats = [
    { name: "服务器", number: servers?.length, route: "servers", icon: "server",
      info: servers && <><b>{online} 在线</b> · {offline?.length} 离线 · {unknown?.length} 待探测</> },
    { name: "工作负载", number: workloads?.length, route: "workloads", icon: "layers",
      info: workloads && <>{workloads.filter(w => ["running", "enabled"].includes(w.observed_state)).length} 运行或启用 · {pending?.length} 待部署</> },
    { name: "项目模板", number: templates?.length, route: "project-templates", icon: "package",
      info: templates && <>{templates.filter(t => t.latest_version != null).length} 已登记 · {templates.filter(t => t.has_updates).length} 有更新</> },
    { name: "进行中任务", number: running !== undefined && queued !== undefined ? running + queued : undefined,
      route: "tasks", icon: "activity", info: <>{running ?? "—"} 运行中 · {queued ?? "—"} 排队中</> },
  ];
  const counts = new Map<string, number>();
  for (const workload of workloads ?? []) counts.set(workload.server_id, (counts.get(workload.server_id) ?? 0) + 1);
  const attention = [
    ...offline?.map(s => ({ id: s.id, name: s.name, route: "servers", icon: "wifi-off", label: "服务器离线" })) ?? [],
    ...pending?.map(w => ({ id: w.id, name: w.name, route: "workloads", icon: "layers", label: w.label })) ?? [],
    ...unknown?.map(s => ({ id: s.id, name: s.name, route: "servers", icon: "radio", label: "待探测" })) ?? [],
  ];

  return <div className="overview" aria-busy={!snapshot}>
    <header className="page-heading"><h2>运行总览</h2>
      {snapshot && <time className="snapshot-time" dateTime={snapshot.readAt.toISOString()}>
        <Icon name="clock" size={14} />最近读取 {snapshot.readAt.toLocaleTimeString("zh-CN", { hour12: false })}</time>}
    </header>
    {snapshot?.errors[0] != null && <ErrorNotice error={snapshot.errors[0]} />}
    <section className="panel overview-stats" aria-label="资源统计">
      {stats.map(stat => <a key={stat.route} className="stat-card" data-stat={stat.route} href={"#/" + stat.route}>
        <span className="stat-label"><Icon name={stat.icon} size={16} />{stat.name}<Icon name="arrow-up-right" size={14} /></span>
        <strong>{stat.number ?? "—"}</strong>
        <span className="stat-note">{stat.info ?? "—"}</span>
      </a>)}
    </section>

    {snapshot && <div className="overview-grid">
      {servers?.length ? <UsageChart api={api} servers={servers} refresh={refresh} />
        : <section className="panel first-server"><Empty title={servers ? "接入第一台服务器" : "服务器数据暂不可用"}
            description={servers ? "接入 Linux 主机后，可以在这里查看 CPU 和内存使用趋势。" : undefined}>
            <a className="button primary" href="#/servers">前往服务器<Icon name="arrow-right" size={16} /></a>
          </Empty></section>}
      <section className="panel attention-panel" aria-label="待处理">
        <header className="panel-header"><h2>待处理</h2><span className="count">{servers && workloads ? attention.length : "—"}</span></header>
        {attention.length ? <ul className="overview-list">
          {attention.map(item => <li key={item.route + item.id}><a href={"#/" + item.route + "/" + encodeURIComponent(item.id)}>
            <span className="feed-marker" data-kind={item.icon}><Icon name={item.icon} size={17} /></span>
            <span className="feed-main"><strong>{item.name}</strong><small>{item.label}</small></span>
            <Icon name="chevron-right" size={17} />
          </a></li>)}
        </ul> : <Empty title={servers && workloads ? "暂无待处理事项" : "部分状态暂不可用"} />}
      </section>
      <section className="panel overview-hosts" aria-labelledby="overview-hosts">
        <div className="panel-header"><div><h2 id="overview-hosts">服务器状态</h2></div><a className="text-link" href="#/servers">查看全部<Icon name="arrow-right" size={15} /></a></div>
        {servers?.length ? <div className="table-scroll"><table className="data-table overview-table">
          <thead><tr><th scope="col">主机</th><th scope="col">状态</th><th scope="col">工作负载</th><th scope="col">最近连通</th></tr></thead>
          <tbody>{servers.slice(0, 5).map((server) => <tr className="detail-row" key={server.id}>
            <td><div className="resource-name"><span className="resource-icon"><Icon name="server" size={16} /></span><div><a href={"#/servers/" + encodeURIComponent(server.id)}>{server.name}</a><small className="mono">{hostAddress(server)}</small></div></div></td>
            <td><Badge value={server.status} /></td>
            <td className="tabular">{workloads ? counts.get(server.id) ?? 0 : "—"}</td>
            <td className="tabular muted">{formatDate(server.last_seen_at)}</td>
          </tr>)}</tbody>
        </table></div> : <Empty title={servers ? "还没有服务器" : "服务器数据暂不可用"} description={servers ? "在服务器页面接入要管理的 Linux 主机。" : undefined} />}
      </section>

      <section className="panel overview-tasks" aria-labelledby="overview-tasks">
        <div className="panel-header"><div><h2 id="overview-tasks">最近任务</h2></div><a className="text-link" href="#/tasks">查看全部<Icon name="arrow-right" size={15} /></a></div>
        {snapshot.tasks?.length ? <ul className="overview-list">
          {snapshot.tasks.map((task) => <li key={task.id}><a href={"#/tasks/" + encodeURIComponent(task.id)}>
            <span className="resource-icon"><Icon name={task.action === "deploy" ? "upload-cloud" : task.action === "restart" ? "refresh" : "activity"} size={16} /></span>
            <span className="feed-main"><strong>{task.payload_json?.workload_name ?? task.payload?.workload_name ?? task.workload_id ?? "工作负载"}</strong><small>{actionLabels[task.action] ?? task.action} · {formatDate(task.created_at)}</small></span>
            <Badge value={task.status} />
          </a></li>)}
        </ul> : <Empty title={snapshot.tasks ? "还没有任务" : "任务数据暂不可用"} />}
      </section>
    </div>}
  </div>;
}
