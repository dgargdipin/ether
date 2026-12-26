import { t } from "../../i18n";
import type { Explain } from "./index";
/**
 * Account pages under /me (stage B9). Every row edits the signed-in person's own account: object fields,
 * a key and a summary, no tier, no index row, no config path.
 */
export const entries: Record<string, Explain> = {
  "me-favourite-episode-alerts": {
    get label() {
      return t("New episodes from favourite shows");
    },
    get summary() {
      return t("Alerts the viewer when a show they favourited has a new episode.");
    },
    get what() {
      return t(
        "Ether looks at the shows this viewer has favourited and sends them an alert when a new episode airs. Turning it on starts a fresh baseline: episodes that already aired are not announced. Only episodes of currently favourited, visible shows count.",
      );
    },
    get impact() {
      return t("A small scan on a regular schedule. Alerts go to this viewer only.");
    },
    get bestFor() {
      return t("A viewer who follows weekly shows.");
    },
  },
  "me-favourites-playlist": {
    get label() {
      return t("Favourites playlist in Plex");
    },
    get summary() {
      return t("Shows the viewer's favourites as a playlist in Plex.");
    },
    get what() {
      return t(
        "Ether shows the viewer's favourite titles as a marked playlist named Favorites in Plex. The playlist is built from the viewer's favourites each time, so adding or removing a favourite changes it; no second list is kept.",
      );
    },
    get bestFor() {
      return t("Viewers who use Plex apps that show playlists but not favourites.");
    },
  },
  "me-trakt": {
    get label() {
      return t("Trakt");
    },
    get summary() {
      return t("Connects or disconnects the signed-in person's Trakt account.");
    },
    get what() {
      return t(
        "Links the signed-in person's own Trakt account. Ether shows a code to approve on Trakt; Connect starts it, Cancel stops it, and a declined or expired code needs a new one. Disconnect unlinks the account.",
      );
    },
    get impact() {
      return t("Checking for approval is rate limited, so too many tries gives a wait message.");
    },
    related: ["viewer-trakt-connection", "trakt-watchlists"],
  },
  "me-seasonal-themes": {
    get label() {
      return t("Show seasonal themes");
    },
    get summary() {
      return t(
        "Holiday and birthday decorations on the account page. Only this person sees the choice.",
      );
    },
    get what() {
      return t(
        "Switches the holiday and birthday decorations on this person's own account page on or off, and lets them switch off single occasions. Occasions the server marks as always on cannot be switched off. The choice is saved per person.",
      );
    },
    get bestFor() {
      return t("People who find decorations distracting.");
    },
  },
  "me-account-username": {
    get label() {
      return t("Username");
    },
    get summary() {
      return t("The username the signed-in person uses to sign in.");
    },
  },
  "me-account-current-password": {
    get label() {
      return t("Current password");
    },
    get summary() {
      return t("Confirms the existing password before it is changed.");
    },
    get what() {
      return t(
        "Ether checks this against the stored password before it accepts a new one. A wrong password stops the change.",
      );
    },
    related: ["me-account-new-password"],
  },
  "me-account-new-password": {
    get label() {
      return t("New password");
    },
    get summary() {
      return t("The new password, at least 12 characters.");
    },
    get what() {
      return t(
        "Sets a new password for the signed-in person. It must be at least 12 characters (bytes) and is stored only as a salted hash.",
      );
    },
  },
};
