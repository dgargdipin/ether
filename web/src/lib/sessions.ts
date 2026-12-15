import { useEffect, useRef, useState } from "react";
import { t } from "../i18n";
import { ApiError, apiFetch } from "./api";
import { isPlayingSession, normalizeSessions, type NowPlaying } from "./health";
import { useStreamEvent } from "./stream";

/** How often an open Overview or Activity re-reads the live streams. */
export const LIVE_SESSIONS_MS = 10_000;

/** How often the live playhead clock ticks between server polls. */
export const LIVE_PROGRESS_TICK_MS = 1_000;

/**
 * Cap client-side extrapolation between player timeline reports so a stale or
 * stalled session does not race ahead indefinitely when reports stop arriving.
 */
export const MAX_LIVE_ADVANCE_MS = 30_000;

export interface ProgressAnchor {
  reportedProgress: number;
  observedAt: number;
  durationMs?: number;
}

const liveProgressListeners = new Set<() => void>();
let liveProgressTimer: number | null = null;
let liveProgressVisibilityBound = false;

function isDocumentHidden(): boolean {
  return typeof document !== "undefined" && document.visibilityState === "hidden";
}

function stopLiveProgressTimer(): void {
  if (liveProgressTimer !== null) {
    window.clearInterval(liveProgressTimer);
    liveProgressTimer = null;
  }
}

function notifyLiveProgressListeners(): void {
  for (const listener of liveProgressListeners) listener();
}

function syncLiveProgressClock(notifyOnVisible = false): void {
  if (liveProgressListeners.size === 0 || isDocumentHidden()) {
    stopLiveProgressTimer();
    return;
  }
  if (liveProgressTimer === null) {
    liveProgressTimer = window.setInterval(notifyLiveProgressListeners, LIVE_PROGRESS_TICK_MS);
  }
  if (notifyOnVisible) notifyLiveProgressListeners();
}

function onLiveProgressVisibilityChange(): void {
  syncLiveProgressClock(true);
}

function subscribeLiveProgressClock(listener: () => void): () => void {
  liveProgressListeners.add(listener);
  if (!liveProgressVisibilityBound && typeof document !== "undefined") {
    document.addEventListener("visibilitychange", onLiveProgressVisibilityChange);
    liveProgressVisibilityBound = true;
  }
  syncLiveProgressClock(false);
  return () => {
    liveProgressListeners.delete(listener);
    if (liveProgressListeners.size === 0) {
      stopLiveProgressTimer();
      if (liveProgressVisibilityBound && typeof document !== "undefined") {
        document.removeEventListener("visibilitychange", onLiveProgressVisibilityChange);
        liveProgressVisibilityBound = false;
      }
    }
  };
}

/**
 * The live streams, as Overview and Activity both show them. They read this
 * one endpoint so the two pages never disagree. A status provider that
 * failed or timed out is an error, never an empty list: "Nothing playing"
 * must mean nothing is playing.
 */
export async function fetchLiveSessions(signal?: AbortSignal): Promise<NowPlaying[]> {
  const body = await apiFetch<{ value: unknown }>("/status/sessions", { signal });
  const value = body?.value ?? [];
  if (!Array.isArray(value)) {
    const message =
      value && typeof value === "object" && typeof (value as { error?: unknown }).error === "string"
        ? (value as { error: string }).error
        : "";
    throw new ApiError(
      503,
      "sessions_unavailable",
      message || t("Request failed ({status})", { status: 503 }),
    );
  }
  return normalizeSessions(value);
}

/** Coalesce bursts of `sessions.changed` stream events (e.g. initial SSE replay). */
export const SESSIONS_EVENT_COALESCE_MS = 75;

/**
 * Subscribe to `sessions.changed` on the console stream while coalescing
 * rapid bursts (such as the initial replay frame right after login) into a
 * single callback so callers don't churn overlapping requests.
 */
export function useSessionsChanged(
  onChanged: () => unknown,
  delayMs: number = SESSIONS_EVENT_COALESCE_MS,
): void {
  const ref = useRef(onChanged);
  ref.current = onChanged;
  const timer = useRef<number | null>(null);
  useStreamEvent("sessions.changed", () => {
    if (timer.current !== null) return;
    timer.current = window.setTimeout(() => {
      timer.current = null;
      void ref.current();
    }, delayMs);
  });
  useEffect(
    () => () => {
      if (timer.current !== null) {
        window.clearTimeout(timer.current);
        timer.current = null;
      }
    },
    [],
  );
}

/**
 * Keep a live-streams view current with one rule on every page: reload when
 * the server says the set of streams changed, as soon as a hidden tab is
 * shown again, and every `ms` while visible as a safety net.
 */
export function useLiveSessionsRefresh(reload: () => unknown, ms: number = LIVE_SESSIONS_MS): void {
  const ref = useRef(reload);
  ref.current = reload;
  useSessionsChanged(() => void ref.current());
  useEffect(() => {
    const visible = () => document.visibilityState !== "hidden";
    const tick = () => {
      if (visible()) void ref.current();
    };
    const timer = window.setInterval(tick, ms);
    const onShow = () => {
      if (visible()) void ref.current();
    };
    document.addEventListener("visibilitychange", onShow);
    return () => {
      window.clearInterval(timer);
      document.removeEventListener("visibilitychange", onShow);
    };
  }, [ms]);
}

/**
 * True only when a VOD session is actively advancing and safe to extrapolate
 * between polls. Stops on live channels, unknown/finished durations, paused,
 * buffering, stopped/ended, cluster-recovering, and transcoding-stalled states.
 */
export function canTickSessionProgress(session: NowPlaying): boolean {
  if (
    session.isLive ||
    session.progress === null ||
    !Number.isFinite(session.progress) ||
    session.progress >= 1 ||
    !(session.durationMs > 0) ||
    !isPlayingSession(session) ||
    session.resourcesReleased ||
    session.transcodeStalled ||
    session.cluster?.recovering
  ) {
    return false;
  }
  const viewerState = session.viewerState?.trim().toLowerCase();
  if (viewerState && viewerState !== "playing") return false;
  const encoderPhase = session.encoderPhase?.trim().toLowerCase();
  if (encoderPhase && encoderPhase !== "running" && encoderPhase !== "finished") return false;
  return true;
}

/**
 * Advance a playing VOD session's progress from its last server-reported
 * anchor so Activity and Overview clocks tick smoothly every second between
 * `/status/sessions` polls.
 */
export function advanceSessionProgress(
  session: NowPlaying,
  anchor: ProgressAnchor | undefined,
  nowMs: number,
  maxAdvanceMs: number = MAX_LIVE_ADVANCE_MS,
): NowPlaying {
  if (!canTickSessionProgress(session) || !anchor) {
    return session;
  }
  const deltaMs = Math.max(0, Math.min(maxAdvanceMs, nowMs - anchor.observedAt));
  if (deltaMs === 0) return session;
  const elapsedMs = Math.min(
    session.durationMs,
    anchor.reportedProgress * session.durationMs + deltaMs,
  );
  const nextProgress = Math.max(0, Math.min(1, elapsedMs / session.durationMs));
  return nextProgress === session.progress ? session : { ...session, progress: nextProgress };
}

/**
 * Extrapolate live playhead clocks once per second for active VOD streams,
 * anchored to each server-reported position so unchanging polls never jump
 * backwards while seeks or fresh reports snap cleanly. Uses one shared 1s
 * interval across all mounted views and stops completely while the tab is hidden.
 */
export function useLiveSessionProgress(sessions: NowPlaying[]): NowPlaying[] {
  const anchorsRef = useRef<Map<string, ProgressAnchor>>(new Map());
  const [, setTick] = useState(0);
  const currentNow = Date.now();

  const nextAnchors = new Map<string, ProgressAnchor>();
  let hasTicking = false;
  for (let i = 0; i < sessions.length; i++) {
    const s = sessions[i]!;
    if (!canTickSessionProgress(s)) {
      continue;
    }
    hasTicking = true;
    const id = s.id || s.key || String(i);
    const prev = anchorsRef.current.get(id);
    if (
      prev &&
      prev.reportedProgress === s.progress &&
      (prev.durationMs === undefined || prev.durationMs === s.durationMs)
    ) {
      nextAnchors.set(id, prev);
    } else {
      nextAnchors.set(id, {
        reportedProgress: s.progress!,
        durationMs: s.durationMs,
        observedAt: currentNow,
      });
    }
  }
  anchorsRef.current = nextAnchors;

  useEffect(() => {
    if (!hasTicking) return;
    return subscribeLiveProgressClock(() => setTick((n) => n + 1));
  }, [hasTicking]);

  if (!hasTicking) return sessions;
  return sessions.map((s, i) =>
    advanceSessionProgress(s, nextAnchors.get(s.id || s.key || String(i)), currentNow),
  );
}
