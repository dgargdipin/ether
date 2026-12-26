import { fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { describe, expect, it, vi } from "vitest";
import { TitleSearch } from "../components/pickers";
import { renderAppWith } from "./routes";
import { calls } from "./harness";

const hiddenMovie = {
  key: "1000000000000501",
  title: "Quiet Harbor",
  type: "movie" as const,
  year: 2021,
  genres: ["Drama"],
  rating: 7.4,
};

const gatedMovie = {
  key: "1000000000000502",
  title: "Premiere Night",
  type: "movie" as const,
  year: 2026,
  genres: ["Thriller"],
  rating: 7.9,
};

describe("Catalog library explanations, overrides, and search affordances", () => {
  it("opens artwork on the exact movie and restores the metadata button focus", async () => {
    const { fake } = renderAppWith(`/libraries?title=${hiddenMovie.key}`, (_method, path) => {
      if (path === `/catalog/title/${hiddenMovie.key}`) return hiddenMovie;
      if (path === "/artwork/mediux/sets") return { sets: [] };
    });
    const inspector = await screen.findByRole("dialog", { name: hiddenMovie.title });
    const metadata = within(inspector).getByRole("button", { name: "Metadata" });
    fireEvent.click(metadata);
    fireEvent.click(await screen.findByRole("button", { name: "Change artwork…" }));
    const artwork = await screen.findByRole("dialog", { name: "Title artwork" });
    expect(
      await within(artwork).findByRole("tab", { name: "MediUX Sets", selected: true }),
    ).toBeVisible();
    expect(within(artwork).getByText(hiddenMovie.title)).toBeVisible();
    expect(within(artwork).queryByRole("button", { name: /^Change title/ })).toBeNull();
    await waitFor(() =>
      expect(calls(fake, "GET", `/artwork/mediux/sets?targetKey=${hiddenMovie.key}&`)).toHaveLength(
        1,
      ),
    );
    fireEvent.keyDown(artwork, { key: "Escape" });
    await waitFor(() => expect(metadata).toHaveFocus());
    expect(inspector).toBeVisible();
  });

  it("passes the show, season and episode rating keys to their artwork drawers", async () => {
    const show = { key: "21001", title: "Weekend Mystery", type: "show" };
    const season = { key: "31001", season: 1, title: "Season One", episodes: 1, aired: 1 };
    const episode = { key: "41001", season: 1, episode: 1, title: "The First Clue", aired: true };
    const { fake } = renderAppWith(`/libraries?title=${show.key}`, (_method, path) => {
      if (path === `/catalog/title/${show.key}`) return show;
      if (path === `/catalog/title/${show.key}/schedule`) return { seasons: [season] };
      if (path === `/catalog/title/${show.key}/season/1`) return { episodes: [episode] };
      if (path === "/artwork/mediux/sets") return { sets: [] };
    });
    const inspector = await screen.findByRole("dialog", { name: show.title });
    const expectArtwork = async (key: string, label: string) => {
      const artwork = await screen.findByRole("dialog", { name: "Title artwork" });
      expect(within(artwork).getByText(label)).toBeVisible();
      await waitFor(() =>
        expect(calls(fake, "GET", `/artwork/mediux/sets?targetKey=${key}&`)).toHaveLength(1),
      );
      fireEvent.keyDown(artwork, { key: "Escape" });
      await waitFor(() => expect(artwork).not.toBeVisible());
    };
    fireEvent.click(within(inspector).getByRole("button", { name: "Metadata" }));
    fireEvent.click(await screen.findByRole("button", { name: "Change artwork…" }));
    await expectArtwork(show.key, show.title);

    fireEvent.click(within(inspector).getByRole("tab", { name: "Episodes" }));
    const seasonActions = await within(inspector).findByRole("button", { name: "More actions" });
    expect(within(inspector).queryByRole("button", { name: "Change artwork…" })).toBeNull();
    fireEvent.click(seasonActions);
    const seasonMenu = await screen.findByRole("menu");
    fireEvent.click(within(seasonMenu).getByRole("menuitem", { name: "Change artwork…" }));
    await expectArtwork(season.key, `${show.title} · ${season.title}`);
    await waitFor(() => expect(seasonActions).toHaveFocus());

    fireEvent.click(await within(inspector).findByRole("button", { name: /The First Clue/ }));
    const episodeInspector = await screen.findByRole("dialog", { name: episode.title });
    const episodeActions = within(episodeInspector).getByRole("button", { name: "More actions" });
    expect(within(episodeInspector).queryByRole("button", { name: "Change artwork…" })).toBeNull();
    fireEvent.click(episodeActions);
    const episodeMenu = await screen.findByRole("menu");
    expect(within(episodeMenu).getByRole("menuitem", { name: "Add NZB" })).toBeVisible();
    fireEvent.click(within(episodeMenu).getByRole("menuitem", { name: "Change artwork…" }));
    await expectArtwork(episode.key, `S1 · E1 · ${episode.title}`);
    await waitFor(() => expect(episodeActions).toHaveFocus());
    expect(episodeInspector).toBeVisible();
  });

  it("uses the collection rating key from its library rather than the collection ID", async () => {
    const { fake } = renderAppWith("/libraries/5", (_method, path) => {
      if (path === "/collections/31") return { id: "31", name: "Friday Picks", key: "60031" };
      if (path === "/artwork/mediux/sets") return { sets: [] };
    });
    const collectionActions = await screen.findByRole("button", { name: "Collection actions" });
    expect(screen.queryByRole("button", { name: "Change artwork…" })).toBeNull();
    fireEvent.click(collectionActions);
    const menu = await screen.findByRole("menu");
    fireEvent.click(within(menu).getByRole("menuitem", { name: "Change artwork…" }));
    const artwork = await screen.findByRole("dialog", { name: "Title artwork" });
    expect(within(artwork).getByText("Friday Picks")).toBeVisible();
    await waitFor(() =>
      expect(calls(fake, "GET", "/artwork/mediux/sets?targetKey=60031&")).toHaveLength(1),
    );
    fireEvent.keyDown(artwork, { key: "Escape" });
    await waitFor(() => expect(collectionActions).toHaveFocus());
  });

  it("keeps Change artwork out of a delegated administrator's Libraries actions", async () => {
    const { fake } = renderAppWith(
      `/libraries?title=${hiddenMovie.key}`,
      (_method, path) => (path === `/catalog/title/${hiddenMovie.key}` ? hiddenMovie : undefined),
      {
        bootstrap: {
          admins: {
            id: 2,
            name: "Delegate",
            role: { id: 1, name: "Admin", permissions: [], fullAccess: true, members: 1 },
          },
        },
      },
    );
    const inspector = await screen.findByRole("dialog", { name: hiddenMovie.title });
    fireEvent.click(within(inspector).getByRole("button", { name: "Metadata" }));
    const metadata = await screen.findByRole("dialog", { name: "Metadata" });
    expect(within(metadata).queryByRole("button", { name: "Change artwork…" })).toBeNull();
    expect(calls(fake, "GET", "/artwork/mediux/")).toHaveLength(0);
  });

  it("labels Find on TMDB results as Open, explains why a title is excluded, and adds/removes it", async () => {
    let included = false;
    const { fake } = renderAppWith("/catalog", (method, path, _body, query) => {
      if (path === "/catalog/browse") {
        return {
          items: included ? [hiddenMovie] : [],
          total: included ? 1 : 0,
          totalExact: true,
        };
      }
      if (path === "/catalog/search") {
        return {
          items: query.get("all") === "1" ? [hiddenMovie] : [],
        };
      }
      if (path === `/catalog/title/${hiddenMovie.key}`) {
        return {
          ...hiddenMovie,
          summary: "An overlooked indie drama.",
          status: "Released",
        };
      }
      if (path === `/catalog/title/${hiddenMovie.key}/library`) {
        if (method === "PUT") included = true;
        if (method === "DELETE") included = false;
        return included
          ? {
              browsable: true,
              included: true,
              inLibraryTier: true,
              canInclude: false,
              releaseGated: false,
              reasons: [],
              items: [],
            }
          : {
              browsable: false,
              included: false,
              inLibraryTier: false,
              canInclude: true,
              releaseGated: false,
              reasons: [
                "Below your popularity floor (12 votes; floor 50)",
                "Excluded by your catalogue rule “No Slow Cinema”",
              ],
              items: [
                {
                  code: "popularity_floor",
                  message: "Below your popularity floor (12 votes; floor 50)",
                  votes: 12,
                  minVotes: 50,
                },
                {
                  code: "catalog_rule_named",
                  message: "Excluded by your catalogue rule “No Slow Cinema”",
                  rule: "No Slow Cinema",
                },
              ],
            };
      }
      return undefined;
    });

    const findBtn = await screen.findByRole("button", { name: "Find on TMDB" }, { timeout: 15000 });
    fireEvent.click(findBtn);

    const lookupDrawer = await screen.findByRole("dialog", { name: "Find a title on TMDB" });
    fireEvent.change(within(lookupDrawer).getByRole("textbox", { name: "Search titles" }), {
      target: { value: "Quiet" },
    });

    const results = await within(lookupDrawer).findByRole("list", { name: "Search results" });
    const rowBtn = within(results).getByRole("button");
    expect(rowBtn).toHaveAttribute("title", "Open title details");
    expect(within(rowBtn).getByText("Open")).toBeInTheDocument();
    expect(within(rowBtn).queryByText("Add")).not.toBeInTheDocument();
    expect(calls(fake, "POST", "/catalog/search").at(-1)?.path).toContain("all=1");

    fireEvent.click(rowBtn);

    const detail = await screen.findByRole("dialog", { name: "Quiet Harbor" });
    expect(await within(detail).findByText("Not in your library")).toBeInTheDocument();
    expect(
      within(detail).getByText("Below your popularity floor (12 votes; floor 50)"),
    ).toBeInTheDocument();
    expect(
      within(detail).getByText("Excluded by your catalogue rule “No Slow Cinema”"),
    ).toBeInTheDocument();
    expect(
      within(detail).queryByRole("button", { name: "Show in catalogue" }),
    ).not.toBeInTheDocument();

    fireEvent.click(within(detail).getByRole("button", { name: "Add to library" }));
    expect(await within(detail).findByText("Added to library")).toBeInTheDocument();
    expect(
      within(detail).getByText("Included in your browsable library by you."),
    ).toBeInTheDocument();
    expect(calls(fake, "PUT", `/catalog/title/${hiddenMovie.key}/library`)).toHaveLength(1);

    fireEvent.click(within(detail).getByRole("button", { name: "Remove from library" }));
    expect(await within(detail).findByText("Not in your library")).toBeInTheDocument();
    expect(calls(fake, "DELETE", `/catalog/title/${hiddenMovie.key}/library`)).toHaveLength(1);
  });

  it("explains release-gated new movies without offering Add to library", async () => {
    renderAppWith(`/catalog?title=${gatedMovie.key}`, (_method, path) => {
      if (path === "/catalog/browse") return { items: [], total: 0 };
      if (path === `/catalog/title/${gatedMovie.key}`) {
        return { ...gatedMovie, status: "Released" };
      }
      if (path === `/catalog/title/${gatedMovie.key}/library`) {
        return {
          browsable: false,
          included: false,
          inLibraryTier: true,
          canInclude: false,
          releaseGated: true,
          reasons: ["Waiting for a playable release (new movie)"],
          items: [
            {
              code: "release_gate_movie",
              message: "Waiting for a playable release (new movie)",
            },
          ],
        };
      }
      return undefined;
    });

    const detail = await screen.findByRole("dialog", { name: "Premiere Night" });
    expect(await within(detail).findByText("Not in your library")).toBeInTheDocument();
    expect(
      within(detail).getByText("Waiting for a playable release (new movie)"),
    ).toBeInTheDocument();
    expect(
      within(detail).getByText(
        "This title will appear automatically once a playable release exists.",
      ),
    ).toBeInTheDocument();
    expect(
      within(detail).queryByRole("button", { name: "Add to library" }),
    ).not.toBeInTheDocument();
  });

  it("adds and removes a title in a matching curated library from TitleInspector", async () => {
    const { fake } = renderAppWith(`/libraries?title=${hiddenMovie.key}`, (method, path) => {
      if (path === `/catalog/title/${hiddenMovie.key}`) {
        return { ...hiddenMovie, tmdbId: 501, status: "Released" };
      }
      if (path === `/catalog/title/${hiddenMovie.key}/library`) {
        return {
          browsable: true,
          included: false,
          inLibraryTier: true,
          canInclude: false,
          releaseGated: false,
          reasons: [],
          items: [],
        };
      }
      if (path === "/libraries/pickable" && method === "GET") {
        return [
          { id: 42, name: "Friday Movies", mediaType: "movie", itemCount: 3 },
          { id: 43, name: "Weekend Shows", mediaType: "show", itemCount: 5 },
        ];
      }
      if (
        path === `/libraries/42/titles/${hiddenMovie.key}` &&
        (method === "PUT" || method === "DELETE")
      ) {
        return new Response(null, { status: 204 });
      }
      return undefined;
    });

    const detail = await screen.findByRole("dialog", { name: "Quiet Harbor" }, { timeout: 15000 });
    const addButton = await within(detail).findByRole("button", { name: "Add to library" });
    fireEvent.click(addButton);

    const picker = await screen.findByRole("dialog", { name: "Add to library" });
    const fridayBtn = within(picker).getByRole("button", { name: /Friday Movies/ });
    expect(fridayBtn).toBeInTheDocument();
    expect(within(fridayBtn).getByText("Movies · 3 titles")).toBeInTheDocument();
    expect(within(picker).queryByRole("button", { name: /Weekend Shows/ })).not.toBeInTheDocument();
    expect(within(picker).getByRole("button", { name: "Done" })).toBeInTheDocument();

    fireEvent.click(fridayBtn);
    await waitFor(() =>
      expect(calls(fake, "PUT", `/libraries/42/titles/${hiddenMovie.key}`)).toHaveLength(1),
    );
    expect(await within(fridayBtn).findByText("Added")).toBeInTheDocument();
    expect(within(fridayBtn).getByText("Movies · 4 titles")).toBeInTheDocument();

    fireEvent.click(fridayBtn);
    await waitFor(() =>
      expect(calls(fake, "DELETE", `/libraries/42/titles/${hiddenMovie.key}`)).toHaveLength(1),
    );
    expect(within(fridayBtn).getByText("Movies · 3 titles")).toBeInTheDocument();

    fireEvent.click(within(picker).getByRole("button", { name: "Done" }));
    await waitFor(() =>
      expect(screen.queryByRole("dialog", { name: "Add to library" })).not.toBeInTheDocument(),
    );
  });

  it("distinguishes Add vs Select affordances in TitleSearch", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn(
        async () =>
          new Response(JSON.stringify({ items: [hiddenMovie] }), {
            status: 200,
            headers: { "Content-Type": "application/json" },
          }),
      ),
    );

    const { unmount } = render(<TitleSearch onPick={() => {}} label="Single picker" />);
    fireEvent.change(screen.getByRole("textbox", { name: "Single picker" }), {
      target: { value: "Quiet" },
    });
    const selectList = await screen.findByRole("list", { name: "Search results" });
    expect(within(selectList).getByRole("button")).toHaveAttribute("title", "Select title");
    expect(within(selectList).getByText("Select")).toBeInTheDocument();
    unmount();

    render(<TitleSearch onPick={() => {}} excludeKeys={new Set()} label="List builder" />);
    fireEvent.change(screen.getByRole("textbox", { name: "List builder" }), {
      target: { value: "Quiet" },
    });
    await waitFor(() => expect(screen.getByRole("list", { name: "Search results" })).toBeTruthy());
    const addList = screen.getByRole("list", { name: "Search results" });
    expect(within(addList).getByRole("button")).toHaveAttribute("title", "Add to list");
    expect(within(addList).getByText("Add")).toBeInTheDocument();
  });
});
