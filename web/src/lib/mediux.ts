import { t } from "../i18n";
import { apiFetch as rawApiFetch, ApiError } from "./api";

/**
 * Owner API for MediUX artwork sets (#1760). Shapes follow the agreed
 * MediUX console/backend contract; the backend owns matching and storage.
 */

export type MediuxSetType = "movie" | "show" | "collection" | "boxset";

export type MediuxAssetKind =
  "poster" | "backdrop" | "season_poster" | "title_card" | "logo" | "collection_poster";

export type MediuxSetCard = {
  setId: string;
  setType: MediuxSetType;
  title: string;
  creator: { username: string; avatarUrl?: string };
  languages?: string[];
  textless?: boolean;
  popularity?: number;
  dateUpdated?: string;
  counts: Partial<
    Record<
      "poster" | "backdrop" | "seasonPosters" | "titleCards" | "logo" | "collectionPosters",
      number
    >
  >;
  thumbs?: {
    kind: MediuxAssetKind;
    label: string;
    imageUrl: string;
    creatorUsername?: string;
    describeUrl?: string;
    placeholderUrl?: string;
  }[];
  application?: { id: string; autoSync: boolean; skipTitleOverlays: boolean };
};

export type MediuxImageSource = "automatic" | "tmdb" | "manual" | "mediux" | "upload";

export type MediuxAttribution = {
  creatorUsername: string;
  creatorURL?: string;
  setId?: string;
  setType?: MediuxSetType;
  revision?: string;
};

export type MediuxAsset = {
  id: string;
  setId: string;
  kind: MediuxAssetKind;
  targetKey?: string;
  targetLabel: string;
  creator?: MediuxSetCard["creator"];
  mediuxAttribution?: MediuxAttribution;
  seasonNumber?: number;
  episodeNumber?: number;
  imageUrl: string;
  fullUrl?: string;
  placeholderUrl?: string;
  titled?: boolean;
  allowed: boolean;
  reason?: string;
  current?: { imageUrl: string; source: MediuxImageSource };
  applied?: boolean;
};

export type MediuxPreview = {
  previewId: string;
  set: MediuxSetCard;
  sets?: MediuxSetCard[];
  assets: MediuxAsset[];
  syncAvailable: boolean;
};

export type MediuxAssetStatus = "applied" | "edited_after" | "reverted";

export type MediuxApplication = {
  id: string;
  setId: string;
  setType: MediuxSetType;
  creator: { username: string; avatarUrl?: string };
  title: string;
  appliedAt: string;
  dateUpdated?: string;
  autoSync: boolean;
  skipTitleOverlays: boolean;
  syncAvailable: boolean;
  assets: {
    assetId: string;
    kind: MediuxAssetKind;
    targetKey: string;
    targetLabel: string;
    creator?: MediuxSetCard["creator"];
    mediuxAttribution?: MediuxAttribution;
    imageUrl: string;
    status: MediuxAssetStatus;
  }[];
};

export type MediuxConflict = { assetId: string; reason: string };

export type MediuxSetsQuery = {
  targetKey: string;
  q?: string;
  creator?: string;
  language?: string;
  sort?: "popular" | "updated";
  cursor?: string;
};

/** Owner-facing text for each MediUX error code; the response body stays on the error. */
export function mediuxErrorText(code: string): string | null {
  switch (code) {
    case "invalid_input":
      return t("That doesn't look like a MediUX set link, set ID or YAML.");
    case "ambiguous_input":
      return t("That ID matches more than one kind of set. Choose which one you meant.");
    case "not_found":
      return t("MediUX has no set with that ID, or it was removed.");
    case "preview_expired":
      return t("This preview expired. Open the set again to refresh it.");
    case "unsupported_image":
      return t("MediUX sent an image Ether can't use.");
    case "limit_exceeded":
      return t("MediUX is limiting requests right now. Try again in a minute.");
    case "upstream_unavailable":
      return t("Can’t reach MediUX");
    case "edited_after":
      return t("An image changed after you previewed it. Nothing was overwritten.");
    case "forbidden":
      return t("You don't have permission to change artwork.");
    default:
      return null;
  }
}

async function apiFetch<T>(path: string, init?: RequestInit): Promise<T> {
  try {
    return await rawApiFetch<T>(path, init);
  } catch (err) {
    if (err instanceof ApiError) {
      const text = mediuxErrorText(err.code);
      if (text) err.message = text;
    }
    throw err;
  }
}

const BASE = "/artwork/mediux";
const json = (body: unknown): RequestInit => ({
  method: "POST",
  headers: { "Content-Type": "application/json" },
  body: JSON.stringify(body),
});

export const mediuxApi = {
  sets: (query: MediuxSetsQuery, signal?: AbortSignal) => {
    const params = new URLSearchParams();
    for (const [k, v] of Object.entries(query)) if (v) params.set(k, String(v));
    return apiFetch<{ sets: MediuxSetCard[] | null; nextCursor?: string | null }>(
      `${BASE}/sets?${params}`,
      { signal },
    );
  },
  preview: (
    body: { targetKey?: string; input: string; setType?: MediuxSetType },
    signal?: AbortSignal,
  ) => apiFetch<MediuxPreview>(`${BASE}/preview`, { ...json(body), signal }),
  apply: (body: {
    previewId: string;
    assetIds: string[];
    autoSync: boolean;
    skipTitleOverlays: boolean;
  }) =>
    apiFetch<{ application: MediuxApplication; conflicts?: MediuxConflict[] | null }>(
      `${BASE}/apply`,
      json(body),
    ),
  applications: (targetKey: string, signal?: AbortSignal) =>
    apiFetch<MediuxApplication[] | null>(
      `${BASE}/applications?targetKey=${encodeURIComponent(targetKey)}`,
      { signal },
    ),
  update: (id: string, body: { autoSync?: boolean; skipTitleOverlays?: boolean }) =>
    apiFetch<{ application: MediuxApplication }>(`${BASE}/applications/${encodeURIComponent(id)}`, {
      ...json(body),
      method: "PATCH",
    }),
  sync: (id: string) =>
    apiFetch<{
      application: MediuxApplication;
      preview: MediuxPreview | null;
      changed: number;
      changedAssetIds: string[];
      conflicts?: MediuxConflict[] | null;
    }>(`${BASE}/applications/${encodeURIComponent(id)}/sync`, json({})),
  revert: (id: string, assetIds?: string[]) =>
    apiFetch<{
      application: MediuxApplication;
      restored: number;
      conflicts?: MediuxConflict[] | null;
    }>(`${BASE}/applications/${encodeURIComponent(id)}/revert`, json({ assetIds: assetIds ?? [] })),
};

/** Set types offered when a pasted bare ID matches more than one kind of set. */
export function ambiguousSetTypes(err: unknown): MediuxSetType[] | null {
  if (!(err instanceof ApiError) || err.code !== "ambiguous_input") return null;
  const details = (err.body as { error?: { details?: { setTypes?: unknown } } } | null)?.error
    ?.details;
  const types = Array.isArray(details?.setTypes) ? details.setTypes : [];
  const known = types.filter((v): v is MediuxSetType =>
    ["movie", "show", "collection", "boxset"].includes(String(v)),
  );
  return known.length ? known : null;
}

/** Asset groups shown as checkboxes, in the order of the owner mockup. */
export const MEDIUX_GROUPS: readonly MediuxAssetKind[] = [
  "poster",
  "backdrop",
  "season_poster",
  "title_card",
  "logo",
  "collection_poster",
];

/**
 * Splits the single filter box into the API's filters: `textless`/`xx` is the
 * textless language, a two-letter code is a language, `@name` is a creator and
 * anything else is free text.
 */
export function parseSetFilter(input: string): Pick<MediuxSetsQuery, "q" | "creator" | "language"> {
  const out: Pick<MediuxSetsQuery, "q" | "creator" | "language"> = {};
  const words: string[] = [];
  for (const raw of input.trim().split(/\s+/)) {
    if (!raw) continue;
    const word = raw.toLowerCase();
    if (word === "textless" || word === "xx") out.language = "xx";
    else if (raw.startsWith("@") && raw.length > 1) out.creator = raw.slice(1);
    else if (!out.language && isLanguageCode(word)) out.language = word;
    else words.push(raw);
  }
  if (words.length) out.q = words.join(" ");
  return out;
}

function isLanguageCode(word: string): boolean {
  if (!/^[a-z]{2}$/.test(word)) return false;
  try {
    return new Intl.DisplayNames(["en"], { type: "language" }).of(word) !== word;
  } catch {
    return false;
  }
}

/** Pasted YAML has no MediUX set to go back to; the backend reports setId "0". */
export function isPastedSet(setId: string | number | null | undefined): boolean {
  return setId == null || String(setId) === "" || String(setId) === "0";
}

/**
 * An application is active while at least one of its images is still in place.
 * Images changed since (edited_after) belong to whoever changed them, so a
 * record with only those has nothing to restore or sync.
 */
export function applicationActive(app: MediuxApplication): boolean {
  return app.assets.some((a) => a.status === "applied");
}

/** List identity for an application's set: pasted YAML records stand alone. */
export function applicationSetKey(app: MediuxApplication): string {
  return isPastedSet(app.setId) ? `yaml:${app.id}` : `${app.setType}:${app.setId}`;
}

/**
 * One current application per set: the newest active record. Records with
 * nothing in place drop out, so they never read as Applied and never offer
 * restore or sync.
 */
export function currentApplications(apps: MediuxApplication[]): Map<string, MediuxApplication> {
  const out = new Map<string, MediuxApplication>();
  const time = (a: MediuxApplication) => Date.parse(a.appliedAt) || 0;
  apps.forEach((app) => {
    if (!applicationActive(app)) return;
    const key = applicationSetKey(app);
    const cur = out.get(key);
    // The server lists newest first, so the earlier record wins a tie.
    if (!cur || time(app) > time(cur)) out.set(key, app);
  });
  return out;
}

/** The image slot an asset fills; two assets in one slot would overwrite each other. */
export function assetSlot(a: MediuxAsset): string {
  return [a.kind, a.targetKey ?? a.targetLabel, a.seasonNumber ?? "", a.episodeNumber ?? ""].join(
    "|",
  );
}

/** Keep at most one chosen asset per slot, preferring ones already chosen. */
export function onePerSlot(assets: MediuxAsset[], wanted: Iterable<string>, keep?: Set<string>) {
  const want = new Set(wanted);
  const bySlot = new Map<string, string>();
  for (const a of assets) {
    if (!want.has(a.id)) continue;
    const slot = assetSlot(a);
    const cur = bySlot.get(slot);
    if (!cur || (keep?.has(a.id) && !keep.has(cur))) bySlot.set(slot, a.id);
  }
  return new Set(bySlot.values());
}
