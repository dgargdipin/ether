import { readdirSync, readFileSync } from "node:fs";
import path from "node:path";
import { fireEvent, screen, within } from "@testing-library/react";
import { describe, expect, it } from "vitest";
import { explainEntry, explainIds } from "../lib/explain";
import { settingsIndex } from "../lib/settings-index";
import { renderApp } from "./harness";

describe("explanations", () => {
  it("only has entries for keys that exist as settings", () => {
    const index = settingsIndex();
    const known = new Set(index.map((h) => h.key));
    // A qualified entry "scope/key" is valid when that key is a setting in that scope.
    for (const h of index) if (h.scope) known.add(`${h.scope}/${h.key}`);
    // Rows keyed only with setting="..." in a page are valid too.
    const src = path.resolve(__dirname, "..");
    for (const file of readdirSync(src, { recursive: true, withFileTypes: true })) {
      if (!file.isFile() || !file.name.endsWith(".tsx")) continue;
      const text = readFileSync(path.join(file.parentPath, file.name), "utf8");
      for (const match of text.matchAll(/setting="([^"]+)"/g)) known.add(match[1]!);
    }
    expect(explainIds().filter((id) => !known.has(id))).toEqual([]);
  });

  it("gives every entry a name and a summary, and well-formed tier and config", () => {
    for (const id of explainIds()) {
      const e = explainEntry(id)!;
      expect(e.label, id).not.toBe("");
      expect(e.summary, id).not.toBe("");
      if (e.what !== undefined) expect(e.what, id).not.toBe("");
      if (e.tier !== undefined) expect(["essential", "more", "expert"], id).toContain(e.tier);
      for (const path of e.config === undefined ? [] : [e.config].flat()) {
        expect(typeof path, id).toBe("string");
        expect(path, id).not.toBe("");
      }
      for (const r of e.related ?? [])
        expect(
          explainEntry(r) ?? settingsIndex().find((s) => s.key === r),
          `${id} -> ${r}`,
        ).toBeTruthy();
    }
  });

  it("shows the summary under the row and opens the panel from its own info button", async () => {
    renderApp("/playback/audio");
    // Normalize loudness sits behind "More options": open it.
    fireEvent.click(
      await screen.findByRole("button", { name: /^More options: Audio pr/ }, { timeout: 5000 }),
    );
    const info = await screen.findByRole("button", { name: "About Normalize loudness" });
    expect(info).toHaveAttribute("aria-expanded", "false");
    expect(
      screen.getByText(
        "Evens out volume between titles, so a quiet film and a loud one play at a similar level.",
      ),
    ).toBeInTheDocument();
    fireEvent.click(info);
    const panel = await screen.findByRole("dialog", { name: "Normalize loudness" });
    expect(info).toHaveAttribute("aria-expanded", "true");
    expect(panel).toHaveTextContent("What it does");
    expect(panel).toHaveTextContent("Impact");
    expect(panel).toHaveTextContent("Default");
    // Headings appear only when the entry has the part.
    expect(within(panel).queryByText("Example")).toBeNull();
    // Another row's button replaces the panel instead of stacking a second one.
    fireEvent.click(screen.getByRole("button", { name: "About Audio languages" }));
    expect(screen.getAllByRole("dialog")).toHaveLength(1);
    expect(screen.getByRole("dialog", { name: "Audio languages" })).toBeInTheDocument();
    fireEvent.keyDown(document, { key: "Escape" });
    expect(screen.queryByRole("dialog")).toBeNull();
  });

  it("closes on the button again and on an outside click", async () => {
    renderApp("/playback/audio");
    const info = await screen.findByRole(
      "button",
      { name: "About Audio languages" },
      { timeout: 5000 },
    );
    fireEvent.click(info);
    await screen.findByRole("dialog");
    fireEvent.click(info);
    expect(screen.queryByRole("dialog")).toBeNull();
    fireEvent.click(info);
    await screen.findByRole("dialog");
    fireEvent.pointerDown(document.body);
    expect(screen.queryByRole("dialog")).toBeNull();
  });
});
