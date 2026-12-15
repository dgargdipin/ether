import type { CollectionSort, CollectionSpec, Rule, Source } from "../../../lib/contract";
import { blankSpec, normalizeSpec } from "../../../lib/rules";
import { scopeForType } from "../../collections/ContentScope";
import type { Library } from "../api";
import {
  filterExpression,
  readQuery,
  type Chip,
  type FilterExpression,
  type FilterGroup,
} from "./catalogQuery";

export function hasActiveBrowseFilter(params: URLSearchParams): boolean {
  return Boolean(
    params.get("q")?.trim() ||
    params.get("genre")?.trim() ||
    params.get("decade")?.trim() ||
    params.get("waiting") === "1" ||
    readQuery(params.get("filters")).chips.length > 0,
  );
}

function ruleFromBrowseChip(chip: Chip): Rule | null {
  if (!chip.value.trim() || chip.op === "not") return null;
  const n = Number(chip.value);
  switch (chip.field) {
    case "title":
      return chip.op === "is" && [...chip.value].length >= 3 && !/[%_\\]/.test(chip.value)
        ? { field: "titleText", op: "is", value: chip.value }
        : null;
    case "genre":
    case "language":
    case "country":
      return {
        field: chip.field,
        op: "in",
        value: [chip.value],
        ...(chip.label ? { label: chip.label } : {}),
      };
    case "decade":
      return Number.isInteger(n) && n > 0
        ? { field: "year", op: "between", value: [n, n + 9] }
        : null;
    case "year":
    case "rating":
    case "votes":
    case "popularity":
      if (!Number.isFinite(n) || n <= 0) return null;
      return {
        field: chip.field,
        op: chip.op === "min" ? "gte" : chip.op === "max" ? "lte" : "is",
        value: n,
      };
    case "certification":
      return { field: "contentRating", op: "in", value: [chip.value] };
    case "keyword":
      return { field: "keyword", op: "in", value: [{ name: chip.value }], label: chip.value };
    case "studio":
      return { field: "studio", op: "in", value: [{ name: chip.value }], label: chip.value };
    case "collection":
      return Number.isSafeInteger(n) && n > 0
        ? { field: "collection", op: "in", value: [n], label: chip.label }
        : null;
    case "cast":
    case "director":
    case "writer":
      return Number.isSafeInteger(n) && n > 0
        ? {
            field: "person",
            op: "in",
            value: [{ id: n, role: chip.field }],
            label: chip.label || chip.value,
          }
        : null;
    case "released":
    case "dateAdded": {
      const date = chip.value;
      if (!/^\d{4}-\d{2}-\d{2}$/.test(date) || !Number.isFinite(Date.parse(date))) return null;
      const field = chip.field === "released" ? "released" : "addedAt";
      if (chip.op === "is") return { field, op: "between", value: [date, date] };
      return { field, op: chip.op === "max" ? "lte" : "gte", value: date };
    }
    case "etherAdded": {
      const date = chip.value.slice(0, 10);
      if (!date) return null;
      if (chip.op === "is") return { field: "etherAdded", op: "between", value: [date, date] };
      return { field: "etherAdded", op: chip.op === "max" ? "lte" : "gte", value: date };
    }
    case "anime":
      return { field: "keyword", op: "in", value: [{ name: "anime" }], label: "anime" };
    case "kids":
      return { field: "genre", op: "in", value: ["Kids"] };
    default:
      return null;
  }
}

type ConversionFailure =
  { reason: "unsupported-filter"; field: string } | { reason: "unsupported-group" };
type RuleConversion = { match: CollectionSpec["match"]; rules: Rule[] } | ConversionFailure;

function groupRules(group: FilterGroup): RuleConversion {
  const match = group.mode === "or" ? "any" : "all";
  const rules: Rule[] = [];
  for (const child of group.children) {
    if (child.kind === "qualities") return { reason: "unsupported-filter", field: "quality" };
    if (child.kind === "chip") {
      const rule = ruleFromBrowseChip(child.chip);
      if (!rule) return { reason: "unsupported-filter", field: child.chip.field };
      rules.push(rule);
      continue;
    }

    const result = groupRules(child);
    if ("reason" in result) return result;
    if (group.children.length === 1) return result;
    if (result.match === match || result.rules.length <= 1) {
      rules.push(...result.rules);
    } else if (
      result.match === "any" &&
      result.rules.every((r) => r.field === "genre" && r.op === "in" && Array.isArray(r.value))
    ) {
      rules.push({ field: "genre", op: "in", value: result.rules.flatMap((r) => r.value) });
    } else {
      return { reason: "unsupported-group" };
    }
  }
  return { match, rules };
}

export function collectionSpecFromBrowse(
  params: URLSearchParams,
  library: Pick<Library, "id" | "source" | "mediaType">,
  aiSpec?: CollectionSpec | null,
): { spec: CollectionSpec } | ConversionFailure {
  const mediaType: "movie" | "show" = library.mediaType === "show" ? "show" : "movie";
  const contentScope = [library.source === "builtin" ? mediaType : `library:${library.id}`];
  // AI browse displays a collection preview. Save that same draft.
  if (aiSpec) return { spec: normalizeSpec({ ...aiSpec, id: undefined }) };
  if (params.get("waiting") === "1") return { reason: "unsupported-filter", field: "waiting" };

  const base = blankSpec(mediaType);
  const advanced = filterExpression(readQuery(params.get("filters")));
  const q = params.get("q")?.trim() ?? "";
  const genre = params.get("genre");
  const decade = params.get("decade");
  const legacy: FilterExpression[] = [];
  const addFilter = (field: string, value: string | null) => {
    if (value) legacy.push({ kind: "chip", chip: { field, op: "is", value } });
  };
  addFilter("title", q);
  addFilter("genre", genre);
  addFilter("decade", decade);
  const expression: FilterGroup = {
    kind: "group",
    mode: "and",
    children: advanced.children.length ? [...legacy, advanced] : legacy,
  };
  const converted = groupRules(expression);
  if ("reason" in converted) return converted;

  const rawSort = params.get("sort");
  const mappedSort: CollectionSort | undefined =
    rawSort === "popularity" ||
    rawSort === "released" ||
    rawSort === "rating" ||
    rawSort === "added" ||
    rawSort === "title"
      ? rawSort
      : rawSort === "year"
        ? "released"
        : undefined;
  const rawDesc = params.get("desc");
  return {
    spec: normalizeSpec({
      ...base,
      name: q.slice(0, 120),
      mediaType,
      contentScope,
      localOnly: true,
      match: converted.match,
      rules: converted.rules,
      sort: mappedSort ?? base.sort,
      sortDesc: rawDesc === "0" || rawDesc === "1" ? rawDesc === "1" : mappedSort !== "title",
    }),
  };
}

export function canTakeHandPickedTitles(
  spec: CollectionSpec,
  selectedTypes: Iterable<string>,
): boolean {
  if (!spec.id || spec.builtIn || spec.ownerUserId || spec.addonSync) return false;
  if (spec.releaseMode === "upcoming") return false;
  if (spec.rules.length > 0 || spec.exclude.length > 0) return false;
  if (
    spec.sources.some((source) => source.kind === "catalog" || source.kind.startsWith("ether-row:"))
  ) {
    return false;
  }
  if (spec.mediaType !== "mixed") {
    for (const type of selectedTypes) {
      if (type && type !== spec.mediaType) return false;
    }
  }
  return true;
}

export function appendHandPickedTitles(spec: CollectionSpec, keys: string[]): CollectionSpec {
  const cleanKeys = [...new Set(keys.filter(Boolean))];
  if (cleanKeys.length === 0) return spec;
  let updated = false;
  const nextSources: Source[] = spec.sources
    .filter((source) => source.kind !== "catalog")
    .map((source) => {
      if (!updated && source.kind === "titles") {
        updated = true;
        return {
          kind: "titles",
          keys: [...new Set([...source.keys, ...cleanKeys])],
        };
      }
      return source;
    });
  if (!updated) {
    nextSources.push({ kind: "titles", keys: cleanKeys });
  }
  return {
    ...spec,
    localOnly: false,
    sources: nextSources,
    ...(spec.excludeKeys
      ? { excludeKeys: spec.excludeKeys.filter((key) => !cleanKeys.includes(key)) }
      : {}),
  };
}

export function newHandPickedCollectionSpec(
  items: { key: string; type?: string }[],
  libraryType?: string,
): CollectionSpec {
  const types = new Set(
    items
      .map((item) => item.type)
      .filter((type): type is "movie" | "show" => type === "movie" || type === "show"),
  );
  const mediaType: CollectionSpec["mediaType"] =
    types.size > 1
      ? "mixed"
      : types.has("show") || (types.size === 0 && libraryType === "show")
        ? "show"
        : "movie";
  const keys = [...new Set(items.map((item) => item.key).filter(Boolean))];
  return normalizeSpec({
    ...blankSpec(mediaType === "mixed" ? "movie" : mediaType),
    mediaType,
    contentScope: scopeForType(mediaType),
    sources: [{ kind: "titles", keys }],
    sort: "source",
    limit: 0,
    localOnly: false,
  });
}
