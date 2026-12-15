import type { Explain } from "./index";

/**
 * Libraries pages. Every row here edits one library, so these are object
 * fields: a key and a summary, no tier, no index row (stage B).
 */
export const entries: Record<string, Explain> = {
  "library-card-shape": {
    label: "Card shape",
    summary: "The shape of this library's poster cards in apps.",
    what: "Sets whether titles in this library show as posters, wide cards or squares in apps. A plugin library can also follow the plugin's own choice.",
    default: "Poster; plugin libraries follow the plugin.",
  },
  "library-plugin-setup": {
    label: "Plugin setup",
    summary: "Finish the plugin's setup before this library can be used.",
    what: "The plugin behind this library needs its setup finished first. Until then the library stays hidden in apps. The button opens the plugin's setup page.",
  },
  "library-kind": {
    label: "Kind",
    summary: "The kind of media this library holds.",
    what: "Shows what the library holds, such as Movies, TV shows, or a plugin's kind. It is read only.",
  },
  "library-own-app-only": {
    label: "Only in its own app",
    summary: "The plugin serves this library itself instead of through the apps listed above.",
    what: "Stops Ether from showing this library in Plex, Jellyfin and the other apps. Only the plugin's own app serves it, through the switches listed below.",
    avoidWhen: "You want the library to appear in your normal apps.",
  },
  "library-collection-source": {
    label: "Collection",
    summary: "The collection this library is built from.",
    what: "This library is made from one collection, so it holds whatever the collection finds. Change opens the collection to edit its rules.",
  },
  "library-details-from": {
    label: "Details from",
    summary: "Where this library gets titles' details and artwork.",
    what: "Picks which metadata service gives titles in this library their details and artwork. Automatic uses the first configured service that supports the library's type. A service that is not set up does not appear.",
    default: "Automatic.",
  },
  "library-name": {
    label: "Name",
    summary: "The name this library shows in the console and apps.",
    what: "Renames the library everywhere it shows. The name cannot be empty.",
  },
  "library-hide-from-apps": {
    label: "Hide from apps",
    summary: "The library stays in this console but disappears from every app.",
    what: "Removes the library from every app while keeping it in this console. Titles, watch history and settings are untouched.",
    default: "Off.",
  },
  "library-sharing": {
    label: "Sharing",
    summary: "Who can see this library, set per viewer under Viewers.",
    what: "Who can see a library is set for each viewer, not here. The button opens Viewers.",
  },
  "library-delete": {
    label: "Delete this library",
    summary: "Removes the library; media and watch history are kept.",
    what: "Takes the library out of the console and the apps. Media, the titles it held and watch history are kept; only the library's own definition is removed.",
    avoidWhen: "You only want to stop showing it: use Hide from apps.",
  },
  "library-sync": {
    label: "Library sync",
    summary: "Shows and runs this library's sync with its source.",
    what: "Shows the last sync of a plugin library with its plugin and lets you run one. If a sync would remove titles, Ether asks whether to keep the existing ones or remove those now missing.",
  },
  "library-catalogue-sources": {
    label: "Catalogue sources",
    summary: "Where this library's titles come from.",
    what: "Lists where this library's titles come from. A built-in library has a fixed source and a plugin library takes its titles from the plugin. Other libraries let you choose sources, and the Manage link opens the service's own page.",
  },
};
