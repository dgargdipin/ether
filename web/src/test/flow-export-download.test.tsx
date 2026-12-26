import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { setToken } from "../lib/api";
import { StepTrace } from "../pages/flows/RunTrace";
import type { Run, RunStep } from "../pages/flows/types";

afterEach(() => {
  setToken("");
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

it.each([
  { output: { downloadUrl: "/ether/api/flows/exports/sample.csv" }, file: "sample.csv" },
  { output: { shareUrl: "/api/flows/exports/digest.html" }, file: "digest.html" },
])("downloads $file from the run trace with the Console session", async ({ output, file }) => {
  setToken("fixture-owner");
  const get = vi.fn(async (_url: string, _init?: RequestInit) => new Response("sample"));
  vi.stubGlobal("fetch", get);
  const makeURL = vi.fn(() => "blob:export-fixture");
  const URLWithBlobMethods = class extends URL {
    static override createObjectURL = makeURL;
    static override revokeObjectURL = vi.fn();
  };
  vi.stubGlobal("URL", URLWithBlobMethods);
  const clicked = vi.fn();
  vi.spyOn(HTMLAnchorElement.prototype, "click").mockImplementation(function (
    this: HTMLAnchorElement,
  ) {
    clicked(this.download, this.href);
  });
  const now = "2026-12-21T12:00:00Z";
  const run: Run = {
    id: "run_1",
    flowId: "flow_1",
    flowVersion: 1,
    triggerKind: "trigger.manual",
    status: "completed",
    attempt: 1,
    stepCount: 1,
    startedAt: now,
    updatedAt: now,
  };
  const step: RunStep = {
    id: 1,
    runId: run.id,
    seq: 1,
    nodeId: "export",
    nodeKind: "action",
    status: "completed",
    output,
    startedAt: now,
    durationMs: 1,
  };
  render(<StepTrace run={run} steps={[step]} />);
  fireEvent.click(screen.getByRole("button", { name: `Download ${file}` }));

  await waitFor(() => expect(clicked).toHaveBeenCalledWith(file, "blob:export-fixture"));
  expect(get).toHaveBeenCalledOnce();
  const [url, init] = get.mock.calls[0]!;
  expect(url).toBe(`/ether/api/flows/exports/${file}`);
  expect([...new Headers(init?.headers).values()]).toContain("fixture-owner");
});
