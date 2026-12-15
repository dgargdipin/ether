import { screenLabel } from "../../lib/screen";
import { Badge, Select, cn } from "@braedonsaunders/appkit-ui";
import { CheckCircle2, Clock, PlayCircle, Users } from "lucide-react";
import type { ReactNode } from "react";
import { ErrorPanel, LoadingRows } from "../../components/feedback";
import { Kpi, KpiRow } from "../../components/Kpi";
import { LiveChannelArtwork } from "../../components/SessionArtwork";
import { fixed, formatNumber, formatPercent } from "../../lib/format";
import { LiveProvider } from "./LiveProvider";
import { channelLabel } from "../../lib/health";
import {
  DASH,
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
import { viewerLabel, type HistoryTotals, type Play, type ViewingFilter } from "./types";

/** Period, viewer and year-in-review filters shared by viewing reports. */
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
  // Keep an active year selectable even if its plays have since been removed.
  const yearOptions =
    value.year && !years.includes(value.year) ? [...years, value.year].sort().reverse() : years;
  return (
    <div
      className={cn("flex items-center gap-2", compact ? "shrink-0 flex-nowrap" : "flex-wrap")}
      role="group"
      aria-label={t("Filters")}
    >
      {!value.year && (
        <Select
          aria-label={t("Period")}
          className="h-8 w-40 text-sm"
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
        className="h-8 w-44 text-sm"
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
        className="h-8 w-40 text-sm"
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
    case "transcode":
      return t("Video converted");
    default:
      return p.decision;
  }
}

function statusCell(p: Play) {
  return (
    <div className="space-y-1">
      <div className="flex flex-wrap gap-1">
        {isLivePlay(p) ? <Badge variant="info">{t("Live TV")}</Badge> : null}
        {p.failedStart ? (
          <Badge variant="destructive">{t("Never started")}</Badge>
        ) : (
          <Badge variant={p.completed ? "success" : "secondary"}>
            {p.completed ? t("Completed") : p.ended ? t("Ended") : t("Last observed")}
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

/** Recorded plays for the selected period and viewer. */
export function PlayHistory({
  toolbar,
  history,
  query,
  totals,
  error,
  onRetry,
}: {
  toolbar: ReactNode;
  history: Play[] | undefined;
  query: string;
  totals: HistoryTotals | undefined;
  error: unknown;
  onRetry: () => void;
}) {
  const [playId, openPlay] = usePlayParam();
  const drawer = <PlayDrawer id={playId} onClose={() => openPlay(null)} />;
  if (error && !history)
    return (
      <>
        {toolbar}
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
      {toolbar}
      {!history ? (
        <LoadingRows rows={4} />
      ) : (
        <ActivityTable
          rows={history}
          rowKey={(p) => p.id}
          pageSize={20}
          onRowClick={(p) => openPlay(p.id)}
          empty={query ? t("No matches for “{query}”", { query }) : t("No plays yet")}
          defaultSort={{ key: "started", dir: "desc" }}
          labels={pagedTableLabels()}
          columns={[
            {
              key: "title",
              header: t("Title / viewer"),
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
                        <p className="truncate font-medium text-fg">{channel}</p>
                        <p className="truncate text-xs text-fg-muted">{sub}</p>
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
                const connection = viewerConnectionFallback(p.qualityFallback);
                return (
                  <>
                    <p className="font-medium text-fg">{p.title}</p>
                    <p className="text-xs text-fg-muted">{p.username || t("Unknown viewer")}</p>
                    {connection ? <p className="text-xs text-fg-muted">{connection}</p> : null}
                  </>
                );
              },
            },
            {
              key: "started",
              header: t("Started"),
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
              cell: (p) => (
                <>
                  {p.device || p.platform || t("Unknown")}
                  <span className="block text-xs text-fg-muted">{deliveryLabel(p)}</span>
                  {p.screen ? (
                    <span className="block text-xs text-fg-muted">{screenLabel(p.screen)}</span>
                  ) : null}
                </>
              ),
            },
            {
              key: "startMs",
              header: (
                <span title={t("Time from pressing Play to the first picture")}>
                  {tc("playback start duration", "Start")}
                </span>
              ),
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
              align: "right",
              sortValue: (p) => p.watchedMs,
              cell: (p) => formatViewingTime(p.watchedMs),
            },
            { key: "status", header: t("Status"), cell: statusCell },
          ]}
        />
      )}
      {drawer}
    </>
  );
}
