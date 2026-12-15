import { fireEvent, screen, waitFor, within } from "@testing-library/react";
import { beforeAll, describe, expect, it } from "vitest";
import { calls, renderApp } from "./harness";

beforeAll(async () => {
  await import("../pages/settings/pages");
});

const WAIT = { timeout: 4000 };

describe("Telemetry settings", () => {
  it("is off by default and saves the switch and endpoint", async () => {
    const { fake } = renderApp("/problems/logs");
    fireEvent.click(await screen.findByRole("button", { name: "Settings" }, WAIT));
    const settings = within(await screen.findByRole("dialog", { name: "Settings" }, WAIT));
    const exportSwitch = await settings.findByRole("switch", { name: "Send diagnostics" }, WAIT);
    expect(exportSwitch).not.toBeChecked();
    expect(exportSwitch).toBeEnabled();
    fireEvent.click(exportSwitch);
    const endpoint = settings.getByPlaceholderText("http://localhost:4318");
    fireEvent.change(endpoint, { target: { value: "http://collector.example:4318" } });
    fireEvent.click(await settings.findByRole("button", { name: "Save" }));
    await waitFor(() => {
      expect(calls(fake, "PUT", "/config/telemetry")[0]?.body).toEqual({
        enabled: true,
        endpoint: "http://collector.example:4318",
      });
    }, WAIT);
    expect(fake.state.config.telemetry).toEqual({
      enabled: true,
      endpoint: "http://collector.example:4318",
    });
  });

  it("locks both controls and names the variable when the environment sets them", async () => {
    const { fake } = renderApp("/problems/logs", {}, (server) => {
      server.state.config.telemetry = { enabled: true, endpoint: "http://collector.example:4318" };
      server.state.boot.locked = ["telemetry.enabled", "telemetry.endpoint"];
      server.state.boot.environmentLocks = {
        "telemetry.enabled": "ETHER_OTEL",
        "telemetry.endpoint": "OTEL_EXPORTER_OTLP_ENDPOINT",
      };
    });
    fireEvent.click(await screen.findByRole("button", { name: "Settings" }, WAIT));
    const settings = within(await screen.findByRole("dialog", { name: "Settings" }, WAIT));
    const exportSwitch = await settings.findByRole("switch", { name: "Send diagnostics" }, WAIT);
    expect(exportSwitch).toBeChecked();
    expect(exportSwitch).toBeDisabled();
    expect(settings.getByPlaceholderText("http://localhost:4318")).toBeDisabled();
    expect(settings.getByText("Set by the ETHER_OTEL environment variable.")).toBeInTheDocument();
    expect(
      settings.getByText("Set by the OTEL_EXPORTER_OTLP_ENDPOINT environment variable."),
    ).toBeInTheDocument();
    fireEvent.click(exportSwitch);
    expect(calls(fake, "PUT", "/config/telemetry")).toHaveLength(0);
  });
});
