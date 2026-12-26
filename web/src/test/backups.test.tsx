import { ConfirmRoot } from "@braedonsaunders/appkit-ui";
import { act, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { describe, expect, it, vi } from "vitest";
import { MemoryRouter } from "react-router-dom";
import { DatabaseRecovery } from "../pages/settings/DatabaseRecovery";
import { setToken } from "../lib/api";
import { formatDateTime } from "../lib/format";
import { Backups } from "../pages/settings/Backups";
import { ViewerImports } from "../pages/viewers/ViewerImports";

function backend() {
  const calls: { url: string; init?: RequestInit }[] = [];
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      calls.push({ url, init });
      let data: unknown = {};
      if (url.endsWith("/plex-servers"))
        data = [{ id: 1, name: "Source Plex", url: "http://source.example:32400" }];
      if (url.endsWith("/users"))
        data = {
          users: [
            { id: 7, title: "Sam" },
            { id: 12, title: "Alex" },
          ],
        };
      if (url.endsWith("/adoption/backups/"))
        data = {
          snapshots: [
            { name: "ether-2026-10-18.tar.gz", size: 4 * 1048576, created: "2026-10-18T03:00:00Z" },
          ],
          settings: { intervalHours: 24, retain: 7 },
          warning: "",
        };
      if (url.endsWith("/migration/preview"))
        data = { id: "job-1", status: "running", progress: { scanned: 0 } };
      if (url.endsWith("/migration/preview/job-1")) {
        const seen = calls.filter((c) => c.url.endsWith("/migration/preview/job-1")).length;
        data =
          seen < 2
            ? { id: "job-1", status: "running", progress: { scanned: 1200 } }
            : {
                id: "job-1",
                status: "done",
                progress: { scanned: 1200 },
                plan: {
                  id: "plan-1",
                  imported: false,
                  items: [{ title: "A remembered film", key: 7, views: 1 }],
                  lists: [],
                  warnings: [],
                },
              };
      }
      return new Response(JSON.stringify(data), { status: 200 });
    }),
  );
  return calls;
}

async function choose(label: string, option: string) {
  fireEvent.click(screen.getByRole("button", { name: label }));
  fireEvent.click(await screen.findByRole("option", { name: option }));
}

describe("Backups & import", () => {
  it("previews a Plex import inline and waits for the explicit import", async () => {
    const calls = backend();
    render(<ViewerImports viewer={12} username="Alex" />);
    await waitFor(() => expect(screen.getByRole("button", { name: "Server" })).toBeEnabled());
    expect(screen.getByRole("button", { name: "Server" })).toHaveTextContent("Select a server…");
    await choose("Server", "Source Plex");
    expect(screen.queryByLabelText("Plex server URL")).toBeNull();
    fireEvent.change(screen.getByLabelText("Source viewer’s Plex token"), {
      target: { value: "fixture-token" },
    });
    fireEvent.click(screen.getByRole("button", { name: "Preview import" }));
    expect(await screen.findByText(/1200/)).toBeInTheDocument();
    const review = await screen.findByRole("region", { name: "Review import" }, { timeout: 3000 });
    expect(within(review).getByText(/A remembered film/)).toBeInTheDocument();
    expect(
      within(review).getByRole("button", { name: "Import reviewed records" }),
    ).toBeInTheDocument();
    expect(calls.some((c) => c.url.endsWith("/migration/import"))).toBe(false);
    expect(
      JSON.parse(String(calls.find((c) => c.url.endsWith("/migration/preview"))?.init?.body))
        .viewers[0].localUserId,
    ).toBe(12);
    expect(screen.getByLabelText("Source viewer’s Plex token")).toHaveValue("");
  });

  it("edits the backup schedule in place and saves it from the save bar", async () => {
    const calls = backend();
    render(<Backups />);
    expect(screen.queryByRole("button", { name: /Edit backup schedule/ })).toBeNull();
    const every = await screen.findByLabelText("Back up every");
    expect(every).toHaveValue(24);
    expect(await screen.findByText(/ether-2026-10-18|2026/)).toBeInTheDocument();
    fireEvent.change(every, { target: { value: "12" } });
    fireEvent.click(await screen.findByRole("button", { name: /Save changes/ }));
    await waitFor(() =>
      expect(calls.some((c) => c.url.endsWith("/adoption/backups/settings"))).toBe(true),
    );
    const save = calls.find((c) => c.url.endsWith("/adoption/backups/settings"))!;
    expect(save.init?.method).toBe("POST");
    expect(JSON.parse(String(save.init?.body))).toEqual({
      intervalHours: 12,
      retain: 7,
      skipOnAirMedia: false,
    });
  });

  it("downloads snapshots only encrypted with a password it never stores", async () => {
    const calls = backend();
    const { createObjectURL, revokeObjectURL } = URL;
    URL.createObjectURL = () => "blob:x";
    URL.revokeObjectURL = () => {};
    setToken("ether-admin-export");
    const click = vi.spyOn(HTMLAnchorElement.prototype, "click").mockImplementation(() => {});
    const setItem = vi.spyOn(Storage.prototype, "setItem");
    render(<Backups />);
    const snaps = screen.getByRole("region", { name: "Snapshots" });
    const rowButton = await within(snaps).findByRole("button", { name: /2026/ });
    fireEvent.click(rowButton);
    const drawer = await screen.findByRole("dialog", { name: "Snapshot" });
    expect(within(drawer).getByText("ether-2026-10-18.tar.gz")).toBeInTheDocument();
    const download = within(drawer).getByRole("button", { name: "Download" });
    const pw = within(drawer).getByLabelText("Backup password");
    expect(download).toBeEnabled();
    fireEvent.click(download);
    expect(pw).toHaveFocus();
    expect(within(drawer).getByRole("alert")).toHaveTextContent("At least 12 characters");
    expect(within(drawer).getByRole("alert")).toHaveTextContent("restoring one asks for it again");
    expect(calls.some((c) => c.url.includes("/backups/export/"))).toBe(false);
    fireEvent.change(pw, { target: { value: "too short" } });
    fireEvent.click(download);
    expect(calls.some((c) => c.url.includes("/backups/export/"))).toBe(false);
    fireEvent.change(pw, {
      target: { value: "correct horse battery" },
    });
    expect(download).toBeEnabled();
    fireEvent.click(download);
    await waitFor(() => expect(calls.some((c) => c.url.includes("/backups/export/"))).toBe(true));
    const exp = calls.find((c) => c.url.includes("/backups/export/"))!;
    expect(exp.init?.method).toBe("POST");
    const expHeaders = exp.init?.headers as Record<string, string>;
    expect(expHeaders["X-Ether-Admin-Token"]).toBe("ether-admin-export");
    expect(expHeaders["X-Plex-Token"]).toBeUndefined();
    expect(JSON.parse(String(exp.init?.body))).toEqual({ password: "correct horse battery" });
    await waitFor(() => expect(click).toHaveBeenCalled());
    expect(setItem.mock.calls.some((c) => String(c[1]).includes("correct horse"))).toBe(false);
    setItem.mockRestore();
    click.mockRestore();
    setToken("");
    Object.assign(URL, { createObjectURL, revokeObjectURL });
  });

  it("restores an encrypted download with its password", async () => {
    setToken("ether-admin-backup");
    const calls = backend();
    render(<Backups />);
    fireEvent.change(await screen.findByLabelText("Backup password"), {
      target: { value: "pässword horse battery" },
    });
    const file = new File(["ETHERBK1rest-of-file"], "ether-1.etherbackup");
    // The password typed on the page carries into the restore drawer, which
    // checks the backup at once.
    fireEvent.change(screen.getByLabelText("Choose backup file"), { target: { files: [file] } });
    await waitFor(() =>
      expect(
        calls.some((c) => c.url.endsWith("/backups/restore") && c.init?.method === "POST"),
      ).toBe(true),
    );
    const headers = calls.find(
      (c) => c.url.endsWith("/backups/restore") && c.init?.method === "POST",
    )!.init!.headers as Record<string, string>;
    expect(headers["Content-Type"]).toBe("application/octet-stream");
    expect(headers["X-Ether-Request"]).toBe("1");
    // The upload authenticates with the console session, never a Plex token.
    expect(headers["X-Ether-Admin-Token"]).toBe("ether-admin-backup");
    expect(headers["X-Plex-Token"]).toBeUndefined();
    setToken("");
    const sent = Uint8Array.from(atob(headers["X-Ether-Backup-Password"] ?? ""), (c) =>
      c.charCodeAt(0),
    );
    expect(new TextDecoder().decode(sent)).toBe("pässword horse battery");
    expect(headers["X-Ether-Backup-Legacy"]).toBeUndefined();
  });

  it("rejects an unencrypted bundle without uploading it", async () => {
    const calls = backend();
    render(
      <>
        <Backups />
        <ConfirmRoot />
      </>,
    );
    const file = new File(["\x1f\x8b-old-bundle"], "ether-1.tar.gz");
    fireEvent.change(await screen.findByLabelText("Choose backup file"), {
      target: { files: [file] },
    });
    expect(
      await screen.findByText("Choose a backup downloaded from Ether (an .etherbackup file)."),
    ).toBeInTheDocument();
    expect(calls.some((c) => c.url.endsWith("/backups/restore") && c.init?.method === "POST")).toBe(
      false,
    );
  });

  it("has no local library tools", async () => {
    const calls = backend();
    render(<Backups />);
    await screen.findByLabelText("Back up every");
    expect(screen.queryByText(/Local libraries/i)).toBeNull();
    expect(screen.queryByRole("button", { name: /Add folder|Scan now|Match file/ })).toBeNull();
    expect(calls.some((c) => c.url.includes("/libraries"))).toBe(false);
  });
});

// Exercise the database check independently of navigation.
describe("Database recovery context", () => {
  const previous = {
    clustered: false,
    integrity: { ok: false, checked: "2026-11-06T12:00:00Z", findings: ["FTS finding <raw>"] },
  };
  it("keeps the last finding on a failed check and replaces it only after a successful check", async () => {
    const existing = backend();
    const original = globalThis.fetch;
    let attempts = 0;
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const url = String(input);
        if (url.endsWith("/status/database/check")) {
          expect(init?.method).toBe("POST");
          attempts++;
          return attempts === 1
            ? new Response(
                JSON.stringify({
                  error: { code: "database_check_failed", message: "Check timed out" },
                }),
                { status: 503 },
              )
            : new Response(
                JSON.stringify({
                  value: {
                    clustered: false,
                    integrity: { ok: true, checked: "2026-11-06T13:00:00Z" },
                  },
                }),
              );
        }
        if (url.endsWith("/status/database"))
          return new Response(JSON.stringify({ value: previous }));
        if (url.endsWith("/adoption/backups/"))
          return new Response(
            JSON.stringify({ snapshots: [], settings: { intervalHours: 24, retain: 7 } }),
          );
        return original(input, init);
      }),
    );
    render(
      <MemoryRouter>
        <DatabaseRecovery />
      </MemoryRouter>,
    );
    expect(await screen.findByText("The last database check found an issue")).toBeInTheDocument();
    expect(screen.getByText("FTS finding <raw>")).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: "Check again" }));
    expect(await screen.findByText("Check timed out")).toBeInTheDocument();
    expect(screen.getByText("FTS finding <raw>")).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: "Check again" }));
    expect(await screen.findByText("Healthy")).toBeInTheDocument();
    expect(screen.queryByText("Compact database")).not.toBeInTheDocument();
    expect(screen.queryByText("FTS finding <raw>")).not.toBeInTheDocument();
    expect(screen.queryByText("Check timed out")).not.toBeInTheDocument();
    expect(existing.some((c) => c.init?.method === "POST")).toBe(false);
  });
});

// The check runs in the background (#1717): the click answers at once with it
// running, and the page reads the status again until its result is there.
describe("Database check in the background", () => {
  const before = {
    clustered: false,
    integrity: { ok: true, checked: "2026-11-06T12:00:00Z", tookSeconds: 240 },
  };
  it("shows the check running, then its result", async () => {
    vi.useFakeTimers();
    try {
      let state: "idle" | "running" | "done" = "idle";
      const posts: string[] = [];
      const value = () =>
        state === "running"
          ? { ...before, check: { state: "running" } }
          : state === "done"
            ? { ...before, integrity: { ok: true, checked: "2026-11-07T12:00:00Z" } }
            : before;
      vi.stubGlobal(
        "fetch",
        vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
          const url = String(input);
          if (url.endsWith("/status/database/check")) {
            posts.push(init?.method ?? "GET");
            if (state === "idle") state = "running";
            return Response.json({ value: value() });
          }
          if (url.endsWith("/status/database")) return Response.json({ value: value() });
          return Response.json({ tasks: [] });
        }),
      );
      render(
        <MemoryRouter>
          <DatabaseRecovery />
        </MemoryRouter>,
      );
      await act(async () => {
        await vi.advanceTimersByTimeAsync(0);
      });
      expect(screen.getByText("Healthy")).toBeInTheDocument();
      fireEvent.click(screen.getByRole("button", { name: "Check again" }));
      await act(async () => {
        await vi.advanceTimersByTimeAsync(0);
      });
      expect(posts).toEqual(["POST"]);
      // "Checking…" is said once, by the badge; the button keeps its label.
      expect(screen.getAllByText("Checking…")).toHaveLength(1);
      expect(screen.getByRole("button", { name: "Check again" })).toBeDisabled();
      expect(
        screen.getByText("This can take a few minutes. Everything keeps working meanwhile."),
      ).toBeInTheDocument();
      // Still running at the next read: it stays running.
      await act(async () => {
        await vi.advanceTimersByTimeAsync(2000);
      });
      expect(screen.getAllByText("Checking…")).toHaveLength(1);
      expect(screen.getByRole("button", { name: "Check again" })).toBeDisabled();
      state = "done";
      await act(async () => {
        await vi.advanceTimersByTimeAsync(2000);
      });
      expect(screen.getByText("Healthy")).toBeInTheDocument();
      expect(screen.getByRole("button", { name: "Check again" })).toBeEnabled();
      expect(
        screen.queryByText("This can take a few minutes. Everything keeps working meanwhile."),
      ).not.toBeInTheDocument();
      expect(posts).toEqual(["POST"]);
    } finally {
      vi.useRealTimers();
    }
  });

  it("defers the check during an update and re-enables it when the server is ready", async () => {
    vi.useFakeTimers();
    try {
      let updating = true;
      const runCheck = vi.fn((_method?: string) =>
        Response.json({ value: { ...before, check: { state: "running" } } }),
      );
      const finding = "FTS finding from the last check";
      vi.stubGlobal(
        "fetch",
        vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
          const url = String(input);
          if (url.endsWith("/status/database/check")) return runCheck(init?.method);
          return Response.json({
            value: {
              ...before,
              integrity: { ...before.integrity, ok: false, findings: [finding] },
              ...(updating ? { upgrade: { steps: 12, done: 3 }, check: { deferred: true } } : {}),
            },
          });
        }),
      );
      render(
        <MemoryRouter>
          <DatabaseRecovery />
        </MemoryRouter>,
      );
      await act(async () => {
        await vi.advanceTimersByTimeAsync(0);
      });
      const deferredText = "The database check will run after the update finishes.";
      expect(screen.getByText(deferredText)).toBeVisible();
      expect(screen.getByText(finding)).toBeVisible();
      expect(screen.queryByText("Checking…")).toBeNull();
      const button = screen.getByRole("button", { name: "Check again" });
      expect(button).toBeDisabled();
      fireEvent.click(button);
      expect(runCheck).not.toHaveBeenCalled();

      updating = false;
      await act(async () => {
        await vi.advanceTimersByTimeAsync(2000);
      });
      expect(screen.queryByText(deferredText)).toBeNull();
      expect(button).toBeEnabled();
      fireEvent.click(button);
      expect(runCheck).toHaveBeenCalledExactlyOnceWith("POST");
      await act(async () => {
        await vi.advanceTimersByTimeAsync(0);
      });
      expect(screen.getByText("Checking…")).toBeVisible();
      expect(button).toBeDisabled();
    } finally {
      vi.useRealTimers();
    }
  });

  it("shows a live upgrade mismatch alongside each previous finding once", async () => {
    const mismatch = "catalog_search_rank_order/1: SQLite reported an index mismatch";
    const value = {
      ...before,
      integrity: { ...before.integrity, ok: false, findings: ["page 7"] },
      upgrade: { steps: 2, done: 1, failed: [mismatch], indexMismatch: mismatch },
    };
    vi.stubGlobal(
      "fetch",
      vi.fn(async () => Response.json({ value })),
    );
    render(
      <MemoryRouter>
        <DatabaseRecovery />
      </MemoryRouter>,
    );
    expect(await screen.findByText(mismatch)).toBeVisible();
    expect(screen.getByText("page 7")).toBeVisible();
    expect(screen.getByText("Update not finished · 1 of 2")).toBeVisible();
  });

  it("shows the kept result when a check could not finish", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn(async () =>
        Response.json({
          value: { ...before, check: { state: "failed", error: "sql: database is closed" } },
        }),
      ),
    );
    render(
      <MemoryRouter>
        <DatabaseRecovery />
      </MemoryRouter>,
    );
    expect(
      await screen.findByText(
        `The latest check could not finish. Showing the result from ${formatDateTime(before.integrity.checked)}.`,
      ),
    ).toBeInTheDocument();
    expect(screen.getByText("sql: database is closed")).toBeInTheDocument();
    // The badge is the kept result, not the failed check.
    expect(screen.getByText("Healthy")).toBeInTheDocument();
    expect(screen.queryByText("Needs attention")).not.toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Check again" })).toBeEnabled();
  });

  it("says not checked when a check could not finish and none ever did", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn(async () =>
        Response.json({
          value: { clustered: false, check: { state: "failed", error: "sql: database is closed" } },
        }),
      ),
    );
    render(
      <MemoryRouter>
        <DatabaseRecovery />
      </MemoryRouter>,
    );
    expect(await screen.findByText("The latest check could not finish.")).toBeInTheDocument();
    expect(screen.getByText("sql: database is closed")).toBeInTheDocument();
    expect(screen.getByText("Not checked")).toBeInTheDocument();
    expect(screen.queryByText(/Showing the result from/)).not.toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Check again" })).toBeEnabled();
  });
});

it.each([
  [{ clustered: false }, "Not checked"],
  [
    { clustered: false, integrity: { ok: true, skipped: true, checked: "2026-11-06T12:00:00Z" } },
    "Not checked",
  ],
  [{ clustered: false, upgrade: { steps: 12, done: 3 } }, "Finishing update · 3 of 12"],
  [{ clustered: true, state: "ok", reachable: true }, "Shared PostgreSQL database reachable"],
  [
    { clustered: true, state: "degraded", reachable: false, lastError: "connection refused" },
    "Shared database unreachable",
  ],
  [{ clustered: true }, "Not reported"],
])("distinguishes database status %j without suggesting corruption", async (value, summary) => {
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: RequestInfo | URL) =>
      Response.json(
        String(input).endsWith("/maintenance")
          ? { tasks: [{ id: "database", nextRun: "2026-11-07T03:00:00Z" }] }
          : { value },
      ),
    ),
  );
  render(
    <MemoryRouter>
      <DatabaseRecovery />
    </MemoryRouter>,
  );
  expect(await screen.findByText(summary)).toBeInTheDocument();
  if (summary === "Not checked") {
    expect(await screen.findByText(/Next check: .+ \(when no one is watching\)/)).toBeVisible();
  } else {
    expect(screen.queryByText(/Next check:/)).not.toBeInTheDocument();
  }
  expect(screen.queryByText("The last database check found an issue")).not.toBeInTheDocument();
  expect(screen.queryByText(/Check again before choosing recovery/)).not.toBeInTheDocument();
});
