import { createContext, useCallback, useContext, useEffect, useLayoutEffect, useRef, useState, type ReactNode } from "react";
import { createPortal } from "react-dom";
import { Icon } from "./ui";
import { ApiError, type Api } from "./api";
import type { Task } from "./types";
import "./notifications.css";

export type Notification = {
  title: string;
  detail?: string;
  tone?: "green" | "blue" | "amber" | "red";
  href?: string;
  linkLabel?: string;
  // Persistent outcome keys deduplicate terminal receipts for the entire session.
  onceKey?: string;
  // In-place update key for live operation polling.
  replaceKey?: string;
  // When true, skip recreating a dismissed replaceKey toast (for non-terminal updates).
  skipIfDismissed?: boolean;
  persistent?: boolean;
};
type Item = Notification & {
  id: number;
  remaining: number;
  deadline?: number;
  hovered?: boolean;
  focused?: boolean;
};
const LIMIT = 3;
const DURATION = 4000;
const Notify = createContext<(notification: Notification) => void>(() => {});
export function useNotify() { return useContext(Notify); }
type TaskReceipt = { id: string; workloadId: string; name?: string; actionName: string; full: boolean };
type TaskWatch = TaskReceipt & { pending: boolean; task?: Task };
type TaskTracking = { entries: Record<string, TaskWatch>; track: (api: Api, receipt: TaskReceipt) => void };
const Tasks = createContext<TaskTracking>({ entries: {}, track: () => {} });
export function useTaskTracking(workloadId: string) {
  const { entries, track } = useContext(Tasks);
  return { watch: entries[workloadId], track };
}


function startVisible(items: Item[], now: number) {
  return items.map((item, index) => index < LIMIT && item.remaining > 0 &&
    item.deadline === undefined && !item.hovered && !item.focused
    ? { ...item, deadline: now + item.remaining } : item);
}
function fingerprint(n: Notification) {
  return JSON.stringify([n.title, n.detail, n.tone, n.href, n.linkLabel]);
}

export function NotificationProvider({ children }: { children: ReactNode }) {
  const [items, setItems] = useState<Item[]>([]);
  const nextId = useRef(0);
  const delivered = useRef(new Set<string>());
  const dismissedReplaceKeys = useRef(new Set<string>());
  const notify = useCallback((n: Notification) => {
    if (n.onceKey) {
      if (delivered.current.has(n.onceKey)) {
        if (n.replaceKey) {
          setItems(current => current.some(item => item.replaceKey === n.replaceKey)
            ? startVisible(current.filter(item => item.replaceKey !== n.replaceKey), Date.now())
            : current);
        }
        return;
      }
      delivered.current.add(n.onceKey);
    }
    if (n.replaceKey) {
      if (n.skipIfDismissed && dismissedReplaceKeys.current.has(n.replaceKey)) return;
      if (!n.skipIfDismissed) dismissedReplaceKeys.current.delete(n.replaceKey);
    }
    const id = ++nextId.current;
    const isPersistent = Boolean(n.persistent || n.tone === "red");
    const nextRemaining = isPersistent ? 0 : DURATION;
    setItems(current => {
      if (n.replaceKey) {
        const index = current.findIndex(item => item.replaceKey === n.replaceKey);
        if (index !== -1) {
          const existing = current[index];
          const existingPersistent = Boolean(existing.persistent || existing.tone === "red");
          if (fingerprint(existing) === fingerprint(n) && existingPersistent === isPersistent) return current;
          const updated: Item = {
            ...n,
            id: existing.id,
            hovered: existing.hovered,
            focused: existing.focused,
            remaining: nextRemaining,
            deadline: undefined,
          };
          const next = current.slice();
          next[index] = updated;
          return startVisible(next, Date.now());
        }
      }
      if (current.some(item => n.onceKey || item.onceKey ? item.onceKey === n.onceKey : fingerprint(item) === fingerprint(n))) return current;
      return startVisible([...current, { ...n, id, remaining: nextRemaining }], Date.now());
    });
  }, []);
  // One GET watcher per accepted task for the authenticated console lifetime.
  const [entries, setEntries] = useState<Record<string, TaskWatch>>({});
  const watchers = useRef(new Map<string, { controller: AbortController; timer?: number }>());
  const stopWatching = useCallback(() => {
    watchers.current.forEach(w => { w.controller.abort(); window.clearTimeout(w.timer); });
    watchers.current.clear();
  }, []);
  const seen = useRef(new Set<string>());
  const alive = useRef(true);
  useEffect(() => { alive.current = true; return () => { alive.current = false; stopWatching(); }; }, [stopWatching]);
  const track = useCallback((api: Api, receipt: TaskReceipt) => {
    if (!alive.current || seen.current.has(receipt.id)) return;
    seen.current.add(receipt.id);
    const watcher: { controller: AbortController; timer?: number } = { controller: new AbortController() };
    watchers.current.set(receipt.id, watcher);
    const href = "#/tasks/" + encodeURIComponent(receipt.id);
    const publish = (pending: boolean, task?: Task) => setEntries(previous => {
      if (previous[receipt.workloadId]?.id !== receipt.id) return previous;
      return { ...previous, [receipt.workloadId]: { ...receipt, pending, task } };
    });
    setEntries(previous => ({ ...previous, [receipt.workloadId]: { ...receipt, pending: true } }));
    notify({ title: receipt.actionName + "请求已受理", tone: "blue", detail: receipt.name, href, onceKey: "task:" + receipt.id + ":accepted" });
    let delay = 1200;
    const finish = () => watchers.current.delete(receipt.id);
    async function poll() {
      try {
        const { data } = await api<Task>("/tasks/" + encodeURIComponent(receipt.id), { signal: watcher.controller.signal });
        if (watcher.controller.signal.aborted) return;
        delay = 1200;
        if (data.status === "succeeded" || data.status === "failed") {
          const succeeded = data.status === "succeeded";
          publish(false, data);
          notify({ title: receipt.actionName + (succeeded ? "成功" : "失败"), tone: succeeded ? "green" : "red",
            detail: succeeded ? receipt.name : [receipt.name, data.error_message, data.error_details?.version, data.error_details?.service, data.error_details?.path].filter(Boolean).join(" · "),
            href, onceKey: "task:" + receipt.id + ":terminal" });
          finish();
          if (succeeded && receipt.full && window.location.hash === "#/workloads/" + encodeURIComponent(receipt.workloadId)) window.location.hash = "/workloads";
          return;
        }
        publish(true, data);
      } catch (error) {
        if (watcher.controller.signal.aborted) return;
        if (error instanceof ApiError && error.status === 401) { alive.current = false; stopWatching(); setEntries({}); return; }
        if (error instanceof ApiError && error.status >= 400 && error.status < 500 && ![408, 429].includes(error.status)) {
          publish(false); finish();
          notify({ title: receipt.actionName + "结果未核实", tone: "amber", persistent: true,
            detail: [receipt.name, error.message, "请查看任务记录核对执行结果"].filter(Boolean).join(" · "),
            href, onceKey: "task:" + receipt.id + ":unknown" });
          return;
        }
        delay = Math.min(delay * 2, 15000);
      }
      watcher.timer = window.setTimeout(() => void poll(), delay);
    }
    void poll();
  }, [notify, stopWatching]);
  const nextQueued = useCallback(() => {
    const now = Date.now();
    setItems(current => {
      if (current.length <= LIMIT) return current;
      const visible = current.slice(0, LIMIT).map(item => ({
        ...item, remaining: item.deadline === undefined ? item.remaining : Math.max(1, item.deadline - now),
        deadline: undefined, hovered: false, focused: false
      }));
      return startVisible([...current.slice(LIMIT), ...visible], now);
    });
  }, []);
  const dismiss = useCallback((id: number, replaceKey?: string) => {
    if (replaceKey) dismissedReplaceKeys.current.add(replaceKey);
    setItems(current => startVisible(current.filter(item => item.id !== id), Date.now()));
  }, []);
  const pause = useCallback((id: number, reason: "hovered" | "focused", value: boolean) => {
    const now = Date.now();
    setItems(current => startVisible(current.map(item => {
      if (item.id !== id || Boolean(item[reason]) === value) return item;
      const updated = { ...item, [reason]: value };
      if ((updated.hovered || updated.focused) && item.deadline !== undefined) {
        updated.remaining = Math.max(1, item.deadline - now);
        updated.deadline = undefined;
      }
      return updated;
    }), now));
  }, []);
  useEffect(() => {
    const deadlines = items.flatMap(item => item.deadline === undefined ? [] : [item.deadline]);
    if (!deadlines.length) return;
    const timer = window.setTimeout(() => {
      const now = Date.now();
      setItems(current => startVisible(current.filter(item => item.deadline === undefined || item.deadline > now), now));
    }, Math.max(0, Math.min(...deadlines) - Date.now()));
    return () => window.clearTimeout(timer);
  }, [items]);

  // Native modal dialogs form a top layer; place the viewport inside the
  // currently open dialog so it is visible and keyboard-accessible there.
  // Closing the dialog returns notifications to the app without resetting expiry.
  const [target, setTarget] = useState<HTMLElement>(() => document.body);
  useLayoutEffect(() => {
    function update() {
      const dialogs = Array.from(document.querySelectorAll<HTMLDialogElement>("dialog[open]"));
      setTarget(dialogs.at(-1) ?? document.body);
    }
    update();
    const observer = new MutationObserver(update);
    observer.observe(document.body, { subtree: true, childList: true, attributes: true, attributeFilter: ["open"] });
    return () => observer.disconnect();
  }, []);
  // Reparenting may remove the hovered/focused element without leave/blur.
  useEffect(() => {
    const now = Date.now();
    setItems(current => current.some(item => item.hovered || item.focused)
      ? startVisible(current.map(item => ({ ...item, hovered: false, focused: false })), now)
      : current);
  }, [target]);

  return <Notify.Provider value={notify}>
    <Tasks.Provider value={{ entries, track }}>{children}</Tasks.Provider>
    {createPortal(<div className="sp-toast-stack" aria-label="操作通知" tabIndex={items.length ? 0 : undefined}>
      {items.slice(0, LIMIT).map(item => {
        const tone = item.tone ?? "blue";
        const urgent = tone === "red" || tone === "amber";
        return <div key={item.id} className="sp-toast" data-tone={tone}
          onMouseEnter={() => pause(item.id, "hovered", true)}
          onMouseLeave={() => pause(item.id, "hovered", false)}
          onFocus={() => pause(item.id, "focused", true)}
          onBlur={event => {
            if (!event.currentTarget.contains(event.relatedTarget)) pause(item.id, "focused", false);
          }}>
          <span className="sp-toast-icon"><Icon name={tone === "green" ? "circle-check" : "circle-alert"} size={18} /></span>
          <div className="sp-toast-body">
            <div role={urgent ? "alert" : "status"} aria-atomic="true">
              <strong className="sp-toast-title">{item.title}</strong>
              {item.detail && <p>{item.detail}</p>}
            </div>
            {item.href && <a href={item.href} onClick={() => dismiss(item.id, item.replaceKey)}>{item.linkLabel ?? "查看任务"}</a>}
          </div>
          <button className="sp-toast-close" type="button" aria-label="关闭通知" onClick={() => dismiss(item.id, item.replaceKey)}>
            <Icon name="x" size={16} />
          </button>
        </div>;
      })}
      {items.length > LIMIT && <button type="button" className="sp-toast-queue" onClick={nextQueued}>查看队列中 {items.length - LIMIT} 条通知</button>}
    </div>, target)}
  </Notify.Provider>;
}
