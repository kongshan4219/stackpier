import { useState } from "react";
import { Pagination } from "./backup-common";
import { label, Problem, route, running, State, useWrite, type Props, type Run, type Settings } from "./certificate-common";
import { ResourceTable, useResource } from "./resources";
import { Empty, ErrorNotice, formatDate, Icon } from "./ui";

const pollRuns = (data: Run[]) => data.some(running);
const filters = ["issue", "import", "renew", "configure", "check", "restore", "delete", "delete_version", "retry", "reconcile", "account_register", "account_update"];
const statuses = { pending: "排队中", running: "运行中", succeeded: "成功", skipped: "已跳过", needs_review: "待核实", failed: "失败" };

export function Runs({ api, refresh, selectedId }: Props) {
  const [filter, setFilter] = useState({ certificate_id: selectedId ?? "", action: "", status: "", from: "", to: "" });
  const [page, select] = useState(0);
  const params = new URLSearchParams({ limit: "20", offset: String(20 * page) });
  for (const [key, value] of Object.entries(filter)) {
    if (value) params.set(key, key === "from" || key === "to" ? new Date(value).toISOString() : value);
  }
  function update(change: Partial<typeof filter>) { setFilter({ ...filter, ...change }); select(0); }
  const query = useResource<Run[]>(api, "/certificate-runs?" + params, refresh, pollRuns);
  return <>
    <header className="resources-toolbar">
      <h2>执行记录</h2>
      <button className="button" disabled={query.pending} onClick={query.reload}><Icon name="refresh" size={15} />刷新</button>
    </header>
    <div className="resources-actions backup-filter">
      <label className="field">证书 ID<input value={filter.certificate_id} placeholder="全部证书" onChange={e => update({ certificate_id: e.target.value })} /></label>
      <label className="field">操作<select value={filter.action} onChange={e => update({ action: e.target.value })}>
        <option value="">全部操作</option>{filters.map(s => <option key={s} value={s}>{label(s)}</option>)}
      </select></label>
      <label className="field">状态<select value={filter.status} onChange={e => update({ status: e.target.value })}>
        <option value="">全部状态</option>{Object.entries(statuses).map(([s, text]) => <option key={s} value={s}>{text}</option>)}
      </select></label>
      <label className="field">起始时间<input type="datetime-local" value={filter.from} onChange={e => update({ from: e.target.value })} /></label>
      <label className="field">结束时间<input type="datetime-local" value={filter.to} onChange={e => update({ to: e.target.value })} /></label>
    </div>
    <ErrorNotice error={query.error?.cause} />
    {query.pending && <p role="status">正在读取执行记录…</p>}
    {!!query.result?.data.length && <ResourceTable label="证书执行记录" columns={["操作 / 执行 ID", "触发方式", "状态", "阶段", "开始时间", "DNS 清理"]}>
      {query.result.data.map(r => <tr key={r.id}>
        <td><a className="resources-link" href={route("runs", r.id)}>{label(r.action)}</a><small>{r.id}</small></td>
        <td>{label(r.trigger)}</td><td><State value={r.status} /></td><td>{label(r.stage)}{r.reason && <small>{label(r.reason)}</small>}</td>
        <td>{formatDate(r.started_at)}</td><td><State value={r.cleanup_state} /></td>
      </tr>)}
    </ResourceTable>}
    {!query.error && query.result?.data.length === 0 && <Empty title="没有匹配的执行" description="可调整筛选条件或提交证书操作。" />}
    <Pagination page={page} total={query.result?.meta?.total} select={select} />
  </>;
}

export function RunDetail({ api, refresh, selectedId, readOnly }: Props) {
  const path = "/certificate-runs/" + encodeURIComponent(selectedId!);
  const query = useResource<Run>(api, path, refresh, running);
  const r = query.result?.data;
  const write = useWrite(api);
  function resume(stage: string, action: "retry" | "reconcile") {
    void write.submit(path + "/" + action, { revision: r?.revision, stage }, result => {
      if (result.run_id) location.hash = route("runs", result.run_id);
    });
  }
  return <>
    <a className="resources-back" href={route("runs")}><Icon name="arrow-left" size={15} />返回执行记录</a>
    <ErrorNotice error={query.error?.cause} />
    <Problem error={write.error} />
    {query.pending && <p role="status">正在读取执行进度…</p>}
    {r && <section className="panel resources-panel">
      <header className="resources-toolbar"><div className="resources-actions">
        <h2>{label(r.action)}</h2><State value={r.status} />
      </div><div className="resources-actions">
        {r.certificate_id && !(r.action === "delete" && r.status === "succeeded") && <a href={route("list", r.certificate_id)}>查看证书</a>}
        {r.account_id && !r.certificate_id && <a href={route("accounts")}>查看账户</a>}
        <button className="button" onClick={query.reload}>刷新进度</button>
      </div></header>
      {running(r) && <p role="status">执行已受理，正在跟踪进度。关闭页面不会取消操作。</p>}
      {r.reason && <p className="project-warning">{label(r.reason)}</p>}
      <dl className="backup-stats">
        <div><dt>当前阶段</dt><dd>{label(r.stage)}</dd></div>
        <div><dt>开始时间</dt><dd>{formatDate(r.started_at)}</dd></div>
        <div><dt>结束时间</dt><dd>{formatDate(r.ended_at)}</dd></div>
        <div><dt>DNS 清理</dt><dd><State value={r.cleanup_state} /></dd></div>
        <div><dt>通知</dt><dd><State value={r.notification_state} /></dd></div>
        <div><dt>下次重试</dt><dd>{formatDate(r.next_retry_at)}</dd></div>
      </dl>
      <dl className="backup-scope">
        <div><dt>执行 ID</dt><dd><code>{r.id}</code></dd></div>
        {r.parent_run_id && <div><dt>原执行</dt><dd><a href={route("runs", r.parent_run_id)}>{r.parent_run_id}</a></dd></div>}
        {r.certificate_id && <div><dt>版本 ID 变化</dt><dd>{r.before_version_id || "—"} → {r.after_version_id || "—"}</dd></div>}
      </dl>
      <div className="resources-actions">
        {r.status === "needs_review" ? <button className="button primary" disabled={readOnly || write.busy || !!query.error}
          onClick={() => resume(r.stage, "reconcile")}>{write.pending ? "查询原请求" : "核实原执行"}</button>
          : r.retryable_stages?.map(stage => <button className="button" key={stage} disabled={readOnly || write.busy || !!query.error}
            onClick={() => resume(stage, "retry")}>{write.pending ? "查询原请求" : "重试" + label(stage)}</button>)}
      </div>
      {!!r.stages?.length && <ResourceTable label="分阶段结果" columns={["阶段", "域名", "状态"]}>
        {r.stages.map((s, i) => <tr key={i}><td>{label(s.stage)}</td><td>{s.domain || "—"}</td><td><State value={s.status} /></td></tr>)}
      </ResourceTable>}
    </section>}
  </>;
}

export function CheckSettings({ api, refresh, readOnly }: Props) {
  const path = "/certificate-settings";
  const query = useResource<Settings>(api, path, refresh);
  const [saved, setSaved] = useState(false);
  const write = useWrite(api);
  const s = query.result?.data;
  return <>
    <ErrorNotice error={query.error?.cause} />
    {query.pending && <p role="status">正在读取设置…</p>}
    {s && <form key={s.revision} className="panel resources-panel" onChange={() => setSaved(false)} onSubmit={e => {
      e.preventDefault();
      const data = new FormData(e.currentTarget);
      void write.submit(path, { revision: s.revision, check_time: data.get("time"), webhook_ids: data.getAll("hook") },
        () => { query.reload(); setSaved(true); }, "PUT");
    }}>
      <header className="resources-toolbar"><h2>检查设置</h2></header>
      {!s.publish_supported && <p className="project-warning">{label(s.reason)}</p>}
      <label className="field certificate-time">每日检查时间（上海时间）<input name="time" type="time" required defaultValue={s.check_time} /></label>
      <p className="muted">启动时补检最近错过的一次。续签窗口和失败重试会独立唤醒。</p>
      <h3>Webhook 通知目的地</h3>
      {!s.available_webhook_ids.length && <p className="muted">管理机未登记通知目的地，仍可在控制台查看结果。</p>}
      {s.available_webhook_ids.map(id => <label key={id}><input type="checkbox" name="hook" value={id}
        defaultChecked={s.webhook_ids.includes(id)} /> {id}</label>)}
      <Problem error={write.error} />
      {saved && <p role="status">检查设置已保存</p>}
      <div><button className="button primary" disabled={readOnly || write.busy || query.pending || !!query.error}>
        {write.pending ? "查询原请求" : "保存设置"}
      </button></div>
    </form>}
  </>;
}
