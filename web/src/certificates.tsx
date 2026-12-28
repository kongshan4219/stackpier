import { useNotify } from "./notifications";
import { useState } from "react";
import { Pagination } from "./backup-common";
import {
  label, Problem, route, running, State, useWrite, VersionFacts, type Certificate, type Props, type Settings, type Version,
} from "./certificate-common";
import { CertificateEditor, type Change } from "./certificate-editor";
import { Identities } from "./certificate-identities";
import { CheckSettings, RunDetail, Runs } from "./certificate-runs";
import { CertificateSyncSection } from "./certificate-sync";
import { ResourceTable, useResource } from "./resources";
import { Empty, ErrorNotice, FilterToggle, formatDate, Icon, SearchField } from "./ui";
import "./certificates.css";

const tabs = { list: "证书", accounts: "ACME 账户", runs: "执行记录", credentials: "Cloudflare 凭据", settings: "检查设置" };
const validity = ["valid", "expiring", "expired", "invalid", "not_yet_valid", "unpublished"];
const pollCert = (c: Certificate) => !!c.last_run && running(c.last_run);
const pollList = (items: Certificate[]) => items.some(pollCert);
function remaining(date: string | null) {
  if (!date) return "—";
  const days = (Date.parse(date) - Date.now()) / 86400000;
  return days <= 0 ? "已过期" : days < 1 ? "不足 1 天" : "剩余 " + Math.floor(days) + " 天";
}

function List(props: Props) {
  const { api, refresh, readOnly } = props;
  const [filter, set] = useState({ q: "", validity: "", source: "", attention: false });
  const [page, select] = useState(0);
  const [change, edit] = useState<Change>();
  const settings = useResource<Settings>(api, "/certificate-settings", refresh);
  const params = new URLSearchParams({ limit: "20", offset: String(page * 20) });
  for (const field of ["q", "validity", "source"] as const) if (filter[field]) params.set(field, filter[field]);
  if (filter.attention) params.set("needs_attention", "true");
  const query = useResource<Certificate[]>(api, "/certificates?" + params, refresh, pollList);
  const summary = query.result?.meta?.summary;
  const canPublish = !readOnly && settings.result?.data.publish_supported && !settings.error;
  function update(part: Partial<typeof filter>) { set({ ...filter, ...part }); select(0); }
  return <>
    <header className="resources-toolbar">
      <div><h2>证书</h2><p className="muted">管理机发布当前版本，各服务自行复制并生效。</p></div>
      <div className="resources-actions">
        <button className="button" disabled={!canPublish} onClick={() => edit({ kind: "import" })}><Icon name="upload" size={15} />导入证书</button>
        <button className="button primary" disabled={!canPublish} onClick={() => edit({ kind: "issue" })}><Icon name="plus" size={15} />申请证书</button>
      </div>
    </header>
    <ErrorNotice error={settings.error?.cause} />
    {settings.result && !settings.result.data.publish_supported && <p className="project-warning">{label(settings.result.data.reason)}</p>}
    {summary && <dl className="panel backup-stats certificate-summary">
      <div><dt>证书总数</dt><dd>{summary.total}</dd></div>
      <div><dt>即将到期</dt><dd>{summary.expiring}</dd></div>
      <div><dt>已过期</dt><dd>{summary.expired}</dd></div>
      <div><dt>需处理</dt><dd>{summary.needs_attention}</dd></div>
    </dl>}
    <div className="list-filters">
      <SearchField value={filter.q} label="搜索证书" placeholder="名称或域名" onChange={q => update({ q })} />
      <select aria-label="来源" value={filter.source} onChange={e => update({ source: e.target.value })}>
        <option value="">全部来源</option><option value="acme">ACME</option><option value="import">手动导入</option>
      </select>
      <select aria-label="有效状态" value={filter.validity} onChange={e => update({ validity: e.target.value })}>
        <option value="">全部状态</option>{validity.map(s => <option key={s} value={s}>{label(s)}</option>)}
      </select>
      <FilterToggle label="仅需处理" active={filter.attention} onChange={attention => update({ attention })} />
    </div>
    <ErrorNotice error={query.error?.cause} />
    {query.pending && <p role="status">正在读取证书…</p>}
    {!!query.result?.data.length && <ResourceTable label="证书列表" columns={["名称 / 域名", "来源", "有效期", "自动续签", "目录", "DNS 清理", "最近执行"]}>
      {query.result.data.map(c => <tr key={c.id}>
        <td><a className="resources-link" href={route("list", c.id)}>{c.name}</a>
          <small>{[c.primary_domain, ...c.additional_domains ?? []].join("、")}</small>
          {c.needs_attention && <span className="resources-error-text">{c.reason ? label(c.reason) : "需处理"}</span>}</td>
        <td>{label(c.source)}</td>
        <td><State value={c.validity} /><small>{remaining(c.not_after)}</small></td>
        <td><State value={c.renewal_state} /></td><td><State value={c.directory_state} /></td><td><State value={c.cleanup_state} /></td>
        <td>{c.last_run_id ? <a href={route("runs", c.last_run_id)}>{c.last_run ? <State value={c.last_run.status} /> : "查看执行"}</a> : "—"}</td>
      </tr>)}
    </ResourceTable>}
    {!query.error && query.result?.data.length === 0 && (Object.values(filter).some(Boolean)
      ? <Empty title="没有匹配的证书"><button className="button" onClick={() => update({ q: "", source: "", validity: "", attention: false })}>清除筛选</button></Empty>
      : <Empty title="暂无证书" description="可导入已有 PEM 材料，或选择 ACME 账户和 Cloudflare 凭据申请证书。" />)}
    <Pagination page={page} total={query.result?.meta?.total} select={select} />
    {change && <CertificateEditor {...props} {...change} saved={query.reload} close={() => edit(undefined)} />}
  </>;
}

const pathNames = { directory: "发布目录", fullchain: "完整证书链", private_key: "私钥路径", cert: "叶证书", chain: "中间证书链" };
function Paths({ cert }: { cert: Certificate }) {
  const notify = useNotify();
  async function copy(path: string) {
    try { await navigator.clipboard.writeText(path); notify({ title: "已复制路径", tone: "green" }); }
    catch { notify({ title: "复制失败", detail: "浏览器无法写入剪贴板，请选中路径后手动复制。", tone: "red" }); }
  }
  return <section className="panel resources-panel">
    <header className="resources-toolbar"><h2>文件路径</h2><State value={cert.directory_state} /></header>
    <p className="muted">请从同一目录复制完整链和私钥，核对配对后再替换服务副本。首次发布前这些文件尚不可用。</p>
    <dl className="backup-scope">
      {(Object.keys(pathNames) as (keyof typeof pathNames)[]).map(key => <div key={key}>
        <dt>{pathNames[key]}</dt><dd className="certificate-path"><code>{cert.paths[key]}</code>
          <button aria-label={"复制" + pathNames[key]} className="icon-button" onClick={() => void copy(cert.paths[key])}><Icon name="copy" size={16} /></button>
        </dd>
      </div>)}
    </dl>
  </section>;
}

function History({ props, c, edit }: { props: Props; c: Certificate; edit: (v: Change) => void }) {
  const [page, select] = useState(0);
  const path = "/certificates/" + encodeURIComponent(c.id) + "/versions";
  const query = useResource<Version[]>(props.api, path + "?limit=20&offset=" + page * 20, props.refresh);
  const [downloading, setBusy] = useState(false);
  const [error, setError] = useState<unknown>();
  async function download(v: Version) {
    setBusy(true); setError(undefined);
    try {
      const { data } = await props.api<Response>(path + "/" + encodeURIComponent(v.id) + "/fullchain", { headers: { Accept: "application/x-pem-file" } });
      const anchor = document.createElement("a");
      anchor.href = URL.createObjectURL(await data.blob());
      anchor.download = "fullchain.pem";
      anchor.click();
      setTimeout(() => URL.revokeObjectURL(anchor.href), 1000);
    } catch (e) { setError(e); }
    finally { setBusy(false); }
  }
  return <section className="panel resources-panel">
    <header className="resources-toolbar"><h2>历史版本</h2><span className="muted">保留最近三版及受保护版本</span></header>
    <ErrorNotice error={query.error?.cause ?? error} />
    {query.pending && <p role="status">正在读取版本…</p>}
    {query.result?.data.length === 0 && <p>尚无可用版本</p>}
    {query.result?.data.map(v => <article key={v.id} className="backup-store">
      <div className="resources-toolbar">
        <h3>V{v.number} · {label(v.source)} {v.id === c.current_version_id && "· 当前"}</h3>
        <small>{formatDate(v.created_at)}</small>
      </div>
      <VersionFacts version={v} />
      <div className="resources-actions">
        <button className="button" disabled={downloading} onClick={() => void download(v)}><Icon name="download" size={15} />下载公开链</button>
        <button className="button" disabled={props.readOnly || !v.can_restore || c.current_version_id === v.id}
          onClick={() => edit({ kind: "restore", version: v.id })}>恢复版本</button>
        <button className="button danger" disabled={props.readOnly || !!v.protected_reasons?.length}
          onClick={() => edit({ kind: "delete_version", version: v.id })}>清理版本</button>
        {!!v.protected_reasons?.length && <small className="muted">保护原因　{v.protected_reasons.map(label).join("、")}</small>}
      </div>
    </article>)}
    <Pagination page={page} total={query.result?.meta?.total} select={select} />
  </section>;
}

function Detail(props: Props) {
  const { api, refresh, readOnly, selectedId } = props;
  const path = "/certificates/" + encodeURIComponent(selectedId!);
  const query = useResource<Certificate>(api, path, refresh, pollCert);
  const c = query.result?.data;
  const [change, edit] = useState<Change>();
  const write = useWrite(api);
  const blocked = readOnly || !!query.error || write.busy || !!c && pollCert(c);
  return <>
    <a className="resources-back" href={route("list")}><Icon name="arrow-left" size={16} />返回证书列表</a>
    <ErrorNotice error={query.error?.cause} />
    <Problem error={write.error} />
    {query.pending && <p role="status">正在核实证书和目录…</p>}
    {c && <>
      <section className="panel resources-panel">
        <header className="resources-toolbar">
          <div className="resources-actions"><h2>{c.name}</h2><State value={c.validity} /><span>{remaining(c.not_after)}</span></div>
          <div className="resources-actions">
            <button className="button" disabled={blocked} onClick={() => void write.submit(path + "/check", { revision: c.revision },
              r => { if (r.run_id) location.hash = route("runs", r.run_id); })}>{write.pending ? "查询原请求" : "立即检查"}</button>
            <button className="button" disabled={blocked} onClick={() => edit({ kind: "import" })}>导入新版本</button>
            {c.source === "acme" && <button className="button primary" disabled={blocked} onClick={() => edit({ kind: "renew" })}>强制续签</button>}
          </div>
        </header>
        {c.reason && <p className="project-warning">{label(c.reason)}</p>}
        <dl className="backup-stats">
          <div><dt>管理方式</dt><dd>{label(c.source)}</dd></div>
          <div><dt>自动续签</dt><dd><State value={c.renewal_state} /></dd></div>
          <div><dt>DNS 清理</dt><dd><State value={c.cleanup_state} /></dd></div>
          <div><dt>下次检查</dt><dd>{formatDate(c.next_check_at)}</dd></div>
          <div><dt>续签窗口起点</dt><dd>{formatDate(c.renew_at)}</dd></div>
        </dl>
        {c.current_version && <><h3>当前版本 V{c.current_version.number}</h3><VersionFacts version={c.current_version} /></>}
        <div className="resources-actions">
          {c.last_run_id && <a href={route("runs", c.last_run_id)}>最近执行 {c.last_run && <State value={c.last_run.status} />}</a>}
          <a href={route("history", c.id)}>全部执行记录</a>
        </div>
      </section>
      <section className="panel resources-panel">
        <header className="resources-toolbar">
          <h2>下次申请配置</h2>
          <div className="resources-actions">
            {c.source === "acme" && <button className="button" disabled={blocked}
              onClick={() => edit({ kind: c.auto_renew ? "pause" : "resume" })}>{c.auto_renew ? "暂停自动续签" : "开启自动续签"}</button>}
            <button className="button" disabled={blocked} onClick={() => edit({ kind: "configure" })}>{c.source === "import" ? "转为 ACME 管理" : "修改配置"}</button>
          </div>
        </header>
        <dl className="backup-scope">
          <div><dt>期望域名</dt><dd>{[c.primary_domain, ...c.additional_domains ?? []].join("、")}</dd></div>
          <div><dt>算法</dt><dd>{label(c.key_algorithm)}</dd></div>
          {c.account_id && <div><dt>账户 ID</dt><dd>{c.account_id}</dd></div>}
          {c.source === "acme" && <div><dt>提前天数</dt><dd>{c.renew_before_days} 天</dd></div>}
          {c.dns_bindings?.map(b => <div key={b.zone_id}><dt>{b.zone_name}</dt>
            <dd>{b.domains?.join("、")}<br />凭据 ID　{b.credential_id}</dd></div>)}
        </dl>
      </section>
      <Paths cert={c} />
      <CertificateSyncSection props={props} cert={c} />
      <History key={c.current_version_id} props={props} c={c} edit={edit} />
      <div className="resources-toolbar"><p className="muted">暂停会保留证书。彻底删除会移除当前目录及所有历史材料。</p>
        <button className="button danger" disabled={blocked} onClick={() => edit({ kind: "delete" })}>彻底删除</button>
      </div>
      {change && <CertificateEditor {...props} {...change} cert={c} close={() => edit(undefined)} saved={query.reload} />}
    </>}
  </>;
}

export function CertificatesPage(props: Props) {
  const [tab = "list", id] = props.selectedId?.split(":") ?? [];
  const child = { ...props, selectedId: id };
  return <div className="resources-page backup-page certificate-page">
    <nav className="backup-tabs" aria-label="证书管理页面">
      {Object.entries(tabs).map(([key, name]) => <a key={key} href={route(key)}
        aria-current={key === (tab === "history" ? "runs" : tab) ? "page" : undefined}>{name}</a>)}
    </nav>
    {tab === "accounts" || tab === "credentials" ? <Identities key={tab} {...child} account={tab === "accounts"} />
      : tab === "settings" ? <CheckSettings {...child} />
      : tab === "runs" && id ? <RunDetail {...child} />
      : tab === "runs" || tab === "history" ? <Runs {...child} />
      : id ? <Detail {...child} /> : <List {...child} />}
  </div>;
}
