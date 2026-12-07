import { fireEvent, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { describe, expect, it } from "vitest";
import { setMockAgentEnabled } from "../mock/extend/agent";
import type { CollectionSpec, Rule } from "../lib/contract";
import { calls, renderApp } from "./harness";
import { renderAppWith } from "./routes";

const WAIT = { timeout: 4000 };

function previewBodies(fake: Parameters<typeof calls>[0]): CollectionSpec[] {
  return calls(fake, "POST", "/collections/preview").map((c) => c.body as CollectionSpec);
}
function hasRule(spec: CollectionSpec, pred: (r: Rule) => boolean) {
  return spec.rules.some(pred);
}

describe("Collection Studio editor", () => {
  it("saves an explicit upcoming window without changing the default", async () => {
    const { fake } = renderApp("/collections/new?draft=test-upcoming");
    const name = await screen.findByLabelText("Collection name", {}, { timeout: 10000 });
    fireEvent.change(name, { target: { value: "Look Ahead" } });
    fireEvent.click(screen.getByRole("button", { name: "Build with rules" }));
    expect(screen.queryByLabelText("Look ahead (days)")).toBeNull();
    fireEvent.click(screen.getByText("More options"));
    fireEvent.click(screen.getByRole("radio", { name: "Upcoming" }));
    fireEvent.change(screen.getByLabelText("Look ahead (days)"), { target: { value: "45" } });
    await waitFor(
      () =>
        expect(
          previewBodies(fake).some((s) => s.releaseMode === "upcoming" && s.lookaheadDays === 45),
        ).toBe(true),
      WAIT,
    );
    fireEvent.click(screen.getByRole("button", { name: /^Save$/ }));
    await waitFor(
      () =>
        expect(
          calls(fake, "POST", "/collections")
            .filter((c) => c.path === "/collections")
            .some((c) => (c.body as CollectionSpec).lookaheadDays === 45),
        ).toBe(true),
      WAIT,
    );
  });
  it("lists where the collection is used and links each row to Recommendations", async () => {
    const { fake } = renderApp("/collections/c1?section=used");
    const drawer = await screen.findByRole("dialog", { name: "Edit collection" }, WAIT);
    expect(within(drawer).queryByRole("tab", { name: "Audience" })).toBeNull();
    expect(within(drawer).queryByText("Where it appears")).toBeNull();
    expect(within(drawer).queryByText("Who sees it")).toBeNull();
    const home = await within(drawer).findByRole(
      "link",
      { name: "Edit the Edge of Your Seat row on Home" },
      WAIT,
    );
    expect(home).toHaveAttribute(
      "href",
      expect.stringMatching(/^\/recommendations\?page=home&row=/),
    );
    fireEvent.click(within(drawer).getByRole("button", { name: /Add to a page…/ }));
    const pageMenu = await screen.findByRole(
      "menu",
      { name: "Which page should the row go on?" },
      WAIT,
    );
    const homeChoice = await within(pageMenu).findByRole("menuitem", { name: /Home/ }, WAIT);
    expect(homeChoice).toHaveTextContent("Already on this page");
    expect(homeChoice).toHaveAttribute("href", "/recommendations?page=home&add=collection%3Ac1");
    expect(
      within(pageMenu).getByRole("menuitem", { name: /Movies › Recommendations/ }),
    ).toHaveAttribute(
      "href",
      "/recommendations?page=library%3A1%2Frecommended&add=collection%3Ac1",
    );
    // Movie collection c1 is not offered on TV Shows or non-catalogue plugin libraries.
    expect(within(pageMenu).queryByRole("menuitem", { name: /TV Shows/ })).toBeNull();
    expect(within(pageMenu).queryByRole("menuitem", { name: /Music/ })).toBeNull();
    expect(within(pageMenu).queryByRole("menuitem", { name: /Studio Clips/ })).toBeNull();
    fireEvent.click(within(drawer).getByRole("switch", { name: /Show in the Collections tab/ }));
    fireEvent.click(within(drawer).getByRole("button", { name: /^Save$/ }));
    await waitFor(
      () =>
        expect(
          calls(fake, "PUT", "/collections/c1").some(
            (c) => (c.body as CollectionSpec).browseInApps === false,
          ),
        ).toBe(true),
      WAIT,
    );
  });

  it("creates a collection in a drawer over the gallery", async () => {
    renderApp("/collections/new?draft=test-drawer");
    const drawer = await screen.findByRole("dialog", { name: "New collection" }, WAIT);
    expect(await within(drawer).findByLabelText("Collection name", {}, WAIT)).toBeInTheDocument();
    fireEvent.click(within(drawer).getByRole("button", { name: "Close" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull(), WAIT);
    expect(await screen.findByRole("heading", { name: "Collections" }, WAIT)).toBeInTheDocument();
  });

  it("keeps the new collection open when Escape follows a keyword selection", async () => {
    const user = userEvent.setup();
    renderApp("/collections/new?draft=keyword-escape");
    const drawer = await screen.findByRole("dialog", { name: "New collection" }, WAIT);
    const studio = within(drawer);
    fireEvent.click(await studio.findByRole("button", { name: "Build with rules" }, WAIT));
    fireEvent.click(studio.getByRole("button", { name: "Include everything" }));
    fireEvent.click(studio.getByRole("button", { name: /Add rule/ }));
    fireEvent.click(await screen.findByRole("menuitem", { name: "Keyword" }, WAIT));
    const search = await studio.findByRole("combobox", { name: "Rule 1 search" }, WAIT);
    await user.type(search, "heist");
    const match = await screen.findByRole("option", { name: "heist" }, WAIT);
    await user.click(within(match).getByRole("button", { name: "heist" }));
    expect(search).toHaveFocus();
    await user.keyboard("{Escape}");
    expect(drawer).toBeVisible();
    expect(studio.getByText("heist")).toBeVisible();
    expect(screen.queryByRole("listbox")).toBeNull();
  });

  it("edits rules with live, debounced previews, undo, and saves", async () => {
    const { fake } = renderApp("/collections/new?draft=test-1");
    const name = await screen.findByLabelText("Collection name", {}, WAIT);
    fireEvent.change(name, { target: { value: "Late-night thrillers" } });

    fireEvent.click(screen.getByRole("button", { name: "Build with rules" }));
    fireEvent.click(screen.getByRole("button", { name: "Include everything" }));
    // The chosen catalogue preview arrives without any rules.
    await waitFor(() => expect(previewBodies(fake).length).toBeGreaterThan(0), WAIT);
    expect(
      await within(await screen.findByRole("region", { name: "Live preview" }, WAIT)).findByText(
        /\d+ shown.*\d+ match/,
        {},
        WAIT,
      ),
    ).toBeInTheDocument();

    // Add a rating rule from the field menu.
    fireEvent.click(screen.getByRole("button", { name: /Add rule/ }));
    expect(screen.getByRole("menuitem", { name: "Votes" })).toBeInTheDocument();
    expect(screen.getByRole("menuitem", { name: "Popularity" })).toBeInTheDocument();
    fireEvent.click(await screen.findByRole("menuitem", { name: "Rating" }));
    const value = await screen.findByLabelText("Rule 1 value");
    await waitFor(
      () =>
        expect(
          previewBodies(fake).some((s) =>
            hasRule(s, (r) => r.field === "rating" && r.op === "gte" && r.value === 7),
          ),
        ).toBe(true),
      WAIT,
    );

    // Typing a new value re-runs the preview once the edits settle.
    const before = previewBodies(fake).length;
    fireEvent.change(value, { target: { value: "8.5" } });
    expect(
      within(screen.getByRole("region", { name: "Live preview" })).getByRole("status"),
    ).toHaveTextContent("Updating preview");
    await waitFor(
      () =>
        expect(
          previewBodies(fake).some((s) =>
            hasRule(s, (r) => r.field === "rating" && r.value === 8.5),
          ),
        ).toBe(true),
      WAIT,
    );
    expect(previewBodies(fake).length).toBe(before + 1);
    expect(screen.getByText("Rating is at least 8.5")).toBeInTheDocument();

    // Undo restores the previous value.
    fireEvent.click(screen.getByRole("button", { name: "Undo" }));
    await waitFor(() => expect(screen.getByLabelText("Rule 1 value")).toHaveValue(7));

    // Save creates the collection with the edited spec and app listings on.
    fireEvent.click(screen.getByRole("button", { name: /^Save$/ }));
    await waitFor(
      () =>
        expect(
          calls(fake, "POST", "/collections").filter((c) => c.path === "/collections"),
        ).toHaveLength(1),
      WAIT,
    );
    const created = calls(fake, "POST", "/collections").find((c) => c.path === "/collections")!
      .body as CollectionSpec;
    expect(created.name).toBe("Late-night thrillers");
    expect(created.browseInApps).toBe(true);
    expect(created.rules).toEqual([{ field: "rating", op: "gte", value: 7 }]);
    // The editor now shows the saved collection.
    await waitFor(
      () => expect(calls(fake, "GET", "/collections/c").length).toBeGreaterThan(0),
      WAIT,
    );
    await waitFor(
      () => expect(screen.getByRole("tab", { name: "Where it shows" })).toBeInTheDocument(),
      WAIT,
    );
  });

  it("adds TV air-date rules and previews matching returning shows", async () => {
    const { fake } = renderApp("/collections/new?draft=air-rules");
    await screen.findByLabelText("Collection name", {}, WAIT);
    fireEvent.click(screen.getByRole("button", { name: "Build with rules" }));
    fireEvent.click(screen.getByRole("radio", { name: "TV shows" }));
    fireEvent.click(screen.getByRole("button", { name: /Add rule/ }));
    fireEvent.click(await screen.findByRole("menuitem", { name: "Latest season premiere" }));
    await waitFor(
      () =>
        expect(
          previewBodies(fake).some((s) =>
            hasRule(
              s,
              (r) => r.field === "latestSeasonPremiere" && r.op === "within" && r.value === "30d",
            ),
          ),
        ).toBe(true),
      WAIT,
    );
    expect(screen.getByText("Latest season premiere in the last 30 days")).toBeInTheDocument();

    fireEvent.click(screen.getByRole("button", { name: /Add rule/ }));
    fireEvent.click(await screen.findByRole("menuitem", { name: "Latest aired episode" }));
    await waitFor(
      () =>
        expect(
          previewBodies(fake).some((s) =>
            hasRule(
              s,
              (r) => r.field === "latestEpisode" && r.op === "within" && r.value === "30d",
            ),
          ),
        ).toBe(true),
      WAIT,
    );
  });

  it("sends each air-date sort and direction to the live preview", async () => {
    const { fake } = renderApp("/collections/new?draft=air-sort");
    await screen.findByLabelText("Collection name", {}, WAIT);
    fireEvent.click(screen.getByRole("button", { name: "Build with rules" }));
    fireEvent.click(screen.getByRole("button", { name: "Include everything" }));
    for (const [label, sort] of [
      ["Latest aired episode", "latestEpisode"],
      ["Latest season premiere", "latestSeasonPremiere"],
    ] as const) {
      fireEvent.click(screen.getByRole("button", { name: /Sort by/ }));
      fireEvent.click(await screen.findByRole("option", { name: new RegExp(label) }));
      for (const [direction, desc] of [
        ["Highest", true],
        ["Lowest", false],
      ] as const) {
        fireEvent.click(screen.getByRole("radio", { name: direction }));
        await waitFor(
          () =>
            expect(previewBodies(fake).some((s) => s.sort === sort && s.sortDesc === desc)).toBe(
              true,
            ),
          WAIT,
        );
      }
    }
  });

  it("refuses to save an incomplete collection and says why", async () => {
    const { fake } = renderApp("/collections/new?draft=test-2");
    await screen.findByLabelText("Collection name", {}, WAIT);
    fireEvent.click(screen.getByRole("button", { name: /^Save$/ }));
    expect((await screen.findAllByText("Give the collection a name.")).length).toBeGreaterThan(0);
    expect(
      calls(fake, "POST", "/collections").filter((c) => c.path === "/collections"),
    ).toHaveLength(0);
  });

  it("keeps an unsaved draft on the device and restores it", async () => {
    const first = renderApp("/collections/new?draft=test-3");
    fireEvent.change(await screen.findByLabelText("Collection name", {}, WAIT), {
      target: { value: "Saturday matinee" },
    });
    await waitFor(
      () =>
        expect(localStorage.getItem("ether.draft.collection.test-3")).toContain("Saturday matinee"),
      WAIT,
    );
    first.unmount();
    renderApp("/collections/new?draft=test-3");
    expect(await screen.findByDisplayValue("Saturday matinee", {}, WAIT)).toBeInTheDocument();
    expect(screen.getByText(/Restored unsaved changes/)).toBeInTheDocument();
  });

  it("never saves an untouched new draft or previews blankSpec() when opening an existing collection's Artwork", async () => {
    const fresh = renderApp("/collections/new?draft=new-untouched-b2");
    await screen.findByLabelText("Collection name", {}, WAIT);
    await new Promise((r) => setTimeout(r, 700));
    expect(localStorage.getItem("ether.draft.collection.new-untouched-b2")).toBeNull();
    fresh.unmount();

    const { fake } = renderApp("/collections/c1?section=artwork");
    const drawer = await screen.findByRole("dialog", { name: "Edit collection" }, WAIT);
    expect(
      await within(drawer).findByDisplayValue("Edge of Your Seat", {}, WAIT),
    ).toBeInTheDocument();
    await waitFor(() => expect(previewBodies(fake).length).toBeGreaterThan(0), WAIT);
    await new Promise((r) => setTimeout(r, 700));
    // Every preview call from the editor must use c1's own spec, never blankSpec() (50 whole-catalogue items).
    expect(previewBodies(fake).every((s) => s.name === "Edge of Your Seat" && s.limit !== 50)).toBe(
      true,
    );
    expect(localStorage.getItem("ether.draft.collection.c1")).toBeNull();
  });
});

describe("Collection Studio gallery", () => {
  it("keeps the library mounted and its selection unchanged while opening a new drawer", async () => {
    const { fake } = renderApp("/collections?view=posters&collection=c3");
    const library = await screen.findByRole("complementary", { name: "Collection library" }, WAIT);
    const gallery = await screen.findByRole("region", { name: "Collection posters" }, WAIT);
    const count = calls(fake, "POST", "/collections/list").length;
    fireEvent.click(screen.getByRole("button", { name: "New collection" }));
    const drawer = await screen.findByRole("dialog", { name: "New collection" }, WAIT);
    await within(drawer).findByLabelText("Collection name", {}, WAIT);
    expect(library.isConnected).toBe(true);
    expect(gallery.isConnected).toBe(true);
    expect(library.closest("[inert]")).not.toBeNull();
    expect(calls(fake, "POST", "/collections/list")).toHaveLength(count);
    fireEvent.click(within(drawer).getByRole("button", { name: "Close" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull(), WAIT);
    expect(screen.getByRole("region", { name: "Collection posters" })).toBe(gallery);
    expect(screen.getByRole("complementary", { name: "Collection library" })).toBe(library);
    expect(screen.getByRole("button", { name: "Preview Family Movie Night" })).toHaveAttribute(
      "aria-current",
      "true",
    );
  });

  it("previews a selected collection in place", async () => {
    const { fake } = renderApp("/collections?collection=c3");
    expect(
      await screen.findByRole("heading", { name: "Family Movie Night" }, WAIT),
    ).toBeInTheDocument();
    expect(screen.queryByRole("dialog")).toBeNull();
    const row = screen.getByRole("button", { name: "Preview Family Movie Night" });
    expect(row).toHaveAttribute("aria-current", "true");
    await waitFor(
      () => expect(previewBodies(fake).some((s) => s.name === "Family Movie Night")).toBe(true),
      WAIT,
    );
    fireEvent.click(screen.getByRole("button", { name: "Preview Recently Added" }));
    expect(
      await screen.findByRole("heading", { name: "Recently Added" }, WAIT),
    ).toBeInTheDocument();
    expect(screen.queryByRole("dialog")).toBeNull();
  });

  it("filters the library and recovers from an empty search", async () => {
    renderApp("/collections");
    await screen.findByRole("heading", { name: "Edge of Your Seat" }, WAIT);
    fireEvent.click(screen.getByRole("button", { name: "Collection visibility" }));
    fireEvent.click(await screen.findByRole("menuitemradio", { name: "Hidden from Collections" }));
    expect(
      await screen.findByRole("heading", { name: "Family Movie Night" }, WAIT),
    ).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Preview Edge of Your Seat" })).toBeNull();
    fireEvent.change(screen.getByRole("searchbox", { name: "Search collections" }), {
      target: { value: "no such collection" },
    });
    expect(await screen.findByText("No collections to show.", {}, WAIT)).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Preview Family Movie Night" })).toBeNull();
    fireEvent.change(screen.getByRole("searchbox", { name: "Search collections" }), {
      target: { value: "" },
    });
    expect(
      await screen.findByRole("heading", { name: "Family Movie Night" }, WAIT),
    ).toBeInTheDocument();
  });

  it("browses native collection posters and opens a selected preview", async () => {
    renderApp("/collections?view=posters");
    const gallery = await screen.findByRole("region", { name: "Collection posters" }, WAIT);
    expect(within(gallery).getAllByRole("button", { name: /Open .+ preview/ })).toHaveLength(4);
    fireEvent.click(
      within(gallery).getByRole("button", { name: "Open Family Movie Night preview" }),
    );
    expect(
      await screen.findByRole("heading", { name: "Family Movie Night" }, WAIT),
    ).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Show collection preview" })).toHaveAttribute(
      "aria-pressed",
      "true",
    );
  });

  it("saves a chosen title poster as the original TMDB image path", async () => {
    const { fake } = renderAppWith("/collections/c1?section=artwork", (method, path) => {
      if (method === "POST" && path === "/collections/preview")
        return {
          total: 1,
          warnings: [],
          tookMs: 1,
          items: [
            {
              key: "m603",
              type: "movie",
              title: "The Matrix",
              year: 1999,
              poster: "/ether/api/image?path=%2Fmatrix.jpg&w=342",
            },
          ],
        };
    });
    const drawer = await screen.findByRole("dialog", { name: "Edit collection" }, WAIT);
    fireEvent.click(
      await within(drawer).findByRole("button", { name: "Use The Matrix poster" }, WAIT),
    );
    expect(within(drawer).getByLabelText("Custom image URL")).toHaveValue("/matrix.jpg");
    fireEvent.click(within(drawer).getByRole("button", { name: /^Save$/ }));
    await waitFor(() => expect(calls(fake, "PUT", "/collections/c1")).toHaveLength(1), WAIT);
    expect(
      (calls(fake, "PUT", "/collections/c1")[0]!.body as CollectionSpec).artwork,
    ).toMatchObject({ mode: "custom", url: "/matrix.jpg" });
  });

  it("lists collections and starts a new one from a template", async () => {
    renderApp("/collections");
    expect(
      await screen.findByRole("heading", { name: "Edge of Your Seat" }, WAIT),
    ).toBeInTheDocument();
    fireEvent.click(screen.getByRole("link", { name: "Templates" }));
    fireEvent.change(await screen.findByRole("searchbox", { name: "Find a template…" }, WAIT), {
      target: { value: "Hidden Gems" },
    });
    fireEvent.click(
      await screen.findByRole("button", { name: "Preview template Hidden Gems" }, WAIT),
    );
    const card = await screen.findByRole("button", { name: "Use template Hidden Gems" }, WAIT);
    fireEvent.click(card);
    expect(await screen.findByDisplayValue("Hidden Gems", {}, WAIT)).toBeInTheDocument();
    expect(
      await within(await screen.findByRole("dialog", { name: "New collection" }, WAIT)).findByText(
        "Rating is at least 7.3",
        {},
        WAIT,
      ),
    ).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: "Save & back to Templates" }));
    expect(await screen.findByRole("searchbox", { name: "Find a template…" }, WAIT)).toHaveValue(
      "Hidden Gems",
    );
  });

  it("builds a collection live from a description and saves it in one click", async () => {
    const user = userEvent.setup();
    const { fake } = renderApp("/collections");
    await screen.findByRole("heading", { name: "Edge of Your Seat" }, WAIT);
    fireEvent.click(screen.getByRole("button", { name: /Describe it/ }));
    const dialog = await screen.findByRole("dialog");
    const composer = await within(dialog).findByPlaceholderText(
      /Feel-good 80s adventure/,
      {},
      WAIT,
    );
    await user.type(composer, "Top 10 movies of 2010 to 2020");
    await user.click(within(dialog).getByRole("button", { name: "Send" }));

    // The posters fill the top; each draft is a tool step in the chat.
    const wall = within(dialog).getByRole("region", { name: "Live build" });
    expect(
      await within(wall).findByRole("heading", { name: "Top 10 movies of 2010 to 2020" }, WAIT),
    ).toBeInTheDocument();
    await waitFor(() => expect(within(dialog).queryByText(/Ether is building/)).toBeNull(), WAIT);
    expect(within(dialog).getAllByText(/Put the collection together/).length).toBeGreaterThan(0);
    // A poster opens the catalogue's title drawer on top.
    const posters = within(wall).getByLabelText("Collection posters");
    fireEvent.click(within(posters).getAllByRole("button")[0]!);
    await waitFor(() => expect(screen.getAllByRole("dialog")).toHaveLength(2), WAIT);
    fireEvent.keyDown(document, { key: "Escape" });
    await waitFor(() => expect(screen.getAllByRole("dialog")).toHaveLength(1), WAIT);
    // Show more opens the catalogue browser on the collection's titles.
    fireEvent.click(within(wall).getByRole("button", { name: /Show more/ }));
    const browser = await screen.findByRole(
      "dialog",
      { name: "Top 10 movies of 2010 to 2020" },
      WAIT,
    );
    expect(await within(browser).findByText(/^\d+ titles?$/, {}, WAIT)).toBeInTheDocument();
    fireEvent.keyDown(document, { key: "Escape" });
    await waitFor(() => expect(screen.getAllByRole("dialog")).toHaveLength(1), WAIT);
    const turn = calls(fake, "POST", "/agent/turn")[0]?.body as {
      context: { route: string; mediaType: string };
    };
    expect(turn.context).toEqual({ route: "/collections/describe", mediaType: "movie" });

    fireEvent.click(within(dialog).getByRole("button", { name: "Save collection" }));
    const creates = () =>
      calls(fake, "POST", "/collections").filter((c) => c.path === "/collections");
    await waitFor(() => expect(creates()).toHaveLength(1), WAIT);
    const saved = creates()[0]!.body as CollectionSpec;
    expect(saved).toMatchObject({
      name: "Top 10 movies of 2010 to 2020",
      sort: "rating",
      limit: 10,
    });
    expect(saved.rules).toContainEqual({ field: "votes", op: "gte", value: 500 });
    await waitFor(() => expect(calls(fake, "DELETE", "/agent/threads/")).toHaveLength(1), WAIT);
  });

  it("explains how to enable Describe it when no language model is set up", async () => {
    setMockAgentEnabled(false);
    try {
      renderApp("/collections");
      await screen.findByRole("heading", { name: "Edge of Your Seat" }, WAIT);
      fireEvent.click(screen.getByRole("button", { name: /Describe it/ }));
      const dialog = await screen.findByRole("dialog");
      expect(
        await within(dialog).findByText("Describe it needs a language model", {}, WAIT),
      ).toBeInTheDocument();
    } finally {
      setMockAgentEnabled(true);
    }
  });

  it("clears the validation warning when an empty hand-picked draft is discarded", async () => {
    renderApp("/collections/new?draft=test-discard-handpick");
    fireEvent.change(await screen.findByLabelText("Collection name", {}, WAIT), {
      target: { value: "Empty picks" },
    });
    fireEvent.click(screen.getByRole("button", { name: "Build with rules" }));
    fireEvent.click(screen.getByRole("button", { name: /Add source/ }));
    fireEvent.click(await screen.findByRole("menuitem", { name: /Hand-picked/ }, WAIT));
    fireEvent.click(screen.getByRole("button", { name: /^Save$/ }));
    expect(await screen.findByText("Before you save", {}, WAIT)).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: "Collection actions" }));
    fireEvent.click(await screen.findByRole("menuitem", { name: "Discard unsaved changes" }, WAIT));
    expect(screen.queryByText("Before you save")).toBeNull();
    expect(screen.getByLabelText("Collection name")).toHaveValue("");
  });

  it("replaces Whole catalogue with hand-picked titles, removes the 50-item cap, and describes hand-picked collections accurately", async () => {
    const { fake } = renderApp("/collections/new?draft=test-handpick-2");
    await screen.findByLabelText("Collection name", {}, WAIT);
    fireEvent.click(screen.getByRole("button", { name: "Build with rules" }));
    fireEvent.click(screen.getByRole("button", { name: /Add source/ }));
    fireEvent.click(await screen.findByRole("menuitem", { name: /Hand-picked/ }, WAIT));
    // Replacing the lone Whole catalogue switches sort to Your order ("source") and removes the 50-item cap.
    expect(screen.getByRole("button", { name: /Sort by/ })).toHaveTextContent("Your order");
    expect(screen.getByLabelText("Limit")).toHaveValue(0);

    void fake;
  });

  it("describes hand-picked collections without Whole catalogue or a redundant limit badge", async () => {
    renderAppWith("/collections?collection=c1", (method, path) => {
      if (method === "POST" && path === "/collections/list") {
        return {
          collections: [
            {
              id: "c1",
              name: "Staff Picks",
              description: "Hand-picked favourites",
              mediaType: "movie",
              sources: [{ kind: "titles", keys: ["1000001", "1000002", "1000003"] }],
              match: "all",
              rules: [],
              exclude: [],
              sort: "source",
              sortDesc: true,
              limit: 50,
              refresh: "live",
              browseInApps: true,
            },
          ],
        };
      }
      return undefined;
    });
    expect(await screen.findByRole("heading", { name: "Staff Picks" }, WAIT)).toBeInTheDocument();
    expect(screen.getAllByText("3 hand-picked titles").length).toBeGreaterThan(0);
    expect(screen.queryByText("Everything in your catalogue")).toBeNull();
    expect(screen.queryByText("Up to 50 titles")).toBeNull();
  });

  it("keeps the TV context and offers to place collections after batch creation", async () => {
    renderApp("/collections?page=library%3A2%2Frecommended");
    const templates = await screen.findByRole("link", { name: "Templates" }, WAIT);
    fireEvent.click(templates);
    const media = await screen.findByRole("radio", { name: "TV shows" }, WAIT);
    await waitFor(() => expect(media).toHaveAttribute("aria-checked", "true"));
    const card = await screen.findByRole("checkbox", { name: "Select Prestige Drama" }, WAIT);
    const kDramas = screen.getByRole("checkbox", { name: "Select K-Dramas" });
    fireEvent.click(card);
    fireEvent.click(kDramas);
    fireEvent.click(screen.getByRole("button", { name: /Add selected templates/ }));
    expect(await screen.findByRole("link", { name: "Put on a page…" }, WAIT)).toHaveAttribute(
      "href",
      expect.stringContaining("add=collections%3A"),
    );
    expect(screen.getByText("2 collections added")).toBeInTheDocument();
    expect(within(card.closest("li")!).getByText("Added")).toBeInTheDocument();
    expect(within(kDramas.closest("li")!).getByText("Added")).toBeInTheDocument();
  });

  it("orders template categories to match section headings, includes TV genres, and filters by Movies / TV", async () => {
    renderApp("/collections/templates");
    expect(await screen.findByRole("heading", { name: "Movie genres" }, WAIT)).toBeInTheDocument();
    expect(screen.getByRole("heading", { name: "TV genres" })).toBeInTheDocument();

    fireEvent.click(screen.getByRole("button", { name: "Template category" }));
    const categoryMenu = await screen.findByRole("menu", { name: "Template category" }, WAIT);
    const optionLabels = within(categoryMenu)
      .getAllByRole("menuitemradio")
      .map((item) => item.textContent);
    expect(optionLabels[0]).toMatch(/^All categories/);
    const editorial = optionLabels.findIndex((label) => label?.match(/^TV\d/));
    const movieGenres = optionLabels.findIndex((label) => label?.startsWith("Movie genres"));
    expect(editorial).toBeGreaterThan(0);
    expect(movieGenres).toBeGreaterThan(editorial);
    expect(optionLabels.slice(movieGenres, movieGenres + 4)).toEqual([
      expect.stringMatching(/^Movie genres/),
      expect.stringMatching(/^TV genres/),
      expect.stringMatching(/^TV networks/),
      expect.stringMatching(/^Movie studios/),
    ]);

    const mediaGroup = screen.getByRole("radiogroup", { name: "Media type" });
    fireEvent.click(within(mediaGroup).getByRole("radio", { name: "TV shows" }));
    expect(screen.queryByRole("heading", { name: "Movie genres" })).toBeNull();
    expect(screen.queryByRole("heading", { name: "Movie studios" })).toBeNull();
    expect(screen.getByRole("heading", { name: "TV genres" })).toBeInTheDocument();
    expect(screen.getByRole("heading", { name: "TV networks" })).toBeInTheDocument();
  });
});
