import type { Explain } from "./index";

/**
 * Cache pages. Stage A1 proof data: seven Cache > Preloading rows carry a tier
 * so the essentials view has something to hide. Stage B completes this file
 * (label and summary only here; `what` and the rest come in stage F).
 */
export const entries: Record<string, Explain> = {
  "warm-detail-pages": {
    label: "Warm detail pages",
    aliases: ["slow start", "instant play", "prefetch", "preload opening", "buffering"],
    config: "cache.detailWarmup",
    summary:
      "Opening a movie or episode prepares its source and opening bytes. Shows warm their On Deck episode when supported.",
    tier: "more",
    what: "When someone opens a movie or episode page, Ether picks the source it would play and downloads the first part of it, so pressing play starts sooner. For shows it warms the episode they are on.",
    impact:
      "Each page opened can cost an indexer search and a small download (the opening window). Counts against the background share of indexer limits. Does nothing when the media cache is switched to no disk cache.",
    bestFor:
      "Households that browse and then play, especially with slow-to-start sources such as Usenet.",
    avoidWhen: "Indexer daily limits are tight, or people browse far more than they play.",
    suggestion: "Leave on.",
    default: "On.",
    related: ["opening-window", "allow-opening-and-resume-warming", "speculative-warming"],
  },
  "prepare-the-next-episode": {
    label: "Prepare the next episode",
    aliases: ["binge", "autoplay", "next ep", "slow next episode", "prefetch"],
    config: "cache.prefetchNextEpisode",
    summary: "Gets the next episode ready while the current one plays.",
    tier: "more",
    what: "Once the current episode passes a set point, Ether finds the next episode and downloads its opening, so the next one starts at once.",
    impact:
      "One search and one download of the next-episode window per episode watched. Counts against the background share of indexer limits.",
    bestFor: "Binge watching shows.",
    avoidWhen: "Viewers mostly watch single episodes.",
    suggestion: "Leave on.",
    default: "On.",
    related: ["prepare-next-episode-at", "next-episode-resume-window"],
  },
  "keep-resume-points-warm": {
    label: "Keep resume points warm",
    aliases: ["resume slow", "continue watching", "resume playback", "partially watched"],
    config: "cache.keepInProgressWarm",
    summary: "Keeps the place where each started title left off ready to play.",
    tier: "more",
    what: "For each movie or episode a viewer has started and paused, Ether keeps the spot where they stopped downloaded and protected from clearing, so Resume starts quickly. Titles nobody has watched for the protection age stop being protected.",
    impact:
      "Uses cache disk, up to the resume protection share of the media budget. Least recently watched titles lose protection first.",
    bestFor: "Households that leave films and shows half-finished.",
    avoidWhen: "The media budget is small and you need the space for other things.",
    suggestion: "Leave on.",
    default: "On.",
    related: ["resume-protection-share", "resume-protection-age", "next-episode-resume-window"],
  },
  "warm-up-new-arrivals": {
    label: "Warm up new arrivals",
    aliases: ["watchlist", "new episodes", "prefetch", "new releases"],
    summary:
      "Fetch the opening minutes as soon as a title becomes available, so it starts quickly.",
    tier: "more",
    what: "When a title on a watchlist becomes playable, or a new episode of a watchlisted show airs, Ether downloads the opening minutes so it starts quickly. It is shared by all viewers following the title.",
    impact:
      "One small download per new arrival. Counts against the background share of indexer limits.",
    bestFor: "Households that use watchlists and want new releases to start at once.",
    avoidWhen: "You do not use watchlists.",
    related: ["warm-detail-pages"],
  },
  "read-ahead-while-playing": {
    label: "Read ahead while playing",
    aliases: ["buffering", "stutter", "slow usenet", "provider slow", "buffer ahead"],
    config: "cache.playbackReadAheadMinutes",
    summary:
      "Keeps the next minutes of whatever is playing downloaded to this cache, so a slow Usenet provider does not make viewers buffer.",
    tier: "more",
    what: "While a Usenet title plays, Ether keeps the next minutes downloaded into the cache ahead of the viewer. This smooths over a slow or uneven provider. Zero turns it off; the highest value is 30 minutes.",
    impact:
      "Uses provider connections and bandwidth ahead of need, and cache disk for the buffered minutes. The user guide says filling the buffer uses at most half of each stream's read-ahead, so raise Usenet read-ahead and buffer fill together.",
    bestFor: "Providers that are slow or uneven, or high-bitrate titles that stall.",
    avoidWhen: "Provider connections are scarce and several people stream at once.",
    suggestion: "Leave at 5 minutes; raise it only if viewers buffer on Usenet titles.",
    default: "5 minutes.",
  },
  "preload-allocation": {
    label: "Preload allocation",
    aliases: ["shelf size", "preload disk", "disk space", "storage share"],
    config: "cache.preloadBudgetBytes",
    summary: "Part of the total budget, not additional storage.",
    tier: "more",
    what: "How much of the media disk budget the preloaded shelf may fill. It is a share of the budget, so it cannot be larger than the media disk budget. If preloading is on, it must be above zero.",
    impact:
      "Disk set aside here is used by whole titles, and so is unavailable for ordinary streamed segments.",
    suggestion:
      "Pick a size that fits a few films or a few seasons of episodes, well inside the media budget.",
    default: "Zero (none).",
    related: ["media-disk-budget", "preload-movies-and-tv", "maximum-preloaded-titles"],
  },
  "selection-strategy": {
    label: "Selection strategy",
    aliases: ["popular", "recent", "smart", "shelf ranking", "what to preload"],
    config: "cache.preloadSource",
    summary: "How Ether picks which titles to keep preloaded on the local shelf.",
    tier: "more",
    what: "Chooses how titles are ranked for the shelf. Popular uses how popular a title is in the catalogue. Recent favours newly released titles. Smart blends what your household watches with catalogue popularity; with no viewing history it falls back to popularity.",
    impact: "Changes which titles are downloaded, not how many.",
    suggestion: "Use smart once the household has some viewing history.",
    default: "Smart.",
    related: ["household-influence", "learn-from", "household-history-window"],
  },

  // ---- Stage B additions: Cache > Preloading ---------------------------------
  "allow-opening-and-resume-warming": {
    label: "Allow opening and resume warming",
    aliases: ["background warming", "prefetch", "prewarm", "cache warming", "slow start"],
    config: "cache.disableSpeculation",
    summary:
      "Lets Ether prepare openings and resume points in the background before anyone presses play.",
    tier: "essential",
    what: "When on, Ether prepares things in the background before anyone presses play: the opening of titles on detail pages, the next episode, resume points and preloaded titles. When off, none of that background preparation happens and Play does all the work when pressed.",
    impact:
      "Background work uses indexer searches and downloads, bandwidth and some cache disk. It always yields to active streams, and shares a limited slice of each indexer's daily allowance; Play is never limited by that slice.",
    bestFor: "Most servers: titles start faster when someone presses play.",
    avoidWhen:
      "Your indexers or provider have tight daily limits, or the connection is slow enough that background downloads compete with streaming.",
    suggestion:
      "Leave on. Turn off only to stop all background fetching, for example while testing.",
    default: "On.",
    related: [
      "warm-detail-pages",
      "prepare-the-next-episode",
      "keep-resume-points-warm",
      "preload-movies-and-tv",
      "speculative-warming",
    ],
  },
  "opening-window": {
    label: "Opening window",
    aliases: ["warm size", "prefetch size", "mib", "opening bytes"],
    config: "cache.detailBytes",
    summary: "How many MiB of a title's opening Ether warms for detail pages.",
    tier: "more",
    what: "Sets how much of the start of a title is downloaded when a detail page is warmed. Left unset, Ether warms about 40 seconds of the source, up to 256 MiB. You can set 2 to 64 MiB.",
    impact:
      "Larger windows use more bandwidth and cache disk for every page opened. Startup still depends on the source and the player. A window is never more than a tenth of the media budget.",
    suggestion: "Leave at the automatic value unless starts are slow on a fast connection.",
    default: "Automatic: about 40 seconds of the source, capped at 256 MiB.",
    related: ["warm-detail-pages", "media-disk-budget"],
  },
  "next-episode-resume-window": {
    label: "Next episode / resume window",
    aliases: ["prefetch size", "warm size", "resume bytes", "mib"],
    config: "cache.prefetchBytes",
    summary: "How much of the next episode or resume point Ether warms ahead of time.",
    tier: "more",
    what: "How much of the start of the next episode, or of a resume point, Ether downloads ahead of time. This is the amount pulled each time one of those is prepared.",
    impact:
      "Larger values use more bandwidth and cache disk per prepared title. A window is never more than a tenth of the media budget. Zero stops next-episode warming.",
    suggestion: "Leave at the default of 64 MiB.",
    default: "64 MiB.",
    related: ["prepare-the-next-episode", "keep-resume-points-warm", "prepare-next-episode-at"],
  },
  "prepare-next-episode-at": {
    label: "Prepare next episode at",
    aliases: ["next episode timing", "80 percent", "autoplay timing", "binge"],
    config: "cache.nextEpisodeAt",
    summary: "How far through the current episode Ether starts getting the next one ready.",
    tier: "more",
    what: "Ether starts getting the next episode ready when playback of the current one passes this fraction of its length. Anything outside 0 to 1 falls back to 80%.",
    impact:
      "Earlier means the next episode is ready sooner but is fetched even if the viewer stops; later saves downloads but may not finish before the credits end.",
    suggestion: "Leave at 80%.",
    default: "80% through the episode.",
    related: ["prepare-the-next-episode"],
  },
  "preload-movies-and-tv": {
    label: "Preload movies & TV",
    aliases: ["download ahead", "local copy", "offline", "download whole", "shelf"],
    config: "cache.preloadEnabled",
    summary: "Downloads whole movies and episodes to local disk so chosen titles play from there.",
    tier: "essential",
    what: "Ether downloads whole movies and episodes it expects people to watch and keeps them on local disk, so they play from there with no wait. It ranks candidates and fills a shelf up to the preload allocation.",
    impact:
      "Heavy on bandwidth and disk: whole titles are downloaded in the background, using up to the preload allocation. It pauses while anyone is streaming unless you allow otherwise, and respects the speed cap and free-space reserve. It never writes watch history.",
    bestFor: "Servers with spare disk and a plentiful connection where instant starts matter.",
    avoidWhen:
      "Disk is tight, the connection is metered, or the media cache is set to no disk cache.",
    suggestion:
      "Leave off unless you have set aside disk for it. If you turn it on, give it an allocation inside the media budget.",
    default: "Off.",
    related: [
      "preload-allocation",
      "maximum-preloaded-titles",
      "preload-speed",
      "keep-disk-space-free",
      "preload-during-playback",
    ],
  },
  "keep-warm": {
    label: "Keep warm",
    aliases: ["pin", "pinned titles", "favorites", "always ready"],
    config: "cache.keepWarmTitles",
    summary:
      "Titles you pinned to keep warm; their next episodes come first and use your cache budget.",
    tier: "more",
    what: "A list of up to 200 titles you pinned. Ether keeps these downloaded; for shows, the next episodes come first. They take priority over the automatic shelf.",
    impact: "Uses cache disk and bandwidth for the pinned titles, within the media budget.",
    bestFor:
      "Titles you know will be watched soon, such as a show the household is part way through.",
    default: "No titles.",
  },
  "speculative-warming": {
    label: "Speculative warming",
    aliases: ["guess", "likely plays", "prefetch", "pinned only"],
    config: "cache.speculativeWarming",
    summary:
      "Warms other likely plays when cache space is available; off limits it to pins, watchlists and current viewing.",
    tier: "more",
    what: "When on, Ether also warms other titles it thinks are likely to be played. When off, automatic warming is limited to recent viewing, watchlist events and titles you pinned; next-episode warming still works.",
    impact: "Off reduces background downloads and indexer use; on spends more to guess ahead.",
    suggestion:
      "Leave on if you have spare bandwidth; turn off if background activity is a problem.",
    default: "On.",
    related: ["allow-opening-and-resume-warming", "keep-warm", "preload-movies-and-tv"],
  },
  "include-in-your-shelf": {
    label: "Include in your shelf",
    aliases: ["movies or tv", "shelf content", "episodes only"],
    config: "cache.preloadContent",
    summary: "Whether the preloaded shelf holds movies, TV episodes or both.",
    tier: "more",
    what: "Chooses whether the preloaded shelf holds movies, TV episodes or both.",
    suggestion:
      "Pick the type your household watches most, so the allocation is not spent on the other.",
    default: "Both movies and TV.",
    related: ["preload-movies-and-tv"],
  },
  "household-influence": {
    label: "Household influence",
    aliases: ["popularity", "what we watch", "personalised", "taste"],
    config: "cache.preloadHouseholdWeight",
    summary: "How strongly what your household watches steers which titles get preloaded.",
    tier: "more",
    what: "A value from 0 to 100 for how much what the household watches counts against catalogue popularity when ranking titles. It has no effect on popular or recent strategies.",
    suggestion: "Leave at 65; raise it if the shelf keeps holding titles nobody watches.",
    default: "65.",
    related: ["selection-strategy", "learn-from"],
  },
  "learn-from": {
    label: "Learn from",
    aliases: ["plex home", "shared viewers", "whose history", "viewing history"],
    config: "cache.preloadHouseholdScope",
    summary:
      "Whose viewing guides the shelf: the owner and Plex Home members, or all active shared viewers.",
    tier: "more",
    what: "Chooses whose viewing guides the shelf: the owner and Plex Home members, or all active shared viewers.",
    default: "The owner and Plex Home members.",
    related: ["selection-strategy", "household-influence"],
  },
  "episode-window-per-show": {
    label: "Episode window per show",
    aliases: ["episodes ahead", "binge", "per show", "next episodes"],
    config: "cache.preloadEpisodesAhead",
    summary: "How many episodes ahead of each viewer's position Ether keeps preloaded per show.",
    tier: "more",
    what: "How many episodes ahead of each viewer's position Ether keeps preloaded for each show. You can set up to 24.",
    impact: "Larger windows keep more episodes per show and use the allocation faster.",
    suggestion: "Leave at 3 unless people watch several episodes a night.",
    default: "3 episodes.",
    related: ["preload-allocation", "maximum-preloaded-titles"],
  },
  "household-history-window": {
    label: "Household history window",
    aliases: ["history days", "viewing history", "lookback"],
    config: "cache.preloadHistoryDays",
    summary: "How many days of viewing history the shelf learns from.",
    tier: "more",
    what: "How many days of viewing history the shelf learns from, up to 730. Recent viewing counts more than older viewing.",
    default: "90 days.",
    related: ["selection-strategy", "household-influence"],
  },
  "maximum-preloaded-titles": {
    label: "Maximum preloaded titles",
    aliases: ["shelf limit", "title count", "max titles"],
    config: "cache.preloadMaxTitles",
    summary: "The most titles the shelf holds; the allocation still limits how many fit.",
    tier: "more",
    what: "The most titles the shelf may hold, up to 5000. The preload allocation can still fill first.",
    default: "200 titles.",
    related: ["preload-allocation"],
  },
  "preload-speed": {
    label: "Preload speed",
    aliases: ["download speed", "bandwidth cap", "throttle", "mib per second"],
    config: "cache.preloadRateMiB",
    summary: "Caps the average preloading download rate; zero removes the cap.",
    tier: "more",
    what: "Caps the average download rate for preloading, in MiB per second. Zero removes the cap.",
    impact:
      "A cap keeps preloading from using the whole connection. A low cap makes the shelf fill slowly.",
    suggestion: "Set a cap if preloading slows other devices on the network.",
    default: "No cap.",
    related: ["preload-movies-and-tv", "preload-during-playback"],
  },
  "keep-disk-space-free": {
    label: "Keep disk space free",
    aliases: ["disk full", "free space", "reserve", "low disk"],
    config: "cache.preloadMinFreeBytes",
    summary:
      "Preloading waits when free disk falls below this reserve; zero uses the 5 GiB default.",
    tier: "more",
    what: "Preloading waits whenever free disk space is lower than this reserve. Zero uses the 5 GiB default.",
    impact:
      "A larger reserve leaves more room for other things on the disk but may stop preloading earlier.",
    default: "5 GiB.",
    related: ["preload-movies-and-tv", "media-disk-budget"],
  },
  "preload-during-playback": {
    label: "Preload during playback",
    aliases: ["bandwidth during streaming", "pause preload", "concurrent downloads", "buffering"],
    config: "cache.preloadDuringPlayback",
    summary: "Lets whole-title preloading continue while viewers are streaming.",
    tier: "more",
    what: "When off, whole-title preloading pauses while anyone is streaming. When on, it continues alongside playback.",
    impact:
      "On shares bandwidth between preloading and viewers, which can cause buffering on a slow connection.",
    suggestion: "Leave off unless your connection has plenty of spare capacity.",
    default: "Off.",
    related: ["preload-speed", "preload-movies-and-tv"],
  },

  // ---- Cache > Artwork --------------------------------------------------------
  "artwork-budget": {
    label: "Artwork budget",
    aliases: ["image cache", "posters", "thumbnails", "disk space"],
    summary: "Whether the artwork cache sizes itself or stays within a fixed size.",
    tier: "essential",
    what: "Automatic sizes the artwork cache for you: about a tenth of the usable disk space, between 1 GiB and 10 GiB. Fixed size holds it to a size you choose.",
    impact:
      "Artwork shares disk with the media cache. A small fixed size means posters are fetched again more often.",
    suggestion: "Leave on automatic.",
    default: "Automatic.",
    related: ["artwork-fixed-budget"],
  },
  "artwork-fixed-budget": {
    label: "Fixed size",
    aliases: ["image cache size", "poster cache", "posters", "disk space"],
    summary: "The size limit for the artwork cache when it is not automatic.",
    what: "The size limit for the artwork cache when it is not automatic.",
    impact: "Kept artwork can end up over the limit; the page then warns you.",
    related: ["artwork-budget"],
  },

  // ---- Edit cache policy drawer (global config; drawer has no view bar, so no tier is applied) ----
  "media-disk-budget": {
    label: "Media disk budget",
    aliases: ["cache size", "disk full", "disk space", "storage limit", "cache limit"],
    config: "cache.budgetBytes",
    summary: "How much disk the media cache may use; zero allows unlimited space.",
    what: "The most disk the media cache may use for streamed segments, warmed openings and preloaded titles. At the limit, the oldest unprotected segments are removed first. Zero means no limit. Whatever you set, Ether also keeps at least 10 GiB or 5% of the volume free, whichever is smaller.",
    impact:
      "A bigger budget keeps more watched content for replays and fewer re-downloads; a smaller one frees disk. Streams in progress and pinned titles are never removed to make room.",
    suggestion: "Leave at 50 GiB unless disk is tight or you want a bigger shelf.",
    default: "50 GiB.",
    related: ["preload-allocation", "retention-strategy", "expire-after-inactivity"],
  },
  "release-library-limit": {
    label: "Release library limit",
    aliases: ["nzb storage", "saved nzbs", "torrent records", "disk space"],
    config: "cache.libraryBudgetBytes",
    summary: "Shared limit for saved NZBs and torrent records; zero means no limit.",
    what: "Limits the disk used by the saved NZBs and torrent records Ether keeps so releases need not be fetched again. When full, releases never replayed leave first. Zero means no limit.",
    default: "No limit.",
    related: ["media-disk-budget"],
  },
  "retention-strategy": {
    label: "Retention strategy",
    aliases: ["cache policy", "disk cache", "replay", "keep streamed", "eviction"],
    config: "cache.mode",
    summary:
      "Whether streamed media is kept on disk at all, and whether repeat watches are favoured.",
    what: "No disk cache stores no streamed segments on disk. Keep what is streamed holds fetched segments and removes the oldest when space is needed. Favour repeat watches does the same and also keeps repeat plays longer.",
    impact:
      "No disk cache also stops background warming and preloading; titles are fetched fresh each play.",
    suggestion:
      "Use Keep what is streamed for most homes; use Favour repeat watches if people rewatch titles.",
    default: "Keep what is streamed.",
    related: ["replay-credit", "expire-after-inactivity", "media-disk-budget"],
  },
  "expire-after-inactivity": {
    label: "Expire after inactivity",
    aliases: ["cache expiry", "ttl", "cleanup", "old cache", "disk full"],
    config: "cache.retentionDays",
    summary:
      "Days since last use before cached bytes expire; zero keeps them until space is needed.",
    what: "Cached media bytes unused for this many days are removed, up to 3650. Zero keeps them until the space is needed. The same number of days also decides when unused rendered posters are cleared from the artwork cache.",
    default: "Zero: keep until space is needed.",
    related: ["retention-strategy", "media-disk-budget"],
  },
  "replay-credit": {
    label: "Replay credit",
    aliases: ["rewatch", "repeat watches", "adaptive", "retention hours"],
    config: "cache.replayBoostHours",
    summary: "Extra hours of recency that repeat plays earn in adaptive mode.",
    what: "In Favour repeat watches, each replay of a title earns this many hours of extra retention, counting up to eight replays, and only for titles played in the last 30 days. You can set up to 720.",
    default: "Zero: no replay credit.",
    related: ["retention-strategy"],
  },
  "resume-protection-share": {
    label: "Resume protection share",
    aliases: ["continue watching", "protected cache", "partial watches", "eviction"],
    config: "cache.inProgressPinPercent",
    summary: "Largest share of the budget held for releases people are part-way through.",
    what: "The largest share of the media budget that part-watched titles may hold protected from clearing, from 1 to 100. When over, the least recently watched lose protection first.",
    suggestion: "Leave at 50%.",
    default: "50%.",
    related: ["keep-resume-points-warm", "resume-protection-age", "media-disk-budget"],
  },
  "resume-protection-age": {
    label: "Resume protection age",
    aliases: ["abandoned", "stale resume", "protection expiry", "unwatched"],
    config: "cache.inProgressPinMaxAge",
    summary: "How long an abandoned title keeps its resume pin.",
    what: "How long a part-watched title nobody has watched keeps its protection from clearing. Zero uses the default.",
    suggestion: "Leave at 30 days.",
    default: "30 days.",
    related: ["keep-resume-points-warm", "resume-protection-share"],
  },

  // ---- Per-library object fields (Cache > Overview "Library caches") ----------
  "library-cache-space-used": {
    label: "Space used",
    summary: "How much disk this library's cached files use.",
    what: "Shows how many bytes this library's downloaded files use on disk and how many files that is. These are files the plugin downloaded for quick opening, such as disc images, and they are separate from streamed media segments.",
    impact:
      "Read-only. The files count toward the shared pool for plugin libraries, which is 10 GiB by default. A cap you have set replaces that figure, and the pool also shrinks when the disk is nearly full, so it can be smaller. When the plugin cache shares the media cache, the media cache budget applies instead.",
    related: ["library-cache-keep-at-most", "media-disk-budget"],
  },
  "library-cache-keep-at-most": {
    label: "Keep at most",
    summary:
      "Most cached files kept for this library; zero uses the plugin's default or the media budget.",
    what: "Sets the most disk this library's downloaded files may use. When it is full, the least recently opened files are removed to make room; files being read and active downloads are never removed for it. Zero uses the built-in 2 GiB per library, or the media cache budget when the plugin cache shares the media volume.",
    impact:
      "A smaller limit saves disk but means files are downloaded again more often. All libraries also share one pool, so the pool can force removals before this limit is reached.",
    default: "Zero: 2 GiB per library, or the media cache budget when shared with it.",
    related: ["library-cache-forget-after", "media-disk-budget"],
  },
  "library-cache-forget-after": {
    label: "Forget files after",
    summary:
      "Days before this library's unused cached files are removed; zero keeps them until space is needed.",
    what: "Sets how many days a downloaded file is kept after it was fetched. Once older, it is removed the next time the cache is swept or space is needed. Zero keeps files until space is needed. Unfinished downloads are dropped after at most 24 hours, or sooner if this is shorter.",
    impact: "Shorter times free disk sooner but make Ether fetch the file again.",
    default: "Zero: keep until space is needed.",
    related: ["library-cache-keep-at-most"],
  },
  "library-cache-cached-files": {
    label: "Cached files",
    summary: "Clear this library's old cached files, or delete all of them.",
    what: "Clear old files runs the cleanup now: it removes files past the forget time and the least recently opened files until the library is under its limit, but never files being read. Delete all removes this library's downloaded files after you confirm; files the plugin has marked to keep, or that are in use, may be left in place.",
    impact:
      "Deleted files are downloaded again the next time they are needed, using bandwidth and slowing that open.",
    avoidWhen: "Someone is using the library's files and you do not want them re-fetched.",
  },
};
