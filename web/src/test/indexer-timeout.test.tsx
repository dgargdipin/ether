import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, describe, expect, it } from "vitest";
import { IndexerUsageDetails } from "../pages/sources/IndexerUsage";
import { calls, renderApp } from "./harness";

afterEach(cleanup);

const WAIT = { timeout: 4000 };

async function chooseDailyLimit(optionLabel: string) {
  fireEvent.click(screen.getByRole("button", { name: "Daily limit" }));
  fireEvent.click(await screen.findByRole("option", { name: optionLabel }));
}

describe("Newznab indexer request timeout field", () => {
  it("shows the inferred anime routing beside the categories", async () => {
    renderApp("/sources/indexers");
    fireEvent.click(await screen.findByRole("button", { name: "Edit Torrent Tracker" }, WAIT));
    fireEvent.click(await screen.findByRole("button", { name: "More options" }, WAIT));
    expect(
      await screen.findByText("Anime only: Ether skips this source for other titles"),
    ).toBeVisible();
  });

  it("shows Automatic default, saves timeoutSeconds, and reloads the saved value", async () => {
    const first = renderApp("/sources/indexers", {}, (server) => {
      server.state.config.indexers = [
        {
          id: "custom-id",
          prowlarrImport: { enabled: true },
          name: "Prowlarr / Geek",
          url: "http://prowlarr:9696/1",
          apiKey: "secret",
          dailyLimit: 0,
          dailyGrabs: 0,
          priority: 1,
          enabled: true,
          movieCategories: null,
          tvCategories: null,
          protocol: "usenet",
        },
      ];
    });

    fireEvent.click(await screen.findByRole("button", { name: "Edit Prowlarr / Geek" }, WAIT));
    fireEvent.click(await screen.findByRole("button", { name: "More options" }, WAIT));

    const input = (await screen.findByLabelText("Request timeout (seconds)")) as HTMLInputElement;
    expect(input.value).toBe("");
    expect(input.placeholder).toBe("Automatic");
    expect(screen.getByText(/default 60s/i)).toBeVisible();

    for (const value of ["-1", "1.5", "301"]) {
      fireEvent.change(input, { target: { value } });
      fireEvent.click(screen.getByRole("button", { name: "Save indexer" }));
      expect(screen.getByText(/between 0 and 300/i)).toBeVisible();
      expect(calls(first.fake, "PUT", "/config/indexers")).toHaveLength(0);
    }

    fireEvent.change(input, { target: { value: "90" } });
    fireEvent.click(screen.getByRole("button", { name: "Save indexer" }));

    await waitFor(() => expect(calls(first.fake, "PUT", "/config/indexers")).toHaveLength(1), WAIT);
    expect(first.fake.state.config.indexers?.[0]?.timeoutSeconds).toBe(90);

    // Reloading the page with the persisted config shows 90 in the drawer.
    cleanup();
    const savedIndexers = structuredClone(first.fake.state.config.indexers);
    const second = renderApp("/sources/indexers", {}, (server) => {
      server.state.config.indexers = savedIndexers;
    });

    fireEvent.click(await screen.findByRole("button", { name: "Edit Prowlarr / Geek" }, WAIT));
    fireEvent.click(await screen.findByRole("button", { name: "More options" }, WAIT));
    const reloaded = (await screen.findByLabelText(
      "Request timeout (seconds)",
    )) as HTMLInputElement;
    expect(reloaded.value).toBe("90");

    // Clearing back to blank saves 0 (Automatic).
    fireEvent.change(reloaded, { target: { value: "" } });
    fireEvent.click(screen.getByRole("button", { name: "Save indexer" }));
    await waitFor(
      () => expect(calls(second.fake, "PUT", "/config/indexers")).toHaveLength(1),
      WAIT,
    );
    expect(second.fake.state.config.indexers?.[0]?.timeoutSeconds).toBe(0);
  });
});

describe("Newznab request timeout from the sources file", () => {
  it("shows a file-supplied timeout read-only in the drawer", async () => {
    renderApp(
      "/sources/indexers",
      { bootstrap: { sourcesFile: { indexers: ["mounted"] } } },
      (server) => {
        server.state.config.indexers = [
          {
            id: "mounted",
            name: "Mounted indexer",
            url: "https://indexer.example.com",
            apiKey: "secret",
            dailyLimit: 0,
            unlimitedDailyLimit: true,
            dailyGrabs: 0,
            priority: 1,
            enabled: true,
            movieCategories: null,
            tvCategories: null,
            protocol: "usenet",
            timeoutSeconds: 75,
          },
        ];
      },
    );

    fireEvent.click(await screen.findByRole("button", { name: "View Mounted indexer" }, WAIT));
    const input = (await screen.findByLabelText("Request timeout (seconds)")) as HTMLInputElement;
    expect(input.value).toBe("75");
    expect(input).toBeDisabled();
    const dailySelect = screen.getByRole("button", { name: "Daily limit" });
    expect(dailySelect).toHaveTextContent("Unlimited");
    expect(dailySelect).toBeDisabled();
  });
});

describe("Indexer daily limit control and Prowlarr provenance", () => {
  it("switches between Unknown, Unlimited, and Custom, shows Prowlarr provenance, and displays Unlimited usage", async () => {
    const app = renderApp("/sources/indexers", {}, (server) => {
      server.state.config.indexers = [
        {
          id: "prowlarr-1",
          prowlarrImport: { dailyLimit: 0, unlimitedDailyLimit: true, enabled: true },
          name: "Prowlarr / Unlimited",
          url: "http://prowlarr:9696/1",
          apiKey: "secret",
          dailyLimit: 0,
          unlimitedDailyLimit: true,
          dailyGrabs: 0,
          priority: 1,
          enabled: true,
          movieCategories: null,
          tvCategories: null,
          protocol: "torrent",
        },
      ];
    });

    // Usage line on the card shows Unlimited · Synced from Prowlarr rather than a 1,000 budget.
    expect(await screen.findByText(/Unlimited · Synced from Prowlarr/, {}, WAIT)).toBeVisible();

    fireEvent.click(screen.getByRole("button", { name: "Edit Prowlarr / Unlimited" }));
    fireEvent.click(await screen.findByRole("button", { name: "More options" }, WAIT));

    const select = await screen.findByRole("button", { name: "Daily limit" });
    expect(select).toHaveTextContent("Unlimited");
    expect(screen.getByText("Synced from Prowlarr (Unlimited).")).toBeVisible();

    // Override locally to a custom number; provenance updates to Set on this indexer.
    await chooseDailyLimit("Custom daily limit");
    const dailyCapLabel = "Requests per day (searches and downloads)";
    const numberInput = (await screen.findByLabelText(dailyCapLabel)) as HTMLInputElement;
    fireEvent.change(numberInput, { target: { value: "250" } });
    expect(screen.getByText("Set on this indexer (Prowlarr: Unlimited).")).toBeVisible();

    // Switch to Unknown (Ether assumes 1,000) and back to Unlimited, then save.
    await chooseDailyLimit("Unknown (Ether assumes 1,000)");
    expect(screen.queryByLabelText(dailyCapLabel)).toBeNull();
    await chooseDailyLimit("Unlimited");
    fireEvent.click(screen.getByRole("button", { name: "Save indexer" }));

    await waitFor(() => expect(calls(app.fake, "PUT", "/config/indexers")).toHaveLength(1), WAIT);
    expect(app.fake.state.config.indexers?.[0]).toMatchObject({
      id: "prowlarr-1",
      dailyLimit: 0,
      unlimitedDailyLimit: true,
    });
  });

  it("locks Prowlarr Daily limit when locked by operator policy", async () => {
    renderApp("/sources/indexers", {
      bootstrap: { locked: ["prowlarr.dailyLimit"] },
    });
    fireEvent.click(await screen.findByRole("button", { name: /Add a source/ }, WAIT));
    fireEvent.click(await screen.findByRole("button", { name: /Prowlarr/ }));
    const dialog = await screen.findByRole("dialog", { name: "Import from Prowlarr" });
    expect(await within(dialog).findByRole("button", { name: "Daily limit" })).toBeDisabled();
  });

  it("shows Unlimited instead of a numeric budget in indexer usage details", () => {
    render(
      <IndexerUsageDetails
        period="today"
        usage={{
          id: "unlim-1",
          name: "Unlimited indexer",
          enabled: true,
          torrent: true,
          dailyLimit: 0,
          unlimitedDailyLimit: true,
          dailyGrabs: 0,
          today: { hits: 7, grabs: 2, purposes: [{ purpose: "playback", hits: 7, grabs: 2 }] },
          week: { hits: 42, grabs: 8, purposes: [] },
          month: { hits: 120, grabs: 15, purposes: [] },
          days: [],
        }}
      />,
    );
    expect(screen.getByText("7 API hits today · Unlimited")).toBeInTheDocument();
    expect(screen.queryByText(/1,000/)).toBeNull();
    expect(screen.getByText("2 downloads today · no daily limit set")).toBeInTheDocument();
  });
});
