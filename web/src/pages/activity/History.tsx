import { Badge, Button, Select, cn } from "@braedonsaunders/appkit-ui";
import {
  ArrowDown,
  ArrowUp,
  CheckCircle2,
  Clock,
  PlayCircle,
  SlidersHorizontal,
  Users,
} from "lucide-react";
import { useState, type ReactNode, type Ref } from "react";
import { Drawer } from "../../components/Drawer";
import { ErrorPanel, LoadingRows } from "../../components/feedback";
import type { PagedTableSort } from "../../components/PagedTable";
import { useMediaQuery } from "../../lib/hooks";
import { ActivitySearch } from "./ActivitySearch";
import { Kpi, KpiRow } from "../../components/Kpi";
import { LiveChannelArtwork } from "../../components/SessionArtwork";
import { fixed, formatNumber, formatPercent } from "../../lib/format";
import { useTitle } from "../../lib/titles";
import { LiveProvider } from "./LiveProvider";
import { channelLabel } from "../../lib/health";
import {
  DASH,
  activityMediaSubtitle,
  failedReason,
  formatSeconds,
  formatViewingTime,
  startTone,
} from "./experience-format";
import { getLocale, t, tc, tn } from "../../i18n";
import { pagedTableLabels } from "../../i18n/appkit-labels";
import type { EtherUser } from "../../lib/types";
import { PlayDrawer, usePlayParam } from "./PlayDrawer";
import { viewerConnectionFallback } from "../../lib/quality-fallback";
import { ActivityTable } from "./ActivityTable";
import { ToneValue } from "./ExperienceDrawer";
import {
  audioEffectsLabel,
  mp4InterleaveRemuxLabel,
  viewerLabel,
  type HistoryTotals,
  type Play,
  type ViewingFilter,
} from "./types";

/** Period, viewer and year-in-review filters shared by viewing reports. */
function ViewingFilterFields({
  value,
  onChange,
  viewers,
  years,
  stacked = false,
}: {
  value: ViewingFilter;
  onChange: (next: ViewingFilter) => void;
  viewers: EtherUser[];
  years: string[];
  stacked?: boolean;
}) {
  // Keep an active year selectable even if its plays have since been removed.
  const yearOptions =
    value.year && !years.includes(value.year) ? [...years, value.year].sort().reverse() : years;
  if (stacked) {
    return (
      <div className="space-y-4">
        {!value.year && (
          <label className="block space-y-1.5">
            <span className="text-xs font-medium text-fg-muted">{t("Period")}</span>
            <Select
              aria-label={t("Period")}
              className="h-10 w-full text-sm"
              value={value.days}
              onChange={(e) => onChange({ ...value, days: e.target.value })}
            >
              {[7, 30, 90, 365].map((n) => (
                <option key={n} value={String(n)}>
                  {tn(n, "Last {count} day", "Last {count} days")}
                </option>
              ))}
            </Select>
          </label>
        )}
        <label className="block space-y-1.5">
          <span className="text-xs font-medium text-fg-muted">{t("Viewer")}</span>
          <Select
            aria-label={t("Viewer")}
            className="h-10 w-full text-sm"
            value={value.user}
            onChange={(e) => onChange({ ...value, user: e.target.value })}
          >
            <option value="">{t("Everyone")}</option>
            {viewers.map((v) => (
              <option key={v.id} value={String(v.id)}>
                {viewerLabel(v)}
              </option>
            ))}
          </Select>
        </label>
        <label className="block space-y-1.5">
          <span className="text-xs font-medium text-fg-muted">{t("Year in review")}</span>
          <Select
            aria-label={t("Year in review")}
            className="h-10 w-full text-sm"
            value={value.year}
            onChange={(e) => onChange({ ...value, year: e.target.value })}
          >
            <option value="">{t("Any year")}</option>
            {yearOptions.map((year) => (
              <option key={year} value={year}>
                {year}
              </option>
            ))}
          </Select>
        </label>
      </div>
    );
  }
  return (
    <>
      {!value.year && (
        <Select
          aria-label={t("Period")}
          className="h-8 text-sm sm:w-40"
          value={value.days}
          onChange={(e) => onChange({ ...value, days: e.target.value })}
        >
          {[7, 30, 90, 365].map((n) => (
            <option key={n} value={String(n)}>
              {tn(n, "Last {count} day", "Last {count} days")}
            </option>
          ))}
        </Select>
      )}
      <Select
        aria-label={t("Viewer")}
        className="h-8 text-sm sm:w-44"
        value={value.user}
        onChange={(e) => onChange({ ...value, user: e.target.value })}
      >
        <option value="">{t("Everyone")}</option>
        {viewers.map((v) => (
          <option key={v.id} value={String(v.id)}>
            {viewerLabel(v)}
          </option>
        ))}
      </Select>
      <Select
        aria-label={t("Year in review")}
        className="h-8 text-sm sm:w-40"
        value={value.year}
        onChange={(e) => onChange({ ...value, year: e.target.value })}
      >
        <option value="">{t("Any year")}</option>
        {yearOptions.map((year) => (
          <option key={year} value={year}>
            {year}
          </option>
        ))}
      </Select>
    </>
  );
}

export function ViewingFilters({
  value,
  onChange,
  viewers,
  years,
  compact = false,
}: {
  value: ViewingFilter;
  onChange: (next: ViewingFilter) => void;
  viewers: EtherUser[];
  years: string[];
  compact?: boolean;
}) {
  const isPhone = useMediaQuery("(max-width: 767px)");
  const [open, setOpen] = useState(false);
  const active = value.days !== "30" || value.user !== "" || value.year !== "";
  if (isPhone) {
    return (
      <>
        <Button
          type="button"
          size="sm"
          variant="outline"
          className={cn("h-9 shrink-0", active && "border-primary/40 bg-primary-subtle")}
          onClick={() => setOpen(true)}
        >
          <SlidersHorizontal size={14} aria-hidden />
          {t("Filter")}
        </Button>
        <Drawer
          open={open}
          onClose={() => setOpen(false)}
          size="sm"
          title={t("Filters")}
          footer={
            <div className="flex items-center justify-between gap-2">
              {active ? (
                <Button
                  size="sm"
                  variant="ghost"
                  onClick={() => onChange({ days: "30", user: "", year: "" })}
                >
                  {t("Reset")}
                </Button>
              ) : (
                <span />
              )}
              <Button size="sm" onClick={() => setOpen(false)}>
                {t("Done")}
              </Button>
            </div>
          }
        >
          <ViewingFilterFields
            stacked
            value={value}
            onChange={onChange}
            viewers={viewers}
            years={years}
          />
        </Drawer>
      </>
    );
  }
  return (
    <div
      className={cn(
        "flex items-center gap-2",
        compact ? "w-full flex-wrap md:w-auto md:shrink-0 md:flex-nowrap" : "flex-wrap",
      )}
      role="group"
      aria-label={t("Filters")}
    >
      <ViewingFilterFields value={value} onChange={onChange} viewers={viewers} years={years} />
    </div>
  );
}

const isLivePlay = (p: Play) => Boolean(p.channelId || p.channelName);

function playChannelTitle(p: Play): string {
  return (
    channelLabel({
      channelName: p.channelName ?? "",
      channelNumber: p.channelNumber ?? "",
    }) || p.title
  );
}

function deliveryLabel(p: Play): string {
  switch (p.deliveryKind) {
    case "direct-play":
      return t("Direct play");
    case "direct-stream":
      return t("Direct stream");
    case "audio-transcode":
      return t("Only audio converted");
    case "transcode": {
      const label = [t("Video converted")];
      if (p.deliveryHeight && p.deliveryHeight >= 2000) {
        label.push(t("4K"));
      } else if (p.deliveryHeight) {
        label.push(t("{height}p", { height: p.deliveryHeight }));
      }
      if (p.deliveryProcessor === "cpu") label.push(t("Software"));
      if (p.deliveryProcessor === "gpu") label.push(t("Hardware"));
      return label.join(" · ");
    }
    default:
      return p.decision;
  }
}

function softwareEncodeExplanation(p: Play): string | undefined {
  if (p.deliveryProcessor !== "cpu") return;
  switch (p.softwareEncodeReason) {
    case "unavailable":
      return t("Graphics processing was unavailable.");
    case "format":
      return t("The graphics processor could not convert video in this format.");
    case "busy":
      return t("The graphics processor was busy.");
    case "failed":
      return t("Graphics processing ran into a problem.");
    case "speed":
      return t("Graphics processing was too slow for smooth playback.");
  }
}

function statusCell(p: Play) {
  const openedPaused = p.attemptOutcome?.code === "opened_while_paused";
  return (
    <div className="space-y-1">
      <div className="flex flex-wrap gap-1">
        {isLivePlay(p) ? <Badge variant="info">{t("Live TV")}</Badge> : null}
        {p.failedStart ? (
          <Badge variant="destructive">{t("Never started")}</Badge>
        ) : (
          <Badge variant={p.completed ? "success" : "secondary"}>
            {p.completed
              ? t("Completed")
              : openedPaused
                ? t("Opened while paused")
                : p.ended
                  ? t("Ended")
                  : t("Last observed")}
          </Badge>
        )}
        {p.failovers ? (
          <Badge variant="warning">
            {tn(p.failovers, "{count} failover", "{count} failovers")}
          </Badge>
        ) : null}
      </div>
      {p.error || (p.failedStart && p.attemptOutcome?.state === "failed") ? (
        <p className="text-xs text-danger" title={p.error}>
          {failedReason(p.error, p.attemptOutcome)}
        </p>
      ) : null}
    </div>
  );
}

function sourceKindLabel(kind: Play["sourceKind"]): string {
  switch (kind) {
    case "usenet":
      return t("Usenet");
    case "torrent":
      return t("Torrent");
    default:
      return "";
  }
}

function RecordedTitle({ play }: { play: Play }) {
  const media = useTitle(play.pluginItem && play.ratingKey ? String(play.ratingKey) : undefined);
  const subtitle = media?.audiobookPart ? activityMediaSubtitle(media) : "";
  const connection = viewerConnectionFallback(play.qualityFallback);
  const source = sourceKindLabel(play.sourceKind);
  return (
    <>
      <p className="font-medium text-fg">
        <span>{media?.audiobookPart ? media.title : play.title}</span>
        {source ? (
          <Badge variant="secondary" className="ml-1.5 align-middle">
            {source}
          </Badge>
        ) : null}
      </p>
      {subtitle ? <p className="text-xs text-fg-muted">{subtitle}</p> : null}
      <p className="text-xs text-fg-muted">{play.username || t("Unknown viewer")}</p>
      {connection ? <p className="text-xs text-fg-muted">{connection}</p> : null}
    </>
  );
}

/** Recorded plays for the selected period and viewer. */
const DEFAULT_HISTORY_SORT: PagedTableSort = { key: "started", dir: "desc" };

export function PlayHistory({
  toolbar,
  filter,
  onFilterChange,
  viewers,
  years,
  searchDraft,
  history,
  query,
  totals,
  error,
  onRetry,
}: {
  toolbar: ReactNode;
  filter?: ViewingFilter;
  onFilterChange?: (next: ViewingFilter) => void;
  viewers?: EtherUser[];
  years?: string[];
  searchDraft?: Ref<string>;
  history: Play[] | undefined;
  query: string;
  totals: HistoryTotals | undefined;
  error: unknown;
  onRetry: () => void;
}) {
  const isPhone = useMediaQuery("(max-width: 767px)");
  const [filterOpen, setFilterOpen] = useState(false);
  const [sort, setSort] = useState<PagedTableSort | null>(DEFAULT_HISTORY_SORT);
  const [playId, openPlay] = usePlayParam();
  const drawer = <PlayDrawer id={playId} showReleaseAvailability onClose={() => openPlay(null)} />;

  const usePhoneToolbar = isPhone && Boolean(filter && onFilterChange);
  const phoneFilterActive = Boolean(
    filter &&
    (filter.days !== "30" ||
      filter.user !== "" ||
      filter.year !== "" ||
      sort?.key !== DEFAULT_HISTORY_SORT.key ||
      sort?.dir !== DEFAULT_HISTORY_SORT.dir),
  );
  const activeToolbar = usePhoneToolbar ? (
    <>
      <div className="flex flex-nowrap items-center gap-2">
        <ActivitySearch
          className="min-w-0 flex-1"
          label={t("Search play history")}
          placeholder={t("Search plays")}
          draftRef={searchDraft}
        />
        <Button
          type="button"
          size="sm"
          variant="outline"
          className={cn(
            "h-10 shrink-0",
            phoneFilterActive && "border-primary/40 bg-primary-subtle",
          )}
          onClick={() => setFilterOpen(true)}
        >
          <SlidersHorizontal size={14} aria-hidden />
          {t("Filter")}
        </Button>
      </div>
      <Drawer
        open={filterOpen}
        onClose={() => setFilterOpen(false)}
        size="sm"
        title={t("Filters")}
        footer={
          <div className="flex items-center justify-between gap-2">
            {phoneFilterActive ? (
              <Button
                size="sm"
                variant="ghost"
                onClick={() => {
                  onFilterChange?.({ days: "30", user: "", year: "" });
                  setSort(DEFAULT_HISTORY_SORT);
                }}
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
          {filter && onFilterChange ? (
            <ViewingFilterFields
              stacked
              value={filter}
              onChange={onFilterChange}
              viewers={viewers ?? []}
              years={years ?? []}
            />
          ) : null}
          <div className="space-y-1.5">
            <span className="text-xs font-medium text-fg-muted">{t("Sort by")}</span>
            <div className="flex items-center gap-2">
              <Select
                aria-label={t("Sort by")}
                className="h-10 min-w-0 flex-1 text-sm"
                value={sort?.key ?? DEFAULT_HISTORY_SORT.key}
                onChange={(e) =>
                  setSort({
                    key: e.target.value,
                    dir: sort?.dir ?? DEFAULT_HISTORY_SORT.dir,
                  })
                }
              >
                <option value="started">{t("Started")}</option>
                <option value="title">{t("Title / viewer")}</option>
                <option value="startMs">{tc("playback start duration", "Start")}</option>
                <option value="duration">{t("Viewing time")}</option>
              </Select>
              <Button
                type="button"
                variant="outline"
                size="icon"
                className="size-10 shrink-0"
                aria-label={t("Sort direction")}
                onClick={() =>
                  setSort((current) => ({
                    key: current?.key ?? DEFAULT_HISTORY_SORT.key,
                    dir: (current?.dir ?? DEFAULT_HISTORY_SORT.dir) === "asc" ? "desc" : "asc",
                  }))
                }
              >
                {(sort?.dir ?? DEFAULT_HISTORY_SORT.dir) === "asc" ? (
                  <ArrowUp size={15} />
                ) : (
                  <ArrowDown size={15} />
                )}
              </Button>
            </div>
          </div>
        </div>
      </Drawer>
    </>
  ) : (
    toolbar
  );

  if (error && !history)
    return (
      <>
        {activeToolbar}
        <ErrorPanel error={error} onRetry={onRetry} />
        {drawer}
      </>
    );
  return (
    <>
      <KpiRow>
        <Kpi
          wrap
          label={t("Plays")}
          value={totals ? formatNumber(totals.plays, 0) : DASH}
          icon={<PlayCircle size={18} />}
        />
        <Kpi
          wrap
          label={t("Viewers")}
          value={totals ? formatNumber(totals.uniqueViewers, 0) : DASH}
          icon={<Users size={18} />}
          tone="info"
        />
        <Kpi
          wrap
          label={t("Average session")}
          value={
            totals?.plays
              ? t("{minutes} min", { minutes: fixed(totals.watchedMs / totals.plays / 60000, 0) })
              : DASH
          }
          icon={<Clock size={18} />}
          tone="info"
        />
        <Kpi
          wrap
          label={t("Completion rate")}
          value={totals?.plays ? formatPercent(totals.completed / totals.plays) : DASH}
          icon={<CheckCircle2 size={18} />}
          tone="success"
        />
      </KpiRow>
      {activeToolbar}
      {!history ? (
        <LoadingRows rows={4} />
      ) : (
        <ActivityTable
          rows={history}
          rowKey={(p) => p.id}
          pageSize={20}
          onRowClick={(p) => openPlay(p.id)}
          empty={query ? t("No matches for “{query}”", { query }) : t("No plays yet")}
          defaultSort={DEFAULT_HISTORY_SORT}
          sort={usePhoneToolbar ? sort : undefined}
          onSortChange={usePhoneToolbar ? setSort : undefined}
          hideMobileControls={usePhoneToolbar}
          labels={pagedTableLabels()}
          columns={[
            {
              key: "title",
              header: t("Title / viewer"),
              mobileRole: "primary",
              sortValue: (p) => (isLivePlay(p) ? p.channelName || p.title : p.title),
              cell: (p) => {
                if (isLivePlay(p)) {
                  const channel = playChannelTitle(p);
                  const programme =
                    p.title && p.title !== p.channelName && p.title !== channel ? p.title : "";
                  const sub = [programme, p.username || t("Unknown viewer")]
                    .filter(Boolean)
                    .join(" · ");
                  return (
                    <div className="flex items-center gap-2.5">
                      <LiveChannelArtwork
                        channelId={p.channelId}
                        name={p.channelName || p.channelNumber || p.title}
                        className="size-8 shrink-0 rounded-md"
                        imgClassName="p-1"
                      />
                      <div className="min-w-0">
                        <p className="font-medium text-fg max-md:whitespace-normal max-md:break-words md:truncate">
                          {channel}
                        </p>
                        <p className="text-xs text-fg-muted max-md:whitespace-normal max-md:break-words md:truncate">
                          {sub}
                        </p>
                        {p.liveSourceName && (
                          <LiveProvider
                            provider={{
                              sourceName: p.liveSourceName,
                              loginLabel: p.liveLoginLabel,
                              loginNumber: p.liveLoginNumber,
                            }}
                          />
                        )}
                      </div>
                    </div>
                  );
                }
                return <RecordedTitle play={p} />;
              },
            },
            {
              key: "started",
              header: t("Started"),
              mobileRole: "meta",
              sortValue: (p) => p.started,
              cell: (p) => (
                <span className="whitespace-nowrap tabular-nums">
                  {new Date(p.started * 1000).toLocaleString(getLocale())}
                </span>
              ),
            },
            {
              key: "device",
              header: t("Device"),
              mobileRole: "meta",
              cell: (p) => {
                const explanation =
                  p.reasonKind === "mp4_interleave" && p.deliveryKind === "direct-stream"
                    ? mp4InterleaveRemuxLabel()
                    : softwareEncodeExplanation(p);
                return (
                  <>
                    {p.device || p.platform || t("Unknown")}
                    <span className="block text-xs text-fg-muted">{deliveryLabel(p)}</span>
                    {explanation && (
                      <span className="block text-xs text-fg-muted">{explanation}</span>
                    )}
                    {p.audioEffects ? (
                      <span className="block text-xs text-fg-muted">
                        {audioEffectsLabel(p.audioEffects)}
                      </span>
                    ) : null}
                    {p.deliveryKind !== "direct-play" &&
                    (p.transcodeNodeName || p.transcodeNodeId) ? (
                      <p className="text-xs text-fg-muted">
                        {t("Transcoded on {node}", {
                          node: (p.transcodeNodeName || p.transcodeNodeId)!,
                        })}
                      </p>
                    ) : null}
                  </>
                );
              },
            },
            {
              key: "startMs",
              header: (
                <span title={t("Time from pressing Play to the first picture")}>
                  {tc("playback start duration", "Start")}
                </span>
              ),
              mobileRole: "meta",
              mobileLabel: tc("playback start duration", "Start"),
              align: "right",
              sortValue: (p) => p.startMs,
              cell: (p) => (
                <span className="whitespace-nowrap">
                  <ToneValue
                    value={formatSeconds(p.startMs)}
                    tone={startTone(p.startMs)}
                    dot={false}
                  />
                </span>
              ),
            },
            {
              key: "duration",
              header: t("Viewing time"),
              mobileRole: "meta",
              align: "right",
              sortValue: (p) => p.watchedMs,
              cell: (p) => formatViewingTime(p.watchedMs),
            },
            { key: "status", header: t("Status"), mobileRole: "badge", cell: statusCell },
          ]}
        />
      )}
      {drawer}
    </>
  );
}
