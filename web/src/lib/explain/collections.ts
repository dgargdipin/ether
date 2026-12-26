import { t } from "../../i18n";
import type { Explain } from "./index";

/** Collections object fields (one collection source in its editor). Stage B10. */
export const entries: Record<string, Explain> = {
  "collection-source-stored-metadata-only": {
    get label() {
      return t("Use stored metadata only");
    },
    get summary() {
      return t("Match using metadata already stored by Ether.");
    },
    get what() {
      return t(
        "Ether builds this collection only from titles it already holds in its catalogue. It does not ask TMDB for more matches, and it skips looking up names such as keywords. Streaming-provider rules and upcoming-release collections cannot be used with it.",
      );
    },
    get impact() {
      return t(
        "Builds faster and makes no outside requests. Results can miss titles whose details Ether has not fetched yet.",
      );
    },
    get bestFor() {
      return t(
        "A collection of what is already in your catalogue, such as a genre or studio shelf.",
      );
    },
    get avoidWhen() {
      return t(
        "You need complete results from TMDB, such as keyword, cast or streaming-provider rules.",
      );
    },
    get default() {
      return t("On for the built-in genre and studio collections.");
    },
  },
};
