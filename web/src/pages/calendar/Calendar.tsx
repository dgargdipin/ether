import { Button, Popover, buttonVariants, cn } from "@braedonsaunders/appkit-ui";
import {
  CalendarDays,
  ChevronLeft,
  ChevronRight,
  Clapperboard,
  Film,
  Keyboard,
  Layers,
  ListVideo,
  SlidersHorizontal,
  Sparkles,
  Tv,
  UserRound,
  Users,
} from "lucide-react";
import { useCallback, useEffect, useMemo, useState, type ReactNode } from "react";
import { Link, useNavigate, useParams, useSearchParams } from "react-router-dom";
import { Drawer } from "../../components/Drawer";
import { Segmented } from "../../components/fields";
import { ErrorPanel } from "../../components/feedback";
import { ToolbarPicker } from "../../components/ToolbarPicker";
import { Workspace } from "../../components/workspace";
import { t, tn } from "../../i18n";
import { usePageTitle } from "../../lib/document-title";
import { useAsync, useInterval, useMediaQuery } from "../../lib/hooks";
import { TitleInspector } from "../libraries/browser/TitleInspector";
import { AgendaView } from "./AgendaView";
import { DayList } from "./DayList";
import { MonthView } from "./MonthView";
import { EmptyNote, StateDot } from "./parts";
import { Spotlight } from "./Spotlight";
import { WeekView } from "./WeekView";
import {
  STATE_META,
  addDays,
  calendarApi,
  daysBetween,
  formatDay,
  groupByDay,
  localToday,
  periodRange,
  periodTitle,
  relativeDay,
  shiftAnchor,
  weekStartDay,
  type CalendarEntry,
  type CalendarViewer,
  type EntryState,
  type Filters,
  type MoviePolicy,
  type Types,
  type View,
} from "./model";

const VIEWS: View[] = ["month", "week", "agenda"];
const DATE = /^\d{4}-\d{2}-\d{2}$/;

function useWide(query = "(min-width: 640px)"): boolean {
  const get = () =>
    typeof window.matchMedia === "function" ? window.matchMedia(query).matches : true;
  const [wide, setWide] = useState(get);
  useEffect(() => {
    if (typeof window.matchMedia !== "function") return;
    const mq = window.matchMedia(query);
    const on = () => setWide(mq.matches);
    mq.addEventListener("change", on);
    return () => mq.removeEventListener("change", on);
  }, [query]);
  return wide;
}

/**
 * The release calendar: what the household follows, assembled by the server
 * from watch history, watchlists and Look Ahead collections, in month, week
 * and agenda views. The view lives in the path, the period and filters in
 * the query, so every calendar is a link.
 */
export default function Calendar() {
  const { view: rawView } = useParams();
  const navigate = useNavigate();
  const [params, setParams] = useSearchParams();
  const isPhone = useMediaQuery("(max-width: 767px)");
  const wide = useWide();
  const roomy = useWide("(min-width: 1280px)");
  const [filterOpen, setFilterOpen] = useState(false);
  const view: View = VIEWS.includes(rawView as View)
    ? (rawView as View)
    : wide
      ? "month"
      : "agenda";
  usePageTitle([
    t("Calendar"),
    view === "month" ? t("Month") : view === "week" ? t("Week") : t("Agenda"),
  ]);

  const [today, setToday] = useState(localToday);
  useInterval(() => setToday(localToday()), 60_000);

  const rawDate = params.get("date") ?? "";
  const anchor = DATE.test(rawDate) ? rawDate : today;
  const filters: Filters = {
    viewer: params.get("viewer") ?? "all",
    types: (["movie", "show"].includes(params.get("types") ?? "")
      ? params.get("types")
      : "all") as Types,
    movies: (["popular", "watchlist", "hidden"].includes(params.get("movies") ?? "")
      ? params.get("movies")
      : "foryou") as MoviePolicy,
  };
  const titleKey = params.get("title");

  const first = weekStartDay();
  const { from, to } = periodRange(view, anchor, first);

  const update = useCallback(
    (patch: Record<string, string | null>) => {
      setParams(
        (p) => {
          const next = new URLSearchParams(p);
          for (const [k, v] of Object.entries(patch)) {
            if (v === null || v === "") next.delete(k);
            else next.set(k, v);
          }
          return next;
        },
        { replace: "title" in patch ? false : true },
      );
    },
    [setParams],
  );

  const goView = useCallback(
    (v: View) => navigate({ pathname: `/calendar/${v}`, search: params.toString() }),
    [navigate, params],
  );
  const goDate = useCallback(
    (d: string) => update({ date: d === today ? null : d }),
    [update, today],
  );
  const step = useCallback(
    (dir: 1 | -1) => goDate(shiftAnchor(view, anchor, dir)),
    [goDate, view, anchor],
  );

  const filterKey = [filters.viewer, filters.types, filters.movies];
  const nextEnd = addDays(today, 13);
  const state = useAsync(
    (signal) => calendarApi.load(from, to, filters, signal),
    [today],
    JSON.stringify([from, to, ...filterKey]),
  );
  const upNext = useAsync(
    (signal) => calendarApi.load(today, nextEnd, filters, signal),
    [],
    JSON.stringify([today, nextEnd, ...filterKey]),
  );
  const data = state.error ? undefined : state.data;
  const nextData = upNext.error ? undefined : upNext.data;
  const warming = data?.warming || nextData?.warming;
  const mirrorIssue = [data?.mirror, nextData?.mirror].some(
    (mirror) => mirror?.outcome === "failed" || mirror?.outcome === "partial",
  );

  // Give the mirror time to finish between requests. Pause until both loads
  // settle, and leave a failed window for the owner to retry.
  useInterval(
    () => {
      if (!state.error) state.reloadIfIdle();
      if (!upNext.error) upNext.reloadIfIdle();
    },
    (warming || mirrorIssue) && !state.loading && !upNext.loading ? 30_000 : null,
  );

  // The roster is independent of the date and filters.
  const roster = data?.viewers ?? nextData?.viewers;
  const [lastRoster, setLastRoster] = useState<CalendarViewer[]>([]);
  useEffect(() => {
    if (roster) setLastRoster(roster);
  }, [roster]);
  const viewerList = roster ?? lastRoster;
  const viewers = useMemo(
    () => new Map<number, CalendarViewer>(viewerList.map((v) => [v.id, v])),
    [viewerList],
  );
  const byDay = useMemo(() => groupByDay(data?.entries ?? []), [data]);

  // Month keyboard focus: the anchor's day, or today when it is in view.
  const [focusDay, setFocusDay] = useState(anchor);
  const [selectedDay, setSelectedDay] = useState<string | null>(null);
  useEffect(() => {
    setFocusDay((d) => (d >= from && d <= to ? d : anchor >= from && anchor <= to ? anchor : from));
    setSelectedDay(null);
  }, [from, to, anchor]);

  const open = useCallback((e: CalendarEntry) => update({ title: e.open }), [update]);

  // Google-Calendar-style shortcuts.
  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (e.defaultPrevented || e.metaKey || e.ctrlKey || e.altKey || titleKey) return;
      const el = e.target as HTMLElement | null;
      if (el && (el.isContentEditable || /^(INPUT|TEXTAREA|SELECT)$/.test(el.tagName))) return;
      if (document.querySelector("[role=dialog]")) return;
      const k = e.key.toLowerCase();
      if (k === "j" || k === "n" || e.key === "PageDown") step(1);
      else if (k === "k" || k === "p" || e.key === "PageUp") step(-1);
      else if (k === "t") goDate(today);
      else if (k === "m") goView("month");
      else if (k === "w") goView("week");
      else if (k === "a") goView("agenda");
      else return;
      e.preventDefault();
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [step, goDate, goView, today, titleKey]);

  const isCurrent = anchor === today;
  const emptyHousehold = data && data.entries.length === 0 && data.shows === 0 && !data.warming;

  let body: ReactNode;
  if (state.error) {
    body = (
      <div className="p-6">
        <ErrorPanel error={state.error} onRetry={() => void state.reload()} />
      </div>
    );
  } else if (!data) {
    body = <Skeleton view={view} />;
  } else if (emptyHousehold && filters.viewer === "all" && filters.types === "all") {
    body = (
      <EmptyNote icon={<CalendarDays size={26} />} title={t("Nothing on the calendar yet")}>
        <div className="flex flex-wrap justify-center gap-2">
          <Link
            to="/collections/new"
            className={buttonVariants({ variant: "outline", size: "sm" })}
          >
            <Layers size={14} /> {t("Create a Look Ahead collection")}
          </Link>
          <Link to="/viewers" className={buttonVariants({ variant: "ghost", size: "sm" })}>
            <Users size={14} /> {t("See viewers")}
          </Link>
        </div>
      </EmptyNote>
    );
  } else if (view === "month") {
    body = (
      <>
        <MonthView
          from={from}
          month={anchor.slice(0, 7)}
          byDay={byDay}
          today={today}
          focusDay={focusDay}
          onFocusDay={(d, o) => {
            setFocusDay(d);
            if (o?.focus && (d < from || d > to)) goDate(d);
          }}
          selectedDay={selectedDay}
          onSelectDay={setSelectedDay}
          onOpen={open}
        />
        <Legend />
      </>
    );
  } else if (view === "week") {
    body = <WeekView from={from} byDay={byDay} today={today} viewers={viewers} onOpen={open} />;
  } else {
    body = (
      <AgendaView from={from} to={to} byDay={byDay} today={today} viewers={viewers} onOpen={open} />
    );
  }

  const viewerOptions = [
    {
      value: "all",
      label: t("Everyone"),
      icon: <Users size={14} />,
    },
    ...viewerList.map((v) => ({
      value: String(v.id),
      label: v.name,
      icon: <UserRound size={14} />,
      hint: v.owner ? t("Owner") : undefined,
    })),
  ];

  const dayEntries = selectedDay ? (byDay.get(selectedDay) ?? []) : [];
  const titleInspector = titleKey ? (
    <TitleInspector
      key={titleKey}
      titleKey={titleKey}
      onMatch={(key) => update({ title: key })}
      onClose={() => update({ title: null })}
    />
  ) : null;

  const spotlight = upNext.error ? (
    <div className="p-3">
      <ErrorPanel error={upNext.error} onRetry={() => void upNext.reload()} />
    </div>
  ) : nextData ? (
    <Spotlight
      entries={nextData.entries}
      today={today}
      viewers={viewers}
      onOpen={open}
      rail={roomy}
    />
  ) : null;

  return (
    <Workspace
      title={t("Calendar")}
      actions={
        <>
          <Segmented
            ariaLabel={t("Calendar view")}
            size="sm"
            value={view}
            onChange={goView}
            options={[
              { value: "month", label: t("Month") },
              { value: "week", label: t("Week") },
              { value: "agenda", label: t("Agenda") },
            ]}
          />
          <div className="hidden md:inline-flex">
            <ShortcutHelp />
          </div>
        </>
      }
    >
      <div className="workspace-scroll-pane flex min-w-0 flex-1 flex-col lg:min-h-0 lg:flex-row">
        <div className="app-scroll flex w-full min-w-0 flex-1 flex-col lg:min-h-0 lg:overflow-y-auto">
          {!roomy && !emptyHousehold ? spotlight : null}
          <div
            className={cn(
              "z-20 flex shrink-0 items-center border-b border-border bg-surface/95 px-3 py-2 backdrop-blur sm:px-5 lg:sticky lg:top-0",
              isPhone ? "flex-nowrap gap-1.5" : "flex-wrap gap-2",
            )}
          >
            <div
              className={cn(
                "mr-auto flex min-w-0 items-center",
                isPhone ? "flex-1 gap-0.5" : "gap-1",
              )}
            >
              <Button
                variant="ghost"
                size="sm"
                className={isPhone ? "px-1.5" : undefined}
                aria-label={t("Previous")}
                onClick={() => step(-1)}
              >
                <ChevronLeft size={16} />
              </Button>
              <Button
                variant="outline"
                size="sm"
                className={isPhone ? "px-2" : undefined}
                onClick={() => goDate(today)}
                disabled={isCurrent}
              >
                {t("Today")}
              </Button>
              <Button
                variant="ghost"
                size="sm"
                className={isPhone ? "px-1.5" : undefined}
                aria-label={t("Next")}
                onClick={() => step(1)}
              >
                <ChevronRight size={16} />
              </Button>
              <h2
                className={cn(
                  "min-w-0 font-semibold tracking-tight text-fg",
                  isPhone
                    ? "ml-1 text-sm leading-tight whitespace-normal"
                    : "ml-1.5 truncate text-base",
                )}
                aria-live="polite"
              >
                {periodTitle(view, anchor, first)}
              </h2>
              {state.loading && data ? (
                <span
                  className="ml-1.5 inline-flex size-3.5 shrink-0 animate-spin rounded-full border-2 border-primary/30 border-t-primary"
                  role="status"
                  aria-label={t("Updating…")}
                />
              ) : null}
            </div>
            {isPhone ? (
              <>
                <Button
                  type="button"
                  size="sm"
                  variant="outline"
                  className={cn(
                    "shrink-0",
                    (filters.viewer !== "all" ||
                      filters.types !== "all" ||
                      filters.movies !== "foryou") &&
                      "border-primary/40 bg-primary-subtle",
                  )}
                  onClick={() => setFilterOpen(true)}
                >
                  <SlidersHorizontal size={14} aria-hidden />
                  {t("Filter")}
                </Button>
                <Drawer
                  open={filterOpen}
                  onClose={() => setFilterOpen(false)}
                  size="sm"
                  title={t("Filters")}
                  footer={
                    <div className="flex items-center justify-between gap-2">
                      {filters.viewer !== "all" ||
                      filters.types !== "all" ||
                      filters.movies !== "foryou" ? (
                        <Button
                          size="sm"
                          variant="ghost"
                          onClick={() => update({ viewer: null, types: null, movies: null })}
                        >
                          {t("Reset")}
                        </Button>
                      ) : (
                        <span />
                      )}
                      <Button size="sm" onClick={() => setFilterOpen(false)}>
                        {t("Done")}
                      </Button>
                    </div>
                  }
                >
                  <div className="space-y-4">
                    <div className="space-y-1.5">
                      <span className="text-xs font-medium text-fg-muted">
                        {t("Whose calendar")}
                      </span>
                      <ToolbarPicker
                        ariaLabel={t("Whose calendar")}
                        value={filters.viewer}
                        onChange={(v) => update({ viewer: v === "all" ? null : v })}
                        options={viewerOptions}
                        className="w-full justify-between"
                        matchWidth
                      />
                    </div>
                    <div className="space-y-1.5">
                      <span className="text-xs font-medium text-fg-muted">{t("Show")}</span>
                      <ToolbarPicker
                        ariaLabel={t("Show")}
                        value={filters.types}
                        onChange={(v) => update({ types: v === "all" ? null : v })}
                        options={[
                          {
                            value: "all",
                            label: t("TV & movies"),
                            icon: <CalendarDays size={14} />,
                          },
                          { value: "show", label: t("TV only"), icon: <Tv size={14} /> },
                          { value: "movie", label: t("Movies only"), icon: <Film size={14} /> },
                        ]}
                        className="w-full justify-between"
                        matchWidth
                        searchable={false}
                      />
                    </div>
                    {filters.types !== "show" ? (
                      <div className="space-y-1.5">
                        <span className="text-xs font-medium text-fg-muted">
                          {t("Which movies")}
                        </span>
                        <ToolbarPicker
                          ariaLabel={t("Which movies")}
                          value={filters.movies}
                          onChange={(v) => update({ movies: v === "foryou" ? null : v })}
                          options={[
                            {
                              value: "foryou",
                              label: t("Movies for you"),
                              icon: <Sparkles size={14} />,
                              hint: t(
                                "Watchlists, Look Ahead collections and releases that match the household's taste",
                              ),
                            },
                            {
                              value: "popular",
                              label: t("Popular movies"),
                              icon: <Clapperboard size={14} />,
                              hint: t("The biggest releases, whatever anyone watches"),
                            },
                            {
                              value: "watchlist",
                              label: t("Watchlisted movies"),
                              icon: <ListVideo size={14} />,
                              hint: t("Only movies someone has on a watchlist"),
                            },
                            {
                              value: "hidden",
                              label: t("No movies"),
                              icon: <Film size={14} />,
                              hint: t("Episodes only"),
                            },
                          ]}
                          className="w-full justify-between"
                          matchWidth
                          searchable={false}
                        />
                      </div>
                    ) : null}
                  </div>
                </Drawer>
              </>
            ) : (
              <>
                <ToolbarPicker
                  ariaLabel={t("Whose calendar")}
                  value={filters.viewer}
                  onChange={(v) => update({ viewer: v === "all" ? null : v })}
                  options={viewerOptions}
                  iconOnly={!wide}
                  menuClassName="w-56 max-w-[calc(100vw-2rem)]"
                />
                <ToolbarPicker
                  ariaLabel={t("Show")}
                  value={filters.types}
                  onChange={(v) => update({ types: v === "all" ? null : v })}
                  options={[
                    { value: "all", label: t("TV & movies"), icon: <CalendarDays size={14} /> },
                    { value: "show", label: t("TV only"), icon: <Tv size={14} /> },
                    { value: "movie", label: t("Movies only"), icon: <Film size={14} /> },
                  ]}
                  iconOnly={!wide}
                  menuClassName="w-48 max-w-[calc(100vw-2rem)]"
                />
                {filters.types !== "show" ? (
                  <ToolbarPicker
                    ariaLabel={t("Which movies")}
                    value={filters.movies}
                    onChange={(v) => update({ movies: v === "foryou" ? null : v })}
                    options={[
                      {
                        value: "foryou",
                        label: t("Movies for you"),
                        icon: <Sparkles size={14} />,
                        hint: t(
                          "Watchlists, Look Ahead collections and releases that match the household's taste",
                        ),
                      },
                      {
                        value: "popular",
                        label: t("Popular movies"),
                        icon: <Clapperboard size={14} />,
                        hint: t("The biggest releases, whatever anyone watches"),
                      },
                      {
                        value: "watchlist",
                        label: t("Watchlisted movies"),
                        icon: <ListVideo size={14} />,
                        hint: t("Only movies someone has on a watchlist"),
                      },
                      {
                        value: "hidden",
                        label: t("No movies"),
                        icon: <Film size={14} />,
                        hint: t("Episodes only"),
                      },
                    ]}
                    iconOnly={!wide}
                    menuClassName="w-80 max-w-[calc(100vw-2rem)]"
                  />
                ) : null}
              </>
            )}
          </div>
          {mirrorIssue ? (
            <p
              className="shrink-0 border-b border-border bg-warning/10 px-3 py-2 text-xs text-warning sm:px-5"
              role="status"
            >
              {t("Some episode dates could not be updated. Ether will try again.")}
            </p>
          ) : warming ? (
            <p
              className="shrink-0 border-b border-border bg-info/10 px-3 py-2 text-xs text-info sm:px-5"
              role="status"
            >
              {t(
                "Ether is fetching upcoming episodes for the shows your household follows. New dates appear within a few minutes.",
              )}
            </p>
          ) : null}
          {data?.truncated ? (
            <p
              className="shrink-0 border-b border-border bg-warning/10 px-3 py-2 text-xs text-warning sm:px-5"
              role="status"
            >
              {t(
                "This period has more releases than the calendar shows at once. Narrow it with the filters above.",
              )}
            </p>
          ) : null}
          <div
            className={cn(
              "flex flex-1 flex-col transition-opacity",
              state.loading && data ? "opacity-70" : "",
            )}
          >
            {body}
          </div>
        </div>
        {roomy && spotlight && !emptyHousehold ? (
          <aside
            aria-label={t("Up next")}
            className="app-scroll w-80 shrink-0 overflow-y-auto border-l border-border"
          >
            {spotlight}
          </aside>
        ) : null}
      </div>
      {selectedDay && data ? (
        <Drawer
          open
          onClose={() => setSelectedDay(null)}
          title={formatDay.long(selectedDay)}
          description={
            Math.abs(daysBetween(today, selectedDay)) <= 1
              ? `${relativeDay(selectedDay, today)} · ${tn(dayEntries.length, "{count} release", "{count} releases")}`
              : tn(dayEntries.length, "{count} release", "{count} releases")
          }
          size="lg"
        >
          <DayList entries={dayEntries} today={today} viewers={viewers} onOpen={open} />
          {titleInspector}
        </Drawer>
      ) : (
        titleInspector
      )}
    </Workspace>
  );
}

function Legend() {
  const states: EntryState[] = ["available", "today", "upcoming", "unavailable"];
  return (
    <div className="flex shrink-0 flex-wrap items-center gap-x-4 gap-y-1 border-t border-border bg-surface px-3 py-2 sm:px-5">
      {states.map((s) => (
        <span
          key={s}
          className="flex items-center gap-1.5 text-[11px] text-fg-muted"
          title={STATE_META[s].hint}
        >
          <StateDot state={s} />
          {STATE_META[s].label}
        </span>
      ))}
      <span className="flex items-center gap-1.5 text-[11px] text-fg-muted">
        <span className="size-1.5 rounded-full bg-primary" aria-hidden /> {t("Premiere")}
      </span>
      <span className="flex items-center gap-1.5 text-[11px] text-fg-muted">
        <span className="size-1.5 rounded-full bg-danger" aria-hidden /> {t("Finale")}
      </span>
    </div>
  );
}

function ShortcutHelp() {
  const [open, setOpen] = useState(false);
  const rows: [string, string][] = [
    ["J / N", t("Next period")],
    ["K / P", t("Previous period")],
    ["T", t("Jump to today")],
    ["M · W · A", t("Month, week or agenda")],
    ["← ↑ → ↓", t("Move between days in the month")],
    ["Enter / Space", t("Open a day")],
  ];
  return (
    <Popover
      open={open}
      onOpenChange={setOpen}
      align="end"
      className="w-72 max-w-[calc(100vw-2rem)] p-3"
      trigger={
        <Button
          variant="ghost"
          size="sm"
          onClick={() => setOpen((o) => !o)}
          aria-label={t("Keyboard shortcuts")}
        >
          <Keyboard size={15} />
        </Button>
      }
    >
      <p className="mb-2 text-xs font-semibold uppercase tracking-wider text-fg-subtle">
        {t("Keyboard shortcuts")}
      </p>
      <dl className="space-y-1.5">
        {rows.map(([k, label]) => (
          <div key={k} className="flex items-center justify-between gap-3 text-sm">
            <dt className="text-fg-muted">{label}</dt>
            <dd>
              <kbd className="rounded border border-border bg-bg-subtle px-1.5 py-0.5 font-mono text-[11px] text-fg">
                {k}
              </kbd>
            </dd>
          </div>
        ))}
      </dl>
    </Popover>
  );
}

function Skeleton({ view }: { view: View }) {
  if (view === "month")
    return (
      <div
        className="grid flex-1 grid-cols-7 grid-rows-[repeat(6,minmax(7.75rem,1fr))] gap-px bg-border/60"
        aria-busy
        role="status"
        aria-label={t("Loading the calendar")}
      >
        {Array.from({ length: 42 }, (_, i) => (
          <div key={i} className="space-y-1.5 bg-bg p-1.5">
            <div className="h-4 w-5 animate-pulse rounded bg-surface-hover" />
            {i % 3 === 0 ? <div className="h-6 animate-pulse rounded-md bg-surface-hover" /> : null}
            {i % 5 === 0 ? <div className="h-6 animate-pulse rounded-md bg-surface-hover" /> : null}
          </div>
        ))}
      </div>
    );
  return (
    <div
      className="mx-auto w-full max-w-5xl space-y-3 p-5"
      aria-busy
      role="status"
      aria-label={t("Loading the calendar")}
    >
      {Array.from({ length: 6 }, (_, i) => (
        <div key={i} className="flex gap-3 rounded-xl bg-surface p-2.5 ring-1 ring-border">
          <div className="aspect-video w-32 shrink-0 animate-pulse rounded-lg bg-surface-hover sm:w-48" />
          <div className="flex-1 space-y-2 py-1">
            <div className="h-4 w-1/3 animate-pulse rounded bg-surface-hover" />
            <div className="h-3 w-1/2 animate-pulse rounded bg-surface-hover" />
          </div>
        </div>
      ))}
    </div>
  );
}
