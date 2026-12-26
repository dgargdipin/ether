import type { SupportCapture, SupportFinish } from "../lib/api";

/**
 * Mock Problems endpoints (GET/POST /ether/api/problems…) with fixtures that
 * match the backend contract in internal/problems. The route handlers here
 * belong to the backend; add more fixture rows to FIXTURES freely.
 */

import { problemArea, type ProblemLogLine as LogLine, type TimelineEntry } from "../lib/problems";

type Result = { status: number; body: unknown; download?: { name: string; text: string } };

export type ProblemStatus = "open" | "resolved" | "muted";
export type Severity = "critical" | "warning" | "info";

export type Params = Record<string, string | number>;
export type Line = { label: string; labelKey?: string; labelParams?: Params };
export type Fix = Line & { href: string; kind: "link" | "action"; action?: string };
export type ProblemSummary = {
  id: string;
  ref?: string;
  type: string;
  severity: Severity;
  status: ProblemStatus;
  headline: string;
  headlineKey?: string;
  headlineParams?: Params;
  subject: { kind: string; id: string; name: string };
  affected: { viewers: number; devices: number; plays: number };
  occurrences: number;
  cameBack?: number;
  firstSeen: string;
  lastSeen: string;
  resolvedAt?: string;
};
export type Problem = ProblemSummary & {
  summary: string;
  summaryKey?: string;
  summaryParams?: Params;
  alreadyDone: Line[];
  fixes: Fix[];
  affectedDetail: {
    viewers: { id: string; name: string }[];
    devices: { id: string; name: string }[];
    titles: { key: string; title: string }[];
  };
  timeline: TimelineEntry[];
  error?: string;
  related: ProblemSummary[];
};

const MIN = 60_000;
const HOUR = 60 * MIN;
const DAY = 24 * HOUR;

/** Times are offsets in ms before "now", so screenshots always look recent. */
type Fixture = Omit<
  Problem,
  "firstSeen" | "lastSeen" | "resolvedAt" | "timeline" | "affected" | "related" | "ref"
> & {
  firstAgo: number;
  lastAgo: number;
  resolvedAgo?: number;
  plays?: number;
  timeline: (Omit<TimelineEntry, "at" | "logs"> & {
    ago: number;
    logs?: (Omit<LogLine, "at"> & { ago: number })[];
  })[];
};

const FIXTURES: Fixture[] = [
  {
    id: "prb_tv_never_started",
    type: "playback.never_started",
    severity: "warning",
    status: "open",
    headline: "Living Room TV couldn't start 3 titles",
    headlineKey: "problems.playback.never_started.headline",
    headlineParams: { name: "Living Room TV", count: 3 },
    subject: { kind: "device", id: "androidtv-living-room", name: "Living Room TV" },
    occurrences: 4,
    cameBack: 2,
    error: "usenet: article not found (430 No Such Article), segment 41 of 212",
    plays: 4,
    firstAgo: 2 * HOUR,
    lastAgo: 6 * MIN,
    summary:
      "Someone pressed Play on Living Room TV and it never began. The last reason was: part of the release is missing from the provider.",
    summaryKey: "problems.playback.never_started.summary",
    summaryParams: {
      name: "Living Room TV",
      reason: "part of the release is missing from the provider",
    },
    alreadyDone: [
      {
        label: "Tried other matching copies before giving up",
        labelKey: "problems.playback.never_started.done.tried_copies",
      },
      {
        label: "Recorded each attempt in Activity › History",
        labelKey: "problems.playback.never_started.done.recorded",
      },
      {
        label: "Turned on extra logging so the next time is easier to diagnose",
        labelKey: "problems.done.extra_logging",
      },
    ],
    fixes: [
      {
        label: "See these attempts in History",
        labelKey: "problems.playback.never_started.fix.history",
        href: "/activity/history",
        kind: "link",
      },
      {
        label: "Check your sources",
        labelKey: "problems.fix.check_sources",
        href: "/sources",
        kind: "link",
      },
    ],
    affectedDetail: {
      viewers: [
        { id: "7", name: "Sam" },
        { id: "9", name: "Alex" },
      ],
      devices: [{ id: "androidtv-living-room", name: "Living Room TV" }],
      titles: [
        { key: "60001", title: "Arrival" },
        { key: "60002", title: "The Grand Budapest Hotel" },
        { key: "70011", title: "Severance S02E03" },
      ],
    },
    timeline: [
      {
        ago: 2 * HOUR,
        kind: "occurrence",
        text: "Living Room TV couldn't start Arrival: part of the release is missing from the provider",
        detail: {
          reasonCode: "source_missing",
          stage: "prepare",
          "client.product": "Vela",
          releaseId: "rel_arrival_2160",
          playId: "play_tv_arrival_1",
          event: "playback.session.failed",
        },
        logs: [
          {
            ago: 2 * HOUR + 9_000,
            level: "INFO",
            msg: "resolver: resolve start",
            attrs: { title_key: "60001", has_preference: "false" },
          },
          {
            ago: 2 * HOUR + 4_000,
            level: "WARN",
            msg: "usenet: article not found",
            attrs: { title_key: "60001", provider: "Primary news server", segment: "41/212" },
          },
          {
            ago: 2 * HOUR + 1_000,
            level: "WARN",
            msg: "playback: every candidate failed",
            attrs: { title_key: "60001", candidates: "4" },
          },
        ],
      },
      {
        ago: 75 * MIN,
        kind: "occurrence",
        text: "Living Room TV couldn't start The Grand Budapest Hotel: part of the release is missing from the provider",
        detail: {
          reasonCode: "source_missing",
          stage: "prepare",
          event: "playback.session.failed",
        },
      },
      {
        ago: 40 * MIN,
        kind: "occurrence",
        text: "Living Room TV couldn't start Severance S02E03: the source took too long to respond",
        detail: {
          reasonCode: "timeout",
          stage: "open",
          playId: "play_tv_severance",
          event: "playback.session.failed",
        },
        logs: [
          {
            ago: 40 * MIN + 12_000,
            level: "DEBUG",
            msg: "resolver: play decision",
            attrs: { title_key: "70011", winner: "rel_3", candidates_rejected: "2" },
          },
          {
            ago: 40 * MIN + 2_000,
            level: "ERROR",
            msg: "stream: open timed out",
            attrs: { title_key: "70011", waited_ms: "30000" },
          },
        ],
      },
      {
        ago: 6 * MIN,
        kind: "occurrence",
        text: "Living Room TV couldn't start Arrival: part of the release is missing from the provider",
        detail: {
          reasonCode: "source_missing",
          stage: "prepare",
          event: "playback.session.failed",
        },
      },
    ],
  },
  {
    id: "prb_provider_auth",
    type: "provider.auth",
    severity: "critical",
    status: "open",
    headline: "Primary news server rejected Ether's sign-in",
    headlineKey: "problems.provider.auth.headline",
    headlineParams: { name: "Primary news server" },
    subject: { kind: "provider", id: "usenet-primary", name: "Primary news server" },
    occurrences: 2,
    firstAgo: 50 * MIN,
    lastAgo: 18 * MIN,
    summary:
      "Primary news server won't accept the saved account details, so nothing can be played through it. The password or key may have changed, or the account may have expired.",
    summaryKey: "problems.provider.auth.summary",
    summaryParams: { name: "Primary news server" },
    alreadyDone: [
      {
        label: "Stopped using this provider so other sources are tried first",
        labelKey: "problems.provider.auth.done.stopped",
      },
    ],
    fixes: [
      {
        label: "Update the account details",
        labelKey: "problems.fix.account_details",
        href: "/sources/usenet",
        kind: "link",
      },
    ],
    affectedDetail: { viewers: [], devices: [], titles: [] },
    timeline: [
      {
        ago: 50 * MIN,
        kind: "occurrence",
        text: "Primary news server rejected Ether's sign-in",
        detail: {
          kind: "usenet",
          statusCode: "481",
          error: "authentication failed",
          event: "provider.auth.rejected",
        },
        logs: [
          {
            ago: 50 * MIN + 1_000,
            level: "ERROR",
            msg: "usenet: login rejected",
            attrs: { provider: "Primary news server", code: "481", username: "[redacted]" },
          },
        ],
      },
      {
        ago: 18 * MIN,
        kind: "occurrence",
        text: "Primary news server rejected Ether's sign-in",
        detail: { kind: "usenet", statusCode: "481", event: "provider.auth.rejected" },
      },
    ],
  },
  {
    id: "prb_indexer_outage",
    type: "indexer.outage",
    severity: "warning",
    status: "open",
    headline: "Movie Indexer isn't answering",
    headlineKey: "problems.indexer.outage.headline",
    headlineParams: { name: "Movie Indexer" },
    subject: { kind: "indexer", id: "idx-movies", name: "Movie Indexer" },
    occurrences: 4,
    plays: 3,
    error: "Movie Indexer paused after repeated timeouts",
    firstAgo: 35 * MIN,
    lastAgo: 9 * MIN,
    summary:
      "Searches to Movie Indexer kept failing, so Ether paused it. New titles may not be found until it works again.",
    summaryKey: "problems.indexer.outage.summary",
    summaryParams: { name: "Movie Indexer" },
    alreadyDone: [
      { label: "Paused searches to this indexer", labelKey: "problems.indexer.outage.done.paused" },
      { label: "Kept searching your other indexers", labelKey: "problems.done.other_indexers" },
      { label: "Will try it again by itself", labelKey: "problems.indexer.outage.done.retry" },
    ],
    fixes: [
      {
        label: "Open indexer settings",
        labelKey: "problems.fix.indexer_settings",
        href: "/sources/indexers",
        kind: "link",
      },
    ],
    affectedDetail: {
      viewers: [
        { id: "7", name: "Sam" },
        { id: "12", name: "Jordan" },
        { id: "9", name: "Alex" },
      ],
      devices: [
        { id: "androidtv-living-room", name: "Living Room TV" },
        { id: "iphone-sam", name: "Sam's Phone" },
        { id: "roku-den", name: "Den Roku" },
      ],
      titles: [
        { key: "60001", title: "Arrival" },
        { key: "60014", title: "Past Lives" },
        { key: "60022", title: "The Zone of Interest" },
      ],
    },
    timeline: [
      {
        ago: 9 * MIN,
        kind: "occurrence",
        text: "Alex couldn't play The Zone of Interest on Den Roku: Movie Indexer paused after repeated timeouts",
        detail: {
          reasonCode: "search_paused",
          playId: "play_roku_zone",
          event: "playback.session.failed",
        },
      },
      {
        ago: 21 * MIN,
        kind: "occurrence",
        text: "Jordan couldn't play Past Lives on Sam's Phone: Movie Indexer paused after repeated timeouts",
        detail: {
          reasonCode: "search_paused",
          playId: "play_phone_pastlives",
          event: "playback.session.failed",
        },
      },
      {
        ago: 30 * MIN,
        kind: "occurrence",
        text: "Sam couldn't play Arrival on Living Room TV: Movie Indexer paused after repeated timeouts",
        detail: {
          reasonCode: "search_paused",
          playId: "play_tv_arrival_2",
          event: "playback.session.failed",
        },
      },
      {
        ago: 35 * MIN,
        kind: "occurrence",
        text: "Movie Indexer stopped answering after 5 failed requests",
        detail: {
          consecutiveFailures: "5",
          error: "indexer returned HTTP 503",
          event: "indexer.service.outage",
        },
        logs: [
          {
            ago: 35 * MIN + 20_000,
            level: "WARN",
            msg: "newznab: search failed",
            attrs: { indexer: "Movie Indexer", status: "503", latency_ms: "8120" },
          },
          {
            ago: 35 * MIN + 2_000,
            level: "WARN",
            msg: "newznab: circuit open",
            attrs: { indexer: "Movie Indexer", failures: "5" },
          },
        ],
      },
    ],
  },
  {
    id: "prb_backup_failed",
    type: "backup.failed",
    severity: "critical",
    status: "open",
    headline: "Backups are failing",
    headlineKey: "problems.backup.failed.headline",
    subject: { kind: "backup", id: "backup", name: "Backups" },
    occurrences: 3,
    firstAgo: 3 * DAY,
    lastAgo: 9 * HOUR,
    summary:
      "Ether couldn't save a backup. If something goes wrong with the server, recent changes could be lost.",
    summaryKey: "problems.backup.failed.summary",
    alreadyDone: [
      { label: "Kept your older backups", labelKey: "problems.backup.failed.done.kept" },
      { label: "Will try again by itself", labelKey: "problems.done.try_again" },
    ],
    fixes: [
      {
        label: "Back up now",
        labelKey: "problems.action.backup_now",
        href: "/ether/api/problems/prb_backup_failed/actions/backup-now",
        kind: "action",
        action: "backup-now",
      },
      {
        label: "Open backups",
        labelKey: "problems.fix.backups",
        href: "/maintenance/backups",
        kind: "link",
      },
    ],
    affectedDetail: { viewers: [], devices: [], titles: [] },
    timeline: [
      {
        ago: 3 * DAY,
        kind: "occurrence",
        text: "A backup couldn't be made",
        detail: {
          kind: "scheduled",
          error: "no space left on device",
          event: "system.backup.failed",
        },
      },
      {
        ago: 2 * DAY,
        kind: "occurrence",
        text: "A backup couldn't be made",
        detail: {
          kind: "scheduled",
          error: "no space left on device",
          event: "system.backup.failed",
        },
      },
      {
        ago: 9 * HOUR,
        kind: "occurrence",
        text: "A backup couldn't be made",
        detail: {
          kind: "scheduled",
          error: "no space left on device",
          event: "system.backup.failed",
        },
        logs: [
          {
            ago: 9 * HOUR + 3_000,
            level: "ERROR",
            msg: "backup: write snapshot",
            attrs: { err: "no space left on device", size_mb: "412" },
          },
        ],
      },
    ],
  },
  {
    id: "prb_phone_stalls",
    type: "playback.stalls",
    severity: "warning",
    status: "open",
    headline: "Sam's Phone keeps pausing to buffer",
    headlineKey: "problems.playback.stalls.headline",
    headlineParams: { name: "Sam's Phone" },
    subject: { kind: "device", id: "iphone-sam", name: "Sam's Phone" },
    occurrences: 5,
    plays: 0,
    firstAgo: 70 * MIN,
    lastAgo: 22 * MIN,
    summary:
      "Playback on Sam's Phone stopped to load more video 5 times. This usually means the connection to that device is too slow for the picture quality.",
    summaryKey: "problems.playback.stalls.summary",
    summaryParams: { name: "Sam's Phone", count: 5 },
    alreadyDone: [
      {
        label: "Kept the stream going and measured each pause",
        labelKey: "problems.playback.stalls.done.measured",
      },
    ],
    fixes: [
      {
        label: "Look at this device's Plays",
        labelKey: "problems.playback.stalls.fix.plays",
        href: "/activity/experience",
        kind: "link",
      },
      {
        label: "Lower quality for remote viewers",
        labelKey: "problems.playback.stalls.fix.remote_quality",
        href: "/playback",
        kind: "link",
      },
    ],
    affectedDetail: {
      viewers: [{ id: "7", name: "Sam" }],
      devices: [{ id: "iphone-sam", name: "Sam's Phone" }],
      titles: [{ key: "60003", title: "Oppenheimer" }],
    },
    timeline: [
      {
        ago: 70 * MIN,
        kind: "occurrence",
        text: "Sam's Phone paused to buffer during Oppenheimer (3 times in a short while)",
        detail: { bufferMs: "4200", "stream.bitrateKbps": "18000", "network.location": "wan" },
      },
      {
        ago: 40 * MIN,
        kind: "occurrence",
        text: "Sam's Phone paused to buffer during Oppenheimer",
        detail: { bufferMs: "6100", "network.location": "wan" },
      },
      {
        ago: 22 * MIN,
        kind: "occurrence",
        text: "Sam's Phone paused to buffer during Oppenheimer",
        detail: { bufferMs: "3900", "network.location": "wan" },
      },
    ],
  },
  {
    id: "prb_guide",
    type: "livetv.guide",
    severity: "warning",
    status: "open",
    headline: "The guide from Local Antenna isn't updating",
    headlineKey: "problems.livetv.guide.headline",
    headlineParams: { name: "Local Antenna" },
    subject: { kind: "guide", id: "src-antenna", name: "Local Antenna" },
    occurrences: 2,
    firstAgo: 14 * HOUR,
    lastAgo: 2 * HOUR,
    summary:
      "Ether couldn't download new guide data from Local Antenna. It is 14 hours old. Viewers may see old or missing programmes.",
    summaryKey: "problems.livetv.guide.summary_stale",
    summaryParams: { name: "Local Antenna", count: 14 },
    alreadyDone: [
      { label: "Kept showing the last guide it had", labelKey: "problems.livetv.guide.done.kept" },
      { label: "Will try again by itself", labelKey: "problems.done.try_again" },
    ],
    fixes: [
      {
        label: "Update the guide now",
        labelKey: "problems.action.refresh_guide",
        href: "/ether/api/problems/prb_guide/actions/refresh-guide",
        kind: "action",
        action: "refresh-guide",
      },
      {
        label: "Open guide data",
        labelKey: "problems.livetv.guide.fix.guide_data",
        href: "/livetv/guide-data",
        kind: "link",
      },
    ],
    affectedDetail: { viewers: [], devices: [], titles: [] },
    timeline: [
      {
        ago: 14 * HOUR,
        kind: "occurrence",
        text: "The guide from Local Antenna couldn't be updated",
        detail: { error: "guide download timed out", event: "livetv.guide.failed" },
      },
      {
        ago: 2 * HOUR,
        kind: "occurrence",
        text: "The guide from Local Antenna couldn't be updated",
        detail: {
          error: "guide download timed out",
          staleHours: "14",
          event: "livetv.guide.failed",
        },
      },
    ],
  },
  {
    id: "prb_stream_limit",
    type: "playback.stream_limit",
    severity: "info",
    status: "open",
    headline: "Viewers hit the stream limit",
    headlineKey: "problems.playback.stream_limit.headline",
    subject: { kind: "server", id: "streams", name: "Stream limit" },
    occurrences: 2,
    plays: 0,
    firstAgo: 5 * HOUR,
    lastAgo: 4 * HOUR,
    summary: "Plays were refused because the server already had 4 streams running.",
    summaryKey: "problems.playback.stream_limit.summary",
    summaryParams: { limit: "4" },
    alreadyDone: [
      {
        label: "Kept the streams already running",
        labelKey: "problems.playback.stream_limit.done.kept",
      },
    ],
    fixes: [
      {
        label: "Change the stream limit",
        labelKey: "problems.playback.stream_limit.fix.limit",
        href: "/playback",
        kind: "link",
      },
    ],
    affectedDetail: {
      viewers: [{ id: "11", name: "Jordan" }],
      devices: [{ id: "firetv-den", name: "Den Fire TV" }],
      titles: [],
    },
    timeline: [
      {
        ago: 5 * HOUR,
        kind: "occurrence",
        text: "A Play was refused because 4 streams were already running (2 times in a short while)",
        detail: { limit: "4", activeStreams: "4" },
      },
    ],
  },
  {
    id: "prb_crash",
    type: "server.crashed",
    severity: "critical",
    status: "resolved",
    headline: "Ether stopped unexpectedly",
    headlineKey: "problems.server.crashed.headline",
    subject: { kind: "server", id: "server", name: "Ether" },
    occurrences: 1,
    firstAgo: 2 * DAY,
    lastAgo: 2 * DAY,
    resolvedAgo: DAY,
    summary:
      "The server process ended without a normal shutdown and was started again. Anyone watching at the time was interrupted.",
    summaryKey: "problems.server.crashed.summary",
    alreadyDone: [
      { label: "Started again", labelKey: "problems.server.crashed.done.restarted" },
      {
        label: "Sent Server crashed to the destinations that want it",
        labelKey: "problems.server.crashed.done.alerted",
      },
    ],
    fixes: [
      {
        label: "Choose who gets crash alerts",
        labelKey: "problems.server.crashed.fix.alerts",
        href: "/notifications/channels",
        kind: "link",
      },
      {
        label: "Check for updates",
        labelKey: "problems.server.crashed.fix.updates",
        href: "/maintenance/updates",
        kind: "link",
      },
    ],
    affectedDetail: { viewers: [], devices: [], titles: [] },
    timeline: [
      {
        ago: 2 * DAY,
        kind: "occurrence",
        text: "Ether stopped unexpectedly and restarted",
        detail: { exitReason: "the previous run ended without a clean stop" },
      },
      {
        ago: DAY,
        kind: "recovery",
        text: "Nothing new happened for a while, so Ether marked this fixed",
      },
    ],
  },
  {
    id: "prb_plugin",
    type: "plugin.health",
    severity: "warning",
    status: "resolved",
    headline: "Sports Scores stopped working",
    headlineKey: "problems.plugin.health.headline",
    headlineParams: { name: "Sports Scores" },
    subject: { kind: "plugin", id: "org.example.sports", name: "Sports Scores" },
    occurrences: 1,
    firstAgo: 3 * DAY,
    lastAgo: 3 * DAY,
    resolvedAgo: 3 * DAY - 20 * MIN,
    summary:
      "The Sports Scores plugin isn't responding properly. What it adds to Ether may be missing.",
    summaryKey: "problems.plugin.health.summary",
    summaryParams: { name: "Sports Scores" },
    alreadyDone: [
      { label: "Restarted the plugin", labelKey: "problems.plugin.health.done.restarted" },
    ],
    fixes: [
      { label: "Open plugins", labelKey: "problems.fix.plugins", href: "/plugins", kind: "link" },
    ],
    affectedDetail: { viewers: [], devices: [], titles: [] },
    timeline: [
      {
        ago: 3 * DAY,
        kind: "occurrence",
        text: "Sports Scores stopped working properly",
        detail: { status: "unhealthy", restarts: "2", lastError: "health check timed out" },
      },
      { ago: 3 * DAY - 20 * MIN, kind: "recovery", text: "Sports Scores is working again" },
    ],
  },
  {
    id: "prb_cache",
    type: "cache.full",
    severity: "warning",
    status: "resolved",
    headline: "The cache is full",
    headlineKey: "problems.cache.full.headline",
    subject: { kind: "cache", id: "segments", name: "Cache" },
    occurrences: 1,
    firstAgo: 5 * DAY,
    lastAgo: 5 * DAY,
    resolvedAgo: 5 * DAY - 3 * HOUR,
    summary:
      "The space set aside for the cache is used up, so Ether has to throw away older video to make room. Starting titles may be slower.",
    summaryKey: "problems.cache.full.summary",
    alreadyDone: [
      {
        label: "Removed the oldest cached video first",
        labelKey: "problems.cache.full.done.oldest",
      },
    ],
    fixes: [
      {
        label: "Change the cache size",
        labelKey: "problems.fix.cache_size",
        href: "/cache",
        kind: "link",
      },
    ],
    affectedDetail: { viewers: [], devices: [], titles: [] },
    timeline: [
      {
        ago: 5 * DAY,
        kind: "occurrence",
        text: "The cache reached its size limit",
        detail: { percentUsed: "100", budgetBytes: "214748364800" },
      },
      { ago: 5 * DAY - 3 * HOUR, kind: "recovery", text: "The cache has room again" },
    ],
  },
  {
    id: "prb_signin",
    type: "auth.sign_in_failures",
    severity: "warning",
    status: "muted",
    headline: "Many failed sign-ins as guest",
    headlineKey: "problems.auth.sign_in_failures.headline",
    headlineParams: { name: "guest" },
    subject: { kind: "account", id: "guest", name: "guest" },
    occurrences: 6,
    firstAgo: 6 * DAY,
    lastAgo: 6 * DAY - 8 * MIN,
    resolvedAgo: 6 * DAY - 7 * MIN,
    summary:
      "Someone tried to sign in as guest and failed 6 times in a short time. It may be a forgotten password, or someone guessing.",
    summaryKey: "problems.auth.sign_in_failures.summary",
    summaryParams: { name: "guest", count: 6 },
    alreadyDone: [
      {
        label: "Slowed down further sign-in attempts",
        labelKey: "problems.auth.sign_in_failures.done.slowed",
      },
    ],
    fixes: [
      {
        label: "Review sign-in security",
        labelKey: "problems.auth.sign_in_failures.fix.security",
        href: "/viewers/security",
        kind: "link",
      },
    ],
    affectedDetail: { viewers: [], devices: [], titles: [] },
    timeline: [
      {
        ago: 6 * DAY,
        kind: "occurrence",
        text: "A sign-in as guest failed: wrong password (5 times in a short while)",
        detail: { method: "password", reason: "wrong password" },
      },
      {
        ago: 6 * DAY - 7 * MIN,
        kind: "action",
        text: "Muted: Ether won't record this kind of problem for guest again",
      },
    ],
  },
  {
    id: "prb_rejected_arrival",
    type: "playback.releases_rejected",
    severity: "warning",
    status: "open",
    headline: "No version of Arrival could be played",
    headlineKey: "problems.playback.releases_rejected.headline",
    headlineParams: { name: "Arrival" },
    subject: { kind: "title", id: "60001", name: "Arrival" },
    occurrences: 2,
    plays: 2,
    error: "None of the versions matched this title",
    firstAgo: 3 * HOUR,
    lastAgo: 25 * MIN,
    summary:
      "Ether found versions of Arrival, but none of them matched, so 2 Plays couldn't start.",
    summaryKey: "problems.playback.releases_rejected.summary",
    summaryParams: { name: "Arrival", count: 2 },
    alreadyDone: [
      {
        label: "Checked every version it found",
        labelKey: "problems.playback.releases_rejected.done.checked",
      },
    ],
    fixes: [
      {
        label: "Review versions of this title",
        labelKey: "problems.playback.releases_rejected.fix.versions",
        href: "/releases",
        kind: "link",
      },
      {
        label: "Review playback settings",
        labelKey: "problems.fix.playback_settings",
        href: "/playback",
        kind: "link",
      },
    ],
    affectedDetail: {
      viewers: [{ id: "9", name: "Alex" }],
      devices: [{ id: "roku-den", name: "Den Roku" }],
      titles: [{ key: "60001", title: "Arrival" }],
    },
    timeline: [
      {
        ago: 3 * HOUR,
        kind: "occurrence",
        text: "Alex couldn't play Arrival on Den Roku: None of the versions matched this title",
        detail: {
          reasonCode: "no_matching_version",
          playId: "play_roku_arrival_1",
          event: "playback.session.failed",
        },
      },
      {
        ago: 25 * MIN,
        kind: "occurrence",
        text: "Alex couldn't play Arrival on Den Roku: None of the versions matched this title",
        detail: {
          reasonCode: "no_matching_version",
          playId: "play_roku_arrival_2",
          event: "playback.session.failed",
        },
      },
    ],
  },
  {
    id: "prb_server_error",
    type: "server.error",
    severity: "warning",
    status: "open",
    headline: "The same error keeps coming up in Artwork",
    headlineKey: "problems.server.error.headline",
    headlineParams: { name: "Artwork" },
    subject: { kind: "log", id: "log:artwork:9f3c", name: "Artwork" },
    occurrences: 7,
    error: "artwork: thumbnail cache write failed: no space left on device",
    firstAgo: 70 * MIN,
    lastAgo: 12 * MIN,
    summary: "Ether logged this error 7 times: artwork: thumbnail cache write failed",
    summaryKey: "problems.server.error.summary",
    summaryParams: { count: 7, message: "artwork: thumbnail cache write failed" },
    alreadyDone: [
      {
        label: "Saved the log lines from around each time it happened",
        labelKey: "problems.server.error.done.saved",
      },
    ],
    fixes: [
      {
        label: "Open the logs",
        labelKey: "problems.server.error.fix.logs",
        href: "/problems/logs",
        kind: "link",
      },
    ],
    affectedDetail: { viewers: [], devices: [], titles: [] },
    timeline: [
      {
        ago: 70 * MIN,
        kind: "occurrence",
        text: "Ether logged this error 3 more times: artwork: thumbnail cache write failed",
        detail: {
          message: "artwork: thumbnail cache write failed",
          error: "no space left on device",
        },
        logs: [0, 1, 2].map((offset) => ({
          ago: 70 * MIN + offset * 5000,
          level: "ERROR",
          msg: "artwork: thumbnail cache write failed",
          attrs: { component: "artwork", err: "no space left on device" },
        })),
      },
      {
        ago: 12 * MIN,
        kind: "occurrence",
        text: "Ether logged this error 4 more times: artwork: thumbnail cache write failed",
        detail: {
          message: "artwork: thumbnail cache write failed",
          error: "no space left on device",
        },
      },
    ],
  },
];

function iso(now: number, ago: number) {
  return new Date(now - ago).toISOString();
}

function materialize(f: Fixture, now: number, ref: string): Problem {
  const { firstAgo, lastAgo, resolvedAgo, plays, timeline, ...rest } = f;
  return {
    ...rest,
    ref,
    related: [],
    affected: {
      viewers: f.affectedDetail.viewers.length,
      devices: f.affectedDetail.devices.length,
      plays: plays ?? 0,
    },
    firstSeen: iso(now, firstAgo),
    lastSeen: iso(now, lastAgo),
    ...(resolvedAgo !== undefined && f.status !== "open"
      ? { resolvedAt: iso(now, resolvedAgo) }
      : {}),
    timeline: timeline.map(({ ago, logs, ...e }) => ({
      ...e,
      at: iso(now, ago),
      ...(logs ? { logs: logs.map(({ ago: la, ...l }) => ({ ...l, at: iso(now, la) })) } : {}),
    })),
  };
}

function summaryOf(p: Problem): ProblemSummary {
  const {
    summary: _summary,
    summaryKey: _summaryKey,
    summaryParams: _summaryParams,
    alreadyDone: _done,
    fixes: _fixes,
    affectedDetail: _detail,
    timeline: _timeline,
    error: _error,
    related: _related,
    ...rest
  } = p;
  return rest;
}

/** Problems that share a title or a release with p, newest first (the server's scopes). */
function relatedTo(p: Problem, all: Iterable<Problem>): ProblemSummary[] {
  const scopes = (x: Problem) =>
    new Set([
      ...x.affectedDetail.titles.map((t) => `title:${t.key}`),
      ...x.timeline.flatMap((e) => (e.detail?.releaseId ? [`release:${e.detail.releaseId}`] : [])),
    ]);
  const mine = scopes(p);
  return [...all]
    .filter((o) => o.id !== p.id && [...scopes(o)].some((s) => mine.has(s)))
    .sort((a, b) => b.lastSeen.localeCompare(a.lastSeen))
    .slice(0, 10)
    .map(summaryOf);
}

function consolidatedFixture(f: Fixture): Fixture {
  if (["prb_cache", "prb_rejected_arrival", "prb_server_error"].includes(f.id)) {
    return { ...f, status: "resolved", resolvedAgo: 0 };
  }
  if (f.id !== "prb_tv_never_started") return f;
  const reason = "No release matched this viewer's quality profile (4K)";
  return {
    ...f,
    headline: `Couldn't start playing (4 attempts): ${reason}`,
    headlineKey: "problems.playback.never_started.grouped_headline",
    headlineParams: { count: 4, reason },
    subject: { kind: "cause", id: "quality_profile:4k", name: "4K" },
    summary: reason,
    summaryKey: undefined,
    summaryParams: undefined,
    error: undefined,
    fixes: [
      {
        label: "Change the quality profile",
        labelKey: "problems.playback.fix.quality_profile",
        href: "/releases/profiles",
        kind: "link",
      },
    ],
    timeline: f.timeline.map(({ ago, kind }) => ({ ago, kind, text: reason })),
  };
}

const sourceCooldownFixture: Fixture = {
  id: "prb_source_cooldown",
  type: "provider.throttled",
  severity: "warning",
  status: "open",
  headline: "TorBox asked Ether to slow down",
  headlineKey: "problems.provider.throttled.headline",
  headlineParams: { name: "TorBox" },
  subject: { kind: "provider", id: "torbox", name: "TorBox" },
  occurrences: 1,
  firstAgo: MIN,
  lastAgo: MIN,
  summary: "TorBox asked Ether to slow down. Ether will try this account again at 16:42.",
  summaryKey: "problems.source.rate_limit.summary",
  summaryParams: { name: "TorBox", time: "16:42" },
  alreadyDone: [
    { label: "Waited before asking again", labelKey: "problems.provider.throttled.done.waited" },
  ],
  fixes: [],
  affectedDetail: { viewers: [], devices: [], titles: [] },
  timeline: [{ ago: MIN, kind: "occurrence", text: "TorBox asked Ether to slow down until 16:42" }],
};

const viewerReportFixture: Fixture = {
  id: "prb_viewer_release",
  type: "viewer.release_report",
  severity: "warning",
  status: "open",
  headline: "Viewer reported a bad copy of Arrival",
  headlineKey: "problems.viewer.release_report.headline",
  headlineParams: { name: "Arrival" },
  subject: { kind: "release", id: "arrival-web", name: "Arrival" },
  occurrences: 1,
  firstAgo: 2 * MIN,
  lastAgo: 2 * MIN,
  plays: 1,
  summary: "Reported copy: Arrival.2016.1080p.WEB-DL",
  summaryKey: "problems.viewer.release_report.summary",
  summaryParams: { name: "Arrival.2016.1080p.WEB-DL" },
  alreadyDone: [
    {
      label: "Saved the report and recent play details",
      labelKey: "problems.viewer.release_report.done.saved",
    },
  ],
  fixes: [
    {
      label: "Block release",
      labelKey: "problems.action.block_release",
      kind: "action",
      action: "block-release",
      href: "/ether/api/problems/prb_viewer_release/actions/block-release",
    },
    {
      label: "View blocked copies",
      labelKey: "problems.viewer.release_report.fix.blocklist",
      kind: "link",
      href: "/releases/blocklist",
    },
  ],
  affectedDetail: {
    viewers: [{ id: "1", name: "Sam Rivera" }],
    titles: [{ key: "1000000000000329", title: "Arrival" }],
    devices: [],
  },
  timeline: [
    {
      ago: 2 * MIN,
      kind: "occurrence",
      text: "Sound out of sync",
      detail: {
        viewer: "Sam Rivera",
        reportReason: "out_of_sync",
        note: "The sound is a couple of seconds behind the picture.",
      },
    },
  ],
};

const sharedDatabaseFolderFixture: Fixture = {
  id: "prb_shared_database_folder",
  type: "system.database_shared_folder",
  severity: "warning",
  status: "open",
  headline: "Ether's database is on a shared folder",
  headlineKey: "problems.system.database_shared_folder.headline",
  subject: { kind: "database", id: "sqlite-data-folder", name: "virtiofs" },
  occurrences: 1,
  firstAgo: MIN,
  lastAgo: MIN,
  summary:
    "The shared folder (virtiofs) can interrupt library updates. Move /config to a named Docker volume for reliable storage.",
  summaryKey: "problems.system.database_shared_folder.summary_docker",
  summaryParams: { name: "virtiofs" },
  alreadyDone: [
    {
      label: "Switched to safer database settings for this folder",
      labelKey: "problems.system.database_shared_folder.done.safer_settings",
    },
  ],
  fixes: [
    {
      kind: "link",
      href: "https://github.com/braedonsaunders/ether/blob/main/docs/install.md#docker",
      label: "Open the storage setup guide",
      labelKey: "problems.system.database_shared_folder.fix.guide",
    },
  ],
  affectedDetail: { viewers: [], devices: [], titles: [] },
  timeline: [{ ago: MIN, kind: "occurrence", text: "Ether's database is on a shared folder" }],
};

export const windowsMappedCacheError =
  "Ether runs as a Windows service and can't see mapped drives. Use the network path, such as \\\\nas\\share\\folder.";

const cacheFallbackFixture: Fixture = {
  id: "prb_cache_folder_unavailable",
  type: "cache.folder_unavailable",
  severity: "warning",
  status: "open",
  headline: "Ether couldn't open the cache folder",
  headlineKey: "problems.cache.folder_unavailable.headline",
  subject: { kind: "cache", id: "cache-folder-standalone", name: "Z:\\" },
  occurrences: 1,
  firstAgo: MIN,
  lastAgo: MIN,
  summary: `Ether is using its default cache folder because it couldn't open Z:\\. ${windowsMappedCacheError}`,
  summaryKey: "problems.cache.folder_unavailable.summary",
  summaryParams: { name: "Z:\\", reason: windowsMappedCacheError },
  alreadyDone: [],
  fixes: [
    {
      kind: "link",
      href: "/cache",
      label: "Open Cache settings",
      labelKey: "problems.cache.folder_unavailable.fix.settings",
    },
  ],
  affectedDetail: { viewers: [], devices: [], titles: [] },
  timeline: [{ ago: MIN, kind: "occurrence", text: windowsMappedCacheError }],
};

export function createProblemsMock(
  opts: {
    empty?: boolean;
    recording?: "finished" | "expired";
    consolidated?: boolean;
    sourceCooldown?: boolean;
    sharedDatabaseFolder?: boolean;
    cacheFolderFallback?: boolean;
    viewerReports?: boolean;
  } = {},
) {
  const now = Date.now();
  const problems = new Map<string, Problem>();
  // Short references number problems by when they first happened.
  const fixtures = [
    ...FIXTURES,
    ...(opts.cacheFolderFallback ? [cacheFallbackFixture] : []),
    ...(opts.sharedDatabaseFolder ? [sharedDatabaseFolderFixture] : []),
    ...(opts.sourceCooldown ? [sourceCooldownFixture] : []),
    ...(opts.viewerReports ? [viewerReportFixture] : []),
  ];
  const byAge = [...fixtures].sort((a, b) => b.firstAgo - a.firstAgo);
  if (!opts.empty)
    for (const f of fixtures)
      problems.set(
        f.id,
        materialize(
          opts.consolidated ? consolidatedFixture(f) : f,
          now,
          `P-${20 + byAge.indexOf(f) + 1}`,
        ),
      );

  const stamp = () => new Date().toISOString();
  const note = (p: Problem, kind: TimelineEntry["kind"], text: string) =>
    p.timeline.push({ at: stamp(), kind, text });
  const counts = () => {
    let open = 0;
    let resolved = 0;
    for (const p of problems.values()) {
      if (p.status === "open") open++;
      else resolved++;
    }
    return { open, resolved };
  };
  const summary = () => {
    const open = [...problems.values()].filter((p) => p.status === "open");
    return { open: open.length, critical: open.filter((p) => p.severity === "critical").length };
  };

  function handle(
    method: string,
    seg: string[],
    q: URLSearchParams,
    body?: unknown,
  ): Result | null {
    if (seg[0] === "support") return support(method, seg, body);
    if (seg[0] !== "problems") return null;
    const route = `${method} ${seg.length}`;
    // The list's filters, shared by Resolve all so it clears what is shown.
    const filtered = (status: string) => {
      const text = (q.get("q") ?? "").trim().toLowerCase();
      const ref = /^p-?(\d+)$/.exec(text)?.[1];
      const type = q.get("type") ?? "";
      const matching = [...problems.values()]
        .filter((p) => (status === "open" ? p.status === "open" : p.status !== "open"))
        .filter((p) => !type || p.type === type)
        .filter(
          (p) =>
            !text ||
            (ref ? p.ref === `P-${Number(ref)}` : false) ||
            (!ref && p.headline.toLowerCase().includes(text)) ||
            (!ref && p.subject.name.toLowerCase().includes(text)) ||
            (!ref && p.type.includes(text)),
        )
        .sort((a, b) => b.lastSeen.localeCompare(a.lastSeen));
      const severity = q.get("severity");
      const area = q.get("area");
      const items = matching.filter(
        (p) => (!severity || p.severity === severity) && (!area || problemArea(p.type) === area),
      );
      return { matching, items };
    };
    if (route === "POST 2" && seg[1] === "resolve-all") {
      const ids = (body as { ids?: unknown } | undefined)?.ids;
      const selected = Array.isArray(ids) ? new Set(ids) : undefined;
      const items = filtered("open").items.filter((p) => !selected || selected.has(p.id));
      for (const p of items) {
        p.status = "resolved";
        p.resolvedAt = stamp();
        note(p, "action", "Marked fixed");
      }
      return { status: 200, body: { resolved: items.length } };
    }
    if (route === "GET 1") {
      const status = q.get("status") || "open";
      const limit = Math.min(Number(q.get("limit")) || 50, 200);
      const offset = Number(q.get("cursor") ?? 0) || 0;
      const { matching, items } = filtered(status);
      const areas = [...new Set(matching.map((p) => problemArea(p.type)))];
      const page = items.slice(offset, offset + limit).map(summaryOf);
      return {
        status: 200,
        body: {
          items: page,
          areas: offset ? [] : areas,
          ...(offset + limit < items.length ? { nextCursor: String(offset + limit) } : {}),
          counts: counts(),
        },
      };
    }
    if (route === "GET 2" && seg[1] === "summary") return { status: 200, body: summary() };
    const p = seg[1] ? problems.get(decodeURIComponent(seg[1])) : undefined;
    if (!p)
      return { status: 404, body: { error: { code: "not_found", message: "Problem not found" } } };
    if (route === "GET 2")
      return { status: 200, body: { ...p, related: relatedTo(p, problems.values()) } };
    if (route === "GET 3" && seg[2] === "bundle") {
      const lines = p.timeline.map((e) => `${e.at}  ${e.kind.padEnd(10)} ${e.text}`);
      return {
        status: 200,
        body: null,
        download: {
          name: `ether-problem-${p.id}.zip`,
          text: `${p.headline}\n${p.summary}\n\n${lines.join("\n")}\n`,
        },
      };
    }
    if (method !== "POST") return null;
    switch (seg[2]) {
      case "resolve":
        if (p.status === "open") {
          p.status = "resolved";
          p.resolvedAt = stamp();
          note(p, "action", "Marked fixed");
        }
        return { status: 200, body: p };
      case "reopen":
        if (p.status !== "open") {
          p.status = "open";
          delete p.resolvedAt;
          p.lastSeen = stamp();
          note(p, "action", "Reopened");
        }
        return { status: 200, body: p };
      case "mute":
        p.status = "muted";
        p.resolvedAt = stamp();
        note(
          p,
          "action",
          `Muted: Ether won't record this kind of problem for ${p.subject.name} again`,
        );
        return { status: 200, body: p };
      case "ask":
        return {
          status: 200,
          body: {
            prompt: `Ether noticed a problem on my server. Explain in plain words what the evidence suggests. Include steps only when they use confirmed controls in the Ether console. If the evidence points to a server problem I cannot fix in the console, explain what happened and leave out repair steps.\n\nProblem ${p.ref}: ${p.headline}\nWhat Ether says: ${p.summary}\nAffected: ${p.affected.viewers} viewers, ${p.affected.devices} devices, ${p.affected.plays} Plays.`,
          },
        };
      case "actions": {
        const fix = p.fixes.find((f) => f.kind === "action" && f.action === seg[3]);
        if (!fix)
          return {
            status: 404,
            body: {
              error: { code: "not_found", message: "This fix isn't available for this problem." },
            },
          };
        if (fix.action === "block-release") {
          p.status = "resolved";
          p.resolvedAt = stamp();
        }
        note(p, "action", `${fix.label} (started from this page)`);
        return { status: 202, body: p };
      }
    }
    return null;
  }

  // Record a problem: one capture at a time, owned by the console.
  const DEVICES = [
    {
      id: "dev_living_room",
      name: "Living Room TV",
      product: "Plex for Apple TV",
      version: "8.45",
      lastSeen: stamp(),
    },
    {
      id: "dev_bedroom",
      name: "Bedroom Fire TV",
      product: "Jellyfin for Fire TV",
      version: "0.18.11",
      lastSeen: stamp(),
    },
  ];
  type Capture = {
    id: string;
    state: string;
    autoFinished?: boolean;
    flags: SupportFinish;
    deviceConfirmed: boolean;
    startedAt: string;
    deadline: string;
    finishedAt?: string;
    category: string;
    note?: string;
    device?: (typeof DEVICES)[number];
    discovery: (typeof DEVICES)[number][];
    observations: SupportCapture["observations"];
    hypotheses: { code: string; text: string; at?: string }[];
    coverage: { collector: string; status: string; detail: string }[];
    preview?: unknown;
    problemId?: string;
  };
  const captures = new Map<string, Capture>();
  const playlistWithoutDelivery =
    "Ether saw a playlist request but could not match it to any video or audio sent.";

  let captureSeq = 0;
  const STEPS: [string, string, string?][] = [
    ["playback.requested", "Play was pressed", "/library/metadata/4821"],
    ["source.chosen", "Ether picked a copy to play"],
    [
      "stream.requested",
      "The app asked for the video stream",
      "/video/:/transcode/universal/start.m3u8",
    ],
    ["encoder.started", "Video conversion started"],
    ["media.bytes", "Ether sent video"],
    ["timeline.received", "The app reported where it was in the video", "/:/timeline"],
  ];
  const observe = (c: Capture) => {
    const seconds = (Date.now() - Date.parse(c.startedAt)) / 1000;
    const shown = Math.min(STEPS.length, 1 + Math.floor(seconds / 5));
    const recent = STEPS.slice(0, shown).map(([kind, textKey, route], i) => ({
      at: new Date(Date.parse(c.startedAt) + i * 5000).toISOString(),
      kind,
      textKey,
      ...(route ? { route } : {}),
      ...(kind === "timeline.received" ? { count: 4 } : {}),
    }));
    c.observations = [
      {
        at: new Date(Date.parse(c.startedAt) - 7000).toISOString(),
        kind: "request.started",
        textKey: "Ether received a playback request",
        route: c.deviceConfirmed
          ? "/video/:/transcode/universal/start.m3u8"
          : "/video/:/transcode/universal/*",
        uncorrelated: !c.deviceConfirmed,
        beforeRecording: true,
      },
      {
        at: new Date(Date.parse(c.startedAt) - 5000).toISOString(),
        kind: "server.signal",
        textKey: "Ether waited to write to the database",
        code: "sqlite writer waited",
        durationMs: 2100,
        beforeRecording: true,
      },
      ...recent,
    ];
    const playlist = c.observations.find((o) => o.kind === "stream.requested");
    c.hypotheses =
      playlist && !c.observations.some((o) => o.kind === "media.bytes")
        ? [{ code: "playlist_without_delivery", text: playlistWithoutDelivery, at: playlist.at }]
        : [];
  };
  const recordProblem = (c: Capture): string => {
    const id = `prb_rec_${c.id}`;
    const at = stamp();
    const name = c.device?.name ?? "";
    const category = ["playback", "picture", "subtitles", "library"].includes(c.category)
      ? c.category
      : "other";
    const summaryText: Record<string, string> = {
      playback: "You recorded a problem with playback.",
      picture: "You recorded a problem with the picture.",
      subtitles: "You recorded a problem with subtitles.",
      library: "You recorded a problem with the library.",
      other: "You recorded a problem.",
    };
    const refs = [...problems.values()].map((x) => Number(x.ref?.slice(2)) || 0);
    const problem: Problem = {
      id,
      ref: problems.get(id)?.ref ?? `P-${Math.max(20, ...refs) + 1}`,
      related: [],
      type: "recorded",
      severity: "warning",
      status: "open",
      headline: name ? `You recorded a problem on ${name}` : "You recorded a problem",
      headlineKey: name ? "problems.recorded.headline_device" : "problems.recorded.headline",
      ...(name ? { headlineParams: { name } } : {}),
      subject: c.device
        ? { kind: "device", id: c.device.id, name }
        : { kind: "recording", id: c.id, name: "" },
      affected: { viewers: 0, devices: c.device ? 1 : 0, plays: 0 },
      occurrences: 1,
      firstSeen: c.startedAt,
      lastSeen: at,
      summary: `${summaryText[category]} The timeline shows what the device and Ether did while you recorded.`,
      summaryKey: `problems.recorded.summary.${category}`,
      alreadyDone: [
        {
          label: "Saved what the device and Ether did while you recorded",
          labelKey: "problems.recorded.done.timeline",
        },
        {
          label: "Kept the server's log lines from the recording",
          labelKey: "problems.recorded.done.logs",
        },
      ],
      fixes: [
        {
          label: "Open the server logs",
          labelKey: "problems.recorded.fix.logs",
          href: "/problems/logs",
          kind: "link",
        },
      ],
      affectedDetail: {
        viewers: [],
        devices: c.device ? [{ id: c.device.id, name }] : [],
        titles: [],
      },
      timeline: [
        {
          at: c.startedAt,
          kind: "action",
          text: "You started recording",
          textKey: "You started recording",
          ...(c.note ? { detail: { note: c.note } } : {}),
        },
        ...c.observations.map((o) => {
          const detail: Record<string, string> = {};
          if (o.route) detail.route = o.route;
          if (o.status) detail.status = String(o.status);
          if (o.beforeRecording) detail.beforeRecording = "true";
          if (o.beforeRecording && o.durationMs) detail.durationMs = String(o.durationMs);
          if (o.uncorrelated) detail.device = "Device not identified.";
          if (o.outcome) detail.outcome = o.outcome;
          const textKey = o.textKey ?? "The app made a request";
          return {
            at: o.at,
            kind: "event" as const,
            text: textKey + (o.count && o.count > 1 ? ` (${o.count} times)` : ""),
            textKey,
            count: o.count,
            detail,
          };
        }),
        ...c.hypotheses.map((h) => ({
          at: h.at ?? at,
          kind: "event" as const,
          text: h.text,
          textKey: h.text,
        })),
        {
          at,
          kind: "action",
          text: "You finished recording",
          textKey: "You finished recording",
          logs: [
            {
              at: c.startedAt,
              level: "INFO",
              msg: "playback: session started",
              attrs: { client: c.device?.product ?? "unknown" },
            },
            {
              at,
              level: "WARN",
              msg: "transcode: segment late",
              attrs: { segment: "14", waited: "6.2s" },
            },
          ],
        },
      ],
    };
    problems.set(id, problem);
    return id;
  };

  function seal(c: Capture) {
    c.coverage = [
      { collector: "server", status: "complete", detail: "Server logs saved" },
      {
        collector: "protocols",
        status: "partial",
        detail: "Playback details may be limited when Ether cannot identify the device.",
      },
    ];
    c.preview = {
      files: ["summary.txt", "server.log", "timeline.json"],
      identity: {
        usernamesIncluded: c.flags.includeUsernames,
        addressesIncluded: c.flags.includeAddresses,
        titlesIncluded: c.flags.includeTitles,
        explanation: c.flags.includeTitles ? "Titles and source names are in the ZIP." : "",
      },
      redaction: "Tokens, passwords and links are removed.",
    };
  }

  function support(method: string, seg: string[], body?: unknown): Result | null {
    const notFound = {
      status: 404,
      body: {
        error: {
          code: "recording_unavailable",
          message: "This recording is no longer available. Start a new one.",
        },
      },
    };
    if (method === "GET" && seg[1] === "devices")
      return { status: 200, body: { devices: DEVICES } };
    if (seg[1] !== "captures") return null;
    if (method === "POST" && seg.length === 2) {
      const req = (body ?? {}) as Partial<SupportFinish> & {
        deviceId?: string;
        category?: string;
        note?: string;
      };
      const device = DEVICES.find((d) => d.id === req.deviceId);
      const previewDeadline = captureSeq === 0 && opts.recording;
      const now = Date.now() - (previewDeadline ? 60 * MIN : 0);
      const c: Capture = {
        id: `cap${++captureSeq}`,
        state: "recording",
        deviceConfirmed: Boolean(device),
        startedAt: new Date(now).toISOString(),
        deadline: new Date(now + 60 * MIN).toISOString(),
        flags: {
          includeTitles: !!req.includeTitles,
          includeUsernames: !!req.includeUsernames,
          includeAddresses: !!req.includeAddresses,
        },
        category: req.category || "other",
        ...(req.note ? { note: req.note } : {}),
        ...(device ? { device } : {}),
        discovery: device ? [] : DEVICES,
        observations: [],
        hypotheses: [],
        coverage: [],
      };
      observe(c);
      if (previewDeadline !== "expired") captures.set(c.id, c);
      return { status: 200, body: c };
    }
    const c = seg[2] ? captures.get(seg[2]) : undefined;
    if (!c) return notFound;
    if (c.state === "recording" && Date.now() >= Date.parse(c.deadline)) {
      observe(c);
      c.state = "finished";
      c.autoFinished = true;
      c.finishedAt = c.deadline;
      seal(c);
    }
    if (method === "DELETE" && seg.length === 3) {
      captures.delete(c.id);
      return { status: 200, body: { ok: true } };
    }
    if (method === "GET" && seg.length === 3) {
      if (c.state === "recording") observe(c);
      return { status: 200, body: c };
    }
    if (method === "GET" && seg[3] === "archive")
      return {
        status: 200,
        body: null,
        download: { name: "ether-support.zip", text: "mock support bundle" },
      };
    if (method === "PATCH" && seg[3] === "flags") {
      if (c.state !== "recording")
        return { status: 409, body: { error: { code: "not_recording" } } };
      c.flags = body as SupportFinish;
      return { status: 204, body: null };
    }
    if (method !== "POST") return null;
    if (seg[3] === "device") {
      const device = DEVICES.find((d) => d.id === (body as { deviceId?: string })?.deviceId);
      if (device) {
        c.device = device;
        c.deviceConfirmed = true;
        c.discovery = [];
      }
      return { status: 200, body: c };
    }
    if (seg[3] === "finish") {
      if (!c.problemId) {
        if (c.state === "recording") {
          observe(c);
          c.state = "finished";
          c.finishedAt = stamp();
        }
        c.flags = body as SupportFinish;
        c.autoFinished = false;
        seal(c);
        c.problemId = recordProblem(c);
      }
      return { status: 200, body: c };
    }
    return null;
  }

  return { handle, summary };
}
