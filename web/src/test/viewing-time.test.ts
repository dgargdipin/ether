import { describe, expect, it } from "vitest";
import { DASH, formatViewingTime } from "../pages/activity/experience-format";

describe("formatViewingTime", () => {
  it("never shows a play as 0 min", () => {
    expect(formatViewingTime(0)).toBe(DASH);
    expect(formatViewingTime(undefined)).toBe(DASH);
    expect(formatViewingTime(20_000)).toBe("<1 min");
    expect(formatViewingTime(43 * 60_000)).toBe("43 min");
  });
});
