import { useAppOptional } from "../../app-context";
import { Button, EmptyState, cn } from "@braedonsaunders/appkit-ui";
import { ChevronRight, Library as LibraryIcon, Plus, Radio, RefreshCw, Search } from "lucide-react";
import { useMemo, useState, type ReactNode } from "react";
import { useSearchParams, type NavigateOptions } from "react-router-dom";
import { ErrorPanel, PosterSkeletons } from "../../components/feedback";
import { ToolbarPicker } from "../../components/ToolbarPicker";
import { t, tn } from "../../i18n";
import { formatNumber } from "../../lib/format";
import { useAsync, useDebouncedValue, useInterval } from "../../lib/hooks";
import { useUrlSearchDraft } from "../../lib/useUrlSearchDraft";
import { artUrl, formatItemDate, librariesApi, type KindItem, type Library } from "./api";
import { CatalogSearch } from "./browser/CatalogSearch";
import { CatalogueResults } from "./browser/CatalogueResults";
import { pluginFieldLabel, pluginKindLabel } from "./browser/pluginRuleValue";
import "./browser/catalog.css";
import { PluginItemDrawer } from "./PluginItemDrawer";
import { PluginLiveTab } from "./PluginLiveTab";

const SORT_LABELS: Record<string, () => string> = {
  title: () => t("Title A–Z"),
  added: () => t("Recently added"),
  released: () => t("Recently released"),
  year: () => t("Year"),
  rating: () => t("Highest rated"),
  index: () => t("In order"),
};

/**
 * Browse one plugin library (spec §11): hierarchy with breadcrumbs,
 * search, declared sorts and facet filters, items opening the plugin
 * item drawer. State lives in the URL like the catalogue browser.
 */
export function PluginBrowse({
  library,
  ruleFilter,
  controlledParams,
  onParams,
  notice,
  embedded = false,
}: {
  embedded?: boolean;
  library: Library;
  ruleFilter?: Record<string, string>;
  controlledParams?: URLSearchParams;
  onParams?: (p: URLSearchParams, options?: NavigateOptions) => void;
  notice?: ReactNode;
}) {
  const [urlParams, setUrlParams] = useSearchParams();
  const params = controlledParams ?? urlParams;
  const setParams = onParams ?? setUrlParams;
  const kind = library.kind;
  const liveTV = useAppOptional()?.boot.capabilities?.livetv !== false;
  const liveTabs = useMemo(
    () =>
      liveTV
        ? (library.effectiveTabs ?? []).filter((tab) => tab.kind === "live" && !tab.hidden)
        : [],
    [library.effectiveTabs, liveTV],
  );
  const activeLiveKey = params.get("liveTab") ?? "";
  const activeLiveTab = liveTabs.find((tab) => tab.key === activeLiveKey) ?? null;
  const dateDisplay = kind?.library.dateDisplay;
  const query = params.get("q") ?? "";
  const debouncedQuery = useDebouncedValue(query, 300);
  const parent = params.get("parent") ?? "";
  const parentTitle = params.get("parentTitle") ?? "";
  const sort = params.get("sort") || kind?.browse.sorts?.[0] || "title";
  const selected = params.get("item") ?? "";
  const chapter = params.get("chapter") ?? "";
  const facetValues = useMemo(() => {
    const out: Record<string, string> = {};
    for (const f of kind?.browse.facets ?? []) out[f] = params.get(`facet.${f}`) ?? "";
    return out;
  }, [params, kind]);
  const visibleFacets = (kind?.browse.facets ?? []).filter(
    (key) => kind?.fields?.find((field) => field.key === key)?.rules !== false,
  );
  const [extraPages, setExtraPages] = useState<{ key: string; items: KindItem[]; cursor: string }>({
    key: "",
    items: [],
    cursor: "",
  });
  const [loadingMore, setLoadingMore] = useState(false);
  const [moreError, setMoreError] = useState<{ requestKey: string; error: unknown } | null>(null);
  const [filtersOpen, setFiltersOpen] = useState(false);

  const requestKey = JSON.stringify([
    library.id,
    library.sources,
    debouncedQuery,
    parent,
    sort,
    facetValues,
    ruleFilter,
  ]);
  const page = useAsync(
    async (signal) => {
      if (activeLiveTab) return null;
      const p: Record<string, string> = { sort, limit: "48", ...ruleFilter };
      if (debouncedQuery) p.q = debouncedQuery;
      if (parent) p.parent = parent;
      for (const [k, v] of Object.entries(facetValues)) if (v) p[`facet.${k}`] = v;
      return { ...(await librariesApi.items(library.id, p, signal)), requestKey };
    },
    [library.id, requestKey, activeLiveTab?.key ?? ""],
  );

  const update = (patch: Record<string, string>, options?: NavigateOptions) => {
    const next = new URLSearchParams(params);
    for (const [k, v] of Object.entries(patch)) {
      if (v) next.set(k, v);
      else next.delete(k);
    }
    setParams(next, options);
  };
  const [searchDraft, setSearchDraft] = useUrlSearchDraft(query, (q, options) =>
    update({ q }, options),
  );

  const currentPage = page.data?.requestKey === requestKey ? page.data : null;
  useInterval(() => void page.reload(), currentPage?.catalogueLoading ? 5000 : null);
  const more = extraPages.key === requestKey ? extraPages : null;
  const shown = [...(currentPage?.items ?? []), ...(more?.items ?? [])];
  const nextCursor = more ? more.cursor : (currentPage?.nextCursor ?? "");
  const cardKey = (item: KindItem) => item.partKey?.toString() ?? item.ref;
  const byKey = new Map(shown.map((item) => [cardKey(item), item]));
  const cards = shown.map((item) => {
    const level = kind?.levels.find((lv) => lv.key === item.level)?.label;
    return {
      key: cardKey(item),
      title: item.title,
      poster: artUrl(item),
      caption: [
        item.partKey && kind?.media === "book" ? t("Chapter") : pluginKindLabel(item.level, level),
        formatItemDate(item, dateDisplay),
        item.childCount ? tn(item.childCount, "{count} inside", "{count} inside") : null,
      ]
        .filter(Boolean)
        .join(" · "),
    };
  });
  const activeFilters = Object.values(facetValues).some(Boolean);
  const hasFilters = Boolean(debouncedQuery || activeFilters);
  const clearFilters = () =>
    update({
      q: "",
      ...Object.fromEntries(Object.keys(facetValues).map((field) => [`facet.${field}`, ""])),
    });

  const loadMore = async () => {
    if (!nextCursor || loadingMore) return;
    setLoadingMore(true);
    setMoreError(null);
    try {
      const p: Record<string, string> = { sort, limit: "48", cursor: nextCursor, ...ruleFilter };
      if (parent) p.parent = parent;
      if (debouncedQuery) p.q = debouncedQuery;
      for (const [k, v] of Object.entries(facetValues)) if (v) p[`facet.${k}`] = v;
      const more = await librariesApi.items(library.id, p);
      setExtraPages((prev) => ({
        key: requestKey,
        items: [...(prev.key === requestKey ? prev.items : []), ...more.items],
        cursor: more.nextCursor ?? "",
      }));
    } catch (error) {
      setMoreError({ requestKey, error });
    } finally {
      setLoadingMore(false);
    }
  };

  const openItem = (item: KindItem) => {
    if (item.partKey) {
      update({ chapter: String(item.partKey), item: "" });
    } else if (!item.playable && (item.childCount ?? 0) > 0) {
      update({ parent: item.ref, parentTitle: item.title, item: "", chapter: "" });
    } else {
      update({ item: item.ref, chapter: "" });
    }
  };

  const sorts = (kind?.browse.sorts?.length ? kind.browse.sorts : ["title"]).map((s) => ({
    value: s,
    label: SORT_LABELS[s]?.() ?? pluginFieldLabel(s.replace(/^field:/, ""), kind),
  }));

  return (
    <div className={embedded ? "library-catalog" : "catalog-scroll app-scroll"}>
      {liveTabs.length > 0 ? (
        <div
          className="catalog-toolbar flex-wrap justify-start! py-1!"
          role="tablist"
          aria-label={t("Browse views")}
        >
          <button
            type="button"
            role="tab"
            aria-selected={!activeLiveTab}
            onClick={() => update({ liveTab: "" })}
            className={cn(
              "inline-flex items-center gap-1.5 rounded-lg border px-3 py-1.5 text-sm font-medium transition-colors max-md:min-h-10",
              !activeLiveTab
                ? "border-primary bg-primary-subtle text-primary"
                : "border-border bg-surface text-fg-muted hover:text-fg",
            )}
          >
            <LibraryIcon size={14} aria-hidden />
            {t("Library")}
          </button>
          {liveTabs.map((liveTab) => {
            const selectedTab = activeLiveTab?.key === liveTab.key;
            return (
              <button
                key={liveTab.key}
                type="button"
                role="tab"
                aria-selected={selectedTab}
                onClick={() => update({ liveTab: liveTab.key })}
                className={cn(
                  "inline-flex items-center gap-1.5 rounded-lg border px-3 py-1.5 text-sm font-medium transition-colors max-md:min-h-10",
                  selectedTab
                    ? "border-primary bg-primary-subtle text-primary"
                    : "border-border bg-surface text-fg-muted hover:text-fg",
                )}
              >
                <Radio size={14} aria-hidden />
                {liveTab.label}
              </button>
            );
          })}
        </div>
      ) : null}
      {activeLiveTab ? (
        <div className="catalog-results">
          {notice}
          <PluginLiveTab library={library} tab={activeLiveTab} />
        </div>
      ) : (
        <>
          {currentPage?.catalogueLoading ? (
            <p role="status" className="px-5 pt-4 text-sm text-fg-muted">
              {t("Loading catalogue…")}
            </p>
          ) : currentPage?.catalogueFailed ? (
            <p role="status" className="px-5 pt-4 text-sm text-danger">
              {t("Catalog could not be loaded")}
            </p>
          ) : null}
          <section className="catalog-query" aria-label={t("Catalog filters")}>
            <div className="catalog-query-search">
              {kind?.browse.search ? (
                <CatalogSearch
                  label={t("Search {name}", { name: library.name })}
                  value={searchDraft}
                  onChange={setSearchDraft}
                />
              ) : null}
              {visibleFacets.length ? (
                <Button
                  size="sm"
                  variant="outline"
                  aria-expanded={filtersOpen}
                  onClick={() => setFiltersOpen(!filtersOpen)}
                >
                  <Plus size={14} />
                  {t("Filter")}
                </Button>
              ) : null}
            </div>
            {filtersOpen || activeFilters ? (
              <div className="catalog-query-chips">
                {visibleFacets
                  .filter((field) => filtersOpen || facetValues[field])
                  .map((field) => (
                    <FacetPicker
                      key={field}
                      library={library}
                      field={field}
                      value={facetValues[field] ?? ""}
                      onChange={(v) => update({ [`facet.${field}`]: v })}
                    />
                  ))}
                {activeFilters ? (
                  <Button variant="ghost" size="sm" onClick={clearFilters}>
                    {t("Clear filters")}
                  </Button>
                ) : null}
              </div>
            ) : null}
          </section>
          {parent ? (
            <div className="catalog-toolbar">
              <nav aria-label={t("Inside this library")} className="plugin-crumbs">
                <Button
                  size="sm"
                  variant="ghost"
                  onClick={() => update({ parent: "", parentTitle: "", item: "", chapter: "" })}
                >
                  {library.name}
                </Button>
                <ChevronRight size={13} aria-hidden />
                <span aria-current="page">{parentTitle || t("Inside")}</span>
              </nav>
            </div>
          ) : null}
          <section
            className="catalog-results"
            aria-label={t("Catalog titles")}
            aria-busy={page.loading}
          >
            {notice}
            <div className="catalog-results-head">
              <div>
                <p role="status">
                  {page.loading
                    ? t("Loading titles…")
                    : page.error
                      ? t("Catalog could not be loaded")
                      : currentPage
                        ? tn(currentPage.total, "{count} item", "{count} items", {
                            count: formatNumber(currentPage.total, 0),
                          })
                        : ""}
                </p>
              </div>
              <div className="flex items-center gap-1">
                <ToolbarPicker
                  ariaLabel={t("Sort items")}
                  value={sort}
                  options={sorts}
                  onChange={(v) => update({ sort: v })}
                />
                <Button
                  size="sm"
                  variant="ghost"
                  aria-label={t("Reload catalog")}
                  disabled={page.loading || loadingMore}
                  onClick={() => {
                    setExtraPages({ key: "", items: [], cursor: "" });
                    setMoreError(null);
                    void page.reload();
                  }}
                >
                  <RefreshCw size={14} className={page.loading ? "animate-spin" : ""} />
                </Button>
              </div>
            </div>
            {page.error ? (
              <ErrorPanel error={page.error} onRetry={() => void page.reload()} />
            ) : (page.loading && !currentPage) ||
              (currentPage?.catalogueLoading && !shown.length) ? (
              <PosterSkeletons count={12} className="catalog-grid" />
            ) : currentPage && !shown.length ? (
              <EmptyState
                icon={<Search size={30} />}
                title={hasFilters ? t("No matching titles") : t("Nothing here yet")}
                action={
                  hasFilters ? (
                    <Button variant="outline" onClick={clearFilters}>
                      {t("Clear filters")}
                    </Button>
                  ) : undefined
                }
              />
            ) : (
              <CatalogueResults
                items={cards}
                list={false}
                queryKey={requestKey}
                page={1}
                hasMore={false}
                loading={page.loading}
                onInspect={(key) => {
                  const item = byKey.get(key);
                  if (item) openItem(item);
                }}
              />
            )}
            {moreError?.requestKey === requestKey ? <ErrorPanel error={moreError.error} /> : null}
            {nextCursor ? (
              <div className="mt-4">
                <Button variant="outline" disabled={loadingMore} onClick={() => void loadMore()}>
                  {t("Show more")}
                </Button>
              </div>
            ) : null}
          </section>
          {chapter || selected ? (
            <PluginItemDrawer
              key={chapter ? `chapter:${chapter}` : selected}
              library={library}
              target={chapter ? { partKey: chapter } : { ref: selected }}
              onClose={() => update({ item: "", chapter: "" })}
              onOpenItem={(ref) => update({ item: ref, chapter: "" })}
            />
          ) : null}
        </>
      )}
    </div>
  );
}

function FacetPicker({
  library,
  field,
  value,
  onChange,
}: {
  library: Library;
  field: string;
  value: string;
  onChange: (v: string) => void;
}) {
  const facets = useAsync(
    (signal) => librariesApi.facets(library.id, field, "", signal),
    [library.id, field],
  );
  const label = pluginFieldLabel(field, library.kind);
  const options = [
    { value: "", label: t("Any {field}", { field: label }) },
    ...(facets.data?.values ?? []).map((v) => ({
      value: v.value ?? v.title ?? "",
      label: `${v.value ?? v.title ?? ""} (${v.count})`,
    })),
  ];
  return <ToolbarPicker ariaLabel={label} value={value} options={options} onChange={onChange} />;
}
