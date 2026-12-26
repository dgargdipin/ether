import text_cs from "../i18n/cs.json";
import text_da from "../i18n/da.json";
import text_de from "../i18n/de.json";
import text_en from "../i18n/en.json";
import text_es from "../i18n/es.json";
import text_fi from "../i18n/fi.json";
import text_fr from "../i18n/fr.json";
import text_it from "../i18n/it.json";
import text_ja from "../i18n/ja.json";
import text_ko from "../i18n/ko.json";
import text_nb from "../i18n/nb.json";
import text_nl from "../i18n/nl.json";
import text_pl from "../i18n/pl.json";
import text_pt_BR from "../i18n/pt-BR.json";
import text_ru from "../i18n/ru.json";
import text_sv from "../i18n/sv.json";
import text_tr from "../i18n/tr.json";
import text_uk from "../i18n/uk.json";
import text_zh_CN from "../i18n/zh-CN.json";
import text_zh_TW from "../i18n/zh-TW.json";
import {
  auth,
  ListingError,
  listDirectory,
  mediaURL,
  segments,
  shareAddress,
} from "./webdav";
import type { ListedEntry, ListingHost } from "./webdav";

import { listSFTP, readSFTP, sftpAddress, sftpFingerprint } from "./sftp";
import type { SFTPHost } from "./sftp";
import { SSHError } from "./ssh-wire";

type Protocol = "webdav" | "sftp";
type Kind = "remote-movies" | "remote-shows";
interface SourceFile {
  path: string;
  size: number;
  modified: number;
}
interface Match {
  RelPath: string;
  Kind: string;
  Title: string;
  Year: number;
  Season: number;
  Episodes: number[] | null;
  Coordinates: { Season: number; Episode: number }[] | null;
  Parts: string[] | null;
  NeedsLook: boolean;
  Candidates:
    | { IDs: { TMDB: number; IMDB: string; TVDB: number }; Title: string }[]
    | null;
}
interface Item {
  id: string;
  title: string;
  level: string;
  parentId?: string;
  index?: number;
  year?: number;
  fields?: Record<string, string>;
  hints?: {
    address: string;
    protocol?: Protocol;
    files: SourceFile[];
    parts?: { name?: string; size: number; mime: string }[];
  };
}
interface Request {
  path: string;
  method: string;
  locale?: string;
  query?: Record<string, string>;
  body?: {
    item?: Item;
    partIndex?: number;
    ref?: string;
    offset?: number;
    length?: number;
  };
}
interface Host extends ListingHost, SFTPHost {
  settings: { get(): Record<string, unknown> };
  media: {
    identifyListing(
      arrFolder: string,
      entries: SourceFile[],
      selected: string[],
    ): Match[];
  };
  kv: {
    get(key: string): string | null;
    put(key: string, value: string): void;
    delete(key: string): void;
  };
  kinds: {
    upsert(kind: Kind, items: Item[]): { accepted: number };
    delete(kind: Kind, ids: string[]): void;
  };
}
declare const ether: Host;

const messages: Record<string, typeof text_en> = {
  cs: text_cs,
  da: text_da,
  de: text_de,
  en: text_en,
  es: text_es,
  fi: text_fi,
  fr: text_fr,
  it: text_it,
  ja: text_ja,
  ko: text_ko,
  nb: text_nb,
  nl: text_nl,
  pl: text_pl,
  "pt-BR": text_pt_BR,
  ru: text_ru,
  sv: text_sv,
  tr: text_tr,
  uk: text_uk,
  "zh-CN": text_zh_CN,
  "zh-TW": text_zh_TW,
};

const KINDS: Kind[] = ["remote-movies", "remote-shows"];
const WEB_DAV_JOB = "/ether/job/refresh-folders";
const SFTP_JOB = "/ether/job/refresh-sftp-folders";
const PAGE_SIZE = 60;
const MAX_FOLDERS = 5000;

interface Folder {
  root: string;
  path: string;
}
interface ItemKeys {
  "remote-movies": string[];
  "remote-shows": string[];
}
interface Snapshot {
  listing: string;
  keys: ItemKeys;
}
interface Work {
  signature: string;
  pending: Folder[];
  seen: string[];
  previous: string[];
  page?: {
    listing: string;
    files: SourceFile[];
    offset: number;
    keys: ItemKeys;
  };
  started: boolean;
}

function read<T>(key: string): T | undefined {
  const raw = ether.kv.get(key);
  return raw === null ? undefined : (JSON.parse(raw) as T);
}

function write(key: string, value: unknown) {
  ether.kv.put(key, JSON.stringify(value));
}

function stableID(...parts: (string | number)[]): string {
  const text = JSON.stringify(parts);
  let forward = 14695981039346656037n;
  let reverse = forward;
  for (let i = 0; i < text.length; i++) {
    forward = BigInt.asUintN(
      64,
      (forward ^ BigInt(text.charCodeAt(i))) * 1099511628211n,
    );
    reverse = BigInt.asUintN(
      64,
      (reverse ^ BigInt(text.charCodeAt(text.length - i - 1))) * 1099511628211n,
    );
  }
  return (
    forward.toString(16).padStart(16, "0") +
    reverse.toString(16).padStart(16, "0")
  );
}

function settings(protocol: Protocol) {
  const data = ether.settings.get();
  const raw = String(data[protocol + "Address"] ?? "");
  const connections = Number(data[protocol + "Connections"] ?? 2);
  const picks = data[protocol + "FolderPicks"];
  const paths = [
    ...new Set(
      [
        ...(Array.isArray(picks) ? picks.map(String) : []),
        ...String(data[protocol + "Folders"] ?? "").split(/\r?\n/),
      ]
        .map((entry) => entry.trim())
        .filter(Boolean)
        .map((entry) => segments(entry).join("/")),
    ),
  ];
  const roots = paths.filter(
    (folder) =>
      !paths.some(
        (other) =>
          other !== folder && (!other || folder.startsWith(other + "/")),
      ),
  );
  if (roots.length > 32) throw new ListingError("folders");
  return {
    protocol,
    enabled: data["integration." + protocol + ".enabled"] === true,
    address: raw
      ? protocol === "sftp"
        ? sftpAddress(raw)
        : shareAddress(raw)
      : "",
    fingerprint: String(data.sftpFingerprint ?? "").trim(),
    signIn: String(data.sftpSignIn ?? "password"),
    connections: Math.max(
      2,
      Math.min(4, Number.isInteger(connections) ? connections : 2),
    ),
    roots,
    arrFolder: String(data[protocol + "ArrFolder"] ?? "").trim(),
  };
}

type FolderSettings = ReturnType<typeof settings>;

function list(
  config: FolderSettings,
  path: string,
  timeout = 4000,
): ListedEntry[] {
  if (config.protocol === "sftp") {
    return listSFTP(
      ether,
      config.address,
      config.fingerprint,
      config.signIn,
      path,
      timeout,
    );
  }
  return listDirectory(ether, config.address, path, timeout);
}

function folderKey(address: string, folder: Folder): string {
  return "directory:" + stableID(address, folder.root, folder.path);
}

function keys(): ItemKeys {
  return { "remote-movies": [], "remote-shows": [] };
}

function parentFolder(path: string): string {
  const slash = path.lastIndexOf("/");
  return slash < 0 ? "" : path.slice(0, slash);
}

function matchedItems(
  config: FolderSettings,
  folder: Folder,
  files: SourceFile[],
  matches: Match[],
): Record<Kind, Item[]> {
  const { address, protocol } = config;
  const movie = new Map<string, Item>();
  const television = new Map<string, Item>();
  const byName = new Map(
    files.map((file) => [file.path.normalize("NFC"), file]),
  );
  for (const match of matches) {
    if (match.Kind !== "movie" && match.Kind !== "episode") continue;
    const selected = (match.Parts?.length ? match.Parts : [match.RelPath]).map(
      (part) => byName.get(part),
    );
    if (selected.some((file) => !file)) continue;
    const sourceFiles = selected.map((file) => ({
      ...file!,
      path: folder.root ? `${folder.root}/${file!.path}` : file!.path,
    }));
    const identity = match.NeedsLook ? undefined : match.Candidates?.[0];
    const title =
      identity?.Title || match.Title || match.RelPath.split("/").pop()!;
    const id = stableID(address, folder.root, sourceFiles[0].path);
    const fields: Record<string, string> = { catalogue: protocol };
    if (identity?.IDs.TMDB) fields.tmdb = String(identity.IDs.TMDB);
    if (identity?.IDs.IMDB) fields.imdb = identity.IDs.IMDB;
    if (identity?.IDs.TVDB) fields.tvdb = String(identity.IDs.TVDB);
    const parts =
      sourceFiles.length > 1
        ? sourceFiles.map((file) => ({
            name: file.path.split("/").pop(),
            size: file.size,
            mime: mime(file.path),
          }))
        : undefined;
    const hints = { address, protocol, files: sourceFiles, parts };
    if (match.Kind === "movie") {
      movie.set(id, {
        id,
        title,
        level: "movie",
        year: match.Year || undefined,
        fields,
        hints,
      });
      continue;
    }
    const coordinates = match.Coordinates?.length
      ? match.Coordinates.map(({ Season, Episode }) => ({
          season: Season,
          episode: Episode,
        }))
      : match.Season < 0
        ? []
        : (match.Episodes ?? []).map((episode) => ({
            season: match.Season,
            episode,
          }));
    if (!coordinates.length) continue;
    const parent = parentFolder(match.RelPath);
    const showFolder = /(?:^|\/)(?:season[ ._-]*\d+|specials)$/i.test(parent)
      ? parentFolder(parent)
      : parent;
    const show = stableID(
      address,
      folder.root,
      identity?.IDs.TMDB ||
        identity?.IDs.TVDB ||
        identity?.IDs.IMDB ||
        showFolder + "/" + title,
    );
    television.set(show, {
      id: show,
      title,
      level: "show",
      year: match.Year || undefined,
    });
    for (const { season, episode } of coordinates) {
      const seasonID = stableID(show, season);
      television.set(seasonID, {
        id: seasonID,
        title: String(season),
        index: season,
        level: "season",
        parentId: show,
      });
      const episodeID = stableID(id, season, episode);
      television.set(episodeID, {
        id: episodeID,
        title: `S${season}E${episode}`,
        level: "episode",
        parentId: seasonID,
        index: episode,
        fields,
        hints,
      });
    }
  }
  return {
    "remote-movies": [...movie.values()],
    "remote-shows": [...television.values()],
  };
}

function signatureOf(entries: ListedEntry[]): string {
  return stableID(JSON.stringify(entries));
}

function folderFiles(folder: Folder, entries: ListedEntry[]): SourceFile[] {
  return entries
    .filter((entry) => !entry.directory && entry.size > 0)
    .map(({ path, size, modified }) => ({
      path: folder.root ? path.slice(folder.root.length + 1) : path,
      size,
      modified,
    }));
}

function publish(
  config: FolderSettings,
  folder: Folder,
  page: NonNullable<Work["page"]>,
  key: string,
) {
  // Keep all pages of one directory in the listing context for stack and
  // episode naming. Only the selected page performs metadata searches.
  const { arrFolder } = config;
  const files = page.files.slice(page.offset, page.offset + PAGE_SIZE);
  const mapped =
    arrFolder && folder.root
      ? `${arrFolder.replace(/[/\\]+$/, "")}/${folder.root}`
      : arrFolder;
  const matches = ether.media.identifyListing(
    mapped,
    page.files,
    files.map((file) => file.path),
  );
  const results = matchedItems(config, folder, page.files, matches);
  const old = read<Snapshot>(key) ?? { listing: "", keys: keys() };

  for (const kind of KINDS) {
    const items = results[kind];
    const leafIDs = items.filter((item) => item.hints).map((item) => item.id);
    page.keys[kind] = [...new Set([...page.keys[kind], ...leafIDs])];
    old.keys[kind] = [...new Set([...old.keys[kind], ...leafIDs])];
  }
  // Journal every possible ID before publishing it. A later pass can remove
  // items written before an interrupted update.
  old.listing = "";
  write(key, old);
  for (const kind of KINDS) {
    const items = results[kind];
    for (let index = 0; index < items.length; index += PAGE_SIZE) {
      const batch = items.slice(index, index + PAGE_SIZE);
      if (ether.kinds.upsert(kind, batch).accepted !== batch.length)
        throw new ListingError("unavailable");
    }
  }
  page.offset += files.length;
  if (page.offset < page.files.length) return false;
  removeKeys(old.keys, page.keys);
  write(key, { listing: page.listing, keys: page.keys } satisfies Snapshot);
  return true;
}

function removeKeys(old: ItemKeys, keep = keys()) {
  for (const kind of KINDS) {
    const retained = new Set(keep[kind]);
    const stale = old[kind].filter((id) => !retained.has(id));
    for (let offset = 0; offset < stale.length; offset += PAGE_SIZE) {
      ether.kinds.delete(kind, stale.slice(offset, offset + PAGE_SIZE));
    }
  }
}

function refresh(config: FolderSettings) {
  const stateKey =
    config.protocol === "webdav" ? "folder-refresh" : "sftp-folder-refresh";
  if (!config.enabled || !config.address) return { done: true };
  const signature = stableID(config.address, config.arrFolder, ...config.roots);
  const stored = read<Work>(stateKey);
  let work = stored;
  if (!work || work.signature !== signature || !work.started) {
    work = {
      signature,
      pending: config.roots.map((root) => ({ root, path: root })),
      seen: [],
      previous: [
        ...new Set([...(stored?.previous ?? []), ...(stored?.seen ?? [])]),
      ],
      started: true,
    };
    write(stateKey, work);
  }
  if (!work.pending.length) {
    const seen = new Set(work.seen);
    const stale = work.previous.filter((key) => !seen.has(key));
    for (const key of stale.slice(0, PAGE_SIZE)) {
      const snapshot = read<Snapshot>(key);
      if (snapshot) removeKeys(snapshot.keys);
      ether.kv.delete(key);
    }
    work.previous = stale.slice(PAGE_SIZE);
    work.started = work.previous.length !== 0;
    write(stateKey, work);
    if (work.started) return { continueInMs: 250 };
    write("integration." + config.protocol + ".status", {
      health: "ok",
      lastSync: new Date().toISOString(),
    });
    return { done: true };
  }
  const folder = work.pending[0];
  const key = folderKey(config.address, folder);
  if (!work.page) {
    const entries = list(config, folder.path);
    const children = entries
      .filter((entry) => entry.directory)
      .map((entry) => ({ root: folder.root, path: entry.path }));
    if (work.seen.length + work.pending.length + children.length > MAX_FOLDERS)
      throw new ListingError("large");
    work.pending.push(...children);
    const listing = stableID(config.arrFolder, signatureOf(entries));
    if (read<Snapshot>(key)?.listing === listing) {
      work.pending.shift();
      work.seen.push(key);
      write(stateKey, work);
      return { continueInMs: 250 };
    }
    work.page = {
      listing,
      files: folderFiles(folder, entries),
      offset: 0,
      keys: keys(),
    };
    // Include partially published folders in the next reconciliation after
    // settings changes, even if this pass never reaches its final page.
    if (!work.previous.includes(key)) work.previous.push(key);
    write(stateKey, work);
  }
  if (publish(config, folder, work.page, key)) {
    work.pending.shift();
    work.seen.push(key);
    delete work.page;
  }
  write(stateKey, work);
  return { continueInMs: 250 };
}

function mime(path: string): string {
  switch (path.split(".").pop()?.toLowerCase()) {
    case "mp4":
    case "m4v":
      return "video/mp4";
    case "webm":
      return "video/webm";
    case "mov":
      return "video/quicktime";
    case "ts":
    case "m2ts":
    case "mts":
      return "video/mp2t";
    case "mkv":
      return "video/x-matroska";
    default:
      return "application/octet-stream";
  }
}

function resolve(req: Request) {
  const hints = req.body?.item?.hints;
  const file = hints?.files[req.body?.partIndex ?? 0];
  const config = settings(hints?.protocol === "sftp" ? "sftp" : "webdav");
  const root = file
    ? config.roots.find((entry) => !entry || file.path.startsWith(entry + "/"))
    : undefined;
  if (
    !config.enabled ||
    !file ||
    hints?.address !== config.address ||
    root === undefined
  )
    return { sources: [] };
  if (config.protocol === "sftp") {
    if (!config.fingerprint) return { sources: [] };
    return {
      sources: [
        {
          id: stableID(config.address, file.path, file.size, file.modified),
          pattern: "plugin",
          byteSourceRef: JSON.stringify({
            address: config.address,
            path: file.path,
            size: file.size,
            modified: file.modified,
            root,
          }),
          byteSourceName: file.path.split("/").pop(),
          mime: mime(file.path),
          size: file.size,
          connections: config.connections,
        },
      ],
    };
  }
  return {
    sources: [
      {
        id: stableID(file.path, file.size, file.modified),
        pattern: "range",
        name: file.path.split("/").pop(),
        mime: mime(file.path),
        url: mediaURL(config.address, file.path),
        size: file.size,
        connections: config.connections,
        httpBasicAuth: auth,
      },
    ],
  };
}

function folderOptions(config: FolderSettings, query: string) {
  if (!config.address || query.length > 4096) return [];
  const slash = query.lastIndexOf("/");
  const folder = segments(slash < 0 ? "" : query.slice(0, slash)).join("/");
  const prefix = query.slice(slash + 1).toLowerCase();
  const entries = list(config, folder, 1200);
  const options = entries
    .filter(
      (entry) =>
        entry.directory &&
        (entry.path.split("/").pop() ?? "").toLowerCase().startsWith(prefix),
    )
    .slice(0, 40)
    .map(({ path }) => ({ value: path, label: "/" + path }));
  if (!folder && query === "/") options.unshift({ value: "/", label: "/" });
  return options;
}

function readPluginBytes(req: Request) {
  const config = settings("sftp");
  const { ref, offset, length } = req.body ?? {};
  if (
    !config.enabled ||
    !ref ||
    !Number.isSafeInteger(offset) ||
    !Number.isSafeInteger(length)
  )
    throw new SSHError("unavailable");
  const file = JSON.parse(ref) as {
    address: string;
    path: string;
    size: number;
    modified?: number;
    root: string;
  };
  if (
    file.address !== config.address ||
    !config.roots.includes(file.root) ||
    (file.root && !file.path.startsWith(file.root + "/")) ||
    segments(file.path).join("/") !== file.path ||
    !Number.isSafeInteger(file.size) ||
    offset! < 0 ||
    length! < 1 ||
    length! > 128 << 10 ||
    offset! > file.size - length!
  )
    throw new SSHError("folders");
  return {
    base64: readSFTP(
      ether,
      config.address,
      config.fingerprint,
      config.signIn,
      file.path,
      file.root,
      file.size,
      file.modified ?? 0,
      offset!,
      length!,
    ),
  };
}

export function handle(req: Request) {
  try {
    if (req.method === "GET") {
      if (req.path === "/ether/health") {
        return { status: 200, body: { status: "ok" } };
      }
      if (
        req.path === "/ether/options/webdavFolderPicks" ||
        req.path === "/ether/options/sftpFolderPicks"
      ) {
        const config = settings(req.path.includes("sftp") ? "sftp" : "webdav");
        return {
          status: 200,
          body: folderOptions(config, (req.query?.q ?? "/").trim()),
        };
      }
      if (req.path === "/ether/options/sftpFingerprint") {
        const config = settings("sftp");
        if (!config.address) return { status: 200, body: [] };
        const value = sftpFingerprint(config.address);
        const fingerprints = [
          ...new Set([config.fingerprint, value].filter(Boolean)),
        ];
        return {
          status: 200,
          body: fingerprints.map((fingerprint) => ({
            value: fingerprint,
            label: fingerprint,
          })),
        };
      }
      return { status: 404, body: {} };
    }
    if (req.method !== "POST") return { status: 404, body: {} };
    if (req.path === "/ether/configure") return { status: 200, body: {} };
    if (req.path === "/ether/v1/bytes/read")
      return { status: 200, body: readPluginBytes(req) };
    if (req.path === WEB_DAV_JOB || req.path === SFTP_JOB) {
      return {
        status: 200,
        body: refresh(settings(req.path === SFTP_JOB ? "sftp" : "webdav")),
      };
    }
    if (req.path === "/ether/v1/setup/check-sftp-server") {
      const config = settings("sftp");
      if (!config.address) throw new SSHError("address");
      const fingerprint = sftpFingerprint(config.address);
      if (config.fingerprint && fingerprint !== config.fingerprint)
        throw new SSHError("sftpChanged");
      return { status: 200, body: { ok: true, detail: fingerprint } };
    }
    if (
      req.path === "/ether/v1/setup/check-folders" ||
      req.path === "/ether/v1/setup/check-sftp-folders"
    ) {
      const config = settings(req.path.includes("sftp") ? "sftp" : "webdav");
      if (!config.roots.length) throw new ListingError("folders");
      if (config.protocol === "sftp") list(config, config.roots[0]);
      return { status: 200, body: { ok: true } };
    }
    if (
      req.path === "/ether/v1/setup/check-sftp" ||
      req.path === "/ether/v1/setup/check-webdav" ||
      req.path === "/ether/test"
    ) {
      const config = settings(req.path.endsWith("sftp") ? "sftp" : "webdav");
      if (!config.address) throw new ListingError("address");
      list(config, config.roots[0] ?? "");
      return { status: 200, body: { ok: true } };
    }
    if (/^\/ether\/v1\/kinds\/remote-(movies|shows)\/resolve$/.test(req.path)) {
      return { status: 200, body: resolve(req) };
    }
    return { status: 404, body: {} };
  } catch (err) {
    const reason =
      err instanceof ListingError || err instanceof SSHError
        ? err.reason
        : "unavailable";
    if (req.path.startsWith("/ether/options/"))
      return { status: 200, body: [] };
    const locale = req.locale ?? "";
    const copy =
      messages[locale] ?? messages[locale.split("-")[0]] ?? messages.en;
    const detail =
      err instanceof SSHError && err.fingerprint
        ? copy[reason] + " " + err.fingerprint
        : copy[reason];
    if (req.path.startsWith("/ether/v1/setup/") || req.path === "/ether/test") {
      return {
        status: 200,
        body: { ok: false, detail, message: detail },
      };
    }
    const code =
      reason === "signin"
        ? "auth"
        : reason === "unavailable"
          ? "upstream_unavailable"
          : "invalid_settings";
    return {
      status: reason === "unavailable" ? 503 : 422,
      body: { error: { code, message: detail } },
    };
  }
}
