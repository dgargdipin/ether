import { fireEvent, screen, waitFor, within } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { parseUpdateStatus, updateNotice } from "../components/UpdatePill";
import type { UpdateStatus } from "../lib/types";
import { renderApp } from "./harness";

const WAIT = { timeout: 10_000 };

const baseUpdate: UpdateStatus = {
  enabled: true,
  current: "0.3.25",
  capability: "self-apply",
  state: "idle",
  autoUpdate: false,
  requested: false,
  force: false,
  window: { start: "03:00", end: "06:00", open: false },
  activeSessions: 0,
  quietPeriodSeconds: 600,
  confirming: false,
};

function stubMatchMedia(width: number) {
  const original = window.matchMedia;
  vi.stubGlobal("matchMedia", (query: string) => {
    const match = query.match(/min-width:\s*(\d+)px/);
    const matches = match ? width >= Number(match[1]) : false;
    return {
      matches,
      media: query,
      onchange: null,
      addListener: () => {},
      removeListener: () => {},
      addEventListener: () => {},
      removeEventListener: () => {},
      dispatchEvent: () => false,
    } as MediaQueryList;
  });
  return () => vi.stubGlobal("matchMedia", original);
}

describe("updateNotice", () => {
  it("distills available, updating, and hidden update states", () => {
    expect(updateNotice(null)).toBeNull();
    expect(updateNotice(baseUpdate)).toBeNull();
    expect(
      updateNotice({
        ...baseUpdate,
        state: "rolled-back",
        available: { version: "0.3.26", kind: "binary", staged: false },
      }),
    ).toBeNull();

    expect(
      updateNotice({
        ...baseUpdate,
        state: "waiting-for-window",
        available: {
          version: "0.3.26",
          kind: "binary",
          staged: true,
          notes: "## What's new\n- Faster playback",
        },
      }),
    ).toEqual({
      kind: "available",
      version: "0.3.26",
      href: "/maintenance/updates?notes=available",
    });

    expect(
      updateNotice({
        ...baseUpdate,
        state: "idle",
        available: { version: "0.3.26", kind: "binary", staged: false },
      }),
    ).toEqual({
      kind: "available",
      version: "0.3.26",
      href: "/maintenance/updates",
    });

    for (const state of [
      "downloading",
      "applying",
      "draining",
      "waiting-for-turn",
      "waiting-for-idle",
    ] as const) {
      expect(
        updateNotice({
          ...baseUpdate,
          state,
          available: { version: "0.3.26", kind: "binary", staged: true, notes: "## Notes" },
        }),
      ).toEqual({
        kind: "updating",
        version: "0.3.26",
        href: "/maintenance/updates",
      });
    }

    expect(
      updateNotice({
        ...baseUpdate,
        state: "staged",
        requested: true,
        available: { version: "0.3.26", kind: "binary", staged: true },
      }),
    ).toEqual({
      kind: "updating",
      version: "0.3.26",
      href: "/maintenance/updates",
    });

    expect(parseUpdateStatus(null)).toBeNull();
    expect(parseUpdateStatus({})).toBeNull();
    expect(parseUpdateStatus(baseUpdate)).toBe(baseUpdate);
  });
});

describe("header update pill", () => {
  afterEach(() => {
    vi.unstubAllGlobals();
  });

  it("shows next to the health pill when an update is available and deep-links to release notes", async () => {
    const { fake } = renderApp("/");
    const health = await screen.findByRole("button", { name: "Server health: All healthy" });
    const update = await screen.findByRole("link", { name: "Update available: v0.9.1" });
    expect(health).toBeInTheDocument();
    expect(update).toHaveTextContent("Update v0.9.1");
    expect(update).toHaveAttribute("href", "/maintenance/updates?notes=available");
    // Reads update state from /dashboard without adding a separate /updates/ poll on Overview.
    expect(
      fake.state.calls.filter(
        (c) => c.method === "GET" && (c.path === "/updates" || c.path === "/updates/"),
      ),
    ).toHaveLength(0);

    fireEvent.click(update);
    const dialog = await screen.findByRole("dialog", { name: "Release notes for v0.9.1" }, WAIT);
    expect(await within(dialog).findByText(/Library scans/)).toBeInTheDocument();
    fireEvent.keyDown(dialog, { key: "Escape" });
    await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());
    expect(await screen.findByRole("button", { name: "Update now" }, WAIT)).toBeInTheDocument();
  });

  it("links to Maintenance › Updates without opening notes when no inline notes exist", async () => {
    renderApp("/", {}, (fake) => {
      const original = fake.fetch;
      fake.fetch = async (input, init) => {
        const res = await original(input, init);
        if (!String(input).endsWith("/dashboard")) return res;
        const body = await res.json();
        delete body.sections.updates.available.notes;
        return new Response(JSON.stringify(body), { status: 200 });
      };
    });
    const update = await screen.findByRole("link", { name: "Update available: v0.9.1" });
    expect(update).toHaveAttribute("href", "/maintenance/updates");
  });

  it("stays hidden when no update is available", async () => {
    renderApp("/", { updateState: "none" });
    await screen.findByRole("button", { name: "Server health: All healthy" });
    expect(screen.queryByRole("link", { name: /Update available|Updating/ })).toBeNull();
  });

  it("stays hidden when the viewer is not an authenticated owner or setup is incomplete", async () => {
    const unauth = renderApp("/", {
      bootstrap: { authRequired: false, authenticated: false },
    });
    await screen.findByRole("button", { name: "Server health: All healthy" });
    expect(screen.queryByRole("link", { name: /Update available|Updating/ })).toBeNull();
    unauth.unmount();

    renderApp("/maintenance/updates", {
      bootstrap: { setupComplete: false, authenticated: true },
    });
    await screen.findByRole("button", { name: "Server health: Setting up" });
    expect(screen.queryByRole("link", { name: /Update available|Updating/ })).toBeNull();
  });

  it("shows Updating… during active download or install states and updates after Update now", async () => {
    const applying = renderApp("/", { updateState: "applying" });
    const pill = await screen.findByRole("link", { name: "Updating to v0.9.1…" });
    expect(pill).toHaveTextContent("Updating…");
    expect(pill).toHaveAttribute("href", "/maintenance/updates");
    applying.unmount();

    renderApp("/maintenance/updates");
    const avail = await screen.findByRole("link", { name: "Update available: v0.9.1" });
    expect(avail).toHaveTextContent("Update v0.9.1");
    fireEvent.click(await screen.findByRole("button", { name: "Update now" }, WAIT));
    const updating = await screen.findByRole("link", { name: "Updating to v0.9.1…" }, WAIT);
    expect(updating).toHaveTextContent("Updating…");
  });

  it("renders a compact icon-only pill in tight narrow headers while preserving accessible text", async () => {
    const restore = stubMatchMedia(390);
    try {
      renderApp("/");
      const pill = await screen.findByRole("link", { name: "Update available: v0.9.1" });
      expect(pill).toHaveTextContent("");
      expect(pill).toHaveAttribute("href", "/maintenance/updates?notes=available");
    } finally {
      restore();
    }
  });
});
