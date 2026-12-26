import { fireEvent, screen, waitFor, within } from "@testing-library/react";
import { describe, expect, it, vi } from "vitest";
import { ApiError } from "../lib/api";
import {
  currentApplications,
  mediuxApi,
  onePerSlot,
  parseSetFilter,
  type MediuxApplication,
  type MediuxAsset,
} from "../lib/mediux";
import { calls } from "./harness";
import { renderAppWith, type ExtraRoute } from "./routes";

const WAIT = { timeout: 4000 };

async function openTitleArtwork(extra: ExtraRoute = () => undefined) {
  const rendered = renderAppWith("/metadata/artwork", extra);
  fireEvent.click(await screen.findByRole("button", { name: "Poster studio actions" }, WAIT));
  fireEvent.click(await screen.findByRole("menuitem", { name: "Title artwork…" }, WAIT));
  const drawer = await screen.findByRole("dialog", { name: "Title artwork" });
  return { ...rendered, drawer };
}

describe("MediUX sets in the Title artwork drawer", () => {
  it("opens MediUX from the Studio toolbar and returns focus to Artwork", async () => {
    renderAppWith("/metadata/artwork", () => undefined);
    const artwork = await screen.findByRole("button", { name: "Artwork" }, WAIT);
    artwork.focus();
    fireEvent.click(artwork);
    const drawer = await screen.findByRole("dialog", { name: "Title artwork" });
    expect(
      await within(drawer).findByRole("tab", { name: "MediUX Sets", selected: true }),
    ).toBeVisible();
    fireEvent.keyDown(drawer, { key: "Escape" });
    await waitFor(() => expect(artwork).toHaveFocus());
  });

  it("previews a set, applies the chosen images and restores the set", async () => {
    const { fake, drawer } = await openTitleArtwork();
    expect(await within(drawer).findByRole("tab", { name: "MediUX Sets" })).toHaveAttribute(
      "aria-selected",
      "true",
    );
    for (const tab of ["TMDB", "Plugins", "Upload"])
      expect(within(drawer).getByRole("tab", { name: tab })).toBeInTheDocument();

    fireEvent.click(await within(drawer).findByRole("button", { name: /by RedHeadJedi/ }, WAIT));
    const poster = await within(drawer).findByRole("checkbox", { name: "Apply Poster" }, WAIT);
    expect(poster).toBeChecked();
    expect(within(drawer).getByRole("checkbox", { name: "Apply ClearLogo" })).not.toBeChecked();
    fireEvent.click(within(drawer).getByRole("checkbox", { name: "Apply Backdrop" }));
    expect(within(drawer).getByRole("switch", { name: /Skip title\/logo overlays/ })).toBeChecked();

    fireEvent.click(within(drawer).getByRole("button", { name: "Apply set" }));
    await waitFor(() => expect(calls(fake, "POST", "/artwork/mediux/apply")).toHaveLength(1));
    const apply = calls(fake, "POST", "/artwork/mediux/apply")[0]!.body as {
      assetIds: string[];
      skipTitleOverlays: boolean;
    };
    expect(apply.skipTitleOverlays).toBe(true);
    expect(apply.assetIds).toContain("18492:poster");
    expect(apply.assetIds).not.toContain("18492:backdrop");
    expect(apply.assetIds).not.toContain("18492:logo");

    await within(drawer).findByRole("button", { name: "Restore previous artwork" }, WAIT);
    const notice = await within(drawer).findByText("MediUX set applied", {}, WAIT);
    expect(notice.closest('[role="status"]')).toBeVisible();
    expect(within(drawer).getByRole("button", { name: "Apply set" })).toBeVisible();
    expect(within(drawer).queryByRole("img", { name: "Current image for Poster" })).toBeNull();
    expect(within(drawer).getByRole("button", { name: "Restore previous Poster" })).toBeVisible();
    fireEvent.click(within(drawer).getByRole("button", { name: "Restore previous artwork" }));
    await waitFor(() =>
      expect(calls(fake, "POST", "/artwork/mediux/applications/pv1/revert").at(-1)?.body).toEqual({
        assetIds: [],
      }),
    );
    await waitFor(() =>
      expect(within(drawer).getByRole("button", { name: "Apply set" })).toBeEnabled(),
    );
    expect(within(drawer).getByRole("checkbox", { name: "Apply Poster" })).toBeChecked();
    expect(within(drawer).getByRole("checkbox", { name: "Apply Backdrop" })).not.toBeChecked();
  });

  it("shows art immediately, returns to the same gallery tile, and applies only one image", async () => {
    const { drawer, fake } = await openTitleArtwork();
    const view = within(drawer);
    const gallery = await view.findByRole("group", { name: "MediUX sets" }, WAIT);
    const first = within(gallery).getByRole("button", { name: /by RedHeadJedi/ });
    expect(within(gallery).getAllByRole("img").length).toBeGreaterThan(1);
    expect(calls(fake, "POST", "/artwork/mediux/preview")).toHaveLength(0);
    expect(view.queryByRole("button", { name: "Apply set" })).toBeNull();

    const scroller = drawer.querySelector<HTMLElement>(".artwork-drawer-scroll")!;
    scroller.scrollTop = 240;
    fireEvent.click(first);
    expect(view.getByRole("button", { name: "Back to gallery" })).toHaveFocus();
    expect(scroller.scrollTop).toBe(0);
    fireEvent.click(view.getByRole("button", { name: "Back to gallery" }));
    expect(first).toHaveFocus();
    expect(scroller.scrollTop).toBe(240);

    fireEvent.click(view.getByRole("button", { name: "Backdrops" }));
    expect(view.getByRole("button", { name: "Backdrops" })).toHaveAttribute("aria-pressed", "true");
    const backdrop = within(gallery).getByRole("button", { name: /by RedHeadJedi/ });
    fireEvent.click(backdrop);
    const image = await view.findByRole("checkbox", { name: "Apply Backdrop" }, WAIT);
    expect(image).toBeChecked();
    fireEvent.click(
      within(image.closest("li")!).getByRole("button", { name: "Use only this image" }),
    );
    await waitFor(
      () =>
        expect(calls(fake, "POST", "/artwork/mediux/apply")[0]?.body).toMatchObject({
          assetIds: ["18492:backdrop"],
          autoSync: false,
        }),
      WAIT,
    );
    await view.findByText("MediUX set applied", {}, WAIT);
    fireEvent.click(view.getByRole("button", { name: "Back to gallery" }));
    expect(within(gallery).getAllByRole("button")[0]).toHaveAccessibleName(/by RedHeadJedi/);
    expect(within(gallery).getByText("Applied")).toBeVisible();
  });

  it("loads the small provider rendition and swaps it for a credited gallery image", async () => {
    vi.stubGlobal("IntersectionObserver", undefined);
    try {
      const api = "/ether/api/artwork/mediux/thumbnails/movie/18492";
      const descriptor = "/artwork/mediux/thumbnails/movie/18492";
      const image = "/artwork/mediux/thumbnails/representative/fixture";
      const { drawer, fake } = await openTitleArtwork((_method, path, _body, query) => {
        if (path === "/artwork/mediux/sets") {
          return {
            sets: [
              {
                setId: "18492",
                setType: "movie",
                title: "The Salt Hours",
                creator: { username: "Set Author" },
                counts: {},
                thumbs: [
                  {
                    kind: "poster",
                    label: "Poster",
                    imageUrl: api,
                    describeUrl: api + "?describe=1",
                  },
                ],
              },
            ],
          };
        }
        if (path === descriptor && query.get("describe") === "1") {
          return {
            imageUrl: "/ether/api" + image,
            placeholderUrl: "/ether/api" + image + "?size=placeholder",
            creatorUsername: "Poster Artist",
          };
        }
        if (path === image) {
          return new Response("image", { headers: { "Content-Type": "image/png" } });
        }
      });
      const gallery = await within(drawer).findByRole("group", { name: "MediUX sets" }, WAIT);
      expect(
        await within(gallery).findByRole("button", { name: "The Salt Hours by Poster Artist" }),
      ).toBeVisible();
      expect(within(gallery).getByText("by Poster Artist")).toBeVisible();
      const finalImage = await within(gallery).findByRole("img", { name: "The Salt Hours" }, WAIT);
      expect(gallery.querySelector('img[aria-hidden="true"]')).toBeInTheDocument();
      fireEvent.load(finalImage);
      expect(gallery.querySelector('img[aria-hidden="true"]')).toBeNull();
      expect(calls(fake, "GET", descriptor)).toHaveLength(1);
      expect(calls(fake, "GET", image).map(({ path }) => path)).toEqual([
        image + "?size=placeholder",
        image,
      ]);
      expect(calls(fake, "POST", "/artwork/mediux/preview")).toHaveLength(0);
    } finally {
      vi.unstubAllGlobals();
    }
  });

  it("keeps distinct work and unknown identities while grouping identical poster-only sets", async () => {
    vi.stubGlobal("IntersectionObserver", undefined);
    try {
      const sets = [
        { id: "18492", name: "Set #18492", artworkId: "shared", counts: { poster: 1 } },
        { id: "20311", name: "Duplicate", artworkId: "shared", counts: { poster: 1 } },
        {
          id: "9921",
          name: "Complete",
          artworkId: "shared",
          counts: { poster: 1, seasonPosters: 22, titleCards: 1100 },
        },
        { id: "338", name: "With logo", artworkId: "shared", counts: { poster: 1, logo: 1 } },
        { id: "339", name: "Identity unknown", counts: { poster: 1 } },
        { id: "340", name: "Counts unknown", artworkId: "shared" },
      ];
      const base = "/artwork/mediux/thumbnails/movie";
      const { drawer, fake } = await openTitleArtwork((_method, path, _body, query) => {
        if (path === "/artwork/mediux/sets") {
          return {
            sets: sets.map(({ id, name }) => ({
              setId: id,
              setType: "movie",
              title: name,
              creator: { username: "Artist" },
              counts: {},
              thumbs: [
                {
                  kind: "poster",
                  label: "Poster",
                  imageUrl: "/ether/api" + base + "/" + id,
                  describeUrl: "/ether/api" + base + "/" + id + "?describe=1",
                },
              ],
            })),
          };
        }
        if (path.startsWith(base + "/")) {
          const set = sets.find(({ id }) => path.endsWith("/" + id));
          if (query.has("describe")) {
            return {
              imageUrl: "/ether/api" + path,
              artworkId: set?.artworkId,
              counts: set?.counts,
              creatorUsername: "Artist",
            };
          }
          return new Response("image", { headers: { "Content-Type": "image/png" } });
        }
      });
      const gallery = await within(drawer).findByRole("group", { name: "MediUX sets" }, WAIT);
      expect(await within(gallery).findByText("22 seasons, 1,100 episode cards")).toBeVisible();
      expect(
        within(gallery).getByRole("button", { name: "Complete by Artist" }),
      ).toHaveAccessibleDescription("22 seasons, 1,100 episode cards");
      expect(within(gallery).getByRole("button", { name: "With logo by Artist" })).toBeVisible();
      expect(
        within(gallery).getByRole("button", { name: "Identity unknown by Artist" }),
      ).toBeVisible();
      expect(
        within(gallery).getByRole("button", { name: "Counts unknown by Artist" }),
      ).toBeVisible();
      expect(within(gallery).queryByRole("button", { name: "Duplicate by Artist" })).toBeNull();
      expect(
        calls(fake, "GET", base).filter(({ path }) => path.endsWith("?describe=1")),
      ).toHaveLength(6);
      expect(calls(fake, "POST", "/artwork/mediux/preview")).toHaveLength(0);
      const unnamed = within(gallery).getAllByRole("button")[0]!;
      expect(unnamed).toHaveAccessibleName(/ by Artist$/);
      expect(unnamed).not.toHaveAccessibleName(/Set #/);
      const displayName = unnamed.getAttribute("aria-label")!;
      fireEvent.click(unnamed);
      expect(await within(drawer).findByRole("heading", { name: displayName })).toBeVisible();
      expect(calls(fake, "POST", "/artwork/mediux/preview")[0]?.body).toMatchObject({
        input: "18492",
      });
    } finally {
      vi.unstubAllGlobals();
    }
  });

  it("checks an applied set and selects changed assets for review without applying them", async () => {
    const updatedAsset = {
      id: "18492:poster",
      setId: "18492",
      targetLabel: "Updated Poster",
      kind: "poster",
      imageUrl: "data:image/png;base64,AA==",
      allowed: true,
      creator: { username: "Original Artist" },
    };
    const { drawer, fake } = await openTitleArtwork((method, path) => {
      if (method !== "POST" || !/^\/artwork\/mediux\/applications\/[^/]+\/sync$/.test(path)) return;
      return {
        preview: {
          previewId: "update-review",
          set: {
            setId: "18492",
            setType: "movie",
            title: "The Salt Hours",
            creator: { username: "RedHeadJedi" },
          },
          assets: [
            updatedAsset,
            {
              ...updatedAsset,
              id: "18492:backdrop",
              kind: "backdrop",
              targetLabel: "Unchanged Backdrop",
            },
          ],
          syncAvailable: true,
        },
        changed: 1,
        changedAssetIds: [updatedAsset.id],
        conflicts: [],
      };
    });
    const view = within(drawer);
    fireEvent.click(await view.findByRole("button", { name: /by RedHeadJedi/ }, WAIT));
    await view.findByRole("checkbox", { name: "Apply Poster" }, WAIT);
    fireEvent.click(view.getByRole("button", { name: "Apply set" }));
    fireEvent.click(await view.findByRole("button", { name: "Check for updates" }, WAIT));
    expect(await view.findByRole("checkbox", { name: "Apply Updated Poster" }, WAIT)).toBeChecked();
    expect(view.getByRole("checkbox", { name: "Apply Unchanged Backdrop" })).not.toBeChecked();
    expect(
      within(view.getByRole("checkbox", { name: "Apply Updated Poster" }).closest("li")!).getByText(
        "by Original Artist",
      ),
    ).toBeVisible();
    expect(calls(fake, "POST", "/artwork/mediux/apply")).toHaveLength(1);
    expect(view.queryByRole("switch", { name: /Auto-sync/ })).toBeNull();
  });

  it("shows the provider-specific unavailable state and retries the sets request", async () => {
    let searches = 0;
    const { drawer } = await openTitleArtwork((_method, path) => {
      if (path !== "/artwork/mediux/sets") return;
      if (++searches === 1)
        return Response.json({ error: { code: "upstream_unavailable" } }, { status: 503 });
    });
    const alert = await within(drawer).findByRole("alert", {}, WAIT);
    expect(within(alert).getByText("Can’t reach MediUX")).toBeVisible();
    expect(within(alert).queryByText("Something went wrong")).toBeNull();
    fireEvent.click(within(alert).getByRole("button", { name: "Retry" }));
    expect(await within(drawer).findByRole("button", { name: /by RedHeadJedi/ })).toBeVisible();
    expect(searches).toBe(2);
  });

  it("mounts and requests missing artwork only for an expanded season", async () => {
    vi.stubGlobal("IntersectionObserver", undefined);
    try {
      const imagePath = "/artwork/mediux/previews/long-show/images/";
      const asset = (id: string, season: number, reason?: string): MediuxAsset => ({
        id,
        targetLabel: id,
        setId: "18492",
        creator: { username: "RedHeadJedi" },
        kind: "title_card",
        seasonNumber: season,
        imageUrl: "/ether/api" + imagePath + id,
        allowed: !reason,
        reason,
      });
      const assets = [
        asset("Present", 1),
        asset("Ambiguous", 1, "ambiguous_target"),
        ...[1, 2, 3].flatMap((season) =>
          Array.from({ length: 15 }, (_, i) =>
            asset(`Missing-${season}-${i + 1}`, season, "not_in_library"),
          ),
        ),
      ];
      const { fake, drawer } = await openTitleArtwork((_method, path) => {
        if (path === "/artwork/mediux/preview")
          return {
            previewId: "long-show",
            set: { setId: "18492", setType: "show", creator: { username: "RedHeadJedi" } },
            assets,
            syncAvailable: true,
          };
        if (path.startsWith(imagePath))
          return new Response("image", { headers: { "Content-Type": "image/png" } });
      });
      const missingRequests = () => calls(fake, "GET", imagePath + "Missing-");
      fireEvent.click(await within(drawer).findByRole("button", { name: /by RedHeadJedi/ }, WAIT));
      const season1 = await within(drawer).findByRole("region", { name: "Season 1" }, WAIT);
      const season2 = within(drawer).getByRole("region", { name: "Season 2" });
      expect(within(season1).getByText("Matches more than one item")).toBeVisible();
      expect(within(season1).queryByText("Missing-1-1")).toBeNull();
      expect(missingRequests()).toHaveLength(0);
      fireEvent.click(within(season1).getByRole("button", { name: "Show 15 not in your library" }));
      expect(within(season1).getByRole("checkbox", { name: "Apply Missing-1-1" })).toBeDisabled();
      expect(within(season2).queryByText("Missing-2-1")).toBeNull();
      await waitFor(() => expect(missingRequests()).toHaveLength(15), WAIT);
      expect(missingRequests().every(({ path }) => path.startsWith(imagePath + "Missing-1-"))).toBe(
        true,
      );
      fireEvent.click(within(season1).getByRole("button", { name: "Hide 15 not in your library" }));
      expect(within(season1).queryByText("Missing-1-1")).toBeNull();
    } finally {
      vi.unstubAllGlobals();
    }
  });

  it("uses the returned application after restoring one image and syncing", async () => {
    const { drawer } = await openTitleArtwork();
    const inDrawer = within(drawer);
    fireEvent.click(await inDrawer.findByRole("button", { name: /by RedHeadJedi/ }, WAIT));
    expect(await inDrawer.findByRole("checkbox", { name: "Apply Poster" }, WAIT)).toBeChecked();
    expect(inDrawer.getByRole("checkbox", { name: "Apply Backdrop" })).toBeChecked();
    fireEvent.click(inDrawer.getByRole("button", { name: "Apply set" }));
    fireEvent.click(await inDrawer.findByRole("button", { name: "Restore previous Poster" }, WAIT));

    await waitFor(() => {
      expect(inDrawer.getByRole("button", { name: "Apply set" })).toBeEnabled();
      expect(inDrawer.getByRole("checkbox", { name: "Apply Poster" })).not.toBeChecked();
      expect(inDrawer.getByRole("checkbox", { name: "Apply Backdrop" })).toBeChecked();
    }, WAIT);
    expect(inDrawer.queryByRole("button", { name: "Restore previous Poster" })).toBeNull();
    fireEvent.click(inDrawer.getByRole("button", { name: "Check for updates" }));
    await inDrawer.findByText("Already up to date", {}, WAIT);
    await waitFor(
      () => expect(inDrawer.getByRole("button", { name: "Apply set" })).toBeEnabled(),
      WAIT,
    );
    expect(inDrawer.getByRole("checkbox", { name: "Apply Poster" })).not.toBeChecked();
    expect(inDrawer.getByRole("checkbox", { name: "Apply Backdrop" })).toBeChecked();
  });

  it("asks which kind of set a bare ID is before previewing an import", async () => {
    const { fake, drawer } = await openTitleArtwork();
    fireEvent.click(await within(drawer).findByRole("button", { name: "Import URL / YAML" }));
    fireEvent.change(within(drawer).getByLabelText("MediUX link, set ID, boxset ID or YAML"), {
      target: { value: "55555" },
    });
    fireEvent.click(within(drawer).getByRole("button", { name: "Preview set" }));
    fireEvent.click(await within(drawer).findByRole("button", { name: "Collection set" }, WAIT));
    await waitFor(() =>
      expect(calls(fake, "POST", "/artwork/mediux/preview").at(-1)?.body).toMatchObject({
        input: "55555",
        setType: "collection",
      }),
    );
    expect(await within(drawer).findByRole("button", { name: "Apply set" }, WAIT)).toBeEnabled();
  });

  it("marks the title logo Auto-skipped only when the server reports it", async () => {
    const { drawer } = await openTitleArtwork();
    fireEvent.click(await within(drawer).findByRole("button", { name: /by RedHeadJedi/ }, WAIT));
    await within(drawer).findByRole("checkbox", { name: "Apply Poster" }, WAIT);
    expect(screen.queryByText("Auto-skipped")).toBeNull();
    fireEvent.click(within(drawer).getByRole("button", { name: "Apply set" }));
    await within(drawer).findByRole("button", { name: "Restore previous artwork" }, WAIT);
    fireEvent.click(within(drawer).getByRole("button", { name: "Close" }));
    fireEvent.click(await screen.findByRole("tab", { name: /Layers/ }, WAIT));
    const skipped = (await screen.findAllByText("Auto-skipped", {}, WAIT))[0]!;
    const layer = skipped.closest("button")!;
    expect(
      within(layer).getByText("Skipped because this artwork already shows the title"),
    ).toBeVisible();
    expect(layer).toHaveAccessibleName(/Skipped because this artwork already shows the title/);
  });

  it("offers Poster, Season, Title Card and Backdrop formats beside the view modes", async () => {
    renderAppWith("/metadata/artwork", () => undefined);
    const formats = await screen.findByRole("group", { name: "Artwork format" }, WAIT);
    for (const name of ["Poster", "Season", "Title Card", "Backdrop"])
      expect(within(formats).getByRole("button", { name })).toBeInTheDocument();
    expect(within(formats).getByRole("button", { name: "Poster" })).toHaveAttribute(
      "aria-pressed",
      "true",
    );
    fireEvent.click(within(formats).getByRole("button", { name: "Backdrop" }));
    expect(within(formats).getByRole("button", { name: "Backdrop" })).toHaveAttribute(
      "aria-pressed",
      "true",
    );
    expect(screen.getByRole("group", { name: "Preview view" })).toBeInTheDocument();
  });

  it("splits the filter box into creator, language and text filters", () => {
    expect(parseSetFilter("textless")).toEqual({ language: "xx" });
    expect(parseSetFilter("@RedHeadJedi de")).toEqual({ creator: "RedHeadJedi", language: "de" });
    expect(parseSetFilter("minimal dark")).toEqual({ q: "minimal dark" });
  });

  it("shows owner text for MediUX error codes and keeps the typed body", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn(async () =>
        Response.json(
          {
            error: {
              code: "preview_expired",
              message: "preview 42 expired",
              details: { id: "42" },
            },
          },
          { status: 410 },
        ),
      ),
    );
    const err = await mediuxApi
      .apply({ previewId: "42", assetIds: [], autoSync: false, skipTitleOverlays: false })
      .catch((e: unknown) => e);
    vi.unstubAllGlobals();
    expect(err).toBeInstanceOf(ApiError);
    expect((err as ApiError).code).toBe("preview_expired");
    expect((err as ApiError).message).toBe(
      "This preview expired. Open the set again to refresh it.",
    );
  });

  it("keeps the newest record with an image in place, per set and per pasted YAML", () => {
    const app = (
      id: string,
      setId: string,
      appliedAt: string,
      status: "applied" | "reverted" | "edited_after" = "applied",
    ): MediuxApplication => ({
      id,
      setId,
      setType: "show",
      creator: { username: "c" },
      title: "t",
      appliedAt,
      autoSync: false,
      skipTitleOverlays: true,
      syncAvailable: setId !== "0",
      assets: [
        {
          assetId: `${id}:p`,
          kind: "poster",
          targetKey: "k",
          targetLabel: "P",
          imageUrl: "",
          status,
        },
      ],
    });
    const current = currentApplications([
      app("new", "7", "2026-12-21T12:05:00Z"),
      app("old", "7", "2026-12-21T12:00:00Z"),
      app("gone", "8", "2026-12-21T12:09:00Z", "reverted"),
      app("y1", "0", "2026-12-21T12:01:00Z"),
      app("y2", "0", "2026-12-21T12:02:00Z"),
    ]);
    expect(current.get("show:7")?.id).toBe("new");
    expect(current.has("show:8")).toBe(false);
    expect([...current.keys()].filter((k) => k.startsWith("yaml:"))).toEqual([
      "yaml:y1",
      "yaml:y2",
    ]);
    const fallback = currentApplications([
      app("old", "7", "2026-12-21T12:00:00Z"),
      app("new", "7", "2026-12-21T12:05:00Z", "reverted"),
    ]);
    expect(fallback.get("show:7")?.id).toBe("old");
    // Newest first from the server, so the first of two equal times is current.
    const tie = currentApplications([
      app("second", "7", "2026-12-21T12:00:00Z"),
      app("first", "7", "2026-12-21T12:00:00Z"),
    ]);
    expect(tie.get("show:7")?.id).toBe("second");
    expect(currentApplications([app("x", "7", "2026-12-21T12:00:00Z", "edited_after")]).size).toBe(
      0,
    );
  });

  it("chooses one image per slot when a set offers duplicates", () => {
    const asset = (id: string, kind: MediuxAsset["kind"], seasonNumber?: number): MediuxAsset => ({
      id,
      setId: "1",
      kind,
      targetKey: "k",
      targetLabel: id,
      imageUrl: "",
      allowed: true,
      seasonNumber,
    });
    const assets = [
      asset("p1", "poster"),
      asset("p2", "poster"),
      asset("s1a", "season_poster", 1),
      asset("s1b", "season_poster", 1),
      asset("s2", "season_poster", 2),
    ];
    expect([
      ...onePerSlot(
        assets,
        assets.map((a) => a.id),
      ),
    ]).toEqual(["p1", "s1a", "s2"]);
    expect([...onePerSlot(assets, ["p1", "p2"], new Set(["p2"]))]).toEqual(["p2"]);
  });

  it("shows a fully restored set as not applied, with nothing to restore or sync", async () => {
    const { fake, drawer } = await openTitleArtwork();
    fireEvent.click(await within(drawer).findByRole("button", { name: /by RedHeadJedi/ }, WAIT));
    await within(drawer).findByRole("checkbox", { name: "Apply Poster" }, WAIT);
    fireEvent.click(within(drawer).getByRole("button", { name: "Apply set" }));
    await within(drawer).findByRole("button", { name: "Restore previous artwork" }, WAIT);
    expect(within(drawer).getByRole("button", { name: "Check for updates" })).toBeEnabled();

    fireEvent.click(within(drawer).getByRole("button", { name: "Restore previous artwork" }));
    await waitFor(() =>
      expect(calls(fake, "POST", "/artwork/mediux/applications/pv1/revert")).toHaveLength(1),
    );
    await waitFor(() => expect(within(drawer).queryByText(/^Applied/)).toBeNull(), WAIT);
    expect(within(drawer).queryByRole("button", { name: "Check for updates" })).toBeNull();
    expect(within(drawer).queryByRole("button", { name: "Restore previous artwork" })).toBeNull();
  });

  it("keeps each pasted YAML application as its own card and never previews set 0", async () => {
    const { fake, drawer } = await openTitleArtwork();
    // Different images, so both records stay in place.
    for (const [id, skip] of [
      ["31415", "Backdrop"],
      ["27182", "Poster"],
    ] as const) {
      fireEvent.click(await within(drawer).findByRole("button", { name: "Import URL / YAML" }));
      fireEvent.change(
        await within(drawer).findByLabelText("MediUX link, set ID, boxset ID or YAML"),
        { target: { value: `show:\n  ${id}:\n    url_poster: x` } },
      );
      fireEvent.click(within(drawer).getByRole("button", { name: "Preview set" }));
      const apply = await within(drawer).findByRole("button", { name: "Apply set" }, WAIT);
      await waitFor(() => expect(apply).toBeEnabled(), WAIT);
      expect(within(drawer).queryByRole("switch", { name: /Auto-sync/ })).toBeNull();
      fireEvent.click(within(drawer).getByRole("checkbox", { name: `Apply ${skip}` }));
      fireEvent.click(apply);
      await waitFor(
        () => expect(within(drawer).getByText(/Pasted YAML isn't kept/)).toBeVisible(),
        WAIT,
      );
    }
    expect(within(drawer).getByRole("button", { name: "Apply set" })).toBeDisabled();
    fireEvent.click(within(drawer).getByRole("button", { name: "Back to gallery" }));
    const cards = within(drawer).getAllByText("Applied");
    expect(cards).toHaveLength(2);

    const previews = calls(fake, "POST", "/artwork/mediux/preview").length;
    fireEvent.click(within(drawer).getAllByRole("button", { name: /by MediUX creator/ })[1]!);
    expect(await within(drawer).findByText(/Pasted YAML isn't kept/, {}, WAIT)).toBeInTheDocument();
    expect(calls(fake, "POST", "/artwork/mediux/preview")).toHaveLength(previews);
    expect(within(drawer).getByRole("button", { name: "Restore previous artwork" })).toBeEnabled();
  });

  it("applies, restores, applies again and changes the selection without closing the card", async () => {
    const { fake, drawer } = await openTitleArtwork();
    const applies = () => calls(fake, "POST", "/artwork/mediux/apply");
    const button = (name: string) => within(drawer).getByRole("button", { name });
    const ready = (name: string) => waitFor(() => expect(button(name)).toBeEnabled(), WAIT);
    const applied = () =>
      within(drawer).queryByRole("button", { name: "Restore previous artwork" });

    fireEvent.click(await within(drawer).findByRole("button", { name: /by RedHeadJedi/ }, WAIT));
    await ready("Apply set");
    fireEvent.click(button("Apply set"));
    await waitFor(() => expect(applied()).toBeInTheDocument(), WAIT);
    await ready("Restore previous artwork");
    fireEvent.click(button("Restore previous artwork"));
    await waitFor(() => expect(applied()).toBeNull(), WAIT);

    // Same choice again: a reused preview would return the restored record.
    await ready("Apply set");
    fireEvent.click(button("Apply set"));
    await waitFor(() => expect(applied()).toBeInTheDocument(), WAIT);

    // A different choice: a reused preview would be refused with 409.
    await ready("Apply set");
    fireEvent.click(within(drawer).getByRole("checkbox", { name: "Apply Backdrop" }));
    fireEvent.click(button("Apply set"));
    await waitFor(() => expect(applies()).toHaveLength(3), WAIT);
    await ready("Apply set");
    expect(within(drawer).queryByRole("alert")).toBeNull();
    expect(within(drawer).getByRole("checkbox", { name: "Apply Backdrop" })).not.toBeChecked();
    expect(applied()).toBeInTheDocument();

    const bodies = applies().map((c) => c.body as { previewId: string; assetIds: string[] });
    expect(new Set(bodies.map((b) => b.previewId)).size).toBe(3);
    expect(bodies[1]!.assetIds).toEqual(bodies[0]!.assetIds);
    expect(bodies[2]!.assetIds).not.toContain("18492:backdrop");
  });

  it("gets a fresh preview after a conflict and leaves the changed image unticked", async () => {
    const { fake, drawer } = await openTitleArtwork();
    fireEvent.click(await within(drawer).findByRole("button", { name: /by RedHeadJedi/ }, WAIT));
    const apply = () => within(drawer).getByRole("button", { name: "Apply set" });
    await waitFor(() => expect(apply()).toBeEnabled(), WAIT);
    // Someone else changes the poster after this preview.
    const targetKey = (
      calls(fake, "POST", "/artwork/mediux/preview")[0]!.body as {
        targetKey: string;
      }
    ).targetKey;
    const other = await mediuxApi.preview({ targetKey, input: "20311", setType: "movie" });
    await mediuxApi.apply({
      previewId: other.previewId,
      assetIds: ["20311:poster"],
      autoSync: false,
      skipTitleOverlays: true,
    });
    fireEvent.click(apply());
    expect(await within(drawer).findByRole("alert", {}, WAIT)).toHaveTextContent(
      /1 image changed after you previewed it/,
    );
    await waitFor(() => expect(apply()).toBeEnabled(), WAIT);
    expect(within(drawer).getByRole("checkbox", { name: "Apply Poster" })).not.toBeChecked();
    expect(within(drawer).getByRole("checkbox", { name: "Apply Backdrop" })).toBeChecked();
    fireEvent.click(apply());
    // Both sets are in place now: the other poster and this backdrop.
    await within(drawer).findByText("MediUX set applied", {}, WAIT);
    fireEvent.click(within(drawer).getByRole("button", { name: "Back to gallery" }));
    const gallery = within(drawer).getByRole("group", { name: "MediUX sets" });
    await waitFor(() => expect(within(gallery).getAllByText("Applied")).toHaveLength(2), WAIT);
  });
});
