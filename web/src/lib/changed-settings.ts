import { useEffect, useSyncExternalStore } from "react";
import { api } from "./api";
import { explainEntry, explainId, explainIds, splitExplainId } from "./explain";

/**
 * Which settings differ from the server's defaults. A setting is comparable
 * when its explain entry has `config` path(s). The server returns the live
 * config and its comparison baseline together, and saves refresh both.
 */

function isEmpty(v: unknown): boolean {
  if (v === undefined || v === null || v === "" || v === 0 || v === false) return true;
  if (Array.isArray(v)) return v.length === 0;
  if (typeof v === "object") return Object.values(v as object).every(isEmpty);
  return false;
}

/** Deep equality where every "empty" form (undefined, null, "", 0, false, [], {}) is one value. */
export function sameSetting(a: unknown, b: unknown): boolean {
  const ea = isEmpty(a);
  const eb = isEmpty(b);
  if (ea || eb) return ea && eb;
  if (Array.isArray(a) || Array.isArray(b)) {
    if (!Array.isArray(a) || !Array.isArray(b) || a.length !== b.length) return false;
    return a.every((x, i) => sameSetting(x, b[i]));
  }
  if (typeof a === "object" && typeof b === "object") {
    const oa = a as Record<string, unknown>;
    const ob = b as Record<string, unknown>;
    const keys = new Set([...Object.keys(oa), ...Object.keys(ob)]);
    for (const k of keys) if (!sameSetting(oa[k], ob[k])) return false;
    return true;
  }
  return a === b;
}

/** Value at a dot path, or undefined when any step is missing. */
export function valueAt(root: unknown, path: string): unknown {
  let cur = root;
  for (const part of path.split(".")) {
    if (cur === null || typeof cur !== "object") return undefined;
    cur = (cur as Record<string, unknown>)[part];
  }
  return cur;
}

export function configPaths(key: string, scope?: string): string[] {
  const c = explainEntry(key, scope)?.config;
  return c === undefined ? [] : Array.isArray(c) ? c : [c];
}

/** True when any of the key's config paths differs between `config` and `defaults`. */
export function differsFromDefault(
  key: string,
  config: unknown,
  defaults: unknown,
  scope?: string,
): boolean {
  return configPaths(key, scope).some(
    (p) => !sameSetting(valueAt(config, p), valueAt(defaults, p)),
  );
}

interface Loaded {
  changed: ReadonlySet<string>;
}

let loaded: Loaded | null = null;
let request: Promise<Loaded> | null = null;
const listeners = new Set<() => void>();

export function loadChangedSettings(): Promise<Loaded> {
  if (request) return request;
  const pending: Promise<Loaded> = api
    .getConfigComparison()
    .then(({ config, defaults }) => {
      const changed = new Set<string>();
      for (const id of explainIds()) {
        const { scope, key } = splitExplainId(id);
        if (differsFromDefault(key, config, defaults, scope)) changed.add(id);
      }
      return { changed };
    })
    .catch(() => ({ changed: new Set<string>() }))
    .then((result) => {
      // A save may have started a newer read while this request was in flight.
      if (request !== pending) return request ?? result;
      loaded = result;
      for (const listener of listeners) listener();
      return result;
    });
  request = pending;
  return pending;
}

export function refreshChangedSettings() {
  request = null;
  void loadChangedSettings();
}

/** Test hook: forget what was loaded. */
export function resetChangedSettings() {
  loaded = null;
  request = null;
  for (const l of listeners) l();
}

function subscribe(l: () => void) {
  listeners.add(l);
  return () => {
    listeners.delete(l);
  };
}

export interface ChangedSettings {
  ready: boolean;
  isChanged(key: string, scope?: string): boolean;
  changedKeys: readonly string[];
}

const EMPTY: readonly string[] = [];

/** Pass `enabled` false to read without starting the load (rows with no config path). */
export function useChangedSettings(enabled = true): ChangedSettings {
  const snap = useSyncExternalStore(
    subscribe,
    () => loaded,
    () => loaded,
  );
  useEffect(() => {
    if (enabled && !snap) void loadChangedSettings();
  }, [enabled, snap]);
  return {
    ready: snap !== null,
    isChanged: (key, scope) => {
      const id = explainId(key, scope);
      return id !== undefined && (snap?.changed.has(id) ?? false);
    },
    changedKeys: snap ? [...snap.changed] : EMPTY,
  };
}

/** Whether the setting differs from its default. */
export function useIsChanged(key: string, scope?: string): boolean {
  const comparable = configPaths(key, scope).length > 0;
  return useChangedSettings(comparable).isChanged(key, scope);
}
