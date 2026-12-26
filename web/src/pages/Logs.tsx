import {
  Badge,
  Button,
  EmptyState,
  Input,
  Popover,
  SearchSelect,
  Switch,
  confirmDialog,
  toast,
  cn,
} from "@braedonsaunders/appkit-ui";
import {
  ChevronDown,
  Download,
  RefreshCw,
  ScrollText,
  Search,
  Settings,
  Trash2,
} from "lucide-react";
import { useCallback, useLayoutEffect, useRef, useState, type ReactNode } from "react";
import { useSearchParams } from "react-router-dom";
import { ActionMenu } from "../components/ActionMenu";
import { ConfigSection } from "../components/ConfigSection";
import { Drawer } from "../components/Drawer";
import { SaveBarHost } from "../components/SaveBar";
import { ErrorPanel, LoadingRows } from "../components/feedback";
import { getLocale, localized, t } from "../i18n";
import {
  api,
  apiBlob,
  API_BASE,
  API_CALL_HEADERS,
  errorMessage,
  getToken,
  SESSION_HEADER,
} from "../lib/api";
import { useDebouncedValue, useMediaQuery } from "../lib/hooks";
import type { LogEntry, LogFacets, LogSnapshot, LogSummary } from "../lib/types";
import { createStreamParser } from "../lib/stream";
import { LOG_LEVEL, TELEMETRY } from "./settings/schema";

const LEVELS = localized(() => [
  { value: "all", label: t("All") },
  { value: "debug", label: t("Debug+") },
  { value: "info", label: t("Info+") },
  { value: "warn", label: t("Warnings+") },
  { value: "error", label: t("Errors") },
]);

const CATEGORIES = localized(() => [
  { value: "server", label: t("Server") },
  { value: "playback", label: t("Playback") },
  { value: "sources", label: t("Sources") },
  { value: "apps", label: t("Apps") },
  { value: "library", label: t("Library") },
  { value: "livetv", label: t("Live TV") },
  { value: "plugins", label: t("Plugins") },
  { value: "accounts", label: t("Accounts") },
  { value: "notifications", label: t("Notifications") },
  { value: "other", label: t("Other") },
]);

function levelVariant(entry: LogEntry): "destructive" | "warning" | "info" | "secondary" {
  const legacy: Record<string, number> = { DEBUG: -4, INFO: 0, WARN: 4, ERROR: 8 };
  const [name = "", offset = "0"] = entry.level.toUpperCase().split("+");
  const severity = entry.severity ?? (legacy[name] ?? 0) + Number(offset);
  return severity >= 8
    ? "destructive"
    : severity >= 4
      ? "warning"
      : severity >= 0
        ? "info"
        : "secondary";
}

const LOG_LIMIT = 1000;
const MOBILE_PAGE = 100;

type LogUpdate =
  | { type: "snapshot"; snapshot: LogSnapshot }
  | { type: "facets"; summary: LogSummary }
  | { type: "entry"; entry: LogEntry }
  | { type: "clear"; oldestId?: number };

interface LogList {
  entries: LogEntry[] | null;
  components: string[];
  facets: LogFacets;
  oldestId: number;
  newestId: number;
}

const EMPTY_LOG_LIST: LogList = {
  entries: null,
  components: [],
  facets: {},
  oldestId: 0,
  newestId: 0,
};

function compareLogEntries(a: LogEntry, b: LogEntry): number {
  return Date.parse(b.time) - Date.parse(a.time) || b.id - a.id;
}

function updateLogList(list: LogList, update: LogUpdate): LogList {
  if (update.type === "entry") {
    const { entry } = update;
    if (entry.id <= list.newestId || entry.id < list.oldestId) return list;
    let entries = [...(list.entries ?? []), entry];
    if (entries.length > LOG_LIMIT) {
      // The server's limit selects the most recently captured rows by ID.
      const oldest = entries.reduce((first, row) => Math.min(first, row.id), entry.id);
      entries = entries.filter((row) => row.id !== oldest);
    }
    return { ...list, newestId: entry.id, entries: entries.sort(compareLogEntries) };
  }
  if (update.type === "clear") {
    const oldestId = Math.max(list.oldestId, update.oldestId ?? list.newestId + 1);
    return { ...list, oldestId, entries: list.entries?.filter((row) => row.id >= oldestId) ?? [] };
  }
  const summary = update.type === "snapshot" ? update.snapshot : update.summary;
  const { components, categoryCounts, componentCounts } = summary;
  const facets = { categoryCounts, componentCounts };
  if (update.type === "snapshot") {
    const entries = [...(update.snapshot.entries ?? [])].sort(compareLogEntries);
    const newestId = summary.newestId ?? entries.reduce((last, row) => Math.max(last, row.id), 0);
    return {
      entries,
      newestId,
      oldestId: summary.oldestId ?? 0,
      components: components ?? [],
      facets,
    };
  }
  const oldestId = Math.max(list.oldestId, summary.oldestId ?? 0);
  const entries =
    oldestId === list.oldestId
      ? list.entries
      : (list.entries?.filter((row) => row.id >= oldestId) ?? null);
  return { ...list, entries, oldestId, components: components ?? list.components, facets };
}

export default function Logs() {
  const [list, setList] = useState(EMPTY_LOG_LIST);
  const { entries, components, facets } = list;
  const [params, setParams] = useSearchParams();
  const level = params.get("level") ?? "";
  const categories = CATEGORIES.filter(({ value }) =>
    (params.get("category") ?? "").split(",").includes(value),
  ).map(({ value }) => value);
  const category = categories.join(",");
  const component = params.get("component") ?? "";
  const setFilter = (key: string, value: string) => {
    const next = new URLSearchParams(params);
    if (value) next.set(key, value);
    else next.delete(key);
    setParams(next, { replace: true });
  };
  const [categoriesOpen, setCategoriesOpen] = useState(false);
  const [selectedEntry, setSelectedEntry] = useState<LogEntry | null>(null);
  const requestID = useRef(0);
  const [q, setQ] = useState("");
  const query = useDebouncedValue(q, 250);
  const [follow, setFollow] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const [settingsOpen, setSettingsOpen] = useState(false);
  const [settingsFooter, setSettingsFooter] = useState<HTMLDivElement | null>(null);
  const closeSettings = () => setSettingsOpen(false);

  const applyUpdate = useCallback((update: LogUpdate) => {
    requestID.current++;
    setList((current) => updateLogList(current, update));
    setError(null);
  }, []);

  const load = useCallback(async () => {
    const id = ++requestID.current;
    try {
      const snapshot = await api.logs({ limit: LOG_LIMIT, level, q: query, category, component });
      if (requestID.current === id) applyUpdate({ type: "snapshot", snapshot });
    } catch (e) {
      if (requestID.current === id) setError(e);
    }
  }, [applyUpdate, level, query, category, component]);

  const currentLoad = useRef(load);
  useLayoutEffect(() => {
    currentLoad.current = load;
    setList(EMPTY_LOG_LIST);
    setSelectedEntry(null);
    setError(null);
    void load();
    return () => {
      requestID.current++;
    };
  }, [load]);
  useLayoutEffect(() => {
    if (!follow) return;
    const ctl = new AbortController();
    let timer: ReturnType<typeof setTimeout> | undefined;
    const connect = async () => {
      try {
        const response = await fetch(
          API_BASE +
            "/logs/stream?" +
            new URLSearchParams({ level, q: query, category, component }),
          {
            headers: {
              ...API_CALL_HEADERS,
              Accept: "text/event-stream, application/json",
              [SESSION_HEADER]: getToken() ?? "",
            },
            redirect: "manual",
            signal: ctl.signal,
          },
        );
        if (
          response.status === 401 ||
          response.status === 403 ||
          response.type === "opaqueredirect"
        )
          return;
        if (!response.ok || !response.body) throw new Error(response.statusText);
        const reader = response.body.getReader();
        const decoder = new TextDecoder();
        const parser = createStreamParser((event) => {
          if (ctl.signal.aborted) return;
          if (event.type === "snapshot") {
            applyUpdate({ type: "snapshot", snapshot: JSON.parse(event.data) as LogSnapshot });
          } else if (event.type === "facets") {
            applyUpdate({ type: "facets", summary: JSON.parse(event.data) as LogSummary });
          } else if (event.type === "entry") {
            const { entry } = JSON.parse(event.data) as { entry: LogEntry };
            applyUpdate({ type: "entry", entry });
          }
        });
        try {
          while (!ctl.signal.aborted) {
            const { done, value } = await reader.read();
            if (done) break;
            parser.push(decoder.decode(value, { stream: true }));
          }
        } finally {
          await reader.cancel();
        }
      } catch (e) {
        if (!ctl.signal.aborted) setError(e);
      }
      if (!ctl.signal.aborted) timer = setTimeout(() => void connect(), 2000);
    };
    void connect();
    return () => {
      ctl.abort();
      clearTimeout(timer);
    };
  }, [applyUpdate, follow, level, query, category, component]);

  const categoryLabel = (value?: string) =>
    CATEGORIES.find((item) => item.value === value)?.label ?? value;

  const clear = async () => {
    if (
      !(await confirmDialog({
        title: t("Clear logs?"),
        message: t("The in-memory log buffer is emptied. Log files on disk are not affected."),
        confirmLabel: t("Clear"),
        tone: "danger",
      }))
    )
      return;
    try {
      const { oldestId } = await api.clearLogs();
      applyUpdate({ type: "clear", oldestId });
      setSelectedEntry(null);
      await currentLoad.current();
      toast.success(t("Logs cleared"));
    } catch (e) {
      toast.error(t("Couldn't clear logs"), { description: errorMessage(e) });
    }
  };

  const [downloading, setDownloading] = useState(false);
  // The server's log files with credentials removed, for a bug report.
  const download = async () => {
    setDownloading(true);
    try {
      const blob = await apiBlob(API_BASE + "/logs/download");
      const url = URL.createObjectURL(blob);
      const anchor = document.createElement("a");
      anchor.href = url;
      anchor.download = `ether-logs-${new Date().toISOString().slice(0, 10)}.txt`;
      anchor.click();
      window.setTimeout(() => URL.revokeObjectURL(url), 1000);
    } catch (e) {
      toast.error(t("Couldn't download logs"), { description: errorMessage(e) });
    } finally {
      setDownloading(false);
    }
  };

  return (
    <section aria-label={t("Logs")} className="space-y-3">
      <div className="flex flex-wrap items-center gap-2" role="search">
        <div className="relative min-w-0 basis-full flex-1 sm:basis-auto sm:min-w-32 sm:max-w-sm">
          <Search
            size={14}
            className="pointer-events-none absolute left-3 top-1/2 -translate-y-1/2 text-fg-subtle"
            aria-hidden
          />
          <Input
            type="search"
            className="h-9 pl-8 max-md:h-10"
            placeholder={t("Filter messages…")}
            value={q}
            onChange={(e) => setQ(e.currentTarget.value)}
            aria-label={t("Filter logs")}
          />
        </div>
        <SearchSelect
          ariaLabel={t("Minimum level")}
          searchable={false}
          className="max-sm:min-w-28 max-sm:flex-1 sm:w-28"
          value={level || "all"}
          onChange={(value) => setFilter("level", value === "all" ? "" : value)}
          options={LEVELS}
        />
        <Popover
          open={categoriesOpen}
          onOpenChange={setCategoriesOpen}
          align="start"
          className="w-72 max-w-[calc(100vw-1rem)] p-2"
          trigger={
            <Button
              variant="outline"
              aria-label={t("Category")}
              aria-expanded={categoriesOpen}
              onClick={() => setCategoriesOpen(!categoriesOpen)}
            >
              {categories.length === 1 ? categoryLabel(categories[0]) : t("Category")}
              {categories.length > 1 && <Badge variant="secondary">{categories.length}</Badge>}
              <ChevronDown size={14} aria-hidden />
            </Button>
          }
        >
          <div className="flex flex-wrap gap-1.5" role="group" aria-label={t("Category")}>
            {[{ value: "", label: t("All categories") }, ...CATEGORIES].map(({ value, label }) => {
              const count = value
                ? (facets.categoryCounts?.[value] ?? 0)
                : Object.values(facets.categoryCounts ?? {}).reduce((sum, n) => sum + n, 0);
              const active = value ? categories.includes(value) : categories.length === 0;
              return (
                <Button
                  key={value}
                  size="sm"
                  variant={active ? "default" : "outline"}
                  className="rounded-full"
                  aria-pressed={active}
                  onClick={() =>
                    setFilter(
                      "category",
                      value
                        ? (active
                            ? categories.filter((item) => item !== value)
                            : [...categories, value]
                          ).join(",")
                        : "",
                    )
                  }
                >
                  {label} <span className="tabular-nums">{count}</span>
                </Button>
              );
            })}
          </div>
        </Popover>
        <SearchSelect
          ariaLabel={t("Component")}
          className="max-sm:min-w-36 max-sm:flex-1 sm:w-36"
          value={component ? `component:${component}` : "all"}
          onChange={(value) =>
            setFilter("component", value === "all" ? "" : value.slice("component:".length))
          }
          options={[
            { value: "all", label: t("All components") },
            ...[
              ...new Set([...components, ...Object.keys(facets.componentCounts ?? {}), component]),
            ]
              .filter(Boolean)
              .sort()
              .map((name) => ({
                value: `component:${name}`,
                label: `${name} (${facets.componentCounts?.[name] ?? 0})`,
              })),
          ]}
        />
        <label className="flex items-center gap-2 text-sm text-fg-muted max-md:min-h-10">
          <Switch checked={follow} onChange={(e) => setFollow(e.currentTarget.checked)} />
          {t("Live updates")}
        </label>
        <div className="flex flex-wrap items-center gap-2 max-sm:w-full max-sm:justify-end sm:ml-auto">
          <Button
            variant="outline"
            size="sm"
            aria-haspopup="dialog"
            onClick={() => setSettingsOpen(true)}
          >
            <Settings size={14} /> {t("Settings")}
          </Button>
          <Button variant="outline" size="sm" onClick={() => void load()}>
            <RefreshCw size={14} /> {t("Reload")}
          </Button>
          <Button
            variant="outline"
            size="sm"
            className="max-sm:hidden"
            disabled={downloading}
            title={t("Log files with passwords, tokens and keys removed, for a bug report.")}
            onClick={() => void download()}
          >
            <Download size={14} /> {t("Download logs")}
          </Button>
          <Button variant="ghost" size="sm" className="max-sm:hidden" onClick={() => void clear()}>
            <Trash2 size={14} /> {t("Clear")}
          </Button>
          <ActionMenu
            variant="outline"
            size="icon"
            className="size-10 sm:hidden"
            items={[
              {
                key: "download",
                label: t("Download logs"),
                icon: Download,
                disabled: downloading,
                onSelect: () => void download(),
              },
              {
                key: "clear",
                label: t("Clear"),
                icon: Trash2,
                danger: true,
                onSelect: () => void clear(),
              },
            ]}
          />
        </div>
      </div>

      {error ? (
        <ErrorPanel error={error} onRetry={() => void load()} />
      ) : !entries ? (
        <LoadingRows rows={6} />
      ) : entries.length === 0 ? (
        <EmptyState icon={<ScrollText />} title={t("No log entries match")} />
      ) : (
        <div
          className="overflow-hidden rounded-xl border border-border bg-surface"
          role="log"
          aria-label={t("Server logs")}
        >
          <VirtualLogs entries={entries}>
            {(e) => (
              <button
                type="button"
                key={e.id}
                data-log-entry=""
                aria-haspopup="dialog"
                onClick={(event) => {
                  if (event.detail === 0 || !window.getSelection()?.toString()) setSelectedEntry(e);
                }}
                className={cn(
                  "grid w-full select-text items-baseline gap-x-3 gap-y-1 border-b border-border-subtle px-3 py-2 text-start hover:bg-surface-hover sm:grid-cols-[auto_minmax(0,1fr)] sm:gap-y-0.5 sm:py-1.5",
                  e.level.toLowerCase().startsWith("err") && "bg-danger-subtle/40",
                )}
              >
                <div className="flex items-center gap-2 sm:gap-3">
                  <time
                    className="shrink-0 tabular-nums text-fg-subtle"
                    dateTime={e.time}
                    title={new Date(e.time).toLocaleString(getLocale())}
                  >
                    {new Date(e.time).toLocaleTimeString(getLocale())}
                  </time>
                  <Badge
                    variant={levelVariant(e)}
                    className="w-14 justify-center font-mono text-[10px] uppercase"
                  >
                    {e.level}
                  </Badge>
                </div>
                <div className="min-w-0 wrap-anywhere">
                  {e.category && (
                    <Badge variant="secondary" className="me-2">
                      {categoryLabel(e.category)}
                    </Badge>
                  )}
                  <span className="text-fg">{e.message}</span>
                  {Object.entries(e.attrs ?? {}).map(([key, value]) => (
                    <span key={key} className="ms-2 text-fg-muted">
                      <span className="text-fg-subtle">{key}=</span>
                      {value}
                    </span>
                  ))}
                </div>
              </button>
            )}
          </VirtualLogs>
        </div>
      )}
      <Drawer
        open={selectedEntry !== null}
        onClose={() => setSelectedEntry(null)}
        title={t("Details")}
      >
        {selectedEntry && (
          <div className="space-y-3 wrap-anywhere">
            <div className="flex flex-wrap items-center gap-2">
              <Badge variant={levelVariant(selectedEntry)}>{selectedEntry.level}</Badge>
              {selectedEntry.category && (
                <Badge variant="secondary">{categoryLabel(selectedEntry.category)}</Badge>
              )}
              <time dateTime={selectedEntry.time}>
                {new Date(selectedEntry.time).toLocaleString(getLocale())}
              </time>
            </div>
            <p className="whitespace-pre-wrap">{selectedEntry.message}</p>
            <dl className="grid grid-cols-1 gap-x-3 gap-y-1 font-mono text-sm sm:grid-cols-[auto_minmax(0,1fr)]">
              {Object.entries(selectedEntry.attrs ?? {}).map(([key, value]) => (
                <div key={key} className="contents">
                  <dt className="text-fg-muted">{key}</dt>
                  <dd className="whitespace-pre-wrap">{value}</dd>
                </div>
              ))}
            </dl>
          </div>
        )}
      </Drawer>
      <Drawer
        open={settingsOpen}
        onClose={closeSettings}
        title={t("Settings")}
        size="lg"
        footer={<div className="w-full" ref={setSettingsFooter} />}
      >
        <SaveBarHost drawerFooter={{ target: settingsFooter, onClose: closeSettings }}>
          <div className="space-y-4">
            <ConfigSection
              configKey="server"
              endpoint="server"
              groups={LOG_LEVEL}
              label={t("Logs")}
            />
            <ConfigSection
              configKey="telemetry"
              endpoint="telemetry"
              groups={TELEMETRY}
              label={t("Diagnostics export")}
            />
          </div>
        </SaveBarHost>
      </Drawer>
    </section>
  );
}

// Same viewport windowing approach as the guide/catalogue; measured heights
// preserve wrapped messages and attributes without mounting the entire buffer.
// On narrow/short viewports, flows with the page instead of trapping scroll.
function VirtualLogs({
  entries,
  children,
}: {
  entries: LogEntry[];
  children: (entry: LogEntry) => ReactNode;
}) {
  const isCompact = useMediaQuery("(max-width: 1023px), (max-height: 512px)");
  const [visibleCount, setVisibleCount] = useState(MOBILE_PAGE);
  const viewport = useRef<HTMLDivElement>(null);
  const heights = useRef(new Map<number, number>());
  const [view, setView] = useState({ top: 0, height: 640, revision: 0 });
  const offsets = [0];
  for (const entry of entries)
    offsets.push(offsets[offsets.length - 1]! + (heights.current.get(entry.id) ?? 48));
  const start = offsets.findIndex((offset) => offset >= view.top);
  const first = Math.max(0, (start < 0 ? entries.length : start) - 5);
  const edge = offsets.findIndex((offset) => offset > view.top + view.height);
  const end = edge < 0 ? entries.length : Math.min(entries.length, edge + 5);
  useLayoutEffect(() => {
    if (isCompact) return;
    const el = viewport.current;
    if (!el) return;
    const measure = () =>
      setView((v) => ({ ...v, top: el.scrollTop, height: el.clientHeight || 640 }));
    measure();
    const observer = typeof ResizeObserver === "undefined" ? null : new ResizeObserver(measure);
    observer?.observe(el);
    return () => observer?.disconnect();
  }, [isCompact]);
  useLayoutEffect(() => {
    if (isCompact) return;
    const el = viewport.current;
    if (!el) return;
    const live = new Set(entries.map((entry) => entry.id));
    for (const id of heights.current.keys()) if (!live.has(id)) heights.current.delete(id);
    const measure = () => {
      let changed = false;
      for (const row of el.querySelectorAll<HTMLElement>("[data-log-id]")) {
        const id = Number(row.dataset.logId);
        const height = row.getBoundingClientRect().height;
        if (height > 0 && heights.current.get(id) !== height) {
          heights.current.set(id, height);
          changed = true;
        }
      }
      if (changed) setView((v) => ({ ...v, revision: v.revision + 1 }));
    };
    measure();
    const observer = typeof ResizeObserver === "undefined" ? null : new ResizeObserver(measure);
    el.querySelectorAll("[data-log-id]").forEach((row) => observer?.observe(row));
    return () => observer?.disconnect();
  }, [isCompact, entries, first, end, view.revision]);
  if (isCompact) {
    const shown = entries.slice(0, visibleCount);
    return (
      <div className="font-mono text-xs">
        {shown.map((entry) => (
          <div key={entry.id} data-log-id={entry.id}>
            {children(entry)}
          </div>
        ))}
        {entries.length > shown.length ? (
          <div className="flex justify-center p-3">
            <Button
              variant="outline"
              size="sm"
              onClick={() => setVisibleCount((n) => n + MOBILE_PAGE)}
            >
              {t("Show more")}
            </Button>
          </div>
        ) : null}
      </div>
    );
  }
  return (
    <div
      ref={viewport}
      className="max-h-[calc(100vh-15rem)] overflow-auto font-mono text-xs"
      onScroll={(event) => {
        const top = event.currentTarget.scrollTop;
        setView((v) => ({ ...v, top }));
      }}
    >
      <div style={{ height: offsets[first] }} />
      {entries.slice(first, end).map((entry) => (
        <div key={entry.id} data-log-id={entry.id}>
          {children(entry)}
        </div>
      ))}
      <div style={{ height: offsets[entries.length]! - offsets[end]! }} />
    </div>
  );
}
