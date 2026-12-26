import { Film, Folder, ListFilter, Tv, Plug, Layers, ListVideo } from "lucide-react";
import { textOf } from "../../lib/extend";
import type { CatalogueSource, Library } from "./api";
import { PluginIcon } from "../../components/PluginIcon";
import { getLocale, t, tn } from "../../i18n";

export function SourceIcon({ source, size = 18 }: { source: CatalogueSource; size?: number }) {
  const Icon =
    source.group === "folder"
      ? Folder
      : source.group === "collection"
        ? Layers
        : source.group === "list"
          ? ListVideo
          : source.group === "plugin"
            ? Plug
            : source.group === "iptv" || source.mediaTypes[0] === "show"
              ? Tv
              : Film;
  return (
    <PluginIcon
      src={source.logo}
      size={size}
      fallback={<Icon size={18} aria-hidden />}
      className="shrink-0 object-contain"
    />
  );
}

export function LibrarySourceIcon({ library, size = 18 }: { library: Library; size?: number }) {
  const Icon =
    library.mediaType === "home-video" || library.sources?.some((id) => id.startsWith("folder:"))
      ? Folder
      : library.source === "plugin"
        ? Plug
        : library.source === "catalogue"
          ? ListFilter
          : library.mediaType === "show"
            ? Tv
            : Film;
  return (
    <PluginIcon
      src={library.logo}
      size={size}
      fallback={<Icon size={size} aria-hidden />}
      className="shrink-0 object-contain"
    />
  );
}

export function sourceOwner(source: CatalogueSource) {
  return source.group === "builtin"
    ? t("Included with Ether")
    : t("From {plugin}", { plugin: source.owner });
}

export function sourceName(source: CatalogueSource) {
  if (source.descriptor) return textOf(source.descriptor.label);
  if (source.group === "collection") return t("From a collection");
  if (source.id === "manual") return t("Manual titles");
  if (source.group !== "stremio") return source.name;
  return source.mediaTypes[0] === "show"
    ? t("{name} TV shows", { name: source.name })
    : t("{name} movies", { name: source.name });
}
export function sourceLabel(source: CatalogueSource) {
  const name = sourceName(source);
  return source.group === "builtin" ||
    source.group === "folder" ||
    source.group === "arr" ||
    source.group === "iptv" ||
    source.selectable ||
    !source.owner
    ? name
    : source.group === "plugin" && source.owner.toLowerCase().includes(name.toLowerCase())
      ? source.owner
      : `${source.owner} · ${name}`;
}

export function catalogueGroups(sources: CatalogueSource[]) {
  const groups = new Map<string, CatalogueSource[]>();
  for (const source of sources) {
    const key = source.pluginId ?? source.id;
    groups.set(key, [...(groups.get(key) ?? []), source]);
  }
  return [...groups.values()].map((entries) => {
    const first = entries[0]!;
    const failed = entries.filter(
      (s) => s.health === "error" || s.health === "attention" || Boolean(s.lastError),
    );
    const perListError =
      entries.length > 1 && failed.length > 0
        ? failed.map((s) => `${sourceName(s)}: ${s.lastError || t("Needs attention")}`).join("; ")
        : failed.find((s) => s.lastError)?.lastError;
    return {
      ...first,
      logo: entries.find((entry) => entry.logo)?.logo,
      id: first.pluginId ?? first.id,
      name: first.owner,
      entries,
      health:
        failed.length > 0
          ? failed.length < entries.length
            ? "attention"
            : "error"
          : entries.every((s) => s.health === "unknown")
            ? "unknown"
            : "ok",
      lastError: perListError,
      libraries: [
        ...new Map(entries.flatMap((s) => s.libraries).map((lib) => [lib.id, lib])).values(),
      ],
    };
  });
}

type SyncCounts = { itemCount?: number; listed?: number; limit?: number };

const formatCount = (n: number) => new Intl.NumberFormat(getLocale()).format(n);

/** The last sync stopped at the plugin's "Titles per list" limit. */
export function catalogueCapped(source: SyncCounts): boolean {
  return Boolean(source.limit && (source.listed ?? 0) >= source.limit);
}

/** "248 of 2,000 titles synced", or "248 titles" when every listed title synced. */
export function catalogueCountLabel(source: SyncCounts): string {
  const count = source.itemCount ?? 0;
  const listed = source.listed ?? 0;
  return listed > count
    ? t("{count} of {listed} titles synced", {
        count: formatCount(count),
        listed: formatCount(listed),
      })
    : tn(count, "{count} title", "{count} titles");
}

/** Says a sync was cut off at its limit and where to raise it; empty otherwise. */
export function catalogueCapNote(source: SyncCounts & { id?: string }): string {
  if (source.id?.startsWith("list:")) {
    return catalogueCapped(source)
      ? t("Only the first {limit} titles in this list sync.", {
          limit: formatCount(source.limit ?? 0),
        })
      : "";
  }
  if (source.id === "tvdb") {
    return catalogueCapped(source)
      ? t("TheTVDB lists the first {limit} shows.", { limit: formatCount(source.limit ?? 0) })
      : "";
  }
  return catalogueCapped(source)
    ? t(
        "Only the first {limit} titles in this list sync. Raise Titles per list in the plugin's limits to sync more.",
        {
          limit: formatCount(source.limit ?? 0),
        },
      )
    : "";
}

export function tvdbSourceError(message?: string) {
  if (message === "Enter a TheTVDB API key.") return t("Enter a TheTVDB API key.");
  if (message === "TheTVDB rejected the API key.") return t("TheTVDB rejected the API key.");
  return t("Could not load TheTVDB.");
}

export function iptvSourceCounts(
  source: Pick<CatalogueSource, "itemCount" | "listed" | "unmatched" | "kindCounts">,
  mediaType?: string,
): { titles: number; matched: number; unmatched: number; listed: number } | null {
  if (source.kindCounts) {
    if (mediaType && source.kindCounts[mediaType]) {
      const entry = source.kindCounts[mediaType];
      return {
        titles: entry.titles ?? entry.matched,
        matched: entry.matched,
        unmatched: entry.unmatched,
        listed: entry.listed,
      };
    }
    const entries = Object.values(source.kindCounts);
    if (entries.length > 0) {
      return entries.reduce<{ titles: number; matched: number; unmatched: number; listed: number }>(
        (acc, entry) => ({
          titles: acc.titles + (entry.titles ?? entry.matched),
          matched: acc.matched + entry.matched,
          unmatched: acc.unmatched + entry.unmatched,
          listed: acc.listed + entry.listed,
        }),
        { titles: 0, matched: 0, unmatched: 0, listed: 0 },
      );
    }
  }
  if (source.itemCount !== undefined || source.listed || source.unmatched) {
    return {
      titles: source.itemCount ?? 0,
      matched: source.itemCount ?? 0,
      unmatched: source.unmatched ?? 0,
      listed: source.listed ?? 0,
    };
  }
  return null;
}

export function iptvStatusLabel(
  source: Pick<CatalogueSource, "itemCount" | "listed" | "unmatched" | "kindCounts">,
  mediaType?: string,
): string {
  const counts = iptvSourceCounts(source, mediaType);
  if (!counts) return t("Waiting to index");
  const titles = tn(counts.titles, "{count} title", "{count} titles");
  if (counts.unmatched > 0) {
    const unmatched = tn(counts.unmatched, "{count} unmatched entry", "{count} unmatched entries");
    return `${titles} · ${unmatched}`;
  }
  return titles;
}

export function iptvSourceError(message?: string): string {
  switch (message) {
    case "This IPTV provider no longer exists":
      return t("This IPTV provider no longer exists");
    case "This IPTV provider is turned off":
      return t("This IPTV provider is turned off");
    case "Turn on Use for movies & shows for this IPTV provider":
      return t("Turn on Use for movies & shows for this IPTV provider");
    case "Provider unavailable; retry scheduled":
      return t("Provider unavailable; retry scheduled");
    default:
      return message ?? "";
  }
}
