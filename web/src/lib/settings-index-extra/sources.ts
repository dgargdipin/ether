import { t } from "../../i18n";
import type { SettingHit } from "../settings-index";

/** Sources rows ⌘K could not list before (hand-built rows keyed in stage B6). */
export function rows(): SettingHit[] {
  const usenet = t("Usenet");
  const health = t("Usenet release health");
  const healthHref = "/sources/usenet?section=release-health";
  return [
    { key: "usenet-server-load", title: t("Server load"), where: usenet, href: "/sources/usenet" },
    {
      key: "serveArticlePrefix",
      title: t("Send article starts early"),
      where: usenet,
      href: "/sources/usenet",
    },
    {
      key: "stagedHealth",
      title: t("Start playback before the Usenet check finishes"),
      where: usenet,
      href: "/sources/usenet",
    },
    {
      key: "release-health-lookup",
      title: t("Look up releases before playback"),
      where: health,
      href: healthHref,
    },
    {
      key: "release-health-report",
      title: t("Report confirmed outcomes to the hub"),
      where: health,
      href: healthHref,
    },
    {
      key: "release-health-play-events",
      title: t("Publish release play outcomes to Flows"),
      where: health,
      href: healthHref,
    },
    {
      key: "addon-streams-open-links",
      title: t("Let availability checks open add-on streams"),
      where: t("Indexers"),
      href: "/sources/indexers",
    },
  ];
}
