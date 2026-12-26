import { cn } from "@braedonsaunders/appkit-ui";
import { Film } from "lucide-react";
import type { ReactNode } from "react";
import { t } from "../../../i18n";
import type { BuiltinLayerId, CanvasElementKind } from "../model";
import { listPosterLayers } from "./elements";
import type { AddElementOptions, ElementPaletteProps } from "./types";

function MiniPosterFrame({ children }: { children: ReactNode }) {
  return (
    <svg viewBox="0 0 44 56" className="h-11 w-9 shrink-0 overflow-visible" aria-hidden="true">
      <rect
        x="2"
        y="2"
        width="40"
        height="52"
        rx="5"
        fill="currentColor"
        fillOpacity="0.08"
        stroke="currentColor"
        strokeOpacity="0.22"
        strokeWidth="1.2"
      />
      {children}
    </svg>
  );
}

function BuiltinGlyph({ id }: { id: BuiltinLayerId }) {
  switch (id) {
    case "credits":
      return (
        <MiniPosterFrame>
          <Film x={21} y={7} width={16} height={16} />
        </MiniPosterFrame>
      );
    case "ratings":
      return (
        <MiniPosterFrame>
          <rect
            x="5"
            y="41"
            width="34"
            height="10"
            rx="3"
            fill="currentColor"
            fillOpacity="0.22"
            stroke="currentColor"
            strokeOpacity="0.35"
            strokeWidth="0.9"
          />
          <circle cx="11" cy="46" r="2.2" fill="#f5c451" />
          <rect
            x="15.5"
            y="44.7"
            width="9"
            height="2.6"
            rx="1.3"
            fill="currentColor"
            fillOpacity="0.88"
          />
          <rect
            x="27"
            y="44.7"
            width="8.5"
            height="2.6"
            rx="1.3"
            fill="currentColor"
            fillOpacity="0.45"
          />
        </MiniPosterFrame>
      );
    case "ribbon":
      return (
        <MiniPosterFrame>
          <path d="M2 15 L15 2 H24 L2 24 Z" fill="#d4a574" />
          <path
            d="M13 2 H31 V7.5 Q31 10 28.5 10 H15.5 Q13 10 13 7.5 Z"
            fill="currentColor"
            fillOpacity="0.2"
          />
        </MiniPosterFrame>
      );
    case "marks":
      return (
        <MiniPosterFrame>
          <rect x="19" y="6" width="10" height="6.5" rx="2" fill="#38bdf8" fillOpacity="0.85" />
          <rect x="30.5" y="6" width="8.5" height="6.5" rx="2" fill="#d4a574" fillOpacity="0.9" />
          <rect x="21" y="8.5" width="6" height="1.5" rx="0.75" fill="#0b1120" />
          <rect x="32.2" y="8.5" width="5" height="1.5" rx="0.75" fill="#0b1120" />
        </MiniPosterFrame>
      );
    case "age":
      return (
        <MiniPosterFrame>
          <path
            d="M32 7 L38 9.2 V14.5 C38 18 35.3 20.6 32 21.8 C28.7 20.6 26 18 26 14.5 V9.2 Z"
            fill="currentColor"
            fillOpacity="0.2"
            stroke="#d4a574"
            strokeWidth="1.4"
          />
          <rect
            x="29.3"
            y="13.2"
            width="5.4"
            height="2"
            rx="1"
            fill="currentColor"
            fillOpacity="0.85"
          />
        </MiniPosterFrame>
      );
    case "network":
      return (
        <MiniPosterFrame>
          <rect x="7" y="7" width="14" height="9" rx="2" fill="currentColor" fillOpacity="0.25" />
          <path d="M10 13 V10 L14 13 V10 M16 10 H18 V13 H16 Z" fill="none" stroke="currentColor" />
        </MiniPosterFrame>
      );
    case "logo":
      return (
        <MiniPosterFrame>
          <rect x="16" y="29" width="12" height="2" rx="1" fill="currentColor" fillOpacity="0.45" />
          <rect
            x="8"
            y="33.5"
            width="28"
            height="4.5"
            rx="2"
            fill="currentColor"
            fillOpacity="0.85"
          />
          <line
            x1="13"
            y1="41"
            x2="31"
            y2="41"
            stroke="#d4a574"
            strokeWidth="1.3"
            strokeLinecap="round"
          />
        </MiniPosterFrame>
      );
    case "vignette":
      return (
        <MiniPosterFrame>
          <defs>
            <linearGradient id="ep-vig-grad" x1="0" y1="0" x2="0" y2="1">
              <stop offset="0%" stopColor="currentColor" stopOpacity="0.48" />
              <stop offset="32%" stopColor="currentColor" stopOpacity="0" />
              <stop offset="56%" stopColor="currentColor" stopOpacity="0" />
              <stop offset="100%" stopColor="currentColor" stopOpacity="0.82" />
            </linearGradient>
          </defs>
          <rect x="2.6" y="2.6" width="38.8" height="50.8" rx="4.4" fill="url(#ep-vig-grad)" />
        </MiniPosterFrame>
      );
  }
}

function CustomGlyph({
  kind,
  shape,
}: {
  kind: CanvasElementKind;
  shape?: AddElementOptions["shape"];
}) {
  if (kind === "text") {
    return (
      <svg viewBox="0 0 56 40" className="h-9 w-12 shrink-0" aria-hidden="true">
        <rect
          x="4"
          y="9"
          width="48"
          height="22"
          rx="6"
          fill="currentColor"
          fillOpacity="0.14"
          stroke="currentColor"
          strokeOpacity="0.32"
          strokeWidth="1.2"
        />
        <text
          x="28"
          y="23.5"
          textAnchor="middle"
          fontSize="10"
          fontWeight="800"
          letterSpacing="1.2"
          fill="currentColor"
        >
          TEXT
        </text>
      </svg>
    );
  }

  switch (shape) {
    case "frame":
      return (
        <svg viewBox="0 0 56 40" className="h-9 w-12 shrink-0" aria-hidden="true">
          <rect
            x="9"
            y="5"
            width="38"
            height="30"
            rx="4"
            fill="none"
            stroke="#d4a574"
            strokeWidth="2"
          />
          <rect
            x="13"
            y="9"
            width="30"
            height="22"
            rx="2"
            fill="none"
            stroke="currentColor"
            strokeOpacity="0.35"
            strokeWidth="1"
          />
        </svg>
      );
    case "rounded":
      return (
        <svg viewBox="0 0 56 40" className="h-9 w-12 shrink-0" aria-hidden="true">
          <rect
            x="9"
            y="8"
            width="38"
            height="24"
            rx="7"
            fill="#d4a574"
            fillOpacity="0.22"
            stroke="#d4a574"
            strokeWidth="1.8"
          />
        </svg>
      );
    case "line":
      return (
        <svg viewBox="0 0 56 40" className="h-9 w-12 shrink-0" aria-hidden="true">
          <line
            x1="8"
            y1="20"
            x2="48"
            y2="20"
            stroke="#d4a574"
            strokeWidth="2.6"
            strokeLinecap="round"
          />
          <circle cx="8" cy="20" r="2.2" fill="currentColor" fillOpacity="0.55" />
          <circle cx="48" cy="20" r="2.2" fill="currentColor" fillOpacity="0.55" />
        </svg>
      );
    case "ellipse":
    default:
      return (
        <svg viewBox="0 0 56 40" className="h-9 w-12 shrink-0" aria-hidden="true">
          <ellipse
            cx="28"
            cy="20"
            rx="16"
            ry="13"
            fill="#d4a574"
            fillOpacity="0.22"
            stroke="#d4a574"
            strokeWidth="1.8"
          />
        </svg>
      );
  }
}

export function ElementPalette({
  settings,
  disabled = false,
  onAddElement,
  onSelectElement,
}: ElementPaletteProps) {
  const activeIds = new Set(listPosterLayers(settings).map((layer) => layer.id));

  const posterElements: ReadonlyArray<{ id: BuiltinLayerId; label: string }> = [
    { id: "ratings", label: t("Rating badges") },
    { id: "ribbon", label: t("Ribbon") },
    { id: "marks", label: t("Quality mark") },
    { id: "age", label: t("Age rating") },
    { id: "logo", label: t("Clearlogo") },
    { id: "credits", label: t("Credits scene") },
    { id: "network", label: t("Network") },
    { id: "vignette", label: t("Vignette") },
  ];

  const customElements: ReadonlyArray<{
    key: string;
    kind: CanvasElementKind;
    opts?: AddElementOptions;
    label: string;
  }> = [
    { key: "text", kind: "text", label: t("Custom text") },
    { key: "frame", kind: "shape", opts: { shape: "frame" }, label: t("Frame") },
    { key: "rounded", kind: "shape", opts: { shape: "rounded" }, label: t("Box") },
    { key: "line", kind: "shape", opts: { shape: "line" }, label: t("Divider") },
    { key: "ellipse", kind: "shape", opts: { shape: "ellipse" }, label: t("Badge circle") },
  ];

  return (
    <div className="space-y-4">
      <div className="space-y-2">
        <h3 className="text-[11px] font-semibold uppercase tracking-wider text-fg-muted">
          {t("Poster elements")}
        </h3>
        <div className="grid grid-cols-2 gap-2">
          {posterElements.map((item) => {
            const active = activeIds.has(item.id);
            return (
              <button
                key={item.id}
                type="button"
                disabled={disabled}
                aria-pressed={active}
                title={active ? t("Select layer") : t("Add to poster")}
                onClick={() => (active ? onSelectElement(item.id) : onAddElement(item.id))}
                className={cn(
                  "group relative flex flex-col items-center gap-1.5 rounded-lg border px-2 py-2.5 text-center transition-all focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-primary",
                  active
                    ? "border-primary/50 bg-primary/8 text-fg hover:border-primary hover:bg-primary/12"
                    : "border-border bg-surface text-fg-muted hover:border-fg-muted/50 hover:bg-surface-hover hover:text-fg",
                  disabled ? "cursor-not-allowed opacity-55" : "cursor-pointer",
                )}
              >
                {active ? (
                  <span
                    aria-hidden="true"
                    className="absolute right-2 top-2 h-1.5 w-1.5 rounded-full bg-primary shadow-[0_0_6px_var(--color-primary)]"
                  />
                ) : null}
                <BuiltinGlyph id={item.id} />
                <span className="line-clamp-1 text-[11px] font-medium leading-tight">
                  {item.label}
                </span>
              </button>
            );
          })}
        </div>
      </div>

      <div className="space-y-2 border-t border-border pt-3.5">
        <h3 className="text-[11px] font-semibold uppercase tracking-wider text-fg-muted">
          {t("Custom graphics")}
        </h3>
        <div className="grid grid-cols-2 gap-2">
          {customElements.map((item) => (
            <button
              key={item.key}
              type="button"
              disabled={disabled}
              onClick={() => onAddElement(item.kind, item.opts)}
              className={cn(
                "group flex flex-col items-center gap-1.5 rounded-lg border border-border bg-surface px-2 py-2.5 text-center text-fg-muted transition-all hover:border-fg-muted/50 hover:bg-surface-hover hover:text-fg focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-primary",
                disabled ? "cursor-not-allowed opacity-55" : "cursor-pointer",
              )}
            >
              <CustomGlyph kind={item.kind} shape={item.opts?.shape} />
              <span className="line-clamp-1 text-[11px] font-medium leading-tight">
                {item.label}
              </span>
            </button>
          ))}
        </div>
      </div>
    </div>
  );
}
