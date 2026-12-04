import { cleanup, fireEvent, screen, waitFor } from "@testing-library/react";
import { afterEach, describe, expect, it } from "vitest";
import { calls, renderApp } from "./harness";

afterEach(cleanup);

const WAIT = { timeout: 4000 };

describe("Newznab indexer request timeout field", () => {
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
  });
});
