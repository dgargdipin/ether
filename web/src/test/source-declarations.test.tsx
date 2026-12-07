import { cleanup, fireEvent, screen, within } from "@testing-library/react";
import { afterEach, expect, it } from "vitest";
import { renderApp } from "./harness";

afterEach(cleanup);

it("shows a mounted Usenet provider with its settings and password locked", async () => {
  renderApp("/sources/usenet", { bootstrap: { sourcesFile: { usenet: ["news"] } } }, (server) => {
    server.state.config.usenet.providers = [
      {
        id: "news",
        name: "Mounted news",
        host: "news.example.com",
        port: 563,
        tls: true,
        username: "account",
        password: "••••",
        priority: 10,
        connections: 10,
        backfill: false,
        enabled: true,
      },
    ];
  });
  expect(await screen.findByText("From the sources file")).toBeVisible();
  fireEvent.click(screen.getByRole("button", { name: "View Mounted news" }));
  const drawer = within(await screen.findByRole("dialog"));
  expect(drawer.getByText("Set by the sources file")).toBeVisible();
  expect(drawer.getByDisplayValue("news.example.com")).toBeDisabled();
  expect(drawer.getByDisplayValue("••••")).toBeDisabled();
  expect(drawer.queryByRole("button", { name: /save|remove/i })).toBeNull();
});

it("identifies and locks a debrid account declared in the environment", async () => {
  renderApp(
    "/sources/debrid",
    { bootstrap: { sourcesFile: { debrid: ["account"], debridEnvironment: ["account"] } } },
    (server) => {
      server.state.config.debrid = {
        cachedOnly: false,
        removeUncached: false,
        providers: [
          {
            id: "account",
            name: "Environment account",
            kind: "torbox",
            apiKey: "••••",
            enabled: true,
            priority: 10,
          },
        ],
      };
    },
  );
  const reason = "Set by the ETHER_DEBRID_PROVIDERS environment variable.";
  expect(await screen.findByText(reason)).toBeVisible();
  fireEvent.click(screen.getByRole("button", { name: "View Environment account" }));
  const drawer = within(await screen.findByRole("dialog"));
  expect(drawer.getByText(reason)).toBeVisible();
  expect(drawer.getByDisplayValue("••••")).toBeDisabled();
  expect(drawer.queryByRole("button", { name: /save|remove/i })).toBeNull();
});
