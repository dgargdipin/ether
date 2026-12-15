import { t } from "../../i18n";
import type { SettingHit } from "../settings-index";

/** Playback rows the main index does not list (stage B3). */
export function rows(): SettingHit[] {
  const playback = t("Playback");
  return [
    {
      key: "translateMissing",
      title: t("Translate missing subtitles with AI"),
      where: `${playback} › ${t("Subtitles")}`,
      href: "/playback/subtitles",
    },
    {
      key: "latencyProfile",
      title: t("Live TV delay"),
      where: `${playback} › ${t("Streams & transcoding")}`,
      href: "/playback/transcoding",
    },
    {
      key: "disc-menus",
      title: t("Disc menus"),
      where: `${playback} › ${t("Streams & transcoding")}`,
      href: "/playback/transcoding",
    },
    {
      key: "disc-menus-java",
      title: t("Blu-ray Java menus"),
      where: `${playback} › ${t("Streams & transcoding")}`,
      href: "/playback/transcoding",
    },
  ];
}
