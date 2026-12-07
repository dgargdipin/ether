import { cleanup, fireEvent, screen, waitFor, within } from "@testing-library/react";
import { afterEach, describe, expect, it } from "vitest";
import {
  FEATURED_BANNER,
  loadDraft,
  pagePath,
  peekDraft,
  storeDraft,
  type PagePreview,
  type PageDoc,
  type PageRow,
  type RowPage,
} from "../lib/pages";
import { recommendationContext } from "../lib/recommendations";
import { blankSpec } from "../lib/rules";
import { calls, renderApp } from "./harness";

const WAIT = { timeout: 4000 };

type PreviewBody = { page?: RowPage; viewer?: number; device: string; at: string };

function lastPreview(fake: Parameters<typeof calls>[0]): PreviewBody {
  return calls(fake, "POST", "/pages/home/preview").at(-1)!.body as PreviewBody;
}

function showAlex() {
  sessionStorage.setItem("ether.recommendations.scopes", JSON.stringify({ 1: "everyone" }));
}

async function home(as: number | "everyone" = 1) {
  if (as === 1) showAlex();
  const r = renderApp(`/recommendations?as=${as}`);
  await screen.findByRole("region", { name: "#1: Continue Watching" }, WAIT);
  return r;
}

async function rowAction(row: string, action: string) {
  fireEvent.click(await screen.findByRole("button", { name: `Actions for ${row}` }, WAIT));
  fireEvent.click(await screen.findByRole("menuitem", { name: action }, WAIT));
}

async function pageDetails() {
  const summary = await screen.findByText("Page details", { selector: "summary" }, WAIT);
  summary.closest("details")!.open = true;
}

async function availableRows() {
  const summary = await screen.findByText(
    /^More rows Ether can add/,
    { selector: "summary" },
    WAIT,
  );
  summary.closest("details")!.open = true;
  return within(summary.closest("details")!);
}

afterEach(() => {
  localStorage.clear();
  sessionStorage.clear();
});

describe("Recommendations designer", () => {
  it("shows the page as the one list of rows, with placement, kind and fan-out", async () => {
    const { fake } = await home(1);
    const cw = screen.getByRole("region", { name: "#1: Continue Watching" });
    expect(within(cw).getByText("Always #1")).toBeInTheDocument();
    expect(within(cw).getByText("Each viewer sees their own titles")).toBeVisible();
    expect(within(cw).getAllByRole("img").length).toBeGreaterThan(0);
    const tonight = screen.getByRole("region", { name: "#2: Tonight" });
    expect(within(tonight).getByText("Only in Vela")).toBeInTheDocument();
    expect(tonight).toHaveTextContent("Shows tonight’s sports in Vela");
    expect(screen.getByRole("region", { name: "#4: Trending Movies" })).toBeInTheDocument();
    expect(screen.getByRole("region", { name: "#5: Trending TV Shows" })).toBeInTheDocument();
    // The saved page is previewed for the selected viewer.
    const body = lastPreview(fake);
    expect(body.page).toBeUndefined();
    expect(body.viewer).toBe(1);
    expect(body.device).toBe("tv");
    // No row list outside the page.
    expect(screen.queryByRole("tab", { name: "Overrides" })).toBeNull();
    expect(screen.getByRole("heading", { name: "Home screens" })).toBeInTheDocument();
  });

  it("previews Everyone without selecting a viewer or showing their watch history", async () => {
    const { fake } = renderApp("/recommendations?as=everyone");
    const row = await screen.findByRole("region", { name: "#1: Continue Watching" }, WAIT);
    expect(within(row).getByText("Each viewer’s own — fills in per person")).toBeInTheDocument();
    expect(within(row).queryAllByRole("img")).toHaveLength(0);
    expect(lastPreview(fake)).not.toHaveProperty("viewer");
  });

  it("previews Everyone without borrowing watch history and remembers the choice", async () => {
    const { fake } = await home();
    fireEvent.click(screen.getByRole("button", { name: "Whose screen" }));
    fireEvent.click(await screen.findByRole("option", { name: /^Everyone/ }, WAIT));
    await waitFor(() => expect(lastPreview(fake).viewer).toBeUndefined(), WAIT);
    cleanup();
    const next = renderApp("/recommendations");
    await waitFor(
      () => expect(calls(next.fake, "POST", "/pages/home/preview").length).toBeGreaterThan(0),
      WAIT,
    );
    expect(lastPreview(next.fake).viewer).toBeUndefined();
    expect(screen.getByRole("button", { name: "Whose screen" })).toHaveTextContent("Everyone");
    const row = await screen.findByRole("region", { name: "#1: Continue Watching" }, WAIT);
    expect(within(row).getByText("Each viewer’s own — fills in per person")).toBeVisible();
    expect(within(row).queryAllByRole("img")).toHaveLength(0);
  });

  it("opens Edit on a named Web preview and pins for that viewer from the same toolbar", async () => {
    const { fake } = renderApp("/recommendations?page=home&as=2");
    await screen.findByRole("region", { name: "#1: Continue Watching" }, WAIT);
    fireEvent.click(screen.getByRole("button", { name: /Preview on:/ }));
    fireEvent.click(screen.getByRole("button", { name: "Device" }));
    fireEvent.click(screen.getByRole("option", { name: "Web" }));
    await waitFor(
      () => expect(lastPreview(fake)).toMatchObject({ device: "web", viewer: 2 }),
      WAIT,
    );
    fireEvent.click(screen.getByRole("button", { name: /Preview on:/ }));
    const title = await screen.findByRole("button", { name: "Edit Continue Watching" }, WAIT);
    fireEvent.click(title);
    const scope = await screen.findByRole("group", { name: "Who should see this change?" }, WAIT);
    expect(scope.closest("[data-workspace-scroll]")?.firstElementChild).toContainElement(scope);
    fireEvent.click(within(scope).getByRole("button", { name: "Just for Sam Rivera" }));
    const drawer = await screen.findByRole("dialog", { name: "Continue Watching" }, WAIT);
    fireEvent.click(within(drawer).getAllByRole("button", { name: "Close" }).at(-1)!);
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull(), WAIT);
    const keep = await screen.findAllByRole("button", { name: "Keep in this spot" }, WAIT);
    fireEvent.click(keep[0]!);
    await waitFor(() => {
      const preview = lastPreview(fake);
      expect(preview.viewer).toBe(2);
      expect(preview.page?.variants?.find((variant) => variant.viewer === 2)?.rows).toEqual(
        expect.arrayContaining([
          expect.objectContaining({
            placement: expect.objectContaining({ mode: "pinned" }),
          }),
        ]),
      );
    }, WAIT);
  });

  it("offers the four collection placements and keeps the progress row first by default", async () => {
    showAlex();
    renderApp("/recommendations?page=home&add=collection:c1&as=1");
    const choice = within(
      await screen.findByRole("dialog", { name: "Where should Edge of Your Seat go?" }, WAIT),
    );
    expect(
      choice.getByRole("radio", { name: "Just below Continue Watching (recommended)" }),
    ).toBeChecked();
    expect(choice.getAllByRole("radio")).toHaveLength(4);
    expect(peekDraft("home")).toBeNull();
    fireEvent.click(choice.getByRole("button", { name: "Add to Home" }));
    await waitFor(() => {
      const page = peekDraft("home");
      expect(page?.rows.find(({ source }) => source.kind === "continue")?.placement.position).toBe(
        1,
      );
      expect(
        page?.rows.find(({ source }) => source.params?.collection === "c1")?.placement.position,
      ).toBe(2);
    });
  });

  it("configures and previews how a collection card opens from its own row", async () => {
    const { fake } = await home();
    expect(screen.getByRole("button", { name: "Page settings" })).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: "Add a row" }));
    const drawer = within(await screen.findByRole("dialog", {}, WAIT));
    fireEvent.click(await drawer.findByRole("button", { name: "Collections" }, WAIT));
    const opening = within(
      await drawer.findByRole("region", { name: "When a collection card opens in Vela" }, WAIT),
    );
    expect(opening.getByRole("radio", { name: "Open the full grid" })).toHaveAttribute(
      "aria-checked",
      "true",
    );
    fireEvent.click(drawer.getByRole("button", { name: "Add a collection" }));
    fireEvent.click(screen.getByRole("menuitemradio", { name: "Edge of Your Seat" }));
    fireEvent.click(opening.getByRole("radio", { name: "Open as a page of rows" }));
    const days = await opening.findByRole("spinbutton", { name: "Days" }, WAIT);
    expect(days).toHaveAttribute("min", "1");
    expect(days).toHaveAttribute("max", "365");
    fireEvent.click(opening.getByRole("button", { name: "Preview collection page" }));
    const popular = within(await opening.findByRole("region", { name: "Popular" }, WAIT));
    expect(popular.getAllByRole("listitem").length).toBeGreaterThan(0);
    expect(opening.getByRole("heading", { name: "Edge of Your Seat" })).toBeInTheDocument();
    expect(opening.getByText("See all")).toBeInTheDocument();
    fireEvent.click(drawer.getByRole("button", { name: "Add to Home" }));
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(calls(fake, "PUT", "/pages/home")).toHaveLength(1), WAIT);
    const saved = calls(fake, "PUT", "/pages/home")[0]!.body as RowPage;
    expect(
      saved.rows
        .find((row) => row.source.kind === "collection-cards")
        ?.collectionPage?.rows.map((row) => row.source.kind),
    ).toEqual(["collection-recent", "collection-popular"]);
  });

  it("adds a row in place: + at #3, pick a source, the rows appear in the draft, then save", async () => {
    const { fake } = await home();
    fireEvent.click(screen.getByRole("button", { name: "Add a row at position 3" }));
    const drawer = await screen.findByRole("dialog", {}, WAIT);
    expect(within(drawer).getByText("What fills this row?")).toBeInTheDocument();
    fireEvent.click(await within(drawer).findByRole("button", { name: "Top rated" }, WAIT));
    expect(
      await within(drawer).findByRole("region", { name: "Libraries" }, WAIT),
    ).toBeInTheDocument();
    expect(
      within(drawer).getByRole("button", { name: "Move the existing row here" }),
    ).toBeInTheDocument();
    fireEvent.click(within(drawer).getByRole("button", { name: "Add another copy" }));
    // The new rows preview in place, outlined as new, before anything is added.
    await waitFor(
      () => expect(screen.getByRole("region", { name: "#3: Top rated" })).toBeInTheDocument(),
      WAIT,
    );
    expect(
      within(screen.getByRole("region", { name: "#3: Top rated" })).getByText("Not added yet"),
    ).toBeInTheDocument();
    const added = await waitFor(() => {
      const row = lastPreview(fake).page?.rows.find(
        (r) => r.source.kind === "top-rated" && !r.name,
      );
      expect(row).toBeDefined();
      return row!;
    }, WAIT);
    expect(added.placement).toMatchObject({ mode: "pinned", position: 3 });
    expect(added.scope.perLibrary).toBeFalsy();
    expect(added.id).toMatch(/^r[a-z0-9]{8}$/);

    fireEvent.click(within(drawer).getByRole("button", { name: "Add to Home" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull(), WAIT);
    expect(screen.getByRole("button", { name: /^\d+ changes?$/ })).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(calls(fake, "PUT", "/pages/home")).toHaveLength(1), WAIT);
    const put = calls(fake, "PUT", "/pages/home")[0]!.body as RowPage;
    expect(put.rows.some((r) => r.id === added.id)).toBe(true);
    await waitFor(
      () => expect(screen.queryByRole("button", { name: /^\d+ changes?$/ })).toBeNull(),
      WAIT,
    );
  });

  it("shows and can reorder the seeded TV rows before the library page has ever been saved", async () => {
    const key = "library:2/recommended";
    const endpoint = pagePath(key);
    const { fake } = renderApp(`/recommendations?page=${encodeURIComponent(key)}&as=everyone`);
    const row = await screen.findByRole("region", { name: "#1: Continue Watching" }, WAIT);
    expect(row).toHaveTextContent("Always #1");
    expect(row).toHaveTextContent("Each viewer’s own");
    expect(within(row).queryAllByRole("img")).toHaveLength(0);
    expect(screen.getByRole("region", { name: "#2: Up Next" })).toHaveTextContent(
      "Each viewer’s own",
    );
    expect(screen.getByText("Applies to: Vela, Silo, Jellyfin, Emby, Plex")).toBeVisible();
    const request = calls(fake, "POST", `${endpoint}/preview`).at(-1)?.body as PreviewBody;
    expect(request.page).toBeUndefined();
    expect(request).not.toHaveProperty("viewer");
    expect(calls(fake, "PUT", "/pages")).toHaveLength(0);
    expect(peekDraft(key)).toBeNull();
    fireEvent.click(screen.getByRole("button", { name: "Change the order" }));
    expect(row).toContainElement(document.activeElement as HTMLElement);
    fireEvent.click(within(row).getByRole("button", { name: "Move down" }));
    expect(await screen.findByRole("region", { name: "#1: Up Next" }, WAIT)).toBeVisible();
    expect(screen.getByRole("region", { name: "#2: Continue Watching" })).toBeVisible();
  });

  it("shares a page with Collections without passing along a preview-only viewer", async () => {
    await home();
    fireEvent.click(screen.getByRole("button", { name: "Whose screen" }));
    fireEvent.click(await screen.findByRole("option", { name: /The Kids/ }, WAIT));
    await waitFor(() => expect(recommendationContext()).toEqual({ page: "home", viewer: null }));
    fireEvent.click(screen.getByRole("button", { name: "Page settings" }));
    const prompt = await screen.findByRole("group", { name: "Who should see this change?" }, WAIT);
    fireEvent.click(within(prompt).getByRole("button", { name: "Just for The Kids" }));
    await waitFor(() => expect(recommendationContext()).toEqual({ page: "home", viewer: 3 }));
  });

  it("offers to replace an existing source without adding another row", async () => {
    const key = "library:1/recommended";
    renderApp(`/recommendations?page=${encodeURIComponent(key)}`);
    const trending = await screen.findByRole("region", { name: /^#\d+: Trending$/ }, WAIT);
    fireEvent.click(within(trending).getByRole("button", { name: "Edit Trending" }));
    const drawer = within(await screen.findByRole("dialog", {}, WAIT));
    fireEvent.click(drawer.getByRole("button", { name: /^Change$/ }));
    expect(screen.getByRole("dialog", { name: "Change what this row shows" })).toBeInTheDocument();
    fireEvent.click(await drawer.findByRole("button", { name: "Edge of Your Seat" }, WAIT));
    expect(drawer.queryByText(/Adds one row/)).toBeNull();
    fireEvent.click(drawer.getByRole("button", { name: "Replace" }));
    expect(
      await screen.findByRole("region", { name: /^#\d+: Edge of Your Seat$/ }, WAIT),
    ).toBeVisible();
    const rows = peekDraft(key)?.rows;
    expect(rows?.filter((row) => row.source.kind === "collection")).toHaveLength(1);
    expect(rows?.find((row) => row.source.kind === "trending")).toBeUndefined();
  });

  it("keeps the TV progress pins when a new collection is set to Ether picks", async () => {
    const key = "library:2/recommended";
    renderApp(`/recommendations?page=${encodeURIComponent(key)}`);
    await screen.findByRole("region", { name: /^#1:/ }, WAIT);
    fireEvent.click(screen.getByRole("button", { name: "Add a row" }));
    const picker = within(await screen.findByRole("dialog", {}, WAIT));
    fireEvent.click(await picker.findByRole("button", { name: "Edge of Your Seat" }, WAIT));
    picker.getByText("Exact position").closest("details")!.open = true;
    expect(picker.getByRole("spinbutton", { name: "Position" })).toHaveValue("2");
    fireEvent.click(picker.getByRole("radio", { name: "Ether picks" }));
    expect(peekDraft(key)).toBeNull();
    fireEvent.click(picker.getByRole("button", { name: /^Add to TV Shows/ }));
    const draft = await waitFor(() => {
      const page = peekDraft(key);
      expect(page).not.toBeNull();
      return page!;
    }, WAIT);
    expect(draft.rows.find((row) => row.source.kind === "collection")?.placement.mode).toBe("auto");
    expect(draft.rows.find((row) => row.source.kind === "continue")?.placement.position).toBe(1);
    expect(draft.rows.find((row) => row.source.kind === "up-next")?.placement.position).toBe(2);
  });

  it("uses the next free fixed slot and moves only when the typed position is committed", async () => {
    await home();
    const banner = screen.getByRole("region", { name: "Featured banner" });
    const shelf = (await availableRows()).getByRole("region", { name: "Edge of Your Seat" });
    expect(banner.compareDocumentPosition(shelf) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    fireEvent.click(within(shelf).getByRole("button", { name: "Edit Edge of Your Seat" }));
    const drawer = within(await screen.findByRole("dialog", {}, WAIT));
    fireEvent.click(drawer.getByRole("radio", { name: /^Always #/ }));
    drawer.getByText("Exact position").closest("details")!.open = true;
    const position = drawer.getByRole("spinbutton", { name: "Position" });
    expect(position).toHaveValue("5");
    const before = peekDraft("home")!.rows;
    fireEvent.change(position, { target: { value: "2" } });
    expect(peekDraft("home")!.rows).toEqual(before);
    fireEvent.blur(position);
    const after = peekDraft("home")!.rows;
    expect(before[0]?.source.kind).toBe(FEATURED_BANNER);
    expect(after[0]).toEqual(before[0]);
    const shelves = before.filter((row) => row.source.kind !== FEATURED_BANNER);
    const moved = shelves.find((row) => row.source.kind === "collection")!;
    expect(after[2]).toMatchObject({ id: moved.id, placement: { mode: "pinned", position: 2 } });
    const orderAndMode = (rows: PageRow[]) =>
      rows.filter((row) => row.id !== moved.id).map((row) => [row.id, row.placement.mode]);
    expect(orderAndMode(after)).toEqual(orderAndMode(before));
  });

  it("edits title filters in the neutral Content preview and removes rows from the same drawer", async () => {
    const { fake } = await home("everyone");
    fireEvent.click(screen.getByRole("button", { name: "Edit Continue Watching" }));
    const drawer = await screen.findByRole("dialog", {}, WAIT);
    expect(within(drawer).getByRole("tab", { name: "Settings" })).toBeInTheDocument();
    expect(within(drawer).getByRole("tab", { name: "Content" })).toBeInTheDocument();
    expect(within(drawer).queryByRole("switch", { name: "Hide watched" })).toBeNull();
    fireEvent.click(within(drawer).getByRole("tab", { name: "Content" }));
    expect(
      await within(drawer).findByText("Each viewer’s own — fills in per person", {}, WAIT),
    ).toBeVisible();
    expect(within(drawer).queryByText("Nothing for this viewer right now.")).toBeNull();
    fireEvent.click(within(drawer).getByRole("switch", { name: "Hide watched" }));
    await waitFor(() => {
      const page = lastPreview(fake).page;
      const cw = page?.rows.find((r) => r.source.kind === "continue");
      expect(cw?.look.hideWatched).toBe(true);
    }, WAIT);
    await waitFor(() => {
      const content = calls(fake, "POST", "/pages/home/rows/preview").at(-1)?.body as PreviewBody;
      expect(content).toMatchObject({ device: "tv", at: lastPreview(fake).at });
      expect(content).not.toHaveProperty("viewer");
      expect(
        content.page?.rows.find((row) => row.source.kind === "continue")?.look.hideWatched,
      ).toBe(true);
    }, WAIT);
    fireEvent.click(within(drawer).getByRole("button", { name: "Remove from Home" }));
    await waitFor(() => {
      const page = lastPreview(fake).page;
      expect(page?.rows.some((r) => r.source.kind === "continue")).toBe(false);
    }, WAIT);
  });

  it("keeps the draft when you leave and restores it, then Discard drops it", async () => {
    await home();
    await rowAction("Continue Watching", "Remove from Home");
    expect(await screen.findByRole("button", { name: /^\d+ changes?$/ }, WAIT)).toBeInTheDocument();
    await waitFor(() => expect(peekDraft("home")).not.toBeNull(), WAIT);
    cleanup();
    renderApp("/recommendations");
    expect(await screen.findByRole("button", { name: /^\d+ changes?$/ }, WAIT)).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: /Discard/ }));
    const confirm = within(
      await screen.findByRole("dialog", { name: "Discard page changes?" }, WAIT),
    );
    expect(confirm.getByText(/unsaved changes?\./)).toBeInTheDocument();
    fireEvent.click(confirm.getByRole("button", { name: "Discard" }));
    await waitFor(() =>
      expect(screen.queryByRole("button", { name: /^\d+ changes?$/ })).toBeNull(),
    );
    expect(peekDraft("home")).toBeNull();
  });

  it("says when someone else saved the page first", async () => {
    const { fake } = await home();
    await rowAction("Continue Watching", "Remove from Home");
    await screen.findByRole("button", { name: /^\d+ changes?$/ }, WAIT);
    // Another owner edits the same row first.
    const savedBefore = (await fake
      .fetch("/ether/api/pages/home")
      .then((response) => response.json())) as PageDoc;
    await fake.fetch("/ether/api/pages/home", {
      method: "PUT",
      headers: { "If-Match": "0" },
      body: JSON.stringify({
        ...savedBefore.page,
        rows: savedBefore.page.rows.map((row) =>
          row.source.kind === "continue" ? { ...row, name: "Their change" } : row,
        ),
      }),
    });
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    expect(
      await screen.findByText(/Someone else saved this page while you were editing/, {}, WAIT),
    ).toBeInTheDocument();
  });

  it("reapplies a viewer hide after an unrelated shared save", async () => {
    const { fake } = renderApp("/recommendations?editing=2");
    await rowAction("Continue Watching", "Hide for Sam Rivera (others keep it)");
    const current = (await fake
      .fetch("/ether/api/pages/home")
      .then((response) => response.json())) as PageDoc;
    await fake.fetch("/ether/api/pages/home", {
      method: "PUT",
      headers: { "If-Match": String(current.page.revision) },
      body: JSON.stringify({ ...current.page, length: { rows: 12 } }),
    });
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(peekDraft("home")).toBeNull(), WAIT);
    const latest = (await fake
      .fetch("/ether/api/pages/home")
      .then((response) => response.json())) as PageDoc;
    expect(latest.page.length.rows).toBe(12);
    const row = latest.page.rows.find((row) => row.source.kind === "continue")!;
    expect(latest.page.variants?.find((variant) => variant.viewer === 2)?.rows).toContainEqual(
      expect.objectContaining({
        row: row.id,
        placement: expect.objectContaining({ mode: "hide" }),
      }),
    );
  });

  it("moves a fixed row down past a neighboring pin for one viewer", async () => {
    renderApp("/recommendations?editing=3");
    const row = await screen.findByRole("region", { name: "#1: Continue Watching" }, WAIT);
    fireEvent.click(within(row).getByRole("button", { name: "Move down" }));
    await screen.findByRole("region", { name: "#2: Continue Watching" }, WAIT);
    fireEvent.click(screen.getByRole("button", { name: "1 change" }));
    expect(screen.getByText("Moved Continue Watching to #2 for The Kids")).toBeInTheDocument();
    const page = peekDraft("home")!;
    expect(page.rows.find((entry) => entry.source.kind === "continue")?.placement.position).toBe(1);
    expect(
      page.variants
        ?.find((variant) => variant.viewer === 3)
        ?.rows.map((entry) => entry.placement?.position),
    ).toEqual([1, 2]);
  });

  it("does not recover a submitted viewer collection move after Save or reload", async () => {
    const url = "/recommendations?page=home&editing=3&add=collection:family-night&position=1";
    const { fake } = renderApp(url, {}, (fixture) => {
      fixture.state.collections.push({
        ...blankSpec("movie"),
        id: "family-night",
        name: "Family Movie Night",
        itemCount: 20,
      });
    });
    const added = await screen.findByRole("region", { name: "#1: Family Movie Night" }, WAIT);
    const drawer = await screen.findByRole("dialog", {}, WAIT);
    fireEvent.click(
      within(drawer)
        .getAllByRole("button", { name: /^Close$/ })
        .at(-1)!,
    );
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(peekDraft("home")).toBeNull(), WAIT);
    fireEvent.click(within(added).getByRole("button", { name: "Move down" }));
    await screen.findByRole("region", { name: "#2: Family Movie Night" }, WAIT);
    const submitted = peekDraft("home")!;
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(peekDraft("home")).toBeNull(), WAIT);
    expect(screen.queryByRole("button", { name: "Recover draft" })).toBeNull();

    // A previous console could leave this exact submitted draft behind.
    storeDraft(submitted, "home", submitted.revision);
    cleanup();
    renderApp("/recommendations?editing=3", {}, (next) => {
      next.fetch = fake.fetch;
    });
    await screen.findByRole("region", { name: "#2: Family Movie Night" }, WAIT);
    expect(screen.queryByRole("button", { name: /^\d+ changes?$/ })).toBeNull();
    expect(screen.queryByRole("button", { name: "Recover draft" })).toBeNull();
    expect(peekDraft("home")).toBeNull();
  });

  it("shows when the viewer’s personal picks are still being prepared", async () => {
    renderApp("/recommendations?as=3", {}, (fake) => {
      const fetch = fake.fetch;
      fake.fetch = async (input, init) => {
        const response = await fetch(input, init);
        if (!String(input).endsWith("/pages/home/preview")) return response;
        return Response.json({ ...(await response.json()), personalPicksPendingFor: "Marcus" });
      };
    });
    expect(
      await screen.findByText("Personal picks are still being prepared for Marcus", {}, WAIT),
    ).toHaveAttribute("role", "status");
  });

  it("numbers each emitted rotating shelf even when both use the same settings", async () => {
    showAlex();
    renderApp("/recommendations?as=1", {}, (fake) => {
      const fetch = fake.fetch;
      fake.fetch = async (input, init) => {
        const response = await fetch(input, init);
        if (!String(input).endsWith("/pages/home/preview")) return response;
        const preview = (await response.json()) as PagePreview;
        const rows = preview.rows ?? [];
        const index = rows.findIndex((row) => !row.ghost && row.kind === "because-you-watched");
        if (index < 0) return Response.json(preview);
        const row = rows[index]!;
        rows.splice(
          index,
          1,
          {
            ...row,
            kind: "more-from-person",
            title: "More from North",
            displayName: "More from people",
            variantLabel: "More from West",
            hubId: "north",
          },
          { ...row, kind: "more-from-person", title: "More from South", hubId: "south" },
        );
        preview.summary.rows++;
        return Response.json({ ...preview, rows });
      };
    });
    const north = await screen.findByRole("region", { name: /^#\d+: More from North$/ }, WAIT);
    const south = screen.getByRole("region", { name: /^#\d+: More from South$/ });
    const slot = (element: HTMLElement) =>
      Number(element.getAttribute("aria-label")?.match(/^#(\d+):/)?.[1]);
    expect(slot(south)).toBe(slot(north) + 1);
  });

  it("keeps saved safety settings when applying a child preset and opting in to its keyword blocks", async () => {
    const { fake } = renderApp("/recommendations?editing=3");
    await fake.fetch("/ether/api/safety/policies/3", {
      method: "PUT",
      body: JSON.stringify({
        blockedGenres: ["Horror", "Thriller"],
        blockedKeywords: ["violence"],
        remoteDisabled: true,
        maxBitrateKbps: 4000,
      }),
    });
    const row = await screen.findByRole("region", { name: "#1: Continue Watching" }, WAIT);
    fireEvent.click(within(row).getByRole("button", { name: "Move down" }));
    await screen.findByRole("button", { name: "Save" }, WAIT);
    fireEvent.click(await screen.findByRole("button", { name: "Make a kid’s Home" }, WAIT));
    const setup = await screen.findByRole("dialog", { name: "Set up The Kids as a child" }, WAIT);
    const wizard = within(setup);
    expect(await wizard.findByLabelText("Blocked genres", {}, WAIT)).toHaveValue(
      "Horror, Thriller",
    );
    expect(wizard.getByLabelText("Blocked keywords")).toHaveValue("violence");
    fireEvent.click(wizard.getByRole("radio", { name: "Family" }));
    expect(await wizard.findByLabelText("Bedtime starts", {}, WAIT)).toHaveValue("20:00");
    expect(wizard.getByRole("switch", { name: "Bedtime" })).not.toBeChecked();
    fireEvent.click(
      await wizard.findByRole("checkbox", { name: /^Add the preset’s blocked terms/ }, WAIT),
    );
    const next = wizard.getByRole("button", { name: "Next" });
    fireEvent.click(next);
    await waitFor(() => expect(next).toBeEnabled(), WAIT);
    expect(
      wizard.getAllByText("This library has titles the PG limit will hide").length,
    ).toBeGreaterThan(0);
    fireEvent.click(next);
    expect(wizard.queryByText("Tonight")).toBeNull();
    fireEvent.click(wizard.getByRole("switch", { name: "Only rows I choose" }));
    expect(wizard.getByText("Their Home will only show the rows you tick.")).toBeVisible();
    const chosen = wizard.getByRole("checkbox", { name: "Tonight" });
    expect(chosen).not.toBeChecked();
    fireEvent.click(chosen);
    fireEvent.click(wizard.getByRole("radio", { name: /^Only rows you choose/ }));
    fireEvent.click(next);
    expect(
      wizard.getByText("Every page, search and library only shows PG and below."),
    ).toBeVisible();
    expect(wizard.getByText("Keeps: Horror, Thriller")).toBeVisible();
    expect(wizard.getByText("Keeps: violence")).toBeVisible();
    expect(wizard.getByText("Adds: pornography, erotic movie")).toBeVisible();
    expect(wizard.getByText("Off", { exact: true })).toBeVisible();
    expect(wizard.queryByRole("radio", { name: /^Only rows you choose/ })).toBeNull();
    expect(screen.getAllByRole("button", { name: "Save", hidden: true })).toHaveLength(1);
    fireEvent.click(wizard.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(setup).not.toBeInTheDocument(), WAIT);
    screen.getByText("Viewer access", { selector: "summary" }).closest("details")!.open = true;
    expect(screen.getByRole("switch", { name: "Let Ether add rows" })).not.toBeChecked();
    const writes = calls(fake, "PUT", "/safety/policies/3");
    expect(writes).toHaveLength(2);
    expect(writes.at(-1)?.body).toMatchObject({
      blockedGenres: ["Horror", "Thriller"],
      blockedKeywords: ["violence", "pornography", "erotic movie"],
      remoteDisabled: true,
      maxBitrateKbps: 4000,
    });
    expect(writes.at(-1)?.body).not.toHaveProperty("bedtime");
    expect(calls(fake, "PUT", "/pages/library:")).toHaveLength(2);
    expect(calls(fake, "PUT", "/pages/home")).toHaveLength(1);
    const home = calls(fake, "PUT", "/pages/home")[0]!.body as RowPage;
    const tonight = home.rows.find((row) => row.source.kind === "surface:sports:tonight");
    expect(home.variants?.find((variant) => variant.viewer === 3)?.rows).toEqual(
      expect.arrayContaining([
        expect.objectContaining({
          row: tonight?.id,
          placement: expect.objectContaining({ mode: "pinned" }),
        }),
      ]),
    );
    expect(home.variants?.find((variant) => variant.viewer === 3)?.rows).toEqual(
      expect.arrayContaining([
        expect.objectContaining({ look: expect.objectContaining({ bannerSource: "first-row" }) }),
      ]),
    );
    expect(peekDraft("home")).toBeNull();
  });

  it("previews as a child: the access strip and rows hidden for them", async () => {
    const { fake } = renderApp("/recommendations?as=3");
    const strip = await screen.findByLabelText("Viewer access", {}, WAIT);
    expect(strip).toHaveTextContent("The Kids · age limit PG");
    expect(strip).toHaveTextContent(/Sees \d+ of \d+ libraries \(not Anime Shows\)/);
    expect(lastPreview(fake).viewer).toBe(3);
    const banner = within(screen.getByRole("region", { name: "Featured banner" }));
    const heroCards = banner.getAllByRole("img");
    expect(heroCards.length).toBeGreaterThan(0);
    expect(banner.getAllByText(/^(G|PG|TV-Y7|TV-PG)$/)).toHaveLength(heroCards.length);
    expect(screen.queryByRole("img", { name: "Nature at Night" })).toBeNull();
    fireEvent.click(screen.getByRole("button", { name: "Edit Continue Watching" }));
    const scope = within(
      await screen.findByRole("group", { name: "Who should see this change?" }, WAIT),
    );
    fireEvent.click(scope.getByRole("button", { name: "Everyone" }));
    const drawer = within(await screen.findByRole("dialog", {}, WAIT));
    fireEvent.click(drawer.getByRole("radio", { name: "Only…" }));
    await waitFor(() => {
      const row = lastPreview(fake).page?.rows.find((row) => row.source.kind === "continue");
      expect(row?.placement.audience).toEqual({
        mode: "only",
        viewers: [3],
      });
    }, WAIT);
    fireEvent.click(drawer.getByRole("button", { name: "The Kids" }));
    expect(drawer.getByText("Choose at least one viewer for this row.")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Save" })).toBeDisabled();
  });

  it("edits for one viewer: changes become theirs, and Reset to Everyone drops them", async () => {
    const { fake } = renderApp("/recommendations?editing=2");
    await screen.findByRole("region", { name: "#1: Continue Watching" }, WAIT);
    expect(screen.getByText(/Changing Home just for Sam Rivera/)).toBeInTheDocument();
    screen.getByText("Viewer access", { selector: "summary" }).closest("details")!.open = true;
    expect(screen.getByRole("link", { name: "Set Parental controls →" })).toHaveAttribute(
      "href",
      "/viewers/2/limits",
    );
    expect((await availableRows()).getByRole("region", { name: "Tonight" })).toHaveTextContent(
      "hides this row when empty",
    );
    await rowAction("Continue Watching", "Hide for Sam Rivera (others keep it)");
    await waitFor(() => {
      const page = lastPreview(fake).page!;
      const cw = page.rows.find((r) => r.source.kind === "continue")!;
      expect(cw.placement.mode).toBe("pinned");
      const v = page.variants?.find((x) => x.viewer === 2);
      expect(v?.rows.find((o) => o.row === cw.id)?.placement?.mode).toBe("hide");
    }, WAIT);
    await availableRows();
    await rowAction("Continue Watching", "Show again");
    expect(peekDraft("home")).toBeNull();
  });

  it("Remove takes a page row off the page; no hidden row is left behind", async () => {
    const { fake } = await home();
    await rowAction("Continue Watching", "Remove from Home");
    await waitFor(() => {
      const page = lastPreview(fake).page!;
      expect(page.rows.some((r) => r.source.kind === "continue")).toBe(false);
    }, WAIT);
  });

  it("appends the suggested rows the page does not have", async () => {
    const { fake } = await home();
    const before = lastPreview(fake).page;
    expect(before).toBeUndefined();
    await pageDetails();
    fireEvent.click(screen.getByRole("button", { name: "Add suggested rows" }));
    await waitFor(() => {
      const page = lastPreview(fake).page!;
      // New defaults come in as Auto rows; the page's own Continue Watching keeps its pin.
      const gems = page.rows.find((r) => r.source.kind === "hidden-gems");
      expect(gems?.placement.mode).toBe("auto");
      expect(page.rows.filter((r) => r.source.kind === "continue")).toHaveLength(1);
      expect(page.rows.find((r) => r.name === "Trending Now")?.placement.mode).toBe("auto");
    }, WAIT);
  });

  it("opens the page and row a link names", async () => {
    renderApp("/recommendations?page=library:9/home");
    await waitFor(
      () => expect(screen.getByRole("button", { name: "Page" })).toHaveTextContent("Music"),
      WAIT,
    );
    fireEvent.click(screen.getByRole("button", { name: "Page settings" }));
    const drawer = await screen.findByRole("dialog", {}, WAIT);
    expect(within(drawer).getByRole("region", { name: "This library" })).toBeInTheDocument();
  });
});

/** Home with the given rows and variants. */
function homeWith(rows: PageRow[], variants: RowPage["variants"] = [], template?: Promise<void>) {
  showAlex();
  return renderApp("/recommendations?as=1", {}, (fake) => {
    const fetch = fake.fetch;
    let saved: RowPage | undefined;
    fake.fetch = async (input, init) => {
      const path = String(input);
      if (path.endsWith("/pages/home/template") && template) await template;
      if (path.endsWith("/pages/home/preview") && saved && typeof init?.body === "string") {
        // An unedited draft isn't sent: preview these rows, not the fake's own.
        const body = JSON.parse(init.body) as PreviewBody;
        if (!body.page) init = { ...init, body: JSON.stringify({ ...body, page: saved }) };
      }
      const response = await fetch(input, init);
      if (path.endsWith("/pages/home") && (!init?.method || init.method === "GET")) {
        const doc = (await response.json()) as PageDoc;
        saved = { ...doc.page, rows, variants };
        return Response.json({ ...doc, page: saved });
      }
      return response;
    };
  });
}

const row = (id: string, kind: string, placement: PageRow["placement"]): PageRow => ({
  id,
  source: { kind },
  scope: {},
  look: {},
  placement,
});
const everyone = { mode: "everyone" as const };

it("puts unavailable rows below the served TV order with their reasons", async () => {
  homeWith([
    row("rcontinue", "continue", { mode: "pinned", position: 1, audience: everyone }),
    row("rupnextxx", "up-next", { mode: "auto", devices: ["mobile"], audience: everyone }),
    row("rtrending", "trending", { mode: "auto", audience: everyone }),
  ]);
  const before = await screen.findByRole("region", { name: "#1: Continue Watching" }, WAIT);
  const after = screen.getByRole("region", { name: "#2: Trending" });
  expect(
    screen.getByText(/^More rows Ether can add/, { selector: "summary" }).closest("details"),
  ).not.toHaveAttribute("open");
  const hidden = (await availableRows()).getByRole("region", { name: "Up Next" });
  expect(before.compareDocumentPosition(after) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
  expect(after.compareDocumentPosition(hidden) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
  expect(hidden).toHaveAttribute("draggable", "false");
  expect(within(hidden).getByText("Not on this device")).toBeInTheDocument();
  expect(screen.queryByRole("region", { name: "Comfort" })).toBeNull();
  fireEvent.click(within(hidden).getByRole("button", { name: "Edit Up Next" }));
  expect(await screen.findByRole("tab", { name: "Content" }, WAIT)).toBeInTheDocument();
});

it("does not save a phantom draft when the server returns the banner after the shelves", async () => {
  homeWith([
    row("rcontinue", "continue", { mode: "pinned", position: 1, audience: everyone }),
    row("rbannerxx", FEATURED_BANNER, { mode: "auto", audience: everyone }),
  ]);
  await screen.findByRole("region", { name: "#1: Continue Watching" }, WAIT);
  expect(screen.queryByRole("button", { name: "Save" })).toBeNull();
  expect(screen.queryByRole("button", { name: /^\d+ changes?$/ })).toBeNull();
  expect(peekDraft("home")).toBeNull();
});

it("keeps a viewer and a picked slot when adding from Collections", async () => {
  renderApp("/recommendations?add=collection:c1&editing=3&fromPage=home&position=2");
  const audience = await screen.findByRole("button", { name: "Who sees this row?" }, WAIT);
  expect(audience).toHaveTextContent("Just for The Kids");
  fireEvent.click(await screen.findByRole("button", { name: "Home" }, WAIT));
  const drawer = await screen.findByRole("dialog", {}, WAIT);
  within(drawer).getByText("Exact position").closest("details")!.open = true;
  expect(within(drawer).getByRole("spinbutton", { name: "Position" })).toHaveValue("2");
  await waitFor(() => expect(peekDraft("home")).not.toBeNull(), WAIT);
  const draft = peekDraft("home")!;
  const added = draft.rows.find(
    (entry) =>
      entry.source.params?.collection === "c1" &&
      entry.placement.audience.viewers?.includes(3) &&
      draft.variants
        ?.find((variant) => variant.viewer === 3)
        ?.rows.some((override) => override.row === entry.id && override.placement?.position === 2),
  );
  expect(added).toBeDefined();
  expect(draft.rows.find((entry) => entry.source.kind === "continue")?.placement.position).toBe(1);
});

it("closes the released slots without leaving Continue Watching behind automatic rows", async () => {
  const fixed = [
    {
      ...row("rxabcdef0", "top-rated", { mode: "pinned", position: 1, audience: everyone }),
      name: "First collection",
    },
    {
      ...row("rxabcdef1", "top-rated", { mode: "pinned", position: 2, audience: everyone }),
      name: "Second collection",
    },
    row("rcontinue", "continue", { mode: "pinned", position: 3, audience: everyone }),
  ];
  const { fake } = homeWith(fixed);
  await screen.findByRole("region", { name: "#3: Continue Watching" }, WAIT);
  await rowAction("First collection", "Ether picks");
  await rowAction("Second collection", "Ether picks");
  expect(await screen.findByRole("region", { name: "#1: Continue Watching" }, WAIT)).toBeVisible();
  expect(
    lastPreview(fake).page?.rows.find(({ id }) => id === "rcontinue")?.placement.position,
  ).toBe(1);
});

it("keeps a three-row page intact when pinning all rows", async () => {
  const original = ["continue", "top-10", "hidden-gems"].map((kind, i) =>
    row(`rrowabcd${i}`, kind, { mode: "auto", audience: everyone }),
  );
  const { fake } = homeWith(original);
  await pageDetails();
  expect(screen.getByRole("button", { name: "Add suggested rows" })).toBeInTheDocument();
  fireEvent.click(screen.getByRole("button", { name: "Page settings" }));
  const drawer = await screen.findByRole("dialog", {}, WAIT);
  fireEvent.click(within(drawer).getByRole("button", { name: "Keep all rows in this order" }));
  await waitFor(
    () => expect(lastPreview(fake).page?.rows.map((r) => r.placement.position)).toEqual([1, 2, 3]),
    WAIT,
  );
  expect(lastPreview(fake).page!.rows.map((r) => r.id)).toEqual(original.map((r) => r.id));
  fireEvent.click(within(drawer).getByRole("button", { name: "Let Ether place all rows" }));
  await waitFor(() => expect(screen.queryByRole("button", { name: "Save" })).toBeNull(), WAIT);
});

describe("default rows that load slowly", () => {
  function slowTemplate() {
    let release!: () => void;
    const template = new Promise<void>((r) => (release = r));
    const shown = row("rcontinue", "continue", { mode: "pinned", position: 1, audience: everyone });
    const top = row("rtoptenxx", "top-10", { mode: "auto", audience: everyone });
    const r = homeWith([shown, top], [], template);
    return { ...r, release };
  }

  it("waits for them: the buttons can't ask twice", async () => {
    const { fake, release } = slowTemplate();
    await pageDetails();
    const add = screen.getByRole("button", { name: "Add suggested rows" });
    fireEvent.click(add);
    await waitFor(() => expect(add).toBeDisabled(), WAIT);
    fireEvent.click(add);
    release();
    await waitFor(
      () => expect(lastPreview(fake).page?.rows.some((r) => r.name === "Trending Now")).toBe(true),
      WAIT,
    );
    expect(calls(fake, "GET", "/pages/home/template")).toHaveLength(1);
    expect(lastPreview(fake).page!.rows.filter((r) => r.name === "Trending Now")).toHaveLength(1);
  });

  it("drops them when the draft changed while they loaded", async () => {
    const { fake, release } = slowTemplate();
    await pageDetails();
    fireEvent.click(screen.getByRole("button", { name: "Add suggested rows" }));
    await rowAction("Continue Watching", "Remove from Home");
    await waitFor(() => {
      expect(lastPreview(fake).page?.rows.some((r) => r.source.kind === "continue")).toBe(false);
    }, WAIT);
    release();
    await screen.findByText("The page changed while the default rows loaded: try again", {}, WAIT);
    const page = lastPreview(fake).page!;
    expect(page.rows.map((r) => r.id)).toEqual(["rtoptenxx"]);
  });

  it("drops a Reset that was cancelled while they loaded", async () => {
    const { fake, release } = slowTemplate();
    await pageDetails();
    fireEvent.click(screen.getByRole("button", { name: "Page settings" }));
    const settings = await screen.findByRole("dialog", {}, WAIT);
    fireEvent.click(within(settings).getByRole("button", { name: /Reset to default/ }));
    fireEvent.click(within(settings).getByRole("button", { name: "Reset page" }));
    // Pending: Reset waits for the default rows.
    await waitFor(
      () => expect(within(settings).getByRole("button", { name: "Reset page" })).toBeDisabled(),
      WAIT,
    );
    fireEvent.click(within(settings).getByRole("button", { name: "Cancel" }));
    const posts = calls(fake, "POST", "/pages/home/preview").length;
    release();
    await waitFor(() => expect(calls(fake, "GET", "/pages/home/template")).toHaveLength(1), WAIT);
    await new Promise((r) => setTimeout(r, 800));
    // The draft is the saved page still: nothing to save, no new preview.
    expect(calls(fake, "POST", "/pages/home/preview").length).toBe(posts);
    expect(
      screen.queryByText("Default rows are in the draft: save the page to keep them"),
    ).toBeNull();
    expect(screen.queryByRole("button", { name: "Save" })).toBeNull();
  });

  it("drops them when you open another page while they loaded", async () => {
    const { fake, release } = slowTemplate();
    await pageDetails();
    fireEvent.click(screen.getByRole("button", { name: "Add suggested rows" }));
    const posts = calls(fake, "POST", "/pages/home/preview").length;
    fireEvent.click(screen.getByRole("button", { name: "Page" }));
    fireEvent.click(await screen.findByRole("menuitemradio", { name: /Movies/ }, WAIT));
    await waitFor(
      () => expect(calls(fake, "POST", "/pages/library").length).toBeGreaterThan(0),
      WAIT,
    );
    const movies = calls(fake, "POST", "/pages/library").length;
    release();
    await new Promise((r) => setTimeout(r, 800));
    // Nothing was applied to Home, and the Movies draft is untouched.
    expect(calls(fake, "POST", "/pages/home/preview").length).toBe(posts);
    const last = calls(fake, "POST", "/pages/library").slice(movies);
    expect(last.every((c) => !(c.body as PreviewBody).page)).toBe(true);
    expect(
      screen.queryByText("Default rows are in the draft: save the page to keep them"),
    ).toBeNull();
  });

  it("adds a linked collection directly into the target page draft and filters Your collections by Movies / TV", async () => {
    const added = renderApp("/recommendations?page=library%3A1%2Frecommended&add=collection%3Ac1");
    const placement = within(
      await screen.findByRole("dialog", { name: "Where should Edge of Your Seat go?" }, WAIT),
    );
    expect(placement.getByRole("radio", { name: "At the very top" })).toBeChecked();
    expect(peekDraft("library:1/recommended")).toBeNull();
    fireEvent.click(placement.getByRole("button", { name: /^Add to / }));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull(), WAIT);
    expect(screen.getByRole("button", { name: /^\d+ changes?$/ })).toBeInTheDocument();
    expect(
      loadDraft("library:1/recommended", 0)?.rows.some(
        (r) => r.source.kind === "collection" && r.source.params?.collection === "c1",
      ),
    ).toBe(true);
    added.unmount();

    showAlex();
    renderApp("/recommendations?page=home&as=1");
    await screen.findByRole("region", { name: "#1: Continue Watching" }, WAIT);
    fireEvent.click(screen.getByRole("button", { name: "Add a row" }));
    const picker = await screen.findByRole("dialog", {}, WAIT);
    const collectionsGroup = await within(picker).findByRole(
      "group",
      { name: "Your collections" },
      WAIT,
    );
    const filter = within(collectionsGroup).getByRole("radiogroup", {
      name: "Filter collections by media type",
    });
    expect(
      within(collectionsGroup).getByRole("button", { name: "Edge of Your Seat" }),
    ).toBeInTheDocument();
    fireEvent.click(within(filter).getByRole("radio", { name: "TV shows" }));
    expect(
      within(collectionsGroup).queryByRole("button", { name: "Edge of Your Seat" }),
    ).toBeNull();
    fireEvent.click(within(filter).getByRole("radio", { name: "Movies" }));
    expect(
      within(collectionsGroup).getByRole("button", { name: "Edge of Your Seat" }),
    ).toBeInTheDocument();
  });
});
