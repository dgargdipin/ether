import { explainEntry } from "./explain";
import { settingsIndex } from "./settings-index";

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
 * How command search classifies a setting. In order: the explain entry's own
 * `tier`; "more" when the index lists the key behind a "More options"
 * disclosure; else "essential". An unknown key is always essential.
 */
export function tierOf(key: string | undefined, scope?: string): Tier {
  if (!key) return "essential";
  const own = explainEntry(key, scope)?.tier;
  if (own) return own;
  return behindDisclosure(key, scope) ? "more" : "essential";
}
