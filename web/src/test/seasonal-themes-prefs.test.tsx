import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { SEASON_CHANGED } from "../components/SeasonLayer";
import { SeasonalThemes } from "../pages/me/SeasonalThemes";

const WAIT = { timeout: 4000 };

afterEach(() => vi.unstubAllGlobals());

const choices = [
  {
    key: "p/halloween",
    pluginId: "p",
    id: "halloween",
    name: "Halloween",
    accent: "#ff7518",
    active: false,
  },
  { key: "p/christmas", pluginId: "p", id: "christmas", name: "Christmas", active: true },
];

function stub(state: { allOff: boolean; off: string[] }) {
  const fetchMock = vi.fn(async (_url: string, init?: RequestInit) => {
    if (init?.method === "PUT") Object.assign(state, JSON.parse(String(init.body)));
    return new Response(JSON.stringify({ ...state, choices, season: null }), { status: 200 });
  });
  vi.stubGlobal("fetch", fetchMock);
  return fetchMock;
}

describe("SeasonalThemes", () => {
  it("switches one occasion off and tells the layer", async () => {
    const fetchMock = stub({ allOff: false, off: [] });
    const changed = vi.fn();
    window.addEventListener(SEASON_CHANGED, changed);
    render(<SeasonalThemes token="viewer-token" />);
    const christmas = await screen.findByRole("checkbox", { name: /Christmas/ }, WAIT);
    expect(christmas).toBeChecked();
    fireEvent.click(christmas);
    await waitFor(
      () => expect(screen.getByRole("checkbox", { name: /Christmas/ })).not.toBeChecked(),
      WAIT,
    );
    const put = fetchMock.mock.calls.find(([, init]) => init?.method === "PUT")!;
    expect(put[0]).toBe("/ether/api/me/season/prefs");
    expect(JSON.parse(String(put[1]!.body))).toEqual({ allOff: false, off: ["p/christmas"] });
    expect(changed).toHaveBeenCalled();
    window.removeEventListener(SEASON_CHANGED, changed);
  });

  it("turns every theme off and hides the list", async () => {
    stub({ allOff: false, off: [] });
    render(<SeasonalThemes token="viewer-token" />);
    fireEvent.click(await screen.findByRole("switch", { name: "Show seasonal themes" }, WAIT));
    await waitFor(
      () => expect(screen.queryByRole("checkbox", { name: /Halloween/ })).toBeNull(),
      WAIT,
    );
  });

  it("shows nothing when no plugin lets viewers choose", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn(
        async () =>
          new Response(JSON.stringify({ allOff: false, off: [], choices: [] }), { status: 200 }),
      ),
    );
    const { container } = render(<SeasonalThemes token="viewer-token" />);
    await new Promise((r) => setTimeout(r, 50));
    expect(container.textContent).toBe("");
  });

  it("keeps a locked occasion on, even with every theme off", async () => {
    const locked = {
      key: "p/mascot",
      pluginId: "p",
      id: "mascot",
      name: "Mascot",
      active: true,
      locked: true,
    };
    vi.stubGlobal(
      "fetch",
      vi.fn(
        async () =>
          new Response(
            JSON.stringify({ allOff: true, off: ["p/mascot"], choices: [...choices, locked] }),
            {
              status: 200,
            },
          ),
      ),
    );
    render(<SeasonalThemes token="viewer-token" />);
    const box = await screen.findByRole("checkbox", { name: /Mascot/ }, WAIT);
    expect(box).toBeChecked();
    expect(box).toBeDisabled();
    expect(screen.getByText("Always on")).toBeInTheDocument();
    expect(screen.queryByRole("checkbox", { name: /Halloween/ })).toBeNull();
  });
});
