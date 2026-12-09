import { useEffect, useRef, useState } from "react";
import type { FormEvent, ReactNode } from "react";
import { ApiError } from "./api";
import type { Api, Envelope } from "./api";
import type { Artifact, Task } from "./types";
import { actionLabels, Badge, Empty, ErrorNotice, formatDate, formatSize, Icon, mappingKindLabels, mappingResultLabels, syncFailureStageLabels } from "./ui";
import "./resources.css";

type ResourcePageProps = { api: Api; selectedId?: string; refresh: number; readOnly?: boolean };
type ArtifactDetails = Artifact & { storage_path?: string };
type RequestState<T> = {
  api: Api;
  path: string;
  pending: boolean;
  result?: Envelope<T>;
  error?: { cause: unknown };
};

const pollInterval = 3_000;
const taskPageSize = 20;
const taskStatuses = [
  ["pending", "排队中"],
  ["running", "运行中"],
  ["succeeded", "成功"],
  ["failed", "失败"],
] as const;

function needsVerification(error: unknown) {
  return !(error instanceof ApiError) || error.status < 400 || error.status >= 500;
}

function useResource<T>(api: Api, path: string, refresh: number, shouldPoll?: (data: T) => boolean) {
  const [request, setRequest] = useState<RequestState<T>>();
  const [attempt, setAttempt] = useState(0);
  const activeRequest = useRef<{ api: Api; path: string } | undefined>(undefined);

  useEffect(() => {
    const controller = new AbortController();
    let timer: number | undefined;
    let polling = activeRequest.current?.api === api && activeRequest.current.path === path;
    const previousResult = (previous?: RequestState<T>) =>
      previous?.api === api && previous.path === path ? previous.result : undefined;

    setRequest((previous) => ({ api, path, pending: true, result: previousResult(previous) }));

    async function load() {
      try {
        const result = await api<T>(path, { signal: controller.signal });
        if (controller.signal.aborted) return;
        polling = shouldPoll?.(result.data) ?? false;
        setRequest({ api, path, pending: false, result });
      } catch (cause) {
        if (controller.signal.aborted) return;
        const status = cause instanceof ApiError ? cause.status : 0;
        if (status >= 400 && status < 500 && status !== 429) polling = false;
        setRequest((previous) => ({
          api,
          path,
          pending: false,
          result: status === 401 || status === 404 ? undefined : previousResult(previous),
          error: { cause },
        }));
      }
      activeRequest.current = polling ? { api, path } : undefined;
      if (polling) timer = window.setTimeout(load, pollInterval);
    }

    void load();
    return () => {
      controller.abort();
      window.clearTimeout(timer);
    };
  }, [api, path, refresh, attempt, shouldPoll]);

  const current = request?.api === api && request.path === path ? request : undefined;
  return {
    result: current?.result,
    error: current?.error,
    pending: current?.pending ?? true,
    reload: () => setAttempt((previous) => previous + 1),
  };
}

function resourcePath(resource: "artifacts" | "tasks", id: string) {
  return `/${resource}/${encodeURIComponent(id)}`;
}

function ResourceTable({ label, columns, children }: { label: string; columns: string[]; children: ReactNode }) {
  return (
    <div className="table-scroll resources-table" role="region" aria-label={label} tabIndex={0}>
      <table className="data-table" aria-label={label}>
        <thead>
          <tr>{columns.map((column) => <th key={column} scope="col">{column}</th>)}</tr>
        </thead>
        <tbody>{children}</tbody>
      </table>
    </div>
  );
}

function DetailField({ label, children, wide }: { label: string; children: ReactNode; wide?: boolean }) {
  return (
    <div className={wide ? "resources-detail-wide" : undefined}>
      <dt className="muted">{label}</dt>
      <dd>{children}</dd>
    </div>
  );
}

function DateValue({ value }: { value?: string | null }) {
  return value ? <time dateTime={value} title={value}>{formatDate(value)}</time> : <>—</>;
}

export function ArtifactsPage({ api, selectedId, refresh, readOnly = false }: ResourcePageProps) {
  const [search, setSearch] = useState("");
  return (
    <div className="resources-page">
      {selectedId !== undefined
        ? <ArtifactDetail key={`${readOnly}:${selectedId}`} api={api} id={selectedId} refresh={refresh} readOnly={readOnly} />
        : <ArtifactsList key={String(readOnly)} api={api} refresh={refresh} readOnly={readOnly} search={search} onSearch={setSearch} />}
    </div>
  );
}

function ArtifactsList({ api, refresh, readOnly, search, onSearch }: ResourcePageProps & { search: string; onSearch: (value: string) => void }) {
  const query = useResource<Artifact[]>(api, "/artifacts", refresh);
  const [showUpload, setShowUpload] = useState(false);
  const [uploaded, setUploaded] = useState<Artifact>();
  const artifacts = query.result?.data;
  const term = search.trim().toLowerCase();
  const matches = artifacts?.filter(({ name, version, filename }) =>
    [name, version, filename].some((value) => value.toLowerCase().includes(term)),
  );

  return (
    <section className="panel resources-panel" aria-labelledby="artifacts-list-heading">
      <header className="panel-header resources-toolbar">
        <div>
          <h2 id="artifacts-list-heading">成品列表</h2>
          {artifacts && <p className="muted resources-count">共 {artifacts.length} 项{term && `，匹配 ${matches?.length} 项`}</p>}
        </div>
        <div className="resources-actions">
          <button className="button ghost" type="button" onClick={query.reload} disabled={query.pending}><Icon name="refresh" size={16} />刷新</button>
          {!readOnly && !showUpload && (
            <button className="button primary" type="button" onClick={() => { setUploaded(undefined); setShowUpload(true); }}><Icon name="upload" size={16} />上传成品</button>
          )}
        </div>
      </header>
      {!readOnly && showUpload && (
        <ArtifactUpload
          api={api}
          verifying={query.pending || Boolean(query.error)}
          onCancel={() => setShowUpload(false)}
          onVerify={query.reload}
          onUploaded={(artifact) => {
            setUploaded(artifact);
            setShowUpload(false);
            query.reload();
          }}
        />
      )}
      {uploaded && (
        <p className="resources-feedback" role="status">
          已上传 <a className="resources-link" href={`#${resourcePath("artifacts", uploaded.id)}`}>{uploaded.name}（{uploaded.version}）</a>
        </p>
      )}
      <label className="field resources-filter">
        <span>搜索成品</span>
        <input type="search" placeholder="名称、版本或文件名" value={search} onChange={(event) => onSearch(event.target.value)} />
      </label>
      {query.error && <ErrorNotice error={query.error.cause} />}
      {query.pending && !artifacts && <p className="muted" role="status">正在读取成品…</p>}
      {matches && (matches.length > 0 ? (
        <ResourceTable label="成品列表" columns={["名称", "版本", "文件名", "大小", "上传时间"]}>
          {matches.map((artifact) => (
            <tr key={artifact.id}>
              <td><a className="resources-link" href={`#${resourcePath("artifacts", artifact.id)}`}>{artifact.name}</a></td>
              <td className="mono">{artifact.version}</td>
              <td>{artifact.filename}</td>
              <td className="resources-nowrap">{formatSize(artifact.size_bytes)}</td>
              <td className="resources-nowrap"><DateValue value={artifact.created_at} /></td>
            </tr>
          ))}
        </ResourceTable>
      ) : term && artifacts?.length ? (
        <Empty title="没有匹配的成品"><button className="button ghost" type="button" onClick={() => onSearch("")}>清除筛选</button></Empty>
      ) : (
        <Empty title="暂无成品" description="上传文件后即可在工作负载中引用成品。" />
      ))}
    </section>
  );
}

const uploadValidation: Record<string, string> = {
  required: "请填写此项。",
  invalid_characters: "此项含有控制字符。",
  invalid_filename: "文件名无效，请选择文件名有效的文件。",
  unexpected_eof: "文件读取中断，请重新选择文件。",
};

function ArtifactUpload({ api, verifying, onCancel, onVerify, onUploaded }: {
  api: Api;
  verifying: boolean;
  onCancel: () => void;
  onVerify: () => void;
  onUploaded: (artifact: Artifact) => void;
}) {
  const [uploading, setUploading] = useState(false);
  const [failure, setFailure] = useState<{ cause: unknown }>();
  const [missing, setMissing] = useState<string>();
  const error = failure?.cause instanceof ApiError ? failure.cause : undefined;
  const serverField = error?.details?.field;
  const field = missing ?? (serverField === "filename" ? "file" : serverField);
  const reason = missing ? "required" : error?.details?.reason;
  const fieldHint = typeof reason === "string" && Object.hasOwn(uploadValidation, reason)
    ? uploadValidation[reason]
    : "请检查此项。";
  const verifyUpload = failure && needsVerification(failure.cause);
  const maxBytes = error?.details?.max_bytes;

  async function upload(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (uploading || (verifyUpload && verifying)) return;
    const body = new FormData(event.currentTarget);
    const missingField = ["name", "version"].find((name) => !String(body.get(name) ?? "").trim());
    setFailure(undefined);
    setMissing(missingField);
    if (missingField) {
      event.currentTarget.querySelector<HTMLInputElement>(`input[name="${missingField}"]`)?.focus();
      return;
    }

    setUploading(true);
    try {
      const { data } = await api<Artifact>("/artifacts", { method: "POST", body });
      onUploaded(data);
    } catch (cause) {
      setFailure({ cause });
      if (needsVerification(cause)) onVerify();
    } finally {
      setUploading(false);
    }
  }

  return (
    <form className="resources-upload" aria-labelledby="artifact-upload-heading" onSubmit={upload}>
      <h3 id="artifact-upload-heading">上传新成品</h3>
      <fieldset className="form-grid resources-upload-fields" disabled={uploading}>
        {([["name", "名称", "text"], ["version", "版本", "text"], ["file", "文件", "file"]] as const).map(([name, label, type]) => (
          <label className="field" key={name}>
            <span>{label}</span>
            <input name={name} type={type} required autoFocus={name === "name"} aria-invalid={field === name || undefined} aria-describedby={field === name ? `artifact-upload-${name}-error` : undefined} />
            {field === name && <span className="resources-error-text" id={`artifact-upload-${name}-error`}>{fieldHint}</span>}
          </label>
        ))}
      </fieldset>
      {failure && <ErrorNotice error={failure.cause} />}
      {error?.status === 413 && <p>文件超过服务端允许的大小{typeof maxBytes === "number" && `（${formatSize(maxBytes)}）`}。请选择更小的文件。</p>}
      {verifyUpload && <p>请在成品列表中核对上传结果后再重试。</p>}
      <div className="resources-actions">
        <button className="button primary" type="submit" disabled={uploading || Boolean(verifyUpload && verifying)}>{uploading ? "正在上传…" : "开始上传"}</button>
        <button className="button ghost" type="button" disabled={uploading} onClick={onCancel}>取消</button>
      </div>
    </form>
  );
}

function ArtifactDetail({ api, id, refresh, readOnly }: { api: Api; id: string; refresh: number; readOnly: boolean }) {
  const path = resourcePath("artifacts", id);
  const query = useResource<ArtifactDetails>(api, path, refresh);
  const [confirming, setConfirming] = useState(false);
  const [deleting, setDeleting] = useState(false);
  const [deleted, setDeleted] = useState(false);
  const [failure, setFailure] = useState<{ cause: unknown }>();
  const artifact = query.result?.data;
  const error = failure?.cause instanceof ApiError ? failure.cause : undefined;
  const workloadIds = error?.details?.workload_ids;
  const protectedArtifact = error?.status === 409 && error.code === "ARTIFACT_IN_USE";
  const canDelete = !readOnly && !query.pending && !query.error && !deleting;

  async function deleteArtifact() {
    if (!canDelete || !confirming) return;
    setDeleting(true);
    setFailure(undefined);
    try {
      const { data } = await api<{ deleted: boolean }>(path, { method: "DELETE" });
      if (data.deleted !== true) throw new Error("服务端未确认删除结果。");
      setDeleted(true);
    } catch (cause) {
      setFailure({ cause });
      if (needsVerification(cause) || (cause instanceof ApiError && cause.status === 404)) query.reload();
    } finally {
      setDeleting(false);
      setConfirming(false);
    }
  }

  return (
    <section className="panel resources-panel" aria-labelledby="artifact-detail-heading">
      <div className="resources-toolbar">
        <a className="resources-link resources-back" href="#/artifacts"><Icon name="arrow-left" size={16} />返回成品列表</a>
        {!deleted && <button className="button ghost" type="button" onClick={query.reload} disabled={query.pending || deleting}><Icon name="refresh" size={16} />刷新</button>}
      </div>
      <header className="panel-header resources-toolbar">
        <h2 id="artifact-detail-heading">{artifact?.name ?? "成品详情"}</h2>
        {artifact && !readOnly && !confirming && !deleted && (
          <button className="button ghost resources-danger" type="button" disabled={!canDelete} onClick={() => setConfirming(true)}><Icon name="trash" size={16} />删除成品</button>
        )}
      </header>
      {deleted ? <p className="resources-feedback" role="status">成品已删除。</p> : (
        <>
          {query.error && <ErrorNotice error={query.error.cause} />}
          {query.pending && !artifact && <p className="muted" role="status">正在读取成品…</p>}
          {artifact && (
            <dl className="resources-details">
              <DetailField label="版本"><code className="mono">{artifact.version}</code></DetailField>
              <DetailField label="文件名">{artifact.filename}</DetailField>
              <DetailField label="大小">{formatSize(artifact.size_bytes)}</DetailField>
              <DetailField label="上传时间"><DateValue value={artifact.created_at} /></DetailField>
              <DetailField label="成品 ID" wide><code className="mono">{artifact.id}</code></DetailField>
              <DetailField label="SHA-256" wide><code className="mono">{artifact.sha256}</code></DetailField>
              {artifact.storage_path && <DetailField label="后端存储路径" wide><code className="mono">{artifact.storage_path}</code></DetailField>}
            </dl>
          )}
          {!readOnly && confirming && artifact && (
            <section className="resources-confirm" aria-labelledby="artifact-delete-heading">
              <h3 id="artifact-delete-heading">确认删除成品</h3>
              <p>删除 <strong>{artifact.name}（{artifact.version}）</strong>？此操作无法撤销。</p>
              <p className="muted">{artifact.filename} · <code className="mono">{artifact.id}</code></p>
              <div className="resources-actions">
                <button className="button ghost" type="button" autoFocus disabled={deleting} onClick={() => setConfirming(false)}>取消</button>
                <button className="button danger" type="button" disabled={!canDelete} onClick={deleteArtifact}>{deleting ? "正在删除…" : "确认删除"}</button>
              </div>
            </section>
          )}
          {failure && <ErrorNotice error={failure.cause} />}
          {protectedArtifact && (
            <div className="resources-feedback">
              <code className="mono">{error.code}</code>
              {Array.isArray(workloadIds) && workloadIds.length > 0 && (
                <>
                  <p className="muted">关联工作负载</p>
                  <ul>
                    {workloadIds.filter((value): value is string => typeof value === "string").map((workloadId) => (
                      <li key={workloadId}><a className="resources-link mono" href={`#/workloads/${encodeURIComponent(workloadId)}`}>{workloadId}</a></li>
                    ))}
                  </ul>
                </>
              )}
            </div>
          )}
        </>
      )}
    </section>
  );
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
    <section className="panel resources-panel" aria-labelledby="tasks-list-heading">
      <header className="panel-header resources-toolbar">
        <div>
          <h2 id="tasks-list-heading">任务列表</h2>
          {total !== undefined && <p className="muted resources-count">共 {total} 项</p>}
        </div>
        <button className="button ghost" type="button" onClick={query.reload} disabled={query.pending}><Icon name="refresh" size={16} />刷新</button>
      </header>
      <label className="field resources-filter">
        <span>任务状态</span>
        <select value={status} onChange={(event) => onFilter({ status: event.target.value, page: 0 })}>
          <option value="">全部状态</option>
          {taskStatuses.map(([value, label]) => <option key={value} value={value}>{label}</option>)}
        </select>
      </label>
      {query.error && <ErrorNotice error={query.error.cause} />}
      {tasks && total === undefined && <p role="alert">服务端未返回任务总数，暂时无法翻页。</p>}
      {((query.pending && !tasks) || outsideRange) && <p className="muted" role="status">正在读取任务…</p>}
      {tasks && !outsideRange && (tasks.length > 0 ? (
        <ResourceTable label="任务列表" columns={["操作", "目标工作负载", "状态", "创建时间"]}>
          {tasks.map((task) => {
            const { name, slug } = taskTarget(task);
            return (
              <tr key={task.id}>
                <td>
                  <a className="resources-link" href={`#${resourcePath("tasks", task.id)}`}>{actionLabels[task.action] ?? task.action}</a>
                  <code className="mono muted resources-cell-note">{task.id}</code>
                </td>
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
        <div className="resources-toolbar">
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
            <DetailField label="任务 ID"><code className="mono">{task.id}</code></DetailField>
            <DetailField label="服务器 ID"><code className="mono">{task.server_id}</code></DetailField>
            <DetailField label="目标工作负载">{target?.name || target?.slug || "—"}</DetailField>
            <DetailField label="工作负载 ID"><code className="mono">{task.workload_id ?? "—"}</code></DetailField>
            {target?.slug && <DetailField label="工作负载标识"><code className="mono">{target.slug}</code></DetailField>}
            {target?.revision !== undefined && <DetailField label="配置修订">{target.revision}</DetailField>}
            <DetailField label="创建时间"><DateValue value={task.created_at} /></DetailField>
            <DetailField label="开始时间"><DateValue value={task.started_at} /></DetailField>
            <DetailField label="结束时间"><DateValue value={task.finished_at} /></DetailField>
            {task.sync_failure_stage && <DetailField label="失败阶段">{syncFailureStageLabels[task.sync_failure_stage] ?? task.sync_failure_stage}</DetailField>}
            {task.error_code && <DetailField label="错误代码"><code className="mono">{task.error_code}</code></DetailField>}
            {task.error_message && <DetailField label="失败原因" wide>{task.error_message}</DetailField>}
          </dl>
        )}
        {task?.action === "deploy" && task.status === "failed" && task.error_code === "CONFLICT" &&
          /\(reason=namespace_residuals_exist[;)]/.test(task.error_message) && (
          <aside className="resources-feedback" aria-labelledby="residual-cleanup-heading">
            <h3 id="residual-cleanup-heading">首次部署复查发现工作目录路径已被占用</h3>
            <ol>
              <li>在目标服务器核对失败原因中列出的路径，确认文件归属并备份需要保留的数据。</li>
              <li>在<a className="resources-link" href={`#/volumes/${encodeURIComponent(task.server_id)}`}>映射目标清单</a>核对历史目标。对已解除引用且可删除的目标，可使用“删除远端内容”。“删除历史记录”只清理本地记录。</li>
              <li>请管理员处理已核实的残留，确认工作目录路径本身已不存在后，再发起部署。空目录、文件及符号链接（含断链）都会阻止首次部署。</li>
            </ol>
          </aside>
        )}
      </section>
      {task?.mapping_results && task.mapping_results.length > 0 && (
        <section className="panel resources-panel" aria-labelledby="task-mappings-heading">
          <header className="panel-header"><h2 id="task-mappings-heading">映射执行结果</h2></header>
          <ResourceTable label="映射执行结果" columns={["远端目标路径", "类型", "原始映射", "执行结果", "更新时间"]}>
            {task.mapping_results.map((entry) => (
              <tr key={entry.target_path}>
                <td className="mono">{entry.target_path}</td>
                <td>{mappingKindLabels[entry.kind] ?? entry.kind}</td>
                <td className="mono">{entry.raw_mapping}</td>
                <td className="resources-nowrap"><Badge value={entry.result} label={mappingResultLabels[entry.result]} /></td>
                <td className="resources-nowrap"><DateValue value={entry.updated_at} /></td>
              </tr>
            ))}
          </ResourceTable>
        </section>
      )}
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
