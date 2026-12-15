import { fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { expect, it, vi } from "vitest";
import { AddViewerDrawer } from "../pages/viewers/ManageViewers";

const FRONTENDS = [
  {
    descriptor: { id: "jellyfin" },
    enabled: true,
    status: { connectUrls: ["http://192.168.1.2:8096"], addresses: ["192.168.1.2:8096"] },
  },
  {
    descriptor: { id: "plex" },
    enabled: true,
    status: { connectUrls: [], addresses: [] },
  },
  {
    descriptor: { id: "stremio" },
    enabled: false,
    status: { connectUrls: [], addresses: [] },
  },
];

/** Answer the frontends lookup, and delegate everything else to `create`. */
function stubFetch(create: (url: string, init?: RequestInit) => Promise<Response>) {
  const fetchMock = vi.fn(async (input: string, init?: RequestInit) => {
    if (String(input).includes("/frontends")) {
      return new Response(JSON.stringify(FRONTENDS), { status: 200 });
    }
    return create(String(input), init);
  });
  vi.stubGlobal("fetch", fetchMock);
  return fetchMock;
}

function drawer() {
  return screen.getByRole("dialog", { name: "Add viewer" });
}

it("creates an invite-only viewer and shows a shareable link", async () => {
  const fetchMock = stubFetch(
    async () =>
      new Response(JSON.stringify({ id: 3, url: "/ether/me#invite=secret" }), { status: 200 }),
  );
  const updated = vi.fn();
  render(<AddViewerDrawer open onClose={() => {}} onCreated={updated} />);
  fireEvent.change(screen.getByLabelText("Their name"), { target: { value: "Guest" } });
  const footer = within(drawer().querySelector("footer")!);
  expect(footer.getByRole("button", { name: "Cancel" })).toBeInTheDocument();
  fireEvent.click(footer.getByRole("button", { name: "Continue" }));
  fireEvent.click(await screen.findByRole("radio", { name: /Send an invite link/ }));
  expect(
    screen.getByText("They set their own password or link their Plex account at /ether/me."),
  ).toBeInTheDocument();
  fireEvent.click(footer.getByRole("button", { name: "Create invite" }));
  expect(await screen.findByText(/\/ether\/me#invite=secret/)).toBeInTheDocument();
  expect(screen.getByText("How to connect")).toBeInTheDocument();
  expect(screen.getByRole("heading", { name: "Jellyfin" })).toBeInTheDocument();
  expect(screen.getByText(/Server address: http:\/\/192\.168\.1\.2:8096/)).toBeInTheDocument();
  expect(screen.queryByRole("heading", { name: "Stremio" })).not.toBeInTheDocument();
  expect(updated).toHaveBeenCalledOnce();
  const createCall = fetchMock.mock.calls.find(([url]) => String(url).includes("/users/invite"))!;
  const [url, init] = createCall as unknown as [string, RequestInit];
  expect(url).toBe("/ether/api/users/invite");
  expect(JSON.parse(String(init.body))).toEqual({ display: "Guest" });
  expect(within(drawer()).getByRole("button", { name: /Copy as message/ })).toBeInTheDocument();
  expect(footer.getByRole("button", { name: "Done" })).toBeInTheDocument();
});

it("explains Plex sharing without creating anything in Ether", async () => {
  const fetchMock = stubFetch(async () => new Response("{}", { status: 200 }));
  const updated = vi.fn();
  render(<AddViewerDrawer open onClose={() => {}} onCreated={updated} />);
  fireEvent.change(screen.getByLabelText("Their name"), { target: { value: "Pat" } });
  fireEvent.click(screen.getByRole("button", { name: "Continue" }));
  fireEvent.click(await screen.findByRole("radio", { name: /Share with their Plex account/ }));
  const link = screen.getByRole("link", { name: "Plex.tv" });
  expect(link).toHaveAttribute(
    "href",
    "https://app.plex.tv/desktop/#!/settings/manage-library-access",
  );
  expect(
    screen.getByText(/they appear here automatically within a few minutes/),
  ).toBeInTheDocument();
  fireEvent.click(screen.getByRole("button", { name: "Continue" }));
  expect(await screen.findByText("How to connect")).toBeInTheDocument();
  expect(
    screen.getByText(
      "Share your server with their Plex account on plex.tv. They appear here automatically within a few minutes.",
    ),
  ).toBeInTheDocument();
  expect(updated).not.toHaveBeenCalled();
  expect(fetchMock.mock.calls.filter(([url]) => String(url).includes("/users/"))).toHaveLength(0);
});

it("copies a friendly message for a local viewer", async () => {
  stubFetch(async () => new Response(JSON.stringify({ id: 9 }), { status: 201 }));
  const writeText = vi.fn(async (_text: string) => {});
  Object.assign(navigator, { clipboard: { writeText } });
  render(<AddViewerDrawer open onClose={() => {}} onCreated={() => {}} />);
  fireEvent.change(screen.getByLabelText("Their name"), { target: { value: "Riley Fox" } });
  fireEvent.click(screen.getByRole("button", { name: "Continue" }));
  expect(screen.getByLabelText("Username")).toHaveValue("riley-fox");
  fireEvent.change(screen.getByLabelText("Password"), {
    target: { value: "a-very-long-password" },
  });
  fireEvent.change(screen.getByLabelText("Confirm password"), {
    target: { value: "a-very-long-password" },
  });
  fireEvent.click(screen.getByRole("button", { name: "Create viewer" }));
  expect(await screen.findByText("How to connect")).toBeInTheDocument();
  fireEvent.click(screen.getByRole("button", { name: /Copy as message/ }));
  await waitFor(() => expect(writeText).toHaveBeenCalledOnce());
  const message = String(writeText.mock.calls[0]![0]);
  expect(message).toContain("Hi Riley Fox, you can watch on my Ether server.");
  expect(message).toContain("Your username is riley-fox.");
  expect(message).toContain("Jellyfin:");
  expect(message).toContain("http://192.168.1.2:8096");
  expect(message).toContain(`${window.location.origin}/ether/me`);
});

it("uses the server's published portalUrl across local, invite, and plex viewer paths", async () => {
  const publishedPortal = "https://watch.example.com/ether/me";
  const publishedFrontends = FRONTENDS.map((f) => ({ ...f, portalUrl: publishedPortal }));
  const stubPublished = (create: (url: string, init?: RequestInit) => Promise<Response>) => {
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: string, init?: RequestInit) => {
        if (String(input).includes("/frontends")) {
          return new Response(JSON.stringify(publishedFrontends), { status: 200 });
        }
        return create(String(input), init);
      }),
    );
  };

  // Local viewer: Quick Connect uses publishedPortal instead of window.location.origin.
  stubPublished(async () => new Response(JSON.stringify({ id: 10 }), { status: 201 }));
  const { unmount: unmountLocal } = render(
    <AddViewerDrawer open onClose={() => {}} onCreated={() => {}} />,
  );
  fireEvent.change(screen.getByLabelText("Their name"), { target: { value: "Alex" } });
  fireEvent.click(screen.getByRole("button", { name: "Continue" }));
  fireEvent.change(screen.getByLabelText("Password"), {
    target: { value: "a-very-long-password" },
  });
  fireEvent.change(screen.getByLabelText("Confirm password"), {
    target: { value: "a-very-long-password" },
  });
  fireEvent.click(screen.getByRole("button", { name: "Create viewer" }));
  expect(await screen.findByText(/How to connect/)).toBeInTheDocument();
  expect(screen.getByText(new RegExp(publishedPortal))).toBeInTheDocument();
  expect(screen.queryByText(new RegExp(window.location.origin))).not.toBeInTheDocument();
  unmountLocal();

  // Plex viewer: Jellyfin Quick Connect card also uses publishedPortal.
  stubPublished(async () => new Response("{}", { status: 200 }));
  const { unmount: unmountPlex } = render(
    <AddViewerDrawer open onClose={() => {}} onCreated={() => {}} />,
  );
  fireEvent.change(screen.getByLabelText("Their name"), { target: { value: "Sam" } });
  fireEvent.click(screen.getByRole("button", { name: "Continue" }));
  fireEvent.click(await screen.findByRole("radio", { name: /Share with their Plex account/ }));
  fireEvent.click(screen.getByRole("button", { name: "Continue" }));
  expect(await screen.findByText(/How to connect/)).toBeInTheDocument();
  expect(screen.getByText(new RegExp(publishedPortal))).toBeInTheDocument();
  unmountPlex();

  // Invite viewer: Quick Connect uses publishedPortal.
  stubPublished(
    async () =>
      new Response(JSON.stringify({ id: 11, url: `${publishedPortal}#invite=tok` }), {
        status: 201,
      }),
  );
  render(<AddViewerDrawer open onClose={() => {}} onCreated={() => {}} />);
  fireEvent.change(screen.getByLabelText("Their name"), { target: { value: "Taylor" } });
  fireEvent.click(screen.getByRole("button", { name: "Continue" }));
  fireEvent.click(await screen.findByRole("radio", { name: /Send an invite link/ }));
  fireEvent.click(screen.getByRole("button", { name: "Create invite" }));
  expect(await screen.findByText(/How to connect/)).toBeInTheDocument();
  expect(
    screen.getByText(/approve the code from the app at https:\/\/watch\.example\.com\/ether\/me/),
  ).toBeInTheDocument();
});
