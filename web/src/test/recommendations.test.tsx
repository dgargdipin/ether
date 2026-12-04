import { cleanup, fireEvent, screen, waitFor, within } from "@testing-library/react";
import { afterEach, describe, expect, it } from "vitest";
import type { PageDoc, PagePreview, PageRow, RowPage, SourcesDoc } from "../lib/pages";
import { calls, renderApp, settleUi } from "./harness";

const WAIT = { timeout: 4000 };

type PreviewBody = { page?: RowPage; viewer?: number; device: string; at: string };

function lastPreview(fake: Parameters<typeof calls>[0]): PreviewBody {
  return calls(fake, "POST", "/pages/home/preview").at(-1)!.body as PreviewBody;
}

async function home() {
  const r = renderApp("/recommendations");
  await screen.findByRole("region", { name: "#1: Continue Watching" }, WAIT);
  return r;
}

afterEach(() => localStorage.clear());

describe("Recommendations designer", () => {
  it("shows the page as the one list of rows, with placement, kind and fan-out", async () => {
    const { fake } = await home();
    const cw = screen.getByRole("region", { name: "#1: Continue Watching" });
    expect(cw).toHaveTextContent("Pinned #1");
    expect(within(cw).getByText("Personal")).toBeInTheDocument();
    const tonight = screen.getByRole("region", { name: "#2: Tonight" });
    expect(within(tonight).getByText("Only in Vela")).toBeInTheDocument();
    // Trending, one row per library, sits in one bracket.
    const block = screen.getByRole("group", { name: /^Trending · one row per library/ });
    expect(within(block).getByRole("region", { name: "#3: Trending Movies" })).toBeInTheDocument();
    expect(
      within(block).getByRole("region", { name: "#4: Trending TV Shows" }),
    ).toBeInTheDocument();
    // The saved page is previewed (no draft), for the typical viewer.
    const body = lastPreview(fake);
    expect(body.page).toBeUndefined();
    expect(body.viewer).toBeUndefined();
    expect(body.device).toBe("tv");
    // In rotation closes the page; this page still lets Ether add its own rows.
    expect(screen.getByRole("heading", { name: "In rotation" })).toBeInTheDocument();
    expect(screen.getByText("Ether still adds rows of its own to this page")).toBeInTheDocument();
    expect(screen.queryByText("Ether's personal rows")).toBeNull();
    // No row list outside the page.
    expect(screen.queryByRole("tab", { name: "Overrides" })).toBeNull();
    expect(screen.getByRole("heading", { name: "Recommendations" })).toBeInTheDocument();
  });

  it("configures and previews how a collection card opens from its own row", async () => {
    const { fake } = await home();
    expect(screen.queryByRole("button", { name: "Page settings" })).toBeNull();
    fireEvent.click(screen.getByRole("button", { name: "Add a row at position 1" }));
    const drawer = within(await screen.findByRole("dialog", {}, WAIT));
    fireEvent.click(await drawer.findByRole("button", { name: "Collections" }, WAIT));
    const opening = within(
      await drawer.findByRole("region", { name: "When a collection card opens in Vela" }, WAIT),
    );
    expect(opening.getByRole("radio", { name: "Open the full grid" })).toHaveAttribute(
      "aria-checked",
      "true",
    );
    fireEvent.click(drawer.getByRole("button", { name: "Add a collection" }));
    fireEvent.click(screen.getByRole("menuitemradio", { name: "Edge of Your Seat" }));
    fireEvent.click(opening.getByRole("radio", { name: "Open as a page of rows" }));
    const days = opening.getByRole("spinbutton", { name: "Days" });
    expect(days).toHaveAttribute("min", "1");
    expect(days).toHaveAttribute("max", "365");
    fireEvent.click(opening.getByRole("button", { name: "Preview collection page" }));
    const popular = within(await opening.findByRole("region", { name: "Popular" }, WAIT));
    expect(popular.getAllByRole("listitem").length).toBeGreaterThan(0);
    expect(opening.getByRole("heading", { name: "Edge of Your Seat" })).toBeInTheDocument();
    expect(opening.getByText("See all")).toBeInTheDocument();
    fireEvent.click(drawer.getByRole("button", { name: "Add to page" }));
    fireEvent.click(screen.getByRole("button", { name: "Save page" }));
    await waitFor(() => expect(calls(fake, "PUT", "/pages/home")).toHaveLength(1), WAIT);
    const saved = calls(fake, "PUT", "/pages/home")[0]!.body as RowPage;
    expect(
      saved.rows
        .find((row) => row.source.kind === "collection-cards")
        ?.collectionPage?.rows.map((row) => row.source.kind),
    ).toEqual(["collection-recent", "collection-popular"]);
  });

  it("adds a row in place: + at #3, pick a source, the rows appear in the draft, then save", async () => {
    const { fake } = await home();
    fireEvent.click(screen.getByRole("button", { name: "Add a row at position 3" }));
    const drawer = await screen.findByRole("dialog", {}, WAIT);
    expect(within(drawer).getByText("What fills this row?")).toBeInTheDocument();
    fireEvent.click(await within(drawer).findByRole("button", { name: "Top rated" }, WAIT));
    expect(
      await within(drawer).findByRole("region", { name: "Libraries" }, WAIT),
    ).toBeInTheDocument();
    // The new rows preview in place, outlined as new, before anything is added.
    await waitFor(
      () =>
        expect(screen.getByRole("region", { name: "#3: Top rated Movies" })).toBeInTheDocument(),
      WAIT,
    );
    expect(
      within(screen.getByRole("region", { name: "#3: Top rated Movies" })).getByText(
        "New · in the draft",
      ),
    ).toBeInTheDocument();
    const previewed = lastPreview(fake).page!;
    const added = previewed.rows.find((r) => r.source.kind === "top-rated" && !r.name)!;
    expect(added.placement).toMatchObject({ mode: "pinned", position: 3 });
    expect(added.scope.perLibrary).toBe(true);
    expect(added.id).toMatch(/^r[a-z0-9]{8}$/);

    fireEvent.click(within(drawer).getByRole("button", { name: "Add to page" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull(), WAIT);
    expect(screen.getByText("Unsaved changes · kept if you leave")).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: /Save page/ }));
    await waitFor(() => expect(calls(fake, "PUT", "/pages/home")).toHaveLength(1), WAIT);
    const put = calls(fake, "PUT", "/pages/home")[0]!.body as RowPage;
    expect(put.rows.some((r) => r.id === added.id)).toBe(true);
    await waitFor(
      () => expect(screen.queryByText("Unsaved changes · kept if you leave")).toBeNull(),
      WAIT,
    );
  });

  it("edits a row in the one drawer: look changes go to the draft and preview; remove takes it off", async () => {
    const { fake } = await home();
    fireEvent.click(screen.getByRole("button", { name: "Edit Continue Watching" }));
    const drawer = await screen.findByRole("dialog", {}, WAIT);
    expect(within(drawer).getByRole("tab", { name: "Settings" })).toBeInTheDocument();
    expect(within(drawer).getByRole("tab", { name: "Content" })).toBeInTheDocument();
    fireEvent.click(within(drawer).getByRole("switch", { name: "Hide watched" }));
    await waitFor(() => {
      const page = lastPreview(fake).page;
      const cw = page?.rows.find((r) => r.source.kind === "continue");
      expect(cw?.look.hideWatched).toBe(true);
    }, WAIT);
    fireEvent.click(within(drawer).getByRole("tab", { name: "Content" }));
    await waitFor(
      () => expect(calls(fake, "POST", "/pages/home/rows/preview").length).toBe(1),
      WAIT,
    );
    fireEvent.click(within(drawer).getByRole("button", { name: "Remove from page" }));
    await waitFor(() => {
      const page = lastPreview(fake).page;
      expect(page?.rows.some((r) => r.source.kind === "continue")).toBe(false);
    }, WAIT);
  });

  it("keeps the draft when you leave and restores it, then Discard drops it", async () => {
    await home();
    fireEvent.click(screen.getByRole("button", { name: "Remove Continue Watching" }));
    expect(
      await screen.findByText("Unsaved changes · kept if you leave", {}, WAIT),
    ).toBeInTheDocument();
    await waitFor(() =>
      expect(
        Object.keys(localStorage).some((k) => k.startsWith("ether.recommendations.draft:home@")),
      ).toBe(true),
    );
    cleanup();
    renderApp("/recommendations");
    expect(
      await screen.findByText("Unsaved changes · kept if you leave", {}, WAIT),
    ).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: /Discard/ }));
    await waitFor(() =>
      expect(screen.queryByText("Unsaved changes · kept if you leave")).toBeNull(),
    );
    expect(
      Object.keys(localStorage).some((k) => k.startsWith("ether.recommendations.draft:")),
    ).toBe(false);
  });

  it("says when someone else saved the page first", async () => {
    const { fake } = await home();
    fireEvent.click(screen.getByRole("button", { name: "Remove Continue Watching" }));
    await screen.findByText("Unsaved changes · kept if you leave", {}, WAIT);
    // Another owner saves first.
    await fake.fetch("/ether/api/pages/home", {
      method: "PUT",
      headers: { "If-Match": "0" },
      body: JSON.stringify({
        key: "home",
        mode: "curated",
        length: {},
        picks: false,
        rows: [],
        revision: 0,
      }),
    });
    fireEvent.click(screen.getByRole("button", { name: /Save page/ }));
    expect(
      await screen.findByText(/Someone else saved this page while you were editing/, {}, WAIT),
    ).toBeInTheDocument();
  });

  it("previews as a child: the access strip and rows hidden for them", async () => {
    const { fake } = renderApp("/recommendations?as=3");
    const strip = await screen.findByLabelText("Viewer access", {}, WAIT);
    expect(strip).toHaveTextContent("The Kids · age limit PG");
    expect(strip).toHaveTextContent(/Sees \d+ of \d+ libraries \(not Anime Shows\)/);
    expect(lastPreview(fake).viewer).toBe(3);
  });

  it("edits for one viewer: changes become theirs, and Reset to Everyone drops them", async () => {
    const { fake } = renderApp("/recommendations?editing=2");
    await screen.findByRole("region", { name: "#1: Continue Watching" }, WAIT);
    expect(screen.getByText(/Editing Sam Rivera's page only/)).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: "Hide Continue Watching for Sam Rivera" }));
    await waitFor(() => {
      const page = lastPreview(fake).page!;
      const cw = page.rows.find((r) => r.source.kind === "continue")!;
      expect(cw.placement.mode).toBe("pinned");
      const v = page.variants?.find((x) => x.viewer === 2);
      expect(v?.rows.find((o) => o.row === cw.id)?.placement?.mode).toBe("hide");
    }, WAIT);
  });

  it("Remove takes a page row off the page; no hidden row is left behind", async () => {
    const { fake } = await home();
    fireEvent.click(screen.getByRole("button", { name: "Remove Continue Watching" }));
    await waitFor(() => {
      const page = lastPreview(fake).page!;
      expect(page.rows.some((r) => r.source.kind === "continue")).toBe(false);
    }, WAIT);
  });

  it("switches a page off Ether's own rows, keeping only the owner's", async () => {
    const { fake } = await home();
    fireEvent.click(screen.getByRole("button", { name: "Keep only my rows" }));
    await waitFor(() => {
      const page = lastPreview(fake).page!;
      expect(page.picks).toBe(false);
      expect(page.rows.some((r) => r.placement.mode === "hide")).toBe(false);
    }, WAIT);
    expect(screen.queryByText("Ether still adds rows of its own to this page")).toBeNull();
  });

  it("switches a page over with the default rows it doesn't have yet", async () => {
    const { fake } = await home();
    const before = lastPreview(fake).page;
    expect(before).toBeUndefined();
    fireEvent.click(screen.getByRole("button", { name: "Add the default rows" }));
    await waitFor(() => {
      const page = lastPreview(fake).page!;
      expect(page.picks).toBe(false);
      // New defaults come in as Auto rows; the page's own Continue Watching keeps its pin.
      const gems = page.rows.find((r) => r.source.kind === "hidden-gems");
      expect(gems?.placement.mode).toBe("auto");
      expect(page.rows.filter((r) => r.source.kind === "continue")).toHaveLength(1);
      expect(page.rows.find((r) => r.name === "Trending Now")?.placement.mode).toBe("auto");
    }, WAIT);
  });

  it("opens the page and row a link names", async () => {
    renderApp("/recommendations?page=library:9/home");
    await waitFor(
      () =>
        expect(screen.getByRole("button", { name: "Page" })).toHaveTextContent("Field Recordings"),
      WAIT,
    );
    fireEvent.click(screen.getByRole("button", { name: "Page" }));
    fireEvent.click(screen.getByRole("menuitemradio", { name: "Mode and tuning" }));
    const drawer = await screen.findByRole("dialog", {}, WAIT);
    expect(within(drawer).getByRole("radio", { name: /Curated/ })).toHaveAttribute(
      "aria-checked",
      "true",
    );
  });
});

function automaticHome(
  kind: string,
  hubId: string,
  title: string,
  viewer?: number,
  rows: PageRow[] = [],
) {
  return renderApp(
    viewer ? `/recommendations?editing=${viewer}` : "/recommendations",
    {},
    (fake) => {
      const fetch = fake.fetch;
      fake.fetch = async (input, init) => {
        const response = await fetch(input, init);
        const path = String(input);
        if (path.endsWith("/pages/home") && (!init?.method || init.method === "GET")) {
          const doc = (await response.json()) as PageDoc;
          return Response.json({ ...doc, page: { ...doc.page, rows, variants: [] } });
        }
        if (path.endsWith("/pages/home/sources")) {
          const doc = (await response.json()) as SourcesDoc;
          return Response.json({
            ...doc,
            sources: [
              {
                kind,
                title,
                description: "",
                group: "new",
                available: true,
                used: 0,
                libraries: [],
                look: {},
                personal: false,
              },
            ],
          });
        }
        if (!path.endsWith("/pages/home/preview")) return response;
        // An unedited draft isn't sent: the preview is of the saved rows.
        const page = lastPreview(fake).page ?? { rows, variants: [] };
        const row = page.rows.find(
          (r) =>
            r.source.kind === kind &&
            (r.placement.audience.mode === "everyone" ||
              (viewer !== undefined && r.placement.audience.viewers?.includes(viewer))),
        );
        const placement =
          page.variants?.find((v) => v.viewer === viewer)?.rows.find((o) => o.row === row?.id)
            ?.placement ?? row?.placement;
        const preview = (await response.json()) as PagePreview;
        return Response.json({
          ...preview,
          picks: [],
          notShown: [],
          rows:
            placement?.mode === "hide"
              ? []
              : [
                  {
                    hubId,
                    kind,
                    title,
                    rowId: row?.id,
                    look: {},
                    present: {},
                    items: [],
                    personal: false,
                  },
                ],
        });
      };
    },
  );
}

async function saveHome(fake: Parameters<typeof calls>[0]): Promise<RowPage> {
  fireEvent.click(screen.getByRole("button", { name: /Save page/ }));
  await waitFor(() => expect(calls(fake, "PUT", "/pages/home")).toHaveLength(1), WAIT);
  return calls(fake, "PUT", "/pages/home")[0]!.body as RowPage;
}

it("saves a re-added automatic row using the hidden row's ID", async () => {
  const title = "Newly available movies";
  const kind = "newly-available-movies";
  const { fake } = automaticHome(kind, "availability.movies", title);
  fireEvent.click(await screen.findByLabelText(`Edit ${title}`, {}, WAIT));
  const drawer = screen.getByRole("dialog");
  fireEvent.click(within(drawer).getByRole("button", { name: "Remove from page" }));
  await waitFor(() => expect(lastPreview(fake).page?.rows[0]?.placement.mode).toBe("hide"), WAIT);
  const hidden = lastPreview(fake).page!.rows[0]!;
  await settleUi(() => expect(screen.queryByRole("dialog")).toBeNull());

  fireEvent.click(screen.getByLabelText("Add a row at position 1"));
  fireEvent.click(await screen.findByRole("button", { name: title }, WAIT));
  fireEvent.click(screen.getByRole("button", { name: "Add to page" }));
  await settleUi(() => expect(screen.queryByRole("dialog")).toBeNull());

  const saved = await saveHome(fake);
  expect(saved.rows).toHaveLength(1);
  expect(saved.rows[0]).toMatchObject({
    id: hidden.id,
    source: { kind },
    placement: { mode: "pinned" },
  });
});

it("saves a viewer's automatic Watchlist change without adding a row for another viewer", async () => {
  const other: PageRow = {
    id: "rwatchlst",
    source: { kind: "watchlist" },
    scope: {},
    look: {},
    placement: { mode: "show", audience: { mode: "only", viewers: [1] } },
  };
  const { fake } = automaticHome("watchlist", "watchlist.saved", "Watchlist", 2, [other]);
  fireEvent.click(await screen.findByLabelText(/^Hide Watchlist for /, {}, WAIT));

  const saved = await saveHome(fake);
  expect(saved.rows).toHaveLength(2);
  expect(saved.rows[0]).toEqual(other);
  const base = saved.rows[1]!;
  const audience = { mode: "only", viewers: [2] };
  expect(base).toMatchObject({
    source: { kind: "watchlist" },
    placement: { mode: "auto", audience },
  });
  expect(saved.variants).toEqual([
    expect.objectContaining({
      viewer: 2,
      rows: [expect.objectContaining({ row: base.id, placement: { mode: "hide", audience } })],
    }),
  ]);
});

it("Remove on an automatic Home row keeps it off while Ether adds its own rows", async () => {
  const title = "Newly available movies";
  const kind = "newly-available-movies";
  const stored: PageRow = {
    id: "rnewmovie",
    source: { kind },
    scope: {},
    look: {},
    placement: { mode: "auto", audience: { mode: "everyone" } },
  };
  const { fake } = automaticHome(kind, "availability.movies", title, undefined, [stored]);
  fireEvent.click(await screen.findByRole("button", { name: `Remove ${title}` }, WAIT));
  await waitFor(() => expect(lastPreview(fake).page?.rows[0]?.placement.mode).toBe("hide"), WAIT);

  const saved = await saveHome(fake);
  // The rule stays, hidden, so the row doesn't come straight back.
  expect(saved.rows).toEqual([
    expect.objectContaining({
      id: stored.id,
      source: { kind },
      placement: { mode: "hide", audience: { mode: "everyone" } },
    }),
  ]);
});

/** Home with picks on and the given rows and variants. */
function homeWith(rows: PageRow[], variants: RowPage["variants"] = [], template?: Promise<void>) {
  return renderApp("/recommendations", {}, (fake) => {
    const fetch = fake.fetch;
    let saved: RowPage | undefined;
    fake.fetch = async (input, init) => {
      const path = String(input);
      if (path.endsWith("/pages/home/template") && template) await template;
      if (path.endsWith("/pages/home/preview") && saved && typeof init?.body === "string") {
        // An unedited draft isn't sent: preview these rows, not the fake's own.
        const body = JSON.parse(init.body) as PreviewBody;
        if (!body.page) init = { ...init, body: JSON.stringify({ ...body, page: saved }) };
      }
      const response = await fetch(input, init);
      if (path.endsWith("/pages/home") && (!init?.method || init.method === "GET")) {
        const doc = (await response.json()) as PageDoc;
        saved = { ...doc.page, picks: true, rows, variants };
        return Response.json({ ...doc, page: saved });
      }
      return response;
    };
  });
}

const row = (id: string, kind: string, placement: PageRow["placement"]): PageRow => ({
  id,
  source: { kind },
  scope: {},
  look: {},
  placement,
});
const everyone = { mode: "everyone" as const };

it("Keep only my rows keeps the hidden rows a viewer still sees", async () => {
  const forSam = row("rshownsam", "hidden-gems", { mode: "hide", audience: everyone });
  const onlyKids = row("rkidsonly", "comfort", {
    mode: "hide",
    audience: { mode: "only", viewers: [3] },
  });
  const leftover = row("rleftover", "crowd", { mode: "hide", audience: everyone });
  const shown = row("rcontinue", "continue", { mode: "pinned", position: 1, audience: everyone });
  const { fake } = homeWith(
    [shown, forSam, onlyKids, leftover],
    [{ viewer: 2, rows: [{ row: forSam.id, placement: { mode: "auto", audience: everyone } }] }],
  );
  fireEvent.click(await screen.findByRole("button", { name: "Keep only my rows" }, WAIT));
  await waitFor(() => expect(lastPreview(fake).page?.picks).toBe(false), WAIT);

  const saved = await saveHome(fake);
  expect(saved.rows.map((r) => r.id)).toEqual([shown.id, forSam.id, onlyKids.id]);
  expect(saved.variants?.[0]?.rows[0]?.row).toBe(forSam.id);
});

describe("default rows that load slowly", () => {
  function slowTemplate() {
    let release!: () => void;
    const template = new Promise<void>((r) => (release = r));
    const shown = row("rcontinue", "continue", { mode: "pinned", position: 1, audience: everyone });
    const top = row("rtoptenxx", "top-10", { mode: "auto", audience: everyone });
    const r = homeWith([shown, top], [], template);
    return { ...r, release };
  }

  it("waits for them: the buttons can't ask twice", async () => {
    const { fake, release } = slowTemplate();
    const add = await screen.findByRole("button", { name: "Add the default rows" }, WAIT);
    fireEvent.click(add);
    await waitFor(() => expect(add).toBeDisabled(), WAIT);
    expect(screen.getByRole("button", { name: "Keep only my rows" })).toBeDisabled();
    fireEvent.click(add);
    release();
    await waitFor(() => expect(lastPreview(fake).page?.picks).toBe(false), WAIT);
    expect(calls(fake, "GET", "/pages/home/template")).toHaveLength(1);
    expect(lastPreview(fake).page!.rows.filter((r) => r.name === "Trending Now")).toHaveLength(1);
  });

  it("drops them when the draft changed while they loaded", async () => {
    const { fake, release } = slowTemplate();
    fireEvent.click(await screen.findByRole("button", { name: "Add the default rows" }, WAIT));
    fireEvent.click(await screen.findByRole("button", { name: "Remove Continue Watching" }, WAIT));
    await waitFor(() => {
      expect(lastPreview(fake).page?.rows.some((r) => r.source.kind === "continue")).toBe(false);
    }, WAIT);
    release();
    await screen.findByText("The page changed while the default rows loaded: try again", {}, WAIT);
    const page = lastPreview(fake).page!;
    expect(page.picks).toBe(true);
    expect(page.rows.map((r) => r.id)).toEqual(["rtoptenxx"]);
  });

  it("drops a Reset that was cancelled while they loaded", async () => {
    const { fake, release } = slowTemplate();
    await screen.findByRole("button", { name: "Add the default rows" }, WAIT);
    fireEvent.click(screen.getByRole("button", { name: "Page" }));
    fireEvent.click(screen.getByRole("menuitemradio", { name: "Mode and tuning" }));
    const settings = await screen.findByRole("dialog", {}, WAIT);
    fireEvent.click(within(settings).getByRole("button", { name: /Reset to default/ }));
    fireEvent.click(within(settings).getByRole("button", { name: "Reset page" }));
    // Pending: Reset waits for the default rows.
    await waitFor(
      () => expect(within(settings).getByRole("button", { name: "Reset page" })).toBeDisabled(),
      WAIT,
    );
    fireEvent.click(within(settings).getByRole("button", { name: "Cancel" }));
    const posts = calls(fake, "POST", "/pages/home/preview").length;
    release();
    await waitFor(() => expect(calls(fake, "GET", "/pages/home/template")).toHaveLength(1), WAIT);
    await new Promise((r) => setTimeout(r, 800));
    // The draft is the saved page still: nothing to save, no new preview.
    expect(calls(fake, "POST", "/pages/home/preview").length).toBe(posts);
    expect(
      screen.queryByText("Default rows are in the draft: save the page to keep them"),
    ).toBeNull();
    expect(screen.getByRole("button", { name: /Save page/ })).toBeDisabled();
  });

  it("drops them when you open another page while they loaded", async () => {
    const { fake, release } = slowTemplate();
    fireEvent.click(await screen.findByRole("button", { name: "Add the default rows" }, WAIT));
    const posts = calls(fake, "POST", "/pages/home/preview").length;
    fireEvent.click(screen.getByRole("button", { name: "Page" }));
    fireEvent.click(await screen.findByRole("menuitemradio", { name: /Movies/ }, WAIT));
    await waitFor(
      () => expect(calls(fake, "POST", "/pages/library").length).toBeGreaterThan(0),
      WAIT,
    );
    const movies = calls(fake, "POST", "/pages/library").length;
    release();
    await new Promise((r) => setTimeout(r, 800));
    // Nothing was applied to Home, and the Movies draft is untouched.
    expect(calls(fake, "POST", "/pages/home/preview").length).toBe(posts);
    const last = calls(fake, "POST", "/pages/library").slice(movies);
    expect(last.every((c) => !(c.body as PreviewBody).page)).toBe(true);
    expect(
      screen.queryByText("Default rows are in the draft: save the page to keep them"),
    ).toBeNull();
  });
});
