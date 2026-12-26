import { explainEntry, explainIds } from "./explain";
import type { SettingHit } from "./settings-index";
import { tierOf, type Tier } from "./setting-tiers";
import { getLocale } from "../i18n";

/**
 * Ranked search over `settingsIndex()`: words from the name, page, summary,
 * explanation and aliases, typo tolerant, best match first. Pure functions.
 */

export interface SearchOptions {
  isChanged(key: string, scope?: string): boolean;
}

export interface RankedHit {
  hit: SettingHit;
  score: number;
  tier: Tier;
  changed: boolean;
}

const STOP = new Set("the a an of to for in on and or my is how do i".split(" "));

export function tokenize(text: string | undefined): string[] {
  if (!text) return [];
  return text
    .normalize("NFD")
    .replace(/[̀-ͯ]/g, "")
    .toLowerCase()
    .split(/[^\p{L}\p{N}]+/u)
    .filter(Boolean);
}

/** Damerau-Levenshtein (optimal string alignment) distance; returns max+1 once it must exceed `max`. */
export function editDistance(a: string, b: string, max: number): number {
  if (Math.abs(a.length - b.length) > max) return max + 1;
  const prev2: number[] = [];
  let prev: number[] = [];
  for (let j = 0; j <= b.length; j++) prev.push(j);
  let before = prev2;
  for (let i = 1; i <= a.length; i++) {
    const cur: number[] = [i];
    let rowMin = i;
    for (let j = 1; j <= b.length; j++) {
      const cost = a[i - 1] === b[j - 1] ? 0 : 1;
      let v = Math.min(prev[j]! + 1, cur[j - 1]! + 1, prev[j - 1]! + cost);
      if (i > 1 && j > 1 && a[i - 1] === b[j - 2] && a[i - 2] === b[j - 1]) {
        v = Math.min(v, before[j - 2]! + 1);
      }
      cur.push(v);
      if (v < rowMin) rowMin = v;
    }
    if (rowMin > max) return max + 1;
    before = prev;
    prev = cur;
  }
  return prev[b.length]!;
}

/** Match quality of a query token against one field token, 0 for none. */
function quality(q: string, f: string): number {
  if (q === f) return 1;
  if (q.length >= 2 && f.startsWith(q)) return 0.8;
  if (q.length >= 3 && f.includes(q)) return 0.5;
  const max = q.length >= 8 ? 2 : q.length >= 4 ? 1 : 0;
  if (max > 0 && editDistance(q, f, max) <= max) return 0.4;
  // A typo in a partial word: compare with the same-length start of a longer token.
  if (max > 0 && f.length > q.length && editDistance(q, f.slice(0, q.length), max) <= max)
    return 0.4;
  return 0;
}

const W_TITLE = 10;
const W_ALIAS = 8;
const W_WHERE = 5;
const W_SUMMARY = 4;
const W_KEYWORDS = 4;
const W_BODY = 1;

interface Prepared {
  hit: SettingHit;
  tier: Tier;
  title: string[];
  fields: { weight: number; tokens: string[] }[];
}

let cacheKey = "";
let cache = new Map<string, Prepared>();

function prepare(hit: SettingHit): Prepared {
  const e = explainEntry(hit.key, hit.scope);
  const body = [e?.what, e?.impact, e?.bestFor, e?.avoidWhen, e?.suggestion]
    .filter(Boolean)
    .join(" ");
  const title = tokenize(hit.title);
  return {
    hit,
    tier: tierOf(hit.key, hit.scope),
    title,
    fields: [
      { weight: W_TITLE, tokens: title },
      { weight: W_ALIAS, tokens: tokenize((e?.aliases ?? []).join(" ")) },
      { weight: W_WHERE, tokens: tokenize(hit.where) },
      { weight: W_SUMMARY, tokens: tokenize(e?.summary) },
      { weight: W_KEYWORDS, tokens: tokenize(hit.keywords) },
      { weight: W_BODY, tokens: tokenize(body) },
    ],
  };
}

function preparedFor(hit: SettingHit): Prepared {
  const key = `${getLocale()}|${explainIds().length}`;
  if (key !== cacheKey) {
    cacheKey = key;
    cache = new Map();
  }
  const id = `${hit.href}|${hit.scope ?? ""}|${hit.key}|${hit.title}`;
  let p = cache.get(id);
  if (!p) {
    p = prepare(hit);
    cache.set(id, p);
  }
  return p;
}

/** Tokens of `query` in order are a run of `title` tokens (each query token matches the next title token). */
function inTitleInOrder(qs: string[], title: string[]): boolean {
  if (qs.length === 0) return false;
  let from = 0;
  for (const q of qs) {
    let found = -1;
    for (let i = from; i < title.length; i++) {
      if (quality(q, title[i]!) > 0) {
        found = i;
        break;
      }
    }
    if (found < 0) return false;
    from = found + 1;
  }
  return true;
}

export function searchSettings(
  query: string,
  hits: readonly SettingHit[],
  opts: SearchOptions,
): RankedHit[] {
  let words = tokenize(query).filter((w) => !STOP.has(w));
  const wantChanged = words.includes("changed");
  const wantEssential = words.includes("essential") || words.includes("essentials");
  words = words.filter((w) => w !== "changed" && w !== "essential" && w !== "essentials");
  if (words.length === 0 && !wantChanged && !wantEssential) return [];

  const out: RankedHit[] = [];
  const seen = new Set<string>();
  for (const hit of hits) {
    const p = preparedFor(hit);
    const changed = opts.isChanged(hit.key, hit.scope);
    if (wantChanged && !changed) continue;
    if (wantEssential && p.tier !== "essential") continue;
    let score = 0;
    let ok = true;
    for (const w of words) {
      let best = 0;
      for (const f of p.fields) {
        for (const tok of f.tokens) {
          const q = quality(w, tok) * f.weight;
          if (q > best) best = q;
        }
      }
      if (best === 0) {
        ok = false;
        break;
      }
      score += best;
    }
    if (!ok) continue;
    const id = `${hit.href}|${hit.title}`;
    if (seen.has(id)) continue;
    seen.add(id);
    if (inTitleInOrder(words, p.title)) score += 3;
    if (p.tier === "essential") score += 1;
    if (changed) score += 1;
    out.push({ hit, score, tier: p.tier, changed });
  }
  out.sort((a, b) => b.score - a.score || a.hit.title.localeCompare(b.hit.title));
  return out;
}

/** Cut at a word boundary near `max` characters, with an ellipsis. */
export function truncateAtWord(text: string, max = 90): string {
  if (text.length <= max) return text;
  const cut = text.slice(0, max);
  const space = cut.lastIndexOf(" ");
  return `${(space > max * 0.5 ? cut.slice(0, space) : cut).replace(/[\s,.;:]+$/, "")}…`;
}
