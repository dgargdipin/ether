import {
  Badge,
  Button,
  EmptyState,
  Input,
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "@braedonsaunders/appkit-ui";
import { RefreshCw, Search, ShieldCheck, X } from "lucide-react";
import { useCallback, useEffect, useRef, useState } from "react";
import { useSearchParams } from "react-router-dom";
import { Drawer } from "../components/Drawer";
import { ResponsiveTable } from "../components/PagedTable";
import { ToolbarMultiPicker } from "../components/ToolbarPicker";
import { ErrorPanel, LoadingRows } from "../components/feedback";
import { getLocale, t, tn } from "../i18n";
import { api } from "../lib/api";
import { useMediaQuery } from "../lib/hooks";
import type { AuditLogEntry, AuditLogPage } from "../lib/types";
import { useUrlSearchDraft } from "../lib/useUrlSearchDraft";

const PAGE = 50;
const COLLECTION_REBUILT = "library.collection.rebuilt";

type AuditPageState = {
  key: string;
  page: AuditLogPage | null;
  pending: boolean;
  error: unknown;
};

/** The name a category goes by in the filter; unknown ones show as stored. */
export function categoryLabel(category: string): string {
  switch (category) {
    case "console":
      return t("Console changes");
    case "auth":
      return t("Sign-ins");
    case "playback":
      return t("Playback");
    case "plugin":
      return t("Plugins");
    case "system":
      return t("System");
    case "library":
      return t("Library");
    case "viewer":
      return t("Viewers");
    case "livetv":
      return t("Live TV");
    default:
      return category;
  }
}

function methodVariant(action: string): "destructive" | "warning" | "info" | "secondary" {
  if (action.startsWith("DELETE ")) return "destructive";
  if (action.startsWith("PUT ") || action.startsWith("PATCH ")) return "warning";
  if (action.startsWith("POST ")) return "info";
  return "secondary";
}

/**
 * Audit log: every change made in the console and every notable event, newest
 * first, searchable and filtered by category. Request bodies are never
 * stored, and event payloads have their secret fields masked.
 */
export default function AuditLog() {
  const isPhone = useMediaQuery("(max-width: 767px)");
  const [params, setParams] = useSearchParams();
  const urlQuery = params.get("q") ?? "";
  const query = urlQuery.trim();
  const [searchDraft, setSearchDraft] = useUrlSearchDraft(
    urlQuery,
    (value, options) => {
      const next = new URLSearchParams(params);
      next.delete("page");
      if (value) next.set("q", value);
      else next.delete("q");
      setParams(next, options);
    },
    250,
  );
  const [categories, setCategories] = useState<string[]>([]);
  const category = categories.join(",");
  const key = JSON.stringify([query, category]);
  const [state, setState] = useState<AuditPageState | null>(null);
  const [categoryOptions, setCategoryOptions] = useState<AuditLogPage["categories"]>([]);
  const [open, setOpen] = useState<AuditLogEntry | null>(null);
  const request = useRef<AbortController | null>(null);
  const active = state?.key === key ? state : null;
  const page = active?.page;
  const error = active?.error;
  const hasMore = Boolean(page?.nextCursor || page?.next);

  const load = useCallback(
    async (appendTo: AuditLogPage | null = null) => {
      if (appendTo && request.current) return;
      request.current?.abort();
      const controller = new AbortController();
      request.current = controller;
      setState({ key, page: appendTo, pending: true, error: null });
      try {
        const cursor = appendTo?.nextCursor;
        const before = cursor ? undefined : appendTo?.next;
        const next = await api.auditlog(
          { q: query, category, cursor, before, limit: PAGE },
          controller.signal,
        );
        if (controller.signal.aborted) return;
        const page = appendTo ? { ...next, entries: [...appendTo.entries, ...next.entries] } : next;
        setState({ key, page, pending: false, error: null });
        setCategoryOptions(next.categories);
      } catch (error) {
        if (controller.signal.aborted) return;
        setState({ key, page: appendTo, pending: false, error });
      } finally {
        if (request.current === controller) request.current = null;
      }
    },
    [key, query, category],
  );

  useEffect(() => {
    void load();
    return () => request.current?.abort();
  }, [load]);

  const more = () => {
    if (page && hasMore && !active?.pending) void load(page);
  };

  return (
    <section aria-label={t("Audit log")} className="mx-auto w-full max-w-7xl space-y-4">
      <div className="flex flex-wrap items-center gap-2">
        <div className="relative min-w-0 basis-full flex-1 sm:basis-auto sm:min-w-40 sm:max-w-sm">
          <Search
            className="pointer-events-none absolute left-2.5 top-1/2 -translate-y-1/2 text-fg-subtle"
            size={16}
            aria-hidden
          />
          <Input
            type="search"
            className="h-8 pl-9 pr-9 max-md:h-10 [&::-webkit-search-cancel-button]:hidden"
            placeholder={t("Search…")}
            aria-label={t("Search the audit log")}
            value={searchDraft}
            onChange={(event) => setSearchDraft(event.currentTarget.value)}
          />
          {searchDraft && (
            <button
              type="button"
              className="absolute right-1.5 top-1/2 grid size-7 -translate-y-1/2 place-items-center text-fg-subtle hover:text-fg-muted max-md:size-9"
              aria-label={t("Clear search")}
              onClick={() => setSearchDraft("")}
            >
              <X size={16} aria-hidden />
            </button>
          )}
        </div>
        <div className="flex shrink-0 items-center gap-2 max-sm:w-full max-sm:justify-between sm:ms-auto">
          <ToolbarMultiPicker
            label={t("Category")}
            value={categories}
            onChange={setCategories}
            options={categoryOptions.map((c) => ({
              value: c.category,
              label: categoryLabel(c.category),
              meta: (
                <span className="tabular-nums text-xs text-fg-subtle">
                  {c.count.toLocaleString(getLocale())}
                </span>
              ),
            }))}
          />
          <Button
            variant="outline"
            size="icon"
            className="size-8 max-md:size-10"
            aria-label={t("Reload")}
            title={t("Reload")}
            onClick={() => void load()}
          >
            <RefreshCw size={14} />
          </Button>
        </div>
      </div>

      {!page ? (
        error ? (
          <ErrorPanel error={error} onRetry={() => void load()} />
        ) : (
          <LoadingRows rows={6} />
        )
      ) : page.entries.length === 0 ? (
        <EmptyState icon={<ShieldCheck />} title={t("Nothing in the audit log matches")} />
      ) : isPhone ? (
        <ResponsiveTable<AuditLogEntry>
          ariaLabel={t("Audit log")}
          rows={page.entries}
          rowKey={(entry) => String(entry.id)}
          onRowClick={(entry) => setOpen(entry)}
          columns={[
            {
              key: "event",
              header: t("Event"),
              mobileRole: "primary",
              cell: (entry) => (
                <span className="block min-w-0">
                  <span className="font-medium text-fg">{entryLabel(entry)}</span>
                  {entry.target ? (
                    <span className="break-words text-fg-muted"> · {entry.target}</span>
                  ) : null}
                  {entry.category === "console" ? (
                    <Badge variant={methodVariant(entry.action)} className="ml-2 align-middle">
                      {entry.action.startsWith("DELETE ") ? t("Removed") : t("Changed")}
                    </Badge>
                  ) : null}
                </span>
              ),
            },
            {
              key: "category",
              header: t("Category"),
              mobileRole: "badge",
              cell: (entry) => <Badge variant="secondary">{categoryLabel(entry.category)}</Badge>,
            },
            {
              key: "time",
              header: t("Time"),
              mobileRole: "meta",
              cell: (entry) => <EntryTime entry={entry} />,
            },
            {
              key: "actor",
              header: t("Actor"),
              mobileRole: "meta",
              cell: (entry) => <span className="break-words">{entry.actor ?? "—"}</span>,
            },
          ]}
        />
      ) : (
        <Table>
          <TableHeader>
            <TableRow>
              <TableHead>{t("Time")}</TableHead>
              <TableHead>{t("Category")}</TableHead>
              <TableHead>{t("Event")}</TableHead>
              <TableHead>{t("Actor")}</TableHead>
            </TableRow>
          </TableHeader>
          <TableBody>
            {page.entries.map((entry) => (
              <AuditRow key={entry.id} entry={entry} onOpen={() => setOpen(entry)} />
            ))}
          </TableBody>
        </Table>
      )}

      {page && error ? <ErrorPanel error={error} /> : null}

      {hasMore ? (
        <div className="flex justify-center">
          <Button variant="outline" size="sm" disabled={active?.pending} onClick={more}>
            {t("Load more")}
          </Button>
        </div>
      ) : page && page.entries.length > 0 ? (
        <p className="text-center text-xs text-fg-subtle">
          {tn(page.entries.length, "{count} entry shown.", "{count} entries shown.")}
        </p>
      ) : null}
      <Drawer
        open={open !== null}
        onClose={() => setOpen(null)}
        title={open ? entryLabel(open) : undefined}
        description={open ? categoryLabel(open.category) : undefined}
        documentTitle={open ? entryLabel(open) : undefined}
        panelClassName="md:[&>header]:ps-[max(1.5rem,calc((100%-48rem)/2))]"
      >
        {open ? (
          <div className="mx-auto w-full max-w-3xl space-y-5">
            <dl className="grid grid-cols-[minmax(0,6rem)_minmax(0,1fr)] gap-x-4 gap-y-3 text-sm sm:grid-cols-[minmax(0,8rem)_minmax(0,1fr)]">
              <dt className="text-fg-muted">{t("Time")}</dt>
              <dd>
                <EntryTime entry={open} full />
              </dd>
              {open.actor ? (
                <>
                  <dt className="text-fg-muted">{t("Actor")}</dt>
                  <dd className="break-words">{open.actor}</dd>
                </>
              ) : null}
              {open.target ? (
                <>
                  <dt className="text-fg-muted">{t("Item")}</dt>
                  <dd className="break-words">{open.target}</dd>
                </>
              ) : null}
              <dt className="text-fg-muted">{t("Action")}</dt>
              <dd className="break-words font-mono">{open.action}</dd>
              {open.status ? (
                <>
                  <dt className="text-fg-muted">{t("Status")}</dt>
                  <dd className="tabular-nums">{open.status}</dd>
                </>
              ) : null}
            </dl>
            {open.details ? (
              <section className="space-y-2">
                <h3 className="text-sm font-medium">{t("Details")}</h3>
                <pre className="rounded-md bg-bg-subtle p-4 font-mono text-xs wrap-anywhere whitespace-pre-wrap text-fg">
                  {JSON.stringify(open.details, null, 2)}
                </pre>
              </section>
            ) : null}
          </div>
        ) : null}
      </Drawer>
    </section>
  );
}

function EntryTime({ entry, full }: { entry: AuditLogEntry; full?: boolean }) {
  const at = new Date(entry.at);
  const date = at.toLocaleString(getLocale());
  return (
    <time className="whitespace-nowrap tabular-nums" dateTime={entry.at} title={date}>
      {full ? date : at.toLocaleString(getLocale(), { dateStyle: "short", timeStyle: "short" })}
    </time>
  );
}

function entryLabel(entry: AuditLogEntry) {
  switch (entry.action) {
    case "playback.session.stopped": {
      const details = entry.details as { stopReason?: string } | null;
      return details?.stopReason === "failed_start" ? t("Playback didn't start") : entry.label;
    }
    case "system.server.started":
      return t("Server started");
    case COLLECTION_REBUILT: {
      const details = entry.details as {
        added?: number;
        removed?: number;
        failed?: boolean;
      } | null;
      const name = entry.target || t("Collection");
      if (details?.failed === true) return t("{name} rebuild failed", { name });
      if (typeof details?.added === "number" && typeof details.removed === "number") {
        return t("{name} rebuilt: {added} added, {removed} removed", {
          name,
          added: details.added.toLocaleString(getLocale()),
          removed: details.removed.toLocaleString(getLocale()),
        });
      }
      return entry.label;
    }
    case "PUT viewers/directory-account":
      return t("Linked a directory account");
    case "DELETE viewers/directory-account":
      return t("Unlinked a directory account");
    default:
      return entry.label;
  }
}

function AuditRow({ entry, onOpen }: { entry: AuditLogEntry; onOpen: () => void }) {
  return (
    <TableRow className="cursor-pointer" onClick={onOpen}>
      <TableCell className="w-36 text-fg-muted">
        <EntryTime entry={entry} />
      </TableCell>
      <TableCell className="w-44">
        <Badge variant="secondary">{categoryLabel(entry.category)}</Badge>
      </TableCell>
      <TableCell>
        <button
          type="button"
          aria-haspopup="dialog"
          className="text-left font-medium text-fg hover:underline"
        >
          {entryLabel(entry)}
        </button>
        {entry.target && entry.action !== COLLECTION_REBUILT ? (
          <span className="break-words text-fg-muted"> · {entry.target}</span>
        ) : null}
        {entry.category === "console" ? (
          <Badge variant={methodVariant(entry.action)} className="ml-2 align-middle">
            {entry.action.startsWith("DELETE ") ? t("Removed") : t("Changed")}
          </Badge>
        ) : null}
      </TableCell>
      <TableCell className="w-40 break-words text-fg-muted">{entry.actor ?? "—"}</TableCell>
    </TableRow>
  );
}
