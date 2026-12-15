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

  it("groups saved peers and can use a server separately", async () => {
    const { fake } = renderApp("/sources/usenet", {}, (f) => {
      const providers = f.state.config.usenet.providers!;
      providers.push({ ...providers[0]!, id: "p3", name: "Second news" });
    });
    const group = await screen.findByRole("group", { name: "Used together" }, WAIT);
    expect(within(group).getByRole("button", { name: "Edit Primary news" })).toBeVisible();
    expect(within(group).getByRole("button", { name: "Edit Second news" })).toBeVisible();
    fireEvent.click(within(group).getByRole("button", { name: "More options: Second news" }));
    fireEvent.click(await screen.findByRole("button", { name: "Use separately" }, WAIT));

    await waitFor(() => {
      expect(calls(fake, "PUT", "/config/usenet").at(-1)?.body).toMatchObject({
        providers: [
          { id: "p1", priority: 0 },
          { id: "p3", priority: 1 },
          { id: "p2", priority: 1 },
        ],
      });
      expect(screen.queryByRole("group", { name: "Used together" })).toBeNull();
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
    expect(within(dialog).queryByLabelText("Priority")).toBeNull();
  });
});
