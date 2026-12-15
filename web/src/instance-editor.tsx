import { useCallback, useId, useState } from "react";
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
  const initial = binding === undefined ? item?.initial_backup : binding?.initial_backup;
  const disaster = binding?.disaster;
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
  const files = entries.filter(e => e.type === "file").map(e => e.path)
    .sort((a, b) => Number(recommended(b)) - Number(recommended(a)));
  const dirs = [".", ...entries.filter(e => e.type === "directory").map(e => e.path)];
  const pathsValid = compose ? files.includes(program.compose_file ?? "") : dirs.includes(program.working_dir ?? "") && (!binary || files.includes(program.executable ?? ""));
  const valid = ready && (disaster || pathsValid && (compose || binary || !!program.exec_start?.trim()) && (!timer || !!program.schedule?.trim()));
  const visible = (path: string) => path.toLowerCase().includes(search.toLowerCase());
  const selectFile = (path: string) => setProgram(compose ? { compose_file: path } : { ...program, executable: path });
  const selectDirectory = (path: string) => setProgram({ ...program, working_dir: path });
  function reset(value: string) {
    bind(null);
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
    if (!valid || busy || waiting || pendingName !== undefined) return;
    const fields = Object.fromEntries(new FormData(event.currentTarget));
    if (!disaster && new Set(env.map(([key]) => key)).size !== env.length) return setError(new Error("环境变量名不能重复。"));
    const changes: Record<string, unknown> = {
      ...fields, ...(selected?.template_id ? { template_id: selected.template_id } : { template_name: name }),
      ...(disaster ? { config_source: "disaster" } : { spec_json: program, env_json: Object.fromEntries(env) }),
      ...(binding && { initial_backup: binding.initial_backup }),
      ...(binding === null && item?.initial_backup && { clear_initial_backup: true }),
    };
    if (item) {
      for (const key of Object.keys(changes) as (keyof ProjectWorkload)[]) {
        // Changing templates requires a fresh spec and clears omitted variables.
        if (name !== (item.template_id ?? item.template_name) && (key === "spec_json" || key === "env_json")) continue;
        if (JSON.stringify(changes[key]) === JSON.stringify(item[key])) delete changes[key];
      }
      if (!Object.keys(changes).length) return close();
    } else changes.type = kind;
    setBusy(true); setError(undefined);
    try {
      const { data } = await api<ProjectWorkload>(item ? "/workloads/" + encodeURIComponent(item.id) : "/workloads", {
        method: item ? "PATCH" : "POST", ...jsonBody(changes),
      });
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
  return <Dialog title={item ? "编辑" + kinds[kind] : "新建工作负载"} busy={busy} close={close}>
    <form id={formId} onSubmit={submit} className="dialog-body instance-form">
      <fieldset disabled={busy || waiting}>
        <label className="field wide">工作负载类型<select disabled={!!item} value={kind} onChange={event => {
          const next = event.target.value as Kind;
          bind(null); setKind(next); setProgram(defaults(next)); setError(undefined); setSearch("");
        }}>
          {Object.entries(kinds).map(([value, title]) => <option key={value} value={value}>{title}</option>)}
        </select></label>
        <label className="field">服务器<select name="server_id" disabled={!!item} value={item?.server_id} onChange={item ? () => {} : undefined} required>
          <option value="">选择目标服务器</option>
          {servers.data?.map(s => <option key={s.id} value={s.id} disabled={s.deletion?.status === "running"}>{s.name}{s.deletion?.status === "running" ? "（删除中）" : ""}</option>)}
        </select></label>
        <label className="field">实例标识<input name="slug" required disabled={!!item} defaultValue={item?.slug} placeholder="例如 web-api" /></label>
        <label className="field">显示名称<input name="name" required defaultValue={item?.name} /></label>
        <label className="field">部署后状态<select key={kind} name="desired_state" defaultValue={item?.desired_state ?? (timer ? "enabled" : "running")}>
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
          <p>{initial ? "备份 " + initial.backup_id + " · 恢复到版本 " + initial.target_version + " · " + initial.restore_profile_id : "不导入备份"}</p>
          {disaster && <p className="project-warning">将使用完整灾备包内的运行配置和环境变量，请确认目标环境可用。</p>}
          <div className="resources-actions">
            <button type="button" className="button" onClick={() => showPicker(true)}>{initial ? "更换备份" : "选择备份"}</button>
            {initial && <button type="button" className="button" onClick={() => bind(null)}>清除绑定</button>}
          </div>
        </div>}
        {projects.data?.length === 0 && <a href="#/project-templates" className="resources-link wide">先上传项目模板</a>}
        {!disaster && <>
        {entries.length > 0 && <>
          <label className="field wide">搜索相对路径<input type="search" value={search} onChange={e => setSearch(e.target.value)}
            onKeyDown={e => { if (e.key === "Enter") e.preventDefault(); }}
            placeholder={compose ? "筛选 Compose 文件" : binary ? "筛选程序文件与工作目录" : "筛选工作目录"} /></label>
          <ManifestTree key={JSON.stringify([name, latest, kind])} files={files} directories={dirs} search={search} recommended={recommended}
            file={compose ? { label: "选择 Compose 文件", value: program.compose_file, select: selectFile }
              : binary ? { label: "选择程序文件", value: program.executable, select: selectFile } : undefined}
            workingDir={compose ? undefined : { value: program.working_dir, select: selectDirectory }} />
        </>}
        {compose ? <>
          <label className="field wide">Compose 文件<select required value={program.compose_file} onChange={e => selectFile(e.target.value)}>
            <option value="">选择文件</option>
            {files.filter(f => f === program.compose_file || visible(f)).map(f => <option key={f}>{f}</option>)}
          </select></label>
          {ready && !pathsValid && program.compose_file && <p className="project-warning wide">原 Compose 文件已失效，请重新选择。</p>}
          <small className="muted wide">在目标机按所选文件构建和发布整个项目。下方变量优先于同目录的 .env，容器环境由 Compose 文件声明。</small>
        </> : <>
        {!binary && <>
          <label className="field wide">{timer ? "执行命令" : "启动命令"}<input className="mono" required value={program.exec_start}
            placeholder={timer ? "/bin/sh ./job.sh" : "/usr/bin/node app.js"} onChange={e => setProgram({ ...program, exec_start: e.target.value })} /></label>
          <small className="muted wide">使用 systemd 原生 ExecStart 语法。需要 Shell 时请显式调用，例如 /bin/sh ./run.sh。</small>
        </>}
        {binary && <label className="field">程序文件<select required value={program.executable} onChange={e => selectFile(e.target.value)}>
          <option value="">选择文件</option>{files.filter(f => f === program.executable || visible(f)).map(f => <option key={f}>{f}</option>)}
        </select></label>}
        <label className="field">工作目录<select value={program.working_dir} onChange={e => selectDirectory(e.target.value)}>
          {dirs.filter(d => d === "." || d === program.working_dir || visible(d)).map(d => <option key={d}>{d}</option>)}
        </select></label>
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
        </>}
      </fieldset>
    </form>
    {picker && <DraftPicker api={api} template={name} kind={kind} close={() => showPicker(false)}
      select={value => { bind(value); showPicker(false); }} />}
    <footer className="instance-footer">
      {notice ? <ErrorNotice error={notice} /> : <p className="muted">保存时核对项目路径，部署后配置生效。</p>}
      <div className="dialog-actions">
        <button type="button" className="button" onClick={close} disabled={busy}>取消</button>
        <button type="submit" form={formId} className="button primary" disabled={busy || waiting || !valid || pendingName !== undefined}>{item ? "保存配置" : "保存草稿"}</button>
      </div>
    </footer>
  </Dialog>;
}
