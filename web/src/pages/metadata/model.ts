import { localized, t } from "../../i18n";
import { normalizeDesignLayers, type DesignLayers } from "./designLayers";

export type ArtworkMode = "" | "original" | "textless" | "textless_only";
export type LogoSize = "" | "small" | "medium" | "large";
export type VignetteMode = "" | "none" | "dark" | "tinted";
export type RatingLayout =
  | ""
  | "pills"
  | "outlined_pills"
  | "frosted_bar"
  | "score_bar"
  | "minimalist"
  | "clean"
  | "info_strip"
  | "off";
export type RatingPalette = "" | "tiered" | "poster" | "accent";
export type RibbonShape =
  "" | "pill" | "notch" | "sash" | "banner" | "top_strip" | "bottom_strip" | "off";
export type RibbonFinish = "" | "frosted" | "filled";
export type RibbonTrigger =
  | ""
  | "automatic"
  | "new"
  | "leaving"
  | "top_rated"
  | "quality"
  | "collection"
  | "custom"
  | "status";
export type RibbonContent = "" | "text" | "network" | "network_and_label";
export type NetworkLogoColor = "original" | "white" | "black" | "auto";
export type QualityStyle =
  | ""
  | "pills"
  | "bookmark"
  | "edge_pill"
  | "quality_age"
  | "icon_row"
  | "media_badges"
  | "glass_stack"
  | "minimal_icons"
  | "age_only"
  | "off";
export type AgeStyle = "" | "shield" | "pill" | "minimal";

export type StatusFrame = {
  enabled: boolean;
  thickness: number;
  radius: number;
  shadow: boolean;
  banner: "top" | "bottom";
  coming?: string;
  expected?: string;
  waiting?: string;
  new?: string;
};

export const DEFAULT_STATUS_FRAME: StatusFrame = {
  enabled: true,
  thickness: 8,
  radius: 22,
  shadow: true,
  banner: "top",
};

export type BuiltinLayerId =
  | "landscape-shade"
  | "vignette"
  | "logo"
  | "network"
  | "credits"
  | "ribbon"
  | "marks"
  | "age"
  | "ratings";
export type CanvasElementKind = "text" | "shape";
export type CanvasShapeKind = "rectangle" | "rounded" | "ellipse" | "frame" | "line";
export type CanvasTextBackdrop = "" | "none" | "frosted" | "filled";

export type ObjectPlacement = {
  x?: number;
  y?: number;
  scale?: number;
  opacity?: number;
  hidden?: boolean;
  locked?: boolean;
};

export type CanvasElement = {
  id: string;
  kind: CanvasElementKind;
  name?: string;
  text?: string;
  fontSize?: number;
  align?: "left" | "center" | "right";
  textBackdrop?: CanvasTextBackdrop;
  shape?: CanvasShapeKind;
  color?: string;
  strokeColor?: string;
  strokeWidth?: number;
  width?: number;
  height?: number;
  x?: number;
  y?: number;
  scale?: number;
  opacity?: number;
  hidden?: boolean;
  locked?: boolean;
};

export type LandscapeLook = {
  shade?: "off" | "black" | "colored";
  shadeReach?: number;
  tintChroma?: number;
  badgeAnchor?: "top-left" | "top-right" | "bottom-left" | "bottom-right";
  badgeScale?: number;
  badgeLabelScale?: number;
  logoAnchor?: "left" | "center" | "right" | "top-left";
  logoWidth?: number;
  logoHeight?: number;
  detailsAlign?: "" | "left" | "center" | "right";
  detailsScale?: number;
};

export type CanvasDesign = {
  landscapeLook?: LandscapeLook;
  creditsIcon?: "film" | "star" | "clapper" | "popcorn" | "sparkles" | "ticket" | "text";
  creditsBackdrop?: CanvasTextBackdrop;
  networkColor?: NetworkLogoColor;
  networkBackdrop?: CanvasTextBackdrop;
  objects?: Record<string, ObjectPlacement>;
  elements?: CanvasElement[];
  order?: string[];
  text?: string;
  shape?: string;
};

export type CanvasLayer = {
  id: string;
  kind: BuiltinLayerId | CanvasElementKind;
  name?: string;
  src: string;
  x: number;
  y: number;
  width: number;
  height: number;
  naturalX: number;
  naturalY: number;
  naturalWidth: number;
  naturalHeight: number;
  safeArea?: { x: number; y: number; width: number; height: number };
  sample?: boolean;
  ageShieldFallback?: boolean;
};

export type AgeStyleCard = "official" | Exclude<AgeStyle, ""> | "number" | "check";
export type AgeStylePreviews = Partial<Record<AgeStyleCard, string>>;

export type CanvasPreviewResponse = {
  ageStylePreviews?: AgeStylePreviews;
  mediuxAttribution?: {
    creatorUsername: string;
    creatorURL?: string;
  };
  border?: { width: number; color: string };
  base: string;
  width: number;
  height: number;
  tint?: string;
  posterAccent?: string;
  layers: CanvasLayer[];
};

export type StyleOverride = {
  creditsLocal?: boolean;
  statusFrame?: StatusFrame;
  enabled?: boolean;
  status?: boolean;
  quality?: boolean;
  ratings?: boolean;
  details?: boolean;
  episodeBadges?: boolean;
  landscape?: boolean;
  ageRating?: boolean;
  ageRatingFormat?: Overlays["ageRatingFormat"];
  style?: Overlays["style"];
  position?: Overlays["position"];
  size?: Overlays["size"];
  accent?: string;
  ratingStyle?: Overlays["ratingStyle"];
  ratingSources?: string[] | null;
  artworkMode?: ArtworkMode;
  logoSize?: LogoSize;
  vignette?: VignetteMode;
  ratingSourceFormat?: Overlays["ratingSourceFormat"];
  ratingLayout?: RatingLayout;
  ratingPalette?: RatingPalette;
  ribbonShape?: RibbonShape;
  ribbonFinish?: RibbonFinish;
  ribbonTrigger?: RibbonTrigger;
  ribbonContent?: RibbonContent;
  ribbonText?: string;
  ribbonColor?: string;
  qualityStyle?: QualityStyle;
  ageStyle?: AgeStyle;
  hideDenominator?: boolean;
  hideDot?: boolean;
  canvas?: CanvasDesign;
  layers?: DesignLayers;
};

export type StyleRule = {
  id: string;
  name?: string;
  library?: string;
  client?: string;
  preset?: string;
  override?: StyleOverride;
};

export type StudioPreset = {
  id: string;
  name: string;
  description: string;
  override: StyleOverride;
};

export type OverlayCacheStats = {
  memoryHits: number;
  diskHits: number;
  renders: number;
  coalesced: number;
  memoryEvictions: number;
  diskEvictions: number;
  diskErrors: number;
  memoryBytes: number;
  diskBytes: number;
  memoryLimitBytes?: number;
  diskLimitBytes?: number;
  memoryEntries: number;
  diskEntries: number;
  inFlight: number;
};

export type Overlays = {
  creditsLocal?: boolean;
  statusFrame?: StatusFrame;
  enabled: boolean;
  episodeBadges: boolean;
  status: boolean;
  quality: boolean;
  ratings: boolean;
  ratingStyle: "sources" | "combined";
  ratingSources: string[] | null;
  details: boolean;
  personalize: boolean;
  localize: boolean;
  style: "glass" | "solid" | "minimal";
  position: "bottom" | "top";
  accent: string;
  size: "small" | "medium" | "large" | "extra-large";
  hideDenominator: boolean;
  hideDot: boolean;
  disabledBadgeSets: string[];
  artworkMode: ArtworkMode;
  logoSize: LogoSize;
  vignette: VignetteMode;
  ratingSourceFormat?: "icon" | "text";
  ratingLayout: RatingLayout;
  ratingPalette: RatingPalette;
  ribbonShape: RibbonShape;
  ribbonFinish: RibbonFinish;
  ribbonTrigger: RibbonTrigger;
  ribbonContent?: RibbonContent;
  ribbonText: string;
  ribbonColor: string;
  qualityStyle: QualityStyle;
  ageStyle: AgeStyle;
  landscape: boolean;
  ageRating: boolean;
  ageRatingFormat?: "badge" | "text" | "number" | "check";
  canvas?: CanvasDesign;
  /** Exact geometry and typography for builtin layers; absent keeps the automatic look. */
  layers?: DesignLayers;
  rules: StyleRule[];
  customPresets?: StudioPreset[];
};

function normalizeCanvas(canvas: CanvasDesign | undefined): CanvasDesign | undefined {
  if (!canvas) return undefined;
  const objects: Record<string, ObjectPlacement> = {};
  if (canvas.objects && typeof canvas.objects === "object") {
    for (const [k, v] of Object.entries(canvas.objects)) {
      if (v && typeof v === "object") objects[k] = { ...v };
    }
  }
  const elements = Array.isArray(canvas.elements)
    ? canvas.elements.map((el) => ({ ...el }))
    : undefined;
  const order = Array.isArray(canvas.order) ? [...canvas.order] : undefined;
  const out: CanvasDesign = {};
  if (canvas.landscapeLook) out.landscapeLook = { ...canvas.landscapeLook };
  if (Object.keys(objects).length > 0 || canvas.objects) out.objects = objects;
  if (elements) out.elements = elements;
  if (order) out.order = order;
  if (canvas.creditsIcon !== undefined) out.creditsIcon = canvas.creditsIcon;
  if (canvas.creditsBackdrop !== undefined) out.creditsBackdrop = canvas.creditsBackdrop;
  if (canvas.networkColor !== undefined) out.networkColor = canvas.networkColor;
  if (canvas.networkBackdrop !== undefined) out.networkBackdrop = canvas.networkBackdrop;
  if (canvas.text !== undefined) out.text = canvas.text;
  if (canvas.shape !== undefined) out.shape = canvas.shape;
  return out;
}

function normalizeAgeAppearance<T extends Pick<StyleOverride, "ageRatingFormat" | "ageStyle">>(
  settings: T,
): T {
  const { ageRatingFormat, ageStyle } = settings;
  if (ageRatingFormat === "badge" || ageRatingFormat === "number" || ageRatingFormat === "check") {
    return { ...settings, ageStyle: undefined };
  }
  if (ageRatingFormat === "text" && !ageStyle) return { ...settings, ageStyle: "shield" };
  if (!ageRatingFormat && ageStyle) return { ...settings, ageRatingFormat: "text" };
  return settings;
}

export const normalizeOverlays = (s: Partial<Overlays>): Overlays => {
  const age = normalizeAgeAppearance(s);
  const normalized: Overlays = {
    enabled: false,
    status: false,
    quality: false,
    ratings: false,
    details: false,
    personalize: false,
    localize: false,
    hideDenominator: false,
    hideDot: false,
    landscape: false,
    ...s,
    episodeBadges: s.episodeBadges ?? true,
    ageRating: s.ageRating ?? true,
    ratingSources: Array.isArray(s.ratingSources) ? [...s.ratingSources] : null,
    ratingStyle: s.ratingStyle === "combined" ? "combined" : "sources",
    style: s.style || "glass",
    position: s.position || "bottom",
    accent: s.accent || "#d4a574",
    size: s.size || "medium",
    disabledBadgeSets: Array.isArray(s.disabledBadgeSets) ? [...s.disabledBadgeSets] : [],
    artworkMode: s.artworkMode ?? "",
    logoSize: s.logoSize ?? "",
    vignette: s.vignette ?? "",
    ratingLayout: s.ratingLayout ?? "",
    ratingPalette: s.ratingPalette ?? "",
    ribbonShape: s.ribbonShape ?? "",
    ribbonFinish: s.ribbonFinish ?? "",
    ribbonTrigger: s.ribbonTrigger ?? "",
    ribbonContent: s.ribbonContent ?? "",
    ribbonText: s.ribbonText ?? "",
    ribbonColor: s.ribbonColor ?? "",
    qualityStyle: s.qualityStyle ?? "",
    ageRatingFormat: age.ageRatingFormat,
    ageStyle: age.ageStyle ?? "",
    canvas: normalizeCanvas(s.canvas),
    layers: normalizeDesignLayers(s.layers),
    rules: Array.isArray(s.rules)
      ? s.rules.map((r) => ({
          id: r.id || "",
          name: r.name || "",
          library: r.library || "",
          client: r.client || "",
          preset: r.preset || "",
          override: r.override
            ? {
                ...normalizeAgeAppearance(r.override),
                ...(Array.isArray(r.override.ratingSources)
                  ? { ratingSources: [...r.override.ratingSources] }
                  : {}),
                ...(r.override.canvas ? { canvas: normalizeCanvas(r.override.canvas) } : {}),
                ...(r.override.layers ? { layers: normalizeDesignLayers(r.override.layers) } : {}),
              }
            : {},
        }))
      : [],
    customPresets: Array.isArray(s.customPresets)
      ? s.customPresets.map((p) => ({
          id: p.id || "",
          name: p.name || "",
          description: p.description || "",
          override: p.override
            ? {
                ...normalizeAgeAppearance(p.override),
                ...(p.override.canvas ? { canvas: normalizeCanvas(p.override.canvas) } : {}),
                ...(p.override.layers ? { layers: normalizeDesignLayers(p.override.layers) } : {}),
              }
            : {},
        }))
      : undefined,
  };
  if (!normalized.canvas) {
    delete normalized.canvas;
  }
  if (!normalized.layers) {
    delete normalized.layers;
  }
  if (!normalized.customPresets?.length) {
    delete normalized.customPresets;
  }
  return normalized;
};

export function inferOverlaysEnabled(s: Overlays): boolean {
  const objects = s.canvas?.objects;
  if (s.statusFrame?.enabled || s.canvas?.landscapeLook) return true;
  const isHidden = (id: BuiltinLayerId) => Boolean(objects?.[id]?.hidden);
  if (objects?.credits && !isHidden("credits") && objects.credits.opacity !== 0) return true;

  if ((s.vignette === "dark" || s.vignette === "tinted") && !isHidden("vignette")) return true;
  if (objects?.network && !isHidden("network")) return true;
  if (s.artworkMode === "textless" && !isHidden("logo")) return true;
  if (s.artworkMode === "textless_only") return true;
  if (s.layers?.frame || s.layers?.border?.width) return true;
  if (
    !isHidden("vignette") &&
    [s.layers?.topShade, s.layers?.bottomShade].some(
      (shade) => shade && shade.opacity > 0 && (shade.height > 0 || (shade.matte ?? 0) > 0),
    )
  )
    return true;
  if (s.status && s.ribbonShape !== "off" && !isHidden("ribbon")) return true;
  if (s.quality && s.qualityStyle !== "off" && !isHidden("marks")) return true;
  if (
    (s.ratings || s.details || (s.ratingLayout === "info_strip" && s.ageRating)) &&
    s.ratingLayout !== "off" &&
    !isHidden("ratings")
  )
    return true;
  if (Boolean(objects?.age) && s.ageRating && !isHidden("age")) return true;
  if ((s.canvas?.elements ?? []).some((el) => !el.hidden)) return true;
  if (s.localize || s.personalize || s.landscape) return true;
  return false;
}

export const STUDIO_PRESETS: StudioPreset[] = localized(() => [
  {
    id: "dark_matte",
    name: t("Dark Matte"),
    description: t("Dark bottom matte and white clearlogo"),
    override: {
      enabled: true,
      status: false,
      quality: true,
      ratings: true,
      details: false,
      ageRating: false,
      hideDenominator: true,
      artworkMode: "textless",
      vignette: "dark",
      ribbonShape: "off",
      qualityStyle: "edge_pill",
      ratingStyle: "combined",
      ratingSourceFormat: "icon",
      ratingLayout: "outlined_pills",
      ratingPalette: "tiered",
      position: "top",
      style: "solid",
      size: "small",
      layers: {
        frame: { shiftY: -0.04 },
        logo: {
          maxWidth: 0.72,
          maxHeight: 0.16,
          bottom: 0.08,
          anchor: "center",
          capHeight: 0.18,
          shadow: "soft",
          colorMode: "white",
        },
        titleText: {
          font: "bebasneue",
          uppercase: true,
          maxLines: 2,
          size: 0.095,
          lineHeight: 0.92,
          bottom: 0.11,
          shadow: 0.004,
        },
        topShade: { height: 0.16, opacity: 0.55, curve: 1, tint: "", fade: "smooth" },
        bottomShade: {
          height: 0.3,
          opacity: 0.96,
          curve: 1,
          tint: "",
          matte: 0.12,
          fade: "smooth",
        },
      },
    },
  },
  {
    id: "logoless_clean",
    name: t("Logoless"),
    description: t("Textless artwork"),
    override: {
      enabled: true,
      status: false,
      quality: false,
      ratings: false,
      details: false,
      ageRating: false,
      artworkMode: "textless_only",
      vignette: "none",
      ribbonShape: "off",
      qualityStyle: "off",
      ratingLayout: "off",
    },
  },
  {
    id: "logoless_border",
    name: t("Logoless Border"),
    description: t("Textless artwork with a white border"),
    override: {
      enabled: true,
      status: false,
      quality: false,
      ratings: false,
      details: false,
      ageRating: false,
      artworkMode: "textless_only",
      vignette: "none",
      ribbonShape: "off",
      qualityStyle: "off",
      ratingLayout: "off",
      layers: {
        border: { width: 8, color: "#ffffff" },
      },
    },
  },
  {
    id: "release_frame",
    name: t("Release frame"),
    description: t("A frame for release updates and a soft strip for scores and age"),
    override: {
      statusFrame: DEFAULT_STATUS_FRAME,
      enabled: true,
      status: false,
      quality: true,
      ratings: true,
      details: false,
      ageRating: true,
      artworkMode: "original",
      vignette: "none",
      ribbonShape: "off",
      qualityStyle: "edge_pill",
      ratingStyle: "sources",
      ratingSourceFormat: "icon",
      ageRatingFormat: "check",
      ratingLayout: "info_strip",
      canvas: {},
    },
  },
  {
    id: "clean_posters",
    name: t("Clean"),
    description: t("Original poster · no overlays"),
    override: {
      enabled: false,
      status: false,
      quality: false,
      ratings: false,
      details: false,
      artworkMode: "original",
      vignette: "none",
      ratingSourceFormat: "icon",
      ageRatingFormat: "badge",
      ratingLayout: "off",
      ribbonShape: "off",
      qualityStyle: "off",
    },
  },
  {
    id: "network_sash",
    name: t("Network and show status"),
    description: t("Network logo and show status in the top-left corner"),
    override: {
      enabled: true,
      status: true,
      quality: true,
      ratings: false,
      details: false,
      ageRating: false,
      artworkMode: "original",
      vignette: "none",
      ribbonShape: "sash",
      ribbonFinish: "filled",
      ribbonTrigger: "status",
      ribbonContent: "network_and_label",
      ribbonColor: "auto",
      qualityStyle: "edge_pill",
      canvas: {},
    },
  },
  {
    id: "frosted_notch",
    name: t("Cinema"),
    description: t("Clearlogo · frosted bar · top notch · bookmark"),
    override: {
      enabled: true,
      status: true,
      quality: true,
      ratings: true,
      details: true,
      hideDenominator: true,
      artworkMode: "textless",
      logoSize: "medium",
      vignette: "tinted",
      ratingStyle: "combined",
      ratingSourceFormat: "icon",
      ageRatingFormat: "badge",
      ratingLayout: "frosted_bar",
      ratingPalette: "tiered",
      ribbonShape: "notch",
      ribbonFinish: "frosted",
      qualityStyle: "bookmark",
    },
  },
  {
    id: "cinema_glass",
    name: t("Ratings"),
    description: t("Translucent rating pills · crisp edge mark"),
    override: {
      enabled: true,
      status: true,
      quality: true,
      ratings: true,
      details: false,
      hideDenominator: true,
      style: "glass",
      position: "bottom",
      ratingStyle: "sources",
      artworkMode: "original",
      vignette: "dark",
      ratingSourceFormat: "icon",
      ageRatingFormat: "badge",
      ratingLayout: "pills",
      ratingPalette: "accent",
      ribbonShape: "pill",
      ribbonFinish: "frosted",
      qualityStyle: "edge_pill",
    },
  },
  {
    id: "scorebar_notch",
    name: t("Collector"),
    description: t("Tiered score bar · badge row · top notch"),
    override: {
      enabled: true,
      status: true,
      quality: true,
      ratings: true,
      details: true,
      hideDenominator: true,
      artworkMode: "textless",
      logoSize: "medium",
      vignette: "dark",
      ratingStyle: "combined",
      ratingSourceFormat: "icon",
      ageRatingFormat: "badge",
      ratingLayout: "score_bar",
      ratingPalette: "tiered",
      ribbonShape: "notch",
      ribbonFinish: "filled",
      qualityStyle: "icon_row",
    },
  },
  {
    id: "tinted_sash",
    name: t("Sash"),
    description: t("Tinted scrim · diagonal sash · edge pill"),
    override: {
      enabled: true,
      status: true,
      quality: true,
      ratings: true,
      details: true,
      hideDenominator: true,
      artworkMode: "textless",
      logoSize: "medium",
      vignette: "tinted",
      ratingStyle: "combined",
      ratingSourceFormat: "icon",
      ageRatingFormat: "badge",
      ratingLayout: "minimalist",
      ratingPalette: "tiered",
      ribbonShape: "sash",
      ribbonFinish: "filled",
      qualityStyle: "edge_pill",
    },
  },
  {
    id: "original_min",
    name: t("Minimal"),
    description: t("Keeps poster title · subtle score · bookmark"),
    override: {
      enabled: true,
      status: true,
      quality: true,
      ratings: true,
      details: false,
      hideDenominator: true,
      artworkMode: "original",
      vignette: "none",
      ratingStyle: "combined",
      ratingSourceFormat: "icon",
      ageRatingFormat: "badge",
      ratingLayout: "minimalist",
      ratingPalette: "tiered",
      ribbonShape: "notch",
      ribbonFinish: "frosted",
      qualityStyle: "bookmark",
    },
  },
  {
    id: "clean_sash",
    name: t("Editorial"),
    description: t("Crisp score · frosted sash · clean type"),
    override: {
      enabled: true,
      status: true,
      quality: true,
      ratings: true,
      details: true,
      hideDenominator: true,
      artworkMode: "textless",
      logoSize: "medium",
      vignette: "dark",
      ratingStyle: "combined",
      ratingSourceFormat: "icon",
      ageRatingFormat: "badge",
      ratingLayout: "clean",
      ratingPalette: "tiered",
      ribbonShape: "sash",
      ribbonFinish: "frosted",
      qualityStyle: "edge_pill",
    },
  },
  {
    id: "spotlight_solid",
    name: t("Spotlight"),
    description: t("High-contrast solid pills for TV distance"),
    override: {
      enabled: true,
      status: true,
      quality: true,
      ratings: true,
      details: false,
      hideDenominator: true,
      style: "solid",
      position: "bottom",
      size: "large",
      ratingStyle: "sources",
      artworkMode: "original",
      vignette: "dark",
      ratingSourceFormat: "icon",
      ageRatingFormat: "badge",
      ratingLayout: "pills",
      ratingPalette: "accent",
      ribbonShape: "pill",
      ribbonFinish: "filled",
      qualityStyle: "edge_pill",
    },
  },
]);

export function availableBuiltinPresets(customPresets: readonly StudioPreset[]): StudioPreset[] {
  const customIds = new Set(customPresets.map(({ id }) => id.toLowerCase()));
  return STUDIO_PRESETS.filter(({ id }) => !customIds.has(id.toLowerCase()));
}

export const CLIENT_OPTIONS = localized(() => [
  { value: "", label: t("All clients") },
  { value: "plex", label: "Plex" },
  { value: "mediabrowser", label: "Jellyfin / Emby" },
  { value: "vela", label: "Vela" },
  { value: "silo", label: "Silo" },
  { value: "stremio", label: "Stremio" },
]);

export function clientLabel(client: string | undefined): string {
  if (!client) return t("All clients");
  return CLIENT_OPTIONS.find((c) => c.value === client.toLowerCase())?.label ?? client;
}

export function applyStyleOverride(base: Overlays, ov: StyleOverride | undefined): Overlays {
  if (!ov) return base;
  const next: Overlays = { ...base };
  for (const [k, v] of Object.entries(ov)) {
    if (v !== undefined && v !== "") {
      (next as Record<string, unknown>)[k] = v;
    }
  }
  if (ov.ageRatingFormat || ov.ageStyle) {
    next.ageRatingFormat = ov.ageRatingFormat;
    next.ageStyle = ov.ageStyle ?? "";
  }
  return normalizeOverlays(next);
}

function hasCustomCanvas(canvas: CanvasDesign | undefined): boolean {
  if (!canvas) return false;
  if (canvas.landscapeLook) return true;
  if ((canvas.elements?.length ?? 0) > 0) return true;
  if ((canvas.order?.length ?? 0) > 0) return true;
  if (canvas.objects && Object.keys(canvas.objects).length > 0) return true;
  return false;
}

export function snapshotAsStyleOverride(settings: Overlays): StyleOverride {
  const canvas = normalizeCanvas(settings.canvas);
  return {
    enabled: inferOverlaysEnabled(settings),
    creditsLocal: settings.creditsLocal ?? false,
    statusFrame: settings.statusFrame ?? { ...DEFAULT_STATUS_FRAME, enabled: false },
    status: settings.status,
    quality: settings.quality,
    ratings: settings.ratings,
    details: settings.details,
    episodeBadges: settings.episodeBadges,
    landscape: settings.landscape,
    ageRating: settings.ageRating,
    ageRatingFormat: settings.ageRatingFormat ?? "text",
    style: settings.style,
    position: settings.position,
    size: settings.size,
    accent: settings.accent,
    ratingStyle: settings.ratingStyle,
    ...(settings.ratingSources !== null ? { ratingSources: [...settings.ratingSources] } : {}),
    artworkMode: settings.artworkMode,
    logoSize: settings.logoSize,
    vignette: settings.vignette,
    ratingSourceFormat: settings.ratingSourceFormat ?? "text",
    ratingLayout: settings.ratingLayout,
    ratingPalette: settings.ratingPalette,
    ribbonShape: settings.ribbonShape,
    ribbonFinish: settings.ribbonFinish,
    ribbonTrigger: settings.ribbonTrigger,
    ribbonContent: settings.ribbonContent || "text",
    ribbonText: settings.ribbonText,
    ribbonColor: settings.ribbonColor,
    qualityStyle: settings.qualityStyle,
    ageStyle: settings.ageStyle,
    hideDenominator: settings.hideDenominator,
    hideDot: settings.hideDot,
    ...(canvas ? { canvas } : {}),
    ...(settings.layers ? { layers: structuredClone(settings.layers) } : {}),
  };
}

export function applyPresetById(
  base: Overlays,
  presetId: string,
  presets: readonly StudioPreset[] = STUDIO_PRESETS,
): Overlays {
  const found = presets.find((p) => p.id === presetId);
  if (!found) return base;
  const cleared: Overlays = {
    ...base,
    statusFrame: undefined,
    artworkMode: "",
    logoSize: "",
    vignette: "",
    ratingSourceFormat: "text",
    ratingLayout: "",
    ratingPalette: "",
    ribbonShape: "",
    ribbonFinish: "",
    ribbonTrigger: "",
    ribbonContent: "",
    ribbonText: "",
    ribbonColor: "",
    qualityStyle: "",
    ageStyle: "",
    canvas: found.override.canvas ? normalizeCanvas(found.override.canvas) : undefined,
    layers: undefined,
  };
  const next = applyStyleOverride(cleared, found.override);
  next.enabled = inferOverlaysEnabled(next);
  return next;
}

export function detectPresetId(
  settings: Overlays,
  presets: readonly StudioPreset[] = STUDIO_PRESETS,
): string {
  const customCanvas = hasCustomCanvas(settings.canvas);
  for (const p of presets) {
    const presetHasCanvas = hasCustomCanvas(p.override.canvas);
    if (Boolean(settings.statusFrame?.enabled) !== Boolean(p.override.statusFrame?.enabled))
      continue;
    if (customCanvas !== presetHasCanvas) continue;
    if (JSON.stringify(settings.layers ?? null) !== JSON.stringify(p.override.layers ?? null))
      continue;
    const matches = Object.entries(p.override).every(([k, v]) => {
      if (
        v === undefined ||
        ((k === "ratingSourceFormat" || k === "ageRatingFormat") && STUDIO_PRESETS.includes(p))
      )
        return true;
      if (k === "statusFrame") {
        return JSON.stringify(settings.statusFrame) === JSON.stringify(v);
      }
      if (k === "layers") return true;
      if (k === "canvas") {
        return JSON.stringify(settings.canvas ?? null) === JSON.stringify(v ?? null);
      }
      if (k === "enabled" && p.id === "clean_posters") {
        return settings.enabled === false || settings.enabled === inferOverlaysEnabled(settings);
      }
      return settings[k as keyof Overlays] === v;
    });
    if (matches) return p.id;
  }
  if (!customCanvas && !settings.enabled && !inferOverlaysEnabled(settings)) {
    const clean = presets.find((p) => p.id === "clean_posters");
    if (clean) return clean.id;
  }
  return "";
}

export function resolveRuleSettings(
  base: Overlays,
  library: string,
  client: string,
  customPresets: readonly StudioPreset[] = base.customPresets ?? [],
): Overlays {
  const lib = library.trim();
  const cli = client.trim().toLowerCase();
  if (!base.rules.length || (!lib && !cli)) return base;
  let bestRank = 0;
  let best: StyleRule | undefined;
  for (const r of base.rules) {
    const rLib = (r.library ?? "").trim();
    const rCli = (r.client ?? "").trim().toLowerCase();
    if (!rLib && !rCli) continue;
    if (rLib && rLib.toLowerCase() !== lib.toLowerCase()) continue;
    if (rCli && rCli !== cli) continue;
    const rank = rLib && rCli ? 3 : rLib ? 2 : 1;
    if (rank > bestRank) {
      bestRank = rank;
      best = r;
    }
  }
  if (!best) return base;
  let resolved: Overlays = { ...base, rules: [] };
  if (best.preset) {
    const presetId = best.preset.toLowerCase();
    const custom = customPresets.find((preset) => preset.id.toLowerCase() === presetId);
    if (custom) {
      resolved = applyStyleOverride(resolved, custom.override);
    } else {
      resolved = applyPresetById(resolved, presetId);
      if (presetId !== "release_frame") {
        resolved.ratingSourceFormat = base.ratingSourceFormat;
        resolved.ageRatingFormat = base.ageRatingFormat;
        resolved.ageStyle = base.ageStyle;
      }
    }
  }
  return applyStyleOverride(resolved, best.override);
}

export function previewURL(
  settings: Overlays,
  key: string,
  user?: number | null,
  lang = "en",
  nonce = 0,
  opts?: { aspect?: "portrait" | "landscape"; library?: string; client?: string },
) {
  const { customPresets: _customPresets, ...previewSettings } = settings;
  const params = new URLSearchParams({
    settings: JSON.stringify(previewSettings),
    lang,
    v: String(nonce),
  });
  if (user != null) params.set("userId", String(user));
  if (opts?.aspect === "landscape") params.set("aspect", "landscape");
  if (opts?.library) params.set("library", opts.library);
  if (opts?.client) params.set("client", opts.client);
  return `/ether/api/discovery/overlays/preview/${encodeURIComponent(key)}?${params}`;
}

export function canvasPreviewURL(
  settings: Overlays,
  key: string,
  user?: number | null,
  lang = "en",
  nonce = 0,
  opts?: { aspect?: "portrait" | "landscape"; library?: string; client?: string },
): string {
  return previewURL(settings, key, user, lang, nonce, opts)
    .replace("/ether/api", "")
    .replace("/preview/", "/canvas/");
}

export type ArtworkExplanation = {
  labels: string[];
  episodeBadgesOff?: boolean;
  layers: {
    key: "status" | "quality" | "ratings" | "details" | (string & {});
    /** "skipped": suppressed on custom artwork that already carries its own title. */
    state: "ready" | "unavailable" | "off" | "overflow" | "skipped";
    overflow?: string[];
    labels: string[];
    reason: string;
  }[];
};

export function explanationURL(
  settings: Overlays,
  key: string,
  user: number | null,
  lang: string,
  nonce: number,
  opts?: { library?: string; client?: string; aspect?: "portrait" | "landscape" },
) {
  return previewURL(settings, key, user, lang, nonce, opts)
    .replace("/ether/api", "")
    .replace("/preview/", "/explain/");
}
