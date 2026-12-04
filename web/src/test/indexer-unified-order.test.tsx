import { fireEvent, screen, waitFor, within } from "@testing-library/react";
import { describe, expect, it } from "vitest";
import type { Indexer, IndexerOrder } from "../lib/types";
import { mergeIndexerRows, nextIndexerPriority } from "../pages/sources/PluginIndexers";
import { calls, renderApp } from "./harness";

const WAIT = { timeout: 4000 };

/** Card names in the Indexers list, top to bottom. */
function listedNames(list: HTMLElement): string[] {
  return within(list)
    .getAllByRole("heading", { level: 3 })
    .map((h) => h.textContent ?? "");
}

describe("Sources › Indexers: one list for built-in and plugin sources", () => {
  it("lists plugin sources as native rows after the owner's indexers, with the identity card above", async () => {
    renderApp("/sources/indexers");
    const list = await screen.findByRole("region", { name: "Indexers" }, WAIT);
    await waitFor(() => expect(within(list).getByText("Easynews")).toBeInTheDocument(), WAIT);
    expect(listedNames(list)).toEqual([
      "Indexer One",
      "Indexer Two",
      "Torrent Tracker",
      "Stream Addon",
      "Anime Tosho",
      "Community Streams",
      "Easynews",
    ]);
    // No separate plugin list; plugin rows carry a Plugin badge, their type
    // tag, and the same reorder and edit controls.
    expect(screen.queryByText("Plugin sources")).toBeNull();
    expect(within(list).getAllByText("Plugin")).toHaveLength(3);
    expect(within(list).getByText("Direct source")).toBeInTheDocument();
    expect(within(list).getAllByText("Stream plugin").length).toBe(2);
    expect(within(list).getByRole("button", { name: "Move Easynews up" })).toBeEnabled();
    expect(within(list).getByRole("button", { name: "Edit Easynews" })).toBeInTheDocument();
    // How Ether identifies itself sits above the list.
    const identity = screen.getByRole("heading", { name: "How Ether identifies itself" });
    expect(identity.compareDocumentPosition(list) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
  });

  it("saves one order across both kinds when a plugin row moves above an indexer", async () => {
    const { fake } = renderApp("/sources/indexers");
    const list = await screen.findByRole("region", { name: "Indexers" }, WAIT);
    fireEvent.click(await within(list).findByRole("button", { name: "Move Anime Tosho up" }, WAIT));
    await waitFor(() => expect(calls(fake, "PUT", "/indexer-order")).toHaveLength(1));
    expect(calls(fake, "PUT", "/indexer-order")[0]!.body).toEqual({
      order: [
        "i1",
        "i2",
        "i3",
        "plugin:org.ether.examples.anime-tosho",
        "i4",
        "plugin:addon.mockstreams",
        "plugin:community.easynews.source",
      ],
    });
    await waitFor(() =>
      expect(listedNames(list).slice(3, 5)).toEqual(["Anime Tosho", "Stream Addon"]),
    );
    // An owner edit keeps the shared priorities instead of renumbering.
    fireEvent.click(within(list).getByRole("button", { name: "Edit Stream Addon" }));
    const drawer = await screen.findByRole("dialog", { name: "Stream Addon" });
    fireEvent.click(within(drawer).getByRole("button", { name: "Save indexer" }));
    await waitFor(() => expect(calls(fake, "PUT", "/config/indexers")).toHaveLength(1));
    const saved = calls(fake, "PUT", "/config/indexers")[0]!.body as Indexer[];
    expect(saved.find((ix) => ix.id === "i4")?.priority).toBe(4);
    await waitFor(() =>
      expect(listedNames(list).slice(3, 5)).toEqual(["Anime Tosho", "Stream Addon"]),
    );
  });

  it("offers only what a plugin honours: its streams switch, a test and no removal", async () => {
    const { fake } = renderApp("/sources/indexers");
    const list = await screen.findByRole("region", { name: "Indexers" }, WAIT);
    fireEvent.click(await within(list).findByRole("button", { name: "Edit Easynews" }, WAIT));
    const drawer = await screen.findByRole("dialog", { name: "Easynews" });
    expect(within(drawer).queryByRole("button", { name: /Remove/ })).toBeNull();
    expect(within(drawer).queryByLabelText("API key")).toBeNull();
    expect(within(drawer).getByRole("button", { name: "Save indexer" })).toBeDisabled();
    fireEvent.click(within(drawer).getByRole("switch", { name: "Enabled" }));
    fireEvent.click(within(drawer).getByRole("button", { name: "Save indexer" }));
    await waitFor(() =>
      expect(calls(fake, "PUT", "/plugins/community.easynews.source/roles")).toHaveLength(1),
    );
    expect(calls(fake, "PUT", "/plugins/community.easynews.source/roles")[0]!.body).toEqual({
      off: ["stream_source"],
    });
    await waitFor(() => {
      const card = within(list).getByText("Easynews").closest("article")!;
      expect(within(card).getByText("Disabled")).toBeInTheDocument();
    });
  });

  it("merges the server order and places new indexers after every placed row", () => {
    const ix = (id: string, priority: number) => ({ id, priority }) as Indexer;
    const indexers = [ix("b", 5), ix("a", 0), ix("new", 9)];
    const order: IndexerOrder = {
      order: ["a", "plugin:p", "b", "plugin:q"],
      plugins: [
        {
          id: "plugin:p",
          plugin: "p",
          name: "P",
          enabled: true,
          pluginEnabled: true,
          placed: true,
          priority: 12,
          rolesOff: [],
        },
        {
          id: "plugin:q",
          plugin: "q",
          name: "Q",
          enabled: true,
          pluginEnabled: true,
          placed: false,
          priority: 1 << 20,
          rolesOff: [],
        },
      ],
    };
    expect(mergeIndexerRows(indexers, order).map((r) => r.id)).toEqual([
      "a",
      "plugin:p",
      "b",
      "plugin:q",
      "new",
    ]);
    expect(mergeIndexerRows(indexers, null).map((r) => r.id)).toEqual(["a", "b", "new"]);
    expect(nextIndexerPriority(indexers, order)).toBe(13);
  });
});
