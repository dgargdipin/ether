import { useRef, type ReactNode } from "react";
import { ChevronDown } from "lucide-react";
import { t } from "../../i18n";
import { NumberInput } from "../fields";

export function InspectorSection(p: {
  title: string;
  children: ReactNode;
  open?: boolean;
  badge?: ReactNode;
}) {
  return (
    <details
      open={p.open}
      className="group/section block w-full min-w-0 border-b border-border py-3.5"
    >
      <summary className="flex w-full cursor-pointer list-none items-center justify-between gap-2 text-[11px] font-semibold uppercase tracking-wider text-fg-muted group-open/section:mb-3 [&::-webkit-details-marker]:hidden">
        <span className="flex min-w-0 flex-1 items-center gap-2">
          <span className="truncate">{p.title}</span>
          {p.badge}
        </span>
        <ChevronDown
          size={12}
          className="shrink-0 transition-transform group-open/section:rotate-180"
        />
      </summary>
      <div className="w-full min-w-0 space-y-3">{p.children}</div>
    </details>
  );
}

export function ScrubNumber(p: {
  label: string;
  ariaLabel?: string;
  value: number;
  onChange(v: number): void;
  min?: number;
  max?: number;
  step?: number;
  unit?: string;
  disabled?: boolean;
}) {
  const scrub = useRef<{ x: number; value: number; moved: boolean } | null>(null);
  const step = p.step ?? 1;
  const scrubScale = step < 0.1 ? step : 1;

  const clamp = (v: number) => {
    let next = v;
    if (p.min !== undefined) next = Math.max(p.min, next);
    if (p.max !== undefined) next = Math.min(p.max, next);
    return next;
  };

  return (
    <div
      className={`flex h-8 min-w-0 items-center gap-1 rounded-md border border-border bg-bg-subtle px-1.5 focus-within:border-primary max-sm:h-10 ${p.disabled ? "opacity-50" : ""}`}
    >
      <span
        className={`min-w-0 select-none truncate text-[10px] text-fg-muted ${p.disabled ? "cursor-not-allowed" : "cursor-ew-resize"}`}
        title={`${p.label} · ${t("Drag to adjust")}`}
        onPointerDown={(e) => {
          if (p.disabled) return;
          scrub.current = {
            x: e.clientX,
            value: Number.isFinite(p.value) ? p.value : 0,
            moved: false,
          };
          e.currentTarget.setPointerCapture(e.pointerId);
        }}
        onPointerMove={(e) => {
          if (p.disabled || !e.currentTarget.hasPointerCapture(e.pointerId) || !scrub.current)
            return;
          const dx = e.clientX - scrub.current.x;
          if (!scrub.current.moved) {
            if (Math.abs(dx) < 2) return;
            scrub.current.moved = true;
          }
          const next = clamp(scrub.current.value + dx * (e.shiftKey ? 10 : 1) * scrubScale);
          if (next !== p.value) p.onChange(next);
        }}
        onPointerUp={() => {
          scrub.current = null;
        }}
        onPointerCancel={() => {
          scrub.current = null;
        }}
      >
        {p.label}
      </span>
      <NumberInput
        className="h-6 w-full min-w-[3.2ch] flex-1 border-0 bg-transparent px-0.5 text-right text-xs tabular-nums shadow-none [appearance:textfield] focus:ring-0 max-sm:h-8 [&::-webkit-inner-spin-button]:appearance-none [&::-webkit-outer-spin-button]:appearance-none"
        min={p.min}
        max={p.max}
        step={step}
        disabled={p.disabled}
        aria-label={p.ariaLabel ?? p.label}
        value={Number.isFinite(p.value) ? Number(p.value.toFixed(2)) : 0}
        onChange={(n) => {
          const next = clamp(n);
          if (next !== p.value) p.onChange(next);
        }}
      />
      {p.unit ? <span className="shrink-0 text-[10px] text-fg-muted">{p.unit}</span> : null}
    </div>
  );
}

/**
 * 3x3 visual alignment grid for snapping an element to any anchor point in one click.
 */
export function AnchorGrid(p: {
  value?: { x: number; y: number };
  onPick(x: number, y: number): void;
  disabled?: boolean;
}) {
  const cells: ReadonlyArray<readonly [number, number, string]> = [
    [0, 0, t("Top left")],
    [0.5, 0, t("Top center")],
    [1, 0, t("Top right")],
    [0, 0.5, t("Middle left")],
    [0.5, 0.5, t("Center")],
    [1, 0.5, t("Middle right")],
    [0, 1, t("Bottom left")],
    [0.5, 1, t("Bottom center")],
    [1, 1, t("Bottom right")],
  ];

  return (
    <div
      role="group"
      aria-label={t("Align anchor")}
      className={`inline-grid grid-cols-3 gap-1 rounded-lg border border-border bg-bg-subtle p-1.5 ${p.disabled ? "opacity-50" : ""}`}
    >
      {cells.map(([ax, ay, label]) => {
        const active =
          p.value !== undefined &&
          Math.abs(p.value.x - ax) < 0.05 &&
          Math.abs(p.value.y - ay) < 0.05;
        return (
          <button
            key={`${ax}-${ay}`}
            type="button"
            disabled={p.disabled}
            title={label}
            aria-label={label}
            aria-pressed={active}
            onClick={() => p.onPick(ax, ay)}
            className={`group/cell flex h-6 w-6 items-center justify-center rounded transition-colors focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-primary ${
              active
                ? "bg-primary-subtle text-primary"
                : "text-fg-muted hover:bg-surface-hover hover:text-fg"
            } ${p.disabled ? "cursor-not-allowed" : "cursor-pointer"}`}
          >
            <span
              className={`block rounded-full transition-all ${
                active
                  ? "h-2 w-2 bg-primary shadow-[0_0_6px_var(--color-primary)]"
                  : "h-1.5 w-1.5 bg-current opacity-55 group-hover/cell:scale-125 group-hover/cell:opacity-100"
              }`}
            />
          </button>
        );
      })}
    </div>
  );
}
