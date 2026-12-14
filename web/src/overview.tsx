import { useEffect, useState } from "react";
import type { Api, Envelope } from "./api";
import type { Server, Task, Workload } from "./types";
import { actionLabels, Badge, Empty, ErrorNotice, formatDate, Icon } from "./ui";

interface Snapshot {
  servers?: Server[];
  workloads?: Workload[];
  tasks?: Task[];
  artifactTotal?: number;
  activeTotal?: number;
  errors: unknown[];
}

function data<T>(result: PromiseSettledResult<Envelope<T>>) {
  return result.status === "fulfilled" ? result.value.data : undefined;
}

function total<T>(result: PromiseSettledResult<Envelope<T[]>>) {
  return result.status === "fulfilled" ? result.value.meta?.total ?? result.value.data.length : undefined;
}

export function Overview({ api, refresh }: { api: Api; refresh: number }) {
  const [snapshot, setSnapshot] = useState<Snapshot>();

  useEffect(() => {
    const controller = new AbortController();
    const options = { signal: controller.signal };
    Promise.allSettled([
      api<Server[]>("/servers", options), api<Workload[]>("/workloads", options),
      api<unknown[]>("/project-templates", options), api<Task[]>("/tasks?limit=5", options),
      api<Task[]>("/tasks?limit=1&status=running", options), api<Task[]>("/tasks?limit=1&status=pending", options),
    ]).then((results) => {
      if (controller.signal.aborted) return;
      const [servers, workloads, artifacts, tasks, runningResult, pendingResult] = results;
      const running = total(runningResult);
      const pending = total(pendingResult);
      setSnapshot({
        servers: data(servers), workloads: data(workloads), tasks: data(tasks), artifactTotal: total(artifacts),
        activeTotal: running !== undefined && pending !== undefined ? running + pending : undefined,
        errors: results.flatMap((result) => result.status === "rejected" ? [result.reason] : []),
      });
    });
    return () => controller.abort();
  }, [api, refresh]);

  const servers = snapshot?.servers;
  const workloads = snapshot?.workloads;
  const online = servers?.filter((server) => server.status === "online").length;
  const offline = servers?.filter((server) => server.status === "offline");
  const unknown = servers?.filter((server) => server.status === "unknown").length;
  const pending = workloads?.filter((workload) => workload.has_pending_changes);
  const stats = [
    { name: "服务器", number: servers?.length, info: online === undefined ? "受管主机" : online + " 台在线", icon: "server", tone: "indigo", route: "servers" },
    { name: "工作负载", number: workloads?.length, info: pending === undefined ? "部署与运行" : pending.length + " 项配置待部署", icon: "layers", tone: "blue", route: "workloads" },
    { name: "项目模板", number: snapshot?.artifactTotal, info: "目录与已登记版本", icon: "package", tone: "teal", route: "project-templates" },
    { name: "进行中任务", number: snapshot?.activeTotal, info: "排队与执行中的任务", icon: "activity", tone: "amber", route: "tasks" },
  ];
  const counts = new Map<string, number>();
  for (const workload of workloads ?? []) counts.set(workload.server_id, (counts.get(workload.server_id) ?? 0) + 1);

  return <div className="overview" aria-busy={!snapshot}>
    {snapshot?.errors[0] != null && <ErrorNotice error={snapshot.errors[0]} />}
    <section className="overview-hero" aria-label="服务器连接状态">
      <div className="hero-content">
        <span className="hero-label"><Icon name="activity" size={15} />服务器连接状态</span>
        <div className="hero-value"><strong>{online ?? "—"}</strong><span>/ {servers?.length ?? "—"} 台在线</span></div>
        <div className="hero-status"><span><i className="hero-dot offline" />离线 <b>{offline?.length ?? "—"}</b></span><span><i className="hero-dot unknown" />待探测 <b>{unknown ?? "—"}</b></span></div>
      </div>
      <div className="hero-art" aria-hidden="true">
        <div className="hero-orbit orbit-outer" /><div className="hero-orbit orbit-inner" />
        <div className="hero-node node-top" /><div className="hero-node node-bottom" /><div className="hero-node node-left" /><div className="hero-node node-right" />
        <div className="hero-server"><i /><i /><i /></div>
        <div className="hero-node node-center" />
      </div>
      <a className="hero-link" href="#/servers">查看服务器<Icon name="arrow-up-right" size={15} /></a>
    </section>

    <section className="overview-stats" aria-label="资源统计">
      {stats.map((stat) => <a key={stat.route} className="stat-card" href={"#/" + stat.route}>
        <div className="stat-top"><span className="stat-icon" data-color={stat.tone}><Icon name={stat.icon} size={19} /></span><Icon name="arrow-up-right" size={16} /></div>
        <span className="stat-label">{stat.name}</span>
        <strong>{stat.number ?? "—"}</strong>
        <span className="stat-note">{stat.info}</span>
      </a>)}
    </section>

    <div className="overview-grid">
      <section className="panel overview-hosts" aria-labelledby="overview-hosts">
        <div className="panel-header"><div><h2 id="overview-hosts">服务器</h2><p>连接状态与受管工作负载</p></div><a className="text-link" href="#/servers">查看全部<Icon name="arrow-right" size={15} /></a></div>
        {servers?.length ? <div className="table-scroll"><table className="data-table overview-table">
          <thead><tr><th scope="col">主机</th><th scope="col">连接状态</th><th scope="col">工作负载</th></tr></thead>
          <tbody>{servers.slice(0, 5).map((server) => <tr key={server.id}>
            <td><div className="resource-name"><span className="resource-icon"><Icon name="server" size={16} /></span><div><a href={"#/servers/" + encodeURIComponent(server.id)}>{server.name}</a><small className="mono">{server.host}:{server.port}</small></div></div></td>
            <td><Badge value={server.status} /></td>
            <td className="tabular">{workloads ? counts.get(server.id) ?? 0 : "—"}</td>
          </tr>)}</tbody>
        </table></div> : <Empty title={!snapshot ? "正在读取服务器" : servers ? "还没有服务器" : "服务器数据暂不可用"} description={servers ? "在服务器页面接入要管理的 Linux 主机。" : undefined} />}
      </section>

      <section className="panel overview-tasks" aria-labelledby="overview-tasks">
        <div className="panel-header"><div><h2 id="overview-tasks">最近任务</h2><p>最新的部署与运行操作</p></div><a className="text-link" href="#/tasks">查看全部<Icon name="arrow-right" size={15} /></a></div>
        {snapshot?.tasks?.length ? <ul className="task-feed">
          {snapshot.tasks.map((task) => <li key={task.id}><a href={"#/tasks/" + encodeURIComponent(task.id)}>
            <span className="feed-marker" data-status={task.status}><Icon name={task.status === "failed" ? "circle-alert" : task.status === "succeeded" ? "check" : "activity"} size={16} /></span>
            <span className="feed-main"><strong>{task.payload_json?.workload_name ?? task.payload?.workload_name ?? task.workload_id ?? "工作负载"}</strong><small>{actionLabels[task.action] ?? task.action} · {formatDate(task.created_at)}</small></span>
            <Badge value={task.status} />
          </a></li>)}
        </ul> : <Empty title={!snapshot ? "正在读取任务" : snapshot.tasks ? "还没有任务" : "任务数据暂不可用"} />}
      </section>
    </div>

    {!!(offline?.length || pending?.length) && <section className="panel attention-panel" aria-labelledby="attention-heading">
      <div className="panel-header"><div><h2 id="attention-heading">需要处理</h2></div></div>
      <ul className="attention-list">
        {offline?.map((server) => <li key={server.id}><Icon name="wifi-off" size={17} /><a href={"#/servers/" + encodeURIComponent(server.id)}>{server.name}</a><span>服务器离线</span></li>)}
        {pending?.map((workload) => <li key={workload.id}><Icon name="layers" size={17} /><a href={"#/workloads/" + encodeURIComponent(workload.id)}>{workload.name}</a><span>配置待部署</span></li>)}
      </ul>
    </section>}
  </div>;
}
