import { t } from "../../i18n";
import { apiFetch } from "../../lib/api";
import type { Programme } from "./model";

export const NS_PER_MINUTE = 60_000_000_000;

export type Rule = {
  id?: string;
  kind: "series" | "movie" | "keyword";
  title: string;
  showGuid?: string;
  keyword?: string;
  channelId?: string;
  weekdays?: number;
  slotMinute: number;
  newOnly?: boolean;
  recordAgain?: boolean;
  prePad: number;
  postPad: number;
  priority: number;
  keep: { mode: "all" | "latest" | "days" | "watched" | "space"; n?: number };
  preferArchive?: boolean;
  enabled: boolean;
  programmeId?: string;
  image?: string;
};

export type DVRStatus = {
  available: boolean;
  dir?: string;
  active: number;
  prePadSeconds: number;
  postPadSeconds: number;
};

export type Airing = {
  id: string;
  channelId: string;
  channelName?: string;
  start: string;
  end: string;
  title: string;
  showTitle?: string;
  episodeTitle?: string;
  season?: number;
  episode?: number;
};

export type Job = {
  id: string;
  ruleId?: string;
  programme: Airing;
  status:
    | "scheduled"
    | "conflict"
    | "recording"
    | "completed"
    | "partial"
    | "failed"
    | "skipped"
    | "cancelled";
};

export type Recording = {
  id: string;
  programme: Airing;
  sizeBytes: number;
  protect?: boolean;
  status: Job["status"];
};

type Storage = {
  usedBytes: number;
  freeBytes: number;
  freeKnown: boolean;
  maxBytes: number;
  minFreeBytes: number;
  recordings: number;
};

export type RecordingPage = { items: Recording[] | null; next?: string };

const base = "/livetv/dvr";
const enc = encodeURIComponent;

function send<T>(path: string, method: string, body?: unknown) {
  return apiFetch<T>(base + path, {
    method,
    body: body === undefined ? undefined : JSON.stringify(body),
  });
}

export const dvr = {
  status: (signal?: AbortSignal) => apiFetch<DVRStatus>(base, { signal }),
  async jobs(signal?: AbortSignal) {
    const jobs: Job[] = [];
    let after = "";
    for (;;) {
      const page = await apiFetch<Job[] | null>(
        base + `/jobs?limit=200&status=scheduled,conflict,recording&after=${enc(after)}`,
        { signal },
      );
      if (!page) return jobs;
      jobs.push(...page);
      if (page.length < 200) return jobs;
      after = page[page.length - 1]!.id;
    }
  },
  schedule: (programmeId: string) => send<Job>("/jobs", "POST", { programmeId }),
  cancel: (id: string) => send<Job>(`/jobs/${enc(id)}`, "DELETE"),
  rules: (signal?: AbortSignal) => apiFetch<Rule[] | null>(base + "/rules", { signal }),
  saveRule: (rule: Rule) =>
    rule.id
      ? send<Rule>(`/rules/${enc(rule.id)}`, "PUT", rule)
      : send<Rule>("/rules", "POST", rule),
  deleteRule: (id: string) => send(`/rules/${enc(id)}`, "DELETE"),
  recordings: (cursor = "", signal?: AbortSignal) =>
    apiFetch<RecordingPage>(base + `/recordings?limit=8&cursor=${enc(cursor)}`, { signal }),
  async recordingInventory(signal: AbortSignal) {
    const items: Recording[] = [];
    let cursor = "";
    do {
      signal.throwIfAborted();
      const page = await apiFetch<RecordingPage>(
        base + `/recordings?limit=200&cursor=${enc(cursor)}`,
        { signal },
      );
      items.push(...(page.items ?? []));
      cursor = page.next ?? "";
    } while (cursor);
    return items;
  },
  protect: (id: string, protect: boolean) =>
    send<Recording>(`/recordings/${enc(id)}`, "PATCH", { protect }),
  deleteRecording: (id: string) => send(`/recordings/${enc(id)}`, "DELETE"),
  storage: (signal?: AbortSignal) => apiFetch<Storage>(base + "/storage", { signal }),
};

export function newRule(status: DVRStatus): Rule {
  return {
    kind: "series",
    title: "",
    enabled: true,
    slotMinute: -1,
    priority: 0,
    keep: { mode: "space" },
    prePad: status.prePadSeconds * 1_000_000_000,
    postPad: status.postPadSeconds * 1_000_000_000,
  };
}

export function seriesRule(status: DVRStatus, p: Programme): Rule {
  return {
    ...newRule(status),
    title: p.item.showTitle || p.item.title,
    showGuid: p.item.showGuid,
    programmeId: p.id,
    image: p.item.thumb,
  };
}

export function recordingLabel(status: Job["status"]) {
  switch (status) {
    case "recording":
      return t("Recording");
    case "conflict":
      return t("Recording conflict");
    default:
      return t("Scheduled");
  }
}
