import {
  Button,
  ContextMenu,
  useContextMenu,
  cn,
  type ContextMenuEntry,
} from "@braedonsaunders/appkit-ui";
import { MoreHorizontal } from "lucide-react";
import {
  useEffect,
  useRef,
  useState,
  type ReactNode,
  type MouseEvent,
  type RefObject,
} from "react";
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
  card = false,
  disabled,
  footer,
  triggerRef,
}: {
  items: ContextMenuEntry[];
  label?: string;
  children?: ReactNode;
  variant?: "ghost" | "outline" | "default" | "subtle" | "secondary";
  size?: "sm" | "icon" | "md";
  className?: string;
  scrollable?: boolean;
  /** Also open at the cursor from the nearest data-card-actions container. */
  card?: boolean;
  disabled?: boolean;
  footer?: ReactNode;
  triggerRef?: RefObject<HTMLButtonElement | null>;
}) {
  const menu = useContextMenu();
  const ownTrigger = useRef<HTMLButtonElement>(null);
  const trigger = triggerRef ?? ownTrigger;
  const panel = useRef<HTMLDivElement>(null);
  const [open, setOpen] = useState(false);
  const style = useAnchoredPanel(trigger, open, 260, 440);
  const { openAt } = menu;
  useEffect(() => {
    if (!card) return;
    const container = trigger.current?.closest("[data-card-actions]");
    const openFromCard = (event: Event) => {
      if (
        event.defaultPrevented ||
        !(event.target instanceof Element) ||
        event.target.closest(
          "a, input, select, textarea, [role=textbox], [contenteditable]:not([contenteditable=false]), [data-ui-overlay]",
        ) ||
        event.target.closest("[data-card-actions]") !== container
      )
        return;
      const { clientX, clientY } = event as globalThis.MouseEvent;
      event.preventDefault();
      event.stopPropagation();
      setOpen(false);
      openAt(clientX, clientY);
    };
    container?.addEventListener("contextmenu", openFromCard);
    return () => container?.removeEventListener("contextmenu", openFromCard);
  }, [card, openAt, trigger]);
  useEffect(() => {
    if (!open) return;
    panel.current
      ?.querySelector<HTMLButtonElement>("button:not([disabled])")
      ?.focus({ preventScroll: true });
    const closeOutside = (event: PointerEvent) => {
      const node = event.target instanceof Node ? event.target : null;
      if (node && (panel.current?.contains(node) || trigger.current?.contains(node))) return;
      setOpen(false);
    };
    const closeOnEscape = (event: KeyboardEvent) => {
      if (event.key === "Escape") {
        setOpen(false);
        trigger.current?.focus();
      }
    };
    document.addEventListener("pointerdown", closeOutside);
    document.addEventListener("keydown", closeOnEscape);
    return () => {
      document.removeEventListener("pointerdown", closeOutside);
      document.removeEventListener("keydown", closeOnEscape);
    };
  }, [open, Boolean(style), trigger]);
  return (
    <>
      <Button
        ref={trigger}
        type="button"
        disabled={disabled}
        variant={variant}
        size={size}
        aria-label={children ? undefined : label}
        aria-haspopup="menu"
        aria-expanded={open || menu.open}
        className={cn(
          className ?? (size === "icon" ? "size-8" : undefined),
          "max-md:min-h-10",
          size === "icon" && "max-md:min-w-10",
        )}
        onClick={(e: MouseEvent<HTMLButtonElement>) => {
          e.stopPropagation();
          if (scrollable) {
            menu.close();
            setOpen(!open);
          } else menu.openBelow(e.currentTarget);
        }}
      >
        {children ?? <MoreHorizontal size={16} />}
      </Button>
      {scrollable &&
        open &&
        style &&
        createPortal(
          <div
            ref={panel}
            style={style}
            role="menu"
            data-ui-overlay
            className="z-[70] max-w-[calc(100vw-1rem)] overflow-y-auto rounded-md border border-border bg-elevated p-1 shadow-lg"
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
                  className={cn(
                    "flex min-h-10 w-full items-center gap-2 rounded px-2 py-1.5 text-start text-sm hover:bg-surface-hover focus-visible:bg-surface-hover disabled:opacity-50 md:min-h-0",
                    item.danger && "text-danger",
                  )}
                  onClick={() => {
                    setOpen(false);
                    trigger.current?.focus();
                    item.onSelect();
                  }}
                >
                  {item.icon && <item.icon className="size-4 shrink-0" />}
                  {item.label}
                </button>
              ),
            )}
            {footer}
          </div>,
          document.body,
        )}
      <ContextMenu open={menu.open} position={menu.position} items={items} onClose={menu.close} />
    </>
  );
}
