import { SubtabNav as AppKitSubtabNav, cn } from "@braedonsaunders/appkit-ui";
import {
  createContext,
  useCallback,
  useContext,
  useEffect,
  useMemo,
  useRef,
  useState,
  type ReactNode,
  type ComponentProps,
  type RefObject,
} from "react";
import { OverflowTabs } from "./OverflowTabs";
import { useLocation, useNavigate, useParams } from "react-router-dom";
import { t, tn } from "../i18n";
import { useFallbackDocumentTitle } from "../lib/document-title";
import {
  PageRowsContext,
  setPageExpanded,
  setShowAll,
  useSettingsView,
  type PageRowsApi,
} from "../lib/settings-view";
import { SavedConfigWarnings } from "./ConfigProblems";

export interface PageTab {
  key: string;
  label: string;
  count?: number;
}

// Keep the header and page content aligned across both scrolling and split pages.
export const pageGutters = "mx-auto w-full max-w-(--breakpoint-2xl) px-4 sm:px-6";

export function PageShell({ className, children }: { className?: string; children: ReactNode }) {
  return (
    <div className={cn("reveal flex min-h-0 min-w-0 flex-1 flex-col bg-bg", className)}>
      {children}
    </div>
  );
}

export function PageBand({
  title,
  leading,
  titleIcon,
  titleBadges,
  subtitle,
  actions,
  status,
  tabs,
}: {
  title: string;
  leading?: ReactNode;
  titleIcon?: ReactNode;
  titleBadges?: ReactNode;
  subtitle?: ReactNode;
  actions?: ReactNode;
  status?: ReactNode;
  tabs?: ReactNode;
}) {
  return (
    <header className="shrink-0 border-b border-border bg-surface">
      <div className={cn(pageGutters, "space-y-2")}>
        <div className="flex min-h-14 flex-wrap items-center justify-between gap-x-4 gap-y-2 py-3">
          <div className="flex min-w-0 flex-[1_1_12rem] items-center gap-2">
            {leading ? <div className="shrink-0">{leading}</div> : null}
            <div className="min-w-0 space-y-1">
              <h1 className="flex items-center gap-2 text-xl font-semibold text-fg sm:text-2xl">
                {titleIcon}
                <span className="truncate">{title}</span>
                {titleBadges ? <span className="flex flex-wrap gap-2">{titleBadges}</span> : null}
              </h1>
              {subtitle ? (
                <p className="hidden text-sm text-fg-muted sm:block">{subtitle}</p>
              ) : null}
            </div>
          </div>
          {actions ? (
            <div className="flex min-w-0 max-w-full flex-wrap items-center gap-2 sm:ml-auto sm:justify-end">
              {actions}
            </div>
          ) : null}
        </div>
        {status}
        {tabs}
      </div>
    </header>
  );
}

/** The primary tab row, shared by scrolling pages and fixed workspaces. */
export function PageTabBar({
  actions,
  overflow = false,
  scrollRoot,
  onSelect,
  ...props
}: ComponentProps<typeof OverflowTabs> & {
  actions?: ReactNode;
  overflow?: boolean;
  scrollRoot?: RefObject<HTMLElement | null>;
}) {
  const root = useRef<HTMLDivElement>(null);
  const select = (key: string) => keepScroll(scrollRoot ?? root, () => onSelect(key));
  return (
    <div ref={root} className="page-tabs flex flex-wrap items-end gap-x-4 gap-y-2">
      <div className="min-w-[min(100%,14rem)] flex-1">
        {overflow ? (
          <OverflowTabs {...props} onSelect={select} />
        ) : (
          <AppKitSubtabNav {...props} tabs={[...props.tabs]} onSelect={select} />
        )}
      </div>
      {actions ? (
        <div className="flex max-w-full shrink-0 flex-wrap items-center gap-2 pb-2">{actions}</div>
      ) : null}
    </div>
  );
}

/**
 * The active tab of a domain page, read from the `:tab` route segment so every
 * tab is deep-linkable (search, health links, notifications all land on it).
 */
export function useRouteTab<K extends string>(tabs: readonly { key: K }[], fallback?: K): K {
  const { tab } = useParams();
  const match = tabs.find((x) => x.key === tab);
  return (match?.key ?? fallback ?? tabs[0]!.key) as K;
}

interface TieredRow {
  hidden: boolean;
  el: Element | null;
}

const PageRowsStateContext = createContext<ReadonlyMap<string, TieredRow>>(new Map());

/**
 * Collects the tiered setting rows mounted below it (see `SettingAnchor`) for a
 * `SettingsViewBar`. `DomainPage` includes one; a page with its own layout
 * wraps itself in this and renders the bar under its tab bar.
 */
export function SettingsViewProvider({ children }: { children: ReactNode }) {
  // Tiered setting rows on the mounted tab report here.
  const [tieredRows, setTieredRows] = useState<ReadonlyMap<string, TieredRow>>(new Map());
  const report = useCallback<PageRowsApi["report"]>((id, hidden, el = null) => {
    setTieredRows((m) => {
      const cur = m.get(id);
      return cur && cur.hidden === hidden && cur.el === el ? m : new Map(m).set(id, { hidden, el });
    });
    return () =>
      setTieredRows((m) => {
        if (!m.has(id)) return m;
        const next = new Map(m);
        next.delete(id);
        return next;
      });
  }, []);
  const rowsApi = useMemo<PageRowsApi>(() => ({ report }), [report]);
  return (
    <PageRowsContext.Provider value={rowsApi}>
      <PageRowsStateContext.Provider value={tieredRows}>{children}</PageRowsStateContext.Provider>
    </PageRowsContext.Provider>
  );
}

/** A row counts only when the owner can see where it is: no hidden ancestor above it. */
function rowOnScreen(el: Element | null): boolean {
  if (!el) return true;
  return !el.parentElement?.closest("[hidden]");
}

/**
 * Under the tab bar: says when the page shows only its essentials, and offers
 * the rest. Rendered only while a row on the current tab is held back by its tier.
 * Rows inside a mounted but hidden container (an inactive sub-tab) are not counted.
 * `inline` drops the bar's own border and gutters for use inside a page band.
 */
export function SettingsViewBar({ inline = false }: { inline?: boolean }) {
  const rows = useContext(PageRowsStateContext);
  const view = useSettingsView();
  const { pathname } = useLocation();
  const [counts, setCounts] = useState({ shown: 0, hidden: 0 });
  const [autoExpanded, setAutoExpanded] = useState<ReadonlySet<string>>(new Set());
  // Re-measured after every render: a container can turn hidden without any row changing.
  useEffect(() => {
    let shown = 0;
    let hidden = 0;
    for (const r of rows.values()) {
      if (!rowOnScreen(r.el)) continue;
      shown++;
      if (r.hidden) hidden++;
    }
    setCounts((c) => (c.shown === shown && c.hidden === hidden ? c : { shown, hidden }));
    // A tab with nothing essential on it would look empty: show all of it instead.
    if (hidden > 0 && !view.showAll && !view.expandedPages.has(pathname)) {
      const root = document.querySelector("main") ?? document.body;
      const anyVisible = Array.from(root.querySelectorAll("[data-setting]")).some(
        (el) => !el.closest("[hidden]"),
      );
      if (!anyVisible) {
        setAutoExpanded((pages) => (pages.has(pathname) ? pages : new Set(pages).add(pathname)));
        setPageExpanded(pathname, true);
      }
    }
  });
  if (counts.shown === 0) return null;
  // Nothing to offer on a tab that was opened in full because it had no essentials.
  if (autoExpanded.has(pathname) && view.expandedPages.has(pathname) && !view.showAll) return null;
  const everything = view.showAll || view.expandedPages.has(pathname);
  const hiddenCount = counts.hidden;
  if (!everything && hiddenCount === 0) return null;
  const buttonClass =
    "rounded font-medium text-primary underline-offset-2 hover:underline focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-primary";
  return (
    <div className={cn("shrink-0 bg-bg-subtle", inline ? "rounded-md" : "border-b border-border")}>
      <div
        className={cn(
          inline ? "px-3" : pageGutters,
          "flex flex-wrap items-center gap-x-3 gap-y-1 py-2 text-sm",
        )}
      >
        <span role="status" aria-label={t("Settings")} className="text-fg">
          {everything
            ? t("Showing every setting on this page.")
            : tn(
                hiddenCount,
                "Showing the essentials. {count} more setting on this page.",
                "Showing the essentials. {count} more settings on this page.",
              )}
        </span>
        <button
          type="button"
          className={buttonClass}
          onClick={() => {
            if (everything) {
              setShowAll(false);
              setPageExpanded(pathname, false);
            } else {
              setPageExpanded(pathname, true);
            }
          }}
        >
          {everything ? t("Essentials only") : t("Show all")}
        </button>
        {everything ? (
          <label className="flex items-center gap-2 text-fg-muted">
            <input
              type="checkbox"
              className="size-4 accent-primary focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-primary"
              checked={view.showAll}
              onChange={(e) => setShowAll(e.currentTarget.checked)}
            />
            {t("Always show every setting")}
          </label>
        ) : null}
      </div>
    </div>
  );
}

/**
 * One layout for every multi-section page: header, optional live status strip,
 * URL-backed tabs, then the active tab's content edited in place.
 */
export function DomainPage({
  title,
  description,
  actions,
  status,
  base,
  tabs,
  active,
  tabActions,
  tabHref,
  children,
  className,
  fit = false,
}: {
  title: string;
  description?: string;
  actions?: ReactNode;
  /** Controls for the active tab (filters), on the right of the tab row. */
  tabActions?: ReactNode;
  /** Live state shown above the tabs (health, budgets, now playing). */
  status?: ReactNode;
  /** Route prefix; tabs navigate to `${base}/${key}`. */
  base: string;
  /** Where a tab navigates instead, e.g. to carry a period shared by two tabs. */
  tabHref?: (key: string) => string;
  tabs?: readonly PageTab[];
  active?: string;
  children: ReactNode;
  className?: string;
  /**
   * The active tab fills the viewport height on desktop instead of the page
   * scrolling (dashboards, full-height tables). Children get a flex column
   * that takes the remaining height; give them min heights so a very short
   * window scrolls rather than crushing them.
   */
  fit?: boolean;
}) {
  const navigate = useNavigate();
  const body = useRef<HTMLDivElement>(null);
  const activeKey = active ?? tabs?.[0]?.key;
  const activeTabLabel =
    tabs && tabs.length > 1 && activeKey && activeKey !== "overview" && activeKey !== "flows"
      ? tabs.find((x) => x.key === activeKey)?.label
      : undefined;
  useFallbackDocumentTitle([title, activeTabLabel]);
  return (
    <SettingsViewProvider>
      <PageShell className="domain-page">
        <PageBand
          title={title}
          subtitle={description}
          actions={actions}
          status={
            <>
              <SavedConfigWarnings />
              {status}
            </>
          }
          tabs={
            tabs && tabs.length > 1 ? (
              <PageTabBar
                overflow
                scrollRoot={body}
                ariaLabel={t("{page} sections", { page: title })}
                active={active ?? tabs[0]!.key}
                onSelect={(key) => navigate(tabHref?.(key) ?? `${base}/${key}`)}
                tabs={tabs}
                actions={tabActions}
              />
            ) : null
          }
        />
        <SettingsViewBar />
        <div
          ref={body}
          className="domain-page-scroll app-scroll flex min-h-0 flex-1 flex-col overflow-y-auto"
        >
          <div
            className={cn(
              pageGutters,
              "py-4 sm:py-6",
              fit ? "flex flex-1 flex-col lg:min-h-0" : "space-y-6 pb-8 sm:pb-10",
              className,
            )}
          >
            {children}
          </div>
        </div>
      </PageShell>
    </SettingsViewProvider>
  );
}

/**
 * A titled block of in-place content. Use AppKit `SettingsSection` +
 * `SettingsRow` for label/control rows; use this for free-form content (lists,
 * previews, tools) that still needs the same card chrome.
 */
export function Section({
  title,
  description,
  actions,
  footer,
  children,
  className,
  bodyClassName,
  id,
}: {
  title?: ReactNode;
  description?: ReactNode;
  actions?: ReactNode;
  footer?: ReactNode;
  children: ReactNode;
  className?: string;
  bodyClassName?: string;
  id?: string;
}) {
  return (
    <section
      id={id}
      aria-label={typeof title === "string" ? title : undefined}
      className={cn("overflow-hidden rounded-xl border border-border bg-surface", className)}
    >
      {title || description || actions ? (
        <div className="flex flex-wrap items-start justify-between gap-3 border-b border-border px-5 py-4">
          <div className="min-w-0">
            {title ? <h2 className="text-sm font-semibold text-fg">{title}</h2> : null}
            {description ? (
              <p className="mt-0.5 max-w-2xl text-sm text-fg-muted">{description}</p>
            ) : null}
          </div>
          {actions ? (
            <div className="flex shrink-0 flex-wrap items-center gap-2">{actions}</div>
          ) : null}
        </div>
      ) : null}
      <div className={bodyClassName ?? "space-y-4 px-5 py-4"}>{children}</div>
      {footer ? (
        <div className="flex flex-wrap items-center justify-end gap-2 border-t border-border bg-bg-subtle px-5 py-3">
          {footer}
        </div>
      ) : null}
    </section>
  );
}

// All page tabs share spacing and retain their scroll container during selection.
/**
 * Run a tab switch without moving the viewport: every scroll ancestor of
 * `root` keeps its offset, and Chrome's scroll anchoring is turned off on the
 * app scroller so a shorter panel can't pull the page to the top.
 */
function keepScroll(root: RefObject<HTMLElement | null>, change: () => void) {
  const positions: [HTMLElement, number][] = [];
  let node: HTMLElement | null = root.current;
  while (node) {
    if (node.classList.contains("app-scroll")) node.style.overflowAnchor = "none";
    positions.push([node, node.scrollTop]);
    node = node.parentElement;
  }
  change();
  requestAnimationFrame(() => {
    for (const [element, top] of positions) element.scrollTop = top;
  });
}

export function SubtabNav({
  actions,
  className,
  ...props
}: ComponentProps<typeof AppKitSubtabNav> & { actions?: ReactNode }) {
  const root = useRef<HTMLDivElement>(null);
  return (
    <div ref={root} className={cn("mb-6", actions && "flex items-center justify-between gap-3")}>
      <AppKitSubtabNav
        {...props}
        className={cn(actions && "min-w-0", className)}
        onSelect={(key) => keepScroll(root, () => props.onSelect?.(key))}
      />
      {actions ? <div className="flex shrink-0 items-center gap-2">{actions}</div> : null}
    </div>
  );
}

/** URL-backed sections within a page, on the shared sub-tab template. */
export function PageSubtabs({
  active,
  onSelect,
  tabs,
  ariaLabel,
}: {
  active: string;
  onSelect: (key: string) => void;
  tabs: PageTab[];
  ariaLabel: string;
}) {
  return <SubtabNav active={active} onSelect={onSelect} tabs={tabs} ariaLabel={ariaLabel} />;
}
