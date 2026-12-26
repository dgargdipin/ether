import { PinUpkeepSetting, useAvailabilityDraft } from "../libraries/browser/NewReleasesSettings";
import {
  Badge,
  Button,
  EmptyState,
  SettingsSection,
  confirmDialog,
  toast,
} from "@braedonsaunders/appkit-ui";
import { HeartPulse, Pin as PinIcon, PinOff, RefreshCw } from "lucide-react";
import { useState } from "react";
import { Link } from "react-router-dom";
import { ErrorPanel, LoadingRows } from "../../components/feedback";
import { Section } from "../../components/layout";
import { PagedTable } from "../../components/PagedTable";
import "../../components/paged-table-toolbar.css";
import { t } from "../../i18n";
import { errorMessage } from "../../lib/api";
import { formatBytes, formatDateTime, relativeTime } from "../../lib/format";
import { useAsync } from "../../lib/hooks";
import {
  PIN_STATUS_LABEL,
  PIN_UPKEEP_LABEL,
  hasReleaseQuality,
  qualityLabel,
  releaseConsole,
  releaseReasonLabel,
  releaseIndexerLabel,
  type Pin,
} from "../../lib/releases";
import { releaseTitleHref } from "../libraries/browser/releaseTitleHref";
import { pagedTableLabels } from "../../i18n/appkit-labels";
import { pinModeLabel } from "./pinMode";
import { OriginFilter } from "./OriginFilter";
import { ReleaseName } from "./ReleaseName";

/** Last outcome of a pin: playing, failing, not playable for an app, or not tried yet. */
export function PinStatusBadge({ pin }: { pin: Pin }) {
  const s = pin.lastStatus;
  if (!s) return <Badge variant="secondary">{t("Not tried yet")}</Badge>;
  const variant =
    s === "healthy" ? "success" : s === "unhealthy" ? "destructive" : ("warning" as const);
  return <Badge variant={variant}>{PIN_STATUS_LABEL[s]}</Badge>;
}

/** What the daily check last found for a preferred torrent pin on the debrid accounts. */
export function PinUpkeepStatus({ pin }: { pin: Pin }) {
  const s = pin.upkeepStatus;
  const variant =
    s === "ready" ? "success" : s === "missing" ? "destructive" : ("secondary" as const);
  return (
    <span className="mt-2 block">
      <span className="flex flex-wrap items-center gap-1">
        <span className="text-xs text-fg-muted">{t("Debrid")}</span>
        <Badge variant={variant}>{s ? PIN_UPKEEP_LABEL[s] : t("Not checked yet")}</Badge>
      </span>
      {s && pin.upkeepCheckedAt ? (
        <span className="block text-[11px] text-fg-subtle">
          {relativeTime(pin.upkeepCheckedAt)}
        </span>
      ) : null}
    </span>
  );
}

export function PinnedTab() {
  const state = useAsync((signal) => releaseConsole.pins(signal), []);
  const [origin, setOrigin] = useState("");
  const [busy, setBusy] = useState<string | null>(null);

  const unpin = async (p: Pin) => {
    const ok = await confirmDialog({
      title: t("Unpin {title}?", { title: p.titleName }),
      message: t("Ether goes back to picking the best release automatically."),
      confirmLabel: t("Unpin"),
    });
    if (!ok) return;
    setBusy(p.titleKey);
    try {
      await releaseConsole.unpin(p.titleKey);
      toast.success(t("Pin removed"));
      await state.reload();
    } catch (e) {
      toast.error(t("Couldn't unpin"), { description: errorMessage(e) });
    } finally {
      setBusy(null);
    }
  };

  const check = async (p: Pin) => {
    setBusy(p.titleKey);
    try {
      const h = await releaseConsole.checkHealth(p.release.id, p.titleKey);
      if (h.healthy) toast.success(t("Pinned release is healthy"));
      else
        toast.error(t("Pinned release failed its health check"), {
          description: h.reason && releaseReasonLabel(h.reason),
        });
      await state.reload();
    } catch (e) {
      toast.error(t("Health check failed"), { description: errorMessage(e) });
    } finally {
      setBusy(null);
    }
  };

  return (
    <Section title={t("Pinned releases")}>
      <OriginFilter
        sources={(state.data ?? []).map((pin) => ({
          indexer: pin.release.indexer,
          origin: pin.origin,
        }))}
        value={origin}
        onChange={setOrigin}
      />
      <div className="paged-table-toolbar grid grid-cols-[minmax(0,1fr)_auto] items-center gap-x-3 gap-y-3">
        <div className="paged-table-actions flex justify-end">
          <Button variant="outline" size="sm" onClick={() => void state.reload()}>
            <RefreshCw size={14} /> {t("Refresh")}
          </Button>
        </div>
        {state.error ? (
          <div className="col-span-full">
            <ErrorPanel error={state.error} onRetry={() => void state.reload()} />
          </div>
        ) : !state.data ? (
          <div className="col-span-full">
            <LoadingRows rows={3} />
          </div>
        ) : (
          <div className="paged-table-results [&_th:nth-child(2)]:w-1/3 [&_th:nth-child(5)]:whitespace-nowrap">
            <PagedTable<Pin>
              rows={state.data.filter((pin) => !origin || pin.origin?.id === origin)}
              rowKey={(p) => p.titleKey}
              searchable
              pageSize={25}
              labels={pagedTableLabels({
                searchLabel: t("Search pins"),
                searchPlaceholder: t("Filter by title or release…"),
              })}
              defaultSort={{ key: "pinned", dir: "desc" }}
              empty={<EmptyState icon={<PinIcon />} title={t("No pinned releases")} />}
              renderMobileRow={(p) => {
                const releaseMeta = [
                  hasReleaseQuality(p.release.info) || p.release.size > 0
                    ? qualityLabel(p.release.info)
                    : null,
                  p.release.size > 0 ? formatBytes(p.release.size) : null,
                  releaseIndexerLabel(p.release.indexer, p.origin),
                ]
                  .filter(Boolean)
                  .join(" · ");
                return (
                  <div className="min-w-0 space-y-2.5 px-3.5 py-3 text-sm">
                    <div className="flex min-w-0 items-start justify-between gap-2.5">
                      <div className="min-w-0 flex-1">
                        <Link
                          to={releaseTitleHref(p.titleKey)}
                          className="font-medium text-fg hover:underline"
                        >
                          {p.titleName || p.titleKey}
                        </Link>
                        {p.note ? <p className="mt-0.5 text-xs text-fg-muted">{p.note}</p> : null}
                      </div>
                      <div className="shrink-0">
                        <PinStatusBadge pin={p} />
                      </div>
                    </div>
                    <div className="min-w-0 space-y-0.5">
                      <ReleaseName name={p.release.name} />
                      {releaseMeta ? <p className="text-xs text-fg-muted">{releaseMeta}</p> : null}
                    </div>
                    <dl className="space-y-1 text-xs">
                      <div className="flex items-baseline justify-between gap-3">
                        <dt className="shrink-0 text-fg-muted">{t("Mode")}</dt>
                        <dd className="min-w-0 text-right text-fg">{pinModeLabel(p.fallback)}</dd>
                      </div>
                      <div className="flex items-baseline justify-between gap-3">
                        <dt className="shrink-0 text-fg-muted">{t("Pinned")}</dt>
                        <dd
                          className="min-w-0 text-right text-fg-muted"
                          title={formatDateTime(p.pinnedAt)}
                        >
                          {relativeTime(p.pinnedAt)}
                        </dd>
                      </div>
                      {p.lastReason || p.lastStatus ? (
                        <div className="flex items-baseline justify-between gap-3">
                          <dt className="shrink-0 text-fg-muted">{t("Last status")}</dt>
                          <dd className="min-w-0 text-right text-fg-muted">
                            {p.lastReason ? (
                              <span className="block">{releaseReasonLabel(p.lastReason)}</span>
                            ) : null}
                            {p.lastStatus ? (
                              <span className="block text-[11px] text-fg-subtle">
                                {relativeTime(p.lastCheckedAt)}
                              </span>
                            ) : null}
                          </dd>
                        </div>
                      ) : null}
                    </dl>
                    {p.upkeep ? <PinUpkeepStatus pin={p} /> : null}
                    <div className="flex flex-wrap justify-end gap-1 border-t border-border/60 pt-2">
                      <Button
                        variant="ghost"
                        size="sm"
                        disabled={busy === p.titleKey}
                        aria-label={t("Check health of the pin for {title}", {
                          title: p.titleName,
                        })}
                        onClick={() => void check(p)}
                      >
                        <HeartPulse size={14} /> {t("Check")}
                      </Button>
                      <Button
                        variant="ghost"
                        size="sm"
                        disabled={busy === p.titleKey}
                        aria-label={t("Unpin {title}", { title: p.titleName })}
                        onClick={() => void unpin(p)}
                      >
                        <PinOff size={14} /> {t("Unpin")}
                      </Button>
                    </div>
                  </div>
                );
              }}
              columns={[
                {
                  key: "title",
                  header: t("Title"),
                  mobileRole: "primary",
                  search: (p) => `${p.titleName} ${p.release.name} ${p.note ?? ""}`,
                  sortValue: (p) => p.titleName,
                  cell: (p) => (
                    <span className="block md:min-w-48">
                      <Link
                        to={releaseTitleHref(p.titleKey)}
                        className="font-medium text-fg hover:underline"
                      >
                        {p.titleName || p.titleKey}
                      </Link>
                      {p.note ? (
                        <span className="block text-xs text-fg-muted">{p.note}</span>
                      ) : null}
                    </span>
                  ),
                },
                {
                  key: "release",
                  header: t("Release"),
                  mobileRole: "meta",
                  cell: (p) => (
                    <span className="block md:[contain:inline-size]">
                      <ReleaseName name={p.release.name} />
                      <span className="text-xs text-fg-muted">
                        {[
                          hasReleaseQuality(p.release.info) || p.release.size > 0
                            ? qualityLabel(p.release.info)
                            : null,
                          p.release.size > 0 ? formatBytes(p.release.size) : null,
                          releaseIndexerLabel(p.release.indexer, p.origin),
                        ]
                          .filter(Boolean)
                          .join(" · ")}
                      </span>
                    </span>
                  ),
                },
                {
                  key: "mode",
                  header: t("Mode"),
                  mobileRole: "meta",
                  cell: (p) => <span className="text-fg-muted">{pinModeLabel(p.fallback)}</span>,
                },
                {
                  key: "pinned",
                  header: t("Pinned"),
                  mobileRole: "meta",
                  sortValue: (p) => p.pinnedAt,
                  cell: (p) => (
                    <span className="text-fg-muted" title={formatDateTime(p.pinnedAt)}>
                      {relativeTime(p.pinnedAt)}
                    </span>
                  ),
                },
                {
                  key: "status",
                  header: t("Last status"),
                  mobileRole: "badge",
                  sortValue: (p) => p.lastStatus ?? "",
                  cell: (p) => (
                    <span className="block">
                      <PinStatusBadge pin={p} />
                      {p.lastReason ? (
                        <span className="mt-1 block text-xs text-fg-muted">
                          {releaseReasonLabel(p.lastReason)}
                        </span>
                      ) : null}
                      {p.lastStatus ? (
                        <span className="block text-[11px] text-fg-subtle">
                          {relativeTime(p.lastCheckedAt)}
                        </span>
                      ) : null}
                      {p.upkeep ? <PinUpkeepStatus pin={p} /> : null}
                    </span>
                  ),
                },
                {
                  key: "actions",
                  header: <span className="sr-only">{t("Actions")}</span>,
                  mobileRole: "meta",
                  align: "right",
                  cell: (p) => (
                    <span className="flex justify-end gap-1">
                      <Button
                        variant="ghost"
                        size="sm"
                        disabled={busy === p.titleKey}
                        aria-label={t("Check health of the pin for {title}", {
                          title: p.titleName,
                        })}
                        onClick={() => void check(p)}
                      >
                        <HeartPulse size={14} /> {t("Check")}
                      </Button>
                      <Button
                        variant="ghost"
                        size="sm"
                        disabled={busy === p.titleKey}
                        aria-label={t("Unpin {title}", { title: p.titleName })}
                        onClick={() => void unpin(p)}
                      >
                        <PinOff size={14} /> {t("Unpin")}
                      </Button>
                    </span>
                  ),
                },
              ]}
            />
          </div>
        )}
      </div>
    </Section>
  );
}

export function PinnedSettings({ hidden }: { hidden: boolean }) {
  const availability = useAvailabilityDraft();
  if (!availability.draft) return null;
  return (
    <div hidden={hidden}>
      <SettingsSection title={t("Pinned releases")}>
        <PinUpkeepSetting availability={availability.draft} onChange={availability.setDraft} />
      </SettingsSection>
      {availability.saveBar}
    </div>
  );
}
