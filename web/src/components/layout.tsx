import { SubtabNav as AppKitSubtabNav, cn } from "@braedonsaunders/appkit-ui";
import { useRef, type ReactNode, type ComponentProps } from "react";
import { useNavigate, useParams } from "react-router-dom";
import { t } from "../i18n";
import { useFallbackDocumentTitle } from "../lib/document-title";
import { SavedConfigWarnings } from "./ConfigProblems";
import {
  PageHeader,
  PageSectionsProvider,
  PageStatusLine,
  keepScroll,
  pageGutters,
  type PageStatus,
  type PageTab,
} from "./PageHeader";

export function PageShell({ className, children }: { className?: string; children: ReactNode }) {
  return (
    <PageSectionsProvider>
      <div className={cn("reveal flex min-h-0 min-w-0 flex-1 flex-col bg-bg", className)}>
        {children}
      </div>
    </PageSectionsProvider>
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

/**
 * One layout for every multi-section page: a one-row header with URL-backed
 * tabs, then the active tab's content edited in place.
 */
export function DomainPage({
  title,
  description,
  actions,
  status,
  notices,
  base,
  tabs,
  active,
  tabHref,
  children,
  className,
  fit = false,
}: {
  title: string;
  description?: string;
  actions?: ReactNode;
  /** Live state of the tabs (source health). */
  status?: PageStatus[];
  /** Something is wrong or needs an answer, under the header. */
  notices?: ReactNode;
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
    <PageShell className="domain-page app-scroll">
      <PageHeader
        title={title}
        subtitle={description}
        actions={actions}
        status={status}
        notices={
          <>
            <SavedConfigWarnings />
            {notices}
          </>
        }
        tabs={
          tabs && {
            tabs,
            active: active ?? tabs[0]!.key,
            onSelect: (key) =>
              keepScroll(body, () => void navigate(tabHref?.(key) ?? `${base}/${key}`)),
            ariaLabel: t("{page} sections", { page: title }),
          }
        }
      />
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
          <PageStatusLine status={status} active={active} />
          {children}
        </div>
      </div>
    </PageShell>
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
        <div className="flex flex-wrap items-start justify-between gap-3 border-b border-border px-4 py-3.5 sm:px-5 sm:py-4">
          <div className="min-w-0">
            {title ? <h2 className="text-sm font-semibold text-fg">{title}</h2> : null}
            {description ? (
              <p className="mt-0.5 max-w-2xl text-sm text-fg-muted">{description}</p>
            ) : null}
          </div>
          {actions ? (
            <div className="flex max-w-full shrink-0 flex-wrap items-center gap-2">{actions}</div>
          ) : null}
        </div>
      ) : null}
      <div className={bodyClassName ?? "space-y-4 px-4 py-3.5 sm:px-5 sm:py-4"}>{children}</div>
      {footer ? (
        <div className="flex flex-wrap items-center justify-end gap-2 border-t border-border bg-bg-subtle px-4 py-3 sm:px-5">
          {footer}
        </div>
      ) : null}
    </section>
  );
}

/** Tabs inside a drawer or a card. A page's own tabs belong to its header. */
export function SubtabNav({
  actions,
  className,
  ...props
}: ComponentProps<typeof AppKitSubtabNav> & { actions?: ReactNode }) {
  const root = useRef<HTMLDivElement>(null);
  return (
    <div
      ref={root}
      className={cn(
        "mb-6",
        actions && "flex flex-wrap items-center justify-between gap-2 sm:gap-3",
      )}
    >
      <AppKitSubtabNav
        {...props}
        className={cn(actions && "min-w-0", className)}
        onSelect={(key) => keepScroll(root, () => props.onSelect?.(key))}
      />
      {actions ? (
        <div className="flex max-w-full shrink-0 flex-wrap items-center gap-2">{actions}</div>
      ) : null}
    </div>
  );
}
