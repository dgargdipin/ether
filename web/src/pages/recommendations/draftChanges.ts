import {
  FEATURED_BANNER,
  variantFor,
  normalizePins,
  type PageRow,
  type RowPage,
} from "../../lib/pages";

export function equalValue(a: unknown, b: unknown): boolean {
  const canonical = (value: unknown) =>
    JSON.stringify(value, (_key, child: unknown) => {
      if (child == null || (Array.isArray(child) && child.length === 0)) return undefined;
      if (typeof child !== "object" || Array.isArray(child)) return child;
      return Object.fromEntries(Object.entries(child).sort(([a], [b]) => a.localeCompare(b)));
    });
  return canonical(a) === canonical(b);
}

function rowSettings(row: PageRow) {
  return { ...row, placement: { ...row.placement, position: undefined } };
}

/** A longest common subsequence leaves shifts caused by insert/remove out of the diff. */
function movedRows(before: string[], after: string[]): Set<string> {
  const left = before.filter((id) => after.includes(id));
  const right = after.filter((id) => before.includes(id));
  const scores = left.map(() => new Array<number>(right.length).fill(0));
  for (let i = left.length - 1; i >= 0; i--) {
    for (let j = right.length - 1; j >= 0; j--) {
      scores[i]![j] =
        left[i] === right[j]
          ? 1 + (scores[i + 1]?.[j + 1] ?? 0)
          : Math.max(scores[i + 1]?.[j] ?? 0, scores[i]?.[j + 1] ?? 0);
    }
  }
  const moved = new Set(left);
  for (let i = 0, j = 0; i < left.length && j < right.length;) {
    if (left[i] === right[j]) {
      moved.delete(left[i]!);
      i++;
      j++;
    } else if ((scores[i + 1]?.[j] ?? 0) >= (scores[i]?.[j + 1] ?? 0)) i++;
    else j++;
  }
  return moved;
}

export const pageSettingKeys = ["tuning", "skipHome", "onlyFixed", "excludedPicks"] as const;

export function rowEdits(base: RowPage, draft: RowPage) {
  const before = new Map(base.rows.map((row) => [row.id, row]));
  const after = new Map(draft.rows.map((row) => [row.id, row]));
  const moved = movedRows([...before.keys()], [...after.keys()]);
  return [...new Set([...before.keys(), ...after.keys()])].flatMap((id) => {
    const old = before.get(id);
    const row = after.get(id);
    if (!old || !row || moved.has(id) || !equalValue(rowSettings(old), rowSettings(row))) {
      return [{ id, old, row, moved: moved.has(id) }];
    }
    return [];
  });
}

export function variantEdits(base: RowPage, draft: RowPage) {
  const viewers = new Set(
    [...(base.variants ?? []), ...(draft.variants ?? [])].map((variant) => variant.viewer),
  );
  return [...viewers].flatMap((viewer) => {
    const before = variantFor(base, viewer);
    const after = variantFor(draft, viewer);
    const key = (row: NonNullable<typeof before>["rows"][number]) => row.row ?? row.hub ?? "";
    const old = new Map(before?.rows.map((r) => [key(r), r]));
    const next = new Map(after?.rows.map((r) => [key(r), r]));
    const rows = [...new Set([...old.keys(), ...next.keys()])].flatMap((id) =>
      equalValue(old.get(id), next.get(id)) ? [] : [{ id, old: old.get(id), row: next.get(id) }],
    );
    const onlyFixed = before?.onlyFixed !== after?.onlyFixed;
    return rows.length || onlyFixed ? [{ viewer, rows, onlyFixed, before, after }] : [];
  });
}

export function hasPageChanges(base: RowPage, draft: RowPage): boolean {
  return Boolean(
    rowEdits(base, draft).length ||
    variantEdits(base, draft).length ||
    pageSettingKeys.some((key) => !equalValue(base[key], draft[key])),
  );
}

/** Reapply edits onto the latest page, or retain the original if a changed field collides. */
export function rebasePage(base: RowPage, draft: RowPage, latest: RowPage): RowPage | null {
  base = normalizePins(base);
  draft = normalizePins(draft);
  latest = normalizePins(latest);
  if (!hasPageChanges(base, draft) || !hasPageChanges(latest, draft)) return latest;
  const merged = { ...latest, rows: [...latest.rows], variants: [...(latest.variants ?? [])] };
  for (const key of pageSettingKeys) {
    if (equalValue(base[key], draft[key])) continue;
    if (!equalValue(latest[key], base[key]) && !equalValue(latest[key], draft[key])) return null;
    Object.assign(merged, { [key]: draft[key] });
  }
  const edits = rowEdits(base, draft);
  const theirMoves = new Set(
    rowEdits(base, latest)
      .filter((edit) => edit.moved)
      .map((edit) => edit.id),
  );
  const reposition = new Set<string>();
  for (const { id, old, row, moved } of edits) {
    const index = merged.rows.findIndex((r) => r.id === id);
    const theirs = merged.rows[index];
    if (moved && theirMoves.has(id)) {
      const anchors = new Set(base.rows.map((entry) => entry.id));
      const commonOrder = (page: RowPage) =>
        page.rows.filter((entry) => anchors.has(entry.id)).map((entry) => entry.id);
      if (!equalValue(commonOrder(latest), commonOrder(draft))) return null;
    }
    if (row && old && !theirs) return null;
    if (!row && !theirs) continue;
    if (
      theirs &&
      !equalValue(rowSettings(theirs), old && rowSettings(old)) &&
      !equalValue(rowSettings(theirs), row && rowSettings(row))
    )
      return null;
    if (index !== -1) merged.rows.splice(index, 1, ...(row ? [row] : []));
    if (row && (!old || moved)) reposition.add(id);
  }
  for (const row of [...draft.rows].reverse()) {
    if (!reposition.has(row.id)) continue;
    merged.rows = merged.rows.filter((candidate) => candidate.id !== row.id);
    const anchor = draft.rows
      .slice(draft.rows.indexOf(row) + 1)
      .find((candidate) => merged.rows.some((existing) => existing.id === candidate.id));
    let index = anchor
      ? merged.rows.findIndex((candidate) => candidate.id === anchor.id)
      : merged.rows.length;
    if (!anchor && row.placement.mode === "pinned" && !base.rows.some((r) => r.id === row.id)) {
      const shelves = merged.rows.filter((r) => r.source.kind !== FEATURED_BANNER);
      const sameSlot = shelves[(row.placement.position ?? 1) - 1];
      if (sameSlot) index = merged.rows.indexOf(sameSlot);
    }
    merged.rows.splice(index, 0, row);
  }
  for (const edit of variantEdits(base, draft)) {
    const theirs = variantFor(merged, edit.viewer);
    const next = {
      viewer: edit.viewer,
      onlyFixed: edit.onlyFixed ? edit.after?.onlyFixed : theirs?.onlyFixed,
      rows: [...(theirs?.rows ?? [])],
    };
    if (
      edit.onlyFixed &&
      theirs?.onlyFixed !== edit.before?.onlyFixed &&
      theirs?.onlyFixed !== edit.after?.onlyFixed
    )
      return null;
    for (const { id, old, row } of edit.rows) {
      if (row?.row && !merged.rows.some((r) => r.id === row.row)) return null;
      const index = next.rows.findIndex((r) => (r.row ?? r.hub) === id);
      const current = next.rows[index];
      if (!equalValue(current, old) && !equalValue(current, row)) return null;
      if (index !== -1) next.rows.splice(index, 1);
      if (row) next.rows.push(row);
    }
    merged.variants = merged.variants.filter((v) => v.viewer !== edit.viewer);
    if (next.rows.length || next.onlyFixed !== undefined) merged.variants.push(next);
  }
  return normalizePins(merged);
}

export function saveScope(base: RowPage, draft: RowPage): number | undefined {
  const scopes = new Set(variantEdits(base, draft).map((edit) => edit.viewer));
  if (pageSettingKeys.some((key) => key !== "excludedPicks" && !equalValue(base[key], draft[key])))
    scopes.add(0);
  const picks = (page: RowPage, viewer: number) =>
    page.excludedPicks?.filter((pick) => (pick.viewer ?? 0) === viewer);
  const viewers = new Set(
    [...(base.excludedPicks ?? []), ...(draft.excludedPicks ?? [])].map((pick) => pick.viewer ?? 0),
  );
  for (const viewer of viewers) {
    if (!equalValue(picks(base, viewer), picks(draft, viewer))) scopes.add(viewer);
  }
  for (const { old, row } of rowEdits(base, draft)) {
    for (const entry of [old, row].filter((r) => r != null)) {
      const audience = entry.placement.audience;
      scopes.add(
        audience?.mode === "only" && audience.viewers?.length === 1 ? audience.viewers[0]! : 0,
      );
    }
  }
  return scopes.size === 1 ? [...scopes][0] : undefined;
}
