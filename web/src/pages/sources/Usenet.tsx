import { SourceConnection } from "../../components/ProxyRules";
import {
  providerSpeedMetric,
  ProviderSpeedButton,
  ProviderSpeedReport,
  useProviderSpeed,
} from "./provider-speed";
import { SourceEditorHeader, SourceEditorMetrics } from "../../components/SourceEditorSummary";
import { t, tn } from "../../i18n";
import {
  Badge,
  Button,
  EmptyState,
  Popover,
  Select,
  SettingsSection,
  Checkbox,
  Switch,
  confirmDialog,
  toast,
} from "@braedonsaunders/appkit-ui";
import { Ellipsis, Network, Plus } from "lucide-react";
import { useEffect, useRef, useState } from "react";
import { useApp } from "../../app-context";
import { MoreOptions } from "../../components/ConfigSection";
import { ErrorPanel, LoadingRows } from "../../components/feedback";
import { SecretInput, TestButton } from "../../components/fields";
import { Section } from "../../components/layout";
import { SortableList, type DropPosition } from "../../components/Sortable";
import { SettingsRow } from "../../components/SettingsRow";
import { api, newId } from "../../lib/api";
import { formatBytes, formatThroughput, isPlainObject } from "../../lib/format";
import { useAsync } from "../../lib/hooks";
import type { EtherConfig, UsenetProvider } from "../../lib/types";
import { environmentLockNote } from "../settings/SchemaForm";
import { groupTiers, nextPriority, reprioritize, sortTiers } from "./usenet-tiers";
import { PluginSourceCards, SourceCard, usenetFix } from "./cards";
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

function PoolOptions({
  name,
  disabled,
  onSeparate,
}: {
  name: string;
  disabled: boolean;
  onSeparate: () => void;
}) {
  const [open, setOpen] = useState(false);
  return (
    <Popover
      open={open}
      onOpenChange={setOpen}
      align="end"
      trigger={
        <Button
          variant="ghost"
          size="icon"
          className="size-8"
          aria-label={t("More options: {title}", { title: name })}
          aria-expanded={open}
          onClick={() => setOpen(!open)}
        >
          <Ellipsis size={16} />
        </Button>
      }
    >
      <div className="grid p-1">
        <Button
          variant="ghost"
          size="sm"
          disabled={disabled}
          onClick={() => {
            setOpen(false);
            onSeparate();
          }}
        >
          {t("Use separately")}
        </Button>
      </div>
    </Popover>
  );
}

function blankProvider(priority: number): UsenetProvider {
  return {
    id: newId("prov"),
    name: "",
    host: "",
    port: 563,
    tls: true,
    username: "",
    password: "",
    connections: 20,
    priority,
    backfill: false,
    metered: false,
    enabled: true,
  };
}

function providerName(p: UsenetProvider, i: number) {
  return p.name || p.host || t("Provider {number}", { number: i + 1 });
}

/**
 * Connection use for a provider row. In a cluster the account's connections
 * are divided among the nodes (nodeShare), so busy counts are out of this
 * node's share. When the server refused connections, Ether learned a lower
 * limit and runs at maxConnections until it widens back.
 */
export function connectionText(stat: Record<string, unknown> | undefined, configured: number) {
  if (!stat) return [tn(configured, "{count} connection", "{count} connections")];
  const total = Number(stat.configuredConnections ?? configured);
  const share = Number(stat.nodeShare ?? 0);
  const active = Number(stat.activeConnections ?? 0);
  const learned = stat.limitLearned
    ? [
        tn(
          share > 0 ? share : total,
          "using {using} of {count} connection (server limit learned)",
          "using {using} of {count} connections (server limit learned)",
          { using: Number(stat.maxConnections ?? 0) },
        ),
      ]
    : [];
  if (share > 0)
    return [
      tn(share, "{active} of {count} connection busy", "{active} of {count} connections busy", {
        active,
      }),
      tn(
        total,
        "this node: {share} of {count} connection",
        "this node: {share} of {count} connections",
        {
          share,
        },
      ),
      ...learned,
    ];
  return [
    tn(total, "{active} of {count} connection busy", "{active} of {count} connections busy", {
      active,
    }),
    ...learned,
  ];
}

const DEFAULT_REPAIR: NonNullable<EtherConfig["usenet"]["repair"]> = {
  enabled: false,
  summaryRows: 4,
  adaptiveSummaries: true,
  maxDownloadBytes: 512 * 1024 * 1024,
  liveWait: "2s",
  aheadWait: "1m30s",
};

/** Node-local streaming parallelism (usenet.readAheadParallel and friends). */
type StreamSpeed = {
  readAheadParallel: number;
  readParallel: number;
  prefetchParallel: number;
  prefetchSharePercent: number;
};
type SpeedProfile = "standard" | "fast" | "custom";

/** The built-in defaults: what a 0 (or absent) setting means. */
const STANDARD_SPEED: StreamSpeed = {
  readAheadParallel: 8,
  readParallel: 16,
  prefetchParallel: 4,
  prefetchSharePercent: 25,
};
/** Gigabit lines with 100+ connections across the accounts. */
const FAST_SPEED: StreamSpeed = {
  readAheadParallel: 32,
  readParallel: 32,
  prefetchParallel: 16,
  prefetchSharePercent: 50,
};
const SPEED_LIMITS: Record<keyof StreamSpeed, [number, number]> = {
  readAheadParallel: [1, 64],
  readParallel: [1, 64],
  prefetchParallel: [1, 32],
  prefetchSharePercent: [5, 90],
};
const SPEED_KEYS = Object.keys(STANDARD_SPEED) as (keyof StreamSpeed)[];

function streamSpeed(u: EtherConfig["usenet"]): StreamSpeed {
  const out = { ...STANDARD_SPEED };
  for (const k of SPEED_KEYS) {
    const v = u[k];
    // As stored, even outside the limits (a hand-edited config.json), so the
    // owner sees the value validation reports; saving the drawer clamps it.
    if (typeof v === "number" && v > 0) out[k] = v;
  }
  return out;
}

function speedProfile(s: StreamSpeed): SpeedProfile {
  const same = (o: StreamSpeed) => SPEED_KEYS.every((k) => s[k] === o[k]);
  return same(STANDARD_SPEED) ? "standard" : same(FAST_SPEED) ? "fast" : "custom";
}

function speedProfileDescription(p: SpeedProfile, s: StreamSpeed) {
  return p === "standard"
    ? t("Suits most homes: up to about 300 Mbit/s and 20–50 connections.")
    : p === "fast"
      ? t("For a gigabit line with 100 or more connections that no other downloader uses.")
      : t(
          "{readAhead} ahead · {read} per read · {prefetch} for the buffer · {share}% of connections for background downloads",
          {
            readAhead: s.readAheadParallel,
            read: s.readParallel,
            prefetch: s.prefetchParallel,
            share: s.prefetchSharePercent,
          },
        );
}

function speedProfileLabel(p: SpeedProfile) {
  return p === "standard"
    ? t("Standard (recommended)")
    : p === "fast"
      ? t("Fast connection")
      : t("Custom");
}

/**
 * Saved form: 0 (or an emptied field) keeps the default, other values are
 * kept within their limits (fields are not clamped while typing), and a value
 * equal to the default is stored as 0 so it follows the default.
 */
function speedPatch(s: StreamSpeed): StreamSpeed {
  const out = { ...s };
  for (const k of SPEED_KEYS) {
    const [lo, hi] = SPEED_LIMITS[k];
    const v = out[k];
    out[k] = Number.isFinite(v) && v > 0 ? Math.min(hi, Math.max(lo, v)) : 0;
    if (out[k] === STANDARD_SPEED[k]) out[k] = 0;
  }
  return out;
}

/** Usenet providers in priority order; each provider is edited in a drawer. */
export function UsenetProviders({
  addNonce,
  importVersion,
}: {
  importVersion?: number;
  /** Changes when the add gallery asks for a new provider. */
  addNonce?: number | null;
} = {}) {
  const { boot, dashboard, refreshDashboard } = useApp();
  const isDeclaredSource = (id: string) => boot.sourcesFile?.usenet?.includes(id) ?? false;
  const sourceLockNote = (id: string) =>
    boot.sourcesFile?.usenetEnvironment?.includes(id)
      ? environmentLockNote("ETHER_USENET_PROVIDERS")
      : undefined;
  const config = useAsync(() => api.getSection<EtherConfig["usenet"]>("usenet"), [importVersion]);
  const seenAdd = useRef(0);
  const savingOrder = useRef(false);
  const [repairDraft, setRepairDraft] = useState<NonNullable<
    EtherConfig["usenet"]["repair"]
  > | null>(null);
  const [speedDraft, setSpeedDraft] = useState<StreamSpeed | null>(null);
  const [editing, setEditing] = useState<{ index: number; draft: UsenetProvider } | null>(null);
  const [errors, setErrors] = useState<Errors>({});
  const [error, setError] = useState<unknown>(null);
  const [saving, setSaving] = useState(false);
  const [savingLoad, setSavingLoad] = useState(false);
  const [savingPrefix, setSavingPrefix] = useState(false);
  const [savingStaged, setSavingStaged] = useState(false);
  const stagedLock = boot.environmentLocks?.["usenet.stagedHealth"];
  const prefixLock = boot.environmentLocks?.["usenet.serveArticlePrefix"];
  const { tests, runTest, reset } = useTests();

  const cfg = config.data?.value;
  // Saved order is kept; display and requests go by (backfill, priority).
  const providers = sortTiers(cfg?.providers ?? []);
  const status = dashboard?.sections?.providers;
  const live = Array.isArray(status) ? status.filter(isPlainObject) : [];
  // Reuse dashboard samples while this drawer is open; no extra polling or requests.
  const speedSample = useRef<{ id: string; bytes: number; at: number } | null>(null);
  const [speed, setSpeed] = useState<number | null>(null);
  useEffect(() => {
    const id = editing?.draft.id;
    if (!id) {
      speedSample.current = null;
      setSpeed(null);
      return;
    }
    const stat = Array.isArray(status)
      ? status.filter(isPlainObject).find((p) => p.id === id)
      : undefined;
    const bytes = typeof stat?.bytes === "number" ? stat.bytes : null;
    const previous = speedSample.current;
    const at = Date.now();
    if (bytes === null) {
      speedSample.current = null;
      setSpeed(null);
      return;
    }
    if (previous?.id === id && bytes >= previous.bytes && at > previous.at) {
      setSpeed((bytes - previous.bytes) / ((at - previous.at) / 1000));
    } else {
      setSpeed(null);
    }
    speedSample.current = { id, bytes, at };
  }, [status, editing?.draft.id]);

  async function commit(list: UsenetProvider[], message: string) {
    if (!cfg) return;
    await api.putSection("usenet", {
      providers: list,
    });
    toast.success(message);
    await config.reload();
    void refreshDashboard();
  }

  async function setLoadMode(loadMode: "inOrder" | "balanced") {
    if (!cfg || savingLoad) return;
    setSavingLoad(true);
    try {
      await api.putSection("usenet", { loadMode });
      toast.success(t("Server load saved"));
      await config.reload();
      void refreshDashboard();
    } catch (e) {
      toastError(t("Couldn't save server load"), e);
    } finally {
      setSavingLoad(false);
    }
  }

  async function setArticlePrefix(serveArticlePrefix: boolean) {
    if (!cfg || savingPrefix || prefixLock) return;
    setSavingPrefix(true);
    try {
      await api.putSection("usenet", { serveArticlePrefix });
      toast.success(t("Setting saved"));
      await config.reload();
    } catch (e) {
      toastError(t("Couldn't save"), e);
    } finally {
      setSavingPrefix(false);
    }
  }

  async function setStagedHealth(stagedHealth: boolean) {
    if (!cfg || savingStaged || stagedLock) return;
    setSavingStaged(true);
    try {
      await api.putSection("usenet", { stagedHealth });
      toast.success(t("Setting saved"));
      await config.reload();
    } catch (e) {
      toastError(t("Couldn't save"), e);
    } finally {
      setSavingStaged(false);
    }
  }

  async function saveRepair() {
    if (!cfg || !repairDraft) return;
    setSaving(true);
    setError(null);
    try {
      await api.putSection("usenet", { repair: repairDraft });
      toast.success(t("Repair settings saved"));
      setRepairDraft(null);
      await config.reload();
    } catch (e) {
      setError(e);
    } finally {
      setSaving(false);
    }
  }
  async function saveSpeed() {
    if (!cfg || !speedDraft) return;
    setSaving(true);
    setError(null);
    try {
      await api.putSection("usenet", speedPatch(speedDraft));
      toast.success(t("Speed settings saved"));
      setSpeedDraft(null);
      await config.reload();
    } catch (e) {
      setError(e);
    } finally {
      setSaving(false);
    }
  }
  const open = (index: number, draft: UsenetProvider) => {
    if (savingOrder.current) return;
    setErrors({});
    setError(null);
    reset(draft.id);
    setEditing({ index, draft: structuredClone(draft) });
  };
  useEffect(() => {
    if (!addNonce || !cfg || seenAdd.current === addNonce) return;
    seenAdd.current = addNonce;
    open(providers.length, blankProvider(nextPriority(providers)));
  }, [addNonce, cfg, providers.length]);
  const close = () => {
    if (!saving) setEditing(null);
  };

  async function save() {
    if (!editing || fileLocked) return;
    if (isNew && !editing.draft.id) {
      setErrors({ id: t("Required") });
      return;
    }
    const { index, draft: edited } = editing;
    const saved = providers.find((p) => p.id === edited.id);
    const draft =
      (saved?.backfill ?? false) !== edited.backfill
        ? { ...edited, priority: nextPriority(providers, edited.backfill) }
        : edited;
    const list =
      index < providers.length
        ? providers.map((p, j) => (j === index ? draft : p))
        : [...providers, draft];
    setSaving(true);
    setErrors({});
    setError(null);
    try {
      await commit(list, index < providers.length ? t("Provider saved") : t("Provider added"));
      if (saved?.password !== draft.password) speedTest.forget();
      setEditing(null);
    } catch (e) {
      setError(e);
      setErrors(recordErrors(e, `usenet.providers[${index}].`));
    } finally {
      setSaving(false);
    }
  }

  async function remove() {
    if (!editing) return;
    const { index, draft } = editing;
    const ok = await confirmDialog({
      title: t("Remove provider?"),
      message: t("{provider} will no longer be used for streaming.", {
        provider: providerName(draft, index),
      }),
      confirmLabel: t("Remove"),
      tone: "danger",
    });
    if (!ok) return;
    setSaving(true);
    setError(null);
    try {
      const remaining = providers.filter((_, j) => j !== index);
      await commit(remaining, t("Provider removed"));
      setEditing(null);
    } catch (e) {
      setError(e);
    } finally {
      setSaving(false);
    }
  }

  async function saveOrder(next: typeof providers | undefined) {
    if (savingOrder.current || saving) return;
    if (!next) {
      toast.error(t("Couldn't reorder providers"));
      return;
    }
    if (next.every((p, i) => p.id === providers[i]?.id && p.priority === providers[i]?.priority))
      return;
    savingOrder.current = true;
    try {
      await commit(next, t("Provider order saved"));
    } catch (e) {
      toastError(t("Couldn't reorder providers"), e);
    } finally {
      savingOrder.current = false;
    }
  }

  function drop(p: UsenetProvider, target: UsenetProvider, position: DropPosition) {
    void saveOrder(reprioritize(providers, p, target, position, isDeclaredSource));
  }

  function separate(p: UsenetProvider, pool: UsenetProvider[]) {
    const peer = pool.find((member) => member.id !== p.id)!;
    const after = reprioritize(providers, p, peer, "after", isDeclaredSource);
    void saveOrder(after ?? reprioritize(providers, p, peer, "before", isDeclaredSource));
  }

  function move(from: number, to: number) {
    const p = providers[from]!;
    const target = providers[to]!;
    if (p.backfill === target.backfill && p.priority === target.priority) {
      // Up/down buttons and keyboard dragging can still order rows within a pool.
      if (!isDeclaredSource(p.id)) void saveOrder(swap(providers, from, to));
      return;
    }
    drop(p, target, from < to ? "after" : "before");
  }

  const savedProvider = editing ? providers.find((p) => p.id === editing.draft.id) : undefined;
  const speedTest = useProviderSpeed(
    "usenet",
    savedProvider?.id,
    JSON.stringify([
      savedProvider?.id,
      savedProvider?.host,
      savedProvider?.port,
      savedProvider?.tls,
      savedProvider?.username,
      savedProvider?.connections,
      savedProvider?.enabled,
      savedProvider?.backfill,
      savedProvider?.backbone,
      savedProvider?.minIdle,
    ]),
  );

  if (config.error) return <ErrorPanel error={config.error} onRetry={() => void config.reload()} />;
  if (!cfg) return <LoadingRows rows={3} />;

  const balanced = cfg.loadMode === "balanced";
  const groups = groupTiers(providers);
  const poolByProvider = new Map(
    groups.filter((g) => g.length > 1).flatMap((g) => g.map((p) => [p.id, g] as const)),
  );
  const streamSettings = streamSpeed(cfg);
  // Not clamped per keystroke (typing 15 passes through 1); speedPatch
  // clamps on save.
  const setSpeedField = (k: keyof StreamSpeed, n: number) =>
    setSpeedDraft((d) => (d ? { ...d, [k]: n } : d));
  const primaries = providers.filter((p) => p.enabled && !p.backfill).length;
  const draft = editing?.draft;
  const fileLocked = Boolean(
    editing && editing.index < providers.length && isDeclaredSource(editing.draft.id),
  );
  const selectedStatus = live.find((p) => p.id === draft?.id);
  const set = (patch: Partial<UsenetProvider>) =>
    setEditing((e) => (e ? { ...e, draft: { ...e.draft, ...patch } } : e));
  const isNew = editing ? editing.index >= providers.length : false;
  const name = draft && editing ? providerName(draft, editing.index) : "";

  return (
    <>
      <Section
        id="sources-usenet"
        title={t("Usenet providers")}
        actions={
          <Button
            size="sm"
            onClick={() => open(providers.length, blankProvider(nextPriority(providers)))}
          >
            <Plus size={14} /> {t("Add a Usenet provider")}
          </Button>
        }
        bodyClassName="space-y-3 p-4"
      >
        {providers.length === 0 ? (
          <EmptyState icon={<Network />} title={t("No Usenet providers yet")} />
        ) : (
          <SortableList
            items={providers}
            getId={(p) => p.id}
            className="space-y-3"
            onReorder={(_, { from, to }) => move(from, to)}
            onDropAt={drop}
            canDropAt={(p, target) => p.backfill === target.backfill}
            renderRows={(rows) => {
              let start = 0;
              return groups.map((group) => {
                const members = rows.slice(start, start + group.length);
                start += group.length;
                if (group.length === 1) return members[0];
                return (
                  <div
                    key={group[0]!.id}
                    role="group"
                    aria-label={t("Used together")}
                    className="rounded-xl border border-border bg-surface"
                  >
                    <div className="border-b border-border px-4 py-2 text-sm font-medium text-fg-muted">
                      {t("Used together")}
                    </div>
                    <div className="divide-y divide-border">{members}</div>
                  </div>
                );
              });
            }}
            canDrag={(p) => !isDeclaredSource(p.id)}
            renderItem={(p, handle, i) => {
              const stat = live.find((s) => s.id === p.id);
              const label = providerName(p, i);
              const pool = poolByProvider.get(p.id);
              return (
                <SourceCard
                  name={label}
                  grouped={Boolean(pool)}
                  actions={
                    pool ? (
                      <PoolOptions
                        name={label}
                        disabled={isDeclaredSource(p.id)}
                        onSeparate={() => separate(p, pool)}
                      />
                    ) : undefined
                  }
                  description={[
                    p.backfill ? t("Backfill") : balanced ? t("Shares load") : "",
                    p.host ? `${p.host}:${p.port}` : t("No host"),
                    ...connectionText(stat, p.connections),
                    stat?.bytes ? t("{size} fetched", { size: formatBytes(stat.bytes) }) : "",
                  ]
                    .filter(Boolean)
                    .join(" · ")}
                  problem={usenetFix(p.enabled, stat?.state, stat?.lastError)}
                  meta={
                    <>
                      {isDeclaredSource(p.id) ? (
                        <Badge variant="outline">
                          {sourceLockNote(p.id) ?? t("From the sources file")}
                        </Badge>
                      ) : null}
                      {!p.enabled ? <Badge variant="secondary">{t("Disabled")}</Badge> : null}
                      {stat ? (
                        <Badge
                          variant={stat.state === "ok" ? "success" : "warning"}
                          className="shrink-0 whitespace-nowrap"
                        >
                          {stat.state === "ok"
                            ? t("Connected")
                            : stat.state != null
                              ? t("Needs attention")
                              : t("Unknown")}
                        </Badge>
                      ) : null}
                    </>
                  }
                  order={
                    <OrderButtons
                      label={label}
                      i={i}
                      n={providers.length}
                      onMove={(d) => move(i, i + d)}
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
                />
              );
            }}
          />
        )}
        {primaries >= 2 || balanced ? (
          <SettingsRow
            setting="usenet-server-load"
            title={t("Server load")}
            description={
              balanced
                ? t(
                    "Every non-backfill account takes requests, the least busy first. Use this when you pay for several unlimited accounts.",
                  )
                : t("Accounts are tried in the order shown.")
            }
            control={
              <Select
                aria-label={t("Server load")}
                disabled={savingLoad}
                value={balanced ? "balanced" : "inOrder"}
                onChange={(e) =>
                  void setLoadMode(e.currentTarget.value === "balanced" ? "balanced" : "inOrder")
                }
              >
                <option value="inOrder">{t("In order")}</option>
                <option value="balanced">{t("Balanced")}</option>
              </Select>
            }
          />
        ) : null}
      </Section>

      <PluginSourceCards classes={["usenet"]} sectionTitle={t("Usenet plugins")} />

      <Section title={t("Streaming speed")}>
        <SettingsRow
          setting="usenet-streaming-speed"
          title={speedProfileLabel(speedProfile(streamSettings))}
          description={speedProfileDescription(speedProfile(streamSettings), streamSettings)}
          control={
            <Button
              variant="outline"
              onClick={() => {
                setError(null);
                setSpeedDraft(streamSettings);
              }}
            >
              {t("Configure speed")}
            </Button>
          }
        />
        <SettingsRow
          setting="serveArticlePrefix"
          title={t("Send article starts early")}
          description={
            prefixLock
              ? environmentLockNote(prefixLock)
              : t(
                  "After a seek, the player gets the start of the article it waits for while the rest downloads, before the article is checked. If the checked article differs, that response stops and the player asks again.",
                )
          }
          control={
            <Switch
              aria-label={t("Send article starts early")}
              checked={cfg?.serveArticlePrefix === true}
              disabled={!cfg || savingPrefix || Boolean(prefixLock)}
              onChange={(e) => void setArticlePrefix(e.currentTarget.checked)}
            />
          }
        />
        <SettingsRow
          setting="stagedHealth"
          title={t("Start playback before the Usenet check finishes")}
          description={stagedLock ? environmentLockNote(stagedLock) : undefined}
          control={
            <Switch
              aria-label={t("Start playback before the Usenet check finishes")}
              checked={cfg?.stagedHealth === true}
              disabled={!cfg || savingStaged || Boolean(stagedLock)}
              onChange={(e) => void setStagedHealth(e.currentTarget.checked)}
            />
          }
        />
      </Section>
      <RecordDrawer
        open={speedDraft !== null}
        onClose={() => {
          if (!saving) setSpeedDraft(null);
        }}
        title={t("Streaming speed")}
        description={t(
          "Each article downloading at once adds roughly 1–3 MB/s. Keep read-ahead per stream times the number of people watching at once below your accounts' total connections.",
        )}
        onSave={() => void saveSpeed()}
        saving={saving}
        saveLabel={t("Save speed settings")}
        error={error}
      >
        {speedDraft ? (
          <SettingsSection>
            <SettingsRow
              setting="usenet-speed-profile"
              title={t("Profile")}
              description={speedProfileDescription(speedProfile(speedDraft), speedDraft)}
              control={
                <Select
                  aria-label={t("Profile")}
                  value={speedProfile(speedDraft)}
                  onChange={(e) => {
                    const v = e.currentTarget.value;
                    if (v === "standard") setSpeedDraft({ ...STANDARD_SPEED });
                    else if (v === "fast") setSpeedDraft({ ...FAST_SPEED });
                  }}
                >
                  <option value="standard">{t("Standard (recommended)")}</option>
                  <option value="fast">{t("Fast connection")}</option>
                  <option value="custom" disabled>
                    {t("Custom")}
                  </option>
                </Select>
              }
            />
            <MoreOptions label={t("More options")}>
              <NumRow
                setting="usenet-read-ahead-per-stream"
                label={t("Read-ahead per stream")}
                value={speedDraft.readAheadParallel}
                min={SPEED_LIMITS.readAheadParallel[0]}
                max={SPEED_LIMITS.readAheadParallel[1]}
                help={t(
                  "Articles fetched at once just ahead of each viewer. Raise it if playback stalls while your line is mostly idle; lower it if your accounts have few connections. Standard: 8.",
                )}
                onChange={(n) => setSpeedField("readAheadParallel", n)}
              />
              <NumRow
                setting="usenet-articles-per-read"
                label={t("Articles per read")}
                value={speedDraft.readParallel}
                min={SPEED_LIMITS.readParallel[0]}
                max={SPEED_LIMITS.readParallel[1]}
                help={t(
                  "Articles fetched at once when a title starts or you skip ahead. Raise it if starting or seeking is slow; lower it if a provider reports too many connections. Standard: 16.",
                )}
                onChange={(n) => setSpeedField("readParallel", n)}
              />
              <NumRow
                setting="usenet-buffer-fill"
                label={t("Buffer fill per stream")}
                value={speedDraft.prefetchParallel}
                min={SPEED_LIMITS.prefetchParallel[0]}
                max={SPEED_LIMITS.prefetchParallel[1]}
                help={t(
                  "Fills the Read ahead while playing buffer and warms the next episode, using at most half of read-ahead per stream. Raise it to fill the buffer faster; lower it to leave bandwidth for other devices. Standard: 4.",
                )}
                onChange={(n) => setSpeedField("prefetchParallel", n)}
              />
              <NumRow
                setting="usenet-background-share"
                label={t("Background share")}
                value={speedDraft.prefetchSharePercent}
                min={SPEED_LIMITS.prefetchSharePercent[0]}
                max={SPEED_LIMITS.prefetchSharePercent[1]}
                unit="%"
                help={t(
                  "Share of each account's connections that buffering may hold; viewers always go first. Raise it when only Ether uses your accounts; lower it if a downloader shares them. Standard: 25%.",
                )}
                onChange={(n) => setSpeedField("prefetchSharePercent", n)}
              />
            </MoreOptions>
          </SettingsSection>
        ) : null}
      </RecordDrawer>

      <Section
        title={t("Repair missing pieces")}
        description={t(
          "While a video is playing, Ether can fetch a little extra to fill gaps. Playback still switches sources if that cannot finish in time. This uses extra bandwidth.",
        )}
      >
        <SettingsRow
          setting="usenet-repair"
          title={cfg?.repair?.enabled ? t("Repair enabled") : t("Repair disabled")}
          control={
            <Button
              variant="outline"
              onClick={() => {
                setError(null);
                setRepairDraft(cfg?.repair ?? DEFAULT_REPAIR);
              }}
            >
              {t("Configure repair")}
            </Button>
          }
        />
      </Section>
      <RecordDrawer
        open={repairDraft !== null}
        onClose={() => {
          if (!saving) setRepairDraft(null);
        }}
        title={t("Repair missing pieces")}
        onSave={() => void saveRepair()}
        saving={saving}
        saveLabel={t("Save repair settings")}
        error={error}
      >
        {repairDraft ? (
          <SettingsSection title={t("Recovery")}>
            <BoolRow
              setting="usenet-repair-enable"
              label={t("Enable repair")}
              value={repairDraft.enabled}
              onChange={(enabled) => setRepairDraft({ ...repairDraft, enabled })}
            />
            <NumRow
              setting="usenet-repair-budget"
              label={t("Extra download budget")}
              value={Math.round((repairDraft.maxDownloadBytes || 512 * 1024 * 1024) / 1024 / 1024)}
              min={32}
              max={4096}
              unit="MiB"
              help={t(
                "How much extra Ether may download for one repair. 512 MiB is plenty for most gaps.",
              )}
              onChange={(n) =>
                setRepairDraft({
                  ...repairDraft,
                  maxDownloadBytes: Math.min(4096, Math.max(32, n)) * 1024 * 1024,
                })
              }
            />
            <MoreOptions label={t("More options")}>
              <BoolRow
                setting="usenet-repair-remember"
                label={t("Remember downloaded data")}
                value={repairDraft.summaryRows > 0}
                help={t(
                  "After damage is detected, retain repair information when its expected benefit justifies the memory and CPU cost.",
                )}
                onChange={(enabled) =>
                  setRepairDraft({
                    ...repairDraft,
                    summaryRows: enabled ? 4 : 0,
                    adaptiveSummaries: true,
                  })
                }
              />
            </MoreOptions>
          </SettingsSection>
        ) : null}
      </RecordDrawer>

      <RecordDrawer
        fileLocked={fileLocked}
        lockNote={editing ? sourceLockNote(editing.draft.id) : undefined}
        afterFields={
          savedProvider?.host && (
            <SourceConnection
              address={`nntp://${savedProvider.host.includes(":") && !savedProvider.host.startsWith("[") ? `[${savedProvider.host}]` : savedProvider.host}:${savedProvider.port}`}
              route="usenet"
            />
          )
        }
        summary={
          draft && !isNew ? (
            <div className="space-y-5">
              <SourceEditorHeader
                icon={<Network size={22} />}
                title={name}
                description={draft.host ? `${draft.host}:${draft.port}` : t("No host")}
              />
              <SourceEditorMetrics
                items={[
                  {
                    key: "connections",
                    label: t("Connections"),
                    value: `${Number(selectedStatus?.activeConnections ?? 0)} / ${Number(selectedStatus?.nodeShare || selectedStatus?.configuredConnections || draft.connections)}`,
                  },
                  {
                    key: "health",
                    label: t("Health"),
                    value: !draft.enabled
                      ? t("Disabled")
                      : selectedStatus?.state === "ok"
                        ? t("Connected")
                        : selectedStatus?.state
                          ? t("Needs attention")
                          : t("Unknown"),
                  },
                  {
                    key: "speed",
                    label: t("Speed"),
                    value: speed === null ? "—" : formatThroughput(speed),
                    ...providerSpeedMetric(speedTest.measurement),
                  },
                ]}
              />
              {(speedTest.running || speedTest.result) && (
                <ProviderSpeedReport
                  kind="usenet"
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
        title={isNew ? t("New provider") : name}
        description={
          editing && !isNew
            ? draft?.backfill
              ? t("Backfill")
              : balanced
                ? t("Shares load")
                : undefined
            : undefined
        }
        onSave={() => void save()}
        saving={saving}
        saveLabel={t("Save")}
        onRemove={isNew ? undefined : () => void remove()}
        removeLabel={t("Remove")}
        error={error}
        tools={
          draft ? (
            <>
              <TestButton
                state={tests[draft.id] ?? { status: "idle" }}
                onTest={() => runTest(draft.id, () => api.testUsenet(draft))}
                disabled={!draft.host || speedTest.running}
              />
              {savedProvider && (
                <ProviderSpeedButton
                  running={speedTest.running}
                  disabled={!savedProvider.enabled || tests[draft.id]?.status === "running"}
                  run={speedTest.run}
                />
              )}
            </>
          ) : null
        }
      >
        {draft ? (
          <SettingsSection title={t("Connection")}>
            <TextRow
              setting="usenet-server-name"
              label={t("Name")}
              value={draft.name}
              onChange={(v) => set({ name: v })}
            />
            <TextRow
              setting="usenet-server-host"
              label={t("Host")}
              value={draft.host}
              placeholder="news.example.com"
              error={errors.host}
              onChange={(v) => set({ host: v })}
            />
            <NumRow
              setting="usenet-server-port"
              label={t("Port")}
              value={draft.port}
              min={1}
              max={65535}
              error={errors.port}
              onChange={(n) => set({ port: n })}
            />
            <BoolRow
              setting="usenet-server-tls"
              label={t("SSL / TLS")}
              value={draft.tls}
              onChange={(v) =>
                set({
                  tls: v,
                  port: v && draft.port === 119 ? 563 : !v && draft.port === 563 ? 119 : draft.port,
                })
              }
            />
            <TextRow
              setting="usenet-server-username"
              label={t("Username")}
              value={draft.username}
              error={errors.username}
              onChange={(v) => set({ username: v })}
            />
            <SettingsRow setting="usenet-server-password" stacked title={t("Password")}>
              <SecretInput
                ariaLabel={t("Password")}
                value={draft.password}
                disabled={fileLocked}
                onChange={(v) => set({ password: v })}
              />
            </SettingsRow>
            <NumRow
              setting="usenet-server-connections"
              label={t("Connections")}
              value={draft.connections}
              min={0}
              max={500}
              error={errors.connections}
              help={t(
                "How many downloads Ether opens at once. 20 suits a typical plan. Lower it only if the provider cuts you off.",
              )}
              onChange={(n) => set({ connections: n })}
            />
            <BoolRow
              setting="usenet-server-backfill"
              label={t("Backfill only")}
              value={draft.backfill}
              help={t(
                "Keeps this account in reserve for missing articles or when the other accounts are too slow.",
              )}
              onChange={(v) => set({ backfill: v })}
            />
            <SettingsRow
              title={t("Metered (block) account")}
              description={t(
                "Ether only uses this account for throughput help when playback is about to stop.",
              )}
              control={
                <Checkbox
                  aria-label={t("Metered (block) account")}
                  checked={draft.metered ?? false}
                  onChange={(e) => set({ metered: e.currentTarget.checked })}
                />
              }
            />
            <MoreOptions label={t("More options")} reveal={fileLocked || Boolean(errors.id)}>
              <TextRow
                setting="usenet-server-id"
                label={t("Source ID")}
                value={draft.id}
                readOnly={!isNew}
                onChange={(id) => set({ id })}
                error={errors.id}
              />
              <NumRow
                setting="usenet-server-warm-connections"
                label={t("Warm connections")}
                value={draft.minIdle ?? 0}
                onChange={(minIdle) => set({ minIdle })}
                help={t(
                  "0 inherits the Usenet setting. A negative number disables warm connections for this provider.",
                )}
              />

              <TextRow
                setting="usenet-server-backbone"
                label={t("Backbone")}
                value={draft.backbone ?? ""}
                placeholder="omicron"
                help={t(
                  "Give accounts that share one article store the same name. When one says an article is missing, Ether skips the others.",
                )}
                onChange={(v) => set({ backbone: v })}
              />
            </MoreOptions>
          </SettingsSection>
        ) : null}
      </RecordDrawer>
    </>
  );
}
