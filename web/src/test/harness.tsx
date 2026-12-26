import { act, fireEvent, render, screen, within } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { vi } from "vitest";
import App from "../App";
import { createFakeServer, type FakeOptions } from "../mock/server";

/** Render the whole app at `path` against a fresh in-memory fake backend. */
export function renderApp(
  path: string,
  opts: FakeOptions = {},
  setup?: (fake: ReturnType<typeof createFakeServer>) => void,
) {
  // Tests about other pages start with no open problems, so the header pill
  // shows the health verdict they assert on.
  const fake = createFakeServer({ problemsEmpty: true, ...opts });
  setup?.(fake);
  vi.stubGlobal("fetch", vi.fn(fake.fetch));
  const utils = render(
    <MemoryRouter initialEntries={[path]}>
      <App />
    </MemoryRouter>,
  );
  return { ...utils, fake };
}

/**
 * Retry `assert` until it passes. Fake timers advance the clock 25 ms a step,
 * up to `fakeMs` in all (the visibility draft debounce, a polling interval).
 * Real timers yield one macrotask and jump the animation clock, so a drawer
 * spring finishes without a wall-clock budget.
 */
export async function settleUi(assert: () => void, { fakeMs = 1000 }: { fakeMs?: number } = {}) {
  let last: unknown = new Error("settleUi assertion did not pass");
  const fake = vi.isFakeTimers();
  const steps = fake ? Math.ceil(fakeMs / 25) : 100;
  let clock = fake ? 0 : Date.now();
  const now = fake ? null : vi.spyOn(performance, "now").mockImplementation(() => clock);
  try {
    for (let i = 0; i < steps; i++) {
      try {
        assert();
        return;
      } catch (err) {
        last = err;
        if (!fake) clock += 250;
        await act(async () => {
          if (fake) await vi.advanceTimersByTimeAsync(25);
          else await new Promise((resolve) => setTimeout(resolve, 0));
        });
      }
    }
  } finally {
    now?.mockRestore();
  }
  throw last;
}

/** Open one of the open tab's own tabs: they are a menu on that tab, in the page header. */
export async function openSection(name: string, sections?: string) {
  const tab = (await screen.findAllByRole("tab", { selected: true })).find(
    (el) => el.getAttribute("aria-haspopup") === "menu",
  );
  if (!tab) throw new Error("The open tab has no tabs of its own");
  fireEvent.click(tab);
  const menu = await screen.findByRole("menu", sections ? { name: sections } : {});
  fireEvent.click(within(menu).getByRole("menuitemradio", { name }));
  // Drawers ignore Escape until the menu has faded out.
  await settleUi(() => {
    if (menu.isConnected) throw new Error("The menu is still closing");
  });
}

/** Requests the app made, optionally filtered by method and path prefix. */
export function calls(
  fake: ReturnType<typeof createFakeServer>,
  method: string,
  pathPrefix: string,
) {
  return fake.state.calls.filter((c) => c.method === method && c.path.startsWith(pathPrefix));
}
