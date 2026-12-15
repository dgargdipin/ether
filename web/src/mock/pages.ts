// Mock Recommendations API (/ether/api/pages…) for `vite --mode mock` and the
// web tests. A small engine: pages of rows over the generated catalogue,
// Viewer-specific arrangement, one-row-per-library fan-out (≤6),
// audience, schedules, viewer variants and a kid viewer with an age
// limit, so every designer screen renders without a server.
import {
  defaultSeasonal,
  holidays,
  normalizePins,
  pinRowsInListOrder,
  SEASONAL,
} from "../lib/pages";
import { t } from "../i18n";
import type { CollectionSpec, TitleCard } from "../lib/contract";
import type {
  PageDoc,
  PageLibrary,
  PageRow,
  PageSource,
  PageSummary,
  PagePreview,
  PreviewRow,
  RowPage,
  Schedule,
  SourcesDoc,
} from "../lib/pages";
import { backdropFor, posterFor, type FakeTitle } from "./data";

interface Deps {
  catalog: FakeTitle[];
  metadataListsAvailable: () => boolean;
  card: (t: FakeTitle) => TitleCard;
  libraries: () => PageLibrary[];
  viewers: () => { id: number; title: string }[];
  collections: () => Pick<
    CollectionSpec,
    "id" | "name" | "mediaType" | "contentScope" | "builtIn" | "sources"
  >[];
  collectionMembers: (index: number) => FakeTitle[];
  matchesCollectionScope: (title: FakeTitle, scope: string) => boolean;
}

type Json = { status: number; body: unknown };
const ok = (body: unknown): Json => ({ status: 200, body });
const fail = (status: number, code: string, message: string): Json => ({
  status,
  body: { error: { code, message } },
});

/** The kid viewer: age limit PG, no Anime Shows. */
const KID = 3;
const KID_LIMIT = "PG";
const KID_HIDDEN_LIBRARY = 7;

function hash(s: string): number {
  let h = 2166136261;
  for (let i = 0; i < s.length; i++) h = Math.imul(h ^ s.charCodeAt(i), 16777619);
  return h >>> 0;
}

const CHOICE = (key: string, label: string, choices: [string, string][], def?: string) => ({
  key,
  label,
  type: "choice" as const,
  choices: choices.map(([value, l]) => ({ value, label: l })),
  default: def ?? choices[0]![0],
});

function builtinSources(): Omit<PageSource, "available" | "used" | "libraries">[] {
  const watch = ["charts"];
  const genres = [
    "action",
    "animation",
    "anime",
    "Comedy",
    "crime",
    "documentary",
    "drama",
    "family",
    "fantasy",
    "horror",
    "mystery",
    "romance",
    "science fiction",
    "sci-fi",
    "thriller",
    "western",
  ];
  const episodes = ["Episode", "New episodes", "Follow"];
  return [
    {
      kind: SEASONAL,
      title: t("Seasonal"),
      description: t("Movies and shows for the current holiday."),
      group: "collections",
      homeOnly: true,
      personal: false,
      look: {},
    },
    {
      kind: "picked-by-ether",
      title: "Picked by Ether",
      description: "Ether chooses a row here for each viewer",
      group: "picked-by-ether",
      personal: true,
      look: {},
    },
    {
      kind: "continue",
      title: "Continue",
      description: "What each viewer is part-way through, in any library",
      group: "keep",
      personal: true,
      needs: ["progress"],
      split: true,
      purpose: "continue",
      look: {},
    },
    {
      kind: "up-next",
      keywords: episodes,
      title: "Up Next",
      description: "The next episode of shows they're watching",
      group: "keep",
      personal: true,
      needs: ["episodes"],
      purpose: "nextUp",
      look: {},
    },
    {
      kind: "favorites",
      title: "Favorites",
      description: "Titles this viewer marked as favorites",
      group: "keep",
      personal: true,
      needs: ["added"],
      split: true,
      look: {},
    },
    {
      kind: "trending",
      keywords: genres,
      title: "Trending",
      description: t("Titles trending on TMDB today or this week."),
      group: "trending",
      personal: false,
      needs: watch,
      split: true,
      params: [
        CHOICE("window", "Window", [
          ["week", "This week"],
          ["day", "Today"],
        ]),
      ],
      look: {},
    },
    {
      kind: "acclaimed-unseen",
      title: "Acclaimed & Unseen",
      description: "Highly rated films each viewer hasn't seen, ordered by their taste.",
      group: "top",
      personal: true,
      look: {},
    },
    {
      kind: "genre-showcase",
      keywords: genres,
      title: "Acclaimed in a Genre",
      description: "Well-rated, popular titles grouped by genre, with a fresh selection each day.",
      group: "top",
      personal: false,
      look: {},
    },
    {
      kind: "popular",
      keywords: genres,
      title: "Popular",
      description: "TMDB's most popular right now",
      group: "trending",
      personal: false,
      needs: watch,
      split: true,
      look: {},
    },
    {
      kind: "top-10-today",
      title: "Top 10 today",
      description: "Trending, popularity and what viewers here watch, numbered",
      group: "trending",
      personal: false,
      needs: watch,
      look: { numbered: true },
    },
    {
      kind: "popular-here",
      title: "Popular on this server",
      description: "What viewers here played most in 30 days",
      group: "trending",
      personal: false,
      needs: ["popularity"],
      split: true,
      look: {},
    },
    {
      kind: "new",
      title: "New",
      description: "Newest releases, or newly playable here",
      group: "new",
      personal: false,
      needs: ["released"],
      split: true,
      params: [
        CHOICE("by", "Which", [
          ["released", "Released recently"],
          ["available", "Newly available"],
        ]),
      ],
      look: {},
    },
    {
      kind: "new-releases",
      title: t("New & Noteworthy"),
      description: t(
        "The newest movies and shows by release date, when enough recent titles match your filters.",
      ),
      keywords: genres,
      group: "new",
      personal: false,
      needs: ["released"],
      look: {},
    },
    {
      kind: "recently-added",
      title: "Recently added",
      description: t(
        "For catalog titles, movies use their release date. Shows use the latest aired episode’s date, or the show’s first air date if no episode date is known.",
      ),
      group: "new",
      personal: false,
      needs: ["added"],
      split: true,
      look: {},
    },
    {
      kind: "new-seasons",
      title: t("New Seasons of Your Shows"),
      description: t(
        "Shows you’re caught up on that have a recent season you haven’t started, if there are any.",
      ),
      keywords: episodes,
      group: "new",
      personal: true,
      needs: ["episodes", "taste"],
      look: {},
    },
    {
      kind: "airing-today",
      keywords: episodes,
      title: "Airing today",
      description: t("Shows with an episode airing today or this week."),
      group: "new",
      personal: false,
      needs: ["episodes"],
      look: {},
    },
    {
      kind: "upcoming",
      keywords: genres,
      title: "Upcoming",
      description: "Coming soon, weeks or months ahead",
      group: "new",
      personal: false,
      needs: watch,
      split: true,
      params: [
        CHOICE(
          "ahead",
          "How far ahead",
          [
            ["2w", "2 weeks"],
            ["1m", "A month"],
            ["3m", "3 months"],
          ],
          "1m",
        ),
      ],
      look: {},
    },
    {
      kind: "because-you-watched",
      title: "Because you watched",
      description: "Like something they just finished · up to 3 rows",
      group: "foryou",
      personal: true,
      needs: ["taste"],
      params: [
        {
          key: "count",
          label: "How many rows",
          type: "count" as const,
          min: 1,
          max: 3,
          default: "1",
        },
      ],
      look: {},
    },
    {
      kind: "top-10",
      title: "Top 10 for you",
      description: "The ten titles the taste model rates highest",
      group: "foryou",
      personal: true,
      needs: ["taste"],
      look: { numbered: true },
    },
    {
      kind: "something-different",
      title: t("Something Different"),
      description: t("Well-rated titles outside the viewer’s usual genres."),
      group: "foryou",
      personal: true,
      needs: ["taste"],
      look: {},
    },
    {
      kind: "fans-also-loved",
      title: t("Fans of What You Watch Also Loved"),
      description: t("Titles popular with people who enjoyed the same titles as this viewer."),
      group: "foryou",
      personal: true,
      needs: ["taste"],
      look: {},
    },
    {
      kind: "hidden-gems",
      title: "Hidden gems",
      description: "Little-known titles that fit their taste",
      group: "foryou",
      personal: true,
      needs: ["taste"],
      look: {},
    },
    {
      kind: "top-rated",
      keywords: genres,
      title: "Top rated",
      description: "TMDB's top rated, optionally in one genre",
      group: "top",
      personal: false,
      needs: watch,
      split: true,
      params: [
        { key: "genre", label: "Genre", type: "facetValue" as const, facet: "genre" },
        CHOICE(
          "votes",
          "Minimum votes",
          [
            ["", "Ether decides"],
            ["1000", "1,000"],
            ["10000", "10,000"],
          ],
          "",
        ),
      ].map((p, i) => (i === 1 ? { ...p, more: true } : p)),
      look: {},
    },
    {
      kind: "world-cinema",
      title: "Cinema in a Language",
      description:
        "Films in a language the viewer's history shows they watch (or world cinema across several), ranked by taste.",
      group: "browse",
      personal: true,
      params: [
        CHOICE(
          "language",
          "Original language",
          [
            ["en", "English"],
            ["fr", "French"],
            ["ko", "Korean"],
          ],
          "",
        ),
      ],
      look: {},
    },
    {
      kind: "made-in-a-country",
      title: "Made in a Country",
      description: "Movies and shows from the country or region you choose.",
      group: "browse",
      personal: false,
      split: true,
      params: [
        {
          ...CHOICE(
            "country",
            "Country or region of origin",
            [
              ["CA", "Canada"],
              ["KR", "South Korea"],
              ["US", "United States"],
            ],
            "US",
          ),
          required: true,
        },
      ],
      look: {},
    },
    {
      kind: "by-genre",
      keywords: genres,
      title: "By genre",
      description: "Ether picks a genre per viewer, or pin one (Anime, Horror…)",
      group: "browse",
      personal: false,
      needs: ["facet:genre"],
      split: true,
      params: [{ key: "genre", label: "Genre", type: "facetValue" as const, facet: "genre" }],
      look: {},
    },
    {
      kind: "by-decade",
      title: "By decade",
      description: "Ether picks, or pin one (1990s…)",
      group: "browse",
      personal: false,
      needs: ["facet:decade"],
      split: true,
      params: [{ key: "decade", label: "Decade", type: "facetValue" as const, facet: "decade" }],
      look: {},
    },
    {
      kind: "collection",
      title: "Collection",
      description: t("A collection on this server."),
      group: "collections",
      personal: false,
      needs: ["catalogue"],
      split: true,
      params: [{ key: "collection", label: "Collection", type: "ref" as const, required: true }],
      look: {},
    },
    {
      kind: "newly-available-episodes",
      keywords: episodes,
      title: t("Newly available episodes"),
      description: t(
        "Episodes that became playable on this server in the time you choose, newest first, if any are still available.",
      ),
      group: "new",
      personal: false,
      params: [
        {
          key: "window",
          label: t("Became playable in the last"),
          type: "choice",
          default: "2-months",
          choices: [
            { value: "2-weeks", label: t("2 weeks") },
            { value: "1-month", label: t("1 month") },
            { value: "2-months", label: t("2 months") },
            { value: "3-months", label: t("3 months") },
          ],
        },
      ],
      look: {},
    },
    {
      kind: "watchlist",
      title: t("Watchlist"),
      description: t("Titles on the viewer’s watchlist."),
      group: "keep",
      personal: true,
      params: [
        {
          key: "splitByAvailability",
          label: t("Split by availability"),
          type: "bool",
          default: "false",
        },
      ],
      look: {},
    },
    {
      kind: "collection-cards",
      title: t("Collections"),
      description: t("Show collections as clickable cards."),
      group: "collections",
      personal: false,
      homeOnly: true,
      params: [
        { key: "collections", label: t("Collections"), type: "collectionList", max: 50 },
        { key: "match", label: t("Collection name starts with"), type: "text", max: 100 },
      ],
      look: { card: "poster" },
    },
    {
      kind: "surface:sports:tonight",
      title: "Tonight",
      description: "Live and upcoming games",
      group: "plugins",
      personal: false,
      plugin: "Sports",
      homeOnly: true,
      look: {},
    },
    {
      kind: "shelf",
      title: "Plugin shelf",
      description: "Rows the library's plugin declares",
      group: "plugins",
      personal: false,
      needs: ["shelves"],
      params: [{ key: "shelf", label: "Shelf", type: "ref" as const, required: true }],
      look: {},
    },
    {
      kind: "live-now",
      title: "Live now",
      description: "What's on your channels right now",
      group: "live",
      personal: false,
      homeOnly: true,
      purpose: "live",
      params: [
        CHOICE(
          "group",
          "Channel group",
          [
            ["", "All channels"],
            ["favourites", "Favourites"],
          ],
          "",
        ),
      ],
      look: { style: "wide" },
    },
  ];
}

function capsOf(l: PageLibrary): string[] {
  if (l.caps?.length) return l.caps;
  if (l.experience === "listen") return ["progress", "added", "released", "shelves", "popularity"];
  if (l.experience === "read") return ["progress", "added", "released", "popularity"];
  if (l.plugin) return ["progress", "added", "released", "popularity", "shelves"];
  const base = [
    "charts",
    "taste",
    "progress",
    "added",
    "released",
    "popularity",
    "catalogue",
    "facet:genre",
    "facet:decade",
  ];
  return l.mediaType === "show" ? [...base, "episodes"] : [...base, "movies"];
}

function seasonalNames(): Record<string, string> {
  return {
    christmas: t("Christmas Movies"),
    "new-year": t("New Year's Eve"),
    halloween: t("Halloween"),
    valentines: t("Valentine's Day"),
    easter: t("Easter"),
    "thanksgiving-us": t("Thanksgiving"),
    "thanksgiving-ca": t("Thanksgiving"),
  };
}

function seasonalOptions() {
  const names = seasonalNames();
  return holidays().map(({ id }) => ({
    id,
    hasDefault: id in names,
    enabledByDefault: id in names && id !== "thanksgiving-ca",
  }));
}

function mockHolidayWindow(id: string, year: number): [Date, Date] | undefined {
  switch (id) {
    case "christmas":
      return [new Date(year, 11, 1), new Date(year, 11, 26)];
    case "new-year":
      return [new Date(year, 11, 26), new Date(year + 1, 0, 1)];
    case "halloween":
      return [new Date(year, 9, 1), new Date(year, 9, 31)];
    case "valentines":
      return [new Date(year, 1, 7), new Date(year, 1, 14)];
    case "thanksgiving-us": {
      const day = 22 + ((4 - new Date(year, 10, 22).getDay() + 7) % 7);
      return [new Date(year, 10, day - 7), new Date(year, 10, day + 3)];
    }
    case "thanksgiving-ca": {
      const day = 8 + ((1 - new Date(year, 9, 8).getDay() + 7) % 7);
      return [new Date(year, 9, day - 6), new Date(year, 9, day)];
    }
    case "easter": {
      // Fixtures for the mock calendar around the seed date.
      const easter: Record<number, [number, number]> = {
        2025: [3, 20],
        2026: [3, 5],
        2027: [2, 28],
        2028: [3, 16],
      };
      const date = easter[year];
      if (date) return [new Date(year, date[0], date[1] - 7), new Date(year, date[0], date[1] + 1)];
      return undefined;
    }
    default:
      return undefined;
  }
}

function mockSeasonal(source: PageRow["source"], at: Date) {
  const config: NonNullable<PageRow["source"]["seasonal"]> =
    source.seasonal ?? defaultSeasonal(seasonalOptions());
  const day = new Date(at.getFullYear(), at.getMonth(), at.getDate());
  let latest = -Infinity;
  let selected: (typeof config.holidays)[number] | undefined;
  for (const holiday of config.holidays) {
    if (!holiday.enabled) continue;
    for (let year = at.getFullYear() - 2; year <= at.getFullYear() + 1; year++) {
      const window = mockHolidayWindow(holiday.id, year);
      if (!window) continue;
      const [from, to] = window;
      from.setDate(from.getDate() - (holiday.daysBefore ?? 0));
      to.setDate(to.getDate() + (holiday.daysAfter ?? 0));
      if (from <= day && day <= to && from.getTime() > latest) {
        selected = holiday;
        latest = from.getTime();
      }
    }
  }
  return selected;
}

function scheduleAllows(s: Schedule | null | undefined, at: Date): boolean {
  if (!s) return true;
  const day = at.getDay();
  const hour = at.getHours();
  const part =
    hour >= 22 || hour < 5 ? "late" : hour < 12 ? "morning" : hour < 17 ? "afternoon" : "evening";
  if (s.days?.length && !s.days.includes(day)) return false;
  if (s.dayparts?.length && !s.dayparts.includes(part as never)) return false;
  if (s.months?.length && !s.months.includes(at.getMonth() + 1)) return false;
  if (s.holidays?.length) {
    const m = at.getMonth() + 1;
    const d = at.getDate();
    const inHoliday = s.holidays.some(
      (h) =>
        (h === "christmas" && m === 12 && d <= 26) ||
        (h === "halloween" && m === 10) ||
        (h === "valentines" && m === 2 && d >= 7 && d <= 14) ||
        (h === "new-year" && ((m === 12 && d >= 26) || (m === 1 && d === 1))),
    );
    if (!inHoliday) return false;
  }
  return true;
}

function nextAllowed(s: Schedule, from: Date): Date | undefined {
  const d = new Date(from);
  for (let i = 0; i < 24 * 400; i++) {
    d.setHours(d.getHours() + 1);
    if (scheduleAllows(s, d)) return d;
  }
  return undefined;
}

export function createPagesMock(deps: Deps) {
  const saved = new Map<string, RowPage>();
  let idSeq = 0;
  const rid = () => `rmock${String(++idSeq).padStart(4, "0")}`;

  const libs = () => deps.libraries();
  const libOf = (key: string): PageLibrary | undefined => {
    const m = /^library:(\d+)\/([a-z0-9_-]+)$/.exec(key);
    return m ? libs().find((l) => l.id === Number(m[1])) : undefined;
  };
  const tabsOf = (l: PageLibrary) =>
    l.rowsTabs ?? [
      { key: l.experience === "listen" ? "home" : "recommended", label: "Recommendations" },
    ];
  const pageKeys = () => [
    "home",
    ...libs().flatMap((l) => tabsOf(l).map((t) => `library:${l.id}/${t.key}`)),
  ];
  const pageName = (key: string) => {
    if (key === "home") return "Home";
    const l = libOf(key);
    const tab = l && tabsOf(l).find((t) => key.endsWith(`/${t.key}`));
    return l ? `${l.name} › ${tab?.label ?? "Recommendations"}` : key;
  };

  function seeded(key: string): RowPage {
    const row = (kind: string, extra: Partial<PageRow> = {}): PageRow => ({
      id: rid(),
      source: { kind, params: extra.source?.params },
      scope: extra.scope ?? {},
      name: extra.name,
      look: extra.look ?? {},
      placement: extra.placement ?? { mode: "auto", audience: { mode: "everyone" } },
    });
    if (key === "home") {
      const kid = deps.viewers().find((v) => v.id === KID);
      const col = deps.collections()[0];
      return {
        key,
        listOrder: true,
        rows: [
          row("continue", {
            placement: { mode: "pinned", position: 1, audience: { mode: "everyone" } },
          }),
          row("surface:sports:tonight", {
            placement: { mode: "pinned", position: 2, audience: { mode: "everyone" } },
          }),
          row("picked-by-ether"),
          row("trending", {
            source: { kind: "trending", params: { window: "week" } },
            scope: { libraries: [1, 2], perLibrary: true },
            look: { style: "hero" },
            placement: { mode: "pinned", position: 3, audience: { mode: "everyone" } },
          }),
          row("new", {
            source: { kind: "new", params: { by: "released" } },
            scope: { libraries: [1, 2], perLibrary: true },
            placement: { mode: "auto", audience: { mode: "everyone" } },
          }),
          row("picked-by-ether"),
          row("live-now"),
          ...(col
            ? [
                row("collection", {
                  source: { kind: "collection", params: { collection: String(col.id ?? "1") } },
                  scope: { libraries: [1] },
                  look: { style: "wide" },
                  placement: {
                    mode: "auto",
                    when: { days: [5, 6], dayparts: ["evening", "late"] },
                    audience: kid ? { mode: "only", viewers: [kid.id] } : { mode: "everyone" },
                  },
                }),
              ]
            : []),
          row("top-rated", {
            name: "Christmas Movies",
            scope: { libraries: [1] },
            placement: {
              mode: "pinned",
              position: 2,
              when: { holidays: ["christmas"] },
              audience: { mode: "everyone" },
            },
          }),
        ],
        variants: kid
          ? [
              {
                viewer: kid.id,
                rows: [],
              },
            ]
          : undefined,
        revision: 0,
      };
    }
    const lib = libOf(key);
    if (lib && (lib.experience === "listen" || lib.plugin)) {
      return {
        key,
        rows: [
          row("continue", { look: { style: lib.experience === "listen" ? "tiles" : "" } }),
          row("shelf", { source: { kind: "shelf", params: { shelf: "new" } } }),
          row("recently-added", { look: { card: lib.experience === "listen" ? "square" : "" } }),
          ...(lib.experience === "listen"
            ? [
                row("shelf", {
                  source: { kind: "shelf", params: { shelf: "top-songs" } },
                  look: { style: "tracks" },
                }),
              ]
            : []),
        ],
        revision: 0,
      };
    }
    return {
      key,
      rows: [
        ...(lib?.mediaType === "show"
          ? [
              row("continue", {
                placement: { mode: "pinned", position: 1, audience: { mode: "everyone" } },
              }),
              row("up-next", {
                placement: { mode: "pinned", position: 2, audience: { mode: "everyone" } },
              }),
              row("recently-added"),
            ]
          : [
              row("recently-added", {
                placement: { mode: "pinned", position: 1, audience: { mode: "everyone" } },
              }),
            ]),
        row("new"),
        row("trending", { source: { kind: "trending", params: { window: "week" } } }),
        row("top-rated", { placement: { mode: "auto", audience: { mode: "everyone" } } }),
        row("because-you-watched", { placement: { mode: "auto", audience: { mode: "everyone" } } }),
      ],
      revision: 0,
    };
  }

  const seededCache = new Map<string, RowPage>();
  function current(key: string): { page: RowPage; saved: boolean } {
    const s = saved.get(key);
    if (s) return { page: structuredClone(s), saved: true };
    if (!seededCache.has(key)) {
      const page = seeded(key);
      seededCache.set(key, {
        ...page,
        listOrder: true,
        rows: page.rows.map((row) => ({
          ...row,
          placement: { ...row.placement, mode: "auto", position: undefined },
        })),
      });
    }
    return { page: structuredClone(seededCache.get(key)!), saved: false };
  }

  function docFor(key: string): PageDoc {
    const { page, saved: isSaved } = current(key);
    const lib = libOf(key);
    const names = new Map(deps.viewers().map((v) => [v.id, v.title]));
    return {
      page,
      saved: isSaved,
      library: lib ? { ...lib, caps: capsOf(lib) } : undefined,
      libraries: key === "home" ? libs().map((l) => ({ ...l, caps: capsOf(l) })) : undefined,
      viewersWithChanges: (page.variants ?? [])
        .map((v) => ({
          id: v.viewer,
          name: names.get(v.viewer) ?? "",
          changes: v.rows.length,
        }))
        .filter((v) => v.changes > 0)
        .sort((a, b) => b.changes - a.changes),
    };
  }

  function sourcesFor(key: string): SourcesDoc {
    const lib = libOf(key);
    const pageLibs = lib ? [lib] : libs();
    const scopedDescriptions: Record<string, Record<string, string>> = {
      "new-releases": {
        movie: t(
          "The newest movies by release date, when enough recent titles match your filters.",
        ),
        show: t("The newest shows by release date, when enough recent titles match your filters."),
      },
      "made-in-a-country": {
        movie: t("Movies from the country or region you choose."),
        show: t("Shows from the country or region you choose."),
      },
    };
    const { page } = current(key);
    const used = new Map<string, number>();
    for (const r of page.rows) used.set(r.source.kind, (used.get(r.source.kind) ?? 0) + 1);
    const candidates = builtinSources().filter(
      (s) =>
        !lib ||
        !["watchlist", "newly-available-episodes"].includes(s.kind) ||
        (!lib.plugin && lib.mediaType === "show"),
    );
    const sources: PageSource[] = candidates.map((s) => {
      const fits = pageLibs.filter((l) => (s.needs ?? []).every((n) => capsOf(l).includes(n)));
      const missingMetadata =
        ["trending", "popular", "airing-today", "upcoming"].includes(s.kind) &&
        !deps.metadataListsAvailable();
      const available =
        !missingMetadata && (s.homeOnly ? !lib : (s.needs ?? []).length === 0 || fits.length > 0);
      const refs =
        s.kind === "collection" || s.kind === SEASONAL
          ? deps.collections().map((c, i) => ({ value: String(c.id ?? i + 1), label: c.name }))
          : s.kind === "collection-cards"
            ? deps
                .collections()
                .map((c, i) => ({ value: String(5_000_000_000_000_000 + i + 1), label: c.name }))
            : s.kind === "shelf"
              ? [
                  { value: "new", label: "New releases" },
                  { value: "charts", label: "Charts" },
                  { value: "playlists", label: "Playlists" },
                  { value: "top-songs", label: "Top songs this week" },
                ]
              : undefined;
      const builtIn = deps
        .collections()
        .find(
          (collection) =>
            collection.builtIn && collection.sources?.[0]?.kind === `ether-row:${s.kind}`,
        );
      return {
        ...s,
        split:
          !["continue", "up-next", "picked-by-ether", "collection-cards", "live-now"].includes(
            s.kind,
          ) && !s.kind.startsWith("surface:"),
        description: scopedDescriptions[s.kind]?.[lib?.mediaType ?? ""] ?? s.description,
        collectionId: builtIn?.id,
        available,
        unavailable: missingMetadata
          ? "metadata_source_unavailable"
          : available
            ? undefined
            : "No library here has what it needs",
        libraries: fits.map((l) => l.id),
        used: used.get(s.kind) ?? 0,
        refs,
      };
    });
    return {
      sources,
      seasonalOptions: key === "home" ? seasonalOptions() : undefined,
      libraries: pageLibs.map((l) => ({ ...l, caps: capsOf(l) })),
      collections: deps.collections().map((c, i) => ({
        id: String(c.id ?? i + 1),
        name: c.name,
        count: 24,
        mediaType: c.mediaType ?? "movie",
        contentScope:
          c.contentScope ?? (c.mediaType === "mixed" ? ["movie", "show"] : [c.mediaType]),
      })),
    };
  }

  function sourceInfo(kind: string) {
    return builtinSources().find((s) => s.kind === kind);
  }

  function titleFor(r: PageRow, libName: string | undefined, key: string): string {
    const info = sourceInfo(r.source.kind);
    let base = info?.title ?? r.source.kind;
    if (r.source.kind === "collection") {
      base =
        deps.collections().find((c, i) => String(c.id ?? i + 1) === r.source.params?.collection)
          ?.name ?? "Collection";
    }
    if (r.source.kind === "shelf") {
      base =
        sourcesFor(key)
          .sources.find((s) => s.kind === "shelf")
          ?.refs?.find((x) => x.value === r.source.params?.shelf)?.label ?? base;
    }
    if (r.source.kind === "continue") base = "Continue Watching";
    if (r.name)
      return libName
        ? r.name.replaceAll("{library}", libName)
        : r.name.replaceAll(" {library}", "").replaceAll("{library}", "");
    return libName ? `${base} ${libName}` : base;
  }

  function items(
    seed: string,
    lib: PageLibrary | undefined,
    kid: boolean,
    n = 12,
    source?: PageRow["source"],
  ): TitleCard[] {
    const pool = deps.catalog.filter((t) => {
      if (source?.kind === "acclaimed-unseen" && (t.type !== "movie" || (t.rating ?? 0) < 7.3))
        return false;
      if (
        source?.kind === "genre-showcase" &&
        ((t.rating ?? 0) < 7 || !t.genres?.includes("Drama"))
      )
        return false;
      if (source?.kind === "made-in-a-country" && t.country !== (source.params?.country || "US"))
        return false;
      if (
        source?.kind === "world-cinema" &&
        (t.type !== "movie" || (source.params?.language && t.language !== source.params.language))
      )
        return false;
      if (!lib || lib.experience !== "watch" || lib.plugin) return true;
      return t.type === (lib.mediaType === "show" ? "show" : "movie");
    });
    const start = hash(seed) % Math.max(1, pool.length - n);
    return pool.slice(start, start + n).map((t) => {
      const card = deps.card(t);
      const episode = source?.kind === "newly-available-episodes";
      const episodeTitle = "Second Chances";
      const c: TitleCard = episode
        ? {
            ...card,
            key: `${card.key}-s1e2`,
            type: "episode",
            title: episodeTitle,
            showTitle: card.title,
            season: 1,
            episode: 2,
            backdrop: backdropFor(`${card.key}-s1e2`, episodeTitle),
          }
        : card;
      return kid ? { ...c, contentRating: ["G", "PG", "TV-Y7", "TV-PG"][hash(c.key) % 4] } : c;
    });
  }

  function collectionCards(row: PageRow, count: number): TitleCard[] {
    const prefix = row.source.params?.match?.trim().toLowerCase();
    const refs = deps.collections().map((collection, index) => ({
      ...collection,
      key: String(5_000_000_000_000_000 + index + 1),
      art: deps.catalog[index],
    }));
    const chosen = prefix
      ? refs
          .filter((c) => c.name.toLowerCase().startsWith(prefix))
          .sort((a, b) => a.name.localeCompare(b.name))
      : (row.source.params?.collections ?? "")
          .split(",")
          .flatMap((id) => refs.filter((c) => c.key === id));
    return chosen
      .slice(0, count)
      .flatMap((c) => (c.art ? [{ ...deps.card(c.art), key: c.key, title: c.name }] : []));
  }

  function preview(
    key: string,
    body: { page?: RowPage; viewer?: number; at?: string; count?: number },
  ): PagePreview {
    const perRow = body.count ?? 12;
    const page = body.page ?? current(key).page;
    const at = body.at ? new Date(body.at) : new Date();
    const viewer = body.viewer ?? 0;
    const kid = viewer === KID;
    const variant = page.variants?.find((v) => v.viewer === viewer);
    const pageLib = libOf(key);
    const names = new Map(deps.viewers().map((v) => [v.id, v.title]));
    const ghosts: PreviewRow[] = [];
    const pinned: { pos: number; rows: PreviewRow[] }[] = [];
    const fixedSlots = new Set<number>();
    const auto: PreviewRow[][] = [];
    const banners: PreviewRow[] = [];
    const ordered: PreviewRow[] = [];
    const suggestions = ["hidden-gems", "popular", "recently-added", "because-you-watched"].filter(
      (kind) =>
        !page.rows.some((row) => row.source.kind === kind) &&
        !page.excludedPicks?.some(
          (pick) => pick.hub === `${key}.${kind}` && (!pick.viewer || pick.viewer === viewer),
        ) &&
        !variant?.rows.some(
          (row) => row.hub === `${key}.${kind}` && row.placement?.mode === "hide",
        ),
    );
    for (const base of page.rows) {
      const o = variant?.rows.find((x) => x.row === base.id);
      const r: PageRow = {
        ...base,
        look: o?.look ?? base.look,
        placement: o?.placement ?? base.placement,
      };
      const pl = r.placement;
      const slot = r.source.kind === "picked-by-ether";
      let info = sourceInfo(r.source.kind);
      if (pl.mode === "pinned") fixedSlots.add(pl.position ?? 1);
      if (pl.mode === "hide" && base.placement.mode === "pinned") {
        fixedSlots.add(base.placement.position ?? 1);
      }
      const ghost = (
        hiddenReason: string,
        hints?: Pick<
          PreviewRow,
          "previewAs" | "previewAt" | "emptyReason" | "emptyCount" | "minimumCount"
        >,
      ) => {
        ghosts.push({
          hubId: `${r.id}~ghost`,
          rowId: r.id,
          mode: pl.mode,
          look: r.look,
          personal: Boolean(info?.personal),
          ghost: true,
          hiddenReason,
          ...hints,
          present: { rowId: r.id },
          title: titleFor(r, undefined, key),
          kind: r.source.kind,
          items: [],
        });
      };
      if ((variant?.onlyFixed ?? page.onlyFixed) && (page.listOrder ? slot : pl.mode === "auto")) {
        ghost("Only fixed rows are shown");
        continue;
      }
      if (pl.mode === "hide") {
        ghost("Hidden for this viewer");
        continue;
      }
      const aud = pl.audience;
      if (aud?.mode === "only" && !aud.viewers?.includes(viewer)) {
        ghost(
          viewer
            ? `Not for ${names.get(viewer) ?? "this viewer"}`
            : `Only for ${(aud.viewers ?? []).map((v) => names.get(v)).join(", ")}`,
          { previewAs: aud.viewers?.[0] },
        );
        continue;
      }
      if (viewer && aud?.mode === "except" && aud.viewers?.includes(viewer)) {
        ghost(`Not for ${names.get(viewer) ?? "this viewer"}`);
        continue;
      }
      if (slot) {
        const pick = suggestions.shift();
        if (!pick) {
          ghost("Ether chooses a row here for each viewer", {
            emptyReason: "no-titles",
          });
          continue;
        }
        r.source = { kind: pick };
        info = sourceInfo(pick);
      }
      const surface = r.source.kind.startsWith("surface:");
      if (surface && viewer === 2) {
        ghost("Vela hides this row when empty", { emptyReason: "no-titles" });
        continue;
      }
      const scopeLibs = pageLib
        ? [pageLib]
        : ((r.scope.libraries?.length
            ? r.scope.libraries.map((id) => libs().find((l) => l.id === id)).filter(Boolean)
            : libs().filter((l) =>
                (info?.needs ?? []).every((n) => capsOf(l).includes(n)),
              )) as PageLibrary[]);
      const visibleLibs = kid ? scopeLibs.filter((l) => l.id !== KID_HIDDEN_LIBRARY) : scopeLibs;
      const fan = !pageLib && r.scope.perLibrary ? visibleLibs.slice(0, 6) : [undefined];
      if (kid && r.source.kind === "top-rated" && r.name?.includes("Horror")) {
        ghost(`Nothing within ${names.get(viewer)}'s ${KID_LIMIT} limit`);
        continue;
      }
      const seasonal = r.source.kind === SEASONAL ? mockSeasonal(r.source, at) : undefined;
      const seasonalCollection = seasonal?.collectionId
        ? deps.collections().findIndex((c, i) => String(c.id ?? i + 1) === seasonal.collectionId)
        : -1;
      const seasonalTitle = seasonal?.collectionId
        ? deps.collections()[seasonalCollection]?.name
        : seasonalNames()[seasonal?.id ?? ""];
      if (r.source.kind === SEASONAL && !seasonalTitle) {
        ghost(t("No holiday is active"));
        continue;
      }
      if (!scheduleAllows(pl.when, at)) {
        const when = pl.when ? nextAllowed(pl.when, at) : undefined;
        ghost(
          pl.when?.holidays?.length ? "Shows in its holiday season" : "Scheduled for another time",
          { previewAt: when?.toISOString() },
        );
        continue;
      }
      if (
        viewer === 0 &&
        !slot &&
        !r.pickedHub &&
        info?.personal &&
        !surface &&
        r.source.kind !== "acclaimed-unseen"
      ) {
        ghost("", { emptyReason: "personal" });
        continue;
      }
      if (
        viewer &&
        pageLib?.mediaType === "show" &&
        page.skipHome !== false &&
        r.source.kind === "continue"
      ) {
        ghost("All 5 titles already show on Home.", { emptyReason: "home-overlap", emptyCount: 5 });
        continue;
      }
      if (pageLib?.mediaType === "show" && pl.mode === "auto" && r.source.kind === "top-rated") {
        ghost("Only 3 titles. Give this row a fixed spot to show it.", {
          emptyReason: "minimum-size",
          emptyCount: 3,
          minimumCount: 5,
        });
        continue;
      }
      const built: PreviewRow[] = fan.map((l) => {
        const libName = l?.name;
        return {
          hubId: r.pickedHub ?? (slot ? `${key}.${r.source.kind}` : l ? `${r.id}@${l.id}` : r.id),
          rowId: r.id,
          library: l?.id,
          mode: pl.mode as never,
          why: "",
          note:
            !info?.personal && r.look.skipRepeats && ghosts.length > 1
              ? "2 skipped (shown above)"
              : undefined,
          look: r.look,
          personal: Boolean(info?.personal),
          flags:
            kid && r.source.kind === "collection"
              ? ["1 unrated title (hidden for this viewer)"]
              : kid && surface
                ? ["Sports Tonight · TV-PG (declared by the plugin)"]
                : undefined,
          present: {
            rowId: r.id,
            layout: r.look.style || info?.look.style || undefined,
            card: r.look.card || (pageLib?.experience === "listen" ? "square" : undefined),
            library: l?.id,
            numbered: r.look.numbered ?? info?.look.numbered ?? undefined,
            surface: surface ? { plugin: "Sports", surface: "sports.tonight" } : undefined,
          },
          title:
            seasonalTitle && !r.name
              ? [seasonalTitle, libName].filter(Boolean).join(" ")
              : titleFor(r, libName, key),
          kind: r.source.kind,
          items: surface
            ? []
            : r.source.kind === "live-now"
              ? ["Nature at Night", "Saturday Football", "Evening News", "Jazz After Dark"].map(
                  (title, index) => ({
                    key: `live-${index}`,
                    title,
                    type: "movie",
                    poster: posterFor(`live-${index}`, title),
                    backdrop: backdropFor(`live-${index}`, title),
                  }),
                )
              : r.source.kind === "collection-cards"
                ? collectionCards(r, perRow)
                : seasonalCollection >= 0
                  ? deps.collectionMembers(seasonalCollection).slice(0, perRow).map(deps.card)
                  : items(
                      `${r.id}${r.source.kind}${JSON.stringify(r.source.params)}${l?.id ?? ""}`,
                      l ?? pageLib,
                      kid,
                      r.source.kind === "up-next" ? Math.min(3, perRow) : perRow,
                      r.source,
                    ),
        };
      });
      if (page.listOrder) {
        ordered.push(...built);
      } else if (r.source.kind === "featured-banner") {
        banners.push(...built);
      } else if (pl.mode === "pinned") {
        built.forEach(
          (b, i) =>
            (b.why = i === 0 ? `Pinned to #${pl.position} for everyone` : "Same row, next library"),
        );
        pinned.push({ pos: pl.position ?? 1, rows: built });
      } else {
        built.forEach((b) => (b.why = "Fits what this viewer plays"));
        auto.push(built);
      }
    }
    const rows = auto.flat();
    pinned.sort((a, b) => a.pos - b.pos);
    const filledSlots = new Set(pinned.map(({ pos }) => pos));
    for (const pin of pinned) {
      const gaps = [...fixedSlots].filter((pos) => pos < pin.pos && !filledSlots.has(pos)).length;
      rows.splice(pin.pos - gaps - 1, 0, ...pin.rows);
    }
    rows.unshift(...banners);
    if (page.listOrder) rows.push(...ordered);
    rows.push(...ghosts);
    // Collection copies in the mock stand in for identical title lists.
    const collectionRows = new Map(
      page.rows.map((row) => [
        row.id,
        row.source.collectionId ??
          (row.source.kind === "collection" ? row.source.params?.collection : undefined),
      ]),
    );
    const seenCollections = new Map<string, PreviewRow>();
    for (const row of rows) {
      if (!row.rowId || row.ghost || !row.items?.length) continue;
      const collection = collectionRows.get(row.rowId);
      if (!collection) continue;
      const key = JSON.stringify([collection, row.library]);
      const duplicateOf = seenCollections.get(key);
      if (duplicateOf && row.look.skipRepeats) {
        row.skippedTitles = duplicateOf.items?.map((item) => ({
          ratingKey: item.key,
          title: item.title,
          reason: "earlier_row",
          earlierRowHubId: duplicateOf.hubId,
        }));
        row.items = [];
        row.ghost = true;
        row.emptyReason = "duplicate";
        row.duplicateOf = duplicateOf.rowId;
      } else if (!duplicateOf) seenCollections.set(key, row);
    }
    const counted = rows.filter(
      (r) => !r.ghost && !r.present.surface && r.kind !== "featured-banner",
    );
    for (const banner of banners) {
      const featured =
        banner.look?.bannerSource === "first-row"
          ? rows.find((row) => !row.ghost && row.kind !== "featured-banner")
          : counted.find((row) => row.kind === "trending" && row.items?.length);
      if (!featured?.items?.length) continue;
      banner.bannerSource = featured.title;
      banner.items = featured.items.slice(0, 6);
    }
    const kidViewer = kid ? deps.viewers().find((v) => v.id === KID) : undefined;
    return {
      summary: {
        rows: counted.length,
        pinned: counted.filter((r) => r.mode === "pinned").length,
        auto: counted.filter((r) => !r.mode || r.mode === "auto").length,
        appOnly: rows.filter((r) => !r.ghost && (r.present.surface || r.kind === "featured-banner"))
          .length,
      },
      rows,
      access: kidViewer
        ? {
            viewer: kidViewer.id,
            name: kidViewer.title,
            ageLimit: KID_LIMIT,
            unrated: "hidden",
            librariesSeen: libs().length - 1,
            librariesTotal: libs().length,
            hiddenLibraries: libs()
              .filter((l) => l.id === KID_HIDDEN_LIBRARY)
              .map((l) => l.name),
          }
        : null,
    };
  }

  function validate(page: RowPage): string | null {
    const seen = new Set<string>();
    for (const [i, r] of page.rows.entries()) {
      if (!/^r[a-z0-9]{8}$/.test(r.id) || seen.has(r.id))
        return `rows[${i}]: id is missing, malformed or repeated`;
      seen.add(r.id);
      if (r.placement.mode === "pinned" && !(r.placement.position && r.placement.position >= 1))
        return `rows[${i}]: placement: a pinned row needs a position from 1 to 50`;
    }
    return null;
  }

  function handle(method: string, seg: string[], body: unknown, headers: Headers): Json | null {
    if (seg[0] === "row-sources" && seg[1] === "facets" && method === "GET") {
      const facet = seg[3];
      const values =
        facet === "decade"
          ? ["1970s", "1980s", "1990s", "2000s", "2010s", "2020s"]
          : [
              "Action",
              "Animation",
              "Anime",
              "Comedy",
              "Documentary",
              "Drama",
              "Family",
              "Horror",
              "Romance",
              "Science Fiction",
              "Thriller",
            ];
      return ok({
        values: values.map((v) => ({
          value: v.toLowerCase(),
          label: v,
          count: 10 + (hash(v) % 90),
        })),
      });
    }
    if (seg[0] !== "pages") return null;
    if (seg.length === 1 && method === "GET") {
      const out: PageSummary[] = pageKeys().map((key) => {
        const { page, saved: isSaved } = current(key);
        const l = libOf(key);
        const catalogue =
          !l ||
          (!l.plugin && !l.pluginId && (capsOf(l).includes("catalogue") || Boolean(l.mediaType)));
        return {
          key,
          name: pageName(key),
          library: l?.id,
          tab: l ? key.split("/")[1] : undefined,
          experience: l?.experience ?? "",
          mediaType: l?.mediaType,
          pluginId: l?.pluginId,
          catalogue,
          rowCount: page.rows.length,
          saved: isSaved,
          apps:
            l?.experience === "listen"
              ? ["vela", "plex", "mediaBrowser"]
              : ["plex", "mediaBrowser", "vela", "silo"],
        };
      });
      return ok(out);
    }
    const key = decodeURIComponent(seg[1] ?? "").replaceAll("~", "/");
    if (!pageKeys().includes(key)) return fail(404, "not_found", "no such page");
    const sub = seg[2];
    if (!sub) {
      if (method === "GET") return ok(docFor(key));
      if (method === "DELETE") {
        saved.delete(key);
        seededCache.delete(key);
        return ok(docFor(key));
      }
      if (method === "PUT") {
        const page = body as RowPage;
        const ifMatch = headers.get("If-Match");
        if (ifMatch === null) return fail(428, "precondition_required", "If-Match is required");
        const cur = current(key).page;
        if (Number(ifMatch) !== cur.revision)
          return fail(
            409,
            "conflict",
            "Someone else saved this page. Reload it to see their changes.",
          );
        const problem = validate(page);
        if (problem) return fail(400, "validation", problem);
        saved.set(key, {
          ...normalizePins(structuredClone(page)),
          key,
          revision: cur.revision + 1,
          updatedAt: new Date().toISOString(),
        });
        return ok(docFor(key));
      }
    }
    if (sub === "sources" && method === "GET") return ok(sourcesFor(key));
    if (sub === "template" && method === "GET") {
      // The same list order is used for the default page and its preview.
      const everyone = { mode: "everyone" as const };
      const tpl: RowPage = {
        key,
        listOrder: true,
        revision: 0,
        rows: [
          {
            id: "rtplcont1",
            source: { kind: "continue", params: {} },
            scope: {},
            look: {},
            placement: { mode: "auto", audience: everyone },
          },
          {
            id: "rtpltrnd1",
            source: { kind: "picked-by-ether" },
            scope: {},
            look: {},
            placement: { mode: "auto", audience: everyone },
          },
          {
            id: "rtplgems1",
            source: { kind: "picked-by-ether" },
            scope: {},
            look: {},
            placement: { mode: "auto", audience: everyone },
          },
        ],
      };
      return ok(tpl);
    }
    if (sub === "preview" && method === "POST") {
      const b = (body ?? {}) as { page?: RowPage };
      if (b.page) {
        const problem = validate(b.page);
        if (problem) return fail(400, "validation", problem);
      }
      return ok(preview(key, body as never));
    }
    if (sub === "rows" && seg[3] === "preview" && method === "POST") {
      const b = body as {
        row: PageRow;
        page?: RowPage;
        collectionPage?: boolean;
        viewer?: number;
        at?: string;
        count?: number;
      };
      const page =
        b.page && !b.collectionPage
          ? {
              ...b.page,
              rows: b.page.rows.some((r) => r.id === b.row.id)
                ? b.page.rows.map((r) => (r.id === b.row.id ? b.row : r))
                : [...b.page.rows, b.row],
            }
          : {
              ...current(key).page,
              rows: [
                {
                  ...b.row,
                  placement: { mode: "auto" as const, audience: { mode: "everyone" as const } },
                },
              ],
            };
      const p = preview(key, {
        page,
        viewer: b.viewer,
        at: b.at,
        count: b.count,
      });
      const rows = p.rows?.filter((r) => r.rowId === b.row.id && (b.page || !r.ghost)) ?? [];
      const collection = rows[0]?.items?.[0];
      const layout = b.collectionPage && b.row.collectionPage;
      let collectionPage;
      if (collection && layout) {
        const members = deps.collectionMembers(Number(collection.key) - 5_000_000_000_000_001);
        const now = b.at ? new Date(b.at) : new Date();
        collectionPage = {
          name: collection.title,
          rows: layout.rows.map(({ id, name, source }) => {
            const {
              media = "all",
              date = "release",
              days = "30",
              rating = "7",
              genre = "",
            } = source.params ?? {};
            const cutoff = new Date(now);
            cutoff.setDate(cutoff.getDate() - Number(days));
            const dateOf = (title: FakeTitle) =>
              date === "added" ? title.addedAt : title.released;
            let titles = members.filter(
              (title) =>
                deps.matchesCollectionScope(title, media) &&
                (b.viewer !== KID ||
                  title.contentRating === "G" ||
                  title.contentRating === "PG" ||
                  title.contentRating === "TV-Y7" ||
                  title.contentRating === "TV-PG"),
            );
            let title = "Popular";
            switch (source.kind) {
              case "collection-recent":
                title = "Recent";
                titles = titles
                  .filter((item) => {
                    const date = new Date(dateOf(item));
                    return date >= cutoff && date <= now;
                  })
                  .sort((a, b) => dateOf(b).localeCompare(dateOf(a)));
                break;
              case "collection-rated":
                title = "Top rated";
                titles = titles
                  .filter(
                    (item) =>
                      (item.rating ?? 0) >= Number(rating) &&
                      item.votes >= Number(source.params?.votes ?? 0),
                  )
                  .sort((a, b) => (b.rating ?? 0) - (a.rating ?? 0));
                break;
              case "collection-genre":
                title = "Genre";
                titles = titles.filter((item) =>
                  item.genres?.some((g) => g.toLowerCase() === genre.toLowerCase()),
                );
                titles.sort((a, b) => b.popularity - a.popularity);
                break;
              default:
                titles.sort((a, b) => b.popularity - a.popularity);
            }
            return {
              hubId: id,
              rowId: id,
              title: name || title,
              kind: source.kind,
              look: {},
              present: {},
              personal: false,
              items: titles.slice(0, 20).map(deps.card),
            };
          }),
        };
      }
      return ok({
        rows,
        total: rows.reduce((n, r) => n + (r.items?.length ?? 0), 0),
        collectionPage,
      });
    }
    if (sub === "impact" && method === "POST") {
      const page = (body as { page?: RowPage }).page;
      return ok({
        viewers: deps.viewers().length,
        withChanges: (page?.variants ?? []).filter(
          (v) => v.rows.length || v.onlyFixed !== undefined,
        ).length,
      });
    }
    return fail(404, "not_found", "no such API endpoint");
  }

  function collectionUsage(id: string) {
    const collection = deps.collections().find((c) => c.id === id);
    return pageKeys().flatMap((key) =>
      current(key)
        .page.rows.filter(
          ({ source }) =>
            source.collectionId === id ||
            (source.kind === "collection" && source.params?.collection === id) ||
            (!source.collectionId &&
              collection?.builtIn &&
              collection.sources?.[0]?.kind === `ether-row:${source.kind}`),
        )
        .map((row) => ({
          page: key,
          pageName: pageName(key),
          rowId: row.id,
          rowName: row.name || collection?.name || "",
          placement: row.placement.mode,
          position: row.placement.position,
        })),
    );
  }

  function collectionPickedOn(id: string) {
    if (id !== "ether-row-top-rated") return [];
    return pageKeys()
      .filter((key) => {
        const { page } = current(key);
        return (
          page.listOrder &&
          !page.onlyFixed &&
          !libOf(key)?.plugin &&
          page.rows.some(
            (row) => row.source.kind === "picked-by-ether" && row.placement.mode !== "hide",
          ) &&
          !page.rows.some((row) => row.source.kind === "top-rated")
        );
      })
      .map(pageName);
  }

  function removeCollectionRows(id: string) {
    for (const use of collectionUsage(id)) {
      const { page } = current(use.page);
      saved.set(
        use.page,
        pinRowsInListOrder({
          ...page,
          revision: page.revision + 1,
          rows: page.rows.filter((row) => row.id !== use.rowId),
        }),
      );
    }
  }

  return { handle, preview, saved, collectionUsage, collectionPickedOn, removeCollectionRows };
}

export type PagesMock = ReturnType<typeof createPagesMock>;
