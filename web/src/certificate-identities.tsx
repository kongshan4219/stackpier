import { useState } from "react";
import { Dialog } from "./projects";
import { ResourceTable, useResource } from "./resources";
import { Badge, Empty, ErrorNotice, formatDate, Icon } from "./ui";
import {
  accountsPath, credentialsPath, label, Problem, route, running, secureInput, secureWarning, State, useWrite,
  type Account, type Credential, type Props, type Receipt, type Run, type Zone,
} from "./certificate-common";

type EditorProps = Props & {
  account: boolean;
  item?: Account | Credential;
  close: () => void;
  done: (result: Receipt) => void;
  remove?: boolean;
  nested?: boolean;
};

function WaitAccount({ api, refresh, result, done }: Props & { result: Receipt; done: EditorProps["done"] }) {
  const query = useResource<Run>(api, "/certificate-runs/" + encodeURIComponent(result.run_id!), refresh, running);
  const r = query.result?.data;
  return <>
    <div className="dialog-body">
      <ErrorNotice error={query.error?.cause} />
      <p>账户申请已受理。可在执行记录中查看注册进度。</p>
      {r && <div><Badge value={r.status} /> {r.reason && label(r.reason)}</div>}
      {r && !running(r) && r.status !== "succeeded" && <a href={route("runs", r.id)}>查看执行详情</a>}
    </div>
    <footer className="dialog-actions">
      <button className="button" onClick={query.reload}>刷新进度</button>
      <button className="button primary" disabled={r?.status !== "succeeded"} onClick={() => done(result)}>返回申请并选用</button>
    </footer>
  </>;
}

function Terms({ api, refresh, environment, accept }: Props & { environment: string; accept: (url: string) => void }) {
  const query = useResource<{ terms_url: string }>(api, accountsPath + "/terms?environment=" + environment, refresh);
  const url = query.result?.data.terms_url;
  return <>
    {query.pending && <p role="status">正在读取条款…</p>}
    <Problem error={query.error?.cause} />
    {query.error && <button type="button" className="button" onClick={query.reload}>重试读取</button>}
    {url?.startsWith("https://") && <>
      <a target="_blank" rel="noopener noreferrer" href={url}>查看 Let's Encrypt 服务条款 <Icon name="external-link" size={14} /></a>
      <label><input type="checkbox" required onChange={e => accept(e.target.checked ? url : "")} /> 我已阅读并同意服务条款</label>
    </>}
  </>;
}

function References({ api, refresh, account, item }: EditorProps & { item: Account | Credential }) {
  const query = useResource<Account | Credential>(api, (account ? accountsPath : credentialsPath) + "/" + item.id, refresh);
  const refs = query.result?.data.references;
  return <div className="backup-stack">
    <strong>引用的证书</strong>
    <ErrorNotice error={query.error?.cause} />
    {refs?.length === 0 && <span className="muted">暂无引用</span>}
    {refs?.map(c => <a key={c.id} href={route("list", c.id)}>{c.name}</a>)}
  </div>;
}

export function IdentityEditor(props: EditorProps) {
  const { api, refresh, account, item, close, done, remove, nested } = props;
  const existing = item && "email" in item ? item : undefined;
  const credential = item && "note" in item ? item : undefined;
  const [name, setName] = useState(item?.name ?? "");
  const [email, setEmail] = useState(existing?.email ?? "");
  const [enabled, setEnabled] = useState(credential ? credential.enabled : existing?.status !== "disabled");
  const [note, setNote] = useState(credential?.note ?? "");
  const [token, setToken] = useState("");
  const [environment, setEnvironment] = useState("production");
  const [terms, accept] = useState("");
  const [submitted, setSubmitted] = useState<Receipt>();
  const write = useWrite(api);
  const target = account ? "账户" : "凭据";
  const title = remove ? "删除" + target : item ? "编辑" + target : account ? "注册账户" : "新增凭据";
  const path = (account ? accountsPath : credentialsPath) + (item ? "/" + item.id : "");
  function save() {
    if (!remove && !account && (!item || token) && !secureInput()) return write.setError(new Error(secureWarning));
    if (remove && item) return write.submit(path + "?revision=" + item.revision, undefined, done, "DELETE");
    const body = account
      ? { name, email, ...(item ? { enabled, revision: item.revision } : { environment, terms_url: terms }) }
      : { name, enabled, note, api_token: token || undefined, revision: item?.revision };
    setToken("");
    void write.submit(path, body, result => {
      if (nested && account && result.run_id) setSubmitted(result);
      else done(result);
    }, item ? "PATCH" : "POST");
  }
  return <Dialog title={title} close={close} busy={write.busy}>
    {submitted ? <WaitAccount {...props} result={submitted} /> : <>
      <form id="certificate-identity" className="dialog-body backup-stack" autoComplete="off"
        onSubmit={event => { event.preventDefault(); event.stopPropagation(); save(); }}>
        {remove ? <p>将删除本地{target}「{item?.name}」。有证书引用或未决操作时无法删除。</p> :
          <fieldset disabled={write.busy || !!write.pending} className="backup-stack">
            <label className="field">{target}名称<input required value={name} onChange={e => setName(e.target.value)} /></label>
            {account ? <>
              <label className="field">邮箱<input type="email" required value={email} onChange={e => setEmail(e.target.value)} /></label>
              {existing ? <p>{label(existing.environment)} · 已于 {formatDate(existing.terms_accepted_at)} 确认 <a href={existing.terms_url} target="_blank" rel="noopener noreferrer">服务条款</a></p> : <>
                <label className="field">CA 环境<select value={environment} onChange={e => { setEnvironment(e.target.value); accept(""); }}>
                  <option value="production">正式环境</option><option value="staging">测试环境（仅隔离实例）</option>
                </select></label>
                <Terms key={environment} api={api} refresh={refresh} environment={environment} accept={accept} />
              </>}
            </> : <>
              {!secureInput() && <p role="alert" className="project-warning">{secureWarning}</p>}
              <label className="field">API Token<input disabled={!secureInput()} type="password" required={!item} autoComplete="new-password"
                value={token} onChange={e => setToken(e.target.value)} /></label>
              <p className="muted">{item && "留空保留原 Token。轮换时会核对已绑定的 Zone。"}请仅授予所需 Zone 读取及 DNS 记录读写权限。</p>
              <label className="field">备注<input value={note} onChange={e => setNote(e.target.value)} /></label>
            </>}
            {(!account || item) && <label><input type="checkbox" checked={enabled} onChange={e => setEnabled(e.target.checked)} /> 启用{target}</label>}
            {!enabled && !!item?.reference_count && <p className="project-warning">停用将影响 {item.reference_count} 张证书的签发和自动续签。</p>}
          </fieldset>}
        {item && <References {...props} item={item} />}
        <Problem error={write.error} />
      </form>
      <footer className="dialog-actions">
        <button className="button" disabled={write.busy} onClick={close}>取消</button>
        <button className={"button " + (remove ? "danger" : "primary")} form="certificate-identity"
          disabled={write.busy || (!account && !item && !secureInput()) || (remove ? !!item?.reference_count : account && !item && !terms)}>
          {write.pending ? "查询原请求" : remove ? "确认删除" + target : account && !item ? "确认注册" : "保存" + target}
        </button>
      </footer>
    </>}
  </Dialog>;
}

function Zones({ api, refresh, id, close }: Props & { id: string; close: () => void }) {
  const query = useResource<Zone[]>(api, credentialsPath + "/" + id + "/zones", refresh);
  return <Dialog title="可见 Zone" close={close} busy={false}>
    <div className="dialog-body">
      <p>能读取 Zone 不能证明 DNS 写入权限。预检不会创建测试记录。</p>
      <Problem error={query.error?.cause} />
      {query.pending && <p role="status">正在查询…</p>}
      {query.result?.data.length === 0 && <p>没有可见 Zone</p>}
      {query.result?.data.map(z => <div key={z.id}><strong>{z.name}</strong> <State value={z.status} /><p><code>{z.id}</code></p></div>)}
    </div>
    <footer className="dialog-actions"><button className="button" onClick={close}>返回</button></footer>
  </Dialog>;
}
const pendingAccount = (items: (Account | Credential)[]) => items.some(i => "status" in i && ["pending", "updating"].includes(i.status));

export function Identities(props: Props & { account: boolean }) {
  const { api, refresh, readOnly, account } = props;
  const query = useResource<(Account | Credential)[]>(api, account ? accountsPath : credentialsPath, refresh, pendingAccount);
  const [editor, edit] = useState<{ item?: Account | Credential; remove?: boolean }>();
  const [zone, showZone] = useState("");
  const write = useWrite(api);
  function done(result: Receipt) {
    edit(undefined);
    if (result.run_id) location.hash = route("runs", result.run_id);
    else query.reload();
  }
  const title = account ? "ACME 账户" : "Cloudflare 凭据";
  return <>
    <header className="resources-toolbar"><h2>{title}</h2>
      <button className="button primary" disabled={readOnly} onClick={() => edit({})}><Icon name="plus" size={16} />{account ? "注册账户" : "新增凭据"}</button>
    </header>
    <ErrorNotice error={query.error?.cause} />
    <Problem error={write.error} />
    {query.pending && <p role="status">正在读取…</p>}
    {!!query.result?.data.length && <ResourceTable label={title} columns={["名称", account ? "邮箱" : "验证结果", account ? "条款确认时间" : "最近验证", "引用数", "操作"]}>
      {query.result.data.map(item => <tr key={item.id}>
        <td><strong>{item.name}</strong><small>{"email" in item ? label(item.environment) : item.note}</small></td>
        {"email" in item ? <>
          <td>{item.email} <State value={item.status} /></td><td>{formatDate(item.terms_accepted_at)}</td>
        </> : <>
          <td><Badge value={item.enabled ? "enabled" : "disabled"} />
            <small>{item.valid ? "Token 有效" : item.verified_at ? "Token 无效" : "尚未验证"} · {item.visible ? "Zone 可见" : "可见性未确认"}</small>
            <small>{item.writable ? "已确认写入" : "写权限未确认"}</small></td>
          <td>{formatDate(item.verified_at)}</td>
        </>}
        <td>{item.reference_count}</td>
        <td><div className="resources-actions">
          {"enabled" in item && <>
            <button className="button" disabled={!item.enabled || readOnly || write.busy}
              onClick={() => void write.submit(credentialsPath + "/" + item.id + "/verify", { revision: item.revision }, done)}>
              {write.pending ? "查询原请求" : "验证凭据"}
            </button>
            <button className="button" disabled={!item.enabled || readOnly} onClick={() => showZone(item.id)}>查看 Zone</button>
          </>}
          <button className="button" disabled={readOnly} onClick={() => edit({ item })}>编辑</button>
          <button className="button danger" disabled={readOnly} onClick={() => edit({ item, remove: true })}>删除</button>
        </div></td>
      </tr>)}
    </ResourceTable>}
    {!query.error && query.result?.data.length === 0 && <Empty title={"暂无" + title}
      description={account ? "注册 Let's Encrypt 账户后即可申请证书。" : "登记 API Token 后可核对 Zone 并用于 DNS 验证。"} />}
    {zone && <Zones {...props} id={zone} close={() => showZone("")} />}
    {editor && <IdentityEditor {...props} {...editor} close={() => edit(undefined)} done={done} />}
  </>;
}
