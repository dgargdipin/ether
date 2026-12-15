import { t } from "../../i18n";
import type { SettingHit } from "../settings-index";

/** Apps rows ⌘K could not list before (hand-built rows keyed in stage B). */
export function rows(): SettingHit[] {
  const apps = t("Apps");
  const vela = `${apps} › Vela`;
  const jellyfin = `${apps} › Jellyfin`;
  const hit = (key: string, title: string, where: string, href: string): SettingHit => ({
    key,
    title,
    where,
    href,
  });
  return [
    hit("vela-app-name", t("App name"), vela, "/apps/vela"),
    hit("vela-wordmark", t("Wordmark"), vela, "/apps/vela"),
    hit("vela-app-icon", t("App icon"), vela, "/apps/vela"),
    hit("vela-password-sign-in", t("Password"), vela, "/apps/vela"),
    hit("vela-plex-sign-in", t("Plex"), vela, "/apps/vela"),
    hit("vela-code-sign-in", t("Code"), vela, "/apps/vela"),
    hit("vela-featured-banner", t("Featured banner"), vela, "/apps/vela"),
    hit("vela-offer-playlists", t("Offer Playlists"), vela, "/apps/vela"),
    hit("vela-offer-favorites", t("Offer Favorites"), vela, "/apps/vela"),
    hit("vela-offer-calendar", t("Offer Calendar"), vela, "/apps/vela"),
    hit("vela-default-skin", t("Default skin"), vela, "/apps/vela"),
    hit("vela-force-skin", t("Use this skin for everyone"), vela, "/apps/vela"),
    hit("vela-trailer-playback", t("Trailer playback"), vela, "/apps/vela"),
    hit("vela-channel-preview", t("Channel preview"), vela, "/apps/vela"),
    hit("apps-quick-connect", t("Quick Connect"), jellyfin, "/apps/jellyfin"),
    hit("jellyfin-web-theme", t("Theme"), jellyfin, "/apps/jellyfin"),
    hit("jellyfin-custom-css", t("Custom CSS"), jellyfin, "/apps/jellyfin"),
    hit("send-plex-webhooks", t("Send Plex webhooks"), "Plex", "/apps/plex/account"),
  ];
}
