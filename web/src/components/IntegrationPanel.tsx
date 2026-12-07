import { Button } from "@braedonsaunders/appkit-ui";
import { useEffect, useId, useRef, type ComponentProps } from "react";
import type { Drawer } from "./Drawer";
import { t } from "../i18n";

export function IntegrationPanel({
  open,
  onClose,
  title,
  description,
  headerActions,
  subtabs,
  children,
  footer,
  reveal = false,
}: ComponentProps<typeof Drawer> & { reveal?: boolean }) {
  const heading = useId();
  const panel = useRef<HTMLElement>(null);
  useEffect(() => {
    if (open && reveal) {
      panel.current?.scrollIntoView?.({ block: "nearest" });
      panel.current?.focus({ preventScroll: true });
    }
  }, [open, reveal]);
  if (!open) return null;
  return (
    <section
      ref={panel}
      tabIndex={-1}
      aria-labelledby={heading}
      className="min-w-0 space-y-4 rounded-xl border border-border bg-surface p-5"
    >
      <header className="flex flex-wrap items-start justify-between gap-3">
        <div className="min-w-0 space-y-1">
          <h2 id={heading} className="text-lg font-semibold">
            {title}
          </h2>
          {description ? <div className="text-sm text-fg-muted">{description}</div> : null}
        </div>
        {headerActions}
        {reveal && !footer ? (
          <Button size="sm" variant="ghost" onClick={onClose}>
            {t("Close")}
          </Button>
        ) : null}
      </header>
      {subtabs}
      {children}
      {footer}
    </section>
  );
}
