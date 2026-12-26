import { DashboardPanel } from "@braedonsaunders/appkit-dashboard/primitives";
import { EmptyState, Select } from "@braedonsaunders/appkit-ui";
import { ChevronRight, Clock, Eye, Layers, PlayCircle } from "lucide-react";
import { useSearchParams } from "react-router-dom";
import { CompactTrend } from "../../components/charts";
import { Drawer } from "../../components/Drawer";
import { ErrorPanel, LoadingRows } from "../../components/feedback";
import { Kpi, KpiRow } from "../../components/Kpi";
import { PagedTable, type PagedColumn } from "../../components/PagedTable";
import { t, tn } from "../../i18n";
import { pagedTableLabels } from "../../i18n/appkit-labels";
import { apiFetch } from "../../lib/api";
import type {
  RecommendationCounts,
  RecommendationDetail,
  RecommendationGroup,
  RecommendationReport,
  RecommendationRow,
  RecommendationTitle,
} from "../../lib/contract";
import { formatNumber, formatPercent } from "../../lib/format";
import { useAsync } from "../../lib/hooks";
import type { EtherUser } from "../../lib/types";

const periods = ["7", "30", "90"] as const;
function useRecommendationParams() {
  const [params, setParams] = useSearchParams();
  const period = params.get("days");
  const days = period === "7" || period === "90" ? period : "30";
  const update = (key: string, value: string) =>
    setParams(
      (prev) => {
        const next = new URLSearchParams(prev);
        if (value) next.set(key, value);
        else next.delete(key);
        if (key === "viewer") next.delete("row");
        return next;
      },
      { preventScrollReset: true },
    );
  return { days, viewer: params.get("viewer") ?? "", kind: params.get("row") ?? "", update };
}

/** Period and viewer, in the same place and style as the Viewing and Delivery filters. */
export function RecommendationPeriod({ viewers }: { viewers: EtherUser[] }) {
  const { days, viewer, update } = useRecommendationParams();
  return (
    <div className="flex flex-wrap items-center gap-2" role="group" aria-label={t("Filters")}>
      <Select
        aria-label={t("Period")}
        className="h-8 text-sm max-md:h-10 max-sm:min-w-0 max-sm:flex-1 sm:w-40"
        value={days}
        onChange={(event) => update("days", event.target.value)}
      >
        {periods.map((value) => (
          <option key={value} value={value}>
            {tn(Number(value), "Last {count} day", "Last {count} days")}
          </option>
        ))}
      </Select>
      <Select
        aria-label={t("Viewer")}
        className="h-8 text-sm max-md:h-10 max-sm:min-w-0 max-sm:flex-1 sm:w-44"
        value={viewer}
        onChange={(event) => update("viewer", event.target.value)}
      >
        <option value="">{t("Everyone")}</option>
        {viewers.map((item) => (
          <option key={item.id} value={item.id}>
            {audienceName(item)}
          </option>
        ))}
      </Select>
    </div>
  );
}

function rate(count: number, total: number) {
  return total ? formatPercent(count / total, 1) : "—";
}

function hours(ms: number) {
  return t("{hours} h", { hours: formatNumber(ms / 3_600_000, 1) });
}

function audienceName(viewer: EtherUser | undefined) {
  return viewer?.title || viewer?.username || t("Unknown viewer");
}

export function Recommendations({ viewers }: { viewers: EtherUser[] }) {
  const { days, viewer, kind, update } = useRecommendationParams();
  const query = new URLSearchParams({ days, viewer });
  const report = useAsync(
    async (signal) => ({
      days,
      viewer,
      body: await apiFetch<RecommendationReport>(`/insights/recommendations?${query}`, { signal }),
    }),
    [days, viewer],
  );
  const data =
    report.data?.days === days && report.data.viewer === viewer ? report.data.body : null;
  const activeRow = data?.rows.find((row) => row.kind === kind);
  return (
    <>
      {report.loading && !data ? (
        <LoadingRows rows={5} />
      ) : report.error && !data ? (
        <ErrorPanel error={report.error} onRetry={() => void report.reload()} />
      ) : data ? (
        <>
          <KpiRow>
            <Kpi
              label={t("Impressions")}
              value={formatNumber(data.impressions, 0)}
              detail={t("Rows shown to viewers")}
              icon={<Eye size={18} />}
            />
            <Kpi
              label={t("Plays from rows")}
              value={formatNumber(data.plays, 0)}
              detail={
                data.impressions
                  ? t("{percent} play rate", { percent: rate(data.plays, data.impressions) })
                  : undefined
              }
              icon={<PlayCircle size={18} />}
              tone="info"
            />
            <Kpi
              label={t("Hours watched")}
              value={formatNumber(data.watchedMs / 3_600_000, 1)}
              detail={t("From recommendation rows")}
              icon={<Clock size={18} />}
              tone="success"
            />
            <Kpi
              label={t("Share of all plays")}
              value={rate(data.attributedStarts, data.starts)}
              detail={t("Of all plays started")}
              icon={<Layers size={18} />}
              tone="info"
            />
          </KpiRow>
          <DashboardPanel title={t("Performance by row")} icon={<Layers size={16} />}>
            <PerformanceTable rows={data.rows} onOpen={(row) => update("row", row.kind)} />
            <div className="mt-4 space-y-1 text-xs leading-relaxed text-fg-muted">
              <p>
                {t(
                  "One impression per viewer, row, app and day. The first attributed play counts toward the row’s rate and watch time.",
                )}
              </p>
              <p>
                {t(
                  "Rows need 20 impressions to rank. Ranking uses the low end of the 95% confidence range.",
                )}
              </p>
              <p>
                {t("Play sources are estimated. The share of all plays includes repeat starts.")}
              </p>
              <p>{t("Completion and watch time use progress reported by the app.")}</p>
            </div>
          </DashboardPanel>
        </>
      ) : null}
      <Drawer
        open={Boolean(activeRow)}
        onClose={() => update("row", "")}
        size="lg"
        title={activeRow?.title || t("Row")}
        documentTitle={activeRow?.title}
        description={tn(Number(days), "Last {count} day", "Last {count} days")}
      >
        {activeRow && (
          <RowDetail
            key={`${activeRow.kind}/${days}`}
            row={activeRow}
            days={days}
            viewer={viewer}
            viewers={viewers}
            onViewer={(key) => update("viewer", key)}
          />
        )}
      </Drawer>
    </>
  );
}

function ObservedRate({ row }: { row: RecommendationRow }) {
  if (row.lowSample)
    return <span className="text-xs font-medium text-warning">{t("Not enough data yet")}</span>;
  return (
    <div className="tabular-nums">
      <span className="font-semibold text-fg">{rate(row.plays, row.impressions)}</span>
      <p className="text-xs text-fg-muted">
        {t("{low}–{high} confidence range", {
          low: formatPercent(row.low, 1),
          high: formatPercent(row.high, 1),
        })}
      </p>
    </div>
  );
}

function PerformanceTable({
  rows,
  onOpen,
}: {
  rows: RecommendationRow[];
  onOpen: (row: RecommendationRow) => void;
}) {
  const rowLabel = t("Row");
  const trendLabel = t("Daily play rate");
  const counts = [
    ["impressions", t("Impressions")],
    ["plays", t("Plays")],
    ["viewers", t("Unique viewers")],
  ] as const;
  const metrics = [
    ...counts.map(([key, header]) => ({
      key,
      header,
      sortValue: (row: RecommendationRow) => row[key],
      cell: (row: RecommendationRow) => formatNumber(row[key], 0),
    })),
    {
      key: "completion",
      header: t("Completion rate"),
      sortValue: (row: RecommendationRow) => (row.measured ? row.completed / row.measured : -1),
      cell: (row: RecommendationRow) => rate(row.completed, row.measured),
    },
    {
      key: "watch",
      header: t("Hours watched"),
      sortValue: (row: RecommendationRow) => row.watchedMs,
      cell: (row: RecommendationRow) => hours(row.watchedMs),
    },
  ];

  const rowButton = (row: RecommendationRow) => (
    <button
      type="button"
      onClick={(event) => {
        event.stopPropagation();
        onOpen(row);
      }}
      className="flex w-full min-w-32 items-center justify-between gap-2 text-start font-medium text-fg hover:text-primary"
    >
      {row.title}
      <ChevronRight size={14} className="shrink-0 text-fg-subtle rtl:rotate-180" aria-hidden />
    </button>
  );
  const columns: PagedColumn<RecommendationRow>[] = [
    {
      key: "row",
      header: rowLabel,
      mobileRole: "primary",
      sortValue: (row) => row.title,
      cell: rowButton,
    },
    {
      key: "rate",
      header: t("Play rate"),
      mobileLabel: t("Ranked play rate"),
      mobileRole: "meta",
      align: "right",
      sortValue: (row) => (row.lowSample ? -1 : row.rankRate),
      cell: (row) => <ObservedRate row={row} />,
    },
    ...metrics.map((metric) => ({
      ...metric,
      mobileRole: "meta" as const,
      align: "right" as const,
    })),
    {
      key: "trend",
      header: trendLabel,
      mobileRole: "meta",
      cell: (row) => <CompactTrend values={row.trend} label={trendLabel} />,
    },
  ];
  return (
    <PagedTable<RecommendationRow>
      rows={rows}
      rowKey={(row) => row.kind}
      pageSize={20}
      searchable={false}
      onRowClick={onOpen}
      labels={pagedTableLabels()}
      empty={<EmptyState icon={<Layers />} title={t("No row data yet")} />}
      columns={columns}
      renderMobileRow={(row) => (
        <button
          type="button"
          onClick={() => onOpen(row)}
          className="grid w-full gap-3 px-3.5 py-3 text-start transition-colors hover:bg-surface-hover active:bg-bg-subtle focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-inset focus-visible:ring-ring/50"
        >
          <div className="flex min-w-0 items-center justify-between gap-2 font-medium text-fg">
            <span className="min-w-0 break-words">{row.title}</span>
            <ChevronRight
              size={14}
              className="shrink-0 text-fg-subtle rtl:rotate-180"
              aria-hidden
            />
          </div>
          <div className="flex flex-wrap items-center justify-between gap-2">
            <ObservedRate row={row} />
            <CompactTrend values={row.trend} label={trendLabel} />
          </div>
          <dl className="grid grid-cols-2 gap-2 text-xs min-[380px]:grid-cols-3">
            {metrics.map((metric) => (
              <div key={metric.key} className="min-w-0">
                <dt className="truncate text-fg-muted">{metric.header}</dt>
                <dd className="font-medium tabular-nums text-fg">{metric.cell(row)}</dd>
              </div>
            ))}
          </dl>
        </button>
      )}
    />
  );
}

function RowDetail({
  row,
  days,
  viewer,
  viewers,
  onViewer,
}: {
  row: RecommendationRow;
  days: string;
  viewer: string;
  viewers: EtherUser[];
  onViewer: (viewer: string) => void;
}) {
  const query = new URLSearchParams({ days, kind: row.kind, viewer });
  const detail = useAsync(
    (signal) =>
      apiFetch<RecommendationDetail>(`/insights/recommendations/row?${query}`, { signal }),
    [row.kind, days, viewer],
  );
  const data = detail.data;
  if (detail.error) return <ErrorPanel error={detail.error} onRetry={() => void detail.reload()} />;
  if (!data) return <LoadingRows rows={5} />;
  return (
    <div className="grid gap-4">
      <div className="grid grid-cols-2 gap-3">
        <Kpi label={t("Impressions")} value={formatNumber(row.impressions, 0)} />
        <Kpi label={t("Plays from rows")} value={formatNumber(row.plays, 0)} />
      </div>
      <TitleList title={t("Most played titles")} items={data.top} metric="plays" />
      <TitleList title={t("Shown but never played")} items={data.unplayed} metric="impressions" />
      <GroupList
        title={t("Play rate by Home position")}
        groups={data.positions}
        label={(key) => t("Position {number}", { number: formatNumber(Number(key), 0) })}
      />
      <GroupList title={t("By app")} groups={data.apps} label={appLabel} />
      <GroupList
        title={t("By viewer")}
        groups={data.viewers}
        label={(key) => audienceName(viewers.find((item) => String(item.id) === key))}
        onClick={onViewer}
      />
    </div>
  );
}

function CountLabel({ row }: { row: RecommendationCounts }) {
  return (
    <span className="text-xs text-fg-muted">
      {tn(row.plays, "{count} play", "{count} plays")} ·{" "}
      {tn(row.impressions, "{count} impression", "{count} impressions")}
    </span>
  );
}

function GroupList({
  title,
  groups,
  label,
  onClick,
}: {
  title: string;
  groups: RecommendationGroup[];
  label: (key: string) => string;
  onClick?: (key: string) => void;
}) {
  return (
    <DashboardPanel title={title}>
      <PagedTable<RecommendationGroup>
        rows={groups}
        rowKey={(group) => group.key}
        onRowClick={onClick && ((group) => onClick(group.key))}
        searchable={false}
        pageSize={8}
        labels={pagedTableLabels()}
        empty={<p className="text-sm text-fg-muted">{t("No row data yet")}</p>}
        columns={[
          {
            key: "group",
            header: title,
            mobileRole: "primary",
            cell: (group) => (
              <div className="grid gap-0.5">
                {onClick ? (
                  <button
                    type="button"
                    onClick={(event) => {
                      event.stopPropagation();
                      onClick(group.key);
                    }}
                    className="w-fit text-start font-medium text-primary hover:underline"
                  >
                    {label(group.key)}
                  </button>
                ) : (
                  <span className="font-medium text-fg">{label(group.key)}</span>
                )}
                <CountLabel row={group} />
              </div>
            ),
          },
          {
            key: "rate",
            header: t("Play rate"),
            mobileRole: "badge",
            align: "right",
            cell: (group) => (
              <span className="tabular-nums">{rate(group.plays, group.impressions)}</span>
            ),
          },
        ]}
      />
    </DashboardPanel>
  );
}

function TitleList({
  title,
  items,
  metric,
}: {
  title: string;
  items: RecommendationTitle[];
  metric: "plays" | "impressions";
}) {
  return (
    <DashboardPanel title={title}>
      {items.length ? (
        <ul className="divide-y divide-border">
          {items.map((item) => (
            <li key={item.key} className="flex items-baseline justify-between gap-3 py-2 text-sm">
              <span className="font-medium text-fg">{item.title || t("Unknown title")}</span>
              <span className="shrink-0 tabular-nums text-fg-muted">
                {metric === "plays"
                  ? tn(item.plays, "{count} play", "{count} plays")
                  : tn(item.impressions, "{count} impression", "{count} impressions")}
              </span>
            </li>
          ))}
        </ul>
      ) : (
        <p className="text-sm text-fg-muted">{t("No titles yet")}</p>
      )}
    </DashboardPanel>
  );
}

function appLabel(key: string) {
  switch (key) {
    case "plex":
      return "Plex";
    case "jellyfin":
      return "Jellyfin";
    case "emby":
      return "Emby";
    case "vela":
      return "Vela";
    case "silo":
      return "Silo";
    case "stremio":
      return "Stremio";
    case "unknown":
      return t("Unknown");
    case "xtream":
      return "Xtream";
    default:
      return t("Other");
  }
}
