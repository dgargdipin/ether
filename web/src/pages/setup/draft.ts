import type { EtherConfig, Indexer } from "../../lib/types";

export const sameValue = (left: unknown, right: unknown) =>
  left === right || JSON.stringify(left) === JSON.stringify(right);

function localFields<T extends object>(base: T, draft: T, fresh: T): T {
  const merged = { ...fresh };
  for (const key of Object.keys({ ...base, ...draft }) as (keyof T)[]) {
    if (!sameValue(base[key], draft[key])) {
      if (key in draft) merged[key] = draft[key];
      else delete merged[key];
    }
  }
  return merged;
}

function rebaseRows<T extends { id: string }>(base: T[], draft: T[], fresh: T[]): T[] {
  const before = new Map(base.map((row) => [row.id, row]));
  const edited = new Map(draft.map((row) => [row.id, row]));
  const merged = fresh.flatMap((row) => {
    const original = before.get(row.id);
    const local = edited.get(row.id);
    edited.delete(row.id);
    if (!local) return original ? [] : [row];
    return [original ? localFields(original, local, row) : local];
  });
  // Keep draft-only rows, including edits to rows removed by the server.
  for (const row of edited.values()) {
    if (!sameValue(before.get(row.id), row)) merged.push(row);
  }
  return merged;
}

export function rebaseSetupDraft(base: EtherConfig, draft: EtherConfig, fresh: EtherConfig) {
  const merged = {
    ...fresh,
    indexers: rebaseRows(base.indexers ?? [], draft.indexers ?? [], fresh.indexers ?? []),
    usenet: {
      ...fresh.usenet,
      providers: rebaseRows(
        base.usenet.providers ?? [],
        draft.usenet.providers ?? [],
        fresh.usenet.providers ?? [],
      ),
    },
    catalog: localFields(base.catalog, draft.catalog, fresh.catalog),
    cache: localFields(base.cache, draft.cache, fresh.cache),
  };
  if (fresh.debrid) {
    merged.debrid = {
      ...fresh.debrid,
      providers: rebaseRows(
        base.debrid?.providers ?? [],
        draft.debrid?.providers ?? [],
        fresh.debrid.providers ?? [],
      ),
    };
  }
  return merged;
}

export function setupStepDraft(
  step: string,
  base: EtherConfig,
  draft: EtherConfig,
  presetChanges: ReadonlyMap<string, Indexer | null>,
): EtherConfig {
  switch (step) {
    case "sources": {
      const indexers = (base.indexers ?? []).filter((row) => !presetChanges.has(row.id));
      for (const row of presetChanges.values()) {
        if (row) indexers.push(row);
      }
      return { ...base, usenet: draft.usenet, debrid: draft.debrid, indexers };
    }
    case "indexers":
      return { ...base, indexers: draft.indexers };
    case "language":
    case "catalog":
      return { ...base, catalog: draft.catalog };
    case "cache":
      return { ...base, cache: draft.cache };
    default:
      return base;
  }
}

export function prioritizeNewRows<T extends { id: string; priority: number }>(
  current: T[],
  next: T[],
): T[] {
  const ids = new Set(current.map((row) => row.id));
  let priority = current.reduce((highest, row) => Math.max(highest, row.priority), -1);
  return next.map((row) => (ids.has(row.id) ? row : { ...row, priority: ++priority }));
}

export const providerConnection = (
  row: NonNullable<EtherConfig["usenet"]["providers"]>[number],
) => [row.host.trim(), row.port, row.tls, row.username, row.password, row.connections];

export const debridConnection = (
  row: NonNullable<NonNullable<EtherConfig["debrid"]>["providers"]>[number],
) => [row.kind, row.apiKey, row.baseUrl];

export const indexerConnection = (row: Indexer) => [
  row.url.trim(),
  row.apiKey,
  row.kind ?? "",
  row.protocol ?? "",
  row.timeoutSeconds,
];

export function draftConnections(config: EtherConfig | null) {
  return new Map<string, unknown>([
    ...(config?.usenet.providers ?? []).map(
      (row) => [`provider:${row.id}`, providerConnection(row)] as const,
    ),
    ...(config?.debrid?.providers ?? []).map(
      (row) => [`debrid:${row.id}`, debridConnection(row)] as const,
    ),
    ...(config?.indexers ?? []).map(
      (row) => [`indexer:${row.id}`, indexerConnection(row)] as const,
    ),
  ]);
}
