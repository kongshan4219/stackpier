import { useEffect, useEffectEvent, useState } from "react";
import { ApiError } from "./api";
import type { Api } from "./api";

export type TemplateOperation = {
  kind: "scan_all" | "scan" | "cleanup"; template_id?: string; template_name?: string; cleanup_before_version?: number | null;
  status: string; total: number | null; processed: number; reason?: string;
  counts: Record<string, number>; items: { template_name?: string; version?: number; result: string; reason?: string; path?: string }[];
};

const keys = { templates: "stackpier.template-operation", editor: "stackpier.template-operation.editor" };

// Separate keys avoid a read-modify-write race between tabs. Also pick up
// an operation accepted before the switch from one key per entry point.
function savedOperations(key: string) {
  try {
    const ids = new Set<string>();
    const previous = localStorage.getItem(key);
    if (previous) ids.add(previous);
    for (const name of Object.keys(localStorage)) {
      if (name.startsWith(key + ":")) {
        const id = localStorage.getItem(name);
        if (id && name === key + ":" + id) ids.add(id);
      }
    }
    return [...ids];
  } catch { return []; }
}

function forget(key: string, id: string) {
  try {
    localStorage.removeItem(key + ":" + id);
    if (localStorage.getItem(key) === id) localStorage.removeItem(key);
  } catch { /* Storage may be disabled. */ }
}

export type OperationProgress = {
  id: string; active: boolean; progress?: TemplateOperation; error?: unknown;
  retry?: () => void; dismiss?: () => void;
};

export function useTemplateOperation(api: Api, source: keyof typeof keys,
  onFinish: (result: TemplateOperation) => void, enabled = true) {
  const key = keys[source];
  const [ids, setIds] = useState(() => enabled ? savedOperations(key) : []);
  const [items, setItems] = useState<OperationProgress[]>(() => ids.map(id => ({ id, active: true })));
  const finish = useEffectEvent(onFinish);

  function track(id: string) {
    try { localStorage.setItem(key + ":" + id, id); } catch { /* Still follow in memory. */ }
    // The submit buttons remain disabled until all current reads are terminal.
    setItems(previous => [...previous.filter(item => item.dismiss), { id, active: true }]);
    setIds([id]);
  }

  useEffect(() => {
    if (!enabled || !ids.length) return;
    const controller = new AbortController();
    const { signal } = controller;
    const timers = new Map<string, number>();

    function update(item: OperationProgress) {
      setItems(current => current.map(other => other.id === item.id ? item : other));
    }
    function dismiss(id: string) {
      forget(key, id);
      setItems(current => current.filter(item => item.id !== id));
    }
    async function poll(id: string) {
      try {
        const { data } = await api<TemplateOperation>("/template-operations/" + encodeURIComponent(id), { signal });
        if (signal.aborted) return;
        if (data.status === "pending" || data.status === "running") {
          update({ id, progress: data, active: true });
          timers.set(id, window.setTimeout(() => void poll(id), 800));
          return;
        }
        const keep = data.kind === "cleanup" && data.status !== "completed";
        if (!keep) forget(key, id);
        update({ id, progress: data, active: false, dismiss: keep ? () => dismiss(id) : undefined });
        finish(data);
      } catch (error) {
        if (signal.aborted) return;
        if (error instanceof ApiError && error.status === 404) {
          forget(key, id);
          update({ id, error, active: false });
          return;
        }
        update({ id, error, active: true, retry() {
          update({ id, active: true });
          void poll(id);
        } });
      }
    }
    for (const id of ids) void poll(id);
    return () => {
      controller.abort();
      for (const timer of timers.values()) clearTimeout(timer);
    };
  }, [api, enabled, ids, key]);

  return { items, track, active: items.some(item => item.active), error: items.some(item => item.error) };
}
