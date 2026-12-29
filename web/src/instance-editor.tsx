import { useDraftGuard } from "./draft-guard";
import { useCallback, useId, useRef, useState } from "react";
import type { FormEvent } from "react";
import { jsonBody } from "./api";
import type { Api } from "./api";
import { ManifestTree } from "./manifest-tree";
import { Dialog, TemplateProgress } from "./projects";
import type { Manifest, Project } from "./projects";
import { useQuery } from "./query";
import { useTemplateOperation } from "./template-operation";
import { ErrorNotice, Icon } from "./ui";
import { DraftPicker, type InitialBackup, type RestoreSelection } from "./backup-restore";

export const kinds = { binary: "二进制服务", systemd_service: "systemd 常驻服务", systemd_timer: "定时任务", docker_compose: "Docker Compose" };
type Kind = keyof typeof kinds;
type Program = {
  compose_file?: string; working_dir?: string; run_user?: string; restart_policy?: string;
  executable?: string; args?: string[]; exec_start?: string;
  schedule_type?: "cron" | "on_calendar"; schedule?: string; persistent?: boolean;
};
export type ProjectWorkload = {
  initial_backup?: InitialBackup & { id: string; phase: string };
  template_id?: string;
  server_deleting?: boolean;
  id: string; type: Kind; name: string; server_id: string; slug: string; description: string; desired_state: string;
  template_name: string; spec_json: Program; env_json: Record<string, string>;
  latest_version: number | null; synced_version: number | null; deployed_version: number | null;
  validated_version?: number; config_revision: number; deployed_revision: number; has_pending_changes: boolean;
  remote_touched: boolean; uninstalled: boolean; start_block_reason: string | null; sync_target_version: number | null;
  observed_state: string; last_synced_at?: string;
  compose_services?: { service: string; containers: {
    name: string; state: string; health: "none" | "starting" | "healthy" | "unhealthy" | null;
    exit_code: number | null; completed?: boolean;
  }[] }[] | null;
};
function defaults(kind: Kind): Program {
  if (kind === "docker_compose") return { compose_file: "" };
  if (kind === "systemd_timer") return { working_dir: ".", exec_start: "", schedule_type: "on_calendar", schedule: "", persistent: true };
  if (kind === "systemd_service") return { working_dir: ".", exec_start: "", restart_policy: "on-failure" };
  return { executable: "", args: [], working_dir: ".", restart_policy: "on-failure" };
}
const policies = ["on-failure", "always", "no", "on-success", "on-abnormal", "on-watchdog", "on-abort"];
const templateURL = (name: string) => "/project-templates/" + encodeURIComponent(name);

type Props = { api: Api; item?: ProjectWorkload; initialSelection?: RestoreSelection; close: () => void; saved: (item: ProjectWorkload) => void };

export function ProjectEditor({ api, item, initialSelection, close, saved }: Props) {
  const formId = useId();
  const [kind, setKind] = useState<Kind>(item?.type ?? initialSelection?.type ?? "binary");
  const [picker, showPicker] = useState(false);
  const [binding, bind] = useState<RestoreSelection | null | undefined>(initialSelection);
  const [confirmClear, setConfirmClear] = useState(false);
  const [clearedBinding, setClearedBinding] = useState(false);
  const initial = binding === undefined ? item?.initial_backup : binding?.initial_backup;
  const timer = kind === "systemd_timer";
  const binary = kind === "binary";
  const compose = kind === "docker_compose";
  const [program, setProgram] = useState(item?.spec_json ?? defaults(kind));
  const args = program.args ?? [];
  const [env, setEnv] = useState(Object.entries(item?.env_json ?? {}));
  const [name, setName] = useState(item?.template_id ?? item?.template_name ?? initialSelection?.template_id ?? "");
  const [pendingName, setPendingName] = useState<string>();
  const [search, setSearch] = useState("");
  const [updated, setUpdated] = useState<ProjectWorkload>();
  const [error, setError] = useState<unknown>();
  const [busy, setBusy] = useState(false);
  // Named native inputs are uncontrolled; compare them against their original
  // defaults while the remaining editor values are held in React state.
  const [nativeEdits, setNativeEdits] = useState<Record<string, string>>({});
  const nativeDefaults: Record<string, string> = {
    server_id: item?.server_id ?? "", slug: item?.slug ?? "", name: item?.name ?? "",
    description: item?.description ?? "", desired_state: item?.desired_state ?? (timer ? "enabled" : "running"),
  };
  const snapshot = JSON.stringify({ kind, program, env, name, initial });
  const original = useRef(snapshot);
  const dirty = snapshot !== original.current || Object.keys(nativeEdits).length > 0;
  const guard = useDraftGuard(dirty, "工作负载草稿", busy && !updated);
  const closeEditor = () => { if (guard.allowDiscard()) close(); };
  const servers = useQuery(useCallback(async (signal: AbortSignal) =>
    (await api<{ id: string; name: string; deletion?: { status: string } }[]>("/servers", { signal })).data, [api]), 0);
  const projects = useQuery(useCallback(async (signal: AbortSignal) =>
    (await api<Project[]>("/project-templates", { signal })).data, [api]), 0);
  const [scanning, setScanning] = useState("");
  const operation = useTemplateOperation(api, "editor", result => {
    projects.reload();
    // Reopening a different form may recover the progress, never its selection.
    if (scanning && result.status === "completed" && result.items.some(i => i.result === "registered")) {
      choose(result.template_id ?? scanning);
    }
    setScanning("");
  }, !item?.remote_touched);
  const waiting = !!scanning && operation.active && !operation.error;
  const selected = projects.data?.find(t => (t.template_id ?? t.template_name) === name);
  const latest = item?.initial_backup?.phase === "consumed" ? selected?.latest_version : initial?.target_version ?? selected?.latest_version;
  const manifest = useQuery(useCallback(async (signal: AbortSignal) => latest
    ? { name, latest, ...(await api<Manifest>(templateURL(name) + "/versions/" + latest, { signal })).data }
    : undefined, [api, name, latest]), 0);
  const ready = manifest.data?.name === name && manifest.data.latest === latest && !selected?.directory_missing;
  const entries = ready ? manifest.data?.entries ?? [] : [];
  const recommended = (path: string) => compose ? /(^|\/)(docker-)?compose\.ya?ml$/i.test(path) : ["app", "main", "server", selected?.template_name].includes(path.split("/").at(-1) ?? "");
  const pathsValid = compose ? entries.some(e => e.type === "file" && e.path === program.compose_file)
    : (program.working_dir === "." || entries.some(e => e.type === "directory" && e.path === program.working_dir))
      && (!binary || entries.some(e => e.type === "file" && e.path === program.executable));
  // Restore approval and source identity are bound to the template/version, not the workload type.
  // Changing type revalidates runtime paths against the same historical manifest.
  const extractConflict = !item?.remote_touched && item?.initial_backup?.phase !== "consumed" && initial?.restore_mode === "extract" && !!initial.extract_subdir &&
    entries.some(e => e.path.split("/")[0] === initial.extract_subdir!.split("/")[0]);
  const valid = ready && pathsValid && !extractConflict && (compose || binary || !!program.exec_start?.trim()) && (!timer || !!program.schedule?.trim());
  const selectFile = (path: string) => setProgram(compose ? { compose_file: path } : { ...program, executable: path });
  const selectDirectory = (path: string) => setProgram({ ...program, working_dir: path });
  function reset(value: string) {
    if (initial) setClearedBinding(true);
    bind(null); setConfirmClear(false);
    setName(value); setProgram(defaults(kind)); setEnv([]); setError(undefined); setPendingName(undefined); setSearch("");
  }
  function choose(value: string) {
    if (value === name) return;
    if (name) setPendingName(value);
    else reset(value);
  }

  async function scan(template: string) {
    if (operation.active || busy) return;
    setBusy(true); setError(undefined);
    try {
      const { data } = await api<{ operation_id: string }>(templateURL(template) + "/scan", { method: "POST" });
      setScanning(template);
      operation.track(data.operation_id);
    } catch (err) { setError(err); }
    finally { setBusy(false); }
  }

  async function submit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (!valid || busy || waiting || pendingName !== undefined || confirmClear) return;
    const fields = Object.fromEntries(new FormData(event.currentTarget));
    if (new Set(env.map(([key]) => key)).size !== env.length) return setError(new Error("环境变量名不能重复。"));
    const changes: Record<string, unknown> = {
      ...fields, ...(selected?.template_id ? { template_id: selected.template_id } : { template_name: name }),
      spec_json: program, env_json: Object.fromEntries(env),
      ...(binding && { initial_backup: binding.initial_backup }),
      ...(binding === null && item?.initial_backup && { clear_initial_backup: true }),
    };
    if (item) {
      for (const key of Object.keys(changes) as (keyof ProjectWorkload)[]) {
        // Changing templates requires a fresh spec and clears omitted variables.
        if (name !== (item.template_id ?? item.template_name) && (key === "spec_json" || key === "env_json")) continue;
        if (JSON.stringify(changes[key]) === JSON.stringify(item[key])) delete changes[key];
      }
      if (!Object.keys(changes).length) { guard.markSaved(); return close(); }
    } else changes.type = kind;
    setBusy(true); setError(undefined);
    try {
      const { data } = await api<ProjectWorkload>(item ? "/workloads/" + encodeURIComponent(item.id) : "/workloads", {
        method: item ? "PATCH" : "POST", ...jsonBody(changes),
      });
      guard.markSaved();
      if (data.validated_version && data.validated_version !== latest) setUpdated(data);
      else saved(data);
    } catch (err) { setError(err); projects.reload(); }
    finally { setBusy(false); }
  }

  if (updated) return <Dialog title="项目模板已更新" close={() => saved(updated)} busy={false}>
    <div className="dialog-body">
      <p>填写期间登记了新版本，已按版本 {updated.validated_version} 重新校验并保存。请在部署前核对变更。</p>
      <button className="button primary" onClick={() => saved(updated)}>查看工作负载</button>
    </div>
  </Dialog>;
  const notice = error ?? servers.error ?? projects.error ?? manifest.error;
  return <Dialog title={item ? "编辑" + kinds[kind] : "新建工作负载"} busy={busy} close={closeEditor}>
    <form id={formId} onSubmit={submit} className="dialog-body instance-form" onChange={event => {
      const target: EventTarget = event.target;
      if (!(target instanceof HTMLInputElement || target instanceof HTMLSelectElement)) return;
      if (!Object.hasOwn(nativeDefaults, target.name)) return;
      setNativeEdits(previous => {
        const next = { ...previous };
        if (target.value === nativeDefaults[target.name]) delete next[target.name];
        else next[target.name] = target.value;
        return next;
      });
    }}>
      <fieldset disabled={busy || waiting}>
        <label className="field wide">工作负载类型<select disabled={!!item} value={kind} onChange={event => {
          const next = event.target.value as Kind;
          bind(previous => previous ? { ...previous, type: next } : previous);
          setNativeEdits(previous => { const nextEdits = { ...previous }; delete nextEdits.desired_state; return nextEdits; });
          setConfirmClear(false); setKind(next); setProgram(defaults(next)); setError(undefined); setSearch("");
        }}>
          {Object.entries(kinds).map(([value, title]) => <option key={value} value={value}>{title}</option>)}
        </select></label>
        <label className="field">服务器<select name="server_id" disabled={!!item} value={item?.server_id} onChange={item ? () => {} : undefined} required>
          <option value="">选择目标服务器</option>
          {servers.data?.map(s => <option key={s.id} value={s.id} disabled={s.deletion?.status === "running"}>{s.name}{s.deletion?.status === "running" ? "（删除中）" : ""}</option>)}
        </select></label>
        <label className="field">实例标识<input name="slug" required disabled={!!item} defaultValue={item?.slug} placeholder="例如 web-api" /></label>
        <label className="field">显示名称<input name="name" required defaultValue={item?.name} /></label>
        <label className="field">期望状态<select key={kind} name="desired_state" defaultValue={item?.desired_state ?? (timer ? "enabled" : "running")}>
          {timer ? <><option value="enabled">启用计划</option><option value="disabled">停用计划</option></>
            : <><option value="running">运行中</option><option value="stopped">已停止</option></>}
        </select></label>
        <label className="field wide">备注<input name="description" defaultValue={item?.description} /></label>
        <h3 className="wide form-section">模板与运行配置</h3>
        <label className="field wide">项目模板<select required value={name} disabled={item?.remote_touched} onChange={e => choose(e.target.value)}>
          <option value="">选择已登记的模板</option>
          {projects.data?.map(t => <option key={t.template_id ?? t.template_name} value={t.template_id ?? t.template_name} disabled={!t.latest_version || t.directory_missing}>
            {t.template_name} · {t.directory_missing ? "目录缺失" : t.latest_version ?? "待扫描"}{t.locked ? "（已锁定）" : ""}
          </option>)}
        </select></label>
        {pendingName !== undefined && <div className="project-progress wide">
          <p>更换模板会重置程序配置，并清空所有环境变量。{initial && "同时解除初始数据绑定。"}</p>
          <div className="resources-actions">
            <button type="button" className="button" onClick={() => setPendingName(undefined)}>取消更换</button>
            <button type="button" className="button" onClick={() => reset(pendingName)}>确认更换</button>
          </div>
        </div>}
        {selected?.has_updates && <small className="wide muted">工作目录有未登记修改，本次使用已登记版。</small>}
        {!item?.remote_touched && projects.data?.filter(t => !t.latest_version && !t.locked && !t.directory_missing).map(t =>
          <button key={t.template_name} type="button" className="button wide" disabled={operation.active || pendingName !== undefined}
            onClick={() => void scan(t.template_id ?? t.template_name)}>立即扫描 · {t.template_name}</button>)}
        <TemplateProgress operation={operation} />
        {!item?.remote_touched && selected?.template_id && <div className="project-progress wide">
          <strong>初始数据</strong>
          {initial ? <>
            <dl className="backup-stats">
              <div><dt>已绑定备份</dt><dd><code>{initial.backup_id}</code></dd></div>
              <div><dt>目标工作负载类型</dt><dd>{kinds[kind]}</dd></div>
              <div><dt>目标模板版本</dt><dd>{selected.template_name} · {initial.target_version}</dd></div>
              <div><dt>恢复模式</dt><dd>{initial.restore_mode === "script" ? "执行 restore.sh（script）" : "安全解压（extract）"}</dd></div>
              {initial.extract_subdir && <div><dt>解压目录</dt><dd><code>{initial.extract_subdir}</code></dd></div>}
            </dl>
            <small className="muted">切换工作负载类型保留恢复绑定，请按目标类型重新核对运行配置。首次部署按四步恢复。</small>
            {extractConflict && <p className="project-warning" role="alert">安全解压目录与所选模板版本的现有路径冲突，请更换备份或解压目录。</p>}
          </> : <p>{clearedBinding ? "已明确解除初始备份绑定，本次保存后将不恢复备份数据。" : "不导入备份"}</p>}
          <div className="resources-actions">
            <button type="button" className="button" onClick={() => showPicker(true)}>{initial ? "更换备份" : "选择备份"}</button>
            {initial && <button type="button" className="button" onClick={() => setConfirmClear(true)}>清除绑定</button>}
          </div>
          {confirmClear && <div className="project-warning">
            <p>解除后将不恢复此备份，首次部署可能成为空实例。确定解除？</p>
            <div className="resources-actions">
              <button type="button" className="button" onClick={() => setConfirmClear(false)}>保留绑定</button>
              <button type="button" className="button danger" onClick={() => { bind(null); setClearedBinding(true); setConfirmClear(false); }}>确认解除绑定</button>
            </div>
          </div>}
        </div>}
        {projects.data?.length === 0 && <a href="#/project-templates" className="resources-link wide">先上传项目模板</a>}
        {entries.length > 0 && <>
          <label className="field wide">搜索相对路径<input type="search" value={search} onChange={e => setSearch(e.target.value)}
            onKeyDown={e => { if (e.key === "Enter") e.preventDefault(); }}
            placeholder={compose ? "筛选 Compose 文件" : binary ? "筛选程序文件与工作目录" : "筛选工作目录"} /></label>
          <ManifestTree key={JSON.stringify([name, latest, kind])} entries={entries} search={search} clearSearch={() => setSearch("")} recommended={recommended}
            file={compose ? { label: "Compose 文件", value: program.compose_file, select: selectFile }
              : binary ? { label: "程序文件", value: program.executable, select: selectFile } : undefined}
            workingDir={compose ? undefined : { value: program.working_dir, select: selectDirectory }} />
        </>}
        {compose ? <>
          {ready && !pathsValid && program.compose_file && <p className="project-warning wide">原 Compose 文件已失效，请重新选择。</p>}
          <small className="muted wide">在目标机按所选文件构建和发布整个项目。下方变量优先于同目录的 .env，容器环境由 Compose 文件声明。</small>
        </> : <>
        {!binary && <>
          <label className="field wide">{timer ? "执行命令" : "启动命令"}<input className="mono" required value={program.exec_start}
            placeholder={timer ? "/bin/sh ./job.sh" : "/usr/bin/node app.js"} onChange={e => setProgram({ ...program, exec_start: e.target.value })} /></label>
          <small className="muted wide">使用 systemd 原生 ExecStart 语法。需要 Shell 时请显式调用，例如 /bin/sh ./run.sh。</small>
        </>}
        {ready && !pathsValid && (!binary || program.executable) && <p className="project-warning wide">原程序文件或工作目录已失效，请重新选择。</p>}
        <label className="field">运行用户<input placeholder="默认 root" value={program.run_user ?? ""} onChange={e => setProgram({ ...program, run_user: e.target.value })} /></label>
        {timer ? <>
          <label className="field">定时规则<select value={program.schedule_type}
            onChange={e => setProgram({ ...program, schedule_type: e.target.value as Program["schedule_type"], schedule: "" })}>
            <option value="on_calendar">OnCalendar</option><option value="cron">五段 Cron</option>
          </select></label>
          <label className="field">定时表达式<input required value={program.schedule}
            placeholder={program.schedule_type === "cron" ? "0 8 * * 1-5" : "Mon..Fri 08:00"}
            onChange={e => setProgram({ ...program, schedule: e.target.value })} /></label>
          <small className="muted wide">{program.schedule_type === "cron"
            ? "按分、时、日、月、周填写，用空格分隔。" : "使用目标机的 systemd 日历表达式，部署前在目标机校验。"}</small>
          <label className="wide instance-check"><input type="checkbox" checked={program.persistent}
            onChange={e => setProgram({ ...program, persistent: e.target.checked })} />错过后补跑</label>
        </> : <label className="field">重启策略<select value={program.restart_policy} onChange={e => setProgram({ ...program, restart_policy: e.target.value })}>
          {policies.map(p => <option key={p}>{p}</option>)}
        </select></label>}
        {binary && args.map((arg, i) => <div className="instance-line wide" key={i}>
          <label className="field">参数 {i + 1}<input className="mono" aria-label={"参数 " + (i + 1)} value={arg} onChange={e => setProgram({ ...program, args: args.map((v, j) => i === j ? e.target.value : v) })} /></label>
          <button type="button" className="icon-button" aria-label="删除参数" onClick={() => setProgram({ ...program, args: args.filter((_, j) => i !== j) })}><Icon name="x" /></button>
        </div>)}
        {binary && <button type="button" className="button wide" onClick={() => setProgram({ ...program, args: [...args, ""] })}>添加启动参数</button>}
        </>}
        {env.length > 0 && <h3 className="wide form-section">环境变量</h3>}
        {env.map(([key, value], i) => <div className="instance-line wide" key={i}>
          <label className="field">变量名<input className="mono" required aria-label="变量名" placeholder="APP_ENV" value={key} onChange={e => setEnv(env.map((v, j) => i === j ? [e.target.value, value] : v))} /></label>
          <label className="field">变量值<input type="password" autoComplete="off" aria-label="变量值" placeholder="production" value={value} onChange={e => setEnv(env.map((v, j) => i === j ? [key, e.target.value] : v))} /></label>
          <button type="button" className="icon-button" aria-label="删除变量" onClick={() => setEnv(env.filter((_, j) => j !== i))}><Icon name="x" /></button>
        </div>)}
        <button type="button" className="button wide" onClick={() => setEnv([...env, ["", ""]])}><Icon name="plus" size={15} />添加环境变量</button>
      </fieldset>
    </form>
    {picker && <DraftPicker api={api} template={name} kind={kind} close={() => showPicker(false)}
      select={value => { bind(value); setClearedBinding(false); setConfirmClear(false); showPicker(false); }} />}
    <footer className="instance-footer">
      {notice ? <ErrorNotice error={notice} /> : <p className="muted">保存时核对项目路径，部署后配置生效。</p>}
      <div className="dialog-actions">
        <button type="button" className="button" onClick={closeEditor} disabled={busy}>取消</button>
        <button type="submit" form={formId} className="button primary" disabled={busy || waiting || !valid || pendingName !== undefined || confirmClear}>{item ? "保存配置" : "保存草稿"}</button>
      </div>
    </footer>
  </Dialog>;
}
