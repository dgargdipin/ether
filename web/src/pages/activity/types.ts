import { t } from "../../i18n";
import type { EtherUser } from "../../lib/types";

/** One aggregate bucket from /stats/summary (a day, an hour, a device, a title, a viewer). */
export type Bucket = {
  label: string;
  /** A title's or show's rating key, or a viewer's user id, when known. */
  key?: string;
  /** A Live TV channel id, when the bucket represents a Live TV channel. */
  channelId?: string;
  plays: number;
  watchedMs: number;
  bytes: number;
};

export type Summary = {
  plays: number;
  uniqueViewers?: number;
  watchedMs: number;
  bytes: number;
  completed: number;
  daily: Bucket[];
  hourly: Bucket[];
  platforms: Bucket[];
  titles: Bucket[];
  users: Bucket[];
  // Richer breakdowns (absent on servers without them).
  avgBitrateKbps?: number;
  peakStreams?: number;
  decisions?: Bucket[];
  origins?: Bucket[];
  qualities?: Bucket[];
  places?: Bucket[];
  kinds?: Bucket[];
  shows?: Bucket[];
  genres?: Bucket[];
  heatmap?: { weekday: number; hour: number; plays: number; watchedMs: number }[];
  dailyDelivery?: { label: string; direct: number; transcode: number; bytes: number }[];
  dailyKinds?: { label: string; movieMs: number; episodeMs: number; liveMs?: number }[];
};

export type AttemptOutcome = {
  state: "pending" | "succeeded" | "failed" | "deferred" | "canceled" | "rejected" | "empty";
  code?: string;
  detail?: string;
  subject?: string;
  stage?: string;
  releaseDate?: string;
  profile?: string;
  retryAt?: string;
  candidates?: number;
  otherCopiesTried?: boolean;
};

export type Play = {
  audioEffects?: number;
  attemptOutcome?: AttemptOutcome;
  id: string;
  releaseId?: string;
  releaseName?: string;
  /** Whether the release that played came from Usenet or a torrent. */
  sourceKind?: "usenet" | "torrent";
  qualityFallback?: string;
  userId: number;
  ratingKey?: number;
  pluginItem?: boolean;
  username: string;
  title: string;
  channelId?: string;
  channelName?: string;
  channelNumber?: string;
  liveSourceName?: string;
  liveLoginLabel?: string;
  liveLoginNumber?: number;
  device: string;
  platform: string;
  decision: string;
  deliveryKind?: string;
  reasonKind?: ReasonKind;
  deliveryProcessor?: string;
  softwareEncodeReason?: string;
  deliveryHeight?: number;
  transcodeNodeId?: string;
  transcodeNodeName?: string;
  started: number;
  ended: number;
  bytes: number;
  watchedMs: number;
  startMs?: number | null;
  completed: boolean;
  failedStart?: boolean;
  failovers: number;
  error: string;
};

export type HistoryTotals = Required<
  Pick<Summary, "plays" | "uniqueViewers" | "watchedMs" | "completed">
>;

export type HistoryPage = { rows: Play[]; totals: HistoryTotals };

/** Period, viewer and year filters shared by History and Stats. */
export interface ViewingFilter {
  days: string;
  user: string;
  year: string;
}

export const viewerLabel = (viewer: EtherUser) => {
  const name = viewer.title || viewer.username;
  return viewer.isOwner ? t("{name} (owner)", { name }) : name;
};

export function viewingQuery(f: ViewingFilter): string {
  // tz: minutes east of UTC, so day, hour and weekday buckets are local.
  const tz = -new Date().getTimezoneOffset();
  const period = f.year ? "year" : "days";
  return `?${new URLSearchParams({ [period]: f.year || f.days, user: f.user, tz: String(tz) })}`;
}

/** Hours from milliseconds, one decimal. */
export const hoursOf = (ms: number) => Math.round(ms / 360000) / 10;

/** Why a play was not direct played, grouped for plain-language display. */
export type ReasonKind =
  | "audio_codec"
  | "audio_limit"
  | "audio_processing"
  | "video_codec"
  | "video_profile"
  | "resolution"
  | "bitrate"
  | "subtitles"
  | "container"
  | "hdr"
  | "startup_recovery"
  | "client_setting"
  | "server_delivery"
  | "mp4_interleave"
  | "other";

/** Viewer-experience measures for one household or viewer over a window. */
export type ExperienceMetrics = {
  plays: number;
  measuredPlays: number;
  startMedianMs: number | null;
  startP90Ms: number | null;
  bufferEventsPerHour: number | null;
  bufferMs: number;
  measuredWatchedMs: number;
  failedStarts: number;
  preSessionFailures: number;
  failedReasons: { reason: string; count: number }[];
  decisions: { directplay: number; copy: number; transcode: number };
  topTranscodeReason: { kind: ReasonKind; detail: string; count: number } | null;
  sourceKbps: number | null;
  deliveredKbps: number | null;
  uhdPct: number | null;
  hdrPct: number | null;
  switches: number;
  downSwitches: number;
  finished: number;
  abandoned: number;
  remotePct: number | null;
  /** Total viewing time in the window. */
  watchedMs: number;
  /** The device with the most plays, as recorded. */
  topDevice: { name: string; plays: number } | null;
};

export type ExperienceOverview = {
  days: number;
  since: number;
  measuredSince: number;
  household: ExperienceMetrics;
  viewers: { userId: number; username: string; metrics: ExperienceMetrics }[];
};

export type ExperiencePlay = {
  id: string;
  title: string;
  channelId?: string;
  channelName?: string;
  channelNumber?: string;
  device: string;
  platform: string;
  started: number;
  measured: boolean;
  startMs: number | null;
  bufferEvents: number | null;
  bufferMs: number | null;
  failed: boolean;
  error: string;
  decision: string;
  reasonKind: ReasonKind | "";
  reasonDetail: string;
  qualityFallback?: string;
  origin: string;
  release: string;
  remote: boolean;
  watchedMs: number;
  durationMs: number;
  switches: number;
};

export type ExperienceCause =
  | { kind: "none" }
  | { kind: "not_enough_data" }
  | { kind: "failed_starts"; reason: string; count: number }
  | { kind: "away_bitrate"; remotePct: number; sourceKbps: number; count?: number }
  | {
      kind: "transcode_device";
      device: string;
      reasonKind: ReasonKind;
      reasonDetail: string;
      share: number;
    }
  | { kind: "source_switches"; switches: number; plays: number }
  | { kind: "slow_starts"; medianMs: number }
  | { kind: "buffering"; perHour: number };

export type ExperienceViewer = {
  userId: number;
  username: string;
  days: number;
  since: number;
  measuredSince: number;
  metrics: ExperienceMetrics;
  trend: {
    day: string;
    plays: number;
    startMedianMs: number | null;
    bufferEventsPerHour: number | null;
  }[];
  plays: ExperiencePlay[];
  cause: ExperienceCause;
};

/** One play from /stats/plays/{id}: the History row plus its experience. */
export type PlayDetail = Play &
  Omit<ExperiencePlay, keyof Play> & {
    ratingKey?: number;
    platform: string;
    durationMs: number;
    startMs: number | null;
    ip?: string;
    networkReason?: string;
    avgBitrateKbps?: number;
    sourceKbps?: number;
    chapterCount?: number | null;
    uhd?: boolean;
    hdr?: boolean;
  };

export type TimelineLevel = "debug" | "info" | "warn" | "error";

export type TimelineEntry = {
  seq: number;
  atMs: number;
  offsetMs: number;
  type: "event" | "log";
  kind?: string;
  level: TimelineLevel;
  message: string;
  detail?: string;
  reasonKind?: ReasonKind;
  reasonDetail?: string;
};

export type PlayTimeline = {
  playId: string;
  startedMs: number;
  failed: boolean;
  error: string;
  capped?: boolean;
  entries: TimelineEntry[];
};

export function networkReasonLabel(reason?: string): string {
  const match = reason?.match(/^Home network \(source ([^,]+), listed in Home networks\)$/);
  return match
    ? t("Home network (source {ip}, listed in Home networks)", { ip: match[1] ?? "" })
    : (reason ?? "");
}

const mp4InterleaveReason = "Remuxed because the file's audio and video are stored far apart";

export function mp4InterleaveRemuxLabel(): string {
  return t("Remuxed because the file's audio and video are stored far apart");
}

export function streamDeliveryReasonLabel(reason: string): string {
  if (reason.includes(mp4InterleaveReason)) return mp4InterleaveRemuxLabel();
  return reason.replace("Ether chose HLS delivery", t("Ether chose how to stream this video"));
}

export function decisionReasonLabel(reason: string): string {
  switch (reason) {
    case "Playing at a lower quality because the graphics processor is busy.":
      return t("Playing at a lower quality because the graphics processor is busy.");
    case "Playing at a lower quality so the server can keep up.":
      return t("Playing at a lower quality so the server can keep up.");
    case "The server is too busy to play this video smoothly.":
      return t("The server is too busy to play this video smoothly.");
    case "remux for failover safety: health unverified":
      return t(
        "The source has not been fully checked. Direct Stream lets Ether switch files if it fails.",
      );
    case "source changed: original byte ranges unavailable":
      return t(
        "The original file stopped working. Direct Stream lets playback continue with another copy.",
      );
    default:
      return streamDeliveryReasonLabel(reason).replace(
        "tone-map speed at higher quality has not been confirmed yet",
        t("tone-map speed at higher quality has not been confirmed yet"),
      );
  }
}

// These flags mirror core.AudioEffects in playback and history responses.
export function audioEffectsLabel(effects = 0): string {
  const labels: string[] = [];
  const append = (effect: string, server: number, device: number) => {
    if (effects & server) labels.push(effect);
    if (effects & device) labels.push(t("{effect} · on device", { effect }));
  };
  append(t("Dialogue boost"), 1, 8);
  append(t("Loudness levelling"), 2, 16);
  append(t("Night mode"), 4, 32);
  return labels.join(" · ");
}
