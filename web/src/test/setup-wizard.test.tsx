import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { systemMessageKey, type MessageCatalog } from "@braedonsaunders/appkit-i18n";
import { MemoryRouter } from "react-router-dom";
import { afterEach, describe, expect, it, vi } from "vitest";
import { loadLocale } from "../i18n";
import fr from "../i18n/locales/fr.json";
import { createFakeServer } from "../mock/server";
import Setup, {
  SETUP_STEP_KEY,
  canAdvance,
  connectDevicePath,
  mergeFrontendSelection,
  savedDraft,
  wizardSteps,
} from "../pages/Setup";
import { databaseStepReady } from "../pages/setup/DatabaseStep";
import { blankPostgresConnection } from "../components/PostgresConnectionForm";
import type { DiskInfo, Indexer, UsenetProvider } from "../lib/types";
import { api } from "../lib/api";
import { calls, renderApp } from "./harness";

const french = (source: string) => {
  const entry = (fr as MessageCatalog)[systemMessageKey(source)];
  return typeof entry === "string" ? entry : source;
};

it("opens the enabled app's connect panel", () => {
  expect(connectDevicePath({ jellyfin: { enabled: true } })).toBe("/apps/jellyfin?connect=1");
  expect(connectDevicePath({ plex: { enabled: true }, jellyfin: { enabled: true } })).toBe(
    "/apps/jellyfin?connect=1",
  );
  expect(connectDevicePath({ plex: { enabled: true } })).toBe("/apps/plex?connect=1");
  expect(connectDevicePath({ stremio: { enabled: true } })).toBe("/me");
  expect(connectDevicePath({})).toBe("/apps");
});

afterEach(async () => {
  localStorage.removeItem("ether.locale");
  await loadLocale("en");
});

const provider: UsenetProvider = {
  id: "p1",
  name: "Main",
  host: "news.example.com",
  port: 563,
  tls: true,
  username: "u",
  password: "pw",
  connections: 20,
  priority: 0,
  backfill: false,
  enabled: true,
};
const indexer: Indexer = {
  id: "i1",
  name: "Idx",
  url: "https://idx.example.com",
  apiKey: "k",
  dailyLimit: 0,
  dailyGrabs: 0,
  priority: 0,
  enabled: true,
  movieCategories: null,
  tvCategories: null,
};

const canAdvanceBase = {
  accountReady: true,
  providers: [],
  indexers: [],
  providerTests: {},
  indexerTests: {},
  skipped: {},
};

describe("canAdvance gating", () => {
  const base = {
    accountReady: false,
    providers: [provider],
    indexers: [indexer],
    providerTests: {},
    indexerTests: {},
    skipped: {},
  };
  it("blocks the account step until sign-in or a local owner is ready", () => {
    expect(canAdvance("account", base)).toBe(false);
    expect(canAdvance("account", { ...base, accountReady: true })).toBe(true);
  });
  it("blocks providers until every enabled provider passes its test", () => {
    expect(canAdvance("sources", base)).toBe(false);
    expect(canAdvance("sources", { ...base, providerTests: { p1: { status: "fail" } } })).toBe(
      false,
    );
    expect(canAdvance("sources", { ...base, providerTests: { p1: { status: "ok" } } })).toBe(true);
    expect(canAdvance("sources", { ...base, providers: [{ ...provider, enabled: false }] })).toBe(
      false,
    );
    expect(
      canAdvance("sources", {
        ...base,
        providers: [{ ...provider, host: "" }],
        providerTests: { p1: { status: "ok" } },
      }),
    ).toBe(false);
  });
  it("blocks indexers until tested; the skip escape hatch always passes", () => {
    expect(canAdvance("indexers", base)).toBe(false);
    expect(canAdvance("indexers", { ...base, indexerTests: { i1: { status: "ok" } } })).toBe(true);
    expect(canAdvance("indexers", { ...base, savedIndexers: { i1: indexer.url } })).toBe(true);
    expect(
      canAdvance("indexers", {
        ...base,
        indexers: [{ ...indexer, url: "https://other.example" }],
        savedIndexers: { i1: indexer.url },
      }),
    ).toBe(false);
    expect(canAdvance("account", { ...base, skipped: { account: true } })).toBe(false);
    expect(canAdvance("sources", { ...base, skipped: { sources: true } })).toBe(true);
  });
  it("accepts debrid instead of Usenet, but every enabled source must be tested", () => {
    const rd = {
      id: "d1",
      name: "",
      kind: "realdebrid" as const,
      apiKey: "tok",
      priority: 0,
      enabled: true,
    };
    const none = { ...base, providers: [], debrid: [] };
    expect(canAdvance("sources", none)).toBe(false);
    expect(canAdvance("sources", { ...none, debrid: [rd] })).toBe(false);
    expect(
      canAdvance("sources", { ...none, debrid: [rd], debridTests: { d1: { status: "ok" } } }),
    ).toBe(true);
    // With both kinds, an untested Usenet provider still blocks.
    expect(
      canAdvance("sources", { ...base, debrid: [rd], debridTests: { d1: { status: "ok" } } }),
    ).toBe(false);
    expect(canAdvance("sources", { ...none, debrid: [{ ...rd, enabled: false }] })).toBe(false);
  });
  it("enables Finish setup when a metadata source is ready", () => {
    expect(canAdvance("catalog", { ...base, metadataReady: false })).toBe(false);
    expect(canAdvance("catalog", { ...base, metadataReady: true })).toBe(true);
    expect(
      canAdvance("catalog", { ...base, metadataReady: false, skipped: { catalog: true } }),
    ).toBe(false);
  });
  it("app choice and cache never block", () => {
    expect(canAdvance("apps", base)).toBe(true);
    expect(canAdvance("cache", base)).toBe(true);
  });
});

describe("savedDraft", () => {
  it("drops rows that were added but never filled in, keeping started ones", () => {
    const cfg = createFakeServer().state.config;
    const blankProvider = { ...provider, id: "p2", name: "", host: "", username: "", password: "" };
    const started = {
      ...provider,
      id: "p3",
      name: "",
      host: "news2.example.com",
      username: "",
      password: "",
    };
    const blankIndexer = { ...indexer, id: "i2", name: "", url: "", apiKey: "" };
    const draft = savedDraft({
      ...cfg,
      usenet: { providers: [blankProvider, provider, started] },
      indexers: [indexer, blankIndexer],
      debrid: cfg.debrid && {
        ...cfg.debrid,
        providers: [
          { id: "d1", name: "", kind: "realdebrid", apiKey: " ", priority: 0, enabled: true },
        ],
      },
    });
    expect(draft.usenet.providers?.map((p) => p.id)).toEqual(["p1", "p3"]);
    expect(draft.indexers?.map((ix) => ix.id)).toEqual(["i1"]);
    if (cfg.debrid) expect(draft.debrid?.providers).toEqual([]);
  });
});

function renderWizard(
  configure?: (fake: ReturnType<typeof createFakeServer>) => void,
  options?: Parameters<typeof createFakeServer>[0],
) {
  sessionStorage.removeItem(SETUP_STEP_KEY);
  sessionStorage.removeItem("ether.setup.skipped");
  sessionStorage.removeItem("ether.setup.deferred");
  localStorage.removeItem("ether.locale");
  const fake = createFakeServer(options);
  fake.state.streamDefaults = {
    audioLanguages: [],
    subtitleLanguages: [],
    preferOriginal: false,
    subtitleMode: "off",
    subtitleStyle: "normal",
    loudness: false,
    nightMode: false,
    dialogueBoost: false,
    plexBoostDialog: "dialogue",
  };
  fake.state.config.setupComplete = false;
  fake.state.config.plex.ownerUsername = "alice";
  // A fresh install has no debrid accounts (the shared fixture has two).
  if (fake.state.config.debrid) fake.state.config.debrid.providers = [];
  configure?.(fake);
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      if (init?.method === "PUT" && String(input).endsWith("/config")) {
        const config = JSON.parse(String(init.body));
        const fields = [
          ...(config.usenet.providers ?? []).flatMap((p: UsenetProvider, i: number) =>
            p.host.trim() ? [] : [{ field: `usenet.providers[${i}].host`, message: "is required" }],
          ),
          ...(config.indexers ?? []).flatMap((ix: Indexer, i: number) =>
            ix.url.trim() ? [] : [{ field: `indexers[${i}].url`, message: "is required" }],
          ),
        ];
        if (fields.length)
          return new Response(
            JSON.stringify({
              error: { code: "validation", message: "configuration is invalid", fields },
            }),
            { status: 400, headers: { "Content-Type": "application/json" } },
          );
      }
      return fake.fetch(input, init);
    }),
  );
  render(
    <MemoryRouter>
      <Setup />
    </MemoryRouter>,
  );
  return fake;
}

async function continueLanguage() {
  expect(await screen.findByRole("heading", { name: "Choose a language" })).toBeInTheDocument();
  fireEvent.click(screen.getByRole("button", { name: "Save and continue" }));
}

/** The database step after the account: keep the built-in database. */
async function continueDatabase() {
  expect(
    await screen.findByRole("heading", { name: "Where should Ether keep its data?" }),
  ).toBeInTheDocument();
  expect(screen.getByRole("button", { name: /Built-in \(recommended\)/ })).toHaveAttribute(
    "aria-pressed",
    "true",
  );
  fireEvent.click(screen.getByRole("button", { name: "Save and continue" }));
}

async function selectPlex() {
  await continueLanguage();
  expect(
    await screen.findByRole("heading", { name: "Where will your household watch?" }),
  ).toBeInTheDocument();
  const plex = screen.getByRole("switch", { name: "Plex enabled" }) as HTMLInputElement;
  if (!plex.checked) fireEvent.click(plex);
  fireEvent.click(screen.getByRole("button", { name: "Save and continue" }));
}

describe("setup wizard", () => {
  it.each([false, true])("ignores an older disk response (failure=%s)", async (failOld) => {
    const pending: { resolve: (d: DiskInfo) => void; reject: (e: Error) => void }[] = [];
    vi.spyOn(api, "disk").mockImplementation(
      () =>
        new Promise((resolve, reject) => {
          pending.push({ resolve, reject });
        }),
    );
    const fake = renderWizard();
    await selectPlex();
    await screen.findByText(/Signed in as alice/);
    fireEvent.click(screen.getByRole("button", { name: "Save and continue" }));
    await continueDatabase();
    for (const heading of ["Usenet providers", "Indexers and addons"]) {
      await screen.findByRole("heading", { name: heading });
      fireEvent.click(screen.getByLabelText(/Skip the connection test/));
      fireEvent.click(screen.getByRole("button", { name: "Save and continue" }));
    }
    await screen.findByRole("heading", { name: "Cache folder and disk budget" });
    expect(screen.getByText(/Using your \/cache folder/)).toBeInTheDocument();
    await waitFor(() => expect(pending).toHaveLength(1));
    fireEvent.change(screen.getByDisplayValue(fake.state.config.cache.dir), {
      target: { value: "/new-cache" },
    });
    await waitFor(() => expect(pending).toHaveLength(2));
    await act(async () => {
      pending[1]!.resolve({
        path: "/new-cache",
        probedPath: "/new-cache",
        usedBytes: 0,
        cacheBudgetBytes: 0,
        freeBytes: 20 * 1024 ** 3,
        totalBytes: 40 * 1024 ** 3,
      });
    });
    const current = screen.getByText(/free of.*on this disk/).textContent;
    await act(async () => {
      if (failOld) pending[0]!.reject(new Error("old disk unavailable"));
      else
        pending[0]!.resolve({
          path: "/old-cache",
          probedPath: "/old-cache",
          usedBytes: 0,
          cacheBudgetBytes: 0,
          freeBytes: 2 * 1024 ** 3,
          totalBytes: 4 * 1024 ** 3,
        });
    });
    expect(screen.getByText(/free of.*on this disk/).textContent).toBe(current);
  });

  it("does not open sign-in or start polling after an abandoned PIN request", async () => {
    renderWizard((f) => {
      f.state.config.plex.token = "";
      f.state.config.plex.claimed = false;
      f.state.config.plex.ownerUsername = "";
    });
    await selectPlex();
    await screen.findByRole("button", { name: "Sign in to plex.tv" });
    vi.useFakeTimers();
    const open = vi.spyOn(window, "open").mockReturnValue(null);
    let finish!: (v: { id: string; code: string; authUrl: string }) => void;
    vi.spyOn(api, "pinStart").mockImplementation(
      () =>
        new Promise((resolve) => {
          finish = resolve;
        }),
    );
    const poll = vi.spyOn(api, "pinPoll");
    fireEvent.click(screen.getByRole("button", { name: "Sign in to plex.tv" }));
    cleanup();
    await act(async () => {
      finish({ id: "late-pin", code: "ABCD", authUrl: "https://example.test/auth" });
      await vi.advanceTimersByTimeAsync(4000);
    });
    expect(open).not.toHaveBeenCalled();
    expect(poll).not.toHaveBeenCalled();
  });

  it("does not claim after a pending PIN poll completes following unmount", async () => {
    renderWizard((f) => {
      f.state.config.plex.token = "";
      f.state.config.plex.claimed = false;
      f.state.config.plex.ownerUsername = "";
    });
    await selectPlex();
    await screen.findByRole("button", { name: "Sign in to plex.tv" });
    vi.useFakeTimers();
    vi.spyOn(window, "open").mockReturnValue(null);
    vi.spyOn(api, "pinStart").mockResolvedValue({
      id: "late-pin",
      code: "ABCD",
      authUrl: "https://example.test/auth",
    });
    let finish!: (v: { done: boolean }) => void;
    const poll = vi.spyOn(api, "pinPoll").mockImplementation(
      () =>
        new Promise((resolve) => {
          finish = resolve;
        }),
    );
    const claim = vi.spyOn(api, "claim").mockResolvedValue({ ok: true });
    fireEvent.click(screen.getByRole("button", { name: "Sign in to plex.tv" }));
    await act(async () => {
      await vi.advanceTimersByTimeAsync(4000);
    });
    expect(poll).toHaveBeenCalledOnce();
    cleanup();
    await act(async () => {
      finish({ done: true });
    });
    expect(claim).not.toHaveBeenCalled();
  });

  it("does not refresh configuration after an abandoned claim completes", async () => {
    renderWizard((f) => {
      f.state.config.plex.claimed = false;
    });
    await selectPlex();
    const button = await screen.findByRole("button", { name: "Claim server" });
    let finish!: (v: { ok: boolean }) => void;
    vi.spyOn(api, "claim").mockImplementation(
      () =>
        new Promise((resolve) => {
          finish = resolve;
        }),
    );
    const config = vi.spyOn(api, "getConfig");
    fireEvent.click(button);
    cleanup();
    await act(async () => {
      finish({ ok: true });
    });
    expect(config).not.toHaveBeenCalled();
  });

  it("keeps the required cache restart visible after finishing setup", async () => {
    const fake = renderWizard();
    await selectPlex();
    vi.spyOn(api, "setupComplete").mockResolvedValue({
      setupComplete: true,
      requiredComplete: true,
      steps: [],
      cacheRestartRequired: true,
    });
    await screen.findByText(/Signed in as alice/);
    fireEvent.click(screen.getByRole("button", { name: "Save and continue" }));
    await continueDatabase();
    for (const heading of ["Usenet providers", "Indexers and addons"]) {
      await screen.findByRole("heading", { name: heading });
      fireEvent.click(screen.getByLabelText(/Skip the connection test/));
      fireEvent.click(screen.getByRole("button", { name: "Save and continue" }));
    }
    await screen.findByRole("heading", { name: "Cache folder and disk budget" });
    fireEvent.change(screen.getByDisplayValue(fake.state.config.cache.dir), {
      target: { value: "/cache" },
    });
    fireEvent.click(screen.getByRole("button", { name: "Save and continue" }));
    await screen.findByRole("button", { name: "Finish setup" });
    const finishNow = screen.getByRole("button", { name: "Finish setup" });
    fireEvent.click(finishNow);
    expect(
      await screen.findByRole("heading", { name: "Restart Ether to use your cache folder" }),
    ).toBeInTheDocument();
    expect(screen.getByText("/cache")).toBeInTheDocument();
    // The restart is one click away, not a manual Docker or service step.
    expect(screen.getByRole("button", { name: "Restart Ether" })).toBeInTheDocument();
    expect(fake.state.config.cache.dir).toBe("/cache");
  });

  it("saves a fresh Plex step and a provider without submitting blank future sources", async () => {
    const fake = renderWizard((f) => {
      f.state.config.usenet.providers = [];
      f.state.config.indexers = [];
    });
    await selectPlex();
    await screen.findByText(/Signed in as alice/);
    fireEvent.click(screen.getByRole("button", { name: "Save and continue" }));
    await continueDatabase();
    await screen.findByRole("heading", { name: "Where Ether streams from" });
    expect(calls(fake, "PUT", "/config")[0]?.body).toMatchObject({
      usenet: { providers: [] },
      indexers: [],
    });
    fireEvent.click(screen.getByRole("button", { name: /Usenet provider/ }));
    fireEvent.change(screen.getByPlaceholderText("news.example.com"), {
      target: { value: provider.host },
    });
    fireEvent.click(screen.getByRole("button", { name: /^Test$/ }));
    await waitFor(() =>
      expect(screen.getByRole("button", { name: "Save and continue" })).toBeEnabled(),
    );
    fireEvent.click(screen.getByRole("button", { name: "Save and continue" }));
    await screen.findByRole("heading", { name: "Indexers and addons" });
    expect(fake.state.config.usenet.providers?.[0]?.host).toBe(provider.host);
    expect(fake.state.config.indexers).toEqual([]);
  });

  it("sets up a debrid-only server with a Stremio addon, without Usenet", async () => {
    const fake = renderWizard((f) => {
      f.state.config.usenet.providers = [];
      f.state.config.indexers = [];
    });
    await selectPlex();
    await screen.findByText(/Signed in as alice/);
    fireEvent.click(screen.getByRole("button", { name: "Save and continue" }));
    await continueDatabase();
    await screen.findByRole("heading", { name: "Where Ether streams from" });
    expect(screen.queryByText(/ships none/)).toBeNull();
    expect(screen.queryByRole("link", { name: "What it costs and how to get a key" })).toBeNull();
    expect(screen.queryByLabelText("API token")).not.toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: /Debrid service/ }));
    expect(screen.getByLabelText("API token")).toBeInTheDocument();
    expect(screen.getByRole("link", { name: "Find your Real-Debrid API token" })).toHaveAttribute(
      "href",
      "https://real-debrid.com/apitoken",
    );
    const service = screen.getByRole("button", { name: "Debrid service" });
    const cachedPlaybackOnly = "Plays cached torrents only. Uncached downloads are unavailable.";
    for (const provider of ["EasyDebrid", "Debrider", "Real-Debrid"]) {
      fireEvent.click(service);
      fireEvent.click(await screen.findByRole("option", { name: provider }));
      if (provider === "Real-Debrid") {
        expect(screen.queryByText(cachedPlaybackOnly)).toBeNull();
      } else {
        expect(screen.getByText(cachedPlaybackOnly)).toBeVisible();
      }
    }
    fireEvent.change(screen.getByLabelText("API token"), { target: { value: "rd-token" } });
    fireEvent.click(screen.getByRole("button", { name: /^Test$/ }));
    await waitFor(() =>
      expect(screen.getByRole("button", { name: "Save and continue" })).toBeEnabled(),
    );
    fireEvent.click(screen.getByRole("button", { name: "Save and continue" }));
    await screen.findByRole("heading", { name: "Indexers and addons" });
    expect(fake.state.config.debrid?.providers).toMatchObject([
      { kind: "realdebrid", enabled: true },
    ]);
    expect(fake.state.config.usenet.providers).toEqual([]);

    // A debrid-only server starts its first indexer as a Stremio addon.
    fireEvent.click(screen.getByRole("button", { name: "Add indexer" }));
    expect(screen.queryByLabelText("API key")).not.toBeInTheDocument();
    fireEvent.change(screen.getByPlaceholderText("https://addon.example/manifest.json"), {
      target: { value: " stremio://addon.example/manifest.json " },
    });
    fireEvent.click(screen.getByRole("button", { name: /^Test$/ }));
    await waitFor(() => expect(calls(fake, "POST", "/test/indexer")).toHaveLength(1));
    expect(calls(fake, "POST", "/test/indexer")[0]?.body).toMatchObject({
      kind: "stremio",
      protocol: "torrent",
      url: "https://addon.example/manifest.json",
    });
    await waitFor(() =>
      expect(screen.getByRole("button", { name: "Save and continue" })).toBeEnabled(),
    );
    fireEvent.click(screen.getByRole("button", { name: "Save and continue" }));
    await screen.findByRole("heading", { name: "Cache folder and disk budget" });
    expect(fake.state.config.indexers).toMatchObject([
      { kind: "stremio", protocol: "torrent", url: "https://addon.example/manifest.json" },
    ]);
  });

  it("can explicitly skip unused sources without creating invalid rows", async () => {
    const fake = renderWizard((f) => {
      f.state.config.usenet.providers = [];
      f.state.config.indexers = [];
    });
    await selectPlex();
    await screen.findByText(/Signed in as alice/);
    fireEvent.click(screen.getByRole("button", { name: "Save and continue" }));
    await continueDatabase();
    await screen.findByRole("heading", { name: "Where Ether streams from" });
    fireEvent.click(screen.getByLabelText(/Skip the connection test/));
    expect(screen.getByRole("button", { name: "Save and continue" })).toBeDisabled();
    const skip = () => fireEvent.click(screen.getByRole("button", { name: "Skip this step" }));
    skip();
    await screen.findByRole("heading", { name: "Indexers and addons" });
    expect(fake.state.config.setupComplete).toBe(false);
    // Refresh and revisit Sources. Deferring it did not complete setup or skip Indexers.
    cleanup();
    render(
      <MemoryRouter>
        <Setup />
      </MemoryRouter>,
    );
    await screen.findByRole("heading", { name: "Indexers and addons" });
    expect(screen.getByRole("button", { name: "Sources. Skipped" })).toBeVisible();
    fireEvent.click(screen.getByRole("button", { name: "Back" }));
    await screen.findByRole("heading", { name: "Where Ether streams from" });
    skip();
    await screen.findByRole("heading", { name: "Indexers and addons" });
    skip();
    await screen.findByRole("heading", { name: "Cache folder and disk budget" });
    expect(calls(fake, "POST", "/setup/complete")).toHaveLength(0);
    expect(screen.getByRole("button", { name: "Indexers. Skipped" })).toBeVisible();
    fireEvent.click(screen.getByRole("button", { name: "Save and continue" }));
    await screen.findByRole("heading", { name: "Where should Ether get movie and TV details?" });
    fireEvent.click(screen.getByRole("button", { name: "Skip for now" }));
    await screen.findByRole("heading", { name: "Ready to finish setup" });
    expect(calls(fake, "POST", "/setup/complete")).toHaveLength(0);
    fireEvent.click(screen.getByRole("button", { name: "Finish setup" }));
    await waitFor(() => expect(fake.state.config.setupComplete).toBe(true));
    expect(calls(fake, "POST", "/setup/complete").map((c) => c.body)).toEqual([
      { skippedSteps: ["sources", "indexers"] },
    ]);
    expect(sessionStorage.getItem("ether.setup.deferred")).toBeNull();
    expect(fake.state.config.usenet.providers).toEqual([]);
    expect(fake.state.config.indexers).toEqual([]);
  });

  it.each(["provider", "indexer"] as const)(
    "keeps an incomplete %s visible when skipping its test",
    async (kind) => {
      renderWizard((f) => {
        f.state.config.usenet.providers = [];
        f.state.config.indexers = [];
      });
      await selectPlex();
      await screen.findByText(/Signed in as alice/);
      fireEvent.click(screen.getByRole("button", { name: "Save and continue" }));
      await continueDatabase();
      await screen.findByRole("heading", { name: "Where Ether streams from" });
      if (kind === "indexer") {
        const torrentio = () => screen.getByRole("button", { name: /Torrentio/ });
        fireEvent.click(torrentio());
        await waitFor(() => expect(torrentio()).toHaveAttribute("aria-pressed", "true"));
        expect(screen.getByText("finds releases; needs debrid to play")).toBeInTheDocument();
        expect(
          screen.getAllByText(
            "Lookups go to torrentio.strem.fun. Prefer your own? Use Torznab (Prowlarr, Jackett, Zilean).",
          ),
        ).toHaveLength(1);
        fireEvent.click(torrentio());
        expect(torrentio()).toHaveAttribute("aria-pressed", "false");
        fireEvent.click(torrentio());
        await waitFor(() => expect(torrentio()).toHaveAttribute("aria-pressed", "true"));
        fireEvent.click(screen.getByRole("button", { name: "Save and continue" }));
        await screen.findByRole("heading", { name: "Indexers and addons" });
        expect(
          screen.queryByText(
            "Lookups go to torrentio.strem.fun. Prefer your own? Use Torznab (Prowlarr, Jackett, Zilean).",
          ),
        ).not.toBeInTheDocument();
        fireEvent.change(screen.getByDisplayValue("https://torrentio.strem.fun/manifest.json"), {
          target: { value: "" },
        });
        fireEvent.click(screen.getByRole("button", { name: "Add indexer" }));
      } else {
        fireEvent.click(screen.getByRole("button", { name: /Usenet provider/ }));
      }
      fireEvent.change(screen.getAllByRole("textbox")[0]!, { target: { value: "Keep my draft" } });
      fireEvent.click(screen.getByLabelText(/Skip the connection test/));
      fireEvent.click(screen.getByRole("button", { name: "Save and continue" }));
      expect(await screen.findByText(/is required/)).toBeInTheDocument();
      expect(screen.getAllByRole("textbox")[0]!).toHaveValue("Keep my draft");
    },
  );

  it("clears the pending PIN and preserves newly claimed credentials on the next save", async () => {
    const fake = renderWizard((f) => {
      f.state.config.plex.token = "";
      f.state.config.plex.claimed = false;
      f.state.config.plex.ownerUsername = "";
    });
    await selectPlex();
    await screen.findByRole("button", { name: "Sign in to plex.tv" });
    vi.useFakeTimers();
    vi.spyOn(window, "open").mockReturnValue(null);
    vi.spyOn(api, "pinStart").mockResolvedValue({
      id: "pin",
      code: "ABCD",
      authUrl: "https://example.test/auth",
    });
    const poll = vi.spyOn(api, "pinPoll").mockImplementation(async () => {
      fake.state.config.plex.token = "••••";
      fake.state.config.plex.ownerUsername = "alice";
      return { done: true };
    });
    let finishClaim!: () => void;
    vi.spyOn(api, "claim").mockImplementation(
      () =>
        new Promise((resolve) => {
          finishClaim = () => {
            fake.state.config.plex.claimed = true;
            resolve({ ok: true });
          };
        }),
    );
    fireEvent.click(screen.getByRole("button", { name: "Sign in to plex.tv" }));
    await act(async () => {
      await vi.advanceTimersByTimeAsync(2000);
    });
    expect(screen.queryByText(/waiting for approval/)).not.toBeInTheDocument();
    expect(screen.getByRole("button", { name: /Save and continue|Saving/ })).toBeDisabled();
    await act(async () => {
      finishClaim();
    });
    expect(screen.getByRole("button", { name: "Save and continue" })).toBeEnabled();
    expect(screen.queryByRole("button", { name: "Claim server" })).not.toBeInTheDocument();
    await act(async () => {
      await vi.advanceTimersByTimeAsync(4000);
    });
    expect(poll).toHaveBeenCalledOnce();
    await act(async () => {
      fireEvent.click(screen.getByRole("button", { name: "Save and continue" }));
    });
    expect(calls(fake, "PUT", "/config").at(-1)?.body).toMatchObject({
      plex: { token: "••••", claimed: true, ownerUsername: "alice" },
    });
    expect(
      screen.getByRole("heading", { name: "Where should Ether keep its data?" }),
    ).toBeVisible();
    await act(async () => {
      fireEvent.click(screen.getByRole("button", { name: "Save and continue" }));
    });
    expect(screen.getByRole("heading", { name: "Usenet providers" })).toBeInTheDocument();
  });

  it.each(
    [false, true].flatMap((ownerConfigured) =>
      ["success", "claim failure", "refresh failure", "wrong owner"].map((outcome) => ({
        ownerConfigured,
        outcome,
      })),
    ),
  )(
    "reconnects a saved revoked Plex account: $outcome (local owner=$ownerConfigured)",
    async ({ outcome, ownerConfigured }) => {
      const fake = renderWizard((f) => {
        f.state.config.setupComplete = true;
        f.state.config.plex.claimed = true;
        f.state.config.plex.token = "revoked-token";
        f.state.boot.ownerConfigured = ownerConfigured;
      });
      await selectPlex();
      await screen.findByText(/Signed in as alice/);
      const before = structuredClone(fake.state.config);
      if (outcome === "refresh failure") {
        vi.spyOn(api, "getConfig").mockRejectedValueOnce(new Error("Config refresh unavailable"));
      }
      vi.useFakeTimers();
      vi.spyOn(window, "open").mockReturnValue(null);
      vi.spyOn(api, "pinStart").mockResolvedValue({
        id: "reconnect",
        code: "ABCD",
        authUrl: "https://example.test/auth",
      });
      const poll = vi.spyOn(api, "pinPoll").mockImplementation(async () => {
        if (outcome === "wrong owner") throw new Error("Sign in as the existing owner");
        fake.state.config.plex.token = "fresh-owner-token";
        return { done: true };
      });
      const claim = vi.spyOn(api, "claim").mockImplementation(async () => {
        if (outcome === "claim failure") throw new Error("Plex claim unavailable");
        fake.state.config.plex.token = "fresh-server-token";
        return { ok: true };
      });
      await act(async () => {
        fireEvent.click(screen.getByRole("button", { name: "Reconnect" }));
      });
      expect(screen.getByRole("button", { name: "Save and continue" })).toBeDisabled();
      expect(screen.queryByText(/Signed in as alice/)).not.toBeInTheDocument();
      await act(async () => {
        await vi.advanceTimersByTimeAsync(2000);
      });
      expect(screen.queryByText("Waiting for approval")).not.toBeInTheDocument();
      if (outcome === "wrong owner") {
        expect(screen.getByText("Sign in as the existing owner")).toBeInTheDocument();
        expect(claim).not.toHaveBeenCalled();
        expect(fake.state.config).toEqual(before);
        expect(screen.getByRole("button", { name: "Save and continue" })).toBeDisabled();
      } else if (outcome === "claim failure" || outcome === "refresh failure") {
        const failure =
          outcome === "claim failure" ? /Plex claim unavailable/ : /Config refresh unavailable/;
        expect(screen.getAllByText(failure).length).toBeGreaterThan(0);
        expect(screen.getByRole("button", { name: "Save and continue" })).toBeDisabled();
        claim.mockImplementation(async () => {
          fake.state.config.plex.token = "fresh-server-token";
          return { ok: true };
        });
        await act(async () => {
          fireEvent.click(screen.getByRole("button", { name: "Claim server" }));
        });
        expect(claim).toHaveBeenCalledTimes(2);
      }
      await act(async () => {
        await vi.advanceTimersByTimeAsync(4000);
      });
      expect(poll).toHaveBeenCalledOnce();
      expect(screen.getByRole("button", { name: "Reconnect" })).toBeEnabled();
      if (outcome !== "wrong owner") {
        expect(screen.getByRole("button", { name: "Save and continue" })).toBeEnabled();
        expect(fake.state.config).toEqual({
          ...before,
          plex: { ...before.plex, token: "fresh-server-token" },
        });
        await act(async () => {
          fireEvent.click(screen.getByRole("button", { name: "Save and continue" }));
        });
        expect(calls(fake, "PUT", "/config").at(-1)?.body).toMatchObject({
          ...before,
          plex: { ...before.plex, token: "fresh-server-token", claimed: true },
        });
      }
    },
  );

  it("keeps claim failures actionable and refreshes credentials after a retry", async () => {
    const fake = renderWizard((f) => {
      f.state.config.plex.claimed = false;
    });
    await selectPlex();
    const claim = vi
      .spyOn(api, "claim")
      .mockRejectedValueOnce(new Error("Plex unavailable"))
      .mockImplementationOnce(async () => {
        fake.state.config.plex.claimed = true;
        return { ok: true };
      });
    const retry = await screen.findByRole("button", { name: "Claim server" });
    fireEvent.click(retry);
    expect((await screen.findAllByText(/Plex unavailable/)).length).toBeGreaterThan(0);
    expect(screen.getByRole("button", { name: "Save and continue" })).toBeDisabled();
    fireEvent.click(screen.getByRole("button", { name: "Claim server" }));
    await waitFor(() =>
      expect(screen.queryByRole("button", { name: "Claim server" })).not.toBeInTheDocument(),
    );
    expect(claim).toHaveBeenCalledTimes(2);
    expect(screen.getByRole("button", { name: "Save and continue" })).toBeEnabled();
  });

  it("creates a local owner when Plex is not selected", async () => {
    renderWizard((f) => {
      f.state.config.plex.token = "";
      f.state.config.plex.claimed = false;
    });
    const create = vi.spyOn(api, "localSetup").mockResolvedValue({ token: "local-session" });
    await continueLanguage();
    await screen.findByRole("heading", { name: "Where will your household watch?" });
    fireEvent.click(screen.getByRole("switch", { name: "Jellyfin enabled" }));
    fireEvent.click(screen.getByRole("button", { name: "Save and continue" }));
    await screen.findByRole("heading", { name: "Create your owner account" });
    fireEvent.change(screen.getByLabelText("Username"), { target: { value: "owner" } });
    fireEvent.change(screen.getByLabelText("Password"), { target: { value: "short" } });
    fireEvent.change(screen.getByLabelText("Password again"), { target: { value: "short" } });
    expect(screen.getByText("Password must be at least 12 characters.")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Save and continue" })).toBeDisabled();
    fireEvent.change(screen.getByLabelText("Password"), { target: { value: "secret-pass1" } });
    fireEvent.change(screen.getByLabelText("Password again"), {
      target: { value: "secret-pass1" },
    });
    fireEvent.click(screen.getByRole("button", { name: "Save and continue" }));
    await waitFor(() => expect(create).toHaveBeenCalledWith("owner", "secret-pass1"));
    await continueDatabase();
    expect(
      await screen.findByRole("heading", { name: "Where Ether streams from" }),
    ).toBeInTheDocument();
  });

  it("walks from a claimed Plex step to providers and gates on the provider test", async () => {
    const fake = renderWizard();
    await selectPlex();
    expect(await screen.findByText(/Signed in as alice/)).toBeInTheDocument();
    const next = screen.getByRole("button", { name: "Save and continue" });
    expect(next).toBeEnabled();
    fireEvent.click(next);
    await continueDatabase();
    expect(await screen.findByRole("heading", { name: "Usenet providers" })).toBeInTheDocument();
    expect(calls(fake, "PUT", "/config")).toHaveLength(3);
    expect(screen.getAllByRole("button", { name: "Save and continue" })[0]).toBeDisabled();
    fireEvent.click(screen.getAllByRole("button", { name: /^Test$/ })[0]!);
    await waitFor(() => expect(screen.getAllByText(/OK · \d+ ms/).length).toBeGreaterThan(0));
    // Both seeded providers must pass before continuing.
    expect(screen.getByRole("button", { name: "Save and continue" })).toBeDisabled();
    fireEvent.click(screen.getAllByRole("button", { name: /^Test$/ })[1]!);
    await waitFor(() =>
      expect(screen.getByRole("button", { name: "Save and continue" })).toBeEnabled(),
    );
  });

  it("the skip-test checkbox unblocks an untested step", async () => {
    renderWizard();
    await selectPlex();
    await screen.findByText(/Signed in as alice/);
    fireEvent.click(screen.getByRole("button", { name: "Save and continue" }));
    await continueDatabase();
    await screen.findByRole("heading", { name: "Usenet providers" });
    expect(screen.getByRole("button", { name: "Save and continue" })).toBeDisabled();
    fireEvent.click(screen.getByLabelText(/Skip the connection test/));
    expect(screen.getByRole("button", { name: "Save and continue" })).toBeEnabled();
  });

  it("an unfinished fresh install enters the wizard and has no Finish setup nav", async () => {
    sessionStorage.removeItem(SETUP_STEP_KEY);
    const { fake } = renderApp("/", {
      bootstrap: { setupComplete: false, ownerConfigured: false, authenticated: true },
    });
    expect(await screen.findByRole("heading", { name: "Set up Ether" })).toBeInTheDocument();
    expect(screen.getByRole("heading", { name: "Choose a language" })).toBeInTheDocument();
    expect(screen.queryAllByRole("link", { name: "Finish setup" })).toHaveLength(0);
    expect(screen.queryAllByRole("link", { name: "Overview" })).toHaveLength(0);
    expect(calls(fake, "GET", "/web-player")).toHaveLength(0);
  });

  it("sends an existing owner to Overview while setup is still incomplete", async () => {
    const { fake } = renderApp(
      "/",
      {
        bootstrap: {
          setupComplete: false,
          ownerConfigured: true,
          authenticated: true,
          authRequired: true,
        },
      },
      (f) => {
        f.state.config.setupComplete = false;
      },
    );
    expect(await screen.findByRole("link", { name: "Continue setup" })).toBeVisible();
    expect(calls(fake, "POST", "/setup/complete")).toHaveLength(0);
    expect(fake.state.config.setupComplete).toBe(false);
    expect(await screen.findByRole("heading", { name: "Overview" })).toBeInTheDocument();
    expect(calls(fake, "GET", "/web-player")).toHaveLength(1);
    expect(
      screen.queryByRole("heading", { name: "Where will your household watch?" }),
    ).not.toBeInTheDocument();
    expect(screen.queryAllByRole("link", { name: "Finish setup" })).toHaveLength(0);
  });

  it("warns when every app is off and lets setup continue", async () => {
    const fake = renderWizard((f) => {
      f.state.config.frontends = { plex: { enabled: true }, jellyfin: { enabled: false } };
    });
    await continueLanguage();
    const plex = await screen.findByRole("switch", { name: "Plex enabled" });
    const warning = "No apps are enabled. You can turn them on later from Apps.";
    expect(screen.queryByText(warning)).not.toBeInTheDocument();
    fireEvent.click(plex);
    expect(screen.getByRole("status")).toHaveTextContent(warning);

    const next = screen.getByRole("button", { name: "Save and continue" });
    expect(next).toBeEnabled();
    fireEvent.click(next);
    await screen.findByRole("heading", { name: "Create your owner account" });
    expect(Object.values(fake.state.config.frontends ?? {}).every((app) => !app.enabled)).toBe(
      true,
    );
  });

  it("keeps app settings when the choice is saved, and keeps the choice when saving fails", async () => {
    const fake = renderWizard((f) => {
      f.state.config.frontends = {
        plex: { enabled: true, settings: { serverName: "Keep me" } },
        jellyfin: { enabled: false, settings: { serverName: "House" } },
        dlna: { enabled: true, settings: { guest: true } },
      };
    });
    await continueLanguage();
    expect(
      await screen.findByRole("heading", { name: "Where will your household watch?" }),
    ).toBeInTheDocument();
    expect(screen.queryByText("More apps")).not.toBeInTheDocument();
    expect(screen.getAllByRole("switch").map((el) => el.getAttribute("aria-label"))).toEqual([
      "Plex enabled",
      "Jellyfin enabled",
      "Emby enabled",
      "Stremio enabled",
      "Silo enabled",
      "DLNA enabled",
      "Files (WebDAV) enabled",
      "M3U & XMLTV enabled",
      "IPTV apps (Xtream) enabled",
    ]);
    expect(screen.getByRole("switch", { name: "Silo enabled" })).toBeInTheDocument();
    expect(screen.getByRole("switch", { name: "Stremio enabled" })).toBeInTheDocument();
    expect(screen.getByRole("switch", { name: "Jellyfin enabled" })).not.toBeChecked();
    fireEvent.click(screen.getByRole("switch", { name: "Jellyfin enabled" }));
    fireEvent.click(screen.getByRole("switch", { name: "Plex enabled" }));
    const put = vi.spyOn(api, "putConfig").mockRejectedValueOnce(new Error("disk full"));
    fireEvent.click(screen.getByRole("button", { name: "Save and continue" }));
    expect(await screen.findByText(/disk full/)).toBeInTheDocument();
    expect(
      screen.getByRole("heading", { name: "Where will your household watch?" }),
    ).toBeInTheDocument();
    expect(screen.getByRole("switch", { name: "Jellyfin enabled" })).toBeChecked();
    expect(screen.getByRole("switch", { name: "Plex enabled" })).not.toBeChecked();
    put.mockRestore();
    fireEvent.click(screen.getByRole("button", { name: "Save and continue" }));
    await screen.findByRole("heading", { name: "Create your owner account" });
    const body = calls(fake, "PUT", "/config").at(-1)?.body as {
      frontends: Record<string, { enabled: boolean; settings?: Record<string, unknown> }>;
    };
    expect(body.frontends.plex).toEqual({ enabled: false, settings: { serverName: "Keep me" } });
    expect(body.frontends.jellyfin).toEqual({ enabled: true, settings: { serverName: "House" } });
    expect(body.frontends.dlna).toEqual({ enabled: true, settings: { guest: true } });
    fireEvent.click(screen.getByRole("button", { name: "Back" }));
    expect(screen.getByRole("switch", { name: "Jellyfin enabled" })).toBeChecked();
    expect(screen.getByRole("switch", { name: "Plex enabled" })).not.toBeChecked();
  });

  it("resumes the same wizard step after the owner account is created", async () => {
    renderWizard((f) => {
      sessionStorage.setItem(SETUP_STEP_KEY, "2");
      f.state.config.plex.token = "";
      f.state.config.plex.claimed = false;
      f.state.config.frontends = { jellyfin: { enabled: true, settings: { serverName: "House" } } };
      f.state.boot.ownerConfigured = true;
    });
    expect(await screen.findByRole("heading", { name: "Owner account" })).toBeInTheDocument();
    expect(await screen.findByText("Owner: Alex Rivera")).toBeInTheDocument();
    expect(screen.getByRole("heading", { name: "Set up Ether" })).toBeInTheDocument();
    expect(screen.queryAllByRole("link", { name: "Finish setup" })).toHaveLength(0);
  });

  it("saves one language as the console, the catalogue, and household defaults", async () => {
    const fake = renderWizard();
    await screen.findByRole("heading", { name: "Choose a language" });
    fireEvent.click(screen.getByLabelText("Language"));
    fireEvent.click(await screen.findByRole("option", { name: "Français" }));
    await waitFor(() =>
      expect(screen.getByLabelText(french("Language"))).toHaveTextContent("Français"),
    );
    fireEvent.click(screen.getByRole("button", { name: french("Save and continue") }));
    await screen.findByRole("heading", { name: french("Where will your household watch?") });
    const config = calls(fake, "PUT", "/config").at(-1)?.body as {
      catalog: { language: string; region: string };
    };
    expect(config.catalog.language).toBe("fr-FR");
    expect(config.catalog.region).toBe("US");
    expect(calls(fake, "PUT", "/stream-preferences/0").at(-1)?.body).toMatchObject({
      audioLanguages: ["fr"],
      subtitleLanguages: ["fr"],
      preferOriginal: false,
      subtitleMode: "off",
    });
    expect(localStorage.getItem("ether.locale")).toBe("fr");
  });

  it("keeps a separate audio language and the browser region under more options", async () => {
    const fake = renderWizard();
    await screen.findByRole("heading", { name: "Choose a language" });
    fireEvent.click(screen.getByRole("button", { name: "More options" }));
    fireEvent.click(screen.getByLabelText("Audio language"));
    fireEvent.click(await screen.findByRole("option", { name: "Japanese" }));
    fireEvent.click(screen.getByRole("button", { name: "Save and continue" }));
    await screen.findByRole("heading", { name: "Where will your household watch?" });
    const config = calls(fake, "PUT", "/config").at(-1)?.body as {
      catalog: { language: string; region: string };
    };
    expect(config.catalog.language).toBe("en-US");
    expect(config.catalog.region).toBe("US");
    expect(calls(fake, "PUT", "/stream-preferences/0").at(-1)?.body).toMatchObject({
      audioLanguages: ["ja"],
      subtitleLanguages: ["en"],
      preferOriginal: false,
      subtitleMode: "off",
    });
  });

  it("does not rewrite a finished server until the language choice changes", async () => {
    const fake = renderWizard((f) => {
      f.state.config.setupComplete = true;
      f.state.config.catalog.language = "de-DE";
      f.state.config.catalog.region = "DE";
      const defaults = f.state.streamDefaults;
      if (!defaults) throw new Error("household defaults are not modelled");
      defaults.audioLanguages = ["de"];
      defaults.subtitleLanguages = ["de"];
      defaults.subtitleMode = "foreign-only";
    });
    await screen.findByRole("heading", { name: "Choose a language" });
    fireEvent.click(screen.getByRole("button", { name: "Save and continue" }));
    await screen.findByRole("heading", { name: "Where will your household watch?" });
    expect(calls(fake, "PUT", "/stream-preferences/0")).toHaveLength(0);
    const config = calls(fake, "PUT", "/config").at(-1)?.body as {
      catalog: { language: string; region: string };
    };
    expect(config.catalog.language).toBe("de-DE");
    expect(config.catalog.region).toBe("DE");
    expect(fake.state.streamDefaults?.subtitleMode).toBe("foreign-only");
  });
  it("completes into the SetupReady screen, supports Skip/Escape and reduced motion, and brings back the sidebar on Get started", async () => {
    sessionStorage.setItem(SETUP_STEP_KEY, "7");
    sessionStorage.setItem("ether.setup.deferred", JSON.stringify(["sources"]));
    renderApp(
      "/setup",
      { bootstrap: { setupComplete: false, ownerConfigured: true, authenticated: true } },
      (f) => {
        f.state.config.setupComplete = false;
        f.state.config.frontends = {
          plex: { enabled: true },
          jellyfin: { enabled: true },
        };
        f.state.config.plex.claimed = false;
        f.state.config.plex.token = "";
        f.state.config.usenet.providers = [];
        if (f.state.config.debrid) f.state.config.debrid.providers = [];
      },
    );
    const finishNow = await screen.findByRole("button", {
      name: "Finish setup",
    });
    expect(screen.queryAllByRole("link", { name: "Overview" })).toHaveLength(0);
    fireEvent.click(finishNow);

    const readyRegion = await screen.findByRole("region", { name: "Ether is ready" });
    expect(readyRegion).toBeInTheDocument();
    if (readyRegion.getAttribute("data-ready-state") === "animating") {
      fireEvent.click(screen.getByRole("button", { name: "Skip" }));
    }
    expect(readyRegion).toHaveAttribute("data-ready-state", "settled");
    expect(screen.getByRole("heading", { name: "Ether is ready" })).toBeInTheDocument();
    expect(
      screen.getByText("Your settings are saved and Ether is running. Pick a next step below."),
    ).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Add a TMDB key" })).not.toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Add a streaming source" })).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Connect Plex" })).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Connect a device" })).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Add viewers" })).toBeInTheDocument();
    expect(
      screen.getByRole("button", { name: "Playback quality: 1080p at home · change" }),
    ).toBeInTheDocument();

    fireEvent.click(screen.getByRole("button", { name: "Get started" }));
    expect(await screen.findByRole("heading", { name: "Overview" })).toBeInTheDocument();
    expect(screen.getAllByRole("link", { name: "Overview" }).length).toBeGreaterThan(0);
  });

  it("opens the local folder picker directly from the ready screen", async () => {
    sessionStorage.setItem(SETUP_STEP_KEY, "7");
    const { fake } = renderApp(
      "/setup",
      { bootstrap: { setupComplete: false, ownerConfigured: true, authenticated: true } },
      (f) => {
        f.state.config.setupComplete = false;
      },
    );
    fireEvent.click(await screen.findByRole("button", { name: "Finish setup" }));
    const ready = await screen.findByRole("region", { name: "Ether is ready" });
    if (ready.getAttribute("data-ready-state") === "animating") {
      fireEvent.click(screen.getByRole("button", { name: "Skip" }));
    }
    fireEvent.click(within(ready).getByRole("button", { name: "Add local files" }));
    const drawer = within(await screen.findByRole("dialog", { name: "New library" }));
    expect(drawer.getByRole("textbox", { name: "Go to folder path" })).toBeVisible();
    expect(calls(fake, "POST", "/local-folders/preview")).toHaveLength(0);
    fireEvent.click(drawer.getByRole("button", { name: "Cancel" }));
    await waitFor(() => expect(screen.queryByRole("dialog", { name: "New library" })).toBeNull());
    expect(screen.getByRole("heading", { name: "Libraries", level: 1 })).toBeVisible();
  });

  it("uses environment metadata keys without asking for keys during setup", async () => {
    sessionStorage.setItem(SETUP_STEP_KEY, "7");
    const fake = renderApp(
      "/setup",
      {
        bootstrap: { setupComplete: false, ownerConfigured: true, authenticated: true },
        envMetadataKeys: ["tmdb", "tvdb"],
      },
      (f) => {
        f.state.config.setupComplete = false;
        f.state.config.catalog.tmdbKey = "";
        f.state.config.catalog.tvdbKey = "";
      },
    );
    for (const [name, id, variable] of [
      ["TMDB", "tmdb", "ETHER_TMDB_API_KEY"],
      ["TheTVDB", "tvdb", "ETHER_TVDB_API_KEY"],
    ]) {
      expect(
        await screen.findByText(new RegExp(`Set by the ${variable} environment variable`)),
      ).toBeVisible();
      const field = screen.getByLabelText(`${name} API key`);
      expect(field).toBeDisabled();
      const card = field.closest("section")!;
      fireEvent.click(within(card).getByRole("button", { name: "Test" }));
      await waitFor(() => {
        expect(calls(fake.fake, "POST", `/test/${id}`).at(-1)?.body).toEqual({ key: "" });
      });
    }
    expect(screen.getByRole("button", { name: "Finish setup" })).toBeEnabled();
  });

  it("deep-links Choose playback quality from the ready screen to Releases › Profiles", async () => {
    sessionStorage.setItem(SETUP_STEP_KEY, "7");
    renderApp(
      "/setup",
      { bootstrap: { setupComplete: false, ownerConfigured: true, authenticated: true } },
      (f) => {
        f.state.config.setupComplete = false;
      },
    );
    fireEvent.click(await screen.findByRole("button", { name: "Finish setup" }));
    const readyRegion = await screen.findByRole("region", { name: "Ether is ready" });
    // The Escape listener is attached in an effect after the region renders;
    // keep pressing until the skip lands rather than racing that effect.
    await waitFor(() => {
      if (readyRegion.getAttribute("data-ready-state") === "animating") {
        fireEvent.keyDown(window, { key: "Escape" });
      }
      expect(readyRegion).toHaveAttribute("data-ready-state", "settled");
    });
    fireEvent.click(
      screen.getByRole("button", { name: "Playback quality: 1080p at home · change" }),
    );
    expect(await screen.findByRole("heading", { name: "Releases" })).toBeInTheDocument();
    expect(screen.getAllByRole("link", { name: "Overview" }).length).toBeGreaterThan(0);
  });

  it("checks off the account step without clipping Plex later", async () => {
    renderWizard((f) => {
      f.state.config.plex.token = "";
      f.state.config.plex.claimed = false;
      f.state.config.plex.ownerUsername = "";
    });
    vi.spyOn(api, "localSetup").mockResolvedValue({ token: "local-session" });
    await selectPlex();
    fireEvent.click(await screen.findByRole("button", { name: "Connect Plex later" }));
    await screen.findByRole("heading", { name: "Create your owner account" });
    fireEvent.change(screen.getByLabelText("Username"), { target: { value: "morgan" } });
    fireEvent.change(screen.getByLabelText("Password"), { target: { value: "secret-pass1" } });
    fireEvent.change(screen.getByLabelText("Password again"), {
      target: { value: "secret-pass1" },
    });
    fireEvent.click(screen.getByRole("button", { name: "Save and continue" }));
    await continueDatabase();
    await screen.findByRole("heading", { name: "Where Ether streams from" });
    const account = screen.getByRole("button", { name: /Account/ });
    expect(account).toHaveTextContent("Plex later");
    expect(account).not.toHaveTextContent("Plex comes later");
    expect(account).not.toHaveTextContent("3.");
    expect(account.querySelector(".truncate")).toBeNull();
    expect(account.querySelector("svg")).not.toBeNull();
  });

  it("shows an existing owner as done on a re-run", async () => {
    renderWizard((f) => {
      sessionStorage.setItem(SETUP_STEP_KEY, "2");
      f.state.boot.ownerConfigured = true;
      f.state.config.frontends = { jellyfin: { enabled: true } };
    });
    expect(await screen.findByRole("heading", { name: "Owner account" })).toBeInTheDocument();
    expect(await screen.findByText("Owner: Alex Rivera")).toBeInTheDocument();
    expect(screen.getByRole("link", { name: "Change" })).toHaveAttribute("href", "/viewers/1");
    expect(screen.queryByLabelText("Username")).not.toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Save and continue" })).toBeEnabled();
  });

  it("keeps a saved indexer without another test", async () => {
    renderWizard((f) => {
      sessionStorage.setItem(SETUP_STEP_KEY, "5");
      f.state.config.indexers = [
        {
          id: "t1",
          name: "Torrentio",
          url: "https://torrentio.strem.fun/manifest.json",
          apiKey: "",
          dailyLimit: 0,
          dailyGrabs: 0,
          priority: 0,
          enabled: true,
          movieCategories: null,
          tvCategories: null,
          protocol: "torrent",
          kind: "stremio",
        },
      ];
    });
    expect(await screen.findByRole("heading", { name: "Indexers and addons" })).toBeInTheDocument();
    expect(screen.getByText("Done")).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: /^Test$/ })).not.toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Save and continue" })).toBeEnabled();
    fireEvent.click(screen.getByRole("button", { name: "Change" }));
    fireEvent.change(screen.getByDisplayValue("https://torrentio.strem.fun/manifest.json"), {
      target: { value: "https://other.example/manifest.json" },
    });
    expect(screen.getByRole("button", { name: "Save and continue" })).toBeDisabled();
  });
});

describe("database step", () => {
  it("comes after the owner account and before anything that fills the database", () => {
    expect(wizardSteps(false).map((step) => step.id)).toEqual([
      "language",
      "apps",
      "account",
      "database",
      "sources",
      "indexers",
      "cache",
      "catalog",
    ]);
  });

  it("needs a passing connection test only when PostgreSQL is chosen", () => {
    const filled = { ...blankPostgresConnection(), host: "db.lan" };
    const ready = (patch: Partial<Parameters<typeof databaseStepReady>[0]>) =>
      databaseStepReady({
        mode: "choose",
        choice: "builtin",
        connection: blankPostgresConnection(),
        test: { status: "idle" },
        switching: false,
        ...patch,
      });
    expect(ready({})).toBe(true);
    expect(ready({ choice: "postgres", connection: filled })).toBe(false);
    expect(ready({ choice: "postgres", connection: filled, test: { status: "fail" } })).toBe(false);
    expect(
      ready({ choice: "postgres", connection: blankPostgresConnection(), test: { status: "ok" } }),
    ).toBe(false);
    expect(ready({ choice: "postgres", connection: filled, test: { status: "ok" } })).toBe(true);
    expect(ready({ switching: true })).toBe(false);
    expect(ready({ mode: "environment", choice: "postgres" })).toBe(true);
    expect(ready({ mode: "postgres", choice: "postgres" })).toBe(true);
    expect(canAdvance("database", { ...canAdvanceBase, databaseReady: false })).toBe(false);
    expect(canAdvance("database", { ...canAdvanceBase, databaseReady: true })).toBe(true);
  });

  const atDatabaseStep = (
    configure?: (fake: ReturnType<typeof createFakeServer>) => void,
    options?: Parameters<typeof createFakeServer>[0],
  ) =>
    renderWizard((f) => {
      sessionStorage.setItem(SETUP_STEP_KEY, "3");
      f.state.boot.ownerConfigured = true;
      configure?.(f);
    }, options);

  it("keeps the built-in database by default and continues without a switch", async () => {
    const fake = atDatabaseStep();
    await continueDatabase();
    await screen.findByRole("heading", { name: "Where Ether streams from" });
    expect(calls(fake, "POST", "/database/move")).toHaveLength(0);
    expect(calls(fake, "POST", "/database/check")).toHaveLength(0);
  });

  it("translates a refused PostgreSQL transfer and shows the offending name", async () => {
    const message =
      "Another program uses or is linked to {name} in this database. Remove that link or choose a separate database.";
    const name = '"target"."catalog_titles"';
    const fake = atDatabaseStep();
    vi.stubGlobal("fetch", (input: RequestInfo | URL, init?: RequestInit) =>
      String(input).endsWith("/database/check")
        ? Promise.resolve(
            Response.json(
              { error: { code: "database_move", message, params: { name } } },
              { status: 400 },
            ),
          )
        : fake.fetch(input, init),
    );
    await screen.findByRole("heading", { name: "Where should Ether keep its data?" });
    fireEvent.click(screen.getByRole("button", { name: /PostgreSQL/ }));
    fireEvent.change(screen.getByLabelText("Database host"), { target: { value: "db.lan" } });
    const testConnection = screen.getByRole("button", { name: "Test connection" });
    const move = screen.getByRole("button", { name: "Move to PostgreSQL" });
    await act(async () => {
      await loadLocale("fr");
    });
    fireEvent.click(testConnection);
    expect(await screen.findByText(french(message).replace("{name}", name))).toBeVisible();
    expect(move).toBeDisabled();
  });

  it("tests PostgreSQL, switches without a backup stage, and continues on it", async () => {
    const fake = atDatabaseStep();
    await screen.findByRole("heading", { name: "Where should Ether keep its data?" });
    fireEvent.click(screen.getByRole("button", { name: /PostgreSQL/ }));
    const next = screen.getByRole("button", { name: "Move to PostgreSQL" });
    expect(next).toBeDisabled();
    expect(screen.getByLabelText("Database name")).toHaveValue("ether");
    expect(screen.getByLabelText("Database user")).toHaveValue("ether");
    const test = screen.getByRole("button", { name: "Test connection" });
    expect(test).toBeDisabled();

    fireEvent.change(screen.getByLabelText("Database host"), {
      target: { value: "unreachable.lan" },
    });
    fireEvent.click(test);
    expect(
      await screen.findByText(/Ether could not reach PostgreSQL\. Check the host, port/),
    ).toBeInTheDocument();
    expect(next).toBeDisabled();

    fireEvent.change(screen.getByLabelText("Database host"), { target: { value: "db.lan" } });
    fireEvent.change(screen.getByLabelText("Database password"), { target: { value: "pw" } });
    expect(screen.queryByText(/Ether could not reach PostgreSQL/)).toBeNull();
    fireEvent.click(screen.getByRole("button", { name: "Test connection" }));
    await waitFor(() => expect(next).toBeEnabled());
    expect(calls(fake, "POST", "/database/check").at(-1)?.body).toEqual({
      databaseUrl: "postgresql://ether:pw@db.lan:5432/ether?sslmode=verify-full",
    });

    vi.useFakeTimers({ toFake: ["Date"] });
    try {
      fireEvent.click(next);
      expect(await screen.findByText("Prepare PostgreSQL")).toBeInTheDocument();
      expect(screen.queryByText("Back up database")).toBeNull();
      expect(screen.getByRole("button", { name: "Saving…" })).toBeDisabled();
      expect(screen.getByRole("button", { name: "Back" })).toBeDisabled();
      expect(calls(fake, "POST", "/database/move")).toHaveLength(1);
      vi.setSystemTime(Date.now() + 8000);
      expect(
        await screen.findByRole("heading", { name: "Where Ether streams from" }, { timeout: 4000 }),
      ).toBeInTheDocument();
    } finally {
      vi.useRealTimers();
    }
    fireEvent.click(screen.getByRole("button", { name: "Back" }));
    expect(await screen.findByText("Ether now uses PostgreSQL.")).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: /Built-in/ })).toBeNull();
    expect(screen.getByRole("button", { name: "Save and continue" })).toBeEnabled();
  });

  it("shows an environment database as set by the environment, with nothing to choose", async () => {
    const fake = atDatabaseStep(undefined, { databaseMove: "environment" });
    await screen.findByRole("heading", { name: "Where should Ether keep its data?" });
    const url = screen.getByLabelText("ETHER_DATABASE_URL");
    expect(url).toHaveValue("postgres://ether:xxxxx@db.lan:5432/ether?sslmode=verify-full");
    expect(url).toHaveAttribute("readonly");
    expect(screen.getByText("Set by your environment. The password is hidden.")).toBeVisible();
    expect(screen.queryByRole("button", { name: /Built-in/ })).toBeNull();
    expect(screen.queryByRole("button", { name: "Test connection" })).toBeNull();
    fireEvent.click(screen.getByRole("button", { name: "Save and continue" }));
    await screen.findByRole("heading", { name: "Where Ether streams from" });
    expect(calls(fake, "POST", "/database/move")).toHaveLength(0);
  });

  it("explains a switch that stopped, still on the built-in database", async () => {
    atDatabaseStep(undefined, { databaseMove: "failure" });
    expect(await screen.findByText("The database move stopped")).toBeInTheDocument();
    expect(screen.getByText(/The connection to PostgreSQL dropped while copying/)).toBeVisible();
    expect(screen.getByText("Ether is still using SQLite. Your data is safe.")).toBeVisible();
    expect(screen.getByRole("button", { name: /Built-in \(recommended\)/ })).toHaveAttribute(
      "aria-pressed",
      "true",
    );
    expect(screen.getByRole("button", { name: "Save and continue" })).toBeEnabled();
  });

  it("is not part of a re-run once setup is finished", async () => {
    renderWizard((f) => {
      f.state.config.setupComplete = true;
    });
    await continueLanguage();
    expect(wizardSteps(false).some((step) => step.id === "database")).toBe(true);
    expect(screen.queryByRole("button", { name: "Database" })).toBeNull();
  });
});

describe("mergeFrontendSelection", () => {
  it("changes enabled flags and keeps settings and unknown front ends", () => {
    const cfg = createFakeServer().state.config;
    const next = mergeFrontendSelection(
      {
        ...cfg,
        frontends: {
          plex: { enabled: true, settings: { serverName: "Keep me" } },
          m3u: { enabled: true, settings: { path: "/tv" } },
        },
      },
      ["plex", "jellyfin"],
      { plex: false, jellyfin: true },
    );
    expect(next.frontends).toEqual({
      plex: { enabled: false, settings: { serverName: "Keep me" } },
      jellyfin: { enabled: true },
      m3u: { enabled: true, settings: { path: "/tv" } },
    });
  });
});
