import { getLocale, t, tn } from "../i18n";

export function viewerConnectionFallback(reason?: string): string {
  const match =
    /^The viewer's connection couldn't keep up \(about ([\d.]+) Mbps available, ([\d.]+) Mbps needed\), so Ether lowered the quality\.$/.exec(
      reason ?? "",
    );
  if (!match) return "";
  const number = new Intl.NumberFormat(getLocale(), { maximumFractionDigits: 1 });
  return t(
    "The viewer's connection couldn't keep up (about {connection} Mbps available, {stream} Mbps needed), so Ether lowered the quality.",
    { connection: number.format(Number(match[1])), stream: number.format(Number(match[2])) },
  );
}

export function qualityFallback(reason?: string): string {
  if (!reason) return "";
  const connection = viewerConnectionFallback(reason);
  if (connection) return connection;
  const match = /^Played in (.+): no acceptable (\d+p) or better release was found\.$/.exec(reason);
  return match
    ? t("Played in {quality}: no acceptable {minimum} or better release was found.", {
        quality: match[1],
        minimum: match[2],
      })
    : reason;
}

export function checksumMismatchSummary(reason: string): string {
  return /the file matched none of the copies listed by the plugin/i.test(reason)
    ? t("The file matched none of the copies listed by the plugin")
    : "";
}

type DecisionClause = { text: string; generic?: boolean; unknown?: boolean; canceled?: boolean };

export function differentTitleReason(reason: string): string {
  if (reason === "The search only found copies for other titles.") {
    return t("The search only found copies for other titles.");
  }
  const match = /^The only copy found was for a different title \((.+)\)\.$/.exec(reason);
  return match
    ? t("The only copy found was for a different title ({title}).", { title: match[1] })
    : "";
}

function classifyDecisionClause(line: string): DecisionClause {
  const differentTitle = differentTitleReason(line);
  if (differentTitle) return { text: differentTitle };
  if (line === "No copy is ready to play.") {
    return { text: t("No copy is ready to play.") };
  }
  if (
    line === "No matching copy was found." ||
    line === "selected version does not match this title"
  ) {
    return { text: t("No matching copy was found.") };
  }
  if (
    line.startsWith("A copy couldn't be checked in time.") ||
    line.includes("deferred by Ether's account spacing")
  ) {
    return { text: t("A copy couldn't be checked in time.") };
  }
  const fallback = qualityFallback(line);
  if (fallback !== line) return { text: fallback };

  const mismatch = checksumMismatchSummary(line);
  if (mismatch) return { text: mismatch };
  // Playback timeline summary: "every release failed (3 tried): <last error>".
  const everyFailed = /^every release failed \((\d+) tried\)(?::\s*(.*))?$/i.exec(line.trim());
  if (everyFailed) {
    const count = Number(everyFailed[1]);
    const head = tn(
      count,
      "The one release Ether tried failed to play",
      "All {count} releases Ether tried failed to play",
    );
    const detail = everyFailed[2] ? classifyDecisionClause(everyFailed[2]) : null;
    return {
      text:
        detail && !detail.unknown && !detail.canceled && detail.text
          ? `${head}: ${detail.text}`
          : head,
    };
  }
  if (/blocked by content rating/i.test(line)) {
    return { text: t("Blocked by the viewer's rating limit") };
  }
  if (/blocked by content policy/i.test(line)) {
    return { text: t("Blocked by the viewer's content settings") };
  }

  const profile = /^No release matched this viewer's quality profile \((.*)\)$/.exec(line);
  if (profile) {
    return {
      text: t("No release matched this viewer's quality profile ({profile})", {
        profile: profile[1],
      }),
    };
  }
  if (/needs a video transcode|without a video transcode/i.test(line)) {
    return { text: t("Every matching release needs a video transcode, and transcoding is off") };
  }
  if (/no acceptable candidates/i.test(line)) {
    return { text: t("No releases matched this quality profile") };
  }
  if (/no healthy candidates/i.test(line)) {
    return { text: t("Every matching release failed its health check") };
  }
  if (
    /cached unavailable \(cooloff\)|speculative search skipped after a recent empty answer/i.test(
      line,
    )
  ) {
    return { text: t("Skipped: nothing was found on a recent check") };
  }
  if (/provider busy|stream limit reached/i.test(line)) {
    return { text: t("A source reached its limit of simultaneous streams") };
  }
  if (/title has not been released/i.test(line)) {
    return { text: t("Not released yet") };
  }
  if (/background check cannot decide this source|add-on streams open only for play/i.test(line)) {
    return { text: t("Background check skipped sources that only open at play time") };
  }
  if (
    /discovery share reached|held back by local budget|speculative search paused after a budget refusal/i.test(
      line,
    )
  ) {
    return { text: t("Skipped to save indexer searches for playback") };
  }
  if (/indexer host busy/i.test(line)) {
    return { text: t("Indexer host is busy") };
  }
  if (/indexer daily budget exhausted|daily api limit reached/i.test(line)) {
    return { text: t("Daily indexer search limit reached") };
  }
  if (/context deadline exceeded|timed out|no answer within/i.test(line)) {
    return { text: t("Timed out waiting for sources") };
  }
  if (/pinned release .*(cannot be played|couldn.t be opened)/i.test(line)) {
    return { text: t("Pinned release couldn't be played") };
  }
  const queuedBehind = /\b(queued at [^:]+? behind \d+ active downloads?)\b/i.exec(line);
  if (queuedBehind) {
    return {
      text: `${t("Not cached yet — queued to download on debrid")} (${queuedBehind[1]})`,
    };
  }
  if (
    /not cached on the debrid service.*(?:download queued|sent to the debrid service to download)|download queued/i.test(
      line,
    )
  ) {
    return { text: t("Not cached yet — queued to download on debrid") };
  }
  if (/holds as many items as it may store/i.test(line)) {
    return { text: t("Not cached, and the debrid account is full") };
  }
  if (/active-download limit/i.test(line)) {
    return { text: t("Not cached, and debrid is at its download limit") };
  }
  if (/did not take it to download|download queuing is unavailable/i.test(line)) {
    return { text: t("Not cached, and debrid couldn't queue the download") };
  }
  if (/cached torrents only is on/i.test(line)) {
    return { text: t("Not cached on debrid (cached-only mode is on)") };
  }
  if (/not cached/i.test(line)) {
    return { text: t("Not cached by any debrid provider") };
  }
  if (/incorrect api key|rejected the api key|unauthorized/i.test(line)) {
    return { text: t("Source rejected the API key") };
  }
  if (/no active premium subscription|account suspended|account not verified/i.test(line)) {
    return { text: t("A source account needs attention (subscription or verification)") };
  }
  if (/no indexers? configured|no enabled indexer/i.test(line)) {
    return { text: t("No indexers configured") };
  }
  if (/indexer paused after repeated failures/i.test(line)) {
    return { text: t("Indexer paused after repeated failures") };
  }
  if (/this release doesn't contain the track|archive holds no track matching/i.test(line)) {
    return { text: t("This release doesn't contain the track") };
  }
  if (/article missing on all providers/i.test(line)) {
    return { text: t("This release is incomplete on every Usenet provider") };
  }
  if (/corrupt article or media data/i.test(line)) {
    return { text: t("Release data is corrupt or incomplete") };
  }
  if (/media source temporarily unavailable/i.test(line)) {
    return { text: t("Sources were temporarily unavailable") };
  }
  if (/this archive format or compression method cannot be streamed/i.test(line)) {
    return { text: t("This release is packed in an archive Ether can't stream") };
  }
  if (/release cannot be streamed/i.test(line)) {
    return { text: t("This release can't be streamed (unsupported format)") };
  }
  if (/release has no usable file for this request/i.test(line)) {
    return { text: t("This release has no playable file for this title") };
  }
  if (/item is still being prepared/i.test(line)) {
    return { text: t("Still being prepared, try again in a moment") };
  }
  if (/playback preparation jobs are all busy/i.test(line)) {
    return { text: t("Ether was busy preparing other plays") };
  }
  if (/transcode capacity exhausted/i.test(line)) {
    return { text: t("No transcoding capacity was free") };
  }
  if (/version unavailable/i.test(line)) {
    return { text: t("The picked version isn't available") };
  }
  if (/not available yet/i.test(line)) {
    return {
      text: t(
        "No playable release found yet: nothing on your sources matched, or every match was rejected",
      ),
      generic: true,
    };
  }

  if (/context canceled|^the app stopped waiting$/i.test(line)) {
    return { text: t("The app stopped waiting"), canceled: true };
  }

  let cleaned = line.trim();
  while (/^(?:resolver|newznab|torznab|debrid|usenet):\s*/i.test(cleaned)) {
    cleaned = cleaned.replace(/^(?:resolver|newznab|torznab|debrid|usenet):\s*/i, "");
  }
  cleaned = cleaned.replace(/\s+/g, " ").trim();
  if (!cleaned) return { text: "" };
  return { text: cleaned.charAt(0).toUpperCase() + cleaned.slice(1), unknown: true };
}

/**
 * Plain-language summary of a resolver decision error for the History table and
 * drawer header. Multi-source Go error chains are collapsed and deduplicated;
 * the raw detail stays available in the decision drawer.
 */
export function decisionErrorSummary(raw?: string): string {
  if (!raw) return "";
  const trimmed = raw.trim();
  if (!trimmed) return "";
  const fallback = qualityFallback(trimmed);
  if (fallback !== trimmed) return fallback;

  const items: DecisionClause[] = [];
  const seen = new Set<string>();
  for (const rawLine of trimmed.split(/\r?\n/)) {
    const line = rawLine.trim();
    if (!line) continue;
    const item = classifyDecisionClause(line);
    if (!item.text || seen.has(item.text)) continue;
    seen.add(item.text);
    items.push(item);
  }
  const reasons = items.some((x) => !x.canceled) ? items.filter((x) => !x.canceled) : items;
  const filtered = reasons.some((x) => !x.generic) ? reasons.filter((x) => !x.generic) : reasons;
  return filtered.map((x) => x.text).join(" · ");
}
