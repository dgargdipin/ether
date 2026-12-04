import { render, screen } from "@testing-library/react";
import { expect, it, vi } from "vitest";
import type { PluginDetail } from "../types";
import { PluginActivity } from "./PluginActivity";
import type { PluginCall } from "./calls";

vi.mock("./HealthTiles", () => ({ HealthTiles: () => null }));
vi.mock("./ActionJobs", () => ({ ActionJobs: () => null }));

it("shows relayed frontend responses as OK and preserves recorded failures", () => {
  const detail = { id: "romm", manifest: {} } as PluginDetail;
  const frontendCall = {
    route: "/ether/v1/frontend/romm/download",
    method: "GET",
    ms: 12,
    created: "2026-11-29T12:00:00Z",
  };
  const calls: PluginCall[] = [
    { ...frontendCall, id: 1, status: 302 },
    { ...frontendCall, id: 2, status: 304 },
    { ...frontendCall, id: 3, status: 302, failure: { code: "rejected" } },
    { ...frontendCall, id: 4, status: 302, route: "/ether/test" },
  ];

  render(
    <PluginActivity
      detail={detail}
      calls={calls}
      onReloadCalls={vi.fn()}
      journal={[]}
      onReloadJournal={vi.fn()}
      liveLogLines={[]}
      onError={vi.fn()}
      onChanged={vi.fn()}
    />,
  );

  expect(screen.getAllByText("OK")).toHaveLength(2);
  expect(screen.getAllByText("Failed")).toHaveLength(2);
});
