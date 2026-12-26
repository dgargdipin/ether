import { fireEvent, screen, waitFor } from "@testing-library/react";
import { afterEach, describe, expect, it } from "vitest";
import { loadLocale, t } from "../i18n";
import { settingHref } from "../components/SettingFocus";
import { tierOf } from "../lib/setting-tiers";
import { mergeIndexRows, settingsIndex, type SettingHit } from "../lib/settings-index";
import { renderApp } from "./harness";

const WAIT = { timeout: 5000 };

afterEach(async () => {
  await loadLocale("en");
});

describe("⌘K setting jump", () => {
  it("opens and highlights a setting by key after the language changes", async () => {
    const href = settingHref("/services/tmdb", "minPopularity", "browsable");
    expect(href).toContain("#setting=");
    await loadLocale("fr");
    renderApp(href);
    const field = await screen.findByLabelText(t("Minimum popularity"), {}, WAIT);
    await waitFor(() => expect(document.querySelector(".setting-focus")).not.toBeNull(), WAIT);
    expect(document.querySelector(".setting-focus")).toContainElement(field);
  });

  it("highlights a visible setting without opening anything", async () => {
    renderApp(settingHref("/releases/searching", "start-before-the-health-check-finishes"));
    await waitFor(() => expect(document.querySelector(".setting-focus")).not.toBeNull(), WAIT);
    expect(document.querySelector(".setting-focus")).toHaveTextContent(
      "Start before the health check finishes",
    );
    expect(screen.queryByText("Concurrent checks")).toBeNull();
  });
});

describe("setting visibility and deep links", () => {
  it("resolves a tier from the entry, then the disclosure, else essential", () => {
    expect(tierOf("warm-detail-pages")).toBe("more");
    expect(tierOf("preload-allocation")).toBe("more");
    // No entry, but the index lists it behind "More options".
    expect(tierOf("opening-window")).toBe("more");
    expect(tierOf("allow-opening-and-resume-warming")).toBe("essential");
    expect(tierOf("no-such-setting")).toBe("essential");
    expect(tierOf(undefined)).toBe("essential");
  });

  it("shows previously tiered settings when the page opens", async () => {
    renderApp("/cache/preloading");
    expect(await screen.findByRole("switch", { name: "Warm detail pages" }, WAIT)).toBeVisible();
    expect(screen.queryByRole("button", { name: "Show all" })).toBeNull();
  });

  it("highlights a setting when a jump points at it", async () => {
    renderApp(settingHref("/cache/preloading", "warm-detail-pages"));
    expect(await screen.findByRole("switch", { name: "Warm detail pages" }, WAIT)).toBeVisible();
    await waitFor(
      () => expect(document.querySelector(".setting-focus")).toHaveTextContent("Warm detail pages"),
      WAIT,
    );
  });

  it("shows essential settings of a More options group in the main list", async () => {
    renderApp("/playback/transcoding");
    expect(await screen.findByLabelText("Streams per viewer", {}, WAIT)).toBeVisible();
    expect(screen.getByLabelText("Server-wide limit")).toBeVisible();
    expect(screen.getByRole("button", { name: "Delivery" })).toBeVisible();
    expect(
      screen.queryByRole("button", { name: "More options: Who can watch at once" }),
    ).toBeNull();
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

  it("opens More options and highlights its target when following a link", async () => {
    const hit = settingsIndex().find((entry) => entry.key === "opening-window")!;
    expect(hit.more).toBeTruthy();
    renderApp(settingHref(hit.href, hit.key, hit.more));
    expect(await screen.findByText("Opening window", {}, WAIT)).toBeVisible();
    await waitFor(
      () => expect(document.querySelector(".setting-focus")).toHaveTextContent("Opening window"),
      WAIT,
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
