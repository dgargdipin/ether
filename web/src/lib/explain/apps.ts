import { t } from "../../i18n";
import type { Explain } from "./index";

/**
 * Apps pages (Overview, Plex, Vela, Jellyfin). Stage B: label, summary, tier
 * and config; stage F added `what` and the rest. Schema-driven fields
 * (PLEX, AWAY, DOWNLOADS groups) are keyed by their field key.
 * Not keyed here: `enabled` ("Allow downloads") and `maxConcurrent` because
 * other schema groups reuse those keys; `allowRemoteConsole` and the Plex
 * `port` row belong to the Server settings.
 */
export const entries: Record<string, Explain> = {
  // Plex: posters, remote access, secure connections, compatibility
  showUnwatchedEpisodeCounts: {
    get label() {
      return t("Show unwatched episode counts on show posters");
    },
    config: "plex.showUnwatchedEpisodeCounts",
    get summary() {
      return t(
        "Shows a badge with the number of unwatched episodes on each show poster in Plex apps.",
      );
    },
    tier: "more",
    aliases: ["badge", "unwatched count", "new episode count", "poster badge"],
    get what() {
      return t(
        "On, Plex apps get the number of unwatched episodes for each show and draw it as a badge on the poster. Off, Ether leaves the counts out of its answers, except for the few Plex apps that need them to work.",
      );
    },
    get impact() {
      return t("No extra server load. Affects every Plex app and every viewer.");
    },
    get bestFor() {
      return t("Keeping the default look Plex shows on its own server.");
    },
    get avoidWhen() {
      return t("Viewers find the badges cluttered on large shows.");
    },
    get default() {
      return t("On.");
    },
  },
  remoteAccess: {
    get label() {
      return t("Allow remote access");
    },
    config: "plex.remoteAccess",
    get summary() {
      return t(
        "Lets Plex apps reach Ether from outside your network by publishing your public address to plex.tv.",
      );
    },
    tier: "essential",
    aliases: [
      "away from home",
      "outside network",
      "port forward",
      "wan",
      "external access",
      "plex.tv",
    ],
    get what() {
      return t(
        "On, Ether registers its public address with plex.tv so Plex apps outside your home network can find and reach the server. Off, only devices on your network (or a custom address) can connect.",
      );
    },
    get impact() {
      return t(
        "Opens your server to the internet through the forwarded port, so every viewer with access can stream from outside. Uses your upload bandwidth for each remote stream.",
      );
    },
    get bestFor() {
      return t("Viewers who watch away from home with the Plex apps.");
    },
    get avoidWhen() {
      return t("Everyone watches at home, or you reach the server only through a VPN.");
    },
    get suggestion() {
      return t(
        "Turn on only if someone watches away from home, and keep Secure connections on Preferred or Required.",
      );
    },
    get default() {
      return t("Off.");
    },
    related: ["useUpnp", "publicHost", "publicPort", "secureConnections", "customUrls"],
  },
  useUpnp: {
    get label() {
      return t("Map the port automatically (UPnP)");
    },
    config: "plex.useUpnp",
    get summary() {
      return t("Asks your router to forward the port so remote access works without manual setup.");
    },
    tier: "more",
    aliases: ["port forwarding", "router", "nat", "automatic port"],
    get what() {
      return t(
        "With remote access on, Ether asks your router to forward the port to this server and publishes the port the router gave it. Off, you forward the port yourself and set the public port.",
      );
    },
    get impact() {
      return t(
        "Sends port-mapping requests to your router. Does nothing unless Allow remote access is on. Works only if the router supports UPnP.",
      );
    },
    get bestFor() {
      return t("Home routers where you do not want to set up a port forward by hand.");
    },
    get avoidWhen() {
      return t("Your router has UPnP turned off or you already forward a fixed port.");
    },
    get suggestion() {
      return t(
        "Leave on for a typical home router. Turn off and set Public port if you forward the port by hand.",
      );
    },
    get default() {
      return t("On.");
    },
    related: ["remoteAccess", "publicPort"],
  },
  secureConnections: {
    get label() {
      return t("Secure connections");
    },
    config: "plex.secureConnections",
    get summary() {
      return t(
        "How Plex apps encrypt the connection to this server: required, preferred or disabled.",
      );
    },
    tier: "more",
    aliases: ["https", "ssl", "tls", "encryption", "plex.direct"],
    get what() {
      return t(
        "Sets the address types Ether offers to Plex apps. Required tells Plex that apps must use encrypted (https) connections. Preferred offers both and lets apps pick encrypted first. Disabled stops Ether publishing encrypted connections.",
      );
    },
    get impact() {
      return t(
        "Encrypted connections use a certificate: the plex.direct one Ether manages, or your own. Apps that cannot use encrypted connections may fail to connect when Required.",
      );
    },
    get bestFor() {
      return t("Required when every app you use supports encrypted connections.");
    },
    get avoidWhen() {
      return t(
        "Disabled on a server reachable from the internet, because streams and sign-in tokens then travel unencrypted.",
      );
    },
    get suggestion() {
      return t("Keep Preferred. Pick Required only after every viewer's app connects over https.");
    },
    get default() {
      return t("Preferred.");
    },
    related: ["remoteAccess", "certFile", "keyFile"],
  },
  trackLatestVersion: {
    get label() {
      return t("Report the latest public PMS version");
    },
    config: "plex.trackLatestVersion",
    get summary() {
      return t(
        "Reports the newest public Plex Media Server version instead of the one Ether is verified against.",
      );
    },
    tier: "expert",
    aliases: ["pms version", "plex update", "newest plex version"],
    get what() {
      return t(
        "On, Ether tells Plex apps it is the newest public Plex Media Server version it knows about, instead of the older version its answers were tested against. Plex apps switch features on by server version.",
      );
    },
    get impact() {
      return t(
        "Apps may switch on features Ether does not support yet and show errors or empty screens. No server load.",
      );
    },
    get bestFor() {
      return t("Testing a new Plex app feature that needs a newer server version.");
    },
    get avoidWhen() {
      return t("You want the most reliable behaviour for viewers.");
    },
    get suggestion() {
      return t("Leave off. Turn on only to test, and turn it back off if an app misbehaves.");
    },
    get default() {
      return t("Off.");
    },
    related: ["latestCompatibilityVersion", "compatibilityVersion"],
  },
  latestCompatibilityVersion: {
    get label() {
      return t("Latest public PMS version");
    },
    config: "plex.latestCompatibilityVersion",
    get summary() {
      return t("The newest public Plex Media Server version Ether has seen. Read only.");
    },
    tier: "expert",
    aliases: ["pms version", "newest plex version"],
    get what() {
      return t(
        "Shows the newest public Plex Media Server version Ether has seen. Ether reports it to Plex apps only when Report the latest public PMS version is on and no override is set.",
      );
    },
    get impact() {
      return t("Display only. No cost.");
    },
    get default() {
      return t("Empty until Ether has looked it up.");
    },
    related: ["trackLatestVersion", "compatibilityVersion"],
  },
  compatibilityVersion: {
    get label() {
      return t("Compatibility version override");
    },
    config: "plex.compatibilityVersion",
    get summary() {
      return t(
        "Forces the Plex server version Ether reports. Leave empty unless a Plex app refuses to connect.",
      );
    },
    tier: "expert",
    aliases: [
      "plex version",
      "app refuses to connect",
      "pms version spoof",
      "incompatible plex app",
    ],
    get what() {
      return t(
        "A valid version number here is the Plex server version Ether reports to Plex apps. It wins over the tracked latest version and over the built-in tested version. Empty or invalid values are ignored.",
      );
    },
    get impact() {
      return t(
        "Plex apps choose features by this number, so a wrong value can hide features or turn on ones Ether lacks.",
      );
    },
    get bestFor() {
      return t("Working around one Plex app that refuses to connect to the reported version.");
    },
    get avoidWhen() {
      return t("Nothing is wrong. The built-in version is the one Ether was tested against.");
    },
    get suggestion() {
      return t("Leave empty.");
    },
    get default() {
      return t("Empty (Ether reports the version it was tested against).");
    },
    related: ["trackLatestVersion", "latestCompatibilityVersion"],
  },
  "use-plex-s-metadata-for-plex-apps": {
    get label() {
      return t("Use Plex's metadata for Plex apps");
    },
    config: "plex.usePlexMetadata",
    get summary() {
      return t("Plex apps show Plex's own details for matched titles. Other apps stay on TMDB.");
    },
    tier: "more",
    aliases: ["plex agent", "plex posters", "tmdb vs plex", "wrong artwork"],
    get what() {
      return t(
        "On, Plex apps show details taken from Plex's own metadata service for titles Ether has matched to Plex. Other apps and the console keep using TMDB. Viewer content limits use the stricter of the TMDB and Plex age ratings.",
      );
    },
    get impact() {
      return t(
        "Uses cached Plex data, so little extra load. Plex apps and other apps can show slightly different titles, summaries or ratings for the same item.",
      );
    },
    get bestFor() {
      return t("Making Plex apps look like they do on a real Plex server.");
    },
    get avoidWhen() {
      return t("You want one set of details in every app.");
    },
    get suggestion() {
      return t("Leave on.");
    },
    get default() {
      return t("On.");
    },
    related: ["showUnwatchedEpisodeCounts"],
  },
  "send-plex-webhooks": {
    get label() {
      return t("Send Plex webhooks");
    },
    config: "plex.disableWebhooks",
    get summary() {
      return t("Posts playback notifications to the webhook URLs saved in your Plex account.");
    },
    tier: "more",
    aliases: ["notifications", "tautulli", "webhook url", "playback events"],
    get what() {
      return t(
        "On, Ether sends playback notifications to the webhook addresses saved in your Plex account, the way a Plex server does. It sends nothing when the Plex app is off or the server is not signed in to Plex.",
      );
    },
    get impact() {
      return t(
        "One small web request to plex.tv per event. Anything listening on those webhooks (automations, trackers) receives the events.",
      );
    },
    get bestFor() {
      return t("Using tools that listen to Plex webhooks.");
    },
    get avoidWhen() {
      return t("You do not use Plex webhooks and want fewer outgoing calls.");
    },
    get default() {
      return t("On.");
    },
  },

  // Away from home
  customUrls: {
    get label() {
      return t("Custom server URLs");
    },
    config: "plex.customUrls",
    get summary() {
      return t("Extra addresses apps outside your home can use to reach this server.");
    },
    tier: "essential",
    aliases: ["domain", "reverse proxy", "public url", "dns name", "external address"],
    get what() {
      return t(
        "Adds your own addresses (for example a reverse proxy name) to the list Ether publishes to plex.tv, so Plex apps outside your home can reach the server there.",
      );
    },
    get impact() {
      return t(
        "Apps will try these addresses, so a wrong one slows the connection. A dead address does not break the others.",
      );
    },
    get bestFor() {
      return t("Servers behind a reverse proxy or with a domain name.");
    },
    get avoidWhen() {
      return t("Apps already connect with the automatic addresses.");
    },
    get suggestion() {
      return t("Add only addresses that work from outside, such as https://plex.example.com.");
    },
    get default() {
      return t("None.");
    },
    related: ["remoteAccess", "publicHost", "publicPort"],
  },
  publicHost: {
    get label() {
      return t("Public host name");
    },
    config: "plex.publicHost",
    get summary() {
      return t(
        "Overrides the detected public address, for example with your reverse proxy's name.",
      );
    },
    tier: "more",
    aliases: ["domain", "dns", "hostname", "reverse proxy name", "external address"],
    get what() {
      return t(
        "Replaces the public address Ether detects for itself with this name or IP, and publishes that instead.",
      );
    },
    get impact() {
      return t("A wrong value makes remote apps unable to find the server.");
    },
    get bestFor() {
      return t("Servers with a fixed domain name or when the detected address is wrong.");
    },
    get avoidWhen() {
      return t("The detected address is correct.");
    },
    get default() {
      return t("Empty (Ether detects the address).");
    },
    related: ["remoteAccess", "publicPort", "customUrls"],
  },
  publicPort: {
    get label() {
      return t("Public port");
    },
    config: "plex.publicPort",
    get summary() {
      return t("The port forwarded on your router. 0 uses the server port.");
    },
    tier: "more",
    aliases: ["port forward", "external port", "router port", "nat"],
    get what() {
      return t(
        "The port Ether publishes for remote access. 0 uses the same port the server listens on. With automatic port mapping on, the router's port is used when the mapping works.",
      );
    },
    get impact() {
      return t("A port that is not forwarded to this server makes remote apps fail to connect.");
    },
    get bestFor() {
      return t("Routers where the outside port differs from the server port.");
    },
    get default() {
      return t("0 (same as the server port).");
    },
    related: ["remoteAccess", "useUpnp", "publicHost"],
  },
  homeNetworks: {
    get label() {
      return t("Home networks");
    },
    config: "server.homeNetworks",
    get summary() {
      return t(
        "Public IPs, subnets or host names that count as home for playback, besides private addresses.",
      );
    },
    tier: "more",
    aliases: ["lan", "local network", "subnet", "cidr", "at home", "remote vs local"],
    get what() {
      return t(
        "Lists extra addresses, networks or host names Ether counts as at home when it decides how to play something, in addition to private addresses.",
      );
    },
    get impact() {
      return t(
        "Clients on these networks are treated like local devices. Listing a network that is really remote gives it local treatment.",
      );
    },
    get bestFor() {
      return t(
        "A home connection whose public address devices see, for example through a VPN or hairpin routing.",
      );
    },
    get avoidWhen() {
      return t("All your devices are on private addresses.");
    },
    get default() {
      return t("None.");
    },
    related: ["trustedProxyCIDRs"],
  },
  trustedProxyCIDRs: {
    get label() {
      return t("Trusted reverse proxies");
    },
    config: "server.trustedProxyCIDRs",
    get summary() {
      return t("Proxies on other machines whose forwarded client addresses Ether should trust.");
    },
    tier: "expert",
    aliases: ["x-forwarded-for", "nginx", "caddy", "traefik", "real client ip", "reverse proxy"],
    get what() {
      return t(
        "Lists the networks of reverse proxies whose forwarded client addresses Ether believes. Without it, Ether sees only the proxy's address for every client.",
      );
    },
    get impact() {
      return t(
        "Trusting too wide a range lets anyone in it fake their address. When the ETHER_TRUSTED_PROXIES environment variable is set, it replaces this list and the field becomes read only.",
      );
    },
    get bestFor() {
      return t("Ether running behind a reverse proxy on another machine.");
    },
    get avoidWhen() {
      return t("Clients connect directly.");
    },
    get suggestion() {
      return t("List only the exact address or the smallest range of your proxy.");
    },
    get default() {
      return t("None.");
    },
    related: ["homeNetworks", "customUrls"],
  },
  certFile: {
    get label() {
      return t("Certificate file");
    },
    config: "plex.certFile",
    get summary() {
      return t("Your own TLS certificate. Empty uses the plex.direct certificate Ether manages.");
    },
    tier: "expert",
    aliases: ["ssl certificate", "tls cert", "https certificate", "pem", "letsencrypt"],
    get what() {
      return t(
        "Uses your own certificate file for encrypted connections instead of the plex.direct certificate Ether obtains and renews. Set the key file too.",
      );
    },
    get impact() {
      return t("You renew it yourself. An expired certificate breaks encrypted connections.");
    },
    get bestFor() {
      return t("Servers with their own domain and certificate.");
    },
    get avoidWhen() {
      return t(
        "The managed certificate works. Behind a reverse proxy the proxy holds the certificate.",
      );
    },
    get default() {
      return t("Empty (Ether manages the certificate).");
    },
    related: ["keyFile", "secureConnections"],
  },
  keyFile: {
    get label() {
      return t("Key file");
    },
    config: "plex.keyFile",
    get summary() {
      return t("The private key that matches the certificate file.");
    },
    tier: "expert",
    aliases: ["private key", "ssl key", "tls key", "pem"],
    get what() {
      return t(
        "The private key that belongs to the certificate file. Both must be set to use your own certificate.",
      );
    },
    get impact() {
      return t(
        "Must be readable by Ether and match the certificate, or encrypted connections fail.",
      );
    },
    get default() {
      return t("Empty.");
    },
    related: ["certFile", "secureConnections"],
  },

  // Plex downloads
  allowFriends: {
    get label() {
      return t("Friends can download");
    },
    config: "downloads.allowFriends",
    get summary() {
      return t("Off lets only you download. A viewer's access policy can still allow or deny it.");
    },
    tier: "essential",
    aliases: ["offline", "sync", "download permission", "mobile downloads", "viewers download"],
    get what() {
      return t(
        "Off, only the owner can download titles for offline use in Plex apps. On, other viewers can too. A viewer's access policy can still allow or deny it for that person.",
      );
    },
    get impact() {
      return t(
        "Each download prepares a file on the server's disk and uses CPU and bandwidth. More viewers means more of both.",
      );
    },
    get bestFor() {
      return t("Family and friends who travel or have poor connections.");
    },
    get avoidWhen() {
      return t("Your server is small or your upload is limited.");
    },
    get suggestion() {
      return t("Turn on only if friends ask, and set a download limit at the same time.");
    },
    get default() {
      return t("Off.");
    },
    related: ["limitUnit", "limitAmount", "noTranscode", "maxConcurrentPerUser", "diskBudgetBytes"],
  },
  limitUnit: {
    get label() {
      return t("Download limit counts");
    },
    config: "downloads.limitUnit",
    get summary() {
      return t("Whether the default download limit for viewers counts titles or GB, or is off.");
    },
    tier: "essential",
    aliases: ["download quota", "download cap", "gb per month", "titles per day"],
    get what() {
      return t(
        "Picks what the default download limit counts for each viewer except you: titles, GB, or nothing (no limit). A viewer's own policy can replace it.",
      );
    },
    get impact() {
      return t("Limits stop one viewer filling the temporary disk space or your bandwidth.");
    },
    get bestFor() {
      return t("Titles for a simple rule, GB when file sizes vary a lot.");
    },
    get default() {
      return t("No limit.");
    },
    related: ["limitAmount", "limitPeriod", "allowFriends"],
  },
  limitAmount: {
    get label() {
      return t("Download limit amount");
    },
    config: "downloads.limitAmount",
    get summary() {
      return t("How many titles or GB each viewer may download per period. 0 is no limit.");
    },
    tier: "essential",
    aliases: ["download quota", "download cap", "how many downloads", "too many downloads"],
    get what() {
      return t(
        "The number of titles or GB each viewer may download in each period. 0 means no limit. The unit and period come from the neighbouring settings.",
      );
    },
    get impact() {
      return t(
        "A viewer who reaches the limit cannot start more downloads until the period resets.",
      );
    },
    get suggestion() {
      return t("Choose a number that fits your upload speed, such as 5 titles a day.");
    },
    get default() {
      return t("0 (no limit).");
    },
    related: ["limitUnit", "limitPeriod"],
  },
  limitPeriod: {
    get label() {
      return t("Download limit period");
    },
    config: "downloads.limitPeriod",
    get summary() {
      return t("Whether the download limit resets daily or monthly.");
    },
    tier: "more",
    aliases: ["quota reset", "daily limit", "monthly limit"],
    get what() {
      return t("Decides whether a viewer's download count starts again each day or each month.");
    },
    get impact() {
      return t("Monthly gives viewers one larger allowance; daily spreads use out.");
    },
    get default() {
      return t("Day.");
    },
    related: ["limitUnit", "limitAmount"],
  },
  noTranscode: {
    get label() {
      return t("No converting for downloads");
    },
    config: "downloads.noTranscode",
    get summary() {
      return t("Downloads use only a version that needs no video conversion, for every viewer.");
    },
    tier: "more",
    aliases: ["direct play downloads", "no conversion", "no transcoding", "original file"],
    get what() {
      return t(
        "Downloads use only a release whose video can be copied without converting it, for every viewer. A viewer's policy can also set this.",
      );
    },
    get impact() {
      return t(
        "Saves a lot of CPU, because Ether only repackages the file. Some titles cannot be downloaded.",
      );
    },
    get bestFor() {
      return t("Servers with little CPU power.");
    },
    get avoidWhen() {
      return t("Viewers need downloads in small sizes for phones.");
    },
    get suggestion() {
      return t("Turn on for a low-power server.");
    },
    get default() {
      return t("Off.");
    },
    related: ["maxHeight", "allowFriends"],
  },
  maxHeight: {
    get label() {
      return t("Highest resolution");
    },
    config: "downloads.maxHeight",
    get summary() {
      return t("Caps downloads at this resolution. 0 means no cap.");
    },
    tier: "essential",
    aliases: [
      "download quality",
      "720p",
      "1080p",
      "4k",
      "download resolution",
      "smaller downloads",
    ],
    get what() {
      return t(
        "Caps the picture height of prepared downloads. A device asking for less still gets less. With 0 Ether sets no cap, and the device decides how large a download can be; 1080 is only the starting value.",
      );
    },
    get impact() {
      return t("Lower values make smaller files, so less disk space and download time.");
    },
    get bestFor() {
      return t("Phones and tablets where 1080p is plenty.");
    },
    get avoidWhen() {
      return t("Viewers download to large screens and want 4K, which this cap blocks.");
    },
    get suggestion() {
      return t("Keep 1080 for most servers, or 720 to save space.");
    },
    get default() {
      return t("1080 (1080p).");
    },
    related: ["noTranscode", "diskBudgetBytes"],
  },
  maxConcurrentPerUser: {
    get label() {
      return t("Downloads at once per viewer");
    },
    config: "downloads.maxConcurrentPerUser",
    get summary() {
      return t("How many downloads one viewer can prepare at the same time. 0 uses 1.");
    },
    tier: "more",
    aliases: ["parallel downloads", "simultaneous downloads", "download queue"],
    get what() {
      return t(
        "Sets how many downloads one viewer can have being prepared at once. Others wait in line. 0 uses 1.",
      );
    },
    get impact() {
      return t(
        "Each one uses CPU and disk space on the server. Higher values let one viewer take more of them.",
      );
    },
    get suggestion() {
      return t("Keep 1 on a home server.");
    },
    get default() {
      return t("1.");
    },
    related: ["diskBudgetBytes", "allowFriends"],
  },
  diskBudgetBytes: {
    get label() {
      return t("Temporary disk space");
    },
    config: "downloads.diskBudgetBytes",
    get summary() {
      return t("Maximum space for prepared downloads. 0 uses the default of 20 GiB.");
    },
    tier: "more",
    aliases: ["download storage", "disk full", "temp space", "download cache size", "free space"],
    get what() {
      return t(
        "Caps the total space the prepared download files may use on the server. 0 uses 20 GiB.",
      );
    },
    get impact() {
      return t(
        "Uses disk in the temporary folder until files are fetched or expire. Downloads wait when the budget is full.",
      );
    },
    get bestFor() {
      return t("Raising it when several viewers download large files together.");
    },
    get avoidWhen() {
      return t("The temporary disk is small.");
    },
    get suggestion() {
      return t("Keep 20 GiB unless the temporary disk is short of space or downloads often wait.");
    },
    get default() {
      return t("20 GiB.");
    },
    related: ["expiry", "maxHeight", "maxConcurrentPerUser"],
  },
  expiry: {
    get label() {
      return t("Keep prepared files for");
    },
    config: "downloads.expiry",
    get summary() {
      return t("A finished download is deleted after this long if the app has not fetched it.");
    },
    tier: "more",
    aliases: ["download cleanup", "delete old downloads", "download retention", "ttl"],
    get what() {
      return t(
        "Deletes a finished download file this long after it is ready if the app has not fetched it.",
      );
    },
    get impact() {
      return t(
        "Shorter frees disk space sooner. A viewer who comes back after it expires has to start the download again.",
      );
    },
    get suggestion() {
      return t("Keep 24 hours.");
    },
    get default() {
      return t("24 hours.");
    },
    related: ["diskBudgetBytes"],
  },

  // Connection hub
  "apps-app-port": {
    get label() {
      return t("Port");
    },
    get summary() {
      return t("The port this app listens on. Saving switches the listener right away.");
    },
    tier: "more",
    aliases: ["listener port", "change port", "tcp port", "port conflict"],
    get what() {
      return t("The port this app answers on. Saving moves it to the new port immediately.");
    },
    get impact() {
      return t(
        "Devices and bookmarks using the old port stop working. The port must be between 1 and 65535.",
      );
    },
    get avoidWhen() {
      return t("Another service uses the port.");
    },
    get default() {
      return t("Set when the app was first turned on.");
    },
    related: ["publishedAddresses"],
  },
  publishedAddresses: {
    get label() {
      return t("Published addresses");
    },
    get summary() {
      return t("Addresses Ether uses in QR codes, invites and share links for this app.");
    },
    tier: "more",
    aliases: ["qr code", "invite link", "share link", "public address", "domain"],
    get what() {
      return t(
        "The addresses Ether puts in QR codes, invitations and share links for this app when it has no request to copy the address from. Each is a web address, either a sub-domain or a path under your main domain.",
      );
    },
    get impact() {
      return t(
        "Wrong addresses give viewers links that do not open. The ETHER_PUBLISHED_ADDRESSES setting overrides it per app.",
      );
    },
    get bestFor() {
      return t("Apps served through a reverse proxy under their own name.");
    },
    get avoidWhen() {
      return t("Viewers reach the app by the same address you use in the console.");
    },
    get default() {
      return t("None.");
    },
    related: ["apps-app-port", "customUrls"],
  },

  // Vela
  "vela-app-name": {
    get label() {
      return t("App name");
    },
    get summary() {
      return t("The name shown instead of Vela in the app, browser tab and installed web app.");
    },
    tier: "more",
    aliases: ["rename", "branding", "white label", "pwa name"],
    get what() {
      return t(
        "Replaces the name Vela in the app, the browser tab and the installed web app. Empty keeps Vela.",
      );
    },
    get impact() {
      return t(
        "Cosmetic. Browsers may keep the old name on an already installed web app for a while.",
      );
    },
    get bestFor() {
      return t("A branded server for family or friends.");
    },
    get default() {
      return t("Vela.");
    },
    related: ["vela-wordmark", "vela-app-icon"],
  },
  "vela-wordmark": {
    get label() {
      return t("Wordmark");
    },
    get summary() {
      return t("An image that replaces the text name in Vela's header and sign-in screen.");
    },
    tier: "more",
    aliases: ["logo", "branding", "header image", "white label"],
    get what() {
      return t(
        "A picture shown in place of the text name in Vela's header and sign-in screen. PNG, SVG or WebP, up to 512 KB and 1024 by 256 px.",
      );
    },
    get impact() {
      return t("Cosmetic. The file is stored on the server.");
    },
    get default() {
      return t("None (the text name is shown).");
    },
    related: ["vela-app-name", "vela-app-icon"],
  },
  "vela-app-icon": {
    get label() {
      return t("App icon");
    },
    get summary() {
      return t("The icon for the browser tab, home screen and installed web app.");
    },
    tier: "more",
    aliases: ["logo", "favicon", "pwa icon", "branding"],
    get what() {
      return t(
        "The icon for the browser tab, the home screen and the installed web app. It must be square (PNG, SVG or WebP) and no larger than 512 KB and 1024 by 1024 px.",
      );
    },
    get impact() {
      return t("Cosmetic. Already installed web apps may show the old icon for a while.");
    },
    get default() {
      return t("The standard Vela icon.");
    },
    related: ["vela-app-name", "vela-wordmark"],
  },
  "vela-password-sign-in": {
    get label() {
      return t("Password sign-in");
    },
    get summary() {
      return t("Lets viewers sign in to Vela with a username and password.");
    },
    tier: "essential",
    aliases: ["login", "username", "credentials", "authentication"],
    get what() {
      return t(
        "Off, Vela hides the username and password form, so viewers must use another method.",
      );
    },
    get impact() {
      return t("Turning off every method locks new sign-ins out of Vela.");
    },
    get avoidWhen() {
      return t("No other sign-in method is on.");
    },
    get suggestion() {
      return t("Leave on, and keep at least one other method on if you turn it off.");
    },
    get default() {
      return t("On.");
    },
    related: ["vela-plex-sign-in", "vela-code-sign-in"],
  },
  "vela-plex-sign-in": {
    get label() {
      return t("Plex sign-in");
    },
    get summary() {
      return t("Lets viewers sign in to Vela with their Plex account.");
    },
    tier: "essential",
    aliases: ["login", "plex account", "single sign-on", "sso", "authentication"],
    get what() {
      return t("Off, Vela hides the Sign in with Plex option. Viewers then use another method.");
    },
    get impact() {
      return t("Viewers who only know their Plex login can no longer sign in to Vela.");
    },
    get avoidWhen() {
      return t("Your viewers rely on their Plex account.");
    },
    get default() {
      return t("On.");
    },
    related: ["vela-password-sign-in", "vela-code-sign-in"],
  },
  "vela-code-sign-in": {
    get label() {
      return t("Code sign-in");
    },
    get summary() {
      return t(
        "Lets viewers approve a short code from the portal or another signed-in Vela device.",
      );
    },
    tier: "essential",
    aliases: ["login", "tv sign in", "device pairing", "pin code", "authentication"],
    get what() {
      return t(
        "Lets a viewer sign in on a TV or new device by approving a short code on the viewer portal or on another device already signed in. It needs the viewer portal address to be set up. This is the same switch as Vela's Quick Connect setting, so turning it off turns that off too.",
      );
    },
    get impact() {
      return t("Saves typing a password on a TV.");
    },
    get bestFor() {
      return t("TVs and game consoles.");
    },
    get default() {
      return t("On.");
    },
    related: ["vela-password-sign-in", "vela-plex-sign-in"],
  },
  "vela-featured-banner": {
    get label() {
      return t("Featured banner");
    },
    get summary() {
      return t("Shows featured titles from the viewer's Home rows at the top of Vela.");
    },
    tier: "more",
    aliases: ["hero", "header carousel", "spotlight", "home banner"],
    get what() {
      return t(
        "Shows a banner of featured titles taken from the viewer's Home rows at the top of Vela. Off removes the banner.",
      );
    },
    get impact() {
      return t("Cosmetic. Applies to every Vela viewer.");
    },
    get default() {
      return t("On.");
    },
    related: ["vela-offer-playlists"],
  },
  "vela-offer-playlists": {
    get label() {
      return t("Offer Playlists");
    },
    get summary() {
      return t("Shows Playlists in Vela. Off keeps saved playlists for later.");
    },
    tier: "more",
    aliases: ["hide playlists", "playlist tab"],
    get what() {
      return t(
        "Shows Playlists in Vela so viewers can build and play them. Off hides them, and playlists already saved are kept.",
      );
    },
    get impact() {
      return t("Only the display changes; no data is deleted.");
    },
    get default() {
      return t("On.");
    },
    related: ["vela-offer-favorites"],
  },
  "vela-offer-favorites": {
    get label() {
      return t("Offer Favorites");
    },
    get summary() {
      return t("Shows Favorites in Vela. Saved favorites still shape recommendations when off.");
    },
    tier: "more",
    aliases: ["hide favorites", "favourites", "hearts"],
    get what() {
      return t(
        "Shows Favorites in Vela so viewers can mark titles. Off hides them in the app, while saved favorites still shape recommendations.",
      );
    },
    get impact() {
      return t("Only the display changes; no data is deleted.");
    },
    get default() {
      return t("On.");
    },
    related: ["vela-offer-playlists"],
  },
  "vela-offer-calendar": {
    get label() {
      return t("Offer Calendar");
    },
    get summary() {
      return t("Shows the Calendar tab in Vela.");
    },
    tier: "more",
    aliases: ["upcoming", "release schedule", "hide calendar", "airing"],
    get what() {
      return t("Shows the Calendar tab in Vela, with upcoming releases and episodes.");
    },
    get impact() {
      return t("Cosmetic. Applies to every Vela viewer.");
    },
    get default() {
      return t("On.");
    },
    related: ["vela-featured-banner"],
  },
  "vela-default-skin": {
    get label() {
      return t("Default skin");
    },
    get summary() {
      return t("The look viewers start with in Vela. They can choose their own.");
    },
    tier: "more",
    aliases: ["theme", "appearance", "look", "colours"],
    get what() {
      return t(
        "Picks the look Vela starts with for every viewer. Viewers can choose their own unless the skin is forced. An unknown or removed skin falls back to Cinematic.",
      );
    },
    get impact() {
      return t("Cosmetic only.");
    },
    get suggestion() {
      return t("Keep Cinematic unless you installed a skin you like.");
    },
    get default() {
      return t("Cinematic.");
    },
    related: ["vela-force-skin"],
  },
  "vela-force-skin": {
    get label() {
      return t("Use this skin for everyone");
    },
    get summary() {
      return t("Locks Vela to the default skin so viewers cannot switch.");
    },
    tier: "more",
    aliases: ["lock theme", "locked appearance", "prevent theme change"],
    get what() {
      return t(
        "On, every Vela client uses the default skin and viewers cannot change it. Off, viewers can pick their own.",
      );
    },
    get impact() {
      return t("Cosmetic only. Applies to every viewer.");
    },
    get bestFor() {
      return t("A single branded look for everyone.");
    },
    get default() {
      return t("Off.");
    },
    related: ["vela-default-skin"],
  },
  "vela-trailer-playback": {
    get label() {
      return t("Trailer playback");
    },
    get summary() {
      return t("Plays trailers on the server, or lets apps load them straight from YouTube.");
    },
    tier: "more",
    aliases: ["youtube", "previews", "trailers not playing"],
    get what() {
      return t(
        "Server (the default) has Ether prepare and play trailers from the server. The other option lets apps load trailers straight from YouTube when they can.",
      );
    },
    get impact() {
      return t(
        "Server playback uses server CPU and bandwidth for each trailer. Direct from YouTube moves that load to the viewer's device and sends their request to YouTube.",
      );
    },
    get bestFor() {
      return t("Direct from YouTube on a small server or many viewers.");
    },
    get avoidWhen() {
      return t("Viewers want no connection to YouTube.");
    },
    get default() {
      return t("Server.");
    },
    related: ["vela-channel-preview"],
  },
  "vela-channel-preview": {
    get label() {
      return t("Channel preview");
    },
    get summary() {
      return t("When Vela starts a live preview stream while browsing Live TV.");
    },
    tier: "more",
    aliases: ["live tv preview", "channel surfing", "hover preview"],
    get what() {
      return t(
        "Chooses when Vela starts a short live preview of a channel while viewers browse Live TV: automatically (the default), only when they press, or never.",
      );
    },
    get impact() {
      return t(
        "Each preview is a live stream that costs server work and a provider connection. Automatic can start several as people scroll.",
      );
    },
    get bestFor() {
      return t("On click or Off if your Live TV source allows few connections.");
    },
    get suggestion() {
      return t("Use On click if your provider limits simultaneous streams.");
    },
    get default() {
      return t("Automatic.");
    },
    related: ["vela-trailer-playback"],
  },

  // Jellyfin and friends
  "apps-quick-connect": {
    get label() {
      return t("Quick Connect");
    },
    get summary() {
      return t("Lets viewers sign in by approving a code in the viewer portal.");
    },
    tier: "essential",
    aliases: ["jellyfin login", "tv sign in", "pairing code", "device login"],
    get what() {
      return t(
        "Lets a viewer sign in on an app by entering a code that they approve in the viewer portal, so they need not type a password on a TV. The console shows this switch on the Jellyfin page only.",
      );
    },
    get impact() {
      return t("No server cost.");
    },
    get bestFor() {
      return t("TVs and boxes.");
    },
    get default() {
      return t("On.");
    },
    related: ["vela-code-sign-in"],
  },
  "jellyfin-web-theme": {
    get label() {
      return t("Theme");
    },
    get summary() {
      return t("The colour theme of Jellyfin Web.");
    },
    tier: "more",
    aliases: ["dark mode", "appearance", "colour scheme", "jellyfin look"],
    get what() {
      return t(
        "Sets the colours of the Jellyfin web app Ether serves. Other Jellyfin apps keep their own look.",
      );
    },
    get impact() {
      return t("Cosmetic. Applies to every viewer using Jellyfin Web.");
    },
    get default() {
      return t("Standard Jellyfin colours.");
    },
    related: ["jellyfin-custom-css"],
  },
  "jellyfin-custom-css": {
    get label() {
      return t("Custom CSS");
    },
    get summary() {
      return t("Extra styles applied to Jellyfin Web. Anyone can read them.");
    },
    tier: "expert",
    aliases: ["styling", "stylesheet", "customise", "appearance"],
    get what() {
      return t(
        "Adds your own style rules (up to 64 KB) to the Jellyfin web app Ether serves, after the theme. CSS over 64 KB is ignored.",
      );
    },
    get impact() {
      return t(
        "Anyone who opens Jellyfin Web can read it, so do not put secrets in it. Bad rules can make pages hard to read.",
      );
    },
    get bestFor() {
      return t("Small visual tweaks.");
    },
    get avoidWhen() {
      return t("You do not know CSS; use a theme instead.");
    },
    get default() {
      return t("Empty.");
    },
    related: ["jellyfin-web-theme"],
  },
};
