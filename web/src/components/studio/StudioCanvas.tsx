import { useEffect, useRef, type ReactNode } from "react";
import type { ResizeSide, StudioRect, StudioSelectionBox, StudioSnapGuides } from "./types";

const RESIZE_HANDLES: ReadonlyArray<readonly [ResizeSide, number, number]> = [
  ["nw", 0, 0],
  ["n", 0.5, 0],
  ["ne", 1, 0],
  ["e", 1, 0.5],
  ["se", 1, 1],
  ["s", 0.5, 1],
  ["sw", 0, 1],
  ["w", 0, 0.5],
];

function cursorForSide(side: ResizeSide): string {
  if (side === "n" || side === "s") return "cursor-ns-resize";
  if (side === "e" || side === "w") return "cursor-ew-resize";
  if (side === "nw" || side === "se") return "cursor-nwse-resize";
  return "cursor-nesw-resize";
}

function guideColor(kind: StudioSnapGuides["xKind"]): string {
  if (kind === "sibling") return "#38bdf8";
  if (kind === "canvas") return "#f472b6";
  return "#ff77d4";
}

function formatGuideLabel(label: string): string {
  const trimmed = label.trim();
  if (trimmed.length <= 16) return trimmed;
  return `${trimmed.slice(0, 15)}…`;
}

function estimatePillWidth(label: string, screenUnit: number): number {
  return (Math.max(26, label.length * 6.2) + 12) * screenUnit;
}

export type StudioViewportProps = {
  /** Target aspect ratio (width / height), e.g. `16 / 9` or `2 / 3`. */
  aspectRatio: number;
  /** Fit the canvas inside the viewport bounds using a ResizeObserver. */
  fit?: boolean;
  /** Current zoom multiplier (metadata attribute; callers apply to stage width). */
  zoom?: number;
  /** Minimum computed fit width in CSS pixels. Defaults to 120. */
  minWidth?: number;
  className?: string;
  onFitWidth?(w: number): void;
  children: ReactNode;
};

/**
 * Dotted-grid studio stage viewport that measures available bounds and computes
 * an aspect-ratio-fitted width whenever `fit` is enabled.
 */
export function StudioViewport({
  aspectRatio,
  fit,
  zoom,
  minWidth = 120,
  className,
  onFitWidth,
  children,
}: StudioViewportProps) {
  const viewportRef = useRef<HTMLDivElement>(null);
  const onFitWidthRef = useRef(onFitWidth);
  onFitWidthRef.current = onFitWidth;

  useEffect(() => {
    if (!fit || !viewportRef.current) return;
    const observer = new ResizeObserver(([entry]) => {
      if (!entry) return;
      const fitted = Math.max(
        minWidth,
        Math.floor(Math.min(entry.contentRect.width, entry.contentRect.height * aspectRatio)) - 2,
      );
      onFitWidthRef.current?.(fitted);
    });
    observer.observe(viewportRef.current);
    return () => observer.disconnect();
  }, [fit, aspectRatio, minWidth]);

  return (
    <div
      ref={viewportRef}
      data-zoom={zoom}
      className={
        className ??
        (fit
          ? "app-scroll relative flex h-full min-h-0 flex-1 overflow-auto p-5"
          : "app-scroll overflow-auto p-4")
      }
      style={{
        backgroundImage:
          "radial-gradient(color-mix(in srgb, var(--color-border, #ffffff12) 35%, transparent) 1px, transparent 1px)",
        backgroundSize: "12px 12px",
      }}
    >
      {fit ? (
        <div className="m-auto flex shrink-0 items-center justify-center">{children}</div>
      ) : (
        children
      )}
    </div>
  );
}

export type StudioSelectionOverlayProps = {
  width: number;
  height: number;
  screenUnit: number;
  touch?: boolean;
  safe?: boolean;
  safeInsets?: [number, number];
  hoverBox?: StudioSelectionBox;
  selectionBox?: StudioSelectionBox;
  rotatable?: boolean;
  marquee?: StudioRect;
  guides?: StudioSnapGuides;
  children?: ReactNode;
};

/**
 * Crisp vector overlay for studio canvases: safe-area guides, hover outline,
 * selection bounding box with 8 resize handles, optional rotation stem,
 * marquee rectangle, snap guide lines, and an arbitrary SVG children slot.
 */
export function StudioSelectionOverlay({
  width,
  height,
  screenUnit,
  touch,
  safe,
  safeInsets = [0.05, 0.1],
  hoverBox,
  selectionBox,
  rotatable,
  marquee,
  guides,
  children,
}: StudioSelectionOverlayProps) {
  const hoverDeg = hoverBox ? ((hoverBox.rotate ?? 0) * 180) / Math.PI : 0;
  const selectionDeg = selectionBox ? ((selectionBox.rotate ?? 0) * 180) / Math.PI : 0;
  const safeStrokeWidth = Math.max(1, screenUnit);
  const safeDash = `${6 * screenUnit} ${4 * screenUnit}`;
  const xGuideColor = guideColor(guides?.xKind);
  const yGuideColor = guideColor(guides?.yKind);

  const guideTick = 5 * screenUnit;
  const pillH = 17 * screenUnit;
  const pillRadius = 4 * screenUnit;
  const pillFontSize = 10 * screenUnit;

  const xLabelText = guides?.xLabel ? formatGuideLabel(guides.xLabel) : undefined;
  const xPillW = xLabelText ? estimatePillWidth(xLabelText, screenUnit) : 0;
  const xPillCenter =
    guides?.x !== undefined
      ? Math.max(
          xPillW / 2 - 4 * screenUnit,
          Math.min(width - xPillW / 2 + 4 * screenUnit, guides.x),
        )
      : 0;
  const xPillY = -guideTick - pillH;

  const yLabelText = guides?.yLabel ? formatGuideLabel(guides.yLabel) : undefined;
  const yPillW = yLabelText ? estimatePillWidth(yLabelText, screenUnit) : 0;
  const yPillX = -guideTick - yPillW;
  const yPillCenter =
    guides?.y !== undefined ? Math.max(pillH / 2, Math.min(height - pillH / 2, guides.y)) : 0;

  return (
    <svg
      viewBox={`0 0 ${width} ${height}`}
      className="pointer-events-none absolute inset-0 h-full w-full overflow-visible"
      aria-hidden="true"
    >
      {safe && (
        <g fill="none" stroke="#ffffff88" strokeWidth={safeStrokeWidth} strokeDasharray={safeDash}>
          {safeInsets.map((inset, index) => (
            <rect
              key={index}
              x={width * inset}
              y={height * inset}
              width={width * (1 - inset * 2)}
              height={height * (1 - inset * 2)}
            />
          ))}
        </g>
      )}
      {hoverBox && (
        <g
          transform={`translate(${hoverBox.x} ${hoverBox.y}) rotate(${hoverDeg})`}
          fill="none"
          stroke="#76a9ff"
          strokeWidth={screenUnit}
        >
          <rect width={hoverBox.w} height={hoverBox.h} />
        </g>
      )}
      {selectionBox && (
        <g
          transform={`translate(${selectionBox.x} ${selectionBox.y}) rotate(${selectionDeg})`}
          fill="none"
          stroke="#76a9ff"
          strokeWidth={screenUnit}
        >
          <rect width={selectionBox.w} height={selectionBox.h} />
          {RESIZE_HANDLES.map(([side, x, y]) => {
            const cx = x * selectionBox.w;
            const cy = y * selectionBox.h;
            const size = (touch ? 11 : 7) * screenUnit;
            const target = (touch ? 30 : 18) * screenUnit;
            return (
              <g key={side}>
                <rect
                  data-mode={`resize:${side}`}
                  className={`pointer-events-auto ${cursorForSide(side)}`}
                  x={cx - target / 2}
                  y={cy - target / 2}
                  width={target}
                  height={target}
                  fill="transparent"
                  stroke="none"
                />
                <rect
                  className="pointer-events-none"
                  x={cx - size / 2}
                  y={cy - size / 2}
                  width={size}
                  height={size}
                  fill="white"
                />
              </g>
            );
          })}
          {rotatable && (
            <>
              <line x1={selectionBox.w / 2} x2={selectionBox.w / 2} y1={0} y2={-30 * screenUnit} />
              <circle
                data-mode="rotate"
                className="pointer-events-auto cursor-grab"
                cx={selectionBox.w / 2}
                cy={-30 * screenUnit}
                r={(touch ? 16 : 10) * screenUnit}
                fill="transparent"
                stroke="none"
              />
              <circle
                className="pointer-events-none"
                cx={selectionBox.w / 2}
                cy={-30 * screenUnit}
                r={(touch ? 6 : 4) * screenUnit}
                fill="white"
              />
            </>
          )}
        </g>
      )}
      {children}
      {marquee && (
        <rect
          x={marquee.x}
          y={marquee.y}
          width={marquee.w}
          height={marquee.h}
          fill="#76a9ff33"
          stroke="#76a9ff"
          strokeWidth={screenUnit}
        />
      )}
      {guides?.x !== undefined && (
        <g>
          <line
            x1={guides.x}
            x2={guides.x}
            y1={-guideTick}
            y2={height}
            stroke={xGuideColor}
            strokeWidth={1.5 * screenUnit}
            strokeDasharray={
              guides.xKind === "sibling" ? `${4 * screenUnit} ${3 * screenUnit}` : undefined
            }
          />
          {xLabelText && (
            <g>
              <rect
                x={xPillCenter - xPillW / 2}
                y={xPillY}
                width={xPillW}
                height={pillH}
                rx={pillRadius}
                fill="#090d16"
                fillOpacity={0.94}
                stroke={xGuideColor}
                strokeOpacity={0.75}
                strokeWidth={screenUnit}
              />
              <text
                x={xPillCenter}
                y={xPillY + pillH / 2}
                textAnchor="middle"
                dominantBaseline="central"
                fill={xGuideColor}
                fontSize={pillFontSize}
                fontWeight={600}
              >
                {xLabelText}
              </text>
            </g>
          )}
        </g>
      )}
      {guides?.y !== undefined && (
        <g>
          <line
            y1={guides.y}
            y2={guides.y}
            x1={-guideTick}
            x2={width}
            stroke={yGuideColor}
            strokeWidth={1.5 * screenUnit}
            strokeDasharray={
              guides.yKind === "sibling" ? `${4 * screenUnit} ${3 * screenUnit}` : undefined
            }
          />
          {yLabelText && (
            <g>
              <rect
                x={yPillX}
                y={yPillCenter - pillH / 2}
                width={yPillW}
                height={pillH}
                rx={pillRadius}
                fill="#090d16"
                fillOpacity={0.94}
                stroke={yGuideColor}
                strokeOpacity={0.75}
                strokeWidth={screenUnit}
              />
              <text
                x={yPillX + yPillW / 2}
                y={yPillCenter}
                textAnchor="middle"
                dominantBaseline="central"
                fill={yGuideColor}
                fontSize={pillFontSize}
                fontWeight={600}
              >
                {yLabelText}
              </text>
            </g>
          )}
        </g>
      )}
    </svg>
  );
}
