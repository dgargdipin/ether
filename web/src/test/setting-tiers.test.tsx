import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { beforeAll, beforeEach, describe, expect, it } from "vitest";
import { SettingAnchor, settingHref } from "../components/SettingFocus";
import { SettingsViewBar, SettingsViewProvider } from "../components/layout";
import { tierCounts, tierOf } from "../lib/setting-tiers";
import { mergeIndexRows, settingsIndex, type SettingHit } from "../lib/settings-index";
import { resetSettingsView, SHOW_ALL_KEY, setShowAll } from "../lib/settings-view";
import { renderApp } from "./harness";

const WAIT = { timeout: 5000 };

beforeAll(() => {
  Element.prototype.scrollIntoView ??= () => {};
});

/** The essentials view: the default for a new owner. */
function essentialsView() {
  setShowAll(false);
  localStorage.removeItem(SHOW_ALL_KEY);
  resetSettingsView();
}

const hiddenKeys = () =>
  Array.from(document.querySelectorAll("[data-setting-hidden]")).map((el) =>
    el.getAttribute("data-setting-hidden"),
  );

describe("setting tiers", () => {
  beforeEach(essentialsView);

  it("resolves a tier from the entry, then the disclosure, else essential", () => {
    expect(tierOf("warm-detail-pages")).toBe("more");
    expect(tierOf("preload-allocation")).toBe("more");
    // No entry, but the index lists it behind "More options".
    expect(tierOf("opening-window")).toBe("more");
    expect(tierOf("allow-opening-and-resume-warming")).toBe("essential");
    expect(tierOf("no-such-setting")).toBe("essential");
    expect(tierOf(undefined)).toBe("essential");
    const counts = tierCounts(settingsIndex().filter((h) => h.href === "/cache/preloading"));
    expect(counts.expert).toBe(0);
    expect(counts.more).toBeGreaterThanOrEqual(5);
  });

  it("hides tiered rows by default and shows the page bar", async () => {
    renderApp("/cache/preloading");
    expect(
      await screen.findByRole("switch", { name: "Allow opening and resume warming" }, WAIT),
    ).toBeInTheDocument();
    await waitFor(() => expect(hiddenKeys()).toContain("warm-detail-pages"));
    expect(screen.queryByRole("switch", { name: "Warm detail pages" })).toBeNull();
    expect(hiddenKeys()).toEqual(
      expect.arrayContaining([
        "warm-detail-pages",
        "prepare-the-next-episode",
        "keep-resume-points-warm",
        "warm-up-new-arrivals",
        "read-ahead-while-playing",
        "preload-allocation",
        "selection-strategy",
      ]),
    );
    await waitFor(() =>
      expect(screen.getByRole("status")).toHaveTextContent(
        /Showing the essentials\. 13 more settings on this page\./,
      ),
    );
    expect(screen.getByRole("button", { name: "Show all" })).toBeInTheDocument();
  });

  it("shows every row after Show all, and goes back with Essentials only", async () => {
    renderApp("/cache/preloading");
    fireEvent.click(await screen.findByRole("button", { name: "Show all" }, WAIT));
    expect(await screen.findByRole("switch", { name: "Warm detail pages" }, WAIT)).toBeVisible();
    expect(document.body).toHaveTextContent("Showing every setting on this page.");
    expect(hiddenKeys()).toEqual([]);
    fireEvent.click(screen.getByRole("button", { name: "Essentials only" }));
    await waitFor(() =>
      expect(screen.queryByRole("switch", { name: "Warm detail pages" })).toBeNull(),
    );
  });

  it("offers 'Always show every setting' in the page bar and stores the choice", async () => {
    renderApp("/cache/preloading");
    expect(screen.queryByRole("checkbox", { name: "Always show every setting" })).toBeNull();
    fireEvent.click(await screen.findByRole("button", { name: "Show all" }, WAIT));
    const box = await screen.findByRole("checkbox", { name: "Always show every setting" }, WAIT);
    expect(box).not.toBeChecked();
    fireEvent.click(box);
    await waitFor(() => expect(localStorage.getItem(SHOW_ALL_KEY)).toBe("true"));
    expect(screen.getByRole("checkbox", { name: "Always show every setting" })).toBeChecked();
  });

  it("shows every row when the choice is stored", async () => {
    localStorage.setItem(SHOW_ALL_KEY, "true");
    resetSettingsView();
    renderApp("/cache/preloading");
    expect(await screen.findByRole("switch", { name: "Warm detail pages" }, WAIT)).toBeVisible();
    expect(hiddenKeys()).toEqual([]);
  });

  it("reveals a hidden row when a jump points at it", async () => {
    renderApp(settingHref("/cache/preloading", "warm-detail-pages"));
    expect(await screen.findByRole("switch", { name: "Warm detail pages" }, WAIT)).toBeVisible();
    await waitFor(() => expect(document.querySelector(".setting-focus")).not.toBeNull(), WAIT);
    expect(document.querySelector(".setting-focus")).toHaveTextContent("Warm detail pages");
    // Only the jumped-to row is revealed.
    expect(screen.queryByRole("switch", { name: "Prepare the next episode" })).toBeNull();
  });

  it("shows essential settings of a More options group in the main list", async () => {
    renderApp("/playback/transcoding");
    expect(await screen.findByLabelText("Streams per viewer", {}, WAIT)).toBeVisible();
    expect(screen.getByLabelText("Server-wide limit")).toBeVisible();
    expect(screen.getByRole("button", { name: "Delivery" })).toBeVisible();
    expect(
      screen.queryByRole("button", { name: "More options: Who can watch at once" }),
    ).toBeNull();
    expect(hiddenKeys()).not.toContain("streams-per-viewer");
    expect(tierOf("maxStreams", "server")).toBe("essential");
  });

  it("jumps to the resolution switch when a version setting is unavailable", async () => {
    const versionMode = settingsIndex().find((hit) => hit.key === "oneVersionPerResolution")!;
    expect(versionMode.href).toBe("/releases/profiles");
    expect(tierOf(versionMode.key, versionMode.scope)).toBe("essential");
    renderApp(settingHref(versionMode.href, "sameQualityAlternatives"), {}, (fake) => {
      fake.state.config.resolver.oneVersionPerResolution = true;
    });
    const mode = await screen.findByRole("switch", { name: "One version per resolution" }, WAIT);
    expect(mode).toBeChecked();
    await waitFor(() => expect(document.querySelector(".setting-focus")).toContainElement(mode));
    fireEvent.click(await screen.findByRole("button", { name: "Show all" }, WAIT));
    expect(screen.queryByLabelText("Same-quality versions to offer")).toBeNull();
    expect(screen.queryByLabelText("Offer alternatives at every resolution")).toBeNull();
    fireEvent.click(mode);
    expect(screen.getByLabelText("Same-quality versions to offer")).toHaveValue(1);
    expect(screen.getByLabelText("Offer alternatives at every resolution")).toBeVisible();
  });

  it("jumps to a setting lifted out of More options", async () => {
    renderApp(settingHref("/playback/transcoding", "maxStreams"));
    expect(await screen.findByLabelText("Server-wide limit", {}, WAIT)).toBeVisible();
    await waitFor(() => expect(document.querySelector(".setting-focus")).not.toBeNull(), WAIT);
    expect(document.querySelector(".setting-focus")).toHaveTextContent("Server-wide limit");
  });

  it("does not hide a row that already sits inside More options", async () => {
    renderApp("/cache/preloading");
    fireEvent.click(
      await screen.findByRole(
        "button",
        { name: /^More options: Opening & playback warming/ },
        WAIT,
      ),
    );
    // "opening-window" is tier "more" by its disclosure, yet shows once that is open.
    expect(await screen.findByText("Opening window", {}, WAIT)).toBeVisible();
    expect(hiddenKeys()).not.toContain("opening-window");
  });

  it("shows a row whose key is unknown", async () => {
    renderApp("/cache/preloading");
    expect(
      await screen.findByRole("switch", { name: "Allow opening and resume warming" }, WAIT),
    ).toBeVisible();
    expect(hiddenKeys()).not.toContain("allow-opening-and-resume-warming");
  });
});

describe("setting tiers without a page provider", () => {
  beforeEach(essentialsView);

  it("renders a tiered row when no page bar can reveal it", () => {
    render(
      <MemoryRouter>
        <SettingAnchor id="warm-detail-pages">
          <span>row text</span>
        </SettingAnchor>
      </MemoryRouter>,
    );
    expect(screen.getByText("row text")).toBeVisible();
    expect(hiddenKeys()).toEqual([]);
  });

  it("does not count rows inside a container that is hidden", async () => {
    const { rerender } = render(
      <MemoryRouter>
        <SettingsViewProvider>
          <SettingsViewBar />
          <div hidden>
            <SettingAnchor id="warm-detail-pages">
              <span>a</span>
            </SettingAnchor>
            <SettingAnchor id="prepare-the-next-episode">
              <span>b</span>
            </SettingAnchor>
          </div>
          <SettingAnchor id="keep-resume-points-warm">
            <span>c</span>
          </SettingAnchor>
          <SettingAnchor id="allow-opening-and-resume-warming">
            <span>essential</span>
          </SettingAnchor>
        </SettingsViewProvider>
      </MemoryRouter>,
    );
    await waitFor(() =>
      expect(screen.getByRole("status")).toHaveTextContent("Showing the essentials. 1 more"),
    );
    rerender(
      <MemoryRouter>
        <SettingsViewProvider>
          <SettingsViewBar />
          <div>
            <SettingAnchor id="warm-detail-pages">
              <span>a</span>
            </SettingAnchor>
            <SettingAnchor id="prepare-the-next-episode">
              <span>b</span>
            </SettingAnchor>
          </div>
          <SettingAnchor id="keep-resume-points-warm">
            <span>c</span>
          </SettingAnchor>
          <SettingAnchor id="allow-opening-and-resume-warming">
            <span>essential</span>
          </SettingAnchor>
        </SettingsViewProvider>
      </MemoryRouter>,
    );
    await waitFor(() =>
      expect(screen.getByRole("status")).toHaveTextContent("Showing the essentials. 3 more"),
    );
  });
});

describe("settings index extras", () => {
  const hit = (key: string, href: string): SettingHit => ({ key, title: key, where: "x", href });

  it("adds the rows of an extra file and refuses a duplicate", () => {
    const base = [hit("a", "/p")];
    const merged = mergeIndexRows(base, {
      "./x.ts": { rows: () => [hit("b", "/p"), hit("a", "/q")] },
    });
    expect(merged.map((h) => `${h.key}@${h.href}`)).toEqual(["a@/p", "b@/p", "a@/q"]);
    expect(() => mergeIndexRows(base, { "./x.ts": { rows: () => [hit("a", "/p")] } })).toThrow(
      /duplicate key "a"/,
    );
    expect(() =>
      mergeIndexRows(base, {
        "./x.ts": { rows: () => [hit("c", "/p")] },
        "./y.ts": { rows: () => [hit("c", "/p")] },
      }),
    ).toThrow(/duplicate key "c"/);
  });

  it("loads the real extra folder without clashes", () => {
    expect(settingsIndex().length).toBeGreaterThan(150);
  });
});

describe("a tab with no essential setting", () => {
  beforeEach(essentialsView);

  it("shows all of its settings instead of looking empty", async () => {
    renderApp("/releases/searching");
    // Every setting on this tab is tiered "more": the tab opens in full, with no bar.
    expect(
      await screen.findByText("Releases to keep ready", {}, { timeout: 5000 }),
    ).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Show all" })).toBeNull();
  });
});
