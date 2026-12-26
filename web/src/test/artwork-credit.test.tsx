import { render, screen } from "@testing-library/react";
import { describe, expect, it, vi } from "vitest";
import { Artwork } from "../components/Artwork";

describe("Console owner artwork credits", () => {
  it("credits and contains a MediUX poster and clears its credit when an upload replaces it", async () => {
    const applied = "/ether/api/catalog/title/177/manual-artwork/poster";
    const legacy = applied + "?refresh=1";
    const replacement = applied + "?refresh=2";
    const fetch = vi.fn(async (input: string) => {
      const headers = new Headers({ "Content-Type": "image/png" });
      if (input === applied || input === legacy) headers.set("X-Ether-Mediux-Artwork", "1");
      if (input === applied) headers.set("X-Ether-Mediux-Creator", "OriginalArtist");
      return new Response("fixture", { headers });
    });
    vi.stubGlobal("fetch", fetch);
    const { rerender } = render(
      <Artwork src={applied} alt="Poster" eager imgClassName="object-cover" />,
    );
    expect(await screen.findByText("by OriginalArtist")).toBeVisible();
    expect(screen.getByRole("img", { name: "Poster" })).toHaveClass("object-contain");
    expect(fetch).toHaveBeenCalledTimes(1);

    rerender(<Artwork src={legacy} alt="Uncredited poster" eager />);
    expect(screen.queryByText("by OriginalArtist")).toBeNull();
    expect(await screen.findByRole("img", { name: "Uncredited poster" })).toHaveClass(
      "object-contain",
    );

    rerender(<Artwork src={replacement} alt="New poster" eager />);
    expect(screen.queryByText("by OriginalArtist")).toBeNull();
    expect(await screen.findByRole("img", { name: "New poster" })).toHaveClass("object-cover");
    expect(fetch).toHaveBeenCalledTimes(3);
  });

  it("keeps ordinary catalogue artwork on its existing native image path", () => {
    const fetch = vi.fn();
    vi.stubGlobal("fetch", fetch);
    render(<Artwork src="/ether/api/image?path=/ordinary.jpg" alt="Ordinary poster" eager />);
    expect(screen.getByRole("img", { name: "Ordinary poster" })).toHaveClass("object-cover");
    expect(fetch).not.toHaveBeenCalled();
  });
});
