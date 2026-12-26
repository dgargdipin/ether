import { SubtabNav } from "../../../components/layout";
import { Button, EmptyState, Popover, Select, toast } from "@braedonsaunders/appkit-ui";
import {
  ArrowRight,
  ChevronDown,
  Ellipsis,
  FolderPlus,
  LayoutGrid,
  List,
  ListChecks,
  ListFilter,
  ListMinus,
  LoaderCircle,
  Plus,
  RefreshCw,
  Search,
} from "lucide-react";
import {
  useCallback,
  useEffect,
  useLayoutEffect,
  useMemo,
  useRef,
  useState,
  type ReactNode,
} from "react";
import { Link, useNavigate, type NavigateOptions } from "react-router-dom";
import { useApp } from "../../../app-context";
import { Drawer } from "../../../components/Drawer";
import { TitleSearch } from "../../../components/pickers";
import { ErrorPanel, PosterSkeletons } from "../../../components/feedback";
import { ToolbarPicker } from "../../../components/ToolbarPicker";
import { localized, t, tn, tx } from "../../../i18n";
import { api, apiFetch, errorMessage } from "../../../lib/api";
import { useAsync, useDebouncedValue, useMediaQuery } from "../../../lib/hooks";
import type { CollectionSpec } from "../../../lib/contract";
import { normalizeSpec } from "../../../lib/rules";
import { editCollectionMembers } from "../../collections/members";
import { newCollectionHref } from "../../collections/links";
import { CreateTitleDrawer, type ManualTitleSeed } from "./CreateTitleDrawer";
import { UnmatchedFiles } from "./UnmatchedFiles";
import { useCatalogWatchlist } from "./useCatalogWatchlist";
import { LibraryPicks } from "./LibraryPicks";
import { TitleInspector } from "./TitleInspector";
import { CatalogueResults, type CatalogueCard } from "./CatalogueResults";
import { BulkTitleTags } from "./BulkTitleTags";
import { SelectionAction } from "./SelectionAction";
import {
  appendHandPickedTitles,
  canTakeHandPickedTitles,
  newHandPickedCollectionSpec,
} from "./collectionFromBrowse";
import "./catalog.css";
import { useCatalogAISearch } from "./useCatalogAISearch";
import { CatalogFilterBar, compileQuery, readQuery } from "./CatalogFilterBar";
import { CatalogToolbarAction, CatalogToolbarTooltip } from "./CatalogToolbarTooltip";

function AddToCollectionPicker({
  selected,
  libraryScope,
  disabled,
  onAdded,
  menu,
}: {
  selected: CatalogueCard[];
  libraryScope?: { id?: number; type: string };
  disabled?: boolean;
  onAdded: () => void;
  menu: boolean;
}) {
  const navigate = useNavigate();
  const [open, setOpen] = useState(false);
  const [saving, setSaving] = useState(false);
  const trigger = useRef<HTMLButtonElement>(null);
  const focusPicker = useCallback(
    (panel: HTMLDivElement | null) => {
      if (menu) panel?.focus({ preventScroll: true });
    },
    [menu],
  );
  const collections = useAsync(
    () => (open ? api.collections() : Promise.resolve<CollectionSpec[] | null>(null)),
    [open],
  );
  const selectedTypes = useMemo(() => {
    const types = new Set<string>();
    for (const item of selected) {
      if (item.type) types.add(item.type);
    }
    if (types.size === 0 && (libraryScope?.type === "movie" || libraryScope?.type === "show")) {
      types.add(libraryScope.type);
    }
    return types;
  }, [selected, libraryScope?.type]); // i18n: memo holds no copy
  const eligible = useMemo(
    () =>
      (collections.data ?? [])
        .map((c) => normalizeSpec(c))
        .filter((c) => canTakeHandPickedTitles(c, selectedTypes)),
    [collections.data, selectedTypes], // i18n: memo holds no copy
  );

  const pickCollection = async (choice: CollectionSpec) => {
    if (!choice.id) return;
    setSaving(true);
    try {
      const latest = normalizeSpec(await api.collection(choice.id));
      const updated = appendHandPickedTitles(
        latest,
        selected.map((item) => item.key),
      );
      const saved = await api.updateCollection(choice.id, updated);
      setOpen(false);
      onAdded();
      toast.success(t("Added to {name}", { name: saved.name || choice.name }));
    } catch (err) {
      toast.error(errorMessage(err));
    } finally {
      setSaving(false);
    }
  };

  const createNew = () => {
    setOpen(false);
    const spec = newHandPickedCollectionSpec(selected, libraryScope?.type);
    navigate(newCollectionHref(libraryScope?.id ? { fromLibrary: String(libraryScope.id) } : {}), {
      state: { spec },
    });
  };

  return (
    <Popover
      open={open}
      onOpenChange={(next) => {
        if ((disabled || saving) && next) return;
        setOpen(next);
      }}
      align={menu ? "end" : "start"}
      side="bottom"
      className="w-64 max-w-[calc(100vw-1rem)] p-1"
      trigger={
        <SelectionAction
          ref={trigger}
          menu={menu}
          disabled={disabled || saving}
          aria-haspopup="menu"
          aria-expanded={open}
          onClick={() => setOpen((prev) => !prev)}
        >
          {menu && <FolderPlus size={14} className="shrink-0" aria-hidden />}
          {t("Add to collection")}
          <ChevronDown size={13} className="ms-auto shrink-0 text-fg-subtle" aria-hidden />
        </SelectionAction>
      }
    >
      <div
        ref={focusPicker}
        role="menu"
        aria-label={t("Add to collection")}
        tabIndex={menu ? -1 : undefined}
        className="max-h-72 overflow-y-auto"
        onKeyDown={(event) => {
          if (!menu || event.key !== "Escape") return;
          event.stopPropagation();
          setOpen(false);
          trigger.current?.focus();
        }}
      >
        {collections.loading && !collections.data ? (
          <p className="px-2.5 py-2 text-xs text-fg-muted">{t("Loading…")}</p>
        ) : collections.error ? (
          <p className="px-2.5 py-2 text-xs text-danger">{errorMessage(collections.error)}</p>
        ) : (
          eligible.map((choice) => (
            <button
              key={choice.id}
              type="button"
              role="menuitem"
              disabled={saving}
              onClick={() => void pickCollection(choice)}
              className="flex w-full items-center gap-2 rounded-md px-2.5 py-1.5 text-left text-sm text-fg transition-colors hover:bg-surface-hover focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring/50 disabled:opacity-50 max-md:min-h-10"
            >
              <span className="min-w-0 flex-1 truncate font-medium">{choice.name}</span>
            </button>
          ))
        )}
        {eligible.length > 0 ? <div className="my-1 border-t border-border" /> : null}
        <button
          type="button"
          role="menuitem"
          disabled={saving}
          onClick={createNew}
          className="flex w-full items-center gap-2 rounded-md px-2.5 py-1.5 text-left text-sm font-medium text-fg transition-colors hover:bg-surface-hover focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring/50 disabled:opacity-50 max-md:min-h-10"
        >
          <Plus size={14} className="shrink-0 text-fg-muted" aria-hidden />
          <span className="min-w-0 flex-1 truncate">{t("New collection")}</span>
        </button>
      </div>
    </Popover>
  );
}

const PAGE_SIZE = 48;
/** The most titles a collection browse shows (the preview's own cap). */
const COLLECTION_BROWSE_MAX = 200;
const SORTS = localized(() => [
  { value: "popularity", label: t("Most popular") },
  { value: "released", label: t("Recently released") },
  { value: "rating", label: t("Highest rated") },
  { value: "added", label: t("Recently added") },
  { value: "title", label: t("Title A–Z") },
  { value: "year", label: t("Year") },
  { value: "duration", label: t("Runtime") },
]);

export function CatalogBrowser({
  params,
  setParams,
  refreshHealth,
  ruleFilter,
  collection,
  heading,
  embedded = false,
  headerActions,
  libraryScope,
}: {
  embedded?: boolean;
  heading?: string;
  headerActions?: ReactNode | ((aiSpec: CollectionSpec | null | undefined) => ReactNode);
  ruleFilter?: { ruleVisibility: string; rules: string; ruleFallback: string };
  /** Pin the browser to one library: its id, media type, plus its saved filter ANDed in. */
  libraryScope?: {
    id?: number;
    type: string;
    name?: string;
    acceptsPickedTitles?: boolean;
    arrSource?: string;
    hasLocalFiles?: boolean;
    collectionId?: number;
    filter?: Record<string, unknown>;
  };
  /** Browse one collection's titles, in its own order, instead of the catalogue. */
  collection?: CollectionSpec;
  params: URLSearchParams;
  setParams: (p: URLSearchParams, options?: NavigateOptions) => void;
  refreshHealth: () => Promise<void>;
}) {
  const { dashboard } = useApp();
  const isPhone = useMediaQuery("(max-width: 767px)");
  const [moreOpen, setMoreOpen] = useState(false);
  const [filterPickerOpen, setFilterPickerOpen] = useState(false);
  const [removingMembers, setRemovingMembers] = useState(false);
  const removeMembers = async (keys: string[], onDone: () => void) => {
    if (!libraryScope?.collectionId || removingMembers) return;
    setRemovingMembers(true);
    try {
      await editCollectionMembers(String(libraryScope.collectionId), { remove: keys });
      onDone();
      void browsed.reload();
      void count.reload();
    } catch (error) {
      toast.error(errorMessage(error));
    } finally {
      setRemovingMembers(false);
    }
  };
  useEffect(() => {
    // Remove data written by the retired catalogue view feature on upgrade.
    try {
      localStorage.removeItem("ether.catalog.views");
    } catch {
      /* Storage may be unavailable. */
    }
  }, []);
  const query = params.get("q") ?? "";
  const debouncedQuery = useDebouncedValue(query, 150);
  const type = libraryScope
    ? libraryScope.type
    : ["movie", "show"].includes(params.get("type") ?? "")
      ? params.get("type")!
      : "";
  const genre = params.get("genre") ?? "";
  const decade = params.get("decade") ?? "";
  const waiting = params.get("waiting") === "1";
  const sort = SORTS.some((s) => s.value === params.get("sort"))
    ? params.get("sort")!
    : "popularity";
  const secondarySort = params.get("secondarySort") || "";
  const descending = (value: string | null, field: string) =>
    value === "0" ? false : value === "1" ? true : field !== "title" && field !== "duration";
  const desc = descending(params.get("desc"), sort);
  const secondaryDesc = descending(params.get("secondaryDesc"), secondarySort);
  const rawPage = Number(params.get("page"));
  const collectionPageNumber =
    Number.isSafeInteger(rawPage) && rawPage > 0 ? Math.min(rawPage, 1000000) : 1;
  const cursorParams = new URLSearchParams(params);
  ["page", "title", "view"].forEach((key) => cursorParams.delete(key));
  cursorParams.sort();
  const cursorIdentity = `${cursorParams}|${JSON.stringify(ruleFilter)}|${JSON.stringify(collection)}|${JSON.stringify(libraryScope)}`;
  const [cursorPage, setCursorPage] = useState({ identity: "", after: "", page: 1 });
  const activeCursor = cursorPage.identity === cursorIdentity ? cursorPage : { after: "", page: 1 };
  const page = collection ? collectionPageNumber : activeCursor.page;
  const list = params.get("view") === "list";
  const selected = params.get("title");
  const advancedRaw = params.get("filters") || "";
  const advanced = useDebouncedValue(advancedRaw, 250);
  const viewer = params.get("viewer") || "";
  const compiledFilter = advanced ? compileQuery(readQuery(advanced), viewer) : {};
  // libraryId scopes the request on the server; only send the user's filters.
  const filterParam = Object.keys(compiledFilter).length
    ? JSON.stringify(compiledFilter)
    : undefined;
  const [create, setCreate] = useState<ManualTitleSeed>();
  const [attachedFiles, setAttachedFiles] = useState<string[]>([]);
  const canAdd =
    !!libraryScope?.id && (libraryScope.type === "movie" || libraryScope.type === "show");
  const canBrowseUnmatched = canAdd && libraryScope?.hasLocalFiles === true;
  const unmatched = canBrowseUnmatched && params.get("unmatched") === "1";
  const [lookupOpen, setLookupOpen] = useState(false);
  const [picking, setPicking] = useState(false);
  // Router transitions can update the URL before the previous controls commit.
  // Merge rapid interactions into the latest requested state, not a stale render.
  const latestParams = useRef(params);
  useLayoutEffect(() => {
    latestParams.current = params;
  }, [params]);
  const update = (key: string, value: string, replace = false) => {
    const next = new URLSearchParams(latestParams.current);
    if (value) next.set(key, value);
    else next.delete(key);
    if (!["page", "view", "title"].includes(key)) next.delete("page");
    if (key === "type") {
      next.delete("genre");
      next.delete("decade");
    }
    latestParams.current = next;
    setParams(next, { replace });
  };
  const specKey = collection ? JSON.stringify(collection) : "";
  const members = useAsync(
    (signal) =>
      collection
        ? api.previewCollection(collection, signal, COLLECTION_BROWSE_MAX)
        : Promise.resolve(null),
    [specKey],
  );
  const libraryId = libraryScope?.id;
  const browseRequestKey = JSON.stringify([
    libraryId,
    debouncedQuery,
    type,
    genre,
    decade,
    waiting,
    sort,
    page,
    activeCursor.after,
    ruleFilter,
    specKey,
    advanced,
    viewer,
    secondarySort,
    desc,
    secondaryDesc,
  ]);
  const browsed = useAsync(
    (signal) =>
      collection
        ? Promise.resolve(null)
        : api
            .browseCatalog(
              {
                ...ruleFilter,
                libraryId,
                q: debouncedQuery,
                lexical: "1",
                type,
                genre,
                decade,
                waiting: waiting ? "1" : "",
                sort,
                noTotal: "1",
                filter: filterParam,
                secondarySort: secondarySort || undefined,
                secondaryDesc: secondarySort ? (secondaryDesc ? "1" : "0") : undefined,
                desc: desc ? "1" : "0",
                cursor: "1",
                after: activeCursor.after || undefined,
                limit: PAGE_SIZE,
              },
              signal,
            )
            .then((result) => ({ ...result, requestKey: browseRequestKey })),
    [
      libraryId,
      debouncedQuery,
      type,
      genre,
      decade,
      waiting,
      sort,
      page,
      activeCursor.after,
      ruleFilter,
      specKey,
      advanced,
      viewer,
      params.get("secondarySort"),
      desc,
      secondaryDesc,
    ],
  );
  const countKey = JSON.stringify([
    libraryId,
    debouncedQuery,
    type,
    genre,
    decade,
    waiting,
    advanced,
    viewer,
    ruleFilter,
    specKey,
  ]);
  const count = useAsync(
    async (signal) => {
      if (collection) return null;
      const p = new URLSearchParams({
        q: debouncedQuery,
        type,
        genre,
        decade,
        waiting: waiting ? "1" : "",
        countOnly: "1",
      });
      if (libraryId) p.set("libraryId", String(libraryId));
      if (filterParam) p.set("filter", filterParam);
      if (ruleFilter) Object.entries(ruleFilter).forEach(([key, value]) => p.set(key, value));
      for (let attempt = 0; attempt < 24; attempt++) {
        const result = await apiFetch<{ total: number; pending: boolean; totalExact: boolean }>(
          `/catalog/browse?${p}`,
          { method: "POST", signal },
        );
        if (!result.pending) return { ...result, key: countKey };
        await new Promise<void>((resolve, reject) => {
          const stop = () => {
            clearTimeout(timer);
            reject(new DOMException("Aborted", "AbortError"));
          };
          const timer = setTimeout(() => {
            signal?.removeEventListener("abort", stop);
            resolve();
          }, 500);
          signal?.addEventListener("abort", stop, { once: true });
        });
      }
      return null;
    },
    [
      libraryId,
      debouncedQuery,
      type,
      genre,
      decade,
      waiting,
      advanced,
      viewer,
      ruleFilter,
      specKey,
    ],
  );
  // A collection is at most a few hundred titles: its filters run here.
  const collectionPage = useMemo(() => {
    if (!members.data) return undefined;
    const q = debouncedQuery.trim().toLowerCase();
    const from = Number(decade);
    const all = members.data.items.filter(
      (it) =>
        (!q || it.title.toLowerCase().includes(q)) &&
        (!type || it.type === type) &&
        (!genre || (it.genres ?? []).some((g) => g.toLowerCase() === genre.toLowerCase())) &&
        (!decade || ((it.year ?? 0) >= from && (it.year ?? 0) < from + 10)),
    );
    return { total: all.length, items: all.slice((page - 1) * PAGE_SIZE, page * PAGE_SIZE) };
  }, [members.data, debouncedQuery, type, genre, decade, page]);
  const regularResults = collection
    ? { ...members, data: collectionPage }
    : { ...browsed, data: browsed.data ?? undefined };
  const currentBrowse = browsed.data?.requestKey === browseRequestKey ? browsed.data : undefined;
  const regularBusy =
    regularResults.loading ||
    query !== debouncedQuery ||
    advancedRaw !== advanced ||
    (!collection && !currentBrowse && !regularResults.error);
  const describeParams = new URLSearchParams({
    ...ruleFilter,
    describe: "1",
    q: query,
    type,
    genre,
    decade,
    waiting: waiting ? "1" : "",
  });
  if (libraryId) describeParams.set("libraryId", String(libraryId));
  if (filterParam) describeParams.set("filter", filterParam);
  const ai = useCatalogAISearch(cursorIdentity, query, `/catalog/browse?${describeParams}`);
  const requestedAIQuery = useRef<string | null>(null);
  const startAISearch = (text: string) => {
    if (text === query) void ai.start();
    else requestedAIQuery.current = text;
  };
  const aiResult = !collection ? ai.result : null;
  const aiActive = !!aiResult;
  const titleQuery = currentBrowse?.titleQuery === true;
  const mayDescribe =
    !collection &&
    (!type || type === "movie" || type === "show") &&
    page === 1 &&
    !!query.trim() &&
    !regularResults.error &&
    !titleQuery &&
    (query.trim().split(/\s+/).length >= 2 || currentBrowse?.items.length === 0);
  const waitingForDescription =
    !aiResult && mayDescribe && (ai.checking || (ai.enabled && !regularBusy && !!currentBrowse));
  useEffect(() => {
    if (!ai.enabled) return;
    if (requestedAIQuery.current === query) {
      requestedAIQuery.current = null;
      void ai.start();
    } else if (mayDescribe && ai.enabled && !aiResult && !regularBusy && currentBrowse) {
      void ai.start();
    }
  }, [ai.enabled, aiResult, ai.start, currentBrowse, mayDescribe, query, regularBusy]);

  const mergedItems = useMemo(() => {
    const titleItems = currentBrowse?.items ?? [];
    if (!aiResult) return titleItems;
    const describedItems = page === 1 ? (aiResult.items ?? []) : [];
    const rankedItems = titleQuery
      ? [...titleItems, ...describedItems]
      : [...describedItems, ...titleItems];
    const seen = new Set<string>();
    return rankedItems.filter((item) => {
      if (seen.has(item.key)) return false;
      seen.add(item.key);
      return true;
    });
  }, [aiResult, currentBrowse, page, titleQuery]);
  const results = aiResult
    ? {
        data: { items: mergedItems, total: mergedItems.length },
        loading: aiResult.busy,
        error:
          aiResult.error && mergedItems.length === 0
            ? new Error(
                t(
                  "AI search is unavailable or could not interpret this request. Try again or use filters.",
                ),
              )
            : null,
        reload: ai.start,
      }
    : regularResults;
  const busy = aiResult ? aiResult.busy : regularBusy || waitingForDescription;
  const currentCount = count.data?.key === countKey ? count.data : null;
  const total = aiResult
    ? mergedItems.length
    : (currentCount?.total ??
      (results.data?.total ?? 0) + (collection ? 0 : (page - 1) * PAGE_SIZE));
  const totalExact =
    aiActive || collection || currentCount?.totalExact || browsed.data?.totalExact !== false;
  const items = aiResult || collection ? (results.data?.items ?? []) : (currentBrowse?.items ?? []);
  const libraryToolbar = !!libraryScope?.id;
  const [visibleKeys, setVisibleKeys] = useState<string[]>([]);
  const keys = Array.from(
    new Set([...(libraryToolbar ? [] : visibleKeys), ...(selected ? [selected] : [])]),
  );
  const {
    viewers,
    error: watchlistError,
    watchButton,
    watchlistAction,
    watchlistPicker,
    addBulkWatchlist,
  } = useCatalogWatchlist(keys);
  const queryParams = new URLSearchParams(params);
  ["page", "view", "title"].forEach((key) => queryParams.delete(key));
  queryParams.sort();
  const resultQueryKey = `${queryParams}|${specKey}|${JSON.stringify(ruleFilter)}`;
  const hasFilters = Boolean(query || genre || decade || waiting || advancedRaw);
  const catalogStep = dashboard?.setupSteps?.find((s) => s.id === "catalog");
  const metadataMissing = catalogStep?.complete === false;
  const reset = () => {
    const next = new URLSearchParams(latestParams.current);
    ["q", "genre", "decade", "waiting", "page", "filters", "viewer"].forEach((k) => next.delete(k));
    latestParams.current = next;
    setParams(next);
  };
  const adaptiveToolbar = embedded && libraryToolbar && !isPhone;
  const compactMobileToolbar = isPhone && libraryToolbar && !unmatched;
  const addTitle = () => {
    if (libraryScope?.acceptsPickedTitles) {
      setPicking(true);
      return;
    }
    setCreate({
      libraryId: libraryScope?.id,
      libraryType: libraryScope?.type === "show" ? "show" : "movie",
      type: libraryScope?.type === "show" ? "show" : "movie",
    });
  };
  const [selectionToolbar, setSelectionToolbar] = useState<HTMLDivElement | null>(null);
  const [moreToolsOpen, setMoreToolsOpen] = useState(false);
  const selectionControlRef = useRef<{
    selectLoaded: () => void;
    enterSelectionMode: () => void;
  } | null>(null);
  const reverseSortLabel = t("Reverse sort direction");
  const reverseSecondarySortLabel = t("Reverse secondary sort");
  const resolvedHeaderActions =
    typeof headerActions === "function"
      ? headerActions(
          aiResult ? (aiResult.items?.length && !aiResult.busy ? aiResult.spec : undefined) : null,
        )
      : headerActions;
  const hasActiveViewers = (viewers ?? []).some((v) => v.accessStatus !== "inactive");
  const mobileMoreMenu = (
    <Popover
      open={moreOpen}
      onOpenChange={setMoreOpen}
      align="end"
      side="bottom"
      className="w-72 max-w-[calc(100vw-2rem)] max-h-[min(75dvh,32rem)] overflow-y-auto space-y-3 p-3"
      trigger={
        <Button
          size="icon"
          variant="outline"
          className="shrink-0 max-md:h-10 max-md:w-10"
          aria-label={t("More")}
          aria-expanded={moreOpen}
          onClick={() => setMoreOpen((v) => !v)}
        >
          <Ellipsis size={16} aria-hidden />
        </Button>
      }
    >
      <div className="grid grid-cols-2 gap-1.5" role="group" aria-label={t("Catalog layout")}>
        <Button
          size="sm"
          variant={!list ? "secondary" : "outline"}
          className="max-md:min-h-10"
          aria-pressed={!list}
          onClick={() => {
            update("view", "");
            setMoreOpen(false);
          }}
        >
          <LayoutGrid size={14} aria-hidden />
          {t("Poster view")}
        </Button>
        <Button
          size="sm"
          variant={list ? "secondary" : "outline"}
          className="max-md:min-h-10"
          aria-pressed={list}
          onClick={() => {
            update("view", "list");
            setMoreOpen(false);
          }}
        >
          <List size={14} aria-hidden />
          {t("List view")}
        </Button>
      </div>
      {!collection && canAdd ? (
        <Button
          size="sm"
          variant="outline"
          className="w-full justify-start gap-2 max-md:min-h-10"
          aria-expanded={filterPickerOpen}
          onClick={() => {
            setMoreOpen(false);
            setFilterPickerOpen((v) => !v);
          }}
        >
          <ListFilter size={14} aria-hidden />
          {t("Filter")}
        </Button>
      ) : null}
      {!collection ? (
        <div className="space-y-2 border-t border-border pt-2.5">
          <div className="flex items-center gap-1.5">
            <Select
              sheetTitle={t("Sort titles")}
              aria-label={t("Sort titles")}
              className="min-w-0 flex-1"
              value={sort}
              onChange={(e) => update("sort", e.target.value)}
            >
              {SORTS.map((s) => (
                <option key={s.value} value={s.value}>
                  {s.label}
                </option>
              ))}
            </Select>
            <Button
              size="icon"
              variant="outline"
              className="shrink-0 max-md:h-10 max-md:w-10"
              aria-label={reverseSortLabel}
              onClick={() => update("desc", desc ? "0" : "1")}
            >
              <ArrowRight size={14} className={desc ? "rotate-90" : "-rotate-90"} aria-hidden />
            </Button>
          </div>
          <div className="flex items-center gap-1.5">
            <Select
              sheetTitle={t("Secondary sort")}
              aria-label={t("Secondary sort")}
              className="min-w-0 flex-1"
              value={params.get("secondarySort") || ""}
              onChange={(e) => update("secondarySort", e.target.value)}
            >
              <option value="">{t("Then by…")}</option>
              {SORTS.map((s) => (
                <option key={s.value} value={s.value}>
                  {s.label}
                </option>
              ))}
            </Select>
            {secondarySort ? (
              <Button
                size="icon"
                variant="outline"
                className="shrink-0 max-md:h-10 max-md:w-10"
                aria-label={reverseSecondarySortLabel}
                onClick={() => update("secondaryDesc", secondaryDesc ? "0" : "1")}
              >
                <ArrowRight
                  size={14}
                  className={secondaryDesc ? "rotate-90" : "-rotate-90"}
                  aria-hidden
                />
              </Button>
            ) : null}
          </div>
        </div>
      ) : null}
      {aiResult?.busy ? (
        <Button
          size="sm"
          variant="outline"
          className="w-full max-md:min-h-10"
          onClick={() => {
            ai.stop();
            setMoreOpen(false);
          }}
        >
          {t("Stop")}
        </Button>
      ) : null}
      {hasActiveViewers ? (
        <div className="border-t border-border pt-2.5">{watchlistPicker(false, true)}</div>
      ) : null}
      <div className="grid gap-1.5 border-t border-border pt-2.5">
        <Button
          size="sm"
          variant="outline"
          className="w-full justify-start gap-2 max-md:min-h-10"
          onClick={() => {
            setMoreOpen(false);
            setLookupOpen(true);
          }}
        >
          <Search size={14} aria-hidden />
          {t("Find on TMDB")}
        </Button>
        {canBrowseUnmatched ? (
          <Button
            size="sm"
            variant="outline"
            className="w-full justify-start gap-2 max-md:min-h-10"
            aria-pressed={unmatched}
            onClick={() => {
              setMoreOpen(false);
              update("unmatched", unmatched ? "" : "1");
            }}
          >
            {t("Unmatched files")}
          </Button>
        ) : null}
        <Button
          size="sm"
          variant="outline"
          className="w-full justify-start gap-2 max-md:min-h-10"
          disabled={busy}
          onClick={() => {
            setMoreOpen(false);
            void results.reload();
            void refreshHealth();
          }}
        >
          <RefreshCw size={14} className={busy ? "animate-spin" : ""} aria-hidden />
          {t("Reload catalog")}
        </Button>
        {resolvedHeaderActions}
      </div>
    </Popover>
  );
  const viewTools = (
    <div className="catalog-tools catalog-view-tools">
      {watchlistPicker(adaptiveToolbar)}
      <CatalogToolbarAction
        collapse="find"
        variant="ghost"
        className="catalog-find-title"
        label={t("Find on TMDB")}
        icon={<Search size={14} />}
        onClick={() => setLookupOpen(true)}
      >
        <Search size={14} />
        {t("Find on TMDB")}
      </CatalogToolbarAction>
      <div className="catalog-view-actions">
        <CatalogToolbarTooltip label={t("Reload catalog")}>
          <Button
            size="sm"
            variant="ghost"
            className="catalog-toolbar-icon"
            onClick={() => {
              void results.reload();
              void refreshHealth();
            }}
            disabled={busy}
            aria-label={t("Reload catalog")}
          >
            <RefreshCw size={14} className={busy ? "animate-spin" : ""} aria-hidden />
          </Button>
        </CatalogToolbarTooltip>
        <div className="catalog-view-toggle" role="group" aria-label={t("Catalog layout")}>
          <CatalogToolbarTooltip label={t("Poster view")}>
            <Button
              size="icon"
              variant={!list ? "secondary" : "ghost"}
              aria-label={t("Poster view")}
              aria-pressed={!list}
              onClick={() => update("view", "")}
            >
              <LayoutGrid size={15} aria-hidden />
            </Button>
          </CatalogToolbarTooltip>
          <CatalogToolbarTooltip label={t("List view")}>
            <Button
              size="icon"
              variant={list ? "secondary" : "ghost"}
              aria-label={t("List view")}
              aria-pressed={list}
              onClick={() => update("view", "list")}
            >
              <List size={15} aria-hidden />
            </Button>
          </CatalogToolbarTooltip>
        </div>
      </div>
    </div>
  );
  const sortTools = (
    <div className="catalog-tools catalog-sort-tools">
      {aiResult?.busy ? (
        <Button variant="ghost" onClick={ai.stop}>
          {t("Stop")}
        </Button>
      ) : null}
      {collection ? null : (
        <ToolbarPicker
          className="catalog-sort-picker"
          ariaLabel={t("Sort titles")}
          value={sort}
          options={SORTS}
          onChange={(v) => update("sort", v)}
        />
      )}
      {!collection ? (
        <>
          {!libraryToolbar ? (
            <ToolbarPicker
              className="catalog-sort-picker"
              ariaLabel={t("Secondary sort")}
              value={params.get("secondarySort") || ""}
              onChange={(v) => update("secondarySort", v)}
              options={[{ value: "", label: t("Then by…") }, ...SORTS]}
            />
          ) : null}
          <CatalogToolbarTooltip label={reverseSortLabel}>
            <Button
              size="sm"
              variant="ghost"
              className="catalog-toolbar-icon"
              aria-label={reverseSortLabel}
              onClick={() => update("desc", desc ? "0" : "1")}
            >
              <ArrowRight size={14} className={desc ? "rotate-90" : "-rotate-90"} aria-hidden />
            </Button>
          </CatalogToolbarTooltip>
          {!libraryToolbar && secondarySort ? (
            <CatalogToolbarTooltip label={reverseSecondarySortLabel}>
              <Button
                size="sm"
                variant="ghost"
                className="catalog-toolbar-icon"
                aria-label={reverseSecondarySortLabel}
                onClick={() => update("secondaryDesc", secondaryDesc ? "0" : "1")}
              >
                <ArrowRight
                  size={14}
                  className={secondaryDesc ? "rotate-90" : "-rotate-90"}
                  aria-hidden
                />
              </Button>
            </CatalogToolbarTooltip>
          ) : null}
        </>
      ) : null}
      {libraryToolbar && (!collection || items.length > 0) ? (
        <Popover
          open={moreToolsOpen}
          onOpenChange={setMoreToolsOpen}
          align="end"
          side="bottom"
          className="w-64 p-3"
          trigger={
            <CatalogToolbarTooltip label={t("More options")}>
              <Button
                size="sm"
                variant="ghost"
                className="catalog-toolbar-icon"
                aria-label={t("More options")}
                aria-haspopup="dialog"
                aria-expanded={moreToolsOpen}
                onClick={() => setMoreToolsOpen((open) => !open)}
              >
                <Ellipsis size={16} aria-hidden />
              </Button>
            </CatalogToolbarTooltip>
          }
        >
          <div className="space-y-3">
            {!collection ? (
              <div className="space-y-2">
                <label className="grid gap-1 text-xs font-medium text-fg-muted">
                  <span>{t("Then by…")}</span>
                  <Select
                    sheetTitle={t("Secondary sort")}
                    aria-label={t("Secondary sort")}
                    value={params.get("secondarySort") || ""}
                    onChange={(event) => update("secondarySort", event.target.value)}
                  >
                    <option value="">{t("None")}</option>
                    {SORTS.map((option) => (
                      <option key={option.value} value={option.value}>
                        {option.label}
                      </option>
                    ))}
                  </Select>
                </label>
                {secondarySort ? (
                  <Button
                    size="sm"
                    variant="outline"
                    className="w-full justify-start"
                    onClick={() => update("secondaryDesc", secondaryDesc ? "0" : "1")}
                  >
                    <ArrowRight
                      size={14}
                      className={secondaryDesc ? "rotate-90" : "-rotate-90"}
                      aria-hidden
                    />
                    {reverseSecondarySortLabel}
                  </Button>
                ) : null}
              </div>
            ) : null}
            {!collection && items.length > 0 ? (
              <div role="separator" className="border-t border-border" />
            ) : null}
            {items.length > 0 ? (
              <Button
                size="sm"
                variant="ghost"
                className="w-full justify-start"
                onClick={() => {
                  setMoreToolsOpen(false);
                  if (list) selectionControlRef.current?.enterSelectionMode();
                  else selectionControlRef.current?.selectLoaded();
                }}
              >
                <ListChecks size={14} aria-hidden />
                {list ? t("Select") : t("Select loaded titles")}
              </Button>
            ) : null}
          </div>
        </Popover>
      ) : null}
    </div>
  );
  return (
    <div
      className={
        embedded ? `library-catalog${list ? " is-list-view" : ""}` : "catalog-scroll app-scroll"
      }
    >
      <CatalogFilterBar
        unified={libraryToolbar}
        compactMobile={compactMobileToolbar}
        adaptiveToolbar={adaptiveToolbar}
        hideFilterButton={compactMobileToolbar && canAdd}
        pickerOpen={compactMobileToolbar ? filterPickerOpen : undefined}
        onPickerOpenChange={compactMobileToolbar ? setFilterPickerOpen : undefined}
        leading={heading ? <h1 className="catalog-page-title">{heading}</h1> : undefined}
        actions={
          compactMobileToolbar ? (
            <>
              {libraryScope?.acceptsPickedTitles || canAdd ? (
                <Button size="sm" className="shrink-0 max-md:min-h-10" onClick={addTitle}>
                  <Plus size={15} aria-hidden />
                  {t("Add title")}
                </Button>
              ) : null}
              {mobileMoreMenu}
            </>
          ) : (
            <>
              {canBrowseUnmatched ? (
                <Button
                  variant="outline"
                  size="sm"
                  aria-pressed={unmatched}
                  onClick={() => update("unmatched", unmatched ? "" : "1")}
                >
                  {t("Unmatched files")}
                </Button>
              ) : null}
              {resolvedHeaderActions}
              {libraryScope?.acceptsPickedTitles || canAdd ? (
                <CatalogToolbarAction
                  collapse="add"
                  label={t("Add title")}
                  icon={<Plus size={15} />}
                  onClick={addTitle}
                >
                  <Plus size={15} />
                  {t("Add title")}
                </CatalogToolbarAction>
              ) : null}
              {libraryToolbar && !unmatched ? (
                <>
                  {viewTools}
                  {sortTools}
                  <div
                    ref={setSelectionToolbar}
                    className={adaptiveToolbar ? "catalog-toolbar-selection ms-auto" : undefined}
                  />
                </>
              ) : null}
            </>
          )
        }
        params={params}
        viewers={viewers ?? []}
        collection={!!collection}
        aiEnabled={!collection && ai.enabled}
        aiBusy={aiResult?.busy}
        onAISearch={startAISearch}
        onChange={(next, options) => {
          if (requestedAIQuery.current !== next.get("q")) requestedAIQuery.current = null;
          latestParams.current = next;
          setParams(next, options);
        }}
      />
      {canAdd && unmatched ? (
        <div className="catalog-content">
          <UnmatchedFiles
            attachedFiles={attachedFiles}
            onCreate={(seed) =>
              setCreate({
                ...seed,
                libraryId: libraryScope?.id,
                libraryType: libraryScope?.type === "show" ? "show" : "movie",
              })
            }
            onMatch={(key) => {
              const next = new URLSearchParams(latestParams.current);
              next.set("title", key);
              next.delete("episode");
              latestParams.current = next;
              setParams(next);
            }}
          />
        </div>
      ) : null}
      {!libraryToolbar && !unmatched ? (
        <div className="catalog-toolbar">
          {!libraryScope ? (
            <SubtabNav
              ariaLabel={t("Catalog media type")}
              active={type || "all"}
              onSelect={(v) => update("type", v === "all" ? "" : v)}
              tabs={[
                { key: "all", label: t("All titles") },
                { key: "movie", label: t("Movies") },
                { key: "show", label: t("TV shows") },
              ]}
            />
          ) : null}
          {viewTools}
        </div>
      ) : null}
      <div className="catalog-content" style={unmatched ? { display: "none" } : undefined}>
        <section className="catalog-results" aria-label={t("Catalog titles")} aria-busy={busy}>
          {watchlistError ? <p role="alert">{t("Watchlist status could not be loaded.")}</p> : null}
          <div className="catalog-results-head">
            <div>
              {(!libraryScope || waiting || query) && (
                <h3>
                  {collection
                    ? collection.name || t("Untitled collection")
                    : waiting
                      ? t("Waiting for a release")
                      : query
                        ? t("Results for “{query}”", { query })
                        : type === "movie"
                          ? t("Movies")
                          : type === "show"
                            ? t("TV shows")
                            : t("Movies & TV shows")}
                </h3>
              )}
              <p role="status" className={aiResult?.busy ? "catalog-search-working" : undefined}>
                {aiResult?.busy ? (
                  <LoaderCircle size={20} className="animate-spin" aria-hidden />
                ) : null}
                {busy
                  ? aiActive || waitingForDescription
                    ? t("Searching with AI…")
                    : t("Loading titles…")
                  : results.error
                    ? t("Catalog could not be loaded")
                    : !totalExact
                      ? t("{count}+ titles · keep exploring", { count: total })
                      : hasFilters
                        ? tn(total, "{count} matching title", "{count} matching titles")
                        : tn(total, "{count} title", "{count} titles")}
              </p>
            </div>
            {!libraryToolbar && sortTools}
          </div>
          {metadataMissing && !collection ? (
            <p className="mb-3 text-sm text-fg-muted">
              {tx("No metadata source is configured. {link}.", {
                link: (
                  <Link to="/services/overview" className="font-medium text-primary underline">
                    {t("Add a metadata source")}
                  </Link>
                ),
              })}
            </p>
          ) : null}
          {results.error ? (
            <ErrorPanel
              error={results.error}
              onRetry={() => {
                if (!collection && page > 1)
                  setCursorPage({ identity: cursorIdentity, after: "", page: 1 });
                else void results.reload();
              }}
            />
          ) : busy && !items.length && page === 1 ? (
            <PosterSkeletons count={12} className="catalog-grid" />
          ) : !items.length && !busy ? (
            <EmptyState
              icon={<Search size={30} />}
              title={
                hasFilters
                  ? t("No matching titles")
                  : page > 1
                    ? t("No titles on this page")
                    : t("Your catalog is getting started")
              }
              action={
                hasFilters ? (
                  <Button variant="outline" onClick={reset}>
                    {t("Clear filters")}
                  </Button>
                ) : page > 1 ? (
                  <Button
                    variant="outline"
                    onClick={() =>
                      collection
                        ? update("page", "")
                        : setCursorPage({ identity: cursorIdentity, after: "", page: 1 })
                    }
                  >
                    {t("Back to first page")}
                  </Button>
                ) : undefined
              }
            />
          ) : (
            <CatalogueResults
              items={items}
              list={list}
              queryKey={
                aiActive ? `${resultQueryKey}|ai|${JSON.stringify(aiResult.spec)}` : resultQueryKey
              }
              page={page}
              hasMore={
                !aiResult?.busy &&
                (collection
                  ? page * PAGE_SIZE < total
                  : (browsed.data?.hasMore ?? page * PAGE_SIZE < total))
              }
              loading={regularBusy && (page > 1 || !items.length)}
              onLoadMore={() => {
                if (collection) update("page", String(page + 1));
                else if (browsed.data?.nextCursor)
                  setCursorPage({
                    identity: cursorIdentity,
                    after: browsed.data.nextCursor,
                    page: page + 1,
                  });
              }}
              onInspect={(key) => update("title", key)}
              renderAction={libraryToolbar ? undefined : watchButton}
              toolbarTarget={compactMobileToolbar ? null : selectionToolbar}
              hideIdleSelect={libraryToolbar && !compactMobileToolbar}
              selectionControlRef={selectionControlRef}
              onVisibleKeys={libraryToolbar ? undefined : setVisibleKeys}
              onBulkWatchlist={addBulkWatchlist}
              renderSelectionAction={
                !collection
                  ? (selectedItems, clear, isBusy, menu) => (
                      <>
                        <AddToCollectionPicker
                          selected={selectedItems}
                          libraryScope={libraryScope}
                          disabled={isBusy || removingMembers}
                          onAdded={clear}
                          menu={menu}
                        />
                        {libraryScope?.collectionId ? (
                          <SelectionAction
                            menu={menu}
                            disabled={isBusy || removingMembers || selectedItems.length > 2000}
                            onClick={() =>
                              void removeMembers(
                                selectedItems.map(({ key }) => key),
                                clear,
                              )
                            }
                          >
                            {menu && <ListMinus size={14} className="shrink-0" aria-hidden />}
                            {t("Remove from this library")}
                          </SelectionAction>
                        ) : null}
                        <BulkTitleTags
                          keys={selectedItems.map((item) => item.key)}
                          disabled={isBusy || removingMembers || selectedItems.length > 5000}
                          menu={menu}
                          onChanged={() => {
                            clear();
                            void browsed.reload();
                            void count.reload();
                          }}
                        />
                      </>
                    )
                  : undefined
              }
            />
          )}
        </section>
      </div>
      {create ? (
        <CreateTitleDrawer
          seed={create}
          onClose={() => setCreate(undefined)}
          onCreated={(key, source) => {
            const ref = source?.ref;
            if (ref) setAttachedFiles((previous) => [...previous, ref]);
            setCreate(undefined);
            update("title", key);
            void browsed.reload();
            void count.reload();
          }}
        />
      ) : null}
      <Drawer
        open={lookupOpen}
        onClose={() => setLookupOpen(false)}
        title={t("Find a title on TMDB")}
        size="md"
      >
        <p className="mb-5 text-sm text-fg-muted">
          {t(
            "Look beyond your browsable library. Open a movie or show to see why it isn’t listed or add it to your library.",
          )}
        </p>
        <TitleSearch
          action="open"
          autoFocus
          includeUnbrowsable
          placeholder={t("Search movies and shows…")}
          onPick={(title) => {
            setLookupOpen(false);
            update("title", title.key);
          }}
        />
      </Drawer>
      {picking && libraryScope?.id && libraryScope.name ? (
        <LibraryPicks
          target={{ id: libraryScope.id, name: libraryScope.name, mediaType: libraryScope.type }}
          existingKeys={items.map((item) => item.key)}
          onCreateTitle={
            canAdd
              ? () =>
                  setCreate({
                    libraryId: libraryScope.id,
                    libraryType: libraryScope.type === "show" ? "show" : "movie",
                    type: libraryScope.type === "show" ? "show" : "movie",
                  })
              : undefined
          }
          onClose={() => setPicking(false)}
          onAdded={() => {
            void browsed.reload();
            void count.reload();
          }}
        />
      ) : null}
      {selected ? (
        <TitleInspector
          key={selected}
          titleKey={selected}
          openAvailability={params.get("inspector") === "availability"}
          initialEpisodeKey={params.get("episode")}
          arrSource={libraryScope?.arrSource}
          manualSeed={{ libraryId: type === "movie" ? libraryScope?.id : undefined }}
          onMatch={(key) => {
            const next = new URLSearchParams(latestParams.current);
            next.set("title", key);
            next.delete("episode");
            latestParams.current = next;
            setParams(next);
          }}
          onClose={() => {
            const next = new URLSearchParams(latestParams.current);
            for (const key of ["title", "inspector", "episode"]) next.delete(key);
            latestParams.current = next;
            setParams(next);
          }}
          onLibraryChange={() => {
            void browsed.reload();
            void count.reload();
          }}
          watchlistAction={watchlistAction(selected)}
          memberAction={
            libraryScope?.collectionId ? (
              <Button
                size="sm"
                variant="outline"
                disabled={removingMembers}
                onClick={() => void removeMembers([selected], () => update("title", ""))}
              >
                {t("Remove from this library")}
              </Button>
            ) : undefined
          }
          watchlistViewers={watchlistPicker(false, "drawer")}
        />
      ) : null}
    </div>
  );
}
