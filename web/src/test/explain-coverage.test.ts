import { readdirSync, readFileSync, statSync, writeFileSync } from "node:fs";
import path from "node:path";
import { describe, expect, it } from "vitest";
import { explainIds } from "../lib/explain";
import { tierOf } from "../lib/setting-tiers";
import { settingsIndex } from "../lib/settings-index";

/**
 * Coverage report, not a gate. Lists, per console page, the settings that have
 * no explanation entry yet, and the `<SettingsRow>` rows with no stable key.
 * Run: EXPLAIN_COVERAGE_OUT=/path/coverage.md pnpm exec vitest run src/test/explain-coverage.test.ts
 */
const SRC = path.resolve(__dirname, "..");

function walk(dir: string): string[] {
  return readdirSync(dir).flatMap((n) => {
    const p = path.join(dir, n);
    if (statSync(p).isDirectory()) return n === "test" ? [] : walk(p);
    return p.endsWith(".tsx") ? [p] : [];
  });
}

interface RowTag {
  file: string;
  line: number;
  key: string | null; // literal key, "{expr}" for a dynamic one, null for none
  title: string;
}

function scanRows(): RowTag[] {
  const out: RowTag[] = [];
  for (const file of walk(SRC)) {
    const text = readFileSync(file, "utf8");
    const rel = path.relative(SRC, file);
    for (const m of text.matchAll(/<SettingsRow\b/g)) {
      let i = m.index! + m[0].length;
      let depth = 0;
      let quote = "";
      for (; i < text.length; i++) {
        const c = text[i]!;
        if (quote) {
          if (c === quote && text[i - 1] !== "\\") quote = "";
        } else if (c === '"' || c === "'" || c === "`") quote = c;
        else if (c === "{") depth++;
        else if (c === "}") depth--;
        else if (c === ">" && depth === 0) break;
      }
      const tag = text.slice(m.index!, i);
      const lit = tag.match(/\bsetting="([^"]+)"/);
      const dyn = tag.match(/\bsetting=\{/);
      const title =
        tag.match(/\btitle="([^"]*)"/)?.[1] ??
        tag.match(/\btitle=\{t\("([^"]*)"/)?.[1] ??
        tag.match(/\btitle=\{([^}]{0,40})/)?.[1] ??
        "";
      out.push({
        file: rel,
        line: text.slice(0, m.index!).split("\n").length,
        key: lit ? lit[1]! : dyn ? "{expr}" : null,
        title,
      });
    }
  }
  return out;
}

describe("explanation coverage report", () => {
  it("writes the coverage list", () => {
    const have = new Set(explainIds());
    const index = settingsIndex();
    const rows = scanRows();
    const indexKeys = new Set(index.map((s) => s.key));

    const byPage = new Map<string, { with: number; without: string[] }>();
    for (const s of index) {
      const e = byPage.get(s.href) ?? { with: 0, without: [] };
      if (have.has(s.key)) e.with++;
      else e.without.push(`${s.key} (${s.title})`);
      byPage.set(s.href, e);
    }
    const literal = rows.filter((r) => r.key && r.key !== "{expr}");
    const extra = literal.filter((r) => !indexKeys.has(r.key!));
    const dynamic = rows.filter((r) => r.key === "{expr}");
    // Schema-driven rows get their key from the field definition (SettingAnchor in SchemaForm).
    const unkeyed = rows.filter(
      (r) => r.key === null && r.file !== path.join("pages", "settings", "SchemaForm.tsx"),
    );

    const lines: string[] = ["# Explanation coverage (generated)", ""];
    let w = 0;
    let wo = 0;
    for (const e of byPage.values()) {
      w += e.with;
      wo += e.without.length;
    }
    lines.push(
      `Settings in the index (settingsIndex): ${w + wo}. With an entry: ${w}. Without: ${wo}.`,
      `Extra keyed rows (setting="..." in a page, not in the index): ${extra.length}. Without an entry: ${extra.filter((r) => !have.has(r.key!)).length}.`,
      `Dynamic keys (setting={...}): ${dynamic.length}. Rows with no key at all: ${unkeyed.length} (of ${rows.length} SettingsRow tags).`,
      "",
      "## Settings without an entry, by page (href)",
      "",
    );
    // Per page: settings with an entry by effective tier, and those with no entry yet.
    const tiers = new Map<
      string,
      { essential: number; more: number; expert: number; none: number }
    >();
    for (const s of index) {
      const row = tiers.get(s.href) ?? { essential: 0, more: 0, expert: 0, none: 0 };
      if (have.has(s.key)) row[tierOf(s.key)]++;
      else row.none++;
      tiers.set(s.href, row);
    }
    lines.push(
      "## Tiers by page (href): entries by effective tier, and settings with no entry",
      "",
      "| page | essential | more | expert | no entry |",
      "|---|---|---|---|---|",
    );
    for (const [href, r] of [...tiers.entries()].sort()) {
      lines.push(`| ${href} | ${r.essential} | ${r.more} | ${r.expert} | ${r.none} |`);
    }
    lines.push("");
    for (const [href, e] of [...byPage.entries()].sort()) {
      lines.push(`### ${href}  (${e.with} with, ${e.without.length} without)`);
      for (const k of e.without) lines.push(`- ${k}`);
      lines.push("");
    }
    lines.push("## Keyed rows outside the index, without an entry", "");
    for (const r of extra.filter((r) => !have.has(r.key!)))
      lines.push(`- ${r.key}  ${r.file}:${r.line}  "${r.title}"`);
    lines.push("", "## Rows with a dynamic key", "");
    for (const r of dynamic) lines.push(`- ${r.file}:${r.line}  "${r.title}"`);
    lines.push(
      "",
      '## Rows with no stable key at all (cannot be explained until given `setting="..."`)',
      "",
    );
    const perFile = new Map<string, RowTag[]>();
    for (const r of unkeyed) perFile.set(r.file, [...(perFile.get(r.file) ?? []), r]);
    for (const [file, list] of [...perFile.entries()].sort()) {
      lines.push(`### ${file} (${list.length})`);
      for (const r of list) lines.push(`- ${file}:${r.line}  "${r.title}"`);
      lines.push("");
    }
    const out = process.env.EXPLAIN_COVERAGE_OUT;
    if (out) writeFileSync(out, lines.join("\n"));
    expect(lines.length).toBeGreaterThan(0);
  });
});
