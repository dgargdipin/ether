import { apiFetch, WEB_PLAYER_CHANGED } from "./api";

export type WebPlayerID = "vela" | "jellyfin";
export type WebPlayer = { id: WebPlayerID; url: string };
export type WebPlayers = { available: boolean; players: WebPlayer[] };

export const webPlayerPreferenceKey = "ether.web-player";

/** The web player chosen beside the console's Watch button (Vela unless Jellyfin was picked). */
export function preferredWebPlayer(): WebPlayerID {
  try {
    return localStorage.getItem(webPlayerPreferenceKey) === "jellyfin" ? "jellyfin" : "vela";
  } catch {
    return "vela";
  }
}

/** The 32-hex item id Jellyfin uses for a rating key (kind Item = 1, then the key). */
export function itemGUID(ratingKey: string): string | undefined {
  if (!/^[1-9]\d{0,18}$/.test(ratingKey)) return undefined;
  const key = BigInt(ratingKey);
  if (key >= 1n << 63n) return undefined;
  return "0000000000000001" + key.toString(16).padStart(16, "0");
}

/** Opens a player with a one-time web code and an optional title. */
export async function openWebPlayer(id: WebPlayerID, item?: string): Promise<boolean> {
  let tab: Window | null = null;
  try {
    tab = window.open("about:blank", "_blank");
    if (!tab) return false;
    tab.opener = null;
    const result = await apiFetch<WebPlayers>(`/web-player?app=${id}`, {
      method: "POST",
      body: "{}",
    });
    const player = result.players.find((candidate) => candidate.id === id);
    if (!result.available || typeof player?.url !== "string" || !player.url.trim()) {
      if (result.available === false) window.dispatchEvent(new Event(WEB_PLAYER_CHANGED));
      throw new Error("Player unavailable");
    }
    const target = new URL(player.url, window.location.href);
    if (!["http:", "https:"].includes(target.protocol) || target.username || target.password)
      throw new Error("Invalid player address");
    const args = new URLSearchParams(target.hash.slice(1));
    args.set("console", window.location.origin + "/ether/");
    if (item && id === "jellyfin") args.set("item", item);
    target.hash = args.toString();
    tab.location.replace(target.href);
    return true;
  } catch {
    tab?.close();
    return false;
  }
}
