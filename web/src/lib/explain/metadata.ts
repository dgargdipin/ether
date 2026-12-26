import { t } from "../../i18n";
import type { Explain } from "./index";

/**
 * Metadata pages (Ratings; Artwork, Episode order and Manual titles have no
 * settings rows). Stage B: label, summary and tier only. Ratings settings are
 * stored by their own endpoint, not in the config, so no `config` here.
 */
export const entries: Record<string, Explain> = {
  "ratings-provider": {
    get label() {
      return t("Provider");
    },
    get summary() {
      return t("Where IMDb and Rotten Tomatoes scores come from: OMDb or MDBList.");
    },
    tier: "essential",
    aliases: ["omdb", "mdblist", "imdb", "rotten tomatoes", "scores"],
    get what() {
      return t(
        "Ether asks this service for IMDb and Rotten Tomatoes scores and keeps them for the badges on posters and for the ratings Plex apps show. The same answer also carries the title's US content rating (such as TV-G), which Ether uses for titles TMDB leaves unrated. Only OMDb and MDBList are supported.",
      );
    },
    get impact() {
      return t(
        "One web request per title when its score is missing or older than the cache time, sent to the provider with your key. OMDb refuses requests once its daily limit is spent and MDBList does the same when its quota is spent: Ether then pauses lookups until you save these settings or the provider answers again. Changing the provider does not delete the scores already cached.",
      );
    },
    get bestFor() {
      return t(
        "OMDb when you only want IMDb and Rotten Tomatoes critics scores. MDBList when you also want the Rotten Tomatoes audience score.",
      );
    },
    get avoidWhen() {
      return t("Without a key for the chosen provider: no scores are looked up.");
    },
    get suggestion() {
      return t(
        "Pick the provider you already have a key for. Choose MDBList if you want the Rotten Tomatoes audience score as a Plex rating.",
      );
    },
    get default() {
      return t("OMDb.");
    },
    related: ["ratings-api-key", "ratings-backup-provider", "ratings-keep-scores-for"],
  },
  "ratings-api-key": {
    get label() {
      return t("API key");
    },
    get summary() {
      return t("Your key for the chosen ratings provider.");
    },
    tier: "essential",
    aliases: ["omdb key", "mdblist key", "token", "imdb key"],
    get what() {
      return t(
        "The key Ether sends to the chosen provider with every score lookup. It is stored encrypted and the page only ever shows a placeholder once it is saved. Ratings cannot be turned on without a key.",
      );
    },
    get impact() {
      return t(
        "Lookups use your own quota at the provider, not Ether's. If the provider rejects the key, lookups pause for one hour and then resume by themselves, so they are tried and refused again until the key is fixed. Saving settings ends the pause early.",
      );
    },
    get avoidWhen() {
      return t(
        "Do not paste the key for the other provider: each provider keeps its own key, and switching the provider switches the key field.",
      );
    },
    get default() {
      return t("Empty.");
    },
    related: ["ratings-provider"],
  },
  "ratings-backup-provider": {
    get label() {
      return t("Backup ratings provider");
    },
    get summary() {
      return t("A second provider Ether asks when the first has no score.");
    },
    tier: "more",
    aliases: ["fallback ratings", "second provider", "omdb", "mdblist"],
    get what() {
      return t(
        "A second provider Ether asks only when the first provider's answer lacks a score you chose for the main or second Plex rating. Scores the first provider returned are kept; the backup fills in the missing sources only. It must differ from the main provider and needs its own key.",
      );
    },
    get impact() {
      return t(
        "Up to one extra request per title, only when the first provider has no score for a chosen source. This spends quota at both providers. Scores are cached per provider pair.",
      );
    },
    get bestFor() {
      return t(
        "Choosing a score one provider cannot supply, such as Rotten Tomatoes audience (MDBList only) alongside IMDb.",
      );
    },
    get avoidWhen() {
      return t(
        "When the main provider already supplies both scores you chose: the backup is never asked.",
      );
    },
    get suggestion() {
      return t("Leave off unless the main provider leaves gaps in the scores you picked.");
    },
    get default() {
      return t("None.");
    },
    related: [
      "ratings-provider",
      "ratings-backup-api-key",
      "ratings-plex-rating",
      "ratings-plex-audience-rating",
    ],
  },
  "ratings-backup-api-key": {
    get label() {
      return t("Backup API key");
    },
    get summary() {
      return t("Your key for the backup ratings provider.");
    },
    tier: "more",
    aliases: ["fallback key", "second api key", "token"],
    get what() {
      return t(
        "The key Ether sends to the backup provider. It is stored encrypted. Saving a backup provider without a key is refused.",
      );
    },
    get impact() {
      return t("Lookups use your own quota at the backup provider.");
    },
    get default() {
      return t("Empty.");
    },
    related: ["ratings-backup-provider"],
  },
  "ratings-plex-rating": {
    get label() {
      return t("Plex rating");
    },
    get summary() {
      return t("Which score shows as the main rating on a title's page.");
    },
    tier: "more",
    aliases: ["imdb", "rotten tomatoes", "critic score", "poster rating", "badge"],
    get what() {
      return t(
        "Chooses which score fills the main rating slot that Plex apps show on a title's page: IMDb, Rotten Tomatoes critics or Rotten Tomatoes audience (MDBList). If the title has no cached score from that source, the setting for a missing rating decides what is shown. Keeping the catalogue default leaves the slot as it is.",
      );
    },
    get impact() {
      return t(
        "No extra requests by itself: it picks among scores already looked up. Takes effect for each title as its page is next built.",
      );
    },
    get bestFor() {
      return t("Showing the score your viewers trust most as the first rating.");
    },
    get suggestion() {
      return t("Rotten Tomatoes critics is the default and works with either provider.");
    },
    get default() {
      return t("Rotten Tomatoes critics.");
    },
    related: ["ratings-plex-audience-rating", "ratings-when-missing", "ratings-provider"],
  },
  "ratings-plex-audience-rating": {
    get label() {
      return t("Plex audience rating");
    },
    get summary() {
      return t("Which score shows as the second rating beside the main one.");
    },
    tier: "more",
    aliases: ["popcorn", "audience score", "imdb", "second rating"],
    get what() {
      return t(
        "Chooses which score fills the second rating slot beside the main one. It has the same choices as the main rating plus None, which leaves the second slot empty.",
      );
    },
    get impact() {
      return t("No extra requests by itself: it picks among scores already looked up.");
    },
    get bestFor() {
      return t("None when you want a single rating shown, or IMDb beside Rotten Tomatoes critics.");
    },
    get suggestion() {
      return t("IMDb: it is the default and both providers supply it.");
    },
    get default() {
      return t("IMDb.");
    },
    related: ["ratings-plex-rating", "ratings-when-missing", "ratings-backup-provider"],
  },
  "ratings-when-missing": {
    get label() {
      return t("When a rating is missing");
    },
    get summary() {
      return t("Whether a title with no provider score shows the catalogue rating or none.");
    },
    tier: "more",
    aliases: ["no score", "blank rating", "fallback rating", "unrated"],
    get what() {
      return t(
        "Decides what a rating slot shows for a title that has no score from the source you chose. Using the catalogue rating shows the TMDB score (rounded to one decimal) when TMDB has votes for the title. Showing no rating leaves the slot empty, so a TMDB score is never passed off as IMDb or Rotten Tomatoes.",
      );
    },
    get impact() {
      return t(
        "No requests and no cost. Affects only titles the provider has no score for, mostly new, obscure or unreleased ones.",
      );
    },
    get bestFor() {
      return t(
        "Show no rating when you want every visible score to come from the provider you chose.",
      );
    },
    get suggestion() {
      return t(
        "Use catalogue rating, so new titles still show a score; the TMDB score is labelled as TMDB.",
      );
    },
    get default() {
      return t("Use catalogue rating.");
    },
    related: ["ratings-plex-rating", "ratings-plex-audience-rating"],
  },
  "ratings-keep-scores-for": {
    get label() {
      return t("Keep scores for");
    },
    get summary() {
      return t("Hours before a title's scores are looked up again.");
    },
    tier: "more",
    aliases: ["ratings cache", "score refresh", "stale ratings", "cache time"],
    get what() {
      return t(
        "How many hours a title's scores are trusted before Ether asks the provider again. It accepts 1 to 2160 hours (90 days). A title is looked up again the next time it is needed once its scores are older than this, and a background pass refreshes titles missing a recent answer.",
      );
    },
    get impact() {
      return t(
        "A shorter time keeps scores current but spends more of your provider quota and makes more outgoing requests. A longer time uses less quota and shows older scores.",
      );
    },
    get bestFor() {
      return t(
        "Longer times for a large library or a free provider plan. Shorter times only when you watch scores change, such as for new releases.",
      );
    },
    get suggestion() {
      return t("Keep 168 hours (7 days); raise it if your provider's quota runs out.");
    },
    get default() {
      return t("168 hours (7 days).");
    },
    related: ["ratings-provider"],
  },
};
