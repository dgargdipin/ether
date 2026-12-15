// The viewer portal (/ether/me) wears the same skin as the viewer's Vela, so
// the two look like one product. A skin is three colours (background, text,
// accent); the AppKit tokens the portal draws with are derived from them.
//
// Which skin: the owner's forced skin, else the one this viewer picked in
// Vela in this browser (Vela keeps it in localStorage on the same origin,
// "vela.pref.skin.<origin>.<viewer guid>"), else Vela's last pick in this
// browser, else the server's default skin. Without Vela on the server and
// without a stored pick, the portal keeps the console's own theme.
import { useEffect, useState } from "react";

// Vela's built-in skin documents and their swatches (internal/frontends/vela
// skins.go builtinSkinDocuments). Used when the release catalog is not
// installed; /vela/skins/catalog.json and installed skins take precedence.
const BUILTIN_SWATCHES: Record<string, string[]> = {
  cinematic: ["#0b0f17", "#eef4fb", "#6ee7df"],
  "cinematic-doc": ["#0b0f17", "#eef4fb", "#6ee7df"],
  mochi: ["#1b1524", "#f9eefb", "#f49ac2"],
  marquee: ["#130e0a", "#f8f0e5", "#f0b44c"],
  jellytwin: ["#101022", "#eef0fa", "#a855f7"],
  index: ["#0e1216", "#e5e9ef", "#94a3b8"],
  lounge: ["#171311", "#f4ece6", "#e08e6d"],
  latenight: ["#07090f", "#dce6f7", "#60a5fa"],
  kids: ["#132038", "#ffffff", "#fbbf24"],
  broadcast: ["#0c141d", "#e8f0f8", "#38bdf8"],
};

const COLOUR = /^#[0-9a-f]{6}$/i;
const SKIN_ID = /^[a-z][a-z0-9-]{0,31}$/;

type RGB = [number, number, number];

/** The Vela viewer id: ids.GUID(ids.User, id), the user kind (2) then the id, 16 hex digits each. */
export function viewerGuid(id: number): string {
  return "2".padStart(16, "0") + Math.trunc(id).toString(16).padStart(16, "0");
}

function storageGet(key: string): string | null {
  try {
    return localStorage.getItem(key);
  } catch {
    return null;
  }
}

/** The skin this viewer picked in Vela in this browser, if any. */
export function storedVelaSkin(origin: string, viewerId?: number): string {
  const keys: string[] = [];
  if (viewerId && viewerId > 0) keys.push(`vela.pref.skin.${origin}.${viewerGuid(viewerId)}`);
  keys.push("vela.pref.skin");
  for (const key of keys) {
    const value = storageGet(key);
    if (value && SKIN_ID.test(value)) return value;
  }
  return "";
}

type Appearance = {
  defaultSkinId?: string;
  force?: boolean;
  documents?: Array<{ id?: string; swatches?: unknown; url?: unknown }>;
  packs?: Array<{ id?: string; swatches?: unknown }>;
};

const SKIN_DOCUMENT_URL =
  /^\/vela\/v0\/appearance\/skins\/([a-z][a-z0-9-]{0,31})\/([0-9][0-9A-Za-z._-]{0,63})\.json$/;

export function skinAssetBase(id: string, appearance: Appearance | null): string {
  for (const entry of appearance?.documents ?? []) {
    if (entry?.id !== id || typeof entry.url !== "string") continue;
    const match = SKIN_DOCUMENT_URL.exec(entry.url);
    if (!match || match[0] !== entry.url || match[1] !== id) continue;
    const version = match[2];
    if (!version || version.includes("..") || /(?:\.|-|\.json)$/i.test(version)) continue;
    return `/vela/v0/appearance/skins/${id}/${version}/`;
  }
  return "";
}

/** Picks the skin: a forced one, else the viewer's, else the server default. */
export function chooseSkin(appearance: Appearance | null, stored: string): string {
  const fallback =
    appearance?.defaultSkinId && SKIN_ID.test(appearance.defaultSkinId)
      ? appearance.defaultSkinId
      : "";
  if (appearance?.force && fallback) return fallback;
  return stored || fallback;
}

function swatchList(v: unknown): string[] | null {
  // Background, text, accent, in that order. The server accepts other CSS
  // colour spellings in a skin ("rgb(...)", named colours), so a list whose
  // first three entries are not all #rrggbb is not used at all: dropping just
  // the unparsable entries would shift the remaining colours into the wrong
  // roles.
  if (!Array.isArray(v) || v.length < 3) return null;
  const out = v.slice(0, 3);
  return out.every((c): c is string => typeof c === "string" && COLOUR.test(c)) ? out : null;
}

/** The swatches of skin id from the installed skins, the release catalog, or the built-ins. */
export function skinSwatches(
  id: string,
  appearance: Appearance | null,
  catalog: { documents?: Array<{ id?: string; swatches?: unknown }> } | null,
): string[] | null {
  for (const list of [appearance?.documents, appearance?.packs, catalog?.documents]) {
    for (const entry of list ?? []) {
      if (entry?.id === id) {
        const s = swatchList(entry.swatches);
        if (s) return s;
      }
    }
  }
  return BUILTIN_SWATCHES[id] ?? null;
}

function rgb(hex: string, fallback: string): RGB {
  const n = parseInt((COLOUR.test(hex) ? hex : fallback).slice(1, 7), 16);
  return [(n >> 16) & 255, (n >> 8) & 255, n & 255];
}

function mix(a: RGB, b: RGB, t: number): RGB {
  const at = (x: number, y: number) => Math.round(x + (y - x) * t);
  return [at(a[0], b[0]), at(a[1], b[1]), at(a[2], b[2])];
}

function luminance([r, g, b]: RGB): number {
  const lin = (c: number) => {
    const s = c / 255;
    return s <= 0.03928 ? s / 12.92 : ((s + 0.055) / 1.055) ** 2.4;
  };
  return 0.2126 * lin(r) + 0.7152 * lin(g) + 0.0722 * lin(b);
}

const channel = (c: RGB) => c.join(" ");

/** The AppKit colour channels (--ch-*) for a skin, and whether it is a dark skin. */
export function skinTokens(swatches: string[]): { tokens: Record<string, string>; dark: boolean } {
  const [bgHex = "#000000", fgHex = "#ffffff", accentHex = "#888888"] = swatches;
  const bg = rgb(bgHex, "#000000");
  const fg = rgb(fgHex, "#ffffff");
  const accent = rgb(accentHex, "#888888");
  const dark = luminance(bg) < luminance(fg);
  const black: RGB = [0, 0, 0];
  const white: RGB = [255, 255, 255];
  const contrast = (a: RGB, b: RGB) => {
    const la = luminance(a);
    const lb = luminance(b);
    return (Math.max(la, lb) + 0.05) / (Math.min(la, lb) + 0.05);
  };
  const onAccent = [white, fg].reduce(
    (best, candidate) => (contrast(accent, candidate) > contrast(accent, best) ? candidate : best),
    bg,
  );
  const status = (c: RGB) => channel(mix(bg, c, 0.16));
  const tokens: Record<string, string> = {
    "--ch-bg": channel(bg),
    "--ch-bg-subtle": channel(mix(bg, fg, 0.03)),
    "--ch-surface": channel(mix(bg, fg, 0.05)),
    "--ch-surface-hover": channel(mix(bg, fg, 0.09)),
    "--ch-elevated": channel(mix(bg, fg, 0.08)),
    "--ch-overlay": channel(mix(bg, black, 0.5)),
    "--ch-fg": channel(fg),
    "--ch-fg-muted": channel(mix(fg, bg, 0.35)),
    "--ch-fg-subtle": channel(mix(fg, bg, 0.55)),
    "--ch-border": channel(mix(bg, fg, 0.14)),
    "--ch-border-strong": channel(mix(bg, fg, 0.24)),
    "--ch-border-subtle": channel(mix(bg, fg, 0.08)),
    "--ch-primary": channel(accent),
    "--ch-primary-hover": channel(mix(accent, dark ? white : black, 0.12)),
    "--ch-primary-active": channel(mix(accent, dark ? white : black, 0.22)),
    "--ch-primary-fg": channel(onAccent),
    "--ch-primary-subtle": channel(mix(bg, accent, 0.16)),
    "--ch-ring": channel(accent),
    "--ch-danger-subtle": status([220, 38, 38]),
    "--ch-warning-subtle": status([217, 119, 6]),
    "--ch-success-subtle": status([22, 163, 74]),
    "--ch-info-subtle": status([37, 99, 235]),
  };
  return { tokens, dark };
}

async function getJSON<T>(url: string): Promise<T | null> {
  try {
    const res = await fetch(url, { credentials: "same-origin" });
    return res.ok ? ((await res.json()) as T) : null;
  } catch {
    return null;
  }
}

export function useVelaSkinTheme(viewerId?: number): string {
  const [assetBase, setAssetBase] = useState("");
  useEffect(() => {
    if (typeof window === "undefined") return;
    const root = document.documentElement;
    const applied: string[] = [];
    const before = {
      dark: root.classList.contains("dark"),
      light: root.classList.contains("light"),
      scheme: root.style.colorScheme,
    };
    let cancelled = false;
    let appearance: Appearance | null = null;
    let catalog: { documents?: Array<{ id?: string; swatches?: unknown }> } | null = null;

    const clear = () => {
      for (const name of applied.splice(0)) root.style.removeProperty(name);
      root.classList.toggle("dark", before.dark);
      root.classList.toggle("light", before.light);
      root.style.colorScheme = before.scheme;
    };
    const apply = () => {
      const id = chooseSkin(appearance, storedVelaSkin(window.location.origin, viewerId));
      const swatches = id ? skinSwatches(id, appearance, catalog) : null;
      setAssetBase(id ? skinAssetBase(id, appearance) : "");
      clear();
      if (!swatches) return;
      const { tokens, dark } = skinTokens(swatches);
      for (const [name, value] of Object.entries(tokens)) {
        root.style.setProperty(name, value);
        applied.push(name);
      }
      root.classList.toggle("dark", dark);
      root.classList.toggle("light", !dark);
      root.style.colorScheme = dark ? "dark" : "light";
    };

    apply();
    void Promise.all([
      getJSON<Appearance>("/vela/v0/appearance"),
      getJSON<{ documents?: Array<{ id?: string; swatches?: unknown }> }>(
        "/vela/skins/catalog.json",
      ),
    ]).then(([a, c]) => {
      if (cancelled) return;
      appearance = a;
      catalog = c;
      apply();
    });
    // A pick made in Vela in another tab shows here at once.
    const onStorage = (e: StorageEvent) => {
      if (e.key === null || e.key.startsWith("vela.pref.skin")) apply();
    };
    window.addEventListener("storage", onStorage);
    return () => {
      cancelled = true;
      window.removeEventListener("storage", onStorage);
      clear();
    };
  }, [viewerId]);
  return assetBase;
}
