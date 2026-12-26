import { ConsoleAvatar } from "./ConsoleImage";
import {
  Badge,
  Button,
  Input,
  type MultiSelectOption,
  SearchSelect,
  cn,
} from "@braedonsaunders/appkit-ui";
import {
  ArrowUpRight,
  Check,
  ChevronDown,
  ChevronRight,
  LoaderCircle,
  Plus,
  Search,
  X,
} from "lucide-react";
import { useEffect, useId, useMemo, useRef, useState } from "react";
import { localized, t, tn } from "../i18n";
import { api, apiFetch, errorMessage, isAbort } from "../lib/api";
import type {
  FacetName,
  FacetValue,
  LookupKind,
  LookupResult,
  TitleCard,
  Viewer,
} from "../lib/contract";
import { canonicalRating, NOT_RATED, RATING_LEVELS, ratingExamples } from "../lib/contentRatings";
import { useDebouncedValue } from "../lib/hooks";
import type { PickedTitle } from "../lib/rules";
import { useTitle } from "../lib/titles";
import { Artwork } from "./Artwork";
import { titleSubtitle } from "./Poster";
import { useLocale } from "../i18n/react";
import { createPortal } from "react-dom";
import { useAnchoredPanel } from "./AnchoredPanel";

// ---- Facets ---------------------------------------------------------------------

const facetCache = new Map<string, Promise<FacetValue[]>>();

function loadFacet(
  type: string,
  facet: FacetName,
  libraryId?: number,
  field?: string,
): Promise<FacetValue[]> {
  const key = `${type}:${facet}:${libraryId ?? ""}:${field ?? ""}`;
  let p = facetCache.get(key);
  if (!p) {
    p = libraryId
      ? apiFetch<{ values: { value: string; count: number }[] }>(
          `/libraries/${libraryId}/facets/${encodeURIComponent(field ?? facet)}`,
        ).then((r) =>
          r.values.map((v) => ({ id: v.value, key: v.value, title: v.value, count: v.count })),
        )
      : api.facets(type, facet);
    facetCache.set(key, p);
    p.catch(() => facetCache.delete(key));
  }
  return p;
}

function useFacet(type: string, facet: FacetName, libraryId?: number, field?: string) {
  const [values, setValues] = useState<FacetValue[] | null>(null);
  const [error, setError] = useState<unknown>(null);
  useEffect(() => {
    let live = true;
    setValues(null);
    setError(null);
    loadFacet(type, facet, libraryId, field)
      .then((v) => {
        if (live) setValues(v);
      })
      .catch((e) => {
        if (live) setError(e);
      });
    return () => {
      live = false;
    };
  }, [type, facet, libraryId, field]);
  return { values, error };
}

function facetOrder<T extends { value: string }>(
  options: T[],
  facet: FacetName,
  kidContext?: boolean,
): T[] {
  if (facet !== "contentRating" && !(kidContext && facet === "genre")) return options;
  const ratings = [...RATING_LEVELS.map((level) => level.value), NOT_RATED];
  const order = (value: string) => {
    const rank =
      facet === "contentRating"
        ? ratings.indexOf(canonicalRating(value))
        : ["family", "animation"].indexOf(value.toLowerCase());
    return rank < 0 ? (facet === "contentRating" ? ratings.length : 2) : rank;
  };
  return options.sort((a, b) => order(a.value) - order(b.value));
}

function FacetMultiSelect({
  options,
  value,
  onChange,
  ariaLabel,
  placeholder,
}: {
  options: MultiSelectOption[];
  value: string[];
  onChange: (value: string[]) => void;
  ariaLabel: string;
  placeholder: string;
}) {
  const [open, setOpen] = useState(false);
  const [query, setQuery] = useState("");
  const trigger = useRef<HTMLButtonElement>(null);
  const panel = useRef<HTMLDivElement>(null);
  const id = useId();
  const style = useAnchoredPanel(trigger, open, 320, 370);
  const selected = options.filter((option) => value.includes(option.value));
  const filtered = options.filter((option) =>
    [option.label, option.description].some((text) =>
      text?.toLocaleLowerCase().includes(query.trim().toLocaleLowerCase()),
    ),
  );
  const allSelected = options.length > 0 && options.every((option) => value.includes(option.value));
  useEffect(() => {
    if (!open) return;
    const outside = (event: PointerEvent) => {
      if (
        !panel.current?.contains(event.target as Node) &&
        !trigger.current?.contains(event.target as Node)
      )
        setOpen(false);
    };
    document.addEventListener("pointerdown", outside);
    return () => document.removeEventListener("pointerdown", outside);
  }, [open]);
  return (
    <>
      <button
        ref={trigger}
        type="button"
        aria-label={ariaLabel}
        aria-haspopup="dialog"
        aria-expanded={open}
        aria-controls={open ? id : undefined}
        className="flex min-h-9 w-full items-center justify-between gap-2 rounded-md border border-border bg-surface px-3 py-1.5 text-start text-sm hover:border-border-strong focus-visible:ring-2 focus-visible:ring-ring"
        onClick={() => {
          setQuery("");
          setOpen(!open);
        }}
      >
        <span className="flex flex-wrap gap-1">
          {selected.length ? (
            selected.slice(0, 4).map((option) => (
              <Badge key={option.value} variant="secondary">
                {option.label}
              </Badge>
            ))
          ) : (
            <span className="text-fg-subtle">{placeholder}</span>
          )}
          {selected.length > 4 ? <Badge variant="outline">+{selected.length - 4}</Badge> : null}
        </span>
        <ChevronDown size={16} className="shrink-0 text-fg-subtle" />
      </button>
      {open &&
        style &&
        createPortal(
          <div
            ref={panel}
            id={id}
            role="dialog"
            aria-label={ariaLabel}
            style={style}
            data-ui-overlay
            className="z-[70] overflow-y-auto rounded-md border border-border bg-elevated p-2 shadow-lg"
            onKeyDown={(event) => {
              if (event.key !== "Escape") return;
              event.stopPropagation();
              setOpen(false);
              trigger.current?.focus();
            }}
            onBlur={(event) => {
              if (
                event.relatedTarget &&
                !event.currentTarget.contains(event.relatedTarget) &&
                event.relatedTarget !== trigger.current
              )
                setOpen(false);
            }}
          >
            <Input
              autoFocus
              value={query}
              aria-label={t("Search…")}
              placeholder={t("Search…")}
              onChange={(event) => setQuery(event.currentTarget.value)}
            />
            <div className="flex items-center justify-between">
              <Button
                type="button"
                size="sm"
                variant="ghost"
                disabled={!options.length}
                onClick={() => onChange(allSelected ? [] : options.map((option) => option.value))}
              >
                {allSelected ? t("Clear") : t("Select all")}
              </Button>
              {value.length > 0 && !allSelected && (
                <Button type="button" size="sm" variant="ghost" onClick={() => onChange([])}>
                  {t("Clear")}
                </Button>
              )}
            </div>
            {filtered.length ? (
              filtered.map((option) => (
                <label
                  key={option.value}
                  className="flex cursor-pointer items-start gap-2 rounded p-2 text-sm hover:bg-surface-hover"
                >
                  <input
                    type="checkbox"
                    className="mt-1 accent-primary"
                    checked={value.includes(option.value)}
                    onChange={(event) =>
                      onChange(
                        event.currentTarget.checked
                          ? [...value, option.value]
                          : value.filter((item) => item !== option.value),
                      )
                    }
                  />
                  <span>
                    {option.label}
                    {option.description && (
                      <span className="block text-xs text-fg-muted">{option.description}</span>
                    )}
                  </span>
                </label>
              ))
            ) : (
              <p className="p-3 text-center text-sm text-fg-muted">{t("No matches")}</p>
            )}
          </div>,
          document.body,
        )}
    </>
  );
}

/** Multi-value picker over a catalogue facet (genres, decades, ratings…). */
export function FacetPicker({
  type,
  libraryId,
  field,
  facet,
  value,
  onChange,
  ariaLabel,
  placeholder,
  kidContext,
}: {
  type: string;
  libraryId?: number;
  field?: string;
  facet: FacetName;
  value: string[];
  onChange: (v: string[]) => void;
  ariaLabel: string;
  placeholder?: string;
  kidContext?: boolean;
}) {
  const { values, error } = useFacet(type, facet, libraryId, field);
  const { locale } = useLocale();
  // A facet that groups labels (content-rating levels) shows a stored
  // equivalent ("TV-PG") as its group ("PG").
  const selected = useMemo(
    () => [...new Set(value.map((v) => canonicalFacetValue(v, values)))],
    [value, values],
  );
  const options = useMemo(() => {
    const opts = (values ?? []).map((v) => ({
      value: v.key,
      label: v.title,
      description: facetDescription(facet, v),
    }));
    // Keep values that aren't in the facet list (e.g. from a template) selectable.
    for (const v of selected)
      if (!opts.some((o) => o.value === v))
        opts.push({ value: v, label: v, description: undefined });
    return facetOrder(opts, facet, kidContext);
  }, [values, selected, facet, locale, kidContext]);
  if (error) {
    return (
      <TextListFallback
        value={value}
        onChange={onChange}
        ariaLabel={ariaLabel}
        hint={t("Couldn't load the list: {error}. Type values separated by commas.", {
          error: errorMessage(error),
        })}
      />
    );
  }
  return (
    <FacetMultiSelect
      value={selected}
      onChange={onChange}
      options={options}
      ariaLabel={ariaLabel}
      placeholder={values === null ? t("Loading…") : (placeholder ?? t("Choose…"))}
    />
  );
}

function TextListFallback({
  value,
  onChange,
  ariaLabel,
  hint,
}: {
  value: string[];
  onChange: (v: string[]) => void;
  ariaLabel: string;
  hint: string;
}) {
  const text = value.join(", ");
  return (
    <div className="space-y-1">
      <Input
        key={text}
        defaultValue={text}
        aria-label={ariaLabel}
        onBlur={(e) =>
          onChange(
            e.currentTarget.value
              .split(",")
              .map((s) => s.trim())
              .filter(Boolean),
          )
        }
      />
      <p className="text-xs text-fg-muted">{hint}</p>
    </div>
  );
}

/** Single facet value as a searchable select. */
export function FacetSelect({
  type,
  libraryId,
  field,
  facet,
  value,
  onChange,
  ariaLabel,
  omit,
  kidContext,
}: {
  type: string;
  libraryId?: number;
  field?: string;
  facet: FacetName;
  value: string;
  onChange: (v: string) => void;
  ariaLabel: string;
  /** Facet keys not offered (e.g. "Not rated" for an "at most" bound). */
  omit?: string[];
  kidContext?: boolean;
}) {
  const { values } = useFacet(type, facet, libraryId, field);
  const selected = value ? canonicalFacetValue(value, values) : value;
  const options = (values ?? [])
    .filter((v) => !omit?.includes(v.key))
    .map((v) => ({ value: v.key, label: v.title, description: facetDescription(facet, v) }));
  if (selected && !options.some((o) => o.value === selected))
    options.push({ value: selected, label: selected, description: undefined });
  return (
    <SearchSelect
      value={selected}
      onChange={onChange}
      options={facetOrder(options, facet, kidContext)}
      ariaLabel={ariaLabel}
      placeholder={values === null ? t("Loading…") : t("Choose…")}
      searchPlaceholder={t("Search…")}
      noMatchesLabel={t("No matches")}
      selectLabel={t("Select")}
      closeLabel={t("Close")}
      searchable
    />
  );
}

/** The facet key a stored value stands for, through the facet's labels. */
function canonicalFacetValue(value: string, values: FacetValue[] | null): string {
  if (!values || values.some((v) => v.key === value)) return value;
  const upper = value.toUpperCase();
  return values.find((v) => v.labels?.some((l) => l.toUpperCase() === upper))?.key ?? value;
}

function facetDescription(facet: FacetName, v: FacetValue): string | undefined {
  const count = v.count ? tn(v.count, "{count} title", "{count} titles") : undefined;
  if (facet !== "contentRating") return count;
  const name =
    v.key === NOT_RATED
      ? t("No rating from any source")
      : RATING_LEVELS.find((l) => l.value === v.key)?.name;
  const examples = ratingExamples(v.labels);
  return [name, examples ? t("also {labels}", { labels: examples }) : undefined, count]
    .filter(Boolean)
    .join(" · ");
}

// ---- Lookup (people, keywords, companies…) ----------------------------------------

export interface Picked {
  id: number;
  name: string;
  image?: string;
}

const LOOKUP_PLACEHOLDER = localized<Record<LookupKind, string>>(() => ({
  person: t("Search people…"),
  keyword: t("Search keywords…"),
  company: t("Search studios…"),
  network: t("Search networks…"),
  collection: t("Search collections…"),
  watchProvider: t("Search services…"),
}));

/**
 * Async search-as-you-type picker backed by /catalog/lookup. Multi mode shows
 * the picks as removable chips; single mode replaces the pick.
 */
export function LookupPicker({
  kind,
  value,
  onChange,
  multiple = true,
  region,
  ariaLabel,
  placeholder,
}: {
  kind: LookupKind;
  value: Picked[];
  onChange: (v: Picked[]) => void;
  multiple?: boolean;
  region?: string;
  ariaLabel: string;
  placeholder?: string;
}) {
  const [q, setQ] = useState("");
  const [open, setOpen] = useState(false);
  const [results, setResults] = useState<LookupResult[]>([]);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [active, setActive] = useState(0);
  const debounced = useDebouncedValue(q, 250);
  const listId = useId();
  const box = useRef<HTMLDivElement>(null);
  const lookupInput = useRef<HTMLInputElement>(null);
  const list = useRef<HTMLUListElement>(null);
  const showList =
    open && (results.length > 0 || loading || Boolean(error) || debounced.trim().length >= 2);
  const listPosition = useAnchoredPanel(lookupInput, showList, 240, 288);

  useEffect(() => {
    const needle = debounced.trim();
    if (!open || (needle.length < 2 && kind !== "watchProvider")) {
      setResults([]);
      return;
    }
    const ctl = new AbortController();
    setLoading(true);
    setError(null);
    api
      .lookup(kind, needle, region, ctl.signal)
      .then((r) => {
        setResults(r);
        setActive(0);
      })
      .catch((e) => {
        if (!isAbort(e)) setError(errorMessage(e));
      })
      .finally(() => {
        if (!ctl.signal.aborted) setLoading(false);
      });
    return () => ctl.abort();
  }, [debounced, kind, region, open]);

  useEffect(() => {
    if (!open) return;
    const onDoc = (e: MouseEvent) => {
      if (!box.current?.contains(e.target as Node) && !list.current?.contains(e.target as Node))
        setOpen(false);
    };
    document.addEventListener("mousedown", onDoc);
    return () => document.removeEventListener("mousedown", onDoc);
  }, [open]);

  const choose = (r: LookupResult) => {
    const pick = { id: r.id, name: r.name, image: r.image };
    if (multiple) {
      if (!value.some((v) => v.id === r.id)) onChange([...value, pick]);
    } else onChange([pick]);
    setQ("");
    setResults([]);
    if (!multiple) setOpen(false);
  };

  return (
    <div
      ref={box}
      className="relative space-y-2"
      onKeyDown={(event) => {
        if (event.key !== "Escape") return;
        event.preventDefault();
        event.stopPropagation();
        if (list.current?.contains(event.target as Node)) lookupInput.current?.focus();
        setOpen(false);
      }}
    >
      {value.length ? (
        <div className="flex flex-wrap gap-1.5">
          {value.map((v) => (
            <Badge
              key={v.id}
              variant="secondary"
              className="gap-1 py-1 pl-1 pr-1.5 text-xs font-medium text-fg"
            >
              {kind === "person" ? <ConsoleAvatar src={v.image} name={v.name} size={18} /> : null}
              {v.name}
              <button
                type="button"
                aria-label={t("Remove {name}", { name: v.name })}
                onClick={() => onChange(value.filter((x) => x.id !== v.id))}
                className="ml-0.5 rounded-full p-0.5 text-fg-subtle hover:bg-surface-hover hover:text-fg"
              >
                <X size={12} />
              </button>
            </Badge>
          ))}
        </div>
      ) : null}
      {multiple || value.length === 0 || open ? (
        <div className="relative">
          <Search
            size={14}
            className="pointer-events-none absolute left-3 top-1/2 -translate-y-1/2 text-fg-subtle"
            aria-hidden
          />
          <Input
            ref={lookupInput}
            role="combobox"
            aria-label={ariaLabel}
            aria-expanded={open && results.length > 0}
            aria-controls={listId}
            aria-autocomplete="list"
            className="pl-8"
            value={q}
            placeholder={placeholder ?? LOOKUP_PLACEHOLDER[kind]}
            onFocus={() => setOpen(true)}
            onChange={(e) => {
              setQ(e.currentTarget.value);
              setOpen(true);
            }}
            onKeyDown={(e) => {
              if (e.key === "ArrowDown") {
                e.preventDefault();
                setActive((a) => Math.min(results.length - 1, a + 1));
              } else if (e.key === "ArrowUp") {
                e.preventDefault();
                setActive((a) => Math.max(0, a - 1));
              } else if (e.key === "Enter" && results[active]) {
                e.preventDefault();
                choose(results[active]!);
              }
            }}
          />
        </div>
      ) : (
        <Button type="button" variant="ghost" size="sm" onClick={() => setOpen(true)}>
          {t("Change")}
        </Button>
      )}
      {showList && listPosition
        ? createPortal(
            <ul
              ref={list}
              style={listPosition}
              data-ui-overlay
              id={listId}
              role="listbox"
              className="z-[70] overflow-auto rounded-lg border border-border bg-elevated p-1 shadow-lg"
            >
              {loading && results.length === 0 ? (
                <li className="px-3 py-2 text-sm text-fg-muted">{t("Searching…")}</li>
              ) : null}
              {error ? <li className="px-3 py-2 text-sm text-danger">{error}</li> : null}
              {!loading && !error && results.length === 0 ? (
                <li className="px-3 py-2 text-sm text-fg-muted">
                  {t("No matches for “{query}”", { query: debounced })}
                </li>
              ) : null}
              {results.map((r, i) => {
                const picked = value.some((v) => v.id === r.id);
                return (
                  <li key={r.id} role="option" aria-selected={i === active}>
                    <button
                      type="button"
                      onMouseEnter={() => setActive(i)}
                      onMouseDown={(event) => event.preventDefault()}
                      onClick={() => {
                        lookupInput.current?.focus();
                        choose(r);
                      }}
                      className={cn(
                        "flex w-full items-center gap-2.5 rounded-md px-2 py-1.5 text-left text-sm",
                        i === active ? "bg-surface-hover" : "",
                      )}
                    >
                      {r.image !== undefined || kind === "person" ? (
                        <Artwork
                          src={r.image}
                          alt=""
                          title=""
                          className="size-8 shrink-0 rounded"
                        />
                      ) : null}
                      <span className="min-w-0 flex-1">
                        <span className="block truncate text-fg">{r.name}</span>
                        {r.subtitle ? (
                          <span className="block truncate text-xs text-fg-muted">{r.subtitle}</span>
                        ) : null}
                      </span>
                      {picked ? (
                        <Badge variant="success">{t("Added")}</Badge>
                      ) : (
                        <Plus size={14} className="text-fg-subtle" />
                      )}
                    </button>
                  </li>
                );
              })}
            </ul>,
            document.body,
          )
        : null}
    </div>
  );
}

// ---- Title search -------------------------------------------------------------------

export type TitleSearchAction = "add" | "open" | "select";

/** Search the catalogue to open a title, select one, or add titles to a list. */
export function TitleSearch({
  onPick,
  onRemove,
  onResults,
  filterResults,
  type,
  excludeKeys,
  action,
  includeUnbrowsable,
  clearOnPick,
  showMediaType,
  useItemRef,
  placeholder = t("Search the catalogue…"),
  label,
  disabled,
  busyKey,
  autoFocus,
  searchAction,
}: {
  onPick: (title: TitleCard) => void;
  onRemove?: (title: TitleCard) => void;
  onResults?: (items: TitleCard[]) => void;
  filterResults?: (item: TitleCard) => boolean;
  type?: string;
  excludeKeys?: Set<string>;
  /** Explicit row affordance: "add" for list builders, "open" for inspector, "select" for single-title pickers. */
  action?: TitleSearchAction;
  /** Include non-adult titles currently hidden by catalogue rules or release gates. */
  includeUnbrowsable?: boolean;
  /** Clear the search and hide results after a pick (scope pickers). */
  clearOnPick?: boolean;
  showMediaType?: boolean;
  useItemRef?: boolean;
  /** Accessible name for the search box. Defaults to "Search titles". */
  label?: string;
  placeholder?: string;
  disabled?: boolean;
  busyKey?: string;
  autoFocus?: boolean;
  searchAction?: React.ReactNode;
}) {
  const resolvedAction: TitleSearchAction = action ?? (excludeKeys ? "add" : "select");
  const [q, setQ] = useState("");
  const debounced = useDebouncedValue(q, 250);
  const needle = q.trim().replace(/\s+/g, " ");
  const queryKey = JSON.stringify([needle.toLowerCase(), type, !!includeUnbrowsable]);
  const cache = useRef(new Map<string, { items: TitleCard[]; expires: number }>());
  const [response, setResponse] = useState<{
    key: string;
    items?: TitleCard[];
    error?: string;
  }>();
  useEffect(() => {
    if (needle.length < 2) {
      setResponse(undefined);
      return;
    }
    const cached = cache.current.get(queryKey);
    if (cached && cached.expires > Date.now()) {
      setResponse({ key: queryKey, items: cached.items });
      return;
    }
    setResponse(undefined);
    const ctl = new AbortController();
    const timer = setTimeout(() => {
      api
        .searchCatalog(needle, type, 12, ctl.signal, includeUnbrowsable)
        .then((items) => {
          if (ctl.signal.aborted) return;
          // An empty first reply can precede detached catalogue results.
          if (items.length) {
            cache.current.delete(queryKey);
            if (cache.current.size >= 24) {
              const oldest = cache.current.keys().next().value;
              if (oldest !== undefined) cache.current.delete(oldest);
            }
            cache.current.set(queryKey, { items, expires: Date.now() + 60_000 });
          }
          setResponse({ key: queryKey, items });
        })
        .catch((e) => {
          if (!ctl.signal.aborted && !isAbort(e))
            setResponse({ key: queryKey, error: errorMessage(e) });
        });
    }, 250);
    return () => {
      clearTimeout(timer);
      ctl.abort();
    };
  }, [needle, queryKey, type, includeUnbrowsable]);
  const current = response?.key === queryKey ? response : undefined;
  const results = current?.items ?? [];
  const items = filterResults ? results.filter(filterResults) : results;
  const onResultsRef = useRef(onResults);
  onResultsRef.current = onResults;
  useEffect(() => {
    if (current?.items) onResultsRef.current?.(current.items);
  }, [current]);
  const error = current?.error;
  const loading = needle.length >= 2 && !current;
  const showResults = !clearOnPick || (q.trim().length >= 2 && q === debounced);
  const actionHint =
    resolvedAction === "open"
      ? t("Open title details")
      : resolvedAction === "add"
        ? t("Add to list")
        : t("Select title");
  return (
    <div className="space-y-2">
      <div className="flex items-center gap-2">
        <div className="relative min-w-0 flex-1">
          <Search
            size={14}
            className="pointer-events-none absolute left-3 top-1/2 -translate-y-1/2 text-fg-subtle"
            aria-hidden
          />
          <Input
            className="pl-8"
            value={q}
            autoFocus={autoFocus}
            disabled={disabled}
            onChange={(e) => setQ(e.currentTarget.value)}
            placeholder={placeholder}
            aria-label={label ?? t("Search titles")}
          />
        </div>
        {searchAction}
      </div>
      {showResults && loading ? <p className="text-xs text-fg-muted">{t("Searching…")}</p> : null}
      {showResults && error ? <p className="text-xs text-danger">{error}</p> : null}
      {showResults && !loading && !error && needle.length >= 2 && items.length === 0 ? (
        <p className="text-xs text-fg-muted">
          {t("No titles match “{query}”.", { query: needle })}
        </p>
      ) : null}
      {showResults && items.length ? (
        <ul className="max-h-72 space-y-1 overflow-auto" aria-label={t("Search results")}>
          {items.map((item) => {
            const added =
              excludeKeys?.has(item.key) ||
              (useItemRef && !!item.itemRef && excludeKeys?.has(item.itemRef));
            const rowBusy = busyKey === item.key;
            const removable = Boolean(added && onRemove);
            return (
              <li key={item.key}>
                <button
                  type="button"
                  disabled={(added && !onRemove) || disabled || rowBusy}
                  aria-pressed={onRemove ? added : undefined}
                  title={removable ? t("Remove from library") : added ? undefined : actionHint}
                  onClick={() => {
                    if (removable) {
                      onRemove!(item);
                      return;
                    }
                    onPick(item);
                    if (clearOnPick) {
                      setQ("");
                      setResponse(undefined);
                    }
                  }}
                  className="flex w-full items-center gap-2.5 rounded-md p-1.5 text-left text-sm hover:bg-surface-hover disabled:opacity-60"
                >
                  <Artwork
                    src={item.poster}
                    mediaClass={item.mediaClass}
                    alt=""
                    title=""
                    className="h-12 w-8 shrink-0 rounded"
                  />
                  <span className="min-w-0 flex-1">
                    <span className="block truncate text-fg">{item.title}</span>
                    <span className="block truncate text-xs text-fg-muted">
                      {showMediaType
                        ? [
                            titleSubtitle(item),
                            item.kindLabel ||
                              (item.type === "movie"
                                ? t("Movie")
                                : item.type === "show"
                                  ? t("TV")
                                  : undefined),
                          ]
                            .filter(Boolean)
                            .join(" · ")
                        : titleSubtitle(item)}
                    </span>
                  </span>
                  {rowBusy ? (
                    <LoaderCircle
                      size={14}
                      className="shrink-0 animate-spin text-fg-subtle"
                      aria-hidden
                    />
                  ) : added ? (
                    <Badge variant="success" className="shrink-0 gap-1">
                      <Check size={12} aria-hidden />
                      {t("Added")}
                    </Badge>
                  ) : resolvedAction === "open" ? (
                    <span className="inline-flex shrink-0 items-center gap-1 text-xs font-medium text-fg-muted">
                      {t("Open")}
                      <ArrowUpRight size={14} aria-hidden />
                    </span>
                  ) : resolvedAction === "add" ? (
                    <span className="inline-flex shrink-0 items-center gap-1 text-xs font-medium text-fg-muted">
                      {t("Add")}
                      <Plus size={14} aria-hidden />
                    </span>
                  ) : (
                    <span className="inline-flex shrink-0 items-center gap-1 text-xs font-medium text-fg-muted">
                      {t("Select")}
                      <ChevronRight size={14} aria-hidden />
                    </span>
                  )}
                </button>
              </li>
            );
          })}
        </ul>
      ) : null}
    </div>
  );
}

const MAX_RULE_TITLES = 500;

function TitleChip({ item, onRemove }: { item: PickedTitle; onRemove: () => void }) {
  const loaded = useTitle(item.title ? undefined : item.key);
  const name = item.title || loaded?.title || t("Title {id}", { id: item.key });
  return (
    <Badge variant="secondary" className="gap-1 py-1 pl-2 pr-1 text-xs font-medium text-fg">
      <span className="max-w-56 truncate">{name}</span>
      <button
        type="button"
        aria-label={t("Remove {name}", { name })}
        onClick={onRemove}
        className="ml-0.5 rounded-full p-0.5 text-fg-subtle hover:bg-surface-hover hover:text-fg"
      >
        <X size={12} />
      </button>
    </Badge>
  );
}

/** Multi-title picker for visibility rules: removable chips plus catalogue search. */
export function TitleListPicker({
  value,
  onChange,
  type,
  ariaLabel,
  useItemRef,
}: {
  value: PickedTitle[];
  onChange: (next: { key: string; title: string }[]) => void;
  type?: string;
  ariaLabel: string;
  useItemRef?: boolean;
}) {
  const excludeKeys = useMemo(() => new Set(value.map((v) => v.key)), [value]);
  const toNamed = (items: PickedTitle[]) =>
    items.map((v) => ({ key: v.key, title: v.title || `#${v.key}` }));
  return (
    <div className="space-y-2">
      {value.length ? (
        <div className="flex flex-wrap gap-1.5">
          {value.map((v) => (
            <TitleChip
              key={v.key}
              item={v}
              onRemove={() => onChange(toNamed(value.filter((x) => x.key !== v.key)))}
            />
          ))}
        </div>
      ) : null}
      {value.length < MAX_RULE_TITLES ? (
        <TitleSearch
          type={type || undefined}
          excludeKeys={excludeKeys}
          action="add"
          useItemRef={useItemRef}
          showMediaType={useItemRef}
          includeUnbrowsable
          label={ariaLabel}
          onPick={(picked) => {
            const key = (useItemRef && picked.itemRef) || picked.key;
            if (excludeKeys.has(key) || value.length >= MAX_RULE_TITLES) return;
            onChange([...toNamed(value), { key, title: picked.title }]);
          }}
        />
      ) : null}
    </div>
  );
}

// ---- Viewers ---------------------------------------------------------------------

let viewerCache: Promise<Viewer[]> | null = null;

/** Viewers list, cached for the session. */
export function loadViewers(force = false): Promise<Viewer[]> {
  if (!viewerCache || force) {
    viewerCache = api.viewers();
    viewerCache.catch(() => {
      viewerCache = null;
    });
  }
  return viewerCache;
}

export function useViewers() {
  const [viewers, setViewers] = useState<Viewer[] | null>(null);
  const [error, setError] = useState<unknown>(null);
  useEffect(() => {
    let live = true;
    loadViewers()
      .then((v) => {
        if (live) setViewers(v);
      })
      .catch((e) => {
        if (live) setError(e);
      });
    return () => {
      live = false;
    };
  }, []);
  return { viewers, error };
}

/** The owner's own viewer page. Falls back to the people list until known. */
export function useOwnerViewerPath(): string {
  const { viewers } = useViewers();
  const owner = viewers?.find((v) => v.isOwner);
  return owner ? `/viewers/${owner.id}` : "/viewers";
}

export function viewerName(v: Pick<Viewer, "title" | "username">): string {
  return v.title || v.username;
}
