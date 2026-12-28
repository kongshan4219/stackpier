import { useCallback, useEffect, useRef } from "react";

// All in-memory editor drafts share the route/file guard event. Authentication
// expiry deliberately bypasses it; no drafts or secrets are persisted.
export function allowNavigation() {
  return window.dispatchEvent(new Event("stackpier:before-navigate", { cancelable: true }));
}
export function useDraftGuard(dirty: boolean, label: string, busy = false) {
  const current = useRef({ dirty, busy, saved: false });
  current.current.dirty = dirty;
  current.current.busy = busy;
  const allowDiscard = useCallback(() => {
    const { dirty, busy, saved } = current.current;
    if (saved || (!dirty && !busy)) return true;
    if (busy) return false;
    return window.confirm(label + "中有尚未保存的更改，确认放弃并离开吗？");
  }, [label]);
  useEffect(() => {
    if (!dirty && !busy) return;
    const navigate = (event: Event) => {
      if (!event.defaultPrevented && !allowDiscard()) event.preventDefault();
    };
    const unload = (event: BeforeUnloadEvent) => {
      if (!current.current.saved && (current.current.dirty || current.current.busy)) {
        event.preventDefault();
        event.returnValue = "";
      }
    };
    window.addEventListener("stackpier:before-navigate", navigate);
    window.addEventListener("beforeunload", unload);
    return () => {
      window.removeEventListener("stackpier:before-navigate", navigate);
      window.removeEventListener("beforeunload", unload);
    };
  }, [dirty, busy, allowDiscard]);
  return { allowDiscard, markSaved: () => { current.current.saved = true; } };
}
