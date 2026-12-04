import { getLocale, t } from "../../i18n";
import { formatBitrate } from "../../lib/format";
import type { UploadBudgetStatus } from "../../lib/types";

function rate(kbps: number): string {
  return formatBitrate(kbps * 1000);
}

export function configuredUploadBudgetLabel(kbps: number): string {
  return t("Upload budget {rate} (configured)", { rate: rate(kbps) });
}

export function uploadBudgetUsage(status: UploadBudgetStatus): string {
  const sources = status.etherRemoteKbps > 0 ? ["Ether"] : [];
  for (const server of status.otherServers ?? []) {
    if (server.bandwidthKbps > 0 && server.name) sources.push(server.name);
  }
  return sources.length
    ? t("{used} of {total} in use by {sources}", {
        used: rate(status.totalUsedKbps),
        total: rate(status.usableKbps),
        sources: new Intl.ListFormat(getLocale()).format(sources),
      })
    : "";
}
