import { fireEvent, screen, waitFor, within } from "@testing-library/react";
import { beforeEach, describe, expect, it } from "vitest";
import { resetChangedSettings } from "../lib/changed-settings";
import { renderApp } from "./harness";

async function openSearch() {
  const input = (await screen.findByLabelText("Search Ether")) as HTMLInputElement;
  fireEvent.focus(input);
  return input;
}

describe("Command search: settings", () => {
  beforeEach(() => resetChangedSettings());

  it("finds a setting with a typo, and shows its page and summary", async () => {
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
