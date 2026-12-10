import { useCallback, useSyncExternalStore } from "react";
import type { Api } from "./api";

type Operation = { revision: number; pending?: string; message?: string; error?: unknown };
const idle: Operation = { revision: 0 };

// Keep an in-flight mutation and its receipt with the resource across navigation.
const sessions = new WeakMap<Api, Map<string, Operation>>();
const listeners = new Set<() => void>();
function subscribe(listener: () => void) {
  listeners.add(listener);
  return () => { listeners.delete(listener); };
}

export function useResourceOperation(api: Api, path: string) {
  const get = useCallback(() => sessions.get(api)?.get(path) ?? idle, [api, path]);
  const operation = useSyncExternalStore(subscribe, get);
  function set(next: Operation) {
    const store = sessions.get(api) ?? new Map<string, Operation>();
    sessions.set(api, store);
    store.set(path, next);
    listeners.forEach((listener) => listener());
  }
  return { operation, get, set };
}
