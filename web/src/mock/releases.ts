/**
 * In-memory fake of the release console API (/ether/api/releases): search,
 * pins, blocklist and history over the mock catalogue. Used by mock mode and
 * the tests; never shipped.
 */
import {
  NOT_MEDIA_FILE_REASON,
  normalizeInfoHash,
  type BlockEntry,
  type ChildTitle,
  type ConsoleRelease,
  type HealthResult,
  type HistoryRecord,
  type Pin,
  type Release,
  type ReleaseInfo,
} from "../lib/releases";
import type { ResolverTrace } from "../lib/types";
import { hash, type FakeTitle } from "./data";
import { descriptors as rankingDescriptors } from "./extend/descriptors/ranking";

type Reply = { status: number; body: unknown };

const ok = (body: unknown, status = 200): Reply => ({ status, body });
const fail = (status: number, code: string, message: string): Reply => ({
  status,
  body: { error: { code, message } },
});

const PROFILES = ["4K", "1080p", "720p"];
const MAX_NZB_UPLOAD_BYTES = 64 * 1024 * 1024;

// Mock counterpart to releasename.IsExecutable for the release-name preview.
const executableVolume = String.raw`(?:par2?|vol(?:ume)?[ ._-]*\d+(?:[+-]\d+)?|part[ ._-]*\d+|\d{3,4})`;
const executableFilename = new RegExp(
  String.raw`\.(exe|scr|bat|cmd|com|msi|lnk|vbs|js|jar|apk|ps1|pif|hta)` +
    String.raw`(?:[ ._\t-]+${executableVolume}|\s*\((?:${executableVolume}|\d+/\d+)\)` +
    String.raw`|[ ._\t-]+(?:password(?:[ ._-]*protected|ed)?|pass|pwd)(?:\s*[:=]\s*\S+)?` +
    String.raw`|\s*(?:\{\{[^{}]+\}\}|\((?:password(?:ed)?|pass|pwd)\b[^()]*\)|\[[^\]]+\]))*$`,
  "i",
);

const mediaExtension =
  /\.(?:mkv|mp4|m4v|avi|mov|wmv|ts|m2ts|mts|webm|mpg|mpeg|vob|divx|flv|ogm|asf|3gp|iso|rar|zip|7z|flac|mp3|m4a|m4b|aac|ogg|opus|wav|epub|mobi|azw3|cbz|cbr|pdf)$/i;

function isExecutableReleaseName(name: string): boolean {
  const clean = name.trim().replace(/[ ._'"-]+$/, "");
  const match = executableFilename.exec(clean);
  return Boolean(
    match &&
    (!/^(com|js|bat|jar)$/i.test(match[1]!) || mediaExtension.test(clean.slice(0, match.index))),
  );
}

interface Variant {
  suffix: string;
  info: ReleaseInfo;
  gb: number;
  indexer: string;
}

const VARIANTS: Variant[] = [
  {
    suffix: "2160p.UHD.BluRay.REMUX.DV.HDR.HEVC.TrueHD.7.1.Atmos-FRAMESTOR",
    info: {
      height: 2160,
      source: "remux",
      videoCodec: "hevc",
      dolbyVision: true,
      hdr10: true,
      audioCodec: "truehd",
      channels: "7.1",
      atmos: true,
      group: "FRAMESTOR",
    },
    gb: 58,
    indexer: "Indexer One",
  },
  {
    suffix: "1080p.WEB-DL.DDP5.1.H.264-NTb",
    info: {
      height: 1080,
      source: "webdl",
      videoCodec: "h264",
      audioCodec: "eac3",
      channels: "5.1",
      group: "NTb",
    },
    gb: 7.2,
    indexer: "Indexer One",
  },
  {
    suffix: "1080p.BluRay.x264.DTS-HD.MA.5.1-SPARKS",
    info: {
      height: 1080,
      source: "bluray",
      videoCodec: "h264",
      audioCodec: "dtshd",
      channels: "5.1",
      group: "SPARKS",
    },
    gb: 12.4,
    indexer: "Indexer Two",
  },
  {
    suffix: "720p.WEBRip.x264.AAC-YTS",
    info: {
      height: 720,
      source: "webrip",
      videoCodec: "h264",
      audioCodec: "aac",
      channels: "2.0",
      group: "YTS",
    },
    gb: 1.1,
    indexer: "Indexer Two",
  },
  {
    suffix: "HDCAM.x264-CAMGRP",
    info: { height: 720, source: "cam", videoCodec: "h264", group: "CAMGRP" },
    gb: 1.4,
    indexer: "Indexer One",
  },
  {
    suffix: "3D.HSBS.1080p.BluRay.x264-GROUP",
    info: { height: 1080, source: "bluray", videoCodec: "h264", stereo3d: "HSBS" },
    gb: 10.8,
    indexer: "Indexer Two",
  },
];

interface Playable {
  key: string;
  name: string;
  base: string;
  year?: number;
}

interface RuleDraft {
  id: string;
  name: string;
  action: string;
  match?: string;
  disabled?: boolean;
  conditions?: { field: string; operator: string; value?: string }[];
  unless?: { field: string; operator: string; value?: string }[];
  fallback?: { field: string; operator: string; value?: string }[];
}

function draftFact(name: string, field: string): string[] {
  const group = name.split("-").at(-1) ?? "";
  switch (field) {
    case "name":
      return [name];
    case "group":
      return group ? [group] : [];
    default:
      return [];
  }
}

function draftMatch(
  name: string,
  c: { field: string; operator: string; value?: string },
): "match" | "miss" | "unknown" {
  const values = draftFact(name, c.field);
  if (!values.length) return "unknown";
  const want = (c.value ?? "").toLowerCase();
  const hit = values.some((value) => {
    const got = value.toLowerCase();
    if (c.operator === "equals") return got === want;
    if (c.operator === "regex") return new RegExp(c.value ?? "", "i").test(value);
    return got.includes(want);
  });
  return hit ? "match" : "miss";
}

function judgeDraft(name: string, index: number, rules: RuleDraft[]): ConsoleRelease {
  const executable = isExecutableReleaseName(name);
  const explanations = [];
  let rejected = false;
  let unknown = false;
  let fallback = 0;
  for (const rule of executable ? [] : rules) {
    if (rule.disabled) continue;
    const conds = rule.conditions ?? [];
    let state: "match" | "miss" | "unknown" = rule.match === "any" ? "miss" : "match";
    for (const c of conds) {
      const s = draftMatch(name, c);
      if (rule.match === "any") {
        if (s === "match") state = "match";
        else if (state !== "match" && s === "unknown") state = "unknown";
      } else if (s === "miss") state = "miss";
      else if (state !== "miss" && s === "unknown") state = "unknown";
    }
    let outcome = "pass";
    if ((rule.unless ?? []).some((c) => draftMatch(name, c) === "match")) outcome = "skip";
    else if (rule.action === "require" && state !== "match") {
      if ((rule.fallback ?? []).some((c) => draftMatch(name, c) === "match")) {
        outcome = "fallback";
        fallback++;
      } else {
        rejected = true;
        unknown = unknown || state === "unknown";
        outcome = state === "unknown" ? "unknown" : "exclude";
      }
    } else if (rule.action === "avoid" && state !== "miss") {
      rejected = true;
      unknown = unknown || state === "unknown";
      outcome = state === "unknown" ? "unknown" : "exclude";
    } else if (rule.action === "prefer" && state === "match") outcome = "prefer";
    explanations.push({ id: rule.id, name: rule.name, action: rule.action, state, outcome });
  }
  return {
    release: {
      id: String(index),
      indexer: "",
      name,
      size: 0,
      pubDate: "",
      info: {},
      score: 0,
    },
    score: 0,
    formatScore: 0,
    rejected: executable || rejected,
    reason: executable
      ? NOT_MEDIA_FILE_REASON
      : rejected
        ? explanations.find((e) => e.outcome === "exclude" || e.outcome === "unknown")?.name
        : undefined,
    rank: executable || rejected ? 0 : 1,
    preferences: executable
      ? undefined
      : { rejected, unknown, fallback, preferences: [], explanations },
  };
}

function draftConflict(rules: RuleDraft[]): string {
  const needs: { name: string; field: string; value: string }[] = [];
  const single = new Set(
    rankingDescriptors
      .filter((d) => d.kind === "ruleField" && (d.meta as { singleValue?: boolean })?.singleValue)
      .map((d) => d.id),
  );
  for (const rule of rules) {
    if (
      rule.disabled ||
      rule.action !== "require" ||
      rule.match === "any" ||
      rule.unless?.length ||
      rule.fallback?.length
    )
      continue;
    const seen = new Map<string, string>();
    for (const c of rule.conditions ?? []) {
      if (!single.has(c.field) || c.operator !== "equals") continue;
      const prev = seen.get(c.field);
      if (prev != null && prev.toLowerCase() !== (c.value ?? "").toLowerCase()) {
        return `required preference ${JSON.stringify(rule.name)} cannot match: ${c.field} would have to equal both ${JSON.stringify(prev)} and ${JSON.stringify(c.value ?? "")}`;
      }
      seen.set(c.field, c.value ?? "");
    }
    for (const [field, value] of seen) needs.push({ name: rule.name, field, value });
  }
  for (let i = 0; i < needs.length; i++) {
    for (let j = i + 1; j < needs.length; j++) {
      const a = needs[i]!;
      const b = needs[j]!;
      if (a.field === b.field && a.value.toLowerCase() !== b.value.toLowerCase()) {
        return `required preferences ${JSON.stringify(a.name)} and ${JSON.stringify(b.name)} cannot match the same release: ${a.field} would have to equal both ${JSON.stringify(a.value)} and ${JSON.stringify(b.value)}`;
      }
    }
  }
  return "";
}

function parseMockInfo(name: string): ReleaseInfo {
  if (!name || normalizeInfoHash(name)) return {};
  const info: ReleaseInfo = {};
  if (/2160p|4k/i.test(name)) info.height = 2160;
  else if (/1080p/i.test(name)) info.height = 1080;
  else if (/720p/i.test(name)) info.height = 720;
  if (/remux/i.test(name)) info.source = "remux";
  else if (/web-?dl/i.test(name)) info.source = "webdl";
  else if (/blu-?ray/i.test(name)) info.source = "bluray";
  else if (/webrip/i.test(name)) info.source = "webrip";
  if (/hevc|x265|h\.?265/i.test(name)) info.videoCodec = "hevc";
  else if (/x264|h\.?264/i.test(name)) info.videoCodec = "h264";
  if (/truehd/i.test(name)) info.audioCodec = "truehd";
  else if (/ddp|eac3/i.test(name)) info.audioCodec = "eac3";
  else if (/dts-?hd/i.test(name)) info.audioCodec = "dtshd";
  else if (/aac/i.test(name)) info.audioCodec = "aac";
  if (/atmos/i.test(name)) info.atmos = true;
  if (/\bdv\b|dolby[ ._-]?vision/i.test(name)) info.dolbyVision = true;
  if (/hdr/i.test(name)) info.hdr10 = true;
  const grp = /-([A-Za-z0-9]+)$/.exec(name);
  if (grp?.[1]) info.group = grp[1];
  return info;
}

function uploadedNzbStem(filename: string): string {
  let name = filename.trim().replace(/\\/g, "/").split("/").pop() ?? "";
  for (const suffix of [".queued", ".gz", ".nzb"]) {
    if (name.toLowerCase().endsWith(suffix)) name = name.slice(0, -suffix.length);
  }
  const brace = name.indexOf("{");
  if (brace >= 0) name = name.slice(0, brace);
  return name.trim();
}

function parseMockNzb(xml: string): {
  segments: string[];
  bytes: number;
  metaName: string;
  subjectName: string;
} | null {
  if (!/<nzb[\s>]/i.test(xml) || !/<\/nzb\s*>/i.test(xml)) return null;
  const segments: string[] = [];
  let bytes = 0;
  const segRe = /<segment\b([^>]*)>([\s\S]*?)<\/segment\s*>/gi;
  let m: RegExpExecArray | null;
  while ((m = segRe.exec(xml)) !== null) {
    const id = (m[2] ?? "").trim();
    if (!id) continue;
    segments.push(id);
    const bMatch = /\bbytes\s*=\s*["'](\d+)["']/i.exec(m[1] ?? "");
    if (bMatch?.[1]) bytes += Number(bMatch[1]);
  }
  if (segments.length === 0) return null;
  let metaName = "";
  const metaRe = /<meta\b[^>]*\btype\s*=\s*["'](name|title)["'][^>]*>([\s\S]*?)<\/meta\s*>/gi;
  const metaMatch = metaRe.exec(xml);
  if (metaMatch?.[2]?.trim()) metaName = metaMatch[2].trim();
  let subjectName = "";
  const fileMatch = /<file\b[^>]*\bsubject\s*=\s*["']([^"']+)["']/i.exec(xml);
  if (fileMatch?.[1]) {
    const quoted = /"([^"]+)"/.exec(fileMatch[1]);
    subjectName = (quoted?.[1] ?? fileMatch[1]).trim();
  }
  return {
    segments: [...segments].sort(),
    bytes: bytes > 0 ? bytes : Math.round(4.2 * 1024 ** 3),
    metaName,
    subjectName,
  };
}

function nzbVaultKey(segments: string[]): string {
  const joined = segments.join("\n");
  const h1 = hash(joined).toString(16).padStart(8, "0");
  const h2 = hash(`nzb:${joined}`).toString(16).padStart(8, "0");
  return `nzb:${h1}${h2}${h1}${h2}${h1}${h2}${h1}${h2}`;
}

export function createReleaseConsoleMock(catalog: FakeTitle[]) {
  const byKey = new Map(catalog.map((t) => [t.key, t]));
  const pins = new Map<string, Pin>();
  const blocks = new Map<string, BlockEntry>();
  const titleBlocks = new Map<string, Set<string>>();
  const checks = new Map<string, HealthResult>();
  const releases = new Map<string, { rel: Release; key: string; title: string }>();
  const vaultEntries = new Map<string, { rel: Release; key: string }>();
  const history: HistoryRecord[] = [];
  let historySeq = 0;

  // Episode keys are "<showKey>.s<N>.e<M>" or 16-digit KindEpisode ("4...");
  // season keys "<showKey>.s<N>" or 16-digit KindSeason ("3...").
  function playable(key: string): Playable | null {
    const ep = /^(\d+)\.s(\d+)\.e(\d+)$/.exec(key);
    if (ep) {
      const show = byKey.get(ep[1]!);
      if (!show || show.type !== "show") return null;
      const s = Number(ep[2]);
      const e = Number(ep[3]);
      const code = `S${String(s).padStart(2, "0")}E${String(e).padStart(2, "0")}`;
      return {
        key,
        name: `${show.title} ${code}`,
        base: `${show.title.replace(/ /g, ".")}.${code}`,
      };
    }
    const t = byKey.get(key);
    if (t && t.type === "movie") {
      return {
        key,
        name: `${t.title} (${t.year})`,
        base: `${t.title.replace(/ /g, ".")}.${t.year}`,
        year: t.year,
      };
    }
    if (/^1\d{15}$/.test(key)) {
      return {
        key,
        name: `Movie ${key.slice(-4)}`,
        base: `Movie.${key.slice(-4)}.2026`,
        year: 2026,
      };
    }
    if (/^4\d{15}$/.test(key)) {
      const num = Number(key.slice(-8));
      const s = Math.max(1, Math.floor(num / 10000) || 1);
      const e = Math.max(1, num % 10000 || 1);
      const code = `S${String(s).padStart(2, "0")}E${String(e).padStart(2, "0")}`;
      return {
        key,
        name: `Series ${code}`,
        base: `Series.${code}`,
      };
    }
    return null;
  }

  function buildHashRelease(key: string, rawHash: string, rawName?: string): Release | null {
    const normalized = normalizeInfoHash(rawHash);
    if (!normalized) return null;
    const p = playable(key);
    if (!p) return null;
    const ep = /^(\d+)\.s(\d+)\.e(\d+)$/.exec(key);
    const id = ep ? `btih:${normalized}:s${ep[2]}e${ep[3]}` : `btih:${normalized}`;
    const trimmed = rawName?.trim() ?? "";
    const name = trimmed && !normalizeInfoHash(trimmed) ? trimmed : normalized;
    const rel: Release = {
      id,
      guid: `urn:btih:${normalized}`,
      indexer: "Info hash",
      infoHash: normalized,
      name,
      size: 0,
      pubDate: "",
      info: parseMockInfo(name),
      score: 0,
    };
    releases.set(id, { rel, key: p.key, title: p.name });
    return rel;
  }

  function releasesFor(p: Playable): Release[] {
    const list = VARIANTS.map((v, i) => {
      const id = `${p.key}-r${i}`;
      const rel: Release = {
        id,
        guid: id,
        indexer: v.indexer,
        name: `${p.base}.${v.suffix}`,
        size: Math.round(v.gb * 1024 ** 3),
        pubDate: new Date(Date.now() - (20 + (hash(id) % 900)) * 86400000).toISOString(),
        grabs: 5 + (hash(id) % 400),
        info: { title: p.name, year: p.year, ...v.info },
        score: 0,
      };
      releases.set(id, { rel, key: p.key, title: p.name });
      return rel;
    });
    for (const entry of vaultEntries.values()) {
      if (entry.key === p.key && !list.some((r) => r.id === entry.rel.id)) {
        list.push(entry.rel);
      }
    }
    return list;
  }

  function judge(rel: Release, profile: string): { reason?: string; score: number } {
    const info = rel.info;
    const score =
      (info.height ?? 0) / 20 +
      (info.source === "remux"
        ? 30
        : info.source === "webdl"
          ? 25
          : info.source === "bluray"
            ? 20
            : 5) +
      (info.dolbyVision ? 10 : 0) +
      (rel.indexer === "Library" ? 10 : 0) +
      Math.min(9, Math.log10((rel.grabs ?? 0) + 1) * 3);
    if (isExecutableReleaseName(rel.name)) return { reason: NOT_MEDIA_FILE_REASON, score };
    if (blocks.has(rel.id)) return { reason: "marked bad", score };
    if (info.stereo3d) return { reason: "3D copies require Play Version", score };
    if (info.source === "cam") return { reason: "cam not allowed", score };
    if (info.source === "screener") return { reason: "screener not allowed", score };
    const max = profile === "4K" || profile === "none" ? 2160 : profile === "720p" ? 720 : 1080;
    if ((info.height ?? 0) > max) return { reason: "above profile max resolution", score };
    if (profile === "download" && info.audioCodec === "dtshd")
      return { reason: "size too large for runtime", score };
    return { score };
  }

  function releaseHealth(id: string): HealthResult | undefined {
    const check = checks.get(id);
    if (check) return check;
    const rel = releases.get(id)?.rel;
    if (rel && isExecutableReleaseName(rel.name)) {
      return {
        releaseId: id,
        checkedAt: "",
        healthy: false,
        source: "rejected",
        reason: NOT_MEDIA_FILE_REASON,
      };
    }
    const blocked = blocks.get(id);
    if (blocked) {
      return {
        releaseId: id,
        checkedAt: "",
        healthy: false,
        source: "blocked",
        reason: blocked.reason,
      };
    }
  }

  function search(key: string, profile: string): Reply {
    const p = playable(key);
    if (!p) return fail(404, "not_found", "no such title");
    const name = profile || "1080p";
    if (![...PROFILES, "none", "download"].includes(name))
      return fail(400, "invalid", `no such quality profile: "${name}"`);
    const pin = pins.get(key) ?? null;
    const scoped = titleBlocks.get(key);
    const pinUsable = !scoped?.has(pin?.release.id ?? "") ? (pin?.release.id ?? "") : "";
    const candidates = releasesFor(p);
    if (pin && !candidates.some((r) => r.id === pin.release.id)) {
      candidates.push(pin.release);
    }
    const rows: ConsoleRelease[] = candidates.map((rel) => {
      const j = judge(rel, name === "download" ? "1080p" : name);
      const pinned = rel.id === pinUsable;
      const titleBlocked = scoped?.has(rel.id);
      const rejected =
        j.reason === NOT_MEDIA_FILE_REASON ||
        Boolean(titleBlocked) ||
        (!pinned && Boolean(j.reason || blocks.has(rel.id)));
      return {
        release: { ...rel, score: j.score },
        score: j.score,
        formatScore: rel.info.atmos ? 25 : 0,
        customFormats: rel.info.atmos ? [{ id: "atmos", name: "Atmos", score: 25 }] : [],
        rejected,
        reason: rejected ? j.reason : undefined,
        pinned,
        blocked: blocks.has(rel.id),
        titleBlocked,
        blockReason: blocks.get(rel.id)?.reason,
        health: releaseHealth(rel.id) ?? null,
      };
    });
    const accepted = rows
      .filter((r) => !r.rejected)
      .sort(
        (a, b) =>
          Number(b.release.id === pinUsable) - Number(a.release.id === pinUsable) ||
          b.score - a.score,
      );
    accepted.forEach((r, i) => {
      r.rank = i + 1;
      r.winner = i === 0;
    });
    return ok({
      titleKey: key,
      titleName: p.name,
      profile: name === "download" ? "1080p+download" : name,
      cached: true,
      searchedAt: new Date(Date.now() - 4 * 60000).toISOString(),
      duration: 1.2e9,
      winner: accepted[0]?.release.id,
      pin,

      releases: rows.sort((a, b) => (a.rank || 99) - (b.rank || 99) || b.score - a.score),
    });
  }

  function seasonSearch(seasonKey: string, profile: string): Reply {
    const match = /^(\d+)\.s(\d+)$/.exec(seasonKey);
    if (!match) return fail(400, "invalid", "key must be a season rating key");
    const show = byKey.get(match[1]!);
    if (!show || show.type !== "show") return fail(404, "not_found", "no such title");
    const s = Number(match[2]);
    const name = profile || "1080p";
    if (![...PROFILES, "none", "download"].includes(name))
      return fail(400, "invalid", `no such quality profile: "${name}"`);

    const count = 6 + (hash(seasonKey) % 4);
    const showBase = show.title.replace(/ /g, ".");
    const sCode = `S${String(s).padStart(2, "0")}`;
    const packName = `${showBase}.${sCode}.1080p.BluRay.x265-PACK`;
    const packInfo = {
      title: show.title,
      seasons: [s],
      fullSeason: true,
      height: 1080,
      source: "bluray",
      videoCodec: "hevc",
      audioCodec: "eac3",
      channels: "5.1",
      group: "PACK",
    };
    const packSize = Math.round(14.4 * 1024 ** 3);
    const episodeReleases: Record<string, string> = {};

    const episodes = Array.from({ length: count }, (_, idx) => {
      const epNum = idx + 1;
      const epKey = `${show.key}.s${s}.e${epNum}`;
      const p = playable(epKey)!;
      const packEpId = `${epKey}-pack0`;
      const packRel: Release = {
        id: packEpId,
        guid: `${seasonKey}-pack0`,
        indexer: "NZBgeek",
        name: packName,
        size: packSize,
        pubDate: new Date(Date.now() - 40 * 86400000).toISOString(),
        grabs: 180,
        info: packInfo,
        score: 82,
      };
      releases.set(packEpId, { rel: packRel, key: epKey, title: p.name });

      const pin = pins.get(epKey) ?? null;
      const pinUsable = pin?.release.id ?? "";
      const allRels = [...releasesFor(p), packRel];
      if (pin && !allRels.some((r) => r.id === pin.release.id)) {
        allRels.push(pin.release);
      }
      const rows: ConsoleRelease[] = [];
      for (const rel of allRels) {
        const j = judge(rel, name === "download" ? "1080p" : name);
        const pinned = rel.id === pin?.release.id;
        const executable = j.reason === NOT_MEDIA_FILE_REASON;
        const rejected = executable || (!pinned && Boolean(j.reason));
        if (rejected && !executable) continue;
        rows.push({
          release: { ...rel, score: j.score },
          score: j.score,
          formatScore: rel.info.atmos ? 25 : 0,
          rejected,
          reason: rejected ? j.reason : undefined,
          pinned,
          blocked: blocks.has(rel.id),
          health: releaseHealth(rel.id) ?? null,
        });
      }
      rows.sort(
        (a, b) =>
          Number(b.release.id === pinUsable) - Number(a.release.id === pinUsable) ||
          b.score - a.score,
      );
      const accepted = rows.filter((row) => !row.rejected);
      accepted.forEach((r, rankIdx) => {
        r.rank = rankIdx + 1;
        r.winner = rankIdx === 0;
      });
      if (!blocks.has(packEpId) && rows.some((r) => r.release.id === packEpId)) {
        episodeReleases[epKey] = packEpId;
      }
      return {
        key: epKey,
        season: s,
        episode: epNum,
        title: `Chapter ${epNum}`,
        winner: accepted[0]?.release.id,
        pin,
        releases: rows,
      };
    });

    const packs =
      Object.keys(episodeReleases).length > 0
        ? [
            {
              id: `${seasonKey}-pack0`,
              name: packName,
              indexer: "NZBgeek",
              size: packSize,
              info: packInfo,
              score: 82,
              formatScore: 0,
              episodeReleases,
            },
          ]
        : [];

    return ok({
      seasonKey,
      showKey: show.key,
      titleName: `${show.title} · ${s === 0 ? "Specials" : `Season ${s}`}`,
      season: s,
      profile: name === "download" ? "1080p+download" : name,
      searchedAt: new Date().toISOString(),
      duration: 9e8,
      partial: true,
      packs,
      episodes,
    });
  }

  function children(key: string): Reply {
    const season = /^(\d+)\.s(\d+)$/.exec(key);
    if (season) {
      const show = byKey.get(season[1]!);
      if (!show) return fail(404, "not_found", "no such title");
      const s = Number(season[2]);
      const items: ChildTitle[] = Array.from({ length: 6 + (hash(key) % 4) }, (_, i) => ({
        key: `${show.key}.s${s}.e${i + 1}`,
        type: "episode",
        title: `Chapter ${i + 1}`,
        season: s,
        episode: i + 1,
        pinned: pins.has(`${show.key}.s${s}.e${i + 1}`),
        fallback: pins.get(`${show.key}.s${s}.e${i + 1}`)?.fallback,
      }));
      return ok({ items });
    }
    const show = byKey.get(key);
    if (!show || show.type !== "show")
      return fail(400, "invalid", "key must be a show or season rating key");
    const items: ChildTitle[] = Array.from({ length: 1 + (hash(key) % 4) }, (_, i) => ({
      key: `${show.key}.s${i + 1}`,
      type: "season",
      title: `Season ${i + 1}`,
      season: i + 1,
    }));
    return ok({ items });
  }

  async function addNzb(q: URLSearchParams, body: unknown): Promise<Reply> {
    let rawKey = (q.get("key") ?? "").trim();
    let customName = (q.get("name") ?? "").trim();
    let filename = (q.get("filename") ?? "").trim();
    let xml = "";

    if (body instanceof FormData) {
      const formKey = body.get("key");
      if (!rawKey && typeof formKey === "string") rawKey = formKey.trim();
      const formName = body.get("name");
      if (!customName && typeof formName === "string") customName = formName.trim();
      const file = body.get("file") ?? body.get("nzb");
      if (file instanceof Blob) {
        if (!filename && "name" in file && typeof file.name === "string") filename = file.name;
        if (file.size > MAX_NZB_UPLOAD_BYTES) {
          return fail(413, "too_large", "NZB file exceeds the 64 MB upload limit");
        }
        const bytes = new Uint8Array(await file.arrayBuffer());
        xml = new TextDecoder("utf-8", { fatal: false }).decode(bytes);
      }
    } else if (typeof body === "string") {
      xml = body;
    }

    if (customName.length > 500) return fail(400, "invalid", "name is too long");
    const p = playable(rawKey);
    if (!p) return fail(400, "invalid", "key must be a movie or episode rating key");
    if (!xml.trim()) return fail(400, "invalid", "file is not a valid NZB");
    const parsed = parseMockNzb(xml);
    if (!parsed) return fail(400, "invalid", "file is not a valid NZB");

    const vaultKey = nzbVaultKey(parsed.segments);
    const prev = vaultEntries.get(vaultKey);
    const duplicate = Boolean(prev);
    let releaseName =
      customName ||
      (duplicate && prev?.rel.name ? prev.rel.name : "") ||
      parsed.metaName ||
      uploadedNzbStem(filename) ||
      parsed.subjectName ||
      "Uploaded NZB";
    releaseName = releaseName.trim();

    const rel: Release = {
      id: `vault-${vaultKey}`,
      guid: `vault:${vaultKey}`,
      indexer: "Library",
      name: releaseName,
      size: parsed.bytes,
      pubDate: "",
      info: parseMockInfo(releaseName),
      score: 0,
    };
    vaultEntries.set(vaultKey, { rel, key: p.key });
    releases.set(rel.id, { rel, key: p.key, title: p.name });
    return ok({ vaultKey, duplicate, release: rel });
  }

  function block(releaseId: string, reason: string, manual: boolean, key = ""): BlockEntry {
    const known = releases.get(releaseId);
    const now = new Date().toISOString();
    const prev = blocks.get(releaseId);
    const e: BlockEntry = {
      releaseId,
      name: known?.rel.name ?? prev?.name,
      indexer: known?.rel.indexer ?? prev?.indexer,
      titleKey: known?.key ?? (key || prev?.titleKey || "0"),
      titleName: known?.title ?? prev?.titleName,
      reason: prev?.manual && !manual ? prev.reason : reason,
      source: manual || prev?.manual ? "owner" : "auto",
      manual: manual || Boolean(prev?.manual),
      createdAt: prev?.createdAt ?? now,
      updatedAt: now,
    };
    if (manual && pins.get(e.titleKey)?.release.id === releaseId) {
      pins.delete(e.titleKey);
    }
    blocks.set(releaseId, e);
    return e;
  }

  function seed() {
    const movies = catalog.filter((t) => t.type === "movie").slice(0, 6);
    movies.forEach((m, i) => {
      const p = playable(m.key)!;
      const rels = releasesFor(p);
      if (i === 0) {
        pins.set(m.key, {
          titleKey: m.key,
          titleName: p.name,
          release: rels[2]!,
          note: "The only encode with the original mix",
          pinnedAt: new Date(Date.now() - 3 * 86400000).toISOString(),
          lastStatus: "healthy",
          lastCheckedAt: new Date(Date.now() - 2 * 3600000).toISOString(),
        });
      }
      if (i === 1) block(rels[1]!.id, "health: missing articles", false);
      if (i === 2) {
        const releaseId = rels[2]!.id;
        checks.set(releaseId, {
          releaseId,
          checkedAt: new Date(Date.now() - 3600000).toISOString(),
          healthy: true,
          source: "check",
        });
        block(releaseId, "Wrong audio language", true);
      }
      const winner = i === 0 ? rels[2]! : rels[1]!;
      const qualityFallback = i === 4;
      const reused = i === 2;
      const profile = qualityFallback ? "4K" : "1080p";
      const trace: ResolverTrace = {
        titleKey: m.key,
        titleName: p.name,
        profile,
        at: new Date(Date.now() - (i * 47 + 11) * 60000).toISOString(),
        searchDuration: 1.8e9,
        routing: i === 1 ? "Usenet first" : undefined,
        winner: i === 3 ? undefined : winner.id,
        err: i === 3 ? "no healthy candidates" : undefined,
        failover: i === 4,
        playbackReason: qualityFallback
          ? "Higher-ranked releases did not pass their playback checks."
          : reused
            ? "Ether reused this release because it passed an earlier playback check."
            : undefined,
        pinned: i === 0 ? rels[2]!.id : undefined,
        pinStatus: i === 0 ? "used" : undefined,
        chooser: i === 3 ? undefined : i === 0 ? "viewer" : "auto",
        chosenVersion: i === 0 ? "1080p Blu-ray · Original audio mix" : undefined,
        candidates: rels.map((r) => {
          const j = judge(r, profile);
          const failed = qualityFallback && r.id === rels[0]!.id;
          const won = i !== 3 && r.id === winner.id;
          return {
            releaseId: r.id,
            name: r.name,
            indexer: r.indexer,
            score: j.score,
            size: r.size,
            rejected: failed || i === 3 || (!won && Boolean(j.reason)),
            reason: failed || (i === 3 && !j.reason) ? "health: unhealthy" : j.reason,
            healthChecked: won || failed || (i === 3 && !j.reason),
            healthy: won,
            fetchDuration: won && !reused ? 3.1e8 : 0,
            healthDuration: won && !reused ? 6.4e8 : 0,
            pinned: i === 0 && r.id === rels[2]!.id,
          };
        }),
      };
      history.push(record(trace));
    });
  }

  function record(trace: ResolverTrace): HistoryRecord {
    const won = trace.candidates?.find((c) => c.releaseId === trace.winner);
    return {
      id: ++historySeq,
      at: trace.at,
      titleKey: trace.titleKey,
      titleName: trace.titleName,
      profile: trace.profile,
      releaseId: trace.winner,
      releaseName: won?.name,
      indexer: won?.indexer,
      size: won?.size,
      error: trace.err,
      failover: trace.failover,
      pinned: trace.pinStatus === "used",
      chooser: trace.chooser,
      chosenVersion: trace.chosenVersion,
      candidates: trace.candidates?.length ?? 0,
      trace,
    };
  }

  seed();

  function previewRules(body: unknown): Reply {
    const input = (body ?? {}) as {
      profile?: { releaseRules?: RuleDraft[] };
      key?: string;
      names?: string[];
    };
    const rules = input.profile?.releaseRules ?? [];
    if (rules.length > 32)
      return fail(400, "invalid", "at most 32 release preferences are allowed");
    if ((input.names?.length ?? 0) > 0 && input.key)
      return fail(400, "invalid", "choose a title or filenames, not both");
    if ((input.names?.length ?? 0) > 100) return fail(400, "invalid", "at most 100 filenames");
    for (const rule of rules) {
      for (const c of [
        ...(rule.conditions ?? []),
        ...(rule.unless ?? []),
        ...(rule.fallback ?? []),
      ]) {
        if (c.operator === "regex") {
          try {
            new RegExp(c.value ?? "");
          } catch {
            return fail(400, "invalid", "invalid expression");
          }
        }
      }
    }
    const names = (input.names ?? []).map((n) => n.trim()).filter(Boolean);
    const rows = names.map((name, i) => judgeDraft(name, i, rules));
    if (input.key && names.length === 0) {
      const p = playable(input.key);
      if (!p) return fail(404, "not_found", "no such title");
      for (const rel of releasesFor(p)) {
        const row = judgeDraft(rel.name, rows.length, rules);
        row.release = rel;
        rows.push(row);
      }
    }
    const warning = draftConflict(rules);
    return ok({ releases: rows, warning });
  }

  function handle(
    method: string,
    seg: string[],
    q: URLSearchParams,
    body: unknown,
  ): Reply | Promise<Reply> | null {
    if (seg[0] !== "releases") return null;
    const route = `${method} /${seg.slice(1).join("/")}`;
    if (route === "POST /nzb") return addNzb(q, body);
    const b = (body ?? {}) as Record<string, string>;
    switch (route) {
      case "GET /profiles":
        return ok({ default: "1080p", profiles: PROFILES, special: ["none", "download"] });
      case "POST /rules/preview":
        return previewRules(body);
      case "POST /search":
        return search(q.get("key") ?? "", q.get("profile") ?? "");
      case "POST /season": {
        const key =
          q.get("key") ||
          (q.get("show") && q.get("season") !== null ? `${q.get("show")}.s${q.get("season")}` : "");
        return seasonSearch(key, q.get("profile") ?? "");
      }
      case "POST /forget":
        return playable(b.key ?? "")
          ? ok({ ok: true })
          : fail(400, "invalid", "key must be a movie or episode rating key");
      case "POST /health": {
        const known = releases.get(b.releaseId ?? "");
        if (!known)
          return fail(
            404,
            "unknown_release",
            "release is not among recent search results; search again",
          );
        const health = releaseHealth(known.rel.id);
        if (health?.source === "rejected")
          return ok({ ...health, checkedAt: new Date().toISOString() });
        const unavailable = Boolean(known.rel.infoHash?.startsWith("dead"));
        const healthy = !unavailable && !/YTS/.test(known.rel.name);
        const res: HealthResult = {
          releaseId: known.rel.id,
          checkedAt: new Date().toISOString(),
          healthy,
          reason: unavailable
            ? "nzb fetch: release not available"
            : healthy
              ? undefined
              : "health: unhealthy",
          duration: 9e8,
          source: "check",
          blocked: !healthy && !unavailable,
        };
        if (!healthy && !unavailable)
          block(known.rel.id, "owner health check: health: unhealthy", false);
        checks.set(known.rel.id, res);
        for (const [pinKey, p] of pins) {
          if (p.release.id === known.rel.id) {
            pins.set(pinKey, {
              ...p,
              lastStatus: healthy ? "healthy" : unavailable ? "unavailable" : "unhealthy",
              lastReason: res.reason,
              lastCheckedAt: res.checkedAt,
            });
          }
        }
        return ok(res);
      }
      case "GET /pins":
        return ok({
          pins: [...pins.values()].sort((a, b2) => b2.pinnedAt.localeCompare(a.pinnedAt)),
        });
      case "POST /pins": {
        const hasId = Boolean((b.releaseId ?? "").trim());
        const hasHash = Boolean((b.infoHash ?? "").trim());
        if (hasId === hasHash) return fail(400, "invalid", "provide releaseId or infoHash");
        let targetKey = b.key ?? "";
        let targetTitle = "";
        let rel: Release;
        if (hasId) {
          const known = releases.get(b.releaseId ?? "");
          if (!known)
            return fail(
              404,
              "unknown_release",
              "release is not among recent search results; search again",
            );
          targetKey = targetKey || known.key;
          targetTitle = known.title;
          rel = known.rel;
        } else {
          const p = playable(targetKey);
          if (!p) return fail(400, "invalid", "key must be a movie or episode rating key");
          const built = buildHashRelease(targetKey, b.infoHash ?? "", b.name);
          if (!built)
            return fail(
              400,
              "invalid",
              "infoHash must be a 40-character hex or 32-character base32 info hash",
            );
          targetTitle = p.name;
          rel = built;
        }

        const pin: Pin = {
          titleKey: targetKey,
          titleName: targetTitle,
          release: rel,
          note: b.note || undefined,
          fallback: (body as { fallback?: boolean } | undefined)?.fallback === true || undefined,
          pinnedAt: new Date().toISOString(),
          lastCheckedAt: "0001-01-01T00:00:00Z",
        };
        const blocklistRemoved = blocks.get(rel.id)?.manual;
        blocks.delete(rel.id);
        checks.delete(rel.id);
        pins.set(pin.titleKey, pin);
        return ok({ ...pin, blocklistRemoved });
      }
      case "POST /pins/batch": {
        const batch = (body ?? {}) as {
          pins?: { key?: string; releaseId?: string; infoHash?: string; name?: string }[];
          note?: string;
          fallback?: boolean;
        };
        const items = batch.pins ?? [];
        if (items.length === 0) return fail(400, "invalid", "at least one pin is required");
        const prepared: { key: string; title: string; rel: Release }[] = [];
        for (const item of items) {
          const hasId = Boolean((item.releaseId ?? "").trim());
          const hasHash = Boolean((item.infoHash ?? "").trim());
          if (hasId === hasHash) return fail(400, "invalid", "provide releaseId or infoHash");
          if (hasId) {
            const known = releases.get(item.releaseId ?? "");
            if (!known)
              return fail(
                404,
                "unknown_release",
                "release is not among recent search results; search again",
              );

            prepared.push({ key: item.key ?? known.key, title: known.title, rel: known.rel });
          } else {
            const k = item.key ?? "";
            const p = playable(k);
            if (!p) return fail(400, "invalid", "key must be a movie or episode rating key");
            const built = buildHashRelease(k, item.infoHash ?? "", item.name);
            if (!built)
              return fail(
                400,
                "invalid",
                "infoHash must be a 40-character hex or 32-character base32 info hash",
              );

            prepared.push({ key: k, title: p.name, rel: built });
          }
        }
        const now = new Date().toISOString();
        const saved: Pin[] = prepared.map((item) => {
          const pin: Pin = {
            titleKey: item.key,
            titleName: item.title,
            release: item.rel,
            note: batch.note || undefined,
            fallback: batch.fallback === true || undefined,
            pinnedAt: now,
            lastCheckedAt: "0001-01-01T00:00:00Z",
          };
          const blocklistRemoved = blocks.get(item.rel.id)?.manual;
          blocks.delete(item.rel.id);
          checks.delete(item.rel.id);
          pins.set(pin.titleKey, pin);
          return { ...pin, blocklistRemoved };
        });
        return ok({ pins: saved });
      }
      case "GET /blocklist": {
        const needle = (q.get("q") ?? "").toLowerCase();
        const items = [...blocks.values()]
          .filter(
            (e) =>
              (!q.get("source") || e.source === q.get("source")) &&
              (!q.get("key") || e.titleKey === q.get("key")) &&
              (!needle || `${e.name ?? ""} ${e.titleName ?? ""}`.toLowerCase().includes(needle)),
          )
          .sort((a, b2) => b2.updatedAt.localeCompare(a.updatedAt))
          .map((entry) => ({ ...entry, health: releaseHealth(entry.releaseId) }));
        return ok({ items, total: items.length });
      }
      case "POST /bad-release":
      case "POST /blocklist":
        if (!b.releaseId) return fail(400, "invalid", "releaseId is required");
        return ok(block(b.releaseId, b.reason || "blocked by owner", true, b.key));
      case "GET /history": {
        const key = q.get("key");
        const items = history
          .filter((h) => !key || h.titleKey === key)
          .sort((a, b2) => b2.at.localeCompare(a.at))
          .map((h) => ({ ...h, trace: undefined }));
        return ok({ items, total: items.length });
      }
    }
    if (method === "DELETE" && seg[1] === "pins" && seg[2]) {
      return pins.delete(seg[2]) ? ok(null, 204) : fail(404, "not_found", "the title has no pin");
    }
    if (method === "DELETE" && seg[1] === "blocklist" && seg[2]) {
      checks.delete(seg[2]);
      return blocks.delete(seg[2]) ? ok(null, 204) : fail(404, "not_found", "not found");
    }
    if (method === "PUT" && seg[1] === "title-blocks" && seg[2]) {
      const key = seg[2];
      const input = body as { releaseId: string; blocked: boolean };
      const scoped = titleBlocks.get(key) ?? new Set<string>();
      if (input.blocked) scoped.add(input.releaseId);
      else scoped.delete(input.releaseId);
      titleBlocks.set(key, scoped);
      return ok(null, 204);
    }
    if (method === "GET" && seg[1] === "history" && seg[2]) {
      const h = history.find((x) => x.id === Number(seg[2]));
      return h ? ok(h) : fail(404, "not_found", "not found");
    }
    if (method === "POST" && seg[1] === "titles" && seg[2] && seg[3] === "children") {
      return children(seg[2]);
    }
    return fail(404, "not_found", "no such release console endpoint");
  }

  function samplePlay() {
    const movie = catalog.find((entry) => entry.type === "movie");
    const item = movie && playable(movie.key);
    if (!item) return undefined;
    const release = releasesFor(item)[0];
    return release
      ? {
          title: item.name,
          ratingKey: Number(item.key),
          releaseId: release.id,
          releaseName: release.name,
        }
      : undefined;
  }

  return { handle, pins, blocks, history, vaultEntries, samplePlay };
}
