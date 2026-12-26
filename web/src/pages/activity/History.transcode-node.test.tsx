import { render, screen, within } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { describe, expect, it, vi } from "vitest";
import type { NowPlaying } from "../../lib/health";
import type { ClusterConsole, ClusterStatus } from "../../lib/types";
import { clusterActivity } from "./cluster";
import { PlayHistory } from "./History";
import { PlayDrawer } from "./PlayDrawer";
import type { Play, PlayDetail } from "./types";

const WAIT = { timeout: 4000 };

function makePlay(overrides: Partial<Play> = {}): Play {
  return {
    id: "play-1",
    userId: 7,
    username: "Sam",
    title: "Dune",
    device: "Apple TV",
    platform: "tvOS",
    decision: "transcode",
    deliveryKind: "transcode",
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

describe("Activity › History and PlayDrawer transcoding node", () => {
  it("displays 'Transcoded on {node}' in PlayHistory when transcodeNodeName is set and hides it for direct play", () => {
    const rows: Play[] = [
      makePlay({
        id: "play-remote",
        title: "Dune",
        deliveryKind: "transcode",
        transcodeNodeId: "n-gpu",
        transcodeNodeName: "gpu-box",
      }),
      makePlay({
        id: "play-direct",
        title: "Blade Runner",
        decision: "directplay",
        deliveryKind: "direct-play",
        transcodeNodeId: "n-gpu",
        transcodeNodeName: "gpu-box",
      }),
      makePlay({
        id: "play-id-only",
        title: "Arrival",
        deliveryKind: "transcode",
        transcodeNodeId: "n-fallback",
      }),
    ];

    render(
      <MemoryRouter>
        <PlayHistory
          toolbar={null}
          history={rows}
          query=""
          totals={{ plays: 3, uniqueViewers: 1, watchedMs: 10_800_000, completed: 3 }}
          error={null}
          onRetry={() => {}}
        />
      </MemoryRouter>,
    );

    const duneRow = screen.getByText("Dune").closest("tr")!;
    expect(within(duneRow).getByText("Video converted")).toBeInTheDocument();
    expect(within(duneRow).getByText("Transcoded on gpu-box")).toBeInTheDocument();

    const directRow = screen.getByText("Blade Runner").closest("tr")!;
    expect(within(directRow).getByText("Direct play")).toBeInTheDocument();
    expect(within(directRow).queryByText(/Transcoded on/)).toBeNull();

    const arrivalRow = screen.getByText("Arrival").closest("tr")!;
    expect(within(arrivalRow).getByText("Transcoded on n-fallback")).toBeInTheDocument();
  });

  it("displays 'Transcoding node' in PlayDrawer for a historical play with transcodeNodeName", async () => {
    const detail: PlayDetail = {
      ...makePlay({
        id: "play-hist-1",
        title: "Interstellar",
        transcodeNodeId: "n-gpu",
        transcodeNodeName: "gpu-box",
      }),
      measured: true,
      durationMs: 6_000_000,
      startMs: 1800,
      bufferEvents: 0,
      bufferMs: 0,
      failed: false,
      reasonKind: "video_codec",
      reasonDetail: "hevc",
      origin: "Usenet",
      release: "Interstellar.2014.2160p",
      remote: false,
      switches: 0,
    };

    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL) => {
        if (String(input).includes("/stats/plays/play-hist-1")) {
          return Response.json(detail);
        }
        return Response.json({});
      }),
    );

    render(
      <MemoryRouter>
        <PlayDrawer id="play-hist-1" onClose={() => {}} />
      </MemoryRouter>,
    );

    const drawer = await screen.findByRole("dialog", { name: "Interstellar" }, WAIT);
    const label = await within(drawer).findByText("Transcoding node", {}, WAIT);
    expect(label.nextElementSibling).toHaveTextContent("gpu-box");
  });

  it("formats local GPU transcode consistently as '{node} · GPU' in clusterActivity", () => {
    const status: ClusterStatus = {
      mode: "postgres",
      self: {
        id: "n-den",
        name: "den",
        version: "1.0.0",
        addrs: [],
        caps: { transcode: true },
        load: 1,
        startedAt: "",
        lastSeen: "",
        leader: true,
        live: true,
      },
      epoch: 1,
      nodes: [
        {
          id: "n-den",
          name: "den",
          version: "1.0.0",
          addrs: [],
          caps: { transcode: true },
          load: 1,
          startedAt: "",
          lastSeen: "",
          leader: true,
          live: true,
        },
      ],
    };
    const consoleData: ClusterConsole = {
      sampledAt: new Date().toISOString(),
      truncated: false,
      assignments: [],
      events: [],
    };
    const stream = {
      id: "s-1",
      title: "Dune",
      decision: "transcode",
      processor: "gpu",
      node: "n-den",
    } as NowPlaying;

    const [joined] = clusterActivity([stream], status, consoleData);
    expect(joined?.cluster?.encoder).toBe("den · GPU");
  });
});
