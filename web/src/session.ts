import { makeApi } from "./api";

const storageKey = "stackpier-master-key";

// Never restore or copy the persistent credential from older consoles.
try { if (import.meta.env.MODE !== "prototype") localStorage.removeItem(storageKey); }
catch { /* Persistent storage may be disabled independently of session storage. */ }

export function readSavedKey() {
  try { return sessionStorage.getItem(storageKey) || undefined; }
  catch { return undefined; }
}

export function saveKey(key: string) {
  try { sessionStorage.setItem(storageKey, key); }
  catch { /* The current page can still use the verified key. */ }
}

export function clearSavedKey(key?: string) {
  try {
    if (key === undefined || sessionStorage.getItem(storageKey) === key) sessionStorage.removeItem(storageKey);
  } catch { /* Storage may be unavailable. */ }
}

export async function verifyKey(key: string, signal: AbortSignal) {
  const timeout = AbortSignal.timeout(10_000);
  try {
    const { data } = await makeApi(key)<{ valid: boolean }>("/auth/verify", { signal: AbortSignal.any([signal, timeout]) });
    if (data?.valid !== true) throw new Error("后端未返回有效的鉴权结果。");
  } catch (error) {
    if (timeout.aborted && !signal.aborted) throw new Error("密钥验证超时，请检查网络或稍后重试。");
    throw error;
  }
}
