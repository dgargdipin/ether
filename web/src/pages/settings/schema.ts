import { createElement } from "react";
import { QualityHelp } from "../releases/QualityHelp";
import { localized, t } from "../../i18n";
import type { FieldGroup } from "./SchemaForm";

export const SERVER: FieldGroup[] = localized(() => [
  {
    id: "identity",
    title: t("What viewers see"),
    description: t("The name apps show for this server."),
    fields: [
      {
        key: "friendlyName",
        label: t("Server name"),
        kind: "text",
        help: t("How the server appears in apps."),
      },
      {
        key: "resumeAfterSeconds",
        label: t("Keep a resume point after"),
        kind: "number",
        min: 0,
        max: 3600,
        step: 1,
        unit: "s",
        help: t(
          "How many seconds into a title a viewer must be before Ether keeps a resume point, in every app. 0 keeps the default: 5% of the title.",
        ),
      },
      {
        key: "pausedStreamMinutes",
        label: t("Close a paused stream after"),
        kind: "number",
        min: 0,
        max: 1440,
        step: 1,
        unit: "min",
        help: t(
          "How long a stream can stay paused before Ether closes it and frees its place (2–1440 minutes; streams are closed no sooner than about 2 minutes). The viewer can press play again to start a new one from where they were. 0 keeps the default: 30 minutes.",
        ),
      },
    ],
  },
  {
    id: "console",
    title: t("Console"),
    fields: [
      {
        key: "startupAnimation",
        label: t("Startup animation"),
        kind: "bool",
        help: t("Show the animated splash when opening the console."),
      },
    ],
  },
  {
    id: "connect",
    title: t("How apps connect"),
    description: t("The address apps use to reach this computer."),
    fields: [],
    more: [
      {
        key: "allowRemoteConsole",
        label: t("Open this console from outside your network"),
        kind: "bool",
        help: t(
          "For reaching this console through your own domain or reverse proxy when you're away. Only the Plex account that owns this server can sign in. Off keeps it to your home network and VPN.",
        ),
      },
      {
        key: "bindAddress",
        label: t("Listen address"),
        kind: "text",
        help: t("0.0.0.0 listens on every network interface."),
      },
      {
        key: "machineIdentifier",
        label: t("Machine identifier"),
        kind: "readonly",
        help: t("Generated on first run; never changes."),
      },
      {
        key: "webFrameOrigins",
        label: t("Sites that may embed this page"),
        kind: "list",
        placeholder: "https://home.example.com",
        help: t("Exact addresses allowed to frame the owner page. Empty means nowhere."),
      },
    ],
  },
]);

/** server.logLevel, edited on Maintenance › Logs. */
export const LOG_LEVEL: FieldGroup[] = localized(() => [
  {
    id: "logLevel",
    title: t("What gets recorded"),
    fields: [
      {
        key: "logLevel",
        label: t("Log level"),
        kind: "select",
        options: [
          { value: "debug", label: t("Debug") },
          { value: "info", label: t("Info") },
          { value: "warn", label: t("Warnings") },
          { value: "error", label: t("Errors only") },
        ],
      },
    ],
  },
]);

/** server stream limits, edited on Playback › Streams & transcoding. */
export const STREAM_LIMITS: FieldGroup[] = localized(() => [
  {
    id: "streams",
    title: t("Who can watch at once"),
    description: t(
      "Leave these at the defaults unless too many people are watching at the same time.",
    ),
    fields: [],
    more: [
      {
        key: "defaultStreamLimit",
        label: t("Streams per viewer"),
        kind: "number",
        min: 0,
        step: 1,
        help: t("Default simultaneous streams for each viewer. 0 = unlimited."),
      },
      {
        key: "maxStreams",
        label: t("Server-wide limit"),
        kind: "number",
        min: 0,
        step: 1,
        help: t(
          "With 0, only Usenet playback is limited. Ether allows one stream per eight connections from enabled primary providers, rounded up.",
        ),
      },
    ],
  },
]);

/** server.* keys edited on the cluster "This computer" group. */
const ON_THIS_COMPUTER = new Set([
  "port",
  "bindAddress",
  "machineIdentifier",
  "trustedProxyCIDRs",
  "homeNetworks",
]);

/**
 * General's server groups on a cluster node. Shared names stay put. The
 * listener and this computer's weight gather together.
 */
export function clusterServerGroups(): FieldGroup[] {
  const localFields: FieldGroup["fields"] = [];
  const localMore: NonNullable<FieldGroup["more"]> = [];
  const shared = SERVER.flatMap((g) => {
    const fields = g.fields.filter((f) => !ON_THIS_COMPUTER.has(f.key));
    const more = (g.more ?? []).filter((f) => !ON_THIS_COMPUTER.has(f.key));
    localFields.push(...g.fields.filter((f) => ON_THIS_COMPUTER.has(f.key)));
    localMore.push(...(g.more ?? []).filter((f) => ON_THIS_COMPUTER.has(f.key)));
    if (!fields.length && !more.length) return [];
    return [{ ...g, fields, more: more.length ? more : undefined }];
  });
  return [
    ...shared,
    {
      id: "node",
      title: t("This computer"),
      description: t(
        "These apply only to this computer. Every other setting is shared by the cluster.",
      ),
      fields: localFields,
      more: [
        ...localMore,
        {
          key: "clusterWeight",
          label: t("Node weight"),
          kind: "number",
          min: 0,
          max: 100,
          step: 1,
          help: t(
            "This computer's share of each provider's connections and request limits, relative to the others. 2 gets twice the share of a computer at 1; 0 means 1.",
          ),
        },
      ],
    },
  ];
}

export const PLEX: FieldGroup[] = localized(() => [
  {
    id: "remote",
    title: t("Remote access"),
    description: t("Let Plex apps reach Ether from outside your network."),
    fields: [
      {
        key: "remoteAccess",
        label: t("Allow remote access"),
        kind: "bool",
        help: t("Publishes your public address to plex.tv."),
      },
    ],
    more: [
      {
        key: "useUpnp",
        label: t("Map the port automatically (UPnP)"),
        kind: "bool",
        help: t("Asks your router to forward the port."),
      },
    ],
  },
  {
    id: "secure",
    title: t("Secure connections"),
    description: t("How Plex apps encrypt the connection to this server."),
    fields: [
      {
        key: "secureConnections",
        label: t("Secure connections"),
        kind: "select",
        options: [
          { value: "required", label: t("Required") },
          { value: "preferred", label: t("Preferred") },
          { value: "disabled", label: t("Disabled") },
        ],
      },
    ],
  },
  {
    id: "compatibility",
    title: t("Compatibility"),
    description: t("Leave this alone unless a Plex app refuses to connect."),
    fields: [],
    more: [
      {
        key: "trackLatestVersion",
        label: t("Report the latest public PMS version"),
        kind: "bool",
        help: t(
          "Off reports the version Ether is verified against. Plex enables features by server version.",
        ),
      },
      {
        key: "latestCompatibilityVersion",
        label: t("Latest public PMS version"),
        kind: "readonly",
      },
      {
        key: "compatibilityVersion",
        label: t("Compatibility version override"),
        kind: "text",
        help: t(
          "Leave empty to use the verified version, or the latest public version when tracking is on.",
        ),
      },
    ],
  },
]);

/** App addresses, certificates and playback networks (Apps › Overview › Away from home). */
export const AWAY: FieldGroup[] = localized(() => [
  {
    id: "address",
    title: t("Away from home"),
    description: t("How apps outside your home reach this server."),
    fields: [],
    more: [
      {
        key: "publicHost",
        label: t("Public host name"),
        kind: "text",
        help: t(
          "Optional. Enter a name like plex.example.com, or the full https:// address of your reverse proxy. Leave empty to detect your public address.",
        ),
      },
      {
        key: "publicPort",
        label: t("Public port"),
        kind: "number",
        min: 0,
        max: 65535,
        step: 1,
        help: t("The port forwarded on your router. 0 uses the server port."),
      },
      {
        key: "customUrls",
        label: t("Custom server URLs"),
        kind: "list",
        placeholder: "https://ether.example.com:443",
        help: t("Extra addresses apps should try, comma-separated."),
      },
    ],
  },
  {
    id: "proxy",
    fields: [
      {
        key: "homeNetworks",
        label: t("Home networks"),
        kind: "list",
        placeholder: "203.0.113.10, 2001:db8:1::/56, home.example.com",
        help: t(
          "Enter your home’s public IP address, exact subnet, or dynamic DNS name. After an address change, playback may count as away until DNS updates.",
        ),
      },
    ],
    more: [
      {
        key: "trustedProxyCIDRs",
        label: t("Trusted reverse proxies"),
        kind: "list",
        placeholder: "192.168.1.5, 10.0.0.0/8",
        help: t(
          "IP addresses, CIDR ranges or host names of reverse proxies on other machines (such as Caddy or Nginx) whose forwarded client IP headers Ether should trust. A Docker container name such as nginx-proxy-manager also works and keeps working when the container gets a new address. Proxies on this computer are already trusted.",
        ),
      },
    ],
  },
  {
    id: "certificate",
    fields: [],
    more: [
      {
        key: "certFile",
        label: t("Certificate file"),
        kind: "text",
        wide: true,
        help: t("Leave empty to use the plex.direct certificate Ether manages."),
      },
      {
        key: "keyFile",
        label: t("Key file"),
        kind: "text",
        wide: true,
        help: t("The private key that matches the certificate file."),
      },
    ],
  },
]);

export const CATALOG: FieldGroup[] = localized(() => [
  {
    title: t("Names and dates"),
    description: t(
      "Language and region choose title names, descriptions, release dates and which titles count as available.",
    ),
    fields: [
      {
        key: "language",
        label: t("Language"),
        kind: "text",
        help: t("Metadata language, e.g. en-US or fr-FR."),
      },
      {
        key: "region",
        label: t("Region"),
        kind: "text",
        help: t("Two-letter region for release dates and streaming availability."),
      },
      { key: "refreshInterval", label: t("Refresh every"), kind: "duration" },
    ],
  },
  {
    id: "browsable",
    title: t("What's browsable"),
    description: t("Hide obscure titles from libraries. They stay searchable."),
    fields: [
      { key: "includeAdult", label: t("Include adult titles"), kind: "bool" },
      {
        key: "hideFranchiseCollections",
        label: t("Hide automatic franchise collections"),
        kind: "bool",
        help: t("Hide automatic franchise groups, such as Zootopia."),
      },
    ],
    more: [
      { key: "minPopularity", label: t("Minimum popularity"), kind: "number", min: 0, step: 1 },
      { key: "minVotes", label: t("Minimum votes"), kind: "number", min: 0, step: 10 },
    ],
  },
]);

export const DEVICE_PLAYBACK: FieldGroup[] = localized(() => [
  {
    title: t("Automatic playback"),
    fields: [
      {
        key: "preferDirectVersions",
        defaultValue: "prefer",
        label: t("Prefer versions this device can play directly"),
        kind: "select",
        help: t(
          "Auto favors releases whose video fits the device's codec, HDR, resolution, and container support. Quality rules and app bandwidth presets can still require video conversion. Strongly prefer gives device fit more weight; Only when possible excludes device-incompatible releases when a compatible one exists. When video encoding is unavailable, Auto always requires a version that can copy video.",
        ),
        options: [
          { value: "off", label: t("Off") },
          { value: "prefer", label: t("Prefer") },
          { value: "strong", label: t("Strongly prefer") },
          { value: "only", label: t("Only when possible") },
        ],
      },
    ],
  },
]);

/** How many same-quality copies apps list after Auto. Edited on Releases › Profiles. */
export const PLAY_VERSIONS: FieldGroup[] = localized(() => [
  {
    id: "versions",
    title: t("Version menu"),
    description: t("Extra copies of the same picture, after Auto."),
    fields: [
      {
        key: "sameQualityAlternatives",
        label: t("Same-quality versions to offer"),
        kind: "number",
        min: 0,
        max: 3,
        step: 1,
        help: t("Listed after Auto in the app's version menu."),
      },
      {
        key: "alternativesPerResolution",
        label: t("Offer alternatives at every resolution"),
        kind: "bool",
        help: t(
          "Apply the alternatives count to each available resolution, up to seven versions total. Auto stays first; profile and device limits still apply.",
        ),
      },
      {
        key: "languageVersions",
        label: t("Offer a version in each audio language"),
        kind: "bool",
        help: t(
          "After Auto, the version menu adds the best copy it can find in each of the viewer's other audio languages, up to three. Auto does not change.",
        ),
      },
      {
        key: "offerHigherVersions",
        label: t("Offer higher versions"),
        kind: "bool",
        help: createElement(QualityHelp, {
          summary: t("Offer resolutions above the profile limit."),
          detail: t("Off keeps the ceiling you set. HDR and file-size limits still apply."),
        }),
      },
    ],
  },
]);

/** Engine search memory. Edited on Releases › Searching. */
export const RELEASE_SEARCH: FieldGroup[] = localized(() => [
  {
    title: t("How Ether searches"),
    description: t("The defaults are enough for a household."),
    fields: [
      {
        key: "maxCandidates",
        label: t("Releases to keep ready"),
        kind: "number",
        min: 0,
        step: 1,
        help: t("Fallback releases kept for instant failover."),
      },
      {
        key: "healthSamples",
        label: t("Health check samples"),
        kind: "number",
        min: 0,
        step: 1,
        help: t("Articles checked before a release is trusted."),
      },
      { key: "searchCacheTtl", label: t("Remember searches for"), kind: "duration" },
      { key: "unavailableCooloff", label: t("Retry unavailable titles after"), kind: "duration" },
    ],
  },
]);

/** Name and group blocks. Edited on Releases → Blocklist, above the blocked-release list. */
export const RELEASE_BLOCKS: FieldGroup[] = localized(() => [
  {
    title: t("Words and groups"),
    description: t(
      "Blocked terms match whole tokens. sub matches SUB, not Subtitles or SUBPACK. Subtitle language tags alone do not prove burned-in subtitles.",
    ),
    fields: [
      {
        key: "hardSubtitles",
        label: t("Burned-in subtitles"),
        kind: "select",
        help: t(
          "Video checks run after playback starts. A newly discovered verdict applies to later selections.",
        ),
        options: [
          { value: "", label: t("Prefer clean releases") },
          { value: "exclude", label: t("Exclude known hardsubs") },
          { value: "allow", label: t("Allow") },
        ],
      },
      {
        key: "blockedGroups",
        label: t("Blocked release groups"),
        kind: "list",
        placeholder: "GROUP1, GROUP2",
      },
      {
        key: "blockedTerms",
        label: t("Blocked terms"),
        kind: "list",
        placeholder: "hardcoded, korsub",
      },
    ],
  },
]);

export const TRANSCODE: FieldGroup[] = localized(() => {
  const SEEK_PREVIEWS = {
    key: "seekPreviews",
    label: t("Seek previews"),
    kind: "bool" as const,
    help: t("Show thumbnails when scrubbing."),
  };

  const VIDEO_TRANSCODING = {
    key: "videoTranscoding",
    label: t("Video transcoding"),
    kind: "select" as const,
    defaultValue: "on",
    help: t(
      "Turn off to never re-encode video for movies and shows. Direct play, remuxing, and audio or subtitle conversion still work. Live TV is unaffected.",
    ),
    options: [
      { value: "on", label: t("On") },
      { value: "off", label: t("Off") },
    ],
  };

  const HW_ACCEL = {
    key: "hwAccel",
    label: t("Hardware acceleration"),
    kind: "select" as const,
    help: t(
      "Automatic uses this computer's graphics chip when an app can't play the file as-is. Choose Off only if converted video looks wrong.",
    ),
    options: [
      { value: "auto", label: t("Automatic") },
      { value: "none", label: t("Off (software)") },
      { value: "videotoolbox", label: "VideoToolbox (Apple)" },
      { value: "nvenc", label: "NVENC (NVIDIA)" },
      { value: "qsv", label: "Quick Sync (Intel)" },
      { value: "vaapi", label: "VA-API (Linux)" },
    ],
  };

  const RTX_MODE = {
    key: "mode",
    label: "RTX Video Super Resolution",
    kind: "select" as const,
    options: [
      { value: "off", label: t("Off") },
      { value: "auto", label: t("Automatic · local streams") },
      { value: "on", label: t("On · eligible streams") },
    ],
    help: t(
      "Cleans up a soft picture before it is sent. The viewer's resolution and bitrate limits still apply. Unsupported videos play normally.",
    ),
  };

  const RTX_DETAILS = [
    {
      key: "sourceMaxHeight",
      label: t("Enhance sources up to"),
      kind: "number" as const,
      min: 144,
      max: 2160,
      step: 1,
      unit: "p",
      help: t("Videos taller than this play normally, without enhancement."),
    },
    {
      key: "targetMaxHeight",
      label: t("Enhanced resolution limit"),
      kind: "number" as const,
      min: 144,
      max: 2160,
      step: 1,
      unit: "p",
      help: t("The tallest picture enhancement is allowed to produce."),
    },
    {
      key: "quality",
      label: t("Enhancement quality"),
      kind: "select" as const,
      numeric: true,
      options: [
        { value: "1", label: t("Low") },
        { value: "2", label: t("Medium") },
        { value: "3", label: t("High") },
        { value: "4", label: t("Ultra") },
        { value: "21", label: t("Streaming medium") },
        { value: "23", label: t("Streaming ultra") },
      ],
      help: t(
        "Higher quality uses more of the graphics card. Streaming choices need a recent NVIDIA card. Medium is a good start.",
      ),
    },
    {
      key: "maxConcurrent",
      label: t("Simultaneous enhancements"),
      kind: "number" as const,
      min: 1,
      max: 8,
      step: 1,
      help: t("Additional streams play normally once this many are already being enhanced."),
    },
    {
      key: "executablePath",
      label: t("NVEnc executable path"),
      kind: "text" as const,
      help: t("Leave empty and Ether sets this up itself. A path you fill in is never replaced."),
    },
  ];

  return [
    {
      id: "convert",
      title: t("Converting for the app"),
      description: t(
        "Ether plays the file directly when the app can. It converts the video on this computer only when it has to.",
      ),
      fields: [SEEK_PREVIEWS, VIDEO_TRANSCODING, HW_ACCEL],
      more: [
        {
          key: "vaapiDevice",
          label: t("VA-API device"),
          kind: "text",
          help: t(
            "Linux graphics device, for example /dev/dri/renderD128. Leave empty unless converted video fails to start.",
          ),
        },
        {
          key: "maxTranscodes",
          label: t("Simultaneous transcodes"),
          kind: "number",
          min: 0,
          step: 1,
          help: t(
            "How many videos can be converted at once. Leave the default unless several people watch together and the computer struggles.",
          ),
        },
        {
          key: "pauseReleaseMinutes",
          label: t("Release paused transcodes after"),
          kind: "number",
          min: 0,
          max: 1440,
          step: 1,
          unit: "min",
          help: t(
            "Minutes before a paused video stream frees its encoder. The player can resume from the same place when an encoder is available. 0 uses 15 minutes.",
          ),
        },
        {
          key: "throttleSeconds",
          label: t("Throttle buffer (seconds)"),
          kind: "number",
          min: 0,
          max: 600,
          step: 1,
          help: t(
            "How far ahead of the viewer Ether prepares video before it pauses the work, in every app (16–600 seconds; Live TV is unaffected). 0 uses the built-in distance: 16 seconds when converting, two minutes otherwise. A larger number survives short network drops but uses more processor, disk and download quota for video that may never be watched.",
          ),
        },
        {
          key: "remoteUploadBudgetKbps",
          label: t("Internet upload speed"),
          kind: "number",
          min: 0,
          step: 1000,
          unit: "kbps",
          help: t(
            "Total upload speed available to remote streams. Leave at 0 to disable the shared upload budget.",
          ),
        },
      ],
    },
    {
      id: "enhance",
      title: t("Sharper picture"),
      description: t(
        "On a supported NVIDIA graphics card, Ether can clean up a soft video before sending it. This uses extra graphics power, and Ether installs what it needs on a supported Windows computer.",
      ),
      fields: [
        {
          key: "rtxVideo",
          label: "RTX Video Super Resolution",
          kind: "group",
          fields: [RTX_MODE],
        },
      ],
      more: [
        {
          key: "rtxVideo",
          label: "RTX Video Super Resolution",
          kind: "group",
          fields: RTX_DETAILS,
        },
      ],
    },
    {
      id: "programs",
      title: t("Converter programs"),
      description: t(
        "Ether includes the programs it needs. Change a path only if you installed your own copy.",
      ),
      fields: [],
      more: [
        {
          key: "ffmpegPath",
          label: t("ffmpeg path"),
          kind: "text",
          wide: true,
          help: t("Leave empty to use the bundled ffmpeg."),
        },
        {
          key: "ffprobePath",
          label: t("ffprobe path"),
          kind: "text",
          wide: true,
          help: t("Leave empty to use the program Ether includes."),
        },
        {
          key: "tempDir",
          label: t("Temporary folder"),
          kind: "text",
          wide: true,
          help: t(
            "Where converted video is written while it plays. Empty uses the normal temporary folder.",
          ),
        },
      ],
    },
  ];
});

export const TRAKT: FieldGroup[] = localized(() => [
  {
    title: "Trakt",
    description: t("Sync watch history and lists with Trakt."),
    fields: [
      { key: "clientId", label: t("Client ID"), kind: "text", wide: true },
      {
        key: "clientSecret",
        label: t("Client secret"),
        kind: "secret",
        help: t("Optional. Trakt apps created since October 2026 don't have one; leave it empty."),
      },
    ],
  },
]);

export const OPENSUBTITLES: FieldGroup[] = localized(() => [
  {
    title: "OpenSubtitles",
    description: t("Fetch subtitles when a release doesn't include them."),
    fields: [
      { key: "apiKey", label: t("API key"), kind: "secret" },
      { key: "username", label: t("Username"), kind: "text" },
      { key: "password", label: t("Password"), kind: "secret" },
      {
        key: "automaticPreferred",
        label: t("Download a subtitle automatically when playback starts"),
        kind: "bool",
        help: t(
          "When the viewer's settings call for subtitles, Ether looks for each missing preferred language after playback starts. OpenSubtitles downloads count toward the daily quota.",
        ),
      },
    ],
  },
]);

export const SUBDL: FieldGroup[] = localized(() => [
  {
    title: "SubDL",
    description: t("Fetch subtitles from SubDL when a release doesn't include them."),
    fields: [{ key: "apiKey", label: t("API key"), kind: "secret" }],
  },
]);

export const SUBSOURCE: FieldGroup[] = localized(() => [
  {
    title: "SubSource",
    description: t("Fetch subtitles from SubSource when a release doesn't include them."),
    fields: [{ key: "apiKey", label: t("API key"), kind: "secret" }],
  },
]);

export const REMUXDB: FieldGroup[] = localized(() => [
  {
    title: "RemuxDB",
    description: t(
      "Fills in real video, audio and subtitle tracks before Play, sending only the IMDb ID (with season and episode) and a random ID per start.",
    ),
    fields: [],
  },
  {
    id: "remuxdb-advanced",
    title: t("Advanced"),
    advanced: true,
    fields: [
      {
        key: "baseUrl",
        label: t("Base URL"),
        kind: "url",
        wide: true,
        placeholder: "https://remuxdb.1632022.xyz",
        help: t("Leave empty to use the public RemuxDB service."),
      },
    ],
  },
]);

export const MAINTENANCE_WINDOW: FieldGroup[] = localized(() => [
  {
    title: t("Maintenance window"),
    description: t(
      "Ether schedules routine upkeep and automatic updates during these hours. Times use the server’s local clock.",
    ),
    fields: [
      {
        key: "maintenanceStart",
        label: t("Maintenance window starts"),
        kind: "text",
        placeholder: "03:00",
        help: t("24-hour local time."),
      },
      {
        key: "maintenanceEnd",
        label: t("Maintenance window ends"),
        kind: "text",
        placeholder: "06:00",
        help: t("May wrap past midnight."),
      },
    ],
  },
]);

export const UPDATES: FieldGroup[] = localized(() => [
  {
    title: t("Release channel"),
    fields: [
      {
        key: "enabled",
        label: t("Check for updates"),
        kind: "bool",
        help: t("Checks the signed release feed every few hours."),
      },
      {
        key: "channel",
        label: t("Channel"),
        kind: "select",
        options: [
          { value: "stable", label: t("Stable") },
          { value: "beta", label: t("Beta") },
        ],
      },
      {
        key: "autoUpdate",
        label: t("Install updates automatically"),
        kind: "bool",
        help: t("Installs during the maintenance window, once nobody is watching."),
      },
    ],
    more: [
      {
        key: "feedUrl",
        label: t("Update feed"),
        kind: "text",
        wide: true,
        help: t("Leave empty for the official feed."),
      },
      {
        key: "maxDrain",
        label: t("Wait for playback to finish"),
        kind: "duration",
        help: t(
          "How long a clustered node waits for current playback to end before installing. Leave empty to wait 30 minutes. A server on its own waits until nobody is watching.",
        ),
      },
    ],
  },
]);

export const SPIKE: FieldGroup[] = localized(() => [
  {
    title: t("Test playback with a local file"),
    description: t("Play a local file in Plex to see if the problem is the app or the stream."),
    fields: [
      { key: "enabled", label: t("Serve test files"), kind: "bool" },
      {
        key: "localFiles",
        label: t("Test files"),
        kind: "list",
        placeholder: "/path/to/movie.mkv",
        help: t("Full paths to video files on this computer."),
      },
    ],
  },
]);

export const QUALITY_SOURCES = [
  "remux",
  "bluray",
  "webdl",
  "webrip",
  "hdtv",
  "dvd",
  "screener",
  "cam",
];
export const QUALITY_CODECS = ["av1", "hevc", "h264", "vp9", "mpeg2"];
export const QUALITY_AUDIO = ["truehd", "dtshd", "eac3", "ac3", "dts", "aac", "flac", "opus"];

export const MARKERS: FieldGroup[] = localized(() => [
  {
    title: "TheIntroDB",
    fields: [{ key: "apiKey", label: t("Optional TheIntroDB key"), kind: "secret" }],
  },
]);

/** Debrid section settings, edited in place under the provider list (Sources › Debrid). */
export const DEBRID: FieldGroup[] = localized(() => [
  {
    title: t("Torrent handling"),
    fields: [
      {
        key: "cachedOnly",
        label: t("Cached torrents only"),
        kind: "bool",
        help: t(
          "Only use torrents your debrid service already holds. Nothing is downloaded and playback never waits. Turn off to have Ether send the best uncached release of a title to your first debrid service when someone presses Play; it plays once the download finishes (the app says so meanwhile).",
        ),
      },
      {
        key: "removeUncached",
        label: t("Remove uncached torrents"),
        kind: "bool",
        help: t(
          "Remove torrents Ether added that turned out not to be cached. Cached torrents stay on your account so the next play starts instantly and they are reused instead of re-added.",
        ),
      },
    ],
  },
  {
    title: t("Advanced"),
    description: t("Leave at 0 for the built-in behaviour."),
    fields: [
      {
        key: "chunkBytes",
        label: t("Largest range request"),
        kind: "bytes",
        unit: "MiB",
        help: t(
          "Requests start at 512 KiB for a fast first byte and grow up to this size. 0 = 8 MiB; at most 64 MiB.",
        ),
      },
      {
        key: "readAheadChunks",
        label: t("Fixed read-ahead"),
        kind: "number",
        min: -1,
        max: 32,
        step: 1,
        unit: t("chunks"),
        help: t(
          "0 adapts read-ahead to the measured download speed. Set up to 32 chunks to fix the window; -1 turns read-ahead off.",
        ),
      },
      {
        key: "maxConnections",
        label: t("Connections per file"),
        kind: "number",
        min: 0,
        max: 16,
        step: 1,
        help: t("Concurrent range requests per open file. 0 = 4; at most 16."),
      },
      {
        key: "realDebridAddSpacingSeconds",
        label: t("Real-Debrid add spacing"),
        kind: "number",
        min: 0,
        max: 300,
        step: 1,
        unit: t("seconds"),
        help: t(
          "Minimum time between adds on each Real-Debrid account. Reads are unaffected. 0 = 20 seconds; at most 300 seconds.",
        ),
      },
    ],
  },
]);

/** Plex offline downloads (Apps › Plex › Downloads). */
export const DOWNLOADS: FieldGroup[] = localized(() => [
  {
    title: t("Downloads"),
    description: t(
      "Lets Plex apps save titles for offline viewing. Ether remuxes each one on demand.",
    ),
    fields: [
      { key: "enabled", label: t("Allow downloads"), kind: "bool" },
      {
        key: "allowFriends",
        label: t("Friends can download"),
        kind: "bool",
        help: t("Off lets only you download. A viewer's access policy can still allow or deny it."),
      },
      {
        key: "limitUnit",
        label: t("Download limit counts"),
        kind: "select",
        options: [
          { value: "", label: t("No limit") },
          { value: "titles", label: t("Titles") },
          { value: "gb", label: t("GB") },
        ],
        help: t(
          "The default limit for every viewer except you. A viewer's own limit, set on their Limits page, replaces it.",
        ),
      },
      {
        key: "limitAmount",
        label: t("Download limit amount"),
        kind: "number",
        min: 0,
        max: 100000,
        step: 1,
        help: t("How many titles or GB. 0 is no limit."),
      },
      {
        key: "limitPeriod",
        label: t("Download limit period"),
        kind: "select",
        defaultValue: "day",
        options: [
          { value: "day", label: t("Per day") },
          { value: "month", label: t("Per month") },
        ],
      },
      {
        key: "noTranscode",
        label: t("No converting for downloads"),
        kind: "bool",
        help: t(
          "Downloads use only a version that needs no video conversion at the chosen quality, for every viewer. A viewer's own switch can also turn this on.",
        ),
      },
    ],
    more: [
      {
        key: "maxHeight",
        label: t("Highest resolution"),
        kind: "number",
        min: 0,
        step: 1,
        unit: "p",
        help: t("Downloads are capped at this resolution. 0 uses 1080p."),
      },
      {
        key: "maxConcurrent",
        label: t("Downloads at once"),
        kind: "number",
        min: 0,
        step: 1,
        help: t("Across the whole server. 0 uses 2."),
      },
      {
        key: "maxConcurrentPerUser",
        label: t("Downloads at once per viewer"),
        kind: "number",
        min: 0,
        step: 1,
        help: t("0 uses 1."),
      },
      {
        key: "diskBudgetBytes",
        label: t("Temporary disk space"),
        kind: "bytes",
        unit: "GiB",
        help: t(
          "Maximum space for prepared downloads. Set to 0 to use the default limit of 20 GiB.",
        ),
      },
      {
        key: "expiry",
        label: t("Keep prepared files for"),
        kind: "duration",
        help: t("A finished download is deleted after this long if the app hasn't fetched it."),
      },
    ],
  },
]);

/** After-the-credits picks (personalize.*), edited on Playback › Extras. */
export const UP_NEXT: FieldGroup[] = localized(() => [
  {
    id: "upNext",
    title: t("Up next"),
    fields: [
      {
        key: "postPlay",
        label: t("Personal “up next” picks"),
        kind: "bool",
        help: t("After a movie or finale, suggest what this viewer is most likely to watch next."),
      },
      {
        key: "postPlayPrebuffer",
        label: t("Pre-buffer the top pick"),
        kind: "bool",
        help: t("Warm the first suggestion in the last minutes so it starts instantly."),
      },
    ],
  },
]);

/** Per-viewer touches on Home and details (personalize.*), edited on Home › Tuning. */
export const PERSONAL_TOUCHES: FieldGroup[] = localized(() => [
  {
    id: "personalTouches",
    title: t("Personal touches"),
    fields: [
      {
        key: "microReasons",
        label: t("Match and finish time on details"),
        kind: "bool",
        help: t("Show “96% Match · Ends at 10:45 PM” on a title's detail page."),
      },
      {
        key: "sessionIntent",
        label: t("Adapt Home to tonight's browsing"),
        kind: "bool",
        help: t("Titles a viewer opened but didn't play steer the rows they see next."),
      },
    ],
    more: [
      {
        key: "clockFormat",
        label: t("Finish time format"),
        kind: "select",
        options: [
          { value: "", label: t("From the language") },
          { value: "12h", label: t("12-hour") },
          { value: "24h", label: t("24-hour") },
        ],
      },
    ],
  },
]);

/** Trailers before a title (Playback › Extras). */
export const EXTRAS: FieldGroup[] = localized(() => [
  {
    id: "trailers",
    title: t("Trailers"),
    description: t("Play a trailer before a movie or episode."),
    fields: [
      { key: "themeMusic", label: t("Theme music"), kind: "bool" },
      {
        key: "enabled",
        label: t("Trailers and Cinema Trailers"),
        kind: "bool",
        help: t("Offer trailers in apps."),
      },
    ],
    more: [
      {
        key: "resolverCommand",
        label: t("Resolver command"),
        kind: "text",
        wide: true,
        placeholder: "yt-dlp",
        help: t("Command that turns a trailer page into a stream."),
      },
      {
        key: "resolverArgs",
        label: t("Arguments"),
        kind: "list",
        placeholder: "-g, -f, b[ext=mp4]/b, --no-playlist, {url}",
        help: t(
          "Leave empty for the yt-dlp default. {url}, {site}, {key} and {id} are filled in; no shell is used.",
        ),
      },
      { key: "resolverTimeout", label: t("Give up after"), kind: "duration" },
      {
        key: "trailerCacheMaxBytes",
        label: t("Trailer cache limit"),
        kind: "bytes",
        unit: "MiB",
        help: t("Trailers are cached when opened. 0 uses 512 MiB."),
      },
      {
        key: "prewarmBytes",
        label: t("Pre-buffer the feature"),
        kind: "bytes",
        unit: "MiB",
        help: t("Buffered while the trailer plays, 32–64 MiB. 0 uses 48 MiB."),
      },
    ],
  },
]);

export const LIVE_LATENCY: FieldGroup[] = localized(() => [
  {
    id: "live-latency",
    title: t("Live TV"),
    fields: [
      {
        key: "latencyProfile",
        label: t("Live TV delay"),
        kind: "select",
        options: [
          { value: "auto", label: t("Automatic") },
          { value: "low", label: t("Prefer low delay") },
          { value: "stable", label: t("Prefer stability") },
        ],
        help: t(
          "Choose how close to live everyone watches. Less delay can mean more interruptions.",
        ),
      },
    ],
  },
]);
