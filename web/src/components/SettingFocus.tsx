import { createContext, useContext, useEffect, useId, useRef, type ReactNode } from "react";
import { useLocation, useNavigate } from "react-router-dom";
import { tierOf } from "../lib/setting-tiers";
import {
  ForceVisibleContext,
  InsideMoreOptionsContext,
  revealSetting,
  useIsChanged,
  usePageRows,
  usePathname,
  useSettingsView,
} from "../lib/settings-view";

const PREFIX = "#setting=";

/**
 * A link that opens a page and points at one setting on it. `key` is the
 * row's `data-setting`; `more` is the `data-more` of the "More options"
 * disclosure that hides it. Both are stable ids, never display text.
 */
export function settingHref(href: string, key: string, more?: string): string {
  const q = new URLSearchParams({ s: key });
  if (more) q.set("m", more);
  return `${href}${PREFIX}${q.toString()}`;
}

/** The key of the setting row being rendered, for the explanation lookup. */
export const SettingIdContext = createContext<string | undefined>(undefined);

/** The config section of the schema field being rendered, for keys several forms reuse. */
export const SettingScopeContext = createContext<string | undefined>(undefined);

/**
 * Marks one setting row so a ⌘K jump can find it by key. A setting whose tier
 * is "more" or "expert" is not rendered (only an empty `data-setting-hidden`
 * marker is) until the owner asks for it, unless: "Show all" is on, this page
 * was expanded, a jump revealed the key, the row is already behind a "More
 * options" disclosure, a field error needs seeing, or the value is not the
 * default. Rows with an unknown key are essential, so they are never hidden.
 */
export function SettingAnchor({
  id,
  scope,
  forceVisible = false,
  children,
}: {
  id: string;
  /** Config section of a schema field; selects the "scope/key" explain entry. */
  scope?: string;
  forceVisible?: boolean;
  children: ReactNode;
}) {
  const view = useSettingsView();
  const pathname = usePathname();
  const insideMore = useContext(InsideMoreOptionsContext);
  const forced = useContext(ForceVisibleContext) || forceVisible;
  const changed = useIsChanged(id, scope);
  const rows = usePageRows();
  const rowId = useId();
  // Held back by its tier, whatever the view says; the page bar counts these.
  const gated =
    tierOf(id, scope) !== "essential" &&
    !insideMore &&
    !forced &&
    !changed &&
    !view.revealed.has(id);
  // Fail safe: with no page provider there is no bar to reveal the row, so show it.
  const hidden = !!rows && gated && !view.showAll && !view.expandedPages.has(pathname);
  const el = useRef<HTMLDivElement>(null);
  useEffect(() => {
    if (!gated) return;
    return rows?.report(rowId, hidden, el.current);
  }, [gated, hidden, rows, rowId]);
  if (hidden) return <div ref={el} data-setting-hidden={id} hidden />;
  return (
    <div ref={el} data-setting={id}>
      <SettingIdContext.Provider value={id}>
        <SettingScopeContext.Provider value={scope}>{children}</SettingScopeContext.Provider>
      </SettingIdContext.Provider>
    </div>
  );
}

function byData<T extends HTMLElement>(
  root: ParentNode,
  selector: string,
  attr: "setting" | "more" | "settingUnavailable",
  value: string,
): T | null {
  return (
    Array.from(root.querySelectorAll<T>(selector)).find(
      (el) => el.dataset[attr] === value && !el.parentElement?.closest("[hidden]"),
    ) ?? null
  );
}

/**
 * Follows a ⌘K jump to one setting: waits for the page to render, opens the
 * "More options" disclosure that hides it, then scrolls to and highlights it.
 */
export function SettingFocus() {
  const location = useLocation();
  const navigate = useNavigate();
  useEffect(() => {
    if (!location.hash.startsWith(PREFIX)) return;
    const q = new URLSearchParams(location.hash.slice(PREFIX.length));
    const key = q.get("s") ?? "";
    const more = q.get("m");
    // A tiered row is not rendered until revealed, so reveal before looking for it.
    revealSetting(key);
    let tries = 0;
    let opened = false;
    const timer = window.setInterval(() => {
      tries++;
      const root = document.querySelector("main") ?? document.body;
      let anchor = key
        ? byData<HTMLElement>(document.body, "[data-setting]", "setting", key)
        : null;
      if (key && !anchor) {
        const unavailable = byData<HTMLElement>(
          document.body,
          "[data-setting-unavailable]",
          "settingUnavailable",
          key,
        );
        const controller = unavailable?.dataset.settingController;
        if (controller) {
          revealSetting(controller);
          anchor = byData<HTMLElement>(document.body, "[data-setting]", "setting", controller);
        }
      }
      const row = anchor?.closest<HTMLElement>(".px-5") ?? anchor;
      if (row) {
        window.clearInterval(timer);
        row.scrollIntoView({ block: "center", behavior: "smooth" });
        row.classList.add("setting-focus");
        window.setTimeout(() => row.classList.remove("setting-focus"), 2400);
        navigate(`${location.pathname}${location.search}`, { replace: true });
        return;
      }
      if (more && !opened) {
        const button = byData<HTMLButtonElement>(
          root,
          'button[aria-expanded="false"][data-more]',
          "more",
          more,
        );
        if (button) {
          button.click();
          opened = true;
        }
      }
      if (tries > 40) {
        window.clearInterval(timer);
        navigate(`${location.pathname}${location.search}`, { replace: true });
      }
    }, 100);
    return () => window.clearInterval(timer);
  }, [location.hash, location.pathname, location.search, navigate]);
  return null;
}
