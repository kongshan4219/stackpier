import { createPortal } from "react-dom";
import { useState } from "react";
import { jsonBody } from "./api";
import { Dialog } from "./projects";
import { useResource } from "./resources";
import { formatDate, Icon } from "./ui";
import {
  accountsPath, credentialsPath, label, Problem, route, secureInput, secureWarning, useWrite, VersionFacts,
  type Account, type Certificate, type Credential, type Preview, type Props, type Receipt, type Zone,
} from "./certificate-common";
import { IdentityEditor } from "./certificate-identities";

const actions = {
  issue: ["申请证书", "申请"], import: ["导入证书", "导入"], configure: ["修改配置", "保存配置"],
  renew: ["强制续签", "续签"], restore: ["恢复版本", "恢复"], delete: ["彻底删除", "彻底删除"],
  delete_version: ["清理版本", "清理版本"], pause: ["暂停自动续签", "暂停"], resume: ["开启自动续签", "开启"],
};
export type Change = { kind: keyof typeof actions; version?: string };
type EditorProps = Props & Change & { cert?: Certificate; close: () => void; saved: () => void };
type Choice = { zone_id: string; credential_id: string };

function Review({ preview: p, kind }: { preview: Preview; kind: Change["kind"] }) {
  const s = p.scope;
  return <>
    <div className="resources-actions"><h3>{s.name}</h3><span className="muted">{label(s.source)}</span></div>
    <dl className="backup-scope">
      <div><dt>发布目录</dt><dd><code>{s.paths.directory}</code></dd></div>
      <div><dt>期望域名</dt><dd>{[s.primary_domain, ...s.additional_domains ?? []].join("、")}</dd></div>
      {s.environment && <div><dt>ACME 账户</dt><dd>{label(s.environment)} · {s.account_id}</dd></div>}
      {s.source === "acme" && <>
        <div><dt>密钥算法</dt><dd>{label(s.key_algorithm)}</dd></div>
        <div><dt>自动续签</dt><dd>{s.auto_renew && kind !== "restore" ? "提前 " + s.renew_before_days + " 天" : "暂停"}</dd></div>
      </>}
    </dl>
    {s.environment && s.dns_bindings?.map(b => <section className="project-progress" key={b.zone_id}>
      <strong>{b.zone_name} · Zone 已核实</strong>
      <p>{b.domains.join("、")}</p><small>凭据 ID　{b.credential_id}</small>
    </section>)}
    {s.current_version && <><h3>当前版本 V{s.current_version.number}</h3><VersionFacts version={s.current_version} /></>}
    {s.candidate && <><h3>{kind === "delete_version" ? "待清理版本" : "候选版本"} {s.candidate.number ? "V" + s.candidate.number : ""}</h3>
      <VersionFacts version={s.candidate} /></>}
    {kind === "delete" && <>
      <p>将移除当前目录、历史版本和本机私有材料，不会吊销证书或删除共用凭据。</p>
      <p>全部版本　{s.versions?.map(v => "V" + v.number).join("、") || "无"} · {s.pending_materials ? "存在未决材料" : "无未决材料"}</p>
    </>}
    {kind === "configure" && <p>修改配置不会立即替换当前文件。</p>}
    {kind === "renew" && <p>本次操作跳过时间窗口，保留自动续签开关。</p>}
    {p.warnings?.map(w => <p className="project-warning" key={w}>{label(w)}</p>)}
    {p.blockers?.map(w => <p role="alert" className="resources-error-text" key={w}>{label(w)}</p>)}
    {p.confirm_token && <small className="muted">请在 {formatDate(p.expires_at)} 前确认</small>}
  </>;
}

function DNSChoice({ api, refresh, credentials, choice, index, change, remove }: Props & {
  credentials: Credential[]; choice: Choice; index: number; change: (v: Choice) => void; remove: () => void;
}) {
  const zones = useResource<Zone[]>(api, credentialsPath + "/" + choice.credential_id + "/zones", refresh);
  return <div className="backup-stack project-progress">
    <div className="backup-grid">
      <label className="field">指定凭据 {index + 1}
        <select value={choice.credential_id} onChange={e => change({ credential_id: e.target.value, zone_id: "" })}>
          {credentials.map(c => <option key={c.id} value={c.id}>{c.name}</option>)}
        </select>
      </label>
      <label className="field">Zone {index + 1}
        <select required value={choice.zone_id} onChange={e => change({ ...choice, zone_id: e.target.value })}>
          <option value="">{zones.pending ? "正在读取…" : "选择 Zone"}</option>
          {zones.result?.data.map(z => <option key={z.id} value={z.id} disabled={z.status !== "active"}>{z.name}</option>)}
        </select>
      </label>
    </div>
    <Problem error={zones.error?.cause} />
    <button type="button" className="button" onClick={remove}>移除指定凭据</button>
  </div>;
}

function IssuerFields({ props, account, setAccount, credential, setCredential, choices, setChoices }: {
  props: EditorProps; account: string; setAccount: (s: string) => void; credential: string; setCredential: (s: string) => void;
  choices: Choice[]; setChoices: (items: Choice[]) => void;
}) {
  const { api, refresh } = props;
  const accounts = useResource<Account[]>(api, accountsPath, refresh);
  const tokens = useResource<Credential[]>(api, credentialsPath, refresh);
  const available = tokens.result?.data.filter(c => c.enabled) ?? [];
  const [creating, create] = useState<"account" | "credential">();
  function selectCreated(result: Receipt) {
    const id = result.resource_id ?? result.id ?? "";
    if (creating === "account") { accounts.reload(); setAccount(id); }
    else { tokens.reload(); setCredential(id); }
    create(undefined);
  }
  return <>
    <div className="certificate-select">
      <label className="field">ACME 账户<select value={account} required onChange={e => setAccount(e.target.value)}>
        <option value="">请选择账户</option>
        {accounts.result?.data.map(a => <option key={a.id} value={a.id} disabled={a.status !== "active"}>{a.name} · {label(a.environment)}</option>)}
      </select></label>
      <button type="button" className="button" onClick={() => create("account")}>注册账户</button>
    </div>
    <Problem error={accounts.error?.cause} />
    <div className="certificate-select">
      <label className="field">默认凭据<select value={credential} required onChange={e => setCredential(e.target.value)}>
        <option value="">请选择 Cloudflare 凭据</option>
        {available.map(c => <option key={c.id} value={c.id}>{c.name}</option>)}
      </select></label>
      <button type="button" className="button" onClick={() => create("credential")}>新增凭据</button>
    </div>
    <Problem error={tokens.error?.cause} />
    <p className="muted">默认凭据用于未单独指定的 Zone。预览会核对每个域名的权威区。</p>
    {choices.map((choice, i) => <DNSChoice {...props} key={i} index={i} credentials={available} choice={choice}
      change={next => setChoices(choices.map((b, n) => n === i ? next : b))}
      remove={() => setChoices(choices.filter((_, n) => n !== i))} />)}
    <button type="button" className="button" disabled={!available.length}
      onClick={() => setChoices([...choices, { credential_id: available.find(c => c.id !== credential)?.id ?? available[0].id, zone_id: "" }])}>
      <Icon name="plus" size={15} />按 Zone 指定凭据
    </button>
    {creating && createPortal(<IdentityEditor {...props} account={creating === "account"} nested close={() => create(undefined)} done={selectCreated} />, document.body)}
  </>;
}

export function CertificateEditor(props: EditorProps) {
  const { api, kind, cert, close, version, saved } = props;
  const [name, setName] = useState(cert?.name ?? "");
  const [directory, setDirectory] = useState("");
  const [primary, setPrimary] = useState(cert?.primary_domain ?? "");
  const [others, setOthers] = useState(cert?.additional_domains?.join("\n") ?? "");
  const [wildcard, setWildcard] = useState(false);
  const [algorithm, setAlgorithm] = useState(cert?.key_algorithm ?? "ec_p256");
  const [account, setAccount] = useState(cert?.account_id ?? "");
  const [credential, setCredential] = useState(cert?.default_credential_id ?? "");
  const [choices, setChoices] = useState<Choice[]>(() => cert?.dns_bindings?.filter(b => b.credential_id !== credential)
    .map(b => ({ zone_id: b.zone_id, credential_id: b.credential_id })) ?? []);
  const [auto, setAuto] = useState(cert?.auto_renew ?? true);
  const [days, setDays] = useState(cert?.renew_before_days ?? 15);
  const [split, setSplit] = useState(false);
  const [chain, setChain] = useState("");
  const [leaf, setLeaf] = useState("");
  const [privateKey, setPrivateKey] = useState("");
  const [review, setReview] = useState<Preview>();
  const [repeat, setRepeat] = useState("");
  const [loading, setLoading] = useState(false);
  const write = useWrite(api);
  const busy = loading || write.busy;
  const danger = kind === "delete" || kind === "delete_version";
  const configure = kind === "issue" || kind === "configure";
  const insecure = kind === "import" && !secureInput();
  const path = cert ? "/certificates/" + cert.id + "/" + (kind === "delete_version" ? "versions/" + version + "/delete"
    : ["pause", "resume"].includes(kind) ? "configure" : kind) : "/certificates" + (kind === "import" ? "/import" : "");
  const [title, verb] = actions[kind];
  function body() {
    const base = cert ? { revision: cert.revision } : { name, directory_name: directory || undefined };
    if (kind === "import") return { ...base, private_key_pem: privateKey,
      ...(split ? { cert_pem: leaf, chain_pem: chain } : { fullchain_pem: chain }) };
    if (configure) {
      const names = others.split(/[\s,，]+/).filter(Boolean);
      if (wildcard && !primary.startsWith("*.")) names.push("*." + primary);
      return { ...base, name, primary_domain: primary, additional_domains: names, key_algorithm: algorithm,
        account_id: account, default_credential_id: credential, dns_bindings: choices, auto_renew: auto, renew_before_days: days };
    }
    if (kind === "restore") return { ...base, version_id: version };
    if (kind === "pause" || kind === "resume") return { ...base, auto_renew: kind === "resume" };
    return base;
  }
  async function submit() {
    if (busy || insecure) return;
    if (!review) {
      setLoading(true);
      write.setError(undefined);
      try { setReview((await api<Preview>(path + "/preview", { method: "POST", ...jsonBody(body()) })).data); }
      catch (error) { write.setError(error); }
      finally { setLoading(false); }
      return;
    }
    await write.submit(path, { ...body(), confirm_token: review.confirm_token,
      confirm_directory_name: kind === "delete" ? repeat : undefined }, r => {
      if (r.run_id) location.hash = route("runs", r.run_id);
      else saved();
      close();
    });
  }
  return <Dialog title={cert && kind === "import" ? "导入新版本" : title} close={close} busy={busy} sheet>
    <div className="dialog-body backup-stack">
      <form className="backup-stack" autoComplete="off" id="certificate-edit" onSubmit={e => { e.preventDefault(); void submit(); }}>
        {review ? <>
          <Review preview={review} kind={kind} />
          {kind === "delete" && review.confirm_token && <label className="field">输入完整目录名以确认
            <input required value={repeat} onChange={e => setRepeat(e.target.value)} disabled={busy || !!write.pending} />
          </label>}
        </> : <fieldset className="backup-stack" disabled={busy}>
          {cert && <p>{cert.name} · <code>{cert.paths.directory}</code></p>}
          {(!cert || configure) && <label className="field">证书名称<input required value={name} onChange={e => setName(e.target.value)} /></label>}
          {!cert && <label className="field">目录名<input placeholder="留空使用主域名" value={directory} onChange={e => setDirectory(e.target.value)} /></label>}
          {kind === "import" && <>
            {insecure && <p role="alert" className="project-warning">{secureWarning}</p>}
            <label className="field">证书格式<select value={split ? "split" : "bundle"} onChange={e => { setSplit(e.target.value === "split"); setChain(""); }}>
              <option value="bundle">完整证书链</option><option value="split">叶证书与中间链分开</option>
            </select></label>
            {split && <label className="field">叶证书 PEM<textarea spellCheck={false} rows={4} required value={leaf} onChange={e => setLeaf(e.target.value)} /></label>}
            <label className="field">{split ? "中间证书链 PEM" : "完整证书链 PEM"}<textarea spellCheck={false} rows={5} required value={chain} onChange={e => setChain(e.target.value)} /></label>
            <label className="field">私钥 PEM<textarea required spellCheck={false} autoComplete="off" disabled={insecure} rows={5}
              value={privateKey} onChange={e => setPrivateKey(e.target.value)} /></label>
            <p className="muted">请提供无口令私钥。提交后仅可下载公开证书链。</p>
          </>}
          {configure && <>
            <label className="field">主域名<input required placeholder="example.org" value={primary} onChange={e => setPrimary(e.target.value.trim())} /></label>
            <label><input type="checkbox" checked={wildcard} disabled={primary.startsWith("*.")} onChange={e => setWildcard(e.target.checked)} /> 同时申请泛域名</label>
            <label className="field">附加域名<textarea rows={2} placeholder="多个域名以换行或逗号分隔" value={others} onChange={e => setOthers(e.target.value)} /></label>
            <label className="field">密钥算法<select value={algorithm} onChange={e => setAlgorithm(e.target.value)}>
              <option value="ec_p256">ECC P-256</option><option value="rsa_2048">RSA 2048</option>
            </select></label>
            <IssuerFields {...{ props, account, setAccount, credential, setCredential, choices, setChoices }} />
            <label><input type="checkbox" checked={auto} onChange={e => setAuto(e.target.checked)} /> 自动续签</label>
            <label className="field">提前天数<input type="number" min="1" required value={days || ""} onChange={e => setDays(Number(e.target.value))} /></label>
            <p className="muted">实际提前量最多为证书有效期的三分之一。</p>
          </>}
          {!configure && kind !== "import" && <p>请先预览操作范围，再确认{verb}。</p>}
        </fieldset>}
      </form>
      <Problem error={write.error} />
    </div>
    <footer className="dialog-actions">
      <button className="button" disabled={busy} onClick={close}>取消</button>
      {review && !write.pending && <button className="button" disabled={busy} onClick={() => { setReview(undefined); setRepeat(""); write.setError(undefined); }}>返回修改</button>}
      <button form="certificate-edit" className={"button " + (danger ? "danger" : "primary")} disabled={busy || insecure ||
        (!!review && (!review.confirm_token || !!review.blockers?.length || kind === "delete" && repeat !== review.scope.directory_name))}>
        {write.pending ? "查询原请求" : review ? "确认" + verb : "预览" + verb}
      </button>
    </footer>
  </Dialog>;
}
