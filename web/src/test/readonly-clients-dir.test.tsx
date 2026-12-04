import { cleanup, render, screen, waitFor } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { computeHealth } from "../lib/health";
import { createFakeServer } from "../mock/server";
import { JellyfinWebClient } from "../pages/apps/JellyfinWebClient";
import { VelaDistribution } from "../pages/apps/VelaDistribution";

const apiFetchMock = vi.fn();
vi.mock("../lib/api", async (importOriginal) => {
  const actual = await importOriginal<typeof import("../lib/api")>();
  return {
    ...actual,
    apiFetch: (...args: unknown[]) => apiFetchMock(...args),
  };
});

afterEach(() => {
  cleanup();
  apiFetchMock.mockReset();
});

describe("read-only ETHER_CLIENTS_DIR UI & health", () => {
  it("shows Provided by environment for pre-seeded Vela and skips POST /vela/check", async () => {
    apiFetchMock.mockImplementation(async (path: string) => {
      if (path === "/vela/status") {
        return {
          installed: true,
          installedVersion: "0.1.42",
          availableVersion: "",
          rollbackAvailable: false,
          managedByEnvironment: true,
          environmentVariable: "ETHER_CLIENTS_DIR",
          busy: false,
          phase: "",
          downloaded: 0,
          total: 0,
        };
      }
      throw new Error(`unexpected call: ${path}`);
    });

    render(<VelaDistribution />);

    expect(await screen.findByText("Provided by environment")).toBeVisible();
    expect(screen.getByText("Installed version: 0.1.42")).toBeVisible();
    expect(
      screen.getByText(
        "Managed by the ETHER_CLIENTS_DIR read-only directory. Updates and rollbacks are disabled here.",
      ),
    ).toBeVisible();
    expect(screen.queryByRole("button", { name: /Check for updates/i })).toBeNull();
    expect(screen.queryByRole("button", { name: /Install/i })).toBeNull();
    expect(screen.queryByRole("button", { name: /Roll back/i })).toBeNull();
    await waitFor(() => {
      expect(apiFetchMock).toHaveBeenCalledTimes(1);
    });
    expect(apiFetchMock).toHaveBeenCalledWith("/vela/status", expect.anything());
  });

  it("shows missing alert for Vela when read-only clients dir lacks vela/index.html", async () => {
    apiFetchMock.mockResolvedValue({
      installed: false,
      installedVersion: "",
      availableVersion: "",
      rollbackAvailable: false,
      managedByEnvironment: true,
      environmentVariable: "ETHER_CLIENTS_DIR",
      busy: false,
      phase: "",
      downloaded: 0,
      total: 0,
    });

    render(<VelaDistribution />);

    expect(await screen.findByText("Provided by environment")).toBeVisible();
    expect(screen.getByRole("alert")).toHaveTextContent(
      "Vela is missing from the read-only ETHER_CLIENTS_DIR directory (expected vela/index.html). Automatic downloads are disabled.",
    );
    expect(screen.queryByRole("button", { name: /Install Vela/i })).toBeNull();
    expect(apiFetchMock).toHaveBeenCalledTimes(1);
  });

  it("renders JellyfinWebClient only when clients dir is read-only", async () => {
    apiFetchMock.mockResolvedValueOnce({
      name: "clients",
      value: {
        fromEnvironment: false,
        readOnly: false,
        jellyfinWeb: { enabled: true, ready: true, missing: false, version: "10.10.7" },
      },
    });
    const { container, unmount } = render(<JellyfinWebClient />);
    await waitFor(() =>
      expect(apiFetchMock).toHaveBeenCalledWith("/status/clients", expect.anything()),
    );
    expect(container.textContent).toBe("");
    unmount();

    apiFetchMock.mockResolvedValueOnce({
      name: "clients",
      value: {
        fromEnvironment: true,
        readOnly: true,
        variable: "ETHER_CLIENTS_DIR",
        jellyfinWeb: {
          enabled: true,
          ready: true,
          missing: false,
          version: "10.10.7",
          expected: "jellyfin-web/10.10.7",
        },
      },
    });
    const r2 = render(<JellyfinWebClient />);
    expect(await screen.findByText("Provided by environment")).toBeVisible();
    expect(screen.getByText("Installed version: 10.10.7")).toBeVisible();
    expect(
      screen.getByText(
        "Managed by the ETHER_CLIENTS_DIR read-only directory. Automatic downloads are disabled.",
      ),
    ).toBeVisible();
    r2.unmount();

    apiFetchMock.mockResolvedValueOnce({
      name: "clients",
      value: {
        fromEnvironment: true,
        readOnly: true,
        variable: "ETHER_CLIENTS_DIR",
        jellyfinWeb: {
          enabled: true,
          ready: false,
          missing: true,
          expected: "jellyfin-web/10.10.7",
        },
      },
    });
    render(<JellyfinWebClient />);
    expect(await screen.findByRole("alert")).toHaveTextContent(
      "Jellyfin Web is missing from the read-only ETHER_CLIENTS_DIR directory (expected jellyfin-web/10.10.7). Native Jellyfin apps still work.",
    );
  });

  it("surfaces missing read-only web clients in computeHealth", () => {
    const healthy = computeHealth({
      clients: {
        fromEnvironment: true,
        readOnly: true,
        variable: "ETHER_CLIENTS_DIR",
        vela: { enabled: true, ready: true, missing: false, expected: "vela/index.html" },
        jellyfinWeb: {
          enabled: true,
          ready: true,
          missing: false,
          expected: "jellyfin-web/10.10.7",
        },
      },
    });
    expect(healthy.find((i) => i.id === "clients")).toBeUndefined();

    const missing = computeHealth({
      clients: {
        fromEnvironment: true,
        readOnly: true,
        variable: "ETHER_CLIENTS_DIR",
        vela: { enabled: true, ready: false, missing: true, expected: "vela/index.html" },
        jellyfinWeb: {
          enabled: true,
          ready: false,
          missing: true,
          expected: "jellyfin-web/10.10.7",
        },
      },
    });
    const item = missing.find((i) => i.id === "clients");
    expect(item?.level).toBe("warn");
    expect(item?.summary).toContain("Vela");
    expect(item?.summary).toContain("Jellyfin Web");
  });

  it("enforces 403 managed_by_environment on Vela write endpoints in read-only mock mode", async () => {
    const fake = createFakeServer({ clientsDir: "ro-missing" });
    for (const ep of [
      "/ether/api/vela/check",
      "/ether/api/vela/install",
      "/ether/api/vela/rollback",
    ]) {
      const res = await fake.fetch(ep, { method: "POST", body: "{}" });
      expect(res.status).toBe(403);
      const body = (await res.json()) as { error?: { code?: string } };
      expect(body.error?.code).toBe("managed_by_environment");
    }

    const stRes = await fake.fetch("/ether/api/status/clients");
    expect(stRes.status).toBe(200);
    const stBody = (await stRes.json()) as {
      value: { readOnly: boolean; vela: { missing: boolean }; jellyfinWeb: { missing: boolean } };
    };
    expect(stBody.value.readOnly).toBe(true);
    expect(stBody.value.vela.missing).toBe(true);
    expect(stBody.value.jellyfinWeb.missing).toBe(true);
  });
});
