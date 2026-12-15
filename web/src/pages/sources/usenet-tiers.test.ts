import { describe, expect, it } from "vitest";
import { groupTiers, nextPriority, reprioritize, sortTiers } from "./usenet-tiers";

const p = (id: string, priority: number, extra: Record<string, boolean> = {}) => ({
  id,
  priority,
  backfill: false,
  enabled: true,
  ...extra,
});
const prios = (list: { id: string; priority: number }[]) =>
  Object.fromEntries(list.map((x) => [x.id, x.priority]));

describe("groupTiers", () => {
  it("groups saved peers, keeping disabled members and backfill separate from regular accounts", () => {
    const list = [p("a", 0), p("b", 0, { enabled: false }), p("c", 0, { backfill: true })];
    expect(groupTiers(list).map((tier) => tier.map(({ id }) => id))).toEqual([["a", "b"], ["c"]]);
  });
});

describe("sortTiers", () => {
  it("orders by backfill then priority and keeps ties stable", () => {
    const l = [p("x", 1, { backfill: true }), p("b", 1), p("a", 0), p("c", 1)];
    expect(sortTiers(l).map((x) => x.id)).toEqual(["a", "b", "c", "x"]);
  });
});

describe("nextPriority", () => {
  it("is one past the highest regular priority", () => {
    expect(nextPriority([])).toBe(0);
    expect(nextPriority([p("a", 0), p("b", 3), p("c", 9, { backfill: true })])).toBe(4);
  });
});

describe("reprioritize", () => {
  it("joins a pool only when dropped onto a server", () => {
    const list = [p("a", 0), p("b", 1), p("c", 1)];
    expect(prios(reprioritize(list, list[0]!, list[1]!, "onto")!)).toEqual({ a: 1, b: 1, c: 1 });
    expect(prios(reprioritize(list, list[0]!, list[1]!, "after")!)).toEqual({ a: 1, b: 0, c: 0 });
  });

  it("separates a member after its pool without splitting the pool it passes", () => {
    const list = [p("a", 0), p("b", 0), p("c", 1), p("d", 1)];
    const out = reprioritize(list, list[1]!, list[0]!, "after")!;
    expect(prios(out)).toEqual({ a: 0, b: 1, c: 2, d: 2 });
  });

  it("reuses priorities when swapping distinct positions", () => {
    const list = [p("a", 0), p("b", 1), p("c", 2)];
    expect(prios(reprioritize(list, list[0]!, list[1]!, "after")!)).toEqual({ a: 1, b: 0, c: 2 });
  });

  it("keeps fixed priorities when making room", () => {
    const list = [p("a", 0), p("b", 1), p("c", 2)];
    const out = reprioritize(list, list[0]!, list[1]!, "after", (id) => id === "b")!;
    expect(prios(out)).toEqual({ a: 2, b: 1, c: 3 });
  });

  it("ignores a move across the backfill boundary", () => {
    const list = [p("a", 0), p("b", 1, { backfill: true })];
    expect(reprioritize(list, list[1]!, list[0]!, "onto")).toBe(list);
  });

  it("returns the list unchanged when already in the requested position", () => {
    const list = [p("a", 0), p("b", 1)];
    expect(reprioritize(list, list[0]!, list[1]!, "before")).toBe(list);
  });
});
