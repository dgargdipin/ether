import { fireEvent, screen } from "@testing-library/react";
import { beforeAll, expect, it } from "vitest";
import { renderApp } from "./harness";

beforeAll(async () => {
  await import("../pages/settings/pages");
});

const WAIT = { timeout: 4000 };

it("shows ETHER_TRUSTED_PROXIES in place of the trusted-proxy list and offers no Trust button", async () => {
  renderApp("/apps/overview", {
    untrustedProxy: true,
    envTrustedProxies: ["10.42.0.0/16", "traefik"],
  });
  expect(
    await screen.findByText("A reverse proxy is not trusted yet", {}, WAIT),
  ).toBeInTheDocument();
  expect(screen.queryByRole("button", { name: "Trust npm" })).toBeNull();
  fireEvent.click(screen.getByRole("button", { name: "Reverse proxy" }));
  expect(
    await screen.findByText(
      "Set by the ETHER_TRUSTED_PROXIES environment variable, which replaces the list saved here: 10.42.0.0/16, traefik",
      {},
      WAIT,
    ),
  ).toBeVisible();
  expect(screen.queryByLabelText("Trusted reverse proxies")).toBeNull();
});

it("keeps the trusted-proxy list editable without the environment variable", async () => {
  renderApp("/apps/overview", { untrustedProxy: true });
  expect(await screen.findByRole("button", { name: "Trust npm" }, WAIT)).toBeVisible();
  expect(screen.queryByText(/ETHER_TRUSTED_PROXIES/)).toBeNull();
});
