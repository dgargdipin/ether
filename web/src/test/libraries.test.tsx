import { fireEvent, render, screen, within } from "@testing-library/react";
import { describe, expect, it, vi } from "vitest";
import type { CollectionSpec } from "../lib/contract";
import { CatalogueResults } from "../pages/libraries/browser/CatalogueResults";
import {
  TitleEpisodeOrder,
  episodeOrderReason,
} from "../pages/libraries/browser/TitleEpisodeOrder";
import { calls, renderApp, settleUi } from "./harness";
import { renderAppWith } from "./routes";

describe("Libraries workspace", () => {
  it("lists libraries without global settings or separate plugin buttons", async () => {
    renderApp("/libraries");
    expect(
      await screen.findByRole("heading", { name: "Libraries", level: 1 }, { timeout: 15000 }),
    ).toBeInTheDocument();
    expect(await screen.findByText("Books")).toBeInTheDocument();
    expect(screen.getAllByText("Movies").length).toBeGreaterThan(0);
    const moviesCard = screen.getByRole("region", { name: "Movies" });
    expect(within(moviesCard).getByText(/In apps: Vela, Plex/)).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: /Library settings/i })).not.toBeInTheDocument();
    expect(screen.queryByRole("button", { name: /From a plugin/i })).not.toBeInTheDocument();
    expect(screen.queryByText(/Titles from:/)).not.toBeInTheDocument();
  });

  it("publishes a library to its named adapter and saves adapter visibility", async () => {
    const { fake } = renderApp("/libraries");
    const card = await screen.findByRole("region", { name: "Music" });
    expect(
      within(card).getByText(/In apps: Vela, Plex, Jellyfin & Emby, Subsonic/),
    ).toBeInTheDocument();

    fireEvent.click(within(card).getByRole("link", { name: "Music" }));
    fireEvent.click(await screen.findByRole("tab", { name: "Settings" }));
    const toggle = await screen.findByRole("switch", { name: "Show in Subsonic" });
    expect(toggle).toBeChecked();
    fireEvent.click(toggle);
    expect(screen.getByText("In apps: Vela, Plex, Jellyfin & Emby")).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: "Save changes" }));
    await settleUi(() => {
      expect(calls(fake, "PATCH", "/libraries/9").at(-1)?.body).toMatchObject({
        presentApps: { adapters: { "plugin:ether.music:subsonic": false } },
      });
      expect(screen.getByRole("switch", { name: "Show in Subsonic" })).not.toBeChecked();
    });
  });

  it("explains disabled plugin libraries with a link to Plugins and keeps card actions in the menu", async () => {
    const { fake } = renderApp("/libraries", {}, (server) => {
      const base = server.fetch;
      server.fetch = async (input, init) => {
        const res = await base(input, init);
        const url = new URL(String(input), "http://localhost");
        if (url.pathname !== "/ether/api/libraries/list" || init?.method !== "POST") {
          return res;
        }
        const body = await res.json();
        body.libraries = body.libraries.map((lib: { id: number; source: string }) =>
          lib.source === "plugin"
            ? { ...lib, sync: { lastError: "plugins: plugin is disabled" } }
            : lib,
        );
        return new Response(JSON.stringify(body), {
          status: 200,
          headers: { "Content-Type": "application/json" },
        });
      };
    });

    const booksCard = await screen.findByRole("region", { name: "Books" }, { timeout: 15000 });
    expect(within(booksCard).getByText("Plugin off")).toBeInTheDocument();
    const alert = within(booksCard).getByRole("alert");
    expect(alert).toHaveTextContent("Its plugin is turned off. Turn it on in Plugins.");
    expect(within(alert).getByRole("link", { name: "Plugins" })).toHaveAttribute(
      "href",
      "/plugins/installed",
    );

    const moviesCard = screen.getByRole("region", { name: "Movies" });
    fireEvent.click(within(moviesCard).getByRole("button", { name: "More actions for Movies" }));
    fireEvent.click(await screen.findByRole("menuitem", { name: "Move right" }));
    await settleUi(() => {
      expect(calls(fake, "PATCH", "/libraries/").length).toBeGreaterThan(0);
    });
  });

  it("renders aligned list-view headers and placeholders and reveals grid selection on demand", () => {
    const sampleItems = [
      {
        key: "1",
        title: "Sparse Entry",
        type: "movie" as const,
        year: 2021,
      },
      {
        key: "2",
        title: "Full Entry",
        type: "movie" as const,
        year: 2024,
        rating: 8.2,
        runtimeMinutes: 118,
        genres: ["Drama", "Mystery"],
      },
    ];

    const { rerender } = render(
      <CatalogueResults
        items={sampleItems}
        list={true}
        queryKey="q1"
        page={1}
        hasMore={false}
        loading={false}
        onLoadMore={() => {}}
        onInspect={() => {}}
        onBulkWatchlist={async () => {}}
      />,
    );

    expect(screen.getByRole("columnheader", { name: "Title" })).toBeInTheDocument();
    expect(screen.getByRole("columnheader", { name: "Year" })).toBeInTheDocument();
    expect(screen.getByRole("columnheader", { name: "Rating" })).toBeInTheDocument();
    expect(screen.getByRole("columnheader", { name: "Runtime" })).toBeInTheDocument();
    expect(screen.getByRole("columnheader", { name: "Genres" })).toBeInTheDocument();
    // Missing rating, runtime, and genres on Sparse Entry render fixed "—" placeholders.
    expect(screen.getAllByText("—")).toHaveLength(3);
    expect(screen.getByText("118 min")).toBeInTheDocument();

    rerender(
      <CatalogueResults
        items={sampleItems}
        list={false}
        queryKey="q1"
        page={1}
        hasMore={false}
        loading={false}
        onLoadMore={() => {}}
        onInspect={() => {}}
        onBulkWatchlist={async () => {}}
      />,
    );

    const viewport = screen.getByLabelText("Catalog titles");
    expect(viewport).toHaveClass("is-grid");
    expect(viewport).not.toHaveClass("has-selection");
    fireEvent.click(screen.getByRole("checkbox", { name: "Select Sparse Entry" }));
    expect(viewport).toHaveClass("has-selection");
  });

  it("shows Browse, Rules, and Settings tabs on a TMDB library without Collections", async () => {
    renderApp("/libraries/1");
    const nav = await screen.findByRole(
      "tablist",
      { name: "Library sections" },
      { timeout: 15000 },
    );
    expect(within(nav).getByText("Browse")).toBeInTheDocument();
    expect(within(nav).getByText("Rules")).toBeInTheDocument();
    expect(within(nav).getByText("Settings")).toBeInTheDocument();
    expect(within(nav).queryByText("Collections")).not.toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Save view as library" })).not.toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Save as collection" })).not.toBeInTheDocument();
  });

  it("shows Save as collection only when a browse filter is active and prefills the collection drawer with the rules", async () => {
    const filters = encodeURIComponent(
      JSON.stringify({
        chips: [
          { field: "genre", op: "is", value: "Thriller" },
          { field: "rating", op: "min", value: "7.5" },
        ],
        mode: "and",
      }),
    );
    const { fake } = renderApp(`/libraries/1?filters=${filters}`);
    const saveAsCollection = await screen.findByRole(
      "button",
      { name: "Save as collection" },
      { timeout: 15000 },
    );
    expect(screen.queryByRole("button", { name: "Save view as library" })).not.toBeInTheDocument();
    fireEvent.click(saveAsCollection);

    const drawer = await screen.findByRole(
      "dialog",
      { name: "New collection" },
      { timeout: 15000 },
    );
    expect(await within(drawer).findByText("Genre is any of Thriller")).toBeInTheDocument();
    expect(within(drawer).getByText("Rating is at least 7.5")).toBeInTheDocument();

    fireEvent.change(within(drawer).getByLabelText("Collection name"), {
      target: { value: "Top Thrillers" },
    });
    fireEvent.click(screen.getByRole("button", { name: "Save changes" }));
    await settleUi(() => {
      const created = calls(fake, "POST", "/collections").find((c) => c.path === "/collections")
        ?.body as CollectionSpec | undefined;
      expect(created?.name).toBe("Top Thrillers");
      expect(created?.rules).toEqual([
        { field: "genre", op: "in", value: ["Thriller"] },
        { field: "rating", op: "gte", value: 7.5 },
      ]);
    });
  });

  it("omits the save action for a one-letter Library search", async () => {
    renderApp("/libraries/1?view=list&q=s");
    const search = await screen.findByRole("textbox", { name: "Find a title" }, { timeout: 15000 });
    expect(search).toHaveValue("s");
    expect(screen.queryByRole("button", { name: "Save as collection" })).not.toBeInTheDocument();
    expect(screen.queryByText(/can’t be saved as a collection/)).not.toBeInTheDocument();
  });

  it("adds selected browse titles to a hand-picked collection and shows a toast", async () => {
    const { fake } = renderApp("/libraries/1", {}, (server) => {
      server.state.collections.push({
        id: "handpicked-1",
        name: "My Watch Picks",
        description: "",
        mediaType: "movie",
        sources: [{ kind: "titles", keys: ["m-existing"] }],
        match: "all",
        rules: [],
        exclude: [],
        sort: "source",
        sortDesc: true,
        limit: 0,
        refresh: "live",
        artwork: { mode: "auto" },
        browseInApps: true,
      });
    });

    const checkboxes = await screen.findAllByRole(
      "checkbox",
      { name: /^Select / },
      { timeout: 15000 },
    );
    expect(checkboxes.length).toBeGreaterThan(1);
    const moreOptions = screen.getByRole("button", { name: "More options" });
    fireEvent.click(moreOptions);
    expect(screen.getByLabelText("Secondary sort")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Select loaded titles" })).toBeInTheDocument();
    fireEvent.click(moreOptions);
    fireEvent.click(checkboxes[0]!);
    fireEvent.click(checkboxes[1]!);

    fireEvent.click(screen.getByRole("button", { name: "2 selected" }));
    const selection = await screen.findByRole("menu", { name: "2 selected" });
    expect(
      within(selection).getByRole("menuitem", { name: "Add to Watchlist" }),
    ).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Add to Watchlist" })).toBeNull();
    fireEvent.click(within(selection).getByRole("menuitem", { name: "Add to collection" }));

    // The menu opens at once and lists collections once they load.
    const menu = await screen.findByRole("menu", { name: "Add to collection" });
    expect(
      await within(menu).findByRole("menuitem", { name: "My Watch Picks" }),
    ).toBeInTheDocument();
    expect(within(menu).getByRole("menuitem", { name: "New collection" })).toBeInTheDocument();
    expect(within(menu).queryByRole("menuitem", { name: "Edge of Your Seat" })).toBeNull();

    fireEvent.click(within(menu).getByRole("menuitem", { name: "My Watch Picks" }));
    await settleUi(() => {
      const put = calls(fake, "PUT", "/collections/handpicked-1").at(-1)?.body as
        CollectionSpec | undefined;
      expect(put?.sources).toEqual([
        {
          kind: "titles",
          keys: expect.arrayContaining(["m-existing"]),
        },
      ]);
      const keys = (put?.sources[0] as { kind: "titles"; keys: string[] }).keys;
      expect(keys.length).toBe(3);
    });
    expect(await screen.findByText("Added to My Watch Picks")).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "2 selected" })).not.toBeInTheDocument();

    const inspect = screen.getAllByRole("button", { name: /^Inspect / })[0]!;
    const title = inspect.getAttribute("aria-label")!.slice("Inspect ".length);
    fireEvent.click(inspect);
    const drawer = await screen.findByRole("dialog", { name: title });
    expect(screen.queryByRole("button", { name: "Add to Watchlist" })).not.toBeInTheDocument();
    fireEvent.click(within(drawer).getByRole("button", { name: "Metadata" }));
    expect(await screen.findByRole("button", { name: "Add to Watchlist" })).toBeVisible();
  });

  it("deletes the built-in Movies library like any other library", async () => {
    const confirm = vi.spyOn(window, "confirm").mockReturnValue(true);
    const { fake } = renderApp("/libraries/1/settings");
    await screen.findByText("Delete this library", {}, { timeout: 15000 });
    fireEvent.click(screen.getByRole("button", { name: "Delete" }));
    await settleUi(() => {
      expect(calls(fake, "DELETE", "/libraries/1")).toHaveLength(1);
    });
    expect(confirm).toHaveBeenCalledWith(expect.stringContaining("Delete the library"));
    confirm.mockRestore();
  });

  it("picks TMDB from the New library source drawer to create a library with rules", async () => {
    const { fake } = renderApp("/libraries");
    fireEvent.click(await screen.findByRole("button", { name: "New library" }, { timeout: 15000 }));
    expect(await screen.findByText("Where do titles come from?")).toBeInTheDocument();
    const movies = await screen.findByRole("button", {
      name: "TMDB Movies",
      description: "Every movie on TMDB",
    });
    expect(
      screen.getByRole("button", {
        name: "TMDB TV shows",
        description: "Every show on TMDB",
      }),
    ).toBeInTheDocument();
    expect(within(screen.getByRole("dialog")).queryByRole("checkbox")).not.toBeInTheDocument();
    fireEvent.click(movies);
    fireEvent.click(screen.getByRole("button", { name: "Continue" }));
    fireEvent.click(screen.getByRole("button", { name: /Add rules/ }));
    fireEvent.change(await screen.findByLabelText("Library name"), {
      target: { value: "Weekend films" },
    });
    fireEvent.click(screen.getByRole("button", { name: "Create library" }));
    await settleUi(() => {
      const post = calls(fake, "POST", "/libraries").at(-1);
      expect(post?.body).toMatchObject({ name: "Weekend films", sources: ["tmdb-movies"] });
      expect((post?.body as { present?: unknown }).present).toBeUndefined();
    });
    expect(
      await screen.findByRole("heading", { name: "Weekend films", level: 1 }, { timeout: 15000 }),
    ).toBeInTheDocument();
  });

  it.each([
    ["TV shows", "show"],
    ["Movies", "movie"],
  ])("creates an editable Anime library for %s", async (label, mediaType) => {
    const { fake } = renderApp("/libraries");
    fireEvent.click(await screen.findByRole("button", { name: "New library" }));
    fireEvent.click(await screen.findByRole("button", { name: "Anime" }));
    const types = await screen.findByRole("radiogroup", { name: "What goes in it" });
    fireEvent.click(within(types).getByRole("radio", { name: label }));
    fireEvent.change(screen.getByRole("textbox", { name: "Library name" }), {
      target: { value: "My anime" },
    });
    const create = screen.getByRole("button", { name: "Create library" });
    expect(create).toBeEnabled();
    fireEvent.click(create);
    await screen.findByRole("heading", { name: "My anime", level: 1 });
    expect(
      calls(fake, "POST", "/libraries").find((call) => call.path === "/libraries")?.body,
    ).toMatchObject({
      name: "My anime",
      mediaType,
      visibilityDefault: "hide",
      rules: [
        {
          action: "show",
          match: "all",
          mediaType,
          rules: [{ field: "keyword", op: "in", value: ["anime"] }],
        },
        {
          action: "show",
          match: "all",
          mediaType,
          rules: [
            { field: "language", op: "in", value: ["ja"] },
            { field: "genre", op: "in", value: ["Animation"] },
          ],
        },
      ],
    });
  });

  it("creates a Trakt library through the shared inline source editor", async () => {
    const { fake } = renderApp("/libraries");
    fireEvent.click(await screen.findByRole("button", { name: "New library" }, { timeout: 15000 }));
    const drawer = await screen.findByRole("dialog", { name: "New library" });
    expect(
      await within(drawer).findByRole("button", {
        name: "Manual titles",
        description: "Titles you add yourself",
      }),
    ).toBeInTheDocument();
    expect(
      within(drawer).getByRole("button", { name: "Radarr — Home server" }),
    ).toBeInTheDocument();
    fireEvent.click(within(drawer).getByRole("button", { name: "Trakt list" }));
    fireEvent.click(within(drawer).getByRole("button", { name: "Continue" }));
    fireEvent.click(within(drawer).getByRole("button", { name: /Everything from this source/ }));
    const url = "https://trakt.tv/users/demo/lists/weekend";
    fireEvent.change(await screen.findByRole("textbox", { name: "Trakt list URL" }), {
      target: { value: url },
    });
    fireEvent.change(screen.getByRole("textbox", { name: "Library name" }), {
      target: { value: "Weekend picks" },
    });
    fireEvent.click(screen.getByRole("button", { name: "Create library" }));
    await settleUi(() => {
      expect(calls(fake, "POST", "/libraries").at(-1)?.body).toMatchObject({
        name: "Weekend picks",
        mediaType: "movie",
        sources: [`list:movie:${JSON.stringify({ kind: "traktList", url })}`],
      });
    });
  });

  it("creates a library from a collection through the From a collection step", async () => {
    const { fake } = renderApp("/libraries", { envMetadataKeys: ["tmdb", "tvdb"] });
    await fake.fetch("/ether/api/collections", {
      method: "POST",
      body: JSON.stringify({
        name: "Family picks",
        mediaType: "mixed",
        contentScope: ["all"],
        sources: [{ kind: "catalog" }],
        rules: [],
        exclude: [],
        limit: 0,
      }),
    });
    fireEvent.click(await screen.findByRole("button", { name: "New library" }, { timeout: 15000 }));
    fireEvent.click(
      await screen.findByRole("button", {
        name: "From a collection",
        description: "Choose a collection",
      }),
    );

    expect(await screen.findByText("New library from a collection")).toBeInTheDocument();
    const mixed = await screen.findByRole("button", { name: /Family picks/ });
    fireEvent.click(mixed);
    const kindGroup = screen.getByRole("radiogroup", { name: "What goes in it" });
    expect(within(kindGroup).getByRole("radio", { name: "Movies" })).toBeInTheDocument();
    expect(within(kindGroup).getByRole("radio", { name: "TV shows" })).toBeInTheDocument();
    expect(within(kindGroup).getByRole("radio", { name: "Books" })).toBeInTheDocument();

    // Pick a movie-only collection; "What goes in it" narrows to the kind actually in it.
    const option = await screen.findByRole("button", { name: /Edge of Your Seat/ });
    fireEvent.click(option);
    await settleUi(() => expect(option.getAttribute("aria-current")).toBe("true"));
    expect(within(kindGroup).getByRole("radio", { name: "Movies" })).toBeInTheDocument();
    expect(within(kindGroup).queryByRole("radio", { name: "TV shows" })).not.toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: "Details from" }));
    expect(await screen.findByRole("option", { name: "TMDB" })).toBeInTheDocument();
    fireEvent.click(screen.getByRole("option", { name: "TheTVDB" }));
    const input = screen.getByLabelText("Library name") as HTMLInputElement;
    fireEvent.change(input, { target: { value: "List picks" } });
    await settleUi(() => expect(input.value).toBe("List picks"));
    const create = screen.getByRole("button", { name: "Create library" }) as HTMLButtonElement;

    await settleUi(() => expect(create.disabled).toBe(false));
    fireEvent.click(create);

    await settleUi(() => {
      const post = calls(fake, "POST", "/libraries").at(-1);
      expect(post?.body).toMatchObject({
        name: "List picks",
        mediaType: "movie",
        metadataSource: "tvdb",
      });
      expect(typeof (post?.body as { collectionId?: unknown }).collectionId).toBe("number");
    });
  });

  it("adds a Stremio add-on from its link in Plugins", async () => {
    renderApp("/libraries");
    fireEvent.click(await screen.findByRole("button", { name: "New library" }, { timeout: 15000 }));
    fireEvent.click(
      await screen.findByRole("link", {
        name: "Stremio add-on",
        description: "Open in Plugins",
      }),
    );
    await screen.findByRole("heading", { name: "Plugins" });
    const drawer = await screen.findByRole("dialog", { name: "Install from a link" });
    expect(within(drawer).getByRole("textbox", { name: "Plugin address" })).toBeInTheDocument();
    expect(within(drawer).getByText(/a Stremio link/)).toBeInTheDocument();
  });

  it("links missing Radarr and Sonarr sources to Integrations", async () => {
    renderAppWith("/libraries", (_method, path) => {
      if (path === "/libraries/catalogue-sources") return { sources: [] };
      return undefined;
    });
    fireEvent.click(await screen.findByRole("button", { name: "New library" }, { timeout: 15000 }));
    for (const app of ["Radarr", "Sonarr"]) {
      expect(
        await screen.findByRole("link", {
          name: app,
          description: "Connect in Integrations",
        }),
      ).toHaveAttribute("href", "/services/overview");
    }
  });

  it("browses a plugin library and re-matches from the item drawer", async () => {
    const { fake } = renderApp("/libraries/3");
    fireEvent.click(await screen.findByRole("button", { name: /Dune/ }, { timeout: 15000 }));
    expect(await screen.findByText("Matching")).toBeInTheDocument();
    expect(screen.getByText("Herbert")).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: "Match again" }));
    await settleUi(() => {
      expect(calls(fake, "POST", "/libraries/3/item/").length).toBeGreaterThan(0);
    });
  });

  it("shows plugin-only sections and declared kind in a plugin library's settings", async () => {
    const { fake } = renderApp("/libraries/3/settings", {}, (server) => {
      const base = server.fetch;
      server.fetch = async (input, init) => {
        const res = await base(input, init);
        const url = new URL(String(input), "http://localhost");
        if (url.pathname !== "/ether/api/libraries/3" || init?.method !== "POST") {
          return res;
        }
        const lib = await res.json();
        return new Response(
          JSON.stringify({
            ...lib,
            present: {},
            kind: {
              ...lib.kind,
              present: {
                mediaBrowser: { collectionType: "books", itemTypes: { book: "Book" } },
                silo: { type: "Book" },
              },
            },
            presentations: {
              ...lib.presentations,
              effective: {},
              available: {
                ...lib.presentations.available,
                mediaBrowser: { collectionType: "books", itemTypes: { book: "Book" } },
                silo: { type: "Book" },
              },
              apps: [
                {
                  app: "vela",
                  available: true,
                  enabled: false,
                  defaultOn: true,
                  source: "inferred",
                  hintValue: "movies",
                },
                {
                  app: "plex",
                  available: false,
                  enabled: false,
                  defaultOn: false,
                  source: "unavailable",
                  reason: "Plex does not have a book library type.",
                },
                {
                  app: "mediaBrowser",
                  available: true,
                  enabled: false,
                  defaultOn: true,
                  source: "plugin",
                  hintValue: "books",
                },
                {
                  app: "stremio",
                  available: false,
                  enabled: false,
                  defaultOn: false,
                  source: "unavailable",
                  reason: "Stremio only supports movies, shows, and channels.",
                },
                {
                  app: "xtream",
                  available: false,
                  enabled: false,
                  defaultOn: false,
                  source: "unavailable",
                  reason: "Xtream only supports movies, series, and live TV.",
                },
                {
                  app: "silo",
                  available: true,
                  enabled: false,
                  defaultOn: true,
                  source: "plugin",
                  hintValue: "Book",
                },
              ],
            },
          }),
          {
            status: 200,
            headers: { "Content-Type": "application/json" },
          },
        );
      };
    });
    expect(await screen.findByText("Basics", {}, { timeout: 15000 })).toBeInTheDocument();
    expect(screen.queryByText("Keeping it up to date")).not.toBeInTheDocument();
    expect(screen.queryByText("New releases")).not.toBeInTheDocument();
    expect(screen.queryByText("Source: TMDB")).not.toBeInTheDocument();

    expect(screen.getByText("Kind")).toBeInTheDocument();
    expect(screen.getByText("Books from Demo books")).toBeInTheDocument();
    expect(screen.getAllByText("Shown as a book library (from plugin)")).toHaveLength(2);
    expect(screen.getByText("Shown as a movie library (inferred)")).toBeInTheDocument();
    expect(screen.getByText("Plex does not have a book library type.")).toBeInTheDocument();
    expect(screen.getByRole("switch", { name: "Show in Plex" })).toBeDisabled();
    expect(screen.getByRole("switch", { name: "Only in its own app" })).toBeInTheDocument();

    fireEvent.click(screen.getByRole("switch", { name: "Show in Jellyfin & Emby" }));
    fireEvent.click(screen.getByRole("switch", { name: "Show in Vela" }));
    fireEvent.click(screen.getByRole("button", { name: "Save changes" }));
    await settleUi(() => {
      const patch = calls(fake, "PATCH", "/libraries/3").at(-1);
      expect(patch?.body).toMatchObject({
        presentApps: {
          vela: true,
          mediaBrowser: true,
        },
      });
    });
  });

  it("keeps app switches editable and explains when required setup blocks publication", async () => {
    renderApp("/libraries/3/settings", {}, (server) => {
      const base = server.fetch;
      server.fetch = async (input, init) => {
        const res = await base(input, init);
        if (
          new URL(String(input), "http://localhost").pathname !== "/ether/api/libraries/3/setup"
        ) {
          return res;
        }
        return Response.json({ ...(await res.json()), blockers: ["account"] });
      };
    });

    expect(
      await screen.findByText("This library stays hidden in apps until you finish plugin setup."),
    ).toBeInTheDocument();
    expect(screen.getByText("Waiting for plugin setup")).toBeInTheDocument();
    expect(screen.getByRole("link", { name: "Open plugin settings" })).toHaveAttribute(
      "href",
      "/plugins/installed?plugin=demo&tab=setup",
    );
    const vela = screen.getByRole("switch", { name: "Show in Vela" });
    fireEvent.click(vela);
    expect(vela).not.toBeChecked();
    expect(screen.getByText("Waiting for plugin setup")).toBeInTheDocument();
  });

  it("derives Show in apps hints from the library kind without per-app pickers", async () => {
    const { fake } = renderApp("/libraries/7/settings");
    await screen.findByText("Show in apps", {}, { timeout: 15000 });
    expect(screen.getByText("Kind")).toBeInTheDocument();
    expect(screen.getByText("TV shows")).toBeInTheDocument();

    const switches = screen
      .getAllByRole("switch")
      .map((el) => el.getAttribute("aria-label"))
      .filter((label): label is string => Boolean(label?.startsWith("Show in ")));
    expect(switches).toEqual([
      "Show in Vela",
      "Show in Plex",
      "Show in Jellyfin & Emby",
      "Show in Stremio",
      "Show in Xtream",
      "Show in Silo",
    ]);
    expect(screen.getAllByText("Shown as a show library with seasons")).toHaveLength(6);
    expect(screen.queryByRole("button", { name: /How .* shows it/ })).not.toBeInTheDocument();
    expect(screen.queryByRole("switch", { name: "Only in its own app" })).not.toBeInTheDocument();

    fireEvent.click(screen.getByRole("switch", { name: "Show in Vela" }));
    fireEvent.click(screen.getByRole("switch", { name: "Show in Plex" }));
    expect(screen.queryByRole("button", { name: /How .* shows it/ })).not.toBeInTheDocument();
    expect(screen.getByText("In apps: Vela, Plex")).toBeInTheDocument();

    fireEvent.click(screen.getByRole("button", { name: "Save changes" }));
    await settleUi(() => {
      const patch = calls(fake, "PATCH", "/libraries/7").at(-1);
      expect(patch?.body).toMatchObject({
        presentApps: { vela: true, plex: true },
      });
    });
  });

  it("shows Releases summary, applicable rules, and adds a library-locked rule in place", async () => {
    const { fake } = renderApp("/libraries/1/settings");
    const section = await screen.findByTestId("library-releases", {}, { timeout: 15000 });
    await settleUi(() => {
      expect(within(section).getByTestId("library-releases-home")).toHaveTextContent("1080p");
      expect(within(section).getByText("Living room Apple TV")).toBeInTheDocument();
    });
    expect(screen.queryByText("Quality profile")).not.toBeInTheDocument();

    fireEvent.click(within(section).getByRole("button", { name: "Add a rule for Movies" }));
    const dialog = await screen.findByRole("dialog", {}, { timeout: 15000 });
    expect(within(dialog).getByText("Only Movies")).toBeInTheDocument();

    fireEvent.click(within(dialog).getByRole("button", { name: "Profile" }));
    fireEvent.click(await screen.findByRole("option", { name: "4K" }, { timeout: 15000 }));
    fireEvent.click(within(dialog).getByRole("button", { name: "Save rule" }));

    await settleUi(() => {
      const put = calls(fake, "PUT", "/config/quality").at(-1);
      expect(put?.body).toMatchObject({
        rules: expect.arrayContaining([expect.objectContaining({ libraries: [1], profile: "4K" })]),
      });
      expect(within(section).getByTestId("library-releases-home")).toHaveTextContent("4K");
      expect(within(section).getByTestId("library-releases-home")).toHaveTextContent("Rule 2");
    });
  });

  it("hides Releases on a plugin library whose items aren't video (#884)", async () => {
    renderApp("/libraries/3/settings", {}, (fake) => {
      fake.state.config.quality.rules = [
        {
          id: "r_mobile_cap",
          devices: [{ group: "mobile", label: "Phones & tablets" }],
          profile: "",
          maxHeight: 1080,
        },
      ];
    });
    // The Books plugin library is not video: its settings load, without Releases.
    await screen.findByRole("heading", { name: "Basics" }, { timeout: 15000 });
    expect(screen.queryByTestId("library-releases")).not.toBeInTheDocument();
  });

  it("offers installed plugin metadata sources in Details from filtered by library kind and marks disabled ones unavailable", async () => {
    const installPlugin = async (fake: { fetch: typeof fetch }) => {
      await fake.fetch("/ether/api/plugins/install", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({
          url: "https://plugins.example.test/anidb/manifest.json",
          manifest: {
            id: "community.anidb",
            name: "AniDB",
            version: "1.0.0",
            ether: {
              protocol: 1,
              kind: "extension",
              summary: "Anime metadata source",
              capabilities: ["metadata"],
              contributes: {
                metadata: {
                  source: true,
                  types: ["show"],
                  episodeOrders: ["aired", "absolute"],
                },
              },
            },
          },
        }),
      });
    };

    // Movie library omits show-only plugin metadata source.
    const movieView = renderApp("/libraries/1/settings", {}, (fake) => {
      void installPlugin(fake);
    });
    const moviePicker = await screen.findByRole(
      "button",
      { name: "Details from" },
      { timeout: 15000 },
    );
    await settleUi(() => expect(moviePicker).not.toBeDisabled());
    fireEvent.click(moviePicker);
    expect(await screen.findByRole("option", { name: "TMDB" })).toBeInTheDocument();
    expect(screen.queryByRole("option", { name: "AniDB" })).not.toBeInTheDocument();
    movieView.unmount();

    // TV show library lists AniDB and saves plugin:community.anidb.
    const showView = renderApp("/libraries/2/settings", {}, (fake) => {
      void installPlugin(fake);
    });
    const showPicker = await screen.findByRole(
      "button",
      { name: "Details from" },
      { timeout: 15000 },
    );
    await settleUi(() => expect(showPicker).not.toBeDisabled());
    fireEvent.click(showPicker);
    const anidbOption = await screen.findByRole("option", { name: "AniDB" });
    fireEvent.click(anidbOption);
    fireEvent.click(screen.getByRole("button", { name: "Save changes" }));
    await settleUi(() => {
      const patch = calls(showView.fake, "PATCH", "/libraries/2").at(-1);
      expect(patch?.body).toMatchObject({ metadataSource: "plugin:community.anidb" });
      expect(patch?.body).not.toHaveProperty("sources");
      expect(patch?.body).not.toHaveProperty("folderPaths");
      expect(patch?.body).not.toHaveProperty("collectionId");
    });
    showView.unmount();

    // When the plugin is disabled, a library still pinned to it shows "{name} (unavailable)".
    renderApp("/libraries/2/settings", {}, (fake) => {
      void (async () => {
        await installPlugin(fake);
        await fake.fetch("/ether/api/libraries/2", {
          method: "PATCH",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify({ metadataSource: "plugin:community.anidb" }),
        });
        await fake.fetch("/ether/api/plugins/community.anidb/disable", { method: "POST" });
      })();
    });
    const disabledPicker = await screen.findByRole(
      "button",
      { name: "Details from" },
      { timeout: 15000 },
    );
    await settleUi(() => expect(disabledPicker).toHaveTextContent("AniDB (unavailable)"));
  });

  it("formats plugin metadata source names cleanly in episode order provenance and picker", async () => {
    const sources = [
      {
        id: "plugin:community.anidb",
        name: "AniDB",
        configured: true,
        enabled: true,
        keySource: "none" as const,
        movies: false,
        shows: true,
        mediaTypes: ["show"],
      },
    ];
    expect(
      episodeOrderReason(
        {
          effective: { source: "plugin:community.anidb", kind: "absolute" },
          override: { source: "plugin:community.anidb", kind: "absolute" },
          libraryDefault: { source: "plugin:community.anidb", kind: "aired" },
          libraryName: "Anime Shows",
        },
        sources,
      ),
    ).toBe("AniDB · Absolute, set for this show");

    const { fake } = renderApp("/libraries");
    await fake.fetch("/ether/api/plugins/install", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({
        url: "https://plugins.example.test/anidb/manifest.json",
        manifest: {
          id: "community.anidb",
          name: "AniDB",
          version: "1.0.0",
          ether: {
            protocol: 1,
            kind: "extension",
            summary: "Anime metadata source",
            capabilities: ["metadata"],
            contributes: {
              metadata: {
                source: true,
                types: ["show"],
                episodeOrders: ["aired", "absolute"],
              },
            },
          },
        },
      }),
    });
    render(
      <TitleEpisodeOrder
        titleKey="101"
        open
        onOpenChange={() => {}}
        onSaved={async () => {}}
        details={{
          effective: { source: "plugin:community.anidb", kind: "aired" },
          libraryDefault: { source: "plugin:community.anidb", kind: "aired" },
          libraryName: "Anime Shows",
          options: [
            { source: "plugin:community.anidb", kind: "aired" },
            { source: "plugin:community.anidb", kind: "absolute" },
          ],
        }}
      />,
    );
    expect(
      await screen.findAllByText("AniDB · Aired order, from the Anime Shows library"),
    ).not.toHaveLength(0);
  });

  it("offers an Xtream VOD IPTV provider in New library and shows inline matched/unmatched counts in Sources", async () => {
    const { fake } = renderApp("/libraries");
    fireEvent.click(await screen.findByRole("button", { name: "New library" }, { timeout: 15000 }));
    const iptvRow = await screen.findByRole("button", { name: "Demo Xtream panel" });
    fireEvent.click(iptvRow);
    fireEvent.click(screen.getByRole("button", { name: "Continue" }));
    fireEvent.click(screen.getByRole("button", { name: /Everything from this source/ }));
    const types = await screen.findByRole("radiogroup", { name: "What goes in it" });
    expect(within(types).getByRole("radio", { name: "Movies" })).toBeInTheDocument();
    expect(within(types).getByRole("radio", { name: "TV shows" })).toBeInTheDocument();
    const nameInput = screen.getByRole("textbox", { name: "Library name" }) as HTMLInputElement;
    expect(nameInput.value).toBe("Demo Xtream panel");
    fireEvent.change(nameInput, { target: { value: "IPTV Movies" } });
    fireEvent.click(screen.getByRole("button", { name: "Create library" }));
    await settleUi(() => {
      const post = calls(fake, "POST", "/libraries").at(-1);
      expect(post?.body).toMatchObject({
        name: "IPTV Movies",
        mediaType: "movie",
        sources: ["iptv:demo-xtream"],
      });
    });
    expect(
      await screen.findByRole("heading", { name: "IPTV Movies", level: 1 }, { timeout: 15000 }),
    ).toBeInTheDocument();
    fireEvent.click(await screen.findByRole("tab", { name: "Sources" }));
    const sourcesList = await screen.findByRole(
      "list",
      { name: "Library sources" },
      { timeout: 15000 },
    );
    expect(within(sourcesList).getByText("Demo Xtream panel")).toBeInTheDocument();
    expect(
      within(sourcesList).getByText(/102,383 titles · 48 unmatched entries/),
    ).toBeInTheDocument();
    fireEvent.click(within(sourcesList).getByRole("button", { name: "More actions" }));
    expect(await screen.findByRole("menuitem", { name: "Manage in IPTV" })).toBeInTheDocument();
    fireEvent.click(screen.getByRole("menuitem", { name: "Sync now" }));
    await settleUi(() => {
      expect(
        calls(fake, "POST", "/libraries/catalogue-sources/iptv%3Ademo-xtream/sync"),
      ).toHaveLength(1);
    });
  });
});
