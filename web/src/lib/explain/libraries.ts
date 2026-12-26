import { t } from "../../i18n";
import type { Explain } from "./index";

/**
 * Libraries pages. Every row here edits one library, so these are object
 * fields: a key and a summary, no tier, no index row (stage B).
 */
export const entries: Record<string, Explain> = {
  "library-card-shape": {
    get label() {
      return t("Card shape");
    },
    get summary() {
      return t("The shape of this library's poster cards in apps.");
    },
    get what() {
      return t(
        "Sets whether titles in this library show as posters, wide cards or squares in apps. A plugin library can also follow the plugin's own choice.",
      );
    },
    get default() {
      return t("Poster; plugin libraries follow the plugin.");
    },
  },
  "library-plugin-setup": {
    get label() {
      return t("Plugin setup");
    },
    get summary() {
      return t("Finish the plugin's setup before this library can be used.");
    },
    get what() {
      return t(
        "The plugin behind this library needs its setup finished first. Until then the library stays hidden in apps. The button opens the plugin's setup page.",
      );
    },
  },
  "library-kind": {
    get label() {
      return t("Kind");
    },
    get summary() {
      return t("The kind of media this library holds.");
    },
    get what() {
      return t(
        "Shows what the library holds, such as Movies, TV shows, or a plugin's kind. It is read only.",
      );
    },
  },
  "library-own-app-only": {
    get label() {
      return t("Only in its own app");
    },
    get summary() {
      return t("The plugin serves this library itself instead of through the apps listed above.");
    },
    get what() {
      return t(
        "Stops Ether from showing this library in Plex, Jellyfin and the other apps. Only the plugin's own app serves it, through the switches listed below.",
      );
    },
    get avoidWhen() {
      return t("You want the library to appear in your normal apps.");
    },
  },
  "library-collection-source": {
    get label() {
      return t("Collection");
    },
    get summary() {
      return t("The collection this library is built from.");
    },
    get what() {
      return t(
        "This library shows titles from one collection. Open the source row to choose a different collection.",
      );
    },
  },
  "library-details-from": {
    get label() {
      return t("Details from");
    },
    get summary() {
      return t("Where this library gets titles' details and artwork.");
    },
    get what() {
      return t(
        "Picks which metadata service gives titles in this library their details and artwork. Automatic uses the first configured service that supports the library's type. A service that is not set up does not appear.",
      );
    },
    get default() {
      return t("Automatic.");
    },
  },
  "library-name": {
    get label() {
      return t("Name");
    },
    get summary() {
      return t("The name this library shows in the console and apps.");
    },
    get what() {
      return t("Renames the library everywhere it shows. The name cannot be empty.");
    },
  },
  "library-hide-from-apps": {
    get label() {
      return t("Hide from apps");
    },
    get summary() {
      return t("The library stays in this console but disappears from every app.");
    },
    get what() {
      return t(
        "Removes the library from every app while keeping it in this console. Titles, watch history and settings are untouched.",
      );
    },
    get default() {
      return t("Off.");
    },
  },
  "library-sharing": {
    get label() {
      return t("Sharing");
    },
    get summary() {
      return t("Who can see this library, set per viewer under Viewers.");
    },
    get what() {
      return t("Who can see a library is set for each viewer, not here. The button opens Viewers.");
    },
  },
  "library-delete": {
    get label() {
      return t("Delete this library");
    },
    get summary() {
      return t("Removes the library; media and watch history are kept.");
    },
    get what() {
      return t(
        "Takes the library out of the console and the apps. Media, the titles it held and watch history are kept; only the library's own definition is removed.",
      );
    },
    get avoidWhen() {
      return t("You only want to stop showing it: use Hide from apps.");
    },
  },
  "library-sync": {
    get label() {
      return t("Library sync");
    },
    get summary() {
      return t("Shows and runs this library's sync with its source.");
    },
    get what() {
      return t(
        "Shows the last sync of a plugin library with its plugin and lets you run one. If a sync would remove titles, Ether asks whether to keep the existing ones or remove those now missing.",
      );
    },
  },
};
