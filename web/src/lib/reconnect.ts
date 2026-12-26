import type { StartupStatus } from "./ops";

/**
 * Following a server through a restart (or a cold start) from its public
 * startup status. The old process answers until it stops, then nothing
 * answers, then the new process reports its own start (a different
 * `started`) until it is ready. A restart can be so quick that the gap is
 * never seen: a new `started` alone proves the server came back.
 */
export type ReconnectStep = "waiting" | "stopping" | "restoring" | "starting" | "done" | "failed";

export interface ReconnectState {
  step: ReconnectStep;
  /** The running server's `started` before the restart; null follows any start. */
  baseline: string | null;
  /** A new start has reported in. */
  restarted: boolean;
  /** The new start's latest status. */
  status: StartupStatus | null;
  /** A restore phase was seen (so its step stays ticked once passed). */
  sawRestore: boolean;
  /** When following began, and whether it is taking longer than expected. */
  since: number;
  slow: boolean;
  stopObservedAt: number | null;
}

type ReconnectEvent =
  | { type: "reset"; baseline: string | null; waitForIdle: boolean; at: number }
  | { type: "status"; status: StartupStatus; at?: number }
  | { type: "unreachable"; at?: number }
  | { type: "tick"; at: number };

/** After this long without being ready, the console says it is taking a while. */
export const SLOW_AFTER_MS = 120_000;

export function reconnectInit(
  baseline: string | null,
  waitForIdle: boolean,
  at: number,
): ReconnectState {
  return {
    step: waitForIdle ? "waiting" : baseline === null ? "starting" : "stopping",
    baseline,
    restarted: false,
    status: null,
    sawRestore: false,
    since: at,
    slow: false,
    stopObservedAt: null,
  };
}

const FINISHED: ReconnectStep[] = ["done", "failed"];

export function reconnect(state: ReconnectState, event: ReconnectEvent): ReconnectState {
  switch (event.type) {
    case "reset":
      return reconnectInit(event.baseline, event.waitForIdle, event.at);
    case "tick": {
      const since = state.stopObservedAt ?? state.since;
      const slow =
        state.step !== "waiting" &&
        !FINISHED.includes(state.step) &&
        event.at - since > SLOW_AFTER_MS;
      // The same state when nothing changed, so a tick re-renders nothing.
      return slow === state.slow ? state : { ...state, slow };
    }
    case "unreachable":
      if (state.step === "waiting" || state.step === "done") return state;
      if (state.step === "stopping") return state;
      // Down after the new start reported in: it is still coming up.
      return {
        ...state,
        step: state.restarted ? "starting" : "stopping",
        stopObservedAt: state.restarted ? null : (event.at ?? state.since),
      };
    case "status": {
      const s = event.status;
      const fresh = state.baseline === null || s.started !== state.baseline;
      if (s.phase === "stopping") {
        return {
          ...state,
          step: "stopping",
          status: s,
          stopObservedAt: state.stopObservedAt ?? event.at ?? state.since,
          slow: state.stopObservedAt !== null && state.slow,
        };
      }
      if (!fresh) {
        if (state.restarted || state.status?.phase === "stopping") return state;
        // The old server still runs: waiting for viewers, or about to stop.
        return { ...state, step: state.step === "waiting" ? "waiting" : "stopping" };
      }
      const restoring =
        s.phase === "restoring" ||
        s.phase === "importing" ||
        s.phase === "rebuilding" ||
        s.phase === "checking_integrity";
      const sawRestore = state.sawRestore || restoring;
      const step: ReconnectStep =
        s.phase === "ready"
          ? "done"
          : s.phase === "failed"
            ? "failed"
            : restoring
              ? "restoring"
              : "starting";
      return {
        ...state,
        step,
        restarted: true,
        status: s,
        sawRestore,
        stopObservedAt: null,
        slow: step === "done" ? false : state.slow,
      };
    }
  }
}

/** The steps a flow shows, in order. */
export function reconnectSteps(
  kind: "restart" | "restore" | "startup",
  state: ReconnectState,
): ReconnectStep[] {
  switch (kind) {
    case "restart":
      return ["stopping", "starting", "done"];
    case "restore":
      return ["stopping", "restoring", "starting", "done"];
    case "startup":
      if (state.step === "stopping") return ["stopping", "starting", "done"];
      return state.sawRestore || state.step === "restoring"
        ? ["restoring", "starting", "done"]
        : ["starting", "done"];
  }
}

const ORDER: ReconnectStep[] = ["waiting", "stopping", "restoring", "starting", "done"];

/** Where a step stands relative to the current one. */
export function stepState(
  step: ReconnectStep,
  state: ReconnectState,
): "complete" | "current" | "upcoming" | "failed" {
  if (state.step === "failed") {
    // A failure belongs to the step that was running: the new start's.
    if (step === "done") return "upcoming";
    if (step === "starting") return "failed";
    return "complete";
  }
  if (state.step === "done") return "complete";
  const at = ORDER.indexOf(state.step);
  const i = ORDER.indexOf(step);
  if (i < at) return "complete";
  return i === at ? "current" : "upcoming";
}
