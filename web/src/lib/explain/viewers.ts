import type { Explain } from "./index";

/**
 * Viewers pages (stage B8). Every row except the three "Personal touches"
 * fields edits one viewer (or one indexer / one child profile), so those are
 * object fields: a key and a summary, no tier, no index row, no config path.
 * The subtitle-appearance rows are the household record, not server config.
 */
export const entries: Record<string, Explain> = {
  // ---- Viewers > Personal touches (server-wide, config `personalize`) ---------
  microReasons: {
    label: "Match and finish time on details",
    config: "personalize.microReasons",
    summary: "Shows “96% Match · Ends at 10:45 PM” on a title's detail page.",
    tier: "essential",
    aliases: ["match percent", "ends at", "finish time", "eta", "percentage match"],
    what: "Adds a short line to the top of a movie or episode's description in Plex, such as “96% Match · Ends at 10:45 PM”. It can include how well the title fits that viewer's taste, a reason it was picked, and the time it would finish if started now. It appears only on a single title's detail page, never in lists.",
    impact:
      "Cheap: it adds one line of text to a detail page. It changes what viewers read, not what plays.",
    bestFor: "Households whose viewers pick a title by whether it fits the evening.",
    avoidWhen: "You want Plex's own plain descriptions, with nothing added to them.",
    suggestion: "Leave on.",
    default: "On.",
    related: ["clockFormat", "sessionIntent"],
    example:
      "A viewer opens a two-hour film at 8:45 PM and sees “Ends at 10:45 PM” above the description.",
  },
  sessionIntent: {
    label: "Adapt Home to tonight's browsing",
    config: "personalize.sessionIntent",
    summary: "Titles a viewer opened but didn't play steer the rows they see next.",
    tier: "essential",
    aliases: ["recommendations", "personalised home", "browsing history", "for you"],
    what: "Ether notes which titles a viewer opened tonight without playing them, and uses that to change the rows on that viewer's Home. Lists and Home pages never count as an open; only a single title's detail page does.",
    impact:
      "Changes the order and choice of Home rows for each viewer as they browse. No extra transcoding or downloads.",
    bestFor: "Viewers who browse a lot before choosing.",
    avoidWhen: "You want Home to stay the same all evening, however much a viewer browses.",
    suggestion: "Leave on.",
    default: "On.",
    related: ["microReasons"],
  },
  clockFormat: {
    label: "Finish time format",
    config: "personalize.clockFormat",
    summary: "Whether finish times show in 12-hour or 24-hour form, or follow the language.",
    tier: "more",
    aliases: ["12 hour", "24 hour", "am pm", "time format", "ends at"],
    what: "Sets how the finish time on a title's detail page is written: 12-hour (10:45 PM) or 24-hour (22:45). Left on the language setting, Ether follows the catalogue language: a plain language such as en-US gives 12-hour, and regional languages such as en-GB or de-DE give 24-hour, except in regions that conventionally use a 12-hour clock (for example US, Canada, Australia, India).",
    impact: "Display only.",
    bestFor:
      "Setting it by hand when the catalogue language does not match how your household reads the clock.",
    suggestion:
      "Leave on the language setting unless the finish time is written in the wrong style.",
    default: "Follows the catalogue language.",
    related: ["microReasons"],
  },

  // ---- Subtitle appearance (household record; the fields file renders it) ------
  size: {
    label: "Size",
    summary: "How large subtitles are drawn.",
    tier: "more",
    aliases: ["font size", "text size", "subs", "caption size"],
    what: "Sets how large subtitles are drawn in Silo apps: small, medium or large. Stored with the viewer's other track preferences and passed to Silo apps; the server never draws subtitles with it. An empty record leaves each app's own subtitle styling.",
    impact: "Display only; no server load.",
    default:
      "Large when you first set it in the console; until a style is saved, each app uses its own.",
    related: ["text-colour", "background", "position"],
  },
  "text-colour": {
    label: "Text colour",
    summary: "The subtitle text colour, as a hex value such as #ffffff.",
    tier: "more",
    aliases: ["font colour", "subs", "caption colour", "hex", "color"],
    what: "Sets the colour of subtitle text in Silo apps, as a hex value such as #ffffff. Only #rgb and #rrggbb forms are accepted. Stored with the viewer's other track preferences and passed to Silo apps; the server never draws subtitles with it. An empty record leaves each app's own subtitle styling.",
    impact: "Display only; no server load.",
    default:
      "White (#ffffff) when you first set it in the console; until a style is saved, each app uses its own.",
    related: ["size", "background", "position"],
  },
  background: {
    label: "Background",
    summary: "The backdrop behind subtitle text.",
    tier: "more",
    aliases: ["subtitle box", "caption backdrop", "subs", "readability"],
    what: "Sets the backdrop behind subtitle text in Silo apps: none, shadow, box or outline, with its own colour (black by default) and opacity (75% by default). Stored with the viewer's other track preferences and passed to Silo apps; the server never draws subtitles with it. An empty record leaves each app's own subtitle styling.",
    impact: "Display only; no server load.",
    default:
      "A black box at 75% opacity when you first set it in the console; until a style is saved, each app uses its own.",
    related: ["size", "text-colour", "position"],
  },
  position: {
    label: "Position",
    summary: "Where subtitles sit on the screen.",
    tier: "more",
    aliases: ["subs", "caption placement", "top", "bottom", "move subtitles"],
    what: "Sets where subtitles sit on the screen in Silo apps: top, center or bottom. Stored with the viewer's other track preferences and passed to Silo apps; the server never draws subtitles with it. An empty record leaves each app's own subtitle styling.",
    impact: "Display only; no server load.",
    default:
      "Bottom when you first set it in the console; until a style is saved, each app uses its own.",
    related: ["size", "text-colour", "background"],
  },

  // ---- One viewer: access (object fields) --------------------------------------
  "viewer-all-libraries": {
    label: "All libraries",
    summary: "Lets this viewer open every library, including ones added later.",
    what: "When on, this viewer can open every library on the server, including libraries you add later. When off, you pick the libraries they can see, and new libraries stay hidden from them until you add them.",
    impact: "Controls what this viewer sees; no effect on server load.",
    bestFor: "Adults who may see everything.",
    avoidWhen: "A child or guest should only see a fixed set of libraries.",
    suggestion:
      "Turn off for children and guests, then choose their libraries by hand, so a library added later stays hidden.",
    default: "On: all libraries.",
    related: ["viewer-content-rating-limit"],
  },
  "viewer-access-preset": {
    label: "Start from a preset",
    summary: "Fills this viewer's limits from a ready-made profile you can then adjust.",
    what: "Fills in this viewer's parental controls, playback restrictions and allowed times with a ready-made kids profile (preschool, kids or teens). Each sets a rating limit (TV-Y, PG or PG-13), a bedtime (7 PM, 8 PM or 10 PM, waking at 6 AM) and blocked keywords for adult content. You can change any value afterwards; nothing is saved until you save.",
    impact: "Replaces the values you already set for this viewer, so check before you save.",
    bestFor: "Setting up a child's account quickly.",
    avoidWhen: "The viewer already has limits you want to keep.",
    suggestion: "Pick the age that matches the child, then review the filled-in values and save.",
    related: [
      "viewer-content-rating-limit",
      "viewer-bedtime",
      "viewer-blocked-keywords",
      "viewer-can-choose-release",
    ],
  },
  "viewer-content-rating-limit": {
    label: "Content rating limit",
    summary: "Hides titles above this age level, and unrated titles, from this viewer.",
    what: "Sets the highest age level this viewer may see. Ether compares age levels, not individual labels, so films, TV and other countries' ratings at the same level count together. A cap shows everything at or below its level and always hides titles with no rating.",
    impact:
      "Hides titles from this viewer's libraries, searches and recommendations. Also stops them choosing a copy of a title in Plex unless you allow it.",
    bestFor: "Children and anyone who should not see mature titles.",
    avoidWhen:
      "A viewer should see unrated titles: the cap cannot show them. Use catalogue rules for that.",
    suggestion:
      "Pick the level that matches the viewer's age, for example Parental guidance for young children.",
    default: "No limit.",
    related: ["viewer-catalogue-rules", "viewer-can-choose-release", "viewer-blocked-genres"],
  },
  "viewer-blocked-genres": {
    label: "Blocked genres",
    summary: "Genres hidden from this viewer, comma-separated.",
    what: "Titles tagged with any of these genres are hidden from this viewer. Names are matched ignoring upper and lower case, so they must match the genre names Ether shows.",
    impact: "Hides titles for this viewer only.",
    bestFor: "Cutting out a genre such as Horror without lowering the rating limit.",
    suggestion:
      "Use together with a rating limit for children; list genres as they appear on a title.",
    default: "None blocked.",
    related: ["viewer-blocked-keywords", "viewer-content-rating-limit"],
  },
  "viewer-blocked-keywords": {
    label: "Blocked keywords",
    summary: "TMDB keywords whose titles are hidden from this viewer, comma-separated.",
    what: "Titles tagged with any of these TMDB keywords are hidden from this viewer. Names are matched ignoring upper and lower case.",
    impact: "Hides titles for this viewer only.",
    bestFor: "Blocking a theme that a genre or rating does not catch.",
    suggestion:
      "The kids presets block the keywords “pornography” and “erotic movie”; keep them when you add your own.",
    default: "None blocked, unless a preset added some.",
    related: ["viewer-blocked-genres", "viewer-access-preset"],
  },
  "viewer-can-choose-release": {
    label: "Can choose a release",
    summary: "Whether this viewer may pick a specific copy of a movie or episode in Plex.",
    what: "Decides whether this viewer can pick a specific copy of a movie or episode in Plex, instead of letting Ether choose. Default follows a rule: the owner, and viewers with no viewing restrictions, can choose; a viewer with a rating limit, blocked genres, allowed times or limited libraries cannot. Allow or Block overrides that.",
    impact:
      "A chosen copy can be a poor match for the viewer's connection or device, so more streams may need converting.",
    bestFor:
      "Allow: a restricted viewer who still needs to fix a bad copy. Block: an unrestricted viewer who keeps picking copies that stall.",
    suggestion: "Leave on Default.",
    default: "Default.",
    related: ["viewer-content-rating-limit", "viewer-max-bitrate"],
  },
  "viewer-stream-limit": {
    label: "Streams at once",
    summary: "How many streams this viewer can play at the same time; 0 uses the server default.",
    what: "Sets how many streams this viewer can have playing at the same moment. Past the limit, new playback is refused. 0 uses the server default (2 unless you changed it).",
    impact:
      "Each stream uses bandwidth and, when converted, processor or graphics-card time, so a limit protects the server from one account using all of it.",
    bestFor: "Shared accounts, or viewers on a weak connection.",
    suggestion:
      "Leave at 0 to follow the server default; raise it only for a household account that really plays on several screens.",
    default: "0, which follows the server default.",
    related: ["viewer-max-bitrate"],
  },
  "viewer-local-network-only": {
    label: "Local network only",
    summary: "This viewer can only play from the local network.",
    what: "When on, this viewer can play only from your home network. Ether decides by where the Plex request comes from: a request from outside the home network is refused.",
    impact: "No cost. The viewer cannot play away from home.",
    bestFor: "Children, or an account that should never stream outside the house.",
    avoidWhen: "The viewer travels or watches from a phone away from home.",
    default: "Off.",
    related: ["viewer-max-bitrate"],
  },
  "no-video-transcoding": {
    label: "No video transcoding",
    summary: "Plays this viewer's video only as it is, never converting the picture.",
    what: "Ether plays this viewer's video only as it is (direct play, or repackaging with no picture conversion). It picks a copy their device can play, and refuses playback rather than convert the picture. Audio can still be converted, and Live TV is unaffected. It wins over the app setting that always converts video.",
    impact:
      "Saves processor and graphics-card time. A viewer whose device cannot play any available copy gets an error instead of a converted stream.",
    bestFor: "Viewers on devices that play most formats, on a server with limited transcoding.",
    avoidWhen:
      "The viewer's device is limited (for example an older TV): playback may fail where converting would have worked.",
    default: "Off.",
    related: ["no-download-transcoding", "viewer-max-bitrate"],
  },
  downloads: {
    label: "Downloads",
    summary: "Whether this viewer may download titles to keep on a device.",
    what: "Allows or blocks offline downloads for this viewer, or follows the server setting. Allow and Block override the server and plex.tv share settings, but only while downloads are turned on for the whole server.",
    impact: "Downloads use disk on the viewer's device and server time to prepare the file.",
    bestFor: "Allow: a viewer who travels. Block: a viewer who should only stream.",
    default: "Server default.",
    related: ["download-limit", "download-max-height", "no-download-transcoding"],
  },
  "no-download-transcoding": {
    label: "No converting for downloads",
    summary: "Downloads for this viewer are delivered as they are, without converting them.",
    what: "A download for this viewer uses only a copy whose video needs no conversion at the chosen quality, or is not made at all. It is separate from the playback switch: either can be on without the other.",
    impact: "Saves server time when a download is prepared.",
    bestFor: "Servers with little processing power.",
    default: "Off.",
    related: ["no-video-transcoding", "downloads", "download-max-height"],
  },
  "download-limit": {
    label: "Download limit",
    summary: "How much this viewer can download, in titles or data, per day or per month.",
    what: "Limits how much this viewer can download: a number of titles or a number of gigabytes, per day or per month. Server default follows the download settings under Apps; No limit removes the cap for this viewer.",
    impact: "Caps disk and server time spent on this viewer's downloads.",
    bestFor: "Viewers who could fill a phone or use up shared bandwidth.",
    default: "Server default.",
    related: ["downloads", "download-max-height"],
  },
  "download-max-height": {
    label: "Highest download quality",
    summary: "The tallest picture this viewer's downloads are allowed to have.",
    what: "Caps the picture height of this viewer's downloads, below the server's own download cap. It affects downloads only: use a quality rule to limit streaming.",
    impact: "A lower cap makes smaller files, which saves device storage and bandwidth.",
    bestFor: "Phones and tablets with little storage.",
    default: "Server default.",
    related: ["downloads", "download-limit", "no-download-transcoding"],
  },
  "viewer-max-bitrate": {
    label: "Maximum bitrate",
    summary: "Caps this viewer's streams, in kbps; 0 uses the server default.",
    what: "Caps the bitrate of this viewer's streams, in kbps (1,000 kbps is 1 Mbps). Ether picks or converts a copy to fit under it, and the lowest of this, the server's remote cap and the device's own limit applies. 0 uses the server default.",
    impact:
      "A lower cap saves bandwidth but lowers picture quality, and may need converting when the best copy is above the cap.",
    bestFor: "A viewer on a slow or metered connection.",
    suggestion: "Leave at 0 unless this viewer's connection cannot keep up.",
    default: "0, which follows the server default.",
    related: ["viewer-local-network-only", "no-video-transcoding", "viewer-stream-limit"],
  },
  "viewer-bedtime": {
    label: "Bedtime",
    summary: "Pauses this viewer's playback from bedtime until wake time.",
    what: "Stops this viewer starting new playback between bedtime and wake time. Whatever is playing at bedtime finishes; the next play is refused with a message giving the time playback is allowed again. The owner is never limited. Turning it on starts at 8 PM to 6 AM and replaces any old hour-by-hour schedule.",
    impact: "No server cost. The viewer cannot start a new title during the quiet hours.",
    bestFor: "Children.",
    suggestion: "Use the preset for the child's age, or 20:00 to 06:00 for a school-age child.",
    default: "Off.",
    related: [
      "viewer-bedtime-starts",
      "viewer-wake-time",
      "viewer-days",
      "viewer-time-zone",
      "viewer-access-preset",
    ],
  },
  "viewer-allowed-times": {
    label: "Allowed times",
    summary: "Hours when playback is allowed; outside them it pauses after the current item.",
    what: "A list of the hours of the day when this viewer may play, from an older hour-by-hour schedule. It appears only while bedtime is off and such a schedule exists. Outside those hours new playback is refused; what is already playing finishes. Turning bedtime on replaces this schedule.",
    impact: "No server cost.",
    suggestion: "Replace it with a bedtime, which is simpler to read and edit.",
    related: ["viewer-bedtime", "viewer-time-zone"],
  },
  "viewer-bedtime-starts": {
    label: "Bedtime starts",
    summary: "When this viewer's playback stops for the night.",
    what: "The time of day when new playback stops for this viewer. What is already playing is allowed to finish.",
    default: "20:00 when you turn bedtime on.",
    related: ["viewer-bedtime", "viewer-wake-time", "viewer-days", "viewer-time-zone"],
  },
  "viewer-wake-time": {
    label: "Wake time",
    summary: "When this viewer may play again after bedtime.",
    what: "The time of day when this viewer may start playback again after bedtime. If it is left empty, Ether uses 06:00.",
    default: "06:00.",
    related: ["viewer-bedtime", "viewer-bedtime-starts", "viewer-time-zone"],
  },
  "viewer-days": {
    label: "Days",
    summary: "The days of the week the bedtime rule applies.",
    what: "Picks the days bedtime starts. With no days selected it applies every day. The day is the one bedtime starts on, so a Friday bedtime runs into Saturday morning.",
    default: "Every day.",
    related: ["viewer-bedtime", "viewer-bedtime-starts"],
  },
  "viewer-time-zone": {
    label: "Time zone",
    summary: "The time zone used for this viewer's bedtime; empty uses the server's.",
    what: "The time zone that bedtime and wake time are read in. Empty uses the server's own time zone.",
    bestFor: "A viewer in a different time zone from the server.",
    default: "The server's time zone.",
    related: ["viewer-bedtime", "viewer-bedtime-starts", "viewer-wake-time"],
  },

  // ---- One viewer: playback, catalogue and imports (object fields) -------------
  "viewer-recommendation-languages": {
    label: "Preferred original languages",
    summary: "Original languages this viewer's recommendations lean towards.",
    what: "Titles filmed in these original languages can rank higher in this viewer's recommendations. Titles in other languages stay eligible, so nothing is hidden.",
    bestFor: "A viewer who likes, for example, Korean or Spanish productions.",
    avoidWhen: "You want to hide titles: use catalogue rules for that.",
    default: "None chosen.",
    related: ["viewer-catalogue-rules"],
  },
  "viewer-catalogue-rules": {
    label: "Catalogue rules",
    summary: "Opens the rules that hide or show titles for this viewer.",
    what: "Opens this viewer's catalogue rules, which decide which titles they can see (for example by rating, genre or language). Whether they follow the household rules or their own is chosen inside.",
    impact:
      "Hides or shows titles for this viewer. If saved rules cannot be read, titles stay hidden until you fix or remove them.",
    related: [
      "viewer-catalogue-rules-mode",
      "viewer-content-rating-limit",
      "viewer-blocked-genres",
    ],
  },
  "viewer-catalogue-rules-mode": {
    label: "Catalogue rules",
    summary: "Whether this viewer follows the household rules or has their own.",
    what: "Chooses where this viewer's catalogue rules come from. Use global rules: the same rules as everyone else. Own rule set: a copy of the household rules that you can edit for this viewer only. Exempt from selected rules: the household rules apply except the ones you tick.",
    bestFor:
      "Own rule set: a viewer who needs rules unlike the rest. Exempt: an adult who should skip a rule meant for children.",
    default: "Use global rules.",
    related: ["viewer-catalogue-rules"],
  },
  "viewer-import-plex-server": {
    label: "Server",
    summary: "The Plex Media Server to read this viewer's history from.",
    what: "Chooses the Plex Media Server to read this viewer's watched marks, ratings and resume points from, for a one-time import. Nothing is imported until you preview and confirm.",
    impact:
      "Ether reads the source server while it scans, which can take a while on a large library.",
    related: ["viewer-import-plex-token"],
  },
  "viewer-import-plex-token": {
    label: "Source viewer’s Plex token",
    summary:
      "That viewer's access token on the source server, used for the preview and not stored.",
    what: "The token of the viewer on the source server, used to read that viewer's history. It is used for the preview and is not stored.",
    related: ["viewer-import-plex-server"],
  },
  "viewer-import-csv-service": {
    label: "Service",
    summary: "Which service the exported CSV file came from.",
    what: "Says which service the exported CSV file came from, Letterboxd or Trakt, so Ether reads its columns correctly. Changing it clears the current preview.",
    related: ["viewer-import-csv-contents"],
  },
  "viewer-import-csv-contents": {
    label: "Contents",
    summary: "What the CSV file holds, such as history or ratings.",
    what: "Says what the CSV file holds: history, ratings or a watchlist. Ether reads the file as that kind. Changing it clears the current preview.",
    related: ["viewer-import-csv-service"],
  },

  // ---- One viewer: read-only defaults from plex.tv -----------------------------
  "viewer-plex-audio-language": {
    label: "Audio language",
    summary: "The audio language set on this viewer's plex.tv account.",
    what: "Shows the audio language saved on this viewer's plex.tv account. It is read-only here. Ether uses it for the viewer's tracks, but Ether's own rules win.",
    related: ["viewer-plex-subtitle-language", "viewer-plex-auto-select-audio"],
  },
  "viewer-plex-auto-select-audio": {
    label: "Auto-select audio",
    summary: "Whether this viewer's plex.tv account picks the audio track automatically.",
    what: "Shows whether this viewer's plex.tv account selects the audio track automatically. It is read-only and used as a default; Ether's own rules win.",
    related: ["viewer-plex-audio-language"],
  },
  "viewer-plex-subtitle-language": {
    label: "Subtitle language",
    summary: "The subtitle language set on this viewer's plex.tv account.",
    what: "Shows the subtitle language saved on this viewer's plex.tv account. It is read-only and used as a default; Ether's own rules win.",
    related: ["viewer-plex-subtitle-mode", "viewer-plex-audio-language"],
  },
  "viewer-plex-subtitle-mode": {
    label: "Subtitle mode",
    summary: "When this viewer's plex.tv account shows subtitles.",
    what: "Shows when this viewer's plex.tv account turns subtitles on, for example only for foreign audio, always, or forced tracks only. It is read-only and used as a default; Ether's own rules win.",
    related: ["viewer-plex-subtitle-language"],
  },
  "viewer-plex-movie-filter": {
    label: "Movie filter",
    summary: "The movie label filter set on this viewer's plex.tv account.",
    what: "Shows the label filter on movies that is set on this viewer's plex.tv share. It is read-only and counts as a viewing restriction. Label filters match collection names from Ether and TMDB.",
    related: ["viewer-plex-tv-filter"],
  },
  "viewer-plex-tv-filter": {
    label: "TV filter",
    summary: "The TV label filter set on this viewer's plex.tv account.",
    what: "Shows the label filter on TV that is set on this viewer's plex.tv share. It is read-only and counts as a viewing restriction. Label filters match collection names from Ether and TMDB.",
    related: ["viewer-plex-movie-filter"],
  },
  "viewer-plex-downloads": {
    label: "Downloads",
    summary: "Whether this viewer's plex.tv account allows downloads.",
    what: "Shows whether this viewer's plex.tv share allows downloads. It is read-only here; the Downloads setting on this page can override it.",
    related: ["downloads"],
  },

  // ---- One indexer ---------------------------------------------------------------
  "indexer-daily-limit": {
    label: "Daily limit",
    summary:
      "How many searches, downloads and capability checks this indexer is used for each day.",
    what: "Tells Ether how many requests this indexer allows each day. Unknown: Ether assumes 1,000. Unlimited: no local cap. A number: Ether stops at that many searches, capability checks and downloads per UTC day. Work nobody is waiting on (warm-ups, preloads, availability checks) may use only part of the limit, 10% on the normal effort setting. Pressing Play is never held back by that share.",
    impact:
      "A lower number leaves fewer background searches, so fewer titles are ready ahead of time. A number higher than the indexer's real limit risks being paused by the indexer (HTTP 429), which stops that indexer for playback as well.",
    bestFor: "Setting the plan's real limit so Ether can budget its background work.",
    avoidWhen: "Setting Unlimited on an indexer that actually has a limit.",
    suggestion:
      "Enter the daily limit from your indexer's plan; when it is synced from Prowlarr, leave it.",
    default: "Unknown: Ether assumes 1,000 per day.",
  },
};
