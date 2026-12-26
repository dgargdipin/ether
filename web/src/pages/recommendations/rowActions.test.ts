import { describe, expect, it } from "vitest";
import type { PageLibrary, PageRow, RowPage } from "../../lib/pages";
import { countSelectedVisibleRows, splitPerLibraryRow } from "./rowActions";

const MOVIES: PageLibrary = { id: 1, name: "Movies", experience: "watch", mediaType: "movie" };
const TV_SHOWS: PageLibrary = { id: 2, name: "TV Shows", experience: "watch", mediaType: "show" };
const DOCS: PageLibrary = { id: 3, name: "Documentaries", experience: "watch", mediaType: "movie" };

function makeRow(overrides: Partial<PageRow> & { id: string }): PageRow {
  return {
    source: { kind: "trending" },
    scope: {},
    look: {},
    placement: { mode: "auto", audience: { mode: "everyone" } },
    ...overrides,
  };
}

function makePage(rows: PageRow[], variants?: RowPage["variants"]): RowPage {
  return {
    key: "home",
    revision: 1,
    rows,
    ...(variants ? { variants } : {}),
  };
}

describe("splitPerLibraryRow", () => {
  it("splits a 2-library pinned row into independent single-library rows and expands {library}", () => {
    const page = makePage([
      makeRow({
        id: "r1",
        name: "Continue Watching",
        source: { kind: "continue" },
        placement: { mode: "pinned", position: 1, audience: { mode: "everyone" } },
      }),
      makeRow({
        id: "r2",
        name: "Top 10 {library}",
        source: { kind: "top-rated", params: { window: "week" } },
        scope: { perLibrary: true, libraries: [1, 2] },
        look: { style: "wide", card: "landscape", cleanBackdrop: true },
        placement: { mode: "pinned", position: 2, audience: { mode: "everyone" } },
      }),
      makeRow({
        id: "r3",
        name: "Recently Added",
        source: { kind: "recent" },
        placement: { mode: "pinned", position: 3, audience: { mode: "everyone" } },
      }),
    ]);

    let seq = 0;
    const { page: next, newIds } = splitPerLibraryRow(
      page,
      "r2",
      [MOVIES, TV_SHOWS],
      () => `split-${++seq}`,
      "Top 10",
    );

    expect(newIds).toEqual(["split-1", "split-2"]);
    expect(next.rows.map((r) => r.id)).toEqual(["r1", "split-1", "split-2", "r3"]);

    expect(next.rows[0]!.placement.position).toBe(1);
    expect(next.rows[1]).toMatchObject({
      id: "split-1",
      name: "Top 10 Movies",
      scope: { perLibrary: false, libraries: [1] },
      look: { style: "wide", card: "landscape", cleanBackdrop: true },
      placement: { mode: "pinned", position: 2 },
    });
    expect(next.rows[2]).toMatchObject({
      id: "split-2",
      name: "Top 10 TV Shows",
      scope: { perLibrary: false, libraries: [2] },
      look: { style: "wide", card: "landscape", cleanBackdrop: true },
      placement: { mode: "pinned", position: 3 },
    });
    expect(next.rows[3]!.placement.position).toBe(4);
  });

  it("splits a 3-library unnamed row with distinct source + library names and shifts later pins by +2", () => {
    const page = makePage([
      makeRow({
        id: "r-trend",
        source: { kind: "trending" },
        scope: { perLibrary: true, libraries: [1, 2, 3] },
        placement: { mode: "pinned", position: 2, audience: { mode: "everyone" } },
      }),
      makeRow({
        id: "r-auto",
        name: "Auto Row",
        placement: { mode: "auto", audience: { mode: "everyone" } },
      }),
      makeRow({
        id: "r-pin3",
        name: "Pinned 3",
        placement: { mode: "pinned", position: 3, audience: { mode: "everyone" } },
      }),
      makeRow({
        id: "r-pin5",
        name: "Pinned 5",
        placement: { mode: "pinned", position: 5, audience: { mode: "everyone" } },
      }),
    ]);

    let seq = 0;
    const { page: next, newIds } = splitPerLibraryRow(
      page,
      "r-trend",
      [MOVIES, TV_SHOWS, DOCS],
      () => `n-${++seq}`,
      "Trending",
    );

    expect(newIds).toEqual(["n-1", "n-2", "n-3"]);
    expect(
      next.rows.slice(0, 3).map((r) => [r.name, r.scope.libraries, r.placement.position]),
    ).toEqual([
      ["Trending Movies", [1], 2],
      ["Trending TV Shows", [2], 3],
      ["Trending Documentaries", [3], 4],
    ]);
    expect(next.rows[3]!.placement).toEqual({ mode: "auto", audience: { mode: "everyone" } });
    expect(next.rows[4]!.placement.position).toBe(5);
    expect(next.rows[5]!.placement.position).toBe(7);
  });

  it("disambiguates static custom names that omit {library}", () => {
    const page = makePage([
      makeRow({
        id: "r-custom",
        name: "Weekend Picks",
        scope: { perLibrary: true, libraries: [1, 2] },
        placement: { mode: "auto", audience: { mode: "everyone" } },
      }),
    ]);

    let seq = 0;
    const { page: next } = splitPerLibraryRow(
      page,
      "r-custom",
      [MOVIES, TV_SHOWS],
      () => `c-${++seq}`,
      "Trending",
    );

    expect(next.rows.map((r) => r.name)).toEqual([
      "Weekend Picks Movies",
      "Weekend Picks TV Shows",
    ]);
    expect(
      next.rows.every((r) => r.placement.mode === "auto" && r.placement.position === undefined),
    ).toBe(true);
  });

  it("clones viewer overrides for each split row ID and removes the old override", () => {
    const page = makePage(
      [
        makeRow({
          id: "r-split",
          name: "Top 10 {library}",
          scope: { perLibrary: true, libraries: [1, 2] },
          placement: { mode: "pinned", position: 1, audience: { mode: "everyone" } },
        }),
        makeRow({
          id: "r-keep",
          name: "Trending",
          placement: { mode: "pinned", position: 2, audience: { mode: "everyone" } },
        }),
      ],
      [
        {
          viewer: 7,
          rows: [
            {
              row: "r-split",
              look: { style: "hero" },
              placement: { mode: "hide", audience: { mode: "everyone" } },
            },
            {
              row: "r-keep",
              placement: { mode: "pinned", position: 4, audience: { mode: "everyone" } },
            },
          ],
        },
        {
          viewer: 9,
          rows: [
            {
              row: "r-split",
              placement: { mode: "pinned", position: 2, audience: { mode: "everyone" } },
            },
            {
              row: "r-keep",
              placement: { mode: "pinned", position: 3, audience: { mode: "everyone" } },
            },
          ],
        },
      ],
    );

    let seq = 0;
    const { page: next } = splitPerLibraryRow(
      page,
      "r-split",
      [MOVIES, TV_SHOWS],
      () => `v-${++seq}`,
      "Top 10",
    );

    expect(next.variants?.[0]?.rows).toEqual([
      {
        row: "v-1",
        look: { style: "hero" },
        placement: { mode: "hide", audience: { mode: "everyone" } },
      },
      {
        row: "v-2",
        look: { style: "hero" },
        placement: { mode: "hide", audience: { mode: "everyone" } },
      },
      {
        row: "r-keep",
        placement: { mode: "pinned", position: 4, audience: { mode: "everyone" } },
      },
    ]);

    expect(next.variants?.[1]?.rows).toEqual([
      {
        row: "v-1",
        placement: { mode: "pinned", position: 2, audience: { mode: "everyone" } },
      },
      {
        row: "v-2",
        placement: { mode: "pinned", position: 3, audience: { mode: "everyone" } },
      },
      {
        row: "r-keep",
        placement: { mode: "pinned", position: 4, audience: { mode: "everyone" } },
      },
    ]);
  });

  it("is a no-op when row is not perLibrary or has fewer than 2 libraries", () => {
    const page = makePage([
      makeRow({ id: "r1", scope: { perLibrary: false, libraries: [1, 2] } }),
      makeRow({ id: "r2", scope: { perLibrary: true, libraries: [1] } }),
    ]);

    expect(splitPerLibraryRow(page, "r1", [MOVIES, TV_SHOWS], () => "x", "Trending")).toEqual({
      page,
      newIds: [],
    });
    expect(splitPerLibraryRow(page, "r2", [MOVIES], () => "x", "Trending")).toEqual({
      page,
      newIds: [],
    });
    expect(splitPerLibraryRow(page, "missing", [MOVIES, TV_SHOWS], () => "x", "Trending")).toEqual({
      page,
      newIds: [],
    });
  });
});

describe("countSelectedVisibleRows", () => {
  it("counts all visible fan-out rows sharing a selected per-library rowId", () => {
    const visibleRowIds = ["r1", "r2", "r2", "r2", "r3", undefined];

    expect(countSelectedVisibleRows(visibleRowIds, new Set())).toBe(0);
    expect(countSelectedVisibleRows(visibleRowIds, new Set(["r1"]))).toBe(1);
    expect(countSelectedVisibleRows(visibleRowIds, new Set(["r2"]))).toBe(3);
    expect(countSelectedVisibleRows(visibleRowIds, new Set(["r1", "r2"]))).toBe(4);
  });
});
