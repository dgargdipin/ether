import { toast } from "@braedonsaunders/appkit-ui";
import { type CSSProperties, useEffect, useState } from "react";
import { apiFetch } from "../lib/api";

/** The occasion a seasons plugin (Seasonal Themes) decorates this page with. */
export interface Season {
  pluginId: string;
  id: string;
  name: string;
  accent?: string;
  css?: string;
  greeting?: string;
  key: string;
}

const REFRESH_MS = 30 * 60 * 1000;
/** Window event a viewer's theme choice fires; detail is the new Season or null. */
export const SEASON_CHANGED = "ether:season-changed";
/** Window event fired when plugin changes may have updated the active season. */
export const SEASON_REFRESH = "ether:season-refresh";
const GREETED_KEY = "ether.season.greeted";

/**
 * Ether owns the layer; the plugin's CSS only styles `.ether-season::before`
 * and `::after`. The layer is never clickable, sits below the page header
 * (`--season-top`), hides while a video plays and stands still for viewers
 * who ask for reduced motion. Placed after plugin CSS so overrides always win.
 */
const BASE_CSS = `.ether-season{position:fixed!important;inset:0!important;pointer-events:none!important;z-index:40!important;overflow:hidden!important;contain:strict!important}
.ether-season::before,.ether-season::after{pointer-events:none!important}
.ether-season[data-playing]{display:none!important}
@media (prefers-reduced-motion:reduce){.ether-season::before,.ether-season::after{animation:none!important}}
@media print{.ether-season{display:none!important}}`;

async function fetchSeason(portalToken: string | undefined): Promise<Season | null> {
  if (portalToken === undefined) {
    const res = await apiFetch<{ season: Season | null }>("/season");
    return res.season ?? null;
  }
  if (!portalToken) return null;
  const res = await fetch("/ether/api/me/season", {
    headers: { Authorization: `Bearer ${portalToken}` },
  });
  if (!res.ok) return null;
  const data = (await res.json()) as { season?: Season | null };
  return data.season ?? null;
}

/** Height of the sticky page header the decoration hangs below. */
function headerBottom(): number {
  for (const el of Array.from(document.querySelectorAll("header"))) {
    const r = el.getBoundingClientRect();
    if (r.height > 0 && r.top <= 1 && r.bottom > 0 && r.width >= window.innerWidth * 0.5) {
      return Math.min(Math.round(r.bottom), 160);
    }
  }
  return 0;
}

/**
 * SeasonLayer draws the active seasonal decoration and greets once a day.
 * Pass `portalToken` on the viewer portal; omit it in the owner console.
 */
export function SeasonLayer({ portalToken }: { portalToken?: string }) {
  const [season, setSeason] = useState<Season | null>(null);
  const [top, setTop] = useState(0);
  const [playing, setPlaying] = useState(false);

  useEffect(() => {
    let alive = true;
    const load = () => {
      fetchSeason(portalToken)
        .then((s) => alive && setSeason(s))
        .catch(() => alive && setSeason(null));
    };
    load();
    const timer = window.setInterval(load, REFRESH_MS);
    const onVisible = () => document.visibilityState === "visible" && load();
    document.addEventListener("visibilitychange", onVisible);
    const onChanged = (e: Event) => setSeason((e as CustomEvent<Season | null>).detail ?? null);
    window.addEventListener(SEASON_CHANGED, onChanged);
    if (portalToken === undefined) window.addEventListener(SEASON_REFRESH, load);
    return () => {
      alive = false;
      window.clearInterval(timer);
      document.removeEventListener("visibilitychange", onVisible);
      window.removeEventListener(SEASON_CHANGED, onChanged);
      if (portalToken === undefined) window.removeEventListener(SEASON_REFRESH, load);
    };
  }, [portalToken]);

  useEffect(() => {
    if (!season) return;
    const measure = () => setTop(headerBottom());
    measure();
    const timer = window.setInterval(measure, 1500);
    window.addEventListener("resize", measure);
    const onMedia = () =>
      setPlaying(Array.from(document.querySelectorAll("video")).some((v) => !v.paused && !v.ended));
    for (const type of ["play", "playing", "pause", "ended", "emptied"]) {
      document.addEventListener(type, onMedia, true);
    }
    return () => {
      window.clearInterval(timer);
      window.removeEventListener("resize", measure);
      for (const type of ["play", "playing", "pause", "ended", "emptied"]) {
        document.removeEventListener(type, onMedia, true);
      }
    };
  }, [season]);

  useEffect(() => {
    if (!season?.greeting) return;
    try {
      if (localStorage.getItem(GREETED_KEY) === season.key) return;
      localStorage.setItem(GREETED_KEY, season.key);
    } catch {
      return; // Without storage the greeting would repeat on every load.
    }
    toast(season.greeting);
  }, [season]);

  if (!season?.css) return null;
  return (
    <>
      <style data-ether-season={season.id}>{`${season.css}\n${BASE_CSS}`}</style>
      <div
        className="ether-season"
        aria-hidden="true"
        data-season={season.id}
        data-playing={playing ? "" : undefined}
        style={
          {
            "--season-top": `${top}px`,
            ...(season.accent ? { "--season-accent": season.accent } : {}),
          } as CSSProperties
        }
      />
    </>
  );
}
