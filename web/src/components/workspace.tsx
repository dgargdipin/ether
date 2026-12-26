import { cn } from "@braedonsaunders/appkit-ui";
import { createContext, useState, type ReactNode } from "react";
import { PageShell } from "./layout";
import { PageHeader, pageGutters, type PageStatus, type TabSet } from "./PageHeader";
import { useFallbackDocumentTitle } from "../lib/document-title";

export const WorkspaceOverlayContext = createContext<HTMLDivElement | null>(null);

/**
 * Full-height studio pages (HomeScreen, Live TV): a one-line header, then
 * controls on the left third and the live result on the right two thirds,
 * each scrolling on its own. Below `lg` (and on short viewports) the header
 * and panes stack into a single page scroll unless `fixed` is set.
 */
export function Workspace({
  status,
  notices,
  toolbar,
  tabs,
  leading,
  title,
  hideHeader = false,
  titleIcon,
  titleBadges,
  showTitleBadgesOnPhone,
  subtitle,
  actions,
  aside,
  asideLabel,
  asideClassName,
  main,
  mainLabel,
  mainClassName,
  contentClassName,
  children,
  bottom,
  fixed = false,
}: {
  /** Live state of the tabs. */
  status?: PageStatus[];
  /** Something is wrong or needs an answer, under the header. */
  notices?: ReactNode;
  /** The actions are a full-width studio toolbar that folds itself. */
  toolbar?: boolean;
  tabs?: TabSet;
  /** Before the title, such as a small back link. */
  leading?: ReactNode;
  title: string;
  /** Keep the accessible heading and document title without a page header. */
  hideHeader?: boolean;
  titleIcon?: ReactNode;
  titleBadges?: ReactNode;
  showTitleBadgesOnPhone?: boolean;
  subtitle?: ReactNode;
  actions?: ReactNode;
  aside?: ReactNode;
  asideLabel?: string;
  asideClassName?: string;
  main?: ReactNode;
  mainLabel?: string;
  mainClassName?: string;
  /** Use the shared scrolling body and gutters for single-pane workspaces. */
  contentClassName?: string;
  /** Rendered instead of the split (loading, empty and error states). */
  children?: ReactNode;
  bottom?: ReactNode;
  /** Lock the workspace to the viewport at every breakpoint so the page never scrolls. */
  fixed?: boolean;
}) {
  const [overlay, setOverlay] = useState<HTMLDivElement | null>(null);
  useFallbackDocumentTitle([title]);
  return (
    <WorkspaceOverlayContext.Provider value={overlay}>
      <PageShell className={fixed ? "relative overflow-hidden" : "relative overflow-x-hidden"}>
        <div
          data-workspace-scroll=""
          data-fixed-workspace={fixed ? "" : undefined}
          className={
            fixed
              ? "workspace-scroll-root flex min-h-0 flex-1 flex-col overflow-hidden"
              : "workspace-scroll-root app-scroll flex min-h-0 flex-1 flex-col overflow-x-clip overflow-y-auto lg:overflow-hidden"
          }
        >
          {hideHeader ? (
            <h1 className="sr-only">{title}</h1>
          ) : (
            <PageHeader
              title={title}
              leading={leading}
              titleIcon={titleIcon}
              titleBadges={titleBadges}
              showTitleBadgesOnPhone={showTitleBadgesOnPhone}
              subtitle={subtitle}
              actions={actions}
              toolbar={toolbar}
              status={status}
              notices={notices}
              tabs={tabs}
            />
          )}
          {children != null && contentClassName !== undefined ? (
            <div className="workspace-scroll-pane app-scroll min-h-0 flex-1 lg:overflow-y-auto">
              <div className={cn(pageGutters, "py-4 sm:py-6", contentClassName)}>{children}</div>
            </div>
          ) : (
            (children ?? (
              <div className="workspace-scroll-pane app-scroll min-h-0 flex-1 lg:grid lg:grid-cols-3 lg:overflow-hidden">
                <aside
                  className={cn(
                    "app-scroll flex flex-col border-b border-border bg-surface lg:col-span-1 lg:min-h-0 lg:overflow-y-auto lg:border-b-0 lg:border-r",
                    asideClassName,
                  )}
                  aria-label={asideLabel}
                >
                  {aside}
                </aside>
                <main
                  className={cn(
                    "app-scroll min-w-0 lg:col-span-2 lg:min-h-0 lg:overflow-y-auto",
                    mainClassName,
                  )}
                  aria-label={mainLabel}
                >
                  {main}
                </main>
              </div>
            ))
          )}
          {bottom}
        </div>
        <div
          ref={setOverlay}
          className="pointer-events-none absolute inset-x-3 bottom-3 z-40 flex justify-center"
        />
      </PageShell>
    </WorkspaceOverlayContext.Provider>
  );
}

/** The pinned top of a workspace panel: toolbar row + sub-tabs, flush to the top. */
export function PanelHead({ children, className }: { children: ReactNode; className?: string }) {
  return (
    <div
      className={cn(
        "panel-head z-20 shrink-0 space-y-2 border-b border-border bg-surface px-3 pt-3 backdrop-blur sm:px-4 lg:sticky lg:top-0",
        className,
      )}
    >
      {children}
    </div>
  );
}
