import { fireEvent, screen } from "@testing-library/react";
import { beforeAll, expect, it } from "vitest";
import { renderApp } from "./harness";

beforeAll(async () => {
  await import("../pages/settings/pages");
});

const WAIT = { timeout: 4000 };

it("shows ETHER_PUBLIC_URL in place of the away-from-home address settings", async () => {
  renderApp("/apps/overview", { envPublicUrl: "https://alice.example.com:443" });
  fireEvent.click(
    await screen.findByRole("button", { name: "More options: Away from home" }, WAIT),
  );
  expect(
    await screen.findByText(
      "Set by the ETHER_PUBLIC_URL environment variable: https://alice.example.com:443. Ether publishes only this address. Unset the variable to change these settings here.",
      {},
      WAIT,
    ),
  ).toBeVisible();
  expect(screen.queryByLabelText("Public host name")).toBeNull();
  expect(screen.queryByLabelText("Public port")).toBeNull();
  expect(screen.queryByLabelText("Custom server URLs")).toBeNull();
});

it("shows the public URL lock on the Plex remote access tab", async () => {
  renderApp("/apps/plex/remote", { envPublicUrl: "https://alice.example.com:443" });
  expect(
    await screen.findByText(/Set by the ETHER_PUBLIC_URL environment variable/, {}, WAIT),
  ).toBeVisible();
  expect(screen.queryByLabelText("Allow remote access")).toBeNull();
});

it("keeps the address settings editable without the environment variable", async () => {
  renderApp("/apps/overview", {});
  fireEvent.click(
    await screen.findByRole("button", { name: "More options: Away from home" }, WAIT),
  );
  expect(await screen.findByLabelText("Public host name", {}, WAIT)).toBeVisible();
  expect(screen.queryByText(/ETHER_PUBLIC_URL/)).toBeNull();
});
