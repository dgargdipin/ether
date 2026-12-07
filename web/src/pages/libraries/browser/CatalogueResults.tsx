import { Button, Checkbox } from "@braedonsaunders/appkit-ui";
import {
  useEffect,
  useLayoutEffect,
  useMemo,
  useRef,
  useState,
  type CSSProperties,
  type ReactNode,
} from "react";
import { Artwork } from "../../../components/Artwork";
import type { TitleCard } from "../../../lib/contract";
import { fixed } from "../../../lib/format";
import { t, tn } from "../../../i18n";
import "./CatalogueResults.css";

export type CatalogueCard = Pick<
  TitleCard,
  "key" | "title" | "poster" | "year" | "rating" | "runtimeMinutes" | "genres" | "summary"
> & { caption?: string };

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
  onBulkWatchlist?: (keys: string[]) => Promise<void>;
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
  onBulkWatchlist,
}: CatalogueResultsProps) {
  const [pages, setPages] = useState<{ key: string; pages: Record<number, CatalogueCard[]> }>({
    key: queryKey,
    pages: {},
  });
  const viewport = useRef<HTMLDivElement>(null);
  const scrollParent = useRef<HTMLElement | null>(null);
  const measureView = useRef<(() => void) | null>(null);
  const [size, setSize] = useState({ width: 900, height: 640, top: 0 });
  const [selected, setSelected] = useState<Set<string>>(new Set());
  const [focused, setFocused] = useState(0);
  const [columns, setColumns] = useState<string[]>([...LIST_COLUMNS]);
  const [writing, setWriting] = useState(false);
  const [bulkError, setBulkError] = useState(false);
  const [peek, setPeek] = useState<string | null>(null);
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
    setFocused(0);
    setPeek(null);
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
        height: (surface ? surface.clientHeight : window.innerHeight) || 640,
        top: edge - el.getBoundingClientRect().top,
      };
      setSize((prev) =>
        prev.width === next.width && prev.height === next.height && prev.top === next.top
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
  const rowHeight = list ? 84 : Math.round((size.width / lanes - 16) * 1.5) + 114;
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
      showRating ? "4.5rem" : "",
      showRuntime ? "5.25rem" : "",
      showGenres ? "minmax(8rem, 1.2fr)" : "",
    ]
      .filter(Boolean)
      .join(" "),
  } as CSSProperties;
  const hasSelection = selected.size > 0;
  return (
    <div className="catalogue-result-browser" style={list ? listColsStyle : undefined}>
      <div className="catalogue-result-options">
        {onBulkWatchlist ? (
          <>
            {!!selected.size && (
              <span role="status">{tn(selected.size, "{count} selected", "{count} selected")}</span>
            )}
            <Button
              size="sm"
              variant="ghost"
              disabled={!titles.length}
              onClick={() => setSelected(new Set(titles.map((title) => title.key)))}
            >
              {t("Select loaded titles")}
            </Button>
            {!!selected.size && (
              <>
                <Button
                  size="sm"
                  variant="outline"
                  disabled={writing}
                  onClick={async () => {
                    setWriting(true);
                    setBulkError(false);
                    try {
                      await onBulkWatchlist([...selected]);
                      setSelected(new Set());
                    } catch {
                      setBulkError(true);
                    } finally {
                      setWriting(false);
                    }
                  }}
                >
                  {t("Add to Watchlist")}
                </Button>
                <Button size="sm" variant="ghost" onClick={() => setSelected(new Set())}>
                  {t("Clear selection")}
                </Button>
              </>
            )}
          </>
        ) : null}
        {list && (
          <details className="catalogue-columns">
            <summary>{t("Columns")}</summary>
            <div>
              {LIST_COLUMNS.map((column) => (
                <label key={column}>
                  <Checkbox
                    checked={columns.includes(column)}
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
          </details>
        )}
      </div>
      {bulkError && <p role="alert">{t("Some watchlists could not be updated. Try again.")}</p>}
      {list && titles.length > 0 && (
        <div className="catalogue-list-header" role="row">
          {onBulkWatchlist && <span className="catalogue-list-select-spacer" aria-hidden />}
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
                onMouseEnter={() => setPeek(title.key)}
                onMouseLeave={() => setPeek(null)}
              >
                {onBulkWatchlist && (
                  <label className="catalogue-result-select">
                    <Checkbox
                      checked={isSelected}
                      onChange={() => toggle(title.key)}
                      aria-label={t("Select {title}", { title: title.title })}
                    />
                  </label>
                )}
                <button
                  className="catalogue-result-open"
                  data-catalog-index={index}
                  tabIndex={index === tabTarget ? 0 : -1}
                  onFocus={() => {
                    setFocused(index);
                    setPeek(title.key);
                  }}
                  onBlur={() => setPeek(null)}
                  onClick={() => onInspect(title.key)}
                  aria-label={t("Inspect {title}", { title: title.title })}
                >
                  <Artwork
                    src={title.poster}
                    alt=""
                    title={title.title}
                    className="catalogue-result-artwork"
                  />
                  <div className="catalogue-result-copy">
                    <h4>{title.title}</h4>
                    {(!list || showYear) && (
                      <span className="catalogue-col-num">
                        {title.caption ?? (title.year || t("Year unknown"))}
                      </span>
                    )}
                    {list
                      ? showRating && (
                          <span className="catalogue-col-num">
                            {title.rating ? `★ ${fixed(title.rating, 1)}` : "—"}
                          </span>
                        )
                      : !!title.rating && <span> ★ {fixed(title.rating, 1)}</span>}
                    {list && showRuntime && (
                      <span className="catalogue-col-num">
                        {title.runtimeMinutes
                          ? t("{minutes} min", { minutes: title.runtimeMinutes })
                          : "—"}
                      </span>
                    )}
                    {list && showGenres && (
                      <span className="catalogue-result-genres">
                        {title.genres?.length ? title.genres.join(" · ") : "—"}
                      </span>
                    )}
                  </div>
                </button>
                {renderAction && (
                  <div className="catalogue-result-action">{renderAction(title.key)}</div>
                )}
                {peek === title.key && title.summary && (
                  <div className="catalogue-result-peek">
                    <strong>{title.title}</strong>
                    <p>{title.summary}</p>
                    <span>{title.genres?.join(" · ")}</span>
                  </div>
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
