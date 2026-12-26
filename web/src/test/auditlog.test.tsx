import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { afterEach, describe, expect, it, vi } from "vitest";
import { setToken } from "../lib/api";
import AuditLog from "../pages/AuditLog";

afterEach(() => {
  cleanup();
  setToken("");
  vi.unstubAllGlobals();
});

const entry = (id: number, category: string, label: string, extra = {}) => ({
  id,
  at: "2026-12-07T10:00:00Z",
  category,
  action: label,
  label,
  ...extra,
});

function stubAuditLog() {
  const urls: string[] = [];
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: RequestInfo | URL) => {
      const url = new URL(String(input), "http://ether.test");
      urls.push(url.pathname + url.search);
      const before = url.searchParams.get("before");
      const body = before
        ? { entries: [entry(1, "auth", "Sign-in failed")], categories: [] }
        : {
            entries: [
              entry(3, "console", "Config", {
                action: "PUT config",
                target: "server",
                status: 200,
              }),
              entry(2, "plugin", "Plugin installed", {
                action: "plugin.package.installed",
                details: { version: "2.0.2" },
              }),
              entry(4, "playback", "Playback stopped", {
                action: "playback.session.stopped",
                details: { stopReason: "failed_start" },
              }),
              entry(5, "playback", "Playback stopped", {
                action: "playback.session.stopped",
              }),
              entry(6, "system", "Server Started", { action: "system.server.started" }),
            ],
            next: 2,
            categories: [
              { category: "auth", count: 1 },
              { category: "console", count: 1 },
              { category: "plugin", count: 1 },
            ],
          };
      return new Response(JSON.stringify(body), {
        headers: { "Content-Type": "application/json" },
      });
    }),
  );
  return urls;
}

describe("Audit log", () => {
  it("lists entries, filters by category, searches and pages", async () => {
    setToken("ether-admin-auditlog");
    const urls = stubAuditLog();
    render(
      <MemoryRouter>
        <AuditLog />
      </MemoryRouter>,
    );
    expect(await screen.findByText("Config")).toBeTruthy();
    expect(screen.getByText("Changed")).toBeTruthy();

    fireEvent.click(screen.getByRole("button", { name: "Category" }));
    fireEvent.click(await screen.findByRole("menuitemcheckbox", { name: /Console changes/ }));
    await waitFor(() => expect(urls.some((u) => u.includes("category=console"))).toBe(true));
    fireEvent.click(screen.getByRole("menuitemcheckbox", { name: /Sign-ins/ }));
    await waitFor(() => expect(urls.some((u) => u.includes("category=console%2Cauth"))).toBe(true));

    fireEvent.change(screen.getByRole("searchbox", { name: "Search the audit log" }), {
      target: { value: "seasonal" },
    });
    await waitFor(() => expect(urls.some((u) => u.includes("q=seasonal"))).toBe(true));

    fireEvent.click(await screen.findByRole("button", { name: "Load more" }));
    expect(await screen.findByText("Sign-in failed")).toBeTruthy();
    expect(urls.some((u) => u.includes("before=2"))).toBe(true);
  });

  it("opens a drawer with the entry’s masked details", async () => {
    setToken("ether-admin-auditlog");
    stubAuditLog();
    render(
      <MemoryRouter>
        <AuditLog />
      </MemoryRouter>,
    );
    fireEvent.click(await screen.findByText("Plugin installed"));
    const drawer = await screen.findByRole("dialog", { name: "Plugin installed" });
    expect(within(drawer).getByText(/"version": "2.0.2"/)).toBeTruthy();
    expect(within(screen.getByRole("table")).queryByText(/"version": "2.0.2"/)).toBeNull();
  });

  it("labels failed starts and server starts in the table and drawer", async () => {
    setToken("ether-admin-auditlog");
    stubAuditLog();
    render(
      <MemoryRouter>
        <AuditLog />
      </MemoryRouter>,
    );
    const failedStart = await screen.findByRole("button", { name: "Playback didn't start" });
    expect(screen.getByRole("button", { name: "Playback stopped" })).toBeTruthy();
    expect(screen.getByRole("button", { name: "Server started" })).toBeTruthy();
    fireEvent.click(failedStart);
    expect(await screen.findByRole("dialog", { name: "Playback didn't start" })).toBeTruthy();
  });
});
