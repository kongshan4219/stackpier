import { Fragment, useState } from "react";
import type { Api } from "./api";
import {
  BackupAction, Pagination, Progress, Scope, active, backupRoute, describe, mutate, plainRisk, useOperation, utcTime,
  type BackupProps, type Receipt,
} from "./backup-common";
import { archiveSize, tierStatus, type BackupRecord, nativeBackupDownload } from "./backup-records";
import { useNotify } from "./notifications";
import { ResourceTable, useResource } from "./resources";
import { Badge, Empty, ErrorNotice, formatDate, formatSize, Icon } from "./ui";
import type { Storage } from "./backups";

export type BackupObservation = {
 phase: string; generation: string; started_at: string; observed_at: string;
 bytes_done?: number | null; bytes_total?: number | null; entries_done?: number; entries_total?: number;
 rate_bytes_per_sec?: number; eta_sec?: number; rule_id?: string; destination_id?: string; member_id?: string;
 members_done?: number; members_total?: number; status?: string; reason?: string;
};
type Attempt = {
  attempt_id: string; task_id?: string; task_status?: string; systemd_unit?: string; stage: string; bytes_done: number; bytes_total: number | null;
  progress?: BackupObservation; reason?: string; updated_at: string; retry_at?: string; reconcile_count: number;
};
type Item = {
  item_id: string; member_id: string; workload_id: string; server_id: string; status: string;
  source: { workload_name?: string; server_name?: string; template_name?: string; version: number; revision: number };
  reason?: string; blocked_by?: string; attempts: Attempt[]; backup_id?: string;
};
type Result = { status: string; reason?: string };
type Archive = Result & { rule_id: string; object_id?: string; copies: (Result & { destination_id: string; object_id?: string })[] };
type ObjectMember = {
  backup_id: string; workload_id?: string; workload_name?: string; template_id?: string; template_version?: number;
  compression?: string; archive_size?: number; archive_sha256?: string; manifest_digest: string; size_bytes?: number; entry_count?: number;
};
type ObjectDetail = {
  id: string; kind: string; store_id: string; destination_id?: string; status: string; digest: string; size_bytes: number;
  backup_ids: string[]; layout?: string; compression?: string; archive_id?: string; members: ObjectMember[];
};
type Notification = Result & { event_id: string; destination_id: string; tries: number };
export type Batch = {
  id: string; plan_id?: string; plan_revision: number; trigger: string; status: string; snapshot?: { name: string }; counts?: Record<string, number>;
  created_at: string; started_at?: string; finished_at?: string; scheduled_at?: string; missed_from?: string; origin_id?: string; cancel_requested: boolean;
  recovery_point?: string; storage_mode?: string; stage_metrics?: Record<string, number>;
  items: Item[]; postprocess_progress?: BackupObservation[]; cleanup?: string; archives: Archive[]; notifications: Notification[];
};
const path = "/backup-batches";
const pending = (b: Batch) => active(b) || b.status === "needs_review";
const watching = (b: Batch) => active(b) || !!b.notifications?.some(active) || b.items?.some(i => i.attempts?.some(a => active({status:a.task_status ?? ""})));
const watchList = (batches: Batch[]) => batches.some(watching);
const retryable = (item: Item) => ["failed", "skipped", "cancelled"].includes(item.status);
const statuses: Record<string, string> = {
  queued: "排队中", running: "执行中", needs_review: "待核实", succeeded: "成功", partial: "部分成功", failed: "失败",
  cancelled: "已取消",
};

function batchIssues(b: Batch, includeMemberCount = true) {
  const warnings: string[] = [];
  const loss = b.archives?.flatMap(a => a.copies ?? []).filter(c => c.status === "failed").length ?? 0;
  const alerts = b.notifications?.filter(n => n.status === "failed").length ?? 0;
  if (b.status === "needs_review") warnings.push("存在结果未知的尝试，请先核实");
  if (includeMemberCount && b.counts?.failed) warnings.push(b.counts.failed + " 个成员失败");
  if (b.archives?.some(a => a.status === "failed")) warnings.push("归档失败");
  if (loss) warnings.push("缺失 " + loss + " 个副本");
  if (b.cleanup === "failed") warnings.push("清理失败");
  if (alerts) warnings.push(alerts + " 条通知未送达");
  if (includeMemberCount && !warnings.length && ["failed", "partial"].includes(b.status)) warnings.push(statuses[b.status]);
  return warnings;
}

export function useRecentBatches(api: Api, refresh: number, plan?: string) {
  return useResource<Batch[]>(api, path + "?limit=10&offset=0" + (plan ? "&plan_id=" + encodeURIComponent(plan) : ""), refresh, watchList);
}

export function PreviousBatch({api, id, status, refresh}: BackupProps & {id: string; status?: string}) {
  const result = useResource<Batch>(api, path + "/" + encodeURIComponent(id), refresh, watching);
  const batch = result.result?.data;
  return batch ? <BatchSummary batch={batch} /> : <Badge value={status ?? ""} />;
}

export function BatchSummary({ batch }: { batch: Batch }) {
  const items = batch.items ?? [];
  return <><Badge value={batch.status} /><small>{formatDate(batch.started_at || batch.created_at)}
    {items.length > 0 && " · " + items.filter(i => i.status === "succeeded").length + " / " + items.length + " 成功"}</small></>;
}

export function BackupAlerts({ api, refresh, batches }: BackupProps & { batches: ReturnType<typeof useRecentBatches> }) {
  const storage = useResource<Storage>(api, "/backup-storage", refresh);
  const settings = storage.result?.data;
  const targets = settings?.primary ? [settings.primary, ...(settings.independent ? [settings.independent] : []), ...(settings.destinations ?? [])] : [];
  const problems = targets.filter(d => d.status !== "ready" || d.free_bytes != null && d.free_bytes < d.min_free_bytes);
  const flagged = batches.result?.data?.filter(b => batchIssues(b).length) ?? [];
  if (batches.error || storage.error) return <ErrorNotice error={batches.error?.cause ?? storage.error?.cause} />;
  if (!problems.length && !flagged.length) return null;
  return <details className="backup-alert-panel" aria-label="备份告警" open={problems.length > 0 || undefined}>
    <summary><strong>{problems.length ? "存储告警" : "历史告警"}</strong> · {flagged.length} 个最近批次有异常{problems.length ? " · "+problems.length+" 个存储位置需处理" : ""}<span>查看告警 ▾</span></summary>
    <div className="backup-stack">
    {problems.map(d => <p key={d.id}>{d.destination_id || "主库"}{d.status === "ready" ? "剩余空间不足" : "不可用 · " + describe(d.reason)}
      {" "}<a href={backupRoute("storage")}>检查存储</a></p>)}
    {flagged.map(b => <div className="resources-actions" key={b.id}>
      <a href={backupRoute("batches", b.id)}>{b.snapshot?.name || "单次备份"} · {formatDate(b.created_at)}</a>
      {batchIssues(b).map(message => <span key={message} className="project-warning">{message}</span>)}
    </div>)}
    </div></details>;
}

function Counts({ batch }: { batch: Batch }) {
  return <div className="resources-actions">{Object.entries(batch.counts ?? {}).map(([k, count]) =>
    <span key={k}><Badge value={k} /> {count}</span>)}</div>;
}

function duration(start?: string, end?: string) {
  const seconds = Math.floor(((end ? Date.parse(end) : Date.now()) - Date.parse(start || "")) / 1000);
  return !Number.isFinite(seconds) || seconds < 0 ? "—" : (seconds >= 60 ? Math.floor(seconds / 60) + " 分 " : "") + seconds % 60 + " 秒";
}

function currentMember(b: Batch) {
  return b.items?.find(i => active(i) && i.attempts?.at(-1)?.progress) ?? b.items?.find(active);
}

export function Batches({ api, refresh }: BackupProps) {
  const [page, select] = useState(0);
  const [params, filter] = useState("");
  const [search, setSearch] = useState("");
  const [field, chooseField] = useState("plan_id");
  const [range, setRange] = useState("");
  const plans = useResource<{id:string;name:string}[]>(api, "/backup-plans", refresh);
  const servers = useResource<{id:string;name:string}[]>(api, "/servers", refresh);
  const workloads = useResource<{id:string;name:string}[]>(api, "/workloads", refresh);
  const named = (field==="plan_id" ? plans : field==="server_id" ? servers : workloads).result?.data;
  const query = useResource<Batch[]>(api, path + "?limit=20&offset=" + page * 20 + params, refresh, watchList);
  const term = search.trim().toLocaleLowerCase();
  const batches = query.result?.data?.filter(b => !term || [b.snapshot?.name,...(b.items ?? []).map(i=>i.source.workload_name)].some(name=>name?.toLocaleLowerCase().includes(term)));
  return <>
    <div className="resources-toolbar"><div><h2>执行批次</h2><p className="muted">查看计划执行、实时进度及失败处置。</p></div>
      <button className="button" onClick={query.reload} disabled={query.pending}><Icon name="refresh" size={14} />刷新</button>
    </div>
    <input type="search" aria-label="搜索本页计划或工作负载" placeholder="搜索本页计划或工作负载" value={search} onChange={e=>setSearch(e.target.value)}/>
    <form className="resources-actions backup-filter" onSubmit={e => {
      e.preventDefault();
      const form = new FormData(e.currentTarget);
      const filters = new URLSearchParams();
      if (form.get("status")) filters.set("status", String(form.get("status")));
      if (form.get("value")) filters.set(String(form.get("key")), String(form.get("value")).trim());
      if (form.get("days")) filters.set("from", new Date(Date.now() - Number(form.get("days")) * 86400000).toISOString());
      for (const time of ["from", "to"]) if (!range && form.get(time)) filters.set(time, new Date(String(form.get(time))).toISOString());
      filter(filters.size ? "&" + filters : ""); select(0);
    }} onReset={() => { select(0); filter(""); setSearch(""); setRange(""); }}>
      <select name="status" aria-label="批次状态"><option value="">全部状态</option>
        {Object.entries(statuses).map(([k, value]) => <option key={k} value={k}>{value}</option>)}
      </select>
      <select name="key" aria-label="批次筛选字段" value={field} onChange={e=>chooseField(e.target.value)}><option value="plan_id">计划</option><option value="server_id">服务器</option><option value="workload_id">工作负载</option></select>
      <select key={field} name="value" aria-label="筛选值"><option value="">全部</option>{Array.isArray(named) && named.map(n=><option key={n.id} value={n.id}>{n.name}</option>)}</select>
      <select name="days" aria-label="执行时间范围" value={range} onChange={e=>setRange(e.target.value)}><option value="">全部时间</option><option value="7">最近 7 天</option><option value="30">最近 30 天</option></select>
      <details hidden={!!range}><summary>自定义时间</summary><label>从 <input type="datetime-local" name="from" /></label><label>到 <input type="datetime-local" name="to" /></label></details>
      <button className="button" type="submit">筛选</button><button className="button ghost" type="reset">清除</button>
    </form>
    <ErrorNotice error={query.error?.cause} />
    {query.pending && !batches && <p role="status">正在读取批次…</p>}
    {batches?.length === 0 && <Empty title={params || term ? "没有匹配的执行批次" : "尚无执行批次"}
      description={params || term ? "请调整筛选条件。" : "执行计划或在实例详情发起备份后，可在此查看各成员的进度和结果。"} />}
    {!!batches?.length && <ResourceTable label="执行批次" columns={["计划 / 工作负载", "执行时间", "状态", "成员结果", "耗时", "操作"]}>
      {batches.map(b => {
        const item = currentMember(b);
        const phase = item?.attempts?.at(-1)?.progress?.phase;
        const href = backupRoute("batches", b.id);
        return <tr key={b.id}>
          <td><a className="resources-link" href={href}>{b.snapshot?.name || b.items?.[0]?.source.workload_name || "单次备份"}</a>
            <small>{describe(b.trigger)} · {b.storage_mode === "dual" ? "双盘" : "单盘"} {b.recovery_point}</small></td>
          <td>{formatDate(b.started_at || b.scheduled_at || b.created_at)}<small>{b.finished_at && "结束 " + formatDate(b.finished_at)}</small></td>
          <td><Badge value={b.status} /></td>
          <td><Counts batch={b} />{item && <small>{item.source.workload_name} {phase && (progressLabels[phase] || phase)}</small>}</td>
          <td>{duration(b.started_at || b.created_at, b.finished_at)}</td>
          <td><a className="resources-link" href={href}>{active(b) ? "查看实时进度" : batchIssues(b).length ? "查看失败原因" : "查看详情"}</a></td>
        </tr>;
      })}
    </ResourceTable>}
    <Pagination page={page} select={select} total={query.result?.meta?.total} />
  </>;
}

function Resolve({ api, attempt, disabled, done }: { api: Api; attempt: Attempt; disabled: boolean; done: () => void }) {
  const id = attempt.attempt_id;
  const endpoint = "/backup-attempts/" + encodeURIComponent(id);
  const [reason, set] = useState("");
  return <div className="resources-actions">
    <BackupAction api={api} label="核实结果" confirm="只核实现场" path={endpoint + "/reconcile"} body={{}} disabled={disabled} done={done}>
      <p>核对原尝试已有结果，若存在可验证的输出则继续取回，不会重新导出。</p>
    </BackupAction>
    <BackupAction api={api} label="登记失败" confirm="确认登记失败" danger path={endpoint + "/resolve"}
      previewPath={endpoint + "/resolve-preview"} repeat={id} disabled={disabled || active({ status: attempt.task_status ?? "" })}
      submit={async (token, preview) => {
        const scope = preview?.scope as { revision: number; stopped_no_output: boolean };
        if (!scope?.stopped_no_output || !reason.trim()) throw new Error("请核实任务已停止且无输出，并填写处置原因。");
        return mutate(api, endpoint + "/resolve", { confirm_id: id, revision: scope.revision, reason: reason.trim(), confirm_token: token });
      }} done={done}>
      <p>仅在核实进程已停止、没有可取回输出后，将本次尝试登记为失败并释放占用。此操作不会发起重试。</p>
      <label className="field">处置原因<input required maxLength={170} autoComplete="off" value={reason} onChange={e => set(e.target.value)} /></label>
    </BackupAction>
  </div>;
}

const progressLabels: Record<string,string> = {
 preflight:"前置检查", remote_starting:"目标机：启动备份执行", remote_running:"目标机：运行中（阶段未知）", remote_script:"目标机：执行备份脚本", remote_validate:"目标机：校验产物",
 remote_compress:"目标机：压缩备份", remote_digest:"目标机：计算摘要并封存",
 waiting_fetch:"管理机：等待取回", fetch_precheck:"管理机：核验远端归档", fetching:"管理机：拉取备份",
 extracting:"管理机：解压并校验", ingesting:"管理机：提交入库", cleanup:"确认目标机清理",
 archive_precheck:"归档：核验输入", archiving:"独立归档：压缩成员", archive_verify:"归档：校验", archive_publish:"归档：发布", archive_done:"归档结果",
 copy_retry:"复制准备或重试", copy_precheck:"复制：核验源", copying:"复制到备份盘", copy_verify:"副本：校验", copy_publish:"副本：发布", copy_done:"副本结果", retention:"保留清理", finalizing:"批次收尾",
 v4_archive_independent:"独立盘：生成归档（源数据）", v4_archive_primary:"主盘：生成归档（源数据）",
 v4_verify_independent_hash:"独立盘：校验归档 SHA-256", v4_verify_independent_structure:"独立盘：检查归档结构",
 v4_publish_independent:"独立盘：发布已校验归档", v4_copy_primary:"复制到主备份盘",
 v4_verify_primary_hash:"主盘：校验归档 SHA-256", v4_verify_primary_structure:"主盘：检查归档结构", v4_publish_primary:"主盘：发布已校验归档"
};
export function BackupPhaseProgress({ progress: p, live, stale = false, name }: {name?: string; progress: BackupObservation; live: boolean; stale?: boolean}) {
 const known = p.bytes_done != null && p.bytes_total != null && p.bytes_total > 0;
 const pct = known ? Math.min(100, Math.max(0, Math.floor(100 * p.bytes_done! / p.bytes_total!))) : undefined;
 const elapsed = Math.max(0, Math.floor((Date.parse(p.observed_at) - Date.parse(p.started_at)) / 1000));
 const duration = (n: number) => n < 60 ? n + " 秒" : Math.floor(n / 60) + " 分 " + (n % 60) + " 秒";
 const label = progressLabels[p.phase] || p.phase;
 return <div className="backup-phase-progress">
  <div className="resources-actions">{name && <h3>{name}</h3>}<strong className={name ? "backup-phase-label" : undefined}>{label}</strong>{p.status && <Badge value={p.status} />}{p.reason && <span>{describe(p.reason)}</span>}
   {pct !== undefined && <span>{pct}%</span>}
   {p.bytes_done != null && <span className="backup-bytes">{formatSize(p.bytes_done)}{p.bytes_total != null ? " / " + formatSize(p.bytes_total) : " · 总量未知"}</span>}
   {p.entries_done != null && <span>{p.entries_done}{p.entries_total != null ? " / " + p.entries_total : ""} 项</span>}
   {p.members_done != null && <span>成员 {p.members_done}{p.members_total != null ? " / " + p.members_total : ""}</span>}
  </div>
  {known ? <progress max={p.bytes_total!} value={Math.min(p.bytes_done!,p.bytes_total!)} aria-label={label} /> : live && !stale && p.bytes_total == null && <progress aria-label={label + "，总量未知"} />}
  <div className="resources-actions muted"><span>阶段耗时 {Number.isFinite(elapsed) ? duration(elapsed) : "—"}</span>
   {live && !stale && p.rate_bytes_per_sec != null  && <span className="backup-speed">{formatSize(p.rate_bytes_per_sec)}/s</span>}
   {live && !stale && p.eta_sec != null  && <span>预计剩余 {duration(p.eta_sec)}</span>}
   <span>{live && !stale ? "更新于" : "最后观测"} {formatDate(p.observed_at)}</span>{stale && <span>观测可能已过期</span>}
  </div>
 </div>;
}

function Attempts({ item, api, disabled, done }: { item: Item; api: Api; disabled: boolean; done: () => void }) {
  return <>{item.attempts?.map((a, i) => {
    const latest = i === item.attempts.length - 1;
    const content = <div className="project-progress">
    <div className="resources-actions">
      <strong>第 {i + 1} 次尝试</strong><span>{describe(a.stage)}</span>
      {a.task_id && <a href={"#/tasks/" + encodeURIComponent(a.task_id)}>查看任务</a>}
      {a.task_status && <Badge value={a.task_status} />}
      {!a.progress && a.stage === "fetching" && <span className="muted">正在取回，实时数据量未知</span>}
    </div>
    {a.progress && <BackupPhaseProgress progress={a.progress} live={active(item) && !["acknowledged","failed"].includes(a.stage)}
      stale={active(item) && (disabled || Date.now()-Date.parse(a.progress.observed_at)>10_000)} />}
    <details><summary>技术信息</summary><p className="muted">{a.attempt_id}{a.systemd_unit ? " · " + a.systemd_unit : ""} · 核实 {a.reconcile_count ?? 0} 次 · {formatDate(a.updated_at)}</p></details>
    {a.retry_at && <p>下次重试　{formatDate(a.retry_at)}</p>}
    {a.reason && <p className="project-warning">{describe(a.reason)}</p>}
    {latest && a.progress && <details><summary>查看采集阶段流程</summary>
      <ol>{(a.progress.phase.startsWith("v4_") ? [a.progress.phase] : ["preflight","remote_starting","remote_script","remote_validate","remote_compress","remote_digest","waiting_fetch","fetch_precheck","fetching","extracting","ingesting","cleanup"]).map(phase =>
        <li key={phase} aria-current={a.progress?.phase === phase ? "step" : undefined}>{progressLabels[phase]}{a.progress?.phase === phase ? " · 最后观测阶段" : ""}</li>)}</ol>
    </details>}
    {item.status === "needs_review" && latest && <Resolve api={api} attempt={a} disabled={disabled} done={done} />}
  </div>;
    return latest ? <div key={a.attempt_id}>{content}</div> : <details key={a.attempt_id}><summary>第 {i+1} 次尝试 · {describe(a.stage)}</summary>{content}</details>;
  })}</>;
}


function ArchiveObjectPanel({ api, objectId, label, refresh, disabled }: {
  api: Api; objectId: string; label: string; refresh: number; disabled: boolean;
}) {
  const detailQuery = useResource<ObjectDetail>(api, "/backup-objects/" + encodeURIComponent(objectId), refresh);
  const detail = detailQuery.result?.data;
  const notify = useNotify();
  const available = detail?.status === "available";
  const independent = detail?.layout === "independent_members";

  return <div className="project-progress backup-stack">
    <div className="resources-toolbar">
      <div className="resources-actions">
        <strong>{label}</strong>
        {detail && <Badge value={detail.status} />}
        {detail?.layout && <span>{describe(detail.layout)}</span>}
        {detail?.compression && <span>{detail.compression}</span>}
        {detail && <span>{formatSize(detail.size_bytes)} · {detail.members.length} 个成员</span>}
      </div>
      {available && <BackupAction api={api} path={"/backup-objects/" + encodeURIComponent(objectId) + "/download"}
        previewPath={"/backup-objects/" + encodeURIComponent(objectId) + "/download-preview"}
        label="打包下载整组" confirm="确认下载" primary disabled={disabled}
        submit={(token, review) => nativeBackupDownload(api, "/backup-objects/" + encodeURIComponent(objectId) + "/download", { confirm_token: token }, review, notify)}>
        <p className="project-warning">{plainRisk}</p>
        <p className="muted">确认后交给浏览器下载，进度与取消由浏览器管理。</p>
      </BackupAction>}
    </div>
    <code className="muted">{objectId}</code>
    {independent && available && <div className="backup-stack">
      {detail.members.map(m => {
        return <div className="resources-toolbar" key={m.backup_id}>
          <div className="resources-actions">
            <a className="resources-link" href={backupRoute("records", m.backup_id)}>{m.workload_name || m.workload_id || m.backup_id}</a>
            {m.archive_size != null && <span>{formatSize(m.archive_size)}</span>}
            {m.entry_count != null && <small className="muted">{m.entry_count} 项</small>}
          </div>
          <BackupAction api={api} path={"/workload-backups/" + encodeURIComponent(m.backup_id) + "/download"}
            previewPath={"/workload-backups/" + encodeURIComponent(m.backup_id) + "/download-preview"}
            previewBody={{ object_id: objectId, mode: "archive_member" }}
            label="下载成员" confirm="确认下载" disabled={disabled}
            submit={(token, review) => nativeBackupDownload(api, "/workload-backups/" + encodeURIComponent(m.backup_id) + "/download", { object_id: objectId, mode: "archive_member", confirm_token: token }, review, notify)}>
            <p className="project-warning">{plainRisk}</p>
            <p className="muted">确认后交给浏览器下载。</p>
          </BackupAction>
        </div>;
      })}
    </div>}
  </div>;
}

function StageTrack({phase, dual}: {phase: string; dual: boolean}) {
  const steps = [
    ["准备缓存", "preflight", "remote_starting", "remote_script"],
    ["校验缓存", "remote_validate", "remote_digest"],
    [dual ? "独立盘归档" : "主盘归档", "v4_archive_independent", "v4_verify_independent_hash", "v4_verify_independent_structure", "v4_publish_independent", "v4_archive_primary", "archiving", "archive_verify", "archive_publish"],
    ...(dual ? [["复制至主盘", "v4_copy_primary", "copying", "copy_precheck"]] : []),
    ["校验与清理", "v4_verify_primary_hash", "v4_verify_primary_structure", "v4_publish_primary", "copy_verify", "cleanup", "retention", "finalizing"],
  ];
  return <ol className="backup-stages">{steps.map(([label,...phases],i) =>
    <li key={label} aria-current={phases.includes(phase) ? "step" : undefined}>{i+1}　{label}</li>)}</ol>;
}

export function BatchDetail({ api, refresh, readOnly, selectedId, operationId }: BackupProps) {
  const base = path + "/" + encodeURIComponent(selectedId!);
  const query = useResource<Batch>(api, base, refresh, watching, 1_000);
  const batch = query.result?.data;
  // Refresh archive evidence when a member publishes or the batch finishes.
  const recordRevision = refresh + (batch?.items.filter(i=>i.backup_id).length ?? 0) + (batch && !active(batch) ? 1 : 0);
  const records = useResource<BackupRecord[]>(api, "/workload-backups?limit=200&offset=0&batch_id=" + encodeURIComponent(selectedId!), recordRevision);
  const [memberStatus, setMemberStatus] = useState("");
  const [expanded, expand] = useState<Record<string,boolean>>({});
  const running = batch && active(batch) ? currentMember(batch) : undefined;
  const postprocess = batch && active(batch) ? batch.postprocess_progress?.find(p=>!["succeeded","failed","skipped"].includes(p.status || "")) : undefined;
  const observation = running?.attempts?.at(-1)?.progress ?? postprocess;
  const progressName = observation === postprocess
    ? batch?.items.find(i=>i.backup_id && i.backup_id===postprocess?.member_id)?.source.workload_name || "归档与副本"
    : running?.source.workload_name || running?.workload_id;
  const byId = new Map(records.result?.data?.map(r=>[r.id,r]));
  const archives = records.result?.data?.map(r=>r.objects?.find(o=>o.status==="available" && o.layout==="recovery_point_v4" && o.backup_ids?.length===1));
  const archiveTotal = archives?.length && archives.every(Boolean) && records.result?.meta?.total === archives.length
    ? formatSize(archives.reduce((sum,o)=>sum + (o?.size_bytes ?? 0),0)) : "—";
  const [ids, select] = useState<string[]>([]);
  const [operation, track] = useOperation("batches", selectedId, operationId);
  const disabled = !!readOnly || query.pending || !!query.error;
  const done = (r: Receipt) => {
    if (r.batch_id && r.batch_id !== selectedId) location.hash = backupRoute("batches", r.batch_id);
    if (r.operation_id) track(r.operation_id);
    query.reload();
  };
  const retry = (label: string, body: object, prompt: string, inactive = false) => (
    <BackupAction api={api} primary={label==="重试失败成员"} label={label} page={{title:label, back:"返回批次详情"}} confirm="确认重试" path={base + "/retry"} previewPath={base + "/retry-preview"}
      body={body} previewBody={body} disabled={disabled || inactive || !batch || pending(batch)} done={done}>
      {batch?.recovery_point && <dl className="backup-scope">
        <div><dt>原恢复点</dt><dd>{batch.recovery_point}</dd></div>
        <div><dt>重试范围</dt><dd>{label}</dd></div>
      </dl>}
      <p className="project-warning">{prompt}</p>
    </BackupAction>
  );
  const failed = batch?.items.filter(i=>i.status==="failed") ?? [];
  const showFailure = !!failed.length && !!batch && !pending(batch);
  const succeeded = batch?.items.filter(i=>i.status==="succeeded").length ?? 0;
  const selected = batch?.items.filter(i => retryable(i) && ids.includes(i.item_id)).map(i => i.item_id) ?? [];
  return <>
    <div className="resources-toolbar">
      <div><a className="resources-link backup-back" href={backupRoute("batches")}><Icon name="arrow-left" size={15} />返回批次</a>
        <div className="resources-actions"><h2>{batch?.snapshot?.name || "执行批次"}</h2>{batch && <Badge value={batch.status}/>}</div>
        {batch && <p className="muted">{describe(batch.trigger)} · {formatDate(batch.started_at || batch.created_at)} · 恢复点 {batch.recovery_point || "—"} · {describe(batch.storage_mode || "single")}</p>}
      </div>
      <div className="resources-actions">
        <button className="button" onClick={()=>{query.reload();records.reload();}} disabled={query.pending}><Icon name="refresh" size={14} />刷新</button>
          {batch && pending(batch) && <BackupAction api={api} label={batch.cancel_requested ? "已申请取消" : "取消批次"} page={{title:"取消正在执行的批次", back:"返回批次详情"}} confirm="确认取消" danger
            disabled={disabled || batch.cancel_requested} path={base + "/cancel"} body={{}} done={done}>
            <h3>取消前检查</h3>
            <dl className="backup-scope">
              <div><dt>批次</dt><dd>{batch.snapshot?.name || batch.id}</dd></div>
              <div><dt>已完成工作负载</dt><dd>{succeeded} / {batch.items.length}</dd></div>
              <div><dt>进行中</dt><dd>{batch.items.filter(active).length}</dd></div>
            </dl>
            <p className="project-warning">停止派发未开始的成员。正在执行的操作继续收尾，结果未知的尝试仍需核实。</p>
          </BackupAction>}
      </div>
    </div>
    <ErrorNotice error={query.error?.cause} />
    {query.error && batch && <p className="project-warning">暂时无法更新 · 上次读取 {query.updatedAt ? formatDate(new Date(query.updatedAt).toISOString()) : "—"}</p>}
    {query.pending && !batch && <p role="status">正在读取批次…</p>}
    {operation && <Progress api={api} id={operation} refresh={refresh} finished={query.reload} clear={() => track("")} />}
    {batch && <>
      <section className="panel backup-pad backup-stack">
        {batch.missed_from && batch.scheduled_at && batch.missed_from !== batch.scheduled_at &&
          <p className="project-warning">错过区间　{utcTime(batch.missed_from)} 至 {utcTime(batch.scheduled_at)}</p>}
        {showFailure && <div className="resources-toolbar">
          <strong>已成功 {succeeded} / {batch.items.length} · {failed.length} 个失败</strong>
          {retry("重试失败成员", {scope:"items", item_ids:failed.map(i=>i.item_id)},
            "仅重试失败成员：" + failed.map(i=>i.source.workload_name || i.workload_id).join("、") + "。原恢复点与已成功的数据保留。" + plainRisk)}
        </div>}
        {!showFailure && <div className="backup-batch-summary">
          <div><strong>{succeeded} / {batch.items.length}</strong><span>已完成工作负载</span></div>
          <div><strong>{batch.items.filter(active).length}</strong><span>进行中</span></div>
          <div><strong>{batch.items.filter(i=>["failed","needs_review","skipped","cancelled"].includes(i.status)).length}</strong><span>失败 / 需处理</span></div>
          <div><strong>{archiveTotal}</strong><span>已完成归档</span></div>
        </div>}
        {batchIssues(batch, !showFailure).map(message => <p key={message} className="project-warning">{message}</p>)}
        {batch.items.some(retryable) && !pending(batch) && <div className="resources-toolbar">
          <div>{batch.items.filter(retryable).map(item=><p className="project-warning" key={item.item_id}>
            {item.source.workload_name || item.workload_id} · {describe(item.reason || item.status)}
          </p>)}</div>
          <a href={backupRoute("storage")}>查看存储设置 →</a>
        </div>}
      {observation && <div className="backup-section backup-stack">
        <BackupPhaseProgress name={progressName} progress={observation} live stale={!!query.error || Date.now()-Date.parse(observation.observed_at)>10000} />
        <StageTrack phase={observation.phase} dual={batch.storage_mode === "dual"} />
      </div>}
      </section>
      <details className={"panel backup-table-panel batch-members" + (showFailure ? " failed-batch" : "")} open={!showFailure || undefined}>
        <summary>成员与尝试 · 查看已成功记录或选择重试范围</summary>
        <header className="resources-toolbar"><h2>工作负载 · {batch.items.length} 个</h2>
          <div className="resources-actions"><small className="muted">运行中优先</small><select className="member-filter" aria-label="成员状态" value={memberStatus} onChange={e=>setMemberStatus(e.target.value)}>
            <option value="">全部状态</option>{Array.from(new Set(batch.items.map(i=>i.status))).map(v=><option key={v} value={v}>{describe(v)}</option>)}
          </select>
          {batch.items.some(retryable) && retry("重试所选成员", { scope: "items", item_ids: selected },
            "将新建批次，仅重试所选成员。请核对前置证据与采集时间。" + plainRisk, !selected.length)}</div>
        </header>
        <ErrorNotice error={records.error?.cause} />
        <ResourceTable label="成员与尝试" columns={["工作负载","状态","归档大小","阶段耗时","独立盘","主盘","操作"]}>
        {batch.items.filter(i=>!memberStatus || memberStatus===i.status).sort((a,b)=>{
          const priority=(i:Item)=>active(i)?0:i.status==="needs_review"||retryable(i)?1:i.status==="succeeded"?3:2;
          return priority(a)-priority(b);
        }).map(item => {
          const record = item.backup_id && byId.get(item.backup_id);
          const progress = item.attempts?.at(-1)?.progress;
          const open = expanded[item.item_id] ?? (!!item.reason || item.status === "needs_review" || retryable(item));
          return <Fragment key={item.item_id}><tr className={active(item) ? "backup-member-active" : ""}><td>
            {retryable(item) && <input type="checkbox" aria-label={"重试 " + (item.source.workload_name || item.workload_id)}
              checked={selected.includes(item.item_id)} disabled={disabled || pending(batch)} onChange={e => select(e.target.checked ? [...ids, item.item_id] : ids.filter(id => id !== item.item_id))} />}
            <strong>{item.source.workload_name || item.workload_id}</strong><small>{item.source.server_name || item.server_id}</small></td>
          <td><Badge value={item.status} /></td><td>{record ? archiveSize(record) : "—"}</td>
          <td>{progress ? duration(progress.started_at, progress.observed_at) : "—"}</td>
          <td>{record ? tierStatus(record,"independent") : "—"}</td><td>{record ? tierStatus(record,"primary") : "—"}</td>
          <td>{item.backup_id && <a className="resources-link" href={backupRoute("records", item.backup_id)}>查看备份</a>}
            <button className="button ghost" aria-expanded={open} onClick={()=>expand({...expanded,[item.item_id]:!open})}>{open ? "收起" : "查看尝试"}</button>
          </td></tr>
          <tr hidden={!open}><td colSpan={7}>
          <details><summary>部署版本与标识</summary><p>{item.source.template_name} · 已部署版本 {item.source.version || "—"} · 发布修订 {item.source.revision || "—"}</p><small className="muted">成员 {item.item_id} · 实例 {item.workload_id} · 服务器 {item.server_id}</small></details>
          {item.reason && <p className="project-warning">{describe(item.reason)}{item.blocked_by && " · 受阻于 " + item.blocked_by}</p>}
          {item.status === "succeeded" ? <details><summary>查看成功尝试</summary><Attempts api={api} item={item} disabled={disabled} done={query.reload}/></details> : <Attempts api={api} item={item} disabled={disabled} done={query.reload} />}
          </td></tr></Fragment>;
        })}
        </ResourceTable>
      </details>
      <details className="panel backup-more" open={batch.archives?.some(a=>a.status==="failed" || a.copies?.some(c=>c.status==="failed")) || batch.notifications?.some(n=>n.status==="failed") || batch.cleanup==="failed" || undefined}>
        <summary>执行配置、归档与副本、通知投递</summary>
        <section className="resources-page">
        <details><summary>技术信息与本次执行配置</summary><code>{batch.id}</code>
        <div className="resources-actions">
          {batch.plan_id && <a href={backupRoute("plans", batch.plan_id)}>来源计划 · 修订 {batch.plan_revision}</a>}
          {batch.origin_id && <a href={backupRoute("batches", batch.origin_id)}>原批次</a>}
        </div>
        <p className="muted">成员采集成功不等于整个批次完成，归档与副本状态另行确认。</p>

        <dl className="backup-stats">
          <div><dt>计划触发</dt><dd>{formatDate(batch.scheduled_at)}</dd></div>
          <div><dt>创建时间</dt><dd>{formatDate(batch.created_at)}</dd></div>
          <div><dt>开始时间</dt><dd>{formatDate(batch.started_at)}</dd></div>
          <div><dt>结束时间</dt><dd>{formatDate(batch.finished_at)}</dd></div>
          {batch.recovery_point && <div><dt>恢复点</dt><dd className="mono">{batch.recovery_point}</dd></div>}
          {batch.storage_mode && <div><dt>存储模式</dt><dd>{describe(batch.storage_mode)}</dd></div>}
          {batch.stage_metrics?.cleanup_ms != null && <div><dt>清理耗时</dt><dd>{batch.stage_metrics.cleanup_ms} ms</dd></div>}
        </dl>
        {batch.snapshot && <Scope value={batch.snapshot} />}</details>
        <header className="resources-toolbar"><h2>归档、副本与清理</h2><span>清理　{describe(batch.cleanup)}</span></header>
        {active(batch) && batch.postprocess_progress?.length ? <div className="backup-stack" aria-label="批次实时后处理进度">
          {batch.postprocess_progress.map(p => <div key={(p.rule_id || "batch") + ":" + (p.destination_id || "")} className="project-progress">
            {p.rule_id && <span>规则 {p.rule_id}{p.destination_id && " · 副本 " + p.destination_id}</span>}
            {p.member_id && <span>成员 {batch.items.find(i=>i.backup_id===p.member_id)?.source.workload_name || p.member_id}</span>}
            <BackupPhaseProgress progress={p} live={active(batch) && !["succeeded","failed","skipped"].includes(p.status || "")} stale={!!query.error || (active(batch) && Date.now()-Date.parse(p.observed_at)>10_000)} />
          </div>)}
        </div> : !batch.archives?.length && <p className="muted">暂无归档结果。</p>}
        {batch.archives?.map(a => <div className="backup-stack backup-section" key={a.rule_id}>
          <div className="resources-actions"><strong>规则 {a.rule_id}</strong><Badge value={a.status} />{a.reason && describe(a.reason)}</div>
          {a.object_id && a.status === "succeeded"
            ? <ArchiveObjectPanel api={api} objectId={a.object_id} label="主库归档组" refresh={refresh} disabled={!!query.error || query.pending} />
            : a.object_id && <code>{a.object_id}</code>}
          {a.copies?.map(c => <div className="backup-stack" key={c.destination_id}>
            <div className="resources-actions">
              <span>副本 · {c.destination_id === "primary" ? "主盘" : c.destination_id}</span><Badge value={c.status} />{c.reason && describe(c.reason)}
              {c.status === "failed" && a.object_id && retry(c.destination_id === "primary" ? "重试复制到主盘" : "重试复制", { scope: "copy", object_id: a.object_id, destination_id: c.destination_id }, "将已有归档复制到指定位置，不重新采集。")}
            </div>
            {c.object_id && c.status === "succeeded" &&
              <ArchiveObjectPanel api={api} objectId={c.object_id} label={"副本归档组 · " + c.destination_id} refresh={refresh} disabled={!!query.error || query.pending} />}
          </div>)}
        </div>)}
      </section>
      <section className="resources-page">
        <header className="resources-toolbar"><h2>通知投递</h2></header>
        {!batch.notifications?.length && <p className="muted">暂无投递记录。</p>}
        {batch.notifications?.map(n => <div className="resources-actions" key={n.event_id + n.destination_id}>
          <span>{n.destination_id} · 尝试 {n.tries} 次</span><Badge value={n.status} />{n.reason && describe(n.reason)}
          {n.status === "failed" && retry("重发通知", { scope: "notification", event_id: n.event_id, destination_id: n.destination_id }, "仅重新投递选中的事件，不再次备份。")}
        </div>)}
      </section>
      </details>
    </>}
  </>;
}
