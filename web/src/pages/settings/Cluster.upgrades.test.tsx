import { fireEvent, screen, waitFor, within } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { api } from "../../lib/api";
import type { ClusterStatus } from "../../lib/types";
import { calls, renderApp } from "../../test/harness";

const WAIT = { timeout: 4000 };

async function openNodeDrawer(name: string) {
  const row = await screen.findByRole("row", { name: new RegExp(name) }, WAIT);
  fireEvent.click(within(row).getByRole("link", { name }));
  return screen.findByRole("dialog", { name: new RegExp(name) }, WAIT);
}

describe("Cluster › Upgrades, owner review fixes and node controls", () => {
  afterEach(() => {
    vi.restoreAllMocks();
  });

  it("renders KPIs and Health on Overview without repeating the Nodes list or Recent activity", async () => {
    renderApp("/cluster", { cluster: true });

    await screen.findByText("Active streams", {}, WAIT);
    expect(screen.getByText("Release")).toBeInTheDocument();
    expect(screen.getByText("Cluster health")).toBeInTheDocument();
    const attention = screen.getByRole("region", { name: "Needs attention" });
    expect(attention).toBeInTheDocument();
    expect(attention.className).not.toMatch(/bg-danger|bg-warning/);
    expect(within(attention).queryByRole("link", { name: "Fix" })).toBeNull();
    expect(within(attention).getByRole("link", { name: "garage" })).toHaveAttribute(
      "href",
      "/cluster?tab=nodes&node=n-garage&area=status",
    );

    // Leader name links directly to the node drawer on the Nodes tab.
    const leaderLink = screen.getAllByRole("link", { name: "den" })[0]!;
    expect(leaderLink).toHaveAttribute("href", "/cluster?tab=nodes&node=n-den&area=status");

    // Overview must not repeat the Nodes card list or show broken Recent activity.
    expect(screen.queryByRole("heading", { name: "Nodes" })).toBeNull();
    expect(screen.queryByText("Recent activity")).toBeNull();
    expect(screen.queryByText("Not reported")).toBeNull();
  });

  it("removes Manage this node and Rolling updates card from the Nodes tab", async () => {
    renderApp("/cluster?tab=nodes", { cluster: true });

    await screen.findByRole("row", { name: /den/ }, WAIT);

    expect(screen.queryByRole("button", { name: "Manage this node" })).toBeNull();
    expect(screen.queryByText("Rolling updates")).toBeNull();
    expect(screen.queryByText("Cluster updates")).toBeNull();

    // Filter toolbar has search + Role + Status pickers only.
    expect(screen.getByLabelText("Filter nodes")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Role" })).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Status" })).toBeInTheDocument();

    // Cluster header holds primary Add node + overflow menu with Rolling update settings.
    expect(screen.getByRole("button", { name: /Add node/ })).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Cluster actions" })).toBeInTheDocument();
  });

  it("toggles Pause new streams via nodecontrol without ever showing Not reported", async () => {
    const updateSpy = vi.spyOn(api, "updateClusterControl");
    renderApp("/cluster?tab=nodes", { cluster: true });

    const drawer = await openNodeDrawer("den");
    // Drawers must use plain section headings with dividers, never bordered inset cards.
    expect(drawer.querySelector(".rounded-xl.border")).toBeNull();
    const pauseSwitch = await within(drawer).findByRole(
      "switch",
      { name: "Pause new streams" },
      WAIT,
    );
    await waitFor(() => expect(pauseSwitch).toBeEnabled(), WAIT);
    expect(pauseSwitch).not.toBeChecked();
    expect(within(drawer).queryByText("Not reported")).toBeNull();

    fireEvent.click(pauseSwitch);
    await waitFor(
      () =>
        expect(updateSpy).toHaveBeenCalledWith(
          "n-den",
          expect.objectContaining({
            boot: "boot-n-den",
            patch: { draining: true },
          }),
        ),
      WAIT,
    );
  });

  it("shows Remove offline node in the drawer header menu and calls DELETE /cluster/nodes/{id}", async () => {
    const { fake } = renderApp("/cluster?tab=nodes", { cluster: true });

    const drawer = await openNodeDrawer("garage");
    const menuBtn = await within(drawer).findByRole("button", { name: "Node actions" }, WAIT);
    // Header overflow button must not autofocus when opening the drawer.
    expect(menuBtn).not.toHaveFocus();
    fireEvent.click(menuBtn);

    const removeItem = await screen.findByRole("menuitem", { name: "Remove offline node" }, WAIT);
    fireEvent.click(removeItem);

    const confirm = await screen.findByRole("dialog", { name: "Remove offline node?" }, WAIT);
    fireEvent.click(within(confirm).getByRole("button", { name: "Remove node" }));

    await waitFor(
      () => expect(calls(fake, "DELETE", "/cluster/nodes/n-garage")).toHaveLength(1),
      WAIT,
    );
    await waitFor(() => expect(screen.queryByRole("dialog", { name: /garage/ })).toBeNull(), WAIT);
  });

  it("shows the role selector on auto-managed clusters and shows the restart footer note ONLY when role changed", async () => {
    const updateSpy = vi.spyOn(api, "updateClusterControl");
    renderApp("/cluster?tab=nodes", { cluster: true });

    const drawer = await openNodeDrawer("attic");
    const weight = await within(drawer).findByLabelText("Share weight", {}, WAIT);
    await waitFor(() => expect(weight).toBeEnabled(), WAIT);

    // Clean state: Done only, no restart note.
    expect(within(drawer).getByRole("button", { name: "Done" })).toBeInTheDocument();
    expect(
      within(drawer).queryByText("Saving will pause new streams and restart this node."),
    ).toBeNull();

    // Dirty weight only: Save changes + Cancel, STILL NO restart note!
    fireEvent.change(weight, { target: { value: "4" } });
    expect(await within(drawer).findByRole("button", { name: "Save changes" }, WAIT)).toBeEnabled();
    expect(within(drawer).getByRole("button", { name: "Cancel" })).toBeInTheDocument();
    expect(
      within(drawer).queryByText("Saving will pause new streams and restart this node."),
    ).toBeNull();

    // Changing role shows the restart note and Save & restart button.
    const roleSelect = within(drawer).getByRole("button", { name: "Node role" });
    fireEvent.click(roleSelect);
    fireEvent.click(await screen.findByRole("option", { name: "Transcode only" }, WAIT));
    expect(
      await within(drawer).findByText(
        "Saving will pause new streams and restart this node.",
        {},
        WAIT,
      ),
    ).toBeInTheDocument();
    const saveRestart = await within(drawer).findByRole("button", { name: "Save & restart" }, WAIT);
    await waitFor(() => expect(saveRestart).toBeEnabled(), WAIT);

    // Reverting role back hides the restart note while keeping Save changes for weight.
    fireEvent.click(roleSelect);
    fireEvent.click(await screen.findByRole("option", { name: "Full server" }, WAIT));
    expect(
      within(drawer).queryByText("Saving will pause new streams and restart this node."),
    ).toBeNull();
    expect(within(drawer).getByRole("button", { name: "Save changes" })).toBeInTheDocument();

    // Change role again and save.
    fireEvent.click(roleSelect);
    fireEvent.click(await screen.findByRole("option", { name: "Transcode only" }, WAIT));
    const confirmSave = await within(drawer).findByRole("button", { name: "Save & restart" }, WAIT);
    await waitFor(() => expect(confirmSave).toBeEnabled(), WAIT);
    fireEvent.click(confirmSave);

    await waitFor(
      () =>
        expect(updateSpy).toHaveBeenCalledWith(
          "n-attic",
          expect.objectContaining({
            boot: "boot-n-attic",
            patch: { weight: 4, roles: ["transcode"] },
          }),
        ),
      WAIT,
    );
  });

  it("shows read-only deployment-managed role without Helm YAML or Unavailable buttons", async () => {
    renderApp("/cluster?tab=nodes", { cluster: true }, (fake) => {
      const baseFetch = fake.fetch;
      fake.fetch = async (input, init) => {
        const response = await baseFetch(input, init);
        const path = new URL(String(input), "http://localhost").pathname;
        if (path.endsWith("/cluster/")) {
          const status = (await response.json()) as ClusterStatus;
          status.deploymentManaged = true;
          return Response.json(status);
        }
        return response;
      };
    });

    const drawer = await openNodeDrawer("attic");
    await within(drawer).findByText("Managed by deployment file", {}, WAIT);
    expect(within(drawer).queryByLabelText("Node role")).toBeNull();
    expect(within(drawer).queryByText(/Helm/)).toBeNull();
    expect(within(drawer).queryByRole("button", { name: "Unavailable" })).toBeNull();
  });

  it("shows rolling update settings by default in Essentials mode on Maintenance › Updates when clustered", async () => {
    renderApp("/maintenance/updates", { cluster: true });

    await screen.findByText("Wait for playback to finish", {}, WAIT);
    await screen.findByText("Wait for older nodes before migrating", {}, WAIT);
    expect(screen.getByText("Rolling updates")).toBeInTheDocument();
    expect(screen.getByText("Database migrations")).toBeInTheDocument();
  });

  it("renders Rolling update settings drawer with plain headings and no inset bordered cards", async () => {
    renderApp("/cluster?tab=nodes", { cluster: true });

    const menu = await screen.findByRole("button", { name: "Cluster actions" }, WAIT);
    fireEvent.click(menu);
    fireEvent.click(await screen.findByRole("menuitem", { name: "Rolling update settings" }, WAIT));

    const drawer = await screen.findByRole("dialog", { name: "Rolling update settings" }, WAIT);
    await within(drawer).findByText("Wait for playback to finish", {}, WAIT);
    await within(drawer).findByText("Wait for older nodes before migrating", {}, WAIT);
    expect(within(drawer).getByText("Rolling updates")).toBeInTheDocument();
    expect(within(drawer).getByText("Database migrations")).toBeInTheDocument();
    expect(drawer.querySelector(".rounded-xl.border")).toBeNull();
  });
});
