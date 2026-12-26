import { t } from "../../i18n";
import type { Explain } from "./index";

/** Sources pages (stage B6). Pass 1: label, summary, tier and config only. */
export const entries: Record<string, Explain> = {
  cachedOnly: {
    get label() {
      return t("Cached torrents only");
    },
    get summary() {
      return t(
        "Only plays torrents your debrid service already holds, so nothing is downloaded and playback never waits.",
      );
    },
    tier: "essential",
    aliases: ["debrid", "instant", "real-debrid", "alldebrid", "torbox", "torrin", "no waiting"],
    config: "debrid.cachedOnly",
    get what() {
      return t(
        "Ether plays a torrent only when your debrid service can serve it right now. A torrent that is not cached is left on the account to download and that release is skipped for now. Turned off, pressing Play on a title with no cached release sends its best release to your first debrid service that takes it, and the player says it is downloading.",
      );
    },
    get impact() {
      return t(
        "On: playback never waits for a download, but a title with no cached release may show none to play. Off: one download per title starts on your debrid account and uses its active-download limit. Applies at once, without a restart.",
      );
    },
    get bestFor() {
      return t("Anyone who wants Play to either start or fail fast.");
    },
    get avoidWhen() {
      return t("You are happy to wait for a download of a rare title.");
    },
    get suggestion() {
      return t("Leave on. Turn it off for one title you want, press Play, and turn it back on.");
    },
    get default() {
      return t("On.");
    },
    related: ["removeUncached"],
  },
  removeUncached: {
    get label() {
      return t("Remove uncached torrents");
    },
    get summary() {
      return t(
        "Removes torrents Ether added that turned out not to be cached; cached ones stay for instant replays.",
      );
    },
    tier: "more",
    aliases: ["debrid cleanup", "delete torrents", "clean up", "real-debrid"],
    config: "debrid.removeUncached",
    get what() {
      return t(
        "Torrents Ether added to your debrid account that turn out not to be cached are removed again. Cached torrents stay on the account, so the next play of that title starts straight away.",
      );
    },
    get impact() {
      return t("Keeps your debrid account list clean; no extra bandwidth.");
    },
    get bestFor() {
      return t("Accounts you also use for other things.");
    },
    get avoidWhen() {
      return t(
        "You turned off Cached torrents only and want uncached downloads to finish: removal only applies with Cached torrents only on.",
      );
    },
    get suggestion() {
      return t("Leave on.");
    },
    get default() {
      return t("On.");
    },
    related: ["cachedOnly"],
  },
  chunkBytes: {
    get label() {
      return t("Largest range request");
    },
    get summary() {
      return t(
        "The biggest single request Ether makes to a debrid host, growing from a small first request.",
      );
    },
    tier: "expert",
    aliases: ["range size", "chunk size", "debrid speed", "buffering"],
    config: "debrid.chunkBytes",
    get what() {
      return t(
        "Sets the largest single range request Ether sends to a debrid host. Requests start small so the first byte arrives fast and grow towards this size. Left at 0, the limit is 8 MiB, and read-ahead or a seek's first request to a host with a measured slow start may use that host's adaptive size, up to 64 MiB.",
      );
    },
    get bestFor() {
      return t("Hosts that reject large range requests.");
    },
    get avoidWhen() {
      return t("Playback works; the automatic sizing already adapts to each host.");
    },
    get suggestion() {
      return t("Leave at 0.");
    },
    get default() {
      return t("0, meaning 8 MiB (adaptive up to 64 MiB for slow-starting hosts).");
    },
    related: ["readAheadChunks", "maxConnections"],
  },
  readAheadChunks: {
    get label() {
      return t("Fixed read-ahead");
    },
    get summary() {
      return t(
        "How many chunks Ether reads ahead of playback; 0 adapts to the measured speed and -1 turns it off.",
      );
    },
    tier: "expert",
    aliases: ["buffering", "prefetch", "buffer", "stutter", "debrid speed"],
    config: "debrid.readAheadChunks",
    get what() {
      return t(
        "Fixes how many chunks Ether reads ahead of playback from a debrid host. 0 adapts to the measured speed; a negative number turns read-ahead off.",
      );
    },
    get impact() {
      return t(
        "Higher values use more bandwidth and memory per stream; off means every read waits on the host.",
      );
    },
    get avoidWhen() {
      return t("Playback is smooth: the adaptive value follows measured throughput.");
    },
    get suggestion() {
      return t("Leave at 0.");
    },
    get default() {
      return t("0 (adapt to measured speed).");
    },
    related: ["chunkBytes", "maxConnections"],
  },
  maxConnections: {
    get label() {
      return t("Connections per file");
    },
    get summary() {
      return t("How many range requests Ether runs at once for one open debrid file.");
    },
    tier: "expert",
    aliases: ["parallel connections", "debrid speed", "buffering", "threads"],
    config: "debrid.maxConnections",
    get what() {
      return t(
        "Caps how many range requests Ether runs at the same time for one open debrid file.",
      );
    },
    get impact() {
      return t(
        "More requests can raise speed on a slow host but add load on the debrid service for every open file.",
      );
    },
    get suggestion() {
      return t("Leave at 0, which means 4.");
    },
    get default() {
      return t("0, meaning 4.");
    },
    related: ["chunkBytes", "readAheadChunks"],
  },
  realDebridAddSpacingSeconds: {
    get label() {
      return t("Real-Debrid add spacing");
    },
    get summary() {
      return t("The shortest time between adds on each Real-Debrid account.");
    },
    tier: "expert",
    aliases: ["rate limit", "real-debrid", "too many requests", "throttle"],
    config: "debrid.realDebridAddSpacingSeconds",
    get what() {
      return t(
        "Sets the shortest time between add requests on each Real-Debrid account. Reads such as playback are never delayed by it.",
      );
    },
    get impact() {
      return t(
        "A longer gap slows how fast several titles can be added to one account; a shorter one risks Real-Debrid refusing adds.",
      );
    },
    get suggestion() {
      return t("Leave at 0, which means 20 seconds (the most it accepts is 5 minutes).");
    },
    get default() {
      return t("0, meaning 20 seconds.");
    },
    related: ["realDebridSkipAddNames"],
  },
  realDebridSkipAddNames: {
    get label() {
      return t("Skip Real-Debrid adds for names containing");
    },
    get summary() {
      return t(
        "Releases whose name contains one of these are not added to Real-Debrid; Ether tries your next service instead.",
      );
    },
    tier: "more",
    aliases: ["real-debrid", "skip names", "blacklist torrents", "exclude"],
    config: "debrid.realDebridSkipAddNames",
    get what() {
      return t(
        "A release whose name contains one of these texts is not added to a Real-Debrid account, and Ether tries your next debrid service instead. Torrents already on the account are not affected. If an entry has an uppercase letter it must match exactly; otherwise matching ignores case.",
      );
    },
    get impact() {
      return t(
        "Nothing is checked when the list is empty. At most 32 entries of 64 characters each.",
      );
    },
    get bestFor() {
      return t("Names Real-Debrid is known to decline.");
    },
    get avoidWhen() {
      return t("You have no other debrid service: those releases then cannot be added at all.");
    },
    get default() {
      return t("Empty (nothing is skipped).");
    },
    related: ["realDebridAddSpacingSeconds"],
  },
  "release-health": {
    get label() {
      return t("Release health hub URL");
    },
    get summary() {
      return t("The hub Ether asks about, and reports to, how healthy a Usenet release is.");
    },
    tier: "expert",
    aliases: ["community health", "hub url", "broken nzb", "shared health"],
    config: "usenet.releaseHealth.hubUrl",
    get what() {
      return t(
        "Sets the base address of the hub that Ether looks releases up in and reports outcomes to. Only a hub you trust should be used: it receives one-way digests of releases and your enabled Usenet provider host names.",
      );
    },
    get impact() {
      return t(
        "The hub receives no titles, credentials, indexer addresses, NZB files or message IDs, but the digests can link attempts at the same release across servers.",
      );
    },
    get avoidWhen() {
      return t(
        "The field is read-only when your operator supplies it, and does nothing if both hub switches are off.",
      );
    },
    get default() {
      return t("Empty.");
    },
    related: ["release-health-lookup", "release-health-report"],
  },
  "release-health-lookup": {
    get label() {
      return t("Look up releases before playback");
    },
    get summary() {
      return t(
        "Asks the release health hub whether a release is known good or bad before Ether plays it.",
      );
    },
    tier: "essential",
    aliases: ["community", "bad nzb", "broken releases", "nzb health"],
    config: "usenet.releaseHealth.lookup",
    get what() {
      return t(
        "Before playing a Usenet release, Ether asks the hub whether it is known good or bad. A release the hub calls unplayable is skipped; one it calls dead is skipped only when the hub's answer is complete.",
      );
    },
    get impact() {
      return t(
        "Each lookup stage shares a 200 ms window across candidates and carries on if the hub is slow or fails, so playback is not held up. Sends digests of the release and your provider host names to the hub.",
      );
    },
    get bestFor() {
      return t("Avoiding releases that other servers found dead.");
    },
    get avoidWhen() {
      return t("You do not want to share any release information with a third party.");
    },
    get default() {
      return t("Off, unless your operator sets a different default.");
    },
    related: ["release-health", "release-health-report"],
  },
  "release-health-report": {
    get label() {
      return t("Report confirmed outcomes to the hub");
    },
    get summary() {
      return t("Tells the hub which releases played fine or turned out broken, so others benefit.");
    },
    tier: "more",
    aliases: ["share", "community", "broken nzb", "telemetry", "privacy"],
    config: "usenet.releaseHealth.report",
    get what() {
      return t(
        "Ether queues a report to the hub when it confirms a release played, is missing from all your providers, or is encrypted or has no playable file. Timeouts, sign-in failures, connection limits and busy servers are not reported.",
      );
    },
    get impact() {
      return t(
        "Runs in a background queue with a two-second request limit, so playback is not delayed. Sends digests, the outcome, the time and your provider host names.",
      );
    },
    get bestFor() {
      return t("Helping other servers that use the same hub.");
    },
    get avoidWhen() {
      return t("You do not want to share release information with a third party.");
    },
    get default() {
      return t("Off, unless your operator sets a different default.");
    },
    related: ["release-health", "release-health-lookup"],
  },
  "release-health-play-events": {
    get label() {
      return t("Publish release play outcomes to Flows");
    },
    get summary() {
      return t(
        "Publishes release play outcomes, including Usenet message IDs, as events a Flow can store or forward.",
      );
    },
    tier: "expert",
    aliases: ["flows", "automation", "webhook", "play outcomes"],
    config: "usenet.releaseHealth.playEvents",
    get what() {
      return t(
        "Makes each Usenet release play outcome available as a Flows trigger, with the release keys, the provider host, the outcome and the message IDs. A Flow can store or forward them, for example with an HTTP webhook action.",
      );
    },
    get impact() {
      return t("Works without a hub. The message IDs are included, which the hub never receives.");
    },
    get bestFor() {
      return t("Building your own release log or sharing outcomes with your own service.");
    },
    get avoidWhen() {
      return t("No Flow uses the trigger.");
    },
    get default() {
      return t("Off, unless your operator sets a different default.");
    },
    related: ["release-health-report"],
  },
  "release-blocklist-urls": {
    get label() {
      return t("Release blocklist URLs");
    },
    get summary() {
      return t(
        "Trusted list URLs, one per line, whose blocked releases Ether refreshes in the background.",
      );
    },
    tier: "essential",
    aliases: ["blacklist", "ban list", "subscribe", "bad releases", "shared blocklist"],
    config: "usenet.releaseHealth.blocklistUrls",
    get what() {
      return t(
        "Ether fetches each list at startup, when the addresses change, and every five minutes after. Releases on a list are not picked. A failed refresh keeps the last usable list; removing an address stops using it at once.",
      );
    },
    get impact() {
      return t(
        "Up to 8 addresses, one per line. Each fetch has a five-second limit and 8 MiB limit. Lists without scopes apply to every provider; a scoped row applies only if it covers all your enabled providers.",
      );
    },
    get bestFor() {
      return t("Skipping releases others found dead, without sharing anything.");
    },
    get avoidWhen() {
      return t("You do not trust the list owner: a bad list can hide good releases.");
    },
    get default() {
      return t("Empty.");
    },
    related: ["release-health-lookup"],
  },
  "usenet-server-load": {
    get label() {
      return t("Server load");
    },
    get summary() {
      return t(
        "Whether Ether tries your Usenet accounts in the order shown or spreads requests across them.",
      );
    },
    tier: "more",
    aliases: ["nntp", "provider connections", "too many connections", "nzb", "newsgroup"],
    config: "usenet.loadMode",
    get what() {
      return t(
        "In order tries your accounts by priority, and a lower one only takes requests when a higher one has no free connection. Balanced treats every non-backfill account as one group and sends each request to the least busy. Backfill accounts behave the same in both.",
      );
    },
    get impact() {
      return t(
        "Balanced spreads work across accounts, so the hand-over count on Sources stats stays near zero. In order keeps most traffic, and data use, on the first account.",
      );
    },
    get bestFor() {
      return t(
        "Balanced: several comparable unlimited accounts. In order: a second account you only want for overflow.",
      );
    },
    get avoidWhen() {
      return t("Balanced when one account is metered or limited.");
    },
    get suggestion() {
      return t(
        "Use Balanced only when you pay for several comparable unlimited accounts; otherwise leave on In order.",
      );
    },
    get default() {
      return t("In order.");
    },
    related: ["usenet-server-backfill", "usenet-server-backbone"],
  },
  "usenet-streaming-speed": {
    get label() {
      return t("Streaming speed");
    },
    get summary() {
      return t(
        "The streaming speed profile: how many articles Ether downloads at once for playback.",
      );
    },
    tier: "more",
    aliases: ["nntp", "nzb", "buffering", "usenet speed", "articles"],
    get what() {
      return t(
        "Picks how many articles Ether downloads at once for playback. Each article (about 700 KB) holds one provider connection and arrives at about 1 to 3 MB/s, so a stream's speed is roughly the number in flight times that. Changes apply at once; each value at 0 keeps its default.",
      );
    },
    get impact() {
      return t(
        "Higher values use more connections and bandwidth per viewer. Raising them past your accounts' connections gains nothing.",
      );
    },
    get bestFor() {
      return t("Raise when starts or seeks are slow while the line is mostly idle.");
    },
    get avoidWhen() {
      return t(
        "Lower when accounts have few connections, a provider reports too many connections, or a downloader shares the line.",
      );
    },
    get suggestion() {
      return t(
        "Standard suits lines up to about 300 Mbit/s and 20 to 50 connections. Fast connection (32 read-ahead, 32 per read, 16 buffer fill, 50% background share) suits a gigabit line with 100 or more connections that nothing else uses.",
      );
    },
    get default() {
      return t("Standard.");
    },
    related: [
      "usenet-speed-profile",
      "usenet-read-ahead-per-stream",
      "usenet-articles-per-read",
      "usenet-buffer-fill",
      "usenet-background-share",
    ],
  },
  serveArticlePrefix: {
    get label() {
      return t("Send article starts early");
    },
    get summary() {
      return t(
        "After a seek, sends the start of the article the player waits for before the article is checked.",
      );
    },
    tier: "expert",
    aliases: ["nntp", "nzb", "first bytes", "fast start", "usenet"],
    config: "usenet.serveArticlePrefix",
    get what() {
      return t(
        "After a seek, Ether sends the decoded start of the article the player is waiting on while the rest arrives, before the article's checksum is checked. The rest of the answer and anything stored in the cache still wait for the check, and if the checked article differs from what was sent, the response is ended.",
      );
    },
    get impact() {
      return t(
        "Can shorten the first byte after a seek; a bad article can cut the response off mid-way.",
      );
    },
    get avoidWhen() {
      return t("Playback is already quick to seek.");
    },
    get default() {
      return t("Off.");
    },
  },
  stagedHealth: {
    get label() {
      return t("Start playback before the Usenet check finishes");
    },
    get summary() {
      return t(
        "Lets Play start once the opening of a release is confirmed, while the rest of its health check finishes in the background.",
      );
    },
    tier: "expert",
    aliases: ["nntp", "nzb", "health check", "fast start", "staged", "usenet"],
    config: "usenet.stagedHealth",
    get what() {
      return t(
        "Before Play, Ether checks the opening articles, the last article and a share of a spread sample of the release. The rest of the sample is checked in the background, and a release whose background check finds a missing article is marked damaged like a failed check. When the earlier pass has expired, a smaller quick re-check gates Play instead. A file is played directly only after the background verdict; a session Ether transcodes may switch to another release part-way.",
      );
    },
    get impact() {
      return t(
        "Shortens the wait before playback starts; a release with a missing article further in can start and then be replaced mid-play.",
      );
    },
    get bestFor() {
      return t("Slow Usenet checks on large releases.");
    },
    get avoidWhen() {
      return t("You would rather wait for the full check than risk a switch during playback.");
    },
    get default() {
      return t("Off.");
    },
  },
  "usenet-repair": {
    get label() {
      return t("Repair missing pieces");
    },
    get summary() {
      return t(
        "Whether Ether fetches a little extra during playback to fill gaps in a Usenet video.",
      );
    },
    tier: "more",
    aliases: ["par2", "nzb", "missing articles", "corrupt", "incomplete download"],
    config: "usenet.repair.enabled",
    get what() {
      return t(
        "Turns on PAR2 repair for Usenet video: when a piece is missing or corrupt, Ether fetches extra recovery data in the background and rebuilds it while playback carries on. Provider backfill runs first, and nothing reaches the cache until the rebuilt data checks out.",
      );
    },
    get impact() {
      return t(
        "Uses extra download (up to the budget per attempt) and some CPU only when damage is found. With repair on, a stream's start reads ahead up to 32 MiB.",
      );
    },
    get bestFor() {
      return t("Releases with occasional missing pieces on every provider.");
    },
    get avoidWhen() {
      return t("Your accounts have little data allowance.");
    },
    get default() {
      return t("Off.");
    },
    related: ["usenet-repair-enable", "usenet-repair-budget", "usenet-repair-remember"],
  },
  "addon-streams-open-links": {
    get label() {
      return t("Let availability checks open add-on streams");
    },
    get summary() {
      return t("Lets the file check behind a detail page open an on-demand add-on link.");
    },
    tier: "expert",
    aliases: ["stremio", "addon", "aiostreams", "torrentio", "on demand"],
    config: "resolver.openOnDemandAddonStreams",
    get what() {
      return t(
        "Lets the file check behind a detail page open an on-demand add-on link. Opening such a link can make the add-on fetch, import or download the release. It applies only to that check: warm-ups, prefetch, discovery and idle background work keep refusing.",
      );
    },
    get impact() {
      return t(
        "Off, an undecided check never hides Play. On, the check can trigger downloads on the add-on's side.",
      );
    },
    get avoidWhen() {
      return t("Your add-on bills or limits per download.");
    },
    get default() {
      return t("Off.");
    },
  },
  definitionsUrl: {
    get label() {
      return t("Definitions source");
    },
    get summary() {
      return t("Where Ether downloads built-in site definitions from.");
    },
    tier: "expert",
    aliases: ["indexer definitions", "cardigann", "prowlarr", "jackett", "site definitions"],
    config: "indexerSites.definitionsUrl",
    get what() {
      return t(
        "Sets a folder of site definitions you trust and have the right to use: a GitHub folder, raw folder or contents API address, or a URL returning a plain list of definition files. Ether reads the list only when you add a site and downloads a definition when you pick it. Ether ships no definitions.",
      );
    },
    get impact() {
      return t(
        "Empty means definitions are added by upload only. Update definitions re-downloads those that came from this source.",
      );
    },
    get default() {
      return t("Empty (upload only).");
    },
    related: ["flareSolverrUrl"],
  },
  flareSolverrUrl: {
    get label() {
      return t("FlareSolverr");
    },
    get summary() {
      return t("The FlareSolverr address Ether uses for sites behind a browser challenge.");
    },
    tier: "expert",
    aliases: ["cloudflare", "captcha", "challenge", "indexer blocked", "anti bot"],
    config: "indexerSites.flareSolverrUrl",
    get what() {
      return t(
        "Gives Ether the address of your FlareSolverr service, for example http://localhost:8191. Ether asks it to solve a browser challenge only when a site presents one, then reuses the clearance.",
      );
    },
    get impact() {
      return t(
        "Needs FlareSolverr running on your side; nothing is sent to it unless a site presents a challenge.",
      );
    },
    get bestFor() {
      return t("Sites behind a Cloudflare challenge.");
    },
    get default() {
      return t("Empty.");
    },
    related: ["definitionsUrl"],
  },
  // Object fields and singleton drawer rows: no tier, always shown.
  "debrid-kind": {
    get label() {
      return t("Service");
    },
    get summary() {
      return t("Which debrid service this account belongs to.");
    },
    get what() {
      return t(
        "Chooses which debrid service the account belongs to. The list comes from the server, so it matches your build.",
      );
    },
  },
  "debrid-baseUrl": {
    get label() {
      return t("Service address");
    },
    get summary() {
      return t("The web address of this debrid service.");
    },
    get what() {
      return t(
        "Overrides the service address. Only services that run at an address you choose (Debridge) read it, and it is required for those; other services ignore it. Must be an http or https address.",
      );
    },
  },
  "debrid-apiKey": {
    get label() {
      return t("API key");
    },
    get summary() {
      return t("The API key from the debrid account's settings.");
    },
    get what() {
      return t(
        "The key Ether uses to sign in to the debrid service. An enabled account without a key is rejected.",
      );
    },
  },
  "debrid-source-id": {
    get label() {
      return t("Source ID");
    },
    get summary() {
      return t("The short name that identifies this debrid account.");
    },
    get what() {
      return t(
        "The stable name that identifies this account. It must be unique among debrid accounts.",
      );
    },
  },
  "debrid-priority": {
    get label() {
      return t("Priority");
    },
    get summary() {
      return t("Where this debrid account sits in the order; lower numbers are tried first.");
    },
    get what() {
      return t("Sets the order accounts are tried in; lower numbers go first.");
    },
    get default() {
      return t("Set when you add the account.");
    },
  },
  "debrid-capacity": {
    get label() {
      return t("Account capacity");
    },
    get summary() {
      return t("The download speed of this account in Mbps; 0 lets Ether measure it.");
    },
    get what() {
      return t(
        "Tells Ether the download speed of this account in Mbps. Ether otherwise estimates it from recent sustained playback reads; the estimate can break ties between similar releases.",
      );
    },
    get suggestion() {
      return t("Leave at 0 to measure automatically unless you know the exact speed.");
    },
    get default() {
      return t("0 (measure).");
    },
  },
  "debrid-name": {
    get label() {
      return t("Name");
    },
    get summary() {
      return t("The name shown for this debrid account.");
    },
    get what() {
      return t("The name shown for this account in the console.");
    },
  },
  "usenet-speed-profile": {
    get label() {
      return t("Profile");
    },
    get summary() {
      return t("Picks the standard or fast-connection streaming speed settings.");
    },
    get what() {
      return t(
        "Selects Standard or Fast connection values for the four streaming numbers. Editing any number yourself makes the profile show as Custom.",
      );
    },
    related: ["usenet-streaming-speed"],
  },
  "usenet-read-ahead-per-stream": {
    config: "usenet.readAheadParallel",
    get label() {
      return t("Read-ahead per stream");
    },
    get summary() {
      return t("How many articles are fetched at once just ahead of each viewer.");
    },
    get what() {
      return t(
        "The least number of articles each playing stream fetches at once just ahead of the viewer. Ether raises it by itself up to 64 when a high-bitrate title needs more, and shares connections fairly between streams.",
      );
    },
    get impact() {
      return t(
        "Read-ahead times the number of people watching should stay below your accounts' total connections.",
      );
    },
    get suggestion() {
      return t(
        "Leave at the default of 8 unless starts are slow on an idle line; allowed 1 to 64.",
      );
    },
    get default() {
      return t("8.");
    },
    related: ["usenet-buffer-fill", "usenet-streaming-speed"],
  },
  "usenet-articles-per-read": {
    config: "usenet.readParallel",
    get label() {
      return t("Articles per read");
    },
    get summary() {
      return t(
        "How many articles are fetched at once when a title starts or a viewer skips ahead.",
      );
    },
    get what() {
      return t(
        "How many articles one read waits on at once: the first bytes of a play, a seek into a part not downloaded yet, and probing a release.",
      );
    },
    get impact() {
      return t(
        "Higher values make starts and seeks faster on a fast line but use more connections for that moment.",
      );
    },
    get suggestion() {
      return t("Leave at the default of 16; allowed 1 to 64.");
    },
    get default() {
      return t("16.");
    },
    related: ["usenet-streaming-speed"],
  },
  "usenet-buffer-fill": {
    config: "usenet.prefetchParallel",
    get label() {
      return t("Buffer fill per stream");
    },
    get summary() {
      return t("How many articles fill the buffer and warm the next episode per stream.");
    },
    get what() {
      return t(
        "How many articles each stream fetches at once to fill the playback buffer and to warm the opening of the next episode. Filling the buffer uses at most half of the stream's current read-ahead, so raise both together.",
      );
    },
    get impact() {
      return t(
        "Once this or read-ahead is raised, the buffer fills continuously instead of in batches of up to 64 MB.",
      );
    },
    get suggestion() {
      return t("Leave at the default of 4; allowed 1 to 32.");
    },
    get default() {
      return t("4.");
    },
    related: ["usenet-read-ahead-per-stream", "usenet-background-share"],
  },
  "usenet-background-share": {
    config: "usenet.prefetchSharePercent",
    get label() {
      return t("Background share");
    },
    get summary() {
      return t("The share of each account's connections that buffering may hold.");
    },
    get what() {
      return t(
        "The share of each provider's connections that buffer filling and other background downloads may hold at once. Viewers' reads always go first.",
      );
    },
    get suggestion() {
      return t(
        "Raise to 50 to 90 percent when Ether is the only app using the accounts; keep 25 percent or lower when a downloader shares them. Allowed 5 to 90.",
      );
    },
    get default() {
      return t("25 percent.");
    },
    related: ["usenet-buffer-fill"],
  },
  "usenet-repair-enable": {
    get label() {
      return t("Enable repair");
    },
    get summary() {
      return t("Turns on filling gaps in a Usenet video during playback.");
    },
    config: "usenet.repair.enabled",
    get what() {
      return t("Turns repair on or off. Changes apply to repairs started afterwards.");
    },
    get default() {
      return t("Off.");
    },
    related: ["usenet-repair"],
  },
  "usenet-repair-budget": {
    get label() {
      return t("Extra download budget");
    },
    get summary() {
      return t("The most extra data Ether may download for one repair.");
    },
    config: "usenet.repair.maxDownloadBytes",
    get what() {
      return t(
        "Caps the extra data one repair attempt may download. A request already in flight can overshoot it, and when it is used up the repair stops.",
      );
    },
    get impact() {
      return t("Bounds the extra bandwidth and provider data a damaged release can cost.");
    },
    get default() {
      return t("512 MiB per attempt.");
    },
    related: ["usenet-repair-enable"],
  },
  "usenet-repair-remember": {
    get label() {
      return t("Remember downloaded data");
    },
    get summary() {
      return t(
        "Keeps repair information after damage is detected when it is worth the memory and CPU.",
      );
    },
    config: "usenet.repair.summaryRows",
    get what() {
      return t(
        "Keeps a bounded set of recovery information from slices that checked out, so later repairs need not read them again after the cache has dropped them. The default adaptive mode starts collecting only after damage and stops if it costs more than five percent of transfer time.",
      );
    },
    get impact() {
      return t(
        "Uses memory and CPU, within the 128 MiB of repair state allowed across the engine.",
      );
    },
    related: ["usenet-repair-enable"],
  },
  "usenet-server-name": {
    get label() {
      return t("Name");
    },
    get summary() {
      return t("The name shown for this Usenet account.");
    },
    get what() {
      return t("The name shown for this Usenet account.");
    },
  },
  "usenet-server-host": {
    get label() {
      return t("Host");
    },
    get summary() {
      return t("The news server's address.");
    },
    get what() {
      return t("The news server address Ether connects to.");
    },
  },
  "usenet-server-port": {
    get label() {
      return t("Port");
    },
    get summary() {
      return t("The news server's port.");
    },
    get what() {
      return t("The port Ether connects to on the news server.");
    },
  },
  "usenet-server-tls": {
    get label() {
      return t("SSL / TLS");
    },
    get summary() {
      return t("Whether Ether connects to this news server over an encrypted connection.");
    },
    get what() {
      return t(
        "Encrypts the connection to the news server. Providers publish a separate port for encrypted connections, so change the port with it.",
      );
    },
  },
  "usenet-server-username": {
    get label() {
      return t("Username");
    },
    get summary() {
      return t("The login for this news server.");
    },
    get what() {
      return t("The login Ether uses on this news server.");
    },
  },
  "usenet-server-password": {
    get label() {
      return t("Password");
    },
    get summary() {
      return t("The password for this news server.");
    },
    get what() {
      return t("The password Ether uses on this news server.");
    },
  },
  "usenet-server-connections": {
    get label() {
      return t("Connections");
    },
    get summary() {
      return t("How many connections this account allows at once.");
    },
    get what() {
      return t(
        "How many connections this account allows at once; Ether never opens more. If the server refuses connections at its limit, Ether learns the limit and stays just below it.",
      );
    },
    get impact() {
      return t("All viewers and background work share these connections.");
    },
    get suggestion() {
      return t("Set it to the number your plan allows.");
    },
    related: ["usenet-server-warm-connections", "usenet-background-share"],
  },
  "usenet-server-backfill": {
    get label() {
      return t("Backfill only");
    },
    get summary() {
      return t(
        "Keeps this account in reserve for missing articles or when the other accounts are too slow.",
      );
    },
    get what() {
      return t(
        "Keeps this account in reserve for missing articles or when the other accounts are too slow.",
      );
    },
    get avoidWhen() {
      return t("The account is your only one.");
    },
    related: ["usenet-server-load"],
  },
  "usenet-server-id": {
    get label() {
      return t("Source ID");
    },
    get summary() {
      return t("The short name that identifies this Usenet account.");
    },
    get what() {
      return t("The stable name that identifies this account.");
    },
  },
  "usenet-server-warm-connections": {
    get label() {
      return t("Warm connections");
    },
    get summary() {
      return t("How many connections Ether keeps open and ready.");
    },
    get what() {
      return t(
        "How many connections Ether keeps dialled and signed in, so Play never pays a cold handshake. 0 uses the Usenet default of 2; a negative number turns the warm floor off for this account. Backfill accounts are never kept warm.",
      );
    },
    get impact() {
      return t("Held connections count against the account's limit even when idle.");
    },
    get default() {
      return t("0, meaning the Usenet default of 2.");
    },
    related: ["usenet-server-connections"],
  },
  "usenet-server-backbone": {
    get label() {
      return t("Backbone");
    },
    get summary() {
      return t(
        "The backbone network this provider's articles come from, used to avoid asking the same one twice.",
      );
    },
    get what() {
      return t(
        "Names the article store this account shares with others, for example omicron for Newshosting, Easynews and UsenetServer. When one account on a backbone says an article is missing, the others on it count as having said the same and are not asked.",
      );
    },
    get impact() {
      return t(
        "Saves needless requests for downloads and health checks. A damaged copy on one server is not shared. Takes effect at once without dropping connections.",
      );
    },
    get avoidWhen() {
      return t(
        "Accounts whose retention differs: one account's missing then stands for all, and health checks could report an article missing that a longer-retention account still has.",
      );
    },
    get default() {
      return t("Empty (its own store).");
    },
    related: ["usenet-server-load"],
  },
  "indexer-name": {
    get label() {
      return t("Name");
    },
    get summary() {
      return t("The name shown for this indexer.");
    },
    get what() {
      return t("The name shown for this indexer.");
    },
  },
  "indexer-site-address": {
    get label() {
      return t("Site address");
    },
    get summary() {
      return t("The web address of the indexer site.");
    },
    get what() {
      return t(
        "The address of the site Ether runs this indexer against; it defaults to the definition's first address, with alternatives listed under it.",
      );
    },
  },
  "indexer-protocol": {
    get label() {
      return t("Protocol");
    },
    get summary() {
      return t("Whether the indexer returns Usenet or torrent results.");
    },
    get what() {
      return t(
        "Whether this indexer's results are Usenet (Newznab) or torrent (Torznab). Torrent results stream through a debrid account.",
      );
    },
    get impact() {
      return t("Torrent results are ignored without an enabled debrid account.");
    },
  },
  "indexer-addon-url": {
    get label() {
      return t("Addon URL");
    },
    get summary() {
      return t("The manifest address of the Stremio add-on.");
    },
    get what() {
      return t(
        "The install link of the Stremio add-on, https://...manifest.json or stremio://. Its results are torrents. Keep configured links private.",
      );
    },
  },
  "indexer-addon-order": {
    get label() {
      return t("Use the add-on's order");
    },
    get summary() {
      return t("Keeps the add-on's own result order instead of re-ranking its rows.");
    },
    get what() {
      return t(
        "Keeps the add-on's own result order among its releases instead of re-ranking them with the quality profile. Compatibility, language, reject and health rules still apply, and indexer priority still orders this source against others.",
      );
    },
    get avoidWhen() {
      return t("You want your quality profile to rank this add-on's releases.");
    },
  },
  "indexer-instance-url": {
    get label() {
      return t("Instance URL");
    },
    get summary() {
      return t("The address of your self-hosted indexer instance.");
    },
    get what() {
      return t("The address of your self-hosted indexer service.");
    },
  },
  "indexer-url": {
    get label() {
      return t("URL");
    },
    get summary() {
      return t("The indexer's API address.");
    },
    get what() {
      return t("The base address of the indexer; Ether adds /api.");
    },
  },
  "indexer-api-key": {
    get label() {
      return t("API key");
    },
    get summary() {
      return t("The API key for this indexer.");
    },
    get what() {
      return t("The key Ether uses to search and download from this indexer. Stored encrypted.");
    },
  },
  "indexer-source-id": {
    get label() {
      return t("Source ID");
    },
    get summary() {
      return t("The short name that identifies this indexer.");
    },
    get what() {
      return t("The stable name that identifies this indexer.");
    },
  },
  "indexer-priority": {
    get label() {
      return t("Priority");
    },
    get summary() {
      return t("Where this indexer sits in the order; lower numbers are searched first.");
    },
    get what() {
      return t(
        "Sets the order sources are searched in; lower numbers go first. Indexers and plugin sources share the same order.",
      );
    },
  },
  "indexer-language": {
    get label() {
      return t("Language");
    },
    get summary() {
      return t("The audio language of the releases this indexer returns.");
    },
    get what() {
      return t(
        "Tells Ether the audio language of this indexer's releases, as a tag such as pt-BR. It is used as evidence for a bare DUAL or MULTI release; a language named in the release name always wins. For a built-in site it overrides the definition's own language.",
      );
    },
    get default() {
      return t("Empty (the definition's language, if any).");
    },
  },
  "indexer-daily-grabs": {
    get label() {
      return t("Downloads per day");
    },
    get summary() {
      return t("An optional personal cap on downloads from this indexer per day.");
    },
    get what() {
      return t(
        "Caps how many NZB downloads Ether makes from this indexer per UTC day. 0 uses automatic service limits.",
      );
    },
    get default() {
      return t("0 (automatic).");
    },
  },
  "indexer-request-timeout": {
    get label() {
      return t("Request timeout (seconds)");
    },
    get summary() {
      return t("How long Ether waits for this indexer to answer.");
    },
    get what() {
      return t(
        "How long Ether waits for this indexer's answer to one request. 0 uses 30 seconds (60 for indexers behind Prowlarr); the most allowed is 300.",
      );
    },
    get impact() {
      return t("A long timeout lets a slow indexer hold up a search.");
    },
    get default() {
      return t("0 (30 seconds, 60 behind Prowlarr).");
    },
  },
  "indexer-movie-categories": {
    get label() {
      return t("Movie categories");
    },
    get summary() {
      return t("The indexer categories Ether searches for movies.");
    },
    get what() {
      return t("Which indexer categories Ether searches for movies. Empty uses 2000.");
    },
    get default() {
      return t("Empty (2000).");
    },
  },
  "indexer-tv-categories": {
    get label() {
      return t("TV categories");
    },
    get summary() {
      return t("The indexer categories Ether searches for shows.");
    },
    get what() {
      return t("Which indexer categories Ether searches for shows. Empty uses 5000.");
    },
    get default() {
      return t("Empty (5000).");
    },
  },
  "indexer-request-identity": {
    get label() {
      return t("Request identity");
    },
    get summary() {
      return t("Which client identity Ether presents to this indexer, from your identity rules.");
    },
    get what() {
      return t(
        "Shows which client identity Ether presents to this indexer. It comes from your identity rules; with none, Ether uses its own honest default User-Agent.",
      );
    },
    related: ["identity-rule-identify-as"],
  },
  "identity-rule-applies-to": {
    get label() {
      return t("Applies to");
    },
    get summary() {
      return t("Which requests an identity rule covers.");
    },
    get what() {
      return t(
        "Chooses which requests the rule covers: all searches, one indexer, a host, NZB downloads or torrent downloads.",
      );
    },
  },
  "identity-rule-indexer": {
    get label() {
      return t("Indexer");
    },
    get summary() {
      return t("The indexer an identity rule is limited to.");
    },
    get what() {
      return t("Limits the rule to one indexer.");
    },
  },
  "identity-rule-host": {
    get label() {
      return t("Host pattern");
    },
    get summary() {
      return t("The host names an identity rule matches.");
    },
    get what() {
      return t("Limits the rule to requests to matching host names.");
    },
  },
  "identity-rule-media-type": {
    get label() {
      return t("Media type");
    },
    get summary() {
      return t("The kind of request an identity rule matches.");
    },
    get what() {
      return t("Limits the rule to movie, tv, music or books requests. Empty matches any.");
    },
  },
  "identity-rule-identify-as": {
    get label() {
      return t("Identify as");
    },
    get summary() {
      return t("The client identity Ether presents when this rule matches.");
    },
    get what() {
      return t(
        "The client profile Ether presents when the rule matches, such as Sonarr, Radarr, Prowlarr, NZBHydra2, SABnzbd, NZBGet or a browser.",
      );
    },
  },
  "identity-rule-user-agent": {
    get label() {
      return t("User-Agent");
    },
    get summary() {
      return t("The custom User-Agent text sent when this rule matches.");
    },
    get what() {
      return t("The custom User-Agent text sent when the rule matches.");
    },
  },
  "identity-rule-choose-indexer": {
    get label() {
      return t("Choose an indexer");
    },
    get summary() {
      return t("Picks the indexer to add a rule for.");
    },
    get what() {
      return t("Picks the indexer to add a rule for.");
    },
  },
  "site-definition": {
    get label() {
      return t("Definition");
    },
    get summary() {
      return t("The site definition behind this indexer, with where it came from.");
    },
    get what() {
      return t(
        "Shows the site definition this indexer runs from: its name and id, whether it came from your definitions source (with the date it was updated) or was uploaded, and any warnings about features Ether does not support.",
      );
    },
  },
  "site-definition-file": {
    get label() {
      return t("Definition file");
    },
    get summary() {
      return t("Uploads a site definition file.");
    },
    get what() {
      return t(
        "Picks a .yml definition file from your computer. Ether checks it when you install and lists anything it does not support, such as a captcha sign-in or an unknown filter, as a warning beside the definition.",
      );
    },
  },
  "site-definition-paste": {
    get label() {
      return t("Or paste it");
    },
    get summary() {
      return t("Pastes a site definition instead of uploading a file.");
    },
    get what() {
      return t(
        "Takes the definition text directly, as an alternative to a file. Install definition sends it to Ether, which checks it and lists unsupported parts as warnings.",
      );
    },
    get avoidWhen() {
      return t("Only install definitions for sites you have the right to use: Ether ships none.");
    },
  },
  "site-definitions-installed": {
    get label() {
      return t("Installed");
    },
    get summary() {
      return t("The site definitions installed, with upload and update actions.");
    },
    get what() {
      return t(
        "Counts your installed definitions and how many your indexers use. Upload definition adds one. Update definitions re-downloads every definition that came from your definitions source and installs the ones that changed; uploaded ones are left alone.",
      );
    },
    get impact() {
      return t(
        "Update only touches definitions that came from a source, and is unavailable when none did. A definition an indexer uses cannot be removed.",
      );
    },
    related: ["definitionsUrl"],
  },
  "plugin-indexer-type": {
    get label() {
      return t("Type");
    },
    get summary() {
      return t("What kind of source this plugin indexer is.");
    },
    get what() {
      return t(
        "Shows what kind of source the plugin provides, for example local folders when it serves files directly. Read-only.",
      );
    },
  },
  "plugin-indexer-abilities": {
    get label() {
      return t("Abilities");
    },
    get summary() {
      return t("What this plugin indexer can do.");
    },
    get what() {
      return t("Lists what the plugin's source can do, as the plugin declares it. Read-only.");
    },
  },
  "plugin-indexer-limits": {
    get label() {
      return t("Limits");
    },
    get summary() {
      return t("The request limits this plugin indexer declares.");
    },
    get what() {
      return t(
        "Shows the daily searches and downloads the plugin declares for this source, or Automatic limits when it declares none. Read-only.",
      );
    },
  },
  "plugin-indexer-requests": {
    get label() {
      return t("Requests");
    },
    get summary() {
      return t("How many requests this plugin indexer has used.");
    },
    get what() {
      return t(
        "Shows how many requests Ether has made to this source, when usage is recorded. Read-only.",
      );
    },
  },
  "plugin-indexer-added-by": {
    get label() {
      return t("Added by");
    },
    get summary() {
      return t("The plugin that provides this indexer.");
    },
    get what() {
      return t(
        "Shows the name and version of the source this indexer comes from, which is normally the plugin that provides it. Read-only.",
      );
    },
  },
  "plugin-indexer-plugin-id": {
    get label() {
      return t("Plugin ID");
    },
    get summary() {
      return t("The ID of the plugin that provides this indexer.");
    },
    get what() {
      return t("The identifier of the plugin that provides this indexer. Read-only.");
    },
  },
  "plugin-indexer-status": {
    get label() {
      return t("Status");
    },
    get summary() {
      return t("The plugin's health problem, shown only when it has one.");
    },
    get what() {
      return t(
        "Shows the plugin's health problem or last error. The row appears only when the plugin has one.",
      );
    },
  },
  "plugin-indexer-settings": {
    get label() {
      return t("Settings");
    },
    get summary() {
      return t("A link to this plugin's settings in Plugins.");
    },
    get what() {
      return t(
        "Opens this plugin's settings under Plugins, where its own options live. Only the indexer's on or off switch is set here.",
      );
    },
  },
  "plugin-source-plugin-id": {
    get label() {
      return t("Plugin ID");
    },
    get summary() {
      return t("The ID of the plugin that provides this source.");
    },
    get what() {
      return t("The identifier of the plugin that provides this source. Read-only.");
    },
  },
  "plugin-source-status": {
    get label() {
      return t("Status");
    },
    get summary() {
      return t("Whether the plugin behind this source is running.");
    },
    get what() {
      return t(
        "Shows the plugin's state: Ready, Degraded, Needs attention, or Off when the plugin is disabled.",
      );
    },
  },
  "plugin-source-abilities": {
    get label() {
      return t("Abilities");
    },
    get summary() {
      return t("What this plugin source can do.");
    },
    get what() {
      return t("Lists what the plugin source can do, as the plugin declares it. Read-only.");
    },
  },
  "plugin-source-limits": {
    get label() {
      return t("Declared limits");
    },
    get summary() {
      return t("The limits this plugin source declares.");
    },
    get what() {
      return t(
        "Shows the daily searches and grabs the plugin declares for this source. The row appears only when it declares some.",
      );
    },
  },
  "prowlarr-tags": {
    get label() {
      return t("Tags");
    },
    get summary() {
      return t("Limits a Prowlarr import to indexers with these tags; empty uses every indexer.");
    },
    config: "prowlarr.tags",
    get what() {
      return t(
        "Limits the import to Prowlarr indexers that carry at least one of the chosen tags. Empty imports every enabled Usenet and torrent indexer.",
      );
    },
    get impact() {
      return t(
        "With tags chosen and Prowlarr enabled with its address and key filled in, Ether also refreshes the saved connection on save and every 15 minutes in the background, the first time about a minute after start. With none, the import is manual and additive.",
      );
    },
    get default() {
      return t("Empty (every indexer).");
    },
  },
};
