import { t } from "../../i18n";
import type { SettingHit } from "../settings-index";

/** General, Maintenance and Cluster rows ⌘K could not list before. */
export function rows(): SettingHit[] {
  const general = t("General");
  const backups = t("Backups");
  const hit = (
    key: string,
    title: string,
    where: string,
    href: string,
    more?: string,
  ): SettingHit => ({
    key,
    title,
    where,
    href,
    more,
  });
  const route = (key: string, title: string) =>
    hit(key, title, general, "/server", "how-ether-reaches-the-internet");
  return [
    hit("consolePort", t("Owner console port"), general, "/server"),
    route("proxy-route-indexers", t("Indexers and built-in sites")),
    route("proxy-route-addons", t("Stremio addons and plugins")),
    route("proxy-route-live-tv", t("Live TV and IPTV channels")),
    route("proxy-route-debrid", t("Debrid services and streams")),
    route("proxy-route-usenet", t("Usenet")),
    route("proxy-route-metadata", t("Metadata, artwork, subtitles and the language model")),
    route("proxy-route-plex-tv", t("Plex account services (plex.tv)")),
    route("proxy-route-extras", t("Trailers and extras")),
    hit("clusterWeight", t("Node weight"), t("Cluster"), "/cluster?tab=nodes"),
    hit("back-up-every", t("Back up every"), backups, "/maintenance/backups"),
    hit("snapshots-to-keep", t("Snapshots to keep"), backups, "/maintenance/backups"),
    hit("leave-out-live-tv-media", t("Leave out Live TV media"), backups, "/maintenance/backups"),
    hit("shared-backup-folder", t("Shared backup folder"), backups, "/maintenance/backups"),
    hit("backup-password", t("Backup password"), backups, "/maintenance/backups"),
  ];
}
