import type { Api } from "../../src/api";

// The caller chooses T for each endpoint in the same way as the real API client.
export function mockApi(dataFor: (path: string, options: RequestInit) => unknown): Api {
  return async <T>(path: string, options: RequestInit = {}) => ({
    data: await dataFor(path, options) as T,
  });
}

export function deferred<T>() {
  let resolve!: (value: T) => void;
  const promise = new Promise<T>((accept) => { resolve = accept; });
  return { promise, resolve };
}
