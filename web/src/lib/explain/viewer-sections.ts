import type { Explain } from "./index";
/**
 * Viewers > sections (stage B9). The watchlist rows are server-wide (stored by the watchlist
 * service, endpoint /api/discovery/settings, not under /api/config, so no config path). The Trakt, MDBList, Simkl,
 * Live TV and Plex account sync rows each edit one viewer: object fields, no tier, no index row.
 */
export const entries: Record<string, Explain> = {
  "watchlist-monitoring": {
    label: "Watchlist monitoring",
    summary: "Checks viewers' watchlists and tells them when a title becomes available.",
    tier: "essential",
    aliases: ["watchlist alerts", "now available", "notify", "trakt", "plex watchlist"],
    what: "Ether reads each viewer's watchlist from the sources you pick below, then checks whether each title can be played. Titles that can play show in the Watchlist and Now available rows, and an alert goes out if Tell me too is on. With it off, Ether stops syncing watchlists, stops reading the Plex feeds and shows no watchlist rows.",
    impact:
      "Ether passes over every viewer about every 30 minutes and looks up releases for up to 20 titles per viewer on each pass. That uses indexer requests and a little server time. Plex and Trakt lists are fetched from their services, and MDBList lists too for viewers who linked MDBList.",
    bestFor:
      "Households whose viewers keep a Plex or Trakt watchlist and want to be told when a title becomes playable.",
    avoidWhen: "Nobody uses watchlists, or you want indexer requests kept for playback.",
    suggestion:
      "Turn on, with Plex watchlists on, if anyone keeps a Plex watchlist. Leave the rest at the defaults.",
    default: "Off.",
    related: ["plex-watchlists", "trakt-watchlists", "check-every", "tell-me-too"],
  },
  "plex-watchlists": {
    label: "Plex watchlists",
    summary:
      "Includes watchlists from Plex Home members. A friend's server access does not include their watchlist.",
    tier: "more",
    aliases: ["plex.tv", "home members", "watchlist", "managed users"],
    what: "Ether reads the Plex watchlist of the owner and of each Plex Home member it can sign in as. Being a friend with access to your server does not give Ether that friend's watchlist.",
    impact: "One request to Plex per viewer on each pass. Needs Watchlist monitoring on.",
    bestFor: "Households where the owner or Home members add titles in Plex.",
    avoidWhen: "Nobody uses a Plex watchlist.",
    suggestion: "Leave on.",
    default: "On.",
    related: ["watchlist-monitoring", "plex-community-friends", "plex-friends-watchlist-rss"],
  },
  "trakt-watchlists": {
    label: "Trakt watchlists",
    summary: "Includes watchlists from anyone who has connected Trakt, including friends.",
    tier: "more",
    aliases: ["trakt.tv", "connect trakt", "friends watchlist", "watchlist"],
    what: "Ether also reads the watchlist of every viewer who has linked a Trakt account, friends included. It is a separate choice from Plex watchlists and only applies to viewers with a linked account.",
    impact:
      "One request to Trakt per linked viewer on each pass, up to 1000 titles each. Needs Watchlist monitoring on.",
    bestFor: "Viewers who keep their list in Trakt.",
    avoidWhen: "No viewer has linked Trakt: nothing is read.",
    suggestion: "Leave on; it has no effect until a viewer links Trakt.",
    default: "On.",
    related: ["watchlist-monitoring", "viewer-trakt-connection"],
  },
  "plex-friends-watchlist-rss": {
    label: "Friends' Watchlist RSS",
    summary:
      "The Your Friends' Watchlist RSS link from plex.tv. It shows as a shared row because Plex does not say which friend added what.",
    tier: "more",
    aliases: ["rss feed", "plex.tv", "friends", "feed url"],
    what: "Ether reads the Your Friends' Watchlist feed from plex.tv about every 5 minutes. Plex does not say which friend added what, so these titles show as one shared household list, not under a person.",
    impact:
      "A small request every 5 minutes. The link is stored encrypted and shown hidden. Needs Watchlist monitoring on.",
    bestFor: "Seeing what your Plex friends want without each of them linking an account to Ether.",
    avoidWhen: "You do not want friends' picks on a shared row.",
    suggestion:
      "Leave empty unless you want friends' watchlists. Copy the link from your Plex account settings.",
    default: "Empty (no feed read).",
    related: ["watchlist-monitoring", "plex-community-friends", "plex-your-watchlist-rss"],
  },
  "plex-your-watchlist-rss": {
    label: "Your Watchlist RSS",
    summary: "Optional Your Watchlist RSS link from plex.tv for the owner's watchlist.",
    tier: "more",
    aliases: ["rss feed", "plex.tv", "owner watchlist", "feed url"],
    what: "Ether reads the Your Watchlist feed from plex.tv about every 5 minutes and files the titles under the owner. It is an extra route to the owner's Plex watchlist.",
    impact:
      "A small request every 5 minutes. The link is stored encrypted and shown hidden. Needs Watchlist monitoring on.",
    bestFor: "When Ether cannot sign in to Plex as the owner.",
    suggestion: "Leave empty if Plex watchlists already work for the owner.",
    default: "Empty (no feed read).",
    related: ["plex-watchlists", "plex-friends-watchlist-rss"],
  },
  "plex-community-friends": {
    label: "Plex friends' watchlists",
    summary: "Shows which Plex friends' watchlists Ether reads, and lets you sync them now.",
    tier: "more",
    aliases: ["sync now", "plex friends", "watchlist", "friends list"],
    what: "Lists the Plex friends whose watchlists Ether reads, with when each was last read, how many titles came in and any error. Sync friends now starts a background read of all of them at once.",
    impact:
      "The read runs in the background and is cut off after 15 minutes. Plex may answer with a rate limit (HTTP 429); Ether then tries again later.",
    bestFor: "Checking why a friend's list is empty or out of date.",
    avoidWhen: "Press it repeatedly: Plex may slow requests down.",
    default: "Shown only when Ether has friends to list.",
    related: ["plex-watchlists", "watchlist-monitoring"],
  },
  "check-every": {
    label: "Check every",
    summary: "How many hours pass between availability checks of watchlist titles.",
    tier: "more",
    aliases: ["interval", "hours", "polling", "how often", "frequency"],
    what: "Sets how long Ether waits before it looks for a playable release of the same title again. Shows are different: while a new episode has aired in the last 48 hours and no release is found, Ether checks every hour regardless. Allowed values are 1 to 168 hours.",
    impact:
      "A lower number finds new releases sooner but sends more indexer requests. A higher number saves requests and delays alerts by up to that long.",
    bestFor: "Lower for lists with many new releases; higher when indexer limits are tight.",
    avoidWhen: "Going below 6 hours when your indexers have small daily limits.",
    suggestion: "Keep 6 hours.",
    default: "6 hours.",
    related: ["watchlist-monitoring", "tell-me-too"],
  },
  "tell-me-too": {
    label: "Tell me too",
    summary: "Sends availability alerts to the notification channels you set up.",
    tier: "more",
    aliases: ["notifications", "alerts", "discord", "telegram", "email"],
    what: "When a watchlist title first becomes playable, Ether sends one alert to your notification channels. For a show it sends one alert per new episode, however many viewers follow the show. Failed alerts are retried later.",
    impact: "No server cost beyond the messages.",
    bestFor:
      "When you want a message on your phone or chat as soon as a watched-for title is ready.",
    avoidWhen: "The notification channels are shared with people who do not want these messages.",
    suggestion: "Turn on once a channel is set up under Notifications.",
    default: "Off.",
    related: ["watchlist-monitoring", "check-every"],
  },
  "viewer-trakt-connection": {
    label: "Trakt connection",
    summary: "Connects or disconnects this viewer's Trakt account.",
    what: "Links this viewer's Trakt account, once Trakt is enabled under Integrations. The link is needed for watch history sync and for Trakt watchlists.",
    related: ["viewer-trakt-sync", "trakt-watchlists"],
  },
  "viewer-trakt-sync": {
    label: "Trakt sync direction",
    summary: "Chooses where this viewer's watched status and resume points sync.",
    what: "Trakt to Ether imports watch history and resume points from Trakt, Ether to Trakt sends them, and Both does both. Watchlist sync has its own settings and is not affected.",
    bestFor: "Both, for a viewer who also uses Trakt apps.",
    avoidWhen: "Trakt to Ether when Ether's history should not be overwritten.",
    related: ["viewer-trakt-connection", "viewer-trakt-import", "trakt-watchlists"],
  },
  "viewer-trakt-import": {
    label: "Trakt import",
    summary: "Shows the progress of importing this viewer's Trakt history.",
    what: "Shows how far the import of this viewer's Trakt history has got. Ether matches movies and episodes it already has by their outside IDs; titles it cannot match are listed in the Trakt section.",
  },
  "viewer-mdblist-connection": {
    label: "MDBList connection",
    summary: "Connects or disconnects this viewer's MDBList account.",
    what: "Shows whether this viewer's MDBList account is linked, and lets you disconnect it. Once linked, and with Watchlist monitoring on, Ether also syncs this viewer's MDBList watchlist. MDBList itself must be turned on under Integrations first.",
    related: ["viewer-mdblist-api-key", "watchlist-monitoring"],
  },
  "viewer-mdblist-api-key": {
    label: "MDBList API key",
    summary: "This viewer's MDBList API key, stored encrypted and sent only to MDBList.",
    what: "Pasting the viewer's own MDBList key and choosing Connect links their account. If MDBList later rejects the stored key, the row shows Reconnect required and you paste a new one. If the owner has no personal key, Ether uses the MDBList key from Ratings for the owner's watchlist only.",
    related: ["viewer-mdblist-connection", "viewer-mdblist-sync-history"],
  },
  "viewer-mdblist-sync-history": {
    label: "MDBList sync history",
    summary:
      "Brings this viewer's existing watched history in from MDBList once; ongoing sync only sends what they finish.",
    what: "Pulls this viewer's existing watched history from MDBList into Ether once, and reports how many titles were imported and how many were skipped. Ongoing sync only sends what the viewer finishes afterwards. If the delivery queue is full, some completions are not queued.",
    related: ["viewer-mdblist-connection"],
  },
  "viewer-simkl-connection": {
    label: "Simkl connection",
    summary: "Connects or disconnects this viewer's Simkl account.",
    what: "Links this viewer's Simkl account, once Simkl is enabled under Integrations. Reconnect if Simkl access expires or is withdrawn.",
    related: ["viewer-simkl-sync-history"],
  },
  "viewer-simkl-connect": {
    label: "Connect Simkl",
    summary: "Starts approving a code on Simkl while signed in as this viewer.",
    what: "Starts linking this viewer's Simkl account. Ether requests a code that has to be approved on Simkl while signed in as this viewer.",
    related: ["viewer-simkl-approval-code", "viewer-simkl-connection"],
  },
  "viewer-simkl-approval-code": {
    label: "Simkl approval code",
    summary: "The code to enter on the Simkl approval page.",
    what: "Open Simkl approval shows the code to enter on Simkl's page. Afterwards Check connection tells you whether the viewer approved; if not, it says it is still waiting.",
    related: ["viewer-simkl-connect", "viewer-simkl-connection"],
  },
  "viewer-simkl-sync-history": {
    label: "Simkl sync history",
    summary: "Syncs this viewer's history without removing watched items.",
    what: "Checks Simkl for new history right away. Ether also does this about once an hour and sends new completions to Simkl as they happen. Existing history is kept, and anime episodes without a verified match are skipped.",
    related: ["viewer-simkl-connection"],
  },
  "viewer-livetv-disabled": {
    label: "Disable Live TV for this viewer",
    summary: "Turns Live TV off for this viewer.",
    what: "Live TV is removed for this viewer: no guide and no channels. It is the only Live TV choice set on the viewer's own page; who can watch each channel is set on the channel's Viewers tab.",
    bestFor: "A viewer who should not see Live TV at all.",
  },
  "viewer-livetv-transcode": {
    label: "Transcode for compatibility",
    summary: "Transcodes IPTV codecs so this viewer's apps can play them.",
    what: "Forces Ether to convert IPTV streams to a form this viewer's apps can play whenever they tune a channel. It applies only to this viewer's new tunes, does not change channel settings, and does not affect anyone else's playback.",
    impact:
      "Converting video uses server processing for every IPTV channel this viewer watches. It is applied as the viewer starts watching, so a channel already playing keeps going unchanged.",
    bestFor: "A viewer whose app cannot play a channel's original codec.",
    avoidWhen: "Channels already play fine for the viewer: it only adds server load.",
    suggestion: "Leave off; turn on for one viewer only when their app fails on IPTV channels.",
    related: ["viewer-livetv-disabled"],
  },
  "viewer-livetv-can-record": {
    label: "Can record",
    summary:
      "Lets this viewer schedule recordings from the guide, using their channels and stream limit.",
    what: "Lets this viewer schedule recordings from the guide in their apps. Recordings use this viewer's channels and stream limit.",
    related: ["viewer-livetv-disabled"],
  },
  "viewer-livetv-personal-channel": {
    label: "Personal channel",
    summary: "Gives this viewer a personal Live TV channel.",
    what: "Turns this viewer's personal Live TV channel on or off. Ether hides a personal channel from a viewer whose switch is off, or when the server cannot build personal programming.",
    bestFor: "A viewer who should not get a channel made from their own history.",
    related: ["viewer-livetv-channel-name", "viewer-livetv-disabled"],
  },
  "viewer-livetv-channel-name": {
    label: "Personal channel name",
    summary: "The name of this viewer's personal channel.",
    what: "Replaces the personal channel's name for this viewer. Left empty, it uses the channel's name pattern, which defaults to the viewer's name followed by TV.",
    related: ["viewer-livetv-personal-channel"],
  },
  "viewer-livetv-max-rating": {
    label: "Different limit for Live TV",
    summary: "A content rating limit for Live TV that differs from this viewer's general limit.",
    what: "Sets a content rating ceiling for Live TV only. A programme is hidden or blocked if it exceeds either this limit or the viewer's general content rating limit, so the stricter of the two applies. Unrated programmes from plugins are also withheld when any limit is set.",
    bestFor: "A child who may watch some library titles but should have a stricter guide.",
    avoidWhen: "Wanting looser Live TV than the general limit: it cannot loosen it.",
    default: "Same as the content rating limit.",
    related: ["viewer-livetv-disabled"],
  },
  "viewer-plex-sync-account": {
    label: "Plex account",
    summary:
      "Keeps watched marks, resume positions and ratings in step with this viewer's own Plex account.",
    what: "Keeps this viewer's watched marks and ratings in step with their own Plex account, the state Plex Web shows. Resume positions are not synced. Only titles Ether has matched to a Plex identity sync; nothing is matched by name. The owner's account is never used for a viewer.",
    avoidWhen: "The viewer has no Plex account.",
    related: [
      "viewer-plex-sync-direction",
      "viewer-plex-sync-interval",
      "viewer-plex-sync-approval-code",
    ],
  },
  "viewer-plex-sync-approval-code": {
    label: "Plex approval code",
    summary: "Signing in to Plex as this viewer approves Ether.",
    what: "The viewer signs in to Plex with their own account and approves Ether. Ether refuses an approval from any other Plex account.",
    related: ["viewer-plex-sync-account"],
  },
  "viewer-plex-sync-direction": {
    label: "Plex sync direction",
    summary: "Chooses whether Ether sends to Plex, reads from Plex, or both.",
    what: "Ether to Plex sends each change within seconds. Plex to Ether reads changes in the background. Both does both. The newest change wins, and a change that came from Plex is never sent back.",
    impact:
      "Turning sending on starts from that moment, so earlier history stays out until you use Send watched titles to Plex.",
    related: ["viewer-plex-sync-interval", "viewer-plex-sync-account"],
  },
  "viewer-plex-sync-interval": {
    label: "Check Plex every",
    summary: "How often Ether reads this viewer's Plex account.",
    what: "How often Ether reads the viewer's Plex account: every 5, 10, 30 or 60 minutes. Each check reads part of the library and carries on from where the last stopped, so a very large library takes several checks.",
    impact:
      "A shorter time shows Plex changes sooner but sends more requests to Plex. If Plex asks Ether to slow down, sync pauses and resumes by itself.",
    bestFor: "Shorter for viewers who often mark titles in Plex apps.",
    related: ["viewer-plex-sync-direction"],
  },
};
