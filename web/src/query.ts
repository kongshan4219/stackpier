import { useEffect, useRef, useState } from "react";

type Query<T> = { data?: T; error?: unknown; loading: boolean };

export function useQuery<T>(read: (signal: AbortSignal) => Promise<T>, refresh: number | string) {
  const [state, setState] = useState<Query<T>>({ loading: true });
  const [revision, setRevision] = useState(0);
  const active = useRef<AbortController | null>(null);

  useEffect(() => {
    const controller = new AbortController();
    active.current = controller;
    setState((previous) => ({ data: previous.data, loading: true }));
    read(controller.signal).then(
      (data) => {
        if (!controller.signal.aborted) setState({ data, loading: false });
      },
      (error: unknown) => {
        if (!controller.signal.aborted) {
          setState((previous) => ({ data: previous.data, error, loading: false }));
        }
      },
    );
    return () => controller.abort();
  }, [read, refresh, revision]);

  return {
    ...state,
    reload: () => setRevision((previous) => previous + 1),
    replace(data: T) {
      active.current?.abort();
      setState({ data, loading: false });
    },
  };
}
