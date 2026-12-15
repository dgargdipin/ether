import type { EtherConfig } from "../lib/types";
import type { Airing, Job, Recording, Rule } from "../pages/livetv/dvr";
import type { Channel, Programme } from "../pages/livetv/model";

type Config = NonNullable<EtherConfig["liveTV"]>["dvr"];
const GB = 1024 ** 3;
const hour = 3600_000;

export function createDVRMock<C extends Pick<Channel, "id" | "kind" | "enabled" | "name">>(
  empty: boolean,
  channels: C[],
  schedule: (c: C, from: number, until: number) => Programme[],
) {
  const now = Date.now();
  const date = (ms: number) => new Date(now + ms).toISOString();
  const rules: Rule[] = [];
  const jobs: Job[] = [];
  let seq = 0;

  function defaults(config?: Config) {
    return {
      available: true,
      dir: config?.path || "/media/recordings",
      active: jobs.filter((j) => j.status === "recording").length,
      prePadSeconds: config?.prePadSeconds || 60,
      postPadSeconds: config?.postPadSeconds || 120,
    };
  }

  function rule(kind: Rule["kind"], title: string, keep: Rule["keep"], keyword?: string): Rule {
    return {
      id: `rule-${++seq}`,
      kind,
      title,
      keyword,
      enabled: true,
      priority: 0,
      slotMinute: -1,
      prePad: 60e9,
      postPad: 120e9,
      keep,
    };
  }

  function airing(
    title: string,
    at: number,
    channelName: string,
    episode?: number,
    episodeTitle?: string,
  ): Airing {
    return {
      id: `airing-${++seq}`,
      channelId: "bbc-one",
      channelName,
      title,
      start: date(at),
      end: date(at + hour),
      season: episode ? 1 : undefined,
      episode,
      episodeTitle,
    };
  }

  function fromGuide(p: Programme, channel: C): Airing {
    return {
      ...p.item,
      id: p.id,
      channelId: channel.id,
      channelName: channel.name,
      start: p.start,
      end: p.end,
    };
  }

  const episodes = [
    "The Salt Road",
    "Last Light",
    "On the Water",
    "A Place to Land",
    "Tide Marks",
    "The Crossing",
    "Shelter",
    "The Lookout",
    "Into the Woods",
    "Over the Ridge",
    "First Snow",
  ];
  let recordings: Recording[] = empty
    ? []
    : Array.from({ length: 12 }, (_, i) => {
        const title = i === 2 ? "North by Northwest" : i % 2 ? "Coastal Railways" : "Wild Canada";
        const episode = i === 2 ? undefined : 6 - Math.floor(i / 2);
        return {
          id: `recording-${++seq}`,
          programme: airing(
            title,
            -(i + 1) * 26 * hour,
            i % 2 ? "History" : "CBC Toronto",
            episode,
            episode ? episodes[i] : undefined,
          ),
          sizeBytes: Math.round((i === 2 ? 9.1 : 4.4 + (i % 4) * 0.35) * GB),
          status: "completed",
          protect: i === 2,
        };
      });
  if (!empty) {
    rules.push(
      rule("series", "Wild Canada", { mode: "latest", n: 6 }),
      rule("series", "Coastal Railways", { mode: "all" }),
      rule("keyword", "Classic cinema", { mode: "space" }, "classic thriller"),
    );
    const from = Math.floor(now / hour) * hour - hour;
    const channel = channels.find(
      (c) => c.kind === "iptv" && c.enabled && schedule(c, from, now + hour).length,
    );
    const current =
      channel &&
      schedule(channel, from, now + hour).find(
        (p) => Date.parse(p.start) <= now && Date.parse(p.end) > now,
      );
    jobs.push({
      id: `job-${++seq}`,
      status: "recording",
      programme: current
        ? fromGuide(current, channel!)
        : airing("Wild Canada", -hour / 4, "CBC Toronto", 7),
    });
    for (const [i, title] of ["Wild Canada", "Coastal Railways", "The Third Man"].entries()) {
      jobs.push({
        id: `job-${++seq}`,
        programme: airing(
          title,
          (i + 1) * 3 * hour,
          i === 0 ? "CBC Toronto" : i === 1 ? "History" : "TCM",
          i < 2 ? 7 : undefined,
        ),
        ruleId: rules[i]?.id,
        status: "scheduled",
      });
    }
  }

  const missing = {
    status: 404,
    body: { error: { code: "not_found", message: "Record not found" } },
  };
  const ok = { body: { ok: true } };

  return function handle(
    method: string,
    seg: string[],
    q: URLSearchParams,
    body: unknown,
    config?: Config,
  ): { body: unknown; status?: number } {
    const [resource, id] = seg;
    const limit = Math.max(1, Math.min(200, Number(q.get("limit")) || 200));
    if (!resource && method === "GET") return { body: defaults(config) };
    if (resource === "storage" && method === "GET") {
      const usedBytes = recordings.reduce((sum, rec) => sum + rec.sizeBytes, 0);
      return {
        body: {
          usedBytes,
          freeBytes: Math.max(0, 100 * GB - usedBytes),
          freeKnown: true,
          maxBytes: (config?.maxGb ?? 0) * GB,
          minFreeBytes: Math.max(0, config?.minFreeGb || 10) * GB,
          recordings: recordings.length,
        },
      };
    }
    if (resource === "plan" && method === "POST") return ok;
    if (resource === "jobs") {
      if (method === "GET" && !id) {
        const statuses = q.get("status")?.split(",");
        const filtered = jobs
          .filter(
            (j) =>
              (!statuses || statuses.includes(j.status)) &&
              (!q.get("ruleId") || q.get("ruleId") === j.ruleId) &&
              (!q.get("channelId") || q.get("channelId") === j.programme.channelId) &&
              (q.get("upcoming") !== "1" || Date.parse(j.programme.start) >= Date.now()),
          )
          .sort(
            (a, b) =>
              a.programme.start.localeCompare(b.programme.start) || a.id.localeCompare(b.id),
          );
        const offset = filtered.findIndex((j) => j.id === q.get("after")) + 1;
        return { body: filtered.slice(offset, offset + limit) };
      }
      if (method === "POST" && !id) {
        const req = body as { programmeId?: string; channelId?: string; minutes?: number };
        const cut = req.programmeId?.lastIndexOf("-") ?? -1;
        const channel = channels.find(
          (c) => c.id === (req.channelId ?? req.programmeId?.slice(0, cut)),
        );
        if (!channel) return missing;
        const start = Number(req.programmeId?.slice(cut + 1));
        const p =
          req.programmeId &&
          schedule(channel, start, start + hour).find((p) => p.id === req.programmeId);
        if (!p && !(req.minutes && req.minutes > 0)) return missing;
        const programme = p
          ? fromGuide(p, channel)
          : {
              ...airing(channel.name, 0, channel.name),
              channelId: channel.id,
              start: new Date().toISOString(),
              end: new Date(Date.now() + req.minutes! * 60_000).toISOString(),
            };
        const existing = jobs.find(
          (j) =>
            j.programme.id === programme.id &&
            (j.status === "scheduled" || j.status === "recording"),
        );
        if (existing) return { body: existing };
        const job: Job = {
          id: `job-${++seq}`,
          programme,
          status: Date.parse(programme.start) <= Date.now() ? "recording" : "scheduled",
        };
        jobs.push(job);
        return { body: job };
      }
      const job = jobs.find((j) => j.id === id);
      if (!job) return missing;
      if (method === "GET") return { body: job };
      if (method === "DELETE") {
        if (job.status === "recording") {
          job.status = "partial";
          recordings.unshift({
            id: `recording-${++seq}`,
            programme: job.programme,
            sizeBytes: GB,
            status: "partial",
          });
        } else if (job.status === "scheduled" || job.status === "conflict") {
          job.status = job.ruleId ? "skipped" : "cancelled";
        }
        return { body: job };
      }
    }
    if (resource === "rules") {
      if (method === "GET" && !id) return { body: rules };
      if (method === "POST" && !id) {
        const saved = {
          ...rule("series", "", { mode: "space" }),
          ...(body as Rule),
          id: `rule-${seq}`,
        };
        saved.title ||= saved.keyword || "";
        rules.push(saved);
        return { body: saved };
      }
      const index = rules.findIndex((r) => r.id === id);
      if (index < 0) return missing;
      if (method === "PUT") {
        const saved = { ...(body as Rule), id };
        saved.title ||= saved.keyword || "";
        rules[index] = saved;
        return { body: saved };
      }
      if (method === "DELETE") {
        rules.splice(index, 1);
        for (const job of jobs)
          if (job.ruleId === id && job.status === "scheduled") job.status = "skipped";
        return ok;
      }
    }
    if (resource === "recordings") {
      if (method === "GET" && !id) {
        const cursor = q.get("cursor");
        const offset = cursor ? recordings.filter((r) => r.programme.start >= cursor).length : 0;
        const items = recordings.slice(offset, offset + limit);
        return {
          body: {
            items,
            next: recordings.length > offset + limit ? items.at(-1)?.programme.start : undefined,
          },
        };
      }
      const recording = recordings.find((r) => r.id === id);
      if (!recording) return missing;
      if (method === "PATCH") {
        const { protect } = body as { protect?: boolean };
        if (protect !== undefined) recording.protect = protect;
        return { body: recording };
      }
      if (method === "DELETE") {
        recordings = recordings.filter((r) => r.id !== id);
        return ok;
      }
    }
    return missing;
  };
}
