import { explainEntry } from "./explain";
import { settingsIndex, type SettingHit } from "./settings-index";

export type Tier = "essential" | "more" | "expert";

let hidingByKey: Map<string, boolean> | null = null;

/**
 * Index keys that sit behind a "More options" disclosure. Built on first use.
 * A hit with a scope is also stored as "scope/key", which wins for that scope.
 */
function behindDisclosure(key: string, scope?: string): boolean {
  if (!hidingByKey) {
    hidingByKey = new Map();
    for (const hit of settingsIndex()) {
      hidingByKey.set(hit.key, Boolean(hit.more));
      if (hit.scope) hidingByKey.set(`${hit.scope}/${hit.key}`, Boolean(hit.more));
    }
  }
  const q = scope ? hidingByKey.get(`${scope}/${key}`) : undefined;
  return (q ?? hidingByKey.get(key)) === true;
}

/**
 * How much of a page a setting belongs to. In order: the explain entry's own
 * `tier`; "more" when the index lists the key behind a "More options"
 * disclosure; else "essential". An unknown key is always essential, so
 * nothing disappears by accident.
 */
export function tierOf(key: string | undefined, scope?: string): Tier {
  if (!key) return "essential";
  const own = explainEntry(key, scope)?.tier;
  if (own) return own;
  return behindDisclosure(key, scope) ? "more" : "essential";
}

export interface TierCounts {
  essential: number;
  more: number;
  expert: number;
}

/** How many of `hits` fall in each tier. */
export function tierCounts(hits: readonly SettingHit[]): TierCounts {
  const counts: TierCounts = { essential: 0, more: 0, expert: 0 };
  for (const hit of hits) counts[tierOf(hit.key, hit.scope)]++;
  return counts;
}
