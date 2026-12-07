import { fireEvent, screen, waitFor, within } from "@testing-library/react";
import { describe, expect, it } from "vitest";
import type { createFakeServer } from "../mock/server";
import { calls, renderApp } from "./harness";

const WAIT = { timeout: 4000 };

async function choose(label: string, option: string | RegExp) {
  fireEvent.click(screen.getByRole("button", { name: label }));
  fireEvent.click(await screen.findByRole("option", { name: option }));
}

/** Open the release search for a catalogue title through the title picker. */
async function pickTitle(title: string) {
  fireEvent.change(await screen.findByLabelText("Search titles", {}, WAIT), {
    target: { value: title },
  });
  const results = await screen.findByRole("list", { name: "Search results" }, WAIT);
  fireEvent.click(within(results).getAllByRole("button", { name: new RegExp(title) })[0]!);
}

describe("Release search", () => {
  it("ranks a movie's releases as playback would and pins one with a note", async () => {
    const { fake } = renderApp("/releases/pinned");
    const movie = fake.catalog.filter((t) => t.type === "movie")[3]!;
    await pickTitle(movie.title);
    expect(
      await screen.findByRole(
        "region",
        { name: `Releases for ${movie.title} (${movie.year})` },
        WAIT,
      ),
    ).toBeInTheDocument();
    expect(await screen.findByText("above profile max resolution", {}, WAIT)).toBeInTheDocument();
    expect(screen.getByText("cam not allowed")).toBeInTheDocument();
    expect(screen.getByText("Choose this 3D copy in Play Version.")).toBeInTheDocument();
    expect(screen.getByText("Plays first")).toBeInTheDocument();
    expect(calls(fake, "POST", `/releases/search?key=${movie.key}`)).toHaveLength(1);

    const menus = screen.getAllByRole("button", { name: /^Actions for / });
    fireEvent.click(menus[1]!);
    fireEvent.click(await screen.findByRole("menuitem", { name: "Pin to this title" }));
    const drawer = await screen.findByRole("dialog", { name: "Pin release" });
    fireEvent.change(within(drawer).getByLabelText("Note"), { target: { value: "best mix" } });
    fireEvent.click(within(drawer).getByRole("button", { name: "Pin release" }));
    await waitFor(() => expect(calls(fake, "POST", "/releases/pins")).toHaveLength(1));
    expect(calls(fake, "POST", "/releases/pins")[0]!.body).toMatchObject({
      key: movie.key,
      releaseId: `${movie.key}-r2`,
      note: "best mix",
    });
    expect(await screen.findByText("Pinned release", {}, WAIT)).toBeInTheDocument();
    // The note shows on the search result and in the pinned list below,
    // which refreshes as soon as the pin is saved.
    await waitFor(() => expect(screen.getAllByText("best mix")).toHaveLength(2));
  });

  it("pins a release as a preference with fallback", async () => {
    const { fake } = renderApp("/releases/pinned");
    const movie = fake.catalog.filter((t) => t.type === "movie")[3]!;
    await pickTitle(movie.title);
    await screen.findByText("Plays first", {}, WAIT);
    const menus = screen.getAllByRole("button", { name: /^Actions for / });
    fireEvent.click(menus[1]!);
    fireEvent.click(await screen.findByRole("menuitem", { name: "Pin to this title" }));
    const drawer = await screen.findByRole("dialog", { name: "Pin release" });
    // Strict is the default.
    expect(within(drawer).getByRole("button", { name: "Mode" })).toHaveTextContent("Strict");
    expect(within(drawer).getByText(/Auto playback stops/)).toBeInTheDocument();
    fireEvent.click(within(drawer).getByRole("button", { name: "Mode" }));
    fireEvent.click(await screen.findByRole("option", { name: "Prefer, with fallback" }));
    expect(await within(drawer).findByText(/picks the next best release/)).toBeInTheDocument();
    fireEvent.click(within(drawer).getByRole("button", { name: "Pin release" }));
    await waitFor(() => expect(calls(fake, "POST", "/releases/pins")).toHaveLength(1));
    expect(calls(fake, "POST", "/releases/pins")[0]!.body).toMatchObject({
      key: movie.key,
      releaseId: `${movie.key}-r2`,
      fallback: true,
    });
    // The search result and the pinned list both show the mode.
    await waitFor(
      () => expect(screen.getAllByText("Prefer, with fallback").length).toBeGreaterThanOrEqual(2),
      WAIT,
    );
  });

  it("pins a release by info hash and reports when a check cannot find it", async () => {
    const { fake } = renderApp("/releases/pinned");
    const movie = fake.catalog.filter((t) => t.type === "movie")[3]!;
    await pickTitle(movie.title);
    await screen.findByText("Plays first", {}, WAIT);

    fireEvent.click(screen.getByRole("button", { name: "Pin by info hash" }));
    const drawer = await screen.findByRole("dialog", { name: "Pin by info hash" });
    const saveBtn = within(drawer).getByRole("button", { name: "Pin release" });
    expect(saveBtn).toBeDisabled();

    fireEvent.change(within(drawer).getByLabelText("Info hash"), {
      target: { value: "https://example.com/bad.torrent" },
    });
    expect(saveBtn).toBeDisabled();

    const hash = "deadbeef0123456789abcdef0123456789abcdef";
    const magnet = `magnet:?dn=${"Long+movie+name+".repeat(6)}&xt=urn%3Abtih%3A${hash}`;
    fireEvent.change(within(drawer).getByLabelText("Info hash"), { target: { value: magnet } });
    fireEvent.change(within(drawer).getByLabelText("Release name"), {
      target: { value: "Held.Movie.2024.2160p.WEB-DL" },
    });
    expect(saveBtn).toBeEnabled();
    fireEvent.click(saveBtn);

    await waitFor(() => expect(calls(fake, "POST", "/releases/pins")).toHaveLength(1));
    expect(calls(fake, "POST", "/releases/pins")[0]!.body).toMatchObject({
      key: movie.key,
      infoHash: magnet,
      name: "Held.Movie.2024.2160p.WEB-DL",
    });
    expect(await screen.findByText("Pinned release", {}, WAIT)).toBeInTheDocument();

    fireEvent.click(
      screen.getByRole("button", {
        name: `Check health of the pin for ${movie.title} (${movie.year})`,
      }),
    );
    await waitFor(() => expect(calls(fake, "POST", "/releases/health")).toHaveLength(1));
    expect(await screen.findByText("Check failed", {}, WAIT)).toBeInTheDocument();
    expect((await screen.findAllByText(/release not available/, {}, WAIT)).length).toBeGreaterThan(
      0,
    );
  });

  it("blocks a release with a reason and searches again without the cache", async () => {
    const { fake } = renderApp("/releases/pinned");
    const movie = fake.catalog.filter((t) => t.type === "movie")[4]!;
    await pickTitle(movie.title);
    await screen.findByText("Plays first", {}, WAIT);
    fireEvent.click(screen.getAllByRole("button", { name: /^Actions for / })[0]!);
    fireEvent.click(await screen.findByRole("menuitem", { name: "Block…" }));
    fireEvent.change(await screen.findByLabelText("Reason"), { target: { value: "dubbed" } });
    fireEvent.click(screen.getByRole("button", { name: "Block" }));
    await waitFor(() => expect(calls(fake, "POST", "/releases/blocklist")).toHaveLength(1));
    expect(calls(fake, "POST", "/releases/blocklist")[0]!.body).toMatchObject({
      releaseId: `${movie.key}-r1`,
      key: movie.key,
      reason: "dubbed",
    });
    expect(await screen.findByText("marked bad", {}, WAIT)).toBeInTheDocument();

    fireEvent.click(screen.getByRole("button", { name: /Search again/ }));
    await waitFor(() => expect(calls(fake, "POST", "/releases/forget")).toHaveLength(1));
    expect(calls(fake, "POST", "/releases/forget")[0]!.body).toEqual({ key: movie.key });
    await waitFor(() =>
      expect(calls(fake, "POST", "/releases/search").some((c) => c.path.includes("fresh=1"))).toBe(
        true,
      ),
    );
  });

  it("ranks with another profile and reports a failed health check", async () => {
    const { fake } = renderApp("/releases/pinned");
    const movie = fake.catalog.filter((t) => t.type === "movie")[5]!;
    await pickTitle(movie.title);
    await screen.findByText("Plays first", {}, WAIT);
    await choose("Release profile", "No profile limits");
    await waitFor(() =>
      expect(
        calls(fake, "POST", "/releases/search").some((c) => c.path.includes("profile=none")),
      ).toBe(true),
    );
    await waitFor(() => expect(screen.queryByText("above profile max resolution")).toBeNull());
    const menus = screen.getAllByRole("button", { name: /^Actions for .*YTS/ });
    fireEvent.click(menus[0]!);
    fireEvent.click(await screen.findByRole("menuitem", { name: "Check health" }));
    await waitFor(() => expect(calls(fake, "POST", "/releases/health")).toHaveLength(1));
    // A definitive failure is blocklisted, so the release now reads as blocked.
    expect(await screen.findByText("marked bad", {}, WAIT)).toBeInTheDocument();
    expect(screen.getAllByText("Blocked").length).toBeGreaterThan(0);
  });

  it("finds an episode through its show and season", async () => {
    const { fake } = renderApp("/releases/pinned");
    const show = fake.catalog.find((t) => t.type === "show")!;
    await pickTitle(show.title);
    await waitFor(() => expect(screen.getByRole("button", { name: "Season" })).toBeEnabled(), WAIT);
    await choose("Season", "Season 1");
    await waitFor(
      () => expect(screen.getByRole("button", { name: "Episode" })).toBeEnabled(),
      WAIT,
    );
    await choose("Episode", /^E02 /);
    await waitFor(() =>
      expect(calls(fake, "POST", `/releases/search?key=${show.key}.s1.e2`)).toHaveLength(1),
    );
    expect(
      await screen.findByRole(
        "region",
        { name: new RegExp(`Releases for ${show.title} S01E02`) },
        WAIT,
      ),
    ).toBeInTheDocument();
  });

  it("pins a release for every episode in a season from best candidates or a season pack", async () => {
    const { fake } = renderApp("/releases/pinned");
    const show = fake.catalog.find((t) => t.type === "show")!;
    await pickTitle(show.title);
    await waitFor(() => expect(screen.getByRole("button", { name: "Season" })).toBeEnabled(), WAIT);
    await choose("Season", "Season 1");

    const bulkBtn = await screen.findByRole(
      "button",
      { name: "Pin a release for every episode" },
      WAIT,
    );
    await waitFor(() => expect(bulkBtn).toBeEnabled(), WAIT);
    fireEvent.click(bulkBtn);

    const drawer = await screen.findByRole(
      "dialog",
      { name: "Pin a release for every episode" },
      WAIT,
    );
    await within(drawer).findByText("E01 · Chapter 1", {}, WAIT);
    expect(calls(fake, "POST", `/releases/season?key=${show.key}.s1`)).toHaveLength(1);

    // Switch from per-episode best candidates to the discovered season pack.
    fireEvent.click(within(drawer).getByRole("button", { name: "Release source" }));
    fireEvent.click(await screen.findByRole("option", { name: /^Season pack · / }));
    expect(await within(drawer).findByText(/Covers \d+ episodes/)).toBeInTheDocument();

    fireEvent.change(within(drawer).getByLabelText("Note"), {
      target: { value: "Blu-ray pack for Season 1" },
    });
    fireEvent.click(within(drawer).getByRole("button", { name: /^Pin \d+ episodes$/ }));

    await waitFor(() => expect(calls(fake, "POST", "/releases/pins/batch")).toHaveLength(1));
    const batchBody = calls(fake, "POST", "/releases/pins/batch")[0]!.body as {
      note: string;
      pins: { key: string; releaseId: string }[];
    };
    expect(batchBody.note).toBe("Blu-ray pack for Season 1");
    expect(batchBody.pins.length).toBeGreaterThanOrEqual(6);
    expect(batchBody.pins[0]).toEqual({
      key: `${show.key}.s1.e1`,
      releaseId: `${show.key}.s1.e1-pack0`,
    });
    expect(batchBody.pins[1]).toEqual({
      key: `${show.key}.s1.e2`,
      releaseId: `${show.key}.s1.e2-pack0`,
    });

    // The pinned episodes appear immediately in the Pinned table below.
    expect(
      await screen.findByRole("link", { name: `${show.title} S01E01` }, WAIT),
    ).toBeInTheDocument();
  });
  it("pins a season as preferences with fallback", async () => {
    const { fake } = renderApp("/releases/pinned");
    const show = fake.catalog.find((t) => t.type === "show")!;
    await pickTitle(show.title);
    await waitFor(() => expect(screen.getByRole("button", { name: "Season" })).toBeEnabled(), WAIT);
    await choose("Season", "Season 1");
    const bulkBtn = await screen.findByRole(
      "button",
      { name: "Pin a release for every episode" },
      WAIT,
    );
    await waitFor(() => expect(bulkBtn).toBeEnabled(), WAIT);
    fireEvent.click(bulkBtn);
    const drawer = await screen.findByRole(
      "dialog",
      { name: "Pin a release for every episode" },
      WAIT,
    );
    await within(drawer).findByText("E01 · Chapter 1", {}, WAIT);
    expect(within(drawer).getByRole("button", { name: "Mode" })).toHaveTextContent("Strict");
    fireEvent.click(within(drawer).getByRole("button", { name: "Mode" }));
    fireEvent.click(await screen.findByRole("option", { name: "Prefer, with fallback" }));
    fireEvent.click(within(drawer).getByRole("button", { name: /^Pin \d+ episodes$/ }));
    await waitFor(() => expect(calls(fake, "POST", "/releases/pins/batch")).toHaveLength(1));
    expect(calls(fake, "POST", "/releases/pins/batch")[0]!.body).toMatchObject({ fallback: true });
  });
});

describe("Pinned releases", () => {
  it("lists pins with their last status and unpins one", async () => {
    const { fake } = renderApp("/releases/pinned");
    const movie = fake.catalog.filter((t) => t.type === "movie")[0]!;
    const name = `${movie.title} (${movie.year})`;
    expect(await screen.findByRole("link", { name }, WAIT)).toHaveAttribute(
      "href",
      `/releases/pinned?key=${movie.key}&title=${encodeURIComponent(name)}`,
    );
    expect(screen.getByText("Playing")).toBeInTheDocument();
    expect(screen.getByText("The only encode with the original mix")).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: `Unpin ${name}` }));
    fireEvent.click(await screen.findByRole("button", { name: "Unpin" }));
    await waitFor(() =>
      expect(calls(fake, "DELETE", `/releases/pins/${movie.key}`)).toHaveLength(1),
    );
    expect(await screen.findByText("No pinned releases", {}, WAIT)).toBeInTheDocument();
  });
  it("shows each pin's mode and why a preference fell back", async () => {
    const { fake } = renderApp("/releases/pinned", {}, (f) => {
      const movie = f.catalog.filter((t) => t.type === "movie")[0]!;
      const pin = f.releaseConsole.pins.get(movie.key)!;
      f.releaseConsole.pins.set(movie.key, {
        ...pin,
        fallback: true,
        lastStatus: "unhealthy",
        lastReason: "missing articles",
      });
    });
    const movie = fake.catalog.filter((t) => t.type === "movie")[0]!;
    expect(
      await screen.findByRole("link", { name: `${movie.title} (${movie.year})` }, WAIT),
    ).toBeInTheDocument();
    expect(screen.getByRole("columnheader", { name: "Mode" })).toBeInTheDocument();
    expect(screen.getByText("Prefer, with fallback")).toBeInTheDocument();
    expect(screen.getByText("missing articles")).toBeInTheDocument();
  });
  it("shows the daily debrid check of preferred torrent pins only while it is on", async () => {
    // The server marks the pins it checks only while the check is on.
    const setup = (on: boolean) => (f: ReturnType<typeof createFakeServer>) => {
      const [movie, other] = f.catalog.filter((t) => t.type === "movie");
      const pin = f.releaseConsole.pins.get(movie!.key)!;
      f.releaseConsole.pins.set(movie!.key, {
        ...pin,
        fallback: true,
        ...(on
          ? {
              upkeep: true,
              upkeepStatus: "missing" as const,
              upkeepCheckedAt: new Date(Date.now() - 3 * 3600_000).toISOString(),
            }
          : {}),
      });
      f.releaseConsole.pins.set(other!.key, {
        ...pin,
        titleKey: other!.key,
        titleName: `${other!.title} (${other!.year})`,
        fallback: true,
        ...(on ? { upkeep: true } : {}),
      });
    };
    const off = renderApp("/releases/pinned", {}, setup(false));
    expect((await screen.findAllByText("Prefer, with fallback", {}, WAIT)).length).toBe(2);
    expect(screen.queryByText("Missing")).not.toBeInTheDocument();
    expect(screen.queryByText("Not checked yet")).not.toBeInTheDocument();
    off.unmount();
    renderApp("/releases/pinned", {}, setup(true));
    expect(await screen.findByText("Missing", {}, WAIT)).toBeInTheDocument();
    expect(screen.getByText("Not checked yet")).toBeInTheDocument();
  });
});

describe("Blocklist", () => {
  it("filters by source and unblocks a release", async () => {
    const { fake } = renderApp("/releases/blocklist");
    expect(await screen.findByText("health: missing articles", {}, WAIT)).toBeInTheDocument();
    expect(screen.getByText("Wrong audio language")).toBeInTheDocument();
    await choose("Source", "Blocked by you");
    await waitFor(() =>
      expect(calls(fake, "GET", "/releases/blocklist?source=owner")).toHaveLength(1),
    );
    await waitFor(() => expect(screen.queryByText("health: missing articles")).toBeNull());
    const unblock = screen.getByRole("button", { name: /^Unblock / });
    fireEvent.click(unblock);
    await waitFor(() => expect(calls(fake, "DELETE", "/releases/blocklist/")).toHaveLength(1));
    expect(await screen.findByText("Nothing matches", {}, WAIT)).toBeInTheDocument();
  });
});

describe("Release history", () => {
  it("lists decisions newest first and explains one in a drawer", async () => {
    const { fake } = renderApp("/releases/history");
    const movies = fake.catalog.filter((t) => t.type === "movie");
    const first = `${movies[0]!.title} (${movies[0]!.year})`;
    fireEvent.click(await screen.findByText(first, {}, WAIT));
    const drawer = await screen.findByRole("dialog", { name: first });
    expect(
      await within(drawer).findByText("above profile max resolution", {}, WAIT),
    ).toBeInTheDocument();
    expect(within(drawer).getAllByText("Picked").length).toBeGreaterThan(0);
    expect(within(drawer).getAllByText("Auto").length).toBeGreaterThan(0);
    expect(within(drawer).getAllByText("Pinned").length).toBeGreaterThan(0);
    expect(calls(fake, "GET", "/releases/history/1")).toHaveLength(1);
    expect(screen.getAllByText("Failover").length).toBeGreaterThan(0);
    const searchLink = within(drawer).getByRole("link", { name: "Search releases for this title" });
    expect(searchLink).toHaveAttribute(
      "href",
      `/releases/pinned?key=${movies[0]!.key}&title=${encodeURIComponent(first)}`,
    );
    fireEvent.click(searchLink);
    expect(
      await screen.findByRole(
        "region",
        { name: new RegExp(`Releases for ${movies[0]!.title}`) },
        WAIT,
      ),
    ).toBeInTheDocument();
  });

  it("does not keep a /releases/search page", async () => {
    const { fake } = renderApp("/releases/search?key=1000000000000550&title=Fight%20Club%20(1999)");
    expect(await screen.findByRole("tab", { name: "Profiles" }, WAIT)).toBeInTheDocument();
    expect(calls(fake, "POST", "/releases/search?key=1000000000000550")).toHaveLength(0);
  });
});
