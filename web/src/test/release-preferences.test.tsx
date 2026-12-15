import { fireEvent, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { describe, expect, it } from "vitest";
import { calls, renderApp } from "./harness";
import {
  releaseRuleConflict,
  type RuleFieldDescriptor,
} from "../pages/releases/ReleasePreferences";
import { descriptors as rankingDescriptors } from "../mock/extend/descriptors/ranking";

const ruleFields = rankingDescriptors.filter(
  (d) => d.kind === "ruleField",
) as unknown as RuleFieldDescriptor[];

const WAIT = { timeout: 4000 };

async function openProfile() {
  const { fake } = renderApp("/releases/profiles");
  fireEvent.click(await screen.findByRole("button", { name: "Edit 1080p" }, WAIT));
  const drawer = await screen.findByRole("dialog", { name: "1080p" }, WAIT);
  return { fake, drawer };
}

function selectTab(drawer: HTMLElement, name: "Tiers" | "Limits" | "Scoring") {
  fireEvent.click(within(drawer).getByRole("tab", { name }));
}

async function addRule(
  drawer: HTMLElement,
  term: string,
  field: string,
  action: "Only play" | "Prefer" | "Never play",
) {
  selectTab(drawer, "Limits");
  fireEvent.change(within(drawer).getByLabelText("Add rule"), { target: { value: term } });
  fireEvent.click(within(drawer).getAllByRole("button", { name: "What it describes" })[0]!);
  fireEvent.click(await screen.findByRole("option", { name: field }, WAIT));
  fireEvent.click(within(drawer).getAllByRole("button", { name: "Action" })[0]!);
  fireEvent.click(await screen.findByRole("option", { name: action }, WAIT));
  fireEvent.click(within(drawer).getByRole("button", { name: "Add rule" }));
}

describe("profile rules and custom formats", () => {
  it("scores new Prefer rules as custom formats and saves them", async () => {
    const { fake, drawer } = await openProfile();
    await addRule(drawer, "KORSUB", "Release name", "Prefer");
    await addRule(drawer, "SPARKS", "Release group", "Prefer");
    selectTab(drawer, "Scoring");
    expect(within(drawer).getAllByDisplayValue("KORSUB").length).toBeGreaterThanOrEqual(2);

    fireEvent.click(within(drawer).getAllByRole("button", { name: "Advanced" })[1]!);
    expect(within(drawer).getByText("Other conditions")).toBeInTheDocument();
    expect(within(drawer).queryByText("Fallbacks")).not.toBeInTheDocument();

    // The owner lowers SPARKS below KORSUB.
    fireEvent.change(within(drawer).getByLabelText("Score for SPARKS"), {
      target: { value: "300" },
    });

    fireEvent.click(within(drawer).getByRole("button", { name: "Save profile" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument(), WAIT);
    const saved = fake.state.config.quality.profiles!.find((p) => p.name === "1080p")!;
    expect(saved.releaseRules?.map((r) => r.name)).toEqual(["KORSUB", "SPARKS"]);
    const [korsub, sparks] = saved.releaseRules!;
    expect(saved.customFormatScores?.[`rule:${korsub!.id}`]).toBe(20000);
    expect(saved.customFormatScores?.[`rule:${sparks!.id}`]).toBe(300);
    expect(sparks?.conditions[0]).toMatchObject({
      field: "group",
      operator: "equals",
      value: "SPARKS",
    });

    fireEvent.click(await screen.findByRole("button", { name: "Edit 1080p" }, WAIT));
    const again = await screen.findByRole("dialog", { name: "1080p" }, WAIT);
    selectTab(again, "Scoring");
    expect(within(again).getAllByDisplayValue("SPARKS").length).toBeGreaterThan(0);
    expect(within(again).getAllByDisplayValue("KORSUB").length).toBeGreaterThan(0);
  });

  it("reorders the quality order and drops a removed Prefer rule's score", async () => {
    const { fake, drawer } = await openProfile();
    await addRule(drawer, "SPARKS", "Release group", "Prefer");
    selectTab(drawer, "Tiers");
    fireEvent.click(within(drawer).getByRole("button", { name: "Move 1080p down" }));
    selectTab(drawer, "Scoring");
    fireEvent.click(within(drawer).getByRole("button", { name: "Remove rule" }));
    fireEvent.click(within(drawer).getByRole("button", { name: "Save profile" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument(), WAIT);
    const saved = fake.state.config.quality.profiles!.find((p) => p.name === "1080p")!;
    expect(saved.qualityOrder?.map((i) => i.name)).toEqual(["720p", "1080p"]);
    expect(Object.keys(saved.customFormatScores ?? {}).some((id) => id.startsWith("rule:"))).toBe(
      false,
    );
    expect(saved.releaseRules ?? []).toHaveLength(0);
  });
  it("shows a conflict, previews filenames, and drops a stale result when the source changes", async () => {
    const { fake, drawer } = await openProfile();
    await addRule(drawer, "hevc", "Video codec", "Only play");
    await addRule(drawer, "h264", "Video codec", "Only play");
    expect(within(drawer).getByRole("alert")).toHaveTextContent("cannot match the same release");
    const pinsBefore = calls(fake, "POST", "/releases/pins").length;

    selectTab(drawer, "Scoring");
    fireEvent.change(within(drawer).getByLabelText("Release names"), {
      target: { value: "Movie.2026.1080p.WEB-DL.H.264-HEVC" },
    });
    fireEvent.click(within(drawer).getByRole("button", { name: "Preview" }));
    expect(
      await within(drawer).findByText("Movie.2026.1080p.WEB-DL.H.264-HEVC", {}, WAIT),
    ).toBeInTheDocument();

    fireEvent.click(within(drawer).getByRole("button", { name: "Preview source" }));
    fireEvent.click(await screen.findByRole("option", { name: "Search a title" }, WAIT));
    expect(
      within(drawer).queryByText("Movie.2026.1080p.WEB-DL.H.264-HEVC"),
    ).not.toBeInTheDocument();
    expect(calls(fake, "POST", "/releases/pins")).toHaveLength(pinsBefore);
    expect(calls(fake, "POST", "/config")).toHaveLength(0);
  });

  it("imports a rules file onto the unsaved draft", async () => {
    const { drawer } = await openProfile();
    selectTab(drawer, "Limits");
    const input = within(drawer).getByLabelText("Import rules", { selector: "input" });
    const file = new File(
      [
        JSON.stringify([
          {
            id: "old",
            name: "Arbitrary tag",
            action: "avoid",
            conditions: [{ field: "name", operator: "contains", value: "KORSUB" }],
          },
        ]),
      ],
      "rules.json",
      { type: "application/json" },
    );
    await userEvent.upload(input, file);
    await waitFor(() => {
      const alert = within(drawer).queryByRole("alert");
      if (!within(drawer).queryByDisplayValue("Arbitrary tag")) {
        throw new Error(alert?.textContent || "import did not add the rule");
      }
    }, WAIT);
  });

  it("opens a rule from Used by over the profile drawer and returns to it", async () => {
    renderApp("/releases/profiles");
    fireEvent.click(await screen.findByRole("button", { name: "Edit 4K" }, WAIT));
    const drawer = await screen.findByRole("dialog", { name: "4K" }, WAIT);
    expect(within(drawer).queryByRole("group", { name: "Default for" })).not.toBeInTheDocument();
    // An unsaved edit to the profile survives the trip into the rule.
    fireEvent.change(within(drawer).getByLabelText("Name"), { target: { value: "UHD" } });
    fireEvent.click(within(drawer).getByRole("button", { name: "Rule 1: Living room Apple TV" }));
    const rule = await screen.findByRole("dialog", { name: "Living room Apple TV" }, WAIT);
    fireEvent.click(within(rule).getByRole("button", { name: "Cancel" }));
    await waitFor(() =>
      expect(
        screen.queryByRole("dialog", { name: "Living room Apple TV" }),
      ).not.toBeInTheDocument(),
    );
    expect(screen.getByLabelText("Name")).toHaveValue("UHD");
    expect(
      screen.getByRole("button", { name: "Use this profile in a new rule" }),
    ).toBeInTheDocument();
  });

  it("merges a custom format added by a concurrent import", async () => {
    const { fake } = renderApp("/releases/profiles");
    fireEvent.click(await screen.findByRole("button", { name: "Edit 4K" }, WAIT));
    const drawer = await screen.findByRole("dialog", { name: "4K" }, WAIT);
    selectTab(drawer, "Scoring");
    fireEvent.click(
      within(drawer).getByRole("button", { name: "More options: Custom format definitions" }),
    );
    const defs = await within(drawer).findByLabelText("Custom format definitions", {}, WAIT);
    fireEvent.change(defs, {
      target: {
        value: JSON.stringify([{ trash_id: "mine", name: "Mine", specifications: [] }]),
      },
    });
    // Another import adds a definition while this drawer is open.
    fake.state.config.resolver.customFormats = [
      { trash_id: "concurrent", name: "Concurrent", specifications: [] },
    ];
    fireEvent.click(within(drawer).getByRole("button", { name: "Save profile" }));
    await waitFor(() => expect(calls(fake, "PUT", "/config/resolver")).toHaveLength(1));
    const body = calls(fake, "PUT", "/config/resolver")[0]!.body as {
      customFormats: { trash_id?: string; app?: string }[];
    };
    expect(body.customFormats.map((f) => f.trash_id)).toEqual(["concurrent", "mine"]);
    // A media-neutral profile leaves the definition's app unset.
    expect(body.customFormats[1]?.app).toBeUndefined();
  });

  it("flags conflicting requirements before save", () => {
    expect(
      releaseRuleConflict(
        [
          {
            id: "a",
            name: "HEVC",
            action: "require",
            conditions: [{ field: "video", operator: "equals", value: "hevc" }],
          },
          {
            id: "b",
            name: "H.264",
            action: "require",
            conditions: [{ field: "video", operator: "equals", value: "h264" }],
          },
        ],
        ruleFields,
      ),
    ).toMatch(/cannot match the same release/);
  });

  it("adds original-language audio without a typed value", async () => {
    const { drawer } = await openProfile();
    await addRule(drawer, "Original audio", "Original-language audio", "Prefer");
    selectTab(drawer, "Scoring");
    expect(within(drawer).getAllByDisplayValue("Original audio")).toHaveLength(1);
    expect(
      within(drawer).getAllByText(
        /Subtitles do not count, and a filename alone cannot make the comparison/,
      ).length,
    ).toBeGreaterThan(0);
    expect(within(drawer).getByText(/cannot be compared from a filename/)).toBeInTheDocument();
  });

  it("adds and removes a plugin score and selects a plugin rule field", async () => {
    const { fake, drawer } = await openProfile();
    selectTab(drawer, "Scoring");
    fireEvent.click(await within(drawer).findByRole("button", { name: "Add plugin" }, WAIT));
    expect(
      await within(drawer).findByText("From community.example.dub", {}, WAIT),
    ).toBeInTheDocument();

    const pluginRow = drawer.querySelector(
      '[data-plugin-score="plugin:community.example.dub/dub"]',
    ) as HTMLElement;
    fireEvent.click(within(pluginRow).getByRole("button", { name: /^Remove / }));
    expect(within(drawer).queryByText("From community.example.dub")).not.toBeInTheDocument();

    fireEvent.click(within(drawer).getByRole("button", { name: "Add plugin" }));
    await addRule(drawer, "en", "Dubbed · From community.example.dub", "Prefer");
    selectTab(drawer, "Scoring");
    expect(within(drawer).getAllByText("From community.example.dub").length).toBeGreaterThanOrEqual(
      1,
    );

    fireEvent.click(within(drawer).getByRole("button", { name: "Save profile" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument(), WAIT);
    const saved = fake.state.config.quality.profiles!.find((p) => p.name === "1080p")!;
    expect(Object.keys(saved.pluginScores ?? {})).toContain("plugin:community.example.dub/dub");
    expect(saved.releaseRules?.[0]?.conditions[0]?.field).toBe(
      "plugin:community.example.dub/dubbed",
    );
  });
});

it("edits and saves a plugin step's configuration", async () => {
  const descriptor = {
    kind: "rankingStep" as const,
    id: "plugin:test.example/dub",
    owner: "test.example",
    label: { source: "Dub preference" },
    meta: { editor: { kind: "toggle" }, canMove: true },
  };
  rankingDescriptors.push(descriptor);
  try {
    const { resetRegistryCache } = await import("../lib/extend");
    resetRegistryCache();
    const { fake, drawer } = await openProfile();
    selectTab(drawer, "Scoring");
    fireEvent.click(within(drawer).getByRole("button", { name: "Plugin to add" }));
    fireEvent.click(await screen.findByRole("option", { name: /Dub preference/ }, WAIT));
    fireEvent.click(within(drawer).getByRole("button", { name: "Add plugin" }));
    fireEvent.click(within(drawer).getByRole("button", { name: "Configure Dub preference" }));
    const values = await screen.findByRole("dialog", { name: "Dub preference" }, WAIT);
    fireEvent.click(within(values).getByRole("switch", { name: "Dub preference" }));
    fireEvent.click(within(values).getByRole("button", { name: "Close" }));
    await waitFor(() => expect(values).not.toBeInTheDocument(), WAIT);
    fireEvent.click(within(drawer).getByRole("button", { name: "Save profile" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument(), WAIT);
    const saved = fake.state.config.quality.profiles!.find((p) => p.name === "1080p")!;
    expect(saved.pluginScores?.[descriptor.id]).toEqual({ value: true });
  } finally {
    rankingDescriptors.splice(rankingDescriptors.indexOf(descriptor), 1);
    const { resetRegistryCache } = await import("../lib/extend");
    resetRegistryCache();
  }
});

it("distinguishes automatic Meta Quest 3D from explicit off in profile 3D settings", async () => {
  const { fake, drawer } = await openProfile();
  const trigger = within(drawer).getByRole("button", { name: "3D video" });
  expect(trigger).toHaveTextContent("Prefer 3D on Meta Quest");

  fireEvent.click(trigger);
  expect(
    await screen.findByRole("option", { name: "Prefer 3D on Meta Quest" }, WAIT),
  ).toBeVisible();
  expect(screen.getByRole("option", { name: "Play 3D only when picked" })).toBeVisible();
  expect(screen.getByRole("option", { name: "Prefer 3D, otherwise play 2D" })).toBeVisible();
  expect(screen.getByRole("option", { name: "Only play 3D" })).toBeVisible();
  fireEvent.click(screen.getByRole("option", { name: "Play 3D only when picked" }));

  fireEvent.click(within(drawer).getByRole("button", { name: "Save profile" }));
  await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument(), WAIT);
  const savedOff = fake.state.config.quality.profiles!.find((p) => p.name === "1080p")!;
  expect(savedOff.threeDMode).toBe("off");

  fireEvent.click(await screen.findByRole("button", { name: "Edit 1080p" }, WAIT));
  const reopened = await screen.findByRole("dialog", { name: "1080p" }, WAIT);
  const reopenedTrigger = within(reopened).getByRole("button", { name: "3D video" });
  expect(reopenedTrigger).toHaveTextContent("Play 3D only when picked");
  fireEvent.click(reopenedTrigger);
  fireEvent.click(await screen.findByRole("option", { name: "Prefer 3D on Meta Quest" }, WAIT));
  fireEvent.click(within(reopened).getByRole("button", { name: "Save profile" }));
  await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument(), WAIT);
  const savedAuto = fake.state.config.quality.profiles!.find((p) => p.name === "1080p")!;
  expect(savedAuto.threeDMode).toBeUndefined();
});
