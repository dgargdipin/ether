/**
 * Exact layer geometry for Posters Studio (#1760, PostersPlus fidelity).
 *
 * One optional `layers` object rides on the design (and on style overrides)
 * so presets, rules and saves carry it whole. Every section belongs to an
 * existing builtin layer; an absent section keeps that layer's automatic look.
 * Sizes are fractions of the poster: x and widths of its width, y and heights
 * of its height. Field names mirror internal/overlays/design_layers.go.
 */

export type ArtFrame = {
  zoom?: number;
  shiftX?: number;
  shiftY?: number;
};

export const ART_FRAME_DEFAULT: Required<ArtFrame> = {
  zoom: 1,
  shiftX: 0,
  shiftY: 0,
};

export type BorderLayer = {
  width: number;
  color?: string;
};

export const BORDER_LAYER_DEFAULT: Required<BorderLayer> = {
  width: 8,
  color: "#ffffff",
};

export type LogoBox = {
  maxWidth: number;
  maxHeight: number;
  bottom: number;
  anchor: "center" | "bottom";
  capHeight: number;
  shadow?: "soft" | "strong" | "wide";
  colorMode?: "" | "original" | "white" | "match" | "hex";
  colorHex?: string;
  hAlign?: "" | "left" | "center" | "right";
  vAlign?: "" | "top" | "center" | "bottom";
};

/** Title styling for artwork without a clearlogo. Lengths are fractions of the
 * poster height, except lineHeight, which is a multiplier of the text size. */
export type TitleText = {
  font?: string;
  uppercase?: boolean;
  maxLines?: number;
  size?: number;
  lineHeight?: number;
  bottom?: number;
  shadow?: number;
};

export const TITLE_TEXT_DEFAULT: Required<TitleText> = {
  font: "bebasneue",
  uppercase: true,
  maxLines: 2,
  size: 0.1427,
  lineHeight: 0.832,
  bottom: 0.286,
  shadow: 0.0053,
};

export const TITLE_TEXT_LIMITS = {
  maxLines: [1, 4],
  size: [0.02, 0.2],
  lineHeight: [0.7, 1.5],
  bottom: [0, 0.85],
  shadow: [0, 0.03],
} as const;

export type Shade = {
  matte?: number;
  height: number;
  opacity: number;
  curve: number;
  tint: "" | "poster";
  fade?: "smooth";
  frost?: number;
  withRibbon?: boolean;
  plainWithRibbon?: boolean;
};

export type InfoField = "genre" | "year" | "rating";
/** Colours scores from `from` up to the next band; a score bar runs from color to end. */
export type ScoreBand = { from: number; color: string; end?: string };

export type ScoreGlow = {
  threshold: number;
  /** Pixels on a 500-wide poster. */
  blur: number;
  alpha: number;
  /** "" white, "match" the score colour, or #rrggbb. */
  color: string;
};

/** Rounded track filled to the score; only with kind "ratingBar". */
export type ScoreBar = { bottom: number; edge?: boolean; glow?: ScoreGlow };

type Glass = { tone: "soft" | "vivid" | "shade"; opacity: number; saturation?: number };
type BarPlate = {
  height: number;
  bottom?: number;
  style: "frosted" | "black" | "silver" | "gold";
  glass?: Glass;
};

export const BAR_PLATE_DEFAULT: BarPlate = {
  height: 0.08,
  style: "frosted",
  glass: { tone: "soft", opacity: 0.85 },
};

/** The ratings layer's one-line "Genre · Year · ★ 8.6" (internal/overlays/design_info.go). */
export type InfoLine = {
  /**
   * "minimalist": fields set apart by separators; "clean": one centred label
   * ("Drama ★ 86"); "ratingBar": a centred label over a bar filled to the score.
   */
  kind: "minimalist" | "clean" | "ratingBar" | "bar";
  /** Ordered; one to three distinct fields. */
  fields: InfoField[];
  /** "color": the separator after the first field takes the score colour instead of a number. */
  scoreAs: "number" | "color";
  separator: "pip" | "bullet";
  scoreMark: "star" | "pip" | "bullet" | "pipStar" | "bulletStar";
  /** Font size ÷ poster width. */
  size: number;
  /** Right margin ÷ width. */
  x: number;
  /** Minimalist: top of the line ÷ height. Clean and Rating Bar: the label's centre. */
  y: number;
  center?: boolean;
  color: string;
  outOf10?: boolean;
  /** Score colour bands, lowest first. */
  palette: ScoreBand[];
  bar?: ScoreBar;
  plate?: BarPlate;
};

export const SCORE_BAR_DEFAULT: ScoreBar = { bottom: 0.04 };
export const SCORE_GLOW_DEFAULT: ScoreGlow = { threshold: 85, blur: 1, alpha: 40, color: "" };

export type SashColors = { hi: string; lo: string; border: string };

/** The ribbon drawn as a diagonal band across a top corner (design_sash.go). */
export type Sash = {
  side: "right" | "left";
  /** Fractions of the poster width. */
  length: number;
  thickness: number;
  fill: "tone" | "custom" | "poster";
  vivid?: boolean;
  colors?: SashColors;
  textColor: string;
  muted?: boolean;
};

/** The renderer's "info" tone, the starting point for custom colours. */
export const SASH_INFO_COLORS: SashColors = { hi: "#3cbeb4", lo: "#1e8278", border: "#64dcd2" };
export const SASH_DEFAULT: Sash = {
  side: "right",
  length: 1.15,
  thickness: 0.12,
  fill: "tone",
  textColor: "#e1e1e1",
};

export const PRESTIGE_PALETTE: ScoreBand[] = [
  { from: 0, color: "#8c8c94", end: "#5a5a62" },
  { from: 50, color: "#d27832", end: "#965019" },
  { from: 70, color: "#dae0f0", end: "#9ba5c3" },
  { from: 85, color: "#ffd23c", end: "#c89619" },
];
export const LIGHT_PALETTE: ScoreBand[] = [
  { from: 0, color: "#ff5050" },
  { from: 50, color: "#ffd25a" },
  { from: 70, color: "#78ffa0" },
  { from: 85, color: "#be8cff" },
];
export const DARK_LIGHT_PALETTE: ScoreBand[] = [
  { from: 0, color: "#b41e1e" },
  { from: 17, color: "#ff4646" },
  { from: 34, color: "#c88214" },
  { from: 50, color: "#ffd73c" },
  { from: 67, color: "#32a050" },
  { from: 84, color: "#6ef596" },
];

export const INFO_LINE_DEFAULT: InfoLine = {
  kind: "minimalist",
  fields: ["genre", "year", "rating"],
  scoreAs: "number",
  separator: "pip",
  scoreMark: "star",
  size: 0.035,
  x: 0.05,
  y: 0.9,
  center: true,
  color: "#ebebeb",
  palette: PRESTIGE_PALETTE,
};

export type DesignLayers = {
  /** Font id from GET /discovery/overlays/fonts; absent keeps today's font. */
  font?: string;
  frame?: ArtFrame;
  border?: BorderLayer;
  logo?: LogoBox;
  titleText?: TitleText;
  topShade?: Shade;
  bottomShade?: Shade;
  shadeOnOriginal?: boolean;
  info?: InfoLine;
  sash?: Sash;
  notch?: Record<string, unknown>;
  tint?: Record<string, unknown>;
  marks?: Record<string, unknown>;
  artGain?: number;
};

export type DesignFont = { id: string; label: string; licence?: string };

export const LOGO_BOX_DEFAULT: LogoBox = {
  maxWidth: 0.75,
  maxHeight: 0.25,
  bottom: 0.28,
  anchor: "center",
  capHeight: 170 / 750,
};

export const TOP_SHADE_DEFAULT: Shade = { height: 0.3, opacity: 0.6, curve: 1, tint: "" };
export const BOTTOM_SHADE_DEFAULT: Shade = { height: 0.45, opacity: 0.85, curve: 1, tint: "" };

const num = (v: unknown, min: number, max: number, fallback: number) => {
  const n = typeof v === "number" && Number.isFinite(v) ? v : fallback;
  return Math.min(max, Math.max(min, n));
};

function normalizeFrame(v: unknown): ArtFrame | undefined {
  if (!v || typeof v !== "object" || Array.isArray(v)) return undefined;
  const o = v as ArtFrame;
  const zoom = o.zoom ? num(o.zoom, 1, 2, 1) : 1;
  const shiftX = num(o.shiftX, -0.5, 0.5, 0);
  const shiftY = num(o.shiftY, -0.5, 0.5, 0);
  if (zoom === 1 && shiftX === 0 && shiftY === 0) return undefined;
  const out: ArtFrame = {};
  if (zoom !== 1) out.zoom = zoom;
  if (shiftX !== 0) out.shiftX = shiftX;
  if (shiftY !== 0) out.shiftY = shiftY;
  return out;
}

function normalizeBorder(v: unknown): BorderLayer | undefined {
  if (!v || typeof v !== "object" || Array.isArray(v)) return undefined;
  const o = v as BorderLayer;
  const width = Math.round(num(o.width, 0, 40, 0));
  if (width <= 0) return undefined;
  return { width, color: hex(o.color, BORDER_LAYER_DEFAULT.color) };
}

function normalizeLogo(v: unknown): LogoBox | undefined {
  if (!v || typeof v !== "object") return undefined;
  const o = v as Partial<LogoBox>;
  const d = LOGO_BOX_DEFAULT;
  const out: LogoBox = {
    maxWidth: num(o.maxWidth, 0.05, 1.5, d.maxWidth),
    maxHeight: num(o.maxHeight, 0.02, 1, d.maxHeight),
    bottom: num(o.bottom, 0, 1, d.bottom),
    anchor: o.anchor === "bottom" ? "bottom" : "center",
    capHeight: num(o.capHeight, 0.02, 1, d.capHeight),
    shadow: pick(o.shadow, [undefined, "soft", "strong", "wide"], undefined),
  };
  const colorMode = pick(
    o.colorMode,
    [undefined, "", "original", "white", "match", "hex"],
    undefined,
  );
  if (colorMode) out.colorMode = colorMode;
  if (colorMode === "hex") out.colorHex = hex(o.colorHex, "#ffffff");
  const hAlign = pick(o.hAlign, [undefined, "", "left", "center", "right"], undefined);
  if (hAlign) out.hAlign = hAlign;
  const vAlign = pick(o.vAlign, [undefined, "", "top", "center", "bottom"], undefined);
  if (vAlign) out.vAlign = vAlign;
  return out;
}

function normalizeTitleText(v: unknown): Required<TitleText> | undefined {
  if (!v || typeof v !== "object" || Array.isArray(v)) return undefined;
  const o = v as TitleText;
  const d = TITLE_TEXT_DEFAULT;
  return {
    font: (typeof o.font === "string" && o.font.trim()) || d.font,
    uppercase: typeof o.uppercase === "boolean" ? o.uppercase : d.uppercase,
    maxLines: Math.round(num(o.maxLines, ...TITLE_TEXT_LIMITS.maxLines, d.maxLines)),
    size: num(o.size, ...TITLE_TEXT_LIMITS.size, d.size),
    lineHeight: num(o.lineHeight, ...TITLE_TEXT_LIMITS.lineHeight, d.lineHeight),
    bottom: num(o.bottom, ...TITLE_TEXT_LIMITS.bottom, d.bottom),
    shadow: num(o.shadow, ...TITLE_TEXT_LIMITS.shadow, d.shadow),
  };
}

function normalizeShade(v: unknown, d: Shade): Shade | undefined {
  if (!v || typeof v !== "object") return undefined;
  const o = v as Partial<Shade>;
  const out: Shade = {
    height: num(o.height, 0, 1, d.height),
    opacity: num(o.opacity, 0, 1, d.opacity),
    curve: num(o.curve, 0.2, 4, d.curve),
    tint: o.tint === "poster" ? "poster" : "",
  };
  if (typeof o.matte === "number" && o.matte > 0) out.matte = num(o.matte, 0, 0.5, 0);
  if (o.withRibbon) out.withRibbon = true;
  if (o.plainWithRibbon) out.plainWithRibbon = true;
  if (o.fade === "smooth") out.fade = "smooth";
  if (typeof o.frost === "number" && o.frost > 0) out.frost = num(o.frost, 0, 1, 0);
  return out;
}

const HEX = /^#[0-9a-f]{6}$/;
const LABEL_DEFAULT_COLOR = "#c8c8c8";
const hex = (v: unknown, fallback: string) =>
  typeof v === "string" && HEX.test(v.toLowerCase()) ? v.toLowerCase() : fallback;
const INFO_FIELDS: InfoField[] = ["genre", "year", "rating"];
const pick = <T extends string | undefined>(v: unknown, allowed: readonly T[], fallback: T): T =>
  allowed.includes(v as T) ? (v as T) : fallback;

function normalizeInfo(v: unknown): InfoLine | undefined {
  if (!v || typeof v !== "object") return undefined;
  const o = v as Partial<InfoLine>;
  const d = INFO_LINE_DEFAULT;
  const fields = Array.isArray(o.fields)
    ? o.fields.filter((f, i, all) => INFO_FIELDS.includes(f) && all.indexOf(f) === i)
    : [];
  const color = typeof o.color === "string" ? o.color.toLowerCase() : "";
  const bands = Array.isArray(o.palette)
    ? o.palette
        .filter(
          (b): b is ScoreBand =>
            Boolean(b) && typeof b.from === "number" && typeof b.color === "string",
        )
        .map((b) => {
          const band: ScoreBand = {
            from: Math.round(num(b.from, 0, 100, 0)),
            color: hex(b.color, "#ffffff"),
          };
          if (typeof b.end === "string" && HEX.test(b.end.toLowerCase()))
            band.end = b.end.toLowerCase();
          return band;
        })
        .sort((a, b) => a.from - b.from)
        .filter((b, i, all) => i === 0 || b.from > all[i - 1]!.from)
        .slice(0, 12)
    : [];
  const kind = pick(o.kind, ["minimalist", "clean", "ratingBar", "bar"] as const, "minimalist");
  const fallbackColor = kind === "bar" ? "" : kind === "minimalist" ? d.color : LABEL_DEFAULT_COLOR;
  const out: InfoLine = {
    kind,
    fields: fields.length ? fields : [...d.fields],
    scoreAs: pick(o.scoreAs, ["number", "color"] as const, d.scoreAs),
    separator: pick(o.separator, ["pip", "bullet"] as const, d.separator),
    scoreMark: pick(
      o.scoreMark,
      ["star", "pip", "bullet", "pipStar", "bulletStar"] as const,
      d.scoreMark,
    ),
    size: num(o.size, 0.01, 0.5, d.size),
    x: num(o.x, 0, 1, d.x),
    y: num(o.y, 0, 1, d.y),
    color: hex(color, fallbackColor),
    palette: bands.length ? bands : structuredClone(PRESTIGE_PALETTE),
  };
  if (o.center) out.center = true;
  if (o.outOf10) out.outOf10 = true;
  if (kind === "ratingBar" && o.bar && typeof o.bar === "object") {
    const bar: ScoreBar = { bottom: num(o.bar.bottom, 0, 0.5, SCORE_BAR_DEFAULT.bottom) };
    if (o.bar.edge) bar.edge = true;
    const g = o.bar.glow;
    if (g && typeof g === "object") {
      const gd = SCORE_GLOW_DEFAULT;
      const c = typeof g.color === "string" ? g.color.toLowerCase() : "";
      bar.glow = {
        threshold: Math.round(num(g.threshold, 0, 100, gd.threshold)),
        blur: num(g.blur, 0, 50, gd.blur),
        alpha: Math.round(num(g.alpha, 0, 255, gd.alpha)),
        color: c === "" || c === "match" || HEX.test(c) ? c : "",
      };
    }
    out.bar = bar;
  }
  if (kind === "bar") {
    const p = o.plate;
    const style = pick(p?.style, ["frosted", "black", "silver", "gold"] as const, "frosted");
    const plate: BarPlate = { style, height: num(p?.height, 0.04, 0.2, BAR_PLATE_DEFAULT.height) };
    if (p?.bottom) plate.bottom = num(p.bottom, 0, 0.1, 0);
    const g = p?.glass;
    if (g || style === "frosted") {
      plate.glass = {
        tone: pick(g?.tone, ["soft", "vivid", "shade"] as const, "soft"),
        opacity: num(g?.opacity, 0, 1, 0.85),
      };
      if (typeof g?.saturation === "number") plate.glass.saturation = num(g.saturation, 0, 2, 1);
    }
    out.plate = plate;
  }
  return out;
}

function normalizeSash(v: unknown): Sash | undefined {
  if (!v || typeof v !== "object") return undefined;
  const o = v as Partial<Sash>;
  const d = SASH_DEFAULT;
  const out: Sash = {
    side: o.side === "left" ? "left" : "right",
    length: num(o.length, 0.8, 1.5, d.length),
    thickness: num(o.thickness, 0.06, 0.2, d.thickness),
    fill: pick(o.fill, ["tone", "custom", "poster"] as const, "tone"),
    textColor: hex(o.textColor, d.textColor),
  };
  if (out.fill === "custom") {
    const c = o.colors ?? SASH_INFO_COLORS;
    out.colors = {
      hi: hex(c.hi, SASH_INFO_COLORS.hi),
      lo: hex(c.lo, SASH_INFO_COLORS.lo),
      border: hex(c.border, SASH_INFO_COLORS.border),
    };
  }
  if (o.muted) out.muted = true;
  if (o.vivid) out.vivid = true;
  return out;
}

const SECTION_KEYS = ["notch", "tint", "marks"] as const;

/** Clamp to the documented ranges; drop empty sections so "automatic" stays absent. */
export function normalizeDesignLayers(v: unknown): DesignLayers | undefined {
  if (!v || typeof v !== "object") return undefined;
  const o = v as DesignLayers;
  const out: DesignLayers = {};
  if (typeof o.font === "string" && o.font) out.font = o.font;
  const frame = normalizeFrame(o.frame);
  if (frame) out.frame = frame;
  const border = normalizeBorder(o.border);
  if (border) out.border = border;
  const logo = normalizeLogo(o.logo);
  if (logo) out.logo = logo;
  const titleText = normalizeTitleText(o.titleText);
  if (titleText) out.titleText = titleText;
  const top = normalizeShade(o.topShade, TOP_SHADE_DEFAULT);
  if (top) out.topShade = top;
  const bottom = normalizeShade(o.bottomShade, BOTTOM_SHADE_DEFAULT);
  if (bottom) out.bottomShade = bottom;
  if (typeof o.shadeOnOriginal === "boolean") out.shadeOnOriginal = o.shadeOnOriginal;
  const info = normalizeInfo(o.info);
  if (info) out.info = info;
  const sash = normalizeSash(o.sash);
  if (sash) out.sash = sash;
  for (const key of SECTION_KEYS) {
    const section = o[key];
    if (section && typeof section === "object" && !Array.isArray(section)) {
      out[key] = structuredClone(section);
    }
  }
  if (typeof o.artGain === "number" && o.artGain > 0) out.artGain = num(o.artGain, 0.5, 1, 1);
  return Object.keys(out).length ? out : undefined;
}

/** Set or clear one section, returning the normalized object (undefined when empty). */
export function withLayerSection<K extends keyof DesignLayers>(
  layers: DesignLayers | undefined,
  key: K,
  value: DesignLayers[K] | undefined,
): DesignLayers | undefined {
  const next: DesignLayers = { ...(layers ?? {}) };
  if (value === undefined) delete next[key];
  else next[key] = value;
  return normalizeDesignLayers(next);
}
