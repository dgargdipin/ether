import { t } from "../../i18n";
import type { Explain } from "./index";

/**
 * General (server), Maintenance, Problems, Notifications and Cluster settings.
 * Full explanations written in stage F.
 */
export const entries: Record<string, Explain> = {
  // ---- General ---------------------------------------------------------------
  friendlyName: {
    get label() {
      return t("Server name");
    },
    get summary() {
      return t("How the server appears in apps.");
    },
    tier: "essential",
    aliases: ["hostname", "rename server", "server label", "device name"],
    config: "server.friendlyName",
    get what() {
      return t(
        "This is the name Ether gives itself when it registers with Plex and when apps list servers. It must not be empty.",
      );
    },
    get impact() {
      return t("No cost. Apps may show the new name after they next refresh their server list.");
    },
    get bestFor() {
      return t(
        "Telling servers apart when you run more than one, or giving a shared server a name your family recognises.",
      );
    },
    get default() {
      return t("Ether.");
    },
  },
  resumeAfterSeconds: {
    get label() {
      return t("Keep a resume point after");
    },
    get summary() {
      return t("How many seconds you need to watch before Ether saves your place.");
    },
    tier: "more",
    aliases: ["resume point", "continue watching", "bookmark", "lost place"],
    config: "server.resumeAfterSeconds",
    get what() {
      return t(
        "Sets how far into a title (in seconds) a viewer must be before Ether remembers their place as a resume point. 0 keeps the app defaults: one minute for Plex, and 5% of the title for shared progress.",
      );
    },
    get impact() {
      return t(
        "No server cost. A higher value stops short peeks at a title from leaving a resume point.",
      );
    },
    get default() {
      return t("0, the app defaults.");
    },
  },
  pausedStreamMinutes: {
    get label() {
      return t("Close a paused stream after");
    },
    get summary() {
      return t("How long Ether keeps a paused stream after the app stops reporting it.");
    },
    tier: "more",
    aliases: ["idle stream", "stuck stream", "paused session", "paused timeout"],
    config: "server.pausedStreamMinutes",
    get what() {
      return t(
        "Ether closes a paused stream once this many minutes pass after the app's last report. Many apps keep reporting the pause while they stay on the pause screen, so those streams stay open until the viewer leaves. It accepts 2 to 1440 minutes.",
      );
    },
    get impact() {
      return t(
        "A paused stream does not count toward stream limits. Until it closes it stays in Activity and can resume where it stopped; a short time closes streams whose app went quiet sooner.",
      );
    },
    get suggestion() {
      return t("Keep 30 minutes.");
    },
    get default() {
      return t("0, which keeps 30 minutes.");
    },
  },
  startupAnimation: {
    get label() {
      return t("Startup animation");
    },
    get summary() {
      return t(
        "Show the animated splash when opening the console. Ether always skips it if your device is set to reduce motion.",
      );
    },
    tier: "more",
    aliases: ["splash screen", "intro", "loading screen"],
    config: "server.startupAnimation",
    get what() {
      return t(
        "Shows an animated splash when the console opens. It applies to every administrator.",
      );
    },
    get impact() {
      return t("Cosmetic only; adds a moment before the console appears.");
    },
    get default() {
      return t("On.");
    },
  },
  "server-port": {
    get label() {
      return t("Main port");
    },
    get summary() {
      return t("The port apps and the console use to reach Ether.");
    },
    tier: "more",
    aliases: ["32400", "listen port", "port conflict", "tcp port"],
    config: "server.port",
    get what() {
      return t(
        "This is the port Ether listens on for Plex apps and, unless you give the console its own port, for this console too. Ether must be reachable on it from every device that plays.",
      );
    },
    get impact() {
      return t(
        "Changing it means every app, bookmark and port-forward that used the old port has to be updated.",
      );
    },
    get avoidWhen() {
      return t("Plex Media Server runs on the same machine: it uses the same port.");
    },
    get suggestion() {
      return t(
        "Leave at 32400, the port Plex apps expect, unless something else on the machine already uses it.",
      );
    },
    get default() {
      return t("32400.");
    },
    related: ["consolePort", "bindAddress"],
  },
  allowRemoteConsole: {
    get label() {
      return t("Open this console from outside your network");
    },
    get summary() {
      return t(
        "Lets the owner reach this console through your own domain or reverse proxy. Off keeps it to your home network and VPN.",
      );
    },
    tier: "essential",
    aliases: ["admin from outside", "external console", "owner login", "reverse proxy", "domain"],
    get what() {
      return t(
        "When on, the owner console answers clients outside your home network, for example through your own domain or a reverse proxy. Signing in still admits only the owner's Plex account.",
      );
    },
    get impact() {
      return t(
        "The console login page becomes reachable from the internet if your network exposes it. Off, only the home network and VPN reach it.",
      );
    },
    get bestFor() {
      return t("Managing the server while away, through a reverse proxy you already run.");
    },
    get avoidWhen() {
      return t(
        "You have no need to manage the server away from home, or you cannot protect the address with HTTPS.",
      );
    },
    get suggestion() {
      return t("Leave off unless you manage the server from outside; use a VPN where you can.");
    },
    get default() {
      return t("Off.");
    },
    related: ["webFrameOrigins", "consolePort"],
  },
  consolePort: {
    get label() {
      return t("Owner console port");
    },
    get summary() {
      return t("Serve the console on its own port, separate from the one apps use.");
    },
    tier: "more",
    aliases: ["admin port", "separate port", "console url", "lock down console"],
    config: "server.consolePort",
    get what() {
      return t(
        "Serves the owner console on a separate port as well as the main one. It must differ from the main port.",
      );
    },
    get impact() {
      return t("Needs an extra port open on your network, and bookmarks to the console change.");
    },
    get bestFor() {
      return t("Keeping the console on a port you do not expose, while apps use the main port.");
    },
    get default() {
      return t("0: the console uses the main port.");
    },
    related: ["server-port", "allowRemoteConsole"],
  },
  bindAddress: {
    get label() {
      return t("Listen address");
    },
    get summary() {
      return t(
        "0.0.0.0 means every network. This covers Ether’s main port and the Console port if you set one. Apps such as Jellyfin and Emby use their own ports.",
      );
    },
    tier: "expert",
    aliases: ["0.0.0.0", "interface", "ip address", "localhost only", "listen ip"],
    config: "server.bindAddress",
    get avoidWhen() {
      return t("You do not know your network layout: a wrong value can lock out apps.");
    },
    get default() {
      return t("0.0.0.0.");
    },
    related: ["server-port"],
  },
  machineIdentifier: {
    get label() {
      return t("Machine identifier");
    },
    get summary() {
      return t("Generated on first run; never changes.");
    },
    tier: "expert",
    aliases: ["server id", "uuid", "client identifier"],
    config: "server.machineIdentifier",
    get what() {
      return t(
        "A random identifier created on first run that Plex and apps use to recognise this server. It does not change.",
      );
    },
    get avoidWhen() {
      return t("Always leave it alone.");
    },
  },
  webFrameOrigins: {
    get label() {
      return t("Sites that may embed this page");
    },
    get summary() {
      return t("Exact addresses allowed to frame the owner page. Empty means nowhere.");
    },
    tier: "expert",
    aliases: ["iframe", "embed", "clickjacking", "x-frame-options", "csp"],
    config: "server.webFrameOrigins",
    get what() {
      return t(
        "Lists exact web addresses, with scheme and port but no path or wildcard, that may show the console inside a frame, such as in a dashboard. Empty blocks framing everywhere.",
      );
    },
    get impact() {
      return t("Each listed site can display the console; sign-in is still needed.");
    },
    get bestFor() {
      return t("Organizr or another trusted dashboard.");
    },
    get avoidWhen() {
      return t("You do not use a dashboard.");
    },
    get default() {
      return t("Empty: no framing.");
    },
    related: ["allowRemoteConsole"],
  },
  logLevel: {
    get label() {
      return t("Log level");
    },
    get summary() {
      return t("How much detail Ether records in its log.");
    },
    tier: "expert",
    aliases: ["debug", "verbose logging", "troubleshoot", "log noise", "trace"],
    config: "server.logLevel",
    get what() {
      return t("Sets how much detail Ether writes to its log: debug, info, warn or error.");
    },
    get impact() {
      return t(
        "Debug writes much more and can fill logs faster; error hides most diagnostic clues.",
      );
    },
    get suggestion() {
      return t("Keep info; use debug briefly while chasing a problem.");
    },
    get default() {
      return t("Info.");
    },
  },

  // ---- General: how Ether reaches the internet ---------------------------------
  "send-indexers-debrid-and-usenet-through-a-proxy": {
    get label() {
      return t("Send sources through a proxy");
    },
    get summary() {
      return t(
        "Routes the traffic you choose below through one proxy. A proxy that is down is not replaced by a direct connection.",
      );
    },
    tier: "essential",
    aliases: ["socks5", "http proxy", "vpn", "hide ip", "isp blocking"],
    config: "outbound.enabled",
    get what() {
      return t(
        "When on, Ether sends the traffic types ticked below through the proxy at the address you give. Update checks, UPnP and remote access are never sent through it. If the proxy is down, those requests fail rather than going direct.",
      );
    },
    get impact() {
      return t(
        "Everything routed adds the proxy's speed and delay. A proxy outage stops the routed sources until it returns.",
      );
    },
    get bestFor() {
      return t("Hiding your home address from indexers and providers with a VPN proxy.");
    },
    get avoidWhen() {
      return t("You have no proxy, or it is slow: streams would stall.");
    },
    get suggestion() {
      return t("Turn on only with a proxy you trust to stay up; keep the default routes.");
    },
    get default() {
      return t("Off.");
    },
    related: [
      "proxy-address",
      "proxy-route-indexers",
      "proxy-route-usenet",
      "names-that-stay-on-this-network",
    ],
  },
  "proxy-address": {
    get label() {
      return t("Proxy address");
    },
    get summary() {
      return t("The address of the proxy Ether sends traffic through.");
    },
    tier: "essential",
    aliases: ["socks5", "proxy url", "proxy host", "vpn"],
    config: "outbound.url",
    get what() {
      return t(
        "The address of the proxy that routed traffic goes through. Ether uses this one address for every ticked traffic type.",
      );
    },
    get impact() {
      return t("No cost by itself; routed traffic takes the proxy's speed.");
    },
    related: ["send-indexers-debrid-and-usenet-through-a-proxy"],
  },
  "names-that-stay-on-this-network": {
    get label() {
      return t("Names that stay on this network");
    },
    get summary() {
      return t("Hostnames or addresses that never go through the proxy.");
    },
    tier: "expert",
    aliases: ["no proxy", "bypass", "exclusions", "local hosts"],
    config: "outbound.bypass",
    get what() {
      return t(
        "Extra host names that always connect directly even when the proxy is on. Loopback and private network addresses always connect directly without being listed.",
      );
    },
    get impact() {
      return t(
        "Traffic to these names skips the proxy, so it shows your own address to the remote site.",
      );
    },
    get bestFor() {
      return t(
        "Services on your own network that have a name instead of a private address, such as a NAS.",
      );
    },
    get default() {
      return t("Empty: only loopback and private addresses go direct.");
    },
    related: ["send-indexers-debrid-and-usenet-through-a-proxy", "proxy-address"],
  },
  "proxy-route-indexers": {
    get label() {
      return t("Indexers and built-in sites");
    },
    get summary() {
      return t("Send indexer and built-in site requests through the proxy.");
    },
    tier: "more",
    aliases: ["torrent sites", "bypass proxy", "search sites"],
    config: "outbound.indexers",
    get what() {
      return t(
        "When on, indexer and built-in site requests goes through the proxy. It has an effect only while the proxy switch is on.",
      );
    },
    get impact() {
      return t("That traffic takes the proxy's speed and delay.");
    },
    get default() {
      return t("On.");
    },
    related: ["send-indexers-debrid-and-usenet-through-a-proxy"],
  },
  "proxy-route-addons": {
    get label() {
      return t("Stremio addons and plugins");
    },
    get summary() {
      return t("Send Stremio addon and plugin requests through the proxy.");
    },
    tier: "more",
    aliases: ["stremio", "torrentio", "add-ons"],
    config: "outbound.stremio",
    get what() {
      return t(
        "When on, Stremio addon and plugin requests goes through the proxy. It has an effect only while the proxy switch is on.",
      );
    },
    get impact() {
      return t("That traffic takes the proxy's speed and delay.");
    },
    get default() {
      return t("On.");
    },
    related: ["send-indexers-debrid-and-usenet-through-a-proxy"],
  },
  "proxy-route-live-tv": {
    get label() {
      return t("Live TV and IPTV channels");
    },
    get summary() {
      return t("Send Live TV and IPTV traffic through the proxy.");
    },
    tier: "more",
    aliases: ["iptv", "m3u", "channels through vpn"],
    config: "outbound.liveTV",
    get what() {
      return t(
        "When on, IPTV playlists, guides and channel streams goes through the proxy. It has an effect only while the proxy switch is on.",
      );
    },
    get impact() {
      return t("That traffic takes the proxy's speed and delay.");
    },
    get default() {
      return t("On.");
    },
    related: ["send-indexers-debrid-and-usenet-through-a-proxy"],
  },
  "proxy-route-debrid": {
    get label() {
      return t("Debrid services and streams");
    },
    get summary() {
      return t("Send debrid service and stream traffic through the proxy.");
    },
    tier: "more",
    aliases: ["real-debrid", "alldebrid", "premiumize", "torbox", "torrin"],
    config: "outbound.debrid",
    get what() {
      return t(
        "When on, debrid service and stream traffic goes through the proxy. It has an effect only while the proxy switch is on.",
      );
    },
    get impact() {
      return t("That traffic takes the proxy's speed and delay.");
    },
    get default() {
      return t("On.");
    },
    related: ["send-indexers-debrid-and-usenet-through-a-proxy"],
  },
  "proxy-route-usenet": {
    get label() {
      return t("Usenet");
    },
    get summary() {
      return t("Send Usenet traffic through the proxy.");
    },
    tier: "more",
    aliases: ["nzb", "newsgroups", "nntp", "newsreader"],
    config: "outbound.usenet",
    get what() {
      return t(
        "When on, Usenet traffic goes through the proxy. It has an effect only while the proxy switch is on.",
      );
    },
    get impact() {
      return t("That traffic takes the proxy's speed and delay.");
    },
    get default() {
      return t("On.");
    },
    related: ["send-indexers-debrid-and-usenet-through-a-proxy"],
  },
  "proxy-route-metadata": {
    get label() {
      return t("Metadata, artwork, subtitles and the language model");
    },
    get summary() {
      return t("Send metadata, artwork, subtitle and language model requests through the proxy.");
    },
    tier: "more",
    aliases: ["tmdb", "posters", "opensubtitles", "llm", "ai"],
    config: "outbound.metadata",
    get what() {
      return t(
        "When on, metadata, artwork, subtitle and language model requests goes through the proxy. It has an effect only while the proxy switch is on.",
      );
    },
    get impact() {
      return t("That traffic takes the proxy's speed and delay.");
    },
    get default() {
      return t("Off.");
    },
    related: ["send-indexers-debrid-and-usenet-through-a-proxy"],
  },
  "proxy-route-plex-tv": {
    get label() {
      return t("Plex account services (plex.tv)");
    },
    get summary() {
      return t("Send Plex account requests through the proxy.");
    },
    tier: "more",
    aliases: ["plex account", "plex login", "plex.tv blocked"],
    config: "outbound.plextv",
    get what() {
      return t(
        "When on, Plex account and server-control traffic to plex.tv, such as sign-in and sharing (not what Ether's Plex front end serves) goes through the proxy. It has an effect only while the proxy switch is on.",
      );
    },
    get impact() {
      return t("That traffic takes the proxy's speed and delay.");
    },
    get default() {
      return t("Off.");
    },
    related: ["send-indexers-debrid-and-usenet-through-a-proxy"],
  },
  "proxy-route-extras": {
    get label() {
      return t("Trailers and extras");
    },
    get summary() {
      return t("Send trailer and extras downloads through the proxy.");
    },
    tier: "more",
    aliases: ["trailer downloads", "youtube", "bonus content"],
    config: "outbound.extras",
    get what() {
      return t(
        "When on, trailer, extras and theme music downloads goes through the proxy. It has an effect only while the proxy switch is on.",
      );
    },
    get impact() {
      return t("That traffic takes the proxy's speed and delay.");
    },
    get default() {
      return t("Off.");
    },
    related: ["send-indexers-debrid-and-usenet-through-a-proxy"],
  },

  // ---- Maintenance -------------------------------------------------------------
  maintenanceStart: {
    get label() {
      return t("Maintenance window starts");
    },
    get summary() {
      return t("When routine upkeep and automatic updates may begin, in 24-hour local time.");
    },
    tier: "essential",
    aliases: ["quiet hours", "nightly", "upkeep time", "update time", "overnight"],
    config: "updates.maintenanceStart",
    get what() {
      return t(
        "Together with the end time, this sets the daily window in local time (24-hour clock) in which Ether does scheduled upkeep and installs automatic updates. If start and end are equal, upkeep may run at any time.",
      );
    },
    get impact() {
      return t(
        "Upkeep and updates can restart the server or use disk and processor, so a quiet time avoids interrupting viewers.",
      );
    },
    get bestFor() {
      return t("Setting the window to when nobody watches, such as overnight.");
    },
    get suggestion() {
      return t("Keep the overnight window unless people watch then.");
    },
    get default() {
      return t("03:00 to 06:00.");
    },
    related: ["maintenanceEnd", "autoUpdate"],
  },
  maintenanceEnd: {
    get label() {
      return t("Maintenance window ends");
    },
    get summary() {
      return t("When the window closes. It may wrap past midnight.");
    },
    tier: "essential",
    aliases: ["quiet hours", "nightly", "upkeep time", "overnight"],
    config: "updates.maintenanceEnd",
    get what() {
      return t(
        "The time the daily maintenance window closes, on a 24-hour local clock. The window may run past midnight, for example 23:00 to 02:00.",
      );
    },
    get impact() {
      return t("Work that has not started by this time waits for the next window.");
    },
    get default() {
      return t("06:00.");
    },
    related: ["maintenanceStart", "autoUpdate"],
  },
  autoUpdate: {
    get label() {
      return t("Install updates automatically");
    },
    get summary() {
      return t("Installs updates during the maintenance window, once nobody is watching.");
    },
    tier: "essential",
    aliases: ["upgrade", "new version", "self update", "release"],
    config: "updates.autoUpdate",
    get what() {
      return t(
        "When on, Ether installs new releases by itself inside the maintenance window. A single server waits until nothing is playing; a cluster node waits for its own playback to end, up to the limit set below.",
      );
    },
    get impact() {
      return t(
        "The server restarts to finish an update, so a stream still running when a cluster node's wait runs out is cut off.",
      );
    },
    get bestFor() {
      return t("A server you do not want to check on regularly.");
    },
    get avoidWhen() {
      return t("You want to read release notes first or never update during certain periods.");
    },
    get suggestion() {
      return t("Leave on with an overnight window; turn off if you update by hand.");
    },
    get default() {
      return t("On for new installs.");
    },
    related: ["maintenanceStart", "maintenanceEnd", "maxDrain", "feedUrl"],
  },
  feedUrl: {
    get label() {
      return t("Update feed");
    },
    get summary() {
      return t("Where Ether looks for releases. Leave empty for the official feed.");
    },
    tier: "expert",
    aliases: ["update channel", "beta", "release feed", "update server"],
    config: "updates.feedUrl",
    get what() {
      return t("The address Ether checks for new releases. Empty uses the official feed.");
    },
    get impact() {
      return t(
        "A wrong or untrusted feed can stop updates or install software you did not intend.",
      );
    },
    get bestFor() {
      return t("Mirrors or a private test feed.");
    },
    get avoidWhen() {
      return t("You use the official releases.");
    },
    get default() {
      return t("Empty (official feed).");
    },
    related: ["autoUpdate"],
  },
  maxDrain: {
    get label() {
      return t("Wait for playback to finish");
    },
    get summary() {
      return t("How long a cluster node waits for its own playback to end before updating.");
    },
    tier: "essential",
    aliases: ["cluster update", "graceful", "drain", "rolling update"],
    config: "updates.maxDrain",
    get what() {
      return t(
        "On a cluster node about to install an update, Ether lets no new streams start and waits for the node's own streams to finish. If they have not finished by this limit, it installs anyway, still inside the window. A standalone server ignores this and waits for idle.",
      );
    },
    get impact() {
      return t(
        "A longer limit protects viewers but delays the update; a shorter one updates sooner and cuts off long streams.",
      );
    },
    get suggestion() {
      return t("Leave at the default 30 minutes unless films on this node routinely run longer.");
    },
    get default() {
      return t("30 minutes.");
    },
    related: ["autoUpdate", "maintenanceEnd"],
  },
  "back-up-every": {
    get label() {
      return t("Back up every");
    },
    get summary() {
      return t("How often Ether makes an automatic backup. 0 turns automatic backups off.");
    },
    tier: "essential",
    aliases: ["schedule", "automatic backup", "snapshot interval", "daily backup"],
    get what() {
      return t(
        "Sets how many hours pass between automatic backups; 0 turns them off. The page offers values from 0 to 8760 hours.",
      );
    },
    get impact() {
      return t(
        "Each backup copies the database and settings to disk, so it uses disk space and a little server time.",
      );
    },
    get bestFor() {
      return t("Recovering after a bad update, a disk fault or a wrong change.");
    },
    get avoidWhen() {
      return t("You back the data directory up another way and want no extra copies.");
    },
    get suggestion() {
      return t("Keep at the default 24 hours.");
    },
    get default() {
      return t("24 hours.");
    },
    related: ["snapshots-to-keep", "leave-out-live-tv-media", "backup-password"],
  },
  "snapshots-to-keep": {
    get label() {
      return t("Snapshots to keep");
    },
    get summary() {
      return t("How many backups Ether keeps before deleting the oldest.");
    },
    tier: "more",
    aliases: ["backup retention", "old backups", "backup count", "disk full"],
    get what() {
      return t(
        "After each backup, Ether keeps this many snapshots and deletes the oldest. It accepts 1 to 365.",
      );
    },
    get impact() {
      return t(
        "Each snapshot takes disk space; kept snapshots on disk are not encrypted and hold the credentials needed to restore the server.",
      );
    },
    get suggestion() {
      return t("Keep the default 7 with a daily backup to cover a week.");
    },
    get default() {
      return t("7.");
    },
    related: ["back-up-every", "shared-backup-folder"],
  },
  "leave-out-live-tv-media": {
    get label() {
      return t("Leave out Live TV media");
    },
    get summary() {
      return t("Automatic backups skip this media. Manual snapshots include it.");
    },
    tier: "more",
    aliases: ["recordings", "dvr", "backup size", "skip recordings"],
    get what() {
      return t(
        "Automatic backups leave out Live TV library media, meaning uploaded reels, videos, sounds, images and fonts. Manual snapshots still include them.",
      );
    },
    get impact() {
      return t(
        "Backups are smaller and quicker; after a restore from an automatic backup that media is missing.",
      );
    },
    get bestFor() {
      return t("Large Live TV media you can upload again.");
    },
    related: ["back-up-every"],
  },
  "shared-backup-folder": {
    get label() {
      return t("Shared backup folder");
    },
    get summary() {
      return t("A folder every cluster node reaches at the same path, such as a network share.");
    },
    tier: "more",
    aliases: ["nfs", "smb", "network share", "nas", "cluster backups"],
    get what() {
      return t(
        "On a cluster, Ether writes backups to this folder instead of each node's own data folder, so any node can restore them. It must be an absolute path that every node reaches at the same location.",
      );
    },
    get impact() {
      return t(
        "Backups depend on the share being available. Files in it are not encrypted and must be kept private.",
      );
    },
    get bestFor() {
      return t("Clusters with a network share.");
    },
    get avoidWhen() {
      return t("A standalone server: it is refused there.");
    },
    get default() {
      return t("Empty: each backup stays on the node that made it.");
    },
    related: ["snapshots-to-keep"],
  },
  "backup-password": {
    get label() {
      return t("Backup password");
    },
    get summary() {
      return t("Downloaded backups are encrypted with it, and restoring one asks for it again.");
    },
    tier: "essential",
    aliases: ["encrypt backup", "restore password", "lost password", "encryption key"],
    get what() {
      return t(
        "Downloaded backups are saved as an encrypted file using this password, at least 12 characters. Ether does not keep it, and restoring that file asks for it again.",
      );
    },
    get impact() {
      return t(
        "Lose the password and the downloaded file cannot be restored. It does not protect snapshots left on the server's disk.",
      );
    },
    get suggestion() {
      return t("Store it in a password manager before you download.");
    },
    related: ["back-up-every"],
  },

  // ---- Problems ----------------------------------------------------------------
  "send-uptime-heartbeat": {
    get label() {
      return t("Send uptime heartbeat");
    },
    get summary() {
      return t("Ether pings your monitoring URL once a minute while it is up.");
    },
    tier: "more",
    aliases: ["monitoring", "healthchecks", "uptime kuma", "dead man", "ping"],
    get what() {
      return t(
        "While on, Ether sends a request to your monitoring address every minute. Your monitor should alert when these stop, allowing about three minutes.",
      );
    },
    get impact() {
      return t(
        "One small outgoing request a minute. If Ether stops or loses the internet, the pings stop, which is the point.",
      );
    },
    get bestFor() {
      return t("Learning that the server is down from an outside service.");
    },
    get default() {
      return t("Off.");
    },
    related: ["secret-heartbeat-url"],
  },
  "secret-heartbeat-url": {
    get label() {
      return t("Secret heartbeat URL");
    },
    get summary() {
      return t("The private address Ether pings. Kept private once saved.");
    },
    tier: "more",
    aliases: ["healthchecks", "uptime kuma", "monitoring url", "ping url"],
    get what() {
      return t("The address Ether pings. It must be HTTPS and is hidden once saved.");
    },
    get impact() {
      return t("Anyone with this address can fake a heartbeat, so treat it as a secret.");
    },
    related: ["send-uptime-heartbeat"],
  },
  localFiles: {
    get label() {
      return t("Test files");
    },
    get summary() {
      return t("Full paths to video files on this computer that Plex can play as a test.");
    },
    tier: "expert",
    aliases: ["test video", "sample file", "debug playback", "local path"],
    config: "spike.localFiles",
    get what() {
      return t(
        "Full paths to video files on this machine. Ether serves them as a small test library so you can check Plex apps without a source.",
      );
    },
    get impact() {
      return t("For testing only; files are probed with the server's media tools.");
    },
    get avoidWhen() {
      return t("Normal use.");
    },
    get default() {
      return t("Empty.");
    },
  },

  // ---- Notifications -----------------------------------------------------------
  "email-the-weekly-report": {
    get label() {
      return t("Email the weekly report");
    },
    get summary() {
      return t("Sends a weekly summary of what Ether did through your notification channels.");
    },
    tier: "essential",
    aliases: ["digest", "newsletter", "summary email", "notifications"],
    get what() {
      return t(
        "Once a week, at the day and time you choose, Ether sends a viewing summary. It goes only to email channels; if none is selected, delivery fails.",
      );
    },
    get impact() {
      return t("One email a week; no streaming cost.");
    },
    get bestFor() {
      return t("Owners who like a regular summary without opening the console.");
    },
    get avoidWhen() {
      return t("No email channel is set up.");
    },
    related: ["report-viewer"],
  },
  "report-viewer": {
    get label() {
      return t("Report viewer");
    },
    get summary() {
      return t("Whose viewing the weekly report covers.");
    },
    tier: "more",
    aliases: ["digest", "weekly summary", "per user report"],
    get what() {
      return t("Chooses whose viewing the weekly report covers: everyone, or one viewer.");
    },
    get bestFor() {
      return t("A report for one person, such as a household member.");
    },
    related: ["email-the-weekly-report"],
  },

  // ---- Cluster -----------------------------------------------------------------
  clusterWeight: {
    get label() {
      return t("Node weight");
    },
    get summary() {
      return t("Share of provider connections this node gets, relative to other nodes.");
    },
    tier: "more",
    aliases: ["load balancing", "multi node", "connection share", "cluster"],
    config: "server.clusterWeight",
    get what() {
      return t(
        "When a cluster divides account-wide limits, such as Usenet provider connections, among running nodes, a node with weight 2 gets twice the share of one with weight 1. 0 counts as 1; the limit is 100. It applies to this node only and does nothing on a standalone server.",
      );
    },
    get impact() {
      return t(
        "Too small a weight leaves this node short of connections; too large starves the others.",
      );
    },
    get bestFor() {
      return t("Giving a stronger node more of the shared connections.");
    },
    get avoidWhen() {
      return t("Standalone servers.");
    },
    get suggestion() {
      return t("Leave at the default unless nodes differ clearly in power.");
    },
    get default() {
      return t("1 (0 counts as 1).");
    },
    related: ["maxDrain"],
  },
};
