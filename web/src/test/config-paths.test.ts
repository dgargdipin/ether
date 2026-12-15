import { describe, expect, it } from "vitest";
import { explainEntry, explainIds } from "../lib/explain";
import paths from "./fixtures/config-paths.json";

// config-paths.json lists every JSON field reachable in the Go config.Config
// (internal/admin/config_defaults_test.go, UPDATE_FIXTURES=1), so an omitempty
// field that the defaults fixture lacks is still a valid `config` path.
const valid = new Set<string>(paths);

describe("explain config paths", () => {
  const found = explainIds().flatMap((id) => {
    const c = explainEntry(id)?.config;
    return (c === undefined ? [] : Array.isArray(c) ? c : [c]).map((p) => [id, p] as const);
  });

  it("finds some paths to check", () => {
    expect(found.length).toBeGreaterThan(0);
  });

  it("lists nested and omitempty fields", () => {
    expect(valid.has("cache.detailWarmup")).toBe(true);
    expect(valid.has("cache.prefetchNextEpisode")).toBe(true);
    expect(valid.has("no.such.field")).toBe(false);
  });

  it.each(found)("%s -> %s is a field of the Go config", (_id, path) => {
    expect(valid.has(path), `${path} is not in config-paths.json`).toBe(true);
  });
});
