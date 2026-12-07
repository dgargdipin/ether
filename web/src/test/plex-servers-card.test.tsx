import { act, cleanup, fireEvent, screen, waitFor, within } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { calls, renderApp } from "./harness";

afterEach(cleanup);

it("keeps Plex inside the shared grid and persists only the global flag", async () => {
  const { fake } = renderApp("/services/overview");
  const card = await screen.findByRole("article", { name: "Plex Media Server Sync" });
  await waitFor(() => expect(within(card).getByRole("switch")).toBeEnabled());
  const grid = card.closest("ul")!;
  expect(grid).toBeTruthy();
  // The watch-sync grid: Plex Media Server Sync, Trakt, Simkl and MDBList.
  expect(within(grid).getAllByRole("article")).toHaveLength(4);
  expect(within(grid).getByRole("article", { name: /MDBList/ })).toBeInTheDocument();
  expect(
    within(card).getByText(
      "Keeps watch state in step with your own Plex Media Servers, per viewer.",
    ),
  ).toBeInTheDocument();
  expect(within(card).getByText("On")).toBeInTheDocument();
  fireEvent.click(within(card).getByRole("switch"));
  await waitFor(() => expect(fake.state.config.plexServers?.enabled).toBe(false));
  expect(calls(fake, "PUT", "/config/plexservers")[0]?.body).toEqual({ enabled: false });
  expect(within(card).getByText("Off")).toBeInTheDocument();
  fireEvent.click(within(card).getByRole("switch"));
  await waitFor(() => expect(fake.state.config.plexServers?.enabled).toBe(true));
  expect(within(card).getByRole("link", { name: "Manage Plex Media Server Sync" })).toHaveAttribute(
    "href",
    "/services/plexservers",
  );
});

it.each([false, true])("shows setup and attention status (problem=%s)", async (problem) => {
  renderApp("/services/overview", {}, (f) => {
    (f.state as unknown as { plexServers: unknown[] }).plexServers = problem
      ? [{ id: 1, name: "PMS", problem: "token", viewers: [] }]
      : [];
  });
  const card = await screen.findByRole("article", { name: "Plex Media Server Sync" });
  await waitFor(() => expect(within(card).getByRole("switch")).toBeEnabled());
  expect(within(card).getByText(problem ? "Needs attention" : "Off")).toBeInTheDocument();
  expect(
    within(card).getByRole(problem ? "link" : "button", {
      name: problem ? "Manage Plex Media Server Sync" : "Set up Plex Media Server Sync",
    }),
  ).toBeInTheDocument();
});

it("holds sibling switches during a Plex save and restores state after failure", async () => {
  let release!: () => void;
  const { fake } = renderApp("/services/overview", {}, (f) => {
    const original = f.fetch;
    f.fetch = async (input, init) => {
      if (String(input).endsWith("/config/plexservers") && init?.method === "PUT") {
        await new Promise<void>((resolve) => {
          release = resolve;
        });
        return new Response(JSON.stringify({ error: "save_failed", message: "Failed" }), {
          status: 500,
        });
      }
      return original(input, init);
    };
  });
  const toggle = await screen.findByRole("switch", { name: "Plex Media Server Sync enabled" });
  await waitFor(() => expect(toggle).toBeEnabled());
  fireEvent.click(toggle);
  await waitFor(() => expect(release).toBeTypeOf("function"));
  expect(toggle).toBeDisabled();
  expect(screen.getByRole("switch", { name: "Trakt enabled" })).toBeDisabled();
  expect(screen.getByRole("switch", { name: "Simkl enabled" })).toBeDisabled();
  await act(async () => release());
  await waitFor(() => expect(toggle).toBeEnabled());
  expect(toggle).toBeChecked();
  expect(fake.state.config.plexServers?.enabled).toBe(true);
});

it("opens the Plex management tab and edits servers inline", async () => {
  renderApp("/services/overview");
  fireEvent.click(await screen.findByRole("link", { name: "Manage Plex Media Server Sync" }));
  expect(await screen.findByRole("tab", { name: "Plex Media Server Sync" })).toHaveAttribute(
    "aria-selected",
    "true",
  );
  expect(await screen.findByRole("link", { name: "Alex Rivera" })).toHaveAttribute(
    "href",
    "/viewers/1/sign-in?signin=sync",
  );
  fireEvent.click(screen.getByRole("button", { name: "Add server" }));
  expect(await screen.findByRole("region", { name: "Add server" })).toBeVisible();
  expect(screen.getByLabelText("Address")).toBeInTheDocument();
  expect(screen.queryByRole("dialog")).toBeNull();
});

it("starts Plex setup when both the integration and its server list are empty", async () => {
  renderApp("/services/overview", {}, (f) => {
    f.state.config.plexServers = { enabled: false };
    (f.state as unknown as { plexServers: unknown[] }).plexServers = [];
  });
  expect(screen.queryByRole("tab", { name: "Plex Media Server Sync" })).toBeNull();
  const button = await screen.findByRole("button", { name: "Set up Plex Media Server Sync" });
  await waitFor(() => expect(button).toBeEnabled());
  fireEvent.click(button);
  const setup = await screen.findByRole("dialog", { name: "Set up Plex Media Server Sync" });
  expect(within(setup).getByLabelText("Address")).toBeVisible();
});

it("refreshes Plex management after removing a server", async () => {
  const confirm = vi.spyOn(window, "confirm").mockReturnValue(true);
  renderApp("/services/overview");
  fireEvent.click(await screen.findByRole("link", { name: "Manage Plex Media Server Sync" }));
  fireEvent.click(await screen.findByRole("button", { name: "Edit" }));
  const editor = await screen.findByRole("region", { name: "Edit Plex Media Server" });
  fireEvent.click(within(editor).getByRole("button", { name: "Remove server" }));
  await waitFor(() =>
    expect(screen.queryByRole("tab", { name: "Plex Media Server Sync" })).toBeNull(),
  );
  const card = await screen.findByRole("article", { name: "Plex Media Server Sync" });
  expect(within(card).getByText("Off")).toBeVisible();
  confirm.mockRestore();
});
