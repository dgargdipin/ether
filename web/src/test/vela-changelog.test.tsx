import { fireEvent, render, screen } from "@testing-library/react";
import { describe, expect, it, vi } from "vitest";
import { VelaDistribution } from "../pages/apps/VelaDistribution";

describe("Vela changelog", () => {
  it("opens the release-notes drawer for the available version", async () => {
    const status = {
      installed: true,
      installedVersion: "0.1.41",
      availableVersion: "0.1.42",
      rollbackAvailable: false,
      busy: false,
      phase: "",
      downloaded: 0,
      total: 0,
    };
    const fetch = vi.fn(async (input: string, init?: RequestInit) => {
      if (input.includes("/vela/notes")) {
        expect(JSON.parse(String(init?.body))).toEqual({ version: "0.1.42" });
        return new Response(
          JSON.stringify({
            version: "0.1.42",
            markdown: "## Player\n\n- Faster startup",
            notesUrl: "https://github.com/braedonsaunders/vela/releases/tag/v0.1.42",
            published: "2026-11-01T12:00:00Z",
          }),
        );
      }
      return new Response(JSON.stringify(status));
    });
    vi.stubGlobal("fetch", fetch);
    render(<VelaDistribution />);

    fireEvent.click(await screen.findByRole("button", { name: "Changelog" }));
    expect(await screen.findByText("Release notes for v0.1.42")).toBeInTheDocument();
    expect(await screen.findByRole("heading", { name: "Player" })).toBeInTheDocument();
    expect(screen.getByText(/Published/)).toBeInTheDocument();
    expect(screen.getByRole("link", { name: "Release notes on GitHub" })).toHaveAttribute(
      "href",
      "https://github.com/braedonsaunders/vela/releases/tag/v0.1.42",
    );
  });
});
