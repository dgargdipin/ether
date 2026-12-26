import type { ArtworkStorage } from "../pages/cache/CacheArtwork";
import type { CacheSnapshot, ReleaseDetail } from "../pages/cache/Cache";
import type { EtherConfig } from "../lib/types";

type MockVaultRelease = {
  key: string;
  name: string;
  kind: string;
  size: number;
  added: string;
  lastUsed: string;
  uses: number;
  health: string;
  source: string;
  sourceName: string;
  sourceKind: "indexer" | "removed" | "upload" | "import" | "legacy" | "";
};

function compareText(a: string, b: string) {
  return a < b ? -1 : a > b ? 1 : 0;
}

/** Offline-only fixtures used by the preview and UI tests. */
export function createCacheMock(
  restartRequired = false,
  titleName?: (key: number) => string | undefined,
  preloadPreview?: string | null,
) {
  const GiB = 1024 ** 3;
  const artwork: ArtworkStorage = {
    totalBytes: Math.round(2.4 * GiB),
    keptBytes: Math.round(1.6 * GiB),
    workingBytes: Math.round(0.7 * GiB),
    images: 11842,
    packs: 39,
    budgetBytes: 6 * GiB,
    fixedBytes: 0,
    locked: false,
  };
  const files: NonNullable<CacheSnapshot["files"]> = [
    {
      libraryKey: "pk-demo-recordings",
      library: "Recordings",
      ref: "blob:" + "a".repeat(64),
      name: "Archive-one.iso",
      size: 15 * GiB,
      lastOpen: new Date(Date.now() - 3600000).toISOString(),
      inUse: false,
    },
    {
      libraryKey: "pk-demo-recordings",
      library: "Recordings",
      ref: "blob:" + "b".repeat(64),
      name: "Archive-two.iso",
      size: 3 * GiB,
      lastOpen: new Date().toISOString(),
      inUse: true,
    },
    {
      libraryKey: "pk-demo-recordings",
      library: "Recordings",
      ref: "blob:" + "c".repeat(64),
      name: "Library-backup.iso",
      size: 4 * GiB,
      lastOpen: new Date(Date.now() - 7200000).toISOString(),
      inUse: false,
      retained: true,
    },
  ];
  const releases: CacheSnapshot["releases"] = [
    {
      ReleaseID: "demo-arrival-1080",
      Title: "Arrival",
      Bytes: 5.3 * GiB,
      Size: 8 * GiB,
      Segments: 1400,
      Plays: 4,
      LastUsed: new Date(Date.now() - 1200000).toISOString(),
      LastPlayed: new Date().toISOString(),
      Pins: ["owner"],
      reason: {
        causes: [{ code: "playing", firstSeen: new Date(Date.now() - 3600000).toISOString() }],
        retention: { kind: "pinned", pins: ["owner"] },
        file: "Arrival.2016.1080p.mkv",
        source: "Arrival.2016.1080p.BluRay.x264.DTS-HD-SPARKS",
        indexer: "NZBgeek",
        origin: "Usenet",
        ratingKey: 100000,
        cachedAt: new Date(Date.now() - 3600000).toISOString(),
      },
    },
    {
      ReleaseID: "demo-severance-s02e03",
      Title: "Severance · S02E03 · Who Is Alive?",
      Bytes: 2.1 * GiB,
      Size: 3 * GiB,
      Segments: 540,
      Plays: 2,
      LastUsed: new Date(Date.now() - 3600000).toISOString(),
      LastPlayed: new Date().toISOString(),
      Pins: ["playback:inprogress"],
      reason: {
        causes: [
          { code: "unfinished", firstSeen: new Date(Date.now() - 7200000).toISOString() },
          { code: "next-episode", firstSeen: new Date(Date.now() - 7200000).toISOString() },
        ],
        retention: { kind: "pinned", pins: ["playback:inprogress"] },
        file: "Severance.S02E03.1080p.mkv",
        source: "Severance.S02E03.1080p.WEB-DL.DDP5.1.Atmos.H.265-FLUX",
        indexer: "Torrentio",
        origin: "Real-Debrid",
        ratingKey: 400000,
        cachedAt: new Date(Date.now() - 7200000).toISOString(),
      },
    },
    {
      ReleaseID: "demo-dune-2160",
      Title: "Dune: Part Two",
      Bytes: 7.8 * GiB,
      Size: 22 * GiB,
      Segments: 2000,
      Plays: 3,
      LastUsed: new Date(Date.now() - 7200000).toISOString(),
      LastPlayed: new Date(Date.now() - 86400000).toISOString(),
      Pins: ["preloaded"],
      reason: {
        causes: [
          {
            code: "shelf",
            firstSeen: new Date(Date.now() - 86400000).toISOString(),
            shelf: { reasonCodes: ["household-viewing"], score: 85, state: "fetched" },
          },
        ],
        retention: { kind: "pinned", pins: ["preloaded"] },
        file: "Dune.Part.Two.2024.2160p.mkv",
        source: "Dune.Part.Two.2024.2160p.UHD.BluRay.Remux.DV.HDR10.TrueHD.7.1.Atmos-FraMeSToR",
        indexer: "DrunkenSlug",
        origin: "Usenet",
        ratingKey: 100002,
        cachedAt: new Date(Date.now() - 86400000).toISOString(),
      },
    },
    {
      ReleaseID: "demo-interstellar-1080",
      Title: "Interstellar",
      Bytes: 32 * 1024 ** 2,
      Size: 12 * GiB,
      Segments: 8,
      Plays: 0,
      LastUsed: new Date(Date.now() - 100000).toISOString(),
      LastPlayed: "0001-01-01T00:00:00Z",
      Pins: [],
      reason: {
        causes: [{ code: "unrecorded" }],
        retention: {
          kind: "expiry",
          days: 30,
          until: new Date(Date.now() + 86400000).toISOString(),
        },
        file: "Interstellar.2014.1080p.mkv",
        source: "",
        origin: "TorBox",
        indexer: "Prowlarr",
      },
    },
    {
      ReleaseID: "bd959c0598e2818d872b8f0e2a1c9d44",
      Title: "bd959c0598e2818d872b8f0e2a1c9d44",
      Bytes: 10.2 * 1024 ** 2,
      Size: 0,
      Segments: 21,
      Plays: 0,
      LastUsed: new Date(Date.now() - 300000).toISOString(),
      LastPlayed: "0001-01-01T00:00:00Z",
      Pins: [],
      reason: {
        causes: [{ code: "quality-check", firstSeen: new Date(Date.now() - 300000).toISOString() }],
        retention: { kind: "lru" },
        file: "bd959c0598e2818d872b8f0e2a1c9d44.mkv",
        source: "The.Americans.2013.S03E01.1080p.BRRip.x264-HiQVE",
        origin: "Usenet",
        indexer: "NZBgeek",
        cachedAt: new Date(Date.now() - 300000).toISOString(),
      },
    },
  ];

  const details: Record<string, ReleaseDetail> = {
    "demo-arrival-1080": {
      releaseId: "demo-arrival-1080",
      segments: 1400,
      estimatedTotal: 2112,
      spanCount: 2,
      spans: [
        { start: 0, end: 1397 },
        { start: 2110, end: 2111 },
      ],
      coverage: Array.from({ length: 48 }, (_, i) => (i < 32 || i === 47 ? 1 : 0)),
      firstCached: new Date(Date.now() - 3600000).toISOString(),
    },
    "demo-severance-s02e03": {
      releaseId: "demo-severance-s02e03",
      segments: 540,
      estimatedTotal: 772,
      spanCount: 2,
      spans: [
        { start: 0, end: 31 },
        { start: 260, end: 767 },
      ],
      coverage: Array.from({ length: 48 }, (_, i) => (i < 2 || (i >= 16 && i < 47) ? 1 : 0)),
      firstCached: new Date(Date.now() - 7200000).toISOString(),
    },
    "demo-dune-2160": {
      releaseId: "demo-dune-2160",
      segments: 2000,
      estimatedTotal: 5640,
      spanCount: 1,
      spans: [{ start: 0, end: 1999 }],
      coverage: Array.from({ length: 48 }, (_, i) => (i < 17 ? 1 : 0)),
      firstCached: new Date(Date.now() - 86400000).toISOString(),
    },
    "demo-interstellar-1080": {
      releaseId: "demo-interstellar-1080",
      segments: 8,
      estimatedTotal: 3072,
      spanCount: 2,
      spans: [
        { start: 0, end: 5 },
        { start: 3070, end: 3071 },
      ],
      coverage: Array.from({ length: 48 }, (_, i) => (i === 0 || i === 47 ? 0.5 : 0)),
      firstCached: new Date(Date.now() - 100000).toISOString(),
    },
    bd959c0598e2818d872b8f0e2a1c9d44: {
      releaseId: "bd959c0598e2818d872b8f0e2a1c9d44",
      segments: 21,
      estimatedTotal: 21,
      spanCount: 1,
      spans: [{ start: 0, end: 20 }],
      coverage: Array.from({ length: 48 }, () => 1),
      firstCached: new Date(Date.now() - 300000).toISOString(),
    },
  };

  const vaultImports = new Map<
    string,
    { id: string; state: string; imported: number; failed: number }
  >();
  const now = Date.now();
  const baseVaultReleases: MockVaultRelease[] = [
    {
      key: "mock-vault-dune",
      name: "Dune.Part.Two.2024.2160p.WEB-DL",
      kind: "usenet",
      size: 18 * GiB,
      added: new Date(now - 5 * 86400_000).toISOString(),
      lastUsed: new Date(now - 20 * 60_000).toISOString(),
      uses: 7,
      health: "ok",
      source: "idx_alpha_01",
      sourceName: "Indexer A",
      sourceKind: "indexer",
    },
    {
      key: "mock-vault-severance",
      name: "Severance.S02E03.1080p.WEB-DL",
      kind: "torrent",
      size: 3 * GiB,
      added: new Date(now - 3 * 86400_000).toISOString(),
      lastUsed: new Date(now - 2 * 3600_000).toISOString(),
      uses: 4,
      health: "ok",
      source: "idx_beta_02",
      sourceName: "Indexer B",
      sourceKind: "indexer",
    },
    {
      key: "mock-vault-interstellar",
      name: "Interstellar.2014.1080p.BluRay",
      kind: "usenet",
      size: 12 * GiB,
      added: new Date(now - 14 * 86400_000).toISOString(),
      lastUsed: new Date(now - 86400_000).toISOString(),
      uses: 2,
      health: "unknown",
      source: "idx_removed_99",
      sourceName: "Removed indexer",
      sourceKind: "removed",
    },
    {
      key: "mock-vault-blade-runner",
      name: "Blade.Runner.2049.2160p.Remux",
      kind: "usenet",
      size: 26 * GiB,
      added: new Date(now - 86400_000).toISOString(),
      lastUsed: "",
      uses: 0,
      health: "dead",
      source: "owner:upload",
      sourceName: "Uploaded",
      sourceKind: "upload",
    },
  ];
  const vaultRelease: MockVaultRelease = {
    key: "mock-vault-arrival",
    name: "Arrival",
    kind: "usenet",
    size: 8 * GiB,
    added: new Date(now).toISOString(),
    lastUsed: "",
    uses: 0,
    health: "unknown",
    source: "import:folder",
    sourceName: "Imported",
    sourceKind: "import",
  };

  return (
    method: string,
    seg: string[],
    body: unknown,
    cfg: EtherConfig,
    clustered = false,
    includeFiles = false,
    searchParams?: URLSearchParams,
  ) => {
    if (seg[0] !== "cache") return undefined;
    if (seg[1] === "vault") {
      if (method === "GET" && seg[2] === "releases") {
        const q = (searchParams?.get("q") ?? "").trim().toLowerCase();
        const kind = (searchParams?.get("kind") ?? "").trim();
        const healthFilter = (searchParams?.get("health") ?? "").trim();
        const sort = (searchParams?.get("sort") ?? "").trim() || "lastUsed";
        const dirParam = (searchParams?.get("dir") ?? "").trim().toLowerCase();
        const desc =
          dirParam === "desc"
            ? true
            : dirParam === "asc"
              ? false
              : sort === "lastUsed" || sort === "added" || sort === "size" || sort === "uses";
        const rows = (
          vaultImports.size ? [...baseVaultReleases, vaultRelease] : [...baseVaultReleases]
        ).filter((r) => {
          if (q && !r.name.toLowerCase().includes(q)) return false;
          if (kind && r.kind !== kind) return false;
          if (healthFilter && r.health !== healthFilter) return false;
          return true;
        });
        rows.sort((a, b) => {
          let cmp = 0;
          switch (sort) {
            case "name":
              cmp = compareText(a.name.toLowerCase(), b.name.toLowerCase());
              break;
            case "kind":
              cmp = compareText(a.kind, b.kind);
              break;
            case "size":
              cmp = a.size - b.size;
              break;
            case "added":
              cmp = compareText(a.added, b.added);
              break;
            case "uses":
              cmp = a.uses - b.uses;
              break;
            case "health":
              cmp = compareText(a.health, b.health);
              break;
            case "source":
              cmp = compareText(a.sourceName.toLowerCase(), b.sourceName.toLowerCase());
              break;
            case "lastUsed":
            default:
              cmp = compareText(a.lastUsed, b.lastUsed);
              break;
          }
          if (cmp === 0) cmp = compareText(a.key, b.key);
          return desc ? -cmp : cmp;
        });
        return { status: 200, body: { rows } };
      }
      if (method === "POST" && seg[2] === "import" && seg.length === 3) {
        const path = (body as { path?: unknown } | null)?.path;
        const upload = body instanceof FormData && body.get("file") instanceof File;
        if (!upload && !(typeof path === "string" && path.trim())) {
          return { status: 400, body: null };
        }
        const id = `mock-vault-import-${vaultImports.size + 1}`;
        vaultImports.set(id, { id, state: "done", imported: vaultImports.size ? 0 : 1, failed: 0 });
        return { status: 202, body: { id } };
      }
      if (method === "GET" && seg[2] === "import" && seg.length === 4) {
        const job = vaultImports.get(seg[3] ?? "");
        return job ? { status: 200, body: job } : { status: 404, body: null };
      }
      return { status: 404, body: null };
    }
    if (seg[1] === "artwork") {
      if (method === "PUT") {
        artwork.fixedBytes = (body as { fixedBytes: number }).fixedBytes;
        artwork.budgetBytes = artwork.fixedBytes || 6 * GiB;
        return { status: 204 };
      }
      if (method === "POST" && seg[2] === "clear-working") {
        artwork.totalBytes -= artwork.workingBytes;
        artwork.workingBytes = 0;
        artwork.images = 7924;
        artwork.packs = 26;
        return { status: 204 };
      }
      return { status: 200, body: artwork };
    }
    const requestedBytes = cfg.cache.memoryBytes ?? 0;
    const limitBytes = Math.min(requestedBytes, 4 * GiB);
    if (method === "GET" && seg.length === 1) {
      const hasSelection = !preloadPreview || preloadPreview === "deferred";
      const zeroTitles = preloadPreview === "zero";
      return {
        status: 200,
        body: {
          clustered,
          restartRequired,
          shared: cfg.cache.storage === "shared",
          used:
            releases.reduce((sum, r) => sum + r.Bytes, 0) +
            files.reduce((sum, f) => sum + f.size, 0),
          ...(includeFiles ? { files } : {}),
          budget: cfg.cache.budgetBytes,
          memory: { requestedBytes, limitBytes, usedBytes: Math.floor(limitBytes / 3) },
          directory: cfg.cache.dir,
          protectedBytes:
            releases.filter((r) => r.Pins?.length).reduce((sum, r) => sum + r.Bytes, 0) +
            files.filter((file) => file.inUse || file.retained).reduce((sum, f) => sum + f.size, 0),
          releases,
          preload: {
            state:
              preloadPreview === "deferred"
                ? "waiting"
                : hasSelection || zeroTitles
                  ? "ready"
                  : "idle",
            message: "",
            ...(preloadPreview === "deferred" ? { deferredReason: "playback" } : {}),
            ...(zeroTitles ? { emptySelectionReason: "no-viewers" } : {}),
            ...(hasSelection || zeroTitles
              ? { lastSelectedAt: new Date(Date.now() - 12 * 60_000).toISOString() }
              : {}),
            title: "",
            fetched: 0,
            size: 0,
            allocated: hasSelection ? 7 * GiB : 0,
            ready: hasSelection ? 1 : 0,
            failed: hasSelection ? 7 : 0,
            paused: false,
            ...(hasSelection
              ? { failureSummary: { unavailable: 4, unplayable: 2, service: 1 } }
              : {}),
            items: hasSelection
              ? [
                  {
                    key: 400001,
                    title: "Severance · S02E04 · Woe's Hollow",
                    releaseId: "demo-severance-s02e04",
                    size: 3 * GiB,
                    complete: true,
                    state: "cached",
                  },
                  {
                    key: 100001,
                    title: "The Wild Robot",
                    releaseId: "demo-wild-robot",
                    size: 4 * GiB,
                    complete: false,
                    state: "queued",
                  },
                ]
              : [],
            viewers: hasSelection ? 3 : 0,
            selection: hasSelection
              ? [
                  {
                    key: 400001,
                    title: "Severance · S02E04 · Woe's Hollow",
                    type: "episode",
                    score: 91,
                    catalogue: 88,
                    household: 96,
                    reason:
                      "Recent viewing from 3 household viewers · next in a household viewing sequence",
                    reasonCodes: ["household-viewing", "next-in-sequence"],
                    reasonArgs: { viewers: 3 },
                    state: "cached",
                  },
                  {
                    key: 100001,
                    title: "The Wild Robot",
                    type: "movie",
                    score: 85,
                    catalogue: 80,
                    household: 88,
                    reason: "Recent viewing from 2 household viewers",
                    reasonCodes: ["household-viewing"],
                    reasonArgs: { viewers: 2 },
                    state: "queued",
                  },
                  {
                    key: 100002,
                    title: "Dune: Part Two",
                    type: "movie",
                    score: 72,
                    catalogue: 94,
                    household: 60,
                    reason: "Matches household genre interests",
                    reasonCodes: ["household-genres"],
                    state: "failed",
                  },
                ]
              : [],
          },
          metrics: { hits: 824, misses: 96, servedBytes: 42 * GiB, evictedBytes: 18 * GiB },
          prefetch: {
            queued: 1,
            running: 1,
            completed: 18,
            failed: 1,
            dropped: 0,
            current: { title: "Severance · S02E04 · Woe's Hollow", cause: "next-episode" },
          },
        } satisfies CacheSnapshot,
      };
    }
    if (method === "GET" && seg[1] === "releases" && seg[2]) {
      const detail = details[decodeURIComponent(seg[2])];
      return detail ? { status: 200, body: detail } : { status: 404, body: null };
    }
    if (seg[1] === "warming") {
      if (method === "GET")
        return {
          status: 200,
          body: {
            titles: (cfg.cache.keepWarmTitles ?? []).map((key) => ({
              key,
              title: titleName?.(key) ?? "Arrival",
            })),
            speculative: cfg.cache.speculativeWarming !== "off",
          },
        };
      if (method === "POST") {
        const b = body as { key?: number; pinned?: boolean; speculative?: boolean };
        if (b.key && b.pinned !== undefined)
          cfg.cache.keepWarmTitles = b.pinned
            ? [...new Set([...(cfg.cache.keepWarmTitles ?? []), b.key])]
            : (cfg.cache.keepWarmTitles ?? []).filter((k) => k !== b.key);
        if (b.speculative !== undefined)
          cfg.cache.speculativeWarming = b.speculative ? "on" : "off";
        return { status: 204, body: null };
      }
    }
    if (method === "POST" && seg[1] === "clear-file") {
      const target = body as { libraryKey: string; ref: string };
      const index = files.findIndex(
        (file) => file.libraryKey === target.libraryKey && file.ref === target.ref,
      );
      if (index < 0) return { status: 404, body: null };
      if (files[index]!.retained)
        return { status: 409, body: { error: { code: "cache_file_retained" } } };
      if (files[index]!.inUse)
        return { status: 409, body: { error: { code: "cache_file_in_use" } } };
      files.splice(index, 1);
      return { status: 204, body: null };
    }
    if (method === "POST" && seg[1] === "pin") {
      const b = body as { releaseId: string; pinned: boolean };
      const r = releases.find((r) => r.ReleaseID === b.releaseId);
      if (r)
        r.Pins = b.pinned
          ? [...new Set([...(r.Pins ?? []), "owner"])]
          : (r.Pins?.filter((p) => p !== "owner") ?? []);
      return { status: 204, body: null };
    }
    if (
      (method === "POST" && seg[1] === "clear") ||
      (method === "POST" && seg[1] === "clear-block")
    ) {
      const b = body as { releaseId: string };
      const idx = releases.findIndex((r) => r.ReleaseID === b.releaseId);
      if (idx >= 0) releases.splice(idx, 1);
      return {
        status: 200,
        body: { cleared: true, blocked: seg[1] === "clear-block", message: "Cleared" },
      };
    }
    if (method === "POST" && seg[1] === "preload") return { status: 202, body: null };
    if (method === "POST" && seg[1] === "warm") return { status: 202, body: null };
    return { status: 404, body: null };
  };
}
