import { allowNavigation } from "./draft-guard";
import { lazy, Suspense, StrictMode, useCallback, useEffect, useMemo, useRef, useState } from "react";
import type { FormEvent } from "react";
import { createRoot } from "react-dom/client";
import "@fontsource-variable/manrope";
import "./styles.css";
import { ApiError, makeApi } from "./api";
import type { Api } from "./api";
import { QuickJump } from "./quick-jump";
import { trackScrollbars } from "./scrollbars";
import { Overview } from "./overview";
import { ProjectsPage } from "./projects";
import { SystemSettingsPage } from "./system-settings";
import { SystemUpdatePage } from "./system-update";
import { BackupsPage } from "./backups";
import { TasksPage } from "./resources";
import { WorkloadsPage } from "./instance-workloads";
import { ServersPage } from "./servers";
import { clearSavedKey, readSavedKey, saveKey, verifyKey } from "./session";
import { ErrorNotice, Icon } from "./ui";
import { NotificationProvider } from "./notifications";

const CertificatesPage = lazy(() => import("./certificates")
  .then(m => ({ default: m.CertificatesPage }))
  .catch(() => ({ default: () => <p role="alert">无法加载证书管理，请检查网络并重新加载页面。</p> })));
const DNSPage = lazy(() => import("./dns")
  .then(m => ({ default: m.DNSPage }))
  .catch(() => ({ default: () => <p role="alert">无法加载 DNS 管理，请检查网络并重新加载页面。</p> })));

// Keep the sample dataset outside the embedded production bundle.
const devDemoApi: Api | undefined = import.meta.env.STACKPIER_DEV_DEMO
  ? async <T,>(path: string, options?: RequestInit) => (await import("./demo")).demoApi<T>(path, options)
  : undefined;

const pages = {
  overview: { title: "总览", detail: "总览", icon: "dashboard" },
  servers: { title: "服务器", detail: "服务器详情", icon: "server" },
  workloads: { title: "工作负载", detail: "工作负载详情", icon: "layers" },
  "project-templates": { title: "项目模板", detail: "工作目录", icon: "package" },
  certificates: { title: "证书管理", detail: "证书管理", icon: "shield" },
  dns: { title: "DNS 管理", detail: "DNS 管理", icon: "globe" },
  backups: { title: "备份管理", detail: "备份管理", icon: "file-archive" },
  "system-settings": { title: "系统设置", detail: "系统设置", icon: "settings" },
  "system-update": { title: "系统更新", detail: "系统更新", icon: "arrow-down-to-line" },
  tasks: { title: "任务记录", detail: "任务详情", icon: "clipboard-list" },
} as const;

type Page = keyof typeof pages;
type Route = { page: Page; versions?: boolean; id?: string; files?: string };
type Session = { token: string; abort: AbortController };
type Theme = "light" | "dark";

const navigation: { label: string; pages: Page[] }[] = [
  { label: "工作空间", pages: ["overview", "servers", "workloads"] },
  { label: "资源与任务", pages: ["project-templates", "backups", "certificates", "dns", "tasks"] },
  { label: "系统", pages: ["system-settings", "system-update"] },
];

function readRoute(): Route {
  const [name, item, section, instance] = location.hash.replace(/^#\/?/, "").split("/");
  if (!Object.hasOwn(pages, name)) return { page: "overview" };
  const page = name as Page;
  if (!item || page === "overview" || page === "system-settings" || page === "system-update") return { page };
  try { return { page, id: decodeURIComponent(item), versions: page === "project-templates" && section === "versions",
    files: page === "servers" && section === "files" ? decodeURIComponent(instance ?? "") : undefined }; }
  catch { return { page }; }
}

function initialTheme(): Theme {
  try {
    const saved = localStorage.getItem("stackpier-theme");
    if (saved === "light" || saved === "dark") return saved;
  } catch { /* Storage can be unavailable in private contexts. */ }
  return matchMedia("(prefers-color-scheme: dark)").matches ? "dark" : "light";
}

const destinations = navigation.flatMap(group => group.pages.map(path => ({ path, ...pages[path], note: group.label })));

function Brand() {
  return <span className="brand"><img src="/mark.svg" width="30" height="30" alt="" /><strong>StackPier</strong></span>;
}

function Sidebar({ active, connected, status, onNavigate }: { active: Page; connected: boolean; status: string; onNavigate?: () => void }) {
  return <>
    <div className="sidebar-brand">
      <a href="#/overview" aria-label="StackPier 总览" onClick={onNavigate}><Brand /></a>
      {onNavigate && <button className="icon-button" aria-label="关闭导航" onClick={onNavigate}><Icon name="x" /></button>}
    </div>
    <nav className="navigation" aria-label="主导航">
      {navigation.map((group) => <div className="nav-group" key={group.label}><p>{group.label}</p>
        {group.pages.map((page) => <a href={"#/" + page} key={page} title={pages[page].title}
          aria-label={pages[page].title} aria-current={active === page ? "page" : undefined} onClick={onNavigate}>
          <Icon name={pages[page].icon} size={17} /><span>{pages[page].title}</span>
        </a>)}
      </div>)}
    </nav>
    <div className="sidebar-scene" aria-hidden="true" />
    <div className="sidebar-footer" title={status}>
      <span className="environment-icon"><Icon name={connected ? "shield" : "monitor"} /></span>
      <span><strong>{connected ? location.host : "本地演示"}</strong><small><i />{status}</small></span>
    </div>
  </>;
}

function AccessKeyDialog({ onDemo, onConnected, sessionExpired }: {
  onDemo: () => void;
  onConnected: (key: string) => void;
  sessionExpired: boolean;
}) {
  const modal = useRef<HTMLDialogElement>(null);
  const attempt = useRef<AbortController>(null);
  const [busy, setBusy] = useState(false);
  const [visible, setVisible] = useState(false);
  const [error, setError] = useState<unknown>();

  useEffect(() => {
    const dialog = modal.current;
    dialog?.showModal();
    return () => { attempt.current?.abort(); dialog?.close(); };
  }, []);

  async function connect(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (attempt.current) return;
    const key = String(new FormData(event.currentTarget).get("key") ?? "").trim();
    if (!key) { setError(new Error("请输入访问密钥。")); return; }
    const controller = new AbortController();
    attempt.current = controller;
    setBusy(true);
    setError(undefined);
    try {
      await verifyKey(key, controller.signal);
      if (!controller.signal.aborted) onConnected(key);
    } catch (error) {
      if (!controller.signal.aborted) setError(error);
    } finally {
      if (!controller.signal.aborted) { attempt.current = null; setBusy(false); }
    }
  }

  return <dialog className="modal connect-dialog" ref={modal} closedby="none" aria-labelledby="connect-title" onCancel={(event) => event.preventDefault()}>
    <div className="connect-art" aria-hidden="true">
      <Brand />
      <p>基础设施控制台</p>
      <div className="connect-scene" />
    </div>
    <form onSubmit={connect}>
      <h2 id="connect-title">输入访问密钥</h2>
      <p>{sessionExpired ? "当前密钥已失效。请输入新的访问密钥。" : <>使用实例 <code>config.json</code> 中的 <code>master_key</code> 连接控制台。</>}</p>
      <label className="field" htmlFor="access-key">访问密钥</label>
      <div className="password-field">
        <Icon name="key" size={17} />
        <input id="access-key" name="key" type={visible ? "text" : "password"} autoComplete="off" spellCheck={false} autoCapitalize="none" placeholder="输入 master_key" required autoFocus />
        <button type="button" className="icon-button" aria-label={visible ? "隐藏访问密钥" : "显示访问密钥"} onClick={() => setVisible((previous) => !previous)}><Icon name={visible ? "eye-off" : "eye"} size={17} /></button>
      </div>
      <ErrorNotice error={error} />
      <button type="submit" className="button primary" disabled={busy}>{busy ? "正在验证…" : "验证密钥"}<Icon name={busy ? "loader" : "arrow-right"} size={17} /></button>
      {devDemoApi && <button type="button" className="button demo-button" disabled={busy} onClick={onDemo}><Icon name="monitor" size={16} />浏览只读演示</button>}
      <small><Icon name="lock" size={14} />密钥仅保存在当前标签页，刷新后自动验证，退出会话时清除。</small>
    </form>
  </dialog>;
}

type Prototype = { api: Api; readOnly: boolean; controls: React.ReactNode };

function App(props: { prototype?: Prototype }) {
  const prototype = import.meta.env.MODE === "prototype" ? props.prototype : undefined;
  const [route, setRoute] = useState(readRoute);
  const [theme, setTheme] = useState(initialTheme);
  const [session, setSession] = useState<Session>();
  const [restoringKey, setRestoringKey] = useState(() => prototype ? undefined : readSavedKey());
  const [restoreError, setRestoreError] = useState<unknown>();
  const [demo, setDemo] = useState(false);
  const [sessionExpired, setSessionExpired] = useState(false);
  const [refresh, setRefresh] = useState(0);
  const [collapsed, setCollapsed] = useState(false);
  const [jumpOpen, setJumpOpen] = useState(false);
  const sidebar = useRef<HTMLDialogElement>(null);
  const heading = useRef<HTMLHeadingElement>(null);
  const activeSession = useRef<Session>(null);
  const connected = Boolean(session);
  const restoring = Boolean(restoringKey);
  const status = prototype ? "交互原型 · 合成数据" : restoring ? "正在验证密钥" : connected ? "密钥已验证" : devDemoApi && demo ? "只读演示" : "等待验证";
  const current = pages[route.page];
  const title = route.files !== undefined ? "文件管理" : route.versions ? "版本历史" : route.id ? current.detail : current.title;

  useEffect(trackScrollbars, []);

  useEffect(() => {
    const update = (event: HashChangeEvent) => {
      // Hash navigation doesn't trigger the browser's beforeunload prompt.
      if (!allowNavigation()) {
        history.replaceState(history.state, "", event.oldURL);
        return;
      }
      setRoute(readRoute());
      requestAnimationFrame(() => {
        heading.current?.focus({ preventScroll: true });
        window.scrollTo(0, 0);
      });
    };
    addEventListener("hashchange", update);
    return () => removeEventListener("hashchange", update);
  }, []);

  useEffect(() => {
    const desktop = matchMedia("(min-width: 761px)");
    const closeDrawer = () => { if (desktop.matches) sidebar.current?.close(); };
    desktop.addEventListener("change", closeDrawer);
    return () => desktop.removeEventListener("change", closeDrawer);
  }, []);

  useEffect(() => { document.title = title + " · StackPier"; }, [title]);
  useEffect(() => {
    document.documentElement.dataset.theme = theme;
    try { localStorage.setItem("stackpier-theme", theme); } catch { /* Theme remains active for this page. */ }
  }, [theme]);

  const activateSession = useCallback((token: string) => {
    const next = { token, abort: new AbortController() };
    activeSession.current = next;
    setSession(next);
    setRefresh(0);
    setDemo(false);
    setSessionExpired(false);
    setRestoreError(undefined);
  }, []);

  useEffect(() => {
    if (!restoringKey) return;
    const controller = new AbortController();
    void verifyKey(restoringKey, controller.signal).then(() => {
      if (controller.signal.aborted) return;
      setRestoringKey(undefined);
      if (readSavedKey() === restoringKey) activateSession(restoringKey);
    }, (error: unknown) => {
      if (controller.signal.aborted) return;
      setRestoringKey(undefined);
      if (readSavedKey() !== restoringKey) return;
      if (error instanceof ApiError && error.status === 401) {
        clearSavedKey(restoringKey);
        setSessionExpired(true);
      } else {
        setRestoreError(error);
      }
    });
    return () => controller.abort();
  }, [activateSession, restoringKey]);

  const api = useMemo(() => {
    if (prototype) return prototype.api;
    if (!session) return demo ? devDemoApi : undefined;
    return makeApi(session.token, () => {
      if (activeSession.current !== session) return;
      clearSavedKey(session.token);
      session.abort.abort();
      activeSession.current = null;
      setSession(undefined);
      setSessionExpired(true);
    }, session.abort.signal);
  }, [session, demo, prototype]);

  useEffect(() => {
    if (!api) { setJumpOpen(false); return; }
    const shortcut = (event: KeyboardEvent) => {
      if (!(event.ctrlKey || event.metaKey) || event.key.toLowerCase() !== "k" || event.isComposing) return;
      if (document.querySelector("dialog[open]") && !jumpOpen) return;
      event.preventDefault();
      setJumpOpen(!jumpOpen);
    };
    window.addEventListener("keydown", shortcut);
    return () => window.removeEventListener("keydown", shortcut);
  }, [api, jumpOpen]);

  function startSession(token: string) {
    saveKey(token);
    activateSession(token);
  }

  function stopSession() {
    if (!allowNavigation()) return;
    clearSavedKey(activeSession.current?.token);
    activeSession.current?.abort.abort();
    activeSession.current = null;
    setSession(undefined);
    setRestoreError(undefined);
    setRefresh(0);
    history.replaceState(history.state, "", "#/overview");
    setRoute(readRoute());
  }

  function retryRestore() {
    setRestoringKey(readSavedKey());
    setRestoreError(undefined);
  }

  const views = { overview: Overview, servers: ServersPage, workloads: WorkloadsPage, "project-templates": ProjectsPage, backups: BackupsPage, certificates: CertificatesPage, dns: DNSPage, tasks: TasksPage, "system-settings": SystemSettingsPage, "system-update": SystemUpdatePage };
  const View = views[route.page];

  if (!api) return <main className="access-screen">
    {restoreError != null ? <div className="restore-feedback panel">
      <ErrorNotice error={restoreError} />
      <div className="restore-actions">
        <button type="button" className="button" onClick={retryRestore}><Icon name="refresh" size={16} />重试验证</button>
        <button type="button" className="button ghost" onClick={stopSession}>清除已保存密钥</button>
      </div>
    </div> : restoring ? <p className="muted" role="status">正在验证已保存的访问密钥…</p>
      : <AccessKeyDialog onDemo={() => { setSessionExpired(false); setDemo(true); }} onConnected={startSession} sessionExpired={sessionExpired} />}
  </main>;

  const toggleLabel = collapsed ? "展开侧栏" : "收起侧栏";
  const backupSection = route.page === "backups" && route.id?.includes(":")
    ? ({plans:"备份计划", batches:"执行批次", records:"备份记录", storage:"存储设置"} as Record<string,string>)[route.id.split(":")[0]]
    : undefined;
  const themeLabel = theme === "light" ? "切换深色主题" : "切换浅色主题";
  return <NotificationProvider key={connected ? "authenticated" : "demo"}><div className="console" data-collapsed={collapsed}>
    <a className="skip-link" href="#main-content" onClick={event => { event.preventDefault(); heading.current?.focus(); }}>跳到主要内容</a>
    <aside className="desktop-sidebar"><Sidebar active={route.page} connected={connected} status={status} /></aside>
    <dialog className="mobile-sidebar" ref={sidebar} aria-label="导航菜单" onClick={event => { if (event.currentTarget === event.target) sidebar.current?.close(); }}>
      <div className="mobile-sidebar-inner"><Sidebar active={route.page} connected={connected} status={status} onNavigate={() => sidebar.current?.close()} /></div>
    </dialog>
    <div className="workspace">
      <header className="topbar">
        <div className="breadcrumbs">
          <button className="icon-button menu-toggle" aria-label="打开导航" onClick={() => sidebar.current?.showModal()}><Icon name="menu" size={21} /></button>
          <button className="icon-button sidebar-toggle" title={toggleLabel} aria-label={toggleLabel} aria-expanded={!collapsed} onClick={() => setCollapsed(!collapsed)}><Icon name="panel" size={19} /></button>
          <span className="crumb-group">{navigation.find(group => group.pages.includes(route.page))?.label}</span>
          {route.id && route.page !== "backups" && route.page !== "certificates" && route.page !== "dns" && <a href={"#/" + route.page}>{current.title}</a>}
          {backupSection && <a href="#/backups">备份管理</a>}
          <h1 ref={heading} tabIndex={-1}>{backupSection || title}</h1>
        </div>
        <div className="top-actions">
          <button className="jump-button" aria-label="快速跳转" aria-keyshortcuts="Control+k Meta+k" onClick={() => setJumpOpen(true)}>
            <Icon name="search" size={15} /><span>快速跳转</span><kbd>{navigator.platform.includes("Mac") ? "⌘ K" : "Ctrl K"}</kbd>
          </button>
          {route.page !== "tasks" && <button className="icon-button" title="刷新" aria-label="刷新" onClick={() => setRefresh(value => value + 1)}><Icon key={refresh} name="refresh" size={17} /></button>}
          <button className={route.page === "backups" ? "button backup-theme" : "icon-button"} title={themeLabel} aria-label={themeLabel} onClick={() => setTheme(theme === "light" ? "dark" : "light")}><Icon name={theme === "light" ? "moon" : "sun"} />{route.page === "backups" && <span>主题</span>}</button>
          {prototype ? prototype.controls : connected ? <button className="button session-button" title="退出会话" aria-label="退出会话" onClick={stopSession}><Icon name="log-out" size={16} /><span>退出会话</span></button>
            : <button className="button session-button" title="输入访问密钥" aria-label="输入访问密钥" onClick={() => setDemo(false)}><Icon name="key" size={16} /><span>输入访问密钥</span></button>}
        </div>
      </header>
      <main className="main-content" id="main-content">
        <Suspense fallback={<p role="status">正在加载页面…</p>}>
          <View key={[route.page, route.id ?? "", route.files ?? "-"].join(":")} api={api} refresh={refresh} selectedId={route.id} files={route.files} versions={route.versions} readOnly={prototype ? prototype.readOnly || !["servers", "project-templates", "backups", "workloads", "certificates", "dns", "system-settings", "system-update"].includes(route.page) : !connected} />
        </Suspense>
      </main>
    </div>
    {jumpOpen && <QuickJump api={api} pages={destinations} close={() => setJumpOpen(false)} />}
  </div></NotificationProvider>;
}

const root = createRoot(document.getElementById("root")!);
if (import.meta.env.MODE === "prototype") {
  void import("./prototype").then(({ startPrototype }) => {
    root.render(<StrictMode><App prototype={startPrototype()} /></StrictMode>);
  });
} else {
  root.render(<StrictMode><App /></StrictMode>);
}
