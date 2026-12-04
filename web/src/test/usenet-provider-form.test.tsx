import { fireEvent, screen, waitFor, within } from "@testing-library/react";
import { describe, expect, it } from "vitest";
import { calls, renderApp } from "./harness";

const WAIT = { timeout: 4000 };

describe("Sources › Usenet provider form", () => {
  it("exposes Connections directly when editing a provider and saves updates", async () => {
    const { fake } = renderApp("/sources/usenet");
    const editBtn = await screen.findByRole("button", { name: "Edit Primary news" }, WAIT);
    fireEvent.click(editBtn);

    const dialog = await screen.findByRole("dialog", {}, WAIT);
    const connInput = within(dialog).getByLabelText("Connections") as HTMLInputElement;
    expect(connInput).toBeVisible();
    expect(connInput.value).toBe(String(fake.state.config.usenet.providers?.[0]?.connections));

    fireEvent.change(connInput, { target: { value: "35" } });
    fireEvent.click(within(dialog).getByRole("button", { name: "Save" }));

    await waitFor(() => {
      const puts = calls(fake, "PUT", "/config/usenet");
      expect(puts.length).toBeGreaterThan(0);
      const body = puts.at(-1)?.body as { providers?: Array<{ connections?: number }> };
      expect(body.providers?.[0]?.connections).toBe(35);
    }, WAIT);
  });

  it("exposes Connections directly when adding a new provider", async () => {
    renderApp("/sources/usenet");
    const addBtn = await screen.findByRole("button", { name: "Add a Usenet provider" }, WAIT);
    fireEvent.click(addBtn);

    const dialog = await screen.findByRole("dialog", {}, WAIT);
    const connInput = within(dialog).getByLabelText("Connections") as HTMLInputElement;
    expect(connInput).toBeVisible();
    expect(connInput.value).toBe("20");
  });
});
