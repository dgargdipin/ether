import { act, cleanup, fireEvent, screen, waitFor, within } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { calls, renderApp } from "./harness";

// The drawer loads lazily; give slow CI runners room.
const WAIT = { timeout: 8000 };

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
  expect(await screen.findByRole("tab", { name: "Media servers" })).toHaveAttribute(
    "aria-selected",
    "true",
  );
  expect(await screen.findByRole("link", { name: "Alex Rivera" })).toHaveAttribute(
    "href",
    "/viewers/1/sign-in?signin=sync",
  );
  const addServer = screen.getByRole("button", { name: "Add server" });
  expect(screen.getByRole("navigation", { name: "Media servers" }).parentElement).toContainElement(
    addServer,
  );
  fireEvent.click(addServer);
  expect(await screen.findByRole("region", { name: "Add server" })).toBeVisible();
  expect(screen.getByLabelText("Address")).toBeInTheDocument();
  expect(screen.queryByRole("dialog")).toBeNull();
});

it("starts Plex setup when both the integration and its server list are empty", async () => {
  renderApp("/services/overview", {}, (f) => {
    f.state.config.plexServers = { enabled: false };
    (f.state as unknown as { plexServers: unknown[] }).plexServers = [];
  });
  expect(await screen.findByRole("tab", { name: "Media servers" })).toBeVisible();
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
  expect(await screen.findByText("No Plex Media Servers yet.")).toBeVisible();
  fireEvent.click(screen.getByRole("tab", { name: "Overview" }));
  const card = await screen.findByRole("article", { name: "Plex Media Server Sync" });
  expect(within(card).getByText("Off")).toBeVisible();
  confirm.mockRestore();
});

it("manages each server type in its own list and saves Step Aside", async () => {
  const { fake } = renderApp("/services/plexservers?type=jellyfin");
  expect(await screen.findByRole("heading", { name: /Living room/ })).toBeVisible();
  const toggle = screen.getByRole("switch", { name: "Step aside for titles on this server" });
  fireEvent.click(toggle);
  await waitFor(() => expect(toggle).toBeChecked());
  expect(calls(fake, "PUT", "/media-servers/1/step-aside")[0]?.body).toEqual({ stepAside: true });
  fireEvent.click(screen.getByRole("button", { name: "Silo" }));
  expect(await screen.findByRole("heading", { name: /Home server/ })).toBeVisible();
  expect(screen.queryByRole("heading", { name: /Living room/ })).toBeNull();
  const addServer = screen.getByRole("button", { name: "Add server" });
  expect(screen.getByRole("navigation", { name: "Media servers" }).parentElement).toContainElement(
    addServer,
  );
  fireEvent.click(addServer);
  const drawer = await screen.findByRole("dialog", { name: "Add server" });
  expect(within(drawer).getByLabelText("Username")).toBeVisible();
});

it("shows why Silo refused to save a server", async () => {
  renderApp("/services/plexservers?type=silo", {}, (fake) => {
    const original = fake.fetch;
    fake.fetch = async (input, init) => {
      if (String(input).endsWith("/media-servers") && init?.method === "POST") {
        return Response.json(
          { error: { code: "rejected", message: "Pick a different profile." } },
          { status: 502 },
        );
      }
      return original(input, init);
    };
  });
  // Wait for the Silo list to load: an early click lands before the page is ready.
  expect(await screen.findByRole("heading", { name: /Home server/ }, WAIT)).toBeVisible();
  fireEvent.click(screen.getByRole("button", { name: "Add server" }));
  const drawer = await screen.findByRole("dialog", { name: "Add server" }, WAIT);
  fireEvent.change(within(drawer).getByLabelText("Address"), {
    target: { value: "https://silo.example" },
  });
  fireEvent.change(within(drawer).getByLabelText("Access token"), {
    target: { value: "example-token" },
  });
  fireEvent.click(within(drawer).getByRole("button", { name: "Save" }));
  expect(
    await within(drawer).findByText(
      "The server answered but refused the request. Pick a different profile.",
      {},
      WAIT,
    ),
  ).toBeVisible();
});

it("asks for a server when Plex sync is switched on from its own tab", async () => {
  const { fake } = renderApp("/services/plexservers", {}, (f) => {
    f.state.config.plexServers = { enabled: false };
    (f.state as unknown as { plexServers: unknown[] }).plexServers = [];
  });
  expect(await screen.findByText("No Plex Media Servers yet.", {}, WAIT)).toBeVisible();
  const toggle = screen.getByRole("switch", { name: /Plex Media Server Sync/ });
  await waitFor(() => expect(toggle).toBeEnabled());
  fireEvent.click(toggle);
  const setup = await screen.findByRole("dialog", { name: "Set up Plex Media Server Sync" }, WAIT);
  expect(within(setup).getByLabelText("Address")).toBeVisible();
  expect(calls(fake, "PUT", "/config/plexservers")).toHaveLength(0);
});

it("holds the switch on the Plex tab until its servers are known", async () => {
  let release!: () => void;
  const asked = new Promise<void>((resolve) => (release = resolve));
  renderApp("/services/plexservers", {}, (f) => {
    f.state.config.plexServers = { enabled: false };
    const original = f.fetch;
    f.fetch = async (input, init) => {
      if (String(input).endsWith("/plex-servers")) await asked;
      return original(input, init);
    };
  });
  const toggle = await screen.findByRole("switch", { name: /Plex Media Server Sync/ }, WAIT);
  expect(toggle).toBeDisabled();
  await act(async () => release());
  await waitFor(() => expect(toggle).toBeEnabled());
  // A server exists: the switch turns sync on without asking for another.
  fireEvent.click(toggle);
  await waitFor(() => expect(toggle).toBeChecked());
  expect(screen.queryByRole("dialog")).toBeNull();
});
