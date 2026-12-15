import { fireEvent, render, screen } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import Me from "../pages/me/Me";

afterEach(() => sessionStorage.clear());

function portalFetch(extra?: (url: string, init?: RequestInit) => Response | undefined) {
  return vi.fn(async (url: string, init?: RequestInit) => {
    const hit = extra?.(url, init);
    if (hit) return hit;
    if (url.endsWith("/bootstrap"))
      return new Response(JSON.stringify({ signInMethods: ["local", "plex"], version: "1" }));
    if (url.endsWith("/login"))
      return new Response(JSON.stringify({ token: "viewer-grant" }), { status: 200 });
    if (url.endsWith("/me/contact-info"))
      return new Response(
        JSON.stringify({ email: "", discord: "", whatsapp: "", telegram: "", note: "" }),
      );
    if (url.endsWith("/me/reports")) return new Response(JSON.stringify({ plays: [] }));
    if (url.endsWith("/quickconnect"))
      return new Response(JSON.stringify({ ok: true, device: "Living Room", app: "jellyfin" }));
    return new Response(JSON.stringify({ id: 1, username: "alice", title: "Alice" }));
  });
}

async function choosePassword() {
  fireEvent.click(await screen.findByRole("radio", { name: "Username & password" }));
}

it("shows a sign-in toggle and asks for a password only for that method", async () => {
  vi.stubGlobal("fetch", portalFetch());
  render(<Me />);
  expect(await screen.findByRole("radio", { name: "Sign in with Plex" })).toBeChecked();
  expect(screen.queryByLabelText("Username")).not.toBeInTheDocument();
  await choosePassword();
  expect(screen.getByLabelText("Username")).toBeInTheDocument();
  expect(screen.getByLabelText("Password")).toBeInTheDocument();
  expect(screen.queryByRole("button", { name: "Sign in with Plex" })).not.toBeInTheDocument();
});

it("offers only the sign-in methods this server configured", async () => {
  vi.stubGlobal(
    "fetch",
    portalFetch(() => undefined),
  );
  const fetchMock = vi.fn(async (url: string) => {
    if (url.endsWith("/bootstrap"))
      return new Response(JSON.stringify({ signInMethods: ["plex"], version: "1" }));
    return new Response(JSON.stringify({}));
  });
  vi.stubGlobal("fetch", fetchMock);
  render(<Me />);
  expect(await screen.findByRole("button", { name: "Sign in with Plex" })).toBeInTheDocument();
  expect(screen.queryByRole("radio")).not.toBeInTheDocument();
  expect(screen.queryByLabelText("Username")).not.toBeInTheDocument();
});

it("keeps owner-only Plex sign-in out of the viewer portal", async () => {
  vi.stubGlobal(
    "fetch",
    portalFetch((url) => {
      if (url.endsWith("/bootstrap"))
        return new Response(
          JSON.stringify({ signInMethods: ["local", "plex"], viewerSignInMethods: ["local"] }),
        );
    }),
  );
  render(<Me />);
  expect(await screen.findByLabelText("Username")).toBeInTheDocument();
  expect(screen.queryByText("Sign in with Plex")).not.toBeInTheDocument();
});

it("uses a separate portal credential to approve a device", async () => {
  const fetchMock = portalFetch((url, init) => {
    if (url.endsWith("/quickconnect")) {
      expect((init?.headers as Record<string, string>).Authorization).toBe("Bearer viewer-grant");
      return new Response(JSON.stringify({ ok: true, device: "Living Room", app: "jellyfin" }));
    }
    return undefined;
  });
  vi.stubGlobal("fetch", fetchMock);
  render(<Me />);
  await choosePassword();
  fireEvent.change(screen.getByLabelText("Username"), { target: { value: "alice" } });
  fireEvent.change(screen.getByLabelText("Password"), { target: { value: "secret" } });
  fireEvent.click(screen.getByRole("button", { name: "Sign in" }));
  const code = await screen.findByLabelText("Enter the code shown on your TV");
  fireEvent.change(code, { target: { value: "abc-123" } });
  expect(await screen.findByRole("heading", { name: "Device approved" })).toBeInTheDocument();
  expect(screen.getByText("Jellyfin on Living Room")).toBeInTheDocument();
  expect(document.querySelector("svg.ether-approve-pop")).toHaveClass("h-40", "w-40");
  const [, options] = fetchMock.mock.calls.find(([url]) => String(url).endsWith("/quickconnect"))!;
  expect((options?.headers as Record<string, string>)["X-Ether-Request"]).toBe("1");
  expect((options?.headers as Record<string, string>).Authorization).toBe("Bearer viewer-grant");
  expect(JSON.parse(String(options?.body))).toEqual({ code: "ABC123" });
  expect(localStorage.getItem("ether.viewerPortal")).toBeNull();
  expect(screen.queryByText("Favorites in Plex")).not.toBeInTheDocument();
  expect(screen.queryByText("Not interested")).not.toBeInTheDocument();
  expect(screen.queryByText("Browser push")).not.toBeInTheDocument();
  expect(screen.getByRole("heading", { name: "Sign-in methods" })).toBeInTheDocument();
  expect(screen.getByRole("heading", { name: "Devices" })).toBeInTheDocument();
});

it("renders Connect apps and Sign-in methods for a Plex-signed-in viewer and creates an app password", async () => {
  sessionStorage.setItem("ether.viewerPortal", "plex-portal-grant");
  const fetchMock = portalFetch((url, init) => {
    if (url.endsWith("/me/apps")) {
      expect((init?.headers as Record<string, string>).Authorization).toBe(
        "Bearer plex-portal-grant",
      );
      return new Response(JSON.stringify({ apps: ["jellyfin", "emby", "silo"] }));
    }
    if (url.endsWith("/me/apps/jellyfin") && init?.method === "POST") {
      expect((init?.headers as Record<string, string>).Authorization).toBe(
        "Bearer plex-portal-grant",
      );
      return new Response(
        JSON.stringify({
          surface: "jellyfin",
          url: "https://ether.example/jellyfin",
          username: "alice",
          password: "ethg_app_password_secret",
          qr: "data:image/png;base64,AA==",
        }),
      );
    }
    if (url.endsWith("/me/identities")) {
      return new Response(
        JSON.stringify({ identities: [{ id: 1, provider: "plex", display: "alice" }] }),
      );
    }
    if (url.endsWith("/me/devices")) {
      return new Response(JSON.stringify({ devices: [] }));
    }
    return undefined;
  });
  vi.stubGlobal("fetch", fetchMock);
  render(<Me />);
  expect(await screen.findByRole("heading", { name: "Connect apps" })).toBeInTheDocument();
  expect(screen.getByRole("heading", { name: "Sign-in methods" })).toBeInTheDocument();
  expect(screen.getByRole("heading", { name: "Password" })).toBeInTheDocument();
  expect(screen.getByRole("heading", { name: "Devices" })).toBeInTheDocument();
  const buttons = await screen.findAllByRole("button", { name: "Create connection" });
  fireEvent.click(buttons[0]!);
  expect(await screen.findByDisplayValue("https://ether.example/jellyfin")).toBeInTheDocument();
  expect(screen.getByDisplayValue("alice")).toBeInTheDocument();
  expect(screen.getByDisplayValue("ethg_app_password_secret")).toBeInTheDocument();
});

it("keeps the portal usable when contact info and recent plays are malformed", async () => {
  sessionStorage.setItem("ether.viewerPortal", "viewer-grant");
  vi.stubGlobal(
    "fetch",
    portalFetch((url) => {
      if (url.endsWith("/me/apps")) return new Response(JSON.stringify({ apps: ["jellyfin"] }));
      if (url.endsWith("/me/contact-info")) return new Response(JSON.stringify({ note: null }));
      if (url.endsWith("/me/reports")) return new Response(JSON.stringify({ plays: [null] }));
      return undefined;
    }),
  );
  render(<Me />);
  expect(
    await screen.findByText("The request could not be completed. Try again."),
  ).toBeInTheDocument();
  fireEvent.click(screen.getByRole("button", { name: "Report a problem" }));
  expect(await screen.findByText("Couldn't load your recent plays.")).toBeInTheDocument();
  fireEvent.click(screen.getByRole("button", { name: "Close" }));
  expect(screen.getByRole("heading", { name: "Connect apps" })).toBeInTheDocument();
});

it("explains a code that was already used", async () => {
  sessionStorage.setItem("ether.viewerPortal", "viewer-grant");
  vi.stubGlobal(
    "fetch",
    portalFetch((url) => {
      if (url.endsWith("/quickconnect"))
        return new Response(
          JSON.stringify({ error: { code: "used", message: "code already used" } }),
          { status: 400 },
        );
      return undefined;
    }),
  );
  render(<Me />);
  fireEvent.change(await screen.findByLabelText("Enter the code shown on your TV"), {
    target: { value: "ABCDEF" },
  });
  expect(
    await screen.findByText(
      "This code has already been used to sign in a device. If the TV still isn't signed in, start again on the TV to get a new code.",
    ),
  ).toBeInTheDocument();
  expect(screen.queryByText(/Check the code on your TV/)).not.toBeInTheDocument();
});

it("explains an expired code and lets the viewer approve another device", async () => {
  sessionStorage.setItem("ether.viewerPortal", "viewer-grant");
  vi.stubGlobal(
    "fetch",
    portalFetch((url) => {
      if (url.endsWith("/quickconnect"))
        return new Response(
          JSON.stringify({ error: { code: "expired", message: "code expired" } }),
          {
            status: 400,
          },
        );
      return undefined;
    }),
  );
  render(<Me />);
  fireEvent.change(await screen.findByLabelText("Enter the code shown on your TV"), {
    target: { value: "ABCDEF" },
  });
  expect(
    await screen.findByText("That code has expired. Get a new one on your TV and try again."),
  ).toBeInTheDocument();
});

it("keeps invite onboarding ahead of TV approval across a reload", async () => {
  window.history.replaceState(null, "", "/ether/me#invite=secret-invite");
  const fetchMock = vi.fn(async (url: string, init?: RequestInit) => {
    if (url.endsWith("/bootstrap"))
      return new Response(
        JSON.stringify({ signInMethods: ["local", "plex"], serverName: "Verse", version: "1" }),
      );
    if (url.endsWith("/invite/redeem")) {
      expect(JSON.parse(String(init?.body))).toEqual({ secret: "secret-invite" });
      return new Response(JSON.stringify({ token: "viewer-grant" }));
    }
    if (url.endsWith("/me/password")) {
      expect((init?.headers as Record<string, string>).Authorization).toBe("Bearer viewer-grant");
      expect(JSON.parse(String(init?.body))).toEqual({
        username: "samrivera",
        password: "a-long-enough-password",
      });
      return new Response(JSON.stringify({ ok: true }));
    }
    return new Response(
      JSON.stringify({ id: 1, username: "", title: "Sam Rivera", needsSignInSetup: true }),
    );
  });
  vi.stubGlobal("fetch", fetchMock);
  const first = render(<Me />);
  expect(window.location.hash).toBe("");
  expect(
    await screen.findByText(
      "You were invited to watch on this server. Accept to create your account.",
    ),
  ).toBeInTheDocument();
  // An invite link is only an invite: no sign-in choices until the viewer asks.
  expect(screen.queryByRole("radio")).not.toBeInTheDocument();
  expect(screen.queryByLabelText("Password")).not.toBeInTheDocument();
  expect(fetchMock.mock.calls.some(([url]) => String(url).endsWith("/invite/redeem"))).toBe(false);

  fireEvent.click(screen.getByRole("button", { name: "Accept invite" }));
  expect(await screen.findByRole("heading", { name: "Choose your password" })).toBeInTheDocument();
  expect(sessionStorage.getItem("ether.viewerPortal")).toBe("viewer-grant");
  expect(screen.queryByLabelText("Enter the code shown on your TV")).not.toBeInTheDocument();
  first.unmount();
  render(<Me />);
  expect(screen.queryByLabelText("Enter the code shown on your TV")).not.toBeInTheDocument();
  expect(await screen.findByLabelText("Username")).toHaveValue("samrivera");
  fireEvent.change(screen.getByLabelText("New password"), {
    target: { value: "a-long-enough-password" },
  });
  expect(screen.getByRole("button", { name: "Save and continue" })).toBeDisabled();
  fireEvent.change(screen.getByLabelText("Confirm new password"), {
    target: { value: "a-long-enough-password" },
  });
  fireEvent.click(screen.getByRole("button", { name: "Save and continue" }));
  expect(
    await screen.findByText("All set. Next time, sign in with samrivera and your password."),
  ).toBeInTheDocument();
  expect(await screen.findByLabelText("Enter the code shown on your TV")).toBeInTheDocument();
  // The accepted invite is not listed as a way to sign in.
  expect(screen.queryByText("Joined with an invite link")).not.toBeInTheDocument();
  window.history.replaceState(null, "", "/");
});
