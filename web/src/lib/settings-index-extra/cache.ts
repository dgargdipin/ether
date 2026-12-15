import { t } from "../../i18n";
import type { SettingHit } from "../settings-index";

/** Cache rows the built-in index does not list. The policy drawer's rows are not reachable by URL, so they are left out. */
export function rows(): SettingHit[] {
  const where = `${t("Cache")} › ${t("Artwork")}`;
  return [{ key: "artwork-budget", title: t("Artwork budget"), where, href: "/cache/artwork" }];
}
