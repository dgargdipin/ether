/**
 * Links into the Recommendations designer (/recommendations). The designer
 * reads ?page=<page key> (and ?row=<row id> to open that row's drawer), and
 * ?add=collection:<id> to start a new row from a collection.
 */
import type { CollectionSpec } from "./contract";
import type { PageSummary } from "./pages";

/** The page key of a library's rows tab: "library:<id>/<tab>". */
export function libraryPageKey(libraryId: number, tabKey: string): string {
  return `library:${libraryId}/${tabKey}`;
}

/** The designer at one page, with one row's drawer open when rowId is set. */
export function designerHref(page: string, rowId?: string): string {
  const q = new URLSearchParams({ page });
  if (rowId) q.set("row", rowId);
  return `/recommendations?${q}`;
}

/** The designer at one page, adding this collection directly to the page's draft. */
export function designerAddCollectionHref(page: string, collectionId: string): string {
  return `/recommendations?${new URLSearchParams({ page, add: `collection:${collectionId}` })}`;
}

/** The designer at a library's rows tab. */
export function libraryRowsHref(libraryId: number, tabKey: string): string {
  return designerHref(libraryPageKey(libraryId, tabKey));
}

/** The designer's New row drawer with this collection as the source; it asks which page. */
export function addToPageHref(
  collectionId: string,
  context?: { viewer: string; page?: string; position?: string },
): string {
  return choosePageHref(`collection:${collectionId}`, context);
}

/** Choose a page before staging one row for each selected collection. */
export function addCollectionsToPageHref(
  ids: string[],
  context?: { viewer: string; page?: string; position?: string },
): string {
  return choosePageHref(`collections:${ids.map(encodeURIComponent).join(",")}`, context);
}

function choosePageHref(
  add: string,
  context?: { viewer: string; page?: string; position?: string },
): string {
  const params = new URLSearchParams({ add });
  const viewer = context?.viewer ?? recommendationContext()?.viewer;
  if (viewer) params.set("editing", String(viewer));
  if (context?.page && context.position) {
    params.set("fromPage", context.page);
    params.set("position", context.position);
  }
  return `/recommendations?${params}`;
}

export function collectionIdsFromAddParam(add: string): string[] {
  try {
    return [
      ...new Set(
        add.slice("collections:".length).split(",").filter(Boolean).map(decodeURIComponent),
      ),
    ];
  } catch {
    return [];
  }
}

/** The designer's New row drawer with a row source preselected (a plugin list); it asks which page. */
export function addRowHref(sourceKind: string): string {
  return choosePageHref(sourceKind);
}

const LIVE_ROW_KINDS = new Set([
  "live",
  "live-now",
  "live-favourites",
  "live-for-you",
  "live-trending",
  "live-popular",
  "live-top-rated",
  "live-new",
  "live-news",
  "live-events",
  "live-sports",
  "live-kids",
  "live-music",
  "live-talk",
]);

export function isLiveRowKind(kind: string): boolean {
  return LIVE_ROW_KINDS.has(kind);
}

const HOME_ONLY_ETHER_ROWS = new Set([
  "featured-banner",
  "newly-available-episodes",
  "rediscover",
  "year-in-review",
  "playlists",
]);
const SHOW_ONLY_ETHER_ROWS = new Set([
  "up-next",
  "airing-today",
  "new-episodes",
  "season-premieres",
]);
const CROSS_LIBRARY_ETHER_ROWS = new Set([
  "continue",
  "favorites",
  "recently-added",
  "popular-here",
]);

/** Whether a Recommendations page can show this collection as a row. */
export function pageFitsCollection(
  page: PageSummary,
  spec: Partial<Pick<CollectionSpec, "id" | "mediaType" | "rowPluginId" | "sources">>,
): boolean {
  if (page.key === "home") return true;
  if (spec.rowPluginId) return page.pluginId === spec.rowPluginId;
  const srcKind = spec.sources?.[0]?.kind;
  const rowKind = srcKind?.startsWith("ether-row:")
    ? srcKind.slice("ether-row:".length)
    : spec.id?.startsWith("ether-row-")
      ? spec.id.slice("ether-row-".length).split("--")[0]
      : undefined;
  const catalogue = page.catalogue ?? (Boolean(page.mediaType) && !page.pluginId);
  if (rowKind) {
    if (HOME_ONLY_ETHER_ROWS.has(rowKind) || isLiveRowKind(rowKind)) return false;
    if (SHOW_ONLY_ETHER_ROWS.has(rowKind)) {
      return catalogue && (!page.mediaType || page.mediaType === "show");
    }
    if (CROSS_LIBRARY_ETHER_ROWS.has(rowKind)) {
      return true;
    }
    return catalogue;
  }
  if (!catalogue) return false;
  return (
    !spec.mediaType ||
    spec.mediaType === "mixed" ||
    !page.mediaType ||
    page.mediaType === spec.mediaType
  );
}

const contextKey = "ether.recommendations.last-editor";

export function recommendationContext(): { page: string; viewer: number | null } | null {
  try {
    return JSON.parse(sessionStorage.getItem(contextKey) ?? "null");
  } catch {
    return null;
  }
}

export function rememberRecommendationContext(page: string, viewer: number | null) {
  try {
    sessionStorage.setItem(contextKey, JSON.stringify({ page, viewer }));
  } catch {
    // The editor still works when browser storage is unavailable.
  }
}
