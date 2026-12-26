import { fireEvent, screen, waitFor, within } from "@testing-library/react";
import { describe, expect, it } from "vitest";
import { calls } from "./harness";
import { renderAppWith } from "./routes";

const WAIT = { timeout: 4000 };

/** `/discovery/settings` and one viewer's watchlist, layered over the fake backend. */
function discoveryRoutes(
  opts: { enabled?: boolean; items?: unknown[]; extra?: Record<string, unknown> } = {},
) {
  let settings: Record<string, unknown> = {
    enabled: opts.enabled ?? false,
    plex: true,
    trakt: true,
    notify: false,
    prewarm: false,
    checkHours: 6,
    naturalSearch: false,
    recaps: false,
    subtitleTranslate: false,
    speechToText: false,
    overviewTranslate: false,
    ...opts.extra,
  };
  let items = opts.items ?? [];
  return (method: string, path: string, body: unknown) => {
    if (path === "/discovery/settings") {
      if (method === "PUT") {
        const next: Record<string, unknown> = { ...settings, ...(body as Record<string, unknown>) };
        if (typeof next.plexFriendsRssUrl === "string" && next.plexFriendsRssUrl.trim() !== "") {
          next.plexFriendsRssUrl = "••••";
          next.plexFriendsRssStatus = {
            configured: true,
            lastRead: 1_760_000_000,
            imported: 3,
            unmatchedTitles: 1,
          };
        } else {
          delete next.plexFriendsRssUrl;
          delete next.plexFriendsRssStatus;
        }
        if (typeof next.plexOwnerRssUrl === "string" && next.plexOwnerRssUrl.trim() !== "") {
          next.plexOwnerRssUrl = "••••";
          next.plexOwnerRssStatus = {
            configured: true,
            lastRead: 1_760_000_000,
            imported: 1,
            unmatchedTitles: 0,
          };
        } else {
          delete next.plexOwnerRssUrl;
          delete next.plexOwnerRssStatus;
        }
        settings = next;
      }
      return settings;
    }
    if (method === "POST" && path === "/discovery/rss/sync") {
      settings = {
        ...settings,
        plexFriendsRssStatus: {
          configured: true,
          lastRead: 1_760_000_600,
          imported: 4,
          unmatchedTitles: 0,
          problem: "rate_limited",
        },
      };
      return settings;
    }
    if (method === "POST" && path === "/discovery/friends/sync") {
      return settings;
    }
    const m = /^\/discovery\/users\/\d+\/(.*)$/.exec(path);
    if (!m) return undefined;
    const rest = m[1]!;
    if (method === "DELETE" && rest.startsWith("items/")) {
      items = items.filter(
        (i) => String((i as { title: { key: unknown } }).title.key) !== rest.slice(6),
      );
      return {};
    }
    if (method === "POST" && rest === "sync/jobs") {
      return { id: 1, state: "completed", plex: "synced", count: items.length };
    }
    if (rest === "check") {
      return {
        state: "completed",
        done: items.length,
        total: items.length,
        enabled: settings.enabled,
        nextCheck: new Date(Date.now() + 30 * 60_000).toISOString(),
      };
    }
    return items;
  };
}
const puts = (fake: Parameters<typeof calls>[0], path: string) =>
  calls(fake, "PUT", path)
    .filter((c) => c.path === path)
    .map((c) => c.body);

/** Extra endpoints for whole-app renders of the Metadata page. */
function metadataRoutes(enabled = false) {
  let ratings = {
    enabled,
    provider: "omdb",
    apiKey: "",
    critic: "tomatoes",
    audience: "imdb",
    cacheHours: 168,
  };
  let overlays = {
    enabled: false,
    status: false,
    quality: false,
    ratings: false,
    personalize: false,
    localize: false,
  };
  return (method: string, path: string, body: unknown) => {
    if (path === "/discovery/ratings/settings") {
      if (method === "PUT") ratings = { ...(body as typeof ratings), apiKey: "[configured]" };
      return ratings;
    }
    if (path.startsWith("/discovery/ratings/refresh/"))
      return [{ source: "imdb", value: 8.1, scale: 10 }];
    if (path === "/discovery/overlays/settings") {
      if (method === "PUT") overlays = body as typeof overlays;
      return overlays;
    }
    if (path.startsWith("/discovery/overlays/variants/"))
      return {
        posters: [{ path: "/a.jpg", language: "en" }, { path: "/b.jpg" }],
        backdrops: [{ path: "/bd.jpg" }],
      };
    if (path.startsWith("/discovery/overlays/artwork/"))
      return method === "PUT" ? body : { posters: [], backdrops: [] };
    if (path.startsWith("/discovery/overlays/preview/"))
      return new Response("<svg/>", { headers: { "Content-Type": "image/svg+xml" } });
    return undefined;
  };
}

describe("Watchlists (Viewers)", () => {
  it("starts monitoring and notifications off and saves opt-in settings in place", async () => {
    const { fake } = renderAppWith("/viewers/watchlists", discoveryRoutes());
    const enabled = await screen.findByLabelText("Watchlist monitoring", {}, WAIT);
    expect(enabled).not.toBeChecked();
    expect(screen.getByLabelText("Tell me too")).not.toBeChecked();
    expect(screen.queryByLabelText("Warm up new arrivals")).toBeNull();
    expect(screen.queryByRole("button", { name: /Edit monitoring/ })).toBeNull();
    expect(screen.queryByRole("region", { name: "Unsaved changes" })).toBeNull();
    fireEvent.click(enabled);
    fireEvent.click(await screen.findByRole("button", { name: "Save changes" }));
    await waitFor(() =>
      expect(puts(fake, "/discovery/settings")).toContainEqual(
        expect.objectContaining({
          enabled: true,
          notify: false,
          prewarm: false,
          naturalSearch: false,
        }),
      ),
    );
    await waitFor(() =>
      expect(screen.queryByRole("region", { name: "Unsaved changes" })).toBeNull(),
    );
  });

  it("saves Plex Friends' Watchlist RSS URLs, redacts them on reload, and shows shared-row status", async () => {
    const { fake } = renderAppWith("/viewers/watchlists", discoveryRoutes({ enabled: true }));
    const friendsRss = await screen.findByLabelText("Friends' Watchlist RSS", {}, WAIT);
    expect(
      screen.getByText(
        /Plex doesn't say which friend added what, so it shows as a shared “Your friends want to watch” row\./,
      ),
    ).toBeInTheDocument();
    fireEvent.change(friendsRss, {
      target: { value: "https://rss.plex.tv/11111111-2222-3333-4444-555555555555" },
    });
    fireEvent.click(await screen.findByRole("button", { name: "Save changes" }));
    await waitFor(() =>
      expect(puts(fake, "/discovery/settings")).toContainEqual(
        expect.objectContaining({
          enabled: true,
          plexFriendsRssUrl: "https://rss.plex.tv/11111111-2222-3333-4444-555555555555",
        }),
      ),
    );
    await waitFor(() =>
      expect(screen.queryByRole("region", { name: "Unsaved changes" })).toBeNull(),
    );
    expect(screen.getByLabelText("Friends' Watchlist RSS")).toHaveValue("••••");
    expect(
      screen.getByText("Saved. Leave as is to keep it, or type a new value to replace it."),
    ).toBeInTheDocument();
    expect(screen.getByText(/3 titles in set/)).toBeInTheDocument();
    expect(screen.getByText(/1 unmatched title/)).toBeInTheDocument();

    fireEvent.click(screen.getByRole("button", { name: /Read RSS feeds now/ }));
    await waitFor(() => expect(calls(fake, "POST", "/discovery/rss/sync")).toHaveLength(1));
    expect(await screen.findByText(/4 titles in set/)).toBeInTheDocument();
    expect(screen.getByText(/0 unmatched titles/)).toBeInTheDocument();
    expect(
      screen.getByText("Plex asked Ether to slow down. Ether will try again."),
    ).toBeInTheDocument();
  });

  it("summarizes Plex friends' watchlists in a drawer and filters rate-limited friends", async () => {
    const { fake } = renderAppWith(
      "/viewers/watchlists",
      discoveryRoutes({
        enabled: true,
        extra: {
          plexFriendsStatus: [
            {
              id: "1",
              username: "deharryson1",
              configured: true,
              lastRead: 1_700_000_000,
              imported: 47,
              unmatchedTitles: 0,
            },
            {
              id: "2",
              username: "ehr.jm",
              configured: true,
              lastRead: 1_700_000_000,
              imported: 38,
              unmatchedTitles: 0,
              problem: "upstream",
              error: "Plex community: HTTP 429",
            },
          ],
        },
      }),
    );

    expect(
      await screen.findByText(/2 friends · 1 synced · 85 titles/, {}, WAIT),
    ).toBeInTheDocument();
    expect(screen.getByText(/1 rate-limited \(HTTP 429\)/)).toBeInTheDocument();
    expect(screen.queryByText("deharryson1")).toBeNull();

    fireEvent.click(screen.getByRole("button", { name: /Sync friends now/ }));
    await waitFor(() => expect(calls(fake, "POST", "/discovery/friends/sync")).toHaveLength(1));

    fireEvent.click(screen.getByRole("button", { name: /Show friends \(2\)/ }));
    expect(screen.getByRole("dialog", { name: "Plex friends' watchlists" })).toBeInTheDocument();
    expect(screen.getByText("deharryson1")).toBeInTheDocument();
    expect(screen.getByText("ehr.jm")).toBeInTheDocument();

    fireEvent.click(screen.getByRole("button", { name: /Issues \(1\)/ }));
    expect(screen.queryByText("deharryson1")).toBeNull();
    expect(screen.getByText("ehr.jm")).toBeInTheDocument();
  });
});

describe("Warm up new arrivals (Cache › Preloading)", () => {
  it("keeps the prefetch toggle with the cache, off until monitoring is on", async () => {
    renderAppWith("/cache/preloading", discoveryRoutes());
    const warm = await screen.findByLabelText("Warm up new arrivals", {}, WAIT);
    expect(warm).toBeDisabled();
    expect(warm).not.toBeChecked();
    expect(screen.queryByLabelText("Watchlist monitoring")).toBeNull();
  });
});

describe("A viewer's watchlist (viewer profile › Watchlist)", () => {
  it("lists watched-for titles and syncs, checks and removes them", async () => {
    const { fake } = renderAppWith(
      "/viewers/2/lists",
      discoveryRoutes({
        enabled: true,
        items: [
          {
            title: { key: 1000000000000007, title: "Adventure", released: "2026-11-01T00:00:00Z" },
            sources: ["plex"],
          },
        ],
      }),
    );
    expect(await screen.findByText("Adventure", { selector: "p" }, WAIT)).toBeInTheDocument();
    expect(screen.queryByText(/Add a reminder/)).toBeNull();
    fireEvent.click(screen.getByRole("button", { name: /Sync viewer/ }));
    await waitFor(() =>
      expect(calls(fake, "POST", "/discovery/users/2/sync/jobs")).toHaveLength(1),
    );
    fireEvent.click(await screen.findByRole("button", { name: /Check availability/ }));
    await waitFor(() => expect(calls(fake, "POST", "/discovery/users/2/check")).toHaveLength(1));
    fireEvent.click(await screen.findByRole("button", { name: "Remove Adventure" }));
    await waitFor(() =>
      expect(screen.queryByRole("list", { name: "Watched-for titles" })).toBeNull(),
    );
    expect(calls(fake, "DELETE", "/discovery/users/2/items/1000000000000007")).toHaveLength(1);
  });
});

describe("Language model features (Integrations)", () => {
  it("persists LLM feature toggles through the discovery settings API", async () => {
    const { fake } = renderAppWith("/services/llm", discoveryRoutes());
    const search = await screen.findByLabelText("Natural-language search", {}, WAIT);
    expect(search).not.toBeChecked();
    expect(screen.getByText("Needs speech-to-text")).toBeInTheDocument();
    expect(screen.queryByText(/Nothing here runs on a schedule/)).toBeNull();
    fireEvent.click(search);
    fireEvent.click(screen.getByLabelText("Translate subtitles"));
    fireEvent.click(await screen.findByRole("button", { name: "Save changes" }));
    await waitFor(() =>
      expect(puts(fake, "/discovery/settings")).toContainEqual(
        expect.objectContaining({
          naturalSearch: true,
          recaps: false,
          subtitleTranslate: true,
          speechToText: false,
          overviewTranslate: false,
          enabled: false,
        }),
      ),
    );
  });
});

describe("Metadata › Ratings", () => {
  it("edits rating sources in place and checks a title's badges", async () => {
    const { fake } = renderAppWith("/metadata/ratings", metadataRoutes(true));
    await screen.findByRole("heading", { name: "Rating sources" }, WAIT);
    expect(screen.queryByRole("complementary", { name: "Metadata controls" })).toBeNull();
    const sources = screen.getByRole("heading", { name: "Rating sources" }).closest("section")!;
    const badges = screen.getByRole("region", { name: "Title badges" });
    const scores = screen.getByRole("region", { name: "Available scores" });
    expect(sources.compareDocumentPosition(badges) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    expect(badges.compareDocumentPosition(scores) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    expect(screen.queryByRole("button", { name: /Edit rating sources/ })).toBeNull();
    expect(screen.queryByLabelText("Viewer")).toBeNull();
    expect(screen.queryByRole("region", { name: "Plex rating fields" })).toBeNull();
    expect(screen.queryByLabelText("External ratings")).toBeNull();
    expect(screen.queryByLabelText("Provider")).toBeNull();
    expect(screen.queryByLabelText("API key")).toBeNull();
    fireEvent.click(screen.getByRole("button", { name: "Plex rating" }));
    fireEvent.click(await screen.findByRole("option", { name: "IMDb" }, WAIT));
    fireEvent.click(await screen.findByRole("button", { name: "Save changes" }));
    await waitFor(() =>
      expect(calls(fake, "PUT", "/discovery/ratings/settings").at(-1)?.body).toMatchObject({
        enabled: true,
        critic: "imdb",
        apiKey: "",
      }),
    );
    const name = fake.catalog[0]!.title;
    fireEvent.change(within(badges).getByLabelText("Search titles"), {
      target: { value: name },
    });
    fireEvent.click(
      (await within(badges).findAllByRole("button", { name: new RegExp(name) }, WAIT))[0]!,
    );
    fireEvent.click(within(badges).getByRole("button", { name: /Refresh ratings/ }));
    expect(await within(badges).findByText("imdb: 8.1/10")).toBeInTheDocument();
    expect(calls(fake, "POST", `/discovery/ratings/refresh/${fake.catalog[0]!.key}`)).toHaveLength(
      1,
    );
  });
});

describe("Metadata › Posters", () => {
  it("turns off exact framing, border, and shade together and can restore them before saving", async () => {
    const layers = {
      frame: { zoom: 1.15, shiftX: 0.06 },
      border: { width: 8, color: "#ffffff" },
      bottomShade: { matte: 0.14, height: 0.34, opacity: 0.73, curve: 1, tint: "" },
    };
    const baseline = metadataRoutes();
    const { fake } = renderAppWith("/metadata/artwork", (method, path, body) => {
      if (method === "GET" && path === "/discovery/overlays/settings") {
        return { enabled: true, layers };
      }
      return baseline(method, path, body);
    });
    const inspector = within(await screen.findByRole("region", { name: "Poster inspector" }, WAIT));
    const turnOff = () => fireEvent.click(inspector.getByTitle("Turn off all overlays"));
    turnOff();
    expect(inspector.getByRole("button", { name: "Overlays off" })).toHaveAttribute(
      "aria-pressed",
      "false",
    );
    expect(inspector.getByRole("switch", { name: "Poster border" })).not.toBeChecked();
    expect(inspector.getByRole("switch", { name: "Bottom shade" })).not.toBeChecked();

    fireEvent.click(inspector.getByRole("button", { name: "Overlays off" }));
    expect(inspector.getByRole("switch", { name: "Poster border" })).toBeChecked();
    expect(inspector.getByRole("switch", { name: "Bottom shade" })).toBeChecked();

    turnOff();
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => {
      const saved = calls(fake, "PUT", "/discovery/overlays/settings").at(-1)?.body;
      expect(saved).toMatchObject({ enabled: false, artworkMode: "original" });
      expect(saved).not.toHaveProperty("layers");
    }, WAIT);
  });

  it("saves poster settings in place without a viewer picker", async () => {
    const { fake } = renderAppWith("/metadata/artwork", metadataRoutes());
    const rail = await screen.findByRole("region", { name: "Poster elements and layers" }, WAIT);
    expect(screen.queryByRole("button", { name: /Edit artwork preferences/ })).toBeNull();
    expect(screen.queryByLabelText("Viewer")).toBeNull();
    expect(screen.getByRole("button", { name: "Overlays off" })).toHaveAttribute(
      "aria-pressed",
      "false",
    );
    const quality = within(rail).getByRole("button", { name: "Quality mark" });
    expect(quality).toHaveAttribute("aria-pressed", "false");
    fireEvent.click(quality);
    expect(quality).toHaveAttribute("aria-pressed", "true");
    expect(screen.getByRole("button", { name: "Overlays: Custom" })).toHaveAttribute(
      "aria-pressed",
      "true",
    );
    fireEvent.click(await screen.findByRole("button", { name: "Save" }));
    await waitFor(() =>
      expect(calls(fake, "PUT", "/discovery/overlays/settings").at(-1)?.body).toMatchObject({
        enabled: true,
        quality: true,
        status: false,
      }),
    );
  });

  it.each([
    {
      unavailable: "Fanart.tv",
      choice: { path: "/tmdb-new.jpg", language: "fr" },
    },
    {
      unavailable: "TMDB",
      choice: {
        path: "https://assets.fanart.tv/fanart/movies/1/movieposter/new.jpg",
        language: "fr",
      },
    },
  ])(
    "keeps saved artwork and tags when $unavailable is unavailable",
    async ({ unavailable, choice }) => {
      const tmdbPoster = { path: "/tmdb-saved.jpg", language: "en", tags: ["TMDB poster tag"] };
      const fanartPoster = {
        path: "https://assets.fanart.tv/fanart/movies/1/movieposter/saved.jpg",
        tags: ["Fanart poster tag"],
      };
      const saved = {
        posters: [tmdbPoster, fanartPoster],
        backdrops: [
          { path: "/tmdb-backdrop.jpg", tags: ["TMDB backdrop tag"] },
          {
            path: "https://assets.fanart.tv/fanart/movies/1/moviebackground/saved.jpg",
            tags: ["Fanart backdrop tag"],
          },
        ],
        stills: [{ path: "/existing-still.jpg", tags: ["Still tag"] }],
        pinnedPoster: unavailable === "Fanart.tv" ? fanartPoster.path : tmdbPoster.path,
        pinnedBackdrop: "/tmdb-backdrop.jpg",
      };
      const baseline = metadataRoutes();
      const { fake } = renderAppWith(
        "/metadata/artwork",
        (method, path, body) => {
          if (path.startsWith("/discovery/overlays/variants/")) return { posters: [choice] };
          if (method === "GET" && path.startsWith("/discovery/overlays/artwork/")) return saved;
          return baseline(method, path, body);
        },
        { envMetadataKeys: ["fanart"] },
      );
      fireEvent.click(await screen.findByRole("button", { name: "Artwork" }, WAIT));
      const drawer = await screen.findByRole("dialog", { name: "Title artwork" }, WAIT);
      fireEvent.click(await within(drawer).findByRole("tab", { name: "TMDB & Fanart.tv" }, WAIT));
      fireEvent.click(await within(drawer).findByRole("button", { name: "Pin poster (fr)" }, WAIT));
      fireEvent.click(within(drawer).getByRole("button", { name: "Save title artwork" }));
      await waitFor(() =>
        expect(calls(fake, "PUT", "/discovery/overlays/artwork/").at(-1)?.body).toEqual({
          ...saved,
          posters: [...saved.posters, choice],
          pinnedPoster: choice.path,
        }),
      );
    },
  );

  it.each([
    { scenario: "makes room by removing an untagged alternative", untagged: true },
    { scenario: "explains the limit when every saved poster is tagged", untagged: false },
  ])("$scenario when tagging a new pin at the 50-poster limit", async ({ untagged }) => {
    const posters = Array.from({ length: 50 }, (_, index) => ({
      path: `/saved-${index}.jpg`,
      tags: untagged && index === 12 ? [] : [`Saved tag ${index}`],
    }));
    const choice = { path: "/new-poster.jpg", language: "fr" };
    const baseline = metadataRoutes();
    const { fake } = renderAppWith("/metadata/artwork", (method, path, body) => {
      if (path.startsWith("/discovery/overlays/variants/")) return { posters: [choice] };
      if (method === "GET" && path.startsWith("/discovery/overlays/artwork/")) return { posters };
      return baseline(method, path, body);
    });

    fireEvent.click(await screen.findByRole("button", { name: "Artwork" }, WAIT));
    const drawer = await screen.findByRole("dialog", { name: "Title artwork" }, WAIT);
    fireEvent.click(await within(drawer).findByRole("tab", { name: "TMDB" }, WAIT));
    fireEvent.click(await within(drawer).findByRole("button", { name: "Pin poster (fr)" }, WAIT));
    fireEvent.change(within(drawer).getByLabelText("Tags"), { target: { value: "New tag" } });
    fireEvent.click(within(drawer).getByRole("button", { name: "Save title artwork" }));

    if (untagged) {
      await waitFor(() =>
        expect(calls(fake, "PUT", "/discovery/overlays/artwork/").at(-1)?.body).toEqual({
          posters: [
            ...posters.filter((variant) => variant.tags.length),
            { ...choice, tags: ["New tag"] },
          ],
          backdrops: [],
          pinnedPoster: choice.path,
        }),
      );
    } else {
      expect(
        await within(drawer).findByText(
          "You can save tags on up to 50 posters. Clear the tags on one saved poster to make room.",
        ),
      ).toBeVisible();
      expect(calls(fake, "PUT", "/discovery/overlays/artwork/")).toHaveLength(0);
      expect(within(drawer).getByLabelText("Tags")).toHaveValue("New tag");
    }
  });

  it.each(["without tags", "after clearing its edited tags"])(
    "blocks a new textless Fanart pin at capacity %s",
    async (edit) => {
      const posters = Array.from({ length: 50 }, (_, index) => ({
        path: `/saved-${index}.jpg`,
        language: "en",
        tags: [`Saved tag ${index}`],
      }));
      const choice = { path: "https://assets.fanart.tv/fanart/movies/1/movieposter/textless.jpg" };
      const baseline = metadataRoutes();
      const { fake } = renderAppWith(
        "/metadata/artwork",
        (method, path, body) => {
          if (path.startsWith("/discovery/overlays/variants/")) return { posters: [choice] };
          if (method === "GET" && path.startsWith("/discovery/overlays/artwork/"))
            return { posters };
          return baseline(method, path, body);
        },
        { envMetadataKeys: ["fanart"] },
      );

      fireEvent.click(await screen.findByRole("button", { name: "Artwork" }, WAIT));
      const drawer = await screen.findByRole("dialog", { name: "Title artwork" }, WAIT);
      fireEvent.click(await within(drawer).findByRole("tab", { name: "TMDB & Fanart.tv" }, WAIT));
      const pin = await within(drawer).findByRole(
        "button",
        { name: "Pin poster (textless)" },
        WAIT,
      );
      fireEvent.click(pin);
      if (edit === "after clearing its edited tags") {
        const tags = within(drawer).getByLabelText("Tags");
        fireEvent.change(tags, { target: { value: "Temporary tag" } });
        fireEvent.change(tags, { target: { value: "" } });
        expect(tags).toHaveValue("");
      }
      fireEvent.click(within(drawer).getByRole("button", { name: "Save title artwork" }));

      expect(
        await within(drawer).findByText(
          "You can save tags on up to 50 posters. Clear the tags on one saved poster to make room.",
        ),
      ).toBeVisible();
      expect(calls(fake, "PUT", "/discovery/overlays/artwork/")).toHaveLength(0);
      expect(pin).toHaveAttribute("aria-pressed", "true");
    },
  );

  it("labels Fanart and TMDB choices, saves tags, and can select an automatic backdrop", async () => {
    const baseline = metadataRoutes();
    const { fake } = renderAppWith(
      "/metadata/artwork",
      (method, path, body) =>
        path.startsWith("/discovery/overlays/variants/")
          ? {
              posters: [
                { path: "/a.jpg", language: "en" },
                { path: "https://assets.fanart.tv/fanart/movies/1/movieposter/alternate.jpg" },
              ],
              backdrops: [{ path: "/bd.jpg" }],
            }
          : baseline(method, path, body),
      { envMetadataKeys: ["fanart"] },
    );
    const menuBtn = await screen.findByRole("button", { name: "Poster studio actions" }, WAIT);
    fireEvent.click(menuBtn);
    fireEvent.click(await screen.findByRole("menuitem", { name: "Title artwork…" }, WAIT));
    const drawer = await screen.findByRole("dialog", { name: "Title artwork" });
    const title = fake.catalog[0]!;
    fireEvent.click(within(drawer).getByRole("button", { name: /^Change title:/ }));
    fireEvent.change(await screen.findByLabelText("Search titles"), {
      target: { value: title.title },
    });
    fireEvent.click(
      (await screen.findAllByRole("button", { name: new RegExp(title.title) }, WAIT)).at(-1)!,
    );
    await within(drawer).findByRole("button", {
      name: new RegExp(`^Change title: ${title.title}`),
    });
    fireEvent.click(await within(drawer).findByRole("tab", { name: "TMDB & Fanart.tv" }));
    fireEvent.click(await within(drawer).findByRole("button", { name: "TMDB (1)" }));
    expect(
      within(within(drawer).getByRole("region", { name: "Posters" })).getByText("TMDB"),
    ).toBeVisible();
    expect(within(drawer).queryByLabelText("Tags")).toBeNull();
    fireEvent.click(within(drawer).getByRole("button", { name: "Pin poster (en)" }));
    fireEvent.change(within(drawer).getByLabelText("Tags"), { target: { value: "Drama, Actor" } });
    const backdrop = within(drawer).getByRole("region", { name: "Backdrop" });
    const automatic = within(backdrop).getByRole("button", { name: "Automatic textless backdrop" });
    const manual = within(backdrop).getByRole("button", { name: "Pin backdrop 1 (textless)" });
    expect(within(backdrop).getAllByRole("button")[0]).toBe(automatic);
    expect(automatic).toHaveAttribute("aria-pressed", "true");
    fireEvent.click(manual);
    expect(automatic).toHaveAttribute("aria-pressed", "false");
    fireEvent.click(automatic);
    expect(automatic).toHaveAttribute("aria-pressed", "true");
    fireEvent.click(manual);
    fireEvent.click(within(drawer).getByRole("button", { name: "Save title artwork" }));
    await waitFor(() =>
      expect(
        calls(fake, "PUT", `/discovery/overlays/artwork/${title.key}`).at(-1)?.body,
      ).toMatchObject({
        pinnedPoster: "/a.jpg",
        pinnedBackdrop: "/bd.jpg",
        posters: [{ path: "/a.jpg", tags: ["Drama", "Actor"] }],
      }),
    );
    await waitFor(() => expect(screen.queryByRole("dialog", { name: "Title artwork" })).toBeNull());
  });
});
