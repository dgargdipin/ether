import { isLiveRowKind } from "../../lib/recommendations";
import { canonicalRating, RATING_LEVELS } from "../../lib/contentRatings";
import type { PreviewRow } from "../../lib/pages";

/** A live card without a verified rating cannot represent a permitted title in a capped preview. */
export function checkLivePreview(row: PreviewRow, rating: string | undefined): PreviewRow {
  if (!rating || !row.items?.length) return row;
  const level = (value: string) =>
    RATING_LEVELS.findIndex(({ value: standard }) => standard === canonicalRating(value));
  const maximum = level(rating);
  const liveRow = isLiveRowKind(row.kind);
  const items = row.items.filter((item) => {
    if (!liveRow && String(item.type) !== "live") return true;
    const rated = level(item.contentRating ?? "");
    return rated >= 0 && rated <= maximum;
  });
  if (items.length === row.items.length) return row;
  return items.length
    ? { ...row, items }
    : { ...row, items, ghost: true, hiddenCode: "restricted", emptyReason: "no-titles" };
}
