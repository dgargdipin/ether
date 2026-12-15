import { fireEvent, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeAll, describe, expect, it } from "vitest";
import { resetProblemSummaryForTests } from "../../lib/problems";
import { calls, renderApp } from "../../test/harness";

const WAIT = { timeout: 4000 };
const TV = "Living Room TV couldn't start 3 titles";

beforeAll(async () => {
  await import("./Problems");
});

afterEach(() => resetProblemSummaryForTests());

describe("Problems", () => {
  it("lists open problems, counts them in the sidebar and turns the health pill amber", async () => {
    renderApp("/problems", { problemsEmpty: false });
    expect(await screen.findByText(TV, {}, WAIT)).toBeInTheDocument();
    expect(screen.queryByText("Ether stopped unexpectedly")).toBeNull();
    const pill = await screen.findByRole("link", { name: "Server health: 9 problems" }, WAIT);
    expect(pill).toHaveAttribute("href", "/problems");
    expect(screen.getAllByLabelText("9 open problems").length).toBeGreaterThan(0);
  });

  it("opens a problem in a drawer with its fix, timeline and saved log lines", async () => {
    const { fake } = renderApp("/problems/open", { problemsEmpty: false });
    fireEvent.click(await screen.findByText(TV, {}, WAIT));
    const drawer = within(await screen.findByRole("dialog", { name: TV }, WAIT));
    expect(await drawer.findByText(/never began/, {}, WAIT)).toBeVisible();
    expect(drawer.getByText("Tried other matching copies before giving up")).toBeVisible();
    fireEvent.click(drawer.getByRole("button", { name: "More actions" }));
    expect(await screen.findByRole("link", { name: "Check your sources" })).toHaveAttribute(
      "href",
      "/sources",
    );
    fireEvent.click(drawer.getByRole("button", { name: "More actions" }));
    expect(drawer.getByText("Sam, Alex")).toBeInTheDocument();
    const timeline = within(drawer.getByRole("list", { name: "Timeline" }));
    expect(drawer.queryByText("usenet: article not found")).toBeNull();
    fireEvent.click(timeline.getByRole("button", { name: "3 log lines" }));
    expect(drawer.getByText("usenet: article not found")).toBeInTheDocument();

    fireEvent.click(drawer.getByRole("button", { name: "Resolve" }));
    await waitFor(
      () => expect(calls(fake, "POST", "/problems/prb_tv_never_started/resolve")).toHaveLength(1),
      WAIT,
    );
    await waitFor(() => {
      expect(screen.queryByRole("dialog", { name: TV })).not.toBeInTheDocument();
      expect(screen.queryByText(TV)).not.toBeInTheDocument();
    }, WAIT);
  });

  it("shows the reference, returns, raw error, related problems and asks Ether", async () => {
    renderApp("/problems/open", { problemsEmpty: false });
    fireEvent.click(await screen.findByText(TV, {}, WAIT));
    const drawer = within(await screen.findByRole("dialog", { name: TV }, WAIT));
    expect(await drawer.findByText("Came back 2 times", {}, WAIT)).toBeVisible();
    expect(drawer.getAllByText(/^P-\d+$/)[0]).toBeVisible();
    fireEvent.click(drawer.getByRole("button", { name: "More actions" }));
    const copy = await screen.findByRole("button", { name: "Copy the error" }, WAIT);
    await waitFor(() => expect(copy).toBeVisible(), WAIT);
    const actions = within(copy.closest('[role="dialog"]')!);
    expect(drawer.getAllByRole("link", { name: /Open this play/ })[0]).toHaveAttribute(
      "href",
      "/activity/history?play=play_tv_arrival_1",
    );
    const related = within(drawer.getByRole("region", { name: "Related problems" }));
    expect(related.getByText("No version of Arrival could be played")).toBeVisible();
    const asked = new Promise<string>((resolve) =>
      window.addEventListener(
        "ether:ask-ether",
        (e) => resolve((e as CustomEvent<{ prompt: string }>).detail.prompt),
        { once: true },
      ),
    );
    fireEvent.click(actions.getByRole("button", { name: "Ask Ether" }));
    expect(await asked).toContain("Living Room TV");
  });

  it("keeps the logs and server checks under Problems, not Maintenance", async () => {
    renderApp("/problems/logs");
    expect(await screen.findByRole("log", { name: "Server logs" }, WAIT)).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: "Server checks" }));
    const checks = within(await screen.findByRole("dialog", { name: "Server checks" }, WAIT));
    expect(await checks.findByRole("heading", { name: "Crash watcher" }, WAIT)).toBeVisible();
    expect(await checks.findByLabelText("Serve test files", {}, WAIT)).toBeInTheDocument();
  });

  it("records a problem from the header and turns it into a problem row", async () => {
    const { fake } = renderApp("/problems/open", { problemsEmpty: false });
    fireEvent.click(await screen.findByRole("button", { name: "Record a problem" }, WAIT));
    const dialog = within(await screen.findByRole("dialog", { name: "Record a problem" }, WAIT));
    const devicePicker = await dialog.findByRole("button", { name: "Device" }, WAIT);
    expect(devicePicker).toHaveTextContent("I don't know which device");
    const categoryPicker = dialog.getByRole("button", { name: "Category" });
    fireEvent.click(categoryPicker);
    for (const label of ["Playback", "Picture", "Subtitles", "Library", "Other"]) {
      expect(await screen.findByRole("option", { name: label })).toBeInTheDocument();
    }
    fireEvent.click(screen.getByRole("option", { name: "Subtitles" }));
    fireEvent.click(dialog.getByRole("button", { name: "Start recording" }));
    await waitFor(() => expect(calls(fake, "POST", "/support/captures")).toHaveLength(1), WAIT);
  });

  it("opens Server checks from a problem's fix link", async () => {
    renderApp("/problems?checks=1");
    expect(await screen.findByRole("dialog", { name: "Server checks" }, WAIT)).toBeVisible();
  });
});
