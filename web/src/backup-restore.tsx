import { useState } from "react";
import type { Api } from "./api";
import { BackupAction, Pagination, backupRoute, describe, type BackupProps, type Receipt } from "./backup-common";
import type { BackupRecord } from "./backup-records";
import { ProjectEditor, kinds, type ProjectWorkload } from "./instance-editor";
import { Dialog } from "./projects";
import { useResource } from "./resources";
import { Badge, ErrorNotice, formatDate } from "./ui";

type Kind = ProjectWorkload["type"];
export type InitialBackup = { backup_id: string; target_version: number; restore_profile_id: string };
export type RestoreSelection = { type: Kind; template_id: string; initial_backup: InitialBackup; disaster?: boolean };
type Candidate = Omit<InitialBackup, "backup_id"> & { template_id: string; workload_types: Kind[]; target: string; compatibility: string };
type Options = {
  version: number; template_id: string; snapshot_available: boolean; recommended_version?: number;
  candidates: Candidate[]; missing_dependencies?: string[]; reason?: string; config_source: string;
};

function RestoreChooser({ api, id, template, kind, close, select }: {
  api: Api; id: string; template?: string; kind?: Kind; close: () => void; select: (s: RestoreSelection) => void;
}) {
  const resource = useResource<Options>(api, "/workload-backups/" + encodeURIComponent(id) + "/restore-options", 0);
  const options = resource.result?.data;
  const candidates = options?.candidates?.filter(c => !template || template === c.template_id)
    .flatMap(c => c.workload_types.filter(k => !kind || k === kind).map(type => ({ ...c, type }))) ?? [];
  const [index, choose] = useState("");
  const [disaster, include] = useState(false);
  const selected = index ? candidates[Number(index)] : undefined;
  return <Dialog title="选择初始数据" busy={false} close={close}>
    <div className="dialog-body backup-stack">
      <p>备份 <code>{id}</code> · 只在未触碰远端的新实例首次部署时写入空目标。</p>
      <ErrorNotice error={resource.error?.cause} />
      {resource.pending && <p role="status">正在核对可用版本…</p>}
      {options && <>
        <p>原版本 {options.version} · {options.snapshot_available ? "原版快照完整" : "缺少完整快照，请评估兼容性后选择"}</p>
        {!!options.missing_dependencies?.length && <p className="project-warning">待补依赖　{options.missing_dependencies.join("、")}</p>}
        {candidates.length ? <>
          <label className="field">兼容版本和恢复方式<select value={index} onChange={e => choose(e.target.value)}>
            <option value="">选择版本</option>
            {candidates.map((c, i) => <option key={i} value={i}>{c.target_version} · {c.restore_profile_id} · {kinds[c.type]}
              {options.recommended_version === c.target_version && options.template_id === c.template_id ? "（原版，推荐）" : ""}
            </option>)}
          </select></label>
          {selected && <p>模板 {selected.template_id} · 写入 <code>{selected.target}</code>　{selected.compatibility}</p>}
          {options.config_source === "disaster" && <label className="instance-check">
            <input type="checkbox" checked={disaster} onChange={e => include(e.target.checked)} />使用灾备包中的运行配置和环境变量
          </label>}
          <p className="project-warning">请核对服务器身份、端口、挂载和账号权限。首次启动前需补齐外部依赖和凭据。</p>
          {disaster && <p className="project-warning">新实例沿用普通实例的环境变量存储和读取权限。原服务器、身份、端口和外部挂载不会自动沿用。</p>}
        </> : <p className="project-warning">{describe(options.reason)}。没有匹配的恢复方式，请先确认项目模板与备份定义。</p>}
      </>}
    </div>
    <footer className="dialog-actions">
      <button type="button" className="button" onClick={close}>取消</button>
      <button type="button" className="button primary" disabled={!selected || resource.pending || !!resource.error}
        onClick={() => selected && select({ type: selected.type, template_id: selected.template_id, disaster,
          initial_backup: { backup_id: id, target_version: selected.target_version, restore_profile_id: selected.restore_profile_id } })}>
        {kind ? "绑定初始数据" : "填写新实例"}
      </button>
    </footer>
  </Dialog>;
}

export function RestoreButtons({ api, id, disaster, disabled, done }: { api: Api; id: string; disaster: boolean; disabled: boolean; done: (r: Receipt) => void }) {
  const [action, open] = useState("");
  const [initial, select] = useState<RestoreSelection>();
  const [name, setName] = useState("");
  const base = "/workload-backups/" + encodeURIComponent(id);
  const close = () => { open(""); select(undefined); setName(""); };
  return <>
    <button className="button primary" disabled={disabled} onClick={() => open("choose")}>从备份新建</button>
    {disaster && <button className="button" disabled={disabled} onClick={() => open("recover")}>从灾备包恢复模板</button>}
    {action === "choose" && <RestoreChooser api={api} id={id} close={close} select={value => { select(value); open("create"); }} />}
    {action === "create" && initial && <ProjectEditor api={api} initialSelection={initial} close={close}
      saved={w => { close(); location.hash = "#/workloads/" + encodeURIComponent(w.id); }} />}
    {action === "recover" && <Dialog title="从灾备包恢复模板" busy={false} close={close}>
      <div className="dialog-body backup-stack">
        <label className="field">新模板名称<input value={name} onChange={e => setName(e.target.value)} /></label>
        <p>登记独立的新模板，不继承源服务器授权。请重新审核程序、备份方法与恢复格式。</p>
        <BackupAction api={api} label="预览模板" confirm="确认登记" path={base + "/recover-template"} disabled={!name.trim() || disabled}
          previewPath={base + "/template-preview"} previewBody={{ template_name: name }} body={{ template_name: name }}
          done={r => { close(); done(r); }} />
      </div>
    </Dialog>}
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
        <div><strong>{r.workload_name || "手动导入"} · {r.format_id} v{r.format_version}</strong><p>{formatDate(r.data_at)} · {r.id}</p></div>
        <button type="button" className="button" onClick={() => choose(r.id)}>检查兼容性</button>
      </div>)}
      <Pagination page={page} select={setPage} total={query.result?.meta?.total} />
    </div>
  </Dialog>;
}

type Restore = InitialBackup & {
  phase: string; revision: number; verification: string; verified_at?: string; cleaned_at?: string;
  awaiting_start: boolean; format_id: string; target: string; checks?: string[]; written: boolean; published: boolean; file_verified: boolean;
};
const checkLabels: Record<string, string> = { tables: "表结构", records: "关键记录", routines: "存储过程和函数", accounts: "账号和授权", login: "应用登录" };
export function RestoreStatus({ api, selectedId, refresh, readOnly }: BackupProps) {
  const base = "/workloads/" + encodeURIComponent(selectedId!) + "/restore";
  const resource = useResource<Restore>(api, base, refresh);
  const data = resource.result?.data;
  const [checks, setChecks] = useState<string[]>([]);
  const [note, setNote] = useState("");
  const [extra, setExtra] = useState("");
  const disabled = readOnly || !!resource.error || resource.pending;
  const fields = data?.checks ?? [];
  const evidence = { checks: fields.length ? checks : extra.split("、").map(s => s.trim()).filter(Boolean), note: note.trim(), revision: data?.revision };
  return <div className="project-progress backup-stack">
    <strong>初始数据与恢复演练</strong>
    <ErrorNotice error={resource.error?.cause} />
    {data && <>
      <div className="resources-actions">
        <a href={backupRoute("records", data.backup_id)}>来源备份 {data.backup_id}</a>
        <span>目标版本 {data.target_version} · {data.restore_profile_id} · {describe(data.phase)}</span>
      </div>
      <dl className="backup-stats">
        <div><dt>数据写入</dt><dd>{data.written ? "文件已就位" : data.published ? "由应用处理" : "待确认"}</dd></div>
        <div><dt>实例发布</dt><dd>{data.published ? "发布完成" : "待发布"}</dd></div>
        <div><dt>业务验证</dt><dd><Badge value={data.verification === "pending" ? "unverified" : data.verification || "unverified"} /> {formatDate(data.verified_at)}</dd></div>
        <div><dt>初始化 SQL 清理</dt><dd>{data.format_id !== "mysql-full-sql" ? "不适用" : data.cleaned_at ? "已清理" : "未清理"}</dd></div>
      </dl>
      {data.phase === "abandoned" ? <p className="project-warning">本次恢复已放弃，无法重新部署或核实。请从备份新建实例。</p>
        : data.awaiting_start && <p className="project-warning">等待首次启动。请启动后核验业务。</p>}
      {data.phase !== "abandoned" && (data.awaiting_start || ["needs_review", "write_intent", "publish_intent"].includes(data.phase)) &&
        <BackupAction api={api} label="核实恢复现场" confirm="开始核实" path={base + "/reconcile"} body={{}} disabled={disabled} done={resource.reload}>
          <p>只核实已有写入和发布结果，不会再次导入。</p>
        </BackupAction>}
      {data.phase === "consumed" && !data.awaiting_start && data.verification !== "passed" && <>
        <p>请亲自连接恢复后的服务，逐项核实后记录结果。启动成功不代表业务验证通过。</p>
        <div className="resources-actions">
          {fields.map(c => <label key={c} className="instance-check"><input type="checkbox" checked={checks.includes(c)}
            onChange={e => setChecks(e.target.checked ? [...checks, c] : checks.filter(v => v !== c))} />{checkLabels[c] ?? c}</label>)}
        </div>
        {!fields.length && <label className="field">核验项<input value={extra} onChange={e => setExtra(e.target.value)} placeholder="多项用顿号分隔" /></label>}
        <label className="field">脱敏备注<input value={note} onChange={e => setNote(e.target.value)} placeholder="请勿填写密码、业务内容或凭据" /></label>
        <div className="resources-actions">{[false, true].map(passed =>
          <BackupAction key={String(passed)} api={api} label={passed ? "验证通过" : "验证未通过"} confirm="记录结果"
            path={base + "/verification"} body={{ ...evidence, passed }} disabled={disabled || !evidence.checks.length || passed && checks.length !== fields.length}
            done={resource.reload}><p>记录本次业务验证{passed ? "通过" : "失败"}。请核实备份 ID 和现有业务数据。</p></BackupAction>)}</div>
      </>}
      {data.cleaned_at ? <p>已清理初始化文件 · {formatDate(data.cleaned_at)}</p>
        : data.phase === "consumed" && data.verification === "passed" && data.format_id === "mysql-full-sql" && data.target === "sql" &&
          <BackupAction api={api} label="清理初始化文件" confirm="确认清理" danger
          previewPath={base + "/cleanup-preview"} path={base + "/cleanup"} disabled={disabled} done={resource.reload}>
          <p>只删除本次恢复写入且身份、摘要仍匹配的初始化 SQL。</p>
        </BackupAction>}
    </>}
  </div>;
}
