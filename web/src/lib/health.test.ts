import { describe, expect, it } from "vitest";
import { usenetProblem } from "./health";

describe("usenetProblem timeout classification", () => {
  it("reports TCP dial timeouts as connection timeouts even when wrapped in nntp:", () => {
    expect(usenetProblem("backoff", "nntp: dial tcp 192.0.2.1:563: i/o timeout")).toBe(
      "Connection timed out. Check the host and port.",
    );
  });

  it("reports NNTP command read timeouts distinctly from TCP dial timeouts", () => {
    expect(
      usenetProblem("backoff", "nntp: read tcp 10.0.0.2:41234->192.0.2.1:563: i/o timeout"),
    ).toBe("Provider timed out responding to NNTP commands.");
    expect(usenetProblem("backoff", "stat pipeline timed out")).toBe(
      "Provider timed out responding to NNTP commands.",
    );
  });
});
