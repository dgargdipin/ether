import { cn } from "@braedonsaunders/appkit-ui";
import { createContext, useState, type ReactNode } from "react";
import { PageBand, PageShell, pageGutters } from "./layout";
import { useFallbackDocumentTitle } from "../lib/document-title";

export const WorkspaceOverlayContext = createContext<HTMLDivElement | null>(null);

/**
 * Full-height studio pages (HomeScreen, Live TV): a one-line header, then
 * controls on the left third and the live result on the right two thirds,
 * each scrolling on its own. Below `lg` the two stack and scroll together.
 */
export function Workspace({
  status,
  tabs,
  leading,
  title,
  hideHeader = false,
  titleIcon,
  titleBadges,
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
}: {
  status?: ReactNode;
  tabs?: ReactNode;
  /** Before the title, such as a small back link. */
  leading?: ReactNode;
  title: string;
  /** Keep the accessible heading and document title without a page band. */
  hideHeader?: boolean;
  titleIcon?: ReactNode;
  titleBadges?: ReactNode;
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
}) {
  const [overlay, setOverlay] = useState<HTMLDivElement | null>(null);
  useFallbackDocumentTitle([title]);
  return (
    <WorkspaceOverlayContext.Provider value={overlay}>
      <PageShell className="relative overflow-x-hidden">
        {hideHeader ? (
          <h1 className="sr-only">{title}</h1>
        ) : (
          <PageBand
            title={title}
            leading={leading}
            titleIcon={titleIcon}
            titleBadges={titleBadges}
            subtitle={subtitle}
            actions={actions}
            status={status}
            tabs={tabs}
          />
        )}
        {children != null && contentClassName !== undefined ? (
          <div className="app-scroll min-h-0 flex-1 overflow-y-auto">
            <div className={cn(pageGutters, "py-4 sm:py-6", contentClassName)}>{children}</div>
          </div>
        ) : (
          (children ?? (
            <div
              data-workspace-scroll=""
              className="app-scroll min-h-0 flex-1 overflow-x-hidden overflow-y-auto lg:grid lg:grid-cols-3 lg:overflow-hidden"
            >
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
        "sticky top-0 z-20 shrink-0 space-y-2 border-b border-border bg-surface px-3 pt-3 backdrop-blur sm:px-4",
        className,
      )}
    >
      {children}
    </div>
  );
}
