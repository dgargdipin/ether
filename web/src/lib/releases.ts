import { localized, t } from "../i18n";
import { apiFetch } from "./api";
import type {
  QualityProfile,
  ResolverTrace,
  ReleasePreferenceResult,
  ReleaseOrigin,
} from "./types";

/** Release console API (/ether/api/releases): search, pins, blocklist, history. */

export function releaseIndexerLabel(indexer: string, origin?: ReleaseOrigin): string {
  return origin ? t("{origin} via {indexer}", { origin: origin.label, indexer }) : indexer;
}

export const NOT_MEDIA_FILE_REASON = "Not a media file";

export function releaseReasonLabel(reason: string): string {
  if (reason === "Posted before the film was shown anywhere") {
    return t("Posted before the film was shown anywhere");
  }
  if (
    reason === "Posted before the film was released for home viewing. This copy is likely fake."
  ) {
    return t("Posted before the film was released for home viewing. This copy is likely fake.");
  }
  if (reason === "Could not check which files are in this copy") {
    return t("Could not check which files are in this copy");
  }
  if (reason === "This copy has no matching video file") {
    return t("This copy has no matching video file");
  }
  if (
    reason ===
    "A ready copy arrived while the first copy was being checked. Ether switched when the first copy could not be confirmed."
  ) {
    return t(
      "A ready copy arrived while the first copy was being checked. Ether switched when the first copy could not be confirmed.",
    );
  }
  const runtime = /^Runtime (\d+) min doesn’t match the expected (\d+) min$/.exec(reason);
  if (runtime) {
    return t("Runtime {actual} min doesn’t match the expected {expected} min", {
      actual: Number(runtime[1]),
      expected: Number(runtime[2]),
    });
  }
  if (reason === "Blocked for this title by the owner") {
    return t("Blocked for this title by the owner");
  }
  if (reason === "air date mismatch" || reason === "rejected: air date mismatch") {
    return t("The air date doesn’t match");
  }
  if (reason === NOT_MEDIA_FILE_REASON) {
    return t("Not a media file");
  }
  if (reason === "skipped: Always Usenet only uses Usenet") {
    return t("skipped: Always Usenet only uses Usenet");
  }
  if (
    reason === "3D copies require Play Version" ||
    reason === "skipped: 3D copies require Play Version"
  ) {
    return t("Choose this 3D copy in Play Version.");
  }
  return reason;
}

export function guideImportWarning(warning: string): string {
  const rule = /^Language rule left out \((.*)\)\.$/s.exec(warning)?.[1];
  return rule ? t("Language rule left out ({rule}).", { rule }) : warning;
}

export interface ReleaseInfo {
  stereo3d?: string;
  title?: string;
  edition?: string;
  year?: number;
  seasons?: number[] | null;
  episodes?: number[] | null;
  fullSeason?: boolean;
  height?: number;
  source?: string;
  videoCodec?: string;
  hdr10?: boolean;
  dolbyVision?: boolean;
  audioCodec?: string;
  atmos?: boolean;
  channels?: string;
  group?: string;
  languages?: string[] | null;
  proper?: boolean;
  repack?: boolean;
}

export interface Release {
  indexerId?: string;
  id: string;
  guid?: string;
  indexer: string;
  infoHash?: string;
  name: string;
  size: number;
  pubDate: string;
  grabs?: number;
  password?: boolean;
  info: ReleaseInfo;
  score: number;
}

export interface AddedNZB {
  vaultKey: string;
  duplicate: boolean;
  release: Release;
}

interface FormatMatch {
  id: string;
  name: string;
  score: number;
}

export interface HealthResult {
  releaseId: string;
  checkedAt: string;
  healthy: boolean;
  reason?: string;
  duration?: number;
  source: "check" | "verified" | "blocked" | "rejected";
  blocked?: boolean;
}

export interface ConsoleRelease {
  origin?: ReleaseOrigin;
  runtimeRejectionId?: string;
  titleBlocked?: boolean;
  preferences?: ReleasePreferenceResult;
  release: Release;
  score: number;
  formatScore: number;
  /** Present only when this profile rejected the custom format score. */
  minimumFormatScore?: number;
  customFormats?: FormatMatch[] | null;
  compatibility?: string;
  /** Why source routing moved this release (faster source, or the hedge). */
  route?: string;
  rejected: boolean;
  reason?: string;
  /** Position in the order Ether tries releases (the pin first); 0 when rejected. */
  rank?: number;
  winner?: boolean;
  blocked?: boolean;
  blockReason?: string;
  pinned?: boolean;
  health?: HealthResult | null;
}

type PinStatus = "" | "healthy" | "unhealthy" | "rejected" | "unavailable";
export type PinUpkeep = "ready" | "missing" | "unknown";

export interface Pin {
  origin?: ReleaseOrigin;
  titleKey: string;
  titleName: string;
  release: Release;
  note?: string;
  // Preferred, with fallback: normal ranking takes over when it cannot play.
  fallback?: boolean;
  pinnedAt: string;
  blocklistRemoved?: boolean;
  lastStatus?: PinStatus;
  lastReason?: string;
  lastCheckedAt?: string;
  // While the daily check is on, upkeep marks a pin it checks (a preferred
  // torrent pin), with what it last found.
  upkeep?: boolean;
  upkeepStatus?: PinUpkeep;
  upkeepCheckedAt?: string;
}

export type PinBatchItem =
  { key: string; releaseId: string } | { key: string; infoHash: string; name?: string };

export interface ConsoleSearch {
  runtimeConsensus?: { releaseMinutes: number; catalogueMinutes: number };
  titleKey: string;
  titleName: string;
  profile: string;
  cached: boolean;
  indexerStatus?: "failed" | "partial";
  searchedAt: string;
  duration: number;
  winner?: string;
  pin?: Pin | null;
  pinNote?: string;
  releases: ConsoleRelease[] | null;
}

export interface ConsoleSeasonPack {
  origin?: ReleaseOrigin;
  id: string;
  name: string;
  indexer: string;
  size: number;
  info: ReleaseInfo;
  score: number;
  formatScore: number;
  episodeReleases: Record<string, string>;
}

export interface ConsoleSeasonEpisode {
  key: string;
  season: number;
  episode: number;
  title: string;
  aired?: string;
  winner?: string;
  pin?: Pin | null;
  releases: ConsoleRelease[] | null;
}

export interface ConsoleSeasonSearch {
  pinSearch?: string;
  seasonKey: string;
  showKey?: string;
  titleName: string;
  season: number;
  profile: string;
  searchedAt: string;
  duration: number;
  partial?: boolean;
  packs: ConsoleSeasonPack[] | null;
  episodes: ConsoleSeasonEpisode[] | null;
}

export interface BlockEntry {
  releaseId: string;
  name?: string;
  indexer?: string;
  titleKey: string;
  titleName?: string;
  reason: string;
  source: "auto" | "owner";
  manual: boolean;
  health?: HealthResult;
  createdAt: string;
  updatedAt: string;
}

export interface HistoryRecord {
  origin?: ReleaseOrigin;
  played?: boolean;
  playbackDevice?: string;
  playbackReason?: string;
  kept?: boolean;
  id: number;
  at: string;
  titleKey: string;
  titleName: string;
  profile?: string;
  /** Max-height ceilings (configured profile / client cap / effective).
   * The configured value is presence-carrying: absent on pre-tracking
   * records (unknown), an explicit 0 means no ceiling ("Any"). */
  profileMaxHeight?: number;
  clientMaxHeight?: number;
  effectiveMaxHeight?: number;
  releaseId?: string;
  releaseName?: string;
  indexer?: string;
  size?: number;
  error?: string;
  failover?: boolean;
  pinned?: boolean;
  /** Who chose the release. Absent on older decisions. */
  chooser?: "auto" | "viewer";
  chosenVersion?: string;
  candidates: number;
  trace?: ResolverTrace | null;
}

export interface ChildTitle {
  key: string;
  type: string;
  title: string;
  season?: number;
  episode?: number;
  aired?: string;
  pinned?: boolean;
  fallback?: boolean;
}

interface ConsoleProfiles {
  default: string;
  profiles: string[];
  special: string[];
}

export type StarrApp = "radarr" | "sonarr";

/**
 * Media scopes (core.MediaAny/Movie/TV). Every profile serves exactly one
 * media; a client rule may leave it empty to apply to every media.
 */
export const MEDIA_ANY = "";
export const MEDIA_MOVIE = "movie";
export const MEDIA_TV = "tv";
export type ProfileMedia = typeof MEDIA_MOVIE | typeof MEDIA_TV;

/**
 * The media a profile can serve, in console order. Mirrors
 * core.ProfileMediaTypes; every media option in the console comes from
 * this list, so a new media (such as anime) is one more entry here.
 */
export const PROFILE_MEDIA: readonly ProfileMedia[] = [MEDIA_MOVIE, MEDIA_TV];

/** Whether a profile or rule scope applies when choosing for media ("" = unknown). */
export function mediaApplies(scope: string | undefined, media: string | undefined): boolean {
  if (!media) return true;
  return !scope || scope === media;
}

/** The media an import app's profiles describe. */
export function mediaTypeForApp(app: StarrApp): ProfileMedia {
  return app === "sonarr" ? MEDIA_TV : MEDIA_MOVIE;
}

/** The Starr app whose guide describes this media, or null for both. */
export function appForMedia(media: string | undefined): StarrApp | null {
  if (media === MEDIA_MOVIE) return "radarr";
  if (media === MEDIA_TV) return "sonarr";
  return null;
}

/** A TRaSH Guides or Profilarr (Dictionarry) quality profile offered for import. */
export interface TrashProfile {
  /** File/profile slug; what the import endpoints take. */
  id: string;
  trashId?: string;
  name: string;
  /** Plain text; never HTML. */
  description?: string;
  group?: number;
  /** The guide page (https://trash-guides.info or https://dictionarry.dev). */
  url?: string;
  scoreSet?: string;
  /** Formats the profile itself names. */
  formats: number;
  /** Formats its default-on groups add. */
  defaultFormats?: number;
}

/** The import picker's list; `warning` reports guide groups that failed to load. */
export interface TrashProfileList {
  items: TrashProfile[];
  warning?: string;
}

/** present: already saved; add: added by the import. */
type ImportFormatStatus = "present" | "add" | "unsupported" | "missing";

export interface ImportFormat {
  id: string;
  name: string;
  score: number;
  status: ImportFormatStatus;
  reason?: string;
}

/** A previewed import: the profile as it will be saved and its custom formats. */
export interface QualityDatabaseCheckResult {
  ok: boolean;
  profiles?: number;
  error?: string;
  id?: string;
  name?: string;
  repo?: string;
  branch?: string;
}

export interface QualityImportPlan {
  app: StarrApp;
  /** "trash", "dictionarry", or "" for pasted JSON. */
  source?: "trash" | "dictionarry" | "";
  database?: string;
  noSync?: boolean;
  /** Source profile id/slug used to fetch it. */
  profileId?: string;
  trashId?: string;
  /** The media the source app's profile describes. */
  mediaType?: ProfileMedia;
  /** Non-empty when the profile cannot be imported. A score shortfall is a warning. */
  unusable?: string;
  profile: QualityProfile;
  scoreSet?: string;
  formats: ImportFormat[];
  skippedQualities: string[];
  warnings: string[];
}

/** POST /releases/quality/sync: what the automatic guide sync changed. */
export interface QualitySyncReport {
  profilesUpdated: number;
  formatsAdded: number;
  formatsUpdated: number;
  formatsRemoved: number;
  warnings?: string[] | null;
}

/** A TRaSH or Profilarr (Dictionarry) profile by id, or pasted profile JSON. */
export type QualityImportSource = {
  app: StarrApp;
  source?: "trash" | "dictionarry";
  database?: string;
  sync?: boolean;
} & ({ profile: string; json?: undefined } | { json: string; profile?: undefined });

/** Profile names the server understands beside the configured ones. */
export const PROFILE_NONE = "none";
export const PROFILE_DOWNLOAD = "download";

function qs(params: Record<string, string | number | undefined | null>): string {
  const q = new URLSearchParams();
  for (const [k, v] of Object.entries(params))
    if (v !== undefined && v !== null && v !== "") q.set(k, String(v));
  const s = q.toString();
  return s ? `?${s}` : "";
}

const base = "/releases";
const post = <T>(path: string, body: unknown) =>
  apiFetch<T>(base + path, { method: "POST", body: JSON.stringify(body) });
const del = (path: string) => apiFetch<null>(base + path, { method: "DELETE" });

export interface SourceOverrideInput {
  key: string;
  mode: "prefer" | "only";
  magnet?: string;
  torrent?: string;
  mappings?: Record<string, string>;
}

export interface SourceOverridePreview {
  name: string;
  infoHash: string;
  files: { path: string; size: number }[];
  mappings: {
    key: string;
    title: string;
    path?: string;
    status: "mapped" | "missing" | "ambiguous";
  }[];
  canSave: boolean;
  notice?: string;
}

export interface SourceOverrideEntry {
  key: string;
  title: string;
  name: string;
  mode: SourceOverrideInput["mode"];
  infoHash: string;
  mapped: number;
  updatedAt: string;
}

export const releaseConsole = {
  sourceOverrides: async (signal?: AbortSignal) =>
    (await apiFetch<{ overrides: SourceOverrideEntry[] }>(`${base}/source-overrides`, { signal }))
      .overrides,
  previewSourceOverride: (input: SourceOverrideInput) =>
    post<SourceOverridePreview>("/source-overrides/preview", input),
  saveSourceOverride: (input: SourceOverrideInput) =>
    post<SourceOverrideEntry>("/source-overrides", input),
  removeSourceOverride: (key: string) => del(`/source-overrides/${encodeURIComponent(key)}`),
  profiles: (media?: string) =>
    apiFetch<ConsoleProfiles>(
      `${base}/profiles${media ? `?media=${encodeURIComponent(media)}` : ""}`,
    ),
  search: (key: string, opts: { profile?: string; fresh?: boolean } = {}, signal?: AbortSignal) =>
    apiFetch<ConsoleSearch>(
      `${base}/search${qs({ key, profile: opts.profile, fresh: opts.fresh ? 1 : undefined })}`,
      { method: "POST", signal },
    ),
  season: (
    target: { key?: string; show?: string; season?: number },
    opts: { profile?: string; fresh?: boolean } = {},
    signal?: AbortSignal,
  ) =>
    apiFetch<ConsoleSeasonSearch>(
      `${base}/season${qs({
        key: target.key,
        show: target.show,
        season: target.season,
        profile: opts.profile,
        fresh: opts.fresh ? 1 : undefined,
      })}`,
      { method: "POST", signal },
    ),
  children: async (key: string, signal?: AbortSignal) =>
    (
      await apiFetch<{ items: ChildTitle[] | null }>(
        `${base}/titles/${encodeURIComponent(key)}/children`,
        { method: "POST", signal },
      )
    ).items ?? [],
  addNzb: (key: string, file: File, name?: string) => {
    const form = new FormData();
    form.set("key", key);
    form.set("file", file);
    if (name?.trim()) form.set("name", name.trim());
    return apiFetch<AddedNZB>(`${base}/nzb`, { method: "POST", body: form });
  },
  checkHealth: (releaseId: string, key?: string) =>
    post<HealthResult>("/health", { releaseId, key: key ?? "" }),
  forget: (key: string) => post<{ ok: boolean }>("/forget", { key }),
  pins: async (signal?: AbortSignal) =>
    (await apiFetch<{ pins: Pin[] | null }>(`${base}/pins`, { signal })).pins ?? [],
  pin: (key: string, releaseId: string, note: string, fallback = false) =>
    post<Pin>("/pins", { key, releaseId, note, fallback }),
  pinByHash: (
    key: string,
    infoHash: string,
    opts: { name?: string; note?: string; fallback?: boolean } = {},
  ) =>
    post<Pin>("/pins", {
      key,
      infoHash: infoHash.trim(),
      ...(opts.name?.trim() ? { name: opts.name.trim() } : {}),
      note: opts.note ?? "",
      fallback: opts.fallback ?? false,
    }),
  pinBatch: async (pins: PinBatchItem[], note: string, fallback = false, pinSearch?: string) =>
    (await post<{ pins: Pin[] | null }>("/pins/batch", { pins, note, fallback, pinSearch })).pins ??
    [],
  unpin: (key: string) => del(`/pins/${encodeURIComponent(key)}`),
  blocklist: async (
    params: { key?: string; source?: string; q?: string; limit?: number; offset?: number },
    signal?: AbortSignal,
  ) => {
    const res = await apiFetch<{ items: BlockEntry[] | null; total: number }>(
      `${base}/blocklist${qs(params)}`,
      { signal },
    );
    return { items: res.items ?? [], total: res.total ?? 0 };
  },
  block: (body: {
    releaseId: string;
    key?: string;
    reason: string;
    name?: string;
    indexer?: string;
  }) => post<BlockEntry>("/blocklist", body),
  unblock: (releaseId: string) => del(`/blocklist/${encodeURIComponent(releaseId)}`),
  blockBadRelease: (body: { key: string; releaseId: string; name?: string }) =>
    apiFetch<unknown>(`${base}/bad-release`, { method: "POST", body: JSON.stringify(body) }),
  allowRuntimeRelease: (key: string, id: string) =>
    del(`/runtime-rejections/${encodeURIComponent(key)}/${encodeURIComponent(id)}`),
  setTitleBlock: (key: string, body: { releaseId: string; name?: string; blocked: boolean }) =>
    apiFetch<null>(`${base}/title-blocks/${encodeURIComponent(key)}`, {
      method: "PUT",
      body: JSON.stringify(body),
    }),
  history: async (
    params: { key?: string; limit?: number; offset?: number },
    signal?: AbortSignal,
  ) => {
    const res = await apiFetch<{ items: HistoryRecord[] | null; total: number }>(
      `${base}/history${qs(params)}`,
      { signal },
    );
    return { items: res.items ?? [], total: res.total ?? 0 };
  },
  historyEntry: (id: number) => apiFetch<HistoryRecord>(`${base}/history/${id}`),
  presets: async (signal?: AbortSignal) =>
    (await apiFetch<{ items: QualityProfile[] | null }>(`${base}/presets`, { signal })).items ?? [],
  trashProfiles: (app: StarrApp, signal?: AbortSignal) =>
    apiFetch<TrashProfileList>(`${base}/trash/${app}/profiles`, { signal }),
  dictionarryProfiles: (
    app: StarrApp,
    databaseOrSignal?: string | AbortSignal,
    maybeSignal?: AbortSignal,
  ) => {
    const database = typeof databaseOrSignal === "string" ? databaseOrSignal : undefined;
    const signal = typeof databaseOrSignal === "string" ? maybeSignal : databaseOrSignal;
    return apiFetch<TrashProfileList>(`${base}/dictionarry/${app}/profiles${qs({ database })}`, {
      signal,
    });
  },
  checkQualityDatabase: (repo: string, branch?: string, signal?: AbortSignal) =>
    apiFetch<QualityDatabaseCheckResult>(`${base}/quality-databases/check`, {
      method: "POST",
      body: JSON.stringify({ repo, ...(branch ? { branch } : {}) }),
      signal,
    }),
  previewImport: (source: QualityImportSource, signal?: AbortSignal) =>
    apiFetch<QualityImportPlan>(`${base}/quality-import/preview`, {
      method: "POST",
      body: JSON.stringify(source),
      signal,
    }),
  importProfile: (source: QualityImportSource, name: string) =>
    post<{ name: string; formatsAdded: number }>("/quality-import", { ...source, name }),
  /** Run the automatic guide sync once and return what it changed. */
  syncQuality: () => post<QualitySyncReport>("/quality/sync", {}),
};

const BASE32_ALPHABET = "ABCDEFGHIJKLMNOPQRSTUVWXYZ234567";

/**
 * Normalize a 40-char hex or 32-char base32 BitTorrent v1 info hash, a
 * urn:btih: reference or a magnet link to lower-case 40-char hex; returns ""
 * for anything else.
 */
export function normalizeInfoHash(raw: string): string {
  const trimmed = raw.trim();
  if (/^magnet:/i.test(trimmed)) {
    const query = trimmed.slice("magnet:".length);
    for (const xt of new URLSearchParams(query).getAll("xt")) {
      if (!/^urn:btih:/i.test(xt)) continue;
      const hash = normalizeBareInfoHash(xt.slice("urn:btih:".length));
      if (hash) return hash;
    }
    return "";
  }
  return normalizeBareInfoHash(trimmed.replace(/^urn:btih:/i, ""));
}

function normalizeBareInfoHash(raw: string): string {
  const s = raw.trim();
  if (/^[0-9a-fA-F]{40}$/.test(s)) return s.toLowerCase();
  if (!/^[A-Za-z2-7]{32}$/.test(s)) return "";
  const upper = s.toUpperCase();
  let bits = 0;
  let value = 0;
  let hex = "";
  for (let i = 0; i < upper.length; i++) {
    const idx = BASE32_ALPHABET.indexOf(upper[i]!);
    if (idx < 0) return "";
    value = (value << 5) | idx;
    bits += 5;
    if (bits >= 8) {
      bits -= 8;
      hex += ((value >> bits) & 0xff).toString(16).padStart(2, "0");
    }
  }
  return hex.length === 40 ? hex : "";
}

/** Whether parsed release info has known video/audio quality details. */
export function hasReleaseQuality(info: ReleaseInfo | undefined): boolean {
  return Boolean(
    info && ((info.height ?? 0) > 0 || info.source || info.videoCodec || info.audioCodec),
  );
}

/** "WEB-DL 1080p" for an imported quality gate such as "webdl-1080"; DVD has no resolution. */
export function qualityGateLabel(gate: string): string {
  const [source = "", height = ""] = gate.split("-");
  const name = SOURCES[source] ?? source;
  return source === "dvd" ? name : `${name} ${height === "2160" ? "4K" : `${height}p`}`;
}

/** "4K", "1080p", or "SD" for unknown heights. */
function resolutionLabel(info: ReleaseInfo | undefined): string {
  const h = info?.height ?? 0;
  if (h >= 2160) return "4K";
  if (h > 0) return `${h}p`;
  return "SD";
}

const SOURCES: Record<string, string> = {
  remux: "Remux",
  bluray: "Blu-ray",
  webdl: "WEB-DL",
  webrip: "WEBRip",
  hdtv: "HDTV",
  dvd: "DVD",
  screener: "Screener",
  cam: "CAM",
};

/** "4K Remux · HEVC · TrueHD Atmos" from parsed release info. */
export function qualityLabel(info: ReleaseInfo | undefined): string {
  if (!info) return t("Unknown");
  const parts = [resolutionLabel(info)];
  if (info.source && SOURCES[info.source]) parts[0] += ` ${SOURCES[info.source]}`;
  if (info.videoCodec) parts.push(info.videoCodec.toUpperCase());
  if (info.audioCodec)
    parts.push(
      `${info.audioCodec.toUpperCase()}${info.channels ? ` ${info.channels}` : ""}${info.atmos ? " Atmos" : ""}`,
    );
  return parts.join(" · ");
}

/** Dynamic range badge text, or "" for SDR. */
export function rangeLabel(info: ReleaseInfo | undefined): string {
  if (info?.dolbyVision && info?.hdr10) return "DV · HDR10";
  if (info?.dolbyVision) return "Dolby Vision";
  if (info?.hdr10) return "HDR10";
  return "";
}

/** Whole days since a release was posted, or null when unknown. */
export function ageDays(pubDate: string | undefined, now: Date = new Date()): number | null {
  if (!pubDate) return null;
  const ms = new Date(pubDate).getTime();
  if (!Number.isFinite(ms) || new Date(pubDate).getUTCFullYear() < 1971) return null;
  return Math.max(0, Math.floor((now.getTime() - ms) / 86400000));
}

export const PIN_STATUS_LABEL = localized<Record<Exclude<PinStatus, "">, string>>(() => ({
  healthy: t("Playing"),
  unhealthy: t("Failing"),
  rejected: t("Not playable here"),
  unavailable: t("Check failed"),
}));

export const PIN_UPKEEP_LABEL = localized<Record<PinUpkeep, string>>(() => ({
  ready: t("Ready"),
  missing: t("Missing"),
  unknown: t("Unknown"),
}));
