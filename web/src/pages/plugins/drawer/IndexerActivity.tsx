import { t } from "../../../i18n";
import { apiFetch } from "../../../lib/api";
import { formatNumber } from "../../../lib/format";
import { useAsync } from "../../../lib/hooks";
import type { PluginDetail } from "../types";

type ActivityTotals = {
  searches: number;
  successes: number;
  grabs: number;
  grabSuccess: number;
  latencyMs: number;
};

export function isIndexerSource(detail: PluginDetail): boolean {
  return (
    detail.manifest.ether?.contributes?.source?.class === "indexer" &&
    !detail.manifest.resources?.some(
      (resource) => (typeof resource === "string" ? resource : resource.name) === "stream",
    )
  );
}

export function useIndexerActivity(pluginId: string | undefined) {
  return useAsync(
    (signal) =>
      pluginId
        ? apiFetch<ActivityTotals>(`/plugins/${encodeURIComponent(pluginId)}/indexer-activity`, {
            signal,
          })
        : Promise.resolve(undefined),
    [],
    pluginId,
  );
}

export type IndexerActivityState = Pick<ReturnType<typeof useIndexerActivity>, "data" | "error">;

export function IndexerActivity({ state }: { state: IndexerActivityState }) {
  const activity = state.data;
  if (!activity || (!activity.searches && !activity.grabs)) {
    return (
      <p className="text-sm text-fg-muted" role="status">
        {state.error ? t("Could not load activity.") : activity ? t("No activity") : t("Loading…")}
      </p>
    );
  }

  const metrics = [
    { label: t("Searches"), value: formatNumber(activity.searches, 0) },
    { label: t("Searches with results"), value: formatNumber(activity.successes, 0) },
    { label: t("Downloads"), value: formatNumber(activity.grabs, 0) },
    { label: t("Successful downloads"), value: formatNumber(activity.grabSuccess, 0) },
    {
      label: t("Average search time"),
      value: activity.searches
        ? t("{ms} ms", { ms: formatNumber(activity.latencyMs / activity.searches, 0) })
        : "—",
    },
  ];
  return (
    <dl className="grid grid-cols-2 gap-x-4 gap-y-3 sm:grid-cols-3">
      {metrics.map(({ label, value }) => (
        <div key={label}>
          <dt className="text-xs text-fg-muted">{label}</dt>
          <dd className="text-sm font-medium tabular-nums text-fg">{value}</dd>
        </div>
      ))}
    </dl>
  );
}
