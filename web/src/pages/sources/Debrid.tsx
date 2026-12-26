import { SourceConnection } from "../../components/ProxyRules";
import {
  providerSpeedMetric,
  ProviderSpeedButton,
  ProviderSpeedReport,
  useProviderSpeed,
} from "./provider-speed";
import { SourceEditorHeader, SourceEditorMetrics } from "../../components/SourceEditorSummary";
import { formatThroughput } from "../../lib/format";
import { t, tn, tx } from "../../i18n";
import {
  Alert,
  AlertDescription,
  Badge,
  Button,
  EmptyState,
  SearchSelect,
  SettingsSection,
  confirmDialog,
  toast,
} from "@braedonsaunders/appkit-ui";
import { Cloud, Plus } from "lucide-react";
import { useCallback, useEffect, useMemo, useRef, useState, type ReactNode } from "react";
import { Link, useLocation, useNavigate, useSearchParams } from "react-router-dom";
import { useApp } from "../../app-context";
import { MoreOptions } from "../../components/ConfigSection";
import { ErrorPanel, LoadingRows } from "../../components/feedback";
import { SecretInput, TestButton } from "../../components/fields";
import { Section } from "../../components/layout";
import { SaveBar, useDraft } from "../../components/SaveBar";
import { SettingsRow } from "../../components/SettingsRow";
import { api, ApiError, newId } from "../../lib/api";
import { fixed, formatBytes, formatDateTime, formatNumber, relativeTime } from "../../lib/format";
import { useAsync, useInterval } from "../../lib/hooks";
import type {
  DebridConfig,
  DebridEngineStatus,
  DebridLatency,
  DebridKind,
  DebridProvider,
  DebridProviderStatus,
  EtherConfig,
} from "../../lib/types";
import {
  environmentLockNote,
  SchemaField,
  useSettingsSchema,
  type FieldDef,
} from "../settings/SchemaForm";
import { PluginSourceCards, SourceCard, debridFix } from "./cards";
import {
  addableKinds,
  debridKindsFrom,
  debridPlaybackNote,
  kindInfo,
  kindLabel,
  kindOptions,
} from "./debrid-kinds";
import { debridMark } from "./marks";
import {
  OrderButtons,
  RecordDrawer,
  NumRow,
  orderProviders,
  TextRow,
  recordErrors,
  swap,
  toastError,
  useTests,
  type Errors,
} from "./form";
import { SortableList } from "../../components/Sortable";

type KindList = ReturnType<typeof debridKindsFrom>;

function debridKindLabel(kinds: KindList, kind: string): string {
  return kindLabel(kinds, kind);
}

/** Defaults for servers that report no debrid section yet. */
const EMPTY: DebridConfig = { providers: [], cachedOnly: true, removeUncached: true };

/** Debrid settings for `cfg`, with defaults filled in. */
function debridOf(cfg: EtherConfig): DebridConfig {
  return { ...EMPTY, ...cfg.debrid };
}

/** Whether any debrid account can be used (enabled and has a key). */
export function hasUsableDebrid(cfg: EtherConfig): boolean {
  return (cfg.debrid?.providers ?? []).some((p) => p.enabled && p.apiKey !== "");
}

function blankProvider(priority: number, kind: DebridKind): DebridProvider {
  return {
    id: newId("debrid"),
    name: "",
    kind,
    apiKey: "",
    priority,
    enabled: true,
  };
}

function providerName(kinds: KindList, p: DebridProvider, i: number) {
  return p.name || debridKindLabel(kinds, p.kind) || t("Provider {number}", { number: i + 1 });
}

function role(i: number) {
  return i === 0 ? t("Tried first") : t("Priority {number}", { number: i + 1 });
}

/** Counters and last activity for one provider's row. */
function activity(s: DebridProviderStatus): string[] {
  const out: string[] = [];
  const requests = Number(s.requests ?? 0);
  if (requests > 0) out.push(tn(requests, "{count} request", "{count} requests"));
  if (s.cached || s.notCached)
    out.push(
      t("{cached} cached · {notCached} not cached", {
        cached: formatNumber(Number(s.cached ?? 0)),
        notCached: formatNumber(Number(s.notCached ?? 0)),
      }),
    );
  if (s.blocked)
    out.push(t("{count} blocked by provider", { count: formatNumber(Number(s.blocked)) }));
  if (s.failures) out.push(tn(Number(s.failures), "{count} failure", "{count} failures"));
  if (s.reused && !s.api?.reuseHits)
    out.push(t("{count} reused", { count: formatNumber(Number(s.reused)) }));
  if (s.linksRefreshed)
    out.push(tn(Number(s.linksRefreshed), "{count} link refreshed", "{count} links refreshed"));
  // In a cluster the account's concurrent API calls are divided among nodes.
  const slots = Number(s.slots ?? 0);
  const account = Number(s.accountSlots ?? 0);
  if (account > 0 && slots !== account)
    out.push(
      tn(
        account,
        "this node: {slots} of {count} API connection",
        "this node: {slots} of {count} API connections",
        { slots },
      ),
    );
  if (s.queuedDetail) out.push(s.queuedDetail);
  if (s.lastSuccess) out.push(t("last worked {time}", { time: relativeTime(s.lastSuccess) }));
  return out;
}

function apiActivity(api: DebridProviderStatus["api"]) {
  if (!api || !api.attempts) return null;
  return (
    <span className="block tabular-nums">
      {t("{attempts} API attempts · {retries} retries · {limited} rate-limited", {
        attempts: formatNumber(api.attempts),
        retries: formatNumber(api.retries),
        limited: formatNumber(api.limited),
      })}
      {api.reuseHits || api.rememberedHits ? (
        <span className="block">
          {t("{reused} account reuses · {remembered} remembered answers", {
            reused: formatNumber(api.reuseHits),
            remembered: formatNumber(api.rememberedHits),
          })}
        </span>
      ) : null}
      {api.firstPlays > 0 ? (
        <span className="block">
          {t("{average} API calls per first play", {
            average: formatNumber(api.firstPlayCalls / api.firstPlays, 1),
          })}
        </span>
      ) : null}
    </span>
  );
}

function ms(n: number): string {
  // Half a second and up reads better in seconds ("0.8 s").
  return n >= 500 ? `${fixed(n / 1000, 1)} s` : `${fixed(n, 0)} ms`;
}

/** Megabytes per second, decimal (as speed tests report it). */
const mbps = formatThroughput;

/** Averaged timings for one provider, or null before it has been used. */
export function latencySummary(l: DebridLatency | undefined): string | null {
  if (!l || !Number(l.samples ?? 0)) return null;
  const out: string[] = [];
  if (l.resolveMs) out.push(t("API {time}", { time: ms(l.resolveMs) }));
  if (l.linkMs) out.push(t("link {time}", { time: ms(l.linkMs) }));
  if (l.ttfbMs) out.push(t("first byte {time}", { time: ms(l.ttfbMs) }));
  if (l.throughputBps) out.push(mbps(l.throughputBps));
  return out.length ? out.join(" · ") : null;
}

/** One line about the shared streaming engine, or null when the server reports none. */
export function engineSummary(e: DebridEngineStatus | undefined): string | null {
  if (!e) return null;
  const n = (v: number | undefined) => Number(v ?? 0);
  const hits = n(e.memoryHits) + n(e.diskHits);
  const out = [
    tn(n(e.openFiles), "{count} open file", "{count} open files"),
    tn(
      hits,
      "{count} cache hit ({memory} memory, {disk} disk) vs {fetched} fetched",
      "{count} cache hits ({memory} memory, {disk} disk) vs {fetched} fetched",
      {
        memory: formatNumber(n(e.memoryHits)),
        disk: formatNumber(n(e.diskHits)),
        fetched: formatNumber(n(e.blocksFetched)),
      },
    ) + (n(e.bytesFetched) ? ` (${formatBytes(n(e.bytesFetched))})` : ""),
  ];
  if (n(e.hedges))
    out.push(
      tn(n(e.hedges), "{count} hedged request, {won} won", "{count} hedged requests, {won} won", {
        won: formatNumber(n(e.hedgeWins)),
      }),
    );
  if (n(e.linkRefreshes))
    out.push(tn(n(e.linkRefreshes), "{count} link refreshed", "{count} links refreshed"));
  if (n(e.errors)) out.push(tn(n(e.errors), "{count} error", "{count} errors"));
  return out.join(" · ");
}

function StateBadge({ p, s }: { p: DebridProvider; s?: DebridProviderStatus }) {
  if (!p.enabled) return <Badge variant="secondary">{t("Disabled")}</Badge>;
  if (!s) return null;
  switch (s.state) {
    case "ok":
      return <Badge variant="success">{t("Ready")}</Badge>;
    case "backoff":
      return (
        <Badge variant="warning">
          {s.backoffUntil && !s.rateLimitedUntil
            ? t("Paused · retries {time}", { time: relativeTime(s.backoffUntil) })
            : t("Paused")}
        </Badge>
      );
    case "auth_failed":
      return <Badge variant="destructive">{t("Key rejected")}</Badge>;
    case "disabled":
      return <Badge variant="secondary">{t("Inactive")}</Badge>;
    default:
      return <Badge variant="secondary">{s.state ? String(s.state) : t("Unknown")}</Badge>;
  }
}

/**
 * Debrid accounts in priority order, each edited in a drawer, followed by the
 * section's torrent-handling settings edited in place.
 */
export function DebridSources({
  addKind,
  importVersion,
}: {
  importVersion?: number;
  /** Set when the add gallery picks a debrid service. */
  addKind?: { nonce: number; kind: DebridKind } | null;
} = {}) {
  const { boot, refreshDashboard } = useApp();
  const isDeclaredSource = (id: string) => boot.sourcesFile?.debrid?.includes(id) ?? false;
  const sourceLockNote = (id: string) =>
    boot.sourcesFile?.debridEnvironment?.includes(id)
      ? environmentLockNote("ETHER_DEBRID_PROVIDERS")
      : undefined;
  const config = useAsync(() => api.getConfig(), [importVersion]);
  // Live status refreshes on its own; a failed poll leaves the list usable.
  const status = useAsync(() => api.debridStatus().catch(() => null), [importVersion]);
  useInterval(() => void status.reload(), 5_000);
  const [now, setNow] = useState(Date.now);
  useInterval(
    () => setNow(Date.now()),
    status.data?.providers?.some((p) => p.rateLimitedUntil) ? 1000 : null,
  );
  const [editing, setEditing] = useState<{ index: number; draft: DebridProvider } | null>(null);
  const [errors, setErrors] = useState<Errors>({});
  const [error, setError] = useState<unknown>(null);
  const [saving, setSaving] = useState(false);
  const { tests, runTest, reset } = useTests();
  const seenAdd = useRef(0);
  const [params] = useSearchParams();
  const location = useLocation();
  const navigate = useNavigate();
  const providerParam = params.get("provider");

  const cfg = config.data;
  const kinds = debridKindsFrom(status.data?.kinds, boot.debridKinds);
  const newKind = addableKinds(kinds)[0]?.kind;
  const debrid = useMemo(() => (cfg ? debridOf(cfg) : null), [cfg]);
  const providers = useMemo(
    () => [...(debrid?.providers ?? [])].sort((a, b) => (a.priority ?? 0) - (b.priority ?? 0)),
    [debrid],
  );
  const live = status.data?.providers ?? [];
  const engine = engineSummary(status.data?.engine);
  const torrentIndexers = (cfg?.indexers ?? []).filter(
    (ix) => ix.protocol === "torrent" && ix.enabled,
  ).length;

  const reloadAll = useCallback(async () => {
    await config.reload();
    void status.reload();
    void refreshDashboard();
  }, [config, status, refreshDashboard]);

  async function commit(list: DebridProvider[], message: string) {
    if (!debrid) return;
    await api.putSection("debrid", {
      ...debrid,
      providers: list,
    });
    toast.success(message);
    await reloadAll();
  }

  const open = (index: number, draft: DebridProvider) => {
    setErrors({});
    setError(null);
    reset(draft.id);
    setEditing({
      index,
      draft: { ...draft, baseUrl: draft.baseUrl?.trim() ? draft.baseUrl : undefined },
    });
  };
  useEffect(() => {
    if (!addKind || !debrid || seenAdd.current === addKind.nonce) return;
    seenAdd.current = addKind.nonce;
    if (kindInfo(kinds, addKind.kind)?.allowed !== false) {
      open(providers.length, blankProvider((providers.at(-1)?.priority ?? -1) + 1, addKind.kind));
    }
    // Open once per gallery choice. `open` closes over the list at that moment.
  }, [addKind, debrid, kinds, providers.length]);
  useEffect(() => {
    if (providerParam === null || !debrid) return;
    const provider = debrid.providers?.[Number(providerParam)];
    const index = provider ? providers.indexOf(provider) : -1;
    if (provider && index >= 0 && editing?.index !== index) open(index, provider);
    const next = new URLSearchParams(location.search);
    next.delete("provider");
    void navigate(
      { pathname: location.pathname, search: next.toString(), hash: location.hash },
      { replace: true },
    );
  }, [providerParam, debrid, providers, editing?.index, location, navigate]);
  const close = () => {
    if (!saving) setEditing(null);
  };

  async function save() {
    if (!editing || fileLocked) return;
    if (isNew && !editing.draft.id) {
      setErrors({ id: t("Required") });
      return;
    }
    const { index, draft } = editing;
    const list =
      index < providers.length
        ? providers.map((p, j) => (j === index ? draft : p))
        : [...providers, draft];
    setSaving(true);
    setErrors({});
    setError(null);
    try {
      await commit(list, index < providers.length ? t("Provider saved") : t("Provider added"));
      if (savedProvider?.apiKey !== draft.apiKey) speedTest.forget();
      setEditing(null);
    } catch (e) {
      setError(e);
      setErrors(recordErrors(e, `debrid.providers[${index}].`));
    } finally {
      setSaving(false);
    }
  }

  async function remove() {
    if (!editing) return;
    const { index, draft } = editing;
    const ok = await confirmDialog({
      title: t("Remove provider?"),
      message: t(
        "{provider} will no longer be used for streaming. Its API key is deleted from Ether.",
        { provider: providerName(kinds, draft, index) },
      ),
      confirmLabel: t("Remove"),
      tone: "danger",
    });
    if (!ok) return;
    setSaving(true);
    setError(null);
    try {
      const remaining = providers.filter((_, j) => j !== index);
      const list = boot.sourcesFile?.debrid?.length
        ? remaining
        : orderProviders(remaining, isDeclaredSource);
      await commit(list, t("Provider removed"));
      setEditing(null);
    } catch (e) {
      setError(e);
    } finally {
      setSaving(false);
    }
  }

  async function reorder(list: typeof providers) {
    try {
      await commit(
        orderProviders(list, isDeclaredSource, sourceLockNote),
        t("Provider order saved"),
      );
    } catch (e) {
      toastError(t("Couldn't reorder providers"), e);
    }
  }

  const savedProvider = editing ? providers.find((p) => p.id === editing.draft.id) : undefined;
  const speedTest = useProviderSpeed(
    "debrid",
    savedProvider?.id,
    JSON.stringify([
      savedProvider?.id,
      savedProvider?.kind,
      savedProvider?.baseUrl,
      savedProvider?.enabled,
      debrid?.maxConnections,
      debrid?.chunkBytes,
    ]),
  );

  if (config.error) return <ErrorPanel error={config.error} onRetry={() => void config.reload()} />;
  if (!cfg || !debrid) return <LoadingRows rows={3} />;

  const draft = editing?.draft;
  const fileLocked = Boolean(
    editing && editing.index < providers.length && isDeclaredSource(editing.draft.id),
  );
  const defaultAddress = draft && boot.debridDefaultUrls?.[draft.kind];
  const playbackNote = draft && debridPlaybackNote(kindInfo(kinds, draft.kind));
  const usesDefaultAddress = defaultAddress && (defaultAddress.locked || !draft?.baseUrl?.trim());
  const blocked = draft && kindInfo(kinds, draft.kind)?.allowed === false;
  const selectedStatus = live.find((p) => p.id === draft?.id);
  const set = (patch: Partial<DebridProvider>) =>
    setEditing((e) => (e ? { ...e, draft: { ...e.draft, ...patch } } : e));
  const isNew = editing ? editing.index >= providers.length : false;
  const name = draft && editing ? providerName(kinds, draft, editing.index) : "";
  const needsTorrentSource = hasUsableDebrid(cfg) && torrentIndexers === 0;

  return (
    <>
      {needsTorrentSource ? (
        <div role="status">
          <Alert variant="warning">
            <AlertDescription>
              {tx("Debrid is connected but no torrent source is set up yet. {action}", {
                action: (
                  <Link to="/sources/indexers" className="font-medium underline underline-offset-2">
                    {t("Add one")}
                  </Link>
                ),
              })}
            </AlertDescription>
          </Alert>
        </div>
      ) : null}

      <Section
        id="sources-debrid"
        title={t("Debrid providers")}

        actions={
          newKind && (
            <Button
              size="sm"
              onClick={() =>
                open(
                  providers.length,
                  blankProvider((providers.at(-1)?.priority ?? -1) + 1, newKind),
                )
              }
            >
              <Plus size={14} /> {t("Add a debrid service")}
            </Button>
          )
        }
        bodyClassName="space-y-3 p-4"
      >
        {providers.length === 0 ? (
          <EmptyState icon={<Cloud />} title={t("No debrid services yet")} />
        ) : (
          <SortableList
            items={providers}
            getId={(p) => p.id}
            className="space-y-3"
            onReorder={(next) => void reorder(next)}
            canDrag={(p) => !isDeclaredSource(p.id)}
            renderItem={(p, handle, i) => {
              const s = live.find((x) => x.id === p.id);
              const label = providerName(kinds, p, i);
              const latency = latencySummary(s?.latency);
              const retrySeconds = s?.rateLimitedUntil
                ? Math.ceil((Date.parse(s.rateLimitedUntil) - Math.max(now, Date.now())) / 1000)
                : 0;
              const details: ReactNode = (
                <>
                  {[role(i), ...(s ? activity(s) : [])].join(" · ")}
                  {apiActivity(s?.api)}
                  {latency ? <span className="block tabular-nums">{latency}</span> : null}
                  {s?.mediaRefusedUntil ? (
                    <span className="block text-danger">
                      {t(
                        "{provider} is refusing connections from this server; Ether will retry at {time}",
                        {
                          provider: label,
                          time: formatDateTime(s.mediaRefusedUntil),
                        },
                      )}
                    </span>
                  ) : null}
                  {retrySeconds > 0 ? (
                    <span className="block text-danger">
                      {t("{provider} asked Ether to slow down; retrying in {seconds}s", {
                        provider: debridKindLabel(kinds, p.kind),
                        seconds: formatNumber(retrySeconds),
                      })}
                    </span>
                  ) : s?.lastError ? (
                    <span className="block break-words text-danger sm:truncate" title={s.lastError}>
                      {s.lastError}
                    </span>
                  ) : null}
                  {p.kind === "realdebrid" && (s?.blocked ?? 0) > 0 ? (
                    <span className="block">
                      {t("Real-Debrid refused to serve the blocked files.")}
                    </span>
                  ) : null}
                </>
              );
              return (
                <SourceCard
                  name={label}
                  position={i + 1}
                  description={details}
                  problem={retrySeconds > 0 ? null : debridFix(p.enabled, s?.state)}
                  meta={
                    <>
                      {isDeclaredSource(p.id) ? (
                        <Badge variant="outline">
                          {sourceLockNote(p.id) ?? t("From the sources file")}
                        </Badge>
                      ) : null}
                      <Badge variant="outline">{debridKindLabel(kinds, p.kind)}</Badge>
                      {kindInfo(kinds, p.kind)?.allowed === false ? (
                        <Badge variant="secondary">{t("Disabled by operator policy")}</Badge>
                      ) : (
                        <StateBadge p={p} s={s} />
                      )}
                    </>
                  }
                  order={
                    <OrderButtons
                      label={label}
                      i={i}
                      n={providers.length}
                      onMove={(d) => void reorder(swap(providers, i, i + d))}
                      disabled={isDeclaredSource(p.id)}
                    />
                  }
                  handle={isDeclaredSource(p.id) ? undefined : handle}
                  fileLocked={isDeclaredSource(p.id)}
                  editLabel={
                    isDeclaredSource(p.id)
                      ? t("View {name}", { name: label })
                      : t("Edit {name}", { name: label })
                  }
                  onEdit={() => open(i, p)}
                  logo={debridMark(p.kind) ?? undefined}
                />
              );
            }}
          />
        )}
        {engine ? (
          <p
            aria-label={t("Streaming engine")}
            className="border-t border-border px-4 py-3 text-xs text-fg-muted tabular-nums sm:px-5"
          >
            <span className="font-medium text-fg">{t("Streaming engine")}</span> · {engine}
          </p>
        ) : null}
      </Section>

      <PluginSourceCards classes={["debrid"]} sectionTitle={t("Debrid plugins")} />

      <DebridSettings debrid={debrid} onSaved={reloadAll} />

      <RecordDrawer
        fileLocked={fileLocked}
        lockNote={editing ? sourceLockNote(editing.draft.id) : undefined}
        afterFields={
          draft &&
          !isNew && (
            <SourceConnection
              address={
                defaultAddress?.locked
                  ? defaultAddress.url
                  : savedProvider?.baseUrl ||
                    defaultAddress?.url ||
                    kindInfo(kinds, savedProvider?.kind ?? "")?.defaultBaseUrl
              }
              route="debrid"
            />
          )
        }
        summary={
          draft && !isNew ? (
            <div className="space-y-5">
              <SourceEditorHeader
                icon={<Cloud size={22} />}
                title={name}
                description={
                  !draft.enabled || selectedStatus ? (
                    <>
                      {debridKindLabel(kinds, draft.kind)} ·{" "}
                      <StateBadge p={draft} s={selectedStatus} />
                    </>
                  ) : (
                    debridKindLabel(kinds, draft.kind)
                  )
                }
              />
              <SourceEditorMetrics
                items={[
                  {
                    key: "requests",
                    label: t("Requests"),
                    value: selectedStatus ? formatNumber(selectedStatus.requests ?? 0) : "—",
                  },
                  {
                    key: "cached",
                    label: t("Cached"),
                    value: selectedStatus ? formatNumber(selectedStatus.cached ?? 0) : "—",
                  },
                  {
                    key: "latency",
                    label: t("Response time"),
                    value: selectedStatus?.latency?.samples
                      ? ms(selectedStatus.latency.resolveMs ?? 0)
                      : "—",
                  },
                  {
                    key: "speed",
                    label: t("Throughput"),
                    value: selectedStatus?.latency?.throughputBps
                      ? formatThroughput(selectedStatus.latency.throughputBps)
                      : "—",
                    ...providerSpeedMetric(speedTest.measurement),
                  },
                ]}
              />
              {(speedTest.running || speedTest.result) && (
                <ProviderSpeedReport
                  kind="debrid"
                  result={speedTest.result}
                  running={speedTest.running}
                />
              )}
            </div>
          ) : null
        }
        enabled={draft?.enabled}
        onEnabledChange={(enabled) => set({ enabled })}
        open={editing !== null}
        onClose={close}
        title={isNew ? t("New debrid provider") : name}
        description={editing && !isNew ? role(editing.index) : t("Debrid account")}
        onSave={() => void save()}
        saving={saving}
        saveLabel={t("Save")}
        saveDisabled={blocked}
        onRemove={isNew ? undefined : () => void remove()}
        removeLabel={t("Remove")}
        error={error}
        tools={
          draft ? (
            <>
              <TestButton
                state={tests[draft.id] ?? { status: "idle" }}
                onTest={() => runTest(draft.id, () => api.testDebrid(draft))}
                disabled={!draft.apiKey || speedTest.running || blocked}
              />
              {savedProvider && (
                <ProviderSpeedButton
                  running={speedTest.running}
                  disabled={
                    !savedProvider.enabled ||
                    tests[draft.id]?.status === "running" ||
                    kindInfo(kinds, savedProvider.kind)?.allowed === false
                  }
                  run={speedTest.run}
                />
              )}
            </>
          ) : null
        }
      >
        {draft ? (
          <SettingsSection title={t("Account")}>
            <TextRow
              setting="debrid-source-id"
              label={t("Source ID")}
              value={draft.id}
              readOnly={!isNew}
              onChange={(id) => set({ id })}
              error={errors.id}
            />
            <NumRow
              setting="debrid-priority"
              label={t("Priority")}
              value={draft.priority}
              onChange={(priority) => set({ priority })}
              help={t("Lower numbers are tried first.")}
            />
            <NumRow
              setting="debrid-capacity"
              label={t("Account capacity")}
              unit="Mbps"
              min={0}
              value={draft.throughputMbps ?? 0}
              onChange={(throughputMbps) => set({ throughputMbps })}
              help={t("0 measures account capacity automatically.")}
            />
            <TextRow
              setting="debrid-name"
              label={t("Name")}
              value={draft.name}
              placeholder={debridKindLabel(kinds, draft.kind)}
              error={errors.name}
              onChange={(v) => set({ name: v })}
            />
            <SettingsRow
              setting="debrid-kind"
              title={t("Service")}
              description={
                errors.kind ? (
                  <span className="block text-xs text-danger" role="alert">
                    {errors.kind}
                  </span>
                ) : undefined
              }
              control={
                <div className="w-full sm:w-48">
                  <SearchSelect
                    value={draft.kind}
                    onChange={(v) => set({ kind: v as DebridKind, baseUrl: undefined })}
                    options={kindOptions(kinds, isNew ? "" : draft.kind)}
                    ariaLabel={t("Service")}
                    searchable={false}
                    placeholder={t("Select…")}
                    selectLabel={t("Select")}
                    closeLabel={t("Close")}
                  />
                </div>
              }
            />
            {kindInfo(kinds, draft.kind)?.needsBaseUrl || draft.baseUrl || errors.baseUrl ? (
              <TextRow
                setting="debrid-baseUrl"
                label={t("Service address")}
                value={
                  (defaultAddress?.locked
                    ? defaultAddress.url
                    : (draft.baseUrl ?? defaultAddress?.url)) ?? ""
                }
                readOnly={defaultAddress?.locked}
                placeholder="https://debridge.example.com"
                help={
                  usesDefaultAddress ? (
                    <span className="flex flex-wrap gap-1">
                      <Badge variant="secondary">{t("Built in")}</Badge>
                      {defaultAddress.locked && <Badge variant="secondary">{t("Locked")}</Badge>}
                    </span>
                  ) : (
                    t("The address of your {service} service.", {
                      service: debridKindLabel(kinds, draft.kind),
                    })
                  )
                }
                error={errors.baseUrl}
                onChange={(v) => set({ baseUrl: v })}
              />
            ) : null}
            <SettingsRow
              setting="debrid-apiKey"
              stacked
              title={t("API key")}
              description={
                <>
                  {t("From your debrid account's settings.")}{" "}
                  {kindInfo(kinds, draft.kind)?.tokenUrl ? (
                    <a
                      className="text-primary underline"
                      href={kindInfo(kinds, draft.kind)?.tokenUrl}
                      target="_blank"
                      rel="noreferrer"
                    >
                      {t("Find your {service} API token", {
                        service: debridKindLabel(kinds, draft.kind),
                      })}
                    </a>
                  ) : null}
                  {playbackNote ? <span className="block">{playbackNote}</span> : null}
                  {errors.apiKey ? (
                    <span className="block text-xs text-danger" role="alert">
                      {errors.apiKey}
                    </span>
                  ) : null}
                </>
              }
            >
              <SecretInput
                ariaLabel={t("API key")}
                value={draft.apiKey}
                disabled={fileLocked}
                invalid={Boolean(errors.apiKey)}
                onChange={(v) => set({ apiKey: v })}
              />
            </SettingsRow>
          </SettingsSection>
        ) : null}
      </RecordDrawer>
    </>
  );
}

type Obj = Record<string, unknown>;

/** cachedOnly, removeUncached and the advanced streaming knobs, edited in place. */
function DebridSettings({
  debrid,
  onSaved,
}: {
  debrid: DebridConfig;
  onSaved: () => Promise<void>;
}) {
  const saved = useMemo<Obj>(() => {
    const { providers: _providers, ...rest } = debrid;
    return {
      chunkBytes: 0,
      readAheadChunks: 0,
      maxConnections: 0,
      realDebridAddSpacingSeconds: 0,
      ...rest,
      realDebridSkipAddNames: rest.realDebridSkipAddNames ?? [],
    };
  }, [debrid]);
  const { draft, setDraft, dirty, reset } = useDraft<Obj>(saved);
  const debridSchema = useSettingsSchema("debrid");
  const [errors, setErrors] = useState<Record<string, string>>({});
  const [error, setError] = useState<unknown>(null);
  const [saving, setSaving] = useState(false);

  async function save() {
    if (!draft) return;
    setSaving(true);
    setError(null);
    setErrors({});
    try {
      // Providers come from the last saved config so unsaved settings never
      // resurrect a removed provider (their keys stay redacted and are kept).
      await api.putSection("debrid", { ...debrid, ...draft });
      toast.success(t("Settings saved"), { description: t("Debrid") });
      await onSaved();
    } catch (e) {
      setError(e);
      if (e instanceof ApiError && e.fields)
        setErrors(Object.fromEntries(e.fields.map((f) => [f.field, f.message])));
    } finally {
      setSaving(false);
    }
  }

  if (!draft || !debridSchema.groups) return null;
  const DEBRID = debridSchema.groups;
  // Connection knobs stay under More options whether the schema lists them as
  // ordinary fields or on FieldGroup.more. omit is not used here: the draft
  // still saves every key.
  const power = new Set([
    "chunkBytes",
    "readAheadChunks",
    "maxConnections",
    "realDebridAddSpacingSeconds",
    "realDebridSkipAddNames",
  ]);
  const collapsed = new Map<string, FieldDef>();
  for (const group of DEBRID) {
    for (const item of [...group.fields, ...(group.more ?? [])]) {
      if (power.has(item.key) || group.more?.some((extra) => extra.key === item.key)) {
        collapsed.set(item.key, item);
      }
    }
  }
  return (
    <>
      {DEBRID.map((g) => {
        const fields = g.fields.filter((f) => !collapsed.has(f.key));
        if (!fields.length) return null;
        return (
          <SettingsSection key={g.title} title={g.title} description={g.description}>
            {fields.map((f) => (
              <SchemaField
                key={f.key}
                def={f}
                value={draft[f.key]}
                path={`debrid.${f.key}`}
                error={errors[`debrid.${f.key}`]}
                onChange={(v) => setDraft({ ...draft, [f.key]: v })}
              />
            ))}
          </SettingsSection>
        );
      })}
      {collapsed.size ? (
        <MoreOptions setting="debrid" label={t("More options")}>
          <p className="px-4 pt-1 text-sm text-fg-muted">
            {t(
              "Leave these at 0. Ether already chooses a fast first byte and how far to read ahead. Change them only when a player stutters.",
            )}
          </p>
          <div>
            {[...collapsed.values()].map((def) => (
              <SchemaField
                key={def.key}
                def={def}
                value={draft[def.key]}
                path={`debrid.${def.key}`}
                error={errors[`debrid.${def.key}`]}
                onChange={(v) => setDraft({ ...draft, [def.key]: v })}
              />
            ))}
          </div>
        </MoreOptions>
      ) : null}
      <SaveBar
        dirty={dirty}
        saving={saving}
        error={error}
        onSave={save}
        onDiscard={() => {
          reset();
          setErrors({});
          setError(null);
        }}
      />
    </>
  );
}
