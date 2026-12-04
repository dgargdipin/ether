import { fireEvent, render, screen } from "@testing-library/react";
import { expect, it } from "vitest";
import { MetadataCatalogue } from "../pages/settings/MetadataCatalogue";

function renderTvdb(fromEnvironment: boolean) {
  render(
    <MetadataCatalogue
      source="tvdb"
      identity={{ id: "tvdb", name: "TheTVDB" }}
      storedKey=""
      bundled={false}
      fromEnvironment={fromEnvironment}
      enabled={fromEnvironment}
      onSetEnabled={async () => {}}
      locked={false}
      onSave={async () => {}}
    />,
  );
}

it("locks the TheTVDB key when ETHER_TVDB_API_KEY sets it", () => {
  renderTvdb(true);
  expect(screen.getByText("On")).toBeVisible();
  fireEvent.click(screen.getByRole("button", { name: /Manage TheTVDB/ }));
  expect(screen.getByText(/Set by the ETHER_TVDB_API_KEY environment variable/)).toBeVisible();
  expect(screen.getByLabelText("TheTVDB API key")).toBeDisabled();
  expect(screen.getByRole("button", { name: /test/i })).toBeEnabled();
  expect(screen.queryByText("Saving an empty key disconnects this source.")).toBeNull();
});

it("keeps the TheTVDB key editable without the environment variable", () => {
  renderTvdb(false);
  fireEvent.click(screen.getByRole("button", { name: /Set up TheTVDB/ }));
  expect(screen.queryByText(/ETHER_TVDB_API_KEY/)).toBeNull();
  expect(screen.getByLabelText("TheTVDB API key")).toBeEnabled();
});
