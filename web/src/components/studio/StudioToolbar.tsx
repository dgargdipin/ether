import type { ReactNode } from "react";
import { Button, Tooltip } from "@braedonsaunders/appkit-ui";
import { Scan, ZoomIn, ZoomOut } from "lucide-react";
import { t } from "../../i18n";

export function ToolButton(p: {
  label: string;
  shortcut?: string;
  active?: boolean;
  onClick?(): void;
  children: ReactNode;
  disabled?: boolean;
}) {
  return (
    <Tooltip
      content={
        <span className="flex items-center gap-4">
          {p.label}
          {p.shortcut && <kbd className="text-[10px] opacity-60">{p.shortcut}</kbd>}
        </span>
      }
    >
      <Button
        size="sm"
        variant={p.active ? "secondary" : "ghost"}
        className="h-8 min-w-8 px-2"
        aria-label={p.label}
        aria-pressed={p.active}
        disabled={p.disabled}
        onClick={p.onClick}
      >
        {p.children}
      </Button>
    </Tooltip>
  );
}

export function ZoomControls(p: {
  zoom: number;
  onZoom(z: number): void;
  min?: number;
  max?: number;
  step?: number;
  onFit?(): void;
  disabled?: boolean;
}) {
  const min = p.min ?? 0.25;
  const max = p.max ?? 3;
  const step = p.step ?? 0.1;

  return (
    <>
      <ToolButton
        label={t("Zoom out")}
        shortcut="−"
        disabled={p.disabled}
        onClick={() => p.onZoom(Math.max(min, Number((p.zoom - step).toFixed(4))))}
      >
        <ZoomOut size={15} />
      </ToolButton>
      <button
        type="button"
        disabled={p.disabled}
        className="w-10 shrink-0 text-center text-[11px] tabular-nums text-fg-muted disabled:opacity-40"
        aria-label={t("Reset zoom")}
        onClick={() => p.onZoom(1)}
      >
        {Math.round(p.zoom * 100)}%
      </button>
      <ToolButton
        label={t("Zoom in")}
        shortcut="+"
        disabled={p.disabled}
        onClick={() => p.onZoom(Math.min(max, Number((p.zoom + step).toFixed(4))))}
      >
        <ZoomIn size={15} />
      </ToolButton>
      {p.onFit && (
        <ToolButton label={t("Fit to viewport")} disabled={p.disabled} onClick={p.onFit}>
          <Scan size={15} />
        </ToolButton>
      )}
    </>
  );
}
