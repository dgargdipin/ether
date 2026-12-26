import { afterEach, beforeEach, describe, expect, it } from "vitest";
import { registerExplainForTest } from "./explain";
import { editDistance, searchSettings, tokenize, truncateAtWord } from "./setting-search";
import { settingsIndex } from "./settings-index";
import { tierOf } from "./setting-tiers";

const none = { isChanged: () => false };
let undo: () => void = () => {};

describe("setting search", () => {
  const hits = settingsIndex();
  const titles = (q: string, n = 5, opts = none) =>
    searchSettings(q, hits, opts)
      .slice(0, n)
      .map((r) => r.hit.title);

  beforeEach(() => {
    const loud = hits.find((h) => /loudness/i.test(h.title));
    undo = loud
      ? registerExplainForTest({
          [loud.scope ? `${loud.scope}/${loud.key}` : loud.key]: {
            label: loud.title,
            summary: "Evens out volume between tracks.",
            aliases: ["volume", "too quiet"],
          },
        })
      : () => {};
  });
  afterEach(() => undo());

  it("tokenises with diacritics stripped", () => {
    expect(tokenize("Café, Sous-titres 4K!")).toEqual(["cafe", "sous", "titres", "4k"]);
  });

  it("finds localized setting names written in a non-Latin alphabet", () => {
    const hit = {
      key: "subtitle-languages",
      title: "Языки субтитров",
      where: "Настройки",
      href: "/playback/subtitles",
    };
    expect(searchSettings("субтитров", [hit], none)[0]?.hit).toBe(hit);
  });

  it("measures transpositions as one edit and exits early", () => {
    expect(editDistance("subtitel", "subtitle", 1)).toBe(1);
    expect(editDistance("abcdef", "uvwxyz", 1)).toBe(2);
  });

  it("finds a setting by an alias", () => {
    expect(titles("volume", 3).some((x) => /loudness/i.test(x))).toBe(true);
  });

  it("tolerates a typo and a partial word", () => {
    expect(titles("subtitel", 8).some((x) => /subtitle/i.test(x))).toBe(true);
    expect(titles("transcod", 8).some((x) => /transcod/i.test(x))).toBe(true);
    expect(titles("loudnes", 8).some((x) => /loudness/i.test(x))).toBe(true);
  });

  it("ranks an exact title first", () => {
    const target = hits.find((h) => /streams per viewer/i.test(h.title));
    if (!target) return;
    expect(searchSettings("streams per viewer", hits, none)[0]!.hit.title).toBe(target.title);
  });

  it("matches words from the summary", () => {
    const h = hits.find((x) => tierOf(x.key, x.scope) && x.title.length > 3);
    expect(h).toBeDefined();
    const e = registerExplainForTest({
      "zz-sum": { label: "Zz", summary: "Zebrafish hatchery sparkle.", tier: "essential" },
    });
    try {
      const extra = [{ key: "zz-sum", title: "Zz thing", where: "Nowhere", href: "/zz" }];
      expect(searchSettings("hatchery", extra, none)[0]?.hit.key).toBe("zz-sum");
    } finally {
      e();
    }
  });

  it("'changed' returns only changed settings, 'essential' only essentials", () => {
    const first = hits[0]!;
    const opts = { isChanged: (k: string, s?: string) => k === first.key && s === first.scope };
    const res = searchSettings("changed", hits, opts);
    expect(res.length).toBeGreaterThan(0);
    expect(res.every((r) => r.changed && r.hit.key === first.key)).toBe(true);
    const ess = searchSettings("essential", hits, none);
    expect(ess.length).toBeGreaterThan(0);
    expect(ess.every((r) => r.tier === "essential")).toBe(true);
    expect(searchSettings("changed", hits, none)).toEqual([]);
  });

  it("returns nothing for nonsense and for only stop words", () => {
    expect(searchSettings("qzxjkvw", hits, none)).toEqual([]);
    expect(searchSettings("the of", hits, none)).toEqual([]);
  });

  it("boosts a changed setting among equal matches", () => {
    const base = searchSettings("port", hits, none);
    const last = base[base.length - 1]!;
    const boosted = searchSettings("port", hits, {
      isChanged: (k, s) => k === last.hit.key && s === last.hit.scope,
    });
    expect(boosted.findIndex((r) => r.hit === last.hit)).toBeLessThanOrEqual(base.length - 1);
    expect(boosted.find((r) => r.hit === last.hit)!.score).toBe(last.score + 1);
  });

  it("is fast enough per keystroke", () => {
    searchSettings("warm", hits, none);
    const t0 = performance.now();
    searchSettings("subtitel language", hits, none);
    expect(performance.now() - t0).toBeLessThan(200);
  });

  it("truncates at a word boundary", () => {
    expect(truncateAtWord("short")).toBe("short");
    const out = truncateAtWord("word ".repeat(40), 90);
    expect(out.length).toBeLessThanOrEqual(91);
    expect(out.endsWith("…")).toBe(true);
    expect(out).not.toMatch(/wor…$/);
  });
});
