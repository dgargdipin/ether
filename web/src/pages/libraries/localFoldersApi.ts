import { t } from "../../i18n";
import { apiFetch } from "../../lib/api";
import type { Library } from "./api";

export interface LocalFolderRoot {
  id: number;
  libraryId: number;
  path: string;
  deviceId?: string;
  network?: boolean;
  online: boolean;
  offlineReason?: string;
  dirTimesUnreliable?: boolean;
  lastScanStarted?: string;
  lastScanFinished?: string;
  progress?: {
    phase: "walking" | "matching" | "probing";
    done: number;
    total: number;
  } | null;
  fileCount: number;
  needsLookCount: number;
  unreadableCount: number;
  createdAt?: string;
  updatedAt?: string;
}

export interface LocalFolderHealth {
  rootId: number;
  libraryId: number;
  path: string;
  online: boolean;
  offlineReason?: string;
  lastScanStarted?: string;
  lastScanFinished?: string;
  fileCount: number;
  needsLookCount: number;
  unreadableCount: number;
}

export interface LocalPreviewCounts {
  movies: number;
  shows: number;
  needsLook: number;
  personal: number;
  unreadable: number;
  sampled: number;
  capped: boolean;
}

export interface LocalCandidate {
  tmdb?: number;
  imdb?: string;
  tvdb?: number;
  anidb?: number;
  title?: string;
  year?: number;
  kind?: string;
  score?: number;
}

export interface NeedsLookItem {
  fileId: number;
  rootId: number;
  relPath: string;
  size: number;
  matchKind?: string;
  source?: string;
  confidence: number;
  season?: number;
  episodes?: number[];
  candidates: LocalCandidate[];
}

export interface ResolveNeedsLookInput {
  kind: "movie" | "episode" | "extra" | "personal" | "ignored";
  candidate?: LocalCandidate | null;
  season?: number;
  episodes?: number[];
  edition?: string;
}

export interface PersonalItem {
  fileId: number;
  rootId: number;
  libraryId: number;
  relPath: string;
  folderChain: string[];
  title: string;
  size: number;
  modTime?: string;
}

export interface ServerFolderEntry {
  name: string;
  path: string;
}

export interface ServerFolderListing {
  path: string;
  parent: string;
  folders: ServerFolderEntry[];
}

export const localFoldersApi = {
  createLibrary: (name: string) =>
    apiFetch<{ library: Library }>("/local-folders/libraries", {
      method: "POST",
      body: JSON.stringify({ name }),
    }).then((r) => r.library),

  listRoots: (libraryId: number, signal?: AbortSignal) =>
    apiFetch<{ roots: LocalFolderRoot[] }>(
      `/local-folders/roots?${new URLSearchParams({ libraryId: String(libraryId) })}`,
      { signal },
    ).then((r) => r.roots ?? []),

  createRoot: (libraryId: number, path: string) =>
    apiFetch<{ root: LocalFolderRoot }>("/local-folders/roots", {
      method: "POST",
      body: JSON.stringify({ libraryId, path }),
    }).then((r) => r.root),

  editRoot: (id: number, path: string) =>
    apiFetch<{ root: LocalFolderRoot }>(`/local-folders/roots/${id}/edit`, {
      method: "POST",
      body: JSON.stringify({ path }),
    }).then((r) => r.root),

  removeRoot: (id: number) =>
    apiFetch<{ removed: boolean }>(`/local-folders/roots/${id}/remove?confirm=1`, {
      method: "POST",
    }),

  rescanRoot: (id: number) =>
    apiFetch<{ scanning: boolean }>(`/local-folders/roots/${id}/rescan`, {
      method: "POST",
    }),

  preview: (path: string, signal?: AbortSignal) =>
    apiFetch<{ preview: LocalPreviewCounts }>("/local-folders/preview", {
      method: "POST",
      body: JSON.stringify({ path }),
      signal,
    }).then((r) => r.preview),

  health: (libraryId: number, signal?: AbortSignal) =>
    apiFetch<{ health: LocalFolderHealth[] }>(
      `/local-folders/health?${new URLSearchParams({ libraryId: String(libraryId) })}`,
      { signal },
    ).then((r) => r.health ?? []),

  needsLook: (libraryId: number, limit = 100, signal?: AbortSignal) =>
    apiFetch<{ items: NeedsLookItem[] }>(
      `/local-folders/needs-look?${new URLSearchParams({
        libraryId: String(libraryId),
        limit: String(limit),
      })}`,
      { signal },
    ).then((r) => r.items ?? []),

  resolveNeedsLook: (fileId: number, body: ResolveNeedsLookInput) =>
    apiFetch<{ resolved: boolean }>(`/local-folders/needs-look/${fileId}`, {
      method: "POST",
      body: JSON.stringify(body),
    }),

  unmatch: (fileId: number) =>
    apiFetch<{ unmatched: boolean }>(`/local-folders/files/${fileId}/unmatch`, {
      method: "POST",
    }),

  personal: (
    libraryId: number,
    opts?: { limit?: number; offset?: number },
    signal?: AbortSignal,
  ) => {
    const q = new URLSearchParams({ libraryId: String(libraryId) });
    if (opts?.limit) q.set("limit", String(opts.limit));
    if (opts?.offset) q.set("offset", String(opts.offset));
    return apiFetch<{ items: PersonalItem[] }>(`/local-folders/personal?${q}`, { signal }).then(
      (r) => r.items ?? [],
    );
  },

  folders: (path = "", signal?: AbortSignal) => {
    const q = path ? `?${new URLSearchParams({ path })}` : "";
    return apiFetch<ServerFolderListing>(`/local-folders/folders${q}`, { signal });
  },
};

/** Plain-English offline reason for a folder row. */
export function plainOfflineReason(raw?: string): string {
  const s = (raw ?? "").trim();
  const lower = s.toLowerCase();
  if (!s) return t("Can't reach this folder");
  if (lower.includes("empty") || lower.includes("unplugged")) {
    return t("Folder is empty — was a drive unplugged?");
  }
  if (lower.includes("permission") || lower.includes("denied") || lower.includes("unreadable")) {
    return t("Ether doesn't have permission to read this folder");
  }
  if (
    lower.includes("missing") ||
    lower.includes("not found") ||
    lower.includes("no such") ||
    lower.includes("offline") ||
    lower.includes("unreachable") ||
    lower.includes("can't reach") ||
    lower.includes("cannot reach")
  ) {
    return t("Can't reach this folder");
  }
  return s;
}

/** Extract the trailing folder name from a Unix, Windows, or UNC path. */
export function folderBaseName(rawPath: string): string {
  const trimmed = rawPath.trim().replace(/[\\/]+$/, "");
  if (!trimmed) return "";
  const parts = trimmed.split(/[\\/]+/).filter(Boolean);
  return parts[parts.length - 1] ?? trimmed;
}

/** Split a relative file path into `{ folder, fileName }`. */
export function splitRelPath(relPath: string): { folder: string; fileName: string } {
  const norm = relPath.replace(/\\/g, "/").replace(/^\/+/, "");
  const idx = norm.lastIndexOf("/");
  if (idx < 0) return { folder: "", fileName: norm };
  return { folder: norm.slice(0, idx), fileName: norm.slice(idx + 1) };
}
