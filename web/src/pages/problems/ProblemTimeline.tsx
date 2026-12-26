import { reportReasonLabel } from "../../lib/report-reasons";
import { Badge, cn } from "@braedonsaunders/appkit-ui";
import {
  Activity,
  AlertTriangle,
  ArrowUpRight,
  CheckCircle2,
  ChevronRight,
  Wrench,
} from "lucide-react";
import { useState } from "react";
import { Link } from "react-router-dom";
import { getLocale, localized, t, tn } from "../../i18n";
import { translateConfigMessage } from "../../lib/config-fields";
import { formatNumber } from "../../lib/format";
import {
  problemReason,
  problemText,
  timelineText,
  type ProblemLogLine,
  type TimelineEntry,
} from "../../lib/problems";

import { supportEvidenceText, supportOutcomeText } from "./supportEvidence";

const KIND_ICON = {
  occurrence: { Icon: AlertTriangle, tone: "text-warning" },
  event: { Icon: Activity, tone: "text-fg-subtle" },
  action: { Icon: Wrench, tone: "text-info" },
  recovery: { Icon: CheckCircle2, tone: "text-success" },
} as const;

const DETAIL_LABELS = localized<Record<string, string>>(() => ({
  activeConnections: t("Active connections"),
  activeStreams: t("Active streams"),
  activeTranscodes: t("Active transcodes"),
  artwork: t("Artwork"),
  backoffSec: t("Retry delay (seconds)"),
  budgetBytes: t("Budget (bytes)"),
  bufferMs: t("Time spent buffering (ms)"),
  bytes: t("Bytes"),
  channelId: t("Channel ID"),
  client: t("App"),
  "client.platform": t("Platform"),
  "client.product": t("App"),
  code: t("Code"),
  component: t("Component"),
  consecutiveFailures: t("Failures in a row"),
  damagePerHour: t("Video errors per hour"),
  dataAgeMs: t("Time since last data (ms)"),
  device: t("Device"),
  dialect: t("Database type"),
  durationMs: t("Duration (ms)"),
  error: t("Error"),
  event: t("Event"),
  exitReason: t("Why Ether stopped"),
  ffmpegArgs: t("Conversion command"),
  ffmpegError: t("Conversion error"),
  freeBytes: t("Free space (bytes)"),
  fromHWAccel: t("Previous hardware acceleration"),
  fromIndexer: t("Previous indexer"),
  fromStatus: t("Previous status"),
  hasBackup: t("Backup available"),
  indexer: t("Indexer"),
  interruptedPlays: t("Interrupted plays"),
  job: t("Job"),
  kind: t("Type"),
  lastError: t("Last error"),
  lastSeenMs: t("Last seen (ms)"),
  latencyMs: t("Response time (ms)"),
  limit: t("Limit"),
  maxConnections: t("Maximum connections"),
  maxKeyframeGapMs: t("Longest gap between keyframes (ms)"),
  memberCount: t("Members"),
  message: t("Message"),
  method: t("Method"),
  metric: t("Metric"),
  "network.location": t("Network"),
  note: t("Note"),
  outcome: t("Result"),
  path: t("Path"),
  percentUsed: t("Used (%)"),
  platform: t("Platform"),
  positionMs: t("Playback position (ms)"),
  reason: t("Reason"),
  reasonCode: t("Reason code"),
  reconnects: t("Reconnects"),
  releaseId: t("Release ID"),
  reportReason: t("Report reason"),
  resetsAt: t("Resets at"),
  restartedAt: t("Restarted at"),
  restarts: t("Restarts"),
  roles: t("Roles"),
  route: t("Request"),
  runId: t("Run ID"),
  sourceId: t("Source ID"),
  sourceKind: t("Source type"),
  sourceVideo: t("Source video"),
  stage: t("Stage"),
  staleHours: t("Hours since last update"),
  stallCount: t("Playback stalls"),
  stallsPerHour: t("Stalls per hour"),
  startSeconds: t("Time to start (seconds)"),
  status: t("Status"),
  statusCode: t("Response code"),
  "stream.bitrateKbps": t("Bitrate (kbps)"),
  "stream.delivery": t("Playback method"),
  summary: t("Summary"),
  titleKey: t("Title ID"),
  toEncoder: t("New encoder"),
  toIndexer: t("New indexer"),
  totalBytes: t("Total space (bytes)"),
  toStatus: t("New status"),
  transport: t("Transport"),
  used: t("Used"),
  version: t("Version"),
  viewer: t("Viewer"),
  waitedSeconds: t("Wait time (seconds)"),
  waitingReaders: t("Readers waiting"),
}));

/** Raw FFmpeg text: kept verbatim and monospaced so it can be copied. */
const TECHNICAL_DETAIL = new Set(["ffmpegArgs", "ffmpegError"]);

function detailLabel(key: string): string {
  const play = /^Play (\d+)$/.exec(key)?.[1];
  if (play) return t("Play {number}", { number: formatNumber(Number(play)) });
  return Object.hasOwn(DETAIL_LABELS, key) ? DETAIL_LABELS[key]! : t("Detail");
}

function levelVariant(level: string): "destructive" | "warning" | "info" | "secondary" {
  const v = level.toLowerCase();
  return v.startsWith("err")
    ? "destructive"
    : v.startsWith("warn")
      ? "warning"
      : v === "info"
        ? "info"
        : "secondary";
}

function when(at: string, withDate: boolean): string {
  const d = new Date(at);
  if (Number.isNaN(d.getTime())) return at;
  return withDate
    ? d.toLocaleString(getLocale(), { dateStyle: "medium", timeStyle: "medium" })
    : d.toLocaleTimeString(getLocale());
}

/** Merged occurrences, events and Ether's own actions, oldest first; saved log lines fold under each step. */
export function ProblemTimeline({
  entries,
  serverError,
}: {
  entries: TimelineEntry[];
  serverError: boolean;
}) {
  const ordered = [...entries].sort((a, b) => Date.parse(a.at) - Date.parse(b.at));
  if (!ordered.length) {
    return <p className="text-sm text-fg-muted">{t("Nothing recorded yet.")}</p>;
  }
  return (
    <ol aria-label={t("Timeline")} className="relative ml-2 space-y-4 border-l border-border pl-5">
      {ordered.map((entry, index) => {
        const prev = ordered[index - 1];
        const newDay =
          !prev || new Date(prev.at).toDateString() !== new Date(entry.at).toDateString();
        return (
          <TimelineStep
            key={`${entry.at}-${index}`}
            entry={entry}
            withDate={newDay}
            serverError={serverError}
          />
        );
      })}
    </ol>
  );
}

function TimelineStep({
  entry,
  withDate,
  serverError,
}: {
  entry: TimelineEntry;
  withDate: boolean;
  serverError: boolean;
}) {
  const [open, setOpen] = useState(false);
  const { Icon, tone } = KIND_ICON[entry.kind] ?? KIND_ICON.event;
  const logs = entry.logs ?? [];
  // A step about one Play links to it in Activity › History.
  const playId = entry.detail?.playId || entry.detail?.sessionId;
  const reason = entry.detail?.reportReason;
  let message = entry.textKey
    ? t(entry.textKey)
    : timelineText(translateConfigMessage(supportEvidenceText(entry.text)));
  if (entry.kind === "recovery" && !entry.text) message = t("Resolved");
  else if (entry.kind === "occurrence" && entry.detail?.cacheBlocked === "true")
    message = problemText("problems.system.disk_low.cache.headline", {}, entry.text);
  else if (entry.kind === "occurrence" && entry.detail?.volume === "data")
    message = problemText("problems.system.disk_low.data.headline", {}, entry.text);
  else if (entry.kind === "occurrence" && entry.detail?.volume?.startsWith("cache"))
    message = problemText("problems.system.disk_low.headline", {}, entry.text);
  else if (entry.text === "The account is answering again")
    message = t("The account is answering again");
  else if (entry.text === "This play was affected by the account pause")
    message = t("This play was affected by the account pause");
  if (entry.count) message += ` ×${formatNumber(entry.count)}`;
  if (reason) message = reportReasonLabel(reason);
  else if (entry.detail?.reasonCode === "no_release" && entry.detail.reason) {
    const failure = entry.detail.reason;
    if (message.endsWith(failure)) {
      message = message.slice(0, -failure.length) + problemReason(failure);
    }
  } else if (entry.kind === "action" && entry.text === "Report dismissed")
    message = t("Report dismissed");
  else if (entry.kind === "action" && entry.text === "Release blocked")
    message = t("Release blocked");
  else if (entry.text === "Ether's database is on a shared folder")
    message = t("Ether's database is on a shared folder");
  else if (entry.text === "The shared folder is no longer used for the database")
    message = t("The shared folder is no longer used for the database");
  const beforeRecording = entry.detail?.beforeRecording === "true";
  const detail = Object.entries(entry.detail ?? {}).filter(([key, value]) => {
    if (key === "beforeRecording" || key === "volume" || key === "cacheBlocked") return false;
    if (reason) return Boolean(value) && (key === "viewer" || key === "note");
    return !playId || (key !== "playId" && key !== "sessionId");
  });
  return (
    <li className="relative text-sm" data-timeline-kind={entry.kind}>
      <span
        aria-hidden
        className="absolute -left-[1.85rem] top-0 grid size-5 place-items-center rounded-full border border-border bg-surface"
      >
        <Icon size={11} className={tone} />
      </span>
      <div className="space-y-1">
        <time className="block font-mono text-xs tabular-nums text-fg-subtle" dateTime={entry.at}>
          {when(entry.at, withDate)}
        </time>
        {beforeRecording ? (
          <p className="text-xs text-fg-muted">{t("Before recording started")}</p>
        ) : null}
        <p className="text-pretty text-fg">
          {serverError && entry.kind === "occurrence"
            ? t("Ether logged this error again")
            : message}
        </p>
        {playId ? (
          <Link
            to={`/activity/history?play=${encodeURIComponent(playId)}`}
            className="inline-flex items-center gap-0.5 text-xs font-medium text-primary hover:underline max-md:min-h-10"
          >
            {t("Open this play")} <ArrowUpRight size={12} />
          </Link>
        ) : null}
        {detail.length ? (
          <dl className="grid grid-cols-1 gap-x-3 gap-y-0.5 text-xs sm:grid-cols-[minmax(0,8rem)_1fr]">
            {detail.map(([key, value]) => {
              const unknownDevice = key === "device" && value === "Device not identified.";
              const earlierDuration = beforeRecording && key === "durationMs";
              return (
                <div key={key} className="contents">
                  <dt className="break-words text-fg-muted">
                    {earlierDuration ? t("Duration") : detailLabel(key)}
                  </dt>
                  <dd
                    className={cn(
                      "min-w-0 break-words text-fg",
                      TECHNICAL_DETAIL.has(key) &&
                        "whitespace-pre-wrap font-mono text-[11px] leading-snug",
                    )}
                  >
                    {unknownDevice
                      ? t("Device not identified.")
                      : earlierDuration
                        ? t("{value} ms", { value })
                        : key === "outcome"
                          ? supportOutcomeText(value)
                          : key === "network.location"
                            ? value === "lan"
                              ? t("At home")
                              : value === "wan"
                                ? t("Away from home")
                                : t("Unknown")
                            : value}
                  </dd>
                </div>
              );
            })}
          </dl>
        ) : null}
        {logs.length ? (
          <div>
            <button
              type="button"
              aria-expanded={open}
              onClick={() => setOpen((v) => !v)}
              className="inline-flex items-center gap-1 rounded-md py-0.5 text-xs font-medium text-fg-muted transition-colors hover:text-fg focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring/50 max-md:min-h-10"
            >
              <ChevronRight
                size={13}
                aria-hidden
                className={cn("transition-transform", open && "rotate-90")}
              />
              {tn(logs.length, "{count} log line", "{count} log lines")}
            </button>
            {open ? <LogLines lines={logs} /> : null}
          </div>
        ) : null}
      </div>
    </li>
  );
}

function LogLines({ lines }: { lines: ProblemLogLine[] }) {
  return (
    <div
      role="log"
      aria-label={t("Saved log lines")}
      className="mt-1.5 overflow-x-auto rounded-lg border border-border bg-bg-subtle font-mono text-xs md:max-h-72 md:overflow-auto"
    >
      {lines.map((line, i) => (
        <div
          key={i}
          className="flex flex-wrap items-baseline gap-x-2 gap-y-0.5 border-b border-border-subtle px-2.5 py-1.5 last:border-b-0"
        >
          <time className="shrink-0 tabular-nums text-fg-subtle" dateTime={line.at}>
            {when(line.at, false)}
          </time>
          <Badge
            variant={levelVariant(line.level)}
            className="w-12 justify-center text-[10px] uppercase"
          >
            {line.level}
          </Badge>
          <span className="min-w-0 flex-1 break-words text-fg">{line.msg}</span>
          {Object.keys(line.attrs ?? {}).length ? (
            <span className="w-full break-words text-fg-muted">
              {Object.entries(line.attrs).map(([k, v]) => (
                <span key={k} className="mr-2">
                  <span className="text-fg-subtle">{k}=</span>
                  {v}
                </span>
              ))}
            </span>
          ) : null}
        </div>
      ))}
    </div>
  );
}
