import { fireEvent, screen, waitFor, within } from "@testing-library/react";
import { describe, expect, it } from "vitest";
import { calls, renderApp } from "./harness";
import { renderAppWith } from "./routes";
import { pluginCollectionHref } from "../pages/collections/links";

describe("plugin catalogue collection handoff", () => {
  it("previews the selected plugin source rather than the default catalogue", async () => {
    const source = "plugin:community.jay-classic-movies-copy/movie-classics";
    const { fake } = renderApp(pluginCollectionHref(source, "Jay Classics & favourites"));
    await waitFor(
      () => {
        const previews = calls(fake, "POST", "/collections/preview");
        expect(previews.length).toBeGreaterThan(0);
        expect(previews.at(-1)?.body).toMatchObject({
          name: "Jay Classics & favourites",
          sources: [{ kind: source }],
        });
      },
      { timeout: 10000 },
    );
  });

  it("opens the owning plugin library’s item drawer from a collection poster", async () => {
    const ref = "pk:demo:book:wind-in-the-willows";
    const title = "The Wind in the Willows";
    const { fake } = renderAppWith("/collections?collection=c1", (method, path) => {
      if (method === "POST" && path === "/collections/preview") {
        return {
          items: [{ key: "8000000001000001", itemRef: ref, type: "movie", title }],
          total: 1,
        };
      }
      if (path === `/libraries/3/item/${encodeURIComponent(ref)}`) {
        return {
          item: { ref, title, level: "book", fields: { author: "Kenneth Grahame" } },
          children: [],
          matches: [],
        };
      }
    });
    const preview = await screen.findByRole("main", { name: "Collection preview" });
    fireEvent.click(await within(preview).findByRole("button", { name: new RegExp(title) }));
    const drawer = await screen.findByRole("dialog", { name: title });
    expect(await within(drawer).findByText("Kenneth Grahame")).toBeVisible();
    expect(calls(fake, "GET", "/libraries/3/item/")).toHaveLength(1);
  });
});
