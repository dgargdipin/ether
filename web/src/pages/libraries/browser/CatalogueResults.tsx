import { Button, Checkbox, Popover } from "@braedonsaunders/appkit-ui";
import { Bookmark, ChevronDown, Columns3, ListChecks, X } from "lucide-react";
import {
  useCallback,
  useEffect,
  useLayoutEffect,
  useMemo,
  useRef,
  useState,
  type ComponentPropsWithoutRef,
  type CSSProperties,
  type KeyboardEvent,
  type MutableRefObject,
  type ReactNode,
} from "react";
import { createPortal } from "react-dom";
import { Artwork } from "../../../components/Artwork";
import type { TitleCard } from "../../../lib/contract";
import { fixed, formatNumber } from "../../../lib/format";
import { t, tn } from "../../../i18n";
import { CatalogToolbarAction, CatalogToolbarTooltip } from "./CatalogToolbarTooltip";
import { SelectionAction } from "./SelectionAction";
import "./CatalogueResults.css";

export type CatalogueCard = Pick<
  TitleCard,
  "key" | "title" | "poster" | "year" | "rating" | "runtimeMinutes" | "genres" | "summary"
> & { type?: TitleCard["type"]; caption?: string };

function CatalogueResultOpen({
  item,
  poster,
  list,
  showYear,
  showRating,
  showRuntime,
  showGenres,
  ...button
}: ComponentPropsWithoutRef<"button"> & {
  item: CatalogueCard;
  poster?: string;
  list: boolean;
  showYear: boolean;
  showRating: boolean;
  showRuntime: boolean;
  showGenres: boolean;
}) {
  const [credit, setCredit] = useState<string>();
  return (
    <button {...button} className="catalogue-result-open">
      <Artwork
        src={poster}
        alt=""
        title={item.title}
        className="catalogue-result-artwork"
        onCreatorCredit={setCredit}
      />
      <div className="catalogue-result-copy">
        <h4>
          {item.title}
          {list && !showYear && credit ? (
            <small className="ml-1 text-fg-muted">· {credit}</small>
          ) : null}
        </h4>
        {(!list || showYear) && (
          <span className="catalogue-col-num catalogue-result-year">
            {item.caption ?? (item.year || t("Year unknown"))}
            {credit ? <span title={credit}> · {credit}</span> : null}
          </span>
        )}
        {list
          ? showRating && (
              <span className="catalogue-col-num">
                {item.rating ? `★ ${fixed(item.rating, 1)}` : "—"}
              </span>
            )
          : !!item.rating && <span> ★ {fixed(item.rating, 1)}</span>}
        {list && showRuntime && (
          <span className="catalogue-col-num">
            {item.runtimeMinutes ? t("{minutes} min", { minutes: item.runtimeMinutes }) : "—"}
          </span>
        )}
        {list && showGenres && (
          <span className="catalogue-result-genres">
            {item.genres?.length ? item.genres.join(" · ") : "—"}
          </span>
        )}
      </div>
    </button>
  );
}

function sizedPoster(src: string | undefined, width: number): string | undefined {
  if (!src?.startsWith("/ether/api/")) return src;
  const url = new URL(src, window.location.origin);
  if (
    url.pathname.startsWith("/ether/api/catalog/poster/") ||
    url.pathname === "/ether/api/image" ||
    url.pathname === "/ether/api/image/generated"
  ) {
    url.searchParams.set("w", String(width));
    return url.pathname + url.search;
  }
  return src;
}

export interface CatalogueResultsProps {
  items: CatalogueCard[];
  list: boolean;
  queryKey: string;
  page: number;
  hasMore: boolean;
  loading: boolean;
  onLoadMore?: () => void;
  onInspect: (key: string) => void;
  renderAction?: (key: string) => ReactNode;
  onVisibleKeys?: (keys: string[]) => void;
  toolbarTarget?: HTMLElement | null;
  hideIdleSelect?: boolean;
  selectionControlRef?: MutableRefObject<{
    selectLoaded: () => void;
    enterSelectionMode: () => void;
  } | null>;
  onBulkWatchlist?: (keys: string[]) => Promise<void>;
  renderSelectionAction?: (
    selected: CatalogueCard[],
    clear: () => void,
    busy: boolean,
    menu: boolean,
  ) => ReactNode;
}

const LIST_COLUMNS = ["year", "rating", "runtime", "genres"] as const;

/** Keeps only visible rows mounted; pages remain available when scrolling back. */
export function CatalogueResults({
  items,
  list,
  queryKey,
  page,
  hasMore,
  loading,
  onLoadMore,
  onInspect,
  renderAction,
  onVisibleKeys,
  toolbarTarget,
  hideIdleSelect = false,
  selectionControlRef,
  onBulkWatchlist,
  renderSelectionAction,
}: CatalogueResultsProps) {
  const [pages, setPages] = useState<{ key: string; pages: Record<number, CatalogueCard[]> }>({
    key: queryKey,
    pages: {},
  });
  const viewport = useRef<HTMLDivElement>(null);
  const scrollParent = useRef<HTMLElement | null>(null);
  const measureView = useRef<(() => void) | null>(null);
  const [size, setSize] = useState({ width: 900, height: 640, top: 0, dpr: 1 });
  const [selected, setSelected] = useState<Set<string>>(new Set());
  const [focused, setFocused] = useState(0);
  const [columns, setColumns] = useState<string[]>([...LIST_COLUMNS]);
  const [writing, setWriting] = useState(false);
  const [columnsOpen, setColumnsOpen] = useState(false);
  const [selectionMode, setSelectionMode] = useState(false);
  const [selectionOpen, setSelectionOpen] = useState(false);
  const selectionTrigger = useRef<HTMLButtonElement>(null);
  const focusFirstSelectionAction = useCallback((panel: HTMLDivElement | null) => {
    panel
      ?.querySelector<HTMLButtonElement>('[role="menuitem"]:not(:disabled)')
      ?.focus({ preventScroll: true });
  }, []);
  const [bulkError, setBulkError] = useState(false);
  const requested = useRef(0);
  useEffect(() => {
    if (loading) return;
    setPages((prev) => ({
      key: queryKey,
      pages: { ...(prev.key === queryKey ? prev.pages : {}), [page]: items },
    }));
  }, [items, loading, page, queryKey]);
  useEffect(() => {
    setSelected(new Set());
    setSelectionMode(false);
    setSelectionOpen(false);
    setFocused(0);
    requested.current = 0;
    if (scrollParent.current) scrollParent.current.scrollTop = 0;
    else window.scrollTo(0, 0);
    measureView.current?.();
  }, [queryKey]);
  useLayoutEffect(() => {
    const el = viewport.current;
    if (!el) return;
    let surface: HTMLElement | null = el.parentElement;
    while (surface && surface !== document.body) {
      if (
        surface.matches(".catalog-scroll") ||
        /auto|scroll/.test(getComputedStyle(surface).overflowY)
      )
        break;
      surface = surface.parentElement;
    }
    if (surface === document.body) surface = null;
    scrollParent.current = surface;
    const measure = () => {
      const edge = surface ? surface.getBoundingClientRect().top + surface.clientTop : 0;
      const next = {
        width: el.clientWidth || 900,
        dpr: window.devicePixelRatio || 1,
        height: (surface ? surface.clientHeight : window.innerHeight) || 640,
        top: edge - el.getBoundingClientRect().top,
      };
      setSize((prev) =>
        prev.width === next.width &&
        prev.height === next.height &&
        prev.top === next.top &&
        prev.dpr === next.dpr
          ? prev
          : next,
      );
    };
    measureView.current = measure;
    measure();
    const observer = typeof ResizeObserver === "undefined" ? null : new ResizeObserver(measure);
    const observed = new Set<Element>([
      el,
      el.parentElement!,
      ...(surface ? [surface, ...Array.from(surface.children)] : [document.body]),
    ]);
    observed.forEach((node) => observer?.observe(node));
    const target = surface ?? window;
    target.addEventListener("scroll", measure, { passive: true });
    window.addEventListener("resize", measure);
    return () => {
      observer?.disconnect();
      target.removeEventListener("scroll", measure);
      window.removeEventListener("resize", measure);
      measureView.current = null;
    };
  }, []);
  const titles = useMemo(() => {
    const stored = pages.key === queryKey ? pages.pages : {};
    const all = Object.values({ ...stored, ...(!loading ? { [page]: items } : {}) }).flat();
    return [...new Map(all.map((title) => [title.key, title])).values()];
  }, [pages, queryKey, loading, page, items]); // i18n: memo holds no copy
  const lanes = list ? 1 : Math.max(2, Math.floor(size.width / 165));
  const cardWidth = size.width / lanes - 16;
  const rowHeight = list ? 84 : Math.round(cardWidth * 1.5) + 114;
  // Use a shared width for each row and round up to avoid new cache entries
  // for every single-pixel change in the console window.
  const posterWidth = Math.min(4000, Math.max(64, Math.ceil((cardWidth * size.dpr) / 64) * 64));
  const rowCount = Math.ceil(titles.length / lanes);
  const firstRow = Math.max(0, Math.floor(size.top / rowHeight) - 2);
  const lastRow = Math.max(
    0,
    Math.min(rowCount, Math.ceil((size.top + size.height) / rowHeight) + 2),
  );
  const visible = titles.slice(firstRow * lanes, lastRow * lanes);
  const firstVisible = Math.max(0, Math.floor(size.top / rowHeight)) * lanes;
  const lastVisible = Math.min(
    titles.length,
    Math.ceil((size.top + size.height) / rowHeight) * lanes,
  );
  const tabTarget =
    focused >= firstVisible && focused < lastVisible
      ? focused
      : Math.min(firstVisible, titles.length - 1);
  const visibleKey = visible.map((title) => title.key).join(",");
  useEffect(() => {
    onVisibleKeys?.(visibleKey ? visibleKey.split(",") : []);
  }, [visibleKey, onVisibleKeys]);
  const nearEnd = size.top + size.height >= rowCount * rowHeight - rowHeight * 2;
  useEffect(() => {
    if (nearEnd && hasMore && !loading && titles.length && requested.current !== page) {
      requested.current = page;
      onLoadMore?.();
    }
  }, [nearEnd, hasMore, loading, page, titles.length, onLoadMore]);
  const moveFocus = (index: number) => {
    const next = Math.max(0, Math.min(titles.length - 1, index));
    setFocused(next);
    const el = viewport.current;
    if (!el) return;
    const surface = scrollParent.current;
    const scrollTop = surface ? surface.scrollTop : window.scrollY;
    const edge = surface ? surface.getBoundingClientRect().top + surface.clientTop : 0;
    const origin = el.getBoundingClientRect().top - edge + scrollTop;
    const top = origin + Math.floor(next / lanes) * rowHeight;
    let position = scrollTop;
    if (top < scrollTop) position = top;
    else if (top + rowHeight > scrollTop + size.height) position = top + rowHeight - size.height;
    if (surface) surface.scrollTop = position;
    else window.scrollTo(0, position);
    measureView.current?.();
    requestAnimationFrame(() =>
      el
        .querySelector<HTMLButtonElement>(`[data-catalog-index="${next}"]`)
        ?.focus({ preventScroll: true }),
    );
  };
  const toggle = (key: string) =>
    setSelected((prev) => {
      const next = new Set(prev);
      if (next.has(key)) next.delete(key);
      else next.add(key);
      return next;
    });
  const showYear = columns.includes("year");
  const showRating = columns.includes("rating");
  const showRuntime = columns.includes("runtime");
  const showGenres = columns.includes("genres");
  const listColsStyle = {
    "--catalogue-data-cols": [
      "minmax(10rem, 1.8fr)",
      showYear ? "4.5rem" : "",
      showRating ? "5.5rem" : "",
      showRuntime ? "5.25rem" : "",
      showGenres ? "minmax(8rem, 1.2fr)" : "",
    ]
      .filter(Boolean)
      .join(" "),
  } as CSSProperties;
  const selectable = Boolean(onBulkWatchlist || renderSelectionAction);
  const hasSelection = selected.size > 0;
  const selecting = hasSelection || (list && selectionMode);
  const showCheckboxes = selectable && (!list || selecting);
  const selectLoaded = () => setSelected(new Set(titles.map((title) => title.key)));
  useLayoutEffect(() => {
    if (!selectionControlRef) return;
    selectionControlRef.current = {
      selectLoaded,
      enterSelectionMode: () => setSelectionMode(true),
    };
    return () => {
      selectionControlRef.current = null;
    };
  });
  const selectedTitles = useMemo(() => {
    if (!selected.size) return [];
    const byKey = new Map(titles.map((title) => [title.key, title]));
    return [...selected].map((key) => byKey.get(key) ?? ({ key, title: key } as CatalogueCard));
  }, [selected, titles]); // i18n: memo holds no copy
  const clearSelection = () => {
    setSelected(new Set());
    setSelectionMode(false);
    setSelectionOpen(false);
  };
  const closeSelectionMenu = () => {
    setSelectionOpen(false);
    selectionTrigger.current?.focus();
  };
  const menu = Boolean(toolbarTarget);
  const selectionActions = selecting ? (
    <>
      {list ? (
        <SelectionAction
          menu={menu}
          disabled={writing}
          onClick={() => {
            if (menu) closeSelectionMenu();
            selectLoaded();
          }}
        >
          {menu && <ListChecks size={14} className="shrink-0" aria-hidden />}
          {t("Select loaded titles")}
        </SelectionAction>
      ) : null}
      {hasSelection && onBulkWatchlist ? (
        <SelectionAction
          menu={menu}
          disabled={writing}
          onClick={async () => {
            if (menu) closeSelectionMenu();
            setWriting(true);
            setBulkError(false);
            try {
              await onBulkWatchlist([...selected]);
              clearSelection();
            } catch {
              setBulkError(true);
            } finally {
              setWriting(false);
            }
          }}
        >
          {menu && <Bookmark size={14} className="shrink-0" aria-hidden />}
          {t("Add to Watchlist")}
        </SelectionAction>
      ) : null}
      {hasSelection ? renderSelectionAction?.(selectedTitles, clearSelection, writing, menu) : null}
      {menu && <div role="separator" className="my-1 border-t border-border" />}
      <SelectionAction
        menu={menu}
        variant="ghost"
        onClick={() => {
          if (menu) closeSelectionMenu();
          clearSelection();
        }}
      >
        {menu && <X size={14} className="shrink-0" aria-hidden />}
        {t("Clear selection")}
      </SelectionAction>
    </>
  ) : null;
  const selectedLabel = tn(selected.size, "{count} selected", "{count} selected");
  const selectionMenuKeys = (event: KeyboardEvent<HTMLDivElement>) => {
    if (!event.currentTarget.contains(event.target as Node)) return;
    if (event.key === "Escape" || event.key === "Tab") {
      closeSelectionMenu();
      if (event.key === "Escape") event.stopPropagation();
      return;
    }
    if (!["ArrowUp", "ArrowDown", "Home", "End"].includes(event.key)) return;
    event.preventDefault();
    const items = Array.from(
      event.currentTarget.querySelectorAll<HTMLButtonElement>('[role="menuitem"]:not(:disabled)'),
    );
    const current = items.indexOf(document.activeElement as HTMLButtonElement);
    const next =
      event.key === "Home"
        ? 0
        : event.key === "End"
          ? items.length - 1
          : (current + (event.key === "ArrowDown" ? 1 : -1) + items.length) % items.length;
    items[next]?.focus();
  };
  const selectionMenu = (
    <Popover
      open={selectionOpen && selecting}
      onOpenChange={setSelectionOpen}
      align="end"
      side="bottom"
      className="w-max max-w-[min(18rem,calc(100vw-1rem))] p-1"
      trigger={
        <CatalogToolbarAction
          ref={selectionTrigger}
          type="button"
          variant="outline"
          collapse="select"
          label={selecting ? selectedLabel : t("Select")}
          icon={selecting ? formatNumber(selected.size) : <ListChecks size={14} />}
          aria-haspopup={selecting ? "menu" : undefined}
          aria-expanded={selecting ? selectionOpen : undefined}
          onClick={() => (selecting ? setSelectionOpen(!selectionOpen) : setSelectionMode(true))}
        >
          {list ? (
            <span className="grid [font-variant-numeric:tabular-nums]">
              <span aria-hidden className="invisible col-start-1 row-start-1">
                {t("Select")}
              </span>
              <span aria-hidden className="invisible col-start-1 row-start-1">
                {tn(0, "{count} selected", "{count} selected")}
              </span>
              <span aria-hidden className="invisible col-start-1 row-start-1">
                {tn(1, "{count} selected", "{count} selected")}
              </span>
              <span aria-hidden className="invisible col-start-1 row-start-1">
                {tn(titles.length, "{count} selected", "{count} selected")}
              </span>
              <span className="col-start-1 row-start-1">
                {selecting ? selectedLabel : t("Select")}
              </span>
            </span>
          ) : (
            selectedLabel
          )}
          <ChevronDown
            size={13}
            className={selecting ? "text-fg-subtle" : "invisible"}
            aria-hidden
          />
        </CatalogToolbarAction>
      }
    >
      <div
        ref={focusFirstSelectionAction}
        role="menu"
        aria-label={selectedLabel}
        onKeyDown={selectionMenuKeys}
      >
        {selectionActions}
      </div>
    </Popover>
  );
  const columnsButton = (
    <Button
      size="sm"
      variant="outline"
      className={menu ? "catalog-list-action catalog-narrow-action px-2" : "ms-auto"}
      aria-label={t("Columns")}
      aria-haspopup="dialog"
      aria-expanded={columnsOpen}
      onClick={() => setColumnsOpen(!columnsOpen)}
    >
      {menu && <Columns3 size={14} className="catalog-narrow-icon" aria-hidden />}
      <span>{t("Columns")}</span>
      <ChevronDown size={13} className="text-fg-subtle" aria-hidden />
    </Button>
  );
  const resultOptions = (
    <div className={`catalogue-result-options${toolbarTarget ? " in-toolbar" : ""}`}>
      {selectable && titles.length ? (
        <>
          {list ? (
            menu ? (
              !hideIdleSelect || selecting ? (
                selectionMenu
              ) : null
            ) : (
              <Button
                size="sm"
                variant="outline"
                aria-pressed={selecting}
                onClick={() => (selecting ? clearSelection() : setSelectionMode(true))}
              >
                {t("Select")}
              </Button>
            )
          ) : !(toolbarTarget && hideIdleSelect) ? (
            <Button
              size="sm"
              variant={toolbarTarget ? "outline" : "ghost"}
              aria-label={t("Select loaded titles")}
              title={toolbarTarget ? t("Select loaded titles") : undefined}
              onClick={selectLoaded}
            >
              {toolbarTarget ? t("Select") : t("Select loaded titles")}
            </Button>
          ) : null}
          {selecting &&
            (menu ? (
              !list && selectionMenu
            ) : (
              <>
                <span role="status">{selectedLabel}</span>
                {selectionActions}
              </>
            ))}
        </>
      ) : null}
      {list && (
        <div className="hidden md:contents">
          <Popover
            open={columnsOpen}
            onOpenChange={setColumnsOpen}
            align="end"
            trigger={
              menu ? (
                <CatalogToolbarTooltip label={t("Columns")} className="catalog-narrow-tooltip">
                  {columnsButton}
                </CatalogToolbarTooltip>
              ) : (
                columnsButton
              )
            }
          >
            <div className="grid gap-2 p-3 text-sm">
              {LIST_COLUMNS.map((column) => (
                <label key={column} className="flex items-center gap-2">
                  <Checkbox
                    checked={columns.includes(column)}
                    autoFocus={column === LIST_COLUMNS[0]}
                    onChange={() =>
                      setColumns((prev) =>
                        prev.includes(column)
                          ? prev.filter((v) => v !== column)
                          : LIST_COLUMNS.filter((c) => c === column || prev.includes(c)),
                      )
                    }
                  />
                  {column === "year"
                    ? t("Year")
                    : column === "rating"
                      ? t("Rating")
                      : column === "runtime"
                        ? t("Runtime")
                        : t("Genres")}
                </label>
              ))}
            </div>
          </Popover>
        </div>
      )}
    </div>
  );
  return (
    <div className="catalogue-result-browser" style={list ? listColsStyle : undefined}>
      {toolbarTarget ? createPortal(resultOptions, toolbarTarget) : resultOptions}
      {bulkError && <p role="alert">{t("Some watchlists could not be updated. Try again.")}</p>}
      {list && titles.length > 0 && (
        <div className="catalogue-list-header" role="row">
          {showCheckboxes && <span className="catalogue-list-select-spacer" aria-hidden />}
          <div className="catalogue-list-header-open">
            <span aria-hidden />
            <div className="catalogue-list-header-cols">
              <span role="columnheader">{t("Title")}</span>
              {showYear && <span role="columnheader">{t("Year")}</span>}
              {showRating && <span role="columnheader">{t("Rating")}</span>}
              {showRuntime && <span role="columnheader">{t("Runtime")}</span>}
              {showGenres && <span role="columnheader">{t("Genres")}</span>}
            </div>
          </div>
          {renderAction && <span className="catalogue-list-action-spacer" aria-hidden />}
        </div>
      )}
      <div
        className={`catalogue-result-viewport ${list ? "is-list" : "is-grid"} ${hasSelection ? "has-selection" : ""}`}
        ref={viewport}
        aria-label={t("Catalog titles")}
        onKeyDown={(event) => {
          if (
            !(event.target instanceof HTMLElement) ||
            !event.target.hasAttribute("data-catalog-index")
          )
            return;
          const delta =
            event.key === "ArrowDown"
              ? lanes
              : event.key === "ArrowUp"
                ? -lanes
                : event.key === "ArrowRight"
                  ? 1
                  : event.key === "ArrowLeft"
                    ? -1
                    : 0;
          if (delta) {
            event.preventDefault();
            moveFocus(focused + delta);
          }
          if (event.key === "Home") {
            event.preventDefault();
            moveFocus(0);
          }
          if (event.key === "End") {
            event.preventDefault();
            moveFocus(titles.length - 1);
          }
        }}
      >
        <div className="catalogue-result-window" style={{ height: rowCount * rowHeight }}>
          {visible.map((title, offset) => {
            const index = firstRow * lanes + offset;
            const isSelected = selected.has(title.key);
            return (
              <article
                className={`catalogue-result-card ${isSelected ? "is-selected" : ""}`}
                key={title.key}
                style={{
                  top: Math.floor(index / lanes) * rowHeight,
                  left: `${((index % lanes) * 100) / lanes}%`,
                  width: `${100 / lanes}%`,
                  height: rowHeight,
                }}
              >
                {showCheckboxes && (
                  <label className="catalogue-result-select">
                    <Checkbox
                      checked={isSelected}
                      onChange={() => toggle(title.key)}
                      aria-label={t("Select {title}", { title: title.title })}
                    />
                  </label>
                )}
                <CatalogueResultOpen
                  item={title}
                  poster={list ? title.poster : sizedPoster(title.poster, posterWidth)}
                  list={list}
                  showYear={showYear}
                  showRating={showRating}
                  showRuntime={showRuntime}
                  showGenres={showGenres}
                  data-catalog-index={index}
                  tabIndex={index === tabTarget ? 0 : -1}
                  onFocus={() => setFocused(index)}
                  onClick={() => onInspect(title.key)}
                  aria-label={t("Inspect {title}", { title: title.title })}
                />
                {renderAction && (
                  <div className="catalogue-result-action">{renderAction(title.key)}</div>
                )}
              </article>
            );
          })}
        </div>
        {hasMore && (
          <Button variant="outline" disabled={loading} onClick={onLoadMore}>
            {loading ? t("Loading titles…") : t("Load more")}
          </Button>
        )}
      </div>
    </div>
  );
}
