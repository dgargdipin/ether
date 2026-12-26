import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { openSection } from "./harness";
import { DomainPage } from "../components/layout";
import { MemoryRouter, Route, Routes } from "react-router-dom";
import { afterEach, describe, expect, it, vi } from "vitest";
import { setToken } from "../lib/api";
import { ADMIN_ROUTES, adminsCanOpen, type AdminsSession } from "../lib/admins";
import Admins from "../pages/viewers/Administrators";

afterEach(() => {
  cleanup();
  setToken("");
  vi.unstubAllGlobals();
});

const session = (permissions: string[], fullAccess = false): AdminsSession => ({
  id: 2,
  name: "Sam",
  role: { id: 1, name: "Activity viewer", permissions, fullAccess, members: 1 },
});

describe("admins sidebar", () => {
  it("shows the owner and administrators with full access everything", () => {
    expect(adminsCanOpen(null, ADMIN_ROUTES, "/server")).toBe(true);
    expect(adminsCanOpen(session([], true), ADMIN_ROUTES, "/server")).toBe(true);
  });
  it("shows an administrator only their areas", () => {
    const limited = session(["viewers.view", "logs.view"]);
    expect(adminsCanOpen(limited, ADMIN_ROUTES, "/")).toBe(true);
    expect(adminsCanOpen(limited, ADMIN_ROUTES, "/viewers")).toBe(true);
    expect(adminsCanOpen(limited, ADMIN_ROUTES, "/problems")).toBe(true);
    expect(adminsCanOpen(limited, ADMIN_ROUTES, "/maintenance")).toBe(false);
    expect(adminsCanOpen(limited, ADMIN_ROUTES, "/server")).toBe(false);
    expect(adminsCanOpen(limited, ADMIN_ROUTES, "/plugins")).toBe(false);
  });
});

describe("Admins page", () => {
  it("shows one list per tab and saves a role with a whole group checked", async () => {
    setToken("ether-admin-admins");
    const sent: { method: string; url: string; body?: unknown }[] = [];
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const url = String(input);
        const method = init?.method ?? "GET";
        sent.push({ method, url, body: init?.body ? JSON.parse(String(init.body)) : undefined });
        let body: unknown = { ok: true };
        if (url.endsWith("/admins") && method === "GET")
          body = {
            roles: [{ id: 1, name: "Activity viewer", permissions: ["viewers.view"], members: 1 }],
            members: [{ userId: 2, roleId: 1, name: "Sam", addedAt: "2026-12-07T10:00:00Z" }],
            viewers: [{ id: 3, name: "Jordan" }],
            catalog: [
              { key: "activity", permissions: ["activity.view", "activity.control"], routes: [] },
              { key: "viewers", permissions: ["viewers.view", "viewers.manage"], routes: [] },
            ],
            self: { owner: true },
          };
        if (url.endsWith("/users")) body = { users: [] };
        return new Response(JSON.stringify(body), {
          headers: { "Content-Type": "application/json" },
        });
      }),
    );
    render(
      <MemoryRouter initialEntries={["/viewers/admins"]}>
        <Routes>
          <Route
            path="/viewers/admins/:tab?"
            element={
              <DomainPage
                title="Viewers"
                base="/viewers"
                active="admins"
                tabs={[
                  { key: "people", label: "People" },
                  { key: "admins", label: "Administrators" },
                ]}
              >
                <Admins />
              </DomainPage>
            }
          />
        </Routes>
      </MemoryRouter>,
    );
    expect(await screen.findByText("Sam")).toBeTruthy();
    expect(screen.getByRole("region", { name: "Members" })).toBeTruthy();
    expect(screen.queryByRole("region", { name: "Roles" })).toBeNull();
    expect(screen.queryByRole("button", { name: "New role" })).toBeNull();
    expect(screen.queryByRole("button", { name: "Viewer" })).toBeNull();
    fireEvent.click(screen.getByRole("button", { name: "Add administrator" }));
    const memberDrawer = within(await screen.findByRole("dialog"));
    expect(memberDrawer.getByRole("button", { name: "Viewer" })).toBeTruthy();
    expect(memberDrawer.getByRole("button", { name: "Role" })).toBeTruthy();
    expect(memberDrawer.getByRole("button", { name: "Save" })).toBeDisabled();
    fireEvent.click(memberDrawer.getByRole("button", { name: "Cancel" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());

    await openSection("Roles", "Administrators sections");
    expect(await screen.findByRole("region", { name: "Roles" })).toBeTruthy();
    expect(screen.queryByRole("region", { name: "Members" })).toBeNull();
    expect(screen.queryByRole("button", { name: "Add administrator" })).toBeNull();
    fireEvent.click(screen.getByRole("button", { name: "New role" }));
    const dialog = await screen.findByRole("dialog");
    fireEvent.change(within(dialog).getByRole("textbox"), { target: { value: "Helpers" } });
    for (const [group, changeLabel] of [
      ["Activity", "Stop and manage streams"],
      ["Viewers", "Change"],
    ] as const) {
      const permissions = within(within(dialog).getByRole("group", { name: new RegExp(group) }));
      const view = permissions.getByRole("checkbox", { name: "View" });
      const change = permissions.getByRole("checkbox", { name: changeLabel });
      fireEvent.click(change);
      expect(view).toBeChecked();
      expect(change).toBeChecked();
      fireEvent.click(view);
      expect(view).not.toBeChecked();
      expect(change).not.toBeChecked();
    }
    const all = within(dialog).getByRole("checkbox", { name: "All of Activity" });
    fireEvent.click(all);
    expect((all as HTMLInputElement).checked).toBe(true);
    fireEvent.click(within(dialog).getByRole("button", { name: "Save" }));
    await waitFor(() =>
      expect(
        sent.find((s) => s.method === "POST" && s.url.endsWith("/admins/roles"))?.body,
      ).toMatchObject({
        name: "Helpers",
        fullAccess: false,
        permissions: ["activity.control", "activity.view"],
      }),
    );
  });
});
