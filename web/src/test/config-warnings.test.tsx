import { act, fireEvent, screen, within } from "@testing-library/react";
import { describe, expect, it } from "vitest";
import { api, ApiError } from "../lib/api";
import { computeHealth } from "../lib/health";
import { installStaleConfig, staleDebridgeProblem } from "../mock/config-warnings";
import { renderApp } from "./harness";

describe("config field feedback", () => {
  it("shows a saved warning on its page and opens the provider editor", async () => {
    renderApp("/sources/debrid", {}, installStaleConfig);
    const heading = await screen.findByText("Saved settings need attention");
    const warning = heading.closest('[data-slot="alert"]') ?? heading.parentElement!;
    const pageTitle = screen.getByRole("heading", { level: 1, name: "Sources" });
    const content = await screen.findByRole("region", { name: "Debrid providers" });
    expect(pageTitle.compareDocumentPosition(warning)).toBe(Node.DOCUMENT_POSITION_FOLLOWING);
    expect(warning.compareDocumentPosition(content)).toBe(Node.DOCUMENT_POSITION_FOLLOWING);
    const link = within(warning as HTMLElement).getByRole("link", {
      name: "Old Debridge · Service address",
    });
    expect(link).toHaveAttribute("href", "/sources/debrid?provider=0#setting=s=debrid-baseUrl");
    expect(warning).toHaveTextContent("This service requires an address.");
    fireEvent.click(link);
    expect(await screen.findByRole("dialog", { name: "Old Debridge" })).toBeVisible();
  });

  it("shows actionable save errors even when the caller discards the exception", async () => {
    renderApp("/sources/debrid", {}, installStaleConfig);
    await screen.findByText("Saved settings need attention");
    await act(async () => {
      await expect(api.putSection("debrid", { cachedOnly: false })).rejects.toBeInstanceOf(
        ApiError,
      );
    });
    const title = await screen.findByText("Please fix the highlighted fields");
    expect(title.parentElement).toHaveTextContent("This service requires an address.");
    expect(
      await screen.findAllByRole("link", { name: "Old Debridge · Service address" }),
    ).toHaveLength(2);
  });

  it("reports saved warnings in the existing health items", () => {
    expect(
      computeHealth({}, new Date(), { configWarnings: [staleDebridgeProblem] }),
    ).toContainEqual(
      expect.objectContaining({
        id: "configuration",
        level: "warn",
        href: "/sources/debrid?provider=0#setting=s=debrid-baseUrl",
        details: ["Old Debridge · Service address — This service requires an address."],
      }),
    );
  });
});
