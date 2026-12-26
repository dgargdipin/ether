import { t } from "../../../i18n";
import {
  inferOverlaysEnabled,
  normalizeOverlays,
  type BuiltinLayerId,
  type CanvasDesign,
  type CanvasElement,
  type CanvasElementKind,
  type CanvasShapeKind,
  type ObjectPlacement,
  type Overlays,
  type QualityStyle,
  type RatingLayout,
  type RibbonShape,
} from "../model";

let studioIdCounter = 0;

/** Generate a collision-free studio element ID without relying on crypto.randomUUID(). */
export function makeStudioId(prefix: string): string {
  studioIdCounter += 1;
  const clean = prefix.replace(/[^a-z0-9_-]/gi, "").toLowerCase() || "el";
  return `${clean}-${Date.now().toString(36)}-${studioIdCounter.toString(36)}-${Math.random().toString(36).slice(2, 6)}`;
}

export type PosterLayerEntry = {
  id: string;
  kind: BuiltinLayerId | CanvasElementKind;
  name: string;
  hidden: boolean;
  locked: boolean;
  active: boolean;
  custom?: CanvasElement;
  placement: ObjectPlacement;
};

export const DEFAULT_LAYER_ORDER: readonly (BuiltinLayerId | CanvasElementKind)[] = [
  "landscape-shade",
  "vignette",
  "logo",
  "network",
  "credits",
  "shape",
  "marks",
  "age",
  "ribbon",
  "ratings",
  "text",
] as const;

const BUILTIN_IDS: readonly BuiltinLayerId[] = [
  "landscape-shade",
  "vignette",
  "logo",
  "network",
  "credits",
  "marks",
  "age",
  "ribbon",
  "ratings",
];

export function isBuiltinLayerId(id: string): id is BuiltinLayerId {
  return (BUILTIN_IDS as readonly string[]).includes(id);
}

function clamp(v: number, min: number, max: number): number {
  return Math.min(max, Math.max(min, v));
}

function builtinLayerName(id: BuiltinLayerId): string {
  switch (id) {
    case "landscape-shade":
      return t("Landscape shade");
    case "vignette":
      return t("Vignette");
    case "logo":
      return t("Clearlogo");
    case "credits":
      return t("Credits scene");
    case "network":
      return t("Network");
    case "ribbon":
      return t("Ribbon");
    case "marks":
      return t("Quality mark");
    case "age":
      return t("Age rating");
    case "ratings":
      return t("Ratings & details");
  }
}

function shapeLabel(shape: CanvasShapeKind | undefined): string {
  switch (shape) {
    case "line":
      return t("Divider line");
    case "rectangle":
      return t("Rectangle");
    case "rounded":
      return t("Rounded box");
    case "ellipse":
      return t("Ellipse");
    case "frame":
    default:
      return t("Frame");
  }
}

function isBuiltinActive(settings: Overlays, id: BuiltinLayerId): boolean {
  switch (id) {
    case "landscape-shade":
      return (
        settings.canvas?.landscapeLook?.shade === "black" ||
        settings.canvas?.landscapeLook?.shade === "colored"
      );
    case "vignette":
      return (
        settings.vignette === "dark" ||
        settings.vignette === "tinted" ||
        Boolean(settings.layers?.topShade) ||
        Boolean(settings.layers?.bottomShade)
      );
    case "logo":
      return settings.artworkMode === "textless";
    case "credits":
      return Boolean(settings.canvas?.objects?.credits);
    case "network":
      return Boolean(settings.canvas?.objects?.network);
    case "ribbon":
      return settings.status && settings.ribbonShape !== "off";
    case "marks":
      return settings.quality && settings.qualityStyle !== "off";
    case "age":
      return Boolean(settings.canvas?.objects?.age) && settings.ageRating;
    case "ratings":
      return (
        (settings.ratings ||
          settings.details ||
          (settings.ratingLayout === "info_strip" && settings.ageRating)) &&
        settings.ratingLayout !== "off"
      );
  }
}

function defaultRank(kind: BuiltinLayerId | CanvasElementKind): number {
  const idx = DEFAULT_LAYER_ORDER.indexOf(kind);
  return idx >= 0 ? idx : DEFAULT_LAYER_ORDER.length;
}

function cloneCanvas(canvas: CanvasDesign | undefined): CanvasDesign {
  const objects: Record<string, ObjectPlacement> = {};
  if (canvas?.objects) {
    for (const [k, v] of Object.entries(canvas.objects)) {
      if (v) objects[k] = { ...v };
    }
  }
  return {
    ...(canvas?.landscapeLook ? { landscapeLook: { ...canvas.landscapeLook } } : {}),
    ...(canvas?.creditsIcon !== undefined ? { creditsIcon: canvas.creditsIcon } : {}),
    ...(canvas?.creditsBackdrop !== undefined ? { creditsBackdrop: canvas.creditsBackdrop } : {}),
    ...(canvas?.networkColor !== undefined ? { networkColor: canvas.networkColor } : {}),
    ...(canvas?.networkBackdrop !== undefined ? { networkBackdrop: canvas.networkBackdrop } : {}),
    ...(canvas?.text !== undefined ? { text: canvas.text } : {}),
    ...(canvas?.shape !== undefined ? { shape: canvas.shape } : {}),
    objects,
    elements: (canvas?.elements ?? []).map((el) => ({ ...el })),
    order: [...(canvas?.order ?? [])],
  };
}

function compactCanvas(canvas: CanvasDesign): CanvasDesign | undefined {
  const objects = canvas.objects ?? {};
  const elements = canvas.elements ?? [];
  const order = canvas.order ?? [];
  const hasObjects = Object.keys(objects).length > 0;
  const hasElements = elements.length > 0;
  const hasOrder = order.length > 0;
  if (
    !hasObjects &&
    !hasElements &&
    !hasOrder &&
    !canvas.text &&
    !canvas.shape &&
    !canvas.landscapeLook
  ) {
    return undefined;
  }
  const out: CanvasDesign = {};
  if (canvas.landscapeLook) out.landscapeLook = canvas.landscapeLook;
  if (hasObjects) out.objects = objects;
  if (hasElements) out.elements = elements;
  if (hasOrder) out.order = order;
  if (canvas.creditsIcon !== undefined) out.creditsIcon = canvas.creditsIcon;
  if (canvas.creditsBackdrop !== undefined) out.creditsBackdrop = canvas.creditsBackdrop;
  if (canvas.networkColor !== undefined) out.networkColor = canvas.networkColor;
  if (canvas.networkBackdrop !== undefined) out.networkBackdrop = canvas.networkBackdrop;
  if (canvas.text !== undefined) out.text = canvas.text;
  if (canvas.shape !== undefined) out.shape = canvas.shape;
  return out;
}

function elementPlacement(el: CanvasElement): ObjectPlacement {
  const placement: ObjectPlacement = {};
  if (el.x !== undefined) placement.x = el.x;
  if (el.y !== undefined) placement.y = el.y;
  if (el.scale !== undefined) placement.scale = el.scale;
  if (el.opacity !== undefined) placement.opacity = el.opacity;
  if (el.hidden !== undefined) placement.hidden = el.hidden;
  if (el.locked !== undefined) placement.locked = el.locked;
  return placement;
}

/**
 * Returns all currently active layers on the poster in bottom-to-top paint order
 * (so a layer panel can reverse it to display top-to-bottom).
 */
export function listPosterLayers(settings: Overlays): PosterLayerEntry[] {
  const objects = settings.canvas?.objects ?? {};
  const entries = new Map<string, PosterLayerEntry>();

  for (const id of BUILTIN_IDS) {
    if (!isBuiltinActive(settings, id)) continue;
    const placement = objects[id] ? { ...objects[id] } : {};
    entries.set(id, {
      id,
      kind: id,
      name: builtinLayerName(id),
      hidden: Boolean(placement.hidden),
      locked: Boolean(placement.locked),
      active: true,
      placement,
    });
  }

  for (const el of settings.canvas?.elements ?? []) {
    if (!el?.id) continue;
    const name =
      el.name?.trim() || (el.kind === "text" ? el.text?.trim() || t("Text") : shapeLabel(el.shape));
    entries.set(el.id, {
      id: el.id,
      kind: el.kind,
      name,
      hidden: Boolean(el.hidden),
      locked: Boolean(el.locked),
      active: true,
      custom: { ...el },
      placement: elementPlacement(el),
    });
  }

  const explicitOrder = settings.canvas?.order ?? [];
  const ordered: PosterLayerEntry[] = [];
  const placed = new Set<string>();

  if (explicitOrder.length > 0) {
    for (const id of explicitOrder) {
      const entry = entries.get(id);
      if (entry && !placed.has(id)) {
        ordered.push(entry);
        placed.add(id);
      }
    }
    const missing = [...entries.values()]
      .filter((entry) => !placed.has(entry.id))
      .sort((a, b) => defaultRank(a.kind) - defaultRank(b.kind));
    const isShade = (entry: PosterLayerEntry) =>
      entry.id === "vignette" || entry.id === "landscape-shade";
    return [...missing.filter(isShade), ...ordered, ...missing.filter((entry) => !isShade(entry))];
  }

  return [...entries.values()].sort((a, b) => defaultRank(a.kind) - defaultRank(b.kind));
}

function defaultShapeElement(shape: CanvasShapeKind, accent: string): CanvasElement {
  const id = makeStudioId("shape");
  const color = accent || "#d4a574";
  if (shape === "line") {
    return {
      id,
      kind: "shape",
      name: shapeLabel(shape),
      shape,
      color,
      strokeColor: color,
      strokeWidth: 3,
      width: 0.72,
      height: 0.016,
      x: 0.14,
      y: 0.78,
      scale: 1,
      opacity: 0.85,
    };
  }
  if (shape === "frame") {
    return {
      id,
      kind: "shape",
      name: shapeLabel(shape),
      shape,
      color,
      strokeColor: color,
      strokeWidth: 3,
      width: 0.92,
      height: 0.94,
      x: 0.04,
      y: 0.03,
      scale: 1,
      opacity: 0.85,
    };
  }
  return {
    id,
    kind: "shape",
    name: shapeLabel(shape),
    shape,
    color,
    strokeColor: color,
    strokeWidth: 2,
    width: 0.36,
    height: 0.16,
    x: 0.32,
    y: 0.42,
    scale: 1,
    opacity: 0.85,
  };
}

export function addPosterElement(
  settings: Overlays,
  kind: BuiltinLayerId | CanvasElementKind,
  opts?: {
    shape?: CanvasShapeKind;
    text?: string;
    ribbonShape?: RibbonShape;
    qualityStyle?: QualityStyle;
    ratingLayout?: RatingLayout;
  },
): { next: Overlays; addedId: string } {
  const canvas = cloneCanvas(settings.canvas);
  const objects = canvas.objects!;
  const elements = canvas.elements!;
  const order = canvas.order!;

  const patch: Partial<Overlays> = {};
  let addedId: string = kind;

  switch (kind) {
    case "credits": {
      objects.credits = { ...objects.credits, hidden: false };
      break;
    }
    case "network": {
      objects.network = { ...objects.network, hidden: false };
      break;
    }
    case "ribbon": {
      patch.status = true;
      patch.ribbonShape =
        opts?.ribbonShape ||
        (settings.ribbonShape && settings.ribbonShape !== "off" ? settings.ribbonShape : "sash");
      patch.ribbonFinish = settings.ribbonFinish || "filled";
      if (objects.ribbon?.hidden) {
        objects.ribbon = { ...objects.ribbon, hidden: false };
      }
      break;
    }
    case "marks": {
      patch.quality = true;
      patch.qualityStyle =
        opts?.qualityStyle ||
        (settings.qualityStyle && settings.qualityStyle !== "off"
          ? settings.qualityStyle
          : "icon_row");
      if (objects.marks?.hidden) {
        objects.marks = { ...objects.marks, hidden: false };
      }
      break;
    }
    case "age": {
      patch.ageRating = true;
      patch.ageStyle = settings.ageStyle || "shield";
      objects.age = { ...(objects.age ?? {}), scale: objects.age?.scale ?? 1, hidden: false };
      break;
    }
    case "ratings": {
      patch.ratings = true;
      patch.ratingLayout =
        opts?.ratingLayout ||
        (settings.ratingLayout && settings.ratingLayout !== "off"
          ? settings.ratingLayout
          : "frosted_bar");
      patch.ratingPalette = settings.ratingPalette || "tiered";
      if (objects.ratings?.hidden) {
        objects.ratings = { ...objects.ratings, hidden: false };
      }
      break;
    }
    case "logo": {
      patch.artworkMode = "textless";
      patch.logoSize = settings.logoSize || "medium";
      if (objects.logo?.hidden) {
        objects.logo = { ...objects.logo, hidden: false };
      }
      break;
    }
    case "vignette": {
      patch.vignette =
        settings.vignette === "dark" || settings.vignette === "tinted"
          ? settings.vignette
          : "tinted";
      if (objects.vignette?.hidden) {
        objects.vignette = { ...objects.vignette, hidden: false };
      }
      break;
    }
    case "text": {
      const el: CanvasElement = {
        id: makeStudioId("text"),
        kind: "text",
        name: t("Text"),
        text: opts?.text ?? t("DIRECTOR'S CUT"),
        fontSize: 1,
        align: "center",
        textBackdrop: "frosted",
        color: "#ffffff",
        x: 0.2,
        y: 0.44,
        scale: 1,
        opacity: 1,
      };
      elements.push(el);
      addedId = el.id;
      break;
    }
    case "shape": {
      const el = defaultShapeElement(opts?.shape || "frame", settings.accent || "#d4a574");
      elements.push(el);
      addedId = el.id;
      break;
    }
  }

  const baseOrder = order.length > 0 ? [...order] : listPosterLayers(settings).map((l) => l.id);
  const filteredOrder = baseOrder.filter((id) => id !== addedId);
  if (addedId === "vignette") {
    filteredOrder.unshift(addedId);
  } else {
    filteredOrder.push(addedId);
  }
  canvas.order = filteredOrder;

  const candidate = normalizeOverlays({
    ...settings,
    ...patch,
    canvas: compactCanvas(canvas),
  });
  candidate.enabled = inferOverlaysEnabled(candidate);
  return { next: candidate, addedId };
}

export function removePosterElement(settings: Overlays, id: string): Overlays {
  const canvas = cloneCanvas(settings.canvas);
  const objects = canvas.objects!;
  const elements = canvas.elements!;
  const patch: Partial<Overlays> = {};

  if (isBuiltinLayerId(id)) {
    switch (id) {
      case "credits":
        delete objects.credits;
        break;
      case "network":
        delete objects.network;
        break;
      case "ribbon":
        patch.status = false;
        patch.ribbonShape = "off";
        break;
      case "marks":
        patch.quality = false;
        patch.qualityStyle = "off";
        break;
      case "ratings":
        patch.ratings = false;
        patch.details = false;
        patch.ratingLayout = "off";
        break;
      case "age":
        delete objects.age;
        if (settings.qualityStyle === "age_only") {
          patch.quality = false;
          patch.qualityStyle = "off";
        }
        break;
      case "logo":
        patch.artworkMode = "original";
        break;
      case "landscape-shade":
        if (canvas.landscapeLook) canvas.landscapeLook.shade = "off";
        break;
      case "vignette":
        patch.vignette = "none";
        patch.layers = { ...settings.layers, topShade: undefined, bottomShade: undefined };
        break;
    }
    delete objects[id];
  } else {
    canvas.elements = elements.filter((el) => el.id !== id);
    delete objects[id];
  }

  canvas.order = (canvas.order ?? []).filter((entryId) => entryId !== id);

  const next = normalizeOverlays({
    ...settings,
    ...patch,
    canvas: compactCanvas(canvas),
  });
  next.enabled = inferOverlaysEnabled(next);
  return next;
}

export function duplicatePosterElement(
  settings: Overlays,
  id: string,
): { next: Overlays; duplicatedId?: string } {
  const canvas = cloneCanvas(settings.canvas);
  const elements = canvas.elements!;
  const index = elements.findIndex((el) => el.id === id);
  if (index < 0) return { next: settings };

  const source = elements[index]!;
  const copyId = makeStudioId(source.kind);
  const baseName =
    source.name?.trim() || (source.kind === "text" ? t("Text") : shapeLabel(source.shape));
  const copy: CanvasElement = {
    ...source,
    id: copyId,
    name: t("{name} copy", { name: baseName }),
    x: clamp((source.x ?? 0.2) + 0.03, 0, 0.92),
    y: clamp((source.y ?? 0.44) + 0.03, 0, 0.92),
    locked: false,
  };
  elements.splice(index + 1, 0, copy);

  const currentOrder =
    canvas.order && canvas.order.length > 0
      ? [...canvas.order]
      : listPosterLayers(settings).map((l) => l.id);
  const orderIdx = currentOrder.indexOf(id);
  if (orderIdx >= 0) {
    currentOrder.splice(orderIdx + 1, 0, copyId);
  } else {
    currentOrder.push(copyId);
  }
  canvas.order = currentOrder;

  const next = normalizeOverlays({
    ...settings,
    canvas: compactCanvas(canvas),
  });
  next.enabled = inferOverlaysEnabled(next);
  return { next, duplicatedId: copyId };
}

export function updateObjectPlacement(
  settings: Overlays,
  id: string,
  patch: Partial<ObjectPlacement>,
): Overlays {
  const canvas = cloneCanvas(settings.canvas);
  const elements = canvas.elements!;
  const customIdx = elements.findIndex((el) => el.id === id);

  if (customIdx >= 0) {
    const current = { ...elements[customIdx]! };
    const updated: CanvasElement = { ...current, ...patch };
    if (updated.opacity !== undefined) updated.opacity = clamp(updated.opacity, 0, 1);
    if (updated.scale !== undefined) updated.scale = clamp(updated.scale, 0.2, 4);
    elements[customIdx] = updated;
  } else {
    const objects = canvas.objects!;
    const merged: ObjectPlacement = { ...(objects[id] ?? {}), ...patch };
    if (merged.opacity !== undefined) merged.opacity = clamp(merged.opacity, 0, 1);
    if (merged.scale !== undefined) merged.scale = clamp(merged.scale, 0.2, 4);
    for (const key of Object.keys(merged) as (keyof ObjectPlacement)[]) {
      if (merged[key] === undefined) {
        delete merged[key];
      }
    }
    if (Object.keys(merged).length === 0 && id !== "age" && id !== "network" && id !== "credits") {
      delete objects[id];
    } else {
      objects[id] = merged;
    }
  }

  const next = normalizeOverlays({
    ...settings,
    canvas: compactCanvas(canvas),
  });
  next.enabled = inferOverlaysEnabled(next);
  return next;
}

export function updateCustomElement(
  settings: Overlays,
  id: string,
  patch: Partial<CanvasElement>,
): Overlays {
  const canvas = cloneCanvas(settings.canvas);
  const elements = canvas.elements!;
  const idx = elements.findIndex((el) => el.id === id);
  if (idx < 0) return settings;

  const current = elements[idx]!;
  const updated: CanvasElement = {
    ...current,
    ...patch,
    id: current.id,
    kind: current.kind,
  };
  if (updated.opacity !== undefined) updated.opacity = clamp(updated.opacity, 0, 1);
  if (updated.scale !== undefined) updated.scale = clamp(updated.scale, 0.2, 4);
  if (updated.width !== undefined) updated.width = clamp(updated.width, 0.02, 1);
  if (updated.height !== undefined) updated.height = clamp(updated.height, 0.005, 1);
  elements[idx] = updated;

  const next = normalizeOverlays({
    ...settings,
    canvas: compactCanvas(canvas),
  });
  next.enabled = inferOverlaysEnabled(next);
  return next;
}

export function reorderPosterLayers(settings: Overlays, nextOrderBottomToTop: string[]): Overlays {
  const canvas = cloneCanvas(settings.canvas);
  const seen = new Set<string>();
  const deduped: string[] = [];
  for (const id of nextOrderBottomToTop) {
    if (!id || seen.has(id)) continue;
    seen.add(id);
    deduped.push(id);
  }
  canvas.order = deduped;
  return normalizeOverlays({
    ...settings,
    canvas: compactCanvas(canvas),
  });
}

export function resetObjectPlacement(settings: Overlays, id: string): Overlays {
  const canvas = cloneCanvas(settings.canvas);
  const elements = canvas.elements!;
  const customIdx = elements.findIndex((el) => el.id === id);

  if (customIdx >= 0) {
    const current = elements[customIdx]!;
    if (current.kind === "text") {
      elements[customIdx] = { ...current, x: 0.2, y: 0.44, scale: 1 };
    } else {
      const defaults = defaultShapeElement(
        current.shape || "frame",
        current.color || settings.accent,
      );
      elements[customIdx] = {
        ...current,
        x: defaults.x,
        y: defaults.y,
        width: defaults.width,
        height: defaults.height,
        scale: 1,
      };
    }
  } else {
    const objects = canvas.objects!;
    const existing = objects[id];
    if (existing) {
      const cleaned: ObjectPlacement = { ...existing };
      delete cleaned.x;
      delete cleaned.y;
      delete cleaned.scale;
      if (
        Object.keys(cleaned).length === 0 &&
        id !== "age" &&
        id !== "network" &&
        id !== "credits"
      ) {
        delete objects[id];
      } else {
        objects[id] = cleaned;
      }
    }
  }

  return normalizeOverlays({
    ...settings,
    canvas: compactCanvas(canvas),
  });
}

export function clearAllOverlays(settings: Overlays): Overlays {
  return normalizeOverlays({
    ...settings,
    enabled: false,
    statusFrame: undefined,
    status: false,
    quality: false,
    ratings: false,
    details: false,
    localize: false,
    personalize: false,
    landscape: false,
    artworkMode: "original",
    vignette: "none",
    ratingLayout: "off",
    ribbonShape: "off",
    ribbonTrigger: "",
    ribbonContent: "",
    ribbonText: "",
    ribbonColor: "",
    qualityStyle: "off",
    ageStyle: "",
    canvas: { objects: {}, elements: [], order: [] },
    layers: undefined,
  });
}
