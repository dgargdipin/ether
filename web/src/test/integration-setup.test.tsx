import { fireEvent, screen, waitFor, within, cleanup } from "@testing-library/react";
import { afterEach, it, expect } from "vitest";
import { calls, renderApp } from "./harness";
afterEach(cleanup);
it.each([
  "Trakt",
  "Simkl",
  "Language model",
  "OpenSubtitles",
  "SubDL",
  "SubSource",
  "TheIntroDB",
  "OMDb and MDBList",
  "PostersPlus",
  "XRDB",
  "BetterPosters",
  "RPDB",
  "Custom posters",
])("%s opens setup before activation", async (name) => {
  renderApp("/services/overview", {}, (f) => {
    f.state.config.posters = undefined;
    f.state.config.trakt.enabled = false;
    f.state.config.simkl = { enabled: false, clientId: "", clientSecret: "" };
    f.state.config.llm.enabled = false;
    f.state.config.llm.model = "";
    f.state.config.openSubtitles.enabled = false;
    f.state.config.subdl.enabled = false;
    f.state.config.subsource.enabled = false;
    f.state.config.napisy24 = { enabled: false };
    f.state.config.markers = { theIntroDb: false, apiKey: "" };
  });
  const toggle = await screen.findByRole("switch", { name: name + " enabled" });
  await waitFor(() => expect(toggle).toBeEnabled());
  fireEvent.click(toggle);
  const dialog = await screen.findByRole("dialog");
  expect(within(dialog).getByRole("button", { name: "Cancel" })).toBeInTheDocument();
  expect(within(dialog).getByRole("button", { name: "Save and enable" })).toBeInTheDocument();
  expect(
    dialog.querySelectorAll('input,select,button[aria-haspopup="listbox"]').length,
  ).toBeGreaterThan(0);
  const fields = Array.from(dialog.querySelectorAll("label")).map((el) => el.textContent);
  const routes: Record<string, string> = {
    Trakt: "trakt",
    Simkl: "simkl",
    "Language model": "llm",
    OpenSubtitles: "opensubtitles",
    SubDL: "subdl",
    SubSource: "subsource",
    TheIntroDB: "introdb",
    TMDB: "tmdb",
    "OMDb and MDBList": "ratings",
    PostersPlus: "postersplus",
    XRDB: "xrdb",
    BetterPosters: "betterposters",
    RPDB: "rpdb",
    "Custom posters": "custom",
  };
  cleanup();
  renderApp("/services/" + routes[name], {}, (f) => {
    if (name === "OMDb and MDBList") {
      const fetch = f.fetch;
      f.fetch = (input, init) =>
        String(input).endsWith("/discovery/ratings/settings")
          ? Promise.resolve(
              Response.json({
                enabled: true,
                provider: "omdb",
                apiKey: "[configured]",
                backupProvider: "",
                backupApiKey: "",
              }),
            )
          : fetch(input, init);
    }
    f.state.config.trakt.enabled = true;
    f.state.config.simkl = { enabled: true, clientId: "", clientSecret: "" };
    f.state.config.llm.enabled = true;
    f.state.config.openSubtitles.enabled = true;
    f.state.config.subdl = { enabled: true, apiKey: "" };
    f.state.config.subsource = { enabled: true, apiKey: "" };
    f.state.config.napisy24 = { enabled: true };
    f.state.config.markers = { theIntroDb: true, apiKey: "" };
    f.state.config.posters = {
      version: 1,
      enabled: false,
      source: "tmdb",
      baseUrl: "",
      apiKey: "",
      urlTemplate: "",
      accounts: ["postersplus", "xrdb", "betterposters", "rpdb", "custom"].includes(routes[name]!)
        ? {
            [routes[name]!]: {
              enabled: true,
              source: routes[name]!,
              baseUrl: "",
              apiKey: "",
              urlTemplate: "",
            },
          }
        : {},
    };
  });
  await waitFor(() =>
    expect(
      screen.getByRole("tab", {
        name,
      }),
    ).toHaveAttribute("aria-selected", "true"),
  );
  await waitFor(() => expect(screen.getAllByRole("heading", { name })).toHaveLength(1));
  if (name === "TMDB")
    expect(screen.queryByRole("switch", { name: "TMDB account enabled" })).toBeNull();
  else
    expect(
      await screen.findByRole("switch", { name: name + " account enabled" }),
    ).toBeInTheDocument();
  for (const field of fields)
    if (field) expect((await screen.findAllByText(field)).length).toBeGreaterThan(0);
  if (name === "Language model")
    expect(screen.getByRole("button", { name: "Provider" })).toBeInTheDocument();
});

it("turns TheIntroDB lookups on from its card switch", async () => {
  const { fake } = renderApp("/services/overview", {}, (f) => {
    f.state.config.markers = { theIntroDb: false, apiKey: "" };
  });
  fireEvent.click(await screen.findByRole("switch", { name: "TheIntroDB enabled" }));
  const dialog = await screen.findByRole("dialog");
  fireEvent.change(within(dialog).getByLabelText("Optional TheIntroDB key"), {
    target: { value: "intro-key" },
  });
  fireEvent.click(within(dialog).getByRole("button", { name: "Save and enable" }));
  await waitFor(() => expect(fake.state.config.markers?.theIntroDb).toBe(true));
  expect(fake.state.config.markers?.apiKey).toBe("intro-key");
});

it("keeps configured TMDB available and opens its full settings tab", async () => {
  const { fake } = renderApp("/services/overview", {}, (f) => {
    f.state.config.catalog.tmdbKey = "[configured]";
  });
  const manage = await screen.findByRole("link", { name: "Manage TMDB" });
  // Catalogue cards use the shared card: a configured TMDB shows its switch on.
  expect(await screen.findByRole("switch", { name: "TMDB enabled" })).toBeChecked();
  fireEvent.click(manage);
  const keyField = await screen.findByLabelText("TMDB API key");
  expect(screen.getByRole("radio", { name: /On digital release/ })).toBeVisible();
  expect(keyField).toHaveValue("[configured]");
  expect(screen.getByRole("button", { name: "Test" })).toBeInTheDocument();
  expect(fake.state.config.catalog.tmdbKey).toBe("[configured]");
});

it("keeps the TMDB overview switch editable when the environment owns the key", async () => {
  const { fake } = renderApp("/services/overview", { envMetadataKeys: ["tmdb"] }, (f) => {
    f.state.config.catalog.tmdbKey = "";
    f.state.config.catalog.tmdbDisabled = true;
  });
  const toggle = await screen.findByRole("switch", { name: "TMDB enabled" });
  await waitFor(() => expect(toggle).toBeEnabled());
  expect(toggle).not.toBeChecked();
  fireEvent.click(toggle);
  await waitFor(() => expect(fake.state.config.catalog.tmdbDisabled).toBe(false));
  fireEvent.click(await screen.findByRole("link", { name: "Manage TMDB" }));
  expect(await screen.findByLabelText("TMDB API key")).toBeDisabled();
});

it("enables and disables MDBList and Ratings from /services/overview", async () => {
  const { fake } = renderApp("/services/overview", {}, (f) => {
    f.state.config.mdblist = { enabled: false };
  });

  // Enable MDBList via overview card switch -> setup dialog -> Save and enable -> PUT /ether/api/config/mdblist, then toggle off and back on.
  const mdbSwitch = await screen.findByRole("switch", { name: "MDBList enabled" });
  await waitFor(() => expect(mdbSwitch).toBeEnabled());
  fireEvent.click(mdbSwitch);
  const mdbDialog = await screen.findByRole("dialog");
  fireEvent.click(within(mdbDialog).getByRole("button", { name: "Save and enable" }));
  await waitFor(() => expect(fake.state.config.mdblist?.enabled).toBe(true));
  fireEvent.click(screen.getByRole("switch", { name: "MDBList enabled" }));
  await waitFor(() => expect(fake.state.config.mdblist?.enabled).toBe(false));

  // Enable OMDb and MDBList (Ratings) via setup dialog -> Save and enable, then toggle off cleanly.
  const ratingsSwitch = await screen.findByRole("switch", { name: "OMDb and MDBList enabled" });
  await waitFor(() => expect(ratingsSwitch).toBeEnabled());
  fireEvent.click(ratingsSwitch);
  const ratingsDialog = await screen.findByRole("dialog");
  fireEvent.change(within(ratingsDialog).getByLabelText(/^API key/i), {
    target: { value: "ratings-key" },
  });
  fireEvent.click(within(ratingsDialog).getByRole("button", { name: "Save and enable" }));
  await waitFor(() =>
    expect(screen.getByRole("switch", { name: "OMDb and MDBList enabled" })).toBeChecked(),
  );
  fireEvent.click(screen.getByRole("switch", { name: "OMDb and MDBList enabled" }));
  await waitFor(() =>
    expect(screen.getByRole("switch", { name: "OMDb and MDBList enabled" })).not.toBeChecked(),
  );
});

it("offers setup on Overview when a disabled integration URL is opened", async () => {
  renderApp("/services/mdblist", {}, (f) => {
    f.state.config.mdblist = { enabled: false };
  });
  expect(await screen.findByRole("button", { name: "Set up MDBList" })).toBeInTheDocument();
  expect(screen.queryByRole("tab", { name: "MDBList" })).toBeNull();
  expect(screen.queryByRole("dialog")).toBeNull();
});

it("configures, pauses and resumes TheTVDB without discarding the key", async () => {
  const { fake } = renderApp("/services");
  const setup = await screen.findByRole("button", { name: "Set up TheTVDB" });
  await waitFor(() => expect(setup).toBeEnabled());
  fireEvent.click(setup);
  const drawer = await screen.findByRole("dialog", { name: "Set up TheTVDB" });
  fireEvent.change(within(drawer).getByLabelText("TheTVDB API key"), {
    target: { value: "tvdb-key" },
  });
  fireEvent.click(within(drawer).getByRole("button", { name: "Save and enable" }));
  fireEvent.click(await screen.findByRole("link", { name: "Manage TheTVDB" }));
  expect(await screen.findByRole("tab", { name: "TheTVDB" })).toHaveAttribute(
    "aria-selected",
    "true",
  );
  const on = await screen.findByRole("switch", { name: "TheTVDB account enabled" });
  await waitFor(() => expect(on).toBeEnabled());
  fireEvent.click(on);
  const off = await screen.findByRole("switch", { name: "TheTVDB enabled" });
  await waitFor(() => expect(off).not.toBeChecked());
  expect(fake.state.config.catalog.tvdbKey).toBe("••••");
  expect(calls(fake, "PUT", "/config/catalog").at(-1)?.body).toEqual({ tvdbDisabled: true });
  expect(screen.queryByRole("tab", { name: "TheTVDB" })).toBeNull();
  await waitFor(() => expect(off).toBeEnabled());
  fireEvent.click(off);
  expect(await screen.findByRole("link", { name: "Manage TheTVDB" })).toBeVisible();
  expect(screen.queryByRole("dialog")).toBeNull();
});

it("turns on TheTVDB with the built-in key without asking for one", async () => {
  window.history.replaceState(null, "", "/?tvdbBundled=1");
  try {
    const { fake } = renderApp("/services");
    // Off until the owner turns it on: a carried key never switches it on.
    const setup = await screen.findByRole("button", { name: "Set up TheTVDB" });
    expect(screen.getByRole("switch", { name: "TheTVDB enabled" })).not.toBeChecked();
    expect(screen.queryByText(/Please consider adding missing information/)).toBeNull();
    await waitFor(() => expect(setup).toBeEnabled());
    fireEvent.click(setup);
    expect(await screen.findByRole("link", { name: "Manage TheTVDB" })).toBeVisible();
    expect(screen.queryByRole("dialog")).toBeNull();
    expect(calls(fake, "PUT", "/config/catalog").at(-1)?.body).toEqual({
      tvdbDisabled: false,
      tvdbBuiltIn: true,
    });
    expect(fake.state.config.catalog.tvdbKey).toBe("");
    fireEvent.click(screen.getByRole("link", { name: "Manage TheTVDB" }));
    expect(await screen.findByText("Ether includes a key. You can use your own.")).toBeVisible();
    // Each source's page carries the credit its terms ask for, on the built-in key too.
    expect(screen.getByText(/Please consider adding missing information/)).toBeVisible();
    expect(screen.getByRole("link", { name: "TheTVDB" })).toHaveAttribute(
      "href",
      "https://thetvdb.com/subscribe",
    );
    fireEvent.click(screen.getByRole("tab", { name: "TMDB" }));
    expect(await screen.findByText(/is not endorsed or certified by TMDB/)).toBeVisible();
    expect(screen.getByRole("link", { name: "TMDB" })).toHaveAttribute(
      "href",
      "https://www.themoviedb.org",
    );
    expect(screen.queryByText("Saving an empty key disconnects this source.")).toBeNull();
  } finally {
    window.history.replaceState(null, "", "/");
  }
});

it("manages multiple Radarr instances inline, and hides the tab after the last is removed", async () => {
  const { fake } = renderApp("/services");
  fireEvent.click(await screen.findByRole("link", { name: "Manage Radarr" }));
  expect(await screen.findByRole("tab", { name: "Radarr" })).toHaveAttribute(
    "aria-selected",
    "true",
  );
  const home = within(await screen.findByRole("region", { name: "Home server" }));
  expect(home.getByLabelText("Name")).toHaveValue("Home server");
  expect(home.queryByRole("button", { name: /Manage/ })).toBeNull();
  fireEvent.click(screen.getByRole("button", { name: "Add Radarr" }));
  const add = within(screen.getByRole("region", { name: "Add Radarr" }));
  fireEvent.change(add.getByLabelText("Name"), { target: { value: "Movies archive" } });
  fireEvent.change(add.getByLabelText("Server URL"), { target: { value: "http://archive:7878" } });
  fireEvent.change(add.getByLabelText("API key"), { target: { value: "arr-key" } });
  fireEvent.click(add.getByRole("button", { name: "Save" }));
  expect(await screen.findByRole("region", { name: "Movies archive" })).toBeVisible();
  expect(home.getByLabelText("Name")).toBeVisible();
  for (const name of ["Movies archive", "Home server"]) {
    const row = within(screen.getByRole("region", { name }));
    expect(screen.queryByRole("dialog")).toBeNull();
    expect(row.getByLabelText("Name")).toHaveValue(name);
    fireEvent.click(row.getByRole("button", { name: "Remove connection" }));
    fireEvent.click(row.getByRole("button", { name: "Remove connection" }));
    await waitFor(() => expect(screen.queryByRole("region", { name })).toBeNull());
  }
  const setup = await screen.findByRole("button", { name: "Set up Radarr" });
  expect(screen.queryByRole("tab", { name: "Radarr" })).toBeNull();
  fireEvent.click(setup);
  expect(await screen.findByRole("dialog", { name: "Set up Radarr" })).toBeVisible();
  expect(
    calls(fake, "POST", "/arr-integrations/").filter((call) => call.path.endsWith("/remove")),
  ).toHaveLength(2);
});

it("opens a catalogue plugin and PosterFlow as integration tabs", async () => {
  renderApp("/services");
  for (const name of ["Open Library", "PosterFlow"]) {
    fireEvent.click(await screen.findByRole("link", { name: `Manage ${name}` }));
    expect(await screen.findByRole("heading", { name })).toBeVisible();
    expect(screen.getByRole("tab", { name })).toHaveAttribute("aria-selected", "true");
    expect(screen.queryByRole("dialog")).toBeNull();
    fireEvent.click(screen.getAllByRole("tab", { name: "Overview" })[0]!);
  }
});

it("defaults a new Arr connection to read only and saves only the editable settings", async () => {
  const { fake } = renderApp("/services");
  fireEvent.click(await screen.findByRole("link", { name: "Manage Radarr" }));
  fireEvent.click(await screen.findByRole("button", { name: "Add Radarr" }));
  const add = within(screen.getByRole("region", { name: "Add Radarr" }));
  expect(add.getByRole("button", { name: "Connection mode" })).toHaveTextContent("Read only");
  expect(add.queryByLabelText("Ether URL for live updates")).toBeNull();
  expect(add.getByLabelText("Path in Radarr")).not.toBeVisible();
  fireEvent.change(add.getByLabelText("Name"), { target: { value: "Read-only library" } });
  fireEvent.change(add.getByLabelText("Server URL"), { target: { value: "http://archive:7878" } });
  fireEvent.change(add.getByLabelText("API key"), { target: { value: "arr-key" } });
  fireEvent.click(add.getByRole("button", { name: "Save" }));
  const row = within(await screen.findByRole("region", { name: "Read-only library" }));
  fireEvent.click(row.getByRole("button", { name: "Connection mode" }));
  fireEvent.click(await screen.findByRole("option", { name: "Full integration" }));
  fireEvent.click(row.getByText("Advanced", { selector: "summary" }));
  fireEvent.change(row.getByLabelText("Ether URL for live updates"), {
    target: { value: "http://ether:32400" },
  });
  fireEvent.click(row.getByRole("button", { name: "Load options" }));
  await waitFor(() => expect(row.getByRole("button", { name: "Quality profile" })).toBeEnabled());
  fireEvent.click(row.getByRole("button", { name: "Save" }));
  await waitFor(() => expect(calls(fake, "PUT", "/arr-integrations/")).toHaveLength(1));
  const payload = calls(fake, "PUT", "/arr-integrations/")[0]?.body;
  expect(payload).toMatchObject({ mode: "full", webhookBaseUrl: "http://ether:32400" });
  expect(payload).not.toHaveProperty("live");
  expect(payload).not.toHaveProperty("readOnly");
});

it("defaults Ether downloads on in full mode and saves the switch off", async () => {
  const { fake } = renderApp("/services/radarr");
  const toggle = await screen.findByRole("switch", { name: "Ether handles downloads" });
  expect(toggle).toBeChecked();
  expect(screen.getByText("Download client registered", { exact: false })).toBeVisible();
  fireEvent.click(toggle);
  expect(toggle).not.toBeChecked();
  expect(screen.queryByLabelText("Completed folder in Ether")).toBeNull();
  fireEvent.click(screen.getByRole("button", { name: "Save" }));
  await waitFor(() =>
    expect(calls(fake, "PUT", "/arr-integrations/demo-radarr").at(-1)?.body).toMatchObject({
      mode: "full",
      handleDownloads: false,
    }),
  );
});

it("locks Ether downloads on a connection provisioned by the environment", async () => {
  renderApp("/services/sonarr", {}, (fake) => {
    const fetch = fake.fetch;
    fake.fetch = (input, init) =>
      String(input).endsWith("/arr-integrations") && (!init?.method || init.method === "GET")
        ? Promise.resolve(
            Response.json([
              {
                id: "locked",
                kind: "sonarr",
                name: "Provisioned TV",
                url: "http://sonarr:8989",
                apiKey: "••••",
                mode: "full",
                readOnly: true,
                managedBy: "ETHER_ARR_INTEGRATIONS",
              },
            ]),
          )
        : fetch(input, init);
  });
  const toggle = await screen.findByRole("switch", { name: "Ether handles downloads" });
  expect(toggle).toBeChecked();
  expect(toggle).toBeDisabled();
  expect(screen.getByText("Set by the ETHER_ARR_INTEGRATIONS environment variable.")).toBeVisible();
});

it("opens the linked connection inline with its detected address and folder", async () => {
  renderApp("/services/overview?arr=demo-radarr");
  expect(await screen.findByText("Ether address http://ether.example:32400")).toBeVisible();
  expect(
    screen.getByText("Radarr sees this folder as /downloads/ether", { exact: false }),
  ).toBeVisible();
  expect(screen.queryByLabelText("Ether address for the download client")).toBeNull();
  expect(screen.getByLabelText("Path in Radarr")).not.toBeVisible();
  expect(screen.getByText("Ether URL for live updates", { exact: false })).not.toBeVisible();
  fireEvent.click(
    screen.getByRole("button", {
      name: "Change",
      description: "Ether address http://ether.example:32400",
    }),
  );
  expect(screen.getByLabelText("Ether address for the download client")).toHaveValue("");
  expect(screen.getByLabelText("Completed folder in Ether")).not.toBeVisible();
  fireEvent.click(screen.getByText("Advanced", { selector: "summary" }));
  expect(screen.getByLabelText("Completed folder in Ether")).toBeVisible();
  expect(screen.getByLabelText("Path in Radarr")).toBeVisible();
  fireEvent.click(
    screen.getByRole("button", {
      name: "Change",
      description: "Radarr sees this folder as /downloads/ether",
    }),
  );
  expect(screen.getByLabelText("Completed folder as Radarr sees it")).toBeVisible();
});

it("shows folder guidance and mappings when Sonarr cannot see the mount", async () => {
  renderApp("/services/sonarr");
  expect(
    await screen.findByText(
      "Share Ether’s completed folder with Sonarr, then enter the folder path it sees.",
    ),
  ).toBeVisible();
  expect(screen.getByLabelText("Completed folder as Sonarr sees it")).toBeVisible();
  expect(screen.getByLabelText("Path in Sonarr")).toBeVisible();
  expect(screen.getByLabelText("Mount path in Ether")).toBeVisible();
  expect(screen.getByText("Ether URL for live updates", { exact: false })).toBeVisible();
  expect(screen.getByLabelText("Completed folder in Ether")).not.toBeVisible();
});

it("defaults RemuxDB off, toggles on from its card, edits Base URL under Advanced, and respects locks", async () => {
  const { fake } = renderApp("/services/overview");
  const toggle = await screen.findByRole("switch", { name: "RemuxDB enabled" });
  await waitFor(() => expect(toggle).toBeEnabled());
  expect(toggle).not.toBeChecked();
  expect(
    screen.queryByText(/Fills in real video, audio and subtitle tracks before Play/),
  ).toBeNull();

  fireEvent.click(toggle);
  await waitFor(() => expect(fake.state.config.remuxdb?.enabled).toBe(true));
  expect(calls(fake, "PUT", "/config/remuxdb").at(-1)?.body).toEqual({ enabled: true });

  fireEvent.click(await screen.findByRole("link", { name: "Manage RemuxDB" }));
  expect(await screen.findByRole("tab", { name: "RemuxDB" })).toHaveAttribute(
    "aria-selected",
    "true",
  );
  expect(screen.queryByLabelText("Base URL")).toBeNull();
  fireEvent.click(screen.getByRole("button", { name: "Advanced" }));
  fireEvent.change(screen.getByLabelText("Base URL"), {
    target: { value: "https://remux.example" },
  });
  fireEvent.click(screen.getByRole("button", { name: "Save changes" }));
  await waitFor(() => expect(fake.state.config.remuxdb?.baseUrl).toBe("https://remux.example"));

  cleanup();
  renderApp("/services/overview", {}, (f) => {
    f.state.config.remuxdb = { enabled: false, baseUrl: "" };
    f.state.boot.locked = ["remuxdb.enabled"];
  });
  const lockedToggle = await screen.findByRole("switch", { name: "RemuxDB enabled" });
  expect(lockedToggle).toBeDisabled();
  expect(screen.getByText("Fixed by operator policy")).toBeVisible();
});

it("merges a multi-kind catalog integration into one card and shows padded Catalogue rows with per-kind counts on Manage", async () => {
  renderApp("/services/overview");
  const catalogues = await screen.findByRole("region", { name: "Catalogues" });
  const cards = await within(catalogues).findAllByRole("listitem", { name: "Audiobookshelf" });
  expect(cards).toHaveLength(1);
  expect(within(cards[0]!).getByText("180 titles")).toBeVisible();
  expect(screen.getAllByRole("tab", { name: "Audiobookshelf" })).toHaveLength(1);

  fireEvent.click(within(cards[0]!).getByRole("link", { name: "Manage Audiobookshelf" }));
  expect(await screen.findByRole("heading", { name: "Audiobookshelf" })).toBeVisible();

  const catalogueHeading = screen.getByRole("heading", { name: "Catalogue" });
  const section = catalogueHeading.closest("section")!;
  expect(section.firstElementChild).toHaveTextContent("Catalogue");

  const rowsParent = section.children[1]!;
  const rows = Array.from(rowsParent.children);
  expect(rows).toHaveLength(3);
  for (const row of rows) {
    expect(row.className).toContain("px-5");
  }
  expect(within(section).getByText("Titles")).toBeVisible();
  expect(within(section).getByText("Audiobooks: 142 · Podcasts: 38")).toBeVisible();
  expect(within(section).getByText("180")).toBeVisible();
  expect(within(section).getByText("Last synced")).toBeVisible();
  expect(within(section).getByText("Library")).toBeVisible();
  expect(within(section).getByRole("link", { name: "Books" })).toHaveAttribute(
    "href",
    "/libraries/3",
  );
});

it("folds uncovered media kinds into a single-catalog-integration plugin card while keeping standalone catalogue plugins separate", async () => {
  renderApp("/services/overview", {}, (fake) => {
    const origFetch = fake.fetch;
    fake.fetch = (input, init) => {
      const url = new URL(String(input), "http://localhost");
      if (
        url.pathname.endsWith("/libraries/catalogue-sources") &&
        (!init?.method || init.method === "GET")
      ) {
        return Promise.resolve(
          Response.json({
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
                id: "plugin:fizzwhirl:movies:cloud",
                name: "FizzWhirl Cloud",
                owner: "FizzWhirl",
                group: "plugin",
                pluginId: "fizzwhirl",
                kindKey: "movies",
                kindLabel: "Movies",
                mediaTypes: ["movies"],
                health: "ok",
                enabled: true,
                itemCount: 40,
                libraries: [{ id: 11, name: "Fizz Movies" }],
                service: {
                  key: "cloud",
                  role: "catalog",
                  description: "Stream movies and shorts from FizzWhirl.",
                  configured: true,
                  lastSync: new Date(Date.now() - 600_000).toISOString(),
                },
              },
              {
                id: "plugin:fizzwhirl:shorts",
                name: "Shorts",
                owner: "FizzWhirl",
                group: "plugin",
                pluginId: "fizzwhirl",
                kindKey: "shorts",
                kindLabel: "Shorts",
                mediaTypes: ["shorts"],
                health: "ok",
                enabled: true,
                itemCount: 12,
                libraries: [{ id: 12, name: "Fizz Shorts" }],
              },
              {
                id: "plugin:demo:book",
                name: "Books",
                owner: "Open Library",
                group: "plugin",
                pluginId: "demo",
                kindKey: "book",
                mediaTypes: ["book"],
                health: "ok",
                enabled: true,
                libraries: [{ id: 3, name: "Books" }],
              },
            ],
          }),
        );
      }
      return origFetch(input, init);
    };
  });

  const catalogues = await screen.findByRole("region", { name: "Catalogues" });
  const cloudCard = await within(catalogues).findByRole("listitem", { name: "FizzWhirl Cloud" });
  expect(within(cloudCard).getByText("52 titles")).toBeVisible();
  expect(within(catalogues).queryByRole("listitem", { name: "FizzWhirl" })).toBeNull();
  expect(within(catalogues).getByRole("listitem", { name: "Open Library" })).toBeVisible();

  fireEvent.click(within(cloudCard).getByRole("link", { name: "Manage FizzWhirl Cloud" }));
  expect(await screen.findByRole("heading", { name: "FizzWhirl Cloud" })).toBeVisible();
  expect(screen.getByText("Stream movies and shorts from FizzWhirl.")).toBeVisible();
  const section = screen.getByRole("heading", { name: "Catalogue" }).closest("section")!;
  expect(within(section).getByText("Movies: 40 · Shorts: 12")).toBeVisible();
  expect(within(section).getByText("Libraries")).toBeVisible();
  expect(within(section).getByRole("link", { name: "Fizz Movies" })).toBeVisible();
  expect(within(section).getByRole("link", { name: "Fizz Shorts" })).toBeVisible();
});

it.each(["Napisy24", "NapiProjekt"])(
  "enables %s directly from its off-by-default card",
  async (name) => {
    const { fake } = renderApp("/services/overview");
    const card = await screen.findByRole("article", { name });
    const toggle = within(card).getByRole("switch", { name: `${name} enabled` });
    expect(within(card).getByText("Off")).toBeVisible();
    expect(toggle).not.toBeChecked();
    expect(within(card).getByText("Polish subtitles. No account needed.")).toBeVisible();
    expect(within(card).queryByRole("button", { name: `Set up ${name}` })).toBeNull();

    await waitFor(() => expect(toggle).toBeEnabled());
    fireEvent.click(toggle);
    await waitFor(() => expect(toggle).toBeChecked());
    expect(within(card).getByText("On")).toBeVisible();
    expect(screen.queryByRole("dialog")).toBeNull();
    expect(calls(fake, "PUT", `/config/${name.toLowerCase()}`).map(({ body }) => body)).toEqual([
      { enabled: true },
    ]);
    expect(calls(fake, "POST", `/test/${name.toLowerCase()}`)).toHaveLength(0);
  },
);

it.each(["Napisy24", "NapiProjekt"])("tests %s with no account fields", async (name) => {
  renderApp(`/services/${name.toLowerCase()}`, {}, (f) => {
    f.state.config.napisy24 = { enabled: true };
    f.state.config.napiprojekt = { enabled: true };
  });
  const test = await screen.findByRole("button", { name: `Test ${name}` });
  expect(screen.queryByText(/Username|Password|API key/)).not.toBeInTheDocument();
  fireEvent.click(test);
  expect((await screen.findAllByText(/Connected/)).length).toBeGreaterThan(0);
});

it("tests and stores the Fanart.tv key and lists it as a poster source", async () => {
  const { fake } = renderApp("/services/overview");
  const toggle = await screen.findByRole("switch", { name: "Fanart.tv enabled" });
  expect(toggle).not.toBeChecked();
  fireEvent.click(toggle);
  const dialog = await screen.findByRole("dialog", { name: "Set up Fanart.tv" });
  fireEvent.change(within(dialog).getByLabelText("API key"), {
    target: { value: "fixture-personal-key" },
  });
  fireEvent.click(within(dialog).getByRole("button", { name: "Test" }));
  await waitFor(() => expect(calls(fake, "POST", "/test/fanart")).toHaveLength(1));
  fireEvent.click(within(dialog).getByRole("button", { name: "Save and enable" }));
  const manage = await screen.findByRole("link", { name: "Manage Fanart.tv" });
  expect(toggle).toBeChecked();
  expect(fake.state.config.catalog.fanartKey).toBe("••••");
  const res = await fake.fetch("/ether/api/discovery/overlays/poster-sources");
  const { sources, order } = await res.json();
  expect(sources).toContainEqual(expect.objectContaining({ id: "fanart", configured: true }));
  expect(order).not.toContain("fanart");
  fireEvent.click(manage);
  expect(await screen.findByRole("heading", { name: "Fanart.tv" })).toBeVisible();
  expect(screen.getByText(/^Artwork provided by/)).toBeVisible();
});
