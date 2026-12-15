import { t } from "../../i18n";
import type { Explain } from "./index";

/** Releases pages. Sources: orchestration/artifacts/console-redesign/build/sources-stage1.md */
export const entries: Record<string, Explain> = {
  // ---- Releases > Searching --------------------------------------------------
  "start-before-the-health-check-finishes": {
    label: "Start before the health check finishes",
    tier: "more",
    aliases: ["slow start", "faster play", "start playing early", "waiting to play"],
    config: "resolver.optimisticStart",
    summary:
      "Starts playing the best Usenet release straight away and checks it in the background.",
    what: "Ether starts the top Usenet release without waiting for its health check. If the check fails in the background, Ether marks that release bad and moves to another one.",
    impact:
      "Playback starts sooner. The cost is an occasional mid-start switch to another release when the first one turns out to be incomplete. Applies to Usenet releases only.",
    bestFor: "When quick starts matter more than never seeing a switch.",
    avoidWhen: "Your Usenet releases are often broken, so you would see many switches.",
    suggestion: "Turn on if starts feel slow and your releases are mostly healthy.",
    default: "Off: Ether finishes the check before it starts playing.",
    related: ["concurrent-checks", "healthSamples"],
  },
  "concurrent-checks": {
    label: "Concurrent checks",
    tier: "more",
    aliases: ["parallel checks", "health check speed", "simultaneous"],
    config: "resolver.healthRace",
    summary: "How many releases Ether health-checks at the same moment when choosing what to play.",
    what: "Ranked selection checks mostly in order of preference. First healthy of 2, 3 or 4 checks that many releases at once and plays whichever passes first.",
    impact:
      "Each check downloads a small file from your indexers, so more checks means more indexer use and a few extra downloads. In return a broken top release costs less waiting.",
    bestFor: "The best release is often broken or slow, and you wait for the next one.",
    avoidWhen: "Your indexers have tight request or download limits.",
    suggestion:
      "Keep Ranked selection unless broken top releases are common; then try First healthy of 2.",
    default: "Ranked selection.",
    related: ["start-before-the-health-check-finishes", "maxCandidates"],
  },
  maxCandidates: {
    label: "Releases to keep ready",
    tier: "more",
    aliases: ["candidates", "how many releases", "ready copies", "backup releases"],
    config: "resolver.maxCandidates",
    summary: "How many backup releases Ether lines up behind the one it plays.",
    what: "If the release being played fails, Ether can switch to one of these backups quickly instead of searching again.",
    impact: "Affects failover during playback only.",
    bestFor: "A failed release too often leaves nothing to switch to.",
    default: "3. A blank or zero value also means 3.",
    related: ["concurrent-checks"],
  },
  healthSamples: {
    label: "Health check samples",
    tier: "expert",
    aliases: ["backup releases", "fallback copies", "retry count", "spare releases"],
    config: "resolver.healthSamples",
    summary:
      "How many pieces of a Usenet release Ether spot-checks on your news server before trusting it.",
    what: "This is the smallest number of pieces checked. Large releases get more, so the number scales up with size.",
    impact:
      "A higher number catches more incomplete releases but means more checking and a slower check.",
    bestFor: "Releases pass the check but then stall during playback.",
    suggestion: "Raise it in steps if releases pass and then stall; leave at 12 otherwise.",
    default: "12.",
    related: ["start-before-the-health-check-finishes"],
  },
  searchCacheTtl: {
    label: "Remember searches for",
    tier: "more",
    aliases: ["indexer cache", "search cache", "repeat searches", "cache time"],
    config: "resolver.searchCacheTtl",
    summary: "How long Ether keeps an indexer's search results before it asks again.",
    what: "Ether reuses a search result until this time passes. A search that found nothing is forgotten sooner (after about 3 minutes).",
    impact:
      "Shorter means fresher releases but more requests to your indexers. Longer means fewer requests but slower to see new releases.",
    bestFor:
      "Shorten it if new releases are slow to show up; lengthen it to ask your indexers less often.",
    default: "6 hours. A blank or zero value also means 6 hours.",
  },
  unavailableCooloff: {
    label: "Retry unavailable titles after",
    tier: "more",
    aliases: ["not found", "retry later", "missing titles", "cooldown", "no results"],
    config: "resolver.unavailableCooloff",
    summary:
      "How long Ether waits before searching again for a title that has no playable release.",
    what: "When a title has no playable release, Ether marks it unavailable and does not search again until this much time has passed. Titles released in the last three days never wait longer than three minutes.",
    impact:
      "Shorter means a title can play sooner once a release appears, at the cost of more searches.",
    bestFor: "Titles you are waiting for stay unavailable too long: shorten it.",
    default: "24 hours. A blank or zero value also means 24 hours.",
    related: ["searchCacheTtl"],
  },

  // ---- Releases > Profiles > Version menu (schema fields) ---------------------
  oneVersionPerResolution: {
    get label() {
      return t("One version per resolution");
    },
    get summary() {
      return t(
        "Show Auto and one copy at each available resolution. This takes the place of extra copies in the version menu.",
      );
    },
    get what() {
      return t(
        "Auto stays first, followed by one copy each at 4K, 1080p, 720p and standard definition when available. This replaces extra copies and choices by audio language until you turn it off.",
      );
    },
    get default() {
      return t("Off");
    },
    tier: "essential",
    config: "resolver.oneVersionPerResolution",
    aliases: ["one copy", "picture quality", "4k 1080p 720p sd", "versions menu", "version picker"],
    related: ["offerHigherVersions"],
  },
  sameQualityAlternatives: {
    label: "Same-quality versions to offer",
    config: "resolver.sameQualityAlternatives",
    summary: "Listed after Auto in the app's version menu.",
    tier: "more",
    aliases: ["versions menu", "other copies", "duplicate versions", "version picker"],
    what: "After Auto, the version menu lists this many other releases of the same cut, resolution and HDR type, named by quality, audio, size and release group. If the release Auto picked fails, a viewer can switch to one of them. 0 turns the extra versions off.",
    impact:
      "Each extra version is another release Ether has to rank for the menu. Viewers see a longer version list in Plex, Jellyfin, Emby, Vela and Silo.",
    bestFor: "A release sometimes fails and viewers want to switch by hand.",
    avoidWhen: "You want a short menu with only Auto.",
    get suggestion() {
      return t("Leave at 1. The most you can offer is 5.");
    },
    default: "1.",
    related: [
      "oneVersionPerResolution",
      "alternativesPerResolution",
      "offerHigherVersions",
      "languageVersions",
    ],
  },
  alternativesPerResolution: {
    label: "Offer alternatives at every resolution",
    summary:
      "Apply the alternatives count to each available resolution, up to seven versions total.",
    tier: "more",
    aliases: ["versions menu", "1080p 720p", "other qualities", "resolution choices"],
    config: "resolver.alternativesPerResolution",
    what: "Instead of listing the extra versions as same-quality copies of one release, Ether spreads the count across the available resolutions (4K, 1080p, 720p), within your profile's limit. With one alternative the menu can list a 4K, a 1080p and a 720p release, then one more of each. Every resolution gets a place before extra copies are added, and duplicate files are removed.",
    impact:
      "The menu can grow to seven entries including Auto. Viewers see more choices; Ether ranks more releases to build them.",
    bestFor: "Viewers want to pick a lower resolution by hand, for example on a weak connection.",
    avoidWhen: "You want the menu to hold only the closest alternatives to Auto.",
    default: "Off.",
    related: ["oneVersionPerResolution", "sameQualityAlternatives", "offerHigherVersions"],
  },
  languageVersions: {
    label: "Offer a version in each audio language",
    summary:
      "After Auto, the version menu adds the best copy in each of the viewer's other audio languages.",
    tier: "more",
    aliases: ["dub", "dual audio", "audio language", "wrong language", "multi language"],
    config: "resolver.languageVersions",
    what: "Right after Auto, the version menu adds the best release Ether can find in each of the viewer's other audio languages, ranked by the same profile rules. It never repeats a copy the menu already lists, and a language with no copy is left out. Auto does not change.",
    impact:
      "At most 3 extra entries per viewer, taken from the viewer's audio languages (or the profile's preferred languages). A profile that requires one language offers only that one.",
    bestFor:
      "Households that watch in more than one language and want to pick a dub or the original by hand.",
    avoidWhen: "Everyone watches in one language.",
    default: "Off.",
    related: ["sameQualityAlternatives"],
  },
  offerHigherVersions: {
    label: "Offer higher versions",
    config: "resolver.offerHigherVersions",
    summary: "Offer resolutions above the profile limit.",
    tier: "more",
    aliases: ["4k", "uhd", "2160p", "upgrade quality", "above profile"],
    what: "The version menu may list releases taller than the profile's ceiling, for example a 4K copy on a 1080p profile, as extra choices. Auto still follows the profile. Off, the menu keeps to the profile's height, HDR and size limits.",
    impact:
      "Viewers can pick a copy the profile would normally exclude, and it may be large or need transcoding on their device. It also adds more entries to the menu.",
    bestFor: "A viewer sometimes wants a higher-resolution copy than the profile normally allows.",
    avoidWhen: "Profile limits protect a slow connection or a weak device.",
    default: "Off.",
    related: ["sameQualityAlternatives", "alternativesPerResolution"],
  },
  // ---- Releases > Profiles / Pinned / Who gets what (rows on pages shared with other areas) ----
  "source-order": {
    label: "Source order",
    summary: "Which source Ether tries first when several can play the same release.",
    tier: "essential",
    aliases: [
      "usenet first",
      "torrent first",
      "debrid priority",
      "prefer usenet",
      "source priority",
    ],
    what: "Ether never trades quality for speed: this only orders releases of equal quality. Start fastest puts the source with the lower measured start time first (until both have enough plays, popular titles use cached debrid first). Usenet first or Debrid first puts that source first on a tie. Always Usenet or Always cached debrid puts that source first even when the other has a better release.",
    impact:
      "Always Usenet uses only Usenet releases and local files, so pins and saved version choices on other sources are skipped. Always cached debrid tries every known-cached debrid release first, even over a better-fitting one. The best release from the other source is checked at the same time, and both stay available for failover.",
    bestFor: "You trust one source more than the other, or one is limited by cost or bandwidth.",
    avoidWhen: "You use Always Usenet while relying on pins or plugins that supply other sources.",
    suggestion: "Leave on Start fastest unless you have a reason to force one source.",
    default: "Start fastest.",
  },
  "check-quality": {
    label: "Who gets what",
    summary: "Check which release a given viewer, device and title would get.",
    tier: "essential",
    aliases: ["test profile", "what will play", "dry run", "simulate", "quality check"],
  },
  "check-preferred-pins": {
    label: "Check preferred pins",
    summary:
      "Once a day, shows on the Pinned page whether each preferred pin's torrent is still on the debrid account.",
    tier: "more",
    aliases: ["pinned release", "pins", "favourite release", "preferred copy"],
    config: "availability.pinUpkeep",
    what: "Once a day, while nothing is playing, Ether reads the torrent lists of your debrid accounts and shows on the Pinned page whether each preferred pin's torrent is Ready, Missing or Unknown. A check stops if playback starts or settings change.",
    impact:
      "One read of your account torrent lists a day. It adds no torrents, changes no pins and changes no playback. Missing needs every enabled debrid account to be read in full, which only Real-Debrid accounts can be today, so with another provider a pin shows Ready or Unknown.",
    bestFor:
      "You pin torrents and want to know when a pinned one has dropped off your debrid account.",
    avoidWhen: "You have no preferred torrent pins, or no debrid account.",
    default: "Off.",
  },
  // ---- Releases > Blocklist (schema fields) -----------------------------------
  hardSubtitles: {
    label: "Burned-in subtitles",
    summary:
      "Whether releases with burned-in subtitles are preferred against, excluded or allowed.",
    tier: "more",
    aliases: ["hardsub", "burnt in", "burned in", "baked subs", "open captions"],
    config: "resolver.hardSubtitles",
    what: "Ether spots burned-in subtitles from tags in the release name (such as hardsub or hardcoded) and, during playback, from a check of the picture. By default such releases are tried after the others. Exclude never plays them. Allow treats them like any other release.",
    impact:
      "Exclude can leave a title with no playable release if every copy has burned-in subtitles. Burned-in subtitles cannot be turned off by the viewer.",
    bestFor:
      "Exclude: viewers who never want subtitles baked into the picture. Allow: titles where only hardsubbed copies exist.",
    default: "Prefer clean: releases with burned-in subtitles are tried last.",
  },
  blockedGroups: {
    label: "Blocked release groups",
    config: "resolver.blockedGroups",
    summary: "Release groups whose releases are never played.",
    tier: "more",
    aliases: ["ban group", "blacklist", "bad groups", "scene group"],
    what: "Any release whose group matches a name on this list (ignoring upper and lower case) is rejected and never played, whatever its quality.",
    impact:
      "Nothing to load. If every copy of a title comes from a blocked group, the title has no playable release.",
    bestFor: "A group keeps producing bad or mislabelled releases.",
    avoidWhen:
      "You only want to avoid one release: block that release from the Blocklist page instead.",
    default: "Empty.",
    related: ["blockedTerms"],
  },
  blockedTerms: {
    label: "Blocked terms",
    config: "resolver.blockedTerms",
    summary: "Words in a release name that keep it from being played.",
    tier: "more",
    aliases: ["blacklist", "ban words", "cam", "telesync", "bad releases"],
    what: "A release is rejected when its name contains one of these words or phrases as whole words (upper and lower case do not matter, and a term can be several words). A rejected release is never played.",
    impact:
      "Nothing to load. A broad term can hide many releases, and a title may end up with none that play.",
    bestFor: "Keeping out a tag you never want, such as a language or format label.",
    avoidWhen: "The word is part of titles you do want.",
    default: "Empty.",
    related: ["blockedGroups"],
  },
  // ---- Object fields: one quality profile (drawer) ----------------------------
  "profile-imported-from": {
    label: "Imported from",
    summary: "The guide or database this profile was imported from.",
    what: "This profile came from a guide or database (TRaSH Guides or Profilarr). While it stays linked, the scheduled sync updates it in place from that source instead of making a copy.",
  },
  "profile-3d-mode": {
    label: "Choose which versions play automatically",
    summary: "Meta Quest headsets prefer 3D automatically unless turned off here.",
    what: "Decides how 3D releases are treated for this profile. Off keeps 3D releases out, Prefer ranks them higher, Require plays only 3D releases. Automatic prefers 3D only on Meta Quest headsets; elsewhere 3D releases are not picked unless chosen by hand.",
  },
  "profile-resolution": {
    label: "Resolution",
    summary: "Lowest preferred and highest allowed resolution.",
    what: "Sets the lowest preferred and the highest allowed resolution. Releases above the highest are never picked. Releases below the lowest are tried after the others.",
  },
  "profile-allowed-qualities": {
    label: "Allowed qualities",
    summary: "Prefer these qualities. When none match, Ether uses the best available release.",
    what: "Releases that match one of these source and resolution pairs rank ahead of those that do not. When nothing matches, Ether uses the best available release instead of failing.",
  },
  "profile-audio-language": {
    label: "Audio language",
    summary: "Which audio language this profile prefers or requires.",
    what: "Chooses which audio language this profile wants. Original accepts each title's own language alongside the viewer's languages, and Any accepts every language. A specific language is either Preferred (ranks that language first, then the viewer's languages, then the original) or Required (plays only releases with that audio, and fails if none exist).",
  },
  "profile-minimum-score": {
    label: "Minimum score",
    summary: "Prefer releases that reach this custom-format score.",
    what: "Releases whose custom-format score is below this number are tried after the ones that reach it. They are not removed. Ether's own formats, Prefer rules and plugins do not count toward the score.",
  },
  // ---- Object fields: one rule (drawer) ---------------------------------------
  "rule-position": {
    label: "Position",
    summary: "Where this rule sits in the list. The first matching rule wins.",
    what: "Rules are checked from the top. The first matching rule that names a profile picks the profile. Every matching rule's limits also apply, and the strictest limit wins.",
  },
  "rule-libraries": {
    label: "Library",
    summary: "Which libraries this rule applies to.",
    what: "Limits the rule to plays from the chosen libraries, or to every library except those, when the list is inverted. Left empty, the rule matches any library.",
  },
  "rule-viewers": {
    label: "Who",
    summary: "Which viewers this rule applies to.",
    what: "Limits the rule to the chosen viewers, or to everyone except them, when the list is inverted. Left empty, the rule matches any viewer.",
  },
  "rule-devices": {
    label: "Device",
    summary: "Which devices this rule applies to.",
    what: "Limits the rule to the chosen device groups (TV, mobile, computer), device types, apps or single devices, or to everything except them. Left empty, the rule matches any device.",
  },
  "rule-where": {
    label: "Where",
    summary: "Whether the rule applies at home, away or both.",
    what: "Limits the rule to plays at home, plays away from home, or both.",
  },
  "rule-what": {
    label: "What",
    summary: "Whether the rule applies to movies, episodes or both.",
    what: "Limits the rule to movies, to episodes, or to both.",
  },
  "rule-away-from-home": {
    label: "Away from home",
    summary: "Same profile as at home, or its own profile and limits.",
    what: "Away plays use the same profile and limits as at home, or their own. If no rule names a profile, away viewers get the away profile when one is set, and the home default otherwise.",
  },
  "rule-profile": {
    label: "Profile",
    summary: "Ranks the releases for plays that match this rule.",
    what: "Plays that match this rule are ranked by this profile. If an earlier matching rule already names a profile, that one is used instead.",
  },
  "rule-max-resolution": {
    label: "Max resolution",
    summary: "Highest resolution this rule allows.",
    what: "Plays that match this rule never get a release above this resolution. If several matching rules set a limit, the strictest applies.",
  },
  "rule-max-bitrate": {
    label: "Max bitrate",
    summary: "Highest bitrate this rule allows.",
    what: "Plays that match this rule never get a release above this bitrate. If several matching rules set a limit, the strictest applies.",
  },
  "rule-audio": {
    label: "Audio",
    summary: "Whether this rule asks for stereo audio.",
    what: "Stereo limits plays that match the rule to stereo-compatible audio: surround formats are removed from what the device is offered. It does not search for stereo releases. As released leaves the audio unchanged.",
  },
  // ---- Object fields: importing a profile (TRaSH / Profilarr / file) ----------
  "import-what-it-brings": {
    label: "What it brings",
    summary: "What importing this profile adds to Ether.",
    what: "Shows what the imported profile will add to Ether: its resolution range, HDR policy, the qualities it allows and, once previewed, the number of custom formats that come with it.",
  },
  "import-database": {
    label: "Database",
    summary: "The Profilarr database to import profiles from.",
    what: "Chooses the Profilarr database to read profiles from. Ether downloads it from GitHub, so Profilarr itself is not needed.",
  },
  "import-github-repository": {
    label: "GitHub repository",
    summary: "A Profilarr database, for example a fork of Dictionarry's.",
    what: "The address of a Profilarr-format database on GitHub, such as a fork of the Dictionarry database.",
  },
  "import-branch": {
    label: "Branch",
    summary: "The branch of the repository to read.",
    what: "The branch of that repository to read profiles from.",
  },
  "import-check-it": {
    label: "Check it",
    summary: "Checks that the repository can be read before it is added.",
    what: "Reads the repository and branch and reports how many profiles it holds, before the database is added.",
  },
  "import-for-database": {
    label: "For",
    summary: "Either works for both. The guide is written for one.",
    what: "Chooses whether the profile is made for Radarr (movies) or Sonarr (shows). Either works for both; the guide is written for one.",
  },
  "import-for-guide": {
    label: "For",
    summary: "Either works for both. The guide is written for one.",
    what: "Chooses whether the profile is made for Radarr (movies) or Sonarr (shows). Either works for both; the guide is written for one.",
  },
  "import-for-file": {
    label: "For",
    summary: "Either works for both. The guide is written for one.",
    what: "Chooses whether the profile is made for Radarr (movies) or Sonarr (shows). Either works for both; the guide is written for one.",
  },
  "import-profile-json": {
    label: "Profile JSON",
    summary: "A profile file to paste or upload.",
    what: "A Radarr or Sonarr quality profile file in JSON, pasted or uploaded, from TRaSH Guides or anywhere else. Ether turns it into a profile.",
  },
  "import-keep-in-sync": {
    label: "Keep in sync",
    summary: "Updates this profile when the source changes.",
    what: "While on, the guide sync updates this profile and its custom formats in place from the source, and does not make a copy. Turned off, the profile keeps its source details but is no longer updated.",
  },
};
