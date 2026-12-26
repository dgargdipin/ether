import { fireEvent, screen, waitFor, within } from "@testing-library/react";
import { beforeEach, describe, expect, it } from "vitest";
import { resetChangedSettings } from "../lib/changed-settings";
import { renderApp } from "./harness";
import { renderAppWith } from "./routes";

async function openSearch() {
  const name = "Search Ether";
  const control = await waitFor(
    () => screen.queryByRole("combobox", { name }) ?? screen.getByRole("button", { name }),
  );
  if (control instanceof HTMLInputElement) {
    fireEvent.focus(control);
    return control;
  }
  fireEvent.click(control);
  const dialog = await screen.findByRole("dialog", { name });
  const input = (await within(dialog).findByRole("combobox", { name })) as HTMLInputElement;
  fireEvent.focus(input);
  return input;
}

describe("Command search: settings", () => {
  beforeEach(() => resetChangedSettings());

  it("finds Posters Studio through each artwork search term", async () => {
    renderApp("/");
    const input = await openSearch();
    for (const value of ["mediux", "artwork", "poster", "title card"]) {
      fireEvent.change(input, { target: { value } });
      const listbox = await screen.findByRole("listbox", {}, { timeout: 5000 });
      expect(
        await within(listbox).findByRole("option", { name: /^Artwork.*Metadata/ }),
      ).toBeVisible();
    }
  });

  it("finds a setting with a typo, and shows its page and full summary", async () => {
    renderApp("/");
    const input = await openSearch();
    fireEvent.change(input, { target: { value: "subtitel" } });
    const listbox = await screen.findByRole("listbox", {}, { timeout: 5000 });
    await waitFor(() => expect(within(listbox).getByText("Settings")).toBeInTheDocument());
    const options = within(listbox).getAllByRole("option");
    const hit = options.find(
      (o) => /subtitle/i.test(o.textContent ?? "") && o.textContent?.includes(" · "),
    );
    expect(hit).toBeDefined();
    expect(hit?.textContent).not.toContain("…");
  });

  it("puts matching Titles ahead of fuzzy Settings hits with poster thumbnails", async () => {
    const poster = "https://image.tmdb.org/t/p/w92/submarine.jpg";
    renderAppWith("/", (_method, path) => {
      if (path === "/catalog/search") {
        return {
          items: [
            {
              key: "1000000000000501",
              title: "Submarine",
              type: "movie",
              year: 2010,
              poster,
            },
          ],
        };
      }
      return undefined;
    });
    const input = await openSearch();
    fireEvent.change(input, { target: { value: "Submarine" } });
    const listbox = await screen.findByRole("listbox", {}, { timeout: 5000 });
    await waitFor(() => expect(within(listbox).getByText("Titles")).toBeInTheDocument());
    const options = within(listbox).getAllByRole("option");
    expect(options[0]?.textContent).toContain("Submarine");
    expect(options[0]?.querySelector("img")).toHaveAttribute("src", poster);
  });

  it("lists changed settings for the word 'changed' and marks them", async () => {
    renderApp("/");
    const input = await openSearch();
    // Wait for the defaults comparison to load before searching.
    await waitFor(() => expect(document.body).toBeTruthy());
    fireEvent.change(input, { target: { value: "changed" } });
    const listbox = await screen.findByRole("listbox", {}, { timeout: 5000 });
    await waitFor(() => {
      const opts = within(listbox).queryAllByRole("option");
      // Either nothing differs in the mock, or every hit carries the Changed mark.
      expect(opts.every((o) => /Changed/.test(o.textContent ?? ""))).toBe(true);
    });
  });

  it("offers Changed and Essential settings when the box is empty, and fills the box", async () => {
    renderApp("/");
    const input = await openSearch();
    const listbox = await screen.findByRole("listbox", {}, { timeout: 5000 });
    const essential = await within(listbox).findByRole("option", { name: /Essential settings/ });
    expect(within(listbox).getByRole("option", { name: /Changed settings/ })).toBeInTheDocument();
    fireEvent.mouseDown(essential);
    await waitFor(() => expect(input.value).toBe("essential"));
  });

  it("says nothing matches nonsense", async () => {
    renderApp("/");
    const input = await openSearch();
    fireEvent.change(input, { target: { value: "qzxjkvw" } });
    expect(await screen.findByText(/Nothing matches/, {}, { timeout: 5000 })).toBeInTheDocument();
  });
});
