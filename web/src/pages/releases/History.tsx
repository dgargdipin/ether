import {
  Badge,
  Button,
  EmptyState,
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "@braedonsaunders/appkit-ui";
import { CheckCircle2, Pin as PinIcon, RefreshCw, Repeat, Route, XCircle } from "lucide-react";
import { useMemo, useState } from "react";
import { Link, useSearchParams } from "react-router-dom";
import { Drawer } from "../../components/Drawer";
import { PagedTable } from "../../components/PagedTable";
import { t, tn, tx } from "../../i18n";
import { ErrorPanel, LoadingRows } from "../../components/feedback";
import {
  formatBytes,
  formatDateTime,
  formatNanos,
  isPlainObject,
  relativeTime,
} from "../../lib/format";
import { decisionErrorSummary, qualityFallback } from "../../lib/quality-fallback";
import { useAsync, useMediaQuery } from "../../lib/hooks";
import {
  releaseConsole,
  releaseIndexerLabel,
  releaseReasonLabel,
  type HistoryRecord,
} from "../../lib/releases";
import { OriginFilter } from "./OriginFilter";
import type { CandidateTrace, ResolverTrace } from "../../lib/types";
import { pagedTableLabels } from "../../i18n/appkit-labels";
import { useLocale } from "../../i18n/react";
import { releaseTitleHref } from "../libraries/browser/releaseTitleHref";
import "../../components/paged-table-toolbar.css";

/** "4K" for 2160, else "1080p". */
function heightLabel(h: number) {
  return h >= 2160 ? t("4K") : t("{height}p", { height: h });
}

/**
 * The height a device's own limit held this decision to, when it is below
 * the profile's ceiling (an Apple TV HD on a 4K profile plays at most
 * 1080p); 0 when the profile's ceiling applied unchanged.
 */
export function deviceCappedHeight(h: HistoryRecord): number {
  // Records from before the configured ceiling was tracked: unknown, not "Any".
  if (h.profileMaxHeight === undefined || h.profileMaxHeight === null) return 0;
  const effective = Number(h.effectiveMaxHeight ?? 0);
  const client = Number(h.clientMaxHeight ?? 0);
  const profile = Number(h.profileMaxHeight ?? 0);
  if (effective <= 0 || client <= 0 || client > effective) return 0;
  return profile === 0 || effective < profile ? effective : 0;
}

/** A max-height ceiling from loose JSON: a positive number, else 0 ("Any"). */
function ceiling(v: unknown): number {
  const n = Number(v ?? 0);
  return Number.isFinite(n) && n > 0 ? n : 0;
}

/** A configured ceiling with presence: absent stays undefined (unknown, as
 * on legacy traces that never recorded it); an explicit 0 is "Any". */
function configuredCeiling(v: unknown): number | undefined {
  if (v === undefined || v === null) return undefined;
  const n = Number(v);
  return Number.isFinite(n) && n >= 0 ? n : undefined;
}

function normalizeTrace(raw: Record<string, unknown>, i: number): ResolverTrace {
  // Ceilings may ride on the record itself, on a history entry's nested
  // trace, or in the trace's limits (profileConfiguredMaxHeight /
  // profileMaxHeight is the effective value there); the record's own
  // values win, then the nested trace's.
  const nested = isPlainObject(raw.trace) ? raw.trace : {};
  const limits = isPlainObject(raw.limits) ? raw.limits : {};
  const nestedLimits = isPlainObject(nested.limits) ? nested.limits : {};
  const details = isPlainObject(raw.limits) ? limits : nestedLimits;
  const clientId = raw.clientId ?? nested.clientId;
  return {
    scheduledChannel:
      ceiling(details.broadcastSourceMaxHeight) > 0 ||
      (typeof clientId === "string" && clientId.startsWith("channel-input/")),
    pluginKind: raw.pluginKind === true,
    playbackReason: typeof raw.playbackReason === "string" ? raw.playbackReason : undefined,
    titleKey: String(raw.titleKey ?? i),
    titleName: String(raw.titleName ?? t("Trace {n}", { n: i + 1 })),
    profile: String(raw.profile ?? ""),
    profileMaxHeight: configuredCeiling(
      raw.profileMaxHeight ??
        nested.profileMaxHeight ??
        limits.profileConfiguredMaxHeight ??
        nestedLimits.profileConfiguredMaxHeight,
    ),
    clientMaxHeight: ceiling(
      raw.clientMaxHeight ??
        nested.clientMaxHeight ??
        limits.clientMaxHeight ??
        nestedLimits.clientMaxHeight,
    ),
    effectiveMaxHeight: ceiling(
      raw.effectiveMaxHeight ??
        nested.effectiveMaxHeight ??
        limits.profileMaxHeight ??
        nestedLimits.profileMaxHeight,
    ),
    at: String(raw.at ?? ""),
    candidates: (Array.isArray(raw.candidates) ? raw.candidates : [])
      .filter(isPlainObject)
      .map((c) => ({
        releaseId: String(c.releaseId ?? ""),
        name: String(c.name ?? ""),
        indexer: String(c.indexer ?? ""),
        origin:
          isPlainObject(c.origin) &&
          typeof c.origin.id === "string" &&
          typeof c.origin.label === "string"
            ? { id: c.origin.id, label: c.origin.label }
            : undefined,
        score: Number(c.score ?? 0),
        rejected: Boolean(c.rejected),
        reason: typeof c.reason === "string" ? c.reason : undefined,
        cacheBlock: typeof c.cacheBlock === "string" ? c.cacheBlock : undefined,
        cachePromoted: c.cachePromoted === true,
        healthChecked: Boolean(c.healthChecked),
        healthy: Boolean(c.healthy),
        fetchDuration: Number(c.fetchDuration ?? 0),
        healthDuration: Number(c.healthDuration ?? 0),
        size: Number(c.size ?? 0) || undefined,
        pinned: Boolean(c.pinned),
        customFormats: Array.isArray(c.customFormats)
          ? c.customFormats.filter(isPlainObject).map((f) => ({
              id: String(f.id ?? ""),
              name: String(f.name ?? f.id ?? ""),
              score: Number(f.score ?? 0),
            }))
          : undefined,
        compatibilityReason:
          typeof c.compatibilityReason === "string" ? c.compatibilityReason : undefined,
        route: typeof c.route === "string" ? c.route : undefined,
      })),
    winner: typeof raw.winner === "string" ? raw.winner : undefined,
    err: typeof raw.err === "string" ? raw.err : undefined,
    searchDuration: Number(raw.searchDuration ?? 0),
    failover: Boolean(raw.failover),
    pinned: typeof raw.pinned === "string" ? raw.pinned : undefined,
    pinStatus: typeof raw.pinStatus === "string" ? raw.pinStatus : undefined,
    omitted: Number(raw.omitted ?? 0) || undefined,
    downgrade: typeof raw.downgrade === "string" ? raw.downgrade : undefined,
    routing: typeof raw.routing === "string" ? raw.routing : undefined,
    chooser: chooserOf(raw.chooser ?? nested.chooser),
    chosenVersion:
      typeof raw.chosenVersion === "string"
        ? raw.chosenVersion
        : typeof nested.chosenVersion === "string"
          ? nested.chosenVersion
          : undefined,
    discovery: Array.isArray(raw.discovery)
      ? raw.discovery.filter(isPlainObject).map((d) => ({
          path: String(d.path ?? "unknown"),
          count: Number(d.count ?? 0),
          rescue: Boolean(d.rescue),
        }))
      : undefined,
    limits:
      isPlainObject(raw.limits) || isPlainObject(nested.limits)
        ? {
            profileMinHeight: ceiling(details.profileMinHeight),
            profileMaxHeight: ceiling(details.profileMaxHeight),
            profileConfiguredMaxHeight: configuredCeiling(details.profileConfiguredMaxHeight),
            profileConfiguredMinHeight: configuredCeiling(details.profileConfiguredMinHeight),
            sourceLimitReason:
              typeof details.sourceLimitReason === "string" ? details.sourceLimitReason : undefined,
            broadcastBitrateKbps: ceiling(details.broadcastBitrateKbps),
            broadcastSourceMaxHeight: ceiling(details.broadcastSourceMaxHeight),
            clientMaxHeight: ceiling(details.clientMaxHeight),
            clientMaxBitrateKbps: ceiling(details.clientMaxBitrateKbps),
          }
        : undefined,
  };
}

/** Accept the resolver's typed traces, and wrap anything else so it still renders. */
export function normalizeTraces(data: unknown): ResolverTrace[] {
  const list = Array.isArray(data)
    ? data
    : isPlainObject(data) && Array.isArray(data.traces)
      ? data.traces
      : [];
  return list.filter(isPlainObject).map(normalizeTrace);
}

function chooserOf(v: unknown): "auto" | "viewer" | undefined {
  return v === "auto" || v === "viewer" ? v : undefined;
}

/** Who chose the release. Absent when the decision predates the field. */
export function choiceLabel(chooser?: string, version?: string): string | null {
  if (chooser === "viewer") {
    return version
      ? t("Viewer/client picked version {version}", { version })
      : t("Viewer/client picked a version");
  }
  if (chooser === "auto") return t("Auto");
  return null;
}

function outcome(h: {
  error?: string;
  err?: string;
  releaseId?: string;
  winner?: string;
  played?: boolean;
}) {
  if (h.error || h.err)
    return (
      <Badge variant="destructive">
        <XCircle size={11} /> {t("Failed")}
      </Badge>
    );
  if (h.releaseId || h.winner)
    return (
      <Badge variant="success">
        <CheckCircle2 size={11} /> {h.played ? t("Played") : t("Picked")}
      </Badge>
    );
  return <Badge variant="secondary">{t("No pick")}</Badge>;
}

function flags(h: { failover?: boolean; pinned?: boolean }) {
  return (
    <>
      {h.failover ? (
        <Badge variant="warning">
          <Repeat size={11} /> {t("Failover")}
        </Badge>
      ) : null}
      {h.pinned ? (
        <Badge variant="info">
          <PinIcon size={11} /> {t("Pinned")}
        </Badge>
      ) : null}
    </>
  );
}

/** Every release decision Ether has made, newest first; one opens in a drawer. */
export function HistoryTab() {
  const [params, setParams] = useSearchParams();
  const key = params.get("key") ?? "";
  const titleName = params.get("title") ?? "";
  const state = useAsync((signal) => releaseConsole.history({ key, limit: 500 }, signal), [key]);
  const [open, setOpen] = useState<HistoryRecord | null>(null);
  const detail = useAsync(
    () => (open ? releaseConsole.historyEntry(open.id) : Promise.resolve(null)),
    [open?.id],
  );
  const { locale } = useLocale();
  const trace = useMemo(() => {
    if (!open || !detail.data || detail.data.id !== open.id || !isPlainObject(detail.data.trace))
      return null;
    const raw = detail.data.trace as unknown as Record<string, unknown>;
    // The entry record also carries the ceilings (the listing surfaces
    // them); fall back to them when the stored trace predates them.
    return normalizeTrace(
      {
        ...raw,
        chooser: raw.chooser ?? open.chooser,
        chosenVersion: raw.chosenVersion ?? open.chosenVersion,
        profileMaxHeight: raw.profileMaxHeight ?? detail.data.profileMaxHeight,
        clientMaxHeight: raw.clientMaxHeight ?? detail.data.clientMaxHeight,
        effectiveMaxHeight: raw.effectiveMaxHeight ?? detail.data.effectiveMaxHeight,
      },
      0,
    );
  }, [detail.data, open?.id, locale]);
  const rows = state.data?.items ?? [];

  return (
    <>
      <div className="paged-table-toolbar grid grid-cols-[minmax(0,1fr)_auto] items-center gap-x-2 gap-y-3">
        <div className="paged-table-actions flex justify-end">
          <Button variant="outline" size="sm" onClick={() => void state.reload()}>
            <RefreshCw size={14} /> {t("Refresh")}
          </Button>
        </div>
        {state.error || !state.data ? (
          <div className="col-span-full">
            {state.error ? (
              <ErrorPanel error={state.error} onRetry={() => void state.reload()} />
            ) : (
              <LoadingRows rows={5} />
            )}
          </div>
        ) : (
          <>
            {/* Place the PagedTable search beside Refresh and keep its table and pager full width. */}
            <div className="paged-table-results [&_table]:min-w-[44rem] [&_table]:table-fixed [&_td:first-child]:max-w-0 [&_th:nth-child(2)]:w-44 [&_th:nth-child(3)]:w-32 [&_th:nth-child(4)]:w-24 [&_th:nth-child(5)]:w-32">
              <PagedTable<HistoryRecord>
                rows={rows}
                rowKey={(h) => String(h.id)}
                searchable
                pageSize={25}
                onRowClick={setOpen}
                labels={pagedTableLabels({
                  searchLabel: t("Search release history"),
                  searchPlaceholder: t("Filter by title, profile or release…"),
                })}
                empty={<EmptyState icon={<Route />} title={t("No decisions yet")} />}
                renderMobileRow={(h) => {
                  const summary = decisionErrorSummary(h.error);
                  const viewerChoice =
                    h.chooser === "viewer" ? choiceLabel(h.chooser, h.chosenVersion) : null;
                  const autoChoice = h.chooser === "auto" ? choiceLabel(h.chooser) : null;
                  const secondary = [viewerChoice, summary || h.releaseName]
                    .filter(Boolean)
                    .join(" · ");
                  const capped = deviceCappedHeight(h);
                  return (
                    <button
                      type="button"
                      onClick={() => setOpen(h)}
                      className="block w-full min-w-0 space-y-2 px-3.5 py-3 text-left text-sm transition-colors hover:bg-surface-hover active:bg-bg-subtle focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-inset focus-visible:ring-ring/50"
                    >
                      <div className="flex min-w-0 items-start justify-between gap-2.5">
                        <span className="min-w-0 flex-1 break-words font-medium text-fg">
                          {h.titleName}
                        </span>
                        <span className="shrink-0">{outcome(h)}</span>
                      </div>
                      {secondary ? (
                        <p
                          className={`break-words text-xs ${summary ? "text-danger" : "text-fg-muted"}${!viewerChoice && !summary ? " break-all font-mono" : ""}`}
                        >
                          {secondary}
                        </p>
                      ) : null}
                      {h.origin ? (
                        <p className="break-words text-xs text-fg-muted">
                          {releaseIndexerLabel(h.indexer ?? "", h.origin)}
                        </p>
                      ) : null}
                      {h.playbackDevice ||
                      (h.played && h.kept) ||
                      autoChoice ||
                      h.failover ||
                      h.pinned ||
                      h.profile ? (
                        <div className="flex flex-wrap items-center gap-1.5 text-xs">
                          {h.profile ? <Badge variant="secondary">{h.profile}</Badge> : null}
                          {capped ? (
                            <Badge variant="outline">
                              {t("→ {resolution}", { resolution: heightLabel(capped) })}
                            </Badge>
                          ) : null}
                          {h.played && h.kept ? (
                            <Badge variant="secondary">{t("Kept")}</Badge>
                          ) : null}
                          {flags(h)}
                          {h.playbackDevice ? (
                            <span className="text-fg-muted">{h.playbackDevice}</span>
                          ) : null}
                          {autoChoice ? <span className="text-fg-muted">{autoChoice}</span> : null}
                        </div>
                      ) : null}
                      <div className="flex flex-wrap items-center justify-between gap-2 text-xs text-fg-muted">
                        <span className="tabular-nums">
                          {tn(h.candidates, "{count} release", "{count} releases")}
                        </span>
                        <span title={formatDateTime(h.at)}>{relativeTime(h.at)}</span>
                      </div>
                    </button>
                  );
                }}
                columns={[
                  {
                    key: "title",
                    header: t("Title"),
                    mobileRole: "primary",
                    search: (h) =>
                      `${h.titleName} ${h.profile ?? ""} ${h.playbackDevice ?? ""} ${h.releaseName ?? ""} ${decisionErrorSummary(h.error)} ${h.error ?? ""}`,
                    sortValue: (h) => h.titleName,
                    cell: (h) => {
                      const summary = decisionErrorSummary(h.error);
                      const choice =
                        h.chooser === "viewer" ? choiceLabel(h.chooser, h.chosenVersion) : null;
                      const secondary = [choice, summary || h.releaseName]
                        .filter(Boolean)
                        .join(" · ");
                      return (
                        <span className="block min-w-0">
                          <span className="block truncate font-medium text-fg">{h.titleName}</span>
                          {secondary ? (
                            <span
                              className={`block truncate text-xs ${summary ? "text-danger" : "text-fg-muted"}${!choice && !summary ? " font-mono" : ""}`}
                              title={secondary}
                            >
                              {secondary}
                            </span>
                          ) : null}
                          {h.origin ? (
                            <span className="block truncate text-xs text-fg-muted">
                              {releaseIndexerLabel(h.indexer ?? "", h.origin)}
                            </span>
                          ) : null}
                        </span>
                      );
                    },
                  },
                  {
                    key: "outcome",
                    header: t("Outcome"),
                    mobileRole: "badge",
                    cell: (h) => {
                      const choice = h.chooser === "auto" ? choiceLabel(h.chooser) : null;
                      return (
                        <span className="flex flex-wrap items-center gap-1">
                          {outcome(h)}
                          {h.playbackDevice ? (
                            <span
                              className="max-w-full truncate text-xs text-fg-muted"
                              title={h.playbackDevice}
                            >
                              {h.playbackDevice}
                            </span>
                          ) : null}
                          {h.played && h.kept && <Badge variant="secondary">{t("Kept")}</Badge>}
                          {choice ? (
                            <span
                              className="max-w-full truncate text-xs text-fg-muted"
                              title={choice}
                            >
                              {choice}
                            </span>
                          ) : null}
                          {flags(h)}
                        </span>
                      );
                    },
                  },
                  {
                    key: "profile",
                    header: t("Profile"),
                    mobileRole: "meta",
                    sortValue: (h) => h.profile ?? "",
                    cell: (h) => {
                      if (!h.profile) return "—";
                      const capped = deviceCappedHeight(h);
                      return (
                        <span className="flex flex-wrap items-center gap-1">
                          <Badge variant="secondary">{h.profile}</Badge>
                          {capped ? (
                            <Badge
                              variant="outline"
                              title={`${t("Source limit")} · ${heightLabel(capped)}`}
                            >
                              {t("→ {resolution}", { resolution: heightLabel(capped) })}
                            </Badge>
                          ) : null}
                        </span>
                      );
                    },
                  },
                  {
                    key: "candidates",
                    header: t("Releases"),
                    mobileRole: "meta",
                    align: "right",
                    sortValue: (h) => h.candidates,
                    cell: (h) => <span className="tabular-nums">{h.candidates}</span>,
                  },
                  {
                    key: "at",
                    header: t("When"),
                    mobileRole: "meta",
                    sortValue: (h) => h.at,
                    cell: (h) => (
                      <span className="text-fg-muted" title={formatDateTime(h.at)}>
                        {relativeTime(h.at)}
                      </span>
                    ),
                  },
                ]}
                defaultSort={{ key: "at", dir: "desc" }}
              />
            </div>
            {key || state.data.total > rows.length ? (
              <div className="col-span-full space-y-2">
                {key ? (
                  <p className="mr-auto max-w-2xl text-sm text-fg-muted">
                    {tx("Decisions for {title}.", {
                      title: <span className="font-medium text-fg">{titleName || key}</span>,
                    })}{" "}
                    <button
                      type="button"
                      className="text-primary underline max-md:inline-flex max-md:min-h-10 max-md:items-center"
                      onClick={() => setParams({})}
                    >
                      {t("Show every title")}
                    </button>
                  </p>
                ) : null}
                {state.data.total > rows.length ? (
                  <p className="text-xs text-fg-muted">
                    {tn(
                      state.data.total,
                      "Showing the newest {shown} of {count} decision.",
                      "Showing the newest {shown} of {count} decisions.",
                      { shown: rows.length },
                    )}
                  </p>
                ) : null}
              </div>
            ) : null}
          </>
        )}
      </div>
      <Drawer
        open={open !== null}
        onClose={() => setOpen(null)}
        size="xl"
        title={open?.titleName}
        description={
          open
            ? [
                open.profile ? t("Profile {profile}", { profile: open.profile }) : "",
                open.playbackDevice,
                !trace ? choiceLabel(open.chooser, open.chosenVersion) : null,
                formatDateTime(open.at),
                !open.played && trace && !trace.pluginKind
                  ? t("search took {duration}", { duration: formatNanos(trace.searchDuration) })
                  : "",
              ]
                .filter(Boolean)
                .join(" · ")
            : undefined
        }
      >
        {open ? (
          detail.error ? (
            <ErrorPanel error={detail.error} onRetry={() => void detail.reload()} />
          ) : detail.data?.id !== open.id ? (
            <LoadingRows rows={4} />
          ) : trace ? (
            <TraceDetail
              trace={trace}
              titleKey={open.titleKey}
              error={open.error}
              played={open.played}
              playbackReason={open.playbackReason}
            />
          ) : (
            <EmptyState
              title={t("No details stored")}
              description={t("This decision has no trace.")}
            />
          )
        ) : null}
      </Drawer>
    </>
  );
}

function verdict(c: CandidateTrace, trace: ResolverTrace, played?: boolean) {
  if (c.releaseId && c.releaseId === trace.winner)
    return (
      <Badge variant="success">
        <CheckCircle2 size={11} /> {played ? t("Played") : t("Picked")}
      </Badge>
    );
  if (c.rejected) return <Badge variant="destructive">{t("Rejected")}</Badge>;
  return <Badge variant="secondary">{t("Fallback")}</Badge>;
}

function profileResolution(min: number, max: number) {
  if (min && max) return `${min}p–${max}p`;
  if (min) return t("At least {height}p", { height: min });
  if (max) return t("Up to {height}p", { height: max });
  return t("Any resolution");
}

function discoveryLabel(path: string) {
  switch (path) {
    case "feed":
      return t("Feed results");
    case "cache":
      return t("Cached search");
    case "live-complete":
      return t("Live search completed");
    case "live-early":
      return t("Live search ended early");
    default:
      return t("Unknown discovery");
  }
}

function sourceLimitLabel(reason?: string) {
  switch (reason) {
    case "quality rule":
      return t("Quality rule");
    case "mobile device ceiling":
      return t("Device limit");
    case "offline download profile":
      return t("Download limit");
    case "playback stall recovery":
      return t("Playback recovery limit");
    default:
      return t("Source limit");
  }
}

/** Keep playback limits separate when they do not also limit source selection. */
export function resolutionCeilings(trace: ResolverTrace): string | null {
  if (trace.profileMaxHeight === undefined) return null;
  const playback = trace.clientMaxHeight ?? 0;
  const effective = trace.effectiveMaxHeight ?? 0;
  const adjustedProfile = trace.limits?.profileMaxHeight ?? effective;
  const channel = trace.limits?.broadcastSourceMaxHeight ?? 0;
  const source = channel ? Math.min(effective || channel, channel) : effective;
  const profileWasLimited =
    adjustedProfile > 0 &&
    (trace.profileMaxHeight === 0 || adjustedProfile < trace.profileMaxHeight);
  const playbackOnly = playback > 0 && (source === 0 || playback < source);
  const parts: Array<[string, number]> = [
    [t("Profile"), trace.profileMaxHeight],
    [
      trace.scheduledChannel
        ? t("Live TV playback limit")
        : playbackOnly
          ? t("Playback limit")
          : t("Client"),
      playback,
    ],
  ];
  if (channel) parts.push([t("Live TV source limit"), channel]);
  if (profileWasLimited && trace.limits?.sourceLimitReason && adjustedProfile === source) {
    parts.push([sourceLimitLabel(trace.limits.sourceLimitReason), source]);
  } else if (
    (!trace.scheduledChannel || channel || profileWasLimited) &&
    (!channel || source < channel)
  ) {
    parts.push([
      trace.scheduledChannel || playbackOnly ? t("Source limit") : t("Effective"),
      source,
    ]);
  }
  return parts.map(([label, h]) => (h ? `${label} ≤${h}` : `${label} ${t("Any")}`)).join(" · ");
}

function configuredProfileResolution(trace: ResolverTrace) {
  const limits = trace.limits;
  if (!limits) return t("unknown");
  const max = trace.profileMaxHeight ?? limits.profileMaxHeight;
  // Older records only saved the result of lowering the floor to the cap.
  const floorWasClamped =
    trace.profileMaxHeight !== undefined &&
    max !== limits.profileMaxHeight &&
    limits.profileMinHeight === limits.profileMaxHeight;
  return profileResolution(
    limits.profileConfiguredMinHeight ?? (floorWasClamped ? 0 : limits.profileMinHeight),
    max,
  );
}

function cacheBlockLabel(block?: string): string | undefined {
  switch (block) {
    case "title":
      return t("Title");
    case "audioLanguage":
      return t("Audio language");
    case "score":
      return t("Minimum score");
    case "quality":
      return t("Quality");
    case "profile":
      return t("Quality profile");
    case "height":
      return t("Resolution");
    case "edition":
      return t("Version");
    case "device":
      return t("Device");
    case "source":
      return t("Source");
    case "bitrate":
      return t("Bitrate");
    case "tracks":
      return t("Audio and subtitles");
    case "access":
      return t("Access");
    case "subtitles":
      return t("Subtitles");
  }
}

function CacheBlock({ code }: { code?: string }) {
  const reason = cacheBlockLabel(code);
  return reason ? (
    <span className="block text-xs text-fg-muted">
      {t("Skipped the cached copy because of {reason}.", { reason })}
    </span>
  ) : null;
}

/** Every candidate of one decision and why it won or lost. */
export function TraceDetail({
  trace,
  titleKey,
  error,
  played,
  playbackReason,
}: {
  trace: ResolverTrace;
  titleKey?: string;
  error?: string;
  played?: boolean;
  playbackReason?: string;
}) {
  const isPhone = useMediaQuery("(max-width: 767px)");
  const cacheFitReason = "Reused the copy already playing/cached — fits your profile";
  const reason =
    trace.playbackReason === cacheFitReason
      ? cacheFitReason
      : playbackReason || trace.playbackReason;
  const reasonText =
    reason === "Higher-ranked releases did not pass their playback checks."
      ? t("Higher-ranked releases did not pass their playback checks.")
      : reason === "Higher-ranked releases did not become ready in time."
        ? t("Higher-ranked releases did not become ready in time.")
        : reason === "Ether reused this release because it passed an earlier playback check."
          ? t("Ether reused this release because it passed an earlier playback check.")
          : reason === cacheFitReason
            ? t("Reused a saved or already playing copy that fits your profile.")
            : reason && releaseReasonLabel(reason);
  const ceilings = resolutionCeilings(trace);
  const rawError = trace.err || error;
  const summaryError = decisionErrorSummary(rawError);
  const [origin, setOrigin] = useState("");
  const cands = (trace.candidates ?? [])
    .filter((c) => !origin || c.origin?.id === origin)
    .sort(
      (a, b) =>
        Number(b.releaseId === trace.winner) - Number(a.releaseId === trace.winner) ||
        Number(a.rejected) - Number(b.rejected) ||
        b.score - a.score,
    );
  return (
    <div className="space-y-4">
      <div className="flex flex-wrap items-center gap-2">
        {outcome({ ...trace, error, played })}
        {choiceLabel(trace.chooser, trace.chosenVersion) ? (
          <Badge variant="secondary">{choiceLabel(trace.chooser, trace.chosenVersion)}</Badge>
        ) : null}
        {flags({ failover: trace.failover, pinned: trace.pinStatus === "used" })}
        {summaryError ? <span className="text-sm text-danger">{summaryError}</span> : null}
      </div>
      {rawError && rawError.trim() !== summaryError ? (
        <details className="text-xs text-fg-muted">
          <summary className="cursor-pointer select-none font-medium">
            {t("Technical details")}
          </summary>
          <code className="mt-1 block whitespace-pre-wrap break-words font-mono text-xs text-fg-muted">
            {rawError}
          </code>
        </details>
      ) : null}
      {reasonText ? <p className="text-sm text-fg-muted">{reasonText}</p> : null}
      {trace.winner &&
      trace.candidates?.some((c) => c.releaseId === trace.winner && c.cachePromoted) ? (
        <p className="text-sm text-fg-muted">{t("Reused the copy already cached.")}</p>
      ) : null}
      {ceilings ? <p className="text-sm text-fg-muted">{ceilings}</p> : null}
      {trace.downgrade ? (
        <p className="text-sm text-fg-muted">{qualityFallback(trace.downgrade)}</p>
      ) : null}
      {trace.routing ? (
        <p className="text-sm text-fg-muted">
          {t("Source routing: {routing}", {
            routing:
              trace.routing === "Usenet first"
                ? t("Usenet first")
                : trace.routing === "Always Usenet"
                  ? t("Always Usenet")
                  : trace.routing,
          })}
        </p>
      ) : null}
      {played && trace.discovery?.some((d) => d.path === "rescue-skipped") ? (
        <p className="text-sm text-fg-muted">
          {t("Skipped extra search because a copy was ready")}
        </p>
      ) : null}
      {!played && !trace.pluginKind ? (
        <div className="text-sm text-fg-muted">
          {!trace.scheduledChannel ? (
            <p>
              {t("Discovery:")}{" "}
              {trace.discovery?.length
                ? trace.discovery
                    .map((d) => {
                      if (d.path === "rescue-skipped") {
                        return t("Skipped extra search because a copy was ready");
                      }
                      const releases = tn(d.count, "{count} release", "{count} releases");
                      const label = discoveryLabel(d.path);
                      return d.rescue
                        ? t("Rescue: {source} ({releases})", { source: label, releases })
                        : t("{source} ({releases})", { source: label, releases });
                    })
                    .join(" · ")
                : t("unknown")}
            </p>
          ) : null}
          <p>
            {trace.scheduledChannel
              ? t("Live TV playback limits:")
              : t("Effective playback limits:")}{" "}
            {trace.limits
              ? t("Profile: {profile} · Resolution: {resolution} · Bitrate: {bitrate}", {
                  profile: configuredProfileResolution(trace),
                  resolution: trace.limits.clientMaxHeight
                    ? `${trace.limits.clientMaxHeight}p`
                    : t("unlimited"),
                  bitrate: trace.limits.clientMaxBitrateKbps
                    ? t("{rate} kbps", { rate: trace.limits.clientMaxBitrateKbps })
                    : t("unlimited"),
                })
              : t("unknown")}
          </p>
          {trace.limits?.broadcastBitrateKbps &&
          trace.limits.broadcastBitrateKbps !== trace.limits.clientMaxBitrateKbps ? (
            <p>{t("Channel bitrate: {rate} kbps", { rate: trace.limits.broadcastBitrateKbps })}</p>
          ) : null}
        </div>
      ) : null}
      {trace.pinStatus && trace.pinStatus !== "used" ? (
        <p className="text-sm text-fg-muted">
          <PinIcon size={13} className="mr-1 inline" aria-hidden />
          {t("Owner pin: {status}", { status: releaseReasonLabel(trace.pinStatus) })}
        </p>
      ) : null}
      {titleKey && !trace.pluginKind && !trace.scheduledChannel ? (
        <p className="text-sm">
          <Link className="text-primary underline" to={releaseTitleHref(titleKey)}>
            {t("Search releases for this title")}
          </Link>
        </p>
      ) : null}
      <OriginFilter sources={trace.candidates ?? []} value={origin} onChange={setOrigin} />
      {cands.length === 0 ? (
        trace.pluginKind && rawError ? null : (
          <EmptyState
            title={t("No releases found")}
            description={t("The indexers returned nothing usable for this title.")}
          />
        )
      ) : isPhone ? (
        <ul
          aria-label={t("Releases")}
          className="divide-y divide-border overflow-hidden rounded-lg border border-border bg-surface"
        >
          {cands.map((c: CandidateTrace, i) => (
            <li key={`${c.releaseId || c.name}-${i}`} className="min-w-0 space-y-2 px-3.5 py-3">
              <div className="flex min-w-0 items-start justify-between gap-2">
                <span className="min-w-0 flex-1 break-all font-mono text-xs text-fg">{c.name}</span>
                <span className="shrink-0">{verdict(c, trace, played)}</span>
              </div>
              <p className="text-xs text-fg-muted">
                {releaseIndexerLabel(c.indexer, c.origin)}
                {c.size ? ` · ${formatBytes(c.size)}` : ""}
                {c.fetchDuration
                  ? ` · ${t("fetched in {duration}", { duration: formatNanos(c.fetchDuration) })}`
                  : ""}
              </p>
              {c.pinned || c.customFormats?.length ? (
                <div className="flex flex-wrap gap-1">
                  {c.pinned ? <Badge variant="info">{t("Pinned")}</Badge> : null}
                  {(c.customFormats ?? []).map((f) => (
                    <Badge key={f.id} variant="outline">
                      {f.name} {f.score > 0 ? `+${f.score}` : f.score}
                    </Badge>
                  ))}
                </div>
              ) : null}
              {!played && !trace.pluginKind ? (
                <dl className="space-y-1 text-xs">
                  <div className="flex items-baseline justify-between gap-3">
                    <dt className="shrink-0 text-fg-muted">{t("Score")}</dt>
                    <dd className="tabular-nums text-fg">
                      {c.rejected && !c.score ? "—" : c.score.toFixed(0)}
                    </dd>
                  </div>
                  <div className="flex items-baseline justify-between gap-3">
                    <dt className="shrink-0 text-fg-muted">{t("Health")}</dt>
                    <dd className="flex flex-wrap items-center justify-end gap-1.5">
                      {c.healthChecked ? (
                        c.healthy ? (
                          <Badge variant="success">{t("Healthy")}</Badge>
                        ) : (
                          <Badge variant="destructive">{t("Failed")}</Badge>
                        )
                      ) : (
                        <span className="text-fg-subtle">{t("Not checked")}</span>
                      )}
                      {c.healthDuration ? (
                        <span className="text-[11px] text-fg-subtle">
                          {formatNanos(c.healthDuration)}
                        </span>
                      ) : null}
                    </dd>
                  </div>
                </dl>
              ) : null}
              {c.reason ? (
                <p className="text-xs text-fg-muted">{releaseReasonLabel(c.reason)}</p>
              ) : null}
              {c.releaseId !== trace.winner ? <CacheBlock code={c.cacheBlock} /> : null}
              {c.compatibilityReason ? (
                <p className="text-[11px] text-fg-subtle">{c.compatibilityReason}</p>
              ) : null}
              {c.route ? <p className="text-[11px] text-fg-subtle">{c.route}</p> : null}
            </li>
          ))}
        </ul>
      ) : (
        <Table>
          <TableHeader>
            <TableRow>
              <TableHead>{t("Release")}</TableHead>
              {!played && !trace.pluginKind ? (
                <>
                  <TableHead className="text-right">{t("Score")}</TableHead>
                  <TableHead>{t("Health")}</TableHead>
                </>
              ) : null}
              <TableHead>{t("Verdict")}</TableHead>
            </TableRow>
          </TableHeader>
          <TableBody>
            {cands.map((c: CandidateTrace, i) => (
              <TableRow key={`${c.releaseId || c.name}-${i}`}>
                <TableCell>
                  <span className="block break-all font-mono text-xs text-fg">{c.name}</span>
                  <span className="text-xs text-fg-muted">
                    {releaseIndexerLabel(c.indexer, c.origin)}
                    {c.size ? ` · ${formatBytes(c.size)}` : ""}
                    {c.fetchDuration
                      ? ` · ${t("fetched in {duration}", { duration: formatNanos(c.fetchDuration) })}`
                      : ""}
                  </span>
                  {c.pinned || c.customFormats?.length ? (
                    <span className="mt-1 flex flex-wrap gap-1">
                      {c.pinned ? <Badge variant="info">{t("Pinned")}</Badge> : null}
                      {(c.customFormats ?? []).map((f) => (
                        <Badge key={f.id} variant="outline">
                          {f.name} {f.score > 0 ? `+${f.score}` : f.score}
                        </Badge>
                      ))}
                    </span>
                  ) : null}
                </TableCell>
                {!played && !trace.pluginKind ? (
                  <>
                    <TableCell className="text-right tabular-nums">
                      {c.rejected && !c.score ? "—" : c.score.toFixed(0)}
                    </TableCell>
                    <TableCell>
                      {c.healthChecked ? (
                        c.healthy ? (
                          <Badge variant="success">{t("Healthy")}</Badge>
                        ) : (
                          <Badge variant="destructive">{t("Failed")}</Badge>
                        )
                      ) : (
                        <span className="text-xs text-fg-subtle">{t("Not checked")}</span>
                      )}
                      {c.healthDuration ? (
                        <span className="block text-[11px] text-fg-subtle">
                          {formatNanos(c.healthDuration)}
                        </span>
                      ) : null}
                    </TableCell>
                  </>
                ) : null}
                <TableCell>
                  {verdict(c, trace, played)}
                  {c.reason ? (
                    <span className="mt-1 block text-xs text-fg-muted">
                      {releaseReasonLabel(c.reason)}
                    </span>
                  ) : null}
                  {c.releaseId !== trace.winner ? <CacheBlock code={c.cacheBlock} /> : null}
                  {c.compatibilityReason ? (
                    <span className="mt-1 block text-[11px] text-fg-subtle">
                      {c.compatibilityReason}
                    </span>
                  ) : null}
                  {c.route ? (
                    <span className="mt-1 block text-[11px] text-fg-subtle">{c.route}</span>
                  ) : null}
                </TableCell>
              </TableRow>
            ))}
          </TableBody>
        </Table>
      )}
      {trace.omitted ? (
        <p className="text-xs text-fg-muted">
          {tn(
            trace.omitted,
            "{count} more rejected release not stored.",
            "{count} more rejected releases not stored.",
          )}
        </p>
      ) : null}
    </div>
  );
}
