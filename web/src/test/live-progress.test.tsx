import { act, render, screen, within } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { afterEach, describe, expect, it, vi } from "vitest";
import { normalizeSessions, type NowPlaying as Stream } from "../lib/health";
import {
  advanceSessionProgress,
  canTickSessionProgress,
  MAX_LIVE_ADVANCE_MS,
  useLiveSessionProgress,
} from "../lib/sessions";
import { NowPlaying } from "../pages/activity/NowPlaying";
import { renderApp } from "./harness";

afterEach(() => {
  vi.useRealTimers();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
  Object.defineProperty(document, "visibilityState", {
    configurable: true,
    value: "visible",
  });
  localStorage.removeItem("ether.activity.nowView");
});

describe.each([
  ["overview", "/", "cards"],
  ["activity cards", "/activity", "cards"],
  ["activity list", "/activity", "list"],
])("Live playback on %s", (_name, path, view) => {
  it.each([undefined, 30000])("shows live status with position %s", async (position) => {
    localStorage.setItem("ether.activity.nowView", view);
    renderApp(path, {}, (fake) => {
      const original = fake.fetch;
      fake.fetch = async (input, init) => {
        const res = await original(input, init);
        const dashboard = String(input).endsWith("/dashboard");
        const sessions = String(input).endsWith("/status/sessions");
        if (!dashboard && !sessions) return res;
        const body = await res.json();
        for (const s of dashboard ? body.sections.sessions : body.value) {
          s.liveChannel = {};
          s.viewOffset = position;
          s.Info.duration = 60e9;
          s.BufferedUntil = 45e9;
        }
        return new Response(JSON.stringify(body), { status: 200 });
      };
    });
    const live = await screen.findByText("Live", { selector: "p" }, { timeout: 4000 });
    const stream = live.closest<HTMLElement>("article, li")!;
    expect(within(stream).queryByText("Waiting for playback position")).not.toBeInTheDocument();
    expect(
      within(stream).queryByText(/% watched|% buffered|\d+:\d+ of \d+:\d+/),
    ).not.toBeInTheDocument();
    expect(within(stream).queryByRole("meter")).not.toBeInTheDocument();
  });
});

it("keeps VOD progress in the activity list", async () => {
  localStorage.setItem("ether.activity.nowView", "list");
  renderApp("/activity", {}, (fake) => {
    const original = fake.fetch;
    fake.fetch = async (input, init) => {
      const res = await original(input, init);
      if (!String(input).endsWith("/status/sessions")) return res;
      const body = await res.json();
      for (const s of body.value) {
        s.viewOffset = 30000;
        s.Info.duration = 60e9;
        s.BufferedUntil = 45e9;
      }
      return new Response(JSON.stringify(body), { status: 200 });
    };
  });
  expect(
    await screen.findByText("50% watched · 75% buffered", {}, { timeout: 4000 }),
  ).toBeInTheDocument();
});

function sampleVodSession(overrides: Record<string, unknown> = {}): Stream {
  return normalizeSessions([
    {
      ID: "s1",
      Key: "1001",
      TitleName: "Sample Film",
      Username: "Viewer",
      Client: { deviceName: "TV", product: "Vela", protocol: "vela" },
      Decision: "directplay",
      viewOffset: 30_000,
      Info: { duration: 60e9 },
      BufferedUntil: 45e9,
      liveness: "playing",
      ...overrides,
    },
  ])[0]!;
}

describe("advanceSessionProgress", () => {
  it("caps extrapolation at MAX_LIVE_ADVANCE_MS and clamps to durationMs", () => {
    const playing = sampleVodSession();
    const capped = advanceSessionProgress(
      playing,
      { reportedProgress: 0.5, observedAt: 1_000 },
      1_000 + MAX_LIVE_ADVANCE_MS + 25_000,
    );
    expect(capped.progress).toBeCloseTo(1, 5);

    const longMovie = sampleVodSession({ viewOffset: 30_000, Info: { duration: 3_600e9 } });
    const bounded = advanceSessionProgress(
      longMovie,
      { reportedProgress: longMovie.progress!, observedAt: 1_000 },
      1_000 + MAX_LIVE_ADVANCE_MS + 20_000,
    );
    expect(Math.round(bounded.progress! * longMovie.durationMs)).toBe(30_000 + MAX_LIVE_ADVANCE_MS);
  });

  it("does not advance paused, buffering, ended, live, or transcoding-stalled sessions", () => {
    const frozenCases: Array<[string, Stream]> = [
      ["paused", sampleVodSession({ liveness: "paused", viewerState: "paused" })],
      ["buffering", sampleVodSession({ liveness: "playing", viewerState: "buffering" })],
      ["ended viewerState", sampleVodSession({ liveness: "", viewerState: "ended" })],
      ["stopped viewerState", sampleVodSession({ liveness: "", viewerState: "stopped" })],
      ["at duration", sampleVodSession({ viewOffset: 60_000 })],
      ["live", sampleVodSession({ liveChannel: {} })],
      [
        "encoder starting",
        sampleVodSession({ Decision: "transcode", encoder: { phase: "starting" } }),
      ],
      [
        "encoder recoveryReason",
        sampleVodSession({
          Decision: "transcode",
          encoder: { phase: "running", recoveryReason: "encoder output below real time" },
        }),
      ],
      [
        "encoder zero runway",
        sampleVodSession({ Decision: "transcode", encoder: { phase: "running", runway: 0 } }),
      ],
      [
        "encoder released",
        sampleVodSession({ Decision: "transcode", encoder: { phase: "released" } }),
      ],
      [
        "cluster recovering",
        {
          ...sampleVodSession(),
          cluster: { source: "n1", encoder: "n1", delivery: "n1", recovering: true },
        },
      ],
    ];

    for (const [label, session] of frozenCases) {
      expect(canTickSessionProgress(session), label).toBe(false);
      expect(
        advanceSessionProgress(
          session,
          { reportedProgress: session.progress ?? 0.5, observedAt: 1_000 },
          6_000,
        ),
        label,
      ).toBe(session);
    }

    const healthyTranscode = sampleVodSession({
      Decision: "transcode",
      encoder: { phase: "running", processor: "gpu", speed: 2.5 },
    });
    expect(canTickSessionProgress(healthyTranscode)).toBe(true);
    const finishedTranscode = sampleVodSession({
      Decision: "transcode",
      encoder: { phase: "finished", processor: "gpu" },
    });
    expect(canTickSessionProgress(finishedTranscode)).toBe(true);
  });
});

describe("Activity live progress clock", () => {
  it("ticks VOD playback every second, keeps anchor across identical polls, and snaps on seek without new requests", () => {
    vi.useFakeTimers();
    vi.setSystemTime(new Date("2026-12-08T18:00:00Z"));
    const fetchSpy = vi.fn(async () => new Response(JSON.stringify({}), { status: 200 }));
    vi.stubGlobal("fetch", fetchSpy);

    const makeState = (s: Stream) => ({
      data: [s],
      error: null,
      loading: false,
      reload: vi.fn(async () => {}),
      setData: vi.fn(),
    });

    const { rerender } = render(
      <MemoryRouter>
        <NowPlaying state={makeState(sampleVodSession())} protocol="" view="cards" />
      </MemoryRouter>,
    );

    expect(screen.getByText("0:30 of 1:00")).toBeInTheDocument();
    const requestsBeforeTick = fetchSpy.mock.calls.length;

    act(() => {
      vi.advanceTimersByTime(5_000);
    });
    expect(screen.getByText("0:35 of 1:00")).toBeInTheDocument();
    expect(fetchSpy.mock.calls.length).toBe(requestsBeforeTick);

    // A poll arriving with the same server viewOffset must not jump backwards.
    rerender(
      <MemoryRouter>
        <NowPlaying
          state={makeState(sampleVodSession({ viewOffset: 30_000 }))}
          protocol=""
          view="cards"
        />
      </MemoryRouter>,
    );
    expect(screen.getByText("0:35 of 1:00")).toBeInTheDocument();

    act(() => {
      vi.advanceTimersByTime(1_000);
    });
    expect(screen.getByText("0:36 of 1:00")).toBeInTheDocument();

    // A fresh position (client timeline update or seek) snaps cleanly to the reported value.
    rerender(
      <MemoryRouter>
        <NowPlaying
          state={makeState(sampleVodSession({ viewOffset: 45_000 }))}
          protocol=""
          view="cards"
        />
      </MemoryRouter>,
    );
    expect(screen.getByText("0:45 of 1:00")).toBeInTheDocument();

    // A backwards seek from the server snaps cleanly backwards.
    rerender(
      <MemoryRouter>
        <NowPlaying
          state={makeState(sampleVodSession({ viewOffset: 15_000 }))}
          protocol=""
          view="cards"
        />
      </MemoryRouter>,
    );
    expect(screen.getByText("0:15 of 1:00")).toBeInTheDocument();
  });

  it("keeps paused sessions frozen on /activity", () => {
    vi.useFakeTimers();
    vi.setSystemTime(new Date("2026-12-08T18:00:00Z"));
    vi.stubGlobal(
      "fetch",
      vi.fn(async () => new Response(JSON.stringify({}), { status: 200 })),
    );

    render(
      <MemoryRouter>
        <NowPlaying
          state={{
            data: [sampleVodSession({ liveness: "paused", viewerState: "paused" })],
            error: null,
            loading: false,
            reload: vi.fn(async () => {}),
            setData: vi.fn(),
          }}
          protocol=""
          view="cards"
        />
      </MemoryRouter>,
    );

    expect(screen.getByText("0:30 of 1:00")).toBeInTheDocument();
    act(() => {
      vi.advanceTimersByTime(5_000);
    });
    expect(screen.getByText("0:30 of 1:00")).toBeInTheDocument();
  });

  it("uses one shared timer across rows and views, pauses when tab is hidden, and cleans up on unmount", () => {
    vi.useFakeTimers();
    vi.setSystemTime(new Date("2026-12-08T18:00:00Z"));
    const setIntervalSpy = vi.spyOn(window, "setInterval");
    const clearIntervalSpy = vi.spyOn(window, "clearInterval");

    const sessions = [
      sampleVodSession({ ID: "s1", viewOffset: 10_000 }),
      sampleVodSession({ ID: "s2", viewOffset: 20_000 }),
    ];

    function Probe({ id }: { id: string }) {
      const live = useLiveSessionProgress(sessions);
      return (
        <div data-testid={id}>
          {live.map((s) => Math.round((s.progress ?? 0) * s.durationMs)).join(",")}
        </div>
      );
    }

    const first = render(<Probe id="a" />);
    const second = render(<Probe id="b" />);

    expect(setIntervalSpy).toHaveBeenCalledTimes(1);
    expect(vi.getTimerCount()).toBe(1);

    act(() => {
      vi.advanceTimersByTime(3_000);
    });
    expect(screen.getByTestId("a")).toHaveTextContent("13000,23000");
    expect(screen.getByTestId("b")).toHaveTextContent("13000,23000");

    // Hiding the tab clears the shared timer so zero work runs while hidden.
    Object.defineProperty(document, "visibilityState", {
      configurable: true,
      value: "hidden",
    });
    act(() => {
      document.dispatchEvent(new Event("visibilitychange"));
    });
    expect(clearIntervalSpy).toHaveBeenCalledTimes(1);
    expect(vi.getTimerCount()).toBe(0);

    act(() => {
      vi.advanceTimersByTime(5_000);
    });
    // Still frozen in the DOM while hidden.
    expect(screen.getByTestId("a")).toHaveTextContent("13000,23000");

    // Becoming visible restarts the shared timer and catches up immediately.
    Object.defineProperty(document, "visibilityState", {
      configurable: true,
      value: "visible",
    });
    act(() => {
      document.dispatchEvent(new Event("visibilitychange"));
    });
    expect(vi.getTimerCount()).toBe(1);
    expect(screen.getByTestId("a")).toHaveTextContent("18000,28000");

    // Unmounting one view keeps the shared timer alive; unmounting the last cleans it up.
    first.unmount();
    expect(vi.getTimerCount()).toBe(1);
    second.unmount();
    expect(vi.getTimerCount()).toBe(0);
  });
});
