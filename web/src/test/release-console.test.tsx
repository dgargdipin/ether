import { fireEvent, screen, waitFor, within } from "@testing-library/react";
import { describe, expect, it } from "vitest";
import { buildCatalog } from "../mock/data";
import { releaseTitleHref } from "../pages/libraries/browser/releaseTitleHref";
import type { createFakeServer } from "../mock/server";
import { calls, renderApp } from "./harness";
import { renderAppWith } from "./routes";

const WAIT = { timeout: 4000 };

async function choose(label: string, option: string | RegExp) {
  fireEvent.click(screen.getByRole("button", { name: label }));
  fireEvent.click(await screen.findByRole("option", { name: option }));
}

const catalog = buildCatalog();
const movies = catalog.filter((title) => title.type === "movie");
const show = catalog.find((title) => title.type === "show")!;

function renderShow() {
  return renderAppWith(`/libraries/2?title=${show.key}`, (method, path) => {
    if (method === "POST" && path === `/catalog/title/${show.key}/schedule`) {
      return { seasons: [{ season: 1, title: "Season 1", episodes: 8, aired: 8 }], episodes: [] };
    }
  });
}

async function openSeason() {
  const drawer = await screen.findByRole("dialog", { name: show.title }, WAIT);
  fireEvent.click(within(drawer).getByRole("tab", { name: "Episodes" }));
  fireEvent.click(await within(drawer).findByRole("tab", { name: /^Season 1/ }, WAIT));
}

describe("Release search", () => {
  it("ranks a movie's releases as playback would and pins one with a note", async () => {
    const movie = movies[3]!;
    const { fake } = renderApp(releaseTitleHref(movie.key));
    expect(
      await screen.findByRole("region", { name: "What Ether would play" }, WAIT),
    ).toBeInTheDocument();
    expect(await screen.findByText("above profile max resolution", {}, WAIT)).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: "Show more" }));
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
    expect(await screen.findByText("best mix", {}, WAIT)).toBeInTheDocument();
  });

  it("pins a release as a preference with fallback", async () => {
    const movie = movies[3]!;
    const { fake } = renderApp(releaseTitleHref(movie.key));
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
    expect(await screen.findByText("Prefer, with fallback", {}, WAIT)).toBeInTheDocument();
  });

  it("pins a release by info hash and reports when a check cannot find it", async () => {
    const movie = movies[3]!;
    const { fake } = renderApp(releaseTitleHref(movie.key));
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

    const pinRow = screen.getByText("Pinned release").closest(".catalog-release") as HTMLElement;
    const check = within(pinRow).queryByRole("button", { name: "Check health" });
    if (check) {
      fireEvent.click(check);
    } else {
      fireEvent.click(screen.getByRole("button", { name: /^Actions for Held[.]Movie/ }));
      fireEvent.click(await screen.findByRole("menuitem", { name: "Check health" }));
    }
    await waitFor(() => expect(calls(fake, "POST", "/releases/health")).toHaveLength(1));
    expect((await screen.findAllByText("Check failed", {}, WAIT)).length).toBeGreaterThan(0);
    expect((await screen.findAllByText(/release not available/, {}, WAIT)).length).toBeGreaterThan(
      0,
    );
  });

  it("blocks a release with a reason and searches again without the cache", async () => {
    const movie = movies[4]!;
    const { fake } = renderApp(releaseTitleHref(movie.key));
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
    const movie = movies[5]!;
    const { fake } = renderApp(releaseTitleHref(movie.key));
    await screen.findByText("Plays first", {}, WAIT);
    await choose("Release profile", "No profile limits");
    await waitFor(() =>
      expect(
        calls(fake, "POST", "/releases/search").some((c) => c.path.includes("profile=none")),
      ).toBe(true),
    );
    await waitFor(() => expect(screen.queryByText("above profile max resolution")).toBeNull());
    fireEvent.change(screen.getByRole("searchbox", { name: "Filter releases" }), {
      target: { value: "YTS" },
    });
    const menus = screen.getAllByRole("button", { name: /^Actions for .*YTS/ });
    fireEvent.click(menus[0]!);
    fireEvent.click(await screen.findByRole("menuitem", { name: "Check health" }));
    await waitFor(() => expect(calls(fake, "POST", "/releases/health")).toHaveLength(1));
    // A definitive failure is blocklisted, so the release now reads as blocked.
    expect(await screen.findByText("marked bad", {}, WAIT)).toBeInTheDocument();
    expect(screen.getAllByText("Blocked").length).toBeGreaterThan(0);
  });

  it("opens a linked episode in its show's Availability tab", async () => {
    const key = `${show.key}.s1.e2`;
    const { fake } = renderApp(releaseTitleHref(key));
    const drawer = await screen.findByRole("dialog", { name: show.title }, WAIT);
    expect(within(drawer).getByRole("tab", { name: "Availability" })).toHaveAttribute(
      "aria-selected",
      "true",
    );
    await waitFor(() => expect(calls(fake, "POST", `/releases/search?key=${key}`)).toHaveLength(1));
  });

  it("pins a release for every episode in a season from best candidates or a season pack", async () => {
    const { fake } = renderShow();
    await openSeason();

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
    expect(within(drawer).getByRole("status")).toHaveTextContent("Some sources did not finish.");
    expect(calls(fake, "POST", `/releases/season?show=${show.key}&season=1`)).toHaveLength(1);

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
  });
  it("pins a season as preferences with fallback", async () => {
    const { fake } = renderShow();
    await openSeason();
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
      `/libraries/1?title=${movie.key}&inspector=availability`,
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
    fireEvent.click(screen.getByText("Wrong audio language"));
    const release = await screen.findByRole("dialog");
    fireEvent.click(within(release).getByRole("button", { name: "Unblock" }));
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
    expect(
      within(drawer).getByText("Viewer/client picked version 1080p Blu-ray · Original audio mix"),
    ).toBeInTheDocument();
    expect(within(drawer).getAllByText("Pinned").length).toBeGreaterThan(0);
    expect(calls(fake, "GET", "/releases/history/1")).toHaveLength(1);
    expect(screen.getAllByText("Failover").length).toBeGreaterThan(0);
    const searchLink = within(drawer).getByRole("link", { name: "Search releases for this title" });
    expect(searchLink).toHaveAttribute(
      "href",
      `/libraries/1?title=${movies[0]!.key}&inspector=availability`,
    );
    fireEvent.click(searchLink);
    expect(await screen.findByRole("dialog", { name: movies[0]!.title }, WAIT)).toBeInTheDocument();
  });

  it("explains why Auto used a lower-ranked release in the decision drawer", async () => {
    const { fake } = renderApp("/releases/history");
    const movie = fake.catalog.filter((title) => title.type === "movie")[4]!;
    fireEvent.click(await screen.findByText(`${movie.title} (${movie.year})`, {}, WAIT));
    const drawer = await screen.findByRole("dialog");
    expect(
      await within(drawer).findByText("Higher-ranked releases did not pass their playback checks."),
    ).toBeInTheDocument();
  });

  it("opens Pinned without searching releases", async () => {
    const { fake } = renderApp("/releases/pinned");
    expect(
      await screen.findByRole("tab", { name: "Pinned · Pinned releases", selected: true }, WAIT),
    ).toBeInTheDocument();
    expect(screen.queryByRole("heading", { name: "Find a release" })).toBeNull();
    expect(calls(fake, "POST", "/releases/search")).toHaveLength(0);
  });
});
