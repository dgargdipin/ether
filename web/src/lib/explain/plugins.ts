import { t } from "../../i18n";
import type { Explain } from "./index";

/**
 * Plugins pages. Every keyed row edits one plugin (install drawer, setup tab,
 * catalogue tab), so these are object fields: a key and a summary, no tier,
 * no index row (stage B).
 */
export const entries: Record<string, Explain> = {
  "plugin-install-allow-lan": {
    get label() {
      return t("Allow local network address");
    },
    get summary() {
      return t("Confirms the plugin being installed runs on a device you trust on your network.");
    },
    get what() {
      return t(
        "Installing a plugin from a link normally refuses addresses on your own network. Turning this on for this install lets Ether fetch the plugin's files from that address, and records that the plugin may reach its own local host. Link-local metadata addresses stay blocked.",
      );
    },
    get impact() {
      return t(
        "No cost. It widens what this one plugin can reach: a plugin on your network can talk to other devices there.",
      );
    },
    get bestFor() {
      return t(
        "A plugin you run yourself on another machine at home, such as a server in a container.",
      );
    },
    get avoidWhen() {
      return t("Any link you did not set up yourself, or a plugin from a source you do not trust.");
    },
    get suggestion() {
      return t("Leave off unless the plugin address is on your own network.");
    },
    get default() {
      return t("Off.");
    },
    related: ["plugin-install-shadow-mode", "plugin-permission"],
  },
  "plugin-install-shadow-mode": {
    get label() {
      return t("Shadow mode");
    },
    get summary() {
      return t(
        "Runs the new plugin first with its changes recorded but not applied to collections or watch state.",
      );
    },
    get what() {
      return t(
        "The plugin installs and runs, but what it would change is written to its journal instead of being applied. Its writes to Ether's collections and similar data, its notifications and its flow actions are only recorded. A shadow plugin is also skipped when Ether picks what to play.",
      );
    },
    get impact() {
      return t(
        "Nothing the plugin does takes effect while it is on. You turn it off later to let it act for real.",
      );
    },
    get bestFor() {
      return t(
        "Trying a plugin that edits collections, watch state or playback choices, to review its journal before trusting it.",
      );
    },
    get avoidWhen() {
      return t(
        "Source or catalogue plugins you want to use straight away: their results are not applied while shadowed.",
      );
    },
    get suggestion() {
      return t("Turn on for a plugin you have not used before that changes your library.");
    },
    get default() {
      return t("Off.");
    },
    related: ["plugin-permission", "plugin-auto-update"],
  },
  "plugin-auto-update": {
    get label() {
      return t("Auto-update");
    },
    get summary() {
      return t("Installs new versions of this plugin that ask for no new access.");
    },
    get what() {
      return t(
        "When a newer version of a verified plugin is found, Ether installs it without asking, as long as it asks for no new permissions. If the new version wants more access, or the plugin is not verified, it waits for you to approve.",
      );
    },
    get impact() {
      return t("The plugin can change behaviour without you being there.");
    },
    get bestFor() {
      return t("Plugins from the verified catalogue that you rely on and keep current.");
    },
    get avoidWhen() {
      return t("A plugin you have tuned or that must stay on one version.");
    },
    get suggestion() {
      return t("On for verified plugins you trust; off for the rest.");
    },
    related: ["plugin-permission", "plugin-install-shadow-mode"],
  },
  "plugin-permission": {
    get label() {
      return t("Permission");
    },
    get summary() {
      return t("Allows or blocks one kind of access this plugin was granted.");
    },
    get what() {
      return t(
        "Each row is one kind of access the plugin was given when installed. Turning it off blocks that access straight away, even while the plugin is running. Calls that need it then fail.",
      );
    },
    get impact() {
      return t(
        "The plugin may stop working fully. Nothing is uninstalled and you can turn it back on.",
      );
    },
    get bestFor() {
      return t(
        "Cutting back what a plugin can reach, such as network access, without removing the plugin.",
      );
    },
    get avoidWhen() {
      return t("Features you use depend on it: they fail rather than degrade.");
    },
    get suggestion() {
      return t("Leave every row on unless you have a reason to block one.");
    },
    get default() {
      return t("On for everything granted at install.");
    },
    related: ["plugin-install-allow-lan", "plugin-auto-update"],
  },
  "plugin-catalogue-library": {
    get label() {
      return t("Catalogue library");
    },
    get summary() {
      return t("A library this catalogue plugin fills, with its settings.");
    },
    get what() {
      return t(
        "A library filled by this plugin, with the number of stored items and its last sync result. Sync now asks the plugin for what changed since the last time. Full re-sync walks the whole catalogue again and removes items the plugin no longer lists after two complete walks.",
      );
    },
    get impact() {
      return t(
        "A sync makes requests to the plugin and the source behind it. A full re-sync takes longer. If a sync would remove more than half of the library's items, it stops and asks you what to do.",
      );
    },
    get bestFor() {
      return t("Sync now after the source changed. Full re-sync when items look stale or missing.");
    },
    get suggestion() {
      return t("Use Sync now. Full re-sync only when it fails to fix the library.");
    },
  },
  "plugin-catalogue-source": {
    get label() {
      return t("Catalogue source");
    },
    get summary() {
      return t("One catalogue this plugin offers for libraries to use.");
    },
    get what() {
      return t(
        "A catalogue the plugin offers for libraries to use, with its item count and health. Sync now reloads the catalogue from the plugin.",
      );
    },
    get impact() {
      return t("One refresh of that catalogue from the source.");
    },
  },
  "plugin-catalogue-setup": {
    get label() {
      return t("Setup");
    },
    get summary() {
      return t("Opens this plugin's setup.");
    },
    get what() {
      return t("Opens the plugin's own setup screen, where its connection and options are set.");
    },
  },
};
