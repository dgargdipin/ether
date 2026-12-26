import { confirmDialog } from "@braedonsaunders/appkit-ui";
import { fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeAll, describe, expect, it, vi } from "vitest";
import { resetProblemSummaryForTests } from "../../lib/problems";
import { calls, renderApp } from "../../test/harness";
import { ProblemTimeline } from "./ProblemTimeline";

vi.mock("@braedonsaunders/appkit-ui", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@braedonsaunders/appkit-ui")>()),
  confirmDialog: vi.fn(async () => true),
}));

const WAIT = { timeout: 4000 };
const TV = "Living Room TV couldn't start 3 titles";

beforeAll(async () => {
  await import("./Problems");
});

afterEach(() => resetProblemSummaryForTests());

describe("Problems", () => {
  it("shows home and away labels in the buffering timeline", () => {
    render(
      <ProblemTimeline
        serverError={false}
        entries={["lan", "wan"].map((location) => ({
          at: "2026-12-22T13:00:00Z",
          kind: "occurrence",
          text: "Living Room TV paused to buffer during Arrival",
          detail: { "network.location": location },
        }))}
      />,
    );
    expect(screen.getByText("At home")).toBeVisible();
    expect(screen.getByText("Away from home")).toBeVisible();
    expect(screen.queryByText(/^(lan|wan)$/)).toBeNull();
  });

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

  it("resolves every open problem at once after confirming", async () => {
    const { fake } = renderApp("/problems/open", { problemsEmpty: false });
    expect(await screen.findByText(TV, {}, WAIT)).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: "Select" }));
    fireEvent.click(screen.getByRole("checkbox", { name: `Select ${TV}` }));
    expect(screen.getByRole("button", { name: "1 selected" })).toBeVisible();
    fireEvent.click(screen.getByRole("button", { name: "More actions" }));
    fireEvent.click(await screen.findByText("Resolve all", {}, WAIT));
    await waitFor(
      () =>
        expect(confirmDialog).toHaveBeenCalledWith(
          expect.objectContaining({ title: "Resolve all open problems?" }),
        ),
      WAIT,
    );
    await waitFor(() => expect(calls(fake, "POST", "/problems/resolve-all")).toHaveLength(1), WAIT);
    expect(await screen.findByText("No open problems", {}, WAIT)).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "More actions" })).toBeNull();
    expect(screen.queryByRole("button", { name: /\d+ selected/ })).toBeNull();
  });

  it("keeps phone selection outside the focusable problem row", async () => {
    const original = window.matchMedia.bind(window);
    const mobile = vi.spyOn(window, "matchMedia").mockImplementation((query) => ({
      ...original(query),
      matches: query === "(max-width: 767px)",
    }));
    try {
      renderApp("/problems/open", { problemsEmpty: false });
      await screen.findByText(TV, {}, WAIT);
      fireEvent.click(screen.getByRole("button", { name: "Select" }));
      const box = screen.getByRole("checkbox", { name: `Select ${TV}` });
      const row = screen.getByRole("button", { name: new RegExp(TV), pressed: false });
      expect(row).not.toContainElement(box);
      expect(box).toHaveAttribute("tabindex", "-1");
      row.focus();
      fireEvent.keyDown(row, { key: " " });
      expect(row).toHaveAttribute("aria-pressed", "true");
      expect(box).toBeChecked();
      expect(screen.queryByRole("dialog", { name: TV })).toBeNull();
    } finally {
      mobile.mockRestore();
    }
  });

  it("resolves only the problems the owner selects", async () => {
    const { fake } = renderApp("/problems/open", { problemsEmpty: false });
    expect(await screen.findByText(TV, {}, WAIT)).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: "Select" }));
    const boxes = await screen.findAllByRole("checkbox", { name: /^Select / }, WAIT);
    expect(boxes.length).toBeGreaterThan(2);
    const second = boxes[1]!.getAttribute("aria-label")!.replace(/^Select /, "");
    fireEvent.click(screen.getByRole("checkbox", { name: `Select ${TV}` }));
    // A row click toggles its checkbox instead of opening the drawer.
    fireEvent.click(screen.getByText(second));
    expect(screen.queryByRole("dialog", { name: second })).toBeNull();
    fireEvent.click(await screen.findByRole("button", { name: "2 selected" }, WAIT));
    fireEvent.click(await screen.findByText("Resolve (2)", {}, WAIT));
    await waitFor(
      () =>
        expect(confirmDialog).toHaveBeenCalledWith(
          expect.objectContaining({ title: "Resolve the selected problems?" }),
        ),
      WAIT,
    );
    await waitFor(() => expect(calls(fake, "POST", "/problems/resolve-all")).toHaveLength(1), WAIT);
    const call = calls(fake, "POST", "/problems/resolve-all")[0]!;
    expect(call.path).toBe("/problems/resolve-all");
    expect((call.body as { ids: string[] }).ids).toHaveLength(2);
    await waitFor(() => expect(screen.queryByText(TV)).toBeNull(), WAIT);
    expect(screen.queryByText(second)).toBeNull();
    expect(screen.getAllByRole("button", { name: "Select" }).length).toBeGreaterThan(0);
    expect(screen.queryAllByRole("checkbox", { name: /^Select / })).toHaveLength(0);
    expect(screen.queryByText("No open problems")).toBeNull();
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
    expect(await checks.findByLabelText("Test files", {}, WAIT)).toBeInTheDocument();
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
