import { render, screen, waitFor } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { WatchTogether } from "../pages/me/WatchTogether";

function stub(body: unknown, status = 200) {
  const fetchMock = vi.fn(
    async () =>
      new Response(JSON.stringify(body), {
        status,
        headers: { "Content-Type": "application/json" },
      }),
  );
  vi.stubGlobal("fetch", fetchMock);
  return fetchMock;
}

afterEach(() => {
  vi.unstubAllGlobals();
});

describe("Watch together on /ether/me", () => {
  it("links to Jellyfin Web and lists the open rooms", async () => {
    const fetchMock = stub({
      available: true,
      webUrl: "https://ether.example/jellyfin/web/",
      rooms: [{ name: "Movie night", state: "playing", members: 3 }],
    });
    render(<WatchTogether token="viewer-token" />);
    const link = await screen.findByRole("link", { name: "Open Jellyfin Web" });
    expect(link).toHaveAttribute("href", "https://ether.example/jellyfin/web/");
    expect(link).toHaveAttribute("target", "_blank");
    expect(screen.getByText("Movie night")).toBeInTheDocument();
    expect(screen.getByText("3 in the room")).toBeInTheDocument();
    const [url, init] = fetchMock.mock.calls[0] as unknown as [string, RequestInit];
    expect(url).toBe("/ether/api/me/watch-together");
    expect((init.headers as Record<string, string>).Authorization).toBe("Bearer viewer-token");
  });

  it("says when no room is open", async () => {
    stub({ available: true, webUrl: "https://ether.example/jellyfin/web/", rooms: [] });
    render(<WatchTogether token="viewer-token" />);
    expect(await screen.findByText("No rooms are open right now.")).toBeInTheDocument();
  });

  it("clears the room list when the signed-in viewer changes", async () => {
    const first = stub({
      available: true,
      webUrl: "https://ether.example/jellyfin/web/",
      rooms: [{ name: "Movie night", state: "playing", members: 3 }],
    });
    const { rerender } = render(<WatchTogether token="first-viewer" />);
    expect(await screen.findByText("Movie night")).toBeInTheDocument();
    first.mockImplementation(() => new Promise<Response>(() => {}));
    rerender(<WatchTogether token="second-viewer" />);
    expect(screen.queryByText("Movie night")).not.toBeInTheDocument();
  });

  it("stays hidden without Jellyfin, with an unsafe link, or on an error", async () => {
    for (const [body, status] of [
      [{ available: false, rooms: [] }, 200],
      [{ available: true, webUrl: "javascript:alert(1)", rooms: [] }, 200],
      [{ available: true, webUrl: "https://viewer:secret@ether.example/web/", rooms: [] }, 200],
      [{ error: { code: "unauthorized" } }, 401],
    ] as const) {
      const fetchMock = stub(body, status);
      const { container, unmount } = render(<WatchTogether token="viewer-token" />);
      await waitFor(() => expect(fetchMock).toHaveBeenCalled());
      await Promise.resolve();
      expect(container).toBeEmptyDOMElement();
      unmount();
      vi.unstubAllGlobals();
    }
  });
});
