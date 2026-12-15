import type { DropPosition } from "../../components/Sortable";

/** The fields of a Usenet provider that decide its place in the tiers. */
export type Tiered = { id: string; priority: number; backfill: boolean };

/** Regular accounts before backfill accounts. Equal keys keep their saved order. */
export function sortTiers<T extends Tiered>(list: T[]): T[] {
  return [...list].sort(
    (a, b) => Number(a.backfill) - Number(b.backfill) || a.priority - b.priority,
  );
}

function sameTier(a: Tiered, b: Tiered): boolean {
  return a.backfill === b.backfill && a.priority === b.priority;
}

/** Consecutive equal priorities are presented together, including disabled members. */
export function groupTiers<T extends Tiered>(sorted: T[]): T[][] {
  const groups: T[][] = [];
  for (const provider of sorted) {
    const last = groups.at(-1);
    if (last && sameTier(last[0]!, provider)) last.push(provider);
    else groups.push([provider]);
  }
  return groups;
}

/**
 * Make room for a distinct tier. Reuse the existing gap if possible, or shift
 * only the editable tiers in the way. A tier containing a fixed account stays put.
 */
function insertTier<T extends Tiered>(
  groups: T[][],
  moved: T,
  at: number,
  locked: (id: string) => boolean,
): T[] | undefined {
  const before = groups[at - 1]?.[0]?.priority;
  const after = groups[at]?.[0]?.priority;
  const existing = moved.priority;
  const low = before === undefined ? Math.min(0, existing) : before + 1;
  const high = after === undefined ? Infinity : after - 1;
  if (low <= high) {
    const priority = Math.max(low, Math.min(existing, high));
    return [...groups.slice(0, at), [{ ...moved, priority }], ...groups.slice(at)].flat();
  }

  // Adjacent saved priorities leave no gap. Try making room on either side.
  for (const direction of [1, -1] as const) {
    const priority = direction === 1 ? low : high;
    const next = [...groups];
    let required = priority + direction;
    let i = direction === 1 ? at : at - 1;
    while (i >= 0 && i < groups.length) {
      const tier = groups[i]!;
      if ((tier[0]!.priority - required) * direction >= 0) break;
      if (tier.some((p) => locked(p.id))) break;
      next[i] = tier.map((p) => ({ ...p, priority: required }));
      required += direction;
      i += direction;
    }
    const blocked = groups[i]?.[0];
    if (blocked && (blocked.priority - required) * direction < 0) continue;
    next.splice(at, 0, [{ ...moved, priority }]);
    return next.flat();
  }
}

/** A center drop joins a tier. An edge drop creates a separate position. */
export function reprioritize<T extends Tiered>(
  prev: T[],
  moved: T,
  target: T,
  position: DropPosition,
  locked: (id: string) => boolean = () => false,
): T[] | undefined {
  if (moved.id === target.id || moved.backfill !== target.backfill || locked(moved.id)) return prev;
  if (position === "onto") {
    if (sameTier(moved, target)) return prev;
    return sortTiers(
      prev.map((p) => (p.id === moved.id ? { ...p, priority: target.priority } : p)),
    );
  }

  const current = groupTiers(prev.filter((p) => p.backfill === moved.backfill));
  const from = current.findIndex((tier) => sameTier(tier[0]!, moved));
  const to = current.findIndex((tier) => sameTier(tier[0]!, target));
  if (current[from]?.length === 1) {
    const at = to + Number(position === "after") - Number(from < to);
    if (from === at) return prev;
    const lo = Math.min(from, at);
    const hi = Math.max(from, at);
    const stretch = current.slice(lo, hi + 1);
    if (stretch.every((tier) => tier.every((p) => !locked(p.id)))) {
      const priorities = stretch.map((tier) => tier[0]!.priority);
      const [tier] = stretch.splice(from - lo, 1);
      stretch.splice(at - lo, 0, tier!);
      current.splice(
        lo,
        stretch.length,
        ...stretch.map((group, i) => group.map((p) => ({ ...p, priority: priorities[i]! }))),
      );
      return sortTiers([...prev.filter((p) => p.backfill !== moved.backfill), ...current.flat()]);
    }
  }

  const groups = groupTiers(prev.filter((p) => p.backfill === moved.backfill && p.id !== moved.id));
  const at = groups.findIndex((tier) => sameTier(tier[0]!, target)) + Number(position === "after");
  const next = insertTier(groups, moved, at, locked);
  return next && sortTiers([...prev.filter((p) => p.backfill !== moved.backfill), ...next]);
}

/** Priority for a new account: after the other accounts of its kind. */
export function nextPriority(list: Tiered[], backfill = false): number {
  return list.reduce(
    (max, p) => (p.backfill === backfill ? Math.max(max, p.priority + 1) : max),
    0,
  );
}
