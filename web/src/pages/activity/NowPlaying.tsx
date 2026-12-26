import { configuredUploadBudgetLabel } from "./UploadBudget";
import { formatBitrate } from "../../lib/format";
import { Badge, Button, EmptyState, Select, cn, toast } from "@braedonsaunders/appkit-ui";
import {
  Cpu,
  Gauge,
  Globe,
  Home,
  LayoutGrid,
  PlayCircle,
  Radio,
  Rows3,
  Square,
} from "lucide-react";
import { useState } from "react";
import { Link } from "react-router-dom";
import { Artwork } from "../../components/Artwork";
import { SessionArtwork } from "../../components/SessionArtwork";
import { Meter } from "../../components/charts";
import { ErrorPanel, LoadingRows } from "../../components/feedback";
import { Segmented } from "../../components/fields";
import { Kpi, KpiRow } from "../../components/Kpi";
import { apiFetch, errorMessage } from "../../lib/api";
import { t, tn } from "../../i18n";
import { formatClockTime, formatNumber } from "../../lib/format";
import {
  channelLabel,
  playbackSourceLabel,
  decisionLabel,
  isAwaySession,
  isPausedSession,
  isPlayingSession,
  reservationLabel,
  type NowPlaying as Stream,
} from "../../lib/health";
import type { AsyncState } from "../../lib/hooks";
import { qualityFallback, viewerConnectionFallback } from "../../lib/quality-fallback";
import { useLiveSessionProgress } from "../../lib/sessions";
import { useTitle } from "../../lib/titles";
import { audioEffectsLabel, decisionReasonLabel, networkReasonLabel } from "./types";
import { LiveProvider } from "./LiveProvider";
import { activityMediaSubtitle } from "./experience-format";
import { clockOf, Flow, PlayDrawer, progressLabel, usePlayParam } from "./PlayDrawer";

/** Mbps, the unit Activity uses everywhere. */
export const mbpsOf = formatBitrate;

const isTranscoding = (s: Stream) =>
  s.decision === "transcode" || (s.decision === "copy" && !s.audioCopy);

const streamIdOf = (s: Stream) => s.id || s.key;

const isNestedControl = (target: EventTarget | null) =>
  Boolean((target as Element | null)?.closest?.("button, a"));

function streamTimeLabel(elapsed: number | null, duration: number) {
  if (elapsed === null) return undefined;
  return t("{elapsed} of {total}", {
    elapsed: clockOf(elapsed),
    total: clockOf(duration),
  }).replaceAll(" ", "\u00a0");
}

/** One labelled fact on a stream card; hidden when there's nothing to say. */
function Fact({
  label,
  wrap = false,
  children,
}: {
  label: string;
  wrap?: boolean;
  children: React.ReactNode;
}) {
  if (children === null || children === undefined || children === "") return null;
  return (
    <div className="min-w-0">
      <dt className="text-[11px] font-medium uppercase tracking-wider text-fg-subtle">{label}</dt>
      <dd className={cn("mt-0.5 break-words text-sm text-fg", !wrap && "line-clamp-2")}>
        {children}
      </dd>
    </div>
  );
}

/** Cluster details share the existing card and inline list layouts. */
function ClusterDetails({ s }: { s: Stream }) {
  if (!s.cluster) return null;
  return (
    <div className="space-y-3 border-t border-border p-4">
      <dl className="grid grid-cols-2 gap-3 sm:grid-cols-3">
        <Fact label={t("Source node")}>{s.cluster.source}</Fact>
        <Fact label={t("Transcoding node")}>{s.cluster.encoder}</Fact>
        <Fact label={t("Delivery")}>{s.cluster.delivery}</Fact>
      </dl>
      {s.cluster.recovery && (
        <Link
          className="inline-flex items-center gap-2 text-sm text-primary underline max-md:min-h-10"
          to={s.cluster.recovery}
        >
          {s.cluster.recovering && <Badge variant="warning">{t("Recovering")}</Badge>}
          {t("Recovery history")}
        </Link>
      )}
    </div>
  );
}

function StreamCard({
  s,
  stopping,
  onOpen,
  onStop,
}: {
  s: Stream;
  stopping: boolean;
  onOpen: () => void;
  onStop: () => void;
}) {
  const title = useTitle(s.ratingKey ? String(s.ratingKey) : s.key || undefined);
  const converting = isTranscoding(s);
  const networkLocation = s.remote ? t("Away") : t("Home");
  const networkReason = networkReasonLabel(s.networkReason);
  const connection = viewerConnectionFallback(s.qualityFallback);
  const audioEffects = audioEffectsLabel(s.audioEffects);
  const decisionReason =
    connection || (s.decision === "directplay" ? "" : decisionReasonLabel(s.decisionReason));
  const elapsed = s.progress !== null && s.durationMs ? s.progress * s.durationMs : null;
  const displayTitle = title?.title || s.title;
  const subtitle = activityMediaSubtitle(title);
  const rate = mbpsOf((s.bitrateKbps ?? 0) * 1000);
  return (
    <article
      onClick={(e) => {
        if (isNestedControl(e.target)) return;
        onOpen();
      }}
      className="min-w-0 cursor-pointer overflow-hidden rounded-2xl border border-border bg-surface shadow-xs transition hover:border-primary/40 has-[button[data-stream-open]:focus-visible]:ring-2 has-[button[data-stream-open]:focus-visible]:ring-ring/60 xl:row-span-2 xl:grid xl:grid-rows-subgrid xl:gap-y-0"
    >
      <div className="relative isolate bg-black">
        {title?.backdrop ? (
          <Artwork
            src={title.backdrop}
            alt=""
            title=""
            className="absolute inset-0 -z-10 bg-transparent"
            imgClassName="size-full object-contain object-right"
          />
        ) : null}
        <div className="absolute inset-0 -z-10 bg-gradient-to-t from-black/90 via-black/55 to-black/20" />
        <div className="grid h-full grid-cols-[4.5rem_minmax(0,1fr)] grid-rows-[1fr_auto] items-end gap-x-3 gap-y-3 p-3 sm:grid-cols-[5rem_minmax(0,1fr)] sm:gap-x-4 sm:p-4">
          <SessionArtwork
            s={s}
            poster={title?.poster}
            posterTitle=""
            className="aspect-[2/3] w-18 shrink-0 rounded-lg shadow-lg ring-1 ring-white/15 sm:w-20"
          />
          <div className="min-w-0 space-y-2 pb-0.5">
            <div className="flex flex-wrap items-center gap-1.5">
              {isPausedSession(s) ? (
                <Badge variant="warning">
                  {s.resourcesReleased ? t("Paused (resources released)") : t("Paused")}
                </Badge>
              ) : null}
              <Badge variant={converting ? "warning" : "success"}>
                {reservationLabel(s) || decisionLabel(s)}
              </Badge>
              {s.bitrateCapSource === "upload_budget" ? (
                <Badge variant="info">{t("Upload budget")}</Badge>
              ) : null}
              {s.failovers ? (
                <Badge variant="warning">
                  {tn(s.failovers, "{count} failover", "{count} failovers")}
                </Badge>
              ) : null}
              {audioEffects ? (
                <span className="w-full text-xs text-on-scrim/85">{audioEffects}</span>
              ) : null}
              {decisionReason ? (
                <span className="min-w-0 flex-1 basis-40 break-words text-xs text-on-scrim/85">
                  {decisionReason}
                </span>
              ) : null}
            </div>
            <div className="min-w-0">
              <h3 className="truncate text-lg font-semibold text-on-scrim">
                <button
                  type="button"
                  data-stream-open
                  onClick={onOpen}
                  className="max-w-full cursor-pointer truncate text-left hover:underline focus-visible:outline-none"
                >
                  {displayTitle}
                </button>
              </h3>
              {channelLabel(s) && channelLabel(s) !== displayTitle ? (
                <p className="truncate text-sm text-on-scrim/75">{channelLabel(s)}</p>
              ) : null}
              {subtitle ? <p className="truncate text-sm text-on-scrim/75">{subtitle}</p> : null}
            </div>
            <LiveProvider provider={s.liveProvider} previous={s.previousLiveProvider} onScrim />
            {s.isLive ? (
              <p className="text-xs text-on-scrim/75">{t("Live")}</p>
            ) : s.progress !== null ? (
              <Meter
                onScrim
                value={s.progress}
                buffered={s.buffered}
                label={streamTimeLabel(elapsed, s.durationMs)}
                valueLabel={progressLabel(s.progress, s.buffered)}
              />
            ) : (
              <p className="text-xs text-on-scrim/75">{t("Waiting for playback position")}</p>
            )}
          </div>
          <div className="col-span-full flex flex-wrap justify-end gap-2 border-t border-white/15 pt-2.5">
            <Button
              variant="outline"
              size="sm"
              className="shrink-0 border-white/25 bg-black/30 text-on-scrim hover:bg-black/50"
              disabled={stopping}
              onClick={(e) => {
                e.stopPropagation();
                onStop();
              }}
              aria-label={t("Stop stream for {viewer}", { viewer: s.user })}
            >
              <Square size={13} /> {t("Stop")}
            </Button>
          </div>
        </div>
      </div>
      <div className="flex min-w-0 flex-col">
        <dl className="grid grid-cols-2 gap-x-4 gap-y-3 p-3.5 sm:grid-cols-3 sm:p-4">
          <Fact label={t("Viewer")}>
            <span className="inline-flex min-w-0 items-center gap-2">
              <span className="grid size-5 shrink-0 place-items-center rounded-full bg-primary-subtle text-[10px] font-semibold uppercase text-primary">
                {s.user.slice(0, 1)}
              </span>
              <span className="truncate">{s.user}</span>
            </span>
          </Fact>
          <Fact label={t("Device")}>
            {s.device}
            {s.product && s.product !== s.device ? (
              <span className="text-fg-muted"> · {s.product}</span>
            ) : null}
          </Fact>
          <Fact label={t("Network")}>
            <span
              className="flex min-w-0 items-center gap-1.5"
              title={s.ip ? `${networkLocation} · ${s.ip}` : networkLocation}
            >
              {s.remote ? (
                <Globe size={13} className="shrink-0 text-info" />
              ) : (
                <Home size={13} className="shrink-0 text-success" />
              )}
              <span className="min-w-0 truncate">
                {networkLocation}
                {s.ip ? <span className="font-mono text-xs text-fg-muted"> · {s.ip}</span> : null}
              </span>
            </span>
            {networkReason ? (
              <span className="block truncate text-xs text-fg-muted" title={networkReason}>
                {networkReason}
              </span>
            ) : null}
          </Fact>
          <Fact label={t("Video")}>
            <Flow from={s.sourceVideo} to={s.outputVideo} />
          </Fact>
          <Fact label={t("Audio")}>
            <Flow from={s.sourceAudio} to={s.outputAudio} />
          </Fact>
          <Fact label={t("Bitrate")}>
            <span className="tabular-nums">{rate}</span>
            {s.bitrateCapSource === "upload_budget" && s.bitrateCapKbps ? (
              <span className="block text-xs text-info">
                {configuredUploadBudgetLabel(s.bitrateCapKbps)}
              </span>
            ) : null}
          </Fact>
          <Fact label={t("Subtitles")}>{s.subtitle || null}</Fact>
          <Fact label={t("Source")}>
            {playbackSourceLabel(s.origin, s.sourceServedBytes, s.sourceCachedBytes) || null}
          </Fact>
          <Fact label={t("App")}>{s.protocol}</Fact>
        </dl>
        <ClusterDetails s={s} />
        {s.release ? (
          <p
            className="mt-auto truncate border-t border-border px-4 py-2 font-mono text-[11px] text-fg-subtle"
            title={s.release}
          >
            {s.release}
          </p>
        ) : null}
      </div>
    </article>
  );
}

/** A rich single-row view of one stream: artwork wash, who and where, the
 * conversion, the network and the position. */
function StreamRow({
  s,
  stopping,
  onOpen,
  onStop,
}: {
  s: Stream;
  stopping: boolean;
  onOpen: () => void;
  onStop: () => void;
}) {
  const title = useTitle(s.ratingKey ? String(s.ratingKey) : s.key || undefined);
  const converting = isTranscoding(s);
  const networkReason = networkReasonLabel(s.networkReason);
  const connection = viewerConnectionFallback(s.qualityFallback);
  const audioEffects = audioEffectsLabel(s.audioEffects);
  const decisionReason =
    connection || (s.decision === "directplay" ? "" : decisionReasonLabel(s.decisionReason));
  const elapsed = s.progress !== null && s.durationMs ? s.progress * s.durationMs : null;
  const displayTitle = title?.title || s.title;
  if (isAwaySession(s)) {
    const since = formatClockTime(s.pausedAt ?? s.startedAt);
    return (
      <li
        onClick={(e) => {
          if (isNestedControl(e.target)) return;
          onOpen();
        }}
        className="flex cursor-pointer items-center gap-3 px-3 py-2.5 text-sm text-fg-muted transition hover:bg-surface-hover/50 sm:px-4"
      >
        <button
          type="button"
          data-stream-open
          onClick={onOpen}
          title={displayTitle}
          className="min-w-0 truncate text-left font-medium text-fg hover:underline focus-visible:outline-none"
        >
          {displayTitle}
        </button>
        <span className="min-w-0 flex-1 truncate">
          {s.user ? `${s.user} · ` : ""}
          {t("Paused on {device} since {time}", { device: s.device, time: since })}
        </span>
        <Button
          variant="ghost"
          size="sm"
          disabled={stopping}
          onClick={(e) => {
            e.stopPropagation();
            onStop();
          }}
          aria-label={t("Stop stream for {viewer}", { viewer: s.user })}
          className="shrink-0"
        >
          <Square size={13} /> {t("Stop")}
        </Button>
      </li>
    );
  }
  const subtitle = activityMediaSubtitle(title);
  return (
    <li
      onClick={(e) => {
        if (isNestedControl(e.target)) return;
        onOpen();
      }}
      className="relative isolate cursor-pointer overflow-hidden transition hover:bg-surface-hover/50 has-[button[data-stream-open]:focus-visible]:ring-2 has-[button[data-stream-open]:focus-visible]:ring-inset has-[button[data-stream-open]:focus-visible]:ring-ring/60"
    >
      <Artwork
        src={title?.backdrop || title?.poster}
        alt=""
        title=""
        className="absolute inset-y-0 left-0 -z-10 w-2/3 opacity-30 [mask-image:linear-gradient(to_right,black,transparent)]"
        imgClassName="size-full object-cover"
      />
      <div className="grid grid-cols-[3.5rem_minmax(0,1fr)] items-center gap-x-3 gap-y-3 p-3 sm:grid-cols-[3.5rem_minmax(0,1fr)_auto] sm:gap-x-5 sm:p-4 lg:grid-cols-[3.5rem_minmax(9rem,1.7fr)_minmax(0,1.25fr)_minmax(0,1fr)_min(18%,13rem)_auto]">
        <SessionArtwork
          s={s}
          poster={title?.poster}
          posterTitle=""
          className="aspect-[2/3] w-14 rounded-md shadow-md ring-1 ring-white/10"
        />
        <div className="min-w-0 space-y-1">
          <p className="text-base font-semibold text-fg">
            <button
              type="button"
              data-stream-open
              onClick={onOpen}
              title={displayTitle}
              className="block max-w-full cursor-pointer truncate text-left hover:underline focus-visible:outline-none"
            >
              {displayTitle}
            </button>
          </p>
          {channelLabel(s) && channelLabel(s) !== displayTitle ? (
            <p className="truncate text-sm text-fg-muted">{channelLabel(s)}</p>
          ) : null}
          <LiveProvider provider={s.liveProvider} previous={s.previousLiveProvider} />
          {subtitle ? <p className="truncate text-sm text-fg-muted">{subtitle}</p> : null}
          <div className="flex flex-wrap items-start gap-1 [overflow-wrap:anywhere]">
            {isPausedSession(s) ? (
              <Badge variant="warning" className="max-w-full">
                {s.resourcesReleased ? t("Paused (resources released)") : t("Paused")}
              </Badge>
            ) : null}
            <Badge variant={converting ? "warning" : "success"} className="max-w-full">
              {reservationLabel(s) || decisionLabel(s)}
            </Badge>
            {s.bitrateCapSource === "upload_budget" ? (
              <Badge variant="info" className="max-w-full">
                {t("Upload budget")}
              </Badge>
            ) : null}
          </div>
          <p className="flex min-w-0 items-center gap-1.5 text-xs text-fg-muted">
            <span className="grid size-4 shrink-0 place-items-center rounded-full bg-primary-subtle text-[9px] font-semibold uppercase text-primary">
              {(s.user || "?").slice(0, 1)}
            </span>
            <span className="truncate">
              <span className="text-fg">{s.user}</span>
              {[s.device, s.product !== s.device ? s.product : ""]
                .filter(Boolean)
                .map((v) => ` · ${v}`)}
            </span>
          </p>
          {s.qualityFallback && !connection ? (
            <p className="truncate text-xs text-fg-muted">{qualityFallback(s.qualityFallback)}</p>
          ) : null}
          {audioEffects ? <p className="text-xs text-fg-muted">{audioEffects}</p> : null}
          {decisionReason ? <p className="text-xs text-fg-muted">{decisionReason}</p> : null}
          {s.release ? (
            <p className="truncate font-mono text-[11px] text-fg-subtle" title={s.release}>
              {s.release}
            </p>
          ) : null}
        </div>
        <dl className="hidden min-w-0 space-y-1 text-xs lg:block">
          <div className="flex min-w-0 gap-2">
            <dt className="w-14 shrink-0 text-fg-subtle">{t("Video")}</dt>
            <dd className="min-w-0 flex-1 truncate text-fg">
              <Flow from={s.sourceVideo} to={s.outputVideo} />
            </dd>
          </div>
          <div className="flex min-w-0 gap-2">
            <dt className="w-14 shrink-0 text-fg-subtle">{t("Audio")}</dt>
            <dd className="min-w-0 flex-1 truncate text-fg">
              <Flow from={s.sourceAudio} to={s.outputAudio} />
            </dd>
          </div>
          {s.subtitle ? (
            <div className="flex min-w-0 gap-2">
              <dt className="w-14 shrink-0 text-fg-subtle">{t("Subtitles")}</dt>
              <dd className="min-w-0 flex-1 truncate text-fg">{s.subtitle}</dd>
            </div>
          ) : null}
        </dl>
        <div className="hidden min-w-0 space-y-1 text-xs lg:block">
          <p
            className="flex min-w-0 items-center gap-1.5 text-fg"
            title={networkReason || undefined}
          >
            {s.remote ? (
              <Globe size={12} className="shrink-0 text-info" />
            ) : (
              <Home size={12} className="shrink-0 text-success" />
            )}
            <span className="shrink-0">{s.remote ? t("Away") : t("Home")}</span>
            {s.ip ? <span className="truncate font-mono text-fg-muted">{s.ip}</span> : null}
          </p>
          {networkReason ? (
            <p className="truncate text-fg-muted" title={networkReason}>
              {networkReason}
            </p>
          ) : null}
          <p className="truncate text-fg-muted">
            <span className="font-medium tabular-nums text-fg">
              {mbpsOf((s.bitrateKbps ?? 0) * 1000)}
            </span>
            {s.origin
              ? ` · ${playbackSourceLabel(s.origin, s.sourceServedBytes, s.sourceCachedBytes)}`
              : ""}
          </p>
          {s.bitrateCapSource === "upload_budget" && s.bitrateCapKbps ? (
            <p className="truncate text-info">{configuredUploadBudgetLabel(s.bitrateCapKbps)}</p>
          ) : null}
        </div>
        <div className="col-span-full min-w-0 lg:col-span-1">
          {s.isLive ? (
            <p className="text-xs text-fg-muted">{t("Live")}</p>
          ) : s.progress !== null ? (
            <Meter
              value={s.progress}
              buffered={s.buffered}
              label={streamTimeLabel(elapsed, s.durationMs)}
              valueLabel={progressLabel(s.progress, s.buffered)}
            />
          ) : (
            <p className="text-xs text-fg-muted">{t("Waiting for playback position")}</p>
          )}
        </div>
        <div className="col-span-full flex flex-wrap justify-end gap-2 border-t border-border/60 pt-3 sm:col-span-1 sm:col-start-3 sm:row-start-1 sm:border-t-0 sm:pt-0 lg:col-auto lg:row-auto">
          <Button
            variant="outline"
            size="sm"
            disabled={stopping}
            onClick={(e) => {
              e.stopPropagation();
              onStop();
            }}
            aria-label={t("Stop stream for {viewer}", { viewer: s.user })}
            className="shrink-0"
          >
            <Square size={13} /> {t("Stop")}
          </Button>
        </div>
      </div>
      <ClusterDetails s={s} />
    </li>
  );
}

/** Card or list layout for Now Playing, remembered on this browser. */
type NowView = "cards" | "list";
const VIEW_KEY = "ether.activity.nowView";

export function useNowView(): [NowView, (v: NowView) => void] {
  const [view, setView] = useState<NowView>(() =>
    typeof localStorage !== "undefined" && localStorage.getItem(VIEW_KEY) === "list"
      ? "list"
      : "cards",
  );
  return [
    view,
    (v) => {
      setView(v);
      try {
        localStorage.setItem(VIEW_KEY, v);
      } catch {
        // Private mode: keep the choice for this visit only.
      }
    },
  ];
}

/** The Cards / List switch on Now Playing's tab row. */
export function ViewSwitch({
  value,
  onChange,
}: {
  value: NowView;
  onChange: (v: NowView) => void;
}) {
  return (
    <Segmented
      ariaLabel={t("Layout")}
      size="sm"
      value={value}
      onChange={onChange}
      options={[
        { value: "cards", label: t("Cards"), icon: <LayoutGrid size={13} /> },
        { value: "list", label: t("List"), icon: <Rows3 size={13} /> },
      ]}
    />
  );
}

/** The protocols of the live streams, for the tab row's filter. */
const streamProtocols = (streams: Stream[]) =>
  [...new Set(streams.map((stream) => stream.protocol))].sort();

/** A protocol filter for Now Playing's tab row, shown once streams differ. */
export function ProtocolFilter({
  streams,
  value,
  onChange,
}: {
  streams: Stream[];
  value: string;
  onChange: (v: string) => void;
}) {
  const protocols = streamProtocols(streams);
  if (protocols.length < 2 && !value) return null;
  return (
    <Select
      aria-label={t("Protocol")}
      className="h-8 text-sm max-md:h-10 max-sm:min-w-0 max-sm:flex-1 sm:w-40"
      value={value}
      onChange={(event) => onChange(event.target.value)}
    >
      <option value="">{t("All protocols")}</option>
      {protocols.map((p) => (
        <option key={p} value={p}>
          {p}
        </option>
      ))}
    </Select>
  );
}

export function NowPlaying({
  state,
  protocol,
  view = "cards",
}: {
  state: AsyncState<Stream[]>;
  protocol: string;
  view?: NowView;
}) {
  const [stopping, setStopping] = useState<string | null>(null);
  const [playId, openPlay] = usePlayParam();
  const streams = useLiveSessionProgress(state.data ?? []);
  const filtered = protocol ? streams.filter((stream) => stream.protocol === protocol) : streams;
  const visible = filtered.filter((stream) => !isAwaySession(stream));
  const away = filtered.filter(isAwaySession);
  const active = visible.filter(isPlayingSession);
  const pausedCount = visible.filter(isPausedSession).length;
  const converting = active.filter(isTranscoding).length;
  const throughput = active.reduce((sum, s) => sum + (s.speedBps || 0), 0);
  const activeStream = playId ? (streams.find((s) => streamIdOf(s) === playId) ?? null) : null;
  const drawer = <PlayDrawer id={playId} session={activeStream} onClose={() => openPlay(null)} />;

  const stop = async (id: string) => {
    setStopping(id);
    try {
      await apiFetch(`/stats/sessions/${encodeURIComponent(id)}/stop`, {
        method: "POST",
        body: "{}",
      });
      toast.success(t("Stream stopped"));
      await state.reload();
    } catch (e) {
      toast.error(errorMessage(e));
    } finally {
      setStopping(null);
    }
  };

  if (state.error && !state.data)
    return (
      <>
        <ErrorPanel error={state.error} onRetry={() => void state.reload()} />
        {drawer}
      </>
    );
  const ready = Boolean(state.data);
  return (
    <>
      <KpiRow>
        <Kpi
          label={t("Streaming now")}
          value={ready ? formatNumber(active.length, 0) : "—"}
          detail={pausedCount ? t("{count} paused", { count: pausedCount }) : undefined}
          icon={<Radio size={18} />}
        />
        <Kpi
          label={t("Direct")}
          value={ready ? formatNumber(active.length - converting, 0) : "—"}
          detail={t("Played or streamed as-is")}
          icon={<PlayCircle size={18} />}
          tone="success"
        />
        <Kpi
          label={t("Transcoding")}
          value={ready ? formatNumber(converting, 0) : "—"}
          detail={t("Video or audio converted")}
          icon={<Cpu size={18} />}
          tone="warning"
        />
        <Kpi
          label={t("Throughput")}
          value={ready ? mbpsOf(throughput * 8) : "—"}
          icon={<Gauge size={18} />}
          tone="info"
        />
      </KpiRow>
      {!state.data ? (
        <LoadingRows rows={2} />
      ) : (
        <>
          {visible.length ? (
            view === "list" ? (
              <ul className="divide-y divide-border overflow-hidden rounded-xl border border-border bg-surface">
                {visible.map((s) => (
                  <StreamRow
                    key={streamIdOf(s)}
                    s={s}
                    stopping={stopping === s.id}
                    onOpen={() => openPlay(streamIdOf(s))}
                    onStop={() => void stop(s.id)}
                  />
                ))}
              </ul>
            ) : (
              <div className="grid gap-4 xl:grid-cols-2">
                {visible.map((s) => (
                  <StreamCard
                    key={streamIdOf(s)}
                    s={s}
                    stopping={stopping === s.id}
                    onOpen={() => openPlay(streamIdOf(s))}
                    onStop={() => void stop(s.id)}
                  />
                ))}
              </div>
            )
          ) : filtered.length === 0 && streams.length ? (
            <p>{t("No streams match this protocol.")}</p>
          ) : (
            <EmptyState icon={<Radio />} title={t("Nothing is playing")} />
          )}
          {away.length > 0 ? (
            <ul className="divide-y divide-border overflow-hidden rounded-xl border border-border bg-surface">
              {away.map((s) => (
                <StreamRow
                  key={streamIdOf(s)}
                  s={s}
                  stopping={stopping === s.id}
                  onOpen={() => openPlay(streamIdOf(s))}
                  onStop={() => void stop(s.id)}
                />
              ))}
            </ul>
          ) : null}
        </>
      )}
      {drawer}
    </>
  );
}
