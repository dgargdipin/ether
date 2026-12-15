import { fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, describe, expect, it } from "vitest";
import { resetRegistryCache } from "../lib/extend";
import { resetStreamState } from "../lib/stream";
import { pushMockStreamEvent, resetMockStream } from "../mock/extend/stream";
import { RowBody } from "../pages/recommendations/RowVisuals";
import { calls, renderApp, settleUi } from "./harness";

afterEach(() => {
  resetRegistryCache();
  resetMockStream();
  resetStreamState();
});

describe("Console labels, search, surface display and stream coalescing", () => {
  it("shows one SubDL plugin card and switches only its subtitle role", async () => {
    const { fake } = renderApp("/services", {}, (f) => {
      void f.fetch("/ether/api/plugins/addons", {
        method: "POST",
        body: JSON.stringify({
          url: "https://SubDL.example/manifest.json",
          roles: ["subtitles", "stream_source"],
        }),
      });
    });
    const card = await screen.findByRole("article", { name: /^subdl$/i });
    await waitFor(() => expect(within(card).getByText("Plugin")).toBeVisible());
    expect(screen.getAllByRole("article", { name: /^subdl$/i })).toHaveLength(1);
    fireEvent.click(within(card).getByRole("link", { name: /Manage SubDL/i }));
    const check = await screen.findByRole("button", { name: "Check subtitles" });
    fireEvent.click(check);
    expect(await screen.findByRole("heading", { name: "Check subtitles" })).toBeVisible();
    expect(screen.queryByRole("dialog")).toBeNull();
    fireEvent.click(screen.getByRole("switch", { name: /SubDL account enabled/i }));
    await waitFor(() => {
      expect(calls(fake, "PUT", "/plugins/addon.subdlexample/roles")[0]?.body).toEqual({
        off: ["list_source", "subtitles"],
      });
      expect(screen.queryByRole("tab", { name: /^subdl$/i })).toBeNull();
    });
  });

  it("finds General (not stale Server tab) and clears ⌘K query on Escape and navigation (m1, m2)", async () => {
    renderApp("/");
    const input = (await screen.findByLabelText("Search Ether")) as HTMLInputElement;

    fireEvent.focus(input);
    fireEvent.change(input, { target: { value: "server" } });

    const listbox = await screen.findByRole("listbox");
    await waitFor(() => {
      expect(within(listbox).getByRole("option", { name: /^General\b/ })).toBeInTheDocument();
    });
    expect(within(listbox).queryByRole("option", { name: /^Server\s+General$/ })).toBeNull();

    // Pressing Escape clears the header search query so it does not linger.
    fireEvent.keyDown(input, { key: "Escape" });
    await waitFor(() => {
      expect((screen.getByLabelText("Search Ether") as HTMLInputElement).value).toBe("");
    });

    // Navigating to another route also clears any typed search query.
    const nextInput = screen.getByLabelText("Search Ether") as HTMLInputElement;
    fireEvent.focus(nextInput);
    fireEvent.change(nextInput, { target: { value: "cache" } });
    expect(nextInput.value).toBe("cache");

    fireEvent.click(screen.getByRole("link", { name: "Libraries" }));
    await waitFor(() => {
      expect((screen.getByLabelText("Search Ether") as HTMLInputElement).value).toBe("");
    });
  });

  it("uses the plugin display name on surface rows instead of the raw plugin id (m4)", () => {
    render(
      <RowBody
        row={{
          items: null,
          present: {
            surface: {
              plugin: "org.ether.sports",
              pluginName: "Sports",
              surface: "sports.tonight",
            },
          },
        }}
        showRating={false}
      />,
    );
    expect(screen.getByText(/Drawn by Sports in Vela/)).toBeInTheDocument();
    expect(screen.queryByText(/org\.ether\.sports/)).toBeNull();
  });

  it("mounts a fresh AppKit reveal shell across Libraries → Collections → Home Screens", async () => {
    renderApp("/libraries");
    const librariesHeading = await screen.findByRole("heading", { level: 1, name: "Libraries" });
    const librariesReveal = librariesHeading.closest(".reveal");
    expect(librariesReveal).not.toBeNull();

    fireEvent.click(screen.getAllByRole("link", { name: "Collections" })[0]!);
    const collectionsHeading = await screen.findByRole("heading", {
      level: 1,
      name: "Collections",
    });
    const collectionsReveal = collectionsHeading.closest(".reveal");
    expect(collectionsReveal).not.toBeNull();
    expect(collectionsReveal).not.toBe(librariesReveal);

    fireEvent.click(screen.getByRole("link", { name: "Home Screens" }));
    const homeScreensHeading = await screen.findByRole("heading", {
      level: 1,
      name: "Home Screens",
    });
    const homeScreensReveal = homeScreensHeading.closest(".reveal");
    expect(homeScreensReveal).not.toBeNull();
    expect(homeScreensReveal).not.toBe(collectionsReveal);
  });

  it("coalesces bursts of sessions.changed stream events into one sessions reload (m10)", async () => {
    const { fake } = renderApp("/");
    await screen.findByRole("link", { name: "Server health: All healthy" });
    await settleUi(() => {
      expect(calls(fake, "GET", "/status/sessions").length).toBeGreaterThanOrEqual(1);
    });

    const before = calls(fake, "GET", "/status/sessions").length;
    for (let i = 0; i < 15; i++) {
      pushMockStreamEvent("sessions.changed", { count: i % 2 });
    }

    await waitFor(() => {
      expect(calls(fake, "GET", "/status/sessions").length).toBe(before + 1);
    });
    // Allow any stray timers to settle and verify no extra burst reloads happened.
    await new Promise((r) => setTimeout(r, 150));
    expect(calls(fake, "GET", "/status/sessions").length).toBe(before + 1);
  });
});
