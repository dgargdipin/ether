import { fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { describe, expect, it } from "vitest";
import { StackedColumns } from "../components/charts";
import { formatCompactNumber, formatNumber } from "../lib/format";
import { destinationsFrom } from "../lib/sitemap";
import { descriptors as consoleDescriptors } from "../mock/extend/descriptors/console";
import type { PageMeta } from "../lib/console-descriptors";
import type { Descriptor } from "../lib/extend";

const destinations = () =>
  destinationsFrom(consoleDescriptors.filter((d) => d.kind === "page") as Descriptor<PageMeta>[]);
import { engineSummary, latencySummary } from "../pages/sources/Debrid";
import { SourceCard, debridFix, sourceMonogram } from "../pages/sources/cards";
import { debridMark } from "../pages/sources/marks";
import type { DebridConfig, Indexer } from "../lib/types";
import { calls, renderApp } from "./harness";

const WAIT = { timeout: 4000 };

async function choose(label: string, option: string) {
  fireEvent.click(screen.getByRole("button", { name: label }));
  fireEvent.click(await screen.findByRole("option", { name: option }));
}

describe("Sources › Debrid", () => {
  it("is a Sources tab that search can find", async () => {
    expect(destinations().find((d) => d.href === "/sources/debrid")).toMatchObject({
      title: "Debrid",
      page: "Sources",
    });
    renderApp("/sources/debrid");
    expect(await screen.findByRole("heading", { name: "Sources" }, WAIT)).toBeInTheDocument();
    // One of the two accounts is failing: a dot on the tab, the words on its page.
    expect(
      await screen.findByRole("tab", { name: "Debrid Needs attention" }, WAIT),
    ).toHaveAttribute("aria-selected", "true");
    expect(screen.getByText("1 of 2 accounts need attention")).toBeInTheDocument();
    expect(
      await screen.findByRole("region", { name: "Debrid providers" }, WAIT),
    ).toBeInTheDocument();
  });

  it.each([
    ["/sources/usenet", "Usenet providers"],
    ["/sources/indexers", "Indexers"],
    ["/sources/elsewhere", "Debrid providers"],
  ])("opens %s as one tab level", async (path, region) => {
    renderApp(path);
    expect(await screen.findByRole("region", { name: region }, WAIT)).toBeInTheDocument();
    expect(screen.queryByRole("tab", { name: "Your sources" })).toBeNull();
  });

  it("lists providers with their kind and live status", async () => {
    const { fake } = renderApp("/sources/debrid");
    expect(await screen.findByRole("button", { name: "Edit Real-Debrid" }, WAIT)).toBeVisible();
    const list = screen.getByRole("region", { name: "Debrid providers" });
    expect(within(list).getByRole("button", { name: "Edit TorBox backup" })).toBeInTheDocument();
    expect(within(list).getByText("TorBox")).toBeInTheDocument();
    expect(await within(list).findByText("Ready", {}, WAIT)).toBeInTheDocument();
    expect(within(list).getByText(/^Paused/)).toBeInTheDocument();
    expect(within(list).getByText(/rate limited by the service/)).toBeInTheDocument();
    expect(within(list).getByText(/17 cached · 6 not cached/)).toBeInTheDocument();
    expect(within(list).getByText(/5 account reuses/)).toBeInTheDocument();
    // Averaged timings only for providers that have been used.
    expect(
      within(list).getByText("API 0.8 s · link 140 ms · first byte 92 ms · 48 MB/s"),
    ).toBeInTheDocument();
    expect(within(list).getAllByText(/first byte/)).toHaveLength(1);
    expect(within(list).getByLabelText("Streaming engine")).toHaveTextContent(
      "1 open file · 50 cache hits (10 memory, 40 disk) vs 120 fetched (60.0 MiB) · 2 hedged requests, 1 won · 3 links refreshed",
    );
    expect(calls(fake, "GET", "/status/debrid").length).toBeGreaterThan(0);
    // A torrent source is already configured, so the gap notice stays hidden.
    expect(screen.queryByText(/Ether ships no/)).toBeNull();
    expect(screen.queryByText(/no torrent source is set up yet/)).toBeNull();
  });

  it("points at indexers only when debrid is connected and no torrent source exists", async () => {
    renderApp("/sources/debrid", {}, (fake) => {
      fake.state.config.indexers = (fake.state.config.indexers ?? []).map((ix) =>
        ix.protocol === "torrent" ? { ...ix, enabled: false } : ix,
      );
    });
    expect(await screen.findByText(/no torrent source is set up yet/, {}, WAIT)).toBeVisible();
    expect(screen.getByRole("link", { name: "Add one" })).toHaveAttribute(
      "href",
      "/sources/indexers",
    );
    expect(screen.queryByText(/Ether ships no/)).toBeNull();
  });

  it("offers only operator-allowed kinds even before the registry responds", async () => {
    renderApp("/sources/debrid", { bootstrap: { debridKinds: ["torbox"] } });
    fireEvent.click(await screen.findByRole("button", { name: "Add a debrid service" }, WAIT));
    const drawer = await screen.findByRole("dialog", { name: "New debrid provider" });
    const service = within(drawer).getByRole("button", { name: "Service" });
    expect(service).toHaveTextContent("TorBox");
    fireEvent.click(service);
    expect(await screen.findByRole("option", { name: "TorBox" })).toBeVisible();
    expect(screen.queryByRole("option", { name: "Real-Debrid" })).toBeNull();
  });

  it.each([false, true])("prefills the built-in service address (locked: %s)", async (locked) => {
    renderApp("/sources/debrid", {
      bootstrap: {
        debridKinds: ["debridge"],
        debridDefaultUrls: { debridge: { url: "http://debridge.internal:8080", locked } },
      },
    });
    fireEvent.click(await screen.findByRole("button", { name: "Add a debrid service" }, WAIT));
    const drawer = within(await screen.findByRole("dialog", { name: "New debrid provider" }));
    const address = drawer.getByRole("textbox", { name: "Service address" });
    expect(address).toHaveValue("http://debridge.internal:8080");
    expect(drawer.getByText("Built in")).toBeVisible();
    if (locked) {
      expect(address).toHaveAttribute("readonly");
      expect(drawer.getByText("Locked")).toBeVisible();
    } else {
      expect(address).not.toHaveAttribute("readonly");
      fireEvent.change(address, { target: { value: "https://custom.example" } });
      expect(address).toHaveValue("https://custom.example");
      expect(drawer.queryByText("Built in")).toBeNull();
    }
  });

  it("adds a provider from a drawer, tests it, and keeps stored keys", async () => {
    const { fake } = renderApp("/sources/debrid");
    fireEvent.click(await screen.findByRole("button", { name: "Add a debrid service" }, WAIT));
    const drawer = await screen.findByRole("dialog", { name: "New debrid provider" });
    // New-provider drawers hide the saved-source hero summary and empty KPI strip.
    expect(within(drawer).queryByText("Requests")).not.toBeInTheDocument();
    expect(within(drawer).queryByText("Response time")).not.toBeInTheDocument();
    expect(within(drawer).queryByText("Throughput")).not.toBeInTheDocument();
    const test = within(drawer).getByRole("button", { name: /^Test$/ });
    expect(test).toBeDisabled();
    await choose("Service", "AllDebrid");
    fireEvent.change(within(drawer).getByLabelText("Name"), { target: { value: "AD" } });
    fireEvent.change(within(drawer).getByLabelText("API key"), { target: { value: "k-123" } });
    fireEvent.click(test);
    await waitFor(() => expect(calls(fake, "POST", "/test/debrid")).toHaveLength(1));
    expect(calls(fake, "POST", "/test/debrid")[0]!.body).toMatchObject({
      kind: "alldebrid",
      apiKey: "k-123",
      enabled: true,
    });
    expect(await within(drawer).findByText(/OK/)).toBeInTheDocument();

    fireEvent.click(within(drawer).getByRole("button", { name: "Save" }));
    await waitFor(() => expect(calls(fake, "PUT", "/config/debrid")).toHaveLength(1));
    const body = calls(fake, "PUT", "/config/debrid")[0]!.body as DebridConfig;
    expect(body).toMatchObject({ cachedOnly: true, removeUncached: true });
    expect(body.providers).toMatchObject([
      { id: "rd-1", apiKey: "••••", priority: 0 },
      { id: "tb-1", apiKey: "••••", priority: 1 },
      { name: "AD", kind: "alldebrid", apiKey: "k-123", priority: 2, enabled: true },
    ]);
    expect(await screen.findByRole("button", { name: "Edit AD" }, WAIT)).toBeInTheDocument();
  });

  it("offers Debridge from the server kind list and asks for its service address", async () => {
    const { fake } = renderApp("/sources/debrid");
    fireEvent.click(await screen.findByRole("button", { name: "Add a debrid service" }, WAIT));
    const drawer = await screen.findByRole("dialog", { name: "New debrid provider" });
    expect(within(drawer).queryByLabelText("Service address")).not.toBeInTheDocument();
    await choose("Service", "Debridge");
    const address = await within(drawer).findByLabelText("Service address", {}, WAIT);
    fireEvent.change(address, { target: { value: "https://db.example:8443" } });
    fireEvent.change(within(drawer).getByLabelText("API key"), { target: { value: "tok-1" } });
    fireEvent.click(within(drawer).getByRole("button", { name: "Save" }));
    await waitFor(() => expect(calls(fake, "PUT", "/config/debrid")).toHaveLength(1));
    const body = calls(fake, "PUT", "/config/debrid")[0]!.body as DebridConfig;
    expect(body.providers?.[2]).toMatchObject({
      kind: "debridge",
      baseUrl: "https://db.example:8443",
      apiKey: "tok-1",
    });
    expect(await screen.findByRole("button", { name: "Edit Debridge" }, WAIT)).toBeInTheDocument();
  });

  it("explains which providers can only play cached torrents", async () => {
    renderApp("/sources/debrid");
    fireEvent.click(await screen.findByRole("button", { name: "Add a debrid service" }, WAIT));
    const drawer = within(await screen.findByRole("dialog", { name: "New debrid provider" }));
    const note = "Plays cached torrents only. Uncached downloads are unavailable.";
    for (const provider of ["EasyDebrid", "Debrider"]) {
      await choose("Service", provider);
      expect(drawer.getByText(note)).toBeVisible();
      expect(drawer.queryByText("New", { exact: true })).toBeNull();
    }
    await choose("Service", "TorBox");
    expect(drawer.queryByText(note)).toBeNull();
  });

  it("tests a saved provider with its redacted key and shows its KPI strip", async () => {
    const { fake } = renderApp("/sources/debrid");
    fireEvent.click(await screen.findByRole("button", { name: "Edit Real-Debrid" }, WAIT));
    const drawer = await screen.findByRole("dialog", { name: "Real-Debrid" });
    expect(within(drawer).getByText("Requests")).toBeInTheDocument();
    expect(within(drawer).getByText("Cached")).toBeInTheDocument();
    fireEvent.click(within(drawer).getByRole("button", { name: /^Test$/ }));
    await waitFor(() => expect(calls(fake, "POST", "/test/debrid")).toHaveLength(1));
    expect(calls(fake, "POST", "/test/debrid")[0]!.body).toMatchObject({
      id: "rd-1",
      apiKey: "••••",
    });
  });

  it("omits the KPI strip when creating a new Usenet provider and shows it when editing", async () => {
    renderApp("/sources/usenet");
    fireEvent.click(await screen.findByRole("button", { name: "Add a Usenet provider" }, WAIT));
    const createDrawer = await screen.findByRole("dialog", { name: "New provider" });
    expect(within(createDrawer).queryByText("Health")).not.toBeInTheDocument();
    expect(within(createDrawer).queryByText("Speed")).not.toBeInTheDocument();
    fireEvent.click(within(createDrawer).getByRole("button", { name: "Close" }));

    fireEvent.click(await screen.findByRole("button", { name: /Edit Primary/i }, WAIT));
    const editDrawer = await screen.findByRole("dialog", { name: /Primary/i });
    expect(within(editDrawer).getByText("Health")).toBeInTheDocument();
    expect(within(editDrawer).getByText("Speed")).toBeInTheDocument();
  });

  it("edits cached-only handling in place and keeps the providers", async () => {
    const { fake } = renderApp("/sources/debrid");
    const cached = await screen.findByRole("switch", { name: "Cached torrents only" }, WAIT);
    expect(cached).toBeChecked();
    expect(screen.queryByRole("button", { name: /Save changes/ })).not.toBeInTheDocument();
    fireEvent.click(cached);
    fireEvent.click(await screen.findByRole("button", { name: /Save changes/ }));
    await waitFor(() => expect(calls(fake, "PUT", "/config/debrid")).toHaveLength(1));
    const body = calls(fake, "PUT", "/config/debrid")[0]!.body as DebridConfig;
    expect(body).toMatchObject({ cachedOnly: false, removeUncached: true });
    expect(body.providers?.map((p) => [p.id, p.apiKey])).toEqual([
      ["rd-1", "••••"],
      ["tb-1", "••••"],
    ]);
  });
});

describe("Sources › Indexers protocol", () => {
  it("badges torrent indexers and saves the protocol from the drawer", async () => {
    const { fake } = renderApp("/sources/indexers");
    fireEvent.click(await screen.findByRole("button", { name: "Edit Indexer Two" }, WAIT));
    const drawer = await screen.findByRole("dialog", { name: "Indexer Two" });
    const protocol = within(drawer).getByRole("radiogroup", { name: "Protocol" });
    expect(within(protocol).getByRole("radio", { name: "Usenet (Newznab)" })).toBeChecked();
    fireEvent.click(within(protocol).getByRole("radio", { name: "Torrent (Torznab)" }));
    fireEvent.click(within(drawer).getByRole("button", { name: "Save indexer" }));
    await waitFor(() => expect(calls(fake, "PUT", "/config/indexers")).toHaveLength(1));
    const body = calls(fake, "PUT", "/config/indexers")[0]!.body as Indexer[];
    expect(body.map((ix) => [ix.id, ix.protocol ?? ""])).toEqual([
      ["i1", ""],
      ["i2", "torrent"],
      ["i3", "torrent"],
      ["i4", "torrent"],
    ]);
    const list = screen.getByRole("region", { name: "Indexers" });
    await waitFor(() => expect(within(list).getAllByText("Torznab")).toHaveLength(2));
  });

  it("points torrent indexers at the Debrid tab when no debrid account is set up", async () => {
    renderApp("/sources/indexers", {}, (fake) => {
      fake.state.config.debrid = { providers: [], cachedOnly: true, removeUncached: true };
    });
    expect(
      await screen.findByRole("link", { name: "Add a debrid provider" }, WAIT),
    ).toHaveAttribute("href", "/sources/debrid");
  });

  it("does not nag when a debrid account is ready", async () => {
    renderApp("/sources/indexers");
    expect(await screen.findByRole("button", { name: "Edit Torrent Tracker" }, WAIT)).toBeVisible();
    expect(screen.queryByRole("link", { name: "Add a debrid provider" })).toBeNull();
  });

  it("shows each Prowlarr result's protocol", async () => {
    renderApp("/sources/indexers");
    await screen.findByRole("button", { name: "Edit Indexer One" }, WAIT);
    fireEvent.click(screen.getByRole("button", { name: /Add a source/ }));
    fireEvent.click(await screen.findByRole("button", { name: /^Prowlarr/ }));
    const drawer = await screen.findByRole("dialog", { name: "Import from Prowlarr" });
    fireEvent.change(within(drawer).getByLabelText("Prowlarr URL"), {
      target: { value: "http://localhost:9696" },
    });
    fireEvent.change(within(drawer).getByLabelText("Prowlarr API key"), {
      target: { value: "secret" },
    });
    fireEvent.click(within(drawer).getByRole("button", { name: "Preview indexers" }));
    expect(await within(drawer).findByText(/Prowlarr Torrents/, {}, WAIT)).toBeInTheDocument();
    expect(within(drawer).getByText("Torznab")).toBeInTheDocument();
    expect(within(drawer).getByText("Newznab")).toBeInTheDocument();
  });
});

describe("source cards and statistics charts", () => {
  it("uses a monogram unless Simple Icons publishes the mark", () => {
    expect(sourceMonogram("Real-Debrid")).toBe("RD");
    expect(sourceMonogram("TorBox")).toBe("T");
    expect(debridMark("realdebrid")).toBeNull();
    expect(debridMark("torbox")).toBeNull();
    expect(debridMark("debridlink")).not.toBeNull();
    expect(debridFix(true, "auth_failed")).toMatch(/API key was rejected/);
    expect(debridFix(true, "ok")).toBeNull();
    expect(debridFix(false, "ok")).toMatch(/off/);
  });

  it("stacks SourceCard details full-width below the header row on phone viewports", () => {
    render(
      <SourceCard
        name="Real-Debrid"
        position={1}
        description="Tried first · 17 cached · 6 not cached"
        problem="Rate limited by the service."
        editLabel="Edit Real-Debrid"
        onEdit={() => {}}
      />,
    );
    const desc = screen.getByText("Tried first · 17 cached · 6 not cached");
    expect(desc.parentElement).toHaveClass("col-span-full", "row-start-2", "sm:col-span-1");
    const editBtn = screen.getByRole("button", { name: "Edit Real-Debrid" });
    expect(editBtn.parentElement).toHaveClass("col-span-full", "sm:col-span-1", "sm:col-start-3");
    expect(within(editBtn).getByText("Edit")).toBeVisible();
  });

  it("formats million-scale chart axis ticks compactly and widens gutters for long labels", () => {
    const { container, rerender } = render(
      <StackedColumns
        ariaLabel="Debrid stream cache each day"
        aLabel="Cache hits"
        bLabel="Fetched from debrid"
        valueFormat={(n) => formatNumber(n, 0)}
        tickFormat={formatCompactNumber}
        data={[{ key: "2026-11-09", label: "Nov 9", a: 750_000, b: 250_000 }]}
      />,
    );
    const compactTicks = [...container.querySelectorAll('svg text[text-anchor="end"]')].map(
      (el) => el.textContent,
    );
    expect(compactTicks).toEqual(["0", "500K", "1M"]);

    rerender(
      <StackedColumns
        ariaLabel="Debrid stream cache each day"
        aLabel="Cache hits"
        bLabel="Fetched from debrid"
        valueFormat={(n) => formatNumber(n, 0)}
        data={[{ key: "2026-11-09", label: "Nov 9", a: 750_000, b: 250_000 }]}
      />,
    );
    const fullTicks = [...container.querySelectorAll('svg text[text-anchor="end"]')];
    expect(fullTicks[2]?.textContent).toBe("1,000,000");
    expect(Number(fullTicks[2]?.getAttribute("x"))).toBeGreaterThanOrEqual(55);
  });
});

describe("debrid status summaries", () => {
  it("hides latency before any samples and tolerates a missing engine", () => {
    expect(latencySummary(undefined)).toBeNull();
    expect(latencySummary({ resolveMs: 0, ttfbMs: 0, samples: 0 })).toBeNull();
    expect(latencySummary({ resolveMs: 1500, ttfbMs: 40, throughputBps: 2.5e6, samples: 1 })).toBe(
      "API 1.5 s · first byte 40 ms · 2.5 MB/s",
    );
    expect(engineSummary(undefined)).toBeNull();
    expect(engineSummary({ openFiles: 0, errors: 2 })).toBe(
      "0 open files · 0 cache hits (0 memory, 0 disk) vs 0 fetched · 2 errors",
    );
  });
});
