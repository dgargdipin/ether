import { Input, Spinner } from "@braedonsaunders/appkit-ui";
import { Lock } from "lucide-react";
import {
  useCallback,
  useEffect,
  useMemo,
  useRef,
  useState,
  type KeyboardEvent as ReactKeyboardEvent,
  type PointerEvent as ReactPointerEvent,
  type WheelEvent as ReactWheelEvent,
} from "react";
import { ErrorPanel } from "../../../components/feedback";
import {
  StudioSelectionOverlay,
  StudioViewport,
  computeSnap,
  type ResizeSide,
  type StudioRect,
  type StudioSelectionBox,
  type StudioSnapGuides,
} from "../../../components/studio";
import { t } from "../../../i18n";
import { useLocale } from "../../../i18n/react";
import { apiFetch } from "../../../lib/api";
import { useDebouncedValue } from "../../../lib/hooks";
import {
  canvasPreviewURL,
  type CanvasDesign,
  type CanvasElement,
  type CanvasLayer,
  type CanvasPreviewResponse,
  type ObjectPlacement,
  type Overlays,
} from "../model";
import {
  duplicatePosterElement,
  isBuiltinLayerId,
  listPosterLayers,
  removePosterElement,
  updateCustomElement,
  updateObjectPlacement,
} from "./elements";
import type { LiveLayerTransform, PosterEditorCanvasProps } from "./types";

type LiveLayerItem = {
  layer: CanvasLayer;
  opacity: number;
  locked: boolean;
  custom?: CanvasElement;
  name: string;
};

const MOVE_DRAG_THRESHOLD_PX = 6;
const RESIZE_DRAG_THRESHOLD_PX = 4;

type SiblingSnapTarget = {
  rect: StudioRect;
  name: string;
};

type GestureState =
  | {
      kind: "move";
      id: string;
      startClientX: number;
      startClientY: number;
      startNx: number;
      startNy: number;
      moved: boolean;
      initialX: number;
      initialY: number;
      width: number;
      height: number;
      initialSettings: Overlays;
      otherRects: StudioRect[];
      siblings: SiblingSnapTarget[];
      pendingNext?: Overlays;
    }
  | {
      kind: "resize";
      side: ResizeSide;
      id: string;
      startClientX: number;
      startClientY: number;
      startNx: number;
      startNy: number;
      moved: boolean;
      initialX: number;
      initialY: number;
      width: number;
      height: number;
      naturalWidth: number;
      naturalHeight: number;
      initialScale: number;
      custom?: CanvasElement;
      initialSettings: Overlays;
      otherRects: StudioRect[];
      siblings: SiblingSnapTarget[];
      pendingNext?: Overlays;
    };

function clamp(v: number, min: number, max: number): number {
  return Math.min(max, Math.max(min, v));
}

function round4(v: number): number {
  return Math.round(v * 10000) / 10000;
}

function isEditableElement(target: EventTarget | null): boolean {
  if (!(target instanceof HTMLElement)) return false;
  if (target.isContentEditable) return true;
  const tag = target.tagName;
  return tag === "INPUT" || tag === "TEXTAREA" || tag === "SELECT";
}

/**
 * Strip purely geometric, visibility, lock, and paint-order fields before
 * building the debounced canvas fetch URL so dragging, resizing, opacity
 * scrubbing, hiding, and reordering run at instant 60fps with zero refetches.
 */
function stripGeometryForFetch(settings: Overlays): Overlays {
  const srcCanvas = settings.canvas;
  let hasHiddenLayer = false;

  let nextCanvas: CanvasDesign | undefined;
  if (srcCanvas) {
    const objects: Record<string, ObjectPlacement> = {};
    if (srcCanvas.objects) {
      for (const [id, placement] of Object.entries(srcCanvas.objects)) {
        if (!placement) continue;
        if (placement.hidden) hasHiddenLayer = true;
        // Auto color is sampled at the saved placement. Dragging still uses
        // the current raster until the new placement is committed.
        objects[id] =
          id === "network" && srcCanvas.networkColor === "auto"
            ? { x: placement.x, y: placement.y, scale: placement.scale }
            : id === "age" && placement.hidden
              ? { hidden: true }
              : {};
      }
    }

    const elements: CanvasElement[] = (srcCanvas.elements ?? []).map((el) => {
      if (el.hidden) hasHiddenLayer = true;
      const stripped: CanvasElement = {
        id: el.id,
        kind: el.kind,
      };
      if (el.name !== undefined) stripped.name = el.name;
      if (el.text !== undefined) stripped.text = el.text;
      if (el.fontSize !== undefined) stripped.fontSize = el.fontSize;
      if (el.align !== undefined) stripped.align = el.align;
      if (el.textBackdrop !== undefined) stripped.textBackdrop = el.textBackdrop;
      if (el.shape !== undefined) stripped.shape = el.shape;
      if (el.color !== undefined) stripped.color = el.color;
      if (el.strokeColor !== undefined) stripped.strokeColor = el.strokeColor;
      if (el.strokeWidth !== undefined) stripped.strokeWidth = el.strokeWidth;
      if (el.width !== undefined) stripped.width = el.width;
      if (el.height !== undefined) stripped.height = el.height;
      return stripped;
    });

    const out: CanvasDesign = {};
    if (srcCanvas.landscapeLook) out.landscapeLook = srcCanvas.landscapeLook;
    if (Object.keys(objects).length > 0) out.objects = objects;
    if (elements.length > 0) out.elements = elements;
    if (srcCanvas.creditsIcon !== undefined) out.creditsIcon = srcCanvas.creditsIcon;
    if (srcCanvas.creditsBackdrop !== undefined) out.creditsBackdrop = srcCanvas.creditsBackdrop;
    if (srcCanvas.networkColor !== undefined) out.networkColor = srcCanvas.networkColor;
    if (srcCanvas.networkBackdrop !== undefined) out.networkBackdrop = srcCanvas.networkBackdrop;
    if (srcCanvas.text !== undefined) out.text = srcCanvas.text;
    if (srcCanvas.shape !== undefined) out.shape = srcCanvas.shape;
    if (Object.keys(out).length > 0) {
      nextCanvas = out;
    }
  }

  return {
    ...settings,
    enabled: settings.enabled || hasHiddenLayer,
    canvas: nextCanvas,
  };
}

function describeGuide(
  coord: number,
  axis: "x" | "y",
  siblings: SiblingSnapTarget[],
): { label?: string; kind: "canvas" | "safe" | "sibling" } {
  if (Math.abs(coord - 0.5) < 0.002) return { label: t("Center"), kind: "canvas" };
  if (Math.abs(coord - 0.04) < 0.002 || Math.abs(coord - 0.96) < 0.002) {
    return { label: t("Safe"), kind: "safe" };
  }
  if (Math.abs(coord) < 0.002 || Math.abs(coord - 1) < 0.002) {
    return { label: t("Edge"), kind: "canvas" };
  }
  for (const sib of siblings) {
    const start = axis === "x" ? sib.rect.x : sib.rect.y;
    const size = axis === "x" ? sib.rect.w : sib.rect.h;
    if (
      Math.abs(coord - start) < 0.002 ||
      Math.abs(coord - (start + size / 2)) < 0.002 ||
      Math.abs(coord - (start + size)) < 0.002
    ) {
      return { label: sib.name || t("Align"), kind: "sibling" };
    }
  }
  return { label: t("Align"), kind: "sibling" };
}

export function PosterEditorCanvas({
  title,
  settings,
  effectiveSettings,
  selectedId,
  onSelect,
  onChange,
  onBeginGesture,
  onEndGesture,
  onLiveTransformChange,
  user,
  lang,
  nonce,
  scopeLibrary,
  scopeClient,
  zoom,
  onZoomChange,
  safeGuides = false,
  disabled = false,
  onLayersMeasured,
}: PosterEditorCanvasProps) {
  const { locale } = useLocale();
  const stageRef = useRef<HTMLDivElement>(null);
  const gestureRef = useRef<GestureState | null>(null);
  const onLayersMeasuredRef = useRef(onLayersMeasured);
  onLayersMeasuredRef.current = onLayersMeasured;
  const onLiveTransformChangeRef = useRef(onLiveTransformChange);
  onLiveTransformChangeRef.current = onLiveTransformChange;

  const [fitWidth, setFitWidth] = useState(340);
  const [canvas, setCanvas] = useState<CanvasPreviewResponse | null>(null);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<unknown>(null);
  const [settledUrl, setSettledUrl] = useState<string>();
  const [retryTick, setRetryTick] = useState(0);

  const [hoverId, setHoverId] = useState<string | null>(null);
  const [guides, setGuides] = useState<StudioSnapGuides>({});
  const [dragOverride, setDragOverride] = useState<LiveLayerTransform | null>(null);
  const [editingId, setEditingId] = useState<string | null>(null);
  const [editingDraft, setEditingDraft] = useState("");

  const updateLiveTransform = useCallback((next: LiveLayerTransform | null) => {
    setDragOverride(next);
    onLiveTransformChangeRef.current?.(next);
  }, []);

  useEffect(() => {
    return () => {
      onLiveTransformChangeRef.current?.(null);
    };
  }, []);

  const fetchSettings = useMemo(
    () => stripGeometryForFetch(effectiveSettings),
    [effectiveSettings],
  );

  const fetchUrl = useMemo(
    () =>
      canvasPreviewURL(fetchSettings, title.key, user, lang, nonce, {
        aspect: fetchSettings.canvas?.landscapeLook ? "landscape" : undefined,
        library: scopeLibrary || undefined,
        client: scopeClient || undefined,
      }),
    [fetchSettings, title.key, user, lang, nonce, scopeLibrary, scopeClient],
  );

  const debouncedUrl = useDebouncedValue(fetchUrl, 180);
  const previewPending = loading || fetchUrl !== settledUrl;

  useEffect(() => {
    const controller = new AbortController();
    setLoading(true);
    setError(null);
    apiFetch<CanvasPreviewResponse>(debouncedUrl, { signal: controller.signal })
      .then((res) => {
        if (controller.signal.aborted) return;
        setCanvas(res);
        setSettledUrl(debouncedUrl);
        setLoading(false);
      })
      .catch((err: unknown) => {
        if (controller.signal.aborted) return;
        setError(err);
        setSettledUrl(debouncedUrl);
        setLoading(false);
      });
    return () => controller.abort();
  }, [debouncedUrl, retryTick]);

  const retryPreview = () => {
    setLoading(true);
    setRetryTick((n) => n + 1);
  };

  // Clear inline text edit if selection leaves or element disappears.
  useEffect(() => {
    if (editingId && editingId !== selectedId) {
      setEditingId(null);
    }
  }, [editingId, selectedId]);

  const liveItems = useMemo<LiveLayerItem[]>(() => {
    if (!canvas) return [];

    const fetchedById = new Map<string, CanvasLayer>();
    for (const layer of canvas.layers) {
      fetchedById.set(layer.id, layer);
    }

    const desired = listPosterLayers(effectiveSettings);
    const hasHidden = desired.some((entry) => entry.hidden);
    if (!effectiveSettings.enabled && !hasHidden) {
      return [];
    }

    const items: LiveLayerItem[] = [];
    const consumed = new Set<string>();

    for (const entry of desired) {
      consumed.add(entry.id);
      if (entry.hidden) continue;
      const baseLayer = fetchedById.get(entry.id);
      if (!baseLayer) continue;

      const scale = entry.placement.scale ?? 1;
      const baseW =
        entry.custom?.kind === "shape" && entry.custom.width !== undefined
          ? entry.custom.width
          : baseLayer.naturalWidth;
      const baseH =
        entry.custom?.kind === "shape" && entry.custom.height !== undefined
          ? entry.custom.height
          : baseLayer.naturalHeight;

      const live = dragOverride?.id === entry.id ? dragOverride : null;
      const effScale = live?.scale ?? scale;
      let x = live ? live.x : (entry.placement.x ?? baseLayer.naturalX);
      let y = live ? live.y : (entry.placement.y ?? baseLayer.naturalY);
      let width = live?.width ?? baseW * effScale;
      let height = live?.height ?? baseH * effScale;
      const safe = baseLayer.safeArea;
      if (safe) {
        const fit = Math.min(1, safe.width / width, safe.height / height);
        width *= fit;
        height *= fit;
        x = clamp(x, safe.x, safe.x + safe.width - width);
        y = clamp(y, safe.y, safe.y + safe.height - height);
      }
      const opacity = entry.placement.opacity ?? 1;

      items.push({
        layer: {
          ...baseLayer,
          name: entry.name || baseLayer.name,
          x,
          y,
          width,
          height,
        },
        opacity,
        locked: entry.locked,
        custom: entry.custom,
        name: entry.name,
      });
    }

    // Preserve any extra non-builtin, non-custom layers returned by backend (e.g. plugin layers).
    const objects = effectiveSettings.canvas?.objects ?? {};
    const customIds = new Set((effectiveSettings.canvas?.elements ?? []).map((el) => el.id));
    for (const baseLayer of canvas.layers) {
      if (consumed.has(baseLayer.id)) continue;
      if (isBuiltinLayerId(baseLayer.id) || customIds.has(baseLayer.id)) continue;
      const placement = objects[baseLayer.id];
      if (placement?.hidden) continue;
      const scale = placement?.scale ?? 1;
      items.push({
        layer: {
          ...baseLayer,
          x: placement?.x ?? baseLayer.naturalX,
          y: placement?.y ?? baseLayer.naturalY,
          width: baseLayer.naturalWidth * scale,
          height: baseLayer.naturalHeight * scale,
        },
        opacity: placement?.opacity ?? 1,
        locked: baseLayer.id === "status-frame" || Boolean(placement?.locked),
        name:
          baseLayer.id === "status-frame" ? t("Release frame") : (baseLayer.name ?? baseLayer.id),
      });
    }

    return items;
  }, [canvas, effectiveSettings, dragOverride, locale]);

  const measuredForPanels = useMemo(() => {
    const visible = liveItems.map((item) => item.layer);
    if (!canvas) return visible;
    const seen = new Set(visible.map((layer) => layer.id));
    const extras = canvas.layers.filter((layer) => !seen.has(layer.id));
    return extras.length ? [...visible, ...extras] : visible;
  }, [liveItems, canvas]);

  useEffect(() => {
    if (dragOverride) return;
    onLayersMeasuredRef.current?.(measuredForPanels, canvas?.ageStylePreviews);
  }, [measuredForPanels, dragOverride, canvas?.ageStylePreviews]);

  const canvasW = canvas?.width || 500;
  const canvasH = canvas?.height || 750;
  const borderWidth = canvas?.border?.width ?? 0;
  const framedW = canvasW + 2 * borderWidth;
  const framedH = canvasH + 2 * borderWidth;
  const stageWidth = Math.max(120, Math.floor(fitWidth * zoom));
  const stageHeight = Math.floor(stageWidth * (framedH / framedW));
  const screenUnit = framedW / stageWidth;
  const screenBorder = borderWidth / screenUnit;
  const touch = stageWidth < 360;

  const selectedItem = useMemo(
    () => (selectedId ? liveItems.find((item) => item.layer.id === selectedId) : undefined),
    [liveItems, selectedId],
  );

  const hoverItem = useMemo(
    () =>
      hoverId && hoverId !== selectedId && hoverId !== "vignette"
        ? liveItems.find((item) => item.layer.id === hoverId)
        : undefined,
    [liveItems, hoverId, selectedId],
  );

  const selectionBox = useMemo<StudioSelectionBox | undefined>(() => {
    if (!selectedItem) return undefined;
    const { x, y, width, height } = selectedItem.layer;
    return {
      x: x * canvasW,
      y: y * canvasH,
      w: width * canvasW,
      h: height * canvasH,
    };
  }, [selectedItem, canvasW, canvasH]);

  const hoverBox = useMemo<StudioSelectionBox | undefined>(() => {
    if (!hoverItem) return undefined;
    const { x, y, width, height } = hoverItem.layer;
    return {
      x: x * canvasW,
      y: y * canvasH,
      w: width * canvasW,
      h: height * canvasH,
    };
  }, [hoverItem, canvasW, canvasH]);

  const normalizedPoint = useCallback((clientX: number, clientY: number) => {
    const rect = stageRef.current?.getBoundingClientRect();
    if (!rect || rect.width <= 0 || rect.height <= 0) return { nx: 0, ny: 0 };
    return {
      nx: (clientX - rect.left) / rect.width,
      ny: (clientY - rect.top) / rect.height,
    };
  }, []);

  const hitTest = useCallback(
    (nx: number, ny: number, includeVignette: boolean): LiveLayerItem | undefined => {
      for (let i = liveItems.length - 1; i >= 0; i--) {
        const item = liveItems[i]!;
        if (item.layer.id === "vignette") continue;
        const { x, y, width, height } = item.layer;
        if (nx >= x && nx <= x + width && ny >= y && ny <= y + height) {
          return item;
        }
      }
      if (!includeVignette) return undefined;
      for (let i = liveItems.length - 1; i >= 0; i--) {
        const item = liveItems[i]!;
        if (item.layer.id !== "vignette") continue;
        const { x, y, width, height } = item.layer;
        if (nx >= x && nx <= x + width && ny >= y && ny <= y + height) {
          return item;
        }
      }
      return undefined;
    },
    [liveItems],
  );

  const endGesture = useCallback(() => {
    const g = gestureRef.current;
    if (!g) return;
    gestureRef.current = null;
    setGuides({});
    updateLiveTransform(null);
    if (g.moved) {
      if (g.pendingNext) {
        onChange(g.pendingNext);
      }
      onEndGesture?.();
    }
  }, [onChange, onEndGesture, updateLiveTransform]);

  const commitInlineText = useCallback(() => {
    if (!editingId) return;
    const trimmed = editingDraft.trim();
    const currentText = (
      settings.canvas?.elements?.find((el) => el.id === editingId)?.text ?? ""
    ).trim();
    if (trimmed && trimmed !== currentText) {
      onChange(updateCustomElement(settings, editingId, { text: trimmed }));
    }
    setEditingId(null);
  }, [editingId, editingDraft, onChange, settings]);

  const handleStagePointerDown = (e: ReactPointerEvent<HTMLDivElement>) => {
    if (e.button !== 0) return;
    if (isEditableElement(e.target)) return;

    e.stopPropagation();
    stageRef.current?.focus({ preventScroll: true });

    const { nx, ny } = normalizedPoint(e.clientX, e.clientY);
    const targetEl =
      e.target instanceof Element
        ? e.target
        : e.target instanceof Node
          ? e.target.parentElement
          : null;
    const mode = targetEl?.closest("[data-mode]")?.getAttribute("data-mode");

    // 1. Resize handle on selected layer.
    if (mode?.startsWith("resize:") && selectedItem && !disabled && !selectedItem.locked) {
      const side = mode.slice(7) as ResizeSide;
      const custom = selectedItem.custom;
      const placementScale =
        custom?.scale ?? settings.canvas?.objects?.[selectedItem.layer.id]?.scale ?? 1;
      const resizeSiblings: SiblingSnapTarget[] = liveItems
        .filter((item) => item.layer.id !== selectedItem.layer.id && item.layer.id !== "vignette")
        .map((item) => ({
          name: item.name,
          rect: {
            x: item.layer.x,
            y: item.layer.y,
            w: item.layer.width,
            h: item.layer.height,
          },
        }));
      gestureRef.current = {
        kind: "resize",
        side,
        id: selectedItem.layer.id,
        startClientX: e.clientX,
        startClientY: e.clientY,
        startNx: nx,
        startNy: ny,
        moved: false,
        initialX: selectedItem.layer.x,
        initialY: selectedItem.layer.y,
        width: selectedItem.layer.width,
        height: selectedItem.layer.height,
        naturalWidth:
          custom?.kind === "shape" && custom.width !== undefined
            ? custom.width
            : selectedItem.layer.naturalWidth,
        naturalHeight:
          custom?.kind === "shape" && custom.height !== undefined
            ? custom.height
            : selectedItem.layer.naturalHeight,
        initialScale: placementScale,
        custom,
        initialSettings: settings,
        otherRects: resizeSiblings.map((s) => s.rect),
        siblings: resizeSiblings,
      };
      e.currentTarget.setPointerCapture(e.pointerId);
      return;
    }

    // 2. Hit-test topmost non-vignette layer first; fall back to vignette only when nothing is selected.
    const directHit = hitTest(nx, ny, false);
    const hit = directHit ?? (selectedId ? undefined : hitTest(nx, ny, true));

    if (!hit) {
      if (selectedId !== null) onSelect(null);
      return;
    }

    const wasSelected = selectedId === hit.layer.id;
    if (!wasSelected) {
      onSelect(hit.layer.id);
    }

    // Avoid accidentally dragging a full-bleed vignette on its first selection click.
    const isFullVignette =
      hit.layer.id === "vignette" && hit.layer.width >= 0.99 && hit.layer.height >= 0.99;
    if (disabled || hit.locked || (isFullVignette && !wasSelected)) {
      return;
    }

    const siblings: SiblingSnapTarget[] = liveItems
      .filter((item) => item.layer.id !== hit.layer.id && item.layer.id !== "vignette")
      .map((item) => ({
        name: item.name,
        rect: {
          x: item.layer.x,
          y: item.layer.y,
          w: item.layer.width,
          h: item.layer.height,
        },
      }));
    const otherRects: StudioRect[] = siblings.map((s) => s.rect);

    gestureRef.current = {
      kind: "move",
      id: hit.layer.id,
      startClientX: e.clientX,
      startClientY: e.clientY,
      startNx: nx,
      startNy: ny,
      moved: false,
      initialX: hit.layer.x,
      initialY: hit.layer.y,
      width: hit.layer.width,
      height: hit.layer.height,
      initialSettings: settings,
      otherRects,
      siblings,
    };
    e.currentTarget.setPointerCapture(e.pointerId);
  };

  const handleStagePointerMove = (e: ReactPointerEvent<HTMLDivElement>) => {
    const { nx, ny } = normalizedPoint(e.clientX, e.clientY);
    const g = gestureRef.current;

    if (!g) {
      const hovered = hitTest(nx, ny, false);
      setHoverId(hovered ? hovered.layer.id : null);
      return;
    }

    let dnx = nx - g.startNx;
    let dny = ny - g.startNy;

    if (g.kind === "move") {
      if (!g.moved) {
        const dist = Math.hypot(e.clientX - g.startClientX, e.clientY - g.startClientY);
        if (dist < MOVE_DRAG_THRESHOLD_PX) return;
        g.moved = true;
        onBeginGesture?.();
      }

      if (e.shiftKey) {
        if (Math.abs(dnx) >= Math.abs(dny)) dny = 0;
        else dnx = 0;
      }

      const rawX = g.initialX + dnx;
      const rawY = g.initialY + dny;

      const snapped = computeSnap(
        { x: rawX, y: rawY, w: g.width, h: g.height },
        {
          width: 1,
          height: 1,
          threshold: 0.018,
          safeInset: 0.04,
          others: g.otherRects,
          enabled: !e.altKey,
        },
      );

      const nextGuides: StudioSnapGuides = {};
      if (snapped.guides.x !== undefined) {
        const desc = describeGuide(snapped.guides.x, "x", g.siblings);
        nextGuides.x = snapped.guides.x * canvasW;
        nextGuides.xLabel = desc.label;
        nextGuides.xKind = desc.kind;
      }
      if (snapped.guides.y !== undefined) {
        const desc = describeGuide(snapped.guides.y, "y", g.siblings);
        nextGuides.y = snapped.guides.y * canvasH;
        nextGuides.yLabel = desc.label;
        nextGuides.yKind = desc.kind;
      }
      setGuides(nextGuides);

      const x = round4(clamp(snapped.x, -0.1, 0.98));
      const y = round4(clamp(snapped.y, -0.1, 0.98));
      const unchanged = Math.abs(x - g.initialX) < 0.0001 && Math.abs(y - g.initialY) < 0.0001;
      g.pendingNext = unchanged
        ? undefined
        : updateObjectPlacement(g.initialSettings, g.id, { x, y });
      updateLiveTransform({ id: g.id, x, y });
      return;
    }

    // Resize gesture
    if (!g.moved) {
      const dist = Math.hypot(e.clientX - g.startClientX, e.clientY - g.startClientY);
      if (dist < RESIZE_DRAG_THRESHOLD_PX) return;
      g.moved = true;
      onBeginGesture?.();
    }
    const { side } = g;
    if (g.custom?.kind === "shape") {
      const minW = 0.04;
      const minH = 0.008;
      let left = g.initialX;
      let right = g.initialX + g.width;
      let top = g.initialY;
      let bottom = g.initialY + g.height;

      if (side.includes("e")) right = Math.max(left + minW, right + dnx);
      if (side.includes("w")) left = Math.min(right - minW, left + dnx);
      if (side.includes("s")) bottom = Math.max(top + minH, bottom + dny);
      if (side.includes("n")) top = Math.min(bottom - minH, top + dny);

      let nextW = clamp(right - left, minW, 1);
      let nextH = clamp(bottom - top, minH, 1);

      if (e.shiftKey && side.length === 2) {
        const aspect = g.width / Math.max(0.008, g.height);
        if (Math.abs(dnx) >= Math.abs(dny)) {
          nextH = clamp(nextW / aspect, minH, 1);
          if (side.includes("n")) top = bottom - nextH;
        } else {
          nextW = clamp(nextH * aspect, minW, 1);
          if (side.includes("w")) left = right - nextW;
        }
      } else {
        if (side.includes("w")) left = right - nextW;
        if (side.includes("n")) top = bottom - nextH;
      }

      const fx = round4(clamp(left, -0.1, 0.98));
      const fy = round4(clamp(top, -0.1, 0.98));
      const fw = round4(nextW);
      const fh = round4(nextH);
      const unchanged =
        Math.abs(fx - g.initialX) < 0.0001 &&
        Math.abs(fy - g.initialY) < 0.0001 &&
        Math.abs(fw - g.width) < 0.0001 &&
        Math.abs(fh - g.height) < 0.0001;
      g.pendingNext = unchanged
        ? undefined
        : updateCustomElement(g.initialSettings, g.id, {
            x: fx,
            y: fy,
            width: fw,
            height: fh,
            scale: 1,
          });
      updateLiveTransform({ id: g.id, x: fx, y: fy, width: fw, height: fh, scale: 1 });
      return;
    }

    // Uniform scale for builtin and custom text layers with opposite-corner anchoring
    const sx = side.includes("e")
      ? (g.width + dnx) / Math.max(0.01, g.width)
      : side.includes("w")
        ? (g.width - dnx) / Math.max(0.01, g.width)
        : null;
    const sy = side.includes("s")
      ? (g.height + dny) / Math.max(0.01, g.height)
      : side.includes("n")
        ? (g.height - dny) / Math.max(0.01, g.height)
        : null;

    let ratio = 1;
    if (sx !== null && sy !== null) {
      ratio = Math.abs(sx - 1) >= Math.abs(sy - 1) ? sx : sy;
    } else if (sx !== null) {
      ratio = sx;
    } else if (sy !== null) {
      ratio = sy;
    }

    const nextScale = round4(clamp(g.initialScale * ratio, 0.3, 3.0));
    const newW = g.naturalWidth * nextScale;
    const newH = g.naturalHeight * nextScale;

    let nextX = g.initialX;
    if (side.includes("w")) {
      nextX = g.initialX + g.width - newW;
    } else if (side === "n" || side === "s") {
      nextX = g.initialX + (g.width - newW) / 2;
    }

    let nextY = g.initialY;
    if (side.includes("n")) {
      nextY = g.initialY + g.height - newH;
    } else if (side === "e" || side === "w") {
      nextY = g.initialY + (g.height - newH) / 2;
    }

    const fx = round4(clamp(nextX, -0.1, 0.98));
    const fy = round4(clamp(nextY, -0.1, 0.98));
    const unchanged =
      Math.abs(fx - g.initialX) < 0.0001 &&
      Math.abs(fy - g.initialY) < 0.0001 &&
      Math.abs(nextScale - g.initialScale) < 0.0001;
    g.pendingNext = unchanged
      ? undefined
      : updateObjectPlacement(g.initialSettings, g.id, {
          scale: nextScale,
          x: fx,
          y: fy,
        });
    updateLiveTransform({ id: g.id, x: fx, y: fy, scale: nextScale });
  };

  const handleStageDoubleClick = (e: React.MouseEvent<HTMLDivElement>) => {
    if (disabled) return;
    const { nx, ny } = normalizedPoint(e.clientX, e.clientY);
    const hit = hitTest(nx, ny, false);
    if (!hit || hit.locked || hit.custom?.kind !== "text") return;
    onSelect(hit.layer.id);
    setEditingId(hit.layer.id);
    setEditingDraft(hit.custom.text ?? "");
  };

  const handleViewportWheel = (e: ReactWheelEvent<HTMLDivElement>) => {
    if (!onZoomChange || (!e.ctrlKey && !e.metaKey)) return;
    e.preventDefault();
    const factor = e.deltaY < 0 ? 1.08 : 1 / 1.08;
    const nextZoom = Math.round(clamp(zoom * factor, 0.5, 2.0) * 100) / 100;
    onZoomChange(nextZoom);
  };

  // Global keyboard shortcuts for selected poster elements when not typing in an input.
  useEffect(() => {
    const onKeyDown = (e: KeyboardEvent) => {
      if (editingId) return;
      if (isEditableElement(e.target) || isEditableElement(document.activeElement)) return;
      if (!selectedId) return;

      if (e.key === "Escape") {
        e.preventDefault();
        onSelect(null);
        return;
      }

      if (disabled) return;
      const item = liveItems.find((entry) => entry.layer.id === selectedId);
      if (!item) return;

      const cmd = e.metaKey || e.ctrlKey;
      if (cmd && e.key.toLowerCase() === "d") {
        if (!item.custom) return;
        e.preventDefault();
        const { next, duplicatedId } = duplicatePosterElement(settings, selectedId);
        if (duplicatedId) {
          onChange(next);
          onSelect(duplicatedId);
        }
        return;
      }

      if (e.key === "Delete" || e.key === "Backspace") {
        if (item.locked) return;
        e.preventDefault();
        onChange(removePosterElement(settings, selectedId));
        onSelect(null);
        return;
      }

      if (
        e.key === "ArrowLeft" ||
        e.key === "ArrowRight" ||
        e.key === "ArrowUp" ||
        e.key === "ArrowDown"
      ) {
        if (item.locked) return;
        e.preventDefault();
        const step = e.shiftKey ? 0.02 : 0.005;
        const dx = e.key === "ArrowLeft" ? -step : e.key === "ArrowRight" ? step : 0;
        const dy = e.key === "ArrowUp" ? -step : e.key === "ArrowDown" ? step : 0;
        const x = round4(clamp(item.layer.x + dx, -0.1, 0.98));
        const y = round4(clamp(item.layer.y + dy, -0.1, 0.98));
        onChange(updateObjectPlacement(settings, selectedId, { x, y }));
      }
    };

    window.addEventListener("keydown", onKeyDown);
    return () => window.removeEventListener("keydown", onKeyDown);
  }, [disabled, editingId, liveItems, onChange, onSelect, selectedId, settings]);

  const handleInlineInputKeyDown = (e: ReactKeyboardEvent<HTMLInputElement>) => {
    if (e.key === "Enter") {
      e.preventDefault();
      commitInlineText();
    } else if (e.key === "Escape") {
      e.preventDefault();
      setEditingId(null);
    }
  };

  const editingItem = useMemo(
    () => (editingId ? liveItems.find((item) => item.layer.id === editingId) : undefined),
    [editingId, liveItems],
  );

  const credit = canvas?.mediuxAttribution;
  const creatorLink =
    credit?.creatorURL?.startsWith("https://api.mediux.io/") ||
    credit?.creatorURL?.startsWith("https://mediux.io/")
      ? credit.creatorURL
      : undefined;

  return (
    <div
      className="relative flex h-full min-h-0 w-full flex-1 flex-col overflow-hidden"
      onWheel={handleViewportWheel}
      onPointerDown={(e) => {
        if (stageRef.current && !stageRef.current.contains(e.target as Node)) {
          if (selectedId !== null) onSelect(null);
        }
      }}
    >
      {canvas && previewPending ? (
        <div
          role="status"
          className="pointer-events-none absolute top-3 right-3 z-10 rounded-md border border-border bg-surface px-2.5 py-1.5 text-xs text-fg shadow-sm"
        >
          {t("Loading poster…")}
        </div>
      ) : canvas && error ? (
        <div className="absolute top-3 right-3 z-10 max-w-xs">
          <ErrorPanel error={error} onRetry={retryPreview} />
        </div>
      ) : null}
      <StudioViewport
        aspectRatio={framedW / framedH}
        fit
        zoom={zoom}
        minWidth={120}
        className="app-scroll relative flex h-full min-h-0 flex-1 overflow-auto p-4"
        onFitWidth={setFitWidth}
      >
        {!canvas && previewPending ? (
          <div className="flex flex-col items-center justify-center gap-2 text-fg-muted">
            <Spinner size={24} label={t("Loading poster preview")} />
            <span className="text-xs">{t("Loading poster…")}</span>
          </div>
        ) : !canvas && error ? (
          <div className="max-w-sm">
            <ErrorPanel error={error} onRetry={retryPreview} />
          </div>
        ) : canvas ? (
          <div
            className="relative shrink-0 rounded-lg bg-black shadow-2xl ring-1 ring-white/10"
            style={{
              width: stageWidth,
              height: stageHeight,
              backgroundColor: canvas.border?.color,
            }}
          >
            <div
              ref={stageRef}
              tabIndex={0}
              role="application"
              aria-label={t("Poster editor canvas")}
              aria-busy={previewPending}
              className="absolute touch-none select-none outline-none focus-visible:ring-2 focus-visible:ring-primary"
              style={{
                inset: screenBorder,
                borderRadius: borderWidth === 0 ? "inherit" : undefined,
              }}
              onPointerDown={handleStagePointerDown}
              onPointerMove={handleStagePointerMove}
              onPointerUp={endGesture}
              onPointerCancel={endGesture}
              onPointerLeave={() => {
                if (!gestureRef.current) setHoverId(null);
              }}
              onDoubleClick={handleStageDoubleClick}
            >
              <div className="pointer-events-none absolute inset-0 overflow-hidden rounded-[inherit]">
                <img
                  src={canvas.base}
                  alt={title.title}
                  draggable={false}
                  className={`block h-full w-full select-none ${credit ? "object-contain" : "object-cover"}`}
                />
                {liveItems.map((item) => (
                  <img
                    key={item.layer.id}
                    src={item.layer.src}
                    alt=""
                    aria-hidden="true"
                    draggable={false}
                    className="pointer-events-none absolute select-none"
                    style={{
                      left: `${item.layer.x * 100}%`,
                      top: `${item.layer.y * 100}%`,
                      width: `${item.layer.width * 100}%`,
                      height: `${item.layer.height * 100}%`,
                      opacity: item.opacity,
                    }}
                  />
                ))}
              </div>

              <StudioSelectionOverlay
                width={canvasW}
                height={canvasH}
                screenUnit={screenUnit}
                touch={touch}
                safe={safeGuides}
                safeInsets={[0.04, 0.08]}
                hoverBox={hoverBox}
                selectionBox={selectionBox}
                guides={guides}
              />

              {selectedItem?.locked ? (
                <div
                  className="pointer-events-none absolute z-20 inline-flex items-center gap-1 rounded-full border border-white/15 bg-black/75 px-2 py-0.5 text-[10px] font-medium text-white shadow-md backdrop-blur-sm"
                  style={{
                    left: `${clamp(selectedItem.layer.x * 100, 2, 76)}%`,
                    top: `${clamp(selectedItem.layer.y * 100 - 5, 2, 92)}%`,
                  }}
                >
                  <Lock size={10} />
                  {t("Locked")}
                </div>
              ) : null}

              {editingItem ? (
                <div
                  className="absolute z-30"
                  style={{
                    left: `${clamp(editingItem.layer.x * 100, 2, 62)}%`,
                    top: `${clamp(editingItem.layer.y * 100, 2, 86)}%`,
                    width: `${clamp(Math.max(editingItem.layer.width, 0.36) * 100, 36, 94)}%`,
                  }}
                >
                  <Input
                    autoFocus
                    aria-label={t("Edit custom text")}
                    value={editingDraft}
                    className="h-8 border-primary bg-black/85 text-center text-xs font-semibold text-white shadow-lg backdrop-blur-md"
                    onChange={(e) => setEditingDraft(e.currentTarget.value)}
                    onBlur={commitInlineText}
                    onKeyDown={handleInlineInputKeyDown}
                  />
                </div>
              ) : null}
            </div>
          </div>
        ) : null}
      </StudioViewport>
      {credit?.creatorUsername ? (
        <p className="min-w-0 shrink-0 break-words px-4 pb-3 text-center text-xs text-fg-muted">
          <span>MediUX</span>
          {" · "}
          {creatorLink ? (
            <a
              className="text-fg underline"
              href={creatorLink}
              target="_blank"
              rel="noopener noreferrer"
            >
              {t("by {creator}", { creator: credit.creatorUsername })}
            </a>
          ) : (
            t("by {creator}", { creator: credit.creatorUsername })
          )}
        </p>
      ) : null}
    </div>
  );
}
