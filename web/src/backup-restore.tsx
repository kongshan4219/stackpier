import { useEffect, useState } from "react";
import type { Api } from "./api";
import { BackupAction, Pagination, backupRoute, describe, type BackupProps } from "./backup-common";
import type { BackupRecord } from "./backup-records";
import { ProjectEditor, kinds, type ProjectWorkload } from "./instance-editor";
import { Dialog } from "./projects";
import { useResource } from "./resources";
import { Badge, ErrorNotice, formatDate } from "./ui";

type Kind = ProjectWorkload["type"];
export type InitialBackup = {
  backup_id: string;
  target_version: number;
  restore_mode: "script" | "extract";
  extract_subdir?: string;
};
export type RestoreSelection = { type: Kind; template_id: string; initial_backup: InitialBackup };
type Candidate = {
  template_id: string;
  target_version: number;
  supports_script_restore: boolean;
  supports_extract_restore: boolean;
  script_status: string;
};
type Options = {
  version: number;
  template_id: string;
  snapshot_available: boolean;
  recommended_version?: number;
  candidates: Candidate[];
  missing_dependencies?: string[];
  reason?: string;
};

function isValidExtractSubdir(sub: string): boolean {
  if (!sub || sub.startsWith("/") || sub.includes("\\")) return false;
  for (const seg of sub.split("/")) {
    if (!seg || seg === "." || seg === "..") return false;
    if (/[\x00-\x1f\x7f]/.test(seg)) return false;
  }
  return true;
}

function RestoreChooser({ api, id, template, kind, sourceWorkloadId, previous, close, select }: {
  api: Api; id: string; template?: string; kind?: Kind; sourceWorkloadId?: string; previous?: RestoreSelection; close: () => void; select: (s: RestoreSelection) => void;
}) {
  const resource = useResource<Options>(api, "/workload-backups/" + encodeURIComponent(id) + "/restore-options", 0);
  const options = resource.result?.data;
  const candidates = options?.candidates?.filter(c => !template || template === c.template_id) ?? [];
  const [targetKind, chooseKind] = useState<Kind | "">(kind ?? previous?.type ?? "");
  const [recommendedKind, setRecommendedKind] = useState<Kind>();
  useEffect(() => {
    if (!sourceWorkloadId || kind) return;
    const controller = new AbortController();
    void api<ProjectWorkload>("/workloads/" + encodeURIComponent(sourceWorkloadId), { signal: controller.signal }).then(({ data }) => {
      if (!controller.signal.aborted && Object.hasOwn(kinds, data.type)) setRecommendedKind(data.type);
    }).catch(() => { /* Source may have been deleted; explicit choice still works. */ });
    return () => controller.abort();
  }, [api, sourceWorkloadId, kind]);
  const [chosenIndex, choose] = useState<string>();
  const [mode, setMode] = useState<"script" | "extract">(previous?.initial_backup.restore_mode ?? "script");
  const [subdir, setSubdir] = useState(previous?.initial_backup.extract_subdir ?? "");
  // Returning from the editor reselects exactly the previous candidate, never
  // a different historical version if that candidate is no longer available.
  const priorIndex = previous ? candidates.findIndex(c => c.template_id === previous.template_id &&
    c.target_version === previous.initial_backup.target_version) : -1;
  const index = chosenIndex ?? (priorIndex < 0 ? "" : String(priorIndex));
  const selected = index !== "" ? candidates[Number(index)] : undefined;
  const scriptAllowed = !!selected?.supports_script_restore;
  const extractAllowed = !!selected?.supports_extract_restore;
  const effectiveMode = selected ? (mode === "script" && scriptAllowed ? "script" : mode === "extract" ? "extract" : scriptAllowed ? "script" : "extract") : mode;
  const modeAllowed = effectiveMode === "script" ? scriptAllowed : extractAllowed;
  const subdirTrimmed = subdir.trim();
  const subdirValid = effectiveMode !== "extract" || isValidExtractSubdir(subdirTrimmed);

  return <Dialog title="选择初始数据" busy={false} close={close}>
    <div className="dialog-body backup-stack">
      <div className="backup-restore-flow" aria-label="四步恢复流程">{["部署模板（不启动）","上传并校验备份","执行脚本或安全解压","恢复成功后启动"].map((step,i)=><div key={step}><strong>{i+1}</strong>{step}</div>)}</div><details><summary>来源备份标识</summary><code>{id}</code></details>
      <ErrorNotice error={resource.error?.cause} />
      {resource.pending && <p role="status">正在核对可用版本…</p>}{resource.error && <button className="button" onClick={resource.reload}>重新读取</button>}
      {options && <>
        <p>原版本 {options.version} · {options.snapshot_available ? "原版快照完整" : "缺少完整快照，请评估兼容性后选择"}</p>
        {!!options.missing_dependencies?.length && <p className="project-warning">待补依赖　{options.missing_dependencies.join("、")}</p>}
        {candidates.length ? <>
          {kind ? <p>目标工作负载类型：{kinds[kind]}</p> :
            <label className="field">目标工作负载类型<select required value={targetKind}
              onChange={e => chooseKind(e.target.value as Kind | "")}>
              <option value="">选择工作负载类型</option>
              {Object.entries(kinds).map(([value, label]) => <option key={value} value={value}>
                {label}{value === recommendedKind ? "（源实例类型，推荐）" : ""}
              </option>)}
            </select></label>}
          <label className="field">目标模板版本<select value={index} onChange={e => {
            const val = e.target.value;
            choose(val);
            const c = val !== "" ? candidates[Number(val)] : undefined;
            if (c) setMode(c.supports_script_restore ? "script" : "extract");
          }}>
            <option value="">选择版本</option>
            {candidates.map((c, i) => <option key={c.target_version} value={i}>
              {c.target_version}{options.recommended_version === c.target_version ? "（原版，推荐）" : ""}
              {c.supports_script_restore ? " · 支持 restore.sh" : " · 无可用 restore.sh（仅安全解压/下载）"}
            </option>)}
          </select></label>
          {selected && <>
            <div className="resources-actions">
              <label className="instance-check">
                <input type="radio" name="restore_mode" value="script" checked={effectiveMode === "script"}
                  disabled={!scriptAllowed} onChange={() => setMode("script")} />
                执行 restore.sh 脚本
              </label>
              <label className="instance-check">
                <input type="radio" name="restore_mode" value="extract" checked={effectiveMode === "extract"}
                  disabled={!extractAllowed} onChange={() => setMode("extract")} />
                安全解压到新子目录
              </label>
            </div>
            {!scriptAllowed && <p className="project-warning">
              该版本的 restore.sh 不可用（当前状态：{describe(selected.script_status)}）。可更新模板的 restore.sh 或改用安全解压到新子目录，也可回到记录详情下载归档手工恢复。
            </p>}
            {effectiveMode === "extract" && <>
              <label className="field">目标相对子目录
                <input className="mono" value={subdir} onChange={e => setSubdir(e.target.value)} placeholder="例如 restore-data" />
              </label>
              {subdirTrimmed && !subdirValid && <p className="project-warning" role="alert">
                请指定项目目录内不存在的相对子目录，禁止绝对路径、反斜杠或 .. 穿越段。
              </p>}
              <small className="muted">解压将以工作负载默认运行用户创建 0700 目录，并剥离普通文件执行位，且不得与模板已有顶层路径冲突。</small>
            </>}
            <p className="project-warning">请核对服务器身份、端口、挂载和账号权限。首次启动前需补齐外部依赖和凭据。</p>
          </>}
        </> : <p className="project-warning">{describe(options.reason)}。没有可用的完整模板版本。</p>}
      </>}
    </div>
    <footer className="dialog-actions">
      <button type="button" className="button" onClick={close}>取消</button>
      <button type="button" className="button primary" disabled={!selected || !targetKind || !modeAllowed || !subdirValid || resource.pending || !!resource.error}
        onClick={() => selected && targetKind && modeAllowed && select({
          type: targetKind,
          template_id: selected.template_id,
          initial_backup: {
            backup_id: id,
            target_version: selected.target_version,
            restore_mode: effectiveMode,
            ...(effectiveMode === "extract" && { extract_subdir: subdirTrimmed }),
          },
        })}>
        {kind ? "绑定初始数据" : "填写新实例"}
      </button>
    </footer>
  </Dialog>;
}

export function RestoreButtons({ api, id, disabled, sourceWorkloadId }: { api: Api; id: string; disabled: boolean; sourceWorkloadId?: string }) {
  const [action, open] = useState("");
  const [initial, select] = useState<RestoreSelection>();
  const close = () => { open(""); select(undefined); };
  return <>
    <button className="button primary" disabled={disabled} onClick={() => open("choose")}>从备份新建</button>
    {action === "choose" && <RestoreChooser api={api} id={id} sourceWorkloadId={sourceWorkloadId} previous={initial} close={close} select={value => { select(value); open("create"); }} />}
    {action === "create" && initial && <ProjectEditor api={api} initialSelection={initial} close={() => open("choose")}
      saved={w => { close(); location.hash = "#/workloads/" + encodeURIComponent(w.id); }} />}
  </>;
}

export function DraftPicker({ api, template, kind, close, select }: {
  api: Api; template: string; kind: Kind; close: () => void; select: (s: RestoreSelection) => void;
}) {
  const [page, setPage] = useState(0);
  const [record, choose] = useState("");
  const query = useResource<BackupRecord[]>(api, "/workload-backups?status=available&template_id=" + encodeURIComponent(template) + "&limit=20&offset=" + page * 20, 0);
  if (record) return <RestoreChooser api={api} id={record} template={template} kind={kind} close={() => choose("")} select={select} />;
  return <Dialog title="选择已保存备份" busy={false} close={close}>
    <div className="dialog-body backup-stack">
      <ErrorNotice error={query.error?.cause} />
      {query.pending && <p role="status">正在读取备份…</p>}
      {query.result?.data?.length === 0 && <p>当前模板暂无可用备份。</p>}
      {query.result?.data?.map(r => <div className="resources-toolbar" key={r.id}>
        <div><strong>{r.workload_name || "手动导入"} · v{r.version}</strong><p>{formatDate(r.data_at)} · {r.id}</p></div>
        <button type="button" className="button" onClick={() => choose(r.id)}>检查可用性</button>
      </div>)}
      <Pagination page={page} select={setPage} total={query.result?.meta?.total} />
    </div>
  </Dialog>;
}

export type Restore = InitialBackup & {
  phase: string;
  revision: number;
  systemd_unit?: string;
  verification: string;
  verified_at?: string;
  awaiting_start: boolean;
  checks?: string[];
  published: boolean;
  file_verified: boolean;
};

export function RestoreStatus({ api, selectedId, refresh, readOnly, onReconciled }: BackupProps & { onReconciled: () => void }) {
  const base = "/workloads/" + encodeURIComponent(selectedId!) + "/restore";
  const resource = useResource<Restore>(api, base, refresh);
  const data = resource.result?.data;
  const [note, setNote] = useState("");
  const [extra, setExtra] = useState("");
  const disabled = readOnly || !!resource.error || resource.pending;
  const enteredChecks = extra.split(/[、,，]+/).map(s => s.trim()).filter(Boolean);
  const evidence = { checks: enteredChecks, note: note.trim(), revision: data?.revision };
  const canReconcile = data && data.phase !== "abandoned" && (data.awaiting_start || ["needs_review", "deploying_files", "uploading", "restoring", "publish_intent"].includes(data.phase));
  return <div className="project-progress backup-stack">
    <strong>初始数据与四步恢复状态</strong>
    <ErrorNotice error={resource.error?.cause} />
    {data && <>
      <div className="resources-actions">
        <a href={backupRoute("records", data.backup_id)}>查看来源备份</a>
        <span>目标版本 {data.target_version} · {describe(data.restore_mode)}{data.extract_subdir ? "（" + data.extract_subdir + "）" : ""} · {describe(data.phase)}</span>
      </div>
      <details><summary>恢复技术信息</summary><small className="muted">备份 ID：{data.backup_id}{data.systemd_unit && " · 执行单元："+data.systemd_unit}</small></details>
      <dl className="backup-stats">
        <div><dt>当前阶段</dt><dd>{describe(data.phase)}</dd></div>
        <div><dt>实例发布</dt><dd>{data.published ? "发布完成" : "待发布"}</dd></div>
        <div><dt>备份校验</dt><dd>{data.file_verified ? "已校验" : "未校验"}</dd></div>
        <div><dt>业务验证</dt><dd><Badge value={data.verification === "pending" ? "unverified" : data.verification || "unverified"} /> {formatDate(data.verified_at)}</dd></div>
      </dl>
      {data.phase === "abandoned" ? <p className="project-warning">本次恢复已放弃，无法重新部署或核实。请从备份新建实例。</p>
        : data.phase === "failed" ? <p className="project-warning">恢复失败，系统已阻止自动启动且不会自动重跑。请检查现场后再做处置。</p>
        : data.awaiting_start && <p className="project-warning">等待首次启动。请启动后核验业务。</p>}
      {canReconcile &&
        <BackupAction api={api} label="核实恢复现场" confirm="开始核实" path={base + "/reconcile"} body={{}} disabled={disabled} done={onReconciled}>
          <p>只核实已有恢复和发布结果，不会自动重跑脚本或覆盖数据。</p>
        </BackupAction>}
      {data.phase === "consumed" && !data.awaiting_start && data.verification !== "passed" && <>
        <p>请亲自连接恢复后的服务，核实业务数据后记录结果。启动成功不代表业务验证通过。</p>
        <label className="field">核验项<input value={extra} onChange={e => setExtra(e.target.value)} placeholder="例如：登录、关键表、接口健康（多项用顿号分隔）" /></label>
        <label className="field">脱敏备注<input value={note} onChange={e => setNote(e.target.value)} placeholder="请勿填写密码、业务内容或凭据" /></label>
        <div className="resources-actions">{[false, true].map(passed =>
          <BackupAction key={String(passed)} api={api} label={passed ? "验证通过" : "验证未通过"} confirm="记录结果"
            path={base + "/verification"} body={{ ...evidence, passed }} disabled={disabled || !evidence.checks.length}
            done={resource.reload}><p>记录本次业务验证{passed ? "通过" : "失败"}。请核实备份 ID 和现有业务数据。</p></BackupAction>)}</div>
      </>}
      {!!data.checks?.length && <p className="muted">已记录核验项：{data.checks.join("、")}</p>}
    </>}
  </div>;
}
