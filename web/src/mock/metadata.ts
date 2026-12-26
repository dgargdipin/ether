import {
  STUDIO_PRESETS,
  applyPresetById,
  normalizeOverlays,
  resolveRuleSettings,
  type BuiltinLayerId,
  type CanvasElement,
  type CanvasLayer,
  type CanvasPreviewResponse,
  type ObjectPlacement,
  type OverlayCacheStats,
  type Overlays,
} from "../pages/metadata/model";
import type { PosterProviderConfig } from "../lib/types";
import type { PosterSourceRegistry } from "../pages/metadata/PosterProviders";
import type { RatingSourceRegistry } from "../pages/metadata/RatingBadgeSources";
import { buildCatalog, hash, type FakeTitle } from "./data";

interface PosterPalette {
  skyTop: string;
  skyMid: string;
  skyBot: string;
  glow: string;
  mid: string;
  near: string;
  accent: string;
  tint: string;
  ink: string;
}

const PALETTES: readonly PosterPalette[] = [
  {
    skyTop: "#0c1b2a",
    skyMid: "#1e3a4c",
    skyBot: "#5c4a3e",
    glow: "#f0c48a",
    mid: "#142f3b",
    near: "#091822",
    accent: "#e5b472",
    tint: "#0c1d28",
    ink: "#f7efe4",
  },
  {
    skyTop: "#1a0b14",
    skyMid: "#4b1829",
    skyBot: "#1c1324",
    glow: "#f47c6a",
    mid: "#241122",
    near: "#0f0711",
    accent: "#f06d5b",
    tint: "#210c17",
    ink: "#faf0ed",
  },
  {
    skyTop: "#081c1a",
    skyMid: "#123f3c",
    skyBot: "#29463e",
    glow: "#8ce3c5",
    mid: "#0c2b28",
    near: "#061515",
    accent: "#6fd4b5",
    tint: "#081f1d",
    ink: "#ecf7f3",
  },
  {
    skyTop: "#120d26",
    skyMid: "#2c1e54",
    skyBot: "#542a5e",
    glow: "#e5a3ff",
    mid: "#1b1438",
    near: "#0b081b",
    accent: "#c598f5",
    tint: "#170f30",
    ink: "#f3eeff",
  },
  {
    skyTop: "#1c150c",
    skyMid: "#5b3b1e",
    skyBot: "#8d582c",
    glow: "#ffd384",
    mid: "#2b1d12",
    near: "#130d08",
    accent: "#eab25e",
    tint: "#23170d",
    ink: "#fdf5e6",
  },
  {
    skyTop: "#071422",
    skyMid: "#123557",
    skyBot: "#245478",
    glow: "#9cd8ff",
    mid: "#0d253d",
    near: "#05111e",
    accent: "#7fc8f8",
    tint: "#091b2e",
    ink: "#eef7ff",
  },
];

interface ResolvedTitleInfo {
  key: string;
  title: string;
  year: number;
  runtimeMinutes: number;
  rating: number;
  rtScore: number;
  contentRating: string;
  type: "movie" | "show";
  statusLabel: string;
  qualityTokens: string[];
  studioName: string;
  palette: PosterPalette;
  variant: number;
}

const STUDIO_CREDITS = [
  "NORTHLIGHT PICTURES",
  "BLUE MERIDIAN FILMS",
  "HARBOR & PINE",
  "KESTREL CINEMA",
  "LANTERN HOUSE",
];

let cachedCatalog: Map<string, FakeTitle> | null = null;

function catalogMap(): Map<string, FakeTitle> {
  if (!cachedCatalog) {
    cachedCatalog = new Map(buildCatalog().map((item) => [item.key, item]));
  }
  return cachedCatalog;
}

function esc(value: string): string {
  return value.replace(
    /[&<>"]/g,
    (ch) => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;" })[ch] as string,
  );
}

function svgData(svg: string): string {
  return `data:image/svg+xml;charset=utf-8,${encodeURIComponent(svg)}`;
}

function clamp(v: number, min: number, max: number): number {
  return Math.min(max, Math.max(min, v));
}

function safeHex(color: string | undefined, fallback: string): string {
  if (!color) return fallback;
  const trimmed = color.trim();
  return /^#[0-9a-f]{3}([0-9a-f]{3})?$/i.test(trimmed) ? trimmed : fallback;
}

function normalizeQualityTokens(raw: readonly string[] | undefined, seed: number): string[] {
  const out: string[] = [];
  const lower = new Set((raw ?? []).map((t) => t.toLowerCase()));
  if (lower.has("4k")) out.push("4K");
  else if (lower.has("1080p")) out.push("1080p");
  if (lower.has("dv")) out.push("DV");
  else if (lower.has("hdr") || lower.has("hdr10")) out.push("HDR");
  if (lower.has("atmos")) out.push("ATMOS");
  if (out.length > 0) return out;
  const fallbacks: string[][] = [
    ["4K", "DV", "ATMOS"],
    ["4K", "HDR", "ATMOS"],
    ["4K", "DV"],
    ["1080p", "HDR"],
  ];
  return fallbacks[seed % fallbacks.length]!;
}

function resolveTitle(key: string): ResolvedTitleInfo {
  const h = hash(key || "sample");
  const palette = PALETTES[h % PALETTES.length]!;
  const variant = Math.floor(h / PALETTES.length) % 6;
  const found = key && key !== "sample" ? catalogMap().get(key) : undefined;

  if (!found) {
    return {
      key: key || "sample",
      title: "After The Tide",
      year: 2025,
      runtimeMinutes: 122,
      rating: 8.6,
      rtScore: 94,
      contentRating: "PG-13",
      type: "movie",
      statusLabel: "New Release",
      qualityTokens: ["4K", "DV", "ATMOS"],
      studioName: "NORTHLIGHT PICTURES",
      palette: PALETTES[0]!,
      variant: 0,
    };
  }

  const isShow = found.type === "show";
  const rating = typeof found.rating === "number" && found.rating > 0 ? found.rating : 8.2;
  const rtScore = Math.min(99, Math.max(58, Math.round(rating * 10.6 + (h % 7) - 3)));
  const statusLabel = isShow
    ? found.status === "Returning Series"
      ? "New Season"
      : "Complete Series"
    : (found.year ?? 2024) >= 2024
      ? "New Release"
      : rating >= 8.2
        ? "Top Rated"
        : "New Release";

  return {
    key: found.key,
    title: found.title,
    year: found.year ?? 2025,
    runtimeMinutes: found.runtimeMinutes ?? (isShow ? 48 : 118),
    rating,
    rtScore,
    contentRating: found.contentRating || (isShow ? "TV-14" : "PG-13"),
    type: isShow ? "show" : "movie",
    statusLabel,
    qualityTokens: normalizeQualityTokens(found.evidence?.qualities, h),
    studioName: STUDIO_CREDITS[h % STUDIO_CREDITS.length]!,
    palette,
    variant,
  };
}

function estimateSerifWidth(text: string, fontSize: number, letterSpacing: number): number {
  let units = 0;
  for (const ch of text) {
    if (ch === " ") units += 0.34;
    else if ("MW".includes(ch)) units += 0.98;
    else if ("OQGDCHNRUB".includes(ch)) units += 0.78;
    else if ("IJLT1!|.,:;".includes(ch)) units += 0.44;
    else if ("EFKPSVZXYA023456789".includes(ch)) units += 0.68;
    else units += 0.64;
  }
  const gaps = Math.max(0, text.length - 1) * letterSpacing;
  return (units * fontSize + gaps) * 1.08;
}

function estimateSansWidth(text: string, fontSize: number, letterSpacing: number): number {
  let units = 0;
  for (const ch of text) {
    if (ch === " ") units += 0.32;
    else if ("MW".includes(ch)) units += 0.92;
    else if ("OQGDCHNRUB".includes(ch)) units += 0.74;
    else if ("IJL1!|.,:;-·".includes(ch)) units += 0.38;
    else if ("pbdq0123456789".includes(ch)) units += 0.64;
    else units += 0.65;
  }
  const gaps = Math.max(0, text.length - 1) * letterSpacing;
  return (units * fontSize + gaps) * 1.1;
}

function splitTitleLines(title: string, maxChars = 14, maxLines = 3): string[] {
  const words = title.trim().split(/\s+/).filter(Boolean);
  if (words.length <= 1) return words.length ? words : ["ETHER"];
  const joined = words.join(" ");
  if (joined.length <= maxChars) return [joined];
  // For 2-line layouts, split at the most visually balanced word boundary.
  if (maxLines === 2 && words.length >= 2) {
    let bestIdx = 1;
    let bestMax = Infinity;
    for (let i = 1; i < words.length; i++) {
      const a = words.slice(0, i).join(" ").length;
      const b = words.slice(i).join(" ").length;
      const m = Math.max(a, b);
      if (m < bestMax) {
        bestMax = m;
        bestIdx = i;
      }
    }
    return [words.slice(0, bestIdx).join(" "), words.slice(bestIdx).join(" ")];
  }
  const lines: string[] = [];
  for (const word of words) {
    const last = lines[lines.length - 1];
    if (last && last.length + 1 + word.length <= maxChars) {
      lines[lines.length - 1] = `${last} ${word}`;
    } else if (lines.length < maxLines) {
      lines.push(word);
    } else {
      lines[lines.length - 1] = `${lines[lines.length - 1]} ${word}`;
    }
  }
  return lines;
}

function fitSerifLines(
  lines: string[],
  usableW: number,
  maxFont: number,
  minFont: number,
  trackingRatio = 0.055,
): { fontSize: number; letterSpacing: number } {
  let fontSize = maxFont;
  while (fontSize > minFont) {
    const ls = Number(Math.min(3.2, fontSize * trackingRatio).toFixed(2));
    const widest = Math.max(...lines.map((l) => estimateSerifWidth(l, fontSize, ls)));
    if (widest <= usableW) return { fontSize: Math.round(fontSize), letterSpacing: ls };
    fontSize -= 1;
  }
  return { fontSize: minFont, letterSpacing: Number((minFont * 0.03).toFixed(2)) };
}

function fitSansText(
  text: string,
  usableW: number,
  maxFont: number,
  minFont: number,
  letterSpacing: number,
): { fontSize: number; letterSpacing: number } {
  let fontSize = maxFont;
  let ls = letterSpacing;
  while (fontSize > minFont) {
    if (estimateSansWidth(text, fontSize, ls) <= usableW) {
      return { fontSize: Number(fontSize.toFixed(1)), letterSpacing: Number(ls.toFixed(2)) };
    }
    fontSize -= 0.5;
    ls = Math.max(0.2, ls * 0.94);
  }
  return { fontSize: minFont, letterSpacing: 0.2 };
}

function renderArtworkScene(
  info: ResolvedTitleInfo,
  w: number,
  h: number,
  landscape: boolean,
  idPrefix: string,
): string {
  const p = info.palette;
  const skyId = `${idPrefix}-sky`;
  const glowId = `${idPrefix}-glow`;
  const orbId = `${idPrefix}-orb`;

  let motif = "";
  switch (info.variant) {
    case 0: {
      // Horizon & Moon
      const cx = landscape ? w * 0.66 : w * 0.56;
      const cy = landscape ? h * 0.3 : h * 0.28;
      const r = landscape ? 52 : 72;
      motif = `
        <circle cx="${cx}" cy="${cy}" r="${r * 2.4}" fill="url(#${glowId})" opacity="0.55"/>
        <circle cx="${cx}" cy="${cy}" r="${r}" fill="url(#${orbId})"/>
        <path d="M0 ${h * 0.55} Q${w * 0.22} ${h * 0.42} ${w * 0.44} ${h * 0.57} T${w} ${h * 0.48} V${h} H0 Z" fill="${p.mid}"/>
        <path d="M0 ${h * 0.68} Q${w * 0.3} ${h * 0.6} ${w * 0.58} ${h * 0.71} T${w} ${h * 0.64} V${h} H0 Z" fill="${p.near}"/>
        <line x1="${cx - r * 0.65}" y1="${h * 0.76}" x2="${cx + r * 0.65}" y2="${h * 0.76}" stroke="${p.glow}" stroke-opacity="0.28" stroke-width="2" stroke-linecap="round"/>
        <line x1="${cx - r * 0.4}" y1="${h * 0.79}" x2="${cx + r * 0.4}" y2="${h * 0.79}" stroke="${p.glow}" stroke-opacity="0.18" stroke-width="1.5" stroke-linecap="round"/>
      `;
      break;
    }
    case 1: {
      // Architectural Monolith
      const mx = landscape ? w * 0.64 : w * 0.5;
      const mw = landscape ? 88 : 112;
      const mh = landscape ? h * 0.64 : h * 0.54;
      const my = h * 0.14;
      motif = `
        <polygon points="${mx},${my - 40} ${mx - w * 0.42},${h} ${mx + w * 0.42},${h}" fill="url(#${glowId})" opacity="0.26"/>
        <rect x="${mx - mw / 2}" y="${my}" width="${mw}" height="${mh}" rx="2" fill="${p.near}" stroke="${p.glow}" stroke-opacity="0.25" stroke-width="1.2"/>
        <rect x="${mx - mw * 0.08}" y="${my + 20}" width="${mw * 0.16}" height="${mh - 40}" fill="${p.glow}" opacity="0.65"/>
        <path d="M0 ${h * 0.69} L${w} ${h * 0.69} L${w} ${h} L0 ${h} Z" fill="${p.mid}" opacity="0.9"/>
        <path d="M0 ${h * 0.74} L${w} ${h * 0.74} L${w} ${h} L0 ${h} Z" fill="${p.near}"/>
      `;
      break;
    }
    case 2: {
      // Orbital Ring
      const cx = landscape ? w * 0.7 : w * 0.52;
      const cy = landscape ? h * 0.42 : h * 0.34;
      const r = landscape ? 78 : 108;
      motif = `
        <circle cx="${w * 0.18}" cy="${h * 0.18}" r="1.5" fill="${p.ink}" opacity="0.65"/>
        <circle cx="${w * 0.78}" cy="${h * 0.14}" r="2" fill="${p.ink}" opacity="0.55"/>
        <circle cx="${w * 0.32}" cy="${h * 0.24}" r="1.2" fill="${p.ink}" opacity="0.5"/>
        <circle cx="${w * 0.84}" cy="${h * 0.28}" r="1.6" fill="${p.ink}" opacity="0.6"/>
        <circle cx="${w * 0.14}" cy="${h * 0.38}" r="1.3" fill="${p.ink}" opacity="0.45"/>
        <circle cx="${cx}" cy="${cy}" r="${r * 1.9}" fill="url(#${glowId})" opacity="0.45"/>
        <ellipse cx="${cx}" cy="${cy + 6}" rx="${r * 1.75}" ry="${r * 0.36}" transform="rotate(-16 ${cx} ${cy})" fill="none" stroke="${p.glow}" stroke-opacity="0.45" stroke-width="2.5"/>
        <circle cx="${cx}" cy="${cy}" r="${r}" fill="${p.mid}"/>
        <circle cx="${cx - r * 0.14}" cy="${cy - r * 0.14}" r="${r * 0.92}" fill="url(#${orbId})" opacity="0.32"/>
        <circle cx="${cx - r * 1.15}" cy="${cy - r * 0.55}" r="${r * 0.16}" fill="${p.glow}" opacity="0.9"/>
        <path d="M0 ${h * 0.66} Q${w * 0.5} ${h * 0.58} ${w} ${h * 0.68} V${h} H0 Z" fill="${p.near}"/>
      `;
      break;
    }
    case 3: {
      // Noir Rain & Streetlight
      const lx = landscape ? w * 0.72 : w * 0.68;
      motif = `
        <polygon points="${lx},0 ${lx - w * 0.52},${h} ${lx + w * 0.18},${h}" fill="url(#${glowId})" opacity="0.3"/>
        <rect x="${w * 0.06}" y="${h * 0.36}" width="${w * 0.16}" height="${h * 0.64}" fill="${p.mid}" opacity="0.85"/>
        <rect x="${w * 0.24}" y="${h * 0.44}" width="${w * 0.14}" height="${h * 0.56}" fill="${p.near}"/>
        <rect x="${w * 0.74}" y="${h * 0.32}" width="${w * 0.2}" height="${h * 0.68}" fill="${p.mid}" opacity="0.9"/>
        <circle cx="${lx}" cy="${h * 0.22}" r="${landscape ? 26 : 36}" fill="${p.glow}" opacity="0.85"/>
        <g stroke="${p.ink}" stroke-opacity="0.16" stroke-width="1">
          <line x1="${w * 0.22}" y1="${h * 0.08}" x2="${w * 0.14}" y2="${h * 0.44}"/>
          <line x1="${w * 0.48}" y1="${h * 0.12}" x2="${w * 0.39}" y2="${h * 0.56}"/>
          <line x1="${w * 0.66}" y1="${h * 0.06}" x2="${w * 0.56}" y2="${h * 0.52}"/>
          <line x1="${w * 0.86}" y1="${h * 0.15}" x2="${w * 0.78}" y2="${h * 0.62}"/>
        </g>
        <path d="M0 ${h * 0.73} L${w} ${h * 0.71} L${w} ${h} L0 ${h} Z" fill="${p.near}"/>
      `;
      break;
    }
    case 4: {
      // Cathedral Arch
      const cx = landscape ? w * 0.65 : w * 0.5;
      const aw = landscape ? 180 : 240;
      const ay = landscape ? h * 0.14 : h * 0.15;
      motif = `
        <circle cx="${cx}" cy="${h * 0.42}" r="${landscape ? 110 : 165}" fill="url(#${glowId})" opacity="0.6"/>
        <path d="M${cx - aw / 2} ${h} V${ay + aw / 2} A${aw / 2} ${aw / 2} 0 0 1 ${cx + aw / 2} ${ay + aw / 2} V${h} Z" fill="none" stroke="${p.glow}" stroke-opacity="0.42" stroke-width="3"/>
        <path d="M${cx - aw * 0.34} ${h} V${ay + aw * 0.52} A${aw * 0.34} ${aw * 0.34} 0 0 1 ${cx + aw * 0.34} ${ay + aw * 0.52} V${h} Z" fill="${p.glow}" opacity="0.18"/>
        <path d="M0 ${h * 0.66} Q${w * 0.5} ${h * 0.74} ${w} ${h * 0.66} V${h} H0 Z" fill="${p.mid}" opacity="0.92"/>
        <path d="M0 ${h * 0.76} Q${w * 0.5} ${h * 0.82} ${w} ${h * 0.75} V${h} H0 Z" fill="${p.near}"/>
      `;
      break;
    }
    default: {
      // Solstice Sun
      const cx = landscape ? w * 0.66 : w * 0.5;
      const cy = landscape ? h * 0.42 : h * 0.34;
      const r = landscape ? 78 : 112;
      motif = `
        <circle cx="${cx}" cy="${cy}" r="${r * 1.9}" fill="url(#${glowId})" opacity="0.4"/>
        <circle cx="${cx}" cy="${cy}" r="${r}" fill="url(#${orbId})"/>
        <rect x="${cx - r - 6}" y="${cy + r * 0.24}" width="${r * 2 + 12}" height="6" fill="${p.skyMid}"/>
        <rect x="${cx - r - 6}" y="${cy + r * 0.44}" width="${r * 2 + 12}" height="9" fill="${p.skyBot}"/>
        <rect x="${cx - r - 6}" y="${cy + r * 0.68}" width="${r * 2 + 12}" height="12" fill="${p.mid}"/>
        <path d="M0 ${h * 0.58} Q${w * 0.3} ${h * 0.52} ${w * 0.62} ${h * 0.6} T${w} ${h * 0.56} V${h} H0 Z" fill="${p.mid}"/>
        <path d="M0 ${h * 0.71} Q${w * 0.35} ${h * 0.65} ${w * 0.7} ${h * 0.73} T${w} ${h * 0.68} V${h} H0 Z" fill="${p.near}"/>
      `;
      break;
    }
  }

  return `
    <defs>
      <linearGradient id="${skyId}" x1="0" y1="0" x2="0.3" y2="1">
        <stop offset="0%" stop-color="${p.skyTop}"/>
        <stop offset="52%" stop-color="${p.skyMid}"/>
        <stop offset="100%" stop-color="${p.skyBot}"/>
      </linearGradient>
      <radialGradient id="${glowId}" cx="50%" cy="50%" r="50%">
        <stop offset="0%" stop-color="${p.glow}" stop-opacity="0.9"/>
        <stop offset="55%" stop-color="${p.glow}" stop-opacity="0.22"/>
        <stop offset="100%" stop-color="${p.glow}" stop-opacity="0"/>
      </radialGradient>
      <linearGradient id="${orbId}" x1="0" y1="0" x2="0" y2="1">
        <stop offset="0%" stop-color="${p.ink}"/>
        <stop offset="45%" stop-color="${p.glow}"/>
        <stop offset="100%" stop-color="${p.accent}"/>
      </linearGradient>
    </defs>
    <rect width="${w}" height="${h}" fill="url(#${skyId})"/>
    ${motif}
  `;
}

function renderOriginalTitleTypography(
  info: ResolvedTitleInfo,
  w: number,
  h: number,
  landscape: boolean,
): string {
  const upper = info.title.trim().toUpperCase();
  const p = info.palette;
  if (landscape) {
    const lines = splitTitleLines(upper, 18, 2);
    const usableW = Math.round(w * 0.66);
    const { fontSize, letterSpacing } = fitSerifLines(lines, usableW, 34, 18, 0.05);
    const lineStep = Math.round(fontSize * 1.18);
    const capH = Math.round(fontSize * 0.72);
    const startY = h - 74 - (lines.length - 1) * lineStep;
    const textNodes = lines
      .map(
        (line, i) =>
          `<text x="36" y="${startY + i * lineStep}" font-family="Georgia,'Times New Roman',serif" font-size="${fontSize}" font-weight="700" letter-spacing="${letterSpacing}" fill="${p.ink}" fill-opacity="0.96">${esc(line)}</text>`,
      )
      .join("");
    return `
      <g>
        <text x="36" y="${startY - capH - 14}" font-family="system-ui,-apple-system,sans-serif" font-size="10" font-weight="600" letter-spacing="3" fill="${p.glow}" fill-opacity="0.82">${esc(info.studioName)}</text>
        ${textNodes}
      </g>
    `;
  }

  const lines = splitTitleLines(upper, 11, 3);
  const usableW = w - 68;
  const { fontSize, letterSpacing } = fitSerifLines(lines, usableW, 42, 20, 0.055);
  const lineStep = Math.round(fontSize * 1.18);
  const capH = Math.round(fontSize * 0.72);
  const baseY = Math.round(h * 0.64 - ((lines.length - 1) * lineStep) / 2);
  const textNodes = lines
    .map(
      (line, i) =>
        `<text x="${w / 2}" y="${baseY + i * lineStep}" text-anchor="middle" font-family="Georgia,'Times New Roman',serif" font-size="${fontSize}" font-weight="700" letter-spacing="${letterSpacing}" fill="${p.ink}" fill-opacity="0.96">${esc(line)}</text>`,
    )
    .join("");
  const lastY = baseY + (lines.length - 1) * lineStep;
  const ruleY = lastY + 20;
  return `
    <g>
      <text x="${w / 2}" y="${baseY - capH - 18}" text-anchor="middle" font-family="system-ui,-apple-system,sans-serif" font-size="10" font-weight="600" letter-spacing="3.6" fill="${p.glow}" fill-opacity="0.85">A ${esc(info.studioName)} FILM</text>
      ${textNodes}
      <line x1="${w * 0.34}" y1="${ruleY}" x2="${w * 0.66}" y2="${ruleY}" stroke="${p.glow}" stroke-opacity="0.45" stroke-width="1"/>
      <text x="${w / 2}" y="${ruleY + 18}" text-anchor="middle" font-family="system-ui,-apple-system,sans-serif" font-size="10" font-weight="500" letter-spacing="2.8" fill="${p.ink}" fill-opacity="0.62">${info.year} · ${esc(info.contentRating)}</text>
    </g>
  `;
}

interface RenderedLayer {
  layer: CanvasLayer;
  viewBoxW: number;
  viewBoxH: number;
  innerSvg: string;
  opacity: number;
}

function applyPlacement(
  naturalX: number,
  naturalY: number,
  naturalWidth: number,
  naturalHeight: number,
  placement: ObjectPlacement | undefined,
): { x: number; y: number; width: number; height: number; opacity: number } {
  const scale = clamp(placement?.scale ?? 1, 0.2, 3.5);
  const width = naturalWidth * scale;
  const height = naturalHeight * scale;
  const x = placement?.x ?? naturalX;
  const y = placement?.y ?? naturalY;
  const opacity = clamp(placement?.opacity ?? 1, 0, 1);
  return { x, y, width, height, opacity };
}

function buildVignetteLayer(
  s: Overlays,
  info: ResolvedTitleInfo,
  placement: ObjectPlacement | undefined,
  w: number,
  h: number,
): RenderedLayer {
  const color = s.vignette === "tinted" ? info.palette.tint : "#07090e";
  const topGrad = "vig-top-g";
  const botGrad = "vig-bot-g";
  const innerSvg = `
    <defs>
      <linearGradient id="${topGrad}" x1="0" y1="0" x2="0" y2="1">
        <stop offset="0%" stop-color="${color}" stop-opacity="0.52"/>
        <stop offset="100%" stop-color="${color}" stop-opacity="0"/>
      </linearGradient>
      <linearGradient id="${botGrad}" x1="0" y1="0" x2="0" y2="1">
        <stop offset="0%" stop-color="${color}" stop-opacity="0"/>
        <stop offset="44%" stop-color="${color}" stop-opacity="0.58"/>
        <stop offset="100%" stop-color="${color}" stop-opacity="0.95"/>
      </linearGradient>
    </defs>
    <rect x="0" y="0" width="${w}" height="${Math.round(h * 0.2)}" fill="url(#${topGrad})"/>
    <rect x="0" y="${Math.round(h * 0.42)}" width="${w}" height="${Math.round(h * 0.58)}" fill="url(#${botGrad})"/>
  `;
  const box = applyPlacement(0, 0, 1, 1, placement);
  const standalone = `<svg xmlns="http://www.w3.org/2000/svg" width="${w}" height="${h}" viewBox="0 0 ${w} ${h}"><g opacity="${box.opacity}">${innerSvg}</g></svg>`;
  return {
    viewBoxW: w,
    viewBoxH: h,
    innerSvg,
    opacity: box.opacity,
    layer: {
      id: "vignette",
      kind: "vignette",
      name: "Vignette",
      src: svgData(standalone),
      x: box.x,
      y: box.y,
      width: box.width,
      height: box.height,
      naturalX: 0,
      naturalY: 0,
      naturalWidth: 1,
      naturalHeight: 1,
    },
  };
}

function buildLogoLayer(
  s: Overlays,
  info: ResolvedTitleInfo,
  placement: ObjectPlacement | undefined,
  landscape: boolean,
): RenderedLayer {
  const sizeMult = s.logoSize === "small" ? 0.8 : s.logoSize === "large" ? 1.15 : 1;
  const naturalWidth = landscape
    ? clamp(0.48 * sizeMult, 0.34, 0.64)
    : clamp(0.76 * sizeMult, 0.56, 0.88);
  const naturalHeight = landscape ? 0.3 : 0.2;
  const hasRatingsAtBottom =
    (s.ratings || s.details) && s.ratingLayout !== "off" && s.position !== "top";
  const naturalX = landscape ? 0.05 : (1 - naturalWidth) / 2;
  const naturalY = landscape
    ? hasRatingsAtBottom
      ? 0.45
      : 0.55
    : hasRatingsAtBottom
      ? 0.63
      : 0.72;

  const vw = 480;
  const vh = 180;
  const padX = 24;
  const usableW = vw - padX * 2;
  const rawTitle = info.title.trim();
  const rawMain = rawTitle.replace(/^the\s+/i, "").trim();
  const hasThe = /^the\s+/i.test(rawTitle) && rawMain.length > 0;
  const mainTitle = (hasThe ? rawMain : rawTitle).toUpperCase();
  const maxCharsPerLine = landscape ? 14 : 11;
  const lines = splitTitleLines(mainTitle, maxCharsPerLine, 2);
  const p = info.palette;

  const maxFont = lines.length === 1 ? 48 : 40;
  const { fontSize, letterSpacing } = fitSerifLines(lines, usableW, maxFont, 18, 0.055);
  const capH = Math.round(fontSize * 0.74);
  const lineStep = Math.round(fontSize * 1.16);
  const eyebrowGap = 16;
  const eyebrowH = hasThe ? 14 : 0;
  const blockH = (hasThe ? eyebrowH + eyebrowGap : 0) + capH + (lines.length - 1) * lineStep + 18;
  const topOffset = Math.max(18, Math.round((vh - blockH) / 2));
  const eyebrowY = topOffset + eyebrowH;
  const firstY = hasThe ? eyebrowY + eyebrowGap + capH : topOffset + capH;

  const anchorX = landscape ? padX : vw / 2;
  const textAnchor = landscape ? "start" : "middle";
  const textEls = lines
    .map(
      (line, idx) =>
        `<text x="${anchorX}" y="${firstY + idx * lineStep}" text-anchor="${textAnchor}" font-family="Georgia,'Times New Roman',serif" font-size="${fontSize}" font-weight="700" letter-spacing="${letterSpacing}" fill="url(#logo-fill-g)" filter="url(#logo-shadow-f)">${esc(line)}</text>`,
    )
    .join("");
  const eyebrow = hasThe
    ? `<text x="${anchorX}" y="${eyebrowY}" text-anchor="${textAnchor}" font-family="system-ui,-apple-system,sans-serif" font-size="13" font-weight="700" letter-spacing="7" fill="${p.glow}" fill-opacity="0.94">THE</text>`
    : "";
  const ruleY = Math.min(vh - 10, firstY + (lines.length - 1) * lineStep + 18);
  const ruleX1 = landscape ? padX : vw * 0.28;
  const ruleX2 = landscape ? vw * 0.5 : vw * 0.72;

  const innerSvg = `
    <defs>
      <linearGradient id="logo-fill-g" x1="0" y1="0" x2="0" y2="1">
        <stop offset="0%" stop-color="#ffffff"/>
        <stop offset="65%" stop-color="${p.ink}"/>
        <stop offset="100%" stop-color="${p.glow}"/>
      </linearGradient>
      <filter id="logo-shadow-f" x="-10%" y="-10%" width="120%" height="130%">
        <feDropShadow dx="0" dy="4" stdDeviation="6" flood-color="#000000" flood-opacity="0.65"/>
      </filter>
    </defs>
    ${eyebrow}
    ${textEls}
    <line x1="${ruleX1}" y1="${ruleY}" x2="${ruleX2}" y2="${ruleY}" stroke="${p.glow}" stroke-opacity="0.6" stroke-width="1.6"/>
  `;

  const box = applyPlacement(naturalX, naturalY, naturalWidth, naturalHeight, placement);
  const standalone = `<svg xmlns="http://www.w3.org/2000/svg" width="${vw}" height="${vh}" viewBox="0 0 ${vw} ${vh}"><g opacity="${box.opacity}">${innerSvg}</g></svg>`;
  return {
    viewBoxW: vw,
    viewBoxH: vh,
    innerSvg,
    opacity: box.opacity,
    layer: {
      id: "logo",
      kind: "logo",
      name: "Clearlogo",
      src: svgData(standalone),
      x: box.x,
      y: box.y,
      width: box.width,
      height: box.height,
      naturalX,
      naturalY,
      naturalWidth,
      naturalHeight,
    },
  };
}

function resolveRibbonLabel(s: Overlays, info: ResolvedTitleInfo): string {
  switch (s.ribbonTrigger) {
    case "custom":
      return (s.ribbonText?.trim() || "FEATURED").toUpperCase();
    case "new":
      return info.type === "show" ? "NEW SEASON" : "NEW RELEASE";
    case "leaving":
      return "LEAVING SOON";
    case "top_rated":
      return "TOP RATED";
    case "quality":
      return info.qualityTokens.includes("DV") ? "4K DOLBY VISION" : "4K ULTRA HD";
    case "collection":
      return "COLLECTION";
    case "automatic":
    case "":
    default:
      return info.statusLabel.toUpperCase();
  }
}

function resolveRibbonColor(s: Overlays, info: ResolvedTitleInfo): string {
  if (s.ribbonColor && /^#[0-9a-f]{3}([0-9a-f]{3})?$/i.test(s.ribbonColor.trim())) {
    return s.ribbonColor.trim();
  }
  switch (s.ribbonTrigger) {
    case "leaving":
      return "#dc2626";
    case "top_rated":
      return "#d97706";
    case "quality":
      return "#2563eb";
    case "collection":
      return "#7c3aed";
    default:
      return safeHex(s.accent, info.palette.accent);
  }
}

function buildRibbonLayer(
  s: Overlays,
  info: ResolvedTitleInfo,
  placement: ObjectPlacement | undefined,
  landscape: boolean,
): RenderedLayer {
  const shape = s.ribbonShape || "notch";
  const finish = s.ribbonFinish || "frosted";
  const label = resolveRibbonLabel(s, info);
  const color = resolveRibbonColor(s, info);
  const filled = finish === "filled";

  let naturalX = 0.27;
  let naturalY = 0;
  let naturalWidth = landscape ? 0.3 : 0.46;
  let naturalHeight = landscape ? 0.088 : 0.052;
  let vw = 240;
  let vh = 40;
  let innerSvg = "";

  if (shape === "sash") {
    naturalX = 0;
    naturalY = 0;
    naturalWidth = landscape ? 0.24 : 0.38;
    naturalHeight = landscape ? 0.42 : 0.255;
    vw = 200;
    vh = 200;
    const fill = filled ? color : "#0b111a";
    const fillOp = filled ? "0.95" : "0.82";
    const textFill = filled ? "#ffffff" : "#f7f5f0";
    innerSvg = `
      <defs>
        <clipPath id="ribbon-sash-clip"><rect width="${vw}" height="${vh}"/></clipPath>
      </defs>
      <g clip-path="url(#ribbon-sash-clip)">
        <g transform="translate(-44, 54) rotate(-45)">
          <rect x="0" y="0" width="248" height="36" fill="${fill}" fill-opacity="${fillOp}"/>
          <line x1="0" y1="1.5" x2="248" y2="1.5" stroke="${filled ? "#ffffff" : color}" stroke-opacity="${filled ? "0.35" : "0.85"}" stroke-width="1.5"/>
          <line x1="0" y1="34.5" x2="248" y2="34.5" stroke="${filled ? "#000000" : color}" stroke-opacity="${filled ? "0.28" : "0.55"}" stroke-width="1.5"/>
          <text x="124" y="23" text-anchor="middle" font-family="system-ui,-apple-system,sans-serif" font-size="${fitSansText(label, 128, 12.5, 8.5, 1.5).fontSize}" font-weight="800" letter-spacing="${fitSansText(label, 128, 12.5, 8.5, 1.5).letterSpacing}" fill="${textFill}">${esc(label)}</text>
        </g>
      </g>
    `;
  } else if (shape === "pill") {
    const pillFit = fitSansText(label, 196, 12.5, 9, 1.3);
    vw = clamp(
      Math.ceil(estimateSansWidth(label, pillFit.fontSize, pillFit.letterSpacing) + 54),
      160,
      260,
    );
    vh = 38;
    naturalX = 0.04;
    naturalY = landscape ? 0.05 : 0.032;
    naturalWidth = landscape ? clamp(vw / 760, 0.22, 0.36) : clamp(vw / 500, 0.32, 0.52);
    naturalHeight = landscape ? 0.09 : 0.05;
    const fill = filled ? color : "#0d1420";
    const fillOp = filled ? "0.94" : "0.78";
    const stroke = filled ? "#ffffff" : color;
    innerSvg = `
      <rect x="2" y="2" width="${vw - 4}" height="${vh - 4}" rx="17" fill="${fill}" fill-opacity="${fillOp}" stroke="${stroke}" stroke-opacity="${filled ? "0.28" : "0.6"}" stroke-width="1.4"/>
      <circle cx="19" cy="${vh / 2}" r="4" fill="${filled ? "#ffffff" : color}"/>
      <text x="${(vw + 16) / 2}" y="${vh / 2 + 4.5}" text-anchor="middle" font-family="system-ui,-apple-system,sans-serif" font-size="${pillFit.fontSize}" font-weight="800" letter-spacing="${pillFit.letterSpacing}" fill="#ffffff">${esc(label)}</text>
    `;
  } else if (shape === "banner") {
    naturalX = landscape ? 0.25 : 0.14;
    naturalY = landscape ? 0.045 : 0.038;
    naturalWidth = landscape ? 0.5 : 0.72;
    naturalHeight = landscape ? 0.095 : 0.056;
    vw = 360;
    vh = 42;
    const fill = filled ? color : "#0b121c";
    const fillOp = filled ? "0.93" : "0.8";
    innerSvg = `
      <polygon points="14,3 ${vw - 14},3 ${vw - 2},${vh / 2} ${vw - 14},${vh - 3} 14,${vh - 3} 2,${vh / 2}" fill="${fill}" fill-opacity="${fillOp}" stroke="${filled ? "#ffffff" : color}" stroke-opacity="${filled ? "0.35" : "0.72"}" stroke-width="1.4"/>
      <text x="${vw / 2}" y="${vh / 2 + 5}" text-anchor="middle" font-family="system-ui,-apple-system,sans-serif" font-size="13.5" font-weight="800" letter-spacing="2.4" fill="#ffffff">${esc(label)}</text>
    `;
  } else if (shape === "top_strip" || shape === "bottom_strip") {
    naturalX = 0;
    naturalY = shape === "top_strip" ? 0 : landscape ? 0.91 : 0.946;
    naturalWidth = 1;
    naturalHeight = landscape ? 0.09 : 0.054;
    vw = 500;
    vh = 40;
    const fill = filled ? color : "#0a1019";
    const fillOp = filled ? "0.94" : "0.84";
    const borderY = shape === "top_strip" ? vh - 1 : 1;
    innerSvg = `
      <rect x="0" y="0" width="${vw}" height="${vh}" fill="${fill}" fill-opacity="${fillOp}"/>
      <line x1="0" y1="${borderY}" x2="${vw}" y2="${borderY}" stroke="${filled ? "#ffffff" : color}" stroke-opacity="${filled ? "0.3" : "0.75"}" stroke-width="2"/>
      <text x="${vw / 2}" y="${vh / 2 + 5}" text-anchor="middle" font-family="system-ui,-apple-system,sans-serif" font-size="13.5" font-weight="800" letter-spacing="3.2" fill="#ffffff">${esc(label)}</text>
    `;
  } else {
    // Tapered top notch
    const notchFit = fitSansText(label, 176, 12.5, 9, 1.6);
    vw = Math.max(
      220,
      Math.min(
        310,
        Math.ceil(estimateSansWidth(label, notchFit.fontSize, notchFit.letterSpacing) + 74),
      ),
    );
    vh = 40;
    naturalWidth = landscape ? clamp(vw / 780, 0.26, 0.42) : clamp(vw / 500, 0.42, 0.62);
    naturalX = (1 - naturalWidth) / 2;
    naturalY = 0;
    naturalHeight = landscape ? 0.092 : 0.052;
    const fill = filled ? color : "#0c131e";
    const fillOp = filled ? "0.95" : "0.82";
    const stroke = filled ? "#ffffff" : color;
    innerSvg = `
      <path d="M4 0 H${vw - 4} L${vw - 18} ${vh - 8} Q${vw - 22} ${vh - 1} ${vw - 32} ${vh - 1} H32 Q22 ${vh - 1} 18 ${vh - 8} Z" fill="${fill}" fill-opacity="${fillOp}" stroke="${stroke}" stroke-opacity="${filled ? "0.28" : "0.55"}" stroke-width="1.2"/>
      <circle cx="34" cy="${vh / 2 - 1}" r="3.2" fill="${filled ? "#ffffff" : color}"/>
      <text x="${vw / 2 + 5}" y="${vh / 2 + 3.5}" text-anchor="middle" font-family="system-ui,-apple-system,sans-serif" font-size="${notchFit.fontSize}" font-weight="800" letter-spacing="${notchFit.letterSpacing}" fill="#ffffff">${esc(label)}</text>
    `;
  }

  const box = applyPlacement(naturalX, naturalY, naturalWidth, naturalHeight, placement);
  const standalone = `<svg xmlns="http://www.w3.org/2000/svg" width="${vw}" height="${vh}" viewBox="0 0 ${vw} ${vh}"><g opacity="${box.opacity}">${innerSvg}</g></svg>`;
  return {
    viewBoxW: vw,
    viewBoxH: vh,
    innerSvg,
    opacity: box.opacity,
    layer: {
      id: "ribbon",
      kind: "ribbon",
      name: "Ribbon",
      src: svgData(standalone),
      x: box.x,
      y: box.y,
      width: box.width,
      height: box.height,
      naturalX,
      naturalY,
      naturalWidth,
      naturalHeight,
    },
  };
}

function chipColor(token: string): { bg: string; border: string; fg: string } {
  const up = token.toUpperCase();
  if (up === "4K") return { bg: "#2b2110", border: "#eab308", fg: "#fde047" };
  if (up === "DV") return { bg: "#1c1534", border: "#8b5cf6", fg: "#ddd6fe" };
  if (up === "HDR" || up === "HDR10") return { bg: "#0f2829", border: "#14b8a6", fg: "#99f6e4" };
  if (up === "ATMOS" || up === "DTS:X") return { bg: "#0e2238", border: "#38bdf8", fg: "#bae6fd" };
  return { bg: "#161d29", border: "#94a3b8", fg: "#f1f5f9" };
}

function buildMarksLayer(
  s: Overlays,
  info: ResolvedTitleInfo,
  placement: ObjectPlacement | undefined,
  landscape: boolean,
): RenderedLayer {
  const style = s.qualityStyle || "edge_pill";
  const tokens = info.qualityTokens;
  const primary = tokens[0] || "4K";
  const secondary = tokens[1] || "";
  const age = info.contentRating;
  const accent = safeHex(s.accent, info.palette.accent);

  let naturalX = 0.72;
  let naturalY = landscape ? 0.05 : 0.032;
  let naturalWidth = landscape ? 0.22 : 0.24;
  let naturalHeight = landscape ? 0.088 : 0.048;
  let vw = 150;
  let vh = 36;
  let innerSvg = "";

  if (style === "bookmark") {
    const basePrimaryFS = primary.length > 3 ? 15.5 : 19;
    const neededW = Math.max(
      76,
      Math.ceil(estimateSansWidth(primary, basePrimaryFS, 0.5) + 22),
      secondary ? Math.ceil(estimateSansWidth(secondary, 11.5, 1.1) + 22) : 0,
    );
    vw = clamp(neededW, 76, 108);
    vh = 98;
    const innerUsableW = vw - 22;
    const pFit = fitSansText(primary, innerUsableW, basePrimaryFS, 11, 0.5);
    const sFit = secondary ? fitSansText(secondary, innerUsableW, 11.5, 9, 1.1) : null;
    naturalWidth = landscape ? clamp(vw / 780, 0.095, 0.14) : clamp(vw / 500, 0.148, 0.215);
    naturalHeight = landscape ? 0.24 : 0.125;
    naturalX = 0.96 - naturalWidth;
    naturalY = 0;
    const cx = vw / 2;
    innerSvg = `
      <defs>
        <linearGradient id="marks-bm-g" x1="0" y1="0" x2="0" y2="1">
          <stop offset="0%" stop-color="#141d2b" stop-opacity="0.94"/>
          <stop offset="100%" stop-color="#090d14" stop-opacity="0.9"/>
        </linearGradient>
      </defs>
      <path d="M4 0 H${vw - 4} V92 L${cx} 74 L4 92 Z" fill="url(#marks-bm-g)" stroke="${accent}" stroke-opacity="0.65" stroke-width="1.6"/>
      <line x1="12" y1="6" x2="${vw - 12}" y2="6" stroke="${accent}" stroke-opacity="0.45" stroke-width="1.5"/>
      <text x="${cx}" y="${secondary ? 40 : 48}" text-anchor="middle" font-family="system-ui,-apple-system,sans-serif" font-size="${pFit.fontSize}" font-weight="900" letter-spacing="${pFit.letterSpacing}" fill="#ffffff">${esc(primary)}</text>
      ${
        secondary && sFit
          ? `<text x="${cx}" y="59" text-anchor="middle" font-family="system-ui,-apple-system,sans-serif" font-size="${sFit.fontSize}" font-weight="800" letter-spacing="${sFit.letterSpacing}" fill="${accent}">${esc(secondary)}</text>`
          : ""
      }
    `;
  } else if (style === "quality_age") {
    naturalX = landscape ? 0.7 : 0.59;
    naturalY = landscape ? 0.05 : 0.032;
    naturalWidth = landscape ? 0.26 : 0.37;
    naturalHeight = landscape ? 0.092 : 0.05;
    vw = 204;
    vh = 38;
    const qLabel = secondary ? `${primary} ${secondary}` : primary;
    const qaQFit = fitSansText(qLabel, 112, 13.5, 9.5, 0.8);
    const qaAFit = fitSansText(age, 64, 13, 9.5, 0.8);
    innerSvg = `
      <rect x="2" y="2" width="${vw - 4}" height="${vh - 4}" rx="10" fill="#0d1420" fill-opacity="0.86" stroke="#ffffff" stroke-opacity="0.24" stroke-width="1.3"/>
      <path d="M126 2 H194 Q202 2 202 10 V28 Q202 36 194 36 H126 Z" fill="${accent}" fill-opacity="0.22"/>
      <line x1="126" y1="6" x2="126" y2="${vh - 6}" stroke="#ffffff" stroke-opacity="0.28" stroke-width="1.2"/>
      <text x="64" y="24" text-anchor="middle" font-family="system-ui,-apple-system,sans-serif" font-size="${qaQFit.fontSize}" font-weight="800" letter-spacing="${qaQFit.letterSpacing}" fill="#ffffff">${esc(qLabel)}</text>
      <text x="164" y="24" text-anchor="middle" font-family="system-ui,-apple-system,sans-serif" font-size="${qaAFit.fontSize}" font-weight="800" letter-spacing="${qaAFit.letterSpacing}" fill="${accent}">${esc(age)}</text>
    `;
  } else if (style === "icon_row") {
    const chips = tokens.slice(0, 3);
    const chipW = 64;
    const gap = 8;
    vw = chips.length * chipW + (chips.length - 1) * gap + 4;
    vh = 36;
    naturalWidth = landscape
      ? clamp(chips.length * 0.095, 0.14, 0.34)
      : clamp(chips.length * 0.135, 0.2, 0.44);
    naturalHeight = landscape ? 0.088 : 0.046;
    naturalX = 0.96 - naturalWidth;
    naturalY = landscape ? 0.05 : 0.032;
    innerSvg = chips
      .map((tok, i) => {
        const c = chipColor(tok);
        const x = 2 + i * (chipW + gap);
        return `
          <rect x="${x}" y="2" width="${chipW}" height="${vh - 4}" rx="8" fill="${c.bg}" fill-opacity="0.92" stroke="${c.border}" stroke-opacity="0.8" stroke-width="1.4"/>
          <text x="${x + chipW / 2}" y="${vh / 2 + 4.5}" text-anchor="middle" font-family="system-ui,-apple-system,sans-serif" font-size="12" font-weight="800" letter-spacing="0.8" fill="${c.fg}">${esc(tok)}</text>
        `;
      })
      .join("");
  } else if (style === "age_only") {
    naturalX = landscape ? 0.82 : 0.77;
    naturalY = landscape ? 0.05 : 0.032;
    naturalWidth = landscape ? 0.14 : 0.19;
    naturalHeight = landscape ? 0.105 : 0.056;
    vw = 104;
    vh = 44;
    innerSvg = `
      <rect x="2" y="2" width="${vw - 4}" height="${vh - 4}" rx="8" fill="#0b111b" fill-opacity="0.9" stroke="#ffffff" stroke-opacity="0.82" stroke-width="2"/>
      <rect x="6" y="6" width="${vw - 12}" height="${vh - 12}" rx="5" fill="none" stroke="${accent}" stroke-opacity="0.55" stroke-width="1"/>
      <text x="${vw / 2}" y="${vh / 2 + 5.5}" text-anchor="middle" font-family="system-ui,-apple-system,sans-serif" font-size="16" font-weight="900" letter-spacing="1.1" fill="#ffffff">${esc(age)}</text>
    `;
  } else {
    // edge_pill or classic pills
    const label = secondary ? `${primary} · ${secondary}` : primary;
    const edgeFit = fitSansText(label, 146, 13.5, 10, 0.9);
    vw = clamp(
      Math.ceil(estimateSansWidth(label, edgeFit.fontSize, edgeFit.letterSpacing) + 42),
      112,
      186,
    );
    vh = 36;
    naturalWidth = landscape ? clamp(vw / 720, 0.16, 0.27) : clamp(vw / 500, 0.22, 0.37);
    naturalHeight = landscape ? 0.088 : 0.048;
    naturalX = 0.96 - naturalWidth;
    naturalY = landscape ? 0.05 : 0.032;
    const rx = style === "edge_pill" ? 18 : 9;
    innerSvg = `
      <rect x="2" y="2" width="${vw - 4}" height="${vh - 4}" rx="${rx}" fill="#0d1522" fill-opacity="0.82" stroke="#ffffff" stroke-opacity="0.26" stroke-width="1.3"/>
      <circle cx="16" cy="${vh / 2}" r="3.2" fill="${accent}"/>
      <text x="${(vw + 16) / 2}" y="${vh / 2 + 4.5}" text-anchor="middle" font-family="system-ui,-apple-system,sans-serif" font-size="${edgeFit.fontSize}" font-weight="800" letter-spacing="${edgeFit.letterSpacing}" fill="#f8fafc">${esc(label)}</text>
    `;
  }

  const box = applyPlacement(naturalX, naturalY, naturalWidth, naturalHeight, placement);
  const standalone = `<svg xmlns="http://www.w3.org/2000/svg" width="${vw}" height="${vh}" viewBox="0 0 ${vw} ${vh}"><g opacity="${box.opacity}">${innerSvg}</g></svg>`;
  return {
    viewBoxW: vw,
    viewBoxH: vh,
    innerSvg,
    opacity: box.opacity,
    layer: {
      id: "marks",
      kind: "marks",
      name: "Quality mark",
      src: svgData(standalone),
      x: box.x,
      y: box.y,
      width: box.width,
      height: box.height,
      naturalX,
      naturalY,
      naturalWidth,
      naturalHeight,
    },
  };
}

function buildAgeLayer(
  s: Overlays,
  info: ResolvedTitleInfo,
  placement: ObjectPlacement | undefined,
  landscape: boolean,
): RenderedLayer {
  const ageStyle = s.ageStyle || "shield";
  const age = info.contentRating;
  const accent = safeHex(s.accent, info.palette.accent);
  const ribbonTopLeft = s.status && (s.ribbonShape === "sash" || s.ribbonShape === "pill");
  const naturalX = ribbonTopLeft ? (landscape ? 0.82 : 0.78) : 0.04;
  const naturalY = ribbonTopLeft ? (landscape ? 0.17 : 0.105) : landscape ? 0.05 : 0.032;
  const naturalWidth = landscape ? 0.13 : 0.18;
  const naturalHeight = landscape ? 0.1 : 0.054;
  const vw = 104;
  const vh = 42;

  let innerSvg = "";
  if (ageStyle === "pill") {
    innerSvg = `
      <rect x="2" y="2" width="${vw - 4}" height="${vh - 4}" rx="19" fill="#0d1420" fill-opacity="0.84" stroke="${accent}" stroke-opacity="0.65" stroke-width="1.4"/>
      <text x="${vw / 2}" y="${vh / 2 + 5}" text-anchor="middle" font-family="system-ui,-apple-system,sans-serif" font-size="14.5" font-weight="800" letter-spacing="1.2" fill="#ffffff">${esc(age)}</text>
    `;
  } else if (ageStyle === "minimal") {
    innerSvg = `
      <rect x="3" y="3" width="${vw - 6}" height="${vh - 6}" rx="6" fill="#090d14" fill-opacity="0.52" stroke="#ffffff" stroke-opacity="0.55" stroke-width="1.2"/>
      <text x="${vw / 2}" y="${vh / 2 + 5}" text-anchor="middle" font-family="system-ui,-apple-system,sans-serif" font-size="14" font-weight="700" letter-spacing="1.5" fill="#f8fafc">${esc(age)}</text>
    `;
  } else {
    // Cinema shield
    innerSvg = `
      <rect x="2" y="2" width="${vw - 4}" height="${vh - 4}" rx="7" fill="#0a1019" fill-opacity="0.9" stroke="#ffffff" stroke-opacity="0.85" stroke-width="2"/>
      <rect x="6" y="6" width="${vw - 12}" height="${vh - 12}" rx="4" fill="none" stroke="${accent}" stroke-opacity="0.6" stroke-width="1"/>
      <text x="${vw / 2}" y="${vh / 2 + 5.5}" text-anchor="middle" font-family="system-ui,-apple-system,sans-serif" font-size="15.5" font-weight="900" letter-spacing="1.2" fill="#ffffff">${esc(age)}</text>
    `;
  }

  const box = applyPlacement(naturalX, naturalY, naturalWidth, naturalHeight, placement);
  const standalone = `<svg xmlns="http://www.w3.org/2000/svg" width="${vw}" height="${vh}" viewBox="0 0 ${vw} ${vh}"><g opacity="${box.opacity}">${innerSvg}</g></svg>`;
  return {
    viewBoxW: vw,
    viewBoxH: vh,
    innerSvg,
    opacity: box.opacity,
    layer: {
      id: "age",
      kind: "age",
      name: "Age rating",
      src: svgData(standalone),
      x: box.x,
      y: box.y,
      width: box.width,
      height: box.height,
      naturalX,
      naturalY,
      naturalWidth,
      naturalHeight,
    },
  };
}

function resolveRatingColor(s: Overlays, info: ResolvedTitleInfo): string {
  if (s.ratingPalette === "poster") return info.palette.accent;
  if (s.ratingPalette === "accent") return safeHex(s.accent, info.palette.accent);
  // Tiered (Gold / Silver-Teal / Bronze)
  if (info.rating >= 8.0) return "#f5c451";
  if (info.rating >= 6.5) return "#7dd3c8";
  return "#e08e5a";
}

function buildRatingsLayer(
  s: Overlays,
  info: ResolvedTitleInfo,
  placement: ObjectPlacement | undefined,
  landscape: boolean,
  ageAlreadyShown: boolean,
  resolvedRatingLabels?: readonly string[],
): RenderedLayer {
  const layout = s.ratingLayout || "pills";
  const color = resolveRatingColor(s, info);
  const score = info.rating.toFixed(1);
  const combinedLabel = s.hideDenominator ? score : `${score}/10`;
  const sourceBadges: string[] = [];
  if (s.ratings) {
    if (resolvedRatingLabels !== undefined) {
      if (s.ratingStyle === "combined") {
        const avg = resolvedRatingLabels[0];
        if (avg) sourceBadges.push(`★ ${s.hideDenominator ? avg : `${avg}/10`}`);
      } else {
        sourceBadges.push(...resolvedRatingLabels.slice(0, 3));
      }
    } else if (s.ratingStyle === "combined") {
      sourceBadges.push(`★ ${combinedLabel}`);
    } else {
      const configured = s.ratingSources?.length ? s.ratingSources : ["imdb", "tomatoes"];
      for (const src of configured.slice(0, 3)) {
        const key = src.toLowerCase();
        if (key === "rt" || key === "tomatoes" || key === "rottentomatoes") {
          sourceBadges.push(`RT ${info.rtScore}%`);
        } else if (key === "tmdb") {
          sourceBadges.push(s.hideDenominator ? `TMDB ${score}` : `TMDB ${score}/10`);
        } else if (key === "metacritic") {
          sourceBadges.push(`MC ${Math.min(98, info.rtScore - 4)}`);
        } else {
          sourceBadges.push(s.hideDenominator ? `IMDb ${score}` : `IMDb ${score}/10`);
        }
      }
    }
  }

  const detailItems: string[] = [];
  if (s.details) {
    detailItems.push(String(info.year));
    detailItems.push(`${info.runtimeMinutes}m`);
    if (!ageAlreadyShown && s.ageRating && info.contentRating) {
      detailItems.push(info.contentRating);
    }
  }
  const detailText = detailItems.join("  ·  ");

  const sizeScale =
    s.size === "small" ? 0.9 : s.size === "large" ? 1.08 : s.size === "extra-large" ? 1.15 : 1;
  const atTop = s.position === "top";
  const bottomStripOffset = s.status && s.ribbonShape === "bottom_strip" ? 0.056 : 0;

  let naturalX = 0.04;
  let naturalWidth = 0.92;
  let naturalHeight = landscape ? 0.145 : 0.088;
  let naturalY = atTop ? (landscape ? 0.05 : 0.035) : 1 - naturalHeight - 0.034 - bottomStripOffset;
  let vw = 460;
  let vh = 66;
  let innerSvg = "";

  if (layout === "frosted_bar") {
    naturalHeight = landscape ? 0.15 : 0.086;
    naturalY = atTop ? 0.035 : 1 - naturalHeight - 0.032 - bottomStripOffset;
    vw = 460;
    vh = 64;
    const primaryText = sourceBadges[0] || `★ ${combinedLabel}`;
    const secondaryBadge = sourceBadges[1] || "";
    innerSvg = `
      <rect x="1" y="1" width="${vw - 2}" height="${vh - 2}" rx="14" fill="#0d1420" fill-opacity="0.78" stroke="#ffffff" stroke-opacity="0.22" stroke-width="1.3"/>
      ${
        s.ratings
          ? `
            <rect x="12" y="11" width="${secondaryBadge ? 196 : 112}" height="${vh - 22}" rx="10" fill="${color}" fill-opacity="0.18" stroke="${color}" stroke-opacity="0.55" stroke-width="1.1"/>
            <text x="${secondaryBadge ? 64 : 68}" y="${vh / 2 + 6}" text-anchor="middle" font-family="system-ui,-apple-system,sans-serif" font-size="${Math.round(18 * sizeScale)}" font-weight="900" fill="${color}">${esc(primaryText)}</text>
            ${
              secondaryBadge
                ? `<text x="158" y="${vh / 2 + 5.5}" text-anchor="middle" font-family="system-ui,-apple-system,sans-serif" font-size="${Math.round(14 * sizeScale)}" font-weight="800" fill="#f8fafc">${esc(secondaryBadge)}</text>`
                : ""
            }
          `
          : ""
      }
      ${
        detailText
          ? `<text x="${s.ratings ? vw - 18 : vw / 2}" y="${vh / 2 + 5.5}" text-anchor="${s.ratings ? "end" : "middle"}" font-family="system-ui,-apple-system,sans-serif" font-size="${Math.round(14.5 * sizeScale)}" font-weight="600" letter-spacing="0.8" fill="#f1f5f9" fill-opacity="0.92">${esc(detailText)}</text>`
          : ""
      }
    `;
  } else if (layout === "score_bar") {
    naturalHeight = landscape ? 0.17 : 0.098;
    naturalY = atTop ? 0.035 : 1 - naturalHeight - 0.03 - bottomStripOffset;
    vw = 460;
    vh = 74;
    const pct = clamp(info.rating / 10, 0.15, 1);
    const barW = vw - 36;
    const fillW = Math.round(barW * pct);
    const scoreText = s.ratings ? sourceBadges.join("  ·  ") || `★ ${combinedLabel}` : "";
    innerSvg = `
      <defs>
        <linearGradient id="scorebar-fill-g" x1="0" y1="0" x2="1" y2="0">
          <stop offset="0%" stop-color="${color}" stop-opacity="0.72"/>
          <stop offset="100%" stop-color="${color}"/>
        </linearGradient>
      </defs>
      <rect x="1" y="1" width="${vw - 2}" height="${vh - 2}" rx="14" fill="#0b111b" fill-opacity="0.86" stroke="#ffffff" stroke-opacity="0.18" stroke-width="1.2"/>
      ${
        scoreText
          ? `<text x="18" y="30" font-family="system-ui,-apple-system,sans-serif" font-size="${Math.round(17 * sizeScale)}" font-weight="900" fill="${color}">${esc(scoreText)}</text>`
          : ""
      }
      ${
        detailText
          ? `<text x="${vw - 18}" y="29" text-anchor="end" font-family="system-ui,-apple-system,sans-serif" font-size="${Math.round(13.5 * sizeScale)}" font-weight="600" letter-spacing="0.7" fill="#e2e8f0" fill-opacity="0.88">${esc(detailText)}</text>`
          : ""
      }
      <rect x="18" y="47" width="${barW}" height="10" rx="5" fill="#ffffff" fill-opacity="0.14"/>
      <rect x="18" y="47" width="${fillW}" height="10" rx="5" fill="url(#scorebar-fill-g)"/>
    `;
  } else if (layout === "minimalist") {
    naturalX = 0.06;
    naturalWidth = 0.88;
    naturalHeight = landscape ? 0.115 : 0.064;
    naturalY = atTop ? 0.04 : 1 - naturalHeight - 0.032 - bottomStripOffset;
    vw = 440;
    vh = 48;
    const lineParts = [...sourceBadges, ...(detailText ? [detailText] : [])].join("   ·   ");
    innerSvg = `
      <defs>
        <filter id="min-shadow-f" x="-10%" y="-20%" width="120%" height="150%">
          <feDropShadow dx="0" dy="2" stdDeviation="3" flood-color="#000000" flood-opacity="0.85"/>
        </filter>
      </defs>
      <text x="${vw / 2}" y="${vh / 2 + 6}" text-anchor="middle" font-family="system-ui,-apple-system,sans-serif" font-size="${Math.round(16 * sizeScale)}" font-weight="700" letter-spacing="1.2" fill="#ffffff" filter="url(#min-shadow-f)">
        ${
          s.ratings
            ? `<tspan fill="${color}" font-weight="900">${esc(sourceBadges[0] || `★ ${combinedLabel}`)}</tspan>${
                sourceBadges.length > 1 || detailText
                  ? `<tspan fill="#f8fafc" fill-opacity="0.88">   ·   ${esc([...sourceBadges.slice(1), ...(detailText ? [detailText] : [])].join("   ·   "))}</tspan>`
                  : ""
              }`
            : esc(lineParts)
        }
      </text>
    `;
  } else if (layout === "clean") {
    naturalX = 0.1;
    naturalWidth = 0.8;
    naturalHeight = landscape ? 0.165 : 0.092;
    naturalY = atTop ? 0.035 : 1 - naturalHeight - 0.03 - bottomStripOffset;
    vw = 400;
    vh = 70;
    const headline = s.ratings ? sourceBadges.join("   ") : detailText;
    const subline = s.ratings ? detailText : "";
    innerSvg = `
      <defs>
        <filter id="clean-shadow-f" x="-10%" y="-20%" width="120%" height="150%">
          <feDropShadow dx="0" dy="2" stdDeviation="4" flood-color="#000000" flood-opacity="0.85"/>
        </filter>
      </defs>
      <g filter="url(#clean-shadow-f)">
        <text x="${vw / 2}" y="${subline ? 31 : 43}" text-anchor="middle" font-family="Georgia,'Times New Roman',serif" font-size="${Math.round(24 * sizeScale)}" font-weight="700" letter-spacing="1.6" fill="${color}">${esc(headline)}</text>
        ${
          subline
            ? `<text x="${vw / 2}" y="55" text-anchor="middle" font-family="system-ui,-apple-system,sans-serif" font-size="${Math.round(12.5 * sizeScale)}" font-weight="600" letter-spacing="2.4" fill="#f8fafc" fill-opacity="0.85">${esc(subline.toUpperCase())}</text>`
            : ""
        }
      </g>
    `;
  } else {
    // Source pills
    naturalHeight = landscape ? 0.13 : 0.072;
    naturalY = atTop ? 0.035 : 1 - naturalHeight - 0.034 - bottomStripOffset;
    vw = 460;
    vh = 54;
    const items = [...sourceBadges, ...(detailText ? [detailText] : [])];
    const pillFill =
      s.style === "solid" ? "#101723" : s.style === "minimal" ? "#0a0f18" : "#111a28";
    const pillOp = s.style === "solid" ? "0.98" : s.style === "minimal" ? "0.45" : "0.8";
    const strokeOp = s.style === "solid" ? "0.32" : s.style === "minimal" ? "0.45" : "0.24";
    const gap = 10;
    const widths = items.map((item) => Math.max(94, Math.min(200, item.length * 10 + 36)));
    const totalW =
      widths.reduce((sum, itemW) => sum + itemW, 0) + Math.max(0, items.length - 1) * gap;
    let cursorX = Math.max(4, (vw - totalW) / 2);
    innerSvg = items
      .map((item, idx) => {
        const pw = widths[idx]!;
        const x = cursorX;
        cursorX += pw + gap;
        const showDot = !s.hideDot;
        return `
          <rect x="${x}" y="6" width="${pw}" height="${vh - 12}" rx="12" fill="${pillFill}" fill-opacity="${pillOp}" stroke="${idx === 0 ? color : "#ffffff"}" stroke-opacity="${strokeOp}" stroke-width="1.3"/>
          ${showDot ? `<circle cx="${x + 15}" cy="${vh / 2}" r="3.5" fill="${color}"/>` : ""}
          <text x="${x + (showDot ? pw / 2 + 5 : pw / 2)}" y="${vh / 2 + 5}" text-anchor="middle" font-family="system-ui,-apple-system,sans-serif" font-size="${Math.round(13.5 * sizeScale)}" font-weight="800" letter-spacing="0.4" fill="#f8fafc">${esc(item)}</text>
        `;
      })
      .join("");
  }

  const box = applyPlacement(naturalX, naturalY, naturalWidth, naturalHeight, placement);
  const standalone = `<svg xmlns="http://www.w3.org/2000/svg" width="${vw}" height="${vh}" viewBox="0 0 ${vw} ${vh}"><g opacity="${box.opacity}">${innerSvg}</g></svg>`;
  return {
    viewBoxW: vw,
    viewBoxH: vh,
    innerSvg,
    opacity: box.opacity,
    layer: {
      id: "ratings",
      kind: "ratings",
      name: "Ratings & details",
      src: svgData(standalone),
      x: box.x,
      y: box.y,
      width: box.width,
      height: box.height,
      naturalX,
      naturalY,
      naturalWidth,
      naturalHeight,
    },
  };
}

function buildCustomElementLayer(
  el: CanvasElement,
  index: number,
  fallbackAccent: string,
  landscape: boolean,
): RenderedLayer {
  const opacity = clamp(el.opacity ?? 1, 0, 1);
  const scale = clamp(el.scale ?? 1, 0.2, 3.5);

  if (el.kind === "text") {
    const text = (el.text ?? "").trim() || "TEXT";
    const fontScale = clamp(el.fontSize ?? 1, 0.5, 3);
    const color = safeHex(el.color, "#ffffff");
    const align = el.align || "center";
    const backdrop = el.textBackdrop ?? "frosted";
    const naturalWidth = clamp((text.length * 0.032 + 0.14) * fontScale, 0.22, 0.88);
    const naturalHeight = clamp((landscape ? 0.12 : 0.068) * fontScale, 0.045, 0.24);
    const naturalX = 0.2;
    const naturalY = 0.44;
    const x = el.x ?? naturalX;
    const y = el.y ?? naturalY;
    const width = naturalWidth * scale;
    const height = naturalHeight * scale;

    const vw = 360;
    const vh = 64;
    const textAnchor = align === "left" ? "start" : align === "right" ? "end" : "middle";
    const tx = align === "left" ? 20 : align === "right" ? vw - 20 : vw / 2;
    const bgSvg =
      backdrop === "frosted"
        ? `<rect x="2" y="2" width="${vw - 4}" height="${vh - 4}" rx="12" fill="#0b111c" fill-opacity="0.74" stroke="#ffffff" stroke-opacity="0.24" stroke-width="1.4"/>`
        : backdrop === "filled"
          ? `<rect x="2" y="2" width="${vw - 4}" height="${vh - 4}" rx="12" fill="#101827" fill-opacity="0.95" stroke="${color}" stroke-opacity="0.35" stroke-width="1.4"/>`
          : "";
    const filterId = `txt-sh-${index}`;
    const innerSvg = `
      <defs>
        <filter id="${filterId}" x="-10%" y="-20%" width="120%" height="150%">
          <feDropShadow dx="0" dy="2" stdDeviation="3" flood-color="#000000" flood-opacity="0.75"/>
        </filter>
      </defs>
      ${bgSvg}
      <text x="${tx}" y="${vh / 2 + 8}" text-anchor="${textAnchor}" font-family="system-ui,-apple-system,sans-serif" font-size="22" font-weight="800" letter-spacing="2.2" fill="${color}" filter="url(#${filterId})">${esc(text)}</text>
    `;
    const standalone = `<svg xmlns="http://www.w3.org/2000/svg" width="${vw}" height="${vh}" viewBox="0 0 ${vw} ${vh}"><g opacity="${opacity}">${innerSvg}</g></svg>`;
    return {
      viewBoxW: vw,
      viewBoxH: vh,
      innerSvg,
      opacity,
      layer: {
        id: el.id,
        kind: "text",
        name: el.name || text,
        src: svgData(standalone),
        x,
        y,
        width,
        height,
        naturalX,
        naturalY,
        naturalWidth,
        naturalHeight,
      },
    };
  }

  // Custom shape element
  const shape = el.shape || "frame";
  const fill = safeHex(el.color, fallbackAccent);
  const stroke = safeHex(el.strokeColor, fill);
  const strokeWidth = clamp(el.strokeWidth ?? 3, 1, 16);
  const naturalWidth = clamp(
    el.width ?? (shape === "frame" ? 0.92 : shape === "line" ? 0.72 : 0.36),
    0.04,
    1,
  );
  const naturalHeight = clamp(
    el.height ?? (shape === "frame" ? 0.94 : shape === "line" ? 0.016 : 0.16),
    0.008,
    1,
  );
  const naturalX = shape === "frame" ? 0.04 : shape === "line" ? 0.14 : 0.32;
  const naturalY = shape === "frame" ? 0.03 : shape === "line" ? 0.78 : 0.42;
  const x = el.x ?? naturalX;
  const y = el.y ?? naturalY;
  const width = naturalWidth * scale;
  const height = naturalHeight * scale;

  const vw = Math.max(40, Math.round(naturalWidth * 500));
  const vh = Math.max(12, Math.round(naturalHeight * 750));
  const pad = strokeWidth + 2;
  let innerSvg = "";

  if (shape === "frame") {
    innerSvg = `
      <rect x="${pad}" y="${pad}" width="${Math.max(4, vw - pad * 2)}" height="${Math.max(4, vh - pad * 2)}" rx="10" fill="none" stroke="${stroke}" stroke-width="${strokeWidth}"/>
      <rect x="${pad + 6}" y="${pad + 6}" width="${Math.max(4, vw - (pad + 6) * 2)}" height="${Math.max(4, vh - (pad + 6) * 2)}" rx="6" fill="none" stroke="${stroke}" stroke-opacity="0.35" stroke-width="1"/>
    `;
  } else if (shape === "line") {
    innerSvg = `
      <line x1="4" y1="${vh / 2}" x2="${vw - 4}" y2="${vh / 2}" stroke="${stroke}" stroke-width="${Math.max(2, strokeWidth)}" stroke-linecap="round"/>
    `;
  } else if (shape === "ellipse") {
    innerSvg = `
      <ellipse cx="${vw / 2}" cy="${vh / 2}" rx="${Math.max(4, vw / 2 - pad)}" ry="${Math.max(4, vh / 2 - pad)}" fill="${fill}" fill-opacity="0.28" stroke="${stroke}" stroke-width="${strokeWidth}"/>
    `;
  } else if (shape === "rounded") {
    innerSvg = `
      <rect x="${pad}" y="${pad}" width="${Math.max(4, vw - pad * 2)}" height="${Math.max(4, vh - pad * 2)}" rx="18" fill="${fill}" fill-opacity="0.28" stroke="${stroke}" stroke-width="${strokeWidth}"/>
    `;
  } else {
    innerSvg = `
      <rect x="${pad}" y="${pad}" width="${Math.max(4, vw - pad * 2)}" height="${Math.max(4, vh - pad * 2)}" fill="${fill}" fill-opacity="0.28" stroke="${stroke}" stroke-width="${strokeWidth}"/>
    `;
  }

  const standalone = `<svg xmlns="http://www.w3.org/2000/svg" width="${vw}" height="${vh}" viewBox="0 0 ${vw} ${vh}"><g opacity="${opacity}">${innerSvg}</g></svg>`;
  return {
    viewBoxW: vw,
    viewBoxH: vh,
    innerSvg,
    opacity,
    layer: {
      id: el.id,
      kind: "shape",
      name: el.name || shape,
      src: svgData(standalone),
      x,
      y,
      width,
      height,
      naturalX,
      naturalY,
      naturalWidth,
      naturalHeight,
    },
  };
}

const DEFAULT_ORDER_WEIGHT: Record<string, number> = {
  vignette: 0,
  logo: 1,
  shape: 2,
  marks: 3,
  age: 4,
  ribbon: 5,
  ratings: 6,
  text: 7,
};

function orderRenderedLayers(
  layers: RenderedLayer[],
  explicitOrder: readonly string[] | undefined,
): RenderedLayer[] {
  if (!explicitOrder || explicitOrder.length === 0) {
    return [...layers].sort(
      (a, b) =>
        (DEFAULT_ORDER_WEIGHT[a.layer.kind] ?? 99) - (DEFAULT_ORDER_WEIGHT[b.layer.kind] ?? 99),
    );
  }
  const byId = new Map(layers.map((item) => [item.layer.id, item]));
  const ordered: RenderedLayer[] = [];
  const placed = new Set<string>();
  for (const id of explicitOrder) {
    const found = byId.get(id);
    if (found && !placed.has(id)) {
      ordered.push(found);
      placed.add(id);
    }
  }
  const remaining = layers
    .filter((item) => !placed.has(item.layer.id))
    .sort(
      (a, b) =>
        (DEFAULT_ORDER_WEIGHT[a.layer.kind] ?? 99) - (DEFAULT_ORDER_WEIGHT[b.layer.kind] ?? 99),
    );
  for (const item of remaining) {
    if (item.layer.id === "vignette") ordered.unshift(item);
    else ordered.push(item);
  }
  return ordered;
}

interface BuiltCanvas {
  response: CanvasPreviewResponse;
  compositeSvg: string;
}

function buildCanvasPreview(
  rawSettings: Overlays,
  key: string,
  aspect: "portrait" | "landscape",
  library: string,
  client: string,
  resolveRatings?: (s: Overlays) => string[],
): BuiltCanvas {
  const s = resolveRuleSettings(rawSettings, library, client);
  const info = resolveTitle(key);
  const landscape = aspect === "landscape";
  const w = landscape ? 640 : 500;
  const h = landscape ? 360 : 750;
  const objects = s.canvas?.objects ?? {};
  const isHidden = (id: BuiltinLayerId) => Boolean(objects[id]?.hidden);
  const textless = s.enabled && s.artworkMode === "textless";

  const baseInner = `
    ${renderArtworkScene(info, w, h, landscape, "base")}
    ${textless ? "" : renderOriginalTitleTypography(info, w, h, landscape)}
  `;
  const baseSvg = `<svg xmlns="http://www.w3.org/2000/svg" width="${w}" height="${h}" viewBox="0 0 ${w} ${h}">${baseInner}</svg>`;

  const rendered: RenderedLayer[] = [];

  if (s.enabled) {
    if ((s.vignette === "dark" || s.vignette === "tinted") && !isHidden("vignette")) {
      rendered.push(buildVignetteLayer(s, info, objects.vignette, w, h));
    }
    if (s.artworkMode === "textless" && !isHidden("logo")) {
      rendered.push(buildLogoLayer(s, info, objects.logo, landscape));
    }
    if (s.status && s.ribbonShape !== "off" && !isHidden("ribbon")) {
      rendered.push(buildRibbonLayer(s, info, objects.ribbon, landscape));
    }
    const showMarks = s.quality && s.qualityStyle !== "off" && !isHidden("marks");
    if (showMarks) {
      rendered.push(buildMarksLayer(s, info, objects.marks, landscape));
    }
    const showStandaloneAge = Boolean(objects.age) && s.ageRating && !isHidden("age");
    if (showStandaloneAge) {
      rendered.push(buildAgeLayer(s, info, objects.age, landscape));
    }
    const ageAlreadyShown =
      showStandaloneAge ||
      (showMarks && (s.qualityStyle === "quality_age" || s.qualityStyle === "age_only"));
    if ((s.ratings || s.details) && s.ratingLayout !== "off" && !isHidden("ratings")) {
      rendered.push(
        buildRatingsLayer(
          s,
          info,
          objects.ratings,
          landscape,
          ageAlreadyShown,
          resolveRatings?.(s),
        ),
      );
    }
    for (const [idx, el] of (s.canvas?.elements ?? []).entries()) {
      if (!el?.id || el.hidden) continue;
      rendered.push(
        buildCustomElementLayer(el, idx, safeHex(s.accent, info.palette.accent), landscape),
      );
    }
  }

  const ordered = orderRenderedLayers(rendered, s.canvas?.order);
  const compositeLayers = ordered
    .map((item) => {
      const lx = (item.layer.x * w).toFixed(2);
      const ly = (item.layer.y * h).toFixed(2);
      const lw = (item.layer.width * w).toFixed(2);
      const lh = (item.layer.height * h).toFixed(2);
      return `<svg x="${lx}" y="${ly}" width="${lw}" height="${lh}" viewBox="0 0 ${item.viewBoxW} ${item.viewBoxH}" preserveAspectRatio="none" opacity="${item.opacity}">${item.innerSvg}</svg>`;
    })
    .join("");

  const compositeSvg = `<svg xmlns="http://www.w3.org/2000/svg" width="${w}" height="${h}" viewBox="0 0 ${w} ${h}">${baseInner}${compositeLayers}</svg>`;

  return {
    response: {
      base: svgData(baseSvg),
      width: w,
      height: h,
      tint: info.palette.tint,
      posterAccent: info.palette.accent,
      layers: ordered.map((item) => item.layer),
    },
    compositeSvg,
  };
}

function parseSettingsParam(query: URLSearchParams): Overlays {
  const raw = query.get("settings");
  if (!raw) return normalizeOverlays({});
  try {
    return normalizeOverlays(JSON.parse(raw) as Partial<Overlays>);
  } catch {
    return normalizeOverlays({});
  }
}

function extractKey(path: string, prefix: string): string {
  const raw = path.slice(prefix.length);
  try {
    return decodeURIComponent(raw);
  } catch {
    return raw;
  }
}

const mockRatings = [
  { id: "tmdb", label: "TMDB", mark: "TMDB", value: 8.6, scale: 10 },
  { id: "imdb", label: "IMDb", mark: "IMDb", value: 8.8, scale: 10 },
  { id: "tomatoes", label: "Rotten Tomatoes critics", mark: "RT", value: 93, scale: 100 },
  { id: "popcorn", label: "Rotten Tomatoes audience", mark: "RT Audience", value: 91, scale: 100 },
  { id: "metacritic", label: "Metacritic", mark: "MC", value: 89, scale: 100 },
  { id: "trakt", label: "Trakt", mark: "Trakt", value: 86, scale: 100 },
  { id: "letterboxd", label: "Letterboxd", mark: "LB", value: 4.2, scale: 5 },
  { id: "plugin:film-society:score", label: "Film Society", mark: "FS", value: 8.4, scale: 10 },
];

/** Offline editing fixtures. Production previews always use the Go renderer. */
export function createMetadataMock(
  posters: () => PosterProviderConfig | undefined,
  fanartConfigured: () => boolean,
) {
  let overlays = applyPresetById(normalizeOverlays({}), "frosted_notch");
  let cache: OverlayCacheStats = {
    memoryHits: 142,
    diskHits: 38,
    renders: 12,
    coalesced: 3,
    memoryEvictions: 0,
    diskEvictions: 0,
    diskErrors: 0,
    memoryBytes: 2_400_000,
    diskBytes: 18_600_000,
    memoryLimitBytes: 16 * 1024 * 1024,
    diskLimitBytes: 256 * 1024 * 1024,
    memoryEntries: 6,
    diskEntries: 24,
    inFlight: 0,
  };
  let ratings = {
    enabled: false,
    provider: "omdb",
    apiKey: "",
    backupProvider: "",
    backupApiKey: "",
    critic: "tomatoes",
    audience: "imdb",
    missing: "tmdb",
    cacheHours: 168,
  };
  const artwork = new Map<string, unknown>();

  return (
    method: string,
    path: string,
    body: unknown,
    query: URLSearchParams,
  ): Response | undefined => {
    const json = (v: unknown, status = 200) =>
      new Response(JSON.stringify(v), {
        status,
        headers: { "Content-Type": "application/json" },
      });
    const ratingSources = () =>
      mockRatings.filter(
        ({ id }) =>
          id === "tmdb" ||
          id.startsWith("plugin:") ||
          (ratings.enabled &&
            [
              ratings.apiKey && ratings.provider,
              ratings.backupApiKey && ratings.backupProvider,
            ].some(
              (provider) =>
                provider === "mdblist" ||
                (provider === "omdb" && ["imdb", "tomatoes", "metacritic"].includes(id)),
            )),
      );
    const defaultOrder = ratings.enabled
      ? [...new Set([ratings.critic, ratings.audience])]
      : ["tmdb"];
    const ratingLabelsFor = (s: Overlays) => {
      const available = ratingSources();
      const selected = (s.ratingSources ?? defaultOrder).flatMap((id) =>
        available.filter((source) => source.id === id),
      );
      return s.ratingStyle === "combined" && selected.length
        ? [
            (
              selected.reduce((sum, score) => sum + (score.value / score.scale) * 10, 0) /
              selected.length
            ).toFixed(1),
          ]
        : selected.map(({ mark, value, scale }) =>
            scale === 100
              ? `${mark} ${value}%`
              : `${mark} ${value}${s.hideDenominator ? "" : `/${scale}`}`,
          );
    };
    if (path === "/discovery/overlays/rating-sources") {
      return json({ sources: ratingSources(), defaultOrder } satisfies RatingSourceRegistry);
    }
    if (path === "/discovery/overlays/poster-sources") {
      const cfg = posters();
      const source = (id: string, label: string, configured: boolean, search = label) => ({
        id,
        label,
        configured,
        setup: `/services/overview?search=${encodeURIComponent(search)}`,
      });
      return json({
        order: cfg?.order ?? ["owner", "rpdb", "tmdb"],
        sources: [
          source("tmdb", "TMDB", true),
          source("tvdb", "TVDB", false, "TheTVDB"),
          source("fanart", "Fanart.tv", fanartConfigured()),
          source(
            "owner",
            "Your posters",
            cfg?.ownerEnabled !== false && !!cfg?.assetFolder,
            "PosterFlow",
          ),
          source("postersplus", "PostersPlus", !!cfg?.accounts?.postersplus?.enabled),
          source("xrdb", "XRDB", !!cfg?.accounts?.xrdb?.enabled),
          source("betterposters", "BetterPosters", !!cfg?.accounts?.betterposters?.enabled),
          source("rpdb", "RPDB", !!cfg?.accounts?.rpdb?.enabled),
          source("custom", "Custom posters", !!cfg?.accounts?.custom?.enabled),
          source("plugin:film-society", "Film Society", true),
        ],
      } satisfies PosterSourceRegistry);
    }
    if (path === "/discovery/overlays/fonts") {
      return json({
        fonts: [
          { id: "inter", label: "Inter", licence: "OFL-1.1" },
          { id: "barlowcondensed", label: "Barlow Condensed", licence: "OFL-1.1" },
          { id: "montserrat", label: "Montserrat", licence: "OFL-1.1" },
          { id: "oswald", label: "Oswald", licence: "OFL-1.1" },
          { id: "rubik", label: "Rubik", licence: "OFL-1.1" },
          { id: "spacegrotesk", label: "Space Grotesk", licence: "OFL-1.1" },
        ],
      });
    }
    if (path === "/discovery/overlays/settings") {
      if (method === "PUT") overlays = normalizeOverlays(body as Overlays);
      return json(overlays);
    }
    if (path === "/discovery/overlays/presets") {
      return json(STUDIO_PRESETS);
    }
    if (path === "/discovery/overlays/cache") {
      if (method === "DELETE") {
        cache = {
          ...cache,
          memoryBytes: 0,
          diskBytes: 0,
          memoryEntries: 0,
          diskEntries: 0,
        };
      }
      return json(cache);
    }
    if (path === "/discovery/ratings/settings") {
      if (method === "PUT") {
        const next = { ...ratings, ...(body as Partial<typeof ratings>) };
        const key = String(next.apiKey ?? "").trim();
        const resolvedKey = key === "[configured]" ? ratings.apiKey : key;
        if (next.enabled && !resolvedKey) {
          return json(
            { error: { code: "validation", message: "an owner API key is required" } },
            400,
          );
        }
        const backupKey = String(next.backupApiKey ?? "").trim();
        const resolvedBackup = backupKey === "[configured]" ? ratings.backupApiKey : backupKey;
        if (next.backupProvider && !resolvedBackup) {
          return json(
            { error: { code: "validation", message: "backup provider requires an API key" } },
            400,
          );
        }
        ratings = {
          ...next,
          apiKey: resolvedKey ? "[configured]" : "",
          backupApiKey: next.backupProvider && resolvedBackup ? "[configured]" : "",
        };
      }
      return json(ratings);
    }
    if (path.startsWith("/discovery/ratings/refresh/")) {
      return json(
        ratingSources()
          .filter(({ id }) => !id.startsWith("plugin:"))
          .map(({ id: source, value, scale }) => ({ source, value, scale })),
      );
    }
    if (path.startsWith("/discovery/overlays/artwork/")) {
      if (method === "PUT") artwork.set(path, body);
      return json(artwork.get(path) ?? { posters: [], backdrops: [] });
    }
    if (path.startsWith("/discovery/overlays/variants/")) {
      return json({ posters: [], backdrops: [] });
    }
    if (path.startsWith("/discovery/overlays/explain/")) {
      const key = extractKey(path, "/discovery/overlays/explain/");
      const s = resolveRuleSettings(
        parseSettingsParam(query),
        query.get("library") ?? "",
        query.get("client") ?? "",
      );
      const info = resolveTitle(key);
      const ratingLabels = ratingLabelsFor(s);
      const statusLabel = resolveRibbonLabel(s, info);
      const facts = {
        status: [statusLabel],
        quality: info.qualityTokens,
        ratings: ratingLabels,
        details: [`${info.year} · ${info.runtimeMinutes}m · ${info.contentRating}`],
      };
      const isEnabledFor = (layerKey: keyof typeof facts): boolean => {
        if (!s.enabled) return false;
        if (layerKey === "status") return s.status && s.ribbonShape !== "off";
        if (layerKey === "quality") return s.quality && s.qualityStyle !== "off";
        if (layerKey === "ratings") return s.ratings && s.ratingLayout !== "off";
        return s.details && s.ratingLayout !== "off";
      };
      const layers = (Object.keys(facts) as (keyof typeof facts)[]).map((layerKey) => {
        const active = isEnabledFor(layerKey);
        return {
          key: layerKey,
          state: !active ? "off" : facts[layerKey].length ? "ready" : "unavailable",
          labels: active ? facts[layerKey] : [],
          reason:
            layerKey === "quality"
              ? "Verified media stream tokens"
              : layerKey === "ratings" && s.ratingStyle === "combined" && ratingLabels[0]
                ? `Combined ${ratingLabels[0]} from selected rating sources`
                : "Catalogue metadata",
        };
      });
      return json({ labels: layers.flatMap((l) => l.labels), layers });
    }
    if (path.startsWith("/discovery/overlays/canvas/")) {
      const key = extractKey(path, "/discovery/overlays/canvas/");
      const s = parseSettingsParam(query);
      const aspect = query.get("aspect") === "landscape" ? "landscape" : "portrait";
      const built = buildCanvasPreview(
        s,
        key,
        aspect,
        query.get("library") ?? "",
        query.get("client") ?? "",
        ratingLabelsFor,
      );
      return json(built.response);
    }
    if (path === "/discovery/overlays/sample" || path.startsWith("/discovery/overlays/preview/")) {
      const key =
        path === "/discovery/overlays/sample"
          ? "sample"
          : extractKey(path, "/discovery/overlays/preview/");
      const s = parseSettingsParam(query);
      const aspect = query.get("aspect") === "landscape" ? "landscape" : "portrait";
      const built = buildCanvasPreview(
        s,
        key,
        aspect,
        query.get("library") ?? "",
        query.get("client") ?? "",
        ratingLabelsFor,
      );
      return new Response(built.compositeSvg, {
        headers: { "Content-Type": "image/svg+xml" },
      });
    }
    return undefined;
  };
}
