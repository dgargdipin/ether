import { useCallback, useEffect, useRef, useState } from "react";
import { fetchAgentStatus } from "../../../components/agent/agentApi";
import type { CollectionSpec, TitleCard } from "../../../lib/contract";
import { pollDescription } from "../../../lib/descriptive-search";
import { normalizeSpec } from "../../../lib/rules";
import { useAsync } from "../../../lib/hooks";

export interface AISearchResult {
  key: string;
  query: string;
  busy: boolean;
  spec?: CollectionSpec;
  items?: TitleCard[];
  error: boolean;
}

export function useCatalogAISearch(key: string, query: string, path: string) {
  const capability = useAsync(() => fetchAgentStatus(), []);
  const [result, setResult] = useState<AISearchResult | null>(null);
  const current = useRef<AbortController | null>(null);
  const stop = useCallback(() => {
    current.current?.abort();
    current.current = null;
    setResult((previous) => (previous ? { ...previous, busy: false } : null));
  }, []);
  useEffect(() => {
    setResult(null);
    return () => {
      current.current?.abort();
      current.current = null;
    };
  }, [key, query, path]);

  const start = useCallback(async () => {
    if (!capability.data?.enabled || !query.trim()) return;
    current.current?.abort();
    const run = new AbortController();
    current.current = run;
    const live = () => current.current === run && !run.signal.aborted;
    const update = (patch: Partial<AISearchResult>) => {
      if (live())
        setResult((previous) => (previous?.key === key ? { ...previous, ...patch } : previous));
    };
    setResult({ key, query, busy: true, error: false });
    const publish = ({ items, spec }: { items: TitleCard[]; spec?: CollectionSpec | null }) => {
      if (items.length) update({ items, spec: spec ? normalizeSpec(spec) : undefined });
    };
    try {
      const final = await pollDescription(path, run.signal, publish);
      if (final.state === "ready") {
        update({
          items: final.items,
          spec: final.items.length && final.spec ? normalizeSpec(final.spec) : undefined,
        });
      } else {
        update({ error: true });
      }
    } catch {
      update({ error: true });
    } finally {
      update({ busy: false });
      if (current.current === run) current.current = null;
    }
  }, [key, query, path, capability.data?.enabled]);
  return {
    enabled: capability.data?.enabled === true,
    checking: capability.loading,
    result: result?.key === key && result.query === query ? result : null,
    start,
    stop,
  };
}
