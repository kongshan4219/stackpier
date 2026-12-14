import { StrictMode, useCallback, useEffect, useMemo, useRef, useState } from "react";
import type { FormEvent } from "react";
import { createRoot } from "react-dom/client";
import "@fontsource-variable/manrope";
import { ApiError, makeApi } from "./api";
import type { Api } from "./api";
import { Overview } from "./overview";
import { ProjectsPage } from "./projects";
import { TasksPage } from "./resources";
import { WorkloadsPage } from "./instance-workloads";
import { ServersPage } from "./servers";
import { clearSavedKey, readSavedKey, saveKey, verifyKey } from "./session";
import { ErrorNotice, Icon } from "./ui";
import { VolumesPage } from "./volumes";
import "./styles.css";

// Keep the sample dataset outside the embedded production bundle.
const devDemoApi: Api | undefined = import.meta.env.STACKPIER_DEV_DEMO
  ? async <T,>(path: string, options?: RequestInit) => (await import("./demo")).demoApi<T>(path, options)
  : undefined;

const pages = {
  overview: { title: "总览", detail: "总览", icon: "dashboard" },
  servers: { title: "服务器", detail: "服务器详情", icon: "server" },
  workloads: { title: "工作负载", detail: "工作负载详情", icon: "layers" },
  "project-templates": { title: "项目模板", detail: "版本历史", icon: "package" },
  volumes: { title: "服务器存储", detail: "服务器存储", icon: "database" },
  tasks: { title: "任务记录", detail: "任务详情", icon: "clipboard-list" },
} as const;

type Page = keyof typeof pages;
type Route = { page: Page; id?: string };
type Session = { token: string; abort: AbortController };
type Theme = "light" | "dark";

const navigation: { label: string; pages: Page[] }[] = [
  { label: "工作空间", pages: ["overview", "servers", "workloads"] },
  { label: "部署与运行", pages: ["project-templates", "volumes", "tasks"] },
];

function readRoute(): Route {
  const [name, item] = location.hash.replace(/^#\/?/, "").split("/");
  if (!Object.hasOwn(pages, name)) return { page: "overview" };
  const page = name as Page;
  if (!item || page === "overview") return { page };
  try { return { page, id: decodeURIComponent(item) }; }
  catch { return { page }; }
}

function initialTheme(): Theme {
  try {
    const saved = localStorage.getItem("stackpier-theme");
    if (saved === "light" || saved === "dark") return saved;
  } catch { /* Storage can be unavailable in private contexts. */ }
  return matchMedia("(prefers-color-scheme: dark)").matches ? "dark" : "light";
}

function Brand({ onNavigate }: { onNavigate?: () => void }) {
  return <a className="brand" href="#/overview" aria-label="StackPier 总览" onClick={onNavigate}>
    <span className="brand-mark" aria-hidden="true"><i /><i /><i /><i /></span>
    <span><strong>StackPier</strong><small>基础设施控制台</small></span>
  </a>;
}

function Sidebar({ active, connected, status, onNavigate }: { active: Page; connected: boolean; status: string; onNavigate?: () => void }) {
  return <>
    <div className="sidebar-brand"><Brand onNavigate={onNavigate} /></div>
    <nav className="navigation" aria-label="主导航">
      {navigation.map((group) => <div className="nav-group" key={group.label}><p>{group.label}</p>
        {group.pages.map((page) => <a href={"#/" + page} key={page} aria-current={active === page ? "page" : undefined} onClick={onNavigate}>
          <Icon name={pages[page].icon} size={19} /><span>{pages[page].title}</span>{active === page && <span className="nav-active-dot" />}
        </a>)}
      </div>)}
    </nav>
    <div className="sidebar-footer">
      <span className="environment-icon"><Icon name={connected ? "plug" : "monitor"} size={17} /></span>
      <span><strong>当前工作空间</strong><small>{status}</small></span>
      <i data-live={connected} aria-hidden="true" />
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
    <form onSubmit={connect}>
      <div className="dialog-heading">
        <span className="stat-icon" data-color="indigo"><Icon name="key" size={21} /></span>
      </div>
      <h2 id="connect-title">输入访问密钥</h2>
      <p>{sessionExpired ? "当前密钥已失效。请输入新的访问密钥。" : "请输入此 StackPier 实例 config.json 中的 master_key。"}</p>
      <label className="field">访问密钥<span className="password-field">
        <input name="key" type={visible ? "text" : "password"} autoComplete="off" spellCheck={false} autoCapitalize="none" placeholder="输入 master_key" required autoFocus />
        <button type="button" className="icon-button" aria-label={visible ? "隐藏访问密钥" : "显示访问密钥"} onClick={() => setVisible((previous) => !previous)}><Icon name={visible ? "eye-off" : "eye"} size={17} /></button>
      </span></label>
      <p>验证通过后，此浏览器会记住密钥。退出会话会清除保存的密钥。</p>
      <ErrorNotice error={error} />
      <footer className="dialog-actions">
        {devDemoApi && <button type="button" className="button" disabled={busy} onClick={onDemo}>浏览只读演示</button>}
        <button type="submit" className="button primary" disabled={busy}><Icon name="key" size={16} />{busy ? "正在验证…" : "验证密钥"}</button>
      </footer>
    </form>
  </dialog>;
}

function App() {
  const [route, setRoute] = useState(readRoute);
  const [theme, setTheme] = useState(initialTheme);
  const [session, setSession] = useState<Session>();
  const [restoringKey, setRestoringKey] = useState(readSavedKey);
  const [restoreError, setRestoreError] = useState<unknown>();
  const [demo, setDemo] = useState(false);
  const [sessionExpired, setSessionExpired] = useState(false);
  const [refresh, setRefresh] = useState(0);
  const sidebar = useRef<HTMLDialogElement>(null);
  const heading = useRef<HTMLHeadingElement>(null);
  const activeSession = useRef<Session>(null);
  const connected = Boolean(session);
  const restoring = Boolean(restoringKey);
  const status = restoring ? "正在验证密钥" : connected ? "密钥已验证" : devDemoApi && demo ? "只读演示" : "等待验证";
  const current = pages[route.page];

  useEffect(() => {
    const update = () => {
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

  useEffect(() => { document.title = (route.id ? current.detail : current.title) + " · StackPier"; }, [route, current]);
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
    if (!session) return demo ? devDemoApi : undefined;
    return makeApi(session.token, () => {
      if (activeSession.current !== session) return;
      clearSavedKey(session.token);
      session.abort.abort();
      activeSession.current = null;
      setSession(undefined);
      setSessionExpired(true);
    }, session.abort.signal);
  }, [session, demo]);

  function startSession(token: string) {
    saveKey(token);
    activateSession(token);
  }

  function stopSession() {
    clearSavedKey(activeSession.current?.token);
    activeSession.current?.abort.abort();
    activeSession.current = null;
    setSession(undefined);
    setRestoreError(undefined);
    setRefresh(0);
    location.hash = "#/overview";
  }

  function retryRestore() {
    setRestoringKey(readSavedKey());
    setRestoreError(undefined);
  }

  const views = { overview: Overview, servers: ServersPage, workloads: WorkloadsPage, "project-templates": ProjectsPage, volumes: VolumesPage, tasks: TasksPage };
  const View = views[route.page];

  return <>
    <a className="skip-link" href="#main-content" onClick={(event) => { event.preventDefault(); heading.current?.focus(); }}>跳到主要内容</a>
    <aside className="desktop-sidebar"><Sidebar active={route.page} connected={connected} status={status} /></aside>
    <dialog className="mobile-sidebar" ref={sidebar} aria-label="导航菜单" onClick={(event) => { if (event.currentTarget === event.target) sidebar.current?.close(); }}>
      <div className="mobile-sidebar-inner"><Sidebar active={route.page} connected={connected} status={status} onNavigate={() => sidebar.current?.close()} /></div>
    </dialog>
    <div className="workspace">
      <header className="topbar">
        <div className="breadcrumbs"><button type="button" className="icon-button menu-toggle" aria-label="打开导航" onClick={() => sidebar.current?.showModal()}><Icon name="menu" size={21} /></button>
          <span className="breadcrumb-root">{route.id ? <a href={"#/" + route.page}>{current.title}</a> : "工作空间"}</span><Icon name="chevron-right" size={13} /><span>{route.id && route.page === "volumes" ? "按服务器" : route.id ? "详情" : current.title}</span>
        </div>
        <div className="top-actions">
          <span className="mode-label" data-live={connected}><i />{status}</span>
          <button type="button" className="icon-button theme-button" title={theme === "light" ? "切换深色主题" : "切换浅色主题"} aria-label={theme === "light" ? "切换深色主题" : "切换浅色主题"} onClick={() => setTheme((previous) => previous === "light" ? "dark" : "light")}><Icon name={theme === "light" ? "moon" : "sun"} size={18} /></button>
          {connected && <button type="button" className="button disconnect-button" onClick={stopSession}><Icon name="log-out" size={16} /><span>退出会话</span></button>}
          {devDemoApi && demo && <button type="button" className="button primary" onClick={() => setDemo(false)}><Icon name="key" size={16} />输入访问密钥</button>}
        </div>
      </header>
      <main className="main-content" id="main-content">
        <div className="page-heading"><h1 ref={heading} tabIndex={-1}>{route.id ? current.detail : current.title}</h1>{api && <button type="button" className="button refresh-button" onClick={() => setRefresh((value) => value + 1)}><Icon name="refresh" size={16} />刷新</button>}</div>
        {restoreError != null && <div className="restore-feedback">
          <ErrorNotice error={restoreError} />
          <div className="restore-actions">
            <button type="button" className="button" onClick={retryRestore}><Icon name="refresh" size={16} />重试验证</button>
            <button type="button" className="button ghost" onClick={stopSession}>清除已保存密钥</button>
          </div>
        </div>}
        {restoring ? <p className="muted" role="status">正在验证已保存的访问密钥…</p>
          : api && <View key={[route.page, route.id ?? ""].join(":")} api={api} refresh={refresh} selectedId={route.id} readOnly={!connected} />}
      </main>
    </div>
    {!api && !restoring && restoreError == null && <AccessKeyDialog onDemo={() => { setSessionExpired(false); setDemo(true); }} onConnected={startSession} sessionExpired={sessionExpired} />}
  </>;
}

createRoot(document.getElementById("root")!).render(<StrictMode><App /></StrictMode>);
