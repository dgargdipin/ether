import { fireEvent, screen, waitFor, within } from "@testing-library/react";
import { describe, expect, it } from "vitest";
import { renderApp } from "./harness";

const WAIT = { timeout: 4000 };
const GiB = 1024 ** 3;
const MiB = 1024 ** 2;

describe("Preloading preset line", () => {
  it("names the saved preset, turns to Custom policy after an edit, and opens the chooser", async () => {
    const { fake } = renderApp("/cache/preloading", {}, (f) => {
      Object.assign(f.state.config.cache, {
        preloadEnabled: false,
        preloadBudgetBytes: 0,
        mode: "adaptive",
        budgetBytes: 32 * GiB,
        retentionDays: 7,
        replayBoostHours: 12,
        detailBytes: 8 * MiB,
        detailWarmup: "on",
        disableSpeculation: false,
        prefetchNextEpisode: true,
        keepInProgressWarm: false,
        prefetchBytes: 32 * MiB,
      });
    });
    const line = await screen.findByTestId("cache-preset-line", {}, WAIT);
    expect(within(line).getByText("Everyday")).toBeInTheDocument();
    expect(
      within(line).getByText("The next episode starts quickly for a normal household."),
    ).toBeInTheDocument();

    fireEvent.click(await screen.findByRole("switch", { name: "Prepare the next episode" }, WAIT));
    fireEvent.click(screen.getByRole("button", { name: "Save changes" }));
    await waitFor(() => expect(fake.state.config.cache.prefetchNextEpisode).toBe(false));
    expect(
      await within(screen.getByTestId("cache-preset-line")).findByText("Custom policy", {}, WAIT),
    ).toBeInTheDocument();

    fireEvent.click(
      within(screen.getByTestId("cache-preset-line")).getByRole("button", {
        name: "Change preset",
      }),
    );
    expect(await screen.findByRole("button", { name: /No disk cache/ }, WAIT)).toBeInTheDocument();
  });
});
