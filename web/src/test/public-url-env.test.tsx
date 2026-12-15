import { fireEvent, screen, waitFor } from "@testing-library/react";
import { beforeAll, expect, it } from "vitest";
import { renderApp } from "./harness";

beforeAll(async () => {
  await import("../pages/settings/pages");
});

const WAIT = { timeout: 4000 };

it("keeps saved custom addresses editable under ETHER_PUBLIC_URL", async () => {
  const { fake } = renderApp(
    "/apps/overview",
    { envPublicUrl: "https://alice.example.com:443" },
    (f) => {
      f.state.config.plex.customUrls = ["http://192.168.7.129:3400/"];
    },
  );
  fireEvent.click(
    await screen.findByRole("button", { name: "More options: Away from home" }, WAIT),
  );
  expect(
    await screen.findByText(
      "ETHER_PUBLIC_URL is set, so Ether publishes only https://alice.example.com:443.",
      {},
      WAIT,
    ),
  ).toBeVisible();
  expect(screen.queryByLabelText("Public host name")).toBeNull();
  expect(screen.queryByLabelText("Public port")).toBeNull();
  const input = screen.getByLabelText("Custom server URLs");
  expect(input).toHaveValue("http://192.168.7.129:3400/");
  fireEvent.change(input, { target: { value: "http://192.168.7.129:3400/plex" } });
  fireEvent.click(screen.getByRole("button", { name: /Save changes/ }));
  await waitFor(() =>
    expect(fake.state.config.plex.customUrls).toEqual(["http://192.168.7.129:3400/plex"]),
  );
});

it("shows the public URL lock on the Plex remote access tab", async () => {
  renderApp("/apps/plex/remote", { envPublicUrl: "https://alice.example.com:443" });
  expect(await screen.findByText(/ETHER_PUBLIC_URL is set/, {}, WAIT)).toBeVisible();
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
