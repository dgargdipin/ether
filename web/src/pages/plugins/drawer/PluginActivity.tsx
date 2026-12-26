import { Drawer } from "../../../components/Drawer";
import { PluginFailureTechnical, pluginFailureSentence } from "../../../components/PluginFailure";
import { copyText } from "../../../components/CopyButton";
import { Badge, Button, Switch, cn, confirmDialog, toast } from "@braedonsaunders/appkit-ui";
import { Check, ChevronRight, Copy, RefreshCw, Undo2 } from "lucide-react";
import { useCallback, useEffect, useMemo, useState } from "react";
import { Segmented } from "../../../components/fields";
import { Section } from "../../../components/layout";
import { t, tn } from "../../../i18n";
import { apiFetch } from "../../../lib/api";
import { formatDateTime, formatNumber, relativeTime } from "../../../lib/format";
import { useMediaQuery } from "../../../lib/hooks";
import {
  journalOpLabel,
  type JournalEntry,
  type PluginDetail,
  type PluginFeedOverview,
} from "../types";
import {
  SLOW_CALL_MS,
  callImdb,
  describeCall,
  resolveTitles,
  resultCount,
  type PluginCall,
  type TitleCardLite,
} from "./calls";
import { ActionJobs } from "./ActionJobs";
import { HealthTiles } from "./HealthTiles";

type Filter = "all" | "errors" | "slow";

/**
 * What Ether asked the plugin and what came back, the changes it made
 * (each undoable back to that point), and the raw log for anyone who
 * wants it.
 */
export function PluginActivity({
  detail,
  calls,
  liveFeeds,
  onReloadCalls,
  journal,
  onReloadJournal,
  liveLogLines,
  onError,
  onChanged,
}: {
  detail: PluginDetail;
  calls: PluginCall[] | null;
  liveFeeds?: PluginFeedOverview[];
  onReloadCalls: () => Promise<void>;
  journal: JournalEntry[];
  onReloadJournal: () => Promise<void>;
  liveLogLines: string[];
  onError: (e: unknown) => void;
  onChanged: () => void;
}) {
  return (
    <div className="space-y-5">
      <HealthTiles detail={detail} liveFeeds={liveFeeds} />
      <ActionJobs id={detail.id} />
      <CallsTable detail={detail} calls={calls} onReload={onReloadCalls} />
      <Changes
        detail={detail}
        journal={journal}
        onReload={onReloadJournal}
        onError={onError}
        onChanged={onChanged}
      />
      <RawLog pluginId={detail.id} liveLogLines={liveLogLines} />
    </div>
  );
}

function CallsTable({
  detail,
  calls,
  onReload,
}: {
  detail: PluginDetail;
  calls: PluginCall[] | null;
  onReload: () => Promise<void>;
}) {
  const isPhone = useMediaQuery("(max-width: 767px)");
  const [filter, setFilter] = useState<Filter>("all");
  const [open, setOpen] = useState<number | null>(null);
  const [titles, setTitles] = useState<Record<string, TitleCardLite>>({});
  const [refreshing, setRefreshing] = useState(false);

  const imdbs = useMemo(
    () => [...new Set((calls ?? []).map((c) => callImdb(c.route)).filter(Boolean))] as string[],
    [calls],
  );
  useEffect(() => {
    let live = true;
    void resolveTitles(imdbs).then((m) => live && setTitles(m));
    return () => {
      live = false;
    };
  }, [imdbs]);

  // Routine health checks run every minute; the Responding tile covers them.
  const all = (calls ?? []).filter((c) => c.route !== "/ether/health");
  const isFailed = (c: PluginCall) => {
    // The server records a failure for redirects it cannot relay.
    const limit = c.route.startsWith("/ether/v1/frontend/") ? 400 : 300;
    return Boolean(c.failure || c.error || c.status < 200 || c.status >= limit);
  };
  const errors = all.filter(isFailed);
  const slow = all.filter((c) => c.ms >= SLOW_CALL_MS);
  const shown = (filter === "errors" ? errors : filter === "slow" ? slow : all).slice(0, 100);

  const call = all.find((entry) => entry.id === open);

  return (
    <Section
      title={t("Recent calls")}
      actions={
        <div className="flex flex-wrap items-center gap-2">
          <Segmented
            size="sm"
            ariaLabel={t("Show calls")}
            value={filter}
            onChange={setFilter}
            options={[
              { value: "all", label: t("All") },
              { value: "errors", label: tn(errors.length, "{count} error", "{count} errors") },
              { value: "slow", label: tn(slow.length, "{count} slow", "{count} slow") },
            ]}
          />
          <Button
            variant="ghost"
            size="sm"
            aria-label={t("Refresh")}
            disabled={refreshing}
            onClick={() => {
              setRefreshing(true);
              void onReload().finally(() => setRefreshing(false));
            }}
          >
            <RefreshCw size={13} className={cn(refreshing && "animate-spin")} />
          </Button>
        </div>
      }
      bodyClassName="p-0"
    >
      {calls === null ? (
        <p className="px-5 py-4 text-sm text-fg-muted">{t("Loading…")}</p>
      ) : !shown.length ? (
        <p className="px-5 py-4 text-sm text-fg-muted">
          {filter === "all"
            ? t("Ether hasn't called {name} yet.", { name: detail.name })
            : filter === "errors"
              ? t("No failed calls.")
              : t("No slow calls.")}
        </p>
      ) : isPhone ? (
        <div className="divide-y divide-border-subtle">
          {shown.map((c) => {
            const failed = isFailed(c);
            const n = resultCount(c);
            return (
              <button
                key={c.id}
                type="button"
                onClick={() => setOpen(c.id)}
                aria-haspopup="dialog"
                className="block w-full cursor-pointer space-y-1.5 px-4 py-3 text-left transition-colors hover:bg-surface-hover active:bg-bg-subtle"
              >
                <div className="flex min-w-0 items-start justify-between gap-2.5">
                  <span className="flex min-w-0 flex-1 items-start gap-1.5">
                    <ChevronRight
                      size={14}
                      className="mt-0.5 shrink-0 text-fg-subtle"
                      aria-hidden
                    />
                    <span className="min-w-0 break-words text-sm font-medium text-fg">
                      {describeCall(c.route, detail, titles)}
                    </span>
                  </span>
                  <span className="shrink-0">
                    {failed ? (
                      <Badge variant="destructive">{t("Failed")}</Badge>
                    ) : n !== undefined ? (
                      <Badge variant={n ? "success" : "secondary"}>
                        {tn(n, "{count} result", "{count} results")}
                      </Badge>
                    ) : (
                      <Badge variant="success">{t("OK")}</Badge>
                    )}
                  </span>
                </div>
                {c.failure ? (
                  <p className="break-words pl-5 text-xs text-danger">
                    {pluginFailureSentence(c.failure)}
                  </p>
                ) : null}
                <div className="flex flex-wrap items-center gap-x-2 gap-y-0.5 pl-5 text-xs text-fg-muted">
                  <span title={formatDateTime(c.created)}>{relativeTime(c.created)}</span>
                  <span aria-hidden>·</span>
                  <span
                    className={cn(
                      "tabular-nums",
                      c.ms >= SLOW_CALL_MS ? "font-medium text-warning" : "text-fg-muted",
                    )}
                  >
                    {t("{ms} ms", { ms: formatNumber(c.ms, 0) })}
                  </span>
                </div>
              </button>
            );
          })}
        </div>
      ) : (
        <div className="overflow-x-auto">
          <table className="w-full table-fixed text-sm">
            <thead>
              <tr className="border-b border-border text-left text-xs text-fg-subtle">
                <th className="hidden w-36 px-5 py-2 font-medium sm:table-cell">{t("When")}</th>
                <th className="px-3 py-2 font-medium">{t("What Ether asked")}</th>
                <th className="w-20 px-2 py-2 font-medium sm:w-24">{t("Result")}</th>
                <th className="hidden w-28 px-5 py-2 text-right font-medium sm:table-cell">
                  {t("Took")}
                </th>
              </tr>
            </thead>
            <tbody>
              {shown.map((c) => {
                const failed = isFailed(c);
                const n = resultCount(c);
                return (
                  <tr
                    key={c.id}
                    className="border-b border-border-subtle last:border-b-0 hover:bg-surface-hover"
                  >
                    <td
                      className="hidden truncate whitespace-nowrap px-5 py-2.5 text-xs text-fg-muted sm:table-cell"
                      title={formatDateTime(c.created)}
                    >
                      {relativeTime(c.created)}
                    </td>
                    <td className="px-3 py-2.5">
                      <button
                        type="button"
                        onClick={() => setOpen(c.id)}
                        aria-haspopup="dialog"
                        className="flex w-full min-w-0 cursor-pointer items-start gap-1.5 text-left"
                      >
                        <ChevronRight size={13} className="shrink-0 text-fg-subtle" aria-hidden />
                        <span className="min-w-0 break-words text-fg">
                          {describeCall(c.route, detail, titles)}
                        </span>
                      </button>
                      {c.failure ? (
                        <p className="mt-1 break-words pl-5 text-xs text-danger">
                          {pluginFailureSentence(c.failure)}
                        </p>
                      ) : null}
                    </td>
                    <td className="px-2 py-2.5">
                      {failed ? (
                        <Badge variant="destructive">{t("Failed")}</Badge>
                      ) : n !== undefined ? (
                        <Badge variant={n ? "success" : "secondary"}>
                          {tn(n, "{count} result", "{count} results")}
                        </Badge>
                      ) : (
                        <Badge variant="success">{t("OK")}</Badge>
                      )}
                    </td>
                    <td
                      className={cn(
                        "hidden whitespace-nowrap px-5 py-2.5 text-right text-xs tabular-nums sm:table-cell",
                        c.ms >= SLOW_CALL_MS ? "font-medium text-warning" : "text-fg-muted",
                      )}
                    >
                      {t("{ms} ms", { ms: formatNumber(c.ms, 0) })}
                    </td>
                  </tr>
                );
              })}
            </tbody>
          </table>
        </div>
      )}
      {call ? (
        <Drawer
          open
          stacked
          onClose={() => setOpen(null)}
          title={describeCall(call.route, detail, titles)}
        >
          <p className="mb-2 text-xs text-fg-muted ">
            {formatDateTime(call.created)} · {t("{ms} ms", { ms: formatNumber(call.ms, 0) })}
          </p>
          {call.failure ? (
            <div className="text-xs text-fg-muted">
              <PluginFailureTechnical failure={call.failure} />
            </div>
          ) : (
            <p className="mb-2 break-all font-mono text-xs text-fg-muted">
              {call.method} {call.route}
              {isFailed(call) && call.status
                ? ` · ${t("HTTP {status}", { status: call.status })}`
                : ""}
            </p>
          )}
          {!call.failure && call.error ? (
            <p className="mb-2 break-words font-mono text-xs text-danger">{call.error}</p>
          ) : null}
          {call.response ? (
            <pre className="max-h-64 overflow-auto rounded-lg border border-border bg-surface p-3 font-mono text-[11px] leading-relaxed text-fg">
              {pretty(call.response)}
            </pre>
          ) : null}
        </Drawer>
      ) : null}
    </Section>
  );
}

function pretty(body: string): string {
  try {
    return JSON.stringify(JSON.parse(body), null, 2);
  } catch {
    return body;
  }
}

function Changes({
  detail,
  journal,
  onReload,
  onError,
  onChanged,
}: {
  detail: PluginDetail;
  journal: JournalEntry[];
  onReload: () => Promise<void>;
  onError: (e: unknown) => void;
  onChanged: () => void;
}) {
  const [busy, setBusy] = useState(false);
  if (!journal.length) return null;
  const undoTo = async (entry: JournalEntry) => {
    const newer = journal.filter((j) => !j.undone && j.id >= entry.id).length;
    const ok = await confirmDialog({
      title: t("Undo back to this change?"),
      message:
        newer > 1
          ? t("This reverses this change and the {count} made after it.", { count: newer - 1 })
          : t("This reverses this change."),
      confirmLabel: t("Undo"),
      tone: "danger",
    });
    if (!ok) return;
    setBusy(true);
    try {
      const r = await apiFetch<{ undone: number }>(
        `/plugins/${encodeURIComponent(detail.id)}/undo?since=${entry.id}`,
        { method: "POST" },
      );
      toast.success(tn(r.undone, "Undid {count} change", "Undid {count} changes"));
      await onReload();
      onChanged();
    } catch (e) {
      onError(e);
    } finally {
      setBusy(false);
    }
  };
  return (
    <Section
      title={t("Changes it made")}
      description={t("Undo keeps up to 30 days, 10,000 changes, or 256 MiB per plugin.")}
      bodyClassName="p-0"
    >
      <ul className="divide-y divide-border">
        {journal.map((entry) => (
          <li
            key={entry.id}
            className="flex flex-wrap items-center justify-between gap-3 px-5 py-3"
          >
            <div className="min-w-0">
              <p className="flex items-center gap-2 text-sm font-medium text-fg">
                {journalOpLabel(entry.op)}
                {entry.undone ? <Badge variant="secondary">{t("Undone")}</Badge> : null}
              </p>
              <p className="truncate text-xs text-fg-muted">
                {[entry.detail, relativeTime(entry.created)].filter(Boolean).join(" · ")}
              </p>
            </div>
            {!entry.undone ? (
              <Button variant="ghost" size="sm" disabled={busy} onClick={() => void undoTo(entry)}>
                <Undo2 size={13} /> {t("Undo back to here")}
              </Button>
            ) : null}
          </li>
        ))}
      </ul>
    </Section>
  );
}

function RawLog({ pluginId, liveLogLines }: { pluginId: string; liveLogLines: string[] }) {
  const [show, setShow] = useState(false);
  const [lines, setLines] = useState<string[]>([]);
  const [copied, setCopied] = useState(false);
  const load = useCallback(async () => {
    try {
      const r = await apiFetch<{ lines: string[] }>(
        `/plugins/${encodeURIComponent(pluginId)}/logs?limit=200`,
      );
      setLines(r.lines ?? []);
    } catch {
      setLines([]);
    }
  }, [pluginId]);
  useEffect(() => {
    if (show) void load();
  }, [show, load]);
  const all = [...lines, ...liveLogLines].slice(-200);
  return (
    <div className="space-y-3">
      <label className="flex items-center gap-2 text-sm text-fg-muted">
        <Switch checked={show} onChange={(e) => setShow(e.currentTarget.checked)} />
        {t("Show raw log")}
      </label>
      {show ? (
        <div className="space-y-2">
          <div className="flex justify-end gap-2">
            <Button variant="ghost" size="sm" onClick={() => void load()}>
              <RefreshCw size={13} /> {t("Refresh")}
            </Button>
            <Button
              variant="outline"
              size="sm"
              disabled={!all.length}
              onClick={() => {
                void copyText(all.join("\n")).then(setCopied);
                setTimeout(() => setCopied(false), 1500);
              }}
            >
              {copied ? <Check size={13} /> : <Copy size={13} />} {copied ? t("Copied") : t("Copy")}
            </Button>
          </div>
          {all.length ? (
            <pre
              aria-label={t("Log output")}
              className="max-h-80 overflow-auto rounded-lg border border-border bg-bg-subtle p-3.5 font-mono text-xs leading-relaxed text-fg"
            >
              {all.join("\n")}
            </pre>
          ) : (
            <p className="text-sm text-fg-muted">{t("No log lines yet.")}</p>
          )}
        </div>
      ) : null}
    </div>
  );
}
