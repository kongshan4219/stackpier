import { useEffect, useRef, useState, useSyncExternalStore } from "react";
import type { FormEvent } from "react";
import { ApiError, jsonBody } from "./api";
import type { Api } from "./api";
import type { Artifact, Server, Task, Workload, WorkloadType } from "./types";
import { Badge, Empty, ErrorNotice, Icon, actionLabels, formatDate, workloadLabels } from "./ui";
import "./workloads.css";

type WorkloadsPageProps = {
  api: Api;
  selectedId?: string;
  refresh: number;
  readOnly?: boolean;
};

const observedLabels: Record<string, string> = {
  unknown: "未知",
  deploying: "部署中",
  running: "运行中",
  stopped: "已停止",
  failed: "失败",
  enabled: "已启用",
  disabled: "已停用",
  removing: "卸载中",
  server_offline: "服务器离线",
};

type Action = "deploy" | "start" | "stop" | "restart" | "trigger";

function actionLabel(action: string, timer: boolean) {
  if (timer && action === "start") return "启用计划";
  if (timer && action === "stop") return "停用计划";
  return actionLabels[action] ?? action;
}

const workloadsRoute = "#/workloads";
const workloadPath = (id: string) => `/workloads/${encodeURIComponent(id)}`;
const taskPath = (id: string) => `/tasks/${encodeURIComponent(id)}`;

type ServerTarget = Pick<Server, "id" | "name" | "host">;
type WorkloadDetailData = Workload & { spec_json?: Record<string, unknown>; spec?: Record<string, unknown> };
type TaskSummary = Pick<Task, "id" | "action" | "status" | "created_at" | "error_code" | "error_message">;

function summarizeTask({ id, action, status, created_at, error_code, error_message }: Task): TaskSummary {
  return { id, action, status, created_at, error_code, error_message };
}

type Receipt = {
  kind: "task";
  id: string;
  source: "accepted" | "busy" | "latest" | "checked";
  task?: TaskSummary;
};

type Operation = Receipt
  | { kind: "submitting"; action: Action }
  | { kind: "uncertain" | "rejected"; error: unknown }
  | { kind: "checked" };

function isActiveStatus(status?: string) {
  return status === undefined || status === "pending" || status === "running";
}

function activeReceipt(operation?: Operation) {
  return operation?.kind === "task" && isActiveStatus(operation.task?.status) ? operation : undefined;
}

function createOperationStore() {
  const operations = new Map<string, Operation>();
  const listeners = new Set<() => void>();
  return {
    get: (id: string) => operations.get(id),
    set(id: string, operation: Operation) {
      operations.set(id, operation);
      listeners.forEach((listener) => listener());
    },
    subscribe(listener: () => void) {
      listeners.add(listener);
      return () => { listeners.delete(listener); };
    },
  };
}

type OperationStore = ReturnType<typeof createOperationStore>;
// The router can remount a detail while a submission is in flight.
const sessionOperations = new WeakMap<Api, OperationStore>();

function operationsFor(api: Api) {
  const existing = sessionOperations.get(api);
  if (existing) return existing;
  const store = createOperationStore();
  sessionOperations.set(api, store);
  return store;
}

function isDefinitiveRejection(error: unknown) {
  return error instanceof ApiError && error.status >= 400 && error.status < 500
    && error.status !== 408 && error.code !== "HTTP_ERROR" && error.code !== "WORKLOAD_BUSY";
}

type LoadState<T> = { api: Api; path: string; version: string | number; data?: T; error?: unknown };

function useLoad<T, Result>(api: Api, path: string | undefined, version: string | number, select: (data: T) => Result) {
  const [state, setState] = useState<LoadState<Result>>();

  useEffect(() => {
    if (!path) return;
    const controller = new AbortController();
    const signal = AbortSignal.any([controller.signal, AbortSignal.timeout(30_000)]);
    api<T>(path, { signal }).then(({ data }) => {
      if (!controller.signal.aborted) setState({ api, path, version, data: select(data) });
    }).catch((error: unknown) => {
      if (controller.signal.aborted) return;
      setState((previous) => ({
        api, path, version, error,
        data: previous?.api === api && previous.path === path ? previous.data : undefined,
      }));
    });
    return () => controller.abort();
  }, [api, path, version, select]);

  const previous = state?.api === api && state.path === path ? state : undefined;
  return {
    data: previous?.data,
    error: previous?.version === version ? previous.error : undefined,
    loading: Boolean(path) && previous?.version !== version,
  };
}

function selectTargets(servers: Server[]): ServerTarget[] {
  return servers.map(({ id, name, host }) => ({ id, name, host }));
}

function selectWorkloadDetail(data: WorkloadDetailData): WorkloadDetailData {
  const { id, server_id, slug, name, description, type, desired_state, observed_state,
    config_revision, deployed_revision, has_pending_changes, last_synced_at, created_at, updated_at } = data;
  return {
    id, server_id, slug, name, description, type, desired_state, observed_state,
    config_revision, deployed_revision, has_pending_changes, last_synced_at, created_at, updated_at,
    spec_json: data.spec_json ?? data.spec,
  };
}

function selectWorkloads(workloads: Workload[]) {
  return workloads.map(({
    id, slug, name, server_id, type, observed_state, config_revision, deployed_revision, has_pending_changes,
  }) => ({ id, slug, name, server_id, type, observed_state, config_revision, deployed_revision, has_pending_changes }));
}

type WorkloadRow = ReturnType<typeof selectWorkloads>[number];

export function WorkloadsPage({ api, selectedId, refresh, readOnly = false }: WorkloadsPageProps) {
  const servers = useLoad(api, "/servers", refresh, selectTargets);

  return (
    <section className="workloads-page" aria-label="工作负载">
      {selectedId ? (
        <WorkloadDetail
          key={selectedId}
          api={api}
          id={selectedId}
          refresh={refresh}
          readOnly={readOnly}
          serverTargets={servers.data}
          operations={operationsFor(api)}
        />
      ) : (
        <WorkloadList api={api} refresh={refresh} readOnly={readOnly} servers={servers} />
      )}
    </section>
  );
}

type ListProps = {
  api: Api;
  refresh: number;
  readOnly: boolean;
  servers: { data?: ServerTarget[]; loading: boolean; error?: unknown };
};

function WorkloadList({ api, refresh, readOnly, servers }: ListProps) {
  const [query, setQuery] = useState("");
  const [target, setTarget] = useState("");
  const [type, setType] = useState("");
  const [observed, setObserved] = useState("");
  const [showCreate, setShowCreate] = useState(false);
  const [reload, setReload] = useState(0);
  const workloads = useLoad(api, "/workloads", `${refresh}:${reload}`, selectWorkloads);
  const targets = new Map(servers.data?.map((server) => [server.id, server]));
  const targetIds = new Set([...targets.keys(), ...(workloads.data ?? []).map((item) => item.server_id)]);
  const search = query.trim().toLocaleLowerCase();
  const visible = workloads.data?.filter((item) => (
    (!search || item.name.toLocaleLowerCase().includes(search) || item.slug.includes(search))
    && (!target || item.server_id === target) && (!type || item.type === type)
    && (!observed || item.observed_state === observed)
  ));
  const filtered = Boolean(search || target || type || observed);
  const creating = showCreate && !readOnly;

  return (
    <>
      <section className="panel">
        <header className="panel-header workloads-header">
          <p className="muted" role="status">{visible && `${filtered ? `${visible.length} / ${workloads.data?.length}` : visible.length} 项工作负载`}</p>
          <div className="workloads-controls">
            <button type="button" className="button ghost" disabled={workloads.loading} onClick={() => setReload(reload + 1)}>
              <Icon name="refresh" size={16} />刷新列表
            </button>
            {!readOnly && (
              <button type="button" className="button primary" aria-expanded={creating} onClick={() => setShowCreate(!creating)}>
                <Icon name="plus" size={16} />新建工作负载
              </button>
            )}
          </div>
        </header>
        <div className="workloads-filters">
          <label className="field">
            <span>搜索</span>
            <input type="search" placeholder="名称或标识" value={query} onChange={(event) => setQuery(event.target.value)} />
          </label>
          <label className="field">
            <span>目标</span>
            <select value={target} onChange={(event) => setTarget(event.target.value)}>
              <option value="">全部目标</option>
              {[...targetIds].map((id) => <option key={id} value={id}>{targets.get(id)?.name ?? id}</option>)}
            </select>
          </label>
          <label className="field">
            <span>类型</span>
            <select value={type} onChange={(event) => setType(event.target.value)}>
              <option value="">全部类型</option>
              {Object.entries(workloadLabels).map(([value, label]) => <option key={value} value={value}>{label}</option>)}
            </select>
          </label>
          <label className="field">
            <span>观测状态</span>
            <select value={observed} onChange={(event) => setObserved(event.target.value)}>
              <option value="">全部状态</option>
              {Object.entries(observedLabels).map(([value, label]) => <option key={value} value={value}>{label}</option>)}
            </select>
          </label>
          {filtered && <button type="button" className="button ghost" onClick={() => {
            setQuery("");
            setTarget("");
            setType("");
            setObserved("");
          }}>清除筛选</button>}
        </div>
        {(workloads.error !== undefined || servers.error !== undefined || workloads.loading) && (
          <div className="workloads-list-status">
            {workloads.error !== undefined && <ErrorNotice error={workloads.error} />}
            {servers.error !== undefined && <p className="muted">暂时无法读取服务器名称，目标以服务器 ID 显示。</p>}
            {workloads.loading && <p className="muted" role="status">正在读取工作负载…</p>}
          </div>
        )}
        {!!visible?.length && <WorkloadTable items={visible} targets={targets} />}
        {!workloads.loading && visible?.length === 0 && (
          <Empty title={filtered ? "没有符合筛选条件的工作负载" : "暂无工作负载"} />
        )}
      </section>
      {creating && (
        <CreateWorkload api={api} refresh={refresh} servers={servers} initialServer={target}
          onClose={() => setShowCreate(false)} />
      )}
    </>
  );
}

function WorkloadTable({ items, targets }: { items: WorkloadRow[]; targets: Map<string, ServerTarget> }) {
  return (
    <div className="table-scroll workloads-table" role="region" aria-label="工作负载列表" tabIndex={0}>
      <table className="data-table">
        <thead><tr><th scope="col">名称</th><th scope="col">目标</th><th scope="col">类型</th><th scope="col">观测状态</th><th scope="col">修订</th></tr></thead>
        <tbody>
          {items.map((item) => {
            const target = targets.get(item.server_id);
            return (
              <tr key={item.id}>
                <td><a href={`#${workloadPath(item.id)}`}>{item.name}</a><small className="muted mono">{item.slug}</small></td>
                <td>{target?.name ?? item.server_id}{target && <small className="muted mono">{target.host}</small>}</td>
                <td>{workloadLabels[item.type] ?? item.type}</td>
                <td><Badge value={item.observed_state} /></td>
                <td>
                  <span>期望 {item.config_revision} · 已部署 {item.deployed_revision || "—"}</span>
                  {item.has_pending_changes && <small className="muted">待部署</small>}
                </td>
              </tr>
            );
          })}
        </tbody>
      </table>
    </div>
  );
}

type DetailProps = {
  api: Api;
  id: string;
  refresh: number;
  readOnly: boolean;
  serverTargets?: ServerTarget[];
  operations: OperationStore;
};

function WorkloadDetail({ api, id, refresh, readOnly, serverTargets, operations }: DetailProps) {
  const getOperation = () => operations.get(id);
  const operation = useSyncExternalStore(operations.subscribe, getOperation, getOperation);
  const [checkAttempt, setCheckAttempt] = useState(0);
  const [taskCheck, setTaskCheck] = useState<{ api: Api; key: string; error?: unknown }>();
  const [pollError, setPollError] = useState<{ id: string; key: string; error: unknown }>();
  const checkKey = `${refresh}:${checkAttempt}`;
  const activeTaskId = activeReceipt(operation)?.id;
  const terminalTask = operation?.kind === "task" && !activeTaskId ? operation.id : undefined;
  const detailVersion = `${checkKey}:${operation?.kind === "checked" ? "checked" : `task:${terminalTask ?? ""}`}`;
  const detail = useLoad(api, workloadPath(id), detailVersion, selectWorkloadDetail);
  const taskCheckCurrent = taskCheck?.api === api && taskCheck.key === checkKey;
  const checkingTasks = !readOnly && !taskCheckCurrent;
  const taskCheckError = taskCheckCurrent ? taskCheck.error : undefined;
  const activePollError = pollError?.id === activeTaskId && pollError?.key === checkKey ? pollError.error : undefined;

  useEffect(() => {
    if (readOnly) return;
    const controller = new AbortController();
    const previous = operations.get(id);
    const query = new URLSearchParams({ workload_id: id, limit: "1" });
    const signal = AbortSignal.any([controller.signal, AbortSignal.timeout(10_000)]);

    api<Task[]>(`/tasks?${query}`, { signal }).then(({ data }) => {
      if (controller.signal.aborted) return;
      const latest = data[0];
      if (operations.get(id) === previous && previous?.kind !== "submitting") {
        const previousActive = activeReceipt(previous);
        if (latest && (!previousActive || previousActive.id === latest.id || isActiveStatus(latest.status))) {
          const source = previous?.kind === "task" && previous.id === latest.id ? previous.source
            : previous?.kind === "uncertain" ? "checked" : "latest";
          operations.set(id, { kind: "task", id: latest.id, source, task: summarizeTask(latest) });
        } else if (previous?.kind === "uncertain") {
          operations.set(id, { kind: "checked" });
        }
      }
      setTaskCheck({ api, key: checkKey });
    }).catch((error: unknown) => {
      if (!controller.signal.aborted) setTaskCheck({ api, key: checkKey, error });
    });
    return () => controller.abort();
  }, [api, id, readOnly, checkKey, operations]);

  useEffect(() => {
    if (readOnly || !activeTaskId) return;
    const controller = new AbortController();
    let timer: ReturnType<typeof setTimeout> | undefined;
    const poll = async () => {
      try {
        const signal = AbortSignal.any([controller.signal, AbortSignal.timeout(10_000)]);
        const { data } = await api<Task>(taskPath(activeTaskId), { signal });
        if (controller.signal.aborted) return;
        const current = activeReceipt(operations.get(id));
        if (current?.id !== activeTaskId) return;
        const task = summarizeTask(data);
        if (task.status !== current.task?.status) operations.set(id, { ...current, task });
        if (isActiveStatus(task.status)) timer = setTimeout(poll, 2_000);
      } catch (error) {
        if (!controller.signal.aborted) setPollError({ id: activeTaskId, key: checkKey, error });
      }
    };
    void poll();
    return () => {
      controller.abort();
      clearTimeout(timer);
    };
  }, [api, id, readOnly, activeTaskId, checkKey, operations]);

  const item = detail.data;
  const server = serverTargets?.find((target) => target.id === item?.server_id);
  const timer = item?.type === "systemd_timer";
  const actions: Action[] = item?.deployed_revision === 0
    ? ["deploy"] : ["deploy", "start", "stop", timer ? "trigger" : "restart"];
  const actionBlocked = detail.loading || detail.error !== undefined || checkingTasks || taskCheckError !== undefined
    || operation?.kind === "submitting" || operation?.kind === "uncertain" || Boolean(activeTaskId);
  const spec = item?.spec_json;

  async function submitAction(action: Action) {
    const previous = operations.get(id);
    if (readOnly || actionBlocked || previous?.kind === "submitting" || previous?.kind === "uncertain" || activeReceipt(previous)) return;
    operations.set(id, { kind: "submitting", action });
    try {
      const { data } = await api<Task>(`${workloadPath(id)}/actions/${action}`, {
        method: "POST",
        signal: AbortSignal.timeout(15_000),
      });
      const taskId = data?.task_id || data?.id;
      if (typeof taskId !== "string" || !taskId) throw new Error("受理响应缺少任务 ID。");
      operations.set(id, { kind: "task", id: taskId, source: "accepted" });
    } catch (error) {
      if (error instanceof ApiError && error.status === 409 && error.code === "WORKLOAD_BUSY") {
        const activeId = error.details?.active_task_id;
        if (typeof activeId === "string" && activeId) {
          operations.set(id, { kind: "task", id: activeId, source: "busy" });
          return;
        }
      }
      operations.set(id, { kind: isDefinitiveRejection(error) ? "rejected" : "uncertain", error });
    }
  }

  return (
    <>
      <header className="panel workloads-detail-header">
        <a className="button ghost" href={workloadsRoute}><Icon name="arrow-left" size={16} />返回工作负载</a>
        <div className="workloads-header">
          <div>
            <h2 className="workloads-title">{item?.name ?? "读取工作负载"}</h2>
            {item && <p className="muted workloads-identity">
              <span>{workloadLabels[item.type] ?? item.type}</span><span className="mono">{item.slug}</span>
            </p>}
          </div>
          <button type="button" className="button ghost" disabled={detail.loading || checkingTasks || operation?.kind === "submitting"}
            onClick={() => setCheckAttempt((attempt) => attempt + 1)}>
            <Icon name="refresh" size={16} />{readOnly ? "刷新详情" : "检查状态"}
          </button>
        </div>
        {detail.loading && <p className="muted" role="status">正在读取工作负载…</p>}
        {detail.error !== undefined && <ErrorNotice error={detail.error} />}
        {item?.description && <p className="workloads-description">{item.description}</p>}
      </header>
      {item && (
        <>
          <div className="workloads-states">
            <section className="panel">
              <h3>期望</h3>
              <dl className="workloads-facts">
                <dt>部署期望</dt><dd><Badge value={item.desired_state} /></dd>
                <dt>目标</dt><dd>{server ? <>{server.name}<small className="muted mono">{server.host}</small></> : item.server_id}</dd>
              </dl>
              {spec && Object.keys(spec).length > 0 && (
                <details className="workloads-spec">
                  <summary>查看期望配置</summary>
                  <pre className="workloads-output" tabIndex={0}>{JSON.stringify(spec, null, 2)}</pre>
                </details>
              )}
            </section>
            <section className="panel">
              <h3>观测</h3>
              <dl className="workloads-facts">
                <dt>运行状态</dt><dd><Badge value={item.observed_state} /></dd>
                <dt>最近同步</dt><dd>{item.last_synced_at ? formatDate(item.last_synced_at) : "尚无同步记录"}</dd>
              </dl>
            </section>
            <section className="panel">
              <h3>修订</h3>
              <dl className="workloads-facts">
                <dt>期望修订</dt><dd className="mono">{item.config_revision}</dd>
                <dt>已部署修订</dt><dd className="mono">{item.deployed_revision || "尚未成功部署"}</dd>
                <dt>配置变更</dt><dd>{item.has_pending_changes ? "待部署" : "修订一致"}</dd>
              </dl>
            </section>
          </div>
          {!readOnly && (
            <section className="panel workloads-actions">
              <h3>运行操作</h3>
              {item.deployed_revision === 0 && <p className="muted">首次部署成功后可用{timer ? "计划控制和手动触发" : "启停和重启"}。</p>}
              <div className="workloads-controls">
                {actions.map((action) => (
                  <button key={action} type="button" className={action === "deploy" ? "button primary" : "button"}
                    disabled={actionBlocked} onClick={() => { void submitAction(action); }}>
                    {action === "deploy" && item.deployed_revision > 0 ? "重新部署" : actionLabel(action, timer)}
                  </button>
                ))}
              </div>
              {checkingTasks && <p className="muted" role="status">正在检查最近任务…</p>}
              {taskCheckError !== undefined && <ErrorNotice error={taskCheckError} />}
              {operation && <OperationNotice operation={operation} timer={timer} />}
              {activePollError !== undefined && <>
                <p className="muted">暂时无法更新任务状态。可检查状态或前往任务详情。</p>
                <ErrorNotice error={activePollError} />
              </>}
            </section>
          )}
          <WorkloadLogs api={api} id={id} />
        </>
      )}
    </>
  );
}

const receiptLabels = {
  accepted: "操作已受理",
  busy: "已有任务，正在跟踪该任务",
  latest: "最近任务",
  checked: "状态检查找到最近任务，请核对动作和时间",
};

function OperationNotice({ operation, timer }: { operation: Operation; timer: boolean }) {
  switch (operation.kind) {
    case "submitting":
      return <p className="muted" role="status">正在提交{actionLabel(operation.action, timer)}…</p>;
    case "rejected":
      return <ErrorNotice error={operation.error} />;
    case "uncertain":
      return <div className="workloads-notice">
        <p role="status">未能确认操作是否受理。请先检查状态，再决定是否重新提交。</p>
        <ErrorNotice error={operation.error} />
      </div>;
    case "checked":
      return <p className="muted" role="status">未找到任务记录。请核对观测状态后再决定是否重新提交。</p>;
    case "task": {
      const task = operation.task;
      return (
        <div className="workloads-notice">
          <p className="workloads-controls" role="status">
            <strong>{receiptLabels[operation.source]}</strong>
            {task && <><span>{actionLabel(task.action, timer)} · {formatDate(task.created_at)}</span><Badge value={task.status} /></>}
          </p>
          <a className="workloads-task-link" href={`#${taskPath(operation.id)}`}>
            查看任务详情 <span className="mono">{operation.id}</span>
          </a>
          {task?.status === "failed" && (task.error_message || task.error_code) && (
            <p className="workloads-description">{[task.error_code, task.error_message].filter(Boolean).join(" · ")}</p>
          )}
        </div>
      );
    }
  }
}

type LogResult = { workload_id: string; lines: number; content: string };
const selectLog = (data: LogResult) => data;

function WorkloadLogs({ api, id }: { api: Api; id: string }) {
  const [lines, setLines] = useState("200");
  const [request, setRequest] = useState<{ lines: number; version: number }>();
  const path = request ? `${workloadPath(id)}/logs?${new URLSearchParams({ lines: String(request.lines) })}` : undefined;
  const logs = useLoad(api, path, request?.version ?? 0, selectLog);

  return (
    <section className="panel workloads-logs">
      <header className="panel-header workloads-header">
        <h3>运行日志</h3>
        <form className="workloads-controls" onSubmit={(event) => {
          event.preventDefault();
          const count = Number(lines);
          if (logs.loading || !Number.isInteger(count) || count < 1 || count > 2_000) return;
          setRequest((current) => ({ lines: count, version: (current?.version ?? 0) + 1 }));
        }}>
          <label className="field workloads-log-lines"><span>日志行数</span>
            <input type="number" min="1" max="2000" step="1" required value={lines} onChange={(event) => setLines(event.target.value)} />
          </label>
          <button type="submit" className="button" disabled={logs.loading}>{logs.loading ? "读取中…" : "读取日志"}</button>
        </form>
      </header>
      {logs.error !== undefined && <ErrorNotice error={logs.error} />}
      {logs.data && <>
        <p className="muted" role="status">{logs.loading || logs.error !== undefined ? "上次读取" : "本次读取"}最多 {logs.data.lines} 行</p>
        {logs.data.content ? <pre className="workloads-output mono" tabIndex={0}>{logs.data.content}</pre> : <Empty title="暂无运行日志" />}
      </>}
    </section>
  );
}

function createSpec(type: WorkloadType, fields: FormData) {
  switch (type) {
    case "binary":
      return { artifact_id: fields.get("artifact_id") };
    case "systemd_service":
      return { exec_start: String(fields.get("exec_start") ?? "").trim() };
    case "docker_compose":
      return { compose_yaml: fields.get("compose_yaml"), pull_before_up: fields.has("pull_before_up") };
    case "systemd_timer": {
      const execStart = String(fields.get("exec_start") ?? "").trim();
      const script = String(fields.get("script_content") ?? "");
      if (!execStart && !script.trim()) throw new Error("请填写启动命令或脚本内容。");
      return {
        schedule_type: fields.get("schedule_type"),
        schedule: fields.get("schedule"),
        persistent: fields.has("persistent"),
        ...(execStart ? { exec_start: execStart } : {}),
        ...(script.trim() ? { script_content: script } : {}),
      };
    }
  }
}

function selectArtifacts(artifacts: Artifact[]) {
  return artifacts.map(({ id, name, version }) => ({ id, name, version }));
}

function CreateWorkload({ api, refresh, servers, initialServer, onClose }: Pick<ListProps, "api" | "refresh" | "servers"> & {
  initialServer: string;
  onClose: () => void;
}) {
  const [type, setType] = useState<WorkloadType>("binary");
  const [scheduleType, setScheduleType] = useState("on_calendar");
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState<unknown>();
  const [uncertain, setUncertain] = useState(false);
  const submitting = useRef(false);
  const artifacts = useLoad(api, type === "binary" ? "/artifacts" : undefined, refresh, selectArtifacts);
  const timer = type === "systemd_timer";
  const artifactUnavailable = type === "binary" && (artifacts.loading || !artifacts.data?.length);

  async function create(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (submitting.current || artifactUnavailable) return;
    const form = event.currentTarget;
    const fields = new FormData(form);
    setError(undefined);
    setUncertain(false);
    try {
      const spec_json = createSpec(type, fields);
      submitting.current = true;
      setSaving(true);
      const { data } = await api<Workload>("/workloads", {
        method: "POST",
        ...jsonBody({
          server_id: fields.get("server_id"),
          slug: fields.get("slug"),
          name: String(fields.get("name") ?? "").trim(),
          description: String(fields.get("description") ?? "").trim(),
          type,
          desired_state: fields.get("desired_state"),
          spec_json,
        }),
        signal: AbortSignal.timeout(15_000),
      });
      if (typeof data?.id !== "string" || !data.id) throw new Error("创建响应缺少工作负载 ID。");
      if (form.isConnected) window.location.hash = `#${workloadPath(data.id)}`;
    } catch (failure) {
      setUncertain(submitting.current && !isDefinitiveRejection(failure));
      setError(failure);
      submitting.current = false;
      setSaving(false);
    }
  }

  const errorField = error instanceof ApiError ? error.details?.field : undefined;

  return (
    <section className="panel workloads-create">
      <header className="panel-header workloads-header"><h2>新建工作负载</h2></header>
      <form onSubmit={(event) => { void create(event); }}>
        <fieldset className="form-grid" disabled={saving}>
          <label className="field"><span>名称</span><input name="name" required /></label>
          <label className="field"><span>目标服务器</span>
            <select name="server_id" required defaultValue={initialServer}>
              <option value="" disabled>{servers.loading ? "正在读取服务器…" : "请选择服务器"}</option>
              {servers.data?.map((server) => <option key={server.id} value={server.id}>{server.name} · {server.host}</option>)}
            </select>
          </label>
          <label className="field"><span>标识</span><input name="slug" required pattern={'[a-z0-9][a-z0-9\\-]{0,47}'} maxLength={48} />
            <small className="muted">小写字母、数字和连字符，最多 48 位，以字母或数字开头。</small>
          </label>
          <label className="field"><span>类型</span>
            <select value={type} onChange={(event) => { setType(event.target.value as WorkloadType); setError(undefined); }}>
              {Object.entries(workloadLabels).map(([value, label]) => <option key={value} value={value}>{label}</option>)}
            </select>
          </label>
          <label className="field"><span>部署期望</span>
            <select key={String(timer)} name="desired_state" defaultValue={timer ? "enabled" : "running"}>
              {timer ? <><option value="enabled">启用</option><option value="disabled">停用</option></>
                : <><option value="running">运行</option><option value="stopped">停止</option></>}
            </select>
          </label>
          <label className="field"><span>备注（可选）</span><input name="description" /></label>
          {type === "binary" && <label className="field workloads-wide"><span>部署成品</span>
            <select name="artifact_id" required defaultValue="">
              <option value="" disabled>{artifacts.loading ? "正在读取成品…" : artifacts.data?.length ? "请选择成品" : "暂无可选成品"}</option>
              {artifacts.data?.map((artifact) => <option key={artifact.id} value={artifact.id}>{artifact.name} · {artifact.version}</option>)}
            </select>
          </label>}
          {type === "systemd_service" && <label className="field workloads-wide"><span>启动命令（ExecStart）</span>
            <input className="mono" name="exec_start" required />
          </label>}
          {type === "docker_compose" && <>
            <label className="field workloads-wide"><span>Compose YAML</span><textarea className="mono" name="compose_yaml" required rows={7} /></label>
            <label className="workloads-check"><input type="checkbox" name="pull_before_up" />启动前拉取镜像</label>
          </>}
          {timer && <>
            <label className="field"><span>计划格式</span>
              <select name="schedule_type" value={scheduleType} onChange={(event) => setScheduleType(event.target.value)}>
                <option value="on_calendar">OnCalendar</option><option value="cron">Cron</option>
              </select>
            </label>
            <label className="field"><span>计划表达式</span><input className="mono" name="schedule" required
              placeholder={scheduleType === "cron" ? "0 3 * * *" : "daily"} />
              {scheduleType === "cron" && <small className="muted">五段时间字段使用普通空格分隔。</small>}
            </label>
            <label className="field workloads-wide"><span>启动命令（ExecStart）</span><input className="mono" name="exec_start" />
              <small className="muted">启动命令和脚本至少填写一项，同时填写时优先使用启动命令。</small>
            </label>
            <label className="field workloads-wide"><span>脚本内容</span><textarea className="mono" name="script_content" rows={5} /></label>
            <label className="workloads-check"><input type="checkbox" name="persistent" defaultChecked />补跑错过的计划</label>
          </>}
        </fieldset>
        {servers.error !== undefined && <ErrorNotice error={servers.error} />}
        {type === "binary" && artifacts.error !== undefined && <ErrorNotice error={artifacts.error} />}
        {error !== undefined && <ErrorNotice error={error} />}
        {typeof errorField === "string" && <p className="muted">请检查字段 <code>{errorField}</code>。</p>}
        {uncertain && <p className="muted">请刷新列表，通过目标和标识检查配置是否已创建，再决定是否重试。</p>}
        <div className="workloads-controls">
          <button type="submit" className="button primary" disabled={saving || !servers.data?.length || artifactUnavailable}>
            {saving ? "保存中…" : "创建配置"}
          </button>
          <button type="button" className="button ghost" disabled={saving} onClick={onClose}>取消</button>
        </div>
      </form>
    </section>
  );
}
