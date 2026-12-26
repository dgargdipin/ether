import { fireEvent, screen, waitFor, within } from "@testing-library/react";
import { describe, expect, it, vi } from "vitest";
import { renderAppWith } from "./routes";
import { calls, renderApp } from "./harness";

const title = {
  key: "1000000000000007",
  title: "Seven",
  type: "movie",
  year: 1995,
  genres: ["Drama"],
  rating: 8.6,
};

describe("Catalog workspace", () => {
  it("credits the applied poster beside its year in the grid and inspector", async () => {
    vi.stubGlobal("IntersectionObserver", undefined);
    const poster = `/catalog/title/${title.key}/manual-artwork/poster`;
    const item = { ...title, poster: "/ether/api" + poster };
    renderAppWith("/catalog", (_method, path) => {
      if (path === "/catalog/browse") return { items: [item], total: 1, hasMore: false };
      if (path === `/catalog/title/${title.key}`) return item;
      if (path === poster) {
        return new Response("image", {
          headers: { "Content-Type": "image/png", "X-Ether-Mediux-Creator": "RuviLev" },
        });
      }
    });
    const card = await screen.findByRole("button", { name: "Inspect Seven" });
    const credit = await within(card).findByText("· by RuviLev");
    expect(credit.parentElement).toHaveTextContent("1995 · by RuviLev");
    const gridImage = card.querySelector("img")!;
    expect(gridImage).toHaveClass("size-full", "object-contain");
    expect(gridImage).not.toHaveClass("flex-1");

    fireEvent.click(card);
    const inspector = await screen.findByRole("dialog", { name: "Seven" });
    expect(await within(inspector).findByText("1995 · by RuviLev")).toBeVisible();
    const titleImage = within(inspector).getByRole("img", { name: "Seven poster" });
    expect(titleImage).toHaveClass("size-full", "object-contain");
    expect(titleImage).not.toHaveClass("flex-1");
  });

  it("browses pages, filters, views and title details", async () => {
    const { fake } = renderAppWith("/catalog", (_method, path, _body, query) => {
      if (path === "/catalog/browse")
        return {
          items: query.get("q")
            ? [title]
            : [
                title,
                ...Array.from({ length: 47 }, (_, index) => ({
                  ...title,
                  key: String(index),
                  title: `Other film ${index}`,
                })),
              ],
          total: query.get("q") ? 1 : 107,
          hasMore: !query.get("q") && !query.get("after"),
          nextCursor: query.get("q") || query.get("after") ? "" : "page-two",
        };
      if (path === `/catalog/title/${title.key}`)
        return {
          ...title,
          summary: "A detailed overview",
          cast: [{ id: 1, name: "An Actor", role: "Detective" }],
        };
    });
    const inspect = await screen.findByRole(
      "button",
      { name: "Inspect Seven" },
      { timeout: 15000 },
    );
    expect(screen.getByRole("heading", { name: "Movies", level: 1 })).toBeInTheDocument();
    fireEvent.click(inspect);
    const detail = await screen.findByRole("dialog", { name: "Seven" });
    expect(await within(detail).findByText("A detailed overview")).toBeInTheDocument();
    expect(within(detail).getByRole("heading", { name: "An Actor" })).toBeInTheDocument();
    fireEvent.keyDown(document, { key: "Escape" });
    await waitFor(() =>
      expect(screen.queryByRole("dialog", { name: "Seven" })).not.toBeInTheDocument(),
    );
    fireEvent.click(screen.getByRole("button", { name: "Load more" }));
    await waitFor(() =>
      expect(
        calls(fake, "POST", "/catalog/browse")
          .filter((c) => !c.path.includes("countOnly"))
          .at(-1)?.path,
      ).toContain("after=page-two"),
    );
    expect(
      calls(fake, "POST", "/catalog/browse")
        .filter((c) => !c.path.includes("countOnly"))
        .at(-1)?.path,
    ).toContain("after=page-two");
    fireEvent.click(screen.getByRole("button", { name: "List view" }));
    expect(screen.getByRole("button", { name: "List view" })).toHaveAttribute(
      "aria-pressed",
      "true",
    );
    fireEvent.change(screen.getByLabelText("Find a title"), { target: { value: "Seven" } });
    await screen.findByText("1 matching title");
    expect(
      calls(fake, "POST", "/catalog/browse")
        .filter((c) => !c.path.includes("countOnly"))
        .at(-1)?.path,
    ).toContain("cursor=1");
    expect(screen.getByRole("button", { name: "List view" })).toHaveAttribute(
      "aria-pressed",
      "true",
    );
    fireEvent.click(screen.getByRole("button", { name: "Filter" }));
    fireEvent.click(screen.getByRole("button", { name: "Genre" }));
    fireEvent.change(screen.getByLabelText("Value"), { target: { value: "Drama" } });
    fireEvent.click(screen.getByRole("button", { name: "Apply" }));
    await waitFor(() => {
      const url = new URL(
        calls(fake, "POST", "/catalog/browse")
          .filter((c) => !c.path.includes("countOnly"))
          .at(-1)?.path || "",
        "http://localhost",
      );
      expect(url.searchParams.get("filter")).toContain('"genres":["Drama"]');
    });
  });

  it("uses canonical facet keys for language and decade suggestions", async () => {
    const { fake } = renderAppWith("/catalog", (_method, path, _body, query) => {
      if (path === "/catalog/browse") return { items: [title], total: 1 };
      if (path === "/catalog/facets")
        return {
          pending: false,
          values:
            query.get("facet") === "language"
              ? [{ key: "en", title: "English", count: 1 }]
              : [{ key: "1980", title: "1980s", count: 1 }],
        };
    });
    await screen.findByRole("button", { name: "Inspect Seven" });
    for (const [field, label] of [
      ["Original language", "English"],
      ["Decade", "1980s"],
    ] as const) {
      fireEvent.click(screen.getByRole("button", { name: "Filter" }));
      fireEvent.click(screen.getByRole("button", { name: field }));
      fireEvent.click(await screen.findByRole("button", { name: new RegExp(label!) }));
      fireEvent.click(screen.getByRole("button", { name: "Apply" }));
    }
    await waitFor(() => {
      const url = new URL(
        calls(fake, "POST", "/catalog/browse")
          .filter((c) => !c.path.includes("countOnly"))
          .at(-1)?.path || "",
        "http://localhost",
      );
      expect(url.searchParams.get("filter")).toContain('"languages":["en"]');
      expect(url.searchParams.get("filter")).toContain('"yearFrom":1980');
      expect(url.searchParams.get("filter")).toContain('"yearTo":1989');
    });
  });

  it("restarts a failed cursor page without preserving a broken boundary", async () => {
    const { fake } = renderAppWith("/catalog?page=999999", (_method, path, _body, query) => {
      if (path !== "/catalog/browse" || query.has("countOnly")) return undefined;
      if (query.has("after"))
        return new Response(JSON.stringify({ error: { message: "Restart browsing" } }), {
          status: 400,
        });
      return {
        items: Array.from({ length: 48 }, (_, i) => ({
          ...title,
          key: String(i),
          title: `Film ${i}`,
        })),
        total: 107,
        hasMore: true,
        nextCursor: "expired",
      };
    });
    await screen.findByRole("button", { name: "Inspect Film 0" });
    expect(
      calls(fake, "POST", "/catalog/browse")
        .filter((c) => !c.path.includes("countOnly"))
        .at(-1)?.path,
    ).not.toContain("offset=");
    fireEvent.click(screen.getByRole("button", { name: "Load more" }));
    fireEvent.click(await screen.findByRole("button", { name: "Try again" }));
    await screen.findByRole("button", { name: "Inspect Film 0" });
    const latest = calls(fake, "POST", "/catalog/browse")
      .filter((c) => !c.path.includes("countOnly"))
      .at(-1)?.path;
    expect(latest).not.toContain("after=");
    expect(latest).not.toContain("offset=");
  });

  it("shows updated watchlist membership in title details after adding a selected set", async () => {
    const { fake } = renderAppWith("/catalog", (_method, path) => {
      if (path === "/catalog/browse") return { items: [title], total: 1 };
      if (path === `/catalog/title/${title.key}`) return title;
    });
    await screen.findByRole("button", { name: "Inspect Seven" });
    fireEvent.click(screen.getByRole("button", { name: "More options" }));
    fireEvent.click(await screen.findByRole("button", { name: "Select loaded titles" }));
    fireEvent.click(screen.getByRole("button", { name: "1 selected" }));
    const selection = await screen.findByRole("menu", { name: "1 selected" });
    fireEvent.click(within(selection).getByRole("menuitem", { name: "Add to Watchlist" }));
    await waitFor(() =>
      expect(screen.queryByRole("button", { name: "1 selected" })).not.toBeInTheDocument(),
    );
    fireEvent.click(screen.getByRole("button", { name: "Inspect Seven" }));
    const detail = await screen.findByRole("dialog", { name: "Seven" });
    fireEvent.click(within(detail).getByRole("button", { name: "Metadata" }));
    const actions = await screen.findByRole("dialog", { name: "Metadata" });
    expect(within(actions).getByRole("button", { name: "Remove from Watchlist" })).toBeEnabled();
    expect(calls(fake, "PUT", `/discovery/users/1/catalog/${title.key}`)).toHaveLength(1);
  });

  it("sends effective primary and secondary sort directions and reverses title on the first click", async () => {
    const { fake } = renderAppWith("/catalog?sort=title&secondarySort=rating", (_method, path) =>
      path === "/catalog/browse" ? { items: [title], total: 1 } : undefined,
    );
    await screen.findByRole("button", { name: "Inspect Seven" });
    const last = () =>
      new URL(
        calls(fake, "POST", "/catalog/browse")
          .filter((c) => !c.path.includes("countOnly"))
          .at(-1)!.path,
        "http://localhost",
      ).searchParams;
    expect(last().get("desc")).toBe("0");
    expect(last().get("secondaryDesc")).toBe("1");
    fireEvent.click(screen.getByRole("button", { name: "Reverse sort direction" }));
    await waitFor(() => expect(last().get("desc")).toBe("1"));
    const moreOptions = screen.getByRole("button", { name: "More options" });
    fireEvent.click(moreOptions);
    fireEvent.click(await screen.findByRole("button", { name: "Reverse secondary sort" }));
    await waitFor(() => expect(last().get("secondaryDesc")).toBe("0"));
    fireEvent.click(moreOptions);
    fireEvent.click(screen.getByRole("button", { name: "Sort titles" }));
    expect(await screen.findByRole("menuitemradio", { name: "Year" })).toBeInTheDocument();
    expect(screen.getByRole("menuitemradio", { name: "Runtime" })).toBeInTheDocument();
  });
  it("preserves a shared secondary direction override and supports runtime and year sorts", async () => {
    const { fake } = renderAppWith(
      "/catalog?sort=duration&secondarySort=rating&secondaryDesc=0",
      (_method, path) => (path === "/catalog/browse" ? { items: [title], total: 1 } : undefined),
    );
    await screen.findByRole("button", { name: "Inspect Seven" });
    const last = () =>
      new URL(
        calls(fake, "POST", "/catalog/browse")
          .filter((c) => !c.path.includes("countOnly"))
          .at(-1)!.path,
        "http://localhost",
      ).searchParams;
    expect(last().get("sort")).toBe("duration");
    expect(last().get("desc")).toBe("0");
    expect(last().get("secondaryDesc")).toBe("0");
    fireEvent.click(screen.getByRole("button", { name: "Sort titles" }));
    fireEvent.click(await screen.findByRole("menuitemradio", { name: "Year" }));
    await waitFor(() => expect(last().get("sort")).toBe("year"));
    expect(last().get("desc")).toBe("1");
    expect(last().get("secondaryDesc")).toBe("0");
  });

  it("keeps all catalog settings and saves changes from the new page", async () => {
    const { fake } = renderAppWith("/services/tmdb", () => undefined);
    const language = await screen.findByLabelText("Language");
    expect(screen.queryByText("Catalog healthy")).not.toBeInTheDocument();
    expect(screen.queryByRole("region", { name: "Your catalog" })).not.toBeInTheDocument();
    expect(screen.queryByText(/Your saved release-date requirement/)).not.toBeInTheDocument();
    expect(screen.getByLabelText("Region")).toBeInTheDocument();
    expect(screen.queryByLabelText("Minimum popularity")).not.toBeInTheDocument();
    expect(screen.getByRole("radio", { name: "Some" })).toBeChecked();
    fireEvent.click(screen.getByRole("button", { name: "More options: What's browsable" }));
    expect(screen.getByLabelText("Minimum popularity")).toBeInTheDocument();
    expect(screen.queryByText("TMDB connected")).not.toBeInTheDocument();
    expect(screen.queryByLabelText("Your TMDB API key")).not.toBeInTheDocument();
    fireEvent.click(screen.getByRole("radio", { name: /On digital release/ }));
    const upcoming = screen.getByLabelText("Show upcoming episodes");
    expect(upcoming).not.toBeChecked();
    fireEvent.click(upcoming);
    const movies = screen.getByLabelText("Show upcoming movies");
    expect(movies).not.toBeChecked();
    fireEvent.click(movies);
    fireEvent.click(language);
    fireEvent.click(await screen.findByRole("option", { name: "French (France)" }));
    fireEvent.click(screen.getByRole("button", { name: "Save changes" }));
    await waitFor(() => expect(calls(fake, "PUT", "/config/catalog").length).toBe(1));
    expect(calls(fake, "PUT", "/config/catalog")[0]?.body).toMatchObject({
      language: "fr-FR",
      showUpcomingEpisodes: true,
      showUpcomingMovies: true,
    });
    expect(screen.getByRole("radio", { name: /On digital release/ })).toBeVisible();
  });

  it("filters the catalog to titles waiting for a release", async () => {
    const { fake } = renderAppWith("/catalog?waiting=1", (_method, path) => {
      if (path === "/catalog/browse") return { items: [title], total: 1 };
    });
    expect(await screen.findByRole("heading", { name: "Waiting for a release" })).toBeVisible();
    expect(
      screen.getByRole("button", { name: "Remove Waiting for a release filter" }),
    ).toBeVisible();
    await waitFor(() =>
      expect(
        calls(fake, "POST", "/catalog/browse")
          .filter((c) => !c.path.includes("countOnly"))
          .at(-1)?.path,
      ).toContain("waiting=1"),
    );
    fireEvent.click(screen.getByRole("button", { name: "Remove Waiting for a release filter" }));
    await waitFor(() =>
      expect(
        calls(fake, "POST", "/catalog/browse")
          .filter((c) => !c.path.includes("countOnly"))
          .at(-1)?.path,
      ).not.toContain("waiting=1"),
    );
  });

  it("links to the Catalogues cards when no metadata source is configured", async () => {
    renderApp("/catalog", {}, (fake) => {
      fake.state.config.catalog.tmdbDisabled = true;
    });
    const link = await screen.findByRole("link", { name: "Add a metadata source" });
    expect(link).toHaveAttribute("href", "/services/overview");
    fireEvent.click(link);
    expect(await screen.findByRole("heading", { name: "Catalogues" })).toBeInTheDocument();
  });

  it("shows errors with retry and provides an empty-result reset", async () => {
    let fail = true;
    renderAppWith("/catalog?q=missing", (_method, path) => {
      if (path === "/agent/status") return { enabled: false };
      if (path === "/catalog/browse")
        return fail
          ? new Response(JSON.stringify({ error: { message: "Catalog offline" } }), { status: 503 })
          : { items: [], total: 0 };
    });
    const retry = await screen.findByRole("button", { name: "Try again" });
    fail = false;
    fireEvent.click(retry);
    await waitFor(() => expect(screen.getByText("No matching titles")).toBeInTheDocument());
    fireEvent.click(screen.getAllByRole("button", { name: "Clear filters" })[0]!);
    await waitFor(() => expect(screen.getByLabelText("Find a title")).toHaveValue(""));
  });
});
