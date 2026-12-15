import { fireEvent, screen, within } from "@testing-library/react";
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
  it("creates a multi-folder library with browsed, Windows, and UNC paths and live preview counts", async () => {
    const { fake } = renderApp("/libraries", { latencyMs: 15 });

    fireEvent.click(await screen.findByRole("button", { name: "New library" }, wait));
    const picker = await screen.findByRole("dialog", { name: "New library" });

    // Local folders appears under "Included with Ether" with no duplicate plugin option
    const localBtn = await within(picker).findByRole("button", { name: /Local folders/ });
    expect(localBtn).toBeVisible();
    fireEvent.click(localBtn);

    const drawer = await screen.findByRole("dialog", { name: "New library" });
    expect(within(drawer).getByLabelText("Library name")).toHaveValue("");
    expect(within(drawer).getByRole("button", { name: "Create library" })).toBeDisabled();

    // Open folder browser, navigate into /srv/media/Movies, go Up to /srv/media, and choose it
    fireEvent.click(within(drawer).getByRole("button", { name: "Browse folders" }));
    const browserDrawer = await screen.findByRole("dialog", { name: "Choose folder" });
    const subfolders = await within(browserDrawer).findByRole("list", { name: "Subfolders" }, wait);
    const browseInput = within(browserDrawer).getByRole("textbox", { name: "Go to folder path" });
    fireEvent.click(within(subfolders).getByRole("button", { name: "Movies" }));
    await settleUi(() => expect(browseInput).toHaveValue("/srv/media/Movies"));
    fireEvent.click(within(browserDrawer).getByRole("button", { name: "Up" }));
    await settleUi(() => expect(browseInput).toHaveValue("/srv/media"));
    fireEvent.click(within(browserDrawer).getByRole("button", { name: "Choose this folder" }));

    const backInDrawer = await screen.findByRole("dialog", { name: "New library" });
    expect(within(backInDrawer).getByLabelText("Library name")).toHaveValue("media");

    // Live preview summary shows exact counts + unreadable count
    const preview = await within(backInDrawer).findByRole(
      "status",
      { name: "Folder preview" },
      wait,
    );
    await settleUi(() => {
      expect(preview).toHaveTextContent(
        "1,243 movies · 310 shows · 14 need a look · 3 home videos",
      );
      expect(preview).toHaveTextContent("2 files could not be read");
    });

    // Type Windows and UNC paths directly for multi-folder selection
    const pathInput = within(backInDrawer).getByRole("textbox", { name: "Folder path" });
    fireEvent.change(pathInput, { target: { value: "D:\\Media\\4K" } });
    fireEvent.click(within(backInDrawer).getByRole("button", { name: "Add" }));

    fireEvent.change(pathInput, { target: { value: "\\\\nas\\share\\Series" } });
    fireEvent.keyDown(pathInput, { key: "Enter" });

    // Unreadable folder surfaces a plain error notice without blocking other folders
    fireEvent.change(pathInput, { target: { value: "/mnt/restricted" } });
    fireEvent.click(within(backInDrawer).getByRole("button", { name: "Add" }));

    const selected = within(backInDrawer).getByRole("list", { name: "Selected folders" });
    expect(within(selected).getByText("/srv/media")).toBeVisible();
    expect(within(selected).getByText("D:\\Media\\4K")).toBeVisible();
    expect(within(selected).getByText("\\\\nas\\share\\Series")).toBeVisible();

    await settleUi(() => {
      expect(preview).toHaveTextContent(/Can't read \/mnt\/restricted/i);
    });

    // Remove the unreadable folder before saving
    fireEvent.click(within(selected).getByRole("button", { name: "Remove /mnt/restricted" }));

    const nameInput = within(backInDrawer).getByLabelText("Library name");
    fireEvent.change(nameInput, { target: { value: "Family Media" } });
    fireEvent.click(within(backInDrawer).getByRole("button", { name: "Create library" }));

    // Navigates to the newly created Local folders library page
    expect(
      await screen.findByRole("heading", { name: "Family Media", level: 1 }, wait),
    ).toBeVisible();
    expect(calls(fake, "POST", "/local-folders/libraries")).toHaveLength(1);
    const rootCalls = calls(fake, "POST", "/local-folders/roots").filter(
      (c) => c.path === "/local-folders/roots",
    );
    expect(rootCalls.map((c) => (c.body as { path: string }).path)).toEqual([
      "/srv/media",
      "D:\\Media\\4K",
      "\\\\nas\\share\\Series",
    ]);
  });

  it("renders online and offline folders in one list and handles rescan, change, and safe remove confirmation", async () => {
    const { fake } = renderApp("/libraries/12");

    expect(
      await screen.findByRole("heading", { name: "Local Media", level: 1 }, wait),
    ).toBeVisible();

    const list = await screen.findByRole("list", { name: "Library folders" }, wait);
    const rows = within(list).getAllByRole("listitem");
    expect(rows).toHaveLength(2);

    // Online row
    expect(rows[0]).toHaveTextContent("/srv/media/Movies");
    expect(rows[0]).toHaveTextContent("Online");
    expect(rows[0]).toHaveTextContent("1,252 files");
    expect(rows[0]).toHaveTextContent("3 need a look");
    expect(rows[0]).toHaveTextContent("1 unreadable file");

    // Offline row with plain reason
    expect(rows[1]).toHaveTextContent("/mnt/usb-drive/Archive");
    expect(rows[1]).toHaveTextContent("Offline");
    expect(rows[1]).toHaveTextContent("Folder is empty — was a drive unplugged?");

    // Rescan online folder
    fireEvent.click(within(rows[0]!).getByRole("button", { name: "Rescan" }));
    await settleUi(() => {
      expect(calls(fake, "POST", "/local-folders/roots/101/rescan")).toHaveLength(1);
    });

    // Change offline folder path
    fireEvent.click(within(rows[1]!).getByRole("button", { name: "Change folder" }));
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
      expect(screen.getByRole("list", { name: "Library folders" })).toHaveTextContent(
        "/srv/media/4K Archive",
      );
    });

    // Remove folder shows confirmation stating files on disk are never touched
    const updatedRows = within(screen.getByRole("list", { name: "Library folders" })).getAllByRole(
      "listitem",
    );
    fireEvent.click(within(updatedRows[1]!).getByRole("button", { name: "Remove" }));

    expect(await screen.findByText("Remove folder?")).toBeInTheDocument();
    expect(screen.getByText(/Your files on disk are never touched\./)).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: "Remove folder", hidden: true }));

    await settleUi(() => {
      expect(calls(fake, "POST", "/local-folders/roots/102/remove")).toHaveLength(1);
      expect(
        within(screen.getByRole("list", { name: "Library folders" })).getAllByRole("listitem"),
      ).toHaveLength(1);
    });
  });

  it("resolves Needs a look files via one-click poster guess, catalogue search, and home video", async () => {
    const { fake } = renderApp("/libraries/12/needs-look");

    const queue = await screen.findByRole("list", { name: "Files needing a look" }, wait);
    let items = within(queue).getAllByRole("listitem");
    expect(items).toHaveLength(4);

    // First item: Solaris.mkv — click the 1972 Solaris candidate poster card
    expect(items[0]).toHaveTextContent("Solaris.mkv");
    expect(items[0]).toHaveTextContent("/srv/media/Movies/Sci-Fi");
    const solaris1972 = within(items[0]!).getAllByRole("button", { name: /Solaris/ })[0]!;
    fireEvent.click(solaris1972);

    await settleUi(() => {
      expect(calls(fake, "POST", "/local-folders/needs-look/501").at(-1)?.body).toMatchObject({
        kind: "movie",
        candidate: { tmdb: 593, title: "Solaris", year: 1972, kind: "movie" },
      });
      expect(
        within(screen.getByRole("list", { name: "Files needing a look" })).getAllByRole("listitem"),
      ).toHaveLength(3);
    });

    // Second item: use "Search for it" with reused TitleSearch
    items = within(screen.getByRole("list", { name: "Files needing a look" })).getAllByRole(
      "listitem",
    );
    fireEvent.click(within(items[0]!).getByRole("button", { name: "Search for it" }));
    const searchInput = await within(items[0]!).findByPlaceholderText(
      "Search movies and TV shows…",
    );
    fireEvent.change(searchInput, { target: { value: "the" } });
    const resultsList = await within(items[0]!).findByRole(
      "list",
      { name: "Search results" },
      wait,
    );
    const firstResult = within(resultsList).getAllByRole("button")[0]!;
    fireEvent.click(firstResult);

    await settleUi(() => {
      expect(calls(fake, "POST", "/local-folders/needs-look/502")).toHaveLength(1);
      expect(
        within(screen.getByRole("list", { name: "Files needing a look" })).getAllByRole("listitem"),
      ).toHaveLength(2);
    });

    // Third item: mark as "It's a home video"
    items = within(screen.getByRole("list", { name: "Files needing a look" })).getAllByRole(
      "listitem",
    );
    fireEvent.click(within(items[0]!).getByRole("button", { name: "It's a home video" }));

    await settleUi(() => {
      expect(calls(fake, "POST", "/local-folders/needs-look/503").at(-1)?.body).toEqual({
        kind: "personal",
      });
      expect(
        within(screen.getByRole("list", { name: "Files needing a look" })).getAllByRole("listitem"),
      ).toHaveLength(1);
    });

    // Fourth item: no episode numbers in the name, so the server asks for them
    items = within(screen.getByRole("list", { name: "Files needing a look" })).getAllByRole(
      "listitem",
    );
    expect(items[0]).toHaveTextContent("The.Office.Pilot.mkv");
    fireEvent.click(within(items[0]!).getAllByRole("button", { name: /The Office/ })[0]!);
    const season = await within(items[0]!).findByLabelText("Season", {}, wait);
    expect(calls(fake, "POST", "/local-folders/needs-look/504")).toHaveLength(1);
    fireEvent.change(season, { target: { value: "1" } });
    fireEvent.change(within(items[0]!).getByLabelText("Episodes"), { target: { value: "1, 2" } });
    fireEvent.click(within(items[0]!).getAllByRole("button", { name: /The Office/ })[0]!);

    await settleUi(() => {
      expect(calls(fake, "POST", "/local-folders/needs-look/504").at(-1)?.body).toMatchObject({
        kind: "episode",
        season: 1,
        episodes: [1, 2],
      });
    });

    expect(await screen.findByText("Nothing needs a look")).toBeVisible();
  });

  it("supports ignoring a file in Needs a look", async () => {
    const { fake } = renderApp("/libraries/12/needs-look");

    const queue = await screen.findByRole("list", { name: "Files needing a look" }, wait);
    const first = within(queue).getAllByRole("listitem")[0]!;
    fireEvent.click(within(first).getByRole("button", { name: "Ignore" }));

    await settleUi(() => {
      expect(calls(fake, "POST", "/local-folders/needs-look/501").at(-1)?.body).toEqual({
        kind: "ignored",
      });
    });
  });

  it("browses Home videos by folder in a single list with breadcrumbs", async () => {
    renderApp("/libraries/12/personal");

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
    const { fake } = renderApp("/libraries/12/settings");

    const tplRes = await fake.fetch("http://localhost/ether/api/plugins/studio/templates");
    const tplJson = (await tplRes.json()) as { templates: { id: string }[] };
    expect((tplJson.templates ?? []).some((tpl) => tpl.id === "local_files")).toBe(false);

    const mpRes = await fake.fetch("http://localhost/ether/api/plugins/marketplace");
    const mpJson = (await mpRes.json()) as { entries: { id: string }[] };
    expect((mpJson.entries ?? []).some((p) => p.id === "community.local.folders")).toBe(false);

    expect(
      await screen.findByRole("heading", { name: "Local Media", level: 1 }, wait),
    ).toBeVisible();
    expect(await screen.findByRole("button", { name: "Delete" }, wait)).toBeVisible();
    await settleUi(() => expect(screen.getAllByText("Folder offline")).toHaveLength(2));
    expect(screen.queryByText(/Titles come from/i)).not.toBeInTheDocument();
  });
});
