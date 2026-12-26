import { fireEvent, screen, waitFor, within } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { api } from "../../lib/api";
import type { ClusterConsole, ClusterControl, ClusterStatus } from "../../lib/types";
import { renderApp } from "../../test/harness";

const WAIT = { timeout: 4000 };

async function openNodeDrawer(name: string) {
  const row = await screen.findByRole("row", { name: new RegExp(name) }, WAIT);
  fireEvent.click(within(row).getByRole("link", { name }));
  return screen.findByRole("dialog", { name: new RegExp(name) }, WAIT);
}

describe("Cluster › Transcode offload controls and remote encodes", () => {
  afterEach(() => {
    vi.restoreAllMocks();
  });

  it("renders the switch inside NodeDrawer Settings for a full-server node with working HW encoder and toggles via updateClusterControl", async () => {
    const updateSpy = vi.spyOn(api, "updateClusterControl");
    renderApp("/cluster?tab=nodes", { cluster: true });

    const drawer = await openNodeDrawer("den");
    const settingsBlock = drawer.querySelector("#cluster-node-settings");
    expect(settingsBlock).not.toBeNull();

    const toggle = await within(drawer).findByRole(
      "switch",
      { name: "Accept transcodes from other nodes" },
      WAIT,
    );
    expect(settingsBlock).toContainElement(toggle);
    expect(
      within(drawer).getByText(
        "Let other nodes send video conversions here when this node has room.",
      ),
    ).toBeInTheDocument();
    await waitFor(() => expect(toggle).toBeEnabled(), WAIT);
    expect(toggle).not.toBeChecked();

    fireEvent.click(toggle);
    await waitFor(
      () =>
        expect(updateSpy).toHaveBeenCalledWith(
          "n-den",
          expect.objectContaining({
            boot: "boot-n-den",
            patch: { acceptRemoteTranscodes: true },
          }),
        ),
      WAIT,
    );
  });

  it("does not offer the switch when hardwareEncoderWorking is false and acceptRemoteTranscodes is false", async () => {
    let controlLoaded = false;
    renderApp("/cluster?tab=nodes", { cluster: true }, (fake) => {
      const baseFetch = fake.fetch;
      fake.fetch = async (input, init) => {
        const response = await baseFetch(input, init);
        const path = new URL(String(input), "http://localhost").pathname;
        if (path.endsWith("/cluster/")) {
          const status = (await response.json()) as ClusterStatus;
          status.self.caps.hardwareEncoderWorking = false;
          status.self.caps.acceptRemoteTranscodes = false;
          for (const n of status.nodes ?? []) {
            if (n.id === "n-den") {
              n.caps.hardwareEncoderWorking = false;
              n.caps.acceptRemoteTranscodes = false;
            }
          }
          return Response.json(status);
        }
        if (path.endsWith("/cluster/nodes/n-den/control")) {
          const control = (await response.json()) as ClusterControl;
          control.observed.hardwareEncoderWorking = false;
          control.observed.acceptRemoteTranscodes = false;
          controlLoaded = true;
          return Response.json(control);
        }
        return response;
      };
    });

    const drawer = await openNodeDrawer("den");
    await within(drawer).findByRole("switch", { name: "Pause new streams" }, WAIT);
    await waitFor(() => expect(controlLoaded).toBe(true), WAIT);
    expect(
      within(drawer).queryByRole("switch", { name: "Accept transcodes from other nodes" }),
    ).toBeNull();
  });

  it("does not offer the switch on a specialist transcode-only node", async () => {
    renderApp("/cluster?tab=nodes", { cluster: true }, (fake) => {
      const baseFetch = fake.fetch;
      fake.fetch = async (input, init) => {
        const response = await baseFetch(input, init);
        const path = new URL(String(input), "http://localhost").pathname;
        if (path.endsWith("/cluster/")) {
          const status = (await response.json()) as ClusterStatus;
          for (const n of status.nodes ?? []) {
            if (n.id === "n-attic") {
              n.caps.roles = ["transcode"];
              n.caps.hardwareEncoderWorking = true;
            }
          }
          return Response.json(status);
        }
        return response;
      };
    });

    const drawer = await openNodeDrawer("attic");
    const weight = await within(drawer).findByLabelText("Share weight", {}, WAIT);
    await waitFor(() => expect(weight).toBeEnabled(), WAIT);
    expect(
      within(drawer).queryByRole("switch", { name: "Accept transcodes from other nodes" }),
    ).toBeNull();
  });

  it("disables the switch with env-locked copy when reason is env_locked", async () => {
    renderApp("/cluster?tab=nodes", { cluster: true }, (fake) => {
      const baseFetch = fake.fetch;
      fake.fetch = async (input, init) => {
        const response = await baseFetch(input, init);
        const path = new URL(String(input), "http://localhost").pathname;
        if (path.endsWith("/cluster/nodes/n-den/control")) {
          const control = (await response.json()) as ClusterControl;
          control.observed.hardwareEncoderWorking = true;
          control.observed.acceptRemoteTranscodes = true;
          control.capabilities = control.capabilities.map((cap) =>
            cap.key === "acceptRemoteTranscodes"
              ? { ...cap, supported: false, reason: "env_locked" }
              : cap,
          );
          return Response.json(control);
        }
        return response;
      };
    });

    const drawer = await openNodeDrawer("den");
    const toggle = await within(drawer).findByRole(
      "switch",
      { name: "Accept transcodes from other nodes" },
      WAIT,
    );
    await within(drawer).findByText("Set by environment", {}, WAIT);
    expect(toggle).toBeDisabled();
    expect(toggle).toBeChecked();
  });

  it("keeps the switch visible with unavailable copy when already enabled and hardware encoder stops working", async () => {
    renderApp("/cluster?tab=nodes", { cluster: true }, (fake) => {
      const baseFetch = fake.fetch;
      fake.fetch = async (input, init) => {
        const response = await baseFetch(input, init);
        const path = new URL(String(input), "http://localhost").pathname;
        if (path.endsWith("/cluster/")) {
          const status = (await response.json()) as ClusterStatus;
          status.self.caps.hardwareEncoderWorking = false;
          status.self.caps.acceptRemoteTranscodes = true;
          for (const n of status.nodes ?? []) {
            if (n.id === "n-den") {
              n.caps.hardwareEncoderWorking = false;
              n.caps.acceptRemoteTranscodes = true;
            }
          }
          return Response.json(status);
        }
        if (path.endsWith("/cluster/nodes/n-den/control")) {
          const control = (await response.json()) as ClusterControl;
          control.observed.hardwareEncoderWorking = false;
          control.observed.acceptRemoteTranscodes = true;
          return Response.json(control);
        }
        return response;
      };
    });

    const drawer = await openNodeDrawer("den");
    const toggle = await within(drawer).findByRole(
      "switch",
      { name: "Accept transcodes from other nodes" },
      WAIT,
    );
    await within(drawer).findByText("Hardware encoder unavailable", {}, WAIT);
    await waitFor(() => expect(toggle).toBeEnabled(), WAIT);
    expect(toggle).toBeChecked();
  });

  it("displays active remote encodes served for other nodes inside NodeDrawer", async () => {
    const consolePayload: ClusterConsole = {
      sampledAt: new Date().toISOString(),
      truncated: false,
      assignments: [
        {
          sessionId: "sess-remote-1",
          sourceNodeId: "n-source",
          encoderNodeId: "n-den",
          controllerNodeId: "n-source",
          generation: 1,
          encoder: "h264_videotoolbox",
          playback: {
            title: "Arrival",
            viewer: "Sam",
            video: "1080p H.264",
          },
        },
        {
          sessionId: "sess-local-1",
          sourceNodeId: "n-den",
          encoderNodeId: "n-den",
          controllerNodeId: "n-den",
          generation: 1,
          encoder: "h264_videotoolbox",
          playback: {
            title: "Local Film",
            viewer: "Alex",
            video: "720p H.264",
          },
        },
      ],
      events: [],
    };

    renderApp("/cluster?tab=nodes", { cluster: true }, (fake) => {
      const baseFetch = fake.fetch;
      fake.fetch = async (input, init) => {
        const path = new URL(String(input), "http://localhost").pathname;
        if (path.endsWith("/cluster/console")) {
          return Response.json(consolePayload);
        }
        return baseFetch(input, init);
      };
    });

    const drawer = await openNodeDrawer("den");
    await within(drawer).findByText("Transcodes for other nodes", {}, WAIT);
    expect(within(drawer).getByText("Arrival")).toBeInTheDocument();
    expect(within(drawer).getByText("Sam · From source-02")).toBeInTheDocument();
    expect(within(drawer).getByText("1080p H.264 · h264_videotoolbox")).toBeInTheDocument();
    expect(within(drawer).queryByText("Local Film")).toBeNull();
  });
});
