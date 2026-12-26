import type { TitleDetail } from "../lib/contract";
import type {
  LocalCandidate,
  LocalFolderHealth,
  LocalFolderRoot,
  LocalPreviewCounts,
  NeedsLookItem,
  PersonalItem,
  ServerFolderListing,
} from "../pages/libraries/localFoldersApi";
import { parseTime } from "../lib/format";
import { posterFor } from "./data";

function json(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { "Content-Type": "application/json" },
  });
}

function errJson(status: number, message: string): Response {
  return json({ error: message }, status);
}

const FOLDER_TREE: Record<string, { parent: string; sub: string[] }> = {
  "/": { parent: "", sub: ["mnt", "srv"] },
  "/srv": { parent: "/", sub: ["backups", "media"] },
  "/srv/backups": { parent: "/srv", sub: [] },
  "/srv/media": {
    parent: "/srv",
    sub: ["4K Archive", "Home Videos", "Movies", "TV Shows"],
  },
  "/srv/media/Movies": {
    parent: "/srv/media",
    sub: ["Classics", "Documentaries", "New Releases", "Sci-Fi"],
  },
  "/srv/media/Movies/Classics": { parent: "/srv/media/Movies", sub: [] },
  "/srv/media/Movies/Documentaries": { parent: "/srv/media/Movies", sub: [] },
  "/srv/media/Movies/New Releases": { parent: "/srv/media/Movies", sub: [] },
  "/srv/media/Movies/Sci-Fi": { parent: "/srv/media/Movies", sub: [] },
  "/srv/media/TV Shows": {
    parent: "/srv/media",
    sub: ["Comedy", "Drama", "Limited Series"],
  },
  "/srv/media/TV Shows/Comedy": { parent: "/srv/media/TV Shows", sub: [] },
  "/srv/media/TV Shows/Drama": { parent: "/srv/media/TV Shows", sub: [] },
  "/srv/media/TV Shows/Limited Series": { parent: "/srv/media/TV Shows", sub: [] },
  "/srv/media/Home Videos": {
    parent: "/srv/media",
    sub: ["2024", "2025 Summer Trip", "Birthdays"],
  },
  "/srv/media/Home Videos/2024": { parent: "/srv/media/Home Videos", sub: [] },
  "/srv/media/Home Videos/2025 Summer Trip": { parent: "/srv/media/Home Videos", sub: ["Hikes"] },
  "/srv/media/Home Videos/2025 Summer Trip/Hikes": {
    parent: "/srv/media/Home Videos/2025 Summer Trip",
    sub: [],
  },
  "/srv/media/Home Videos/Birthdays": { parent: "/srv/media/Home Videos", sub: [] },
  "/srv/media/4K Archive": { parent: "/srv/media", sub: ["Remuxes"] },
  "/srv/media/4K Archive/Remuxes": { parent: "/srv/media/4K Archive", sub: [] },
  "/mnt": { parent: "/", sub: ["nas", "restricted", "usb-drive"] },
  "/mnt/nas": { parent: "/mnt", sub: ["Cinema", "Series"] },
  "/mnt/nas/Cinema": { parent: "/mnt/nas", sub: [] },
  "/mnt/nas/Series": { parent: "/mnt/nas", sub: [] },
  "/mnt/usb-drive": { parent: "/mnt", sub: ["Archive"] },
  "/mnt/usb-drive/Archive": { parent: "/mnt/usb-drive", sub: [] },
};

const PREVIEW_FIXTURES: Record<string, LocalPreviewCounts> = {
  "/srv/media": {
    movies: 1243,
    shows: 310,
    needsLook: 14,
    personal: 3,
    unreadable: 2,
    sampled: 1572,
    capped: false,
  },
  "/srv/media/Movies": {
    movies: 1243,
    shows: 0,
    needsLook: 9,
    personal: 0,
    unreadable: 1,
    sampled: 1253,
    capped: false,
  },
  "/srv/media/TV Shows": {
    movies: 0,
    shows: 310,
    needsLook: 5,
    personal: 0,
    unreadable: 1,
    sampled: 1840,
    capped: false,
  },
  "/srv/media/Home Videos": {
    movies: 0,
    shows: 0,
    needsLook: 0,
    personal: 42,
    unreadable: 0,
    sampled: 42,
    capped: false,
  },
  "/srv/media/4K Archive": {
    movies: 218,
    shows: 14,
    needsLook: 2,
    personal: 0,
    unreadable: 0,
    sampled: 296,
    capped: false,
  },
};

export interface LocalFoldersMockDeps {
  onSourcesChanged?: (libraryId: number, sources: string[]) => void;
}

export function createLocalFoldersMock(deps: LocalFoldersMockDeps) {
  const now = Date.now();
  const eightMinAgo = new Date(now - 8 * 60_000).toISOString();
  const fiveHoursAgo = new Date(now - 5 * 3600_000).toISOString();

  let nextRootId = 103;
  let nextFileId = 800;

  const roots: LocalFolderRoot[] = [
    {
      id: 101,
      libraryId: 1,
      path: "/srv/media/Movies",
      online: true,
      lastScanStarted: eightMinAgo,
      lastScanFinished: eightMinAgo,
      fileCount: 1252,
      needsLookCount: 3,
      unreadableCount: 1,
      createdAt: "2026-10-01T00:00:00Z",
      updatedAt: eightMinAgo,
    },
    {
      id: 102,
      libraryId: 1,
      path: "/mnt/usb-drive/Archive",
      online: false,
      offlineReason: "Folder is empty — was a drive unplugged?",
      lastScanStarted: fiveHoursAgo,
      lastScanFinished: fiveHoursAgo,
      fileCount: 318,
      needsLookCount: 0,
      unreadableCount: 0,
      createdAt: "2026-10-05T00:00:00Z",
      updatedAt: fiveHoursAgo,
    },
  ];

  const needsLookItems: (NeedsLookItem & { libraryId: number })[] = [
    {
      fileId: 501,
      rootId: 101,
      libraryId: 1,
      relPath: "Sci-Fi/Solaris.mkv",
      size: 14_820_000_000,
      matchKind: "movie",
      source: "parse+search",
      confidence: 0.62,
      candidates: [
        { tmdb: 593, title: "Solaris", year: 1972, kind: "movie", score: 0.62 },
        { tmdb: 2103, title: "Solaris", year: 2002, kind: "movie", score: 0.58 },
        { tmdb: 1398, title: "Stalker", year: 1979, kind: "movie", score: 0.41 },
      ],
    },
    {
      fileId: 502,
      rootId: 101,
      libraryId: 1,
      relPath: "4K/Dune.2160p.UHD.BluRay.mkv",
      size: 24_450_000_000,
      matchKind: "movie",
      source: "parse+search",
      confidence: 0.66,
      candidates: [
        { tmdb: 438631, title: "Dune", year: 2021, kind: "movie", score: 0.66 },
        { tmdb: 841, title: "Dune", year: 1984, kind: "movie", score: 0.64 },
        { tmdb: 693134, title: "Dune: Part Two", year: 2024, kind: "movie", score: 0.48 },
      ],
    },
    {
      fileId: 503,
      rootId: 101,
      libraryId: 1,
      relPath: "TV/The Office/Season 01/The.Office.S01E01.mkv",
      season: 1,
      episodes: [1],
      size: 1_850_000_000,
      matchKind: "episode",
      source: "parse+search",
      confidence: 0.69,
      candidates: [
        { tmdb: 2316, title: "The Office", year: 2005, kind: "episode", score: 0.69 },
        { tmdb: 2996, title: "The Office", year: 2001, kind: "episode", score: 0.65 },
        { tmdb: 8592, title: "Parks and Recreation", year: 2009, kind: "episode", score: 0.31 },
      ],
    },
    {
      fileId: 504,
      rootId: 101,
      libraryId: 1,
      relPath: "TV/The Office/Season 01/The.Office.Pilot.mkv",
      size: 1_850_000_000,
      matchKind: "episode",
      source: "parse+search",
      confidence: 0.69,
      candidates: [{ tmdb: 2316, title: "The Office", year: 2005, kind: "episode", score: 0.69 }],
    },
  ];

  const personalItems: PersonalItem[] = [
    {
      fileId: 701,
      rootId: 101,
      libraryId: 1,
      relPath: "Family/2025 Summer Trip/Lake Cabin Weekend.mp4",
      folderChain: ["2025 Summer Trip"],
      title: "Lake Cabin Weekend",
      size: 2_450_000_000,
      modTime: "2025-07-19T18:22:00Z",
    },
    {
      fileId: 702,
      rootId: 101,
      libraryId: 1,
      relPath: "Family/2025 Summer Trip/Kayaking at Sunrise.mp4",
      folderChain: ["2025 Summer Trip"],
      title: "Kayaking at Sunrise",
      size: 1_820_000_000,
      modTime: "2025-07-20T06:45:00Z",
    },
    {
      fileId: 703,
      rootId: 101,
      libraryId: 1,
      relPath: "Family/2025 Summer Trip/Hikes/Ridge Trail.mov",
      folderChain: ["2025 Summer Trip", "Hikes"],
      title: "Ridge Trail",
      size: 3_110_000_000,
      modTime: "2025-07-21T14:10:00Z",
    },
    {
      fileId: 704,
      rootId: 101,
      libraryId: 1,
      relPath: "Family/Birthdays/Maya 8th Birthday.mp4",
      folderChain: ["Birthdays"],
      title: "Maya 8th Birthday",
      size: 1_640_000_000,
      modTime: "2025-04-12T16:30:00Z",
    },
    {
      fileId: 705,
      rootId: 101,
      libraryId: 1,
      relPath: "Family/Birthdays/Grandpa 70th Dinner.mp4",
      folderChain: ["Birthdays"],
      title: "Grandpa 70th Dinner",
      size: 2_980_000_000,
      modTime: "2024-11-03T20:15:00Z",
    },
    {
      fileId: 706,
      rootId: 101,
      libraryId: 1,
      relPath: "Family/First Snow in the Backyard.mov",
      folderChain: [],
      title: "First Snow in the Backyard",
      size: 890_000_000,
      modTime: "2025-12-01T09:12:00Z",
    },
    {
      fileId: 707,
      rootId: 101,
      libraryId: 1,
      relPath: "Family/School Piano Recital.mp4",
      folderChain: [],
      title: "School Piano Recital",
      size: 1_420_000_000,
      modTime: "2025-05-28T19:00:00Z",
    },
  ];

  // Candidate poster lookup so POST /catalog/title/:key returns SVG artwork in mock mode.
  const candidateTitles = new Map<string, TitleDetail>();
  const registerCandidate = (c: LocalCandidate) => {
    if (!c.tmdb || !c.title) return;
    const isShow = c.kind === "episode" || c.kind === "show";
    const key = String((isShow ? 2 : 1) * 1_000_000_000_000_000 + Math.trunc(c.tmdb));
    if (candidateTitles.has(key)) return;
    candidateTitles.set(key, {
      isReleased: true,
      key,
      type: isShow ? "show" : "movie",
      tmdbId: c.tmdb,
      title: c.title,
      year: c.year,
      poster: posterFor(key, c.title, c.year),
      genres: [],
      summary: `${c.title}${c.year ? ` (${c.year})` : ""}`,
    });
  };
  for (const item of needsLookItems) {
    for (const c of item.candidates) registerCandidate(c);
  }

  function previewFor(rawPath: string): LocalPreviewCounts | null {
    const clean = rawPath.trim().replace(/\/+$/, "") || "/";
    if (clean.toLowerCase().includes("restricted") || clean.toLowerCase().includes("unreadable")) {
      return null;
    }
    return (
      PREVIEW_FIXTURES[clean] ?? {
        movies: 184,
        shows: 26,
        needsLook: 3,
        personal: 4,
        unreadable: 0,
        sampled: 412,
        capped: false,
      }
    );
  }

  function browseFolders(rawPath: string): ServerFolderListing | null {
    const clean = rawPath.trim() ? rawPath.trim().replace(/\/+$/, "") || "/" : "/srv/media";
    if (clean.toLowerCase().includes("restricted") || clean.toLowerCase().includes("unreadable")) {
      return null;
    }
    const known = FOLDER_TREE[clean];
    if (known) {
      const sep = clean === "/" ? "" : "/";
      return {
        path: clean,
        parent: known.parent,
        folders: known.sub.map((name) => ({ name, path: `${clean}${sep}${name}` })),
      };
    }
    // Windows drive or UNC share typed into browser
    if (/^[a-zA-Z]:[\\/]/.test(clean) || /^\\\\/.test(clean)) {
      const sep = clean.includes("\\") ? "\\" : "/";
      const trimmed = clean.replace(/[\\/]+$/, "");
      return {
        path: trimmed,
        parent: "",
        folders: [
          { name: "Movies", path: `${trimmed}${sep}Movies` },
          { name: "TV Shows", path: `${trimmed}${sep}TV Shows` },
          { name: "Home Videos", path: `${trimmed}${sep}Home Videos` },
        ],
      };
    }
    return null;
  }

  const changed = (libraryId: number) =>
    deps.onSourcesChanged?.(
      libraryId,
      roots.filter((r) => r.libraryId === libraryId).map((r) => `folder:${r.id}`),
    );

  return {
    roots(): LocalFolderRoot[] {
      return [...roots];
    },

    title(key: string): TitleDetail | null {
      return candidateTitles.get(key) ?? null;
    },

    handle(
      method: string,
      seg: string[],
      url: URL,
      body: Record<string, unknown>,
    ): Response | null {
      if (seg[0] !== "local-folders") return null;

      // GET /local-folders/roots & POST /local-folders/roots
      if (seg[1] === "roots" && !seg[2]) {
        if (method === "GET") {
          const libId = Number(url.searchParams.get("libraryId") ?? 0);
          const list = libId > 0 ? roots.filter((r) => r.libraryId === libId) : [...roots];
          return json({ roots: list });
        }
        if (method === "POST") {
          const libraryId = Number(body.libraryId ?? 0);
          const path = String(body.path ?? "").trim();
          if (!libraryId || !path) return errJson(400, "Library and folder path are required");
          const preview = previewFor(path);
          const ts = new Date().toISOString();
          const root: LocalFolderRoot = {
            id: nextRootId++,
            libraryId,
            path,
            online: preview !== null,
            offlineReason: preview === null ? "Can't reach this folder" : undefined,
            lastScanStarted: ts,
            lastScanFinished: ts,
            fileCount: preview
              ? preview.movies + preview.shows + preview.needsLook + preview.personal
              : 0,
            needsLookCount: preview ? preview.needsLook : 0,
            unreadableCount: preview ? preview.unreadable : 0,
            createdAt: ts,
            updatedAt: ts,
          };
          roots.push(root);
          changed(libraryId);
          return json({ root });
        }
      }

      // POST /local-folders/roots/:id/edit | remove | rescan
      if (seg[1] === "roots" && seg[2] && seg[3] && method === "POST") {
        const id = Number(seg[2]);
        const root = roots.find((r) => r.id === id);
        if (!root) return errJson(404, "Not found");

        if (seg[3] === "link-mount") {
          root.linkMount = String(body.path ?? "");
          return json({ saved: true });
        }
        if (seg[3] === "edit") {
          const path = String(body.path ?? "").trim();
          if (!path) return errJson(400, "Folder path is required");
          root.path = path;
          const preview = previewFor(path);
          root.online = preview !== null;
          root.offlineReason = preview === null ? "Can't reach this folder" : undefined;
          root.updatedAt = new Date().toISOString();
          return json({ root });
        }

        if (seg[3] === "remove") {
          if (url.searchParams.get("confirm") !== "1") {
            return errJson(400, "Removing a folder needs confirmation");
          }
          const idx = roots.indexOf(root);
          if (idx >= 0) roots.splice(idx, 1);
          changed(root.libraryId);
          return json({ removed: true });
        }

        if (seg[3] === "rescan") {
          const ts = new Date().toISOString();
          root.lastScanStarted = ts;
          root.updatedAt = ts;
          if (root.online) {
            root.progress = { phase: "walking", done: 0, total: 0 };
            window.setTimeout(() => {
              if (root.lastScanStarted === ts) {
                root.progress = { phase: "matching", done: 32, total: 84 };
              }
            }, 1500);
            window.setTimeout(() => {
              if (root.lastScanStarted === ts) {
                root.lastScanFinished = new Date().toISOString();
                root.progress = { phase: "probing", done: 382, total: 740 };
              }
            }, 3000);
            window.setTimeout(() => {
              if (root.lastScanStarted === ts) root.progress = null;
            }, 30_000);
          }
          return json({ scanning: true });
        }
      }

      // POST /local-folders/preview
      if (seg[1] === "preview" && !seg[2] && method === "POST") {
        const path = String(body.path ?? "").trim();
        if (!path) return errJson(400, "Pick a folder first");
        const counts = previewFor(path);
        if (!counts) return errJson(400, "Ether cannot read that folder");
        return json({ preview: counts });
      }

      // GET /local-folders/health
      if (seg[1] === "health" && !seg[2] && method === "GET") {
        const libId = Number(url.searchParams.get("libraryId") ?? 0);
        const list = libId > 0 ? roots.filter((r) => r.libraryId === libId) : roots;
        const health: LocalFolderHealth[] = list.map((r) => ({
          rootId: r.id,
          libraryId: r.libraryId,
          path: r.path,
          online: r.online,
          offlineReason: r.offlineReason,
          lastScanStarted: r.lastScanStarted,
          lastScanFinished: r.lastScanFinished,
          fileCount: r.fileCount,
          needsLookCount: r.needsLookCount,
          unreadableCount: r.unreadableCount,
        }));
        return json({ health });
      }

      // GET /local-folders/needs-look
      if (seg[1] === "needs-look" && !seg[2] && method === "GET") {
        const libId = Number(url.searchParams.get("libraryId") ?? 0);
        const limit = Number(url.searchParams.get("limit") ?? 100) || 100;
        const rootId = Number(url.searchParams.get("rootId") ?? 0);
        const items = needsLookItems
          .filter((it) => !rootId || it.rootId === rootId)
          .filter((it) => (libId > 0 ? it.libraryId === libId : true))
          .slice(0, limit)
          .map(({ libraryId: _lib, ...rest }) => rest);
        return json({ items });
      }

      // POST /local-folders/needs-look/:fileId
      if (seg[1] === "needs-look" && seg[2] && method === "POST") {
        const fileId = Number(seg[2]);
        const idx = needsLookItems.findIndex((it) => it.fileId === fileId);
        if (idx < 0) return errJson(404, "Not found");
        const kind = String(body.kind ?? "");
        if (!["movie", "episode", "extra", "personal", "ignored"].includes(kind)) {
          return errJson(400, "Invalid match kind");
        }
        if (
          kind === "episode" &&
          (typeof body.season !== "number" ||
            !Number.isInteger(body.season) ||
            body.season < 0 ||
            !Array.isArray(body.episodes) ||
            !body.episodes.length ||
            body.episodes.some((episode) => !Number.isInteger(episode) || episode <= 0))
        ) {
          return json({ code: "invalid_episode_mapping" }, 400);
        }
        if (["movie", "episode", "extra"].includes(kind)) {
          const cand = body.candidate as LocalCandidate | undefined;
          if (!cand || (!cand.tmdb && !cand.imdb && !cand.tvdb && !cand.anidb)) {
            return errJson(400, "A manual match needs a title id");
          }
          registerCandidate(cand);
        }
        const [removed] = needsLookItems.splice(idx, 1);
        if (removed) {
          const root = roots.find((r) => r.id === removed.rootId);
          if (root && root.needsLookCount > 0) root.needsLookCount -= 1;
          if (kind === "personal") {
            const parts = removed.relPath.replace(/\\/g, "/").split("/").filter(Boolean);
            const fileName = parts.pop() ?? removed.relPath;
            const stem = fileName.replace(/\.[^.]+$/, "").replace(/[._]+/g, " ");
            personalItems.unshift({
              fileId: removed.fileId || nextFileId++,
              rootId: removed.rootId,
              libraryId: removed.libraryId,
              relPath: removed.relPath,
              folderChain: parts,
              title: stem || fileName,
              size: removed.size,
              modTime: parseTime(root?.updatedAt)?.toISOString() ?? new Date().toISOString(),
            });
          }
        }
        return json({ resolved: true });
      }

      // POST /local-folders/files/:fileId/unmatch
      if (seg[1] === "files" && seg[2] && seg[3] === "unmatch" && method === "POST") {
        return json({ unmatched: true });
      }

      // GET /local-folders/personal
      if (seg[1] === "personal" && !seg[2] && method === "GET") {
        const libId = Number(url.searchParams.get("libraryId") ?? 0);
        const offset = Math.max(0, Number(url.searchParams.get("offset") ?? 0) || 0);
        const limit = Number(url.searchParams.get("limit") ?? 200) || 200;
        const items = personalItems
          .filter((it) => (libId > 0 ? it.libraryId === libId : true))
          .slice(offset, offset + limit);
        return json({ items });
      }

      // GET /local-folders/folders
      if (seg[1] === "folders" && !seg[2] && method === "GET") {
        const p = url.searchParams.get("path") ?? "";
        const listing = browseFolders(p);
        if (!listing) return errJson(400, "Ether cannot read that folder");
        return json(listing);
      }

      return errJson(404, "Not found");
    },
  };
}
