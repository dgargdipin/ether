/**
 * Host service clients for Ether plugins (SPEC §5.1.5, §5.2, §5.3).
 *
 * In hosted mode (QuickJS on wazero), calls go through the synchronous `ether`
 * and `__ether_host` globals provided by internal/plugins/wasm.
 * In sidecar mode (remote HTTP or tunnel), calls go over HTTP to
 * `/ether/plugin-host/*` authenticated with `X-Ether-Plugin-Credential`.
 */

import type { BadgeEntry, BadgeTitleRef, BadgeUsage, EventCorrelation, MaybePromise, RuntimeLimits } from "./types.ts";
import type { ArchiveMember } from "./kit.ts";

export type { BadgeEntry, BadgeTitleRef, BadgeUsage };

export interface HostFetchRequest {
  httpBasicAuth?: import("./types.ts").HTTPBasicAuth;
  /** Bounded by the call deadline. Timeout throws an error with code "timeout". */
  timeoutMs?: number;
  method?: string;
  url: string;
  headers?: Record<string, string>;
  body?: string;
  bodyBase64?: string;
  /** Optional host or wildcard (`*.example.org`) patterns (within granted network hosts) that may keep credentials and headers across redirects. Never applies across HTTPS -> HTTP downgrades. */
  keepHeadersOnRedirect?: string[];
}

export interface HostFetchResponse {
  status: number;
  headers: Record<string, string>;
  body: string;
  bodyBase64?: string;
}

export interface HostFetchManyOptions {
  /** Maximum in-flight requests for this batch (default 8, clamped by host to 1..8). */
  concurrency?: number;
}

export interface HostFetchError {
  code: string;
  message: string;
}

/**
 * One ordered entry returned by `http.fetchMany`. Successful items carry the
 * same `{ status, headers, body, bodyBase64? }` fields as `http.fetch`
 * (including non-2xx HTTP status codes); failed items carry `error`.
 */
export type HostFetchManyResult =
  | (HostFetchResponse & { error?: undefined })
  | {
      status?: undefined;
      headers?: undefined;
      body?: undefined;
      bodyBase64?: undefined;
      error: HostFetchError;
    };

export const DefaultFetchManyConcurrency = 8;
export const MaxFetchManyConcurrency = 8;
export const MaxFetchManyRequests = 64;
export const DefaultMaxFetchPerHost = 6;

export interface HashRequest {
  url: string;
  algo: "sha256" | "sha1" | "md5";
  expectSize?: number;
  /** Optional request headers; values may include `{secret:<name>}` placeholders. Follow redirects only within the same origin, strict same-site subdomains, or `keepHeadersOnRedirect`. */
  headers?: Record<string, string>;
  /** Optional host or wildcard (`*.example.org`) patterns (within granted network hosts) that may keep credentials and headers across redirects. Never applies across HTTPS -> HTTP downgrades. */
  keepHeadersOnRedirect?: string[];
}
export interface HashResult { pending?: boolean; retryInMs?: number; size?: number; sha256?: string; sha1?: string; md5?: string }

export const MinDataReadBytes = 8 * 1024 * 1024;
export const MaxDataReadBytes = 512 * 1024 * 1024;
export const MaxArchiveReadItems = 4096;

export const MaxPosterBadgeSets = 4;
export const MaxBadgeEntriesPerCall = 500;
export const MaxBadgeLabelsPerTitle = 3;
export const MaxBadgeLabelLen = 16;
export const PosterBadgeQuotaTitles = 200_000;
export const MAX_KIND_VISIBLE_IDS = 500;
export const HEADER_VIEWER_TOKEN = "X-Ether-Viewer-Token";
export const HEADER_PAIRING_TOKEN = "X-Ether-Pairing-Token";
export const HEADER_RESOLVE_TOKEN = "X-Ether-Resolve-Token";
export const HEADER_ORIGIN = "X-Ether-Origin";
export const HEADER_IDEMPOTENCY_KEY = "X-Ether-Idempotency-Key";

export const DefaultAICompletePerMin = 20;
export const DefaultAISearchCompletePerMin = 10;
export const MaxAIMessages = 20;
export const MaxAIInputBytes = 32 * 1024;
export const MaxAISchemaBytes = 32 * 1024;
export const DefaultAIMaxTokens = 1024;
export const MaxAIMaxTokens = 4096;
export const DefaultAITimeoutMs = 30_000;
export const MaxAITimeoutMs = 30_000;
export const DefaultAISearchTimeoutMs = 20_000;
export const MaxAISearchTimeoutMs = 20_000;
export const MaxAISearchQueryBytes = 1000;
export const MaxAIResponseBytes = 64 * 1024;

export interface AIMessage {
  role: "system" | "user" | "assistant";
  content: string;
}

export interface AICompleteRequest {
  messages: AIMessage[];
  /** Optional JSON Schema object for structured output; the host extracts JSON and validates it before returning. External $ref URLs are rejected. */
  schema?: Record<string, unknown>;
  /** Output token cap (default 1024, max 4096). */
  maxTokens?: number;
  /** Optional sampling temperature in [0, 2]; ignored safely by providers/models that forbid it. */
  temperature?: number;
  /** Optional tighter timeout in milliseconds (clamped to 30000 on background/action routes, 20000 on search routes, and the call deadline). */
  timeoutMs?: number;
  /** Viewer search text when calling ai.complete on a search route under permissions.ai: "complete+search". Required on adapter search routes without a URL query param (e.g. GraphQL) and used for normalized per-query caching. */
  searchQuery?: string;
}

export interface AICompleteResponse<T = unknown> {
  /** Assistant reply text (with reasoning blocks stripped). When `schema` was given, holds compact canonical JSON. */
  text: string;
  /** Validated JSON value returned when `schema` was provided. */
  json?: T;
}

export const DefaultMediaProbePerMin = 60;
export const MediaProbeTimeoutMs = 10_000;

/** Container metadata summary returned by `media.probe(source)`. */
export interface MediaProbeResult {
  durationSec: number;
  container: string;
  width: number;
  height: number;
  sizeBytes: number;
}

export interface DataRange { offset: number; length: number }
export interface ArchiveReadItem { member: number; offset: number; length: number }
export interface ArchiveReadResult { index: number; member: number; size: number; body: Uint8Array }
export interface FetchCacheRequest {
  /** Defaults to 10 minutes (also the ceiling on viewer and request paths). In a job, schedule, or background context, may extend up to the calling job's remaining deadline. Timeout throws an error with code "timeout". */
  timeoutMs?: number;
  url: string;
  headers?: Record<string, string>;
  /** Optional host or wildcard (`*.example.org`) patterns (within granted network hosts) that may keep credentials and headers across redirects. Never applies across HTTPS -> HTTP downgrades. */
  keepHeadersOnRedirect?: string[];
  libraryKey: string;
  name: string;
  /** Exact path of one stored or deflated file in a remote ZIP, including ZIP64. For jobs, schedules, and background calls. Requires byte ranges and a strong ETag or Last-Modified date. Omit Range and If-Range when using member. */
  member?: string;
  /** Continue an incomplete download, including per-range progress, when the server supports ranges and validators still match. */
  resume?: boolean;
  /** Defaults to 1. Jobs, schedules, and background calls can request 1–6 concurrent byte ranges, sharing the host's limit of 6 per origin. Supports one explicit HTTP byte range. */
  connections?: number;
}
export interface FetchCacheResult { blob: string; size: number; crc32: string; md5: string; sha1: string; status: number }
export interface ArchiveExtractOptions { libraryKey?: string; name?: string }
export interface ArchiveExtractResult { ref: string; size: number; sha1: string; md5: string; crc32: string }
/** Output size/format for cache.rasterize; a zero dimension keeps the SVG aspect ratio and each dimension is host-bounded at 2048. */
export interface RasterizeOptions { width?: number; height?: number; format?: "png" | "jpeg" }
export interface RasterizeResult { blob: string; contentType: string; width: number; height: number; size: number }

const B64_ALPHABET = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/";
const B64_TABLE = (() => {
  const t = new Int8Array(128).fill(-1);
  for (let i = 0; i < B64_ALPHABET.length; i++) {
    t[B64_ALPHABET.charCodeAt(i)] = i;
  }
  return t;
})();

function checkDataRange(r: DataRange): void {
  if (
    !Number.isSafeInteger(r.offset) ||
    r.offset < 0 ||
    !Number.isSafeInteger(r.length) ||
    r.length <= 0 ||
    r.length > MaxDataReadBytes
  ) {
    throw new Error(`Data range needs nonnegative offset and length 1..${MaxDataReadBytes}`);
  }
}

function checkArchiveReads(reads: ArchiveReadItem[]): void {
  if (!Array.isArray(reads) || reads.length === 0 || reads.length > MaxArchiveReadItems) {
    throw new Error(`archive.read takes 1..${MaxArchiveReadItems} reads`);
  }
  let total = 0;
  for (let i = 0; i < reads.length; i++) {
    const item = reads[i]!;
    if (!Number.isSafeInteger(item.member) || item.member < 0) {
      throw new Error("archive.read member index must be a nonnegative integer");
    }
    checkDataRange(item);
    total += item.length;
    if (total > MaxDataReadBytes) {
      throw new Error(`archive.read requested bytes exceed maximum readBytes ceiling (${MaxDataReadBytes})`);
    }
  }
}

function checkRasterizeOptions(opts?: RasterizeOptions): void {
  if (!opts) return;
  for (const dim of [opts.width, opts.height]) {
    if (dim !== undefined && (!Number.isSafeInteger(dim) || dim < 0 || dim > 2048)) {
      throw new Error("cache.rasterize width and height must be within 0..2048");
    }
  }
  if (opts.format !== undefined && opts.format !== "png" && opts.format !== "jpeg") {
    throw new Error("cache.rasterize format must be png or jpeg");
  }
}

function checkPartIndex(partIndex: number | undefined): void {
  if (partIndex !== undefined && (!Number.isSafeInteger(partIndex) || partIndex < 0)) {
    throw new Error("stream url: partIndex must be a non-negative integer");
  }
}

export function normalizeStreamUrlOptions(
  partIndexOrOpts?: number | import("./types.ts").StreamUrlOptions,
): import("./types.ts").StreamUrlOptions {
  if (partIndexOrOpts === undefined) return {};
  if (typeof partIndexOrOpts === "number") {
    checkPartIndex(partIndexOrOpts);
    return { partIndex: partIndexOrOpts };
  }
  if (partIndexOrOpts === null || typeof partIndexOrOpts !== "object" || Array.isArray(partIndexOrOpts)) {
    throw new Error("stream url: options must be a partIndex integer or { partIndex?, source?, fallback?, absolute?, wait? }");
  }
  checkPartIndex(partIndexOrOpts.partIndex);
  if (partIndexOrOpts.source !== undefined) {
    if (typeof partIndexOrOpts.source !== "string") {
      throw new Error("stream url: source must be a string");
    }
    if (partIndexOrOpts.source !== "" && partIndexOrOpts.source.trim() === "") {
      throw new Error("stream url: source must not be blank");
    }
  }
  if (partIndexOrOpts.fallback !== undefined && (typeof partIndexOrOpts.fallback !== "boolean" || (partIndexOrOpts.fallback && !partIndexOrOpts.source))) {
    throw new Error("stream url: fallback must be a boolean and requires a source");
  }
  if (partIndexOrOpts.absolute !== undefined && typeof partIndexOrOpts.absolute !== "boolean") {
    throw new Error("stream url: absolute must be a boolean");
  }
  const out: import("./types.ts").StreamUrlOptions = {};
  if (partIndexOrOpts.deviceName !== undefined) {
    if (typeof partIndexOrOpts.deviceName !== "string") {
      throw new Error("stream url: deviceName must be a string");
    }
    out.deviceName = partIndexOrOpts.deviceName;
  }
  if (partIndexOrOpts.partIndex !== undefined) out.partIndex = partIndexOrOpts.partIndex;
  if (partIndexOrOpts.source) out.source = partIndexOrOpts.source;
  if (partIndexOrOpts.fallback) out.fallback = true;
  if (partIndexOrOpts.absolute) out.absolute = true;
  if (partIndexOrOpts.wait !== undefined) {
    const seconds = partIndexOrOpts.wait?.maxSeconds;
    if (typeof seconds !== "number" || !Number.isSafeInteger(seconds) || seconds <= 0) {
      throw new Error("stream url: wait.maxSeconds must be a positive integer");
    }
    out.wait = { maxSeconds: seconds };
  }
  return out;
}

function encodeData(data: Uint8Array): string {
  const parts: string[] = [];
  for (let i = 0; i < data.length; i += 3) {
    const n = (data[i]! << 16) | ((data[i + 1] ?? 0) << 8) | (data[i + 2] ?? 0);
    parts.push(
      B64_ALPHABET[(n >>> 18) & 63]! +
        B64_ALPHABET[(n >>> 12) & 63]! +
        (i + 1 < data.length ? B64_ALPHABET[(n >>> 6) & 63] : "=") +
        (i + 2 < data.length ? B64_ALPHABET[n & 63] : "="),
    );
  }
  return parts.join("");
}

let sharedTextEncoder: TextEncoder | undefined;
let sharedTextDecoder: TextDecoder | undefined;

export function encodeText(text: string): Uint8Array {
  if (text.length === 0) return new Uint8Array(0);
  const g = globalThis as unknown as GlobalEtherBindings;
  if (typeof g.__ether_text_encode === "function") {
    return new Uint8Array(g.__ether_text_encode(text));
  }
  if (typeof TextEncoder === "function") {
    sharedTextEncoder ??= new TextEncoder();
    return sharedTextEncoder.encode(text);
  }
  const bytes: number[] = [];
  for (let i = 0; i < text.length; i++) {
    let cp = text.charCodeAt(i);
    if (cp >= 0xd800 && cp <= 0xdbff && i + 1 < text.length) {
      const lo = text.charCodeAt(i + 1);
      if (lo >= 0xdc00 && lo <= 0xdfff) {
        cp = 0x10000 + ((cp - 0xd800) << 10) + (lo - 0xdc00);
        i++;
      } else {
        cp = 0xfffd;
      }
    } else if (cp >= 0xd800 && cp <= 0xdfff) {
      cp = 0xfffd;
    }
    if (cp <= 0x7f) {
      bytes.push(cp);
    } else if (cp <= 0x7ff) {
      bytes.push(0xc0 | (cp >> 6), 0x80 | (cp & 0x3f));
    } else if (cp <= 0xffff) {
      bytes.push(0xe0 | (cp >> 12), 0x80 | ((cp >> 6) & 0x3f), 0x80 | (cp & 0x3f));
    } else {
      bytes.push(
        0xf0 | (cp >> 18),
        0x80 | ((cp >> 12) & 0x3f),
        0x80 | ((cp >> 6) & 0x3f),
        0x80 | (cp & 0x3f),
      );
    }
  }
  return new Uint8Array(bytes);
}

export function decodeText(bytes: ArrayBuffer | ArrayBufferView): string {
  if (bytes.byteLength === 0) return "";
  const g = globalThis as unknown as GlobalEtherBindings;
  if (typeof g.__ether_text_decode === "function") {
    return g.__ether_text_decode(bytes);
  }
  if (typeof TextDecoder === "function") {
    sharedTextDecoder ??= new TextDecoder("utf-8", { ignoreBOM: true });
    return sharedTextDecoder.decode(bytes);
  }
  const u8 = ArrayBuffer.isView(bytes)
    ? new Uint8Array(bytes.buffer, bytes.byteOffset, bytes.byteLength)
    : new Uint8Array(bytes);
  let out = "";
  let i = 0;
  while (i < u8.length) {
    const b0 = u8[i]!;
    if (b0 <= 0x7f) {
      let end = i + 1;
      while (end < u8.length && end - i < 4096 && u8[end]! <= 0x7f) end++;
      out += String.fromCharCode(...u8.subarray(i, end));
      i = end;
    } else if (b0 >= 0xc2 && b0 <= 0xdf) {
      const b1 = u8[i + 1];
      if (b1 !== undefined && b1 >= 0x80 && b1 <= 0xbf) {
        out += String.fromCharCode(((b0 & 0x1f) << 6) | (b1 & 0x3f));
        i += 2;
      } else {
        out += "\ufffd";
        i++;
      }
    } else if (b0 >= 0xe0 && b0 <= 0xef) {
      const b1 = u8[i + 1];
      const lo = b0 === 0xe0 ? 0xa0 : 0x80;
      const hi = b0 === 0xed ? 0x9f : 0xbf;
      if (b1 === undefined || b1 < lo || b1 > hi) {
        out += "\ufffd";
        i++;
      } else {
        const b2 = u8[i + 2];
        if (b2 === undefined || b2 < 0x80 || b2 > 0xbf) {
          out += "\ufffd";
          i += 2;
        } else {
          out += String.fromCharCode(((b0 & 0x0f) << 12) | ((b1 & 0x3f) << 6) | (b2 & 0x3f));
          i += 3;
        }
      }
    } else if (b0 >= 0xf0 && b0 <= 0xf4) {
      const b1 = u8[i + 1];
      const lo = b0 === 0xf0 ? 0x90 : 0x80;
      const hi = b0 === 0xf4 ? 0x8f : 0xbf;
      if (b1 === undefined || b1 < lo || b1 > hi) {
        out += "\ufffd";
        i++;
      } else {
        const b2 = u8[i + 2];
        if (b2 === undefined || b2 < 0x80 || b2 > 0xbf) {
          out += "\ufffd";
          i += 2;
        } else {
          const b3 = u8[i + 3];
          if (b3 === undefined || b3 < 0x80 || b3 > 0xbf) {
            out += "\ufffd";
            i += 3;
          } else {
            const cp = (((b0 & 0x07) << 18) | ((b1 & 0x3f) << 12) | ((b2 & 0x3f) << 6) | (b3 & 0x3f)) - 0x10000;
            out += String.fromCharCode(0xd800 + (cp >> 10), 0xdc00 + (cp & 0x3ff));
            i += 4;
          }
        }
      }
    } else {
      out += "\ufffd";
      i++;
    }
  }
  return out;
}

/** Decode a base64 string (for example a frontend request's bodyBase64) to bytes. */
export function decodeBase64(text: string): Uint8Array {
  return decodeData({ bodyBase64: text });
}

function decodeData(r: { bodyBase64: string }): Uint8Array {
  const text = r.bodyBase64;
  if (text.length === 0) return new Uint8Array(0);
  const g = globalThis as unknown as GlobalEtherBindings;
  if (typeof g.__ether_b64_decode === "function") {
    return new Uint8Array(g.__ether_b64_decode(text));
  }
  const len = text.length;
  if ((len & 3) !== 0) throw new Error("Invalid base64 host result");
  const pad = text.charCodeAt(len - 1) === 61 ? (text.charCodeAt(len - 2) === 61 ? 2 : 1) : 0;
  const out = new Uint8Array(((len * 3) >> 2) - pad);
  const mainEnd = pad > 0 ? len - 4 : len;
  let pos = 0;
  for (let i = 0; i < mainEnd; i += 4) {
    const c0 = text.charCodeAt(i);
    const c1 = text.charCodeAt(i + 1);
    const c2 = text.charCodeAt(i + 2);
    const c3 = text.charCodeAt(i + 3);
    const b0 = c0 < 128 ? B64_TABLE[c0]! : -1;
    const b1 = c1 < 128 ? B64_TABLE[c1]! : -1;
    const b2 = c2 < 128 ? B64_TABLE[c2]! : -1;
    const b3 = c3 < 128 ? B64_TABLE[c3]! : -1;
    if ((b0 | b1 | b2 | b3) < 0) throw new Error("Invalid base64 host result");
    const n = (b0 << 18) | (b1 << 12) | (b2 << 6) | b3;
    out[pos++] = (n >> 16) & 255;
    out[pos++] = (n >> 8) & 255;
    out[pos++] = n & 255;
  }
  if (pad > 0) {
    const c0 = text.charCodeAt(len - 4);
    const c1 = text.charCodeAt(len - 3);
    const b0 = c0 < 128 ? B64_TABLE[c0]! : -1;
    const b1 = c1 < 128 ? B64_TABLE[c1]! : -1;
    if ((b0 | b1) < 0) throw new Error("Invalid base64 host result");
    if (pad === 2) {
      out[pos++] = ((b0 << 2) | (b1 >> 4)) & 255;
    } else {
      const c2 = text.charCodeAt(len - 2);
      const b2 = c2 < 128 ? B64_TABLE[c2]! : -1;
      if (b2 < 0) throw new Error("Invalid base64 host result");
      const n = (b0 << 12) | (b1 << 6) | b2;
      out[pos++] = (n >> 10) & 255;
      out[pos++] = (n >> 2) & 255;
    }
  }
  return out;
}

export interface FolderHashJob { id: string; state: "running" | "done" | "canceled" | "error"; bytes: number; result?: FolderHash; error?: string }
export interface FolderHash {
  size: number;
  modTime: number;
  crc32?: string;
  md5?: string;
  sha1?: string;
  oshash?: string;
  phash?: string;
}
export interface FolderHashOptions {
  algorithms?: ("crc32" | "md5" | "sha1" | "oshash" | "phash")[];
}
export interface LocalNFOMatch {
  tmdbId: number;
  type: "movie" | "show";
  season?: number;
  episode?: number;
}
export interface FolderListOptions { cursor?: string; limit?: number }
export interface FolderPage { entries: FolderEntry[]; nextCursor: string; truncated: boolean }
export interface FolderFrameOptions { atSec: number; width: number; libraryKey?: string }
export interface FolderFrame { ref: string; libraryKey: string }

export interface FolderEntry {
  name: string;
  path: string;
  dir: boolean;
  size?: number;
  mtime?: number;
}

export interface CatalogTitleSummary {
  id: number | string;
  title: string;
  type: string;
  year?: number;
  imdbId?: string;
  tmdbId?: number;
  genres?: string[];
  posterPath?: string;
  summary?: string;
}

export interface ViewerWatchEntry {
  titleId: string;
  title?: string;
  watchedAt?: string;
  type?: string;
  progress?: number;
  completed?: boolean;
}

export interface KVUsage {
  bytes: number;
  keys: number;
  quotaBytes: number;
  quotaKeys: number;
}

/** A "when": every set field must match; within a field any value does. */
export interface CalendarWhen {
  /** 0 = Sunday … 6 = Saturday. */
  days?: number[];
  /** 1 = January … 12. */
  months?: number[];
  /** Inclusive ranges: "YYYY-MM-DD", or "MM-DD" with yearly. */
  dates?: { from: string; to: string; yearly?: boolean }[];
  /** Holiday ids such as "christmas", "ramadan" or "diwali". */
  holidays?: string[];
}

export interface ListedMediaFile {
  path: string;
  size: number;
  modified?: number;
}

/** Result from the local folder identifier, based on listing metadata only. */
export interface ListedMediaMatch {
  RelPath: string;
  Kind: string;
  Title: string;
  Year: number;
  Season: number;
  Episodes: number[] | null;
  Parts: string[] | null;
  NeedsLook: boolean;
  Candidates: { IDs: { TMDB: number; IMDB: string; TVDB: number; AniDB: number }; Title: string }[] | null;
  Coordinates: { Season: number; Episode: number; Absolute: number }[] | null;
}

export interface EtherHost {
  /** Host-owned volatile state for the current byte source read. Hosted only. */
  byteSource?: { state<T = unknown>(value?: T): T | null };
  /** Bounded, base64-encoded cryptographic operations. Hosted only. */
  crypto?: { run<T = string>(operation: string, ...args: Array<string | number>): T };
  runtime?: { limits(): MaybePromise<RuntimeLimits> };
  settings?: { get(): MaybePromise<Record<string, unknown>> };
  kv: {
    get(key: string): MaybePromise<string | null>;
    put(key: string, value: string): MaybePromise<void>;
    delete(key: string): MaybePromise<void>;
    list(prefix?: string): MaybePromise<string[]>;
    usage(): MaybePromise<KVUsage>;
  };
  badges: {
    set(setKey: string, entries: BadgeEntry[]): MaybePromise<void>;
    clear(setKey: string): MaybePromise<void>;
    usage(): MaybePromise<BadgeUsage>;
  };
  secret: {
    get(name: string): MaybePromise<string>;
    /** Store a sealed derived secret under a name declared in permissions.secrets (non-owner setting). Empty value deletes it. */
    set(name: string, value: string, ttlSec?: number): MaybePromise<void>;
    /** Delete a plugin-written derived secret declared in permissions.secrets. */
    delete(name: string): MaybePromise<void>;
  };
  http: {
    fetch(req: HostFetchRequest): MaybePromise<HostFetchResponse>;
    /**
     * Run up to 64 outbound HTTP requests concurrently on the host (bounded to
     * at most 8 in-flight per batch and 6 per origin across Ether), returning
     * answers in input order where each entry has either a response or `error`.
     */
    fetchMany(
      requests: HostFetchRequest[],
      opts?: HostFetchManyOptions,
    ): MaybePromise<HostFetchManyResult[]>;
    hash?(req: HashRequest): MaybePromise<HashResult>;
    fetchToCache?(req: FetchCacheRequest): MaybePromise<FetchCacheResult>;
  };
  catalog: {
    search(
      query: string,
      limit?: number,
      offset?: number,
    ): MaybePromise<{ titles: CatalogTitleSummary[] }>;
    get(id: string): MaybePromise<CatalogTitleSummary | null>;
  };
  viewers: {
    granted(): MaybePromise<Array<{ id: number; name: string }>>;
    history(
      viewerId: number,
      limit?: number,
      offset?: number,
    ): MaybePromise<ViewerWatchEntry[]>;
    /** Accepts a catalogue movie/episode ID or an owned playable item ref. */
    setWatchState(
      viewerId: number,
      titleId: string,
      watched: boolean,
    ): MaybePromise<void>;
  };
  collections: {
    upsert(collection: Record<string, unknown>): MaybePromise<void>;
  };
  /** Screens and surfaces (screens capability): tell open screens that your data changed. */
  screens?: {
    /** Open screens and surfaces of this plugin read their sources again now. */
    invalidate(): MaybePromise<{ streams: number }>;
    /** New values for your records, sent to open screens already showing them (at most 100). */
    putRecords(records: Array<{ type: string; id: string; value: unknown }>): MaybePromise<{ streams: number }>;
  };
  folders: {
    /** Absolute owner-picked roots on a hosted non-client route. Empty without a live grant. */
    roots(): MaybePromise<string[]>;
    list(root: string, path?: string, options?: FolderListOptions): MaybePromise<FolderPage>;
    /** Resolve a sidecar in a granted folder during a background scan. */
    matchNFO?(root: string, path: string, kind: "movie" | "show" | "episode" | "file", showId?: number): MaybePromise<LocalNFOMatch | null>;
    frame(root: string, path: string, options: FolderFrameOptions): MaybePromise<FolderFrame>;
    stat(root: string, path: string): MaybePromise<FolderEntry>;
    hash(root: string, path: string, options?: FolderHashOptions): MaybePromise<FolderHash>;
    hashStart(root: string, path: string, options?: FolderHashOptions): MaybePromise<FolderHashJob>;
    hashPoll(id: string): MaybePromise<FolderHashJob>;
    hashCancel(id: string): MaybePromise<FolderHashJob>;
  };
  events: {
    publish(
      key: string,
      payload?: Record<string, unknown>,
      correlation?: EventCorrelation,
    ): MaybePromise<void>;
  };
  /**
   * Owner-configured language model completions (Settings -> Integrations -> Language model).
   * Requires `permissions.ai: "complete"` (or `"complete+search"` to also allow bounded 20 s
   * cached calls on Stremio catalog search, kinds search, and declared frontend-adapter search
   * routes). Every other viewer/client request path stays refused. Throws an Error with
   * `code: "not_configured"` when no language model is configured.
   */
  ai?: {
    complete<T = unknown>(req: AICompleteRequest): MaybePromise<AICompleteResponse<T>>;
  };
  /**
   * Container metadata probing (`media.probe`). Accepts the same `PlayableSource` shape
   * `/resolve` returns, reuses Ether's durable `release_probes` cache, is rate-limited per
   * plugin (60/min), and is bounded at 10 s per probe. Requires `permissions.media: "probe"`
   * and is restricted to jobs, actions, background sync, and other non-viewer routes (refused
   * on viewer/client request paths).
   */
  media?: {
    /** Hosted jobs only. Requires catalog read and an optional existing Arr folder mapping. */
    identifyListing?(arrFolder: string, files: ListedMediaFile[], selected: string[]): MaybePromise<ListedMediaMatch[]>;
    probe(source: import("./types.ts").PlayableSource): MaybePromise<MediaProbeResult>;
  };
  notify: {
    owner(text: string): MaybePromise<void>;
  };
  /**
   * Calendar checks in the server's local time. `active` reports whether a
   * schedule (days, months, dates, holidays; the same "when" rows use)
   * allows now. Hosted plugins only.
   */
  calendar?: {
    active(when: CalendarWhen): MaybePromise<boolean>;
  };
  /** Content-kind host services (hosted, remote, and mock clients provide them). */
  kinds?: {
    upsert(kind: string, items: import("./types.ts").KindItem[]): MaybePromise<number>;
    delete(kind: string, externalIds: string[]): MaybePromise<void>;
    items(kind: string, cursor?: string, limit?: number): MaybePromise<import("./types.ts").KindPage>;
    /** Returns the subset of external IDs (max 500) allowed by the library's Rules for the requesting adapter viewer (#615). */
    visible(kind: string, ids: string[], viewerToken?: string): MaybePromise<string[]>;
    /** Browses or searches a kind library with Rules and viewer policy applied for the requesting adapter viewer (#615). */
    browse(kind: string, query?: import("./types.ts").KindBrowseQuery, viewerToken?: string): MaybePromise<import("./types.ts").KindPage>;
    resolveSources(q: import("./types.ts").SourceQuery): MaybePromise<import("./types.ts").SourceCandidate[]>;
    /** Runs sources.resolve and returns the full reply, including Usenet started and indexer search status. */
    resolveSourcesWithResult?(q: import("./types.ts").SourceQuery): MaybePromise<import("./types.ts").SourceResolveResult>;
  };
  cache?: {
    put(libraryKey: string, name: string, data: Uint8Array | null, opts?: import("./types.ts").CachePutOptions): MaybePromise<string>;
    open(blobRef: string): MaybePromise<Uint8Array>;
    read?(blobRef: string, range: DataRange): MaybePromise<Uint8Array>;
    /** Cached digests are available on viewer routes; cold reads there are limited to 256 KiB. */
    stat?(blobRef: string): MaybePromise<import("./types.ts").CacheStatResult>;
    /** Reports unique saved bytes and files and their effective quotas. */
    usage?(opts: import("./types.ts").CacheUsageOptions): MaybePromise<import("./types.ts").CacheUsageResult>;
    /** Rasterises a cached SVG blob into a new cached bitmap blob with Ether's bounded SVG rasteriser; unsafe documents are refused. */
    rasterize?(libraryKey: string, name: string, blobRef: string, opts?: RasterizeOptions): MaybePromise<RasterizeResult>;
    delete?(blobRef: string): MaybePromise<void>;
  };
  /** ZIP (Store/Deflate), 7z (Copy/LZMA/LZMA2), and RAR 4/5 data services.
   * Ranges bound returned bytes; solid reads restart at the block beginning.
   * Prefer large sequential chunks. Host byte and memory grants apply. */
  archive?: {
    list(blobRef: string): MaybePromise<ArchiveMember[]>;
    open(blobRef: string, member: number, range: DataRange): MaybePromise<Uint8Array>;
    read(blobRef: string, reads: ArchiveReadItem[]): MaybePromise<ArchiveReadResult[]>;
    extract(blobRef: string, member: number, opts?: ArchiveExtractOptions): MaybePromise<ArchiveExtractResult>;
  };
  /**
   * Frontend-adapter host services (spec §6.5). streamUrl mints a scoped,
   * short-lived Ether stream URL for one of this plugin's own kind items
   * (optionally scoped to a zero-based partIndex and/or resolver source id);
   * bytes are then served by Ether, never by the plugin.
   */
  frontend?: {
    quickConnect?: {
      initiate(device: import("./types.ts").FrontendPairingDevice): MaybePromise<import("./types.ts").FrontendPairingStart>;
      poll(secret: string): MaybePromise<import("./types.ts").FrontendPairingPoll>;
    };
    exchangeCode?(code: string): MaybePromise<import("./types.ts").FrontendPairingGrant>;
    reportPlayback?(report: import("./types.ts").FrontendPlaybackReport): MaybePromise<void>;
    artUrl?(itemRef: string | import("./types.ts").DirectoryArtUrlOptions, options?: import("./types.ts").ArtUrlOptions): MaybePromise<string>;
    streamUrl(viewerId: number, itemRef: string, partIndexOrOpts?: number | import("./types.ts").StreamUrlOptions): MaybePromise<string>;
  };
  log(level: string, message: string, attrs?: Record<string, unknown>): MaybePromise<void>;
  abort(message?: string): never;
}

interface GlobalEtherBindings {
  __ether_host?: (name: string, argsJson: string) => string;
  __ether_host_binary?: (name: string, argsJson: string) => unknown;
  __ether_b64_decode?: (text: string) => ArrayBuffer;
  __ether_text_decode?: (bytes: ArrayBuffer | ArrayBufferView) => string;
  __ether_text_encode?: (text: string) => ArrayBuffer;
  ether?: {
    log: (...args: unknown[]) => void;
    abort: (msg?: string) => never;
    kv: {
      get: (k: string) => string | null;
      put: (k: string, v: string) => void;
      delete: (k: string) => void;
      list: (prefix?: string) => string[];
      usage?: () => KVUsage;
    };
    badges?: {
      set: (setKey: string, entries: BadgeEntry[]) => void;
      clear: (setKey: string) => void;
      usage: () => BadgeUsage;
    };
    secret: {
      get: (name: string) => string;
      set?: (name: string, value: string, ttlSec?: number) => void;
      delete?: (name: string) => void;
    };
    http: {
      fetch: (req: HostFetchRequest) => HostFetchResponse;
      fetchMany?: (
        requests: HostFetchRequest[],
        opts?: HostFetchManyOptions,
      ) => HostFetchManyResult[];
    };
    catalog: {
      search: (q: string, limit?: number, offset?: number) => { titles: CatalogTitleSummary[] };
      get: (id: string) => CatalogTitleSummary | null;
    };
    viewers: {
      granted: () => Array<{ id: number; name: string }>;
      history: (viewerId: number, limit?: number, offset?: number) => ViewerWatchEntry[];
      setWatchState: (
        viewerIdOrObj: number | { viewerId: number; titleId: string; watched: boolean },
        titleId?: string,
        watched?: boolean,
      ) => void;
    };
    collections: {
      upsert: (c: Record<string, unknown>) => void;
    };
    folders: {
      roots: () => string[];
      list: (root: string, path?: string, options?: FolderListOptions) => FolderPage;
      matchNFO?: (root: string, path: string, kind: "movie" | "show" | "episode" | "file", showId?: number) => LocalNFOMatch | null;
      frame: (root: string, path: string, options: FolderFrameOptions) => FolderFrame;
      stat: (root: string, path: string) => FolderEntry;
      hash: (root: string, path: string, options?: FolderHashOptions) => FolderHash;
      hashStart: (root: string, path: string, options?: FolderHashOptions) => FolderHashJob;
      hashPoll: (id: string) => FolderHashJob;
      hashCancel: (id: string) => FolderHashJob;
    };
    events?: {
      publish: (
        key: string,
        payload?: Record<string, unknown>,
        correlation?: EventCorrelation,
      ) => void;
    };
    notify: {
      owner: (text: string) => void;
    };
    calendar?: {
      active: (when: CalendarWhen) => boolean;
    };
    ai?: {
      complete: <T = unknown>(req: AICompleteRequest) => AICompleteResponse<T>;
    };
    media?: {
      identifyListing?: (arrFolder: string, files: ListedMediaFile[], selected: string[]) => ListedMediaMatch[];
      probe: (source: import("./types.ts").PlayableSource) => MediaProbeResult;
    };
    kinds?: {
      upsert: (kind: string, items: import("./types.ts").KindItem[]) => { accepted: number } | number;
      delete: (kind: string, externalIds: string[]) => void;
      items: (kind: string, cursor?: string, limit?: number) => import("./types.ts").KindPage;
      visible: (kind: string, ids: string[]) => string[];
      browse: (kind: string, query?: import("./types.ts").KindBrowseQuery) => import("./types.ts").KindPage;
    };
    frontend: {
      reportPlayback: (report: import("./types.ts").FrontendPlaybackReport) => void;
      streamURL: (itemRef: string, partIndexOrOpts?: number | import("./types.ts").StreamUrlOptions) => { url: string };
    };
  };
}

/**
 * Returns true when running inside the Ether QuickJS hosted runtime.
 */
export function isHostedRuntime(): boolean {
  const g = globalThis as unknown as GlobalEtherBindings;
  return typeof g.__ether_host === "function" || typeof g.ether === "object";
}

/**
 * Creates a host client bound to the QuickJS hosted runtime globals (`globalThis.ether` / `__ether_host`).
 */
export function createHostedClient(): EtherHost {
  const g = globalThis as unknown as GlobalEtherBindings;

  const callHost = <T>(name: string, args: unknown[]): T => {
    if (typeof g.__ether_host === "function") {
      try {
        const raw = g.__ether_host(name, JSON.stringify(args));
        return (raw ? JSON.parse(raw) : null) as T;
      } catch (e) {
        const message = String(e && (e as { message?: unknown }).message || e);
        const at = message.indexOf("__ETHER_FAULT__");
        if (at >= 0 && e && typeof e === "object") {
          try {
            const fault = JSON.parse(message.slice(at + "__ETHER_FAULT__".length)) as {
              code?: string;
              Code?: string;
              retryAfterSec?: number;
              retryAt?: string;
            };
            const target = e as { code?: string; retryAfterSec?: number; retryAt?: string };
            target.code = fault.code || fault.Code;
            if (typeof fault.retryAfterSec === "number") target.retryAfterSec = fault.retryAfterSec;
            if (typeof fault.retryAt === "string") target.retryAt = fault.retryAt;
          } catch {
            // ignore parse errors
          }
        }
        throw e;
      }
    }
    throw new Error(`Host service ${name} is not available outside the Ether runtime`);
  };

  return {
    byteSource: {
      state: <T>(value?: T) => callHost<T | null>("byteSource.state", value === undefined ? [] : [value]),
    },
    crypto: {
      run: <T>(operation: string, ...args: Array<string | number>) => callHost<T>("crypto." + operation, args),
    },
    runtime: {
      limits: () => callHost<RuntimeLimits>("runtime.limits", []),
    },
    archive: {
      list: (blob) => callHost<ArchiveMember[]>("archive.list", [blob]),
      open: (blob, member, range) => {
        checkDataRange(range);
        if (typeof g.__ether_host_binary === "function") {
          return new Uint8Array(g.__ether_host_binary("archive.open", JSON.stringify([blob, member, range])) as ArrayBuffer);
        }
        return decodeData(callHost("archive.open", [blob, member, range]));
      },
      read: (blob, reads) => {
        checkArchiveReads(reads);
        if (typeof g.__ether_host_binary === "function") {
          const packed = g.__ether_host_binary("archive.read", JSON.stringify([blob, reads])) as { metaJson: string; buffer: ArrayBuffer };
          const meta = JSON.parse(packed.metaJson) as Array<{ index: number; member: number; size: number; offset: number }>;
          return meta.map((m) => ({ index: m.index, member: m.member, size: m.size, body: new Uint8Array(packed.buffer, m.offset, m.size) }));
        }
        const rows = callHost<Array<{ index: number; member: number; size: number; bodyBase64: string }>>("archive.read", [blob, reads]);
        return rows.map((row) => ({ index: row.index, member: row.member, size: row.size, body: decodeData(row) }));
      },
      extract: (blob, member, opts) => callHost<ArchiveExtractResult>("archive.extract", opts == null ? [blob, member] : [blob, member, opts]),
    },
    cache: {
      put: (lib, name, data, opts) => callHost<{blob: string}>("cache.put", [lib, name, data === null ? null : {bodyBase64: encodeData(data)}, opts ?? null]).blob,
      open: (blob) => { const r = callHost<{body?: string; bodyBase64?: string}>("cache.open", [blob]); return r.bodyBase64 ? decodeData({bodyBase64: r.bodyBase64}) : encodeText(r.body ?? ""); },
      read: (blob, range) => {
        checkDataRange(range);
        if (typeof g.__ether_host_binary === "function") {
          return new Uint8Array(g.__ether_host_binary("cache.read", JSON.stringify([blob, range])) as ArrayBuffer);
        }
        return decodeData(callHost("cache.read", [blob, range]));
      },
      stat: (blob) => callHost<import("./types.ts").CacheStatResult>("cache.stat", [blob]),
      usage: (opts) => callHost<import("./types.ts").CacheUsageResult>("cache.usage", [opts]),
      rasterize: (lib, name, blob, opts) => {
        checkRasterizeOptions(opts);
        return callHost<RasterizeResult>("cache.rasterize", opts == null ? [lib, name, blob] : [lib, name, blob, opts]);
      },
      delete: (blob) => {
        callHost("cache.delete", [blob]);
      },
    },
    settings: { get: () => callHost<Record<string, unknown>>("settings.get", []) },
    kv: {
      get(key: string): string | null {
        if (g.ether?.kv) return g.ether.kv.get(key) ?? null;
        return callHost<string | null>("kv.get", [key]);
      },
      put(key: string, value: string): void {
        if (g.ether?.kv) {
          g.ether.kv.put(key, String(value));
          return;
        }
        callHost("kv.put", [key, String(value)]);
      },
      delete(key: string): void {
        if (g.ether?.kv) {
          g.ether.kv.delete(key);
          return;
        }
        callHost("kv.delete", [key]);
      },
      list(prefix = ""): string[] {
        if (g.ether?.kv) return g.ether.kv.list(prefix) ?? [];
        return callHost<string[]>("kv.list", [prefix]) ?? [];
      },
      usage(): KVUsage {
        if (g.ether?.kv?.usage) return g.ether.kv.usage();
        return callHost<KVUsage>("kv.usage", []);
      },
    },
    badges: {
      set(setKey: string, entries: BadgeEntry[]): void {
        if (g.ether?.badges) {
          g.ether.badges.set(setKey, entries);
          return;
        }
        callHost("badges.set", [setKey, entries]);
      },
      clear(setKey: string): void {
        if (g.ether?.badges) {
          g.ether.badges.clear(setKey);
          return;
        }
        callHost("badges.clear", [setKey]);
      },
      usage(): BadgeUsage {
        if (g.ether?.badges) return g.ether.badges.usage();
        return callHost<BadgeUsage>("badges.usage", []);
      },
    },
    secret: {
      get(name: string): string {
        try {
          if (g.ether?.secret) return g.ether.secret.get(name) ?? "";
          return callHost<string>("secret.get", [name]) ?? "";
        } catch (err) {
          if (err instanceof Error && /is not saved/i.test(err.message)) return "";
          throw err;
        }
      },
      set(name: string, value: string, ttlSec?: number): void {
        if (g.ether?.secret?.set) {
          g.ether.secret.set(name, value, ttlSec);
          return;
        }
        callHost("secret.set", ttlSec === undefined ? [name, value] : [name, value, ttlSec]);
      },
      delete(name: string): void {
        if (g.ether?.secret?.delete) {
          g.ether.secret.delete(name);
          return;
        }
        callHost("secret.delete", [name]);
      },
    },
    http: {
      hash: (req) => callHost<HashResult>("http.hash", [req]),
      fetchToCache: (req) => callHost<FetchCacheResult>("http.fetchToCache", [req]),
      fetch(req: HostFetchRequest): HostFetchResponse {
        const normalized = normalizeFetchRequest(req);
        if (g.ether?.http) return g.ether.http.fetch(normalized);
        return callHost<HostFetchResponse>("http.fetch", [normalized]);
      },
      fetchMany(
        requests: HostFetchRequest[],
        opts?: HostFetchManyOptions,
      ): HostFetchManyResult[] {
        const normalized = (requests ?? []).map(normalizeFetchRequest);
        if (g.ether?.http?.fetchMany) {
          return opts === undefined
            ? g.ether.http.fetchMany(normalized)
            : g.ether.http.fetchMany(normalized, opts);
        }
        return callHost<HostFetchManyResult[]>(
          "http.fetchMany",
          opts === undefined ? [normalized] : [normalized, opts],
        );
      },
    },
    catalog: {
      search(query: string, limit = 50, offset = 0): { titles: CatalogTitleSummary[] } {
        if (typeof g.__ether_host === "function") {
          return callHost<{ titles: CatalogTitleSummary[] }>("catalog.search", [
            query,
            limit,
            offset,
          ]);
        }
        if (g.ether?.catalog) return g.ether.catalog.search(query, limit, offset);
        return { titles: [] };
      },
      get(id: string): CatalogTitleSummary | null {
        if (g.ether?.catalog) return g.ether.catalog.get(id);
        return callHost<CatalogTitleSummary | null>("catalog.get", [id]);
      },
    },
    viewers: {
      granted() { return callHost<Array<{ id: number; name: string }>>("viewers.granted", []) ?? []; },
      history(viewerId: number, limit = 50, offset = 0): ViewerWatchEntry[] {
        if (typeof g.__ether_host === "function") {
          return callHost<ViewerWatchEntry[]>("viewers.history", [viewerId, limit, offset]) ?? [];
        }
        if (g.ether?.viewers) return g.ether.viewers.history(viewerId, limit, offset) ?? [];
        return [];
      },
      setWatchState(viewerId: number, titleId: string, watched: boolean): void {
        if (typeof g.__ether_host === "function") {
          callHost("viewers.setWatchState", [viewerId, titleId, watched]);
          return;
        }
        if (g.ether?.viewers) {
          g.ether.viewers.setWatchState(viewerId, titleId, watched);
          return;
        }
        callHost("viewers.setWatchState", [viewerId, titleId, watched]);
      },
    },
    collections: {
      upsert(collection: Record<string, unknown>): void {
        if (g.ether?.collections) {
          g.ether.collections.upsert(collection);
          return;
        }
        callHost("collections.upsert", [collection]);
      },
    },
    screens: {
      invalidate(): { streams: number } {
        return callHost("screens.invalidate", []) as { streams: number };
      },
      putRecords(records: Array<{ type: string; id: string; value: unknown }>): { streams: number } {
        return callHost("screens.putRecords", [records]) as { streams: number };
      },
    },
    folders: {
      roots(): string[] {
        if (g.ether?.folders) return g.ether.folders.roots();
        return callHost<string[]>("folders.roots", []);
      },
      list(root: string, path = "", options: FolderListOptions = {}): FolderPage {
        if (g.ether?.folders) return g.ether.folders.list(root, path, options);
        return callHost<FolderPage>("folders.list", [root, path, options]);
      },
      matchNFO(root: string, path: string, kind: "movie" | "show" | "episode" | "file", showId?: number): LocalNFOMatch | null {
        if (g.ether?.folders) return g.ether.folders.matchNFO?.(root, path, kind, showId) ?? null;
        return callHost<LocalNFOMatch | null>("folders.matchNFO", [root, path, kind, showId ?? 0]);
      },
      frame(root: string, path: string, options: FolderFrameOptions): FolderFrame {
        if (g.ether?.folders) return g.ether.folders.frame(root, path, options);
        return callHost<FolderFrame>("folders.frame", [root, path, options]);
      },
      hashStart(root: string, path: string, options: FolderHashOptions = {}): FolderHashJob { if (g.ether?.folders) return g.ether.folders.hashStart(root, path, options); return callHost<FolderHashJob>("folders.hashStart", [root, path, options]); },
      hashPoll(id: string): FolderHashJob { if (g.ether?.folders) return g.ether.folders.hashPoll(id); return callHost<FolderHashJob>("folders.hashPoll", [id]); },
      hashCancel(id: string): FolderHashJob { if (g.ether?.folders) return g.ether.folders.hashCancel(id); return callHost<FolderHashJob>("folders.hashCancel", [id]); },
      hash(root: string, path: string, options: FolderHashOptions = {}): FolderHash {
        if (g.ether?.folders) return g.ether.folders.hash(root, path, options);
        return callHost<FolderHash>("folders.hash", [root, path, options]);
      },
      stat(root: string, path: string): FolderEntry {
        if (g.ether?.folders) return g.ether.folders.stat(root, path);
        return callHost<FolderEntry>("folders.stat", [root, path]);
      },
    },
    events: {
      publish(
        key: string,
        payload?: Record<string, unknown>,
        correlation?: EventCorrelation,
      ): void {
        const body = payload ?? {};
        if (g.ether?.events?.publish) {
          if (correlation !== undefined) {
            g.ether.events.publish(key, body, correlation);
          } else {
            g.ether.events.publish(key, body);
          }
          return;
        }
        callHost(
          "events.publish",
          correlation !== undefined ? [key, body, correlation] : [key, body],
        );
      },
    },
    ai: {
      complete<T = unknown>(req: AICompleteRequest): AICompleteResponse<T> {
        if (g.ether?.ai?.complete) {
          return g.ether.ai.complete<T>(req);
        }
        return callHost<AICompleteResponse<T>>("ai.complete", [req]);
      },
    },
    media: {
      identifyListing(arrFolder: string, files: ListedMediaFile[], selected: string[]): ListedMediaMatch[] {
        if (g.ether?.media?.identifyListing) {
          return g.ether.media.identifyListing(arrFolder, files, selected);
        }
        return callHost<ListedMediaMatch[]>("media.identifyListing", [arrFolder, files, selected]);
      },
      probe(source: import("./types.ts").PlayableSource): MediaProbeResult {
        if (g.ether?.media?.probe) {
          return g.ether.media.probe(source);
        }
        return callHost<MediaProbeResult>("media.probe", [source]);
      },
    },
    notify: {
      owner(text: string): void {
        if (g.ether?.notify) {
          g.ether.notify.owner(text);
          return;
        }
        callHost("notify.owner", [text]);
      },
    },
    calendar: {
      active(when: CalendarWhen): boolean {
        if (g.ether?.calendar) return g.ether.calendar.active(when);
        return callHost<boolean>("calendar.active", [when ?? {}]);
      },
    },
    kinds: {
      upsert(kind, items) {
        if (g.ether?.kinds?.upsert) {
          const r = g.ether.kinds.upsert(kind, items);
          return typeof r === "number" ? r : r?.accepted ?? 0;
        }
        const r = callHost<{ accepted: number }>("kinds.upsert", [kind, items]);
        return r?.accepted ?? 0;
      },
      delete(kind, externalIds) {
        if (g.ether?.kinds?.delete) {
          g.ether.kinds.delete(kind, externalIds);
          return;
        }
        callHost("kinds.delete", [kind, externalIds]);
      },
      items(kind, cursor = "", limit = 200) {
        if (g.ether?.kinds?.items) {
          return g.ether.kinds.items(kind, cursor, limit) ?? { items: [] };
        }
        return callHost<import("./types.ts").KindPage>("kinds.items", [kind, cursor, limit]) ?? { items: [] };
      },
      visible(kind, ids, _viewerToken) {
        if (ids.length > MAX_KIND_VISIBLE_IDS) {
          throw new Error(`kinds.visible: batch larger than ${MAX_KIND_VISIBLE_IDS} ids`);
        }
        if (g.ether?.kinds?.visible) {
          return g.ether.kinds.visible(kind, ids) ?? [];
        }
        return callHost<string[]>("kinds.visible", [kind, ids]) ?? [];
      },
      browse(kind, query = {}, _viewerToken) {
        if (g.ether?.kinds?.browse) {
          return g.ether.kinds.browse(kind, query) ?? { items: [] };
        }
        return callHost<import("./types.ts").KindPage>("kinds.browse", [kind, query]) ?? { items: [] };
      },
      resolveSources(q) {
        const r = callHost<import("./types.ts").SourceResolveResult>("sources.resolve", [q]);
        return r?.candidates ?? [];
      },
      resolveSourcesWithResult(q) {
        const r = callHost<import("./types.ts").SourceResolveResult>("sources.resolve", [q]);
        const out: import("./types.ts").SourceResolveResult = { candidates: r?.candidates ?? [] };
        if (r?.indexers !== undefined) out.indexers = r.indexers;
        if (r?.pending !== undefined) out.pending = r.pending;
        if (r?.searchId !== undefined) out.searchId = r.searchId;
        if (r?.done !== undefined) out.done = r.done;
        if (r?.enabled !== undefined) out.enabled = r.enabled;
        if (r?.cachedOnly !== undefined) out.cachedOnly = r.cachedOnly;
        if (r?.probeSkipped !== undefined) out.probeSkipped = r.probeSkipped;
        if (r?.started !== undefined) out.started = r.started;
        return out;
      },
    },
    frontend: {
      quickConnect: {
        initiate: (device) => callHost("frontend.quickConnect.initiate", [device]),
        poll: (secret) => callHost("frontend.quickConnect.poll", [secret]),
      },
      exchangeCode: (code) => callHost("frontend.exchangeCode", [code]),
      reportPlayback(report) {
        callHost("frontend.reportPlayback", [report]);
      },
      streamUrl(viewerId: number, itemRef: string, partIndexOrOpts?: number | import("./types.ts").StreamUrlOptions): string {
        // The hosted binding is viewer-scoped by Ether already; the viewerId
        // argument is accepted for parity with the remote client.
        void viewerId;
        const opts = normalizeStreamUrlOptions(partIndexOrOpts);
        let args: unknown[];
        if (opts.source !== undefined || opts.absolute || opts.wait || opts.deviceName !== undefined) {
          args = [itemRef, opts];
        } else if (opts.partIndex !== undefined) {
          args = [itemRef, opts.partIndex];
        } else {
          args = [itemRef];
        }
        const r = callHost<{ url: string }>("frontend.streamURL", args);
        return r?.url ?? "";
      },
      artUrl(itemRef: string | import("./types.ts").DirectoryArtUrlOptions, options: import("./types.ts").ArtUrlOptions = {}): string {
        return callHost<{ url: string }>("frontend.artURL", typeof itemRef === "string" ? [itemRef, options] : [itemRef])?.url ?? "";
      },
    },
    log(level: string, message: string, attrs?: Record<string, unknown>): void {
      if (typeof g.__ether_host === "function") {
        try {
          g.__ether_host(
            "log",
            JSON.stringify(attrs ? [level, message, attrs] : [level, message]),
          );
        } catch {
          // Logging never fails the caller.
        }
        return;
      }
      if (g.ether?.log) {
        g.ether.log(level, message, attrs ? JSON.stringify(attrs) : "");
      }
    },
    abort(message = "aborted"): never {
      if (g.ether?.abort) {
        return g.ether.abort(message);
      }
      throw new Error(
        "__ETHER_FAULT__" + JSON.stringify({ code: "aborted", message: String(message) }),
      );
    },
  };
}

export const createHostedHostClient = createHostedClient;
// Choose the host transport for the runtime that loaded this plugin.
export const ether: EtherHost = isHostedRuntime()
  ? createHostedClient()
  : createRemoteHostClient();

export interface RemoteHostOptions {
  /** Base URL of the Ether server (for example "http://127.0.0.1:32450"). */
  baseUrl?: string;
  /** Plugin credential issued during pairing (`X-Ether-Plugin-Credential`). */
  credential?: string;
  /** Optional host-minted frontend adapter viewer token (`X-Ether-Viewer-Token`, #615). */
  viewerToken?: string;
  pairingToken?: string;
  /** Optional token from the current kind resolve, echoed only on source callbacks. */
  resolveToken?: string;
  /** Optional custom fetch implementation for testing. */
  fetchImpl?: typeof fetch;
}

function readEnv(name: string): string | undefined {
  const g = globalThis as { process?: { env?: Record<string, string | undefined> } };
  return g.process?.env?.[name];
}

/**
 * Creates a host client for remote/sidecar plugins that calls `/ether/plugin-host/*`
 * on Ether with `X-Ether-Plugin-Credential` (SPEC §5.1.5, WS8b).
 */
export function createRemoteHostClient(opts: RemoteHostOptions = {}): EtherHost {
  const rawBase = opts.baseUrl ?? readEnv("ETHER_HOST_URL") ?? "http://127.0.0.1:32450";
  const base = rawBase.replace(/\/+$/, "");
  const credential = opts.credential ?? readEnv("ETHER_PLUGIN_CREDENTIAL") ?? "";
  const doFetch = opts.fetchImpl ?? fetch;
  const resolveHeaders = opts.resolveToken ? { [HEADER_RESOLVE_TOKEN]: opts.resolveToken } : undefined;
  const pairingHeaders: Record<string, string> = opts.pairingToken ? { [HEADER_PAIRING_TOKEN]: opts.pairingToken } : {};

  const callJson = async <T>(
    method: string,
    path: string,
    body?: unknown,
    allow404 = false,
    extraHeaders?: Record<string, string>,
  ): Promise<T | null> => {
    const headers: Record<string, string> = {
      "X-Ether-Plugin-Credential": credential,
      Accept: "application/json",
      ...(extraHeaders ?? {}),
      ...pairingHeaders,
    };
    let payload: string | undefined;
    if (body !== undefined) {
      headers["Content-Type"] = "application/json";
      payload = JSON.stringify(body);
    }
    const resp = await doFetch(`${base}${path}`, {
      method,
      headers,
      body: payload,
    });
    if (allow404 && resp.status === 404) {
      return null;
    }
    const text = await resp.text();
    const parsed = text ? (JSON.parse(text) as Record<string, unknown>) : null;
    if (!resp.ok) {
      const errObj =
        parsed && typeof parsed.error === "object" ? (parsed.error as Record<string, unknown>) : null;
      const err = new Error(
        (typeof errObj?.message === "string" && errObj.message) ||
          `Host call ${method} ${path} failed with HTTP ${resp.status}`,
      ) as Error & { code?: string; status?: number; retryAfterSec?: number; retryAt?: string };
      if (typeof errObj?.code === "string" && errObj.code) err.code = errObj.code;
      if (typeof errObj?.retryAfterSec === "number") {
        err.retryAfterSec = errObj.retryAfterSec;
      } else {
        const ra = resp.headers.get("Retry-After");
        const parsedRa = ra ? Number(ra) : NaN;
        if (Number.isFinite(parsedRa) && parsedRa > 0) err.retryAfterSec = Math.ceil(parsedRa);
      }
      if (typeof errObj?.retryAt === "string" && errObj.retryAt) err.retryAt = errObj.retryAt;
      err.status = resp.status;
      throw err;
    }
    return parsed as T;
  };

  return {
    runtime: {
      limits: async () => (await callJson<RuntimeLimits>("GET", "/ether/plugin-host/limits")) ?? {},
    },
    archive: {
      list: async (blob) => (await callJson<ArchiveMember[]>("POST", "/ether/plugin-host/data/archive.list", [blob])) ?? [],
      open: async (blob, member, range) => { checkDataRange(range); return decodeData((await callJson<{bodyBase64: string}>("POST", "/ether/plugin-host/data/archive.open", [blob, member, range]))!); },
      read: async (blob, reads) => {
        checkArchiveReads(reads);
        const rows = (await callJson<Array<{ index: number; member: number; size: number; bodyBase64: string }>>("POST", "/ether/plugin-host/data/archive.read", [blob, reads])) ?? [];
        return rows.map((row) => ({ index: row.index, member: row.member, size: row.size, body: decodeData(row) }));
      },
      extract: async (blob, member, opts) => (await callJson<ArchiveExtractResult>("POST", "/ether/plugin-host/data/archive.extract", opts == null ? [blob, member] : [blob, member, opts]))!,
    },
    ...(credential ? { settings: { get: async () => (await callJson<{ settings: Record<string, unknown> }>("GET", "/ether/plugin-host/settings"))?.settings ?? {} } } : {}),
    kv: {
      async get(key: string): Promise<string | null> {
        const res = await callJson<{ key: string; value: string }>(
          "GET",
          `/ether/plugin-host/kv/${encodeURIComponent(key)}`,
          undefined,
          true,
        );
        return res ? res.value : null;
      },
      async put(key: string, value: string): Promise<void> {
        await callJson("PUT", `/ether/plugin-host/kv/${encodeURIComponent(key)}`, {
          value: String(value),
        });
      },
      async delete(key: string): Promise<void> {
        await callJson("DELETE", `/ether/plugin-host/kv/${encodeURIComponent(key)}`);
      },
      async list(prefix = ""): Promise<string[]> {
        const q = prefix ? `?prefix=${encodeURIComponent(prefix)}` : "";
        const res = await callJson<{ keys: string[] }>("GET", `/ether/plugin-host/kv${q}`);
        return res?.keys ?? [];
      },
      async usage(): Promise<KVUsage> {
        return (await callJson<KVUsage>("GET", "/ether/plugin-host/kv-usage"))!;
      },
    },
    badges: {
      async set(setKey: string, entries: BadgeEntry[]): Promise<void> {
        await callJson("PUT", `/ether/plugin-host/badges/${encodeURIComponent(setKey)}`, {
          entries,
        });
      },
      async clear(setKey: string): Promise<void> {
        await callJson("DELETE", `/ether/plugin-host/badges/${encodeURIComponent(setKey)}`);
      },
      async usage(): Promise<BadgeUsage> {
        return (await callJson<BadgeUsage>("GET", "/ether/plugin-host/badges-usage"))!;
      },
    },
    secret: {
      get(_name: string): Promise<string> {
        return Promise.reject(
          new Error(
            "secret.get is only available in hosted plugins; remote plugins receive secrets via /ether/configure",
          ),
        );
      },
      async set(name: string, value: string, ttlSec?: number): Promise<void> {
        const body: Record<string, unknown> = { value: String(value) };
        if (ttlSec !== undefined) body.ttlSec = ttlSec;
        await callJson("PUT", `/ether/plugin-host/secrets/${encodeURIComponent(name)}`, body);
      },
      async delete(name: string): Promise<void> {
        await callJson("DELETE", `/ether/plugin-host/secrets/${encodeURIComponent(name)}`);
      },
    },
    http: {
      hash: async (req) => (await callJson<HashResult>("POST", "/ether/plugin-host/data/http.hash", [req]))!,
      fetchToCache: async (req) => (await callJson<FetchCacheResult>("POST", "/ether/plugin-host/data/http.fetchToCache", [req]))!,
      fetch: (req: HostFetchRequest): Promise<HostFetchResponse> => doRemoteFetch(doFetch, req),
      fetchMany: (
        requests: HostFetchRequest[],
        opts?: HostFetchManyOptions,
      ): Promise<HostFetchManyResult[]> =>
        runRemoteFetchMany(requests, opts, (req) => doRemoteFetch(doFetch, req)),
    },
    catalog: {
      async search(
        query: string,
        limit = 50,
        offset = 0,
      ): Promise<{ titles: CatalogTitleSummary[] }> {
        const params = new URLSearchParams({
          q: query,
          limit: String(limit),
          offset: String(offset),
        });
        const res = await callJson<{ titles: CatalogTitleSummary[] }>(
          "GET",
          `/ether/plugin-host/catalog/search?${params.toString()}`,
        );
        return res ?? { titles: [] };
      },
      async get(id: string): Promise<CatalogTitleSummary | null> {
        return callJson<CatalogTitleSummary>(
          "GET",
          `/ether/plugin-host/catalog/${encodeURIComponent(id)}`,
          undefined,
          true,
        );
      },
    },
    viewers: {
      async granted() { return (await callJson<Array<{ id: number; name: string }>>("GET", "/ether/plugin-host/viewers/granted")) ?? []; },
      async history(viewerId: number, limit = 50, offset = 0): Promise<ViewerWatchEntry[]> {
        const params = new URLSearchParams({
          limit: String(limit),
          offset: String(offset),
        });
        const res = await callJson<ViewerWatchEntry[]>(
          "GET",
          `/ether/plugin-host/viewers/${viewerId}/history?${params.toString()}`,
        );
        return res ?? [];
      },
      async setWatchState(viewerId: number, titleId: string, watched: boolean): Promise<void> {
        await callJson("POST", "/ether/plugin-host/viewers/watch-state", {
          viewerId,
          titleId,
          watched,
        });
      },
    },
    collections: {
      async upsert(collection: Record<string, unknown>): Promise<void> {
        await callJson("POST", "/ether/plugin-host/collections/upsert", collection);
      },
    },
    screens: {
      async invalidate(): Promise<{ streams: number }> {
        return (await callJson("POST", "/ether/plugin-host/screens/invalidate", {})) as { streams: number };
      },
      async putRecords(records: Array<{ type: string; id: string; value: unknown }>): Promise<{ streams: number }> {
        return (await callJson("POST", "/ether/plugin-host/screens/records", { records })) as { streams: number };
      },
    },
    folders: {
      roots(): Promise<string[]> {
        return Promise.reject(new Error("folders.roots requires the hosted runtime"));
      },
      list(): Promise<FolderPage> {
        return Promise.reject(
          new Error(
            "folders.list is for hosted plugins; sidecar plugins read their local fileRoot directly",
          ),
        );
      },
      frame(): Promise<FolderFrame> { return Promise.reject(new Error("folders.frame requires the hosted runtime")); },
      hashStart(): Promise<FolderHashJob> { return Promise.reject(new Error("folders.hash requires the hosted runtime")); },
      hashPoll(): Promise<FolderHashJob> { return Promise.reject(new Error("folders.hash requires the hosted runtime")); },
      hashCancel(): Promise<FolderHashJob> { return Promise.reject(new Error("folders.hash requires the hosted runtime")); },
      hash(): Promise<FolderHash> { return Promise.reject(new Error("folders.hash requires the hosted runtime")); },
      stat(): Promise<FolderEntry> {
        return Promise.reject(
          new Error(
            "folders.stat is for hosted plugins; sidecar plugins read their local fileRoot directly",
          ),
        );
      },
    },
    events: {
      async publish(
        key: string,
        payload?: Record<string, unknown>,
        correlation?: EventCorrelation,
      ): Promise<void> {
        const body: Record<string, unknown> = {
          key,
          payload: payload ?? {},
        };
        if (correlation !== undefined) {
          body.correlation = correlation;
        }
        await callJson("POST", "/ether/plugin-host/events/publish", body);
      },
    },
    notify: {
      async owner(text: string): Promise<void> {
        await callJson("POST", "/ether/plugin-host/notify", { text });
      },
    },
    kinds: {
      async upsert(kind, items) {
        const r = await callJson<{ accepted: number }>("POST", `/ether/plugin-host/kinds/${encodeURIComponent(kind)}/upsert`, { items });
        return r?.accepted ?? 0;
      },
      async delete(kind, externalIds) {
        await callJson("POST", `/ether/plugin-host/kinds/${encodeURIComponent(kind)}/delete`, { externalIds });
      },
      async items(kind, cursor = "", limit = 200) {
        return (await callJson("GET", `/ether/plugin-host/kinds/${encodeURIComponent(kind)}/items?cursor=${encodeURIComponent(cursor)}&limit=${limit}`)) ?? { items: [] };
      },
      async visible(kind, ids, viewerToken) {
        const tok = (viewerToken ?? opts.viewerToken ?? "").trim();
        if (!tok) {
          throw new Error("kinds.visible: no authenticated frontend adapter viewer token on this request");
        }
        if (ids.length > MAX_KIND_VISIBLE_IDS) {
          throw new Error(`kinds.visible: batch larger than ${MAX_KIND_VISIBLE_IDS} ids`);
        }
        const r = await callJson<{ ids: string[] }>(
          "POST",
          `/ether/plugin-host/kinds/${encodeURIComponent(kind)}/visible`,
          { ids },
          false,
          { [HEADER_VIEWER_TOKEN]: tok },
        );
        return r?.ids ?? [];
      },
      async browse(kind, query = {}, viewerToken) {
        const tok = (viewerToken ?? opts.viewerToken ?? "").trim();
        if (!tok) {
          throw new Error("kinds.browse: no authenticated frontend adapter viewer token on this request");
        }
        const r = await callJson<import("./types.ts").KindPage>(
          "POST",
          `/ether/plugin-host/kinds/${encodeURIComponent(kind)}/browse`,
          query,
          false,
          { [HEADER_VIEWER_TOKEN]: tok },
        );
        return r ?? { items: [] };
      },
      async resolveSources(q) {
        const r = await callJson<import("./types.ts").SourceResolveResult>("POST", "/ether/plugin-host/sources/resolve", q, false, resolveHeaders);
        return r?.candidates ?? [];
      },
      async resolveSourcesWithResult(q) {
        const r = await callJson<import("./types.ts").SourceResolveResult>("POST", "/ether/plugin-host/sources/resolve", q, false, resolveHeaders);
        const out: import("./types.ts").SourceResolveResult = { candidates: r?.candidates ?? [] };
        if (r?.indexers !== undefined) out.indexers = r.indexers;
        if (r?.pending !== undefined) out.pending = r.pending;
        if (r?.searchId !== undefined) out.searchId = r.searchId;
        if (r?.done !== undefined) out.done = r.done;
        if (r?.enabled !== undefined) out.enabled = r.enabled;
        if (r?.cachedOnly !== undefined) out.cachedOnly = r.cachedOnly;
        if (r?.probeSkipped !== undefined) out.probeSkipped = r.probeSkipped;
        if (r?.started !== undefined) out.started = r.started;
        return out;
      },
    },
    cache: {
      read: async (blob, range) => { checkDataRange(range); return decodeData((await callJson<{bodyBase64: string}>("POST", "/ether/plugin-host/data/cache.read", [blob, range]))!); },
      stat: async (blob) => {
        const token = opts.viewerToken?.trim();
        return (await callJson<import("./types.ts").CacheStatResult>(
          "POST", "/ether/plugin-host/data/cache.stat", [blob], false,
          token ? { [HEADER_VIEWER_TOKEN]: token } : undefined,
        ))!;
      },
      usage: async (opts) => (await callJson<import("./types.ts").CacheUsageResult>(
        "POST", "/ether/plugin-host/data/cache.usage", [opts],
      ))!,
      rasterize: async (lib, name, blob, opts) => { checkRasterizeOptions(opts); return (await callJson<RasterizeResult>("POST", "/ether/plugin-host/data/cache.rasterize", opts == null ? [lib, name, blob] : [lib, name, blob, opts]))!; },
      async put(libraryKey, name, data, opts) {
        if (opts !== undefined || data === null) {
          const payload = data === null ? null : {bodyBase64: encodeData(data)};
          return (await callJson<{blob: string}>("POST", "/ether/plugin-host/data/cache.put", [libraryKey, name, payload, opts ?? null]))!.blob;
        }
        const resp = await doFetch(`${base}/ether/plugin-host/cache/${encodeURIComponent(libraryKey)}?name=${encodeURIComponent(name)}`, {
          method: "POST",
          headers: { "X-Ether-Plugin-Credential": credential, ...pairingHeaders },
          body: data as BodyInit,
        });
        if (!resp.ok) throw new Error(`plugin-host cache put: status ${resp.status}`);
        return ((await resp.json()) as { blob?: string }).blob ?? "";
      },
      async open(blobRef) {
        const resp = await doFetch(`${base}/ether/plugin-host/cache/${blobRef.replace(/^\//, "")}`, {
          headers: { "X-Ether-Plugin-Credential": credential, ...pairingHeaders },
        });
        if (!resp.ok) throw new Error(`plugin-host cache open: status ${resp.status}`);
        return new Uint8Array(await resp.arrayBuffer());
      },
      async delete(blobRef) {
        await callJson("DELETE", `/ether/plugin-host/cache/${encodeURIComponent(blobRef)}`);
      },
    },
    frontend: {
      quickConnect: {
        initiate: async (device) => (await callJson<import("./types.ts").FrontendPairingStart>("POST", "/ether/plugin-host/frontend/pairing/frontend.quickConnect.initiate", device))!,
        poll: async (secret) => (await callJson<import("./types.ts").FrontendPairingPoll>("POST", "/ether/plugin-host/frontend/pairing/frontend.quickConnect.poll", secret))!,
      },
      exchangeCode: async (code) => (await callJson<import("./types.ts").FrontendPairingGrant>("POST", "/ether/plugin-host/frontend/pairing/frontend.exchangeCode", code))!,
      async reportPlayback(report) {
        const token = (opts.viewerToken ?? "").trim();
        if (!token) throw new Error("playback report needs an authenticated adapter request");
        await callJson("POST", "/ether/plugin-host/frontend/report-playback", report, false, {
          [HEADER_VIEWER_TOKEN]: token,
        });
      },
      async streamUrl(viewerId: number, itemRef: string, partIndexOrOpts?: number | import("./types.ts").StreamUrlOptions): Promise<string> {
        const streamOpts = normalizeStreamUrlOptions(partIndexOrOpts);
        const tok = (opts.viewerToken ?? "").trim();
        const r = await callJson<{ url: string }>(
          "POST",
          "/ether/plugin-host/frontend/stream-url",
          {
            viewerId,
            itemRef,
            ...(streamOpts.partIndex === undefined ? {} : { partIndex: streamOpts.partIndex }),
            ...(streamOpts.source === undefined ? {} : { source: streamOpts.source }),
            ...(streamOpts.fallback ? { fallback: true } : {}),
            ...(streamOpts.absolute ? { absolute: true } : {}),
            ...(streamOpts.wait ? { wait: streamOpts.wait } : {}),
            ...(streamOpts.deviceName === undefined ? {} : { deviceName: streamOpts.deviceName }),
          },
          false,
          tok ? { [HEADER_VIEWER_TOKEN]: tok } : undefined,
        );
        return r?.url ?? "";
      },
      async artUrl(itemRef: string | import("./types.ts").DirectoryArtUrlOptions, options: import("./types.ts").ArtUrlOptions = {}): Promise<string> {
        const token = (opts.viewerToken ?? "").trim();
        if (!token) throw new Error("art URL needs an authenticated adapter request");
        const r = await callJson<{ url: string }>(
          "POST", "/ether/plugin-host/frontend/art-url",
          typeof itemRef === "string" ? { itemRef, role: options.role, absolute: options.absolute } : itemRef, false,
          { [HEADER_VIEWER_TOKEN]: token },
        );
        return r?.url ?? "";
      },
    },
    ai: {
      async complete<T = unknown>(req: AICompleteRequest): Promise<AICompleteResponse<T>> {
        const tok = (opts.viewerToken ?? "").trim();
        return (
          (await callJson<AICompleteResponse<T>>(
            "POST",
            "/ether/plugin-host/ai/complete",
            req,
            false,
            tok ? { [HEADER_VIEWER_TOKEN]: tok } : undefined,
          )) ?? { text: "" }
        );
      },
    },
    media: {
      async probe(source: import("./types.ts").PlayableSource): Promise<MediaProbeResult> {
        const tok = (opts.viewerToken ?? "").trim();
        return (
          (await callJson<MediaProbeResult>(
            "POST",
            "/ether/plugin-host/media/probe",
            source,
            false,
            tok ? { [HEADER_VIEWER_TOKEN]: tok } : undefined,
          )) ?? { durationSec: 0, container: "", width: 0, height: 0, sizeBytes: 0 }
        );
      },
    },
    async log(level: string, message: string, attrs?: Record<string, unknown>): Promise<void> {
      await callJson("POST", "/ether/plugin-host/log", { level, message, attrs });
    },
    abort(message = "aborted"): never {
      throw new Error(message);
    },
  };
}

function normalizeFetchRequest(req: HostFetchRequest): HostFetchRequest {
  return {
    timeoutMs: req.timeoutMs,
    method: req.method ?? "GET",
    url: req.url,
    ...(req.httpBasicAuth !== undefined ? { httpBasicAuth: req.httpBasicAuth } : {}),
    headers: req.headers ?? {},
    ...(req.keepHeadersOnRedirect !== undefined ? { keepHeadersOnRedirect: req.keepHeadersOnRedirect } : {}),
    ...(req.bodyBase64 !== undefined ? { bodyBase64: req.bodyBase64 } : { body: req.body ?? "" }),
  };
}

async function doRemoteFetch(
  doFetch: typeof fetch,
  req: HostFetchRequest,
): Promise<HostFetchResponse> {
  const resp = await doFetch(req.url, {
    method: req.method ?? "GET",
    headers: req.headers,
    body: req.body,
    signal: req.timeoutMs && req.timeoutMs > 0 ? AbortSignal.timeout(req.timeoutMs) : undefined,
  });
  const outHeaders: Record<string, string> = {};
  resp.headers.forEach((v, k) => {
    outHeaders[k] = v;
  });
  return {
    status: resp.status,
    headers: outHeaders,
    body: await resp.text(),
  };
}

function fetchOriginKey(rawUrl: string): string {
  try {
    const u = new URL(rawUrl.trim());
    if (u.protocol !== "http:" && u.protocol !== "https:") return "";
    const host = u.hostname.toLowerCase().replace(/\.$/, "");
    if (!host) return "";
    const port = u.port || (u.protocol === "https:" ? "443" : "80");
    return `${u.protocol}//${host}:${port}`;
  } catch {
    return "";
  }
}

function scheduleFetchManyOrder(requests: HostFetchRequest[]): number[] {
  if (requests.length <= 1) return requests.map((_, i) => i);
  const keys: string[] = [];
  const buckets = new Map<string, number[]>();
  for (let i = 0; i < requests.length; i++) {
    const key = fetchOriginKey(requests[i]!.url);
    let bucket = buckets.get(key);
    if (!bucket) {
      bucket = [];
      buckets.set(key, bucket);
      keys.push(key);
    }
    bucket.push(i);
  }
  const order: number[] = [];
  while (order.length < requests.length) {
    for (const key of keys) {
      const bucket = buckets.get(key)!;
      if (bucket.length > 0) order.push(bucket.shift()!);
    }
  }
  return order;
}

function fetchErrorFromUnknown(err: unknown): HostFetchError {
  if (err && typeof err === "object") {
    const e = err as { name?: unknown; code?: unknown; message?: unknown };
    if (typeof e.code === "string" && e.code) {
      return { code: e.code, message: String(e.message ?? e.code) };
    }
    if (e.name === "TimeoutError" || e.name === "AbortError") {
      return { code: "timeout", message: String(e.message ?? "host call timed out") };
    }
    if (typeof e.message === "string" && e.message) {
      return { code: "host_error", message: e.message };
    }
  }
  return { code: "host_error", message: String(err ?? "request failed") };
}

class OriginGate {
  private active = 0;
  private readonly waiters: Array<() => void> = [];
  private readonly limit: number;
  constructor(limit: number) {
    this.limit = limit;
  }
  async acquire(): Promise<() => void> {
    if (this.active >= this.limit) {
      await new Promise<void>((resolve) => this.waiters.push(resolve));
    }
    this.active++;
    let released = false;
    return () => {
      if (released) return;
      released = true;
      this.active--;
      const next = this.waiters.shift();
      if (next) next();
    };
  }
}

async function runRemoteFetchMany(
  requests: HostFetchRequest[],
  opts: HostFetchManyOptions | undefined,
  runOne: (req: HostFetchRequest) => Promise<HostFetchResponse>,
): Promise<HostFetchManyResult[]> {
  const list = requests ?? [];
  if (list.length > MaxFetchManyRequests) {
    throw new Error(`http.fetchMany accepts at most ${MaxFetchManyRequests} requests per call`);
  }
  let concurrency = DefaultFetchManyConcurrency;
  if (opts?.concurrency !== undefined) {
    if (!Number.isInteger(opts.concurrency) || opts.concurrency < 0) {
      throw new Error("http.fetchMany concurrency must be a non-negative integer");
    }
    if (opts.concurrency > 0) {
      concurrency = Math.min(opts.concurrency, MaxFetchManyConcurrency);
    }
  }
  if (list.length === 0) return [];
  const results = new Array<HostFetchManyResult>(list.length);
  const order = scheduleFetchManyOrder(list);
  const originGates = new Map<string, OriginGate>();
  let cursor = 0;
  const workerCount = Math.min(concurrency, list.length);
  const workers = Array.from({ length: workerCount }, async () => {
    while (cursor < order.length) {
      const idx = order[cursor++]!;
      const req = list[idx]!;
      const origin = fetchOriginKey(req.url);
      let release = () => {};
      if (origin) {
        let gate = originGates.get(origin);
        if (!gate) {
          gate = new OriginGate(DefaultMaxFetchPerHost);
          originGates.set(origin, gate);
        }
        release = await gate.acquire();
      }
      try {
        results[idx] = await runOne(req);
      } catch (err) {
        results[idx] = { error: fetchErrorFromUnknown(err) };
      } finally {
        release();
      }
    }
  });
  await Promise.all(workers);
  return results;
}
