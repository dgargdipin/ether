import {
  Badge,
  Button,
  Checkbox,
  Input,
  SearchSelect,
  Switch,
  cn,
} from "@braedonsaunders/appkit-ui";
import {
  AlignCenter,
  AlignLeft,
  AlignRight,
  ArrowLeft,
  ChevronRight,
  Copy,
  Eye,
  EyeOff,
  Type,
  Lock,
  Plus,
  RotateCcw,
  Trash2,
  Unlock,
} from "lucide-react";
import { useMemo, useState, type ReactNode } from "react";
import { ColorPicker } from "../../../components/ColorPicker";
import { AnchorGrid, InspectorSection, ScrubNumber } from "../../../components/studio";
import { t } from "../../../i18n";
import { useLocale } from "../../../i18n/react";
import { searchSelectLabels } from "../../../i18n/appkit-labels";
import {
  DEFAULT_STATUS_FRAME,
  inferOverlaysEnabled,
  normalizeOverlays,
  type AgeStyleCard,
  type ArtworkExplanation,
  type ArtworkMode,
  type CanvasShapeKind,
  type CanvasTextBackdrop,
  type LogoSize,
  type NetworkLogoColor,
  type RibbonContent,
  type Overlays,
  type QualityStyle,
  type RatingLayout,
  type StatusFrame,
  type RatingPalette,
  type RibbonFinish,
  type RibbonShape,
  type RibbonTrigger,
  type VignetteMode,
} from "../model";
import { PosterProviders } from "../PosterProviders";
import { RatingBadgeSources } from "../RatingBadgeSources";
import { ruleDisplayName, ruleSummary } from "../StyleRuleDrawer";
import {
  duplicatePosterElement,
  isBuiltinLayerId,
  listPosterLayers,
  removePosterElement,
  resetObjectPlacement,
  updateCustomElement,
  updateObjectPlacement,
} from "./elements";
import {
  LayerFontControl,
  LogoBoxControls,
  PosterFramingControls,
  ShadeBandControls,
  TitleTextControls,
} from "./DesignLayerControls";
import {
  DesignSectionControls,
  RatingsLayerControls,
  RibbonLayerControls,
} from "./DesignSectionControls";
import { withLayerSection } from "../designLayers";
import { LandscapeControls } from "./LandscapeControls";
import type { PosterInspectorProps } from "./types";

const RIBBON_SWATCHES = [
  "#d4a574",
  "#dc2626",
  "#d97706",
  "#2563eb",
  "#7c3aed",
  "#10b981",
  "#e8e4dc",
];

const ACCENT_SWATCHES = [
  "#d4a574",
  "#a7c4b5",
  "#9ab6d4",
  "#c0a6d8",
  "#e8e4dc",
  "#f5c451",
  "#e06d53",
];

const SHAPE_SWATCHES = [
  "#ffffff",
  "#d4a574",
  "#f5c451",
  "#38bdf8",
  "#dc2626",
  "#10b981",
  "#0f172a",
];

function round4(v: number): number {
  return Math.round(v * 10000) / 10000;
}

function SegmentedToggle<T extends string>({
  label,
  value,
  options,
  disabled,
  onChange,
}: {
  label: string;
  value: T;
  options: ReadonlyArray<{ value: T; label: ReactNode; title?: string }>;
  disabled?: boolean;
  onChange: (value: T) => void;
}) {
  return (
    <div className="space-y-1.5">
      <span className="block text-[11px] font-medium text-fg-muted">{label}</span>
      <div
        role="group"
        aria-label={label}
        className="grid gap-1 rounded-lg border border-border bg-bg-subtle p-0.5"
        style={{ gridTemplateColumns: `repeat(${options.length}, minmax(0, 1fr))` }}
      >
        {options.map((opt) => {
          const active = value === opt.value;
          return (
            <button
              key={opt.value}
              type="button"
              disabled={disabled}
              title={opt.title}
              aria-pressed={active}
              onClick={() => {
                if (opt.value !== value) onChange(opt.value);
              }}
              className={cn(
                "flex h-7 items-center justify-center rounded-md px-1.5 text-[11px] font-medium transition-colors focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-primary",
                active
                  ? "bg-surface text-fg shadow-sm ring-1 ring-border/80"
                  : "text-fg-muted hover:text-fg",
                disabled ? "cursor-not-allowed opacity-55" : "cursor-pointer",
              )}
            >
              {opt.label}
            </button>
          );
        })}
      </div>
    </div>
  );
}

function VisualCardGrid<T extends string>({
  label,
  groupLabel,
  value,
  columns = 2,
  options,
  disabled,
  onChange,
}: {
  label: string;
  value: T | undefined;
  groupLabel?: string;
  columns?: 2 | 3;
  options: ReadonlyArray<{ value: T; label: string; title?: string; preview: ReactNode }>;
  disabled?: boolean;
  onChange: (value: T) => void;
}) {
  return (
    <div className="space-y-1.5">
      <span className="block text-[11px] font-medium text-fg-muted">{label}</span>
      <div
        role="radiogroup"
        aria-label={groupLabel ?? label}
        className={cn("grid gap-1.5", columns === 3 ? "grid-cols-3" : "grid-cols-2")}
      >
        {options.map((opt) => {
          const active = value === opt.value;
          return (
            <button
              key={opt.value}
              type="button"
              role="radio"
              aria-checked={active}
              title={opt.title}
              disabled={disabled}
              onClick={() => {
                if (opt.value !== value) onChange(opt.value);
              }}
              className={cn(
                "flex flex-col items-center gap-1 rounded-lg border px-1.5 py-2 text-center transition-all focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-primary",
                active
                  ? "border-primary bg-primary/10 text-fg shadow-sm"
                  : "border-border bg-surface text-fg-muted hover:border-fg-muted/50 hover:bg-surface-hover hover:text-fg",
                disabled ? "cursor-not-allowed opacity-55" : "cursor-pointer",
              )}
            >
              {opt.preview}
              <span className="line-clamp-1 text-[10px] font-medium leading-tight">
                {opt.label}
              </span>
            </button>
          );
        })}
      </div>
    </div>
  );
}

function MiniCardCanvas({ children }: { children: ReactNode }) {
  return (
    <svg viewBox="0 0 44 30" className="h-7 w-10 shrink-0 overflow-hidden" aria-hidden="true">
      <rect
        x="1"
        y="1"
        width="42"
        height="28"
        rx="4"
        fill="currentColor"
        fillOpacity="0.08"
        stroke="currentColor"
        strokeOpacity="0.22"
        strokeWidth="1"
      />
      {children}
    </svg>
  );
}

function NetworkLogoPreview({ style }: { style: NetworkLogoColor | "frosted" | "filled" }) {
  return (
    <div
      aria-hidden="true"
      className={cn(
        "flex h-7 w-12 items-center justify-center rounded",
        style === "black" ? "bg-[#e8e4dc]" : "bg-[#27374c]",
        style === "auto" && "bg-gradient-to-r from-[#27374c] from-50% to-[#e8e4dc] to-50%",
      )}
    >
      <span
        className={cn(
          "flex h-4 w-8 items-center justify-center rounded",
          style === "frosted" && "bg-white/25 ring-1 ring-white/40",
          style === "filled" && "bg-[#d4a574]",
        )}
      >
        <span
          className={cn(
            "h-2 w-5 rounded-full bg-white",
            style === "original" && "bg-[#56c9af]",
            (style === "black" || style === "filled") && "bg-[#0d141c]",
            style === "auto" && "bg-gradient-to-r from-white from-50% to-[#0d141c] to-50%",
          )}
        />
      </span>
    </div>
  );
}

function RibbonShapePreview({ shape }: { shape: Exclude<RibbonShape, "" | "off"> }) {
  return (
    <MiniCardCanvas>
      {shape === "notch" ? (
        <path d="M12 1 H32 V7 Q32 9.5 29.5 9.5 H14.5 Q12 9.5 12 7 Z" fill="#d4a574" />
      ) : shape === "sash" ? (
        <path d="M1 12 L12 1 H20 L1 20 Z" fill="#d4a574" />
      ) : shape === "pill" ? (
        <rect x="4" y="4" width="18" height="6.5" rx="3.25" fill="#d4a574" />
      ) : shape === "banner" ? (
        <path d="M4 1 H15 V17 L9.5 13.5 L4 17 Z" fill="#d4a574" />
      ) : shape === "top_strip" ? (
        <rect x="1.5" y="1.5" width="41" height="6.5" rx="2" fill="#d4a574" />
      ) : (
        <rect x="1.5" y="22" width="41" height="6.5" rx="2" fill="#d4a574" />
      )}
    </MiniCardCanvas>
  );
}

function CreditsIconPreview({
  icon,
}: {
  icon: "clapper" | "popcorn" | "sparkles" | "ticket" | "film" | "star" | "text";
}) {
  if (icon === "text") return <Type className="h-5 w-5" aria-hidden="true" />;
  return (
    <svg viewBox="0 0 24 24" className="h-5 w-5 fill-current" aria-hidden="true">
      {icon === "clapper" ? (
        <>
          <path d="M3.5 9.2L20.1 4.8l.95 3.55L4.45 12.75 3.5 9.2z" />
          <path
            fillRule="evenodd"
            d="M3 10h18v9a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2v-9zm3 2v2h3.5l1.2-2H6zm5.9 0l-1.2 2h3l1.2-2h-3zm4.2 0l-1.2 2H18v-2h-1.9z"
          />
        </>
      ) : icon === "popcorn" ? (
        <>
          <circle cx="8" cy="7.5" r="2.6" />
          <circle cx="12" cy="5.5" r="2.9" />
          <circle cx="16" cy="7.5" r="2.6" />
          <circle cx="10.2" cy="8.8" r="2.3" />
          <circle cx="13.8" cy="8.8" r="2.3" />
          <path
            fillRule="evenodd"
            d="M5.5 10h13l-1.6 10.6a1.6 1.6 0 0 1-1.58 1.4H8.68a1.6 1.6 0 0 1-1.58-1.4L5.5 10zm3.1 2l1 8h1.5l-.6-8H8.6zm4.9 0l-.6 8h1.5l1-8h-1.9z"
          />
        </>
      ) : icon === "sparkles" ? (
        <>
          <path d="M10.5 3l1.95 6.05L18.5 11l-6.05 1.95L10.5 19l-1.95-6.05L2.5 11l6.05-1.95L10.5 3z" />
          <path d="M18.5 3l.85 2.65L22 6.5l-2.65.85L18.5 10l-.85-2.65L15 6.5l2.65-.85L18.5 3z" />
          <path d="M18 15l.7 2.1L20.8 17.8l-2.1.7L18 20.6l-.7-2.1-2.1-.7 2.1-.7L18 15z" />
        </>
      ) : icon === "ticket" ? (
        <path
          fillRule="evenodd"
          d="M3.5 6h17A1.5 1.5 0 0 1 22 7.5v2.3a2.2 2.2 0 0 0 0 4.4v2.3a1.5 1.5 0 0 1-1.5 1.5h-17A1.5 1.5 0 0 1 2 16.5v-2.3a2.2 2.2 0 0 0 0-4.4V7.5A1.5 1.5 0 0 1 3.5 6zM12 8.2l1.05 2.15 2.38.35-1.72 1.67.41 2.36L12 13.62l-2.12 1.11.41-2.36-1.72-1.67 2.38-.35L12 8.2z"
        />
      ) : icon === "star" ? (
        <path d="M12 2.2l2.92 5.91 6.53.95-4.73 4.61 1.12 6.5L12 17.1l-5.84 3.07 1.12-6.5-4.73-4.61 6.53-.95L12 2.2z" />
      ) : (
        <path
          fillRule="evenodd"
          d="M4 3h16a2 2 0 0 1 2 2v14a2 2 0 0 1-2 2H4a2 2 0 0 1-2-2V5a2 2 0 0 1 2-2zm0 2v2h2V5H4zm0 4v2h2V9H4zm0 4v2h2v-2H4zm0 4v2h2v-2H4zM18 5v2h2V5h-2zm0 4v2h2V9h-2zm0 4v2h2v-2h-2zm0 4v2h2v-2h-2zM8 5v6h8V5H8zm0 8v6h8v-6H8z"
        />
      )}
    </svg>
  );
}

function QualityStylePreview({ style }: { style: Exclude<QualityStyle, "" | "off" | "pills"> }) {
  return (
    <MiniCardCanvas>
      {style === "bookmark" ? (
        <path d="M31 1 H40 V16 L35.5 13 L31 16 Z" fill="#d4a574" />
      ) : style === "edge_pill" ? (
        <rect x="26" y="4" width="14" height="6.5" rx="3.25" fill="#38bdf8" />
      ) : style === "quality_age" ? (
        <>
          <rect x="14" y="4" width="16" height="6.5" rx="2" fill="#38bdf8" />
          <rect x="31" y="4" width="9" height="6.5" rx="2" fill="#d4a574" />
        </>
      ) : style === "icon_row" ? (
        <>
          <rect
            x="11"
            y="4"
            width="9"
            height="6"
            rx="2"
            fill="#18202c"
            stroke="#efc76c"
            strokeWidth="0.8"
          />
          <circle cx="13.8" cy="7" r="1.2" fill="#efc76c" />
          <rect
            x="21.5"
            y="4"
            width="8.5"
            height="6"
            rx="2"
            fill="#2d1962"
            stroke="#b898ff"
            strokeWidth="0.8"
          />
          <circle cx="24.2" cy="7" r="1.2" fill="#b898ff" />
          <rect
            x="31.5"
            y="4"
            width="9"
            height="6"
            rx="2"
            fill="#0d253d"
            stroke="#56c2ff"
            strokeWidth="0.8"
          />
          <circle cx="34.2" cy="7" r="1.2" fill="#56c2ff" />
        </>
      ) : style === "media_badges" ? (
        <>
          <rect
            x="13"
            y="4"
            width="8.2"
            height="10"
            rx="1.8"
            fill="#0b0f16"
            stroke="#efc76c"
            strokeWidth="0.7"
          />
          <rect x="14" y="4.5" width="6.2" height="1.2" rx="0.5" fill="#efc76c" />
          <circle cx="17.1" cy="8.4" r="1.6" fill="#efc76c" />
          <rect x="14.7" y="11.2" width="4.8" height="1.2" rx="0.5" fill="#ffffff" />
          <rect
            x="22.6"
            y="4"
            width="8.2"
            height="10"
            rx="1.8"
            fill="#0b0f16"
            stroke="#b898ff"
            strokeWidth="0.7"
          />
          <rect x="23.6" y="4.5" width="6.2" height="1.2" rx="0.5" fill="#b898ff" />
          <circle cx="26.7" cy="8.4" r="1.6" fill="#b898ff" />
          <rect x="24.3" y="11.2" width="4.8" height="1.2" rx="0.5" fill="#ffffff" />
          <rect
            x="32.2"
            y="4"
            width="8.2"
            height="10"
            rx="1.8"
            fill="#0b0f16"
            stroke="#56c2ff"
            strokeWidth="0.7"
          />
          <rect x="33.2" y="4.5" width="6.2" height="1.2" rx="0.5" fill="#56c2ff" />
          <circle cx="36.3" cy="8.4" r="1.6" fill="#56c2ff" />
          <rect x="33.9" y="11.2" width="4.8" height="1.2" rx="0.5" fill="#ffffff" />
        </>
      ) : style === "glass_stack" ? (
        <>
          <rect
            x="25"
            y="3.5"
            width="15"
            height="5"
            rx="2.5"
            fill="#0c1018"
            stroke="#efc76c"
            strokeWidth="0.8"
          />
          <circle cx="27.8" cy="6" r="1.1" fill="#efc76c" />
          <rect x="30.2" y="5.4" width="7.5" height="1.2" rx="0.6" fill="#ffffff" />
          <rect
            x="25"
            y="9.8"
            width="15"
            height="5"
            rx="2.5"
            fill="#0c1018"
            stroke="#b898ff"
            strokeWidth="0.8"
          />
          <circle cx="27.8" cy="12.3" r="1.1" fill="#b898ff" />
          <rect x="30.2" y="11.7" width="7.5" height="1.2" rx="0.6" fill="#ffffff" />
          <rect
            x="25"
            y="16.1"
            width="15"
            height="5"
            rx="2.5"
            fill="#0c1018"
            stroke="#56c2ff"
            strokeWidth="0.8"
          />
          <circle cx="27.8" cy="18.6" r="1.1" fill="#56c2ff" />
          <rect x="30.2" y="18" width="7.5" height="1.2" rx="0.6" fill="#ffffff" />
        </>
      ) : style === "minimal_icons" ? (
        <>
          <circle cx="15" cy="7" r="1.5" fill="currentColor" />
          <rect x="17.3" y="6.3" width="3.5" height="1.4" rx="0.5" fill="currentColor" />
          <line
            x1="22.4"
            y1="5"
            x2="22.4"
            y2="9"
            stroke="currentColor"
            strokeOpacity="0.45"
            strokeWidth="0.7"
          />
          <circle cx="25.2" cy="7" r="1.5" fill="currentColor" />
          <rect x="27.5" y="6.3" width="3.5" height="1.4" rx="0.5" fill="currentColor" />
          <line
            x1="32.6"
            y1="5"
            x2="32.6"
            y2="9"
            stroke="currentColor"
            strokeOpacity="0.45"
            strokeWidth="0.7"
          />
          <circle cx="35.4" cy="7" r="1.5" fill="currentColor" />
          <rect x="37.7" y="6.3" width="2.8" height="1.4" rx="0.5" fill="currentColor" />
        </>
      ) : (
        <rect
          x="28"
          y="4"
          width="12"
          height="7.5"
          rx="2.5"
          fill="#d4a574"
          fillOpacity="0.28"
          stroke="#d4a574"
          strokeWidth="1.2"
        />
      )}
    </MiniCardCanvas>
  );
}

function AgeStylePreview({ src }: { src?: string }) {
  return (
    <span className="flex h-9 w-full items-center justify-center">
      {src ? <img src={src} alt="" className="max-h-full max-w-full object-contain" /> : null}
    </span>
  );
}

function RatingLayoutPreview({ layout }: { layout: Exclude<RatingLayout, "" | "off"> }) {
  return (
    <MiniCardCanvas>
      {layout === "frosted_bar" ? (
        <>
          <rect
            x="3"
            y="19"
            width="38"
            height="8"
            rx="2.5"
            fill="currentColor"
            fillOpacity="0.24"
          />
          <circle cx="9" cy="23" r="2" fill="#f5c451" />
          <rect
            x="13"
            y="21.8"
            width="10"
            height="2.4"
            rx="1.2"
            fill="currentColor"
            fillOpacity="0.85"
          />
          <rect
            x="27"
            y="21.8"
            width="10"
            height="2.4"
            rx="1.2"
            fill="currentColor"
            fillOpacity="0.45"
          />
        </>
      ) : layout === "info_strip" ? (
        <>
          <rect x="1" y="18" width="42" height="11" rx="3" fill="#080a10" fillOpacity="0.8" />
          {[7, 21, 35].map((x, index) => (
            <g key={x}>
              <circle cx={x} cy="24" r="1.7" fill={["#6de8ad", "#e76153", "#ffd76c"][index]} />
              <rect x={x + 2.6} y="23.2" width="5" height="1.6" rx="0.8" fill="#fff" />
            </g>
          ))}
        </>
      ) : layout === "score_bar" ? (
        <>
          <rect
            x="3"
            y="20"
            width="38"
            height="6.5"
            rx="2"
            fill="currentColor"
            fillOpacity="0.16"
          />
          <rect x="3" y="20" width="28" height="6.5" rx="2" fill="#d4a574" />
        </>
      ) : layout === "pills" ? (
        <>
          <rect x="4" y="19.5" width="16" height="7" rx="3.5" fill="#d4a574" fillOpacity="0.85" />
          <rect
            x="22"
            y="19.5"
            width="18"
            height="7"
            rx="3.5"
            fill="currentColor"
            fillOpacity="0.3"
          />
        </>
      ) : layout === "outlined_pills" ? (
        <>
          <rect x="4" y="19.5" width="16" height="7" rx="3.5" fill="#161a24" stroke="#f5c451" />
          <rect x="22" y="19.5" width="18" height="7" rx="3.5" fill="#161a24" stroke="#f5c451" />
        </>
      ) : layout === "minimalist" ? (
        <>
          <circle cx="9" cy="23" r="2" fill="#f5c451" />
          <rect
            x="13.5"
            y="21.5"
            width="12"
            height="3"
            rx="1.5"
            fill="currentColor"
            fillOpacity="0.85"
          />
        </>
      ) : (
        <>
          <rect
            x="6"
            y="18.5"
            width="16"
            height="3"
            rx="1.5"
            fill="currentColor"
            fillOpacity="0.85"
          />
          <rect x="6" y="23" width="26" height="2" rx="1" fill="currentColor" fillOpacity="0.4" />
        </>
      )}
    </MiniCardCanvas>
  );
}

function ArtworkModePreview({ mode }: { mode: "textless" | "textless_only" | "original" }) {
  return (
    <MiniCardCanvas>
      {mode === "textless" ? (
        <>
          <rect
            x="10"
            y="11"
            width="24"
            height="4.5"
            rx="2"
            fill="currentColor"
            fillOpacity="0.85"
          />
          <line
            x1="15"
            y1="18.5"
            x2="29"
            y2="18.5"
            stroke="#d4a574"
            strokeWidth="1.4"
            strokeLinecap="round"
          />
        </>
      ) : mode === "textless_only" ? (
        <rect x="6" y="5" width="32" height="20" rx="2.5" fill="currentColor" fillOpacity="0.14" />
      ) : (
        <>
          <rect x="8" y="6" width="28" height="10" rx="2" fill="currentColor" fillOpacity="0.14" />
          <rect
            x="11"
            y="20"
            width="22"
            height="3.5"
            rx="1.5"
            fill="currentColor"
            fillOpacity="0.55"
          />
        </>
      )}
    </MiniCardCanvas>
  );
}

function VignettePreview({ mode }: { mode: "tinted" | "dark" | "none" }) {
  return (
    <MiniCardCanvas>
      {mode === "tinted" ? (
        <>
          <rect x="1.5" y="16" width="41" height="12.5" rx="2" fill="#7c3aed" fillOpacity="0.45" />
          <rect x="1.5" y="1.5" width="41" height="6" rx="2" fill="#7c3aed" fillOpacity="0.25" />
        </>
      ) : mode === "dark" ? (
        <>
          <rect x="1.5" y="16" width="41" height="12.5" rx="2" fill="#000000" fillOpacity="0.6" />
          <rect x="1.5" y="1.5" width="41" height="6" rx="2" fill="#000000" fillOpacity="0.35" />
        </>
      ) : (
        <line
          x1="13"
          y1="22"
          x2="31"
          y2="8"
          stroke="currentColor"
          strokeOpacity="0.45"
          strokeWidth="1.5"
          strokeLinecap="round"
        />
      )}
    </MiniCardCanvas>
  );
}

function ShapeKindPreview({ shape }: { shape: CanvasShapeKind }) {
  return (
    <MiniCardCanvas>
      {shape === "frame" ? (
        <rect
          x="7"
          y="5"
          width="30"
          height="20"
          rx="3"
          fill="none"
          stroke="#d4a574"
          strokeWidth="1.8"
        />
      ) : shape === "rounded" ? (
        <rect
          x="8"
          y="7"
          width="28"
          height="16"
          rx="5"
          fill="#d4a574"
          fillOpacity="0.25"
          stroke="#d4a574"
          strokeWidth="1.5"
        />
      ) : shape === "rectangle" ? (
        <rect
          x="8"
          y="7"
          width="28"
          height="16"
          fill="#d4a574"
          fillOpacity="0.25"
          stroke="#d4a574"
          strokeWidth="1.5"
        />
      ) : shape === "ellipse" ? (
        <ellipse
          cx="22"
          cy="15"
          rx="13"
          ry="8.5"
          fill="#d4a574"
          fillOpacity="0.25"
          stroke="#d4a574"
          strokeWidth="1.5"
        />
      ) : (
        <line
          x1="7"
          y1="15"
          x2="37"
          y2="15"
          stroke="#d4a574"
          strokeWidth="2.4"
          strokeLinecap="round"
        />
      )}
    </MiniCardCanvas>
  );
}

function LayerEvidence({
  explanation,
  loading,
  layerKey,
}: {
  explanation?: ArtworkExplanation | null;
  loading?: boolean;
  layerKey: string;
}) {
  const layer = explanation?.layers.find((entry) => entry.key === layerKey);
  if (!layer) {
    return loading ? <p className="text-[11px] text-fg-muted">{t("Checking title…")}</p> : null;
  }

  return (
    <div className="space-y-1 rounded-md border border-border/70 bg-bg-subtle/70 px-2.5 py-1.5 text-[11px]">
      {layer.state !== "overflow" ? (
        <p
          title={layer.reason}
          className={cn("leading-snug", layer.state === "ready" ? "text-fg" : "text-fg-muted")}
        >
          {layer.state === "ready" && layer.labels.length > 0
            ? layer.labels.join(" · ")
            : layer.reason}
        </p>
      ) : null}
      {layer.overflow?.length ? (
        <p className="text-warning">
          {t("No room on the poster for {badges}", { badges: layer.overflow.join(" · ") })}
        </p>
      ) : null}
    </div>
  );
}

function SwitchRow({
  id,
  label,
  checked,
  disabled,
  onChange,
}: {
  id: string;
  label: string;
  checked: boolean;
  disabled?: boolean;
  onChange: (checked: boolean) => void;
}) {
  return (
    <div className="flex items-center justify-between gap-3 py-0.5">
      <label htmlFor={id} className="cursor-pointer text-xs font-medium text-fg">
        {label}
      </label>
      <Switch
        id={id}
        aria-label={label}
        checked={checked}
        disabled={disabled}
        onChange={(e) => onChange(e.currentTarget.checked)}
      />
    </div>
  );
}

export function PosterInspector({
  settings,
  customPresets,
  selectedId,
  measuredLayers,
  ageStylePreviews,
  liveTransform,
  explanation,
  explanationLoading,
  pluginBadgeSets,
  disabled = false,
  onChange,
  onSelect,
  onDuplicate,
  onRemove,
  onToggleBadgeSet,
  onAddRule,
  onEditRule,
  onProvidersSaved,
}: PosterInspectorProps) {
  const { locale } = useLocale();
  const [ribbonColorResetTick, setRibbonColorResetTick] = useState(0);
  const layers = useMemo(() => listPosterLayers(settings), [settings, locale]);
  const selectedLayer = useMemo(
    () => (selectedId ? layers.find((layer) => layer.id === selectedId) : undefined),
    [layers, selectedId],
  );
  const measuredSelected = useMemo(
    () => (selectedId ? measuredLayers?.find((layer) => layer.id === selectedId) : undefined),
    [measuredLayers, selectedId],
  );

  const commitPatch = (patch: Partial<Overlays>) => {
    const next = normalizeOverlays({ ...settings, ...patch });
    next.enabled = inferOverlaysEnabled(next);
    onChange(next);
  };

  const statusFrame = settings.statusFrame ?? { ...DEFAULT_STATUS_FRAME, enabled: false };
  const editFrame = (patch: Partial<StatusFrame>) =>
    commitPatch({ statusFrame: { ...statusFrame, ...patch } });
  const hasAgeMarks =
    settings.quality &&
    (settings.qualityStyle === "age_only" || settings.qualityStyle === "quality_age");
  const standaloneAge = settings.canvas?.objects?.age;
  const hasVisibleStandaloneAge = Boolean(standaloneAge && !standaloneAge.hidden);
  const ageStyleControl = (
    <VisualCardGrid<AgeStyleCard>
      label={t("Style")}
      groupLabel={t("Show the age rating as")}
      columns={3}
      disabled={disabled}
      value={
        settings.ageRatingFormat === "badge"
          ? "official"
          : settings.ageRatingFormat === "number" || settings.ageRatingFormat === "check"
            ? settings.ageRatingFormat
            : settings.ageStyle || undefined
      }
      options={[
        {
          value: "official",
          label: t("Official mark"),
          title: t("Badge"),
          preview: <AgeStylePreview src={ageStylePreviews?.official} />,
        },
        {
          value: "shield",
          label: t("Shield"),
          preview: <AgeStylePreview src={ageStylePreviews?.shield} />,
        },
        {
          value: "pill",
          label: t("Pill"),
          preview: <AgeStylePreview src={ageStylePreviews?.pill} />,
        },
        {
          value: "minimal",
          label: t("Minimal"),
          preview: <AgeStylePreview src={ageStylePreviews?.minimal} />,
        },
        {
          value: "number",
          label: t("Number"),
          title: t("Age number"),
          preview: <AgeStylePreview src={ageStylePreviews?.number} />,
        },
        {
          value: "check",
          label: t("Number ✓"),
          title: t("Age with check mark"),
          preview: <AgeStylePreview src={ageStylePreviews?.check} />,
        },
      ]}
      onChange={(style) => {
        if (style === "official" || style === "number" || style === "check") {
          commitPatch({ ageRatingFormat: style === "official" ? "badge" : style, ageStyle: "" });
        } else {
          commitPatch({ ageRatingFormat: "text", ageStyle: style });
        }
      }}
    />
  );
  const ageShieldFallback =
    settings.ageRating &&
    settings.ageRatingFormat === "badge" &&
    !selectedLayer?.hidden &&
    measuredSelected?.ageShieldFallback ? (
      <p className="rounded-md border border-border/70 bg-bg-subtle/70 px-2.5 py-1.5 text-[11px] text-fg">
        {t("The official mark is unavailable, so the poster uses a shield.")}
      </p>
    ) : null;

  const landscapeLook = settings.canvas?.landscapeLook;
  const usesLegacyRibbon =
    !landscapeLook ||
    settings.ribbonContent === "network" ||
    settings.ribbonContent === "network_and_label";
  const setLandscapeLook = (look: typeof landscapeLook) =>
    commitPatch({ canvas: { ...settings.canvas, landscapeLook: look } });

  if (selectedId && selectedLayer) {
    const isCustom = !isBuiltinLayerId(selectedId);
    const customEl = selectedLayer.custom;
    const placement = selectedLayer.placement;
    const activeLive = liveTransform && liveTransform.id === selectedId ? liveTransform : null;
    const currentX = activeLive?.x ?? placement.x ?? measuredSelected?.x ?? 0;
    const currentY = activeLive?.y ?? placement.y ?? measuredSelected?.y ?? 0;
    const currentScale = activeLive?.scale ?? placement.scale ?? 1;
    const currentOpacity = placement.opacity ?? 1;
    const currentWidth = activeLive?.width ?? customEl?.width ?? 0.36;
    const currentHeight = activeLive?.height ?? customEl?.height ?? 0.16;

    const handleDuplicate = () => {
      if (onDuplicate) {
        onDuplicate(selectedId);
        return;
      }
      const { next, duplicatedId } = duplicatePosterElement(settings, selectedId);
      if (duplicatedId) {
        onChange(next);
        onSelect(duplicatedId);
      }
    };

    const handleRemove = () => {
      if (onRemove) {
        onRemove(selectedId);
        return;
      }
      onChange(removePosterElement(settings, selectedId));
      onSelect(null);
    };

    const handleAnchorPick = (ax: number, ay: number) => {
      const w = measuredSelected?.width ?? (customEl?.width ? customEl.width * currentScale : 0.25);
      const h =
        measuredSelected?.height ?? (customEl?.height ? customEl.height * currentScale : 0.08);
      const isEdgeHuggingRibbon =
        selectedLayer.kind === "ribbon" &&
        (settings.ribbonShape === "notch" ||
          settings.ribbonShape === "sash" ||
          settings.ribbonShape === "top_strip" ||
          settings.ribbonShape === "bottom_strip");
      const mx = isEdgeHuggingRibbon ? 0 : 0.04;
      const my = isEdgeHuggingRibbon ? 0 : 0.03;

      const x = ax === 0 ? mx : ax === 1 ? Math.max(0, 1 - w - mx) : Math.max(0, (1 - w) / 2);
      const y = ay === 0 ? my : ay === 1 ? Math.max(0, 1 - h - my) : Math.max(0, (1 - h) / 2);

      onChange(updateObjectPlacement(settings, selectedId, { x: round4(x), y: round4(y) }));
    };

    const activeAnchor = (() => {
      const w = activeLive?.width ?? measuredSelected?.width ?? 0.25;
      const h = activeLive?.height ?? measuredSelected?.height ?? 0.08;
      const cx = currentX + w / 2;
      const cy = currentY + h / 2;
      const ax = cx < 0.35 ? 0 : cx > 0.65 ? 1 : 0.5;
      const ay = cy < 0.35 ? 0 : cy > 0.65 ? 1 : 0.5;
      return { x: ax, y: ay };
    })();

    return (
      <div className="flex w-full min-w-0 flex-col items-stretch">
        {/* Compact layer header */}
        <div className="flex items-center justify-between gap-1.5 border-b border-border pb-3">
          <div className="flex min-w-0 items-center gap-1.5">
            <Button
              type="button"
              variant="ghost"
              size="sm"
              className="h-7 shrink-0 gap-1 px-1.5 text-xs text-fg-muted hover:text-fg"
              onClick={() => onSelect(null)}
            >
              <ArrowLeft size={13} />
              {t("Poster")}
            </Button>
            <span className="truncate text-xs font-semibold text-fg" title={selectedLayer.name}>
              {selectedLayer.name}
            </span>
          </div>
          <div className="flex shrink-0 items-center gap-0.5">
            <Button
              type="button"
              variant="ghost"
              size="sm"
              disabled={disabled}
              className="h-7 w-7 p-0"
              title={selectedLayer.hidden ? t("Show layer") : t("Hide layer")}
              aria-label={selectedLayer.hidden ? t("Show layer") : t("Hide layer")}
              onClick={() =>
                onChange(
                  updateObjectPlacement(settings, selectedId, { hidden: !selectedLayer.hidden }),
                )
              }
            >
              {selectedLayer.hidden ? <EyeOff size={13} /> : <Eye size={13} />}
            </Button>
            <Button
              type="button"
              variant="ghost"
              size="sm"
              disabled={disabled}
              className="h-7 w-7 p-0"
              title={selectedLayer.locked ? t("Unlock layer") : t("Lock layer")}
              aria-label={selectedLayer.locked ? t("Unlock layer") : t("Lock layer")}
              onClick={() =>
                onChange(
                  updateObjectPlacement(settings, selectedId, { locked: !selectedLayer.locked }),
                )
              }
            >
              {selectedLayer.locked ? <Lock size={13} /> : <Unlock size={13} />}
            </Button>
            {isCustom ? (
              <Button
                type="button"
                variant="ghost"
                size="sm"
                disabled={disabled}
                className="h-7 w-7 p-0"
                title={t("Duplicate layer")}
                aria-label={t("Duplicate layer")}
                onClick={handleDuplicate}
              >
                <Copy size={13} />
              </Button>
            ) : null}
            <Button
              type="button"
              variant="ghost"
              size="sm"
              disabled={disabled}
              className="h-7 w-7 p-0 text-fg-muted hover:text-danger"
              title={t("Remove layer")}
              aria-label={t("Remove layer")}
              onClick={handleRemove}
            >
              <Trash2 size={13} />
            </Button>
          </div>
        </div>

        {/* Element-specific controls */}
        <InspectorSection title={selectedLayer.name} open>
          {landscapeLook &&
          (selectedLayer.kind === "landscape-shade" ||
            selectedLayer.kind === "ribbon" ||
            selectedLayer.kind === "logo" ||
            selectedLayer.kind === "ratings") ? (
            <LandscapeControls
              look={landscapeLook}
              layer={selectedLayer.kind}
              disabled={disabled}
              onChange={setLandscapeLook}
            />
          ) : null}
          {selectedLayer.kind === "ribbon" ? (
            <>
              {usesLegacyRibbon ? (
                <>
                  <VisualCardGrid<Exclude<RibbonShape, "" | "off">>
                    label={t("Shape")}
                    columns={3}
                    disabled={disabled}
                    value={
                      settings.ribbonShape && settings.ribbonShape !== "off"
                        ? settings.ribbonShape
                        : "notch"
                    }
                    options={[
                      {
                        value: "notch",
                        label: t("Top notch"),
                        preview: <RibbonShapePreview shape="notch" />,
                      },
                      {
                        value: "sash",
                        label: t("Corner sash"),
                        preview: <RibbonShapePreview shape="sash" />,
                      },
                      {
                        value: "pill",
                        label: t("Corner pill"),
                        preview: <RibbonShapePreview shape="pill" />,
                      },
                      {
                        value: "banner",
                        label: t("Banner"),
                        preview: <RibbonShapePreview shape="banner" />,
                      },
                      {
                        value: "top_strip",
                        label: t("Top strip"),
                        preview: <RibbonShapePreview shape="top_strip" />,
                      },
                      {
                        value: "bottom_strip",
                        label: t("Bottom strip"),
                        preview: <RibbonShapePreview shape="bottom_strip" />,
                      },
                    ]}
                    onChange={(ribbonShape) => commitPatch({ status: true, ribbonShape })}
                  />

                  <SegmentedToggle<Exclude<RibbonFinish, "">>
                    label={t("Finish")}
                    disabled={disabled}
                    value={settings.ribbonFinish || "frosted"}
                    options={[
                      { value: "frosted", label: t("Frosted") },
                      { value: "filled", label: t("Filled") },
                    ]}
                    onChange={(ribbonFinish) => commitPatch({ ribbonFinish })}
                  />
                </>
              ) : null}
              <SegmentedToggle<Exclude<RibbonContent, "">>
                label={t("Ribbon content")}
                disabled={disabled}
                value={settings.ribbonContent || "text"}
                options={[
                  { value: "text", label: t("Text") },
                  { value: "network", label: t("Network logo") },
                  { value: "network_and_label", label: t("Logo and text") },
                ]}
                onChange={(ribbonContent) => commitPatch({ ribbonContent })}
              />

              <div className="space-y-1.5">
                <label
                  htmlFor="inspector-ribbon-trigger"
                  className="block text-[11px] font-medium text-fg-muted"
                >
                  {t("Show when")}
                </label>
                <SearchSelect
                  id="inspector-ribbon-trigger"
                  ariaLabel={t("Show when")}
                  className="w-full"
                  disabled={disabled}
                  value={settings.ribbonTrigger || "automatic"}
                  options={[
                    { value: "automatic", label: t("Automatic") },
                    { value: "new", label: t("New release") },
                    { value: "leaving", label: t("Leaving soon") },
                    { value: "top_rated", label: t("Top rated") },
                    { value: "quality", label: t("4K / HDR") },
                    { value: "collection", label: t("Collection") },
                    { value: "custom", label: t("Custom text") },
                    { value: "status", label: t("Show status") },
                  ]}
                  onChange={(v) => commitPatch({ ribbonTrigger: v as RibbonTrigger })}
                  {...searchSelectLabels()}
                />
              </div>

              {settings.ribbonTrigger === "status" && settings.ribbonContent !== "network" ? (
                <p className="text-[11px] text-fg-muted">
                  {[t("Returning"), t("Ended"), t("Canceled"), t("In production")].join(" · ")}
                </p>
              ) : null}

              {settings.ribbonTrigger === "custom" ? (
                <div className="space-y-1.5">
                  <label
                    htmlFor="inspector-ribbon-text"
                    className="block text-[11px] font-medium text-fg-muted"
                  >
                    {t("Ribbon text")}
                  </label>
                  <Input
                    id="inspector-ribbon-text"
                    disabled={disabled}
                    placeholder={t("e.g. DIRECTOR'S CUT")}
                    value={settings.ribbonText}
                    onChange={(e) => commitPatch({ ribbonText: e.currentTarget.value })}
                  />
                </div>
              ) : null}

              {usesLegacyRibbon ? (
                <div className="space-y-1.5">
                  <div className="flex items-center justify-between">
                    <span className="text-[11px] font-medium text-fg-muted">
                      {t("Ribbon color")}
                    </span>
                    {settings.ribbonColor && settings.ribbonColor !== "auto" ? (
                      <Button
                        type="button"
                        variant="ghost"
                        size="sm"
                        disabled={disabled}
                        className="h-6 px-1.5 text-[11px]"
                        onClick={() => {
                          setRibbonColorResetTick((n) => n + 1);
                          commitPatch({
                            ribbonColor: settings.ribbonTrigger === "status" ? "auto" : "",
                          });
                        }}
                      >
                        {t("Auto")}
                      </Button>
                    ) : null}
                  </div>
                  <div className="flex">
                    <ColorPicker
                      disabled={disabled}
                      key={`ribbon-color-${ribbonColorResetTick}`}
                      label={
                        settings.ribbonColor === "auto"
                          ? t("Auto")
                          : settings.ribbonColor || t("Auto")
                      }
                      value={
                        settings.ribbonColor === "auto"
                          ? settings.accent
                          : settings.ribbonColor || settings.accent
                      }
                      swatches={RIBBON_SWATCHES}
                      onChange={(ribbonColor) => commitPatch({ ribbonColor })}
                    />
                  </div>
                </div>
              ) : null}
              {!landscapeLook ? (
                <RibbonLayerControls
                  layers={settings.layers}
                  disabled={disabled}
                  onChange={(layers) => commitPatch({ layers })}
                />
              ) : null}
              <LayerEvidence
                explanation={explanation}
                loading={explanationLoading}
                layerKey="status"
              />
            </>
          ) : null}

          {selectedLayer.kind === "network" ? (
            <>
              <VisualCardGrid<NetworkLogoColor>
                label={t("Logo color")}
                value={settings.canvas?.networkColor || "original"}
                disabled={disabled}
                options={[
                  {
                    value: "original",
                    label: t("Original"),
                    preview: <NetworkLogoPreview style="original" />,
                  },
                  {
                    value: "white",
                    label: t("White"),
                    preview: <NetworkLogoPreview style="white" />,
                  },
                  {
                    value: "black",
                    label: t("Black"),
                    preview: <NetworkLogoPreview style="black" />,
                  },
                  { value: "auto", label: t("Auto"), preview: <NetworkLogoPreview style="auto" /> },
                ]}
                onChange={(networkColor) =>
                  commitPatch({ canvas: { ...settings.canvas, networkColor } })
                }
              />
              <VisualCardGrid<Exclude<CanvasTextBackdrop, "">>
                label={t("Backing")}
                columns={3}
                value={settings.canvas?.networkBackdrop || "none"}
                disabled={disabled}
                options={[
                  {
                    value: "none",
                    label: t("None"),
                    preview: <NetworkLogoPreview style="white" />,
                  },
                  {
                    value: "frosted",
                    label: t("Frosted"),
                    preview: <NetworkLogoPreview style="frosted" />,
                  },
                  {
                    value: "filled",
                    label: t("Filled plate"),
                    preview: <NetworkLogoPreview style="filled" />,
                  },
                ]}
                onChange={(networkBackdrop) =>
                  commitPatch({ canvas: { ...settings.canvas, networkBackdrop } })
                }
              />
            </>
          ) : null}

          {selectedLayer.kind === "credits" ? (
            <div className="space-y-3">
              <p className="text-xs text-muted-foreground">
                {t(
                  "Show a badge when movie information lists a scene during or after the credits.",
                )}
              </p>
              <VisualCardGrid<
                "clapper" | "popcorn" | "sparkles" | "ticket" | "film" | "star" | "text"
              >
                label={t("Icon")}
                columns={3}
                value={settings.canvas?.creditsIcon || "film"}
                disabled={disabled}
                options={(
                  [
                    { value: "clapper", label: t("Clapperboard") },
                    { value: "popcorn", label: t("Popcorn") },
                    { value: "sparkles", label: t("Sparkles") },
                    { value: "ticket", label: t("Ticket") },
                    { value: "film", label: t("Film") },
                    { value: "star", label: t("Star") },
                    { value: "text", label: t("Text") },
                  ] as const
                ).map(({ value, label }) => ({
                  value,
                  label,
                  preview: <CreditsIconPreview icon={value} />,
                }))}
                onChange={(creditsIcon) =>
                  commitPatch({ canvas: { ...settings.canvas, creditsIcon } })
                }
              />
              <SegmentedToggle<Exclude<CanvasTextBackdrop, "">>
                label={t("Backing")}
                value={settings.canvas?.creditsBackdrop || "filled"}
                options={[
                  { value: "none", label: t("None") },
                  { value: "frosted", label: t("Frosted") },
                  { value: "filled", label: t("Filled") },
                ]}
                disabled={disabled}
                onChange={(creditsBackdrop) =>
                  commitPatch({ canvas: { ...settings.canvas, creditsBackdrop } })
                }
              />
              <SwitchRow
                id="credits-local"
                label={t("Also check movies when they play")}
                checked={settings.creditsLocal ?? false}
                disabled={disabled}
                onChange={(creditsLocal) => commitPatch({ creditsLocal })}
              />
              <LayerEvidence
                explanation={explanation}
                loading={explanationLoading}
                layerKey="credits"
              />
            </div>
          ) : null}

          {selectedLayer.kind === "marks" ? (
            <>
              <VisualCardGrid<Exclude<QualityStyle, "" | "off" | "pills">>
                label={t("Style")}
                columns={2}
                disabled={disabled}
                value={
                  settings.qualityStyle &&
                  settings.qualityStyle !== "off" &&
                  settings.qualityStyle !== "pills"
                    ? settings.qualityStyle
                    : "bookmark"
                }
                options={[
                  {
                    value: "media_badges",
                    label: t("Media emblems"),
                    preview: <QualityStylePreview style="media_badges" />,
                  },
                  {
                    value: "glass_stack",
                    label: t("Glass stack"),
                    preview: <QualityStylePreview style="glass_stack" />,
                  },
                  {
                    value: "icon_row",
                    label: t("Badge row"),
                    preview: <QualityStylePreview style="icon_row" />,
                  },
                  {
                    value: "minimal_icons",
                    label: t("Minimal icons"),
                    preview: <QualityStylePreview style="minimal_icons" />,
                  },
                  {
                    value: "bookmark",
                    label: t("Corner bookmark"),
                    preview: <QualityStylePreview style="bookmark" />,
                  },
                  {
                    value: "edge_pill",
                    label: t("Edge pill"),
                    preview: <QualityStylePreview style="edge_pill" />,
                  },
                  {
                    value: "quality_age",
                    label: t("Quality + age"),
                    preview: <QualityStylePreview style="quality_age" />,
                  },
                  {
                    value: "age_only",
                    label: t("Age only"),
                    preview: <QualityStylePreview style="age_only" />,
                  },
                ]}
                onChange={(qualityStyle) => commitPatch({ quality: true, qualityStyle })}
              />

              {hasAgeMarks && !hasVisibleStandaloneAge ? ageStyleControl : null}
              {ageShieldFallback}
              <DesignSectionControls
                section="marks"
                layers={settings.layers}
                disabled={disabled}
                onChange={(layers) => commitPatch({ layers })}
              />
              <LayerEvidence
                explanation={explanation}
                loading={explanationLoading}
                layerKey="quality"
              />
            </>
          ) : null}

          {selectedLayer.kind === "age" ? (
            <>
              {ageStyleControl}
              <SwitchRow
                id="inspector-age-rating"
                label={t("Show content rating")}
                checked={settings.ageRating}
                disabled={disabled}
                onChange={(ageRating) => commitPatch({ ageRating })}
              />
              {ageShieldFallback}
            </>
          ) : null}

          {selectedLayer.kind === "ratings" ? (
            <>
              {landscapeLook ? (
                <SwitchRow
                  id="inspector-landscape-score"
                  label={t("Combined score")}
                  checked={settings.ratings}
                  disabled={disabled}
                  onChange={(ratings) => commitPatch({ ratings })}
                />
              ) : (
                <>
                  <VisualCardGrid<Exclude<RatingLayout, "" | "off">>
                    label={t("Layout")}
                    columns={2}
                    disabled={disabled}
                    value={
                      settings.ratingLayout && settings.ratingLayout !== "off"
                        ? settings.ratingLayout
                        : "frosted_bar"
                    }
                    options={[
                      {
                        value: "frosted_bar",
                        label: t("Frosted bar"),
                        preview: <RatingLayoutPreview layout="frosted_bar" />,
                      },
                      {
                        value: "score_bar",
                        label: t("Score bar"),
                        preview: <RatingLayoutPreview layout="score_bar" />,
                      },
                      {
                        value: "pills",
                        label: t("Source pills"),
                        preview: <RatingLayoutPreview layout="pills" />,
                      },
                      {
                        value: "outlined_pills",
                        label: t("Outlined pills"),
                        preview: <RatingLayoutPreview layout="outlined_pills" />,
                      },
                      {
                        value: "minimalist",
                        label: t("Minimalist"),
                        preview: <RatingLayoutPreview layout="minimalist" />,
                      },
                      {
                        value: "info_strip",
                        label: t("Soft info strip"),
                        preview: <RatingLayoutPreview layout="info_strip" />,
                      },
                      {
                        value: "clean",
                        label: t("Clean type"),
                        preview: <RatingLayoutPreview layout="clean" />,
                      },
                    ]}
                    onChange={(ratingLayout) => commitPatch({ ratings: true, ratingLayout })}
                  />

                  <SegmentedToggle<Overlays["ratingStyle"]>
                    label={t("Score display")}
                    disabled={disabled}
                    value={settings.ratingStyle}
                    options={[
                      { value: "combined", label: t("Combined score") },
                      { value: "sources", label: t("Each source") },
                    ]}
                    onChange={(ratingStyle) => commitPatch({ ratingStyle })}
                  />

                  <SegmentedToggle<"icon" | "text">
                    label={t("Show the source as")}
                    disabled={disabled}
                    value={settings.ratingSourceFormat ?? "text"}
                    options={[
                      { value: "icon", label: t("Icon") },
                      { value: "text", label: t("Text") },
                    ]}
                    onChange={(ratingSourceFormat) => commitPatch({ ratingSourceFormat })}
                  />
                </>
              )}

              <div className="border-t border-border/70 pt-3">
                <RatingBadgeSources
                  order={settings.ratingSources}
                  disabled={disabled}
                  onChange={(ratingSources) => commitPatch({ ratingSources })}
                />
              </div>

              {!landscapeLook ? (
                <>
                  <SegmentedToggle<Exclude<RatingPalette, "">>
                    label={t("Color theme")}
                    disabled={disabled}
                    value={settings.ratingPalette || "tiered"}
                    options={[
                      { value: "tiered", label: t("Tiered") },
                      { value: "poster", label: t("Poster tint") },
                      { value: "accent", label: t("Custom accent") },
                    ]}
                    onChange={(ratingPalette) => commitPatch({ ratingPalette })}
                  />

                  <div className="flex">
                    <ColorPicker
                      disabled={disabled}
                      label={t("Accent color")}
                      value={settings.accent || "#d4a574"}
                      swatches={ACCENT_SWATCHES}
                      onChange={(accent) => commitPatch({ accent })}
                    />
                  </div>

                  <SegmentedToggle<Overlays["style"]>
                    label={t("Finish")}
                    disabled={disabled}
                    value={settings.style}
                    options={[
                      { value: "glass", label: t("Glass") },
                      { value: "solid", label: t("Solid") },
                      { value: "minimal", label: t("Minimal") },
                    ]}
                    onChange={(style) => commitPatch({ style })}
                  />

                  <SegmentedToggle<Overlays["position"]>
                    label={t("Placement")}
                    disabled={disabled}
                    value={settings.position}
                    options={[
                      { value: "bottom", label: t("Bottom") },
                      { value: "top", label: t("Top") },
                    ]}
                    onChange={(position) => commitPatch({ position })}
                  />

                  <SegmentedToggle<Overlays["size"]>
                    label={t("Badge size")}
                    disabled={disabled}
                    value={settings.size}
                    options={[
                      { value: "small", label: t("Small"), title: t("Small") },
                      { value: "medium", label: t("Medium"), title: t("Medium") },
                      { value: "large", label: t("Large"), title: t("Large") },
                      { value: "extra-large", label: t("XL"), title: t("Extra large") },
                    ]}
                    onChange={(size) => commitPatch({ size })}
                  />

                  <div className="space-y-2 pt-1">
                    <label className="flex cursor-pointer items-center gap-2 text-xs text-fg">
                      <Checkbox
                        disabled={disabled}
                        checked={!settings.hideDenominator}
                        onChange={(e) => commitPatch({ hideDenominator: !e.currentTarget.checked })}
                      />
                      {t("Show denominator")}
                    </label>
                    <label className="flex cursor-pointer items-center gap-2 text-xs text-fg">
                      <Checkbox
                        disabled={disabled}
                        checked={!settings.hideDot}
                        onChange={(e) => commitPatch({ hideDot: !e.currentTarget.checked })}
                      />
                      {t("Show leading dot")}
                    </label>
                  </div>
                </>
              ) : null}

              <div className="space-y-2 border-t border-border/70 pt-3">
                <SwitchRow
                  id="inspector-title-details"
                  label={t("Title details")}
                  checked={settings.details}
                  disabled={disabled}
                  onChange={(details) => commitPatch({ details })}
                />
                <LayerEvidence
                  explanation={explanation}
                  loading={explanationLoading}
                  layerKey="ratings"
                />
                <LayerEvidence
                  explanation={explanation}
                  loading={explanationLoading}
                  layerKey="details"
                />
              </div>
              <RatingsLayerControls
                layers={settings.layers}
                disabled={disabled}
                onChange={(layers) => commitPatch({ layers })}
              />
            </>
          ) : null}

          {selectedLayer.kind === "logo" ? (
            <>
              <VisualCardGrid<"textless" | "textless_only" | "original">
                label={t("Artwork mode")}
                columns={3}
                disabled={disabled}
                value={
                  settings.artworkMode === "original"
                    ? "original"
                    : settings.artworkMode === "textless_only"
                      ? "textless_only"
                      : "textless"
                }
                options={[
                  {
                    value: "textless",
                    label: t("Textless + logo"),
                    preview: <ArtworkModePreview mode="textless" />,
                  },
                  {
                    value: "textless_only",
                    label: t("Logoless"),
                    preview: <ArtworkModePreview mode="textless_only" />,
                  },
                  {
                    value: "original",
                    label: t("Original"),
                    preview: <ArtworkModePreview mode="original" />,
                  },
                ]}
                onChange={(artworkMode) => commitPatch({ artworkMode: artworkMode as ArtworkMode })}
              />

              {!landscapeLook ? (
                <SegmentedToggle<Exclude<LogoSize, "">>
                  label={t("Logo size")}
                  disabled={disabled}
                  value={settings.logoSize || "medium"}
                  options={[
                    { value: "small", label: t("Small") },
                    { value: "medium", label: t("Medium") },
                    { value: "large", label: t("Large") },
                  ]}
                  onChange={(logoSize) => commitPatch({ logoSize })}
                />
              ) : null}
              {!landscapeLook ? (
                <LogoBoxControls
                  layers={settings.layers}
                  disabled={disabled}
                  onChange={(layers) => commitPatch({ layers })}
                />
              ) : null}
            </>
          ) : null}

          {selectedLayer.kind === "vignette" ? (
            <>
              <VisualCardGrid<"tinted" | "dark" | "none">
                label={t("Backdrop vignette")}
                columns={3}
                disabled={disabled}
                value={
                  settings.vignette === "tinted" || settings.vignette === "dark"
                    ? settings.vignette
                    : "none"
                }
                options={[
                  {
                    value: "tinted",
                    label: t("Poster tint"),
                    preview: <VignettePreview mode="tinted" />,
                  },
                  {
                    value: "dark",
                    label: t("Dark scrim"),
                    preview: <VignettePreview mode="dark" />,
                  },
                  { value: "none", label: t("None"), preview: <VignettePreview mode="none" /> },
                ]}
                onChange={(vignette) => commitPatch({ vignette: vignette as VignetteMode })}
              />

              <ShadeBandControls
                layers={settings.layers}
                disabled={disabled}
                onChange={(layers) => commitPatch({ layers })}
              />
              <DesignSectionControls
                section="tint"
                layers={settings.layers}
                disabled={disabled}
                onChange={(layers) => commitPatch({ layers })}
              />

              <ScrubNumber
                label={t("Opacity")}
                value={Math.round(currentOpacity * 100)}
                min={0}
                max={100}
                step={1}
                unit="%"
                disabled={disabled}
                onChange={(v) =>
                  onChange(
                    updateObjectPlacement(settings, selectedId, { opacity: round4(v / 100) }),
                  )
                }
              />
            </>
          ) : null}

          {selectedLayer.kind === "text" && customEl ? (
            <>
              <div className="space-y-1.5">
                <label
                  htmlFor="inspector-custom-text"
                  className="block text-[11px] font-medium text-fg-muted"
                >
                  {t("Text")}
                </label>
                <Input
                  id="inspector-custom-text"
                  disabled={disabled}
                  value={customEl.text ?? ""}
                  onChange={(e) =>
                    onChange(
                      updateCustomElement(settings, selectedId, { text: e.currentTarget.value }),
                    )
                  }
                />
              </div>

              <div className="space-y-1.5">
                <label
                  htmlFor="inspector-custom-name"
                  className="block text-[11px] font-medium text-fg-muted"
                >
                  {t("Layer name")}
                </label>
                <Input
                  id="inspector-custom-name"
                  disabled={disabled}
                  value={customEl.name ?? ""}
                  onChange={(e) =>
                    onChange(
                      updateCustomElement(settings, selectedId, { name: e.currentTarget.value }),
                    )
                  }
                />
              </div>

              <ScrubNumber
                label={t("Font scale")}
                value={customEl.fontSize ?? 1}
                min={0.5}
                max={2.5}
                step={0.1}
                unit="x"
                disabled={disabled}
                onChange={(fontSize) =>
                  onChange(
                    updateCustomElement(settings, selectedId, { fontSize: round4(fontSize) }),
                  )
                }
              />

              <SegmentedToggle<"left" | "center" | "right">
                label={t("Alignment")}
                disabled={disabled}
                value={customEl.align ?? "center"}
                options={[
                  { value: "left", label: <AlignLeft size={13} />, title: t("Align left") },
                  { value: "center", label: <AlignCenter size={13} />, title: t("Align center") },
                  { value: "right", label: <AlignRight size={13} />, title: t("Align right") },
                ]}
                onChange={(align) => onChange(updateCustomElement(settings, selectedId, { align }))}
              />

              <SegmentedToggle<Exclude<CanvasTextBackdrop, "">>
                label={t("Backdrop")}
                disabled={disabled}
                value={customEl.textBackdrop || "frosted"}
                options={[
                  { value: "none", label: t("None") },
                  { value: "frosted", label: t("Frosted") },
                  { value: "filled", label: t("Filled") },
                ]}
                onChange={(textBackdrop) =>
                  onChange(updateCustomElement(settings, selectedId, { textBackdrop }))
                }
              />

              <div className="flex">
                <ColorPicker
                  disabled={disabled}
                  key={`text-color-${selectedId}`}
                  label={t("Text color")}
                  value={customEl.color || "#ffffff"}
                  swatches={SHAPE_SWATCHES}
                  onChange={(color) =>
                    onChange(updateCustomElement(settings, selectedId, { color }))
                  }
                />
              </div>
            </>
          ) : null}

          {selectedLayer.kind === "shape" && customEl ? (
            <>
              <VisualCardGrid<CanvasShapeKind>
                label={t("Shape")}
                columns={3}
                disabled={disabled}
                value={customEl.shape || "frame"}
                options={[
                  {
                    value: "frame",
                    label: t("Frame"),
                    preview: <ShapeKindPreview shape="frame" />,
                  },
                  {
                    value: "rounded",
                    label: t("Box"),
                    preview: <ShapeKindPreview shape="rounded" />,
                  },
                  {
                    value: "rectangle",
                    label: t("Rectangle"),
                    preview: <ShapeKindPreview shape="rectangle" />,
                  },
                  {
                    value: "ellipse",
                    label: t("Ellipse"),
                    preview: <ShapeKindPreview shape="ellipse" />,
                  },
                  {
                    value: "line",
                    label: t("Divider"),
                    preview: <ShapeKindPreview shape="line" />,
                  },
                ]}
                onChange={(shape) => onChange(updateCustomElement(settings, selectedId, { shape }))}
              />

              <div className="grid grid-cols-2 gap-2">
                <ScrubNumber
                  label={t("W")}
                  ariaLabel={t("Width")}
                  value={Math.round(currentWidth * 100)}
                  min={4}
                  max={100}
                  step={1}
                  unit="%"
                  disabled={disabled}
                  onChange={(v) =>
                    onChange(updateCustomElement(settings, selectedId, { width: round4(v / 100) }))
                  }
                />
                <ScrubNumber
                  label={t("H")}
                  ariaLabel={t("Height")}
                  value={Math.round(currentHeight * 100)}
                  min={1}
                  max={100}
                  step={1}
                  unit="%"
                  disabled={disabled}
                  onChange={(v) =>
                    onChange(updateCustomElement(settings, selectedId, { height: round4(v / 100) }))
                  }
                />
              </div>

              <ScrubNumber
                label={t("Stroke")}
                value={customEl.strokeWidth ?? 3}
                min={1}
                max={16}
                step={1}
                unit="px"
                disabled={disabled}
                onChange={(strokeWidth) =>
                  onChange(updateCustomElement(settings, selectedId, { strokeWidth }))
                }
              />

              <div className="flex gap-2">
                <ColorPicker
                  disabled={disabled}
                  key={`shape-fill-${selectedId}`}
                  label={t("Fill")}
                  value={customEl.color || settings.accent || "#d4a574"}
                  swatches={SHAPE_SWATCHES}
                  onChange={(color) =>
                    onChange(updateCustomElement(settings, selectedId, { color }))
                  }
                />
                <ColorPicker
                  disabled={disabled}
                  key={`shape-stroke-${selectedId}`}
                  label={t("Stroke")}
                  value={customEl.strokeColor || customEl.color || settings.accent || "#d4a574"}
                  swatches={SHAPE_SWATCHES}
                  onChange={(strokeColor) =>
                    onChange(updateCustomElement(settings, selectedId, { strokeColor }))
                  }
                />
              </div>
            </>
          ) : null}
        </InspectorSection>

        {/* Position & size */}
        <InspectorSection title={t("Position & size")} open={selectedLayer.kind !== "vignette"}>
          <div className="space-y-2">
            <div className="flex items-center gap-3">
              <AnchorGrid
                value={activeAnchor}
                disabled={disabled || selectedLayer.locked}
                onPick={handleAnchorPick}
              />
              <div className="min-w-0 flex-1 space-y-1.5">
                <ScrubNumber
                  label={t("X")}
                  value={Math.round(currentX * 100)}
                  min={-10}
                  max={100}
                  step={1}
                  unit="%"
                  disabled={disabled || selectedLayer.locked}
                  onChange={(v) =>
                    onChange(updateObjectPlacement(settings, selectedId, { x: round4(v / 100) }))
                  }
                />
                <ScrubNumber
                  label={t("Y")}
                  value={Math.round(currentY * 100)}
                  min={-10}
                  max={100}
                  step={1}
                  unit="%"
                  disabled={disabled || selectedLayer.locked}
                  onChange={(v) =>
                    onChange(updateObjectPlacement(settings, selectedId, { y: round4(v / 100) }))
                  }
                />
              </div>
            </div>
            <div className="grid grid-cols-2 gap-2">
              <ScrubNumber
                label={selectedLayer.kind === "network" ? t("Size") : t("Scale")}
                value={Math.round(currentScale * 100)}
                min={30}
                max={300}
                step={1}
                unit="%"
                disabled={disabled || selectedLayer.locked}
                onChange={(v) =>
                  onChange(updateObjectPlacement(settings, selectedId, { scale: round4(v / 100) }))
                }
              />
              <ScrubNumber
                label={t("Opacity")}
                value={Math.round(currentOpacity * 100)}
                min={0}
                max={100}
                step={1}
                unit="%"
                disabled={disabled}
                onChange={(v) =>
                  onChange(
                    updateObjectPlacement(settings, selectedId, { opacity: round4(v / 100) }),
                  )
                }
              />
            </div>
          </div>

          <Button
            type="button"
            variant="outline"
            size="sm"
            disabled={disabled || selectedLayer.locked}
            className="w-full gap-1.5 text-xs"
            onClick={() => onChange(resetObjectPlacement(settings, selectedId))}
          >
            <RotateCcw size={12} />
            {t("Reset position")}
          </Button>
        </InspectorSection>
      </div>
    );
  }

  // Nothing selected — Poster overview
  return (
    <div className="flex w-full min-w-0 flex-col items-stretch">
      <InspectorSection title={t("Landscape composition")} open>
        <SwitchRow
          id="inspector-landscape-composition"
          label={t("Editable landscape composition")}
          checked={Boolean(landscapeLook)}
          disabled={disabled}
          onChange={(enabled) => setLandscapeLook(enabled ? { shade: "black" } : undefined)}
        />
        {landscapeLook ? (
          <LandscapeControls
            look={landscapeLook}
            layer="landscape-shade"
            disabled={disabled}
            onChange={setLandscapeLook}
          />
        ) : null}
      </InspectorSection>
      <InspectorSection title={t("Artwork & delivery")} open>
        <VisualCardGrid<"textless" | "textless_only" | "original">
          label={t("Artwork mode")}
          columns={3}
          disabled={disabled}
          value={
            settings.artworkMode === "textless"
              ? "textless"
              : settings.artworkMode === "textless_only"
                ? "textless_only"
                : "original"
          }
          options={[
            {
              value: "textless",
              label: t("Textless + logo"),
              preview: <ArtworkModePreview mode="textless" />,
            },
            {
              value: "textless_only",
              label: t("Logoless"),
              preview: <ArtworkModePreview mode="textless_only" />,
            },
            {
              value: "original",
              label: t("Original"),
              preview: <ArtworkModePreview mode="original" />,
            },
          ]}
          onChange={(artworkMode) => commitPatch({ artworkMode: artworkMode as ArtworkMode })}
        />

        <LayerFontControl
          layers={settings.layers}
          disabled={disabled}
          onChange={(layers) => commitPatch({ layers })}
        />
        <ScrubNumber
          label={t("Artwork brightness")}
          value={Math.round((settings.layers?.artGain ?? 1) * 100)}
          min={50}
          max={100}
          step={1}
          unit="%"
          disabled={disabled}
          onChange={(v) =>
            commitPatch({
              layers: withLayerSection(settings.layers, "artGain", v === 100 ? undefined : v / 100),
            })
          }
        />

        <PosterFramingControls
          layers={settings.layers}
          disabled={disabled}
          onChange={(layers) => commitPatch({ layers })}
        />

        {settings.artworkMode === "textless" ? (
          <>
            <SegmentedToggle<Exclude<LogoSize, "">>
              label={t("Clearlogo size")}
              disabled={disabled}
              value={settings.logoSize || "medium"}
              options={[
                { value: "small", label: t("Small") },
                { value: "medium", label: t("Medium") },
                { value: "large", label: t("Large") },
              ]}
              onChange={(logoSize) => commitPatch({ logoSize })}
            />
            <LogoBoxControls
              layers={settings.layers}
              disabled={disabled}
              onChange={(layers) => commitPatch({ layers })}
            />
          </>
        ) : null}

        {settings.artworkMode !== "textless_only" ? (
          <TitleTextControls
            layers={settings.layers}
            disabled={disabled}
            onChange={(layers) => commitPatch({ layers })}
          />
        ) : null}

        <VisualCardGrid<"tinted" | "dark" | "none">
          label={t("Backdrop vignette")}
          columns={3}
          disabled={disabled}
          value={
            settings.vignette === "tinted" || settings.vignette === "dark"
              ? settings.vignette
              : "none"
          }
          options={[
            {
              value: "tinted",
              label: t("Poster tint"),
              preview: <VignettePreview mode="tinted" />,
            },
            { value: "dark", label: t("Dark scrim"), preview: <VignettePreview mode="dark" /> },
            { value: "none", label: t("None"), preview: <VignettePreview mode="none" /> },
          ]}
          onChange={(vignette) => commitPatch({ vignette: vignette as VignetteMode })}
        />

        <ShadeBandControls
          layers={settings.layers}
          disabled={disabled}
          onChange={(layers) => commitPatch({ layers })}
        />

        <div className="space-y-2 border-t border-border/70 pt-3">
          <SwitchRow
            id="overview-landscape"
            label={t("16:9 landscape cards")}
            checked={settings.landscape}
            disabled={disabled}
            onChange={(landscape) => commitPatch({ landscape })}
          />
          <SwitchRow
            id="overview-age-rating"
            label={t("Content rating")}
            checked={settings.ageRating}
            disabled={disabled}
            onChange={(ageRating) => commitPatch({ ageRating })}
          />
          {!hasVisibleStandaloneAge && !hasAgeMarks ? ageStyleControl : null}
          <SwitchRow
            id="overview-episode-badges"
            label={t("Badges on episodes")}
            checked={settings.episodeBadges}
            disabled={disabled}
            onChange={(episodeBadges) => commitPatch({ episodeBadges })}
          />
          <SwitchRow
            id="overview-personalize"
            label={t("Match posters to taste")}
            checked={settings.personalize}
            disabled={disabled}
            onChange={(personalize) => commitPatch({ personalize })}
          />
          <SwitchRow
            id="overview-localize"
            label={t("Localized artwork")}
            checked={settings.localize}
            disabled={disabled}
            onChange={(localize) => commitPatch({ localize })}
          />
        </div>
      </InspectorSection>

      <InspectorSection title={t("Release frame")} open={statusFrame.enabled}>
        <SwitchRow
          id="release-frame"
          label={t("Show release frame")}
          checked={statusFrame.enabled}
          disabled={disabled}
          onChange={(enabled) => editFrame({ enabled })}
        />
        {statusFrame.enabled ? (
          <div className="space-y-3">
            <div className="grid grid-cols-2 gap-2">
              <ScrubNumber
                label={t("Border thickness")}
                min={2}
                max={24}
                value={statusFrame.thickness}
                disabled={disabled}
                onChange={(thickness) => editFrame({ thickness: Math.round(thickness) })}
              />
              <ScrubNumber
                label={t("Corner roundness")}
                min={0}
                max={48}
                value={statusFrame.radius}
                disabled={disabled}
                onChange={(radius) => editFrame({ radius: Math.round(radius) })}
              />
            </div>
            <SwitchRow
              id="release-frame-shadow"
              label={t("Inner shadow")}
              checked={statusFrame.shadow}
              disabled={disabled}
              onChange={(shadow) => editFrame({ shadow })}
            />
            <SegmentedToggle<StatusFrame["banner"]>
              label={t("Banner edge")}
              disabled={disabled}
              value={statusFrame.banner}
              onChange={(banner) => editFrame({ banner })}
              options={[
                { value: "top", label: t("Top") },
                { value: "bottom", label: t("Bottom") },
              ]}
            />
            <fieldset disabled={disabled} className="grid grid-cols-2 gap-2">
              {(
                [
                  ["coming", t("Coming soon"), "#C62542"],
                  ["expected", t("Expected release"), "#C62542"],
                  ["waiting", t("Not available yet"), "#7738A3"],
                  ["new", t("Newly added"), "#116C57"],
                ] as const
              ).map(([key, label, fallback]) => (
                <ColorPicker
                  key={key}
                  disabled={disabled}
                  label={label}
                  value={statusFrame[key] || fallback}
                  swatches={[fallback, "#C62542", "#7738A3", "#116C57", "#235C97", "#A44816"]}
                  onChange={(color) => editFrame({ [key]: color })}
                />
              ))}
            </fieldset>
          </div>
        ) : null}
      </InspectorSection>

      <InspectorSection title={t("Rating sources")} open={false}>
        <RatingBadgeSources
          order={settings.ratingSources}
          disabled={disabled}
          onChange={(ratingSources) => commitPatch({ ratingSources })}
          hideHeading
        />
      </InspectorSection>

      <InspectorSection title={t("Poster sources")} open={false}>
        <PosterProviders onSaved={onProvidersSaved} hideHeading />
      </InspectorSection>

      <InspectorSection
        title={t("Library & client rules")}
        open={settings.rules.length > 0}
        badge={
          settings.rules.length > 0 ? (
            <Badge variant="secondary" className="h-4 px-1.5 text-[10px]">
              {settings.rules.length}
            </Badge>
          ) : undefined
        }
      >
        {settings.rules.length > 0 ? (
          <div className="space-y-1.5">
            {settings.rules.map((rule) => (
              <button
                key={rule.id}
                type="button"
                disabled={disabled}
                onClick={() => onEditRule(rule)}
                className={cn(
                  "flex w-full items-center justify-between gap-2 rounded-lg border border-border bg-surface px-2.5 py-2 text-left transition-colors hover:border-fg-muted/50 hover:bg-surface-hover focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-primary",
                  disabled ? "cursor-not-allowed opacity-55" : "cursor-pointer",
                )}
              >
                <div className="min-w-0">
                  <div className="truncate text-xs font-medium text-fg">
                    {ruleDisplayName(rule)}
                  </div>
                  <div className="truncate text-[11px] text-fg-muted">
                    {ruleSummary(rule, customPresets)}
                  </div>
                </div>
                <ChevronRight size={14} className="shrink-0 text-fg-muted" />
              </button>
            ))}
          </div>
        ) : null}

        <Button
          type="button"
          variant="outline"
          size="sm"
          disabled={disabled}
          className="w-full gap-1.5 text-xs"
          onClick={onAddRule}
        >
          <Plus size={13} />
          {t("Add rule")}
        </Button>
      </InspectorSection>

      {pluginBadgeSets.length > 0 ? (
        <InspectorSection title={t("Plugin badges")} open>
          <div className="space-y-2.5">
            {pluginBadgeSets.map((item) => (
              <div key={item.entryKey} className="space-y-1.5">
                <div className="flex items-center justify-between gap-2">
                  <div className="min-w-0">
                    <label
                      htmlFor={`plugin-badge-${item.entryKey}`}
                      className="block cursor-pointer truncate text-xs font-medium text-fg"
                    >
                      {item.fullLabel}
                    </label>
                    {item.hint ? (
                      <p className="truncate text-[11px] text-fg-muted">{item.hint}</p>
                    ) : null}
                  </div>
                  <Switch
                    id={`plugin-badge-${item.entryKey}`}
                    aria-label={item.fullLabel}
                    checked={item.enabled}
                    disabled={disabled}
                    onChange={(e) =>
                      onToggleBadgeSet(item.pluginId, item.setKey, e.currentTarget.checked)
                    }
                  />
                </div>
                <LayerEvidence
                  explanation={explanation}
                  loading={explanationLoading}
                  layerKey={item.layerKey}
                />
              </div>
            ))}
          </div>
        </InspectorSection>
      ) : null}
    </div>
  );
}
