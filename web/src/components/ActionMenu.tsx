import {
  Button,
  ContextMenu,
  useContextMenu,
  type ContextMenuEntry,
} from "@braedonsaunders/appkit-ui";
import { MoreHorizontal } from "lucide-react";
import { useEffect, useRef, useState, type ReactNode, type MouseEvent } from "react";
import { createPortal } from "react-dom";
import { useAnchoredPanel } from "./AnchoredPanel";
import { t } from "../i18n";

/** A button that opens an AppKit context menu below itself (kebab by default). */
export function ActionMenu({
  items,
  label = t("More actions"),
  children,
  variant = "ghost",
  size = "icon",
  className,
  scrollable = false,
}: {
  items: ContextMenuEntry[];
  label?: string;
  children?: ReactNode;
  variant?: "ghost" | "outline" | "default" | "subtle" | "secondary";
  size?: "sm" | "icon" | "md";
  className?: string;
  scrollable?: boolean;
}) {
  const menu = useContextMenu();
  const trigger = useRef<HTMLButtonElement>(null);
  const panel = useRef<HTMLDivElement>(null);
  const [open, setOpen] = useState(false);
  const style = useAnchoredPanel(trigger, open, 260, 440);
  useEffect(() => {
    if (!open) return;
    panel.current
      ?.querySelector<HTMLButtonElement>("button:not([disabled])")
      ?.focus({ preventScroll: true });
    const closeOutside = (event: PointerEvent) => {
      if (
        !panel.current?.contains(event.target as Node) &&
        !trigger.current?.contains(event.target as Node)
      )
        setOpen(false);
    };
    document.addEventListener("pointerdown", closeOutside);
    return () => document.removeEventListener("pointerdown", closeOutside);
  }, [open, Boolean(style)]);
  return (
    <>
      <Button
        ref={trigger}
        type="button"
        variant={variant}
        size={size}
        aria-label={children ? undefined : label}
        aria-haspopup="menu"
        aria-expanded={scrollable ? open : menu.open}
        className={className ?? (size === "icon" ? "size-8" : undefined)}
        onClick={(e: MouseEvent<HTMLButtonElement>) => {
          e.stopPropagation();
          if (scrollable) setOpen(!open);
          else menu.openBelow(e.currentTarget);
        }}
      >
        {children ?? <MoreHorizontal size={16} />}
      </Button>
      {scrollable ? (
        open &&
        style &&
        createPortal(
          <div
            ref={panel}
            style={style}
            role="menu"
            data-ui-overlay
            className="z-[70] overflow-y-auto rounded-md border border-border bg-elevated p-1 shadow-lg"
            onKeyDown={(event) => {
              if (event.key === "Tab" || event.key === "Escape") {
                setOpen(false);
                trigger.current?.focus();
                if (event.key === "Escape") event.stopPropagation();
              }
              if (["ArrowUp", "ArrowDown", "Home", "End"].includes(event.key)) {
                event.preventDefault();
                const buttons = [
                  ...event.currentTarget.querySelectorAll<HTMLButtonElement>(
                    "button:not([disabled])",
                  ),
                ];
                const current = buttons.indexOf(document.activeElement as HTMLButtonElement);
                const next =
                  event.key === "Home"
                    ? 0
                    : event.key === "End"
                      ? buttons.length - 1
                      : (current + (event.key === "ArrowDown" ? 1 : -1) + buttons.length) %
                        buttons.length;
                buttons[next]?.focus();
              }
            }}
          >
            {items.map((item) =>
              "separator" in item ? (
                <div key={item.key} role="separator" className="my-1 h-px bg-border" />
              ) : (
                <button
                  key={item.key}
                  type="button"
                  role="menuitem"
                  disabled={item.disabled}
                  className="block w-full rounded px-2 py-1.5 text-start text-sm hover:bg-surface-hover focus-visible:bg-surface-hover disabled:opacity-50"
                  onClick={() => {
                    setOpen(false);
                    trigger.current?.focus();
                    item.onSelect();
                  }}
                >
                  {item.label}
                </button>
              ),
            )}
          </div>,
          document.body,
        )
      ) : (
        <ContextMenu open={menu.open} position={menu.position} items={items} onClose={menu.close} />
      )}
    </>
  );
}
