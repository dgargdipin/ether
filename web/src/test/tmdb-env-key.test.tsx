import { render, screen } from "@testing-library/react";
import { expect, it } from "vitest";
import { TmdbCatalogueSettings } from "../pages/settings/TmdbCatalogueSettings";

function renderSettings(fromEnvironment: boolean) {
  render(
    <TmdbCatalogueSettings
      active={false}
      configured
      bundled={false}
      fromEnvironment={fromEnvironment}
      disabled={false}
      draft={{ tmdbKey: "" }}
      onChange={() => {}}
      errors={{}}
    />,
  );
}

it("locks the TMDB key input when ETHER_TMDB_API_KEY sets the key", () => {
  renderSettings(true);
  expect(screen.getByText(/Set by the ETHER_TMDB_API_KEY environment variable/)).toBeVisible();
  expect(screen.getByLabelText("TMDB API key")).toBeDisabled();
  expect(screen.getByRole("button", { name: /test/i })).toBeEnabled();
});

it("keeps the TMDB key editable without the environment variable", () => {
  renderSettings(false);
  expect(screen.queryByText(/ETHER_TMDB_API_KEY/)).toBeNull();
  expect(screen.getByLabelText("TMDB API key")).toBeEnabled();
});
