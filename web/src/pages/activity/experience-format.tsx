import type { TitleDetail } from "../../lib/contract";
import type { ReactNode } from "react";
import { Link } from "react-router-dom";
import { getLocale, t, tn, tx } from "../../i18n";
import type { AttemptOutcome } from "./types";
import { formatBitrate, fixed, formatPercent } from "../../lib/format";
import { decisionErrorSummary, differentTitleReason } from "../../lib/quality-fallback";
import {
  mp4InterleaveRemuxLabel,
  type ExperienceCause,
  type ExperienceMetrics,
  type ReasonKind,
} from "./types";

/** Targets the owner approved: start ≤5 s good, ≤10 s fair; buffering <1/h good. */
export const START_GOOD_MS = 5_000;
const START_FAIR_MS = 10_000;
export const BUFFER_GOOD_PER_HOUR = 1;
const BUFFER_FAIR_PER_HOUR = 3;

export type Tone = "success" | "warning" | "danger";

export const DASH = "—";

/** "2.4 s" in the active language; "—" for an unknown value. */
export function formatSeconds(ms: number | null | undefined): string {
  if (ms == null || !Number.isFinite(ms)) return DASH;
  const s = ms / 1000;
  return new Intl.NumberFormat(getLocale(), {
    style: "unit",
    unit: "second",
    unitDisplay: "narrow",
    maximumFractionDigits: s < 10 ? 1 : 0,
  }).format(s);
}

/**
 * A play's viewing time: "42 min", "<1 min" for a real play shorter than a
 * minute, "—" when no viewing was observed (so it never reads as 0 min).
 */
export function formatViewingTime(ms: number | null | undefined): string {
  if (ms == null || !Number.isFinite(ms) || ms <= 0) return DASH;
  if (ms < 60_000) return t("{minutes} min", { minutes: "<1" });
  return t("{minutes} min", { minutes: fixed(ms / 60_000, 0) });
}

/** Buffering events per hour of playback, "—" when nothing was measured. */
export function formatPerHour(v: number | null | undefined): string {
  if (v == null || !Number.isFinite(v)) return DASH;
  return t("{rate} per hour", { rate: fixed(v, v < 10 ? 1 : 0) });
}

export function formatMbps(kbps: number | null | undefined): string {
  return formatBitrate((kbps ?? 0) * 1000);
}

/** A 0–100 value from the API as a localised percentage. */
export function pct(v: number | null | undefined): string {
  if (v == null || !Number.isFinite(v)) return DASH;
  return formatPercent(v / 100);
}

export function startTone(ms: number | null | undefined): Tone | undefined {
  if (ms == null) return undefined;
  return ms <= START_GOOD_MS ? "success" : ms <= START_FAIR_MS ? "warning" : "danger";
}

export function bufferTone(perHour: number | null | undefined): Tone | undefined {
  if (perHour == null) return undefined;
  return perHour < BUFFER_GOOD_PER_HOUR
    ? "success"
    : perHour < BUFFER_FAIR_PER_HOUR
      ? "warning"
      : "danger";
}

/** No failed starts is good; up to one in twenty is fair. */
export function failedTone(failed: number, plays: number): Tone | undefined {
  if (!plays) return undefined;
  if (!failed) return "success";
  return failed / plays <= 0.05 ? "warning" : "danger";
}

export const TONE_TEXT: Record<Tone, string> = {
  success: "text-success",
  warning: "text-warning",
  danger: "text-danger",
};

export const TONE_DOT: Record<Tone, string> = {
  success: "bg-success",
  warning: "bg-warning",
  danger: "bg-danger",
};

export function directShare(m: ExperienceMetrics): number | null {
  const total = m.decisions.directplay + m.decisions.copy + m.decisions.transcode;
  return total ? (m.decisions.directplay / total) * 100 : null;
}

export function startupOutcomes(m: ExperienceMetrics): number {
  return m.measuredPlays + m.preSessionFailures;
}

/**
 * Worst-first ordering for the viewer table: failed starts weigh most, then
 * start time and buffering against their targets. Viewers without playback
 * activity sort last.
 */
export function badness(m: ExperienceMetrics): number {
  const starts = startupOutcomes(m);
  if (!m.plays && !starts) return -1;
  let score = starts ? (m.failedStarts / starts) * 10 : 0;
  if (m.startMedianMs != null) score += m.startMedianMs / START_GOOD_MS;
  if (m.bufferEventsPerHour != null) score += m.bufferEventsPerHour / BUFFER_GOOD_PER_HOUR;
  return score;
}

/** Plain words for why a play was converted, e.g. "the audio format (DTS)". */
export function reasonPhrase(kind: ReasonKind | "", detail: string): string {
  const d = detail.trim().toUpperCase();
  switch (kind) {
    case "mp4_interleave":
      return mp4InterleaveRemuxLabel();
    case "audio_codec":
      return d ? t("the audio format ({format})", { format: d }) : t("the audio format");
    case "audio_limit":
      return t("the app's audio channel or bitrate limits");
    case "audio_processing":
      return t("audio processing such as night mode or dialogue boost");
    case "video_codec":
      return d ? t("the video format ({format})", { format: d }) : t("the video format");
    case "video_profile":
      return t("the video profile or level");
    case "resolution":
      return t("a resolution limit");
    case "bitrate":
      return t("a bitrate limit");
    case "subtitles":
      return d
        ? t("subtitles that must be burned in ({format})", { format: d })
        : t("subtitles that must be burned in");
    case "container":
      return d ? t("the file type ({format})", { format: d }) : t("the file type");
    case "hdr":
      return t("missing HDR or Dolby Vision support");
    case "startup_recovery":
      return t("a change to help playback start");
    case "client_setting":
      return t("the app's own quality settings");
    case "server_delivery":
      return t("the way Ether streams this video");
    case "other":
      return t("other reasons");
    default:
      return "";
  }
}

/** "Direct play", "Direct stream" or "Transcode"; "" when unknown. */
export function decisionLabel(decision: string): string {
  switch (decision) {
    case "directplay":
      return t("Direct play");
    case "copy":
      return t("Direct stream");
    case "transcode":
      return t("Transcode");
    default:
      return "";
  }
}

export function activityMediaSubtitle(media: TitleDetail | null): string {
  if (!media) return "";
  if (media.audiobookPart) {
    const { author, book, number } = media.audiobookPart;
    return [author, book, number && number > 0 ? t("Part {number}", { number }) : ""]
      .filter(Boolean)
      .join(" · ");
  }
  if (media.musicTrack) {
    const { artist, album, number } = media.musicTrack;
    return [artist, album, number && number > 0 ? t("Track {number}", { number }) : ""]
      .filter(Boolean)
      .join(" · ");
  }
  if (media.type === "episode" && media.showTitle && (media.episodeNumbering ?? !media.itemRef)) {
    return `${media.showTitle} · ${t("S{season} E{episode}", {
      season: media.season ?? 0,
      episode: media.episode ?? 0,
    })}`;
  }
  return media.year ? String(media.year) : "";
}

/**
 * The failed-start reason in plain words (raw Go error chains are summarised),
 * or "left before the picture appeared" when nothing was recorded.
 */
export function failedReason(reason: string, outcome?: AttemptOutcome): string {
  if (reason.startsWith("Ether could not prepare the video for copying")) {
    return t("Ether could not prepare the video for copying");
  }
  if (reason === "Ether could not read the video file") {
    return t("Ether could not read the video file");
  }
  if (
    outcome?.code === "client_conversion_refused" ||
    reason === "The app asked to play without converting, and no version can play that way."
  ) {
    return t("The app asked to play without converting, and no version can play that way.");
  }
  if (
    outcome?.code === "local_root_offline" ||
    reason === "The folder or drive holding this file is offline"
  ) {
    return t("The folder or drive holding this file is offline");
  }
  switch (outcome?.code) {
    case "plex_sign_in_rejected":
      return t("This device's Plex sign-in wasn't accepted");
    case "indexer_login_rejected":
      return t("{indexer} rejected Ether's login — check its API key in Sources > Indexers", {
        indexer: outcome.subject || t("An indexer"),
      });
    case "viewer_missing":
      return t("Ether could not find the viewer for this request");
    case "viewer_inactive":
      return t("{viewer} is inactive", { viewer: outcome.subject || t("This viewer") });
    case "remote_streaming_off":
      return t("Remote streaming is off for {viewer}", {
        viewer: outcome.subject || t("This viewer"),
      });
    case "playback_policy_unavailable":
      return t("Ether could not read the playback rules for {viewer}", {
        viewer: outcome.subject || t("This viewer"),
      });
    case "playback_policy_denied":
      return t("The playback rules for {viewer} refused this request", {
        viewer: outcome.subject || t("This viewer"),
      });
    case "client_id_missing":
      return t("The device sent no client ID");
    case "session_viewer_mismatch":
      return t("Another viewer's session is using this ID");
    case "session_client_mismatch":
      return t("Another device's session is using this ID");
    case "session_protocol_mismatch":
      return t("Another app's session is using this ID");
    case "session_id_invalid":
      return t("The app sent an invalid session ID");
    case "playback_request_invalid":
      return t("The app sent an invalid playback request");
    case "playback_plan_expired":
      return t("The app waited too long to start playback");
    case "playback_bitrate_changed":
      return t("The stream would exceed the current quality limit");
    case "plugin_source_open_failed":
      return outcome.detail || reason;
    case "playback_already_stopped":
      return t("Playback had already stopped when the app asked for the stream");
    case "canceled":
      return t("The app stopped waiting");
    case "picture_stalled_at_start":
      return t("The picture never moved past the start");
    case "left_before_picture":
      return t("Left before the picture appeared");
    case "no_release":
    case "no_matching_version": {
      const differentTitle = differentTitleReason(outcome.detail || reason);
      if (differentTitle) return differentTitle;
      if (outcome.candidates != null) {
        return `${t("No playable version found")}. ${t("Search results ({count})", { count: outcome.candidates })}`;
      }
      reason ||= outcome.detail || t("No playable version found");
      break;
    }
    case "source_missing":
      return t("Part of the release is missing");
    case "timeout":
      return t("Timed out waiting for sources");
    case "source_cooldown":
    case "unreleased":
    case "required_audio_missing":
      reason = outcome.detail || reason;
      break;
  }
  if (!reason.trim()) return t("Left before the picture appeared");
  if (reason.includes("The graphics processor cannot keep this video playing right now.")) {
    return t("The graphics processor cannot keep this video playing right now.");
  }
  const noVersion = /^No playable version found(?:\. Search results \((\d+)\))?(?=\.|$)/.exec(
    reason,
  );
  if (noVersion) {
    const summary = t("No playable version found");
    const count = noVersion[1];
    const detail = reason.slice(noVersion[0].length);
    return count
      ? `${summary}. ${t("Search results ({count})", { count })}${detail}`
      : summary + detail;
  }
  return decisionErrorSummary(reason) || reason;
}

/**
 * Failed-start reasons merged by their plain-language summary, so per-title
 * errors such as `"Title": not available yet` count as one line. Most common first.
 */
export function groupFailedReasons(
  reasons: { reason: string; count: number }[],
): { text: string; count: number; raw: string }[] {
  const byText = new Map<string, { text: string; count: number; raw: string[] }>();
  for (const r of reasons) {
    const text = failedReason(r.reason);
    const cur = byText.get(text) ?? { text, count: 0, raw: [] };
    cur.count += r.count;
    if (r.reason.trim()) cur.raw.push(r.reason);
    byText.set(text, cur);
  }
  return [...byText.values()]
    .sort((a, b) => b.count - a.count)
    .map((g) => ({ text: g.text, count: g.count, raw: g.raw.join("\n") }));
}

/** Viewing time in hours. */
export function formatHours(ms: number): string {
  return t("{hours} h", { hours: fixed(ms / 3600000, 1) });
}

/** One plain-language sentence (with any useful links) for the likely cause. */
export function causeSentence(cause: ExperienceCause, viewerId: number): ReactNode {
  const link = (to: string, label: string) => (
    <Link to={to} className="font-medium text-primary hover:underline">
      {label}
    </Link>
  );
  switch (cause.kind) {
    case "none":
      return t("Nothing stands out: starts are quick and playback is smooth.");
    case "not_enough_data":
      return t("There aren't enough measured plays yet to point at a cause.");
    case "failed_starts":
      return cause.reason
        ? tn(
            cause.count,
            "{count} play never reached a picture. The most common reason: {reason}",
            "{count} plays never reached a picture. The most common reason: {reason}",
            { reason: failedReason(cause.reason) },
          )
        : tn(
            cause.count,
            "{count} play never reached a picture; the viewer left while it was starting.",
            "{count} plays never reached a picture; the viewer left while they were starting.",
          );
    case "away_bitrate":
      if (cause.count) {
        return t("Ether lowered quality when the viewer's connection couldn't keep up.");
      }
      return tx(
        "Most viewing is away from home ({share}) at a high bitrate ({rate}). Set an {away} or a Mbps cap in their {limits}.",
        {
          share: pct(cause.remotePct),
          rate: formatMbps(cause.sourceKbps),
          away: link("/releases/profiles", t("Away profile")),
          limits: link(`/viewers/${viewerId}/limits`, t("limits")),
        },
      );
    case "transcode_device":
      return t("{share} of plays on {device} are converted because of {reason}.", {
        share: pct(cause.share),
        device: cause.device || t("one device"),
        reason: reasonPhrase(cause.reasonKind, cause.reasonDetail),
      });
    case "source_switches":
      return tx(
        "Playback switched sources {switches} times in {plays} plays, so the sources themselves are unreliable. Check {sources}.",
        {
          switches: String(cause.switches),
          plays: String(cause.plays),
          sources: link("/sources", t("Sources")),
        },
      );
    case "slow_starts":
      return t(
        "Starts are slow (median {time}) without one clear cause. Faster sources or a warm cache help most.",
        { time: formatSeconds(cause.medianMs) },
      );
    case "buffering":
      return tx(
        "Playback stalls {rate} with no other clear cause. Their connection may be too slow; try a Mbps cap in their {limits}.",
        {
          rate: formatPerHour(cause.perHour),
          limits: link(`/viewers/${viewerId}/limits`, t("limits")),
        },
      );
  }
}
