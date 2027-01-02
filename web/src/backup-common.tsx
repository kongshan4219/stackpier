import { useLayoutEffect, type RefObject, useEffect, useRef, useState, type ReactNode } from "react";
import { ApiError, jsonBody, type Api } from "./api";
import { useNotify } from "./notifications";
import { Dialog } from "./projects";
import { useResource } from "./resources";
import { ErrorNotice, formatDate, formatSize, Icon, useModal } from "./ui";
import "./backups.css";

export type BackupProps = { api: Api; refresh: number; readOnly?: boolean; selectedId?: string; operationId?: string };
export type Receipt = { operation_id?: string; batch_id?: string; id?: string; result_id?: string; kind?: string };
type Warning = { reason?: string; message?: string; member_id?: string; backup_id?: string; saved_at?: string; destination_id?: string };
export type Preview = { scope: unknown; expires_at: string; blockers: Warning[]; warnings: Warning[]; confirm_token?: string };
export const backupRoute = (view: string, id = "") => "#/backups/" + view + (id ? ":" + encodeURIComponent(id) : "");
export const plainRisk = "备份以明文保存，可能包含业务敏感数据，请仅存放在受信任的位置。";

export function utcTime(value: string) {
  const time = new Date(value);
  return Number.isFinite(time.valueOf()) ? time.toISOString().slice(0, 19).replace("T", " ") + " UTC" : "—";
}

// Reopen a pending operation on refresh without persisting API credentials or
// displacing an open form with a hashchange event.
export function useOperation(view: string, target = "", initial = "") {
  const [operation, set] = useState(initial);
  function track(id: string) {
    set(id);
    const url = id ? backupRoute(view) + ":" + encodeURIComponent(target) + ":" + encodeURIComponent(id) : backupRoute(view, target);
    history.replaceState(history.state, "", url);
  }
  return [operation, track] as const;
}

export function requestKey() {
  if (crypto.randomUUID) return crypto.randomUUID();
  const bytes = crypto.getRandomValues(new Uint8Array(16));
  bytes[6] = (bytes[6] & 15) | 64;
  bytes[8] = (bytes[8] & 63) | 128;
  return Array.from(bytes, (x, i) => ([4, 6, 8, 10].includes(i) ? "-" : "") + x.toString(16).padStart(2, "0")).join("");
}

export async function mutate<T = Receipt>(api: Api, path: string, body?: object, method = "POST") {
  const key = requestKey();
  const request = body ? jsonBody(body) : {};
  const headers = new Headers(request.headers);
  headers.set("Idempotency-Key", key);
  try {
    return (await api<T>(path, { ...request, method, headers })).data;
  } catch (error) {
    if (!(error instanceof ApiError) || error.status !== 0 && error.code !== "INVALID_RESPONSE") throw error;
    const receipt = await api<Receipt>("/backup-requests/" + key).catch(() => undefined);
    if (receipt?.data.result_id) {
      const { result_id, kind } = receipt.data;
      if (kind === "import" && path === "/backup-imports") {
        return (await api<T>(path + "/" + encodeURIComponent(result_id))).data;
      }
      if (kind === "batch" || kind === "operation") return { ...receipt.data, [kind + "_id"]: result_id } as T;
      if (kind === "id" && path.startsWith("/backup-plans")) return { id: result_id } as T;
      throw new Error("请求已受理，请核对结果 " + result_id + "，无需重复提交。");
    }
    throw new Error("无法确认请求结果，请刷新核对，勿重复提交。请求 ID " + key);
  }
}

const labels: Record<string, string> = {
  mount_changed: "挂载身份已变化，请核实设备和挂载点。", store_unavailable: "存储不可用，请检查权限与挂载。",
  insufficient_space: "剩余空间不足", reconciliation_required: "请核对索引和待处理操作",
  plan_scope_changed: "计划执行范围已变化，请重新确认计划",
  approval_required: "旧计划执行范围需重新确认", approval_stale: "旧执行绑定已失效，请重新预览",
  backup_protected: "手动保护中", backup_in_use: "存在活动引用", source_unavailable: "来源不可用",
  source_unverified: "无法核实发布信息", snapshot_missing: "缺少版本快照",
  snapshot_unavailable: "版本快照不可用", directory_missing: "模板目录缺失",
  manifest_missing: "缺少版本清单", manifest_damaged: "版本清单已损坏",
  manifest_digest_mismatch: "版本清单摘要与索引不一致", history_conflict: "历史版本元数据冲突",
  unsafe_target: "不安全的恢复目标", result_unknown: "结果未知，请先核实", method_changed: "备份配置已变化",
  backup_legacy_frozen: "旧版 M7 备份数据已进入只读冻结态，请先导出并显式确认切换到新版备份模型。",
  config_disabled: "未启用模板备份配置", script_missing: "缺少 backup.sh", restore_script_missing: "缺少 restore.sh",
  unsafe_script: "脚本权限不安全（须为普通文件且无组/其他写权限）", env_forbidden: "禁止透传高危环境变量",
  empty_backup: "备份输出为空", template_version: "模板版本变化", stale_reasons: "重审原因",
  available: "可用", approved: "可用", required: "未启用", stale: "执行绑定已变化", unavailable: "不可用",
  v2_active: "新版模式", frozen_legacy: "旧版只读冻结",
  security_config_digest: "安全配置摘要", has_backup_script: "包含 backup.sh", has_restore_script: "包含 restore.sh",
  config_revision: "配置修订", previous_digest: "原审批摘要", cleared_metadata: "待清理元数据",
  preserved_archive_paths: "保留的旧归档路径", legacy_archives_preserved: "磁盘旧归档文件不会被删除",
  systemd_unit: "执行单元", restore_mode: "恢复模式", extract_subdir: "安全解压目录",
  script: "执行 restore.sh", extract: "安全解压",
  store_id: "存储 ID", destination_id: "目的地", destination_ids: "副本目的地", identity: "存储身份", root: "库根目录",
  applied_sequence: "已应用日志", sequence: "日志序号", journal_sequence: "最新日志", orphans: "孤立对象", objects: "对象",
  source: "来源", source_kind: "来源类型", server_name: "服务器", workload_name: "实例", template_name: "模板",
  workload_id: "实例 ID", server_id: "服务器 ID", template_id: "模板 ID", data_at: "采集时间",
  digest: "摘要", archive_digest: "归档摘要",
  size_bytes: "大小", max_bytes: "容量上限", bytes: "字节数", required_bytes: "需要空间", free_bytes: "可用空间",
  name: "名称", reason: "原因", path: "路径", run_as: "执行用户", container_access: "容器访问", scope: "范围",
  deletion: "删除", delete: "删除", deleted: "已删除", retained: "保留", candidates: "候选", protected: "手动保护",
  object_id: "对象 ID", backup_id: "备份 ID", backup_ids: "涉及备份", references: "引用", refs: "引用", copies: "副本",
  reclaimable_bytes: "可释放空间", shared_bytes: "共享空间", count: "份数", revision: "修订", version: "版本",
  target: "目标", target_version: "目标版本", stage: "阶段", status: "状态", items: "成员", members: "成员",
  group: "分组", groups: "执行顺序", requires_success: "成功前置", on_failure: "失败处理", retention: "保留",
  plan: "计划", plan_id: "计划 ID", plan_revision: "计划修订", rules: "归档规则", webhook_ids: "通知目的地",
  original: "原件", archive: "归档", copy: "副本", directory: "本地目录", mount: "挂载盘", sync: "同步目录（仅本地）",
  primary: "主库", scheduled: "定时", manual: "手动", catch_up: "补跑",
  independent: "独立备份盘", independent_store_unavailable: "独立备份盘不可用，不会回退到主备份目录",
  legacy: "只读历史库", legacy_readonly: "只读历史库",
  single: "单盘模式", dual: "双盘模式",
  synced: "双盘一致", pending_copy: "待复制主盘", copy_failed: "主盘复制失败",
  copy_checksum_mismatch: "跨盘复制校验不一致",
  cache_root_unconfigured: "目标机尚未配置持久缓存根目录",
  cache_busy: "持久缓存正在被读取或锁定，请稍后重试",
  same_physical_disk: "主备份目录与独立备份目录位于同一物理盘，可能影响机械盘归档性能",
  storage_migration_in_progress: "存储迁移正在进行中，请等待完成后再操作",
  backup_active: "存在进行中或待核实的备份/恢复活动，暂不能迁移或回滚存储目录",
  post_migration_backups_unsynced: "迁移后新增或变更的备份数据尚未同步回原目录，已阻止回滚",
  outside_plan_scope: "不在当前计划保留范围内，已保留",
  superseded_by_v4: "已由 v4 流式归档完成，跳过旧版重新打包",
  recovery_point_v4: "恢复点布局 v4",
  recovery_point: "恢复点", storage_mode: "存储模式", storage_tier: "存储层级",
  dual_sync_status: "双盘同步", cleanup_state: "临时清理",
  retry: "重试", reconcile: "核对索引", verify: "校验文件", import: "导入", cleanup: "清理", download: "下载",
  migrate_storage: "迁移存储目录", recover_template: "恢复项目模板",
  prepared: "已准备", dispatched: "已派发", exporting: "远端导出中", sealed: "远端已封存", fetching: "正在取回归档", receiving: "取回中", verified: "已校验",
  published: "文件已发布", indexed: "已登记", acknowledged: "已确认取回", running: "进行中", cancelled: "已取消",
  bound: "已绑定", preparing: "准备中", deploying_files: "部署模板文件", uploading: "上传并校验备份", restoring: "执行恢复中",
  write_intent: "写入待核实", written: "已写入", publish_intent: "发布待核实",
  consumed: "首次发布完成", needs_review: "待核实", continue: "继续", stop: "停止", serial: "串行", parallel: "并行",
  dependency_failed: "前置项未成功", skipped_overlap: "重叠跳过", disabled: "已停用", abandoned: "已放弃",
  missed: "已错过", accepted: "已受理", timeout: "执行超时", address_denied: "目的地址不在允许范围内",
  missing_credentials: "待补凭据名", checks: "业务核验项",
  mode: "执行模式", compatibility: "兼容范围", cross_environment: "跨环境恢复", manifest_digest: "清单摘要",
  binding_digest: "绑定摘要", owner: "目标属主", permissions: "目标权限", workload_types: "适用类型",
  failed: "失败", succeeded: "成功", completed: "已完成", partial: "部分成功", skipped: "已跳过", queued: "排队中",
  retry_notification: "重发通知", retry_copy: "重试副本",
  batch_id: "批次 ID", member_id: "成员 ID", member_ids: "包含成员", item_id: "执行项 ID", attempt_id: "尝试 ID",
  rule_id: "规则 ID", event_id: "事件 ID", schedule: "定时规则", timezone: "执行时区", interval_sec: "间隔秒数", max_retries: "最多重试次数",
  cron: "五段 Cron", enabled: "已启用", compression: "压缩", days: "天数", calendar: "日历", duration: "按时长",
  selected: "所选成员", evidence: "前置证据", evidence_digest: "证据摘要", env_names: "透传环境变量",
  requires_running: "要求运行中", approval_digest: "执行绑定摘要", approved_digest: "计划范围摘要", entry_count: "条目数",
  file: "文件", allow_empty: "允许空内容", type: "类型", destinations: "副本目的地",
  plaintext_backup: "导出内容以明文保存",
  plaintext_configuration: "部署配置以明文保存", program_review_required: "请重新审核脚本和授权",
  destination_missing: "副本目的地缺失", webhook_missing: "通知目的地缺失", batch_busy: "原批次尚在执行",
  reused_prior_evidence: "将使用上次成功的前置备份", rotation_stopped: "删除后停止自动轮转", retained_backups: "保留备份数",
  dependency_missing: "前置备份缺失，请一并重试", revision_changed: "计划已修改，请重新预览",
  updated_at: "更新时间", saved_at: "保存时间", file_identity: "文件身份", receipt_digest: "回执摘要",
  stopped_no_output: "已停止且无输出", restore_id: "恢复 ID", destination_digest: "目的地摘要", object_digest: "对象摘要",
  verification_required: "须先完成业务验证", cancel_requested: "已申请取消", id: "标识", kind: "类型",
  switch_v2: "切换到新版备份模型", approve_template_backup: "审批模板版本备份",
  download_filename: "下载文件名", download_format: "下载格式", download_size_bytes: "下载大小",
  raw: "原始文件", tar_gz: "tar.gz 压缩归档", tar: "TAR 归档",
  download_mode: "下载方式", files: "业务文件", archive_member: "归档成员", download_group: "整组下载",
  archive_layout: "归档格式", independent_members: "按工作负载独立压缩", combined_legacy: "旧版组合归档",
  member_archive_sha256: "成员归档 SHA-256", member_count: "成员数", archive_id: "归档组 ID",
};
export const describe = (value?: string) => value ? labels[value] ?? value : "—";

// A scope may nest member lists and rules. Never render raw server JSON or
// values that could be mistaken for public metadata.
export function Scope({ value, field = "" }: { value: unknown; field?: string }): ReactNode {
  if (value == null || value === "") return <span className="muted">无</span>;
  if (Array.isArray(value)) return value.length ? <ol className="backup-scope">{value.map((item, i) =>
    <li key={i}><Scope value={item} /></li>)}</ol> : <span className="muted">无</span>;
  if (typeof value === "object") return <dl className="backup-scope">{Object.entries(value)
    .filter(([k]) => k === "missing_credentials" || k === "outputs" || !/(token|secret|credential|password|private_key|env_json|spec_json|output|webhook_url|url$)/i.test(k))
    .map(([k, item]) => <div key={k}><dt>{field === "max_bytes" ? k || "主库" : describe(k)}</dt>
      <dd>{field === "max_bytes" && typeof item === "number" ? formatSize(item) : <Scope field={k} value={item} />}</dd></div>)}</dl>;
  if (typeof value === "boolean") return value ? "是" : "否";
  if (typeof value === "number" && field.endsWith("bytes")) return formatSize(value);
  if (typeof value === "number" && field === "permissions") return "0" + value.toString(8);
  return ["status", "kind", "stage", "mode", "on_failure", "restore_mode", "type", "scope", "reason", "download_format", "download_mode", "archive_layout", "compression"].includes(field) ? describe(String(value)) : String(value);
}

function Message({ warning }: { warning: Warning }) {
  return <>{warning.message || describe(warning.reason)}
    {warning.member_id && " · 成员 " + warning.member_id}{warning.destination_id && " · 目的地 " + warning.destination_id}
    {warning.backup_id && " · 备份 " + warning.backup_id}{warning.saved_at && " · " + formatDate(warning.saved_at)}</>;
}

export function PreviewSummary({ preview }: { preview: Preview }) {
  return <>
    {preview.blockers?.map((b, i) => <p key={i} className="project-warning" role="alert"><Message warning={b} /></p>)}
    {preview.warnings?.map((w, i) => <p key={i} className="project-warning"><Message warning={w} /></p>)}
    <Scope value={preview.scope} />
    {preview.expires_at && <small className="muted">确认有效至 {formatDate(preview.expires_at)}</small>}
  </>;
}

type ReviewPage = { title: string; back: string; description?: string };

// Keep native modal focus isolation while aligning the review with the page's tab bar.
function PageReview({page, busy, trigger, close, children}: {
  page: ReviewPage; busy: boolean; trigger: RefObject<HTMLButtonElement | null>;
  close: () => void; children: ReactNode;
}) {
  const ref = useModal(trigger);
  useLayoutEffect(() => {
    const dialog = ref.current!;
    const tabs = trigger.current?.closest(".backup-page, .workload-detail")?.querySelector(".backup-tabs, .workload-tabs");
    if (!tabs) return;
    const previousScroll = window.scrollY;
    if (previousScroll) window.scrollTo(0, 0);
    const update = () => {
      const { left, bottom, width } = tabs.getBoundingClientRect();
      dialog.style.left = left + "px";
      dialog.style.width = width + "px";
      dialog.style.top = Math.max(0, Math.min(bottom, innerHeight * 0.32)) + "px";
    };
    update();
    const observer = typeof ResizeObserver !== "undefined" ? new ResizeObserver(update) : undefined;
    observer?.observe(tabs);
    window.addEventListener("resize", update);
    return () => {
      observer?.disconnect();
      if (previousScroll) window.scrollTo(0, previousScroll);
      window.removeEventListener("resize", update);
    };
  }, [ref, trigger]);
  return <dialog className="backup-review" ref={ref} aria-label={page.title} onCancel={event=>{
    event.preventDefault();
    if (!busy) close();
  }}>
    <button type="button" className="resources-link backup-back" disabled={busy} onClick={close}>
      <Icon name="arrow-left" size={15}/>{page.back}
    </button>
    <h2>{page.title}</h2>
    {page.description && <p className="muted">{page.description}</p>}
    <section className="panel">{children}</section>
  </dialog>;
}

export function BackupAction({ api, path, label, page, confirm, busyLabel, switchChecked, previewPath, previewBody, body, method, repeat, disabled, danger, primary,
  children, done, submit }: {
  api: Api; path: string; label: string; page?: ReviewPage; confirm: string; busyLabel?: string; switchChecked?: boolean; previewPath?: string; previewBody?: object;
  body?: object; method?: string; repeat?: string; disabled?: boolean; danger?: boolean; primary?: boolean;
  children?: ReactNode; done?: (receipt: Receipt) => void; submit?: (token: string, review?: Preview) => Promise<Receipt>;
}) {
  const trigger = useRef<HTMLButtonElement>(null);
  const [open, show] = useState(false);
  const [busy, wait] = useState(false);
  const [review, setReview] = useState<Preview>();
  const [error, fail] = useState<unknown>();
  const [text, type] = useState("");
  async function preview() {
    if (busy || disabled) return;
    show(true); fail(undefined); setReview(undefined); type("");
    if (!previewPath) return;
    wait(true);
    try { setReview((await api<Preview>(previewPath, { method: "POST", ...jsonBody(previewBody ?? {}) })).data); }
    catch (e) { fail(e); }
    finally { wait(false); }
  }
  const blocked = disabled || busy || !!error || !!previewPath && (!review?.confirm_token || !!review.blockers?.length) || !!repeat && repeat !== text;
  async function run() {
    if (blocked) return;
    wait(true);
    try {
      const token = review?.confirm_token;
      const result = submit ? await submit(token ?? "", review) : await mutate(api, path, token ? { ...body, confirm_token: token } : body, method);
      show(false);
      done?.(result);
    } catch (e) {
      if (!(e instanceof DOMException && e.name === "AbortError")) fail(e);
    } finally { wait(false); }
  }
  const content = open && <>
      <div className="dialog-body backup-stack">
        {children}
        {busy && !review && previewPath && <p role="status">正在核对范围…</p>}
        {review && <PreviewSummary preview={review} />}
        {repeat && review?.confirm_token && <label className="field">输入 {repeat} 以确认
          <input autoComplete="off" value={text} onChange={e => type(e.target.value)} /></label>}
        <ErrorNotice error={error} />
      </div>
      <footer className="dialog-actions">
        <button type="button" className="button" disabled={busy} onClick={() => show(false)}>取消</button>
        {previewPath && !!error && <button type="button" className="button" disabled={busy} onClick={preview}>重新预览</button>}
        <button type="button" className={"button " + (danger ? "danger" : "primary")} disabled={blocked} onClick={run}>
          {busy ? (busyLabel || "正在处理…") : confirm}
        </button>
      </footer>
  </>;
  return <>
    <button ref={trigger} type="button" className={switchChecked !== undefined ? "backup-plan-switch" : "button" + (danger ? " danger" : primary ? " primary" : "")}
      role={switchChecked !== undefined ? "switch" : undefined} aria-checked={switchChecked} aria-label={switchChecked !== undefined ? label : undefined}
      disabled={disabled || busy} onClick={preview}>{switchChecked !== undefined ? <span aria-hidden="true" /> : label}</button>
    {open && (page
      ? <PageReview page={page} trigger={trigger} busy={busy} close={()=>show(false)}>{content}</PageReview>
      : <Dialog sheet={!!previewPath} title={label} trigger={trigger} busy={busy} close={()=>show(false)}>{content}</Dialog>)}
  </>;
}

type Operation = { operation_id: string; kind: string; status: string; stage: string; bytes_done: number; bytes_total?: number; reason?: string; result_id?: string };
const operationStages: Record<string, string> = {
  copy_precheck: "核验源归档",
  copying: "复制到备份盘",
  copy_verify: "校验副本",
  copy_publish: "发布副本",
};
export function active(value: { status: string }) { return ["queued", "running", "pending"].includes(value.status); }
export function Progress({ api, id, refresh, finished, clear }: { api: Api; id: string; refresh: number; finished?: () => void; clear?: () => void }) {
  const notify = useNotify();
  const progress = useResource<Operation>(api, "/backup-operations/" + encodeURIComponent(id), refresh, active, 1_000);
  const data = progress.result?.data;
  const error = progress.error?.cause;
  const notified = useRef("");
  const finishedRef = useRef(finished);
  const clearRef = useRef(clear);
  finishedRef.current = finished;
  clearRef.current = clear;

  useEffect(() => {
    const replaceKey = "backup-op:" + id;
    if (notified.current === id) return;
    if (error) {
      const status = error instanceof ApiError ? error.status : 0;
      if (status === 401) return;
      const message = error instanceof Error ? error.message : String(error);
      if (status >= 400 && status < 500 && status !== 429) {
        notified.current = id;
        notify({
          title: "无法获取操作进度",
          detail: `${message}\n${id}`,
          tone: "red",
          persistent: true,
          replaceKey,
          onceKey: "backup-op:" + id + ":error",
        });
        clearRef.current?.();
        return;
      }
      const kindLabel = data?.kind ? describe(data.kind) : "备份操作";
      notify({
        title: `${kindLabel}进度查询受阻`,
        detail: `${message}（正在重试）\n${id}`,
        tone: "amber",
        persistent: true,
        replaceKey,
        skipIfDismissed: true,
      });
      return;
    }
    if (!data) {
      if (progress.pending) {
        notify({
          title: "操作已受理",
          detail: `正在查询进度…\n${id}`,
          tone: "blue",
          persistent: true,
          replaceKey,
          skipIfDismissed: true,
        });
      }
      return;
    }
    const kindLabel = data.kind ? describe(data.kind) : "备份操作";
    const stageLabel = operationStages[data.stage] || describe(data.stage);
    const bytesLabel = data.bytes_total != null ? `${formatSize(data.bytes_done)} / ${formatSize(data.bytes_total)}` : "";
    if (active(data)) {
      const stateText = data.status === "queued" || data.status === "pending" ? "排队中" : "进行中";
      const summary = [stageLabel !== "—" && stageLabel !== kindLabel ? stageLabel : "", bytesLabel].filter(Boolean).join(" · ");
      notify({
        title: `${kindLabel}${stateText}`,
        detail: summary ? `${summary}\n${id}` : id,
        tone: "blue",
        persistent: true,
        replaceKey,
        skipIfDismissed: true,
      });
      return;
    }
    notified.current = id;
    const succeeded = data.status === "succeeded";
    const failed = data.status === "failed";
    const reasonText = data.reason ? describe(data.reason) : "";
    const detailParts = [
      reasonText,
      succeeded && stageLabel !== "—" && stageLabel !== "已完成" && stageLabel !== kindLabel ? stageLabel : "",
      bytesLabel,
    ].filter(Boolean);
    const href = data.kind === "import" && data.result_id
      ? backupRoute("records", data.result_id)
      : data.kind === "recover_template" && data.result_id
        ? "#/project-templates/" + encodeURIComponent(data.result_id)
        : undefined;
    const linkLabel = data.kind === "import" && data.result_id
      ? "查看备份"
      : data.kind === "recover_template" && data.result_id
        ? "审核新模板"
        : undefined;
    notify({
      title: `${kindLabel}${succeeded ? "成功" : failed ? "失败" : describe(data.status)}`,
      detail: detailParts.length ? `${detailParts.join(" · ")}\n${id}` : id,
      tone: succeeded ? "green" : failed ? "red" : "amber",
      persistent: !succeeded,
      href,
      linkLabel,
      replaceKey,
      onceKey: "backup-op:" + id + ":terminal",
    });
    finishedRef.current?.();
    clearRef.current?.();
  }, [id, data, error, progress.pending, notify]);

  return null;
}

export function Pagination({ page, total, select }: { page: number; total?: number; select: (page: number) => void }) {
  if (!total || total <= 20) return null;
  return <nav className="resources-pagination" aria-label="分页">
    <button className="button" onClick={() => select(page - 1)} disabled={!page}>上一页</button>
    <span>{page + 1} / {Math.ceil(total / 20)} · 共 {total} 条</span>
    <button className="button" onClick={() => select(page + 1)} disabled={(page + 1) * 20 >= total}>下一页</button>
  </nav>;
}
