import { act, cleanup, fireEvent, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi } from "vitest";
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
import { api } from "../lib/api";
import { recommendationContext } from "../lib/recommendations";
import { blankSpec } from "../lib/rules";
import { calls, renderApp } from "./harness";

const WAIT = { timeout: 4000 };

type PreviewBody = { page?: RowPage; viewer?: number; at: string };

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

afterEach(() => {
  localStorage.clear();
  sessionStorage.clear();
  vi.unstubAllGlobals();
});

describe("Recommendations designer", () => {
  it("shows the page as the one list of rows, with a filled placeholder and fan-out", async () => {
    const { fake } = await home(1);
    const cw = screen.getByRole("region", { name: "#1: Continue Watching" });
    expect(within(cw).queryByText("Always #1")).toBeNull();
    expect(within(cw).getByText("Each viewer sees their own titles")).toBeVisible();
    expect(within(cw).getAllByRole("img").length).toBeGreaterThan(0);
    const tonight = screen.getByRole("region", { name: "#2: Tonight" });
    expect(within(tonight).getByText("Only on Vela")).toBeInTheDocument();
    expect(
      within(screen.getByRole("region", { name: "#3: Hidden gems" })).getAllByRole("img").length,
    ).toBeGreaterThan(0);
    expect(
      within(screen.getByRole("region", { name: "#3: Hidden gems" })).getByText("Picked by Ether"),
    ).toBeVisible();
    expect(screen.getByRole("region", { name: "#4: Trending Movies" })).toBeInTheDocument();
    expect(screen.getByRole("region", { name: "#5: Trending TV Shows" })).toBeInTheDocument();
    // The saved page is previewed for the selected viewer.
    const body = lastPreview(fake);
    expect(body.page).toBeUndefined();
    expect(body.viewer).toBe(1);
    // No row list outside the page.
    expect(screen.queryByRole("tab", { name: "Overrides" })).toBeNull();
    expect(screen.getByRole("heading", { name: "Home Screens" })).toBeInTheDocument();
  });

  it("keeps presentation and draft titles in step while a preview is loading", async () => {
    await home();
    const preview = vi.spyOn(api, "previewPage").mockImplementation(() => new Promise(() => {}));
    try {
      fireEvent.click(screen.getByRole("button", { name: "Add a row" }));
      const drawer = within(await screen.findByRole("dialog", {}, WAIT));
      fireEvent.click(await drawer.findByRole("button", { name: "Something Different" }, WAIT));
      fireEvent.change(drawer.getByRole("textbox", { name: "Name for this row" }), {
        target: { value: "Picks {library}" },
      });
      const combined = drawer.getByRole("radio", { name: "One combined row" });
      const perLibrary = drawer.getByRole("radio", { name: "One row per library" });
      expect(combined).toBeChecked();
      expect(drawer.getByText(/Adds one row/)).toBeVisible();
      expect(screen.getByText("Picks", { selector: "button" })).toBeVisible();

      fireEvent.click(perLibrary);
      expect(perLibrary).toBeChecked();
      expect(combined).not.toBeChecked();
      expect(drawer.getByText(/3 rows kept together/)).toBeVisible();
      expect(drawer.getByText(/Adds 3 rows/)).toBeVisible();
      expect(screen.getByText("Picks Movies", { selector: "button" })).toBeVisible();
      expect(screen.queryByText("Picks {library}")).toBeNull();

      fireEvent.click(combined);
      expect(combined).toBeChecked();
      expect(drawer.getByText("One row mixing the libraries.")).toBeVisible();
      expect(drawer.getByText(/Adds one row/)).toBeVisible();
      expect(screen.getByText("Picks", { selector: "button" })).toBeVisible();
    } finally {
      preview.mockRestore();
    }
  });

  it("clears rows on each viewer switch and ignores a superseded preview", async () => {
    await home();
    const build = screen.getByRole("region", { name: "#1: Continue Watching" });
    expect(within(build).getAllByRole("img").length).toBeGreaterThan(0);

    const responses: Array<(preview: PagePreview) => void> = [];
    const empty: PagePreview = { rows: [], summary: { rows: 0, pinned: 0, auto: 0 } };
    const preview = vi
      .spyOn(api, "previewPage")
      .mockImplementation(() => new Promise((resolve) => responses.push(resolve)));
    try {
      const selectViewer = async (name: RegExp) => {
        fireEvent.click(screen.getByRole("button", { name: "Whose screen" }));
        fireEvent.click(await screen.findByRole("menuitemradio", { name }, WAIT));
        expect(screen.getAllByLabelText("Building the page").length).toBeGreaterThan(0);
        expect(screen.queryByRole("region", { name: "#1: Continue Watching" })).toBeNull();
      };
      await selectViewer(/^Everyone/);
      await waitFor(() => expect(preview).toHaveBeenCalledTimes(1), WAIT);
      await selectViewer(/^Alex/);
      await waitFor(() => expect(preview).toHaveBeenCalledTimes(2), WAIT);
      expect(preview.mock.calls[0]?.[2]?.aborted).toBe(true);
      await act(async () => responses[0]!(empty));
      expect(screen.getAllByLabelText("Building the page").length).toBeGreaterThan(0);
      await act(async () => responses[1]!(empty));
      expect(screen.queryByLabelText("Building the page")).toBeNull();
    } finally {
      preview.mockRestore();
    }
  });

  it("previews Everyone without selecting a viewer or showing their watch history", async () => {
    const { fake } = renderApp("/recommendations?as=everyone");
    const row = await screen.findByRole("region", { name: "#1: Continue Watching" }, WAIT);
    expect(within(row).getByText("Each viewer sees their own titles")).toBeInTheDocument();
    expect(within(row).queryAllByRole("img")).toHaveLength(0);
    expect(lastPreview(fake)).not.toHaveProperty("viewer");
    const pick = within(screen.getByRole("region", { name: "#3: Hidden gems" }));
    expect(pick.getByText("Picked by Ether")).toBeVisible();
    expect(pick.getAllByRole("img").length).toBeGreaterThan(0);
  });

  it("previews Everyone without borrowing watch history and remembers the choice", async () => {
    const { fake } = await home();
    fireEvent.click(screen.getByRole("button", { name: "Whose screen" }));
    fireEvent.click(await screen.findByRole("menuitemradio", { name: /^Everyone/ }, WAIT));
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
    expect(within(row).getByText("Each viewer sees their own titles")).toBeVisible();
    expect(within(row).queryAllByRole("img")).toHaveLength(0);
  });

  it("previews a chosen date and opens a row without choosing an edit scope", async () => {
    const { fake } = renderApp("/recommendations?page=home&as=2");
    await screen.findByRole("region", { name: "#1: Continue Watching" }, WAIT);
    fireEvent.click(screen.getByRole("button", { name: /^Preview$/ }));
    const at = "2026-12-25T20:30";
    fireEvent.change(screen.getByLabelText("Preview at"), { target: { value: at } });
    await waitFor(() => {
      expect(lastPreview(fake)).toMatchObject({ viewer: 2, at: new Date(at).toISOString() });
    }, WAIT);
    expect(screen.getByRole("button", { name: /^Preview:/ })).toBeVisible();
    fireEvent.click(screen.getByRole("button", { name: /^Now$/ }));
    const preview = screen.getByRole("button", { name: /^Preview$/ });
    expect(preview).toBeVisible();
    fireEvent.click(preview);
    const title = await screen.findByRole("button", { name: "Edit Continue Watching" }, WAIT);
    fireEvent.click(title);
    const drawer = await screen.findByRole("dialog", { name: "Continue Watching" }, WAIT);
    expect(screen.queryByRole("group", { name: "Who should see this change?" })).toBeNull();
    fireEvent.click(within(drawer).getByRole("button", { name: "Save" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull(), WAIT);
    expect(screen.queryByRole("button", { name: "Keep in this spot" })).toBeNull();
  });

  it("offers the three collection positions and keeps the progress row first by default", async () => {
    showAlex();
    renderApp("/recommendations?page=home&add=collection:c1&as=1");
    const choice = within(
      await screen.findByRole("dialog", { name: "Where should Edge of Your Seat go?" }, WAIT),
    );
    expect(
      choice.getByRole("radio", { name: "Just below Continue Watching (recommended)" }),
    ).toBeChecked();
    expect(choice.getAllByRole("radio")).toHaveLength(3);
    expect(peekDraft("home")).toBeNull();
    fireEvent.click(choice.getByRole("button", { name: "Add to Home" }));
    await waitFor(() => {
      const page = peekDraft("home");
      expect(page?.rows[0]?.source.kind).toBe("continue");
      expect(page?.rows[1]?.source.params?.collection).toBe("c1");
    });
  });

  it("configures and previews how a collection card opens from its own row", async () => {
    const { fake } = await home();
    expect(screen.getByRole("button", { name: "How Ether picks rows" })).toBeInTheDocument();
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
    fireEvent.click(screen.getByRole("button", { name: "Save changes" }));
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
    // The copy is in the draft after one click, without saving the page.
    expect(calls(fake, "PUT", "/pages/home")).toHaveLength(0);
    await waitFor(
      () => expect(screen.getByRole("region", { name: "#3: Top rated" })).toBeInTheDocument(),
      WAIT,
    );
    const added = await waitFor(() => {
      const row = lastPreview(fake).page?.rows.find(
        (r) => r.source.kind === "top-rated" && !r.name,
      );
      expect(row).toBeDefined();
      return row!;
    }, WAIT);
    expect(added.placement.mode).toBe("auto");
    expect(lastPreview(fake).page?.rows[2]?.id).toBe(added.id);
    expect(added.scope.perLibrary).toBeFalsy();
    expect(added.id).toMatch(/^r[a-z0-9]{8}$/);

    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull(), WAIT);
    expect(
      screen.getByRole("button", { name: /^\d+ changes?(?: · \d+ viewers?)?$/ }),
    ).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: "Save changes" }));
    await waitFor(() => expect(calls(fake, "PUT", "/pages/home")).toHaveLength(1), WAIT);
    const put = calls(fake, "PUT", "/pages/home")[0]!.body as RowPage;
    expect(put.rows.some((r) => r.id === added.id)).toBe(true);
    await waitFor(
      () =>
        expect(
          screen.queryByRole("button", { name: /^\d+ changes?(?: · \d+ viewers?)?$/ }),
        ).toBeNull(),
      WAIT,
    );
  });

  it("shows and can reorder the seeded TV rows before the library page has ever been saved", async () => {
    const key = "library:2/recommended";
    const endpoint = pagePath(key);
    const { fake } = renderApp(`/recommendations?page=${encodeURIComponent(key)}&as=everyone`);
    const row = await screen.findByRole("region", { name: "#1: Continue Watching" }, WAIT);
    expect(row).toHaveTextContent("Each viewer sees their own titles");
    expect(within(row).queryAllByRole("img")).toHaveLength(0);
    expect(screen.getByRole("region", { name: "#2: Up Next" })).toHaveTextContent(
      "Each viewer sees their own titles",
    );
    const request = calls(fake, "POST", `${endpoint}/preview`).at(-1)?.body as PreviewBody;
    expect(request.page).toBeUndefined();
    expect(request).not.toHaveProperty("viewer");
    expect(calls(fake, "PUT", "/pages")).toHaveLength(0);
    expect(peekDraft(key)).toBeNull();
    await rowAction("Continue Watching", "Move down");
    expect(await screen.findByRole("region", { name: "#1: Up Next" }, WAIT)).toBeVisible();
    expect(screen.getByRole("region", { name: "#2: Continue Watching" })).toBeVisible();
  });

  it("moves a row directly to the selected position", async () => {
    await home("everyone");
    await rowAction("Continue Watching", "Move to position…");
    const picker = screen.getByRole("button", { name: "Move to position…" });
    expect(picker).toHaveFocus();
    fireEvent.click(picker);
    fireEvent.click(await screen.findByRole("option", { name: /^#3:/ }));
    fireEvent.click(screen.getByRole("button", { name: "Move" }));
    expect(
      await screen.findByRole("region", { name: "#3: Continue Watching" }, WAIT),
    ).toBeVisible();
  });

  it("shares a page with Collections without passing along a preview-only viewer", async () => {
    await home();
    fireEvent.click(screen.getByRole("button", { name: "Whose screen" }));
    fireEvent.click(await screen.findByRole("menuitemradio", { name: /The Kids/ }, WAIT));
    await waitFor(() => expect(recommendationContext()).toEqual({ page: "home", viewer: null }));
    fireEvent.click(screen.getByRole("button", { name: "How Ether picks rows" }));
    const settings = await screen.findByRole("dialog", { name: "How Ether picks rows" }, WAIT);
    const query = () => screen.queryByRole("group", { name: "Who should see this change?" });
    expect(query()).toBeNull();
    expect(recommendationContext()).toEqual({ page: "home", viewer: null });
    const discovery = within(settings).getByRole("slider", { name: "Discovery" });
    fireEvent.change(discovery, { target: { value: "60" } });
    const prompt = within(settings).getByRole("group", { name: "Who should see this change?" });
    expect(within(prompt).getByRole("button", { name: "Just for The Kids" })).toHaveFocus();
    fireEvent.keyDown(document.activeElement!, { key: "Escape" });
    expect(query()).toBeNull();
    expect(discovery).toHaveValue("50");
    fireEvent.change(discovery, { target: { value: "60" } });
    fireEvent.click(within(query()!).getByRole("button", { name: "Cancel" }));
    expect(query()).toBeNull();
    expect(peekDraft("home")).toBeNull();
    expect(recommendationContext()).toEqual({ page: "home", viewer: null });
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

  it("adds multiple Picked by Ether rows from the same picker", async () => {
    await home("everyone");
    const count = screen.getAllByText("Picked by Ether", { selector: "span" }).length;
    for (let i = 0; i < 2; i++) {
      fireEvent.click(screen.getByRole("button", { name: "Add a row" }));
      const picker = within(await screen.findByRole("dialog", {}, WAIT));
      fireEvent.click(picker.getByRole("button", { name: "Picked by Ether" }));
      fireEvent.click(picker.getByRole("button", { name: "Add to Home" }));
      await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull(), WAIT);
    }
    expect(screen.getAllByText("Picked by Ether", { selector: "span" })).toHaveLength(count + 2);
  });

  it("keeps a row with no titles in the list and lets the owner move it", async () => {
    await home(2);
    const shelf = within(screen.getByRole("region", { name: "#2: Tonight" }));
    expect(shelf.getByText("No titles for Sam Rivera right now")).toBeVisible();
    await rowAction("Tonight", "Move up");
    fireEvent.click(
      within(screen.getByRole("group", { name: "Move rows for everyone" })).getByRole("button", {
        name: "Everyone",
      }),
    );
    expect(peekDraft("home")?.rows[0]?.source.kind).toBe("surface:sports:tonight");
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
      expect(content).toMatchObject({ at: lastPreview(fake).at });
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
    expect(
      await screen.findByRole("button", { name: /^\d+ changes?(?: · \d+ viewers?)?$/ }, WAIT),
    ).toBeInTheDocument();
    await waitFor(() => expect(peekDraft("home")).not.toBeNull(), WAIT);
    cleanup();
    renderApp("/recommendations");
    expect(
      await screen.findByRole("button", { name: /^\d+ changes?(?: · \d+ viewers?)?$/ }, WAIT),
    ).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: /Discard/ }));
    const confirm = within(
      await screen.findByRole("dialog", { name: "Discard page changes?" }, WAIT),
    );
    expect(confirm.getByText(/unsaved changes?\./)).toBeInTheDocument();
    fireEvent.click(confirm.getByRole("button", { name: "Discard" }));
    await waitFor(() =>
      expect(
        screen.queryByRole("button", { name: /^\d+ changes?(?: · \d+ viewers?)?$/ }),
      ).toBeNull(),
    );
    expect(peekDraft("home")).toBeNull();
  });

  it("says when someone else saved the page first", async () => {
    const { fake } = await home();
    await rowAction("Continue Watching", "Remove from Home");
    await screen.findByRole("button", { name: /^\d+ changes?(?: · \d+ viewers?)?$/ }, WAIT);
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
    fireEvent.click(screen.getByRole("button", { name: "Save changes" }));
    expect(
      await screen.findByText(/Someone else saved this page while you were editing/, {}, WAIT),
    ).toBeInTheDocument();
  });

  it("reapplies a viewer hide after an unrelated shared save", async () => {
    const { fake } = renderApp("/recommendations?editing=2");
    await rowAction("Continue Watching", "Hide for Sam Rivera");
    const current = (await fake
      .fetch("/ether/api/pages/home")
      .then((response) => response.json())) as PageDoc;
    await fake.fetch("/ether/api/pages/home", {
      method: "PUT",
      headers: { "If-Match": String(current.page.revision) },
      body: JSON.stringify({ ...current.page, tuning: { discovery: 0.7 } }),
    });
    fireEvent.click(screen.getByRole("button", { name: "Save changes" }));
    await waitFor(() => expect(peekDraft("home")).toBeNull(), WAIT);
    const latest = (await fake
      .fetch("/ether/api/pages/home")
      .then((response) => response.json())) as PageDoc;
    expect(latest.page.tuning?.discovery).toBe(0.7);
    const row = latest.page.rows.find((row) => row.source.kind === "continue")!;
    expect(latest.page.variants?.find((variant) => variant.viewer === 2)?.rows).toContainEqual(
      expect.objectContaining({
        row: row.id,
        placement: expect.objectContaining({ mode: "hide" }),
      }),
    );
  });

  it("disables moving rows while editing for one viewer", async () => {
    renderApp("/recommendations?editing=3");
    const row = await screen.findByRole("region", { name: "#1: Continue Watching" }, WAIT);
    expect(within(row).queryByRole("button", { name: "Drag to reorder" })).toBeNull();
    fireEvent.click(within(row).getByRole("button", { name: "Actions for Continue Watching" }));
    expect(screen.getByRole("menuitem", { name: "Move down" })).toBeDisabled();
    expect(peekDraft("home")).toBeNull();
  });

  it("asks before moving a row for everyone from a viewer preview", async () => {
    await home(3);
    await rowAction("Continue Watching", "Move down");
    const prompt = within(screen.getByRole("group", { name: "Move rows for everyone" }));
    expect(peekDraft("home")).toBeNull();
    fireEvent.click(prompt.getByRole("button", { name: "Cancel" }));
    expect(peekDraft("home")).toBeNull();
    await rowAction("Continue Watching", "Move down");
    fireEvent.click(
      within(screen.getByRole("group", { name: "Move rows for everyone" })).getByRole("button", {
        name: "Everyone",
      }),
    );
    await screen.findByRole("region", { name: "#2: Continue Watching" }, WAIT);
    expect(peekDraft("home")?.rows[1]?.source.kind).toBe("continue");
    fireEvent.click(screen.getByRole("button", { name: "Save changes" }));
    await waitFor(() => expect(screen.getByText("Saved. Home updated.")).toBeVisible(), WAIT);
  });

  it("does not recover a submitted shared move of a collection added for one viewer after Save or reload", async () => {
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
    fireEvent.click(within(drawer).getByRole("button", { name: "Save" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull(), WAIT);
    fireEvent.click(screen.getByRole("button", { name: "Save changes" }));
    await waitFor(() => expect(peekDraft("home")).toBeNull(), WAIT);
    expect(added).toBeVisible();
    fireEvent.click(screen.getByRole("button", { name: "Whose screen" }));
    fireEvent.click(await screen.findByRole("menuitemradio", { name: "The Kids" }, WAIT));
    await rowAction("Family Movie Night", "Move down");
    fireEvent.click(
      within(screen.getByRole("group", { name: "Move rows for everyone" })).getByRole("button", {
        name: "Everyone",
      }),
    );
    await screen.findByRole("region", { name: "#2: Family Movie Night" }, WAIT);
    const submitted = peekDraft("home")!;
    fireEvent.click(screen.getByRole("button", { name: "Save changes" }));
    await waitFor(() => expect(peekDraft("home")).toBeNull(), WAIT);
    expect(screen.queryByRole("button", { name: "Recover draft" })).toBeNull();

    // A previous console could leave this exact submitted draft behind.
    storeDraft(submitted, "home", submitted.revision);
    cleanup();
    renderApp("/recommendations?editing=3", {}, (next) => {
      next.fetch = fake.fetch;
    });
    await screen.findByRole("region", { name: "#2: Family Movie Night" }, WAIT);
    expect(screen.queryByRole("button", { name: /^\d+ changes?(?: · \d+ viewers?)?$/ })).toBeNull();
    expect(screen.queryByRole("button", { name: "Recover draft" })).toBeNull();
    expect(peekDraft("home")).toBeNull();
  });

  it.each(["Recover draft", "Discard draft"])("keeps %s applied after reload", async (action) => {
    let initialize = true;
    const seed = (fixture: ReturnType<typeof renderApp>["fake"]) => {
      const fetch = fixture.fetch;
      fixture.fetch = async (input, init) => {
        const response = await fetch(input, init);
        if (!String(input).endsWith("/pages/home")) return response;
        const doc = (await response.json()) as PageDoc;
        if (initialize) {
          initialize = false;
          storeDraft({ ...doc.page, onlyFixed: !doc.page.onlyFixed }, "home", 0);
        }
        return Response.json({ ...doc, page: { ...doc.page, revision: 1 } });
      };
    };
    renderApp("/recommendations", {}, seed);
    const button = await screen.findByRole("button", { name: action }, WAIT);
    expect(button.closest("header")).not.toBeNull();
    fireEvent.click(button);
    expect(screen.queryByRole("button", { name: "Recover draft" })).toBeNull();
    expect(loadDraft("home", 0)).toBeNull();
    cleanup();
    renderApp("/recommendations", {}, seed);
    await screen.findByRole("region", { name: /Continue Watching/ }, WAIT);
    expect(screen.queryByRole("button", { name: "Recover draft" })).toBeNull();
    expect(Boolean(loadDraft("home", 1))).toBe(action === "Recover draft");
    expect(Boolean(screen.queryByRole("button", { name: "Save changes" }))).toBe(
      action === "Recover draft",
    );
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
        const index = rows.findIndex((row) => !row.ghost && row.kind === "trending");
        if (index < 0) return Response.json(preview);
        const row = rows[index]!;
        rows.splice(
          index,
          2,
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

  it.each(["Cancel", "Escape"])("leaves child settings alone after %s", async (close) => {
    const { fake } = renderApp("/recommendations?editing=3");
    const user = userEvent.setup();
    await screen.findByRole("region", { name: "#1: Continue Watching" }, WAIT);
    fireEvent.click(screen.getByRole("button", { name: "Whose screen" }));
    const exitingOverlay = document.createElement("div");
    if (close === "Escape") {
      exitingOverlay.setAttribute("data-ui-overlay", "");
      document.body.append(exitingOverlay);
    }
    try {
      fireEvent.click(screen.getByRole("menuitem", { name: "Set up a kid’s viewing" }));
      const setup = await screen.findByRole("dialog", { name: "Set up The Kids as a child" }, WAIT);
      fireEvent.click(within(setup).getByRole("radio", { name: "Young children" }));
      if (close === "Escape") await user.keyboard("{Escape}");
      else await user.click(within(setup).getByRole("button", { name: "Cancel" }));
      await waitFor(() => expect(setup).not.toBeInTheDocument(), WAIT);
      expect(calls(fake, "PATCH", "/users/3")).toHaveLength(0);
      expect(calls(fake, "PUT", "/safety/policies/3")).toHaveLength(0);
      expect(calls(fake, "PUT", "/pages/")).toHaveLength(0);
      expect(localStorage.getItem("ether.childSetup.pending:3")).toBeNull();
    } finally {
      exitingOverlay.remove();
    }
  });

  it("cleans old child setup storage at Console startup", async () => {
    localStorage.setItem("ether.childSetup.pending", "yes");
    localStorage.setItem("ether.childSetup.pending:3", "yes");
    localStorage.setItem("ether.childSetup.pending:9", "yes");
    localStorage.setItem("ether.recommendations.compact", "true");
    renderApp("/");
    await waitFor(() => {
      expect(localStorage.getItem("ether.childSetup.pending")).toBeNull();
      expect(localStorage.getItem("ether.childSetup.pending:3")).toBeNull();
      expect(localStorage.getItem("ether.childSetup.pending:9")).toBeNull();
    }, WAIT);
    expect(localStorage.getItem("ether.recommendations.compact")).toBe("true");
  });

  it.each(["retry", "reopen"])(
    "keeps a partial save inside child setup and can %s",
    async (action) => {
      let savedRating = false;
      let rejectHomeRead = true;
      const { fake } = renderApp("/recommendations?editing=3&task=child", {}, (fixture) => {
        const fetch = fixture.fetch;
        fixture.fetch = async (input, init) => {
          const path = String(input);
          if (savedRating && rejectHomeRead && path.endsWith("/pages/home") && !init?.method) {
            rejectHomeRead = false;
            return Response.json(
              { error: { message: "Fixture Home save failed" } },
              { status: 500 },
            );
          }
          const response = await fetch(input, init);
          if (init?.method === "PATCH" && path.endsWith("/users/3") && response.ok)
            savedRating = true;
          return response;
        };
      });
      const setup = await screen.findByRole("dialog", { name: "Set up The Kids as a child" }, WAIT);
      const wizard = within(setup);
      fireEvent.click(wizard.getByRole("radio", { name: "Young children" }));
      const next = wizard.getByRole("button", { name: "Next" });
      for (let step = 0; step < 2; step++) {
        await waitFor(() => expect(next).toBeEnabled(), WAIT);
        fireEvent.click(next);
      }
      fireEvent.click(wizard.getByRole("switch", { name: "Only rows I choose" }));
      fireEvent.click(next);
      fireEvent.click(wizard.getByRole("button", { name: "Save" }));

      const alert = await wizard.findByRole("alert", {}, WAIT);
      expect(alert).toHaveTextContent("Some child settings were saved. Try again to finish setup.");
      expect(alert).toHaveTextContent("Fixture Home save failed");
      expect(wizard.getByRole("heading", { name: /Check what they’ll see/ })).toBeVisible();
      expect(
        wizard.getByText("Every page, search and library only shows TV-Y and below."),
      ).toBeVisible();
      expect(calls(fake, "PATCH", "/users/3")[0]?.body).toMatchObject({ maxContentRating: "TV-Y" });
      expect(calls(fake, "PUT", "/pages/home")).toHaveLength(0);
      expect(localStorage.getItem("ether.childSetup.pending:3")).toBeNull();

      if (action === "retry") {
        fireEvent.click(wizard.getByRole("button", { name: "Try again" }));
        await waitFor(() => expect(setup).not.toBeInTheDocument(), WAIT);
        expect(calls(fake, "PATCH", "/users/3")).toHaveLength(1);
        expect(calls(fake, "PUT", "/pages/home")).toHaveLength(1);
      } else {
        fireEvent.click(wizard.getByRole("button", { name: "Cancel" }));
        await waitFor(() => expect(setup).not.toBeInTheDocument(), WAIT);
        fireEvent.click(screen.getByRole("button", { name: "Whose screen" }));
        fireEvent.click(screen.getByRole("menuitem", { name: "Set up a kid’s viewing" }));
        const reopened = within(
          await screen.findByRole("dialog", { name: "Set up The Kids as a child" }, WAIT),
        );
        expect(
          await reopened.findByRole("button", { name: "Content rating limit" }, WAIT),
        ).toHaveTextContent("TV-Y");
        expect(reopened.queryByRole("alert")).toBeNull();
        expect(calls(fake, "PUT", "/pages/home")).toHaveLength(0);
      }
    },
  );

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
    await screen.findByRole("region", { name: "#1: Continue Watching" }, WAIT);
    fireEvent.click(screen.getByRole("button", { name: "Whose screen" }));
    fireEvent.click(screen.getByRole("menuitem", { name: "Set up a kid’s viewing" }));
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
    expect(chosen).toBeChecked();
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
    fireEvent.click(screen.getByRole("button", { name: "Whose screen" }));
    expect(screen.getByRole("checkbox", { name: "Let Ether add rows" })).not.toBeChecked();
    fireEvent.click(screen.getByRole("button", { name: "Whose screen" }));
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
          placement: expect.objectContaining({ mode: "hide" }),
        }),
      ]),
    );
    expect(peekDraft("home")).toBeNull();
  });

  it("previews as a child with filtered rows and no access disclosure", async () => {
    const { fake } = renderApp("/recommendations?as=3");
    await screen.findByRole("region", { name: "#3: Hidden gems" }, WAIT);
    expect(screen.queryByText("Viewer access")).toBeNull();
    expect(lastPreview(fake).viewer).toBe(3);
    const slot = within(screen.getByRole("region", { name: "#3: Hidden gems" }));
    const heroCards = slot.getAllByRole("img");
    expect(heroCards.length).toBeGreaterThan(0);
    expect(slot.getAllByText(/^(G|PG|TV-Y7|TV-PG)$/)).toHaveLength(heroCards.length);
    expect(screen.queryByRole("img", { name: "Nature at Night" })).toBeNull();
    fireEvent.click(screen.getByRole("button", { name: "Edit Continue Watching" }));
    const drawer = within(await screen.findByRole("dialog", {}, WAIT));
    fireEvent.click(drawer.getByRole("radio", { name: "Only…" }));
    const scope = within(drawer.getByRole("group", { name: "Who should see this change?" }));
    fireEvent.click(scope.getByRole("button", { name: "Everyone" }));
    await waitFor(() => {
      const row = lastPreview(fake).page?.rows.find((row) => row.source.kind === "continue");
      expect(row?.placement.audience).toEqual({
        mode: "only",
        viewers: [3],
      });
    }, WAIT);
    fireEvent.click(drawer.getByRole("button", { name: "The Kids" }));
    expect(drawer.getByText("Choose at least one viewer for this row.")).toBeInTheDocument();
    expect(drawer.getByRole("button", { name: "Save" })).toBeDisabled();
  });

  it("edits for one viewer: changes become theirs, and Reset to Everyone drops them", async () => {
    const { fake } = renderApp("/recommendations?editing=2");
    await screen.findByRole("region", { name: "#1: Continue Watching" }, WAIT);
    expect(screen.getByRole("button", { name: "Whose screen" })).toHaveTextContent("Sam Rivera");
    expect(screen.queryByText(/Changing Home just for Sam Rivera/)).toBeNull();
    expect(screen.queryByText("Viewer access")).toBeNull();
    expect(screen.getByRole("region", { name: /: Tonight$/ })).toHaveTextContent(
      "No titles for Sam Rivera right now",
    );
    await rowAction("Continue Watching", "Hide for Sam Rivera");
    await waitFor(() => {
      const page = lastPreview(fake).page!;
      const cw = page.rows.find((r) => r.source.kind === "continue")!;
      expect(cw.placement.mode).toBe("auto");
      const v = page.variants?.find((x) => x.viewer === 2);
      expect(v?.rows.find((o) => o.row === cw.id)?.placement?.mode).toBe("hide");
    }, WAIT);
    await rowAction("Continue Watching", "Show again");
    expect(peekDraft("home")).toBeNull();
  });

  it("changes Ether suggestions for the viewer from Whose screen", async () => {
    const { fake } = renderApp("/recommendations?editing=3");
    await screen.findByRole("region", { name: "#1: Continue Watching" }, WAIT);
    fireEvent.click(screen.getByRole("button", { name: "Whose screen" }));
    const suggestions = screen.getByRole("checkbox", { name: "Let Ether add rows" });
    expect(suggestions).toBeChecked();
    fireEvent.click(suggestions);
    expect(suggestions).not.toBeChecked();
    fireEvent.click(screen.getByRole("button", { name: "Whose screen" }));
    fireEvent.click(screen.getByRole("button", { name: "Save changes" }));
    await waitFor(() => {
      const page = calls(fake, "PUT", "/pages/home")[0]?.body as RowPage;
      expect(page?.variants).toContainEqual(
        expect.objectContaining({ viewer: 3, onlyFixed: true }),
      );
      expect(page.onlyFixed).toBeUndefined();
    }, WAIT);
    fireEvent.click(screen.getByRole("button", { name: "Whose screen" }));
    fireEvent.click(screen.getByRole("menuitemradio", { name: /^Everyone/ }));
    expect(screen.getByRole("button", { name: "Whose screen" })).toHaveTextContent("Everyone");
    const firstRow = await screen.findByRole("region", { name: "#1: Continue Watching" }, WAIT);
    expect(within(firstRow).getByRole("button", { name: "Drag to reorder" })).toBeVisible();
  });

  it("Remove takes a page row off the page; no hidden row is left behind", async () => {
    const { fake } = await home();
    await rowAction("Continue Watching", "Remove from Home");
    await waitFor(() => {
      const page = lastPreview(fake).page!;
      expect(page.rows.some((r) => r.source.kind === "continue")).toBe(false);
    }, WAIT);
  });

  describe.each([
    [480, 866],
    [1440, 900],
  ])("picked rows at %i × %i", (width, height) => {
    const open = async () => {
      vi.stubGlobal("innerWidth", width);
      vi.stubGlobal("innerHeight", height);
      return home("everyone");
    };
    const save = async (fake: Awaited<ReturnType<typeof open>>["fake"]) => {
      fireEvent.click(screen.getByRole("button", { name: "Save changes" }));
      await screen.findByText("Saved. Home updated.", {}, WAIT);
      await waitFor(() => {
        expect(screen.queryByRole("button", { name: "Save changes" })).toBeNull();
        expect(lastPreview(fake).page).toBeUndefined();
      }, WAIT);
    };

    it("does not refill another slot with the removed row", async () => {
      const { fake } = await open();
      await rowAction("Hidden gems", "Remove from Home");
      await save(fake);
      const saved = await api.previewPage("home", { at: lastPreview(fake).at });
      expect(saved.rows?.some((row) => row.kind === "hidden-gems")).toBe(false);
      expect(
        await screen.findByRole("button", { name: "Actions for Popular" }, WAIT),
      ).toBeVisible();
      expect(screen.queryByRole("button", { name: "Actions for Hidden gems" })).toBeNull();
      fireEvent.click(screen.getByRole("button", { name: "Add a row" }));
      const picker = within(await screen.findByRole("dialog", {}, WAIT));
      fireEvent.click(picker.getByRole("button", { name: "Hidden gems" }));
      fireEvent.click(picker.getByRole("button", { name: "Add to Home" }));
      await save(fake);
      const readded = await api.page("home");
      expect(readded.page.excludedPicks ?? []).toHaveLength(0);
      expect(readded.page.rows.some((row) => row.source.kind === "hidden-gems")).toBe(true);
    });

    it("keeps the selected row at the saved position", async () => {
      const { fake } = await open();
      await rowAction("Popular", "Move to position…");
      fireEvent.click(screen.getByRole("button", { name: "Move to position…" }));
      fireEvent.click(await screen.findByRole("option", { name: /^#1:/ }));
      fireEvent.click(screen.getByRole("button", { name: "Move" }));
      await save(fake);
      const saved = await api.page("home");
      expect(saved.page.rows[0]).toMatchObject({
        source: { kind: "popular" },
        pickedHub: "home.popular",
        name: "Popular",
      });
      expect(await screen.findByRole("region", { name: "#1: Popular" }, WAIT)).toBeVisible();
    });
  });

  it("opens the page and row a link names", async () => {
    renderApp("/recommendations?page=library:9/home");
    await waitFor(
      () => expect(screen.getByRole("button", { name: "Page" })).toHaveTextContent("Music"),
      WAIT,
    );
    fireEvent.click(screen.getByRole("button", { name: "How Ether picks rows" }));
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

it("does not save a phantom draft when the server returns the banner after the shelves", async () => {
  homeWith([
    row("rcontinue", "continue", { mode: "pinned", position: 1, audience: everyone }),
    row("rbannerxx", FEATURED_BANNER, { mode: "auto", audience: everyone }),
  ]);
  await screen.findByRole("region", { name: "#1: Continue Watching" }, WAIT);
  expect(screen.queryByRole("button", { name: "Save changes" })).toBeNull();
  expect(screen.queryByRole("button", { name: /^\d+ changes?(?: · \d+ viewers?)?$/ })).toBeNull();
  expect(peekDraft("home")).toBeNull();
});

it("keeps a viewer and a picked slot when adding from Collections", async () => {
  renderApp("/recommendations?add=collection:c1&editing=3&fromPage=home&position=2");
  const audience = await screen.findByRole("button", { name: "Who sees this row?" }, WAIT);
  expect(audience).toHaveTextContent("Just for The Kids");
  fireEvent.click(await screen.findByRole("button", { name: "Home" }, WAIT));
  const drawer = await screen.findByRole("dialog", {}, WAIT);
  expect(drawer).toBeVisible();
  await waitFor(() => expect(peekDraft("home")).not.toBeNull(), WAIT);
  const draft = peekDraft("home")!;
  expect(draft.rows[1]?.source.params?.collection).toBe("c1");
  expect(draft.rows[1]?.placement.audience.viewers).toEqual([3]);
  expect(draft.rows[0]?.source.kind).toBe("continue");
});

it("keeps a row hidden for a viewer in its original place", async () => {
  renderApp("/recommendations?editing=2");
  await rowAction("Continue Watching", "Hide for Sam Rivera");
  await waitFor(() => {
    const hidden = screen.getByRole("region", { name: "#1: Continue Watching" });
    expect(within(hidden).getByText("Hidden for Sam Rivera")).toBeVisible();
  }, WAIT);
  expect(screen.getByRole("region", { name: "#2: Tonight" })).toBeVisible();
});

it("slides rows live during pointer drag, keeps previews intact, and saves the new order", async () => {
  const { fake } = await home("everyone");
  const regions = screen
    .getAllByRole("region")
    .filter((el) => /^#\d+: /.test(el.getAttribute("aria-label") ?? ""));
  const sortableItems = regions.map((region) => region.parentElement?.parentElement as HTMLElement);
  let cursor = 0;
  const tops: number[] = [];
  sortableItems.forEach((item, index) => {
    const top = cursor;
    const height = index === 0 ? 80 : 220;
    tops.push(top);
    cursor += height + 20;
    vi.spyOn(item, "getBoundingClientRect").mockReturnValue({
      top,
      bottom: top + height,
      left: 0,
      right: 800,
      width: 800,
      height,
      x: 0,
      y: top,
      toJSON: () => ({}),
    });
  });

  const automatic = screen.getByRole("region", { name: /: Live now$/ });
  const autoIndex = regions.indexOf(automatic);
  const popular = screen.getByRole("region", { name: /: Popular$/ });
  const handle = within(automatic).getByRole("button", { name: "Drag to reorder" });
  const startY = tops[autoIndex]! + 20;

  let ended = false;
  try {
    fireEvent.pointerDown(handle, {
      pointerId: 1,
      isPrimary: true,
      button: 0,
      clientX: 24,
      clientY: startY,
    });
    fireEvent.pointerMove(document, {
      pointerId: 1,
      isPrimary: true,
      clientX: 24,
      clientY: startY - 12,
    });
    fireEvent.pointerMove(document, {
      pointerId: 1,
      isPrimary: true,
      clientX: 24,
      clientY: 20,
    });

    await waitFor(() => {
      expect(sortableItems[0]?.style.transform).toContain("translate3d");
      expect(sortableItems[autoIndex]?.style.transform).toContain("translate3d");
      expect(sortableItems[autoIndex]?.style.transform).not.toContain("scale");
    }, WAIT);
    expect(screen.queryByText("No titles right now")).toBeNull();
    expect(within(popular).getAllByRole("img").length).toBeGreaterThan(0);
    expect(within(automatic).getAllByRole("img").length).toBeGreaterThan(0);

    fireEvent.pointerUp(document, {
      pointerId: 1,
      isPrimary: true,
      clientX: 24,
      clientY: 20,
    });
    ended = true;
  } finally {
    if (!ended) {
      fireEvent.pointerCancel(document, { pointerId: 1, isPrimary: true });
    }
    await new Promise((resolve) => setTimeout(resolve, 60));
  }

  expect(await screen.findByRole("region", { name: "#1: Live now" }, WAIT)).toBeVisible();
  expect(await screen.findByRole("region", { name: "#2: Continue Watching" }, WAIT)).toBeVisible();
  expect(screen.queryByText("No titles right now")).toBeNull();
  fireEvent.click(screen.getByRole("button", { name: "Save changes" }));
  await waitFor(() => expect(calls(fake, "PUT", "/pages/home")).toHaveLength(1), WAIT);
  await waitFor(() => expect(lastPreview(fake).page).toBeUndefined(), WAIT);
  const movedLive = await screen.findByRole("region", { name: "#1: Live now" }, WAIT);
  const keptPopular = screen.getByRole("region", { name: /: Popular$/ });
  expect(within(movedLive).getAllByRole("img").length).toBeGreaterThan(0);
  expect(within(keptPopular).getAllByRole("img").length).toBeGreaterThan(0);
  expect(screen.queryByText("No titles right now")).toBeNull();
  const saved = calls(fake, "PUT", "/pages/home")[0]!.body as RowPage;
  expect(saved.rows[0]?.source.kind).toBe("live-now");
  expect(saved.rows[0]?.placement.position).toBeUndefined();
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

  it("drops a Reset that was cancelled while they loaded", async () => {
    const { fake, release } = slowTemplate();
    await screen.findByRole("region", { name: "#1: Continue Watching" }, WAIT);
    fireEvent.click(screen.getByRole("button", { name: "How Ether picks rows" }));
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
    expect(screen.queryByRole("button", { name: "Save changes" })).toBeNull();
  });

  it("adds a linked collection directly into the target page draft and filters Collections on this server by server libraries", async () => {
    const added = renderApp("/recommendations?page=library%3A1%2Frecommended&add=collection%3Ac1");
    const placement = within(
      await screen.findByRole("dialog", { name: "Where should Edge of Your Seat go?" }, WAIT),
    );
    expect(placement.getByRole("radio", { name: "At the very top" })).toBeChecked();
    expect(peekDraft("library:1/recommended")).toBeNull();
    fireEvent.click(placement.getByRole("button", { name: /^Add to / }));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull(), WAIT);
    expect(
      screen.getByRole("button", { name: /^\d+ changes?(?: · \d+ viewers?)?$/ }),
    ).toBeInTheDocument();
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
      { name: "Collections on this server" },
      WAIT,
    );
    const filter = await within(collectionsGroup).findByRole("button", {
      name: "Filter collections by media type",
    });
    expect(
      within(collectionsGroup).getByRole("button", { name: "Edge of Your Seat" }),
    ).toBeInTheDocument();
    fireEvent.click(filter);
    expect(screen.getByRole("menuitemradio", { name: "Anime Shows" })).toBeInTheDocument();
    // The mock server has a Music library supplied by a plugin.
    fireEvent.click(screen.getByRole("menuitemradio", { name: "Music" }));
    expect(
      within(collectionsGroup).queryByRole("button", { name: "Edge of Your Seat" }),
    ).toBeNull();
    fireEvent.click(filter);
    fireEvent.click(screen.getByRole("menuitemradio", { name: "TV Shows" }));
    expect(
      within(collectionsGroup).queryByRole("button", { name: "Edge of Your Seat" }),
    ).toBeNull();
    fireEvent.click(filter);
    fireEvent.click(screen.getByRole("menuitemradio", { name: "Movies" }));
    expect(
      within(collectionsGroup).getByRole("button", { name: "Edge of Your Seat" }),
    ).toBeInTheDocument();
  });

  it("preserves explicit Off (false) for tri-state Numbered and Trailer on focus look toggles", async () => {
    await home(1);
    const slot = screen.getByRole("region", { name: "#3: Hidden gems" });
    fireEvent.click(within(slot).getByRole("button", { name: "Edit Hidden gems" }));
    const drawer = await screen.findByRole("dialog", {}, WAIT);

    const numbered = within(drawer).getByRole("radiogroup", { name: "Numbered" });
    const trailer = within(drawer).getByRole("radiogroup", { name: "Trailer on focus" });

    fireEvent.click(within(numbered).getByRole("radio", { name: "Off" }));
    fireEvent.click(within(trailer).getByRole("radio", { name: "Off" }));

    await waitFor(() => {
      expect(within(numbered).getByRole("radio", { name: "Off" })).toBeChecked();
      expect(within(trailer).getByRole("radio", { name: "Off" })).toBeChecked();
    }, WAIT);

    const edited = peekDraft("home")?.rows.find((r) => r.source.kind === "picked-by-ether");
    expect(edited?.look.numbered).toBe(false);
    expect(edited?.look.trailer).toBe(false);

    // Switching back to source clears both back to undefined.
    fireEvent.click(within(numbered).getByRole("radio", { name: "Like the source" }));
    fireEvent.click(within(trailer).getByRole("radio", { name: "Like the source" }));
    await waitFor(() => {
      expect(within(numbered).getByRole("radio", { name: "Like the source" })).toBeChecked();
      expect(within(trailer).getByRole("radio", { name: "Like the source" })).toBeChecked();
    }, WAIT);
  });
});
