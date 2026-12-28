import { createContext, useCallback, useContext, useEffect, useLayoutEffect, useRef, useState, type ReactNode } from "react";
import { createPortal } from "react-dom";
import { Icon } from "./ui";
import "./notifications.css";

export type Notification = {
  title: string;
  detail?: string;
  tone?: "green" | "blue" | "amber" | "red";
  href?: string;
  linkLabel?: string;
  // Persistent outcome keys deduplicate terminal receipts for the entire session.
  onceKey?: string;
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
  const notify = useCallback((n: Notification) => {
    if (n.onceKey) {
      if (delivered.current.has(n.onceKey)) return;
      delivered.current.add(n.onceKey);
    }
    const id = ++nextId.current;
    setItems(current => {
      if (current.some(item => fingerprint(item) === fingerprint(n))) return current;
      return startVisible([...current, { ...n, id,
        remaining: n.persistent || n.tone === "red" ? 0 : DURATION }], Date.now());
    });
  }, []);
  const dismiss = useCallback((id: number) => {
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
    {children}
    {createPortal(<div className="sp-toast-stack" aria-label="操作通知">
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
            {item.href && <a href={item.href} onClick={() => dismiss(item.id)}>{item.linkLabel ?? "查看任务"}</a>}
          </div>
          <button className="sp-toast-close" type="button" aria-label="关闭通知" onClick={() => dismiss(item.id)}>
            <Icon name="x" size={16} />
          </button>
        </div>;
      })}
    </div>, target)}
  </Notify.Provider>;
}
