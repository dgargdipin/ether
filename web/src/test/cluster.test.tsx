import { act, fireEvent, screen, waitFor, within } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { destinationsFrom } from "../lib/sitemap";
import { descriptors as consoleDescriptors } from "../mock/extend/descriptors/console";
import type { PageMeta } from "../lib/console-descriptors";
import type { Descriptor } from "../lib/extend";

const destinations = () =>
  destinationsFrom(consoleDescriptors.filter((d) => d.kind === "page") as Descriptor<PageMeta>[]);
import type { ClusterControl, ClusterStatus } from "../lib/types";
import {
  CLUSTER_POLL_MS,
  clusterWarnings,
  tokenState,
  transcodeLabel,
  managerURL,
  nodeRuntime,
  runtimeFresh,
  controlFresh,
  clusterNodeHealth,
  nodeHealthItem,
  nodeHref,
} from "../pages/settings/Cluster";
import { streamNodeName } from "../pages/activity/cluster";
import { calls, renderApp } from "./harness";

const WAIT = { timeout: 4000 };

function rowOf(region: HTMLElement, text: string): HTMLElement {
  const row = within(region).getByText(text).closest("tr");
  if (!row) throw new Error(`no row for ${text}`);
  return row as HTMLElement;
}

describe("Server › Cluster", () => {
  afterEach(() => {
    vi.useRealTimers();
  });

  it("is a sidebar page that search can find", async () => {
    expect(destinations().find((d) => d.href === "/cluster")).toMatchObject({ title: "Cluster" });
    renderApp("/cluster");
    expect(await screen.findByRole("heading", { name: "Cluster" }, WAIT)).toBeInTheDocument();
    expect(screen.getAllByRole("link", { name: "Cluster" }).length).toBeGreaterThan(0);
  });

  it("offers guided create and join on a standalone server", async () => {
    const { fake } = renderApp("/cluster");
    expect(await screen.findByText("Standalone (SQLite)", {}, WAIT)).toBeInTheDocument();
    expect(await screen.findByRole("button", { name: "Create cluster" })).toBeEnabled();
    expect(screen.getByRole("button", { name: "Join cluster" })).toBeEnabled();
    expect(screen.queryByText(/ether cluster init/)).toBeNull();
    expect(screen.getByRole("link", { name: "Read the cluster guide" })).toHaveAttribute(
      "href",
      expect.stringContaining("docs/install.md#running-a-cluster"),
    );
    expect(screen.queryByRole("button", { name: /Create join token/ })).toBeNull();
    expect(screen.queryByRole("region", { name: "Nodes" })).toBeNull();
    expect(calls(fake, "GET", "/cluster/settings")).toHaveLength(0);
  });

  it("tests a database, reviews the plan and automatically creates the cluster", async () => {
    const { fake } = renderApp("/cluster");
    fireEvent.click(await screen.findByRole("button", { name: "Create cluster" }, WAIT));
    const drawer = await screen.findByRole("dialog", { name: "Create cluster" });
    const next = within(drawer).getByRole("button", { name: "Test connection and continue" });
    expect(next).toBeDisabled();
    fireEvent.change(within(drawer).getByLabelText("Database host"), {
      target: { value: "db.lan" },
    });
    fireEvent.change(within(drawer).getByLabelText("Database password"), {
      target: { value: "secret@:/" },
    });
    fireEvent.click(next);
    await within(drawer).findByText("Connection verified", {}, WAIT);
    expect(calls(fake, "POST", "/cluster/setup/check")[0]!.body).toMatchObject({
      mode: "create",
      databaseUrl: "postgresql://ether:secret%40%3A%2F@db.lan:5432/ether?sslmode=verify-full",
    });
    expect(calls(fake, "POST", "/cluster/setup/apply")).toHaveLength(0);
    expect(within(drawer).getByText(/Create a portable backup/)).toBeInTheDocument();
    fireEvent.click(within(drawer).getByRole("button", { name: "Create cluster and restart" }));
    await screen.findByRole("tab", { name: "Nodes" }, WAIT);
    expect(calls(fake, "POST", "/cluster/setup/apply")).toHaveLength(1);
    expect(screen.queryByRole("dialog")).toBeNull();
  });

  it("shows backup progress while the cluster apply request is still running", async () => {
    let finishBackup!: () => void;
    const backup = new Promise<void>((resolve) => (finishBackup = resolve));
    let backingUp = false;
    renderApp("/cluster", {}, (fake) => {
      const originalFetch = fake.fetch;
      fake.fetch = async (input, init) => {
        const path = new URL(String(input), "http://localhost").pathname;
        if (path.endsWith("/cluster/setup/apply")) {
          backingUp = true;
          await backup;
          backingUp = false;
        }
        if (backingUp && path.endsWith("/cluster/setup")) {
          return Response.json({ available: true, state: "backing_up" });
        }
        return originalFetch(input, init);
      };
    });
    try {
      fireEvent.click(await screen.findByRole("button", { name: "Create cluster" }, WAIT));
      const drawer = await screen.findByRole("dialog", { name: "Create cluster" });
      fireEvent.change(within(drawer).getByLabelText("Database host"), {
        target: { value: "db.lan" },
      });
      fireEvent.change(within(drawer).getByLabelText("Database password"), {
        target: { value: "test-password" },
      });
      fireEvent.click(within(drawer).getByRole("button", { name: "Test connection and continue" }));
      fireEvent.click(
        await within(drawer).findByRole("button", { name: "Create cluster and restart" }, WAIT),
      );
      expect(
        await within(drawer).findByText("Creating a backup of this server…", {}, WAIT),
      ).toHaveAttribute("role", "status");
      expect(within(drawer).getByRole("button", { name: "Preparing…" })).toBeDisabled();
      finishBackup();
      await screen.findByRole("tab", { name: "Nodes" }, WAIT);
    } finally {
      finishBackup();
    }
  });

  it("warns when the owner explicitly weakens database transport protection", async () => {
    renderApp("/cluster");
    fireEvent.click(await screen.findByRole("button", { name: "Create cluster" }, WAIT));
    const drawer = await screen.findByRole("dialog", { name: "Create cluster" });
    const tls = within(drawer).getByRole("button", { name: "Database encryption" });
    expect(tls).toHaveTextContent("Verify TLS certificate and hostname");
    fireEvent.click(tls);
    fireEvent.click(
      await screen.findByRole("option", { name: "TLS without certificate verification" }),
    );
    expect(within(drawer).getByRole("alert")).toHaveTextContent("does not verify");
    fireEvent.click(tls);
    fireEvent.click(await screen.findByRole("option", { name: /No TLS/ }));
    expect(within(drawer).getByRole("alert")).toHaveTextContent("without encryption");
  });

  it("requires explicit replacement and allows recovery from an invalid join token", async () => {
    const { fake } = renderApp("/cluster");
    fireEvent.click(await screen.findByRole("button", { name: "Join cluster" }, WAIT));
    const drawer = await screen.findByRole("dialog", { name: "Join cluster" });
    fireEvent.change(within(drawer).getByLabelText("Join token"), { target: { value: "wrong" } });
    fireEvent.click(within(drawer).getByRole("button", { name: "Test connection and continue" }));
    await within(drawer).findByText(/Confirm replacement/, {}, WAIT);
    fireEvent.click(within(drawer).getByRole("checkbox"));
    fireEvent.click(within(drawer).getByRole("button", { name: "Test connection and continue" }));
    await within(drawer).findByText("The join token is not valid.", {}, WAIT);
    expect(calls(fake, "POST", "/cluster/setup/apply")).toHaveLength(0);
    fireEvent.change(within(drawer).getByLabelText("Join token"), {
      target: { value: "ether-join-v1:example" },
    });
    fireEvent.click(within(drawer).getByRole("button", { name: "Test connection and continue" }));
    await within(drawer).findByText("Connection verified", {}, WAIT);
    expect(within(drawer).getByText(/existing history is not merged/)).toBeInTheDocument();
    fireEvent.click(within(drawer).getByRole("button", { name: "Join cluster and restart" }));
    await screen.findByRole("tab", { name: "Nodes" }, WAIT);
    expect(calls(fake, "POST", "/cluster/setup/apply")[0]!.body).toMatchObject({
      mode: "join",
      token: "ether-join-v1:example",
      replace: true,
    });
  });

  it("submits remote weight with boot/version and never calls pending applied", async () => {
    const controlPath = "/cluster/nodes/n-attic/control";
    const { fake } = renderApp("/cluster", { cluster: true }, (fake) => {
      const fetch = fake.fetch;
      let pending: ClusterControl | undefined;
      fake.fetch = async (input, init) => {
        if (new URL(String(input), "http://localhost").pathname.endsWith(controlPath)) {
          if (init?.method === "POST") {
            const response = await fetch(input, init);
            if (response.ok) pending = (await response.clone().json()) as ClusterControl;
            return response;
          }
          // Keep the remote node's reply pending until the assertions complete.
          if (pending) return Response.json({ ...pending, updatedAt: new Date().toISOString() });
        }
        return fetch(input, init);
      };
    });
    fireEvent.click(await screen.findByRole("tab", { name: "Nodes" }, WAIT));
    const attic = await screen.findByRole("row", { name: /attic/ }, WAIT);
    fireEvent.click(within(attic).getByRole("link", { name: "attic" }));
    const drawer = within(await screen.findByRole("dialog", { name: /attic/ }, WAIT));
    const weight = await drawer.findByLabelText("Share weight", {}, WAIT);
    await waitFor(() => expect(weight).toBeEnabled(), WAIT);
    fireEvent.change(weight, { target: { value: "3" } });
    const save = await drawer.findByRole("button", { name: "Save changes" }, WAIT);
    await waitFor(() => expect(save).toBeEnabled(), WAIT);
    fireEvent.click(save);
    expect(await drawer.findByRole("button", { name: "Done" }, WAIT)).toBeEnabled();
    expect(await drawer.findByText("Pending", {}, WAIT)).toBeVisible();
    expect(calls(fake, "POST", controlPath)).toMatchObject([
      {
        body: {
          boot: "boot-n-attic",
          expectedVersion: 0,
          patch: { weight: 3 },
        },
      },
    ]);
    expect(drawer.getByRole("switch", { name: "Pause new streams" })).toBeDisabled();
  });

  it("lists every node with its role, health, load and capabilities", async () => {
    renderApp("/cluster", { cluster: true });
    fireEvent.click(await screen.findByRole("tab", { name: "Nodes" }, WAIT));
    const nodes = await screen.findByRole("region", { name: "Nodes" }, WAIT);
    const den = rowOf(nodes, "den");
    expect(within(den).getByText("Leader")).toBeInTheDocument();
    expect(within(den).getByText("This node")).toBeInTheDocument();
    expect(within(den).getByText("Online")).toBeInTheDocument();
    expect(within(den).getByText(/VideoToolbox/)).toBeInTheDocument();
    expect(within(den).getByLabelText("den weight")).toHaveTextContent("1");

    const attic = rowOf(nodes, "attic");
    expect(within(attic).queryByText("Leader")).toBeNull();
    expect(within(attic).getByLabelText("attic streams")).toHaveTextContent("2");
    expect(within(attic).getByLabelText("attic weight")).toHaveTextContent("2");
    expect(within(attic).getByText("198.51.100.20")).toBeInTheDocument();
    expect(within(attic).getByRole("link", { name: "attic" })).toBeInTheDocument();

    const garage = rowOf(nodes, "garage");
    expect(within(garage).getByText("Offline")).toBeInTheDocument();
    expect(within(garage).queryByText(/Last seen/)).toBeNull();
    expect(within(garage).getByText("v0.8.4")).toBeInTheDocument();
    expect(within(garage).getByText("Software")).toBeInTheDocument();

    // Different public addresses among live nodes are called out.
    fireEvent.click(screen.getByRole("tab", { name: "Overview" }));
    expect(screen.getByText(/different public addresses/)).toBeInTheDocument();

    expect(screen.getAllByRole("tab").map((tab) => tab.textContent)).toEqual([
      "Overview",
      "Nodes",
      "Recovery history",
      "Join tokens",
    ]);
    fireEvent.click(screen.getByRole("tab", { name: "Join tokens" }));
    expect(screen.queryByRole("heading", { name: "Shared settings" })).toBeNull();
    expect(screen.queryByText("Settings each node keeps")).toBeNull();
    expect(screen.getByRole("button", { name: "Create join token" })).toBeEnabled();
  });

  it("keeps runtime details in the drawer while showing admission status", async () => {
    renderApp("/cluster", { cluster: true }, (fake) => {
      const fetch = fake.fetch;
      fake.fetch = async (...args) => {
        const response = await fetch(...args);
        if (!String(args[0]).endsWith("/cluster/")) return response;
        const status = (await response.json()) as ClusterStatus;
        status.self.incarnation = "current";
        status.nodes![0]!.incarnation = "current";
        status.selfRuntime = {
          nodeId: status.self.id,
          boot: "current",
          runtimeSampledAt: new Date().toISOString(),
          protocol: 1,
          started: true,
          readyExisting: true,
          acceptingNew: false,
          draining: true,
        };
        return new Response(JSON.stringify(status));
      };
    });
    fireEvent.click(await screen.findByRole("tab", { name: "Nodes" }, WAIT));
    const nodes = await screen.findByRole("region", { name: "Nodes" }, WAIT);
    const local = rowOf(nodes, "den");
    expect(within(local).getByText("Draining")).toBeInTheDocument();
    expect(within(local).queryByText("Serving existing work")).toBeNull();
    const peer = rowOf(nodes, "source-02");
    expect(within(peer).queryByText("Not reported")).toBeNull();
    fireEvent.click(within(local).getByRole("link", { name: "den" }));
    const drawer = await screen.findByRole("dialog", { name: /den/ }, WAIT);
    expect(within(drawer).getByText("Accepting new work").nextElementSibling).toHaveTextContent(
      "No",
    );
  });

  it("lists every node's status in the overview's health panel and links problems to the node", async () => {
    renderApp("/cluster", { cluster: true });
    const attention = await screen.findByRole("region", { name: "Needs attention" }, WAIT);
    // The offline node is a problem, linked to its status in its Manage drawer.
    const garage = within(attention).getByRole("link", { name: "garage" });
    expect(garage.getAttribute("href")).toMatch(/\/cluster\?tab=nodes&node=[^&]+&area=status$/);
    expect(within(attention).getByText(/^Offline/)).toBeInTheDocument();
    // A paused node links to the control that resumes it.
    expect(within(attention).getByRole("link", { name: "attic" })).toHaveAttribute(
      "href",
      "/cluster?tab=nodes&node=n-attic&area=settings",
    );
    // Every other node is listed too, under the database and event bus.
    const rest = [...document.querySelectorAll("li")]
      .filter((li) => !attention.contains(li))
      .map((li) => li.querySelector("a")?.textContent)
      .filter(Boolean);
    expect(rest.slice(0, 2)).toEqual(["Database", "Event bus"]);
    expect(rest).toEqual(expect.arrayContaining(["den", "edge-01", "source-02"]));

    fireEvent.click(garage);
    const drawer = await screen.findByRole("dialog", { name: /garage/ }, WAIT);
    expect(within(drawer).getByText("garage")).toBeInTheDocument();
    expect(screen.getByRole("tab", { name: "Nodes", selected: true })).toBeInTheDocument();
    fireEvent.click(within(drawer).getByRole("button", { name: "Done" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
  });

  it("lists join tokens with their state", async () => {
    renderApp("/cluster", { cluster: true });
    fireEvent.click(await screen.findByRole("tab", { name: "Join tokens" }, WAIT));
    const tokens = await screen.findByRole("region", { name: "Join tokens" }, WAIT);
    await within(tokens).findByText("Join token 1", {}, WAIT);
    expect(within(tokens).queryByText("t7k2")).toBeNull();
    expect(within(tokens).queryByText("expired-example")).toBeNull();
    const open = rowOf(tokens, "Join token 1");
    expect(within(open).getByText("Unused")).toBeInTheDocument();
    expect(within(open).queryByRole("button", { name: /Revoke/ })).toBeNull();
    fireEvent.click(open);
    const drawer = await screen.findByRole("dialog", { name: /Join token 1/ }, WAIT);
    expect(within(drawer).getByRole("button", { name: "Revoke" })).toBeEnabled();
  });

  it("creates a join token in a drawer and shows it only once", async () => {
    const { fake } = renderApp("/cluster", { cluster: true });
    fireEvent.click(await screen.findByRole("tab", { name: "Join tokens" }, WAIT));
    const tokens = await screen.findByRole("region", { name: "Join tokens" }, WAIT);
    fireEvent.click(within(tokens).getByRole("button", { name: /Create join token/ }));
    let drawer = await screen.findByRole("dialog", { name: "Create join token" });
    expect(within(drawer).queryByLabelText("Join token")).toBeNull();
    fireEvent.click(within(drawer).getByRole("radio", { name: "15 minutes" }));
    fireEvent.click(within(drawer).getByRole("button", { name: "Create join token" }));

    const field = await within(drawer).findByLabelText("Join token", {}, WAIT);
    const token = (field as HTMLTextAreaElement).value;
    expect(token).toMatch(/^ether-join-v1:/);
    expect(within(drawer).getByText("Keep this token secret")).toBeInTheDocument();
    expect(within(drawer).getByText(/database password/)).toBeInTheDocument();
    expect(within(drawer).getByText(/shown only once/)).toBeInTheDocument();
    expect(within(drawer).getByText(/choose Cluster → Join cluster/)).toBeInTheDocument();
    expect(within(drawer).getByRole("button", { name: /Copy token/ })).toBeInTheDocument();
    expect(within(drawer).queryByRole("button", { name: /Copy command/ })).toBeNull();
    expect(calls(fake, "POST", "/cluster/join-tokens")[0]!.body).toEqual({ ttlMinutes: 15 });

    // A second readable label appears; closing the drawer forgets the secret.
    expect(await within(tokens).findByText("Join token 2", {}, WAIT)).toBeInTheDocument();
    fireEvent.click(within(drawer).getByRole("button", { name: "Done" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());
    expect(screen.queryByText(token)).toBeNull();
    fireEvent.click(within(tokens).getByRole("button", { name: /Create join token/ }));
    drawer = await screen.findByRole("dialog", { name: "Create join token" });
    expect(within(drawer).queryByLabelText("Join token")).toBeNull();
  });

  it("revokes an unused token after confirmation", async () => {
    const { fake } = renderApp("/cluster", { cluster: true });
    fireEvent.click(await screen.findByRole("tab", { name: "Join tokens" }, WAIT));
    const tokens = await screen.findByRole("region", { name: "Join tokens" }, WAIT);
    await within(tokens).findByText("Join token 1", {}, WAIT);
    const row = rowOf(tokens, "Join token 1");
    fireEvent.click(row);
    const drawer = await screen.findByRole("dialog", { name: /Join token 1/ }, WAIT);
    fireEvent.click(within(drawer).getByRole("button", { name: "Revoke" }));
    const confirm = await screen.findByRole("dialog", { name: "Revoke join token?" });
    fireEvent.click(within(confirm).getByRole("button", { name: "Revoke" }));
    await waitFor(() => expect(calls(fake, "DELETE", "/cluster/join-tokens/q9wd")).toHaveLength(1));
    await waitFor(() => expect(within(tokens).queryByText("Join token 1")).toBeNull(), WAIT);
    expect(within(tokens).queryByText("t7k2")).toBeNull();
  });

  it("refreshes membership every 10 seconds while open", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const { fake } = renderApp("/cluster", { cluster: true });
    await screen.findByRole("tab", { name: "Nodes" }, WAIT);
    const before = calls(fake, "GET", "/cluster/").filter((c) => c.path === "/cluster/").length;
    await act(async () => {
      vi.advanceTimersByTime(CLUSTER_POLL_MS);
    });
    await waitFor(() =>
      expect(
        calls(fake, "GET", "/cluster/").filter((c) => c.path === "/cluster/").length,
      ).toBeGreaterThan(before),
    );
    expect(calls(fake, "GET", "/cluster/settings").length).toBeGreaterThan(1);
  });
});

describe("cluster helpers", () => {
  const now = new Date("2026-10-19T12:00:00Z");
  const base: ClusterStatus = {
    mode: "postgres",
    self: {
      id: "a",
      name: "a",
      version: "1",
      addrs: [],
      caps: { transcode: true },
      load: 0,
      startedAt: "",
      lastSeen: "",
      leader: true,
      live: true,
    },
    epoch: 1,
    nodes: [],
  };

  it("names a stream's node only in a cluster, defaulting to this node", () => {
    const status: ClusterStatus = {
      ...base,
      nodes: [base.self, { ...base.self, id: "b", name: "attic", leader: false }],
    };
    expect(streamNodeName({ node: "b" }, status)).toBe("attic");
    expect(streamNodeName({}, status)).toBe("a");
    expect(streamNodeName({ node: "gone" }, status)).toBe("Previous node");
    expect(streamNodeName({}, { ...base, nodes: [], error: "db down" })).toBe("a");
    expect(streamNodeName({ node: "b" }, { ...base, nodes: [], error: "db down" })).toBeUndefined();
    expect(
      streamNodeName(
        { node: "u" },
        { ...status, nodes: [...status.nodes!, { ...base.self, id: "u", name: "" }] },
      ),
    ).toBe("Unnamed node");
    expect(streamNodeName({ node: "b" }, { ...status, mode: "solo" })).toBeUndefined();
    expect(streamNodeName({ node: "b" }, null)).toBeUndefined();
  });

  it("binds runtime only to the captured local boot and ages it independently of heartbeat", () => {
    const self = { ...base.self, incarnation: "boot-a" };
    const runtime = {
      nodeId: self.id,
      boot: "boot-a",
      runtimeSampledAt: now.toISOString(),
      protocol: 1,
      started: true,
      readyExisting: true,
      acceptingNew: false,
      draining: true,
    };
    const status = { ...base, self, selfRuntime: runtime };
    expect(nodeRuntime(status, self)).toBe(runtime);
    for (const node of [
      { ...self, id: "peer" },
      { ...self, incarnation: "old" },
      { ...self, incarnation: undefined },
    ])
      expect(nodeRuntime(status, node)).toBeUndefined();
    expect(nodeRuntime({ ...status, self: { ...self, incarnation: "new" } }, self)).toBeUndefined();
    expect(nodeRuntime({ ...status, selfRuntime: undefined }, self)).toBeUndefined();
    expect(
      nodeRuntime({ ...status, selfRuntime: { ...runtime, nodeId: "peer" } }, self),
    ).toBeUndefined();
    expect(runtimeFresh(runtime.runtimeSampledAt, now.getTime())).toBe(true);
    for (const at of [
      "",
      "invalid",
      "0001-01-01T00:00:00Z",
      new Date(now.getTime() + 1).toISOString(),
      new Date(now.getTime() - 20_001).toISOString(),
    ])
      expect(runtimeFresh(at, now.getTime())).toBe(false);
  });

  it("keeps synthetic peer health separate from live runtime and heartbeat", () => {
    const peer = { ...base.self, id: "peer", incarnation: "peer-boot", live: false };
    const health = {
      peer: {
        nodeId: "peer",
        boot: "peer-boot",
        sampledAt: new Date().toISOString(),
        level: "error" as const,
      },
    };
    expect(clusterNodeHealth(base, peer, false)).toBe("unknown");
    expect(clusterNodeHealth(base, peer, false, health)).toBe("error");
    expect(clusterNodeHealth(base, peer, true, health)).toBe("unknown");
    expect(clusterNodeHealth(base, { ...peer, incarnation: "replacement" }, false, health)).toBe(
      "unknown",
    );
    expect(
      clusterNodeHealth(base, peer, false, {
        peer: { ...health.peer, sampledAt: "2000-01-01T00:00:00Z" },
      }),
    ).toBe("unknown");
  });

  it("rejects mismatched or stale remote observations", () => {
    const node = { ...base.self, incarnation: "boot-a" };
    const c = {
      nodeId: node.id,
      boot: "boot-a",
      updatedAt: now.toISOString(),
      requestedVersion: 1,
      appliedVersion: 1,
      state: "applied" as const,
      observed: { weight: 2, draining: false },
      capabilities: [],
    };
    expect(controlFresh(c, node, now.getTime())).toBe(true);
    expect(controlFresh({ ...c, boot: "old" }, node, now.getTime())).toBe(false);
    expect(controlFresh({ ...c, nodeId: "peer" }, node, now.getTime())).toBe(false);
    expect(controlFresh(c, node, now.getTime() + 30001)).toBe(false);
  });

  it("warns when this node loses the database, the event channel or clock sync", () => {
    const healthy = {
      channel: "c",
      busConnected: true,
      lastHeartbeat: "2026-10-19T11:59:58Z",
      clockSkewNs: 0,
    };
    expect(clusterWarnings({ ...base, health: healthy }, now)).toEqual([]);
    expect(
      clusterWarnings(
        { ...base, health: { ...healthy, lastHeartbeat: "2026-10-19T11:55:00Z" } },
        now,
      )[0],
    ).toMatch(/hasn't reached the database since 5 minutes ago/);
    expect(
      clusterWarnings({ ...base, health: { ...healthy, busConnected: false } }, now)[0],
    ).toMatch(/event connection/);
    expect(clusterWarnings({ ...base, health: { ...healthy, clockSkewNs: -5e9 } }, now)[0]).toMatch(
      /5 seconds off/,
    );
    expect(
      clusterWarnings({ ...base, error: "connection refused", warnings: ["nodes differ"] }, now),
    ).toEqual([
      "Nodes differ",
      "Couldn't read the cluster's nodes from the database: connection refused",
    ]);
    expect(
      clusterWarnings(
        {
          ...base,
          warnings: [
            "nodes reach providers from different public addresses (198.51.100.2: b; 203.0.113.1: a); a debrid account can be limited when it is used from more than one address",
          ],
        },
        now,
      )[0],
    ).toBe(
      "These computers reach indexers and debrid from different public addresses (198.51.100.2: b; 203.0.113.1: a). One debrid account can be limited when it is used from more than one address.",
    );
  });

  it("builds safe links to peer managers", () => {
    expect(
      managerURL({ ...base.self, addrs: ["javascript:alert(1)", "http://node.lan:32400"] }),
    ).toBe("http://node.lan:32400/ether/cluster");
    expect(managerURL({ ...base.self, addrs: ["https://user:secret@node.lan"] })).toBeNull();
    expect(managerURL({ ...base.self, addrs: null })).toBeNull();
  });

  it("classifies tokens and transcoders", () => {
    const t = { id: "x", createdAt: "2026-10-19T11:00:00Z", expiresAt: "2026-10-19T12:30:00Z" };
    expect(tokenState(t, now)).toBe("unused");
    expect(tokenState({ ...t, expiresAt: "2026-10-19T11:30:00Z" }, now)).toBe("expired");
    expect(tokenState({ ...t, usedAt: "2026-10-19T11:10:00Z" }, now)).toBe("used");
    expect(transcodeLabel({ ...base.self, caps: { roles: ["source"], transcode: false } })).toBe(
      "—",
    );
    expect(transcodeLabel({ ...base.self, caps: { roles: ["transcode"], transcode: false } })).toBe(
      "Unavailable",
    );
    expect(transcodeLabel({ ...base.self, caps: { transcode: true, hwAccel: "none" } })).toBe(
      "Software",
    );
    expect(transcodeLabel({ ...base.self, caps: { transcode: true, hwAccel: "vaapi" } })).toBe(
      "vaapi",
    );
    expect(
      transcodeLabel({
        ...base.self,
        caps: { transcode: true, hwAccel: "vaapi", videoTranscoding: "off" },
      }),
    ).toBe("Off");
  });

  it("points each node's health row at the area that needs fixing", () => {
    const at = now.getTime();
    const live = { ...base.self, id: "n1", name: "n1", lastSeen: now.toISOString() };
    const diag = (readinessReason?: string) => ({
      ...live,
      caps: {
        ...live.caps,
        diagnostics: {
          sampledAt: now.toISOString(),
          readyExisting: true,
          acceptingNew: !readinessReason,
          draining: false,
          readinessReason,
        },
      },
    });
    const item = (n: typeof live, level: Parameters<typeof nodeHealthItem>[2], cached = false) =>
      nodeHealthItem(n, cached, level, at);

    expect(nodeHref(live)).toBe("/cluster?tab=nodes&node=n1&area=status");
    expect(item(live, "ok")).toMatchObject({
      key: "node:n1",
      label: "n1",
      level: "ok",
      href: nodeHref(live, "status"),
    });
    expect(item({ ...live, lastSeen: "2026-10-19T11:00:00Z" }, "unknown")).toMatchObject({
      level: "error",
      statusLabel: "Offline",
      href: nodeHref(live, "status"),
    });
    expect(item({ ...live, live: false }, "unknown").level).toBe("error");
    expect(item({ ...live, draining: true }, "ok")).toMatchObject({
      level: "warn",
      href: nodeHref(live, "settings"),
    });
    expect(item({ ...live, draining: true }, "error")).toMatchObject({
      level: "error",
      summary: "Runtime unavailable",
      href: nodeHref(live, "status"),
    });
    expect(item(diag("boot_mismatch"), "warn")).toMatchObject({
      level: "warn",
      summary: "Node identity or roles need attention",
      href: nodeHref(live, "roles"),
    });
    expect(item(diag("clock_skew"), "warn")).toMatchObject({
      summary: "Clock skew",
      href: nodeHref(live, "status"),
    });
    const skewed = diag("clock_skew");
    expect(
      nodeHealthItem(
        {
          ...skewed,
          caps: {
            ...skewed.caps,
            diagnostics: {
              ...skewed.caps.diagnostics,
              os: "windows",
              sampledAt: new Date(at + 3400).toISOString(),
              clock: {
                clockSkewNs: 3.4e9,
                rttNs: 20e6,
                uncertaintyNs: 3.41e9,
                boundNs: 2e9,
                boundKnown: true,
                sampledAt: new Date(at + 3400).toISOString(),
                ready: false,
                lastStepNs: 0,
                sampleUnavailable: false,
              },
            },
          },
        },
        false,
        "warn",
        at,
      ).summary,
    ).toContain(
      "Clock is about 3.4 s ahead of the database. Turn on automatic time sync on n1. Windows: Settings → Time & language → Date & time → Sync now.",
    );
    expect(item(live, "ok", true)).toMatchObject({ level: "unknown", summary: "Stale status" });
  });

  it("shows a Live TV node idle by placement as idle, not as a problem", () => {
    // Health reads freshness against the real clock.
    const at = Date.now();
    const tv = (readyExisting: boolean, inactive: boolean) => ({
      ...base.self,
      id: "tv",
      name: "tv",
      lastSeen: new Date(at).toISOString(),
      live: true,
      caps: {
        ...base.self.caps,
        roles: ["livetv"],
        diagnostics: {
          sampledAt: new Date(at).toISOString(),
          readyExisting,
          acceptingNew: readyExisting,
          draining: false,
          ...(inactive ? { inactive: true, inactiveReason: "liveTVServerNodes" as const } : {}),
        },
      },
    });
    const idle = tv(true, true);
    expect(clusterNodeHealth(base, idle, false)).toBe("off");
    expect(nodeHealthItem(idle, false, "off", at)).toMatchObject({
      level: "off",
      statusLabel: "Idle",
      summary: "Not running Live TV. Live TV is set to run on the server nodes.",
    });
    // A real readiness failure still shows, idle or not.
    expect(clusterNodeHealth(base, tv(false, true), false)).toBe("error");
    expect(clusterNodeHealth(base, tv(true, false), false)).toBe("ok");
  });
});

describe("Live TV placement on the Cluster page", () => {
  it("names the unavailable Live TV node in the failover sentence", async () => {
    renderApp("/cluster", { cluster: true, liveTVWorker: "offline" });
    expect(
      await screen.findByText(
        "tv-box is offline. Live TV runs on den, attic until tv-box is back.",
        {},
        WAIT,
      ),
    ).toBeInTheDocument();
  });

  it("calls a node idle by placement Idle in Health, as Nodes does", async () => {
    renderApp("/cluster", { cluster: true, liveTVWorker: "idle" });
    const heading = await screen.findByRole("heading", { name: "Health" }, WAIT);
    const panel = heading.closest("section") ?? heading.parentElement!.parentElement!;
    const row = (await within(panel as HTMLElement).findByText("tv-box", {}, WAIT)).closest("li")!;
    expect(within(row).getByText("Idle")).toBeInTheDocument();
    expect(within(row).queryByText("Healthy")).toBeNull();
    fireEvent.click(screen.getByRole("tab", { name: "Nodes" }));
    const nodes = await screen.findByRole("table", {}, WAIT);
    const tvRow = within(nodes).getByText("tv-box").closest("tr")!;
    expect(within(tvRow).getByText("Idle")).toBeInTheDocument();
  });
});

describe("Cluster details elsewhere", () => {
  it("names this node on an Overview stream it serves, beside the stream's other badges", async () => {
    renderApp("/", { cluster: true });
    const sam = (await screen.findByText(/Sam Rivera · Living Room/, {}, WAIT)).closest("li")!;
    const node = await within(sam).findByTitle("Node", {}, WAIT);
    expect(node).toHaveTextContent("den");
    // In the same badge row as the playback decision and source.
    expect(node.parentElement).toContainElement(
      within(sam).getByText(/^(Transcoding|Direct stream|Direct play)$/),
    );
  });

  it("names the peer node on an Overview stream another node serves", async () => {
    renderApp("/", { cluster: true }, (fake) => {
      const fetch = fake.fetch;
      fake.fetch = async (...args) => {
        const response = await fetch(...args);
        if (!String(args[0]).endsWith("/status/sessions")) return response;
        const body = (await response.json()) as { value: Record<string, unknown>[] };
        for (const s of body.value) s.node = "n-attic";
        return new Response(JSON.stringify(body));
      };
    });
    const sam = (await screen.findByText(/Sam Rivera · Living Room/, {}, WAIT)).closest("li")!;
    expect(await within(sam).findByTitle("Node", {}, WAIT)).toHaveTextContent("attic");
  });

  it("shows no node badge on Overview for a standalone server", async () => {
    renderApp("/");
    const sam = (await screen.findByText(/Sam Rivera · Living Room/, {}, WAIT)).closest("li")!;
    expect(within(sam).queryByTitle("Node")).toBeNull();
  });

  it("edits the local weight from the cluster node drawer", async () => {
    const { fake } = renderApp("/cluster?tab=nodes", { cluster: true });
    const denRow = await screen.findByRole("row", { name: /den/ }, WAIT);
    fireEvent.click(within(denRow).getByRole("link", { name: "den" }));
    const drawer = await screen.findByRole("dialog", { name: /den/ }, WAIT);
    const weight = await within(drawer).findByLabelText("Share weight", {}, WAIT);
    await waitFor(() => expect(weight).toBeEnabled(), WAIT);
    fireEvent.change(weight, { target: { value: "3" } });
    fireEvent.click(await within(drawer).findByRole("button", { name: "Save changes" }, WAIT));
    await waitFor(
      () => expect(calls(fake, "POST", "/cluster/nodes/n-den/control")).toHaveLength(1),
      WAIT,
    );
    expect(calls(fake, "POST", "/cluster/nodes/n-den/control")[0]!.body).toMatchObject({
      boot: "boot-n-den",
      patch: { weight: 3 },
    });
  });

  it("hides node weight on a standalone server", async () => {
    renderApp("/server");
    await screen.findByLabelText("Server name", {}, WAIT);
    expect(screen.queryByLabelText("Node weight")).toBeNull();
  });

  it("shows which node holds each backup and saves a shared folder", async () => {
    const { fake } = renderApp("/maintenance/backups", { cluster: true });
    const snaps = await screen.findByRole("region", { name: "Snapshots" }, WAIT);
    expect(await within(snaps).findByText("den (this node)", {}, WAIT)).toBeInTheDocument();
    expect(within(snaps).getByText("attic")).toBeInTheDocument();
    const remote = fake.state.backups.find((b) => b.remote)!;
    fireEvent.click(within(snaps).getByText("attic"));
    const drawer = await screen.findByRole("dialog", { name: "Snapshot" });
    expect(within(drawer).getByText(remote.name)).toBeInTheDocument();
    expect(within(drawer).getByRole("button", { name: "Download" })).toBeDisabled();
    expect(within(drawer).getByRole("button", { name: "Restore" })).toBeDisabled();
    expect(
      within(drawer).getByText("Stored on attic: download it from that node's admin page"),
    ).toBeVisible();
    fireEvent.click(within(drawer).getByRole("button", { name: "Close" }));
    const dir = await screen.findByLabelText("Shared backup folder", {}, WAIT);
    fireEvent.change(dir, { target: { value: "/mnt/backups/ether" } });
    fireEvent.click(screen.getByRole("button", { name: /Save changes/ }));
    await waitFor(() => expect(calls(fake, "POST", "/adoption/backups/settings")).toHaveLength(1));
    expect(calls(fake, "POST", "/adoption/backups/settings")[0]!.body).toEqual({
      intervalHours: 24,
      retain: 7,
      sharedDir: "/mnt/backups/ether",
      skipOnAirMedia: false,
    });
  });

  it("has no shared folder or location column on a standalone server", async () => {
    renderApp("/maintenance/backups");
    const snaps = await screen.findByRole("region", { name: "Snapshots" }, WAIT);
    await within(snaps).findByRole("table", {}, WAIT);
    expect(within(snaps).queryByText("Location")).toBeNull();
    expect(screen.queryByLabelText("Shared backup folder")).toBeNull();
  });

  it("shows this node's share of provider connections", async () => {
    renderApp("/sources/usenet", { cluster: true });
    expect(
      await screen.findByText(/6 of 7 connections busy · this node: 7 of 20 connections/, {}, WAIT),
    ).toBeInTheDocument();
  });

  it("shows this node's share of debrid API connections", async () => {
    renderApp("/sources/debrid", { cluster: true });
    const list = await screen.findByRole("region", { name: "Debrid providers" }, WAIT);
    expect(
      (await within(list).findAllByText(/this node: 2 of 6 API connections/, {}, WAIT)).length,
    ).toBeGreaterThan(0);
  });

  it("shows no node share on a standalone server", async () => {
    renderApp("/sources/usenet");
    expect(await screen.findByText(/6 of 20 connections busy/, {}, WAIT)).toBeInTheDocument();
    expect(screen.queryByText(/this node:/)).toBeNull();
  });
});
