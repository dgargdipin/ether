import { useCollectionLibraries } from "../collections/ContentScope";
// The one row drawer (design §2.6): "+" opens it at "What fills this row?",
// picking a source turns it into that row's settings, and clicking a row
// opens the same drawer to edit it. Every change goes straight into the page
// draft, so the page behind it previews it as you go.
import {
  Badge,
  type ContextMenuEntry,
  Button,
  Input,
  Select,
  Spinner,
  Switch,
  cn,
  toast,
} from "@braedonsaunders/appkit-ui";
import {
  ArrowDown,
  ArrowUp,
  Check,
  ChevronDown,
  ChevronLeft,
  ChevronRight,
  GripVertical,
  Pencil,
  Plus,
  Puzzle,
  Search,
  X,
} from "lucide-react";
import {
  useEffect,
  useId,
  useLayoutEffect,
  useMemo,
  useRef,
  useState,
  type ReactNode,
} from "react";
import { Link, useLocation } from "react-router-dom";
import { ActionMenu } from "../../components/ActionMenu";
import { Drawer } from "../../components/Drawer";
import { checkLivePreview } from "./previewRatings";
import { editCollectionHref, newCollectionHref } from "../collections/links";
import { useCollectionUsage } from "../collections/UsedOn";
import { ChipGroup, Segmented } from "../../components/fields";
import { SubtabNav } from "../../components/layout";
import { ToolbarPicker } from "../../components/ToolbarPicker";
import { viewerName } from "../../components/pickers";
import { t, tn } from "../../i18n";
import { useLocale } from "../../i18n/react";
import { api, errorMessage, isAbort } from "../../lib/api";
import { formatNumber } from "../../lib/format";
import type { CollectionSpec, Viewer } from "../../lib/contract";
import {
  MAX_ROWS_PER_LIBRARY_ROW,
  SOURCE_GROUP_ORDER,
  audienceNeedsViewer,
  daypartLabel,
  fillLibrary,
  rowScopeLibraries,
  hasCollectionCardSelection,
  hideWatchedLabel,
  defaultSeasonal,
  MAX_SEASONAL_OFFSET,
  SEASONAL,
  type SeasonalHoliday,
  holidayGroupLabel,
  holidays,
  monthNames,
  newRowId,
  presetOf,
  presetSchedule,
  sourceGroupLabel,
  type CollectionPageRow,
  type Daypart,
  type Experience,
  type FacetValueOption,
  type PageLibrary,
  type PageRow,
  type PageSource,
  type PreviewRequest,
  type PreviewRow,
  type RowCard,
  type RowLook,
  type RowParam,
  type RowPlacement,
  type RowPreview,
  type RowStyle,
  type Schedule,
  type SchedulePreset,
  type SourcesDoc,
} from "../../lib/pages";
import {
  KindChip,
  previewCountReason,
  previewHiddenReason,
  RowGrid,
  VelaOnlyChip,
} from "./RowVisuals";

export type DrawerState =
  | {
      kind: "add";
      at: number;
      picking: boolean;
      replacing?: boolean;
      beforeIndex?: number;
      tab?: "settings" | "content";
      preset?: { source: string; params: Record<string, string> };
    }
  | { kind: "edit"; rowId: string; hubId?: string; tab?: "settings" | "content" };

export interface DrawerContext {
  pageKey: string;
  pageName: string;

  /** The library of a library page; null on Home. */
  library: PageLibrary | null;
  /** Every library a Home row can draw from. */
  libraries: PageLibrary[];
  sources: PageSource[] | null;
  collections?: SourcesDoc["collections"];
  seasonalOptions?: SourcesDoc["seasonalOptions"];
  seasonalRowId?: string;
  collectionSpecs?: ReadonlyMap<string | undefined, CollectionSpec>;
  rowPreviews?: PreviewRow[];
  previewPositions?: ReadonlyMap<string, number>;
  firstProgressTitle?: string;
  rowPositions?: ReadonlyMap<string, number>;
  sourcesError: unknown;
  viewers: Viewer[];
  /** Editing for one viewer: only Look and Placement change, just for them. */
  editingFor: Viewer | null;
  preview: PreviewRequest;
  previewRating?: string;
  /** The draft's rows, so the picker says what's already on the page. */
  rows?: PageRow[];
  position: number;
  collectionReturn?: string;
  savedRowIds?: ReadonlySet<string>;
  jumpToRow: (id: string) => void;
  visiblePosition?: number;
  visiblePositions?: number;
}

/** "New collection…": Collection Studio, which comes back here with it as a new row. */
function newCollectionLink(
  pageKey: string,
  viewer?: Viewer | null,
  position?: number,
  prompt?: string,
  collectionReturn?: string,
): string {
  const back = new URLSearchParams({ page: pageKey });
  if (viewer) back.set("editing", String(viewer.id));
  if (position) back.set("position", String(position));
  return newCollectionHref({
    returnTo: collectionReturn ?? `/recommendations?${back}&add=collection:`,
    ...(prompt ? { describe: prompt } : {}),
  });
}

// ---------------------------------------------------------------- layout bits

function Section({ title, hint, children }: { title: string; hint?: string; children: ReactNode }) {
  return (
    <section className="space-y-2" aria-label={title}>
      <div>
        <h3 className="text-xs font-semibold uppercase tracking-wider text-fg-subtle">{title}</h3>
        {hint ? <p className="mt-0.5 text-sm text-fg-muted">{hint}</p> : null}
      </div>
      <div className="space-y-3.5 rounded-xl border border-border bg-surface p-3.5 text-sm">
        {children}
      </div>
    </section>
  );
}

function Line({
  label,
  hint,
  children,
}: {
  label: ReactNode;
  hint?: ReactNode;
  children?: ReactNode;
}) {
  return (
    <div className="space-y-1 border-t border-border-subtle pt-3 first:border-0 first:pt-0">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <span className="font-medium text-fg">{label}</span>
        {children}
      </div>
      {hint ? <p className="text-xs text-fg-muted">{hint}</p> : null}
    </div>
  );
}

function NumberField({
  label,
  value,
  onChange,
  min = 1,
  max = 50,
  disabled,
}: {
  label: string;
  value: number | undefined;
  onChange: (v: number | undefined) => void;
  min?: number;
  max?: number;
  disabled?: boolean;
}) {
  return (
    <Input
      aria-label={label}
      type="number"
      inputMode="numeric"
      min={min}
      max={max}
      className="h-8 w-20"
      disabled={disabled}
      value={value ?? ""}
      onChange={(e) => {
        const raw = e.currentTarget.value;
        if (raw === "") return onChange(undefined);
        const n = Math.round(Number(raw));
        if (Number.isFinite(n)) onChange(Math.min(max, Math.max(min, n)));
      }}
    />
  );
}

// ---------------------------------------------------------------- source picker

/** A plugin's slug label ("popular-week") in words ("Popular week"). */
function humanize(label: string): string {
  if (!/^[a-z0-9]+([-_][a-z0-9]+)+$/.test(label)) return label;
  const words = label.replace(/[-_]/g, " ");
  return words.charAt(0).toUpperCase() + words.slice(1);
}

interface PickEntry {
  key: string;
  /** Plugin entries sit under their library or plugin ("Music", "Cinemeta"). */
  sub?: string;
  /** Extra words search matches: genres and other choices, library names. */
  terms: string;
  source: PageSource;
  title: string;
  description: string;
  params: Record<string, string>;
  /** Rows of exactly this entry (this collection, this shelf) in the draft. */
  used: number;
  existingPosition?: number;
  existingRowId?: string;
  collectionScope?: string[];
}

function entriesFor(
  sources: PageSource[],
  rows: PageRow[] | undefined,
  libraryNames: Map<number, string>,
  collectionScopes?: Map<string, string[] | undefined>,
  scopeNames?: Map<string, string>,
  specs?: ReadonlyMap<string | undefined, CollectionSpec>,
  rowPositions?: ReadonlyMap<string, number>,
): PickEntry[] {
  const out: PickEntry[] = [];
  const positionOf = (row: PageRow | undefined) => row && rowPositions?.get(row.id);
  const usedBy = (kind: string, key?: string, value?: string) =>
    rows
      ? rows.filter((r) => r.source.kind === kind && (!key || r.source.params?.[key] === value))
          .length
      : 0;
  for (const s of sources) {
    if (!s.available) continue;
    const ref = s.params?.find((p) => p.type === "ref" && p.required);
    const terms = [
      s.plugin ?? "",
      ...(s.keywords ?? []).flatMap((keyword) => [keyword, t(keyword)]),
      ...(s.params ?? []).flatMap((p) => (p.choices ?? []).map((c) => c.label)),
      ...(s.libraries ?? []).map((id) => libraryNames.get(id) ?? ""),
    ].join(" ");
    if (ref && s.refs?.length) {
      for (const r of s.refs) {
        // A shelf's label is "<Library> › <shelf>" on Home: the shelf is the
        // title, its library and plugin go under it.
        const [lib, shelf] = r.label.includes(" › ")
          ? (r.label.split(" › ", 2) as [string, string])
          : ["", r.label];
        const sub = s.group === "plugins" ? lib || s.plugin || undefined : undefined;
        const collectionScope =
          s.kind === "collection" ? collectionScopes?.get(r.value) : undefined;
        out.push({
          key: `${s.kind}:${r.value}`,
          source: s,
          sub,
          collectionScope,
          terms: `${terms} ${lib} ${collectionSearchTerms(specs?.get(r.value))}`,
          title: humanize(shelf),
          description:
            s.kind === "collection"
              ? collectionScope
                  ?.map((scope) => scopeNames?.get(scope))
                  .filter(Boolean)
                  .join(" · ") || t("Collection")
              : s.kind === "surface"
                ? t("Drawn by {plugin} in Vela", {
                    plugin: s.plugin ?? r.label.split(" · ")[0] ?? t("a plugin"),
                  })
                : [s.plugin, lib].filter(Boolean).join(" · ") || s.title,
          params: { [ref.key]: r.value },
          used: rows ? usedBy(s.kind, ref.key, r.value) : s.used,
          existingPosition:
            s.kind === "collection"
              ? positionOf(
                  rows?.find(
                    (row) =>
                      row.placement.mode !== "hide" &&
                      row.source.kind === s.kind &&
                      row.source.params?.[ref.key] === r.value,
                  ),
                )
              : undefined,
        });
      }
      continue;
    }
    if (ref && s.kind === "collection") continue; // no collections yet: "New collection…" covers it
    out.push({
      key: s.kind,
      source: s,
      sub: s.group === "plugins" ? s.plugin || undefined : undefined,
      terms: `${terms} ${collectionSearchTerms(specs?.get(s.collectionId))}`,
      title: s.collectionName ?? humanize(s.title),
      description:
        s.plugin && s.params?.some((p) => p.key === "genre" && p.choices?.length)
          ? [s.description, t("Filter by genre in Collection Studio.")].filter(Boolean).join(" ")
          : s.description,
      params: {},
      existingRowId: ["continue", "up-next"].includes(s.kind)
        ? rows?.find((row) => row.source.kind === s.kind)?.id
        : undefined,
      used: s.kind === "picked-by-ether" ? 0 : rows ? usedBy(s.kind) : s.used,
    });
    for (const [id, name] of Object.entries(s.collectionNames ?? {})) {
      out.push({
        key: id,
        source: { ...s, collectionId: id, collectionName: name },
        title: name,
        description: s.description,
        terms: `${terms} ${collectionSearchTerms(specs?.get(id))}`,
        params: {},
        used: rows?.filter((row) => row.source.collectionId === id).length ?? 0,
        existingPosition: positionOf(
          rows?.find((row) => row.placement.mode !== "hide" && row.source.collectionId === id),
        ),
      });
    }
  }
  return out;
}

function isBuiltInRow(source: PageSource): boolean {
  return (
    source.kind !== "picked-by-ether" &&
    source.kind !== "collection" &&
    !source.plugin &&
    source.group !== "plugins"
  );
}

function PickButton({
  entry: e,
  heading,
  pluginGroup,
  onPick,
  jumpToRow,
}: {
  entry: PickEntry;
  heading?: string;
  pluginGroup: boolean;
  jumpToRow: DrawerContext["jumpToRow"];
  onPick: (s: PageSource, params: Record<string, string>) => void;
}) {
  return (
    <>
      {heading ? (
        <p className="col-span-full mt-2 text-[11px] font-semibold text-fg-muted first:mt-0">
          {heading}
        </p>
      ) : null}
      <div className="relative">
        <button
          type="button"
          aria-label={e.title}
          onClick={() => onPick(e.source, e.params)}
          className={cn(
            "block w-full rounded-lg border border-transparent px-2.5 py-1.5 text-start hover:border-border hover:bg-surface max-md:min-h-10",
            e.existingRowId && "pe-20",
          )}
        >
          <span className="flex flex-wrap items-center gap-1.5">
            <span className="text-sm font-medium text-fg">{e.title}</span>
            <span className="inline-flex items-center gap-1.5">
              {isBuiltInRow(e.source) ? <Badge variant="outline">{t("Built in")}</Badge> : null}
              {!e.existingRowId && e.used > 0 ? (
                <span className="text-[11px] text-fg-subtle">
                  {e.existingPosition
                    ? t("Already row #{n} on this page", { n: e.existingPosition })
                    : t("used here")}
                </span>
              ) : null}
            </span>
            {e.source.kind === "surface" || e.source.kind.startsWith("surface:") ? (
              <VelaOnlyChip />
            ) : null}
          </span>
          {e.source.kind !== "picked-by-ether" ? (
            <span className="block text-xs text-fg-muted">
              {pluginGroup && e.source.plugin && !e.description.includes(e.source.plugin)
                ? `${e.source.plugin} · ${e.description}`
                : e.description}
            </span>
          ) : null}
        </button>
        {e.existingRowId ? (
          <a
            href={`#home-row-${e.existingRowId}`}
            onClick={(event) => {
              event.preventDefault();
              jumpToRow(e.existingRowId!);
            }}
            className="absolute end-2 top-2 text-[11px] text-primary underline max-md:top-0 max-md:inline-flex max-md:min-h-10 max-md:items-center"
          >
            {t("used here")}
          </a>
        ) : null}
      </div>
    </>
  );
}

function collectionSearchTerms(spec?: CollectionSpec): string {
  if (!spec) return "";
  const rules = spec.rules.filter((rule) =>
    ["genre", "contentRating", "group"].includes(rule.field),
  );
  return [
    spec.description,
    ...rules.map((rule) => {
      const text = [rule.label, ...(rule.labels ?? []), JSON.stringify(rule.value)].join(" ");
      if (
        rule.field === "genre" &&
        /(?:16|10751)/.test(text) &&
        !["isNot", "notIn"].includes(rule.op)
      )
        return `${text} animated family`;
      return rule.field === "contentRating" &&
        /\b(?:G|PG|TV-Y7?|TV-G|TV-PG)\b/i.test(text.replaceAll("PG-13", "")) &&
        !["isNot", "notIn", "gte"].includes(rule.op)
        ? `${text} family children`
        : text;
    }),
  ].join(" ");
}

const familySearchTerms =
  /\b(kids?|grandkids?|animated|animation|children|child|cartoons?|family)\b/i;

function SourcePicker({
  sources,
  collections,
  specs,
  position,
  error,
  onPick,
  rows,
  rowPositions,
  jumpToRow,
  collectionReturn,
  pageKey,
  editingFor,
  libraries,
}: {
  sources: PageSource[] | null;
  collections?: SourcesDoc["collections"];
  specs?: DrawerContext["collectionSpecs"];
  position: number;
  error: unknown;
  onPick: (s: PageSource, params: Record<string, string>) => void;
  rows?: PageRow[];
  rowPositions?: ReadonlyMap<string, number>;
  pageKey: string;
  jumpToRow: DrawerContext["jumpToRow"];
  collectionReturn?: string;
  editingFor: Viewer | null;
  libraries: PageLibrary[];
}) {
  const [q, setQ] = useState("");
  const [collectionMedia, setCollectionMedia] = useState("all");
  const { locale } = useLocale();
  const scopeLibraries = useCollectionLibraries();
  const groups = useMemo(() => {
    const needle = q.trim().toLowerCase();
    const names = new Map(libraries.map((l) => [l.id, l.name]));
    const scopes = new Map((collections ?? []).map((c) => [c.id, c.contentScope]));
    const scopeNames = new Map(scopeLibraries.map((l) => [l.value, l.label]));
    scopeNames.set("all", t("All"));
    const entries = entriesFor(
      sources ?? [],
      rows,
      names,
      scopes,
      scopeNames,
      specs,
      rowPositions,
    ).filter((e) => {
      const haystack = `${e.title} ${e.description} ${e.terms}`.toLowerCase();
      return (
        !needle ||
        haystack.includes(needle) ||
        (familySearchTerms.test(needle) && familySearchTerms.test(haystack))
      );
    });
    const byGroup = new Map<string, PickEntry[]>();
    for (const e of entries) {
      const g = e.source.kind === "collection" ? "collections" : e.source.group || "more";
      const group = byGroup.get(g) ?? [];
      group.push(e);
      byGroup.set(g, group);
    }
    return [...byGroup.entries()]
      .sort(([a], [b]) => {
        const rank = (group: string) =>
          group === "picked-by-ether"
            ? -2
            : group === "collections"
              ? -1
              : (SOURCE_GROUP_ORDER.indexOf(group) + 100) % 100;
        return rank(a) - rank(b);
      })
      .map(([g, items]) => ({
        group: g,
        label: g === "picked-by-ether" ? t("Suggestions") : sourceGroupLabel(g),
        // Plugin rows sit together under their library or plugin.
        items:
          g === "plugins"
            ? [...items].sort((a, b) => (a.sub ?? "").localeCompare(b.sub ?? ""))
            : g === "collections" && collectionMedia !== "all"
              ? items.filter((item) => {
                  if (!item.collectionScope) return true;
                  const selected = scopeLibraries.find(
                    (library) => library.value === collectionMedia,
                  );
                  return item.collectionScope.some(
                    (entry) =>
                      entry === "all" ||
                      entry === collectionMedia ||
                      entry === selected?.mediaType ||
                      (selected?.value === selected?.mediaType &&
                        scopeLibraries.some(
                          (library) =>
                            library.value === entry && library.mediaType === collectionMedia,
                        )),
                  );
                })
              : items,
      }))
      .map((group) =>
        group.group === "collections"
          ? {
              ...group,
              items: group.items.sort(
                (a, b) =>
                  Number(b.source.kind === "collection") - Number(a.source.kind === "collection"),
              ),
            }
          : group,
      );
  }, [
    sources,
    q,
    locale,
    rows,
    libraries,
    collections,
    scopeLibraries,
    collectionMedia,
    specs,
    rowPositions,
  ]);
  const canCollect = (sources ?? []).some((s) => s.kind === "collection" && s.available);
  const emptySearch = Boolean(q.trim() && groups.every((group) => !group.items.length));
  if (error) return <p className="text-sm text-danger">{errorMessage(error)}</p>;
  if (!sources) return <Spinner size={18} label={t("Loading what can fill a row")} />;
  return (
    <div className="space-y-4">
      <div>
        <h3 className="text-base font-semibold text-fg">{t("What fills this row?")}</h3>
      </div>
      {sources.some((source) => source.unavailable === "metadata_source_unavailable") ? (
        <p className="text-sm text-fg-muted">
          {t("Some discovery rows need a metadata source that provides lists.")}
        </p>
      ) : null}
      <div className="relative">
        <Search
          size={14}
          className="absolute left-2.5 top-1/2 -translate-y-1/2 text-fg-subtle"
          aria-hidden
        />
        <Input
          aria-label={t("Search rows")}
          className="h-9 pl-8"
          placeholder={t("Search: trending, a genre, a library, playlists…")}
          value={q}
          onChange={(e) => setQ(e.currentTarget.value)}
        />
      </div>
      {emptySearch ? (
        <div className="space-y-2 rounded-lg border border-border p-3 text-sm">
          <p>{t("No rows match “{query}”.", { query: q.trim() })}</p>
          {canCollect ? (
            <Link
              to={newCollectionLink(pageKey, editingFor, position, q.trim(), collectionReturn)}
              className="font-medium text-primary hover:underline max-md:inline-flex max-md:min-h-10 max-md:items-center"
            >
              {t("Make one: Describe it →")}
            </Link>
          ) : null}
        </div>
      ) : null}
      {canCollect && !groups.some((group) => group.group === "collections") ? (
        <Link
          to={newCollectionLink(pageKey, editingFor, position, undefined, collectionReturn)}
          className="inline-flex items-center gap-1 text-sm font-medium text-primary hover:underline max-md:min-h-10"
        >
          <Plus size={13} /> {t("New collection…")}
        </Link>
      ) : null}
      <div className="space-y-4">
        {groups.map((g) => (
          <div key={g.group} role="group" aria-label={g.label}>
            <div className="mb-1 flex flex-wrap items-center justify-between gap-2">
              <h4 className="text-xs font-semibold uppercase tracking-wider text-fg-subtle">
                {g.label}
              </h4>
              {g.group === "collections" && (scopeLibraries.length > 0 || canCollect) ? (
                <div className="flex items-center gap-1.5">
                  {scopeLibraries.length > 0 ? (
                    <ToolbarPicker
                      ariaLabel={t("Filter collections by media type")}
                      value={collectionMedia}
                      onChange={setCollectionMedia}
                      options={[{ value: "all", label: t("All") }, ...scopeLibraries]}
                    />
                  ) : null}
                  {canCollect ? (
                    <Link
                      to={newCollectionLink(
                        pageKey,
                        editingFor,
                        position,
                        undefined,
                        collectionReturn,
                      )}
                      aria-label={t("New collection…")}
                      title={t("New collection…")}
                      className="inline-flex size-7 items-center justify-center rounded-md border border-border text-fg-muted hover:bg-surface hover:text-primary"
                    >
                      <Plus size={14} aria-hidden />
                    </Link>
                  ) : null}
                </div>
              ) : null}
            </div>
            {g.group === "picked-by-ether" ? (
              <p className="mb-1 text-xs text-fg-muted">
                {t("Ether uses each viewer’s watch history and taste, plus what’s popular or new.")}
              </p>
            ) : null}
            {g.group === "collections" ? (
              <p className="mb-1 text-xs text-fg-muted">
                {t("Edit these collections in Collection Studio.")}
              </p>
            ) : null}
            <div className="grid items-start gap-x-4 gap-y-0.5 sm:grid-cols-2">
              {g.group === "collections" && g.items.length === 0 ? (
                <p className="col-span-full px-2.5 py-2 text-xs text-fg-muted">
                  {t("No collections match this filter.")}
                </p>
              ) : null}
              {g.items.map((e, i) => (
                <PickButton
                  key={e.key}
                  entry={e}
                  heading={e.sub && e.sub !== g.items[i - 1]?.sub ? e.sub : undefined}
                  pluginGroup={g.group === "plugins"}
                  onPick={onPick}
                  jumpToRow={jumpToRow}
                />
              ))}
            </div>
          </div>
        ))}
      </div>
    </div>
  );
}

// ---------------------------------------------------------------- parameters

function FacetPicker({
  param,
  value,
  library,
  onChange,
  disabled,
}: {
  param: RowParam;
  value: string;
  library: number | null;
  onChange: (v: string) => void;
  disabled?: boolean;
}) {
  const [pinning, setPinning] = useState(Boolean(value));
  const [q, setQ] = useState("");
  const [values, setValues] = useState<FacetValueOption[] | null>(null);
  useEffect(() => {
    if (!pinning || library == null || !param.facet) return;
    const ctl = new AbortController();
    const timer = window.setTimeout(() => {
      api
        .facetValues(library, param.facet!, q, ctl.signal)
        .then((r) => setValues(r.values ?? []))
        .catch((e) => {
          if (!isAbort(e)) setValues([]);
        });
    }, 200);
    return () => {
      window.clearTimeout(timer);
      ctl.abort();
    };
  }, [pinning, library, param.facet, q]);
  return (
    <div className="space-y-2 border-t border-border-subtle pt-3 first:border-0 first:pt-0">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <span className="font-medium text-fg">{param.label}</span>
        <Segmented
          ariaLabel={param.label}
          size="sm"
          value={pinning ? "pin" : "ether"}
          onChange={(v) => {
            setPinning(v === "pin");
            if (v === "ether") onChange("");
          }}
          options={[
            { value: "ether", label: t("Ether picks"), disabled },
            { value: "pin", label: t("Pick one…"), disabled },
          ]}
        />
      </div>
      {pinning ? (
        <div className="space-y-2">
          {value ? (
            <p className="text-sm">
              {t("Selected:")}{" "}
              <Badge variant="info">{values?.find((v) => v.value === value)?.label ?? value}</Badge>
            </p>
          ) : null}
          <Input
            aria-label={t("Search {facet}", { facet: param.label })}
            className="h-8"
            placeholder={t("Search…")}
            value={q}
            disabled={disabled}
            onChange={(e) => setQ(e.currentTarget.value)}
          />
          {library == null ? (
            <p className="text-xs text-fg-muted">{t("Choose a library first.")}</p>
          ) : values === null ? (
            <Spinner size={14} />
          ) : (
            <div className="flex flex-wrap gap-1.5 md:max-h-40 md:overflow-y-auto">
              {values.map((v) => (
                <button
                  key={v.value}
                  type="button"
                  disabled={disabled}
                  onClick={() => onChange(v.value)}
                  className={cn(
                    "rounded-full border px-2.5 py-0.5 text-xs max-md:min-h-10 max-md:px-3",
                    v.value === value
                      ? "border-primary bg-primary text-primary-fg"
                      : "border-border hover:border-primary",
                  )}
                >
                  {v.label}
                  {v.count ? <span className="ml-1 opacity-70">{v.count}</span> : null}
                </button>
              ))}
            </div>
          )}
        </div>
      ) : null}
    </div>
  );
}

function CollectionOrder({
  value,
  source,
  max,
  onChange,
  disabled,
}: {
  value: string;
  source: PageSource;
  max: number;
  onChange: (value: string) => void;
  disabled: boolean;
}) {
  const ids = value.split(",").filter(Boolean);
  const refs = source.refs ?? [];
  const names = new Map(refs.map((ref) => [ref.value, ref.label]));
  const selected = new Set(ids);
  const choices = refs.filter((ref) => !selected.has(ref.value));
  const move = (index: number, direction: number) => {
    const order = [...ids];
    [order[index], order[index + direction]] = [order[index + direction]!, order[index]!];
    onChange(order.join(","));
  };
  return (
    <div className="space-y-2">
      <ol className="space-y-1">
        {ids.map((id, index) => {
          const name = names.get(id) || t("Unavailable collection");
          return (
            <li
              key={id}
              className="flex flex-wrap items-center gap-1 rounded-lg border border-border px-2 py-1 sm:flex-nowrap"
            >
              <span className="min-w-0 flex-1 truncate">{name}</span>
              <div className="flex items-center gap-1 max-sm:w-full max-sm:justify-end sm:contents">
                <Button
                  type="button"
                  variant="ghost"
                  size="sm"
                  aria-label={t("Move {name} up", { name })}
                  disabled={disabled || index === 0}
                  onClick={() => move(index, -1)}
                >
                  <ArrowUp size={14} />
                </Button>
                <Button
                  type="button"
                  variant="ghost"
                  size="sm"
                  aria-label={t("Move {name} down", { name })}
                  disabled={disabled || index === ids.length - 1}
                  onClick={() => move(index, 1)}
                >
                  <ArrowDown size={14} />
                </Button>
                <Button
                  type="button"
                  variant="ghost"
                  size="sm"
                  aria-label={t("Remove {name}", { name })}
                  disabled={disabled}
                  onClick={() => onChange(ids.filter((other) => other !== id).join(","))}
                >
                  <X size={14} />
                </Button>
              </div>
            </li>
          );
        })}
      </ol>
      {!disabled && choices.length > 0 && ids.length < max ? (
        <ToolbarPicker
          ariaLabel={t("Add a collection")}
          value=""
          onChange={(id) => id && onChange([...ids, id].join(","))}
          searchable
          options={[{ value: "", label: t("Add a collection") }, ...choices]}
        />
      ) : null}
    </div>
  );
}

function ParamControl({
  param,
  source,
  value,
  library,
  onChange,
  disabled,
}: {
  param: RowParam;
  source: PageSource;
  value: string;
  library: number | null;
  onChange: (v: string) => void;
  disabled?: boolean;
}) {
  if (param.type === "bool") {
    return (
      <Line label={param.label}>
        <Switch
          aria-label={param.label}
          checked={(value || param.default) === "true"}
          disabled={disabled}
          onChange={(e) => onChange(String(e.currentTarget.checked))}
        />
      </Line>
    );
  }
  if (param.type === "collectionList") {
    return (
      <CollectionOrder
        value={value}
        source={source}
        max={param.max ?? 50}
        onChange={onChange}
        disabled={!!disabled}
      />
    );
  }
  if (param.type === "text") {
    return (
      <Line label={param.label}>
        <Input
          aria-label={param.label}
          value={value}
          maxLength={param.max}
          disabled={disabled}
          onChange={(e) => onChange(e.currentTarget.value)}
        />
      </Line>
    );
  }
  if (param.type === "facetValue") {
    return (
      <FacetPicker
        param={param}
        value={value}
        library={library}
        onChange={onChange}
        disabled={disabled}
      />
    );
  }
  if (param.type === "count") {
    return (
      <Line label={param.label}>
        <NumberField
          label={param.label}
          value={value ? Number(value) : param.default ? Number(param.default) : undefined}
          min={param.min || 1}
          max={param.max || 10}
          disabled={disabled}
          onChange={(n) => onChange(n === undefined ? "" : String(n))}
        />
      </Line>
    );
  }
  const choices = param.type === "ref" ? (source.refs ?? []) : (param.choices ?? []);
  const current = value || param.default || "";
  if (param.type === "choice" && choices.length <= 4) {
    return (
      <Line label={param.label}>
        <Segmented
          ariaLabel={param.label}
          size="sm"
          value={current}
          onChange={onChange}
          options={choices.map((c) => ({ value: c.value, label: c.label, disabled }))}
        />
      </Line>
    );
  }
  return (
    <Line label={param.label}>
      <ToolbarPicker
        ariaLabel={param.label}
        value={current}
        onChange={onChange}
        disabled={disabled}
        searchable={choices.length > 8}
        options={[
          ...(param.required ? [] : [{ value: "", label: t("Any") }]),
          ...choices.map((c) => ({ value: c.value, label: c.label })),
        ]}
      />
    </Line>
  );
}

// ---------------------------------------------------------------- libraries

function LibrariesSection({
  row,
  source,
  libraries,
  onChange,
  disabled,
}: {
  row: PageRow;
  source: PageSource;
  libraries: PageLibrary[];
  onChange: (r: PageRow) => void;
  disabled?: boolean;
}) {
  const supported = libraries.filter((l) => !source.libraries || source.libraries.includes(l.id));
  const unsupported = libraries.filter((l) => !supported.includes(l));
  const chosen = row.scope.libraries ?? [];
  const these = chosen.length > 0;
  const per = Boolean(row.scope.perLibrary);
  const firstExp = libraries.find((l) => l.id === chosen[0])?.experience;
  const offered = supported.filter((l) => per || !these || !firstExp || l.experience === firstExp);
  const otherKind = supported.filter((l) => !offered.includes(l));
  const fanCount = per ? rowScopeLibraries(row.scope, libraries, source).length : 1;
  const set = (scope: PageRow["scope"]) =>
    onChange({
      ...row,
      scope: {
        libraries: scope.libraries?.length ? scope.libraries : undefined,
        perLibrary: scope.perLibrary || undefined,
      },
    });
  return (
    <Section title={t("Libraries")}>
      <Line label={t("Draw from")}>
        <Segmented
          ariaLabel={t("Draw from")}
          size="sm"
          value={these ? "these" : "any"}
          onChange={(v) =>
            set({
              ...row.scope,
              libraries: v === "these" ? supported.slice(0, 1).map((l) => l.id) : undefined,
            })
          }
          options={[
            { value: "any", label: t("Any library you can watch"), disabled },
            { value: "these", label: t("These libraries"), disabled },
          ]}
        />
      </Line>
      {these ? (
        <LibraryOrder
          chosen={chosen}
          offered={offered}
          libraries={libraries}
          per={per}
          disabled={disabled}
          onChange={(v) => set({ ...row.scope, libraries: v })}
        />
      ) : null}
      {these && otherKind.length ? (
        <p className="text-xs text-fg-muted">
          {t("{libraries}: a different kind of library. Use one row per library to include them.", {
            libraries: otherKind.map((l) => l.name).join(", "),
          })}
        </p>
      ) : null}
      {unsupported.length ? (
        <p className="text-xs text-fg-muted">
          {t("{libraries} can't fill this row.", {
            libraries: unsupported.map((l) => l.name).join(", "),
          })}
        </p>
      ) : null}
      {source.split ? (
        <Line
          label={t("Show as")}
          hint={
            per
              ? fanCount === 0
                ? t("No library here has what it needs")
                : fanCount > MAX_ROWS_PER_LIBRARY_ROW
                  ? t("Only the first {max} libraries get a row.", {
                      max: MAX_ROWS_PER_LIBRARY_ROW,
                    })
                  : tn(
                      fanCount,
                      "One row, kept together with the others. Up to {max} libraries.",
                      "{count} rows kept together, one per library. Up to {max} libraries.",
                      { max: MAX_ROWS_PER_LIBRARY_ROW },
                    )
              : t("One row mixing the libraries.")
          }
        >
          <Segmented
            ariaLabel={t("Show as")}
            size="sm"
            value={per ? "per" : "one"}
            className="[&>button]:transition-none [&>button[aria-checked=true]]:bg-primary [&>button[aria-checked=true]]:text-primary-fg"
            onChange={(v) => set({ ...row.scope, perLibrary: v === "per" })}
            options={[
              {
                value: "one",
                label: t("One combined row"),
                icon: !per && <Check size={14} aria-hidden />,
                disabled,
              },
              {
                value: "per",
                label: t("One row per library"),
                icon: per && <Check size={14} aria-hidden />,
                disabled,
              },
            ]}
          />
        </Line>
      ) : null}
    </Section>
  );
}

/**
 * The chosen libraries as an ordered list: drag a chip, or use its arrows,
 * to set the order (a one-row-per-library row shows its rows in this order).
 * The libraries not chosen sit below, to add.
 */
function LibraryOrder({
  chosen,
  offered,
  libraries,
  per,
  disabled,
  onChange,
}: {
  chosen: number[];
  offered: PageLibrary[];
  libraries: PageLibrary[];
  per: boolean;
  disabled?: boolean;
  onChange: (ids: number[]) => void;
}) {
  const dragFrom = useRef<number | null>(null);
  const name = (id: number) => libraries.find((l) => l.id === id)?.name ?? String(id);
  const move = (from: number, to: number) => {
    if (disabled || from === to || to < 0 || to >= chosen.length) return;
    const next = [...chosen];
    const [id] = next.splice(from, 1);
    next.splice(to, 0, id!);
    onChange(next);
  };
  const addable = offered.filter((l) => !chosen.includes(l.id));
  return (
    <div className="space-y-2">
      <ol className="flex flex-wrap gap-1.5" aria-label={t("Libraries, in order")}>
        {chosen.map((id, i) => (
          <li
            key={id}
            draggable={!disabled && chosen.length > 1}
            onDragStart={(e) => {
              e.dataTransfer.effectAllowed = "move";
              e.dataTransfer.setData("text/plain", String(id));
              dragFrom.current = i;
            }}
            onDragOver={(e) => e.preventDefault()}
            onDrop={(e) => {
              e.preventDefault();
              if (dragFrom.current != null) move(dragFrom.current, i);
              dragFrom.current = null;
            }}
            className="inline-flex items-center gap-1 rounded-full border border-primary bg-primary-subtle py-0.5 pl-1.5 pr-1 text-xs text-fg"
          >
            {chosen.length > 1 ? (
              <GripVertical size={11} className="cursor-grab text-fg-subtle" aria-hidden />
            ) : null}
            {per && chosen.length > 1 ? (
              <span className="font-semibold tabular-nums text-primary">{i + 1}.</span>
            ) : null}
            {name(id)}
            {chosen.length > 1 ? (
              <>
                <button
                  type="button"
                  disabled={disabled || i === 0}
                  onClick={() => move(i, i - 1)}
                  aria-label={t("Move {library} earlier", { library: name(id) })}
                  className="rounded p-0.5 hover:bg-surface disabled:opacity-30 max-md:inline-flex max-md:size-9 max-md:items-center max-md:justify-center"
                >
                  <ChevronLeft size={11} />
                </button>
                <button
                  type="button"
                  disabled={disabled || i === chosen.length - 1}
                  onClick={() => move(i, i + 1)}
                  aria-label={t("Move {library} later", { library: name(id) })}
                  className="rounded p-0.5 hover:bg-surface disabled:opacity-30 max-md:inline-flex max-md:size-9 max-md:items-center max-md:justify-center"
                >
                  <ChevronRight size={11} />
                </button>
              </>
            ) : null}
            <button
              type="button"
              disabled={disabled || chosen.length === 1}
              onClick={() => onChange(chosen.filter((x) => x !== id))}
              aria-label={t("Remove {library}", { library: name(id) })}
              className="rounded p-0.5 hover:bg-surface disabled:opacity-30 max-md:inline-flex max-md:size-9 max-md:items-center max-md:justify-center"
            >
              <X size={11} />
            </button>
          </li>
        ))}
      </ol>
      {addable.length ? (
        <div className="flex flex-wrap items-center gap-1.5">
          <span className="text-xs text-fg-muted">{t("Add")}</span>
          {addable.map((l) => (
            <button
              key={l.id}
              type="button"
              disabled={disabled}
              onClick={() => onChange([...chosen, l.id])}
              className="inline-flex items-center gap-1 rounded-full border border-dashed border-border px-2 py-0.5 text-xs text-fg-muted hover:border-primary hover:text-primary max-md:min-h-10 max-md:px-3"
            >
              <Plus size={11} /> {l.name}
            </button>
          ))}
        </div>
      ) : null}
    </div>
  );
}

// ---------------------------------------------------------------- look

function triState(v: boolean | null | undefined): "source" | "on" | "off" {
  return v == null ? "source" : v ? "on" : "off";
}
function fromTri(v: string): boolean | null {
  return v === "source" ? null : v === "on";
}

/** One Look choice: the row's style and card shape together. */
type LookKind = "posters" | "landscape" | "hero" | "squares" | "round" | "tiles" | "tracks";
const WATCH_LOOKS: LookKind[] = ["posters", "landscape", "hero"];
const LISTEN_LOOKS: LookKind[] = ["squares", "round", "tiles", "tracks"];
const LOOK_VALUES: Record<LookKind, Pick<RowLook, "style" | "card">> = {
  posters: { style: "standard", card: "poster" },
  landscape: { style: "wide", card: "landscape" },
  hero: { style: "hero", card: "" },
  squares: { style: "standard", card: "square" },
  round: { style: "standard", card: "round" },
  tiles: { style: "tiles", card: "" },
  tracks: { style: "tracks", card: "" },
};

/** Which Look a style and card shape amount to. */
function lookOf(style: RowStyle, card: RowCard, listen: boolean): LookKind {
  if (style === "hero") return "hero";
  if (style === "tiles") return "tiles";
  if (style === "tracks") return "tracks";
  if (style === "wide" || card === "landscape") return "landscape";
  if (card === "round") return "round";
  if (card === "square") return "squares";
  if (card === "poster") return "posters";
  return listen ? "squares" : "posters";
}

function lookLabel(k: LookKind): string {
  switch (k) {
    case "posters":
      return t("Posters");
    case "landscape":
      return t("Wide cards");
    case "hero":
      return t("Hero");
    case "squares":
      return t("Squares");
    case "round":
      return t("Round");
    case "tiles":
      return t("Tiles");
    case "tracks":
      return t("Track list");
  }
}

/** A mini sketch of a row in this look. */
function LookSketch({ look }: { look: LookKind }) {
  const box = "rounded-[3px] bg-fg-subtle/45";
  const frame = "flex h-12 items-center gap-1 overflow-hidden rounded-md bg-bg-subtle px-1.5";
  switch (look) {
    case "posters":
      return (
        <span className={frame} aria-hidden>
          {[0, 1, 2, 3, 4].map((i) => (
            <span key={i} className={cn(box, "aspect-[2/3] h-9 shrink-0")} />
          ))}
        </span>
      );
    case "landscape":
      return (
        <span className={frame} aria-hidden>
          {[0, 1, 2].map((i) => (
            <span key={i} className={cn(box, "aspect-video h-6 shrink-0")} />
          ))}
        </span>
      );
    case "hero":
      return (
        <span
          className={cn(frame, "flex-col items-stretch justify-center gap-0.5 py-1")}
          aria-hidden
        >
          <span className={cn(box, "h-6 w-full")} />
          <span className="flex gap-0.5">
            {[0, 1, 2, 3, 4].map((i) => (
              <span key={i} className={cn(box, "h-2.5 flex-1")} />
            ))}
          </span>
        </span>
      );
    case "squares":
    case "round":
      return (
        <span className={frame} aria-hidden>
          {[0, 1, 2, 3].map((i) => (
            <span
              key={i}
              className={cn(box, "aspect-square h-7 shrink-0", look === "round" && "rounded-full")}
            />
          ))}
        </span>
      );
    case "tiles":
      return (
        <span className={cn(frame, "grid grid-cols-3 gap-1 py-1.5")} aria-hidden>
          {[0, 1, 2, 3, 4, 5].map((i) => (
            <span key={i} className={cn(box, "h-3.5")} />
          ))}
        </span>
      );
    case "tracks":
      return (
        <span className={cn(frame, "flex-col items-stretch justify-center gap-1")} aria-hidden>
          {[0, 1, 2].map((i) => (
            <span key={i} className="flex items-center gap-1">
              <span className={cn(box, "size-2.5 shrink-0")} />
              <span className="h-1.5 flex-1 rounded-full bg-fg-subtle/30" />
            </span>
          ))}
        </span>
      );
  }
}

function LookSection({
  look,
  source,
  experience,
  onChange,
}: {
  look: RowLook;
  source: PageSource;
  experience: Experience;
  onChange: (l: RowLook) => void;
}) {
  const listen =
    experience === "listen" || source.look.style === "tiles" || source.look.style === "tracks";
  const usual = lookOf(source.look.style ?? "", source.look.card ?? "", listen);
  const current =
    look.style || look.card ? lookOf(look.style ?? "", look.card ?? "", listen) : usual;
  const collectionCards = source.kind === "collection-cards";
  const choices: LookKind[] = collectionCards
    ? ["posters", "landscape"]
    : [...(listen ? LISTEN_LOOKS : WATCH_LOOKS)];
  if (!choices.includes(current)) choices.push(current);
  const patch = (p: Partial<RowLook>) => {
    const next: RowLook = { ...look, ...p };
    for (const k of Object.keys(next) as (keyof RowLook)[]) {
      if (
        next[k] === null ||
        next[k] === undefined ||
        next[k] === "" ||
        (next[k] === false && k !== "numbered" && k !== "trailer" && k !== "episodeCount")
      )
        delete next[k];
    }
    onChange(next);
  };
  return (
    <Section title={t("Look of this row")}>
      <div className="space-y-2">
        <div
          role="radiogroup"
          aria-label={t("Look")}
          className={cn(
            "grid gap-2",
            collectionCards
              ? "grid-cols-2"
              : choices.length > 3
                ? "grid-cols-2 sm:grid-cols-4"
                : "grid-cols-2 sm:grid-cols-3",
          )}
        >
          {choices.map((k) => {
            const on = k === current;
            return (
              <button
                key={k}
                type="button"
                role="radio"
                aria-checked={on}
                onClick={() => {
                  // The row's usual look follows the source; the others are set.
                  const clearBackdrop =
                    k !== "landscape" && k !== "hero" ? { cleanBackdrop: undefined } : {};
                  if (k === usual) patch({ style: "", card: "", ...clearBackdrop });
                  else patch({ ...LOOK_VALUES[k], ...clearBackdrop });
                }}
                className={cn(
                  "flex flex-col items-stretch gap-1.5 rounded-lg border p-2 text-left transition-colors",
                  on
                    ? "border-primary bg-primary-subtle/40"
                    : "border-border hover:border-primary/60",
                )}
              >
                <LookSketch look={k} />
                <span className="text-xs font-medium text-fg">{lookLabel(k)}</span>
                {k === usual ? (
                  <span className="-mt-1 text-[11px] text-fg-muted">
                    {t("This row's usual look")}
                  </span>
                ) : null}
              </button>
            );
          })}
        </div>
        {!collectionCards ? (
          <p className="text-xs text-fg-muted">
            {listen
              ? t(
                  "Squares and Round work in Plex, Vela and Silo; Tiles and Track list are Vela's listening layouts.",
                )
              : t(
                  "Posters work everywhere. Wide cards show in Vela, Jellyfin, Emby and Apple TV; Hero shows in Plex Web and Vela. Other apps keep clean posters.",
                )}
          </p>
        ) : null}
      </div>
      {!collectionCards && !listen && (current === "landscape" || current === "hero") ? (
        <Line
          label={t("Card artwork")}
          hint={
            look.cleanBackdrop
              ? t("Shows a plain backdrop without a name or logo.")
              : t(
                  "Uses existing titled artwork when available, otherwise adds the logo or title on the backdrop.",
                )
          }
        >
          <Segmented
            ariaLabel={t("Card artwork")}
            size="sm"
            value={look.cleanBackdrop ? "clean" : "logo"}
            onChange={(v) => patch({ cleanBackdrop: v === "clean" || undefined })}
            options={[
              { value: "logo", label: t("Titled artwork") },
              { value: "clean", label: t("Clean backdrop") },
            ]}
          />
        </Line>
      ) : null}
      {!collectionCards ? (
        <>
          <Line
            label={t("Numbered")}
            hint={t(
              "Number the first ten, Top 10 style. Plex, Vela, Silo, Jellyfin and Emby show it.",
            )}
          >
            <Segmented
              ariaLabel={t("Numbered")}
              size="sm"
              value={triState(look.numbered)}
              onChange={(v) => patch({ numbered: fromTri(v) })}
              options={[
                {
                  value: "source",
                  label: t("Like the source"),
                },
                { value: "on", label: t("On") },
                { value: "off", label: t("Off") },
              ]}
            />
          </Line>
          {experience === "watch" || experience === "" ? (
            <Line
              label={t("Trailer on focus")}
              hint={t("Plays a trailer when the row is focused, where the app can.")}
            >
              <Segmented
                ariaLabel={t("Trailer on focus")}
                size="sm"
                value={triState(look.trailer)}
                onChange={(v) => patch({ trailer: fromTri(v) })}
                options={[
                  { value: "source", label: t("Like the source") },
                  { value: "on", label: t("On") },
                  { value: "off", label: t("Off") },
                ]}
              />
            </Line>
          ) : null}
          {!listen && (experience === "watch" || experience === "") ? (
            <Line
              label={t("Episode count")}
              hint={t("Shows how many episodes a show has on its poster.")}
            >
              <Segmented
                ariaLabel={t("Episode count")}
                size="sm"
                value={triState(look.episodeCount)}
                onChange={(v) => patch({ episodeCount: fromTri(v) })}
                options={[
                  { value: "source", label: t("Like the source") },
                  { value: "on", label: t("On") },
                  { value: "off", label: t("Off") },
                ]}
              />
            </Line>
          ) : null}
        </>
      ) : null}
    </Section>
  );
}

// ---------------------------------------------------------------- placement

const DAYPARTS: Daypart[] = ["morning", "afternoon", "evening", "late"];

function SeasonalHolidays({
  row,
  ctx,
  disabled,
  onChange,
}: {
  row: PageRow;
  ctx: DrawerContext;
  disabled: boolean;
  onChange: (row: PageRow) => void;
}) {
  const options = ctx.seasonalOptions ?? [];
  const configured = row.source.seasonal ?? defaultSeasonal(options);
  const collections = ctx.sources?.find((source) => source.kind === SEASONAL)?.refs ?? [];
  const all = holidays();
  const groups = [...new Set(all.map((h) => h.group))];

  const update = (next: SeasonalHoliday) => {
    const holidays = configured.holidays.some((h) => h.id === next.id)
      ? configured.holidays.map((h) => (h.id === next.id ? next : h))
      : [...configured.holidays, next];
    onChange({ ...row, source: { ...row.source, seasonal: { holidays } } });
  };

  return (
    <div className="space-y-3">
      {groups.map((group) => (
        <details
          key={group}
          open={
            group === "seasons" ||
            configured.holidays.some(
              (h) => h.enabled && all.some((info) => info.id === h.id && info.group === group),
            )
          }
        >
          <summary className="cursor-pointer py-1 text-sm font-medium max-md:flex max-md:min-h-10 max-md:items-center">
            {holidayGroupLabel(group)}
          </summary>
          <div className="divide-y divide-line">
            {all
              .filter((h) => h.group === group)
              .map((holiday) => {
                const choice: SeasonalHoliday = configured.holidays.find(
                  (h) => h.id === holiday.id,
                ) ?? { id: holiday.id, enabled: false };
                const builtIn = options.some(
                  (option) => option.id === holiday.id && option.hasDefault,
                );
                const exists = collections.some((c) => c.value === choice.collectionId);
                const hasSource = choice.collectionId ? exists : builtIn;
                return (
                  <div key={holiday.id} className="space-y-2 py-2">
                    <div className="flex flex-wrap items-center justify-between gap-2">
                      <label className="inline-flex items-center gap-2 text-sm max-md:min-h-10">
                        <input
                          type="checkbox"
                          checked={choice.enabled && hasSource}
                          disabled={disabled || !hasSource}
                          onChange={(e) => update({ ...choice, enabled: e.currentTarget.checked })}
                        />
                        {holiday.label}
                      </label>
                      <Select
                        sheetTitle={`${holiday.label} · ${t("Collection")}`}
                        className="w-auto min-w-0"
                        triggerClassName="max-w-full sm:max-w-56"
                        aria-label={`${holiday.label} · ${t("Collection")}`}
                        value={exists ? choice.collectionId : ""}
                        disabled={disabled}
                        onChange={(e) => {
                          const collectionId = e.currentTarget.value || undefined;
                          update({
                            ...choice,
                            collectionId,
                            enabled: choice.enabled && Boolean(collectionId || builtIn),
                          });
                        }}
                      >
                        <option value="">
                          {builtIn ? t("Default collection") : t("Choose a collection")}
                        </option>
                        {collections.map((c) => (
                          <option key={c.value} value={c.value}>
                            {c.label}
                          </option>
                        ))}
                      </Select>
                    </div>
                    {choice.enabled && hasSource ? (
                      <div className="flex flex-wrap gap-x-4 gap-y-2 ps-5 text-xs text-fg-muted">
                        <label className="flex items-center gap-2">
                          {t("Days before")}
                          <NumberField
                            label={`${holiday.label} · ${t("Days before")}`}
                            min={0}
                            max={MAX_SEASONAL_OFFSET}
                            value={choice.daysBefore ?? 0}
                            disabled={disabled}
                            onChange={(daysBefore) => update({ ...choice, daysBefore })}
                          />
                        </label>
                        <label className="flex items-center gap-2">
                          {t("Days after")}
                          <NumberField
                            label={`${holiday.label} · ${t("Days after")}`}
                            min={0}
                            max={MAX_SEASONAL_OFFSET}
                            value={choice.daysAfter ?? 0}
                            disabled={disabled}
                            onChange={(daysAfter) => update({ ...choice, daysAfter })}
                          />
                        </label>
                      </div>
                    ) : null}
                  </div>
                );
              })}
          </div>
        </details>
      ))}
    </div>
  );
}

function ScheduleEditor({
  when,
  onChange,
}: {
  when: Schedule | null | undefined;
  onChange: (s: Schedule | null) => void;
}) {
  const preset = presetOf(when);
  const [custom, setCustom] = useState(preset === "custom");
  const shown: SchedulePreset = custom ? "custom" : preset;
  const presets: { value: SchedulePreset; label: string }[] = [
    { value: "any", label: t("Any time") },
    { value: "evenings", label: t("Evenings") },
    { value: "weeknights", label: t("Weeknights") },
    { value: "weekends", label: t("Weekends") },
    { value: "weekend-nights", label: t("Weekend nights") },
    { value: "mornings", label: t("Mornings") },
    { value: "holidays", label: t("Holidays…") },
    { value: "custom", label: t("Custom…") },
  ];
  const s = when ?? {};
  const set = (p: Partial<Schedule>) => {
    const next: Schedule = { ...s, ...p };
    for (const k of Object.keys(next) as (keyof Schedule)[]) {
      const v = next[k];
      if (v === undefined || (Array.isArray(v) && v.length === 0 && k !== "holidays"))
        delete next[k];
    }
    onChange(next);
  };
  const days = [t("Sun"), t("Mon"), t("Tue"), t("Wed"), t("Thu"), t("Fri"), t("Sat")];
  const months = monthNames();
  const all = holidays();
  const groups = [...new Set(all.map((h) => h.group))];
  const range = s.dates?.[0];
  return (
    <div className="space-y-2 border-t border-border-subtle pt-3">
      <span className="font-medium text-fg">{t("When")}</span>
      <div className="flex flex-wrap gap-1.5" role="radiogroup" aria-label={t("When")}>
        {presets.map((p) => (
          <button
            key={p.value}
            type="button"
            role="radio"
            aria-checked={shown === p.value}
            onClick={() => {
              setCustom(p.value === "custom");
              if (p.value === "custom") onChange(when ?? {});
              else onChange(presetSchedule(p.value));
            }}
            className={cn(
              "rounded-full border px-2.5 py-0.5 text-xs max-md:min-h-10 max-md:px-3",
              shown === p.value
                ? "border-primary bg-primary text-primary-fg"
                : "border-border text-fg hover:border-primary",
            )}
          >
            {p.label}
          </button>
        ))}
      </div>
      {shown === "holidays" ? (
        <div className="space-y-2">
          {groups.map((g) => (
            <div key={g}>
              <p className="text-[11px] font-semibold uppercase tracking-wider text-fg-subtle">
                {holidayGroupLabel(g)}
              </p>
              <ChipGroup
                ariaLabel={holidayGroupLabel(g)}
                size="sm"
                value={(s.holidays ?? []).filter((h) =>
                  all.some((x) => x.id === h && x.group === g),
                )}
                onChange={(v) =>
                  set({
                    holidays: [
                      ...(s.holidays ?? []).filter(
                        (h) => !all.some((x) => x.id === h && x.group === g),
                      ),
                      ...v,
                    ],
                  })
                }
                options={all
                  .filter((h) => h.group === g)
                  .map((h) => ({ value: h.id, label: h.label }))}
              />
            </div>
          ))}
          <p className="text-xs text-fg-muted">
            {t("Moving dates (Easter, Ramadan, Diwali…) are worked out every year.")}
          </p>
        </div>
      ) : null}
      {shown === "custom" ? (
        <div className="space-y-2">
          <ChipGroup
            ariaLabel={t("Days")}
            size="sm"
            value={s.days ?? []}
            onChange={(v) => set({ days: v })}
            options={days.map((d, i) => ({ value: i, label: d }))}
          />
          <ChipGroup
            ariaLabel={t("Times of day")}
            size="sm"
            value={s.dayparts ?? []}
            onChange={(v) => set({ dayparts: v })}
            options={DAYPARTS.map((d) => ({ value: d, label: daypartLabel(d) }))}
          />
          <p className="text-xs text-fg-muted">
            {t("Late is 10 PM to 5 AM and belongs to the day it started.")}
          </p>
          <ChipGroup
            ariaLabel={t("Months")}
            size="sm"
            value={s.months ?? []}
            onChange={(v) => set({ months: v })}
            options={months.map((m, i) => ({ value: i + 1, label: m }))}
          />
          <div className="flex flex-wrap items-center gap-2">
            <span className="text-fg-muted">{t("Dates")}</span>
            <Input
              aria-label={t("From date")}
              type="date"
              className="h-8 w-full sm:w-40 max-md:h-10"
              value={range ? dateInput(range.from) : ""}
              onChange={(e) =>
                set({
                  dates: e.currentTarget.value
                    ? [
                        {
                          from: e.currentTarget.value,
                          to: range?.to ? dateInput(range.to) : e.currentTarget.value,
                          yearly: range?.yearly,
                        },
                      ].map(yearlyRange)
                    : [],
                })
              }
            />
            <span>–</span>
            <Input
              aria-label={t("To date")}
              type="date"
              className="h-8 w-full sm:w-40 max-md:h-10"
              value={range ? dateInput(range.to) : ""}
              onChange={(e) =>
                set({
                  dates: e.currentTarget.value
                    ? [
                        {
                          from: range?.from ? dateInput(range.from) : e.currentTarget.value,
                          to: e.currentTarget.value,
                          yearly: range?.yearly,
                        },
                      ].map(yearlyRange)
                    : [],
                })
              }
            />
            <label className="inline-flex items-center gap-1.5 text-xs max-md:min-h-10">
              <Switch
                aria-label={t("Repeats every year")}
                checked={Boolean(range?.yearly)}
                disabled={!range}
                onChange={(e) =>
                  range &&
                  set({
                    dates: [
                      yearlyRange({
                        from: dateInput(range.from),
                        to: dateInput(range.to),
                        yearly: e.currentTarget.checked,
                      }),
                    ],
                  })
                }
              />
              {t("Repeats every year")}
            </label>
          </div>
        </div>
      ) : null}
    </div>
  );
}

/** A stored date ("MM-DD" yearly, "YYYY-MM-DD" once) as a date input value. */
function dateInput(v: string): string {
  return /^\d{2}-\d{2}$/.test(v) ? `${new Date().getFullYear()}-${v}` : v;
}
function yearlyRange(r: { from: string; to: string; yearly?: boolean }) {
  return r.yearly
    ? { from: r.from.slice(5), to: r.to.slice(5), yearly: true }
    : { from: r.from, to: r.to };
}

function AudienceSection({
  placement,

  viewers,
  onChange,
  lockAudience,
  previewViewer,
}: {
  placement: RowPlacement;

  viewers: Viewer[];
  onChange: (p: RowPlacement) => void;
  lockAudience?: boolean;
  previewViewer?: number;
}) {
  if (placement.mode === "hide") return null;
  const audience = placement.audience?.mode ?? "everyone";
  const set = (patch: Partial<RowPlacement>) => onChange({ ...placement, ...patch });
  return (
    <Section title={t("Who sees it")}>
      <Line
        label={t("Viewers")}
        hint={
          lockAudience
            ? t("A row you add while editing for one viewer is just for them.")
            : undefined
        }
      >
        <Segmented
          ariaLabel={t("Who sees it")}
          size="sm"
          className="max-md:w-full max-md:[&>button]:flex-1"
          value={audience}
          onChange={(m) =>
            set({
              audience:
                m === "everyone"
                  ? { mode: "everyone" }
                  : {
                      mode: m,
                      viewers: placement.audience?.viewers?.length
                        ? placement.audience.viewers
                        : previewViewer === undefined
                          ? []
                          : [previewViewer],
                    },
            })
          }
          options={[
            { value: "everyone", label: t("Everyone"), disabled: lockAudience },
            { value: "only", label: t("Only…"), disabled: lockAudience },
            { value: "except", label: t("Everyone except…"), disabled: lockAudience },
          ]}
        />
      </Line>
      {audienceNeedsViewer(placement) ? (
        <p role="status" className="text-xs text-fg-muted">
          {t("Choose at least one viewer for this row.")}
        </p>
      ) : null}
      {audience !== "everyone" ? (
        <ChipGroup
          ariaLabel={t("Viewers")}
          size="sm"
          value={placement.audience?.viewers ?? []}
          onChange={(v) => !lockAudience && set({ audience: { mode: audience, viewers: v } })}
          options={viewers.map((v) => ({ value: v.id, label: viewerName(v) }))}
        />
      ) : null}
    </Section>
  );
}

function VisibilitySection({
  placement,

  onChange,
}: {
  placement: RowPlacement;

  onChange: (p: RowPlacement) => void;
}) {
  const [more, setMore] = useState(
    Boolean(
      placement.notAbove || placement.notBelow || placement.daysPerWeek || placement.priority,
    ),
  );
  const set = (p: Partial<RowPlacement>) => onChange({ ...placement, ...p });
  return (
    <Section title={t("When it shows")}>
      {placement.mode !== "hide" ? (
        <ScheduleEditor when={placement.when} onChange={(when) => set({ when })} />
      ) : null}
      {placement.mode === "auto" ? (
        <>
          <button
            type="button"
            aria-expanded={more}
            onClick={() => setMore(!more)}
            className="flex w-full items-center justify-between border-t border-border-subtle pt-3 text-left text-fg-muted max-md:min-h-10"
          >
            {t("More options: never above or below, days a week, priority")}
            {more ? <ChevronDown size={14} /> : <ChevronRight size={14} />}
          </button>
          {more ? (
            <>
              <Line label={t("Never above #")}>
                <NumberField
                  label={t("Never above #")}
                  value={placement.notAbove || undefined}
                  onChange={(n) => set({ notAbove: n })}
                />
              </Line>
              <Line label={t("Never below #")}>
                <NumberField
                  label={t("Never below #")}
                  value={placement.notBelow || undefined}
                  onChange={(n) => set({ notBelow: n })}
                />
              </Line>
              <Line label={t("At most this many days a week")}>
                <NumberField
                  label={t("At most this many days a week")}
                  value={placement.daysPerWeek || undefined}
                  max={6}
                  onChange={(n) => set({ daysPerWeek: n })}
                />
              </Line>
              <Line label={t("Priority")}>
                <Segmented
                  ariaLabel={t("Priority")}
                  size="sm"
                  value={String(placement.priority ?? 0)}
                  onChange={(v) => set({ priority: Number(v) || undefined })}
                  options={[
                    { value: "-1", label: t("Lower") },
                    { value: "0", label: t("Normal") },
                    { value: "1", label: t("Higher") },
                  ]}
                />
              </Line>
            </>
          ) : null}
        </>
      ) : null}
    </Section>
  );
}

function collectionPageSources(libraries: ReturnType<typeof useCollectionLibraries>): PageSource[] {
  const media: RowParam = {
    key: "media",
    label: t("Titles"),
    type: "choice",
    default: "all",
    choices: [{ value: "all", label: t("All") }, ...libraries],
  };
  return [
    {
      kind: "collection-recent",
      title: t("Recent"),
      params: [
        {
          key: "date",
          label: t("Date to use"),
          type: "choice",
          default: "release",
          choices: [
            { value: "release", label: t("Release date") },
            { value: "added", label: t("Date added to Ether") },
          ],
        },
        { key: "days", label: t("Days"), type: "count", default: "30", min: 1, max: 365 },
      ],
    },
    { kind: "collection-popular", title: t("Popular"), params: [] },
    {
      kind: "collection-rated",
      title: t("Top rated"),
      params: [
        {
          key: "rating",
          label: t("Minimum rating out of 10"),
          type: "count",
          default: "7",
          min: 1,
          max: 10,
        },
        { key: "votes", label: t("Minimum votes"), type: "count", min: 1, max: 2147483647 },
      ],
    },
    {
      kind: "collection-genre",
      title: t("Genre"),
      params: [{ key: "genre", label: t("Genre"), type: "text", required: true, max: 80 }],
    },
  ].map((source) => ({
    ...source,
    group: "collections",
    available: true,
    used: 0,
    description: "",
    personal: false,
    look: {},
    params: [...(source.params as RowParam[]), media],
  }));
}

function CollectionPagePreview({ row, ctx }: { row: PageRow; ctx: DrawerContext }) {
  const [result, setResult] = useState<RowPreview>();
  const [error, setError] = useState<unknown>(null);
  const {
    pageKey,
    preview: { viewer, at },
  } = ctx;
  useEffect(() => {
    if (audienceNeedsViewer(row.placement)) return;
    const ctl = new AbortController();
    api
      .previewPageRow(pageKey, { row, viewer, at, count: 1, collectionPage: true }, ctl.signal)
      .then(setResult)
      .catch((e) => {
        if (!isAbort(e)) setError(e);
      });
    return () => ctl.abort();
  }, [pageKey, row, viewer, at]);
  if (error) return <p className="text-sm text-danger">{errorMessage(error)}</p>;
  if (!result) return <Spinner size={18} label={t("Loading the titles")} />;
  const page = result.collectionPage;
  if (!page)
    return <p className="text-sm text-fg-muted">{t("No collections are available to preview.")}</p>;
  return (
    <div className="space-y-4">
      <h4 className="text-base font-semibold">{page.name}</h4>
      {page.rows.map((previewRow) => {
        const source = row.collectionPage?.rows.find((r) => r.id === previewRow.rowId)?.source;
        const days = Number(source?.params?.days || 30);
        return (
          <section key={previewRow.hubId} aria-label={previewRow.title} className="space-y-2">
            <h5 className="text-sm font-semibold">{previewRow.title}</h5>
            {previewRow.items?.length ? (
              <RowGrid row={previewRow} />
            ) : (
              <p className="rounded-lg border border-border-subtle px-3 py-2 text-sm text-fg-muted">
                {source?.kind === "collection-recent"
                  ? tn(
                      days,
                      "No titles in the last {count} day",
                      "No titles in the last {count} days",
                    )
                  : t("No titles match this row.")}
              </p>
            )}
          </section>
        );
      })}
      <p className="text-sm font-medium text-fg">{t("See all")}</p>
    </div>
  );
}

function CollectionOpening({
  row,
  ctx,
  disabled,
  onChange,
}: {
  row: PageRow;
  ctx: DrawerContext;
  disabled: boolean;
  onChange: (row: PageRow) => void;
}) {
  const [previewing, setPreviewing] = useState(false);
  const page = row.collectionPage;
  const rows = page?.rows ?? [];
  const sources = collectionPageSources(useCollectionLibraries());
  const update = (rows: CollectionPageRow[]) => onChange({ ...row, collectionPage: { rows } });
  const makeRow = (
    kind: string,
    params?: Record<string, string>,
    name?: string,
  ): CollectionPageRow => ({ id: newRowId(rows.map((r) => r.id)), name, source: { kind, params } });
  const replace = (next: CollectionPageRow) =>
    update(rows.map((r) => (r.id === next.id ? next : r)));
  const move = (from: number, to: number) => {
    const next = [...rows];
    const entry = next[from];
    const adjacent = next[to];
    if (!entry || !adjacent) return;
    next[from] = adjacent;
    next[to] = entry;
    update(next);
  };
  return (
    <Section title={t("When a collection card opens in Vela")}>
      <Segmented
        ariaLabel={t("When a collection card opens in Vela")}
        size="sm"
        value={page ? "page" : "grid"}
        options={[
          { value: "grid", label: t("Open the full grid"), disabled },
          { value: "page", label: t("Open as a page of rows"), disabled },
        ]}
        onChange={(mode) => {
          if (mode === (page ? "page" : "grid")) return;
          setPreviewing(false);
          if (mode === "grid") onChange({ ...row, collectionPage: undefined });
          else update([makeRow("collection-recent"), makeRow("collection-popular")]);
        }}
      />
      {page ? (
        <>
          <div className="flex flex-wrap items-center justify-between gap-2">
            <h4 className="text-sm font-semibold">
              {previewing ? t("Page preview") : t("Rows on the collection page")}
            </h4>
            <Button variant="outline" size="sm" onClick={() => setPreviewing(!previewing)}>
              {previewing ? t("Edit page rows") : t("Preview collection page")}
            </Button>
          </div>
          {previewing ? (
            <CollectionPagePreview row={row} ctx={ctx} />
          ) : (
            <>
              {rows.map((entry, i) => {
                const source = sources.find((s) => s.kind === entry.source.kind);
                if (!source) return null;
                return (
                  <fieldset
                    key={entry.id}
                    className="min-w-0 space-y-2 rounded-lg border border-border p-3"
                  >
                    <div className="flex flex-wrap items-center justify-between gap-2">
                      <ToolbarPicker
                        ariaLabel={t("Row source")}
                        value={entry.source.kind}
                        options={sources.map((s) => ({ value: s.kind, label: s.title }))}
                        disabled={disabled}
                        onChange={(kind) => {
                          if (kind !== entry.source.kind)
                            replace({
                              ...entry,
                              source: {
                                kind,
                                params: kind === "collection-rated" ? { votes: "100" } : undefined,
                              },
                            });
                        }}
                      />
                      <div className="flex items-center gap-1">
                        <Button
                          variant="ghost"
                          size="sm"
                          aria-label={t("Move up")}
                          disabled={disabled || i === 0}
                          onClick={() => move(i, i - 1)}
                        >
                          <ArrowUp size={14} />
                        </Button>
                        <Button
                          variant="ghost"
                          size="sm"
                          aria-label={t("Move down")}
                          disabled={disabled || i === rows.length - 1}
                          onClick={() => move(i, i + 1)}
                        >
                          <ArrowDown size={14} />
                        </Button>
                        <Button
                          variant="ghost"
                          size="sm"
                          aria-label={t("Remove row")}
                          disabled={disabled || rows.length === 1}
                          onClick={() => update(rows.filter((r) => r.id !== entry.id))}
                        >
                          <X size={14} />
                        </Button>
                      </div>
                    </div>
                    {source.params?.map((param) => (
                      <ParamControl
                        key={param.key}
                        param={param}
                        source={source}
                        library={null}
                        value={entry.source.params?.[param.key] ?? ""}
                        disabled={disabled}
                        onChange={(value) => {
                          const params = { ...entry.source.params, [param.key]: value };
                          if (!value) delete params[param.key];
                          replace({ ...entry, source: { ...entry.source, params } });
                        }}
                      />
                    ))}
                  </fieldset>
                );
              })}
              <Button
                variant="outline"
                size="sm"
                disabled={disabled || rows.length >= 50}
                onClick={() => update([...rows, makeRow("collection-recent")])}
              >
                <Plus size={14} /> {t("Add page row")}
              </Button>
              <p className="text-xs text-fg-muted">
                {t("See all opens the full collection grid.")}
              </p>
            </>
          )}
        </>
      ) : null}
    </Section>
  );
}

// ---------------------------------------------------------------- content tab

/** How many titles the Content tab asks for (the preview's cap). */
const CONTENT_LIMIT = 40;

function ContentTab({
  ctx,
  row,
  source,
}: {
  ctx: DrawerContext;
  row: PageRow;
  source?: PageSource;
}) {
  const [result, setResult] = useState<{ rows: PreviewRow[]; total: number } | null>(null);
  const [error, setError] = useState<unknown>(null);
  const key = JSON.stringify({ row, p: ctx.preview });
  useEffect(() => {
    const ctl = new AbortController();
    setError(null);
    setResult(null);
    api
      .previewPageRow(ctx.pageKey, { row, ...ctx.preview, count: CONTENT_LIMIT }, ctl.signal)
      .then((r) => setResult({ rows: r.rows ?? [], total: r.total }))
      .catch((e) => {
        if (!isAbort(e)) setError(e);
      });
    return () => ctl.abort();
    // The key captures the row and the preview context.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [key, ctx.pageKey]);
  if (error) return <p className="text-sm text-danger">{errorMessage(error)}</p>;
  if (!result) {
    return (
      <div className="grid min-h-48 place-items-center">
        <Spinner size={18} label={t("Loading the titles")} />
      </div>
    );
  }
  const singleLibrary =
    ctx.library?.name ??
    (!row.scope.perLibrary && row.scope.libraries?.length === 1
      ? ctx.libraries.find((library) => library.id === row.scope.libraries?.[0])?.name
      : undefined);
  const rows = result.rows.map((entry) => ({
    ...checkLivePreview(entry, ctx.previewRating),
    title:
      fillLibrary(
        entry.title,
        ctx.libraries.find((library) => library.id === entry.library)?.name ?? singleLibrary,
      ) ||
      source?.title ||
      t("Row"),
  }));
  const filteredCount = result.rows.reduce(
    (count, row, i) => count + (row.items?.length ?? 0) - (rows[i]?.items?.length ?? 0),
    0,
  );
  const total = Math.max(0, result.total - filteredCount);
  const personalPlaceholder =
    !ctx.preview.viewer &&
    rows.length > 0 &&
    rows.every((entry) => entry.emptyReason === "personal");
  if (personalPlaceholder) {
    return <p className="text-sm text-fg-muted">{previewCountReason(rows[0]!)}</p>;
  }
  const adaptsToViewer =
    !ctx.preview.viewer &&
    rows.some((entry) => !entry.ghost && (entry.personal || entry.kind === "genre-showcase"));
  const fanOut = rows.length > 1;
  const capped = rows.some((r) => (r.items?.length ?? 0) >= CONTENT_LIMIT);
  const shown = rows.reduce((n, r) => n + (r.items?.length ?? 0), 0);
  return (
    <div className="space-y-5">
      {adaptsToViewer ? (
        <p className="text-sm text-fg-muted">
          {t("This row changes based on what each viewer watches.")}
        </p>
      ) : null}
      <p className="text-sm text-fg-muted">
        {total > 0 && source?.kind === "collection-cards"
          ? tn(total, "{count} collection", "{count} collections")
          : total === 0
            ? t("Nothing for this viewer right now.")
            : fanOut
              ? capped
                ? tn(
                    total,
                    "{count} title across {rows} rows · showing the first {limit} of each",
                    "{count} titles across {rows} rows · showing the first {limit} of each",
                    { rows: rows.length, limit: CONTENT_LIMIT },
                  )
                : tn(
                    total,
                    "{count} title across {rows} rows",
                    "{count} titles across {rows} rows",
                    { rows: rows.length },
                  )
              : capped
                ? tn(
                    total,
                    "{count} title · showing the first {shown}",
                    "{count} titles · showing the first {shown}",
                    { shown },
                  )
                : tn(total, "{count} title", "{count} titles")}
      </p>
      {rows.map((r) => (
        <section key={r.hubId} className="space-y-2.5" aria-label={r.title}>
          {fanOut ? (
            <h4 className="z-10 -mx-1 flex items-baseline justify-between gap-2 bg-bg/95 px-1 py-1.5 text-sm font-semibold text-fg backdrop-blur md:sticky md:-top-5 [@media(max-height:32rem)]:static">
              <span className="truncate">{r.title}</span>
              <span className="shrink-0 text-xs font-normal text-fg-muted">
                {tn(r.items?.length ?? 0, "{count} title", "{count} titles")}
              </span>
            </h4>
          ) : null}
          {(previewCountReason(r) ?? previewHiddenReason(r)) ? (
            <p className="break-words text-sm text-fg-muted">
              {previewCountReason(r) ?? previewHiddenReason(r)}
            </p>
          ) : null}
          {!r.ghost ? (
            <RowGrid
              row={r}
              showRating={source?.kind !== "collection-cards"}
              style={row.look.style}
              card={row.look.card}
              numbered={row.look.numbered ?? undefined}
              pluginName={source?.plugin}
            />
          ) : null}
        </section>
      ))}
    </div>
  );
}

// ---------------------------------------------------------------- the drawer

export function RowDrawer({
  state,
  row,
  source,
  isNew,

  ctx,
  onClose,
  onSave,
  onPick,
  onExitComplete,
  scopePrompt,
  onChange,
  onAdd,
  movingExisting,
  onCollectionCreated,
  onAddCopy,
  onRemove,
  removeLabel,
  onSplit,
  splitCount,
  onChangeSource,
  onTab,
}: {
  state: DrawerState | null;
  /** The row being set up or edited (Everyone's, or the viewer's effective row). */
  row: PageRow | null;
  source: PageSource | undefined;
  isNew: boolean;

  ctx: DrawerContext;
  onClose: () => void;
  onSave: () => void;
  onPick: (s: PageSource, params: Record<string, string>) => void;
  onExitComplete?: () => void;
  scopePrompt?: ReactNode;
  onChange: (r: PageRow) => void;
  onAdd: () => void;
  movingExisting?: boolean;
  onCollectionCreated: () => void;
  onAddCopy?: () => void;
  onRemove?: () => void;
  removeLabel?: string;
  onSplit?: () => void;
  splitCount?: number;
  onChangeSource: () => void;
  onTab: (tab: "settings" | "content") => void;
}) {
  const adding = state?.kind === "add" && isNew;
  const location = useLocation();
  const picking = adding && (state.picking || !row);
  const replacing = adding && state.replacing;
  const viewerOnly = Boolean(ctx.editingFor) && !isNew;
  const experience: Experience =
    ctx.library?.experience ??
    ctx.libraries.find((l) => l.id === row?.scope.libraries?.[0])?.experience ??
    "watch";
  const fanOut = row?.scope.perLibrary
    ? rowScopeLibraries(row.scope, ctx.libraries, source).slice(0, MAX_ROWS_PER_LIBRARY_ROW)
    : [];
  const previewLibrary =
    state?.kind === "edit"
      ? ctx.rowPreviews?.find((preview) => preview.hubId === state.hubId)?.library
      : undefined;
  const singleLibrary =
    ctx.library?.name ??
    (!row?.scope.perLibrary && row?.scope.libraries?.length === 1
      ? ctx.libraries.find((library) => library.id === row.scope.libraries?.[0])?.name
      : undefined);
  const titleLibrary =
    fanOut.find((library) => library.id === previewLibrary)?.name ??
    (fanOut.length === 1 ? fanOut[0]?.name : undefined) ??
    singleLibrary;
  const refParam = source?.params?.find((p) => p.type === "ref" && p.required);
  const refLabel =
    refParam && row?.source.params?.[refParam.key]
      ? source?.refs?.find((r) => r.value === row.source.params?.[refParam.key])?.label
      : undefined;
  const shelfCollection = source?.collectionIds?.[row?.source.params?.shelf ?? ""];
  const builtIn = row?.source.collectionId ?? source?.collectionId ?? shelfCollection;
  const sourceTitle =
    (builtIn
      ? (source?.collectionNames?.[builtIn] ??
        (source?.collectionId === builtIn ? source?.collectionName : undefined))
      : undefined) ??
    refLabel ??
    source?.title ??
    row?.source.kind ??
    "";
  const collectionId =
    builtIn ??
    (source?.kind === "collection" && refParam ? row?.source.params?.[refParam.key] : undefined);
  const usage = useCollectionUsage(state ? collectionId : undefined);
  const page = ctx.library?.name ?? ctx.pageName;
  const [copying, setCopying] = useState(false);
  const copyLock = useRef(false);
  const copyCollection = async () => {
    if (!collectionId || !row || viewerOnly || copyLock.current) return;
    copyLock.current = true;
    setCopying(true);
    try {
      const spec = await api.collection(collectionId);
      const copy = await api.createCollection({
        ...spec,
        id: undefined,
        name: t("{collection} ({page} only)", { collection: spec.name, page }),
        builtIn: undefined,
        ownerUserId: undefined,
        templateId: undefined,
        browseInApps: false,
      });
      if (!copy.id) return;
      onChange({ ...row, source: { kind: "collection", params: { collection: copy.id } } });
      onCollectionCreated();
    } catch (error) {
      toast.error(errorMessage(error));
    } finally {
      copyLock.current = false;
      setCopying(false);
    }
  };
  const surface = source?.kind === "surface" || source?.kind.startsWith("surface:");
  const resetBuiltIn = async () => {
    if (!builtIn) return;
    try {
      await api.resetEtherCollection(builtIn);
      toast.success(t("Ether’s default restored"));
    } catch (error) {
      toast.error(errorMessage(error));
    }
  };
  const editCollection = (() => {
    if (!collectionId || !row) return null;
    const back = new URLSearchParams(location.search);
    back.delete("add");
    back.set("page", ctx.pageKey);
    if (ctx.editingFor) back.set("editing", String(ctx.editingFor.id));
    else back.delete("editing");
    back.set("row", row.id);
    back.set("usedPageName", ctx.pageName);
    if (!ctx.savedRowIds?.has(row.id)) back.set("draftRow", "1");
    return editCollectionHref(collectionId, `/recommendations?${back}`);
  })();
  const pinnedAt =
    row?.placement.mode === "pinned" ? (ctx.visiblePosition ?? row.placement.position) : undefined;
  const missing = builtIn
    ? []
    : (source?.params ?? []).filter((p) => p.required && !row?.source.params?.[p.key]);
  const title = replacing
    ? t("Change what this row shows")
    : adding
      ? source && !picking
        ? pinnedAt
          ? t("New row at #{at} · {source}", { at: pinnedAt, source: sourceTitle })
          : t("New row · {source}", { source: sourceTitle })
        : t("Add a row")
      : row?.name
        ? fillLibrary(row.name, titleLibrary) || sourceTitle
        : row?.source.kind === "continue"
          ? t("Continue Watching")
          : sourceTitle;
  const addLabel = replacing
    ? t("Replace")
    : movingExisting
      ? t("Move the existing row here")
      : t("Add to {page}", { page: ctx.pageName });
  const needsCollection = row != null && !hasCollectionCardSelection(row);
  const incompleteAudience = audienceNeedsViewer(row?.placement);
  const addNote = incompleteAudience
    ? t("Choose at least one viewer for this row.")
    : needsCollection
      ? t("Add a collection")
      : missing.length
        ? t("Choose {param} first", { param: missing[0]!.label.toLowerCase() })
        : row?.scope.perLibrary && fanOut.length === 0
          ? t("No library here has what it needs")
          : undefined;
  const facetLibrary =
    ctx.library?.id ?? row?.scope.libraries?.[0] ?? source?.libraries?.[0] ?? null;
  const libraryTitle = ctx.library === null && source?.split;
  const supportsLibraryTag = Boolean(row?.scope.perLibrary || singleLibrary);
  const hasLibraryTag = (row?.name ?? "").includes("{library}");
  const insertLibraryTag = () => {
    if (!row) return;
    const tag = "{library}";
    const current = (row.name ?? "").trim();
    const base = (current || sourceTitle).slice(0, 80 - tag.length - 1).trimEnd();
    onChange({ ...row, name: base ? `${base} ${tag}` : tag });
  };
  const tab = (state && !picking ? state.tab : undefined) ?? "settings";
  const addSummary =
    row && source && fanOut.length > 1
      ? tn(fanOut.length, "Adds {count} row at #{at}", "Adds {count} rows at #{at}: {names}", {
          at: adding ? (pinnedAt ?? state.at) : 0,
          names: fanOut
            .map((library) => fillLibrary(row.name || `${sourceTitle} {library}`, library.name))
            .join(", "),
        })
      : t("Pick what fills the row");
  const setParams = (k: string, v: string) => {
    if (!row) return;
    const params = { ...(row.source.params ?? {}), [k]: v };
    if (!v) delete params[k];
    onChange({ ...row, source: { ...row.source, params } });
  };
  // A collection stays switchable (its picker shows the chosen one); other
  // picked refs (a shelf, a plugin row) are the source itself.
  const visibleParams = (source?.params ?? []).filter(
    (p) =>
      source?.kind === "collection" ||
      !(p.type === "ref" && p.required && source?.refs?.length && row?.source.params?.[p.key]),
  );
  const scopeHintId = useId();
  const copyHintId = useId();
  const chosenTheme = ctx.preview.viewer
    ? ctx.rowPreviews?.find((entry) => entry.kind !== "picked-by-ether")
    : undefined;
  const bodyStart = useRef<HTMLDivElement>(null);
  useLayoutEffect(() => {
    const body = bodyStart.current?.closest<HTMLElement>(".row-drawer-scroll");
    if (body) body.scrollTop = 0;
  }, [state?.kind, picking, row?.id, tab]);
  const removeActionLabel =
    removeLabel ??
    (ctx.editingFor
      ? row?.placement.mode === "hide"
        ? t("Show again")
        : t("Hide for {viewer}", { viewer: viewerName(ctx.editingFor) })
      : t("Remove from {page}", { page: ctx.pageName }));
  const splitActionLabel = t("Split into {count} rows", {
    count: formatNumber(splitCount ?? fanOut.length),
  });
  const splitAction =
    !adding && !viewerOnly && row?.scope.perLibrary && fanOut.length > 1 ? onSplit : undefined;
  const footerActions: ContextMenuEntry[] = [];
  if (onRemove) {
    footerActions.push({
      key: "remove",
      label: removeActionLabel,
      danger: true,
      onSelect: onRemove,
    });
  }
  if (splitAction) {
    footerActions.push({ key: "split", label: splitActionLabel, onSelect: splitAction });
  }
  return (
    <Drawer
      onExitComplete={onExitComplete}
      bodyClassName="row-drawer-scroll overflow-y-auto px-4 py-5 sm:px-6"
      open={state !== null}
      onClose={onClose}
      title={title}

      size="md"
      footer={
        scopePrompt ??
        (adding ? (
          <div className="flex w-full flex-wrap items-center justify-between gap-2">
            <span className="text-sm text-fg-muted">
              {row && source
                ? (addNote ??
                  (replacing
                    ? sourceTitle
                    : fanOut.length > 1
                      ? addSummary
                      : t("Adds one row at #{at}", { at: pinnedAt ?? state.at })))
                : addSummary}
            </span>
            <div className="flex flex-wrap gap-2">
              <Button variant="ghost" onClick={onClose}>
                {t("Cancel")}
              </Button>
              {onAddCopy && !picking ? (
                <Button variant="outline" onClick={onAddCopy}>
                  {t("Add another copy")}
                </Button>
              ) : null}
              <Button
                disabled={
                  !row || picking || needsCollection || incompleteAudience || missing.length > 0
                }
                onClick={onAdd}
              >
                {addLabel}
              </Button>
            </div>
          </div>
        ) : (
          <div className="flex w-full items-center justify-between gap-2 sm:flex-wrap">
            <div className="flex items-center gap-2 sm:flex-wrap">
              {onRemove ? (
                <Button
                  variant="ghost"
                  className="hidden text-destructive sm:inline-flex"
                  onClick={onRemove}
                >
                  {removeActionLabel}
                </Button>
              ) : null}
              {splitAction ? (
                <Button
                  variant="outline"
                  size="sm"
                  className="hidden sm:inline-flex"
                  onClick={splitAction}
                >
                  {splitActionLabel}
                </Button>
              ) : null}
              {footerActions.length ? (
                <ActionMenu
                  variant="outline"
                  className="size-8 sm:hidden"
                  items={footerActions}
                  scrollable
                />
              ) : null}
            </div>
            {row ? (
              <div className="flex gap-2">
                <Button variant="ghost" onClick={onClose}>
                  {t("Cancel")}
                </Button>
                <Button disabled={incompleteAudience} onClick={onSave}>
                  {t("Save")}
                </Button>
              </div>
            ) : (
              <Button variant="outline" onClick={onClose}>
                {t("Close")}
              </Button>
            )}
          </div>
        ))
      }
    >
      <div ref={bodyStart} hidden />
      {picking ? (
        <SourcePicker
          sources={
            ctx.seasonalRowId && ctx.seasonalRowId !== row?.id
              ? (ctx.sources?.filter((s) => s.kind !== SEASONAL) ?? null)
              : ctx.sources
          }
          collections={ctx.collections}
          specs={ctx.collectionSpecs}
          position={state.at}
          error={ctx.sourcesError}
          onPick={onPick}
          rows={ctx.rows}
          rowPositions={ctx.rowPositions}
          jumpToRow={ctx.jumpToRow}
          collectionReturn={ctx.collectionReturn}
          pageKey={ctx.pageKey}
          editingFor={ctx.editingFor}
          libraries={ctx.library ? [ctx.library] : ctx.libraries}
        />
      ) : row ? (
        <>
          <SubtabNav
            ariaLabel={t("Row")}
            active={tab}
            onSelect={(k) => onTab(k as "settings" | "content")}
            tabs={[
              { key: "settings", label: t("Settings") },
              { key: "content", label: t("Content") },
            ]}
          />
          {tab === "content" ? (
            incompleteAudience ? (
              <p className="text-sm text-fg-muted">
                {t("Choose at least one viewer for this row.")}
              </p>
            ) : (
              <div className="space-y-5">
                {source && source.kind !== "collection-cards" ? (
                  <Section title={t("Title filters")}>
                    <Line
                      label={hideWatchedLabel(experience)}
                      hint={t(
                        "Leave out titles the viewer has finished from this row. Every app honours it.",
                      )}
                    >
                      <Switch
                        aria-label={hideWatchedLabel(experience)}
                        checked={Boolean(row.look.hideWatched)}
                        onChange={(event) =>
                          onChange({
                            ...row,
                            look: {
                              ...row.look,
                              hideWatched: event.currentTarget.checked || undefined,
                            },
                          })
                        }
                      />
                    </Line>
                    <Line
                      label={t("Titles other rows show")}
                      hint={t("Titles can appear in more than one row.")}
                    >
                      <Segmented
                        ariaLabel={t("Titles other rows show")}
                        size="sm"
                        value={row.look.skipRepeats ? "skip" : "keep"}
                        onChange={(value) =>
                          onChange({
                            ...row,
                            look: { ...row.look, skipRepeats: value === "skip" || undefined },
                          })
                        }
                        options={[
                          { value: "keep", label: t("Allow repeats") },
                          { value: "skip", label: t("Skip them") },
                        ]}
                      />
                    </Line>
                  </Section>
                ) : null}
                {ctx.rowPreviews?.some((entry) =>
                  entry.skippedTitles?.some((item) => item.reason === "earlier_row"),
                ) ? (
                  <div className="space-y-1 rounded-lg bg-bg-subtle p-3 text-xs text-fg-muted">
                    {ctx.rowPreviews.flatMap((entry) =>
                      (entry.skippedTitles ?? [])
                        .filter((item) => item.reason === "earlier_row")
                        .map((item) => {
                          const position = item.earlierRowHubId
                            ? ctx.previewPositions?.get(item.earlierRowHubId)
                            : undefined;
                          return (
                            <p key={`${entry.hubId}:${item.ratingKey}`}>
                              {item.earlierRowTitle
                                ? t("{title} skipped, already in {row}", {
                                    title: item.title,
                                    row: item.earlierRowTitle,
                                  })
                                : position
                                  ? t("{title} skipped, already in row #{position}", {
                                      title: item.title,
                                      position,
                                    })
                                  : t("{title} skipped, already in an earlier row", {
                                      title: item.title,
                                    })}
                            </p>
                          );
                        }),
                    )}
                    <button
                      type="button"
                      className="font-medium text-primary underline max-md:inline-flex max-md:min-h-10 max-md:items-center"
                      onClick={() => {
                        onChange({ ...row, look: { ...row.look, skipRepeats: undefined } });
                      }}
                    >
                      {t("Allow repeats")}
                    </button>
                  </div>
                ) : null}
                {row.source.kind === "picked-by-ether" ? (
                  <div className="space-y-2 text-sm text-fg-muted">
                    <p>
                      {t(
                        "Ether uses each viewer’s watch history and taste, plus what’s popular or new.",
                      )}
                    </p>
                    {chosenTheme ? (
                      <p className="font-medium text-fg">{chosenTheme.title}</p>
                    ) : ctx.preview.viewer ? (
                      <p>{t("Ether hasn’t picked a row for this viewer yet.")}</p>
                    ) : null}
                  </div>
                ) : (
                  <ContentTab
                    key={`${ctx.pageKey}:${ctx.preview.viewer}:${row.id}`}
                    ctx={ctx}
                    row={row}
                    source={source}
                  />
                )}
              </div>
            )
          ) : (
            <div className="space-y-5">
              <AudienceSection
                placement={row.placement}
                viewers={ctx.viewers}
                lockAudience={Boolean(ctx.editingFor) && isNew}
                previewViewer={ctx.preview.viewer}
                onChange={(placement) => onChange({ ...row, placement })}
              />
              <Section title={t("What fills it")}>
                <Line
                  label={
                    <span className="inline-flex items-center gap-2">
                      {sourceTitle}
                      {source?.plugin ? (
                        <Badge variant="outline" className="gap-1 font-normal">
                          <Puzzle size={11} /> {source.plugin}
                        </Badge>
                      ) : null}
                    </span>
                  }
                  hint={source?.kind === SEASONAL ? undefined : source?.description}
                >
                  <span className="flex items-center gap-2">
                    {source ? <KindChip collection={source.kind === "collection"} /> : null}
                    {viewerOnly ? null : (
                      <Button
                        variant="ghost"
                        size="sm"
                        className="h-7 px-2 text-xs"
                        onClick={onChangeSource}
                      >
                        {t("Change")}
                      </Button>
                    )}
                  </span>
                </Line>
                {source?.kind === SEASONAL ? (
                  <SeasonalHolidays
                    row={row}
                    ctx={ctx}
                    disabled={Boolean(viewerOnly)}
                    onChange={onChange}
                  />
                ) : null}
                {editCollection ? (
                  <div className="space-y-2 text-xs text-fg-muted">
                    <div className="space-y-1">
                      <div className="flex flex-wrap items-center gap-2">
                        <Link
                          to={editCollection}
                          aria-describedby={scopeHintId}
                          className="inline-flex items-center gap-1 font-medium text-primary hover:underline max-md:min-h-10"
                        >
                          <Pencil size={11} /> {t("Edit collection")}
                        </Link>
                        {builtIn && !viewerOnly ? (
                          <Button
                            variant="ghost"
                            size="sm"
                            aria-describedby={scopeHintId}
                            onClick={() => void resetBuiltIn()}
                          >
                            {t("Reset to Ether’s default")}
                          </Button>
                        ) : null}
                      </div>
                      <p id={scopeHintId}>
                        {usage.data?.length
                          ? t("The collection everywhere it’s used ({pages})", {
                              pages: [
                                ...new Set(
                                  usage.data.map((entry) => entry.pageName.split(" › ")[0]),
                                ),
                              ].join(", "),
                            })
                          : t("Changes the collection on every page")}
                      </p>
                    </div>
                    {!viewerOnly && !isNew ? (
                      <div className="space-y-1">
                        <Button
                          variant="outline"
                          size="sm"
                          disabled={copying}
                          aria-describedby={copyHintId}
                          onClick={() => void copyCollection()}
                        >
                          {t("Make a {page}-only copy", { page })}
                        </Button>
                        <p id={copyHintId}>{t("This row on {page} only", { page })}</p>
                      </div>
                    ) : null}
                  </div>
                ) : null}
                {surface ? (
                  <p className="text-xs text-fg-muted">
                    {t("Drawn by {plugin} in Vela", {
                      plugin: source?.plugin ?? refLabel?.split(" · ")[0] ?? t("a plugin"),
                    })}{" "}
                    {t("This row has no title list.")}
                  </p>
                ) : null}
                {builtIn && !viewerOnly && !editCollection ? (
                  <Button variant="ghost" size="sm" onClick={() => void resetBuiltIn()}>
                    {t("Reset to Ether’s default")}
                  </Button>
                ) : null}
                {source
                  ? visibleParams
                      .filter(
                        (p) =>
                          !p.more &&
                          (!builtIn ||
                            (p.key === "window" &&
                              (source.kind === "newly-available-movies" ||
                                source.kind === "newly-available-episodes"))) &&
                          (p.type !== "collectionList" || !row.source.params?.match?.trim()),
                      )
                      .map((p) => (
                        <ParamControl
                          key={p.key}
                          param={p}
                          source={source}
                          value={row.source.params?.[p.key] ?? ""}
                          library={facetLibrary}
                          disabled={viewerOnly}
                          onChange={(v) => setParams(p.key, v)}
                        />
                      ))
                  : null}
                {source?.kind === "collection" && !viewerOnly ? (
                  <Link
                    to={newCollectionLink(ctx.pageKey, ctx.editingFor)}
                    className="inline-flex items-center gap-1 text-xs font-medium text-primary hover:underline max-md:min-h-10"
                  >
                    <Plus size={12} /> {t("New collection…")}
                  </Link>
                ) : null}
                {source?.kind === "collection-cards" && row.source.params?.match?.trim() ? (
                  <p className="text-xs text-fg-muted">
                    {t("Collections with matching names appear in alphabetical order.")}
                  </p>
                ) : null}
                {source && visibleParams.some((p) => p.more) ? (
                  <details className="border-t border-border-subtle pt-3">
                    <summary className="cursor-pointer text-fg-muted max-md:flex max-md:min-h-10 max-md:items-center">
                      {t("More options")}
                    </summary>
                    <div className="mt-3 space-y-3">
                      {visibleParams
                        .filter((p) => p.more)
                        .map((p) => (
                          <ParamControl
                            key={p.key}
                            param={p}
                            source={source}
                            value={row.source.params?.[p.key] ?? ""}
                            library={facetLibrary}
                            disabled={viewerOnly}
                            onChange={(v) => setParams(p.key, v)}
                          />
                        ))}
                    </div>
                  </details>
                ) : null}
                <Line
                  label={t("Name for this row")}
                  hint={
                    <span className="inline-flex flex-wrap items-center gap-x-2 gap-y-1">
                      <span>
                        {row.scope.perLibrary
                          ? t("Type {tag} to include each library’s name in its row title.", {
                              tag: "{library}",
                            })
                          : singleLibrary
                            ? t(
                                "Leave it empty to use the source's name, or type {tag} for {library}.",
                                { tag: "{library}", library: singleLibrary },
                              )
                            : libraryTitle
                              ? t("A combined row leaves the library name out of the title.")
                              : t("Leave it empty to use the source's name.")}
                      </span>
                      {supportsLibraryTag && !viewerOnly && !hasLibraryTag ? (
                        <button
                          type="button"
                          className="font-medium text-primary hover:underline max-md:inline-flex max-md:min-h-8 max-md:items-center"
                          onClick={insertLibraryTag}
                        >
                          {t("Insert {tag}", { tag: "{library}" })}
                        </button>
                      ) : null}
                    </span>
                  }
                >
                  <Input
                    aria-label={t("Name for this row")}
                    className="h-8 w-full sm:w-56 max-md:h-10"
                    maxLength={80}
                    disabled={viewerOnly}
                    placeholder={
                      row.scope.perLibrary && libraryTitle
                        ? `${sourceTitle} {library}`
                        : sourceTitle
                    }
                    value={row.name ?? ""}
                    onChange={(e) => onChange({ ...row, name: e.currentTarget.value || undefined })}
                  />
                </Line>
              </Section>
              {ctx.library === null &&
              source &&
              source.kind !== "collection-cards" &&
              source.kind !== "picked-by-ether" ? (
                <LibrariesSection
                  row={row}
                  source={source}
                  libraries={ctx.libraries}
                  onChange={onChange}
                  disabled={viewerOnly}
                />
              ) : null}
              {source?.kind === "collection-cards" ? (
                <CollectionOpening
                  key={row.id}
                  row={row}
                  ctx={ctx}
                  disabled={Boolean(viewerOnly)}
                  onChange={onChange}
                />
              ) : null}
              {source ? (
                <LookSection
                  look={row.look}
                  source={source}
                  experience={experience}
                  onChange={(look) => onChange({ ...row, look })}
                />
              ) : null}
              <VisibilitySection
                key={`visibility-${row.id}`}
                placement={row.placement}
                onChange={(placement) => onChange({ ...row, placement })}
              />
            </div>
          )}
        </>
      ) : (
        <p className="text-sm text-fg-muted">{t("This row is no longer on the page.")}</p>
      )}
    </Drawer>
  );
}
