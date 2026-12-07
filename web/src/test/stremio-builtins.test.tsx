import { fireEvent, screen } from "@testing-library/react";
import { describe, expect, it } from "vitest";
import { renderApp } from "./harness";

describe("Stremio built-ins", () => {
  it("has no Add subtitle provider entry on Integrations", async () => {
    renderApp("/services/overview");
    expect(await screen.findByRole("region", { name: "Subtitle providers" })).toBeVisible();
    expect(screen.queryByRole("button", { name: "Add subtitle provider" })).toBeNull();
  });

  it("adds a Live TV plugin through the shared plugin drawer", async () => {
    renderApp("/livetv");
    fireEvent.click(await screen.findByRole("button", { name: "Add" }));
    fireEvent.click(await screen.findByRole("menuitem", { name: /Stremio plugin/ }));
    expect(await screen.findByText("Install link")).toBeInTheDocument();
    expect(screen.getByPlaceholderText("https://… /manifest.json")).toBeInTheDocument();
    expect(screen.queryByLabelText("Plugin URL")).not.toBeInTheDocument();
  });
});
