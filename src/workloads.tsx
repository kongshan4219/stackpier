import { useEffect, useRef, useState, useSyncExternalStore } from "react";
import type { FormEvent } from "react";
import { ApiError, jsonBody } from "./api";
import type { Api } from "./api";
import type { Artifact, Server, Task, Workload, WorkloadType } from "./types";
import { Badge, Empty, ErrorNotice, Icon, actionLabels, formatDate, workloadLabels } from "./ui";
import { DirectoryMirrorWarning, MappingDetail, MappingFields, readMappings } from "./workload-mapping-fields";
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

type Action = "deploy" | "start" | "stop" | "restart" | "trigger" | "remove";

function actionLabel(action: string, timer: boolean) {
  if (timer && action === "start") return "启用计划";
  if (timer && action === "stop") return "停用计划";
  return actionLabels[action] ?? action;
}

const workloadsRoute = "#/workloads";
const workloadPath = (id: string) => `/workloads/${encodeURIComponent(id)}`;
const taskPath = (id: string) => `/tasks/${encodeURIComponent(id)}`;
// Saving may wait for the server operation lock and a configurable SSH probe.
const saveTimeoutMs = 120_000;

type ServerTarget = Pick<Server, "id" | "name" | "host">;
type WorkloadDetailData = Workload & { spec_json?: Record<string, unknown>; spec?: Record<string, unknown> };
type WorkloadConfigData = WorkloadDetailData & { env_json?: Record<string, string>; env?: Record<string, string> };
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

function completedRemoval(operation?: Operation) {
  return operation?.kind === "task" && operation.task?.action === "remove" && operation.task.status === "succeeded";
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

function workloadErrorField(error: unknown) {
  const field = error instanceof ApiError ? error.details?.field : undefined;
  return typeof field === "string" ? field.replace(/^(spec|env)(?=\.|$)/, "$1_json") : undefined;
}

function isSaveRejection(error: unknown) {
  if (!(error instanceof ApiError)) return false;
  return isDefinitiveRejection(error)
    || error.code === "SSH_AUTH_FAILED" || error.code === "SSH_CONNECT_FAILED" || error.code === "SSH_TIMEOUT"
    || (error.code === "INTERNAL_ERROR" && error.details?.step === "check workload directory absent");
}

type LoadState<T> = { api: Api; path: string; version: string | number; data?: T; error?: unknown };

function useLoad<T, Result>(api: Api, path: string | undefined, version: string | number, select: (data: T) => Result) {
  const [state, setState] = useState<LoadState<Result>>();

  useEffect(() => {
    if (!path) {
      setState(undefined);
      return;
    }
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
    data_mappings: data.data_mappings ?? {},
  };
}

function selectWorkloadConfig(data: WorkloadConfigData) {
  const detail = selectWorkloadDetail(data);
  return { ...detail, spec_json: detail.spec_json ?? {}, env_json: data.env_json ?? data.env ?? {} };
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
            {!readOnly && !creating && (
              <button type="button" className="button primary" onClick={() => setShowCreate(true)}>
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
  const [showEdit, setShowEdit] = useState(false);
  const [saved, setSaved] = useState(false);
  const editButton = useRef<HTMLButtonElement>(null);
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
      if (operations.get(id) === previous && previous?.kind !== "submitting" && !completedRemoval(previous)) {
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
  const editing = !readOnly && showEdit;

  function closeEditor(refreshDetail = false) {
    setShowEdit(false);
    if (refreshDetail) setCheckAttempt((attempt) => attempt + 1);
    requestAnimationFrame(() => editButton.current?.focus());
  }

  async function submitAction(action: Action) {
    const previous = operations.get(id);
    if (readOnly || actionBlocked || previous?.kind === "submitting" || previous?.kind === "uncertain" || activeReceipt(previous)) return;
    if (action === "remove") {
      if (!item || !window.confirm([
        `确认从 ${server?.name ?? item.server_id} 卸载「${item.name}」（${item.slug}）？`,
        ...(item.deployed_revision === 0 ? [item.type === "docker_compose"
          ? "若草稿从未进入远端变更，后端只读确认工作目录以及同名项目的容器、网络和卷均不存在，才会完成卸载。"
          : "若草稿从未进入远端变更，卸载仅删除本地工作负载记录，保留远端原有数据。"] : []),
        "对于已进入远端变更的工作负载，卸载会清理受管运行资源和工作目录。目录内受保护的当前及历史映射目标和必要的父目录将保留，其余内容将删除。",
        "若无法确认清理安全，任务会失败并保留工作负载记录。",
        ...(item.type === "docker_compose" ? ["Docker 卷将保留。"] : []),
        "任务成功后将删除工作负载记录。",
      ].join("\n\n"))) return;
    }
    operations.set(id, { kind: "submitting", action });
    if (action === "deploy") setSaved(false);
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

  if (operation?.kind === "task" && completedRemoval(operation)) {
    return <section className="panel workloads-detail-header">
      <a className="button ghost" href={workloadsRoute}><Icon name="arrow-left" size={16} />返回工作负载</a>
      <h2 className="workloads-title" role="status">{item?.name ?? "工作负载"}已卸载</h2>
      <a className="workloads-task-link" href={`#${taskPath(operation.id)}`}>查看卸载任务 <span className="mono">{operation.id}</span></a>
      {detail.error !== undefined && !(detail.error instanceof ApiError && detail.error.status === 404) && <ErrorNotice error={detail.error} />}
    </section>;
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
          <div className="workloads-controls">
            <button type="button" className="button ghost" disabled={detail.loading || checkingTasks || operation?.kind === "submitting"}
              onClick={() => setCheckAttempt((attempt) => attempt + 1)}>
              <Icon name="refresh" size={16} />{readOnly ? "刷新详情" : "检查状态"}
            </button>
            {!readOnly && item && (
              <button type="button" ref={editButton} className="button" aria-expanded={editing}
                disabled={editing || detail.error !== undefined} onClick={() => {
                  setSaved(false);
                  setShowEdit(true);
                }}>
                编辑配置
              </button>
            )}
          </div>
        </div>
        {detail.loading && <p className="muted" role="status">正在读取工作负载…</p>}
        {detail.error !== undefined && <ErrorNotice error={detail.error} />}
        {item?.description && <p className="workloads-description">{item.description}</p>}
        {saved && <p role="status">配置已保存。通过部署将变更应用到目标服务器。</p>}
      </header>
      {editing && (
        <EditWorkload api={api} id={id} refresh={refresh} onClose={closeEditor} onSaved={() => {
          setSaved(true);
          closeEditor(true);
        }} />
      )}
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
          <MappingDetail mappings={item.data_mappings} />
          {!readOnly && (
            <section className="panel workloads-actions">
              <h3>运行操作</h3>
              {!!item.data_mappings?.directory?.length && <DirectoryMirrorWarning />}
              {item.deployed_revision === 0 && <p className="muted">首次部署会复查草稿的工作目录。部署成功后可用{timer ? "计划控制和手动触发" : "启停和重启"}。</p>}
              <div className="workloads-controls">
                {actions.map((action) => (
                  <button key={action} type="button" className={action === "deploy" ? "button primary" : "button"}
                    disabled={actionBlocked} onClick={() => { void submitAction(action); }}>
                    {action === "deploy" && item.deployed_revision > 0 ? "重新部署" : actionLabel(action, timer)}
                  </button>
                ))}
                <button type="button" className="button danger" disabled={actionBlocked} onClick={() => { void submitAction("remove"); }}>卸载</button>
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

function readPrimarySpec(type: WorkloadType, fields: FormData): Record<string, unknown> {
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

function WorkloadDesiredState({ type, value }: { type: WorkloadType; value?: string }) {
  const timer = type === "systemd_timer";
  return (
    <label className="field"><span>部署期望</span>
      <select key={String(timer)} name="desired_state" defaultValue={value ?? (timer ? "enabled" : "running")}>
        {timer ? <><option value="enabled">启用</option><option value="disabled">停用</option></>
          : <><option value="running">运行</option><option value="stopped">停止</option></>}
      </select>
    </label>
  );
}

function WorkloadSpecFields({ type, artifacts, spec = {} }: {
  type: WorkloadType;
  artifacts: { data?: ReturnType<typeof selectArtifacts>; loading: boolean };
  spec?: Record<string, unknown>;
}) {
  const [scheduleType, setScheduleType] = useState(spec.schedule_type === "cron" ? "cron" : "on_calendar");
  const text = (key: string) => typeof spec[key] === "string" ? spec[key] : "";

  switch (type) {
    case "binary": {
      const current = text("artifact_id");
      const currentArtifact = artifacts.data?.find((artifact) => artifact.id === current);
      return <label className="field workloads-wide"><span>部署成品</span>
        <select name="artifact_id" required defaultValue={current}>
          <option value="" disabled>{artifacts.loading ? "正在读取成品…" : artifacts.data?.length ? "请选择成品" : "暂无可选成品"}</option>
          {current && <option value={current}>{currentArtifact ? `${currentArtifact.name} · ${currentArtifact.version}` : current}</option>}
          {artifacts.data?.filter((artifact) => artifact.id !== current)
            .map((artifact) => <option key={artifact.id} value={artifact.id}>{artifact.name} · {artifact.version}</option>)}
        </select>
      </label>;
    }
    case "systemd_service":
      return <label className="field workloads-wide"><span>启动命令（ExecStart）</span>
        <input className="mono" name="exec_start" required defaultValue={text("exec_start")} />
      </label>;
    case "docker_compose":
      return <>
        <label className="field workloads-wide"><span>Compose YAML</span>
          <textarea className="mono" name="compose_yaml" required rows={7} defaultValue={text("compose_yaml")} />
        </label>
        <label className="workloads-check"><input type="checkbox" name="pull_before_up" defaultChecked={spec.pull_before_up === true} />启动前拉取镜像</label>
      </>;
    case "systemd_timer":
      return <>
        <label className="field"><span>计划格式</span>
          <select name="schedule_type" value={scheduleType} onChange={(event) => setScheduleType(event.target.value === "cron" ? "cron" : "on_calendar")}>
            <option value="on_calendar">OnCalendar</option><option value="cron">Cron</option>
          </select>
        </label>
        <label className="field"><span>计划表达式</span><input className="mono" name="schedule" required defaultValue={text("schedule")}
          placeholder={scheduleType === "cron" ? "0 3 * * *" : "daily"} />
          {scheduleType === "cron" && <small className="muted">五段时间字段使用普通空格分隔。</small>}
        </label>
        <label className="field workloads-wide"><span>启动命令（ExecStart）</span><input className="mono" name="exec_start" defaultValue={text("exec_start")} />
          <small className="muted">启动命令和脚本至少填写一项，同时填写时优先使用启动命令。</small>
        </label>
        <label className="field workloads-wide"><span>脚本内容</span><textarea className="mono" name="script_content" rows={5} defaultValue={text("script_content")} /></label>
        <label className="workloads-check"><input type="checkbox" name="persistent" defaultChecked={spec.persistent !== false} />补跑错过的计划</label>
      </>;
  }
}

function CreateWorkload({ api, refresh, servers, initialServer, onClose }: Pick<ListProps, "api" | "refresh" | "servers"> & {
  initialServer: string;
  onClose: () => void;
}) {
  const [type, setType] = useState<WorkloadType>("binary");
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState<unknown>();
  const [serverId, setServerId] = useState(initialServer);
  const [slug, setSlug] = useState("");
  const [lookup, setLookup] = useState<{ serverId: string; slug: string }>();
  const [lookupAttempt, setLookupAttempt] = useState(0);
  const lookupPath = lookup ? `/workloads?${new URLSearchParams({ server_id: lookup.serverId })}` : undefined;
  const checked = useLoad(api, lookupPath, lookupAttempt, selectWorkloads);
  const found = lookup && checked.data?.find((row) => row.server_id === lookup.serverId && row.slug === lookup.slug);
  const lookupBlocked = lookup && (checked.loading || checked.error !== undefined
    || (found && serverId === lookup.serverId && slug === lookup.slug));
  const submitting = useRef(false);
  const artifacts = useLoad(api, type === "binary" ? "/artifacts" : undefined, refresh, selectArtifacts);
  const artifactUnavailable = type === "binary" && (artifacts.loading || !artifacts.data?.length);

  async function create(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (submitting.current || artifactUnavailable || lookupBlocked) return;
    const form = event.currentTarget;
    const fields = new FormData(form);
    setError(undefined);
    setLookup(undefined);
    try {
      const spec_json = readPrimarySpec(type, fields);
      const mappings = readMappings(fields);
      submitting.current = true;
      setSaving(true);
      const { data } = await api<Workload>("/workloads", {
        method: "POST",
        ...jsonBody({
          server_id: serverId,
          slug,
          name: String(fields.get("name") ?? "").trim(),
          description: String(fields.get("description") ?? "").trim(),
          type,
          desired_state: fields.get("desired_state"),
          spec_json,
          ...(Object.keys(mappings).length ? { data_mappings: mappings } : {}),
        }),
        signal: AbortSignal.timeout(saveTimeoutMs),
      });
      if (!data?.id || typeof data.id !== "string" || data.server_id !== serverId || data.slug !== slug) {
        throw new Error("创建回执无法确认目标工作负载。");
      }
      if (form.isConnected) window.location.hash = `#${workloadPath(data.id)}`;
    } catch (failure) {
      if (submitting.current && !isSaveRejection(failure)) {
        setLookupAttempt((attempt) => attempt + 1);
        setLookup({ serverId, slug });
      }
      setError(failure);
      submitting.current = false;
      setSaving(false);
    }
  }

  const errorField = workloadErrorField(error);

  return (
    <section className="panel workloads-form">
      <header className="panel-header workloads-header"><h2>新建工作负载</h2></header>
      <form onSubmit={(event) => { void create(event); }}>
        <fieldset className="form-grid" disabled={saving}>
          <label className="field"><span>名称</span><input name="name" required /></label>
          <label className="field"><span>目标服务器</span>
            <select name="server_id" required value={serverId} onChange={(event) => setServerId(event.target.value)}>
              <option value="" disabled>{servers.loading ? "正在读取服务器…" : "请选择服务器"}</option>
              {servers.data?.map((server) => <option key={server.id} value={server.id}>{server.name} · {server.host}</option>)}
            </select>
          </label>
          <label className="field"><span>标识</span><input name="slug" required value={slug} onChange={(event) => setSlug(event.target.value)} pattern={'[a-z0-9][a-z0-9\\-]{0,47}'} maxLength={48} />
            <small className="muted">小写字母、数字和连字符，最多 48 位，以字母或数字开头。</small>
          </label>
          <label className="field"><span>类型</span>
            <select value={type} onChange={(event) => { setType(event.target.value as WorkloadType); setError(undefined); }}>
              {Object.entries(workloadLabels).map(([value, label]) => <option key={value} value={value}>{label}</option>)}
            </select>
          </label>
          <WorkloadDesiredState type={type} />
          <label className="field"><span>备注（可选）</span><input name="description" /></label>
          <WorkloadSpecFields type={type} artifacts={artifacts} />
          <MappingFields />
        </fieldset>
        <p className="muted">显示名称可以重复。保存时会核验目标服务器上的标识和工作目录；已有空目录、文件或符号链接也算占用。</p>
        {servers.error !== undefined && <ErrorNotice error={servers.error} />}
        {type === "binary" && artifacts.error !== undefined && <ErrorNotice error={artifacts.error} />}
        {error !== undefined && <ErrorNotice error={error} />}
        {typeof errorField === "string" && <p className="muted">请检查字段 <code>{errorField}</code>。</p>}
        {lookup && <div className="workloads-notice">
          <p role="status">创建回执不明。{checked.loading ? "正在核对" : "查证目标"}服务器 {servers.data?.find((s) => s.id === lookup.serverId)?.name ?? lookup.serverId} 上的标识 <code>{lookup.slug}</code>。
            {!checked.loading && checked.error === undefined && (found
              ? <> 已有同标识记录，请<a href={`#${workloadPath(found.id)}`}>查看配置</a>并核对。</>
              : " 当前未找到记录，可再次核对或手动重试创建。")}
          </p>
          {checked.error !== undefined && <ErrorNotice error={checked.error} />}
          <button type="button" className="button ghost" disabled={checked.loading}
            onClick={() => setLookupAttempt((attempt) => attempt + 1)}>核对创建状态</button>
        </div>}
        <div className="workloads-controls">
          <button type="submit" className="button primary" disabled={saving || !servers.data?.length || artifactUnavailable || Boolean(lookupBlocked)}>
            {saving ? "保存中…" : "创建配置"}
          </button>
          <button type="button" className="button ghost" disabled={saving} onClick={onClose}>取消</button>
        </div>
      </form>
    </section>
  );
}

const primarySpecFields: Record<WorkloadType, string[]> = {
  binary: ["artifact_id"],
  systemd_service: ["exec_start"],
  docker_compose: ["compose_yaml", "pull_before_up"],
  systemd_timer: ["schedule_type", "schedule", "persistent", "exec_start", "script_content"],
};

function isObject(value: unknown): value is Record<string, unknown> {
  return value !== null && typeof value === "object" && !Array.isArray(value);
}

function readObject(fields: FormData, key: string, label: string): Record<string, unknown> {
  let value: unknown;
  try {
    value = JSON.parse(String(fields.get(key) ?? ""));
  } catch {
    throw new Error(`${label}须填写有效的 JSON 对象。`);
  }
  if (!isObject(value)) throw new Error(`${label}须填写 JSON 对象。`);
  return value;
}

function orderedJSON(value: unknown) {
  return JSON.stringify(value, (_, entry: unknown) => isObject(entry)
    ? Object.fromEntries(Object.keys(entry).sort().map((key) => [key, entry[key]]))
    : entry);
}

type EditableWorkload = ReturnType<typeof selectWorkloadConfig>;
type WorkloadPatch = Partial<Pick<EditableWorkload, "name" | "description" | "desired_state" | "spec_json" | "env_json" | "data_mappings">>;

function workloadPatch(item: EditableWorkload, fields: FormData): WorkloadPatch {
  const patch: WorkloadPatch = {};
  const name = String(fields.get("name") ?? "").trim();
  const description = String(fields.get("description") ?? "");
  const desiredState = String(fields.get("desired_state") ?? "");
  if (name !== item.name) patch.name = name;
  if (description !== item.description.replace(/\r\n?/g, "\n")) patch.description = description;
  if (desiredState !== item.desired_state) patch.desired_state = desiredState;

  const additionalSpec = fields.has("additional_spec") ? readObject(fields, "additional_spec", "其他配置字段") : {};
  if (primarySpecFields[item.type].some((key) => Object.hasOwn(additionalSpec, key))) {
    throw new Error("请在上方对应的表单字段中修改主要配置。");
  }
  const primarySpec = readPrimarySpec(item.type, fields);
  for (const key of ["compose_yaml", "script_content"]) {
    const existing = item.spec_json[key];
    // Textarea values use LF. Preserve existing line endings when the text was not edited.
    if (typeof existing === "string" && primarySpec[key] === existing.replace(/\r\n?/g, "\n")) {
      primarySpec[key] = existing;
    }
  }
  const spec = { ...additionalSpec, ...primarySpec };
  if (orderedJSON(spec) !== orderedJSON(item.spec_json)) patch.spec_json = spec;

  const env = readObject(fields, "env_json", "环境变量");
  if (Object.values(env).some((value) => typeof value !== "string")) {
    throw new Error("环境变量的值须为字符串。");
  }
  if (orderedJSON(env) !== orderedJSON(item.env_json)) patch.env_json = env as Record<string, string>;
  const mappings = readMappings(fields);
  if (orderedJSON(mappings.file ?? []) !== orderedJSON(item.data_mappings?.file ?? [])
    || orderedJSON(mappings.directory ?? []) !== orderedJSON(item.data_mappings?.directory ?? [])) {
    patch.data_mappings = mappings;
  }
  return patch;
}

function EditWorkload({ api, id, refresh, onClose, onSaved }: {
  api: Api;
  id: string;
  refresh: number;
  onClose: (refreshDetail?: boolean) => void;
  onSaved: () => void;
}) {
  const config = useLoad(api, workloadPath(id), 0, selectWorkloadConfig);
  return (
    <section className="panel workloads-form" aria-labelledby="workloads-edit-title">
      <header className="panel-header workloads-header"><h3 id="workloads-edit-title">编辑期望配置</h3></header>
      {config.data ? <WorkloadEditor api={api} item={config.data} refresh={refresh} onClose={onClose} onSaved={onSaved} /> : (
        <div>
          {config.loading && <p className="muted" role="status">正在读取配置…</p>}
          {config.error !== undefined && <ErrorNotice error={config.error} />}
          <button type="button" className="button ghost" onClick={() => onClose()}>取消</button>
        </div>
      )}
    </section>
  );
}

function selectRevision(data: Workload) {
  if (!data?.id || !Number.isInteger(data.config_revision) || data.config_revision < 1) {
    throw new Error("无法确认最新配置修订。");
  }
  return { id: data.id, revision: data.config_revision };
}

function WorkloadEditor({ api, item, refresh, onClose, onSaved }: {
  api: Api;
  item: EditableWorkload;
  refresh: number;
  onClose: (refreshDetail?: boolean) => void;
  onSaved: () => void;
}) {
  const [saving, setSaving] = useState(false);
  const [checkAttempt, setCheckAttempt] = useState(0);
  const [error, setError] = useState<unknown>();
  const inFlight = useRef(false);
  const path = workloadPath(item.id);
  const artifacts = useLoad(api, item.type === "binary" ? "/artifacts" : undefined, refresh, selectArtifacts);
  const additionalSpec = Object.fromEntries(Object.entries(item.spec_json)
    .filter(([key]) => !primarySpecFields[item.type].includes(key)));
  const checked = useLoad(api, checkAttempt ? path : undefined, checkAttempt, selectRevision);
  const checking = checkAttempt > 0 && checked.loading;
  const revision = checkAttempt > 0 && !checking && checked.error === undefined && checked.data?.id === item.id
    ? checked.data.revision : undefined;
  const busy = saving || checking;
  const canSave = !busy && (checkAttempt === 0 || revision === item.config_revision);
  const errorField = workloadErrorField(error);

  async function save(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (inFlight.current || !canSave) return;
    const form = event.currentTarget;
    setError(undefined);
    try {
      const patch = workloadPatch(item, new FormData(form));
      if (!Object.keys(patch).length) throw new Error("没有需要保存的变更。");
      inFlight.current = true;
      setSaving(true);
      const { data } = await api<Workload>(path, {
        method: "PATCH",
        ...jsonBody(patch),
        signal: AbortSignal.timeout(saveTimeoutMs),
      });
      if (data?.id !== item.id || !Number.isInteger(data.config_revision) || data.config_revision <= item.config_revision) {
        throw new Error("保存响应中缺少新的配置修订。");
      }
      if (form.isConnected) onSaved();
    } catch (failure) {
      setError(failure);
      if (inFlight.current && !isSaveRejection(failure)) setCheckAttempt((attempt) => attempt + 1);
      else setCheckAttempt(0);
    } finally {
      inFlight.current = false;
      setSaving(false);
    }
  }

  return (
    <form onSubmit={(event) => { void save(event); }}>
      <fieldset className="form-grid" disabled={busy}>
        <label className="field"><span>名称</span><input name="name" required defaultValue={item.name} autoFocus /></label>
        <WorkloadDesiredState type={item.type} value={item.desired_state} />
        <label className="field workloads-wide"><span>备注（可选）</span><textarea name="description" rows={2} defaultValue={item.description} /></label>
        <WorkloadSpecFields type={item.type} artifacts={artifacts} spec={item.spec_json} />
        <MappingFields mappings={item.data_mappings} />
        {(item.type !== "docker_compose" || Object.keys(additionalSpec).length > 0) && (
          <details className="workloads-spec workloads-wide">
            <summary>其他配置字段</summary>
            <label className="field"><span>其他配置字段（JSON）</span>
              <textarea className="mono" name="additional_spec" rows={5} defaultValue={JSON.stringify(additionalSpec, null, 2)} />
            </label>
          </details>
        )}
        <details className="workloads-spec workloads-wide">
          <summary>环境变量</summary>
          <label className="field"><span>环境变量（JSON）</span>
            <textarea className="mono" name="env_json" rows={5} autoComplete="off" spellCheck={false}
              defaultValue={JSON.stringify(item.env_json, null, 2)} />
            <small className="muted">值使用字符串。填写 <code>{"{}"}</code> 可清空环境变量。</small>
          </label>
        </details>
      </fieldset>
      {item.deployed_revision === 0 && <p className="muted">尚未写入远端的草稿，保存时会复查 <code>{item.slug}</code> 对应的工作目录。核验失败时保留原配置和修订号。</p>}
      {artifacts.error !== undefined && <ErrorNotice error={artifacts.error} />}
      {error !== undefined && <ErrorNotice error={error} />}
      {typeof errorField === "string" && <p className="muted">请检查字段 <code>{errorField}</code>。</p>}
      {checkAttempt > 0 && <div className="workloads-notice">
        <p role="status">保存回执不明。{checking ? "正在读取最新配置修订…" : revision === undefined
          ? "暂时无法确认最新配置，请再次核对。" : revision === item.config_revision
          ? `当前仍为修订 ${revision}，可核对后手动重试。`
          : `当前为修订 ${revision}，编辑时为修订 ${item.config_revision}。请保留需要的输入，重新打开编辑器核对最新配置。`}</p>
        {checked.error !== undefined && <ErrorNotice error={checked.error} />}
      </div>}
      <div className="workloads-controls">
        <button type="submit" className="button primary" disabled={!canSave}>
          {saving ? "保存中…" : "保存配置"}
        </button>
        {checkAttempt > 0 && (
          <button type="button" className="button" disabled={busy} onClick={() => setCheckAttempt((attempt) => attempt + 1)}>
            {checking ? "检查中…" : "核对保存状态"}
          </button>
        )}
        <button type="button" className="button ghost" disabled={busy} onClick={() => onClose(checkAttempt > 0)}>取消</button>
      </div>
    </form>
  );
}
