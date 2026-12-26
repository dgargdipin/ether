import { render, screen, within } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { describe, expect, it } from "vitest";
import { PlayHistory } from "./History";
import type { Play } from "./types";

function makePlay(overrides: Partial<Play>): Play {
  return {
    id: "play",
    userId: 7,
    username: "Sam",
    title: "Dune",
    device: "Apple TV",
    platform: "tvOS",
    decision: "directplay",
    deliveryKind: "direct-play",
    started: 1_760_000_000,
    ended: 1_760_003_600,
    bytes: 512 * 1024 * 1024,
    watchedMs: 3_600_000,
    startMs: 1400,
    completed: true,
    failovers: 0,
    error: "",
    ...overrides,
  };
}

describe("Activity › History source", () => {
  it("shows whether each play came from Usenet or a torrent beside its title", () => {
    render(
      <MemoryRouter>
        <PlayHistory
          toolbar={null}
          history={[
            makePlay({ id: "nzb", title: "Dune", sourceKind: "usenet" }),
            makePlay({ id: "tor", title: "Arrival", sourceKind: "torrent" }),
            makePlay({ id: "local", title: "Blade Runner" }),
          ]}
          query=""
          totals={{ plays: 3, uniqueViewers: 1, watchedMs: 10_800_000, completed: 3 }}
          error={null}
          onRetry={() => {}}
        />
      </MemoryRouter>,
    );

    const usenet = screen.getByText("Dune").closest("tr")!;
    expect(within(usenet).getByText("Usenet")).toBeInTheDocument();
    expect(within(usenet).queryByText("Torrent")).toBeNull();

    const torrent = screen.getByText("Arrival").closest("tr")!;
    expect(within(torrent).getByText("Torrent")).toBeInTheDocument();
    expect(within(torrent).queryByText("Usenet")).toBeNull();

    const other = screen.getByText("Blade Runner").closest("tr")!;
    expect(within(other).queryByText("Usenet")).toBeNull();
    expect(within(other).queryByText("Torrent")).toBeNull();
  });
});
