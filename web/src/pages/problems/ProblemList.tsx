import {
  Badge,
  Button,
  EmptyState,
  Input,
  PagedTable,
  SearchSelect,
} from "@braedonsaunders/appkit-ui";
import { CheckCircle2, History, Search } from "lucide-react";
import { Fragment, useCallback, useEffect, useMemo, useRef, useState } from "react";
import { useSearchParams } from "react-router-dom";
import { ErrorPanel, LoadingRows } from "../../components/feedback";
import { StatusDot } from "../../components/status";
import { t, tn } from "../../i18n";
import { pagedTableLabels, searchSelectLabels } from "../../i18n/appkit-labels";
import { useLocale } from "../../i18n/react";
import { errorMessage } from "../../lib/api";
import { formatDateTime, formatNumber, relativeTime } from "../../lib/format";
import { useDebouncedValue } from "../../lib/hooks";
import {
  AREA_LABEL,
  SEVERITY_LABEL,
  STATUS_LABEL,
  problemHeadline,
  problemsApi,
  severityLevel,
  useProblemsChanged,
  type ProblemArea,
  type ProblemList as ProblemListResponse,
  type ProblemSummary,
} from "../../lib/problems";
import { ProblemDrawer, statusVariant } from "./ProblemDrawer";

const PAGE = 100;
const SEVERITY_RANK = { critical: 0, warning: 1, info: 2 } as const;

function affectedCounts(p: ProblemSummary): string[] {
  const parts: string[] = [];
  if (p.affected.viewers) parts.push(tn(p.affected.viewers, "{count} viewer", "{count} viewers"));
  if (p.affected.devices) parts.push(tn(p.affected.devices, "{count} device", "{count} devices"));
  if (p.affected.plays) parts.push(tn(p.affected.plays, "{count} Play", "{count} Plays"));
  return parts;
}

type Filter = "" | `severity:${ProblemSummary["severity"]}` | `area:${ProblemArea}`;

/** The ?problem= drawer parameter, so a notification can open one problem directly. */
export function useProblemParam(): [string | null, (id: string | null) => void] {
  const [params, setParams] = useSearchParams();
  const open = (id: string | null) =>
    setParams(
      (prev) => {
        const next = new URLSearchParams(prev);
        if (id) next.set("problem", id);
        else next.delete("problem");
        return next;
      },
      { preventScrollReset: true },
    );
  return [params.get("problem"), open];
}

export function ProblemList({
  status,
  canChange,
  onCounts,
}: {
  status: "open" | "resolved";
  canChange: boolean;
  onCounts?: (counts: ProblemListResponse["counts"]) => void;
}) {
  const [q, setQ] = useState("");
  const query = useDebouncedValue(q.trim(), 250);
  const [filter, setFilter] = useState<Filter>("");
  const [areas, setAreas] = useState<ProblemArea[]>([]);
  const [items, setItems] = useState<ProblemSummary[] | null>(null);
  const [cursor, setCursor] = useState<string | undefined>();
  const [error, setError] = useState<unknown>(null);
  const [more, setMore] = useState(false);
  const [openId, setOpenId] = useProblemParam();

  const request = useRef<AbortController | null>(null);
  const params = useMemo(() => {
    const [kind, value] = filter.split(":");
    return {
      status,
      q: query,
      limit: PAGE,
      severity: kind === "severity" ? value : undefined,
      area: kind === "area" ? value : undefined,
    };
  }, [status, query, filter]);

  const load = useCallback(async () => {
    request.current?.abort();
    const ctl = new AbortController();
    request.current = ctl;
    setMore(false);
    try {
      const r = await problemsApi.list(params, ctl.signal);
      if (ctl.signal.aborted) return;
      setItems(r.items ?? []);
      setAreas(r.areas ?? []);
      setCursor(r.nextCursor || undefined);
      setError(null);
      onCounts?.(r.counts);
    } catch (e) {
      if (!ctl.signal.aborted) setError(e);
    }
  }, [params, onCounts]);
  useEffect(() => {
    setItems(null);
    setCursor(undefined);
    setError(null);
    void load();
    return () => request.current?.abort();
  }, [load]);
  useProblemsChanged(() => void load());

  const loadMore = async () => {
    if (!cursor || more) return;
    const ctl = new AbortController();
    request.current?.abort();
    request.current = ctl;
    setMore(true);
    try {
      const r = await problemsApi.list({ ...params, cursor }, ctl.signal);
      if (ctl.signal.aborted) return;
      setItems((old) => {
        const seen = new Set((old ?? []).map((p) => p.id));
        return [...(old ?? []), ...(r.items ?? []).filter((p) => !seen.has(p.id))];
      });
      setCursor(r.nextCursor || undefined);
    } catch (e) {
      if (!ctl.signal.aborted) setError(errorMessage(e));
    } finally {
      if (!ctl.signal.aborted) setMore(false);
    }
  };

  const locale = useLocale();
  const filterOptions = useMemo(() => {
    const present = new Set(areas);
    return [
      { value: "", label: t("All problems") },
      { value: "severity:critical", label: SEVERITY_LABEL.critical, group: t("Severity") },
      { value: "severity:warning", label: SEVERITY_LABEL.warning, group: t("Severity") },
      { value: "severity:info", label: SEVERITY_LABEL.info, group: t("Severity") },
      ...(Object.keys(AREA_LABEL) as ProblemArea[])
        .filter((area) => present.has(area) || filter === `area:${area}`)
        .map((area) => ({ value: `area:${area}`, label: AREA_LABEL[area], group: t("Area") })),
    ];
  }, [areas, filter, locale]);

  return (
    <section aria-label={STATUS_LABEL[status]} className="space-y-3">
      <div className="flex flex-wrap items-center gap-2" role="search">
        <div className="relative min-w-52 flex-1 sm:max-w-sm">
          <Search
            size={14}
            className="pointer-events-none absolute left-3 top-1/2 -translate-y-1/2 text-fg-subtle"
            aria-hidden
          />
          <Input
            type="search"
            className="h-9 pl-8"
            placeholder={t("Search problems…")}
            value={q}
            onChange={(e) => setQ(e.currentTarget.value)}
            aria-label={t("Search problems")}
          />
        </div>
        <div className="ml-auto">
          <SearchSelect
            {...searchSelectLabels()}
            ariaLabel={t("Filter")}
            searchable={false}
            className="w-44"
            value={filter}
            onChange={(value) => setFilter(value as Filter)}
            options={filterOptions}
          />
        </div>
      </div>

      {error && !items ? (
        <ErrorPanel error={error} onRetry={() => void load()} />
      ) : !items ? (
        <LoadingRows rows={6} />
      ) : (
        <div className="[&_div:has(>table)]:rounded-none [&_div:has(>table)]:border-0 [&_div:has(>table)]:bg-transparent [&_div:has(>table)]:shadow-none [&_table]:min-w-[52rem] [&_table]:table-fixed [&_th:first-child]:w-10 [&_th:nth-child(3)]:w-56 [&_th:nth-child(4)]:w-32 [&_th:nth-child(5)]:w-32 [&_th:nth-child(6)]:w-24 [&_th:nth-child(7)]:w-28 [&_td:nth-child(2)]:max-w-0">
          <PagedTable<ProblemSummary>
            rows={items}
            rowKey={(p) => p.id}
            pageSize={25}
            onRowClick={(p) => setOpenId(p.id)}
            labels={pagedTableLabels()}
            empty={
              status === "open" && !query && !filter ? (
                <EmptyState icon={<CheckCircle2 />} title={t("No open problems")} />
              ) : status === "resolved" && !query && !filter ? (
                <EmptyState icon={<History />} title={t("No resolved problems")} />
              ) : (
                <EmptyState icon={<Search />} title={t("No problems match")} />
              )
            }
            columns={[
              {
                key: "severity",
                header: <span className="sr-only">{t("Severity")}</span>,
                sortValue: (p) => SEVERITY_RANK[p.severity] ?? 3,
                cell: (p) => (
                  <span className="inline-flex" title={SEVERITY_LABEL[p.severity]}>
                    <StatusDot level={severityLevel(p.severity)} />
                    <span className="sr-only">{SEVERITY_LABEL[p.severity]}</span>
                  </span>
                ),
              },
              {
                key: "headline",
                header: t("Problem"),
                sortValue: (p) => problemHeadline(p),
                cell: (p) => (
                  <span className="flex min-w-0 items-baseline gap-2" title={problemHeadline(p)}>
                    {p.ref ? (
                      <span className="shrink-0 font-mono text-xs text-fg-subtle">{p.ref}</span>
                    ) : null}
                    <span className="line-clamp-2 min-w-0 break-words font-medium text-fg">
                      {problemHeadline(p)}
                    </span>
                  </span>
                ),
              },
              {
                key: "affected",
                header: t("Affected"),
                sortValue: (p) => p.subject.name,
                cell: (p) => {
                  const counts = affectedCounts(p);
                  return (
                    <span className="block min-w-0">
                      {p.subject.name ? (
                        <span className="block truncate text-fg">{p.subject.name}</span>
                      ) : null}
                      {counts.length ? (
                        <span className="block whitespace-normal text-xs text-fg-muted">
                          {counts.map((count, index) => (
                            <Fragment key={index}>
                              {index > 0 && " "}
                              <span className="whitespace-nowrap">
                                {count}
                                {index < counts.length - 1 && " ·"}
                              </span>
                            </Fragment>
                          ))}
                        </span>
                      ) : null}
                    </span>
                  );
                },
              },
              {
                key: "firstSeen",
                header: t("First seen"),
                sortValue: (p) => Date.parse(p.firstSeen) || 0,
                cell: (p) => (
                  <span className="text-fg-muted" title={formatDateTime(p.firstSeen)}>
                    {relativeTime(p.firstSeen)}
                  </span>
                ),
              },
              {
                key: "lastSeen",
                header: t("Last seen"),
                sortValue: (p) => Date.parse(p.lastSeen) || 0,
                cell: (p) => (
                  <span className="text-fg-muted" title={formatDateTime(p.lastSeen)}>
                    {relativeTime(p.lastSeen)}
                  </span>
                ),
              },
              {
                key: "occurrences",
                header: t("Times"),
                align: "right",
                sortValue: (p) => p.occurrences,
                cell: (p) => <span className="tabular-nums">{formatNumber(p.occurrences)}</span>,
              },
              {
                key: "status",
                header: t("Status"),
                cell: (p) => (
                  <Badge variant={statusVariant(p.status)}>
                    {STATUS_LABEL[p.status] ?? p.status}
                  </Badge>
                ),
              },
            ]}
          />
          {cursor ? (
            <div className="mt-3 flex justify-center">
              <Button variant="outline" size="sm" disabled={more} onClick={() => void loadMore()}>
                {t("Show more")}
              </Button>
            </div>
          ) : null}
        </div>
      )}
      <ProblemDrawer
        id={openId}
        onClose={() => setOpenId(null)}
        onChanged={() => void load()}
        onOpenProblem={setOpenId}
        canChange={canChange}
      />
    </section>
  );
}
