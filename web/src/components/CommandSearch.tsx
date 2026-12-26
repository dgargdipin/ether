import { Badge, Tooltip, cn, toast } from "@braedonsaunders/appkit-ui";
import { CornerDownLeft, Loader2, Search, X } from "lucide-react";
import { useCallback, useEffect, useId, useMemo, useRef, useState } from "react";
import { createPortal } from "react-dom";
import { useLocation, useNavigate } from "react-router-dom";
import { api, apiFetch, CONFIG_SAVED, errorMessage } from "../lib/api";
import { pollDescription } from "../lib/descriptive-search";
import type { TitleCard } from "../lib/contract";
import { t, tn } from "../i18n";
import { BUILTIN, textOf, useRegistry, type Descriptor } from "../lib/extend";
import {
  pluginPageRoute,
  searchTextOf,
  type CommandMeta,
  type PageMeta,
} from "../lib/console-descriptors";
import { destinationsFrom } from "../lib/sitemap";
import { settingsIndex } from "../lib/settings-index";
import { searchSettings, tokenize } from "../lib/setting-search";
import {
  loadChangedSettings,
  refreshChangedSettings,
  useChangedSettings,
} from "../lib/changed-settings";
import { explainEntry, explainId } from "../lib/explain";
import { formatDateTime } from "../lib/format";
import { Artwork } from "./Artwork";
import { settingHref } from "./SettingFocus";
import { loadViewers, viewerName } from "./pickers";

function matches(q: string, ...fields: (string | undefined)[]): boolean {
  const hay = fields.filter(Boolean).join(" ").toLowerCase();
  return q
    .toLowerCase()
    .split(/\s+/)
    .filter(Boolean)
    .every((w) => hay.includes(w));
}

const ACTION_PREFIX = "action:";
const FILL_PREFIX = "fill:";
const FOCUSABLE =
  'a[href], button:not([disabled]), textarea:not([disabled]), input:not([disabled]), select:not([disabled]), [tabindex]:not([tabindex="-1"])';

interface PluginActionOutcome {
  toast?: string | { text: string; kind?: "success" | "error" | "info" };
  open?: { page?: string; route?: string; params?: Record<string, string> };
}

interface CommandSearchHit {
  id: string;
  type: string;
  title: string;
  subtitle?: string;
  href: string;
  badge?: string;
  meta?: string;
  poster?: string;
  mediaClass?: string;
}

interface CommandSearchGroup {
  id: string;
  label: string;
  hits: CommandSearchHit[];
}

interface CommandSearchResult {
  groups: CommandSearchGroup[];
  total: number;
  aiPending?: boolean;
  aiFailed?: boolean;
}

interface CommandSearchLabels {
  placeholder: string;
  ariaLabel: string;
  clear: string;
  searching: string;
  noMatches: (query: string) => string;
  navigate: string;
  open: string;
  close: string;
  resultCount: (count: number) => string;
}

function Highlight({ text, query }: { text: string; query: string }) {
  const index = text.toLowerCase().indexOf(query.toLowerCase());
  if (!query || index < 0) return text;
  return (
    <>
      {text.slice(0, index)}
      <mark className="bg-transparent font-semibold text-primary">
        {text.slice(index, index + query.length)}
      </mark>
      {text.slice(index + query.length)}
    </>
  );
}

function CommandSearchBox({
  search,
  onNavigate,
  className,
  labels,
  minimumQueryLength = 0,
  debounceMs = 180,
}: {
  search: (
    query: string,
    signal: AbortSignal,
    publish: (result: CommandSearchResult) => void,
  ) => Promise<CommandSearchResult>;
  onNavigate: (hit: CommandSearchHit) => void;
  className?: string;
  labels: CommandSearchLabels;
  minimumQueryLength?: number;
  debounceMs?: number;
}) {
  const inputRef = useRef<HTMLInputElement>(null);
  const rootRef = useRef<HTMLDivElement>(null);
  const resultsId = useId();
  const [query, setQuery] = useState("");
  const [open, setOpen] = useState(false);
  const [loading, setLoading] = useState(false);
  const [result, setResult] = useState<CommandSearchResult | null>(null);
  const [active, setActive] = useState(0);
  const hits = useMemo(() => result?.groups.flatMap((group) => group.hits) ?? [], [result]);

  useEffect(() => {
    function onKey(event: KeyboardEvent) {
      if ((event.metaKey || event.ctrlKey) && event.key.toLowerCase() === "k") {
        event.preventDefault();
        inputRef.current?.focus();
        inputRef.current?.select();
        setOpen(true);
      }
    }
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, []);

  useEffect(() => {
    function onPointerDown(event: PointerEvent) {
      if (!rootRef.current?.contains(event.target as Node)) setOpen(false);
    }
    document.addEventListener("pointerdown", onPointerDown);
    return () => document.removeEventListener("pointerdown", onPointerDown);
  }, []);

  useEffect(() => {
    const term = query.trim();
    if (term.length < minimumQueryLength) {
      setResult(null);
      setLoading(false);
      return;
    }
    const controller = new AbortController();
    setLoading(true);
    const timeout = window.setTimeout(async () => {
      try {
        const publish = (next: CommandSearchResult) => {
          if (controller.signal.aborted) return;
          setResult(next);
          setActive(0);
        };
        publish(await search(term, controller.signal, publish));
      } catch (error) {
        if (!controller.signal.aborted && (error as { name?: string })?.name !== "AbortError") {
          setResult({ groups: [], total: 0 });
        }
      } finally {
        if (!controller.signal.aborted) setLoading(false);
      }
    }, debounceMs);
    return () => {
      window.clearTimeout(timeout);
      controller.abort();
    };
  }, [debounceMs, minimumQueryLength, query, search]);

  const go = useCallback(
    (hit: CommandSearchHit | undefined) => {
      if (!hit) return;
      setOpen(false);
      setQuery("");
      setResult(null);
      inputRef.current?.blur();
      onNavigate(hit);
    },
    [onNavigate],
  );

  function onKeyDown(event: React.KeyboardEvent<HTMLInputElement>) {
    if (event.key === "Escape") {
      setOpen(false);
      inputRef.current?.blur();
      return;
    }
    if (!hits.length) return;
    if (event.key === "ArrowDown") {
      event.preventDefault();
      setActive((value) => (value + 1) % hits.length);
    } else if (event.key === "ArrowUp") {
      event.preventDefault();
      setActive((value) => (value - 1 + hits.length) % hits.length);
    } else if (event.key === "Enter") {
      event.preventDefault();
      go(hits[active]);
    }
  }

  const showPanel = open && query.trim().length >= minimumQueryLength;
  let itemIndex = -1;

  return (
    <div ref={rootRef} className={cn("relative", className)}>
      <div className="relative">
        <Search
          size={15}
          className="pointer-events-none absolute top-1/2 left-3 -translate-y-1/2 text-fg-subtle"
        />
        <input
          ref={inputRef}
          value={query}
          onChange={(event) => {
            setQuery(event.target.value);
            setOpen(true);
          }}
          onFocus={() => setOpen(true)}
          onKeyDown={onKeyDown}
          placeholder={labels.placeholder}
          aria-label={labels.ariaLabel}
          role="combobox"
          aria-expanded={showPanel}
          aria-controls={resultsId}
          className="h-9 w-full rounded-lg border border-border bg-bg-subtle pr-16 pl-9 text-sm text-fg transition-colors placeholder:text-fg-subtle hover:border-border-strong focus:border-primary focus:bg-surface focus:ring-2 focus:ring-ring/20 focus:outline-none"
        />
        <div className="absolute top-1/2 right-2.5 flex -translate-y-1/2 items-center gap-1">
          {loading ? (
            <Loader2 size={14} className="animate-spin text-fg-subtle" />
          ) : query ? (
            <button
              type="button"
              onClick={() => {
                setQuery("");
                setResult(null);
                inputRef.current?.focus();
              }}
              className="rounded p-0.5 text-fg-subtle hover:text-fg"
              aria-label={labels.clear}
            >
              <X size={14} />
            </button>
          ) : (
            <kbd className="hidden rounded border border-border bg-surface px-1.5 py-0.5 font-sans text-[10px] font-medium text-fg-subtle sm:inline">
              ⌘K
            </kbd>
          )}
        </div>
      </div>
      {showPanel ? (
        <div
          id={resultsId}
          className="absolute top-[calc(100%+6px)] left-0 z-50 max-h-[70vh] w-full min-w-88 overflow-y-auto rounded-xl border border-border bg-elevated p-1.5 shadow-lg sm:min-w-[26rem]"
          role="listbox"
        >
          {result && result.total > 0 ? (
            <>
              {result.groups.map((group) => (
                <div key={group.id} className="mb-1 last:mb-0">
                  <div className="px-2 pt-1.5 pb-1 text-[11px] font-semibold tracking-wider text-fg-subtle uppercase">
                    {group.label}
                  </div>
                  {group.hits.map((hit) => {
                    itemIndex += 1;
                    const index = itemIndex;
                    const selected = index === active;
                    const isTitle = group.id === "titles";
                    return (
                      <button
                        key={`${hit.type}-${hit.id}`}
                        type="button"
                        role="option"
                        aria-selected={selected}
                        onMouseEnter={() => setActive(index)}
                        onMouseDown={(event) => {
                          event.preventDefault();
                          go(hit);
                        }}
                        className={cn(
                          "flex w-full items-center gap-3 rounded-lg px-2 py-1.5 text-left transition-colors",
                          selected ? "bg-primary-subtle" : "hover:bg-surface-hover",
                        )}
                      >
                        {isTitle ? (
                          <Artwork
                            src={hit.poster}
                            mediaClass={hit.mediaClass}
                            alt=""
                            title=""
                            className="h-10 w-7 shrink-0 rounded"
                          />
                        ) : (
                          <span
                            className={cn(
                              "grid size-7 shrink-0 place-items-center rounded-md",
                              selected ? "bg-surface text-primary" : "bg-bg-subtle text-fg-muted",
                            )}
                          >
                            <Search size={15} />
                          </span>
                        )}
                        <span className="min-w-0 flex-1">
                          <span className="flex items-center gap-2">
                            <span className="truncate text-sm text-fg">
                              <Highlight text={hit.title} query={query.trim()} />
                            </span>
                            {hit.badge ? (
                              <Badge variant="secondary" className="shrink-0 text-[10px]">
                                {hit.badge}
                              </Badge>
                            ) : null}
                          </span>
                          {hit.subtitle ? (
                            <span className="block text-xs leading-snug text-fg-muted whitespace-normal break-words">
                              {hit.subtitle}
                            </span>
                          ) : null}
                        </span>
                        {hit.meta ? (
                          <span className="shrink-0 font-mono text-xs tabular-nums text-fg-muted">
                            {hit.meta}
                          </span>
                        ) : null}
                        {selected ? (
                          <CornerDownLeft size={13} className="shrink-0 text-primary" />
                        ) : null}
                      </button>
                    );
                  })}
                </div>
              ))}
              <div className="mt-1 flex items-center justify-between border-t border-border-subtle px-2 py-1.5 text-[11px] text-fg-subtle">
                <span>
                  <kbd className="font-sans">↑↓</kbd> {labels.navigate}
                  {"\u00A0\u00A0"}
                  <kbd className="font-sans">↵</kbd> {labels.open}
                  {"\u00A0\u00A0"}
                  <kbd className="font-sans">esc</kbd> {labels.close}
                </span>
                <span role="status">
                  {result.aiPending ? t("Searching with AI…") : labels.resultCount(result.total)}
                </span>
              </div>
            </>
          ) : loading ? (
            <div className="flex items-center gap-2 px-3 py-6 text-sm text-fg-subtle">
              <Loader2 size={15} className="animate-spin" />
              {result?.aiPending ? t("Searching with AI…") : labels.searching}
            </div>
          ) : (
            <div className="px-3 py-6 text-center text-sm text-fg-subtle">
              {result?.aiFailed
                ? t(
                    "AI search is unavailable or could not interpret this request. Try again or use filters.",
                  )
                : labels.noMatches(query.trim())}
            </div>
          )}
        </div>
      ) : null}
    </div>
  );
}

/**
 * ⌘K: jump to any page, section, viewer or collection, or start a common
 * task. Destinations and actions come from the descriptor registry (WS1d):
 * page descriptors (built-in and plugin) fill "Go to", command descriptors
 * with a route or plugin action fill "Actions". Agent suggestions are not ⌘K
 * actions.
 */
export function CommandSearch({ compact = false }: { compact?: boolean } = {}) {
  const navigate = useNavigate();
  const location = useLocation();
  const routeKey = `${location.pathname}${location.search}`;
  const prevRoute = useRef(routeKey);
  const [resetKey, setResetKey] = useState(0);
  const { descriptors } = useRegistry("page", "navItem", "command");
  const live = useRef<Descriptor[]>([]);
  live.current = descriptors;
  const changed = useChangedSettings();
  const isChangedRef = useRef(changed.isChanged);
  isChangedRef.current = changed.isChanged;
  useEffect(() => {
    window.addEventListener(CONFIG_SAVED, refreshChangedSettings);
    return () => window.removeEventListener(CONFIG_SAVED, refreshChangedSettings);
  }, []);
  const searchRoot = useRef<HTMLDivElement>(null);
  const settingsView = useRef<string | null>(null);
  const [dialogOpen, setDialogOpen] = useState(false);

  useEffect(() => {
    if (prevRoute.current === routeKey) return;
    prevRoute.current = routeKey;
    setDialogOpen(false);
    setResetKey((k) => k + 1);
  }, [routeKey]);
  const triggerRef = useRef<HTMLButtonElement>(null);
  const dialogRef = useRef<HTMLDivElement>(null);
  const navigatedRef = useRef(false);

  useEffect(() => {
    if (!compact) setDialogOpen(false);
  }, [compact]);

  useEffect(() => {
    if (!compact || dialogOpen) return;
    const onKey = (event: KeyboardEvent) => {
      if (event.altKey || !(event.metaKey || event.ctrlKey)) return;
      if (event.key.toLowerCase() !== "k") return;
      event.preventDefault();
      setDialogOpen(true);
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [compact, dialogOpen]);

  useEffect(() => {
    if (!compact || !dialogOpen) return;
    navigatedRef.current = false;
    const prevOverflow = document.body.style.overflow;
    document.body.style.overflow = "hidden";
    const focusTimer = window.setTimeout(() => {
      dialogRef.current?.querySelector<HTMLInputElement>("input")?.focus();
    }, 0);
    const onKeyDown = (event: KeyboardEvent) => {
      if (event.key === "Escape") {
        event.preventDefault();
        setDialogOpen(false);
        return;
      }
      if (event.key !== "Tab") return;
      const panel = dialogRef.current;
      if (!panel) return;
      const items = Array.from(panel.querySelectorAll<HTMLElement>(FOCUSABLE)).filter(
        (el) => el.offsetParent !== null || el === document.activeElement,
      );
      if (items.length === 0) {
        event.preventDefault();
        return;
      }
      const first = items[0]!;
      const last = items[items.length - 1]!;
      if (event.shiftKey) {
        if (document.activeElement === first || !panel.contains(document.activeElement)) {
          event.preventDefault();
          last.focus();
        }
      } else if (document.activeElement === last) {
        event.preventDefault();
        first.focus();
      }
    };
    document.addEventListener("keydown", onKeyDown);
    return () => {
      document.body.style.overflow = prevOverflow;
      window.clearTimeout(focusTimer);
      document.removeEventListener("keydown", onKeyDown);
      if (!navigatedRef.current && triggerRef.current && document.contains(triggerRef.current)) {
        triggerRef.current.focus();
      }
    };
  }, [compact, dialogOpen]);

  const search = useCallback(
    async (
      q: string,
      signal: AbortSignal,
      publish: (result: CommandSearchResult) => void,
    ): Promise<CommandSearchResult> => {
      const all = live.current;
      const view = q.trim().toLowerCase();
      const settingsOnly = settingsView.current === view;
      if (!settingsOnly) settingsView.current = null;
      if (!view) {
        return {
          groups: [
            {
              id: "settings-views",
              label: t("Settings"),
              hits: [
                {
                  id: `${FILL_PREFIX}changed`,
                  type: "setting-view",
                  title: t("Changed settings"),
                  subtitle: t("Settings that differ from the defaults"),
                  href: `${FILL_PREFIX}changed`,
                },
                {
                  id: `${FILL_PREFIX}essential`,
                  type: "setting-view",
                  title: t("Essential settings"),
                  subtitle: t("The settings most people need"),
                  href: `${FILL_PREFIX}essential`,
                },
              ],
            },
          ],
          total: 2,
        };
      }
      const pages = all.filter((d) => d.kind === "page") as Descriptor<PageMeta>[];
      const commands = all.filter((d) => d.kind === "command") as Descriptor<CommandMeta>[];
      const groups: CommandSearchGroup[] = [];
      const places = destinationsFrom(pages)
        .filter((d) => matches(q, d.title, d.page, d.keywords))
        .slice(0, 8)
        .map((d) => ({
          id: d.href,
          type: "page",
          title: d.title,
          subtitle: d.isPage ? undefined : d.page,
          href: d.href,
        }));
      if (places.length) groups.push({ id: "places", label: t("Go to"), hits: places });
      const snapshot = view === "changed" ? await loadChangedSettings() : null;
      if (signal.aborted) return { groups: [], total: 0 };
      const ranked = searchSettings(q, settingsIndex(), {
        isChanged: (key, scope) => {
          if (!snapshot) return isChangedRef.current(key, scope);
          const id = explainId(key, scope);
          return id !== undefined && snapshot.changed.has(id);
        },
      });
      const settings = (settingsOnly ? ranked : ranked.slice(0, 12)).map((r) => {
        const s = r.hit;
        const summary = explainEntry(s.key, s.scope)?.summary;
        return {
          id: `${s.href}|${s.title}`,
          type: "setting",
          title: s.title,
          subtitle: summary ? `${s.where} · ${summary}` : s.where,
          badge: r.changed
            ? t("Changed")
            : r.tier === "essential"
              ? undefined
              : r.tier === "more"
                ? t("More")
                : t("Expert"),
          href: settingHref(s.href, s.key, s.more),
        };
      });
      const settingsGroup: CommandSearchGroup = {
        id: "settings",
        label: t("Settings"),
        hits: settings,
      };
      if (settingsOnly)
        return { groups: settings.length ? [settingsGroup] : [], total: settings.length };
      // Settings lead when a word of the query names a setting but no page.
      const pageText = tokenize(
        destinationsFrom(pages)
          .map((d) => `${d.title} ${d.page ?? ""}`)
          .join(" "),
      );
      const settingsFirst =
        settings.length > 0 &&
        tokenize(q).some(
          (w) =>
            w.length >= 2 &&
            !pageText.some((p) => p.startsWith(w) || (w.length >= 3 && p.includes(w))),
        );
      if (settings.length && settingsFirst) groups.unshift(settingsGroup);
      else if (settings.length) groups.push(settingsGroup);
      const actions = commands
        .filter(
          (c) =>
            (c.meta?.route || c.meta?.action) &&
            !c.meta.agentSuggestion &&
            matches(q, textOf(c.label), searchTextOf(c.meta.keywords)),
        )
        .map((c) => ({
          id: c.id,
          type: "action",
          title: textOf(c.label),
          href:
            c.meta?.route ||
            `${ACTION_PREFIX}${encodeURIComponent(c.owner)}/${encodeURIComponent(c.meta!.action!)}`,
        }));
      if (actions.length) groups.push({ id: "actions", label: t("Actions"), hits: actions });
      const [viewers, collections, liveTV, titleResult] = await Promise.all([
        loadViewers().catch(() => []),
        api.collections().catch(() => []),
        q.trim()
          ? apiFetch<{
              channels: { id: string; name: string; number: string }[];
              programmes: {
                channelId: string;
                title: string;
                episodeTitle?: string;
                start: string;
              }[];
            }>(`/livetv/search?q=${encodeURIComponent(q)}`, { signal }).catch(() => null)
          : null,
        q.trim().length >= 3
          ? apiFetch<{ items: TitleCard[]; titleQuery?: boolean }>(
              `/catalog/search?q=${encodeURIComponent(q)}&limit=6&all=1&includeEpisodes=1`,
              { method: "POST", signal },
            ).catch(() => null)
          : null,
      ]);
      if (signal.aborted) return { groups: [], total: 0 };
      const people = viewers
        .filter((v) => matches(q, viewerName(v), v.username))
        .slice(0, 5)
        .map((v) => ({
          id: String(v.id),
          type: "viewer",
          title: viewerName(v),
          subtitle: v.isOwner ? t("Owner") : t("Viewer"),
          href: `/viewers/${v.id}`,
        }));
      if (people.length) groups.push({ id: "viewers", label: t("Viewers"), hits: people });
      const cols = (Array.isArray(collections) ? collections : [])
        .filter((c) => c.id && matches(q, c.name))
        .slice(0, 5)
        .map((c) => ({
          id: c.id!,
          type: "collection",
          title: c.name,
          subtitle: t("Collection"),
          href: `/collections/${encodeURIComponent(c.id!)}`,
        }));
      if (cols.length) groups.push({ id: "collections", label: t("Collections"), hits: cols });
      if (liveTV?.channels.length)
        groups.push({
          id: "live-channels",
          label: t("Channels"),
          hits: liveTV.channels.map((c) => ({
            id: `live-channel:${c.id}`,
            type: "channel",
            title: c.name,
            subtitle: c.number,
            href: `/livetv?channel=${encodeURIComponent(c.id)}`,
          })),
        });
      if (liveTV?.programmes.length)
        groups.push({
          id: "live-programmes",
          label: t("Guide"),
          hits: liveTV.programmes.map((p) => ({
            id: `live-programme:${p.channelId}:${p.start}`,
            type: "programme",
            title: p.title,
            subtitle: [p.episodeTitle, formatDateTime(p.start)].filter(Boolean).join(" · "),
            href: `/livetv?channel=${encodeURIComponent(p.channelId)}`,
          })),
        });
      const lexical = titleResult?.items ?? [];
      const withTitles = (titles: TitleCard[]) => {
        if (!titles.length) return groups;
        return [
          {
            id: "titles",
            label: t("Titles"),
            hits: titles.map((title) => ({
              id: title.key,
              type: title.type,
              title: title.title,
              subtitle: [
                title.type === "movie"
                  ? t("Movie")
                  : title.type === "show"
                    ? t("TV show")
                    : title.showTitle,
                title.year ? String(title.year) : undefined,
              ]
                .filter(Boolean)
                .join(" · "),
              poster: title.poster,
              mediaClass: title.mediaClass,
              href: `/libraries?title=${encodeURIComponent(title.key)}`,
            })),
          },
          ...groups,
        ];
      };
      const result = (titles: TitleCard[], aiPending = false, aiFailed = false) => {
        const ranked = withTitles(titles);
        return {
          groups: ranked,
          total: ranked.reduce((n, g) => n + g.hits.length, 0),
          aiPending,
          aiFailed,
        };
      };
      if (!titleResult || titleResult.titleQuery || !/\s/.test(q)) return result(lexical);

      let best = lexical;
      publish(result(best, true));
      const rank = (items: TitleCard[]) => {
        const seen = new Set<string>();
        best = [...items.slice(0, 6), ...lexical].filter((title) => {
          if (seen.has(title.key)) return false;
          seen.add(title.key);
          return true;
        });
      };
      try {
        const final = await pollDescription(
          `/catalog/search?q=${encodeURIComponent(q)}&describe=1`,
          signal,
          ({ items }) => {
            rank(items);
            publish(result(best, true));
          },
        );
        if (final.state === "ready") rank(final.items);
        return result(best, false, final.state === "failed");
      } catch {
        return result(best, false, true);
      }
    },
    [],
  );
  const runHit = useCallback(
    (href: string) => {
      if (href.startsWith(FILL_PREFIX)) {
        const text = href.slice(FILL_PREFIX.length);
        settingsView.current = text;
        window.setTimeout(() => {
          const input = searchRoot.current?.querySelector<HTMLInputElement>("input");
          if (!input) return;
          Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")?.set?.call(
            input,
            text,
          );
          input.dispatchEvent(new Event("input", { bubbles: true }));
          input.focus();
        }, 0);
        return;
      }
      if (!href.startsWith(ACTION_PREFIX)) {
        navigate(href);
        return;
      }
      const [rawOwner = "", rawAction = ""] = href.slice(ACTION_PREFIX.length).split("/", 2);
      const owner = decodeURIComponent(rawOwner);
      const action = decodeURIComponent(rawAction);
      if (!owner || owner === BUILTIN || !action) return;
      void apiFetch<PluginActionOutcome>(
        `/plugins/${encodeURIComponent(owner)}/actions/${encodeURIComponent(action)}`,
        { method: "POST", body: JSON.stringify({ params: {} }) },
      )
        .then((res) => {
          if (res?.toast) {
            const spec =
              typeof res.toast === "string"
                ? { text: res.toast, kind: "success" as const }
                : res.toast;
            if (spec.kind === "error") toast.error(spec.text);
            else if (spec.kind === "info") toast.info(spec.text);
            else toast.success(spec.text);
          }
          if (res?.open?.page) {
            const q = new URLSearchParams(res.open.params ?? {});
            const suffix = q.toString() ? `?${q}` : "";
            navigate(`${pluginPageRoute(owner, res.open.page)}${suffix}`);
          } else if (
            res?.open?.route &&
            res.open.route.startsWith("/") &&
            !res.open.route.startsWith("//")
          ) {
            navigate(res.open.route);
          }
        })
        .catch((e) => toast.error(errorMessage(e)));
    },
    [navigate],
  );

  const labels: CommandSearchLabels = {
    placeholder: t("Search or jump to…"),
    ariaLabel: t("Search Ether"),
    clear: t("Clear search"),
    searching: t("Searching…"),
    noMatches: (query: string) => t("Nothing matches “{query}”", { query }),
    navigate: t("navigate"),
    open: t("open"),
    close: t("close"),
    resultCount: (count: number) => tn(count, "{count} result", "{count} results"),
  };

  if (compact) {
    return (
      <>
        <Tooltip
          content={labels.ariaLabel}
          className="top-full right-0 bottom-auto left-auto mt-2 mb-0 translate-x-0 lg:right-auto lg:left-0"
        >
          <button
            ref={triggerRef}
            type="button"
            onClick={() => setDialogOpen(true)}
            aria-label={labels.ariaLabel}
            aria-keyshortcuts="Meta+K Control+K"
            aria-haspopup="dialog"
            aria-expanded={dialogOpen}
            className="ether-command-search-trigger inline-flex size-9 shrink-0 items-center justify-center rounded-md text-fg-muted transition-colors hover:bg-surface-hover hover:text-fg focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring/50"
          >
            <Search size={16} aria-hidden />
          </button>
        </Tooltip>
        {dialogOpen && typeof document !== "undefined"
          ? createPortal(
              <div className="fixed inset-0 z-[65] flex items-start justify-center p-3 pt-14">
                <div
                  className="absolute inset-0 bg-overlay/50 backdrop-blur-[2px]"
                  onClick={() => setDialogOpen(false)}
                  aria-hidden="true"
                />
                <div
                  ref={dialogRef}
                  role="dialog"
                  aria-modal="true"
                  aria-label={t("Search Ether")}
                  className="relative w-full max-w-md rounded-xl border border-border bg-surface p-1.5 shadow-lg"
                >
                  <div ref={searchRoot}>
                    <CommandSearchBox
                      className="w-full [&_[role=listbox]]:-left-1.5 [&_[role=listbox]]:top-[calc(100%+13px)] [&_[role=listbox]]:max-h-[calc(100dvh-7.5rem)] [&_[role=listbox]]:w-[calc(100%+0.75rem)] [&_[role=listbox]]:min-w-0"
                      search={search}
                      minimumQueryLength={0}
                      onNavigate={(hit) => {
                        if (!hit.href.startsWith(FILL_PREFIX)) {
                          navigatedRef.current = true;
                          setDialogOpen(false);
                        }
                        runHit(hit.href);
                      }}
                      labels={labels}
                    />
                  </div>
                </div>
              </div>,
              document.body,
            )
          : null}
      </>
    );
  }

  return (
    <div
      ref={searchRoot}
      className="ether-inline-command-search w-full max-w-md"
      onKeyDown={(event) => {
        if (event.key !== "Escape") return;
        const input = event.currentTarget.querySelector<HTMLInputElement>("input");
        if (input?.value) {
          input.blur();
          setResetKey((k) => k + 1);
        }
      }}
    >
      <CommandSearchBox
        key={resetKey}
        className="w-full"
        search={search}
        minimumQueryLength={0}
        onNavigate={(hit) => {
          runHit(hit.href);
          if (!hit.href.startsWith(FILL_PREFIX)) setResetKey((k) => k + 1);
        }}
        labels={labels}
      />
    </div>
  );
}
