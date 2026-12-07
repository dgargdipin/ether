import { fireEvent, screen, within } from "@testing-library/react";
import { beforeAll, describe, expect, it, vi } from "vitest";
import { renderAppWith, type ExtraRoute } from "./routes";

const noPlugins: ExtraRoute = (method, path) => {
  if (method !== "GET") return undefined;
  if (path === "/plugins") return { plugins: [] };
  if (path === "/libraries/catalogue-sources") {
    return {
      sources: [
        {
          id: "tmdb-movies",
          name: "TMDB Movies",
          owner: "Built in",
          group: "builtin",
          mediaTypes: ["movie"],
          health: "ok",
          enabled: true,
          libraries: [],
        },
        {
          id: "tmdb-tv",
          name: "TMDB TV shows",
          owner: "Built in",
          group: "builtin",
          mediaTypes: ["show"],
          health: "ok",
          enabled: true,
          libraries: [],
        },
      ],
    };
  }
  return undefined;
};

function copyOf(element: HTMLElement) {
  return metadataHeading((element.textContent ?? "").replace(/\s+/g, " ").trim());
}

function metadataHeading(text: string) {
  return text.replace("Artwork and ratings", "Metadata");
}

const wait = { timeout: 10000 };

beforeAll(async () => {
  await Promise.all([
    import("../pages/settings/pages"),
    import("../pages/libraries/Libraries"),
    import("../pages/sources/Sources"),
  ]);
});

// Baselines were captured on the release integration branch before support
// for content integrations. They record visible group structure and copy.
describe("Console surfaces without installed plugins", () => {
  it("preserves the Integrations overview", async () => {
    renderAppWith("/services", noPlugins);
    const catalogues = await screen.findByRole("region", { name: "Catalogues" }, wait);
    expect(await within(catalogues).findByRole("link", { name: "Manage TMDB" })).toBeVisible();
    const main = screen.getByRole("main");
    // Tabs appear once every enabled section has reported in; wait for the
    // settled set so the snapshot never captures a half-loaded page.
    for (const name of [
      "RPDB",
      "PosterFlow",
      "Plex Media Server Sync",
      "Radarr",
      "Sonarr",
      "Language model",
      "TheIntroDB",
    ]) {
      await within(main).findByRole("tab", { name }, wait);
    }
    expect({
      groups: within(main)
        .getAllByRole("region")
        .map((region) => metadataHeading(region.getAttribute("aria-label") ?? "")),
      tabs: within(main).getAllByRole("tab").map(copyOf),
      copy: copyOf(main),
    }).toMatchSnapshot();
  });

  it("preserves the New library source picker", async () => {
    renderAppWith("/libraries", noPlugins);
    fireEvent.click(await screen.findByRole("button", { name: "New library" }, wait));
    const drawer = await screen.findByRole("dialog", { name: "New library" });
    await within(drawer).findByRole("button", { name: "TMDB Movies" });
    expect({
      headings: within(drawer).getAllByRole("heading").map(copyOf),
      copy: copyOf(drawer),
    }).toMatchSnapshot();
  });

  it("preserves the standard indexer category controls", async ({ onTestFinished }) => {
    // The mock usage totals and the reset countdown both depend on the date.
    vi.setSystemTime(new Date("2026-12-04T01:00:00Z"));
    onTestFinished(() => {
      vi.useRealTimers();
    });
    renderAppWith("/sources/indexers", noPlugins);
    const indexers = await screen.findByRole("region", { name: "Indexers" }, wait);
    const [edit] = await within(indexers).findAllByRole("button", { name: /^Edit / });
    fireEvent.click(edit!);
    const drawer = await screen.findByRole("dialog");
    fireEvent.click(within(drawer).getByRole("button", { name: "More options" }));
    await within(drawer).findByRole("textbox", { name: "TV categories" });
    expect({
      categories: within(drawer)
        .getAllByRole("textbox", { name: / categories$/ })
        .map((field) => ({
          label: field.getAttribute("aria-label"),
          placeholder: field.getAttribute("placeholder"),
        })),
      copy: copyOf(drawer).replace(/resets in \d+ (hours?|minutes?)/, "resets soon"),
    }).toMatchSnapshot();
  });
});
