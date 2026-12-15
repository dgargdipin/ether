import type { Explain } from "./index";

/**
 * Plugins pages. Every keyed row edits one plugin (install drawer, setup tab,
 * catalogue tab), so these are object fields: a key and a summary, no tier,
 * no index row (stage B).
 */
export const entries: Record<string, Explain> = {
  "plugin-install-allow-lan": {
    label: "Allow local network address",
    summary: "Confirms the plugin being installed runs on a device you trust on your network.",
    what: "Installing a plugin from a link normally refuses addresses on your own network. Turning this on for this install lets Ether fetch the plugin's files from that address, and records that the plugin may reach its own local host. Link-local metadata addresses stay blocked.",
    impact:
      "No cost. It widens what this one plugin can reach: a plugin on your network can talk to other devices there.",
    bestFor:
      "A plugin you run yourself on another machine at home, such as a server in a container.",
    avoidWhen: "Any link you did not set up yourself, or a plugin from a source you do not trust.",
    suggestion: "Leave off unless the plugin address is on your own network.",
    default: "Off.",
    related: ["plugin-install-shadow-mode", "plugin-permission"],
  },
  "plugin-install-shadow-mode": {
    label: "Shadow mode",
    summary:
      "Runs the new plugin first with its changes recorded but not applied to collections or watch state.",
    what: "The plugin installs and runs, but what it would change is written to its journal instead of being applied. Its writes to Ether's collections and similar data, its notifications and its flow actions are only recorded. A shadow plugin is also skipped when Ether picks what to play.",
    impact:
      "Nothing the plugin does takes effect while it is on. You turn it off later to let it act for real.",
    bestFor:
      "Trying a plugin that edits collections, watch state or playback choices, to review its journal before trusting it.",
    avoidWhen:
      "Source or catalogue plugins you want to use straight away: their results are not applied while shadowed.",
    suggestion: "Turn on for a plugin you have not used before that changes your library.",
    default: "Off.",
    related: ["plugin-permission", "plugin-auto-update"],
  },
  "plugin-auto-update": {
    label: "Auto-update",
    summary: "Installs new versions of this plugin that ask for no new access.",
    what: "When a newer version of a verified plugin is found, Ether installs it without asking, as long as it asks for no new permissions. If the new version wants more access, or the plugin is not verified, it waits for you to approve.",
    impact: "The plugin can change behaviour without you being there.",
    bestFor: "Plugins from the verified catalogue that you rely on and keep current.",
    avoidWhen: "A plugin you have tuned or that must stay on one version.",
    suggestion: "On for verified plugins you trust; off for the rest.",
    related: ["plugin-permission", "plugin-install-shadow-mode"],
  },
  "plugin-permission": {
    label: "Permission",
    summary: "Allows or blocks one kind of access this plugin was granted.",
    what: "Each row is one kind of access the plugin was given when installed. Turning it off blocks that access straight away, even while the plugin is running. Calls that need it then fail.",
    impact:
      "The plugin may stop working fully. Nothing is uninstalled and you can turn it back on.",
    bestFor:
      "Cutting back what a plugin can reach, such as network access, without removing the plugin.",
    avoidWhen: "Features you use depend on it: they fail rather than degrade.",
    suggestion: "Leave every row on unless you have a reason to block one.",
    default: "On for everything granted at install.",
    related: ["plugin-install-allow-lan", "plugin-auto-update"],
  },
  "plugin-catalogue-library": {
    label: "Catalogue library",
    summary: "A library this catalogue plugin fills, with its settings.",
    what: "A library filled by this plugin, with the number of stored items and its last sync result. Sync now asks the plugin for what changed since the last time. Full re-sync walks the whole catalogue again and removes items the plugin no longer lists after two complete walks.",
    impact:
      "A sync makes requests to the plugin and the source behind it. A full re-sync takes longer. If a sync would remove more than half of the library's items, it stops and asks you what to do.",
    bestFor: "Sync now after the source changed. Full re-sync when items look stale or missing.",
    suggestion: "Use Sync now. Full re-sync only when it fails to fix the library.",
  },
  "plugin-catalogue-source": {
    label: "Catalogue source",
    summary: "One catalogue this plugin offers for libraries to use.",
    what: "A catalogue the plugin offers for libraries to use, with its item count and health. Sync now reloads the catalogue from the plugin.",
    impact: "One refresh of that catalogue from the source.",
  },
  "plugin-catalogue-setup": {
    label: "Setup",
    summary: "Opens this plugin's setup.",
    what: "Opens the plugin's own setup screen, where its connection and options are set.",
  },
};
