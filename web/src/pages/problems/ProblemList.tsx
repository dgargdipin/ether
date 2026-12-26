import {
  Badge,
  Button,
  Checkbox,
  EmptyState,
  Input,
  SearchSelect,
  Select,
  cn,
  confirmDialog,
  toast,
  type ContextMenuEntry,
} from "@braedonsaunders/appkit-ui";
import {
  ArrowDown,
  ArrowUp,
  CheckCircle2,
  ChevronDown,
  History,
  ListChecks,
  Search,
  SlidersHorizontal,
} from "lucide-react";
import { Fragment, useCallback, useEffect, useMemo, useRef, useState } from "react";
import { useSearchParams } from "react-router-dom";
import { ActionMenu } from "../../components/ActionMenu";
import { Drawer } from "../../components/Drawer";
import { PagedTable, type PagedTableSort } from "../../components/PagedTable";
import { ErrorPanel, LoadingRows } from "../../components/feedback";
import { StatusDot } from "../../components/status";
import { t, tn } from "../../i18n";
import { pagedTableLabels, searchSelectLabels } from "../../i18n/appkit-labels";
import { useLocale } from "../../i18n/react";
import { errorMessage } from "../../lib/api";
import { formatDateTime, formatNumber, relativeTime } from "../../lib/format";
import { useDebouncedValue, useMediaQuery } from "../../lib/hooks";
import {
  AREA_LABEL,
  SEVERITY_LABEL,
  STATUS_LABEL,
  problemHeadline,
  problemsApi,
  refreshProblemSummary,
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

export type ProblemFilters = Parameters<typeof problemsApi.resolveAll>[0];

export function ProblemList({
  status,
  canChange,
  onCounts,
  onFilters,
  revision,
}: {
  status: "open" | "resolved";
  canChange: boolean;
  onCounts?: (counts: ProblemListResponse["counts"]) => void;
  onFilters?: (filters: ProblemFilters) => void;
  revision: number;
}) {
  const isPhone = useMediaQuery("(max-width: 767px)");
  const [q, setQ] = useState("");
  const query = useDebouncedValue(q.trim(), 250);
  const [filter, setFilter] = useState<Filter>("");
  const [sort, setSort] = useState<PagedTableSort | null>(null);
  const [filterOpen, setFilterOpen] = useState(false);
  const [areas, setAreas] = useState<ProblemArea[]>([]);
  const [items, setItems] = useState<ProblemSummary[] | null>(null);
  const [cursor, setCursor] = useState<string | undefined>();
  const [error, setError] = useState<unknown>(null);
  const [more, setMore] = useState(false);
  const [openId, setOpenId] = useProblemParam();
  // Selection mode: the rows the owner ticked to resolve together.
  const [selection, setSelection] = useState<Set<string> | null>(null);
  const [resolving, setResolving] = useState(false);
  const selectable = status === "open" && canChange;
  useEffect(() => setSelection(null), [status, canChange, revision]);

  const request = useRef<AbortController | null>(null);
  const filters = useMemo(() => {
    const [kind, value] = filter.split(":");
    return {
      q: q.trim(),
      severity: kind === "severity" ? value : undefined,
      area: kind === "area" ? value : undefined,
    };
  }, [q, filter]);
  useEffect(() => onFilters?.(filters), [filters, onFilters]);
  const { severity, area } = filters;
  const params = useMemo(
    () => ({ q: query, severity, area, status, limit: PAGE }),
    [query, severity, area, status],
  );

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
  }, [load, revision]);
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

  const phoneFilterActive = filter !== "" || sort !== null;

  // Only rows still listed count, so a problem that resolved itself while
  // selected is not sent.
  const selected = selection ? (items ?? []).filter((p) => selection.has(p.id)) : [];
  const toggle = (id: string) =>
    setSelection((current) => {
      const next = new Set(current);
      if (next.has(id)) next.delete(id);
      else next.add(id);
      return next;
    });
  const resolveSelected = async () => {
    const ids = selected.map((p) => p.id);
    if (!ids.length || resolving) return;
    if (
      !(await confirmDialog({
        title: t("Resolve the selected problems?"),
        message: t("They move to Resolved. If one happens again, Ether reopens it."),
        confirmLabel: t("Resolve"),
      }))
    )
      return;
    setResolving(true);
    try {
      const r = await problemsApi.resolveSelected(ids);
      toast.success(tn(r.resolved, "{count} problem resolved", "{count} problems resolved"));
      setSelection(null);
      void load();
      void refreshProblemSummary();
    } catch (e) {
      toast.error(t("That didn't work"), { description: errorMessage(e) });
    } finally {
      setResolving(false);
    }
  };
  const selectBox = (p: ProblemSummary) => (
    <Checkbox
      className="shrink-0 self-center"
      aria-label={t("Select {title}", { title: problemHeadline(p) })}
      checked={selection?.has(p.id) ?? false}
      tabIndex={isPhone ? -1 : undefined}
      onClick={(e) => e.stopPropagation()}
      onChange={() => toggle(p.id)}
    />
  );
  const selectionItems: ContextMenuEntry[] = [
    {
      key: "select-all",
      label: t("Select all"),
      onSelect: () => setSelection(new Set((items ?? []).map((p) => p.id))),
    },
    ...(selected.length
      ? [
          {
            key: "resolve",
            label: `${t("Resolve")} (${formatNumber(selected.length)})`,
            onSelect: () => void resolveSelected(),
          },
        ]
      : []),
    { key: "separator", separator: true },
    { key: "clear", label: t("Clear selection"), onSelect: () => setSelection(null) },
  ];
  const selectControl =
    selectable && (selection || items?.length) ? (
      selection ? (
        <ActionMenu
          items={selectionItems}
          label={tn(selected.length, "{count} selected", "{count} selected")}
          variant="outline"
          size="sm"
          className={cn("shrink-0", isPhone && "h-10")}
          disabled={resolving}
        >
          {tn(selected.length, "{count} selected", "{count} selected")}
          <ChevronDown size={14} aria-hidden />
        </ActionMenu>
      ) : (
        <Button
          type="button"
          size={isPhone ? "icon" : "sm"}
          variant="outline"
          className={cn("shrink-0", isPhone && "size-10")}
          aria-label={isPhone ? t("Select") : undefined}
          onClick={() => setSelection(new Set())}
        >
          <ListChecks size={14} aria-hidden />
          {isPhone ? null : t("Select")}
        </Button>
      )
    ) : null;

  return (
    <section aria-label={STATUS_LABEL[status]} className="space-y-3">
      {isPhone ? (
        <>
          <div className="flex flex-nowrap items-center gap-2" role="search">
            <div className="relative min-w-0 flex-1">
              <Search
                size={14}
                className="pointer-events-none absolute left-3 top-1/2 -translate-y-1/2 text-fg-subtle"
                aria-hidden
              />
              <Input
                type="search"
                className="h-10 pl-8"
                placeholder={t("Search problems…")}
                value={q}
                onChange={(e) => setQ(e.currentTarget.value)}
                aria-label={t("Search problems")}
              />
            </div>
            <Button
              type="button"
              size="sm"
              variant="outline"
              className={cn(
                "h-10 shrink-0",
                phoneFilterActive && "border-primary/40 bg-primary-subtle",
              )}
              onClick={() => setFilterOpen(true)}
            >
              <SlidersHorizontal size={14} aria-hidden />
              {t("Filter")}
            </Button>
            {selectControl}
          </div>
          <Drawer
            open={filterOpen}
            onClose={() => setFilterOpen(false)}
            size="sm"
            title={t("Filters")}
            footer={
              <div className="flex items-center justify-between gap-2">
                {phoneFilterActive ? (
                  <Button
                    size="sm"
                    variant="ghost"
                    onClick={() => {
                      setFilter("");
                      setSort(null);
                    }}
                  >
                    {t("Clear filters")}
                  </Button>
                ) : (
                  <span />
                )}
                <Button size="sm" onClick={() => setFilterOpen(false)}>
                  {t("Done")}
                </Button>
              </div>
            }
          >
            <div className="space-y-4">
              <div className="space-y-1.5">
                <span className="text-xs font-medium text-fg-muted">{t("Filter")}</span>
                <SearchSelect
                  {...searchSelectLabels()}
                  ariaLabel={t("Filter")}
                  searchable={false}
                  className="w-full"
                  value={filter}
                  onChange={(value) => setFilter(value as Filter)}
                  options={filterOptions}
                />
              </div>
              <div className="space-y-1.5">
                <span className="text-xs font-medium text-fg-muted">{t("Sort by")}</span>
                <div className="flex items-center gap-2">
                  <Select
                    aria-label={t("Sort by")}
                    className="h-10 min-w-0 flex-1 text-sm"
                    value={sort?.key ?? ""}
                    onChange={(e) => {
                      const next = e.target.value;
                      setSort(next ? { key: next, dir: sort?.dir ?? "asc" } : null);
                    }}
                  >
                    <option value="">{t("Default")}</option>
                    <option value="severity">{t("Severity")}</option>
                    <option value="headline">{t("Problem")}</option>
                    <option value="affected">{t("Affected")}</option>
                    <option value="firstSeen">{t("First seen")}</option>
                    <option value="lastSeen">{t("Last seen")}</option>
                    <option value="occurrences">{t("Times")}</option>
                  </Select>
                  {sort ? (
                    <Button
                      type="button"
                      variant="outline"
                      size="icon"
                      className="size-10 shrink-0"
                      aria-label={t("Sort direction")}
                      onClick={() =>
                        setSort((current) =>
                          current
                            ? { key: current.key, dir: current.dir === "asc" ? "desc" : "asc" }
                            : null,
                        )
                      }
                    >
                      {sort.dir === "asc" ? <ArrowUp size={15} /> : <ArrowDown size={15} />}
                    </Button>
                  ) : null}
                </div>
              </div>
            </div>
          </Drawer>
        </>
      ) : (
        <div className="flex flex-wrap items-center gap-2" role="search">
          <div className="relative min-w-0 basis-full flex-1 sm:basis-auto sm:min-w-52 sm:max-w-sm">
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
          {selectControl}
          <div className="w-full sm:ml-auto sm:w-auto">
            <SearchSelect
              {...searchSelectLabels()}
              ariaLabel={t("Filter")}
              searchable={false}
              className="w-full sm:w-44"
              value={filter}
              onChange={(value) => setFilter(value as Filter)}
              options={filterOptions}
            />
          </div>
        </div>
      )}

      {error && !items ? (
        <ErrorPanel error={error} onRetry={() => void load()} />
      ) : !items ? (
        <LoadingRows rows={6} />
      ) : (
        <div className="[--table-first-column-floor:0px] [&_div:has(>table)]:rounded-none [&_div:has(>table)]:border-0 [&_div:has(>table)]:bg-transparent [&_div:has(>table)]:shadow-none [&_table]:min-w-[52rem] [&_table]:table-fixed [&_th:first-child]:w-10 md:max-xl:[&_th:nth-child(2)]:min-w-[16rem] [&_th:nth-child(3)]:w-56 [&_th:nth-child(4)]:w-32 [&_th:nth-child(5)]:w-32 [&_th:nth-child(6)]:w-24 [&_th:nth-child(7)]:w-28 [&_td:nth-child(2)]:max-w-0">
          <PagedTable<ProblemSummary>
            rows={items}
            rowKey={(p) => p.id}
            pageSize={25}
            onRowClick={(p) => (selection ? toggle(p.id) : setOpenId(p.id))}
            mobileRowLeading={
              selection
                ? (p) => <span className="ms-3 flex shrink-0">{selectBox(p)}</span>
                : undefined
            }
            mobileRowPressed={(p) => selection?.has(p.id)}
            sort={isPhone ? sort : undefined}
            onSortChange={isPhone ? setSort : undefined}
            hideMobileControls={isPhone}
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
                mobileRole: "meta",
                mobileLabel: t("Severity"),
                sortValue: (p) => SEVERITY_RANK[p.severity] ?? 3,
                // On desktop the checkbox takes the severity dot's column, so
                // selecting leaves the headline its width.
                cell: (p) =>
                  selection && !isPhone ? (
                    selectBox(p)
                  ) : (
                    <span
                      className="inline-flex items-center gap-1.5"
                      title={SEVERITY_LABEL[p.severity]}
                    >
                      <StatusDot level={severityLevel(p.severity)} />
                      <span className="md:sr-only">{SEVERITY_LABEL[p.severity]}</span>
                    </span>
                  ),
              },
              {
                key: "headline",
                header: t("Problem"),
                mobileRole: "primary",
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
                mobileRole: "meta",
                sortValue: (p) => p.subject.name,
                cell: (p) => {
                  if (p.client) {
                    return (
                      <span className="block min-w-0 break-words">
                        <span className="block">
                          {[p.client.device, p.client.viewer].filter(Boolean).join(" · ")}
                        </span>
                        <span className="block text-xs text-fg-muted">
                          {[
                            p.client.reportId,
                            p.client.appVersion && `${t("App version")} ${p.client.appVersion}`,
                          ]
                            .filter(Boolean)
                            .join(" · ")}
                        </span>
                      </span>
                    );
                  }
                  const counts = affectedCounts(p);
                  return (
                    <span className="block min-w-0">
                      {p.subject.name ? (
                        <span className="block text-fg max-md:whitespace-normal max-md:break-words md:truncate">
                          {p.subject.name}
                        </span>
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
                mobileRole: "meta",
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
                mobileRole: "meta",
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
                mobileRole: "meta",
                align: "right",
                sortValue: (p) => p.occurrences,
                cell: (p) => <span className="tabular-nums">{formatNumber(p.occurrences)}</span>,
              },
              {
                key: "status",
                header: t("Status"),
                mobileRole: "badge",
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
