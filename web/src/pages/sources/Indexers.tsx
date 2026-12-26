import { SourceConnection } from "../../components/ProxyRules";
import {
  Alert,
  AlertDescription,
  Badge,
  EmptyState,
  Input,
  SearchSelect,
  SettingsSection,
  confirmDialog,
  toast,
} from "@braedonsaunders/appkit-ui";
import { Globe, Link2, Plus, Puzzle, Search, Server } from "lucide-react";
import { useEffect, useMemo, useRef, useState } from "react";
import { Link, useSearchParams } from "react-router-dom";
import { useApp } from "../../app-context";
import { localized, t, tn } from "../../i18n";
import { searchSelectLabels } from "../../i18n/appkit-labels";
import { useLocale } from "../../i18n/react";
import { ActionMenu } from "../../components/ActionMenu";
import { MoreOptions } from "../../components/ConfigSection";
import { Drawer } from "../../components/Drawer";
import { ErrorPanel, LoadingRows } from "../../components/feedback";
import {
  ListInput,
  SecretInput,
  Segmented,
  TestButton,
  type TestState,
} from "../../components/fields";
import { Section } from "../../components/layout";
import { PageSections } from "../../components/PageHeader";
import { metadataSourcesOverview } from "../../lib/metadataSources";
import { SortableList } from "../../components/Sortable";
import { SaveBar, useDraft } from "../../components/SaveBar";
import { SettingsRow } from "../../components/SettingsRow";
import { api, apiFetch, errorMessage, newId } from "../../lib/api";
import { formatNumber, isPlainObject, relativeTime } from "../../lib/format";
import { useAsync } from "../../lib/hooks";
import { useStreamEvent } from "../../lib/stream";
import type {
  ClientIdentityConfig,
  Indexer,
  IndexerProtocol,
  IndexerStatus,
  PluginIndexerRow,
  SiteDefinition,
  SiteTestResult,
} from "../../lib/types";
import { librariesApi } from "../libraries/api";
import { useResolver } from "../releases/resolverDraft";
import { LANGUAGE_TAGS } from "../libraries/browser/CatalogPickers";
import { REGIONAL_TRACK_TAGS } from "../setup/language";
import {
  formatIndexerTestDiagnostic,
  IdentityRulesCard,
  IdentityRulesDrawer,
  IndexerIdentityRow,
} from "./IdentityRules";
import { hasUsableDebrid } from "./Debrid";
import {
  DailyLimitField,
  formatDailyLimitLabel,
  prowlarrLimitMatches,
} from "../../components/DailyLimitField";
import type { IndexerUsage, UsageReport } from "./IndexerUsage";
import {
  BoolRow,
  NumRow,
  OrderButtons,
  RecordDrawer,
  TextRow,
  recordErrors,
  swap,
  toastError,
  useTests,
  type Errors,
} from "./form";
import { SourceCard } from "./cards";
import {
  PluginIndexerCard,
  PluginIndexerDrawer,
  mergeIndexerRows,
  nextIndexerPriority,
  type IndexerListRow,
} from "./PluginIndexers";
import { testPluginSource, type PluginRecord } from "./PluginSources";
import { StremioMark } from "./marks";
import { addonsApi, normalizeAddonUrl, addonUrlHasDebridKey } from "../../components/addons/addons";
import { invalidateRegistry } from "../../lib/extend";
import {
  MissingDefinition,
  SiteDefinitionRow,
  SiteDefinitions,
  SitePicker,
  SiteSettingsFields,
  UploadDrawer,
  blankSiteIndexer,
  isBuiltin,
  siteKindLabel,
  siteProtocolLabel,
} from "./IndexerSites";

function IndexerRequestSummary({
  usage,
  prowlarrImport,
}: {
  usage: IndexerUsage;
  prowlarrImport?: Indexer["prowlarrImport"];
}) {
  const rollup = usage.last24Hours;
  if (!rollup) return null;
  const cap = usage.unlimitedDailyLimit ? 0 : usage.totalCap || usage.dailyLimit;
  const reset = usage.resetAt;
  const sourceNote = prowlarrImport
    ? prowlarrLimitMatches(
        usage.unlimitedDailyLimit ? 0 : usage.totalCap || usage.dailyLimit,
        usage.unlimitedDailyLimit,
        prowlarrImport,
      )
      ? t("Synced from Prowlarr")
      : t("Set on this indexer")
    : "";
  return (
    <div className="space-y-1">
      <div className="flex flex-wrap items-baseline gap-x-3 gap-y-0.5 text-sm">
        <p className="text-fg-muted">{t("Last 24 hours")}</p>
        <dl className="flex flex-wrap gap-x-3 gap-y-0.5 tabular-nums">
          {[
            { label: t("Searches"), count: rollup.searches },
            { label: t("Downloads"), count: rollup.grabs },
            { label: t("Background"), count: rollup.background },
          ].map(({ label, count }) => (
            <div key={label} className="flex gap-1.5">
              <dt className="text-fg-muted">{label}</dt>
              <dd className="font-medium text-fg">{formatNumber(count)}</dd>
            </div>
          ))}
        </dl>
      </div>
      <p className="text-xs text-fg-subtle">
        {usage.unlimitedDailyLimit
          ? t("Unlimited")
          : cap > 0 && reset
            ? t("Daily cap {cap} · resets {time}", {
                cap: formatNumber(cap),
                time: relativeTime(new Date(reset * 1000)),
              })
            : cap > 0
              ? formatDailyLimitLabel(cap)
              : t("Automatic limits")}
        {sourceNote ? ` · ${sourceNote}` : ""}
        {usage.enabled && usage.retryAt
          ? ` · ${t("Retries {time}", { time: relativeTime(new Date(usage.retryAt * 1000)) })}`
          : ""}
      </p>
    </div>
  );
}

type LiveIndexerStatus = Partial<
  Pick<
    IndexerStatus,
    | "id"
    | "indexer"
    | "pausedUntil"
    | "retryAt"
    | "hitsRemaining"
    | "grabsRemaining"
    | "missingDefinition"
    | "lastError"
  >
>;

/** A row's live search status from the dashboard: paused, waiting or capped. */
function LiveStatusBadge({
  s,
  dailyLimit,
  unlimitedDailyLimit,
  dailyGrabs,
}: {
  s: LiveIndexerStatus | undefined;
  dailyLimit: number;
  unlimitedDailyLimit?: boolean;
  dailyGrabs: number;
}) {
  if (!s) return null;
  const now = Date.now() / 1000;
  let status;
  if (Number(s.pausedUntil ?? 0) > now) {
    status = <Badge variant="warning">{t("Paused · retries automatically")}</Badge>;
  } else if (Number(s.retryAt ?? 0) > now) {
    status = <Badge variant="warning">{t("Waiting for service · retries automatically")}</Badge>;
  } else if (
    (!unlimitedDailyLimit && dailyLimit > 0 && Number(s.hitsRemaining) === 0) ||
    (dailyGrabs > 0 && Number(s.grabsRemaining) === 0)
  ) {
    status = <Badge variant="warning">{t("Personal cap reached")}</Badge>;
  }
  const loginRejected = s.lastError === "auth_failed";
  if (!loginRejected) return status ?? null;
  return (
    <>
      <Badge variant="destructive">{t("Login rejected")}</Badge>
      {status}
    </>
  );
}

function blankIndexer(priority: number): Indexer {
  return {
    id: newId("idx"),
    name: "",
    url: "",
    apiKey: "",
    dailyLimit: 0,
    dailyGrabs: 0,
    priority,
    enabled: true,
    movieCategories: null,
    tvCategories: null,
    protocol: "usenet",
  };
}

/** A Stremio stream addon: torrent results streamed through debrid. */
function blankStremioIndexer(priority: number): Indexer {
  return { ...blankIndexer(priority), kind: "stremio", protocol: "torrent" };
}

/**
 * A self-hosted Zilean instance: its Torznab endpoint is searched like any
 * other torrent indexer, so results stream through debrid.
 */
function blankZileanIndexer(priority: number): Indexer {
  return { ...blankIndexer(priority), kind: "zilean", protocol: "torrent" };
}

export function isStremio(ix: { kind?: string }) {
  return ix.kind === "stremio";
}

export function isZilean(ix: { kind?: string }) {
  return ix.kind === "zilean";
}

/**
 * The per-indexer release language: the audio language of the releases an
 * indexer returns, used only to fill a bare DUAL/MULTI whose name names no
 * dub. Empty is Automatic — the site's own declared language, when it has
 * one.
 */
function ReleaseLanguageSelect({
  value,
  onChange,
}: {
  value: string;
  onChange: (value: string) => void;
}) {
  const { locale } = useLocale();
  const options = useMemo(() => {
    const display = (code: string) => {
      try {
        return new Intl.DisplayNames([locale], { type: "language" }).of(code) ?? code;
      } catch {
        return code;
      }
    };
    const seen = new Set<string>();
    const out: { value: string; label: string }[] = [{ value: "", label: t("Automatic") }];
    for (const tag of LANGUAGE_TAGS) {
      if (seen.has(tag.toLowerCase())) continue;
      seen.add(tag.toLowerCase());
      out.push({ value: tag, label: `${display(tag)} (${tag})` });
    }
    for (const tag of REGIONAL_TRACK_TAGS) {
      if (seen.has(tag.toLowerCase())) continue;
      seen.add(tag.toLowerCase());
      out.push({ value: tag, label: `${display(tag)} (${tag})` });
    }
    if (value && !out.some((o) => o.value === value)) {
      out.push({ value, label: `${display(value)} (${value})` });
    }
    return out.sort((a, b) => {
      if (a.value === "") return -1;
      if (b.value === "") return 1;
      return a.label.localeCompare(b.label, locale);
    });
  }, [locale, value]);
  return (
    <div className="w-full sm:w-56">
      <SearchSelect
        {...searchSelectLabels()}
        value={value}
        options={options}
        onChange={onChange}
        ariaLabel={t("Release language")}
        searchable
        noneLabel={t("Automatic")}
      />
    </div>
  );
}

export { addonUrlHasDebridKey, normalizeAddonUrl } from "../../components/addons/addons";

/** The addon's host, shown instead of a URL whose path may hold settings. */
function addonHost(url: string): string {
  try {
    return new URL(normalizeAddonUrl(url)).host;
  } catch {
    return url;
  }
}

const PROTOCOLS: { value: IndexerProtocol; label: string }[] = localized(() => [
  { value: "usenet", label: t("Usenet (Newznab)") },
  { value: "torrent", label: t("Torrent (Torznab)") },
]);

function isTorrent(ix: { protocol?: string }) {
  return ix.protocol === "torrent";
}

/** The indexer API name for a protocol, as shown on badges. */
function protocolLabel(ix: { protocol?: string }) {
  return isTorrent(ix) ? "Torznab" : "Newznab";
}

/** The host of an address, or the address as typed when it is not a URL. */
function hostOf(url: string): string {
  try {
    return new URL(url).host;
  } catch {
    return url;
  }
}

function indexerName(ix: Indexer, i: number) {
  return (
    ix.name ||
    (isStremio(ix) && ix.url ? addonHost(ix.url) : ix.url) ||
    t("Indexer {number}", { number: i + 1 })
  );
}

/** A site's test: result count and a few sample titles, or the error. */
function SiteTestResults({ result }: { result: SiteTestResult }) {
  if (!result.ok) return null;
  const titles = result.titles ?? [];
  return (
    <Alert variant="success" role="status">
      <AlertDescription>
        <p>
          {titles.length
            ? tn(
                result.results,
                "Signed in and searched: {count} result, for example:",
                "Signed in and searched: {count} results, for example:",
              )
            : tn(
                result.results,
                "Signed in and searched: {count} result.",
                "Signed in and searched: {count} results.",
              )}
        </p>
        {titles.length ? (
          <ul className="mt-1 list-disc pl-5 text-xs">
            {titles.map((title) => (
              <li key={title}>{title}</li>
            ))}
          </ul>
        ) : null}
      </AlertDescription>
    </Alert>
  );
}

/**
 * Indexers in search order: sites, Newznab/Torznab URLs, Stremio addons and
 * the release sources plugins add, in one list with one order, each edited
 * in a drawer, followed by the site definitions and their settings edited
 * in place. `version` changes when indexers were added
 * elsewhere (Prowlarr import).
 */
export function IndexerList({
  version = 0,
  addRequest,
}: {
  version?: number;
  addRequest?: { nonce: number; type: "site" | "newznab" | "stremio" | "zilean" } | null;
}) {
  const { boot, dashboard, refreshDashboard } = useApp();
  const isFileSource = (id: string) => boot.sourcesFile?.indexers?.includes(id) ?? false;
  const config = useAsync(() => api.getConfig(), [version]);
  const requestUsage = useAsync(
    (signal) => apiFetch<UsageReport>("/indexer-usage", { signal }),
    [version, dashboard],
  );
  const identitySection = useAsync(
    () => api.getSection<ClientIdentityConfig | null>("clientIdentity"),
    [version],
  );
  // The one search order over owner rows and plugin sources (GET
  // /indexer-order), and the plugins' health for their rows.
  const [orderVersion, setOrderVersion] = useState(0);
  const searchOrder = useAsync(
    (signal) => api.indexerOrder(signal).catch(() => null),
    [version, orderVersion],
  );
  const pluginsQuery = useAsync(
    () => apiFetch<{ plugins?: PluginRecord[] } | PluginRecord[]>("/plugins").catch(() => null),
    [orderVersion],
  );
  const [pluginEditing, setPluginEditing] = useState<{
    source: PluginIndexerRow;
    enabled: boolean;
  } | null>(null);
  const [rulesOpen, setRulesOpen] = useState(false);
  const [params, setParams] = useSearchParams();
  const definitionsTab = params.get("section") === "definitions";
  const rulesLinked = params.get("identity") === "1";
  function closeRules() {
    setRulesOpen(false);
    if (rulesLinked) {
      const next = new URLSearchParams(params);
      next.delete("identity");
      setParams(next, { replace: true });
    }
  }
  const [sitesVersion, setSitesVersion] = useState(0);
  const sites = useAsync(() => api.sites.definitions(), [sitesVersion]);
  const statuses = useAsync(() => api.sites.status().catch(() => []), [version, sitesVersion]);
  const [editing, setEditing] = useState<{ index: number; draft: Indexer } | null>(null);
  const [picking, setPicking] = useState(false);
  /** Uploading a definition: "add" continues to a new indexer for it. */
  const [uploading, setUploading] = useState<"add" | "install" | null>(null);
  const [errors, setErrors] = useState<Errors>({});
  const [error, setError] = useState<unknown>(null);
  const [saving, setSaving] = useState(false);
  const { tests, runTest, reset } = useTests();
  const seenAdd = useRef(0);
  const [siteTest, setSiteTest] = useState<{ state: TestState; result?: SiteTestResult }>({
    state: { status: "idle" },
  });

  const cfg = config.data;
  const indexers = cfg?.indexers ?? [];
  const identityRules = identitySection.data?.value?.rules ?? cfg?.clientIdentity?.rules ?? [];
  const defaultUserAgent = identitySection.data?.defaultUserAgent ?? "";
  const definitions = sites.data ?? null;
  // A definition installed a moment ago, until the reloaded list includes it.
  const [installed, setInstalled] = useState<SiteDefinition | null>(null);
  const defFor = (ix: Indexer): SiteDefinition | undefined =>
    definitions?.find((d) => d.id === ix.definition) ??
    (installed && installed.id === ix.definition ? installed : undefined);
  const statusFor = (ix: Indexer) => statuses.data?.find((s) => s.indexerId === ix.id);
  const inUse = useMemo(
    () => new Set(indexers.filter(isBuiltin).map((ix) => ix.definition ?? "")),
    [indexers],
  );
  const usageFor = (ix: { id: string }) =>
    requestUsage.data?.indexers?.find((row) => row.id === ix.id);
  const notifyDefinitionsChanged = () => {
    setSitesVersion((v) => v + 1);
    void refreshDashboard();
  };

  const order = searchOrder.data;
  const rows = useMemo(() => mergeIndexerRows(indexers, order), [indexers, order]);
  const status = dashboard?.sections?.indexers;
  const live: LiveIndexerStatus[] = Array.isArray(status) ? status.filter(isPlainObject) : [];
  const liveByID = new Map<string, LiveIndexerStatus>();
  const liveByName = new Map<string, LiveIndexerStatus | undefined>();
  for (const entry of live) {
    if (entry.id) liveByID.set(entry.id, entry);
    if (entry.indexer) {
      liveByName.set(entry.indexer, liveByName.has(entry.indexer) ? undefined : entry);
    }
  }
  const nameCounts = new Map<string, number>();
  for (const { name } of [...indexers, ...(order?.plugins ?? [])]) {
    nameCounts.set(name, (nameCounts.get(name) ?? 0) + 1);
  }
  const statFor = (ix: { id: string; name: string }) => {
    const byID = liveByID.get(ix.id);
    if (byID) return byID;
    const legacy = liveByName.get(ix.name);
    if (legacy && !legacy.id && nameCounts.get(ix.name) === 1) return legacy;
  };
  const pluginsById = useMemo(() => {
    const raw = pluginsQuery.data;
    const list = Array.isArray(raw) ? raw : (raw?.plugins ?? []);
    return new Map(list.filter((p) => typeof p?.id === "string").map((p) => [p.id, p]));
  }, [pluginsQuery.data]);
  const categorySources = useAsync((signal) => librariesApi.catalogueSources(signal), [version]);
  useStreamEvent("plugins.changed", () => void categorySources.reload());
  const newPriority = () => nextIndexerPriority(indexers, order);

  /**
   * Saves owner rows. Priorities are kept as they are: plugin sources share
   * the same scale, so renumbering here would move rows past them.
   */
  async function commit(list: Indexer[], message: string) {
    await api.putSection("indexers", list);
    toast.success(message);
    await config.reload();
    setOrderVersion((v) => v + 1);
    void statuses.reload();
    void refreshDashboard();
  }

  /** Saves the one search order over both kinds of row. */
  async function saveOrder(next: IndexerListRow[]) {
    try {
      await api.saveIndexerOrder(next.map((row) => row.id));
      toast.success(t("Indexer order saved"));
    } catch (e) {
      toastError(t("Couldn't reorder indexers"), e);
    }
    await config.reload();
    setOrderVersion((v) => v + 1);
    void refreshDashboard();
  }

  const open = (index: number, draft: Indexer) => {
    setErrors({});
    setError(null);
    reset(draft.id);
    setSiteTest({ state: { status: "idle" } });
    setPicking(false);
    setEditing({ index, draft: structuredClone(draft) });
  };
  const close = () => {
    if (!saving) setEditing(null);
  };
  const addSite = (def: SiteDefinition) => {
    if (definitionsTab) setParams({});
    setInstalled(def);
    open(indexers.length, blankSiteIndexer(def, newPriority()));
  };
  useEffect(() => {
    if (!addRequest || !cfg || seenAdd.current === addRequest.nonce) return;
    seenAdd.current = addRequest.nonce;
    if (addRequest.type === "site") {
      setEditing(null);
      setPicking(true);
      return;
    }
    open(
      indexers.length,
      addRequest.type === "stremio"
        ? blankStremioIndexer(newPriority())
        : addRequest.type === "zilean"
          ? blankZileanIndexer(newPriority())
          : blankIndexer(newPriority()),
    );
  }, [addRequest, cfg, indexers.length]);

  async function save() {
    if (!editing || fileLocked) return;
    if (isNew && !editing.draft.id) {
      setErrors({ id: t("Required") });
      return;
    }
    const timeout = editing.draft.timeoutSeconds ?? 0;
    if (!Number.isInteger(timeout) || timeout < 0 || timeout > 300) {
      setErrors({
        timeoutSeconds: t("{field} between {min} and {max}", {
          field: t("Request timeout (seconds)"),
          min: 0,
          max: 300,
        }),
      });
      return;
    }
    const { index } = editing;
    const normalized: Indexer = {
      ...editing.draft,
      dailyLimit: editing.draft.unlimitedDailyLimit ? 0 : editing.draft.dailyLimit,
      unlimitedDailyLimit: editing.draft.unlimitedDailyLimit ? true : undefined,
    };
    const draft = isStremio(normalized)
      ? {
          ...normalized,
          url: normalizeAddonUrl(normalized.url),
          protocol: "torrent" as const,
        }
      : isZilean(normalized)
        ? { ...normalized, url: normalized.url.trim(), protocol: "torrent" as const }
        : normalized;
    const list =
      index < indexers.length
        ? indexers.map((ix, j) => (j === index ? draft : ix))
        : [...indexers, draft];
    setSaving(true);
    setErrors({});
    setError(null);
    try {
      await commit(list, index < indexers.length ? t("Indexer saved") : t("Indexer added"));
      setEditing(null);
    } catch (e) {
      setError(e);
      setErrors(recordErrors(e, `indexers[${index}].`));
    } finally {
      setSaving(false);
    }
  }

  async function remove() {
    if (!editing) return;
    const { index, draft } = editing;
    const ok = await confirmDialog({
      title: t("Remove indexer?"),
      message: t("{indexer} will no longer be searched.", { indexer: indexerName(draft, index) }),
      confirmLabel: t("Remove"),
      tone: "danger",
    });
    if (!ok) return;
    setSaving(true);
    setError(null);
    try {
      await commit(
        indexers.filter((_, j) => j !== index),
        t("Indexer removed"),
      );
      setEditing(null);
    } catch (e) {
      setError(e);
    } finally {
      setSaving(false);
    }
  }

  async function move(i: number, d: -1 | 1) {
    await saveOrder(swap(rows, i, i + d));
  }

  async function savePlugin() {
    if (!pluginEditing) return;
    const { source, enabled } = pluginEditing;
    // The row's Enabled is the plugin's streams role; its other roles keep
    // their state.
    const off = source.rolesOff.filter((role) => role !== "stream_source");
    if (!enabled) off.push("stream_source");
    setSaving(true);
    setError(null);
    try {
      await addonsApi.setRoles(source.plugin, off);
      invalidateRegistry();
      toast.success(t("Indexer saved"));
      setPluginEditing(null);
      setOrderVersion((v) => v + 1);
      void refreshDashboard();
    } catch (e) {
      setError(e);
    } finally {
      setSaving(false);
    }
  }

  async function testSite(draft: Indexer) {
    setSiteTest({ state: { status: "running" } });
    try {
      const r = await api.sites.test(draft);
      setSiteTest({
        state: r.ok
          ? { status: "ok", durationMs: r.durationMs }
          : { status: "fail", message: r.error ?? t("failed") },
        result: r,
      });
      void statuses.reload();
    } catch (e) {
      setSiteTest({ state: { status: "fail", message: errorMessage(e) } });
    }
  }

  if (config.error) return <ErrorPanel error={config.error} onRetry={() => void config.reload()} />;
  if (!cfg) return <LoadingRows rows={3} />;

  const draft = editing?.draft;
  const fileLocked = Boolean(
    editing && editing.index < indexers.length && isFileSource(editing.draft.id),
  );
  const set = (patch: Partial<Indexer>) =>
    setEditing((e) => (e ? { ...e, draft: { ...e.draft, ...patch } } : e));
  const isNew = editing ? editing.index >= indexers.length : false;
  const draftUsage = draft ? usageFor(draft) : undefined;
  const needsDebrid = indexers.some((ix) => isTorrent(ix) && ix.enabled) && !hasUsableDebrid(cfg);
  const builtin = draft ? isBuiltin(draft) : false;
  const stremio = draft ? isStremio(draft) : false;
  const zilean = draft ? isZilean(draft) : false;
  const draftDef = draft && builtin ? defFor(draft) : undefined;

  return (
    <>
      <PageSections
        ariaLabel={t("Indexers")}
        active={definitionsTab ? "definitions" : "indexers"}
        onSelect={(key) => setParams(key === "definitions" ? { section: key } : {})}
        tabs={[
          { key: "indexers", label: t("Indexers") },
          { key: "definitions", label: t("Site definitions") },
        ]}
      />
      {!definitionsTab ? (
        <>
          {needsDebrid ? (
            <Alert variant="info" role="status">
              <AlertDescription>
                {t("Torrent indexers need a debrid account to stream from.")}{" "}
                <Link to="/sources/debrid" className="font-medium underline underline-offset-2">
                  {t("Add a debrid provider")}
                </Link>
              </AlertDescription>
            </Alert>
          ) : null}
          <IdentityRulesCard
            rules={identityRules}
            defaultUserAgent={defaultUserAgent}
            onOpen={() => setRulesOpen(true)}
          />
          <Section
            id="sources-indexers"
            title={t("Indexers")}

            actions={
              <ActionMenu
                label={t("Add indexer")}
                variant="default"
                size="sm"
                items={[
                  {
                    key: "site",
                    label: t("Site…"),
                    icon: Globe,
                    onSelect: () => {
                      setEditing(null);
                      setPicking(true);
                    },
                  },
                  {
                    key: "newznab",
                    label: t("Newznab or Torznab URL…"),
                    icon: Link2,
                    onSelect: () => open(indexers.length, blankIndexer(indexers.length)),
                  },
                  {
                    key: "stremio",
                    label: t("Stremio addon URL…"),
                    icon: Puzzle,
                    onSelect: () => open(indexers.length, blankStremioIndexer(indexers.length)),
                  },
                  {
                    key: "zilean",
                    label: t("Zilean instance…"),
                    icon: Server,
                    onSelect: () => open(indexers.length, blankZileanIndexer(indexers.length)),
                  },
                ]}
              >
                <Plus size={14} /> {t("Add indexer")}
              </ActionMenu>
            }
            bodyClassName="space-y-3 p-4"
          >
            {rows.length === 0 ? (
              <EmptyState icon={<Search />} title={t("No indexers")} />
            ) : (
              <SortableList
                items={rows}
                getId={(row) => row.id}
                className="space-y-3"
                onReorder={(next) => void saveOrder(next)}
                canDrag={(row) => !isFileSource(row.id)}
                renderItem={(row, handle, i) => {
                  const order = (
                    <OrderButtons
                      label={row.kind === "plugin" ? row.source.name : indexerName(row.ix, i)}
                      i={i}
                      n={rows.length}
                      onMove={(d) => void move(i, d)}
                      disabled={isFileSource(row.id)}
                    />
                  );
                  if (row.kind === "plugin") {
                    const source = row.source;
                    const usage = usageFor(source);
                    const test = tests[source.id];
                    return (
                      <PluginIndexerCard
                        source={source}
                        position={i + 1}
                        plugin={pluginsById.get(source.plugin)}
                        details={usage ? <IndexerRequestSummary usage={usage} /> : null}
                        status={
                          <LiveStatusBadge s={statFor(source)} dailyLimit={0} dailyGrabs={0} />
                        }
                        tested={
                          test?.status === "ok"
                            ? { ok: true, message: test.message }
                            : test?.status === "fail"
                              ? { ok: false, message: test.message }
                              : undefined
                        }
                        order={order}
                        handle={handle}
                        onEdit={() => {
                          setError(null);
                          setPluginEditing({ source, enabled: source.enabled });
                        }}
                      />
                    );
                  }
                  const ix = row.ix;
                  const s = statFor(ix);
                  const label = indexerName(ix, i);
                  const usage = usageFor(ix);
                  const site = isBuiltin(ix);
                  const def = site ? defFor(ix) : undefined;
                  const tested = site ? statusFor(ix) : undefined;
                  return (
                    <SourceCard
                      name={label}
                      position={i + 1}
                      logo={isStremio(ix) ? <StremioMark /> : undefined}
                      description={
                        <div className="space-y-1">
                          <p>
                            {[
                              i === 0
                                ? t("Searched first")
                                : t("Priority {number}", { number: i + 1 }),
                              site && ix.url ? hostOf(ix.url) : "",
                              site && def && def.name !== label
                                ? t("{name} definition", { name: def.name })
                                : "",
                            ]
                              .filter(Boolean)
                              .join(" · ")}
                          </p>
                          {usage?.last24Hours ? (
                            <IndexerRequestSummary
                              usage={usage}
                              prowlarrImport={ix.prowlarrImport}
                            />
                          ) : ix.prowlarrImport ? (
                            <p className="text-xs text-fg-subtle">
                              {formatDailyLimitLabel(ix.dailyLimit, ix.unlimitedDailyLimit)}
                              {" · "}
                              {prowlarrLimitMatches(
                                ix.dailyLimit,
                                ix.unlimitedDailyLimit,
                                ix.prowlarrImport,
                              )
                                ? t("Synced from Prowlarr")
                                : t("Set on this indexer")}
                            </p>
                          ) : null}
                        </div>
                      }
                      meta={
                        <>
                          {site ? (
                            <>
                              <Badge variant="outline">{siteKindLabel(ix.protocol)}</Badge>
                              {(definitions && !def) || s?.missingDefinition === true ? (
                                <Badge variant="destructive">{t("Definition missing")}</Badge>
                              ) : null}
                              {tested ? (
                                <Badge
                                  variant={tested.ok ? "success" : "destructive"}
                                  title={tested.message}
                                >
                                  {tested.ok ? t("Test passed") : t("Test failed")}
                                </Badge>
                              ) : null}
                            </>
                          ) : isStremio(ix) ? (
                            <>
                              <Badge variant="outline">{t("Stremio addon")}</Badge>
                              {ix.useAddonOrder ? (
                                <Badge variant="outline">{t("Add-on order")}</Badge>
                              ) : null}
                            </>
                          ) : isZilean(ix) ? (
                            <Badge variant="outline">{t("Zilean")}</Badge>
                          ) : (
                            <Badge variant="outline">{protocolLabel(ix)}</Badge>
                          )}
                          {isFileSource(ix.id) ? (
                            <Badge variant="outline">{t("From the sources file")}</Badge>
                          ) : null}
                          {!ix.enabled ? <Badge variant="secondary">{t("Disabled")}</Badge> : null}
                          {ix.enabled ? (
                            <LiveStatusBadge
                              s={s}
                              dailyLimit={ix.dailyLimit}
                              unlimitedDailyLimit={ix.unlimitedDailyLimit}
                              dailyGrabs={ix.dailyGrabs}
                            />
                          ) : null}
                        </>
                      }
                      order={order}
                      handle={isFileSource(ix.id) ? undefined : handle}
                      fileLocked={isFileSource(ix.id)}
                      editLabel={
                        isFileSource(ix.id)
                          ? t("View {name}", { name: label })
                          : t("Edit {name}", { name: label })
                      }
                      onEdit={() => open(row.index, ix)}
                    />
                  );
                }}
              />
            )}
          </Section>
        </>
      ) : (
        <SiteDefinitions
          definitions={definitions}
          definitionsError={sites.error}
          inUse={inUse}
          onAdd={addSite}
          onUpload={() => setUploading("install")}
          onDefinitionsChanged={notifyDefinitionsChanged}
        />
      )}

      <UploadDrawer
        open={uploading !== null}
        onClose={() => setUploading(null)}
        onInstalled={(def) => {
          const next = uploading;
          setUploading(null);
          notifyDefinitionsChanged();
          if (next === "add") addSite(def);
        }}
      />

      <Drawer
        open={picking}
        onClose={() => setPicking(false)}
        title={t("Add a site")}

        size="lg"
      >
        {sites.error ? (
          <ErrorPanel error={sites.error} onRetry={() => void sites.reload()} />
        ) : definitions === null ? (
          <LoadingRows rows={3} />
        ) : (
          <SitePicker
            definitions={definitions}
            inUse={inUse}
            onInstalled={notifyDefinitionsChanged}
            onPick={addSite}
            onUpload={() => {
              setPicking(false);
              setUploading("add");
            }}
            onOpenDefinitions={() => {
              setPicking(false);
              setParams({ section: "definitions" });
            }}
          />
        )}
      </Drawer>

      <RecordDrawer
        fileLocked={fileLocked}
        enabled={draft?.enabled}
        onEnabledChange={(enabled) => set({ enabled })}
        open={editing !== null}
        onClose={close}
        title={
          isNew
            ? builtin
              ? (draftDef?.name ?? t("New site"))
              : stremio
                ? t("New Stremio addon")
                : zilean
                  ? t("New Zilean instance")
                  : t("New indexer")
            : draft && editing
              ? indexerName(draft, editing.index)
              : ""
        }
        description={
          draft
            ? builtin
              ? siteKindLabel(draft.protocol)
              : stremio
                ? t("Stremio addon · Torrent")
                : zilean
                  ? t("Zilean · Torrent")
                  : isTorrent(draft)
                    ? t("Torznab indexer")
                    : t("Newznab indexer")
            : undefined
        }
        onSave={() => void save()}
        saving={saving}
        saveLabel={t("Save indexer")}
        onRemove={isNew ? undefined : () => void remove()}
        removeLabel={t("Remove indexer")}
        error={error}
        tools={
          draft ? (
            builtin ? (
              <TestButton
                state={siteTest.state}
                onTest={() => void testSite(draft)}
                disabled={!draftDef}
              />
            ) : (
              <TestButton
                state={tests[draft.id] ?? { status: "idle" }}
                onTest={() =>
                  runTest(draft.id, async () => {
                    const res = await api.testIndexer(
                      stremio
                        ? { ...draft, url: normalizeAddonUrl(draft.url), protocol: "torrent" }
                        : draft,
                    );
                    void requestUsage.reload();
                    return { ...res, detail: formatIndexerTestDiagnostic(res) };
                  })
                }
                disabled={!draft.url}
              />
            )
          ) : null
        }
      >
        {draft ? (
          <>
            {draftUsage ? (
              <IndexerRequestSummary usage={draftUsage} prowlarrImport={draft.prowlarrImport} />
            ) : null}
            {builtin && definitions && !draftDef ? (
              <MissingDefinition id={draft.definition} />
            ) : null}
            {builtin && siteTest.result ? <SiteTestResults result={siteTest.result} /> : null}
            {builtin ? (
              <SettingsSection title={t("Site")}>
                <TextRow
                  setting="indexer-name"
                  label={t("Name")}
                  value={draft.name}
                  onChange={(v) => set({ name: v })}
                />
                <TextRow
                  setting="indexer-site-address"
                  label={t("Site address")}
                  type="url"
                  value={draft.url}
                  placeholder={draftDef?.links[0]}
                  help={
                    draftDef && draftDef.links.length > 1
                      ? t("Also: {links}", { links: draftDef.links.slice(1).join(", ") })
                      : undefined
                  }
                  error={errors.url}
                  onChange={(v) => set({ url: v })}
                />
                {draftDef ? <SiteDefinitionRow def={draftDef} /> : null}
                <SettingsRow
                  setting="indexer-protocol"
                  title={t("Protocol")}
                  description={
                    isTorrent(draft)
                      ? t("Torrent releases stream through your debrid account.")
                      : t("Usenet releases stream from your Usenet providers.")
                  }
                  control={<Badge variant="outline">{siteProtocolLabel(draft.protocol)}</Badge>}
                />
              </SettingsSection>
            ) : stremio ? (
              <SettingsSection title={t("Addon")}>
                <TextRow
                  setting="indexer-name"
                  label={t("Name")}
                  value={draft.name}
                  onChange={(v) => set({ name: v })}
                />
                <TextRow
                  setting="indexer-addon-url"
                  label={t("Addon URL")}
                  type="url"
                  value={draft.url}
                  placeholder="https://addon.example/manifest.json"
                  help={t(
                    "Paste the addon's install link. Choose an addon that exposes torrent results; direct or proxied playback links alone are not supported. Ether streams through your configured debrid accounts.",
                  )}
                  error={errors.url}
                  onChange={(v) => set({ url: v })}
                />
                <BoolRow
                  setting="indexer-addon-order"
                  label={t("Use the add-on's order")}
                  help={t(
                    "Keep this add-on's result order instead of re-ranking with the quality profile. Compatibility, language, reject and health rules still apply, and indexer order places this source among other indexers.",
                  )}
                  value={Boolean(draft.useAddonOrder)}
                  onChange={(v) => set({ useAddonOrder: v || undefined })}
                />
                {draft.url.includes("torrentio.strem.fun") ? (
                  <p className="px-5 text-sm text-fg-muted">
                    {t(
                      "Lookups go to torrentio.strem.fun. Prefer your own? Use Torznab (Prowlarr, Jackett, Zilean).",
                    )}
                  </p>
                ) : null}
                {addonUrlHasDebridKey(draft.url) ? (
                  <Alert variant="warning" role="status">
                    <AlertDescription>
                      {t(
                        "This link includes a debrid API key. Ether checks your debrid accounts itself, so the addon doesn't need it: a key only adds cached hints, and it is then also stored in this link on this server.",
                      )}
                    </AlertDescription>
                  </Alert>
                ) : null}
              </SettingsSection>
            ) : zilean ? (
              <SettingsSection title={t("Instance")}>
                <TextRow
                  setting="indexer-name"
                  label={t("Name")}
                  value={draft.name}
                  onChange={(v) => set({ name: v })}
                />
                <TextRow
                  setting="indexer-instance-url"
                  label={t("Instance URL")}
                  type="url"
                  value={draft.url}
                  placeholder="http://zilean:8181"
                  help={t(
                    "Paste the Zilean instance's address. Ether queries its Torznab API and streams the torrents it indexes through your debrid account.",
                  )}
                  error={errors.url}
                  onChange={(v) => set({ url: v })}
                />
              </SettingsSection>
            ) : (
              <SettingsSection title={t("Connection")}>
                <SettingsRow
                  setting="indexer-protocol"
                  title={t("Protocol")}
                  description={
                    isTorrent(draft)
                      ? t("Torrent releases stream through your debrid account.")
                      : t("Usenet releases stream from your Usenet providers.")
                  }
                  control={
                    <Segmented
                      ariaLabel={t("Protocol")}
                      size="sm"
                      options={PROTOCOLS}
                      value={isTorrent(draft) ? "torrent" : "usenet"}
                      onChange={(v) => set({ protocol: v })}
                    />
                  }
                />
                <TextRow
                  setting="indexer-name"
                  label={t("Name")}
                  value={draft.name}
                  onChange={(v) => set({ name: v })}
                />
                <TextRow
                  setting="indexer-url"
                  label={t("URL")}
                  type="url"
                  value={draft.url}
                  placeholder="https://indexer.example.com"
                  help={t("/api is added automatically.")}
                  error={errors.url}
                  onChange={(v) => set({ url: v })}
                />
                <SettingsRow setting="indexer-api-key" stacked title={t("API key")}>
                  <SecretInput
                    ariaLabel={t("API key")}
                    value={draft.apiKey}
                    disabled={fileLocked}
                    onChange={(v) => set({ apiKey: v })}
                  />
                </SettingsRow>
              </SettingsSection>
            )}
            {editing && !isNew && (
              <SourceConnection
                address={indexers[editing.index]?.url || draftDef?.links[0]}
                route={stremio ? "stremio" : "indexers"}
              />
            )}
            <IndexerIdentityRow
              indexer={draft}
              rules={identityRules}
              indexers={indexers}
              onManage={() => setRulesOpen(true)}
            />
            {builtin && draftDef ? (
              <SiteSettingsFields def={draftDef} draft={draft} onChange={set} errors={errors} />
            ) : null}
            <MoreOptions
              label={t("More options")}
              reveal={fileLocked || Boolean(errors.id) || Boolean(errors.dailyLimit)}
            >
              <TextRow
                setting="indexer-source-id"
                label={t("Source ID")}
                value={draft.id}
                readOnly={!isNew}
                onChange={(id) => set({ id })}
                error={errors.id}
              />
              <NumRow
                setting="indexer-priority"
                label={t("Priority")}
                value={draft.priority}
                onChange={(priority) => set({ priority })}
                help={t("Lower numbers are tried first.")}
              />
              {stremio ? null : (
                <SettingsSection
                  title={t("Release language")}
                  description={t(
                    "The audio language of the releases this indexer returns. It fills the dub a bare DUAL or MULTI release name leaves unnamed; a language named in a release always wins. Sites that declare their own language use it unless you set one here.",
                  )}
                >
                  <SettingsRow
                    setting="indexer-language"
                    title={t("Language")}
                    description={t("Automatic uses the site's own language, when it declares one.")}
                    control={
                      <ReleaseLanguageSelect
                        value={draft.language ?? ""}
                        onChange={(v) => set({ language: v })}
                      />
                    }
                  />
                </SettingsSection>
              )}
              <SettingsSection
                title={t("Optional daily caps")}
                description={
                  builtin
                    ? t(
                        "Sites report no limits to Ether. Add a cap if the site restricts how often you search or download.",
                      )
                    : stremio
                      ? t(
                          "Ether follows the addon's rate limit responses automatically. Add a cap if you want fewer searches.",
                        )
                      : t(
                          "Ether follows service limit responses automatically. Add a lower personal cap only if you want one.",
                        )
                }
              >
                <DailyLimitField
                  dailyLimit={draft.dailyLimit}
                  unlimitedDailyLimit={draft.unlimitedDailyLimit}
                  usedToday={
                    draftUsage ? draftUsage.today.hits + draftUsage.today.grabs : undefined
                  }
                  prowlarrImport={draft.prowlarrImport}
                  error={errors.dailyLimit}
                  disabled={fileLocked}
                  lockNote={
                    boot.locked?.includes("indexers") ? t("Fixed by operator policy") : undefined
                  }
                  onChange={(next) =>
                    set({
                      dailyLimit: next.dailyLimit,
                      unlimitedDailyLimit: next.unlimitedDailyLimit || undefined,
                    })
                  }
                />
                {stremio ? null : (
                  <NumRow
                    setting="indexer-daily-grabs"
                    label={
                      isTorrent(draft) ? t("Torrent downloads per day") : t("NZB downloads per day")
                    }
                    value={draft.dailyGrabs}
                    min={0}
                    help={
                      builtin ? t("0 = no cap.") : t("0 = automatic. Counts files, not movie data.")
                    }
                    error={errors.dailyGrabs}
                    onChange={(n) => set({ dailyGrabs: n })}
                  />
                )}
              </SettingsSection>
              {builtin || stremio ? null : (
                <SettingsSection title={t("Timeouts")}>
                  <SettingsRow
                    setting="indexer-request-timeout"
                    title={t("Request timeout (seconds)")}
                    description={
                      errors.timeoutSeconds ? (
                        <span className="text-danger">{errors.timeoutSeconds}</span>
                      ) : (
                        t("Blank or 0 = automatic (default {seconds}s).", {
                          seconds:
                            draft.prowlarrImport || draft.id.startsWith("prowlarr-") ? 60 : 30,
                        })
                      )
                    }
                    control={
                      <Input
                        type="number"
                        inputMode="numeric"
                        aria-label={t("Request timeout (seconds)")}
                        min={0}
                        max={300}
                        step={1}
                        placeholder={t("Automatic")}
                        className="w-28"
                        value={draft.timeoutSeconds ? String(draft.timeoutSeconds) : ""}
                        onChange={(e) => {
                          const raw = e.target.value.trim();
                          if (raw === "") {
                            set({ timeoutSeconds: 0 });
                            return;
                          }
                          const n = Number(raw);
                          if (Number.isFinite(n)) {
                            set({ timeoutSeconds: n });
                          }
                        }}
                      />
                    }
                  />
                </SettingsSection>
              )}
              {builtin || stremio ? null : (
                <SettingsSection title={t("Categories")}>
                  {order?.animeOnly?.includes(draft.id) ? (
                    <p className="px-4 py-2 text-sm text-fg-muted">
                      {t("Anime only: Ether skips this source for other titles")}
                    </p>
                  ) : null}
                  <SettingsRow
                    setting="indexer-movie-categories"
                    stacked
                    title={t("Movie categories")}
                    description={t(
                      "{protocol} category ids. Empty uses the standard movie categories.",
                      { protocol: protocolLabel(draft) },
                    )}
                  >
                    <ListInput
                      numeric
                      ariaLabel={t("Movie categories")}
                      value={draft.movieCategories}
                      onChange={(v) => set({ movieCategories: v.length ? (v as number[]) : null })}
                      placeholder="2000, 2040"
                    />
                  </SettingsRow>
                  <SettingsRow
                    setting="indexer-tv-categories"
                    stacked
                    title={t("TV categories")}
                    description={t("Empty uses the standard TV categories.")}
                  >
                    <ListInput
                      numeric
                      ariaLabel={t("TV categories")}
                      value={draft.tvCategories}
                      onChange={(v) => set({ tvCategories: v.length ? (v as number[]) : null })}
                      placeholder="5000, 5040"
                    />
                  </SettingsRow>
                  {(categorySources.data ?? [])
                    .filter((source) => source.searchCategories?.length)
                    .map((source) => {
                      const key = `${source.pluginId}:${source.kindKey}`;
                      const label = t("{kind} categories", {
                        kind: source.kindLabel ?? source.name,
                      });
                      return (
                        <SettingsRow
                          key={key}
                          stacked
                          title={label}
                          description={t("Empty uses the catalogue’s standard categories.")}
                        >
                          <ListInput
                            numeric
                            ariaLabel={label}
                            value={draft.kindCategories?.[key] ?? null}
                            onChange={(v) => {
                              const kindCategories = { ...draft.kindCategories };
                              if (v.length) kindCategories[key] = v as number[];
                              else delete kindCategories[key];
                              set({ kindCategories });
                            }}
                            placeholder={source.searchCategories?.join(", ")}
                          />
                        </SettingsRow>
                      );
                    })}
                </SettingsSection>
              )}
            </MoreOptions>
          </>
        ) : null}
      </RecordDrawer>

      <PluginIndexerDrawer
        source={pluginEditing?.source ?? null}
        enabled={pluginEditing?.enabled ?? true}
        onEnabledChange={(enabled) => setPluginEditing((e) => (e ? { ...e, enabled } : e))}
        plugin={pluginEditing ? pluginsById.get(pluginEditing.source.plugin) : undefined}
        usage={(() => {
          const usage = pluginEditing ? usageFor(pluginEditing.source) : undefined;
          return usage ? <IndexerRequestSummary usage={usage} /> : null;
        })()}
        testState={(pluginEditing && tests[pluginEditing.source.id]) || { status: "idle" }}
        onTest={() => {
          if (!pluginEditing) return;
          const { id, plugin } = pluginEditing.source;
          runTest(id, () => testPluginSource(plugin));
        }}
        saving={saving}
        error={error}
        onSave={() => void savePlugin()}
        onClose={() => {
          if (!saving) setPluginEditing(null);
        }}
      />

      <IdentityRulesDrawer
        open={rulesOpen || rulesLinked}
        stacked={editing !== null}
        rules={identityRules}
        indexers={indexers}
        defaultUserAgent={defaultUserAgent}
        onClose={closeRules}
        onSaved={async () => {
          await Promise.all([identitySection.reload(), config.reload()]);
        }}
      />
    </>
  );
}

/**
 * Sources › Indexers: the owner switch that lets a detail page's
 * file-availability check open on-demand add-on stream links. Off by
 * default; when off an undecided check never hides Play. Warm-ups,
 * prefetch, discovery and idle background work always refuse.
 */
export function AddonStreamsSection() {
  const { config, resolver } = useResolver();
  const saved = useMemo(
    () => (resolver ? Boolean(resolver.openOnDemandAddonStreams) : null),
    [resolver],
  );
  const { draft, setDraft, dirty, reset } = useDraft<boolean>(saved);
  // Cinemeta numbers specials for add-on streams.
  const cinemeta = useAsync(metadataSourcesOverview, []).data?.endpoints?.cinemeta;
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState<unknown>(null);
  if (config.error) return <ErrorPanel error={config.error} onRetry={() => void config.reload()} />;
  if (draft === null) return null;
  async function submit() {
    if (draft === null) return;
    setSaving(true);
    setError(null);
    try {
      await api.putSection("resolver", { openOnDemandAddonStreams: draft });
      toast.success(t("Setting saved"));
      await config.reload();
    } catch (e) {
      setError(e);
    } finally {
      setSaving(false);
    }
  }
  return (
    <SettingsSection title={t("Add-on streams")}>
      <BoolRow
        setting="addon-streams-open-links"
        label={t("Let availability checks open add-on streams")}
        value={draft}
        help={t(
          "Off by default. When on, the file check behind a detail page may open an on-demand add-on link within its existing timeouts and limits. Opening a link can make the add-on fetch, import or download the release. Warm-ups, prefetch and other background work never open links.",
        )}
        onChange={setDraft}
      />
      {cinemeta ? (
        <p className="px-4 py-3 [overflow-wrap:anywhere] text-xs text-fg-muted sm:px-5">
          {t("Cinemeta uses a custom endpoint ({variable}): {url}", { ...cinemeta })}
        </p>
      ) : null}
      <SaveBar
        dirty={dirty}
        saving={saving}
        error={error}
        onSave={submit}
        onDiscard={() => {
          reset();
          setError(null);
        }}
      />
    </SettingsSection>
  );
}
