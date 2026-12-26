import { t } from "../../i18n";
import type { Explain } from "./index";

/** Releases pages. Sources: orchestration/artifacts/console-redesign/build/sources-stage1.md */
export const entries: Record<string, Explain> = {
  // ---- Releases > Searching --------------------------------------------------
  "start-before-the-health-check-finishes": {
    get label() {
      return t("Start before the health check finishes");
    },
    tier: "more",
    aliases: ["slow start", "faster play", "start playing early", "waiting to play"],
    config: "resolver.optimisticStart",
    get summary() {
      return t(
        "Starts playing the best Usenet release straight away and checks it in the background.",
      );
    },
    get what() {
      return t(
        "Ether starts the top Usenet release without waiting for its health check. If the check fails in the background, Ether marks that release bad and moves to another one.",
      );
    },
    get impact() {
      return t(
        "Playback starts sooner. The cost is an occasional mid-start switch to another release when the first one turns out to be incomplete. Applies to Usenet releases only.",
      );
    },
    get bestFor() {
      return t("When quick starts matter more than never seeing a switch.");
    },
    get avoidWhen() {
      return t("Your Usenet releases are often broken, so you would see many switches.");
    },
    get suggestion() {
      return t("Turn on if starts feel slow and your releases are mostly healthy.");
    },
    get default() {
      return t("Off: Ether finishes the check before it starts playing.");
    },
    related: ["concurrent-checks", "healthSamples"],
  },
  "concurrent-checks": {
    get label() {
      return t("Concurrent checks");
    },
    tier: "more",
    aliases: ["parallel checks", "health check speed", "simultaneous"],
    config: "resolver.healthRace",
    get summary() {
      return t(
        "How many releases Ether health-checks at the same moment when choosing what to play.",
      );
    },
    get what() {
      return t(
        "Ranked selection checks mostly in order of preference. First healthy of 2, 3 or 4 checks that many releases at once and plays whichever passes first.",
      );
    },
    get impact() {
      return t(
        "Each check downloads a small file from your indexers, so more checks means more indexer use and a few extra downloads. In return a broken top release costs less waiting.",
      );
    },
    get bestFor() {
      return t("The best release is often broken or slow, and you wait for the next one.");
    },
    get avoidWhen() {
      return t("Your indexers have tight request or download limits.");
    },
    get suggestion() {
      return t(
        "Keep Ranked selection unless broken top releases are common; then try First healthy of 2.",
      );
    },
    get default() {
      return t("Ranked selection.");
    },
    related: ["start-before-the-health-check-finishes", "maxCandidates"],
  },
  maxCandidates: {
    get label() {
      return t("Releases to keep ready");
    },
    tier: "more",
    aliases: ["candidates", "how many releases", "ready copies", "backup releases"],
    config: "resolver.maxCandidates",
    get summary() {
      return t("How many backup releases Ether lines up behind the one it plays.");
    },
    get what() {
      return t(
        "If the release being played fails, Ether can switch to one of these backups quickly instead of searching again.",
      );
    },
    get impact() {
      return t("Affects failover during playback only.");
    },
    get bestFor() {
      return t("A failed release too often leaves nothing to switch to.");
    },
    get default() {
      return t("3. A blank or zero value also means 3.");
    },
    related: ["concurrent-checks"],
  },
  healthSamples: {
    get label() {
      return t("Health check samples");
    },
    tier: "expert",
    aliases: ["backup releases", "fallback copies", "retry count", "spare releases"],
    config: "resolver.healthSamples",
    get summary() {
      return t(
        "How many pieces of a Usenet release Ether spot-checks on your news server before trusting it.",
      );
    },
    get what() {
      return t(
        "This is the smallest number of pieces checked. Large releases get more, so the number scales up with size.",
      );
    },
    get impact() {
      return t(
        "A higher number catches more incomplete releases but means more checking and a slower check.",
      );
    },
    get bestFor() {
      return t("Releases pass the check but then stall during playback.");
    },
    get suggestion() {
      return t("Raise it in steps if releases pass and then stall; leave at 12 otherwise.");
    },
    get default() {
      return t("12.");
    },
    related: ["start-before-the-health-check-finishes"],
  },
  searchCacheTtl: {
    get label() {
      return t("Remember searches for");
    },
    tier: "more",
    aliases: ["indexer cache", "search cache", "repeat searches", "cache time"],
    config: "resolver.searchCacheTtl",
    get summary() {
      return t("How long Ether keeps an indexer's search results before it asks again.");
    },
    get what() {
      return t(
        "Ether reuses a search result until this time passes. A search that found nothing is forgotten sooner (after about 3 minutes).",
      );
    },
    get impact() {
      return t(
        "Shorter means fresher releases but more requests to your indexers. Longer means fewer requests but slower to see new releases.",
      );
    },
    get bestFor() {
      return t(
        "Shorten it if new releases are slow to show up; lengthen it to ask your indexers less often.",
      );
    },
    get default() {
      return t("6 hours. A blank or zero value also means 6 hours.");
    },
  },
  unavailableCooloff: {
    get label() {
      return t("Retry unavailable titles after");
    },
    tier: "more",
    aliases: ["not found", "retry later", "missing titles", "cooldown", "no results"],
    config: "resolver.unavailableCooloff",
    get summary() {
      return t(
        "How long Ether waits before searching again for a title that has no playable release.",
      );
    },
    get what() {
      return t(
        "When a title has no playable release, Ether marks it unavailable and does not search again until this much time has passed. Titles released in the last three days never wait longer than three minutes.",
      );
    },
    get impact() {
      return t(
        "Shorter means a title can play sooner once a release appears, at the cost of more searches.",
      );
    },
    get bestFor() {
      return t("Titles you are waiting for stay unavailable too long: shorten it.");
    },
    get default() {
      return t("24 hours. A blank or zero value also means 24 hours.");
    },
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
    get label() {
      return t("Same-quality versions to offer");
    },
    config: "resolver.sameQualityAlternatives",
    get summary() {
      return t("Listed after Auto in the app's version menu.");
    },
    tier: "more",
    aliases: ["versions menu", "other copies", "duplicate versions", "version picker"],
    get what() {
      return t(
        "After Auto, the version menu lists this many other releases of the same cut, resolution and HDR type, named by quality, audio, size and release group. If the release Auto picked fails, a viewer can switch to one of them. 0 turns the extra versions off.",
      );
    },
    get impact() {
      return t(
        "Each extra version is another release Ether has to rank for the menu. Viewers see a longer version list in Plex, Jellyfin, Emby, Vela and Silo.",
      );
    },
    get bestFor() {
      return t("A release sometimes fails and viewers want to switch by hand.");
    },
    get avoidWhen() {
      return t("You want a short menu with only Auto.");
    },
    get suggestion() {
      return t("Leave at 1. The most you can offer is 5.");
    },
    get default() {
      return t("1.");
    },
    related: [
      "oneVersionPerResolution",
      "alternativesPerResolution",
      "offerHigherVersions",
      "languageVersions",
    ],
  },
  alternativesPerResolution: {
    get label() {
      return t("Offer alternatives at every resolution");
    },
    get summary() {
      return t(
        "Apply the alternatives count to each available resolution, up to seven versions total.",
      );
    },
    tier: "more",
    aliases: ["versions menu", "1080p 720p", "other qualities", "resolution choices"],
    config: "resolver.alternativesPerResolution",
    get what() {
      return t(
        "Instead of listing the extra versions as same-quality copies of one release, Ether spreads the count across the available resolutions (4K, 1080p, 720p), within your profile's limit. With one alternative the menu can list a 4K, a 1080p and a 720p release, then one more of each. Every resolution gets a place before extra copies are added, and duplicate files are removed.",
      );
    },
    get impact() {
      return t(
        "The menu can grow to seven entries including Auto. Viewers see more choices; Ether ranks more releases to build them.",
      );
    },
    get bestFor() {
      return t(
        "Viewers want to pick a lower resolution by hand, for example on a weak connection.",
      );
    },
    get avoidWhen() {
      return t("You want the menu to hold only the closest alternatives to Auto.");
    },
    get default() {
      return t("Off.");
    },
    related: ["oneVersionPerResolution", "sameQualityAlternatives", "offerHigherVersions"],
  },
  languageVersions: {
    get label() {
      return t("Offer a version in each audio language");
    },
    get summary() {
      return t(
        "After Auto, the version menu adds the best copy in each of the viewer's other audio languages.",
      );
    },
    tier: "more",
    aliases: ["dub", "dual audio", "audio language", "wrong language", "multi language"],
    config: "resolver.languageVersions",
    get what() {
      return t(
        "Right after Auto, the version menu adds the best release Ether can find in each of the viewer's other audio languages, ranked by the same profile rules. It never repeats a copy the menu already lists, and a language with no copy is left out. Auto does not change.",
      );
    },
    get impact() {
      return t(
        "At most 3 extra entries per viewer, taken from the viewer's audio languages (or the profile's preferred languages). A profile that requires one language offers only that one.",
      );
    },
    get bestFor() {
      return t(
        "Households that watch in more than one language and want to pick a dub or the original by hand.",
      );
    },
    get avoidWhen() {
      return t("Everyone watches in one language.");
    },
    get default() {
      return t("Off.");
    },
    related: ["sameQualityAlternatives"],
  },
  offerHigherVersions: {
    get label() {
      return t("Offer higher versions");
    },
    config: "resolver.offerHigherVersions",
    get summary() {
      return t("Offer resolutions above the profile limit.");
    },
    tier: "more",
    aliases: ["4k", "uhd", "2160p", "upgrade quality", "above profile"],
    get what() {
      return t(
        "The version menu may list releases taller than the profile's ceiling, for example a 4K copy on a 1080p profile, as extra choices. Auto still follows the profile. Off, the menu keeps to the profile's height, HDR and size limits.",
      );
    },
    get impact() {
      return t(
        "Viewers can pick a copy the profile would normally exclude, and it may be large or need transcoding on their device. It also adds more entries to the menu.",
      );
    },
    get bestFor() {
      return t(
        "A viewer sometimes wants a higher-resolution copy than the profile normally allows.",
      );
    },
    get avoidWhen() {
      return t("Profile limits protect a slow connection or a weak device.");
    },
    get default() {
      return t("Off.");
    },
    related: ["sameQualityAlternatives", "alternativesPerResolution"],
  },
  // ---- Releases > Profiles / Pinned / Who gets what (rows on pages shared with other areas) ----
  "source-order": {
    get label() {
      return t("Source order");
    },
    get summary() {
      return t("Which source Ether tries first when several can play the same release.");
    },
    tier: "essential",
    aliases: [
      "usenet first",
      "torrent first",
      "debrid priority",
      "prefer usenet",
      "iptv first",
      "prefer iptv",
      "source priority",
    ],
    get what() {
      return [
        t(
          "Ether never trades quality for speed: this only orders releases of equal quality. Start fastest puts the source with the lower measured start time first (until both have enough plays, popular titles use cached debrid first). Usenet first or Debrid first puts that source first on a tie. Always Usenet or Always cached debrid puts that source first even when the other has a better release.",
        ),
        t("IPTV first tries IPTV movies and episodes first when the quality is the same."),
      ].join(" ");
    },
    get impact() {
      return t(
        "Always Usenet uses only Usenet releases and local files, so pins and saved version choices on other sources are skipped. Always cached debrid tries every known-cached debrid release first, even over a better-fitting one. The best release from the other source is checked at the same time, and both stay available for failover.",
      );
    },
    get bestFor() {
      return t("You trust one source more than the other, or one is limited by cost or bandwidth.");
    },
    get avoidWhen() {
      return t("You use Always Usenet while relying on pins or plugins that supply other sources.");
    },
    get suggestion() {
      return t("Leave on Start fastest unless you have a reason to force one source.");
    },
    get default() {
      return t("Start fastest.");
    },
  },
  "check-quality": {
    get label() {
      return t("Who gets what");
    },
    get summary() {
      return t("Check which release a given viewer, device and title would get.");
    },
    tier: "essential",
    aliases: ["test profile", "what will play", "dry run", "simulate", "quality check"],
  },
  "check-preferred-pins": {
    get label() {
      return t("Check preferred pins");
    },
    get summary() {
      return t(
        "Once a day, shows on the Pinned page whether each preferred pin's torrent is still on the debrid account.",
      );
    },
    tier: "more",
    aliases: ["pinned release", "pins", "favourite release", "preferred copy"],
    config: "availability.pinUpkeep",
    get what() {
      return t(
        "Once a day, while nothing is playing, Ether reads the torrent lists of your debrid accounts and shows on the Pinned page whether each preferred pin's torrent is Ready, Missing or Unknown. A check stops if playback starts or settings change.",
      );
    },
    get impact() {
      return t(
        "One read of your account torrent lists a day. It adds no torrents, changes no pins and changes no playback. Missing needs every enabled debrid account to be read in full, which only Real-Debrid accounts can be today, so with another provider a pin shows Ready or Unknown.",
      );
    },
    get bestFor() {
      return t(
        "You pin torrents and want to know when a pinned one has dropped off your debrid account.",
      );
    },
    get avoidWhen() {
      return t("You have no preferred torrent pins, or no debrid account.");
    },
    get default() {
      return t("Off.");
    },
  },
  // ---- Releases > Blocklist (schema fields) -----------------------------------
  hardSubtitles: {
    get label() {
      return t("Burned-in subtitles");
    },
    get summary() {
      return t(
        "Whether releases with burned-in subtitles are preferred against, excluded or allowed.",
      );
    },
    tier: "more",
    aliases: ["hardsub", "burnt in", "burned in", "baked subs", "open captions"],
    config: "resolver.hardSubtitles",
    get what() {
      return t(
        "Ether spots burned-in subtitles from tags in the release name (such as hardsub or hardcoded) and, during playback, from a check of the picture. By default such releases are tried after the others. Exclude never plays them. Allow treats them like any other release.",
      );
    },
    get impact() {
      return t(
        "Exclude can leave a title with no playable release if every copy has burned-in subtitles. Burned-in subtitles cannot be turned off by the viewer.",
      );
    },
    get bestFor() {
      return t(
        "Exclude: viewers who never want subtitles baked into the picture. Allow: titles where only hardsubbed copies exist.",
      );
    },
    get default() {
      return t("Prefer clean: releases with burned-in subtitles are tried last.");
    },
  },
  blockedGroups: {
    get label() {
      return t("Blocked release groups");
    },
    config: "resolver.blockedGroups",
    get summary() {
      return t("Release groups whose releases are never played.");
    },
    tier: "more",
    aliases: ["ban group", "blacklist", "bad groups", "scene group"],
    get what() {
      return t(
        "Any release whose group matches a name on this list (ignoring upper and lower case) is rejected and never played, whatever its quality.",
      );
    },
    get impact() {
      return t(
        "Nothing to load. If every copy of a title comes from a blocked group, the title has no playable release.",
      );
    },
    get bestFor() {
      return t("A group keeps producing bad or mislabelled releases.");
    },
    get avoidWhen() {
      return t(
        "You only want to avoid one release: block that release from the Blocklist page instead.",
      );
    },
    get default() {
      return t("Empty.");
    },
    related: ["blockedTerms"],
  },
  blockedTerms: {
    get label() {
      return t("Blocked terms");
    },
    config: "resolver.blockedTerms",
    get summary() {
      return t("Words in a release name that keep it from being played.");
    },
    tier: "more",
    aliases: ["blacklist", "ban words", "cam", "telesync", "bad releases"],
    get what() {
      return t(
        "A release is rejected when its name contains one of these words or phrases as whole words (upper and lower case do not matter, and a term can be several words). A rejected release is never played.",
      );
    },
    get impact() {
      return t(
        "Nothing to load. A broad term can hide many releases, and a title may end up with none that play.",
      );
    },
    get bestFor() {
      return t("Keeping out a tag you never want, such as a language or format label.");
    },
    get avoidWhen() {
      return t("The word is part of titles you do want.");
    },
    get default() {
      return t("Empty.");
    },
    related: ["blockedGroups"],
  },
  // ---- Object fields: one quality profile (drawer) ----------------------------
  "profile-imported-from": {
    get label() {
      return t("Imported from");
    },
    get summary() {
      return t("The guide or database this profile was imported from.");
    },
    get what() {
      return t(
        "This profile came from a guide or database (TRaSH Guides or Profilarr). While it stays linked, the scheduled sync updates it in place from that source instead of making a copy.",
      );
    },
  },
  "profile-3d-mode": {
    get label() {
      return t("Choose which versions play automatically");
    },
    get summary() {
      return t("Meta Quest headsets prefer 3D automatically unless turned off here.");
    },
    get what() {
      return t(
        "Decides how 3D releases are treated for this profile. Off keeps 3D releases out, Prefer ranks them higher, Require plays only 3D releases. Automatic prefers 3D only on Meta Quest headsets; elsewhere 3D releases are not picked unless chosen by hand.",
      );
    },
  },
  "profile-resolution": {
    get label() {
      return t("Resolution");
    },
    get summary() {
      return t("Lowest preferred and highest allowed resolution.");
    },
    get what() {
      return t(
        "Sets the lowest preferred and the highest allowed resolution. Releases above the highest are never picked. Releases below the lowest are tried after the others.",
      );
    },
  },
  "profile-allowed-qualities": {
    get label() {
      return t("Allowed qualities");
    },
    get summary() {
      return t("Prefer these qualities. When none match, Ether uses the best available release.");
    },
    get what() {
      return t(
        "Releases that match one of these source and resolution pairs rank ahead of those that do not. When nothing matches, Ether uses the best available release instead of failing.",
      );
    },
  },
  "profile-audio-language": {
    get label() {
      return t("Audio language");
    },
    get summary() {
      return t("Which audio language this profile prefers or requires.");
    },
    get what() {
      return t(
        "Chooses which audio language this profile wants. Original accepts each title's own language alongside the viewer's languages, and Any accepts every language. A specific language is either Preferred (ranks that language first, then the viewer's languages, then the original) or Required (plays only releases with that audio, and fails if none exist).",
      );
    },
  },
  "profile-minimum-score": {
    get label() {
      return t("Minimum score");
    },
    get summary() {
      return t("Prefer releases that reach this custom-format score.");
    },
    get what() {
      return t(
        "Releases whose custom-format score is below this number are tried after the ones that reach it. They are not removed. Ether's own formats, Prefer rules and plugins do not count toward the score.",
      );
    },
  },
  // ---- Object fields: one rule (drawer) ---------------------------------------
  "rule-position": {
    get label() {
      return t("Position");
    },
    get summary() {
      return t("Where this rule sits in the list. The first matching rule wins.");
    },
    get what() {
      return t(
        "Rules are checked from the top. The first matching rule that names a profile picks the profile. Every matching rule's limits also apply, and the strictest limit wins.",
      );
    },
  },
  "rule-libraries": {
    get label() {
      return t("Library");
    },
    get summary() {
      return t("Which libraries this rule applies to.");
    },
    get what() {
      return t(
        "Limits the rule to plays from the chosen libraries, or to every library except those, when the list is inverted. Left empty, the rule matches any library.",
      );
    },
  },
  "rule-viewers": {
    get label() {
      return t("Who");
    },
    get summary() {
      return t("Which viewers this rule applies to.");
    },
    get what() {
      return t(
        "Limits the rule to the chosen viewers, or to everyone except them, when the list is inverted. Left empty, the rule matches any viewer.",
      );
    },
  },
  "rule-devices": {
    get label() {
      return t("Device");
    },
    get summary() {
      return t("Which devices this rule applies to.");
    },
    get what() {
      return t(
        "Limits the rule to the chosen device groups (TV, mobile, computer), device types, apps or single devices, or to everything except them. Left empty, the rule matches any device.",
      );
    },
  },
  "rule-where": {
    get label() {
      return t("Where");
    },
    get summary() {
      return t("Whether the rule applies at home, away or both.");
    },
    get what() {
      return t("Limits the rule to plays at home, plays away from home, or both.");
    },
  },
  "rule-what": {
    get label() {
      return t("What");
    },
    get summary() {
      return t("Whether the rule applies to movies, episodes or both.");
    },
    get what() {
      return t("Limits the rule to movies, to episodes, or to both.");
    },
  },
  "rule-away-from-home": {
    get label() {
      return t("Away from home");
    },
    get summary() {
      return t("Same profile as at home, or its own profile and limits.");
    },
    get what() {
      return t(
        "Away plays use the same profile and limits as at home, or their own. If no rule names a profile, away viewers get the away profile when one is set, and the home default otherwise.",
      );
    },
  },
  "rule-profile": {
    get label() {
      return t("Profile");
    },
    get summary() {
      return t("Ranks the releases for plays that match this rule.");
    },
    get what() {
      return t(
        "Plays that match this rule are ranked by this profile. If an earlier matching rule already names a profile, that one is used instead.",
      );
    },
  },
  "rule-max-resolution": {
    get label() {
      return t("Max resolution");
    },
    get summary() {
      return t("Highest resolution this rule allows.");
    },
    get what() {
      return t(
        "Plays that match this rule never get a release above this resolution. If several matching rules set a limit, the strictest applies.",
      );
    },
  },
  "rule-max-bitrate": {
    get label() {
      return t("Max bitrate");
    },
    get summary() {
      return t("Highest bitrate this rule allows.");
    },
    get what() {
      return t(
        "Plays that match this rule never get a release above this bitrate. If several matching rules set a limit, the strictest applies.",
      );
    },
  },
  "rule-audio": {
    get label() {
      return t("Audio");
    },
    get summary() {
      return t("Whether this rule asks for stereo audio.");
    },
    get what() {
      return t(
        "Stereo limits plays that match the rule to stereo-compatible audio: surround formats are removed from what the device is offered. It does not search for stereo releases. As released leaves the audio unchanged.",
      );
    },
  },
  // ---- Object fields: importing a profile (TRaSH / Profilarr / file) ----------
  "import-what-it-brings": {
    get label() {
      return t("What it brings");
    },
    get summary() {
      return t("What importing this profile adds to Ether.");
    },
    get what() {
      return t(
        "Shows what the imported profile will add to Ether: its resolution range, HDR policy, the qualities it allows and, once previewed, the number of custom formats that come with it.",
      );
    },
  },
  "import-database": {
    get label() {
      return t("Database");
    },
    get summary() {
      return t("The Profilarr database to import profiles from.");
    },
    get what() {
      return t(
        "Chooses the Profilarr database to read profiles from. Ether downloads it from GitHub, so Profilarr itself is not needed.",
      );
    },
  },
  "import-github-repository": {
    get label() {
      return t("GitHub repository");
    },
    get summary() {
      return t("A Profilarr database, for example a fork of Dictionarry's.");
    },
    get what() {
      return t(
        "The address of a Profilarr-format database on GitHub, such as a fork of the Dictionarry database.",
      );
    },
  },
  "import-branch": {
    get label() {
      return t("Branch");
    },
    get summary() {
      return t("The branch of the repository to read.");
    },
    get what() {
      return t("The branch of that repository to read profiles from.");
    },
  },
  "import-check-it": {
    get label() {
      return t("Check it");
    },
    get summary() {
      return t("Checks that the repository can be read before it is added.");
    },
    get what() {
      return t(
        "Reads the repository and branch and reports how many profiles it holds, before the database is added.",
      );
    },
  },
  "import-for-database": {
    get label() {
      return t("For");
    },
    get summary() {
      return t("Either works for both. The guide is written for one.");
    },
    get what() {
      return t(
        "Chooses whether the profile is made for Radarr (movies) or Sonarr (shows). Either works for both; the guide is written for one.",
      );
    },
  },
  "import-for-guide": {
    get label() {
      return t("For");
    },
    get summary() {
      return t("Either works for both. The guide is written for one.");
    },
    get what() {
      return t(
        "Chooses whether the profile is made for Radarr (movies) or Sonarr (shows). Either works for both; the guide is written for one.",
      );
    },
  },
  "import-for-file": {
    get label() {
      return t("For");
    },
    get summary() {
      return t("Either works for both. The guide is written for one.");
    },
    get what() {
      return t(
        "Chooses whether the profile is made for Radarr (movies) or Sonarr (shows). Either works for both; the guide is written for one.",
      );
    },
  },
  "import-profile-json": {
    get label() {
      return t("Profile JSON");
    },
    get summary() {
      return t("A profile file to paste or upload.");
    },
    get what() {
      return t(
        "A Radarr or Sonarr quality profile file in JSON, pasted or uploaded, from TRaSH Guides or anywhere else. Ether turns it into a profile.",
      );
    },
  },
  "import-keep-in-sync": {
    get label() {
      return t("Keep in sync");
    },
    get summary() {
      return t("Updates this profile when the source changes.");
    },
    get what() {
      return t(
        "While on, the guide sync updates this profile and its custom formats in place from the source, and does not make a copy. Turned off, the profile keeps its source details but is no longer updated.",
      );
    },
  },
};
