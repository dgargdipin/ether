import { t } from "../../i18n";
import type { Explain } from "./index";

/**
 * Live TV object fields (one channel, programme, look, reel, break pattern or recipe in an editor)
 * and the Styles tab. No tier: object fields are always shown. Stage B10.
 */
export const entries: Record<string, Explain> = {
  looks: {
    get label() {
      return t("Styles");
    },
    get summary() {
      return t("The on-air graphics, screens and media your channels use.");
    },
    tier: "essential",
    aliases: ["graphics", "ident", "overlay", "bumper", "channel branding"],
    get what() {
      return t(
        "Styles hold the on-air graphics a channel uses: the ident, up next and upcoming cards, break and return bumpers, the off-air and cannot-play screens, the corner logo and reels of clips. A channel picks one style and uses its look.",
      );
    },
    get impact() {
      return t(
        "Graphics are drawn by the server and cached as short clips. Corner logo and lower thirds need the stream to be transcoded.",
      );
    },
  },
  "livetv-unrated-channel-rating": {
    get label() {
      return t("Rating for channels without one");
    },
    get summary() {
      return t(
        "Profiles with a rating limit hide channels that have no rating. Pick the rating these channels should count as.",
      );
    },
    get what() {
      return t(
        "For an IPTV channel with no rating of its own, and no rating on the programme airing, Ether uses this rating when it checks a viewer's rating limit. A rating set on one of your channel groups wins over the one set on the source. Channels the provider marks as adult never take it.",
      );
    },
    get impact() {
      return t(
        "Affects only viewers who have a rating limit. With nothing set, their limit hides these channels.",
      );
    },
    get bestFor() {
      return t(
        "Playlists of general channels that carry no ratings, when a viewer with a limit should still see them.",
      );
    },
    get avoidWhen() {
      return t(
        "The playlist mixes children's and adult channels: one rating would cover both. Use groups instead.",
      );
    },
    get default() {
      return t("Not set: unrated channels count as unrated.");
    },
  },
  "livetv-one-off-special": {
    get label() {
      return t("One-off special");
    },
    get summary() {
      return t("Runs this programme once on a chosen date instead of every week.");
    },
    get what() {
      return t(
        "Turns this slot into a dated special. It then plays only on the date you choose, instead of on its weekdays. Switching it on picks today's date; change it in the Date field.",
      );
    },
    get default() {
      return t("Off: the slot repeats on its chosen weekdays.");
    },
  },
  "livetv-customize-breaks-for-block": {
    get label() {
      return t("Customize breaks for this block");
    },
    get summary() {
      return t("Gives this block its own break and bumper settings instead of the channel's.");
    },
    get what() {
      return t(
        "Gives this block its own break settings (how often, how long, and what plays in them). The channel's style, ident, up next, upcoming shows, off-air screen and corner logo still apply. Switching it on starts from a copy of the channel's current settings.",
      );
    },
    get default() {
      return t("Off: the block uses the channel's break settings.");
    },
    related: ["livetv-break-pattern", "livetv-channel-ident"],
  },
  "livetv-strip-continue-episodes": {
    get label() {
      return t("Strip: continue episodes each day");
    },
    get summary() {
      return t(
        "Plays the next episode of the series each day, picking up where the last day ended.",
      );
    },
    get what() {
      return t(
        "Plays the next episode or episodes of the series each day, picking up where the previous day ended. Ether counts only the days this block runs, starting from the channel's start date or the block's own start date. A single-source strip lines up to the half hour and pads to fill the block.",
      );
    },
    get bestFor() {
      return t("Weekday reruns of a series, like a daily syndicated slot.");
    },
    get avoidWhen() {
      return t(
        "You want a random or shuffled episode each time; leave it off and use Episode order.",
      );
    },
    get default() {
      return t("Off: episodes follow the Episode order setting.");
    },
  },
  "livetv-channel-ident": {
    get label() {
      return t("Ident when tuning in");
    },
    get summary() {
      return t("Shows the channel ident when a viewer tunes in.");
    },
    get what() {
      return t(
        "When a viewer tunes in, the channel plays its ident clip first. The ident also plays after breaks when no custom order is set, and between programmes.",
      );
    },
    get impact() {
      return t(
        "Adds a few seconds before the viewer's first picture, and the clip is drawn and cached by the server.",
      );
    },
    get avoidWhen() {
      return t("Viewers flip through channels and want pictures at once.");
    },
    get default() {
      return t("Off.");
    },
    related: ["livetv-channel-up-next", "livetv-station-ids"],
  },
  "livetv-channel-up-next": {
    get label() {
      return t("Up next");
    },
    get summary() {
      return t("Shows a card for the next programme before the current one ends.");
    },
    get what() {
      return t(
        "Plays an Up next card before a break, and between programmes, that names the next programme.",
      );
    },
    get default() {
      return t("Off.");
    },
    related: ["livetv-channel-upcoming-shows", "livetv-look-up-next"],
  },
  "livetv-channel-upcoming-shows": {
    get label() {
      return t("Upcoming shows");
    },
    get summary() {
      return t("Shows the next 3-4 programmes on air.");
    },
    get what() {
      return t(
        "Plays a card listing the next 3 or 4 programmes. While this is not set, Ether shows it only from 18:00 (channel time) and only when Up next is on. Switching it on shows it at any hour; switching it off hides it.",
      );
    },
    get default() {
      return t("Follows Up next, and only from 18:00.");
    },
    related: ["livetv-channel-up-next", "livetv-look-upcoming-shows"],
  },
  "livetv-station-ids": {
    get label() {
      return t("Station IDs");
    },
    get summary() {
      return t("Plays a station ID during the breaks of this channel.");
    },
    get what() {
      return t(
        "Turns on a station ID in the channel's break pattern. A station ID plays after a break. Switching it on starts a custom break pattern if the channel has none: 120 seconds, 4 spots, two breaks per half hour.",
      );
    },
    get default() {
      return t("Off, unless an era preset (1980s, 1990s) is chosen.");
    },
    related: [
      "livetv-break-pattern",
      "livetv-break-pattern-station-id",
      "livetv-break-return-bumpers",
    ],
  },
  "livetv-break-return-bumpers": {
    get label() {
      return t("Break and return bumpers");
    },
    get summary() {
      return t("Adds a bumper when the programme goes to a break and when it comes back.");
    },
    get what() {
      return t(
        "Adds a short bumper as the programme goes to a break, and another when it returns. Switching it off drops both.",
      );
    },
    get default() {
      return t("On in the era presets.");
    },
    related: ["livetv-break-pattern", "livetv-station-ids"],
  },
  "livetv-break-pattern": {
    get label() {
      return t("Break pattern");
    },
    get summary() {
      return t("How ad breaks are laid out: a fixed length, an era preset or a custom pattern.");
    },
    get what() {
      return t(
        "Fixed length gives each break the same length with no pattern. An era preset (1980s, 1990s, 2000s or 2010s) lays out breaks the way TV did then: 1980s 120 s with 4 spots, 1990s 150 s with 5, 2000s 180 s with 6, 2010s 210 s with 7, and 2000s and 2010s run 3 breaks per half hour. Custom lets you set lengths, spots, breaks per half hour and no-repeat time yourself.",
      );
    },
    get impact() {
      return t(
        "The more breaks and spots, the more clips the server has to prepare and the less programme time fits in each hour.",
      );
    },
    get bestFor() {
      return t("Channels that should feel like broadcast TV.");
    },
    get avoidWhen() {
      return t("You want uninterrupted programmes: leave on Fixed length with breaks off.");
    },
    get default() {
      return t("Fixed length.");
    },
    related: ["livetv-station-ids", "livetv-break-return-bumpers", "livetv-reel-repeat-window"],
  },
  "livetv-break-pattern-station-id": {
    get label() {
      return t("Station ID");
    },
    get summary() {
      return t("Plays a station ID as part of the break pattern.");
    },
    get what() {
      return t(
        "Adds a station ID after each break in this pattern. Editing any value switches the pattern to Custom.",
      );
    },
    related: ["livetv-station-ids"],
  },
  "livetv-look-upcoming-shows": {
    get label() {
      return t("Upcoming shows");
    },
    get summary() {
      return t("Shows the next 3-4 programmes on air.");
    },
    get what() {
      return t(
        "Shows a card with the next 3 or 4 programmes. Left alone it follows Up next and appears only from 18:00; switching it on or off here makes it explicit at any hour.",
      );
    },
    related: ["livetv-look-up-next", "livetv-channel-upcoming-shows"],
  },
  "livetv-look-up-next": {
    get label() {
      return t("Up next");
    },
    get summary() {
      return t("Shows a card for the next programme before the current one ends.");
    },
    get what() {
      return t(
        "Shows an Up next card naming the next programme, before a break and between programmes. The ident and upcoming-shows cards depend on this in the default order.",
      );
    },
    related: ["livetv-look-upcoming-shows"],
  },
  "livetv-look-off-air-screen": {
    get label() {
      return t("Off-air screen");
    },
    get summary() {
      return t("Shows a screen when the channel has nothing scheduled.");
    },
    get what() {
      return t(
        "When off, an empty channel shows the plain off-air screen from the style's screens, with the time the next programme starts. When on, it shows the style's own off-air graphic instead.",
      );
    },
    get default() {
      return t("Off.");
    },
    related: ["livetv-style-show-station-id"],
  },
  "livetv-look-corner-logo": {
    get label() {
      return t("Corner logo and lower thirds");
    },
    get summary() {
      return t(
        "Adds the corner logo and lower-third captions. Needs transcoding unless set to Always.",
      );
    },
    get what() {
      return t(
        "Draws the corner logo and lower-third captions over programmes. Off adds none. When transcoding adds them only when the stream is already being converted. Always adds them to every stream, which forces a transcode.",
      );
    },
    get impact() {
      return t(
        "Always makes the server transcode every stream of the channel, which uses CPU or GPU and can stop direct play.",
      );
    },
    get suggestion() {
      return t("Use When transcoding unless you need the logo on every stream.");
    },
    get default() {
      return t("Off.");
    },
  },
  "livetv-recipe-pause-when-away": {
    get label() {
      return t("Pause when they leave");
    },
    get summary() {
      return t(
        "Pauses the personal channel while its viewer is away and resumes when they return.",
      );
    },
    get what() {
      return t(
        "Freezes the personal channel's schedule while its viewer is away, and resumes from the same point when they return. Without it, the schedule moves on with the clock.",
      );
    },
    get bestFor() {
      return t(
        "Channels meant to be watched in order, where missing programmes would feel like a loss.",
      );
    },
    get default() {
      return t("Off.");
    },
  },
  "livetv-recipe-channel-name": {
    get label() {
      return t("Channel name");
    },
    get summary() {
      return t("How this channel appears in each viewer's guide, using their name.");
    },
    get what() {
      return t(
        "Sets the name each viewer sees for their personal channel in the guide. The viewer's name replaces the placeholder: 'Viewer's name + TV', '... + Live' or 'Made for ...'. A name set on a viewer's own page wins.",
      );
    },
    get default() {
      return t("Viewer's name + TV.");
    },
  },
  "livetv-reel-order": {
    get label() {
      return t("Order");
    },
    get summary() {
      return t("Plays the reel's clips shuffled or in the listed order.");
    },
    get what() {
      return t(
        "Shuffle picks clips in a changing order. In order plays them in the listed order, continuing from where the last break stopped. Clips fill each break up to its break length (60 seconds if none is set).",
      );
    },
    get default() {
      return t("Shuffle for reels Ether creates for channel breaks.");
    },
    related: ["livetv-reel-repeat-window"],
  },
  "livetv-reel-repeat-window": {
    get label() {
      return t("Don't repeat a clip within");
    },
    get summary() {
      return t("How long before the same clip can play again.");
    },
    get what() {
      return t(
        "After a clip plays on a channel, Ether skips it until this much time has passed. If every clip is still inside the window, the break gets fewer clips or none.",
      );
    },
    get suggestion() {
      return t(
        "Pick a window shorter than the whole reel's runtime so a break can always be filled.",
      );
    },
    related: ["livetv-reel-order"],
  },
  "livetv-reel-loudness-match": {
    get label() {
      return t("Loudness match");
    },
    get summary() {
      return t("Evens out the volume of the reel's clips.");
    },
    get what() {
      return t(
        "When a clip is prepared, Ether runs it through a loudness filter aimed at -23 LUFS so clips from different sources play at a similar level.",
      );
    },
    get impact() {
      return t(
        "Preparing each clip takes a little longer, once. It does not add any cost while the channel plays.",
      );
    },
    get default() {
      return t("Off, except reels Ether creates for channel breaks, which start on.");
    },
  },
  "livetv-reel-trim-silence": {
    get label() {
      return t("Trim silence");
    },
    get summary() {
      return t("Cuts silence from the start and end of clips.");
    },
    get what() {
      return t(
        "Cuts silence from the start and end of each clip when it is prepared. Quiet parts inside a clip stay. The detection treats anything under -45 dB for 0.15 seconds as silence.",
      );
    },
    get impact() {
      return t(
        "One extra analysis pass over each clip when it is prepared; no cost while playing.",
      );
    },
    get default() {
      return t("Off.");
    },
  },
  "livetv-style-show-station-id": {
    get label() {
      return t("Show station ID");
    },
    get summary() {
      return t("Shows the station ID on this style's screens.");
    },
    get what() {
      return t("Adds the style's name as a station ID on its off-air and cannot-play screens.");
    },
    get default() {
      return t("On for channels that use a style.");
    },
    related: ["livetv-look-off-air-screen"],
  },
};
