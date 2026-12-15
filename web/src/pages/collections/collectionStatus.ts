import { ApiError } from "../../lib/api";
import { formatNumber } from "../../lib/format";
import type { CollectionPreview, CollectionSpec, Rule, TitleCard } from "../../lib/contract";
import { t } from "../../i18n";

export function collectionStatus(spec: CollectionSpec, count = spec.itemCount): string {
  if (spec.updates === "viewer") return t("Changes for each viewer");
  if (spec.updates === "live") return t("Updated live");
  return count === undefined
    ? t("Not built yet")
    : t("{count} in last build", { count: formatNumber(count) });
}

export function previewCount({ total, matchedTotal, items }: CollectionPreview): string {
  const shown = t("{count} shown", { count: formatNumber(items.length) });
  const match = t("{count} match", { count: formatNumber(matchedTotal ?? total) });
  const kept =
    total === items.length || total === (matchedTotal ?? total)
      ? ""
      : t("{count} in collection", { count: formatNumber(total) });
  return [shown, kept, match].filter(Boolean).join(" · ");
}

export function previewCountHelp(): string {
  return t(
    "Shown is the number of titles in this preview. In collection is the number kept after applying the limit. Match is the number that fit the rules before the limit.",
  );
}

export function previewScores(item: TitleCard, spec: CollectionSpec): string {
  const fields = new Set<Rule["field"]>();
  const collect = (rule: Rule) => {
    fields.add(rule.field);
    if (rule.field === "group" && Array.isArray(rule.value)) rule.value.forEach(collect);
  };
  spec.rules.forEach(collect);
  spec.exclude.forEach(collect);
  return [
    item.rating == null
      ? fields.has("rating")
        ? t("No rating score")
        : ""
      : t("Rating {rating}/10", { rating: formatNumber(item.rating, 1) }),
    item.voteCount == null
      ? fields.has("votes")
        ? t("No vote count")
        : ""
      : t("Votes {count}", { count: formatNumber(item.voteCount) }),
    item.popularity == null
      ? fields.has("popularity")
        ? t("No popularity score")
        : ""
      : t("Popularity {score}", { score: formatNumber(item.popularity) }),
    fields.has("runtime") && !item.runtimeMinutes ? t("No runtime") : "",
    fields.has("year") && !item.year ? t("No release year") : "",
  ]
    .filter(Boolean)
    .join(" · ");
}

// Collection validation returns source link errors as field messages.
export function collectionPreviewError(error: unknown): unknown {
  if (error instanceof ApiError && error.code === "validation") {
    const invalidLink = error.fields?.find(
      (field) =>
        field.message === "Couldn't read this MDBList link. Paste a list link from MDBList.",
    );
    if (invalidLink) return new Error(t(invalidLink.message));
  }
  return error;
}
