import {
  plugin,
  type Manifest,
  type PluginContext,
  type FolderPage,
  type CatalogTitleSummary,
  type EtherHost,
} from "../../typescript/src/index.ts";
import manifest from "./manifest.json" with { type: "json" };
import en from "./i18n/en.json" with { type: "json" };
import fr from "./i18n/fr.json" with { type: "json" };

type Match = { tmdbId: number; type: string };
type Item = { root: string; path: string; season?: number; episode?: number };
type Unmatched = { root: string; name: string };
const matchKey = (root: string, name: string) =>
  "match:" + JSON.stringify([root, name]);
const matchedKey = (root: string, name: string) =>
  "matched-file-head:" + JSON.stringify([root, name]);
const rootedPath = (root: string, path: string) =>
  root.endsWith("/") ? root + path : root + "/" + path;
const read = <T>(v: unknown): T => v as T;
const parse = (value: string | null, fallback: any) => {
  try {
    return value ? JSON.parse(value) : fallback;
  } catch {
    return fallback;
  }
};
const video = /\.(mkv|mp4|m4v|avi|mov|ts|webm)$/i;
// Provider ID tags as Radarr, Sonarr, Jellyfin and Plex write them in folder
// names: "{tmdb-603}", "[tmdbid-603]", "{tvdb-81189}", "[imdbid-tt0133093]".
const idTag = /[[{](tmdb|tvdb|imdb)(?:id)?-((?:tt)?\d+)[\]}]/gi;
function identity(name: string) {
  const ids = Array.from(name.matchAll(idTag), (m) => ({
    provider: m[1].toLowerCase(),
    id: m[2].toLowerCase(),
  }));
  const clean = name
    .replace(/\.(mkv|mp4|m4v|avi|mov|ts|webm)$/i, "")
    .replace(/[._]/g, " ")
    .trim();
  const year = clean.match(/\((\d{4})\)/);
  return {
    title: (year ? clean.slice(0, year.index) : clean).trim(),
    year: year ? Number(year[1]) : undefined,
    ids,
  };
}
// Folder names cannot hold every character of a catalogue title ("Mr. Robot"
// becomes "Mr  Robot" above, "Re:ZERO" is often saved as "Re ZERO"), so titles
// compare by letters and digits only.
const normTitle = (s: string) =>
  s
    .normalize("NFKD")
    .replace(/\p{M}/gu, "")
    .toLocaleLowerCase()
    .replace(/[^\p{L}\p{N}]+/gu, " ")
    .trim();
const kindMatches = (type: string, isSeries: boolean) =>
  isSeries ? ["show", "series"].includes(type) : type === "movie";
// A tagged folder is matched by ID. The tag only counts when the catalogue
// title it names is of the right kind (a TMDB number can be a movie and a show).
function byTag(
  ctx: PluginContext,
  ids: { provider: string; id: string }[],
  isSeries: boolean,
): Match | undefined {
  for (const { provider, id } of ids) {
    let t: CatalogTitleSummary | null = null;
    try {
      t = read<CatalogTitleSummary | null>(
        ctx.ether.catalog.get(`${provider}:${id}`),
      );
    } catch {
      continue;
    }
    if (t?.tmdbId && kindMatches(t.type, isSeries))
      return { tmdbId: t.tmdbId, type: isSeries ? "series" : "movie" };
  }
  return undefined;
}
function scanRoot(
  ctx: PluginContext,
  root: string,
  byId: Record<string, Item[]>,
  unmatched: Unmatched[],
  matched: Set<string>,
) {
  const grouped: Record<string, Item[]> = {};
  const pending: { path: string; top: string; depth: number; cursor?: string }[] = [
    { path: "", top: "", depth: 0 },
  ];
  while (pending.length) {
    const cur = pending.shift()!;
    const { entries, nextCursor } = read<FolderPage>(
      ctx.ether.folders.list(root, cur.path, { cursor: cur.cursor }),
    );
    if (nextCursor) pending.unshift({ ...cur, cursor: nextCursor });
    for (const e of entries) {
      if (e.dir && cur.depth < 10)
        pending.push({
          path: e.path,
          top: cur.top || e.name,
          depth: cur.depth + 1,
        });
      else if (!e.dir && video.test(e.name)) {
        read(ctx.ether.folders.stat(root, e.path));
        const top = cur.top || e.name;
        const ep = e.path.match(/s(\d{1,2})e(\d{1,3})/i);
        (grouped[top] ||= []).push({
          root,
          path: e.path,
          ...(ep ? { season: Number(ep[1]), episode: Number(ep[2]) } : {}),
        });
      }
    }
  }
  for (const top of Object.keys(grouped)) {
    const manual = parse(
      read<string | null>(ctx.ether.kv.get(matchKey(root, top))),
      null,
    ) as Match | null;
    const isSeries = grouped[top].some((i) => i.episode !== undefined);
    const guess = identity(top);
    const tagged = manual ? undefined : byTag(ctx, guess.ids, isSeries);
    const found =
      manual || tagged
        ? []
        : read<{ titles: CatalogTitleSummary[] }>(
            ctx.ether.catalog.search(guess.title, 20, 0),
          ).titles || [];
    const wanted = normTitle(guess.title);
    const candidates = found
      .filter(
        (t) =>
          t.tmdbId &&
          kindMatches(t.type, isSeries) &&
          normTitle(t.title) === wanted &&
          (!guess.year || t.year === guess.year),
      )
      .map((t) => ({ tmdbId: t.tmdbId!, type: isSeries ? "series" : "movie" }));
    const match =
      manual || tagged || (candidates.length === 1 ? candidates[0] : undefined);
    if (!match) {
      unmatched.push({ root, name: top });
      continue;
    }
    matched.add(matchedKey(root, top));
    const key = `index:${match.type}:${match.tmdbId}`;
    (byId[key] ||= []).push(...grouped[top]);
  }
}

// An unconfigured install has no folder grants. Older conformance hosts did
// not implement folders.roots at all, so treat that the same as an empty grant
// set: a scheduled scan is still successful and simply clears stale state.
function folderRoots(ctx: PluginContext): string[] {
  try {
    return read<string[]>(ctx.ether.folders.roots()) || [];
  } catch {
    return [];
  }
}

function scan(ctx: PluginContext, roots = folderRoots(ctx)) {
  const byId: Record<string, Item[]> = {};
  const unmatched: Unmatched[] = [];
  const matched = new Set<string>();
  for (const root of roots) scanRoot(ctx, root, byId, unmatched, matched);
  const previous = new Set(read<string[]>(ctx.ether.kv.list("matched-file-head:")));
  for (const key of matched) {
    if (!previous.delete(key)) ctx.ether.kv.put(key, "1");
  }
  for (const key of previous) ctx.ether.kv.delete(key);

  const old = read<string[]>(ctx.ether.kv.list("index:"));
  for (const key of Object.keys(byId))
    ctx.ether.kv.put(key, JSON.stringify(byId[key]));
  for (const key of old) if (!byId[key]) ctx.ether.kv.delete(key);
  ctx.ether.kv.put("unmatched", JSON.stringify(unmatched));
  ctx.ether.kv.put("scanned", JSON.stringify(roots));
  return roots.length;
}
export function createPlugin(host?: EtherHost) {
  return plugin({
    manifest: manifest as Manifest,
    host,
    strings: { en, fr },
    routes: {
      job(_req, ctx) {
        scan(ctx);
        return { ok: true };
      },
      fileCoverage({ root, paths }, ctx) {
        const matched = new Map<string, boolean>();
        const covered = paths.filter((path) => {
          const head = path.split("/", 1)[0];
          let found = matched.get(head);
          if (found === undefined) {
            found = read<string | null>(ctx.ether.kv.get(matchedKey(root, head))) !== null;
            matched.set(head, found);
          }
          return found;
        });
        return { covered };
      },
      stream(req, ctx) {
        const parts = req.id.match(/^tmdb:(\d+)(?::(\d+):(\d+))?$/);
        if (!parts) return { streams: [] };
        const items = parse(
          read<string | null>(
            ctx.ether.kv.get(`index:${req.type}:${parts[1]}`),
          ),
          [],
        ) as Item[];
        return {
          streams: items
            .filter(
              (i) =>
                req.type !== "series" ||
                (i.season === Number(parts[2]) &&
                  i.episode === Number(parts[3])),
            )
            .map((i) => ({
              name: ctx.t("release"),
              title: i.path.split(/[\\/]/).pop(),
              ether: {
                file: rootedPath(i.root, i.path),
                releaseName: i.path.split(/[\\/]/).pop(),
              },
            })),
        };
      },
      // Category searches (manifest contributes.source.search): a kind
      // plugin looking for a film or episode by text gets the same folder
      // files as candidates. Ether checks each path is still inside a
      // granted folder before it becomes a candidate and again when it is
      // opened, so there is nothing to list or open here (no releaseFiles
      // or openStream routes). A folder that is briefly unmounted simply
      // drops out and the caller's other sources take over.
      sourceSearch(req, ctx) {
        const wanted = normTitle(req.query);
        if (!wanted) return { streams: [] };
        const movies = req.categories.includes(2000);
        const series = req.categories.includes(5000);
        const found = read<{ titles: CatalogTitleSummary[] }>(
          ctx.ether.catalog.search(req.query, 20, 0),
        ).titles || [];
        const streams: any[] = [];
        for (const t of found) {
          if (!t.tmdbId || normTitle(t.title) !== wanted) continue;
          if (!["movie", "show", "series"].includes(t.type)) continue;
          const type = t.type === "movie" ? "movie" : "series";
          if ((type === "movie" && !movies) || (type === "series" && !series))
            continue;
          const items = parse(
            read<string | null>(ctx.ether.kv.get(`index:${type}:${t.tmdbId}`)),
            [],
          ) as Item[];
          for (const i of items) {
            let size: number | undefined;
            try {
              size = read<{ size?: number }>(
                ctx.ether.folders.stat(i.root, i.path),
              ).size;
            } catch {
              // Ether reads a hosted file's size itself when size is omitted.
            }
            streams.push({
              name: ctx.t("release"),
              ether: {
                file: rootedPath(i.root, i.path),
                releaseName: i.path.split(/[\\/]/).pop(),
                ...(size ? { size } : {}),
              },
            });
          }
        }
        return { streams };
      },
      view(_req, ctx) {
        const scanned = read<string | null>(ctx.ether.kv.get("scanned"));
        const unmatched = parse(
          read<string | null>(ctx.ether.kv.get("unmatched")),
          [],
        ) as Unmatched[];
        const body: any[] = [
          {
            kind: "widget",
            widget: "ether.actionButton",
            props: { action: "scan", label: "$t:scan" },
          },
          ...unmatched.map(({ root, name }, i) => ({
            kind: "panel",
            title: { $: `folder${i}` },
            blocks: [
              {
                kind: "widget",
                widget: "ether.titleMatch",
                props: {
                  action: "match",
                  label: "$t:search",
                  params: { root, folder: name },
                },
              },
            ],
          })),
        ];
        if (!unmatched.length)
          body.push({
            kind: "text",
            content: !scanned
              ? "$t:notScanned"
              : scanned === "[]"
                ? "$t:noFolder"
                : "$t:empty",
          });
        return {
          spec: {
            specVersion: 1,
            layout: "list",
            header: [
              {
                kind: "page-header",
                title: "$t:page",
                description: "$t:description",
              },
            ],
            body,
          },
          data: Object.fromEntries(
            unmatched.map(({ root, name }, i) => [
              `folder${i}`,
              rootedPath(root, name),
            ]),
          ),
        };
      },
      action(req, ctx) {
        if (req.action === "scan") {
          if (!scan(ctx)) throw new Error(ctx.t("noFolder"));
          return { toast: ctx.t("scanned"), refresh: true };
        }
        const input = req.input as {
          root?: string;
          folder?: string;
          tmdbId?: number;
          mediaType?: string;
        };
        const unmatched = parse(
          read<string | null>(ctx.ether.kv.get("unmatched")),
          [],
        ) as Unmatched[];
        const roots = folderRoots(ctx);
        if (
          req.action !== "match" ||
          !input.root ||
          !input.folder ||
          !roots.includes(input.root) ||
          !unmatched.some(
            ({ root, name }) => root === input.root && name === input.folder,
          ) ||
          !input.tmdbId ||
          !["movie", "show", "series"].includes(input.mediaType || "")
        )
          throw new Error(ctx.t("invalidMatch"));
        ctx.ether.kv.put(
          matchKey(input.root, input.folder),
          JSON.stringify({
            tmdbId: input.tmdbId,
            type: input.mediaType === "movie" ? "movie" : "series",
          }),
        );
        scan(ctx, roots);
        return { toast: ctx.t("saved"), refresh: true };
      },
    },
  });
}
export const handle = createPlugin().handle;
