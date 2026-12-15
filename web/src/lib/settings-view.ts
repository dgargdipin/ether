import { createContext, useContext, useSyncExternalStore } from "react";
import { configPaths, useChangedSettings } from "./changed-settings";
import { useInRouterContext, useLocation } from "react-router-dom";

/**
 * What the owner has asked to see: only the essentials of a page (default),
 * every setting everywhere, or every setting on one page. A small external
 * store so rows, the page bar and the jump handler share it without a provider.
 */

export const SHOW_ALL_KEY = "ether.console.showAllSettings";

interface ViewState {
  /** Persisted: show every setting on every page. */
  showAll: boolean;
  /** Keys shown regardless of tier until the next page load (set by a jump). */
  revealed: ReadonlySet<string>;
  /** Pathnames where "Show all" was pressed. Not persisted. */
  expandedPages: ReadonlySet<string>;
}

function readShowAll(): boolean {
  try {
    return window.localStorage.getItem(SHOW_ALL_KEY) === "true";
  } catch {
    return false;
  }
}

let state: ViewState = { showAll: readShowAll(), revealed: new Set(), expandedPages: new Set() };
const listeners = new Set<() => void>();

function set(next: ViewState) {
  state = next;
  for (const l of listeners) l();
}

function subscribe(l: () => void) {
  listeners.add(l);
  return () => {
    listeners.delete(l);
  };
}

/** Test hook: back to the stored default with nothing revealed. */
export function resetSettingsView() {
  set({ showAll: readShowAll(), revealed: new Set(), expandedPages: new Set() });
}

export function setShowAll(value: boolean) {
  try {
    window.localStorage.setItem(SHOW_ALL_KEY, String(value));
  } catch {
    // Storage can be unavailable (private mode); the choice then lasts until reload.
  }
  set({ ...state, showAll: value });
}

/** Show `key` whatever its tier, until the next page load. */
export function revealSetting(key: string) {
  if (!key || state.revealed.has(key)) return;
  set({ ...state, revealed: new Set(state.revealed).add(key) });
}

export function setPageExpanded(pathname: string, expanded: boolean) {
  if (state.expandedPages.has(pathname) === expanded) return;
  const pages = new Set(state.expandedPages);
  if (expanded) pages.add(pathname);
  else pages.delete(pathname);
  set({ ...state, expandedPages: pages });
}

export function useSettingsView(): ViewState {
  return useSyncExternalStore(
    subscribe,
    () => state,
    () => state,
  );
}

/** The current pathname, or "" when rendered outside a router. */
export function usePathname(): string {
  const inRouter = useInRouterContext();
  // The router context never changes for one component instance, so the call order is stable.
  // eslint-disable-next-line react-hooks/rules-of-hooks
  return inRouter ? useLocation().pathname : "";
}

/** Whether the setting differs from its default; a changed setting is never hidden by its tier. */
export function useIsChanged(key: string, scope?: string): boolean {
  const comparable = configPaths(key, scope).length > 0;
  return useChangedSettings(comparable).isChanged(key, scope);
}

/** True inside a "More options" disclosure: it already hides the row, so tiers do not. */
export const InsideMoreOptionsContext = createContext(false);

/** Set by a form for a field with a validation error: it must be seen. */
export const ForceVisibleContext = createContext(false);

/** Rows report here so the page bar can say how many are held back. `hidden` false = gated but shown. */
export interface PageRowsApi {
  report(id: string, hidden: boolean, el?: Element | null): () => void;
}
export const PageRowsContext = createContext<PageRowsApi | null>(null);

export function usePageRows() {
  return useContext(PageRowsContext);
}
