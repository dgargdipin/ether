/**
 * Problems: what Ether noticed going wrong, grouped one entry per cause, with
 * the evidence and a recommended fix. Types mirror the owner API under
 * /ether/api/problems.
 */
import { useSyncExternalStore } from "react";
import { localized, t, tc } from "../i18n";
import type { AdminsSession } from "./admins";
import { API_BASE, apiBlob, apiFetch } from "./api";
import type { HealthLevel } from "./health";
import { translateConfigMessage } from "./config-fields";
import { formatNumber } from "./format";
import { PROBLEM_TEXT } from "./problemText";
import { differentTitleReason } from "./quality-fallback";
import { useStreamEvent } from "./stream";

export type ProblemSeverity = "critical" | "warning" | "info";
export type ProblemStatus = "open" | "resolved" | "muted";

export interface ProblemSummary {
  id: string;
  /** Short reference shown in the console ("P-12"); never sent to players. */
  ref?: string;
  client?: { reportId: string; viewer: string; device: string; appVersion: string };
  type: string;
  severity: ProblemSeverity;
  status: ProblemStatus;
  headline: string;
  headlineKey?: string;
  headlineParams?: ProblemTextParams;
  subject: { kind: string; id: string; name: string };
  affected: { viewers: number; devices: number; plays: number };
  occurrences: number;
  /** How often the problem came back after it was resolved. */
  cameBack?: number;
  firstSeen: string;
  lastSeen: string;
  resolvedAt?: string;
}

export type ProblemTextParams = Record<string, string | number>;

/** One line of problem copy: the English, and the key it is translated from. */
export interface ProblemLine {
  label: string;
  labelKey?: string;
  labelParams?: ProblemTextParams;
}

export interface ProblemFix extends ProblemLine {
  href: string;
  kind: "link" | "action";
  action?: string;
}

export interface ProblemLogLine {
  at: string;
  level: string;
  msg: string;
  attrs: Record<string, string>;
}

export interface TimelineEntry {
  at: string;
  kind: "occurrence" | "event" | "action" | "recovery";
  text: string;
  textKey?: string;
  count?: number;
  detail?: Record<string, string>;
  logs?: ProblemLogLine[];
}

export interface Problem extends ProblemSummary {
  summary: string;
  summaryKey?: string;
  summaryParams?: ProblemTextParams;
  alreadyDone: ProblemLine[];
  fixes: ProblemFix[];
  affectedDetail: {
    viewers: { id: string; name: string }[];
    devices: { id: string; name: string }[];
    titles: { key: string; title: string }[];
  };
  timeline: TimelineEntry[];
  /** The latest technical error, as the source reported it. */
  error?: string;
  /** Other problems that touched the same titles or releases. */
  related: ProblemSummary[];
}

export interface ProblemList {
  items: ProblemSummary[];
  areas: ProblemArea[];
  nextCursor?: string;
  counts: { open: number; resolved: number };
}

export interface ProblemCounts {
  open: number;
  critical: number;
}

const enc = encodeURIComponent;

export const problemsApi = {
  list: (
    params: {
      status: "open" | "resolved";
      q?: string;
      type?: string;
      severity?: string;
      area?: string;
      limit?: number;
      cursor?: string;
    },
    signal?: AbortSignal,
  ) => {
    const query = new URLSearchParams();
    for (const [key, value] of Object.entries(params)) {
      if (value !== undefined && value !== "") query.set(key, String(value));
    }
    return apiFetch<ProblemList>(`/problems?${query}`, { signal });
  },
  get: (id: string, signal?: AbortSignal) =>
    apiFetch<Problem>(`/problems/${enc(id)}`, { signal }).then(normalizeProblem),
  summary: (signal?: AbortSignal) => apiFetch<ProblemCounts>("/problems/summary", { signal }),
  resolve: (id: string) =>
    apiFetch<Pick<Problem, "status">>(`/problems/${enc(id)}/resolve`, { method: "POST" }),
  /** Resolves every open problem that matches the filters; answers how many. */
  resolveAll: (params: { q?: string; type?: string; severity?: string; area?: string }) => {
    const query = new URLSearchParams();
    for (const [key, value] of Object.entries(params)) {
      if (value !== undefined && value !== "") query.set(key, String(value));
    }
    const qs = query.toString();
    return apiFetch<{ resolved: number }>(`/problems/resolve-all${qs ? `?${qs}` : ""}`, {
      method: "POST",
    });
  },
  /** Resolves the selected problems that are still open; answers how many. */
  resolveSelected: (ids: string[]) =>
    apiFetch<{ resolved: number }>("/problems/resolve-all", {
      method: "POST",
      body: JSON.stringify({ ids }),
    }),
  reopen: (id: string) =>
    apiFetch<Pick<Problem, "status">>(`/problems/${enc(id)}/reopen`, { method: "POST" }),
  mute: (id: string) =>
    apiFetch<Pick<Problem, "status">>(`/problems/${enc(id)}/mute`, { method: "POST" }),
  /** The scrubbed question Ask Ether starts a conversation with. */
  ask: (id: string) => apiFetch<{ prompt: string }>(`/problems/${enc(id)}/ask`, { method: "POST" }),
  bundle: (id: string) => apiBlob(`${API_BASE}/problems/${enc(id)}/bundle`),
  /** An "action" fix: its href is the owner API path that performs it. */
  runFix: (fix: ProblemFix) =>
    apiFetch<Pick<Problem, "status">>(fix.href.replace(/^\/ether\/api(?=\/)/, ""), {
      method: "POST",
    }),
};

/** Empty lists may arrive as null; the drawer reads them as lists. */
export function normalizeProblem(p: Problem): Problem {
  const detail = p.affectedDetail ?? { viewers: [], devices: [], titles: [] };
  return {
    ...p,
    alreadyDone: p.alreadyDone ?? [],
    fixes: p.fixes ?? [],
    timeline: p.timeline ?? [],
    related: p.related ?? [],
    affected: p.affected ?? { viewers: 0, devices: 0, plays: 0 },
    affectedDetail: {
      viewers: detail.viewers ?? [],
      devices: detail.devices ?? [],
      titles: detail.titles ?? [],
    },
  };
}

const NO_COPY_FOUND = "No copy was found";

export function problemReason(reason: string): string {
  return reason === NO_COPY_FOUND ? t("No copy was found") : differentTitleReason(reason) || reason;
}

/** Timeline lines the server stores in English, in the active language. */
export function timelineText(text: string): string {
  if (text === "It happened again, so Ether reopened this problem")
    return t("It happened again, so Ether reopened this problem");
  const paused = /^(.+?) paused to buffer during (.+?)(?: \((\d+) times in a short while\))?$/.exec(
    text,
  );
  if (!paused) return text;
  const [, name, title, times] = paused;
  const line =
    title === "a title"
      ? t("{name} paused to buffer", { name })
      : t("{name} paused to buffer during {title}", { name, title });
  return times ? `${line} ×${formatNumber(Number(times))}` : line;
}

/** Problem copy in the active language; the server's English when the key is unknown. */
export function problemText(
  key: string | undefined,
  params: ProblemTextParams | undefined,
  english: string,
): string {
  if (!key || !Object.hasOwn(PROBLEM_TEXT, key)) return english;
  const reason = params?.reason;
  const localizedReason =
    typeof reason === "string"
      ? key.startsWith("problems.cache.folder_unavailable.")
        ? translateConfigMessage(reason)
        : problemReason(reason)
      : undefined;
  const summary = PROBLEM_TEXT[key]!(
    localizedReason !== undefined ? { ...params, reason: localizedReason } : (params ?? {}),
  );
  const advice = params?.adviceKey;
  if (
    typeof advice === "string" &&
    advice.startsWith("problems.server.forced_stop.advice_") &&
    Object.hasOwn(PROBLEM_TEXT, advice)
  ) {
    return summary + " " + PROBLEM_TEXT[advice]!({});
  }
  return summary;
}

export const problemHeadline = (p: ProblemSummary) =>
  p.client
    ? t("Diagnostics from this device")
    : problemText(p.headlineKey, p.headlineParams, p.headline);

export const problemLine = (line: ProblemLine) =>
  problemText(line.labelKey, line.labelParams, line.label);

/** The health-dot level a severity reads as. */
export function severityLevel(severity: ProblemSeverity): HealthLevel {
  return severity === "critical" ? "error" : severity === "warning" ? "warn" : "unknown";
}

export const SEVERITY_LABEL: Record<ProblemSeverity, string> = localized(() => ({
  critical: t("Critical"),
  warning: t("Warning"),
  info: t("Notice"),
}));

export const STATUS_LABEL: Record<ProblemStatus, string> = localized(() => ({
  open: tc("problem status", "Open"),
  resolved: tc("problem status", "Resolved"),
  muted: tc("problem status", "Muted"),
}));

/** Owner-facing areas, from the first word of a problem type ("playback.session.failed"). */
export type ProblemArea =
  | "recorded"
  | "playback"
  | "indexers"
  | "providers"
  | "livetv"
  | "libraries"
  | "plugins"
  | "server";

export const AREA_LABEL: Record<ProblemArea, string> = localized(() => ({
  recorded: t("Recorded by you"),
  playback: t("Playback"),
  indexers: t("Indexers"),
  providers: t("Usenet and debrid"),
  livetv: t("Live TV"),
  libraries: t("Libraries"),
  plugins: t("Plugins"),
  server: t("Server"),
}));

export function problemArea(type: string): ProblemArea {
  const head = type.split(/[._:-]/)[0]?.toLowerCase() ?? "";
  switch (head) {
    case "recorded":
      return "recorded";
    case "playback":
    case "experience":
    case "play":
      return "playback";
    case "indexer":
      return "indexers";
    case "provider":
    case "usenet":
    case "debrid":
      return "providers";
    case "livetv":
      return "livetv";
    case "library":
    case "metadata":
      return "libraries";
    case "plugin":
      return "plugins";
    default:
      return "server";
  }
}

/** Who may read the problems API: the owner, or an admin with server access. */
export function canReadProblems(admins: AdminsSession | null | undefined): boolean {
  if (!admins) return true;
  return (
    admins.role.fullAccess ||
    admins.role.permissions.includes("server.view") ||
    admins.role.permissions.includes("server.manage")
  );
}

// One shared summary for the sidebar badge and the top-bar pill: a single
// request per refresh however many places show it.
type SummaryState = { data: ProblemCounts | null };
let summaryState: SummaryState = { data: null };
const summaryListeners = new Set<() => void>();
let summaryTimer: ReturnType<typeof setInterval> | null = null;
let summaryInFlight: Promise<void> | null = null;

/** How often the summary refreshes while something shows it. */
export const PROBLEM_SUMMARY_POLL_MS = 30_000;

function emitSummary(next: ProblemCounts | null) {
  const prev = summaryState.data;
  if (prev?.open === next?.open && prev?.critical === next?.critical) return;
  summaryState = { data: next };
  for (const fn of summaryListeners) fn();
}

/** Fetch the open/critical counts now (after resolve, mute, or a stream event). */
export function refreshProblemSummary(): Promise<void> {
  if (summaryInFlight) return summaryInFlight;
  summaryInFlight = problemsApi
    .summary()
    .then((counts) =>
      emitSummary({ open: Number(counts.open) || 0, critical: Number(counts.critical) || 0 }),
    )
    // Unavailable counts leave the pill on the health verdict.
    .catch(() => emitSummary(null))
    .finally(() => {
      summaryInFlight = null;
    });
  return summaryInFlight;
}

function subscribeSummary(fn: () => void): () => void {
  summaryListeners.add(fn);
  if (summaryListeners.size === 1) {
    void refreshProblemSummary();
    summaryTimer = setInterval(() => void refreshProblemSummary(), PROBLEM_SUMMARY_POLL_MS);
  }
  return () => {
    summaryListeners.delete(fn);
    if (summaryListeners.size === 0 && summaryTimer !== null) {
      clearInterval(summaryTimer);
      summaryTimer = null;
    }
  };
}

const noSubscription = () => () => undefined;
const nothing = () => null;

/** Open and critical problem counts, live; null while unknown or not allowed. */
export function useProblemCounts(enabled = true): ProblemCounts | null {
  const counts = useSyncExternalStore(
    enabled ? subscribeSummary : noSubscription,
    enabled ? () => summaryState.data : nothing,
    nothing,
  );
  useStreamEvent("problems.changed", () => {
    if (enabled) void refreshProblemSummary();
  });
  return counts;
}

/** Run `onChanged` whenever the server says problems changed. */
export function useProblemsChanged(onChanged: () => unknown) {
  useStreamEvent("problems.changed", () => void onChanged());
}

/** Test hook: forget the shared summary between tests. */
export function resetProblemSummaryForTests() {
  if (summaryTimer !== null) clearInterval(summaryTimer);
  summaryTimer = null;
  summaryInFlight = null;
  summaryState = { data: null };
  summaryListeners.clear();
}
