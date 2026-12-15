import { t } from "../i18n";

export const reportReasons = ["fake", "wrong_audio", "out_of_sync", "broken", "other"] as const;

export function reportReasonLabel(reason: string) {
  switch (reason) {
    case "fake":
      return t("Wrong video");
    case "wrong_audio":
      return t("Wrong audio");
    case "out_of_sync":
      return t("Sound out of sync");
    case "broken":
      return t("Won't play");
    default:
      return t("Other");
  }
}
