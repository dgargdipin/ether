import { getLocale, localized, msg, t } from "../../i18n";
import type { SupportCapture } from "../../lib/api";
import { formatNumber } from "../../lib/format";

const PLAYLIST_WITHOUT_DELIVERY = msg(
  "Ether saw a playlist request but could not match it to any video or audio sent.",
);
const LIMITED_PLAYBACK_DETAIL = msg(
  "Playback details may be limited when Ether cannot identify the device.",
);

// Captures and saved problems carry English text for readers outside the console.
export function supportEvidenceText(text: string): string {
  switch (text) {
    case PLAYLIST_WITHOUT_DELIVERY:
      return t(PLAYLIST_WITHOUT_DELIVERY);
    case LIMITED_PLAYBACK_DETAIL:
      return t(LIMITED_PLAYBACK_DETAIL);
    default:
      return text;
  }
}

export function supportOutcomeText(outcome: string): string {
  switch (outcome) {
    case "ok":
      return t("Passed");
    case "canceled":
      return t("Cancelled");
    case "timeout":
      return t("Timed out");
    case "failed":
      return t("Failed");
    default:
      return "";
  }
}

type Coverage = SupportCapture["coverage"][number];
type Identity = NonNullable<SupportCapture["preview"]>["identity"];

const COVERAGE_SECTIONS = localized<Record<string, string>>(() => ({
  connectivity: t("Connectivity"),
  hardware: t("Hardware"),
  logs: t("Server logs"),
  "release-search": t("Release searches"),
  sessions: t("Sessions"),
  settings: t("Settings"),
  storage: t("Storage"),
  viewer: t("Viewer state"),
}));

// Some collector and status pairs have several messages. Keep their distinctions
// while letting the downloadable report retain the original technical wording.
export function recordingCoverageText(gap: Coverage): string {
  const { collector, status, detail } = gap;
  switch (`${collector}:${status}`) {
    case "server:complete":
      return t("Server logs saved");
    case "client:unavailable":
      return t("The server cannot see what happens inside the playback app.");
    case "compose:unavailable":
      return t("This recording cannot see the host's Docker Compose settings.");
    case "dns:unavailable":
      return t("DNS lookups from outside the server were not recorded.");
    case "cluster:unavailable":
      return t("Events from other servers in the cluster are not included.");
    case "protocols:partial":
      return t(LIMITED_PLAYBACK_DETAIL);
    case "artwork:partial":
      return t(
        "Image requests without a device ID are included only for the selected signed-in viewer. Missing requests do not prove that the app made none.",
      );
    case "playback:partial":
      return t(
        "Playback requests without a device ID are included for the selected signed-in viewer. They do not identify a device. A request alone does not show that a response arrived. The report keeps format support and which request fields were present. It leaves out credentials and custom playback rules. Older copy selection records describe the title. Format support for each request is listed separately.",
      );
    case "query:omitted":
      return t(
        "Unrecognized request fields are hidden because they may contain sign-in details or addresses.",
      );
    case "device:unconfirmed":
      return t("Device not identified. Device-specific playback evidence was omitted.");
    case "encoder:omitted":
      return t("Video conversion events without a known device or playback session were left out.");
    case "events:partial":
      return t(
        "Some earlier activity may be missing because the server received too many events before you chose a device.",
      );
    case "viewer:unavailable":
      return detail.startsWith("Multiple viewers")
        ? t(
            "Several viewers used this device during the recording, so their viewing data was left out.",
          )
        : t("No signed-in viewer was seen on this device.");
    case "logs:unavailable":
      return detail.startsWith("Rotated logs")
        ? t("Older server log files were not read.")
        : t("No server log lines could be matched to the recording.");
    case "logs:truncated":
      return t("The server logs reached their line limit. Each included line is complete.");
    case "logs:omitted":
      return t(
        "The ZIP includes debug logs and known log messages. It hides identifying parts of request paths and leaves out file paths and unrecognized fields. Error text is included only with titles. Usernames, addresses and titles are included only when listed above.",
      );
    case "events.jsonl:empty":
      return t("No playback events were recorded.");
    case "zip:truncated":
      return t("The ZIP exceeded its size limit.");
  }

  // Capture payloads carry counts in the detail string. These three
  // messages have fixed collector/status pairs and fixed numeric positions.
  const counts = detail.match(/\d+/g)?.map((n) => formatNumber(Number(n))) ?? [];
  if (collector === "events" && status === "truncated" && counts.length === 2) {
    return t("The recording ran out of room. It dropped {events} events ({samples} samples).", {
      events: counts[0]!,
      samples: counts[1]!,
    });
  }
  if (collector === "events" && status === "omitted" && counts.length === 1) {
    return t(
      "Combined samples crossed the start or end of the recording. Samples left out: {count}.",
      {
        count: counts[0]!,
      },
    );
  }
  if (collector === "events.jsonl" && status === "truncated" && counts.length === 1) {
    return t(
      "The event log reached its size limit. It kept the newest events and left out {count}.",
      {
        count: counts[0]!,
      },
    );
  }
  switch (detail) {
    case "Omitted because the redaction check did not accept the file.":
      return t("{file} was left out because it did not pass the privacy check.", {
        file: collector,
      });
    case "Left out to stay within the archive byte budget.":
      return t("{file} was left out to keep the ZIP within its size limit.", { file: collector });
    case "Left out because including it would drop a file that holds listed identity.":
      return t("{file} was left out to make room for a file with details listed above.", {
        file: collector,
      });
    case "Some events were omitted because the redaction check did not accept them.":
      return t("Some events did not pass the privacy check and were left out.");
    case "A log record was omitted because the redaction check did not accept it.":
      return t("A log line did not pass the privacy check and was left out.");
  }
  if (Object.hasOwn(COVERAGE_SECTIONS, collector)) {
    const section = COVERAGE_SECTIONS[collector]!;
    if (status === "unavailable") return t("{section} · Nothing collected", { section });
    if (status === "failed") return t("{section} · Collection failed", { section });
  }
  return detail;
}

export function recordingIdentityText(identity: Identity): string[] {
  const included: string[] = [];
  const omitted: string[] = [];
  const fields: [boolean, string][] = [
    [identity.usernamesIncluded, t("Usernames")],
    [identity.addressesIncluded, t("Addresses")],
    [identity.titlesIncluded, t("Titles and source names")],
  ];
  for (const [isIncluded, name] of fields) (isIncluded ? included : omitted).push(name);
  const list = new Intl.ListFormat(getLocale());
  const lines: string[] = [];
  if (included.length)
    lines.push(t("Included in the ZIP: {items}", { items: list.format(included) }));
  if (omitted.length)
    lines.push(t("Left out of the ZIP: {items}", { items: list.format(omitted) }));
  if (!identity.titlesIncluded) {
    lines.push(
      t(
        "In playback decisions, the report replaces release names with resolution, source, group, size and a code unique to this recording.",
      ),
    );
  }
  return lines;
}

export function recordingRedactionText(text: string): string {
  switch (text) {
    case "Known credential values are removed. Free-text log lines are omitted. This is not a guarantee that every unrecognized secret is gone.":
      return t(
        "The ZIP removes known sign-in details and free-form log messages. It may still contain private information Ether did not recognize.",
      );
    case "Tokens, passwords and links are removed.":
      return t("Tokens, passwords and links are removed.");
    default:
      return text;
  }
}
