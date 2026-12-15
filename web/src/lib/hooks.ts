import { useCallback, useEffect, useRef, useState } from "react";

export interface AsyncState<T> {
  data: T | undefined;
  error: unknown;
  loading: boolean;
  /** Re-run the loader; keeps showing the previous data while it runs. */
  reload: () => Promise<void>;
  setData: (next: T | ((prev: T | undefined) => T)) => void;
}

/**
 * Load data on mount (and whenever `deps` change). Stale responses from a
 * superseded run are dropped. Pass a query key to keep data and errors scoped
 * to the active query while still allowing same-query reloads.
 */
export function useAsync<T>(
  loader: (signal: AbortSignal) => Promise<T>,
  deps: unknown[],
  queryKey?: string,
): AsyncState<T> & { reloadIfIdle: () => void } {
  const [result, setResult] = useState<{
    queryKey: string | undefined;
    data?: T;
    error: unknown;
    loading: boolean;
  }>();
  const active = result?.queryKey === queryKey ? result : undefined;
  const runId = useRef(0);
  const controller = useRef<AbortController | null>(null);
  const request = useRef({ loader, queryKey });
  request.current = { loader, queryKey };

  const run = useCallback(async () => {
    const id = ++runId.current;
    controller.current?.abort();
    const ctl = new AbortController();
    controller.current = ctl;
    const { loader, queryKey } = request.current;
    setResult((prev) => ({
      queryKey,
      data: prev?.queryKey === queryKey ? prev?.data : undefined,
      error: prev?.queryKey === queryKey ? prev?.error : null,
      loading: true,
    }));
    try {
      const data = await loader(ctl.signal);
      if (id !== runId.current || ctl.signal.aborted) return;
      setResult({ queryKey, data, error: null, loading: false });
    } catch (e) {
      if (id !== runId.current || ctl.signal.aborted) return;
      setResult((prev) => ({ queryKey, data: prev?.data, error: e, loading: false }));
    } finally {
      if (id === runId.current) {
        controller.current = null;
      }
    }
  }, []);

  useEffect(() => {
    void run();
    return () => controller.current?.abort();
  }, [queryKey, ...deps]);

  const setData = useCallback((next: T | ((prev: T | undefined) => T)) => {
    const { queryKey } = request.current;
    setResult((prev) => {
      const active = prev?.queryKey === queryKey ? prev : undefined;
      const data =
        typeof next === "function" ? (next as (p: T | undefined) => T)(active?.data) : next;
      return { queryKey, data, error: active?.error ?? null, loading: active?.loading ?? true };
    });
  }, []);

  const reloadIfIdle = useCallback(() => {
    if (!controller.current) void run();
  }, [run]);

  return {
    data: active?.data,
    error: active?.error ?? null,
    loading: active?.loading ?? true,
    reload: run,
    reloadIfIdle,
    setData,
  };
}

/** Re-run `fn` every `ms` while the tab is visible. */
export function useInterval(fn: () => void, ms: number | null): void {
  const ref = useRef(fn);
  ref.current = fn;
  useEffect(() => {
    if (ms === null) return;
    const tick = () => {
      if (document.visibilityState !== "hidden") ref.current();
    };
    const t = window.setInterval(tick, ms);
    return () => window.clearInterval(t);
  }, [ms]);
}

export function useDebouncedValue<T>(value: T, ms: number): T {
  const [debounced, setDebounced] = useState(value);
  useEffect(() => {
    const t = window.setTimeout(() => setDebounced(value), ms);
    return () => window.clearTimeout(t);
  }, [value, ms]);
  return debounced;
}

/** Media query as state (for compact layouts on phones). */
export function useMediaQuery(query: string): boolean {
  const get = () =>
    typeof window !== "undefined" && typeof window.matchMedia === "function"
      ? window.matchMedia(query).matches
      : false;
  const [matches, setMatches] = useState(get);
  useEffect(() => {
    if (typeof window.matchMedia !== "function") return;
    const m = window.matchMedia(query);
    const on = () => setMatches(m.matches);
    on();
    m.addEventListener("change", on);
    return () => m.removeEventListener("change", on);
  }, [query]);
  return matches;
}
