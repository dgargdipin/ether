import { useEffect, useRef, useState } from "react";
import { useSearchParams } from "react-router-dom";
import { useAppOptional } from "../../app-context";
import { DomainPage, useRouteTab } from "../../components/layout";
import { localized, t } from "../../i18n";
import { api, apiFetch } from "../../lib/api";
import { useAsync, useInterval } from "../../lib/hooks";
import type { UploadBudgetStatus } from "../../lib/types";
import { uploadBudgetUsage } from "./UploadBudget";
import { fetchLiveSessions, LIVE_SESSIONS_MS, useLiveSessionsRefresh } from "../../lib/sessions";
import { clusterActivity } from "./cluster";
import { ActivitySearch } from "./ActivitySearch";
import { PlayHistory, ViewingFilters } from "./History";
import { Experience, ExperiencePeriod } from "./Experience";
import { NowPlaying, ProtocolFilter, useNowView, ViewSwitch } from "./NowPlaying";
import { Recommendations, RecommendationPeriod } from "./Recommendations";
import { Delivery } from "./Delivery";
import { Viewing } from "./Viewing";
import { viewingQuery, type HistoryPage, type Summary, type ViewingFilter } from "./types";

const TABS = localized(
  () =>
    [
      { key: "now", label: t("Now playing") },
      { key: "history", label: t("History") },
      { key: "viewing", label: t("Viewing") },
      { key: "delivery", label: t("Delivery") },
      { key: "experience", label: t("Experience") },
      { key: "recommendations", label: t("Recommendations") },
    ] as const,
);

/**
 * Activity is the screen owners keep on their phone, so it offers the
 * dashboard as an installable app (manifest + service worker).
 */
function useInstallableDashboard() {
  useEffect(() => {
    const link = document.createElement("link");
    link.rel = "manifest";
    link.href = "/ether/manifest.webmanifest";
    document.head.appendChild(link);
    if ("serviceWorker" in navigator)
      void navigator.serviceWorker
        .register("/ether/service-worker.js", { scope: "/ether/" })
        .catch(() => {});
    return () => link.remove();
  }, []);
}

export default function Activity() {
  const app = useAppOptional();
  const tabs = TABS;
  const tab = useRouteTab(tabs);
  const dashboard = app?.dashboard;
  const uploadBudget = dashboard?.sections["upload-budget"] as UploadBudgetStatus | undefined;
  const uploadUsage = uploadBudget?.budgetCappedStreams ? uploadBudgetUsage(uploadBudget) : "";
  useInstallableDashboard();
  const [days, setDays] = useState("30");
  const [user, setUser] = useState("");
  const [protocol, setProtocol] = useState("");
  const [nowView, setNowView] = useNowView();
  const [params, setParams] = useSearchParams();
  const searchDraft = useRef<string>(null);
  const viewingTab = tab === "viewing" || tab === "delivery";
  const historyTab = tab === "history";
  const showViewingFilters = historyTab || viewingTab;

  const [truncated, setTruncated] = useState(false);
  const sessions = useAsync(async (signal) => {
    const [streams, status] = await Promise.all([
      fetchLiveSessions(signal),
      api.clusterStatus(signal).catch(() => null),
    ]);
    if (status?.mode !== "postgres") return streams;
    const console = await api.clusterConsole(signal);
    setTruncated(console.truncated);
    return clusterActivity(streams, status, console);
  }, []);
  const transcoder = useAsync(async () => {
    const body = await apiFetch<{
      value: { notice?: string; playbackError?: string; noticeInformational?: boolean } | null;
    }>("/status/hwaccel");
    return body.value ?? {};
  }, []);
  const viewers = useAsync(() => api.users(), []);
  const yearRange = useAsync(
    async (signal) => {
      if (!showViewingFilters) return undefined;
      return apiFetch<{ currentYear: number; oldestYear?: number }>(
        "/stats/history?include=year-range",
        { signal },
      );
    },
    [showViewingFilters],
  );
  const range = yearRange.data;
  const yearParam = params.get("year") ?? "";
  const yearNumber = /^\d{4}$/.test(yearParam) ? Number(yearParam) : 0;
  const currentYear = range?.currentYear ?? new Date().getUTCFullYear();
  // Match the calendar-year bounds used by the stats API, even with no plays in that year.
  const year = yearNumber >= 2000 && yearNumber <= currentYear ? yearParam : "";
  const filter = { days, user, year };
  const query = viewingQuery(filter);
  const summary = useAsync(
    async (signal) => {
      if (!viewingTab) return undefined;
      return apiFetch<Summary>(`/stats/summary${query}`, { signal });
    },
    [query, viewingTab],
  );
  const years = range?.oldestYear
    ? Array.from({ length: range.currentYear - range.oldestYear + 1 }, (_, i) =>
        String(range.currentYear - i),
      )
    : [];
  const historySearch = params.get("q")?.trim() ?? "";
  const historyQuery = historySearch
    ? `${query}&${new URLSearchParams({ q: historySearch })}`
    : query;
  const history = useAsync(
    async (signal) => {
      if (!historyTab) return undefined;
      return apiFetch<HistoryPage>(`/stats/history${historyQuery}&include=totals`, { signal });
    },
    [historyTab],
    historyTab ? historyQuery : undefined,
  );
  useLiveSessionsRefresh(sessions.reload, tab === "now" ? LIVE_SESSIONS_MS : 30_000);
  useInterval(
    historyTab ? history.reload : summary.reload,
    historyTab || viewingTab ? 30_000 : null,
  );

  function changeFilter({ days, user, year: nextYear }: ViewingFilter) {
    setDays(days);
    setUser(user);
    if (nextYear === year) return;

    const next = new URLSearchParams(params);
    if (nextYear) next.set("year", nextYear);
    else next.delete("year");
    // Include any edit still waiting for the search debounce in this URL update.
    if (searchDraft.current !== null) {
      if (searchDraft.current) next.set("q", searchDraft.current);
      else next.delete("q");
    }
    setParams(next, { replace: true, preventScrollReset: true });
  }

  const live = sessions.data?.length;
  return (
    <DomainPage
      title={t("Activity")}
      base="/activity"
      tabs={tabs.map((tab) => (tab.key === "now" && live ? { ...tab, count: live } : tab))}
      active={tab}
      tabHref={(key) => `/activity/${key}${year ? `?year=${year}` : ""}`}
      notices={
        tab === "now" ? (
          <div className="space-y-2 empty:hidden">
            {transcoder.data?.playbackError || transcoder.data?.notice ? (
              transcoder.data.noticeInformational && !transcoder.data.playbackError ? (
                <p className="text-sm text-fg-muted">{transcoder.data.notice}</p>
              ) : (
                <p role="alert" className="text-sm text-danger">
                  {transcoder.data.playbackError || transcoder.data.notice}
                </p>
              )
            ) : null}
            {Boolean(sessions.error) && sessions.data && (
              <p role="alert" className="text-sm text-danger">
                {t("Activity could not be refreshed. Showing the previous sessions.")}
              </p>
            )}
            {truncated && (
              <p className="text-sm text-fg-muted">{t("Showing the first 200 assignments.")}</p>
            )}
            {uploadUsage ? (
              <p className="break-words text-sm text-info">
                {t("Limited by upload budget")} · {uploadUsage}
              </p>
            ) : null}
          </div>
        ) : null
      }
      actions={
        tab === "now" ? (
          <>
            <ProtocolFilter streams={sessions.data ?? []} value={protocol} onChange={setProtocol} />
            <ViewSwitch value={nowView} onChange={setNowView} />
          </>
        ) : tab === "experience" ? (
          <ExperiencePeriod />
        ) : tab === "recommendations" ? (
          <RecommendationPeriod viewers={viewers.data ?? []} />
        ) : tab !== "history" ? (
          <ViewingFilters
            value={filter}
            onChange={changeFilter}
            viewers={viewers.data ?? []}
            years={years}
          />
        ) : null
      }
    >
      {tab === "now" ? (
        <NowPlaying state={sessions} protocol={protocol} view={nowView} />
      ) : tab === "experience" ? (
        <Experience />
      ) : tab === "recommendations" ? (
        <Recommendations viewers={viewers.data ?? []} />
      ) : (
        <>
          {tab === "history" ? (
            <PlayHistory
              toolbar={
                <div className="-mx-1 flex flex-wrap items-center gap-2 px-1 py-1 md:flex-nowrap md:overflow-x-auto">
                  <ActivitySearch
                    className="w-full min-w-0 sm:min-w-40 md:max-w-72 md:flex-[1_1_12rem]"
                    label={t("Search play history")}
                    placeholder={t("Search plays")}
                    draftRef={searchDraft}
                  />
                  <ViewingFilters
                    compact
                    value={filter}
                    onChange={changeFilter}
                    viewers={viewers.data ?? []}
                    years={years}
                  />
                </div>
              }
              filter={filter}
              onFilterChange={changeFilter}
              viewers={viewers.data ?? []}
              years={years}
              searchDraft={searchDraft}
              history={history.data?.rows}
              query={historySearch}
              totals={history.data?.totals}
              error={history.error}
              onRetry={history.reload}
            />
          ) : tab === "viewing" ? (
            <Viewing
              summary={summary.data}
              viewers={viewers.data ?? []}
              error={summary.error}
              onRetry={summary.reload}
            />
          ) : (
            <Delivery summary={summary.data} error={summary.error} onRetry={summary.reload} />
          )}
        </>
      )}
    </DomainPage>
  );
}
