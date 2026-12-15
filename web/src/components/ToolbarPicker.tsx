import { Input, Popover, cn } from "@braedonsaunders/appkit-ui";
import { Check, ChevronDown, Filter, Search } from "lucide-react";
import { useEffect, useMemo, useRef, useState, type ReactNode } from "react";
import { getLocale, t } from "../i18n";

export interface ToolbarOption<T extends string> {
  value: T;
  label: string;
  /** Second line in the menu (never in the trigger). */
  hint?: string;
  icon?: ReactNode;
  /** Right-aligned adornment in the menu, e.g. an override count. */
  meta?: ReactNode;
  /** Section header; consecutive options sharing it are grouped. */
  group?: string;
}

/**
 * A compact toolbar dropdown: one chip-sized trigger, a popover menu that
 * becomes searchable once it is long. Lets a whole row of context (who,
 * which page, which device, when) sit on one line and still scale to a long
 * list of choices.
 */
export function ToolbarPicker<T extends string>({
  id,
  value,
  options,
  onChange,
  ariaLabel,
  disabled,
  trigger,
  iconOnly,
  searchPlaceholder = t("Search…"),
  searchable,
  className,
  menuClassName,
  footer,
  side,
  matchWidth,
  maxHeight = 352,
}: {
  id?: string;
  value: T;
  options: ToolbarOption<T>[];
  onChange: (v: T) => void;
  ariaLabel: string;
  disabled?: boolean;
  /** Override the trigger's content (defaults to the chosen option). */
  trigger?: ReactNode;
  /** Show only the chosen option's icon in the trigger. */
  iconOnly?: boolean;
  searchPlaceholder?: string;
  searchable?: boolean;
  className?: string;
  menuClassName?: string;
  footer?: ReactNode | ((close: () => void) => ReactNode);
  /** Open the menu above the trigger, e.g. in a sidebar footer. */
  side?: "top" | "bottom";
  /** Make the menu exactly as wide as a full-width trigger. */
  matchWidth?: boolean;
  /** Maximum menu height in pixels (defaults to 352). */
  maxHeight?: number;
}) {
  const [open, setOpen] = useState(false);
  const [q, setQ] = useState("");
  const triggerRef = useRef<HTMLButtonElement>(null);
  const [placement, setPlacement] = useState<{
    align: "start" | "end";
    side: "top" | "bottom";
    height: number;
  }>({ align: "start", side: side ?? "bottom", height: maxHeight });
  // The menu is portalled to <body>, so a full-width trigger hands its width
  // over as a custom property the menu's width class reads.
  const measure = () => {
    if (triggerRef.current) {
      const rect = triggerRef.current.getBoundingClientRect();
      const width = matchWidth ? rect.width : Math.min(288, window.innerWidth - 16);
      const above = rect.top - 12;
      const below = window.innerHeight - rect.bottom - 12;
      const expected = Math.min(maxHeight, options.length * 44 + (showSearch ? 44 : 0));
      const nextSide = side ?? (below < expected && above > below ? "top" : "bottom");
      const next = {
        align: rect.left + width > window.innerWidth - 8 ? ("end" as const) : ("start" as const),
        side: nextSide,
        height: Math.max(48, Math.min(maxHeight, nextSide === "top" ? above : below)),
      };
      setPlacement((previous) =>
        previous.align === next.align &&
        previous.side === next.side &&
        previous.height === next.height
          ? previous
          : next,
      );
    }
    if (matchWidth && triggerRef.current) {
      document.documentElement.style.setProperty(
        "--toolbar-picker-width",
        `${triggerRef.current.offsetWidth}px`,
      );
    }
  };
  const current = options.find((o) => o.value === value);
  const showSearch = searchable ?? options.length > 8;
  useEffect(() => {
    if (disabled && open) setOpen(false);
  }, [disabled, open]);
  useEffect(() => {
    if (!open) return;
    window.addEventListener("resize", measure);
    window.addEventListener("scroll", measure, true);
    return () => {
      window.removeEventListener("resize", measure);
      window.removeEventListener("scroll", measure, true);
    };
  }, [open, side, matchWidth, maxHeight, options.length, showSearch]);
  const shown = useMemo(() => {
    const needle = q.trim().toLowerCase();
    if (!needle) return options;
    return options.filter((o) =>
      `${o.label} ${o.hint ?? ""} ${o.group ?? ""}`.toLowerCase().includes(needle),
    );
  }, [options, q]);

  const pick = (v: T) => {
    onChange(v);
    setOpen(false);
    setQ("");
  };

  return (
    <Popover
      open={open}
      onOpenChange={(o) => {
        if (disabled && o) return;
        setOpen(o);
        if (!o) setQ("");
      }}
      align={placement.align}
      side={placement.side}
      className={cn(
        "max-w-[calc(100vw-1rem)]",
        matchWidth ? "w-[var(--toolbar-picker-width)] p-1" : "w-72 p-1",
        menuClassName,
      )}
      trigger={
        <button
          id={id}
          ref={triggerRef}
          type="button"
          disabled={disabled}
          aria-label={ariaLabel}
          aria-haspopup="menu"
          aria-expanded={open}
          title={iconOnly ? `${ariaLabel}: ${current?.label ?? ""}` : undefined}
          onClick={() => {
            if (disabled) return;
            measure();
            setOpen((o) => !o);
          }}
          className={cn(
            "inline-flex h-8 min-w-0 items-center gap-1.5 rounded-lg border border-border bg-surface px-2.5 text-sm font-medium text-fg shadow-xs transition-colors hover:border-border-strong hover:bg-surface-hover focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring/50 disabled:pointer-events-none disabled:opacity-50",
            open && "border-primary/40 bg-primary-subtle",
            className,
          )}
        >
          {trigger ?? (
            <>
              {current?.icon ? (
                <span className="grid shrink-0 place-items-center text-fg-muted">
                  {current.icon}
                </span>
              ) : null}
              {iconOnly ? null : <span className="min-w-0 truncate">{current?.label}</span>}
            </>
          )}
          <ChevronDown size={13} className="shrink-0 text-fg-subtle" aria-hidden />
        </button>
      }
    >
      <div
        role="menu"
        aria-label={ariaLabel}
        className="overflow-y-auto"
        style={{ maxHeight: placement.height }}
      >
        {showSearch ? (
          <div className="sticky top-0 z-10 bg-elevated p-1">
            <div className="relative">
              <Search
                size={13}
                className="pointer-events-none absolute left-2.5 top-1/2 -translate-y-1/2 text-fg-subtle"
                aria-hidden
              />
              <Input
                ref={(input) => {
                  if (input && !input.closest("[role=menu]")?.contains(document.activeElement)) {
                    input.focus({ preventScroll: true });
                  }
                }}
                value={q}
                onChange={(e) => setQ(e.currentTarget.value)}
                placeholder={searchPlaceholder}
                aria-label={searchPlaceholder}
                className="h-8 pl-7 text-sm"
              />
            </div>
          </div>
        ) : null}
        {shown.length === 0 ? (
          <p className="px-3 py-4 text-center text-xs text-fg-muted">{t("No matches")}</p>
        ) : null}
        {shown.map((o, i) => {
          const on = o.value === value;
          const header = o.group && o.group !== shown[i - 1]?.group ? o.group : null;
          return (
            <div key={o.value}>
              {header ? (
                <p className="px-2.5 pb-1 pt-2.5 text-[10.5px] font-semibold uppercase tracking-wider text-fg-subtle">
                  {header}
                </p>
              ) : null}
              <button
                type="button"
                role="menuitemradio"
                aria-checked={on}
                onClick={() => pick(o.value)}
                className={cn(
                  "flex w-full items-center gap-2.5 rounded-md px-2.5 py-1.5 text-left text-sm transition-colors focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring/50",
                  on ? "bg-primary-subtle text-primary" : "text-fg hover:bg-surface-hover",
                )}
              >
                {o.icon ? <span className="grid shrink-0 place-items-center">{o.icon}</span> : null}
                <span className="min-w-0 flex-1">
                  <span className="block truncate font-medium">{o.label}</span>
                  {o.hint ? (
                    <span className="block truncate text-xs text-fg-muted">{o.hint}</span>
                  ) : null}
                </span>
                {o.meta}
                {on ? <Check size={14} className="shrink-0" aria-hidden /> : null}
              </button>
            </div>
          );
        })}
        {footer ? (
          <div className="border-t border-border p-1">
            {typeof footer === "function"
              ? footer(() => {
                  setOpen(false);
                  setQ("");
                })
              : footer}
          </div>
        ) : null}
      </div>
    </Popover>
  );
}

/**
 * The multi-choice twin of ToolbarPicker: the same chip-sized trigger, a menu
 * of ticks that stays open while choosing. Nothing ticked keeps everything;
 * the trigger then shows the filter's name.
 */
export function ToolbarMultiPicker<T extends string>({
  value,
  options,
  onChange,
  label,
  className,
}: {
  value: T[];
  options: ToolbarOption<T>[];
  onChange: (v: T[]) => void;
  /** The filter's name, shown in the trigger while nothing is ticked. */
  label: string;
  className?: string;
}) {
  const [open, setOpen] = useState(false);
  const [q, setQ] = useState("");
  const [align, setAlign] = useState<"start" | "end">("start");
  const triggerRef = useRef<HTMLButtonElement>(null);
  const showSearch = options.length > 8;
  const shown = useMemo(() => {
    const needle = q.trim().toLowerCase();
    if (!needle) return options;
    return options.filter((o) => `${o.label} ${o.hint ?? ""}`.toLowerCase().includes(needle));
  }, [options, q]);
  const picked = options.filter((o) => value.includes(o.value));
  const toggle = (v: T) =>
    onChange(value.includes(v) ? value.filter((x) => x !== v) : [...value, v]);
  const summary =
    picked.length === 0
      ? label
      : picked.length === 1
        ? picked[0]!.label
        : `${picked[0]!.label} +${(picked.length - 1).toLocaleString(getLocale())}`;

  return (
    <Popover
      open={open}
      onOpenChange={(o) => {
        setOpen(o);
        if (!o) setQ("");
      }}
      align={align}
      className="w-72 max-w-[calc(100vw-1rem)] p-1"
      trigger={
        <button
          ref={triggerRef}
          type="button"
          aria-label={label}
          aria-haspopup="menu"
          aria-expanded={open}
          onClick={() => {
            const rect = triggerRef.current?.getBoundingClientRect();
            if (rect) setAlign(rect.left + 288 > window.innerWidth - 8 ? "end" : "start");
            setOpen((o) => !o);
          }}
          className={cn(
            "inline-flex h-8 min-w-0 items-center gap-1.5 rounded-lg border border-border bg-surface px-2.5 text-sm font-medium text-fg shadow-xs transition-colors hover:border-border-strong hover:bg-surface-hover focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring/50",
            (open || picked.length > 0) && "border-primary/40 bg-primary-subtle",
            className,
          )}
        >
          <Filter size={13} className="shrink-0 text-fg-muted" aria-hidden />
          <span className="min-w-0 truncate">{summary}</span>
          <ChevronDown size={13} className="shrink-0 text-fg-subtle" aria-hidden />
        </button>
      }
    >
      <div role="menu" aria-label={label} className="max-h-[352px] overflow-y-auto">
        {showSearch ? (
          <div className="sticky top-0 z-10 bg-elevated p-1">
            <div className="relative">
              <Search
                size={13}
                className="pointer-events-none absolute left-2.5 top-1/2 -translate-y-1/2 text-fg-subtle"
                aria-hidden
              />
              <Input
                value={q}
                onChange={(e) => setQ(e.currentTarget.value)}
                placeholder={t("Search…")}
                aria-label={t("Search…")}
                className="h-8 pl-7 text-sm"
              />
            </div>
          </div>
        ) : null}
        {shown.length === 0 ? (
          <p className="px-3 py-4 text-center text-xs text-fg-muted">{t("No matches")}</p>
        ) : null}
        {shown.map((o) => {
          const on = value.includes(o.value);
          return (
            <button
              key={o.value}
              type="button"
              role="menuitemcheckbox"
              aria-checked={on}
              onClick={() => toggle(o.value)}
              className={cn(
                "flex w-full items-center gap-2.5 rounded-md px-2.5 py-1.5 text-left text-sm transition-colors focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring/50",
                on ? "bg-primary-subtle text-primary" : "text-fg hover:bg-surface-hover",
              )}
            >
              <span
                className={cn(
                  "grid size-4 shrink-0 place-items-center rounded border",
                  on ? "border-primary bg-primary text-primary-fg" : "border-border-strong",
                )}
                aria-hidden
              >
                {on ? <Check size={11} /> : null}
              </span>
              {o.icon ? <span className="grid shrink-0 place-items-center">{o.icon}</span> : null}
              <span className="min-w-0 flex-1 truncate font-medium">{o.label}</span>
              {o.meta}
            </button>
          );
        })}
        {picked.length > 0 ? (
          <div className="border-t border-border p-1">
            <button
              type="button"
              onClick={() => onChange([])}
              className="w-full rounded-md px-2.5 py-1.5 text-left text-sm text-fg-muted hover:bg-surface-hover hover:text-fg"
            >
              {t("Clear")}
            </button>
          </div>
        ) : null}
      </div>
    </Popover>
  );
}
