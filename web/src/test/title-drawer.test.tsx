import { fireEvent, screen, waitFor, within } from "@testing-library/react";
import { describe, expect, it } from "vitest";
import { renderAppWith } from "./routes";
import { calls } from "./harness";

function day(offset: number): string {
  const d = new Date();
  const local = new Date(Date.UTC(d.getFullYear(), d.getMonth(), d.getDate() + offset));
  return local.toISOString().slice(0, 10);
}

const show = { key: "2000000000000100", title: "Harbor Lights", type: "show", year: 2024 };
const movie = { key: "1000000000000200", title: "Glass Orchard", type: "movie", year: 2026 };

const ep = (episode: number, airDate: string, extra: object = {}) => ({
  key: `40000000010000${String(episode).padStart(2, "0")}`,
  season: 2,
  episode,
  title: `Part ${episode}`,
  airDate,
  aired: airDate !== "" && airDate <= day(0),
  ...extra,
});

const schedule = {
  seasons: [
    { season: 1, title: "Season 1", episodes: 8, aired: 8, airDate: day(-400) },
    { season: 2, title: "Season 2", episodes: 5, aired: 2, airDate: day(-10) },
  ],
  last: ep(2, day(-3)),
  next: ep(3, day(4), { overview: "A secret future synopsis" }),
  episodes: [
    ep(1, day(-10), { premiere: true }),
    ep(2, day(-3)),
    ep(3, day(4), { overview: "A secret future synopsis" }),
    ep(4, day(11)),
    ep(5, "", { finale: true }),
  ],
};

function respond(_method: string, path: string) {
  if (path === "/catalog/browse") return { items: [show, movie], total: 2 };
  if (path === `/catalog/title/${show.key}`)
    return { ...show, status: "Returning Series", seasonCount: 2, episodeCount: 13 };
  if (path === `/catalog/title/${show.key}/schedule`) return schedule;
  if (path === `/catalog/title/${show.key}/season/2`)
    return { season: 2, episodes: schedule.episodes };
  if (path === `/catalog/title/${movie.key}`)
    return { ...movie, releaseDate: day(-30), status: "Released" };
  if (path === `/catalog/title/${movie.key}/releases`)
    return {
      region: "US",
      dates: [
        { country: "FR", kind: "premiere", date: day(-60), note: "Cannes" },
        { country: "US", kind: "theatrical", date: day(-30), certification: "PG-13" },
        { country: "US", kind: "digital", date: day(20) },
      ],
    };
  return undefined;
}

describe("Catalog title drawer", () => {
  it("shows a series' next episode, seasons and upcoming agenda", async () => {
    const { fake } = renderAppWith(`/catalog?title=${show.key}`, respond);
    const drawer = await screen.findByRole("dialog", { name: "Harbor Lights" });
    const tabs = within(drawer).getByRole("tablist", { name: "Title sections" });
    expect(
      within(tabs)
        .getAllByRole("tab")
        .map((t) => t.textContent),
    ).toEqual(["Overview", "Episodes", "Calendar", "Availability"]);
    expect(await within(drawer).findByText("Next episode")).toBeInTheDocument();
    expect(within(drawer).getByText("S2 · E3 · Part 3")).toBeInTheDocument();
    // Future synopses stay hidden on the overview.
    expect(within(drawer).queryByText("A secret future synopsis")).not.toBeInTheDocument();

    fireEvent.click(within(drawer).getByText("S2 · E3 · Part 3"));
    expect(await within(drawer).findByText("A secret future synopsis")).toBeInTheDocument();
    expect(within(drawer).getByRole("tab", { name: /Season 2/ })).toHaveAttribute(
      "aria-selected",
      "true",
    );
    expect(within(drawer).getByText("Date not announced")).toBeInTheDocument();
    expect(calls(fake, "POST", `/catalog/title/${show.key}/season/2`)).toHaveLength(1);

    fireEvent.click(within(tabs).getByRole("tab", { name: "Calendar" }));
    expect(
      await within(drawer).findByText("2 upcoming episodes", { exact: false }),
    ).toBeInTheDocument();
    expect(within(drawer).getByText("Nothing airs today")).toBeInTheDocument();
    expect(within(drawer).getByText("Announced, date to follow")).toBeInTheDocument();
    expect(within(drawer).getByText("Recently aired")).toBeInTheDocument();
    // One schedule read serves every tab.
    expect(calls(fake, "POST", `/catalog/title/${show.key}/schedule`)).toHaveLength(1);
  });

  it("lays out a movie's release milestones and timeline", async () => {
    renderAppWith(`/catalog?title=${movie.key}`, respond);
    const drawer = await screen.findByRole("dialog", { name: "Glass Orchard" });
    const tabs = within(drawer).getByRole("tablist", { name: "Title sections" });
    expect(
      within(tabs)
        .getAllByRole("tab")
        .map((t) => t.textContent),
    ).toEqual(["Overview", "Releases", "Availability"]);
    fireEvent.click(within(tabs).getByRole("tab", { name: "Releases" }));
    expect(await within(drawer).findByText("PG-13")).toBeInTheDocument();
    // The owner's region first; the French premiere only under all countries.
    expect(within(drawer).queryByText(/Cannes/)).not.toBeInTheDocument();
    expect(within(drawer).getByText("Today")).toBeInTheDocument();
    fireEvent.click(within(drawer).getByRole("radio", { name: /All countries/ }));
    await waitFor(() => expect(within(drawer).getByText(/Cannes/)).toBeInTheDocument());
  });

  it("uploads a manual NZB on a movie title page and surfaces it in Availability", async () => {
    const { fake } = renderAppWith(`/catalog?title=${movie.key}`, respond);
    const drawer = await screen.findByRole("dialog", { name: "Glass Orchard" });

    fireEvent.click(within(drawer).getByRole("button", { name: "Metadata" }));
    fireEvent.click(await screen.findByRole("button", { name: "Add NZB" }));

    const addDrawer = await screen.findByRole("dialog", { name: "Add NZB" });
    expect(within(addDrawer).getByText("Glass Orchard (2026)")).toBeInTheDocument();

    const fileInput = within(addDrawer).getByLabelText(/^NZB file/);
    const badFile = new File(["not xml"], "broken.nzb", { type: "application/x-nzb" });
    fireEvent.change(fileInput, { target: { files: [badFile] } });
    fireEvent.click(within(addDrawer).getByRole("button", { name: "Add NZB" }));
    expect(await within(addDrawer).findByRole("alert")).toHaveTextContent(
      "file is not a valid NZB",
    );

    const nzbXml =
      '<nzb><file subject="8f4a9b2c1d0e.mkv" poster="p"><groups><group>alt.binaries.test</group></groups><segments><segment bytes="4294967296" number="1">seg-movie-1@example</segment></segments></file></nzb>';
    const goodFile = new File([nzbXml], "8f4a9b2c1d0e{secret}.nzb", {
      type: "application/x-nzb",
    });
    fireEvent.change(fileInput, { target: { files: [goodFile] } });
    fireEvent.change(within(addDrawer).getByLabelText(/Release name \(optional\)/), {
      target: { value: "Glass.Orchard.2026.1080p.WEB-DL.DDP5.1.H265-GRP" },
    });
    fireEvent.click(within(addDrawer).getByRole("button", { name: "Add NZB" }));

    await waitFor(() =>
      expect(screen.queryByRole("dialog", { name: "Add NZB" })).not.toBeInTheDocument(),
    );
    expect(calls(fake, "POST", "/releases/nzb")).toHaveLength(2);

    const tabs = within(drawer).getByRole("tablist", { name: "Title sections" });
    fireEvent.click(within(tabs).getByRole("tab", { name: "Availability" }));
    expect(
      await within(drawer).findByText("Glass.Orchard.2026.1080p.WEB-DL.DDP5.1.H265-GRP"),
    ).toBeInTheDocument();
    expect(within(drawer).getByText(/Library/)).toBeInTheDocument();
  });

  it("uploads a manual NZB for a specific episode from the episode actions menu", async () => {
    const { fake } = renderAppWith(`/catalog?title=${show.key}`, respond);
    const drawer = await screen.findByRole("dialog", { name: "Harbor Lights" });
    const tabs = within(drawer).getByRole("tablist", { name: "Title sections" });

    fireEvent.click(within(tabs).getByRole("tab", { name: "Episodes" }));
    const epRow = await within(drawer).findByRole("button", { name: /Part 2/ });
    fireEvent.click(epRow);

    fireEvent.click(within(drawer).getByRole("button", { name: "More actions" }));
    fireEvent.click(await screen.findByRole("button", { name: "Add NZB" }));

    const addDrawer = await screen.findByRole("dialog", { name: "Add NZB" });
    expect(within(addDrawer).getByText("Harbor Lights S2 · E2 · Part 2")).toBeInTheDocument();

    const epNzb =
      '<nzb><file subject="Harbor.Lights.S02E02.mkv" poster="p"><groups><group>alt.binaries.tv</group></groups><segments><segment bytes="1073741824" number="1">seg-ep-2@example</segment></segments></file></nzb>';
    const fileInput = within(addDrawer).getByLabelText(/^NZB file/);
    fireEvent.change(fileInput, {
      target: {
        files: [
          new File([epNzb], "Harbor.Lights.S02E02.1080p.WEB-DL.H264.nzb", {
            type: "application/x-nzb",
          }),
        ],
      },
    });
    fireEvent.click(within(addDrawer).getByRole("button", { name: "Add NZB" }));

    await waitFor(() =>
      expect(screen.queryByRole("dialog", { name: "Add NZB" })).not.toBeInTheDocument(),
    );
    expect(calls(fake, "POST", "/releases/nzb")).toHaveLength(1);

    fireEvent.click(within(tabs).getByRole("tab", { name: "Availability" }));
    expect(
      await within(drawer).findByText("Harbor.Lights.S02E02.1080p.WEB-DL.H264"),
    ).toBeInTheDocument();
  });
});
