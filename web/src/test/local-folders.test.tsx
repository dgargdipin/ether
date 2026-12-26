import { act, fireEvent, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { beforeAll, describe, expect, it } from "vitest";
import { calls, renderApp, settleUi } from "./harness";

const wait = { timeout: 15000 };

beforeAll(async () => {
  await Promise.all([
    import("../pages/libraries/Libraries"),
    import("../pages/libraries/LibraryPage"),
  ]);
});

describe("Local folders console UI", () => {
  it("keeps a pasted path through a slow initial listing and previews that path before adding", async () => {
    const user = userEvent.setup();
    let finishInitialListing!: () => void;
    const initialListing = new Promise<void>((resolve) => (finishInitialListing = resolve));
    const { fake } = renderApp("/libraries", {}, (f) => {
      const fetch = f.fetch;
      f.fetch = async (input, init) => {
        if (String(input).endsWith("/local-folders/folders")) await initialListing;
        return fetch(input, init);
      };
    });
    fireEvent.click(await screen.findByRole("button", { name: "New library" }, wait));
    const picker = within(await screen.findByRole("dialog", { name: "New library" }));
    fireEvent.click(await picker.findByRole("button", { name: "Folder on this server" }));
    const path = picker.getByRole("textbox", { name: "Go to folder path" });
    const add = picker.getByRole("button", { name: "Add folder" });
    expect(add).toBeDisabled();
    await user.click(path);
    await user.paste("/fixture/videos");
    await act(async () => finishInitialListing());
    expect(path).toHaveValue("/fixture/videos");
    expect(picker.getByText("Folder path").parentElement).toHaveTextContent("/fixture/videos");
    fireEvent.click(add);
    await picker.findByRole("button", { name: "/fixture/videos" }, wait);
    expect(calls(fake, "POST", "/local-folders/preview").map((call) => call.body)).toEqual([
      { path: "/fixture/videos" },
    ]);
    fireEvent.click(picker.getByRole("button", { name: "Continue" }));
    fireEvent.click(picker.getByRole("button", { name: /Everything from this source/ }));
    fireEvent.change(await screen.findByLabelText("Library name"), {
      target: { value: "Local fixture" },
    });
    fireEvent.click(screen.getByRole("button", { name: "Create library" }));
    await screen.findByRole("heading", { name: "Local fixture", level: 1 }, wait);
    expect(
      calls(fake, "POST", "/libraries").find((call) => call.path === "/libraries")?.body,
    ).toMatchObject({ folderPaths: ["/fixture/videos"] });
  });

  it("keeps an explicitly cleared path empty when a previous Enter listing completes", async () => {
    const user = userEvent.setup();
    let release!: () => void;
    const delayed = new Promise<void>((resolve) => (release = resolve));
    const { fake } = renderApp("/libraries", {}, (f) => {
      const fetch = f.fetch;
      f.fetch = async (input, init) => {
        if (String(input).includes("path=%2Ffixture%2Fslow")) await delayed;
        return fetch(input, init);
      };
    });
    fireEvent.click(await screen.findByRole("button", { name: "New library" }, wait));
    const picker = within(await screen.findByRole("dialog", { name: "New library" }));
    fireEvent.click(await picker.findByRole("button", { name: "Folder on this server" }));
    await picker.findByRole("list", { name: "Subfolders" }, wait);
    const path = picker.getByRole("textbox", { name: "Go to folder path" });
    await user.click(path);
    await user.paste("/fixture/slow");
    await user.keyboard("{Enter}");
    expect(picker.getByRole("button", { name: "Go" })).toBeDisabled();
    await user.clear(path);
    await act(async () => release());
    expect(path).toHaveValue("");
    expect(picker.getByRole("button", { name: "Add folder" })).toBeDisabled();
    expect(picker.getByRole("button", { name: "Preview" })).toBeDisabled();
    expect(calls(fake, "POST", "/local-folders/preview")).toHaveLength(0);

    await user.paste("/srv/media/Movies/");
    await user.keyboard("{Enter}");
    await settleUi(() => expect(path).toHaveValue("/srv/media/Movies"));
    expect(picker.getByRole("button", { name: "Add folder" })).toBeEnabled();
  });

  it("creates a library with TMDB and folders chosen in the same drawer", async () => {
    const { fake } = renderApp("/libraries", { latencyMs: 15 });
    fireEvent.click(await screen.findByRole("button", { name: "New library" }, wait));
    const picker = within(await screen.findByRole("dialog", { name: "New library" }));
    fireEvent.click(await picker.findByRole("button", { name: "TMDB Movies" }));
    for (const path of ["/srv/media/Movies", "D:\\Media\\4K", "\\\\nas\\share\\Series"]) {
      fireEvent.click(await picker.findByRole("button", { name: "Folder on this server" }));
      await picker.findByRole("list", { name: "Subfolders" }, wait);
      const addFolder = picker.getByRole("button", { name: "Add folder" });
      fireEvent.change(picker.getByRole("textbox", { name: "Go to folder path" }), {
        target: { value: path },
      });
      fireEvent.click(addFolder);
      expect(await picker.findByRole("button", { name: path })).toHaveAttribute(
        "aria-current",
        "true",
      );
    }
    fireEvent.click(await picker.findByRole("button", { name: "Continue" }, wait));
    fireEvent.click(picker.getByRole("button", { name: /Everything from this source/ }));
    fireEvent.change(await screen.findByLabelText("Library name"), {
      target: { value: "Family Media" },
    });
    fireEvent.click(screen.getByRole("button", { name: "Create library" }));
    expect(
      await screen.findByRole("heading", { name: "Family Media", level: 1 }, wait),
    ).toBeVisible();
    expect(
      calls(fake, "POST", "/libraries").find((call) => call.path === "/libraries")?.body,
    ).toMatchObject({
      sources: ["tmdb-movies"],
      folderPaths: ["/srv/media/Movies", "D:\\Media\\4K", "\\\\nas\\share\\Series"],
    });
  });

  it("defaults folder-only libraries to Movies & TV shows and saves mixed mediaType", async () => {
    const { fake } = renderApp("/libraries", { latencyMs: 15 });
    fireEvent.click(await screen.findByRole("button", { name: "New library" }, wait));
    const picker = within(await screen.findByRole("dialog", { name: "New library" }));
    fireEvent.click(await picker.findByRole("button", { name: "Folder on this server" }));
    await picker.findByRole("list", { name: "Subfolders" }, wait);
    fireEvent.change(picker.getByRole("textbox", { name: "Go to folder path" }), {
      target: { value: "/srv/media/Mixed" },
    });
    fireEvent.click(picker.getByRole("button", { name: "Add folder" }));
    fireEvent.click(await picker.findByRole("button", { name: "Continue" }, wait));
    fireEvent.click(picker.getByRole("button", { name: /Everything from this source/ }));
    expect(await screen.findByRole("radio", { name: "Movies & TV shows" })).toBeChecked();
    fireEvent.change(await screen.findByLabelText("Library name"), {
      target: { value: "Mixed Vault" },
    });
    fireEvent.click(screen.getByRole("button", { name: "Create library" }));
    expect(
      await screen.findByRole("heading", { name: "Mixed Vault", level: 1 }, wait),
    ).toBeVisible();
    expect(
      calls(fake, "POST", "/libraries").find((call) => call.path === "/libraries")?.body,
    ).toMatchObject({
      mediaType: "",
      folderPaths: ["/srv/media/Mixed"],
    });
  });

  it("shows only non-zero preview counts, defaults home-video folder to Home videos, and hides Details from", async () => {
    const { fake } = renderApp("/libraries", { latencyMs: 15 });
    fireEvent.click(await screen.findByRole("button", { name: "New library" }, wait));
    const picker = within(await screen.findByRole("dialog", { name: "New library" }));
    fireEvent.click(await picker.findByRole("button", { name: "Folder on this server" }));
    await picker.findByRole("list", { name: "Subfolders" }, wait);
    fireEvent.change(picker.getByRole("textbox", { name: "Go to folder path" }), {
      target: { value: "/srv/media/Home Videos" },
    });
    fireEvent.click(picker.getByRole("button", { name: "Preview" }));
    const preview = await picker.findByRole("status", { name: "Folder preview" }, wait);
    expect(preview).toHaveTextContent("42 home videos");
    expect(preview).not.toHaveTextContent("0 movies");
    expect(preview).not.toHaveTextContent("0 shows");

    fireEvent.click(picker.getByRole("button", { name: "Add folder" }));
    fireEvent.click(await picker.findByRole("button", { name: "Continue" }, wait));
    fireEvent.click(picker.getByRole("button", { name: /Everything from this source/ }));
    expect(await screen.findByRole("radio", { name: "Home videos" })).toBeChecked();
    expect(screen.queryByText("Details from")).not.toBeInTheDocument();

    fireEvent.change(await screen.findByLabelText("Library name"), {
      target: { value: "Family Tapes" },
    });
    fireEvent.click(screen.getByRole("button", { name: "Create library" }));
    expect(
      await screen.findByRole("heading", { name: "Family Tapes", level: 1 }, wait),
    ).toBeVisible();
    expect(
      calls(fake, "POST", "/libraries").find((call) => call.path === "/libraries")?.body,
    ).toMatchObject({
      mediaType: "home-video",
      folderPaths: ["/srv/media/Home Videos"],
    });
  });

  it("renders online and offline folders in one list and handles rescan, change, and safe remove confirmation", async () => {
    const { fake } = renderApp("/libraries/1/sources");

    expect(await screen.findByRole("heading", { name: "Movies", level: 1 }, wait)).toBeVisible();

    const list = await screen.findByRole("list", { name: "Library sources" }, wait);
    await within(list).findByText("/mnt/usb-drive/Archive", {}, wait);
    const allRows = within(list).getAllByRole("listitem");
    const rows = allRows.slice(1);
    expect(rows).toHaveLength(2);

    // No standalone per-row buttons in Sources list (all row actions live in ⋯ menu)
    expect(within(list).queryByRole("button", { name: "Rescan" })).not.toBeInTheDocument();
    expect(
      within(list).queryByRole("link", { name: "Manage in Integrations" }),
    ).not.toBeInTheDocument();

    // TMDB row has Manage in Integrations in its ⋯ menu
    fireEvent.click(within(allRows[0]!).getByRole("button", { name: "More actions" }));
    expect(screen.getByRole("menuitem", { name: "Manage in Integrations" })).toBeInTheDocument();
    fireEvent.click(within(allRows[0]!).getByRole("button", { name: "More actions" }));

    // Online row
    expect(rows[0]).toHaveTextContent("/srv/media/Movies");
    expect(rows[0]).toHaveTextContent("Online");
    expect(rows[0]).toHaveTextContent("3 files not matched");
    expect(rows[0]).toHaveTextContent("1 unreadable file");

    // Offline row with plain reason
    expect(rows[1]).toHaveTextContent("/mnt/usb-drive/Archive");
    expect(rows[1]).toHaveTextContent("Offline");
    expect(within(rows[1]!).getByText("Offline")).toHaveAttribute(
      "title",
      "Folder is empty — was a drive unplugged?",
    );

    // Rescan online folder from ⋯ menu
    fireEvent.click(within(rows[0]!).getByRole("button", { name: "More actions" }));
    expect(screen.getByRole("menuitem", { name: "Link folder…" })).toBeInTheDocument();
    fireEvent.click(screen.getByRole("menuitem", { name: "Rescan" }));
    expect(screen.queryByRole("menuitem", { name: "Change folder" })).not.toBeInTheDocument();
    await settleUi(() => {
      expect(calls(fake, "POST", "/local-folders/roots/101/rescan")).toHaveLength(1);
    });

    // Change offline folder path
    fireEvent.click(within(rows[1]!).getByRole("button", { name: "More actions" }));
    fireEvent.click(screen.getByRole("menuitem", { name: "Change folder" }));
    const editDrawer = await screen.findByRole("dialog", { name: "Change folder" });
    const editPath = within(editDrawer).getByRole("textbox", { name: "Go to folder path" });
    await settleUi(() => {
      expect(editPath).toHaveValue("/mnt/usb-drive/Archive");
    });
    fireEvent.change(editPath, { target: { value: "/srv/media/4K Archive" } });
    fireEvent.click(within(editDrawer).getByRole("button", { name: "Save folder" }));

    await settleUi(() => {
      expect(calls(fake, "POST", "/local-folders/roots/102/edit").at(-1)?.body).toEqual({
        path: "/srv/media/4K Archive",
      });
      expect(screen.getByRole("list", { name: "Library sources" })).toHaveTextContent(
        "/srv/media/4K Archive",
      );
    });

    // Remove folder shows confirmation stating files on disk are never touched
    const updatedRows = within(screen.getByRole("list", { name: "Library sources" })).getAllByRole(
      "listitem",
    );
    fireEvent.click(within(updatedRows[2]!).getByRole("button", { name: "More actions" }));
    fireEvent.click(screen.getByRole("menuitem", { name: "Remove" }));

    expect(await screen.findByText(/Stop using.*4K Archive/)).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: "Remove folder", hidden: true }));

    await settleUi(() => {
      expect(calls(fake, "POST", "/local-folders/roots/102/remove")).toHaveLength(1);
      expect(
        within(screen.getByRole("list", { name: "Library sources" })).getAllByRole("listitem"),
      ).toHaveLength(2);
    });
  });

  it("resolves Needs a look files via click-to-match view with footer actions, immediate episode fields, and inline validation", async () => {
    const { fake } = renderApp("/libraries/1/sources");
    fireEvent.click(await screen.findByRole("button", { name: "3 files not matched" }, wait));

    const dialog = await screen.findByRole("dialog", { name: "Unmatched files" }, wait);
    const queue = await within(dialog).findByRole("list", { name: "Unmatched files" }, wait);
    let items = within(queue).getAllByRole("listitem");
    expect(items).toHaveLength(4);

    // No per-file action buttons in list view
    expect(within(queue).queryByRole("button", { name: "Ignore" })).not.toBeInTheDocument();
    expect(within(queue).queryByRole("button", { name: "Search" })).not.toBeInTheDocument();

    // First item: Solaris.mkv — click file row, then click the 1972 Solaris candidate poster card
    expect(items[0]).toHaveTextContent("Solaris.mkv");
    expect(items[0]).toHaveTextContent("/srv/media/Movies/Sci-Fi");
    fireEvent.click(within(items[0]!).getByRole("button"));
    const solaris1972 = within(dialog).getAllByRole("button", { name: /Solaris/ })[0]!;
    fireEvent.click(solaris1972);

    await settleUi(() => {
      expect(calls(fake, "POST", "/local-folders/needs-look/501").at(-1)?.body).toMatchObject({
        kind: "movie",
        candidate: { tmdb: 593, title: "Solaris", year: 1972, kind: "movie" },
      });
      expect(
        within(screen.getByRole("list", { name: "Unmatched files" })).getAllByRole("listitem"),
      ).toHaveLength(3);
    });

    // Second item: click file row, then use footer "Search" with reused TitleSearch
    items = within(screen.getByRole("list", { name: "Unmatched files" })).getAllByRole("listitem");
    fireEvent.click(within(items[0]!).getByRole("button"));
    fireEvent.click(within(dialog).getByRole("button", { name: "Search" }));
    const searchInput = await within(dialog).findByPlaceholderText("Search movies and TV shows…");
    fireEvent.change(searchInput, { target: { value: "the" } });
    const resultsList = await within(dialog).findByRole("list", { name: "Search results" }, wait);
    const firstResult = within(resultsList).getAllByRole("button")[0]!;
    fireEvent.click(firstResult);

    await settleUi(() => {
      expect(calls(fake, "POST", "/local-folders/needs-look/502")).toHaveLength(1);
      expect(
        within(screen.getByRole("list", { name: "Unmatched files" })).getAllByRole("listitem"),
      ).toHaveLength(2);
    });

    // Third item: click file row, then mark as "It's a home video" from footer
    items = within(screen.getByRole("list", { name: "Unmatched files" })).getAllByRole("listitem");
    fireEvent.click(within(items[0]!).getByRole("button"));
    fireEvent.click(within(dialog).getByRole("button", { name: "It's a home video" }));

    await settleUi(() => {
      expect(calls(fake, "POST", "/local-folders/needs-look/503").at(-1)?.body).toEqual({
        kind: "personal",
      });
      expect(
        within(screen.getByRole("list", { name: "Unmatched files" })).getAllByRole("listitem"),
      ).toHaveLength(1);
    });

    // Fourth item: picking a TV show shows Season/Episodes immediately with no failed API call
    items = within(screen.getByRole("list", { name: "Unmatched files" })).getAllByRole("listitem");
    expect(items[0]).toHaveTextContent("The.Office.Pilot.mkv");
    fireEvent.click(within(items[0]!).getByRole("button"));
    fireEvent.click(within(dialog).getAllByRole("button", { name: /The Office/ })[0]!);

    const season = await within(dialog).findByLabelText("Season", {}, wait);
    expect(within(dialog).getByLabelText("Episodes")).toBeVisible();
    expect(calls(fake, "POST", "/local-folders/needs-look/504")).toHaveLength(0);

    // Submitting without episode coordinates shows inline alert under the fields
    fireEvent.click(within(dialog).getByRole("button", { name: "Save match" }));
    expect(within(dialog).getByRole("alert")).toHaveTextContent(
      "Enter a season and one or more episode numbers.",
    );
    expect(calls(fake, "POST", "/local-folders/needs-look/504")).toHaveLength(0);

    fireEvent.change(season, { target: { value: "1" } });
    fireEvent.change(within(dialog).getByLabelText("Episodes"), { target: { value: "1, 2" } });
    fireEvent.click(within(dialog).getByRole("button", { name: "Save match" }));

    await settleUi(() => {
      expect(calls(fake, "POST", "/local-folders/needs-look/504").at(-1)?.body).toMatchObject({
        kind: "episode",
        season: 1,
        episodes: [1, 2],
      });
    });

    expect(await screen.findByText("All files matched")).toBeVisible();
  });

  it("supports ignoring a file from its match view footer in Needs a look", async () => {
    const { fake } = renderApp("/libraries/1/sources");
    fireEvent.click(await screen.findByRole("button", { name: "3 files not matched" }, wait));

    const dialog = await screen.findByRole("dialog", { name: "Unmatched files" }, wait);
    const queue = await within(dialog).findByRole("list", { name: "Unmatched files" }, wait);
    const first = within(queue).getAllByRole("listitem")[0]!;
    fireEvent.click(within(first).getByRole("button"));
    fireEvent.click(within(dialog).getByRole("button", { name: "Ignore" }));

    await settleUi(() => {
      expect(calls(fake, "POST", "/local-folders/needs-look/501").at(-1)?.body).toEqual({
        kind: "ignored",
      });
    });
  });

  it("browses Home videos from the library subtab in a full-width list with breadcrumbs", async () => {
    renderApp("/libraries/1");
    fireEvent.click(await screen.findByRole("tab", { name: "Home videos" }, wait));

    const list = await screen.findByRole("list", { name: "Home videos" }, wait);
    expect(within(list).getByRole("button", { name: /2025 Summer Trip/ })).toBeVisible();
    expect(within(list).getByRole("button", { name: /Birthdays/ })).toBeVisible();
    expect(within(list).getByText("First Snow in the Backyard")).toBeVisible();

    // Drill into "2025 Summer Trip" -> "Hikes"
    fireEvent.click(within(list).getByRole("button", { name: /2025 Summer Trip/ }));
    expect(await screen.findByText("Lake Cabin Weekend")).toBeVisible();
    fireEvent.click(screen.getByRole("button", { name: /Hikes/ }));
    expect(await screen.findByText("Ridge Trail")).toBeVisible();

    // Navigate back to root via breadcrumb
    const crumbs = screen.getByRole("navigation", { name: "Home video folders" });
    fireEvent.click(within(crumbs).getByRole("button", { name: "Home videos" }));
    expect(await screen.findByText("First Snow in the Backyard")).toBeVisible();
  });

  it("simplifies Local folders library settings and removes plugin-era Local folders UI", async () => {
    const { fake } = renderApp("/libraries/1/settings");

    const tplRes = await fake.fetch("http://localhost/ether/api/plugins/studio/templates");
    const tplJson = (await tplRes.json()) as { templates: { id: string }[] };
    expect((tplJson.templates ?? []).some((tpl) => tpl.id === "local_files")).toBe(false);

    const mpRes = await fake.fetch("http://localhost/ether/api/plugins/marketplace");
    const mpJson = (await mpRes.json()) as { entries: { id: string }[] };
    expect((mpJson.entries ?? []).some((p) => p.id === "community.local.folders")).toBe(false);

    expect(await screen.findByRole("heading", { name: "Movies", level: 1 }, wait)).toBeVisible();
    expect(await screen.findByRole("button", { name: "Delete" }, wait)).toBeVisible();
    expect(screen.queryByRole("list", { name: "Library sources" })).not.toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Details from" })).toBeInTheDocument();
    expect(screen.getAllByRole("tab").map((tab) => tab.textContent)).toEqual([
      "Browse",
      "Home videos",
      "Sources",
      "Rules",
      "Tabs",
      "Settings",
    ]);
  });
});
