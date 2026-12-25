import { useEffect, useRef, useState } from "react";
import type { ReactNode } from "react";
import { ApiError } from "./api";
import type { Api, Envelope } from "./api";
import type { Task } from "./types";
import { label as certLabel, route as certRoute, State as CertState } from "./certificate-common";
import { TimerShutdown, actionLabels, Badge, Empty, ErrorNotice, formatDate, Icon, syncFailureStageLabels } from "./ui";
import "./resources.css";

type ResourcePageProps = { api: Api; selectedId?: string; refresh: number; readOnly?: boolean };
type RequestState<T> = {
  api: Api;
  path: string;
  pending: boolean;
  updatedAt?: number;
  result?: Envelope<T>;
  error?: { cause: unknown };
};

const pollInterval = 3_000;
const taskPageSize = 20;
const taskStatuses = [
  ["", "全部"],
  ["pending", "排队中"],
  ["running", "运行中"],
  ["succeeded", "成功"],
  ["failed", "失败"],
] as const;

export function useResource<T>(api: Api, path: string, refresh: number, shouldPoll?: (data: T) => boolean, interval = pollInterval) {
  const [request, setRequest] = useState<RequestState<T>>();
  const [attempt, setAttempt] = useState(0);
  const activeRequest = useRef<{ api: Api; path: string } | undefined>(undefined);

  useEffect(() => {
    const controller = new AbortController();
    let timer: number | undefined;
    let failures = 0;
    let loading = false;
    let polling = activeRequest.current?.api === api && activeRequest.current.path === path;
    const previousResult = (previous?: RequestState<T>) =>
      previous?.api === api && previous.path === path ? previous.result : undefined;

    setRequest((previous) => ({ api, path, pending: true, updatedAt: previous?.api === api && previous.path === path ? previous.updatedAt : undefined, result: previousResult(previous) }));

    async function load() {
      if (loading || controller.signal.aborted) return;
      loading = true;
      try {
        const result = await api<T>(path, { signal: controller.signal });
        if (controller.signal.aborted) return;
        polling = shouldPoll?.(result.data) ?? false;
        failures = 0;
        setRequest({ api, path, pending: false, result, updatedAt: Date.now() });
      } catch (cause) {
        if (controller.signal.aborted) return;
        const status = cause instanceof ApiError ? cause.status : 0;
        failures++;
        if (interval < pollInterval && (!status || status >= 500 || status === 429)) polling = true;
        if (status >= 400 && status < 500 && status !== 429) polling = false;
        setRequest((previous) => ({
          api,
          path,
          pending: false,
          updatedAt: previous?.api === api && previous.path === path ? previous.updatedAt : undefined,
          result: status === 401 || status === 404 ? undefined : previousResult(previous),
          error: { cause },
        }));
      }
      loading = false;
      activeRequest.current = polling ? { api, path } : undefined;
      if (polling) timer = window.setTimeout(load, Math.max(document.hidden && interval < pollInterval ? 10_000 : interval, failures ? Math.min(30_000, interval * 2 ** Math.min(failures, 5)) : 0));
    }

    const onVisible = () => { if (!document.hidden && polling && !loading) { window.clearTimeout(timer); void load(); } };
    if (interval < pollInterval) document.addEventListener("visibilitychange", onVisible);
    void load();
    return () => {
      document.removeEventListener("visibilitychange", onVisible);
      controller.abort();
      window.clearTimeout(timer);
    };
  }, [api, path, refresh, attempt, shouldPoll, interval]);

  const current = request?.api === api && request.path === path ? request : undefined;
  return {
    result: current?.result,
    updatedAt: current?.updatedAt,
    error: current?.error,
    pending: current?.pending ?? true,
    reload: () => setAttempt((previous) => previous + 1),
  };
}

function resourcePath(resource: "tasks", id: string) {
  return `/${resource}/${encodeURIComponent(id)}`;
}

export function ResourceTable({ label, columns, children }: { label: string; columns: string[]; children: ReactNode }) {
  return (
    <div className="panel table-scroll resources-table" role="region" aria-label={label} tabIndex={0}>
      <table className="data-table" aria-label={label}>
        <thead>
          <tr>{columns.map((column) => <th key={column} scope="col">{column}</th>)}</tr>
        </thead>
        <tbody>{children}</tbody>
      </table>
    </div>
  );
}

function DetailField({ label, children, wide, startRow }: { label: string; children: ReactNode; wide?: boolean; startRow?: boolean }) {
  return (
    <div className={wide ? "resources-detail-wide" : startRow ? "resources-detail-start" : undefined}>
      <dt className="muted">{label}</dt>
      <dd>{children}</dd>
    </div>
  );
}

function DateValue({ value }: { value?: string | null }) {
  return value ? <time dateTime={value} title={value}>{formatDate(value)}</time> : <>—</>;
}

type TaskFilter = { status: string; page: number };

function isActiveTask(task: Task) {
  return task.status === "pending" || task.status === "running";
}

function hasActiveTasks(tasks: Task[]) {
  return tasks.some(isActiveTask);
}

function taskTarget(task: Task) {
  const payload = task.payload_json ?? task.payload;
  if (task.action === "certificate_sync") {
    const certName = task.certificate_sync?.certificate_name || (typeof payload?.certificate_name === "string" ? payload.certificate_name : "");
    const srvName = task.certificate_sync?.server_name || (typeof payload?.server_name === "string" ? payload.server_name : "");
    return {
      name: [certName, srvName].filter(Boolean).join(" → "),
      slug: "",
      revision: undefined,
    };
  }
  return {
    name: typeof payload?.workload_name === "string" ? payload.workload_name : "",
    slug: typeof payload?.workload_slug === "string" ? payload.workload_slug : "",
    revision: typeof payload?.config_revision === "number" ? payload.config_revision : undefined,
  };
}

export function TasksPage({ api, selectedId, refresh }: ResourcePageProps) {
  const [filter, setFilter] = useState<TaskFilter>({ status: "", page: 0 });
  return (
    <div className="resources-page">
      {selectedId !== undefined
        ? <TaskDetail key={selectedId} api={api} id={selectedId} refresh={refresh} />
        : <TasksList api={api} refresh={refresh} filter={filter} onFilter={setFilter} />}
    </div>
  );
}

function TasksList({ api, refresh, filter, onFilter }: ResourcePageProps & { filter: TaskFilter; onFilter: (value: TaskFilter) => void }) {
  const { status, page } = filter;
  const params = new URLSearchParams({ limit: String(taskPageSize), offset: String(page * taskPageSize) });
  if (status) params.set("status", status);
  const query = useResource<Task[]>(api, `/tasks?${params}`, refresh, hasActiveTasks);
  const tasks = query.result?.data;
  const total = query.result?.meta?.total;
  const pageCount = total === undefined ? undefined : Math.max(1, Math.ceil(total / taskPageSize));
  const outsideRange = pageCount !== undefined && page >= pageCount;

  useEffect(() => {
    if (outsideRange) onFilter({ status, page: pageCount - 1 });
  }, [onFilter, outsideRange, pageCount, status]);

  return (
    <section className="collection task-list" aria-labelledby="tasks-list-heading">
      <header className="page-heading">
        <div>
          <h2 id="tasks-list-heading">任务列表</h2>
          {total !== undefined && <p className="muted resources-count">共 {total} 项</p>}
        </div>
        <button className="button" type="button" onClick={query.reload} disabled={query.pending}><Icon name="refresh" size={16} />刷新</button>
      </header>
      <div className="task-filters" role="group" aria-label="任务状态">
        {taskStatuses.map(([value, label]) => <button key={value} type="button" aria-pressed={status === value}
          onClick={() => onFilter({ status: value, page: 0 })}>{label}</button>)}
      </div>
      {query.error && <ErrorNotice error={query.error.cause} />}
      {tasks && total === undefined && <p role="alert">服务端未返回任务总数，暂时无法翻页。</p>}
      {((query.pending && !tasks) || outsideRange) && <p className="muted" role="status">正在读取任务…</p>}
      {tasks && !outsideRange && (tasks.length > 0 ? (
        <ResourceTable label="任务列表" columns={["操作", "目标对象", "状态", "创建时间"]}>
          {tasks.map((task) => {
            const { name, slug } = taskTarget(task);
            return (
              <tr key={task.id} className="detail-row">
                <td><div className="resource-name">
                  <span className="resource-icon"><Icon name={task.action === "deploy" ? "upload-cloud" : task.action === "remove" ? "trash" : "activity"} size={16} /></span>
                  <div><a className="resources-link" href={`#${resourcePath("tasks", task.id)}`}>{actionLabels[task.action] ?? task.action}</a>
                  <code className="mono muted resources-cell-note">{task.id}</code></div>
                </div></td>
                <td>{name || slug || task.workload_id || "—"}</td>
                <td className="resources-nowrap"><Badge value={task.status} /></td>
                <td className="resources-nowrap"><DateValue value={task.created_at} /></td>
              </tr>
            );
          })}
        </ResourceTable>
      ) : (
        <Empty title={status ? "没有此状态的任务" : "暂无任务"}>
          {status && <button className="button ghost" type="button" onClick={() => onFilter({ status: "", page: 0 })}>查看全部状态</button>}
        </Empty>
      ))}
      {pageCount !== undefined && pageCount > 1 && !outsideRange && (
        <nav className="resources-pagination" aria-label="任务分页">
          <button type="button" className="button ghost" disabled={page === 0} onClick={() => onFilter({ status, page: page - 1 })}>上一页</button>
          <span className="muted" aria-live="polite">第 {page + 1} / {pageCount} 页</span>
          <button type="button" className="button ghost" disabled={page + 1 >= pageCount} onClick={() => onFilter({ status, page: page + 1 })}>下一页</button>
        </nav>
      )}
    </section>
  );
}

function TaskDetail({ api, id, refresh }: { api: Api; id: string; refresh: number }) {
  const query = useResource<Task>(api, resourcePath("tasks", id), refresh, isActiveTask);
  const task = query.result?.data;
  const target = task && taskTarget(task);

  return (
    <>
      <section className="panel resources-panel" aria-labelledby="task-detail-heading">
        <div className="resources-toolbar task-toolbar">
          <a className="resources-link resources-back" href="#/tasks"><Icon name="arrow-left" size={16} />返回任务列表</a>
          <button className="button ghost" type="button" onClick={query.reload} disabled={query.pending}><Icon name="refresh" size={16} />刷新</button>
        </div>
        <header className="panel-header resources-toolbar">
          <h2 id="task-detail-heading">{task ? `${actionLabels[task.action] ?? task.action}任务` : "任务详情"}</h2>
          {task && <span aria-live="polite"><Badge value={task.status} /></span>}
        </header>
        {query.error && <ErrorNotice error={query.error.cause} />}
        {query.pending && !task && <p className="muted" role="status">正在读取任务…</p>}
        {task && (
          <dl className="resources-details">
            {task.error_message && <div className="resources-detail-wide task-failure">
              <dt><Icon name="circle-alert" size={15} />失败原因</dt>
              <dd>{task.error_message}</dd>
            </div>}
            <DetailField label="任务 ID"><code className="mono">{task.id}</code></DetailField>
            {task.backup_batch_id && <DetailField label="备份批次">
              <a href={"#/backups/batches:" + encodeURIComponent(task.backup_batch_id)}>{task.backup_batch_id}</a>
            </DetailField>}
            {task.backup_item_id && <DetailField label="备份项"><code className="mono">{task.backup_item_id}</code></DetailField>}
            <DetailField label="服务器 ID"><code className="mono">{task.server_id}</code></DetailField>
            {task.action === "certificate_sync" && task.certificate_sync ? <>
              <DetailField label="关联证书">
                <a className="resources-link" href={certRoute("list", task.certificate_sync.certificate_id)}>
                  {task.certificate_sync.certificate_name || task.certificate_sync.certificate_id}
                </a>
              </DetailField>
              <DetailField label="目标服务器">
                <a className="resources-link" href={"#/servers/" + encodeURIComponent(task.certificate_sync.server_id)}>
                  {task.certificate_sync.server_name || task.certificate_sync.server_id}
                </a>
              </DetailField>
              <DetailField label="目标目录" wide><code className="mono">{task.certificate_sync.directory}</code></DetailField>
              <DetailField label="触发方式">{certLabel(task.certificate_sync.trigger)}</DetailField>
              <DetailField label="执行阶段">{certLabel(task.certificate_sync.stage)}</DetailField>
              <DetailField label="同步结果">{task.certificate_sync.result ? <CertState value={task.certificate_sync.result} /> : "—"}</DetailField>
              <DetailField label="目标版本"><code className="mono">{task.certificate_sync.version_id ?? "—"}</code></DetailField>
              <DetailField label="变更前版本"><code className="mono">{task.certificate_sync.before_version_id ?? "—"}</code></DetailField>
              <DetailField label="已核验版本"><code className="mono">{task.certificate_sync.verified_version_id ?? "—"}</code></DetailField>
              <DetailField label="通知状态">{certLabel(task.certificate_sync.notification_state)}</DetailField>
              {task.certificate_sync.reason && <DetailField label="脱敏原因" wide>{certLabel(task.certificate_sync.reason)}</DetailField>}
              {task.certificate_sync.retry_of && <DetailField label="重试来源任务">
                <a className="resources-link" href={`#${resourcePath("tasks", task.certificate_sync.retry_of)}`}>
                  <code className="mono">{task.certificate_sync.retry_of}</code>
                </a>
              </DetailField>}
            </> : <>
              <DetailField label="目标工作负载">{target?.name || target?.slug || "—"}</DetailField>
              <DetailField label="工作负载 ID"><code className="mono">{task.workload_id ?? "—"}</code></DetailField>
              {target?.slug && <DetailField label="工作负载标识"><code className="mono">{target.slug}</code></DetailField>}
              {target?.revision !== undefined && <DetailField label="配置修订">{target.revision}</DetailField>}
            </>}
            <DetailField label="创建时间" startRow><DateValue value={task.created_at} /></DetailField>
            <DetailField label="开始时间"><DateValue value={task.started_at} /></DetailField>
            <DetailField label="结束时间"><DateValue value={task.finished_at} /></DetailField>
            {task.template_name && <DetailField label="项目模板">{task.template_name}</DetailField>}
            {task.target_version && <DetailField label="目标版本">{task.target_version}</DetailField>}
            {task.error_details?.timer_shutdown && <DetailField label="定时器停用结果" wide><TimerShutdown result={task.error_details.timer_shutdown} /></DetailField>}
            {task.error_details && <DetailField label="失败位置" wide>{[task.error_details.stage, task.error_details.version, task.error_details.service, task.error_details.path, task.error_details.reason].filter(Boolean).join(" · ")}</DetailField>}
            {task.sync_failure_stage && <DetailField label="失败阶段">{syncFailureStageLabels[task.sync_failure_stage] ?? task.sync_failure_stage}</DetailField>}
            {task.error_code && <DetailField label="错误代码"><code className="mono">{task.error_code}</code></DetailField>}
          </dl>
        )}
        {task?.action === "deploy" && task.status === "failed" && task.error_code === "CONFLICT" &&
          /\(reason=namespace_residuals_exist[;)]/.test(task.error_message) && (
          <aside className="resources-feedback" aria-labelledby="residual-cleanup-heading">
            <h3 id="residual-cleanup-heading">首次部署复查发现工作目录路径已被占用</h3>
            <ol>
              <li>在目标服务器核对失败原因中列出的路径，确认文件归属并备份需要保留的数据。</li>
              <li>请管理员处理已核实的残留，确认工作目录路径本身已不存在后，再发起部署。空目录、文件及符号链接（含断链）都会阻止首次部署。</li>
            </ol>
          </aside>
        )}
      </section>
      {task && (
        <section className="panel resources-panel" aria-labelledby="task-output-heading">
          <header className="panel-header"><h2 id="task-output-heading">任务输出</h2></header>
          {task.output ? (
            <pre className="mono resources-output" aria-labelledby="task-output-heading" tabIndex={0}>{task.output}</pre>
          ) : (
            <p className="muted">{isActiveTask(task) ? "等待任务输出…" : "此任务没有输出。"}</p>
          )}
        </section>
      )}
    </>
  );
}
