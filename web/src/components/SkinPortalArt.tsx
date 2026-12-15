import { useEffect, useState, type CSSProperties } from "react";

export type PortalArtItem = {
  src: string;
  left?: string;
  right?: string;
  top?: string;
  bottom?: string;
  width: string;
  height?: string;
  rotate: number;
  opacity: number;
  motion?: "float" | "twinkle" | "sway";
  fit?: "cover" | "fill";
  small: boolean;
};

export type PortalArt = { background?: string; art: PortalArtItem[] };

const FILE = /^(?=.{1,128}$)[A-Za-z0-9][A-Za-z0-9._-]*\.(svg|png|jpe?g|webp)$/i;
const LENGTH = /^-?\d{1,4}(\.\d{1,3})?(px|%|vw|vh)$|^0$/;
const MOTIONS = new Set(["float", "twinkle", "sway"]);
const MAX_ITEMS = 24;

function length(value: unknown): string | undefined {
  if (typeof value === "number" && Number.isFinite(value))
    return `${Math.max(-2000, Math.min(2000, value))}px`;
  return typeof value === "string" && LENGTH.test(value) ? value : undefined;
}

function file(value: unknown): string | undefined {
  return typeof value === "string" && FILE.test(value) && !value.includes("..") ? value : undefined;
}

function clamp(value: unknown, low: number, high: number, fallback: number): number {
  return typeof value === "number" && Number.isFinite(value)
    ? Math.max(low, Math.min(high, value))
    : fallback;
}

export function parsePortalArt(raw: unknown): PortalArt | null {
  if (!raw || typeof raw !== "object" || Array.isArray(raw)) return null;
  const doc = raw as { background?: unknown; art?: unknown };
  const art: PortalArtItem[] = [];
  for (const entry of Array.isArray(doc.art) ? doc.art.slice(0, MAX_ITEMS) : []) {
    if (!entry || typeof entry !== "object") continue;
    const fields = entry as Record<string, unknown>;
    const src = file(fields.src);
    const width = length(fields.width);
    if (!src || !width) continue;
    const item: PortalArtItem = {
      src,
      width,
      rotate: clamp(fields.rotate, -180, 180, 0),
      opacity: clamp(fields.opacity, 0, 1, 1),
      small: fields.small === true,
    };
    for (const side of ["left", "right", "top", "bottom", "height"] as const) {
      const value = length(fields[side]);
      if (value) item[side] = value;
    }
    if (typeof fields.motion === "string" && MOTIONS.has(fields.motion))
      item.motion = fields.motion as PortalArtItem["motion"];
    if (fields.fit === "cover" || fields.fit === "fill") item.fit = fields.fit;
    art.push(item);
  }
  const background = file(doc.background);
  if (!background && art.length === 0) return null;
  return background ? { background, art } : { art };
}

const CSS = `.ether-skin-art{position:fixed;inset:0;z-index:0;pointer-events:none;overflow:hidden;background-size:cover;background-position:center}
.ether-skin-art img{position:absolute;pointer-events:none;user-select:none;object-fit:contain}
@media (max-width:1023px){.ether-skin-art img[data-wide]{display:none}}
@keyframes ether-skin-float{0%,100%{translate:0 0}50%{translate:0 -10px}}
@keyframes ether-skin-twinkle{0%,100%{opacity:var(--o)}50%{opacity:calc(var(--o)*.45)}}
@keyframes ether-skin-sway{0%,100%{rotate:calc(var(--r) - 4deg)}50%{rotate:calc(var(--r) + 4deg)}}
.ether-skin-art img[data-motion=float]{animation:ether-skin-float 6s ease-in-out infinite}
.ether-skin-art img[data-motion=twinkle]{animation:ether-skin-twinkle 3.2s ease-in-out infinite}
.ether-skin-art img[data-motion=sway]{animation:ether-skin-sway 5s ease-in-out infinite}
@media (prefers-reduced-motion:reduce){.ether-skin-art img{animation:none!important}}`;

export function SkinPortalArt({ base }: { base: string }) {
  const [art, setArt] = useState<PortalArt | null>(null);
  useEffect(() => {
    const request = new AbortController();
    fetch(`${base}portal.json`, { credentials: "same-origin", signal: request.signal })
      .then((res) => (res.ok ? res.json() : null))
      .then((raw) => {
        if (!request.signal.aborted) setArt(parsePortalArt(raw));
      })
      .catch(() => undefined);
    return () => request.abort();
  }, [base]);
  if (!art) return null;
  const style: CSSProperties = art.background
    ? { backgroundImage: `url("${base}${art.background}")` }
    : {};
  return (
    <div className="ether-skin-art" style={style} aria-hidden="true" data-testid="skin-portal-art">
      <style>{CSS}</style>
      {art.art.map((item, idx) => (
        <img
          key={idx}
          src={`${base}${item.src}`}
          alt=""
          draggable={false}
          data-motion={item.motion}
          data-wide={item.small ? undefined : ""}
          style={
            {
              left: item.left,
              right: item.right,
              top: item.top,
              bottom: item.bottom,
              width: item.width,
              height: item.height,
              opacity: item.opacity,
              rotate: `${item.rotate}deg`,
              objectFit: item.fit,
              "--o": String(item.opacity),
              "--r": `${item.rotate}deg`,
            } as CSSProperties
          }
        />
      ))}
    </div>
  );
}
