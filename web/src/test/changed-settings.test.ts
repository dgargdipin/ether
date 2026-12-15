import { describe, expect, it } from "vitest";
import { differsFromDefault, sameSetting, valueAt } from "../lib/changed-settings";

describe("sameSetting", () => {
  it("treats every empty form as equal", () => {
    const empties = [undefined, null, "", 0, false, [], {}];
    for (const a of empties) for (const b of empties) expect(sameSetting(a, b)).toBe(true);
  });
  it("does not equate empty with a value", () => {
    expect(sameSetting(true, false)).toBe(false);
    expect(sameSetting("x", "")).toBe(false);
    expect(sameSetting(5, undefined)).toBe(false);
    expect(sameSetting(1, 2)).toBe(false);
  });
  it("compares nested objects ignoring empty members", () => {
    expect(sameSetting({ a: { b: 1 }, c: "" }, { a: { b: 1 } })).toBe(true);
    expect(sameSetting({ a: { b: 1 } }, { a: { b: 2 } })).toBe(false);
    expect(sameSetting({ a: { b: 0 } }, {})).toBe(true);
  });
  it("compares arrays in order", () => {
    expect(sameSetting(["a", "b"], ["a", "b"])).toBe(true);
    expect(sameSetting(["a", "b"], ["b", "a"])).toBe(false);
    expect(sameSetting(["a"], ["a", "b"])).toBe(false);
  });
  it("counts a redacted secret over an empty default as changed", () => {
    expect(sameSetting("[configured]", "")).toBe(false);
  });
});

describe("valueAt", () => {
  it("returns undefined for a missing path", () => {
    expect(valueAt({ cache: { a: 1 } }, "cache.a")).toBe(1);
    expect(valueAt({ cache: { a: 1 } }, "cache.b")).toBeUndefined();
    expect(valueAt({ cache: 3 }, "cache.a.b")).toBeUndefined();
    expect(valueAt(undefined, "x")).toBeUndefined();
  });
});

describe("differsFromDefault", () => {
  it("is false for a key without a config path", () => {
    expect(differsFromDefault("no-such-setting", { a: 1 }, {})).toBe(false);
  });
  it("compares the config paths of the entry", () => {
    const defaults = { cache: { prefetchNextEpisode: true } };
    expect(
      differsFromDefault(
        "prepare-the-next-episode",
        { cache: { prefetchNextEpisode: false } },
        defaults,
      ),
    ).toBe(true);
    expect(
      differsFromDefault(
        "prepare-the-next-episode",
        { cache: { prefetchNextEpisode: true } },
        defaults,
      ),
    ).toBe(false);
    // Missing from config and defaults: equal.
    expect(differsFromDefault("warm-detail-pages", { cache: {} }, { cache: {} })).toBe(false);
    expect(
      differsFromDefault("warm-detail-pages", { cache: { detailWarmup: "off" } }, { cache: {} }),
    ).toBe(true);
  });
});
