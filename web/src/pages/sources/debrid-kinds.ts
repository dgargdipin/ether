import { useAppOptional } from "../../app-context";
import { useEffect, useState } from "react";
import { t } from "../../i18n";
import { api } from "../../lib/api";
import type { DebridKindInfo } from "../../lib/types";

/**
 * The debrid services Ether can stream from. The server's registry
 * (GET /status/debrid `kinds`) is the source of truth; this list only
 * stands in until that answers, or for a server too old to send it.
 */
export const FALLBACK_DEBRID_KINDS: DebridKindInfo[] = [
  {
    kind: "realdebrid",
    label: "Real-Debrid",
    tokenUrl: "https://real-debrid.com/apitoken",
    allowed: true,
  },
  { kind: "torbox", label: "TorBox", tokenUrl: "https://torbox.app/settings", allowed: true },
  { kind: "torrin", label: "Torrin", tokenUrl: "https://torrin.app/app/settings", allowed: true },
  {
    kind: "alldebrid",
    label: "AllDebrid",
    tokenUrl: "https://alldebrid.com/apikeys",
    allowed: true,
  },
  {
    kind: "premiumize",
    label: "Premiumize",
    tokenUrl: "https://www.premiumize.me/account",
    allowed: true,
  },
  {
    kind: "debridlink",
    label: "Debrid-Link",
    tokenUrl: "https://debrid-link.com/webapp/apikey",
    allowed: true,
  },
  {
    kind: "offcloud",
    label: "Offcloud",
    tokenUrl: "https://offcloud.com/#/account",
    allowed: true,
  },
  { kind: "debridge", label: "Debridge", needsBaseUrl: true, allowed: true },
  {
    kind: "easydebrid",
    label: "EasyDebrid",
    tokenUrl: "https://easydebrid.com/dashboard",
    capabilities: { cachedPlaybackOnly: true },
    allowed: true,
  },
  {
    kind: "debrider",
    label: "Debrider",
    tokenUrl: "https://debrider.app/auth/login",
    capabilities: { cachedPlaybackOnly: true },
    allowed: true,
  },
];

/** Server kinds win; an absent or empty list falls back. */
export function debridKindsFrom(
  server: DebridKindInfo[] | null | undefined,
  allowlist?: readonly string[] | null,
): DebridKindInfo[] {
  const kinds = server && server.length > 0 ? server : FALLBACK_DEBRID_KINDS;
  return allowlist
    ? kinds.map((info) => ({
        ...info,
        allowed: info.allowed !== false && allowlist.includes(info.kind),
      }))
    : kinds;
}

/** Kinds offered when adding an account (server policy may disallow some). */
export function addableKinds(kinds: DebridKindInfo[]): DebridKindInfo[] {
  return kinds.filter((k) => k.allowed !== false);
}

export function kindInfo(kinds: DebridKindInfo[], kind: string): DebridKindInfo | undefined {
  return kinds.find((k) => k.kind === kind);
}

export function kindLabel(kinds: DebridKindInfo[], kind: string): string {
  return kindInfo(kinds, kind)?.label ?? kind;
}

/** Options for a kind picker: addable kinds, plus the current one if disallowed since. */
export function kindOptions(
  kinds: DebridKindInfo[],
  current: string,
): { value: string; label: string }[] {
  const offered = addableKinds(kinds);
  const list = offered.some((k) => k.kind === current)
    ? offered
    : [...offered, ...kinds.filter((k) => k.kind === current)];
  return list.map((k) => ({ value: k.kind, label: k.label }));
}

export function debridPlaybackNote(info?: DebridKindInfo): string | undefined {
  return info?.capabilities?.cachedPlaybackOnly
    ? t("Plays cached torrents only. Uncached downloads are unavailable.")
    : undefined;
}

/**
 * One-line gallery copy. Kinds the console ships translations for use
 * them; a kind only the server knows shows its server blurb.
 */
export function debridBlurb(info: DebridKindInfo): string {
  const playbackNote = debridPlaybackNote(info);
  if (playbackNote) return playbackNote;
  switch (info.kind) {
    case "realdebrid":
      return t("Stream torrents Real-Debrid already has.");
    case "torbox":
      return t("Stream torrents TorBox already has.");
    case "torrin":
      return t("Stream torrents Torrin already has.");
    case "alldebrid":
      return t("Stream torrents AllDebrid already has.");
    case "premiumize":
      return t("Stream torrents Premiumize already has.");
    case "debridlink":
      return t("Stream torrents Debrid-Link already has.");
    case "offcloud":
      return t("Stream torrents Offcloud already has.");
    case "debridge":
      return t("Stream torrents Debridge already has.");
    default:
      return info.blurb || t("Stream torrents this service already has.");
  }
}

let kindsRequest: Promise<DebridKindInfo[]> | null = null;

function loadKinds(): Promise<DebridKindInfo[]> {
  if (!kindsRequest) {
    kindsRequest = api
      .debridStatus()
      .then((s) => debridKindsFrom(s?.kinds))
      .catch(() => FALLBACK_DEBRID_KINDS);
  }
  return kindsRequest;
}

/** The server's debrid kind registry (fallback list until it answers). */
export function useDebridKinds(): DebridKindInfo[] {
  const allowlist = useAppOptional()?.boot.debridKinds;
  const [kinds, setKinds] = useState<DebridKindInfo[]>(FALLBACK_DEBRID_KINDS);
  useEffect(() => {
    let live = true;
    void loadKinds().then((k) => {
      if (live) setKinds(k);
    });
    return () => {
      live = false;
    };
  }, []);
  return debridKindsFrom(kinds, allowlist);
}
